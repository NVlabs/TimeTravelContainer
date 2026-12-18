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
	"sync/atomic"
	"unsafe"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/hostsyscall"
	"gvisor.dev/gvisor/pkg/sentry/platform/systrap/sysmsg"
)

// wakeStubThread wakes the stub thread of msg, which the caller claimed (see
// contextQueue.claimSleeper), from its sleep for a context: it increments the
// thread's wake_seq, and wakes the thread's futex wait on it.
func wakeStubThread(msg *sysmsg.Msg) {
	atomic.AddUint32(&msg.WakeSeq, 1)
	hostsyscall.RawSyscall(unix.SYS_FUTEX,
		uintptr(unsafe.Pointer(&msg.WakeSeq)),
		linux.FUTEX_WAKE, 1)
}
