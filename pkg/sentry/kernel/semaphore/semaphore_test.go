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

package semaphore

import (
	"slices"
	"testing"

	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/sentry/contexttest"
	"gvisor.dev/gvisor/pkg/sentry/kernel/auth"
	"gvisor.dev/gvisor/pkg/sentry/kernel/ipc"
)

func executeOps(ctx context.Context, t *testing.T, set *Set, ops []linux.Sembuf, block bool) chan struct{} {
	set.mu.Lock()
	ch, _, err := set.executeOps(ctx, ops, 123, nil)
	set.mu.Unlock()
	if err != nil {
		t.Fatalf("ExecuteOps(ops) failed, err: %v, ops: %+v", err, ops)
	}
	if block {
		if ch == nil {
			t.Fatalf("ExecuteOps(ops) got: nil, expected: !nil, ops: %+v", ops)
		}
		if signalled(ch) {
			t.Fatalf("ExecuteOps(ops) channel should not have been signalled, ops: %+v", ops)
		}
	} else {
		if ch != nil {
			t.Fatalf("ExecuteOps(ops) got: %v, expected: nil, ops: %+v", ch, ops)
		}
	}
	return ch
}

func signalled(ch chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func TestBasic(t *testing.T) {
	ctx := contexttest.Context(t)
	set := &Set{obj: &ipc.Object{ID: 123}, sems: make([]sem, 1)}
	ops := []linux.Sembuf{
		{SemOp: 1},
	}
	executeOps(ctx, t, set, ops, false)

	ops[0].SemOp = -1
	executeOps(ctx, t, set, ops, false)

	ops[0].SemOp = -1
	ch1 := executeOps(ctx, t, set, ops, true)

	ops[0].SemOp = 1
	executeOps(ctx, t, set, ops, false)
	if !signalled(ch1) {
		t.Fatalf("ExecuteOps(ops) channel should not have been signalled, ops: %+v", ops)
	}
}

func TestWaitForZero(t *testing.T) {
	ctx := contexttest.Context(t)
	set := &Set{obj: &ipc.Object{ID: 123}, sems: make([]sem, 1)}
	ops := []linux.Sembuf{
		{SemOp: 0},
	}
	executeOps(ctx, t, set, ops, false)

	ops[0].SemOp = -2
	ch1 := executeOps(ctx, t, set, ops, true)

	ops[0].SemOp = 0
	executeOps(ctx, t, set, ops, false)

	ops[0].SemOp = 1
	executeOps(ctx, t, set, ops, false)

	ops[0].SemOp = 0
	chZero1 := executeOps(ctx, t, set, ops, true)

	ops[0].SemOp = 0
	chZero2 := executeOps(ctx, t, set, ops, true)

	ops[0].SemOp = 1
	executeOps(ctx, t, set, ops, false)
	if !signalled(ch1) {
		t.Fatalf("ExecuteOps(ops) channel should have been signalled, ops: %+v, set: %+v", ops, set)
	}

	ops[0].SemOp = -2
	executeOps(ctx, t, set, ops, false)
	if !signalled(chZero1) {
		t.Fatalf("ExecuteOps(ops) channel zero 1 should have been signalled, ops: %+v, set: %+v", ops, set)
	}
	if !signalled(chZero2) {
		t.Fatalf("ExecuteOps(ops) channel zero 2 should have been signalled, ops: %+v, set: %+v", ops, set)
	}
}

func TestNoWait(t *testing.T) {
	ctx := contexttest.Context(t)
	set := &Set{obj: &ipc.Object{ID: 123}, sems: make([]sem, 1)}
	ops := []linux.Sembuf{
		{SemOp: 1},
	}
	executeOps(ctx, t, set, ops, false)

	ops[0].SemOp = -2
	ops[0].SemFlg = linux.IPC_NOWAIT
	set.mu.Lock()
	defer set.mu.Unlock()
	if _, _, err := set.executeOps(ctx, ops, 123, nil); err != linuxerr.ErrWouldBlock {
		t.Fatalf("ExecuteOps(ops) wrong result, got: %v, expected: %v", err, linuxerr.ErrWouldBlock)
	}

	ops[0].SemOp = 0
	ops[0].SemFlg = linux.IPC_NOWAIT
	if _, _, err := set.executeOps(ctx, ops, 123, nil); err != linuxerr.ErrWouldBlock {
		t.Fatalf("ExecuteOps(ops) wrong result, got: %v, expected: %v", err, linuxerr.ErrWouldBlock)
	}
}

// A semop(2)'s operations apply all at once or not at all: when one would
// block or fails, those before it, and the adjustments they recorded, are
// reverted.
func TestOpsApplyAtOnce(t *testing.T) {
	ctx := contexttest.Context(t)
	_, set := newUndoTestSet(ctx, t, 2)
	l := NewUndoList()
	run := func(ops ...linux.Sembuf) error {
		set.mu.Lock()
		defer set.mu.Unlock()
		ch, _, err := set.executeOps(ctx, ops, 7, l)
		if ch != nil {
			t.Fatalf("executeOps(%+v) blocked", ops)
		}
		return err
	}
	wantAdj := func(want ...int16) {
		t.Helper()
		set.mu.Lock()
		defer set.mu.Unlock()
		l.mu.Lock()
		defer l.mu.Unlock()
		if len(l.undos) != 1 || !slices.Equal(l.undos[0].adj, want) {
			t.Errorf("adjustments: got %+v, want one undo of %v", l.undos, want)
		}
	}
	undo := int16(linux.SEM_UNDO)
	nowait := int16(linux.IPC_NOWAIT)

	if err := run(linux.Sembuf{SemNum: 0, SemOp: 1, SemFlg: undo}, linux.Sembuf{SemNum: 1, SemOp: -1, SemFlg: nowait}); err != linuxerr.ErrWouldBlock {
		t.Errorf("an operation that would block: got %v, want EAGAIN", err)
	}
	wantValues(t, set, 0, 0)
	wantAdj(0, 0)

	if err := run(linux.Sembuf{SemNum: 0, SemOp: 1, SemFlg: undo}, linux.Sembuf{SemNum: 1, SemOp: valueMax}, linux.Sembuf{SemNum: 1, SemOp: 1}); !linuxerr.Equals(linuxerr.ERANGE, err) {
		t.Errorf("a value beyond SEMVMX: got %v, want ERANGE", err)
	}
	wantValues(t, set, 0, 0)
	wantAdj(0, 0)

	set.mu.Lock()
	l.mu.Lock()
	l.undos[0].adj[1] = -linux.SEMAEM - 1
	l.mu.Unlock()
	set.mu.Unlock()
	if err := run(linux.Sembuf{SemNum: 0, SemOp: 1, SemFlg: undo}, linux.Sembuf{SemNum: 1, SemOp: 1, SemFlg: undo}); !linuxerr.Equals(linuxerr.ERANGE, err) {
		t.Errorf("an adjustment beyond -(SEMAEM+1): got %v, want ERANGE", err)
	}
	wantValues(t, set, 0, 0)
	wantAdj(0, -linux.SEMAEM-1)

	// Operations on one semaphore apply in turn.
	if err := run(linux.Sembuf{SemNum: 0, SemOp: 2, SemFlg: undo}, linux.Sembuf{SemNum: 0, SemOp: -1, SemFlg: undo}); err != nil {
		t.Errorf("operations on one semaphore: got %v", err)
	}
	wantValues(t, set, 1, 0)
	wantAdj(-1, -linux.SEMAEM-1)
	if err := run(linux.Sembuf{SemNum: 0, SemOp: 2, SemFlg: undo}, linux.Sembuf{SemNum: 0, SemOp: -4, SemFlg: undo | nowait}); err != linuxerr.ErrWouldBlock {
		t.Errorf("operations on one semaphore that would block: got %v, want EAGAIN", err)
	}
	wantValues(t, set, 1, 0)
	wantAdj(-1, -linux.SEMAEM-1)
}

// A semop(2) records its caller as the last process to operate on the
// semaphores it names, and on no other, as Linux does.
func TestPIDOfNamedSemaphores(t *testing.T) {
	ctx := contexttest.Context(t)
	set := &Set{obj: &ipc.Object{ID: 123}, sems: make([]sem, 3)}
	run := func(pid int32, ops ...linux.Sembuf) {
		t.Helper()
		set.mu.Lock()
		defer set.mu.Unlock()
		if ch, _, err := set.executeOps(ctx, ops, pid, nil); ch != nil || err != nil {
			t.Fatalf("executeOps(%+v): got channel %v, error %v; want neither", ops, ch, err)
		}
	}
	wantPIDs := func(want ...int32) {
		t.Helper()
		set.mu.Lock()
		defer set.mu.Unlock()
		for i, pid := range want {
			if got := set.sems[i].pid; got != pid {
				t.Errorf("semaphore %d: got pid %d, want %d", i, got, pid)
			}
		}
	}
	run(7, linux.Sembuf{SemNum: 1, SemOp: 1})
	wantPIDs(0, 7, 0)
	// Waiting for zero counts as an operation.
	run(8, linux.Sembuf{SemNum: 2, SemOp: 1}, linux.Sembuf{SemNum: 0, SemOp: 0})
	wantPIDs(8, 7, 8)
}

// A waiter for zero wakes when its semaphore reaches 0, not as it goes down
// or as other semaphores change.
func TestWaitForZeroWakesAtZero(t *testing.T) {
	ctx := contexttest.Context(t)
	set := &Set{obj: &ipc.Object{ID: 123}, sems: make([]sem, 2)}
	executeOps(ctx, t, set, []linux.Sembuf{{SemOp: 2}}, false)
	ch := executeOps(ctx, t, set, []linux.Sembuf{{SemOp: 0}}, true)
	executeOps(ctx, t, set, []linux.Sembuf{{SemNum: 1, SemOp: 1}}, false)
	if signalled(ch) {
		t.Fatalf("waiter for zero woken by another semaphore")
	}
	executeOps(ctx, t, set, []linux.Sembuf{{SemOp: -1}}, false)
	if signalled(ch) {
		t.Fatalf("waiter for zero woken at 1")
	}
	executeOps(ctx, t, set, []linux.Sembuf{{SemOp: -1}}, false)
	if !signalled(ch) {
		t.Fatalf("waiter for zero not woken at 0")
	}
}

// An operation of -32768, which int16 cannot negate, waits as on Linux: no
// value is enough for it.
func TestWaitForMinimum(t *testing.T) {
	ctx := contexttest.Context(t)
	set := &Set{obj: &ipc.Object{ID: 123}, sems: make([]sem, 1)}
	executeOps(ctx, t, set, []linux.Sembuf{{SemOp: valueMax}}, false)
	ch := executeOps(ctx, t, set, []linux.Sembuf{{SemOp: -valueMax - 1}}, true)
	executeOps(ctx, t, set, []linux.Sembuf{{SemOp: -1}}, false)
	executeOps(ctx, t, set, []linux.Sembuf{{SemOp: 1}}, false)
	if signalled(ch) {
		t.Fatalf("waiter for 32768 woken at %d", valueMax)
	}
	wantValues(t, set, valueMax)
}

func TestUnregister(t *testing.T) {
	ctx := contexttest.Context(t)
	r := NewRegistry(auth.NewRootUserNamespace())
	set, err := r.FindOrCreate(ctx, 123, 2, linux.FileMode(0x600), true, true, true)

	if err != nil {
		t.Fatalf("FindOrCreate() failed, err: %v", err)
	}
	if got := r.FindByID(set.obj.ID); got.obj.ID != set.obj.ID {
		t.Fatalf("FindById(%d) failed, got: %+v, expected: %+v", set.obj.ID, got, set)
	}

	ops := []linux.Sembuf{
		{SemOp: -1},
	}
	chs := make([]chan struct{}, 0, 5)
	for i := 0; i < 5; i++ {
		ch := executeOps(ctx, t, set, ops, true)
		chs = append(chs, ch)
	}

	creds := auth.CredentialsFromContext(ctx)
	if err := r.Remove(set.obj.ID, creds); err != nil {
		t.Fatalf("Remove(%d) failed, err: %v", set.obj.ID, err)
	}
	set.mu.Lock()
	dead := set.dead
	set.mu.Unlock()
	if !dead {
		t.Fatalf("set is not dead: %+v", set)
	}
	if got := r.FindByID(set.obj.ID); got != nil {
		t.Fatalf("FindById(%d) failed, got: %+v, expected: nil", set.obj.ID, got)
	}
	for i, ch := range chs {
		if !signalled(ch) {
			t.Fatalf("channel %d should have been signalled", i)
		}
	}
}

// checkIndexes checks what r says of its sets against sets, the sets that it
// should hold by index.
func checkIndexes(t *testing.T, r *Registry, sets map[int32]*Set) {
	t.Helper()
	wantSems, wantHighest := 0, int32(0)
	for index, set := range sets {
		if got := r.FindByIndex(index); got != set {
			t.Errorf("FindByIndex(%d): got %p, want %p", index, got, set)
		}
		wantSems += set.Size()
		wantHighest = max(wantHighest, index)
	}
	info := r.SemInfo()
	if got := int(info.SemAem); got != wantSems {
		t.Errorf("SemInfo().SemAem: got %d, want %d", got, wantSems)
	}
	if got := int(info.SemUsz); got != len(sets) {
		t.Errorf("SemInfo().SemUsz: got %d, want %d", got, len(sets))
	}
	if got := r.HighestIndex(); got != wantHighest {
		t.Errorf("HighestIndex(): got %d, want %d", got, wantHighest)
	}
}

// A registry gives a new set the lowest free index and counts its sets'
// semaphores as sets come and go, and as it does after a restore or a clone,
// which save no index.
func TestIndexes(t *testing.T) {
	ctx := contexttest.Context(t)
	creds := auth.CredentialsFromContext(ctx)
	r := NewRegistry(auth.NewRootUserNamespace())
	sets := make(map[int32]*Set)
	create := func(nsems int32) (*Set, int32) {
		t.Helper()
		set, err := r.FindOrCreate(ctx, linux.IPC_PRIVATE, nsems, linux.FileMode(0600), true, true, true)
		if err != nil {
			t.Fatalf("FindOrCreate(%d semaphores): %v", nsems, err)
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		for index, id := range r.indexes {
			if id == set.ID() {
				sets[index] = set
				return set, index
			}
		}
		t.Fatalf("set %d has no index", set.ID())
		return nil, 0
	}
	remove := func(index int32) {
		t.Helper()
		if err := r.Remove(sets[index].ID(), creds); err != nil {
			t.Fatalf("Remove(set of index %d): %v", index, err)
		}
		delete(sets, index)
	}
	for i := int32(0); i < 100; i++ {
		if _, index := create(i%5 + 1); index != i {
			t.Fatalf("set %d: got index %d", i, index)
		}
	}
	checkIndexes(t, r, sets)
	for _, index := range []int32{10, 20, 50} {
		remove(index)
	}
	checkIndexes(t, r, sets)
	if _, index := create(7); index != 10 {
		t.Errorf("set after removals of indexes 10, 20, 50: got index %d, want 10", index)
	}
	checkIndexes(t, r, sets)

	// A restored or cloned registry has no index until its first use.
	r.mu.Lock()
	r.index = nil
	r.mu.Unlock()
	checkIndexes(t, r, sets)
	r.mu.Lock()
	r.index = nil
	r.mu.Unlock()
	remove(99)
	checkIndexes(t, r, sets)
	r.mu.Lock()
	r.index = nil
	r.mu.Unlock()
	if _, index := create(3); index != 20 {
		t.Errorf("set after a rebuild: got index %d, want 20", index)
	}
	checkIndexes(t, r, sets)
	if err := r.Remove(12345, creds); !linuxerr.Equals(linuxerr.EINVAL, err) {
		t.Errorf("Remove of no set: got %v, want EINVAL", err)
	}
	checkIndexes(t, r, sets)
}

// A registry of setsMax sets has room for no more, until one goes.
func TestSetsMax(t *testing.T) {
	ctx := contexttest.Context(t)
	r := NewRegistry(auth.NewRootUserNamespace())
	var last *Set
	for i := 0; i < setsMax; i++ {
		set, err := r.FindOrCreate(ctx, linux.IPC_PRIVATE, 1, linux.FileMode(0600), true, true, true)
		if err != nil {
			t.Fatalf("FindOrCreate of set %d: %v", i, err)
		}
		last = set
	}
	if _, err := r.FindOrCreate(ctx, linux.IPC_PRIVATE, 1, linux.FileMode(0600), true, true, true); !linuxerr.Equals(linuxerr.ENOSPC, err) {
		t.Fatalf("FindOrCreate beyond %d sets: got %v, want ENOSPC", setsMax, err)
	}
	if err := r.Remove(last.ID(), auth.CredentialsFromContext(ctx)); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	set, err := r.FindOrCreate(ctx, linux.IPC_PRIVATE, 1, linux.FileMode(0600), true, true, true)
	if err != nil {
		t.Fatalf("FindOrCreate after a removal: %v", err)
	}
	if got := r.FindByIndex(setsMax - 1); got != set {
		t.Errorf("FindByIndex(%d): got %p, want the new set %p", setsMax-1, got, set)
	}
}

// BenchmarkCreateMany creates and removes 16,000 sets, as stress-ng's
// forkheavy stressor does.
func BenchmarkCreateMany(b *testing.B) {
	ctx := contexttest.Context(b)
	creds := auth.CredentialsFromContext(ctx)
	const n = 16000
	ids := make([]ipc.ID, n)
	for b.Loop() {
		r := NewRegistry(auth.NewRootUserNamespace())
		for i := range ids {
			set, err := r.FindOrCreate(ctx, linux.IPC_PRIVATE, 1, linux.FileMode(0600), true, true, true)
			if err != nil {
				b.Fatalf("FindOrCreate of set %d: %v", i, err)
			}
			ids[i] = set.ID()
		}
		for _, id := range ids {
			if err := r.Remove(id, creds); err != nil {
				b.Fatalf("Remove(%d): %v", id, err)
			}
		}
	}
}
