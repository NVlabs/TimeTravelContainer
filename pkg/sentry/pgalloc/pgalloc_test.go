// Copyright 2018 The gVisor Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build !pagesize_64k

package pgalloc

import (
	"bytes"
	"cmp"
	"fmt"
	"math"
	"math/rand"
	"reflect"
	"slices"
	"testing"

	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/safemem"
	"gvisor.dev/gvisor/pkg/sentry/checkpoint"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/usage"
)

const (
	page     = hostarch.PageSize
	hugepage = hostarch.HugePageSize
)

// existingSegment represents a range of pages in a test MemoryFile that is not
// void or free.
type existingSegment struct {
	start uint64
	end   uint64
	state int
}

// Possible values for existingSegment.state:
const (
	existingUnspecified = iota
	existingUsed
	existingWaste
	existingReleasing // or sub-releasing
)

func TestMemoryFileOwnerLifetime(t *testing.T) {
	f := &MemoryFile{}
	f.initFields()

	f.IncOwner()
	f.Destroy()
	f.mu.Lock()
	if got := f.owners; got != 1 {
		t.Errorf("owners after first Destroy: got %d, want 1", got)
	}
	if f.destroyed {
		t.Error("MemoryFile destroyed while an owner remains")
	}
	f.mu.Unlock()

	f.Destroy()
	f.mu.Lock()
	if got := f.owners; got != 0 {
		t.Errorf("owners after final Destroy: got %d, want 0", got)
	}
	if !f.destroyed {
		t.Error("MemoryFile not destroyed after final owner")
	}
	f.mu.Unlock()
}

func newLogicalPageTestMemoryFile() *MemoryFile {
	f := &MemoryFile{
		opts: MemoryFileOpts{DisableMemoryAccounting: true},
	}
	f.initFields()
	chunks := []chunkInfo{{huge: false}}
	f.chunks.Store(&chunks)
	f.unfreeSmall.RemoveRange(memmap.FileRange{0, chunkSize})
	return f
}

