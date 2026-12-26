// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build !pagesize_64k

package pgalloc

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math/rand"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/sentry/checkpoint"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/usage"
)

func sparseTestInstall(objectByte byte) SparseChunkInstall {
	var object SparseChunkObjectID
	object[0] = objectByte
	var allocator LogicalAllocatorID
	allocator[0] = 1
	return SparseChunkInstall{
		Object: object, Kind: usage.Anonymous,
		Runs: []SparseChunkRun{
			{Position: 3, Pages: 1, Page: LogicalPageID{Allocator: allocator, Sequence: 7*logicalPagesPerChunk + 3}, Version: PageVersionID{Allocator: allocator, Sequence: 30}},
			{Position: 4, Pages: 1, Page: LogicalPageID{Allocator: allocator, Sequence: 7*logicalPagesPerChunk + 4}, Version: PageVersionID{Allocator: allocator, Sequence: 31}},
		},
	}
}

func TestInstallSparseChunksReusesResidentObject(t *testing.T) {
	mf := newEmptyRemoteTestMemoryFile(t)
	defer mf.Destroy()
	install := sparseTestInstall(1)
	firstInstall, err := mf.InstallSparseChunks([]SparseChunkInstall{install})
	if err != nil {
		t.Fatal(err)
	}
	if err := firstInstall.Commit(); err != nil {
		t.Fatal(err)
	}
	first := firstInstall.NewRanges()[install.Object]
	if first.Length() != SparseChunkBytes {
		t.Fatalf("resident chunk range is %v", first)
	}
	if got, ok := mf.SparseChunkRange(install.Object); !ok || got != first {
		t.Fatalf("SparseChunkRange=(%v,%t), want %v", got, ok, first)
	}
	for _, page := range install.Runs {
		offset := first.Start + uint64(page.Position)*hostarch.PageSize
		gotPage, gotVersion, ok := mf.LogicalPageVersionAt(offset)
		if !ok || gotPage != page.Page || gotVersion != page.Version {
			t.Fatalf("page %d identity=(%+v,%+v,%t), want (%+v,%+v,true)", page.Position, gotPage, gotVersion, ok, page.Page, page.Version)
		}
	}
	reusedInstall, err := mf.InstallSparseChunks([]SparseChunkInstall{install})
	if err != nil {
		t.Fatal(err)
	}
	if err := reusedInstall.Commit(); err != nil {
		t.Fatal(err)
	}
	if len(reusedInstall.NewRanges()) != 0 {
		t.Fatalf("reused import allocated ranges: %v", reusedInstall.NewRanges())
	}
	if got, _ := mf.SparseChunkRange(install.Object); got != first {
		t.Fatalf("reused object moved from %v to %v", first, got)
	}
}

// Branches restored from one immutable chunk may each use a different subset
// of its pages. A later branch reuses the resident chunk and records the
// identities of the slots only it uses; a slot both use must agree.
func TestInstallSparseChunksReusesResidentObjectForAnotherSubset(t *testing.T) {
	mf := newEmptyRemoteTestMemoryFile(t)
	defer mf.Destroy()
	first := sparseTestInstall(1)
	installation, err := mf.InstallSparseChunks([]SparseChunkInstall{first})
	if err != nil {
		t.Fatal(err)
	}
	if err := installation.Commit(); err != nil {
		t.Fatal(err)
	}
	resident := installation.NewRanges()[first.Object]
	allocator := first.Runs[0].Page.Allocator
	second := first
	second.Runs = []SparseChunkRun{
		first.Runs[1],
		{Position: 9, Pages: 1, Page: LogicalPageID{Allocator: allocator, Sequence: 7*logicalPagesPerChunk + 9}, Version: PageVersionID{Allocator: allocator, Sequence: 40}},
	}
	reused, err := mf.InstallSparseChunks([]SparseChunkInstall{second})
	if err != nil {
		t.Fatalf("a different subset of a resident chunk was refused: %v", err)
	}
	if err := reused.Commit(); err != nil {
		t.Fatal(err)
	}
	if len(reused.NewRanges()) != 0 {
		t.Fatalf("reusing a resident chunk allocated ranges: %v", reused.NewRanges())
	}
	for _, page := range append(append([]SparseChunkRun(nil), first.Runs...), second.Runs[1]) {
		gotPage, gotVersion, ok := mf.LogicalPageVersionAt(resident.Start + uint64(page.Position)*hostarch.PageSize)
		if !ok || gotPage != page.Page || gotVersion != page.Version {
			t.Fatalf("page %d identity=(%+v,%+v,%t), want (%+v,%+v,true)", page.Position, gotPage, gotVersion, ok, page.Page, page.Version)
		}
	}
	conflicting := first
	conflicting.Runs = []SparseChunkRun{first.Runs[0]}
	conflicting.Runs[0].Version.Sequence++
	if refused, err := mf.InstallSparseChunks([]SparseChunkInstall{conflicting}); err == nil {
		_ = refused.Abort()
		t.Fatal("a resident chunk accepted a different version of a page it holds")
	}
}

// A chunk may pack pages of several logical chunks, each at a position of
// its own: a page's identity is recorded where its bytes are.
func TestInstallSparseChunksPlacesPackedPagesByPosition(t *testing.T) {
	mf := newEmptyRemoteTestMemoryFile(t)
	defer mf.Destroy()
	var object SparseChunkObjectID
	object[0] = 5
	var allocator LogicalAllocatorID
	allocator[0] = 1
	install := SparseChunkInstall{
		Object: object, Kind: usage.Anonymous,
		Runs: []SparseChunkRun{
			{Position: 0, Pages: 1, Page: LogicalPageID{Allocator: allocator, Sequence: 7*logicalPagesPerChunk + 200}, Version: PageVersionID{Allocator: allocator, Sequence: 50}},
			{Position: 1, Pages: 1, Page: LogicalPageID{Allocator: allocator, Sequence: 9*logicalPagesPerChunk + 3}, Version: PageVersionID{Allocator: allocator, Sequence: 51}},
		},
	}
	installation, err := mf.InstallSparseChunks([]SparseChunkInstall{install})
	if err != nil {
		t.Fatal(err)
	}
	if err := installation.Commit(); err != nil {
		t.Fatal(err)
	}
	resident := installation.NewRanges()[object]
	for _, page := range install.Runs {
		gotPage, gotVersion, ok := mf.LogicalPageVersionAt(resident.Start + uint64(page.Position)*hostarch.PageSize)
		if !ok || gotPage != page.Page || gotVersion != page.Version {
			t.Fatalf("page %d identity=(%+v,%+v,%t), want (%+v,%+v,true)", page.Position, gotPage, gotVersion, ok, page.Page, page.Version)
		}
	}
}

