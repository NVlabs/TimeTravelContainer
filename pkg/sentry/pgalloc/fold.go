// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package pgalloc

import (
	"errors"
	"fmt"

	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/safemem"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
)

// Folding.
//
// A fork leaves an address space's private pages in more than one home: a
// write while the fork shares a page puts the copy in another layer of its
// block, at the same slot, and a fork that writes puts its copies in its own
// homes while the pages it did not write stay in its parent's. Once the pages
// that kept them apart are gone, a fold moves the address space's private
// pages into one home, at their slots, so that they are in address order
// again. A page moves with its identity and version, as its content does not
// change. See g3doc/proposals/ttc_address_ordered_memory.md.

// ErrNotMovable is returned by MovePages when something besides its caller
// holds a page of the range it is asked to move.
var ErrNotMovable = errors.New("pages are held by others")

// errHomeOwned is returned by AdoptHome for a home chunk that has an owner.
var errHomeOwned = errors.New("home chunk has an owner")

// Movable returns true if MovePages may move fr's pages: each has one
// reference, no device uses it for DMA, and none is still to be loaded.
func (f *MemoryFile) Movable(fr memmap.FileRange) bool {
	f.mu.Lock()
	unique := f.hasUniqueRefLocked(fr)
	f.mu.Unlock()
	return unique && !f.DMAPinned(fr) && len(f.pendingPageLoads(fr)) == 0
}

