// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package kernel

import (
	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/abi/sentry"
	"gvisor.dev/gvisor/pkg/sentry/platform"
)

// StubSyscalls implements platform.StubSyscallContext.StubSyscalls.
func (t *Task) StubSyscalls() platform.StubSyscalls {
	var ss platform.StubSyscalls
	if t.hasTracer() {
		return ss
	}
	s := t.SyscallTable()
	ts := t.seccomp.Load()
	ss.FutexWake = s.stubMayComplete(ts, s.futexNo)
	if s.stubMayComplete(ts, s.getcpuNo) {
		ss.Getcpu = t.stubGetcpu(&ss)
	}
	ss.Nanosleep = s.stubMayComplete(ts, s.nanosleepNo)
	ss.ClockNanosleep = s.stubMayComplete(ts, s.clockNanosleepNo)
	ss.Getrandom = s.stubMayComplete(ts, s.getrandomNo)
	ss.SchedYield = s.stubMayComplete(ts, s.schedYieldNo)
	ss.CPUIDTag = t.k.cpuidStubTag()
	return ss
}

// stubSleeping returns true if t's application thread sleeps in a system
// call that it completes without the Sentry (see platform.StubSleeper): t
// then sleeps, as it would in the Sentry, rather than run application code.
//
// Preconditions: t.TaskGoroutineState() is TaskGoroutineRunningApp.
func (t *Task) stubSleeping() bool {
	s, ok := t.p.(platform.StubSleeper)
	return ok && s.StubSleeping()
}

// stubMayComplete returns whether an application thread whose task has
// seccomp state ts (nil if none) may complete system call sysno without the
// Sentry: if the tracing of system calls need not see it, and the filters
// allow it whatever its arguments and instruction pointer, as their cache
// tells.
func (s *SyscallTable) stubMayComplete(ts *taskSeccomp, sysno uintptr) bool {
	if sysno > sentry.MaxSyscallNum || s.FeatureEnable.Word(sysno)&^syscallPresent != 0 {
		return false
	}
	return ts == nil || (ts.cacheAuditNumber == s.AuditNumber && ts.cache[sysno] == linux.SECCOMP_RET_ALLOW)
}

// stubGetcpu sets what t's application thread answers to getcpu(2), as
// Getcpu would: the CPU and node that CPUNode gives; or, under the host
// topology, the host CPU the thread runs on, which Task.CPU then gives when
// it is the topology's. It returns false if the thread may not answer: the
// CPUs that Task.CPU gives are the platform's, or those the Sentry runs on.
func (t *Task) stubGetcpu(ss *platform.StubSyscalls) bool {
	if t.k.Platform.HasCPUNumbers() || t.k.useHostCores {
		return false
	}
	if ht := t.k.hostTopology; ht != nil {
		ss.HostCPU, ss.CPUs = true, int32(len(ht.CPUs))
		return true
	}
	ss.CPU, ss.Node = t.CPUNode()
	return true
}
