// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package mm

import (
	goContext "context"
	"fmt"
	"time"

	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/safemem"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
)

// Discarded pages.
//
// Pages that madvise(MADV_DONTNEED or MADV_FREE) decommits in place keep their
// pmas (see decommit), which count in curRSS, while the host holds none of
// them until the application touches them again, which mm does not see.
// mm.discarded holds their ranges, and mm's resident set counts only those of
// their pages that the host holds, as Linux's counts only the pages that are
// mapped: a process that gave memory back looks no larger than it is, to
// /proc and to the choice of a process to kill when memory runs out. maxRSS
// still counts them: the host's peak is not seen, and a high water mark below
// the one a process reached would mislead more than one above it.
//
// A range leaves mm.discarded when its pmas go (see removeRSSLocked), moves
// with them (see movePMAsLocked), is copied to a fork's child, which maps the
// same pages, and is saved with mm (see saveDiscarded). It is noted after the
// host discarded its pages, with mm.discardedMu locked but not mm.activeMu
// (see decommit), so that mm's faults do not wait for it. If its pmas went or
// moved meanwhile, the range is left over until pruned, and the pages that
// moved count as they did before they were discarded: only the pages of mm.mf
// that pmas map in the ranges, and that the host holds none of, leave the
// resident set, which is thus never smaller than the pages that the host
// holds.
//
// A copy for a write reads the pages of the ranges with pread(2), which reads
// a page that the host holds none of as zeroes and leaves it unallocated in
// the original, which the other side of a fork still maps; a read through the
// Sentry's mappings would make the host allocate it (see
// discardedReaderLocked).
//
// Each segment of mm.discarded lies within one huge page's range. A segment
// may hold pages between discarded ranges too: asking the host about a few
// pages costs less than asking about each range of a heap that freed many
// small ones. What mm's pmas map of mm.mf there, the host may not hold either,
// as when an allocation's pages were never touched; leaving those out of the
// resident set too is right.
//
// Asking the host costs a lookup for each run of contiguous pages of mm.mf,
// and more for each page of the run that the host holds, which the lookup
// walks (see discardedCost). Segments whose pages the host all holds again
// are forgotten: all of them once mm has noted four times as many segments as
// looking up those that the last pruning kept would cost; those of the runs
// that counting the resident set finds the host to hold all of, once looking
// those up costs enough; and all of them once counting the resident set costs
// twice what looking up those that the last pruning kept would.
//
// A count that took long is reused while mm.discarded is unchanged, for up to
// discardedCountReuse times as long (see ResidentSetSize): a process that
// freed memory in many small runs, and is asked for its resident set often,
// would spend a CPU on the lookups otherwise. Pages that it writes again
// meanwhile count once the count is renewed.

const (
	// discardedJoin is how far apart, at most, two discarded ranges in one
	// huge page's range are for mm to note them as one segment, with the
	// pages between.
	discardedJoin = 16 * hostarch.PageSize

	// discardedLookupBytes is how many bytes of pages that the host holds a
	// lookup walks, about, in the time that the lookup itself takes.
	discardedLookupBytes = 16 * hostarch.PageSize

	// pruneDiscardedNotes is how many segments mm notes in mm.discarded, at
	// least, between prunings; and pruneDiscardedNoteCost how many more,
	// at least, than the pruning before kept, at the cost of looking those up
	// (see discardedCost).
	pruneDiscardedNotes    = 1024
	pruneDiscardedNoteCost = 4

	// pruneDiscardedStale is the cost of looking up the runs whose pages the
	// host all holds again, at least, at which counting the resident set
	// forgets them; and pruneDiscardedGrowth the cost of counting, at least,
	// at which it prunes all segments.
	pruneDiscardedStale  = 64
	pruneDiscardedGrowth = 1024

	// pruneDiscardedChunk is the cost of the lookups, about, that pruning does
	// with mm.activeMu locked, before it unlocks it for others.
	pruneDiscardedChunk = 128

	// releaseDiscardedUnit is the size, and alignment, of the pieces in which
	// ReleaseDiscarded frees a run of discarded pages that it does not free
	// whole.
	releaseDiscardedUnit = hostarch.Addr(64 << 10)

	// discardedCountReuse is how many times as long as a count took, up to
	// discardedCountReuseMax, counting the resident set reuses the count; a
	// count that took less than discardedCountReuseMin is not reused.
	discardedCountReuse    = 10
	discardedCountReuseMin = 100 * time.Microsecond
	discardedCountReuseMax = time.Second
)

