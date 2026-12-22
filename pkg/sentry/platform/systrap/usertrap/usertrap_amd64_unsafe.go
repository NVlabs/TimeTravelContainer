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

//go:build amd64
// +build amd64

package usertrap

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"unsafe"

	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/marshal/primitive"
	"gvisor.dev/gvisor/pkg/sentry/arch"
	"gvisor.dev/gvisor/pkg/sentry/platform/systrap/sysmsg"
	"gvisor.dev/gvisor/pkg/usermem"
)

// addTrapLocked constructs a trampoline for a specified syscall.
//
// mm.UserTrap.Lock has to be taken.
func (s *State) addTrapLocked(ctx context.Context, ac *arch.Context64, mm memoryManager, sysno uint32) (uint64, error) {
	trapAddr, err := s.newTrapLocked(ctx, mm, guardNone)
	if err != nil {
		return 0, err
	}
	return writeTrap(ctx, mm, trapAddr, sysnoTrapCode(uint64(trapAddr), uint64(ac.IP()), sysno))
}

// addStackMovTrapLocked constructs a trampoline for a syscall whose number is
// already in %rax, which runs mov, an isStackMov instruction, first.
//
// mm.UserTrap.Lock has to be taken.
func (s *State) addStackMovTrapLocked(ctx context.Context, ac *arch.Context64, mm memoryManager, mov []byte) (uint64, error) {
	trapAddr, err := s.newTrapLocked(ctx, mm, guardNone)
	if err != nil {
		return 0, err
	}
	return writeTrap(ctx, mm, trapAddr, stackMovTrapCode(uint64(trapAddr), uint64(ac.IP()), mov))
}

// addXorCmpTrapLocked constructs a trampoline for the syscall of xorCmpCode,
// which returns to ac.IP().
//
// mm.UserTrap.Lock has to be taken.
func (s *State) addXorCmpTrapLocked(ctx context.Context, ac *arch.Context64, mm memoryManager) (uint64, error) {
	trapAddr, err := s.newTrapLocked(ctx, mm, guardXorCmp)
	if err != nil {
		return 0, err
	}
	return writeTrap(ctx, mm, trapAddr, xorCmpTrapCode(uint64(trapAddr), uint64(ac.IP())))
}

// addGoSyscallTrapLocked constructs a trampoline for goSyscallCode at site,
// which goSyscallReachable must reach.
//
// mm.UserTrap.Lock has to be taken.
func (s *State) addGoSyscallTrapLocked(ctx context.Context, mm memoryManager, site hostarch.Addr) (uint64, error) {
	trapAddr, err := s.newTrapLocked(ctx, mm, guardGoSyscall)
	if err != nil {
		return 0, err
	}
	trap, ok := goSyscallTrapCode(uint64(trapAddr), uint64(site))
	if !ok {
		return 0, fmt.Errorf("the usertrap at %#x does not reach %#x", trapAddr, site)
	}
	return writeTrap(ctx, mm, trapAddr, trap)
}

func writeTrap(ctx context.Context, mm memoryManager, trapAddr hostarch.Addr, trap []byte) (uint64, error) {
	iocc := usermem.IOCopyContext{
		Ctx: ctx,
		IO:  mm,
		Opts: usermem.IOOpts{
			IgnorePermissions: true,
		},
	}
	_, err := primitive.CopyByteSliceOut(&iocc, trapAddr, trap[:])
	return uint64(trapAddr), err
}

