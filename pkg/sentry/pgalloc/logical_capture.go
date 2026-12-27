// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package pgalloc

import (
	"bytes"
	"cmp"
	"container/heap"
	"fmt"
	"math"
	"reflect"
	"sort"

	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/sentry/checkpoint"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
)

// CapturedMemoryRange identifies one branch-reachable MemoryFile range.
type CapturedMemoryRange struct {
	MemoryFile *MemoryFile
	Range      memmap.FileRange
}

// CapturedPageBinding binds one offset in serialized Kernel state to a stable
// logical page and immutable content version. OldOffset is an offset in the
// source MemoryFile; restore may relocate it in the destination MemoryFile.
type CapturedPageBinding struct {
	ResourceID checkpoint.ResourceID
	OldOffset  uint64
	// StreamOffset is the byte offset of this page in SnapshotLayout's packed
	// stream. It is transport-local and is not part of logical identity.
	StreamOffset uint64
	References   uint64
	Page         LogicalPageID
	Version      PageVersionID
	Chunk        LogicalChunkID
	Slot         uint8
	// Huge is true if the binding binds a 2 MiB page whole (see
	// logicalPageInfo.Huge): OldOffset, Page, Version, Chunk and Slot are
	// those of its first base page, which the others follow, and the packed
	// stream holds its 2 MiB from StreamOffset.
	Huge bool
}

// ValidHugePageBinding reports whether b binds a 2 MiB page as one can be:
// at an aligned offset, with identities aligned as a 2 MiB page's are (see
// logicalPageInfo.Huge).
func ValidHugePageBinding(b *CapturedPageBinding) bool {
	return b.Huge && hostarch.IsHugePageAligned(b.OldOffset) && hostarch.IsPageAligned(b.StreamOffset) &&
		b.Page.Sequence%pagesPerHugePage() == 0 && b.Version.Sequence%pagesPerHugePage() == 0 &&
		b.Page.Sequence <= math.MaxUint64-pagesPerHugePage() && b.Version.Sequence <= math.MaxUint64-pagesPerHugePage()
}

// Length returns the number of bytes that b binds.
func (b *CapturedPageBinding) Length() uint64 {
	if b.Huge {
		return hostarch.HugePageSize
	}
	return hostarch.PageSize
}

// BasePageBindings returns bindings with the binding of each 2 MiB page
// replaced by those of its base pages, for a consumer that takes base pages
// only. It returns bindings itself if they bind no 2 MiB page.
func BasePageBindings(bindings []CapturedPageBinding) []CapturedPageBinding {
	huge := 0
	for i := range bindings {
		if bindings[i].Huge {
			huge++
		}
	}
	if huge == 0 {
		return bindings
	}
	result := make([]CapturedPageBinding, 0, len(bindings)+huge*int(pagesPerHugePage()-1))
	for i := range bindings {
		if !bindings[i].Huge {
			result = append(result, bindings[i])
			continue
		}
		for k := uint64(0); k < pagesPerHugePage(); k++ {
			result = append(result, bindings[i].BasePage(k))
		}
	}
	return result
}

// BasePage returns the binding of base page k of the 2 MiB page that b binds
// whole, as BasePageBindings replaces b with it.
func (b *CapturedPageBinding) BasePage(k uint64) CapturedPageBinding {
	page := *b
	page.Huge = false
	page.OldOffset += k * hostarch.PageSize
	page.StreamOffset += k * hostarch.PageSize
	page.Page.Sequence += k
	page.Version.Sequence += k
	page.Chunk, page.Slot = page.Page.Chunk()
	return page
}

// CapturedMemoryLayout is the exact branch-reachable byte layout pinned for a
// remote fork or dehydration. Regions contain each physical source page once;
// Bindings retain the number of serialized owners of that page.
type CapturedMemoryLayout struct {
	Regions  []RemoteSnapshotRegion
	Bindings []CapturedPageBinding
}

