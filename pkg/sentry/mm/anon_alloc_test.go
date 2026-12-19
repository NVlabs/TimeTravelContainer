// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package mm

import (
	"testing"

	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/sentry/contexttest"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/pgalloc"
	"gvisor.dev/gvisor/pkg/usermem"
)

// hugeTestMemoryManager returns a MemoryManager whose MemoryFile's huge
// allocations are 2 MiB pages, with homes if homes is true.
func hugeTestMemoryManager(t *testing.T, homes bool) (context.Context, *MemoryManager) {
	t.Helper()
	ctx := contexttest.Context(t)
	opts := pgalloc.MemoryFileOpts{
		DelayedEviction:         pgalloc.DelayedEvictionDisabled,
		DisableIMAWorkAround:    true,
		DisableMemoryAccounting: true,
		ExpectHugepages:         true,
	}
	if homes {
		opts.MaxHomes = 16
	}
	mf := newRemoteCloneMemoryFileWithOpts(t, opts)
	t.Cleanup(mf.Destroy)
	ctx = context.WithValues(ctx, map[any]any{pgalloc.CtxMemoryFile: mf})
	memMgr := testMemoryManager(ctx, t)
	t.Cleanup(func() { memMgr.DecUsers(ctx) })
	return ctx, memMgr
}

// mapPrivateAt maps length bytes of private anonymous memory at addr, as
// glibc and musl map threads' stacks: with no access, which mmap does not
// populate, and then read-write.
func mapPrivateAt(ctx context.Context, t *testing.T, memMgr *MemoryManager, addr hostarch.Addr, length uint64) hostarch.AddrRange {
	t.Helper()
	got, err := memMgr.MMap(ctx, memmap.MMapOpts{
		Addr:     addr,
		Fixed:    true,
		Length:   length,
		Private:  true,
		Perms:    hostarch.NoAccess,
		MaxPerms: hostarch.AnyAccess,
	})
	if err != nil {
		t.Fatalf("MMap: %v", err)
	}
	if err := memMgr.MProtect(got, length, hostarch.ReadWrite, false /* growsDown */); err != nil {
		t.Fatalf("MProtect: %v", err)
	}
	mapping := hostarch.AddrRange{Start: got, End: got + hostarch.Addr(length)}
	if n := allocatedIn(memMgr, mapping); n != 0 {
		t.Fatalf("the new mapping has %d bytes allocated", n)
	}
	return mapping
}

// writeAllocates writes a byte to page and returns what that allocated of
// mapping.
func writeAllocates(ctx context.Context, t *testing.T, memMgr *MemoryManager, mapping hostarch.AddrRange, page hostarch.Addr) uint64 {
	t.Helper()
	before := allocatedIn(memMgr, mapping)
	if _, err := memMgr.CopyOut(ctx, page, []byte{1}, usermem.IOOpts{}); err != nil {
		t.Fatalf("writing %#x: %v", page, err)
	}
	return allocatedIn(memMgr, mapping) - before
}

// A write to private anonymous memory that can hold huge pages, where it
// gets base pages, allocates the anonAllocUnit around the page it needs, and
// writes that continue in order, up or down, allocate twice as much each
// time, up to the huge page around them.
//
// gVisor allocated the 2 MiB around every fault, clipped to the mapping:
// python's threads in a musl image, whose 1 MiB stacks are mappings of their
// own without MAP_STACK, each allocated most of its stack and touched a few
// KiB, and a family limited to 256 MiB killed a process before its 300th
// thread, where Linux holds 5,300.
func TestAnonFaultAllocatesItsRun(t *testing.T) {
	const unit = anonAllocUnit
	for _, homes := range []bool{false, true} {
		name := "no homes"
		if homes {
			name = "homes"
		}
		t.Run(name, func(t *testing.T) {
			t.Run("a stack without MAP_STACK", func(t *testing.T) {
				ctx, memMgr := hugeTestMemoryManager(t, homes)
				// 1 MiB, which holds no huge page, ending 0x1e3000 into its
				// 2 MiB: its top lies 0x3000 into its unit, and the run down
				// from it stays in that 2 MiB.
				mapping := mapPrivateAt(ctx, t, memMgr, 0x102e3000, 1<<20)
				top := mapping.End - hostarch.PageSize
				// The top's unit ends with the mapping.
				if got, want := writeAllocates(ctx, t, memMgr, mapping, top), uint64(mapping.End-mapping.End.RoundDown()&^(unit-1)); got != want {
					t.Errorf("the write to the top allocated %d bytes, want %d", got, want)
				}
				// Each write just below what is allocated continues the run
				// down, with twice as much.
				low := (mapping.End - 1) &^ (unit - 1)
				for _, want := range []uint64{2 * unit, 4 * unit, 8 * unit} {
					got := writeAllocates(ctx, t, memMgr, mapping, low-hostarch.PageSize)
					if got != want {
						t.Errorf("the write to %#x allocated %d bytes, want %d", low-hostarch.PageSize, got, want)
					}
					low -= hostarch.Addr(want)
				}
				// A write elsewhere starts again from the unit.
				far := mapping.Start + 5*hostarch.PageSize
				if got := writeAllocates(ctx, t, memMgr, mapping, far); got != unit {
					t.Errorf("the write to %#x allocated %d bytes, want %d", far, got, unit)
				}
				if got, want := allocatedIn(memMgr, mapping), uint64(mapping.End-low)+unit; got != want {
					t.Errorf("the mapping has %d bytes allocated, want %d", got, want)
				}
			})
			t.Run("a run up", func(t *testing.T) {
				ctx, memMgr := hugeTestMemoryManager(t, homes)
				// 1.5 MiB from a 2 MiB boundary, which holds no huge page.
				mapping := mapPrivateAt(ctx, t, memMgr, 0x10200000, 3<<19)
				next := mapping.Start
				want := uint64(unit)
				for next < mapping.End {
					if left := uint64(mapping.End - next); want > left {
						want = left
					}
					if got := writeAllocates(ctx, t, memMgr, mapping, next); got != want {
						t.Fatalf("the write to %#x allocated %d bytes, want %d", next, got, want)
					}
					next += hostarch.Addr(want)
					want *= 2
				}
			})
			t.Run("huge pages", func(t *testing.T) {
				ctx, memMgr := hugeTestMemoryManager(t, homes)
				// 8 MiB from 0x123000 into a 2 MiB: three whole huge pages,
				// and base pages before and after them.
				mapping := mapPrivateAt(ctx, t, memMgr, 0x10123000, 8<<20)
				inside := mapping.Start.HugeRoundDown() + 2*hostarch.HugePageSize + 5*hostarch.PageSize
				if got := writeAllocates(ctx, t, memMgr, mapping, inside); got != hostarch.HugePageSize {
					t.Errorf("the write to %#x allocated %d bytes, want a huge page", inside, got)
				}
				// The base pages before the first huge page start from the
				// unit.
				head := (mapping.Start+unit)&^(unit-1) + hostarch.PageSize
				if got := writeAllocates(ctx, t, memMgr, mapping, head); got != unit {
					t.Errorf("the write to %#x allocated %d bytes, want %d", head, got, unit)
				}
				// The next huge page, and the base pages after it, which
				// continue the run up from it with the 2 MiB around them.
				end, _ := inside.HugeRoundUp()
				for page := end; page < mapping.End; page += hostarch.HugePageSize {
					want := uint64(min(hostarch.HugePageSize, mapping.End-page))
					if got := writeAllocates(ctx, t, memMgr, mapping, page); got != want {
						t.Errorf("the write to %#x allocated %d bytes, want %d", page, got, want)
					}
				}
			})
		})
	}
}