// sysnoTrapCode returns the code of the trap at trapAddr that replaces "mov
// sysno, %eax; syscall", whose syscall returns to retAddr.
func sysnoTrapCode(trapAddr, retAddr uint64, sysno uint32) []byte {
	// First eight bytes is an address which points to the 9th byte, they
	// are used as an argument for the jmp instruction.
	//
	// Then here is the code of the syscall trampoline.
	// First, we need to lock the sysmsg struct by setting StatePrep. This
	// is used to synchronise with sighandler which uses the same struct
	// sysmsg. And we need to guarantee that the current thread will not be
	// interrupted in syshandler, because the sysmsg struct isn't saved on
	// S/R.
	// A thread stack can't be change, so the call instruction can't be
	// used and we need to save values of stack and instruction registers,
	// switch to the syshandler stack and call the jmp instruction to
	// syshandler:
	// mov    sysmsg.ThreadStatePrep, %gs:offset(msg.State)
	// mov    %rsp,%gs:0x20 // msg.AppStack
	// mov    %gs:0x18,%rsp // msg.SyshandlerStack
	// movabs $ret_addr, %rax
	// mov    %rax,%gs:0x8  // msg.RetAddr
	// mov    sysno,%eax
	// jmpq   *%gs:0x10     // msg.Syshandler
	trap := []byte{0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
		// msg.State = sysmsg.ThreadStatePrep
		/*08*/ 0x65, 0xc7, 0x04, 0x25, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, // mov $X, %gs:OFFSET
		/*20*/ 0x65, 0x48, 0x89, 0x24, 0x25, 0x20, 0x00, 0x00, 0x00, // mov    %rsp,%gs:0x20
		/*29*/ 0x65, 0x48, 0x8b, 0x24, 0x25, 0x18, 0x00, 0x00, 0x00, // mov    %gs:0x18,%rsp
		/*38*/ 0x48, 0xb8, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, // movabs $ret_addr, %rax
		/*48*/ 0x65, 0x48, 0x89, 0x04, 0x25, 0x08, 0x00, 0x00, 0x00, // mov    %rax,%gs:0x8
		/*57*/ 0xb8, 0x00, 0x00, 0x00, 0x00, // mov    sysno,%eax
		/*62*/ 0x65, 0xff, 0x24, 0x25, 0x10, 0x00, 0x00, 0x00, // jmpq *%gs:0x10
	}
	binary.LittleEndian.PutUint64(trap[40:48], retAddr)
	binary.LittleEndian.PutUint32(trap[58:62], sysno)
	binary.LittleEndian.PutUint64(trap[:8], trapAddr+8)

	var msg *sysmsg.Msg
	binary.LittleEndian.PutUint32(trap[12:16], uint32(unsafe.Offsetof(msg.State)))
	binary.LittleEndian.PutUint32(trap[16:20], uint32(sysmsg.ThreadStatePrep))
	binary.LittleEndian.PutUint32(trap[25:29], uint32(unsafe.Offsetof(msg.AppStack)))
	binary.LittleEndian.PutUint32(trap[34:38], uint32(unsafe.Offsetof(msg.SyshandlerStack)))
	binary.LittleEndian.PutUint32(trap[53:57], uint32(unsafe.Offsetof(msg.RetAddr)))
	binary.LittleEndian.PutUint32(trap[66:70], uint32(unsafe.Offsetof(msg.Syshandler)))
	return trap
}

// stackMovTrapCode returns the code of the trap at trapAddr that replaces
// "mov; syscall", mov being an isStackMov instruction, whose syscall returns
// to retAddr.
//
// It runs its copy of mov first, on the application stack and before
// syshandler may defer signals, as the original did. It leaves %rax, the
// syscall number, and passes the return address in %rcx, which a syscall
// instruction sets to it too. HandleFault resumes threads that ran the
// original mov at stackMovTrapResume, past the copy.
func stackMovTrapCode(trapAddr, retAddr uint64, mov []byte) []byte {
	// mov    (the copy)
	// mov    sysmsg.ThreadStatePrep, %gs:offset(msg.State)
	// mov    %rsp,%gs:0x20 // msg.AppStack
	// mov    %gs:0x18,%rsp // msg.SyshandlerStack
	// movabs $ret_addr, %rcx
	// mov    %rcx,%gs:0x8  // msg.RetAddr
	// jmpq   *%gs:0x10     // msg.Syshandler
	trap := []byte{0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
		/*08*/ 0x00, 0x00, 0x00, 0x00, 0x00, // mov (the copy)
		/*13*/ 0x65, 0xc7, 0x04, 0x25, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, // mov $X, %gs:OFFSET
		/*25*/ 0x65, 0x48, 0x89, 0x24, 0x25, 0x20, 0x00, 0x00, 0x00, // mov    %rsp,%gs:0x20
		/*34*/ 0x65, 0x48, 0x8b, 0x24, 0x25, 0x18, 0x00, 0x00, 0x00, // mov    %gs:0x18,%rsp
		/*43*/ 0x48, 0xb9, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, // movabs $ret_addr, %rcx
		/*53*/ 0x65, 0x48, 0x89, 0x0c, 0x25, 0x08, 0x00, 0x00, 0x00, // mov    %rcx,%gs:0x8
		/*62*/ 0x65, 0xff, 0x24, 0x25, 0x10, 0x00, 0x00, 0x00, // jmpq *%gs:0x10
	}
	binary.LittleEndian.PutUint64(trap[:8], trapAddr+8)
	copy(trap[8:stackMovTrapResume], mov)
	binary.LittleEndian.PutUint64(trap[stackMovTrapRetAddr:stackMovTrapRetAddr+8], retAddr)

	var msg *sysmsg.Msg
	binary.LittleEndian.PutUint32(trap[17:21], uint32(unsafe.Offsetof(msg.State)))
	binary.LittleEndian.PutUint32(trap[21:25], uint32(sysmsg.ThreadStatePrep))
	binary.LittleEndian.PutUint32(trap[30:34], uint32(unsafe.Offsetof(msg.AppStack)))
	binary.LittleEndian.PutUint32(trap[39:43], uint32(unsafe.Offsetof(msg.SyshandlerStack)))
	binary.LittleEndian.PutUint32(trap[58:62], uint32(unsafe.Offsetof(msg.RetAddr)))
	binary.LittleEndian.PutUint32(trap[66:70], uint32(unsafe.Offsetof(msg.Syshandler)))
	return trap
}

