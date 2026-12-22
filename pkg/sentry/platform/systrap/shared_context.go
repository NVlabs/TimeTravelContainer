// Copyright 2023 The gVisor Authors.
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
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/hostsyscall"
	"gvisor.dev/gvisor/pkg/log"
	"gvisor.dev/gvisor/pkg/sentry/platform"
	"gvisor.dev/gvisor/pkg/sentry/platform/systrap/sysmsg"
	"gvisor.dev/gvisor/pkg/syncevent"
)

const (
	ackReset          uint64 = 0
	stateChangedReset uint64 = 0
)

// sharedContext is an abstraction for interactions that the sentry has to
// perform with memory shared between it and the stub threads used for contexts.
//
// Any access to shared memory should most likely have a getter/setter through
// this struct. This is due to the following reasons:
//   - The memory needs to be read or modified atomically because there is no
//     (trusted) synchronization between the sentry and the stub processes.
//   - Data read from shared memory may require validation before it can be used.
type sharedContext struct {
	contextEntry

	// subprocess is the subprocess that this sharedContext instance belongs to.
	subprocess *subprocess
	// contextID is the ID corresponding to the sysmsg.ThreadContext memory slot
	// that is used for this sharedContext.
	contextID uint32
	// shared is the handle to the shared memory that the sentry task go-routine
	// reads from and writes to.
	// NOTE: Using this handle directly without a getter from this function should
	//       most likely be avoided due to concerns listed above.
	shared *sysmsg.ThreadContext

	// sync is used by the context go-routine to wait for events from the
	// dispatcher.
	sync           syncevent.Waiter
	startWaitingTS int64
	kicked         bool
	// The task associated with the context fell asleep.
	sleeping bool
	// placementID is the shared.PlacementID the Sentry last wrote.
	placementID uint32
	// roundTrip is how long, in cputicks, the stub took to give the context
	// back the last time, from startWaitingTS to its state change; 0 if
	// unknown.
	roundTrip int64
	// roundTripPeak is how long, in cputicks, the stub took to give the
	// context back at most of late: it rises to a longer round trip at once,
	// and falls an eighth of the way to a shorter one. A process whose
	// system calls take turns, as one that sends a signal, waits for one,
	// and returns from its handler does, has round trips of different
	// lengths in turn: the last one alone tells little of the next.
	roundTripPeak int64
	// ran is how long, in cputicks, the context last ran in the stub thread
	// that took it, from the thread's ack to its state change, or 0 if
	// unknown: see subprocess.handOff.
	ran int64
	// latencyStripe is the stripe of latencies the context records in.
	latencyStripe uint32
	// polledSince is when the goroutine of the context last let other
	// goroutines run on its processor, if it has polled the state of the
	// context itself since, or 0.
	polledSince int64
	// dispatcherWoke is whether the goroutine of the context, the last time
	// it waited for the stub, came to share its processor with the
	// dispatcher: if a round of the dispatcher that another goroutine ran
	// woke it, or if it ran the dispatcher and handed it on to a goroutine
	// that waits, which runs next on its processor. See
	// subprocess.pollState.
	dispatcherWoke bool
	// pollSlot, in [0, 1<<16), places the context among awake contexts
	// for whether its goroutine may poll: see mayPollIn.
	pollSlot uint32
}

// String returns the ID of this shared context.
func (sc *sharedContext) String() string {
	return strconv.Itoa(int(sc.contextID))
}

const (
	// sharedContextReady indicates that a context has new events.
	sharedContextReady = syncevent.Set(1 << iota)
	// sharedContextKicked indicates that a new stub thread should be woken up.
	sharedContextKicked
	// sharedContextSlowPath indicates that a context has to be waited for in the
	// slow path.
	sharedContextSlowPath
	// sharedContextDispatch indicates that a context go-routine has to start the wait loop.
	sharedContextDispatch
)

