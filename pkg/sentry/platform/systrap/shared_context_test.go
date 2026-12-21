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
	"io"
	"os"
	"os/exec"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/hostsyscall"
	"gvisor.dev/gvisor/pkg/pool"
	"gvisor.dev/gvisor/pkg/sentry/arch"
	"gvisor.dev/gvisor/pkg/sentry/platform/systrap/sysmsg"
)

// startStuckChild starts a child process that never responds
// as a stand-in for a stub process.
func startStuckChild() (*exec.Cmd, error) {
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), childEnv+"=stuck")
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("cannot start stuck child: %w", err)
	}
	return cmd, nil
}

func stopChild(cmd *exec.Cmd) {
	cmd.Process.Kill()
	cmd.Wait()
}

func newTestSharedContext(t *testing.T) *sharedContext {
	t.Helper()

	cmd, err := startStuckChild()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stopChild(cmd) })
	return newChildSharedContext(cmd.Process.Pid)
}

func newChildSharedContext(pid int) *sharedContext {
	threadID := uint32(1)
	child := &thread{tgid: int32(pid), tid: int32(pid)}
	queue := &contextQueue{}
	queue.init()
	atomic.AddUint32(&queue.end, 1)
	s := &subprocess{
		contextQueue: queue,
		dispatcher:   &dispatchers[0].fastPathDispatcher,
		syscallThread: &syscallThread{
			thread: child,
		},
		sysmsgThreads: map[uint32]*sysmsgThread{
			threadID: {thread: child},
		},
	}
	s.syscallThread.subproc = s
	shared := &sysmsg.ThreadContext{}
	shared.Init(threadID)
	atomic.StoreUint64(&shared.AckedTime, 1)
	return &sharedContext{
		subprocess: s,
		shared:     shared,
	}
}

func TestSleepOnStateStuckContext(t *testing.T) {
	sc := newTestSharedContext(t)

	err := sc.sleepOnStateWithTimeout(sysmsg.ContextStateNone, 15*time.Millisecond, 10*time.Millisecond)
	if !errors.Is(err, errStuckContext) {
		t.Fatalf("sleepOnStateWithTimeout got error %v, want %v", err, errStuckContext)
	}
}

func TestSleepOnStateStuckContextWhenStubIsGone(t *testing.T) {
	sc := newTestSharedContext(t)

	missing := &thread{tgid: 1 << 30, tid: 1 << 30}
	sc.subprocess.sysmsgThreads[1].thread = missing

	err := sc.sleepOnStateWithTimeout(sysmsg.ContextStateNone, time.Second, 10*time.Millisecond)
	if !errors.Is(err, errStubThreadGone) {
		t.Fatalf("sleepOnStateWithTimeout got error %v, want %v", err, errStubThreadGone)
	}
}

func TestSleepOnStateRepeatedInterruptsStillStuck(t *testing.T) {
	sc := newTestSharedContext(t)

	// Interrupts are resent on every checkup wakeup. The resends must not
	// push the stuck deadline out.
	start := time.Now()
	err := sc.sleepOnStateWithTimeout(sysmsg.ContextStateNone, 30*time.Millisecond, 5*time.Millisecond)
	if !errors.Is(err, errStuckContext) {
		t.Fatalf("sleepOnStateWithTimeout got error %v, want %v", err, errStuckContext)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("stuck context detection took %v, want under 1s", elapsed)
	}
}

func TestSleepOnStateRecoveredContext(t *testing.T) {
	sc := newTestSharedContext(t)

	stateChanged := make(chan struct{})
	go func() {
		for atomic.LoadUint32(&sc.shared.Interrupt) == 0 {
			time.Sleep(time.Millisecond)
		}
		sc.setState(sysmsg.ContextStateSyscall)
		close(stateChanged)
	}()

	err := sc.sleepOnStateWithTimeout(sysmsg.ContextStateNone, 5*time.Millisecond, 10*time.Millisecond)
	<-stateChanged
	if err != nil {
		t.Fatalf("sleepOnStateWithTimeout got error %v, want nil", err)
	}
}

func TestSleepOnStateHostStall(t *testing.T) {
	readyRead, readyWrite, err := os.Pipe()
	if err != nil {
		t.Fatalf("cannot create pipe: %v", err)
	}
	defer readyRead.Close()
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), childEnv+"=hoststall")
	cmd.ExtraFiles = []*os.File{readyWrite}
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err = cmd.Start()
	readyWrite.Close()
	if err != nil {
		t.Fatalf("cannot start child: %v", err)
	}
	defer cmd.Process.Kill()
	if _, err := io.ReadAll(readyRead); err != nil {
		t.Fatalf("cannot wait for child readiness: %v", err)
	}
	time.Sleep(100 * time.Millisecond)
	if err := cmd.Process.Signal(unix.SIGSTOP); err != nil {
		t.Fatalf("cannot stop child: %v", err)
	}
	time.Sleep(hostStallThreshold * 2)
	if err := cmd.Process.Signal(unix.SIGCONT); err != nil {
		t.Fatalf("cannot continue child: %v", err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("child failed: %v\n%s", err, out.String())
	}
}

