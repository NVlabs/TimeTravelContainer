// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ttcchunk

import (
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"
	"sync"

	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/sentry/pgalloc"
	"gvisor.dev/gvisor/pkg/ttcsnapshot"
)

// GraphPackedManifestReader exposes graph-native 1 MiB memory objects through
// the dense byte offsets of an already-running remote page load. It allows a
// live target to change its backing source without moving resident pages.
type GraphPackedManifestReader struct {
	data   *ttcsnapshot.LocalDataStore
	remote *ttcsnapshot.ObjectRelayClient
	// runs are the runs of the stream's pages that an object holds in order,
	// by offset: about one for each chunk object of a branch.
	runs    []graphPackedRun
	ownData bool
	fetcher objectFetcher
	mu      sync.Mutex
	closed  bool
}

// graphPackedRun is a run of the packed stream's pages that one object holds
// in order.
type graphPackedRun struct {
	// stream is the offset of the run's first page in the stream.
	stream uint64
	pages  uint64
	object ttcsnapshot.ObjectID
	// page is the page of object that holds the run's first page.
	page uint8
}

// end returns the offset in the stream that follows run.
func (run *graphPackedRun) end() uint64 {
	return run.stream + run.pages*hostarch.PageSize
}

// NewGraphPackedManifestReader constructs a graph-backed reader in the packed
// stream coordinate system described by loads. remote may be nil when every
// graph object is already local. The reader adopts remote and, when ownData is
// true, data.
func NewGraphPackedManifestReader(data *ttcsnapshot.LocalDataStore, remote *ttcsnapshot.ObjectRelayClient, manifest Manifest, loads []pgalloc.RemoteLoadRange, ownData bool) (*GraphPackedManifestReader, error) {
	fail := func(err error) (*GraphPackedManifestReader, error) {
		if remote != nil {
			err = errors.Join(err, remote.Close())
		}
		if ownData && data != nil {
			err = errors.Join(err, data.Close())
		}
		return nil, err
	}
	if data == nil {
		return fail(errors.New("graph packed manifest reader data store is nil"))
	}
	objects, err := GraphChunkObjects(manifest)
	if err != nil {
		return fail(err)
	}
	ordered := append([]pgalloc.RemoteLoadRange(nil), loads...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].Target.Start < ordered[j].Target.Start })
	var previousEnd, totalPages uint64
	for i, load := range ordered {
		if !load.Target.WellFormed() || load.Target.Length() == 0 || !hostarch.IsPageAligned(load.Target.Start) ||
			!hostarch.IsPageAligned(load.Target.End) || !hostarch.IsPageAligned(load.StreamOffset) {
			return fail(fmt.Errorf("invalid graph packed load range %d: %+v", i, load))
		}
		if i != 0 && load.Target.Start < previousEnd {
			return fail(fmt.Errorf("overlapping graph packed load ranges at %#x", load.Target.Start))
		}
		previousEnd = load.Target.End
		totalPages += load.Target.Length() / hostarch.PageSize
	}
	// Each manifest run's pages, in the pieces that the load ranges put in
	// the stream.
	var runs []graphPackedRun
	for _, run := range manifest.Runs {
		object, ok := objects[run.Object]
		if !ok {
			return fail(fmt.Errorf("graph manifest object %s has no graph identity", run.Object))
		}
		if !hostarch.IsPageAligned(run.OldOffset) {
			return fail(fmt.Errorf("graph manifest offset %#x is not page-aligned", run.OldOffset))
		}
		for i := uint64(0); i < uint64(run.Pages); {
			old := run.OldOffset + i*hostarch.PageSize
			j := sort.Search(len(ordered), func(j int) bool { return ordered[j].Target.End > old })
			if j == len(ordered) || old < ordered[j].Target.Start {
				return fail(fmt.Errorf("graph manifest offset %#x has no packed load range", old))
			}
			load := &ordered[j]
			pages := min(uint64(run.Pages)-i, (load.Target.End-old)/hostarch.PageSize)
			runs = append(runs, graphPackedRun{
				stream: load.StreamOffset + old - load.Target.Start, pages: pages,
				object: object, page: run.ObjectPage + uint8(i),
			})
			i += pages
		}
	}
	// The runs in stream order, with each run that goes on in the stream and
	// in its object where the last ended joined to it.
	sort.Slice(runs, func(i, j int) bool { return runs[i].stream < runs[j].stream })
	joined := runs[:0]
	var mapped uint64
	for _, run := range runs {
		mapped += run.pages
		if n := len(joined); n != 0 {
			last := &joined[n-1]
			if run.stream < last.end() {
				return fail(fmt.Errorf("graph packed stream repeats page at %#x", run.stream))
			}
			if run.stream == last.end() && run.object == last.object && uint64(run.page) == uint64(last.page)+last.pages {
				last.pages += run.pages
				continue
			}
		}
		joined = append(joined, run)
	}
	if mapped != totalPages {
		return fail(fmt.Errorf("graph manifest maps %d pages, load ranges require %d", mapped, totalPages))
	}
	return &GraphPackedManifestReader{data: data, remote: remote, runs: slices.Clip(joined), ownData: ownData, fetcher: objectFetcher{data: data, remote: remote}}, nil
}

