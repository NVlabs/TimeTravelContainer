// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ttcsnapshot

import (
	"errors"
	"math"
	"reflect"
	"slices"
	"testing"
)

// hugeHalfEntries returns the entries of half of the 2 MiB page with identity
// page, whose bytes chunk holds.
func hugeHalfEntries(page MemoryPageIdentity, half uint64, chunk ObjectID) []MemoryTableEntry {
	entries := make([]MemoryTableEntry, PagesPerMemoryTable)
	for slot := range entries {
		identity := page
		identity.LogicalSequence += half*PagesPerMemoryTable + uint64(slot)
		identity.VersionSequence += half*PagesPerMemoryTable + uint64(slot)
		entries[slot] = MemoryTableEntry{
			Slot: uint8(slot), Location: MemoryPageLocation{Chunk: chunk, Page: uint8(slot), Huge: true}, Identity: identity, Huge: true,
		}
	}
	return entries
}

// hugeHalfFirst returns the first of hugeHalfEntries(page, half, chunk), as
// NewMemoryTable.Half gives a table of a half.
func hugeHalfFirst(page MemoryPageIdentity, half uint64, chunk ObjectID) *MemoryTableEntry {
	page.LogicalSequence += half * PagesPerMemoryTable
	page.VersionSequence += half * PagesPerMemoryTable
	return &MemoryTableEntry{Location: MemoryPageLocation{Chunk: chunk, Huge: true}, Identity: page, Huge: true}
}

