// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build amd64
// +build amd64

package kvm

import (
	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/hostsyscall"
	"gvisor.dev/gvisor/pkg/sentry/arch"
)

// Host calls.
//
// A system call that the Sentry makes in guest mode halts its vCPU: the
// bluepill handler returns from its signal frame to the syscall instruction,
// the thread makes the call in host mode, and it enters guest mode again
// through a new signal frame when it next needs to. A host call instead asks
// the handler to make the call inside its KVM_RUN loop: the Sentry writes to
// hostCallPort, KVM_RUN returns with an I/O exit, the handler makes the call
// with the registers that sysenter saved, stores its result where sysenter
// restores RAX from, and runs the vCPU again, which returns to the caller.
//
// The handler keeps the vCPU while it makes the call: other threads do not
// steal it meanwhile (see vCPUHostCall), and at most maxHostCalls calls run at
// once, so that calls that wait for a disk leave vCPUs for the rest of the
// Sentry. The Sentry makes a call in host mode as before when a waiter wants
// the vCPU or the limit is reached: it does not ask then, and the handler
// declines a call when either happened after it asked.
//
// A host call saves the halt's signal frames, but each pays an I/O exit and
// an entry, which cost most of a halt: after a halt, the calls that follow
// run in host mode, at host speed. So of the host-callable calls that the
// Sentry makes in guest mode in a stint, from one entry to user mode to the
// next, only the first is a host call; the second halts the vCPU, and the
// rest run in host mode. And where the last stint that made its first call a
// host call made a second one, the first call of a stint halts the vCPU at
// once: but for one stint in hostCallProbe, whose first call is a host call
// again, to learn whether the calls still come in a row. sendfile(2) of a
// rootfs file reads it a pipe's size at a time, four reads for stress-ng's
// 4 MiB: with a host call for each, the sendfile stressor lost 15%.

// hostCallProbe is how often a vCPU that expects host-callable calls in a row
// makes the first of a stint's a host call all the same (see vCPU.hostCall).
const hostCallProbe = 16

// hostCallPort is the I/O port that requests a host call. Nothing else in the
// guest does port I/O, and gVisor creates no in-kernel device that would
// answer it. (Not 0x7e, for which KVM keeps a quirk of old userspace.)
// hostCallExit's encoding (hostcall_amd64.s) repeats it.
const hostCallPort = 0x9e

// Values of vCPU.hostCall.
const (
	// hostCallNone: no host call is asked for.
	hostCallNone = iota

	// hostCallPending: the guest asked for a host call.
	hostCallPending

	// hostCallServed: the handler made the call; its result is in the
	// saved RAX.
	hostCallServed

	// hostCallDeclined: the handler did not make the call.
	hostCallDeclined
)

// hostCallExit writes to hostCallPort.
func hostCallExit()

// hostCallable returns true if the system call in regs may be a host call: a
// read or write at an offset, lseek(2) or fstat(2). None of these waits for
// anything in the sandbox, or for more data or room in a pipe or socket: those
// fail with ESPIPE at an offset. A read or write at the current offset (-1 to
// the vectored calls) may wait for a pipe and stays a host-mode call.
//
//go:nosplit
func hostCallable(regs *arch.Registers) bool {
	switch regs.Rax {
	case unix.SYS_PREAD64, unix.SYS_PWRITE64, unix.SYS_PREADV, unix.SYS_PWRITEV, unix.SYS_PREADV2, unix.SYS_PWRITEV2:
		// The offset is the fourth argument (pos_l to the vectored
		// calls, which take pos_h after it and ignore it on amd64).
		return int64(regs.R10) >= 0
	case unix.SYS_LSEEK, unix.SYS_FSTAT:
		return true
	}
	return false
}

// hostCall asks the bluepill handler to make the host-callable system call
// that sysenter saved the registers of, and returns true if it did, with its
// result in the saved RAX. It does not ask for the second call of a stint, nor
// for the first if the vCPU expects calls in a row, but in a probe.
//
// +checkescape:all
//
//go:nosplit
func (c *vCPU) hostCall() bool {
	c.hostCallStint++
	if c.hostCallStint > 1 {
		return false
	}
	if c.hostCallRow {
		c.hostCallRowProbes++
		if c.hostCallRowProbes%hostCallProbe != 0 {
			return false
		}
	}
	// Ask only if the handler would make the call: an I/O exit costs as
	// much when the handler declines the call as when it makes it, and the
	// thread then leaves guest mode to make the call all the same.
	m := c.machine
	if m.maxHostCalls == 0 || c.state.Load() != vCPUGuest || m.hostCalls.Load() >= m.maxHostCalls {
		return false
	}
	c.hostCallState = hostCallPending
	hostCallExit()
	served := c.hostCallState == hostCallServed
	c.hostCallState = hostCallNone
	c.hostCallStintServed = served
	return served
}

// newHostCallStint ends the vCPU's stint of host-callable calls, as the vCPU
// enters user mode: a stint whose first call was a host call tells whether
// the Sentry makes them in a row.
//
//go:nosplit
func (c *vCPU) newHostCallStint() {
	if c.hostCallStintServed {
		c.hostCallRow = c.hostCallStint > 1
	}
	c.hostCallStint = 0
	c.hostCallStintServed = false
}

// bluepillHostCall handles an I/O exit, and returns false if it does not
// request a host call.
//
// +checkescape:all
//
//go:nosplit
func bluepillHostCall(c *vCPU) bool {
	// An I/O exit's data begins with its direction (8 bits), size (8),
	// port (16) and count (32).
	if uint16(c.runData.data[0]>>16) != hostCallPort || c.hostCallState != hostCallPending {
		return false
	}

	// Mark the vCPU as one that no other thread may steal, which only a
	// vCPU in the Sentry's kernel mode with no waiter may become.
	if !c.state.CompareAndSwap(vCPUGuest, vCPUGuest|vCPUHostCall) {
		c.hostCallState = hostCallDeclined
		return true
	}
	m := c.machine
	if m.hostCalls.Add(1) > m.maxHostCalls {
		m.hostCalls.Add(-1)
		c.endHostCall()
		c.hostCallState = hostCallDeclined
		return true
	}

	regs := c.CPU.Registers()
	r, errno := hostsyscall.RawSyscall6(uintptr(regs.Rax), uintptr(regs.Rdi), uintptr(regs.Rsi), uintptr(regs.Rdx), uintptr(regs.R10), uintptr(regs.R8), uintptr(regs.R9))
	if errno != 0 {
		r = -uintptr(errno)
	}
	regs.Rax = uint64(r)
	c.hostCallsServed.Add(1)

	m.hostCalls.Add(-1)
	c.endHostCall()
	c.hostCallState = hostCallServed
	return true
}

// endHostCall clears vCPUHostCall, and notifies a waiter that registered
// while it was set.
//
//go:nosplit
func (c *vCPU) endHostCall() {
	for {
		state := c.state.Load()
		if c.state.CompareAndSwap(state, state&^vCPUHostCall) {
			if state&vCPUWaiter != 0 {
				c.notify()
			}
			return
		}
	}
}
