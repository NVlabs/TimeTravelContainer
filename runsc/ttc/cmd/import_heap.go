// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"runtime/debug"
	"sync"
)

// importGCPercent is how much the daemon's heap grows between collections,
// in percent of what was live after the last, while it imports a capture that
// maps lowGCImportPages base pages or more: until it ends, the import holds
// about 120 bytes for each. At the runtime's default of 100, the daemon took
// 686 MB to import 3 GiB of base pages, of which it held 250 MB at once; at
// 25, 496 MB, in as long and for 3% more CPU. A capture of 2 MiB pages holds
// little: with its heap grown by 25% while it imported one, the daemon
// collected twice as often, for 7% more CPU, and held no less.
const importGCPercent = 25

// lowGCImportPages is how many base pages, 256 MiB of them, a capture maps
// from which its import has the heap grow by importGCPercent, and has the
// daemon give back at once the memory freed once it ends: left for the
// runtime to return slowly, what an import of 2 GiB had held kept 232 MB more
// resident than the heap held after it.
const lowGCImportPages = 64 << 10

// captureImports is the imports in progress that have the heap grow by
// importGCPercent.
var captureImports struct {
	mu sync.Mutex
	// count is how many there are, and percent the heap's growth between
	// collections from before the first.
	count   int
	percent int
}

// freeOSMemory is debug.FreeOSMemory, replaced in tests.
var freeOSMemory = debug.FreeOSMemory

// captureImportHeap is how an import of a capture has the daemon's heap
// grow. Its zero value has it grow as it would.
type captureImportHeap struct {
	// lowered is whether the import has the heap grow by importGCPercent.
	lowered bool
}

// planned is told how many base pages the import's capture maps, as
// ttcchunk.ImportGraphCaptureReporting tells it. From lowGCImportPages on, the
// heap grows by importGCPercent between collections until every import that
// has it do so has ended.
func (held *captureImportHeap) planned(basePages uint64) {
	if held.lowered || basePages < lowGCImportPages {
		return
	}
	held.lowered = true
	captureImports.mu.Lock()
	defer captureImports.mu.Unlock()
	if captureImports.count == 0 {
		captureImports.percent = debug.SetGCPercent(importGCPercent)
	}
	captureImports.count++
}

// end is called once the import has ended, however it did. If it had the heap
// grow by importGCPercent, what it held is garbage, and the memory freed is
// given back.
func (held *captureImportHeap) end() {
	if !held.lowered {
		return
	}
	held.lowered = false
	captureImports.mu.Lock()
	captureImports.count--
	if captureImports.count == 0 {
		debug.SetGCPercent(captureImports.percent)
	}
	captureImports.mu.Unlock()
	// A collection takes as long as the heap is live: the import's caller
	// need not wait for it.
	go freeOSMemory()
}
