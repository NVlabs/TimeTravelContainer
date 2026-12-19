// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package mm

import (
	"bufio"
	"bytes"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/memutil"
	"gvisor.dev/gvisor/pkg/sentry/contexttest"
	"gvisor.dev/gvisor/pkg/sentry/limits"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/pgalloc"
	"gvisor.dev/gvisor/pkg/usermem"
)

// shmemTestMemoryManager returns a MemoryManager whose MemoryFile has homes,
// in a memfd, as the Sentry's does: shmem, which allocates a page where one
// is written, where a file on disk reads ahead a run of them.
func shmemTestMemoryManager(t *testing.T) (context.Context, *MemoryManager) {
	t.Helper()
	return shmemTestMemoryManagerHuge(t, false)
}

// shmemTestMemoryManagerHuge is shmemTestMemoryManager, whose huge
// allocations are 2 MiB pages if huge.
func shmemTestMemoryManagerHuge(t *testing.T, huge bool) (context.Context, *MemoryManager) {
	t.Helper()
	const name = "mm-discarded-test"
	memfd, err := memutil.CreateMemFD(name, 0)
	if err != nil {
		t.Fatalf("CreateMemFD: %v", err)
	}
	file := os.NewFile(uintptr(memfd), name)
	mf, err := pgalloc.NewMemoryFile(file, pgalloc.MemoryFileOpts{
		DelayedEviction:         pgalloc.DelayedEvictionDisabled,
		DisableIMAWorkAround:    true,
		DisableMemoryAccounting: true,
		ExpectHugepages:         huge,
		MaxHomes:                16,
	})
	if err != nil {
		file.Close()
		t.Fatalf("NewMemoryFile: %v", err)
	}
	t.Cleanup(mf.Destroy)
	ctx := context.WithValues(contexttest.Context(t), map[any]any{pgalloc.CtxMemoryFile: mf})
	return ctx, testMemoryManager(ctx, t)
}

// smapsRss returns the Rss, in bytes, that /proc/[pid]/smaps shows for the
// mapping of memMgr at addr.
func smapsRss(ctx context.Context, t *testing.T, memMgr *MemoryManager, addr hostarch.Addr) uint64 {
	t.Helper()
	var buf bytes.Buffer
	memMgr.ReadSmapsDataInto(ctx, &buf)
	in := false
	sc := bufio.NewScanner(&buf)
	for sc.Scan() {
		line := sc.Text()
		var start, end uint64
		if n, _ := fmt.Sscanf(line, "%x-%x", &start, &end); n == 2 && !strings.HasSuffix(strings.Fields(line)[0], ":") {
			in = start <= uint64(addr) && uint64(addr) < end
			continue
		}
		if in && strings.HasPrefix(line, "Rss:") {
			var kb uint64
			if _, err := fmt.Sscanf(strings.TrimPrefix(line, "Rss:"), "%d", &kb); err != nil {
				t.Fatalf("parsing %q: %v", line, err)
			}
			return kb << 10
		}
	}
	t.Fatalf("no smaps entry for %#x in:\n%s", addr, buf.String())
	return 0
}

// writeEachPage writes to each of the pages pages of memMgr from addr.
func writeEachPage(ctx context.Context, t *testing.T, memMgr *MemoryManager, addr hostarch.Addr, pages int) {
	t.Helper()
	for i := 0; i < pages; i++ {
		if _, err := memMgr.CopyOut(ctx, addr+hostarch.Addr(i)*hostarch.PageSize, []byte{2}, usermem.IOOpts{}); err != nil {
			t.Fatalf("writing page %d from %#x: %v", i, addr, err)
		}
	}
}

// countedRSS returns memMgr's resident set size from a count of its own,
// rather than one that ResidentSetSize reuses.
func countedRSS(memMgr *MemoryManager) uint64 {
	memMgr.discardedCount.Store(nil)
	return memMgr.ResidentSetSize()
}

// discardedState returns memMgr's discardedBytes, discardedKept and
// discardedKeptResident.
func discardedState(memMgr *MemoryManager) (uint64, int, uint64) {
	memMgr.discardedMu.RLock()
	defer memMgr.discardedMu.RUnlock()
	return memMgr.discardedBytes.Load(), memMgr.discardedKept, memMgr.discardedKeptResident
}