// discardedCount is a count of the discarded pages that the host holds none
// of, for reuse.
type discardedCount struct {
	// gen is mm.discardedGen as counted.
	gen uint64

	// nonResident is how many bytes of discarded pages the host held none
	// of.
	nonResident uint64

	// until is when the count stops being reused.
	until time.Time
}

// discardedCost returns the cost, in lookups, of looking up how many pages of
// mm.mf the host holds in lookups runs, of which it holds resident bytes.
func discardedCost(lookups int, resident uint64) uint64 {
	return uint64(lookups) + resident/discardedLookupBytes
}

// discardedInfo is the value type of MemoryManager.discarded.
//
// +stateify savable
type discardedInfo struct{}

// discardedSetFunctions implements segment.Functions for discardedSet.
type discardedSetFunctions struct{}

func (discardedSetFunctions) MinKey() hostarch.Addr {
	return 0
}

func (discardedSetFunctions) MaxKey() hostarch.Addr {
	return ^hostarch.Addr(0)
}

func (discardedSetFunctions) ClearValue(*discardedInfo) {
}

// Merge merges adjacent ranges within one huge page's range.
func (discardedSetFunctions) Merge(r1 hostarch.AddrRange, _ discardedInfo, r2 hostarch.AddrRange, _ discardedInfo) (discardedInfo, bool) {
	return discardedInfo{}, r1.Start.HugeRoundDown() == (r2.End - 1).HugeRoundDown()
}

func (discardedSetFunctions) Split(hostarch.AddrRange, discardedInfo, hostarch.Addr) (discardedInfo, discardedInfo) {
	return discardedInfo{}, discardedInfo{}
}

// noteDiscarded notes the pages that mm's pmas map at dars as discarded, after
// the host discarded them, and returns true if mm.discarded should be pruned
// (see pruneDiscarded).
//
// +checklocksexclude:mm.discardedMu
func (mm *MemoryManager) noteDiscarded(dars []hostarch.AddrRange) bool {
	mm.discardedMu.Lock()
	defer mm.discardedMu.Unlock()
	for _, dar := range dars {
		mm.discardedNotes += mm.addDiscardedLocked(dar)
	}
	if mm.discardedPruneDue || uint64(mm.discardedNotes) < max(pruneDiscardedNotes, pruneDiscardedNoteCost*discardedCost(mm.discardedKept, mm.discardedKeptResident)) {
		return false
	}
	mm.discardedPruneDue = true
	return true
}

// addDiscardedLocked adds ar to mm.discarded, a piece for each huge page's
// range that it spans, joined with the segments near it there, and returns
// how many pieces.
//
// +checklocks:mm.discardedMu
func (mm *MemoryManager) addDiscardedLocked(ar hostarch.AddrRange) int {
	n := 0
	for start := ar.Start; start < ar.End; n++ {
		huge := hostarch.AddrRange{Start: start.HugeRoundDown(), End: start.HugeRoundDown() + hostarch.HugePageSize}
		piece := hostarch.AddrRange{Start: start, End: min(ar.End, huge.End)}
		start = piece.End
		near := hostarch.AddrRange{
			Start: piece.Start - min(discardedJoin, piece.Start-huge.Start),
			End:   min(huge.End, piece.End+discardedJoin),
		}
		for dseg := mm.discarded.LowerBoundSegment(near.Start); dseg.Ok() && dseg.Start() < near.End; dseg = dseg.NextSegment() {
			piece.Start = min(piece.Start, dseg.Start())
			piece.End = max(piece.End, dseg.End())
		}
		mm.discardedBytes.Add(uint64(piece.Length()) - uint64(mm.discarded.SpanRange(piece)))
		mm.discarded.Insert(mm.discarded.RemoveRange(piece), piece, discardedInfo{})
	}
	mm.discardedGen++
	return n
}

// forgetDiscarded forgets the discarded ranges in ar.
//
// +checklocksexclude:mm.discardedMu
func (mm *MemoryManager) forgetDiscarded(ar hostarch.AddrRange) {
	if mm.discardedBytes.Load() == 0 {
		return
	}
	mm.discardedMu.Lock()
	defer mm.discardedMu.Unlock()
	mm.forgetDiscardedLocked(ar)
}

