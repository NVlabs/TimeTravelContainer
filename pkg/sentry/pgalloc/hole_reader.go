// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package pgalloc

import (
	"io"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/atomicbitops"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/log"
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
	return preadReader(int(f.file.Fd()), append([]memmap.FileRange(nil), frs...)), true
}

// preadReader returns a reader of the pages of frs in fd, in order, by
// pread(2). frs is the reader's own.
func preadReader(fd int, frs []memmap.FileRange) safemem.ReaderFunc {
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
	}
}

// noHoleCount is set once the host has failed to count the pages it holds of
// a range, which copyPages copies through their mappings since.
var noHoleCount atomicbitops.Uint32

// copyPages copies the pages of fr, which srcs maps, into dsts, as
// safemem.CopySeq(dsts, srcs) does, but leaves those that the host holds none
// of, as pages that madvise discarded, unallocated: reading a hole of shmem
// through a mapping makes the host allocate it, as a capture of a process
// that discarded 256 MiB brought all of it back. If the host holds, in its
// cache or swapped out, fewer of fr's pages than fr has (cachestat(2)), they
// are read with pread(2), which reads a hole as zeroes and leaves it a hole.
//
// Preconditions: fr's pages are loaded, as MapInternalWithLease leaves them,
// and nothing writes them.
func (f *MemoryFile) copyPages(dsts safemem.BlockSeq, fr memmap.FileRange, srcs safemem.BlockSeq) (uint64, error) {
	if f.file != nil && f.backing == nil && !f.opts.DiskBackedFile && noHoleCount.Load() == 0 {
		cached, evicted, err := hostCachestat(int(f.file.Fd()), fr)
		if err != nil {
			log.Infof("Copying pages through their mappings: cachestat(%v) failed: %v", fr, err)
			noHoleCount.Store(1)
		} else if cached+evicted < fr.Length()/hostarch.PageSize {
			return preadReader(int(f.file.Fd()), []memmap.FileRange{fr})(dsts)
		}
	}
	return safemem.CopySeq(dsts, srcs)
}