func (s *subprocess) getSharedContext() (*sharedContext, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dead.Load() {
		return nil, errDeadSubprocess
	}

	id, ok := s.threadContextPool.Get()
	if !ok {
		return nil, fmt.Errorf("subprocess has too many active tasks (%d); failed to create a new one", maxGuestContexts)
	}
	s.contextsUsed = max(s.contextsUsed, id+1)
	s.IncRef()
	// Contexts of different subprocesses share IDs.
	seq := contextSeq.Add(1)
	sc := sharedContext{
		subprocess:    s,
		contextID:     uint32(id),
		shared:        s.getThreadContextFromID(id),
		latencyStripe: seq % latencyStripes,
		pollSlot:      (seq * pollSlotStep) & 0xffff,
	}
	sc.shared.Init(invalidThreadID)
	sc.sync.Init()
	sc.sleeping = true

	return &sc, nil
}

func (sc *sharedContext) release() {
	if sc == nil {
		return
	}
	if !sc.sleeping {
		sc.subprocess.decAwakeContexts()
	}
	sc.subprocess.threadContextPool.Put(uint64(sc.contextID))
	sc.subprocess.DecRef(sc.subprocess.release)
}

func (sc *sharedContext) isActiveInSubprocess(s *subprocess) bool {
	if sc == nil {
		return false
	}
	return sc.subprocess == s
}

func (sc *sharedContext) interruptStub() (*thread, error) {
	if sc.subprocess.dead.Load() {
		return nil, errDeadSubprocess
	}
	// If this context is not being worked on right now we need to mark it as
	// interrupted so the next executor does not start working on it.
	atomic.StoreUint32(&sc.shared.Interrupt, 1)
	// Read ThreadID exactly once to avoid TOCTOU — the guest can modify
	// shared memory between reads.
	threadID := atomic.LoadUint32(&sc.shared.ThreadID)
	if threadID == invalidThreadID {
		return nil, errNoStubThread
	}
	s := sc.subprocess
	s.sysmsgThreadsMu.RLock()
	defer s.sysmsgThreadsMu.RUnlock()
	sysmsgThread, ok := s.sysmsgThreads[threadID]
	if !ok {
		// This is either an invalidThreadID or another garbage value; either way we
		// don't know which thread to interrupt; best we can do is mark the context.
		return nil, errNoStubThread
	}

	t := sysmsgThread.thread
	errno := hostsyscall.RawSyscallErrno(unix.SYS_TGKILL, uintptr(t.tgid), uintptr(t.tid), uintptr(platform.SignalInterrupt))
	switch errno {
	case 0:
		return t, nil
	case unix.ESRCH:
		return t, errStubThreadGone
	default:
		panic(fmt.Sprintf("failed to interrupt the child process %d: %v", t.tid, errno))
	}
}

// killSubprocess marks the subprocess dead and kills its syscall thread.
func (sc *sharedContext) killSubprocess() {
	sc.subprocess.kill()
}

// NotifyInterrupt implements interrupt.Receiver.NotifyInterrupt.
func (sc *sharedContext) NotifyInterrupt() {
	t, err := sc.interruptStub()
	if err == errStubThreadGone {
		sc.subprocess.syscallThread.thread.Warningf("Cannot interrupt stub thread %sas it no longer exists; killing syscall thread.", *t.loadLogPrefix())
		sc.killSubprocess()
	}
}

func (sc *sharedContext) state() sysmsg.ContextState {
	return sc.shared.State.Get()
}

func (sc *sharedContext) setState(state sysmsg.ContextState) {
	sc.shared.State.Set(state)
}

func (sc *sharedContext) setInterrupt() {
	atomic.StoreUint32(&sc.shared.Interrupt, 1)
}

func (sc *sharedContext) clearInterrupt() {
	atomic.StoreUint32(&sc.shared.Interrupt, 0)
}

func (sc *sharedContext) setFPStateChanged() {
	atomic.StoreUint64(&sc.shared.FPStateChanged, 1)
}

func (sc *sharedContext) threadID() uint32 {
	return atomic.LoadUint32(&sc.shared.ThreadID)
}