func TestInstallRemoteBindingsReusesPageVersionChunk(t *testing.T) {
	mf := newEmptyRemoteTestMemoryFile(t)
	defer mf.Destroy()
	var allocator LogicalAllocatorID
	allocator[0] = 3
	bindings := make([]CapturedPageBinding, 2)
	for i := range bindings {
		page := LogicalPageID{Allocator: allocator, Sequence: uint64(40 + i)}
		chunk, slot := page.Chunk()
		bindings[i] = CapturedPageBinding{
			OldOffset: uint64(i) * hostarch.PageSize, StreamOffset: uint64(i) * hostarch.PageSize,
			References: 1, Page: page, Version: PageVersionID{Allocator: allocator, Sequence: uint64(80 + i)},
			Chunk: chunk, Slot: slot,
		}
	}
	first, relocation, loads, err := mf.InstallRemoteBindings(bindings, usage.Anonymous, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(loads) != 1 || loads[0].Target.Length() != 2*hostarch.PageSize {
		t.Fatalf("first load ranges=%+v", loads)
	}
	if loads[0].logicalChunk == nil || len(loads[0].logicalChunk.ranges) != len(bindings) {
		t.Fatalf("first load lost exact logical-chunk membership: %+v", loads)
	}
	firstOffset, ok := relocation.Page(checkpoint.ResourceID{}, 0)
	if !ok {
		t.Fatal("first relocation is missing")
	}
	if err := first.Commit(); err != nil {
		t.Fatal(err)
	}
	second, secondRelocation, loads, err := mf.InstallRemoteBindings(bindings, usage.Anonymous, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(loads) != 0 {
		t.Fatalf("reused version requested reads: %+v", loads)
	}
	if secondOffset, ok := secondRelocation.Page(checkpoint.ResourceID{}, 0); !ok || secondOffset != firstOffset {
		t.Fatalf("reused relocation=(%#x,%t), want %#x", secondOffset, ok, firstOffset)
	}
	if err := second.Commit(); err != nil {
		t.Fatal(err)
	}
	changed := append([]CapturedPageBinding(nil), bindings...)
	changed[0].Version.Sequence++
	third, _, loads, err := mf.InstallRemoteBindings(changed, usage.Anonymous, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(loads) == 0 {
		t.Fatal("changed page version reused stale resident chunk")
	}
	if err := third.Abort(); err != nil {
		t.Fatal(err)
	}
}

// The bindings a target installs for the fork of a family of 2 GiB of base
// pages written once, in the order its source's capture puts them.
func BenchmarkInstallRemoteBindings(b *testing.B) {
	layout, err := sequentialCapturedLayout(newLogicalPageTestMemoryFile(), 1<<19).ChunkOrdered()
	if err != nil {
		b.Fatal(err)
	}
	mf := newEmptyRemoteTestMemoryFile(b)
	defer mf.Destroy()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		installation, _, _, err := mf.InstallRemoteBindings(layout.Bindings, usage.Anonymous, 0)
		if err != nil {
			b.Fatal(err)
		}
		if err := installation.Abort(); err != nil {
			b.Fatal(err)
		}
	}
}

func TestRemoteLoadsPreservePackedStreamOrder(t *testing.T) {
	page := uint64(hostarch.PageSize)
	firstChunk := &logicalChunkLoad{}
	secondChunk := &logicalChunkLoad{}
	thirdChunk := &logicalChunkLoad{}
	loads := []RemoteLoadRange{
		{Target: memmap.FileRange{Start: 30 * page, End: 31 * page}, StreamOffset: 2 * page, logicalChunk: thirdChunk},
		{Target: memmap.FileRange{Start: 50 * page, End: 51 * page}, StreamOffset: 0, logicalChunk: firstChunk},
		{Target: memmap.FileRange{Start: 10 * page, End: 11 * page}, StreamOffset: page, logicalChunk: secondChunk},
		{Target: memmap.FileRange{Start: 31 * page, End: 32 * page}, StreamOffset: 3 * page, logicalChunk: thirdChunk},
	}
	got := orderAndCoalesceRemoteLoads(loads)
	if len(got) != 3 {
		t.Fatalf("ordered loads=%+v, want three ranges", got)
	}
	for i := 1; i < len(got); i++ {
		if got[i-1].StreamOffset+got[i-1].Target.Length() != got[i].StreamOffset {
			t.Fatalf("packed stream is not contiguous: %+v", got)
		}
	}
	if got[0].Target.Start != 50*page || got[1].Target.Start != 10*page {
		t.Fatalf("loads were ordered by destination instead of stream: %+v", got)
	}
	if got[2].Target != (memmap.FileRange{Start: 30 * page, End: 32 * page}) {
		t.Fatalf("adjacent destination and stream ranges were not coalesced: %+v", got)
	}
	if got[0].logicalChunk != firstChunk || got[1].logicalChunk != secondChunk || got[2].logicalChunk != thirdChunk {
		t.Fatalf("logical chunk grouping was not preserved: %+v", got)
	}
}

// Loads in stream order but for their last two are put in stream order.
func TestRemoteLoadsOrderedToTheirEnd(t *testing.T) {
	page := uint64(hostarch.PageSize)
	chunk := &logicalChunkLoad{}
	var loads []RemoteLoadRange
	for i := uint64(0); i < 6; i++ {
		// A page apart in the MemoryFile, so as not to coalesce.
		loads = append(loads, RemoteLoadRange{Target: memmap.FileRange{Start: 2 * i * page, End: (2*i + 1) * page}, StreamOffset: i * page, logicalChunk: chunk})
	}
	loads[4], loads[5] = loads[5], loads[4]
	got := orderAndCoalesceRemoteLoads(loads)
	for i, load := range got {
		if load.StreamOffset != uint64(i)*page {
			t.Fatalf("loads %+v are not in stream order", got)
		}
	}
}

func TestSparseRelocationSplitsDiscontiguousDestination(t *testing.T) {
	resource := checkpoint.ResourceID{Path: "/tmpfs"}
	relocation := NewSparseRelocation()
	if err := relocation.Add(resource, 0, 10*hostarch.PageSize); err != nil {
		t.Fatal(err)
	}
	if err := relocation.Add(resource, hostarch.PageSize, 20*hostarch.PageSize); err != nil {
		t.Fatal(err)
	}
	source := memmap.FileRange{Start: 0, End: 2 * hostarch.PageSize}
	runs, err := relocation.Runs(resource, source)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 2 {
		t.Fatalf("Runs=%v, want two ranges", runs)
	}
	if _, err := relocation.Range(resource, source); err == nil {
		t.Fatal("Range accepted a discontiguous relocation")
	}
}

// Relocated ranges merge where both their offsets continue; a range given
// again must relocate as it did.
func TestSparseRelocationRanges(t *testing.T) {
	page := uint64(hostarch.PageSize)
	resource := checkpoint.ResourceID{Path: "/memory"}
	relocation := NewSparseRelocation()
	for _, add := range []struct{ start, end, target uint64 }{{0, 4, 100}, {4, 8, 104}, {6, 10, 106}, {12, 13, 50}} {
		if err := relocation.AddRange(resource, memmap.FileRange{Start: add.start * page, End: add.end * page}, add.target*page); err != nil {
			t.Fatalf("AddRange(%+v): %v", add, err)
		}
	}
	if err := relocation.Add(resource, 2*page, 102*page); err != nil {
		t.Fatalf("an identical relocation was refused: %v", err)
	}
	if err := relocation.AddRange(resource, memmap.FileRange{Start: 9 * page, End: 11 * page}, 200*page); err == nil {
		t.Fatal("a relocation of a page to another offset was accepted")
	}
	runs, err := relocation.Runs(resource, memmap.FileRange{Start: page, End: 10 * page})
	if err != nil || len(runs) != 1 || runs[0] != (memmap.FileRange{Start: 101 * page, End: 110 * page}) {
		t.Fatalf("Runs=(%v, %v), want [%#x, %#x)", runs, err, 101*page, 110*page)
	}
	if _, err := relocation.Runs(resource, memmap.FileRange{Start: 8 * page, End: 13 * page}); err == nil {
		t.Fatal("Runs relocated a range with pages it does not relocate")
	}
	if got, ok := relocation.Page(resource, 12*page); !ok || got != 50*page {
		t.Fatalf("Page=(%#x, %t), want %#x", got, ok, 50*page)
	}
	if _, ok := relocation.Page(checkpoint.ResourceID{Path: "/other"}, 0); ok {
		t.Fatal("another resource's page was relocated")
	}
}

// An install's runs may repeat pages with their identities and continue each
// other. A unit installed again gives identities to the pages it did not
// hold, and leaves those it did.
func TestInstallSparseChunksMergesRuns(t *testing.T) {
	mf := newEmptyRemoteTestMemoryFile(t)
	defer mf.Destroy()
	var object SparseChunkObjectID
	object[0] = 6
	var allocator LogicalAllocatorID
	allocator[0] = 1
	run := func(position uint8, pages uint16) SparseChunkRun {
		return SparseChunkRun{
			Position: position, Pages: pages,
			Page:    LogicalPageID{Allocator: allocator, Sequence: 7*logicalPagesPerChunk + uint64(position)},
			Version: PageVersionID{Allocator: allocator, Sequence: 60 + uint64(position)},
		}
	}
	install := SparseChunkInstall{Object: object, Kind: usage.Anonymous, Runs: []SparseChunkRun{run(6, 2), run(0, 4), run(2, 4)}}
	installation, err := mf.InstallSparseChunks([]SparseChunkInstall{install})
	if err != nil {
		t.Fatal(err)
	}
	if err := installation.Commit(); err != nil {
		t.Fatal(err)
	}
	resident := installation.NewRanges()[object]
	identity := func(position uint64) (LogicalPageID, PageVersionID) {
		gotPage, gotVersion, ok := mf.LogicalPageVersionAt(resident.Start + position*hostarch.PageSize)
		if !ok {
			t.Fatalf("page %d has no identity", position)
		}
		return gotPage, gotVersion
	}
	for position := uint64(0); position < 8; position++ {
		want := run(uint8(position), 1)
		if gotPage, gotVersion := identity(position); gotPage != want.Page || gotVersion != want.Version {
			t.Fatalf("page %d identity=(%+v,%+v), want (%+v,%+v)", position, gotPage, gotVersion, want.Page, want.Version)
		}
	}
	// A page written since has another version.
	written := memmap.FileRange{Start: resident.Start + hostarch.PageSize, End: resident.Start + 2*hostarch.PageSize}
	mf.mu.Lock()
	mf.renewPageVersionsLocked(written)
	mf.mu.Unlock()
	_, writtenVersion := identity(1)
	again := install
	again.Runs = []SparseChunkRun{run(0, 10)}
	reused, err := mf.InstallSparseChunks([]SparseChunkInstall{again})
	if err != nil {
		t.Fatal(err)
	}
	if err := reused.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, gotVersion := identity(1); gotVersion != writtenVersion {
		t.Fatalf("a page the unit held has version %+v, want %+v", gotVersion, writtenVersion)
	}
	for position := uint64(8); position < 10; position++ {
		want := run(uint8(position), 1)
		if gotPage, gotVersion := identity(position); gotPage != want.Page || gotVersion != want.Version {
			t.Fatalf("page %d identity=(%+v,%+v), want (%+v,%+v)", position, gotPage, gotVersion, want.Page, want.Version)
		}
	}
	conflicting := run(9, 2)
	conflicting.Version.Sequence++
	for _, runs := range [][]SparseChunkRun{{run(0, 4), conflicting, run(10, 1)}, {conflicting}} {
		other := install
		if len(runs) != 1 {
			other.Object[0]++
		}
		other.Runs = runs
		if refused, err := mf.InstallSparseChunks([]SparseChunkInstall{other}); err == nil {
			_ = refused.Abort()
			t.Fatalf("runs %+v giving a page two identities were accepted", runs)
		}
	}
}

func TestSparseReferenceTransactionCommitAndAbort(t *testing.T) {
	mf := newEmptyRemoteTestMemoryFile(t)
	defer mf.Destroy()
	installation, err := mf.InstallSparseChunks([]SparseChunkInstall{sparseTestInstall(1)})
	if err != nil {
		t.Fatal(err)
	}
	if err := installation.Commit(); err != nil {
		t.Fatal(err)
	}
	chunk := installation.NewRanges()[sparseTestInstall(1).Object]
	page := memmap.FileRange{Start: chunk.Start + 3*hostarch.PageSize, End: chunk.Start + 4*hostarch.PageSize}
	if !mf.HasUniqueRef(page) {
		t.Fatal("new sparse chunk does not have exactly its cache reference")
	}

	aborted := NewSparseReferenceTransaction()
	aborted.Add(mf, page, 0)
	aborted.Abort()
	if !mf.HasUniqueRef(page) {
		t.Fatal("aborted reference transaction changed allocator references")
	}

	committed := NewSparseReferenceTransaction()
	committed.Add(mf, page, 0)
	if err := committed.Commit(); err != nil {
		t.Fatal(err)
	}
	if mf.HasUniqueRef(page) {
		t.Fatal("committed reference transaction did not add the graph reference")
	}
	// The releaser would release the unit once the cache holds it alone.
	unhold := holdReleaser(mf)
	mf.DecRef(page)
	if !mf.HasUniqueRef(page) {
		t.Fatal("released graph reference did not leave the cache reference")
	}
	unhold()

	abortedRange, err := mf.Allocate(hostarch.PageSize, AllocOpts{Mode: AllocateAndCommit})
	if err != nil {
		t.Fatal(err)
	}
	abortedAllocation := NewSparseReferenceTransaction()
	abortedAllocation.AddAllocation(mf, abortedRange, 0)
	abortedAllocation.Abort()
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("aborted adopted allocation retained a reference")
			}
		}()
		mf.IncRef(abortedRange, 0)
	}()

	committedRange, err := mf.Allocate(hostarch.PageSize, AllocOpts{Mode: AllocateAndCommit})
	if err != nil {
		t.Fatal(err)
	}
	committedAllocation := NewSparseReferenceTransaction()
	committedAllocation.AddAllocation(mf, committedRange, 0)
	if err := committedAllocation.Commit(); err != nil {
		t.Fatal(err)
	}
	if !mf.HasUniqueRef(committedRange) {
		t.Fatal("committed adopted allocation changed its initial owner reference")
	}
	mf.DecRef(committedRange)
}

