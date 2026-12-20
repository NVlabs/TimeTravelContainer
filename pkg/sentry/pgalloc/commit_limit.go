// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package pgalloc

import (
	"errors"
	"math"
	"slices"
	"sort"
	"time"

	"gvisor.dev/gvisor/pkg/atomicbitops"
	"gvisor.dev/gvisor/pkg/gohacks"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
)

// SetCommitLimit has OverCommitLimit return true once f may have more than
// limit bytes of pages committed: in use, freed but not yet released,
// reserved by callers about to allocate them (see ReserveCommit), or released
// since (see SetCommitLimitFrom). 0 is no limit.
//
// A page counts from its allocation, before its user commits it, so that a
// caller that checks OverCommitLimit before letting a page's user at it never
// lets f have more than limit bytes committed, but for pages already handed
// out.
func (f *MemoryFile) SetCommitLimit(limit uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.commitLimit = limit
	f.commitFreed = 0
	f.kernelBase = f.kernelHeld.Load()
	f.accountLocked(0)
}

// SetCommitLimitFrom sets a commit limit of room bytes beyond accounted, the
// bytes that AccountedBytes or PopulatedUncommitted returned as the caller
// found how much more f may commit. The pages that f stops accounting from
// then until another limit is set count against the limit as if f still
// accounted them: the caller counts what they freed once it finds it, as it
// may have already, or not at all. A release decommits pages before f stops
// accounting them, so that a family whose check found the 128 MiB that a
// release freed gone from its cgroup, but still accounted, could allocate
// them twice over once f stopped accounting them: a population did, and the
// host killed the Sentry. And a limit shared with other processes counts
// pages only once the host holds them, so that freeing pages the host never
// held leaves no room.
func (f *MemoryFile) SetCommitLimitFrom(accounted, room uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	limit := accounted + room
	if limit < accounted {
		limit = math.MaxUint64
	}
	f.commitLimit = max(limit, 1)
	f.commitFreed = accounted - min(accounted, f.accountedBytes)
	f.kernelBase = f.kernelHeld.Load()
	f.accountLocked(0)
}

// HoldKernelBytes counts n bytes that the Sentry holds for f's applications
// outside f, in a kernel buffer such as a pipe's or a socket's, against f's
// commit limit, as Linux charges such buffers to the cgroup of the process
// that filled them, until ReleaseKernelBytes stops counting them. A commit
// limit counts only what the Sentry holds beyond what it held when the limit
// was set, which the check of the cgroup that set it saw there.
//
// The Sentry's own memory counted against a family's limit only as the
// family's checks saw it in the cgroup, every 100 ms, leaving the family a
// slack of 32 MiB in a cgroup of 256 MiB: a process that filled 512 pipes of
// 1 MiB, or as much in unix sockets, under systrap filled the cgroup between
// two checks, and the host killed the Sentry.
func (f *MemoryFile) HoldKernelBytes(n int64) {
	if limit := f.kernelLimit.Load(); f.kernelHeld.Add(n) >= limit && limit != 0 {
		f.overCommitLimit.Store(true)
	}
}

// ReleaseKernelBytes stops counting n bytes that HoldKernelBytes counted.
func (f *MemoryFile) ReleaseKernelBytes(n int64) {
	f.kernelHeld.Add(-n)
}

// CountKernelObjects counts n bytes that kernel objects the Sentry made for f's
// applications hold, such as sockets, files and tasks, against f's commit limit
// until it is next set, from a check of the cgroup, which saw them there; n
// need only be at least what they hold. Nothing releases them: a check counts
// what is left of them.
//
// Linux charges a kernel object to the memory cgroup of the process that
// makes it, as it makes it. The Sentry's counted against a family's limit
// only as its checks of the cgroup saw them, every 100 ms, and processes
// making tens of thousands of sockets, memfds or files a second filled a
// family's 256 MiB cgroup between two checks.
func (f *MemoryFile) CountKernelObjects(n int64) {
	f.HoldKernelBytes(n)
}