// hostStallChild waits on a context whose stub thread responds shortly after
// the host stall ends.
// Closes FD 3 once it is about to wait.
func hostStallChild() error {
	unix.CloseOnExec(3)
	cmd, err := startStuckChild()
	if err != nil {
		return err
	}
	defer stopChild(cmd)
	sc := newChildSharedContext(cmd.Process.Pid)
	go func() {
		for last := time.Now(); ; {
			time.Sleep(10 * time.Millisecond)
			now := time.Now()
			if now.Sub(last) > hostStallThreshold {
				break
			}
			last = now
		}
		time.Sleep(100 * time.Millisecond)
		sc.setState(sysmsg.ContextStateSyscall)
	}()
	os.NewFile(3, "marker").Close()
	if err := sc.sleepOnStateWithTimeout(sysmsg.ContextStateNone, 500*time.Millisecond, time.Second); err != nil {
		return fmt.Errorf("sleepOnStateWithTimeout got error %v, want nil", err)
	}
	return nil
}

func TestSleepOnStateDeadSubprocess(t *testing.T) {
	sc := newTestSharedContext(t)
	sc.subprocess.dead.Store(true)

	err := sc.sleepOnState(sysmsg.ContextStateNone)
	if !errors.Is(err, errDeadSubprocess) {
		t.Fatalf("sleepOnState got error %v, want %v", err, errDeadSubprocess)
	}
}

func TestWaitOnStateDeadSubprocess(t *testing.T) {
	sc := newTestSharedContext(t)
	sc.subprocess.dead.Store(true)

	err := sc.subprocess.waitOnState(sc, invalidThreadID, false)
	if !errors.Is(err, errDeadSubprocess) {
		t.Fatalf("waitOnState got error %v, want %v", err, errDeadSubprocess)
	}
}

// TestWaitOnStateKicksNoThreadForHandedOffContext checks that waitOnState
// kicks a stub thread for a queued context, but not for one that handOff
// gave a stub thread, which alone can take it.
func TestWaitOnStateKicksNoThreadForHandedOffContext(t *testing.T) {
	sc := newTestSharedContext(t)
	s := sc.subprocess
	q := s.contextQueue
	// A context is active, and no stub thread: waitOnState kicks one, of
	// the one the subprocess has.
	atomic.StoreUint32(&q.numActiveContexts, 1)
	s.numSysmsgThreads = 1
	for _, handedOff := range []bool{false, true} {
		atomic.StoreUint32(&q.numThreadsToWakeup, 0)
		// The stub gave the context back already.
		sc.setState(sysmsg.ContextStateSyscall)
		if err := s.waitOnState(sc, invalidThreadID, handedOff); err != nil {
			t.Fatalf("handedOff %t: waitOnState: %v", handedOff, err)
		}
		if kicked := atomic.LoadUint32(&q.numThreadsToWakeup) != 0; kicked == handedOff {
			t.Errorf("handedOff %t: waitOnState kicked a stub thread: %t, want %t", handedOff, kicked, !handedOff)
		}
	}
}