// ChunkOrdered returns an equivalent layout whose packed stream keeps every
// residency unit contiguous: each 2 MiB page, and the base pages of each
// logical 1 MiB chunk that InstallRemoteBindings installs together. Physical
// MemoryFile offsets are unrelated to logical page allocation order after
// CoW, so the ordinary address-ordered layout cannot provide this property.
// Live remote readers require it to load and publish a unit atomically, and
// its regions name their units, so that a snapshot of them pushes whole units
// (see RemoteSnapshot.AtomicPushRanges).
func (l CapturedMemoryLayout) ChunkOrdered() (CapturedMemoryLayout, error) {
	files := make(map[checkpoint.ResourceID]*MemoryFile)
	for _, region := range l.Regions {
		resource := region.File.ResourceID()
		if previous := files[resource]; previous != nil && previous != region.File {
			return CapturedMemoryLayout{}, fmt.Errorf("captured resource %s refers to multiple MemoryFiles", resource)
		}
		files[resource] = region.File
	}
	ordered, err := chunkOrderRuns(files, capturedBindingRuns(l.Bindings))
	if err != nil {
		return CapturedMemoryLayout{}, err
	}
	return CapturedMemoryLayout{Regions: ordered.Regions, Bindings: ordered.Bindings()}, nil
}

// ChunkOrderedLayout is a CapturedMemoryLayout in chunk order (see
// CapturedMemoryLayout.ChunkOrdered) that makes its bindings when asked for
// them. It holds them as runs of bindings that follow each other, as a
// capture binds a branch's pages: a few runs for pages written once, where
// a branch of 2 GiB of base pages has 524,288 bindings.
type ChunkOrderedLayout struct {
	// Regions are the layout's regions, as CapturedMemoryLayout.ChunkOrdered
	// returns them.
	Regions []RemoteSnapshotRegion

	// runs are the layout's bindings, in the order the capture made them.
	runs []capturedBindingRun
	// segments are the bindings of runs in chunk order.
	segments []chunkOrderSegment
	// bindings is the number of the layout's bindings.
	bindings int
}

// Len returns the number of the layout's bindings.
func (l *ChunkOrderedLayout) Len() int {
	return l.bindings
}

// Bindings returns the layout's bindings, in chunk order, as
// CapturedMemoryLayout.ChunkOrdered returns them. It makes them from l alone,
// which holds the identities of the pages that its capture bound as they were
// then, so it may be called once the capture's Kernel runs again.
func (l *ChunkOrderedLayout) Bindings() []CapturedPageBinding {
	bindings := make([]CapturedPageBinding, l.bindings)
	next := bindings
	for _, segment := range l.segments {
		l.runs[segment.run].fill(next[:segment.count], segment.first, segment.streamOffset)
		next = next[segment.count:]
	}
	return bindings
}

// capturedBindingRun is a run of bindings that follow each other: each after
// the first binds the base page after the page of the one before it, at the
// next offset of their MemoryFile and of the packed stream, and with the next
// sequences of their logical page and version. A 2 MiB page's binding is a
// run alone.
type capturedBindingRun struct {
	// first is the run's first binding.
	first CapturedPageBinding
	// count is the number of the run's bindings.
	count int
}

// at returns the run's binding i.
func (r *capturedBindingRun) at(i int) CapturedPageBinding {
	b := r.first
	if i != 0 {
		delta := uint64(i)
		b.OldOffset += delta * hostarch.PageSize
		b.StreamOffset += delta * hostarch.PageSize
		b.Page.Sequence += delta
		b.Version.Sequence += delta
		b.Chunk, b.Slot = b.Page.Chunk()
	}
	return b
}

// fill sets bindings, which are zero, to the run's bindings from its binding
// first on, in the packed stream from streamOffset.
func (r *capturedBindingRun) fill(bindings []CapturedPageBinding, first int, streamOffset uint64) {
	if len(bindings) == 0 {
		return
	}
	if first == 0 {
		bindings[0] = r.first
		bindings[0].StreamOffset = streamOffset
		bindings = bindings[1:]
		first, streamOffset = 1, streamOffset+r.first.Length()
	}
	// The rest bind base pages, each the page after the one before it. A
	// zero ResourceID, a branch MemoryFile's, is left as it is.
	resource := r.first.ResourceID
	setResource := resource != (checkpoint.ResourceID{})
	references := r.first.References
	delta := uint64(first)
	oldOffset := r.first.OldOffset + delta*hostarch.PageSize
	page, version := r.first.Page, r.first.Version
	page.Sequence += delta
	version.Sequence += delta
	for i := range bindings {
		b := &bindings[i]
		if setResource {
			b.ResourceID = resource
		}
		b.OldOffset = oldOffset
		b.StreamOffset = streamOffset
		b.References = references
		b.Page = page
		b.Version = version
		b.Chunk, b.Slot = page.Chunk()
		oldOffset += hostarch.PageSize
		streamOffset += hostarch.PageSize
		page.Sequence++
		version.Sequence++
	}
}

