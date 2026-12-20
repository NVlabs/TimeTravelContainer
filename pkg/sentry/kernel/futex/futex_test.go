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

package futex

import (
	"fmt"
	"math"
	"runtime"
	"testing"
	"time"
	"unsafe"

	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/atomicbitops"
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sync"
)

func encodeWakeOp(op uint32, opArg int32, cmp uint32, cmpArg int32) uint32 {
	return op<<28 | (uint32(opArg)&0xfff)<<12 | cmp<<24 | uint32(cmpArg)&0xfff
}

func TestAtomicOpSignedArgumentsAndComparison(t *testing.T) {
	tests := []struct {
		name      string
		initial   uint32
		op        uint32
		wantValue uint32
		wantCond  bool
	}{
		{
			name:      "old value is negative",
			initial:   0x80000016,
			op:        encodeWakeOp(linux.FUTEX_OP_ANDN|linux.FUTEX_OP_OPARG_SHIFT, 31, linux.FUTEX_OP_CMP_LT, 0),
			wantValue: 22,
			wantCond:  true,
		},
		{
			name:      "comparison argument is negative",
			initial:   0,
			op:        encodeWakeOp(linux.FUTEX_OP_SET, 0, linux.FUTEX_OP_CMP_GT, -1),
			wantValue: 0,
			wantCond:  true,
		},
		{
			name:      "operation argument is negative",
			initial:   5,
			op:        encodeWakeOp(linux.FUTEX_OP_ADD, -1, linux.FUTEX_OP_CMP_EQ, 5),
			wantValue: 4,
			wantCond:  true,
		},
		{
			name:      "invalid negative shift is masked like Linux",
			initial:   0,
			op:        encodeWakeOp(linux.FUTEX_OP_OR|linux.FUTEX_OP_OPARG_SHIFT, -1, linux.FUTEX_OP_CMP_EQ, 0),
			wantValue: 0x80000000,
			wantCond:  true,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			d := newTestData(sizeofInt32)
			if _, err := d.SwapUint32(0, test.initial); err != nil {
				t.Fatalf("SwapUint32: %v", err)
			}
			gotCond, err := atomicOp(d, 0, test.op)
			if err != nil {
				t.Fatalf("atomicOp: %v", err)
			}
			gotValue, err := d.LoadUint32(0)
			if err != nil {
				t.Fatalf("LoadUint32: %v", err)
			}
			if gotValue != test.wantValue || gotCond != test.wantCond {
				t.Errorf("atomicOp: got value %#x, condition %t; want value %#x, condition %t", gotValue, gotCond, test.wantValue, test.wantCond)
			}
		})
	}
}

// testData implements the Target interface, and allows us to
// treat the address passed for futex operations as an index in
// a byte slice for testing simplicity.
type testData struct {
	context.Context
	data []byte

	// bits are the WaiterBits of the test's address space.
	bits *WaiterBits

	// sharedKind is the Kind of the keys that GetSharedKey returns:
	// KindSharedMappable, unless set.
	sharedKind KeyKind

	// sharedKey, if set, returns the keys that GetSharedKey returns instead.
	sharedKey func(addr hostarch.Addr) Key
}

const sizeofInt32 = 4

func newTestData(size uint) testData {
	return testData{
		data:       make([]byte, size),
		bits:       new(WaiterBits),
		sharedKind: KindSharedMappable,
	}
}

func (t testData) SwapUint32(addr hostarch.Addr, new uint32) (uint32, error) {
	val := (*atomicbitops.Uint32)(unsafe.Pointer(&t.data[addr])).Swap(new)
	return val, nil
}

func (t testData) CompareAndSwapUint32(addr hostarch.Addr, old, new uint32) (uint32, error) {
	if (*atomicbitops.Uint32)(unsafe.Pointer(&t.data[addr])).CompareAndSwap(old, new) {
		return old, nil
	}
	return (*atomicbitops.Uint32)(unsafe.Pointer(&t.data[addr])).Load(), nil
}

func (t testData) LoadUint32(addr hostarch.Addr) (uint32, error) {
	return (*atomicbitops.Uint32)(unsafe.Pointer(&t.data[addr])).Load(), nil
}

func (t testData) GetSharedKey(addr hostarch.Addr, ref bool) (Key, error) {
	if t.sharedKey != nil {
		k := t.sharedKey(addr)
		if k.MappingIdentity != nil {
			if ref {
				k.MappingIdentity.IncRef()
			} else {
				k.MappingIdentity = nil
			}
		}
		return k, nil
	}
	return Key{
		Kind:   t.sharedKind,
		Offset: uint64(addr),
	}, nil
}

func (t testData) FutexWaiterBits() *WaiterBits {
	return t.bits
}

func (t testData) word(addr hostarch.Addr) *atomicbitops.Uint32 {
	return (*atomicbitops.Uint32)(unsafe.Pointer(&t.data[addr]))
}

// waiterBit returns whether the bit of the private bucket of addr is set.
func (t testData) waiterBit(addr hostarch.Addr) bool {
	i := bucketIndexForAddr(addr)
	return t.bits[i/32].Load()&(1<<(i%32)) != 0
}

