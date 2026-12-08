// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ttcsnapshot

import (
	"fmt"
	"slices"
	"testing"
)

// benchmarkMemoryImage returns a store whose tree "image/memory" maps tables
// tables of 256 pages, each table's in a chunk of its own, with the tables
// and the pages' identities, and the reuse a capture of a local node makes.
func benchmarkMemoryImage(b *testing.B, tables int) (*Store, []NewMemoryTable, []MemoryPageIdentity, MemoryReuse) {
	b.Helper()
	store, err := Open(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	origin, err := store.AllocateWorking()
	if err != nil {
		b.Fatal(err)
	}
	kinds := make([]ObjectKind, tables)
	for i := range kinds {
		kinds[i] = ObjectKindMemoryChunk
	}
	chunks, err := store.ReserveObjects(origin, kinds)
	if err != nil {
		b.Fatal(err)
	}
	image := make([]NewMemoryTable, 0, tables)
	identities := make([]MemoryPageIdentity, 0, tables*PagesPerMemoryTable)
	for table := 0; table < tables; table++ {
		entries := make([]MemoryTableEntry, PagesPerMemoryTable)
		for slot := range entries {
			sequence := uint64(table*PagesPerMemoryTable + slot)
			identity := MemoryPageIdentity{LogicalAllocator: [16]byte{1}, LogicalSequence: sequence, VersionAllocator: [16]byte{2}, VersionSequence: sequence, References: 1}
			entries[slot] = MemoryTableEntry{Slot: uint8(slot), Location: MemoryPageLocation{Chunk: chunks[table], Page: uint8(slot)}, Identity: identity}
			identities = append(identities, identity)
		}
		image = append(image, NewMemoryTable{Root: "image/memory", Index: uint64(table * PagesPerMemoryTable), Entries: entries})
	}
	for begin := 0; begin < tables; begin += 128 {
		end := min(begin+128, tables)
		if err := store.CommitMemoryTables(origin, image[begin:end], chunks[begin:end]); err != nil {
			b.Fatal(err)
		}
	}
	if err := store.Seal(origin, SnapshotSealedLocal); err != nil {
		b.Fatal(err)
	}
	return store, image, identities, MemoryReuse{States: []SnapshotState{SnapshotWorking, SnapshotSealedLocal}}
}

// BenchmarkHoldMemoryPages finds and holds the pages of 1.5 GiB the graph
// holds, as a capture of a branch that has not changed since its last does.
func BenchmarkHoldMemoryPages(b *testing.B) {
	store, _, identities, reuse := benchmarkMemoryImage(b, 1550)
	defer store.Close()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, pins, err := store.HoldMemoryPagesReusing("held", identities, reuse)
		if err != nil {
			b.Fatal(err)
		}
		b.StopTimer()
		if err := store.DeletePins(pins); err != nil {
			b.Fatal(err)
		}
		b.StartTimer()
	}
}

// BenchmarkHoldNewMemoryPages finds that the graph holds none of the pages of
// 1.5 GiB of 2 MiB pages, as a capture of a branch's new memory does, with
// the pages of another 1.5 GiB in the graph.
func BenchmarkHoldNewMemoryPages(b *testing.B) {
	store, _, held, reuse := benchmarkMemoryImage(b, 1550)
	defer store.Close()
	identities := make([]MemoryPageIdentity, len(held))
	huge := make([]bool, len(held))
	for index := range identities {
		identities[index] = MemoryPageIdentity{LogicalAllocator: [16]byte{3}, LogicalSequence: uint64(index), VersionAllocator: [16]byte{4}, VersionSequence: uint64(index), References: 1}
		huge[index] = true
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		locations, pins, err := store.HoldMemoryPagesOfReusing("held", identities, huge, reuse)
		if err != nil {
			b.Fatal(err)
		}
		if len(pins) != 0 || !locations[len(locations)-1].Chunk.IsZero() {
			b.Fatalf("the graph holds new pages, in %d chunks", len(pins))
		}
	}
}