// anonAllocRange starts from the unit around ar, continues a run up or down
// with twice its pages, up to a huge page, and leaves a window that would
// overflow as it is.
func TestAnonAllocRange(t *testing.T) {
	const unitPages = anonAllocUnit / hostarch.PageSize
	const hugePages = hostarch.HugePageSize / hostarch.PageSize
	page := func(addr hostarch.Addr) hostarch.AddrRange {
		return hostarch.AddrRange{Start: addr, End: addr + hostarch.PageSize}
	}
	for _, tc := range []struct {
		name             string
		runStart, runEnd hostarch.Addr
		runPages         uintptr
		ar               hostarch.AddrRange
		want             hostarch.AddrRange
		wantPages        uintptr
	}{
		{
			name:      "no run",
			ar:        page(0x12345000),
			want:      hostarch.AddrRange{Start: 0x12344000, End: 0x12348000},
			wantPages: unitPages,
		},
		{
			name:      "up",
			runStart:  0x12340000,
			runEnd:    0x12348000,
			runPages:  8,
			ar:        page(0x12348000),
			want:      hostarch.AddrRange{Start: 0x12348000, End: 0x12358000},
			wantPages: 16,
		},
		{
			name:      "down",
			runStart:  0x12340000,
			runEnd:    0x12348000,
			runPages:  8,
			ar:        page(0x1233f000),
			want:      hostarch.AddrRange{Start: 0x12330000, End: 0x12340000},
			wantPages: 16,
		},
		{
			name:      "up to a huge page",
			runStart:  0x12000000,
			runEnd:    0x12200000,
			runPages:  hugePages,
			ar:        page(0x12200000),
			want:      hostarch.AddrRange{Start: 0x12200000, End: 0x12400000},
			wantPages: hugePages,
		},
		{
			name:      "ar longer than the run allows",
			runStart:  0x12340000,
			runEnd:    0x12348000,
			runPages:  1,
			ar:        hostarch.AddrRange{Start: 0x12348000, End: 0x12350000},
			want:      hostarch.AddrRange{Start: 0x12348000, End: 0x12350000},
			wantPages: 2,
		},
		{
			name:      "elsewhere",
			runStart:  0x12340000,
			runEnd:    0x12348000,
			runPages:  64,
			ar:        page(0x12350000),
			want:      hostarch.AddrRange{Start: 0x12350000, End: 0x12354000},
			wantPages: unitPages,
		},
		{
			name:      "up past the top",
			runStart:  ^hostarch.Addr(0) - 0x2ffff,
			runEnd:    ^hostarch.Addr(0) - 0x1fff,
			runPages:  16,
			ar:        hostarch.AddrRange{Start: ^hostarch.Addr(0) - 0x1fff, End: ^hostarch.Addr(0) - 0xfff},
			want:      hostarch.AddrRange{Start: ^hostarch.Addr(0) - 0x1fff, End: ^hostarch.Addr(0) - 0xfff},
			wantPages: 32,
		},
		{
			name:      "down past zero",
			runStart:  0x2000,
			runEnd:    0x10000,
			runPages:  16,
			ar:        page(0x1000),
			want:      page(0x1000),
			wantPages: 32,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := vma{allocRunStart: uintptr(tc.runStart), allocRunEnd: uintptr(tc.runEnd), allocRunPages: tc.runPages}
			got, gotPages := anonAllocRange(&v, tc.ar)
			if got != tc.want || gotPages != tc.wantPages {
				t.Errorf("anonAllocRange(%#v) = %#v, %d; want %#v, %d", tc.ar, got, gotPages, tc.want, tc.wantPages)
			}
		})
	}
}