// MovePages moves the pages of src, of which its caller holds the only
// reference, to dst, free slots of a home chunk: it allocates dst as
// AllocateAt does, copies src's contents into it, and gives it src's
// identities and versions, 2 MiB pages staying 2 MiB pages where dst is
// aligned as src is. A page of src that the host holds none of, as one that
// madvise discarded, is left a hole in dst, which reads as zeroes as src's
// does: copying it would make the host allocate it on both sides. A 2 MiB
// page, which dst holds whole, is left a hole if the host holds none of it.
// The caller then holds dst, with one reference, as it held src, which it
// must DecRef once it no longer maps it.
//
// It allocates nothing, and returns ErrNotMovable, if anything else holds a
// page of src (see Movable); and ErrSlotsInUse if a slot of dst is in use.
//
// Preconditions:
//   - src and dst are page-aligned, of the same length, not empty; dst is in
//     one home chunk.
//   - Nothing writes src while MovePages copies it: its caller's own mappings
//     of it are not writable.
func (f *MemoryFile) MovePages(src, dst memmap.FileRange) error {
	if !src.WellFormed() || src.Length() == 0 || src.Length() != dst.Length() ||
		!hostarch.IsPageAligned(src.Start) || !hostarch.IsPageAligned(src.End) || !hostarch.IsPageAligned(dst.Start) {
		panic(fmt.Sprintf("invalid page move %v to %v", src, dst))
	}
	if !f.Movable(src) {
		return ErrNotMovable
	}
	f.mu.Lock()
	// A 2 MiB page that the move takes in part is base pages from now on, in
	// both places.
	f.splitPartlyCoveredHugePagesLocked(src)
	huge := hostarch.HugePageOffset(src.Start) == hostarch.HugePageOffset(dst.Start) && f.isHugeLocked(src)
	opts := AllocOpts{Huge: huge, LogicalHugePages: huge, callerIdentities: true}
	if kind, memCgID, ok := f.accountingAtLocked(src.Start); ok {
		opts.Kind, opts.MemCgID = kind, memCgID
	}
	// 2 MiB pages read through their home's huge view, with one page table
	// entry each.
	srcs, viewed := safemem.BlockSeq{}, false
	if huge {
		srcs, viewed = f.hugeMappingLocked(src)
	}
	f.mu.Unlock()
	if data, ok := f.dataRanges(src); ok && (len(data) != 1 || data[0] != src) {
		if huge {
			return f.movePagesSparseHuge(src, dst, data, opts)
		}
		return f.movePagesSparse(src, dst, data, opts)
	}
	var lease memmap.InternalMappingLease
	if !viewed {
		var err error
		if srcs, lease, err = f.MapInternalWithLease(src, hostarch.Read); err != nil {
			return err
		}
	}
	reader := safemem.BlockSeqReader{Blocks: srcs}
	opts.ReaderFunc = reader.ReadToBlocks
	fr, err := f.AllocateAt(dst, opts)
	if lease != nil {
		lease.Release()
	}
	if err != nil {
		if fr.Length() != 0 {
			f.DecRef(fr)
		}
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.moveIdentitiesLocked(src, dst)
	return nil
}

// dataRanges returns the ranges of fr's pages that hold data: those that the
// host holds or has swapped out, and not holes. ok is false if f cannot tell.
func (f *MemoryFile) dataRanges(fr memmap.FileRange) ([]memmap.FileRange, bool) {
	if f.file == nil || f.backing != nil {
		return nil, false
	}
	fd := int(f.file.Fd())
	// A range that the host holds whole, in its cache or swapped out, as
	// most are, is counted without lseek(2), which takes the file's lock,
	// that its releases (fallocate(2)) hold for milliseconds, and whose
	// SEEK_HOLE goes on through the data past fr.
	if noHoleCount.Load() == 0 {
		if cached, evicted, err := hostCachestat(fd, fr); err == nil && cached+evicted >= fr.Length()/hostarch.PageSize {
			return []memmap.FileRange{fr}, true
		}
	}
	data, err := hostDataRanges(fd, fr)
	return data, err == nil
}

// movePagesSparse is MovePages for src, of whose pages only those of data hold
// data: it allocates dst, as AllocateAt does, and copies the pages of data
// alone into it. Where src has holes, so does dst: AllocateAt zeroes in place
// what the host still holds of slots that pages freed before, and that is
// punched out there, but for the page in each 2 MiB that AllocateAt commits
// so that the host commits no huge page around it.
func (f *MemoryFile) movePagesSparse(src, dst memmap.FileRange, data []memmap.FileRange, opts AllocOpts) error {
	fr, err := f.AllocateAt(dst, opts)
	if err != nil {
		if fr.Length() != 0 {
			f.DecRef(fr)
		}
		return err
	}
	for _, from := range data {
		to := memmap.FileRange{Start: dst.Start + (from.Start - src.Start), End: dst.Start + (from.End - src.Start)}
		srcs, err := f.MapInternal(from, hostarch.Read)
		if err == nil {
			var dsts safemem.BlockSeq
			if dsts, err = f.MapInternal(to, hostarch.Write); err == nil {
				_, err = safemem.CopySeq(dsts, srcs)
			}
		}
		if err != nil {
			f.DecRef(dst)
			return err
		}
	}
	if held, ok := f.dataRanges(dst); ok {
		moved := make([]memmap.FileRange, len(data))
		for i, from := range data {
			moved[i] = memmap.FileRange{Start: dst.Start + (from.Start - src.Start), End: dst.Start + (from.End - src.Start)}
		}
		var guards []memmap.FileRange
		if f.opts.AdviseNoHugepage {
			for start := dst.Start; start < dst.End; start = hostarch.HugePageRoundDown(start) + hostarch.HugePageSize {
				guards = append(guards, memmap.FileRange{Start: start, End: start + hostarch.PageSize})
			}
		}
		for _, hole := range subtractFileRanges(subtractFileRanges(held, moved), guards) {
			f.Decommit(hole)
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.moveIdentitiesLocked(src, dst)
	return nil
}

// movePagesSparseHuge is movePagesSparse for src of 2 MiB pages, which dst
// takes as 2 MiB pages, one at a time. A 2 MiB page of which data holds some
// is read with pread(2), which reads its holes as zeroes and leaves them
// unallocated in src, and is written whole, as AllocateAt commits a 2 MiB page
// whole. One of which it holds none is a hole in dst too: it is punched out
// as soon as it is allocated, so that the host holds one such page at most.
func (f *MemoryFile) movePagesSparseHuge(src, dst memmap.FileRange, data []memmap.FileRange, opts AllocOpts) error {
	for off := uint64(0); off < src.Length(); off += hostarch.HugePageSize {
		from := memmap.FileRange{Start: src.Start + off, End: src.Start + off + hostarch.HugePageSize}
		to := memmap.FileRange{Start: dst.Start + off, End: dst.Start + off + hostarch.HugePageSize}
		for len(data) != 0 && data[0].End <= from.Start {
			data = data[1:]
		}
		held := len(data) != 0 && data[0].Start < from.End
		pageOpts := opts
		if held {
			r, ok := f.HoleReader([]memmap.FileRange{from})
			if !ok {
				if off != 0 {
					f.DecRef(memmap.FileRange{Start: dst.Start, End: to.Start})
				}
				return fmt.Errorf("pages %v cannot be read", from)
			}
			pageOpts.ReaderFunc = r
		}
		fr, err := f.AllocateAt(to, pageOpts)
		if err != nil {
			if fr.Length() != 0 {
				f.DecRef(fr)
			}
			if off != 0 {
				f.DecRef(memmap.FileRange{Start: dst.Start, End: to.Start})
			}
			return err
		}
		if !held {
			f.Decommit(to)
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.moveIdentitiesLocked(src, dst)
	return nil
}

// subtractFileRanges returns the parts of rs in none of sub. Both are sorted
// and disjoint, and so is what it returns.
func subtractFileRanges(rs, sub []memmap.FileRange) []memmap.FileRange {
	var out []memmap.FileRange
	j := 0
	for _, r := range rs {
		for j < len(sub) && sub[j].End <= r.Start {
			j++
		}
		start := r.Start
		for k := j; k < len(sub) && sub[k].Start < r.End; k++ {
			if sub[k].Start > start {
				out = append(out, memmap.FileRange{Start: start, End: sub[k].Start})
			}
			start = max(start, sub[k].End)
		}
		if start < r.End {
			out = append(out, memmap.FileRange{Start: start, End: r.End})
		}
	}
	return out
}

// moveIdentitiesLocked gives dst the identities and versions of src, which has
// the same length. A page of src without an identity leaves its counterpart
// in dst the one it has.
//
// Preconditions: f.mu must be locked.
func (f *MemoryFile) moveIdentitiesLocked(src, dst memmap.FileRange) {
	aligned := hostarch.HugePageOffset(src.Start) == hostarch.HugePageOffset(dst.Start)
	for _, run := range f.logicalPageRangesLocked(src) {
		start := dst.Start + (run.Range.Start - src.Start)
		f.setLogicalPagesLocked(memmap.FileRange{Start: start, End: start + run.Range.Length()}, logicalPageInfo{
			Allocator:            run.First.Allocator,
			FirstSequence:        run.First.Sequence,
			VersionAllocator:     run.FirstVersion.Allocator,
			FirstVersionSequence: run.FirstVersion.Sequence,
			Huge:                 run.Huge && aligned,
		})
	}
}

// SetFoldNotify has f call fn when references that others held on its pages
// go, as a capture's do when it is closed, so that address spaces may then hold
// them alone and fold them.
func (f *MemoryFile) SetFoldNotify(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.foldNotify = fn
}

// notifyFold calls the function that SetFoldNotify set, if any.
func (f *MemoryFile) notifyFold() {
	f.mu.Lock()
	fn := f.foldNotify
	f.mu.Unlock()
	if fn != nil {
		fn()
	}
}

// FreeSlots returns the parts of fr, in a home chunk, that AllocateAt may
// allocate: those no page uses.
func (f *MemoryFile) FreeSlots(fr memmap.FileRange) []memmap.FileRange {
	f.mu.Lock()
	defer f.mu.Unlock()
	var free []memmap.FileRange
	f.homeRefsLocked(fr, func(run memmap.FileRange, refs uint64) bool {
		if refs == 0 {
			free = append(free, run)
		}
		return true
	})
	return free
}

// AdoptHome makes owner the owner of home, a home chunk that has none, an
// orphan, so that owner places its pages there; see ReserveHome.
func (f *MemoryFile) AdoptHome(owner HomeOwner, home memmap.FileRange) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	i := home.Start / chunkSize
	hc := f.homes[i]
	if hc == nil {
		return fmt.Errorf("AdoptHome(%v): not a home chunk", home)
	}
	if hc.owner != 0 {
		return errHomeOwned
	}
	hc.owner = owner
	for j, free := range f.freeHomes {
		if free == i {
			f.freeHomes = append(f.freeHomes[:j], f.freeHomes[j+1:]...)
			break
		}
	}
	return nil
}
