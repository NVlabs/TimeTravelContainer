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
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	pkgcontext "gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/cpuid"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/safemem"
	"gvisor.dev/gvisor/pkg/sentry/arch"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/pgalloc"
	"gvisor.dev/gvisor/pkg/sentry/platform"
	"gvisor.dev/gvisor/pkg/sentry/platform/systrap/sysmsg"
	"gvisor.dev/gvisor/pkg/sentry/platform/systrap/testutil"
	"gvisor.dev/gvisor/pkg/sentry/usage"
	"gvisor.dev/gvisor/pkg/usermem"
)

const childEnv = "SYSTRAP_TEST_CHILD"

func TestMain(m *testing.M) {
	switch mode := os.Getenv(childEnv); mode {
	case "":
		cpuid.Initialize()
		os.Exit(m.Run())
	case "stuck":
		for {
			unix.Pause()
		}
	case "hoststall":
		if err := hostStallChild(); err != nil {
			fmt.Fprintf(os.Stderr, "%v\n", err)
			os.Exit(1)
		}
		os.Exit(0)
	default:
		fmt.Fprintf(os.Stderr, "unknown %s: %q\n", childEnv, mode)
		os.Exit(1)
	}
}

// testMemoryManager implements the parts of platform.MemoryManager that
// platformContext.Switch touches on the syscall path. Syscall patching is
// disabled in the tests, so MMap and friends are never reached.
type testMemoryManager struct {
	usermem.IO // Never used.
	as         platform.AddressSpace
}

func (*testMemoryManager) MMap(pkgcontext.Context, memmap.MMapOpts) (hostarch.Addr, error) {
	panic("unexpected MMap call")
}

func (mm *testMemoryManager) AddressSpace() platform.AddressSpace { return mm.as }

func (*testMemoryManager) FindVMAByName(hostarch.AddrRange, string) (hostarch.Addr, uint64, error) {
	panic("unexpected FindVMAByName call")
}

const userCodeAddr = hostarch.Addr(0x100000)

// newSystrapTest creates a real Systrap instance, maps userCode into a new
// address space, and returns a context ready to Switch into it.
func newSystrapTest(t *testing.T) (*Systrap, platform.AddressSpace, *platformContext, *arch.Context64) {
	t.Helper()

	s, err := New(platform.Options{
		DisableSyscallPatching: true,
		// Only slow-path for now in order to not have to use a real
		// memory manager.
		DisableFastPath: true,
	})
	if err != nil {
		t.Fatalf("failed to create Systrap platform: %v", err)
	}

	as, err := s.NewAddressSpace()
	if err != nil {
		t.Fatalf("failed to create address space: %v", err)
	}
	t.Cleanup(as.Release)

	fr, err := s.memoryFile.Allocate(hostarch.PageSize, pgalloc.AllocOpts{Kind: usage.System})
	if err != nil {
		t.Fatalf("failed to allocate user code page: %v", err)
	}
	bs, err := s.memoryFile.MapInternal(fr, hostarch.Write)
	if err != nil {
		t.Fatalf("failed to map user code page: %v", err)
	}
	if _, err := safemem.CopySeq(bs, safemem.BlockSeqOf(safemem.BlockFromSafeSlice(testutil.UserCode))); err != nil {
		t.Fatalf("failed to write user code: %v", err)
	}
	if err := as.MapFile(userCodeAddr, s.memoryFile, fr, hostarch.AccessType{Read: true, Execute: true}, false); err != nil {
		t.Fatalf("failed to map user code into the stub address space: %v", err)
	}

	pctx := s.NewContext(pkgcontext.Background()).(*platformContext)
	t.Cleanup(pctx.Release)

	ac := arch.New(arch.Host)
	ac.SetIP(uintptr(userCodeAddr))
	return s, as, pctx, ac
}

// switchApp switches to c until it stops for other than an interrupt, and
// returns why, as the Sentry's task loop does. The Sentry interrupts a
// context with both a flag in its memory and a signal to its stub thread.
// When the stub takes the flag first, the signal stays pending on the
// thread, which waits for contexts in a signal handler, and then interrupts
// the next context the thread runs, even in a later test that gets the
// subprocess from the pool. The Sentry takes that for a misfire.
func switchApp(ctx pkgcontext.Context, c *platformContext, mm platform.MemoryManager, ac *arch.Context64) error {
	for {
		si, _, err := c.Switch(ctx, mm, ac, 0)
		switch {
		case err == nil:
			return nil
		case err == platform.ErrContextInterrupt:
		case err == platform.ErrContextSignal && int(si.Signo) == int(platform.SignalInterrupt):
		default:
			return fmt.Errorf("%w: signal %+v", err, si)
		}
	}
}