// OverCommitLimit returns true if f may have more pages committed than its
// commit limit; see SetCommitLimit.
func (f *MemoryFile) OverCommitLimit() bool {
	return f.overCommitLimit.Load()
}

// ErrOverCommitLimit is the error of an allocation with AllocOpts.Limited
// that would take what counts against its MemoryFile's commit limit (see
// SetCommitLimit and HoldKernelBytes) past the limit, which allocates nothing.
var ErrOverCommitLimit = errors.New("allocation would pass the commit limit")

// checkLimitedLocked returns ErrOverCommitLimit if opts is Limited and
// allocating length bytes would take what counts against f's commit limit
// past it.
//
// Preconditions: f.mu must be locked.
func (f *MemoryFile) checkLimitedLocked(length uint64, opts *AllocOpts) error {
	if !opts.Limited || f.commitLimit == 0 {
		return nil
	}
	if committing := f.committingLocked(); committing > f.commitLimit || length > f.commitLimit-committing {
		return ErrOverCommitLimit
	}
	return nil
}

// AccountedBytes returns the bytes of pages f may have committed: those in
// use, and those freed but not yet released.
func (f *MemoryFile) AccountedBytes() uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.accountedBytes
}

// CommitHeadroom returns how many more bytes of pages f may have committed
// before OverCommitLimit returns true, and false if f has no commit limit.
func (f *MemoryFile) CommitHeadroom() (uint64, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.commitLimit == 0 {
		return 0, false
	}
	return f.commitLimit - min(f.committingLocked(), f.commitLimit), true
}

// CommitReservation is room under a MemoryFile's commit limit that a caller
// reserved for pages it is about to allocate; see MemoryFile.ReserveCommit.
// The zero value holds nothing.
type CommitReservation struct {
	f     *MemoryFile
	bytes uint64
}

// ReserveCommit reserves as many of want bytes as CommitHeadroom leaves room
// for, for a caller about to allocate as many bytes of pages, and returns the
// reservation, which the caller Releases once it has allocated them, when
// they count against the limit themselves, and false if f has no commit
// limit, when it reserves nothing. Callers allocating at once so share the
// headroom rather than each taking all of it: the 64 processes of stress-ng's
// mmapfork, each populating a mapping of nearly 1 GiB, took a family past its
// cgroup's limit of 6 GiB within a second, and the host killed the Sentry.
//
// Until it is released, what a reservation holds counts against the commit
// limit as allocated bytes do, so that other allocations meanwhile, such as
// faults', do not take the room it holds.
func (f *MemoryFile) ReserveCommit(want uint64) (CommitReservation, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.commitLimit == 0 {
		return CommitReservation{}, false
	}
	bytes := min(want, f.commitLimit-min(f.committingLocked(), f.commitLimit))
	f.commitReserved += bytes
	f.accountLocked(0)
	return CommitReservation{f: f, bytes: bytes}, true
}

// Bytes returns the bytes r reserved.
func (r *CommitReservation) Bytes() uint64 {
	return r.bytes
}

// Release gives back what r holds, once the caller has allocated the pages it
// reserved room for, or has given up allocating them.
func (r *CommitReservation) Release() {
	if r.bytes == 0 {
		return
	}
	f := r.f
	f.mu.Lock()
	defer f.mu.Unlock()
	f.commitReserved -= min(r.bytes, f.commitReserved)
	r.bytes = 0
	f.accountLocked(0)
}

// SyscallAllocQuantum is the most bytes of pages that a system call allocates
// beyond the room that f's commit limit leaves, as a fault allocates 2 MiB at
// most; see ReserveForSyscall.
const SyscallAllocQuantum = 2 << 20

