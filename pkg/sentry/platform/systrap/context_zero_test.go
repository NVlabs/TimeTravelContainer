// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package systrap

import (
	"testing"
	"unsafe"

	"gvisor.dev/gvisor/pkg/sentry/platform"
	"gvisor.dev/gvisor/pkg/sentry/platform/systrap/sysmsg"
)

// slotBytes returns the context slot of id in s.
func slotBytes(s *subprocess, id uint64) []byte {
	return unsafe.Slice((*byte)(unsafe.Pointer(s.getThreadContextFromID(id))), sysmsg.AllocatedSizeofThreadContextStruct)
}

// firstNonZero returns the index of the first byte of b that is not zero, or
// -1.
func firstNonZero(b []byte) int {
	for i, v := range b {
		if v != 0 {
			return i
		}
	}
	return -1
}

// The context slots that the contexts of an address space took are zero when
// a pooled subprocess serves the next address space, which can read them:
// they held the registers of the first.
func TestPooledSubprocessZeroesUsedContexts(t *testing.T) {
	s, err := New(platform.Options{DisableSyscallPatching: true, DisableFastPath: true})
	if err != nil {
		t.Fatalf("failed to create Systrap platform: %v", err)
	}
	for _, contexts := range []int{3, zeroInPlaceContexts + 4} {
		as, err := s.NewAddressSpace()
		if err != nil {
			t.Fatalf("NewAddressSpace: %v", err)
		}
		sp := as.(*subprocess)
		var ids []uint64
		var scs []*sharedContext
		for i := 0; i < contexts; i++ {
			sc, err := sp.getSharedContext()
			if err != nil {
				t.Fatalf("getSharedContext: %v", err)
			}
			// What the context's registers and state leave.
			slot := slotBytes(sp, uint64(sc.contextID))
			slot[len(slot)/2], slot[len(slot)-1] = 0x5c, 0xa1
			ids = append(ids, uint64(sc.contextID))
			scs = append(scs, sc)
		}
		// The slots of contexts that left long before stay used.
		for _, sc := range scs {
			sc.release()
		}
		as.Release()

		// The pool, last in first out, gives the subprocess to the next
		// address space.
		var next platform.AddressSpace
		var others []platform.AddressSpace
		for i := 0; i < 8 && next == nil; i++ {
			as, err := s.NewAddressSpace()
			if err != nil {
				t.Fatalf("NewAddressSpace: %v", err)
			}
			if as.(*subprocess) == sp {
				next = as
			} else {
				others = append(others, as)
			}
		}
		for _, as := range others {
			as.Release()
		}
		if next == nil {
			t.Fatalf("%d contexts: the pool did not give the subprocess to the next address space", contexts)
		}
		for _, id := range ids {
			if i := firstNonZero(slotBytes(sp, id)); i >= 0 {
				t.Errorf("%d contexts: byte %d of the slot of context %d is %#x in the next address space, want 0", contexts, i, id, slotBytes(sp, id)[i])
			}
		}
		next.Release()
	}
}

// zeroUsedContexts zeroes the slots below the count of those used, in place
// or by decommitting them, and no others.
func TestZeroUsedContexts(t *testing.T) {
	s, err := New(platform.Options{DisableSyscallPatching: true, DisableFastPath: true})
	if err != nil {
		t.Fatalf("failed to create Systrap platform: %v", err)
	}
	as, err := s.NewAddressSpace()
	if err != nil {
		t.Fatalf("NewAddressSpace: %v", err)
	}
	defer as.Release()
	sp := as.(*subprocess)
	for _, n := range []uint64{1, 3, zeroInPlaceContexts, zeroInPlaceContexts + 1, zeroInPlaceContexts + 9} {
		for id := uint64(0); id <= n; id++ {
			slot := slotBytes(sp, id)
			slot[0], slot[len(slot)/2], slot[len(slot)-1] = 1, 2, 3
		}
		sp.mu.Lock()
		sp.contextsUsed = n
		sp.mu.Unlock()
		sp.zeroUsedContexts()
		for id := uint64(0); id < n; id++ {
			if i := firstNonZero(slotBytes(sp, id)); i >= 0 {
				t.Errorf("%d used: byte %d of slot %d is not zero", n, i, id)
			}
		}
		// The slot that no context took keeps what was there.
		if got := slotBytes(sp, n)[0]; got != 1 {
			t.Errorf("%d used: slot %d, which no context took, was zeroed", n, n)
		}
		sp.mu.Lock()
		left := sp.contextsUsed
		sp.mu.Unlock()
		if left != 0 {
			t.Errorf("%d used: %d slots still count as used after zeroing", n, left)
		}
	}
	// Clean up the marks the test left in the next slot.
	clear(slotBytes(sp, zeroInPlaceContexts+9))
}
