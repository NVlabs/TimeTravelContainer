// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build !pagesize_64k

package pgalloc

import (
	"context"
	"slices"
	"testing"
	"time"

	"gvisor.dev/gvisor/pkg/bufcharge"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/safemem"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/usage"
)

// A MemoryFile counts a page from its allocation, in a home's slot too, until
// its release, and says when it may hold more than its commit limit.
func TestCommitLimit(t *testing.T) {
	mf := newHomeTestMemoryFile(t, 1)
	page := uint64(hostarch.PageSize)
	accounted := func(want uint64, over bool) {
		t.Helper()
		if got := mf.AccountedBytes(); got != want*page {
			t.Errorf("AccountedBytes() = %d pages, want %d", got/page, want)
		}
		if got := mf.OverCommitLimit(); got != over {
			t.Errorf("OverCommitLimit() = %t, want %t", got, over)
		}
	}
	headroom := func(want uint64, limited bool) {
		t.Helper()
		if got, gotLimited := mf.CommitHeadroom(); got != want*page || gotLimited != limited {
			t.Errorf("CommitHeadroom() = %d pages, %t, want %d, %t", got/page, gotLimited, want, limited)
		}
	}
	headroom(0, false)
	mf.SetCommitLimit(3 * page)
	accounted(0, false)
	headroom(3, true)
	fr, err := mf.Allocate(2*page, AllocOpts{Kind: usage.Anonymous})
	if err != nil {
		t.Fatal(err)
	}
	accounted(2, false)
	headroom(1, true)
	home, err := mf.ReserveHome(NewHomeOwner())
	if err != nil {
		t.Fatal(err)
	}
	slots := slotRange(home, 10, 2)
	if _, err := mf.AllocateAt(slots, AllocOpts{Kind: usage.Anonymous}); err != nil {
		t.Fatal(err)
	}
	accounted(4, true)
	headroom(0, true)
	// Freed pages count until they are released, as they stay committed, and
	// against the limit until another is set: its setter finds what they
	// freed in its next check.
	mf.DecRef(slots)
	accounted(4, true)
	waitForRelease(t, mf)
	accounted(2, true)
	headroom(0, true)
	mf.SetCommitLimit(3 * page)
	accounted(2, false)
	headroom(1, true)
	mf.SetCommitLimit(page)
	accounted(2, true)
	mf.SetCommitLimit(0)
	accounted(2, false)
	headroom(0, false)
	mf.DecRef(fr)
	waitForRelease(t, mf)
	accounted(0, false)
}

// A commit limit set from what a check found, room beyond the bytes accounted
// then, gains no room from the pages released since, whether before the limit
// is set or after: the check finds what they freed in the cgroup, as it may
// have already, or never counts them.
func TestCommitLimitFrom(t *testing.T) {
	mf := newHomeTestMemoryFile(t, 1)
	page := uint64(hostarch.PageSize)
	headroom := func(when string, want uint64, over bool) {
		t.Helper()
		if got, limited := mf.CommitHeadroom(); got != want*page || !limited {
			t.Errorf("%s: CommitHeadroom() = %d pages, %t, want %d, true", when, got/page, limited, want)
		}
		if got := mf.OverCommitLimit(); got != over {
			t.Errorf("%s: OverCommitLimit() = %t, want %t", when, got, over)
		}
	}
	allocate := func(pages uint64) memmap.FileRange {
		t.Helper()
		fr, err := mf.Allocate(pages*page, AllocOpts{Kind: usage.Anonymous})
		if err != nil {
			t.Fatal(err)
		}
		return fr
	}
	freed := allocate(8)
	mf.SetCommitLimitFrom(mf.AccountedBytes(), 4*page)
	headroom("set", 4, false)
	mf.DecRef(freed)
	waitForRelease(t, mf)
	headroom("8 pages released", 4, false)
	kept := allocate(4)
	headroom("4 pages allocated", 0, false)
	extra := allocate(1)
	headroom("5 pages allocated", 0, true)
	mf.DecRef(extra)
	waitForRelease(t, mf)

	// Released between the check and the limit.
	freed = allocate(8)
	accounted := mf.AccountedBytes()
	mf.DecRef(freed)
	waitForRelease(t, mf)
	mf.SetCommitLimitFrom(accounted, 2*page)
	headroom("set after 8 pages were released", 2, false)

	// Allocated between them.
	accounted = mf.AccountedBytes()
	more := allocate(1)
	mf.SetCommitLimitFrom(accounted, 2*page)
	headroom("set after a page was allocated", 1, false)

	// No room is a limit, not none.
	mf.SetCommitLimitFrom(0, 0)
	if got, limited := mf.CommitHeadroom(); got != 0 || !limited {
		t.Errorf("no room: CommitHeadroom() = %d, %t, want 0, true", got, limited)
	}
	mf.SetCommitLimit(0)
	mf.DecRef(kept)
	mf.DecRef(more)
}

