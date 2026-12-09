// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package linux

import (
	"math"

	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/sentry/arch"
	"gvisor.dev/gvisor/pkg/sentry/kernel"
	"gvisor.dev/gvisor/pkg/sentry/mm"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
)

// kcmpUnequal is what kcmp(2) returns for two objects that differ. Linux
// orders them by their scrambled kernel addresses, returning 1 or 2, which
// programs use at most to sort them; TTC returns 3, "not equal, but ordering
// information is unavailable", rather than an order that its own addresses
// would give and a checkpoint would change.
const kcmpUnequal = 3

// Kcmp implements Linux syscall kcmp(2): whether two tasks share a kernel
// object, 0 if they do and kcmpUnequal if they do not.
//
// Linux gives a task an I/O context and a System V semaphore undo list only
// once it needs one, and two tasks without one compare equal, their pointers
// both NULL (see KCMP_IO and KCMP_SYSVSEM below).
func Kcmp(t *kernel.Task, sysno uintptr, args arch.SyscallArguments) (uintptr, *kernel.SyscallControl, error) {
	pid1 := kernel.ThreadID(args[0].Int())
	pid2 := kernel.ThreadID(args[1].Int())
	typ := args[2].Int()
	idx1 := args[3].Uint64()
	idx2 := args[4].Uint64()

	// Tasks are looked up in the caller's PID namespace only.
	pidns := t.PIDNamespace()
	t1 := pidns.TaskWithID(pid1)
	t2 := pidns.TaskWithID(pid2)
	if t1 == nil || t2 == nil {
		return 0, nil, linuxerr.ESRCH
	}
	if !t.CanTrace(t1, false /* attach */) || !t.CanTrace(t2, false /* attach */) {
		return 0, nil, linuxerr.EPERM
	}

	var same bool
	switch typ {
	case linux.KCMP_FILE:
		f1 := kcmpFile(t1, idx1)
		if f1 == nil {
			return 0, nil, linuxerr.EBADF
		}
		defer f1.DecRef(t)
		f2 := kcmpFile(t2, idx2)
		if f2 == nil {
			return 0, nil, linuxerr.EBADF
		}
		defer f2.DecRef(t)
		same = f1 == f2
	case linux.KCMP_VM:
		var mm1, mm2 *mm.MemoryManager
		t1.WithMuLocked(func(t *kernel.Task) { mm1 = t.MemoryManager() })
		t2.WithMuLocked(func(t *kernel.Task) { mm2 = t.MemoryManager() })
		same = mm1 == mm2
	case linux.KCMP_FILES:
		var fdt1, fdt2 *kernel.FDTable
		t1.WithMuLocked(func(t *kernel.Task) { fdt1 = t.FDTable() })
		t2.WithMuLocked(func(t *kernel.Task) { fdt2 = t.FDTable() })
		same = fdt1 == fdt2
	case linux.KCMP_FS:
		same = t1.FSContext() == t2.FSContext()
	case linux.KCMP_SIGHAND:
		same = t1.ThreadGroup().SignalHandlers() == t2.ThreadGroup().SignalHandlers()
	case linux.KCMP_IO:
		// Linux gives a task an I/O context when its I/O priority is set
		// (ioprio_set(2)) or an I/O scheduler keeps state for it, and
		// CLONE_IO shares the parent's. Here a task has one while its I/O
		// priority is set; CLONE_IO is not kept, so two tasks that have one
		// differ.
		same = t1 == t2 || (t1.GetIOPrio() == 0 && t2.GetIOPrio() == 0)
	case linux.KCMP_SYSVSEM:
		// Linux gives a task an undo list for a semop(2) with SEM_UNDO, or
		// for a clone with CLONE_SYSVSEM, whose child shares it. Both are
		// ignored here, so no task has one.
		same = true
	case linux.KCMP_EPOLL_TFD:
		var slot linux.KcmpEpollSlot
		if _, err := slot.CopyIn(t, args[4].Pointer()); err != nil {
			return 0, nil, err
		}
		f1 := kcmpFile(t1, idx1)
		if f1 == nil {
			return 0, nil, linuxerr.EBADF
		}
		defer f1.DecRef(t)
		ef := kcmpFile(t2, uint64(slot.EFD))
		if ef == nil {
			return 0, nil, linuxerr.EBADF
		}
		defer ef.DecRef(t)
		ep, ok := ef.Impl().(*vfs.EpollInstance)
		if !ok {
			return 0, nil, linuxerr.EINVAL
		}
		target := ep.TargetFile(int32(slot.TFD), uint64(slot.TOff))
		if target == nil {
			return 0, nil, linuxerr.ENOENT
		}
		same = f1 == target
	default:
		return 0, nil, linuxerr.EINVAL
	}
	if same {
		return 0, nil, nil
	}
	return kcmpUnequal, nil, nil
}

// kcmpFile returns, with a reference held, the file that target holds under
// file descriptor number idx, or nil if there is none. As on Linux, whose
// get_file_raw_ptr() takes an unsigned int, only idx's low 32 bits count.
func kcmpFile(target *kernel.Task, idx uint64) *vfs.FileDescription {
	fd := uint32(idx)
	if fd > math.MaxInt32 {
		return nil
	}
	var f *vfs.FileDescription
	target.WithMuLocked(func(t *kernel.Task) {
		if fdt := t.FDTable(); fdt != nil {
			f, _ = fdt.Get(int32(fd))
		}
	})
	return f
}
