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

// CPU scheduling, real and fake.

import (
	"fmt"
	"math/rand/v2"
	"time"

	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/sentry/hostcpu"
	"gvisor.dev/gvisor/pkg/sentry/kernel/sched"
	"gvisor.dev/gvisor/pkg/sentry/ktime"
	"gvisor.dev/gvisor/pkg/sentry/usage"
)

// TaskGoroutineState is a coarse representation of the current execution
// status of a kernel.Task goroutine.
type TaskGoroutineState uint32

const (
	// TaskGoroutineNonexistent indicates that the task goroutine has either
	// not yet been created by Task.Start() or has returned from Task.run().
	// This must be the zero value for TaskGoroutineState.
	TaskGoroutineNonexistent TaskGoroutineState = iota

	// TaskGoroutineRunningSys indicates that the task goroutine is executing
	// sentry code.
	TaskGoroutineRunningSys

	// TaskGoroutineRunningApp indicates that the task goroutine is executing
	// application code.
	TaskGoroutineRunningApp

	// TaskGoroutineBlockedInterruptible indicates that the task goroutine is
	// blocked in Task.block(), and hence may be woken by Task.interrupt()
	// (e.g. due to signal delivery).
	TaskGoroutineBlockedInterruptible

	// TaskGoroutineBlockedUninterruptible indicates that the task goroutine is
	// stopped outside of Task.block() and Task.doStop(), and hence cannot be
	// woken by Task.interrupt().
	TaskGoroutineBlockedUninterruptible

	// TaskGoroutineStopped indicates that the task goroutine is blocked in
	// Task.doStop(). TaskGoroutineStopped is similar to
	// TaskGoroutineBlockedUninterruptible, but is a separate state to make it
	// possible to determine when Task.stop is meaningful.
	TaskGoroutineStopped
)

// gostateBits is the width of the `TaskGoroutineState` bits in `Task`'s
// `gostate` field. The remainder of the bits holds `Kernel.cpuClock`
// nanoseconds. With gostateBits = 3, this is enough for 73 years.
const gostateBits = 3

// TaskGoroutineState returns the current state of the task goroutine.
func (t *Task) TaskGoroutineState() TaskGoroutineState {
	return TaskGoroutineState(t.gostate.Load() & (1<<gostateBits - 1))
}

// ownTaskGoroutineState returns the current state of the task goroutine,
// without using an atomic load. This is appropriate to do when running on
// the task goroutine, since the task goroutine is the only writer.
//
// Preconditions: The caller must be running on the task goroutine.
func (t *Task) ownTaskGoroutineState() TaskGoroutineState {
	return TaskGoroutineState(t.gostate.RacyLoad() & (1<<gostateBits - 1))
}

// TaskGoroutineStateTime returns the current state of the task goroutine, and
// the value of Kernel.CPUClockNow() when that state was last updated or
// refreshed.
func (t *Task) TaskGoroutineStateTime() (state TaskGoroutineState, time ktime.Time) {
	v := t.gostate.Load()
	return TaskGoroutineState(v & (1<<gostateBits - 1)), ktime.FromNanoseconds(int64(v >> gostateBits))
}

// setGostate sets the task goroutine state, timestamped with the current
// `Kernel.cpuClock`.
//
// Preconditions: The caller must be running on the task goroutine.
func (t *Task) setGostate(state TaskGoroutineState) {
	// StoreRelaxed due to this being on the syscall hot path, and all readers
	// are expected to tolerate stale reads.
	t.gostate.StoreRelaxed(uint64(t.k.cpuClock.Load())<<gostateBits | uint64(state))
}

// Preconditions: The caller must be running on the task goroutine.
func (t *Task) accountTaskGoroutineEnter(state TaskGoroutineState) {
	if oldState := t.ownTaskGoroutineState(); oldState != TaskGoroutineRunningSys {
		panic(fmt.Sprintf("Task goroutine switching from state %v (expected %v) to %v", oldState, TaskGoroutineRunningSys, state))
	}
	t.setGostate(state)
	if state != TaskGoroutineRunningApp {
		// Task is blocking/stopping.
		t.k.decRunningTasks()
	}
	if state == TaskGoroutineBlockedUninterruptible {
		// Task is entering uninterruptible sleep.
		t.k.blockedTasks.Add(1)
	}
}