// Bytes the Sentry holds in kernel buffers count against the commit limit,
// beyond what they were when the limit was set, which the check that set it
// saw in its cgroup: OverCommitLimit is true once they grow past the room
// that the pages leave, and the headroom shrinks as they grow. What they
// release below what they were then, which the cgroup held when it was
// checked, they hold again before it counts.
func TestKernelBytesCountAgainstTheCommitLimit(t *testing.T) {
	mf := newHomeTestMemoryFile(t, 1)
	page := uint64(hostarch.PageSize)
	headroom := func(when string, want uint64, over bool) {
		t.Helper()
		if got, limited := mf.CommitHeadroom(); got != want || !limited {
			t.Errorf("%s: CommitHeadroom() = %d bytes, %t, want %d, true", when, got, limited, want)
		}
		if got := mf.OverCommitLimit(); got != over {
			t.Errorf("%s: OverCommitLimit() = %t, want %t", when, got, over)
		}
	}
	mf.HoldKernelBytes(int64(64 * page))
	if mf.OverCommitLimit() {
		t.Errorf("64 pages held without a limit: OverCommitLimit() = true")
	}
	mf.SetCommitLimitFrom(mf.AccountedBytes(), 4*page)
	headroom("set while 64 pages are held", 4*page, false)
	mf.HoldKernelBytes(int64(3 * page))
	headroom("3 pages more held", page, false)
	fr, err := mf.Allocate(page, AllocOpts{Kind: usage.Anonymous})
	if err != nil {
		t.Fatal(err)
	}
	headroom("3 pages more held, 1 allocated", 0, false)
	mf.HoldKernelBytes(1)
	headroom("3 pages and a byte more held, 1 allocated", 0, true)
	mf.ReleaseKernelBytes(int64(3*page) + 1)
	if got, _ := mf.CommitHeadroom(); got != 3*page {
		t.Errorf("3 pages and a byte released: CommitHeadroom() = %d bytes, want %d", got, 3*page)
	}
	mf.SetCommitLimitFrom(mf.AccountedBytes(), 4*page)
	headroom("set again", 4*page, false)
	mf.ReleaseKernelBytes(int64(64 * page))
	headroom("64 pages released", 4*page, false)
	mf.HoldKernelBytes(int64(64 * page))
	headroom("64 pages held again", 4*page, false)
	mf.HoldKernelBytes(int64(4 * page))
	headroom("4 pages more held", 0, false)
	mf.HoldKernelBytes(1)
	headroom("4 pages and a byte more held", 0, true)
	mf.ReleaseKernelBytes(int64(68*page) + 1)
	mf.SetCommitLimit(0)
	if mf.OverCommitLimit() {
		t.Errorf("no limit: OverCommitLimit() = true")
	}
	mf.DecRef(fr)
}

// The buffers that a context fills count with its MemoryFile, or with none,
// not a nil one, if it has none.
func TestBufferAccounterFromContext(t *testing.T) {
	mf := newHomeTestMemoryFile(t, 1)
	ctx := context.WithValue(context.Background(), CtxMemoryFile, mf)
	if got := BufferAccounterFromContext(ctx); got != bufcharge.Accounter(mf) {
		t.Errorf("with a MemoryFile: BufferAccounterFromContext() = %v, want the MemoryFile", got)
	}
	for _, ctx := range []context.Context{context.Background(), nil} {
		if got := BufferAccounterFromContext(ctx); got != nil {
			t.Errorf("BufferAccounterFromContext(%v) = %#v, want nil", ctx, got)
		}
	}
}