// ReserveForSyscall reserves room under f's commit limit for a system call
// that may restart (see SyscallMayRestart) and is about to allocate need
// bytes of pages, as ReserveCommit does. It returns the reservation, which
// the caller releases once it has allocated the pages, and how many bytes of
// them the call may allocate: all of them, unless they are more than both
// the room and SyscallAllocQuantum, when it may allocate the room, or
// SyscallAllocQuantum if that is more.
//
// A call allowed less than it needs allocates the first pages it needs that
// it is allowed, does nothing else, and returns ERESTARTNOINTR. Its task then
// waits before it runs application code while the family is over its limit,
// once the family's out-of-memory killer has killed a process, as Linux's
// kills one while the call allocates; and unless the task's process is the
// one killed, the call restarts and allocates the rest. A read of 1 GiB into
// a buffer that its reader had not touched allocated all of it at once,
// before the task got back to the check that waits, and the host killed the
// Sentry, taking every branch of the family with it.
func (f *MemoryFile) ReserveForSyscall(need uint64) (CommitReservation, uint64) {
	if need <= SyscallAllocQuantum {
		return CommitReservation{}, need
	}
	r, limited := f.ReserveCommit(need)
	if !limited || r.Bytes() >= need {
		return r, need
	}
	return r, max(r.Bytes(), SyscallAllocQuantum)
}

// populatedTTL is how long the pages that a population allocated count as
// about to be committed, unless the host holds them before: the application
// touches what it populated soon after, as Linux commits it at once, or may
// never touch it, as the pages a fault allocated around the one it touched,
// which a limit shared with other processes does not count.
const populatedTTL = 10 * time.Second

// populatedRange is pages that populations allocated, and when one of them was
// last noted (gohacks.Nanotime).
type populatedRange struct {
	fr    memmap.FileRange
	noted int64
}

// PopulatedUncommitted returns the bytes of the pages that populations
// allocated while f had a commit limit (see AllocOpts.Populating) that the
// host does not hold yet, and forgets those it holds, and those noted
// populatedTTL ago. A population maps what it allocates without committing
// it, if it maps more than 1 GiB at once, as mlockall does (see
// mm.MemoryManager.mapASWindowLocked), and the application then commits it as
// it touches it, with no fault the Sentry sees, where Linux commits it before
// the system call returns. A limit shared with other processes counts these
// pages (see kernel.memoryLimiter.held), but not the others that f has
// allocated and the host does not hold, which the application may never
// touch: those that madvise discarded, those that a fault allocated around the
// page it touched, and those restored that are still to be loaded.
//
// PopulatedUncommitted also returns the bytes that f accounted as it took the
// pages to look up. A population's pages are noted as they are accounted, so
// that every page of a population that those bytes count is looked up, and
// none allocated since is.
func (f *MemoryFile) PopulatedUncommitted() (uncommitted, accounted uint64) {
	now := gohacks.Nanotime()
	f.mu.Lock()
	accounted = f.accountedBytes
	if len(f.populated) == 0 {
		f.mu.Unlock()
		return 0, accounted
	}
	ranges := slices.Clone(f.populated)
	f.mu.Unlock()
	var expired []populatedRange
	var held []memmap.FileRange
	for _, p := range ranges {
		if now-p.noted >= int64(populatedTTL) {
			expired = append(expired, p)
			continue
		}
		n, ok := f.hostHeld(p.fr)
		switch {
		case !ok || n == 0:
			uncommitted += p.fr.Length()
		case n >= p.fr.Length():
			held = append(held, p.fr)
		default:
			// Look up each 2 MiB of the range, so that those the host holds
			// are forgotten, and later lookups take less.
			for start := p.fr.Start; start < p.fr.End; {
				piece := memmap.FileRange{Start: start, End: min(hostarch.HugePageRoundDown(start)+hostarch.HugePageSize, p.fr.End)}
				if n, ok := f.hostHeld(piece); !ok {
					uncommitted += piece.Length()
				} else if n >= piece.Length() {
					held = append(held, piece)
				} else {
					uncommitted += piece.Length() - n
				}
				start = piece.End
			}
		}
	}
	if len(expired) != 0 || len(held) != 0 {
		f.mu.Lock()
		// Pages noted again since, as pages freed and allocated again by a
		// population, are not forgotten.
		for _, p := range expired {
			f.forgetPopulatedNotedLocked(p.fr, p.noted)
		}
		for _, fr := range held {
			f.forgetPopulatedNotedLocked(fr, now)
		}
		f.mu.Unlock()
	}
	return uncommitted, accounted
}