// xorCmpTrapRetAddr is the offset of the return address in a trapXorCmp trap
// (the immediate of its movabs).
const xorCmpTrapRetAddr = 40

// xorCmpTrapCode returns the code of the trap at trapAddr that replaces
// xorCmpCode, whose syscall returns to retAddr, the cmp.
//
// It is sysnoTrapCode's, but enters syshandler with XorCmpSysno, which a
// 7-byte mov sign-extends from its 32-bit immediate. Builds that do not know
// this kind of trap do not take it for one of another kind.
func xorCmpTrapCode(trapAddr, retAddr uint64) []byte {
	// mov    sysmsg.ThreadStatePrep, %gs:offset(msg.State)
	// mov    %rsp,%gs:0x20 // msg.AppStack
	// mov    %gs:0x18,%rsp // msg.SyshandlerStack
	// movabs $ret_addr, %rax
	// mov    %rax,%gs:0x8  // msg.RetAddr
	// mov    $XorCmpSysno,%rax
	// jmpq   *%gs:0x10     // msg.Syshandler
	trap := sysnoTrapCode(trapAddr, retAddr, 0)[:57]
	trap = append(trap,
		/*57*/ 0x48, 0xc7, 0xc0, 0x00, 0x00, 0x00, 0x00, // mov $XorCmpSysno, %rax
		/*64*/ 0x65, 0xff, 0x24, 0x25, 0x00, 0x00, 0x00, 0x00, // jmpq *%gs:0x10
	)
	binary.LittleEndian.PutUint32(trap[60:64], uint32(XorCmpSysno&0xffffffff))
	var msg *sysmsg.Msg
	binary.LittleEndian.PutUint32(trap[68:72], uint32(unsafe.Offsetof(msg.Syshandler)))
	return trap
}

// Offsets in a trapGoSyscall trap (goSyscallTrapCode).
const (
	// goSyscallTrapResume is the offset past the trap's copy of the mov.
	goSyscallTrapResume = 8 + goSyscallMovLen
	// goSyscallTrapRestart is the offset of the jmp where a syscall that the
	// Sentry restarts resumes, arch.SyscallWidth before goSyscallTrapRet.
	goSyscallTrapRestart = 62
	// goSyscallTrapRet is the offset of the trap's copy of the cmp, where its
	// syscall returns.
	goSyscallTrapRet = 64
	// goSyscallTrapBack is the offset of the jmp back past the cmp of the
	// code the trap replaced.
	goSyscallTrapBack = 70
	// goSyscallTrapToSyscall is the offset of the jmp to the syscall of the
	// code the trap replaced.
	goSyscallTrapToSyscall = 75
)

