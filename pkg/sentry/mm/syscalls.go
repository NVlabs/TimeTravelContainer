// Copyright 2018 The gVisor Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package mm

import (
	"errors"
	"fmt"
	"time"

	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/rand"
	"gvisor.dev/gvisor/pkg/sentry/kernel/auth"
	"gvisor.dev/gvisor/pkg/sentry/kernel/futex"
	"gvisor.dev/gvisor/pkg/sentry/limits"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/pgalloc"
	"gvisor.dev/gvisor/pkg/sentry/platform"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
)

// HandleUserFault handles an application page fault. sp is the faulting
// application thread's stack pointer. It returns pgalloc.ErrOverCommitLimit,
// or a memmap.BusError of it (see errors.Is), having mapped nothing at the
// faulting address, if the pages the fault needs, its own or those that a
// Mappable fills for it, would take mm's family past its memory limit: the
// caller waits for the family to be within it, and the application faults
// again.
//
// Preconditions: mm.as != nil.
//
// +checklocksexclude:mm.mappingMu
// +checklocksexclude:mm.activeMu
func (mm *MemoryManager) HandleUserFault(ctx context.Context, addr hostarch.Addr, at hostarch.AccessType, sp hostarch.Addr) error {
	return mm.HandleThreadUserFault(ctx, addr, at, sp, nil)
}

// HandleThreadUserFault is HandleUserFault for an application thread that
// keeps its own run of write faults that break copy-on-write in run (see
// WriteRun).
//
// Preconditions: mm.as != nil. The caller is the thread's task goroutine.
//
// +checklocksexclude:mm.mappingMu
// +checklocksexclude:mm.activeMu
func (mm *MemoryManager) HandleThreadUserFault(ctx context.Context, addr hostarch.Addr, at hostarch.AccessType, sp hostarch.Addr, run *WriteRun) error {
	mm.faulting.Add(1)
	defer mm.faulting.Add(-1)
	addr = hostarch.UntaggedUserAddr(addr)
	ar, ok := addr.RoundDown().ToRange(uint64(hostarch.PageSize))
	if !ok {
		return linuxerr.EFAULT
	}

	// Don't bother trying existingPMAsLocked; in most cases, if we did have
	// existing pmas, we wouldn't have faulted.

	// Ensure that we have a usable vma. Here and below, since we are only
	// asking for a single page, there is no possibility of partial success,
	// and any error is immediately fatal.
	mm.mappingMu.RLock()
	vseg, _, err := mm.getVMAsLocked(ctx, ar, at, false)
	if err != nil {
		mm.mappingMu.RUnlock()
		return err
	}

	// Ensure that we have a usable pma.
	mm.activeMu.Lock()
	faulted := ar
	if at.Write {
		ar = mm.writeFaultRangeLocked(vseg, ar, run)
	}
	remap := faultRemap{ar: ar, userFault: true}
	defer remap.release()
	pseg, pend, err := mm.getPMAsRemappingLocked(ctx, vseg, ar, at, true /* callerIndirectCommit */, false /* forPin */, &remap)
	mm.mappingMu.RUnlock()
	if err != nil {
		if pend.Start() < faulted.End {
			// Nothing will map ar now, and what was replaced in it before
			// the failure is still mapped to what it replaced.
			mm.unmapASLocked(ar)
			mm.activeMu.Unlock()
			return err
		}
		// The page that faulted is usable. What failed was making pages
		// ahead of it usable, and the application meets that failure if it
		// touches them.
		ar.End = pend.Start()
	}

	// Downgrade to a read-lock on activeMu since we don't need to mutate pmas
	// anymore.
	mm.activeMu.DowngradeLock()

	// Map the faulted page into the active AddressSpace: only it and what the
	// fault inserted, if it inserted pmas (see mapASWindowLocked).
	var window hostarch.AddrRange
	if inserted := remap.inserted; inserted.Length() != 0 {
		window = hostarch.AddrRange{Start: min(inserted.Start, ar.Start), End: max(inserted.End, ar.End)}
	}
	effect := memmap.PlatformEffectDefault
	held := remap.recycled
	if mm.hostKeepsPageTables() && mm.faulting.Load() == 1 {
		held += remap.copied
	}
	if window.Length() != 0 && held*2 >= uint64(window.Length()) {
		// Most of the window recycles pages that the application freed
		// after it touched them, which the host holds still (see
		// pgalloc.AllocOpts.Recycled): it touches them again, likely, each
		// with a fault of the host's unless the mapping commits them at
		// once, which costs far less. Allocators that free memory and take
		// it back soon, as glibc's and OpenMP runtimes' do, faulted twice
		// as long per page.
		//
		// Or most of it copies pages to break copy-on-write, which the
		// host holds as the copy wrote them, and which the application
		// touches: it wrote one, and a copy ahead is for a sweep. One
		// thread rewriting memory after a fork took 1.3 to 2.4 times as
		// long a page with them uncommitted, where the host keeps the
		// application's page tables. They count only there, and only
		// while no other thread of the address space faults: the stub
		// thread that maps for all of a process's threads fills their
		// page tables in turn as it commits, holding up their faults,
		// where each fills its own at once otherwise, and 4 threads
		// rewriting memory after a fork took 10 to 35% longer a page. A
		// platform that writes its guests' page tables (KVM) commits only
		// the Sentry's mappings of the pages, which the copy populated:
		// committing the copies cost it 3 to 7% a page.
		effect = memmap.PlatformEffectCommit
		pseg, ar = mm.pmas.LowerBoundSegment(window.Start), window
	}
	if err := mm.mapASWindowLocked(ctx, pseg, ar, effect, window); err != nil {
		mm.unmapASLocked(remap.ar)
		mm.activeMu.RUnlock()
		return err
	}
	mm.activeMu.RUnlock()
	return nil
}

// MMap establishes a memory mapping.
//
// +checklocksexclude:mm.mappingMu
// +checklocksexclude:mm.activeMu
func (mm *MemoryManager) MMap(ctx context.Context, opts memmap.MMapOpts) (hostarch.Addr, error) {
	if opts.Length == 0 {
		return 0, linuxerr.EINVAL
	}
	length, ok := hostarch.Addr(opts.Length).RoundUp()
	if !ok {
		return 0, linuxerr.ENOMEM
	}
	opts.Length = uint64(length)

	// Linux reports ENOMEM for fixed mappings outside the task address space
	// before it reports EINVAL for an unaligned address. Besides matching the
	// host ABI, this ordering lets runtimes nested inside the Sentry probe the
	// usable virtual-address width reliably.
	if opts.Fixed {
		end, ok := opts.Addr.AddLength(opts.Length)
		if !ok || end > mm.layout.MaxAddr {
			return 0, linuxerr.ENOMEM
		}
	}

	if opts.Mappable != nil {
		// Offset must be aligned.
		if hostarch.Addr(opts.Offset).RoundDown() != hostarch.Addr(opts.Offset) {
			return 0, linuxerr.EINVAL
		}
		// Offset + length must not overflow.
		if end := opts.Offset + opts.Length; end < opts.Offset {
			return 0, linuxerr.EOVERFLOW
		}
	} else {
		opts.Offset = 0
	}

	if opts.Addr.RoundDown() != opts.Addr {
		// MAP_FIXED requires addr to be page-aligned; non-fixed mappings
		// don't.
		if opts.Fixed {
			return 0, linuxerr.EINVAL
		}
		opts.Addr = opts.Addr.RoundDown()
	}

	if !opts.MaxPerms.SupersetOf(opts.Perms) {
		return 0, linuxerr.EACCES
	}
	if opts.Unmap && !opts.Fixed {
		return 0, linuxerr.EINVAL
	}
	if opts.NoReplace && (!opts.Fixed || opts.Unmap) {
		return 0, linuxerr.EINVAL
	}
	if opts.GrowsDown && opts.Mappable != nil {
		return 0, linuxerr.EINVAL
	}

	// Get the new vma.
	mm.mappingMu.Lock()
	if opts.MLockMode < mm.defMLockMode {
		opts.MLockMode = mm.defMLockMode
	}
	vseg, ar, droppedIDs, err := mm.createVMALocked(ctx, opts, nil /* droppedIDs */)
	defer func() {
		for _, id := range droppedIDs {
			id.DecRef(ctx)
		}
	}()
	if err != nil {
		mm.mappingMu.Unlock()
		return 0, err
	}

	// TODO(jamieliu): In Linux, VM_LOCKONFAULT (which may be set on the new
	// vma by mlockall(MCL_FUTURE|MCL_ONFAULT) => mm_struct::def_flags) appears
	// to effectively disable MAP_POPULATE by unsetting FOLL_POPULATE in
	// mm/util.c:vm_mmap_pgoff() => mm/gup.c:__mm_populate() =>
	// populate_vma_page_range(). Confirm this behavior.
	switch {
	case opts.PlatformEffect >= memmap.PlatformEffectPopulate:
		if opts.RequirePlatformEffect {
			if err := mm.populateVMA(ctx, vseg, ar, opts.PlatformEffect, nil /* p */); err != nil {
				_, droppedIDs = mm.unmapLocked(ctx, ar, droppedIDs)
				mm.mappingMu.Unlock()
				return 0, err
			}
			mm.mappingMu.Unlock()
			break
		}
		fallthrough

	case opts.MLockMode == memmap.MLockEager:
		// Get pmas and map as requested.
		mm.populateVMAAndUnlock(ctx, vseg, ar, opts.PlatformEffect)

	case opts.Mappable == nil && length <= hostarch.Addr(hostarch.HugePageSize):
		// NOTE(b/63077076, b/63360184): Get pmas and map eagerly in the hope
		// that doing so will save on future page faults. We only do this for
		// anonymous mappings, since otherwise the cost of
		// memmap.Mappable.Translate is unknown; and only for small mappings,
		// to avoid needing to allocate large amounts of memory that we may
		// subsequently need to checkpoint.
		mm.populateVMAAndUnlock(ctx, vseg, ar, memmap.PlatformEffectDefault)

	default:
		mm.mappingMu.Unlock()
	}

	return ar.Start, nil
}

