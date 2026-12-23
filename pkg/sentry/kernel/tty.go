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
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/log"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
	"gvisor.dev/gvisor/pkg/sync"
)

// TTYOperations handle tty operations. It is analogous to (a small subset) of
// Linux's struct tty_operations and exists to avoid a circular dependency.
type TTYOperations interface {
	// OpenTTY opens the tty.
	OpenTTY(ctx context.Context, mnt *vfs.Mount, vfsd *vfs.Dentry, opts vfs.OpenOptions) (*vfs.FileDescription, error)

	// IncRef increments the reference count.
	IncRef()

	// DecRef decrements the reference count taken by IncRef.
	DecRef(ctx context.Context)
}

// TTYDeviceOperations is implemented by the TTYOperations of terminals that
// are devices of the sandbox.
type TTYDeviceOperations interface {
	// TTYDeviceNumber returns the major and minor device numbers of tty,
	// one of the terminals that the TTYOperations serve, or ok false if tty
	// is no device that the sandbox can name.
	TTYDeviceNumber(tty *TTY) (major uint16, minor uint32, ok bool)
}

// TTY defines the relationship between a thread group and its controlling
// terminal.
//
// +stateify savable
type TTY struct {
	// TTYOperations holds operations on the tty. It is immutable.
	TTYOperations

	// index is the terminal index. It is immutable.
	index uint32

	mu sync.Mutex `state:"nosave"`

	// +checklocks:mu
	tg *ThreadGroup
}

// NewTTY constructs a new TTY.
func NewTTY(index uint32, ttyOps TTYOperations) *TTY {
	return &TTY{
		TTYOperations: ttyOps,
		index:         index,
	}
}

// Index returns the tty's index.
func (tty *TTY) Index() uint32 {
	return tty.index
}

// DeviceNumber returns the terminal's device number in Linux's
// new_encode_dev() encoding, as /proc/[pid]/stat shows a controlling
// terminal's (Linux's tty_devnum()), or 0 if it is no device that the sandbox
// can name: a host TTY, whose device stat hides too.
func (tty *TTY) DeviceNumber() uint32 {
	if ops, ok := tty.TTYOperations.(TTYDeviceOperations); ok {
		if major, minor, ok := ops.TTYDeviceNumber(tty); ok {
			return linux.MakeDeviceID(major, minor)
		}
	}
	return 0
}

// ThreadGroup returns the ThreadGroup this TTY is associated with.
//
// +checklocksexclude:tty.mu
func (tty *TTY) ThreadGroup() *ThreadGroup {
	tty.mu.Lock()
	defer tty.mu.Unlock()
	return tty.tg
}

// SignalForegroundProcessGroup sends the signal to the foreground process
// group of the TTY.
//
// +checklocksexclude:tty.mu
func (tty *TTY) SignalForegroundProcessGroup(info *linux.SignalInfo) {
	tty.mu.Lock()
	defer tty.mu.Unlock()

	tg := tty.tg
	if tg == nil {
		// This TTY is not a controlling thread group. This can happen
		// if it was opened with O_NOCTTY, or if it failed the checks
		// on session and leaders in SetControllingTTY(). There is
		// nothing to signal.
		return
	}

	tg.pidns.owner.mu.Lock()
	fg := tg.processGroup.session.foreground
	tg.pidns.owner.mu.Unlock()

	if fg == nil {
		// Nothing to signal.
		return
	}

	if err := fg.SendSignal(info); err != nil {
		log.Warningf("failed to signal foreground process group (pgid=%d): %v", fg.id, err)
	}
}

// CheckChange checks that the calling task is allowed to read, write, or
// change the state of the TTY.
//
// This corresponds to Linux drivers/tty/tty_jobctrl.c:__tty_check_change().
//
// +checklocksexclude:tty.mu
func (tty *TTY) CheckChange(ctx context.Context, sig linux.Signal) error {
	task := TaskFromContext(ctx)
	if task == nil {
		// No task? Linux does not have an analog for this case, but
		// tty_check_change only blocks specific cases and is
		// surprisingly permissive. Allowing the change seems
		// appropriate.
		return nil
	}

	tg := task.ThreadGroup()
	pg := tg.ProcessGroup()

	// Job control only applies to the caller's own controlling terminal:
	// any other TTY, even one that controls the caller's session (whose
	// processes forked before the session acquired it don't have it), may
	// be used freely. Seems like a bad idea, but that's exactly what Linux
	// does (current->signal->tty != tty). So may a TTY without a
	// foreground process group.
	fgpg, err := tg.ForegroundProcessGroup(tty)
	if err != nil || fgpg == nil {
		return nil
	}

	// If we are the foreground process group, then the change is allowed.
	if pg == fgpg {
		return nil
	}

	// We are not the foreground process group.

	// Is the provided signal blocked or ignored?
	if (task.SignalMask()&linux.SignalSetOf(sig) != 0) || tg.SignalHandlers().IsIgnored(sig) {
		// If the signal is SIGTTIN, then we are attempting to read
		// from the TTY. Don't send the signal and return EIO.
		if sig == linux.SIGTTIN {
			return linuxerr.EIO
		}

		// Otherwise, we are writing or changing terminal state. This is allowed.
		return nil
	}

	// If the process group is an orphan, return EIO.
	if pg.IsOrphan() {
		return linuxerr.EIO
	}

	// Otherwise, send the signal to the process group and return ERESTARTSYS.
	//
	// Note that Linux also unconditionally sets TIF_SIGPENDING on current,
	// but this isn't necessary in gVisor because the rationale given in
	// https://github.com/torvalds/linux/commit/040b6362d58f "tty: fix
	// leakage of -ERESTARTSYS to userland" doesn't apply: the sentry will
	// handle -ERESTARTSYS in kernel.runApp.execute() even if the
	// kernel.Task isn't interrupted.
	//
	// Linux ignores the result of kill_pgrp().
	_ = pg.SendSignal(SignalInfoPriv(sig))
	return linuxerr.ERESTARTSYS
}

// Hangup releases the controlling terminal and sends SIGHUP/SIGCONT to
// the foreground process group. This is called on the replica (slave) TTY
// when the PTY master is closed, corresponding to Linux's pty_close()
// calling tty_vhangup(tty->link).
//
// +checklocksexclude:tty.mu
func (tty *TTY) Hangup(ctx context.Context) {
	tty.mu.Lock()
	tg := tty.tg
	tty.mu.Unlock()

	if tg == nil {
		// This TTY is not a controlling terminal.
		return
	}

	// Reuse the existing ReleaseControllingTTY logic which handles
	// sending SIGHUP/SIGCONT and clearing the controlling terminal.
	_ = tg.ReleaseControllingTTY(ctx, tty)
}
