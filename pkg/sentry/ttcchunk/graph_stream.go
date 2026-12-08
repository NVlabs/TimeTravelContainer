// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ttcchunk

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"sort"

	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/sentry/pgalloc"
	"gvisor.dev/gvisor/pkg/ttcsnapshot"
)

var (
	graphCaptureMagic = [16]byte{'T', 'T', 'C', 'G', 'R', 'A', 'P', 'H', 'C', 'A', 'P', 'T', 'U', 'R', 'E', 2}
	// graphCaptureFilteredMagic begins a capture whose reader answers the
	// manifest, on the same stream, with the slots of each object its graph
	// lacks. Only those pages follow.
	graphCaptureFilteredMagic = [16]byte{'T', 'T', 'C', 'G', 'R', 'A', 'P', 'H', 'C', 'A', 'P', 'T', 'U', 'R', 'E', 3}
)

const (
	maxGraphCaptureManifestBytes = 256 << 20
	maxGraphCaptureObjectBytes   = 2 << 20
)

// WriteGraphCapture writes an ephemeral, bounded transport stream containing
// the branch-reachable memory manifest and immutable chunks. The stream is a
// daemon/Sentry transaction channel, not a persistent storage format.
func WriteGraphCapture(w io.Writer, snapshot *pgalloc.RemoteSnapshot, bindings []pgalloc.CapturedPageBinding) error {
	if w == nil || snapshot == nil {
		return errors.New("graph memory capture requires a writer and snapshot")
	}
	groups, manifest, bindings, err := planGraphCapture(bindings)
	if err != nil {
		return err
	}
	if err := writeGraphCaptureHeader(w, graphCaptureMagic, manifest, len(groups)); err != nil {
		return err
	}
	return writeGraphCaptureObjects(w, snapshot, bindings, groups, nil)
}

// WriteFilteredGraphCapture writes a capture as WriteGraphCapture does, except
// that after the manifest the daemon answers, on the same stream, with the
// slots of each object its graph lacks, and only those pages are read and
// sent. The pages a fork still shares with its dehydrated source cost nothing.
func WriteFilteredGraphCapture(stream io.ReadWriter, snapshot *pgalloc.RemoteSnapshot, bindings []pgalloc.CapturedPageBinding) error {
	if stream == nil || snapshot == nil {
		return errors.New("graph memory capture requires a stream and snapshot")
	}
	groups, manifest, bindings, err := planGraphCapture(bindings)
	if err != nil {
		return err
	}
	if err := writeGraphCaptureHeader(stream, graphCaptureFilteredMagic, manifest, len(groups)); err != nil {
		return err
	}
	answer := make([]byte, len(groups)*slotBitmapBytes)
	if _, err := io.ReadFull(stream, answer); err != nil {
		return fmt.Errorf("reading which memory pages the daemon lacks: %w", err)
	}
	for index := range groups {
		group := &groups[index]
		need := (*[slotBitmapBytes]byte)(answer[index*slotBitmapBytes:])
		for slot := 0; slot < PagesPerChunk; slot++ {
			if hasBit(need, uint8(slot)) && !hasBit(&group.used, uint8(slot)) {
				return fmt.Errorf("the daemon asked for slot %d of memory object %s, which the capture does not hold", slot, group.id)
			}
		}
	}
	return writeGraphCaptureObjects(stream, snapshot, bindings, groups, answer)
}

// captureReadAhead is how many objects of a capture may be read out of its
// MemoryFiles ahead of the one being written, into a stream that the daemon
// has hold several. Each read and then written, while the daemon waited for
// it, a 6 GiB branch's dehydration took 0.7 s longer.
const captureReadAhead = 2

