// Copyright 2019 The gVisor Authors.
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

package pgalloc

import (
	"context"
	"fmt"

	"gvisor.dev/gvisor/pkg/bufcharge"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/sentry/checkpoint"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
)

// contextID is this package's type for context.Context.Value keys.
type contextID int

const (
	// CtxMemoryFile is a Context.Value key for a MemoryFile.
	CtxMemoryFile contextID = iota

	// CtxMemoryCgroupID is the memory cgroup id which the task belongs to.
	CtxMemoryCgroupID

	// CtxMemoryFileMap is a Context.Value key for mapping
	// MemoryFileOpts.RestoreID to *MemoryFile. This is used for save/restore.
	CtxMemoryFileMap

	// CtxLiveForkClone indicates that state is being loaded as an in-memory
	// live fork. Restored page owners must acquire references to existing
	// MemoryFile ranges instead of relying on MemoryFile restore to create them.
	CtxLiveForkClone

	// CtxLiveForkSource indicates that save preparation is for an in-memory
	// live fork. Mutable filesystem objects must establish CoW before metadata
	// serialization begins.
	CtxLiveForkSource

	// CtxLiveForkRemoteMemoryClone indicates that a live-fork child uses a
	// separately cloned MemoryFile whose allocator metadata already contains
	// the complete target object graph's page references. Live-fork restore
	// hooks must still run, but must not increment page references again.
	CtxLiveForkRemoteMemoryClone

	// CtxMemoryRangeCapture identifies the branch-scoped set of MemoryFile
	// ranges referenced by the state graph currently being saved. Save hooks
	// for MemoryFile-backed objects use this to opt their ranges into sparse
	// distributed-fork and dehydration images.
	CtxMemoryRangeCapture

	// CtxSparseRelocation maps serialized MemoryFile offsets to an existing
	// family MemoryFile during sparse branch restore.
	CtxSparseRelocation

	// CtxSparseRestoreRefs stages restored object references until state load
	// has completed successfully.
	CtxSparseRestoreRefs

	// CtxMemoryPolicy is a Context.Value key for the MemoryPolicy of the task
	// that allocates memory, if its kernel shows the host's CPU topology.
	CtxMemoryPolicy

	// CtxPopulating is a Context.Value key, true if the pages allocated in
	// ctx are a population's; see IsPopulating.
	CtxPopulating

	// CtxSyscallMayRestart is a Context.Value key, true if ctx is that of a
	// task's goroutine, which runs system calls that return as their own
	// what their I/O returns, so that I/O may stop short of the memory it
	// needs and have its call restart; see MemoryFile.ReserveForSyscall.
	CtxSyscallMayRestart

	// CtxLimited is a Context.Value key, true if the pages allocated in ctx
	// are limited; see IsLimited.
	CtxLimited

	// CtxMemoryWaiter is a Context.Value key for the MemoryWaiter of the
	// task whose goroutine ctx is, if it is one; see MemoryWaiterFromContext.
	CtxMemoryWaiter
)

// SyscallMayRestart returns true if I/O in ctx may stop short of the memory
// it needs and have its system call restart; see CtxSyscallMayRestart.
func SyscallMayRestart(ctx context.Context) bool {
	v, _ := ctx.Value(CtxSyscallMayRestart).(bool)
	return v
}

// IsLimited returns true if the pages allocated in ctx are limited (see
// AllocOpts.Limited): an allocation that would take what counts against the
// commit limit past it allocates nothing, and fails with ErrOverCommitLimit.
// Those of a fill for an application's fault are, as the fault's own are,
// and those of I/O that waits for room and tries again (see MemoryWaiter),
// and of a small population, which stops: allocations that tasks make at
// once, after the check that they may run, take a family past its limit
// together.
func IsLimited(ctx context.Context) bool {
	v, _ := ctx.Value(CtxLimited).(bool)
	return v
}

// MemoryWaiter waits, for an allocation that a commit limit refused (see
// AllocOpts.Limited), for its family to be within its memory limit again.
type MemoryWaiter interface {
	// WaitForMemory blocks while the family is over its memory limit, after
	// its out-of-memory killer has killed a process to bring it back within
	// it. It returns false if it was interrupted, as when the waiting task is
	// killed, if the killer let the allocation go past the limit rather than
	// kill again, or, without blocking, if the family is within its limit,
	// whose room the allocation may need more than.
	WaitForMemory() bool

	// Killed returns true if the waiting task is being killed.
	Killed() bool
}

// MemoryWaiterFromContext returns the MemoryWaiter of ctx, if it is the
// context of a task's goroutine, or nil.
func MemoryWaiterFromContext(ctx context.Context) MemoryWaiter {
	w, _ := ctx.Value(CtxMemoryWaiter).(MemoryWaiter)
	return w
}