// Callers about to allocate reserve what the commit limit leaves room for,
// so that those reserving at once share it, and what they reserve counts
// against the limit until they release it, once they have allocated it.
func TestReserveCommit(t *testing.T) {
	mf := newHomeTestMemoryFile(t, 1)
	page := uint64(hostarch.PageSize)
	reserve := func(want, wantReserved uint64) CommitReservation {
		t.Helper()
		r, limited := mf.ReserveCommit(want * page)
		if r.Bytes() != wantReserved*page || !limited {
			t.Errorf("ReserveCommit(%d pages) = %d pages, %t, want %d, true", want, r.Bytes()/page, limited, wantReserved)
		}
		return r
	}
	headroom := func(want uint64) {
		t.Helper()
		if got, limited := mf.CommitHeadroom(); got != want*page || !limited {
			t.Errorf("CommitHeadroom() = %d pages, %t, want %d, true", got/page, limited, want)
		}
	}
	if r, limited := mf.ReserveCommit(page); r.Bytes() != 0 || limited {
		t.Errorf("ReserveCommit() with no limit = %d, %t, want 0, false", r.Bytes(), limited)
	}
	mf.SetCommitLimit(10 * page)
	fr, err := mf.Allocate(2*page, AllocOpts{Kind: usage.Anonymous})
	if err != nil {
		t.Fatal(err)
	}
	first := reserve(5, 5)
	second := reserve(5, 3)
	third := reserve(1, 0)
	headroom(0)
	if mf.OverCommitLimit() {
		t.Errorf("OverCommitLimit() = true with 2 pages of 10 allocated and 8 reserved")
	}
	// What is reserved counts against the limit: one more page allocated
	// takes room that a reservation holds.
	extra, err := mf.Allocate(page, AllocOpts{Kind: usage.Anonymous})
	if err != nil {
		t.Fatal(err)
	}
	if !mf.OverCommitLimit() {
		t.Errorf("OverCommitLimit() = false with 3 pages of 10 allocated and 8 reserved")
	}
	// A page released counts against the limit until another is set; see
	// TestCommitLimitFrom.
	mf.DecRef(extra)
	waitForRelease(t, mf)
	if !mf.OverCommitLimit() {
		t.Errorf("OverCommitLimit() = false once the extra page was released, before the limit was set again")
	}
	mf.SetCommitLimit(10 * page)
	if mf.OverCommitLimit() {
		t.Errorf("OverCommitLimit() = true once the extra page was released and the limit set again")
	}
	// The first caller allocates what it reserved, which counts as allocated
	// pages from then on, rather than as reserved.
	allocated, err := mf.Allocate(5*page, AllocOpts{Kind: usage.Anonymous})
	if err != nil {
		t.Fatal(err)
	}
	first.Release()
	headroom(0)
	if mf.OverCommitLimit() {
		t.Errorf("OverCommitLimit() = true with 7 pages of 10 allocated and 3 reserved")
	}
	first.Release()
	headroom(0)
	second.Release()
	third.Release()
	headroom(3)
	mf.SetCommitLimit(0)
	mf.DecRef(allocated)
	mf.DecRef(fr)
	waitForRelease(t, mf)
}