func TestReclaimUnusedSparseChunks(t *testing.T) {
	mf := newEmptyRemoteTestMemoryFile(t)
	defer mf.Destroy()
	install := sparseTestInstall(1)
	installation, err := mf.InstallSparseChunks([]SparseChunkInstall{install})
	if err != nil {
		t.Fatal(err)
	}
	if err := installation.Commit(); err != nil {
		t.Fatal(err)
	}
	resident, ok := mf.SparseChunkRange(install.Object)
	if !ok {
		t.Fatal("installed chunk is not resident")
	}
	page := install.Runs[0]
	pageRange := memmap.FileRange{Start: resident.Start + uint64(page.Position)*hostarch.PageSize, End: resident.Start + uint64(page.Position+1)*hostarch.PageSize}
	mf.IncRef(pageRange, 0)
	if got := mf.ReclaimUnusedSparseChunks(); got != 0 {
		t.Fatalf("reclaimed %d chunks while a branch reference remained", got)
	}
	// The releaser would release the unit once its user goes.
	unhold := holdReleaser(mf)
	mf.DecRef(pageRange)
	if got := mf.ReclaimUnusedSparseChunks(); got != 1 {
		t.Fatalf("reclaimed %d chunks, want 1", got)
	}
	unhold()
	if _, ok := mf.SparseChunkRange(install.Object); ok {
		t.Fatal("reclaimed chunk remains in residency map")
	}
	if reclaimed := mf.ReclaimedSparseChunks(); len(reclaimed) != 1 || reclaimed[0] != install.Object {
		t.Fatalf("reclaimed chunks are %x, want only %x", reclaimed, install.Object)
	}
	// A chunk installed again is in use again.
	installation, err = mf.InstallSparseChunks([]SparseChunkInstall{install})
	if err != nil {
		t.Fatal(err)
	}
	if err := installation.Commit(); err != nil {
		t.Fatal(err)
	}
	if reclaimed := mf.ReclaimedSparseChunks(); len(reclaimed) != 0 {
		t.Fatalf("a reinstalled chunk is still reported reclaimed: %x", reclaimed)
	}
}

