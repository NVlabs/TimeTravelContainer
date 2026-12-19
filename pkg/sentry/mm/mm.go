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

// Package mm provides a memory management subsystem. See README.md for a
// detailed overview.
//
// Lock order:
//
//	fs locks, except for memmap.Mappable locks
//		mm.MemoryManager.metadataMu
//			mm.MemoryManager.mappingMu
//				Locks taken by memmap.MappingIdentity and memmap.Mappable methods other
//				than Translate
//					kernel.TaskSet.mu
//						mm.MemoryManager.decommitMu
//							mm.MemoryManager.activeMu
//								Locks taken by memmap.Mappable.Translate
//									platform.AddressSpace locks
//										memmap.File locks
//								mm.MemoryManager.discardedMu
//					mm.aioManager.mu
//						mm.AIOContext.mu
//
// Only mm.MemoryManager.Fork is permitted to lock mm.MemoryManager.activeMu in
// multiple mm.MemoryManagers, as it does so in a well-defined order (parent
// first, then the new child).
package mm

import (
	"sync/atomic"

	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/atomicbitops"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/safemem"
	"gvisor.dev/gvisor/pkg/sentry/arch"
	"gvisor.dev/gvisor/pkg/sentry/kernel/auth"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/pgalloc"
	"gvisor.dev/gvisor/pkg/sentry/platform"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
)

// MapsCallbackFunc has all the parameters required for populating an entry of /proc/[pid]/maps.
type MapsCallbackFunc func(start, end hostarch.Addr, permissions hostarch.AccessType, private string, offset uint64, devMajor, devMinor uint32, inode uint64, path string)