// writeGraphCaptureObjects writes the objects of groups, with the pages of
// the capture's bindings, or, if answer is set, with only the slots of each
// that answer says the daemon lacks, and not at all if it lacks none. Each
// object is read while the ones before are written.
func writeGraphCaptureObjects(w io.Writer, snapshot *pgalloc.RemoteSnapshot, bindings []pgalloc.CapturedPageBinding, groups []graphCaptureGroup, answer []byte) error {
	type readObject struct {
		object capturedObject
		room   *captureRoom
		err    error
	}
	// One room more than objects may be read ahead, for the one written.
	free := make(chan *captureRoom, captureReadAhead+1)
	for range captureReadAhead + 1 {
		free <- new(captureRoom)
	}
	objects := make(chan readObject, captureReadAhead)
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer close(objects)
		for index := range groups {
			var need *[slotBitmapBytes]byte
			if answer != nil {
				need = (*[slotBitmapBytes]byte)(answer[index*slotBitmapBytes:])
				if *need == ([slotBitmapBytes]byte{}) {
					continue
				}
			}
			var room *captureRoom
			select {
			case room = <-free:
			case <-stop:
				return
			}
			object, err := readGraphCaptureGroup(snapshot, bindings, &groups[index], need, room)
			select {
			case objects <- readObject{object: object, room: room, err: err}:
			case <-stop:
				return
			}
			if err != nil {
				return
			}
		}
	}()
	// Nothing reads the capture once this returns: its snapshot may close.
	defer func() {
		close(stop)
		<-done
	}()
	for read := range objects {
		if read.err != nil {
			return read.err
		}
		if err := read.object.writeTo(w); err != nil {
			return err
		}
		free <- read.room
	}
	return nil
}

var zeroGraphCapturePage [hostarch.PageSize]byte

// capturedObject is an object of a capture, its pages read into data.
type capturedObject struct {
	// prefix is the object's identity, its length and its chunk's header.
	prefix []byte
	data   []byte
	// pages are the chunk's pages, those that are not zero in data, in
	// order.
	pages []Page
}

// captureRoom is where the objects of a capture are read and encoded, one
// after another: their pages' data, the list of their pages, and their
// prefixes. Made anew for each object, the list and the prefix, with what
// encoding it took, were 31 KB of garbage per MiB the Sentry streamed.
type captureRoom struct {
	data   []byte
	pages  []Page
	prefix []byte
	// offsets are where the capture stream holds the pages.
	offsets []uint64
}

// readGraphCaptureGroup reads the pages of group, of the capture's bindings,
// or only those in need if it is set, into room, and returns the object they
// are written as, which refers to room until room is read into again.
func readGraphCaptureGroup(snapshot *pgalloc.RemoteSnapshot, bindings []pgalloc.CapturedPageBinding, group *graphCaptureGroup, need *[slotBitmapBytes]byte, room *captureRoom) (capturedObject, error) {
	pages, offsets := room.pages[:0], room.offsets[:0]
	if group.half != 0 {
		// A half of a 2 MiB page planned whole holds a page in each slot.
		whole := &bindings[group.whole]
		half := whole.StreamOffset + uint64(group.half-1)*SparseHalfBytes
		for slot := range PagesPerChunk {
			if need == nil || hasBit(need, uint8(slot)) {
				version := group.version
				version.Sequence += uint64(slot)
				pages = append(pages, Page{Slot: uint8(slot), Version: version})
				offsets = append(offsets, half+uint64(slot)*hostarch.PageSize)
			}
		}
	} else {
		for _, index := range group.bindings {
			if binding := &bindings[index]; need == nil || hasBit(need, binding.Slot) {
				pages = append(pages, Page{Slot: binding.Slot, Version: binding.Version})
				offsets = append(offsets, binding.StreamOffset)
			}
		}
	}
	room.pages, room.offsets = pages, offsets
	if cap(room.data) < len(pages)*hostarch.PageSize {
		room.data = make([]byte, PagesPerChunk*hostarch.PageSize)
	}
	data := room.data[:len(pages)*hostarch.PageSize]
	// Pages the capture stream holds one after another are read with one copy.
	for begin := 0; begin < len(offsets); {
		end := begin + 1
		for end < len(offsets) && offsets[end] == offsets[end-1]+hostarch.PageSize {
			end++
		}
		read := data[begin*hostarch.PageSize : end*hostarch.PageSize]
		n, err := snapshot.CopyStreamAt(read, int64(offsets[begin]))
		if err != nil || n != len(read) {
			if err == nil {
				err = io.ErrUnexpectedEOF
			}
			return capturedObject{}, fmt.Errorf("reading captured pages at stream offset %#x: %w", offsets[begin], err)
		}
		begin = end
	}
	payloadPages := 0
	for position := range pages {
		page := data[position*hostarch.PageSize : (position+1)*hostarch.PageSize : (position+1)*hostarch.PageSize]
		if bytes.Equal(page, zeroGraphCapturePage[:]) {
			pages[position].Zero = true
		} else {
			pages[position].Data = page
			payloadPages++
		}
	}
	chunk := Chunk{Logical: group.logical, Pages: pages}
	length := headerBytes + len(chunk.Pages)*entryBytes + payloadPages*hostarch.PageSize
	if length > maxGraphCaptureObjectBytes {
		return capturedObject{}, fmt.Errorf("graph memory object %s has invalid size %d", group.id, length)
	}
	prefix := append(room.prefix[:0], group.id[:]...)
	prefix = binary.LittleEndian.AppendUint64(prefix, uint64(length))
	prefix, err := appendHeader(prefix, chunk)
	if err != nil {
		return capturedObject{}, err
	}
	room.prefix = prefix
	return capturedObject{prefix: prefix, data: data, pages: chunk.Pages}, nil
}