// TestSwitchThreadIDVisibility runs a real Systrap instance and verifies
// that there is no window during which the ContextState indicates it's being
// worked on AND there is no thread currently working on it.
func TestSwitchThreadIDVisibility(t *testing.T) {
	_, as, pctx, ac := newSystrapTest(t)
	mm := &testMemoryManager{as: as}
	ctx := pkgcontext.Background()
	violations := atomic.Uint64{}
	stop := atomic.Bool{}
	samplerDone := make(chan struct{})
	startSampler := func(shared *sysmsg.ThreadContext) {
		go func() {
			defer close(samplerDone)
			for !stop.Load() {
				a1 := atomic.LoadUint64(&shared.AckedTime)

				// The stub ThreadID must always be set first,
				// and cleared last.
				tid := atomic.LoadUint32(&shared.ThreadID)
				state := shared.State.Get()

				a2 := atomic.LoadUint64(&shared.AckedTime)
				if a1 != 0 && a1 == a2 && state == sysmsg.ContextStateNone && tid == invalidThreadID {
					violations.Add(1)
				}
			}
		}()
	}

	for i := 0; i < 4000; i++ {
		if err := switchApp(ctx, pctx, mm, ac); err != nil {
			t.Fatalf("Switch failed at iteration %d: %v", i, err)
		}
		if sysno := ac.SyscallNo(); sysno != unix.SYS_GETPID {
			t.Fatalf("unexpected syscall %d at iteration %d", sysno, i)
		}
		ac.SetReturn(0) // Emulate the syscall return value.

		if i == 0 {
			startSampler(pctx.sharedContext.Load().shared)
		}
	}

	stop.Store(true)
	<-samplerDone
	if n := violations.Load(); n != 0 {
		t.Errorf("sampler observed %d acked contexts with an invalid ThreadID; "+
			"the stub published acked_time before ThreadID or cleared ThreadID "+
			"before publishing the context state", n)
	}
}

// spinCode is user code that never traps: for (;;) ;
var spinCode = map[string][]byte{
	"amd64": {0xeb, 0xfe},             // jmp .
	"arm64": {0x00, 0x00, 0x00, 0x14}, // b .
}

// TestBusyContextsLeaveAThreadForAnother runs, in one address space, as many
// contexts busy in user code as the Sentry has CPUs (maxSysmsgThreads) beside
// one that makes system calls. The subprocess must start a sysmsg thread for
// the latter rather than leave it, whenever it returns from the Sentry, to
// wait until a busy one is interrupted, which took up to 10 ms a system call.
func TestBusyContextsLeaveAThreadForAnother(t *testing.T) {
	code, ok := spinCode[runtime.GOARCH]
	if !ok {
		t.Skipf("no spin loop for %s", runtime.GOARCH)
	}
	s, as, pctx, ac := newSystrapTest(t)
	mm := &testMemoryManager{as: as}
	ctx := pkgcontext.Background()

	fr, err := s.memoryFile.Allocate(hostarch.PageSize, pgalloc.AllocOpts{Kind: usage.System})
	if err != nil {
		t.Fatalf("failed to allocate spin code page: %v", err)
	}
	bs, err := s.memoryFile.MapInternal(fr, hostarch.Write)
	if err != nil {
		t.Fatalf("failed to map spin code page: %v", err)
	}
	if _, err := safemem.CopySeq(bs, safemem.BlockSeqOf(safemem.BlockFromSafeSlice(code))); err != nil {
		t.Fatalf("failed to write spin code: %v", err)
	}
	spinAddr := userCodeAddr + hostarch.PageSize
	if err := as.MapFile(spinAddr, s.memoryFile, fr, hostarch.AccessType{Read: true, Execute: true}, false); err != nil {
		t.Fatalf("failed to map spin code into the stub address space: %v", err)
	}

	// syscalls returns how many system calls the context makes in period.
	syscalls := func(period time.Duration) int {
		calls := 0
		for deadline := time.Now().Add(period); time.Now().Before(deadline); calls++ {
			if err := switchApp(ctx, pctx, mm, ac); err != nil {
				t.Fatalf("Switch failed after %d system calls: %v", calls, err)
			}
			if sysno := ac.SyscallNo(); sysno != unix.SYS_GETPID {
				t.Fatalf("unexpected syscall %d after %d system calls", sysno, calls)
			}
			ac.SetReturn(0)
		}
		return calls
	}
	const period = time.Second
	alone := syscalls(period)

	var stop atomic.Bool
	var wg sync.WaitGroup
	spinners := make([]*platformContext, maxSysmsgThreads)
	for i := range spinners {
		spinner := s.NewContext(ctx).(*platformContext)
		spinners[i] = spinner
		sac := arch.New(arch.Host)
		sac.SetIP(uintptr(spinAddr))
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				// A busy context is interrupted when others wait for a
				// thread, and then runs again.
				si, _, err := spinner.Switch(ctx, mm, sac, 0)
				switch {
				case err == platform.ErrContextInterrupt:
				case err == platform.ErrContextSignal && int(si.Signo) == int(platform.SignalInterrupt):
				default:
					t.Errorf("spinning context: %v, signal %+v", err, si)
					return
				}
			}
		}()
	}
	defer func() {
		stop.Store(true)
		for _, spinner := range spinners {
			spinner.Interrupt()
		}
		wg.Wait()
		for _, spinner := range spinners {
			spinner.Release()
		}
	}()
	// Let the busy contexts take their threads.
	time.Sleep(100 * time.Millisecond)

	beside := syscalls(period)
	sp := as.(*subprocess)
	sp.sysmsgThreadsMu.RLock()
	threads := len(sp.sysmsgThreads)
	sp.sysmsgThreadsMu.RUnlock()
	t.Logf("%d system calls in %v beside %d busy contexts, against %d alone, on %d sysmsg threads", beside, period, maxSysmsgThreads, alone, threads)
	// Waiting for a busy context to be interrupted, the context made 1% to 2%
	// as many system calls as alone, on a host of 4 CPUs; with a thread of its
	// own, 0.5% to 60%, as the host's scheduler made its thread and the
	// Sentry's wait for a CPU beside the busy contexts' threads, often until
	// the next tick. How many it makes does not tell the two apart.
	if threads <= maxSysmsgThreads {
		t.Errorf("%d sysmsg threads ran %d busy contexts and one that makes system calls; want more", threads, maxSysmsgThreads)
	}
}

