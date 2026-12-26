// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package pgalloc

import (
	"bytes"
	"cmp"
	"fmt"
	"math"
	"reflect"
	"slices"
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
// (see RemoteSnapshot.AtomicPushRanges). It orders l.Bindings in place where
// it can, so l is not to be used after.
func (l CapturedMemoryLayout) ChunkOrdered() (CapturedMemoryLayout, error) {
	files := make(map[checkpoint.ResourceID]*MemoryFile)
	for _, region := range l.Regions {
		resource := region.File.ResourceID()
		if previous := files[resource]; previous != nil && previous != region.File {
			return CapturedMemoryLayout{}, fmt.Errorf("captured resource %s refers to multiple MemoryFiles", resource)
		}
		files[resource] = region.File
	}
	ordered := CapturedMemoryLayout{Bindings: sortChunkOrder(l.Bindings)}
	var previousPage LogicalPageID
	var previousVersion PageVersionID
	var streamOffset uint64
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
	var instance uint32
	hugeInstance := uint32(1 << 31)
	// A family's bindings mostly name one MemoryFile, so a binding's is
	// looked up only when it differs from the last one's.
	var lastResource checkpoint.ResourceID
	var lastFile *MemoryFile
	for i := range ordered.Bindings {
		binding := &ordered.Bindings[i]
		file := lastFile
		if file == nil || binding.ResourceID != lastResource {
			file = files[binding.ResourceID]
			if file == nil {
				return CapturedMemoryLayout{}, fmt.Errorf("captured binding %s:%#x has no MemoryFile", binding.ResourceID, binding.OldOffset)
			}
			lastResource, lastFile = binding.ResourceID, file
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
			if i == 0 || ordered.Bindings[i-1].Huge || ordered.Bindings[i-1].Chunk != binding.Chunk {
				instance = 0
			} else if ordered.Bindings[i-1].Slot == binding.Slot {
				instance++
			}
			key.instance = instance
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

// sortChunkOrder orders bindings in chunk order (see compareChunkOrder) and
// returns them. Bindings equal in chunk order bind one page twice, which
// ChunkOrdered refuses, so their order does not matter.
//
// A capture binds pages in the order of their offsets, which their logical
// order mostly follows, so its bindings come in a few runs in chunk order:
// nearly all of them in long runs that follow each other in chunk order too,
// split by the few pages rewritten since they were first written. Their
// bindings move once at most, many together, and the others are set aside,
// sorted and put back between them: bindings are ordered in place, without
// a copy of them all (71 MB for 2 GiB of base pages). Bindings that are not
// in such an order are sorted into a new slice, their runs merged pairwise,
// as a merge sort does, whatever their number.
func sortChunkOrder(bindings []CapturedPageBinding) []CapturedPageBinding {
	// The start of each run, then the end of the last.
	bounds := []int{0}
	for i := 1; i < len(bindings); i++ {
		if compareChunkOrder(&bindings[i], &bindings[i-1]) < 0 {
			bounds = append(bounds, i)
		}
	}
	bounds = append(bounds, len(bindings))
	if len(bounds) <= 2 || sortKeptChunkOrderRuns(bindings, bounds) {
		return bindings
	}
	order := make([]int32, len(bindings))
	for i := range order {
		order[i] = int32(i)
	}
	sorted := make([]CapturedPageBinding, len(bindings))
	for i, index := range mergeChunkOrderRuns(bindings, order, bounds) {
		sorted[i] = bindings[index]
	}
	return sorted
}

// maxKeptChunkOrderRuns is the most runs in chunk order, the longest, that
// sortKeptChunkOrderRuns considers keeping in place.
const maxKeptChunkOrderRuns = 64

// maxChunkOrderTrim is the most bindings that chunkOrderTrims drops from the
// end of a run while it also drops some from the start of the next.
const maxChunkOrderTrim = 16

// chunkOrderRun is bindings[start:end] of a slice of bindings in chunk order.
type chunkOrderRun struct {
	start, end int
}

// sortKeptChunkOrderRuns orders bindings, which come in the runs in chunk
// order that bounds delimit, in place, and reports true, if three quarters
// of them or more are in a chain of runs that follow each other in chunk
// order but for a few bindings at their ends, as a page rewritten since a
// capture's pages were first written can be bound next to them. It keeps
// the longest such chain of the longest runs, and sets aside the other
// bindings, sorts them and puts them back between the kept ones.
func sortKeptChunkOrderRuns(bindings []CapturedPageBinding, bounds []int) bool {
	runs := make([]chunkOrderRun, len(bounds)-1)
	for i := range runs {
		runs[i] = chunkOrderRun{start: bounds[i], end: bounds[i+1]}
	}
	candidates := runs
	if len(runs) > maxKeptChunkOrderRuns {
		candidates = slices.Clone(runs)
		slices.SortFunc(candidates, func(a, b chunkOrderRun) int { return cmp.Compare(b.end-b.start, a.end-a.start) })
		candidates = candidates[:maxKeptChunkOrderRuns]
		slices.SortFunc(candidates, func(a, b chunkOrderRun) int { return cmp.Compare(a.start, b.start) })
	}
	// kept[i] is the number of bindings that the longest chain of candidates
	// ending with candidate i keeps, all of i but its first head[i];
	// previous[i] is the candidate before i in that chain, or -1, of which it
	// keeps those that its own chain does but the last tail[i].
	kept := make([]int, len(candidates))
	head := make([]int, len(candidates))
	previous := make([]int, len(candidates))
	tail := make([]int, len(candidates))
	longest := 0
	for i, c := range candidates {
		length := c.end - c.start
		kept[i], head[i], previous[i], tail[i] = length, 0, -1, 0
		for k, before := range candidates[:i] {
			gain := kept[k] + length - kept[i]
			if gain <= 0 {
				continue
			}
			if compareChunkOrder(&bindings[before.end-1], &bindings[c.start]) <= 0 {
				kept[i], head[i], previous[i], tail[i] = kept[k]+length, 0, k, 0
			} else if t, h, ok := chunkOrderTrims(bindings, before, c, head[k], gain); ok {
				kept[i], head[i], previous[i], tail[i] = kept[k]+length-t-h, h, k, t
			}
		}
		if kept[i] > kept[longest] {
			longest = i
		}
	}
	aside := len(bindings) - kept[longest]
	if aside > len(bindings)/4 {
		return false
	}
	var chain []chunkOrderRun
	for i, drop := longest, 0; i >= 0; i = previous[i] {
		chain = append(chain, chunkOrderRun{start: candidates[i].start + head[i], end: candidates[i].end - drop})
		drop = tail[i]
	}
	slices.Reverse(chain)

	// The bindings set aside, in chunk order.
	order := make([]int32, 0, aside)
	asideBounds := []int{0}
	next := 0
	for _, r := range runs {
		pieces := [2]chunkOrderRun{r}
		if next < len(chain) && chain[next].start >= r.start && chain[next].end <= r.end {
			pieces = [2]chunkOrderRun{{start: r.start, end: chain[next].start}, {start: chain[next].end, end: r.end}}
			next++
		}
		for _, piece := range pieces {
			if piece.start == piece.end {
				continue
			}
			for i := piece.start; i < piece.end; i++ {
				order = append(order, int32(i))
			}
			asideBounds = append(asideBounds, len(order))
		}
	}
	set := make([]CapturedPageBinding, aside)
	for i, index := range mergeChunkOrderRuns(bindings, order, asideBounds) {
		set[i] = bindings[index]
	}

	// before[j] is the number of kept bindings that set[j] follows in chunk
	// order. Set-aside bindings are in chunk order, so each follows those
	// that the one before it follows: they are found from there, galloping
	// and then by binary search.
	before := make([]int, len(set))
	k, lo, rank := 0, chain[0].start, 0
	for j := range set {
		x := &set[j]
		for k < len(chain) && compareChunkOrder(&bindings[chain[k].end-1], x) < 0 {
			rank += chain[k].end - chain[k].start
			if k++; k < len(chain) {
				lo = chain[k].start
			}
		}
		if k == len(chain) {
			before[j] = rank
			continue
		}
		// x precedes the last kept binding of chain[k], and follows those
		// before lo.
		last := chain[k].end - 1
		hi := last
		for step := 1; lo+step-1 < last; step *= 2 {
			if compareChunkOrder(&bindings[lo+step-1], x) >= 0 {
				hi = lo + step - 1
				break
			}
			lo += step
		}
		for lo < hi {
			if mid := int(uint(lo+hi) >> 1); compareChunkOrder(&bindings[mid], x) < 0 {
				lo = mid + 1
			} else {
				hi = mid
			}
		}
		before[j] = rank + lo - chain[k].start
	}

	// A kept binding's place is after the kept and set-aside bindings that
	// precede it, so the kept bindings of a run between two set-aside ones'
	// places move together, by as much: those that move toward the start
	// first, from the start, then those that move toward the end, from the
	// end, so that none moves onto one yet to move.
	type move struct {
		from, to, length int
	}
	var moves []move
	j := 0
	rank = 0
	for _, r := range chain {
		for p := r.start; p < r.end; {
			for j < len(before) && before[j] <= rank+p-r.start {
				j++
			}
			end := r.end
			if j < len(before) {
				end = min(end, r.start+before[j]-rank)
			}
			moves = append(moves, move{from: p, to: rank + p - r.start + j, length: end - p})
			p = end
		}
		rank += r.end - r.start
	}
	for _, m := range moves {
		if m.to < m.from {
			copy(bindings[m.to:m.to+m.length], bindings[m.from:m.from+m.length])
		}
	}
	for i := len(moves) - 1; i >= 0; i-- {
		if m := moves[i]; m.to > m.from {
			copy(bindings[m.to:m.to+m.length], bindings[m.from:m.from+m.length])
		}
	}
	for j := range set {
		bindings[before[j]+j] = set[j]
	}
	return true
}

// chunkOrderTrims returns the fewest bindings, fewer than limit, to drop
// from the end of run before, whose first skip are dropped already, and
// from the start of run after, for the rest of before to precede the rest
// of after in chunk order, with one of each left at least; ok is false if
// there are none such. It drops at most maxChunkOrderTrim from the end of
// before where it drops some from the start of after too.
func chunkOrderTrims(bindings []CapturedPageBinding, before, after chunkOrderRun, skip, limit int) (tail, head int, ok bool) {
	// The rest of before precedes all of after.
	lo, hi := before.start+skip, before.end
	for lo < hi {
		if mid := int(uint(lo+hi) >> 1); compareChunkOrder(&bindings[mid], &bindings[after.start]) <= 0 {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if t := before.end - lo; lo > before.start+skip && t < limit {
		tail, ok, limit = t, true, t
	}
	// The first of after that the last left of before precedes, as more of
	// before is dropped, is no later.
	first := after.end
	for t := 0; t < limit && t <= maxChunkOrderTrim && t < before.end-before.start-skip; t++ {
		last := &bindings[before.end-1-t]
		lo, hi := after.start, first
		for lo < hi {
			if mid := int(uint(lo+hi) >> 1); compareChunkOrder(&bindings[mid], last) < 0 {
				lo = mid + 1
			} else {
				hi = mid
			}
		}
		first = lo
		if h := first - after.start; first < after.end && t+h < limit {
			tail, head, ok, limit = t, h, true, t+h
		}
	}
	return tail, head, ok
}

// mergeChunkOrderRuns merges the runs of order that bounds delimit, the
// start of each and then the end of the last, each of indexes of bindings in
// chunk order, pairwise, as a merge sort does, and returns the indexes in
// chunk order. It reuses order.
func mergeChunkOrderRuns(bindings []CapturedPageBinding, order []int32, bounds []int) []int32 {
	if len(bounds) <= 2 {
		return order
	}
	merged := make([]int32, len(order))
	for runs := len(bounds) - 1; runs > 1; runs = len(bounds) - 1 {
		next := make([]int, 1, runs/2+2)
		for k := 0; k < runs; k += 2 {
			start, middle := bounds[k], bounds[k+1]
			if k+1 == runs {
				copy(merged[start:middle], order[start:middle])
				next = append(next, middle)
				continue
			}
			end := bounds[k+2]
			mergeChunkOrder(bindings, merged[start:end], order[start:middle], order[middle:end])
			next = append(next, end)
		}
		order, merged = merged, order
		bounds = next
	}
	return order
}

// mergeChunkOrder merges into dst the indexes of bindings in left and right,
// each in chunk order, those of left first of equals.
func mergeChunkOrder(bindings []CapturedPageBinding, dst, left, right []int32) {
	i, j, k := 0, 0, 0
	for i < len(left) && j < len(right) {
		if compareChunkOrder(&bindings[right[j]], &bindings[left[i]]) < 0 {
			dst[k] = right[j]
			j++
		} else {
			dst[k] = left[i]
			i++
		}
		k++
	}
	k += copy(dst[k:], left[i:])
	copy(dst[k:], right[j:])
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