// Pages that madvise(MADV_DONTNEED) decommits in place leave the resident set
// at once, as Linux's do, although their pmas stay; those written again return
// to it. The high water mark stays. A forked child holds the same pages; a
// moved mapping's discarded pages stay out; and the resident set falls to
// nothing when the mapping goes.
func TestDiscardedPagesLeaveResidentSet(t *testing.T) {
	ctx, memMgr := shmemTestMemoryManager(t)
	defer memMgr.DecUsers(ctx)
	const pages, first, freed, rewritten = 64, 8, 16, 4
	const page = hostarch.PageSize
	addr := populatedPrivateMapping(ctx, t, memMgr, pages*page)
	base := countedRSS(memMgr) - pages*page // the stack and such
	if err := memMgr.Decommit(addr+first*page, freed*page); err != nil {
		t.Fatalf("Decommit: %v", err)
	}
	if got, want := countedRSS(memMgr)-base, uint64((pages-freed)*page); got != want {
		t.Errorf("resident set after discarding %d of %d pages: %d bytes, want %d", freed, pages, got, want)
	}
	writeEachPage(ctx, t, memMgr, addr+first*page, rewritten)
	want := uint64((pages - freed + rewritten) * page)
	if got := countedRSS(memMgr) - base; got != want {
		t.Errorf("resident set after writing %d discarded pages again: %d bytes, want %d", rewritten, got, want)
	}
	if got := smapsRss(ctx, t, memMgr, addr); got != want {
		t.Errorf("smaps Rss: %d bytes, want %d", got, want)
	}
	if got := memMgr.MaxResidentSetSize() - base; got != pages*page {
		t.Errorf("high water mark: %d bytes, want %d", got, pages*page)
	}

	child, err := memMgr.Fork(ctx)
	if err != nil {
		t.Fatalf("Fork: %v", err)
	}
	if got := countedRSS(child) - base; got != want {
		t.Errorf("forked child's resident set: %d bytes, want %d", got, want)
	}
	child.DecUsers(ctx)

	dst := mapPrivate(ctx, t, memMgr, pages*page)
	if got, err := memMgr.MRemap(ctx, addr, pages*page, pages*page, MRemapOpts{Move: MRemapMustMove, NewAddr: dst}); err != nil || got != dst {
		t.Fatalf("MRemap to %#x: %#x, %v", dst, got, err)
	}
	if got := countedRSS(memMgr) - base; got != want {
		t.Errorf("resident set after moving the mapping: %d bytes, want %d", got, want)
	}
	if got := smapsRss(ctx, t, memMgr, dst); got != want {
		t.Errorf("smaps Rss after moving the mapping: %d bytes, want %d", got, want)
	}
	if err := memMgr.MUnmap(ctx, dst, pages*page); err != nil {
		t.Fatalf("MUnmap: %v", err)
	}
	if got := countedRSS(memMgr); got != base {
		t.Errorf("resident set after unmapping the mapping: %d bytes, want %d", got, base)
	}
	if discardedBytes, _, _ := discardedState(memMgr); discardedBytes != 0 {
		t.Errorf("%d discarded bytes left after unmapping all of them", discardedBytes)
	}
}

// pmaBytes returns how many bytes of ar memMgr's pmas map.
func pmaBytes(memMgr *MemoryManager, ar hostarch.AddrRange) uint64 {
	memMgr.activeMu.RLock()
	defer memMgr.activeMu.RUnlock()
	var n uint64
	for pseg := memMgr.pmas.LowerBoundSegment(ar.Start); pseg.Ok() && pseg.Start() < ar.End; pseg = pseg.NextSegment() {
		n += uint64(pseg.Range().Intersect(ar).Length())
	}
	return n
}

// fileRangeAt returns the pages of memMgr's MemoryFile that its pma maps at ar.
func fileRangeAt(t *testing.T, memMgr *MemoryManager, ar hostarch.AddrRange) memmap.FileRange {
	t.Helper()
	memMgr.activeMu.RLock()
	defer memMgr.activeMu.RUnlock()
	pseg := memMgr.pmas.FindSegment(ar.Start)
	if !pseg.Ok() || pseg.End() < ar.End {
		t.Fatalf("no pma maps all of %v", ar)
	}
	return pseg.fileRangeOf(ar)
}

// reuseRSSCount has memMgr's ResidentSetSize reuse rss, as a count that took
// long, while its discarded ranges stay unchanged.
func reuseRSSCount(memMgr *MemoryManager, rss uint64) {
	memMgr.activeMu.RLock()
	defer memMgr.activeMu.RUnlock()
	memMgr.discardedMu.RLock()
	defer memMgr.discardedMu.RUnlock()
	memMgr.discardedCount.Store(&discardedCount{
		gen:         memMgr.discardedGen,
		nonResident: memMgr.curRSS - rss,
		until:       time.Now().Add(time.Hour),
	})
}

