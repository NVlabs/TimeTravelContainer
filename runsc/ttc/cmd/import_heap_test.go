// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"runtime/debug"
	"testing"
	"time"
)

// gcPercent returns the heap's growth between collections.
func gcPercent() int {
	percent := debug.SetGCPercent(100)
	debug.SetGCPercent(percent)
	return percent
}

// The heap grows by importGCPercent between collections while any import of
// lowGCImportPages base pages or more runs, and as it did before once the last
// ends; the memory freed is given back once each of those ends, and only then.
func TestCaptureImportsOfManyBasePagesLowerTheHeapsGrowth(t *testing.T) {
	freed := make(chan struct{}, 4)
	saved := freeOSMemory
	freeOSMemory = func() { freed <- struct{}{} }
	defer func() { freeOSMemory = saved }()
	before := debug.SetGCPercent(150)
	defer debug.SetGCPercent(before)
	nothingFreed := func(when string) {
		t.Helper()
		select {
		case <-freed:
			t.Fatalf("the memory was given back %s", when)
		case <-time.After(100 * time.Millisecond):
		}
	}

	var small, first, second captureImportHeap
	small.planned(lowGCImportPages - 1)
	if got := gcPercent(); got != 150 {
		t.Fatalf("during an import of fewer base pages the heap grows by %d%%, want 150%%", got)
	}
	first.planned(lowGCImportPages)
	second.planned(4 * lowGCImportPages)
	if got := gcPercent(); got != importGCPercent {
		t.Fatalf("during two imports of many base pages the heap grows by %d%%, want %d%%", got, importGCPercent)
	}
	small.end()
	nothingFreed("after an import of fewer base pages")
	first.end()
	if got := gcPercent(); got != importGCPercent {
		t.Fatalf("during the second import the heap grows by %d%%, want %d%%", got, importGCPercent)
	}
	select {
	case <-freed:
	case <-time.After(10 * time.Second):
		t.Fatal("the memory freed by the first import was not given back")
	}
	second.end()
	if got := gcPercent(); got != 150 {
		t.Fatalf("after both imports the heap grows by %d%%, want 150%%", got)
	}
	select {
	case <-freed:
	case <-time.After(10 * time.Second):
		t.Fatal("the memory freed by the second import was not given back")
	}
	// An import ends once.
	second.end()
	nothingFreed("twice for one import")
	if got := gcPercent(); got != 150 {
		t.Fatalf("after an import ended twice the heap grows by %d%%, want 150%%", got)
	}
}
