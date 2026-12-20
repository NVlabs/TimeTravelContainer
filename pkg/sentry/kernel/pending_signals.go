// Copyright 2018 The gVisor Authors.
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

package kernel

import (
	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/atomicbitops"
	"gvisor.dev/gvisor/pkg/bits"
)

const (
	// stdSignalCap is the maximum number of instances of a given standard
	// signal that may be pending. ("[If] multiple instances of a standard
	// signal are delivered while that signal is currently blocked, then only
	// one instance is queued.") - signal(7)
	stdSignalCap = 1

	// legacyRTSignalCap is the maximum number of instances of a given
	// realtime signal that may be pending in a queue of a thread group whose
	// RLIMIT_SIGPENDING is 0/0. Elsewhere, as in Linux, RLIMIT_SIGPENDING
	// limits the signals queued to all of a user's tasks; see
	// Task.queueSignalLocked. Before the Sentry counted them, every sandbox
	// had that limit and this cap instead, so sandboxes restored from the
	// images of those builds keep them.
	legacyRTSignalCap = 32
)

// pendingSignals holds a collection of pending signals. The zero value of
// pendingSignals is a valid empty collection.
//
// +stateify savable
type pendingSignals struct {
	// signals contains all pending signals once a signal has been pending,
	// and is nil until then: most tasks and thread groups never have one
	// queued, and the queues of the 64 signals take 1.5 KiB.
	//
	// Note that signals is zero-indexed, but signal 1 is the first valid
	// signal, so signals[0] contains signals with signo 1 etc. This offset is
	// usually handled by using Signal.index().
	//
	// signals is protected by the signal mutex for the containing Task or
	// ThreadGroup.
	signals *[linux.SignalMaximum]pendingSignalQueue `state:".([]savedPendingSignal)"`

	// Bit i of pendingSet is set iff there is at least one signal with signo
	// i+1 pending.
	//
	// pendingSet is accessed using atomic memory operations, and is protected
	// by the signal mutex (such that reading pendingSet is safe if either the
	// signal mutex is locked or if atomic memory operations are used, while
	// writing pendingSet requires both).
	pendingSet atomicbitops.Uint64 `state:"manual"`
}

// pendingSignalQueue holds a pendingSignalList for a single signal number.
//
// +stateify savable
type pendingSignalQueue struct {
	pendingSignalList
	length int
}

// +stateify savable
type pendingSignal struct {
	// pendingSignalEntry links into a pendingSignalList.
	pendingSignalEntry
	*linux.SignalInfo

	// If timer is not nil, it is the IntervalTimer which sent this signal.
	timer *IntervalTimer

	// If uc is not nil, the signal is counted among the signals queued to
	// uc's user (UserCounters.sigPending) until it is dequeued or discarded,
	// or its task or thread group is released.
	//
	// uc and infoLost are saved with the signal, in savedPendingSignal.
	uc *UserCounters `state:"nosave"`

	// infoLost is true if the signal was sent while its user's queued
	// signals were at RLIMIT_SIGPENDING, so that it was queued without its
	// sender's information. Linux then marks the signal pending without
	// queueing anything, and a later instance of the signal that is queued
	// takes its place; see dequeueSpecific.
	infoLost bool `state:"nosave"`
}

// release stops counting ps among the signals queued to its user.
func (ps *pendingSignal) release() {
	if ps.uc != nil {
		ps.uc.sigPending.Add(-1)
		ps.uc = nil
	}
}

// enqueue enqueues the given signal, without counting it among its user's
// queued signals. enqueue returns true on success and false on failure (if the
// given signal is a standard one that is already pending, or a realtime one of
// which legacyRTSignalCap are).
//
// Preconditions: info represents a valid signal.
func (p *pendingSignals) enqueue(info *linux.SignalInfo, timer *IntervalTimer) bool {
	sig := linux.Signal(info.Signo)
	if n := p.count(sig); sig.IsStandard() {
		if n >= stdSignalCap {
			return false
		}
	} else if n >= legacyRTSignalCap {
		return false
	}
	p.push(&pendingSignal{SignalInfo: info, timer: timer})
	return true
}

// push queues ps after any other pending signals with its number.
//
// Preconditions: ps.SignalInfo represents a valid signal.
func (p *pendingSignals) push(ps *pendingSignal) {
	sig := linux.Signal(ps.Signo)
	if p.signals == nil {
		p.signals = new([linux.SignalMaximum]pendingSignalQueue)
	}
	q := &p.signals[sig.Index()]
	q.pendingSignalList.PushBack(ps)
	q.length++
	p.pendingSet.Store(p.pendingSet.RacyLoad() | uint64(linux.SignalSetOf(sig)))
}

