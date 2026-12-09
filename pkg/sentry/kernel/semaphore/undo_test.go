// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package semaphore

import (
	"slices"
	"testing"

	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/sentry/contexttest"
	"gvisor.dev/gvisor/pkg/sentry/kernel/auth"
)

func newUndoTestSet(ctx context.Context, t *testing.T, nsems int32) (*Registry, *Set) {
	t.Helper()
	r := NewRegistry(auth.NewRootUserNamespace())
	set, err := r.FindOrCreate(ctx, linux.IPC_PRIVATE, nsems, linux.FileMode(0600), true, true, true)
	if err != nil {
		t.Fatalf("FindOrCreate: %v", err)
	}
	return r, set
}

func semValues(set *Set) []int16 {
	set.mu.Lock()
	defer set.mu.Unlock()
	vals := make([]int16, len(set.sems))
	for i := range set.sems {
		vals[i] = set.sems[i].value
	}
	return vals
}

func mustApply(ctx context.Context, t *testing.T, set *Set, l *UndoList, ops ...linux.Sembuf) {
	t.Helper()
	ch, _, err := set.ExecuteOps(ctx, ops, auth.CredentialsFromContext(ctx), 7, l)
	if ch != nil || err != nil {
		t.Fatalf("ExecuteOps(%+v): got channel %v, error %v; want neither", ops, ch, err)
	}
}

func wantValues(t *testing.T, set *Set, want ...int16) {
	t.Helper()
	if got := semValues(set); !slices.Equal(got, want) {
		t.Errorf("values: got %v, want %v", got, want)
	}
}

// The last task to drop an undo list undoes its operations with SEM_UNDO, and
// only those.
func TestUndoAppliedByLastHolder(t *testing.T) {
	ctx := contexttest.Context(t)
	creds := auth.CredentialsFromContext(ctx)
	_, set := newUndoTestSet(ctx, t, 2)
	if err := set.SetVal(ctx, 1, 5, creds, 1); err != nil {
		t.Fatalf("SetVal: %v", err)
	}
	l := NewUndoList()
	l.IncRef()
	mustApply(ctx, t, set, l,
		linux.Sembuf{SemNum: 0, SemOp: 3, SemFlg: linux.SEM_UNDO},
		linux.Sembuf{SemNum: 1, SemOp: -2, SemFlg: linux.SEM_UNDO})
	mustApply(ctx, t, set, l, linux.Sembuf{SemNum: 0, SemOp: 1})
	wantValues(t, set, 4, 3)

	l.DecRef(ctx, 9)
	wantValues(t, set, 4, 3)
	l.DecRef(ctx, 9)
	wantValues(t, set, 1, 5)
	if pid, err := set.GetPID(0, creds); err != nil || pid != 9 {
		t.Errorf("GetPID(0): got %d, %v; want 9", pid, err)
	}
}

// Operations that wait record their adjustments when they apply, and several
// on one semaphore add up.
func TestUndoWaitsAndAddsUp(t *testing.T) {
	ctx := contexttest.Context(t)
	creds := auth.CredentialsFromContext(ctx)
	_, set := newUndoTestSet(ctx, t, 1)
	l := NewUndoList()
	ops := []linux.Sembuf{{SemOp: -1, SemFlg: linux.SEM_UNDO}}
	ch, num, err := set.ExecuteOps(ctx, ops, creds, 7, l)
	if ch == nil || err != nil {
		t.Fatalf("ExecuteOps(%+v): got channel %v, error %v; want a channel", ops, ch, err)
	}
	set.AbortWait(num, ch)
	mustApply(ctx, t, set, nil, linux.Sembuf{SemOp: 4})
	mustApply(ctx, t, set, l, ops...)
	mustApply(ctx, t, set, l,
		linux.Sembuf{SemOp: 2, SemFlg: linux.SEM_UNDO},
		linux.Sembuf{SemOp: -1, SemFlg: linux.SEM_UNDO})
	wantValues(t, set, 4)
	l.DecRef(ctx, 9)
	wantValues(t, set, 4)
}

// semctl SETVAL and SETALL void the adjustments of what they set.
func TestUndoClearedBySetVal(t *testing.T) {
	ctx := contexttest.Context(t)
	creds := auth.CredentialsFromContext(ctx)
	_, set := newUndoTestSet(ctx, t, 2)
	l := NewUndoList()
	mustApply(ctx, t, set, l,
		linux.Sembuf{SemNum: 0, SemOp: 2, SemFlg: linux.SEM_UNDO},
		linux.Sembuf{SemNum: 1, SemOp: 3, SemFlg: linux.SEM_UNDO})
	if err := set.SetVal(ctx, 0, 10, creds, 1); err != nil {
		t.Fatalf("SetVal: %v", err)
	}
	l.DecRef(ctx, 9)
	wantValues(t, set, 10, 0)

	l = NewUndoList()
	mustApply(ctx, t, set, l,
		linux.Sembuf{SemNum: 0, SemOp: 1, SemFlg: linux.SEM_UNDO},
		linux.Sembuf{SemNum: 1, SemOp: 1, SemFlg: linux.SEM_UNDO})
	if err := set.SetValAll(ctx, []uint16{4, 4}, creds, 1); err != nil {
		t.Fatalf("SetValAll: %v", err)
	}
	l.DecRef(ctx, 9)
	wantValues(t, set, 4, 4)
}

// Removing a set voids its adjustments.
func TestUndoDroppedWithSet(t *testing.T) {
	ctx := contexttest.Context(t)
	r, set := newUndoTestSet(ctx, t, 1)
	l := NewUndoList()
	mustApply(ctx, t, set, l, linux.Sembuf{SemOp: 1, SemFlg: linux.SEM_UNDO})
	if err := r.Remove(set.ID(), auth.CredentialsFromContext(ctx)); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	l.mu.Lock()
	n := len(l.undos)
	l.mu.Unlock()
	if n != 0 {
		t.Errorf("undo list holds %d adjustments of a removed set, want none", n)
	}
	l.DecRef(ctx, 9)
}

// An adjustment stays within [-32768, 32767], or its operation fails with
// ERANGE; applying adjustments keeps values within [0, 32767].
func TestUndoRange(t *testing.T) {
	ctx := contexttest.Context(t)
	creds := auth.CredentialsFromContext(ctx)
	_, set := newUndoTestSet(ctx, t, 1)
	l := NewUndoList()
	mustApply(ctx, t, set, l, linux.Sembuf{SemOp: linux.SEMVMX, SemFlg: linux.SEM_UNDO})
	mustApply(ctx, t, set, nil, linux.Sembuf{SemOp: -linux.SEMVMX})
	ops := []linux.Sembuf{{SemOp: 2, SemFlg: linux.SEM_UNDO}}
	if _, _, err := set.ExecuteOps(ctx, ops, creds, 7, l); !linuxerr.Equals(linuxerr.ERANGE, err) {
		t.Errorf("ExecuteOps(%+v) beyond the adjustment range: got %v, want ERANGE", ops, err)
	}
	wantValues(t, set, 0)
	mustApply(ctx, t, set, l, linux.Sembuf{SemOp: 1, SemFlg: linux.SEM_UNDO})
	l.DecRef(ctx, 9)
	wantValues(t, set, 0)
}