// TestContextKeepsItsSleepingStubThread runs one context that makes system
// calls in a subprocess that has several sleeping sysmsg threads, each call
// long enough for the thread that ran the context to go to sleep, as a
// blocking call is. Each time the context returns from the Sentry, that thread
// runs it again, as a host thread keeps its CPU across a system call. A
// FUTEX_WAKE of any sleeping thread wakes the one that has slept longest, and
// so moved the context to another thread, and another host CPU, at every
// system call.
func TestContextKeepsItsSleepingStubThread(t *testing.T) {
	s, as, pctx, ac := newSystrapTest(t)
	mm := &testMemoryManager{as: as}
	ctx := pkgcontext.Background()

	getpid := func(c *platformContext, cac *arch.Context64) error {
		if err := switchApp(ctx, c, mm, cac); err != nil {
			return err
		}
		if sysno := cac.SyscallNo(); sysno != unix.SYS_GETPID {
			return fmt.Errorf("unexpected syscall %d", sysno)
		}
		cac.SetReturn(0)
		return nil
	}

	// Contexts that make system calls at the same time make the subprocess
	// start sysmsg threads for them, which sleep once the contexts stop.
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		c := s.NewContext(ctx).(*platformContext)
		t.Cleanup(c.Release)
		cac := arch.New(arch.Host)
		cac.SetIP(uintptr(userCodeAddr))
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 2000; j++ {
				if err := getpid(c, cac); err != nil {
					t.Errorf("Switch failed after %d system calls: %v", j, err)
					return
				}
			}
		}()
	}
	wg.Wait()
	sp := as.(*subprocess)
	sp.sysmsgThreadsMu.RLock()
	threads := len(sp.sysmsgThreads)
	sp.sysmsgThreadsMu.RUnlock()
	if threads < 2 {
		t.Skipf("the subprocess has %d sysmsg threads; want at least 2", threads)
	}

	// asleep waits until sysmsg thread tid sleeps for a context, in the host
	// kernel: a thread that set its state, but has yet to wait on the futex,
	// misses a wake by its bit, and FUTEX_WAKE then wakes another thread. On
	// busy host CPUs, a thread can be preempted in between for a while.
	asleep := func(tid uint32) bool {
		sp.sysmsgThreadsMu.RLock()
		thread := sp.sysmsgThreads[tid]
		sp.sysmsgThreadsMu.RUnlock()
		if thread == nil {
			return false
		}
		stat := fmt.Sprintf("/proc/%d/task/%d/stat", thread.thread.tgid, thread.thread.tid)
		for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); {
			if thread.msg.State.Get() == sysmsg.ThreadStateAsleep && hostSleeps(stat) {
				return true
			}
			runtime.Gosched()
		}
		return false
	}

	const calls = 1000
	moves := 0
	last := invalidThreadID
	for i := 0; i < calls; i++ {
		if err := getpid(pctx, ac); err != nil {
			t.Fatalf("Switch failed after %d system calls: %v", i, err)
		}
		tid := pctx.sharedContext.Load().lastThreadID()
		if last != invalidThreadID && tid != last {
			moves++
		}
		last = tid
		if !asleep(tid) {
			t.Fatalf("sysmsg thread %d did not go to sleep after %d system calls", tid, i+1)
		}
	}
	t.Logf("the context moved to another of %d sysmsg threads at %d of %d system calls", threads, moves, calls)
	if moves > calls/4 {
		t.Errorf("the context moved to another of %d sysmsg threads at %d of %d system calls; want at most a quarter", threads, moves, calls)
	}
}

// hostSleeps returns whether the host thread whose /proc stat file is stat
// sleeps, or true if the file cannot be read.
func hostSleeps(stat string) bool {
	b, err := os.ReadFile(stat)
	if err != nil {
		return true
	}
	// The state follows the command name, in parentheses, which may hold
	// any character.
	i := bytes.LastIndexByte(b, ')')
	return i < 0 || i+2 >= len(b) || b[i+2] == 'S'
}

// TestHandOffWakesForPlacement checks when handOff leaves a context to the
// sleeping sysmsg thread that ran it last, for waitOnState to wake: if the
// context ran there long enough for its caches to be worth the wake.
// Otherwise any thread takes it.
func TestHandOffWakesForPlacement(t *testing.T) {
	s, as, pctx, ac := newSystrapTest(t)
	mm := &testMemoryManager{as: as}
	ctx := pkgcontext.Background()
	getpid := func(c *platformContext, cac *arch.Context64) error {
		if err := switchApp(ctx, c, mm, cac); err != nil {
			return err
		}
		cac.SetReturn(0)
		return nil
	}

	// Contexts that make system calls at the same time make the subprocess
	// start sysmsg threads for them.
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		c := s.NewContext(ctx).(*platformContext)
		t.Cleanup(c.Release)
		cac := arch.New(arch.Host)
		cac.SetIP(uintptr(userCodeAddr))
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 2000; j++ {
				if err := getpid(c, cac); err != nil {
					t.Errorf("Switch failed after %d system calls: %v", j, err)
					return
				}
			}
		}()
	}
	wg.Wait()
	if err := getpid(pctx, ac); err != nil {
		t.Fatalf("Switch failed: %v", err)
	}
	sp := as.(*subprocess)
	if n := sp.nrStubThreads.Load(); n < 2 {
		t.Skipf("the subprocess has %d sysmsg threads; want at least 2", n)
	}
	sc := pctx.sharedContext.Load()
	tid := sc.lastThreadID()
	thread := sp.stubThreads[tid].Load()
	if thread == nil {
		t.Fatalf("no sysmsg thread %d", tid)
	}
	for deadline := time.Now().Add(time.Second); thread.msg.State.Get() != sysmsg.ThreadStateAsleep; {
		if time.Now().After(deadline) {
			t.Fatalf("sysmsg thread %d did not go to sleep", tid)
		}
		runtime.Gosched()
	}

	for _, c := range []struct {
		ran  uint64
		want uint32
	}{
		{ran: placeRun, want: tid},
		{ran: 4 * placeRun, want: tid},
		{ran: placeRun - 1, want: invalidThreadID},
		{ran: 0, want: invalidThreadID},
	} {
		sc.ran = int64(c.ran)
		handed, wake := sp.handOff(sc)
		if handed {
			t.Fatalf("ran %d: handOff handed the context to sleeping sysmsg thread %d", c.ran, tid)
		}
		if wake != c.want {
			t.Errorf("ran %d: handOff left the context to thread %#x, want %#x", c.ran, wake, c.want)
		}
	}
}

