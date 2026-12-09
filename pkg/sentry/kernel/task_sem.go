// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package kernel

import (
	"gvisor.dev/gvisor/pkg/sentry/kernel/semaphore"
)

// SemUndoList returns t's System V semaphore undo list, where operations with
// SEM_UNDO record their adjustments, adding one if t has none.
//
// Preconditions: The caller must be running on the task goroutine.
//
// +checklocksignore
func (t *Task) SemUndoList() *semaphore.UndoList {
	// Only the task goroutine changes t.semUndos, so it needs no lock to read
	// it; t.mu orders the change for other tasks' reads (SemUndos).
	if l := t.semUndos; l != nil {
		return l
	}
	l := semaphore.NewUndoList()
	t.mu.Lock()
	t.semUndos = l
	t.mu.Unlock()
	return l
}

// SemUndos returns t's System V semaphore undo list, or nil if t has none.
func (t *Task) SemUndos() *semaphore.UndoList {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.semUndos
}

// dropSemUndos drops t's semaphore undo list, applying its adjustments if t is
// the last task that holds it, as Linux's ipc/sem.c:exit_sem() does when a
// task exits, unshares CLONE_SYSVSEM, or changes its IPC namespace.
//
// Preconditions: The caller must be running on the task goroutine.
func (t *Task) dropSemUndos() {
	t.mu.Lock()
	l := t.semUndos
	t.semUndos = nil
	t.mu.Unlock()
	if l != nil {
		l.DecRef(t, int32(t.k.RootPIDNamespace().IDOfThreadGroup(t.tg)))
	}
}