func TestLogicalPageIDsAllocationAndOffsetReuse(t *testing.T) {
	f := newLogicalPageTestMemoryFile()
	first, err := f.findAllocatableAndMarkUsed(&allocState{
		length: 2 * page,
		opts:   AllocOpts{Dir: BottomUp},
	})
	if err != nil {
		t.Fatal(err)
	}
	id0, ok := f.LogicalPageIDAt(first.Start)
	if !ok {
		t.Fatal("first allocated page has no logical ID")
	}
	id1, ok := f.LogicalPageIDAt(first.Start + page)
	if !ok {
		t.Fatal("second allocated page has no logical ID")
	}
	if id0.Allocator != id1.Allocator || id1.Sequence != id0.Sequence+1 {
		t.Fatalf("allocation IDs are not contiguous: first=%+v second=%+v", id0, id1)
	}

	f.IncRef(first, 0)
	f.DecRef(first)
	if got, ok := f.LogicalPageIDAt(first.Start); !ok || got != id0 {
		t.Fatalf("ID changed while a reference remains: got=%+v ok=%v want=%+v", got, ok, id0)
	}
	f.DecRef(first)
	if got, ok := f.LogicalPageIDAt(first.Start); ok {
		t.Fatalf("released page retained logical ID %+v", got)
	}

	recycled, err := f.findAllocatableAndMarkUsed(&allocState{
		length:     2 * page,
		opts:       AllocOpts{Dir: BottomUp},
		willCommit: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if recycled != first {
		t.Fatalf("recycled range=%v, want original range=%v", recycled, first)
	}
	recycledID, ok := f.LogicalPageIDAt(recycled.Start)
	if !ok {
		t.Fatal("recycled page has no logical ID")
	}
	if recycledID == id0 || recycledID.Sequence <= id1.Sequence {
		t.Fatalf("recycled offset reused a retired identity: old=%+v new=%+v", id0, recycledID)
	}
	f.DecRef(recycled)
}

// A holder that takes pages over to write them in place gives them new content
// versions under the same logical pages, as a copy would, and only if it holds
// them alone: a capture may hold their bytes under the versions they had.
func TestOwnForWriteRenewsVersions(t *testing.T) {
	f := newLogicalPageTestMemoryFile()
	fr, err := f.findAllocatableAndMarkUsed(&allocState{
		length: 3 * page,
		opts:   AllocOpts{Dir: BottomUp},
	})
	if err != nil {
		t.Fatal(err)
	}
	identities := func() (pages []LogicalPageID, versions []PageVersionID) {
		for offset := fr.Start; offset < fr.End; offset += page {
			id, version, ok := f.LogicalPageVersionAt(offset)
			if !ok {
				t.Fatalf("page at %#x has no identity", offset)
			}
			pages, versions = append(pages, id), append(versions, version)
		}
		return pages, versions
	}
	pages, versions := identities()

	f.IncRef(fr, 0)
	if f.OwnForWrite(fr) {
		t.Fatal("OwnForWrite took over pages another reference holds")
	}
	if gotPages, gotVersions := identities(); !reflect.DeepEqual(gotPages, pages) || !reflect.DeepEqual(gotVersions, versions) {
		t.Fatalf("refused OwnForWrite changed identities: %+v %+v, want %+v %+v", gotPages, gotVersions, pages, versions)
	}
	f.DecRef(fr)

	if !f.OwnForWrite(fr) {
		t.Fatal("OwnForWrite refused pages held alone")
	}
	gotPages, gotVersions := identities()
	if !reflect.DeepEqual(gotPages, pages) {
		t.Fatalf("OwnForWrite changed logical pages: %+v, want %+v", gotPages, pages)
	}
	for index, version := range gotVersions {
		for _, old := range versions {
			if version == old {
				t.Fatalf("page %d kept version %+v", index, version)
			}
		}
		if index != 0 && version.Sequence != gotVersions[index-1].Sequence+1 {
			t.Fatalf("renewed versions are not contiguous: %+v", gotVersions)
		}
	}
	f.DecRef(fr)
}

func TestLogicalPageChunkCoordinates(t *testing.T) {
	f := newLogicalPageTestMemoryFile()
	fr, err := f.findAllocatableAndMarkUsed(&allocState{
		length: (logicalPagesPerChunk + 2) * page,
		opts:   AllocOpts{Dir: BottomUp},
	})
	if err != nil {
		t.Fatal(err)
	}
	first, _ := f.LogicalPageIDAt(fr.Start)
	lastInChunk, _ := f.LogicalPageIDAt(fr.Start + (logicalPagesPerChunk-1)*page)
	firstNext, _ := f.LogicalPageIDAt(fr.Start + logicalPagesPerChunk*page)
	chunk0, slot0 := first.Chunk()
	chunkLast, slotLast := lastInChunk.Chunk()
	chunk1, slot1 := firstNext.Chunk()
	if chunk0 != chunkLast || slotLast != 255 {
		t.Fatalf("first logical chunk boundary is wrong: first=(%+v,%d) last=(%+v,%d)", chunk0, slot0, chunkLast, slotLast)
	}
	if chunk1.Allocator != chunk0.Allocator || chunk1.Sequence != chunk0.Sequence+1 || slot1 != 0 {
		t.Fatalf("next logical chunk boundary is wrong: first=(%+v,%d) next=(%+v,%d)", chunk0, slot0, chunk1, slot1)
	}
	f.DecRef(fr)
}

func TestMemoryRangeCaptureCoalescesAndBindsPages(t *testing.T) {
	f := newLogicalPageTestMemoryFile()
	fr, err := f.findAllocatableAndMarkUsed(&allocState{
		length: 4 * page,
		opts:   AllocOpts{Dir: BottomUp},
	})
	if err != nil {
		t.Fatal(err)
	}
	capture := NewMemoryRangeCapture()
	if err := capture.Record(f, memmap.FileRange{Start: fr.Start + page, End: fr.End}); err != nil {
		t.Fatal(err)
	}
	if err := capture.Record(f, memmap.FileRange{Start: fr.Start, End: fr.Start + 2*page}); err != nil {
		t.Fatal(err)
	}
	ranges := capture.Ranges()
	if len(ranges) != 1 || ranges[0].MemoryFile != f || ranges[0].Range != fr {
		t.Fatalf("captured ranges = %+v, want one range %+v", ranges, fr)
	}
	bindings, err := capture.Bindings()
	if err != nil {
		t.Fatal(err)
	}
	if len(bindings) != 4 {
		t.Fatalf("got %d bindings, want 4", len(bindings))
	}
	for i, binding := range bindings {
		pageID, versionID, ok := f.LogicalPageVersionAt(fr.Start + uint64(i)*page)
		if !ok {
			t.Fatalf("page %d has no identities", i)
		}
		chunkID, slot := pageID.Chunk()
		if binding.OldOffset != fr.Start+uint64(i)*page || binding.Page != pageID || binding.Version != versionID || binding.Chunk != chunkID || binding.Slot != slot {
			t.Fatalf("binding %d = %+v, want offset=%#x page=%+v version=%+v chunk=%+v slot=%d", i, binding, fr.Start+uint64(i)*page, pageID, versionID, chunkID, slot)
		}
		wantReferences := uint64(1)
		if i == 1 {
			wantReferences = 2
		}
		if binding.References != wantReferences {
			t.Fatalf("binding %d has %d references, want %d", i, binding.References, wantReferences)
		}
		if binding.StreamOffset != uint64(i)*page {
			t.Fatalf("binding %d has stream offset %#x, want %#x", i, binding.StreamOffset, uint64(i)*page)
		}
	}
	f.DecRef(fr)
}

func TestMemoryRangeCaptureSnapshotPinsOnlyCapturedPages(t *testing.T) {
	f := newLogicalPageTestMemoryFile()
	fr, err := f.findAllocatableAndMarkUsed(&allocState{
		length: 4 * page,
		opts:   AllocOpts{Dir: BottomUp},
	})
	if err != nil {
		t.Fatal(err)
	}
	capturedFR := memmap.FileRange{Start: fr.Start + page, End: fr.End - page}
	capture := NewMemoryRangeCapture()
	if err := capture.Record(f, capturedFR); err != nil {
		t.Fatal(err)
	}
	layout, err := capture.SnapshotLayout()
	if err != nil {
		t.Fatal(err)
	}
	if len(layout.Regions) != 1 || layout.Regions[0].Range != capturedFR || len(layout.Bindings) != 2 {
		t.Fatalf("snapshot layout = %+v", layout)
	}
	snapshot, err := NewRemoteSnapshot(layout.Regions)
	if err != nil {
		t.Fatal(err)
	}
	if f.HasUniqueRef(capturedFR) {
		t.Fatal("captured pages remained uniquely referenced after snapshot")
	}
	uncaptured := memmap.FileRange{Start: fr.Start, End: fr.Start + page}
	if !f.HasUniqueRef(uncaptured) {
		t.Fatal("snapshot pinned an uncaptured sibling page")
	}
	if err := snapshot.Close(); err != nil {
		t.Fatal(err)
	}
	if !f.HasUniqueRef(capturedFR) {
		t.Fatal("closing snapshot did not release captured pages")
	}
	f.DecRef(fr)
}

func TestCapturedMemoryLayoutChunkOrdered(t *testing.T) {
	f := newLogicalPageTestMemoryFile()
	fr, err := f.findAllocatableAndMarkUsed(&allocState{
		length: 3 * page,
		opts:   AllocOpts{Dir: BottomUp},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer f.DecRef(fr)
	type identity struct {
		page    LogicalPageID
		version PageVersionID
		chunk   LogicalChunkID
		slot    uint8
	}
	identities := make([]identity, 3)
	for i := range identities {
		pageID, versionID, ok := f.LogicalPageVersionAt(fr.Start + uint64(i)*page)
		if !ok {
			t.Fatalf("page %d has no logical identity", i)
		}
		chunk, slot := pageID.Chunk()
		identities[i] = identity{page: pageID, version: versionID, chunk: chunk, slot: slot}
	}
	// Model CoW relocation: logical pages 2, 0, 1 occupy physical offsets 0,
	// 1, 2. Address order therefore splits the logical chunk, while chunk order
	// must produce stream offsets 0, 1, 2 without changing physical sources.
	physicalToLogical := []int{2, 0, 1}
	layout := CapturedMemoryLayout{Regions: []RemoteSnapshotRegion{{
		ID: 1, File: f, Range: fr,
	}}}
	for physical, logical := range physicalToLogical {
		id := identities[logical]
		layout.Bindings = append(layout.Bindings, CapturedPageBinding{
			OldOffset: fr.Start + uint64(physical)*page, StreamOffset: uint64(physical) * page,
			References: 1, Page: id.page, Version: id.version, Chunk: id.chunk, Slot: id.slot,
		})
	}
	ordered, err := layout.ChunkOrdered()
	if err != nil {
		t.Fatal(err)
	}
	if len(ordered.Bindings) != 3 || len(ordered.Regions) != 2 {
		t.Fatalf("ordered layout=%+v", ordered)
	}
	wantPhysical := []uint64{fr.Start + page, fr.Start + 2*page, fr.Start}
	for i, binding := range ordered.Bindings {
		if binding.Page != identities[i].page || binding.OldOffset != wantPhysical[i] || binding.StreamOffset != uint64(i)*page {
			t.Fatalf("binding %d=%+v, want page=%+v old=%#x stream=%#x", i, binding, identities[i].page, wantPhysical[i], uint64(i)*page)
		}
	}
}

// sequentialCapturedLayout is the layout of pages base pages of f whose
// logical pages are in the order of their offsets, as a capture of memory
// written once binds them.
func sequentialCapturedLayout(f *MemoryFile, pages int) CapturedMemoryLayout {
	var allocator LogicalAllocatorID
	allocator[0] = 1
	layout := CapturedMemoryLayout{
		Regions:  []RemoteSnapshotRegion{{ID: 1, File: f, Range: memmap.FileRange{Start: 0, End: uint64(pages) * page}}},
		Bindings: make([]CapturedPageBinding, pages),
	}
	for i := range layout.Bindings {
		pageID := LogicalPageID{Allocator: allocator, Sequence: uint64(i)}
		chunk, slot := pageID.Chunk()
		layout.Bindings[i] = CapturedPageBinding{
			OldOffset: uint64(i) * page, StreamOffset: uint64(i) * page, References: 1, Page: pageID,
			Version: PageVersionID{Allocator: allocator, Sequence: uint64(i)}, Chunk: chunk, Slot: slot,
		}
	}
	return layout
}

// The layout of a family of 2 GiB of base pages: in chunk order, as the
// capture of a family that wrote 2 GiB once binds it; in 14 runs in chunk
// order; and as such a capture binds it after a few of its pages were
// rewritten.
func BenchmarkCapturedMemoryLayoutChunkOrdered(b *testing.B) {
	sorted := sequentialCapturedLayout(newLogicalPageTestMemoryFile(), 1<<19)
	runs := sorted
	runs.Bindings = shuffledRuns(rand.New(rand.NewSource(1)), sorted.Bindings, 14)
	rewritten := sorted
	rewritten.Bindings = rewrittenBindings(rand.New(rand.NewSource(1)), sorted.Bindings, 12)
	for _, test := range []struct {
		name   string
		layout CapturedMemoryLayout
	}{{"sorted", sorted}, {"runs", runs}, {"rewritten", rewritten}} {
		layout := test.layout
		b.Run(test.name, func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				if _, err := layout.ChunkOrdered(); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(test.name+"-reference", func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				if _, err := referenceChunkOrdered(test.layout); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// capturedFamily returns a capture of a family of 2 GiB of base pages,
// recorded in 1 MiB extents as a file's pages are.
func capturedFamily(b *testing.B) *MemoryRangeCapture {
	f := &MemoryFile{
		opts: MemoryFileOpts{DisableMemoryAccounting: true},
	}
	f.initFields()
	chunks := make([]chunkInfo, 3)
	f.chunks.Store(&chunks)
	f.unfreeSmall.RemoveRange(memmap.FileRange{0, 3 * chunkSize})
	capture := NewMemoryRangeCapture()
	for i := 0; i < 2048; i++ {
		fr, err := f.findAllocatableAndMarkUsed(&allocState{
			length: 1 << 20,
			opts:   AllocOpts{Dir: BottomUp},
		})
		if err != nil {
			b.Fatal(err)
		}
		if err := capture.Record(f, fr); err != nil {
			b.Fatal(err)
		}
	}
	return capture
}

// The layout of a capture of a family of 2 GiB of base pages.
func BenchmarkMemoryRangeCaptureHugePageSnapshotLayout(b *testing.B) {
	capture := capturedFamily(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		layout, err := capture.HugePageSnapshotLayout()
		if err != nil {
			b.Fatal(err)
		}
		if len(layout.Bindings) != 1<<19 {
			b.Fatalf("%d bindings, want %d", len(layout.Bindings), 1<<19)
		}
	}
}

// The same capture's layout in chunk order, which a remote fork makes while
// its source is paused, and the layout's bindings, which it makes after.
func BenchmarkMemoryRangeCaptureChunkOrderedHugePageLayout(b *testing.B) {
	capture := capturedFamily(b)
	b.Run("layout", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			layout, err := capture.ChunkOrderedHugePageLayout()
			if err != nil {
				b.Fatal(err)
			}
			if layout.Len() != 1<<19 {
				b.Fatalf("%d bindings, want %d", layout.Len(), 1<<19)
			}
		}
	})
	layout, err := capture.ChunkOrderedHugePageLayout()
	if err != nil {
		b.Fatal(err)
	}
	b.Run("bindings", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if bindings := layout.Bindings(); len(bindings) != 1<<19 {
				b.Fatalf("%d bindings, want %d", len(bindings), 1<<19)
			}
		}
	})
}

// referenceCaptureBindings binds the pages of c as MemoryRangeCapture.bindings
// does, as it did a binding at a time.
func referenceCaptureBindings(c *MemoryRangeCapture, huge bool) ([]CapturedPageBinding, error) {
	var result []CapturedPageBinding
	streamRanges := make(map[*MemoryFile][]struct {
		range_ memmap.FileRange
		start  uint64
	})
	var nextStreamOffset uint64
	for _, captured := range c.Ranges() {
		streamRanges[captured.MemoryFile] = append(streamRanges[captured.MemoryFile], struct {
			range_ memmap.FileRange
			start  uint64
		}{captured.Range, nextStreamOffset})
		nextStreamOffset += captured.Range.Length()
	}
	pages := uint64(0)
	for _, mf := range c.files {
		for _, referenced := range referencedCapturedRanges(c.ranges[mf]) {
			pages += referenced.range_.Length() / hostarch.PageSize
		}
	}
	// The 2 MiB pages that the recorded ranges of each file hold whole, in
	// order, if huge: each is bound once, and made room for once. Made room
	// for a binding of each base page, a 6 GiB branch's 3,072 bindings took
	// 200 MB, which the Sentry's collector scanned.
	hugePagesOf := make(map[*MemoryFile][]memmap.FileRange)
	if huge {
		for _, mf := range c.files {
			var hugePages []memmap.FileRange
			for _, captured := range streamRanges[mf] {
				for _, run := range mf.LogicalPageRanges(captured.range_) {
					if !run.Huge {
						continue
					}
					for start := hostarch.MustHugePageRoundUp(run.Range.Start); start < hostarch.HugePageRoundDown(run.Range.End); start += hostarch.HugePageSize {
						hugePages = append(hugePages, memmap.FileRange{Start: start, End: start + hostarch.HugePageSize})
					}
				}
			}
			hugePagesOf[mf] = hugePages
			if bound := uint64(len(hugePages)) * (pagesPerHugePage() - 1); bound < pages {
				pages -= bound
			}
		}
	}
	result = make([]CapturedPageBinding, 0, pages)
	for _, mf := range c.files {
		// The stream ranges of mf are sorted and disjoint, and its referenced
		// ranges are visited in ascending order, so the stream range of each
		// page is at or after the previous page's.
		ranges := streamRanges[mf]
		index := 0
		// The index in result of the binding of each 2 MiB page that has one
		// yet.
		hugePages := hugePagesOf[mf]
		hugeBindings := make(map[uint64]int)
		hugeIndex := 0
		for _, referenced := range referencedCapturedRanges(c.ranges[mf]) {
			capturedRange := referenced.range_
			cursor := capturedRange.Start
			for _, run := range mf.LogicalPageRanges(capturedRange) {
				if run.Range.Start != cursor {
					return nil, fmt.Errorf("captured MemoryFile range %v has no logical page at offset %#x", capturedRange, cursor)
				}
				for off := run.Range.Start; off < run.Range.End; {
					for index < len(ranges) && ranges[index].range_.End <= off {
						index++
					}
					if index == len(ranges) || ranges[index].range_.Start > off {
						return nil, fmt.Errorf("captured MemoryFile offset %#x has no packed stream range", off)
					}
					for hugeIndex < len(hugePages) && hugePages[hugeIndex].End <= off {
						hugeIndex++
					}
					pageDelta := (off - run.Range.Start) / hostarch.PageSize
					pageID := LogicalPageID{Allocator: run.First.Allocator, Sequence: run.First.Sequence + pageDelta}
					versionID := PageVersionID{Allocator: run.FirstVersion.Allocator, Sequence: run.FirstVersion.Sequence + pageDelta}
					if hugeIndex < len(hugePages) && hugePages[hugeIndex].Start <= off {
						// The 2 MiB page is bound once, by its first base
						// page, however its references cover it.
						page := hugePages[hugeIndex]
						if i, ok := hugeBindings[page.Start]; ok {
							result[i].References = max(result[i].References, referenced.references)
						} else {
							first := (off - page.Start) / hostarch.PageSize
							pageID.Sequence -= first
							versionID.Sequence -= first
							chunkID, slot := pageID.Chunk()
							hugeBindings[page.Start] = len(result)
							result = append(result, CapturedPageBinding{
								ResourceID:   mf.ResourceID(),
								OldOffset:    page.Start,
								StreamOffset: ranges[index].start + page.Start - ranges[index].range_.Start,
								References:   referenced.references,
								Page:         pageID,
								Version:      versionID,
								Chunk:        chunkID,
								Slot:         slot,
								Huge:         true,
							})
						}
						off = min(page.End, run.Range.End)
						continue
					}
					streamOffset := ranges[index].start + off - ranges[index].range_.Start
					chunkID, slot := pageID.Chunk()
					result = append(result, CapturedPageBinding{
						ResourceID:   mf.ResourceID(),
						OldOffset:    off,
						StreamOffset: streamOffset,
						References:   referenced.references,
						Page:         pageID,
						Version:      versionID,
						Chunk:        chunkID,
						Slot:         slot,
					})
					off += hostarch.PageSize
				}
				cursor = run.Range.End
			}
			if cursor != capturedRange.End {
				return nil, fmt.Errorf("captured MemoryFile range %v has no logical page at offset %#x", capturedRange, cursor)
			}
		}
	}
	return result, nil
}

// A capture binds the pages recorded in it as it did a binding at a time
// (see referenceCaptureBindings), and ChunkOrderedHugePageLayout orders them
// as referenceChunkOrdered does, as ChunkOrdered does too: 2 MiB and base
// pages, copies of them on write, ranges recorded more than once and in part,
// and pages of two MemoryFiles.
func TestMemoryRangeCaptureBindingRunsMatchReference(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	// subrange returns some of the pages of fr, which follow each other.
	subrange := func(fr memmap.FileRange) memmap.FileRange {
		pages := int(fr.Length() / page)
		first := rng.Intn(pages)
		last := first + rng.Intn(pages-first)
		return memmap.FileRange{Start: fr.Start + uint64(first)*page, End: fr.Start + uint64(last+1)*page}
	}
	hugeCopies, runs := 0, 0
	for iteration := 0; iteration < 200; iteration++ {
		files := []*MemoryFile{newHugePageTestMemoryFile(), newHugePageTestMemoryFile()}
		files[1].opts.ResourceID = checkpoint.ResourceID{ContainerName: "c", Path: "b"}
		capture := NewMemoryRangeCapture()
		for _, f := range files[:1+rng.Intn(2)] {
			var allocated []memmap.FileRange
			for i, n := 0, 1+rng.Intn(4); i < n; i++ {
				if rng.Intn(3) == 0 {
					allocated = append(allocated, allocateTestPages(t, f, uint64(1+rng.Intn(3))*hugepage, true))
				} else {
					allocated = append(allocated, allocateTestPages(t, f, uint64(1+rng.Intn(700))*page, false))
				}
			}
			// Copies on write: of a 2 MiB page whole, into a 2 MiB page, and
			// of pages into base pages.
			for i, n := 0, rng.Intn(4); i < n; i++ {
				source := allocated[rng.Intn(len(allocated))]
				var target memmap.FileRange
				if _, ok := f.HugePageAt(source.Start); ok && rng.Intn(2) == 0 {
					source.End = source.Start + hugepage
					target = allocateTestPages(t, f, hugepage, true)
					hugeCopies++
				} else {
					source = subrange(source)
					target = allocateTestPages(t, f, source.Length(), false)
				}
				if err := f.AdoptCOWIdentities(f, source, target); err != nil {
					t.Fatal(err)
				}
				allocated = append(allocated, target)
			}
			for i, n := 0, 1+rng.Intn(8); i < n; i++ {
				fr := allocated[rng.Intn(len(allocated))]
				if rng.Intn(2) == 0 {
					fr = subrange(fr)
				}
				if err := capture.Record(f, fr); err != nil {
					t.Fatal(err)
				}
			}
		}
		var regions []RemoteSnapshotRegion
		for i, captured := range capture.Ranges() {
			regions = append(regions, RemoteSnapshotRegion{ID: RemoteRegionID(i + 1), File: captured.MemoryFile, Range: captured.Range})
		}
		for _, huge := range []bool{false, true} {
			want, err := referenceCaptureBindings(capture, huge)
			if err != nil {
				t.Fatalf("iteration %d: reference: %v", iteration, err)
			}
			got, err := capture.bindings(huge)
			if err != nil {
				t.Fatalf("iteration %d: %v", iteration, err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("iteration %d: bindings (2 MiB pages %t) differ from the reference:\n got %+v\nwant %+v", iteration, huge, got, want)
			}
			if !huge {
				continue
			}
			if made, err := capture.bindingRuns(true); err == nil && len(made) < len(want) {
				runs++
			}
			wantOrdered, err := referenceChunkOrdered(CapturedMemoryLayout{Regions: regions, Bindings: want})
			if err != nil {
				t.Fatalf("iteration %d: reference: %v", iteration, err)
			}
			ordered, err := capture.ChunkOrderedHugePageLayout()
			if err != nil {
				t.Fatalf("iteration %d: %v", iteration, err)
			}
			if bindings := ordered.Bindings(); ordered.Len() != len(bindings) || !reflect.DeepEqual(ordered.Regions, wantOrdered.Regions) || !reflect.DeepEqual(bindings, wantOrdered.Bindings) {
				t.Fatalf("iteration %d: ChunkOrderedHugePageLayout differs from the reference:\n got %+v (%d bindings) %+v\nwant %+v", iteration, ordered.Regions, ordered.Len(), bindings, wantOrdered)
			}
			if got, err := (CapturedMemoryLayout{Regions: regions, Bindings: want}).ChunkOrdered(); err != nil || !reflect.DeepEqual(got, wantOrdered) {
				t.Fatalf("iteration %d: ChunkOrdered differs from the reference (%v):\n got %+v\nwant %+v", iteration, err, got, wantOrdered)
			}
		}
	}
	if hugeCopies == 0 || runs < 100 {
		t.Fatalf("%d copies of 2 MiB pages, and %d of 200 captures with runs of more than a binding", hugeCopies, runs)
	}
}

// A capture of two MemoryFiles that one resource names has no layout in chunk
// order, as it has none that ChunkOrdered orders.
func TestChunkOrderedHugePageLayoutRefusesSharedResource(t *testing.T) {
	capture := NewMemoryRangeCapture()
	for i := 0; i < 2; i++ {
		f := newLogicalPageTestMemoryFile()
		if err := capture.Record(f, allocateTestPages(t, f, page, false)); err != nil {
			t.Fatal(err)
		}
	}
	want := fmt.Sprintf("captured resource %s refers to multiple MemoryFiles", checkpoint.ResourceID{})
	if _, err := capture.ChunkOrderedHugePageLayout(); err == nil || err.Error() != want {
		t.Fatalf("a capture of two MemoryFiles of one resource has a layout in chunk order (%v), want %q", err, want)
	}
	layout, err := capture.HugePageSnapshotLayout()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := layout.ChunkOrdered(); err == nil || err.Error() != want {
		t.Fatalf("ChunkOrdered orders a layout of two MemoryFiles of one resource (%v), want %q", err, want)
	}
}

// A run makes its bindings, and takes a binding exactly when it is the one it
// would make after its last: of a base page, of the same MemoryFile, with as
// many references, at the next offsets of the MemoryFile and of the packed
// stream, with the next sequences of the logical page and version, and with
// that page's chunk and slot, but not one whose page's sequence wraps around.
func TestCapturedBindingRunTakes(t *testing.T) {
	var allocators [2]LogicalAllocatorID
	allocators[0][0], allocators[1][0] = 1, 2
	bind := func(sequence uint64) CapturedPageBinding {
		pageID := LogicalPageID{Allocator: allocators[0], Sequence: sequence}
		chunk, slot := pageID.Chunk()
		return CapturedPageBinding{
			OldOffset: 0x100000 + sequence*page, StreamOffset: 0x40000 + sequence*page, References: 2, Page: pageID,
			Version: PageVersionID{Allocator: allocators[0], Sequence: 1000 + sequence}, Chunk: chunk, Slot: slot,
		}
	}
	// The run's pages end one logical chunk and start the next.
	last := uint64(logicalPagesPerChunk)
	run := capturedBindingRun{first: bind(last - 2), count: 3}
	for i := 0; i < run.count; i++ {
		if got, want := run.at(i), bind(last-2+uint64(i)); got != want {
			t.Fatalf("binding %d of the run is %+v, want %+v", i, got, want)
		}
	}
	made := make([]CapturedPageBinding, 2)
	run.fill(made, 1, 0x9000)
	for i, b := range made {
		want := bind(last - 1 + uint64(i))
		want.StreamOffset = 0x9000 + uint64(i)*page
		if b != want {
			t.Fatalf("binding %d that the run made from its second is %+v, want %+v", i, b, want)
		}
	}
	next := bind(last + 1)
	if !run.takes(&next) {
		t.Fatalf("the run does not take the binding after its last, %+v", next)
	}
	for _, test := range []struct {
		name   string
		change func(b *CapturedPageBinding)
	}{
		{"a 2 MiB page", func(b *CapturedPageBinding) { b.Huge = true }},
		{"another MemoryFile", func(b *CapturedPageBinding) { b.ResourceID = checkpoint.ResourceID{Path: "b"} }},
		{"more references", func(b *CapturedPageBinding) { b.References++ }},
		{"another offset", func(b *CapturedPageBinding) { b.OldOffset += page }},
		{"another offset of the stream", func(b *CapturedPageBinding) { b.StreamOffset += page }},
		{"another page", func(b *CapturedPageBinding) { b.Page.Sequence++; b.Chunk, b.Slot = b.Page.Chunk() }},
		{"another allocator of its page", func(b *CapturedPageBinding) {
			b.Page.Allocator = allocators[1]
			b.Chunk, b.Slot = b.Page.Chunk()
		}},
		{"another version", func(b *CapturedPageBinding) { b.Version.Sequence++ }},
		{"another allocator of its version", func(b *CapturedPageBinding) { b.Version.Allocator = allocators[1] }},
		{"another chunk", func(b *CapturedPageBinding) { b.Chunk.Sequence++ }},
		{"another slot", func(b *CapturedPageBinding) { b.Slot++ }},
	} {
		b := next
		test.change(&b)
		if run.takes(&b) {
			t.Errorf("the run takes the binding after its last but for %s: %+v", test.name, b)
		}
	}
	// A 2 MiB page's binding is a run alone.
	huge := capturedBindingRun{first: bind(0), count: 1}
	huge.first.Huge = true
	if b := bind(1); huge.takes(&b) {
		t.Errorf("a 2 MiB page's run takes %+v", b)
	}
	// A run's version may wrap around, and its page's may not.
	wrapping := capturedBindingRun{first: bind(7), count: 1}
	wrapping.first.Version.Sequence = math.MaxUint64
	if b := wrapping.at(1); b.Version.Sequence != 0 || !wrapping.takes(&b) {
		t.Errorf("the run of %+v does not take %+v", wrapping.first, b)
	}
	wrapping.first.Page.Sequence = math.MaxUint64
	wrapping.first.Chunk, wrapping.first.Slot = wrapping.first.Page.Chunk()
	if b := wrapping.at(1); wrapping.takes(&b) {
		t.Errorf("the run of %+v takes %+v, whose page's sequence wraps around", wrapping.first, b)
	}
}

// referenceChunkOrdered orders a layout as ChunkOrdered does, the plain way:
// it sorts whatever order the layout is in, and keeps the instances of each
// logical chunk and the slots they hold in maps.
func referenceChunkOrdered(l CapturedMemoryLayout) (CapturedMemoryLayout, error) {
	// Sort indexes, and move each 100-byte binding once.
	order := make([]int32, len(l.Bindings))
	for i := range order {
		order[i] = int32(i)
	}
	slices.SortFunc(order, func(a, b int32) int {
		return referenceCompareChunkOrder(&l.Bindings[a], &l.Bindings[b])
	})
	bindings := make([]CapturedPageBinding, len(order))
	for i, index := range order {
		bindings[i] = l.Bindings[index]
	}
	files := make(map[checkpoint.ResourceID]*MemoryFile)
	for _, region := range l.Regions {
		resource := region.File.ResourceID()
		if previous := files[resource]; previous != nil && previous != region.File {
			return CapturedMemoryLayout{}, fmt.Errorf("captured resource %s refers to multiple MemoryFiles", resource)
		}
		files[resource] = region.File
	}
	ordered := CapturedMemoryLayout{Bindings: bindings}
	var previousPage LogicalPageID
	var previousVersion PageVersionID
	var streamOffset uint64
	// The residency units, as InstallRemoteBindings forms them: a 2 MiB
	// page alone; base pages by logical chunk, in a further instance of the
	// chunk from a page whose slot the current one holds.
	type unit struct {
		chunk    LogicalChunkID
		instance uint32
	}
	instances := make(map[LogicalChunkID]uint32)
	slots := make(map[unit][logicalPagesPerChunk / 64]uint64)
	hugeInstance := uint32(1 << 31)
	for i := range ordered.Bindings {
		binding := &ordered.Bindings[i]
		file := files[binding.ResourceID]
		if file == nil {
			return CapturedMemoryLayout{}, fmt.Errorf("captured binding %s:%#x has no MemoryFile", binding.ResourceID, binding.OldOffset)
		}
		// A branch may legitimately contain multiple content versions of one
		// logical page. For example, two MAP_PRIVATE aliases initially share a
		// page and then diverge through CoW. Chunk assembly deliberately places
		// those versions in separate immutable objects. Only an identical
		// page-version pair is ambiguous here: it would cause the same immutable
		// version to have two physical stream sources.
		if i != 0 && binding.Page == previousPage && binding.Version == previousVersion {
			return CapturedMemoryLayout{}, fmt.Errorf("captured logical page %+v repeats version %+v", binding.Page, binding.Version)
		}
		previousPage = binding.Page
		previousVersion = binding.Version
		key := unit{chunk: binding.Chunk}
		if binding.Huge {
			key.instance = hugeInstance
			hugeInstance++
		} else {
			key.instance = instances[binding.Chunk]
			if used := slots[key]; used[binding.Slot/64]&(uint64(1)<<(binding.Slot%64)) != 0 {
				key.instance++
				instances[binding.Chunk] = key.instance
			}
			used := slots[key]
			used[binding.Slot/64] |= uint64(1) << (binding.Slot % 64)
			slots[key] = used
		}
		binding.StreamOffset = streamOffset
		streamOffset += binding.Length()
		page := memmap.FileRange{Start: binding.OldOffset, End: binding.OldOffset + binding.Length()}
		if len(ordered.Regions) != 0 {
			last := &ordered.Regions[len(ordered.Regions)-1]
			if last.File == file && last.Range.End == page.Start && last.LogicalChunk == key.chunk && last.LogicalChunkInstance == key.instance {
				last.Range.End = page.End
				continue
			}
		}
		ordered.Regions = append(ordered.Regions, RemoteSnapshotRegion{
			ID: RemoteRegionID(len(ordered.Regions) + 1), File: file, Range: page,
			LogicalChunked: true, LogicalChunk: key.chunk, LogicalChunkInstance: key.instance,
		})
	}
	return ordered, nil
}

// referenceCompareChunkOrder orders bindings as referenceChunkOrdered does.
func referenceCompareChunkOrder(left, right *CapturedPageBinding) int {
	// 2 MiB pages come first, so that they leave the base pages of each
	// logical chunk together.
	if left.Huge != right.Huge {
		if left.Huge {
			return -1
		}
		return 1
	}
	if c := bytes.Compare(left.Chunk.Allocator[:], right.Chunk.Allocator[:]); c != 0 {
		return c
	}
	if c := cmp.Compare(left.Chunk.Sequence, right.Chunk.Sequence); c != 0 {
		return c
	}
	if c := cmp.Compare(left.Slot, right.Slot); c != 0 {
		return c
	}
	if c := bytes.Compare(left.Version.Allocator[:], right.Version.Allocator[:]); c != 0 {
		return c
	}
	if c := cmp.Compare(left.Version.Sequence, right.Version.Sequence); c != 0 {
		return c
	}
	if left.ResourceID != right.ResourceID {
		return cmp.Compare(left.ResourceID.String(), right.ResourceID.String())
	}
	return cmp.Compare(left.OldOffset, right.OldOffset)
}

// movedBindings returns bindings with groups of up to 8 of them that follow
// each other moved to random places among the rest.
func movedBindings(rng *rand.Rand, bindings []CapturedPageBinding, groups int) []CapturedPageBinding {
	type group struct {
		at       int
		bindings []CapturedPageBinding
	}
	moved := make([]bool, len(bindings))
	var places []group
	for i := 0; i < groups; i++ {
		start := rng.Intn(len(bindings))
		end := min(len(bindings), start+1+rng.Intn(8))
		g := group{at: rng.Intn(len(bindings) + 1)}
		for k := start; k < end; k++ {
			if !moved[k] {
				moved[k] = true
				g.bindings = append(g.bindings, bindings[k])
			}
		}
		places = append(places, g)
	}
	slices.SortStableFunc(places, func(a, b group) int { return cmp.Compare(a.at, b.at) })
	result := make([]CapturedPageBinding, 0, len(bindings))
	for i := 0; i <= len(bindings); i++ {
		for len(places) != 0 && places[0].at == i {
			result = append(result, places[0].bindings...)
			places = places[1:]
		}
		if i < len(bindings) && !moved[i] {
			result = append(result, bindings[i])
		}
	}
	return result
}

// rewrittenBindings returns bindings, which are in chunk order, as a capture
// of the memory they bind binds them after groups of up to 4 of its pages
// were rewritten: as the remote fork of a family that wrote 2 GiB once binds
// them, in two runs, each followed by half of the rewritten pages, in no
// order.
func rewrittenBindings(rng *rand.Rand, bindings []CapturedPageBinding, groups int) []CapturedPageBinding {
	rewritten := make([]bool, len(bindings))
	var moved [][]CapturedPageBinding
	for i := 0; i < groups; i++ {
		start := rng.Intn(len(bindings))
		end := min(len(bindings), start+1+rng.Intn(4))
		var group []CapturedPageBinding
		for k := start; k < end; k++ {
			if !rewritten[k] {
				rewritten[k] = true
				group = append(group, bindings[k])
			}
		}
		moved = append(moved, group)
	}
	rng.Shuffle(len(moved), func(i, j int) { moved[i], moved[j] = moved[j], moved[i] })
	result := make([]CapturedPageBinding, 0, len(bindings))
	for half, end := range []int{len(bindings) / 2, len(bindings)} {
		for k := half * (len(bindings) / 2); k < end; k++ {
			if !rewritten[k] {
				result = append(result, bindings[k])
			}
		}
		for _, group := range moved[half*len(moved)/2 : (half+1)*len(moved)/2] {
			result = append(result, group...)
		}
	}
	return result
}

// shuffledRuns returns bindings cut at random into runs at most, in random
// order.
func shuffledRuns(rng *rand.Rand, bindings []CapturedPageBinding, runs int) []CapturedPageBinding {
	cuts := []int{0, len(bindings)}
	for i := 1; i < runs; i++ {
		cuts = append(cuts, rng.Intn(len(bindings)+1))
	}
	slices.Sort(cuts)
	segments := make([][]CapturedPageBinding, 0, runs)
	for i := 1; i < len(cuts); i++ {
		segments = append(segments, bindings[cuts[i-1]:cuts[i]])
	}
	rng.Shuffle(len(segments), func(i, j int) { segments[i], segments[j] = segments[j], segments[i] })
	return slices.Concat(segments...)
}

// ChunkOrdered orders a layout as referenceChunkOrdered does, whether the
// layout is in chunk order already, in a few runs in chunk order, in chunk
// order but for a few groups of bindings elsewhere, or in no order: of 2 MiB
// and base pages, of two MemoryFiles and two allocators, with CoW versions of
// one page, and with a page that repeats a version, which neither orders.
func TestCapturedMemoryLayoutChunkOrderedMatchesReference(t *testing.T) {
	files := []*MemoryFile{newLogicalPageTestMemoryFile(), newLogicalPageTestMemoryFile()}
	files[0].opts.ResourceID = checkpoint.ResourceID{Path: "a"}
	files[1].opts.ResourceID = checkpoint.ResourceID{ContainerName: "c", Path: "b"}
	var allocators [2]LogicalAllocatorID
	allocators[0][0], allocators[1][0] = 1, 2
	regions := func() []RemoteSnapshotRegion {
		var regions []RemoteSnapshotRegion
		for _, f := range files {
			regions = append(regions, RemoteSnapshotRegion{
				ID: RemoteRegionID(len(regions) + 1), File: f, Range: memmap.FileRange{Start: 0, End: 1 << 32},
			})
		}
		return regions
	}
	bind := func(allocator LogicalAllocatorID, sequence, version uint64, huge bool, offset uint64) CapturedPageBinding {
		pageID := LogicalPageID{Allocator: allocator, Sequence: sequence}
		chunk, slot := pageID.Chunk()
		return CapturedPageBinding{
			ResourceID: files[0].ResourceID(), OldOffset: offset, References: 1, Page: pageID,
			Version: PageVersionID{Allocator: allocator, Sequence: version}, Chunk: chunk, Slot: slot, Huge: huge,
		}
	}
	// Pages next to each other in chunk order, which a further instance of
	// a chunk takes or not: versions of slots in turn, a base page after a
	// 2 MiB page of its chunk, and pages at one slot of another chunk and of
	// a chunk of another allocator.
	for i, bindings := range [][]CapturedPageBinding{
		{bind(allocators[0], 0, 1, false, 0), bind(allocators[0], 0, 2, false, page), bind(allocators[0], 1, 1, false, 2*page), bind(allocators[0], 1, 2, false, 3*page)},
		{bind(allocators[0], 0, 1, true, 0), bind(allocators[0], 0, 2, false, hugepage)},
		{bind(allocators[0], 5, 1, false, 0), bind(allocators[0], uint64(logicalPagesPerChunk)+5, 1, false, page)},
		{bind(allocators[0], 5, 1, false, 0), bind(allocators[1], 5, 1, false, page)},
	} {
		layout := CapturedMemoryLayout{Regions: regions(), Bindings: bindings}
		want, err := referenceChunkOrdered(layout)
		if err != nil {
			t.Fatalf("layout %d: reference: %v", i, err)
		}
		got, err := layout.ChunkOrdered()
		if err != nil {
			t.Fatalf("layout %d: %v", i, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("layout %d: ChunkOrdered differs from the reference:\n got %+v\nwant %+v", i, got, want)
		}
	}
	rng := rand.New(rand.NewSource(1))
	repeats := 0
	for iteration := 0; iteration < 400; iteration++ {
		layout := CapturedMemoryLayout{Regions: regions()}
		for i, n := 0, 1+rng.Intn(800); i < n; i++ {
			// Few chunks, so that pages share slots in versions of them.
			pageID := LogicalPageID{Allocator: allocators[rng.Intn(2)], Sequence: uint64(rng.Intn(4 * logicalPagesPerChunk))}
			huge := rng.Intn(16) == 0
			if huge {
				pageID.Sequence &^= pagesPerHugePage() - 1
			}
			chunk, slot := pageID.Chunk()
			layout.Bindings = append(layout.Bindings, CapturedPageBinding{
				ResourceID: files[rng.Intn(2)].ResourceID(),
				OldOffset:  uint64(rng.Intn(1<<18)) * page,
				References: 1 + uint64(rng.Intn(3)),
				Page:       pageID,
				Version:    PageVersionID{Allocator: allocators[rng.Intn(2)], Sequence: uint64(rng.Intn(1 << 12))},
				Chunk:      chunk,
				Slot:       slot,
				Huge:       huge,
			})
		}
		if iteration%5 == 4 {
			layout.Bindings = append(layout.Bindings, layout.Bindings[rng.Intn(len(layout.Bindings))])
		}
		// A quarter of the layouts come in chunk order, a quarter in a few
		// runs in chunk order, and a quarter in chunk order but for a few
		// groups of bindings elsewhere, as captures make them.
		if iteration%4 != 0 {
			slices.SortFunc(layout.Bindings, func(a, b CapturedPageBinding) int { return referenceCompareChunkOrder(&a, &b) })
			switch iteration % 4 {
			case 2:
				layout.Bindings = shuffledRuns(rng, layout.Bindings, 2+rng.Intn(20))
			case 3:
				layout.Bindings = movedBindings(rng, layout.Bindings, 1+rng.Intn(1+len(layout.Bindings)/32))
			}
		}
		want, wantErr := referenceChunkOrdered(layout)
		got, err := layout.ChunkOrdered()
		if wantErr != nil {
			repeats++
			if err == nil || err.Error() != wantErr.Error() {
				t.Fatalf("iteration %d: ChunkOrdered returned %v, want %v", iteration, err, wantErr)
			}
			continue
		}
		if err != nil {
			t.Fatalf("iteration %d: %v", iteration, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("iteration %d: ChunkOrdered differs from the reference:\n got %+v\nwant %+v", iteration, got, want)
		}
	}
	if repeats == 0 || repeats == 400 {
		t.Fatalf("%d of 400 layouts repeated a page's version", repeats)
	}
}

// ChunkOrdered orders the bindings of a capture of memory written once as
// referenceChunkOrdered does, but for a few pages rewritten since, which the
// capture binds where they are now: after the runs in chunk order of its
// halves and at their ends, and between many runs. It orders each run whole,
// where no other's bindings come between its own.
func TestCapturedMemoryLayoutChunkOrderedOrdersRunsWhole(t *testing.T) {
	sequential := sequentialCapturedLayout(newLogicalPageTestMemoryFile(), 4096)
	// The bindings of sequential from the first to the last of each span.
	spans := func(spans ...[2]int) []CapturedPageBinding {
		var bindings []CapturedPageBinding
		for _, span := range spans {
			bindings = append(bindings, sequential.Bindings[span[0]:span[1]+1]...)
		}
		return bindings
	}
	// The first 4000 pages but 96 rewritten since, then each of those before
	// one of the last 96.
	interleaved := [][2]int{{0, 8}}
	for k := 1; k < 96; k++ {
		interleaved = append(interleaved, [2]int{20*k - 10, 20*k + 8})
	}
	interleaved = append(interleaved, [2]int{1910, 3999})
	for k := 0; k < 96; k++ {
		interleaved = append(interleaved, [2]int{20*k + 9, 20*k + 9}, [2]int{4000 + k, 4000 + k})
	}
	for _, test := range []struct {
		name     string
		bindings []CapturedPageBinding
		runs     int
	}{
		{"sorted", spans([2]int{0, 4095}), 1},
		// A page of the second half follows the first, and a page of the
		// first precedes the second: its run ends, and the next starts, with
		// them, the only bindings to drop from the two for one to precede
		// the other; from either alone, a quarter of all would be.
		{"halves", spans(
			[2]int{0, 999}, [2]int{1001, 1499}, [2]int{1501, 2047}, [2]int{3500, 3500},
			[2]int{1000, 1000}, [2]int{2048, 3499}, [2]int{3501, 3999}, [2]int{4001, 4095},
			[2]int{4000, 4000}, [2]int{1500, 1500}), 10},
		{"interleaved", spans(interleaved...), len(interleaved)},
	} {
		layout := CapturedMemoryLayout{Regions: sequential.Regions, Bindings: test.bindings}
		if len(layout.Bindings) != 4096 {
			t.Fatalf("%s: %d bindings", test.name, len(layout.Bindings))
		}
		want, err := referenceChunkOrdered(layout)
		if err != nil {
			t.Fatalf("%s: reference: %v", test.name, err)
		}
		got, err := layout.ChunkOrdered()
		if err != nil {
			t.Fatalf("%s: %v", test.name, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: ChunkOrdered differs from the reference:\n got %+v\nwant %+v", test.name, got, want)
		}
		runs := capturedBindingRuns(test.bindings)
		if segments := chunkOrderSegments(runs); len(runs) != test.runs || len(segments) != len(runs) {
			t.Errorf("%s: ChunkOrdered orders %d runs in %d segments, want %d runs, each one", test.name, len(runs), len(segments), test.runs)
		}
	}
}

func TestCapturedMemoryLayoutChunkOrderedAllowsDivergedCOWAliases(t *testing.T) {
	f := newLogicalPageTestMemoryFile()
	source, err := f.findAllocatableAndMarkUsed(&allocState{
		length: page,
		opts:   AllocOpts{Dir: BottomUp},
	})
	if err != nil {
		t.Fatal(err)
	}
	target, err := f.findAllocatableAndMarkUsed(&allocState{
		length: page,
		opts:   AllocOpts{Dir: BottomUp},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer f.DecRef(target)
	defer f.DecRef(source)
	if err := f.AdoptCOWIdentities(f, source, target); err != nil {
		t.Fatal(err)
	}
	sourcePage, sourceVersion, ok := f.LogicalPageVersionAt(source.Start)
	if !ok {
		t.Fatal("source page has no identities")
	}
	targetPage, targetVersion, ok := f.LogicalPageVersionAt(target.Start)
	if !ok {
		t.Fatal("target page has no identities")
	}
	if sourcePage != targetPage || sourceVersion == targetVersion {
		t.Fatalf("CoW identities source=(%+v,%+v) target=(%+v,%+v)", sourcePage, sourceVersion, targetPage, targetVersion)
	}
	chunk, slot := sourcePage.Chunk()
	layout := CapturedMemoryLayout{
		Regions: []RemoteSnapshotRegion{{ID: 1, File: f, Range: memmap.FileRange{Start: source.Start, End: target.End}}},
		Bindings: []CapturedPageBinding{
			{OldOffset: source.Start, References: 1, Page: sourcePage, Version: sourceVersion, Chunk: chunk, Slot: slot},
			{OldOffset: target.Start, References: 1, Page: targetPage, Version: targetVersion, Chunk: chunk, Slot: slot},
		},
	}
	ordered, err := layout.ChunkOrdered()
	if err != nil {
		t.Fatal(err)
	}
	if got := len(ordered.Bindings); got != 2 {
		t.Fatalf("got %d bindings, want 2", got)
	}
	if ordered.Bindings[0].Page != ordered.Bindings[1].Page || ordered.Bindings[0].Version == ordered.Bindings[1].Version {
		t.Fatalf("ordered bindings lost divergent CoW versions: %+v", ordered.Bindings)
	}
}

func TestMemoryRangeCaptureRejectsRetiredPage(t *testing.T) {
	f := newLogicalPageTestMemoryFile()
	fr, err := f.findAllocatableAndMarkUsed(&allocState{
		length: page,
		opts:   AllocOpts{Dir: BottomUp},
	})
	if err != nil {
		t.Fatal(err)
	}
	capture := NewMemoryRangeCapture()
	if err := capture.Record(f, fr); err != nil {
		t.Fatal(err)
	}
	f.DecRef(fr)
	if _, err := capture.Bindings(); err == nil {
		t.Fatal("Bindings succeeded after the captured page was retired")
	}
}

func TestAdoptCOWIdentitiesPreservesPageAndChangesVersion(t *testing.T) {
	f := newLogicalPageTestMemoryFile()
	source, err := f.findAllocatableAndMarkUsed(&allocState{
		length: 2 * page,
		opts:   AllocOpts{Dir: BottomUp},
	})
	if err != nil {
		t.Fatal(err)
	}
	target, err := f.findAllocatableAndMarkUsed(&allocState{
		length: 2 * page,
		opts:   AllocOpts{Dir: BottomUp},
	})
	if err != nil {
		t.Fatal(err)
	}
	sourceID, sourceVersion, ok := f.LogicalPageVersionAt(source.Start)
	if !ok {
		t.Fatal("source page has no identities")
	}
	transientTargetID, _, ok := f.LogicalPageVersionAt(target.Start)
	if !ok {
		t.Fatal("target page has no initial identities")
	}
	if err := f.AdoptCOWIdentities(f, source, target); err != nil {
		t.Fatal(err)
	}
	targetID, targetVersion, ok := f.LogicalPageVersionAt(target.Start)
	if !ok {
		t.Fatal("target page has no adopted identities")
	}
	if targetID != sourceID {
		t.Fatalf("CoW changed logical page ID: source=%+v target=%+v", sourceID, targetID)
	}
	if targetVersion == sourceVersion {
		t.Fatalf("CoW retained content version: source=%+v target=%+v", sourceVersion, targetVersion)
	}
	if targetID == transientTargetID {
		t.Fatalf("CoW retained target allocation's transient logical ID: %+v", targetID)
	}
	gotSourceID, gotSourceVersion, ok := f.LogicalPageVersionAt(source.Start)
	if !ok || gotSourceID != sourceID || gotSourceVersion != sourceVersion {
		t.Fatalf("CoW changed source identities: got=(%+v,%+v,%v) want=(%+v,%+v,true)", gotSourceID, gotSourceVersion, ok, sourceID, sourceVersion)
	}
	f.DecRef(target)
	f.DecRef(source)
}

// An allocation whose caller may commit only some of its pages recycles waste
// pages if it is small, zeroing what their last user left in them, and takes
// free pages otherwise.
func TestAllocateUncommittedRecyclesSmallWaste(t *testing.T) {
	for _, test := range []struct {
		length  uint64
		recycle bool
	}{
		{length: 2 * page, recycle: true},
		{length: maxRecycledUncommittedBytes, recycle: true},
		{length: maxRecycledUncommittedBytes + page, recycle: false},
	} {
		f := newEmptyRemoteTestMemoryFile(t)
		// Keep the releaser from releasing the waste before it can be recycled.
		f.mu.Lock()
		f.holdReleaserLocked()
		f.mu.Unlock()
		used, err := f.Allocate(test.length, AllocOpts{Kind: usage.Anonymous, Mode: AllocateAndWritePopulate})
		if err != nil {
			t.Fatal(err)
		}
		dsts, err := f.MapInternal(used, hostarch.Write)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := safemem.CopySeq(dsts, safemem.BlockSeqOf(safemem.BlockFromSafeSlice(bytes.Repeat([]byte{0x5a}, int(test.length))))); err != nil {
			t.Fatal(err)
		}
		f.DecRef(used)
		got, err := f.Allocate(test.length, AllocOpts{Kind: usage.Anonymous, Mode: AllocateUncommitted})
		if err != nil {
			t.Fatal(err)
		}
		if recycled := got == used; recycled != test.recycle {
			t.Errorf("allocation of %d bytes: got %v from waste %v, recycled=%t, want %t", test.length, got, used, recycled, test.recycle)
		}
		srcs, err := f.MapInternal(got, hostarch.Read)
		if err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, test.length)
		if _, err := safemem.CopySeq(safemem.BlockSeqOf(safemem.BlockFromSafeSlice(buf)), srcs); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(buf, make([]byte, test.length)) {
			t.Errorf("allocation of %d bytes holds data its pages had as waste", test.length)
		}
		f.DecRef(got)
		f.mu.Lock()
		f.unholdReleaserLocked()
		f.mu.Unlock()
		f.Destroy()
	}
}

// The releaser releases runs of waste of a huge page or more before smaller
// ones, and, among either, higher ones first.
func TestReleaserReleasesLargeRunsFirst(t *testing.T) {
	f := newLogicalPageTestMemoryFile()
	for _, fr := range []memmap.FileRange{
		{0, hugepage},
		{hugepage + page, hugepage + 2*page},
		{2 * hugepage, 3*hugepage + page},
		{chunkSize - page, chunkSize},
	} {
		f.unwasteSmall.RemoveRange(fr)
	}
	for _, want := range []memmap.FileRange{
		{2 * hugepage, 3*hugepage + page},
		{0, hugepage},
		{chunkSize - page, chunkSize},
		{hugepage + page, hugepage + 2*page},
	} {
		if fr, kind, ok := f.nextReleaseLocked(); !ok || kind != releaseSmall || fr != want {
			t.Fatalf("nextReleaseLocked() = %v, %d, %t, want %v, %d, true", fr, kind, ok, want, releaseSmall)
		}
	}
	if fr, _, ok := f.nextReleaseLocked(); ok {
		t.Fatalf("nextReleaseLocked() = %v with no waste left", fr)
	}
}

func TestFindAllocatable(t *testing.T) {
	for _, test := range []struct {
		name string
		// Initial state:
		chunkHuge []bool
		existing  []existingSegment
		// Allocation parameters:
		length  uint64
		huge    bool
		recycle bool
		dir     Direction
		// Expected outcome:
		want uint64
	}{
		{
			name:   "initial small allocation, bottom-up",
			length: page,
			want:   0,
		},
		{
			name:   "initial small allocation, top-down",
			length: page,
			dir:    TopDown,
			want:   chunkSize - page,
		},
		{
			name:   "initial small allocation, multiple pages, top-down",
			length: 2 * page,
			dir:    TopDown,
			want:   chunkSize - 2*page,
		},
		{
			name:    "initial small allocation, recycling enabled, bottom-up",
			length:  page,
			recycle: true,
			want:    0,
		},
		{
			name:   "initial huge allocation, bottom-up",
			length: hugepage,
			huge:   true,
			want:   0,
		},
		{
			name:   "initial huge allocation, top-down",
			length: hugepage,
			huge:   true,
			dir:    TopDown,
			want:   chunkSize - hugepage,
		},
		{
			name:   "initial huge allocation, multiple pages, top-down",
			length: 2 * hugepage,
			huge:   true,
			dir:    TopDown,
			want:   chunkSize - 2*hugepage,
		},
		{
			name:    "initial huge allocation, recycling enabled, bottom-up",
			length:  hugepage,
			huge:    true,
			recycle: true,
			want:    0,
		},
		{
			name:      "huge allocation uses huge pages in new chunk",
			chunkHuge: []bool{false},
			length:    hugepage,
			huge:      true,
			want:      chunkSize,
		},
		{
			name:      "huge allocation uses huge pages in existing chunk",
			chunkHuge: []bool{false, true},
			length:    hugepage,
			huge:      true,
			want:      chunkSize,
		},
		{
			name:      "hugepage-sized non-huge allocation uses small pages in new chunk",
			chunkHuge: []bool{true},
			length:    hugepage,
			want:      chunkSize,
		},
		{
			name:      "hugepage-sized non-huge allocation uses small pages in existing chunk",
			chunkHuge: []bool{true, false},
			length:    hugepage,
			want:      chunkSize,
		},
		{
			name:      "bottom-up small allocation begins at start of file",
			chunkHuge: []bool{false},
			existing: []existingSegment{
				{page, 2 * page, existingUsed},
			},
			length: page,
			want:   0,
		},
		{
			name:      "top-down small allocation begins at end of last chunk",
			chunkHuge: []bool{false},
			existing: []existingSegment{
				{chunkSize - 2*page, chunkSize - page, existingUsed},
			},
			length: page,
			dir:    TopDown,
			want:   chunkSize - page,
		},
		{
			name:      "bottom-up huge allocation begins at start of file",
			chunkHuge: []bool{true},
			existing: []existingSegment{
				{hugepage, 2 * hugepage, existingUsed},
			},
			length: hugepage,
			huge:   true,
			want:   0,
		},
		{
			name:      "top-down huge allocation begins at end of last chunk",
			chunkHuge: []bool{true},
			existing: []existingSegment{
				{chunkSize - 2*hugepage, chunkSize - hugepage, existingUsed},
			},
			length: hugepage,
			huge:   true,
			dir:    TopDown,
			want:   chunkSize - hugepage,
		},
		{
			name:      "bottom-up small allocation can extend multiple chunks",
			chunkHuge: []bool{false},
			existing: []existingSegment{
				{chunkSize/2 - page, chunkSize / 2, existingUsed},
			},
			length: 2*chunkSize + page,
			want:   chunkSize / 2,
		},
		{
			name:      "top-down small allocation can extend multiple chunks",
			chunkHuge: []bool{false},
			existing: []existingSegment{
				{chunkSize/2 - page, chunkSize / 2, existingUsed},
			},
			length: 2*chunkSize + page,
			dir:    TopDown,
			want:   chunkSize - page,
		},
		{
			name:      "bottom-up huge allocation can extend multiple chunks",
			chunkHuge: []bool{true},
			existing: []existingSegment{
				{chunkSize/2 - hugepage, chunkSize / 2, existingUsed},
			},
			length: 2*chunkSize + hugepage,
			huge:   true,
			want:   chunkSize / 2,
		},
		{
			name:      "top-down huge allocation can extend multiple chunks",
			chunkHuge: []bool{true},
			existing: []existingSegment{
				{chunkSize/2 - hugepage, chunkSize / 2, existingUsed},
			},
			length: 2*chunkSize + hugepage,
			huge:   true,
			dir:    TopDown,
			want:   chunkSize - hugepage,
		},
		{
			name:      "bottom-up small allocation finds first free gap",
			chunkHuge: []bool{false},
			existing: []existingSegment{
				{0, page, existingUsed},
				{2 * page, 3 * page, existingUsed},
			},
			length: page,
			want:   page,
		},
		{
			name:      "top-down small allocation finds last free gap",
			chunkHuge: []bool{false},
			existing: []existingSegment{
				{chunkSize - page, chunkSize, existingUsed},
				{chunkSize - 3*page, chunkSize - 2*page, existingUsed},
			},
			length: page,
			dir:    TopDown,
			want:   chunkSize - 2*page,
		},
		{
			name:      "bottom-up huge allocation finds first free gap",
			chunkHuge: []bool{true},
			existing: []existingSegment{
				{0, hugepage, existingUsed},
				{2 * hugepage, 3 * hugepage, existingUsed},
			},
			length: hugepage,
			huge:   true,
			want:   hugepage,
		},
		{
			name:      "top-down huge allocation finds last free gap",
			chunkHuge: []bool{true},
			existing: []existingSegment{
				{chunkSize - hugepage, chunkSize, existingUsed},
				{chunkSize - 3*hugepage, chunkSize - 2*hugepage, existingUsed},
			},
			length: hugepage,
			huge:   true,
			dir:    TopDown,
			want:   chunkSize - 2*hugepage,
		},
		{
			name:      "bottom-up small allocation skips undersized free gap",
			chunkHuge: []bool{false},
			existing: []existingSegment{
				{0, page, existingUsed},
				{2 * page, 3 * page, existingUsed},
			},
			length: 2 * page,
			want:   3 * page,
		},
		{
			name:      "top-down small allocation skips undersized free gap",
			chunkHuge: []bool{false},
			existing: []existingSegment{
				{chunkSize - page, chunkSize, existingUsed},
				{chunkSize - 3*page, chunkSize - 2*page, existingUsed},
			},
			length: 2 * page,
			dir:    TopDown,
			want:   chunkSize - 5*page,
		},
		{
			name:      "bottom-up huge allocation skips undersized free gap",
			chunkHuge: []bool{true},
			existing: []existingSegment{
				{0, hugepage, existingUsed},
				{2 * hugepage, 3 * hugepage, existingUsed},
			},
			length: 2 * hugepage,
			huge:   true,
			want:   3 * hugepage,
		},
		{
			name:      "top-down huge allocation skips undersized free gap",
			chunkHuge: []bool{true},
			existing: []existingSegment{
				{chunkSize - hugepage, chunkSize, existingUsed},
				{chunkSize - 3*hugepage, chunkSize - 2*hugepage, existingUsed},
			},
			length: 2 * hugepage,
			huge:   true,
			dir:    TopDown,
			want:   chunkSize - 5*hugepage,
		},
		{
			name:      "recycling bottom-up small allocation skips used pages",
			chunkHuge: []bool{false},
			existing: []existingSegment{
				{0, page, existingUsed},
			},
			length:  page,
			recycle: true,
			want:    page,
		},
		{
			name:      "recycling top-down small allocation skips used pages",
			chunkHuge: []bool{false},
			existing: []existingSegment{
				{chunkSize - page, chunkSize, existingUsed},
			},
			length:  page,
			recycle: true,
			dir:     TopDown,
			want:    chunkSize - 2*page,
		},
		{
			name:      "recycling bottom-up huge allocation skips used pages",
			chunkHuge: []bool{true},
			existing: []existingSegment{
				{0, hugepage, existingUsed},
			},
			length:  hugepage,
			huge:    true,
			recycle: true,
			want:    hugepage,
		},
		{
			name:      "recycling top-down huge allocation skips used pages",
			chunkHuge: []bool{true},
			existing: []existingSegment{
				{chunkSize - hugepage, chunkSize, existingUsed},
			},
			length:  hugepage,
			huge:    true,
			recycle: true,
			dir:     TopDown,
			want:    chunkSize - 2*hugepage,
		},
		{
			name:      "non-recycling bottom-up small allocation skips waste pages",
			chunkHuge: []bool{false},
			existing: []existingSegment{
				{0, maxRecycledUncommittedBytes + page, existingWaste},
			},
			length: maxRecycledUncommittedBytes + page,
			want:   maxRecycledUncommittedBytes + page,
		},
		{
			name:      "non-recycling top-down small allocation skips waste pages",
			chunkHuge: []bool{false},
			existing: []existingSegment{
				{chunkSize - (maxRecycledUncommittedBytes + page), chunkSize, existingWaste},
			},
			length: maxRecycledUncommittedBytes + page,
			dir:    TopDown,
			want:   chunkSize - 2*(maxRecycledUncommittedBytes+page),
		},
		{
			name:      "uncommitted bottom-up allocation of few small pages recycles waste pages",
			chunkHuge: []bool{false},
			existing: []existingSegment{
				{0, page, existingWaste},
			},
			length: page,
			want:   0,
		},
		{
			name:      "uncommitted top-down allocation of few small pages recycles waste pages",
			chunkHuge: []bool{false},
			existing: []existingSegment{
				{chunkSize - page, chunkSize, existingWaste},
			},
			length: page,
			dir:    TopDown,
			want:   chunkSize - page,
		},
		{
			name:      "non-recycling bottom-up huge allocation skips waste pages",
			chunkHuge: []bool{true},
			existing: []existingSegment{
				{0, hugepage, existingWaste},
			},
			length: hugepage,
			huge:   true,
			want:   hugepage,
		},
		{
			name:      "non-recycling top-down huge allocation skips waste pages",
			chunkHuge: []bool{true},
			existing: []existingSegment{
				{chunkSize - hugepage, chunkSize, existingWaste},
			},
			length: hugepage,
			huge:   true,
			dir:    TopDown,
			want:   chunkSize - 2*hugepage,
		},
		{
			name:      "recycling bottom-up small allocation recycles waste pages",
			chunkHuge: []bool{false},
			existing: []existingSegment{
				{0, page, existingWaste},
			},
			length:  page,
			recycle: true,
			want:    0,
		},
		{
			name:      "recycling top-down small allocation recycles waste pages",
			chunkHuge: []bool{false},
			existing: []existingSegment{
				{chunkSize - page, chunkSize, existingWaste},
			},
			length:  page,
			recycle: true,
			dir:     TopDown,
			want:    chunkSize - page,
		},
		{
			name:      "recycling bottom-up huge allocation recycles waste pages",
			chunkHuge: []bool{true},
			existing: []existingSegment{
				{0, hugepage, existingWaste},
			},
			length:  hugepage,
			huge:    true,
			recycle: true,
			want:    0,
		},
		{
			name:      "recycling top-down huge allocation recycles waste pages",
			chunkHuge: []bool{true},
			existing: []existingSegment{
				{chunkSize - hugepage, chunkSize, existingWaste},
			},
			length:  hugepage,
			huge:    true,
			recycle: true,
			dir:     TopDown,
			want:    chunkSize - hugepage,
		},
		{
			name:      "recycling bottom-up huge allocation aligns within unaligned waste pages",
			chunkHuge: []bool{true},
			existing: []existingSegment{
				{0, page, existingUsed},
				{page, 2 * hugepage, existingWaste},
			},
			length:  hugepage,
			huge:    true,
			recycle: true,
			want:    hugepage,
		},
		{
			name:      "recycling top-down huge allocation aligns within unaligned waste pages",
			chunkHuge: []bool{true},
			existing: []existingSegment{
				{chunkSize - 2*hugepage, chunkSize - page, existingWaste},
				{chunkSize - page, chunkSize, existingUsed},
			},
			length:  hugepage,
			huge:    true,
			recycle: true,
			dir:     TopDown,
			want:    chunkSize - 2*hugepage,
		},
		{
			name:      "recycling bottom-up huge allocation aligns within barely large enough waste pages",
			chunkHuge: []bool{true},
			existing: []existingSegment{
				{hugepage - page, 2 * hugepage, existingWaste},
			},
			length:  hugepage,
			huge:    true,
			recycle: true,
			want:    hugepage,
		},
		{
			name:      "recycling top-down huge allocation aligns within barely large enough waste pages",
			chunkHuge: []bool{true},
			existing: []existingSegment{
				{chunkSize - 2*hugepage, chunkSize - hugepage + page, existingWaste},
			},
			length:  hugepage,
			huge:    true,
			recycle: true,
			dir:     TopDown,
			want:    chunkSize - 2*hugepage,
		},
		{
			name:      "recycling bottom-up huge allocation skips unaligned waste pages that can't fit",
			chunkHuge: []bool{true},
			existing: []existingSegment{
				{0, page, existingUsed},
				{page, hugepage + page, existingWaste},
				{hugepage + page, 2 * hugepage, existingUsed},
			},
			length:  hugepage,
			huge:    true,
			recycle: true,
			want:    2 * hugepage,
		},
		{
			name:      "recycling bottom-up huge allocation skips to later waste pages that fit",
			chunkHuge: []bool{true},
			existing: []existingSegment{
				{0, page, existingUsed},
				{page, hugepage + page, existingWaste},
				{hugepage + page, 2 * hugepage, existingUsed},
				{2 * hugepage, 4 * hugepage, existingWaste},
			},
			length:  hugepage,
			huge:    true,
			recycle: true,
			want:    2 * hugepage,
		},
		{
			name:      "recycling top-down huge allocation skips to earlier waste pages that fit",
			chunkHuge: []bool{true},
			existing: []existingSegment{
				{chunkSize - 4*hugepage, chunkSize - 2*hugepage, existingWaste},
				{chunkSize - 2*hugepage, chunkSize - hugepage - page, existingUsed},
				{chunkSize - hugepage - page, chunkSize - page, existingWaste},
				{chunkSize - page, chunkSize, existingUsed},
			},
			length:  hugepage,
			huge:    true,
			recycle: true,
			dir:     TopDown,
			want:    chunkSize - 3*hugepage,
		},
		{
			name:      "non-recycling bottom-up small allocation skips releasing pages",
			chunkHuge: []bool{false},
			existing: []existingSegment{
				{0, page, existingReleasing},
			},
			length: page,
			want:   page,
		},
		{
			name:      "non-recycling top-down small allocation skips releasing pages",
			chunkHuge: []bool{false},
			existing: []existingSegment{
				{chunkSize - page, chunkSize, existingReleasing},
			},
			length: page,
			dir:    TopDown,
			want:   chunkSize - 2*page,
		},
		{
			name:      "non-recycling bottom-up huge allocation skips releasing pages",
			chunkHuge: []bool{true},
			existing: []existingSegment{
				{0, hugepage, existingReleasing},
			},
			length: hugepage,
			huge:   true,
			want:   hugepage,
		},
		{
			name:      "non-recycling top-down huge allocation skips releasing pages",
			chunkHuge: []bool{true},
			existing: []existingSegment{
				{chunkSize - hugepage, chunkSize, existingReleasing},
			},
			length: hugepage,
			huge:   true,
			dir:    TopDown,
			want:   chunkSize - 2*hugepage,
		},
		{
			name:      "recycling bottom-up small allocation skips releasing pages",
			chunkHuge: []bool{false},
			existing: []existingSegment{
				{0, page, existingReleasing},
			},
			length:  page,
			recycle: true,
			want:    page,
		},
		{
			name:      "recycling top-down small allocation skips releasing pages",
			chunkHuge: []bool{false},
			existing: []existingSegment{
				{chunkSize - page, chunkSize, existingReleasing},
			},
			length:  page,
			recycle: true,
			dir:     TopDown,
			want:    chunkSize - 2*page,
		},
		{
			name:      "recycling bottom-up huge allocation skips releasing pages",
			chunkHuge: []bool{true},
			existing: []existingSegment{
				{0, hugepage, existingReleasing},
			},
			length:  hugepage,
			huge:    true,
			recycle: true,
			want:    hugepage,
		},
		{
			name:      "recycling top-down huge allocation skips releasing pages",
			chunkHuge: []bool{true},
			existing: []existingSegment{
				{chunkSize - hugepage, chunkSize, existingReleasing},
			},
			length:  hugepage,
			huge:    true,
			recycle: true,
			dir:     TopDown,
			want:    chunkSize - 2*hugepage,
		},
		{
			name:      "bottom-up huge allocation skips the unaligned start of a free gap",
			chunkHuge: []bool{true},
			existing: []existingSegment{
				{0, hugepage + page, existingUsed},
			},
			length: hugepage,
			huge:   true,
			want:   2 * hugepage,
		},
		{
			name:      "top-down huge allocation skips the unaligned end of a free gap",
			chunkHuge: []bool{true},
			existing: []existingSegment{
				{chunkSize - hugepage - page, chunkSize, existingUsed},
			},
			length: hugepage,
			huge:   true,
			dir:    TopDown,
			want:   chunkSize - 3*hugepage,
		},
		{
			name:      "recycling bottom-up huge allocation recycles only aligned waste pages",
			chunkHuge: []bool{true},
			existing: []existingSegment{
				{0, page, existingUsed},
				{page, 2 * hugepage, existingWaste},
			},
			length:  hugepage,
			huge:    true,
			recycle: true,
			want:    hugepage,
		},
		{
			name:      "recycling top-down huge allocation recycles only aligned waste pages",
			chunkHuge: []bool{true},
			existing: []existingSegment{
				{chunkSize - 2*hugepage, chunkSize - page, existingWaste},
				{chunkSize - page, chunkSize, existingUsed},
			},
			length:  hugepage,
			huge:    true,
			recycle: true,
			dir:     TopDown,
			want:    chunkSize - 2*hugepage,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			// Build the fake MemoryFile.
			f := &MemoryFile{
				opts: MemoryFileOpts{
					ExpectHugepages:         true,
					DisableMemoryAccounting: true,
				},
			}
			f.initFields()
			chunks := make([]chunkInfo, len(test.chunkHuge))
			for i, huge := range test.chunkHuge {
				chunks[i].huge = huge
				chunkFR := memmap.FileRange{uint64(i) * chunkSize, uint64(i+1) * chunkSize}
				if huge {
					f.unfreeHuge.RemoveRange(chunkFR)
				} else {
					f.unfreeSmall.RemoveRange(chunkFR)
				}
			}
			f.chunks.Store(&chunks)
			for _, es := range test.existing {
				f.forEachChunk(memmap.FileRange{es.start, es.end}, func(chunk *chunkInfo, chunkFR memmap.FileRange) bool {
					unwaste, unfree := &f.unwasteSmall, &f.unfreeSmall
					if chunk.huge {
						unwaste, unfree = &f.unwasteHuge, &f.unfreeHuge
					}
					switch es.state {
					case existingUsed:
						unfree.InsertRange(chunkFR, unfreeInfo{refs: 1})
					case existingWaste:
						unfree.InsertRange(chunkFR, unfreeInfo{refs: 0})
						unwaste.RemoveRange(chunkFR)
					case existingReleasing:
						unfree.InsertRange(chunkFR, unfreeInfo{refs: 0})
					default:
						t.Fatalf("existingSegment %+v has unknown state", es)
					}
					f.memAcct.InsertRange(chunkFR, memAcctInfo{
						wasteOrReleasing: es.state != existingUsed,
					})
					return true
				})
			}

			// Perform the test allocation.
			alloc := allocState{
				length: test.length,
				opts: AllocOpts{
					Huge: test.huge,
					Dir:  test.dir,
				},
				huge: test.huge,
			}
			if test.recycle {
				alloc.opts.Mode = AllocateCallerIndirectCommit
				alloc.willCommit = true
			}
			fr, err := f.findAllocatableAndMarkUsed(&alloc)
			if err != nil {
				t.Fatalf("findAllocatableAndMarkUsed(%+v): failed: %v, want: %#x\n%v", alloc, err, test.want, f)
			}
			if fr.Start != test.want {
				t.Errorf("findAllocatableAndMarkUsed(%+v): got: start=%#x, want: %#x\n%v", alloc, fr.Start, test.want, f)
			}
			if wantEnd := test.want + test.length; fr.End != wantEnd {
				t.Errorf("findAllocatableAndMarkUsed(%+v): got: end=%#x, want: %#x\n%v", alloc, fr.End, wantEnd, f)
			}
		})
	}
}