// writeTo writes object to w: its prefix, then the data of its pages that
// are not zero, in slot order, as they are in data, written from there a run
// at a time.
func (object *capturedObject) writeTo(w io.Writer) error {
	if err := writeGraphCaptureBytes(w, object.prefix); err != nil {
		return err
	}
	for begin := 0; begin < len(object.pages); {
		if object.pages[begin].Zero {
			begin++
			continue
		}
		end := begin + 1
		for end < len(object.pages) && !object.pages[end].Zero {
			end++
		}
		if err := writeGraphCaptureBytes(w, object.data[begin*hostarch.PageSize:end*hostarch.PageSize]); err != nil {
			return err
		}
		begin = end
	}
	return nil
}

func writeGraphCaptureHeader(w io.Writer, magic [16]byte, manifest Manifest, objectCount int) error {
	manifestData, err := EncodeManifest(manifest)
	if err != nil {
		return err
	}
	if len(manifestData) > maxGraphCaptureManifestBytes {
		return fmt.Errorf("graph memory manifest has %d bytes, limit is %d", len(manifestData), maxGraphCaptureManifestBytes)
	}
	if err := writeGraphCaptureBytes(w, magic[:]); err != nil {
		return err
	}
	if err := writeGraphCaptureUint64(w, uint64(len(manifestData))); err != nil {
		return err
	}
	if err := writeGraphCaptureUint64(w, uint64(objectCount)); err != nil {
		return err
	}
	if err := writeGraphCaptureBytes(w, manifestData); err != nil {
		return err
	}
	return nil
}

// graphCaptureGroup is one object of a capture: the pages of one version of
// a logical chunk, at most one in each slot.
type graphCaptureGroup struct {
	id      ID
	logical pgalloc.LogicalChunkID
	// bindings are the indexes of the group's bindings among the capture's,
	// in slot order.
	bindings []int32
	used     [32]byte
	// huge is true if the group is a half of a 2 MiB page, whose version
	// sequences start from version, and holds nothing else.
	huge    bool
	version pgalloc.PageVersionID
	// half is 1 or 2 if the group is the lower or upper half of the 2 MiB
	// page that binding whole of the capture binds, planned whole: the group
	// holds its pages in every slot, and lists no bindings. It is 0 if the
	// group lists its bindings.
	half  uint8
	whole int32
}

// expandHugeBindings returns bindings with the binding of each 2 MiB page
// replaced by those of its base pages, and for each binding it returns,
// whether it is of a base page of a 2 MiB page (nil if none is).
func expandHugeBindings(bindings []pgalloc.CapturedPageBinding) ([]pgalloc.CapturedPageBinding, []bool) {
	expanded := pgalloc.BasePageBindings(bindings)
	if len(expanded) == len(bindings) {
		return bindings, nil
	}
	huge := make([]bool, 0, len(expanded))
	for i := range bindings {
		if bindings[i].Huge {
			for k := 0; k < 2*PagesPerChunk; k++ {
				huge = append(huge, true)
			}
		} else {
			huge = append(huge, false)
		}
	}
	return expanded, huge
}

func graphCaptureObjectID(sequence uint64) ID {
	var id ID
	copy(id[:16], []byte("TTCGRAPHSTREAM02"))
	binary.BigEndian.PutUint64(id[24:], sequence)
	return id
}

