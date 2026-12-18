// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package pgalloc

import (
	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/atomicbitops"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/log"
	"gvisor.dev/gvisor/pkg/safemem"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
)

func adviseChunkMapping(addr, length uintptr, huge, adviseHuge, adviseNoHuge bool) {
	advice := 0
	name := ""
	if huge && adviseHuge {
		advice = unix.MADV_HUGEPAGE
		name = "MADV_HUGEPAGE"
	} else if !huge && adviseNoHuge {
		advice = unix.MADV_NOHUGEPAGE
		name = "MADV_NOHUGEPAGE"
	} else {
		return
	}
	if _, _, errno := unix.Syscall(unix.SYS_MADVISE, addr, length, uintptr(advice)); errno != 0 {
		log.Warningf("madvise(%#x, %d, %s) failed: %s", addr, length, name, errno)
	}
}

var madvPopulateWriteDisabled atomicbitops.Uint32

func canPopulateMadv() bool { return madvPopulateWriteDisabled.Load() == 0 }

func tryPopulateMadv(b safemem.Block) bool {
	if madvPopulateWriteDisabled.Load() != 0 {
		return false
	}
	if b.Len() <= hostarch.PageSize {
		return true
	}
	_, _, errno := unix.Syscall(unix.SYS_MADVISE, b.Addr(), uintptr(b.Len()), unix.MADV_POPULATE_WRITE)
	if errno != 0 {
		if errno == unix.EINVAL {
			log.Infof("Disabling pgalloc.MemoryFile.AllocateAndFill pre-population: madvise failed: %s", errno)
		} else {
			log.Warningf("Disabling pgalloc.MemoryFile.AllocateAndFill pre-population: madvise failed: %s", errno)
		}
		madvPopulateWriteDisabled.Store(1)
		return false
	}
	return true
}

func commitHostFile(fd int, fr memmap.FileRange) error {
	return unix.Fallocate(fd, 0, int64(fr.Start), int64(fr.Length()))
}

func decommitHostFile(fd int, fr memmap.FileRange) error {
	return unix.Fallocate(fd, unix.FALLOC_FL_PUNCH_HOLE|unix.FALLOC_FL_KEEP_SIZE, int64(fr.Start), int64(fr.Length()))
}

// hostDataRanges returns the ranges of fr, in fd, that hold data, as lseek(2)'s
// SEEK_DATA and SEEK_HOLE find them: of shmem, the pages that the host holds
// or has swapped out, and not its holes.
func hostDataRanges(fd int, fr memmap.FileRange) ([]memmap.FileRange, error) {
	var data []memmap.FileRange
	for off := fr.Start; off < fr.End; {
		start, err := unix.Seek(fd, int64(off), unix.SEEK_DATA)
		if err == unix.ENXIO {
			// No data at or after off.
			break
		}
		if err != nil {
			return nil, err
		}
		if uint64(start) >= fr.End {
			break
		}
		end, err := unix.Seek(fd, start, unix.SEEK_HOLE)
		if err != nil {
			return nil, err
		}
		r := memmap.FileRange{
			Start: uint64(start) &^ (hostarch.PageSize - 1),
			End:   min((uint64(end)+hostarch.PageSize-1)&^(hostarch.PageSize-1), fr.End),
		}
		if n := len(data); n != 0 && data[n-1].End >= r.Start {
			data[n-1].End = r.End
		} else {
			data = append(data, r)
		}
		off = r.End
	}
	return data, nil
}

// hostCachestat returns how many pages of fr in fd are in the host's page
// cache, and how many are not that were: of shmem, those swapped out.
func hostCachestat(fd int, fr memmap.FileRange) (cached, evicted uint64, err error) {
	var cs unix.Cachestat_t
	if err := unix.Cachestat(uint(fd), &unix.CachestatRange{Off: fr.Start, Len: fr.Length()}, &cs, 0); err != nil {
		return 0, 0, err
	}
	return cs.Cache, cs.Evicted, nil
}
