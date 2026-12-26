// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ttcchunk

import (
	"bytes"
	"errors"
	"io"
	"math/rand"
	"path/filepath"
	"slices"
	"testing"

	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/safemem"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/pgalloc"
	"gvisor.dev/gvisor/pkg/ttcsnapshot"
)

// packedRun maps pages pages of a source file, from its page oldPage, to the
// pages of object number object, from its page objectPage.
type packedRun struct {
	oldPage    uint64
	pages      uint16
	object     int
	objectPage uint8
}

// packedLoad puts pages pages of a source file, from its page oldPage, in a
// packed stream from its page streamPage.
type packedLoad struct {
	oldPage    uint64
	pages      uint64
	streamPage uint64
}

// packedReaderFixture is a reader of a packed stream of the pages of objects
// of random contents, the objects' store, and the stream's pages as the
// reader is to read them.
type packedReaderFixture struct {
	reader  *GraphPackedManifestReader
	data    *ttcsnapshot.LocalDataStore
	objects []ttcsnapshot.ObjectID
	// manifest and loads are the reader's.
	manifest Manifest
	loads    []pgalloc.RemoteLoadRange
	// stream holds the contents of each page of the stream, by offset.
	stream map[uint64][]byte
}

func newPackedReaderFixture(tb testing.TB, objects int, runs []packedRun, loads []packedLoad) *packedReaderFixture {
	tb.Helper()
	f, err := newPackedReader(tb, objects, runs, loads)
	if err != nil {
		tb.Fatal(err)
	}
	return f
}

// newPackedReader is newPackedReaderFixture, but returns the reader's error.
func newPackedReader(tb testing.TB, objects int, runs []packedRun, loads []packedLoad) (*packedReaderFixture, error) {
	tb.Helper()
	data, err := ttcsnapshot.OpenLocalDataStore(filepath.Join(tb.TempDir(), "objects"))
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { data.Close() })
	f := &packedReaderFixture{data: data, stream: make(map[uint64][]byte)}
	rng := rand.New(rand.NewSource(1))
	contents := make([][]byte, objects)
	ids := make([]ID, objects)
	for k := range objects {
		contents[k] = make([]byte, pgalloc.SparseChunkBytes)
		rng.Read(contents[k])
		object := ttcsnapshot.ObjectID{Snapshot: 7, Kind: ttcsnapshot.ObjectKindMemoryChunk, Ordinal: uint64(k + 1)}
		if err := data.Install(object, bytes.NewReader(contents[k]), int64(len(contents[k]))); err != nil {
			tb.Fatal(err)
		}
		f.objects = append(f.objects, object)
		ids[k] = graphChunkResidencyID(object)
	}
	var manifest Manifest
	for _, run := range runs {
		manifest.Runs = append(manifest.Runs, ManifestRun{
			OldOffset: run.oldPage * hostarch.PageSize, References: 1, Pages: run.pages,
			Object: ids[run.object], ObjectPage: run.objectPage,
		})
	}
	var remoteLoads []pgalloc.RemoteLoadRange
	for _, load := range loads {
		remoteLoads = append(remoteLoads, pgalloc.RemoteLoadRange{
			Target:       memmap.FileRange{Start: load.oldPage * hostarch.PageSize, End: (load.oldPage + load.pages) * hostarch.PageSize},
			StreamOffset: load.streamPage * hostarch.PageSize,
		})
	}
	for _, run := range runs {
		for i := uint64(0); i < uint64(run.pages); i++ {
			old := run.oldPage + i
			for _, load := range loads {
				if old >= load.oldPage && old < load.oldPage+load.pages {
					page := (uint64(run.objectPage) + i) * hostarch.PageSize
					f.stream[(load.streamPage+old-load.oldPage)*hostarch.PageSize] = contents[run.object][page : page+hostarch.PageSize]
				}
			}
		}
	}
	f.manifest, f.loads = manifest, remoteLoads
	if f.reader, err = NewGraphPackedManifestReader(data, nil, manifest, remoteLoads, false); err != nil {
		return nil, err
	}
	tb.Cleanup(func() { f.reader.Close() })
	return f, nil
}

