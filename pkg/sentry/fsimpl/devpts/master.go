// Copyright 2020 The gVisor Authors.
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

package devpts

import (
	"strconv"

	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/fspath"
	"gvisor.dev/gvisor/pkg/marshal/primitive"
	"gvisor.dev/gvisor/pkg/sentry/arch"
	"gvisor.dev/gvisor/pkg/sentry/fsimpl/kernfs"
	"gvisor.dev/gvisor/pkg/sentry/kernel"
	"gvisor.dev/gvisor/pkg/sentry/kernel/auth"
	"gvisor.dev/gvisor/pkg/sentry/unimpl"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
	"gvisor.dev/gvisor/pkg/usermem"
	"gvisor.dev/gvisor/pkg/waiter"
)

// masterInode is the inode for the master end of the Terminal.
//
// +stateify savable
type masterInode struct {
	implStatFS
	kernfs.InodeAttrs
	kernfs.InodeNoopRefCount
	kernfs.InodeNotAnonymous
	kernfs.InodeNotDirectory
	kernfs.InodeNotSymlink
	kernfs.InodeFSOwned
	kernfs.InodeWatches

	locks vfs.FileLocks

	// root is the devpts root inode.
	root *rootInode
}

var _ kernfs.Inode = (*masterInode)(nil)

// Open implements kernfs.Inode.Open.
func (mi *masterInode) Open(ctx context.Context, rp *vfs.ResolvingPath, d *kernfs.Dentry, opts vfs.OpenOptions) (*vfs.FileDescription, error) {
	t, err := mi.root.allocateTerminal(ctx, rp.Credentials())
	if err != nil {
		return nil, err
	}

	fd := &masterFileDescription{
		inode: mi,
		t:     t,
	}
	fd.LockFD.Init(&mi.locks)
	if err := fd.vfsfd.Init(fd, opts.Flags, rp.Credentials(), rp.Mount(), d.VFSDentry(), &vfs.FileDescriptionOptions{
		DenyPRead:   true,
		DenyPWrite:  true,
		SpecialFile: true,
	}); err != nil {
		return nil, err
	}
	return &fd.vfsfd, nil
}

// Stat implements kernfs.Inode.Stat.
func (mi *masterInode) Stat(ctx context.Context, vfsfs *vfs.Filesystem, opts vfs.StatOptions) (linux.Statx, error) {
	statx, err := mi.InodeAttrs.Stat(ctx, vfsfs, opts)
	if err != nil {
		return linux.Statx{}, err
	}
	statx.Blksize = 1024
	statx.RdevMajor = linux.TTYAUX_MAJOR
	statx.RdevMinor = linux.PTMX_MINOR
	return statx, nil
}

// SetStat implements kernfs.Inode.SetStat
func (mi *masterInode) SetStat(ctx context.Context, vfsfs *vfs.Filesystem, creds *auth.Credentials, opts vfs.SetStatOptions) error {
	if opts.Stat.Mask&linux.STATX_SIZE != 0 {
		return linuxerr.EINVAL
	}
	return mi.InodeAttrs.SetStat(ctx, vfsfs, creds, opts)
}

// +stateify savable
type masterFileDescription struct {
	vfsfd vfs.FileDescription
	vfs.FileDescriptionDefaultImpl
	vfs.LockFD

	inode *masterInode
	t     *Terminal
}

var _ vfs.FileDescriptionImpl = (*masterFileDescription)(nil)

// Release implements vfs.FileDescriptionImpl.Release.
func (mfd *masterFileDescription) Release(ctx context.Context) {
	mfd.inode.root.masterClose(ctx, mfd.t)
}

// EventRegister implements waiter.Waitable.EventRegister.
func (mfd *masterFileDescription) EventRegister(e *waiter.Entry) error {
	mfd.t.ld.masterWaiter.EventRegister(e)
	return nil
}

// EventUnregister implements waiter.Waitable.EventUnregister.
func (mfd *masterFileDescription) EventUnregister(e *waiter.Entry) {
	mfd.t.ld.masterWaiter.EventUnregister(e)
}

// Readiness implements waiter.Waitable.Readiness.
func (mfd *masterFileDescription) Readiness(mask waiter.EventMask) waiter.EventMask {
	return mfd.t.ld.masterReadiness()
}

// Epollable implements FileDescriptionImpl.Epollable.
func (mfd *masterFileDescription) Epollable() bool {
	return true
}