// +checklocks:mm.discardedMu
func (mm *MemoryManager) forgetDiscardedLocked(ar hostarch.AddrRange) {
	if span := uint64(mm.discarded.SpanRange(ar)); span != 0 {
		mm.discardedBytes.Add(-span)
		mm.discarded.RemoveRange(ar)
		mm.discardedGen++
	}
}

// moveDiscarded moves the discarded ranges in oldAR to the same offsets in
// newAR, as movePMAsLocked moves their pmas.
//
// +checklocksexclude:mm.discardedMu
func (mm *MemoryManager) moveDiscarded(oldAR, newAR hostarch.AddrRange) {
	if mm.discardedBytes.Load() == 0 {
		return
	}
	mm.discardedMu.Lock()
	defer mm.discardedMu.Unlock()
	var moved []hostarch.AddrRange
	for dseg := mm.discarded.LowerBoundSegment(oldAR.Start); dseg.Ok() && dseg.Start() < oldAR.End; dseg = dseg.NextSegment() {
		moved = append(moved, dseg.Range().Intersect(oldAR))
	}
	mm.forgetDiscardedLocked(oldAR)
	for _, ar := range moved {
		mm.addDiscardedLocked(hostarch.AddrRange{
			Start: newAR.Start + (ar.Start - oldAR.Start),
			End:   newAR.Start + (ar.End - oldAR.Start),
		})
	}
}

// copyDiscardedLocked notes as discarded in mm, a child that from forked, the
// ranges that from discarded where mm's pmas map the same pages as from's:
// those it shares, rather than copied.
//
// +checklocks:mm.activeMu
// +checklocksread:from.activeMu
// +checklocksexclude:mm.discardedMu
// +checklocksexclude:from.discardedMu
func (mm *MemoryManager) copyDiscardedLocked(from *MemoryManager) {
	if from.discardedBytes.Load() == 0 {
		return
	}
	var ars []hostarch.AddrRange
	from.discardedMu.RLock()
	for dseg := from.discarded.FirstSegment(); dseg.Ok(); dseg = dseg.NextSegment() {
		dar := dseg.Range()
		for fseg := from.pmas.LowerBoundSegment(dar.Start); fseg.Ok() && fseg.Start() < dar.End; fseg = fseg.NextSegment() {
			far := fseg.Range().Intersect(dar)
			for pseg := mm.pmas.LowerBoundSegment(far.Start); pseg.Ok() && pseg.Start() < far.End; pseg = pseg.NextSegment() {
				ar := pseg.Range().Intersect(far)
				if pseg.ValuePtr().file == fseg.ValuePtr().file && pseg.fileRangeOf(ar) == fseg.fileRangeOf(ar) {
					if n := len(ars); n != 0 && ars[n-1].End == ar.Start {
						ars[n-1].End = ar.End
					} else {
						ars = append(ars, ar)
					}
				}
			}
		}
	}
	from.discardedMu.RUnlock()
	if len(ars) == 0 {
		return
	}
	mm.discardedMu.Lock()
	defer mm.discardedMu.Unlock()
	for _, ar := range ars {
		mm.addDiscardedLocked(ar)
	}
}

// discardedReaderLocked returns a reader, for a copy, of the pages that mm's
// pmas map at ar from pseg, if ar holds discarded pages: it reads those that
// the host holds none of as zeroes, and leaves them unallocated in the
// original, which the other side of a fork still maps. ok is false otherwise,
// or if pmas of another file map ar.
//
// +checklocksread:mm.activeMu
// +checklocksexclude:mm.discardedMu
func (mm *MemoryManager) discardedReaderLocked(pseg pmaIterator, ar hostarch.AddrRange) (safemem.ReaderFunc, bool) {
	if mm.discardedBytes.Load() == 0 {
		return nil, false
	}
	mm.discardedMu.RLock()
	discarded := mm.discarded.SpanRange(ar) != 0
	mm.discardedMu.RUnlock()
	if !discarded {
		return nil, false
	}
	var frs []memmap.FileRange
	for seg := pseg; seg.Ok() && seg.Start() < ar.End; seg = seg.NextSegment() {
		if seg.ValuePtr().file != memmap.File(mm.mf) {
			return nil, false
		}
		fr := seg.fileRangeOf(seg.Range().Intersect(ar))
		if n := len(frs); n != 0 && frs[n-1].End == fr.Start {
			frs[n-1].End = fr.End
		} else {
			frs = append(frs, fr)
		}
	}
	return mm.mf.HoleReader(frs)
}