// lingerTest is a context whose task blocks in the Sentry between its system
// calls, with the fast paths on, for tests of how its stub thread lingers.
type lingerTest struct {
	t    *testing.T
	sp   *subprocess
	pctx *platformContext
	mm   *testMemoryManager
	ac   *arch.Context64
}

// newLingerTest returns a lingerTest whose context made a system call.
func newLingerTest(t *testing.T) *lingerTest {
	if runtime.NumCPU() < 2 {
		t.Skip("a thread that spins for a context needs a CPU beside the Sentry's")
	}
	_, as, pctx, ac := newSystrapTest(t)

	// Turn the fast paths on, as the fast path monitor does when they pay
	// (see call).
	limit, stub, sentry := fastPathContextLimit, fastpath.stubFastPathEnabled.Load(), fastpath.sentryFastPathEnabled.Load()
	t.Cleanup(func() {
		fastPathContextLimit = limit
		fastpath.stubFastPathEnabled.Store(stub)
		fastpath.sentryFastPathEnabled.Store(sentry)
	})
	fastPathContextLimit = uint32(2 * maxSysmsgThreads)

	// The goroutine of the context polls for it as long as the stub takes
	// to give it back (see call), rather than waits for it through the
	// dispatcher (see pollState), which takes longer where the stub thread
	// slept: the Sentry then takes the context's system calls in time for
	// the stub thread, which spins for them only so long, whatever the
	// thread did before.
	timeout, alone := selfPollTimeout, selfPollAlone
	t.Cleanup(func() { selfPollTimeout, selfPollAlone = timeout, alone })
	selfPollTimeout = cputicksFreq() / 100 // 10ms
	selfPollAlone = selfPollTimeout

	lt := &lingerTest{t: t, sp: as.(*subprocess), pctx: pctx, mm: &testMemoryManager{as: as}, ac: ac}
	lt.call(0)
	return lt
}

// thread returns the stub thread that ran the context last.
func (lt *lingerTest) thread() *sysmsgThread {
	lt.t.Helper()
	tid := lt.pctx.sharedContext.Load().lastThreadID()
	th := lt.sp.stubThreads[tid].Load()
	if th == nil {
		lt.t.Fatalf("no stub thread %d", tid)
	}
	return th
}

// wakes returns how many times the Sentry has woken the subprocess's stub
// threads.
func (lt *lingerTest) wakes() uint64 {
	var n uint64
	for i := range lt.sp.stubThreads {
		if th := lt.sp.stubThreads[i].Load(); th != nil {
			n += uint64(atomic.LoadUint32(&th.msg.WakeSeq))
		}
	}
	return n
}

// call runs the context to its next system call after its task blocked in
// the Sentry for d, as one that waits in a system call does. It returns
// whether the task blocked late: so long after the stub thread gave the
// context back that the thread may have stopped spinning for it before it
// found itself spare, as where the host keeps the Sentry from the system
// call. The thread then neither lingered for the context nor learned from
// the block.
func (lt *lingerTest) call(d time.Duration) bool {
	lt.t.Helper()
	// The fast path monitor turns the fast paths off where they do not pay,
	// as on a busy host: the stub threads then do not spin at all.
	fastpath.stubFastPathEnabled.Store(true)
	fastpath.sentryFastPathEnabled.Store(true)
	// The thread spins from when it gave the context back, at the end of
	// the context's round trip, for twice its spinning queue timeout, which
	// is no shorter than the first linger (see get_context_fast).
	late := false
	sc := lt.pctx.sharedContext.Load()
	if sc != nil && sc.roundTrip > 0 {
		late = cputicks()-sc.startWaitingTS-sc.roundTrip > int64(2*deepSleepTimeout)
	}
	lt.pctx.PrepareSleep()
	for deadline := time.Now().Add(d); time.Now().Before(deadline); {
	}
	if sc != nil {
		// As though the stub took half the longest poll the last time: the
		// goroutine polls for the context (see newLingerTest).
		sc.roundTrip = int64(selfPollTimeout / 2)
	}
	if err := switchApp(pkgcontext.Background(), lt.pctx, lt.mm, lt.ac); err != nil {
		lt.t.Fatalf("Switch failed: %v", err)
	}
	if sysno := lt.ac.SyscallNo(); sysno != unix.SYS_GETPID {
		lt.t.Fatalf("unexpected syscall %d", sysno)
	}
	lt.ac.SetReturn(0)
	return late
}

// callCounts counts the calls of lingerTest.run.
type callCounts struct {
	// timely is how many calls were not late (see lingerTest.call), and
	// woken how many of those the Sentry woke a stub thread for.
	timely, woken int
	// late is how many calls were late.
	late int
}

