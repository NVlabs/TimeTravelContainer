// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build amd64
// +build amd64

package systrap

import (
	"encoding/binary"
	"testing"

	"golang.org/x/sys/unix"
	pkgcontext "gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/safemem"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/pgalloc"
	"gvisor.dev/gvisor/pkg/sentry/platform"
	"gvisor.dev/gvisor/pkg/sentry/platform/systrap/sysmsg"
	"gvisor.dev/gvisor/pkg/sentry/usage"
)

// getcpuCode is user code that calls getcpu(%rdi, %rsi, %rdx), then getpid(),
// forever.
var getcpuCode = []byte{
	0xb8, 0x35, 0x01, 0x00, 0x00, // mov $SYS_getcpu, %eax
	0x0f, 0x05, // syscall
	0xb8, 0x27, 0x00, 0x00, 0x00, // mov $SYS_getpid, %eax
	0x0f, 0x05, // syscall
	0xeb, 0xf0, // jmp back to the first mov
}

const userDataAddr = hostarch.Addr(0x200000)

// stubSyscallsContext is a context whose task's application thread may
// complete ss itself.
type stubSyscallsContext struct {
	pkgcontext.Context
	ss platform.StubSyscalls
}

// StubSyscalls implements platform.StubSyscallContext.StubSyscalls.
func (c *stubSyscallsContext) StubSyscalls() platform.StubSyscalls {
	return c.ss
}