func (sc *sharedContext) lastThreadID() uint32 {
	return atomic.LoadUint32(&sc.shared.LastThreadID)
}

// EnableSentryFastPath indicates that the polling mode is enabled for the
// Sentry. It has to be called before putting the context into the context queue.
func (sc *sharedContext) enableSentryFastPath() {
	atomic.StoreUint32(&sc.shared.SentryFastPath, 1)
}

// DisableSentryFastPath indicates that the polling mode for the sentry is
// disabled for the Sentry.
func (sc *sharedContext) disableSentryFastPath() {
	atomic.StoreUint32(&sc.shared.SentryFastPath, 0)
}

func (sc *sharedContext) isAcked() bool {
	return atomic.LoadUint64(&sc.shared.AckedTime) != ackReset
}

// getAckedTimeDiff returns the time difference between when this context was
// put into the context queue, and when this context was acked by a stub thread.
// Precondition: must be called after isAcked() == true.
//
//go:nosplit
func (sc *sharedContext) getAckedTimeDiff() cpuTicks {
	ackedAt := atomic.LoadUint64(&sc.shared.AckedTime)
	if ackedAt < uint64(sc.startWaitingTS) {
		log.Infof("likely memory tampering detected: found a condition where ackedAt (%d) < startWaitingTS (%d)", ackedAt, uint64(sc.startWaitingTS))
		return 0
	}
	return cpuTicks(ackedAt - uint64(sc.startWaitingTS))
}

// getStateChangedTimeDiff returns the time difference between the time the
// context state got changed by a stub thread, and now.
//
//go:nosplit
func (sc *sharedContext) getStateChangedTimeDiff() cpuTicks {
	changedAt := atomic.LoadUint64(&sc.shared.StateChangedTime)
	now := uint64(cputicks())
	if now < changedAt {
		log.Infof("likely memory tampering detected: found a condition where now (%d) < changedAt (%d)", now, changedAt)
		return 0
	}
	return cpuTicks(now - changedAt)
}

// stubRoundTrip returns how long, in cputicks, the stub took to give the
// context back, from when the Sentry queued it, or 0 if that is unknown.
func (sc *sharedContext) stubRoundTrip() int64 {
	// The stub writes the time, in memory the application can write.
	changedAt := atomic.LoadUint64(&sc.shared.StateChangedTime)
	if changedAt == stateChangedReset || changedAt < uint64(sc.startWaitingTS) {
		return 0
	}
	return int64(changedAt - uint64(sc.startWaitingTS))
}

// stubRan returns how long, in cputicks, the context ran in the stub thread
// that took it, from the thread's ack to its state change, or 0 if that is
// unknown.
func (sc *sharedContext) stubRan() int64 {
	// The stub writes the times, in memory the application can write.
	ackedAt := atomic.LoadUint64(&sc.shared.AckedTime)
	changedAt := atomic.LoadUint64(&sc.shared.StateChangedTime)
	if ackedAt == ackReset || changedAt == stateChangedReset || ackedAt < uint64(sc.startWaitingTS) || changedAt < ackedAt {
		return 0
	}
	return int64(changedAt - ackedAt)
}

// mayPoll returns whether the goroutine of ctx may poll the state of the
// context itself (see subprocess.pollState): the goroutine of a context that
// polls keeps a CPU busy beside the context's stub thread, and of the awake
// contexts, the goroutines of only so many poll that the host CPUs suffice
// for them and for the threads of all, in turns: see mayPollIn.
func (sc *sharedContext) mayPoll() bool {
	awake := fastpath.nrMaxAwakeStubThreads.Load()
	if awake >= selfPollCPUs {
		return false
	}
	if 2*awake <= selfPollCPUs {
		// All may: see mayPollIn.
		return true
	}
	return sc.mayPollIn(uint64(cputicks())/selfPollTurn, awake)
}

