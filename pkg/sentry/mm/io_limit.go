// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package mm

import (
	"errors"

	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/sentry/pgalloc"
)

// errIORefused is withNewInternalMappings' error when the memory limit
// refused the pages its I/O needs, before the I/O did anything.
var errIORefused = errors.New("I/O refused pages past the memory limit")

// limitIOContext returns the context in which I/O in ctx gets pmas, having
// reserved r (see reserveIOLocked): one that limits the pages it allocates
// (see pgalloc.IsLimited), if limited and r reserved nothing. Pages that r
// holds room for count against the limit already.
func limitIOContext(ctx context.Context, r *pgalloc.CommitReservation, limited bool) context.Context {
	if !limited || r.Bytes() != 0 {
		return ctx
	}
	return context.WithValue(ctx, pgalloc.CtxLimited, true)
}

// ioRefused returns true if err, the error that ended getting pmas for
// limited I/O short of what it needs, is the limit's refusal.
func ioRefused(err error, limited bool) bool {
	return limited && errors.Is(err, pgalloc.ErrOverCommitLimit)
}

// waitForIOMemory waits for room under the memory limit for I/O in ctx whose
// pages the limit refused, as a task waits for a fault's (see
// kernel.runApp), and returns true if the I/O tries again limited, false if
// it tries again allocating past the limit, or the error the I/O returns
// instead.
//
// I/O whose context has no task to wait, as AIO's, allocates past the limit,
// as all I/O did. A task killed while it waits returns EINTR, as its process
// exits. A task interrupted otherwise, as by a signal, allocates past the
// limit, as Linux charges a cgroup past its limit for what it does not fail:
// I/O does not know whether its system call may restart, nor, as for a
// signal frame, whether it has one. So does a task that the family's
// out-of-memory killer lets go past the limit, as it does before it kills
// again while the processes it killed have yet to exit: they may wait for a
// lock that the task's system call holds. So does I/O in a family that is
// within its limit, as two 2 MiB pages may be more than the room it has.
//
// The I/O of a system call allocated all its pages past the limit, but for
// what it read or wrote beyond 2 MiB (see reserveIOLocked), and the processes
// of a family, each reading 2 MiB into a page shared with its parent as they
// were let run after a kill, took it past its limit together.
func waitForIOMemory(ctx context.Context) (bool, error) {
	w := pgalloc.MemoryWaiterFromContext(ctx)
	if w == nil {
		return false, nil
	}
	if w.WaitForMemory() {
		return true, nil
	}
	if w.Killed() {
		return false, linuxerr.EINTR
	}
	return false, nil
}

// reserveIOLocked bounds what getting pmas for ars, for I/O of type at in
// ctx, allocates by the room left under mm's commit limit, if ctx's system
// call may restart; see pgalloc.MemoryFile.ReserveForSyscall. It returns the
// reservation, which the caller releases once it has the pmas, and true if
// the caller may get pmas for all of ars. Otherwise it has got pmas for as
// much of ars as the call may allocate, and the caller does no I/O and
// returns ERESTARTNOINTR: a read or write moves all its bytes or none, as on
// Linux, where only a bad address ends one short.
//
// I/O of no more than pgalloc.SyscallAllocQuantum bytes is not bounded, so
// that the kernel's own, such as a signal frame's, never restarts, unless its
// ranges, which only the vectored I/O of a system call has more than one of,
// would allocate more than smallIOAllocMax bytes: a readv(2) of 2 MiB in
// 1,024 iovecs, each in a 2 MiB page of its own that its reader had not
// touched, would allocate 2 GiB at once, and all of it past the family's
// memory limit if its task does not wait for room (see waitForIOMemory).
//
// Preconditions: vmas exist for all addresses in ars.
//
// +checklocksread:mm.mappingMu
// +checklocks:mm.activeMu
func (mm *MemoryManager) reserveIOLocked(ctx context.Context, ars hostarch.AddrRangeSeq, at hostarch.AccessType) (pgalloc.CommitReservation, bool) {
	small := ars.NumBytes() <= pgalloc.SyscallAllocQuantum
	if (small && ars.NumRanges() <= 1) || !pgalloc.SyscallMayRestart(ctx) {
		return pgalloc.CommitReservation{}, true
	}
	need := mm.ioAllocBytesLocked(ars, at)
	if small && need <= smallIOAllocMax {
		return pgalloc.CommitReservation{}, true
	}
	r, allowed := mm.mf.ReserveForSyscall(need)
	if allowed >= need {
		return r, true
	}
	// The pages count against a limit shared with other processes before the
	// host holds them, as a population's do (see
	// pgalloc.MemoryFile.PopulatedUncommitted): the I/O that touches them
	// waits for the restart.
	prefix := mm.ioAllocPrefixLocked(ars, at, allowed)
	_, err := mm.getVecPMAsLocked(context.WithValue(ctx, pgalloc.CtxPopulating, true), prefix, at, false /* callerIndirectCommit */)
	r.Release()
	// The prefix holds the error that ends the I/O, which getting pmas for
	// ars meets having allocated no more than for the prefix.
	return pgalloc.CommitReservation{}, err != nil
}