// readByte returns the byte of memMgr at addr.
func readByte(ctx context.Context, t *testing.T, memMgr *MemoryManager, addr hostarch.Addr) byte {
	t.Helper()
	var b [1]byte
	if _, err := memMgr.CopyIn(ctx, addr, b[:], usermem.IOOpts{}); err != nil {
		t.Fatalf("reading %#x: %v", addr, err)
	}
	return b[0]
}

// Discarded pages that nothing holds are freed: their pmas go, and the next
// touch of their addresses faults in new pages, which read as zeroes. Pages
// written again since they were discarded keep what was written, and pages
// that something else holds, as I/O that pinned them, stay until it lets them
// go.
func TestReleaseDiscardedFreesWhatNothingHolds(t *testing.T) {
	ctx, memMgr := shmemTestMemoryManager(t)
	defer memMgr.DecUsers(ctx)
	const unit = releaseDiscardedUnit
	addr := populatedPrivateMapping(ctx, t, memMgr, 8*uint64(unit))
	start := (addr + unit - 1) &^ (unit - 1)
	discarded := hostarch.AddrRange{Start: start + unit, End: start + 5*unit}
	if err := memMgr.Decommit(discarded.Start, uint64(discarded.Length())); err != nil {
		t.Fatalf("Decommit: %v", err)
	}
	// Of the four units discarded, the first has a page written again, and
	// something else holds the second.
	if _, err := memMgr.CopyOut(ctx, discarded.Start, []byte{3}, usermem.IOOpts{}); err != nil {
		t.Fatalf("writing %#x: %v", discarded.Start, err)
	}
	pinned := fileRangeAt(t, memMgr, hostarch.AddrRange{Start: discarded.Start + unit, End: discarded.Start + 2*unit})
	memMgr.mf.IncRef(pinned, 0)
	// The resident set left out the pages freed, as discarded, and leaves
	// them out still, though ResidentSetSize reuses a count made before.
	rss := countedRSS(memMgr)
	reuseRSSCount(memMgr, rss)
	if freed := memMgr.ReleaseDiscarded(); freed != 2*uint64(unit) {
		t.Errorf("ReleaseDiscarded() = %d bytes, want %d: the two units that nothing holds", freed, 2*unit)
	}
	if got := memMgr.ResidentSetSize(); got != rss {
		t.Errorf("ResidentSetSize() = %d bytes after the release, want %d, as before it", got, rss)
	}
	if got := countedRSS(memMgr); got != rss {
		t.Errorf("the resident set counted afresh is %d bytes after the release, want %d, as before it", got, rss)
	}
	if got := pmaBytes(memMgr, discarded); got != 2*uint64(unit) {
		t.Errorf("pmas map %d bytes of the discarded range after the release, want %d", got, 2*unit)
	}
	if got := readByte(ctx, t, memMgr, discarded.Start); got != 3 {
		t.Errorf("the page written again holds %d, want 3", got)
	}
	for _, a := range []hostarch.Addr{discarded.Start - hostarch.PageSize, discarded.End} {
		if got := readByte(ctx, t, memMgr, a); got != 1 {
			t.Errorf("the page at %#x, beside the discarded range, holds %d, want 1", a, got)
		}
	}
	freedAt := discarded.Start + 2*unit
	if got := readByte(ctx, t, memMgr, freedAt); got != 0 {
		t.Errorf("a freed page holds %d once faulted in again, want 0", got)
	}
	writeEachPage(ctx, t, memMgr, freedAt, 1)
	if got := readByte(ctx, t, memMgr, freedAt); got != 2 {
		t.Errorf("a freed page written again holds %d, want 2", got)
	}
	memMgr.mf.DecRef(pinned)
	if freed := memMgr.ReleaseDiscarded(); freed != uint64(unit) {
		t.Errorf("ReleaseDiscarded() = %d bytes once nothing else holds the second unit, want %d", freed, unit)
	}
	if freed := memMgr.ReleaseDiscarded(); freed != 0 {
		t.Errorf("ReleaseDiscarded() = %d bytes with nothing left to free", freed)
	}
}

