// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package tmpfs

import (
	"errors"

	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/sentry/fsutil"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/pgalloc"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
	"gvisor.dev/gvisor/pkg/usermem"
)

// limitedContext is the context of the copies that a limited write makes (see
// regularFileReadWriter.limited).
var limitedContext = context.WithValue(context.Background(), pgalloc.CtxLimited, true)

// pwrite returns the number of bytes written, final offset and error. The
// final offset should be ignored by PWrite.
//
// A write of 2 MiB or less, for which reserveFillLocked reserves no room
// under the commit limit, allocates its pages limited until it has written a
// byte (see pgalloc.IsLimited): where the limit refuses them, it has written
// nothing, and its task waits for the family to be within its limit without
// the file's lock, then tries again, as I/O to an application's memory does
// (see pgalloc.WaitForMemory). The processes of a family, each writing 2 MiB
// to a file of its own in /dev/shm as they were let run after a kill, took it
// past its limit together.
func (fd *regularFileFD) pwrite(ctx context.Context, src usermem.IOSequence, offset int64, opts vfs.WriteOptions) (written, finalOff int64, err error) {
	limited := true
	for {
		written, finalOff, err = fd.pwriteOnce(ctx, src, offset, opts, limited)
		if !limited || written != 0 || !errors.Is(err, pgalloc.ErrOverCommitLimit) {
			return written, finalOff, err
		}
		if limited, err = pgalloc.WaitForMemory(ctx); err != nil {
			return 0, offset, err
		}
	}
}

// Allocate implements vfs.FileDescriptionImpl.Allocate.
//
// fallocate(2) of 2 MiB or less fills limited, as a small write does (see
// pwrite): where the limit refuses the pages, its task waits for room without
// the file's lock, then tries again.
func (fd *regularFileFD) Allocate(ctx context.Context, mode, offset, length uint64) error {
	limited := true
	for {
		err := fd.allocate(ctx, mode, offset, length, limited)
		if !limited || !errors.Is(err, pgalloc.ErrOverCommitLimit) {
			return err
		}
		if limited, err = pgalloc.WaitForMemory(ctx); err != nil {
			return err
		}
	}
}

// noteRefusedFillLocked notes, if err is the commit limit's refusal of pages
// that fallocate(2) fills in mr, that those it filled past the file's end
// before the refusal go if the call never completes, as when its process is
// killed while its task waits for room (see regularFileFD.filledAhead).
//
// Preconditions: The file's inode.mu is locked.
func (fd *regularFileFD) noteRefusedFillLocked(err error, mr memmap.MappableRange) {
	if errors.Is(err, pgalloc.ErrOverCommitLimit) {
		fd.noteFilledAheadLocked(mr)
	}
}

// reserveFillLocked bounds what filling the holes of fd's file's data in mr,
// for a write if write is true and for fallocate(2) otherwise, allocates by
// the room left under the commit limit, if ctx's system call may restart; see
// pgalloc.MemoryFile.ReserveForSyscall. A write also copies the pages in mr
// that the file shares with another branch since a live fork (see
// regularFile.copyOnWriteLocked). It returns the reservation, which the
// caller releases once it has filled them, and true if the caller may fill
// all of them. Otherwise it has filled, or copied, as many of the first as
// the call may allocate, as fallocate(FALLOC_FL_KEEP_SIZE) does, and the
// caller does nothing else and returns ERESTARTNOINTR: a write writes all its
// bytes or none, and an allocation allocates all its pages or none. What it
// filled past the file's end goes when fd is released if the call never
// restarts, as when the family's out-of-memory killer kills its process (see
// regularFileFD.filledAhead); the copies stay the file's, as those of a write
// that the restart would make.
//
// Preconditions:
//   - The file's inode.mu is locked.
//   - The file's inode.fs.diskVolume == nil.
//   - mr is page-aligned.
func (fd *regularFileFD) reserveFillLocked(ctx context.Context, mr memmap.MappableRange, write bool) (pgalloc.CommitReservation, bool) {
	if mr.Length() <= pgalloc.SyscallAllocQuantum || !pgalloc.SyscallMayRestart(ctx) {
		fd.filledAhead = memmap.MappableRange{}
		return pgalloc.CommitReservation{}, true
	}
	rf := fd.inode().impl.(*regularFile)
	rf.dataMu.RLock()
	// A write to a file sealed against writes fills nothing.
	sealed := write && rf.seals&linux.F_SEAL_WRITE != 0
	need := rf.dataSet().PagesToFill(mr, mr) << hostarch.PageShift
	if write && rf.cow != nil {
		need += rf.cow.SpanRange(mr)
	}
	rf.dataMu.RUnlock()
	if sealed {
		fd.filledAhead = memmap.MappableRange{}
		return pgalloc.CommitReservation{}, true
	}
	r, allowed := rf.inode.fs.mf.ReserveForSyscall(need)
	if allowed >= need {
		fd.filledAhead = memmap.MappableRange{}
		return r, true
	}
	rf.dataMu.RLock()
	var shared *fsutil.FileRangeSet
	if write {
		shared = rf.cow
	}
	prefix := memmap.MappableRange{Start: mr.Start, End: fillPrefixEnd(rf.dataSet(), shared, mr, allowed)}
	rf.dataMu.RUnlock()
	err := rf.allocateLocked(ctx, linux.FALLOC_FL_KEEP_SIZE, prefix.End, prefix, pgalloc.MemoryCgroupIDFromContext(ctx))
	if err == nil && write {
		err = rf.unshareLocked(ctx, prefix)
	}
	r.Release()
	if err != nil {
		// The prefix holds the error that ends the fill, such as a full
		// filesystem's, which filling mr meets having allocated no more
		// than for the prefix.
		fd.filledAhead = memmap.MappableRange{}
		return pgalloc.CommitReservation{}, true
	}
	fd.noteFilledAheadLocked(mr)
	return pgalloc.CommitReservation{}, false
}