// mayPollIn returns whether the goroutine of ctx may poll in turn, of awake
// contexts, fewer than selfPollCPUs: those of a share (selfPollCPUs-awake) /
// awake of them may. The slots of all contexts move by the same step every
// turn, so that every context polls in as many turns as any other, over a
// few: a context that polls makes its system calls faster than one that
// waits through the dispatcher.
func (sc *sharedContext) mayPollIn(turn uint64, awake uint32) bool {
	slot := (uint64(sc.pollSlot) + turn*pollSlotStep) & 0xffff
	return slot*uint64(awake) < uint64(selfPollCPUs-awake)<<16
}

func (sc *sharedContext) resetLatencyMeasures() {
	atomic.StoreUint64(&sc.shared.AckedTime, ackReset)
	atomic.StoreUint64(&sc.shared.StateChangedTime, stateChangedReset)
}

const (
	contextPreemptTimeout = 10 * time.Millisecond
	contextCheckupTimeout = 5 * time.Second
	stuckContextTimeout   = 30 * time.Second
	hostStallThreshold    = time.Second
)

var (
	errDeadSubprocess        = fmt.Errorf("subprocess died")
	errDeadSubprocessContext = &platform.ContextError{
		Err:   errDeadSubprocess,
		Errno: unix.ECHILD,
	}
	errNoStubThread   = fmt.Errorf("no stub thread to interrupt")
	errStubThreadGone = fmt.Errorf("stub thread does not exist")
	errStuckContext   = fmt.Errorf("systrap context is stuck")
)

func (sc *sharedContext) sleepOnState(state sysmsg.ContextState) error {
	err := sc.sleepOnStateWithTimeout(state, stuckContextTimeout, contextCheckupTimeout)
	switch err {
	case errStuckContext:
		log.TracebackAll(fmt.Sprintf("Systrap context is stuck; killing its subprocess. ThreadContext: %v", sc))
		sc.killSubprocess()
		return errDeadSubprocess
	case errStubThreadGone, errNoStubThread:
		log.Warningf("Stub thread no longer exists; killing subprocess. ThreadContext: %v", sc)
		sc.killSubprocess()
		return errDeadSubprocess
	}
	return err
}

func (sc *sharedContext) sleepOnStateWithTimeout(state sysmsg.ContextState, stuckTimeout, checkupTimeout time.Duration) error {
	sleep := contextPreemptTimeout
	timeout := unix.NsecToTimespec(sleep.Nanoseconds())
	interruptsSent := 0
	var now, deadline time.Time
	for sc.state() == state {
		if sc.subprocess.dead.Load() {
			return errDeadSubprocess
		}
		errno := sc.shared.SleepOnState(state, &timeout)
		if errno == 0 && sc.state() != state {
			return nil
		}
		if errno != 0 && errno != unix.ETIMEDOUT {
			panic(fmt.Sprintf("error waiting for state: %v", errno))
		}
		// The clock is read only on wakeups that do not end the wait, so
		// the stuck timeout starts at the first such wakeup.
		prev := now
		now = time.Now()
		if prev.IsZero() {
			deadline = now.Add(stuckTimeout)
		} else if stall := now.Sub(prev) - sleep; stall > hostStallThreshold {
			// Give the stub threads at least one checkup interval to
			// respond once the sandbox runs again.
			deadline = deadline.Add(stall)
			if checkupDeadline := now.Add(checkupTimeout); checkupDeadline.After(deadline) {
				deadline = checkupDeadline
			}
		}
		if errno == 0 {
			continue
		}
		if !sc.subprocess.alive() {
			return errDeadSubprocess
		}
		if interruptsSent > 0 && now.After(deadline) {
			// The context can recover between the futex timeout and here.
			if sc.state() != state {
				return nil
			}
			return errStuckContext
		}
		if !sc.isAcked() || sc.subprocess.contextQueue.isEmpty() {
			continue
		}
		if _, err := sc.interruptStub(); err != nil {
			if sc.state() != state {
				return nil
			}
			return err
		}
		if interruptsSent == 0 {
			// Guarantee a full checkup interval if the first interrupt was
			// sent close to the deadline.
			if checkupDeadline := now.Add(checkupTimeout); checkupDeadline.After(deadline) {
				deadline = checkupDeadline
			}
			sleep = checkupTimeout
			timeout = unix.NsecToTimespec(sleep.Nanoseconds())
		}
		interruptsSent++
	}
	return nil
}