// TestWakeAnySleeper checks that wakeAnySleeper wakes the thread that went to
// sleep last and still sleeps, else any that sleeps, by claiming its bit and
// incrementing its wake_seq, and wakes nobody whose bit is clear or who is not
// a thread of the subprocess.
func TestWakeAnySleeper(t *testing.T) {
	sc := newTestSharedContext(t)
	s := sc.subprocess
	q := s.contextQueue
	// Threads 1, 2 and 40 exist; 1 and 2 went to sleep, 2 last, and 3,
	// whose bit is set, does not exist.
	s.stubThreads = make([]atomic.Pointer[sysmsgThread], 64)
	msgs := make(map[uint32]*sysmsg.Msg)
	for _, tid := range []uint32{1, 2, 40} {
		msgs[tid] = &sysmsg.Msg{}
		s.stubThreads[tid].Store(&sysmsgThread{msg: msgs[tid]})
	}
	for _, tid := range []uint32{1, 2, 3} {
		q.setSleeper(tid)
	}
	atomic.StoreUint32(&q.recentSleepers[0], 1)
	atomic.StoreUint32(&q.recentSleepers[1], 2)
	atomic.StoreUint32(&q.recentSleepers[2], ^uint32(0))
	atomic.StoreUint32(&q.recentSleeperIdx, 3)
	woken := func() []uint32 {
		var tids []uint32
		for _, tid := range []uint32{1, 2, 40} {
			if atomic.LoadUint32(&msgs[tid].WakeSeq) != 0 {
				tids = append(tids, tid)
				atomic.StoreUint32(&msgs[tid].WakeSeq, 0)
			}
		}
		return tids
	}

	for _, want := range []uint32{2, 1} {
		if !s.wakeAnySleeper() {
			t.Fatalf("wakeAnySleeper woke nobody, want thread %d", want)
		}
		if got := woken(); len(got) != 1 || got[0] != want {
			t.Errorf("wakeAnySleeper woke threads %v, want [%d]", got, want)
		}
		if q.claimSleeper(want) {
			t.Errorf("thread %d still has its bit after its wake", want)
		}
	}
	if s.wakeAnySleeper() {
		t.Errorf("wakeAnySleeper woke threads %v, of which none sleeps", woken())
	}

	// A thread that sleeps, but not among the last that went to sleep.
	q.setSleeper(40)
	if !s.wakeAnySleeper() {
		t.Fatalf("wakeAnySleeper woke nobody, want thread 40")
	}
	if got := woken(); len(got) != 1 || got[0] != 40 {
		t.Errorf("wakeAnySleeper woke threads %v, want [40]", got)
	}

	// A context left to thread 2, which does not sleep: wakeSysmsgThread
	// leaves it to any thread, and wakes thread 1.
	q.setSleeper(1)
	atomic.StoreUint32(&sc.shared.WakeThreadID, 2)
	atomic.StoreUint32(&q.numThreadsToWakeup, 0)
	s.wakeSysmsgThread(sc, 2)
	if got := woken(); len(got) != 1 || got[0] != 1 {
		t.Errorf("wakeSysmsgThread woke threads %v, want [1]", got)
	}
	if got := atomic.LoadUint32(&sc.shared.WakeThreadID); got != invalidThreadID {
		t.Errorf("wakeSysmsgThread left the context to thread %#x, want any", got)
	}
	if got := atomic.LoadUint32(&q.numThreadsToWakeup); got != 1 {
		t.Errorf("wakeSysmsgThread requested %d threads, want 1", got)
	}
}

// TestResetSleepers checks that resetSleepers sets the bits of the
// subprocess's threads, and clears the others.
func TestResetSleepers(t *testing.T) {
	sc := newTestSharedContext(t)
	s := sc.subprocess
	q := s.contextQueue
	// The last application cleared the bit of thread 1, and set others.
	q.setSleeper(0)
	q.setSleeper(maxStubSleepers - 1)
	s.resetSleepers()
	if !q.claimSleeper(1) {
		t.Errorf("thread 1 has no bit")
	}
	for i := range q.sleepers {
		if w := atomic.LoadUint32(&q.sleepers[i]); w != 0 {
			t.Errorf("sleepers[%d] = %#x, want 0", i, w)
		}
	}
}

func TestKickSysmsgThreadDeadSubprocess(t *testing.T) {
	sc := newTestSharedContext(t)
	sc.subprocess.dead.Store(true)

	if sc.subprocess.kickSysmsgThread() {
		t.Fatalf("kickSysmsgThread got true, want false when subprocess is dead")
	}
}

func TestWithAliveRLockDeadSubprocess(t *testing.T) {
	s := &subprocess{}
	s.dead.Store(true)

	called := false
	err := s.withAliveRLock(func() error {
		called = true
		return nil
	})
	if !errors.Is(err, errDeadSubprocess) {
		t.Fatalf("withAliveRLock got error %v, want %v", err, errDeadSubprocess)
	}
	if called {
		t.Fatalf("withAliveRLock executed callback when dead")
	}
}

func TestSyscallDeadSubprocess(t *testing.T) {
	s := &subprocess{}
	s.dead.Store(true)

	if _, err := s.syscall(unix.SYS_MMAP); !errors.Is(err, errDeadSubprocess) {
		t.Fatalf("syscall got error %v, want %v", err, errDeadSubprocess)
	}
}

func TestCreateSysmsgThreadDeadSubprocess(t *testing.T) {
	s := &subprocess{}
	s.dead.Store(true)

	if err := s.createSysmsgThread(); !errors.Is(err, errDeadSubprocess) {
		t.Fatalf("createSysmsgThread got error %v, want %v", err, errDeadSubprocess)
	}
}