// checkWaiterBits checks that the waiter bits of exactly the private buckets
// of addrs are set.
func checkWaiterBits(t *testing.T, d testData, addrs ...hostarch.Addr) {
	t.Helper()
	var want [len(WaiterBits{})]uint32
	for _, addr := range addrs {
		i := bucketIndexForAddr(addr)
		want[i/32] |= 1 << (i % 32)
	}
	for i := range want {
		if got := d.bits[i].Load(); got != want[i] {
			t.Errorf("waiter bits word %d: got %#x, want %#x", i, got, want[i])
		}
	}
}

func futexKind(private bool) string {
	if private {
		return "private"
	}
	return "shared"
}

func newPreparedTestWaiter(t *testing.T, m *Manager, ta Target, addr hostarch.Addr, private bool, val uint32, bitmask uint32) *Waiter {
	w := NewWaiter()
	if err := m.WaitPrepare(w, ta, addr, private, val, bitmask); err != nil {
		t.Fatalf("WaitPrepare failed: %v", err)
	}
	return w
}

func TestFutexWake(t *testing.T) {
	for _, private := range []bool{false, true} {
		t.Run(futexKind(private), func(t *testing.T) {
			m := NewManager()
			d := newTestData(sizeofInt32)

			// Start waiting for wakeup.
			w := newPreparedTestWaiter(t, m, d, 0, private, 0, ^uint32(0))
			defer m.WaitComplete(w, d)

			// Perform a wakeup.
			if n, err := m.Wake(d, 0, private, ^uint32(0), 1); err != nil || n != 1 {
				t.Errorf("Wake: got (%d, %v), wanted (1, nil)", n, err)
			}

			// Expect the waiter to have been woken.
			if !w.woken() {
				t.Error("waiter not woken")
			}
		})
	}
}

// A Manager allocates its private buckets once a private futex is waited on:
// a wake that can find no waiters, as an exiting thread's of its
// clear_child_tid, allocates none.
func TestManagerAllocatesPrivateBucketsToWait(t *testing.T) {
	for _, private := range []bool{false, true} {
		t.Run(futexKind(private), func(t *testing.T) {
			m := NewManager().Fork()
			d := newTestData(sizeofInt32)
			// A shared futex in private memory uses the private buckets.
			d.sharedKind = KindSharedPrivate
			if n, err := m.Wake(d, 0, private, ^uint32(0), 1); err != nil || n != 0 {
				t.Fatalf("Wake: got (%d, %v), want (0, nil)", n, err)
			}
			if m.privateBuckets.Load() != nil {
				t.Fatal("a wake allocated the private buckets")
			}
			w := newPreparedTestWaiter(t, m, d, 0, private, 0, ^uint32(0))
			defer m.WaitComplete(w, d)
			if m.privateBuckets.Load() == nil {
				t.Fatal("a wait allocated no private buckets")
			}
			if n, err := m.Wake(d, 0, private, ^uint32(0), 1); err != nil || n != 1 || !w.woken() {
				t.Errorf("Wake: got (%d, %v), woken %t; want (1, nil), true", n, err, w.woken())
			}
		})
	}
}

// Forks of a Manager allocate no private buckets, which are 32 KiB.
func TestManagerForksAllocateNoBuckets(t *testing.T) {
	m := NewManager()
	const forks = 100
	ms := make([]*Manager, 0, forks)
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for i := 0; i < forks; i++ {
		ms = append(ms, m.Fork())
	}
	runtime.ReadMemStats(&after)
	if per := (after.TotalAlloc - before.TotalAlloc) / forks; per >= 1<<10 {
		t.Errorf("a fork of a Manager allocates %d bytes; want less than 1 KiB", per)
	}
	runtime.KeepAlive(ms)
}

func TestFutexWakeBitmask(t *testing.T) {
	for _, private := range []bool{false, true} {
		t.Run(futexKind(private), func(t *testing.T) {
			m := NewManager()
			d := newTestData(sizeofInt32)

			// Start waiting for wakeup.
			w := newPreparedTestWaiter(t, m, d, 0, private, 0, 0x0000ffff)
			defer m.WaitComplete(w, d)

			// Perform a wakeup using the wrong bitmask.
			if n, err := m.Wake(d, 0, private, 0xffff0000, 1); err != nil || n != 0 {
				t.Errorf("Wake with non-matching bitmask: got (%d, %v), wanted (0, nil)", n, err)
			}

			// Expect the waiter to still be waiting.
			if w.woken() {
				t.Error("waiter woken unexpectedly")
			}

			// Perform a wakeup using the right bitmask.
			if n, err := m.Wake(d, 0, private, 0x00000001, 1); err != nil || n != 1 {
				t.Errorf("Wake with matching bitmask: got (%d, %v), wanted (1, nil)", n, err)
			}

			// Expect that the waiter was woken.
			if !w.woken() {
				t.Error("waiter not woken")
			}
		})
	}
}