// Read implements vfs.FileDescriptionImpl.Read.
func (mfd *masterFileDescription) Read(ctx context.Context, dst usermem.IOSequence, _ vfs.ReadOptions) (int64, error) {
	return mfd.t.ld.outputQueueRead(ctx, dst)
}

// Write implements vfs.FileDescriptionImpl.Write.
func (mfd *masterFileDescription) Write(ctx context.Context, src usermem.IOSequence, _ vfs.WriteOptions) (int64, error) {
	return mfd.t.ld.inputQueueWrite(ctx, src)
}

// SetInternalConsoleWindowSize changes the PTY window size without requiring a
// task syscall context. It is used by the branch-local console control plane.
func (mfd *masterFileDescription) SetInternalConsoleWindowSize(size linux.Winsize) {
	mfd.t.ld.setWindowSizeValue(size)
}

// InternalConsoleObservation implements TTC's Sentry-internal terminal
// observation interface without performing a guest ioctl or consuming data.
func (mfd *masterFileDescription) InternalConsoleObservation() kernel.InternalConsoleObservation {
	tg := mfd.t.replicaKTTY.ThreadGroup()
	if tg == nil {
		return mfd.t.ld.observation(0, false, 0)
	}
	var foregroundPGID int32
	haveForeground := false
	if pgid, err := tg.ForegroundProcessGroupID(mfd.t.replicaKTTY); err == nil {
		foregroundPGID = int32(pgid)
		haveForeground = true
	}
	namespace := tg.PIDNamespace()
	observation := mfd.t.ld.observation(foregroundPGID, haveForeground, int32(namespace.IDOfSession(tg.Session())))
	if haveForeground {
		observation.TaskWaits = kernel.CollectTaskWaits(namespace, kernel.ProcessGroupID(foregroundPGID))
		observation.OtherTaskWaits = kernel.CollectOtherTaskWaits(namespace, kernel.ProcessGroupID(foregroundPGID))
	}
	return observation
}

// InternalConsoleObservationEventRegister registers a transient control-plane
// observer for terminal state changes.
func (mfd *masterFileDescription) InternalConsoleObservationEventRegister(entry *waiter.Entry) {
	mfd.t.ld.observationEventRegister(entry)
}

// InternalConsoleObservationEventUnregister removes a terminal observer.
func (mfd *masterFileDescription) InternalConsoleObservationEventUnregister(entry *waiter.Entry) {
	mfd.t.ld.observationEventUnregister(entry)
}