func TestReleaseDeadSubprocessDecRefs(t *testing.T) {
	sc := newTestSharedContext(t)
	s := sc.subprocess
	s.subprocessRefs.InitRefs()
	s.dead.Store(true)

	released := false
	// Set ref count to 1 and verify DecRef fires.
	s.DecRef(func() {
		released = true
	})
	if !released {
		t.Fatalf("expected subprocess to be released")
	}
}

func TestThreadWaitStoppedWhenSignaled(t *testing.T) {
	sc := newTestSharedContext(t)
	child := sc.subprocess.syscallThread.thread
	child.kill()

	_, err := child.wait(stopped)
	if !errors.Is(err, errDeadSubprocess) {
		t.Fatalf("wait(stopped) got error %v, want %v", err, errDeadSubprocess)
	}
}

func TestThreadWaitECHILD(t *testing.T) {
	missing := &thread{tgid: 1 << 30, tid: 1 << 30}
	_, err := missing.wait(stopped)
	if !errors.Is(err, unix.ECHILD) {
		t.Fatalf("wait(stopped) got error %v, want %v", err, unix.ECHILD)
	}
}

func TestThreadSyscallDeadThread(t *testing.T) {
	missing := &thread{tgid: 1 << 30, tid: 1 << 30}
	var regs arch.Registers
	_, err := missing.syscall(&regs)
	if !errors.Is(err, unix.ESRCH) {
		t.Fatalf("syscall got error %v, want %v", err, unix.ESRCH)
	}
}

func TestSysmsgThreadInitDeadThread(t *testing.T) {
	addr, errno := hostsyscall.RawSyscall6(
		unix.SYS_MMAP,
		0,
		hostarch.PageSize,
		unix.PROT_READ|unix.PROT_WRITE,
		unix.MAP_PRIVATE|unix.MAP_ANONYMOUS,
		0, 0)
	if errno != 0 {
		t.Fatalf("mmap failed: %v", errno)
	}
	defer hostsyscall.RawSyscallErrno(unix.SYS_MUNMAP, addr, hostarch.PageSize, 0)

	st := &sysmsgThread{
		thread: &thread{tgid: 1 << 30, tid: 1 << 30},
	}
	if err := st.init(addr, addr); !errors.Is(err, unix.ESRCH) {
		t.Fatalf("sysmsgThread.init got error %v, want %v", err, unix.ESRCH)
	}
}

func TestCreateSysmsgThreadDeadClone(t *testing.T) {
	s := &subprocess{
		requests:        make(chan any, 1),
		sysmsgStackPool: pool.Pool{Start: 0, Limit: 1},
	}
	id, ok := s.sysmsgStackPool.Get()
	if !ok {
		t.Fatalf("failed to allocate stack ID")
	}
	go func() {
		req := (<-s.requests).(requestThread)
		req.thread <- &thread{
			tgid:          1 << 30,
			tid:           1 << 30,
			sysmsgStackID: id,
		}
	}()

	if err := s.createSysmsgThread(); err == nil {
		t.Fatalf("createSysmsgThread succeeded, want error")
	}
	if _, ok := s.sysmsgStackPool.Get(); !ok {
		t.Fatalf("expected sysmsgStackID to be returned to pool on failure")
	}
}

func TestSyscallThreadKillMarksSubprocessDead(t *testing.T) {
	sc := newTestSharedContext(t)
	s := sc.subprocess

	s.syscallThread.kill()
	if !s.dead.Load() {
		t.Fatalf("expected subprocess to be marked dead after syscallThread.kill()")
	}
	if err := s.createSysmsgThread(); !errors.Is(err, errDeadSubprocess) {
		t.Fatalf("createSysmsgThread got error %v, want %v", err, errDeadSubprocess)
	}
	req := requestThread{thread: make(chan *thread, 1)}
	s.handlePtraceSyscallRequest(req)
	if got := <-req.thread; got != nil {
		t.Fatalf("handlePtraceSyscallRequest got %v, want nil when subprocess is dead", got)
	}
}

func TestInitSyscallThreadPoolExhausted(t *testing.T) {
	s := &subprocess{
		sysmsgStackPool: pool.Pool{Start: 0, Limit: 0},
	}
	p := &thread{tgid: 1 << 30, tid: 1 << 30}
	if err := s.initSyscallThread(p, false); err == nil {
		t.Fatalf("initSyscallThread succeeded when pool was exhausted, want error")
	}
}