// discardedLookup is what looking up discarded ranges found.
type discardedLookup struct {
	// nonResident and resident are how many bytes of their pages the host
	// holds none of, and holds.
	nonResident uint64
	resident    uint64

	// lookups is how many runs of contiguous pages of mm.mf were looked up.
	lookups int

	// stale holds the ranges of the runs whose pages the host all holds, if
	// they were asked for, and staleResident their length.
	stale         []hostarch.AddrRange
	staleResident uint64
}

// discardedResidencyLocked looks up the discarded ranges in ar, and their
// runs whose pages the host all holds if stale.
//
// +checklocksread:mm.activeMu
// +checklocksread:mm.discardedMu
func (mm *MemoryManager) discardedResidencyLocked(ar hostarch.AddrRange, stale bool) discardedLookup {
	var l discardedLookup
	if mm.discardedBytes.Load() == 0 {
		return l
	}
	// The host is asked about each run of contiguous pages of mm.mf once. A
	// run's pages are at runAR, with others between them if its pieces are
	// not contiguous there.
	var run memmap.FileRange
	var runAR hostarch.AddrRange
	lookUp := func() {
		if run.Length() == 0 {
			return
		}
		r := mm.mf.ResidentBytes(run)
		l.lookups++
		l.resident += r
		l.nonResident += run.Length() - r
		if stale && r == run.Length() {
			l.stale = append(l.stale, runAR)
			l.staleResident += r
		}
	}
	var pseg pmaIterator
	for dseg := mm.discarded.LowerBoundSegment(ar.Start); dseg.Ok() && dseg.Start() < ar.End; dseg = dseg.NextSegment() {
		dar := dseg.Range().Intersect(ar)
		if !pseg.Ok() || pseg.End() <= dar.Start {
			pseg = mm.pmas.LowerBoundSegment(dar.Start)
		}
		for pseg.Ok() && pseg.Start() < dar.End {
			if pseg.ValuePtr().file == memmap.File(mm.mf) {
				par := pseg.Range().Intersect(dar)
				fr := pseg.fileRangeOf(par)
				if run.Length() != 0 && fr.Start == run.End {
					run.End = fr.End
					runAR.End = par.End
				} else {
					lookUp()
					run, runAR = fr, par
				}
			}
			if pseg.End() > dar.End {
				// The next segment may be in it too.
				break
			}
			pseg = pseg.NextSegment()
		}
	}
	lookUp()
	return l
}

// pruneDiscarded forgets the segments of mm.discarded in ars, or all if ars is
// nil, whose pages the host all holds, or that no pma of mm.mf maps. A page
// is noted after the host discarded it (see decommit), so one that the host
// holds was touched again; one that is being discarded again is noted again
// after. pruneDiscarded looks up segments costing pruneDiscardedChunk, about,
// at a time, so that mm's faults, which lock mm.activeMu for writing, wait
// no longer than that takes.
//
// +checklocksexclude:mm.activeMu
// +checklocksexclude:mm.discardedMu
func (mm *MemoryManager) pruneDiscarded(ars []hostarch.AddrRange) {
	all := ars == nil
	if all {
		mm.discardedMu.Lock()
		mm.discardedNotes = 0
		mm.discardedMu.Unlock()
		ars = []hostarch.AddrRange{{Start: 0, End: ^hostarch.Addr(0)}}
	}
	kept, keptResident := 0, uint64(0)
	for len(ars) != 0 {
		mm.activeMu.RLock()
		mm.discardedMu.Lock()
		for budget := uint64(pruneDiscardedChunk); len(ars) != 0 && budget != 0; {
			k, r, next, cost := mm.pruneDiscardedRangeLocked(ars[0], budget)
			kept += k
			keptResident += r
			budget -= min(budget, cost)
			if next == ars[0].End {
				ars = ars[1:]
			} else {
				ars[0].Start = next
			}
		}
		mm.discardedMu.Unlock()
		mm.activeMu.RUnlock()
	}
	if all {
		mm.discardedMu.Lock()
		mm.discardedKept, mm.discardedKeptResident = kept, keptResident
		mm.discardedPruneDue = false
		mm.discardedMu.Unlock()
	}
}