// populatable returns the part of ar, from its start, that a population may
// commit: all of it, unless mm's MemoryFile has a commit limit, as that of a
// family with a memory limit has, when as much as the limit leaves room for.
// The family's limiter stops its tasks before they run application code (see
// kernel.SetMemoryLimit), which a population does not reach before it has
// committed all it populates: one mmap(MAP_POPULATE) of more than the room
// left took a family past its cgroup's limit, and the host's out-of-memory
// killer killed the Sentry, every process of the family with it. Linux fails
// no population for want of memory either; what is not populated is
// committed as the application faults it in, which the limiter sees.
//
// A population of more than 2 MiB reserves the room it takes, so that
// populations at once share it, rather than each taking all of it (see
// pgalloc.MemoryFile.ReserveCommit), and populatable also returns the
// reservation, which the caller Releases once it has allocated the pages it
// populates, when they count against the limit themselves. The caller
// allocates them in the context that populating returns, so that a limit
// shared with other processes counts them until the host holds them (see
// pgalloc.MemoryFile.PopulatedUncommitted). Smaller populations check the
// room, and their allocations are limited (see pgalloc.AllocOpts.Limited):
// one that the room no longer holds, as other tasks took it meanwhile, stops
// the population, and what it would have populated is committed as the
// application faults it in. The small anonymous mappings that mmap populates
// at once, which the processes of a family each made as they were let run
// after a kill, would otherwise take it past its limit together.
func (mm *MemoryManager) populatable(ar hostarch.AddrRange) (hostarch.AddrRange, population) {
	if ar.Length() <= 2<<20 {
		room, limited := mm.mf.CommitHeadroom()
		if !limited || uint64(ar.Length()) <= room {
			return ar, population{limited: limited}
		}
		ar.End = ar.Start + hostarch.Addr(room).RoundDown()
		return ar, population{limited: true}
	}
	r, limited := mm.mf.ReserveCommit(uint64(ar.Length()))
	if !limited {
		return ar, population{r: r}
	}
	ar.End = ar.Start + hostarch.Addr(r.Bytes()).RoundDown()
	return ar, population{r: r}
}

// population is what populatable allows a population to allocate.
type population struct {
	// r is the room that a population of more than 2 MiB reserved, which
	// Release gives back.
	r pgalloc.CommitReservation

	// limited is true if a smaller population's allocations are limited.
	limited bool
}

// Release gives back the room p reserved, if any.
func (p *population) Release() {
	p.r.Release()
}

// populating returns ctx for getPMAsLocked to allocate in the pages of a
// population that populatable allowed p for, if p is not nil.
func populating(ctx context.Context, p *population) context.Context {
	switch {
	case p == nil:
		return ctx
	case p.r.Bytes() != 0:
		return context.WithValue(ctx, pgalloc.CtxPopulating, true)
	case p.limited:
		return context.WithValue(ctx, pgalloc.CtxLimited, true)
	default:
		return ctx
	}
}

// populateLockedVMA populates as much of ar in the given vma, which mlock
// locks, as populatable allows; see populateVMA.
//
// Preconditions: vseg.Range().IsSupersetOf(ar).
//
// +checklocksread:mm.mappingMu
// +checklocksexclude:mm.activeMu
func (mm *MemoryManager) populateLockedVMA(ctx context.Context, vseg vmaIterator, ar hostarch.AddrRange) {
	ar, r := mm.populatable(ar)
	if ar.Length() != 0 {
		mm.populateVMA(ctx, vseg, ar, memmap.PlatformEffectCommit, &r)
	}
	r.Release()
}

// populateVMA obtains pmas for addresses in ar in the given vma, and maps them
// into mm.as if it is active. If p is not nil, it is what populatable allowed
// for ar, whose reservation populateVMA releases once it has the pmas.
//
// Preconditions: vseg.Range().IsSupersetOf(ar).
//
// +checklocksread:mm.mappingMu
// +checklocksexclude:mm.activeMu
func (mm *MemoryManager) populateVMA(ctx context.Context, vseg vmaIterator, ar hostarch.AddrRange, platformEffect memmap.MMapPlatformEffect, p *population) error {
	if !vseg.ValuePtr().effectivePerms.Any() {
		// mm.mapASLocked() will no-op due to platform.AddressSpace.MapFile()
		// precondition.
		return nil
	}

	mm.activeMu.Lock()
	// Can't defer mm.activeMu.Unlock(); see below.

	// Even if we get new pmas, we can't actually map them if we don't have an
	// AddressSpace.
	if mm.as == nil {
		mm.activeMu.Unlock()
		return nil
	}

	// Ensure that we have usable pmas.
	pseg, _, err := mm.getPMAsLocked(populating(ctx, p), vseg, ar, hostarch.NoAccess, platformEffect == memmap.PlatformEffectCommit, false /* forPin */)
	if p != nil {
		p.Release()
	}
	if err != nil {
		mm.activeMu.Unlock()
		return err
	}

	// Downgrade to a read-lock on activeMu since we don't need to mutate pmas
	// anymore.
	mm.activeMu.DowngradeLock()
	err = mm.mapASExactLocked(ctx, pseg, ar, platformEffect)
	mm.activeMu.RUnlock()
	return err
}

// populateVMAAndUnlock is equivalent to populateVMA, but also unconditionally
// unlocks mm.mappingMu and discards errors. In cases where
// populateVMAAndUnlock is usable, it is preferable to populateVMA since it
// unlocks mm.mappingMu before performing expensive operations that don't
// require it to be locked.
//
// Preconditions:
//   - mm.mappingMu must be locked for writing.
//   - vseg.Range().IsSupersetOf(ar).
//
// Postconditions: mm.mappingMu will be unlocked.
// +checklocksrelease:mm.mappingMu
// +checklocksexclude:mm.activeMu
func (mm *MemoryManager) populateVMAAndUnlock(ctx context.Context, vseg vmaIterator, ar hostarch.AddrRange, platformEffect memmap.MMapPlatformEffect) {
	if !vseg.ValuePtr().effectivePerms.Any() {
		// Linux doesn't populate inaccessible pages. See
		// mm/gup.c:populate_vma_page_range.
		mm.mappingMu.Unlock()
		return
	}
	ar, r := mm.populatable(ar)
	defer r.Release()
	if ar.Length() == 0 {
		mm.mappingMu.Unlock()
		return
	}

	mm.activeMu.Lock()
	// Can't defer mm.activeMu.Unlock(); see below.

	if mm.as == nil {
		mm.activeMu.Unlock()
		mm.mappingMu.Unlock()
		return
	}

	// mm.mappingMu doesn't need to be write-locked for getPMAsLocked, and it
	// isn't needed at all for mapASLocked.
	mm.mappingMu.DowngradeLock()
	pseg, _, err := mm.getPMAsLocked(populating(ctx, &r), vseg, ar, hostarch.NoAccess, platformEffect == memmap.PlatformEffectCommit, false /* forPin */)
	mm.mappingMu.RUnlock()
	r.Release()
	if err != nil {
		// mm/util.c:vm_mmap_pgoff() ignores the error, if any, from
		// mm/gup.c:mm_populate(). If it matters, we'll get it again when
		// userspace actually tries to use the failing page.
		mm.activeMu.Unlock()
		return
	}

	// As above, errors are silently ignored.
	mm.activeMu.DowngradeLock()
	mm.mapASExactLocked(ctx, pseg, ar, platformEffect)
	mm.activeMu.RUnlock()
}

// MapStack allocates the initial process stack.
//
// +checklocksexclude:mm.mappingMu
// +checklocksexclude:mm.activeMu
func (mm *MemoryManager) MapStack(ctx context.Context) (hostarch.AddrRange, error) {
	// maxStackSize is the maximum supported process stack size in bytes.
	//
	// This limit exists because stack growing isn't implemented, so the entire
	// process stack must be mapped up-front.
	const maxStackSize = 128 << 20

	stackSize := limits.FromContext(ctx).Get(limits.Stack)
	r, ok := hostarch.Addr(stackSize.Cur).RoundUp()
	sz := uint64(r)
	if !ok {
		// RLIM_INFINITY rounds up to 0.
		sz = linux.DefaultStackSoftLimit
	} else if sz > maxStackSize {
		ctx.Warningf("Capping stack size from RLIMIT_STACK of %v down to %v.", sz, maxStackSize)
		sz = maxStackSize
	} else if sz == 0 {
		return hostarch.AddrRange{}, linuxerr.ENOMEM
	}
	szaddr := hostarch.Addr(sz)
	ctx.Debugf("Allocating stack with size of %v bytes", sz)

	// Determine the stack's desired location. ADDR_NO_RANDOMIZE places it at
	// the deterministic top of the task address space.
	stackEnd := mm.layout.MaxAddr
	if mm.layout.Randomize {
		stackEnd -= hostarch.Addr(rand.Int63n(int64(mm.layout.MaxStackRand))).RoundDown()
	}
	if stackEnd < szaddr {
		return hostarch.AddrRange{}, linuxerr.ENOMEM
	}
	stackStart := stackEnd - szaddr
	mm.mappingMu.Lock()
	_, ar, droppedIDs, err := mm.createVMALocked(ctx, memmap.MMapOpts{
		Length:    sz,
		Addr:      stackStart,
		Perms:     hostarch.ReadWrite,
		MaxPerms:  hostarch.AnyAccess,
		Private:   true,
		GrowsDown: true,
		MLockMode: mm.defMLockMode,
		Name:      "[stack]",
		NameMut:   memmap.NameMutAnon,
	}, nil /* droppedIDs */)
	mm.mappingMu.Unlock()
	for _, id := range droppedIDs {
		id.DecRef(ctx)
	}
	return ar, err
}