// lateError is the error of a linger check that gave up as most of its calls
// were late (see lingerTest.call): the host kept the Sentry from the
// context's system calls for longer than its stub thread spins for them.
type lateError struct {
	c callCounts
	d time.Duration
}

// Error implements error.Error.
func (e *lateError) Error() string {
	return fmt.Sprintf("%d of %d calls after blocks of %v were late", e.c.late, e.c.timely+e.c.late, e.d)
}

// run makes calls after blocks of d until done, if not nil, returns true, or
// until n of them were not late (see call), and returns its callCounts; or a
// lateError if it gave up, after lingerLateFactor times n calls, most of them
// late.
func (lt *lingerTest) run(n int, d time.Duration, done func() bool) (callCounts, error) {
	lt.t.Helper()
	var c callCounts
	for c.timely < n && (done == nil || !done()) {
		if c.timely+c.late >= lingerLateFactor*n {
			return c, &lateError{c: c, d: d}
		}
		w := lt.wakes()
		if lt.call(d) {
			c.late++
			continue
		}
		c.timely++
		if lt.wakes() != w {
			c.woken++
		}
	}
	return c, nil
}

// lingerState has the linger chances, deficit and linger of each stub thread
// of a lingerTest's subprocess, by thread ID: where a thread lingers as the
// host preempts it, the Sentry wakes or kicks another for the context, which
// may run there from then on.
type lingerState struct {
	chances, deficit []uint32
	linger           []uint64
}

// state returns the lingerState of the subprocess's stub threads.
func (lt *lingerTest) state() lingerState {
	n := len(lt.sp.stubThreads)
	s := lingerState{chances: make([]uint32, n), deficit: make([]uint32, n), linger: make([]uint64, n)}
	for i := range lt.sp.stubThreads {
		if th := lt.sp.stubThreads[i].Load(); th != nil {
			s.chances[i] = atomic.LoadUint32(&th.msg.LingerChances)
			s.deficit[i] = atomic.LoadUint32(&th.msg.LingerDeficit)
			s.linger[i] = atomic.LoadUint64(&th.msg.Linger)
		}
	}
	return s
}

// stopped returns the stub threads that counted chances to probe since was:
// those that stopped lingering.
func (s lingerState) stopped(was lingerState) []int {
	var ids []int
	for i := range s.chances {
		if s.chances[i] != was.chances[i] {
			ids = append(ids, i)
		}
	}
	return ids
}

// runDelay returns how long, in nanoseconds, the threads of the test and the
// stub threads of the subprocess have waited for a CPU while they could run
// (the second field of /proc/<tid>/schedstat), and whether the host tells.
func (lt *lingerTest) runDelay() (uint64, bool) {
	tasks, err := os.ReadDir("/proc/self/task")
	if err != nil {
		return 0, false
	}
	var tids []int32
	for _, task := range tasks {
		tid, err := strconv.ParseInt(task.Name(), 10, 32)
		if err != nil {
			return 0, false
		}
		tids = append(tids, int32(tid))
	}
	for i := range lt.sp.stubThreads {
		if th := lt.sp.stubThreads[i].Load(); th != nil && th.thread != nil {
			tids = append(tids, th.thread.tid)
		}
	}
	var sum uint64
	for _, tid := range tids {
		b, err := os.ReadFile(fmt.Sprintf("/proc/%d/schedstat", tid))
		if os.IsNotExist(err) {
			continue // Exited meanwhile.
		}
		if err != nil {
			return 0, false
		}
		f := strings.Fields(string(b))
		if len(f) < 2 {
			return 0, false
		}
		d, err := strconv.ParseUint(f[1], 10, 64)
		if err != nil {
			return 0, false
		}
		sum += d
	}
	return sum, true
}

const (
	// lingerTries is how many times the linger tests try their checks,
	// each time with a new context: they depend on how the host schedules
	// the stub threads beside the Sentry's goroutines, which a busy host
	// upsets. A thread that the host preempts as it lingers finds its
	// context late, or the Sentry wakes or kicks another thread for it;
	// and a Sentry that the host keeps from a context's system call takes
	// it late (see lingerTest.call).
	lingerTries = 3

	// lingerBusyPercent is the share of a try's time, in percent, that its
	// threads may wait for a CPU for its timing to count. (A host that
	// busy runs the sandbox's stub threads without the fast paths: see
	// controlFastPath.)
	lingerBusyPercent = 10

	// lingerLateFactor is how many times the calls it counts a linger check
	// makes at most, as most of them are late: the try then counts as
	// busy.
	lingerLateFactor = 5
)

// tryLinger runs check with a new lingerTest until it returns no error, up to
// lingerTries times, and fails t with its last error otherwise, unless every
// try was busy: most of its calls late, or its threads kept from their CPUs.
func tryLinger(t *testing.T, check func(lt *lingerTest) error) {
	t.Helper()
	var err error
	busy := 0
	for try := 1; try <= lingerTries; try++ {
		lt := newLingerTest(t)
		before, ok := lt.runDelay()
		start := time.Now()
		err = check(lt)
		took := time.Since(start)
		after, ok2 := lt.runDelay()
		// The context counts as awake until it is released, which would
		// keep the goroutine of the next try's context from polling for it
		// (see sharedContext.mayPoll).
		lt.pctx.Release()
		if err == nil {
			return
		}
		var late *lateError
		if errors.As(err, &late) {
			busy++
			t.Logf("try %d of %d: %v", try, lingerTries, err)
			continue
		}
		if ok && ok2 && after > before && time.Duration(after-before) > took*lingerBusyPercent/100 {
			busy++
			t.Logf("try %d of %d, whose threads waited %v for a CPU in %v: %v", try, lingerTries, time.Duration(after-before), took, err)
			continue
		}
		t.Logf("try %d of %d: %v", try, lingerTries, err)
	}
	if busy == lingerTries {
		t.Skipf("the host kept the threads or the Sentry from their CPUs in all %d tries: %v", lingerTries, err)
	}
	t.Error(err)
}

