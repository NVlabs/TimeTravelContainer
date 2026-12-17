// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package rand

import (
	"bytes"
	"sync"
	"testing"
)

// TestReaderReadsUpToAPageWhole checks that a read of up to a page gets every
// byte it asks for, and a longer one a page at least.
func TestReaderReadsUpToAPageWhole(t *testing.T) {
	for _, n := range []int{1, 8, 256, 4095, 4096} {
		p := make([]byte, n)
		if got, err := Reader.Read(p); got != n || err != nil {
			t.Errorf("Read of %d bytes = %d, %v, want %d, nil", n, got, err, n)
		}
	}
	p := make([]byte, 3*4096)
	if got, err := Reader.Read(p); got < 4096 || got > len(p) || err != nil {
		t.Errorf("Read of %d bytes = %d, %v, want 4096 to %d, nil", len(p), got, err, len(p))
	}
}

// TestReaderConcurrentReads reads from many goroutines at once: each read gets
// all its bytes, and no two reads the same ones.
func TestReaderConcurrentReads(t *testing.T) {
	const (
		goroutines = 16
		reads      = 1000
		size       = 16
	)
	var wg sync.WaitGroup
	got := make([][]byte, goroutines*reads)
	errs := make(chan error, goroutines)
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < reads; i++ {
				p := make([]byte, size)
				if n, err := Reader.Read(p); n != size || err != nil {
					errs <- err
					return
				}
				got[g*reads+i] = p
			}
		}(g)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("a concurrent read failed: %v", err)
	}
	seen := make(map[string]bool, len(got))
	for _, p := range got {
		if bytes.Equal(p, make([]byte, size)) {
			t.Fatalf("a read gave only zeros")
		}
		if seen[string(p)] {
			t.Fatalf("two reads gave the same %d bytes %x", size, p)
		}
		seen[string(p)] = true
	}
}