// Preconditions:
//   - The caller must be running on the task goroutine.
//   - The caller must be leaving a state indicated by a previous call to
//     t.accountTaskGoroutineEnter(state).
func (t *Task) accountTaskGoroutineLeave(state TaskGoroutineState) {
	if state != TaskGoroutineRunningApp {
		// Task is unblocking/continuing.
		t.k.incRunningTasks()
	}
	if state == TaskGoroutineBlockedUninterruptible {
		// Task is leaving uninterruptible sleep.
		t.k.blockedTasks.Add(-1)
	}
	if oldState := t.ownTaskGoroutineState(); oldState != state {
		panic(fmt.Sprintf("Task goroutine switching from state %v (expected %v) to %v", oldState, state, TaskGoroutineRunningSys))
	}
	t.setGostate(TaskGoroutineRunningSys)
}

// touchGostateTime refreshes the timestamp of the current task goroutine state.
//
// Preconditions: The caller must be running on the task goroutine.
func (t *Task) touchGostateTime() {
	t.setGostate(t.ownTaskGoroutineState())
}

// CPUClockNow returns the current value of the kernel CPU clock, which
// coarsely approximates wall time but is suspended when no tasks are running.
func (k *Kernel) CPUClockNow() ktime.Time {
	return ktime.FromNanoseconds(k.cpuClock.Load())
}

// UserCPUClock returns a clock measuring the CPU time the task has spent
// executing application code.
func (t *Task) UserCPUClock() ktime.Clock {
	return &t.appCPUClock
}

// CPUClock returns a clock measuring the CPU time the task has spent executing
// application and "kernel" code.
func (t *Task) CPUClock() ktime.Clock {
	return &t.appSysCPUClock
}

// UserCPUClock returns a ktime.Clock that measures the time that a thread
// group has spent executing.
func (tg *ThreadGroup) UserCPUClock() ktime.Clock {
	return &tg.appCPUClock
}

// CPUClock returns a ktime.Clock that measures the time that a thread group
// has spent executing, including sentry time.
func (tg *ThreadGroup) CPUClock() ktime.Clock {
	return &tg.appSysCPUClock
}

// CPUStats returns the CPU usage statistics of t.
func (t *Task) CPUStats() usage.CPUStats {
	// The CPU clock ticker advances t.appCPUClock before t.appSysCPUClock, so
	// it's possible for the former to transiently exceed the latter.
	appNS := t.appCPUClock.Now().Nanoseconds()
	appSysNS := t.appSysCPUClock.Now().Nanoseconds()
	sysNS := max(appSysNS-appNS, 0)
	return usage.CPUStats{
		UserTime:          time.Duration(appNS),
		SysTime:           time.Duration(sysNS),
		VoluntarySwitches: t.yieldCount.Load(),
	}
}

// CPUStats returns the combined CPU usage statistics of all past and present
// threads in tg.
func (tg *ThreadGroup) CPUStats() usage.CPUStats {
	// The CPU clock ticker advances tg.appCPUClock before tg.appSysCPUClock,
	// so it's possible for the former to transiently exceed the latter.
	appNS := tg.appCPUClock.Now().Nanoseconds()
	appSysNS := tg.appSysCPUClock.Now().Nanoseconds()
	sysNS := max(appSysNS-appNS, 0)
	return usage.CPUStats{
		UserTime:          time.Duration(appNS),
		SysTime:           time.Duration(sysNS),
		VoluntarySwitches: tg.yieldCount.Load(),
	}
}

// CPUStats returns the aggregate CPU usage statistics of all tasks in the
// kernel (including tasks that have since exited), as accumulated by the CPU
// clock ticker. It is used to implement the aggregate "cpu" line in
// /proc/stat.
func (k *Kernel) CPUStats() usage.CPUStats {
	// The CPU clock ticker advances userCPUClock before userSysCPUClock, so
	// it's possible for the former to transiently exceed the latter.
	userNS := k.userCPUClock.Load()
	userSysNS := k.userSysCPUClock.Load()
	sysNS := max(userSysNS-userNS, 0)
	return usage.CPUStats{
		UserTime: time.Duration(userNS),
		SysTime:  time.Duration(sysNS),
	}
}

// JoinedChildCPUStats implements the semantics of RUSAGE_CHILDREN: "Return
// resource usage statistics for all children of [tg] that have terminated and
// been waited for. These statistics will include the resources used by
// grandchildren, and further removed descendants, if all of the intervening
// descendants waited on their terminated children."
func (tg *ThreadGroup) JoinedChildCPUStats() usage.CPUStats {
	tg.pidns.owner.mu.RLock()
	defer tg.pidns.owner.mu.RUnlock()
	return tg.childCPUStats
}