// pruneDiscardedRangeLocked forgets the segments of mm.discarded in ar whose
// pages the host all holds, or that no pma of mm.mf maps, until looking them
// up costs budget. It returns how many it kept, how many bytes of their pages
// the host holds, where in ar it stopped, and what looking up cost.
//
// +checklocksread:mm.activeMu
// +checklocks:mm.discardedMu
func (mm *MemoryManager) pruneDiscardedRangeLocked(ar hostarch.AddrRange, budget uint64) (kept int, keptResident uint64, next hostarch.Addr, cost uint64) {
	for dseg := mm.discarded.LowerBoundSegment(ar.Start); dseg.Ok() && dseg.Start() < ar.End; {
		if cost >= budget {
			return kept, keptResident, dseg.Start(), cost
		}
		l := mm.discardedResidencyLocked(dseg.Range(), false)
		// A segment that no pma of mm.mf maps costs a lookup too.
		cost += max(1, discardedCost(l.lookups, l.resident))
		if l.nonResident == 0 {
			mm.discardedBytes.Add(-uint64(dseg.Range().Length()))
			mm.discardedGen++
			dseg = mm.discarded.Remove(dseg).NextSegment()
			continue
		}
		kept++
		keptResident += l.resident
		dseg = dseg.NextSegment()
	}
	return kept, keptResident, ar.End, cost
}

// ReleaseDiscarded frees the pages of mm's discarded ranges that the host
// holds none of and that nothing else holds, removing their pmas, as decommit
// does where the host cannot discard pages in place, and forgets them as
// discarded; it returns how many bytes it freed. While a discarded page keeps
// its pma, the application may write it again with no fault the Sentry sees,
// so a limit of the family's own counts it (see kernel.memoryLimiter.held),
// where Linux counts none of them: a process that discarded the 320 MiB it
// had written, in a family that may hold 512 MiB, and then wrote 320 MiB
// elsewhere, was killed. Once the pma is gone, the application's next touch of
// the page faults, and the page it then gets counts from then. The memory
// limiter has discarded pages freed before it kills a process (see
// kernel.memoryLimiter.reclaim).
//
// The pages are unmapped from mm's AddressSpace before the host is asked
// again whether it holds them, so that what the application writes to them
// until then stays. Pages that anything else holds, as I/O that pinned them
// or a copy of them under way, stay too (see pgalloc.MemoryFile.Movable). A
// run of pages that cannot all be freed is freed in pieces of
// releaseDiscardedUnit, those of its pieces that can be.
//
// +checklocksexclude:mm.mappingMu
// +checklocksexclude:mm.decommitMu
// +checklocksexclude:mm.activeMu
// +checklocksexclude:mm.discardedMu
func (mm *MemoryManager) ReleaseDiscarded() uint64 {
	if mm.discardedBytes.Load() == 0 {
		return 0
	}
	mm.mappingMu.RLock()
	defer mm.mappingMu.RUnlock()
	// As for decommit, a fork must not share the pages, nor a fold move
	// them, as they go.
	mm.decommitMu.RLock()
	defer mm.decommitMu.RUnlock()
	mm.activeMu.Lock()
	defer mm.activeMu.Unlock()
	mm.discardedMu.RLock()
	var ars []hostarch.AddrRange
	for dseg := mm.discarded.FirstSegment(); dseg.Ok(); dseg = dseg.NextSegment() {
		ars = append(ars, dseg.Range())
	}
	mm.discardedMu.RUnlock()
	var freed uint64
	for _, ar := range ars {
		free := mm.releasableLocked(ar)
		for _, far := range free {
			mm.unmapASLocked(far)
		}
		for _, far := range free {
			for _, rar := range mm.releasableLocked(far) {
				freed += mm.releaseLocked(rar)
			}
		}
	}
	return freed
}