// TestSpareStubThreadLingers checks that the stub thread of a context whose
// task blocks in the Sentry for a few microseconds lingers for the context,
// spinning rather than sleeping, while its lingers find it: the context comes
// back to a thread that is awake, and the Sentry wakes none. A thread whose
// lingers find no context stops lingering, but for probes, one of which
// finds a context again and brings it back.
func TestSpareStubThreadLingers(t *testing.T) {
	const (
		short = 2 * time.Microsecond
		long  = time.Millisecond
		calls = 200
	)
	tryLinger(t, func(lt *lingerTest) error {
		c, err := lt.run(calls, short, nil)
		if err != nil {
			return err
		}
		t.Logf("the Sentry woke stub threads for %d of %d contexts back after %v (and %d late)", c.woken, c.timely, short, c.late)
		if c.woken >= calls/2 {
			return fmt.Errorf("the Sentry woke stub threads for %d of %d contexts back after %v; want fewer than %d", c.woken, c.timely, short, calls/2)
		}

		// Lingers through blocks of a millisecond find no context: a thread
		// stops lingering, and counts its chances to probe. (A thread of a
		// subprocess from the pool may have counted some already.)
		was := lt.state()
		if c, err = lt.run(calls, long, func() bool { return len(lt.state().stopped(was)) > 0 }); err != nil {
			return err
		}
		end := lt.state()
		stopped := end.stopped(was)
		t.Logf("stub threads %v stopped lingering after %d blocks of %v (and %d late), deficits %v", stopped, c.timely, long, c.late, end.deficit)
		if len(stopped) == 0 {
			return fmt.Errorf("the stub threads lingered on through %d blocks of %v (deficits %v)", c.timely, long, end.deficit)
		}

		// A probe of a thread that stopped finds a context again.
		again := func() bool {
			now := lt.state()
			for _, i := range stopped {
				if now.deficit[i] < end.deficit[i] {
					return true
				}
			}
			return false
		}
		if c, err = lt.run(calls, short, again); err != nil {
			return err
		}
		t.Logf("a stub thread of %v lingered again after %d blocks of %v (and %d late), deficits %v", stopped, c.timely, short, c.late, lt.state().deficit)
		if !again() {
			return fmt.Errorf("no stub thread of %v lingered again in %d blocks of %v after they stopped (deficits %v)", stopped, c.timely, short, lt.state().deficit)
		}
		return nil
	})
}

// TestStubThreadLingerAdapts checks that a stub thread whose context comes
// back later than its linger ends, but within the longest linger, lingers
// longer, until its lingers find the context and the Sentry wakes no thread
// for it; and that contexts that come back later than the longest linger bring
// its linger back down.
func TestStubThreadLingerAdapts(t *testing.T) {
	const (
		calls = 200
		long  = time.Millisecond
	)
	// Blocks of 2.25 times the first linger: the linger doubles twice to
	// find them, past twice the spinning queue's first timeout.
	medium := time.Duration(deepSleepTimeoutNS) * 9 / 4
	tryLinger(t, func(lt *lingerTest) error {
		c, err := lt.run(calls, medium, nil)
		if err != nil {
			return err
		}
		t.Logf("the Sentry woke stub threads for %d of %d contexts back after %v (and %d late)", c.woken, c.timely, medium, c.late)
		if c.woken >= calls/2 {
			return fmt.Errorf("the Sentry woke stub threads for %d of %d contexts back after %v; want fewer than %d", c.woken, c.timely, medium, calls/2)
		}
		// The longest linger of the subprocess's threads: a thread of a
		// subprocess from the pool may have run the context last.
		var linger uint64
		for _, l := range lt.state().linger {
			linger = max(linger, l)
		}
		t.Logf("a stub thread lingers %d ticks (first %d)", linger, deepSleepTimeout)
		if linger <= deepSleepTimeout {
			return fmt.Errorf("no stub thread lingers longer than %d ticks after %d blocks of %v", deepSleepTimeout, c.timely, medium)
		}

		// Blocks of a millisecond halve the linger, down to the first.
		down := func() bool { return atomic.LoadUint64(&lt.thread().msg.Linger) <= deepSleepTimeout }
		if c, err = lt.run(calls, long, down); err != nil {
			return err
		}
		linger = atomic.LoadUint64(&lt.thread().msg.Linger)
		t.Logf("the stub thread lingers %d ticks after %d blocks of %v (and %d late)", linger, c.timely, long, c.late)
		if linger > deepSleepTimeout {
			return fmt.Errorf("the stub thread lingers %d ticks after %d blocks of %v; want %d", linger, c.timely, long, deepSleepTimeout)
		}
		return nil
	})
}