// BenchmarkHoldMemoryPageRuns holds pages by runs, as a capture's import
// does: those of 1.5 GiB the graph holds, a run for each table's, and none of
// 1.5 GiB of new 2 MiB pages, a run for each half.
func BenchmarkHoldMemoryPageRuns(b *testing.B) {
	store, _, held, reuse := benchmarkMemoryImage(b, 1550)
	defer store.Close()
	for _, benchmark := range []struct {
		name  string
		first MemoryPageIdentity
		huge  bool
	}{
		{"held", held[0], false},
		{"new 2 MiB pages", MemoryPageIdentity{LogicalAllocator: [16]byte{3}, VersionAllocator: [16]byte{4}, References: 1}, true},
	} {
		runs := make([]MemoryPageRun, len(held)/PagesPerMemoryTable)
		for index := range runs {
			runs[index] = MemoryPageRun{First: benchmark.first, Pages: PagesPerMemoryTable, Huge: benchmark.huge}
			runs[index].First.LogicalSequence += uint64(index * PagesPerMemoryTable)
			runs[index].First.VersionSequence += uint64(index * PagesPerMemoryTable)
		}
		b.Run(benchmark.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				found := 0
				pins, err := store.HoldMemoryPageRunsReusing("held", runs, reuse, func(int, int, MemoryPageLocation) { found++ })
				if err != nil {
					b.Fatal(err)
				}
				if want := map[bool]int{false: len(held), true: 0}[benchmark.huge]; found != want {
					b.Fatalf("the graph holds %d of the pages, want %d", found, want)
				}
				b.StopTimer()
				if err := store.DeletePins(pins); err != nil {
					b.Fatal(err)
				}
				b.StartTimer()
			}
		})
	}
}

// BenchmarkCommitSharedMemoryTables maps the tables of 1.5 GiB the graph
// holds in a tree of their own, sharing every one, as a capture of a branch
// that has not changed since its last does.
func BenchmarkCommitSharedMemoryTables(b *testing.B) {
	store, image, _, reuse := benchmarkMemoryImage(b, 1550)
	defer store.Close()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		origin, err := store.AllocateWorking()
		if err != nil {
			b.Fatal(err)
		}
		root := fmt.Sprintf("copy-%d/memory", i)
		tables := make([]NewMemoryTable, len(image))
		for index, table := range image {
			table.Root = root
			tables[index] = table
		}
		b.StartTimer()
		for begin := 0; begin < len(tables); begin += 128 {
			if err := store.CommitMemoryTablesReusing(origin, tables[begin:min(begin+128, len(tables))], nil, reuse); err != nil {
				b.Fatal(err)
			}
		}
		b.StopTimer()
		if err := store.ReleaseRoots([]string{root}); err != nil {
			b.Fatal(err)
		}
		for {
			collected, err := store.Collect(4096)
			if err != nil {
				b.Fatal(err)
			}
			if collected == 0 {
				break
			}
		}
		b.StartTimer()
	}
}

// BenchmarkReleaseMemoryImage releases the image of a 6 GiB branch, as a
// dehydration releases the one it supersedes, and collects what it held.
func BenchmarkReleaseMemoryImage(b *testing.B) {
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		store, _, _, _ := benchmarkMemoryImage(b, 6144)
		b.StartTimer()
		if err := store.ReleaseRoots([]string{"image/memory"}); err != nil {
			b.Fatal(err)
		}
		for {
			collected, err := store.Collect(4096)
			if err != nil {
				b.Fatal(err)
			}
			if collected == 0 {
				break
			}
		}
		b.StopTimer()
		store.Close()
		b.StartTimer()
	}
}

// benchmarkRewrittenImage returns the tables of an image of the pages of
// image rewritten, in chunks of their own of origin, as a dehydration after
// a rehydration and a rewrite of all of a branch's memory has, and the
// chunks.
func benchmarkRewrittenImage(b *testing.B, store *Store, origin SnapshotID, image []NewMemoryTable, root string) ([]NewMemoryTable, []ObjectID) {
	b.Helper()
	kinds := make([]ObjectKind, len(image))
	for i := range kinds {
		kinds[i] = ObjectKindMemoryChunk
	}
	chunks, err := store.ReserveObjects(origin, kinds)
	if err != nil {
		b.Fatal(err)
	}
	tables := make([]NewMemoryTable, len(image))
	for index, table := range image {
		entries := slices.Clone(table.Entries)
		for slot := range entries {
			entries[slot].Identity.VersionSequence += 1 << 32
			entries[slot].Location = MemoryPageLocation{Chunk: chunks[index], Page: uint8(slot)}
		}
		tables[index] = NewMemoryTable{Root: root, Index: table.Index, Entries: entries}
	}
	return tables, chunks
}