func (k *Kernel) runCPUClockTicker() {
	defer func() {
		k.runningTasksMu.Lock()
		k.cpuClockTickerRunning = false
		k.cpuClockTickerStopCond.Broadcast()
		k.runningTasksMu.Unlock()
		close(k.cpuClockTickerDoneCh)
	}()
	// Storage reused between iterations of the main loop:
	var (
		allTasks []*Task
		incTasks = make([]*Task, k.applicationCores)
	)
	concurrencyCount := k.ConcurrencyCount()

	for {
		// Stop CPU clocks while nothing is running.
		if k.runningTasks.Load() == 0 {
			k.runningTasksMu.Lock()
			if k.runningTasks.Load() == 0 {
				k.cpuClockTickerRunning = false
				k.cpuClockTickerStopCond.Broadcast()
				select {
				case <-k.cpuClockTickerStopCh:
					k.runningTasksMu.Unlock()
					return
				default:
				}
				k.runningTasksCond.Wait()
				select {
				case <-k.cpuClockTickerStopCh:
					k.runningTasksMu.Unlock()
					return
				default:
				}
				// k.cpuClockTickerRunning was set to true by our waker
				// (Kernel.incRunningTasks()). For reasons described there, we must
				// process at least one CPU clock tick between calls to
				// k.runningTasksCond.Wait().
			}
			k.runningTasksMu.Unlock()
		}

		// Wait for the next CPU clock tick.
		select {
		case <-k.cpuClockTickTimer.C:
			k.cpuClockTickTimer.Reset(linux.ClockTick)
		case <-k.cpuClockTickerWakeCh:
			continue
		case <-k.cpuClockTickerStopCh:
			return
		}

		// Advance the "kernel CPU clock".
		k.cpuClock.Add(linux.ClockTick.Nanoseconds())

		// Advance CPU clocks. gVisor generally has no knowledge of when sentry
		// or application code is actually running on a CPU (due to Go and/or
		// host kernel scheduling, with significant variation between
		// platforms), so CPU clocks are approximated. We do so by choosing up
		// to applicationCores running tasks (randomly, using reservoir
		// sampling) and accounting a full CPU clock tick to each of those
		// tasks. The alternative would be to distribute CPU time evenly to all
		// running tasks, but:
		//
		// - If the CPU time per task is between 0 and 1 (nanoseconds), then
		// neither rounded value is desirable: 0 would cause all CPU clocks to
		// cease advancing, while 1 would cause the total CPU time accrued by
		// all tasks to exceed the number of claimed CPUs.
		//
		// - This would require us to mutate CPU clocks and check timers for
		// all running tasks and their thread groups, rather than only up to
		// applicationCores running tasks (and their thread groups).
		allTasks = k.tasks.Root.TasksAppend(allTasks)
		runningTasks := 0
		runningAppTasks := 0
		for _, t := range allTasks {
			state := t.TaskGoroutineState()
			if state == TaskGoroutineRunningApp {
				if t.stubSleeping() {
					// It sleeps, as a task blocked in the Sentry does.
					continue
				}
				runningAppTasks++
			} else if state != TaskGoroutineRunningSys {
				continue
			}
			if runningTasks < len(incTasks) {
				incTasks[runningTasks] = t
				runningTasks++
				continue
			}
			runningTasks++
			if i := rand.IntN(runningTasks); i < len(incTasks) {
				incTasks[i] = t
			}
		}
		preempt := runningAppTasks > concurrencyCount
		numIncTasks := min(runningTasks, len(incTasks))
		// Shuffle incTasks to ensure that if multiple tasks are in the same
		// thread group, then all are equally likely to be
		// ThreadGroup.app[Sys]CPUClockLast when a ThreadGroup CPU timer fires.
		rand.Shuffle(numIncTasks, func(i, j int) {
			incTasks[i], incTasks[j] = incTasks[j], incTasks[i]
		})
		// userTickInc counts ticks accounted as application (user) time;
		// userSysTickInc counts ticks accounted as application+sentry time.
		// These mirror the per-task appCPUClock and appSysCPUClock increments
		// below and feed the kernel-wide CPU time accumulators.
		var userTickInc, userSysTickInc int64
		for _, t := range incTasks[:numIncTasks] {
			switch t.TaskGoroutineState() {
			case TaskGoroutineRunningApp:
				t.appCPUClock.Add(linux.ClockTick)
				t.tg.appCPUClockLast.Store(t)
				t.tg.appCPUClock.Add(linux.ClockTick)
				userTickInc++
				if preempt {
					t.p.Preempt()
				}
				fallthrough
			case TaskGoroutineRunningSys:
				t.appSysCPUClock.Add(linux.ClockTick)
				t.tg.appSysCPUClockLast.Store(t)
				t.tg.appSysCPUClock.Add(linux.ClockTick)
				userSysTickInc++
			}
		}
		if userTickInc != 0 {
			k.userCPUClock.Add(userTickInc * linux.ClockTick.Nanoseconds())
		}
		if userSysTickInc != 0 {
			k.userSysCPUClock.Add(userSysTickInc * linux.ClockTick.Nanoseconds())
		}

		// Reset storage for the next iteration.
		clear(allTasks)
		allTasks = allTasks[:0]
		clear(incTasks[:numIncTasks])
	}
}