// planGraphCapture assigns transport-local object IDs using metadata only.
// It performs no page reads, which lets the manifest precede a bounded stream
// of one-chunk payloads. It returns the capture's objects, its manifest, and
// the bindings that its objects read.
//
// An object holds a half of a 2 MiB page, or base pages. A 2 MiB page is
// planned whole, from its binding, unless its halves share their logical
// chunks with other pages, or the bindings are out of order or invalid: the
// plan is then of base pages, those of each 2 MiB page bound one by one, and
// it is the same plan. The 2 MiB pages of a 6 GiB branch, so expanded, were
// 1.5 million bindings, 200 MB that the Sentry's collector scanned, to plan
// and compact back into 6,144 runs, which took a third of a second.
func planGraphCapture(bindings []pgalloc.CapturedPageBinding) ([]graphCaptureGroup, Manifest, []pgalloc.CapturedPageBinding, error) {
	for i := range bindings {
		if bindings[i].Huge {
			groups, manifest, err := planCapturePages(bindings, nil, true)
			if err != errPlanBasePages {
				return groups, manifest, bindings, err
			}
			break
		}
	}
	bindings, huge := expandHugeBindings(bindings)
	groups, manifest, err := planCapturePages(bindings, huge, false)
	return groups, manifest, bindings, err
}

// errPlanBasePages is what planCapturePages returns, planning 2 MiB pages
// whole, if the capture's plan must be one of base pages: if the halves of a
// 2 MiB page share their logical chunks with other pages, or the bindings
// are out of order, which that plan sorts, or invalid, which it reports.
var errPlanBasePages = errors.New("the capture is planned as base pages")