func TestFutexWakeTwo(t *testing.T) {
	for _, private := range []bool{false, true} {
		t.Run(futexKind(private), func(t *testing.T) {
			m := NewManager()
			d := newTestData(sizeofInt32)

			// Start three waiters waiting for wakeup.
			var ws [3]*Waiter
			for i := range ws {
				ws[i] = newPreparedTestWaiter(t, m, d, 0, private, 0, ^uint32(0))
				defer m.WaitComplete(ws[i], d)
			}

			// Perform two wakeups.
			const wakeups = 2
			if n, err := m.Wake(d, 0, private, ^uint32(0), 2); err != nil || n != wakeups {
				t.Errorf("Wake: got (%d, %v), wanted (%d, nil)", n, err, wakeups)
			}

			// Expect that exactly two waiters were woken.
			// We don't get guarantees about exactly which two,
			// (although we expect them to be w1 and w2).
			awake := 0
			for i := range ws {
				if ws[i].woken() {
					awake++
				}
			}
			if awake != wakeups {
				t.Errorf("got %d woken waiters, wanted %d", awake, wakeups)
			}
		})
	}
}

func TestFutexWakeUnrelated(t *testing.T) {
	for _, private := range []bool{false, true} {
		t.Run(futexKind(private), func(t *testing.T) {
			m := NewManager()
			d := newTestData(2 * sizeofInt32)

			// Start two waiters waiting for wakeup on different addresses.
			w1 := newPreparedTestWaiter(t, m, d, 0*sizeofInt32, private, 0, ^uint32(0))
			defer m.WaitComplete(w1, d)
			w2 := newPreparedTestWaiter(t, m, d, 1*sizeofInt32, private, 0, ^uint32(0))
			defer m.WaitComplete(w2, d)

			// Perform two wakeups on the second address.
			if n, err := m.Wake(d, 1*sizeofInt32, private, ^uint32(0), 2); err != nil || n != 1 {
				t.Errorf("Wake: got (%d, %v), wanted (1, nil)", n, err)
			}

			// Expect that only the second waiter was woken.
			if w1.woken() {
				t.Error("w1 woken unexpectedly")
			}
			if !w2.woken() {
				t.Error("w2 not woken")
			}
		})
	}
}

func TestWakeOpEmpty(t *testing.T) {
	for _, private := range []bool{false, true} {
		t.Run(futexKind(private), func(t *testing.T) {
			m := NewManager()
			d := newTestData(2 * sizeofInt32)

			// Perform wakeups with no waiters.
			if n, err := m.WakeOp(d, 0, sizeofInt32, private, 10, 10, 0); err != nil || n != 0 {
				t.Fatalf("WakeOp: got (%d, %v), wanted (0, nil)", n, err)
			}
		})
	}
}

func TestWakeOpFirstNonEmpty(t *testing.T) {
	for _, private := range []bool{false, true} {
		t.Run(futexKind(private), func(t *testing.T) {
			m := NewManager()
			d := newTestData(8)

			// Add two waiters on address 0.
			w1 := newPreparedTestWaiter(t, m, d, 0, private, 0, ^uint32(0))
			defer m.WaitComplete(w1, d)
			w2 := newPreparedTestWaiter(t, m, d, 0, private, 0, ^uint32(0))
			defer m.WaitComplete(w2, d)

			// Perform 10 wakeups on address 0.
			if n, err := m.WakeOp(d, 0, sizeofInt32, private, 10, 0, 0); err != nil || n != 2 {
				t.Errorf("WakeOp: got (%d, %v), wanted (2, nil)", n, err)
			}

			// Expect that both waiters were woken.
			if !w1.woken() {
				t.Error("w1 not woken")
			}
			if !w2.woken() {
				t.Error("w2 not woken")
			}
		})
	}
}

func TestWakeOpSecondNonEmpty(t *testing.T) {
	for _, private := range []bool{false, true} {
		t.Run(futexKind(private), func(t *testing.T) {
			m := NewManager()
			d := newTestData(8)

			// Add two waiters on address sizeofInt32.
			w1 := newPreparedTestWaiter(t, m, d, sizeofInt32, private, 0, ^uint32(0))
			defer m.WaitComplete(w1, d)
			w2 := newPreparedTestWaiter(t, m, d, sizeofInt32, private, 0, ^uint32(0))
			defer m.WaitComplete(w2, d)

			// Perform 10 wakeups on address sizeofInt32 (contingent on
			// d.Op(0), which should succeed).
			if n, err := m.WakeOp(d, 0, sizeofInt32, private, 0, 10, 0); err != nil || n != 2 {
				t.Errorf("WakeOp: got (%d, %v), wanted (2, nil)", n, err)
			}

			// Expect that both waiters were woken.
			if !w1.woken() {
				t.Error("w1 not woken")
			}
			if !w2.woken() {
				t.Error("w2 not woken")
			}
		})
	}
}