// readAt is what f.reader.ReadAt is to read: the stream's bytes up to its
// first page that no object holds, at which it ends.
func (f *packedReaderFixture) readAt(dst []byte, offset int64) (int, error) {
	written := 0
	for written < len(dst) {
		absolute := uint64(offset) + uint64(written)
		pageOffset := absolute &^ uint64(hostarch.PageSize-1)
		page, ok := f.stream[pageOffset]
		if !ok {
			return written, io.EOF
		}
		written += copy(dst[written:], page[absolute-pageOffset:])
	}
	return written, nil
}

// The pages of four objects in runs: the first object's pages 0 to 149
// follow each other across two load ranges and manifest runs, and then its
// page 151; the second's pages 10 to 59 have a gap in the stream; the third's
// last page is followed by its first, and its page 9 by the fourth's page 10.
func packedReaderTestFixture(tb testing.TB) *packedReaderFixture {
	runs := []packedRun{
		{oldPage: 0, pages: 100, object: 0, objectPage: 0},
		{oldPage: 100, pages: 50, object: 1, objectPage: 10},
		{oldPage: 150, pages: 50, object: 0, objectPage: 100},
		{oldPage: 200, pages: 10, object: 0, objectPage: 151},
		{oldPage: 210, pages: 10, object: 2, objectPage: 246},
		{oldPage: 220, pages: 10, object: 2, objectPage: 0},
		{oldPage: 230, pages: 26, object: 3, objectPage: 10},
	}
	loads := []packedLoad{
		{oldPage: 0, pages: 100, streamPage: 0},
		{oldPage: 150, pages: 60, streamPage: 100},
		{oldPage: 100, pages: 20, streamPage: 160},
		{oldPage: 120, pages: 30, streamPage: 190},
		{oldPage: 210, pages: 46, streamPage: 220},
	}
	return newPackedReaderFixture(tb, 4, runs, loads)
}

func TestGraphPackedManifestReaderReadsRuns(t *testing.T) {
	f := packedReaderTestFixture(t)
	page := int64(hostarch.PageSize)
	for _, read := range []struct {
		name   string
		offset int64
		length int64
	}{
		{"one object across loads and runs", 0, 150 * page},
		{"an object's page skipped", 148*page + 5, 4 * page},
		{"objects in turn", 155 * page, 10 * page},
		{"a gap", 170 * page, 30 * page},
		{"after the gap", 190 * page, 76 * page},
		{"an object's last page and then its first", 225*page + 100, 10*page + 7},
		{"an object's page and then another's next", 238*page + 9, 4 * page},
		{"the stream", 0, 266 * page},
		{"past the end", 260 * page, 10 * page},
		{"within a page", 5*page + 17, 100},
	} {
		got := make([]byte, read.length)
		want := make([]byte, read.length)
		n, err := f.reader.ReadAt(got, read.offset)
		wantN, wantErr := f.readAt(want, read.offset)
		if n != wantN || err != wantErr || !bytes.Equal(got[:n], want[:wantN]) {
			t.Errorf("%s: ReadAt(%d bytes at %#x) = %d, %v; want %d, %v", read.name, read.length, read.offset, n, err, wantN, wantErr)
		}
	}
}

// TestGraphPackedManifestReaderCommitsEachRun tests that the reader commits
// the pages of each run that it reads into before reading into them.
func TestGraphPackedManifestReaderCommitsEachRun(t *testing.T) {
	f := packedReaderTestFixture(t)
	page := int64(hostarch.PageSize)
	got := bytes.Repeat([]byte{0xaa}, int(266*page))
	base := safemem.BlockFromSafeSlice(got).Addr()
	var populated [][2]uint64
	populateForWrite = func(b []byte) {
		start := uint64(safemem.BlockFromSafeSlice(b).Addr() - base)
		if !bytes.Equal(b, bytes.Repeat([]byte{0xaa}, len(b))) {
			t.Errorf("bytes %#x-%#x were read into before they were committed", start, start+uint64(len(b)))
		}
		populated = append(populated, [2]uint64{start, start + uint64(len(b))})
	}
	defer func() { populateForWrite = pgalloc.PopulateForWrite }()
	n, err := f.reader.ReadAt(got, 0)
	wantN, wantErr := f.readAt(make([]byte, len(got)), 0)
	if n != wantN || err != wantErr {
		t.Fatalf("ReadAt = %d, %v; want %d, %v", n, err, wantN, wantErr)
	}
	// Each run, up to the stream's first gap, where the read ends.
	var want [][2]uint64
	for _, run := range f.reader.runs {
		if run.stream >= uint64(n) {
			break
		}
		want = append(want, [2]uint64{run.stream, min(run.end(), uint64(n))})
	}
	if !slices.Equal(populated, want) {
		t.Errorf("committed %v, want %v", populated, want)
	}
}