// A unit made of parts, the halves of a 2 MiB page that an image holds
// apart, reports them with it once it is reclaimed, but not a part that is a
// resident unit too, or that one is made of.
func TestReclaimUnusedSparseChunksReportsParts(t *testing.T) {
	mf := newHugeRemoteTestMemoryFile(t)
	defer mf.Destroy()
	var allocator LogicalAllocatorID
	allocator[0] = 1
	lower := sparseTestInstall(2)
	var unit, upper SparseChunkObjectID
	unit[0], upper[0] = 9, 3
	huge := SparseChunkInstall{
		Object: unit, Kind: usage.Anonymous, Huge: true,
		Runs: []SparseChunkRun{{
			Position: 0, Pages: 2 * logicalPagesPerChunk,
			Page: LogicalPageID{Allocator: allocator, Sequence: 16 * logicalPagesPerChunk}, Version: PageVersionID{Allocator: allocator, Sequence: 64 * logicalPagesPerChunk},
		}},
		Parts: []SparseChunkObjectID{lower.Object, upper},
	}
	install := func() {
		t.Helper()
		installation, err := mf.InstallSparseChunks([]SparseChunkInstall{huge, lower})
		if err != nil {
			t.Fatal(err)
		}
		if err := installation.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	reported := func() []SparseChunkObjectID {
		reclaimed := mf.ReclaimedSparseChunks()
		slices.SortFunc(reclaimed, func(a, b SparseChunkObjectID) int { return bytes.Compare(a[:], b[:]) })
		return reclaimed
	}
	// The releaser would release a unit once its user goes.
	defer holdReleaser(mf)()
	install()
	hugeRange, ok := mf.SparseChunkRange(unit)
	if !ok {
		t.Fatal("the 2 MiB page is not resident")
	}
	// The lower half's own unit goes while the 2 MiB page is used, which is
	// made of it.
	mf.IncRef(hugeRange, 0)
	if got := mf.ReclaimUnusedSparseChunks(); got != 1 {
		t.Fatalf("reclaimed %d units, want the lower half's", got)
	}
	if got := reported(); len(got) != 0 {
		t.Fatalf("reclaimed units report %x while the 2 MiB page made of them is resident", got)
	}
	mf.DecRef(hugeRange)
	if got := mf.ReclaimUnusedSparseChunks(); got != 1 {
		t.Fatalf("reclaimed %d units, want the 2 MiB page's", got)
	}
	if got, want := reported(), []SparseChunkObjectID{lower.Object, upper, unit}; !slices.Equal(got, want) {
		t.Fatalf("reclaimed units report %x, want %x", got, want)
	}
	// Installed again, they are in use again; and the 2 MiB page's unit, gone
	// while the lower half's is resident, reports the upper half only.
	install()
	if got := reported(); len(got) != 0 {
		t.Fatalf("reinstalled units are still reported reclaimed: %x", got)
	}
	lowerRange, ok := mf.SparseChunkRange(lower.Object)
	if !ok {
		t.Fatal("the lower half is not resident")
	}
	mf.IncRef(lowerRange, 0)
	if got := mf.ReclaimUnusedSparseChunks(); got != 1 {
		t.Fatalf("reclaimed %d units, want the 2 MiB page's", got)
	}
	if got, want := reported(), []SparseChunkObjectID{upper, unit}; !slices.Equal(got, want) {
		t.Fatalf("reclaimed units report %x, want %x", got, want)
	}
	mf.DecRef(lowerRange)
	if got := mf.ReclaimUnusedSparseChunks(); got != 1 {
		t.Fatalf("reclaimed %d units, want the lower half's", got)
	}
	if got, want := reported(), []SparseChunkObjectID{lower.Object, upper, unit}; !slices.Equal(got, want) {
		t.Fatalf("reclaimed units report %x, want %x", got, want)
	}
}

// A unit nobody uses is reclaimed though a demand-only loader, which loads
// only what is touched, still holds its pages as not loaded: the loader
// forgets them and finishes.
func TestReclaimUnusedSparseChunksWithDemandLoader(t *testing.T) {
	const pagesPerChunk = SparseChunkBytes / hostarch.PageSize
	source, sourceFR := newRemoteTestMemoryFile(t, pagesPerChunk)
	fillRemoteTestRange(t, source, sourceFR, make([]byte, sourceFR.Length()))
	snapshot, err := NewRemoteSnapshot([]RemoteSnapshotRegion{{ID: 1, File: source, Range: sourceFR}})
	if err != nil {
		t.Fatal(err)
	}
	defer snapshot.Close()
	pages, err := StartAsyncPagesFileLoadWithOpts(NewLoopbackRemoteReader(snapshot, SparseChunkBytes, 1, 2), nil, nil, AsyncPagesFileLoadOpts{DemandOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	mf := newEmptyRemoteTestMemoryFile(t)
	defer mf.Destroy()
	install := sparseTestInstall(1)
	installation, err := mf.InstallSparseChunks([]SparseChunkInstall{install})
	if err != nil {
		t.Fatal(err)
	}
	if err := installation.Commit(); err != nil {
		t.Fatal(err)
	}
	unit, ok := mf.SparseChunkRange(install.Object)
	if !ok {
		t.Fatal("installed chunk is not resident")
	}
	if err := mf.AttachSparseChunkPageLoad(pages, []RemoteLoadRange{{Target: unit, StreamOffset: 0}}, nil, nil); err != nil {
		t.Fatal(err)
	}
	pages.MemoryFilesDone()
	if got := mf.ReclaimUnusedSparseChunks(); got != 1 {
		t.Fatalf("reclaimed %d chunks with a demand loader attached, want 1", got)
	}
	if err := pages.Wait(); err != nil {
		t.Fatal(err)
	}
	if stats := pages.Stats(); !stats.Done || stats.BytesOutstanding != 0 || stats.BytesLoaded != 0 {
		t.Fatalf("loader after its only unit was reclaimed: %+v", stats)
	}
	if mf.IsAsyncLoading() {
		t.Fatal("the file retained a loader with nothing to load")
	}
}

// A resident unit whose pages wait on a loader that has stopped can never be
// read. A later installation of its object installs it afresh, with a range a
// new loader can fill, rather than reusing it.
func TestInstallSparseChunksReplacesAUnitStrandedByAStoppedLoader(t *testing.T) {
	const pagesPerChunk = SparseChunkBytes / hostarch.PageSize
	source, sourceFR := newRemoteTestMemoryFile(t, pagesPerChunk)
	fillRemoteTestRange(t, source, sourceFR, make([]byte, sourceFR.Length()))
	snapshot, err := NewRemoteSnapshot([]RemoteSnapshotRegion{{ID: 1, File: source, Range: sourceFR}})
	if err != nil {
		t.Fatal(err)
	}
	defer snapshot.Close()
	pages, err := StartAsyncPagesFileLoadWithOpts(NewLoopbackRemoteReader(snapshot, SparseChunkBytes, 1, 2), nil, nil, AsyncPagesFileLoadOpts{DemandOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	mf := newEmptyRemoteTestMemoryFile(t)
	defer mf.Destroy()
	install := sparseTestInstall(1)
	installation, err := mf.InstallSparseChunks([]SparseChunkInstall{install})
	if err != nil {
		t.Fatal(err)
	}
	if err := installation.Commit(); err != nil {
		t.Fatal(err)
	}
	unit, ok := mf.SparseChunkRange(install.Object)
	if !ok {
		t.Fatal("installed chunk is not resident")
	}
	if err := mf.AttachSparseChunkPageLoad(pages, []RemoteLoadRange{{Target: unit, StreamOffset: 0}}, nil, nil); err != nil {
		t.Fatal(err)
	}
	pages.MemoryFilesDone()
	// The loader's last owner goes before it read the unit.
	pages.Cancel()
	_ = pages.Wait()
	again, err := mf.InstallSparseChunks([]SparseChunkInstall{install})
	if err != nil {
		t.Fatal(err)
	}
	defer again.Abort()
	fresh, ok := again.NewRanges()[install.Object]
	if !ok {
		t.Fatal("the unit a stopped loader stranded was reused")
	}
	if fresh == unit {
		t.Fatalf("the unit was installed again at its stranded range %v", unit)
	}
	if got, _ := mf.SparseChunkRange(install.Object); got != fresh {
		t.Fatalf("resident range is %v, want the fresh %v", got, fresh)
	}
}

// An installation that reuses a unit whose pages are still loading takes an
// owner reference on their loader for the owners it restores, so the unit
// stays readable after the owner that installed it goes.
func TestInstallSparseChunksKeepsTheLoaderOfAReusedUnit(t *testing.T) {
	const pagesPerChunk = SparseChunkBytes / hostarch.PageSize
	source, sourceFR := newRemoteTestMemoryFile(t, pagesPerChunk)
	fillRemoteTestRange(t, source, sourceFR, make([]byte, sourceFR.Length()))
	snapshot, err := NewRemoteSnapshot([]RemoteSnapshotRegion{{ID: 1, File: source, Range: sourceFR}})
	if err != nil {
		t.Fatal(err)
	}
	defer snapshot.Close()
	pages, err := StartAsyncPagesFileLoadWithOpts(NewLoopbackRemoteReader(snapshot, SparseChunkBytes, 1, 2), nil, nil, AsyncPagesFileLoadOpts{DemandOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	mf := newEmptyRemoteTestMemoryFile(t)
	defer mf.Destroy()
	install := sparseTestInstall(1)
	installation, err := mf.InstallSparseChunks([]SparseChunkInstall{install})
	if err != nil {
		t.Fatal(err)
	}
	if err := installation.Commit(); err != nil {
		t.Fatal(err)
	}
	unit, ok := mf.SparseChunkRange(install.Object)
	if !ok {
		t.Fatal("installed chunk is not resident")
	}
	if err := mf.AttachSparseChunkPageLoad(pages, []RemoteLoadRange{{Target: unit, StreamOffset: 0}}, nil, nil); err != nil {
		t.Fatal(err)
	}
	pages.MemoryFilesDone()
	reuse, err := mf.InstallSparseChunks([]SparseChunkInstall{install})
	if err != nil {
		t.Fatal(err)
	}
	if _, fresh := reuse.NewRanges()[install.Object]; fresh {
		t.Fatal("the loading unit was not reused")
	}
	loads := reuse.TakePageLoads()
	if len(loads) != 1 || loads[0] != pages {
		t.Fatalf("the reuse took loaders %v, want the unit's", loads)
	}
	if err := reuse.Commit(); err != nil {
		t.Fatal(err)
	}
	// The owner that installed the unit goes.
	if err := pages.DecOwner(); err != nil {
		t.Fatal(err)
	}
	page := memmap.FileRange{Start: unit.Start + 3*hostarch.PageSize, End: unit.Start + 4*hostarch.PageSize}
	if _, err := mf.MapInternal(page, hostarch.Read); err != nil {
		t.Fatalf("reading the reused unit after its installer went: %v", err)
	}
	for _, load := range loads {
		if err := load.DecOwner(); err != nil {
			t.Fatal(err)
		}
	}
}

// A unit an installation reuses stays until the installation is committed:
// the owners it restores have yet to take their references.
func TestReclaimUnusedSparseChunksSparesAnInstallationInProgress(t *testing.T) {
	mf := newEmptyRemoteTestMemoryFile(t)
	defer mf.Destroy()
	install := sparseTestInstall(1)
	first, err := mf.InstallSparseChunks([]SparseChunkInstall{install})
	if err != nil {
		t.Fatal(err)
	}
	if err := first.Commit(); err != nil {
		t.Fatal(err)
	}
	second, err := mf.InstallSparseChunks([]SparseChunkInstall{install})
	if err != nil {
		t.Fatal(err)
	}
	if got := mf.ReclaimUnusedSparseChunks(); got != 0 {
		t.Fatalf("reclaimed %d chunks an installation reuses", got)
	}
	if err := second.Commit(); err != nil {
		t.Fatal(err)
	}
	if got := mf.ReclaimUnusedSparseChunks(); got != 1 {
		t.Fatalf("reclaimed %d chunks once the installation committed, want 1", got)
	}
}

// holdReleaser holds mf's releaser, which then releases neither waste nor the
// units the cache holds alone, until the function it returns is called.
func holdReleaser(mf *MemoryFile) func() {
	mf.mu.Lock()
	mf.holdReleaserLocked()
	mf.mu.Unlock()
	return func() {
		mf.mu.Lock()
		mf.unholdReleaserLocked()
		mf.mu.Unlock()
	}
}

// queuedSparseChunks returns the units queued for the releaser.
func queuedSparseChunks(mf *MemoryFile) []SparseChunkObjectID {
	mf.mu.Lock()
	defer mf.mu.Unlock()
	return slices.Clone(mf.sparseUnused)
}

// waitForSparseChunkRelease waits for the releaser to release object's unit,
// at unit: to forget it and drop the cache's references on its pages.
func waitForSparseChunkRelease(t *testing.T, mf *MemoryFile, object SparseChunkObjectID, unit memmap.FileRange) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		mf.mu.Lock()
		_, resident := mf.sparseChunks[object]
		used := false
		// Released pages are gaps of the sets.
		mf.forEachChunk(unit, func(chunk *chunkInfo, chunkFR memmap.FileRange) bool {
			if chunk.isHome() {
				mf.homeRefsLocked(chunkFR, func(_ memmap.FileRange, refs uint64) bool {
					used = used || refs != 0
					return !used
				})
				return !used
			}
			unfree := &mf.unfreeSmall
			if chunk.huge {
				unfree = &mf.unfreeHuge
			}
			unfree.VisitRange(chunkFR, func(seg unfreeIterator) bool {
				used = used || seg.ValuePtr().refs != 0
				return !used
			})
			return !used
		})
		mf.mu.Unlock()
		if !resident && !used {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("unit %x was never released", object[:1])
		}
		time.Sleep(time.Millisecond)
	}
}

// A unit is released once the last of its users' references goes, without a
// reclaim: a program that rewrites its restored memory, each page copied as it
// is written, does not hold it twice until then.
func TestDecRefReleasesAnUnusedSparseChunk(t *testing.T) {
	mf := newEmptyRemoteTestMemoryFile(t)
	defer mf.Destroy()
	install := sparseTestInstall(1)
	installation, err := mf.InstallSparseChunks([]SparseChunkInstall{install})
	if err != nil {
		t.Fatal(err)
	}
	if err := installation.Commit(); err != nil {
		t.Fatal(err)
	}
	unit, ok := mf.SparseChunkRange(install.Object)
	if !ok {
		t.Fatal("installed chunk is not resident")
	}
	page := func(i uint64) memmap.FileRange {
		return memmap.FileRange{Start: unit.Start + i*hostarch.PageSize, End: unit.Start + (i+1)*hostarch.PageSize}
	}
	// Two users, and one of them a loader's, which goes once it has loaded.
	mf.IncRef(page(3), 0)
	mf.IncRef(page(4), 0)
	mf.IncRef(page(4), 0)
	unhold := holdReleaser(mf)
	mf.DecRef(page(4))
	mf.DecRef(page(3))
	if got := queuedSparseChunks(mf); len(got) != 0 {
		t.Fatalf("units %x are queued while one of their pages is used", got)
	}
	mf.DecRef(page(4))
	if got := queuedSparseChunks(mf); len(got) != 1 || got[0] != install.Object {
		t.Fatalf("queued units are %x, want only the unit its last user left", got)
	}
	unhold()
	waitForSparseChunkRelease(t, mf, install.Object, unit)
	if reclaimed := mf.ReclaimedSparseChunks(); len(reclaimed) != 1 || reclaimed[0] != install.Object {
		t.Fatalf("reclaimed chunks are %x, want only %x", reclaimed, install.Object)
	}
	waitForRelease(t, mf)
	if mf.HasWaste() {
		t.Error("the released unit's pages are waste still")
	}
	if got := mf.ReclaimUnusedSparseChunks(); got != 0 {
		t.Errorf("a reclaim found %d units after the releaser released the last", got)
	}
}

// DecRef finds the units of the pages it leaves to the cache, wherever they
// start: a range over several, and a 2 MiB unit from its second half on.
func TestDecRefFindsTheUnitsOfItsPages(t *testing.T) {
	mf := newHugeRemoteTestMemoryFile(t)
	defer mf.Destroy()
	var allocator LogicalAllocatorID
	allocator[0] = 1
	var hugeObject SparseChunkObjectID
	hugeObject[0] = 9
	huge := SparseChunkInstall{
		Object: hugeObject, Kind: usage.Anonymous, Huge: true,
		Runs: []SparseChunkRun{{
			Position: 0, Pages: 2 * logicalPagesPerChunk,
			Page: LogicalPageID{Allocator: allocator, Sequence: 16 * logicalPagesPerChunk}, Version: PageVersionID{Allocator: allocator, Sequence: 64 * logicalPagesPerChunk},
		}},
	}
	installs := []SparseChunkInstall{sparseTestInstall(1), sparseTestInstall(2), huge}
	installation, err := mf.InstallSparseChunks(installs)
	if err != nil {
		t.Fatal(err)
	}
	if err := installation.Commit(); err != nil {
		t.Fatal(err)
	}
	unit := func(object SparseChunkObjectID) memmap.FileRange {
		t.Helper()
		fr, ok := mf.SparseChunkRange(object)
		if !ok {
			t.Fatalf("unit %x is not resident", object[:1])
		}
		return fr
	}
	first, second, hugeRange := unit(installs[0].Object), unit(installs[1].Object), unit(hugeObject)
	defer holdReleaser(mf)()
	// The last page of the 2 MiB unit, alone.
	last := memmap.FileRange{Start: hugeRange.End - hostarch.PageSize, End: hugeRange.End}
	mf.IncRef(hugeRange, 0)
	mf.DecRef(memmap.FileRange{Start: hugeRange.Start, End: last.Start})
	if got := queuedSparseChunks(mf); len(got) != 0 {
		t.Fatalf("units %x are queued while the last page of the 2 MiB unit is used", got)
	}
	mf.DecRef(last)
	if got := queuedSparseChunks(mf); len(got) != 1 || got[0] != hugeObject {
		t.Fatalf("queued units are %x, want the 2 MiB unit", got)
	}
	// Each page of both small units, in one DecRef where they are adjacent.
	for _, fr := range []memmap.FileRange{first, second} {
		mf.IncRef(fr, 0)
	}
	if first.End == second.Start {
		mf.DecRef(memmap.FileRange{Start: first.Start, End: second.End})
	} else {
		mf.DecRef(first)
		mf.DecRef(second)
	}
	got := queuedSparseChunks(mf)
	slices.SortFunc(got, func(a, b SparseChunkObjectID) int { return bytes.Compare(a[:], b[:]) })
	if want := []SparseChunkObjectID{installs[0].Object, installs[1].Object, hugeObject}; !slices.Equal(got, want) {
		t.Fatalf("queued units are %x, want %x", got, want)
	}
}

// A unit whose last user goes while an installation reuses it is left to the
// installation, whose owners may take references yet; if it ends without
// them, the unit is released then.
func TestSparseChunkLeftWhileInstalledIsReleasedAfter(t *testing.T) {
	for _, commit := range []bool{true, false} {
		mf := newEmptyRemoteTestMemoryFile(t)
		install := sparseTestInstall(1)
		first, err := mf.InstallSparseChunks([]SparseChunkInstall{install})
		if err != nil {
			t.Fatal(err)
		}
		if err := first.Commit(); err != nil {
			t.Fatal(err)
		}
		unit, _ := mf.SparseChunkRange(install.Object)
		page := memmap.FileRange{Start: unit.Start, End: unit.Start + hostarch.PageSize}
		mf.IncRef(page, 0)
		second, err := mf.InstallSparseChunks([]SparseChunkInstall{install})
		if err != nil {
			t.Fatal(err)
		}
		unhold := holdReleaser(mf)
		mf.DecRef(page)
		if got := queuedSparseChunks(mf); len(got) != 0 {
			t.Fatalf("units %x are queued while an installation reuses them", got)
		}
		if commit {
			err = second.Commit()
		} else {
			err = second.Abort()
		}
		if err != nil {
			t.Fatal(err)
		}
		if got := queuedSparseChunks(mf); len(got) != 1 || got[0] != install.Object {
			t.Fatalf("commit %t: queued units are %x, want the unit", commit, got)
		}
		unhold()
		waitForSparseChunkRelease(t, mf, install.Object, unit)
		mf.Destroy()
	}
}

// An installation that is aborted releases the units it installed itself,
// once, though their pages were left to the cache while it installed them.
func TestAbortedInstallationReleasesItsUnitsOnce(t *testing.T) {
	mf := newEmptyRemoteTestMemoryFile(t)
	defer mf.Destroy()
	install := sparseTestInstall(1)
	installation, err := mf.InstallSparseChunks([]SparseChunkInstall{install})
	if err != nil {
		t.Fatal(err)
	}
	unit := installation.NewRanges()[install.Object]
	page := memmap.FileRange{Start: unit.Start, End: unit.Start + hostarch.PageSize}
	// A loader's reference, which goes as it finishes.
	mf.IncRef(page, 0)
	mf.DecRef(page)
	if err := installation.Abort(); err != nil {
		t.Fatal(err)
	}
	if _, ok := mf.SparseChunkRange(install.Object); ok {
		t.Fatal("the aborted installation's unit is resident")
	}
	waitForRelease(t, mf)
	// Nothing is left of it to release, and the unit queued, which the
	// releaser skips, was not released twice.
	mf.mu.Lock()
	queued := len(mf.sparseUnused)
	mf.mu.Unlock()
	if queued != 0 {
		t.Errorf("%d units are queued after the releaser ran", queued)
	}
	if got := mf.ReclaimUnusedSparseChunks(); got != 0 {
		t.Errorf("a reclaim found %d units after the installation was aborted", got)
	}
}

// pageAccounting returns the memory that the page at off counts as, and
// whether it is known to be committed.
func pageAccounting(t *testing.T, mf *MemoryFile, off uint64) (usage.MemoryKind, bool) {
	t.Helper()
	mf.mu.Lock()
	defer mf.mu.Unlock()
	kind, _, ok := mf.accountingAtLocked(off)
	if !ok {
		t.Fatalf("page %#x counts as no memory", off)
	}
	if mf.chunksLoad()[off/chunkSize].isHome() {
		committed := false
		mf.visitHomePagesLocked(memmap.FileRange{Start: off, End: off + hostarch.PageSize}, func(_, _ uint64, ps pageState) bool {
			committed = ps.committed()
			return false
		})
		return kind, committed
	}
	seg := mf.memAcct.FindSegment(off)
	return kind, seg.Ok() && seg.ValuePtr().knownCommitted
}

// wantUnitAccounting fails t unless every page of unit is known to be
// committed and counts as kinds has it by its index in the unit, or as page
// cache if kinds has no entry for it.
func wantUnitAccounting(t *testing.T, mf *MemoryFile, when string, unit memmap.FileRange, kinds map[uint64]usage.MemoryKind) {
	t.Helper()
	for i := uint64(0); i < unit.Length()/hostarch.PageSize; i++ {
		want, ok := kinds[i]
		if !ok {
			want = usage.PageCache
		}
		if kind, committed := pageAccounting(t, mf, unit.Start+i*hostarch.PageSize); kind != want || !committed {
			t.Fatalf("%s, page %d of the unit counts as %v (known committed: %t), want %v", when, i, kind, committed, want)
		}
	}
}

// A restored unit's pages count from its installation: as page cache while
// the cache holds them alone, and as the unit's kind while an owner that the
// rehydration restored references them. At their slots in a home as
// elsewhere.
func TestRestoredUnitPagesCountAsTheirUsers(t *testing.T) {
	for _, homes := range []bool{false, true} {
		t.Run(fmt.Sprintf("homes=%t", homes), func(t *testing.T) {
			var mf *MemoryFile
			if homes {
				// Destroyed when the test ends.
				mf = newHomeTestMemoryFile(t, 4)
			} else {
				mf = newEmptyRemoteTestMemoryFile(t)
				defer mf.Destroy()
			}
			install := sparseTestInstall(1)
			installation, err := mf.InstallSparseChunks([]SparseChunkInstall{install})
			if err != nil {
				t.Fatal(err)
			}
			unit, ok := mf.SparseChunkRange(install.Object)
			if !ok {
				t.Fatal("installed chunk is not resident")
			}
			if _, _, inHome := mf.HomeOf(unit.Start); inHome != homes {
				t.Fatalf("the unit at %v is in a home: %t, want %t", unit, inHome, homes)
			}
			mf.mu.Lock()
			known := mf.knownCommittedBytes
			mf.mu.Unlock()
			if known != unit.Length() {
				t.Fatalf("%d bytes are known to be committed after the unit's installation, want %d", known, unit.Length())
			}
			wantUnitAccounting(t, mf, "installed", unit, nil)
			page := func(i uint64) memmap.FileRange {
				return memmap.FileRange{Start: unit.Start + i*hostarch.PageSize, End: unit.Start + (i+1)*hostarch.PageSize}
			}
			transaction := NewSparseReferenceTransaction()
			transaction.Add(mf, page(3), 0)
			transaction.Add(mf, page(4), 0)
			if err := transaction.Commit(); err != nil {
				t.Fatal(err)
			}
			if err := installation.Commit(); err != nil {
				t.Fatal(err)
			}
			restored := map[uint64]usage.MemoryKind{3: usage.Anonymous, 4: usage.Anonymous}
			wantUnitAccounting(t, mf, "restored", unit, restored)
			defer holdReleaser(mf)()
			// A loader's reference, which goes, changes nothing.
			mf.IncRef(page(3), 0)
			mf.DecRef(page(3))
			wantUnitAccounting(t, mf, "loaded", unit, restored)
			// Page 4's owner rewrites it.
			mf.DecRef(page(4))
			wantUnitAccounting(t, mf, "rewritten", unit, map[uint64]usage.MemoryKind{3: usage.Anonymous})
		})
	}
}

// A 2 MiB unit's pages count as their users too: one that its owner rewrote as
// page cache, the others as the unit's kind.
func TestRestored2MiBUnitPagesCountAsTheirUsers(t *testing.T) {
	mf := newHugeRemoteTestMemoryFile(t)
	defer mf.Destroy()
	var allocator LogicalAllocatorID
	allocator[0] = 1
	var object SparseChunkObjectID
	object[0] = 9
	installation, err := mf.InstallSparseChunks([]SparseChunkInstall{{
		Object: object, Kind: usage.Anonymous, Huge: true,
		Runs: []SparseChunkRun{{
			Position: 0, Pages: 2 * logicalPagesPerChunk,
			Page: LogicalPageID{Allocator: allocator, Sequence: 16 * logicalPagesPerChunk}, Version: PageVersionID{Allocator: allocator, Sequence: 64 * logicalPagesPerChunk},
		}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	unit, ok := mf.SparseChunkRange(object)
	if !ok {
		t.Fatal("installed 2 MiB page is not resident")
	}
	wantUnitAccounting(t, mf, "installed", unit, nil)
	transaction := NewSparseReferenceTransaction()
	transaction.Add(mf, unit, 0)
	if err := transaction.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := installation.Commit(); err != nil {
		t.Fatal(err)
	}
	all := make(map[uint64]usage.MemoryKind)
	for i := uint64(0); i < unit.Length()/hostarch.PageSize; i++ {
		all[i] = usage.Anonymous
	}
	wantUnitAccounting(t, mf, "restored", unit, all)
	defer holdReleaser(mf)()
	last := unit.Length()/hostarch.PageSize - 1
	mf.DecRef(memmap.FileRange{Start: unit.End - hostarch.PageSize, End: unit.End})
	delete(all, last)
	wantUnitAccounting(t, mf, "its last page rewritten", unit, all)
}

// An installation leaves a 2 MiB unit in a home uncommitted, for its loader
// to write through the home's huge view, which maps it: committing it would
// make the host hold a 2 MiB page that the unit's process may have discarded
// whole, which the loader then leaves zero.
func TestInstallSparseChunksLeaves2MiBUnitsUncommitted(t *testing.T) {
	mf := newHomeTestMemFDMemoryFile(t, 4)
	var allocator LogicalAllocatorID
	allocator[0] = 1
	var object SparseChunkObjectID
	object[0] = 9
	installation, err := mf.InstallSparseChunks([]SparseChunkInstall{{
		Object: object, Kind: usage.Anonymous, Huge: true,
		Runs: []SparseChunkRun{{
			Position: 0, Pages: 2 * logicalPagesPerChunk,
			Page: LogicalPageID{Allocator: allocator, Sequence: 16 * logicalPagesPerChunk}, Version: PageVersionID{Allocator: allocator, Sequence: 64 * logicalPagesPerChunk},
		}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer installation.Abort()
	unit, ok := mf.SparseChunkRange(object)
	if !ok {
		t.Fatal("installed 2 MiB page is not resident")
	}
	if _, _, home := mf.HomeOf(unit.Start); !home || !mf.IsHugePages(unit) {
		t.Fatalf("the unit %v is not a 2 MiB page in a home", unit)
	}
	if held := dataPages(t, mf, unit); len(held) != 0 {
		t.Fatalf("the host holds pages %v of the installed unit, want none", held)
	}
	view, ok := mf.HugePageMapping(unit)
	if !ok {
		t.Fatalf("the installed unit %v has no huge view", unit)
	}
	// What the loader writes through the view is the unit's.
	page := view.Head().ToSlice()[3*hostarch.PageSize : 4*hostarch.PageSize]
	for i := range page {
		page[i] = 7
	}
	fourth := memmap.FileRange{Start: unit.Start + 3*hostarch.PageSize, End: unit.Start + 4*hostarch.PageSize}
	if !pagesHold(t, mf, fourth, 7) {
		t.Error("a write through the view did not reach the unit")
	}
}

// referenceInstallRemoteBindings is InstallRemoteBindings as it was before it
// read its bindings in place, which TestInstallRemoteBindingsMatchesReference
// holds it to.
func referenceInstallRemoteBindings(f *MemoryFile, bindings []CapturedPageBinding, kind usage.MemoryKind, memCgID uint32) (*SparseChunkInstallation, *SparseRelocation, []RemoteLoadRange, error) {
	type chunkInstance struct {
		id       LogicalChunkID
		instance uint32
	}
	if !f.HugepagesEnabled() {
		bindings = BasePageBindings(bindings)
	}
	orderedBindings := append([]CapturedPageBinding(nil), bindings...)
	sort.Slice(orderedBindings, func(i, j int) bool { return orderedBindings[i].StreamOffset < orderedBindings[j].StreamOffset })
	byChunk := make(map[chunkInstance][]CapturedPageBinding)
	current := make(map[LogicalChunkID]chunkInstance)
	used := make(map[chunkInstance][4]uint64)
	var chunks []chunkInstance
	// As CapturedMemoryLayout.ChunkOrdered numbers them.
	hugeInstance := uint32(1 << 31)
	for _, binding := range orderedBindings {
		chunk, slot := binding.Page.Chunk()
		if binding.ResourceID.Ok() || binding.Chunk != chunk || binding.Slot != slot || binding.References == 0 ||
			(binding.Huge && !ValidHugePageBinding(&binding)) {
			return nil, nil, nil, fmt.Errorf("invalid live sparse binding %+v", binding)
		}
		if binding.Huge {
			key := chunkInstance{id: chunk, instance: hugeInstance}
			hugeInstance++
			chunks = append(chunks, key)
			byChunk[key] = []CapturedPageBinding{binding}
			continue
		}
		key, ok := current[chunk]
		if !ok {
			key = chunkInstance{id: chunk}
			current[chunk] = key
			chunks = append(chunks, key)
		}
		bitmap := used[key]
		if bitmap[slot/64]&(uint64(1)<<(slot%64)) != 0 {
			key.instance++
			current[chunk] = key
			chunks = append(chunks, key)
			bitmap = used[key]
		}
		bitmap[slot/64] |= uint64(1) << (slot % 64)
		used[key] = bitmap
		byChunk[key] = append(byChunk[key], binding)
	}
	installs := make([]SparseChunkInstall, 0, len(chunks))
	objectBindings := make(map[SparseChunkObjectID][]CapturedPageBinding, len(chunks))
	for _, key := range chunks {
		chunk := key.id
		pages := byChunk[key]
		if binding := pages[0]; binding.Huge {
			hash := sha256.New()
			hash.Write([]byte("ttc-live-2mib-page-version-v1\x00"))
			var encoded [8]byte
			hash.Write(binding.Page.Allocator[:])
			binary.BigEndian.PutUint64(encoded[:], binding.Page.Sequence)
			hash.Write(encoded[:])
			hash.Write(binding.Version.Allocator[:])
			binary.BigEndian.PutUint64(encoded[:], binding.Version.Sequence)
			hash.Write(encoded[:])
			install := SparseChunkInstall{Kind: kind, MemCgID: memCgID, Huge: true, Runs: []SparseChunkRun{{
				Position: 0, Pages: uint16(pagesPerHugePage()), Page: binding.Page, Version: binding.Version,
			}}}
			copy(install.Object[:], hash.Sum(nil))
			installs = append(installs, install)
			objectBindings[install.Object] = pages
			continue
		}
		sort.Slice(pages, func(i, j int) bool { return pages[i].Slot < pages[j].Slot })
		hash := sha256.New()
		hash.Write([]byte("ttc-live-page-versions-v1\x00"))
		hash.Write(chunk.Allocator[:])
		var encoded [8]byte
		binary.BigEndian.PutUint64(encoded[:], chunk.Sequence)
		hash.Write(encoded[:])
		install := SparseChunkInstall{Kind: kind, MemCgID: memCgID}
		for i, binding := range pages {
			if i != 0 && pages[i-1].Slot == binding.Slot {
				return nil, nil, nil, fmt.Errorf("live sparse chunk repeats slot %d", binding.Slot)
			}
			hash.Write([]byte{binding.Slot})
			hash.Write(binding.Page.Allocator[:])
			binary.BigEndian.PutUint64(encoded[:], binding.Page.Sequence)
			hash.Write(encoded[:])
			hash.Write(binding.Version.Allocator[:])
			binary.BigEndian.PutUint64(encoded[:], binding.Version.Sequence)
			hash.Write(encoded[:])
			install.Runs = append(install.Runs, SparseChunkRun{Position: binding.Slot, Pages: 1, Page: binding.Page, Version: binding.Version})
		}
		copy(install.Object[:], hash.Sum(nil))
		installs = append(installs, install)
		objectBindings[install.Object] = pages
	}
	transaction, err := f.InstallSparseChunks(installs)
	if err != nil {
		return nil, nil, nil, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = transaction.Abort()
		}
	}()
	relocation := NewSparseRelocation()
	newRanges := transaction.NewRanges()
	var loads []RemoteLoadRange
	for i, install := range installs {
		key := chunks[i]
		chunkLoad := &logicalChunkLoad{id: key.id, instance: key.instance}
		resident, ok := f.SparseChunkRange(install.Object)
		if !ok {
			return nil, nil, nil, fmt.Errorf("installed live chunk %x has no resident range", install.Object)
		}
		_, isNew := newRanges[install.Object]
		for _, binding := range objectBindings[install.Object] {
			// A 2 MiB page's slot is 0.
			target := resident.Start + uint64(binding.Slot)*hostarch.PageSize
			if err := relocation.AddRange(binding.ResourceID, memmap.FileRange{Start: binding.OldOffset, End: binding.OldOffset + binding.Length()}, target); err != nil {
				return nil, nil, nil, err
			}
			if isNew {
				load := RemoteLoadRange{Target: memmap.FileRange{Start: target, End: target + binding.Length()}, StreamOffset: binding.StreamOffset, logicalChunk: chunkLoad}
				loads = append(loads, load)
				chunkLoad.ranges = append(chunkLoad.ranges, load)
			}
		}
	}
	loads = orderAndCoalesceRemoteLoads(loads)
	committed = true
	return transaction, relocation, loads, nil
}

// An invalid page is a run of its own, which InstallSparseChunks reports,
// even after one whose identities it continues.
func TestInstallRemoteBindingsReportsInvalidPagesAlone(t *testing.T) {
	var allocator LogicalAllocatorID
	allocator[0] = 3
	var bindings []CapturedPageBinding
	for i := 0; i < 3; i++ {
		page := LogicalPageID{Allocator: allocator, Sequence: uint64(i)}
		chunk, slot := page.Chunk()
		bindings = append(bindings, CapturedPageBinding{
			OldOffset: uint64(i) * hostarch.PageSize, StreamOffset: uint64(i) * hostarch.PageSize, References: 1,
			Page: page, Version: PageVersionID{Sequence: uint64(i)}, Chunk: chunk, Slot: slot,
		})
	}
	want, got := newEmptyRemoteTestMemoryFile(t), newEmptyRemoteTestMemoryFile(t)
	defer want.Destroy()
	defer got.Destroy()
	_, _, _, wantErr := referenceInstallRemoteBindings(want, bindings, usage.Anonymous, 0)
	if _, _, _, err := got.InstallRemoteBindings(bindings, usage.Anonymous, 0); wantErr == nil || err == nil || err.Error() != wantErr.Error() {
		t.Fatalf("InstallRemoteBindings returned %v, want %v", err, wantErr)
	}
}

// remoteInstallForm is what an install of remote bindings makes, in a form
// to compare whatever offsets its MemoryFile gave its units: its new units,
// where each page relocates to, and its loads, each with its logical
// chunk's.
type remoteInstallForm struct {
	NewUnits map[SparseChunkObjectID]uint64
	// Runs are the identities of each unit of the install.
	Runs        map[SparseChunkObjectID][]SparseChunkRun
	Relocations map[checkpoint.ResourceID]map[uint64]remoteUnitOffset
	Loads       []remoteLoadForm
}

// remoteUnitOffset is an offset of a MemoryFile as the unit that holds it
// and the offset in that unit.
type remoteUnitOffset struct {
	Object SparseChunkObjectID
	Offset uint64
}

type remoteLoadForm struct {
	Target       remoteUnitOffset
	Length       uint64
	StreamOffset uint64
	Chunk        LogicalChunkID
	Instance     uint32
	Ranges       []remoteChunkRangeForm
}

type remoteChunkRangeForm struct {
	Target       remoteUnitOffset
	Length       uint64
	StreamOffset uint64
	// Own is true if the range names the logical chunk it is a range of.
	Own bool
}

func formOfRemoteInstall(f *MemoryFile, resident map[SparseChunkObjectID]bool, installation *SparseChunkInstallation, relocation *SparseRelocation, loads []RemoteLoadRange) remoteInstallForm {
	type unit struct {
		fr     memmap.FileRange
		object SparseChunkObjectID
	}
	var units []unit
	form := remoteInstallForm{NewUnits: make(map[SparseChunkObjectID]uint64), Relocations: make(map[checkpoint.ResourceID]map[uint64]remoteUnitOffset)}
	for object, fr := range installation.NewRanges() {
		form.NewUnits[object] = fr.Length()
		units = append(units, unit{fr, object})
	}
	for object := range resident {
		if fr, ok := f.SparseChunkRange(object); ok {
			if _, ok := form.NewUnits[object]; !ok {
				units = append(units, unit{fr, object})
			}
		}
	}
	sort.Slice(units, func(i, j int) bool { return units[i].fr.Start < units[j].fr.Start })
	form.Runs = make(map[SparseChunkObjectID][]SparseChunkRun)
	f.mu.Lock()
	for _, u := range units {
		form.Runs[u.object] = slices.Clone(f.sparseChunks[u.object].Runs)
	}
	f.mu.Unlock()
	at := func(offset uint64) remoteUnitOffset {
		i := sort.Search(len(units), func(i int) bool { return units[i].fr.End > offset })
		if i == len(units) || units[i].fr.Start > offset {
			return remoteUnitOffset{Offset: offset}
		}
		return remoteUnitOffset{Object: units[i].object, Offset: offset - units[i].fr.Start}
	}
	for resource, set := range relocation.resources {
		pages := make(map[uint64]remoteUnitOffset)
		for seg := set.FirstSegment(); seg.Ok(); seg = seg.NextSegment() {
			for old := seg.Start(); old < seg.End(); old += hostarch.PageSize {
				pages[old] = at(seg.Value() + (old - seg.Start()))
			}
		}
		form.Relocations[resource] = pages
	}
	for _, load := range loads {
		entry := remoteLoadForm{Target: at(load.Target.Start), Length: load.Target.Length(), StreamOffset: load.StreamOffset}
		if chunk := load.logicalChunk; chunk != nil {
			entry.Chunk, entry.Instance = chunk.id, chunk.instance
			for _, r := range chunk.ranges {
				entry.Ranges = append(entry.Ranges, remoteChunkRangeForm{Target: at(r.Target.Start), Length: r.Target.Length(), StreamOffset: r.StreamOffset, Own: r.logicalChunk == chunk})
			}
		}
		form.Loads = append(form.Loads, entry)
	}
	return form
}

// placementFree is err's message without the offsets of the target's
// MemoryFile that one of a conflicting relocation names.
func placementFree(err error) string {
	message := err.Error()
	if i := strings.Index(message, " -> "); i >= 0 && strings.HasPrefix(message, "conflicting sparse page relocation") {
		return message[:i]
	}
	return message
}

// randomRemoteBindings returns the bindings that a capture sends of up to
// 600 pages of few chunks, in versions of their slots, half of which follow
// their pages', a sixteenth of them 2 MiB pages, at offsets of their
// source's MemoryFile mostly in their logical order: in stream order, as a
// source orders them.
func randomRemoteBindings(t *testing.T, rng *rand.Rand, source *MemoryFile, allocators [2]LogicalAllocatorID) []CapturedPageBinding {
	type pageVersion struct {
		page    LogicalPageID
		version PageVersionID
	}
	seen := make(map[pageVersion]bool)
	var bindings []CapturedPageBinding
	for i, n := 0, 1+rng.Intn(600); i < n; i++ {
		pageID := LogicalPageID{Allocator: allocators[rng.Intn(2)], Sequence: uint64(rng.Intn(4 * logicalPagesPerChunk))}
		version := PageVersionID{Allocator: allocators[rng.Intn(2)], Sequence: uint64(rng.Intn(1 << 12))}
		if rng.Intn(2) == 0 {
			// A version that follows its page's, as pages written in turn
			// take them.
			version = PageVersionID{Allocator: allocators[0], Sequence: pageID.Sequence + 3*pagesPerHugePage()}
		}
		huge := rng.Intn(16) == 0
		if huge {
			pageID.Sequence &^= pagesPerHugePage() - 1
			version.Sequence &^= pagesPerHugePage() - 1
		}
		if seen[pageVersion{pageID, version}] {
			continue
		}
		seen[pageVersion{pageID, version}] = true
		chunk, slot := pageID.Chunk()
		bindings = append(bindings, CapturedPageBinding{
			References: 1 + uint64(rng.Intn(3)), Page: pageID, Version: version, Chunk: chunk, Slot: slot, Huge: huge,
		})
	}
	sort.Slice(bindings, func(i, j int) bool {
		left, right := &bindings[i], &bindings[j]
		if c := bytes.Compare(left.Page.Allocator[:], right.Page.Allocator[:]); c != 0 {
			return c < 0
		}
		if left.Page.Sequence != right.Page.Sequence {
			return left.Page.Sequence < right.Page.Sequence
		}
		if c := bytes.Compare(left.Version.Allocator[:], right.Version.Allocator[:]); c != 0 {
			return c < 0
		}
		return left.Version.Sequence < right.Version.Sequence
	})
	var offset uint64
	for i := range bindings {
		if rng.Intn(10) == 0 {
			offset += uint64(rng.Intn(8)) * hostarch.PageSize
		}
		if bindings[i].Huge {
			offset = (offset + hugepage - 1) &^ (hugepage - 1)
		}
		bindings[i].OldOffset = offset
		offset += bindings[i].Length()
	}
	layout := CapturedMemoryLayout{
		Regions:  []RemoteSnapshotRegion{{ID: 1, File: source, Range: memmap.FileRange{Start: 0, End: 1 << 40}}},
		Bindings: bindings,
	}
	ordered, err := layout.ChunkOrdered()
	if err != nil {
		t.Fatal(err)
	}
	return ordered.Bindings
}

// InstallRemoteBindings installs, relocates and loads as it did before it
// read its bindings in place: on random bindings, in stream order and not,
// in a stream in chunk order and not, some of them malformed, and again once
// installed, with or without a few versions changed; into a MemoryFile with
// huge pages and one without.
func TestInstallRemoteBindingsMatchesReference(t *testing.T) {
	for _, huge := range []bool{false, true} {
		t.Run(fmt.Sprintf("huge=%t", huge), func(t *testing.T) {
			var want, got *MemoryFile
			if huge {
				want, got = newHugeRemoteTestMemoryFile(t), newHugeRemoteTestMemoryFile(t)
			} else {
				want, got = newEmptyRemoteTestMemoryFile(t), newEmptyRemoteTestMemoryFile(t)
			}
			defer want.Destroy()
			defer got.Destroy()
			source := newLogicalPageTestMemoryFile()
			var allocators [2]LogicalAllocatorID
			allocators[0][0], allocators[1][0] = 1, 2
			rng := rand.New(rand.NewSource(1))
			const iterations = 160
			var previous []CapturedPageBinding
			failures, reuses := 0, 0
			// The units the installs committed.
			resident := make(map[SparseChunkObjectID]bool)
			for iteration := 0; iteration < iterations; iteration++ {
				var bindings []CapturedPageBinding
				if previous != nil && rng.Intn(3) == 0 {
					// Installed bindings again, which reuse their units
					// unless a version changed.
					reuses++
					bindings = append([]CapturedPageBinding(nil), previous...)
					for k := rng.Intn(3); k > 0; k-- {
						b := &bindings[rng.Intn(len(bindings))]
						if b.Huge {
							b.Version.Sequence += pagesPerHugePage()
						} else {
							b.Version.Sequence++
						}
					}
				} else {
					bindings = randomRemoteBindings(t, rng, source, allocators)
				}
				switch iteration % 5 {
				case 1:
					rng.Shuffle(len(bindings), func(i, j int) { bindings[i], bindings[j] = bindings[j], bindings[i] })
				case 4:
					// A stream not in chunk order.
					rng.Shuffle(len(bindings), func(i, j int) { bindings[i], bindings[j] = bindings[j], bindings[i] })
					var offset uint64
					for i := range bindings {
						bindings[i].StreamOffset = offset
						offset += bindings[i].Length()
					}
				case 2:
					for i := range bindings {
						if rng.Intn(2) == 0 {
							bindings[i].ResourceID.ContainerName = "c"
						}
					}
				case 3:
					// A page bound twice, a stream offset given twice, or a
					// binding without references.
					i, j := rng.Intn(len(bindings)), rng.Intn(len(bindings))
					switch rng.Intn(3) {
					case 0:
						bindings[j].OldOffset = bindings[i].OldOffset
					case 1:
						bindings[j].StreamOffset = bindings[i].StreamOffset
					case 2:
						bindings[j].References = 0
					}
				}
				wantInstallation, wantRelocation, wantLoads, wantErr := referenceInstallRemoteBindings(want, bindings, usage.Anonymous, 0)
				gotInstallation, gotRelocation, gotLoads, err := got.InstallRemoteBindings(bindings, usage.Anonymous, 0)
				if wantErr != nil {
					failures++
					if err == nil || placementFree(err) != placementFree(wantErr) {
						t.Fatalf("iteration %d: InstallRemoteBindings returned %v, want %v", iteration, err, wantErr)
					}
					continue
				}
				if err != nil {
					t.Fatalf("iteration %d: %v", iteration, err)
				}
				if (gotLoads == nil) != (wantLoads == nil) {
					t.Fatalf("iteration %d: loads %v, want %v", iteration, gotLoads, wantLoads)
				}
				wantForm := formOfRemoteInstall(want, resident, wantInstallation, wantRelocation, wantLoads)
				if gotForm := formOfRemoteInstall(got, resident, gotInstallation, gotRelocation, gotLoads); !reflect.DeepEqual(gotForm, wantForm) {
					t.Fatalf("iteration %d: InstallRemoteBindings differs from the reference:\n got %+v\nwant %+v", iteration, gotForm, wantForm)
				}
				if rng.Intn(2) == 0 {
					if err := wantInstallation.Commit(); err != nil {
						t.Fatal(err)
					}
					if err := gotInstallation.Commit(); err != nil {
						t.Fatal(err)
					}
					for object := range wantForm.NewUnits {
						resident[object] = true
					}
					previous = bindings
				} else {
					if err := wantInstallation.Abort(); err != nil {
						t.Fatal(err)
					}
					if err := gotInstallation.Abort(); err != nil {
						t.Fatal(err)
					}
				}
			}
			if failures == 0 || failures == iterations || reuses == 0 {
				t.Fatalf("%d of %d installs failed and %d reused", failures, iterations, reuses)
			}
		})
	}
}
