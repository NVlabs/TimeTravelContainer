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

// TestSpareStubThreadLingers checks that the stub thread of a context whose
// task blocks in the Sentry for a few microseconds lingers for the context,
// spinning rather than sleeping, while its lingers find it: the context comes
// back to a thread that is awake, and the Sentry wakes none. A thread whose
// lingers find no context stops lingering, but for probes, one of which
// finds a context again and brings it back.
func TestSpareStubThreadLingers(t *testing.T) {
	if runtime.NumCPU() < 2 {
		t.Skip("a thread that spins for a context needs a CPU beside the Sentry's")
	}
	_, as, pctx, ac := newSystrapTest(t)
	mm := &testMemoryManager{as: as}
	ctx := pkgcontext.Background()

	// Turn the fast paths on, as the fast path monitor does when they pay.
	defer func(limit uint32, stub, sentry bool) {
		fastPathContextLimit = limit
		fastpath.stubFastPathEnabled.Store(stub)
		fastpath.sentryFastPathEnabled.Store(sentry)
	}(fastPathContextLimit, fastpath.stubFastPathEnabled.Load(), fastpath.sentryFastPathEnabled.Load())
	fastPathContextLimit = uint32(2 * maxSysmsgThreads)
	fastpath.stubFastPathEnabled.Store(true)
	fastpath.sentryFastPathEnabled.Store(true)

	sp := as.(*subprocess)
	// thread returns the stub thread that ran the context last.
	thread := func() *sysmsgThread {
		t.Helper()
		tid := pctx.sharedContext.Load().lastThreadID()
		th := sp.stubThreads[tid].Load()
		if th == nil {
			t.Fatalf("no stub thread %d", tid)
		}
		return th
	}
	// wakes returns how many times the Sentry has woken the subprocess's stub
	// threads.
	wakes := func() uint64 {
		var n uint64
		for i := range sp.stubThreads {
			if th := sp.stubThreads[i].Load(); th != nil {
				n += uint64(atomic.LoadUint32(&th.msg.WakeSeq))
			}
		}
		return n
	}
	// call runs the context to its next system call after its task blocked
	// in the Sentry for d, as one that waits in a system call does.
	call := func(d time.Duration) {
		t.Helper()
		pctx.PrepareSleep()
		for deadline := time.Now().Add(d); time.Now().Before(deadline); {
		}
		if err := switchApp(ctx, pctx, mm, ac); err != nil {
			t.Fatalf("Switch failed: %v", err)
		}
		if sysno := ac.SyscallNo(); sysno != unix.SYS_GETPID {
			t.Fatalf("unexpected syscall %d", sysno)
		}
		ac.SetReturn(0)
	}
	call(0)

	const (
		short = 2 * time.Microsecond
		long  = time.Millisecond
		calls = 200
	)
	w := wakes()
	for i := 0; i < calls; i++ {
		call(short)
	}
	n := wakes() - w
	t.Logf("the Sentry woke stub threads %d times for %d contexts back after %v", n, calls, short)
	if n >= calls/2 {
		t.Errorf("the Sentry woke stub threads %d times for %d contexts back after %v; want fewer than %d", n, calls, short, calls/2)
	}

	// Lingers through blocks of a millisecond find no context: the thread
	// stops lingering, and counts its chances to probe. (A thread of a
	// subprocess from the pool may have counted some already.)
	chances := atomic.LoadUint32(&thread().msg.LingerChances)
	blocks := 0
	for blocks < calls && atomic.LoadUint32(&thread().msg.LingerChances) == chances {
		call(long)
		blocks++
	}
	deficit := atomic.LoadUint32(&thread().msg.LingerDeficit)
	t.Logf("the stub thread stopped lingering after %d blocks of %v, deficit %d", blocks, long, deficit)
	if atomic.LoadUint32(&thread().msg.LingerChances) == chances {
		t.Fatalf("the stub thread lingered on through %d blocks of %v (deficit %d)", calls, long, deficit)
	}
	blocks = 0
	for blocks < calls && atomic.LoadUint32(&thread().msg.LingerDeficit) >= deficit {
		call(short)
		blocks++
	}
	d := atomic.LoadUint32(&thread().msg.LingerDeficit)
	t.Logf("the stub thread lingered again after %d blocks of %v, deficit %d", blocks, short, d)
	if d >= deficit {
		t.Errorf("the stub thread did not linger again in %d blocks of %v after it stopped (deficit %d)", calls, short, d)
	}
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
