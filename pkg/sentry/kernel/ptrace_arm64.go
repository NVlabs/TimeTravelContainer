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

//go:build arm64
// +build arm64

package kernel

import (
	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/hostarch"
)

// ptraceArch implements arch-specific ptrace commands.
func (t *Task) ptraceArch(target *Task, req int64, addr, data hostarch.Addr) error {
	return linuxerr.EIO
}

func (t *Task) ptracePrepareGuestGS(target *Task, data hostarch.Addr, length int) error {
	return nil
}

// ptraceRegsWritten is called after t's tracer wrote t's general registers,
// with t in a frozen ptrace-stop. Linux on arm64 decides whether to restart an
// interrupted system call before a signal stops the task, and drops the
// restart if the tracer moved the PC (arch/arm64/kernel/signal.c
// do_signal()); the Sentry decides from the registers that the system call
// returned, as before the stop.
func (t *Task) ptraceRegsWritten() {}

// syscallExitStepInfo returns the signal that reports a single step that made
// a system call as the system call returns, as Linux's generic
// user_single_step_report() (include/linux/ptrace.h), which arm64 uses, sends
// it: a SIGTRAP of code SI_USER from no process.
func (t *Task) syscallExitStepInfo() *linux.SignalInfo {
	return &linux.SignalInfo{
		Signo: int32(linux.SIGTRAP),
		Code:  linux.SI_USER,
	}
}