// TestPollState checks when the goroutine of a context polls the state of the
// context itself, and for how long.
func TestPollState(t *testing.T) {
	initSleepTimeouts()
	defer fastpath.sentryFastPathEnabled.Store(fastpath.sentryFastPathEnabled.Load())
	fastpath.sentryFastPathEnabled.Store(true)
	defer fastpath.nrMaxAwakeStubThreads.Store(fastpath.nrMaxAwakeStubThreads.Load())
	fastpath.nrMaxAwakeStubThreads.Store(1)
	defer func(cpus uint32) { selfPollCPUs = cpus }(selfPollCPUs)
	selfPollCPUs = 4
	// The context is acked: pollState kicks no stub thread.
	sc := newChildSharedContext(os.Getpid())
	s := sc.subprocess
	queue := func(roundTrip int64) {
		sc.setState(sysmsg.ContextStateNone)
		sc.startWaitingTS = cputicks()
		sc.roundTrip = roundTrip
	}

	// Another context waits in the subprocess's dispatcher.
	defer s.dispatcher.waiting.Store(s.dispatcher.waiting.Load())
	s.dispatcher.waiting.Store(true)

	// The stub gave the context back fast the last time: the goroutine
	// polls for twice as long before it waits through the dispatcher.
	rt := int64(selfPollTimeout / 4)
	queue(rt)
	sc.polledSince = 1
	s.pollState(sc)
	if waited := cputicks() - sc.startWaitingTS; waited < 2*rt {
		t.Errorf("pollState returned after %d ticks, want at least %d", waited, 2*rt)
	}
	if sc.polledSince != 0 {
		t.Errorf("polledSince = %d after the goroutine went on to wait through the dispatcher, want 0", sc.polledSince)
	}

	// The stub took longer a few round trips before: the goroutine polls for
	// twice as long as that.
	queue(rt / 4)
	sc.roundTripPeak = rt
	s.pollState(sc)
	if waited := cputicks() - sc.startWaitingTS; waited < 2*rt {
		t.Errorf("pollState returned after %d ticks with a peak round trip of %d, want at least %d", waited, rt, 2*rt)
	}
	sc.roundTripPeak = 0

	// The stub gives it back while the goroutine polls.
	queue(rt)
	sc.setState(sysmsg.ContextStateSyscall)
	s.pollState(sc)
	if sc.polledSince == 0 {
		t.Errorf("polledSince = 0 after the goroutine polled the state itself")
	}

	// After selfPollYield, the goroutine lets others run, and starts over.
	sc.polledSince = cputicks() - 2*int64(selfPollYield)
	queue(rt)
	sc.setState(sysmsg.ContextStateSyscall)
	before := cputicks()
	s.pollState(sc)
	if sc.polledSince < before {
		t.Errorf("polledSince = %d after the goroutine yielded, want at least %d", sc.polledSince, before)
	}

	// The goroutine polls if the stub took less than selfPollAlone, with or
	// without other contexts in the dispatcher, even if the dispatcher woke
	// it.
	sc.dispatcherWoke = true
	for _, waiting := range []bool{false, true} {
		s.dispatcher.waiting.Store(waiting)
		queue(int64(selfPollAlone / 2))
		sc.setState(sysmsg.ContextStateSyscall)
		sc.polledSince = 0
		s.pollState(sc)
		if sc.polledSince == 0 {
			t.Errorf("polledSince = 0 after a fast stub, other contexts in the dispatcher: %t; want the goroutine to have polled", waiting)
		}
	}

	// The goroutine does not poll if the stub was slow the last time, or
	// took no time yet, if the Sentry fast path is off, or if the awake
	// contexts' threads need all CPUs; nor, if the stub took longer than
	// selfPollAlone, if the dispatcher woke it or no other context waits
	// there.
	for _, c := range []struct {
		name           string
		roundTrip      int64
		fastPath       bool
		awake          uint32
		dispatcherWoke bool
		waiting        bool
	}{
		{"slow stub", int64(selfPollTimeout) + 1, true, 1, false, true},
		{"no round trip yet", 0, true, 1, false, true},
		{"Sentry fast path off", rt, false, 1, false, true},
		{"as many awake contexts as CPUs", rt, true, 4, false, true},
		{"woken by the dispatcher", rt, true, 1, true, true},
		{"no other context in the dispatcher", rt, true, 1, false, false},
	} {
		fastpath.sentryFastPathEnabled.Store(c.fastPath)
		fastpath.nrMaxAwakeStubThreads.Store(c.awake)
		sc.dispatcherWoke = c.dispatcherWoke
		s.dispatcher.waiting.Store(c.waiting)
		queue(c.roundTrip)
		sc.setState(sysmsg.ContextStateSyscall)
		sc.polledSince = 1
		s.pollState(sc)
		if sc.polledSince != 0 {
			t.Errorf("%s: polledSince = %d, want 0: the goroutine waits through the dispatcher", c.name, sc.polledSince)
		}
	}
}