type fastPathDispatcher struct {
	// list is used only from the loop method and so it isn't protected by
	// any lock.
	list contextList

	mu sync.Mutex

	// nr is the number of contexts in the queue.
	// +checklocks:mu
	nr int

	// waiting is whether nr is not zero, for goroutines that decide without
	// mu whether to wait through the dispatcher: see subprocess.pollState.
	// It is stored only when that changes: a store is a full barrier, in
	// the critical section of mu, which every waiting goroutine and every
	// round of the dispatcher takes. It has a cache line of its own: the
	// goroutines that read it at every switch would otherwise take mu's
	// from whoever holds mu.
	_       [hostarch.CacheLineSize]byte
	waiting atomic.Bool
	_       [hostarch.CacheLineSize]byte

	// entrants contains new contexts that haven't been added to `list` yet.
	// +checklocks:mu
	entrants contextList
}

// dispatchers are the dispatchers that the goroutines of contexts wait
// through: those of a subprocess's contexts through the one that the
// subprocess took when it was made (subprocess.dispatcher), as subprocesses
// take them in turn. A dispatcher wakes the goroutines of the contexts it
// finds given back on its own processor, and so handles their system calls
// as on one CPU: one for a whole sandbox held 64 processes calling getppid
// in pairs on a host of 64 CPUs to 0.61M pairs a second, where one for each
// 8 CPUs let them make 3.3M. The threads of one process share their
// process's, as before.
//
// There is one for each dispatcherCPUs CPUs that the sandbox may use, and
// one at least; initDispatchers makes them before any subprocess is made.
var dispatchers = make([]paddedDispatcher, 1)

// dispatcherCPUs is how many of the CPUs that a sandbox may use a dispatcher
// serves.
const dispatcherCPUs = 8

// dispatcherSeq counts the subprocesses made, for the dispatchers they take.
var dispatcherSeq atomic.Uint32

// paddedDispatcher is a fastPathDispatcher alone on its cache lines.
type paddedDispatcher struct {
	fastPathDispatcher
	_ [hostarch.CacheLineSize]byte
}

// initDispatchers makes a dispatcher for each dispatcherCPUs of cpus, the
// CPUs that the sandbox may use, and one at least. It must be called before
// any subprocess is made.
func initDispatchers(cpus uint32) {
	dispatchers = make([]paddedDispatcher, max(1, cpus/dispatcherCPUs))
}

// nextDispatcher returns the dispatcher that a subprocess made now takes:
// each in turn.
func nextDispatcher() *fastPathDispatcher {
	return &dispatchers[(dispatcherSeq.Add(1)-1)%uint32(len(dispatchers))].fastPathDispatcher
}

var (
	// contextSeq counts the contexts made.
	contextSeq atomic.Uint32

	// selfPollCPUs is the number of host CPUs the sandbox can use, for
	// mayPoll. It is set once, before any stub thread is created.
	selfPollCPUs uint32
)

