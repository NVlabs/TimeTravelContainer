// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build !pagesize_64k

package pgalloc

import (
	"errors"
	"io"
	"os"
	"slices"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/safemem"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/usage"
)

// newHomeTestMemoryFile returns a MemoryFile, backed by a file, that may have
// maxHomes home chunks, and whose huge allocations may be 2 MiB pages.
func newHomeTestMemoryFile(t testing.TB, maxHomes int) *MemoryFile {
	t.Helper()
	file, err := os.CreateTemp("", "ttc-home-")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(file.Name()); err != nil {
		file.Close()
		t.Fatal(err)
	}
	return newHomeTestMemoryFileOn(t, file, maxHomes)
}

// newHomeTestMemFDMemoryFile returns a MemoryFile as newHomeTestMemoryFile
// does, backed by a memfd, as the Sentry's is.
func newHomeTestMemFDMemoryFile(t testing.TB, maxHomes int) *MemoryFile {
	t.Helper()
	fd, err := unix.MemfdCreate("ttc-home", 0)
	if err != nil {
		t.Fatalf("memfd_create: %v", err)
	}
	return newHomeTestMemoryFileOn(t, os.NewFile(uintptr(fd), "ttc-home"), maxHomes)
}

// newHomeTestMemoryFileOn returns a MemoryFile, backed by file, as
// newHomeTestMemoryFile does.
func newHomeTestMemoryFileOn(t testing.TB, file *os.File, maxHomes int) *MemoryFile {
	t.Helper()
	mf, err := NewMemoryFile(file, MemoryFileOpts{
		DelayedEviction:         DelayedEvictionDisabled,
		DisableIMAWorkAround:    true,
		DisableMemoryAccounting: true,
		ExpectHugepages:         true,
		AdviseNoHugepage:        true,
		MaxHomes:                maxHomes,
	})
	if err != nil {
		file.Close()
		t.Fatal(err)
	}
	t.Cleanup(mf.Destroy)
	return mf
}

// fillPages writes b to every byte of fr.
func fillPages(t *testing.T, mf *MemoryFile, fr memmap.FileRange, b byte) {
	t.Helper()
	dsts, err := mf.MapInternal(fr, hostarch.Write)
	if err != nil {
		t.Fatal(err)
	}
	for rem := dsts; !rem.IsEmpty(); rem = rem.Tail() {
		bs := rem.Head().ToSlice()
		for i := range bs {
			bs[i] = b
		}
	}
}

// pagesHold reports whether every byte of fr is b.
func pagesHold(t *testing.T, mf *MemoryFile, fr memmap.FileRange, b byte) bool {
	t.Helper()
	srcs, err := mf.MapInternal(fr, hostarch.Read)
	if err != nil {
		t.Fatal(err)
	}
	for rem := srcs; !rem.IsEmpty(); rem = rem.Tail() {
		for _, got := range rem.Head().ToSlice() {
			if got != b {
				return false
			}
		}
	}
	return true
}

// waitForRelease waits until mf's releaser has released all waste.
func waitForRelease(t *testing.T, mf *MemoryFile) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		mf.mu.Lock()
		haveWaste := mf.haveWaste
		mf.mu.Unlock()
		if !haveWaste {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("waste was never released")
		}
		time.Sleep(time.Millisecond)
	}
}

// dataPages returns the pages of fr, by index from fr.Start, that are not
// holes of mf's file (lseek(2) SEEK_DATA), whether resident or swapped out.
func dataPages(t *testing.T, mf *MemoryFile, fr memmap.FileRange) []uint64 {
	t.Helper()
	fd := int(mf.file.Fd())
	var pages []uint64
	for off := fr.Start; off < fr.End; {
		data, err := unix.Seek(fd, int64(off), unix.SEEK_DATA)
		if err == unix.ENXIO || (err == nil && uint64(data) >= fr.End) {
			break
		}
		if err != nil {
			t.Fatalf("lseek(SEEK_DATA): %v", err)
		}
		hole, err := unix.Seek(fd, data, unix.SEEK_HOLE)
		if err != nil {
			t.Fatalf("lseek(SEEK_HOLE): %v", err)
		}
		end := min(uint64(hole), fr.End)
		for p := uint64(data); p < end; p += hostarch.PageSize {
			pages = append(pages, (p-fr.Start)/hostarch.PageSize)
		}
		off = end
	}
	return pages
}

func slotRange(home memmap.FileRange, page, pages uint64) memmap.FileRange {
	start := home.Start + page*hostarch.PageSize
	return memmap.FileRange{Start: start, End: start + pages*hostarch.PageSize}
}