// TestPollStateOwnDispatcher checks that the goroutine of a context whose stub
// took longer than selfPollAlone polls only if other contexts wait in its
// subprocess's dispatcher: contexts of other subprocesses, which wait in
// other dispatchers, do not count.
func TestPollStateOwnDispatcher(t *testing.T) {
	initSleepTimeouts()
	defer fastpath.sentryFastPathEnabled.Store(fastpath.sentryFastPathEnabled.Load())
	fastpath.sentryFastPathEnabled.Store(true)
	defer fastpath.nrMaxAwakeStubThreads.Store(fastpath.nrMaxAwakeStubThreads.Load())
	fastpath.nrMaxAwakeStubThreads.Store(1)
	defer func(cpus uint32) { selfPollCPUs = cpus }(selfPollCPUs)
	selfPollCPUs = 4
	defer func(d []paddedDispatcher) { dispatchers = d }(dispatchers)
	initDispatchers(16)
	sc := newChildSharedContext(os.Getpid())
	s := sc.subprocess
	s.dispatcher = &dispatchers[1].fastPathDispatcher
	rt := int64(selfPollTimeout / 4)
	for _, c := range []struct {
		name  string
		own   bool
		other bool
		polls bool
	}{
		{name: "contexts wait in another subprocess's dispatcher", own: false, other: true, polls: false},
		{name: "contexts wait in the subprocess's dispatcher", own: true, other: false, polls: true},
	} {
		dispatchers[1].waiting.Store(c.own)
		dispatchers[0].waiting.Store(c.other)
		sc.setState(sysmsg.ContextStateSyscall)
		sc.startWaitingTS = cputicks()
		sc.roundTrip = rt
		sc.dispatcherWoke = false
		sc.polledSince = 0
		s.pollState(sc)
		if polled := sc.polledSince != 0; polled != c.polls {
			t.Errorf("%s: the goroutine polled: %t, want %t", c.name, polled, c.polls)
		}
	}
}

// TestDispatchers checks how many dispatchers a sandbox has, one for each 8
// CPUs that it may use and one at least, and that subprocesses take them in
// turn.
func TestDispatchers(t *testing.T) {
	defer func(d []paddedDispatcher) { dispatchers = d }(dispatchers)
	for _, c := range []struct {
		cpus uint32
		want int
	}{
		{cpus: 1, want: 1},
		{cpus: 8, want: 1},
		{cpus: 15, want: 1},
		{cpus: 16, want: 2},
		{cpus: 64, want: 8},
	} {
		initDispatchers(c.cpus)
		if len(dispatchers) != c.want {
			t.Errorf("initDispatchers(%d) made %d dispatchers, want %d", c.cpus, len(dispatchers), c.want)
		}
	}

	initDispatchers(32)
	taken := make(map[*fastPathDispatcher]int)
	for i := 0; i < 2*len(dispatchers); i++ {
		taken[nextDispatcher()]++
	}
	for i := range dispatchers {
		if n := taken[&dispatchers[i].fastPathDispatcher]; n != 2 {
			t.Errorf("%d subprocesses took dispatcher %d %d times, want 2", 2*len(dispatchers), i, n)
		}
	}
}

// TestWaitOnStateUsesSubprocessDispatcher checks that the goroutine of a
// context waits through its subprocess's dispatcher.
func TestWaitOnStateUsesSubprocessDispatcher(t *testing.T) {
	initSleepTimeouts()
	defer func(d []paddedDispatcher) { dispatchers = d }(dispatchers)
	initDispatchers(16)
	sc := newChildSharedContext(os.Getpid())
	sc.sync.Init()
	s := sc.subprocess
	own := &dispatchers[1].fastPathDispatcher
	s.dispatcher = own
	// Another context waits in the subprocess's dispatcher, whose goroutine
	// runs it: the context's goroutine waits there to be woken.
	own.mu.Lock()
	own.nr = 1
	own.waiting.Store(true)
	own.mu.Unlock()
	sc.setState(sysmsg.ContextStateNone)
	done := make(chan error, 1)
	go func() {
		done <- s.waitOnState(sc, invalidThreadID, true /* handedOff */)
	}()

	deadline := time.Now().Add(10 * time.Second)
	for {
		own.mu.Lock()
		joined := own.nr == 2
		if joined {
			// As the round of the dispatcher that finds the context
			// given back.
			own.entrants.Remove(sc)
			own.nr = 0
			own.waiting.Store(false)
		}
		own.mu.Unlock()
		if joined {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the goroutine of the context did not wait through its subprocess's dispatcher")
		}
		time.Sleep(time.Millisecond)
	}
	sc.setState(sysmsg.ContextStateSyscall)
	sc.sync.Receiver().Notify(sharedContextReady)
	if err := <-done; err != nil {
		t.Errorf("waitOnState: %v", err)
	}
}