// planCapturePages returns the objects and the manifest of a capture of
// bindings.
//
// If whole is true, the 2 MiB pages that bindings bind are planned whole,
// each half an object of its own, of a logical chunk that holds nothing
// else, or planCapturePages returns errPlanBasePages. If whole is false,
// bindings bind base pages, and huge, if not nil, marks those of base pages
// of 2 MiB pages: each half of one is an object of its own.
func planCapturePages(bindings []pgalloc.CapturedPageBinding, huge []bool, whole bool) ([]graphCaptureGroup, Manifest, error) {
	isHuge := func(index int32) bool { return huge != nil && huge[index] }
	if len(bindings) > math.MaxInt32 {
		return nil, Manifest{}, fmt.Errorf("a capture of %d pages", len(bindings))
	}
	// Visit the bindings in logical chunk, slot and version order. A capture
	// visits memory a resident unit at a time, which lists a chunk's
	// bindings together and in slot order: they are gathered by chunk, in a
	// pass that keeps their order, and only the chunks are sorted, with the
	// bindings of any chunk not listed in order. Sorting all the bindings
	// took most of the plan.
	type captureChunk struct {
		id pgalloc.LogicalChunkID
		// count is the number of the chunk's bindings.
		count int32
		// half is true if the chunk is a half of a 2 MiB page planned whole,
		// which the page's binding is listed in if it is the lower half.
		half bool
	}
	chunkIndexes := make(map[pgalloc.LogicalChunkID]int32)
	var chunks []captureChunk
	chunkOf := make([]int32, len(bindings))
	current := int32(-1)
	for i := range bindings {
		if whole && bindings[i].Huge {
			// Its halves are chunks of their own, the lower and the next.
			if bindings[i].Page.Sequence%(2*PagesPerChunk) != 0 || bindings[i].OldOffset > math.MaxUint64-(hostarch.HugePageSize-hostarch.PageSize) {
				return nil, Manifest{}, errPlanBasePages
			}
			lower, _ := bindings[i].Page.Chunk()
			for half := range uint64(2) {
				id := pgalloc.LogicalChunkID{Allocator: lower.Allocator, Sequence: lower.Sequence + half}
				if _, ok := chunkIndexes[id]; ok {
					return nil, Manifest{}, errPlanBasePages
				}
				chunkIndexes[id] = int32(len(chunks))
				chunks = append(chunks, captureChunk{id: id, half: true})
			}
			chunkOf[i] = int32(len(chunks) - 2)
			chunks[chunkOf[i]].count = 1
			current = -1
			continue
		}
		if id := bindings[i].Chunk; current < 0 || chunks[current].id != id {
			at, ok := chunkIndexes[id]
			if !ok {
				at = int32(len(chunks))
				chunkIndexes[id] = at
				chunks = append(chunks, captureChunk{id: id})
			} else if chunks[at].half {
				return nil, Manifest{}, errPlanBasePages
			}
			current = at
		}
		chunks[current].count++
		chunkOf[i] = current
	}
	sortedChunks := make([]int32, len(chunks))
	for i := range sortedChunks {
		sortedChunks[i] = int32(i)
	}
	slices.SortFunc(sortedChunks, func(a, b int32) int {
		if c := compareAllocator(chunks[a].id.Allocator, chunks[b].id.Allocator); c != 0 {
			return c
		}
		return cmp.Compare(chunks[a].id.Sequence, chunks[b].id.Sequence)
	})
	// next is where each chunk's next binding goes in order.
	next := make([]int32, len(chunks))
	position := int32(0)
	for _, chunk := range sortedChunks {
		next[chunk] = position
		position += chunks[chunk].count
	}
	order := make([]int32, len(bindings))
	for i, chunk := range chunkOf {
		order[next[chunk]] = int32(i)
		next[chunk]++
	}
	compareInChunk := func(a, b int32) int {
		left, right := &bindings[a], &bindings[b]
		if c := cmp.Compare(left.Slot, right.Slot); c != 0 {
			return c
		}
		if c := compareAllocator(left.Version.Allocator, right.Version.Allocator); c != 0 {
			return c
		}
		if c := cmp.Compare(left.Version.Sequence, right.Version.Sequence); c != 0 {
			return c
		}
		return cmp.Compare(left.OldOffset, right.OldOffset)
	}
	for _, chunk := range sortedChunks {
		end := next[chunk]
		if listed := order[end-chunks[chunk].count : end]; !slices.IsSortedFunc(listed, compareInChunk) {
			slices.SortFunc(listed, compareInChunk)
		}
	}
	// Each chunk is an object, or more if its pages are of several versions.
	groups := make([]graphCaptureGroup, 0, len(chunks))
	// objects are the groups of the bindings, by index.
	objects := make([]int32, len(bindings))
	// The order keeps a logical chunk's bindings together, and a page's of
	// one version next to each other: chunkGroups are the groups of the
	// chunk being visited, and previous the binding before.
	var chunkGroups []int
	var previous *pgalloc.CapturedPageBinding
	for _, index := range order {
		binding := &bindings[index]
		if whole && binding.Huge {
			// Its halves are the objects of their chunks, which follow
			// one another; the plan of base pages reports what is invalid.
			if binding.References == 0 || binding.Version.Allocator == (pgalloc.LogicalAllocatorID{}) {
				return nil, Manifest{}, errPlanBasePages
			}
			lower, _ := binding.Page.Chunk()
			objects[index] = int32(len(groups))
			for half := range uint64(2) {
				group := graphCaptureGroup{
					id:      graphCaptureObjectID(uint64(len(groups) + 1)),
					logical: pgalloc.LogicalChunkID{Allocator: lower.Allocator, Sequence: lower.Sequence + half},
					huge:    true,
					version: binding.Version,
					half:    uint8(half + 1),
					whole:   index,
				}
				group.version.Sequence += half * PagesPerChunk
				// It uses every slot.
				for i := range group.used {
					group.used[i] = 0xff
				}
				groups = append(groups, group)
			}
			previous = nil
			continue
		}
		chunk, slot := binding.Page.Chunk()
		if binding.Chunk != chunk || binding.Slot != slot || binding.References == 0 || binding.Version.Allocator == (pgalloc.LogicalAllocatorID{}) {
			return nil, Manifest{}, fmt.Errorf("invalid captured page binding: %+v", *binding)
		}
		if previous == nil || previous.Chunk != binding.Chunk {
			chunkGroups = chunkGroups[:0]
		} else if previous.Page == binding.Page && previous.Version == binding.Version {
			return nil, Manifest{}, fmt.Errorf("captured page %+v repeats version %+v", binding.Page, binding.Version)
		}
		previous = binding
		// A half of a 2 MiB page is a group of its own: one with the
		// version its pages start from.
		hugeBinding := isHuge(index)
		halfVersion := binding.Version
		halfVersion.Sequence -= uint64(binding.Slot)
		groupIndex := -1
		for _, candidate := range chunkGroups {
			group := &groups[candidate]
			if group.huge == hugeBinding && (!hugeBinding || group.version == halfVersion) && !hasBit(&group.used, binding.Slot) {
				groupIndex = candidate
				break
			}
		}
		if groupIndex < 0 {
			groupIndex = len(groups)
			id := graphCaptureObjectID(uint64(groupIndex + 1))
			group := graphCaptureGroup{id: id, logical: binding.Chunk, huge: hugeBinding}
			if hugeBinding {
				group.version = halfVersion
			}
			groups = append(groups, group)
			chunkGroups = append(chunkGroups, groupIndex)
		}
		group := &groups[groupIndex]
		setBit(&group.used, binding.Slot)
		group.bindings = append(group.bindings, index)
		objects[index] = int32(groupIndex)
	}
	manifest, ok := compactPlannedPages(bindings, groups, objects, huge, whole)
	if !ok {
		if whole {
			return nil, Manifest{}, errPlanBasePages
		}
		// compactBindings sorts the pages, or reports the invalid.
		var err error
		manifest, err = compactBindings(len(bindings), func(i int) StoredBinding {
			stored := capturedBinding(bindings[i], groups[objects[i]].id)
			stored.Huge = isHuge(int32(i))
			return stored
		})
		if err != nil {
			return nil, Manifest{}, err
		}
	}
	return groups, manifest, nil
}