// smallIOAllocMax is the most bytes of pages that getting pmas for I/O of one
// range of no more than pgalloc.SyscallAllocQuantum bytes allocates: those of
// the two 2 MiB pages that the range may span, which a private anonymous
// mapping allocates whole (see forEachIOAllocLocked).
const smallIOAllocMax = 2 * pgalloc.SyscallAllocQuantum

// forEachIOAllocLocked calls fn, in order of addresses, with each range of
// addresses whose pages getting pmas for ars, for an access of type at, may
// allocate, and the suffix of ars starting at the range of ars whose pmas
// allocate them, until fn returns false. They are those of no pma: in the 2
// MiB pages around ars of a private anonymous mapping, which allocates them
// whole (see getPMAsInternalLocked), and in ars of other mappings; and, for a
// write, those that copy on write: the 2 MiB of a huge pma, and in ars of
// others. Those of a pma that the write may own rather than copy are counted
// too, which getting pmas for them makes the I/O's to write in place.
//
// Preconditions: vmas exist for all addresses in ars.
//
// +checklocksread:mm.mappingMu
// +checklocksread:mm.activeMu
func (mm *MemoryManager) forEachIOAllocLocked(ars hostarch.AddrRangeSeq, at hostarch.AccessType, fn func(arsit hostarch.AddrRangeSeq, alloc hostarch.AddrRange) bool) {
	for arsit := ars; !arsit.IsEmpty(); arsit = arsit.Tail() {
		ar := arsit.Head()
		end, ok := ar.End.RoundUp()
		if !ok {
			end = ar.End.RoundDown()
		}
		par := hostarch.AddrRange{Start: ar.Start.RoundDown(), End: end}
		if par.Length() == 0 {
			continue
		}
		hugeAR := hugepageAligned(par)
		for vseg := mm.vmas.FindSegment(par.Start); vseg.Ok() && vseg.Start() < par.End; vseg = vseg.NextSegment() {
			span := par
			if vseg.ValuePtr().mappable == nil {
				span = hugeAR
			}
			span = span.Intersect(vseg.Range())
			pseg, pgap := mm.pmas.Find(span.Start)
		pmaLoop:
			for {
				var alloc hostarch.AddrRange
				switch {
				case pseg.Ok() && pseg.Start() < span.End:
					if p := pseg.ValuePtr(); at.Write && p.needCOW {
						cowAR := par
						if p.huge {
							cowAR = hugeAR
						}
						alloc = pseg.Range().Intersect(cowAR).Intersect(span)
					}
					pseg, pgap = pseg.NextNonEmpty()
				case pgap.Ok() && pgap.Start() < span.End:
					alloc = pgap.Range().Intersect(span)
					pseg, pgap = pgap.NextSegment(), pmaGapIterator{}
				default:
					break pmaLoop
				}
				if alloc.Length() != 0 && !fn(arsit, alloc) {
					return
				}
			}
		}
	}
}

// ioAllocBytesLocked returns how many bytes of pages getting pmas for ars,
// for an access of type at, may allocate; see forEachIOAllocLocked.
//
// +checklocksread:mm.mappingMu
// +checklocksread:mm.activeMu
func (mm *MemoryManager) ioAllocBytesLocked(ars hostarch.AddrRangeSeq, at hostarch.AccessType) uint64 {
	var need uint64
	mm.forEachIOAllocLocked(ars, at, func(_ hostarch.AddrRangeSeq, alloc hostarch.AddrRange) bool {
		need += uint64(alloc.Length())
		return true
	})
	return need
}

// ioAllocPrefixLocked returns the prefix of ars, ending at a 2 MiB boundary
// or at the end of one of its ranges, whose pmas allocate at least budget
// bytes of the pages that getting pmas for ars, for an access of type at,
// may allocate, or ars if they are fewer; see forEachIOAllocLocked.
//
// Preconditions: budget > 0.
//
// +checklocksread:mm.mappingMu
// +checklocksread:mm.activeMu
func (mm *MemoryManager) ioAllocPrefixLocked(ars hostarch.AddrRangeSeq, at hostarch.AccessType, budget uint64) hostarch.AddrRangeSeq {
	prefix := ars
	var got uint64
	mm.forEachIOAllocLocked(ars, at, func(arsit hostarch.AddrRangeSeq, alloc hostarch.AddrRange) bool {
		if got+uint64(alloc.Length()) < budget {
			got += uint64(alloc.Length())
			return true
		}
		// The pages before ar's start that its first 2 MiB page holds are
		// allocated with those of ar.
		ar := arsit.Head()
		end := max(alloc.Start+hostarch.Addr(budget-got), ar.Start+1)
		if hugeEnd, ok := end.HugeRoundUp(); ok {
			end = hugeEnd
		}
		prefix = truncatedAddrRangeSeq(ars, arsit, min(end, ar.End))
		return false
	})
	return prefix
}