// A 2 MiB page is mapped by a table of each of its halves, each of which
// records its identity once and refers to the chunk of its half; the tree
// lists its base pages, marked, with the identities they derive. A capture
// of the page shares its halves, and one of its base pages, once it is
// split, the pages of its halves; but one of a 2 MiB page finds no half
// where the graph holds only base pages.
func TestHugePageTablesMapA2MiBPage(t *testing.T) {
	directory := t.TempDir()
	store, err := Open(directory)
	if err != nil {
		t.Fatal(err)
	}
	origin, err := store.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	chunks, err := store.ReserveObjects(origin, []ObjectKind{ObjectKindMemoryChunk, ObjectKindMemoryChunk, ObjectKindMemoryChunk})
	if err != nil {
		t.Fatal(err)
	}
	page := MemoryPageIdentity{LogicalAllocator: [16]byte{1}, LogicalSequence: 3 * pagesPerHugePage, VersionAllocator: [16]byte{2}, VersionSequence: 5 * pagesPerHugePage, References: 1}
	const index = 7 * pagesPerHugePage
	before := store.Stats().Objects
	if err := store.CommitMemoryTables(origin, []NewMemoryTable{
		{Root: "memory/a", Index: index, Entries: hugeHalfEntries(page, 0, chunks[0])},
		{Root: "memory/a", Index: index + PagesPerMemoryTable, Entries: hugeHalfEntries(page, 1, chunks[1])},
	}, chunks[:2]); err != nil {
		t.Fatal(err)
	}
	// Two chunks, two tables, and five nodes above them.
	if got := store.Stats().Objects - before; got != 2+2+memoryTreeLevels-1 {
		t.Fatalf("mapping a 2 MiB page created %d objects", got)
	}
	check := func(store *Store) {
		t.Helper()
		entries := memoryEntriesByIndex(t, store, "memory/a")
		if len(entries) != pagesPerHugePage {
			t.Fatalf("memory/a maps %d pages, want %d", len(entries), pagesPerHugePage)
		}
		for half := uint64(0); half < 2; half++ {
			for _, want := range hugeHalfEntries(page, half, chunks[half]) {
				got := entries[index+half*PagesPerMemoryTable+uint64(want.Slot)]
				if !got.Huge || got.Location != want.Location || got.Identity != want.Identity {
					t.Fatalf("half %d slot %d is %+v, want %+v", half, want.Slot, got, want)
				}
			}
		}
		halves := 0
		for _, object := range store.Inspect().Objects {
			if object.ID.Kind == ObjectKindMemoryTable && object.Data[0] == memoryTableFormatHugeHalf {
				if len(object.Data) != memoryTableHugeHalfSize {
					t.Fatalf("a table of a half of a 2 MiB page has %d bytes, want %d", len(object.Data), memoryTableHugeHalfSize)
				}
				halves++
			}
		}
		if halves != 2 {
			t.Fatalf("the graph has %d tables of halves of 2 MiB pages, want 2", halves)
		}
	}
	check(store)

	// The halves are shared whole by a 2 MiB page, and page by page by base
	// pages.
	identities := make([]MemoryPageIdentity, 0, pagesPerHugePage)
	huge := make([]bool, 0, pagesPerHugePage)
	for half := uint64(0); half < 2; half++ {
		for _, entry := range hugeHalfEntries(page, half, chunks[half]) {
			identities = append(identities, entry.Identity)
			huge = append(huge, true)
		}
	}
	locations, pins, err := store.HoldMemoryPagesOfReusing("pins/huge", identities, huge, MemoryReuse{})
	if err != nil {
		t.Fatal(err)
	}
	for i, location := range locations {
		if want := (MemoryPageLocation{Chunk: chunks[i/PagesPerMemoryTable], Page: uint8(i % PagesPerMemoryTable), Huge: true}); location != want {
			t.Fatalf("base page %d of the 2 MiB page is held at %+v, want %+v", i, location, want)
		}
	}
	if err := store.DeletePins(pins); err != nil {
		t.Fatal(err)
	}
	// Once the 2 MiB page is split, its base pages, which keep its
	// identities, share the pages of its halves in a table of the first
	// format.
	if locations, pins, err = store.HoldMemoryPagesReusing("pins/base", identities[:PagesPerMemoryTable], MemoryReuse{}); err != nil {
		t.Fatal(err)
	}
	split := make([]MemoryTableEntry, PagesPerMemoryTable)
	for slot, location := range locations {
		if want := (MemoryPageLocation{Chunk: chunks[0], Page: uint8(slot)}); location != want {
			t.Fatalf("base page %d of the split page is held at %+v, want %+v", slot, location, want)
		}
		split[slot] = MemoryTableEntry{Slot: uint8(slot), Location: location, Identity: identities[slot]}
	}
	before = store.Stats().Objects
	if err := store.CommitMemoryTables(origin, []NewMemoryTable{{Root: "memory/split", Index: 0, Entries: split}}, nil); err != nil {
		t.Fatalf("the base pages of a split 2 MiB page do not share its half: %v", err)
	}
	if err := store.DeletePins(pins); err != nil {
		t.Fatal(err)
	}
	// A table and the nodes above it.
	if got := store.Stats().Objects - before; got != 1+memoryTreeLevels-1 {
		t.Fatalf("mapping the base pages of a half of a 2 MiB page created %d objects", got)
	}
	checkSplit := func(store *Store) {
		t.Helper()
		entries := memoryEntriesByIndex(t, store, "memory/split")
		if len(entries) != PagesPerMemoryTable {
			t.Fatalf("memory/split maps %d pages, want %d", len(entries), PagesPerMemoryTable)
		}
		for index, entry := range entries {
			if entry.Huge || entry.Location != (MemoryPageLocation{Chunk: chunks[0], Page: uint8(index)}) || entry.Identity != identities[index] {
				t.Fatalf("base page %d of the split page is %+v", index, entry)
			}
		}
	}
	checkSplit(store)

	// Base pages of another page, in a table of the first format: a 2 MiB
	// page of their identities finds no half of it.
	other := page
	other.LogicalSequence += pagesPerHugePage
	base := make([]MemoryTableEntry, PagesPerMemoryTable)
	otherIdentities := make([]MemoryPageIdentity, PagesPerMemoryTable)
	for slot := range base {
		identity := other
		identity.LogicalSequence += uint64(slot)
		identity.VersionSequence += uint64(slot)
		base[slot] = MemoryTableEntry{Slot: uint8(slot), Location: MemoryPageLocation{Chunk: chunks[2], Page: uint8(slot)}, Identity: identity}
		otherIdentities[slot] = identity
	}
	if err := store.CommitMemoryTables(origin, []NewMemoryTable{{Root: "memory/b", Index: 0, Entries: base}}, chunks[2:]); err != nil {
		t.Fatal(err)
	}
	otherHuge := make([]bool, len(otherIdentities))
	for i := range otherHuge {
		otherHuge[i] = true
	}
	if locations, pins, err = store.HoldMemoryPagesOfReusing("pins/other", otherIdentities, otherHuge, MemoryReuse{}); err != nil || !locations[0].Chunk.IsZero() {
		t.Fatalf("a 2 MiB page found base pages at %+v (%v)", locations[0], err)
	}
	if err := store.DeletePins(pins); err != nil {
		t.Fatal(err)
	}

	// A half whose pages do not continue its page's identity, each at its
	// slot of the half's chunk, is refused.
	for what, corrupt := range map[string]func(*MemoryTableEntry){
		"a page of another version":           func(entry *MemoryTableEntry) { entry.Identity.VersionSequence++ },
		"a page of another logical allocator": func(entry *MemoryTableEntry) { entry.Identity.LogicalAllocator[0]++ },
		"a page of another version allocator": func(entry *MemoryTableEntry) { entry.Identity.VersionAllocator[0]++ },
		"a page of other references":          func(entry *MemoryTableEntry) { entry.Identity.References++ },
		"a page in another chunk":             func(entry *MemoryTableEntry) { entry.Location.Chunk = chunks[1] },
		"a page at another place":             func(entry *MemoryTableEntry) { entry.Location.Page++ },
	} {
		bad := hugeHalfEntries(page, 0, chunks[0])
		corrupt(&bad[9])
		if err := store.CommitMemoryTables(origin, []NewMemoryTable{{Root: "memory/c", Index: index, Entries: bad}}, nil); err == nil {
			t.Fatalf("a half of a 2 MiB page with %s was committed", what)
		}
	}
	mixed := hugeHalfEntries(page, 0, chunks[0])
	mixed[5].Huge, mixed[5].Location.Huge = false, false
	if err := store.CommitMemoryTables(origin, []NewMemoryTable{{Root: "memory/c", Index: index, Entries: mixed[5:]}}, nil); err == nil {
		t.Fatal("base pages among pages of a 2 MiB page were committed")
	}

	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if store, err = Open(directory); err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	check(store)
	checkSplit(store)
}