// takes reports whether b is the binding after the run's last, as at makes
// it: of the base page of the same MemoryFile at the next offset, with as many
// references, at the next offset of the packed stream, with the next
// sequences of the last's logical page and version, whose logical chunk and
// slot are b's. A run's bindings are in chunk order, so its pages' sequences
// do not wrap around.
func (r *capturedBindingRun) takes(b *CapturedPageBinding) bool {
	first := &r.first
	n := uint64(r.count)
	if first.Huge || b.Huge || b.ResourceID != first.ResourceID || b.References != first.References ||
		b.Page.Allocator != first.Page.Allocator || b.Version.Allocator != first.Version.Allocator ||
		b.Page.Sequence <= first.Page.Sequence || b.Page.Sequence-first.Page.Sequence != n ||
		b.Version.Sequence-first.Version.Sequence != n ||
		b.OldOffset-first.OldOffset != n*hostarch.PageSize || b.StreamOffset-first.StreamOffset != n*hostarch.PageSize {
		return false
	}
	chunk, slot := b.Page.Chunk()
	return b.Chunk == chunk && b.Slot == slot
}

// capturedBindingRuns returns bindings as runs, in their order: each binding
// in the run before it if that takes it (see capturedBindingRun.takes).
func capturedBindingRuns(bindings []CapturedPageBinding) []capturedBindingRun {
	var runs []capturedBindingRun
	for i := range bindings {
		runs = appendCapturedBindingRun(runs, capturedBindingRun{first: bindings[i], count: 1})
	}
	return runs
}

// appendCapturedBindingRun appends run to runs: to their last run, if it
// takes run's first binding (see capturedBindingRun.takes).
func appendCapturedBindingRun(runs []capturedBindingRun, run capturedBindingRun) []capturedBindingRun {
	if n := len(runs); n != 0 && runs[n-1].takes(&run.first) {
		runs[n-1].count += run.count
		return runs
	}
	return append(runs, run)
}

// chunkOrderSegment is count bindings of runs[run], from its binding first on,
// that follow each other in chunk order, in the packed stream from
// streamOffset.
type chunkOrderSegment struct {
	run, first, count int
	streamOffset      uint64
}

// chunkOrderCursor is a run in a chunkOrderHeap: next is the index of its
// next binding to order, and head is that binding.
type chunkOrderCursor struct {
	run, next int
	head      CapturedPageBinding
}

// chunkOrderHeap holds runs by their next bindings, in chunk order.
type chunkOrderHeap []chunkOrderCursor

func (h chunkOrderHeap) Len() int { return len(h) }

func (h chunkOrderHeap) Less(i, j int) bool {
	return compareChunkOrder(&h[i].head, &h[j].head) < 0
}

func (h chunkOrderHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }

func (h *chunkOrderHeap) Push(x any) { *h = append(*h, x.(chunkOrderCursor)) }

func (h *chunkOrderHeap) Pop() any {
	old := *h
	x := old[len(old)-1]
	*h = old[:len(old)-1]
	return x
}

// chunkOrderSegments returns the bindings of runs, each in chunk order, in
// chunk order: as segments of runs, each of the bindings of a run that come
// before the next of any other run's. Bindings equal in chunk order bind a
// page twice, which chunkOrderRuns refuses, so their order does not matter.
func chunkOrderSegments(runs []capturedBindingRun) []chunkOrderSegment {
	h := make(chunkOrderHeap, 0, len(runs))
	for i := range runs {
		if runs[i].count != 0 {
			h = append(h, chunkOrderCursor{run: i, head: runs[i].first})
		}
	}
	heap.Init(&h)
	var segments []chunkOrderSegment
	for len(h) != 0 {
		c := &h[0]
		r := &runs[c.run]
		take := r.count - c.next
		if len(h) > 1 {
			// The next binding of the other runs that comes first.
			other := &h[1]
			if len(h) > 2 && h.Less(2, 1) {
				other = &h[2]
			}
			// The run's next bindings that come before it, of which its
			// next does.
			lo, hi := 1, take
			for lo < hi {
				mid := int(uint(lo+hi) >> 1)
				if b := r.at(c.next + mid); compareChunkOrder(&b, &other.head) < 0 {
					lo = mid + 1
				} else {
					hi = mid
				}
			}
			take = lo
		}
		segments = append(segments, chunkOrderSegment{run: c.run, first: c.next, count: take})
		if c.next += take; c.next == r.count {
			heap.Pop(&h)
		} else {
			c.head = r.at(c.next)
			heap.Fix(&h, 0)
		}
	}
	return segments
}

