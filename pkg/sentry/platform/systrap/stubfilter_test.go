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
	"math/rand/v2"
	"runtime"
	"slices"
	"testing"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/bpf"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/seccomp"
	"gvisor.dev/gvisor/pkg/seccomp/precompiledseccomp"
	"gvisor.dev/gvisor/pkg/sentry/platform/systrap/stubfilter"
)

// TestStubFilterPrecompiled checks that rendering the precompiled stub
// programs yields the same bytecode as compiling them with the same values,
// for randomized stub addresses as chosen by stubInit.
func TestStubFilterPrecompiled(t *testing.T) {
	const stubROMapLen = 0x9000
	rendered := map[string][]bpf.Instruction{}
	for range 16 {
		stubStart := rand.Uint64N(1<<47) &^ (hostarch.PageSize - 1)
		stubSysmsgStart := stubStart + 0x5000
		stubCodeEnd := stubSysmsgStart + 0x3000
		for _, test := range []struct {
			name string
			vars precompiledseccomp.Values
			fn   func(precompiledseccomp.Values) *seccomp.Program
		}{
			{stubfilter.StubProcessName, stubfilter.StubProcessVars(stubStart, stubROMapLen), stubfilter.StubProcess},
			{stubfilter.SysmsgThreadName, stubfilter.SysmsgThreadVars(stubStart, stubSysmsgStart, stubCodeEnd), stubfilter.SysmsgThread},
			{stubfilter.SyscallThreadName, nil, stubfilter.SyscallThread},
		} {
			want, _, err := test.fn(test.vars).Build()
			if err != nil {
				t.Fatalf("%s (stubStart=%#x): cannot build program: %v", test.name, stubStart, err)
			}
			got := renderStubFilter(test.name, test.vars)
			if !slices.Equal(got, want) {
				t.Errorf("%s (stubStart=%#x): rendered precompiled program differs from compiled program:\ngot:  %v\nwant: %v", test.name, stubStart, got, want)
			}
			if prev, ok := rendered[test.name]; ok && test.vars != nil && slices.Equal(got, prev) {
				t.Errorf("%s: rendered program does not depend on stubStart=%#x", test.name, stubStart)
			}
			rendered[test.name] = got
		}
	}
}

// TestStubFilterAllowsTheStubsCodeOnly checks that the program of sysmsg
// threads lets the stub's system calls through from the stub's code only. The
// application's code may lie above the stub, in an address space that KVM laid
// out, and a host without syscall user dispatch leaves the application's
// system calls to the program.
func TestStubFilterAllowsTheStubsCodeOnly(t *testing.T) {
	const (
		stubStart       = 0x7f3a12340000
		stubSysmsgStart = stubStart + 0x5000
		stubCodeEnd     = stubSysmsgStart + 0x3000
		// A futex, a buffer or a name of the stub, above its code.
		stubData = stubCodeEnd + 0x10000
	)
	instrs := renderStubFilter(stubfilter.SysmsgThreadName, stubfilter.SysmsgThreadVars(stubStart, stubSysmsgStart, stubCodeEnd))
	program, err := bpf.Compile(instrs, true /* optimize */)
	if err != nil {
		t.Fatalf("cannot compile the program: %v", err)
	}
	type stubSyscall struct {
		name  string
		sysno uintptr
		args  [6]uint64
	}
	syscalls := []stubSyscall{
		{"rt_sigreturn", unix.SYS_RT_SIGRETURN, [6]uint64{}},
		{"sched_yield", unix.SYS_SCHED_YIELD, [6]uint64{}},
		{"futex wake", unix.SYS_FUTEX, [6]uint64{stubData, linux.FUTEX_WAKE, 1}},
		{"futex wait", unix.SYS_FUTEX, [6]uint64{stubData, linux.FUTEX_WAIT, 1}},
		{"prctl", unix.SYS_PRCTL, [6]uint64{linux.PR_SET_NAME, stubData}},
		{"sched_setaffinity", unix.SYS_SCHED_SETAFFINITY, [6]uint64{0, 8, stubData}},
	}
	if runtime.GOARCH == "amd64" {
		const sysArchPrctl = 158 // SYS_ARCH_PRCTL on amd64.
		syscalls = append(syscalls,
			stubSyscall{"arch_prctl", sysArchPrctl, [6]uint64{linux.ARCH_SET_FS, stubData}},
			stubSyscall{"clock_nanosleep", unix.SYS_CLOCK_NANOSLEEP, [6]uint64{linux.CLOCK_MONOTONIC, 0, stubData}},
			stubSyscall{"getrandom", unix.SYS_GETRANDOM, [6]uint64{stubData, 16, unix.GRND_NONBLOCK}})
	}
	for _, sc := range syscalls {
		for _, test := range []struct {
			where string
			rip   uint64
			want  linux.BPFAction
		}{
			{"the stub's sysmsg code", stubSysmsgStart + 0x80, linux.SECCOMP_RET_ALLOW},
			{"the end of the stub's code", stubCodeEnd, linux.SECCOMP_RET_ALLOW},
			{"the stub's read-only data", stubCodeEnd + 2, linux.SECCOMP_RET_TRAP},
			{"a shared library above the stub", 0x7ffff7dd1000, linux.SECCOMP_RET_TRAP},
			{"the application's code below the stub", 0x555555556000, linux.SECCOMP_RET_TRAP},
		} {
			data := linux.SeccompData{
				Nr:                 int32(sc.sysno),
				Arch:               seccomp.LINUX_AUDIT_ARCH,
				InstructionPointer: test.rip,
				Args:               sc.args,
			}
			buf := make([]byte, data.SizeBytes())
			ret, err := bpf.Exec[bpf.NativeEndian](program, seccomp.DataAsBPFInput(&data, buf))
			if err != nil {
				t.Fatalf("%s from %s: cannot run the program: %v", sc.name, test.where, err)
			}
			if got := linux.BPFAction(ret); got != test.want {
				t.Errorf("%s from %s (%v): got %v, want %v", sc.name, test.where, data, got, test.want)
			}
		}
	}
}
