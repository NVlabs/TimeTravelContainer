// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package semaphore

import (
	"slices"

	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/atomicbitops"
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/sentry/ktime"
	"gvisor.dev/gvisor/pkg/sync"
)

// UndoList holds the semaphore adjustments of the tasks that share it, as
// Linux's struct sem_undo_list: semop(2) with SEM_UNDO records there the
// inverse of each operation that it applies, and the last task to drop the
// list applies them all (ipc/sem.c:exit_sem()). Tasks share a list across
// clone(CLONE_SYSVSEM), as a process's threads do.
//
// +stateify savable
type UndoList struct {
	// refs is the number of tasks that hold the list.
	refs atomicbitops.Int64

	// mu protects undos. A Set's mu, if held, is taken before it.
	mu sync.Mutex `state:"nosave"`

	// undos holds the list's adjustments of each semaphore set that its tasks
	// have operated on with SEM_UNDO.
	//
	// +checklocks:mu
	undos []*undo
}

// undo is the adjustments of an UndoList for one semaphore set, as Linux's
// struct sem_undo.
//
// +stateify savable
type undo struct {
	// list and set are immutable.
	list *UndoList
	set  *Set

	// adj holds the adjustment of each of set's semaphores. set.mu protects
	// it; checklocks cannot follow set.
	adj []int16
}

// NewUndoList returns an empty UndoList that one task holds.
func NewUndoList() *UndoList {
	l := &UndoList{}
	l.refs.Store(1)
	return l
}

// IncRef adds a task's hold on l.
func (l *UndoList) IncRef() {
	l.refs.Add(1)
}

// DecRef drops a task's hold on l. The last applies l's adjustments to the
// sets that still exist, as the process with the given ID in the root PID
// namespace.
func (l *UndoList) DecRef(ctx context.Context, pid int32) {
	if l.refs.Add(-1) != 0 {
		return
	}
	l.mu.Lock()
	undos := l.undos
	l.undos = nil
	l.mu.Unlock()
	for _, u := range undos {
		u.set.applyUndo(ctx, u, pid)
	}
}

// undoLocked returns l's undo for s, adding one if l has none.
//
// +checklocks:s.mu
func (s *Set) undoLocked(l *UndoList) *undo {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, u := range l.undos {
		if u.set == s {
			return u
		}
	}
	u := &undo{list: l, set: s, adj: make([]int16, len(s.sems))}
	l.undos = append(l.undos, u)
	s.undos = append(s.undos, u)
	return u
}

// recordUndo adds to adj, a semop(2) caller's adjustments of a set, the
// inverse of op, which the caller applies with SEM_UNDO, failing with ERANGE
// if the adjustment would leave the range that Linux keeps adjustments in
// (ipc/sem.c:perform_atomic_semop()). The caller stores adj in its undo list
// once all of its operations apply.
func recordUndo(adj []int16, op linux.Sembuf) error {
	v := int32(adj[op.SemNum]) - int32(op.SemOp)
	if v < -linux.SEMAEM-1 || v > linux.SEMAEM {
		return linuxerr.ERANGE
	}
	adj[op.SemNum] = int16(v)
	return nil
}

// applyUndo applies u's adjustments to s, as the process with pid, and drops
// u, since the last of its tasks is done with s. Like Linux, it keeps each
// value within the semaphores' range.
//
// +checklocksexclude:s.mu
func (s *Set) applyUndo(ctx context.Context, u *undo, pid int32) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dead {
		return
	}
	s.removeUndoLocked(u)
	for i, adj := range u.adj {
		if adj == 0 {
			continue
		}
		sem := &s.sems[i]
		sem.value = int16(max(0, min(int32(sem.value)+int32(adj), valueMax)))
		sem.pid = pid
		sem.wakeWaiters()
	}
	s.opTime = ktime.NowFromContext(ctx)
}

// removeUndoLocked removes u from s.undos.
//
// +checklocks:s.mu
func (s *Set) removeUndoLocked(u *undo) {
	if i := slices.Index(s.undos, u); i >= 0 {
		s.undos = slices.Delete(s.undos, i, i+1)
	}
}

// clearUndosLocked zeroes every list's adjustment of semaphore num, or of all
// of s's semaphores if num is negative, as semctl(2) SETVAL and SETALL do.
//
// +checklocks:s.mu
func (s *Set) clearUndosLocked(num int32) {
	for _, u := range s.undos {
		if num >= 0 {
			u.adj[num] = 0
		} else {
			clear(u.adj)
		}
	}
}

// dropUndosLocked removes s's undos from their lists, as s is removed.
//
// +checklocks:s.mu
func (s *Set) dropUndosLocked() {
	for _, u := range s.undos {
		l := u.list
		l.mu.Lock()
		if i := slices.Index(l.undos, u); i >= 0 {
			l.undos = slices.Delete(l.undos, i, i+1)
		}
		l.mu.Unlock()
	}
	s.undos = nil
}
