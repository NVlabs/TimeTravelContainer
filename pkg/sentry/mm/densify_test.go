// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package mm

import (
	"testing"

	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/pgalloc"
	"gvisor.dev/gvisor/pkg/sentry/platform"
	"gvisor.dev/gvisor/pkg/usermem"
)

// pressureAddressSpace is an AddressSpace whose platform is short of host
// mappings.
type pressureAddressSpace struct {
	platform.AddressSpace
}

// MappingPressure implements platform.MappingPressure.MappingPressure.
func (pressureAddressSpace) MappingPressure() bool {
	return true
}

// A fork that writes scattered pages of 2 MiB that it shares with its parent
// leaves its copies and the shared pages interleaved, a pma and a host
// mapping each. Under mapping pressure, once more than 16 pmas map the 2 MiB,
// a write copies all of it: one pma, which the host maps with one mapping.
// The fork reads what it wrote and what it shared, and its parent what it
// had.
func TestDensifyUnderMappingPressure(t *testing.T) {
	for _, pressure := range []bool{false, true} {
		t.Run(map[bool]string{false: "no pressure", true: "pressure"}[pressure], func(t *testing.T) {
			ctx, parent := homeTestMemoryManager(t, false)
			defer parent.DecUsers(ctx)
			addr := mapPrivate(ctx, t, parent, 2*hostarch.HugePageSize)
			block := hostarch.AddrRange{Start: (addr + hostarch.HugePageSize - 1).HugeRoundDown()}
			block.End = block.Start + hostarch.HugePageSize
			const pages = hostarch.HugePageSize / hostarch.PageSize
			writePagesInRandomOrder(ctx, t, parent, block.Start, pages, 1)
			child, err := cloneMemoryManagerMetadata(ctx, parent)
			if err != nil {
				t.Fatalf("cloneMemoryManagerMetadata: %v", err)
			}
			defer child.DecUsers(ctx)
			as := child.as
			if pressure {
				child.as = pressureAddressSpace{as}
			}
			before := densifiedBlocks.Load()
			// Every fourth page, which leaves the copies apart.
			for page := 0; page < pages; page += 4 {
				if _, err := child.CopyOut(ctx, block.Start+hostarch.Addr(page)*hostarch.PageSize, []byte{2}, usermem.IOOpts{}); err != nil {
					t.Fatalf("writing page %d: %v", page, err)
				}
			}
			child.as = as
			n := countPMAs(child, block)
			densified := densifiedBlocks.Load() - before
			if pressure && (n != 1 || densified != 1) {
				t.Errorf("under mapping pressure, %d pmas map the 2 MiB, and %d blocks were copied whole; want 1 and 1", n, densified)
			}
			if !pressure && (n < densifyMinPMAs || densified != 0) {
				t.Errorf("without mapping pressure, %d pmas map the 2 MiB, and %d blocks were copied whole; want copies apart and none", n, densified)
			}
			if pressure {
				checkAddressOrdered(t, child, block.Start, pages)
			}
			for page := 0; page < pages; page++ {
				pageAddr := block.Start + hostarch.Addr(page)*hostarch.PageSize
				want := byte(1)
				if page%4 == 0 {
					want = 2
				}
				var b [1]byte
				if _, err := child.CopyIn(ctx, pageAddr, b[:], usermem.IOOpts{}); err != nil || b[0] != want {
					t.Fatalf("the fork reads %d from page %d (%v), want %d", b[0], page, err, want)
				}
				if _, err := parent.CopyIn(ctx, pageAddr, b[:], usermem.IOOpts{}); err != nil || b[0] != 1 {
					t.Fatalf("the parent reads %d from page %d (%v), want 1", b[0], page, err)
				}
			}
			// Its pages are its own: a write takes them over in place.
			if _, err := child.CopyOut(ctx, block.Start+hostarch.PageSize, []byte{3}, usermem.IOOpts{}); err != nil {
				t.Fatal(err)
			}
			if pressure {
				checkAddressOrdered(t, child, block.Start, pages)
			}
		})
	}
}