// count returns the number of pending signals with number sig.
func (p *pendingSignals) count(sig linux.Signal) int {
	if p.signals == nil {
		return 0
	}
	return p.signals[sig.Index()].length
}

// releaseCounts stops counting the pending signals among the signals queued to
// their users, as Linux's flush_sigqueue() does when it releases a task or
// thread group.
func (p *pendingSignals) releaseCounts() {
	if p.signals == nil {
		return
	}
	for i := range p.signals {
		for ps := p.signals[i].pendingSignalList.Front(); ps != nil; ps = ps.Next() {
			ps.release()
		}
	}
}

// dequeue dequeues and returns any pending signal not masked by mask. If no
// unmasked signals are pending, dequeue returns nil.
func (p *pendingSignals) dequeue(mask linux.SignalSet) *linux.SignalInfo {
	// "Real-time signals are delivered in a guaranteed order. Multiple
	// real-time signals of the same type are delivered in the order they were
	// sent. If different real-time signals are sent to a process, they are
	// delivered starting with the lowest-numbered signal. (I.e., low-numbered
	// signals have highest priority.) By contrast, if multiple standard
	// signals are pending for a process, the order in which they are delivered
	// is unspecified. If both standard and real-time signals are pending for a
	// process, POSIX leaves it unspecified which is delivered first. Linux,
	// like many other implementations, gives priority to standard signals in
	// this case." - signal(7)
	lowestPendingUnblockedBit := bits.TrailingZeros64(p.pendingSet.RacyLoad() &^ uint64(mask))
	if lowestPendingUnblockedBit >= linux.SignalMaximum {
		return nil
	}
	return p.dequeueSpecific(linux.Signal(lowestPendingUnblockedBit + 1))
}

// anyFatalPending returns whether pendingSet (masked as dequeue(mask)
// would) contains any signal fatal by default: SIGKILL, or a
// SignalActionTerm signal still at SIG_DFL (SignalActionCore is
// deliberately excluded -- see below). Unlike dequeue, this scans every
// pending bit, not just the lowest, so a lower-numbered non-fatal signal
// can't hide a higher-numbered fatal one.
func anyFatalPending(pendingSet uint64, mask linux.SignalSet, actions map[linux.Signal]linux.SigAction) bool {
	set := pendingSet &^ uint64(mask)
	for set != 0 {
		sig := linux.Signal(bits.TrailingZeros64(set) + 1)
		if sig == linux.SIGKILL {
			return true
		}
		if act := actions[sig]; act.Handler == linux.SIG_DFL {
			switch computeAction(sig, act) {
			case SignalActionTerm:
				// Excludes core-dump signals (SIGQUIT etc.), which Linux defers
				// until thaw too.
				return true
			}
		}
		set &= set - 1
	}
	return false
}

func (p *pendingSignals) dequeueSpecific(sig linux.Signal) *linux.SignalInfo {
	if p.signals == nil {
		return nil
	}
	q := &p.signals[sig.Index()]
	ps := q.pendingSignalList.Front()
	if ps == nil {
		return nil
	}
	// A signal queued without its information is queued first, as no other
	// instance of its signal was pending (Task.queueSignalLocked). Like Linux's
	// kernel/signal.c:collect_signal(), deliver it only if no later instance
	// was queued since.
	if ps.infoLost && q.length > 1 {
		q.pendingSignalList.Remove(ps)
		q.length--
		ps = q.pendingSignalList.Front()
	}
	q.pendingSignalList.Remove(ps)
	q.length--
	if q.length == 0 {
		p.pendingSet.Store(p.pendingSet.RacyLoad() &^ uint64(linux.SignalSetOf(sig)))
	}
	ps.release()
	if ps.timer != nil {
		ps.timer.updateDequeuedSignalLocked(ps.SignalInfo)
	}
	return ps.SignalInfo
}

// discardSpecific causes all pending signals with number sig to be discarded.
func (p *pendingSignals) discardSpecific(sig linux.Signal) {
	if p.signals == nil {
		return
	}
	q := &p.signals[sig.Index()]
	for ps := q.pendingSignalList.Front(); ps != nil; ps = ps.Next() {
		ps.release()
		if ps.timer != nil {
			ps.timer.signalRejectedLocked()
		}
	}
	q.pendingSignalList.Reset()
	q.length = 0
	p.pendingSet.Store(p.pendingSet.RacyLoad() &^ uint64(linux.SignalSetOf(sig)))
}