// noPopulatedCachestat is set once the host has failed a cachestat(2) of
// populated pages, which hostHeld looks up with mincore(2) since.
var noPopulatedCachestat atomicbitops.Uint32

// hostHeld returns how many bytes of fr the host holds, in memory or in swap
// (cachestat(2)), or in memory (mincore(2), before Linux 6.5); and false if it
// could not find out.
func (f *MemoryFile) hostHeld(fr memmap.FileRange) (uint64, bool) {
	if f.backing != nil {
		var buf [512]byte
		var held uint64
		for start := fr.Start; start < fr.End; {
			part := memmap.FileRange{Start: start, End: min(start+uint64(len(buf))*hostarch.PageSize, fr.End)}
			committed := buf[:part.Length()/hostarch.PageSize]
			if err := f.backing.QueryCommitment(part, committed); err != nil {
				return 0, false
			}
			for _, c := range committed {
				held += uint64(c&1) * hostarch.PageSize
			}
			start = part.End
		}
		return held, true
	}
	if noPopulatedCachestat.Load() == 0 {
		cached, evicted, err := hostCachestat(int(f.file.Fd()), fr)
		if err == nil {
			return (cached + evicted) * hostarch.PageSize, true
		}
		noPopulatedCachestat.Store(1)
	}
	var vec [512]byte
	var held uint64
	if err := f.withMappingSlicesNoWait(fr, hostarch.Read, func(s []byte) error {
		for len(s) != 0 {
			n := min(len(s), len(vec)*hostarch.PageSize)
			if err := mincore(s[:n], vec[:n/hostarch.PageSize]); err != nil {
				return err
			}
			for _, v := range vec[:n/hostarch.PageSize] {
				held += uint64(v&1) * hostarch.PageSize
			}
			s = s[n:]
		}
		return nil
	}); err != nil {
		return 0, false
	}
	return held, true
}

// HostHoldsNone returns true if the host holds none of fr's pages, in memory
// or in swap, as of pages that madvise discarded and that nothing wrote since;
// and false if it holds some, or cannot tell. A page is freed on its word, so
// that it asks lseek(2) where cachestat(2) fails, rather than mincore(2), which
// finds a page swapped out as one the host holds none of.
func (f *MemoryFile) HostHoldsNone(fr memmap.FileRange) bool {
	if f.backing != nil {
		n, ok := f.hostHeld(fr)
		return ok && n == 0
	}
	if noPopulatedCachestat.Load() == 0 {
		if cached, evicted, err := hostCachestat(int(f.file.Fd()), fr); err == nil {
			return cached+evicted == 0
		}
		noPopulatedCachestat.Store(1)
	}
	data, err := hostDataRanges(int(f.file.Fd()), fr)
	return err == nil && len(data) == 0
}

// notePopulatedLocked notes fr, pages that a population allocated, if f has a
// commit limit, as they are accounted; see PopulatedUncommitted.
//
// Preconditions: f.mu must be locked.
func (f *MemoryFile) notePopulatedLocked(fr memmap.FileRange) {
	if f.commitLimit == 0 {
		return
	}
	// Merge fr with the ranges it overlaps or adjoins, noted now.
	i := sort.Search(len(f.populated), func(k int) bool { return f.populated[k].fr.End >= fr.Start })
	j := i
	for ; j < len(f.populated) && f.populated[j].fr.Start <= fr.End; j++ {
		fr.Start = min(fr.Start, f.populated[j].fr.Start)
		fr.End = max(fr.End, f.populated[j].fr.End)
	}
	f.populated = slices.Replace(f.populated, i, j, populatedRange{fr: fr, noted: gohacks.Nanotime()})
}

// forgetPopulatedLocked forgets fr's pages as populated.
//
// Preconditions: f.mu must be locked.
func (f *MemoryFile) forgetPopulatedLocked(fr memmap.FileRange) {
	f.forgetPopulatedNotedLocked(fr, math.MaxInt64)
}