// MUnmap implements the semantics of Linux's munmap(2).
//
// +checklocksexclude:mm.mappingMu
// +checklocksexclude:mm.activeMu
func (mm *MemoryManager) MUnmap(ctx context.Context, addr hostarch.Addr, length uint64) error {
	addr = hostarch.UntaggedUserAddr(addr)
	if addr != addr.RoundDown() {
		return linuxerr.EINVAL
	}
	if length == 0 {
		return linuxerr.EINVAL
	}
	la, ok := hostarch.Addr(length).RoundUp()
	if !ok {
		return linuxerr.EINVAL
	}
	ar, ok := addr.ToRange(uint64(la))
	if !ok {
		return linuxerr.EINVAL
	}

	mm.mappingMu.Lock()
	// Sealed vmas may not be unmapped.
	if mm.isSealedLocked(ar) {
		mm.mappingMu.Unlock()
		return linuxerr.EPERM
	}
	_, droppedIDs := mm.unmapLocked(ctx, ar, nil /* droppedIDs */)
	mm.mappingMu.Unlock()

	for _, id := range droppedIDs {
		id.DecRef(ctx)
	}

	return nil
}

// MRemapOpts specifies options to MRemap.
type MRemapOpts struct {
	// Move controls whether MRemap moves the remapped mapping to a new address.
	Move MRemapMoveMode

	// NewAddr is the new address for the remapping. NewAddr is ignored unless
	// Move is MMRemapMustMove.
	NewAddr hostarch.Addr
}

// MRemapMoveMode controls MRemap's moving behavior.
type MRemapMoveMode int

const (
	// MRemapNoMove prevents MRemap from moving the remapped mapping.
	MRemapNoMove MRemapMoveMode = iota

	// MRemapMayMove allows MRemap to move the remapped mapping.
	MRemapMayMove

	// MRemapMustMove requires MRemap to move the remapped mapping to
	// MRemapOpts.NewAddr, replacing any existing mappings in the remapped
	// range.
	MRemapMustMove
)

// MRemap implements the semantics of Linux's mremap(2).
//
// +checklocksexclude:mm.mappingMu
// +checklocksexclude:mm.activeMu
func (mm *MemoryManager) MRemap(ctx context.Context, oldAddr hostarch.Addr, oldSize uint64, newSize uint64, opts MRemapOpts) (hostarch.Addr, error) {
	oldAddr = hostarch.UntaggedUserAddr(oldAddr)

	// "Note that old_address has to be page aligned." - mremap(2)
	if oldAddr.RoundDown() != oldAddr {
		return 0, linuxerr.EINVAL
	}

	// Linux treats an old_size that rounds up to 0 as 0, which is otherwise a
	// valid size. However, new_size can't be 0 after rounding.
	oldSizeAddr, _ := hostarch.Addr(oldSize).RoundUp()
	oldSize = uint64(oldSizeAddr)
	newSizeAddr, ok := hostarch.Addr(newSize).RoundUp()
	if !ok || newSizeAddr == 0 {
		return 0, linuxerr.EINVAL
	}
	newSize = uint64(newSizeAddr)

	oldEnd, ok := oldAddr.AddLength(oldSize)
	if !ok {
		return 0, linuxerr.EINVAL
	}

	var droppedIDs []memmap.MappingIdentity
	// This must run after mm.mappingMu.Unlock().
	defer func() {
		for _, id := range droppedIDs {
			id.DecRef(ctx)
		}
	}()

	mm.mappingMu.Lock()
	defer mm.mappingMu.Unlock()

	// All cases require that a vma exists at oldAddr.
	vseg := mm.vmas.FindSegment(oldAddr)
	if !vseg.Ok() {
		return 0, linuxerr.EFAULT
	}

	// Sealed vmas may not be resized, moved, or copied. oldSize can be 0, so
	// check the vmas starting at oldAddr.
	if vseg.ValuePtr().sealed || mm.isSealedLocked(hostarch.AddrRange{Start: oldAddr, End: oldEnd}) {
		return 0, linuxerr.EPERM
	}

	if vma := vseg.ValuePtr(); newSize > oldSize && vma.mappable != nil {
		// Check that offset+length does not overflow.
		offset := vseg.mappableOffsetAt(oldAddr)
		if offset+newSize < offset {
			return 0, linuxerr.EINVAL
		}
	}

	// Behavior matrix:
	//
	// Move     | oldSize = 0 | oldSize < newSize | oldSize = newSize | oldSize > newSize
	// ---------+-------------+-------------------+-------------------+------------------
	//   NoMove | ENOMEM [1]  | Grow in-place     | No-op             | Shrink in-place
	//  MayMove | Copy [1]    | Grow in-place or  | No-op             | Shrink in-place
	//          |             |   move            |                   |
	// MustMove | Copy        | Move and grow     | Move              | Shrink and move
	//
	// [1] In-place growth is impossible because the vma at oldAddr already
	// occupies at least part of the destination. Thus the NoMove case always
	// fails and the MayMove case always falls back to copying.

	if vma := vseg.ValuePtr(); newSize > oldSize && vma.mlockMode != memmap.MLockNone {
		// Check against RLIMIT_MEMLOCK. Unlike mmap, mlock, and mlockall,
		// mremap in Linux does not check mm/mlock.c:can_do_mlock() and
		// therefore does not return EPERM if RLIMIT_MEMLOCK is 0 and
		// !CAP_IPC_LOCK.
		mlockLimit := limits.FromContext(ctx).Get(limits.MemoryLocked).Cur
		if !auth.CredentialsFromContext(ctx).HasRootCapability(linux.CAP_IPC_LOCK) {
			if newLockedAS := mm.lockedAS - oldSize + newSize; newLockedAS > mlockLimit {
				return 0, linuxerr.EAGAIN
			}
		}
	}

	if opts.Move != MRemapMustMove {
		// Handle no-ops and in-place shrinking. These cases don't care if
		// [oldAddr, oldEnd) maps to a single vma, or is even mapped at all
		// (aside from oldAddr).
		if newSize <= oldSize {
			if newSize < oldSize {
				// If oldAddr+oldSize didn't overflow, oldAddr+newSize can't
				// either.
				newEnd := oldAddr + hostarch.Addr(newSize)
				_, droppedIDs = mm.unmapLocked(ctx, hostarch.AddrRange{newEnd, oldEnd}, droppedIDs)
			}
			return oldAddr, nil
		}

		// Handle in-place growing.

		// Check that oldEnd maps to the same vma as oldAddr.
		if vseg.End() < oldEnd {
			return 0, linuxerr.EFAULT
		}
		// "Grow" the existing vma by creating a new mergeable one.
		vma := vseg.ValuePtr()
		var newOffset uint64
		if vma.mappable != nil {
			newOffset = vseg.mappableRange().End
		}
		mlockMode := vma.mlockMode
		dontfork, wipeOnFork := vma.dontfork, vma.wipeOnFork
		numaPolicy, numaNodemask := vma.numaPolicy, vma.numaNodemask
		var vseg vmaIterator
		var ar hostarch.AddrRange
		var err error
		vseg, ar, droppedIDs, err = mm.createVMALocked(ctx, memmap.MMapOpts{
			Length:          newSize - oldSize,
			MappingIdentity: vma.id,
			Mappable:        vma.mappable,
			Offset:          newOffset,
			Addr:            oldEnd,
			Fixed:           true,
			Perms:           vma.realPerms,
			MaxPerms:        vma.maxPerms,
			Private:         vma.private,
			GrowsDown:       vma.growsDown,
			Stack:           vma.isStack,
			EagerForkCopy:   vma.eagerForkCopy,
			MLockMode:       vma.mlockMode,
			Name:            vma.name,
			NameMut:         vma.nameMut,
		}, droppedIDs)
		if err == nil {
			// createVMALocked gives the new vma default fork and NUMA
			// attributes. Take the grown vma's, as Linux's vma_expand()
			// keeps them, and merge the two: a MADV_DONTFORK mapping grown
			// in place was two vmas, the new one copied on fork, and a
			// later mremap of all of it failed with EFAULT.
			nv := vseg.ValuePtr()
			nv.dontfork, nv.wipeOnFork = dontfork, wipeOnFork
			nv.numaPolicy, nv.numaNodemask = numaPolicy, numaNodemask
			mm.vmas.MergeOutsideRange(ar)
			if mlockMode == memmap.MLockEager {
				mm.populateLockedVMA(ctx, mm.vmas.FindSegment(ar.Start), ar)
			}
			return oldAddr, nil
		}
		// In-place growth failed. In the MRemapMayMove case, fall through to
		// copying/moving below.
		if opts.Move == MRemapNoMove {
			return 0, err
		}
	}

	// Find a location for the new mapping.
	var newAR hostarch.AddrRange
	switch opts.Move {
	case MRemapMayMove:
		vma := vseg.ValuePtr()
		newAddr, err := mm.findAvailableLocked(newSize, findAvailableOpts{
			Mappable:  vma.mappable,
			Offset:    vma.off + uint64(oldAddr-vseg.Start()),
			GrowsDown: vma.growsDown,
			Stack:     vma.isStack,
		})
		if err != nil {
			return 0, err
		}
		newAR, _ = newAddr.ToRange(newSize)

	case MRemapMustMove:
		newAddr := opts.NewAddr
		if newAddr.RoundDown() != newAddr {
			return 0, linuxerr.EINVAL
		}
		var ok bool
		newAR, ok = newAddr.ToRange(newSize)
		if !ok {
			return 0, linuxerr.EINVAL
		}
		if (hostarch.AddrRange{oldAddr, oldEnd}).Overlaps(newAR) {
			return 0, linuxerr.EINVAL
		}

		// Check that the new region is valid.
		vma := vseg.ValuePtr()
		_, err := mm.findAvailableLocked(newSize, findAvailableOpts{
			Mappable:  vma.mappable,
			Offset:    vma.off + uint64(oldAddr-vseg.Start()),
			Addr:      newAddr,
			Fixed:     true,
			Unmap:     true,
			GrowsDown: vma.growsDown,
			Stack:     vma.isStack,
		})
		if err != nil {
			return 0, err
		}
		// Sealed areas cannot be moved to.
		if mm.isSealedLocked(newAR) {
			return 0, linuxerr.EPERM
		}

		// Unmap any mappings at the destination.
		_, droppedIDs = mm.unmapLocked(ctx, newAR, droppedIDs)

		// If the sizes specify shrinking, unmap everything between the new and
		// old sizes at the source. Unmapping before the following checks is
		// correct: compare Linux's mm/mremap.c:mremap_to() => do_munmap(),
		// vma_to_resize().
		if newSize < oldSize {
			oldNewEnd := oldAddr + hostarch.Addr(newSize)
			_, droppedIDs = mm.unmapLocked(ctx, hostarch.AddrRange{oldNewEnd, oldEnd}, droppedIDs)
			oldEnd = oldNewEnd
		}

		// unmapLocked may have invalidated vseg; look it up again.
		vseg = mm.vmas.FindSegment(oldAddr)
	}

	oldAR := hostarch.AddrRange{oldAddr, oldEnd}

	// Check that oldEnd maps to the same vma as oldAddr.
	if vseg.End() < oldEnd {
		return 0, linuxerr.EFAULT
	}

	// Check against RLIMIT_AS.
	newUsageAS := mm.usageAS - uint64(oldAR.Length()) + uint64(newAR.Length())
	if limitAS := limits.FromContext(ctx).Get(limits.AS).Cur; newUsageAS > limitAS {
		return 0, linuxerr.ENOMEM
	}

	if vma := vseg.ValuePtr(); vma.mappable != nil {
		// Inform the Mappable, if any, of the new mapping.
		if err := vma.mappable.CopyMapping(ctx, mm, oldAR, newAR, vseg.mappableOffsetAt(oldAR.Start), vma.canWriteMappableLocked()); err != nil {
			return 0, err
		}
	}

	if oldSize == 0 {
		// Handle copying.
		//
		// We can't use createVMALocked because it calls Mappable.AddMapping,
		// whereas we've already called Mappable.CopyMapping (which is
		// consistent with Linux).
		vma := vseg.ValuePtr().copy()
		if vma.mappable != nil {
			vma.off = vseg.mappableOffsetAt(oldAR.Start)
		}
		if vma.id != nil {
			vma.id.IncRef()
		}
		vseg := mm.vmas.Insert(mm.vmas.FindGap(newAR.Start), newAR, vma)
		mm.usageAS += uint64(newAR.Length())
		if vma.isPrivateDataLocked() {
			mm.dataAS += uint64(newAR.Length())
		}
		if vma.mlockMode != memmap.MLockNone {
			mm.lockedAS += uint64(newAR.Length())
			if vma.mlockMode == memmap.MLockEager {
				mm.populateLockedVMA(ctx, vseg, newAR)
			}
		}
		return newAR.Start, nil
	}

	// Handle moving.
	//
	// Remove the existing vma before inserting the new one to minimize
	// iterator invalidation. We do this directly (instead of calling
	// removeVMAsLocked) because:
	//
	// 1. We can't drop the reference on vma.id, which will be transferred to
	// the new vma.
	//
	// 2. We can't call vma.mappable.RemoveMapping, because pmas are still at
	// oldAR, so calling RemoveMapping could cause us to miss an invalidation
	// overlapping oldAR.
	vseg = mm.vmas.Isolate(vseg, oldAR)
	vma := vseg.ValuePtr().copy()
	mm.vmas.Remove(vseg)
	vseg = mm.vmas.Insert(mm.vmas.FindGap(newAR.Start), newAR, vma)
	mm.usageAS = mm.usageAS - uint64(oldAR.Length()) + uint64(newAR.Length())
	if vma.isPrivateDataLocked() {
		mm.dataAS = mm.dataAS - uint64(oldAR.Length()) + uint64(newAR.Length())
	}
	if vma.mlockMode != memmap.MLockNone {
		mm.lockedAS = mm.lockedAS - uint64(oldAR.Length()) + uint64(newAR.Length())
	}

	// Move pmas. This is technically optional for non-private pmas, which
	// could just go through memmap.Mappable.Translate again, but it's required
	// for private pmas.
	mm.activeMu.Lock()
	mm.movePMAsLocked(oldAR, newAR)
	mm.activeMu.Unlock()

	// Now that pmas have been moved to newAR, we can notify vma.mappable that
	// oldAR is no longer mapped.
	if vma.mappable != nil {
		vma.mappable.RemoveMapping(ctx, mm, oldAR, vma.off, vma.canWriteMappableLocked())
	}

	if vma.mlockMode == memmap.MLockEager {
		mm.populateLockedVMA(ctx, vseg, newAR)
	}

	return newAR.Start, nil
}

