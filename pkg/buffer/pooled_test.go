// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package buffer

import (
	"bytes"
	"errors"
	"fmt"
	"testing"
)

// scribblingReader gives its bytes and then fails with err.
type scribblingReader struct {
	data []byte
	err  error
}

func (r *scribblingReader) Read(p []byte) (int, error) {
	// Use all of p as scratch space, as io.Reader allows.
	for i := range p {
		p[i] = 0xee
	}
	if len(r.data) == 0 {
		return 0, r.err
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, nil
}

// dirtyChunkPool leaves a chunk of size bytes of 0xff in its pool, which a
// view of that size takes next.
func dirtyChunkPool(size int) {
	NewViewWithData(bytes.Repeat([]byte{0xff}, size)).Release()
}

// checkZerosPast checks that got holds want and then only zeros.
func checkZerosPast(got, want []byte) error {
	if len(got) < len(want) || !bytes.Equal(got[:len(want)], want) {
		return fmt.Errorf("the view's data changed: got %d bytes, want %d starting %v", len(got), len(want), want[:4])
	}
	for i, c := range got[len(want):] {
		if c != 0 {
			return fmt.Errorf("byte %d past the view's %d bytes of data is %#x, want 0", i, len(want), c)
		}
	}
	return nil
}

// A view's chunk comes from a pool that kept its last user's bytes. Views
// filled from a reader, or copied before a write, take their chunk without
// clearing it, and must still show only zeros past their data when grown, as
// a new view does.
func TestPooledChunksShowZerosPastData(t *testing.T) {
	errShort := errors.New("short read")
	data := bytes.Repeat([]byte{1}, 1024)
	for _, tc := range []struct {
		name  string
		count int64
		give  int
		err   error
	}{
		{name: "count below the chunk size", count: 1000, give: 1000},
		{name: "reader fails partway", count: 1024, give: 300, err: errShort},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for i := 0; i < 100; i++ {
				dirtyChunkPool(1024)
				var b Buffer
				r := &scribblingReader{data: data[:tc.give], err: tc.err}
				n, err := b.WriteFromReader(r, tc.count)
				if n != int64(tc.give) || err != tc.err {
					b.Release()
					t.Fatalf("WriteFromReader(%d) = %d, %v; want %d, %v", tc.count, n, err, tc.give, tc.err)
				}
				// Grown without zeroing, the buffer shows the rest of
				// its last view's chunk.
				b.GrowTo(1024, false)
				err = checkZerosPast(b.Flatten(), data[:tc.give])
				b.Release()
				if err != nil {
					t.Fatalf("round %d: %v", i, err)
				}
			}
		})
	}

	t.Run("write to a shared chunk", func(t *testing.T) {
		for i := 0; i < 100; i++ {
			orig := NewViewWithData(data[:1000])
			clone := orig.Clone()
			dirtyChunkPool(1024)
			// The write copies the shared chunk first.
			if _, err := clone.Write([]byte{1}); err != nil {
				t.Fatalf("Write: %v", err)
			}
			clone.Grow(clone.AvailableSize())
			err := checkZerosPast(clone.AsSlice(), data[:1001])
			clone.Release()
			orig.Release()
			if err != nil {
				t.Fatalf("round %d: %v", i, err)
			}
		}
	})
}