// Ioctl implements vfs.FileDescriptionImpl.Ioctl.
func (mfd *masterFileDescription) Ioctl(ctx context.Context, io usermem.IO, sysno uintptr, args arch.SyscallArguments) (uintptr, error) {
	t := kernel.TaskFromContext(ctx)
	if t == nil {
		// ioctl(2) may only be called from a task goroutine.
		return 0, linuxerr.ENOTTY
	}

	cmd := args[1].Uint()
	if setsTermios(cmd) {
		// Setting the termios through the master sets the replica's,
		// which a background process group of the session the replica
		// controls may not do: it is stopped with SIGTTOU, as in Linux,
		// whose set_termios() checks the replica (tty_mode_ioctl()'s
		// real_tty). The master's other state is never a controlling
		// terminal's, so changing it needs no check.
		if err := mfd.t.replicaKTTY.CheckChange(ctx, linux.SIGTTOU); err != nil {
			return 0, err
		}
	}

	switch cmd {
	case linux.FIONREAD: // linux.FIONREAD == linux.TIOCINQ
		// Get the number of bytes in the output queue read buffer.
		return 0, mfd.t.ld.outputQueueReadSize(t, io, args)
	case linux.TCGETS:
		// N.B. TCGETS on the master actually returns the configuration
		// of the replica end.
		return mfd.t.ld.getTermios(t, args)
	case linux.TCGETS2:
		return mfd.t.ld.getTermios2(t, args)
	case linux.TCSETS,
		linux.TCSETSW:
		// N.B. TCSETS on the master actually affects the configuration
		// of the replica end.
		//
		// Draining output is a no-op for PTYs.
		return mfd.t.ld.setTermios(t, args, false /* flushInput */)
	case linux.TCSETSF:
		// N.B. TCSETSF on the master actually affects the configuration
		// of the replica end and flushes the replica input queue.
		return mfd.t.ld.setTermios(t, args, true /* flushInput */)
	case linux.TCSETS2,
		linux.TCSETSW2:
		// N.B. TCSETS2 on the master actually affects the configuration
		// of the replica end.
		//
		// Draining output is a no-op for PTYs.
		return mfd.t.ld.setTermios2(t, args, false /* flushInput */)
	case linux.TCSETSF2:
		// N.B. TCSETSF2 on the master actually affects the configuration
		// of the replica end and flushes the replica input queue.
		return mfd.t.ld.setTermios2(t, args, true /* flushInput */)
	case linux.TIOCOUTQ:
		// Linux counts no pending output of a pty's: like it, report none.
		pending := primitive.Int32(0)
		_, err := pending.CopyOut(t, args[2].Pointer())
		return 0, err
	case linux.TIOCGLCKTRMIOS:
		// No termios bits are locked.
		var locked linux.Termios
		_, err := locked.CopyOut(t, args[2].Pointer())
		return 0, err
	case linux.TCGETA:
		// N.B. Like TCGETS, TCGETA returns the replica's termios.
		return mfd.t.ld.getTermio(t, args)
	case linux.TCSETA, linux.TCSETAW:
		// N.B. Like TCSETS, TCSETA changes the replica's termios.
		return mfd.t.ld.setTermio(t, args, false /* flushInput */)
	case linux.TCSETAF:
		return mfd.t.ld.setTermio(t, args, true /* flushInput */)
	case linux.TCSBRK, linux.TCSBRKP, linux.TIOCSBRK, linux.TIOCCBRK:
		// A pty has no line to send a break on and no hardware to drain
		// output to. As Linux, whose pty driver has no break_ctl,
		// sending a break (TCSBRK with arg 0; TCSBRKP, glibc's
		// tcsendbreak with a duration; TIOCSBRK and TIOCCBRK) and
		// draining output (TCSBRK with arg != 0, tcdrain) do nothing.
		return 0, nil
	case linux.TCFLSH:
		return 0, mfd.t.ld.tcFlush(masterEndpoint, args[2].Uint())
	case linux.TIOCGPTN:
		nP := primitive.Uint32(mfd.t.n)
		_, err := nP.CopyOut(t, args[2].Pointer())
		return 0, err
	case linux.TIOCSPTLCK:
		// For now just pretend we implement pty locking.
		return 0, nil
	case linux.TIOCGWINSZ:
		return 0, mfd.t.ld.windowSize(t, args)
	case linux.TIOCSWINSZ:
		return 0, mfd.t.ld.setWindowSize(t, args)
	// In the job-control ioctls but TIOCNOTTY, a master stands for its
	// replica, as in Linux (tty_pair_get_tty()): the replica is the terminal
	// that sessions control.
	case linux.TIOCSCTTY:
		// Make the replica the controlling terminal of the calling
		// process.
		steal := args[2].Int() == 1
		return 0, t.ThreadGroup().SetControllingTTY(ctx, mfd.t.replicaKTTY, steal, mfd.vfsfd.IsReadable())
	case linux.TIOCNOTTY:
		// Release this process's controlling terminal, which a master is
		// not: ENOTTY.
		return 0, t.ThreadGroup().ReleaseControllingTTY(ctx, mfd.t.masterKTTY)
	case linux.TIOCGPGRP:
		// Get the foreground process group of the replica. Unlike on the
		// replica, the caller need not have it as its controlling
		// terminal: terminal emulators and multiplexers (tmux, screen)
		// ask which program runs in front.
		ret := primitive.Int32(t.ThreadGroup().TTYForegroundProcessGroupID(mfd.t.replicaKTTY))
		_, err := ret.CopyOut(t, args[2].Pointer())
		return 0, err
	case linux.TIOCSPGRP:
		// Set the foreground process group of the replica, the caller's
		// controlling terminal.
		var pgid primitive.Int32
		if _, err := pgid.CopyIn(t, args[2].Pointer()); err != nil {
			return 0, err
		}
		if err := t.ThreadGroup().SetForegroundProcessGroupID(ctx, mfd.t.replicaKTTY, kernel.ProcessGroupID(pgid)); err != nil {
			return 0, err
		}
		mfd.t.ld.observeForeground(int32(pgid))
		return 0, nil
	case linux.TIOCGSID:
		// Get the session id. N.B. TIOCGSID on the master returns the
		// session of the replica end, and does not require the caller
		// to be part of that session.
		sid, err := t.ThreadGroup().SessionID(mfd.t.replicaKTTY, false /* requireCtty */)
		if err != nil {
			return 0, err
		}
		ret := primitive.Int32(sid)
		_, err = ret.CopyOut(t, args[2].Pointer())
		return 0, err
	case linux.TIOCPKT:
		// Enable or disable packet mode.
		var mode primitive.Int32
		if _, err := mode.CopyIn(t, args[2].Pointer()); err != nil {
			return 0, err
		}
		mfd.t.ld.setPacketMode(int(mode))
		return 0, nil
	case linux.TIOCGPKT:
		// Get packet mode.
		mode := mfd.t.ld.getPacketMode()
		ret := primitive.Int32(mode)
		_, err := ret.CopyOut(t, args[2].Pointer())
		return 0, err
	case linux.TIOCGPTPEER:
		flags := args[2].Uint()
		n := mfd.t.n
		masterMnt := mfd.vfsfd.Mount()

		// devpts files should always be in kernfs mounts on gVisor, but better safe than sorry.
		if _, ok := masterMnt.Root().Impl().(*kernfs.Dentry); !ok {
			return 0, linuxerr.EINVAL
		}

		// Lookup the replica's dentry.
		// Since devpts can't be written to, userspace shouldn't be able to replace the file underneath us.
		rootVD := vfs.MakeVirtualDentry(masterMnt, masterMnt.Root())
		pop := vfs.PathOperation{
			Root:  rootVD,
			Start: rootVD,
			Path:  fspath.Parse(strconv.FormatUint(uint64(n), 10)),
		}
		// We use a combination of GetDentryAt() and OpenTTY(), rather than OpenAt(), to avoid
		// DAC permission checks, which TIOCGPTPEER exists in part to skip.
		replicaD, err := t.Kernel().VFS().GetDentryAt(t, t.Credentials(), &pop, &vfs.GetDentryOptions{})
		if err != nil {
			return 0, err
		}
		defer replicaD.DecRef(t)
		replica, err := mfd.t.OpenTTY(t, masterMnt, replicaD.Dentry(), vfs.OpenOptions{
			Flags: flags & ^uint32(linux.O_CLOEXEC),
		})
		if err != nil {
			return 0, err
		}
		defer replica.DecRef(t)
		fd, err := t.NewFDFrom(0, replica, kernel.FDFlags{
			CloseOnExec: flags&linux.O_CLOEXEC != 0,
		})
		if err != nil {
			return 0, err
		}
		return uintptr(fd), nil

	default:
		maybeEmitUnimplementedEvent(ctx, sysno, cmd)
		return 0, linuxerr.ENOTTY
	}
}