// An owner allocates the slots of its home, at the offsets it asks for, and
// only it: Allocate never takes a page of a home, free or waste, and a slot in
// use or being released cannot be allocated again. A freed slot is recycled
// into the same slot, zeroed, or released back into a free slot.
func TestHomeSlots(t *testing.T) {
	mf := newHomeTestMemoryFile(t, 4)
	owner := NewHomeOwner()
	home, err := mf.ReserveHome(owner)
	if err != nil {
		t.Fatal(err)
	}
	if home.Length() != chunkSize || home.Start%chunkSize != 0 {
		t.Fatalf("home %v is not a chunk", home)
	}
	// Slots out of order, as an address space faults them.
	opts := AllocOpts{Kind: usage.Anonymous}
	for _, page := range []uint64{700, 3, 4, 701} {
		want := slotRange(home, page, 1)
		got, err := mf.AllocateAt(want, opts)
		if err != nil || got != want {
			t.Fatalf("AllocateAt(%v) = %v, %v", want, got, err)
		}
	}
	if _, err := mf.AllocateAt(slotRange(home, 4, 2), opts); !errors.Is(err, ErrSlotsInUse) {
		t.Fatalf("allocating a slot in use: %v, want ErrSlotsInUse", err)
	}

	// Ordinary allocations go elsewhere, and so does recycled waste.
	fillPages(t, mf, slotRange(home, 700, 2), 0xa5)
	mf.DecRef(slotRange(home, 700, 2))
	for i := 0; i < 64; i++ {
		fr, err := mf.Allocate(hostarch.PageSize, AllocOpts{Kind: usage.Anonymous, Mode: AllocateAndWritePopulate})
		if err != nil {
			t.Fatal(err)
		}
		if fr.Overlaps(home) {
			t.Fatalf("Allocate returned %v, in home %v", fr, home)
		}
	}
	got, err := mf.AllocateAt(slotRange(home, 700, 1), opts)
	if err != nil {
		t.Fatal(err)
	}
	if !pagesHold(t, mf, got, 0) {
		t.Fatal("a recycled home slot was not zeroed")
	}

	// Released waste goes back to free slots, not to Allocate.
	mf.DecRef(slotRange(home, 3, 2))
	waitForRelease(t, mf)
	mf.mu.Lock()
	if seg := mf.unfreeSmall.FindSegment(slotRange(home, 3, 1).Start); !seg.Ok() || seg.ValuePtr().refs != 0 {
		mf.mu.Unlock()
		t.Fatal("a released home slot left its home")
	}
	if gap := mf.unwasteHome.FirstLargeEnoughGap(1); gap.Ok() {
		mf.mu.Unlock()
		t.Fatalf("home waste %v remains after release", gap.Range())
	}
	mf.mu.Unlock()
	if _, err := mf.AllocateAt(slotRange(home, 3, 2), opts); err != nil {
		t.Fatalf("allocating released slots: %v", err)
	}
}

// A home allocation that recycles a long run of waste zeroes the pages of it
// that hold data, and leaves its holes holes: zeroing them would commit them,
// for an application that may never touch them. Data in more runs than are
// looked up is zeroed whole.
func TestHomeRecycledWasteHoles(t *testing.T) {
	mf := newHomeTestMemFDMemoryFile(t, 4)
	home, err := mf.ReserveHome(NewHomeOwner())
	if err != nil {
		t.Fatal(err)
	}
	// Keep the waste from being released before it is recycled.
	mf.mu.Lock()
	mf.holdReleaserLocked()
	mf.mu.Unlock()
	defer func() {
		mf.mu.Lock()
		mf.unholdReleaserLocked()
		mf.mu.Unlock()
	}()
	opts := AllocOpts{Kind: usage.Anonymous}

	// AllocateAt commits the first page of each 2 MiB that it allocates
	// (MemoryFileOpts.AdviseNoHugepage), and no other.
	run := slotRange(home, 0, 256)
	if _, err := mf.AllocateAt(run, opts); err != nil {
		t.Fatal(err)
	}
	if got, want := dataPages(t, mf, run), []uint64{0}; !slices.Equal(got, want) {
		t.Fatalf("pages with data in fresh slots: %v, want %v", got, want)
	}
	fillPages(t, mf, slotRange(home, 1, 1), 0x5a)
	fillPages(t, mf, slotRange(home, 200, 4), 0x5a)
	mf.DecRef(run)
	if _, err := mf.AllocateAt(run, opts); err != nil {
		t.Fatal(err)
	}
	if got, want := dataPages(t, mf, run), []uint64{0, 1, 200, 201, 202, 203}; !slices.Equal(got, want) {
		t.Errorf("pages with data in recycled slots: %v, want %v", got, want)
	}
	if !pagesHold(t, mf, run, 0) {
		t.Error("recycled waste was not zeroed")
	}
	mf.DecRef(run)

	// Every other page of 2 MiB: more runs of data than are looked up.
	run = slotRange(home, 512, 512)
	if _, err := mf.AllocateAt(run, opts); err != nil {
		t.Fatal(err)
	}
	for page := uint64(512); page < 1024; page += 2 {
		fillPages(t, mf, slotRange(home, page, 1), 0xa5)
	}
	mf.DecRef(run)
	if _, err := mf.AllocateAt(run, opts); err != nil {
		t.Fatal(err)
	}
	if !pagesHold(t, mf, run, 0) {
		t.Error("recycled waste in many runs was not zeroed")
	}
}

