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
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
	"golang.org/x/time/rate"
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/marshal"
	"gvisor.dev/gvisor/pkg/marshal/primitive"
	"gvisor.dev/gvisor/pkg/rand"
	"gvisor.dev/gvisor/pkg/sentry/arch"
	"gvisor.dev/gvisor/pkg/sentry/kernel"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/platform"
	"gvisor.dev/gvisor/pkg/sync"
	"gvisor.dev/gvisor/pkg/usermem"
)

// trapNR is the maximum number of traps what can fit in the trap table.
const trapNR = 256

// trapSize is the size of one trap.
const trapSize = 80

var (
	// jmpInst is the binary code of "jmp *addr".
	jmpInst          = [7]byte{0xff, 0x24, 0x25, 0, 0, 0, 0}
	jmpInstOpcodeLen = 3
	// faultInst is the single byte invalid instruction.
	faultInst = [1]byte{0x6}
	// faultInstOffset is the offset of the syscall instruction.
	faultInstOffset = uintptr(5)
)

// tracerWarnLimiter limits how often the warning about attaching a tracer to a
// process with patched syscalls is logged. Without it, the warning is emitted
// on every syscall the traced process makes.
var tracerWarnLimiter = rate.NewLimiter(rate.Every(time.Minute), 1)

// tableFullLimiter limits how often a full trap table is logged.
var tableFullLimiter = rate.NewLimiter(rate.Every(time.Minute), 1)

type memoryManager interface {
	usermem.IO
	MMap(ctx context.Context, opts memmap.MMapOpts) (hostarch.Addr, error)
	FindVMAByName(ar hostarch.AddrRange, hint string) (hostarch.Addr, uint64, error)
}

// State represents the current state of the trap table.
//
// +stateify savable
type State struct {
	mu        sync.RWMutex `state:"nosave"`
	nextTrap  uint32
	tableAddr hostarch.Addr
	// mode is one of the usertrapMode* values. It is reconstructed from the
	// usertrap table header after address-space fork or restore.
	mode uint32 `state:"nosave"`
	// trappedOnce holds the patchable system call sites that have trapped
	// once in this address space (see trappedBeforeLocked).
	trappedOnce map[hostarch.Addr]struct{} `state:"nosave"`
}

// maxTrappedOnce bounds State.trappedOnce: with as many sites pending, a site
// is patched at its first trap.
const maxTrappedOnce = 1024

// trappedBeforeLocked returns whether the system call at site has trapped
// before in this address space, and remembers that it has if not. A site is
// patched only once it traps again: patching copies the page of code it is
// in, and maps the trap table into the address space the first time, which a
// site that a process runs once does not repay: the start-up of a process
// and of its libraries, its exit, an execve. A site that runs often traps
// once more than it would have.
//
// Preconditions: s.mu must be locked.
func (s *State) trappedBeforeLocked(site hostarch.Addr) bool {
	if _, ok := s.trappedOnce[site]; ok {
		delete(s.trappedOnce, site)
		return true
	}
	if len(s.trappedOnce) >= maxTrappedOnce {
		return true
	}
	if s.trappedOnce == nil {
		s.trappedOnce = make(map[hostarch.Addr]struct{})
	}
	s.trappedOnce[site] = struct{}{}
	return false
}

const (
	usertrapModeUnknown uint32 = iota
	usertrapModeEnabled
	usertrapModeDisabled

	headerFlagDisabled = uint32(1 << 0)
)

// New returns the new state structure.
func New() *State {
	return &State{}
}

func init() {
	platform.RegisterSyscallPatchRetirer(func(ctx context.Context, mm platform.MemoryManager, threads []*arch.Context64) error {
		return RetireForeign(ctx, mm, threads)
	})
}

// +marshal
type header struct {
	nextTrap uint32
	flags    uint32
}

// validNextTrap returns whether nextTrap, from a table's header, can be what
// newTrapLocked left there: up to trapNR+1, as builds before the trap at the
// table's last bytes counted as its last handed out trap trapNR, past the
// table's end (see retireTraps).
func validNextTrap(nextTrap uint32) bool {
	return nextTrap != 0 && nextTrap <= trapNR+1
}

func (s *State) trapAddr(trap uint32) hostarch.Addr {
	return s.tableAddr + hostarch.Addr(trapSize*trap)
}