// chunkOrderRuns returns the layout of the bindings of runs in chunk order
// (see CapturedMemoryLayout.ChunkOrdered), whose regions are of the
// MemoryFiles that files names.
func chunkOrderRuns(files map[checkpoint.ResourceID]*MemoryFile, runs []capturedBindingRun) (ChunkOrderedLayout, error) {
	layout := ChunkOrderedLayout{runs: runs, segments: chunkOrderSegments(runs)}
	// The residency units, as InstallRemoteBindings forms them: a 2 MiB
	// page alone; base pages by logical chunk, in a further instance of the
	// chunk from a page whose slot the current one holds. In chunk order the
	// base pages of a chunk come together, after the 2 MiB pages, and by
	// slot, so the current instance holds a page's slot exactly when the
	// page before it has that slot.
	type unit struct {
		chunk    LogicalChunkID
		instance uint32
	}
	addRegion := func(file *MemoryFile, pages memmap.FileRange, key unit) {
		if n := len(layout.Regions); n != 0 {
			last := &layout.Regions[n-1]
			if last.File == file && last.Range.End == pages.Start && last.LogicalChunk == key.chunk && last.LogicalChunkInstance == key.instance {
				last.Range.End = pages.End
				return
			}
		}
		layout.Regions = append(layout.Regions, RemoteSnapshotRegion{
			ID: RemoteRegionID(len(layout.Regions) + 1), File: file, Range: pages,
			LogicalChunked: true, LogicalChunk: key.chunk, LogicalChunkInstance: key.instance,
		})
	}
	// previous is the binding before the next segment's first, if any.
	var previous CapturedPageBinding
	hasPrevious := false
	var instance uint32
	hugeInstance := uint32(1 << 31)
	var streamOffset uint64
	// A family's bindings mostly name one MemoryFile, so a run's is looked up
	// only when it differs from the last one's.
	var lastResource checkpoint.ResourceID
	var lastFile *MemoryFile
	for i := range layout.segments {
		segment := &layout.segments[i]
		run := &runs[segment.run]
		binding := run.at(segment.first)
		file := lastFile
		if file == nil || binding.ResourceID != lastResource {
			if file = files[binding.ResourceID]; file == nil {
				return ChunkOrderedLayout{}, fmt.Errorf("captured binding %s:%#x has no MemoryFile", binding.ResourceID, binding.OldOffset)
			}
			lastResource, lastFile = binding.ResourceID, file
		}
		// A branch may legitimately contain multiple content versions of one
		// logical page. For example, two MAP_PRIVATE aliases initially share a
		// page and then diverge through CoW. Chunk assembly deliberately places
		// those versions in separate immutable objects. Only an identical
		// page-version pair is ambiguous here: it would cause the same immutable
		// version to have two physical stream sources. The pages of a run
		// differ, so only a segment's first binding can repeat the binding
		// before it.
		if hasPrevious && binding.Page == previous.Page && binding.Version == previous.Version {
			return ChunkOrderedLayout{}, fmt.Errorf("captured logical page %+v repeats version %+v", binding.Page, binding.Version)
		}
		segment.streamOffset = streamOffset
		layout.bindings += segment.count
		if binding.Huge {
			addRegion(file, memmap.FileRange{Start: binding.OldOffset, End: binding.OldOffset + binding.Length()}, unit{chunk: binding.Chunk, instance: hugeInstance})
			hugeInstance++
			streamOffset += binding.Length()
			previous, hasPrevious = binding, true
			continue
		}
		// The segment's base pages, a logical chunk's at a time: those of a
		// chunk follow each other in their MemoryFile and are of one unit.
		for done := 0; done < segment.count; {
			first := run.at(segment.first + done)
			n := min(segment.count-done, logicalPagesPerChunk-int(first.Slot))
			if !hasPrevious || previous.Huge || previous.Chunk != first.Chunk {
				instance = 0
			} else if previous.Slot == first.Slot {
				instance++
			}
			addRegion(file, memmap.FileRange{Start: first.OldOffset, End: first.OldOffset + uint64(n)*hostarch.PageSize}, unit{chunk: first.Chunk, instance: instance})
			done += n
			previous, hasPrevious = run.at(segment.first+done-1), true
		}
		streamOffset += uint64(segment.count) * hostarch.PageSize
	}
	return layout, nil
}