const (
	// deepSleepTimeoutNS is the wall-clock duration after which both stub
	// threads and the dispatcher consider whether to stop polling. They need to
	// have elapsed this timeout twice in a row in order to stop, so the actual
	// timeout can be considered to be (deepSleepTimeoutNS*2). Falling asleep
	// after two shorter timeouts instead of one long timeout is done in order to
	// mitigate the effects of cputicks() inaccuracies.
	//
	// 20µs deep sleep means 40µs round trip, which matches the sentry<->stub
	// round trip in the pure deep sleep case.
	deepSleepTimeoutNS = uint64(20000)

	// handshakeTimeoutNS is the wall-clock duration after which the dispatcher
	// kicks a stub thread that hasn't acknowledged a context yet.
	handshakeTimeoutNS = uint64(500)

	// selfPollTimeoutNS is the longest the goroutine of a context polls the
	// context's state itself, rather than leave the context to the
	// dispatcher: see subprocess.pollState.
	selfPollTimeoutNS = uint64(10000)

	// selfPollAloneNS is the longest the stub may have taken to give a
	// context back for its goroutine to poll the context's state itself
	// when no other context waits in the dispatcher: see
	// subprocess.pollState.
	selfPollAloneNS = uint64(2000)

	// selfPollYieldNS is how long a goroutine that polls the state of its
	// context itself runs before it lets other goroutines run on its
	// processor.
	selfPollYieldNS = uint64(100000)

	// pollSlotStep spreads the pollSlots of contexts, and moves them every
	// turn: 40503 / (1<<16) is about the golden ratio's inverse, so that
	// any number of its multiples in a row, mod 1<<16, are about evenly
	// apart.
	pollSlotStep = 40503

	// selfPollTurnNS is how long the goroutines of the same contexts poll
	// before others' do, where only some may: see sharedContext.mayPoll.
	selfPollTurnNS = uint64(10000000)

	// wakePickyTimeoutNS is how long after the Sentry queued a context and
	// woke the sleeping stub thread that ran it last other stub threads
	// leave the context to that thread: about the time the host takes to
	// wake a thread. See sysmsg.ThreadContext.WakeThreadID.
	wakePickyTimeoutNS = uint64(30000)

	// placeRunNS is the least time a context of a subprocess with many stub
	// threads ran in its stub thread last for the Sentry to wake that
	// thread, asleep, for the context while another thread looks for one:
	// see subprocess.handOff.
	placeRunNS = uint64(50000)

	// peakContexts is the most awake contexts a subprocess may have for the
	// peak of its contexts' round trips to set how long their goroutines
	// poll: see subprocess.pollBudget. On a 64-CPU host whose L3 caches
	// each serve 8 cores, threads of one process calling getppid made 1.4
	// to 1.8 times as many calls with the peak at 4 and 6 threads, and 1.3
	// to 1.7 times as many without it at 8, 16 and 32 threads.
	peakContexts = 6
)

// deepSleepTimeout and handshakeTimeout are the deepSleepTimeoutNS and
// handshakeTimeoutNS durations expressed in cputicks() units (the values
// returned by the architecture's cycle counter: RDTSC on amd64, CNTVCT_EL0 on
// arm64).
//
// They are zero until initSleepTimeouts() computes them, which happens before
// any stub thread is created.
//
// The conversion is per-architecture because cputicks() advances at a
// platform-specific fixed rate, unrelated to the CPU clock and not an
// instruction/cycle counter: a ~GHz reference rate for the invariant TSC on
// amd64, and CNTFRQ_EL0 for CNTVCT_EL0 on arm64, which varies widely across
// parts -- from tens of MHz up to ~1GHz on newer cores. A single fixed tick
// count therefore cannot express the same duration across platforms.
var (
	deepSleepTimeout uint64
	handshakeTimeout uint64
	selfPollTimeout  uint64
	selfPollYield    uint64
	selfPollAlone    uint64
	selfPollTurn     uint64
	wakePickyTimeout uint64
	placeRun         uint64
)