// TestHandoffOpensBeforeTheSentrySees checks that the stub thread of a
// context opens its handoff before the Sentry can see the context's system
// call. A Sentry that polls for the context handles a short call in less time
// than the thread takes to reach its spin: one that found the handoff closed
// left the context to the queue, for any thread to take, and the contexts of
// a process's threads went round its stub threads, at twice the CPU time a
// call.
func TestHandoffOpensBeforeTheSentrySees(t *testing.T) {
	if runtime.NumCPU() < 3 {
		t.Skip("the Sentry, the stub thread and the test's sampler each need a CPU")
	}
	const (
		calls = 2000
		tries = 3
	)
	violated := 0
	for try := 1; try <= tries; try++ {
		lt := newLingerTest(t)
		open, closed, err := sampleHandoffs(lt, calls)
		// The context counts as awake until it is released (see tryLinger).
		lt.pctx.Release()
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("try %d of %d: the handoff was open for %d and closed for %d of %d system calls that the Sentry had yet to give back", try, tries, open, closed, open+closed)
		if closed != 0 {
			// A thread that another active thread left spare closes the
			// handoff at once.
			violated++
			continue
		}
		if open >= calls/50 {
			return
		}
	}
	if violated == 0 {
		t.Skipf("the sampler caught fewer than %d of %d system calls before the Sentry gave them back in all %d tries: the host kept it from its CPU", calls/50, calls, tries)
	}
	t.Errorf("the handoff was closed for system calls that the Sentry had yet to give back in %d of %d tries; want none", violated, tries)
}

// TestHeldHandoffKeepsTheCount checks that a stub thread that gives its
// context back with its handoff held keeps the context's count of active
// contexts, which the context handed back to it takes over, and drops it as it
// stops spinning: no round trip leaves the count off by one.
func TestHeldHandoffKeepsTheCount(t *testing.T) {
	const calls = 2000
	lt := newLingerTest(t)
	q := lt.sp.contextQueue
	held := 0
	for i := 0; i < calls; i++ {
		lt.call(0)
		// The Sentry has the context, and its thread spins for it.
		th := lt.thread()
		before := atomic.LoadUint32(&th.msg.Handoff)
		n := atomic.LoadUint32(&q.numActiveContexts)
		after := atomic.LoadUint32(&th.msg.Handoff)
		if before != sysmsg.HandoffHeld || after != sysmsg.HandoffHeld {
			continue
		}
		held++
		if n != 1 {
			t.Fatalf("call %d: %d active contexts while the stub thread holds its handoff for the only context; want 1", i, n)
		}
	}
	t.Logf("the handoff was held after %d of %d calls", held, calls)
	// The context, released, is not handed back: its thread stops spinning
	// for it, and drops its count.
	lt.pctx.Release()
	for deadline := time.Now().Add(5 * time.Second); ; {
		n := atomic.LoadUint32(&q.numActiveContexts)
		if n == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d active contexts 5s after the only context was released; want 0", n)
		}
		runtime.Gosched()
	}
}

// sampleHandoffs makes calls system calls of lt's context, which the Sentry
// takes at once, while a sampler reads the handoff of the thread that ran the
// context once a call, before the Sentry gives the context back; and returns
// how many times it found the handoff open, and closed.
func sampleHandoffs(lt *lingerTest, calls int) (uint64, uint64, error) {
	sc := lt.pctx.sharedContext.Load()
	var stop atomic.Bool
	var open, closed atomic.Uint64
	sampled := make(chan struct{})
	go func() {
		defer close(sampled)
		for !stop.Load() {
			// The Sentry resets the time once it took the call, as it
			// measures the round trip.
			changed := atomic.LoadUint64(&sc.shared.StateChangedTime)
			if changed == stateChangedReset {
				continue
			}
			// The thread opens the handoff only with the fast path on.
			if sc.shared.State.Get() == sysmsg.ContextStateNone || !lt.sp.contextQueue.fastPathEnabled() {
				continue
			}
			tid := atomic.LoadUint32(&sc.shared.LastThreadID)
			if tid >= uint32(len(lt.sp.stubThreads)) {
				continue
			}
			th := lt.sp.stubThreads[tid].Load()
			if th == nil {
				continue
			}
			h := atomic.LoadUint32(&th.msg.Handoff)
			age := uint64(cputicks()) - changed
			if sc.shared.State.Get() == sysmsg.ContextStateNone || atomic.LoadUint64(&sc.shared.StateChangedTime) != changed {
				continue // The Sentry gave the context back meanwhile.
			}
			// A thread that the Sentry kept waiting for as long as it spins
			// closed the handoff, as where the host keeps the Sentry from
			// its CPU.
			if age > deepSleepTimeout {
				continue
			}
			if h == sysmsg.HandoffClosed {
				closed.Add(1)
			} else {
				open.Add(1)
			}
			for !stop.Load() && atomic.LoadUint64(&sc.shared.StateChangedTime) == changed {
			}
		}
	}()
	var err error
	for i := 0; i < calls && err == nil; i++ {
		// The context stays awake: its thread is not spare, and spins for
		// it with the handoff open until the Sentry hands it back.
		fastpath.stubFastPathEnabled.Store(true)
		fastpath.sentryFastPathEnabled.Store(true)
		sc.roundTrip = int64(selfPollTimeout / 2)
		if err = switchApp(pkgcontext.Background(), lt.pctx, lt.mm, lt.ac); err != nil {
			err = fmt.Errorf("Switch failed after %d system calls: %w", i, err)
		} else if sysno := lt.ac.SyscallNo(); sysno != unix.SYS_GETPID {
			err = fmt.Errorf("unexpected syscall %d after %d system calls", sysno, i)
		}
		lt.ac.SetReturn(0)
	}
	stop.Store(true)
	<-sampled
	return open.Load(), closed.Load(), err
}