// compactPlannedPages is compactBindings of the pages that bindings bind, in
// the objects that planCapturePages plans of them, with huge and whole as it
// takes them: objects are the indexes of the groups of the base pages, and
// of the lower halves of 2 MiB pages planned whole, whose upper halves'
// follow. It compacts the pages in the order a capture lists them, and
// returns false if they are out of order or invalid. Each copied out of the
// capture's bindings at each step, and checked anew, the pages of 1.5 GiB
// took 42 ms.
func compactPlannedPages(bindings []pgalloc.CapturedPageBinding, groups []graphCaptureGroup, objects []int32, huge []bool, whole bool) (Manifest, bool) {
	// page stores the kth page of binding i's 2 MiB page planned whole, in
	// the object of its half, or else binding i's page, as a plan of base
	// pages stores them.
	page := func(i int, k uint64, stored *StoredBinding) {
		if whole && bindings[i].Huge {
			*stored = capturedBinding(bindings[i].BasePage(k), groups[objects[i]+int32(k/PagesPerChunk)].id)
			stored.Huge = true
			return
		}
		*stored = capturedBinding(bindings[i], groups[objects[i]].id)
		stored.Huge = huge != nil && huge[i]
	}
	// The runs are found as the pages are checked, so that the manifest's
	// are allocated at once, as compactBindings allocates them: each from
	// the kth page of binding index.
	type runStart struct {
		index int32
		k     uint16
		pages uint16
	}
	var starts []runStart
	var run ManifestRun
	// stored is the page checked, and previous the one before.
	var pages [2]StoredBinding
	stored, previous := &pages[0], &pages[1]
	for i := range bindings {
		page(i, 0, stored)
		if validateStoredBinding(stored) != nil || (i != 0 && compareBindings(previous, stored) > 0) {
			return Manifest{}, false
		}
		switch {
		case whole && bindings[i].Huge:
			// Each half is a run of its own: it fills its object, which
			// no page before it shares.
			starts = append(starts, runStart{index: int32(i), pages: PagesPerChunk}, runStart{index: int32(i), k: PagesPerChunk, pages: PagesPerChunk})
			run.Pages = PagesPerChunk
			page(i, 2*PagesPerChunk-1, previous)
			continue
		case len(starts) != 0 && runCanAppend(&run, stored):
			run.Pages++
			starts[len(starts)-1].pages++
		default:
			run = newManifestRun(stored)
			starts = append(starts, runStart{index: int32(i), pages: 1})
		}
		stored, previous = previous, stored
	}
	manifest := Manifest{Runs: make([]ManifestRun, len(starts))}
	for i, start := range starts {
		page(int(start.index), uint64(start.k), stored)
		manifest.Runs[i] = newManifestRun(stored)
		manifest.Runs[i].Pages = start.pages
	}
	return manifest, true
}

func writeGraphCaptureUint64(w io.Writer, value uint64) error {
	var data [8]byte
	binary.LittleEndian.PutUint64(data[:], value)
	return writeGraphCaptureBytes(w, data[:])
}

func writeGraphCaptureBytes(w io.Writer, data []byte) error {
	for len(data) != 0 {
		n, err := w.Write(data)
		if err != nil {
			return err
		}
		if n <= 0 || n > len(data) {
			return io.ErrShortWrite
		}
		data = data[n:]
	}
	return nil
}

func readGraphCaptureUint64(r io.Reader) (uint64, error) {
	var data [8]byte
	if _, err := io.ReadFull(r, data[:]); err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint64(data[:]), nil
}