// releasableLocked returns the ranges in ar whose pages ReleaseDiscarded may
// free: those that mm's pmas map of mm.mf, in a private anonymous mapping that
// is not locked, that no other address space shares, that the host holds none
// of and that nothing else holds; whole, or in pieces of releaseDiscardedUnit.
//
// +checklocksread:mm.mappingMu
// +checklocks:mm.activeMu
func (mm *MemoryManager) releasableLocked(ar hostarch.AddrRange) []hostarch.AddrRange {
	var free []hostarch.AddrRange
	add := func(far hostarch.AddrRange) {
		if n := len(free); n != 0 && free[n-1].End == far.Start {
			free[n-1].End = far.End
		} else {
			free = append(free, far)
		}
	}
	for vseg := mm.vmas.LowerBoundSegment(ar.Start); vseg.Ok() && vseg.Start() < ar.End; vseg = vseg.NextSegment() {
		vma := vseg.ValuePtr()
		if vma.mappable != nil || !vma.private || vma.mlockMode != memmap.MLockNone {
			continue
		}
		vsegAR := vseg.Range().Intersect(ar)
		for pseg := mm.pmas.LowerBoundSegment(vsegAR.Start); pseg.Ok() && pseg.Start() < vsegAR.End; pseg = pseg.NextSegment() {
			pma := pseg.ValuePtr()
			if pma.file != memmap.File(mm.mf) || !pma.private || pma.needCOW {
				continue
			}
			par := pseg.Range().Intersect(vsegAR)
			if mm.releasableRangeLocked(pseg, par) {
				add(par)
				continue
			}
			for start := par.Start; start < par.End; {
				end := min(start&^(releaseDiscardedUnit-1)+releaseDiscardedUnit, par.End)
				if piece := (hostarch.AddrRange{Start: start, End: end}); mm.releasableRangeLocked(pseg, piece) {
					add(piece)
				}
				start = end
			}
		}
	}
	return free
}

// releasableRangeLocked returns true if the pages that pseg maps at ar may be
// freed: the host holds none of them, and nothing but pseg holds them.
//
// +checklocks:mm.activeMu
func (mm *MemoryManager) releasableRangeLocked(pseg pmaIterator, ar hostarch.AddrRange) bool {
	fr := pseg.fileRangeOf(ar)
	return mm.mf.HostHoldsNone(fr) && mm.mf.Movable(fr)
}

// releaseLocked frees the pages that mm's pmas map at ar, which
// releasableLocked found free and which mm's AddressSpace no longer maps, and
// returns how many bytes it freed. As curRSS no longer counts them, they are
// forgotten as discarded too (see removeRSSLocked), and with them any count of
// the resident set that ResidentSetSize reuses.
//
// +checklocks:mm.activeMu
func (mm *MemoryManager) releaseLocked(ar hostarch.AddrRange) uint64 {
	var freed uint64
	for pseg := mm.pmas.LowerBoundSegment(ar.Start); pseg.Ok() && pseg.Start() < ar.End; {
		pseg = mm.pmas.Isolate(pseg, ar)
		pma := pseg.ValuePtr()
		mm.removeRSSLocked(pseg.Range())
		pma.file.DecRef(pseg.fileRange())
		freed += uint64(pseg.Range().Length())
		pseg = mm.pmas.Remove(pseg).NextSegment()
	}
	return freed
}

// saveDiscarded is invoked by stateify. A save leaves out the pages that the
// host holds none of, which the host holds none of where mm is restored until
// they are touched, so mm.discarded is saved for the restored mm's resident set
// to leave them out too. It is copied with mm.discardedMu locked:
// ResidentSetSize may prune it from outside mm's kernel while mm is saved, as
// the memory limiter may, choosing a process to kill as the kernel pauses.
//
// +checklocksexclude:mm.discardedMu
func (mm *MemoryManager) saveDiscarded() []discardedFlatSegment {
	mm.discardedMu.RLock()
	defer mm.discardedMu.RUnlock()
	saved := mm.discarded.ExportSlice()
	// The encoding keeps a slice's spare capacity, as zero values.
	return saved[:len(saved):len(saved)]
}

// loadDiscarded is invoked by stateify.
//
// +checklocksignore: mm is loaded before anything else uses it.
func (mm *MemoryManager) loadDiscarded(_ goContext.Context, saved []discardedFlatSegment) {
	if err := mm.discarded.ImportSlice(saved); err != nil {
		panic(fmt.Sprintf("loading discarded ranges: %v", err))
	}
	mm.discardedBytes.Store(uint64(mm.discarded.Span()))
}