// MProtect implements the semantics of Linux's mprotect(2).
//
// +checklocksexclude:mm.mappingMu
// +checklocksexclude:mm.activeMu
func (mm *MemoryManager) MProtect(addr hostarch.Addr, length uint64, realPerms hostarch.AccessType, growsDown bool) error {
	addr = hostarch.UntaggedUserAddr(addr)
	if addr.RoundDown() != addr {
		return linuxerr.EINVAL
	}
	if length == 0 {
		return nil
	}
	rlength, ok := hostarch.Addr(length).RoundUp()
	if !ok {
		return linuxerr.ENOMEM
	}
	ar, ok := addr.ToRange(uint64(rlength))
	if !ok {
		return linuxerr.ENOMEM
	}
	effectivePerms := realPerms.Effective()

	mm.mappingMu.Lock()
	defer mm.mappingMu.Unlock()
	// Non-growsDown mprotect requires that all of ar is mapped, and stops at
	// the first non-empty gap. growsDown mprotect requires that the first vma
	// be growsDown, but does not require it to extend all the way to ar.Start;
	// vmas after the first must be contiguous but need not be growsDown, like
	// the non-growsDown case.
	vseg := mm.vmas.LowerBoundSegment(ar.Start)
	if !vseg.Ok() {
		return linuxerr.ENOMEM
	}
	if growsDown {
		if !vseg.ValuePtr().growsDown {
			return linuxerr.EINVAL
		}
		if ar.End <= vseg.Start() {
			return linuxerr.ENOMEM
		}
		ar.Start = vseg.Start()
	} else {
		if ar.Start < vseg.Start() {
			return linuxerr.ENOMEM
		}
	}
	// Sealed areas cannot have their permissions changed.
	if mm.isSealedLocked(ar) {
		return linuxerr.EPERM
	}

	mm.activeMu.Lock()
	defer mm.activeMu.Unlock()
	defer func() {
		mm.vmas.MergeInsideRange(ar)
		mm.vmas.MergeOutsideRange(ar)
		mm.pmas.MergeInsideRange(ar)
		mm.pmas.MergeOutsideRange(ar)
	}()
	pseg := mm.pmas.LowerBoundSegment(ar.Start)
	var didUnmapAS bool
	for {
		// Check for permission validity before splitting vmas, for consistency
		// with Linux.
		if !vseg.ValuePtr().maxPerms.SupersetOf(effectivePerms) {
			return linuxerr.EACCES
		}
		vseg = mm.vmas.Isolate(vseg, ar)

		// Update vma permissions.
		vma := vseg.ValuePtr()
		vmaLength := vseg.Range().Length()
		if vma.isPrivateDataLocked() {
			mm.dataAS -= uint64(vmaLength)
		}

		vma.realPerms = realPerms
		vma.effectivePerms = effectivePerms
		if vma.isPrivateDataLocked() {
			mm.dataAS += uint64(vmaLength)
		}

		// Propagate vma permission changes to pmas.
		for pseg.Ok() && pseg.Start() < vseg.End() {
			if pseg.Range().Overlaps(vseg.Range()) {
				pseg = mm.pmas.Isolate(pseg, vseg.Range())
				pma := pseg.ValuePtr()
				if !effectivePerms.SupersetOf(pma.effectivePerms) && !didUnmapAS {
					// Unmap all of ar, not just vseg.Range(), to minimize host
					// syscalls.
					mm.unmapASLocked(ar)
					didUnmapAS = true
				}
				pma.effectivePerms = effectivePerms.Intersect(pma.translatePerms)
				if pma.needCOW {
					pma.effectivePerms.Write = false
				}
			}
			pseg = pseg.NextSegment()
		}

		// Continue to the next vma.
		if ar.End <= vseg.End() {
			return nil
		}
		vseg, _ = vseg.NextNonEmpty()
		if !vseg.Ok() {
			return linuxerr.ENOMEM
		}
	}
}

// BrkSetup sets mm's brk address to addr and its brk size to 0.
//
// +checklocksexclude:mm.mappingMu
func (mm *MemoryManager) BrkSetup(ctx context.Context, addr hostarch.Addr) {
	var droppedIDs []memmap.MappingIdentity
	mm.mappingMu.Lock()
	// Unmap the existing brk.
	if mm.brk.Length() != 0 {
		_, droppedIDs = mm.unmapLocked(ctx, mm.brk, droppedIDs)
	}
	mm.brk = hostarch.AddrRange{addr, addr}
	mm.mappingMu.Unlock()
	for _, id := range droppedIDs {
		id.DecRef(ctx)
	}
}