// compareChunkOrder orders bindings as ChunkOrdered does: 2 MiB pages first,
// then base pages by logical chunk and slot, then by version, MemoryFile and
// offset.
func compareChunkOrder(left, right *CapturedPageBinding) int {
	// 2 MiB pages come first, so that they leave the base pages of each
	// logical chunk together.
	if left.Huge != right.Huge {
		if left.Huge {
			return -1
		}
		return 1
	}
	if left.Chunk.Allocator != right.Chunk.Allocator {
		return bytes.Compare(left.Chunk.Allocator[:], right.Chunk.Allocator[:])
	}
	if c := cmp.Compare(left.Chunk.Sequence, right.Chunk.Sequence); c != 0 {
		return c
	}
	if c := cmp.Compare(left.Slot, right.Slot); c != 0 {
		return c
	}
	if left.Version.Allocator != right.Version.Allocator {
		return bytes.Compare(left.Version.Allocator[:], right.Version.Allocator[:])
	}
	if c := cmp.Compare(left.Version.Sequence, right.Version.Sequence); c != 0 {
		return c
	}
	if left.ResourceID != right.ResourceID {
		return cmp.Compare(left.ResourceID.String(), right.ResourceID.String())
	}
	return cmp.Compare(left.OldOffset, right.OldOffset)
}

type capturedReferencedRange struct {
	range_     memmap.FileRange
	references uint64
}

// MemoryRangeCapture accumulates the exact MemoryFile ranges reachable from a
// single Kernel state graph. It is intentionally independent of MemoryFile's
// allocator-wide reference counts, which may include sibling branches.
//
// A capture is built while its Kernel is paused and is not goroutine-safe.
type MemoryRangeCapture struct {
	files  []*MemoryFile
	ranges map[*MemoryFile][]memmap.FileRange
	owners map[any]map[capturedOwnerRange]struct{}
}

type capturedOwnerRange struct {
	file       *MemoryFile
	start, end uint64
}

// NewMemoryRangeCapture creates an empty branch-scoped memory capture.
func NewMemoryRangeCapture() *MemoryRangeCapture {
	return &MemoryRangeCapture{
		ranges: make(map[*MemoryFile][]memmap.FileRange),
		owners: make(map[any]map[capturedOwnerRange]struct{}),
	}
}

// Record includes fr in the state graph's references to mf. Overlapping and
// adjacent ranges are coalesced when Ranges or Bindings is called.
func (c *MemoryRangeCapture) Record(mf *MemoryFile, fr memmap.FileRange) error {
	if c == nil || mf == nil {
		return fmt.Errorf("memory range capture and MemoryFile must be non-nil")
	}
	if !fr.WellFormed() || fr.Length() == 0 || !hostarch.IsPageAligned(fr.Start) || !hostarch.IsPageAligned(fr.End) {
		return fmt.Errorf("invalid captured MemoryFile range %v", fr)
	}
	if _, ok := c.ranges[mf]; !ok {
		c.files = append(c.files, mf)
	}
	c.ranges[mf] = append(c.ranges[mf], fr)
	return nil
}

// RecordOwned records a range directly owned by one serialized object. The
// same object may be reached through several graph paths (for example a socket
// FD and its mmap VMA); duplicate owner/range pairs count only once. Distinct
// owners of the same pages continue to contribute distinct references.
func (c *MemoryRangeCapture) RecordOwned(owner any, mf *MemoryFile, fr memmap.FileRange) error {
	if owner == nil || !reflect.TypeOf(owner).Comparable() {
		return fmt.Errorf("memory range owner %T is nil or not comparable", owner)
	}
	key := capturedOwnerRange{file: mf, start: fr.Start, end: fr.End}
	ranges := c.owners[owner]
	if ranges == nil {
		ranges = make(map[capturedOwnerRange]struct{})
		c.owners[owner] = ranges
	}
	if _, ok := ranges[key]; ok {
		return nil
	}
	if err := c.Record(mf, fr); err != nil {
		return err
	}
	ranges[key] = struct{}{}
	return nil
}