// TestPollBudget checks how long the goroutine of a context polls its state
// after a round trip: twice the peak of round trips, if its subprocess has at
// most peakContexts awake contexts, else twice the round trip; and at most
// selfPollTimeout.
func TestPollBudget(t *testing.T) {
	initSleepTimeouts()
	sc := newChildSharedContext(os.Getpid())
	s := sc.subprocess
	defer atomic.StoreUint32(&s.contextQueue.numAwakeContexts, atomic.LoadUint32(&s.contextQueue.numAwakeContexts))
	// Even, so that twice half of it is itself.
	rt := int64(selfPollTimeout/8) &^ 1
	for _, c := range []struct {
		name   string
		awake  uint32
		rt     int64
		peak   int64
		budget uint64
	}{
		{"one context, no peak", 1, rt, 0, uint64(2 * rt)},
		{"one context, a peak", 1, rt / 2, rt, uint64(2 * rt)},
		{"as many contexts as peakContexts, a peak", peakContexts, rt / 2, rt, uint64(2 * rt)},
		{"more contexts than peakContexts, a peak", peakContexts + 1, rt / 2, rt, uint64(rt)},
		{"more contexts than peakContexts, no peak", peakContexts + 1, rt, 0, uint64(2 * rt)},
		{"one context, a long peak", 1, rt, int64(selfPollTimeout), selfPollTimeout},
		{"one context, a long round trip", 1, int64(selfPollTimeout), 0, selfPollTimeout},
	} {
		atomic.StoreUint32(&s.contextQueue.numAwakeContexts, c.awake)
		sc.roundTripPeak = c.peak
		if got := s.pollBudget(sc, c.rt); got != c.budget {
			t.Errorf("%s: pollBudget = %d after a round trip of %d with a peak of %d, want %d", c.name, got, c.rt, c.peak, c.budget)
		}
	}
}

// dispatcherWaiters returns how many contexts wait in the first dispatcher,
// which test subprocesses take.
func dispatcherWaiters() int {
	d := &dispatchers[0].fastPathDispatcher
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.nr
}

// TestWaitOnStateRemembersDispatcherShare checks that waitOnState remembers
// whether the goroutine of the context came to share its processor with the
// dispatcher: pollState keeps such a goroutine from polling for a slow stub.
func TestWaitOnStateRemembersDispatcherShare(t *testing.T) {
	initSleepTimeouts()
	defer fastpath.sentryFastPathEnabled.Store(fastpath.sentryFastPathEnabled.Load())
	fastpath.sentryFastPathEnabled.Store(true)
	// The dispatcher does not leave the contexts to the slow path while the
	// test waits to give them back.
	defer func(timeout uint64) { deepSleepTimeout = timeout }(deepSleepTimeout)
	deepSleepTimeout = 1 << 62
	// The contexts are acked: no stub thread is kicked for them. The
	// dispatcher notifies their goroutines through sync.
	a, b := newTestSharedContext(t), newTestSharedContext(t)
	a.sync.Init()
	b.sync.Init()
	// wait has the goroutine of sc wait for the stub to give sc back, which
	// it has not yet, through the dispatcher: the stub never took sc.
	wait := func(sc *sharedContext) chan error {
		sc.setState(sysmsg.ContextStateNone)
		done := make(chan error, 1)
		go func() {
			done <- sc.subprocess.waitOnState(sc, invalidThreadID, false)
		}()
		return done
	}
	// waiters waits until n contexts wait in the dispatcher.
	waiters := func(n int, dones ...chan error) {
		t.Helper()
		for dispatcherWaiters() != n {
			for _, done := range dones {
				select {
				case err := <-done:
					t.Fatalf("waitOnState returned before the stub gave the context back: %v", err)
				default:
				}
			}
			time.Sleep(time.Microsecond)
		}
	}
	// back has the stub give sc back, and waits for its goroutine.
	back := func(sc *sharedContext, done chan error) {
		t.Helper()
		sc.setState(sysmsg.ContextStateSyscall)
		if err := <-done; err != nil {
			t.Fatalf("waitOnState: %v", err)
		}
	}

	// Alone in the dispatcher, the goroutine runs it itself, on its own
	// processor, and leaves it to no other.
	da := wait(a)
	waiters(1, da)
	back(a, da)
	if a.dispatcherWoke {
		t.Errorf("dispatcherWoke = true after the goroutine ran the dispatcher alone")
	}

	// The goroutine of b runs the dispatcher, whose round wakes a's.
	db := wait(b)
	waiters(1, db)
	da = wait(a)
	waiters(2, da, db)
	back(a, da)
	if !a.dispatcherWoke {
		t.Errorf("dispatcherWoke = false after another goroutine's round of the dispatcher woke the goroutine")
	}
	back(b, db)
	if b.dispatcherWoke {
		t.Errorf("dispatcherWoke = true after the goroutine ran the dispatcher, which it left to no other")
	}

	// The goroutine of a runs the dispatcher, and hands it on to b's.
	da = wait(a)
	waiters(1, da)
	db = wait(b)
	waiters(2, da, db)
	back(a, da)
	if !a.dispatcherWoke {
		t.Errorf("dispatcherWoke = false after the goroutine handed the dispatcher on")
	}
	back(b, db)
	if !b.dispatcherWoke {
		t.Errorf("dispatcherWoke = false after the dispatcher was handed on to the goroutine")
	}

	// The stub gave the context back already.
	if err := a.subprocess.waitOnState(a, invalidThreadID, false); err != nil {
		t.Fatalf("waitOnState: %v", err)
	}
	if a.dispatcherWoke {
		t.Errorf("dispatcherWoke = true after a wait that ended without the dispatcher")
	}
}

