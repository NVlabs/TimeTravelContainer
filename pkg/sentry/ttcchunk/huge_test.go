// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ttcchunk

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/safemem"
	"gvisor.dev/gvisor/pkg/sentry/checkpoint"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/pgalloc"
	"gvisor.dev/gvisor/pkg/sentry/usage"
	"gvisor.dev/gvisor/pkg/ttcsnapshot"
)

// newHugeMemoryFile returns a MemoryFile, backed by a file, whose huge
// allocations may be 2 MiB pages.
func newHugeMemoryFile(t *testing.T) *pgalloc.MemoryFile {
	t.Helper()
	file, err := os.CreateTemp("", "ttc-chunk-huge-")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(file.Name()); err != nil {
		file.Close()
		t.Fatal(err)
	}
	mf, err := pgalloc.NewMemoryFile(file, pgalloc.MemoryFileOpts{
		DelayedEviction:         pgalloc.DelayedEvictionDisabled,
		DisableIMAWorkAround:    true,
		DisableMemoryAccounting: true,
		ExpectHugepages:         true,
	})
	if err != nil {
		file.Close()
		t.Fatal(err)
	}
	t.Cleanup(mf.Destroy)
	return mf
}

// newHugeHomeMemoryFile returns a MemoryFile, backed by a memfd, whose huge
// allocations may be 2 MiB pages, and which installs units in homes, as the
// Sentry's does under systrap.
func newHugeHomeMemoryFile(t *testing.T) *pgalloc.MemoryFile {
	t.Helper()
	fd, err := unix.MemfdCreate("ttc-chunk-home", 0)
	if err != nil {
		t.Fatalf("memfd_create: %v", err)
	}
	file := os.NewFile(uintptr(fd), "ttc-chunk-home")
	mf, err := pgalloc.NewMemoryFile(file, pgalloc.MemoryFileOpts{
		DelayedEviction:         pgalloc.DelayedEvictionDisabled,
		DisableIMAWorkAround:    true,
		DisableMemoryAccounting: true,
		ExpectHugepages:         true,
		AdviseNoHugepage:        true,
		MaxHomes:                4,
	})
	if err != nil {
		file.Close()
		t.Fatal(err)
	}
	t.Cleanup(mf.Destroy)
	return mf
}

// hugePageContents is what page k of the test's 2 MiB page holds: k+1 in
// each byte, but for page 300, zero.
func hugePageContents() []byte {
	data := make([]byte, hostarch.HugePageSize)
	for k := 0; k < 2*PagesPerChunk; k++ {
		if k != 300 {
			for i := 0; i < hostarch.PageSize; i++ {
				data[k*hostarch.PageSize+i] = byte(k + 1)
			}
		}
	}
	return data
}

// captureHugePage captures fr of mf for dehydration, and returns the capture
// stream: of one 2 MiB page if huge, and of base pages otherwise.
func captureHugePage(t *testing.T, mf *pgalloc.MemoryFile, fr memmap.FileRange, huge bool) []byte {
	t.Helper()
	capture := pgalloc.NewMemoryRangeCapture()
	if err := capture.Record(mf, fr); err != nil {
		t.Fatal(err)
	}
	layout, err := capture.HugePageSnapshotLayout()
	if err != nil {
		t.Fatal(err)
	}
	if huge && (len(layout.Bindings) != 1 || !layout.Bindings[0].Huge) {
		t.Fatalf("the capture binds %+v, want one 2 MiB page", layout.Bindings)
	}
	if !huge && (len(layout.Bindings) != 2*PagesPerChunk || slices.ContainsFunc(layout.Bindings, func(binding pgalloc.CapturedPageBinding) bool { return binding.Huge })) {
		t.Fatalf("the capture binds %d pages, some of them 2 MiB pages, want %d base pages", len(layout.Bindings), 2*PagesPerChunk)
	}
	snapshot, err := pgalloc.NewRemoteSnapshot(layout.Regions)
	if err != nil {
		t.Fatal(err)
	}
	defer snapshot.Close()
	var stream bytes.Buffer
	if err := WriteGraphCapture(&stream, snapshot, layout.Bindings); err != nil {
		t.Fatal(err)
	}
	return stream.Bytes()
}