// A page of recycled waste that the host swapped out, which it reports as not
// resident, as a hole, is zeroed: whether the host still counts it swapped out
// or has swapped it in since it reported it not resident.
func TestHomeRecycledWasteSwappedOut(t *testing.T) {
	for _, tc := range []struct {
		name    string
		evicted uint64 // pages that cachestat counts swapped out
		extra   uint64 // pages that cachestat counts cached, beyond resident
	}{
		{name: "swapped out", evicted: 1},
		{name: "swapped in since", extra: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mf := newHomeTestMemFDMemoryFile(t, 4)
			home, err := mf.ReserveHome(NewHomeOwner())
			if err != nil {
				t.Fatal(err)
			}
			mf.mu.Lock()
			mf.holdReleaserLocked()
			mf.mu.Unlock()
			defer func() {
				mf.mu.Lock()
				mf.unholdReleaserLocked()
				mf.mu.Unlock()
			}()
			opts := AllocOpts{Kind: usage.Anonymous}
			run := slotRange(home, 0, 256)
			if _, err := mf.AllocateAt(run, opts); err != nil {
				t.Fatal(err)
			}
			fillPages(t, mf, slotRange(home, 1, 1), 0x5a)
			fillPages(t, mf, slotRange(home, 100, 1), 0x5a)
			mf.DecRef(run)

			// The host reports page 100 not resident, as it reports a page
			// swapped out.
			var resident uint64
			wasteResident = func(b []byte, vec []byte) error {
				if err := mincore(b, vec); err != nil {
					return err
				}
				vec[100] = 0
				resident = 0
				for _, v := range vec {
					resident += uint64(v & 1)
				}
				return nil
			}
			wasteCachestat = func(int, memmap.FileRange) (uint64, uint64, error) {
				return resident + tc.extra, tc.evicted, nil
			}
			defer func() {
				wasteResident = mincore
				wasteCachestat = hostCachestat
			}()
			if _, err := mf.AllocateAt(run, opts); err != nil {
				t.Fatal(err)
			}
			if !pagesHold(t, mf, run, 0) {
				t.Error("recycled waste with a page swapped out was not zeroed")
			}
		})
	}
}

// A 2 MiB page is allocated at its aligned slots as one page.
func TestHomeHugePage(t *testing.T) {
	mf := newHomeTestMemoryFile(t, 1)
	home, err := mf.ReserveHome(NewHomeOwner())
	if err != nil {
		t.Fatal(err)
	}
	fr := slotRange(home, 2*pagesPerHugePage(), pagesPerHugePage())
	got, err := mf.AllocateAt(fr, AllocOpts{Kind: usage.Anonymous, Huge: true, LogicalHugePages: true, Mode: AllocateAndWritePopulate})
	if err != nil || got != fr {
		t.Fatalf("AllocateAt(%v) = %v, %v", fr, got, err)
	}
	if !mf.IsHugePages(fr) {
		t.Fatalf("%v is not a 2 MiB page", fr)
	}
	// A copy fills it from its reader.
	src := make([]byte, hostarch.HugePageSize)
	for i := range src {
		src[i] = 0x5a
	}
	copyFR := slotRange(home, 4*pagesPerHugePage(), pagesPerHugePage())
	got, err = mf.AllocateAt(copyFR, AllocOpts{Kind: usage.Anonymous, Huge: true, LogicalHugePages: true, Mode: AllocateAndWritePopulate,
		ReaderFunc: (&safemem.BlockSeqReader{Blocks: safemem.BlockSeqOf(safemem.BlockFromSafeSlice(src))}).ReadToBlocks})
	if err != nil || got != copyFR || !pagesHold(t, mf, copyFR, 0x5a) {
		t.Fatalf("AllocateAt(%v) with a reader = %v, %v", copyFR, got, err)
	}
}