// TestRoundTripPeak checks that waitOnState keeps the peak of the round trips
// of a context: it rises to a longer round trip at once, and falls an eighth
// of the way to a shorter one.
func TestRoundTripPeak(t *testing.T) {
	initSleepTimeouts()
	sc := newTestSharedContext(t)
	s := sc.subprocess
	// trip has the stub give the context back rt ticks after the Sentry
	// queued it.
	trip := func(rt int64) {
		t.Helper()
		sc.startWaitingTS = cputicks() - rt
		atomic.StoreUint64(&sc.shared.StateChangedTime, uint64(sc.startWaitingTS+rt))
		sc.setState(sysmsg.ContextStateSyscall)
		if err := s.waitOnState(sc, invalidThreadID, false); err != nil {
			t.Fatalf("waitOnState: %v", err)
		}
		if sc.roundTrip != rt {
			t.Fatalf("roundTrip = %d, want %d", sc.roundTrip, rt)
		}
	}
	for _, c := range []struct {
		rt, peak int64
	}{
		{800, 800},
		{80, 800 - (800-80)/8},
		{80, 710 - (710-80)/8},
		{1000, 1000},
		{1000, 1000},
	} {
		trip(c.rt)
		if sc.roundTripPeak != c.peak {
			t.Errorf("roundTripPeak = %d after a round trip of %d, want %d", sc.roundTripPeak, c.rt, c.peak)
		}
	}
}

// TestMayPollTakesTurns checks that, where only some awake contexts may poll,
// about as many poll in every turn, and every context polls in about as many
// turns as any other.
func TestMayPollTakesTurns(t *testing.T) {
	defer func(cpus uint32) { selfPollCPUs = cpus }(selfPollCPUs)
	selfPollCPUs = 64
	const (
		awake = 48
		turns = 300
	)
	// Their stub threads leave 16 CPUs to poll on: a third of the awake
	// contexts poll in every turn, and every context in a third of turns.
	contexts := make([]sharedContext, awake)
	for i := range contexts {
		// Whichever contexts were made before.
		seq := uint32(i) + 1000
		contexts[i].pollSlot = (seq * pollSlotStep) & 0xffff
	}
	polls := make([]int, awake)
	for turn := uint64(1 << 40); turn < 1<<40+turns; turn++ {
		n := 0
		for i := range contexts {
			if contexts[i].mayPollIn(turn, awake) {
				polls[i]++
				n++
			}
		}
		if n < 15 || n > 18 {
			t.Errorf("turn %d: %d contexts may poll, want 15 to 18", turn, n)
		}
	}
	for i, n := range polls {
		if n < 95 || n > 105 {
			t.Errorf("context %d may poll in %d turns of %d, want 95 to 105", i, n, turns)
		}
	}

	// With as many CPUs as their stub threads need and more, all may poll.
	defer fastpath.nrMaxAwakeStubThreads.Store(fastpath.nrMaxAwakeStubThreads.Load())
	fastpath.nrMaxAwakeStubThreads.Store(selfPollCPUs / 2)
	for i := range contexts {
		if !contexts[i].mayPoll() {
			t.Errorf("context %d may not poll with %d awake contexts and %d CPUs", i, selfPollCPUs/2, selfPollCPUs)
		}
	}
}