// StateStatus returns a string representation of the task's current state,
// appropriate for /proc/[pid]/status.
func (t *Task) StateStatus() string {
	switch s := t.TaskGoroutineState(); s {
	case TaskGoroutineNonexistent, TaskGoroutineRunningSys:
		switch t.ExitState() {
		case TaskExitZombie:
			return "Z (zombie)"
		case TaskExitDead:
			return "X (dead)"
		default:
			// The task goroutine can't exit before passing through
			// runExitNotify, so if s == TaskGoroutineNonexistent, the task has
			// been created but the task goroutine hasn't yet started. The
			// Linux equivalent is struct task_struct::state == TASK_NEW
			// (kernel/fork.c:copy_process() =>
			// kernel/sched/core.c:sched_fork()), but the TASK_NEW bit is
			// masked out by TASK_REPORT for /proc/[pid]/status, leaving only
			// TASK_RUNNING.
			return "R (running)"
		}
	case TaskGoroutineRunningApp:
		if t.stubSleeping() {
			return "S (sleeping)"
		}
		return "R (running)"
	case TaskGoroutineBlockedInterruptible:
		return "S (sleeping)"
	case TaskGoroutineStopped:
		sh := t.tg.signalLock()
		defer sh.mu.Unlock()
		switch t.stop.(type) {
		case *groupStop:
			return "T (stopped)"
		case *ptraceStop:
			return "t (tracing stop)"
		}
		fallthrough
	case TaskGoroutineBlockedUninterruptible:
		// This is the name Linux uses for TASK_UNINTERRUPTIBLE and
		// TASK_KILLABLE (= TASK_UNINTERRUPTIBLE | TASK_WAKEKILL):
		// fs/proc/array.c:task_state_array.
		return "D (disk sleep)"
	default:
		panic(fmt.Sprintf("Invalid TaskGoroutineState: %v", s))
	}
}

// CPUMask returns a copy of t's allowed CPU mask.
//
// +checklocksexclude:t.mu
func (t *Task) CPUMask() sched.CPUSet {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.cpuMaskLocked()
}

// SetCPUMask sets t's allowed CPU mask based on mask. It takes ownership of
// mask.
//
// Preconditions: mask.Size() ==
// sched.CPUSetSize(t.Kernel().ApplicationCores()).
//
// +checklocksexclude:t.mu
// +checklocksexclude:t.tg.pidns.owner.mu
func (t *Task) SetCPUMask(mask sched.CPUSet) error {
	if want := sched.CPUSetSize(t.k.applicationCores); mask.Size() != want {
		panic(fmt.Sprintf("Invalid CPUSet %v (expected %d bytes)", mask, want))
	}

	// Remove CPUs in mask above Kernel.applicationCores.
	mask.ClearAbove(t.k.applicationCores)

	// Under the host CPU topology, remove CPUs the sandbox may not use.
	ht := t.k.hostTopology
	if ht != nil {
		mask = ht.confine(mask)
	}

	// Ensure that at least 1 CPU is still allowed.
	if mask.NumCPUs() == 0 {
		return linuxerr.EINVAL
	}

	if t.k.useHostCores || t.k.Platform.HasCPUNumbers() {
		// No-op; pretend the mask was immediately changed back.
		return nil
	}

	t.tg.pidns.owner.mu.RLock()
	rootTID := t.tg.pidns.owner.Root.tids[t]
	t.tg.pidns.owner.mu.RUnlock()

	cpu := assignCPU(mask, rootTID)
	t.mu.Lock()
	t.allowedCPUMask = mask
	t.placement = nil
	moved := t.cpu.Swap(cpu) != cpu
	t.mu.Unlock()
	if ht != nil || moved {
		// Move the application thread now if it runs, as Linux does, rather
		// than when it next enters the Sentry. Under the single topology,
		// its stub may answer getcpu with the CPU it had until then (see
		// Task.StubSyscalls).
		t.p.Interrupt()
	}
	return nil
}