// MemoryManager implements a virtual address space.
//
// +stateify savable
type MemoryManager struct {
	// p and mfp are immutable.
	p platform.Platform `state:"nosave"`

	// mf is the cached result of mfp.MemoryFile().
	//
	// mf is immutable.
	mf *pgalloc.MemoryFile `state:"nosave"`

	// homeOwner owns mm's homes (see allocatePrivateLocked), or is zero if mf
	// has none. It is immutable.
	homeOwner pgalloc.HomeOwner `state:"nosave"`

	// homes holds, for each block of homeBlockSize of mm's addresses, the
	// homes that mm reserved for it, the first first. It is protected by
	// activeMu.
	homes map[uint64][]memmap.FileRange `state:"nosave"`

	// fold is where mm's folds are; see FoldStep. It is protected by
	// activeMu.
	fold foldState `state:"nosave"`

	// foldGroup is mm's fork group, or 0 for any; see FoldGroup. It is set
	// before mm is used, and immutable after.
	foldGroup uint64 `state:"nosave"`

	// haveASIO is the cached result of p.SupportsAddressSpaceIO(). Aside from
	// eliminating an indirect call in the hot I/O path, this makes
	// MemoryManager.asioEnabled() a leaf function, allowing it to be inlined.
	//
	// haveASIO is immutable.
	haveASIO bool `state:"nosave"`

	// layout is the memory layout.
	//
	// layout is set by the binary loader before the MemoryManager can be used.
	layout arch.MmapLayout

	// users is the number of dependencies on the mappings in the MemoryManager.
	// When the number of references in users reaches zero, all mappings are
	// unmapped.
	//
	// +checkatomic
	users atomicbitops.Int32

	// mappingMu is analogous to Linux's struct mm_struct::mmap_sem.
	mappingMu mappingRWMutex `state:"nosave"`

	// vmas stores virtual memory areas. Since vmas are stored by value,
	// clients should usually use vmaIterator.ValuePtr() instead of
	// vmaIterator.Value() to get a pointer to the vma rather than a copy.
	//
	// Invariants: vmas are always page-aligned.
	//
	// +checklocks:mappingMu
	vmas vmaSet

	// brk is the mm's brk, which is manipulated using the brk(2) system call.
	// The brk is initially set up by the loader which maps an executable
	// binary into the mm.
	//
	// +checklocks:mappingMu
	brk hostarch.AddrRange

	// usageAS is vmas.Span(), cached to accelerate RLIMIT_AS checks.
	//
	// +checklocks:mappingMu
	usageAS uint64

	// lockedAS is the combined size in bytes of all vmas with vma.mlockMode !=
	// memmap.MLockNone.
	//
	// +checklocks:mappingMu
	lockedAS uint64

	// dataAS is the size of private data segments, like mm_struct->data_vm.
	// It means the vma which is private, writable, not stack.
	//
	// +checklocks:mappingMu
	dataAS uint64

	// New VMAs created by MMap use whichever of memmap.MMapOpts.MLockMode or
	// defMLockMode is greater.
	//
	// +checklocks:mappingMu
	defMLockMode memmap.MLockMode

	// decommitMu is locked for reading while the host discards pages that
	// madvise(MADV_DONTNEED or MADV_FREE) decommits in place, without
	// activeMu, and for writing by what must not see the pages while it does:
	// a fork, which would share them, and a fold, which would move them. See
	// decommit.
	decommitMu decommitRWMutex `state:"nosave"`

	// activeMu is loosely analogous to Linux's struct
	// mm_struct::page_table_lock.
	activeMu activeRWMutex `state:"nosave"`

	// liveForkPMAKey identifies an in-memory PMA metadata snapshot while a live
	// fork is being serialized. It is zero for durable checkpoint/restore.
	// Placing it before pmas ensures it is available to loadPmas.
	liveForkPMAKey uint64

	// liveForkCopies are the copies of pages that devices' DMA uses, which
	// the in-memory PMA metadata snapshot gives a live fork's children. The
	// snapshot holds a reference on them until ClearLiveForkPMASnapshot.
	liveForkCopies []memmap.FileRange `state:"nosave"`

	// pmas stores platform mapping areas used to implement vmas. Since pmas
	// are stored by value, clients should usually use pmaIterator.ValuePtr()
	// instead of pmaIterator.Value() to get a pointer to the pma rather than
	// a copy.
	//
	// Inserting or removing segments from pmas should happen along with a
	// call to mm.addRSSLocked or mm.removeRSSLocked.
	//
	// Invariants: pmas are always page-aligned. If a pma exists for a given
	// address, a vma must also exist for that address.
	//
	// +checklocks:activeMu
	pmas pmaSet `state:".([]pmaFlatSegment)"`

	// curRSS is pmas.Span(), cached to accelerate updates to maxRSS. It is
	// reported as the MemoryManager's RSS, less the discarded pages that the
	// host holds none of (see ResidentSetSize).
	//
	// curRSS should be modified only via addRSSLocked and removeRSSLocked, not
	// directly.
	//
	// +checklocks:activeMu
	curRSS uint64

	// discardedMu protects the record of the pages that madvise decommitted
	// in place, whose pmas count in curRSS although the host may hold none of
	// them; see discarded.go. decommit locks it without activeMu.
	discardedMu discardedRWMutex `state:"nosave"`

	// discarded holds the ranges of those pages, and is saved with mm (see
	// saveDiscarded). discardedNotes is how many segments were noted since mm
	// last pruned them, and discardedPruneDue whether a pruning for them is
	// due. discardedKept is how many segments the last pruning kept, and
	// discardedKeptResident how many bytes of their pages the host held.
	// discardedGen changes with discarded.
	//
	// +checklocks:discardedMu
	discarded discardedSet `state:".([]discardedFlatSegment)"`
	// +checklocks:discardedMu
	discardedNotes int `state:"nosave"`
	// +checklocks:discardedMu
	discardedPruneDue bool `state:"nosave"`
	// +checklocks:discardedMu
	discardedKept int `state:"nosave"`
	// +checklocks:discardedMu
	discardedKeptResident uint64 `state:"nosave"`
	// +checklocks:discardedMu
	discardedGen uint64 `state:"nosave"`

	// discardedBytes is the length of discarded's ranges. It changes with
	// discardedMu locked, and is read without it where a record of no pages
	// is all that matters.
	discardedBytes atomicbitops.Uint64 `state:"nosave"`

	// discardedCount is the last count of the discarded pages that the host
	// holds none of that took long enough to reuse (see ResidentSetSize).
	discardedCount atomic.Pointer[discardedCount] `state:"nosave"`

	// maxRSS is the maximum resident set size in bytes of a MemoryManager.
	// It is tracked as the application adds and removes mappings to pmas.
	//
	// maxRSS should be modified only via addRSSLocked, not directly.
	//
	// +checklocks:activeMu
	maxRSS uint64

	// hasPinned is true if pages in this MemoryManager have ever been pinned
	// by Pin. It is never cleared, even if all pinned pages are unpinned;
	// compare Linux's MMF_HAS_PINNED.
	//
	// +checklocks:activeMu
	hasPinned bool

	// as is the platform.AddressSpace that pmas are mapped into. as is immutable
	// until users becomes 0, at which point as becomes nil. Reads with a live
	// user reference need no lock. activeMu serializes teardown and invalidation
	// after the last user; checklocks cannot express this lifetime-dependent
	// locking.
	as platform.AddressSpace `state:"nosave"`

	// If captureInvalidations is true, calls to MM.Invalidate() are recorded
	// in capturedInvalidations rather than being applied immediately to pmas.
	// This is to avoid a race condition in MM.Fork(); see that function for
	// details.
	//
	// Neither field needs to be saved since captureInvalidations is only
	// enabled during MM.Fork(), during which saving can't occur.
	//
	// +checklocks:activeMu
	captureInvalidations bool `state:"zerovalue"`

	// +checklocks:activeMu
	capturedInvalidations []invalidateArgs `state:"nosave"`

	// dumpability describes if and how this MemoryManager may be dumped to
	// userspace. This is read under kernel.TaskSet.mu, so it can't be protected
	// by metadataMu.
	//
	// +checkatomic
	dumpability atomicbitops.Int32

	// userNS is Linux's mm_struct::user_ns: the user namespace in which
	// CAP_SYS_PTRACE grants access to this MemoryManager when it is not
	// dumpable. It is set by the loader before the MemoryManager becomes
	// visible to other tasks (and preserved across save/restore), and is
	// immutable thereafter.
	userNS *auth.UserNamespace

	metadataMu metadataMutex `state:"nosave"`

	// argv is the application argv. This is set up by the loader and may be
	// modified by prctl(PR_SET_MM_ARG_START/PR_SET_MM_ARG_END). No
	// requirements apply to argv; we do not require that argv.WellFormed().
	//
	// +checklocks:metadataMu
	argv hostarch.AddrRange

	// envv is the application envv. This is set up by the loader and may be
	// modified by prctl(PR_SET_MM_ENV_START/PR_SET_MM_ENV_END). No
	// requirements apply to envv; we do not require that envv.WellFormed().
	//
	// +checklocks:metadataMu
	envv hostarch.AddrRange

	// auxv is the ELF's auxiliary vector.
	//
	// +checklocks:metadataMu
	auxv arch.Auxv

	// executable is the executable for this MemoryManager. If executable
	// is not nil, it holds a reference on the FileDescription.
	//
	// +checklocks:metadataMu
	executable *vfs.FileDescription

	// aioManager keeps track of AIOContexts used for async IOs. AIOManager
	// must be cloned when CLONE_VM is used.
	aioManager aioManager

	// vdsoSigReturnAddr is the address of 'vdso_sigreturn'.
	//
	// +checklocks:metadataMu
	vdsoSigReturnAddr uint64

	// membarrierPrivateEnabled is non-zero if EnableMembarrierPrivate has
	// previously been called. Since, as of this writing,
	// MEMBARRIER_CMD_PRIVATE_EXPEDITED is implemented as a global memory
	// barrier, membarrierPrivateEnabled has no other effect.
	//
	// +checkatomic
	membarrierPrivateEnabled atomicbitops.Uint32

	// membarrierRSeqEnabled is non-zero if EnableMembarrierRSeq has previously
	// been called.
	//
	// +checkatomic
	membarrierRSeqEnabled atomicbitops.Uint32
}