// Brk implements the semantics of Linux's brk(2), except that it returns an
// error on failure.
//
// +checklocksexclude:mm.mappingMu
// +checklocksexclude:mm.activeMu
func (mm *MemoryManager) Brk(ctx context.Context, addr hostarch.Addr) (hostarch.Addr, error) {
	mm.mappingMu.Lock()
	// Can't defer mm.mappingMu.Unlock(); see below.

	if addr < mm.brk.Start {
		addr = mm.brk.End
		mm.mappingMu.Unlock()
		return addr, linuxerr.EINVAL
	}

	// TODO(gvisor.dev/issue/156): This enforces RLIMIT_DATA, but is
	// slightly more permissive than the usual data limit. In particular,
	// this only limits the size of the heap; a true RLIMIT_DATA limits the
	// size of heap + data + bss. The segment sizes need to be plumbed from
	// the loader package to fully enforce RLIMIT_DATA.
	if uint64(addr-mm.brk.Start) > limits.FromContext(ctx).Get(limits.Data).Cur {
		addr = mm.brk.End
		mm.mappingMu.Unlock()
		return addr, linuxerr.ENOMEM
	}

	oldbrkpg, _ := mm.brk.End.RoundUp()
	newbrkpg, ok := addr.RoundUp()
	if !ok {
		addr = mm.brk.End
		mm.mappingMu.Unlock()
		return addr, linuxerr.EFAULT
	}

	var vseg vmaIterator
	var ar hostarch.AddrRange
	var err error

	var droppedIDs []memmap.MappingIdentity
	// This must run after mm.mappingMu.Unlock().
	defer func() {
		for _, id := range droppedIDs {
			id.DecRef(ctx)
		}
	}()

	switch {
	case oldbrkpg < newbrkpg:
		vseg, ar, droppedIDs, err = mm.createVMALocked(ctx, memmap.MMapOpts{
			Length: uint64(newbrkpg - oldbrkpg),
			Addr:   oldbrkpg,
			Fixed:  true,
			// Compare Linux's
			// arch/x86/include/asm/page_types.h:VM_DATA_DEFAULT_FLAGS.
			Perms:    hostarch.ReadWrite,
			MaxPerms: hostarch.AnyAccess,
			Private:  true,
			// Linux: mm/mmap.c:sys_brk() => do_brk_flags() includes
			// mm->def_flags.
			MLockMode: mm.defMLockMode,
			Name:      "[heap]",
			NameMut:   memmap.NameMutAnon,
		}, droppedIDs)
		if err != nil {
			addr = mm.brk.End
			mm.mappingMu.Unlock()
			return addr, err
		}
		mm.brk.End = addr
		if mm.defMLockMode == memmap.MLockEager {
			mm.populateVMAAndUnlock(ctx, vseg, ar, memmap.PlatformEffectCommit)
		} else {
			mm.mappingMu.Unlock()
		}

	case newbrkpg < oldbrkpg:
		_, droppedIDs = mm.unmapLocked(ctx, hostarch.AddrRange{newbrkpg, oldbrkpg}, droppedIDs)
		fallthrough

	default:
		mm.brk.End = addr
		mm.mappingMu.Unlock()
	}

	return addr, nil
}

// MLock implements the semantics of Linux's mlock()/mlock2()/munlock(),
// depending on mode.
//
// +checklocksexclude:mm.mappingMu
// +checklocksexclude:mm.activeMu
func (mm *MemoryManager) MLock(ctx context.Context, addr hostarch.Addr, length uint64, mode memmap.MLockMode) error {
	addr = hostarch.UntaggedUserAddr(addr)
	// Linux allows this to overflow.
	la, _ := hostarch.Addr(length + addr.PageOffset()).RoundUp()
	ar, ok := addr.RoundDown().ToRange(uint64(la))
	if !ok {
		return linuxerr.EINVAL
	}

	mm.mappingMu.Lock()
	// Can't defer mm.mappingMu.Unlock(); see below.

	if mode != memmap.MLockNone {
		// Check against RLIMIT_MEMLOCK.
		if !auth.CredentialsFromContext(ctx).HasRootCapability(linux.CAP_IPC_LOCK) {
			mlockLimit := limits.FromContext(ctx).Get(limits.MemoryLocked).Cur
			if mlockLimit == 0 {
				mm.mappingMu.Unlock()
				return linuxerr.EPERM
			}
			if newLockedAS := mm.lockedAS + uint64(ar.Length()) - mm.mlockedBytesRangeLocked(ar); newLockedAS > mlockLimit {
				mm.mappingMu.Unlock()
				return linuxerr.ENOMEM
			}
		}
	}

	// Check this after RLIMIT_MEMLOCK for consistency with Linux.
	if ar.Length() == 0 {
		mm.mappingMu.Unlock()
		return nil
	}

	// Apply the new mlock mode to vmas.
	var unmapped bool
	vseg := mm.vmas.FindSegment(ar.Start)
	for {
		if !vseg.Ok() {
			unmapped = true
			break
		}
		vseg = mm.vmas.Isolate(vseg, ar)
		vma := vseg.ValuePtr()
		prevMode := vma.mlockMode
		vma.mlockMode = mode
		if mode != memmap.MLockNone && prevMode == memmap.MLockNone {
			mm.lockedAS += uint64(vseg.Range().Length())
		} else if mode == memmap.MLockNone && prevMode != memmap.MLockNone {
			mm.lockedAS -= uint64(vseg.Range().Length())
		}
		if ar.End <= vseg.End() {
			break
		}
		vseg, _ = vseg.NextNonEmpty()
	}
	mm.vmas.MergeInsideRange(ar)
	mm.vmas.MergeOutsideRange(ar)
	if unmapped {
		mm.mappingMu.Unlock()
		return linuxerr.ENOMEM
	}

	if mode == memmap.MLockEager {
		// Ensure that we have usable pmas. Since we didn't return ENOMEM
		// above, ar must be fully covered by vmas, so we can just use
		// NextSegment below.
		mm.activeMu.Lock()
		mm.mappingMu.DowngradeLock()
		for vseg := mm.vmas.FindSegment(ar.Start); vseg.Ok() && vseg.Start() < ar.End; vseg = vseg.NextSegment() {
			if !vseg.ValuePtr().effectivePerms.Any() {
				// Linux: mm/gup.c:__get_user_pages() returns EFAULT in this
				// case, which is converted to ENOMEM by mlock.
				mm.activeMu.Unlock()
				mm.mappingMu.RUnlock()
				return linuxerr.ENOMEM
			}
			populate, r := mm.populatable(vseg.Range().Intersect(ar))
			if populate.Length() == 0 {
				r.Release()
				continue
			}
			_, _, err := mm.getPMAsLocked(populating(ctx, &r), vseg, populate, hostarch.NoAccess, true /* callerIndirectCommit */, false /* forPin */)
			r.Release()
			// What a family at its memory limit did not populate is
			// committed as the application faults it in, as what
			// populatable leaves out is.
			if err != nil && !errors.Is(err, pgalloc.ErrOverCommitLimit) {
				mm.activeMu.Unlock()
				mm.mappingMu.RUnlock()
				// Linux: mm/mlock.c:__mlock_posix_error_return()
				if linuxerr.Equals(linuxerr.EFAULT, err) {
					return linuxerr.ENOMEM
				}
				if linuxerr.Equals(linuxerr.ENOMEM, err) {
					return linuxerr.EAGAIN
				}
				return err
			}
		}

		// Map pmas into the active AddressSpace, if we have one.
		mm.mappingMu.RUnlock()
		if mm.as != nil {
			mm.activeMu.DowngradeLock()
			err := mm.mapASLocked(ctx, mm.pmas.LowerBoundSegment(ar.Start), ar, memmap.PlatformEffectCommit)
			mm.activeMu.RUnlock()
			if err != nil {
				return err
			}
		} else {
			mm.activeMu.Unlock()
		}
	} else {
		mm.mappingMu.Unlock()
	}

	return nil
}

// MLockAllOpts holds options to MLockAll.
type MLockAllOpts struct {
	// If Current is true, change the memory-locking behavior of all mappings
	// to Mode. If Future is true, upgrade the memory-locking behavior of all
	// future mappings to Mode. At least one of Current or Future must be true.
	Current bool
	Future  bool
	Mode    memmap.MLockMode
}

// MLockAll implements the semantics of Linux's mlockall()/munlockall(),
// depending on opts.
//
// +checklocksexclude:mm.mappingMu
// +checklocksexclude:mm.activeMu
func (mm *MemoryManager) MLockAll(ctx context.Context, opts MLockAllOpts) error {
	if !opts.Current && !opts.Future {
		return linuxerr.EINVAL
	}

	mm.mappingMu.Lock()
	// Can't defer mm.mappingMu.Unlock(); see below.

	if opts.Current {
		if opts.Mode != memmap.MLockNone {
			// Check against RLIMIT_MEMLOCK.
			if !auth.CredentialsFromContext(ctx).HasRootCapability(linux.CAP_IPC_LOCK) {
				mlockLimit := limits.FromContext(ctx).Get(limits.MemoryLocked).Cur
				if mlockLimit == 0 {
					mm.mappingMu.Unlock()
					return linuxerr.EPERM
				}
				if uint64(mm.vmas.Span()) > mlockLimit {
					mm.mappingMu.Unlock()
					return linuxerr.ENOMEM
				}
			}
		}
		for vseg := mm.vmas.FirstSegment(); vseg.Ok(); vseg = vseg.NextSegment() {
			vma := vseg.ValuePtr()
			prevMode := vma.mlockMode
			vma.mlockMode = opts.Mode
			if opts.Mode != memmap.MLockNone && prevMode == memmap.MLockNone {
				mm.lockedAS += uint64(vseg.Range().Length())
			} else if opts.Mode == memmap.MLockNone && prevMode != memmap.MLockNone {
				mm.lockedAS -= uint64(vseg.Range().Length())
			}
		}
	}

	if opts.Future {
		mm.defMLockMode = opts.Mode
	}

	if opts.Current && opts.Mode == memmap.MLockEager {
		// Linux: mm/mlock.c:sys_mlockall() => include/linux/mm.h:mm_populate()
		// ignores the return value of __mm_populate(), so all errors below are
		// ignored.
		//
		// Try to get usable pmas.
		mm.activeMu.Lock()
		mm.mappingMu.DowngradeLock()
		for vseg := mm.vmas.FirstSegment(); vseg.Ok(); vseg = vseg.NextSegment() {
			if !vseg.ValuePtr().effectivePerms.Any() {
				continue
			}
			populate, r := mm.populatable(vseg.Range())
			if populate.Length() == 0 {
				r.Release()
				continue
			}
			mm.getPMAsLocked(populating(ctx, &r), vseg, populate, hostarch.NoAccess, true /* callerIndirectCommit */, false /* forPin */)
			r.Release()
		}

		// Map all pmas into the active AddressSpace, if we have one.
		mm.mappingMu.RUnlock()
		if mm.as != nil {
			mm.activeMu.DowngradeLock()
			mm.mapASLocked(ctx, mm.pmas.FirstSegment(), mm.applicationAddrRange(), memmap.PlatformEffectCommit)
			mm.activeMu.RUnlock()
		} else {
			mm.activeMu.Unlock()
		}
	} else {
		mm.mappingMu.Unlock()
	}
	return nil
}

// NumaPolicy implements the semantics of Linux's get_mempolicy(MPOL_F_ADDR).
//
// +checklocksexclude:mm.mappingMu
func (mm *MemoryManager) NumaPolicy(addr hostarch.Addr) (linux.NumaPolicy, uint64, error) {
	mm.mappingMu.RLock()
	defer mm.mappingMu.RUnlock()
	vseg := mm.vmas.FindSegment(addr)
	if !vseg.Ok() {
		return 0, 0, linuxerr.EFAULT
	}
	vma := vseg.ValuePtr()
	return vma.numaPolicy, vma.numaNodemask, nil
}

