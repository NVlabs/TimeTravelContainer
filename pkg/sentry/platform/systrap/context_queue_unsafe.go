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

package systrap

import (
	"unsafe"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/hostsyscall"
)

func (q *contextQueue) wakeupSysmsgThread() {
	hostsyscall.RawSyscall(unix.SYS_FUTEX,
		uintptr(unsafe.Pointer(&q.numThreadsToWakeup)),
		linux.FUTEX_WAKE, 1)
}

// wakeupSysmsgThreadOf wakes a sysmsg thread that sleeps with a futex bitset
// that has a bit of bitset (see sysmsg.WakeBitset), and returns how many it
// woke.
func (q *contextQueue) wakeupSysmsgThreadOf(bitset uint32) uintptr {
	n, errno := hostsyscall.RawSyscall6(unix.SYS_FUTEX,
		uintptr(unsafe.Pointer(&q.numThreadsToWakeup)),
		linux.FUTEX_WAKE_BITSET, 1, 0, 0, uintptr(bitset))
	if errno != 0 {
		return 0
	}
	return n
}