// initLocked reconstructs the usertrap state from the guest mapping, creating
// the mapping if create is true and it does not exist.
//
// Preconditions: s.mu must be locked.
func (s *State) initLocked(ctx context.Context, mm memoryManager, create bool) error {
	if s.nextTrap != 0 {
		return nil
	}
	task := kernel.TaskFromContext(ctx)
	if task == nil {
		return fmt.Errorf("no task found")
	}
	addr, off, err := mm.FindVMAByName(trapTableAddrRange, tableVMAName)
	if off != 0 {
		return fmt.Errorf("the usertrap vma has been overmounted")
	}
	if err != nil {
		if !create {
			atomic.StoreUint32(&s.mode, usertrapModeEnabled)
			return nil
		}
		addr = trapTableAddrRange.Start
		if task.MemoryManager().MmapLayoutRandomized() {
			addr += hostarch.Addr(rand.Int63n(int64(trapTableAddrRange.Length() - trapTableSize))).RoundDown()
		}
		ctx.Debugf("Map a usertrap vma at %x", addr)
		if err := loadUsertrap(ctx, mm, addr); err != nil {
			return err
		}
		s.nextTrap = 1
		s.tableAddr = addr
		atomic.StoreUint32(&s.mode, usertrapModeEnabled)
		hdr := header{nextTrap: s.nextTrap}
		_, err := hdr.CopyOut(task.OwnCopyContext(usermem.IOOpts{IgnorePermissions: true}), addr)
		return err
	}
	var hdr header
	if _, err := hdr.CopyIn(task.OwnCopyContext(usermem.IOOpts{}), addr); err != nil {
		return err
	}
	if !validNextTrap(hdr.nextTrap) {
		return fmt.Errorf("invalid next usertrap index %d", hdr.nextTrap)
	}
	s.nextTrap = hdr.nextTrap
	s.tableAddr = addr
	if hdr.flags&headerFlagDisabled != 0 {
		atomic.StoreUint32(&s.mode, usertrapModeDisabled)
	} else {
		atomic.StoreUint32(&s.mode, usertrapModeEnabled)
	}
	return nil
}

