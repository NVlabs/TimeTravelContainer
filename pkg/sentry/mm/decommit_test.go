// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package mm

import (
	"testing"
	"time"

	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/usermem"
)

// checkFirstBytes checks that the first byte of each page of memMgr from addr
// is want[i] for page i.
func checkFirstBytes(ctx context.Context, t *testing.T, memMgr *MemoryManager, addr hostarch.Addr, want []byte) {
	t.Helper()
	buf := make([]byte, len(want)*hostarch.PageSize)
	if _, err := memMgr.CopyIn(ctx, addr, buf, usermem.IOOpts{}); err != nil {
		t.Fatalf("CopyIn: %v", err)
	}
	for page, w := range want {
		if got := buf[page*hostarch.PageSize]; got != w {
			t.Errorf("page %d holds %d, want %d", page, got, w)
		}
	}
}

// Pages that madvise(MADV_DONTNEED) decommits in place read as zeroes after,
// at their slots, and the reference that the decommit took on them, which
// kept them there while the host discarded them, is gone: a fold may move them
// again, and a fork share them.
func TestDecommitInPlaceDropsItsReference(t *testing.T) {
	ctx, memMgr := homeTestMemoryManager(t, false)
	defer memMgr.DecUsers(ctx)
	const pages, first, freed = 16, 4, 8
	addr := populatedPrivateMapping(ctx, t, memMgr, pages*hostarch.PageSize)
	start := addr + first*hostarch.PageSize
	before := fileOffsetAt(t, memMgr, start)
	if err := memMgr.Decommit(start, freed*hostarch.PageSize); err != nil {
		t.Fatalf("Decommit: %v", err)
	}
	if after := fileOffsetAt(t, memMgr, start); after != before {
		t.Errorf("decommitted pages moved from %#x to %#x; want them decommitted in place", before, after)
	}
	fr := memmap.FileRange{Start: before, End: before + freed*hostarch.PageSize}
	if !memMgr.mf.Movable(fr) {
		t.Errorf("decommitted pages %v have references besides their pma's", fr)
	}
	want := make([]byte, pages)
	for page := range want {
		if page < first || page >= first+freed {
			want[page] = 1
		}
	}
	checkFirstBytes(ctx, t, memMgr, addr, want)
}

// A decommit that a locked vma stops (EINVAL) has decommitted the pages
// before it, as Linux's does, and dropped its references on them.
func TestDecommitInPlaceBeforeLockedVMA(t *testing.T) {
	ctx, memMgr := homeTestMemoryManager(t, false)
	defer memMgr.DecUsers(ctx)
	const pages, locked = 8, 4
	addr := populatedPrivateMapping(ctx, t, memMgr, pages*hostarch.PageSize)
	if err := memMgr.MLock(ctx, addr+(pages-locked)*hostarch.PageSize, locked*hostarch.PageSize, memmap.MLockEager); err != nil {
		t.Fatalf("MLock: %v", err)
	}
	off := fileOffsetAt(t, memMgr, addr)
	if err := memMgr.Decommit(addr, pages*hostarch.PageSize); !linuxerr.Equals(linuxerr.EINVAL, err) {
		t.Fatalf("Decommit over a locked vma: got %v, want EINVAL", err)
	}
	fr := memmap.FileRange{Start: off, End: off + (pages-locked)*hostarch.PageSize}
	if !memMgr.mf.Movable(fr) {
		t.Errorf("decommitted pages %v have references besides their pma's", fr)
	}
	checkFirstBytes(ctx, t, memMgr, addr, []byte{0, 0, 0, 0, 1, 1, 1, 1})
}

// A fork waits while the host discards pages that madvise decommits in place,
// as it would share them with its child, and a fold too, as it would move
// them.
func TestForkAndFoldWaitForDecommit(t *testing.T) {
	ctx, memMgr := homeTestMemoryManager(t, false)
	defer memMgr.DecUsers(ctx)
	populatedPrivateMapping(ctx, t, memMgr, 16*hostarch.PageSize)
	for _, test := range []struct {
		name string
		run  func()
	}{
		{name: "fork", run: func() {
			child, err := memMgr.Fork(ctx)
			if err != nil {
				t.Errorf("Fork: %v", err)
				return
			}
			child.DecUsers(ctx)
		}},
		{name: "fold", run: func() { memMgr.FoldStep(1 << 30) }},
	} {
		// As decommit does while the host discards pages.
		memMgr.decommitMu.RLock()
		done := make(chan struct{})
		go func() {
			test.run()
			close(done)
		}()
		select {
		case <-done:
			t.Errorf("a %s went on while pages were being discarded", test.name)
		case <-time.After(50 * time.Millisecond):
		}
		memMgr.decommitMu.RUnlock()
		<-done
	}
}