// The discarded pages of a locked mapping stay until it is unlocked. The
// mapping is locked as mlock2(MLOCK_ONFAULT) locks it, which leaves its pages
// discarded: mlock(2) would populate them, as Linux does, and the host would
// hold them again.
func TestReleaseDiscardedKeepsLockedPages(t *testing.T) {
	ctx, memMgr := shmemTestMemoryManager(t)
	defer memMgr.DecUsers(ctx)
	ls := limits.NewLimitSet()
	ls.SetUnchecked(limits.MemoryLocked, limits.Limit{Cur: limits.Infinity, Max: limits.Infinity})
	ctx = contexttest.WithLimitSet(ctx, ls)
	length := 4 * uint64(releaseDiscardedUnit)
	addr := populatedPrivateMapping(ctx, t, memMgr, length)
	if err := memMgr.Decommit(addr, length); err != nil {
		t.Fatalf("Decommit: %v", err)
	}
	if err := memMgr.MLock(ctx, addr, length, memmap.MLockLazy); err != nil {
		t.Fatalf("MLock: %v", err)
	}
	if freed := memMgr.ReleaseDiscarded(); freed != 0 {
		t.Errorf("ReleaseDiscarded() = %d bytes of a locked mapping, want 0", freed)
	}
	if err := memMgr.MLock(ctx, addr, length, memmap.MLockNone); err != nil {
		t.Fatalf("MLock(MLockNone): %v", err)
	}
	if freed := memMgr.ReleaseDiscarded(); freed != length {
		t.Errorf("ReleaseDiscarded() = %d bytes once the mapping is unlocked, want %d", freed, length)
	}
}

// Discarded ranges are pruned once many more have been noted: those written
// again are forgotten.
func TestDiscardedRangesArePruned(t *testing.T) {
	ctx, memMgr := shmemTestMemoryManager(t)
	defer memMgr.DecUsers(ctx)
	const page = hostarch.PageSize
	// Far enough apart that no two ranges join.
	const apart = 2 * discardedJoin / page
	const pages = apart * pruneDiscardedNotes
	addr := populatedPrivateMapping(ctx, t, memMgr, pages*page)
	base := countedRSS(memMgr) - pages*page
	for i := 0; i < pages; i += apart {
		p := addr + hostarch.Addr(i)*page
		if err := memMgr.Decommit(p, page); err != nil {
			t.Fatalf("Decommit: %v", err)
		}
		// Written again at once: resident.
		writeEachPage(ctx, t, memMgr, p, 1)
	}
	if got := countedRSS(memMgr) - base; got != pages*page {
		t.Errorf("resident set: %d bytes, want %d", got, pages*page)
	}
	// The pruning forgot all but the range that the last decommit noted.
	if discardedBytes, kept, _ := discardedState(memMgr); discardedBytes != page || kept != 1 {
		t.Errorf("%d discarded bytes noted, %d ranges kept, want %d bytes in 1 range after pruning", discardedBytes, kept, page)
	}
}

// Discarded ranges near each other in one huge page's range are noted as one,
// with the pages between, which are resident.
func TestNearbyDiscardedRangesJoin(t *testing.T) {
	ctx, memMgr := shmemTestMemoryManager(t)
	defer memMgr.DecUsers(ctx)
	const page = hostarch.PageSize
	const hugePages = hostarch.HugePageSize / page
	const pages = 2 * hugePages
	addr := populatedPrivateMapping(ctx, t, memMgr, pages*page)
	base := countedRSS(memMgr) - pages*page
	start, _ := addr.HugeRoundUp()
	far := hostarch.Addr(discardedJoin/page + 2)
	for _, i := range []hostarch.Addr{0, 2, 4, 4 + far} {
		if err := memMgr.Decommit(start+i*page, page); err != nil {
			t.Fatalf("Decommit: %v", err)
		}
	}
	memMgr.discardedMu.RLock()
	segments := 0
	for dseg := memMgr.discarded.FirstSegment(); dseg.Ok(); dseg = dseg.NextSegment() {
		segments++
	}
	discardedBytes := memMgr.discardedBytes.Load()
	memMgr.discardedMu.RUnlock()
	if segments != 2 || discardedBytes != 6*page {
		t.Errorf("%d segments of %d bytes noted, want 2 of %d", segments, discardedBytes, 6*page)
	}
	if got, want := countedRSS(memMgr)-base, uint64((pages-4)*page); got != want {
		t.Errorf("resident set: %d bytes, want %d", got, want)
	}
}