// vma represents a virtual memory area.
//
// After MemoryManager construction, fields in stored VMAs are protected by its
// mappingMu, except as noted below. Detached copies are exclusively owned.
//
// Neither vma nor its generated iterators have a MemoryManager backpointer,
// so checklocks cannot name the owner mutex for their fields and methods.
//
// Note: new fields added to this struct must be added to vma.copy and
// vmaSetFunctions.Merge.
//
// +stateify savable
type vma struct {
	// mappable is the virtual memory object mapped by this vma. If mappable is
	// nil, the vma represents an anonymous mapping.
	mappable memmap.Mappable

	// off is the offset into mappable at which this vma begins. If mappable is
	// nil, off is meaningless.
	off uint64

	// To speedup VMA save/restore, we group and save the following booleans
	// as a single integer.

	// realPerms are the memory permissions on this vma, as defined by the
	// application.
	realPerms hostarch.AccessType `state:".(int)"`

	// effectivePerms are the memory permissions on this vma which are
	// actually used to control access.
	//
	// Invariant: effectivePerms == realPerms.Effective().
	effectivePerms hostarch.AccessType `state:"manual"`

	// maxPerms limits the set of permissions that may ever apply to this
	// memory, as well as accesses for which usermem.IOOpts.IgnorePermissions
	// is true (e.g. ptrace(PTRACE_POKEDATA)).
	//
	// Invariant: maxPerms == maxPerms.Effective().
	maxPerms hostarch.AccessType `state:"manual"`

	// private is true if this is a MAP_PRIVATE mapping, such that writes to
	// the mapping are propagated to a copy.
	private bool `state:"manual"`

	// growsDown is true if the mapping may be automatically extended downward
	// under certain conditions. If growsDown is true, mappable must be nil.
	//
	// There is currently no corresponding growsUp flag; in Linux, the only
	// architectures that can have VM_GROWSUP mappings are ia64, parisc, and
	// metag, none of which we currently support.
	growsDown bool `state:"manual"`

	// isStack is true if this is a MAP_STACK mapping.
	isStack bool `state:"manual"`

	// dontfork is the MADV_DONTFORK setting for this vma configured by madvise().
	dontfork bool

	// wipeOnFork is the MADV_WIPEONFORK setting for this vma configured by
	// madvise(): a child created by fork gets the vma without its pages, so
	// that it reads zeroes there. Only private anonymous vmas set it. It is
	// saved among realPerms' bits.
	wipeOnFork bool `state:"manual"`

	// eagerForkCopy is memmap.MMapOpts.EagerForkCopy.
	// It tells if the vma should be copied on fork() instead of
	// being marked for COW
	eagerForkCopy bool

	// sealed tells us whether the vma can be modified or not.
	sealed bool

	mlockMode memmap.MLockMode

	// numaPolicy is the NUMA policy for this vma set by mbind().
	numaPolicy linux.NumaPolicy

	// numaNodemask is the NUMA nodemask for this vma set by mbind().
	numaNodemask uint64

	// If id is not nil, it controls the lifecycle of mappable and provides vma
	// metadata shown in /proc/[pid]/maps, and the vma holds a reference.
	id memmap.MappingIdentity

	// If name is non-empty, it is a description of the vma printed in
	// /proc/[pid]/maps. name takes priority over id.MappedName().
	name string

	nameMut memmap.NameMut

	// lastFault records the last address that was paged faulted. It hints at
	// which direction addresses in this vma are being accessed.
	//
	// Accesses to this field in stored VMAs are atomic. Fault updates hold
	// mappingMu at least for reading and activeMu for writing. After
	// construction, VMA-set mutations hold mappingMu for writing, excluding
	// fault updates. Detached copies may use ordinary reads and writes.
	//
	// +checkatomic
	lastFault uintptr

	// writeRunEnd and writeRunPages describe the last write fault in this
	// vma: the end of the range it made usable, and how many pages it asked
	// for. A write fault that begins at writeRunEnd asks for twice as many.
	// See writeFaultRangeLocked.
	//
	// Heuristic state with the same locking as lastFault, and not saved.
	writeRunEnd   uintptr `state:"nosave"`
	writeRunPages uintptr `state:"nosave"`

	// allocRunStart, allocRunEnd and allocRunPages describe the last
	// allocation of private anonymous memory that this vma got pages by:
	// the range it allocated, and how many pages it could have. One that
	// continues the range, beginning at its end or ending at its start, may
	// have twice as many. See anonAllocRange.
	//
	// Heuristic state with the same locking as lastFault, and not saved.
	allocRunStart uintptr `state:"nosave"`
	allocRunEnd   uintptr `state:"nosave"`
	allocRunPages uintptr `state:"nosave"`
}