// initSleepTimeouts converts deepSleepTimeoutNS and handshakeTimeoutNS from
// wall-clock durations into cputicks() units using the measured frequency of
// the cputicks() counter. It must be called once before any stub thread is
// created.
func initSleepTimeouts() {
	// cputicksFreq() always returns a non-zero, arch-appropriate frequency:
	// there is no meaningful cross-platform default, so each architecture is
	// responsible for its own fallback.
	freq := cputicksFreq()
	const nsPerSec = uint64(1000000000)
	deepSleepTimeout = max(1, freq*deepSleepTimeoutNS/nsPerSec)
	handshakeTimeout = max(1, freq*handshakeTimeoutNS/nsPerSec)
	selfPollTimeout = max(1, freq*selfPollTimeoutNS/nsPerSec)
	selfPollYield = max(1, freq*selfPollYieldNS/nsPerSec)
	selfPollAlone = max(1, freq*selfPollAloneNS/nsPerSec)
	selfPollTurn = max(1, freq*selfPollTurnNS/nsPerSec)
	wakePickyTimeout = max(1, freq*wakePickyTimeoutNS/nsPerSec)
	placeRun = max(1, freq*placeRunNS/nsPerSec)
}

// loop is processing contexts in the queue. Only one instance of it can be
// running, because it has exclusive access to the list.
//
// target is the context associated with the current go-routine. loop returns
// whether it handed the dispatcher on to the goroutine of another context
// that waits, which runs next on the processor of the current goroutine.
func (q *fastPathDispatcher) loop(target *sharedContext) bool {
	done := false
	processed := 0
	firstTimeout := false
	slowPath := false
	startedSpinning := cputicks()
	for {
		var ctx, next *sharedContext

		q.mu.Lock()
		if processed != 0 {
			q.nr -= processed
			if q.nr == 0 {
				q.waiting.Store(false)
			}
		}
		// Add new contexts to the list.
		q.list.PushBackList(&q.entrants)
		ctx = q.list.Front()
		q.mu.Unlock()

		if done {
			if ctx != nil {
				// Wake up the next go-routine to run the loop.
				ctx.sync.Receiver().Notify(sharedContextDispatch)
				return true
			}
			return false
		}

		slowPath = !fastpath.sentryFastPath() || slowPath
		processed = 0
		now := cputicks()
		for ctx = q.list.Front(); ctx != nil; ctx = next {
			next = ctx.Next()

			event := sharedContextReady
			if ctx.state() == sysmsg.ContextStateNone {
				if slowPath {
					event = sharedContextSlowPath
				} else if !ctx.kicked && uint64(now-ctx.startWaitingTS) > handshakeTimeout {
					if ctx.isAcked() {
						ctx.kicked = true
						continue
					}
					event = sharedContextKicked
				} else {
					continue
				}
			}
			processed++
			q.list.Remove(ctx)
			if ctx == target {
				done = true
			}
			ctx.sync.Receiver().Notify(event)
		}

		if processed != 0 {
			startedSpinning = now
			firstTimeout = false
		} else if !fastpath.usedSentryFastPath.Load() {
			fastpath.usedSentryFastPath.Store(true)
		}
		// If dispatcher has been spinning for too long, send this
		// dispatcher to sleep.
		if uint64(now-startedSpinning) > deepSleepTimeout {
			slowPath = firstTimeout
			firstTimeout = true
		}

		yield()
	}
}

// waitFor waits for an event of ctx through the dispatcher, which the
// goroutine runs itself if no other context waits. It returns the events,
// and whether the goroutine now shares its processor with the dispatcher: a
// goroutine that another goroutine's round of the dispatcher woke runs on
// that goroutine's processor, as does the goroutine that ctx's goroutine
// hands the dispatcher on to as it leaves.
func (q *fastPathDispatcher) waitFor(ctx *sharedContext) (syncevent.Set, bool) {
	events := syncevent.NoEvents

	q.mu.Lock()
	q.entrants.PushBack(ctx)
	q.nr++
	alone := q.nr == 1
	if alone {
		q.waiting.Store(true)
		events = sharedContextDispatch
	}
	q.mu.Unlock()

	shared := !alone
	for {
		if events&sharedContextDispatch != 0 {
			ctx.sync.Ack(sharedContextDispatch)
			if q.loop(ctx) {
				shared = true
			}
		}
		events = ctx.sync.WaitAndAckAll()
		if events&sharedContextDispatch == 0 {
			break
		}
		// Another goroutine's round of the dispatcher handed it on.
		shared = true
	}
	return events, shared
}