// Pruning forgets discarded pages in pieces of one huge page's range: what
// the host holds all of again.
func TestDiscardedRangesArePrunedPerHugePage(t *testing.T) {
	ctx, memMgr := shmemTestMemoryManager(t)
	defer memMgr.DecUsers(ctx)
	const page = hostarch.PageSize
	const hugePages = hostarch.HugePageSize / page
	const pages = 3 * hugePages
	addr := populatedPrivateMapping(ctx, t, memMgr, pages*page)
	base := countedRSS(memMgr) - pages*page
	start, _ := addr.HugeRoundUp()
	if err := memMgr.Decommit(start, 2*hostarch.HugePageSize); err != nil {
		t.Fatalf("Decommit: %v", err)
	}
	writeEachPage(ctx, t, memMgr, start, hugePages+1)
	memMgr.pruneDiscarded(nil)
	discardedBytes, kept, keptResident := discardedState(memMgr)
	if discardedBytes != hostarch.HugePageSize || kept != 1 || keptResident != page {
		t.Errorf("after pruning: %d discarded bytes in %d ranges, of which %d resident; want %d in 1, of which %d", discardedBytes, kept, keptResident, hostarch.HugePageSize, page)
	}
	if got, want := countedRSS(memMgr)-base, uint64((pages-hugePages+1)*page); got != want {
		t.Errorf("resident set: %d bytes, want %d", got, want)
	}
}

// Counting the resident set prunes discarded ranges when it looked up many
// pages that the host holds again.
func TestCountingResidentSetPrunesDiscardedRanges(t *testing.T) {
	ctx, memMgr := shmemTestMemoryManager(t)
	defer memMgr.DecUsers(ctx)
	const page = hostarch.PageSize
	const pages = pruneDiscardedGrowth * discardedLookupBytes / page
	addr := populatedPrivateMapping(ctx, t, memMgr, pages*page)
	base := countedRSS(memMgr) - pages*page
	if err := memMgr.Decommit(addr, pages*page); err != nil {
		t.Fatalf("Decommit: %v", err)
	}
	if got := countedRSS(memMgr) - base; got != 0 {
		t.Errorf("resident set after discarding the mapping: %d bytes, want 0", got)
	}
	writeEachPage(ctx, t, memMgr, addr, pages)
	if got := countedRSS(memMgr) - base; got != pages*page {
		t.Errorf("resident set after writing the mapping again: %d bytes, want %d", got, pages*page)
	}
	if discardedBytes, _, _ := discardedState(memMgr); discardedBytes != 0 {
		t.Errorf("%d discarded bytes noted after counting the resident set, want 0", discardedBytes)
	}
}

// Counting the resident set forgets discarded ranges whose pages were all
// written again, when looking them up costs enough.
func TestCountingResidentSetForgetsRangesWrittenAgain(t *testing.T) {
	ctx, memMgr := shmemTestMemoryManager(t)
	defer memMgr.DecUsers(ctx)
	const page = hostarch.PageSize
	// Runs of 8 pages, too far apart to join.
	const runs, every, run = 2 * pruneDiscardedStale, 64, 8
	const pages = runs * every
	addr := populatedPrivateMapping(ctx, t, memMgr, pages*page)
	base := countedRSS(memMgr) - pages*page
	for i := 0; i < runs; i++ {
		if err := memMgr.Decommit(addr+hostarch.Addr(i*every)*page, run*page); err != nil {
			t.Fatalf("Decommit: %v", err)
		}
	}
	if got, want := countedRSS(memMgr)-base, uint64((pages-runs*run)*page); got != want {
		t.Errorf("resident set after discarding: %d bytes, want %d", got, want)
	}
	if discardedBytes, _, _ := discardedState(memMgr); discardedBytes != runs*run*page {
		t.Errorf("%d discarded bytes noted, want %d", discardedBytes, runs*run*page)
	}
	writeEachPage(ctx, t, memMgr, addr, pages)
	if got := countedRSS(memMgr) - base; got != pages*page {
		t.Errorf("resident set after writing all again: %d bytes, want %d", got, pages*page)
	}
	if discardedBytes, _, _ := discardedState(memMgr); discardedBytes != 0 {
		t.Errorf("%d discarded bytes noted after counting the resident set, want 0", discardedBytes)
	}
}