// A limited allocation that would take what counts against the commit limit
// past it, at a home's slots or not, allocates nothing: not while what was
// freed, reserved or held in kernel buffers fills the limit, nor while the
// limit lets nothing be allocated. One that fits, or one with no limit, is
// allocated, as is one not limited.
func TestLimitedAllocation(t *testing.T) {
	mf := newHomeTestMemoryFile(t, 1)
	page := uint64(hostarch.PageSize)
	limited := AllocOpts{Kind: usage.Anonymous, Limited: true}
	home, err := mf.ReserveHome(NewHomeOwner())
	if err != nil {
		t.Fatal(err)
	}
	var frs []memmap.FileRange
	allocate := func(step string, pages uint64, opts AllocOpts, want error) {
		t.Helper()
		before := mf.AccountedBytes()
		fr, err := mf.Allocate(pages*page, opts)
		if err != want {
			t.Fatalf("%s: Allocate(%d pages) = %v, want %v", step, pages, err, want)
		}
		if err == nil {
			frs = append(frs, fr)
			return
		}
		if fr.Length() != 0 || mf.AccountedBytes() != before {
			t.Errorf("%s: a refused allocation returned %v, and accounted %d bytes", step, fr, mf.AccountedBytes()-before)
		}
	}
	allocateAt := func(step string, slots memmap.FileRange, want error) {
		t.Helper()
		before := mf.AccountedBytes()
		fr, err := mf.AllocateAt(slots, limited)
		if err != want {
			t.Fatalf("%s: AllocateAt(%v) = %v, want %v", step, slots, err, want)
		}
		if err == nil {
			frs = append(frs, fr)
			return
		}
		if fr.Length() != 0 || mf.AccountedBytes() != before {
			t.Errorf("%s: a refused allocation returned %v, and accounted %d bytes", step, fr, mf.AccountedBytes()-before)
		}
	}

	allocate("no limit", 64, limited, nil)
	mf.SetCommitLimitFrom(mf.AccountedBytes(), 4*page)
	allocate("3 pages of 4", 3, limited, nil)
	allocate("2 more pages", 2, limited, ErrOverCommitLimit)
	allocateAt("2 more pages in a home", slotRange(home, 0, 2), ErrOverCommitLimit)
	// The slots refused are free still.
	allocateAt("the last page, in a home", slotRange(home, 0, 1), nil)
	allocate("a page past the limit", 1, limited, ErrOverCommitLimit)
	allocate("a page past the limit, not limited", 1, AllocOpts{Kind: usage.Anonymous}, nil)
	if !mf.OverCommitLimit() {
		t.Error("OverCommitLimit() = false with 5 pages allocated of 4")
	}
	allocateAt("a page in a home, past the limit", slotRange(home, 1, 1), ErrOverCommitLimit)

	// Pages freed count until another limit is set, and pages reserved and
	// kernel bytes held until they are released.
	mf.SetCommitLimitFrom(mf.AccountedBytes(), 4*page)
	mf.DecRef(frs[len(frs)-1])
	frs = frs[:len(frs)-1]
	waitForRelease(t, mf)
	allocate("a page freed", 5, limited, ErrOverCommitLimit)
	r, _ := mf.ReserveCommit(2 * page)
	allocate("2 pages reserved", 3, limited, ErrOverCommitLimit)
	allocate("2 pages reserved, 2 allocated", 2, limited, nil)
	r.Release()
	mf.HoldKernelBytes(int64(page) + 1)
	allocate("a page and a byte held", 1, limited, ErrOverCommitLimit)
	mf.ReleaseKernelBytes(int64(page) + 1)
	allocate("a page and a byte released", 1, limited, nil)

	// A limit that lets nothing be allocated, as while the family's
	// out-of-memory killer runs, refuses every limited allocation; no limit
	// refuses none.
	mf.SetCommitLimit(1)
	allocate("a limit of 1", 1, limited, ErrOverCommitLimit)
	mf.SetCommitLimit(0)
	allocate("no limit again", 1, limited, nil)
	for _, fr := range frs {
		mf.DecRef(fr)
	}
	waitForRelease(t, mf)
}

// populatedRanges returns the ranges of mf's populated set.
func populatedRanges(mf *MemoryFile) []memmap.FileRange {
	mf.mu.Lock()
	defer mf.mu.Unlock()
	var frs []memmap.FileRange
	for _, p := range mf.populated {
		frs = append(frs, p.fr)
	}
	return frs
}

// agePopulated makes the populated ranges of mf that overlap fr seem noted
// by ago earlier.
func agePopulated(mf *MemoryFile, fr memmap.FileRange, ago time.Duration) {
	mf.mu.Lock()
	defer mf.mu.Unlock()
	for i := range mf.populated {
		if p := &mf.populated[i]; p.fr.Overlaps(fr) {
			p.noted -= int64(ago)
		}
	}
}