func TestWakeOpSecondNonEmptyFailingOp(t *testing.T) {
	for _, private := range []bool{false, true} {
		t.Run(futexKind(private), func(t *testing.T) {
			m := NewManager()
			d := newTestData(8)

			// Add two waiters on address sizeofInt32.
			w1 := newPreparedTestWaiter(t, m, d, sizeofInt32, private, 0, ^uint32(0))
			defer m.WaitComplete(w1, d)
			w2 := newPreparedTestWaiter(t, m, d, sizeofInt32, private, 0, ^uint32(0))
			defer m.WaitComplete(w2, d)

			// Perform 10 wakeups on address sizeofInt32 (contingent on
			// d.Op(1), which should fail).
			if n, err := m.WakeOp(d, 0, sizeofInt32, private, 0, 10, 1); err != nil || n != 0 {
				t.Errorf("WakeOp: got (%d, %v), wanted (0, nil)", n, err)
			}

			// Expect that neither waiter was woken.
			if w1.woken() {
				t.Error("w1 woken unexpectedly")
			}
			if w2.woken() {
				t.Error("w2 woken unexpectedly")
			}
		})
	}
}

func TestWakeOpAllNonEmpty(t *testing.T) {
	for _, private := range []bool{false, true} {
		t.Run(futexKind(private), func(t *testing.T) {
			m := NewManager()
			d := newTestData(8)

			// Add two waiters on address 0.
			w1 := newPreparedTestWaiter(t, m, d, 0, private, 0, ^uint32(0))
			defer m.WaitComplete(w1, d)
			w2 := newPreparedTestWaiter(t, m, d, 0, private, 0, ^uint32(0))
			defer m.WaitComplete(w2, d)

			// Add two waiters on address sizeofInt32.
			w3 := newPreparedTestWaiter(t, m, d, sizeofInt32, private, 0, ^uint32(0))
			defer m.WaitComplete(w3, d)
			w4 := newPreparedTestWaiter(t, m, d, sizeofInt32, private, 0, ^uint32(0))
			defer m.WaitComplete(w4, d)

			// Perform 10 wakeups on address 0 (unconditionally), and 10
			// wakeups on address sizeofInt32 (contingent on d.Op(0), which
			// should succeed).
			if n, err := m.WakeOp(d, 0, sizeofInt32, private, 10, 10, 0); err != nil || n != 4 {
				t.Errorf("WakeOp: got (%d, %v), wanted (4, nil)", n, err)
			}

			// Expect that all waiters were woken.
			if !w1.woken() {
				t.Error("w1 not woken")
			}
			if !w2.woken() {
				t.Error("w2 not woken")
			}
			if !w3.woken() {
				t.Error("w3 not woken")
			}
			if !w4.woken() {
				t.Error("w4 not woken")
			}
		})
	}
}

func TestWakeOpAllNonEmptyFailingOp(t *testing.T) {
	for _, private := range []bool{false, true} {
		t.Run(futexKind(private), func(t *testing.T) {
			m := NewManager()
			d := newTestData(8)

			// Add two waiters on address 0.
			w1 := newPreparedTestWaiter(t, m, d, 0, private, 0, ^uint32(0))
			defer m.WaitComplete(w1, d)
			w2 := newPreparedTestWaiter(t, m, d, 0, private, 0, ^uint32(0))
			defer m.WaitComplete(w2, d)

			// Add two waiters on address sizeofInt32.
			w3 := newPreparedTestWaiter(t, m, d, sizeofInt32, private, 0, ^uint32(0))
			defer m.WaitComplete(w3, d)
			w4 := newPreparedTestWaiter(t, m, d, sizeofInt32, private, 0, ^uint32(0))
			defer m.WaitComplete(w4, d)

			// Perform 10 wakeups on address 0 (unconditionally), and 10
			// wakeups on address sizeofInt32 (contingent on d.Op(1), which
			// should fail).
			if n, err := m.WakeOp(d, 0, sizeofInt32, private, 10, 10, 1); err != nil || n != 2 {
				t.Errorf("WakeOp: got (%d, %v), wanted (2, nil)", n, err)
			}

			// Expect that only the first two waiters were woken.
			if !w1.woken() {
				t.Error("w1 not woken")
			}
			if !w2.woken() {
				t.Error("w2 not woken")
			}
			if w3.woken() {
				t.Error("w3 woken unexpectedly")
			}
			if w4.woken() {
				t.Error("w4 woken unexpectedly")
			}
		})
	}
}

func TestWakeOpSameAddress(t *testing.T) {
	for _, private := range []bool{false, true} {
		t.Run(futexKind(private), func(t *testing.T) {
			m := NewManager()
			d := newTestData(8)

			// Add four waiters on address 0.
			var ws [4]*Waiter
			for i := range ws {
				ws[i] = newPreparedTestWaiter(t, m, d, 0, private, 0, ^uint32(0))
				defer m.WaitComplete(ws[i], d)
			}

			// Perform 1 wakeup on address 0 (unconditionally), and 1 wakeup
			// on address 0 (contingent on d.Op(0), which should succeed).
			const wakeups = 2
			if n, err := m.WakeOp(d, 0, 0, private, 1, 1, 0); err != nil || n != wakeups {
				t.Errorf("WakeOp: got (%d, %v), wanted (%d, nil)", n, err, wakeups)
			}

			// Expect that exactly two waiters were woken.
			awake := 0
			for i := range ws {
				if ws[i].woken() {
					awake++
				}
			}
			if awake != wakeups {
				t.Errorf("got %d woken waiters, wanted %d", awake, wakeups)
			}
		})
	}
}