// A home is its owner's until it disowns it, and is spared for another owner
// once no page of it is left: one whose pages others still use waits for
// them. A file has no more homes than it may.
func TestHomeOwners(t *testing.T) {
	mf := newHomeTestMemoryFile(t, 2)
	first, second := NewHomeOwner(), NewHomeOwner()
	home, err := mf.ReserveHome(first)
	if err != nil {
		t.Fatal(err)
	}
	if got, owner, ok := mf.HomeOf(home.Start + 5*hostarch.PageSize); !ok || got != home || owner != first {
		t.Fatalf("HomeOf = %v, %d, %t", got, owner, ok)
	}
	used := slotRange(home, 10, 1)
	if _, err := mf.AllocateAt(used, AllocOpts{Kind: usage.Anonymous}); err != nil {
		t.Fatal(err)
	}
	mf.DisownHome(first, home)
	other, err := mf.ReserveHome(second)
	if err != nil {
		t.Fatal(err)
	}
	if other == home {
		t.Fatal("a home whose page is in use was reserved again")
	}
	if _, err := mf.ReserveHome(NewHomeOwner()); err == nil {
		t.Fatal("a file reserved more homes than it may")
	}
	mf.DecRef(used)
	waitForRelease(t, mf)
	again, err := mf.ReserveHome(NewHomeOwner())
	if err != nil || again != home {
		t.Fatalf("ReserveHome = %v, %v, want the spared home %v", again, err, home)
	}
}

// An export of the file's allocator, and its import, keep homes, their pages
// and their waste: the waste is released into free slots on the target.
func TestHomeExportImport(t *testing.T) {
	source := newHomeTestMemoryFile(t, 2)
	home, err := source.ReserveHome(NewHomeOwner())
	if err != nil {
		t.Fatal(err)
	}
	used, waste := slotRange(home, 0, 2), slotRange(home, 8, 1)
	for _, fr := range []memmap.FileRange{used, waste} {
		if _, err := source.AllocateAt(fr, AllocOpts{Kind: usage.Anonymous}); err != nil {
			t.Fatal(err)
		}
	}
	source.mu.Lock()
	source.holdReleaserLocked()
	source.mu.Unlock()
	source.DecRef(waste)
	metadata, _, _, err := ExportMemoryFileMetadataForRemote(context.Background(), source)
	source.mu.Lock()
	source.unholdReleaserLocked()
	source.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	target := newHomeTestMemoryFile(t, 2)
	if err := ImportMemoryFileMetadataForRemote(context.Background(), target, metadata); err != nil {
		t.Fatal(err)
	}
	defer target.DecRef(used)
	waitForRelease(t, target)
	target.mu.Lock()
	hc := target.homes[home.Start/chunkSize]
	pages := uint64(0)
	if hc != nil {
		pages = hc.pages
	}
	target.mu.Unlock()
	if hc == nil || pages != used.Length()/hostarch.PageSize {
		t.Fatalf("the imported home holds %d pages, want %d", pages, used.Length()/hostarch.PageSize)
	}
	if _, err := target.AllocateAt(waste, AllocOpts{Kind: usage.Anonymous}); err != nil {
		t.Fatalf("allocating the released waste's slot: %v", err)
	}
	target.DecRef(waste)
	if _, err := target.AllocateAt(used, AllocOpts{Kind: usage.Anonymous}); !errors.Is(err, ErrSlotsInUse) {
		t.Fatalf("allocating used slots after import: %v, want ErrSlotsInUse", err)
	}
}