// A dehydration stores a 2 MiB page whole: its halves, each in a chunk of its
// own, mapped by tables that record the page's identity once. A rehydration's
// manifest names its halves as such, and installs them as one 2 MiB page, read
// from the halves one after the other. A second capture of the page shares
// it, and one of its base pages, once it is split, the pages of its halves.
func TestGraphCaptureStoresA2MiBPageWhole(t *testing.T) {
	source := newHugeMemoryFile(t)
	fr, err := source.Allocate(hostarch.HugePageSize, pgalloc.AllocOpts{Kind: usage.Anonymous, Mode: pgalloc.AllocateAndWritePopulate, Huge: true, LogicalHugePages: true})
	if err != nil {
		t.Fatal(err)
	}
	defer source.DecRef(fr)
	want := hugePageContents()
	dst, err := source.MapInternal(fr, hostarch.Write)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := safemem.CopySeq(dst, safemem.BlockSeqOf(safemem.BlockFromSafeSlice(want))); err != nil || n != uint64(len(want)) {
		t.Fatalf("filling the 2 MiB page: %d bytes, %v", n, err)
	}
	runs := source.LogicalPageRanges(fr)
	if len(runs) != 1 || !runs[0].Huge {
		t.Fatalf("source runs %+v, want one 2 MiB page", runs)
	}

	directory := t.TempDir()
	graph, err := ttcsnapshot.Open(filepath.Join(directory, "graph"))
	if err != nil {
		t.Fatal(err)
	}
	defer graph.Close()
	data, err := ttcsnapshot.OpenLocalDataStore(filepath.Join(directory, "objects"))
	if err != nil {
		t.Fatal(err)
	}
	defer data.Close()
	origin, err := graph.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	basePages := []uint64(nil)
	result, err := ImportGraphCaptureReporting(bytes.NewReader(captureHugePage(t, source, fr, true)), graph, data, origin, "first/memory", ttcsnapshot.MemoryReuse{}, func(pages uint64) {
		basePages = append(basePages, pages)
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Roots) != 1 {
		t.Fatalf("import %+v, want one root", result)
	}
	if len(basePages) != 1 || basePages[0] != 0 {
		t.Fatalf("the import of a 2 MiB page reported %v base pages, want 0 once", basePages)
	}
	entries, err := graph.MemoryPageEntries(result.Roots[0].Root)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2*PagesPerChunk {
		t.Fatalf("the image maps %d pages, want %d", len(entries), 2*PagesPerChunk)
	}
	var halves [2]ttcsnapshot.ObjectID
	for k, entry := range entries {
		half := k / PagesPerChunk
		if k%PagesPerChunk == 0 {
			halves[half] = entry.Location.Chunk
		}
		if !entry.Huge || !entry.Location.Huge || entry.Location.Chunk != halves[half] || int(entry.Location.Page) != k%PagesPerChunk ||
			entry.Identity.LogicalSequence != runs[0].First.Sequence+uint64(k) || entry.Identity.VersionSequence != runs[0].FirstVersion.Sequence+uint64(k) {
			t.Fatalf("page %d of the image is %+v", k, entry)
		}
	}
	if halves[0] == halves[1] {
		t.Fatal("the halves of the 2 MiB page share a chunk")
	}

	// Restore installs it whole.
	built, err := BuildGraphManifest(graph, result.Roots)
	if err != nil {
		t.Fatal(err)
	}
	if len(built.Manifest.Runs) != 2 || !built.Manifest.Runs[0].Huge || !built.Manifest.Runs[1].Huge {
		t.Fatalf("the image's manifest runs %+v, want the two halves of a 2 MiB page", built.Manifest.Runs)
	}
	encoded, err := EncodeManifest(built.Manifest)
	if err != nil {
		t.Fatal(err)
	}
	if decoded, err := DecodeManifest(encoded); err != nil || len(decoded.Runs) != 2 || !decoded.Runs[0].Huge || !decoded.Runs[1].Huge {
		t.Fatalf("the manifest decodes as %+v (%v)", decoded, err)
	}
	target := newHugeMemoryFile(t)
	installation, err := InstallManifestSet(map[checkpoint.ResourceID]*pgalloc.MemoryFile{{}: target}, built.Manifest, usage.Anonymous, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer installation.Abort()
	relocated, err := installation.Relocation.Range(checkpoint.ResourceID{}, fr)
	if err != nil {
		t.Fatal(err)
	}
	if !target.IsHugePages(relocated) {
		t.Fatalf("the 2 MiB page is installed at %v, not as one", relocated)
	}
	if got := target.LogicalPageRanges(relocated); len(got) != 1 || got[0].First != runs[0].First || got[0].FirstVersion != runs[0].FirstVersion {
		t.Fatalf("the installed page has runs %+v, want %+v", got, runs)
	}
	if len(installation.Chunks) != 2 || installation.Chunks[0].Target.Start != relocated.Start || installation.Chunks[1].Target.End != relocated.End ||
		installation.Chunks[1].StreamOffset != installation.Chunks[0].StreamOffset+pgalloc.SparseChunkBytes {
		t.Fatalf("the installed page is read from %+v, want its halves one after the other", installation.Chunks)
	}
	reader, err := NewGraphChunkReader(data, built.Chunks, installation.Chunks, false)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	got := make([]byte, hostarch.HugePageSize)
	if n, err := reader.ReadAt(got, 0); (err != nil && err != io.EOF) || n != len(got) {
		t.Fatalf("reading the 2 MiB page: %d bytes, %v", n, err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("the stored 2 MiB page differs from the captured one")
	}
	// Once nothing uses it, the page's unit is reclaimed, and reported by
	// the chunks of its halves, which an image may then let go of.
	if err := installation.Commit(); err != nil {
		t.Fatal(err)
	}
	if reclaimed := target.ReclaimUnusedSparseChunks(); reclaimed != 1 {
		t.Fatalf("reclaimed %d units, want the 2 MiB page's", reclaimed)
	}
	reported := make(map[ttcsnapshot.ObjectID]bool)
	for _, object := range target.ReclaimedSparseChunks() {
		if chunk, err := GraphChunkObject(ID(object)); err == nil {
			reported[chunk] = true
		}
	}
	if len(reported) != 2 || !reported[halves[0]] || !reported[halves[1]] {
		t.Fatalf("the reclaimed 2 MiB page reports chunks %v, want its halves %v", reported, halves)
	}

	// A second capture of the same page shares both halves.
	second, err := graph.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	before := graph.Stats().Objects
	again, err := ImportGraphCapture(bytes.NewReader(captureHugePage(t, source, fr, true)), graph, data, second, "second/memory")
	if err != nil {
		t.Fatal(err)
	}
	if created := graph.Stats().Objects - before; created > 6 {
		t.Fatalf("a second capture of the 2 MiB page created %d objects, want the nodes above its tables only", created)
	}
	againEntries, err := graph.MemoryPageEntries(again.Roots[0].Root)
	if err != nil {
		t.Fatal(err)
	}
	if againEntries[0].Location.Chunk != halves[0] || againEntries[PagesPerChunk].Location.Chunk != halves[1] {
		t.Fatal("a second capture of the 2 MiB page stored it again")
	}

	// Once part of it is freed, the page splits into its base pages, which
	// keep its identities: a capture of them shares the pages of its halves,
	// as base pages, which a rehydration installs so.
	source.SplitPartlyCoveredHugePages(memmap.FileRange{Start: fr.Start, End: fr.Start + hostarch.PageSize})
	third, err := graph.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	before = graph.Stats().Objects
	split, err := ImportGraphCapture(bytes.NewReader(captureHugePage(t, source, fr, false)), graph, data, third, "third/memory")
	if err != nil {
		t.Fatalf("capturing the base pages of a split 2 MiB page: %v", err)
	}
	splitEntries, err := graph.MemoryPageEntries(split.Roots[0].Root)
	if err != nil {
		t.Fatal(err)
	}
	if len(splitEntries) != 2*PagesPerChunk {
		t.Fatalf("the split page's image maps %d pages, want %d", len(splitEntries), 2*PagesPerChunk)
	}
	for k, entry := range splitEntries {
		if entry.Huge || entry.Location != (ttcsnapshot.MemoryPageLocation{Chunk: halves[k/PagesPerChunk], Page: uint8(k % PagesPerChunk)}) || entry.Identity != entries[k].Identity {
			t.Fatalf("page %d of the split page's image is %+v", k, entry)
		}
	}
	if created := graph.Stats().Objects - before; created > 2+6 {
		t.Fatalf("a capture of the split page created %d objects, want its tables and the nodes above them only", created)
	}
	builtSplit, err := BuildGraphManifest(graph, split.Roots)
	if err != nil {
		t.Fatal(err)
	}
	for _, run := range builtSplit.Manifest.Runs {
		if run.Huge {
			t.Fatalf("the split page's manifest has run %+v of a half of a 2 MiB page", run)
		}
	}
	splitTarget := newHugeMemoryFile(t)
	splitInstallation, err := InstallManifestSet(map[checkpoint.ResourceID]*pgalloc.MemoryFile{{}: splitTarget}, builtSplit.Manifest, usage.Anonymous, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer splitInstallation.Abort()
	splitReader, err := NewGraphChunkReader(data, builtSplit.Chunks, splitInstallation.Chunks, false)
	if err != nil {
		t.Fatal(err)
	}
	defer splitReader.Close()
	if len(splitInstallation.Chunks) != 2 {
		t.Fatalf("the split page is read from %+v, want its halves", splitInstallation.Chunks)
	}
	for _, chunk := range splitInstallation.Chunks {
		half := slices.Index(halves[:], builtSplit.Chunks[chunk.Object])
		if half < 0 {
			t.Fatalf("the split page is read from chunk %s, none of its halves", builtSplit.Chunks[chunk.Object])
		}
		got := make([]byte, SparseHalfBytes)
		if n, err := splitReader.ReadAt(got, int64(chunk.StreamOffset)); (err != nil && err != io.EOF) || n != len(got) {
			t.Fatalf("reading half %d of the split page: %d bytes, %v", half, n, err)
		}
		if !bytes.Equal(got, want[half*SparseHalfBytes:(half+1)*SparseHalfBytes]) {
			t.Fatalf("half %d of the split page differs from the captured one", half)
		}
	}
}

// hugeManifestRuns returns the runs of the halves of a 2 MiB page at offset
// old, of identity page and version, in objects lower and upper.
func hugeManifestRuns(old uint64, page pgalloc.LogicalPageID, version pgalloc.PageVersionID, lower, upper ID) []ManifestRun {
	runs := make([]ManifestRun, 2)
	for half := range runs {
		first := page
		first.Sequence += uint64(half) * PagesPerChunk
		firstVersion := version
		firstVersion.Sequence += uint64(half) * PagesPerChunk
		logical, slot := first.Chunk()
		runs[half] = ManifestRun{
			OldOffset: old + uint64(half)*SparseHalfBytes, References: 1, FirstPage: first, FirstVersion: firstVersion,
			Logical: logical, FirstSlot: slot, Pages: PagesPerChunk, Object: lower, Huge: true,
		}
	}
	runs[1].Object = upper
	return runs
}

// A manifest with halves of 2 MiB pages is of version 3, which says which runs
// they are; it lists them together, or is refused. One without is of the
// version it was.
func TestManifestOf2MiBPages(t *testing.T) {
	allocator := testAllocator(7)
	page := pgalloc.LogicalPageID{Allocator: allocator, Sequence: 4 * 2 * PagesPerChunk}
	version := pgalloc.PageVersionID{Allocator: allocator, Sequence: 9 * 2 * PagesPerChunk}
	var lower, upper ID
	lower[0], upper[0] = 1, 2
	runs := hugeManifestRuns(6*hostarch.HugePageSize, page, version, lower, upper)
	encoded, err := EncodeManifest(Manifest{Runs: runs})
	if err != nil {
		t.Fatal(err)
	}
	if got := binary.LittleEndian.Uint32(encoded[len(manifestMagic):]); got != manifestVersion {
		t.Fatalf("a manifest of a 2 MiB page encodes as version %d, want %d", got, manifestVersion)
	}
	decoded, err := DecodeManifest(encoded)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(decoded.Runs, runs) {
		t.Fatalf("decoded runs %+v, want %+v", decoded.Runs, runs)
	}
	for name, bad := range map[string][]ManifestRun{
		"a lone lower half":    runs[:1],
		"a lone upper half":    runs[1:],
		"halves apart":         {runs[0], {OldOffset: 0, References: 1, FirstPage: pgalloc.LogicalPageID{Allocator: allocator, Sequence: 3}, FirstVersion: version, Logical: pgalloc.LogicalChunkID{Allocator: allocator}, FirstSlot: 3, Pages: 1, Object: lower}, runs[1]},
		"halves of one object": hugeManifestRuns(6*hostarch.HugePageSize, page, version, lower, lower),
		"an unaligned page":    hugeManifestRuns(6*hostarch.HugePageSize+SparseHalfBytes, page, version, lower, upper),
	} {
		if _, err := EncodeManifest(Manifest{Runs: bad}); err == nil {
			t.Errorf("%s was encoded", name)
		}
	}
	flags := len(encoded) - 1
	unknown := bytes.Clone(encoded)
	unknown[flags] |= 0x80
	if _, err := DecodeManifest(unknown); err == nil {
		t.Error("a run with unknown flags was decoded")
	}
	// Without 2 MiB pages, a manifest is of the version it was.
	plain := runs[0]
	plain.Huge, plain.Pages = false, 3
	if encoded, err := EncodeManifest(Manifest{Runs: []ManifestRun{plain}}); err != nil || binary.LittleEndian.Uint32(encoded[len(manifestMagic):]) != manifestVersionSlotted {
		t.Fatalf("a manifest of base pages encodes as %v, want version %d", err, manifestVersionSlotted)
	}
}

// wholePageBindings returns the bindings of a capture of units resident units
// of 2 MiB, visited in a random order, as a capture visits them: of 2 MiB
// pages, and of the base pages of pairs of logical chunks, a quarter of whose
// slots are empty and some of whose pages are bound in two versions. The
// pages are bound at ascending offsets, and the capture stream holds them in
// order.
func wholePageBindings(units int, seed int64) []pgalloc.CapturedPageBinding {
	random := rand.New(rand.NewSource(seed))
	var bindings []pgalloc.CapturedPageBinding
	old, offset := uint64(0), uint64(0)
	for _, unit := range random.Perm(units) {
		page := pgalloc.LogicalPageID{Allocator: testAllocator(1), Sequence: uint64(unit) * 2 * PagesPerChunk}
		version := pgalloc.PageVersionID{Allocator: testAllocator(200), Sequence: uint64(unit) * 8 * PagesPerChunk}
		if unit%3 != 0 {
			chunk, slot := page.Chunk()
			old = (old + hostarch.HugePageSize - 1) &^ (hostarch.HugePageSize - 1)
			bindings = append(bindings, pgalloc.CapturedPageBinding{OldOffset: old, StreamOffset: offset, References: 1 + uint64(unit%2), Page: page, Version: version, Chunk: chunk, Slot: slot, Huge: true})
			old += hostarch.HugePageSize
			offset += hostarch.HugePageSize
			continue
		}
		for k := uint64(0); k < 2*PagesPerChunk; k++ {
			if random.Intn(4) == 0 {
				continue
			}
			versions := 1
			if random.Intn(16) == 0 {
				versions = 2
			}
			base := page
			base.Sequence += k
			chunk, slot := base.Chunk()
			for v := range uint64(versions) {
				bindings = append(bindings, pgalloc.CapturedPageBinding{
					OldOffset: old, StreamOffset: offset, References: 1, Page: base,
					Version: pgalloc.PageVersionID{Allocator: version.Allocator, Sequence: version.Sequence + v*2*PagesPerChunk + k},
					Chunk:   chunk, Slot: slot,
				})
				old += hostarch.PageSize
				offset += hostarch.PageSize
			}
		}
	}
	return bindings
}

// wholePageSnapshot returns a snapshot of a MemoryFile's pages, every third
// zero and the others of bytes their own, whose capture stream holds pages
// pages.
func wholePageSnapshot(t *testing.T, pages int) *pgalloc.RemoteSnapshot {
	t.Helper()
	mf := newHugeMemoryFile(t)
	fr, err := mf.Allocate(uint64(pages)*hostarch.PageSize, pgalloc.AllocOpts{Kind: usage.Anonymous, Mode: pgalloc.AllocateAndWritePopulate})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { mf.DecRef(fr) })
	contents := make([]byte, pages*hostarch.PageSize)
	for i := range pages {
		if i%3 != 1 {
			copy(contents[i*hostarch.PageSize:], testPageContent(uint64(i)))
		}
	}
	dst, err := mf.MapInternal(fr, hostarch.Write)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := safemem.CopySeq(dst, safemem.BlockSeqOf(safemem.BlockFromSafeSlice(contents))); err != nil || n != uint64(len(contents)) {
		t.Fatalf("filling the capture's pages: %d bytes, %v", n, err)
	}
	snapshot, err := pgalloc.NewRemoteSnapshot([]pgalloc.RemoteSnapshotRegion{{ID: 1, File: mf, Range: fr}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { snapshot.Close() })
	return snapshot
}

// readCaptureObject returns object group of a capture of bindings, of the
// pages need sets, or all of them if it is nil, as it is written.
func readCaptureObject(t *testing.T, snapshot *pgalloc.RemoteSnapshot, bindings []pgalloc.CapturedPageBinding, group *graphCaptureGroup, need *[slotBitmapBytes]byte) []byte {
	t.Helper()
	object, err := readGraphCaptureGroup(snapshot, bindings, group, need, new(captureRoom))
	if err != nil {
		t.Fatal(err)
	}
	var written bytes.Buffer
	if err := object.writeTo(&written); err != nil {
		t.Fatal(err)
	}
	return written.Bytes()
}

// A capture plans its 2 MiB pages whole, from their bindings, unless it must
// plan them as base pages, one binding each: the plan is the same, of the
// same objects, read alike whichever of their pages the daemon lacks, and the
// capture's stream is too.
func TestPlanGraphCaptureOf2MiBPagesWhole(t *testing.T) {
	const units = 18
	// A unit of base pages may hold twice as many, in two versions.
	snapshot := wholePageSnapshot(t, (2*units+1)*2*PagesPerChunk)
	for _, test := range []struct {
		name string
		// whole is true if the capture's 2 MiB pages are planned whole.
		whole  bool
		change func(random *rand.Rand, bindings []pgalloc.CapturedPageBinding) []pgalloc.CapturedPageBinding
	}{
		{name: "in order", whole: true},
		{name: "of several files", whole: true, change: func(random *rand.Rand, bindings []pgalloc.CapturedPageBinding) []pgalloc.CapturedPageBinding {
			for i := range bindings {
				bindings[i].ResourceID = checkpoint.ResourceID{ContainerName: "c", Path: fmt.Sprintf("memory-%03d", i/40)}
			}
			return bindings
		}},
		{name: "out of order", change: func(random *rand.Rand, bindings []pgalloc.CapturedPageBinding) []pgalloc.CapturedPageBinding {
			random.Shuffle(len(bindings), func(i, j int) { bindings[i], bindings[j] = bindings[j], bindings[i] })
			return bindings
		}},
		{name: "sharing a half", change: func(random *rand.Rand, bindings []pgalloc.CapturedPageBinding) []pgalloc.CapturedPageBinding {
			// Another version of a page of a 2 MiB page, bound last.
			last := bindings[len(bindings)-1]
			for {
				if whole := bindings[random.Intn(len(bindings))]; whole.Huge {
					page := whole.BasePage(uint64(random.Intn(2 * PagesPerChunk)))
					page.Version.Sequence += 4 * PagesPerChunk
					page.OldOffset, page.StreamOffset = last.OldOffset+last.Length(), last.StreamOffset+last.Length()
					return append(bindings, page)
				}
			}
		}},
		{name: "unaligned", change: func(random *rand.Rand, bindings []pgalloc.CapturedPageBinding) []pgalloc.CapturedPageBinding {
			for {
				if i := random.Intn(len(bindings)); bindings[i].Huge {
					bindings[i].Page.Sequence += 4 * 2 * PagesPerChunk * units
					bindings[i].Page.Sequence += PagesPerChunk
					return bindings
				}
			}
		}},
		{name: "invalid", change: func(random *rand.Rand, bindings []pgalloc.CapturedPageBinding) []pgalloc.CapturedPageBinding {
			bindings[random.Intn(len(bindings))].References = 0
			return bindings
		}},
	} {
		for seed := int64(0); seed < 4; seed++ {
			random := rand.New(rand.NewSource(seed))
			bindings := wholePageBindings(units, seed)
			if test.change != nil {
				bindings = test.change(random, bindings)
			}
			groups, manifest, read, err := planGraphCapture(bindings)
			expanded, huge := expandHugeBindings(bindings)
			wantGroups, wantManifest, wantErr := planCapturePages(expanded, huge, false)
			if err != nil || wantErr != nil {
				if err == nil || wantErr == nil || err.Error() != wantErr.Error() {
					t.Fatalf("%s, seed %d: the plan failed with %v, the plan of base pages with %v", test.name, seed, err, wantErr)
				}
				continue
			}
			if whole := len(read) == len(bindings); whole != test.whole {
				t.Fatalf("%s, seed %d: the capture's 2 MiB pages are planned whole: %t, want %t", test.name, seed, whole, test.whole)
			}
			if !reflect.DeepEqual(manifest, wantManifest) {
				t.Fatalf("%s, seed %d: the manifest differs from the plan of base pages'", test.name, seed)
			}
			if len(groups) != len(wantGroups) {
				t.Fatalf("%s, seed %d: %d objects, the plan of base pages %d", test.name, seed, len(groups), len(wantGroups))
			}
			for i := range groups {
				group, want := &groups[i], &wantGroups[i]
				if group.id != want.id || group.logical != want.logical || group.used != want.used || group.huge != want.huge || group.version != want.version {
					t.Fatalf("%s, seed %d: object %d differs from the plan of base pages'", test.name, seed, i)
				}
				var need *[slotBitmapBytes]byte
				if i%2 == 1 {
					need = new([slotBitmapBytes]byte)
					for slot := range PagesPerChunk {
						if random.Intn(3) != 0 {
							setBit(need, uint8(slot))
						}
					}
				}
				if !bytes.Equal(readCaptureObject(t, snapshot, read, group, need), readCaptureObject(t, snapshot, expanded, want, need)) {
					t.Fatalf("%s, seed %d: object %d is read unlike the plan of base pages'", test.name, seed, i)
				}
			}
			// An unaligned 2 MiB page's manifest is refused, whatever the plan.
			var stream, wantStream bytes.Buffer
			err = WriteGraphCapture(&stream, snapshot, bindings)
			wantErr = writeGraphCaptureHeader(&wantStream, graphCaptureMagic, wantManifest, len(wantGroups))
			if wantErr == nil {
				wantErr = writeGraphCaptureObjects(&wantStream, snapshot, expanded, wantGroups, nil)
			}
			if (err == nil) != (wantErr == nil) || (err != nil && err.Error() != wantErr.Error()) {
				t.Fatalf("%s, seed %d: the capture failed with %v, the plan of base pages' with %v", test.name, seed, err, wantErr)
			}
			if !bytes.Equal(stream.Bytes(), wantStream.Bytes()) {
				t.Fatalf("%s, seed %d: the capture stream differs from the plan of base pages'", test.name, seed)
			}
		}
	}
}

// hugeManifestGraph commits to a new graph the tables of tree, by the index
// of its first page: a 2 MiB page's half (its first page's identity, Huge)
// or base pages, each in the chunk of its Location.Chunk.Snapshot (a number
// among chunks), which it returns in place. It returns the graph and the
// roots of tree's memory trees, by name.
func hugeManifestGraph(t testing.TB, tree map[string][]ttcsnapshot.NewMemoryTable, chunks int) (*ttcsnapshot.Store, map[string]ttcsnapshot.ObjectID) {
	t.Helper()
	graph, err := ttcsnapshot.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { graph.Close() })
	origin, err := graph.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	ids, err := graph.ReserveObjects(origin, slices.Repeat([]ttcsnapshot.ObjectKind{ttcsnapshot.ObjectKindMemoryChunk}, chunks))
	if err != nil {
		t.Fatal(err)
	}
	var tables []ttcsnapshot.NewMemoryTable
	for name, list := range tree {
		for _, table := range list {
			table.Root = name
			if table.Half != nil {
				half := *table.Half
				half.Location.Chunk = ids[half.Location.Chunk.Snapshot]
				table.Half = &half
			}
			table.Entries = slices.Clone(table.Entries)
			for i := range table.Entries {
				table.Entries[i].Location.Chunk = ids[table.Entries[i].Location.Chunk.Snapshot]
			}
			tables = append(tables, table)
		}
	}
	if err := graph.CommitMemoryTables(origin, tables, ids); err != nil {
		t.Fatal(err)
	}
	roots := make(map[string]ttcsnapshot.ObjectID)
	for name := range tree {
		root, ok := graph.Root(name)
		if !ok {
			t.Fatalf("no root %s", name)
		}
		roots[name] = root
	}
	return graph, roots
}

// hugeManifestPage is the identity of the page of logical sequence sequence:
// a 2 MiB page's pages keep the halves their logical pages are in.
func hugeManifestPage(sequence uint64) ttcsnapshot.MemoryPageIdentity {
	return ttcsnapshot.MemoryPageIdentity{LogicalAllocator: [16]byte{1}, LogicalSequence: sequence, VersionAllocator: [16]byte{2}, VersionSequence: 1<<20 + sequence, References: 1}
}

// hugeManifestHalf is the table, at index, of the half of a 2 MiB page whose
// first page has logical sequence first, in chunk number chunk.
func hugeManifestHalf(index, first uint64, chunk int) ttcsnapshot.NewMemoryTable {
	return ttcsnapshot.NewMemoryTable{Index: index, Half: &ttcsnapshot.MemoryTableEntry{
		Location: ttcsnapshot.MemoryPageLocation{Chunk: ttcsnapshot.ObjectID{Snapshot: ttcsnapshot.SnapshotID(chunk)}, Huge: true},
		Identity: hugeManifestPage(first), Huge: true,
	}}
}

// hugeManifestBase is the table, at index, of base pages of logical
// sequences first + each of slots, at their slots, in chunk number chunk from
// its page page.
func hugeManifestBase(index, first uint64, chunk int, page uint8, slots ...uint8) ttcsnapshot.NewMemoryTable {
	table := ttcsnapshot.NewMemoryTable{Index: index}
	for i, slot := range slots {
		table.Entries = append(table.Entries, ttcsnapshot.MemoryTableEntry{
			Slot:     slot,
			Location: ttcsnapshot.MemoryPageLocation{Chunk: ttcsnapshot.ObjectID{Snapshot: ttcsnapshot.SnapshotID(chunk)}, Page: page + uint8(i)},
			Identity: hugeManifestPage(first + uint64(slot)),
		})
	}
	return table
}

// A rehydration's manifest has the runs CompactBindings makes of the pages
// its roots map, though a half of a 2 MiB page is enumerated at once: each
// half is a run of its own, and the base pages about it, in chunks of their
// own or in a half's, as a 2 MiB page's that was split, run as they did.
func TestBuildGraphManifestOfHalvesAndBasePages(t *testing.T) {
	tree := map[string][]ttcsnapshot.NewMemoryTable{
		"a/memory": {
			// A 2 MiB page, then base pages of a 2 MiB page split from the
			// chunk of its second half, and base pages of a chunk of their
			// own, two runs of it.
			hugeManifestHalf(0, 0, 0),
			hugeManifestHalf(256, 256, 1),
			hugeManifestBase(512, 256, 1, 0, 0, 1, 2, 3),
			hugeManifestBase(768, 4096, 2, 0, 0, 1, 2, 7, 8),
			// Another 2 MiB page.
			hugeManifestHalf(1024, 1536, 3),
			hugeManifestHalf(1280, 1792, 4),
		},
		"b/memory": {
			hugeManifestBase(0, 8192, 5, 10, 250, 251),
			hugeManifestHalf(512, 2048, 6),
			hugeManifestHalf(768, 2304, 7),
		},
	}
	graph, named := hugeManifestGraph(t, tree, 8)
	roots := []GraphMemoryRoot{
		{ResourceID: checkpoint.ResourceID{Path: "/a"}, Name: "a/memory", Root: named["a/memory"]},
		{ResourceID: checkpoint.ResourceID{Path: "/b"}, Name: "b/memory", Root: named["b/memory"]},
	}
	want := compactedGraphManifest(t, graph, roots)
	halves := 0
	for _, run := range want.Runs {
		if run.Huge {
			halves++
		}
	}
	if halves != 6 || len(want.Runs) != 10 {
		t.Fatalf("the pages compact to %d runs, %d halves, want 10 runs and 6 halves: %+v", len(want.Runs), halves, want.Runs)
	}
	for _, order := range [][]GraphMemoryRoot{roots, {roots[1], roots[0]}} {
		built, err := BuildGraphManifest(graph, order)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(built.Manifest, want) {
			t.Fatalf("built manifest %+v, want %+v", built.Manifest, want)
		}
	}
}

// BenchmarkBuildGraphManifestOf2MiBPages builds the manifest a rehydration
// of a 6 GiB branch of 2 MiB pages restores its memory from.
func BenchmarkBuildGraphManifestOf2MiBPages(b *testing.B) {
	const halves = 6144
	tables := make([]ttcsnapshot.NewMemoryTable, halves)
	for half := range tables {
		tables[half] = hugeManifestHalf(uint64(half)*PagesPerChunk, uint64(half)*PagesPerChunk, half)
	}
	graph, named := hugeManifestGraph(b, map[string][]ttcsnapshot.NewMemoryTable{"image/memory": tables}, halves)
	roots := []GraphMemoryRoot{{ResourceID: checkpoint.ResourceID{Path: "/memory"}, Name: "image/memory", Root: named["image/memory"]}}
	b.ReportAllocs()
	for b.Loop() {
		built, err := BuildGraphManifest(graph, roots)
		if err != nil {
			b.Fatal(err)
		}
		if len(built.Manifest.Runs) != halves {
			b.Fatalf("the manifest has %d runs, want %d", len(built.Manifest.Runs), halves)
		}
	}
}

// BenchmarkPlanGraphCaptureOf2MiBPages plans the capture of 6 GiB of 2 MiB
// pages, whole and as base pages.
func BenchmarkPlanGraphCaptureOf2MiBPages(b *testing.B) {
	bindings := make([]pgalloc.CapturedPageBinding, 3072)
	for i := range bindings {
		page := pgalloc.LogicalPageID{Allocator: testAllocator(1), Sequence: uint64(i) * 2 * PagesPerChunk}
		chunk, slot := page.Chunk()
		bindings[i] = pgalloc.CapturedPageBinding{
			ResourceID: checkpoint.ResourceID{Path: "memory"}, OldOffset: uint64(i) * hostarch.HugePageSize, StreamOffset: uint64(i) * hostarch.HugePageSize, References: 1,
			Page: page, Version: pgalloc.PageVersionID{Allocator: testAllocator(2), Sequence: page.Sequence}, Chunk: chunk, Slot: slot, Huge: true,
		}
	}
	b.Run("whole", func(b *testing.B) {
		for b.Loop() {
			if _, _, _, err := planGraphCapture(bindings); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("base pages", func(b *testing.B) {
		for b.Loop() {
			expanded, huge := expandHugeBindings(bindings)
			if _, _, err := planCapturePages(expanded, huge, false); err != nil {
				b.Fatal(err)
			}
		}
	})
}

// A half of a 2 MiB page is planned as its first page, from which the others
// derive, and one mapping of its 256 page indexes. A run marked as a half
// that is no whole half at its megabyte of the resource is refused, and so is
// a base page mapped among a half's pages.
func TestCaptureImportPlansAHalfAsItsFirstPage(t *testing.T) {
	page := pgalloc.LogicalPageID{Allocator: testAllocator(7), Sequence: 6 * PagesPerChunk}
	version := pgalloc.PageVersionID{Allocator: testAllocator(8), Sequence: 10 * PagesPerChunk}
	lower, upper := graphCaptureObjectID(1), graphCaptureObjectID(2)
	const old = 4 * hostarch.HugePageSize
	runs := hugeManifestRuns(old, page, version, lower, upper)
	objects, _, mappings, err := planCaptureImport(Manifest{Runs: runs}, "plan")
	if err != nil {
		t.Fatal(err)
	}
	if len(objects) != 2 || len(mappings) != 2 {
		t.Fatalf("a 2 MiB page is planned as %d objects and %d mappings, want 2 of each", len(objects), len(mappings))
	}
	for half, id := range []ID{lower, upper} {
		mapping := mappings[half]
		object := mapping.object
		if object.id != id || !object.huge || len(object.slots) != 1 || mapping.slot != 0 ||
			mapping.index != old/hostarch.PageSize+uint64(half)*PagesPerChunk || mapping.pages() != PagesPerChunk {
			t.Fatalf("half %d is planned as %d slots of object %s, huge %t, mapped from page index %d", half, len(object.slots), object.id, object.huge, mapping.index)
		}
		for _, slot := range []uint8{0, 1, 255} {
			identity, _ := object.page(slot)
			if identity.LogicalSequence != page.Sequence+uint64(half*PagesPerChunk)+uint64(slot) ||
				identity.VersionSequence != version.Sequence+uint64(half*PagesPerChunk)+uint64(slot) ||
				identity.LogicalAllocator != [16]byte(page.Allocator) || identity.VersionAllocator != [16]byte(version.Allocator) || identity.References != 1 {
				t.Fatalf("slot %d of half %d has identity %+v", slot, half, identity)
			}
		}
	}

	for what, corrupt := range map[string]func(run *ManifestRun){
		"fewer pages":              func(run *ManifestRun) { run.Pages-- },
		"a page past a megabyte":   func(run *ManifestRun) { run.OldOffset += hostarch.PageSize },
		"the other half's place":   func(run *ManifestRun) { run.OldOffset += SparseHalfBytes },
		"the other half's version": func(run *ManifestRun) { run.FirstVersion.Sequence += PagesPerChunk },
		"a version within a half":  func(run *ManifestRun) { run.FirstVersion.Sequence++ },
	} {
		bad := slices.Clone(runs)
		corrupt(&bad[0])
		if _, _, _, err := planCaptureImport(Manifest{Runs: bad}, "plan"); err == nil {
			t.Errorf("a half of a 2 MiB page with %s was planned", what)
		}
	}
	logical := pgalloc.LogicalChunkID{Allocator: testAllocator(9), Sequence: 3}
	among := ManifestRun{
		OldOffset: old + 5*hostarch.PageSize, References: 1,
		FirstPage:    pgalloc.LogicalPageID{Allocator: logical.Allocator, Sequence: logical.Sequence*PagesPerChunk + 5},
		FirstVersion: pgalloc.PageVersionID{Allocator: testAllocator(10), Sequence: 1},
		Logical:      logical, FirstSlot: 5, Pages: 1, Object: graphCaptureObjectID(3), ObjectPage: 5,
	}
	for _, order := range [][]ManifestRun{{runs[0], among, runs[1]}, {among, runs[0], runs[1]}} {
		if _, _, _, err := planCaptureImport(Manifest{Runs: order}, "plan"); err == nil {
			t.Errorf("a base page mapped among the pages of a half of a 2 MiB page was planned")
		}
	}
}

// A rehydration installs the 2 MiB pages of a home uncommitted, and its
// loader writes what one holds through the home's huge view, where the host
// commits a huge page at the first write; a 2 MiB page that holds only
// zeroes, as one that its process discarded whole, stays a hole, as it was
// in the process.
func TestRehydrationCommits2MiBPagesThatHoldData(t *testing.T) {
	source := newHugeMemoryFile(t)
	fr, err := source.Allocate(2*hostarch.HugePageSize, pgalloc.AllocOpts{Kind: usage.Anonymous, Mode: pgalloc.AllocateAndWritePopulate, Huge: true, LogicalHugePages: true})
	if err != nil {
		t.Fatal(err)
	}
	defer source.DecRef(fr)
	pages := [2]memmap.FileRange{{Start: fr.Start, End: fr.Start + hostarch.HugePageSize}, {Start: fr.Start + hostarch.HugePageSize, End: fr.End}}
	// The first page holds data, the second zeroes.
	want := hugePageContents()
	dst, err := source.MapInternal(pages[0], hostarch.Write)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := safemem.CopySeq(dst, safemem.BlockSeqOf(safemem.BlockFromSafeSlice(want))); err != nil || n != uint64(len(want)) {
		t.Fatalf("filling the first 2 MiB page: %d bytes, %v", n, err)
	}
	capture := pgalloc.NewMemoryRangeCapture()
	if err := capture.Record(source, fr); err != nil {
		t.Fatal(err)
	}
	layout, err := capture.HugePageSnapshotLayout()
	if err != nil {
		t.Fatal(err)
	}
	if len(layout.Bindings) != 2 || !layout.Bindings[0].Huge || !layout.Bindings[1].Huge {
		t.Fatalf("the capture binds %+v, want two 2 MiB pages", layout.Bindings)
	}
	snapshot, err := pgalloc.NewRemoteSnapshot(layout.Regions)
	if err != nil {
		t.Fatal(err)
	}
	var stream bytes.Buffer
	err = WriteGraphCapture(&stream, snapshot, layout.Bindings)
	snapshot.Close()
	if err != nil {
		t.Fatal(err)
	}
	directory := t.TempDir()
	graph, err := ttcsnapshot.Open(filepath.Join(directory, "graph"))
	if err != nil {
		t.Fatal(err)
	}
	defer graph.Close()
	data, err := ttcsnapshot.OpenLocalDataStore(filepath.Join(directory, "objects"))
	if err != nil {
		t.Fatal(err)
	}
	defer data.Close()
	origin, err := graph.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	result, err := ImportGraphCapture(&stream, graph, data, origin, "memory")
	if err != nil {
		t.Fatal(err)
	}
	built, err := BuildGraphManifest(graph, result.Roots)
	if err != nil {
		t.Fatal(err)
	}

	target := newHugeHomeMemoryFile(t)
	installation, err := InstallManifestSet(map[checkpoint.ResourceID]*pgalloc.MemoryFile{{}: target}, built.Manifest, usage.Anonymous, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer installation.Abort()
	var units [2]memmap.FileRange
	for i, page := range pages {
		if units[i], err = installation.Relocation.Range(checkpoint.ResourceID{}, page); err != nil {
			t.Fatal(err)
		}
		if _, _, home := target.HomeOf(units[i].Start); !home || !target.IsHugePages(units[i]) {
			t.Fatalf("2 MiB page %d is installed at %v, not as a 2 MiB page in a home", i, units[i])
		}
		if held := target.ResidentBytes(units[i]); held != 0 {
			t.Fatalf("the host holds %d bytes of installed 2 MiB page %d, want none", held, i)
		}
	}
	if len(installation.Chunks) != 4 {
		t.Fatalf("the installation reads %d chunks, want the halves of two 2 MiB pages", len(installation.Chunks))
	}
	reader, err := NewGraphChunkReader(data, built.Chunks, installation.Chunks, false)
	if err != nil {
		t.Fatal(err)
	}
	ar := reader.AsyncReader(1)
	defer ar.Close()
	for i, chunk := range installation.Chunks {
		if chunk.HugeView == nil {
			t.Fatalf("chunk %d, %+v, has no huge view", i, chunk)
		}
		dsts, err := target.MapInternal(chunk.Target, hostarch.Write)
		if err != nil {
			t.Fatal(err)
		}
		ar.AddRead(0, int64(chunk.StreamOffset), nil, chunk.Target, dsts.Head().ToSlice())
		if cs, err := ar.Wait(nil, 1); err != nil || len(cs) != 1 || cs[0].Err != nil || cs[0].N != pgalloc.SparseChunkBytes {
			t.Fatalf("loading chunk %d: completions %+v, err %v", i, cs, err)
		}
	}
	// The pages of the first 2 MiB page that hold data, at least: a host
	// without huge pages for the file leaves its zero pages holes.
	var nonzero uint64
	for off := 0; off < len(want); off += hostarch.PageSize {
		if !bytes.Equal(want[off:off+hostarch.PageSize], make([]byte, hostarch.PageSize)) {
			nonzero += hostarch.PageSize
		}
	}
	if held := target.ResidentBytes(units[0]); held < nonzero {
		t.Errorf("the host holds %d bytes of the loaded 2 MiB page that holds data, want %d at least", held, nonzero)
	}
	if held := target.ResidentBytes(units[1]); held != 0 {
		t.Errorf("the host holds %d bytes of the loaded 2 MiB page of zeroes, want none", held)
	}
	got := make([]byte, hostarch.HugePageSize)
	srcs, err := target.MapInternal(units[0], hostarch.Read)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := safemem.CopySeq(safemem.BlockSeqOf(safemem.BlockFromSafeSlice(got)), srcs); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Error("the loaded 2 MiB page differs from the captured one")
	}
}
