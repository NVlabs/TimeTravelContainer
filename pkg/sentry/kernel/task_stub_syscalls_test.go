// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package kernel

import (
	"testing"

	"gvisor.dev/gvisor/pkg/abi"
	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/cputopology"
	"gvisor.dev/gvisor/pkg/sentry/arch"
	"gvisor.dev/gvisor/pkg/sentry/platform"
)

// cpuNumbersPlatform is a Platform whose HasCPUNumbers is cpuNumbers.
type cpuNumbersPlatform struct {
	platform.Platform
	cpuNumbers bool
}

func (p cpuNumbersPlatform) HasCPUNumbers() bool {
	return p.cpuNumbers
}

func TestStubSyscalls(t *testing.T) {
	const readNo, futexNo, getcpuNo, nanosleepNo, clockNanosleepNo, getrandomNo, schedYieldNo = 0, 202, 309, 35, 230, 318, 24
	s := &SyscallTable{
		OS:          abi.Linux,
		Arch:        arch.AMD64,
		AuditNumber: linux.AUDIT_ARCH_X86_64,
		Table: map[uintptr]Syscall{
			readNo:           {Name: "read"},
			futexNo:          {Name: "futex"},
			getcpuNo:         {Name: "getcpu"},
			nanosleepNo:      {Name: "nanosleep"},
			clockNanosleepNo: {Name: "clock_nanosleep"},
			getrandomNo:      {Name: "getrandom"},
			schedYieldNo:     {Name: "sched_yield"},
		},
	}
	s.Init()
	k := &Kernel{Platform: cpuNumbersPlatform{}}
	task := &Task{k: k, image: TaskImage{st: s}}
	task.cpu.Store(3)
	all := platform.StubSyscalls{FutexWake: true, Getcpu: true, CPU: 3, Nanosleep: true, ClockNanosleep: true, Getrandom: true, SchedYield: true}
	// without returns all but what the system call sysno lets the thread
	// complete.
	without := func(sysno uintptr) platform.StubSyscalls {
		ss := all
		switch sysno {
		case futexNo:
			ss.FutexWake = false
		case getcpuNo:
			ss.Getcpu, ss.CPU = false, 0
		case nanosleepNo:
			ss.Nanosleep = false
		case clockNanosleepNo:
			ss.ClockNanosleep = false
		case getrandomNo:
			ss.Getrandom = false
		case schedYieldNo:
			ss.SchedYield = false
		}
		return ss
	}
	if got := task.StubSyscalls(); got != all {
		t.Fatalf("StubSyscalls() = %+v for a task without seccomp filters, tracer, or traced system calls, want %+v", got, all)
	}

	s.FeatureEnable.Enable(StraceEnableLog, map[uintptr]bool{readNo: true}, true)
	if got := task.StubSyscalls(); got != all {
		t.Errorf("StubSyscalls() = %+v with only read(2) and missing system calls traced, want %+v", got, all)
	}
	s.FeatureEnable.Enable(StraceEnableLog, nil, false)
	for _, bit := range []uint32{StraceEnableLog, StraceEnableEvent, ExternalBeforeEnable, ExternalAfterEnable, SecCheckEnter, SecCheckExit, SecCheckRawEnter, SecCheckRawExit} {
		for _, sysno := range []uintptr{futexNo, getcpuNo, nanosleepNo, clockNanosleepNo, getrandomNo, schedYieldNo} {
			s.FeatureEnable.Enable(bit, map[uintptr]bool{sysno: true}, false)
			if got, want := task.StubSyscalls(), without(sysno); got != want {
				t.Errorf("StubSyscalls() = %+v with system call %d traced by flag %#x, want %+v", got, sysno, bit, want)
			}
		}
		s.FeatureEnable.Enable(bit, nil, false)
	}

	task.ptraceTracer.Store(&Task{})
	if got := task.StubSyscalls(); got != (platform.StubSyscalls{}) {
		t.Errorf("StubSyscalls() = %+v for a traced task, want none", got)
	}
	task.ptraceTracer.Store(nil)

	// Seccomp filters let the thread complete a system call if they allow it
	// whatever its arguments, as their cache tells.
	for _, tc := range []struct {
		name        string
		auditNumber uint32
		action      linux.BPFAction
		allowed     bool
	}{
		{"allowed", linux.AUDIT_ARCH_X86_64, linux.SECCOMP_RET_ALLOW, true},
		{"allowed for another architecture", linux.AUDIT_ARCH_AARCH64, linux.SECCOMP_RET_ALLOW, false},
		{"depending on arguments", linux.AUDIT_ARCH_X86_64, uncacheableBPFAction, false},
		{"logged", linux.AUDIT_ARCH_X86_64, linux.SECCOMP_RET_LOG, false},
		{"failed", linux.AUDIT_ARCH_X86_64, linux.SECCOMP_RET_ERRNO | 1, false},
		{"trapped", linux.AUDIT_ARCH_X86_64, linux.SECCOMP_RET_TRAP, false},
	} {
		for _, sysno := range []uintptr{futexNo, getcpuNo, nanosleepNo, clockNanosleepNo, getrandomNo, schedYieldNo} {
			ts := &taskSeccomp{cacheAuditNumber: tc.auditNumber}
			for i := range ts.cache {
				ts.cache[i] = linux.SECCOMP_RET_ALLOW
			}
			ts.cache[sysno] = tc.action
			task.seccomp.Store(ts)
			got := task.StubSyscalls()
			want := all
			switch {
			case tc.auditNumber != s.AuditNumber:
				want = platform.StubSyscalls{}
			case !tc.allowed:
				want = without(sysno)
			}
			if got != want {
				t.Errorf("StubSyscalls() = %+v with system call %d %s by seccomp filters, want %+v", got, sysno, tc.name, want)
			}
		}
	}
	task.seccomp.Store(nil)

	// The thread answers getcpu(2) itself with the CPU the Sentry would give,
	// unless the platform's or the Sentry's own CPUs are the answer.
	k.Platform = cpuNumbersPlatform{cpuNumbers: true}
	if got, want := task.StubSyscalls(), without(getcpuNo); got != want {
		t.Errorf("StubSyscalls() = %+v on a platform with CPU numbers, want %+v", got, want)
	}
	k.Platform = cpuNumbersPlatform{}
	k.useHostCores = true
	if got, want := task.StubSyscalls(), without(getcpuNo); got != want {
		t.Errorf("StubSyscalls() = %+v with host cores, want %+v", got, want)
	}
	k.useHostCores = false
	k.hostTopology = &hostCPUTopology{Topology: cputopology.Topology{Mode: cputopology.Host, CPUs: make([]cputopology.CPU, 6)}}
	if got, want := task.StubSyscalls(), (platform.StubSyscalls{FutexWake: true, Getcpu: true, HostCPU: true, CPUs: 6, Nanosleep: true, ClockNanosleep: true, Getrandom: true, SchedYield: true}); got != want {
		t.Errorf("StubSyscalls() = %+v under the host topology, want %+v", got, want)
	}
	k.hostTopology = nil

	noFutex := &SyscallTable{
		OS:    abi.Linux,
		Arch:  arch.AMD64,
		Table: map[uintptr]Syscall{readNo: {Name: "read"}},
	}
	noFutex.Init()
	if got := (&Task{k: k, image: TaskImage{st: noFutex}}).StubSyscalls(); got != (platform.StubSyscalls{}) {
		t.Errorf("StubSyscalls() = %+v for a system call table without futex(2) or getcpu(2), want none", got)
	}
}

// stubSleeperContext is a platform.Context whose application thread sleeps
// in a system call that it completes without the Sentry while sleeping is
// true.
type stubSleeperContext struct {
	platform.Context
	sleeping bool
}

// StubSleeping implements platform.StubSleeper.StubSleeping.
func (c *stubSleeperContext) StubSleeping() bool {
	return c.sleeping
}

// A task whose application thread sleeps in a system call that it completes
// without the Sentry sleeps, as one that sleeps in the Sentry does.
func TestStubSleepingTaskSleeps(t *testing.T) {
	c := &stubSleeperContext{}
	task := &Task{k: &Kernel{}, p: c}
	task.setGostate(TaskGoroutineRunningApp)
	if got, want := task.StateStatus(), "R (running)"; got != want {
		t.Errorf("StateStatus() = %q running application code, want %q", got, want)
	}
	c.sleeping = true
	if got, want := task.StateStatus(), "S (sleeping)"; got != want {
		t.Errorf("StateStatus() = %q sleeping in its stub, want %q", got, want)
	}
}