func TestWakeOpSameAddressFailingOp(t *testing.T) {
	for _, private := range []bool{false, true} {
		t.Run(futexKind(private), func(t *testing.T) {
			m := NewManager()
			d := newTestData(8)

			// Add four waiters on address 0.
			var ws [4]*Waiter
			for i := range ws {
				ws[i] = newPreparedTestWaiter(t, m, d, 0, private, 0, ^uint32(0))
				defer m.WaitComplete(ws[i], d)
			}

			// Perform 1 wakeup on address 0 (unconditionally), and 1 wakeup
			// on address 0 (contingent on d.Op(1), which should fail).
			const wakeups = 1
			if n, err := m.WakeOp(d, 0, 0, private, 1, 1, 1); err != nil || n != wakeups {
				t.Errorf("WakeOp: got (%d, %v), wanted (%d, nil)", n, err, wakeups)
			}

			// Expect that exactly one waiter was woken.
			awake := 0
			for i := range ws {
				if ws[i].woken() {
					awake++
				}
			}
			if awake != wakeups {
				t.Errorf("got %d woken waiters, wanted %d", awake, wakeups)
			}
		})
	}
}

const (
	testMutexSize            = sizeofInt32
	testMutexLocked   uint32 = 1
	testMutexUnlocked uint32 = 0
)

// testMutex ties together a testData slice, an address, and a
// futex manager in order to implement the sync.Locker interface.
// Beyond being used as a Locker, this is a simple mechanism for
// changing the underlying values for simpler tests.
type testMutex struct {
	a hostarch.Addr
	d testData
	m *Manager
}

func newTestMutex(addr hostarch.Addr, d testData, m *Manager) *testMutex {
	return &testMutex{a: addr, d: d, m: m}
}

// Lock acquires the testMutex.
// This may wait for it to be available via the futex manager.
func (t *testMutex) Lock() {
	for {
		// Attempt to grab the lock.
		if (*atomicbitops.Uint32)(unsafe.Pointer(&t.d.data[t.a])).CompareAndSwap(
			testMutexUnlocked,
			testMutexLocked) {
			// Lock held.
			return
		}

		// Wait for it to be "not locked".
		w := NewWaiter()
		err := t.m.WaitPrepare(w, t.d, t.a, true, testMutexLocked, ^uint32(0))
		if linuxerr.Equals(linuxerr.EAGAIN, err) {
			continue
		}
		if err != nil {
			// Should never happen.
			panic("WaitPrepare returned unexpected error: " + err.Error())
		}
		<-w.C
		t.m.WaitComplete(w, t.d)
	}
}

// Unlock releases the testMutex.
// This will notify any waiters via the futex manager.
func (t *testMutex) Unlock() {
	// Unlock.
	(*atomicbitops.Uint32)(unsafe.Pointer(&t.d.data[t.a])).Store(testMutexUnlocked)

	// Notify all waiters.
	t.m.Wake(t.d, t.a, true, ^uint32(0), math.MaxInt32)
}

// This function was shamelessly stolen from mutex_test.go.
func HammerMutex(l sync.Locker, loops int, cdone chan bool) {
	for i := 0; i < loops; i++ {
		l.Lock()
		runtime.Gosched()
		l.Unlock()
	}
	cdone <- true
}

func TestMutexStress(t *testing.T) {
	m := NewManager()
	d := newTestData(testMutexSize)
	tm := newTestMutex(0*testMutexSize, d, m)
	c := make(chan bool)

	for i := 0; i < 10; i++ {
		go HammerMutex(tm, 1000, c)
	}

	for i := 0; i < 10; i++ {
		<-c
	}
}