// BenchmarkCommitRewrittenMemoryImage commits the image of a 6 GiB branch
// whose every page was rewritten since its last image, which the graph still
// holds, as a dehydration after a rehydration and a rewrite does.
func BenchmarkCommitRewrittenMemoryImage(b *testing.B) {
	store, image, _, reuse := benchmarkMemoryImage(b, 6144)
	defer store.Close()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		origin, err := store.AllocateWorking()
		if err != nil {
			b.Fatal(err)
		}
		root := fmt.Sprintf("rewritten-%d/memory", i)
		tables, chunks := benchmarkRewrittenImage(b, store, origin, image, root)
		b.StartTimer()
		for begin := 0; begin < len(tables); begin += 128 {
			end := min(begin+128, len(tables))
			if err := store.CommitMemoryTablesReusing(origin, tables[begin:end], chunks[begin:end], reuse); err != nil {
				b.Fatal(err)
			}
		}
		b.StopTimer()
		if err := store.ReleaseRoots([]string{root}); err != nil {
			b.Fatal(err)
		}
		for {
			collected, err := store.Collect(4096)
			if err != nil {
				b.Fatal(err)
			}
			if collected == 0 {
				break
			}
		}
		b.StartTimer()
	}
}

// BenchmarkCommitMemoryImage commits the image of a 6 GiB branch to a graph
// that holds none of its pages, as a branch's first dehydration does.
func BenchmarkCommitMemoryImage(b *testing.B) {
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		store, err := Open(b.TempDir())
		if err != nil {
			b.Fatal(err)
		}
		origin, err := store.AllocateWorking()
		if err != nil {
			b.Fatal(err)
		}
		image := make([]NewMemoryTable, 6144)
		for table := range image {
			entries := make([]MemoryTableEntry, PagesPerMemoryTable)
			for slot := range entries {
				sequence := uint64(table*PagesPerMemoryTable + slot)
				entries[slot] = MemoryTableEntry{Slot: uint8(slot), Identity: MemoryPageIdentity{LogicalAllocator: [16]byte{1}, LogicalSequence: sequence, VersionAllocator: [16]byte{2}, VersionSequence: sequence, References: 1}}
			}
			image[table] = NewMemoryTable{Root: "image/memory", Index: uint64(table * PagesPerMemoryTable), Entries: entries}
		}
		tables, chunks := benchmarkRewrittenImage(b, store, origin, image, "image/memory")
		b.StartTimer()
		for begin := 0; begin < len(tables); begin += 128 {
			end := min(begin+128, len(tables))
			if err := store.CommitMemoryTables(origin, tables[begin:end], chunks[begin:end]); err != nil {
				b.Fatal(err)
			}
		}
		b.StopTimer()
		store.Close()
		b.StartTimer()
	}
}

// benchmarkHugeMemoryImage returns a store whose tree "image/memory" maps the
// halves of 2 MiB pages, each in a chunk of its own, and the first page of the
// first.
func benchmarkHugeMemoryImage(b *testing.B, halves int) (*Store, MemoryPageIdentity) {
	b.Helper()
	store, err := Open(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	origin, err := store.AllocateWorking()
	if err != nil {
		b.Fatal(err)
	}
	kinds := make([]ObjectKind, halves)
	for i := range kinds {
		kinds[i] = ObjectKindMemoryChunk
	}
	chunks, err := store.ReserveObjects(origin, kinds)
	if err != nil {
		b.Fatal(err)
	}
	first := MemoryPageIdentity{LogicalAllocator: [16]byte{1}, VersionAllocator: [16]byte{2}, References: 1}
	tables := make([]NewMemoryTable, halves)
	for table := range tables {
		page := first
		page.LogicalSequence += uint64(table/2) * pagesPerHugePage
		page.VersionSequence += uint64(table/2) * pagesPerHugePage
		tables[table] = NewMemoryTable{Root: "image/memory", Index: uint64(table * PagesPerMemoryTable), Half: hugeHalfFirst(page, uint64(table%2), chunks[table])}
	}
	for begin := 0; begin < len(tables); begin += 1024 {
		end := min(begin+1024, len(tables))
		if err := store.CommitMemoryTables(origin, tables[begin:end], chunks[begin:end]); err != nil {
			b.Fatal(err)
		}
	}
	return store, first
}

// BenchmarkReleaseHugeMemoryImage releases and collects the image of a 6 GiB
// branch of 2 MiB pages, as a dehydration releases the image it supersedes.
func BenchmarkReleaseHugeMemoryImage(b *testing.B) {
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		store, _ := benchmarkHugeMemoryImage(b, 6144)
		b.StartTimer()
		if err := store.ReleaseRoots([]string{"image/memory"}); err != nil {
			b.Fatal(err)
		}
		for {
			collected, err := store.Collect(4096)
			if err != nil {
				b.Fatal(err)
			}
			if collected == 0 {
				break
			}
		}
		b.StopTimer()
		store.Close()
		b.StartTimer()
	}
}