// The populated set merges the ranges noted, and forgets parts of them, but
// not those noted again since a lookup.
func TestPopulatedSet(t *testing.T) {
	mf := newHomeTestMemoryFile(t, 1)
	page := uint64(hostarch.PageSize)
	r := func(start, end uint64) memmap.FileRange {
		return memmap.FileRange{Start: start * page, End: end * page}
	}
	check := func(step string, want ...memmap.FileRange) {
		t.Helper()
		if got := populatedRanges(mf); !slices.Equal(got, want) {
			t.Errorf("%s: populated = %v, want %v", step, got, want)
		}
	}
	mf.mu.Lock()
	mf.notePopulatedLocked(r(0, 4))
	mf.mu.Unlock()
	check("noted with no commit limit")
	mf.SetCommitLimit(1 << 30)
	mf.mu.Lock()
	mf.notePopulatedLocked(r(8, 12))
	mf.notePopulatedLocked(r(0, 4))
	mf.notePopulatedLocked(r(20, 24))
	mf.mu.Unlock()
	check("noted apart", r(0, 4), r(8, 12), r(20, 24))
	mf.mu.Lock()
	mf.notePopulatedLocked(r(4, 8))
	mf.mu.Unlock()
	check("noted between", r(0, 12), r(20, 24))
	mf.mu.Lock()
	mf.forgetPopulatedLocked(r(2, 10))
	mf.forgetPopulatedLocked(r(14, 18))
	mf.mu.Unlock()
	check("forgotten in part", r(0, 2), r(10, 12), r(20, 24))
	mf.mu.Lock()
	mf.notePopulatedLocked(r(1, 21))
	mf.mu.Unlock()
	check("noted across", r(0, 24))
	mf.mu.Lock()
	mf.forgetPopulatedLocked(r(0, 1))
	mf.forgetPopulatedLocked(r(23, 30))
	mf.forgetPopulatedLocked(r(10, 11))
	mf.mu.Unlock()
	check("forgotten at the ends and within", r(1, 10), r(11, 23))
	// What a lookup found held is forgotten only where it was not noted
	// since.
	mf.mu.Lock()
	looked := mf.populated[0].noted
	mf.mu.Unlock()
	agePopulated(mf, r(1, 10), time.Second)
	mf.mu.Lock()
	mf.forgetPopulatedNotedLocked(r(0, 30), looked-int64(time.Millisecond))
	mf.mu.Unlock()
	check("forgotten where noted before the lookup", r(11, 23))
	mf.mu.Lock()
	mf.forgetPopulatedLocked(r(0, 30))
	mf.mu.Unlock()
	check("forgotten whole")
}

// The host holds none of the pages of an allocation not yet written, or
// decommitted since, as cachestat(2) and lseek(2) find.
func TestHostHoldsNone(t *testing.T) {
	for _, lookup := range []string{"cachestat", "lseek"} {
		t.Run(lookup, func(t *testing.T) {
			if lookup == "lseek" {
				noPopulatedCachestat.Store(1)
				defer noPopulatedCachestat.Store(0)
			}
			mf := newHomeTestMemFDMemoryFile(t, 1)
			page := uint64(hostarch.PageSize)
			fr, err := mf.Allocate(16*page, AllocOpts{Kind: usage.Anonymous})
			if err != nil {
				t.Fatal(err)
			}
			if !mf.HostHoldsNone(fr) {
				t.Error("HostHoldsNone() = false for pages not yet written")
			}
			written := memmap.FileRange{Start: fr.Start + 4*page, End: fr.Start + 5*page}
			fillPages(t, mf, written, 1)
			if mf.HostHoldsNone(fr) {
				t.Errorf("HostHoldsNone() = true for pages of which %v was written", written)
			}
			for _, part := range []memmap.FileRange{{Start: fr.Start, End: written.Start}, {Start: written.End, End: fr.End}} {
				if !mf.HostHoldsNone(part) {
					t.Errorf("HostHoldsNone(%v) = false, beside the page written", part)
				}
			}
			mf.Decommit(written)
			if !mf.HostHoldsNone(fr) {
				t.Error("HostHoldsNone() = false once the page written was decommitted")
			}
			mf.DecRef(fr)
			waitForRelease(t, mf)
		})
	}
}

// What populations allocate counts as populated and not committed until the
// host holds it, or it is discarded or freed; other allocations do not count.
func TestPopulatedUncommitted(t *testing.T) {
	for _, lookup := range []string{"cachestat", "mincore"} {
		t.Run(lookup, func(t *testing.T) {
			if lookup == "mincore" {
				noPopulatedCachestat.Store(1)
				defer noPopulatedCachestat.Store(0)
			}
			testPopulatedUncommitted(t)
		})
	}
}