// A capture's pages that the graph holds are found, whatever pages that it
// does not hold come before them: of a half of a 2 MiB page whose first page
// it does not hold, of the half before, or of a half that the next pages do
// not continue; or one of a 2 MiB page before a base page.
func TestHoldFindsTheHalvesAfterOnesTheGraphLacks(t *testing.T) {
	store, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	origin, err := store.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	chunks, err := store.ReserveObjects(origin, []ObjectKind{ObjectKindMemoryChunk, ObjectKindMemoryChunk, ObjectKindMemoryChunk})
	if err != nil {
		t.Fatal(err)
	}
	page := MemoryPageIdentity{LogicalAllocator: [16]byte{1}, LogicalSequence: 3 * pagesPerHugePage, VersionAllocator: [16]byte{2}, VersionSequence: 5 * pagesPerHugePage, References: 1}
	// And base pages of another, in a table of the first format.
	base := page
	base.LogicalAllocator[0] = 9
	baseEntries := make([]MemoryTableEntry, PagesPerMemoryTable)
	for slot := range baseEntries {
		identity := base
		identity.LogicalSequence += uint64(slot)
		identity.VersionSequence += uint64(slot)
		baseEntries[slot] = MemoryTableEntry{Slot: uint8(slot), Location: MemoryPageLocation{Chunk: chunks[2], Page: uint8(slot)}, Identity: identity}
	}
	if err := store.CommitMemoryTables(origin, []NewMemoryTable{
		{Root: "memory/a", Index: 0, Entries: hugeHalfEntries(page, 0, chunks[0])},
		{Root: "memory/a", Index: PagesPerMemoryTable, Entries: hugeHalfEntries(page, 1, chunks[1])},
		{Root: "memory/b", Index: 0, Entries: baseEntries},
	}, chunks); err != nil {
		t.Fatal(err)
	}
	// The page before the one the graph holds, and one whose upper half
	// is its version's, but not its lower.
	before := page
	before.LogicalSequence -= pagesPerHugePage
	before.VersionSequence -= pagesPerHugePage
	other := page
	other.VersionSequence += pagesPerHugePage
	var identities []MemoryPageIdentity
	var want []MemoryPageLocation
	add := func(page MemoryPageIdentity, half uint64, pages int, held bool) {
		for _, entry := range hugeHalfEntries(page, half, chunks[half])[:pages] {
			identities = append(identities, entry.Identity)
			if held {
				want = append(want, entry.Location)
			} else {
				want = append(want, MemoryPageLocation{})
			}
		}
	}
	add(before, 1, PagesPerMemoryTable, false)
	add(page, 0, PagesPerMemoryTable, true)
	add(other, 0, 3, false)
	add(page, 1, PagesPerMemoryTable, true)
	add(before, 0, 1, false)
	add(page, 0, 1, true)
	huge := make([]bool, len(identities), len(identities)+2)
	for i := range huge {
		huge[i] = true
	}
	// A base page of a 2 MiB page finds no base page, but the base page
	// that follows, not of one, does.
	identities = append(identities, baseEntries[0].Identity, baseEntries[1].Identity)
	want = append(want, MemoryPageLocation{}, baseEntries[1].Location)
	huge = append(huge, true, false)
	locations, pins, err := store.HoldMemoryPagesOfReusing("pins/held", identities, huge, MemoryReuse{})
	if err != nil {
		t.Fatal(err)
	}
	for i := range want {
		if locations[i] != want[i] {
			t.Fatalf("page %d, %+v, is held at %+v, want %+v", i, identities[i], locations[i], want[i])
		}
	}
	if len(pins) != 3 {
		t.Errorf("the capture's pages are pinned in %d chunks, want 3", len(pins))
	}
	if err := store.DeletePins(pins); err != nil {
		t.Fatal(err)
	}
}

// The pages of a half of a 2 MiB page are indexed as its table lists them,
// whether the graph maps them first, maps them at another place too, or maps
// other pages of their block; released, they leave the index empty.
func TestHugeHalvesAreIndexedAsTheirPages(t *testing.T) {
	store, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	origin, err := store.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	kinds := make([]ObjectKind, 6)
	for i := range kinds {
		kinds[i] = ObjectKindMemoryChunk
	}
	chunks, err := store.ReserveObjects(origin, kinds)
	if err != nil {
		t.Fatal(err)
	}
	// check compares the index with one of the pages of the graph's tables,
	// each decoded and held.
	check := func(when string) {
		t.Helper()
		want := newMemoryPageIndex()
		for _, object := range store.Inspect().Objects {
			if !memoryObjectIndexable(object) {
				continue
			}
			pages, err := appendMemoryObjectPages(nil, object)
			if err != nil {
				t.Fatal(err)
			}
			want.holdAll(pages)
		}
		store.mu.RLock()
		defer store.mu.RUnlock()
		if got, wanted := memoryPageIndexContents(store.memoryPages), memoryPageIndexContents(want); !reflect.DeepEqual(got, wanted) {
			t.Fatalf("%s, the index holds\n%+v\nwant\n%+v", when, got, wanted)
		}
		// Each value is interned for as many records as name it.
		allocators := make([]uint32, len(store.memoryPages.allocators.uses))
		chunks := make([]uint32, len(store.memoryPages.chunks.uses))
		for _, block := range store.memoryPages.blocks {
			for _, record := range block.records {
				allocators[record.allocator]++
				chunks[record.chunk]++
			}
		}
		allocators[0], chunks[0] = 0, 0
		if !reflect.DeepEqual(allocators, store.memoryPages.allocators.uses) || !reflect.DeepEqual(chunks, store.memoryPages.chunks.uses) {
			t.Fatalf("%s, allocators are interned for %v records and chunks for %v, want %v and %v", when,
				store.memoryPages.allocators.uses, store.memoryPages.chunks.uses, allocators, chunks)
		}
	}
	commit := func(root string, tables []NewMemoryTable, chunks []ObjectID) {
		t.Helper()
		for i := range tables {
			tables[i].Root = root
		}
		if err := store.CommitMemoryTables(origin, tables, chunks); err != nil {
			t.Fatal(err)
		}
	}
	page := MemoryPageIdentity{LogicalAllocator: [16]byte{1}, LogicalSequence: 4 * pagesPerHugePage, VersionAllocator: [16]byte{2}, VersionSequence: 6 * pagesPerHugePage, References: 1}
	const index = 3 * pagesPerHugePage
	commit("memory/a", []NewMemoryTable{
		{Index: index, Entries: hugeHalfEntries(page, 0, chunks[0])},
		{Index: index + PagesPerMemoryTable, Entries: hugeHalfEntries(page, 1, chunks[1])},
	}, chunks[:2])
	check("once a 2 MiB page is mapped")
	// Its first half at another place.
	commit("memory/b", []NewMemoryTable{{Index: index, Entries: hugeHalfEntries(page, 0, chunks[2])}}, chunks[2:3])
	check("once a half is mapped at another place too")
	// Base pages of a block, and then a half of a 2 MiB page of their
	// allocator in the same block, of other versions.
	next := page
	next.LogicalSequence += pagesPerHugePage
	base := hugeHalfEntries(next, 1, chunks[3])
	for slot := range base {
		base[slot].Huge, base[slot].Location.Huge = false, false
		base[slot].Identity.VersionAllocator = [16]byte{3}
	}
	commit("memory/c", []NewMemoryTable{{Index: 0, Entries: base[:100]}}, chunks[3:4])
	next.VersionSequence += 4 * pagesPerHugePage
	commit("memory/d", []NewMemoryTable{{Index: index, Entries: hugeHalfEntries(next, 1, chunks[4])}}, chunks[4:5])
	check("once a half of a block with other pages is mapped")
	// The same table, shared.
	commit("memory/e", []NewMemoryTable{{Index: index, Entries: hugeHalfEntries(page, 0, chunks[0])}}, nil)
	check("once a half is shared")
	release := func(roots ...string) {
		t.Helper()
		if err := store.ReleaseRoots(roots); err != nil {
			t.Fatal(err)
		}
		for {
			collected, err := store.Collect(4096)
			if err != nil {
				t.Fatal(err)
			}
			if collected == 0 {
				break
			}
		}
	}
	// A half that shares its block with another place of its pages, and
	// one that shares it with other pages, and then a half alone in its
	// block, which the shared table still maps, and then the halves the
	// others left alone in their blocks.
	release("memory/b", "memory/d")
	check("once halves that shared their blocks are released")
	release("memory/a")
	check("once a half's table is released by one of its roots")
	release("memory/c", "memory/e")
	check("once all are released")
	store.mu.RLock()
	defer store.mu.RUnlock()
	if pages := memoryPageIndexContents(store.memoryPages); len(pages) != 0 || len(store.memoryPages.allocators.indexes) != 0 || len(store.memoryPages.chunks.indexes) != 0 {
		t.Fatalf("released, the index holds %+v, %d allocators and %d chunks", pages, len(store.memoryPages.allocators.indexes), len(store.memoryPages.chunks.indexes))
	}
}