func TestWaiterBits(t *testing.T) {
	m := NewManager()
	d := newTestData(2 * hostarch.PageSize)
	// a and b hash to different buckets; c to a's.
	a, b, c := hostarch.Addr(0), hostarch.Addr(8), hostarch.Addr(0x1ffc)
	if bucketIndexForAddr(a) == bucketIndexForAddr(b) || bucketIndexForAddr(a) != bucketIndexForAddr(c) {
		t.Fatalf("unexpected buckets: a %d, b %d, c %d", bucketIndexForAddr(a), bucketIndexForAddr(b), bucketIndexForAddr(c))
	}

	// A waiter whose check fails is uncounted.
	d.word(a).Store(1)
	if err := m.WaitPrepare(NewWaiter(), d, a, true, 0, ^uint32(0)); !linuxerr.Equals(linuxerr.EAGAIN, err) {
		t.Fatalf("WaitPrepare: got %v, want EAGAIN", err)
	}
	checkWaiterBits(t, d)
	d.word(a).Store(0)

	// The bit stays set until the bucket's last private waiter leaves, woken
	// or not.
	w1 := newPreparedTestWaiter(t, m, d, a, true, 0, ^uint32(0))
	w2 := newPreparedTestWaiter(t, m, d, c, true, 0, ^uint32(0))
	checkWaiterBits(t, d, a)
	if n, err := m.Wake(d, a, true, ^uint32(0), 1); err != nil || n != 1 {
		t.Fatalf("Wake: got (%d, %v), want (1, nil)", n, err)
	}
	m.WaitComplete(w1, d)
	checkWaiterBits(t, d, c)
	m.WaitComplete(w2, d)
	checkWaiterBits(t, d)

	// Shared waiters, of private memory or not, are not counted.
	for _, kind := range []KeyKind{KindSharedPrivate, KindSharedMappable} {
		ds := d
		ds.sharedKind = kind
		w := newPreparedTestWaiter(t, m, ds, a, false, 0, ^uint32(0))
		checkWaiterBits(t, d)
		if n, err := m.Wake(ds, a, false, ^uint32(0), 1); err != nil || n != 1 {
			t.Fatalf("Wake: got (%d, %v), want (1, nil)", n, err)
		}
		m.WaitComplete(w, ds)
	}

	// A requeued waiter moves its bit.
	w1 = newPreparedTestWaiter(t, m, d, a, true, 0, ^uint32(0))
	if n, err := m.RequeueCmp(d, a, b, true, 0, 0, 1); err != nil || n != 0 {
		t.Fatalf("RequeueCmp: got (%d, %v), want (0, nil)", n, err)
	}
	checkWaiterBits(t, d, b)
	// Requeued in its own bucket, it keeps its bit.
	if n, err := m.Requeue(d, b, b, true, 0, 1); err != nil || n != 0 {
		t.Fatalf("Requeue: got (%d, %v), want (0, nil)", n, err)
	}
	checkWaiterBits(t, d, b)
	if n, err := m.WakeOp(d, b, a, true, 1, 0, 0); err != nil || n != 1 {
		t.Fatalf("WakeOp: got (%d, %v), want (1, nil)", n, err)
	}
	m.WaitComplete(w1, d)
	checkWaiterBits(t, d)

	// A priority-inheritance waiter is counted too.
	const owner, tid = 5, 7
	d.word(a).Store(owner)
	w1 = NewWaiter()
	if locked, err := m.LockPI(w1, d, a, tid, true, false); err != nil || locked {
		t.Fatalf("LockPI: got (%t, %v), want (false, nil)", locked, err)
	}
	checkWaiterBits(t, d, a)
	if err := m.UnlockPI(d, a, owner, true); err != nil {
		t.Fatalf("UnlockPI: %v", err)
	}
	if !w1.woken() {
		t.Errorf("PI waiter not woken")
	}
	m.WaitComplete(w1, d)
	checkWaiterBits(t, d)
}

// TestWaiterBitsWakeStress hands a token back and forth between two threads
// through a private futex each. Each wakes the other as an application thread
// that completes private FUTEX_WAKEs without the Sentry does: only when the
// bit of the futex's bucket is set after its store of the futex's value. A
// lost wakeup stops a thread.
func TestWaiterBitsWakeStress(t *testing.T) {
	m := NewManager()
	d := newTestData(2 * sizeofInt32)
	const rounds = 50000
	// wake makes the futex at addr hold v and wakes its waiter, if any.
	wake := func(addr hostarch.Addr, v uint32) {
		d.word(addr).Store(v)
		if d.waiterBit(addr) {
			m.Wake(d, addr, true, ^uint32(0), 1)
		}
	}
	// wait waits until the futex at addr holds v.
	wait := func(addr hostarch.Addr, v uint32) error {
		for {
			cur := d.word(addr).Load()
			if cur == v {
				return nil
			}
			w := NewWaiter()
			if err := m.WaitPrepare(w, d, addr, true, cur, ^uint32(0)); err != nil {
				continue
			}
			select {
			case <-w.C:
			case <-time.After(10 * time.Second):
				m.WaitComplete(w, d)
				return fmt.Errorf("lost wakeup: futex %#x holds %d, want %d", addr, d.word(addr).Load(), v)
			}
			m.WaitComplete(w, d)
		}
	}
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		mine, theirs := hostarch.Addr(i*sizeofInt32), hostarch.Addr((1-i)*sizeofInt32)
		go func() {
			for r := uint32(1); r <= rounds; r++ {
				if i == 1 {
					if err := wait(mine, r); err != nil {
						errs <- err
						return
					}
				}
				wake(theirs, r)
				if i == 0 {
					if err := wait(mine, r); err != nil {
						errs <- err
						return
					}
				}
			}
			errs <- nil
		}()
	}
	for i := 0; i < 2; i++ {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	checkWaiterBits(t, d)
}

// testMappable is a memmap.Mappable for keys: its methods are not called.
type testMappable struct {
	memmap.Mappable
	id int
}

// sharedKeyOf returns a testData whose shared keys are of mappable m, at
// offset off whatever the address.
func (t testData) sharedKeyOf(m memmap.Mappable, off uint64) testData {
	t.sharedKey = func(hostarch.Addr) Key {
		return Key{Kind: KindSharedMappable, Mappable: m, Offset: off}
	}
	return t
}

