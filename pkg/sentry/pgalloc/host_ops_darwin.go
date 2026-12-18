// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build darwin

package pgalloc

import (
	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/safemem"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
)

// Darwin has no Linux transparent-hugepage advice. GuestRAM manages host
// residency in explicit 16K slabs instead.
func adviseChunkMapping(uintptr, uintptr, bool, bool, bool) {}

func canPopulateMadv() bool              { return false }
func tryPopulateMadv(safemem.Block) bool { return false }

// File growth already establishes the addressable range. APFS allocates data
// blocks on first write, so no separate correctness-critical preallocation is
// required here.
func commitHostFile(int, memmap.FileRange) error { return nil }

// Returning EOPNOTSUPP selects MemoryFile's mandatory manual-zero fallback.
func decommitHostFile(int, memmap.FileRange) error { return unix.EOPNOTSUPP }

// hostDataRanges fails: a platform backing has no home chunks, whose pages
// alone move.
func hostDataRanges(int, memmap.FileRange) ([]memmap.FileRange, error) { return nil, unix.ENOSYS }

// hostCachestat fails: a platform backing has no home chunks, whose recycled
// waste alone is looked up.
func hostCachestat(int, memmap.FileRange) (uint64, uint64, error) { return 0, 0, unix.ENOSYS }

// mapHugeView maps nothing: a platform backing has no home chunks.
func mapHugeView(uintptr, uint64, uint64, bool) (uintptr, error) { return 0, unix.ENOSYS }

// adviseHugeView does nothing, as there are no huge views.
func adviseHugeView(uintptr, uint64, bool) {}

// collapseFileRange collapses nothing: a platform backing has no home chunks.
func collapseFileRange(uintptr, memmap.FileRange, uintptr) error { return errNoHostCollapse }

// populateHugeFileRange does nothing: a platform backing has no home chunks.
func populateHugeFileRange(uintptr, memmap.FileRange, bool, safemem.ReaderFunc) (uint64, bool, error) {
	return 0, false, nil
}