// TestGraphPackedManifestReaderJoinsRuns tests that the reader keeps the
// fixture's stream as its runs: in stream order, each as long as its object
// holds the stream's pages in order.
func TestGraphPackedManifestReaderJoinsRuns(t *testing.T) {
	f := packedReaderTestFixture(t)
	run := func(stream, pages uint64, object int, objectPage uint8) graphPackedRun {
		return graphPackedRun{stream: stream * hostarch.PageSize, pages: pages, object: f.objects[object], page: objectPage}
	}
	want := []graphPackedRun{
		// The first object's pages 0 to 149, across two load ranges and
		// manifest runs, and then its page 151.
		run(0, 150, 0, 0),
		run(150, 10, 0, 151),
		// The second object's pages, before and after a gap.
		run(160, 20, 1, 10),
		run(190, 30, 1, 30),
		// The third object's last pages, its first, and the fourth's.
		run(220, 10, 2, 246),
		run(230, 10, 2, 0),
		run(240, 26, 3, 10),
	}
	if !slices.Equal(f.reader.runs, want) {
		t.Errorf("runs %+v, want %+v", f.reader.runs, want)
	}
}

func TestGraphPackedManifestReaderRandomReads(t *testing.T) {
	f := packedReaderTestFixture(t)
	rng := rand.New(rand.NewSource(2))
	for i := 0; i < 2000; i++ {
		offset := rng.Int63n(270 * hostarch.PageSize)
		length := 1 + rng.Int63n(40*hostarch.PageSize)
		got := make([]byte, length)
		want := make([]byte, length)
		n, err := f.reader.ReadAt(got, offset)
		wantN, wantErr := f.readAt(want, offset)
		if n != wantN || err != wantErr || !bytes.Equal(got[:n], want[:wantN]) {
			t.Fatalf("ReadAt(%d bytes at %#x) = %d, %v; want %d, %v", length, offset, n, err, wantN, wantErr)
		}
	}
}

// A read of the pages of an object that the store has lost fails, after the
// bytes of the objects before it.
func TestGraphPackedManifestReaderMissingObject(t *testing.T) {
	f := packedReaderTestFixture(t)
	if err := f.data.Remove(f.objects[2]); err != nil {
		t.Fatal(err)
	}
	page := hostarch.PageSize
	got := make([]byte, 20*page)
	n, err := f.reader.ReadAt(got, 215*int64(page))
	if n != 5*page || err == nil || errors.Is(err, io.EOF) {
		t.Fatalf("ReadAt(20 pages at page 215) = %d, %v; want %d and the object's error", n, err, 5*page)
	}
	want := make([]byte, 5*page)
	if _, err := f.readAt(want, 215*int64(page)); err != nil || !bytes.Equal(got[:n], want) {
		t.Fatalf("ReadAt(20 pages at page 215) read other bytes before the lost object (%v)", err)
	}
}

