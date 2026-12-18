// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build !pagesize_64k

package pgalloc

import (
	"errors"
	"slices"
	"testing"

	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/usage"
)

// pageIdentities returns the identities and versions of fr's pages.
func pageIdentities(t *testing.T, mf *MemoryFile, fr memmap.FileRange) ([]LogicalPageID, []PageVersionID) {
	t.Helper()
	var ids []LogicalPageID
	var versions []PageVersionID
	for off := fr.Start; off < fr.End; off += hostarch.PageSize {
		id, version, ok := mf.LogicalPageVersionAt(off)
		if !ok {
			t.Fatalf("page %#x has no identity", off)
		}
		ids = append(ids, id)
		versions = append(versions, version)
	}
	return ids, versions
}

// A page that its holder alone holds moves to free slots of a home with its
// contents, identity and version; one that something else holds does not, nor
// one whose destination is taken. Its old slot is free once its holder lets it
// go.
func TestMovePages(t *testing.T) {
	mf := newHomeTestMemoryFile(t, 4)
	owner := NewHomeOwner()
	home, err := mf.ReserveHome(owner)
	if err != nil {
		t.Fatal(err)
	}
	layer, err := mf.ReserveHome(owner)
	if err != nil {
		t.Fatal(err)
	}
	opts := AllocOpts{Kind: usage.Anonymous}
	src, err := mf.AllocateAt(slotRange(layer, 8, 4), opts)
	if err != nil {
		t.Fatal(err)
	}
	fillPages(t, mf, src, 7)
	ids, versions := pageIdentities(t, mf, src)
	dst := slotRange(home, 8, 4)

	// Another reference, or a device's DMA, keeps the pages where they are.
	mf.IncRef(src, 0)
	if err := mf.MovePages(src, dst); !errors.Is(err, ErrNotMovable) {
		t.Errorf("MovePages of pages with two references: %v, want ErrNotMovable", err)
	}
	mf.DecRef(src)
	mf.PinForDMA(src)
	if err := mf.MovePages(src, dst); !errors.Is(err, ErrNotMovable) {
		t.Errorf("MovePages of pages pinned for DMA: %v, want ErrNotMovable", err)
	}
	mf.UnpinForDMA(src)

	// A taken slot keeps them too, and nothing is allocated.
	taken, err := mf.AllocateAt(slotRange(home, 11, 1), opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := mf.MovePages(src, dst); !errors.Is(err, ErrSlotsInUse) {
		t.Errorf("MovePages to a taken slot: %v, want ErrSlotsInUse", err)
	}
	if free := mf.FreeSlots(dst); len(free) != 1 || free[0] != slotRange(home, 8, 3) {
		t.Errorf("FreeSlots(%v) = %v, want the 3 slots before the taken one", dst, free)
	}
	mf.DecRef(taken)
	waitForRelease(t, mf)

	if err := mf.MovePages(src, dst); err != nil {
		t.Fatalf("MovePages: %v", err)
	}
	if !pagesHold(t, mf, dst, 7) {
		t.Error("the moved pages lost their contents")
	}
	gotIDs, gotVersions := pageIdentities(t, mf, dst)
	for i := range ids {
		if gotIDs[i] != ids[i] || gotVersions[i] != versions[i] {
			t.Errorf("page %d was %v version %v, is %v version %v", i, ids[i], versions[i], gotIDs[i], gotVersions[i])
		}
	}
	mf.DecRef(src)
	waitForRelease(t, mf)
	if free := mf.FreeSlots(src); len(free) != 1 || free[0] != src {
		t.Errorf("the old slots %v are not free once let go: %v", src, free)
	}
	mf.DecRef(dst)
}

// Pages that the host holds none of, as those that madvise discards, move as
// holes: the move copies the others alone, and the host allocates none of
// them on either side.
func TestMovePagesLeavesHoles(t *testing.T) {
	mf := newHomeTestMemFDMemoryFile(t, 4)
	owner := NewHomeOwner()
	home, err := mf.ReserveHome(owner)
	if err != nil {
		t.Fatal(err)
	}
	layer, err := mf.ReserveHome(owner)
	if err != nil {
		t.Fatal(err)
	}
	const pages = 16
	src, err := mf.AllocateAt(slotRange(layer, 8, pages), AllocOpts{Kind: usage.Anonymous})
	if err != nil {
		t.Fatal(err)
	}
	fillPages(t, mf, src, 7)
	// Discard the odd pages. The first stays: AllocateAt commits the first
	// page of each 2 MiB that it allocates.
	for i := uint64(1); i < pages; i += 2 {
		mf.Decommit(slotRange(layer, 8+i, 1))
	}
	want := dataPages(t, mf, src)
	if len(want) != pages/2 {
		t.Fatalf("pages %v of %d hold data after half were discarded", want, pages)
	}
	dst := slotRange(home, 8, pages)
	if err := mf.MovePages(src, dst); err != nil {
		t.Fatalf("MovePages: %v", err)
	}
	if got := dataPages(t, mf, dst); !slices.Equal(got, want) {
		t.Errorf("moved pages that hold data: %v, want %v", got, want)
	}
	if got := dataPages(t, mf, src); !slices.Equal(got, want) {
		t.Errorf("original pages that hold data after the move: %v, want %v", got, want)
	}
	// Reading a hole through a mapping allocates it: read the pages last.
	for i := uint64(0); i < pages; i++ {
		b := byte(7)
		if i%2 == 1 {
			b = 0
		}
		if !pagesHold(t, mf, slotRange(home, 8+i, 1), b) {
			t.Errorf("moved page %d does not hold %d throughout", i, b)
		}
	}
	mf.DecRef(src)
	mf.DecRef(dst)
}

// Slots that pages freed before may still hold what they held, as waste kept
// for its owner to recycle, which AllocateAt zeroes in place: a move punches
// holes there where the pages it moves are holes, but for the first page of
// each 2 MiB, which AllocateAt commits so that the host commits no huge page
// around it.
func TestMovePagesLeavesHolesInRecycledSlots(t *testing.T) {
	mf := newHomeTestMemFDMemoryFile(t, 4)
	owner := NewHomeOwner()
	home, err := mf.ReserveHome(owner)
	if err != nil {
		t.Fatal(err)
	}
	layer, err := mf.ReserveHome(owner)
	if err != nil {
		t.Fatal(err)
	}
	const pages = 16
	holdAging(mf)
	defer unholdAging(mf)
	dst := slotRange(home, 8, pages)
	if _, err := mf.AllocateAt(dst, AllocOpts{Kind: usage.Anonymous}); err != nil {
		t.Fatal(err)
	}
	fillPages(t, mf, dst, 9)
	mf.DecRef(dst)
	if got := dataPages(t, mf, dst); len(got) != pages {
		t.Fatalf("freed slots hold data in pages %v, want all %d", got, pages)
	}
	src, err := mf.AllocateAt(slotRange(layer, 8, pages), AllocOpts{Kind: usage.Anonymous})
	if err != nil {
		t.Fatal(err)
	}
	fillPages(t, mf, src, 7)
	// Discard the first page and the odd ones.
	mf.Decommit(slotRange(layer, 8, 1))
	for i := uint64(1); i < pages; i += 2 {
		mf.Decommit(slotRange(layer, 8+i, 1))
	}
	if err := mf.MovePages(src, dst); err != nil {
		t.Fatalf("MovePages: %v", err)
	}
	want := []uint64{0}
	for i := uint64(2); i < pages; i += 2 {
		want = append(want, i)
	}
	if got := dataPages(t, mf, dst); !slices.Equal(got, want) {
		t.Errorf("moved pages that hold data: %v, want %v", got, want)
	}
	// Reading a hole through a mapping allocates it: read the pages last.
	for i := uint64(0); i < pages; i++ {
		b := byte(7)
		if i == 0 || i%2 == 1 {
			b = 0
		}
		if !pagesHold(t, mf, slotRange(home, 8+i, 1), b) {
			t.Errorf("moved page %d does not hold %d throughout", i, b)
		}
	}
	mf.DecRef(src)
	mf.DecRef(dst)
}

// A 2 MiB page moved to an aligned slot stays a 2 MiB page, with its identity
// and version.
func TestMovePages2MiB(t *testing.T) {
	mf := newHomeTestMemoryFile(t, 4)
	owner := NewHomeOwner()
	home, err := mf.ReserveHome(owner)
	if err != nil {
		t.Fatal(err)
	}
	layer, err := mf.ReserveHome(owner)
	if err != nil {
		t.Fatal(err)
	}
	src, err := mf.AllocateAt(slotRange(layer, pagesPerHugePage(), pagesPerHugePage()), AllocOpts{Kind: usage.Anonymous, Huge: true, LogicalHugePages: true})
	if err != nil {
		t.Fatal(err)
	}
	if !mf.IsHugePages(src) {
		t.Fatal("the allocation is not a 2 MiB page")
	}
	fillPages(t, mf, src, 9)
	ids, versions := pageIdentities(t, mf, src)
	dst := slotRange(home, pagesPerHugePage(), pagesPerHugePage())
	if err := mf.MovePages(src, dst); err != nil {
		t.Fatalf("MovePages: %v", err)
	}
	mf.DecRef(src)
	if !mf.IsHugePages(dst) {
		t.Error("the moved 2 MiB page is not one")
	}
	if !pagesHold(t, mf, dst, 9) {
		t.Error("the moved page lost its contents")
	}
	gotIDs, gotVersions := pageIdentities(t, mf, dst)
	for i := range ids {
		if gotIDs[i] != ids[i] || gotVersions[i] != versions[i] {
			t.Fatalf("base page %d was %v version %v, is %v version %v", i, ids[i], versions[i], gotIDs[i], gotVersions[i])
		}
	}
	mf.DecRef(dst)
}

// A 2 MiB page that the host holds none of, as one that madvise discarded
// whole, moves as a hole, and stays a 2 MiB page; one that it holds part of
// moves whole, its holes read as zeroes without being allocated in the
// original.
func TestMovePages2MiBLeavesHoles(t *testing.T) {
	mf := newHomeTestMemFDMemoryFile(t, 4)
	owner := NewHomeOwner()
	home, err := mf.ReserveHome(owner)
	if err != nil {
		t.Fatal(err)
	}
	layer, err := mf.ReserveHome(owner)
	if err != nil {
		t.Fatal(err)
	}
	huge := pagesPerHugePage()
	src, err := mf.AllocateAt(slotRange(layer, huge, 2*huge), AllocOpts{Kind: usage.Anonymous, Huge: true, LogicalHugePages: true})
	if err != nil {
		t.Fatal(err)
	}
	fillPages(t, mf, src, 9)
	// The second 2 MiB page is discarded whole, and stays one; the host
	// gives up the third base page of the first, as one that it never
	// committed.
	mf.Decommit(slotRange(layer, 2*huge, huge))
	if err := decommitHostFile(int(mf.file.Fd()), slotRange(layer, huge+2, 1)); err != nil {
		t.Fatal(err)
	}
	if !mf.IsHugePages(src) {
		t.Fatal("setup: the allocation is not 2 MiB pages")
	}
	ids, versions := pageIdentities(t, mf, src)
	wantSrc := dataPages(t, mf, src)
	if len(wantSrc) != int(huge)-1 {
		t.Fatalf("setup: pages %v hold data, want all of the first 2 MiB page but its third", wantSrc)
	}
	dst := slotRange(home, huge, 2*huge)
	if err := mf.MovePages(src, dst); err != nil {
		t.Fatalf("MovePages: %v", err)
	}
	if got := dataPages(t, mf, src); !slices.Equal(got, wantSrc) {
		t.Errorf("original pages that hold data after the move: %v, want %v", got, wantSrc)
	}
	var want []uint64
	for i := uint64(0); i < huge; i++ {
		want = append(want, i)
	}
	if got := dataPages(t, mf, dst); !slices.Equal(got, want) {
		t.Errorf("moved pages that hold data: %v, want the first 2 MiB page whole", got)
	}
	if !mf.IsHugePages(dst) {
		t.Error("the moved 2 MiB pages are not ones")
	}
	gotIDs, gotVersions := pageIdentities(t, mf, dst)
	for i := range ids {
		if gotIDs[i] != ids[i] || gotVersions[i] != versions[i] {
			t.Fatalf("base page %d was %v version %v, is %v version %v", i, ids[i], versions[i], gotIDs[i], gotVersions[i])
		}
	}
	// Reading a hole through a mapping allocates it: read the pages last.
	for i := uint64(0); i < 2*huge; i++ {
		b := byte(9)
		if i == 2 || i >= huge {
			b = 0
		}
		if !pagesHold(t, mf, slotRange(home, huge+i, 1), b) {
			t.Errorf("moved page %d does not hold %d throughout", i, b)
		}
	}
	mf.DecRef(src)
	mf.DecRef(dst)
}

// A home whose owner gave it up while others still use its pages is an orphan,
// which another may adopt, and then no other.
func TestAdoptHome(t *testing.T) {
	mf := newHomeTestMemoryFile(t, 4)
	first, second, third := NewHomeOwner(), NewHomeOwner(), NewHomeOwner()
	home, err := mf.ReserveHome(first)
	if err != nil {
		t.Fatal(err)
	}
	fr, err := mf.AllocateAt(slotRange(home, 0, 1), AllocOpts{Kind: usage.Anonymous})
	if err != nil {
		t.Fatal(err)
	}
	if err := mf.AdoptHome(second, home); err == nil {
		t.Error("AdoptHome took a home that has an owner")
	}
	mf.DisownHome(first, home)
	if err := mf.AdoptHome(second, home); err != nil {
		t.Fatalf("AdoptHome of an orphan: %v", err)
	}
	if _, owner, _ := mf.HomeOf(home.Start); owner != second {
		t.Errorf("the adopted home's owner is %d, want %d", owner, second)
	}
	if err := mf.AdoptHome(third, home); err == nil {
		t.Error("AdoptHome took a home that was adopted")
	}
	mf.DecRef(fr)
	mf.DisownHome(second, home)
}
