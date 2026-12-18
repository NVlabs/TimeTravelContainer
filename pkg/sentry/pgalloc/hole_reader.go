// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package pgalloc

import (
	"io"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/safemem"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
)

// HoleReader returns a reader of the pages of frs, in order, that reads them
// as pread(2) does: a page that the host holds none of reads as zeroes, and
// stays unallocated, where reading it through a mapping of f would make the
// host allocate it. ok is false if f cannot read them so: if a platform's
// backing holds f's pages, or loading them failed.
func (f *MemoryFile) HoleReader(frs []memmap.FileRange) (r safemem.ReaderFunc, ok bool) {
	if f.file == nil || f.backing != nil {
		return nil, false
	}
	for _, fr := range frs {
		// A page that is still loading is a hole until it is loaded.
		if f.awaitBackingLoads(fr) != nil {
			return nil, false
		}
	}
	frs = append([]memmap.FileRange(nil), frs...)
	fd := int(f.file.Fd())
	return func(dsts safemem.BlockSeq) (uint64, error) {
		var done uint64
		for !dsts.IsEmpty() && len(frs) != 0 {
			dst := dsts.Head()
			if uint64(dst.Len()) > frs[0].Length() {
				dst = dst.TakeFirst64(frs[0].Length())
			}
			n, err := unix.Pread(fd, dst.ToSlice(), int64(frs[0].Start))
			if err == unix.EINTR {
				continue
			}
			if n > 0 {
				done += uint64(n)
				dsts = dsts.DropFirst64(uint64(n))
				frs[0].Start += uint64(n)
				if frs[0].Length() == 0 {
					frs = frs[1:]
				}
			}
			if err != nil {
				return done, err
			}
			if n == 0 {
				return done, io.ErrUnexpectedEOF
			}
		}
		return done, nil
	}, true
}
