// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package mm

import (
	"testing"

	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/sentry/contexttest"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/usermem"
)

// allocatedIn returns the bytes of ar that mm has pmas for.
//
// +checklocksignore: the test inspects a MemoryManager that nothing else uses.
func allocatedIn(mm *MemoryManager, ar hostarch.AddrRange) uint64 {
	var n uint64
	for pseg := mm.pmas.LowerBoundSegment(ar.Start); pseg.Ok() && pseg.Start() < ar.End; pseg = pseg.NextSegment() {
		n += uint64(pseg.Range().Intersect(ar).Length())
	}
	return n
}

// A fault on a stack allocates the unit of stackAllocUnit that holds the page
// it needs, where other private anonymous memory takes the 2 MiB around it.
//
// A new process's first fault on its stack allocated the rest of the 2 MiB
// that the stack's top is in, 1 MiB on average where it touched a few KiB,
// and a family limited to 256 MiB killed the process starting its 121st
// sleep(1), where Linux holds over 1,000.
func TestStackFaultAllocatesItsUnit(t *testing.T) {
	const length = 8 << 20
	for _, tc := range []struct {
		name string
		opts memmap.MMapOpts
		// unit is what a fault on a page inside the mapping allocates.
		unit uint64
	}{
		{name: "MAP_GROWSDOWN", opts: memmap.MMapOpts{GrowsDown: true}, unit: stackAllocUnit},
		{name: "MAP_STACK", opts: memmap.MMapOpts{Stack: true}, unit: stackAllocUnit},
		{name: "other private anonymous memory", unit: hostarch.HugePageSize},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := contexttest.Context(t)
			mm := testMemoryManager(ctx, t)
			defer mm.DecUsers(ctx)
			opts := tc.opts
			// The mapping's top lies 0x123000 into its 2 MiB, and 0x3000 into
			// its unit of stackAllocUnit.
			opts.Addr = 0x10123000
			opts.Fixed = true
			opts.Length = length
			opts.Private = true
			opts.Perms = hostarch.ReadWrite
			opts.MaxPerms = hostarch.AnyAccess
			addr, err := mm.MMap(ctx, opts)
			if err != nil {
				t.Fatalf("MMap: %v", err)
			}
			mapping := hostarch.AddrRange{Start: addr, End: addr + length}
			// The top page, which execve writes a new process's arguments to,
			// and then a page well inside the mapping.
			top := mapping.End - hostarch.PageSize
			inside := (mapping.Start + length/2).HugeRoundDown() + 5*hostarch.PageSize
			for _, page := range []hostarch.Addr{top, inside} {
				before := allocatedIn(mm, mapping)
				if _, err := mm.CopyOut(ctx, page, []byte{1}, usermem.IOOpts{}); err != nil {
					t.Fatalf("writing %#x: %v", page, err)
				}
				got := allocatedIn(mm, mapping) - before
				want := tc.unit
				if page == top {
					// The unit the top is in ends with the mapping.
					want = uint64(mapping.End - (mapping.End-1)&^hostarch.Addr(tc.unit-1))
				}
				if got != want {
					t.Errorf("a write to %#x allocated %d bytes, want %d", page, got, want)
				}
			}
		})
	}
}

// stackAligned expands a range to stackAllocUnit alignment, and leaves an end
// that would overflow as it is.
func TestStackAligned(t *testing.T) {
	for _, tc := range []struct {
		ar, want hostarch.AddrRange
	}{
		{hostarch.AddrRange{Start: 0x12345000, End: 0x12346000}, hostarch.AddrRange{Start: 0x12340000, End: 0x12350000}},
		{hostarch.AddrRange{Start: 0x12340000, End: 0x12350000}, hostarch.AddrRange{Start: 0x12340000, End: 0x12350000}},
		{hostarch.AddrRange{Start: 0x1234f000, End: 0x12351000}, hostarch.AddrRange{Start: 0x12340000, End: 0x12360000}},
		{hostarch.AddrRange{Start: ^hostarch.Addr(0) - 0x1fff, End: ^hostarch.Addr(0) - 0xfff}, hostarch.AddrRange{Start: ^hostarch.Addr(0) - 0xffff, End: ^hostarch.Addr(0) - 0xfff}},
	} {
		if got := stackAligned(tc.ar); got != tc.want {
			t.Errorf("stackAligned(%#v) = %#v, want %#v", tc.ar, got, tc.want)
		}
	}
}
