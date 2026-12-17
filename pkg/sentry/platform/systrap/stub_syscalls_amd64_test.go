// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build amd64
// +build amd64

package systrap

import (
	"bytes"
	"encoding/binary"
	"testing"
	"time"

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
		if err := switchApp(ctx, pctx, mm, ac); err != nil {
			t.Fatalf("Switch: %v", err)
		}
		sysno := ac.SyscallNo()
		ac.SetReturn(0)
		if sysno == unix.SYS_GETCPU {
			// Run on to the getpid that follows.
			if err := switchApp(ctx, pctx, mm, ac); err != nil {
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

// sleepCode is user code that calls nanosleep(%rdi, %rsi), then getpid(),
// forever; and from sleepCodeClock on, clock_nanosleep(%rdi, %rsi, %rdx,
// %r10), then getpid(), forever.
var sleepCode = []byte{
	0xb8, 0x23, 0x00, 0x00, 0x00, // mov $SYS_nanosleep, %eax
	0x0f, 0x05, // syscall
	0xb8, 0x27, 0x00, 0x00, 0x00, // mov $SYS_getpid, %eax
	0x0f, 0x05, // syscall
	0xeb, 0xf0, // jmp back to the first mov
	0xb8, 0xe6, 0x00, 0x00, 0x00, // mov $SYS_clock_nanosleep, %eax
	0x0f, 0x05, // syscall
	0xb8, 0x27, 0x00, 0x00, 0x00, // mov $SYS_getpid, %eax
	0x0f, 0x05, // syscall
	0xeb, 0xf0, // jmp back to the mov of clock_nanosleep
}

const sleepCodeClock = 16

// TestStubSleep runs sleepCode in a stub process: a stub thread completes
// short relative sleeps itself as the Sentry lets it, sleeping as long as
// they ask, and leaves the others to the Sentry.
func TestStubSleep(t *testing.T) {
	s, as, pctx, ac := newSystrapTest(t)
	mm := &testMemoryManager{as: as}
	code, err := s.memoryFile.Allocate(hostarch.PageSize, pgalloc.AllocOpts{Kind: usage.System})
	if err != nil {
		t.Fatalf("allocating the code page: %v", err)
	}
	writePage(t, s, code, sleepCode)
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
	const (
		nanosleep      = unix.SYS_NANOSLEEP
		clockNanosleep = unix.SYS_CLOCK_NANOSLEEP
		ms             = int64(time.Millisecond)
	)
	// The time to sleep is at userDataAddr; what is left of it, which the
	// sleep must leave as it is unless interrupted, at userDataAddr+16.
	req, rem := userDataAddr, userDataAddr+16

	// call runs the sleep system call sysno with arguments args, the time
	// to sleep in the data page being sec and nsec, until the next system
	// call that reaches the Sentry, and returns that call's number, how long
	// that took, and whether the context's stub thread was seen sleeping
	// meanwhile.
	call := func(ss platform.StubSyscalls, sysno uintptr, sec, nsec int64, args ...hostarch.Addr) (uintptr, time.Duration, bool) {
		t.Helper()
		b := make([]byte, 32)
		binary.LittleEndian.PutUint64(b[0:], uint64(sec))
		binary.LittleEndian.PutUint64(b[8:], uint64(nsec))
		for i := 16; i < 32; i++ {
			b[i] = 0x5a
		}
		writePage(t, s, data, b)
		regs.Rip = uint64(userCodeAddr)
		if sysno == clockNanosleep {
			regs.Rip += sleepCodeClock
		}
		for i, r := range []*uint64{&regs.Rdi, &regs.Rsi, &regs.Rdx, &regs.R10} {
			*r = 0
			if i < len(args) {
				*r = uint64(args[i])
			}
		}
		ctx := &stubSyscallsContext{Context: pkgcontext.Background(), ss: ss}
		started := make(chan struct{})
		done := make(chan struct{})
		sawSleeping := make(chan bool)
		go func() {
			close(started)
			saw := false
			for {
				select {
				case <-done:
					sawSleeping <- saw
					return
				default:
				}
				saw = saw || pctx.StubSleeping()
			}
		}()
		// The goroutine runs before the stub thread can sleep.
		<-started
		start := time.Now()
		err := switchApp(ctx, pctx, mm, ac)
		elapsed := time.Since(start)
		close(done)
		saw := <-sawSleeping
		if err != nil {
			t.Fatalf("Switch: %v", err)
		}
		if pctx.StubSleeping() {
			t.Errorf("the stub thread sleeps for the context after Switch returned")
		}
		got := ac.SyscallNo()
		ac.SetReturn(0)
		if got == sysno {
			// Run on to the getpid that follows.
			if err := switchApp(ctx, pctx, mm, ac); err != nil {
				t.Fatalf("Switch: %v", err)
			}
			if next := ac.SyscallNo(); next != unix.SYS_GETPID {
				t.Fatalf("system call %d after %d, want getpid", next, sysno)
			}
			ac.SetReturn(0)
		}
		if after := readPage(t, s, data, 32); !bytes.Equal(after[16:], b[16:]) {
			t.Errorf("the sleep wrote %x where its time left goes", after[16:])
		}
		return got, elapsed, saw
	}

	clock := func(id int) hostarch.Addr { return hostarch.Addr(id) }
	both := platform.StubSyscalls{Nanosleep: true, ClockNanosleep: true}
	for _, tc := range []struct {
		name      string
		ss        platform.StubSyscalls
		sysno     uintptr
		sec, nsec int64
		args      []hostarch.Addr
		slept     bool
	}{
		{"nanosleep", both, nanosleep, 0, ms, []hostarch.Addr{req, rem}, true},
		{"nanosleep at most", both, nanosleep, 0, 2 * ms, []hostarch.Addr{req, rem}, true},
		{"nanosleep of nothing", both, nanosleep, 0, 0, []hostarch.Addr{req, rem}, true},
		{"nanosleep without a time left", both, nanosleep, 0, ms, []hostarch.Addr{req, 0}, true},
		{"nanosleep only", platform.StubSyscalls{Nanosleep: true}, nanosleep, 0, ms, []hostarch.Addr{req, rem}, true},
		{"nanosleep left to the Sentry", platform.StubSyscalls{ClockNanosleep: true}, nanosleep, 0, ms, []hostarch.Addr{req, rem}, false},
		{"nanosleep too long", both, nanosleep, 0, 2*ms + 1, []hostarch.Addr{req, rem}, false},
		{"nanosleep of seconds", both, nanosleep, 1, 0, []hostarch.Addr{req, rem}, false},
		{"nanosleep of negative seconds", both, nanosleep, -1, 0, []hostarch.Addr{req, rem}, false},
		{"nanosleep of negative nanoseconds", both, nanosleep, 0, -1, []hostarch.Addr{req, rem}, false},
		{"nanosleep of a faulting time", both, nanosleep, 0, ms, []hostarch.Addr{userDataAddr + hostarch.PageSize, rem}, false},
		{"nanosleep of a time half faulting", both, nanosleep, 0, ms, []hostarch.Addr{userDataAddr + hostarch.PageSize - 8, rem}, false},
		// The bottom of a stub thread's private stack, which it maps
		// writable: not the application's.
		{"nanosleep of stub memory", both, nanosleep, 0, ms, []hostarch.Addr{hostarch.Addr(stubSysmsgStack + sysmsg.PerThreadPrivateStackOffset), rem}, false},
		{"clock_nanosleep monotonic", both, clockNanosleep, 0, ms, []hostarch.Addr{clock(unix.CLOCK_MONOTONIC), 0, req, rem}, true},
		{"clock_nanosleep realtime", both, clockNanosleep, 0, ms, []hostarch.Addr{clock(unix.CLOCK_REALTIME), 0, req, rem}, true},
		{"clock_nanosleep boottime", both, clockNanosleep, 0, ms, []hostarch.Addr{clock(unix.CLOCK_BOOTTIME), 0, req, rem}, true},
		{"clock_nanosleep only", platform.StubSyscalls{ClockNanosleep: true}, clockNanosleep, 0, ms, []hostarch.Addr{clock(unix.CLOCK_MONOTONIC), 0, req, rem}, true},
		{"clock_nanosleep left to the Sentry", platform.StubSyscalls{Nanosleep: true}, clockNanosleep, 0, ms, []hostarch.Addr{clock(unix.CLOCK_MONOTONIC), 0, req, rem}, false},
		{"clock_nanosleep absolute", both, clockNanosleep, 0, ms, []hostarch.Addr{clock(unix.CLOCK_MONOTONIC), unix.TIMER_ABSTIME, req, rem}, false},
		{"clock_nanosleep of CPU time", both, clockNanosleep, 0, ms, []hostarch.Addr{clock(unix.CLOCK_PROCESS_CPUTIME_ID), 0, req, rem}, false},
		{"clock_nanosleep of another's clock", both, clockNanosleep, 0, ms, []hostarch.Addr{clock(-6), 0, req, rem}, false},
		{"clock_nanosleep too long", both, clockNanosleep, 0, 3 * ms, []hostarch.Addr{clock(unix.CLOCK_MONOTONIC), 0, req, rem}, false},
	} {
		sysno, elapsed, saw := call(tc.ss, tc.sysno, tc.sec, tc.nsec, tc.args...)
		// The goroutine that looks for the sleeping stub thread may get
		// no host CPU for all of one sleep, on a loaded host: it looks
		// in a few.
		for try := 1; !saw && sysno != tc.sysno && tc.nsec >= 2*ms && try < 5; try++ {
			_, _, saw = call(tc.ss, tc.sysno, tc.sec, tc.nsec, tc.args...)
		}
		if slept := sysno != tc.sysno; slept != tc.slept {
			t.Errorf("%s: the stub thread completed it: %t, want %t", tc.name, slept, tc.slept)
			continue
		}
		if !tc.slept {
			continue
		}
		if want := time.Duration(tc.nsec); elapsed < want {
			t.Errorf("%s: it took %v, less than the %v it asked for", tc.name, elapsed, want)
		}
		if !saw && tc.nsec >= 2*ms {
			t.Errorf("%s: the stub thread was never seen sleeping for the context", tc.name)
		}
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