func mergeCapturedRanges(ranges []memmap.FileRange) []memmap.FileRange {
	sorted := append([]memmap.FileRange(nil), ranges...)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Start != sorted[j].Start {
			return sorted[i].Start < sorted[j].Start
		}
		return sorted[i].End < sorted[j].End
	})
	merged := make([]memmap.FileRange, 0, len(sorted))
	for _, fr := range sorted {
		if len(merged) == 0 || merged[len(merged)-1].End < fr.Start {
			merged = append(merged, fr)
			continue
		}
		if fr.End > merged[len(merged)-1].End {
			merged[len(merged)-1].End = fr.End
		}
	}
	return merged
}

func referencedCapturedRanges(ranges []memmap.FileRange) []capturedReferencedRange {
	type event struct {
		offset uint64
		delta  int64
	}
	events := make([]event, 0, 2*len(ranges))
	for _, fr := range ranges {
		events = append(events, event{offset: fr.Start, delta: 1}, event{offset: fr.End, delta: -1})
	}
	sort.Slice(events, func(i, j int) bool { return events[i].offset < events[j].offset })
	var result []capturedReferencedRange
	var references int64
	var previous uint64
	for i := 0; i < len(events); {
		offset := events[i].offset
		if references > 0 && previous < offset {
			result = append(result, capturedReferencedRange{
				range_:     memmap.FileRange{Start: previous, End: offset},
				references: uint64(references),
			})
		}
		for i < len(events) && events[i].offset == offset {
			references += events[i].delta
			i++
		}
		if references < 0 {
			panic("negative captured MemoryFile reference count")
		}
		previous = offset
	}
	if references != 0 {
		panic("unbalanced captured MemoryFile reference count")
	}
	return result
}

// Ranges returns a detached, coalesced snapshot of all recorded ranges.
func (c *MemoryRangeCapture) Ranges() []CapturedMemoryRange {
	if c == nil {
		return nil
	}
	var result []CapturedMemoryRange
	for _, mf := range c.files {
		for _, fr := range mergeCapturedRanges(c.ranges[mf]) {
			result = append(result, CapturedMemoryRange{MemoryFile: mf, Range: fr})
		}
	}
	return result
}

// Bindings resolves all recorded ranges to page identities, a binding for each
// base page. It fails if any byte in a recorded range is no longer backed by
// an allocated logical page; callers must keep the source Kernel paused until
// a snapshot pins the ranges.
func (c *MemoryRangeCapture) Bindings() ([]CapturedPageBinding, error) {
	return c.bindings(false)
}

// bindings is Bindings, but with one binding for each 2 MiB page that the
// recorded ranges hold whole, if huge, whose References is the most that any
// of its base pages has.
func (c *MemoryRangeCapture) bindings(huge bool) ([]CapturedPageBinding, error) {
	runs, err := c.bindingRuns(huge)
	if err != nil {
		return nil, err
	}
	count := 0
	for i := range runs {
		count += runs[i].count
	}
	bindings := make([]CapturedPageBinding, count)
	next := bindings
	for i := range runs {
		runs[i].fill(next[:runs[i].count], 0, runs[i].first.StreamOffset)
		next = next[runs[i].count:]
	}
	return bindings, nil
}

