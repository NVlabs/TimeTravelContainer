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
			t.Run("runs in turn", func(t *testing.T) {
				ctx, memMgr := hugeTestMemoryManager(t, homes)
				// 8 MiB from 0x123000 into a 2 MiB, as above, which threads
				// touch at once, each its own part, faulting in turn: one
				// runs up through the base pages before the first huge
				// page, one down from the top through those after the last,
				// and others fault the huge pages between. Each run doubles
				// as if it were alone.
				mapping := mapPrivateAt(ctx, t, memMgr, 0x10123000, 8<<20)
				headEnd, _ := mapping.Start.HugeRoundUp()
				tailStart := mapping.End.HugeRoundDown()
				up := (mapping.Start + unit) &^ (unit - 1)
				upWant := uint64(unit)
				down := mapping.End
				downWant := uint64(mapping.End - (mapping.End-1)&^(unit-1))
				huge := headEnd
				for up < headEnd || down > tailStart {
					if up < headEnd {
						want := min(upWant, uint64(headEnd-up))
						if got := writeAllocates(ctx, t, memMgr, mapping, up); got != want {
							t.Errorf("the write to %#x allocated %d bytes, want %d", up, got, want)
						}
						up += hostarch.Addr(want)
						upWant *= 2
					}
					if down > tailStart {
						page := down - hostarch.PageSize
						want := min(downWant, uint64(down-tailStart))
						if got := writeAllocates(ctx, t, memMgr, mapping, page); got != want {
							t.Errorf("the write to %#x allocated %d bytes, want %d", page, got, want)
						}
						down -= hostarch.Addr(want)
						downWant = 2 * max(downWant, unit)
					}
					if huge < tailStart {
						page := huge + 7*hostarch.PageSize
						if got := writeAllocates(ctx, t, memMgr, mapping, page); got != hostarch.HugePageSize {
							t.Errorf("the write to %#x allocated %d bytes, want a huge page", page, got)
						}
						huge += hostarch.HugePageSize
					}
				}
			})
			t.Run("runs end with their vma", func(t *testing.T) {
				ctx, memMgr := hugeTestMemoryManager(t, homes)
				write := func(mapping hostarch.AddrRange, page hostarch.Addr, want uint64) {
					t.Helper()
					if got := writeAllocates(ctx, t, memMgr, mapping, page); got != want {
						t.Errorf("the write to %#x allocated %d bytes, want %d", page, got, want)
					}
				}
				// Mappings of 512 KiB, in 2 MiBs that hold no huge page of
				// them. One whose bottom and top are allocated, made
				// read-only, a vma of its own, and then others mapped just
				// below and above it: writes next to its memory continue no
				// run.
				middle := mapPrivateAt(ctx, t, memMgr, 0x10280000, 512<<10)
				write(middle, middle.Start, unit)
				write(middle, middle.End-hostarch.PageSize, unit)
				if err := memMgr.MProtect(middle.Start, uint64(middle.Length()), hostarch.Read, false /* growsDown */); err != nil {
					t.Fatalf("MProtect: %v", err)
				}
				lower := mapPrivateAt(ctx, t, memMgr, middle.Start-512<<10, 512<<10)
				upper := mapPrivateAt(ctx, t, memMgr, middle.End, 512<<10)
				write(lower, lower.End-hostarch.PageSize, unit)
				write(upper, upper.Start, unit)
				// Two with a hole between them, whose gap spans it: the
				// memory of one, past the hole, continues no run of the
				// other.
				low := mapPrivateAt(ctx, t, memMgr, 0x10600000, 512<<10)
				high := mapPrivateAt(ctx, t, memMgr, 0x10700000, 512<<10)
				write(high, high.Start, unit)
				write(low, low.End-hostarch.PageSize, unit)
				write(high, high.Start+unit, 2*unit)
				low2 := mapPrivateAt(ctx, t, memMgr, 0x10a00000, 512<<10)
				high2 := mapPrivateAt(ctx, t, memMgr, 0x10b00000, 512<<10)
				write(low2, low2.End-hostarch.PageSize, unit)
				write(high2, high2.Start, unit)
				// Mappings of 64 KiB, in another 2 MiB, whose units hold
				// memory of others across a hole of a page: one starting 12
				// KiB into a unit, above one ending 8 KiB into it, whose top
				// is allocated, and one ending 4 KiB into a unit, below one
				// starting 8 KiB into it, whose bottom is.
				w1 := mapPrivateAt(ctx, t, memMgr, 0x11682000-64<<10, 64<<10)
				write(w1, w1.End-hostarch.PageSize, 2*hostarch.PageSize)
				v1 := mapPrivateAt(ctx, t, memMgr, 0x11683000, 64<<10)
				write(v1, v1.Start, hostarch.PageSize)
				w2 := mapPrivateAt(ctx, t, memMgr, 0x116c2000, 64<<10)
				write(w2, w2.Start, 2*hostarch.PageSize)
				v2 := mapPrivateAt(ctx, t, memMgr, 0x116c1000-64<<10, 64<<10)
				write(v2, v2.End-hostarch.PageSize, hostarch.PageSize)
				// One split by madvise, which leaves its pmas whole: the run
				// is what lies in the faulting vma.
				split := mapPrivateAt(ctx, t, memMgr, 0x10e80000, 512<<10)
				write(split, split.Start, unit)
				write(split, split.Start+unit, 2*unit)
				if err := memMgr.SetDontFork(split.Start+10*hostarch.PageSize, uint64(split.Length()-10*hostarch.PageSize), true); err != nil {
					t.Fatalf("SetDontFork: %v", err)
				}
				// 8 KiB of the run lie in the upper vma, which allows 24
				// KiB, ending on a unit boundary.
				write(split, split.Start+3*unit, 2*unit)
				// And a run down, split 8 KiB below its second allocation.
				split = mapPrivateAt(ctx, t, memMgr, 0x11280000, 512<<10)
				write(split, split.End-hostarch.PageSize, unit)
				write(split, split.End-unit-hostarch.PageSize, 2*unit)
				if err := memMgr.SetDontFork(split.Start, uint64(split.Length()-10*hostarch.PageSize), true); err != nil {
					t.Fatalf("SetDontFork: %v", err)
				}
				write(split, split.End-3*unit-hostarch.PageSize, 2*unit)
			})
			t.Run("holes end runs", func(t *testing.T) {
				ctx, memMgr := hugeTestMemoryManager(t, homes)
				// 512 KiB in a 2 MiB that holds no huge page of it, with
				// memory allocated at each end, and runs starting a unit
				// away from it, up from the bottom and down from the top.
				mapping := mapPrivateAt(ctx, t, memMgr, 0x10280000, 512<<10)
				write := func(page hostarch.Addr, want uint64) {
					t.Helper()
					if got := writeAllocates(ctx, t, memMgr, mapping, page); got != want {
						t.Errorf("the write to %#x allocated %d bytes, want %d", page, got, want)
					}
				}
				write(mapping.Start, unit)
				write(mapping.End-hostarch.PageSize, unit)
				up := mapping.Start + 2*unit
				write(up, unit)
				write(up+unit, 2*unit)
				down := mapping.End - 2*unit
				write(down-hostarch.PageSize, unit)
				write(down-unit-hostarch.PageSize, 2*unit)
			})
			t.Run("joins", func(t *testing.T) {
				ctx, memMgr := hugeTestMemoryManager(t, homes)
				write := func(mapping hostarch.AddrRange, page hostarch.Addr, want uint64) {
					t.Helper()
					if got := writeAllocates(ctx, t, memMgr, mapping, page); got != want {
						t.Errorf("the write to %#x allocated %d bytes, want %d", page, got, want)
					}
				}
				merged := func(low, high hostarch.AddrRange) {
					t.Helper()
					memMgr.mappingMu.RLock()
					defer memMgr.mappingMu.RUnlock()
					if vseg := memMgr.vmas.FindSegment(low.Start); !vseg.Ok() || !vseg.Range().IsSupersetOf(hostarch.AddrRange{Start: low.Start, End: high.End}) {
						t.Fatalf("%v and %v are not one vma", low, high)
					}
				}
				// python's 16 KiB chunk for a thread's frames, which it
				// uses from the bottom, and the next thread's stack, which
				// musl maps right below it, and which merges with it: the
				// write to the stack's top allocates its unit, clipped at
				// the top, and those down from there twice as much each,
				// as on a stack of its own.
				chunk := mapPrivateAt(ctx, t, memMgr, 0x102e3000, 16<<10)
				write(chunk, chunk.Start, hostarch.PageSize)
				stack := mapPrivateAt(ctx, t, memMgr, chunk.Start-1<<20, 1<<20)
				merged(stack, chunk)
				// A fork's child too.
				child, err := memMgr.Fork(ctx)
				if err != nil {
					t.Fatalf("Fork: %v", err)
				}
				if got, want := writeAllocates(ctx, t, child, stack, stack.End-hostarch.PageSize), uint64(3*hostarch.PageSize); got != want {
					t.Errorf("the child's write to %#x allocated %d bytes, want %d", stack.End-hostarch.PageSize, got, want)
				}
				child.DecUsers(ctx)
				write(stack, stack.End-hostarch.PageSize, 3*hostarch.PageSize)
				low := (stack.End - 1) &^ (unit - 1)
				for _, want := range []uint64{2 * unit, 4 * unit} {
					write(stack, low-hostarch.PageSize, want)
					low -= hostarch.Addr(want)
				}
				// A heap that grows by mappings merged from above, as brk's
				// does: its run up goes on into them.
				heap := mapPrivateAt(ctx, t, memMgr, 0x10600000, 64<<10)
				write(heap, heap.Start, unit)
				write(heap, heap.Start+unit, 2*unit)
				write(heap, heap.Start+3*unit, unit)
				grown := mapPrivateAt(ctx, t, memMgr, heap.End, 1<<20)
				merged(heap, grown)
				write(grown, grown.Start, 5*unit)
				// Above a join, a run down goes on as in any vma.
				write(grown, grown.End-hostarch.PageSize, unit)
				write(grown, grown.End-unit-hostarch.PageSize, 2*unit)
			})
		})
	}
}