// Counting the resident set reuses a count that took long while no discarded
// range changes, missing what was written again meanwhile, and counts again
// once one does.
func TestResidentSetReusesLongCounts(t *testing.T) {
	ctx, memMgr := shmemTestMemoryManager(t)
	defer memMgr.DecUsers(ctx)
	const pages, freed, rewritten = 64, 16, 4
	const page = hostarch.PageSize
	addr := populatedPrivateMapping(ctx, t, memMgr, pages*page)
	base := memMgr.ResidentSetSize() - pages*page
	if err := memMgr.Decommit(addr, freed*page); err != nil {
		t.Fatalf("Decommit: %v", err)
	}
	if got, want := memMgr.ResidentSetSize()-base, uint64((pages-freed)*page); got != want {
		t.Errorf("resident set after discarding: %d bytes, want %d", got, want)
	}
	// As if that count took long.
	memMgr.discardedMu.RLock()
	memMgr.discardedCount.Store(&discardedCount{gen: memMgr.discardedGen, nonResident: freed * page, until: time.Now().Add(time.Hour)})
	memMgr.discardedMu.RUnlock()
	writeEachPage(ctx, t, memMgr, addr, rewritten)
	if got, want := memMgr.ResidentSetSize()-base, uint64((pages-freed)*page); got != want {
		t.Errorf("resident set reusing the count: %d bytes, want %d", got, want)
	}
	if err := memMgr.Decommit(addr+(pages-1)*page, page); err != nil {
		t.Fatalf("Decommit: %v", err)
	}
	if got, want := memMgr.ResidentSetSize()-base, uint64((pages-freed+rewritten-1)*page); got != want {
		t.Errorf("resident set after discarding again: %d bytes, want %d", got, want)
	}
}

// A copy of a page that was discarded before a fork reads it as zeroes, and
// the host does not allocate the original, which the other side of the fork
// still maps: as on Linux, neither holds a page there until it writes one.
func TestCopiesOfDiscardedPagesLeaveThemUnallocated(t *testing.T) {
	ctx, memMgr := shmemTestMemoryManager(t)
	defer memMgr.DecUsers(ctx)
	const pages = 16
	const page = hostarch.PageSize
	addr := populatedPrivateMapping(ctx, t, memMgr, pages*page)
	base := countedRSS(memMgr) - pages*page
	if err := memMgr.Decommit(addr, pages*page); err != nil {
		t.Fatalf("Decommit: %v", err)
	}
	child, err := memMgr.Fork(ctx)
	if err != nil {
		t.Fatalf("Fork: %v", err)
	}
	defer child.DecUsers(ctx)
	// The child writes the first half, the parent the second.
	writeEachPage(ctx, t, child, addr, pages/2)
	writeEachPage(ctx, t, memMgr, addr+pages/2*page, pages/2)
	for _, m := range []struct {
		name   string
		memMgr *MemoryManager
		wrote  int
	}{{"parent", memMgr, pages / 2}, {"child", child, 0}} {
		if got, want := countedRSS(m.memMgr)-base, uint64(pages/2*page); got != want {
			t.Errorf("%s's resident set: %d bytes, want %d", m.name, got, want)
		}
		for i := 0; i < pages; i++ {
			var b [1]byte
			if _, err := m.memMgr.CopyIn(ctx, addr+hostarch.Addr(i)*page, b[:], usermem.IOOpts{}); err != nil {
				t.Fatalf("%s reading page %d: %v", m.name, i, err)
			}
			want := byte(0)
			if i >= m.wrote && i < m.wrote+pages/2 {
				want = 2
			}
			if b[0] != want {
				t.Errorf("%s's page %d holds %d, want %d", m.name, i, b[0], want)
			}
		}
	}
}

// A write to a 2 MiB page that a fork shares, and that mm discarded whole,
// copies it whole, reading the original as pread(2) does: the original, which
// the other side still maps, stays unallocated, as a base page does.
//
// +checklocksignore: the test inspects MemoryManagers that nothing else uses.
func TestCopiesOfDiscarded2MiBPagesLeaveThemUnallocated(t *testing.T) {
	ctx, memMgr := shmemTestMemoryManagerHuge(t, true)
	defer memMgr.DecUsers(ctx)
	// Two huge pages of address space hold one aligned huge page.
	addr := populatedPrivateMapping(ctx, t, memMgr, 2*hostarch.HugePageSize)
	block := hostarch.AddrRange{Start: addr.HugeRoundDown() + hostarch.HugePageSize}
	block.End = block.Start + hostarch.HugePageSize
	if _, ok := memMgr.mf.HugePageAt(fileOffsetAt(t, memMgr, block.Start)); !ok {
		t.Fatal("setup: the huge memory is not a 2 MiB page")
	}
	held := countedRSS(memMgr) - hostarch.HugePageSize
	if err := memMgr.Decommit(block.Start, hostarch.HugePageSize); err != nil {
		t.Fatalf("Decommit: %v", err)
	}
	if got := countedRSS(memMgr); got != held {
		t.Fatalf("setup: the resident set is %d bytes after the discard, want %d", got, held)
	}
	child, err := memMgr.Fork(ctx)
	if err != nil {
		t.Fatalf("Fork: %v", err)
	}
	defer child.DecUsers(ctx)
	const written = 7
	writeEachPage(ctx, t, child, block.Start+written*hostarch.PageSize, 1)
	if pseg := child.pmas.FindSegment(block.Start); !pseg.Ok() || pseg.Range() != block || !pseg.ValuePtr().huge {
		t.Fatal("setup: the child's write did not copy the 2 MiB page whole")
	}
	if got := countedRSS(memMgr); got != held {
		t.Errorf("the parent's resident set after its child wrote the page: %d bytes, want %d", got, held)
	}
	for _, m := range []struct {
		name   string
		memMgr *MemoryManager
		wrote  bool
	}{{"parent", memMgr, false}, {"child", child, true}} {
		for n := 0; n < hugePagePages; n++ {
			var b [1]byte
			if _, err := m.memMgr.CopyIn(ctx, block.Start+hostarch.Addr(n)*hostarch.PageSize, b[:], usermem.IOOpts{}); err != nil {
				t.Fatalf("%s reading page %d: %v", m.name, n, err)
			}
			want := byte(0)
			if m.wrote && n == written {
				want = 2
			}
			if b[0] != want {
				t.Fatalf("%s's page %d holds %d, want %d", m.name, n, b[0], want)
			}
		}
	}
}