func (v *vma) copy() vma {
	return vma{
		mappable:       v.mappable,
		off:            v.off,
		realPerms:      v.realPerms,
		effectivePerms: v.effectivePerms,
		maxPerms:       v.maxPerms,
		private:        v.private,
		growsDown:      v.growsDown,
		isStack:        v.isStack,
		dontfork:       v.dontfork,
		wipeOnFork:     v.wipeOnFork,
		eagerForkCopy:  v.eagerForkCopy,
		sealed:         v.sealed,
		mlockMode:      v.mlockMode,
		numaPolicy:     v.numaPolicy,
		numaNodemask:   v.numaNodemask,
		id:             v.id,
		name:           v.name,
		nameMut:        v.nameMut,
		lastFault:      atomic.LoadUintptr(&v.lastFault),
		writeRunEnd:    atomic.LoadUintptr(&v.writeRunEnd),
		writeRunPages:  atomic.LoadUintptr(&v.writeRunPages),
		allocRunStart:  atomic.LoadUintptr(&v.allocRunStart),
		allocRunEnd:    atomic.LoadUintptr(&v.allocRunEnd),
		allocRunPages:  atomic.LoadUintptr(&v.allocRunPages),
	}
}

// pma represents a platform mapping area.
//
// Stored PMA metadata is protected by the owning MemoryManager.activeMu.
// Detached copies of the metadata can be used under exclusive ownership.
// Neither pma nor its generated iterators have a MemoryManager backpointer,
// so checklocks cannot name the owner mutex for their fields and methods.
//
// +stateify savable
type pma struct {
	// file is the file mapped by this pma. Only pmas for which file is of type
	// pgalloc.MemoryFile may be saved. pmas hold a reference to the
	// corresponding file range while they exist.
	file memmap.File `state:".(checkpoint.ResourceID)"`

	// off is the offset into file at which this pma begins.
	off uint64

	// translatePerms is the permissions returned by memmap.Mappable.Translate.
	// If private is true, translatePerms is hostarch.AnyAccess.
	translatePerms hostarch.AccessType

	// effectivePerms is the permissions allowed for non-ignorePermissions
	// accesses. maxPerms is the permissions allowed for ignorePermissions
	// accesses. These are vma.effectivePerms and vma.maxPerms respectively,
	// masked by pma.translatePerms and with Write disallowed if pma.needCOW is
	// true.
	//
	// These are stored in the pma so that the IO implementation can avoid
	// iterating mm.vmas when pmas already exist.
	effectivePerms hostarch.AccessType
	maxPerms       hostarch.AccessType

	// needCOW is true if writes to the mapping must be propagated to a copy.
	needCOW bool

	// private is true if this pma represents private memory.
	//
	// If private is true, file must be MemoryManager.mfp.MemoryFile(), and
	// calls to Invalidate for which memmap.InvalidateOpts.InvalidatePrivate is
	// false should ignore the pma.
	//
	// If private is false, this pma caches a translation from the
	// corresponding vma's memmap.Mappable.Translate.
	private bool

	// If huge is true, this pma was returned by a call to MemoryFile.Allocate()
	// with AllocOpts.Hugepage = true. Note that due to pma splitting, pma may
	// no longer be hugepage-aligned.
	//
	// Invariant: If huge == true, then private == true.
	huge bool

	// If internalMappings is not empty, it is the cached return value of
	// file.MapInternal for the memmap.FileRange mapped by this pma.
	internalMappings safemem.BlockSeq `state:"nosave"`
}

type invalidateArgs struct {
	ar   hostarch.AddrRange
	opts memmap.InvalidateOpts
}