// Waste that runs from one home into the next is released in one range, and
// each home counts its own part of it.
func TestHomeReleaseAcrossHomes(t *testing.T) {
	mf := newHomeTestMemoryFile(t, 2)
	firstOwner, secondOwner := NewHomeOwner(), NewHomeOwner()
	first, err := mf.ReserveHome(firstOwner)
	if err != nil {
		t.Fatal(err)
	}
	second, err := mf.ReserveHome(secondOwner)
	if err != nil {
		t.Fatal(err)
	}
	if second.Start != first.End {
		t.Fatalf("homes %v and %v are not adjacent", first, second)
	}
	last := memmap.FileRange{Start: first.End - hostarch.PageSize, End: first.End}
	next := memmap.FileRange{Start: second.Start, End: second.Start + hostarch.PageSize}
	for _, fr := range []memmap.FileRange{last, next} {
		if _, err := mf.AllocateAt(fr, AllocOpts{Kind: usage.Anonymous}); err != nil {
			t.Fatal(err)
		}
	}
	mf.DisownHome(firstOwner, first)
	mf.DisownHome(secondOwner, second)
	mf.mu.Lock()
	mf.holdReleaserLocked()
	mf.mu.Unlock()
	mf.DecRef(last)
	mf.DecRef(next)
	mf.mu.Lock()
	gap := mf.unwasteHome.FirstLargeEnoughGap(1)
	mf.unholdReleaserLocked()
	mf.mu.Unlock()
	if !gap.Ok() || gap.Range() != (memmap.FileRange{Start: last.Start, End: next.End}) {
		t.Fatalf("home waste is %v, want one range across the homes", gap.Range())
	}
	waitForRelease(t, mf)
	mf.mu.Lock()
	defer mf.mu.Unlock()
	for _, home := range []memmap.FileRange{first, second} {
		if pages := mf.homes[home.Start/chunkSize].pages; pages != 0 {
			t.Errorf("home %v counts %d pages after release, want 0", home, pages)
		}
	}
	if len(mf.freeHomes) != 2 {
		t.Errorf("%d homes are spared, want both", len(mf.freeHomes))
	}
}

// keptHomeWaste returns the home waste that mf's releaser keeps, in order.
func keptHomeWaste(mf *MemoryFile) []memmap.FileRange {
	mf.mu.Lock()
	defer mf.mu.Unlock()
	var kept []memmap.FileRange
	for _, set := range []*unwasteSet{&mf.keptHome, &mf.agedHome} {
		for seg := set.FirstSegment(); seg.Ok(); seg = seg.NextSegment() {
			kept = append(kept, seg.Range())
		}
	}
	slices.SortFunc(kept, func(a, b memmap.FileRange) int {
		return int(int64(a.Start - b.Start))
	})
	var merged []memmap.FileRange
	for _, fr := range kept {
		if k := len(merged) - 1; k >= 0 && merged[k].End == fr.Start {
			merged[k].End = fr.End
		} else {
			merged = append(merged, fr)
		}
	}
	return merged
}

// holdAging keeps mf's releaser from aging the waste it keeps, which it then
// releases only as something else has it do, until unholdAging.
func holdAging(mf *MemoryFile) {
	mf.mu.Lock()
	mf.nextAging = time.Now().Add(time.Hour)
	mf.mu.Unlock()
}

// unholdAging undoes holdAging.
func unholdAging(mf *MemoryFile) {
	mf.mu.Lock()
	mf.nextAging = time.Time{}
	mf.mu.Unlock()
}

// The waste of a home with an owner is kept for the owner to recycle, rather
// than released at once, for longer than keepPeriod and no longer than two;
// that of a home without one is not. A file over its commit limit keeps none
// and releases what it kept, and so do a home that loses its owner and a
// save. (An export takes kept waste as waste; see TestHomeExportImport.)
func TestHomeWasteKept(t *testing.T) {
	mf := newHomeTestMemFDMemoryFile(t, 2)
	owner := NewHomeOwner()
	home, err := mf.ReserveHome(owner)
	if err != nil {
		t.Fatal(err)
	}
	alloc := func(fr memmap.FileRange) {
		t.Helper()
		if got, err := mf.AllocateAt(fr, AllocOpts{Kind: usage.Anonymous}); err != nil || got != fr {
			t.Fatalf("AllocateAt(%v) = %v, %v", fr, got, err)
		}
		fillPages(t, mf, fr, 0xa5)
	}
	wantKept := func(want ...memmap.FileRange) {
		t.Helper()
		if got := keptHomeWaste(mf); !slices.Equal(got, want) {
			t.Fatalf("kept home waste is %v, want %v", got, want)
		}
	}

	// Released once it has aged, not before.
	fr := slotRange(home, 16, 8)
	alloc(fr)
	freed := time.Now()
	mf.DecRef(fr)
	waitForRelease(t, mf)
	if since := time.Since(freed); since < keepPeriod {
		t.Errorf("kept waste was released %v after it was freed, within keepPeriod %v", since, keepPeriod)
	}
	wantKept()
	if got := dataPages(t, mf, fr); len(got) != 0 {
		t.Fatalf("released waste %v holds data in pages %v", fr, got)
	}

	// Kept past the releaser's passes, with its contents, and recycled in
	// part, zeroed.
	holdAging(mf)
	alloc(fr)
	mf.DecRef(fr)
	time.Sleep(3 * releaserPause)
	wantKept(fr)
	if got := dataPages(t, mf, fr); len(got) != 8 {
		t.Fatalf("kept waste %v holds data in pages %v, want all 8", fr, got)
	}
	mid := slotRange(home, 18, 2)
	if _, err := mf.AllocateAt(mid, AllocOpts{Kind: usage.Anonymous}); err != nil {
		t.Fatal(err)
	}
	if !pagesHold(t, mf, mid, 0) {
		t.Fatal("recycled kept waste was not zeroed")
	}
	wantKept(slotRange(home, 16, 2), slotRange(home, 20, 4))
	unholdAging(mf)
	waitForRelease(t, mf)
	wantKept()
	mf.DecRef(mid)
	waitForRelease(t, mf)

	// Over the commit limit, none is kept, and what was kept is released.
	mf.SetCommitLimit(1)
	alloc(fr)
	mf.DecRef(fr)
	wantKept()
	waitForRelease(t, mf)
	mf.SetCommitLimit(0)
	holdAging(mf)
	alloc(fr)
	mf.DecRef(fr)
	wantKept(fr)
	mf.SetCommitLimit(1)
	waitForRelease(t, mf)
	mf.SetCommitLimit(0)

	// A save releases what is kept.
	alloc(fr)
	mf.DecRef(fr)
	wantKept(fr)
	if err := mf.SaveTo(context.Background(), io.Discard, &SaveOpts{}); err != nil {
		t.Fatal(err)
	}
	wantKept()

	// A home that loses its owner releases what it kept, and keeps no more.
	used := slotRange(home, 64, 1)
	alloc(used)
	alloc(fr)
	mf.DecRef(fr)
	wantKept(fr)
	mf.DisownHome(owner, home)
	waitForRelease(t, mf)
	mf.DecRef(used)
	wantKept()
	waitForRelease(t, mf)
	mf.mu.Lock()
	spared := slices.Contains(mf.freeHomes, home.Start/chunkSize)
	mf.mu.Unlock()
	if !spared {
		t.Error("a home whose kept waste was released was not spared")
	}
}

