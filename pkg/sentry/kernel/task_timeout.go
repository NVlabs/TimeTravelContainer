// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package kernel

import (
	"time"

	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/sentry/arch"
	"gvisor.dev/gvisor/pkg/sentry/ktime"
)

// TimeoutDeadline returns the deadline of a wait of the current system call
// with a timeout that starts now: a wait with a socket's receive or send
// timeout (SO_RCVTIMEO or SO_SNDTIMEO), or the wait of ppoll(2), select(2) or
// pselect6(2) with its timeout.
//
// If an interrupt that no signal handler handles, such as the sentry's pause
// for a checkpoint or a live fork, ends the system call with ERESTARTSYS or
// ERESTARTNOHAND, it restarts with the same deadline, rather than wait its
// timeout, or what remained of it, again after each pause: executeSyscall has
// it restart through a timeoutRestartBlock, and the restarted call's wait
// takes the deadline from here again. A signal handler that runs ends the
// system call with EINTR, as on Linux, where a socket call that waits with a
// timeout fails so (see sock_intr_errno()), as do ppoll(2), select(2) and
// pselect6(2) (with ERESTARTNOHAND).
//
// Preconditions: The caller must be running on the task goroutine.
func (t *Task) TimeoutDeadline(timeout time.Duration) ktime.Time {
	var deadline ktime.Time
	if t.haveRestartDeadline {
		deadline = t.restartDeadline
		t.haveRestartDeadline = false
	} else {
		deadline = t.Kernel().MonotonicClock().Now().Add(timeout)
	}
	t.timeoutDeadline, t.haveTimeoutDeadline = deadline, true
	return deadline
}

// restartTimeoutDeadline returns err, the error of system call sysno with
// args, which waited with a timeout (see TimeoutDeadline). For ERESTARTSYS or
// ERESTARTNOHAND, it returns ERESTART_RESTARTBLOCK instead, with a restart
// block that calls the system call again with the deadline of that wait.
//
// Preconditions:
//   - The caller must be running on the task goroutine.
//   - t.haveTimeoutDeadline.
func (t *Task) restartTimeoutDeadline(sysno uintptr, args arch.SyscallArguments, err error) error {
	t.haveTimeoutDeadline = false
	if !linuxerr.Equals(linuxerr.ERESTARTSYS, err) && !linuxerr.Equals(linuxerr.ERESTARTNOHAND, err) {
		return err
	}
	r := &timeoutRestartBlock{
		sysno:    sysno,
		deadline: t.timeoutDeadline,
	}
	for i := range args {
		r.args[i] = args[i].Value
	}
	t.SetSyscallRestartBlock(r)
	return linuxerr.ERESTART_RESTARTBLOCK
}

// timeoutRestartBlock restarts, via restart_syscall(2), a system call that an
// interrupt ended after it waited with a timeout, with the deadline of that
// wait.
//
// +stateify savable
type timeoutRestartBlock struct {
	sysno    uintptr
	args     [6]uintptr
	deadline ktime.Time
}

// Restart implements SyscallRestartBlock.Restart.
func (r *timeoutRestartBlock) Restart(t *Task) (uintptr, error) {
	fn := t.SyscallTable().Lookup(r.sysno)
	if fn == nil {
		return 0, linuxerr.EINTR
	}
	var args arch.SyscallArguments
	for i := range args {
		args[i].Value = r.args[i]
	}
	t.restartDeadline, t.haveRestartDeadline = r.deadline, true
	rval, _, err := fn(t, r.sysno, args)
	t.haveRestartDeadline = false
	if t.haveTimeoutDeadline {
		err = t.restartTimeoutDeadline(r.sysno, args, err)
	}
	return rval, err
}