// SetNumaPolicy implements the semantics of Linux's mbind().
//
// +checklocksexclude:mm.mappingMu
func (mm *MemoryManager) SetNumaPolicy(addr hostarch.Addr, length uint64, policy linux.NumaPolicy, nodemask uint64) error {
	if !addr.IsPageAligned() {
		return linuxerr.EINVAL
	}
	// Linux allows this to overflow.
	la, _ := hostarch.Addr(length).RoundUp()
	ar, ok := addr.ToRange(uint64(la))
	if !ok {
		return linuxerr.EINVAL
	}
	if ar.Length() == 0 {
		return nil
	}

	mm.mappingMu.Lock()
	defer mm.mappingMu.Unlock()
	defer func() {
		mm.vmas.MergeInsideRange(ar)
		mm.vmas.MergeOutsideRange(ar)
	}()
	vseg := mm.vmas.LowerBoundSegment(ar.Start)
	lastEnd := ar.Start
	for {
		if !vseg.Ok() || lastEnd < vseg.Start() {
			// "EFAULT: ... there was an unmapped hole in the specified memory
			// range specified [sic] by addr and len." - mbind(2)
			return linuxerr.EFAULT
		}
		vseg = mm.vmas.Isolate(vseg, ar)
		vma := vseg.ValuePtr()
		vma.numaPolicy = policy
		vma.numaNodemask = nodemask
		lastEnd = vseg.End()
		if ar.End <= lastEnd {
			return nil
		}
		vseg, _ = vseg.NextNonEmpty()
	}
}

// madviseAddrRange converts addr and length to an AddrRange as for madvise(2)
// (and prctl(PR_SET_VMA, PR_SET_VMA_ANON_NAME) =>
// mm/madvise.c:madvise_vma_anon_name().)
func madviseAddrRange(addr hostarch.Addr, length uint64) (hostarch.AddrRange, error) {
	// All quotes from the man page:
	// "madvise() only operates on whole pages, therefore addr must be
	// page-aligned."
	if !addr.IsPageAligned() {
		// "EINVAL: addr is not page-aligned or length is negative." Note that
		// length is size_t which is unsigned, so "length is negative" is
		// impossible, but we take this as referring to the next check (for
		// which Linux also returns EINVAL).
		return hostarch.AddrRange{}, linuxerr.EINVAL
	}
	// "The value of length is rounded up to a multiple of page size."
	lengthRounded, ok := hostarch.PageRoundUp(length)
	if !ok {
		return hostarch.AddrRange{}, linuxerr.EINVAL
	}
	ar, ok := addr.ToRange(lengthRounded)
	if !ok {
		// Not specified, but Linux also returns EINVAL in this case.
		return hostarch.AddrRange{}, linuxerr.EINVAL
	}
	return ar, nil
}

// Decommit implements the semantics of Linux's madvise(MADV_DONTNEED).
//
// +checklocksexclude:mm.mappingMu
// +checklocksexclude:mm.activeMu
func (mm *MemoryManager) Decommit(addr hostarch.Addr, length uint64) error {
	return mm.decommit(addr, length, false /* lazyFree */)
}

// LazyFree implements the semantics of Linux's madvise(MADV_FREE): the pages
// of a private anonymous range may be freed at any time until they are written
// again, and read before that as either their data or zeroes. LazyFree frees
// them at once, as Decommit does. As Linux, it refuses (EINVAL) a vma that is
// not private anonymous memory or is locked, having freed those before it.
func (mm *MemoryManager) LazyFree(addr hostarch.Addr, length uint64) error {
	return mm.decommit(addr, length, true /* lazyFree */)
}

func (mm *MemoryManager) decommit(addr hostarch.Addr, length uint64, lazyFree bool) error {
	addr = hostarch.UntaggedUserAddr(addr)
	ar, err := madviseAddrRange(addr, length)
	if err != nil {
		return err
	}
	if length == 0 {
		return nil
	}

	mm.mappingMu.RLock()
	defer mm.mappingMu.RUnlock()
	// Sealed vmas may not be decommitted.
	if mm.isSealedLocked(ar) {
		return linuxerr.EPERM
	}
	// The host discards the pages that are decommitted in place after
	// mm.activeMu is unlocked: mm's other threads fault and do I/O while it
	// does, as Linux's do while it zaps pages under mmap_lock held for
	// reading. Until it has, mm.decommitMu keeps a fork from sharing the pages
	// and a fold from moving them, and a reference of the decommit's own keeps
	// anything else from freeing them, or from copying them elsewhere (see
	// MemoryFile.Movable): a copy that read them while the host discarded them
	// could keep what the application discarded.
	mm.decommitMu.RLock()
	mm.activeMu.Lock()
	discard, dars, err := mm.decommitPMAsLocked(ar, lazyFree)
	mm.activeMu.Unlock()
	for _, fr := range discard {
		mm.mf.Decommit(fr)
		mm.mf.DecRef(fr)
	}
	// A page is noted as discarded once the host has discarded it; see
	// pruneDiscarded.
	prune := len(dars) != 0 && mm.noteDiscarded(dars)
	mm.decommitMu.RUnlock()
	if prune {
		mm.pruneDiscarded(nil)
	}
	return err
}

// decommitPMAsLocked decommits the pmas of ar for decommit. It returns the
// ranges of mm.mf that it decommits in place, which its caller must Decommit
// and then DecRef, without mm.activeMu: it took a reference on each; and where
// mm maps them, which its caller must note as discarded after.
//
// Preconditions:
//   - mm.mappingMu must be locked.
//   - mm.decommitMu must be locked for reading.
//   - mm.activeMu must be locked for writing.
//
// +checklocksread:mm.mappingMu
// +checklocksread:mm.decommitMu
// +checklocks:mm.activeMu
func (mm *MemoryManager) decommitPMAsLocked(ar hostarch.AddrRange, lazyFree bool) (discard []memmap.FileRange, dars []hostarch.AddrRange, err error) {
	// This is invalidateLocked(invalidatePrivate=true, invalidateShared=true),
	// but:
	//
	//	- We must refuse to invalidate pmas under mlocked vmas.
	//
	//	- If at least one byte in ar is not covered by a vma, decommit the rest
	//	but return ENOMEM.
	//
	//	- Pages of a private anonymous mapping that we own (are not
	//	copy-on-write) are decommitted in place with MemoryFile.Decommit(), as
	//	Linux zaps them under an unchanged mapping, where the MemoryFile keeps
	//	their host mappings (MemoryFile.DecommitKeepsMappings). Unmapping them
	//	from the AddressSpace would cut a hole in the host mapping of their run
	//	of homes, splitting it in two, and the host allows a process only so
	//	many mappings (vm.max_map_count): a heap discarding every other page of
	//	64 MiB took 8,192 more of its stub's. A VM's guest RAM gives up a
	//	decommitted page's frame, which the pma and its internal mappings would
	//	go on referring to, so its pages are unmapped as any other.
	inPlace := mm.mf.DecommitKeepsMappings()
	didUnmapAS := false
	pseg := mm.pmas.LowerBoundSegment(ar.Start)
	vseg := mm.vmas.LowerBoundSegment(ar.Start)
	if !vseg.Ok() {
		return nil, nil, linuxerr.ENOMEM
	}
	hadvgap := ar.Start < vseg.Start()
	for vseg.Ok() && vseg.Start() < ar.End {
		vma := vseg.ValuePtr()
		if vma.mlockMode != memmap.MLockNone {
			return discard, dars, linuxerr.EINVAL
		}
		if lazyFree && (vma.mappable != nil || !vma.private) {
			return discard, dars, linuxerr.EINVAL
		}
		vsegAR := vseg.Range().Intersect(ar)
		// pseg should already correspond to either this vma or a later one,
		// since there can't be a pma without a corresponding vma.
		if checkInvariants {
			if pseg.Ok() && pseg.End() <= vsegAR.Start {
				panic(fmt.Sprintf("pma %v precedes vma %v", pseg.Range(), vsegAR))
			}
		}
		for pseg.Ok() && pseg.Start() < vsegAR.End {
			if inPlace && vma.mappable == nil && !mm.isPMACopyOnWriteLocked(vseg, pseg) {
				// A huge page that this covers in part splits into base
				// pages; see MemoryFile.Decommit.
				dar := pseg.Range().Intersect(vsegAR)
				fr := pseg.fileRangeOf(dar)
				mm.mf.IncRef(fr, 0 /* memCgID: unused by MemoryFile */)
				if n := len(discard); n != 0 && discard[n-1].End == fr.Start {
					discard[n-1].End = fr.End
				} else {
					discard = append(discard, fr)
				}
				if n := len(dars); n != 0 && dars[n-1].End == dar.Start {
					dars[n-1].End = dar.End
				} else {
					dars = append(dars, dar)
				}
				mm.noteDecommittedLocked(dar)
				pseg = pseg.NextSegment()
				continue
			}
			pseg = mm.pmas.Isolate(pseg, vsegAR)
			pma := pseg.ValuePtr()
			if !didUnmapAS {
				// Unmap all of ar, not just pseg.Range(), to minimize host
				// syscalls. AddressSpace mappings must be removed before
				// pma.file.DecRef().
				mm.unmapASLocked(ar)
				didUnmapAS = true
			}
			pma.file.DecRef(pseg.fileRange())
			mm.removeRSSLocked(pseg.Range())
			pseg = mm.pmas.Remove(pseg).NextSegment()
		}
		if ar.End <= vseg.End() {
			break
		}
		vgap := vseg.NextGap()
		if !vgap.IsEmpty() {
			hadvgap = true
		}
		vseg = vgap.NextSegment()
	}

	// "If there are some parts of the specified address space that are not
	// mapped, the Linux version of madvise() ignores them and applies the call
	// to the rest (but returns ENOMEM from the system call, as it should)." -
	// madvise(2)
	if hadvgap {
		return discard, dars, linuxerr.ENOMEM
	}
	return discard, dars, nil
}