// noteFilledAheadLocked notes that a write or fallocate(2) through fd that has
// yet to complete may have filled pages in mr past its file's end (see
// regularFileFD.filledAhead).
//
// Preconditions: The file's inode.mu is locked.
func (fd *regularFileFD) noteFilledAheadLocked(mr memmap.MappableRange) {
	if fd.filledAhead.Length() == 0 {
		fd.filledAhead = mr
	} else {
		fd.filledAhead.Start = min(fd.filledAhead.Start, mr.Start)
		fd.filledAhead.End = max(fd.filledAhead.End, mr.End)
	}
}

// dropFilledAheadLocked gives back the pages of rf's data past its end in mr,
// which a write or fallocate(2) filled before it restarted, and never
// completed (see regularFileFD.filledAhead), as Linux's mm/shmem.c:
// shmem_fallocate() gives back what it allocated once a fatal signal
// interrupts it: the file and its times stay as they were. Pages past the
// end that an earlier fallocate(FALLOC_FL_KEEP_SIZE) allocated in mr go too,
// where Linux keeps them; they hold only zeroes.
//
// Preconditions: rf.inode.mu is locked. mr is page-aligned.
func (rf *regularFile) dropFilledAheadLocked(ctx context.Context, mr memmap.MappableRange) {
	end, ok := hostarch.PageRoundUp(rf.size.Load())
	if !ok {
		return
	}
	if mr.Start = max(mr.Start, end); mr.Start >= mr.End {
		return
	}
	rf.mapsMu.Lock()
	defer rf.mapsMu.Unlock()
	rf.dataMu.Lock()
	if rf.dataSet().IsEmptyRange(mr) {
		rf.dataMu.Unlock()
		return
	}
	var freed []memmap.FileRange
	if rf.cow != nil {
		rf.cow.RemoveRange(mr)
		if rf.cow.IsEmpty() {
			rf.cow = nil
		}
	}
	rf.data.RemoveRangeWith(mr, func(seg fsutil.FileRangeIterator) {
		freed = append(freed, seg.FileRange())
		rf.subDataPagesLocked(seg.Range().Length() >> hostarch.PageShift)
	})
	rf.dropEmptyDataLocked()
	rf.dataMu.Unlock()
	// Nothing translates past the file's end (see Translate), but as
	// punchHoleLocked.
	rf.mappingSet().Invalidate(mr, memmap.InvalidateOpts{})
	var pages uint64
	for _, fr := range freed {
		rf.inode.fs.mf.DecRef(fr)
		pages += fr.Length() >> hostarch.PageShift
	}
	rf.inode.fs.unaccountPages(pages)
}

// unshareLocked gives rf pages of its own for those in mr that it shares with
// another branch since a live fork, as a write to them does (see
// regularFileReadWriter.WriteFromBlocks).
//
// Preconditions: rf.inode.mu is locked. mr is page-aligned.
func (rf *regularFile) unshareLocked(ctx context.Context, mr memmap.MappableRange) error {
	rf.mapsMu.Lock()
	defer rf.mapsMu.Unlock()
	rf.dataMu.RLock()
	shared := rf.cow != nil && !rf.cow.IsEmptyRange(mr)
	rf.dataMu.RUnlock()
	if !shared {
		return nil
	}
	// The translations of the file that the branch made before the fork
	// map the pages it shares.
	rf.mappingSet().Invalidate(mr, memmap.InvalidateOpts{})
	rf.dataMu.Lock()
	defer rf.dataMu.Unlock()
	return rf.copyOnWriteLocked(ctx, mr)
}

// fillPrefixEnd returns the end of the shortest prefix of mr, ending at a 2
// MiB boundary or at mr.End, whose holes in data, and pages in shared if it
// is not nil, hold at least n bytes, or mr.End if they hold fewer. The pages
// in shared are in data.
//
// Preconditions: mr is page-aligned. n > 0.
func fillPrefixEnd(data, shared *fsutil.FileRangeSet, mr memmap.MappableRange, n uint64) uint64 {
	var got uint64
	gap := data.LowerBoundGap(mr.Start)
	var seg fsutil.FileRangeIterator
	if shared != nil {
		seg = shared.LowerBoundSegment(mr.Start)
	}
	for {
		var r memmap.MappableRange
		gapOK := gap.Ok() && gap.Start() < mr.End
		segOK := seg.Ok() && seg.Start() < mr.End
		switch {
		case gapOK && (!segOK || gap.Start() < seg.Start()):
			r = gap.Range().Intersect(mr)
			gap = gap.NextGap()
		case segOK:
			r = seg.Range().Intersect(mr)
			seg = seg.NextSegment()
		default:
			return mr.End
		}
		if got+r.Length() < n {
			got += r.Length()
			continue
		}
		end := r.Start + (n - got)
		if hugeEnd, ok := hostarch.HugePageRoundUp(end); ok {
			end = hugeEnd
		}
		return min(end, mr.End)
	}
}

// madeFileBytes is what a file, such as a directory, a symbolic link or a
// memfd, counts against the memory limit of the family whose process makes it,
// as it makes it (see pgalloc.MemoryFile.CountKernelObjects): about three times
// what the cgroup holding the Sentry grew by for each memfd, 1.4 KiB, as a
// process made a hundred thousand, and more than it grew by for each file that
// a process made in a directory, 1 to 1.5 KiB.
const madeFileBytes = 4 << 10

// countFile counts a file made in ctx; see madeFileBytes.
func countFile(ctx context.Context) {
	pgalloc.CountKernelObjectsFromContext(ctx, madeFileBytes)
}
