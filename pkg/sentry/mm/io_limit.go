// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package mm

import (
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/sentry/pgalloc"
)

// reserveIOLocked bounds what getting pmas for ars, for I/O of type at in
// ctx, allocates by the room left under mm's commit limit, if ctx's system
// call may restart; see pgalloc.MemoryFile.ReserveForSyscall. It returns the
// reservation, which the caller releases once it has the pmas, and true if
// the caller may get pmas for all of ars. Otherwise it has got pmas for as
// much of ars as the call may allocate, and the caller does no I/O and
// returns ERESTARTNOINTR: a read or write moves all its bytes or none, as on
// Linux, where only a bad address ends one short.
//
// I/O of no more than pgalloc.SyscallAllocQuantum bytes is never bounded, so
// that the kernel's own, such as a signal frame's, never restarts.
//
// Preconditions: vmas exist for all addresses in ars.
//
// +checklocksread:mm.mappingMu
// +checklocks:mm.activeMu
func (mm *MemoryManager) reserveIOLocked(ctx context.Context, ars hostarch.AddrRangeSeq, at hostarch.AccessType) (pgalloc.CommitReservation, bool) {
	if ars.NumBytes() <= pgalloc.SyscallAllocQuantum || !pgalloc.SyscallMayRestart(ctx) {
		return pgalloc.CommitReservation{}, true
	}
	need := mm.ioAllocBytesLocked(ars, at)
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