// Under mapping pressure, a fork's write that copies 2 MiB whole reads the
// pages that it discarded as pread(2) does: they stay unallocated where they
// are, in the pages that its parent, which discarded them too, still maps.
//
// +checklocksignore: the test inspects MemoryManagers that nothing else uses.
func TestDensifyLeavesDiscardedPagesUnallocated(t *testing.T) {
	ctx, parent := shmemTestMemoryManager(t)
	defer parent.DecUsers(ctx)
	addr := mapPrivate(ctx, t, parent, 2*hostarch.HugePageSize)
	block := (addr + hostarch.HugePageSize - 1).HugeRoundDown()
	writePagesInRandomOrder(ctx, t, parent, block, hugePagePages, 1)
	// The parent discards every other page.
	for n := 1; n < hugePagePages; n += 2 {
		if err := parent.Decommit(block+hostarch.Addr(n)*hostarch.PageSize, hostarch.PageSize); err != nil {
			t.Fatalf("Decommit of page %d: %v", n, err)
		}
	}
	held := countedRSS(parent)
	child, err := cloneMemoryManagerMetadata(ctx, parent)
	if err != nil {
		t.Fatalf("cloneMemoryManagerMetadata: %v", err)
	}
	defer child.DecUsers(ctx)
	as := child.as
	child.as = pressureAddressSpace{as}
	before := densifiedBlocks.Load()
	// Every fourth page, which leaves the copies apart until the 2 MiB is
	// copied whole.
	for n := 0; n < hugePagePages; n += 4 {
		if _, err := child.CopyOut(ctx, block+hostarch.Addr(n)*hostarch.PageSize, []byte{2}, usermem.IOOpts{}); err != nil {
			t.Fatalf("writing page %d: %v", n, err)
		}
	}
	child.as = as
	if densifiedBlocks.Load() == before {
		t.Fatal("setup: the fork's writes never copied the 2 MiB whole")
	}
	if got := countedRSS(parent); got != held {
		t.Errorf("the parent's resident set after its fork copied the 2 MiB whole: %d bytes, want %d", got, held)
	}
	for n := 0; n < hugePagePages; n++ {
		pageAddr := block + hostarch.Addr(n)*hostarch.PageSize
		parentWant, childWant := byte(1), byte(1)
		if n%2 == 1 {
			parentWant, childWant = 0, 0
		} else if n%4 == 0 {
			childWant = 2
		}
		var b [1]byte
		if _, err := child.CopyIn(ctx, pageAddr, b[:], usermem.IOOpts{}); err != nil || b[0] != childWant {
			t.Fatalf("the fork reads %d from page %d (%v), want %d", b[0], n, err, childWant)
		}
		if _, err := parent.CopyIn(ctx, pageAddr, b[:], usermem.IOOpts{}); err != nil || b[0] != parentWant {
			t.Fatalf("the parent reads %d from page %d (%v), want %d", b[0], n, err, parentWant)
		}
	}
}