// The futexes of shared mappings spread over the shared buckets by object and
// by offset, and keys that match share a bucket.
func TestSharedBucketIndex(t *testing.T) {
	key := func(m memmap.Mappable, off uint64) *Key {
		return &Key{Kind: KindSharedMappable, Mappable: m, Offset: off}
	}
	buckets := func(keys []*Key) int {
		seen := make(map[uintptr]bool)
		for _, k := range keys {
			seen[sharedBucketIndex(k)] = true
		}
		return len(seen)
	}

	obj := &testMappable{id: 1}
	var words []*Key
	for off := uint64(0); off < 256*sizeofInt32; off += sizeofInt32 {
		words = append(words, key(obj, off))
	}
	if n := buckets(words); n != len(words) {
		t.Errorf("%d words of one object take %d buckets; want %d", len(words), n, len(words))
	}

	var objs []*Key
	for i := 0; i < 256; i++ {
		objs = append(objs, key(&testMappable{id: i}, 0))
	}
	if n := buckets(objs); n < len(objs)/2 {
		t.Errorf("the first words of %d objects take %d buckets; want at least %d", len(objs), n, len(objs)/2)
	}

	// Objects that are not pointers match if they are equal.
	a, b := key(testMappable{id: 2}, 8), key(testMappable{id: 2}, 8)
	if !a.matches(b) {
		t.Fatalf("keys of equal objects do not match")
	}
	if ia, ib := sharedBucketIndex(a), sharedBucketIndex(b); ia != ib {
		t.Errorf("keys of equal objects take buckets %d and %d", ia, ib)
	}
}

// A futex of a shared mapping is woken by a wake on its object and offset from
// any Manager, and by no other.
func TestSharedFutexWake(t *testing.T) {
	obj, other := &testMappable{id: 1}, &testMappable{id: 2}
	d := newTestData(sizeofInt32)
	m := NewManager()
	for _, c := range []struct {
		name  string
		waker *Manager
	}{
		{"same", m},
		{"fork", m.Fork()},
		{"unrelated", NewManager()},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newPreparedTestWaiter(t, m, d.sharedKeyOf(obj, 8), 0, false, 0, ^uint32(0))
			defer m.WaitComplete(w, d)
			for _, o := range []testData{
				d.sharedKeyOf(other, 8),
				d.sharedKeyOf(obj, 12),
				d.sharedKeyOf(testMappable{id: 1}, 8),
			} {
				if n, err := c.waker.Wake(o, 0, false, ^uint32(0), 1); err != nil || n != 0 || w.woken() {
					t.Errorf("Wake of another futex: got (%d, %v), woken %t; want (0, nil), false", n, err, w.woken())
				}
			}
			if n, err := c.waker.Wake(d.sharedKeyOf(obj, 8), 0, false, ^uint32(0), 1); err != nil || n != 1 || !w.woken() {
				t.Errorf("Wake: got (%d, %v), woken %t; want (1, nil), true", n, err, w.woken())
			}
		})
	}

	// Objects that are not pointers are the same object if they are equal.
	w := newPreparedTestWaiter(t, m, d.sharedKeyOf(testMappable{id: 3}, 16), 0, false, 0, ^uint32(0))
	defer m.WaitComplete(w, d)
	if n, err := m.Fork().Wake(d.sharedKeyOf(testMappable{id: 3}, 16), 0, false, ^uint32(0), 1); err != nil || n != 1 || !w.woken() {
		t.Errorf("Wake by an equal object: got (%d, %v), woken %t; want (1, nil), true", n, err, w.woken())
	}
}

// testIdentity is a memmap.MappingIdentity that counts its references and the
// references taken on it: its other methods are not called.
type testIdentity struct {
	memmap.MappingIdentity
	refs  atomicbitops.Int64
	taken atomicbitops.Int64
}

// IncRef implements memmap.MappingIdentity.IncRef.
func (i *testIdentity) IncRef() {
	i.refs.Add(1)
	i.taken.Add(1)
}

// DecRef implements memmap.MappingIdentity.DecRef.
func (i *testIdentity) DecRef(context.Context) {
	if i.refs.Add(-1) < 0 {
		panic("testIdentity's references dropped below zero")
	}
}