func TestGraphPackedManifestReaderRefusesManifests(t *testing.T) {
	for _, c := range []struct {
		name  string
		runs  []packedRun
		loads []packedLoad
		want  string
	}{
		{
			name:  "a page that no load range puts in the stream",
			runs:  []packedRun{{oldPage: 0, pages: 10, object: 0}},
			loads: []packedLoad{{oldPage: 0, pages: 5, streamPage: 0}},
			want:  "graph manifest offset 0x5000 has no packed load range",
		},
		{
			name:  "a page of the stream twice",
			runs:  []packedRun{{oldPage: 0, pages: 10, object: 0}, {oldPage: 10, pages: 10, object: 1}},
			loads: []packedLoad{{oldPage: 0, pages: 10, streamPage: 0}, {oldPage: 10, pages: 10, streamPage: 5}},
			want:  "graph packed stream repeats page at 0x5000",
		},
		{
			name:  "fewer pages than the load ranges",
			runs:  []packedRun{{oldPage: 0, pages: 5, object: 0}},
			loads: []packedLoad{{oldPage: 0, pages: 10, streamPage: 0}},
			want:  "graph manifest maps 5 pages, load ranges require 10",
		},
	} {
		if _, err := newPackedReader(t, 2, c.runs, c.loads); err == nil || err.Error() != c.want {
			t.Errorf("%s: got %v, want %q", c.name, err, c.want)
		}
	}
}

// A manifest run that does not start at a page is refused.
func TestGraphPackedManifestReaderRefusesUnalignedRuns(t *testing.T) {
	data, err := ttcsnapshot.OpenLocalDataStore(filepath.Join(t.TempDir(), "objects"))
	if err != nil {
		t.Fatal(err)
	}
	defer data.Close()
	object := graphChunkResidencyID(ttcsnapshot.ObjectID{Snapshot: 7, Kind: ttcsnapshot.ObjectKindMemoryChunk, Ordinal: 1})
	manifest := Manifest{Runs: []ManifestRun{{OldOffset: 100, References: 1, Pages: 1, Object: object}}}
	loads := []pgalloc.RemoteLoadRange{{Target: memmap.FileRange{Start: 0, End: 2 * hostarch.PageSize}}}
	want := "graph manifest offset 0x64 is not page-aligned"
	if _, err := NewGraphPackedManifestReader(data, nil, manifest, loads, false); err == nil || err.Error() != want {
		t.Fatalf("got %v, want %q", err, want)
	}
}

// The reader of a branch of 2 GiB of base pages, in the order a capture puts
// them.
func BenchmarkNewGraphPackedManifestReader(b *testing.B) {
	data, err := ttcsnapshot.OpenLocalDataStore(filepath.Join(b.TempDir(), "objects"))
	if err != nil {
		b.Fatal(err)
	}
	defer data.Close()
	const objects = 2048
	var manifest Manifest
	for k := range objects {
		object := graphChunkResidencyID(ttcsnapshot.ObjectID{Snapshot: 7, Kind: ttcsnapshot.ObjectKindMemoryChunk, Ordinal: uint64(k + 1)})
		manifest.Runs = append(manifest.Runs, ManifestRun{OldOffset: uint64(k) * pgalloc.SparseChunkBytes, References: 1, Pages: PagesPerChunk, Object: object})
	}
	var loads []pgalloc.RemoteLoadRange
	for k := range objects {
		start := uint64(k) * pgalloc.SparseChunkBytes
		loads = append(loads, pgalloc.RemoteLoadRange{Target: memmap.FileRange{Start: start, End: start + pgalloc.SparseChunkBytes}, StreamOffset: start})
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		reader, err := NewGraphPackedManifestReader(data, nil, manifest, loads, false)
		if err != nil {
			b.Fatal(err)
		}
		reader.Close()
	}
}

// A demand load of each logical chunk of a branch of 256 MiB, as the packed
// stream of a remote fork whose target reads from the graph puts them.
func BenchmarkGraphPackedManifestReaderReadAt(b *testing.B) {
	const objects = 256
	var runs []packedRun
	for k := range objects {
		runs = append(runs, packedRun{oldPage: uint64(k) * PagesPerChunk, pages: PagesPerChunk, object: k})
	}
	f := newPackedReaderFixture(b, objects, runs, []packedLoad{{oldPage: 0, pages: objects * PagesPerChunk, streamPage: 0}})
	dst := make([]byte, pgalloc.SparseChunkBytes)
	b.SetBytes(objects * pgalloc.SparseChunkBytes)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for k := range objects {
			if n, err := f.reader.ReadAt(dst, int64(k)*pgalloc.SparseChunkBytes); err != nil || n != len(dst) {
				b.Fatalf("ReadAt(chunk %d) = %d, %v", k, n, err)
			}
		}
	}
}
