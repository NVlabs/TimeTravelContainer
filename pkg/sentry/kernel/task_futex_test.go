// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package kernel

import (
	"testing"

	"gvisor.dev/gvisor/pkg/abi"
	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/sentry/arch"
)

func TestMayWakeUnwaitedFutexes(t *testing.T) {
	const readNo, futexNo = 0, 202
	s := &SyscallTable{
		OS:          abi.Linux,
		Arch:        arch.AMD64,
		AuditNumber: linux.AUDIT_ARCH_X86_64,
		Table:       map[uintptr]Syscall{readNo: {Name: "read"}, futexNo: {Name: "futex"}},
	}
	s.Init()
	task := &Task{image: TaskImage{st: s}}
	if !task.MayWakeUnwaitedFutexes() {
		t.Fatalf("MayWakeUnwaitedFutexes() = false for a task without seccomp filters, tracer, or traced system calls")
	}

	s.FeatureEnable.Enable(StraceEnableLog, map[uintptr]bool{readNo: true}, true)
	if !task.MayWakeUnwaitedFutexes() {
		t.Errorf("MayWakeUnwaitedFutexes() = false with only read(2) and missing system calls traced")
	}
	s.FeatureEnable.Enable(StraceEnableLog, nil, false)
	for _, bit := range []uint32{StraceEnableLog, StraceEnableEvent, ExternalBeforeEnable, ExternalAfterEnable, SecCheckEnter, SecCheckExit, SecCheckRawEnter, SecCheckRawExit} {
		s.FeatureEnable.Enable(bit, map[uintptr]bool{futexNo: true}, false)
		if task.MayWakeUnwaitedFutexes() {
			t.Errorf("MayWakeUnwaitedFutexes() = true with futex(2) traced by flag %#x", bit)
		}
		s.FeatureEnable.Enable(bit, nil, false)
	}

	task.ptraceTracer.Store(&Task{})
	if task.MayWakeUnwaitedFutexes() {
		t.Errorf("MayWakeUnwaitedFutexes() = true for a traced task")
	}
	task.ptraceTracer.Store(nil)

	// Seccomp filters let the task if they allow futex(2) whatever its
	// arguments, as their cache tells.
	for _, tc := range []struct {
		name        string
		auditNumber uint32
		action      linux.BPFAction
		want        bool
	}{
		{"allowed", linux.AUDIT_ARCH_X86_64, linux.SECCOMP_RET_ALLOW, true},
		{"allowed for another architecture", linux.AUDIT_ARCH_AARCH64, linux.SECCOMP_RET_ALLOW, false},
		{"depending on arguments", linux.AUDIT_ARCH_X86_64, uncacheableBPFAction, false},
		{"logged", linux.AUDIT_ARCH_X86_64, linux.SECCOMP_RET_LOG, false},
		{"failed", linux.AUDIT_ARCH_X86_64, linux.SECCOMP_RET_ERRNO | 1, false},
		{"trapped", linux.AUDIT_ARCH_X86_64, linux.SECCOMP_RET_TRAP, false},
	} {
		ts := &taskSeccomp{cacheAuditNumber: tc.auditNumber}
		for i := range ts.cache {
			ts.cache[i] = linux.SECCOMP_RET_ALLOW
		}
		ts.cache[futexNo] = tc.action
		task.seccomp.Store(ts)
		if got := task.MayWakeUnwaitedFutexes(); got != tc.want {
			t.Errorf("MayWakeUnwaitedFutexes() = %t with futex(2) %s by seccomp filters, want %t", got, tc.name, tc.want)
		}
	}
	task.seccomp.Store(nil)

	noFutex := &SyscallTable{
		OS:    abi.Linux,
		Arch:  arch.AMD64,
		Table: map[uintptr]Syscall{readNo: {Name: "read"}},
	}
	noFutex.Init()
	if (&Task{image: TaskImage{st: noFutex}}).MayWakeUnwaitedFutexes() {
		t.Errorf("MayWakeUnwaitedFutexes() = true for a system call table without futex(2)")
	}
}