// ImportGraphCapture consumes a direct Sentry capture stream and atomically
// installs its graph roots and bulk objects. Persistent compatibility chunk
// repositories are never involved.
func ImportGraphCapture(r io.Reader, graph *ttcsnapshot.Store, data *ttcsnapshot.LocalDataStore, origin ttcsnapshot.SnapshotID, rootPrefix string) (GraphImportResult, error) {
	return ImportGraphCaptureWithReusableStates(r, graph, data, origin, rootPrefix, nil)
}

// ImportGraphCaptureWithReusableStates imports a capture while limiting
// stable-page reuse to the specified snapshot authority states. Passing nil
// retains the standalone behavior of reusing every live immutable page.
func ImportGraphCaptureWithReusableStates(r io.Reader, graph *ttcsnapshot.Store, data *ttcsnapshot.LocalDataStore, origin ttcsnapshot.SnapshotID, rootPrefix string, reusableStates []ttcsnapshot.SnapshotState) (GraphImportResult, error) {
	return ImportGraphCaptureReusing(r, graph, data, origin, rootPrefix, ttcsnapshot.MemoryReuse{States: reusableStates})
}

// ImportGraphCaptureReusing imports a capture, sharing the pages and tables
// the graph holds of the origins reuse selects.
//
// A filtered capture, from WriteFilteredGraphCapture, needs r to be a two-way
// stream: the import writes to it which pages the graph lacks.
func ImportGraphCaptureReusing(r io.Reader, graph *ttcsnapshot.Store, data *ttcsnapshot.LocalDataStore, origin ttcsnapshot.SnapshotID, rootPrefix string, reuse ttcsnapshot.MemoryReuse) (GraphImportResult, error) {
	return ImportGraphCaptureReporting(r, graph, data, origin, rootPrefix, reuse, nil)
}

// ImportGraphCaptureReporting is ImportGraphCaptureReusing, and tells
// basePages, if it is not nil, how many of the pages the capture maps are base
// pages, not pages of 2 MiB pages, once it has read the capture's manifest and
// before it reads any page. The import holds about 120 bytes for each such
// page until it ends, and as little as that for each half of a 2 MiB page.
func ImportGraphCaptureReporting(r io.Reader, graph *ttcsnapshot.Store, data *ttcsnapshot.LocalDataStore, origin ttcsnapshot.SnapshotID, rootPrefix string, reuse ttcsnapshot.MemoryReuse, basePages func(pages uint64)) (GraphImportResult, error) {
	if r == nil {
		return GraphImportResult{}, errors.New("graph memory capture reader is nil")
	}
	var magic [len(graphCaptureMagic)]byte
	if _, err := io.ReadFull(r, magic[:]); err != nil {
		return GraphImportResult{}, fmt.Errorf("reading graph memory capture header: %w", err)
	}
	var answer io.Writer
	switch magic {
	case graphCaptureMagic:
	case graphCaptureFilteredMagic:
		writer, ok := r.(io.Writer)
		if !ok {
			return GraphImportResult{}, errors.New("a filtered graph memory capture needs a two-way stream")
		}
		answer = writer
	default:
		return GraphImportResult{}, errors.New("invalid graph memory capture magic")
	}
	manifestLength, err := readGraphCaptureUint64(r)
	if err != nil {
		return GraphImportResult{}, fmt.Errorf("reading graph memory manifest length: %w", err)
	}
	objectCount, err := readGraphCaptureUint64(r)
	if err != nil {
		return GraphImportResult{}, fmt.Errorf("reading graph memory object count: %w", err)
	}
	if manifestLength == 0 || manifestLength > maxGraphCaptureManifestBytes {
		return GraphImportResult{}, fmt.Errorf("graph memory manifest length %d is invalid", manifestLength)
	}
	manifestData := make([]byte, int(manifestLength))
	if _, err := io.ReadFull(r, manifestData); err != nil {
		return GraphImportResult{}, fmt.Errorf("reading graph memory manifest: %w", err)
	}
	manifest, err := DecodeManifest(manifestData)
	if err != nil {
		return GraphImportResult{}, fmt.Errorf("decoding graph memory manifest: %w", err)
	}
	wanted := make(map[ID]struct{})
	for _, run := range manifest.Runs {
		wanted[run.Object] = struct{}{}
	}
	if objectCount != uint64(len(wanted)) {
		return GraphImportResult{}, fmt.Errorf("graph memory capture has %d objects, manifest references %d", objectCount, len(wanted))
	}
	if basePages != nil {
		var pages uint64
		for index := range manifest.Runs {
			if run := &manifest.Runs[index]; !run.Huge {
				pages += uint64(run.Pages)
			}
		}
		basePages(pages)
	}
	// carried is every object the stream holds, in the order it holds them:
	// all of them, unless the Sentry is told which it need not send.
	carried := make([]ID, 0, len(wanted))
	for id := range wanted {
		carried = append(carried, id)
	}
	sort.Slice(carried, func(i, j int) bool { return bytes.Compare(carried[i][:], carried[j][:]) < 0 })
	var source captureSource
	if answer != nil {
		source.need = func(objects []ID, slots [][slotBitmapBytes]byte) error {
			data := make([]byte, 0, len(objects)*slotBitmapBytes)
			carried = carried[:0]
			for index, id := range objects {
				data = append(data, slots[index][:]...)
				if slots[index] != ([slotBitmapBytes]byte{}) {
					carried = append(carried, id)
				}
			}
			if err := writeGraphCaptureBytes(answer, data); err != nil {
				return fmt.Errorf("telling the Sentry which memory pages the graph lacks: %w", err)
			}
			return nil
		}
	}
	next := 0
	// Each object is read into room, and its chunk refers to it until the
	// next is read.
	var room captureObjectRoom
	source.chunk = func(expected ID) (Chunk, error) {
		for next < len(carried) {
			id := carried[next]
			next++
			chunk, err := readGraphCaptureObject(r, id, id == expected, &room)
			if err != nil {
				return Chunk{}, err
			}
			if id == expected {
				return chunk, nil
			}
		}
		return Chunk{}, fmt.Errorf("graph memory object %s is missing", expected)
	}
	source.finish = func() error {
		for ; next < len(carried); next++ {
			if _, err := readGraphCaptureObject(r, carried[next], false, nil); err != nil {
				return err
			}
		}
		var trailing [1]byte
		if n, err := r.Read(trailing[:]); n != 0 || err == nil {
			return errors.New("graph memory capture has trailing data")
		} else if !errors.Is(err, io.EOF) {
			return fmt.Errorf("finishing graph memory capture: %w", err)
		}
		return nil
	}
	return importCapture(graph, data, origin, manifest, rootPrefix, source, reuse)
}