// A range noted after its pmas went, or over pages that the host holds, as
// when its pmas went or moved while its discarding was noted (see decommit),
// leaves the resident set as it is, and is pruned.
func TestLeftOverDiscardedRangesKeepResidentSet(t *testing.T) {
	ctx, memMgr := shmemTestMemoryManager(t)
	defer memMgr.DecUsers(ctx)
	const pages = 16
	const page = hostarch.PageSize
	addr := populatedPrivateMapping(ctx, t, memMgr, 2*pages*page)
	if err := memMgr.MUnmap(ctx, addr+pages*page, pages*page); err != nil {
		t.Fatalf("MUnmap: %v", err)
	}
	rss := countedRSS(memMgr)
	if memMgr.noteDiscarded([]hostarch.AddrRange{{Start: addr, End: addr + 2*pages*page}}) {
		t.Errorf("noting one range asked for a pruning")
	}
	if got := countedRSS(memMgr); got != rss {
		t.Errorf("resident set: %d bytes, want %d", got, rss)
	}
	if got := smapsRss(ctx, t, memMgr, addr); got != pages*page {
		t.Errorf("smaps Rss: %d bytes, want %d", got, pages*page)
	}
	memMgr.pruneDiscarded(nil)
	if discardedBytes, kept, _ := discardedState(memMgr); discardedBytes != 0 || kept != 0 {
		t.Errorf("after pruning: %d discarded bytes in %d ranges, want none", discardedBytes, kept)
	}
}

// An address space loaded from a saved one leaves the pages that the saved one
// discarded out of its resident set, as the saved one does.
func TestDiscardedRangesAreSaved(t *testing.T) {
	ctx, memMgr := shmemTestMemoryManager(t)
	defer memMgr.DecUsers(ctx)
	const pages, first, freed = 64, 8, 16
	const page = hostarch.PageSize
	addr := populatedPrivateMapping(ctx, t, memMgr, pages*page)
	base := countedRSS(memMgr) - pages*page
	if err := memMgr.Decommit(addr+first*page, freed*page); err != nil {
		t.Fatalf("Decommit: %v", err)
	}
	loaded, err := cloneMemoryManagerMetadata(ctx, memMgr)
	if err != nil {
		t.Fatalf("cloneMemoryManagerMetadata: %v", err)
	}
	defer loaded.DecUsers(ctx)
	if got, _, _ := discardedState(loaded); got != freed*page {
		t.Errorf("loaded %d discarded bytes, want %d", got, freed*page)
	}
	want := uint64((pages - freed) * page)
	if got := countedRSS(loaded) - base; got != want {
		t.Errorf("loaded resident set: %d bytes, want %d", got, want)
	}
	if got := countedRSS(memMgr) - base; got != want {
		t.Errorf("saved resident set: %d bytes, want %d", got, want)
	}
}

// ResidentSetSizes leaves out of anon the discarded pages that the host holds
// none of, as ResidentSetSize leaves them out of the RSS, although their pmas
// stay: the pages that mm maps shared stay file.
func TestResidentSetSizesLeavesDiscardedPagesOut(t *testing.T) {
	ctx, memMgr := shmemTestMemoryManager(t)
	defer memMgr.DecUsers(ctx)
	const pages, freed, shared = 64, 16, 32
	const page = hostarch.PageSize
	anon0, file0 := memMgr.ResidentSetSizes()
	addr := populatedPrivateMapping(ctx, t, memMgr, pages*page)
	fr, err := memMgr.mf.Allocate(shared*page, pgalloc.AllocOpts{Mode: pgalloc.AllocateAndCommit})
	if err != nil {
		t.Fatal(err)
	}
	file := NewSpecialMappable("[rss-test]", memMgr.mf, fr)
	defer file.DecRef(ctx)
	sharedAddr, err := memMgr.MMap(ctx, memmap.MMapOpts{
		Length: shared * page, MappingIdentity: file, Mappable: file, Perms: hostarch.Read, MaxPerms: hostarch.Read,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := memMgr.CopyIn(ctx, sharedAddr, make([]byte, shared*page), usermem.IOOpts{}); err != nil {
		t.Fatal(err)
	}
	if err := memMgr.Decommit(addr+8*page, freed*page); err != nil {
		t.Fatalf("Decommit: %v", err)
	}
	memMgr.discardedCount.Store(nil)
	anon, file1 := memMgr.ResidentSetSizes()
	if got, want := anon-anon0, uint64((pages-freed)*page); got != want {
		t.Errorf("anon grew by %d bytes, want %d: the private pages less those discarded", got, want)
	}
	if got, want := file1-file0, uint64(shared*page); got != want {
		t.Errorf("file grew by %d bytes, want %d: the shared pages", got, want)
	}
}