// A table of a half of a 2 MiB page given by its first page is the table its
// 256 entries are: committed so, it shares that one, and one committed so is
// shared by them. A first page that is no half's, or one given with entries
// too, is refused.
func TestHugeHalfTableByItsFirstPage(t *testing.T) {
	store, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	origin, err := store.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	chunks, err := store.ReserveObjects(origin, []ObjectKind{ObjectKindMemoryChunk, ObjectKindMemoryChunk})
	if err != nil {
		t.Fatal(err)
	}
	page := MemoryPageIdentity{LogicalAllocator: [16]byte{1}, LogicalSequence: 3 * pagesPerHugePage, VersionAllocator: [16]byte{2}, VersionSequence: 5 * pagesPerHugePage, References: 1}
	const index = 7 * pagesPerHugePage
	first := func(half uint64) *MemoryTableEntry { return hugeHalfFirst(page, half, chunks[half]) }
	tables := func() int {
		n := 0
		for _, object := range store.Inspect().Objects {
			if object.ID.Kind == ObjectKindMemoryTable {
				n++
			}
		}
		return n
	}
	// The lower half by its first page, and the upper by its entries.
	if err := store.CommitMemoryTables(origin, []NewMemoryTable{
		{Root: "memory/a", Index: index, Half: first(0)},
		{Root: "memory/a", Index: index + PagesPerMemoryTable, Entries: hugeHalfEntries(page, 1, chunks[1])},
	}, chunks); err != nil {
		t.Fatal(err)
	}
	if got := tables(); got != 2 {
		t.Fatalf("the graph has %d tables, want 2", got)
	}
	entries := memoryEntriesByIndex(t, store, "memory/a")
	for half := uint64(0); half < 2; half++ {
		for _, want := range hugeHalfEntries(page, half, chunks[half]) {
			if got := entries[index+half*PagesPerMemoryTable+uint64(want.Slot)]; !got.Huge || got.Location != want.Location || got.Identity != want.Identity {
				t.Fatalf("half %d slot %d is %+v, want %+v", half, want.Slot, got, want)
			}
		}
	}
	// Each shares the other's form.
	if err := store.CommitMemoryTables(origin, []NewMemoryTable{
		{Root: "memory/b", Index: index, Entries: hugeHalfEntries(page, 0, chunks[0])},
		{Root: "memory/b", Index: index + PagesPerMemoryTable, Half: first(1)},
	}, nil); err != nil {
		t.Fatal(err)
	}
	if got := tables(); got != 2 {
		t.Fatalf("the graph has %d tables once the halves are shared, want 2", got)
	}
	// Its pages are held as a half's.
	var found []MemoryPageLocation
	pins, err := store.HoldMemoryPageRunsReusing("pins/a", []MemoryPageRun{{First: first(0).Identity, Pages: pagesPerHugePage, Huge: true}}, MemoryReuse{},
		func(run, page int, location MemoryPageLocation) {
			if run != 0 || page != len(found) {
				t.Errorf("page %d of run %d is found after %d pages", page, run, len(found))
			}
			found = append(found, location)
		})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.DeletePins(pins); err != nil {
		t.Fatal(err)
	}
	for i, location := range found {
		if want := (MemoryPageLocation{Chunk: chunks[i/PagesPerMemoryTable], Page: uint8(i % PagesPerMemoryTable), Huge: true}); location != want {
			t.Fatalf("page %d of the 2 MiB page is held at %+v, want %+v", i, location, want)
		}
	}
	if len(found) != pagesPerHugePage {
		t.Fatalf("%d pages of the 2 MiB page are held, want %d", len(found), pagesPerHugePage)
	}

	for what, corrupt := range map[string]func(table *NewMemoryTable){
		"entries too":           func(table *NewMemoryTable) { table.Entries = hugeHalfEntries(page, 0, chunks[0]) },
		"a first page past 0":   func(table *NewMemoryTable) { table.Half.Slot = 1 },
		"its bytes past 0":      func(table *NewMemoryTable) { table.Half.Location.Page = 1 },
		"a base page":           func(table *NewMemoryTable) { table.Half.Huge = false },
		"a chunk of base pages": func(table *NewMemoryTable) { table.Half.Location.Huge = false },
		"an unaligned page": func(table *NewMemoryTable) {
			table.Half.Identity.LogicalSequence++
			table.Half.Identity.VersionSequence++
		},
		"a version of the other": func(table *NewMemoryTable) { table.Half.Identity.VersionSequence += PagesPerMemoryTable },
		"no references":          func(table *NewMemoryTable) { table.Half.Identity.References = 0 },
		"no chunk":               func(table *NewMemoryTable) { table.Half.Location.Chunk = ObjectID{} },
	} {
		table := NewMemoryTable{Root: "memory/c", Index: index, Half: first(0)}
		corrupt(&table)
		if err := store.CommitMemoryTables(origin, []NewMemoryTable{table}, nil); err == nil {
			t.Fatalf("a half of a 2 MiB page by its first page with %s was committed", what)
		}
	}
}