// RemoveFileData implements madvise(MADV_REMOVE), as Linux's
// mm/madvise.c:madvise_remove() does: the files that the shared mappings of
// [addr, addr+length) map give up their data there, as
// fallocate(FALLOC_FL_PUNCH_HOLE | FALLOC_FL_KEEP_SIZE) of the mapped file
// ranges would, and read as zeroes after. Like Linux, it stops at the first
// mapping that it cannot do this for: one that is locked or anonymous
// (EINVAL), or private or never writable (EACCES); and if part of the range
// is unmapped, it does the rest and fails with ENOMEM.
//
// +checklocksexclude:mm.mappingMu
// +checklocksexclude:mm.activeMu
func (mm *MemoryManager) RemoveFileData(ctx context.Context, addr hostarch.Addr, length uint64) error {
	addr = hostarch.UntaggedUserAddr(addr)
	ar, err := madviseAddrRange(addr, length)
	if err != nil {
		return err
	}
	if length == 0 {
		return nil
	}
	type hole struct {
		fd     *vfs.FileDescription
		offset uint64
		length uint64
	}
	var (
		holes    []hole
		vmaErr   error
		unmapped bool
	)
	mm.mappingMu.RLock()
	next := ar.Start
	for vseg := mm.vmas.LowerBoundSegment(ar.Start); vseg.Ok() && vseg.Start() < ar.End; vseg = vseg.NextSegment() {
		if vseg.Start() > next {
			unmapped = true
		}
		vsegAR := vseg.Range().Intersect(ar)
		next = vsegAR.End
		vma := vseg.ValuePtr()
		if vma.mlockMode != memmap.MLockNone {
			vmaErr = linuxerr.EINVAL
			break
		}
		fd, ok := vma.id.(*vfs.FileDescription)
		if vma.mappable == nil || !ok {
			vmaErr = linuxerr.EINVAL
			break
		}
		if vma.private || !vma.maxPerms.Write {
			vmaErr = linuxerr.EACCES
			break
		}
		// The file's description outlives the mapping that mmap(2) gave it
		// to, which a concurrent munmap(2) may remove: Linux takes a
		// reference too, since it punches the hole without mmap_lock.
		fd.IncRef()
		holes = append(holes, hole{
			fd:     fd,
			offset: vma.off + uint64(vsegAR.Start-vseg.Start()),
			length: uint64(vsegAR.Length()),
		})
	}
	if vmaErr == nil && next < ar.End {
		unmapped = true
	}
	mm.mappingMu.RUnlock()

	// The files' translations go with their data, which takes the
	// MemoryManager's locks (memmap.MappingSpace.Invalidate).
	for i, h := range holes {
		if err == nil {
			err = h.fd.Allocate(ctx, linux.FALLOC_FL_PUNCH_HOLE|linux.FALLOC_FL_KEEP_SIZE, h.offset, h.length)
		}
		h.fd.DecRef(ctx)
		holes[i].fd = nil
	}
	if err != nil {
		return err
	}
	if vmaErr != nil {
		return vmaErr
	}
	if unmapped {
		return linuxerr.ENOMEM
	}
	return nil
}

// madviseMutateVMAs is similar to mm.vmas.MutateRange(), but:
//
// - madviseMutateVMAs locks mm.mappingMu for writing, as required to mutate
// mm.vmas.
//
// - If f returns a non-nil error, madviseMutateVMAs stops iteration and
// returns the error.
//
// - Consistent with Linux madvise(): "If there are some parts of the specified
// address range that are not mapped, the Linux version of madvise() ignores
// them and applies the call to the rest (but returns ENOMEM from the system
// call, as it should)."
//
// - If any vma in the range is sealed, madviseMutateVMAs returns EPERM without
// calling f.
//
// f runs synchronously under mappingMu. It must preserve the iterator's
// validity and must not reacquire mappingMu. checklocks cannot carry the
// held lock state or iterator ownership through the function value.
//
// +checklocksexclude:mm.mappingMu
func (mm *MemoryManager) madviseMutateVMAs(addr hostarch.Addr, length uint64, f func(vseg vmaIterator) error) error {
	ar, err := madviseAddrRange(addr, length)
	if err != nil {
		return err
	}
	if length == 0 {
		return nil
	}

	mm.mappingMu.Lock()
	defer mm.mappingMu.Unlock()
	// Sealed vmas may not be modified.
	if mm.isSealedLocked(ar) {
		return linuxerr.EPERM
	}
	vseg := mm.vmas.LowerBoundSegmentSplitBefore(ar.Start)
	if !vseg.Ok() {
		return linuxerr.ENOMEM
	}
	hadvgap := ar.Start < vseg.Start()
	for vseg.Start() < ar.End {
		vseg = mm.vmas.SplitAfter(vseg, ar.End)
		err := f(vseg)
		vseg = mm.vmas.MergePrev(vseg)
		if err != nil {
			mm.vmas.MergeNext(vseg)
			return err
		}
		if ar.End <= vseg.End() {
			mm.vmas.MergeNext(vseg)
			break
		}
		vgap := vseg.NextGap()
		if !vgap.IsEmpty() {
			hadvgap = true
		}
		vseg = vgap.NextSegment()
		if !vseg.Ok() {
			// No VMA reaching to the end of ar.
			return linuxerr.ENOMEM
		}
	}
	if hadvgap {
		return linuxerr.ENOMEM
	}
	return nil
}

// SetDontFork implements the semantics of madvise MADV_DONTFORK.
//
// Preconditions: addr and length are page-aligned.
//
// +checklocksexclude:mm.mappingMu
func (mm *MemoryManager) SetDontFork(addr hostarch.Addr, length uint64, dontfork bool) error {
	addr = hostarch.UntaggedUserAddr(addr)
	return mm.madviseMutateVMAs(addr, length, func(vseg vmaIterator) error {
		vseg.ValuePtr().dontfork = dontfork
		return nil
	})
}

// SetWipeOnFork implements the semantics of madvise MADV_WIPEONFORK and
// MADV_KEEPONFORK.
//
// +checklocksexclude:mm.mappingMu
func (mm *MemoryManager) SetWipeOnFork(addr hostarch.Addr, length uint64, wipe bool) error {
	addr = hostarch.UntaggedUserAddr(addr)
	return mm.madviseMutateVMAs(addr, length, func(vseg vmaIterator) error {
		vma := vseg.ValuePtr()
		// "MADV_WIPEONFORK is only supported on anonymous memory." -
		// mm/madvise.c:madvise_vma_behavior(). A vma maps a file, as one
		// with a vm_file in Linux, if it has a MappingIdentity, and a shared
		// anonymous vma maps a tmpfs file.
		if wipe && (vma.mappable != nil || vma.id != nil) {
			return linuxerr.EINVAL
		}
		vma.wipeOnFork = wipe
		return nil
	})
}

// SetVMAAnonName implements the semantics of Linux's
// prctl(PR_SET_VMA, PR_SET_VMA_ANON_NAME).
//
// +checklocksexclude:mm.mappingMu
func (mm *MemoryManager) SetVMAAnonName(addr hostarch.Addr, length uint64, name string, nameIsNil bool) error {
	// Check that name contains only valid characters; compare Linux
	// kernel/sys.c:is_valid_name_char(). `for ... := range string`
	// iterates Unicode runes, not bytes.
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c <= 0x1f || c >= 0x7f || c == '\\' || c == '`' || c == '$' || c == '[' || c == ']' {
			return linuxerr.EINVAL
		}
	}

	return mm.madviseMutateVMAs(addr, length, func(vseg vmaIterator) error {
		vma := vseg.ValuePtr()
		if vma.nameMut == memmap.NameMutDisallowed {
			return linuxerr.EBADF
		}
		if nameIsNil {
			vma.name = ""
			return nil
		}
		switch vma.nameMut {
		case memmap.NameMutAnon:
			vma.name = fmt.Sprintf("[anon:%s]", name)
		case memmap.NameMutAnonShmem:
			vma.name = fmt.Sprintf("[anon_shmem:%s]", name)
		default:
			panic(fmt.Sprintf("unknown memmap.NameMut: %d", vma.nameMut))
		}
		return nil
	})
}

// MSyncOpts holds options to MSync.
type MSyncOpts struct {
	// Sync has the semantics of MS_SYNC.
	Sync bool

	// Invalidate has the semantics of MS_INVALIDATE.
	Invalidate bool
}

// MSync implements the semantics of Linux's msync().
//
// +checklocksexclude:mm.mappingMu
func (mm *MemoryManager) MSync(ctx context.Context, addr hostarch.Addr, length uint64, opts MSyncOpts) error {
	addr = hostarch.UntaggedUserAddr(addr)
	if addr != addr.RoundDown() {
		return linuxerr.EINVAL
	}
	if length == 0 {
		return nil
	}
	la, ok := hostarch.Addr(length).RoundUp()
	if !ok {
		return linuxerr.ENOMEM
	}
	ar, ok := addr.ToRange(uint64(la))
	if !ok {
		return linuxerr.ENOMEM
	}
	if opts.Sync && mm.as != nil {
		if coherent, ok := mm.as.(platform.AddressSpaceCoherence); ok {
			if err := coherent.SyncRange(ctx, ar.Start, uint64(ar.Length())); err != nil {
				return err
			}
		}
	}

	mm.mappingMu.RLock()
	// Can't defer mm.mappingMu.RUnlock(); see below.
	vseg := mm.vmas.LowerBoundSegment(ar.Start)
	if !vseg.Ok() {
		mm.mappingMu.RUnlock()
		return linuxerr.ENOMEM
	}
	var unmapped bool
	lastEnd := ar.Start
	for {
		if !vseg.Ok() {
			mm.mappingMu.RUnlock()
			unmapped = true
			break
		}
		if lastEnd < vseg.Start() {
			unmapped = true
		}
		lastEnd = vseg.End()
		vma := vseg.ValuePtr()
		if opts.Invalidate && vma.mlockMode != memmap.MLockNone {
			mm.mappingMu.RUnlock()
			return linuxerr.EBUSY
		}
		// It's only possible to have dirtied the Mappable through a shared
		// mapping. Don't check if the mapping is writable, because mprotect
		// may have changed this, and also because Linux doesn't.
		if id := vma.id; opts.Sync && id != nil && vma.mappable != nil && !vma.private {
			// We can't call memmap.MappingIdentity.Msync while holding
			// mm.mappingMu since it may take fs locks that precede it in the
			// lock order.
			id.IncRef()
			mr := vseg.mappableRangeOf(vseg.Range().Intersect(ar))
			mm.mappingMu.RUnlock()
			err := id.Msync(ctx, mr)
			id.DecRef(ctx)
			if err != nil {
				return err
			}
			if lastEnd >= ar.End {
				break
			}
			mm.mappingMu.RLock()
			vseg = mm.vmas.LowerBoundSegment(lastEnd)
		} else {
			if lastEnd >= ar.End {
				mm.mappingMu.RUnlock()
				break
			}
			vseg = vseg.NextSegment()
		}
	}

	if unmapped {
		return linuxerr.ENOMEM
	}
	return nil
}