// TestStubGetcpu runs getcpuCode in a stub process: a stub thread answers
// getcpu(2) itself as the Sentry lets it, and leaves the call to the Sentry
// when it may not or cannot store the answer.
func TestStubGetcpu(t *testing.T) {
	s, as, pctx, ac := newSystrapTest(t)
	mm := &testMemoryManager{as: as}

	// Run getcpuCode rather than testutil.UserCode.
	code, err := s.memoryFile.Allocate(hostarch.PageSize, pgalloc.AllocOpts{Kind: usage.System})
	if err != nil {
		t.Fatalf("allocating the code page: %v", err)
	}
	writePage(t, s, code, getcpuCode)
	as.Unmap(userCodeAddr, hostarch.PageSize)
	if err := as.MapFile(userCodeAddr, s.memoryFile, code, hostarch.AccessType{Read: true, Execute: true}, false); err != nil {
		t.Fatalf("mapping the code page: %v", err)
	}
	data, err := s.memoryFile.Allocate(hostarch.PageSize, pgalloc.AllocOpts{Kind: usage.System})
	if err != nil {
		t.Fatalf("allocating the data page: %v", err)
	}
	if err := as.MapFile(userDataAddr, s.memoryFile, data, hostarch.ReadWrite, false); err != nil {
		t.Fatalf("mapping the data page: %v", err)
	}
	regs := &ac.StateData().Regs

	// call runs the code until its next system call that reaches the Sentry,
	// with getcpu's arguments cpu and node, and returns that call's number
	// and what the data page then holds where they point, if in it.
	call := func(ss platform.StubSyscalls, cpu, node hostarch.Addr) (uintptr, uint32, uint32) {
		t.Helper()
		writePage(t, s, data, make([]byte, 8))
		regs.Rdi, regs.Rsi, regs.Rdx = uint64(cpu), uint64(node), 0
		ctx := &stubSyscallsContext{Context: pkgcontext.Background(), ss: ss}
		if _, _, err := pctx.Switch(ctx, mm, ac, 0); err != nil {
			t.Fatalf("Switch: %v", err)
		}
		sysno := ac.SyscallNo()
		ac.SetReturn(0)
		if sysno == unix.SYS_GETCPU {
			// Run on to the getpid that follows.
			if _, _, err := pctx.Switch(ctx, mm, ac, 0); err != nil {
				t.Fatalf("Switch: %v", err)
			}
			if got := ac.SyscallNo(); got != unix.SYS_GETPID {
				t.Fatalf("system call %d after getcpu, want getpid", got)
			}
			ac.SetReturn(0)
		}
		b := readPage(t, s, data, 8)
		return sysno, binary.LittleEndian.Uint32(b[0:]), binary.LittleEndian.Uint32(b[4:])
	}

	cpuArg, nodeArg := userDataAddr, userDataAddr+4
	for _, tc := range []struct {
		name      string
		ss        platform.StubSyscalls
		cpu, node hostarch.Addr
		answered  bool
		wantCPU   uint32
		wantNode  uint32
	}{
		{"answered", platform.StubSyscalls{Getcpu: true, CPU: 5, Node: 1}, cpuArg, nodeArg, true, 5, 1},
		{"answered anew", platform.StubSyscalls{Getcpu: true, CPU: 2}, cpuArg, nodeArg, true, 2, 0},
		{"without node", platform.StubSyscalls{Getcpu: true, CPU: 7, Node: 3}, cpuArg, 0, true, 7, 0},
		{"left to the Sentry", platform.StubSyscalls{FutexWake: true}, cpuArg, nodeArg, false, 0, 0},
		{"CPU out of range", platform.StubSyscalls{Getcpu: true, CPU: 1 << 12}, cpuArg, nodeArg, false, 0, 0},
		{"faulting CPU pointer", platform.StubSyscalls{Getcpu: true, CPU: 5}, userDataAddr + hostarch.PageSize, nodeArg, false, 0, 0},
		{"faulting node pointer", platform.StubSyscalls{Getcpu: true, CPU: 5}, cpuArg, userCodeAddr, false, 5, 0},
		{"no host CPU below 0", platform.StubSyscalls{Getcpu: true, HostCPU: true}, cpuArg, nodeArg, false, 0, 0},
		// The bottom of a stub thread's private stack, which it maps
		// writable: not the application's.
		{"stub memory", platform.StubSyscalls{Getcpu: true, CPU: 5}, hostarch.Addr(stubSysmsgStack + sysmsg.PerThreadPrivateStackOffset), nodeArg, false, 0, 0},
	} {
		sysno, cpu, node := call(tc.ss, tc.cpu, tc.node)
		if answered := sysno != unix.SYS_GETCPU; answered != tc.answered {
			t.Errorf("%s: getcpu answered by the stub thread: %t, want %t", tc.name, answered, tc.answered)
		}
		if cpu != tc.wantCPU || node != tc.wantNode {
			t.Errorf("%s: getcpu stored CPU %d node %d, want %d and %d", tc.name, cpu, node, tc.wantCPU, tc.wantNode)
		}
	}

	// Under the host topology, the stub thread answers with the host CPU it
	// runs on, one this process may run on.
	sysno, cpu, _ := call(platform.StubSyscalls{Getcpu: true, HostCPU: true, CPUs: 1 << 12}, cpuArg, nodeArg)
	if sysno == unix.SYS_GETCPU {
		t.Errorf("host CPU: getcpu left to the Sentry, want answered by the stub thread")
	}
	var set unix.CPUSet
	if err := unix.SchedGetaffinity(0, &set); err != nil {
		t.Fatalf("sched_getaffinity: %v", err)
	}
	if !set.IsSet(int(cpu)) {
		t.Errorf("host CPU: getcpu stored CPU %d, not one this process may run on", cpu)
	}
}

func writePage(t *testing.T, s *Systrap, fr memmap.FileRange, b []byte) {
	t.Helper()
	bs, err := s.memoryFile.MapInternal(fr, hostarch.Write)
	if err != nil {
		t.Fatalf("mapping %v: %v", fr, err)
	}
	if _, err := safemem.CopySeq(bs, safemem.BlockSeqOf(safemem.BlockFromSafeSlice(b))); err != nil {
		t.Fatalf("writing %v: %v", fr, err)
	}
}

func readPage(t *testing.T, s *Systrap, fr memmap.FileRange, n int) []byte {
	t.Helper()
	bs, err := s.memoryFile.MapInternal(fr, hostarch.Read)
	if err != nil {
		t.Fatalf("mapping %v: %v", fr, err)
	}
	b := make([]byte, n)
	if _, err := safemem.CopySeq(safemem.BlockSeqOf(safemem.BlockFromSafeSlice(b)), bs); err != nil {
		t.Fatalf("reading %v: %v", fr, err)
	}
	return b
}