// storeAtUnmapAddressSpace is an AddressSpace short of host mappings, as
// pressureAddressSpace is, that writes b to the page of mf at off, the page
// it maps at addr, when it is first asked to unmap addr: as another thread's
// stores through the mapping land until it is gone.
type storeAtUnmapAddressSpace struct {
	platform.AddressSpace
	mf     *pgalloc.MemoryFile
	addr   hostarch.Addr
	off    uint64
	b      byte
	stored bool
	err    error
}

// MappingPressure implements platform.MappingPressure.MappingPressure.
func (*storeAtUnmapAddressSpace) MappingPressure() bool {
	return true
}

// Unmap implements platform.AddressSpace.Unmap.
func (as *storeAtUnmapAddressSpace) Unmap(addr hostarch.Addr, length uint64) {
	if !as.stored && addr <= as.addr && uint64(as.addr-addr) < length {
		as.stored = true
		dsts, err := as.mf.MapInternal(memmap.FileRange{Start: as.off, End: as.off + hostarch.PageSize}, hostarch.Write)
		if err != nil {
			as.err = err
		} else {
			dsts.Head().ToSlice()[0] = as.b
		}
	}
	if as.AddressSpace != nil {
		as.AddressSpace.Unmap(addr, length)
	}
}

// A write that copies 2 MiB whole under mapping pressure copies the pages that
// the fork holds alone too, which its AddressSpace maps writable: it unmaps
// them before it reads them, so that the copy holds what another thread
// stored to them until then. It unmapped them only once it had copied them,
// and a store that landed in between went with the original: a counter that
// one thread incremented, while another wrote elsewhere in the 2 MiB, went
// backwards.
func TestDensifyCopiesStoresUntilUnmapped(t *testing.T) {
	ctx, parent := homeTestMemoryManager(t, false)
	defer parent.DecUsers(ctx)
	addr := mapPrivate(ctx, t, parent, 2*hostarch.HugePageSize)
	block := hostarch.AddrRange{Start: (addr + hostarch.HugePageSize - 1).HugeRoundDown()}
	block.End = block.Start + hostarch.HugePageSize
	const pages = hostarch.HugePageSize / hostarch.PageSize
	writePagesInRandomOrder(ctx, t, parent, block.Start, pages, 1)
	child, err := cloneMemoryManagerMetadata(ctx, parent)
	if err != nil {
		t.Fatalf("cloneMemoryManagerMetadata: %v", err)
	}
	defer child.DecUsers(ctx)
	// The fork's own copy of the first page, the counter, which it writes.
	if _, err := child.CopyOut(ctx, block.Start, []byte{2}, usermem.IOOpts{}); err != nil {
		t.Fatal(err)
	}
	as := &storeAtUnmapAddressSpace{
		AddressSpace: child.as,
		mf:           child.mf,
		addr:         block.Start,
		off:          fileOffsetAt(t, child, block.Start),
		b:            3,
	}
	child.as = as
	// Every fourth page after it, until a write copies the 2 MiB.
	before := densifiedBlocks.Load()
	for page := 4; page < pages && densifiedBlocks.Load() == before; page += 4 {
		if _, err := child.CopyOut(ctx, block.Start+hostarch.Addr(page)*hostarch.PageSize, []byte{2}, usermem.IOOpts{}); err != nil {
			t.Fatalf("writing page %d: %v", page, err)
		}
	}
	child.as = as.AddressSpace
	if densifiedBlocks.Load() == before {
		t.Fatal("no write copied the 2 MiB whole")
	}
	if !as.stored || as.err != nil {
		t.Fatalf("the counter's page was unmapped %t, stored to: %v", as.stored, as.err)
	}
	var b [1]byte
	if _, err := child.CopyIn(ctx, block.Start, b[:], usermem.IOOpts{}); err != nil || b[0] != 3 {
		t.Fatalf("the counter reads %d (%v) after the copy, want the 3 stored before its page was unmapped", b[0], err)
	}
}