func (r *GraphPackedManifestReader) openObject(id ttcsnapshot.ObjectID) (objectContents, error) {
	return r.fetcher.open(id, int64(pgalloc.SparseChunkBytes))
}

// ReadAt implements io.ReaderAt without decoding a compatibility chunk. The
// pages of dst that one object holds in order are read from it with one read,
// into pages committed at once before it (see pgalloc.PopulateForWrite), and
// an object stays open while the runs read are its: a demand load of a
// logical chunk opens the chunk's object once and reads it whole.
func (r *GraphPackedManifestReader) ReadAt(dst []byte, offset int64) (int, error) {
	if offset < 0 {
		return 0, errors.New("negative graph packed manifest offset")
	}
	r.mu.Lock()
	closed := r.closed
	r.mu.Unlock()
	if closed {
		return 0, errors.New("graph packed manifest reader is closed")
	}
	// contents are open on object, the object of the last run read, until a
	// run of another object is read or the read ends.
	var (
		contents objectContents
		object   ttcsnapshot.ObjectID
		open     bool
	)
	closeObject := func() error {
		if !open {
			return nil
		}
		open = false
		return contents.Close()
	}
	written := 0
	// The run of the next byte to read, or the first after it.
	i := sort.Search(len(r.runs), func(i int) bool { return r.runs[i].end() > uint64(offset) })
	for ; written < len(dst); i++ {
		absolute := uint64(offset) + uint64(written)
		if i == len(r.runs) || absolute < r.runs[i].stream {
			if err := closeObject(); err != nil {
				return written, err
			}
			return written, io.EOF
		}
		run := &r.runs[i]
		n := int(min(uint64(len(dst)-written), run.end()-absolute))
		if !open || object != run.object {
			if err := closeObject(); err != nil {
				return written, err
			}
			var err error
			if contents, err = r.openObject(run.object); err != nil {
				return written, err
			}
			object, open = run.object, true
		}
		readOffset := int64(run.page)*hostarch.PageSize + int64(absolute-run.stream)
		// The read writes every page of the run: commit them at once first.
		populateForWrite(dst[written : written+n])
		read, readErr := contents.ReadAt(dst[written:written+n], readOffset)
		written += read
		if readErr != nil {
			return written, errors.Join(readErr, closeObject())
		}
	}
	return written, closeObject()
}

// Close releases the relay and donated local data store.
func (r *GraphPackedManifestReader) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil
	}
	r.closed = true
	// The installs of fetched objects write to data.
	r.fetcher.close()
	var remoteErr, dataErr error
	if r.remote != nil {
		remoteErr = r.remote.Close()
	}
	if r.ownData {
		dataErr = r.data.Close()
	}
	return errors.Join(remoteErr, dataErr)
}