// goSyscallTrapCode returns the code of the trap at trapAddr that replaces
// goSyscallCode at site, and whether its jmps back reach site, as they do
// from every trap for a site that goSyscallReachable accepts.
//
// It runs its copy of the mov first, as stackMovTrapCode does, and enters
// syshandler with %rax, the syscall number, as it is. The syscall returns to
// the trap's copy of the cmp, which then jumps back past the code the patch
// replaced. A syscall that the Sentry restarts resumes arch.SyscallWidth
// bytes before the copy of the cmp, at a jmp to the jmp to the site's
// syscall: there the patch's guard, the first byte of trapAddr
// (guardsGoSyscall), faults, and HandleFault resumes the thread past the
// trap's copy of the mov, as one that ran the original mov. None of the code
// from the restart on uses GS, which is not the stub's on a platform without
// usertraps, nor once Disable retired the patch, when the jmp finds the
// syscall the patch replaced. Systrap reports the syscall at the cmp of the
// code the patch replaced (GoSyscallReturn), and UnwindTrap moves a context
// that stopped in this code there, so that a signal handler sees where the
// syscall returns natively.
func goSyscallTrapCode(trapAddr, site uint64) ([]byte, bool) {
	// mov    %rbx,%rdi                 (the copy)
	// movl   $ThreadStatePrep, %gs:offset(msg.State)
	// mov    %rsp,%gs:0x20             // msg.AppStack
	// mov    %gs:0x18,%rsp             // msg.SyshandlerStack
	// movq   $trapAddr+64,%gs:0x8      // msg.RetAddr
	// jmpq   *%gs:0x10                 // msg.Syshandler
	// jmp    1f                        // A restarted syscall.
	// cmp    $-4095,%rax               // The syscall returns here.
	// jmp    site+11
	// 1: jmp site+3
	trap := []byte{0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
		/*08*/ 0x48, 0x89, 0xdf, // mov %rbx,%rdi (the copy)
		/*11*/ 0x65, 0xc7, 0x04, 0x25, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, // movl $X, %gs:OFFSET
		/*23*/ 0x65, 0x48, 0x89, 0x24, 0x25, 0x00, 0x00, 0x00, 0x00, // mov    %rsp,%gs:OFFSET
		/*32*/ 0x65, 0x48, 0x8b, 0x24, 0x25, 0x00, 0x00, 0x00, 0x00, // mov    %gs:OFFSET,%rsp
		/*41*/ 0x65, 0x48, 0xc7, 0x04, 0x25, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, // movq $X, %gs:OFFSET
		/*54*/ 0x65, 0xff, 0x24, 0x25, 0x00, 0x00, 0x00, 0x00, // jmpq *%gs:OFFSET
		/*62*/ 0xeb, goSyscallTrapToSyscall - goSyscallTrapRet, // jmp goSyscallTrapToSyscall
		/*64*/ 0x48, 0x3d, 0x01, 0xf0, 0xff, 0xff, // cmp $-4095,%rax
		/*70*/ 0xe9, 0x00, 0x00, 0x00, 0x00, // jmp site+11
		/*75*/ 0xe9, 0x00, 0x00, 0x00, 0x00, // jmp site+3
	}
	back := int64(site) + int64(len(goSyscallCode)) - int64(trapAddr+goSyscallTrapToSyscall)
	toSyscall := int64(site) + goSyscallMovLen - int64(trapAddr+trapSize)
	if back != int64(int32(back)) || toSyscall != int64(int32(toSyscall)) {
		return nil, false
	}
	binary.LittleEndian.PutUint64(trap[:8], trapAddr+8)
	copy(trap[8:goSyscallTrapResume], goSyscallCode[:goSyscallMovLen])
	var msg *sysmsg.Msg
	binary.LittleEndian.PutUint32(trap[15:19], uint32(unsafe.Offsetof(msg.State)))
	binary.LittleEndian.PutUint32(trap[19:23], uint32(sysmsg.ThreadStatePrep))
	binary.LittleEndian.PutUint32(trap[28:32], uint32(unsafe.Offsetof(msg.AppStack)))
	binary.LittleEndian.PutUint32(trap[37:41], uint32(unsafe.Offsetof(msg.SyshandlerStack)))
	binary.LittleEndian.PutUint32(trap[46:50], uint32(unsafe.Offsetof(msg.RetAddr)))
	binary.LittleEndian.PutUint32(trap[50:54], uint32(trapAddr+goSyscallTrapRet))
	binary.LittleEndian.PutUint32(trap[58:62], uint32(unsafe.Offsetof(msg.Syshandler)))
	binary.LittleEndian.PutUint32(trap[goSyscallTrapBack+1:goSyscallTrapToSyscall], uint32(int32(back)))
	binary.LittleEndian.PutUint32(trap[goSyscallTrapToSyscall+1:], uint32(int32(toSyscall)))
	return trap, true
}

// goSyscallTrapSite returns the address of the code that the trap at trapAddr,
// whose code is trapCode, replaced, and whether it is a trapGoSyscall trap,
// which it checks whole.
func goSyscallTrapSite(trapAddr hostarch.Addr, trapCode []byte) (uint64, bool) {
	if len(trapCode) != trapSize {
		return 0, false
	}
	back := int32(binary.LittleEndian.Uint32(trapCode[goSyscallTrapBack+1 : goSyscallTrapToSyscall]))
	site := int64(trapAddr) + goSyscallTrapToSyscall + int64(back) - int64(len(goSyscallCode))
	if site < 0 {
		return 0, false
	}
	code, ok := goSyscallTrapCode(uint64(trapAddr), uint64(site))
	return uint64(site), ok && bytes.Equal(trapCode, code)
}