// CPU returns the cpu id for a given task.
func (t *Task) CPU() int32 {
	if t.k.Platform.HasCPUNumbers() {
		return t.p.LastCPUNumber()
	}

	if t.k.useHostCores {
		return int32(hostcpu.GetCPU())
	}

	if cpu, _, ok := t.hostCPU(); ok {
		return cpu
	}

	return t.cpu.Load()
}

// assignCPU returns the virtualized CPU number for the task with global TID
// tid and allowedCPUMask allowed.
func assignCPU(allowed sched.CPUSet, tid ThreadID) (cpu int32) {
	// To pretend that threads are evenly distributed to allowed CPUs, choose n
	// to be less than the number of CPUs in allowed ...
	n := int(tid) % int(allowed.NumCPUs())
	// ... then pick the nth CPU in allowed.
	allowed.ForEachCPU(func(c uint) {
		if n == 0 {
			cpu = int32(c)
		}
		n--
	})
	return cpu
}

// Niceness returns t's niceness.
//
// +checklocksexclude:t.mu
func (t *Task) Niceness() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.niceness
}

// Priority returns t's priority, as /proc/[pid]/stat shows it: -1 less the
// real-time priority for real-time policies, and the niceness plus 20 for
// others. See kernel/sched/syscalls.c:task_prio().
//
// +checklocksexclude:t.mu
func (t *Task) Priority() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.sched.IsRealTime() {
		return -1 - int(t.sched.Priority)
	}
	return t.niceness + 20
}

// SetNiceness sets t's niceness to n.
// Values outside of [-20, 19] are clamped to fit within the range.
//
// +checklocksexclude:t.mu
func (t *Task) SetNiceness(n int) {
	if n < -20 {
		n = -20
	} else if n > 19 {
		n = 19
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	t.niceness = n
}

// SetIOPrio sets t's ioprio.
//
// +checklocksexclude:t.mu
func (t *Task) SetIOPrio(ioprio int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.ioprio = ioprio
}

// GetIOPrio fetches t's ioprio.
//
// +checklocksexclude:t.mu
func (t *Task) GetIOPrio() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.ioprio
}

// SchedPolicy is a task's scheduling policy.
//
// +stateify savable
type SchedPolicy struct {
	// Policy is SCHED_NORMAL, SCHED_FIFO, SCHED_RR, SCHED_BATCH, or
	// SCHED_IDLE.
	Policy uint

	// Priority is the static priority of SCHED_FIFO and SCHED_RR, 1 to 99,
	// and 0 for other policies.
	Priority int32

	// ResetOnFork is SCHED_RESET_ON_FORK: children revert to SCHED_NORMAL
	// and a niceness of at least 0.
	ResetOnFork bool
}

// IsRealTime returns whether p is SCHED_FIFO or SCHED_RR.
func (p SchedPolicy) IsRealTime() bool {
	return p.Policy == linux.SCHED_FIFO || p.Policy == linux.SCHED_RR
}

// SchedPolicy returns t's scheduling policy.
func (t *Task) SchedPolicy() SchedPolicy {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.sched
}

// SetSchedPolicy sets t's scheduling policy.
func (t *Task) SetSchedPolicy(p SchedPolicy) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.sched = p
}

// childSchedPolicy returns the scheduling policy and niceness that t's
// children start with. See kernel/sched/core.c:sched_fork().
func (t *Task) childSchedPolicy() (SchedPolicy, int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	p, niceness := t.sched, t.niceness
	if p.ResetOnFork {
		if p.IsRealTime() {
			p = SchedPolicy{Policy: linux.SCHED_NORMAL}
			niceness = 0
		} else if niceness < 0 {
			niceness = 0
		}
		p.ResetOnFork = false
	}
	return p, niceness
}

// NumaPolicy returns t's current numa policy.
//
// +checklocksexclude:t.mu
func (t *Task) NumaPolicy() (policy linux.NumaPolicy, nodeMask uint64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.numaPolicy, t.numaNodeMask
}

// SetNumaPolicy sets t's numa policy.
//
// +checklocksexclude:t.mu
func (t *Task) SetNumaPolicy(policy linux.NumaPolicy, nodeMask uint64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.numaPolicy = policy
	t.numaNodeMask = nodeMask
	t.numaPolicyNow.Store(int32(policy))
	t.numaNodeMaskNow.Store(nodeMask)
}