func TestSpinningQueueLayout(t *testing.T) {
	newSystrapTest(t)
	queueStart := stubContextQueueRegion + stubContextQueueRegionLen
	if stubSpinningThreadQueueAddr < queueStart || stubSpinningThreadQueueAddr+sysmsg.SpinningQueueMemSize > stubContextRegion {
		t.Errorf("spinning queue %#x not in [%#x, %#x)", stubSpinningThreadQueueAddr, queueStart, stubContextRegion)
	}
}

// children returns the number of this process's children, and how many of
// them are zombies.
func children(t *testing.T) (int, int) {
	t.Helper()
	stats, err := filepath.Glob("/proc/[0-9]*/stat")
	if err != nil {
		t.Fatal(err)
	}
	self := strconv.Itoa(os.Getpid())
	var n, zombies int
	for _, path := range stats {
		data, err := os.ReadFile(path)
		if err != nil {
			continue // Exited meanwhile.
		}
		// The fields after the parenthesized command: state, then ppid.
		fields := strings.Fields(string(data[bytes.LastIndexByte(data, ')')+1:]))
		if len(fields) < 2 || fields[1] != self {
			continue
		}
		n++
		if fields[0] == "Z" {
			zombies++
		}
	}
	return n, zombies
}

// mappings returns how many memory mappings this process has.
func mappings(t *testing.T) int {
	t.Helper()
	data, err := os.ReadFile("/proc/self/maps")
	if err != nil {
		t.Fatal(err)
	}
	return len(strings.Split(strings.TrimSpace(string(data)), "\n"))
}

// The pool keeps a bounded number of released subprocesses: the stubs of the
// others are killed and reaped. The Sentry reaches the memory it shares with
// stubs through its own mapping of their memory file, not a mapping for each
// stub, of which the host allows a process only so many.
func TestPoolDestroysExcessSubprocesses(t *testing.T) {
	s, err := New(platform.Options{DisableSyscallPatching: true, DisableFastPath: true})
	if err != nil {
		t.Fatalf("failed to create Systrap platform: %v", err)
	}
	const excess = 16
	before := mappings(t)
	ases := make([]platform.AddressSpace, maxAvailableSubprocesses+excess)
	for i := range ases {
		if ases[i], err = s.NewAddressSpace(); err != nil {
			t.Fatalf("NewAddressSpace %d: %v", i, err)
		}
	}
	if added := mappings(t) - before; added > len(ases)/8 {
		t.Errorf("%d subprocesses added %d mappings to the Sentry", len(ases), added)
	}
	stubs, _ := children(t)
	for _, as := range ases {
		as.Release()
	}
	globalPool.mu.Lock()
	pooled := len(globalPool.available)
	globalPool.mu.Unlock()
	if pooled != maxAvailableSubprocesses {
		t.Errorf("pooled %d subprocesses, want %d", pooled, maxAvailableSubprocesses)
	}
	var left, zombies int
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if left, zombies = children(t); left <= stubs-excess && zombies == 0 {
			break
		}
	}
	if left > stubs-excess || zombies != 0 {
		t.Errorf("%d children, %d of them zombies, after destroying %d of %d stubs", left, zombies, excess, stubs)
	}
}

// Each address space's stub process counts against its family's memory limit
// as more of the host's memory than the 155 KiB that a stub held, with its
// page tables, the kernel stacks of its two threads and its other kernel
// objects (see stubHostBytes).
func TestAddressSpacesCountTheirStubs(t *testing.T) {
	var p platform.Platform = &Systrap{}
	h, ok := p.(platform.AddressSpaceHostMemory)
	if !ok {
		t.Fatal("Systrap does not count the host's memory that its address spaces hold")
	}
	if got := h.AddressSpaceHostBytes(); got < 192<<10 {
		t.Errorf("AddressSpaceHostBytes() = %d, want 192 KiB at least, more than a stub's 155 KiB", got)
	}
}

// ReleaseCaches destroys every subprocess that the pool keeps for reuse,
// whose stubs are killed and reaped, and reports whether it kept any.
func TestReleaseCachesDestroysPooledSubprocesses(t *testing.T) {
	s, err := New(platform.Options{DisableSyscallPatching: true, DisableFastPath: true})
	if err != nil {
		t.Fatalf("failed to create Systrap platform: %v", err)
	}
	ases := make([]platform.AddressSpace, 8)
	for i := range ases {
		if ases[i], err = s.NewAddressSpace(); err != nil {
			t.Fatalf("NewAddressSpace %d: %v", i, err)
		}
	}
	for _, as := range ases {
		as.Release()
	}
	globalPool.mu.Lock()
	pooled := len(globalPool.available)
	globalPool.mu.Unlock()
	if pooled < len(ases) {
		t.Fatalf("pooled %d subprocesses, want %d at least", pooled, len(ases))
	}
	stubs, _ := children(t)
	if !s.ReleaseCaches() {
		t.Fatalf("ReleaseCaches reports no subprocess kept, with %d pooled", pooled)
	}
	globalPool.mu.Lock()
	left := len(globalPool.available)
	globalPool.mu.Unlock()
	if left != 0 {
		t.Errorf("the pool keeps %d subprocesses after ReleaseCaches", left)
	}
	var running, zombies int
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if running, zombies = children(t); running <= stubs-pooled && zombies == 0 {
			break
		}
	}
	if running > stubs-pooled || zombies != 0 {
		t.Errorf("%d children, %d of them zombies, after destroying the %d pooled of %d stubs", running, zombies, pooled, stubs)
	}
	if s.ReleaseCaches() {
		t.Error("ReleaseCaches reports subprocesses kept, with none pooled")
	}
}