// zeroedAhead returns the kept home waste that mf's releaser has zeroed ahead,
// in order, after checking that it and what the releaser may zero ahead
// share no page and are kept.
func zeroedAhead(t *testing.T, mf *MemoryFile) []memmap.FileRange {
	t.Helper()
	mf.mu.Lock()
	defer mf.mu.Unlock()
	var zeroed []memmap.FileRange
	for _, set := range []*unwasteSet{&mf.zeroedHome, &mf.unzeroedHome} {
		for seg := set.FirstSegment(); seg.Ok(); seg = seg.NextSegment() {
			fr := seg.Range()
			if set == &mf.zeroedHome {
				zeroed = append(zeroed, fr)
				if !mf.unzeroedHome.IsEmptyRange(fr) {
					t.Fatalf("%v is both zeroed ahead and not:\n%s", fr, mf.stringLocked())
				}
			}
			for start := fr.Start; start < fr.End; start += hostarch.PageSize {
				if !mf.keptHome.FindSegment(start).Ok() && !mf.agedHome.FindSegment(start).Ok() {
					t.Fatalf("page %#x of %v is not kept:\n%s", start, fr, mf.stringLocked())
				}
			}
		}
	}
	return zeroed
}

// waitForZeroedAhead waits until the kept home waste that mf's releaser has
// zeroed ahead is want.
func waitForZeroedAhead(t *testing.T, mf *MemoryFile, want ...memmap.FileRange) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		got := zeroedAhead(t, mf)
		if slices.Equal(got, want) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("kept waste zeroed ahead is %v, want %v", got, want)
		}
		time.Sleep(time.Millisecond)
	}
}