// Held by runs, the pages of a capture are found where held one at a time, in
// run and page order; a run of no pages finds none, and one that overflows
// its sequences is refused.
func TestHoldMemoryPageRunsAsPages(t *testing.T) {
	store, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	origin, err := store.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	chunks, err := store.ReserveObjects(origin, []ObjectKind{ObjectKindMemoryChunk, ObjectKindMemoryChunk, ObjectKindMemoryChunk})
	if err != nil {
		t.Fatal(err)
	}
	page := MemoryPageIdentity{LogicalAllocator: [16]byte{1}, LogicalSequence: 3 * pagesPerHugePage, VersionAllocator: [16]byte{2}, VersionSequence: 5 * pagesPerHugePage, References: 1}
	base := page
	base.LogicalAllocator[0] = 9
	baseEntries := make([]MemoryTableEntry, 0, PagesPerMemoryTable)
	for slot := 0; slot < PagesPerMemoryTable; slot += 2 {
		identity := base
		identity.LogicalSequence += uint64(slot)
		identity.VersionSequence += uint64(slot)
		baseEntries = append(baseEntries, MemoryTableEntry{Slot: uint8(slot), Location: MemoryPageLocation{Chunk: chunks[2], Page: uint8(slot)}, Identity: identity})
	}
	if err := store.CommitMemoryTables(origin, []NewMemoryTable{
		{Root: "memory/a", Index: 0, Entries: hugeHalfEntries(page, 0, chunks[0])},
		{Root: "memory/a", Index: PagesPerMemoryTable, Entries: hugeHalfEntries(page, 1, chunks[1])},
		{Root: "memory/b", Index: 0, Entries: baseEntries},
	}, chunks); err != nil {
		t.Fatal(err)
	}
	before := page
	before.LogicalSequence -= pagesPerHugePage
	before.VersionSequence -= pagesPerHugePage
	runs := []MemoryPageRun{
		{First: before, Pages: pagesPerHugePage, Huge: true},
		{First: page, Pages: pagesPerHugePage, Huge: true},
		{First: base, Pages: 0},
		{First: base, Pages: PagesPerMemoryTable},
		{First: page, Pages: 5},
		{First: base, Pages: 3, Huge: true},
	}
	// The pages of the 2 MiB page as its, and its first 5 as base pages;
	// the even base pages, but none of them as a 2 MiB page's.
	var want []MemoryPageLocation
	var identities []MemoryPageIdentity
	var huge []bool
	for i, run := range runs {
		for k := 0; k < run.Pages; k++ {
			identity := run.First
			identity.LogicalSequence += uint64(k)
			identity.VersionSequence += uint64(k)
			identities = append(identities, identity)
			huge = append(huge, run.Huge)
			var location MemoryPageLocation
			switch {
			case i == 1:
				location = MemoryPageLocation{Chunk: chunks[k/PagesPerMemoryTable], Page: uint8(k % PagesPerMemoryTable), Huge: true}
			case i == 3 && k%2 == 0:
				location = MemoryPageLocation{Chunk: chunks[2], Page: uint8(k)}
			case i == 4:
				location = MemoryPageLocation{Chunk: chunks[0], Page: uint8(k)}
			}
			want = append(want, location)
		}
	}
	starts := make([]int, len(runs))
	for i := range runs[1:] {
		starts[i+1] = starts[i] + runs[i].Pages
	}
	got := make([]MemoryPageLocation, len(identities))
	last := -1
	pins, err := store.HoldMemoryPageRunsReusing("pins/runs", runs, MemoryReuse{}, func(run, page int, location MemoryPageLocation) {
		if position := starts[run] + page; position <= last {
			t.Errorf("page %d of run %d is found after page %d of the runs", page, run, last)
		} else {
			last = position
		}
		got[starts[run]+page] = location
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(pins) != 3 {
		t.Errorf("the runs' pages are pinned in %d chunks, want 3", len(pins))
	}
	if err := store.DeletePins(pins); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("held by runs, the pages are at\n%+v\nwant\n%+v", got, want)
	}
	// And so they are held one at a time.
	locations, pins, err := store.HoldMemoryPagesOfReusing("pins/pages", identities, huge, MemoryReuse{})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.DeletePins(pins); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(locations, want) {
		t.Fatalf("held one at a time, the pages are at\n%+v\nwant\n%+v", locations, want)
	}
	overflow := page
	overflow.LogicalSequence = ^uint64(0)
	for what, run := range map[string]MemoryPageRun{
		"overflows its logical sequences": {First: overflow, Pages: 2},
		"has fewer than no pages":         {First: page, Pages: -1},
		"has an incomplete identity":      {First: MemoryPageIdentity{LogicalSequence: 1}, Pages: 1},
	} {
		if _, err := store.HoldMemoryPageRunsReusing("pins/bad", []MemoryPageRun{run}, MemoryReuse{}, func(int, int, MemoryPageLocation) {}); err == nil {
			t.Errorf("a run that %s was held", what)
		}
	}
}

// A half of a 2 MiB page held by a run is found whole where its pages are
// found one at a time: in the least chunk that holds it whole, of those an
// origin reuse allows, and not in a chunk that holds its pages as base pages;
// and so are its pages held as base pages, and by a run of a few of them.
func TestHoldFindsAHalfWholeAsItsPages(t *testing.T) {
	store, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	origins := make([]SnapshotID, 2)
	var chunks []ObjectID
	for i := range origins {
		if origins[i], err = store.AllocateWorking(); err != nil {
			t.Fatal(err)
		}
		reserved, err := store.ReserveObjects(origins[i], []ObjectKind{ObjectKindMemoryChunk, ObjectKindMemoryChunk, ObjectKindMemoryChunk})
		if err != nil {
			t.Fatal(err)
		}
		chunks = append(chunks, reserved...)
	}
	page := MemoryPageIdentity{LogicalAllocator: [16]byte{1}, LogicalSequence: 3 * pagesPerHugePage, VersionAllocator: [16]byte{2}, VersionSequence: 5 * pagesPerHugePage, References: 1}
	// Chunks 0 to 2 are of the first origin, 3 to 5 of the second. The
	// lower half is whole in chunks 1 and 4, and its pages are base pages
	// in chunk 0; the upper is whole in chunk 2, and its pages base pages
	// in chunk 3, but one, in chunk 5.
	basePages := func(half uint64, chunk ObjectID) []MemoryTableEntry {
		entries := hugeHalfEntries(page, half, chunk)
		for slot := range entries {
			entries[slot].Huge, entries[slot].Location.Huge = false, false
		}
		return entries
	}
	upper := basePages(1, chunks[3])
	stray := upper[7]
	stray.Location.Chunk = chunks[5]
	upper = slices.Delete(upper, 7, 8)
	for _, commit := range []struct {
		origin SnapshotID
		tables []NewMemoryTable
		chunks []ObjectID
	}{
		{origins[0], []NewMemoryTable{
			{Root: "memory/a", Index: 0, Half: hugeHalfFirst(page, 0, chunks[1])},
			{Root: "memory/a", Index: PagesPerMemoryTable, Half: hugeHalfFirst(page, 1, chunks[2])},
			{Root: "memory/b", Index: 0, Entries: basePages(0, chunks[0])},
		}, chunks[:3]},
		{origins[1], []NewMemoryTable{
			{Root: "memory/c", Index: 0, Half: hugeHalfFirst(page, 0, chunks[4])},
			{Root: "memory/d", Index: 0, Entries: upper},
			{Root: "memory/e", Index: 0, Entries: []MemoryTableEntry{stray}},
		}, chunks[3:]},
	} {
		if err := store.CommitMemoryTables(commit.origin, commit.tables, commit.chunks); err != nil {
			t.Fatal(err)
		}
	}
	runs := []MemoryPageRun{{First: page, Pages: pagesPerHugePage, Huge: true}, {First: page, Pages: pagesPerHugePage}, {First: page, Pages: 5, Huge: true}}
	starts := []int{0, pagesPerHugePage, 2 * pagesPerHugePage}
	// The same pages, one at a time: none continues the one before.
	var identities []MemoryPageIdentity
	var huge []bool
	var at []int
	for run := range runs {
		for k := 0; k < min(runs[run].Pages, PagesPerMemoryTable); k++ {
			for half := 0; half*PagesPerMemoryTable+k < runs[run].Pages; half++ {
				identity := page
				identity.LogicalSequence += uint64(half*PagesPerMemoryTable + k)
				identity.VersionSequence += uint64(half*PagesPerMemoryTable + k)
				identities = append(identities, identity)
				huge = append(huge, runs[run].Huge)
				at = append(at, starts[run]+half*PagesPerMemoryTable+k)
			}
		}
	}
	for _, reuse := range []MemoryReuse{{}, {Origins: []SnapshotID{origins[1]}, States: []SnapshotState{SnapshotSealedLocal}}} {
		got := make([]MemoryPageLocation, len(identities))
		pins, err := store.HoldMemoryPageRunsReusing("pins/runs", runs, reuse, func(run, page int, location MemoryPageLocation) {
			got[starts[run]+page] = location
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := store.DeletePins(pins); err != nil {
			t.Fatal(err)
		}
		locations, pins, err := store.HoldMemoryPagesOfReusing("pins/pages", identities, huge, reuse)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.DeletePins(pins); err != nil {
			t.Fatal(err)
		}
		want := make([]MemoryPageLocation, len(got))
		for i, location := range locations {
			want[at[i]] = location
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("with reuse %+v, held by runs, the pages are at\n%+v\nwant\n%+v", reuse, got, want)
		}
		// The lower half whole, from the least chunk reuse allows.
		wantChunk := chunks[1]
		if len(reuse.Origins) != 0 {
			wantChunk = chunks[4]
		}
		if got[0] != (MemoryPageLocation{Chunk: wantChunk, Huge: true}) || got[PagesPerMemoryTable-1] != (MemoryPageLocation{Chunk: wantChunk, Page: PagesPerMemoryTable - 1, Huge: true}) {
			t.Fatalf("with reuse %+v, the lower half is held at %+v to %+v", reuse, got[0], got[PagesPerMemoryTable-1])
		}
	}
}

// A visit of a memory tree's runs gives a half of a 2 MiB page at once, as
// its first page that the half's others follow, and any other page alone, in
// index order, from the graph and from an immutable catalog of it alike; and
// MemoryPageEntries gives each page the runs give.
func TestVisitMemoryPageRunsGivesAHalfAtOnce(t *testing.T) {
	store := openTestStore(t)
	origin, err := store.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	chunks, err := store.ReserveObjects(origin, []ObjectKind{ObjectKindMemoryChunk, ObjectKindMemoryChunk, ObjectKindMemoryChunk})
	if err != nil {
		t.Fatal(err)
	}
	page := MemoryPageIdentity{LogicalAllocator: [16]byte{1}, LogicalSequence: 3 * pagesPerHugePage, VersionAllocator: [16]byte{2}, VersionSequence: 5 * pagesPerHugePage, References: 1}
	upper := hugeHalfEntries(page, 1, chunks[1])
	// After the 2 MiB page, two base pages of its upper half, split, and one
	// of a chunk of its own.
	base := []MemoryTableEntry{
		{Slot: 0, Location: MemoryPageLocation{Chunk: chunks[1], Page: 0}, Identity: upper[0].Identity},
		{Slot: 1, Location: MemoryPageLocation{Chunk: chunks[1], Page: 1}, Identity: upper[1].Identity},
		{Slot: 9, Location: MemoryPageLocation{Chunk: chunks[2], Page: 4}, Identity: testPageIdentity(77)},
	}
	if err := store.CommitMemoryTables(origin, []NewMemoryTable{
		{Root: "memory/a", Index: 0, Half: hugeHalfFirst(page, 0, chunks[0])},
		{Root: "memory/a", Index: PagesPerMemoryTable, Half: hugeHalfFirst(page, 1, chunks[1])},
		{Root: "memory/a", Index: 2 * PagesPerMemoryTable, Entries: base},
	}, chunks); err != nil {
		t.Fatal(err)
	}
	var want []MemoryPageEntry
	for half := uint64(0); half < 2; half++ {
		for _, entry := range hugeHalfEntries(page, half, chunks[half]) {
			want = append(want, MemoryPageEntry{Index: half*PagesPerMemoryTable + uint64(entry.Slot), Location: entry.Location, Identity: entry.Identity, Huge: true})
		}
	}
	for _, entry := range base {
		want = append(want, MemoryPageEntry{Index: 2*PagesPerMemoryTable + uint64(entry.Slot), Location: entry.Location, Identity: entry.Identity})
	}
	root, ok := store.Root("memory/a")
	if !ok {
		t.Fatal("memory/a has no root")
	}
	objects, err := store.SnapshotObjects(origin)
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := NewImmutableCatalog(objects)
	if err != nil {
		t.Fatal(err)
	}
	for name, graph := range map[string]MemoryCatalog{"the graph": store, "an immutable catalog": catalog} {
		var runs []int
		var got []MemoryPageEntry
		if err := graph.VisitMemoryPageRuns(root, func(first *MemoryPageEntry, pages int) error {
			runs = append(runs, pages)
			for page := range pages {
				got = append(got, first.Following(page))
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(runs, []int{PagesPerMemoryTable, PagesPerMemoryTable, 1, 1, 1}) {
			t.Errorf("%s visits runs of %v pages", name, runs)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s visits the pages %+v, want %+v", name, got, want)
		}
	}
	if entries, err := store.MemoryPageEntries(root); err != nil || !slices.Equal(entries, want) {
		t.Errorf("the graph enumerates the pages %+v (%v), want %+v", entries, err, want)
	}
	// A visit that fails stops.
	stop := errors.New("stop")
	visits := 0
	if err := store.VisitMemoryPageRuns(root, func(*MemoryPageEntry, int) error {
		visits++
		return stop
	}); err != stop || visits != 1 {
		t.Errorf("a visit that failed returned %v after %d visits", err, visits)
	}
}

// A visit from a page index gives the runs a whole visit gives that begin at
// or after it, passing over a half of a 2 MiB page that begins before it, and
// the subtrees that map only indexes before it.
func TestVisitMemoryPageRunsFromAnIndex(t *testing.T) {
	store := openTestStore(t)
	origin, err := store.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	chunks, err := store.ReserveObjects(origin, []ObjectKind{ObjectKindMemoryChunk, ObjectKindMemoryChunk, ObjectKindMemoryChunk, ObjectKindMemoryChunk})
	if err != nil {
		t.Fatal(err)
	}
	page := MemoryPageIdentity{LogicalAllocator: [16]byte{1}, LogicalSequence: 3 * pagesPerHugePage, VersionAllocator: [16]byte{2}, VersionSequence: 5 * pagesPerHugePage, References: 1}
	// A 2 MiB page from index 0, two pages of the table from 512, and a
	// page under each of two other nodes, of levels 1 and 2.
	if err := store.CommitMemoryTables(origin, []NewMemoryTable{
		{Root: "memory/a", Index: 0, Half: hugeHalfFirst(page, 0, chunks[0])},
		{Root: "memory/a", Index: PagesPerMemoryTable, Half: hugeHalfFirst(page, 1, chunks[1])},
		{Root: "memory/a", Index: 2 * PagesPerMemoryTable, Entries: []MemoryTableEntry{
			{Slot: 3, Location: MemoryPageLocation{Chunk: chunks[2], Page: 3}, Identity: testPageIdentity(1003)},
			{Slot: 9, Location: MemoryPageLocation{Chunk: chunks[2], Page: 9}, Identity: testPageIdentity(1009)},
		}},
		{Root: "memory/a", Index: 1 << 16, Entries: []MemoryTableEntry{
			{Slot: 4, Location: MemoryPageLocation{Chunk: chunks[3], Page: 4}, Identity: testPageIdentity(2004)},
		}},
		{Root: "memory/a", Index: 1 << 24, Entries: []MemoryTableEntry{
			{Slot: 7, Location: MemoryPageLocation{Chunk: chunks[3], Page: 7}, Identity: testPageIdentity(3007)},
		}},
	}, chunks); err != nil {
		t.Fatal(err)
	}
	root, ok := store.Root("memory/a")
	if !ok {
		t.Fatal("memory/a has no root")
	}
	type run struct {
		first MemoryPageEntry
		pages int
	}
	visit := func(from uint64) []run {
		var runs []run
		if err := store.VisitMemoryPageRunsFrom(root, from, func(first *MemoryPageEntry, pages int) error {
			runs = append(runs, run{first: *first, pages: pages})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return runs
	}
	all := visit(0)
	if len(all) != 6 {
		t.Fatalf("a whole visit gives %d runs, want 6", len(all))
	}
	for _, from := range []uint64{1, 255, 256, 257, 512, 515, 516, 521, 522, 1 << 16, 1<<16 + 4, 1<<16 + 5, 1 << 24, 1<<24 + 7, 1<<24 + 8, 1 << 40, 1<<48 - 1} {
		var want []run
		for _, r := range all {
			if r.first.Index >= from {
				want = append(want, r)
			}
		}
		if got := visit(from); !reflect.DeepEqual(got, want) {
			t.Errorf("a visit from %#x gives %+v, want %+v", from, got, want)
		}
	}
}

// Pages whose last has the greatest logical or version sequence are held as
// a run as they are one at a time; a run past it is refused.
func TestHoldMemoryPageRunsToTheLastSequence(t *testing.T) {
	for _, logical := range []bool{true, false} {
		store := openTestStore(t)
		origin, err := store.AllocateWorking()
		if err != nil {
			t.Fatal(err)
		}
		chunks, err := store.ReserveObjects(origin, []ObjectKind{ObjectKindMemoryChunk})
		if err != nil {
			t.Fatal(err)
		}
		last := MemoryPageIdentity{LogicalAllocator: [16]byte{1}, LogicalSequence: 1000, VersionAllocator: [16]byte{2}, VersionSequence: 2000, References: 1}
		if logical {
			last.LogicalSequence = math.MaxUint64
		} else {
			last.VersionSequence = math.MaxUint64
		}
		before := last
		before.LogicalSequence--
		before.VersionSequence--
		if err := store.CommitMemoryTables(origin, []NewMemoryTable{{Root: "memory/a", Index: 0, Entries: []MemoryTableEntry{
			{Slot: 2, Location: MemoryPageLocation{Chunk: chunks[0], Page: 2}, Identity: before},
			{Slot: 3, Location: MemoryPageLocation{Chunk: chunks[0], Page: 3}, Identity: last},
		}}}, chunks); err != nil {
			t.Fatal(err)
		}
		want := []MemoryPageLocation{{Chunk: chunks[0], Page: 2}, {Chunk: chunks[0], Page: 3}}
		locations, pins, err := store.HoldMemoryPagesReusing("pins/pages", []MemoryPageIdentity{before, last}, MemoryReuse{})
		if err != nil || !reflect.DeepEqual(locations, want) || len(pins) != 1 {
			t.Fatalf("logical %t: held one at a time at %+v, pins %v (%v), want %+v", logical, locations, pins, err, want)
		}
		got := make([]MemoryPageLocation, 2)
		pins, err = store.HoldMemoryPageRunsReusing("pins/runs", []MemoryPageRun{{First: before, Pages: 2}}, MemoryReuse{}, func(run, page int, location MemoryPageLocation) {
			got[page] = location
		})
		if err != nil || !reflect.DeepEqual(got, want) || len(pins) != 1 {
			t.Fatalf("logical %t: held as a run at %+v, pins %v (%v), want %+v", logical, got, pins, err, want)
		}
		if _, err := store.HoldMemoryPageRunsReusing("pins/past", []MemoryPageRun{{First: last, Pages: 2}}, MemoryReuse{}, func(int, int, MemoryPageLocation) {}); err == nil {
			t.Fatalf("logical %t: a run past the greatest sequence was held", logical)
		}
	}
}

// A half of a 2 MiB page whose sequences leave no room for its pages, as
// pgalloc makes none and its table's decoder refuses, is not committed, in
// either form of its table; the last 2 MiB page that fits is, and is read
// back.
func TestHugeHalfTablesLeaveRoomForTheirPages(t *testing.T) {
	const top = math.MaxUint64 - pagesPerHugePage + 1
	for _, test := range []struct {
		logical, version uint64
		fits             bool
	}{
		{top, 1 << 20, false},
		{1 << 20, top, false},
		{top - pagesPerHugePage, top - pagesPerHugePage, true},
	} {
		page := MemoryPageIdentity{LogicalAllocator: [16]byte{1}, LogicalSequence: test.logical, VersionAllocator: [16]byte{2}, VersionSequence: test.version, References: 1}
		for half := uint64(0); half < 2; half++ {
			for _, entries := range []bool{false, true} {
				store := openTestStore(t)
				origin, err := store.AllocateWorking()
				if err != nil {
					t.Fatal(err)
				}
				chunks, err := store.ReserveObjects(origin, []ObjectKind{ObjectKindMemoryChunk})
				if err != nil {
					t.Fatal(err)
				}
				table := NewMemoryTable{Root: "memory/a", Index: half * PagesPerMemoryTable, Half: hugeHalfFirst(page, half, chunks[0])}
				if entries {
					table = NewMemoryTable{Root: "memory/a", Index: half * PagesPerMemoryTable, Entries: hugeHalfEntries(page, half, chunks[0])}
				}
				err = store.CommitMemoryTables(origin, []NewMemoryTable{table}, chunks)
				if !test.fits {
					if err == nil {
						t.Fatalf("committed half %d (entries %t) of the 2 MiB page %+v", half, entries, page)
					}
					continue
				}
				if err != nil {
					t.Fatalf("half %d (entries %t) of the 2 MiB page %+v: %v", half, entries, page, err)
				}
				got := memoryEntriesByIndex(t, store, "memory/a")
				for _, want := range hugeHalfEntries(page, half, chunks[0]) {
					if entry := got[half*PagesPerMemoryTable+uint64(want.Slot)]; entry.Identity != want.Identity || entry.Location != want.Location {
						t.Fatalf("half %d (entries %t) slot %d is %+v, want %+v", half, entries, want.Slot, entry, want)
					}
				}
			}
		}
	}
}
