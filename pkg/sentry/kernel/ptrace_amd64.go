// Copyright 2019 The gVisor Authors.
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

//go:build amd64
// +build amd64

package kernel

import (
	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/marshal/primitive"
	"gvisor.dev/gvisor/pkg/sentry/platform"
	"gvisor.dev/gvisor/pkg/usermem"
)

// ptracePrepareGuestGS retires any platform mechanism that privately owns GS
// before ptrace changes the tracee's guest-visible GS base. This is required
// for nested systrap: the inner Sentry installs GS on its syscall threads with
// PTRACE_SETREGSET, so the outer Sentry never observes an ARCH_SET_GS syscall
// from those threads.
func (t *Task) ptracePrepareGuestGS(target *Task, data hostarch.Addr, length int) error {
	regsSize := (*linux.PtraceRegs)(nil).SizeBytes()
	if length < regsSize {
		return nil // The subsequent register setter reports the short input.
	}
	buf := make([]byte, regsSize)
	if _, err := t.CopyInBytes(data, buf); err != nil {
		return err
	}
	var regs linux.PtraceRegs
	regs.UnmarshalUnsafe(buf)
	if uint64(target.Arch().GSBase()) == regs.Gs_base {
		return nil
	}
	return platform.PrepareGuestGSBase(target, target.Kernel().Platform, target.MemoryManager())
}

// ptraceArch implements arch-specific ptrace commands.
func (t *Task) ptraceArch(target *Task, req int64, addr, data hostarch.Addr) error {
	switch req {
	case linux.PTRACE_PEEKUSR: // aka PTRACE_PEEKUSER
		n, err := target.Arch().PtracePeekUser(uintptr(addr))
		if err != nil {
			return err
		}
		_, err = n.CopyOut(t, data)
		return err

	case linux.PTRACE_POKEUSR: // aka PTRACE_POKEUSER
		// A write of the GS base needs what PTRACE_SETREGS does: without it,
		// systrap went on running the tracee with its own GS.
		if target.Arch().PtracePokeUserChangesGSBase(uintptr(addr), uintptr(data)) {
			if err := platform.PrepareGuestGSBase(target, target.Kernel().Platform, target.MemoryManager()); err != nil {
				return err
			}
		}
		if err := target.Arch().PtracePokeUser(uintptr(addr), uintptr(data)); err != nil {
			return err
		}
		if uintptr(addr) < uintptr((*linux.PtraceRegs)(nil).SizeBytes()) {
			target.ptraceRegsWritten()
		}
		return nil

	case linux.PTRACE_GETREGS:
		// "Copy the tracee's general-purpose ... registers ... to the address
		// data in the tracer. ... (addr is ignored.) Note that SPARC systems
		// have the meaning of data and addr reversed ..."
		_, err := target.Arch().PtraceGetRegs(&usermem.IOReadWriter{
			Ctx:  t,
			IO:   t.MemoryManager(),
			Addr: data,
		})
		return err

	case linux.PTRACE_GETFPREGS:
		s := target.Arch().FloatingPointData()
		_, err := target.Arch().FloatingPointData().PtraceGetFPRegs(&usermem.IOReadWriter{
			Ctx:  t,
			IO:   t.MemoryManager(),
			Addr: data,
		}, len(*s))
		return err

	case linux.PTRACE_SETREGS:
		if err := t.ptracePrepareGuestGS(target, data, (*linux.PtraceRegs)(nil).SizeBytes()); err != nil {
			return err
		}
		_, err := target.Arch().PtraceSetRegs(&usermem.IOReadWriter{
			Ctx:  t,
			IO:   t.MemoryManager(),
			Addr: data,
		})
		if err == nil {
			target.p.FullStateChanged()
			target.ptraceRegsWritten()
		}
		return err

	case linux.PTRACE_SETFPREGS:
		s := target.Arch().FloatingPointData()
		_, err := s.PtraceSetFPRegs(&usermem.IOReadWriter{
			Ctx:  t,
			IO:   t.MemoryManager(),
			Addr: data,
		}, len(*s))
		if err == nil {
			target.p.FullStateChanged()
		}
		return err

	case linux.PTRACE_ARCH_PRCTL:
		// "Works just like arch_prctl, except that the arguments are
		// reversed" (arch_ptrace() in arch/x86/kernel/ptrace.c): data is the
		// code and addr its argument. gdbserver gets each thread's thread
		// pointer so.
		return t.ptraceArchPrctl(target, int32(data), addr)

	default:
		return linuxerr.EIO
	}
}

// ptraceArchPrctl does arch_prctl(code, addr) for target, as
// do_arch_prctl_64() does for a tracer in Linux: the bases that it gets go to
// t's memory.
func (t *Task) ptraceArchPrctl(target *Task, code int32, addr hostarch.Addr) error {
	switch code {
	case linux.ARCH_GET_FS:
		_, err := primitive.CopyUint64Out(t, addr, uint64(target.Arch().TLS()))
		return err
	case linux.ARCH_SET_FS:
		if !target.Arch().SetTLS(uintptr(addr)) {
			return linuxerr.EPERM
		}
		return nil
	case linux.ARCH_GET_GS:
		if !platform.SupportsGuestGSBase(target.Kernel().Platform) {
			return linuxerr.EINVAL
		}
		_, err := primitive.CopyUint64Out(t, addr, uint64(target.Arch().GSBase()))
		return err
	case linux.ARCH_SET_GS:
		if !platform.SupportsGuestGSBase(target.Kernel().Platform) {
			return linuxerr.EINVAL
		}
		// As for PTRACE_POKEUSER of the GS base.
		if target.Arch().GSBase() != uintptr(addr) {
			if err := platform.PrepareGuestGSBase(target, target.Kernel().Platform, target.MemoryManager()); err != nil {
				return err
			}
		}
		if !target.Arch().SetGSBase(uintptr(addr)) {
			return linuxerr.EPERM
		}
		return nil
	default:
		return linuxerr.EINVAL
	}
}

// ptraceRegsWritten is called after t's tracer wrote t's general registers,
// with t in a frozen ptrace-stop. Linux decides whether to restart an
// interrupted system call from the registers as get_signal() returns
// (arch_do_signal_or_restart() and handle_signal() in
// arch/x86/kernel/signal.c), so the registers that a tracer writes in a stop
// entered there decide it, whatever t did before the stop: a debugger that
// called a function in a task it stopped in a system call (gdb's "call",
// vgdb's call of its gdbserver) puts back the registers it saved, and the
// system call restarts. t checks its registers for a restart as it resumes.
func (t *Task) ptraceRegsWritten() {
	t.tg.signalHandlers.mu.Lock()
	defer t.tg.signalHandlers.mu.Unlock()
	if s, ok := t.stop.(*ptraceStop); ok && s.getSignal {
		t.haveSyscallReturn = true
	}
}

// syscallExitStepInfo returns the signal that reports a single step that made
// a system call as the system call returns, as Linux's
// user_single_step_report() (arch/x86/kernel/ptrace.c) sends it: a SIGTRAP of
// code TRAP_BRKPT at the instruction past the system call.
func (t *Task) syscallExitStepInfo() *linux.SignalInfo {
	info := &linux.SignalInfo{
		Signo: int32(linux.SIGTRAP),
		Code:  linux.TRAP_BRKPT,
	}
	info.SetAddr(uint64(t.Arch().IP()))
	return info
}