// The releaser zeroes the waste that it keeps ahead, in a home whose owner
// recycled waste in this aging period or the last, and in no other: only its
// pages that hold data, holes staying holes; and releases instead a piece of
// which the host holds less than half. An allocation that recycles waste
// zeroed ahead does not zero it again, and zeroes the rest; waste that is
// recycled, released, or no longer kept, is zeroed ahead no more.
func TestHomeWasteZeroedAhead(t *testing.T) {
	mf := newHomeTestMemFDMemoryFile(t, 2)
	owner := NewHomeOwner()
	home, err := mf.ReserveHome(owner)
	if err != nil {
		t.Fatal(err)
	}
	holdAging(mf)
	alloc := func(fr memmap.FileRange, wantRecycled uint64) {
		t.Helper()
		var recycled uint64
		if got, err := mf.AllocateAt(fr, AllocOpts{Kind: usage.Anonymous, Recycled: &recycled}); err != nil || got != fr {
			t.Fatalf("AllocateAt(%v) = %v, %v", fr, got, err)
		}
		if recycled != wantRecycled {
			t.Fatalf("AllocateAt(%v) recycled %d bytes, want %d", fr, recycled, wantRecycled)
		}
	}
	const page = hostarch.PageSize

	// Freed before the home recycled any: kept as it is. AllocateAt commits
	// page 0 of the 2 MiB (MemoryFileOpts.AdviseNoHugepage).
	run := slotRange(home, 0, 512)
	alloc(run, 0)
	fillPages(t, mf, slotRange(home, 1, 300), 0x5a)
	mf.DecRef(run)
	time.Sleep(3 * releaserPause)
	if got := zeroedAhead(t, mf); len(got) != 0 {
		t.Fatalf("kept waste %v was zeroed ahead in a home that recycled none", got)
	}
	if !pagesHold(t, mf, slotRange(home, 1, 300), 0x5a) {
		t.Fatal("kept waste was zeroed ahead in a home that recycled none")
	}

	// Recycling a page of it has the rest zeroed ahead, holes kept (and
	// checked first: reading a hole of shmem commits it).
	alloc(slotRange(home, 0, 1), page)
	waitForZeroedAhead(t, mf, slotRange(home, 1, 511))
	if got := dataPages(t, mf, run); len(got) != 301 || got[300] != 300 {
		t.Fatalf("pages with data in waste zeroed ahead: %v, want 0 to 300", got)
	}
	if !pagesHold(t, mf, run, 0) {
		t.Fatal("kept waste zeroed ahead holds data")
	}

	// Recycled, it is not zeroed again: data written behind the allocator's
	// back stays. (AllocateAt writes the first byte that it allocates in
	// each 2 MiB, to commit it; see MemoryFileOpts.AdviseNoHugepage.)
	fillPages(t, mf, slotRange(home, 5, 1), 0x77)
	alloc(slotRange(home, 4, 2), 2*page)
	if !pagesHold(t, mf, slotRange(home, 5, 1), 0x77) {
		t.Fatal("recycled waste zeroed ahead was zeroed again")
	}
	waitForZeroedAhead(t, mf, slotRange(home, 1, 3), slotRange(home, 6, 506))

	// Waste freed while the releaser is held is not zeroed ahead; an
	// allocation across it and waste zeroed ahead zeroes it alone.
	mf.mu.Lock()
	mf.holdReleaserLocked()
	mf.mu.Unlock()
	fillPages(t, mf, slotRange(home, 5, 1), 0x5a)
	mf.DecRef(slotRange(home, 5, 1))
	fillPages(t, mf, slotRange(home, 6, 1), 0x77)
	alloc(slotRange(home, 5, 2), 2*page)
	if !pagesHold(t, mf, slotRange(home, 5, 1), 0) || !pagesHold(t, mf, slotRange(home, 6, 1), 0x77) {
		t.Fatal("recycling waste zeroed ahead and not zeroed the wrong part")
	}
	mf.mu.Lock()
	mf.unholdReleaserLocked()
	mf.mu.Unlock()
	waitForZeroedAhead(t, mf, slotRange(home, 1, 3), slotRange(home, 7, 505))

	// A piece of which the host holds less than half is released rather than
	// zeroed ahead.
	sparse := slotRange(home, 1024, 512)
	alloc(sparse, 0)
	fillPages(t, mf, slotRange(home, 1030, 3), 0x5a)
	mf.DecRef(sparse)
	for deadline := time.Now().Add(5 * time.Second); len(dataPages(t, mf, sparse)) != 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("mostly empty kept waste %v was not released: pages %v hold data", sparse, dataPages(t, mf, sparse))
		}
	}
	if got, want := keptHomeWaste(mf), []memmap.FileRange{slotRange(home, 1, 3), slotRange(home, 7, 505)}; !slices.Equal(got, want) {
		t.Fatalf("kept home waste is %v, want %v", got, want)
	}
	waitForZeroedAhead(t, mf, slotRange(home, 1, 3), slotRange(home, 7, 505))

	// Released, it is zeroed ahead no more.
	unholdAging(mf)
	waitForRelease(t, mf)
	waitForZeroedAhead(t, mf)
	mf.DecRef(slotRange(home, 0, 1))
	mf.DecRef(slotRange(home, 4, 3))
	waitForRelease(t, mf)

	// A home that recycled none for two agings has none zeroed ahead.
	holdAging(mf)
	mf.mu.Lock()
	recycled, agings := mf.homes[home.Start/chunkSize].recycled, mf.agings
	mf.mu.Unlock()
	if recycled+1 > agings {
		t.Fatalf("the home recycled waste at aging %d, not two before %d", recycled-1, agings)
	}
	alloc(run, 0)
	fillPages(t, mf, run, 0x5a)
	mf.DecRef(run)
	time.Sleep(3 * releaserPause)
	if got := zeroedAhead(t, mf); len(got) != 0 {
		t.Fatalf("kept waste %v was zeroed ahead in a home that recycled none lately", got)
	}
	if !pagesHold(t, mf, run, 0x5a) {
		t.Fatal("kept waste was zeroed ahead in a home that recycled none lately")
	}

	// A home that loses its owner has none zeroed ahead, nor kept.
	alloc(slotRange(home, 0, 1), page)
	waitForZeroedAhead(t, mf, slotRange(home, 1, 511))
	mf.DisownHome(owner, home)
	waitForZeroedAhead(t, mf)
	if got := keptHomeWaste(mf); len(got) != 0 {
		t.Fatalf("a home without an owner keeps waste %v", got)
	}
	mf.DecRef(slotRange(home, 0, 1))
	waitForRelease(t, mf)
}