// forgetPopulatedNotedLocked forgets fr's pages as populated where they were
// last noted at or before noted.
//
// Preconditions: f.mu must be locked.
func (f *MemoryFile) forgetPopulatedNotedLocked(fr memmap.FileRange, noted int64) {
	if len(f.populated) == 0 {
		return
	}
	i := sort.Search(len(f.populated), func(k int) bool { return f.populated[k].fr.End > fr.Start })
	j := i
	for j < len(f.populated) && f.populated[j].fr.Start < fr.End {
		j++
	}
	if i == j {
		return
	}
	var buf [2]populatedRange
	keep := buf[:0]
	for _, p := range f.populated[i:j] {
		if p.noted > noted {
			keep = append(keep, p)
			continue
		}
		if p.fr.Start < fr.Start {
			keep = append(keep, populatedRange{fr: memmap.FileRange{Start: p.fr.Start, End: fr.Start}, noted: p.noted})
		}
		if p.fr.End > fr.End {
			keep = append(keep, populatedRange{fr: memmap.FileRange{Start: fr.End, End: p.fr.End}, noted: p.noted})
		}
	}
	f.populated = slices.Replace(f.populated, i, j, keep...)
}

// HasWaste returns true if f may have waste: pages freed but not yet released,
// which its releaser releases soon after they are freed, unless it is held;
// within two keepPeriods those it keeps for their homes' owners, and at once
// while OverCommitLimit is true.
func (f *MemoryFile) HasWaste() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.haveWaste
}

// accountLocked adds delta to f.accountedBytes.
//
// Preconditions: f.mu must be locked.
func (f *MemoryFile) accountLocked(delta int64) {
	f.accountedBytes = uint64(int64(f.accountedBytes) + delta)
	if delta < 0 && f.commitLimit != 0 {
		f.commitFreed += uint64(-delta)
	}
	if f.commitLimit == 0 {
		if f.kernelLimit.Load() != 0 {
			f.kernelLimit.Store(0)
		}
		if f.overCommitLimit.Load() {
			f.overCommitLimit.Store(false)
		}
		return
	}
	// The kernel buffers' bytes may grow to the room the pages leave beyond
	// what they held when the limit was set; see HoldKernelBytes.
	pages := f.accountedBytes + f.commitReserved + f.commitFreed
	room := f.commitLimit - min(pages, f.commitLimit)
	limit := int64(0)
	if room < math.MaxInt64/2 && f.kernelBase < math.MaxInt64/2 {
		limit = max(f.kernelBase, 0) + int64(room) + 1
	}
	if f.kernelLimit.Load() != limit {
		f.kernelLimit.Store(limit)
	}
	// Every task reads overCommitLimit before it runs application code, and
	// pages are accounted as they are allocated and freed: only a change
	// moves its cache line.
	over := pages > f.commitLimit || (limit != 0 && f.kernelHeld.Load() >= limit)
	if f.overCommitLimit.Load() != over {
		f.overCommitLimit.Store(over)
	}
}

// committingLocked returns the bytes that count against f's commit limit; see
// SetCommitLimit and HoldKernelBytes.
//
// Preconditions: f.mu must be locked.
func (f *MemoryFile) committingLocked() uint64 {
	committing := f.accountedBytes + f.commitReserved + f.commitFreed
	if grown := f.kernelHeld.Load() - f.kernelBase; grown > 0 {
		committing += uint64(grown)
	}
	return committing
}

// recountAccountedLocked sets f.accountedBytes from f.memAcct, which a load
// replaced whole.
//
// Preconditions: f.mu must be locked.
func (f *MemoryFile) recountAccountedLocked() {
	f.accountedBytes = 0
	for seg := f.memAcct.FirstSegment(); seg.Ok(); seg = seg.NextSegment() {
		f.accountedBytes += seg.Range().Length()
	}
	f.accountLocked(0)
}