// GuestGSMode reports whether syscall patching has been retired for this
// address space and guest GS should be installed while application code runs.
func (s *State) GuestGSMode(ctx context.Context, mm memoryManager) (bool, error) {
	if mode := atomic.LoadUint32(&s.mode); mode != usertrapModeUnknown {
		return mode == usertrapModeDisabled, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if atomic.LoadUint32(&s.mode) == usertrapModeUnknown {
		if err := s.initLocked(ctx, mm, false); err != nil {
			return false, err
		}
	}
	return atomic.LoadUint32(&s.mode) == usertrapModeDisabled, nil
}

// freeTrapLocked returns the trap newTrapLocked hands out next, and whether
// it is in the table.
//
// Preconditions: s.mu must be locked.
func (s *State) freeTrapLocked() (uint32, bool) {
	trap := s.nextTrap
	// An entire trap has to be on the same page to avoid memory faults.
	if addr := s.trapAddr(trap); addr/hostarch.PageSize != (addr+trapSize-1)/hostarch.PageSize {
		trap++
	}
	return trap, trap < trapNR
}

// newTrapLocked allocates a new trap entry.
//
// Preconditions: s.mu must be locked.
func (s *State) newTrapLocked(ctx context.Context, mm memoryManager) (hostarch.Addr, error) {
	var hdr header
	task := kernel.TaskFromContext(ctx)
	if task == nil {
		return 0, fmt.Errorf("no task found")
	}

	// nextTrap and the mode are saved in the usertrap VMA so address-space
	// fork and restore can reconstruct them.
	if err := s.initLocked(ctx, mm, true); err != nil {
		return 0, err
	}
	ctx.Debugf("Allocate a new trap: %p %d", s, s.nextTrap)
	trap, ok := s.freeTrapLocked()
	if !ok {
		ctx.Warningf("No space in the trap table")
		return 0, fmt.Errorf("no space in the trap table")
	}
	s.nextTrap = trap + 1
	if s.nextTrap >= trapNR && tableFullLimiter.Allow() {
		ctx.Infof("The usertrap table is full: further system call sites are not patched")
	}
	hdr = header{
		nextTrap: s.nextTrap,
	}
	if _, err := hdr.CopyOut(task.OwnCopyContext(usermem.IOOpts{IgnorePermissions: true}), s.tableAddr); err != nil {
		return 0, err
	}
	return s.trapAddr(trap), nil
}

// trapTableAddrRange is the range where a trap table can be placed.
//
// The value has to be below 2GB and the high two bytes has to be an invalid
// instruction.  In case of 0x60000, the high two bytes is 0x6. This is "push
// es" in x86 and the bad instruction on x64.
var trapTableAddrRange = hostarch.AddrRange{Start: 0x60000, End: 0x70000}

const (
	trapTableSize = hostarch.Addr(trapNR * trapSize)

	tableVMAName = "[usertrap]"
)

// LoadUsertrap maps the usertrap table into the address space.
func loadUsertrap(ctx context.Context, mm memoryManager, addr hostarch.Addr) error {
	size, _ := hostarch.Addr(trapTableSize).RoundUp()
	// Force is true because Addr is below MinUserAddress.
	_, err := mm.MMap(ctx, memmap.MMapOpts{
		Force:     true,
		Unmap:     true,
		Fixed:     true,
		Addr:      addr,
		Length:    uint64(size),
		Private:   true,
		Name:      tableVMAName,
		MLockMode: memmap.MLockEager,
		// App threads may be in the middle of executing trampoline code
		// when another thread patches a syscall, writing to the table.
		// If the table is marked COW (i.e. due to fork()), the pages
		// unmap under the threads in the middle of a trampoline, causing
		// a fault and corrupting state.
		EagerForkCopy: true,
		// Prevent users from tampering with the usertrap table.
		Sealed: true,
		Perms: hostarch.AccessType{
			Write:   false,
			Read:    true,
			Execute: true,
		},
		MaxPerms: hostarch.AccessType{
			Write:   true,
			Read:    true,
			Execute: true,
		},
	})
	if err != nil {
		return err
	}

	return nil
}

// PatchSyscall changes the syscall instruction into a function call.
func (s *State) PatchSyscall(ctx context.Context, ac *arch.Context64, mm memoryManager) error {
	task := kernel.TaskFromContext(ctx)
	if task == nil {
		return fmt.Errorf("no task found")
	}

	// Skip syscall patching when the task is being ptraced, because
	// single-stepping and other debugger features are incompatible with
	// the "syshandler" routine used to handle patched syscalls (see
	// syshandler_amd64.S). This incompatibility can result in inconsistent
	// process states and failures (e.g. SIGSEGV).
	// TODO(gvisor.dev/issue/11649): for a full fix we'd need to roll back
	//     existing patched syscalls, in case the traced program was patched
	//     before being traced (e.g. PTRACE_ATTACH on an already running
	//     process).
	s.mu.Lock()
	defer s.mu.Unlock()
	if atomic.LoadUint32(&s.mode) == usertrapModeDisabled {
		return nil
	}
	if task.Tracer() != nil {
		if s.nextTrap > 0 && tracerWarnLimiter.Allow() {
			ctx.Warningf("LIKELY ERROR: Attached tracer to process with patched syscalls (traps %d)! Systrap is not fully compatible with ptrace/debuggers, program may die unexpectedly soon! Use `--systrap-disable-syscall-patching` as a workaround.", s.nextTrap)
		}
		return nil
	}
	if s.nextTrap >= trapNR {
		// The trap table is full: the system call stays a trap.
		return nil
	}

	sysno := ac.SyscallNo()
	patchAddr := ac.IP() - uintptr(len(jmpInst))
	if !s.trappedBeforeLocked(hostarch.Addr(patchAddr)) {
		return nil
	}

	prevCode := make([]uint8, len(jmpInst))
	if _, err := primitive.CopyUint8SliceIn(task, hostarch.Addr(patchAddr), prevCode); err != nil {
		return err
	}

	// Only patch exact instruction sequences: "mov $sysno, %eax; syscall", or
	// one isStackMov instruction and syscall. Checking only the first byte is
	// unsafe: for a syscall reached through a branch, the 5 bytes before the
	// syscall instruction are unrelated code and may coincidentally begin with
	// 0xb8. This is especially common in JIT-generated code. Replacing that
	// code corrupts the application.
	var kind trapKind
	switch {
	case isPatchableSyscall(prevCode, sysno):
		kind = trapSysno
	case isStackMovSyscall(prevCode):
		kind = trapStackMov
	default:
		return nil
	}
	ctx.Debugf("Found the pattern at ip %x:sysno %d kind %d", patchAddr, sysno, kind)

	var trapAddr uint64
	var err error
	if kind == trapSysno {
		trapAddr, err = s.addTrapLocked(ctx, ac, mm, uint32(sysno))
	} else {
		trapAddr, err = s.addStackMovTrapLocked(ctx, ac, mm, prevCode[:stackMovLen])
	}
	if trapAddr == 0 || err != nil {
		ctx.Warningf("Failed to add a new trap: %v", err)
		return nil
	}

	// Replace the instructions with "jmp trapAddr".
	newCode := make([]uint8, len(jmpInst))
	copy(newCode[:jmpInstOpcodeLen], jmpInst[:jmpInstOpcodeLen])
	binary.LittleEndian.PutUint32(newCode[jmpInstOpcodeLen:], uint32(trapAddr))
	if newCode[faultInstOffset] != faultInst[0] {
		// Never: trapTableAddrRange puts the third byte of every trap
		// address, where the syscall instruction was, at faultInst.
		return fmt.Errorf("usertrap at %#x does not guard the syscall", trapAddr)
	}

	ctx.Debugf("Apply the binary patch addr %x trap addr %x (%v -> %v)", patchAddr, trapAddr, prevCode, newCode)

	ignorePermContext := task.OwnCopyContext(usermem.IOOpts{IgnorePermissions: true})
	faultInstB := primitive.ByteSlice(faultInst[:])
	if kind == trapStackMov {
		// The mov does not begin with the opcode of "mov sysno, %eax", so
		// a partly written jmp would not decode as that mov up to the
		// invalid byte, as below. Make both instruction boundaries invalid
		// first. A thread that faults on the syscall has run the mov, and
		// HandleFault resumes it in the trap past the copy of the mov; one
		// that faults on the mov restarts there, at the jmp. Then write the
		// bytes no thread decodes from, the jmp's first byte last.
		for _, off := range []uintptr{faultInstOffset, 0} {
			if _, err := faultInstB.CopyOut(ignorePermContext, hostarch.Addr(patchAddr+off)); err != nil {
				return err
			}
		}
		if _, err := primitive.CopyUint8SliceOut(ignorePermContext, hostarch.Addr(patchAddr+1), newCode[1:faultInstOffset]); err != nil {
			return err
		}
		if _, err := primitive.CopyUint8SliceOut(ignorePermContext, hostarch.Addr(patchAddr+faultInstOffset+1), newCode[faultInstOffset+1:]); err != nil {
			return err
		}
		if _, err := primitive.CopyUint8SliceOut(ignorePermContext, hostarch.Addr(patchAddr), newCode[0:1]); err != nil {
			return err
		}
		return nil
	}

	// The patch can't be applied atomically, so we need to
	// guarantee that in each moment other threads will read a
	// valid set of instructions, detect any inconsistent states
	// and restart the patched code if so.
	//
	// A subtle aspect is the address at which the user trap table
	// is always mapped which is 0x60000. The first byte of this is
	// 0x06 which is an invalid opcode. That’s why when we
	// overwrite all the bytes but the first 1 in the second step
	// it works fine since the jump address still writes a 0x6 at
	// the location of the first byte of syscall instruction that
	// we are removing and any threads reading the instructions
	// will still fault at the same place.
	//
	// Another subtle aspect is the second step is done using a
	// regular non-atomic write which means a thread decoding the
	// mov instruction could read a garbage value of the immediate
	// operand for the ‘mov sysyno, %eax” instruction. But it
	// doesn’t matter since we don’t change the first byte which is
	// the one that contains the opcode. Also since the thread will
	// fault on the 0x6 right after and will be restarted with the
	// patched code the mov reading a garbage immediate operand
	// doesn’t impact correctness.

	// The patch is applied in three steps:
	//
	// The first step is to replace the first byte of the syscall
	// instruction by one-byte invalid instruction (0x06), so that
	// other threads which have passed the mov instruction fault on
	// the invalid instruction and restart a patched code.
	if _, err := faultInstB.CopyOut(ignorePermContext, hostarch.Addr(patchAddr+faultInstOffset)); err != nil {
		return err
	}
	// The second step is to replace all bytes except the first one
	// which is the opcode of the mov instruction, so that the first
	// five bytes remain "mov XXX, %rax".
	if _, err := primitive.CopyUint8SliceOut(ignorePermContext, hostarch.Addr(patchAddr+1), newCode[1:]); err != nil {
		return err
	}
	// The final step is to replace the first byte of the patch.
	// After this point, all threads will read the valid jmp
	// instruction.
	if _, err := primitive.CopyUint8SliceOut(ignorePermContext, hostarch.Addr(patchAddr), newCode[0:1]); err != nil {
		return err
	}
	return nil
}

// Disable atomically retires all syscall patches in mm and prevents creation
// of new ones. The disabled bit is stored in the usertrap VMA so it survives
// address-space fork, checkpoint/restore, TTC live fork, and dehydration.
func (s *State) Disable(ctx context.Context, mm memoryManager) error {
	task := kernel.TaskFromContext(ctx)
	if task == nil {
		return fmt.Errorf("no task found")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if atomic.LoadUint32(&s.mode) == usertrapModeDisabled {
		return nil
	}
	if err := s.initLocked(ctx, mm, true); err != nil {
		return err
	}

	ignorePermContext := task.OwnCopyContext(usermem.IOOpts{IgnorePermissions: true})
	if err := retireTraps(ignorePermContext, s.tableAddr, s.nextTrap); err != nil {
		return err
	}

	hdr := header{nextTrap: s.nextTrap, flags: headerFlagDisabled}
	if _, err := hdr.CopyOut(ignorePermContext, s.tableAddr); err != nil {
		return fmt.Errorf("persisting disabled usertrap mode: %w", err)
	}
	atomic.StoreUint32(&s.mode, usertrapModeDisabled)
	return nil
}

// retireTraps restores the code of the syscalls patched to jump to traps 1 to
// nextTrap-1 of the table at tableAddr, through cc, which ignores memory
// permissions so that patched code the application made unreadable is
// restored too. A site the application has since changed or unmapped stays
// as it is.
func retireTraps(cc marshal.CopyContext, tableAddr hostarch.Addr, nextTrap uint32) error {
	for trap := uint32(1); trap < nextTrap; trap++ {
		trapAddr := tableAddr + hostarch.Addr(trapSize*trap)
		trapCode := make([]byte, trapSize)
		if _, err := primitive.CopyUint8SliceIn(cc, trapAddr, trapCode); err != nil {
			if trap == trapNR {
				// Builds before the trap at the table's last bytes counted
				// as its last handed out this one, past the table's end,
				// whose write failed unless something was mapped there.
				continue
			}
			return fmt.Errorf("reading usertrap %d: %w", trap, err)
		}
		// parseTrap fully validates the fields needed to reconstruct the
		// patch; the trap table is guest-mapped and therefore untrusted.
		kind, returnAddr, original := parseTrap(trapAddr, trapCode)
		if kind == trapNone || returnAddr < uint64(len(jmpInst)) {
			continue
		}
		patchAddr := hostarch.Addr(returnAddr - uint64(len(jmpInst)))

		expectedPatch := jmpInst
		binary.LittleEndian.PutUint32(expectedPatch[jmpInstOpcodeLen:], uint32(trapAddr))
		current := make([]byte, len(jmpInst))
		if _, err := primitive.CopyUint8SliceIn(cc, patchAddr, current); err != nil {
			// The patched mapping may have been legitimately unmapped since the
			// trap was allocated.
			continue
		}
		if !bytes.Equal(current, expectedPatch[:]) {
			// Do not overwrite code that the application changed after TTC
			// installed the patch.
			continue
		}

		// Reverse the installation protocol. The invalid first byte makes
		// concurrent entrants fault until the complete original instruction
		// sequence is visible; HandleFault restarts them after this lock drops.
		faultInstB := primitive.ByteSlice(faultInst[:])
		if _, err := faultInstB.CopyOut(cc, patchAddr); err != nil {
			return fmt.Errorf("arming usertrap retirement at %#x: %w", patchAddr, err)
		}
		if kind == trapStackMov {
			// The syscall's first byte, the jmp's at faultInstOffset, stays
			// invalid until the rest of the mov and the syscall's second
			// byte are back: a thread there ran the mov and resumes at the
			// syscall.
			if _, err := primitive.CopyUint8SliceOut(cc, patchAddr+1, original[1:faultInstOffset]); err != nil {
				_, _ = primitive.CopyUint8SliceOut(cc, patchAddr, expectedPatch[:1])
				return fmt.Errorf("retiring usertrap at %#x: %w", patchAddr, err)
			}
			if _, err := primitive.CopyUint8SliceOut(cc, patchAddr+hostarch.Addr(faultInstOffset)+1, original[faultInstOffset+1:]); err != nil {
				return fmt.Errorf("retiring usertrap at %#x: %w", patchAddr, err)
			}
			if _, err := primitive.CopyUint8SliceOut(cc, patchAddr+hostarch.Addr(faultInstOffset), original[faultInstOffset:faultInstOffset+1]); err != nil {
				return fmt.Errorf("retiring usertrap at %#x: %w", patchAddr, err)
			}
			if _, err := primitive.CopyUint8SliceOut(cc, patchAddr, original[:1]); err != nil {
				return fmt.Errorf("completing usertrap retirement at %#x: %w", patchAddr, err)
			}
			continue
		}
		if _, err := primitive.CopyUint8SliceOut(cc, patchAddr+1, original[1:]); err != nil {
			// Best effort: restore the old jump opcode so a failed transition
			// does not strand the instruction at the fault byte.
			_, _ = primitive.CopyUint8SliceOut(cc, patchAddr, expectedPatch[:1])
			return fmt.Errorf("retiring usertrap at %#x: %w", patchAddr, err)
		}
		if _, err := primitive.CopyUint8SliceOut(cc, patchAddr, original[:1]); err != nil {
			return fmt.Errorf("completing usertrap retirement at %#x: %w", patchAddr, err)
		}
	}
	return nil
}

// RetireForeign restores the code of every syscall that systrap patched in
// mm, for a platform that does not run usertraps, as Disable does, and moves
// each of threads, the registers of the threads that use mm, that stopped at
// a trap's first instructions to where the patched code would have stopped,
// as UnwindTrap does. A process that ran on systrap may be restored on KVM,
// or on systrap with patching disabled, where a trap's stores through GS
// would fault; systrap stops a thread that it interrupts there without
// unwinding it, since the trap goes on when the thread resumes. The table
// keeps its traps and stays enabled: a copy of a patch elsewhere still
// jumps to the trap it jumped to, and if the process comes back to systrap,
// systrap patches its syscalls again with new traps.
func RetireForeign(ctx context.Context, mm memoryManager, threads []*arch.Context64) error {
	addr, off, err := mm.FindVMAByName(trapTableAddrRange, tableVMAName)
	if err != nil {
		// Systrap patched no syscall in mm.
		return nil
	}
	if off != 0 {
		return fmt.Errorf("the usertrap vma has been overmounted")
	}
	cc := &usermem.IOCopyContext{Ctx: ctx, IO: mm, Opts: usermem.IOOpts{IgnorePermissions: true}}
	for _, ac := range threads {
		unwindTrap(cc, ac)
	}
	var hdr header
	if _, err := hdr.CopyIn(cc, addr); err != nil {
		return fmt.Errorf("reading the usertrap header: %w", err)
	}
	if hdr.flags&headerFlagDisabled != 0 {
		// Disable retired the patches when the process set GS.
		return nil
	}
	if !validNextTrap(hdr.nextTrap) {
		return fmt.Errorf("invalid next usertrap index %d", hdr.nextTrap)
	}
	return retireTraps(cc, addr, hdr.nextTrap)
}

func isPatchableSyscall(code []byte, sysno uintptr) bool {
	if len(code) != len(jmpInst) || sysno != uintptr(uint32(sysno)) {
		return false
	}
	return code[0] == 0xb8 &&
		binary.LittleEndian.Uint32(code[1:5]) == uint32(sysno) &&
		code[5] == 0x0f && code[6] == 0x05
}

// stackMovLen is the length of the instructions isStackMov accepts. With the
// two bytes of syscall, they fill a jmpInst, and the syscall starts at
// faultInstOffset, as after "mov sysno, %eax".
const stackMovLen = 5

// isStackMov reports whether code is one instruction that a trap can run in
// its place before a syscall: a 64-bit mov between a register and an 8-bit
// displacement off %rsp or %r12, which does not load %rsp.
//
// Since glibc 2.41, every cancellable syscall (read, write, close, recv...)
// leaves glibc from one of two sites that end so, with the syscall number in
// a register: "mov disp8(%rsp),%rax; syscall" and "mov %r11,disp8(%rsp);
// syscall". syscall(3) ends with "mov disp8(%rsp),%r9; syscall".
func isStackMov(code []byte) bool {
	if len(code) != stackMovLen {
		return false
	}
	rex, op, modrm, sib := code[0], code[1], code[2], code[3]
	// REX.W, without REX.X: a SIB index of 100 is then no index.
	if rex&0xfa != 0x48 || (op != 0x89 && op != 0x8b) {
		return false
	}
	// Mod 01, an 8-bit displacement, with a SIB byte without index or
	// scale whose base is %rsp (%r12 with REX.B).
	if modrm&0xc7 != 0x44 || sib != 0x24 {
		return false
	}
	// A load into %rsp would move the stack that the trap saves.
	reg := (rex&0x4)<<1 | (modrm>>3)&0x7
	return op != 0x8b || reg != 4
}

// isStackMovSyscall reports whether code is an isStackMov instruction followed
// by syscall.
func isStackMovSyscall(code []byte) bool {
	return len(code) == len(jmpInst) && isStackMov(code[:stackMovLen]) &&
		code[stackMovLen] == 0x0f && code[stackMovLen+1] == 0x05
}

// trapKind is the kind of code a trap replaces.
type trapKind int

const (
	// trapNone is not a valid trap.
	trapNone trapKind = iota
	// trapSysno replaces "mov sysno, %eax; syscall" (sysnoTrapCode).
	trapSysno
	// trapStackMov replaces "mov; syscall", mov being an isStackMov
	// instruction (stackMovTrapCode).
	trapStackMov
)

const (
	// stackMovTrapResume is the offset in a trapStackMov trap past its copy
	// of the mov.
	stackMovTrapResume = 8 + stackMovLen
	// stackMovTrapRetAddr is the offset of the return address in a
	// trapStackMov trap (the immediate of its movabs).
	stackMovTrapRetAddr = 45
)

// parseTrap returns the kind of the trap at trapAddr whose code is trapCode,
// the address its syscall returns to, and the code its jmp replaced. The trap
// table is guest-mapped, so everything is validated.
func parseTrap(trapAddr hostarch.Addr, trapCode []byte) (kind trapKind, retAddr uint64, original [7]byte) {
	// Padding entries and entries never fully initialized have no self
	// pointer.
	if !trapTableAddrRange.Contains(trapAddr) || len(trapCode) != trapSize ||
		binary.LittleEndian.Uint64(trapCode[:8]) != uint64(trapAddr)+8 {
		return trapNone, 0, original
	}
	switch {
	case trapCode[57] == 0xb8:
		original = [7]byte{0xb8, 0, 0, 0, 0, 0x0f, 0x05}
		copy(original[1:5], trapCode[58:62])
		return trapSysno, binary.LittleEndian.Uint64(trapCode[40:48]), original
	case isStackMov(trapCode[8:stackMovTrapResume]) && trapCode[stackMovTrapResume] == 0x65 &&
		trapCode[stackMovTrapRetAddr-2] == 0x48 && trapCode[stackMovTrapRetAddr-1] == 0xb9:
		copy(original[:stackMovLen], trapCode[8:stackMovTrapResume])
		original[stackMovLen], original[stackMovLen+1] = 0x0f, 0x05
		return trapStackMov, binary.LittleEndian.Uint64(trapCode[stackMovTrapRetAddr : stackMovTrapRetAddr+8]), original
	}
	return trapNone, 0, original
}

// readTrap returns the kind of the trap at trapAddr, as parseTrap.
func readTrap(cc marshal.CopyContext, trapAddr hostarch.Addr) (trapKind, uint64, [7]byte) {
	trapCode := make([]byte, trapSize)
	if _, err := primitive.CopyUint8SliceIn(cc, trapAddr, trapCode); err != nil {
		return trapNone, 0, [7]byte{}
	}
	return parseTrap(trapAddr, trapCode)
}

// jmpTarget returns the trap that code, a jmpInst, jumps to.
func jmpTarget(code []byte) (hostarch.Addr, bool) {
	if len(code) != len(jmpInst) || !bytes.Equal(code[:jmpInstOpcodeLen], jmpInst[:jmpInstOpcodeLen]) {
		return 0, false
	}
	return hostarch.Addr(binary.LittleEndian.Uint32(code[jmpInstOpcodeLen:])), true
}

// UnwindTrap moves a context that stopped in a trap before the trap deferred
// interrupts back to where the patched instructions would have stopped: to the
// jmp if it stopped at the trap's first instruction, or to the syscall if it
// stopped past a trapStackMov trap's copy of the mov. There, a resumed thread
// faults on the guard byte and HandleFault resumes it past the copy. Contexts
// stop deeper in a trap only in syshandler, which reports the syscall's.
//
// Signal handlers then see the original code: glibc 2.41+ acts on a SIGCANCEL
// at once only if it interrupted __syscall_cancel_arch, so one that stopped a
// thread in the trap would leave the thread to block in its syscall. And
// trap code never runs with an application GS after Disable.
func (s *State) UnwindTrap(ctx context.Context, ac *arch.Context64) {
	if !trapTableAddrRange.Contains(hostarch.Addr(ac.IP())) {
		return
	}
	task := kernel.TaskFromContext(ctx)
	if task == nil {
		return
	}
	unwindTrap(task, ac)
}

// unwindTrap is UnwindTrap, reading the traps through cc.
func unwindTrap(cc marshal.CopyContext, ac *arch.Context64) {
	ip := hostarch.Addr(ac.IP())
	if !trapTableAddrRange.Contains(ip) {
		return
	}
	// parseTrap checks the self pointer before the first instruction of a
	// trap, which identifies the trap.
	if kind, retAddr, _ := readTrap(cc, ip-8); kind != trapNone && retAddr >= uint64(len(jmpInst)) {
		ac.SetIP(uintptr(retAddr) - uintptr(len(jmpInst)))
		return
	}
	if kind, retAddr, _ := readTrap(cc, ip-stackMovTrapResume); kind == trapStackMov && retAddr >= arch.SyscallWidth {
		ac.SetIP(uintptr(retAddr - arch.SyscallWidth))
	}
}

// HandleFault handles a fault on a patched syscall instruction.
//
// When we replace a system call with a function call, we replace two
// instructions with one instruction. This means that here can be a thread
// which called the first instruction, then another thread applied a binary
// patch and the first thread calls the second instruction.
//
// To handle this case, the function call (jmp) instruction is constructed so
// that the first byte of the syscall instruction is changed with the one-byte
// invalid instruction (0x6).  And in case of the race, the first thread will
// fault on the invalid instruction and HandleFault will restart the function
// call.
func (s *State) HandleFault(ctx context.Context, ac *arch.Context64, mm memoryManager) error {
	task := kernel.TaskFromContext(ctx)
	if task == nil {
		return fmt.Errorf("no task found")
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	if atomic.LoadUint32(&s.mode) == usertrapModeDisabled {
		// During retirement, a concurrent thread may have decoded the invalid
		// guard byte before the original instruction was restored. It reaches
		// here only after Disable releases s.mu, so restart at the now-complete
		// original sequence. Handle both the inverse guard at patchAddr and the
		// forward-patching guard at patchAddr+faultInstOffset.
		for _, delta := range []uintptr{0, faultInstOffset} {
			if ac.IP() < delta {
				continue
			}
			ip := ac.IP() - delta
			code := make([]byte, len(jmpInst))
			if _, err := primitive.CopyUint8SliceIn(task, hostarch.Addr(ip), code); err != nil {
				continue
			}
			if isPatchableSyscall(code, uintptr(binary.LittleEndian.Uint32(code[1:5]))) {
				ac.SetIP(ip)
				return ErrFaultRestart
			}
			if isStackMovSyscall(code) {
				// Restart where the thread faulted: at the mov, or at
				// the syscall once it has run the mov.
				return ErrFaultRestart
			}
		}
	}

	code := make([]uint8, len(jmpInst))
	ip := ac.IP() - faultInstOffset
	if _, err := primitive.CopyUint8SliceIn(task, hostarch.Addr(ip), code); err != nil ||
		!bytes.Equal(code[:jmpInstOpcodeLen], jmpInst[:jmpInstOpcodeLen]) ||
		!bytes.Equal(code[faultInstOffset:faultInstOffset+uintptr(len(faultInst))], faultInst[:]) {
		// Not the syscall of a patch. A thread that reached the first byte
		// of an isStackMov instruction while PatchSyscall replaced it, after
		// that byte became invalid, restarts at the finished jmp.
		cur := make([]byte, len(jmpInst))
		if _, err := primitive.CopyUint8SliceIn(task, hostarch.Addr(ac.IP()), cur); err == nil {
			if trapAddr, ok := jmpTarget(cur); ok {
				if kind, _, _ := readTrap(task, trapAddr); kind == trapStackMov {
					return ErrFaultRestart
				}
			}
		}
		return nil
	}

	regs := &ac.StateData().Regs
	if regs.Rax == uint64(unix.SYS_RESTART_SYSCALL) {
		// restart_syscall is usually set by the Sentry to restart a
		// system call after interruption by a stop signal. The Sentry
		// sets RAX and moves RIP back on the size of the syscall
		// instruction.
		//
		// RAX can't be set to SYS_RESTART_SYSCALL due to a race with
		// injecting a function call, because neither of the two first
		// bytes are equal to proper bytes of jmpInst.
		regs.Orig_rax = regs.Rax
		regs.Rip += arch.SyscallWidth
		return ErrFaultSyscall
	}

	trapAddr, _ := jmpTarget(code)
	if kind, _, _ := readTrap(task, trapAddr); kind == trapStackMov {
		// The thread ran the mov: the original one before the patch, or
		// the trap's copy before a syscall that the Sentry restarts by
		// moving it back to the syscall instruction. Resume it past the
		// trap's copy, which may not be idempotent ("mov %r11,8(%rsp)"
		// after %r11 changed).
		ac.SetIP(uintptr(trapAddr) + stackMovTrapResume)
		return ErrFaultRestart
	}
	ac.SetIP(ip)
	return ErrFaultRestart
}

// PreFork locks the trap table for reading. This call guarantees that the trap
// table will not be changed before the next PostFork call.
// +checklocksacquireread:s.mu
func (s *State) PreFork() {
	s.mu.RLock()
}

// PostFork unlocks the trap table.
// +checklocksreleaseread:s.mu
func (s *State) PostFork() {
	s.mu.RUnlock()
}