// GetSharedFutexKey is used by kernel.Task.GetSharedKey (see
// futex.Target.GetSharedKey).
//
// +checklocksexclude:mm.mappingMu
func (mm *MemoryManager) GetSharedFutexKey(ctx context.Context, addr hostarch.Addr, ref bool) (futex.Key, error) {
	ar, ok := addr.ToRange(4) // sizeof(int32).
	if !ok {
		return futex.Key{}, linuxerr.EFAULT
	}

	mm.mappingMu.RLock()
	defer mm.mappingMu.RUnlock()
	vseg, _, err := mm.getVMAsLocked(ctx, ar, hostarch.Read, false)
	if err != nil {
		return futex.Key{}, err
	}
	vma := vseg.ValuePtr()

	if vma.private {
		return futex.Key{
			Kind:   futex.KindSharedPrivate,
			Offset: uint64(addr),
		}, nil
	}

	var id memmap.MappingIdentity
	if ref && vma.id != nil {
		vma.id.IncRef()
		id = vma.id
	}
	return futex.Key{
		Kind:            futex.KindSharedMappable,
		Mappable:        vma.mappable,
		MappingIdentity: id,
		Offset:          vseg.mappableOffsetAt(addr),
	}, nil
}

// VirtualMemorySize returns the combined length in bytes of all mappings in
// mm.
//
// +checklocksexclude:mm.mappingMu
func (mm *MemoryManager) VirtualMemorySize() uint64 {
	mm.mappingMu.RLock()
	defer mm.mappingMu.RUnlock()
	return mm.usageAS
}

// VirtualMemorySizeRange returns the combined length in bytes of all mappings
// in ar in mm.
//
// +checklocksexclude:mm.mappingMu
func (mm *MemoryManager) VirtualMemorySizeRange(ar hostarch.AddrRange) uint64 {
	mm.mappingMu.RLock()
	defer mm.mappingMu.RUnlock()
	return uint64(mm.vmas.SpanRange(ar))
}

// ResidentSetSize returns the value advertised as mm's RSS in bytes: curRSS,
// less the discarded pages that the host holds none of (see discarded.go).
//
// +checklocksexclude:mm.activeMu
// +checklocksexclude:mm.discardedMu
func (mm *MemoryManager) ResidentSetSize() uint64 {
	mm.activeMu.RLock()
	if mm.discardedBytes.Load() == 0 {
		defer mm.activeMu.RUnlock()
		return mm.curRSS
	}
	mm.discardedMu.RLock()
	if c := mm.discardedCount.Load(); c != nil && c.gen == mm.discardedGen && time.Now().Before(c.until) {
		rss := mm.curRSS - min(mm.curRSS, c.nonResident)
		mm.discardedMu.RUnlock()
		mm.activeMu.RUnlock()
		return rss
	}
	start := time.Now()
	l := mm.discardedResidencyLocked(hostarch.AddrRange{Start: 0, End: ^hostarch.Addr(0)}, true)
	if took := time.Since(start); took >= discardedCountReuseMin {
		mm.discardedCount.Store(&discardedCount{
			gen:         mm.discardedGen,
			nonResident: l.nonResident,
			until:       start.Add(took + min(discardedCountReuse*took, discardedCountReuseMax)),
		})
	}
	rss := mm.curRSS - min(mm.curRSS, l.nonResident)
	keptCost := discardedCost(mm.discardedKept, mm.discardedKeptResident)
	mm.discardedMu.RUnlock()
	mm.activeMu.RUnlock()
	// Discarded pages that the host holds again are looked up on every count
	// until they are forgotten.
	if discardedCost(l.lookups, l.resident) >= max(pruneDiscardedGrowth, 2*keptCost) {
		mm.pruneDiscarded(nil)
	} else if discardedCost(len(l.stale), l.staleResident) >= pruneDiscardedStale {
		mm.pruneDiscarded(l.stale)
	}
	return rss
}

// ResidentSetSizes returns mm's RSS in bytes, as ResidentSetSize does, in two
// parts: anon, the pages that mm maps privately, its anonymous memory and its
// copies of others' pages, as /proc/[pid]/smaps counts them as Anonymous; and
// file, the rest, the pages of files and shared memory that it maps.
//
// +checklocksexclude:mm.activeMu
// +checklocksexclude:mm.discardedMu
func (mm *MemoryManager) ResidentSetSizes() (anon, file uint64) {
	rss := mm.ResidentSetSize()
	mm.activeMu.RLock()
	var private uint64
	for pseg := mm.pmas.FirstSegment(); pseg.Ok(); pseg = pseg.NextSegment() {
		if pseg.ValuePtr().private {
			private += uint64(pseg.Range().Length())
		}
	}
	// What ResidentSetSize leaves out are discarded pages, which are
	// private.
	nonResident := mm.curRSS - min(mm.curRSS, rss)
	mm.activeMu.RUnlock()
	anon = min(private-min(private, nonResident), rss)
	return anon, rss - anon
}

// AppendResidentFileRanges appends to ranges the MemoryFile ranges whose pages
// back mm's mappings, one for each of its pmas that maps a MemoryFile, and
// returns the result. It holds mm's activeMu for a copy of its pmas' ranges:
// with homes, few, however much memory mm maps. A page that mm maps at several
// addresses is in each range that maps it.
func (mm *MemoryManager) AppendResidentFileRanges(ranges []pgalloc.CapturedMemoryRange) []pgalloc.CapturedMemoryRange {
	mm.activeMu.RLock()
	defer mm.activeMu.RUnlock()
	for pseg := mm.pmas.FirstSegment(); pseg.Ok(); pseg = pseg.NextSegment() {
		if mf, ok := pseg.ValuePtr().file.(*pgalloc.MemoryFile); ok {
			ranges = append(ranges, pgalloc.CapturedMemoryRange{MemoryFile: mf, Range: pseg.fileRange()})
		}
	}
	return ranges
}

// MaxResidentSetSize returns the value advertised as mm's max RSS in bytes.
//
// +checklocksexclude:mm.activeMu
func (mm *MemoryManager) MaxResidentSetSize() uint64 {
	mm.activeMu.RLock()
	defer mm.activeMu.RUnlock()
	return mm.maxRSS
}

// VirtualDataSize returns the size of private data segments in mm.
//
// +checklocksexclude:mm.mappingMu
func (mm *MemoryManager) VirtualDataSize() uint64 {
	mm.mappingMu.RLock()
	defer mm.mappingMu.RUnlock()
	return mm.dataAS
}

// EnableMembarrierPrivate causes future calls to IsMembarrierPrivateEnabled to
// return true.
func (mm *MemoryManager) EnableMembarrierPrivate() {
	mm.membarrierPrivateEnabled.Store(1)
}

// IsMembarrierPrivateEnabled returns true if mm.EnableMembarrierPrivate() has
// previously been called.
func (mm *MemoryManager) IsMembarrierPrivateEnabled() bool {
	return mm.membarrierPrivateEnabled.Load() != 0
}

// EnableMembarrierRSeq causes future calls to IsMembarrierRSeqEnabled to
// return true.
func (mm *MemoryManager) EnableMembarrierRSeq() {
	mm.membarrierRSeqEnabled.Store(1)
}

// IsMembarrierRSeqEnabled returns true if mm.EnableMembarrierRSeq() has
// previously been called.
func (mm *MemoryManager) IsMembarrierRSeqEnabled() bool {
	return mm.membarrierRSeqEnabled.Load() != 0
}

// errVMANotFound is FindVMAByName's error. A debugger's every read and write
// of code looks for systrap's trap table, which the address spaces of other
// platforms, and those that systrap patched nothing in, have not: a
// formatted error cost each a microsecond.
var errVMANotFound = errors.New("no vma of the name in the range")

// FindVMAByName finds a vma with the specified name and returns its start address and offset.
//
// +checklocksexclude:mm.mappingMu
func (mm *MemoryManager) FindVMAByName(ar hostarch.AddrRange, name string) (hostarch.Addr, uint64, error) {
	mm.mappingMu.RLock()
	defer mm.mappingMu.RUnlock()

	for vseg := mm.vmas.LowerBoundSegment(ar.Start); vseg.Ok(); vseg = vseg.NextSegment() {
		start := vseg.Start()
		if !ar.Contains(start) {
			break
		}
		vma := vseg.ValuePtr()

		if vma.name == name {
			return start, vma.off, nil
		}
	}
	return 0, 0, errVMANotFound
}

// FindVMARange returns the address range of the vma containing addr, or an
// error if addr is not mapped. The RDMA proxy uses it to bound a
// driver-private DMA buffer (work queue / doorbell) whose backing region the
// guest describes by start address only, with no explicit length.
//
// +checklocksexclude:mm.mappingMu
func (mm *MemoryManager) FindVMARange(addr hostarch.Addr) (hostarch.AddrRange, error) {
	mm.mappingMu.RLock()
	defer mm.mappingMu.RUnlock()

	vseg := mm.vmas.FindSegment(addr)
	if !vseg.Ok() {
		return hostarch.AddrRange{}, linuxerr.EFAULT
	}
	return vseg.Range(), nil
}