func testPopulatedUncommitted(t *testing.T) {
	mf := newHomeTestMemFDMemoryFile(t, 1)
	page := uint64(hostarch.PageSize)
	uncommitted := func(step string, want uint64) {
		t.Helper()
		if got, _ := mf.PopulatedUncommitted(); got != want*page {
			t.Errorf("%s: PopulatedUncommitted() = %d pages, want %d", step, got/page, want)
		}
	}
	populating := AllocOpts{Kind: usage.Anonymous, Populating: true}
	unlimited, err := mf.Allocate(4*page, populating)
	if err != nil {
		t.Fatal(err)
	}
	uncommitted("populated with no commit limit", 0)
	mf.SetCommitLimit(1 << 30)
	fr, err := mf.Allocate(64*page, populating)
	if err != nil {
		t.Fatal(err)
	}
	other, err := mf.Allocate(16*page, AllocOpts{Kind: usage.Anonymous})
	if err != nil {
		t.Fatal(err)
	}
	uncommitted("populated", 64)
	// The application touches some of the pages, which the host then holds.
	fillPages(t, mf, memmap.FileRange{Start: fr.Start, End: fr.Start + 16*page}, 1)
	fillPages(t, mf, other, 1)
	uncommitted("touched in part", 48)
	// It discards some, which it may never touch again.
	mf.Decommit(memmap.FileRange{Start: fr.Start + 16*page, End: fr.Start + 32*page})
	uncommitted("discarded in part", 32)
	// It touches the rest, which are forgotten.
	fillPages(t, mf, memmap.FileRange{Start: fr.Start + 32*page, End: fr.End}, 1)
	uncommitted("touched", 0)
	if frs := populatedRanges(mf); len(frs) != 0 {
		t.Errorf("populated = %v once the host holds them all", frs)
	}
	// Pages left untouched for populatedTTL are forgotten. (They are
	// allocated before any are freed: an allocation that recycles waste
	// pages zeroes them, so the host holds them.)
	untouched, err := mf.Allocate(8*page, populating)
	if err != nil {
		t.Fatal(err)
	}
	uncommitted("populated once more", 8)
	agePopulated(mf, untouched, populatedTTL)
	uncommitted("left untouched", 0)
	if frs := populatedRanges(mf); len(frs) != 0 {
		t.Errorf("populated = %v once its pages were left untouched for %v", frs, populatedTTL)
	}
	// Pages freed before they are touched are forgotten.
	freed, err := mf.Allocate(8*page, populating)
	if err != nil {
		t.Fatal(err)
	}
	uncommitted("populated again", 8)
	mf.DecRef(freed)
	uncommitted("freed", 0)
	// So are those of a home, but for the page in each 2 MiB of small pages
	// that the allocation commits (see populateHome).
	home, err := mf.ReserveHome(NewHomeOwner())
	if err != nil {
		t.Fatal(err)
	}
	slots, err := mf.AllocateAt(slotRange(home, 0, 8), populating)
	if err != nil {
		t.Fatal(err)
	}
	uncommitted("populated in a home", 7)
	mf.DecRef(slots)
	uncommitted("freed in a home", 0)
	mf.SetCommitLimit(0)
	mf.DecRef(unlimited)
	mf.DecRef(fr)
	mf.DecRef(other)
	mf.DecRef(untouched)
	waitForRelease(t, mf)
}

// A population's pages count as populated from when they are accounted, before
// the allocation fills them, as a population of a file's pages reads the file:
// PopulatedUncommitted counts them, with the bytes accounted that count them.
func TestPopulatedNotedAsAccounted(t *testing.T) {
	mf := newHomeTestMemFDMemoryFile(t, 1)
	page := uint64(hostarch.PageSize)
	mf.SetCommitLimit(1 << 30)
	other, err := mf.Allocate(4*page, AllocOpts{Kind: usage.Anonymous})
	if err != nil {
		t.Fatal(err)
	}
	home, err := mf.ReserveHome(NewHomeOwner())
	if err != nil {
		t.Fatal(err)
	}
	// A home's allocation commits a page in each 2 MiB of small pages first
	// (see populateHome).
	for _, tc := range []struct {
		at   string
		want uint64
	}{{"Allocate", 32}, {"AllocateAt", 31}} {
		before := mf.AccountedBytes()
		var sampled bool
		var populated, accounted uint64
		opts := AllocOpts{Kind: usage.Anonymous, Populating: true, ReaderFunc: safemem.ReaderFunc(func(dsts safemem.BlockSeq) (uint64, error) {
			if !sampled {
				sampled = true
				populated, accounted = mf.PopulatedUncommitted()
			}
			return safemem.ZeroSeq(dsts)
		})}
		var fr memmap.FileRange
		if tc.at == "Allocate" {
			fr, err = mf.Allocate(32*page, opts)
		} else {
			fr, err = mf.AllocateAt(slotRange(home, 0, 32), opts)
		}
		if err != nil {
			t.Fatalf("%s: %v", tc.at, err)
		}
		if populated != tc.want*page || accounted != before+32*page {
			t.Errorf("%s: as the allocation filled its pages, PopulatedUncommitted() = %d pages of %d accounted, want %d of %d", tc.at, populated/page, accounted/page, tc.want, (before+32*page)/page)
		}
		mf.DecRef(fr)
	}
	mf.SetCommitLimit(0)
	mf.DecRef(other)
	waitForRelease(t, mf)
}