// WaitForMemory has the task of ctx wait, for an allocation that the commit
// limit refused (see AllocOpts.Limited) before its caller did anything, for
// its family to be within its memory limit (see MemoryWaiter), and returns
// true if the caller tries again limited, false if it tries again allocating
// past the limit, or EINTR, which the caller returns, if the task was killed
// meanwhile: its process exits. The caller holds no lock but those of the
// system call it serves (see kernel.memoryLimiter.releaseIOWaiters).
//
// With no task to wait in ctx, as AIO's I/O has, the allocation goes past the
// limit, as all did. So does that of a task interrupted otherwise, as by a
// signal, as Linux charges a cgroup past its limit for what it does not fail:
// the caller does not know whether its system call may restart, nor, as for
// a signal frame, whether it has one; that of a task that the family's
// out-of-memory killer lets go past the limit, as it does before it kills
// again while the processes it killed have yet to exit; and that of a family
// within its limit, whose room an allocation of two 2 MiB pages may need more
// than.
func WaitForMemory(ctx context.Context) (bool, error) {
	w := MemoryWaiterFromContext(ctx)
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

// IsPopulating returns true if the pages allocated in ctx are a population's,
// as mmap(MAP_POPULATE) and mlock make, which the application may commit with
// no fault the Sentry sees, where Linux commits them before the system call
// returns: their allocations set AllocOpts.Populating.
func IsPopulating(ctx context.Context) bool {
	v, _ := ctx.Value(CtxPopulating).(bool)
	return v
}

// IsLiveForkClone returns true if ctx is loading an in-memory live fork.
func IsLiveForkClone(ctx context.Context) bool {
	if v := ctx.Value(CtxLiveForkClone); v != nil {
		return v.(bool)
	}
	return false
}

// IsLiveForkRemoteMemoryClone returns true if the live-fork target has a
// distinct, metadata-cloned MemoryFile.
func IsLiveForkRemoteMemoryClone(ctx context.Context) bool {
	if v := ctx.Value(CtxLiveForkRemoteMemoryClone); v != nil {
		return v.(bool)
	}
	return false
}

// LiveForkCloneNeedsPageRefs returns true when restore hooks must acquire
// references in a shared source MemoryFile. Remote-memory clones inherit the
// graph's reference counts in their cloned allocator metadata instead.
func LiveForkCloneNeedsPageRefs(ctx context.Context) bool {
	return IsLiveForkClone(ctx) && !IsLiveForkRemoteMemoryClone(ctx)
}

// IsLiveForkSource returns true if ctx is preparing an in-memory live fork.
func IsLiveForkSource(ctx context.Context) bool {
	if v := ctx.Value(CtxLiveForkSource); v != nil {
		return v.(bool)
	}
	return false
}

// MemoryFileFromContext returns the MemoryFile used by ctx, or nil if no such
// MemoryFile exists.
func MemoryFileFromContext(ctx context.Context) *MemoryFile {
	if v := ctx.Value(CtxMemoryFile); v != nil {
		return v.(*MemoryFile)
	}
	return nil
}

// CountKernelObjectsFromContext counts n bytes that kernel objects made in ctx
// hold against the commit limit of its MemoryFile, if it has one, as
// MemoryFile.CountKernelObjects does.
func CountKernelObjectsFromContext(ctx context.Context, n int64) {
	if mf := MemoryFileFromContext(ctx); mf != nil {
		mf.CountKernelObjects(n)
	}
}

// BufferAccounterFromContext returns the Accounter with which the kernel
// buffers that ctx fills count against its MemoryFile's commit limit, or nil
// if ctx has no MemoryFile, or is nil, as some callers of the buffers pass;
// see MemoryFile.HoldKernelBytes.
func BufferAccounterFromContext(ctx context.Context) bufcharge.Accounter {
	if ctx == nil {
		return nil
	}
	if mf := MemoryFileFromContext(ctx); mf != nil {
		return mf
	}
	return nil
}

// MemoryCgroupIDFromContext returns the memory cgroup id of the ctx, or
// zero if the ctx does not belong to any memory cgroup.
func MemoryCgroupIDFromContext(ctx context.Context) uint32 {
	if v := ctx.Value(CtxMemoryCgroupID); v != nil {
		return v.(uint32)
	}
	return 0
}

// MemoryFileMapFromContext returns the memory file map used by ctx, or nil if
// no such map exists.
func MemoryFileMapFromContext(ctx context.Context) map[checkpoint.ResourceID]*MemoryFile {
	if v := ctx.Value(CtxMemoryFileMap); v != nil {
		return v.(map[checkpoint.ResourceID]*MemoryFile)
	}
	return nil
}

// MemoryRangeCaptureFromContext returns the branch-scoped memory capture used
// by ctx, or nil when the caller is performing an ordinary checkpoint.
func MemoryRangeCaptureFromContext(ctx context.Context) *MemoryRangeCapture {
	if v := ctx.Value(CtxMemoryRangeCapture); v != nil {
		return v.(*MemoryRangeCapture)
	}
	return nil
}

// SparseRelocationFromContext returns the sparse restore relocation table.
func SparseRelocationFromContext(ctx context.Context) *SparseRelocation {
	if v := ctx.Value(CtxSparseRelocation); v != nil {
		return v.(*SparseRelocation)
	}
	return nil
}

// RelocateMemoryFileRange relocates fr when sparse restore is active.
func RelocateMemoryFileRange(ctx context.Context, mf *MemoryFile, fr memmap.FileRange) (memmap.FileRange, error) {
	relocation := SparseRelocationFromContext(ctx)
	if relocation == nil || fr.Length() == 0 {
		return fr, nil
	}
	if mf == nil {
		return memmap.FileRange{}, fmt.Errorf("cannot relocate range %v for a nil MemoryFile", fr)
	}
	return relocation.Range(mf.ResourceID(), fr)
}

// AcquireRestoreRef acquires or transactionally stages one restored owner
// reference according to ctx.
func AcquireRestoreRef(ctx context.Context, mf *MemoryFile, fr memmap.FileRange, memCgID uint32) {
	if transaction, ok := ctx.Value(CtxSparseRestoreRefs).(*SparseReferenceTransaction); ok && transaction != nil {
		transaction.Add(mf, fr, memCgID)
		return
	}
	mf.IncRef(fr, memCgID)
}