// captureObjectRoom is where the objects of a capture stream are read, one
// after another, and the list of each one's pages: that of a 6 GiB branch's
// objects, made for each, was a tenth of the garbage of its import.
type captureObjectRoom struct {
	data  []byte
	pages []Page
}

// readGraphCaptureObject reads the next object of a capture stream, which
// must be expected, and decodes it if decode is set. The object is read into
// room, grown as needed, and the chunk refers to it.
func readGraphCaptureObject(r io.Reader, expected ID, decode bool, room *captureObjectRoom) (Chunk, error) {
	var id ID
	if _, err := io.ReadFull(r, id[:]); err != nil {
		return Chunk{}, fmt.Errorf("reading graph memory object %s identity: %w", expected, err)
	}
	if id != expected {
		return Chunk{}, fmt.Errorf("graph memory object is %s, want %s", id, expected)
	}
	length, err := readGraphCaptureUint64(r)
	if err != nil {
		return Chunk{}, fmt.Errorf("reading graph memory object %s length: %w", id, err)
	}
	if length == 0 || length > maxGraphCaptureObjectBytes {
		return Chunk{}, fmt.Errorf("graph memory object %s length %d is invalid", id, length)
	}
	if !decode {
		if _, err := io.CopyN(io.Discard, r, int64(length)); err != nil {
			return Chunk{}, fmt.Errorf("reading graph memory object %s: %w", id, err)
		}
		return Chunk{}, nil
	}
	if uint64(cap(room.data)) < length {
		room.data = make([]byte, maxGraphCaptureObjectBytes)
	}
	encoded := room.data[:length]
	if _, err := io.ReadFull(r, encoded); err != nil {
		return Chunk{}, fmt.Errorf("reading graph memory object %s: %w", id, err)
	}
	chunk, err := decodeInPlace(encoded, room.pages)
	if err != nil {
		return Chunk{}, fmt.Errorf("decoding graph memory object %s: %w", id, err)
	}
	room.pages = chunk.Pages[:0]
	return chunk, nil
}