// AllocateAt counts in AllocOpts.Recycled the bytes of the waste it recycles
// that the host holds, not its holes, nor free slots.
func TestHomeRecycledResident(t *testing.T) {
	mf := newHomeTestMemFDMemoryFile(t, 2)
	home, err := mf.ReserveHome(NewHomeOwner())
	if err != nil {
		t.Fatal(err)
	}
	mf.mu.Lock()
	mf.holdReleaserLocked()
	mf.mu.Unlock()
	defer func() {
		mf.mu.Lock()
		mf.unholdReleaserLocked()
		mf.mu.Unlock()
	}()
	recycledBy := func(fr memmap.FileRange) uint64 {
		t.Helper()
		var recycled uint64
		if got, err := mf.AllocateAt(fr, AllocOpts{Kind: usage.Anonymous, Recycled: &recycled}); err != nil || got != fr {
			t.Fatalf("AllocateAt(%v) = %v, %v", fr, got, err)
		}
		return recycled
	}

	// AllocateAt commits page 0 of the 2 MiB (AdviseNoHugepage).
	run := slotRange(home, 0, 512)
	if got := recycledBy(run); got != 0 {
		t.Errorf("free slots recycled %d bytes, want 0", got)
	}
	fillPages(t, mf, slotRange(home, 100, 3), 0x5a)
	mf.DecRef(run)
	if got, want := recycledBy(run), uint64(4*hostarch.PageSize); got != want {
		t.Errorf("waste with 4 pages of data recycled %d bytes, want %d", got, want)
	}
	if got, want := dataPages(t, mf, run), []uint64{0, 100, 101, 102}; !slices.Equal(got, want) {
		t.Errorf("pages with data in recycled waste: %v, want %v", got, want)
	}
}

// Kept waste that spans two home chunks, adjacent in the file, is zeroed
// ahead in the one whose owner recycled waste lately and not in the other. The
// releaser once looked past the other for a piece to zero by asking for the
// waste that starts in the next chunk, found the same, and spun.
func TestHomeWasteZeroedAheadAcrossHomes(t *testing.T) {
	mf := newHomeTestMemFDMemoryFile(t, 2)
	low, err := mf.ReserveHome(NewHomeOwner())
	if err != nil {
		t.Fatal(err)
	}
	high, err := mf.ReserveHome(NewHomeOwner())
	if err != nil {
		t.Fatal(err)
	}
	if high.Start != low.End {
		t.Fatalf("homes %v and %v are not adjacent", low, high)
	}
	holdAging(mf)
	defer func() {
		unholdAging(mf)
		waitForRelease(t, mf)
	}()
	alloc := func(fr memmap.FileRange) {
		t.Helper()
		if got, err := mf.AllocateAt(fr, AllocOpts{Kind: usage.Anonymous}); err != nil || got != fr {
			t.Fatalf("AllocateAt(%v) = %v, %v", fr, got, err)
		}
		fillPages(t, mf, fr, 0x5a)
	}

	// The high home's owner recycles waste.
	r := slotRange(high, 64, 1)
	alloc(r)
	mf.DecRef(r)
	alloc(r)
	defer mf.DecRef(r)

	// Waste across the homes' boundary.
	a := memmap.FileRange{Start: low.End - 2*hostarch.PageSize, End: low.End}
	b := slotRange(high, 0, 2)
	alloc(a)
	alloc(b)
	mf.DecRef(a)
	mf.DecRef(b)
	waitForZeroedAhead(t, mf, b)
	if !pagesHold(t, mf, a, 0x5a) {
		t.Fatal("kept waste was zeroed ahead in a home that recycled none")
	}
}