// bindingRuns returns the bindings that bindings returns, in its order, as
// runs.
func (c *MemoryRangeCapture) bindingRuns(huge bool) ([]capturedBindingRun, error) {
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
	// The 2 MiB pages that the recorded ranges of each file hold whole, in
	// order, if huge: each is bound once.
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
		}
	}
	var runs []capturedBindingRun
	for _, mf := range c.files {
		resource := mf.ResourceID()
		// The stream ranges of mf are sorted and disjoint, and its referenced
		// ranges are visited in ascending order, so the stream range of each
		// page is at or after the previous page's.
		ranges := streamRanges[mf]
		index := 0
		// The index in runs of the binding of each 2 MiB page that has one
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
							runs[i].first.References = max(runs[i].first.References, referenced.references)
						} else {
							first := (off - page.Start) / hostarch.PageSize
							pageID.Sequence -= first
							versionID.Sequence -= first
							chunkID, slot := pageID.Chunk()
							hugeBindings[page.Start] = len(runs)
							runs = append(runs, capturedBindingRun{
								first: CapturedPageBinding{
									ResourceID:   resource,
									OldOffset:    page.Start,
									StreamOffset: ranges[index].start + page.Start - ranges[index].range_.Start,
									References:   referenced.references,
									Page:         pageID,
									Version:      versionID,
									Chunk:        chunkID,
									Slot:         slot,
									Huge:         true,
								},
								count: 1,
							})
						}
						off = min(page.End, run.Range.End)
						continue
					}
					// The base pages from off to the end of the run, or to
					// the next 2 MiB page. The run is of a referenced range,
					// which is of one stream range, a range of the coalesced
					// recorded ones.
					end := run.Range.End
					if hugeIndex < len(hugePages) {
						end = min(end, hugePages[hugeIndex].Start)
					}
					chunkID, slot := pageID.Chunk()
					runs = appendCapturedBindingRun(runs, capturedBindingRun{
						first: CapturedPageBinding{
							ResourceID:   resource,
							OldOffset:    off,
							StreamOffset: ranges[index].start + off - ranges[index].range_.Start,
							References:   referenced.references,
							Page:         pageID,
							Version:      versionID,
							Chunk:        chunkID,
							Slot:         slot,
						},
						count: int((end - off) / hostarch.PageSize),
					})
					off = end
				}
				cursor = run.Range.End
			}
			if cursor != capturedRange.End {
				return nil, fmt.Errorf("captured MemoryFile range %v has no logical page at offset %#x", capturedRange, cursor)
			}
		}
	}
	return runs, nil
}

// SnapshotLayout returns the regions and page bindings needed to pin exactly
// this capture, a binding for each base page. It does not acquire references;
// pass Regions to NewRemoteSnapshot or NewRemoteSnapshots while the source
// remains paused.
func (c *MemoryRangeCapture) SnapshotLayout() (CapturedMemoryLayout, error) {
	return c.snapshotLayout(false)
}

// HugePageSnapshotLayout is SnapshotLayout, but with one binding for each 2
// MiB page that the capture holds whole, for a consumer that installs 2 MiB
// pages whole.
func (c *MemoryRangeCapture) HugePageSnapshotLayout() (CapturedMemoryLayout, error) {
	return c.snapshotLayout(true)
}

// ChunkOrderedHugePageLayout is HugePageSnapshotLayout in chunk order (see
// CapturedMemoryLayout.ChunkOrdered), which makes its bindings when asked for
// them (see ChunkOrderedLayout.Bindings): a remote fork pins its regions while
// its source is paused, and needs its bindings, one for each base page, only
// after the source runs again.
func (c *MemoryRangeCapture) ChunkOrderedHugePageLayout() (ChunkOrderedLayout, error) {
	runs, err := c.bindingRuns(true)
	if err != nil {
		return ChunkOrderedLayout{}, err
	}
	files := make(map[checkpoint.ResourceID]*MemoryFile, len(c.files))
	for _, mf := range c.files {
		resource := mf.ResourceID()
		if previous := files[resource]; previous != nil && previous != mf {
			return ChunkOrderedLayout{}, fmt.Errorf("captured resource %s refers to multiple MemoryFiles", resource)
		}
		files[resource] = mf
	}
	return chunkOrderRuns(files, runs)
}

func (c *MemoryRangeCapture) snapshotLayout(huge bool) (CapturedMemoryLayout, error) {
	bindings, err := c.bindings(huge)
	if err != nil {
		return CapturedMemoryLayout{}, err
	}
	ranges := c.Ranges()
	regions := make([]RemoteSnapshotRegion, len(ranges))
	for i, captured := range ranges {
		regions[i] = RemoteSnapshotRegion{
			ID:    RemoteRegionID(i + 1),
			File:  captured.MemoryFile,
			Range: captured.Range,
		}
	}
	return CapturedMemoryLayout{Regions: regions, Bindings: bindings}, nil
}