// BenchmarkHoldHugeMemoryPageRuns holds by runs the pages of 1.5 GiB of 2 MiB
// pages the graph holds, a run for each half, as the import of a capture of a
// branch that has not changed since its last does.
func BenchmarkHoldHugeMemoryPageRuns(b *testing.B) {
	const halves = 1536
	store, first := benchmarkHugeMemoryImage(b, halves)
	defer store.Close()
	runs := make([]MemoryPageRun, halves)
	for index := range runs {
		runs[index] = MemoryPageRun{First: first, Pages: PagesPerMemoryTable, Huge: true}
		runs[index].First.LogicalSequence += uint64(index * PagesPerMemoryTable)
		runs[index].First.VersionSequence += uint64(index * PagesPerMemoryTable)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		found := 0
		pins, err := store.HoldMemoryPageRunsReusing("held", runs, MemoryReuse{}, func(int, int, MemoryPageLocation) { found++ })
		if err != nil {
			b.Fatal(err)
		}
		if found != halves*PagesPerMemoryTable {
			b.Fatalf("the graph holds %d of the pages, want %d", found, halves*PagesPerMemoryTable)
		}
		b.StopTimer()
		if err := store.DeletePins(pins); err != nil {
			b.Fatal(err)
		}
		b.StartTimer()
	}
}

// BenchmarkOpenMemoryImage opens a graph that holds the image of a 6 GiB
// branch, as a daemon that starts does, which indexes the image's pages.
func BenchmarkOpenMemoryImage(b *testing.B) {
	store, _, _, _ := benchmarkMemoryImage(b, 6144)
	dir := store.dir
	if err := store.Close(); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		ExpireGraphStates(-1)
		b.StartTimer()
		reopened, err := Open(dir)
		if err != nil {
			b.Fatal(err)
		}
		b.StopTimer()
		if err := reopened.Close(); err != nil {
			b.Fatal(err)
		}
		b.StartTimer()
	}
}

// BenchmarkCommitHugeMemoryImage commits the image of a 6 GiB branch of 2 MiB
// pages to a graph that holds none of them, as a branch's first dehydration
// does, in transactions of as many tables as each sub-benchmark names.
func BenchmarkCommitHugeMemoryImage(b *testing.B) {
	for _, batch := range []int{256, 1024, 6144} {
		b.Run(fmt.Sprintf("%d tables", batch), func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				store, err := Open(b.TempDir())
				if err != nil {
					b.Fatal(err)
				}
				origin, err := store.AllocateWorking()
				if err != nil {
					b.Fatal(err)
				}
				kinds := make([]ObjectKind, 6144)
				for i := range kinds {
					kinds[i] = ObjectKindMemoryChunk
				}
				chunks, err := store.ReserveObjects(origin, kinds)
				if err != nil {
					b.Fatal(err)
				}
				tables := make([]NewMemoryTable, len(kinds))
				for table := range tables {
					sequence := uint64(table/2) * pagesPerHugePage
					page := MemoryPageIdentity{LogicalAllocator: [16]byte{1}, LogicalSequence: sequence, VersionAllocator: [16]byte{2}, VersionSequence: sequence, References: 1}
					tables[table] = NewMemoryTable{Root: "image/memory", Index: uint64(table * PagesPerMemoryTable), Half: hugeHalfFirst(page, uint64(table%2), chunks[table])}
				}
				before := store.JournalBytes()
				b.StartTimer()
				for begin := 0; begin < len(tables); begin += batch {
					end := min(begin+batch, len(tables))
					if err := store.CommitMemoryTables(origin, tables[begin:end], chunks[begin:end]); err != nil {
						b.Fatal(err)
					}
				}
				b.StopTimer()
				b.ReportMetric(float64(store.JournalBytes()-before), "journal-bytes")
				store.Close()
				b.StartTimer()
			}
		})
	}
}