// SetStat implements vfs.FileDescriptionImpl.SetStat.
func (mfd *masterFileDescription) SetStat(ctx context.Context, opts vfs.SetStatOptions) error {
	creds := auth.CredentialsFromContext(ctx)
	fs := mfd.vfsfd.VirtualDentry().Mount().Filesystem()
	return mfd.inode.SetStat(ctx, fs, creds, opts)
}

// Stat implements vfs.FileDescriptionImpl.Stat.
func (mfd *masterFileDescription) Stat(ctx context.Context, opts vfs.StatOptions) (linux.Statx, error) {
	fs := mfd.vfsfd.VirtualDentry().Mount().Filesystem()
	return mfd.inode.Stat(ctx, fs, opts)
}

// maybeEmitUnimplementedEvent emits unimplemented event if cmd is valid.
func maybeEmitUnimplementedEvent(ctx context.Context, sysno uintptr, cmd uint32) {
	switch cmd {
	case linux.TIOCSETD,
		linux.TIOCSTI,
		linux.TIOCCONS,
		linux.FIONBIO,
		linux.TIOCEXCL,
		linux.TIOCNXCL,
		linux.TIOCGEXCL,
		linux.TIOCGETD,
		linux.TIOCVHANGUP,
		linux.TIOCGDEV,
		linux.TIOCMGET,
		linux.TIOCMSET,
		linux.TIOCMBIC,
		linux.TIOCMBIS,
		linux.TIOCGICOUNT,
		linux.TIOCSSERIAL:

		unimpl.EmitUnimplementedEvent(ctx, sysno)
	}
}