// anonAllocWindow takes the unit around ar, or, where that unit reaches a
// run of memory allocated next to the gap, below or above it, from the gap's
// edge as much as the run plus a unit, up to a huge page, ending on a unit
// boundary, and leaves a window that would pass the top or zero as it is.
func TestAnonAllocWindow(t *testing.T) {
	page := func(addr hostarch.Addr) hostarch.AddrRange {
		return hostarch.AddrRange{Start: addr, End: addr + hostarch.PageSize}
	}
	for _, tc := range []struct {
		name         string
		ar, gap      hostarch.AddrRange
		below, above hostarch.Addr
		want         hostarch.AddrRange
	}{
		{
			name: "no run",
			ar:   page(0x12345000),
			gap:  hostarch.AddrRange{Start: 0x12300000, End: 0x12400000},
			want: hostarch.AddrRange{Start: 0x12344000, End: 0x12348000},
		},
		{
			name:  "up",
			ar:    page(0x12348000),
			gap:   hostarch.AddrRange{Start: 0x12348000, End: 0x12400000},
			below: 0x8000,
			want:  hostarch.AddrRange{Start: 0x12348000, End: 0x12354000},
		},
		{
			name:  "up from a run not on a unit",
			ar:    page(0x12348000),
			gap:   hostarch.AddrRange{Start: 0x12348000, End: 0x12400000},
			below: 0x3000,
			want:  hostarch.AddrRange{Start: 0x12348000, End: 0x12350000},
		},
		{
			name:  "up within the unit",
			ar:    page(0x1234a000),
			gap:   hostarch.AddrRange{Start: 0x12348000, End: 0x12400000},
			below: 0x4000,
			want:  hostarch.AddrRange{Start: 0x12348000, End: 0x12350000},
		},
		{
			name:  "down",
			ar:    page(0x1233f000),
			gap:   hostarch.AddrRange{Start: 0x12300000, End: 0x12340000},
			above: 0x8000,
			want:  hostarch.AddrRange{Start: 0x12334000, End: 0x12340000},
		},
		{
			name:  "down within the unit",
			ar:    page(0x1233d000),
			gap:   hostarch.AddrRange{Start: 0x12300000, End: 0x12340000},
			above: 0x4000,
			want:  hostarch.AddrRange{Start: 0x12338000, End: 0x12340000},
		},
		{
			name:  "down from a run not on a unit",
			ar:    page(0x1233f000),
			gap:   hostarch.AddrRange{Start: 0x12300000, End: 0x12340000},
			above: 0x3000,
			want:  hostarch.AddrRange{Start: 0x12338000, End: 0x12340000},
		},
		{
			name:  "up to a huge page",
			ar:    page(0x12200000),
			gap:   hostarch.AddrRange{Start: 0x12200000, End: 0x12600000},
			below: 0x200000,
			want:  hostarch.AddrRange{Start: 0x12200000, End: 0x12400000},
		},
		{
			name:  "down to a huge page",
			ar:    page(0x123ff000),
			gap:   hostarch.AddrRange{Start: 0x12000000, End: 0x12400000},
			above: 0x1fd000,
			want:  hostarch.AddrRange{Start: 0x12200000, End: 0x12400000},
		},
		{
			name:  "ar longer than the window",
			ar:    hostarch.AddrRange{Start: 0x12348000, End: 0x12360000},
			gap:   hostarch.AddrRange{Start: 0x12348000, End: 0x12400000},
			below: 0x1000,
			want:  hostarch.AddrRange{Start: 0x12348000, End: 0x12360000},
		},
		{
			name:  "a run out of reach",
			ar:    page(0x12350000),
			gap:   hostarch.AddrRange{Start: 0x12348000, End: 0x12400000},
			below: 0x40000,
			above: 0x40000,
			want:  hostarch.AddrRange{Start: 0x12350000, End: 0x12354000},
		},
		{
			name:  "runs on both sides",
			ar:    page(0x12349000),
			gap:   hostarch.AddrRange{Start: 0x12348000, End: 0x1234c000},
			below: 0x4000,
			above: 0x8000,
			want:  hostarch.AddrRange{Start: 0x12348000, End: 0x12350000},
		},
		{
			name:  "up past the top",
			ar:    hostarch.AddrRange{Start: ^hostarch.Addr(0) - 0x1fff, End: ^hostarch.Addr(0) - 0xfff},
			gap:   hostarch.AddrRange{Start: ^hostarch.Addr(0) - 0x1fff, End: ^hostarch.Addr(0)},
			below: 0x8000,
			want:  hostarch.AddrRange{Start: ^hostarch.Addr(0) - 0x1fff, End: ^hostarch.Addr(0) - 0xfff},
		},
		{
			name:  "down past zero",
			ar:    page(0x1000),
			gap:   hostarch.AddrRange{Start: 0, End: 0x2000},
			above: 0x8000,
			want:  page(0x1000),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := anonAllocWindow(tc.ar, tc.gap, tc.below, tc.above); got != tc.want {
				t.Errorf("anonAllocWindow(%#v, %#v, %#x, %#x) = %#v, want %#v", tc.ar, tc.gap, tc.below, tc.above, got, tc.want)
			}
		})
	}
}
