// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ttcchunk

import (
	"bytes"
	"errors"
	"io"
	"math/rand"
	"path/filepath"
	"testing"

	"gvisor.dev/gvisor/pkg/hostarch"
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
	// stream holds the contents of each page of the stream, by offset.
	stream map[uint64][]byte
}

func newPackedReaderFixture(tb testing.TB, objects int, runs []packedRun, loads []packedLoad) *packedReaderFixture {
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
	if f.reader, err = NewGraphPackedManifestReader(data, nil, manifest, remoteLoads, false); err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { f.reader.Close() })
	return f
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