// A waiter's key holds a reference on its shared mapping's identity until the
// waiter completes or is requeued, when the key it takes holds one on its new
// futex's. The keys of wakes, which only find waiters, take none: on a futex
// that many processes share, they would contend on the count.
func TestSharedFutexReferences(t *testing.T) {
	obj := &testMappable{id: 1}
	ids := []*testIdentity{{}, {}}
	d := newTestData(2 * sizeofInt32)
	d.sharedKey = func(addr hostarch.Addr) Key {
		return Key{
			Kind:            KindSharedMappable,
			Mappable:        obj,
			MappingIdentity: ids[addr/sizeofInt32],
			Offset:          uint64(addr),
		}
	}
	addrs := []hostarch.Addr{0, sizeofInt32}
	m := NewManager()
	// check checks the references that addrs' identities hold and that
	// were taken on them.
	check := func(when string, refs, taken []int64) {
		t.Helper()
		for i, id := range ids {
			if r, k := id.refs.Load(), id.taken.Load(); r != refs[i] || k != taken[i] {
				t.Errorf("%s: futex %#x's identity holds %d references, %d taken; want %d, %d taken", when, addrs[i], r, k, refs[i], taken[i])
			}
		}
	}
	a, b := addrs[0], addrs[1]

	w := newPreparedTestWaiter(t, m, d, a, false, 0, ^uint32(0))
	check("waiting on a", []int64{1, 0}, []int64{1, 0})
	if n, err := m.Wake(d, b, false, ^uint32(0), 1); err != nil || n != 0 {
		t.Errorf("Wake(b): got (%d, %v), want (0, nil)", n, err)
	}
	setZero := encodeWakeOp(linux.FUTEX_OP_SET, 0, linux.FUTEX_OP_CMP_EQ, 0)
	if n, err := m.WakeOp(d, b, b, false, 1, 1, setZero); err != nil || n != 0 {
		t.Errorf("WakeOp(b, b): got (%d, %v), want (0, nil)", n, err)
	}
	check("woken on b", []int64{1, 0}, []int64{1, 0})
	if n, err := m.Requeue(d, a, b, false, 0, 1); err != nil || n != 0 {
		t.Errorf("Requeue(a, b): got (%d, %v), want (0, nil)", n, err)
	}
	// The waiter's key on b is a copy of the one Requeue took.
	check("requeued to b", []int64{0, 1}, []int64{1, 2})
	if n, err := m.WakeOp(d, a, b, false, 1, 1, setZero); err != nil || n != 1 || !w.woken() {
		t.Errorf("WakeOp(a, b): got (%d, %v), woken %t; want (1, nil), true", n, err, w.woken())
	}
	check("woken", []int64{0, 1}, []int64{1, 2})
	m.WaitComplete(w, d)
	check("complete", []int64{0, 0}, []int64{1, 2})

	// A priority-inheritance futex's: tid 1 owns a.
	d.word(a).Store(1)
	w = NewWaiter()
	if locked, err := m.LockPI(w, d, a, 2, false, false); err != nil || locked {
		t.Fatalf("LockPI(a) by tid 2: got (%t, %v), want (false, nil)", locked, err)
	}
	check("waiting for a", []int64{1, 0}, []int64{2, 2})
	if err := m.UnlockPI(d, a, 1, false); err != nil || !w.woken() {
		t.Errorf("UnlockPI(a) by tid 1: got %v, woken %t; want nil, true", err, w.woken())
	}
	if v := d.word(a).Load(); v != 2 {
		t.Errorf("a after UnlockPI: got %#x, want 2", v)
	}
	check("unlocked", []int64{1, 0}, []int64{2, 2})
	m.WaitComplete(w, d)
	check("owned", []int64{0, 0}, []int64{2, 2})
}

// Waiters requeued and woken back and forth between futexes of different
// buckets, private and shared, by many goroutines at once, take the buckets
// in one order: in any other, two would deadlock.
func TestFutexRequeueAcrossBuckets(t *testing.T) {
	m := NewManager()
	obj := &testMappable{id: 1}
	d := newTestData(2 * hostarch.PageSize)
	// The futexes from sharedBase on are words of a shared mapping, those
	// below of private memory.
	const sharedBase = hostarch.PageSize
	d.sharedKey = func(addr hostarch.Addr) Key {
		if addr >= sharedBase {
			return Key{Kind: KindSharedMappable, Mappable: obj, Offset: uint64(addr - sharedBase)}
		}
		return Key{Kind: KindSharedPrivate, Offset: uint64(addr)}
	}
	s0, s1 := hostarch.Addr(sharedBase), hostarch.Addr(sharedBase+sizeofInt32)
	k0, k1 := d.sharedKey(s0), d.sharedKey(s1)
	if sharedBucketIndex(&k0) == sharedBucketIndex(&k1) {
		t.Fatalf("two words of a shared mapping share a bucket")
	}
	// Each private futex's bucket has the index of a shared one's.
	p0 := hostarch.Addr(sizeofInt32 * sharedBucketIndex(&k0))
	p1 := hostarch.Addr(sizeofInt32 * sharedBucketIndex(&k1))
	addrs := []hostarch.Addr{s0, s1, p0, p1}
	setZero := encodeWakeOp(linux.FUTEX_OP_SET, 0, linux.FUTEX_OP_CMP_EQ, 0)

	stop := make(chan struct{})
	var wg sync.WaitGroup
	for _, a := range addrs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				w := NewWaiter()
				if err := m.WaitPrepare(w, d, a, false, 0, ^uint32(0)); err != nil {
					continue
				}
				select {
				case <-w.C:
				case <-time.After(time.Millisecond):
				}
				m.WaitComplete(w, d)
			}
		}()
		for _, b := range addrs {
			if a == b {
				continue
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					select {
					case <-stop:
						return
					default:
					}
					m.Requeue(d, a, b, false, 0, 1)
					m.WakeOp(d, a, b, false, 1, 1, setZero)
				}
			}()
		}
	}
	time.Sleep(time.Second)
	close(stop)
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatalf("futex operations deadlocked")
	}
	for _, a := range addrs {
		k := d.sharedKey(a)
		b := m.lockBucket(&k)
		empty := b.waiters.Empty()
		b.mu.Unlock()
		if !empty {
			t.Errorf("futex %#x's bucket has waiters left", a)
		}
	}
}
