// Copyright 2026 The gVisor Authors.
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

package systrap

import (
	"sync/atomic"
	"testing"
	"unsafe"

	"gvisor.dev/gvisor/pkg/hostarch"
)

// TestContextQueueLayout ensures layout consistency of contextQueue.
func TestContextQueueLayout(t *testing.T) {
	var q contextQueue
	const line = uintptr(hostarch.CacheLineSize)
	for _, tc := range []struct {
		field string
		got   uintptr
		want  uintptr
	}{
		{"end", unsafe.Offsetof(q.end), 0 * line},
		{"start", unsafe.Offsetof(q.start), 1 * line},
		{"fastPathDisabled", unsafe.Offsetof(q.fastPathDisabled), 2 * line},
		{"numAwakeContexts", unsafe.Offsetof(q.numAwakeContexts), 2*line + 4},
		{"numActiveThreads", unsafe.Offsetof(q.numActiveThreads), 3 * line},
		{"numStubSleepers", unsafe.Offsetof(q.numStubSleepers), 3*line + 4},
		{"numThreadsToWakeup", unsafe.Offsetof(q.numThreadsToWakeup), 4 * line},
		{"numActiveContexts", unsafe.Offsetof(q.numActiveContexts), 5 * line},
		{"usedFastPath", unsafe.Offsetof(q.usedFastPath), 5*line + 4},
		{"ringbuffer", unsafe.Offsetof(q.ringbuffer), 6 * line},
		{"futexWaiters", unsafe.Offsetof(q.futexWaiters), 6*line + uintptr(maxContextQueueEntries)*8},
		{"recentSleeperIdx", unsafe.Offsetof(q.recentSleeperIdx), 6*line + uintptr(maxContextQueueEntries)*8 + futexWaiterWords*4},
		{"recentSleepers", unsafe.Offsetof(q.recentSleepers), 6*line + uintptr(maxContextQueueEntries)*8 + futexWaiterWords*4 + 4},
		{"sleepers", unsafe.Offsetof(q.sleepers), 6*line + uintptr(maxContextQueueEntries)*8 + futexWaiterWords*4 + 4 + recentSleeperSlots*4},
		{"cpuidCount", unsafe.Offsetof(q.cpuidCount), 6*line + uintptr(maxContextQueueEntries)*8 + futexWaiterWords*4 + 4 + recentSleeperSlots*4 + maxStubSleepers/8},
		{"cpuid", unsafe.Offsetof(q.cpuid), 6*line + uintptr(maxContextQueueEntries)*8 + futexWaiterWords*4 + 4 + recentSleeperSlots*4 + maxStubSleepers/8 + 4},
	} {
		if tc.got != tc.want {
			t.Errorf("unsafe.Offsetof(contextQueue.%s) = %d, want %d", tc.field, tc.got, tc.want)
		}
	}
	// The size is rounded up to the alignment of the ring buffer's words.
	if got, want := unsafe.Sizeof(q), (6*line+uintptr(maxContextQueueEntries)*8+futexWaiterWords*4+4+recentSleeperSlots*4+maxStubSleepers/8+4+stubCPUIDEntries*7*4+7)&^7; got != want {
		t.Errorf("unsafe.Sizeof(contextQueue{}) = %d, want %d", got, want)
	}
	// Go's sync/atomic requires 64-bit words to be 8-byte aligned.
	if off := unsafe.Offsetof(q.ringbuffer); off%8 != 0 {
		t.Errorf("ringbuffer offset %d is not 8-byte aligned", off)
	}
}

// TestTakeUsedFastPath checks that the Sentry takes the word in which stub
// threads say they took the fast path once a recording period: it records
// that they did and zeroes the word, and leaves the word, unwritten, for the
// rest of the period.
func TestTakeUsedFastPath(t *testing.T) {
	saved := fastpath.usedStubFastPath.Load()
	t.Cleanup(func() { fastpath.usedStubFastPath.Store(saved) })
	var q contextQueue

	fastpath.usedStubFastPath.Store(false)
	q.takeUsedFastPath()
	if fastpath.usedStubFastPath.Load() {
		t.Errorf("recorded that stub threads took the fast path with their word zero")
	}

	atomic.StoreUint32(&q.usedFastPath, 1)
	q.takeUsedFastPath()
	if got := atomic.LoadUint32(&q.usedFastPath); got != 0 {
		t.Errorf("the word is %d after the period's first take; want 0", got)
	}

	// The fast path monitor resets the record at the end of each recording
	// period, which may fall just before the take: the take then starts a
	// period of its own.
	untouched := false
	for try := 0; try < 3 && !untouched; try++ {
		fastpath.usedStubFastPath.Store(true)
		atomic.StoreUint32(&q.usedFastPath, 1)
		q.takeUsedFastPath()
		untouched = atomic.LoadUint32(&q.usedFastPath) == 1
	}
	if !untouched {
		t.Errorf("a take zeroed the word in a period that recorded the fast path already, three tries in three; want it untouched")
	}
}
