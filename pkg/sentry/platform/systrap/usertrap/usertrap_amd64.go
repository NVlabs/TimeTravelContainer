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
	"errors"
	"fmt"
	"math"
	"math/bits"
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
	// traps counts the traps of the system call sites that have trapped in
	// this address space, fewer than patchAtTrap times since they were last
	// due for a patch (see dueForPatchLocked).
	traps map[hostarch.Addr]uint8 `state:"nosave"`
	// spare holds traps below nextTrap that newTrapLocked passed over for a
	// trap that guards a patch (trapGuard), for traps of patches that need
	// none. The table's header counts only nextTrap: after fork and restore,
	// they stay unused.
	spare []uint32 `state:"nosave"`
	// noXorCmpTrap is set once newTrapLocked has found no trap for a
	// trapXorCmp patch left, and noGoSyscallTrap no trap for a trapGoSyscall
	// patch. None comes back: newTrapLocked hands out no spare trap for them.
	noXorCmpTrap    bool `state:"nosave"`
	noGoSyscallTrap bool `state:"nosave"`
	// goSites holds the traps of trapGoSyscall patches that syscalls
	// returned into, with the sites of their patches (GoSyscallReturn). It
	// is replaced whole, under goSitesMu.
	goSites   atomic.Pointer[[]goSite] `state:"nosave"`
	goSitesMu sync.Mutex               `state:"nosave"`
}

// goSite is a trapGoSyscall trap and the site of its patch.
type goSite struct {
	trap, site uint64
}

// maxGoSites bounds State.goSites. Each Go runtime makes its system calls
// through one site.
const maxGoSites = 16

// trapGuard is what the address of a trap must make of the patch that jumps
// to it, for the patch to be written and run safely.
type trapGuard int

const (
	// guardNone is no requirement.
	guardNone trapGuard = iota
	// guardXorCmp is guardsXorCmp's.
	guardXorCmp
	// guardGoSyscall is guardsGoSyscall's.
	guardGoSyscall
)

// guards returns whether a trap at trapAddr meets g.
func (g trapGuard) guards(trapAddr hostarch.Addr) bool {
	switch g {
	case guardXorCmp:
		return guardsXorCmp(trapAddr)
	case guardGoSyscall:
		return guardsGoSyscall(trapAddr)
	default:
		return true
	}
}

// patchAtTrap is the trap of a system call site, in an address space, at
// which the site is patched (see dueForPatchLocked).
const patchAtTrap = 4

// maxCountedSites bounds State.traps: with as many sites counted, a site that
// is not counted is patched at its first trap.
const maxCountedSites = 1024

// dueForPatchLocked returns whether the system call at site makes its
// patchAtTrap-th trap in this address space since the site was last due, and
// counts the trap if not. Patching a site copies the page of code it is in,
// which the stub process then maps anew, and the first patch of an address
// space maps the trap table into it, which a site that a process runs a few
// times does not repay: the start-up of a process and of its libraries, its
// exit, an execve; short commands run several of their sites two or three
// times. A site that runs often traps patchAtTrap-1 times before its patch.
//
// Preconditions: s.mu must be locked.
func (s *State) dueForPatchLocked(site hostarch.Addr) bool {
	n, ok := s.traps[site]
	if !ok && len(s.traps) >= maxCountedSites {
		return true
	}
	if int(n)+1 >= patchAtTrap {
		delete(s.traps, site)
		return true
	}
	if s.traps == nil {
		s.traps = make(map[hostarch.Addr]uint8)
	}
	s.traps[site] = n + 1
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
	platform.RegisterRemoteCodeIO(remoteCodeIO{})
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
			addr += hostarch.Addr(rand.Int63n(tablePlacementPages)) * hostarch.PageSize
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

// trapFits returns whether the trap at trapAddr is on one page. An entire trap
// has to be on the same page to avoid memory faults.
func trapFits(trapAddr hostarch.Addr) bool {
	return trapAddr/hostarch.PageSize == (trapAddr+trapSize-1)/hostarch.PageSize
}

// freeTrapLocked returns the first trap from nextTrap on that newTrapLocked
// can hand out, one that meets guard, and whether there is one.
//
// Preconditions: s.mu must be locked.
func (s *State) freeTrapLocked(guard trapGuard) (uint32, bool) {
	for trap := s.nextTrap; trap < trapNR; trap++ {
		addr := s.trapAddr(trap)
		if trapFits(addr) && guard.guards(addr) {
			return trap, true
		}
	}
	return 0, false
}

// errTableFull is newTrapLocked's error when it has no trap to hand out.
var errTableFull = errors.New("no space in the trap table")

// newTrapLocked allocates a new trap entry, one that meets guard.
//
// Preconditions: s.mu must be locked.
func (s *State) newTrapLocked(ctx context.Context, mm memoryManager, guard trapGuard) (hostarch.Addr, error) {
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
	nextTrap := s.nextTrap
	trap, ok := s.allocTrapLocked(guard)
	if !ok {
		return 0, errTableFull
	}
	if s.nextTrap >= trapNR && len(s.spare) == 0 && tableFullLimiter.Allow() {
		ctx.Infof("The usertrap table is full: further system call sites are not patched")
	}
	if s.nextTrap != nextTrap {
		hdr = header{
			nextTrap: s.nextTrap,
		}
		if _, err := hdr.CopyOut(task.OwnCopyContext(usermem.IOOpts{IgnorePermissions: true}), s.tableAddr); err != nil {
			return 0, err
		}
	}
	return s.trapAddr(trap), nil
}

// allocTrapLocked hands out a trap, one that meets guard, and returns it and
// whether there was one.
//
// Preconditions: s.mu must be locked. s is initialized.
func (s *State) allocTrapLocked(guard trapGuard) (uint32, bool) {
	if guard == guardNone && len(s.spare) > 0 {
		trap := s.spare[len(s.spare)-1]
		s.spare = s.spare[:len(s.spare)-1]
		return trap, true
	}
	trap, ok := s.freeTrapLocked(guard)
	if !ok {
		switch guard {
		case guardXorCmp:
			s.noXorCmpTrap = true
		case guardGoSyscall:
			s.noGoSyscallTrap = true
		}
		return 0, false
	}
	for passed := s.nextTrap; passed < trap; passed++ {
		if trapFits(s.trapAddr(passed)) {
			s.spare = append(s.spare, passed)
		}
	}
	s.nextTrap = trap + 1
	return trap, true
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

	// tablePlacementPages is the number of pages from the start of
	// trapTableAddrRange that a new table starts at one of. There, 71 to 95
	// of a table's traps can be traps of trapXorCmp patches (guardsXorCmp),
	// the first of them trap 1 or 20; 6 to 26 of the table's traps, in
	// tables that builds before placed further, up to 0x6b000.
	tablePlacementPages = 5
)

// LoadUsertrap maps the usertrap table into the address space.
func loadUsertrap(ctx context.Context, mm memoryManager, addr hostarch.Addr) error {
	size, _ := hostarch.Addr(trapTableSize).RoundUp()
	// Force is true because Addr is below MinUserAddress.
	//
	// The table is not locked: a locked table counted against the
	// application's RLIMIT_MEMLOCK, so an application could lock 20 KiB
	// less than its limit, and one whose limit was below the table's size
	// (ulimit -l 0, say) could not map the table at all, and ran every
	// syscall through the slow path, 4x slower than patched. MMap
	// populates a mapping this small anyway, as locking it did.
	_, err := mm.MMap(ctx, memmap.MMapOpts{
		Force:   true,
		Unmap:   true,
		Fixed:   true,
		Addr:    addr,
		Length:  uint64(size),
		Private: true,
		Name:    tableVMAName,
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
	//     process). A context that single-steps steps through the code
	//     that a patch replaced, which RetireForStep restores; a breakpoint
	//     that a tracer writes into a patch still breaks it.
	if ac.SingleStep() {
		// RetireForStep would restore the code before the next step.
		return nil
	}
	codeMu.RLock()
	defer codeMu.RUnlock()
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
	if s.nextTrap >= trapNR && len(s.spare) == 0 {
		// The trap table is full: the system call stays a trap.
		return nil
	}

	sysno := ac.SyscallNo()
	patchAddr := ac.IP() - uintptr(len(jmpInst))
	if !s.dueForPatchLocked(hostarch.Addr(patchAddr)) {
		return nil
	}

	prevCode := make([]uint8, len(jmpInst))
	_, readErr := primitive.CopyUint8SliceIn(task, hostarch.Addr(patchAddr), prevCode)

	// Only patch exact instruction sequences: "mov $sysno, %eax; syscall",
	// one isStackMov instruction and syscall, xorCmpCode, or goSyscallCode.
	// Checking only the first byte is unsafe: for a syscall reached through
	// a branch, the 5 bytes before the syscall instruction are unrelated code
	// and may coincidentally begin with 0xb8. This is especially common in
	// JIT-generated code. Replacing that code corrupts the application.
	var kind trapKind
	var goSite hostarch.Addr
	switch {
	case readErr == nil && isPatchableSyscall(prevCode, sysno):
		kind = trapSysno
	case readErr == nil && isStackMovSyscall(prevCode):
		kind = trapStackMov
	case sysno == unix.SYS_READ && !s.noXorCmpTrap && isXorCmpSite(task, ac.IP()):
		kind = trapXorCmp
	default:
		site, ok := hostarch.Addr(0), false
		if !s.noGoSyscallTrap {
			site, ok = goSyscallSite(task, ac.IP())
		}
		if !ok {
			return readErr
		}
		kind, goSite = trapGoSyscall, site
	}
	ctx.Debugf("Found the pattern at ip %x:sysno %d kind %d", patchAddr, sysno, kind)

	var trapAddr uint64
	var err error
	switch kind {
	case trapSysno:
		trapAddr, err = s.addTrapLocked(ctx, ac, mm, uint32(sysno))
	case trapStackMov:
		trapAddr, err = s.addStackMovTrapLocked(ctx, ac, mm, prevCode[:stackMovLen])
	case trapXorCmp:
		trapAddr, err = s.addXorCmpTrapLocked(ctx, ac, mm)
	case trapGoSyscall:
		trapAddr, err = s.addGoSyscallTrapLocked(ctx, mm, goSite)
	}
	if err == errTableFull {
		return nil
	}
	if trapAddr == 0 || err != nil {
		ctx.Warningf("Failed to add a new trap: %v", err)
		return nil
	}

	ignorePermContext := task.OwnCopyContext(usermem.IOOpts{IgnorePermissions: true})
	if kind == trapXorCmp {
		site := hostarch.Addr(ac.IP() - xorCmpRetOffset)
		ctx.Debugf("Apply the binary patch addr %x trap addr %x", site, trapAddr)
		return writeSteps(ignorePermContext, site, xorCmpPatchSteps(xorCmpPatch(hostarch.Addr(trapAddr))))
	}
	if kind == trapGoSyscall {
		ctx.Debugf("Apply the binary patch addr %x trap addr %x", goSite, trapAddr)
		return writeSteps(ignorePermContext, goSite, goSyscallPatchSteps(goSyscallPatch(hostarch.Addr(trapAddr))))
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
	codeMu.RLock()
	defer codeMu.RUnlock()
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
		info := parseTrap(trapAddr, trapCode)
		if info.kind == trapNone {
			continue
		}
		if err := retireTrap(cc, trapAddr, &info); err != nil {
			return err
		}
	}
	return nil
}

// retireTrap restores, through cc, the code that the patch that jumps to the
// trap at trapAddr, which info describes, replaced, if the patch is there, as
// retireTraps.
func retireTrap(cc marshal.CopyContext, trapAddr hostarch.Addr, info *trapInfo) error {
	patchAddr := hostarch.Addr(info.patchAddr)
	original := info.original

	expectedPatch := info.patch(trapAddr)
	current := make([]byte, len(expectedPatch))
	if _, err := primitive.CopyUint8SliceIn(cc, patchAddr, current); err != nil {
		// The patched mapping may have been legitimately unmapped since the
		// trap was allocated.
		return nil
	}
	if !bytes.Equal(current, expectedPatch) {
		// Do not overwrite code that the application changed after TTC
		// installed the patch.
		return nil
	}

	if info.kind == trapXorCmp || info.kind == trapGoSyscall {
		steps := xorCmpRetireSteps()
		if info.kind == trapGoSyscall {
			steps = goSyscallRetireSteps()
		}
		if err := writeSteps(cc, patchAddr, steps); err != nil {
			return fmt.Errorf("retiring usertrap at %#x: %w", patchAddr, err)
		}
		return nil
	}

	// Reverse the installation protocol. The invalid first byte makes
	// concurrent entrants fault until the complete original instruction
	// sequence is visible; HandleFault restarts them after this lock drops.
	faultInstB := primitive.ByteSlice(faultInst[:])
	if _, err := faultInstB.CopyOut(cc, patchAddr); err != nil {
		return fmt.Errorf("arming usertrap retirement at %#x: %w", patchAddr, err)
	}
	if info.kind == trapStackMov {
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
		return nil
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
	return nil
}

// RetireForStep restores, before ac, a context that single-steps (its TF
// set), runs, the code that a patch at its instruction pointer replaced,
// including a trapXorCmp or trapGoSyscall patch at whose syscall or cmp its
// syscall restarts or returned, or the code that the patch that jumps to the
// trap that it stopped in replaced, to which it then moves ac back, as
// UnwindTrap. A context that stepped into a patch's jmp stopped at the first
// instruction of its trap, and each later step stopped there again, as the
// trap's code runs in the stub: a debugger that attached to a process with
// patched syscalls (PTRACE_ATTACH, PTRACE_SEIZE) and stepped it got no
// further than its first patched syscall.
//
// The table keeps its traps and stays enabled, as for RetireForeign, and
// RetireForStep retires no other patch: a patch that a tracer's breakpoint
// keeps from being restored, which the tracer puts back when it removes the
// breakpoint, and a copy of a patch that a debugger steps elsewhere (GDB's
// displaced stepping over a breakpoint) still jump to a trap that runs. A
// context that single-steps patches no syscall, nor does a traced task; other
// tasks of the address space may patch a restored syscall again.
func (s *State) RetireForStep(ctx context.Context, ac *arch.Context64) error {
	task := kernel.TaskFromContext(ctx)
	if task == nil {
		return fmt.Errorf("no task found")
	}
	codeMu.RLock()
	defer codeMu.RUnlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	return retireForStep(task.OwnCopyContext(usermem.IOOpts{IgnorePermissions: true}), ac)
}

// retireForStep is RetireForStep, through cc, which ignores memory
// permissions.
func retireForStep(cc marshal.CopyContext, ac *arch.Context64) error {
	ip := hostarch.Addr(ac.IP())
	if !trapTableAddrRange.Contains(ip) {
		code := make([]byte, len(jmpInst))
		if _, err := primitive.CopyUint8SliceIn(cc, ip, code); err != nil {
			// The step faults, as it would have.
			return nil
		}
		if trapAddr, ok := jmpTarget(code); ok {
			if info := readTrap(cc, trapAddr); info.kind != trapNone && hostarch.Addr(info.patchAddr) == ip {
				return retireTrap(cc, trapAddr, &info)
			}
			return nil
		}
		// The syscall or the cmp of a trapXorCmp or trapGoSyscall patch,
		// where a context whose syscall restarts or returned resumes
		// (CompleteXorCmp, GoSyscallReturn, UnwindTrap): it steps through
		// the code that the patch replaced too, the syscall or the cmp.
		for _, at := range stepRetireOffsets {
			if ip < at.off || !mayBeGuardedJmp(code, int(at.off)) {
				continue
			}
			if trapAddr, info, ok := patchAt(cc, ip-at.off, at.kind); ok {
				return retireTrap(cc, trapAddr, &info)
			}
		}
		return nil
	}
	trapAddr, info, to, ok := trapUnwind(cc, ip)
	if !ok {
		return nil
	}
	if err := retireTrap(cc, trapAddr, &info); err != nil {
		return err
	}
	code := make([]byte, len(info.original))
	if _, err := primitive.CopyUint8SliceIn(cc, hostarch.Addr(info.patchAddr), code); err != nil ||
		!bytes.Equal(code, info.original) {
		// Not the replaced code, but a breakpoint in the patch, say: the
		// context stays in the trap.
		return nil
	}
	ac.SetIP(to)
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

// codeMu excludes another process's reads and writes of an address space's
// memory (remoteCodeIO), which see and restore the code that patches
// replaced, from the changes of patched code (PatchSyscall, RetireForStep,
// Disable), from HandleFault, which decodes it, and from the forks of address
// spaces, which copy it (PreFork). Remote IO locks it for writing, and the
// others, before State.mu, for reading. It is one lock for all address
// spaces, as remote IO knows no State: the remote IO of code is rare (that of
// data does not come here, see mm.MemoryManager.executableIn), and the others
// run once per patched site or fault.
var codeMu sync.RWMutex

// remoteCodeIO implements platform.RemoteCodeIO: through it, a debugger reads
// the code that each patch replaced in the place of the patch, and a
// breakpoint that it writes into a patch, at the syscall instruction say,
// restores that code first, instead of making the patch's jmp go astray.
type remoteCodeIO struct{}

// CopyIn implements platform.RemoteCodeIO.CopyIn. It reads without codeMu, so
// that a long read, as a core dump's, holds up no patching: a patch that was
// half written or half retired as it was read is whole, or the code it
// replaced is, once codeMu is locked, and its bytes are replaced as a whole
// patch's are.
func (remoteCodeIO) CopyIn(ctx context.Context, mm platform.MemoryManager, addr hostarch.Addr, b []byte, read func() (int, error)) (int, error) {
	n, err := read()
	if n > 0 {
		codeMu.Lock()
		originalCode(ctx, mm, addr, b[:n])
		codeMu.Unlock()
	}
	return n, err
}

// CopyOut implements platform.RemoteCodeIO.CopyOut. It writes with codeMu
// locked, so that no patch is written over the code it restored before the
// write lands.
func (remoteCodeIO) CopyOut(ctx context.Context, mm platform.MemoryManager, addr hostarch.Addr, b []byte, write func() (int, error)) (int, error) {
	codeMu.Lock()
	defer codeMu.Unlock()
	retirePatchesIn(ctx, mm, addr, len(b))
	return write()
}

// originalCode replaces, in b, which mm holds at addr, the bytes of each
// patch with the code that the patch replaced.
//
// Preconditions: codeMu is locked for writing.
func originalCode(ctx context.Context, mm memoryManager, addr hostarch.Addr, b []byte) {
	ar := hostarch.AddrRange{Start: addr, End: addr + hostarch.Addr(len(b))}
	patchesIn(ctx, mm, ar, func(_ marshal.CopyContext, _ hostarch.Addr, info *trapInfo, _ bool) {
		patchAR := info.patchRange()
		in := patchAR.Intersect(ar)
		for a := in.Start; a < in.End; a++ {
			b[a-ar.Start] = info.original[a-patchAR.Start]
		}
	})
}

// retirePatchesIn restores the code that each patch that overlaps the length
// bytes at addr in mm replaced (retireTrap).
//
// Preconditions: codeMu is locked for writing.
func retirePatchesIn(ctx context.Context, mm memoryManager, addr hostarch.Addr, length int) {
	end, ok := addr.AddLength(uint64(length))
	if !ok {
		// The write fails.
		return
	}
	patchesIn(ctx, mm, hostarch.AddrRange{Start: addr, End: end}, func(cc marshal.CopyContext, trapAddr hostarch.Addr, info *trapInfo, patched bool) {
		if !patched {
			return
		}
		if err := retireTrap(cc, trapAddr, info); err != nil {
			ctx.Debugf("Retiring the usertrap at %#x for a remote write: %v", info.patchAddr, err)
		}
	})
}

// patchesIn calls f for each trap of mm's table whose patch overlaps ar and is
// in place (patched true), or whose patch's place holds the code that the
// patch replaced (patched false): restored, or about to be patched, or as a
// read without codeMu could have seen either half done. f gets a copy context
// of mm that ignores memory permissions, the trap's address and what the trap
// is. A place that holds other code holds the application's.
//
// Preconditions: codeMu is locked for writing.
func patchesIn(ctx context.Context, mm memoryManager, ar hostarch.AddrRange, f func(cc marshal.CopyContext, trapAddr hostarch.Addr, info *trapInfo, patched bool)) {
	tableAddr, off, err := mm.FindVMAByName(trapTableAddrRange, tableVMAName)
	if err != nil || off != 0 {
		// Systrap patched nothing in mm.
		return
	}
	cc := &usermem.IOCopyContext{Ctx: ctx, IO: mm, Opts: usermem.IOOpts{IgnorePermissions: true}}
	var hdr header
	if _, err := hdr.CopyIn(cc, tableAddr); err != nil || !validNextTrap(hdr.nextTrap) ||
		hdr.flags&headerFlagDisabled != 0 {
		return
	}
	// Traps 1 to nextTrap-1: those up to the table's last, and the trap
	// past its end that builds before counted (see retireTraps).
	traps, ok := tableTraps(cc, tableAddr, min(hdr.nextTrap, trapNR))
	if !ok {
		return
	}
	if hdr.nextTrap > trapNR {
		trapAddr := tableAddr + hostarch.Addr(trapSize*trapNR)
		if info := readTrap(cc, trapAddr); info.kind != trapNone {
			// A copy: tableCache's traps stay as they are.
			traps = append(traps[:len(traps):len(traps)], cachedTrap{addr: trapAddr, info: info, patch: info.patchRange()})
		}
	}
	for i := range traps {
		t := &traps[i]
		if !t.patch.Overlaps(ar) {
			continue
		}
		code := make([]byte, len(t.info.original))
		if _, err := primitive.CopyUint8SliceIn(cc, t.patch.Start, code); err != nil {
			continue
		}
		switch {
		case bytes.Equal(code, t.info.patch(t.addr)):
			f(cc, t.addr, &t.info, true)
		case bytes.Equal(code, t.info.original):
			f(cc, t.addr, &t.info, false)
		}
	}
}

// tableCache is the table that tableTraps read last, and the traps that it
// made of it. A trap is what parseTrap makes of its address and bytes, so a
// table of the same address and bytes, as a debugger's reads and writes of
// code read again and again, has the same traps, which tableTraps does not
// parse again; whether their patches are in place, patchesIn reads each time.
// A table with a trap more, or another address space's other table, has other
// bytes.
//
// It is guarded by codeMu, locked for writing.
var tableCache struct {
	tableAddr hostarch.Addr
	table     []byte
	traps     []cachedTrap
	// spare is the buffer that tableTraps reads the next table into.
	spare []byte
}

// cachedTrap is a trap at addr, which info describes, whose patch's addresses
// are patch.
type cachedTrap struct {
	addr  hostarch.Addr
	info  trapInfo
	patch hostarch.AddrRange
}

// tableTraps returns the traps 1 to n-1 of the table at tableAddr, which it
// reads through cc, other than those of kind trapNone, from tableCache or into
// it. The caller does not change them.
//
// Preconditions: codeMu is locked for writing. n <= trapNR.
func tableTraps(cc marshal.CopyContext, tableAddr hostarch.Addr, n uint32) ([]cachedTrap, bool) {
	c := &tableCache
	if c.spare == nil {
		c.spare = make([]byte, trapSize*trapNR)
	}
	table := c.spare[:trapSize*n]
	if _, err := primitive.CopyUint8SliceIn(cc, tableAddr, table); err != nil {
		return nil, false
	}
	if c.table != nil && tableAddr == c.tableAddr && bytes.Equal(table, c.table) {
		return c.traps, true
	}
	traps := c.traps[:0]
	for trap := uint32(1); trap < n; trap++ {
		trapAddr := tableAddr + hostarch.Addr(trapSize*trap)
		info := parseTrap(trapAddr, table[trapSize*trap:trapSize*(trap+1)])
		if info.kind == trapNone {
			continue
		}
		traps = append(traps, cachedTrap{addr: trapAddr, info: info, patch: info.patchRange()})
	}
	spare := c.table
	if spare == nil {
		spare = make([]byte, trapSize*trapNR)
	}
	c.tableAddr, c.table, c.traps, c.spare = tableAddr, table, traps, spare[:cap(spare)]
	return traps, true
}

// patchRange returns the addresses of the patch that jumps to the trap, the
// addresses of the code it replaced.
func (info *trapInfo) patchRange() hostarch.AddrRange {
	return hostarch.AddrRange{Start: hostarch.Addr(info.patchAddr), End: hostarch.Addr(info.patchAddr) + hostarch.Addr(len(info.original))}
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
	// trapXorCmp replaces xorCmpCode (xorCmpTrapCode).
	trapXorCmp
	// trapGoSyscall replaces goSyscallCode (goSyscallTrapCode).
	trapGoSyscall
)

const (
	// stackMovTrapResume is the offset in a trapStackMov trap past its copy
	// of the mov.
	stackMovTrapResume = 8 + stackMovLen
	// stackMovTrapRetAddr is the offset of the return address in a
	// trapStackMov trap (the immediate of its movabs).
	stackMovTrapRetAddr = 45
)

// trapInfo is what parseTrap reads from a trap.
type trapInfo struct {
	kind trapKind
	// patchAddr is the address of the patch that jumps to the trap, and
	// retAddr the address the trap's syscall returns to.
	patchAddr, retAddr uint64
	// original is the code the patch replaced.
	original []byte
}

// patch returns the code of the patch that jumps to the trap at trapAddr.
func (info *trapInfo) patch(trapAddr hostarch.Addr) []byte {
	switch info.kind {
	case trapXorCmp:
		return xorCmpPatch(trapAddr)
	case trapGoSyscall:
		return goSyscallPatch(trapAddr)
	}
	code := jmpInst
	binary.LittleEndian.PutUint32(code[jmpInstOpcodeLen:], uint32(trapAddr))
	return code[:]
}

// parseTrap returns what the trap at trapAddr whose code is trapCode is, or a
// trapInfo of kind trapNone. The trap table is guest-mapped, so everything is
// validated.
func parseTrap(trapAddr hostarch.Addr, trapCode []byte) trapInfo {
	// Padding entries and entries never fully initialized have no self
	// pointer.
	if !trapTableAddrRange.Contains(trapAddr) || len(trapCode) != trapSize ||
		binary.LittleEndian.Uint64(trapCode[:8]) != uint64(trapAddr)+8 {
		return trapInfo{}
	}
	switch {
	case trapCode[57] == 0xb8:
		retAddr := binary.LittleEndian.Uint64(trapCode[40:48])
		if retAddr < uint64(len(jmpInst)) {
			return trapInfo{}
		}
		original := []byte{0xb8, 0, 0, 0, 0, 0x0f, 0x05}
		copy(original[1:5], trapCode[58:62])
		return trapInfo{kind: trapSysno, patchAddr: retAddr - uint64(len(jmpInst)), retAddr: retAddr, original: original}
	case isStackMov(trapCode[8:stackMovTrapResume]) && trapCode[stackMovTrapResume] == 0x65 &&
		trapCode[stackMovTrapRetAddr-2] == 0x48 && trapCode[stackMovTrapRetAddr-1] == 0xb9:
		retAddr := binary.LittleEndian.Uint64(trapCode[stackMovTrapRetAddr : stackMovTrapRetAddr+8])
		if retAddr < uint64(len(jmpInst)) {
			return trapInfo{}
		}
		original := make([]byte, len(jmpInst))
		copy(original[:stackMovLen], trapCode[8:stackMovTrapResume])
		original[stackMovLen], original[stackMovLen+1] = 0x0f, 0x05
		return trapInfo{kind: trapStackMov, patchAddr: retAddr - uint64(len(jmpInst)), retAddr: retAddr, original: original}
	}
	retAddr := binary.LittleEndian.Uint64(trapCode[xorCmpTrapRetAddr : xorCmpTrapRetAddr+8])
	if code := xorCmpTrapCode(uint64(trapAddr), retAddr); retAddr >= xorCmpRetOffset &&
		bytes.Equal(trapCode[:len(code)], code) {
		return trapInfo{kind: trapXorCmp, patchAddr: retAddr - xorCmpRetOffset, retAddr: retAddr, original: xorCmpCode[:]}
	}
	if site, ok := goSyscallTrapSite(trapAddr, trapCode); ok {
		return trapInfo{kind: trapGoSyscall, patchAddr: site, retAddr: uint64(trapAddr) + goSyscallTrapRet, original: goSyscallCode[:]}
	}
	return trapInfo{}
}

// readTrap returns what the trap at trapAddr is, as parseTrap.
func readTrap(cc marshal.CopyContext, trapAddr hostarch.Addr) trapInfo {
	trapCode := make([]byte, trapSize)
	if _, err := primitive.CopyUint8SliceIn(cc, trapAddr, trapCode); err != nil {
		return trapInfo{}
	}
	return parseTrap(trapAddr, trapCode)
}

// xorCmpCode is the code a trapXorCmp patch replaces: "xor %eax,%eax;
// syscall; cmp $-4096,%rax", with which read(2) and __read_nocancel of glibc
// 2.26 to 2.40 make the read syscall, number 0, and test its result.
var xorCmpCode = [10]byte{0x31, 0xc0, 0x0f, 0x05, 0x48, 0x3d, 0x00, 0xf0, 0xff, 0xff}

const (
	// xorCmpSyscallOffset is the offset of the syscall in xorCmpCode.
	xorCmpSyscallOffset = 2
	// xorCmpRetOffset is the offset of the cmp in xorCmpCode, where the
	// syscall returns.
	xorCmpRetOffset = 4
	// xorCmpCmpLen is the length of the cmp.
	xorCmpCmpLen = 6
	// xorCmpImm is the cmp's sign-extended immediate.
	xorCmpImm = ^uint64(4096 - 1)
	// xorCmpGuardOffset is the offset of the invalid bytes after the jmp
	// of a trapXorCmp patch.
	xorCmpGuardOffset = 7
)

// XorCmpSysno is the system call number with which a trapXorCmp trap enters
// syshandler. Its high bits, which "mov sysno, %eax" can not set, tell the
// Sentry that the syscall, read(2), returns to the cmp of a trapXorCmp
// patch, which the Sentry runs (CompleteXorCmp) before the thread resumes.
const XorCmpSysno = uint64(0xffffffff_80000000)

// isXorCmpSite returns whether the syscall that returns to ip is the syscall
// of xorCmpCode.
func isXorCmpSite(cc marshal.CopyContext, ip uintptr) bool {
	if ip < xorCmpRetOffset {
		return false
	}
	code := make([]byte, len(xorCmpCode))
	if _, err := primitive.CopyUint8SliceIn(cc, hostarch.Addr(ip-xorCmpRetOffset), code); err != nil {
		return false
	}
	return bytes.Equal(code, xorCmpCode[:])
}

// guardsXorCmp returns whether a trap at trapAddr guards a trapXorCmp patch.
//
// The patch, xorCmpPatch, puts the second byte of the trap's address at the
// cmp's first byte, where the syscall returns, and the third, faultInst, after
// it. With the second byte one of the invalid opcodes of 64-bit mode, or a
// prefix, which faultInst then follows, a thread that returns there before
// the patch is done, or that a signal handler returns there, faults on the
// cmp, which HandleFault then runs.
func guardsXorCmp(trapAddr hostarch.Addr) bool {
	switch b := byte(trapAddr >> 8); {
	case invalidOpcode(b):
		return true
	// Prefixes: segment overrides, operand and address size, lock, rep.
	case b == 0x26, b == 0x2e, b == 0x36, b == 0x3e, b == 0x64, b == 0x65, b == 0x66, b == 0x67, b == 0xf0, b == 0xf2, b == 0xf3:
		return true
	default:
		// REX prefixes.
		return b&0xf0 == 0x40
	}
}

// invalidOpcode returns whether b is an opcode that is invalid in 64-bit mode
// whatever follows it: push and pop of the segment registers, daa, das, aaa,
// aas, pusha, popa, the 82 alias of the 80 group, far call, into, aam, aad,
// far jmp.
func invalidOpcode(b byte) bool {
	switch b {
	case 0x06, 0x07, 0x0e, 0x16, 0x17, 0x1e, 0x1f, 0x27, 0x2f, 0x37, 0x3f,
		0x60, 0x61, 0x82, 0x9a, 0xce, 0xd4, 0xd5, 0xea:
		return true
	default:
		return false
	}
}

// guardedJmp returns "jmp *trapAddr", then faultInst up to n bytes.
func guardedJmp(trapAddr hostarch.Addr, n int) []byte {
	code := make([]byte, n)
	copy(code, jmpInst[:jmpInstOpcodeLen])
	binary.LittleEndian.PutUint32(code[jmpInstOpcodeLen:], uint32(trapAddr))
	for i := len(jmpInst); i < len(code); i++ {
		code[i] = faultInst[0]
	}
	return code
}

// xorCmpPatch returns the code of the trapXorCmp patch that jumps to the trap
// at trapAddr: "jmp *trapAddr", then faultInst up to the end of xorCmpCode.
func xorCmpPatch(trapAddr hostarch.Addr) []byte {
	return guardedJmp(trapAddr, len(xorCmpCode))
}

// codeStep is one write of a patch's or its retirement's: b at offset off
// from the patch's address.
type codeStep struct {
	off int
	b   []byte
}

// writeSteps makes the writes of steps at addr, in order, through cc.
func writeSteps(cc marshal.CopyContext, addr hostarch.Addr, steps []codeStep) error {
	for _, step := range steps {
		if _, err := primitive.CopyUint8SliceOut(cc, addr+hostarch.Addr(step.off), step.b); err != nil {
			return err
		}
	}
	return nil
}

// xorCmpPatchSteps returns the writes that replace xorCmpCode with patch, a
// trapXorCmp patch. Throughout, a thread decodes, from each instruction of
// either, instructions with the same effects or one invalid instruction, at
// an offset xorCmpFaultOffsets holds, which HandleFault resumes it from.
func xorCmpPatchSteps(patch []byte) []codeStep {
	return []codeStep{
		// The syscall faults.
		{xorCmpSyscallOffset, faultInst[:]},
		// The cmp faults with any byte before patch's at offset 5,
		// faultInst: the second byte of the trap's address, written next,
		// may be a prefix.
		{xorCmpRetOffset + 1, patch[xorCmpRetOffset+1 : xorCmpRetOffset+2]},
		{xorCmpRetOffset, patch[xorCmpRetOffset : xorCmpRetOffset+1]},
		// The xor faults, before the bytes after it change.
		{0, faultInst[:]},
		// Bytes that no thread decodes.
		{1, patch[1:2]},
		{xorCmpSyscallOffset + 1, patch[xorCmpSyscallOffset+1 : xorCmpSyscallOffset+2]},
		{xorCmpRetOffset + 2, patch[xorCmpRetOffset+2:]},
		// The syscall becomes "and $imm32, %eax", which leaves %eax, zero
		// after the xor, and is followed by the guard.
		{xorCmpSyscallOffset, patch[xorCmpSyscallOffset : xorCmpSyscallOffset+1]},
		{0, patch[:1]},
	}
}

// xorCmpRetireSteps returns the writes that restore xorCmpCode in place of a
// trapXorCmp patch, which reverse xorCmpPatchSteps.
func xorCmpRetireSteps() []codeStep {
	code := xorCmpCode[:]
	return []codeStep{
		{0, faultInst[:]},
		// The "and" becomes the syscall, while followed by the guard.
		{xorCmpSyscallOffset + 1, code[xorCmpSyscallOffset+1 : xorCmpSyscallOffset+2]},
		{xorCmpSyscallOffset, code[xorCmpSyscallOffset : xorCmpSyscallOffset+1]},
		{1, code[1:2]},
		// The cmp's immediate, then its opcode after its REX prefix: before,
		// the second byte of the trap's address, which may be a prefix
		// too, would make another instruction of it.
		{xorCmpRetOffset + 2, code[xorCmpRetOffset+2:]},
		{xorCmpRetOffset, code[xorCmpRetOffset : xorCmpRetOffset+1]},
		{xorCmpRetOffset + 1, code[xorCmpRetOffset+1 : xorCmpRetOffset+2]},
		{0, code[:1]},
	}
}

// xorCmpFaultOffsets are the offsets in a trapXorCmp patch, or in the code it
// replaced, of the instructions that a thread faults on while PatchSyscall
// writes the patch or Disable retires it: the xor, the syscall, the cmp, and
// the guard after the jmp, which a thread that runs the "and" made of the
// syscall and the jmp reaches.
var xorCmpFaultOffsets = [...]uintptr{0, xorCmpSyscallOffset, xorCmpRetOffset, xorCmpGuardOffset}

// handleXorCmpFault resumes a context that faulted at a trapXorCmp patch,
// reading the code through cc, if it did, and returns whether it did. If
// retired, the patch is retired, and the code it replaced is there.
func handleXorCmpFault(cc marshal.CopyContext, ac *arch.Context64, retired bool) bool {
	ip := ac.IP()
	for _, off := range xorCmpFaultOffsets {
		if ip < off {
			continue
		}
		site := hostarch.Addr(ip - off)
		code := make([]byte, len(xorCmpCode))
		if _, err := primitive.CopyUint8SliceIn(cc, site, code); err != nil {
			continue
		}
		if retired {
			if !bytes.Equal(code, xorCmpCode[:]) {
				continue
			}
			// Resume at the instruction it faulted on, but in the middle
			// of the cmp: there the thread ran the "and", not the syscall.
			if off == xorCmpGuardOffset {
				ac.SetIP(uintptr(site))
			}
			return true
		}
		trapAddr, ok := jmpTarget(code[:len(jmpInst)])
		if !ok || !bytes.Equal(code, xorCmpPatch(trapAddr)) {
			continue
		}
		if info := readTrap(cc, trapAddr); info.kind != trapXorCmp || info.patchAddr != uint64(site) {
			continue
		}
		if off == xorCmpRetOffset {
			// The thread made the syscall.
			CompleteXorCmp(&ac.StateData().Regs)
		} else {
			// The thread is yet to make the syscall, with %eax zero if it ran
			// the "and", as the jmp's trap makes it.
			ac.SetIP(uintptr(site))
		}
		return true
	}
	return false
}

// CompleteXorCmp runs the cmp of xorCmpCode for a thread at it, which the
// syscall before it returned to.
func CompleteXorCmp(regs *arch.Registers) {
	regs.Eflags = cmpFlags(regs.Eflags, regs.Rax, xorCmpImm)
	regs.Rip += xorCmpCmpLen
}

// goSyscallCode is the code a trapGoSyscall patch replaces: "mov %rbx,%rdi;
// syscall; cmp $-4095,%rax", the end of the code with which Go 1.19 and later
// make every system call of the syscall package, with the number already in
// %rax (internal/runtime/syscall/linux.Syscall6, after three other movs of
// arguments), and test its result.
var goSyscallCode = [11]byte{0x48, 0x89, 0xdf, 0x0f, 0x05, 0x48, 0x3d, 0x01, 0xf0, 0xff, 0xff}

const (
	// goSyscallMovLen is the length of the mov in goSyscallCode, the offset
	// of its syscall.
	goSyscallMovLen = 3
	// goSyscallRetOffset is the offset of the cmp in goSyscallCode, where
	// the syscall returns.
	goSyscallRetOffset = 5
)

// goSyscallReachable returns whether the jmps back from a trap anywhere in
// trapTableAddrRange to goSyscallCode at site reach it with their 32-bit
// displacements (goSyscallTrapCode): whether site is below 2 GiB, as the code
// of a Go executable that is not position independent is.
func goSyscallReachable(site uint64) bool {
	return site+uint64(len(goSyscallCode)) <= math.MaxInt32
}

// goSyscallSite returns the address of the goSyscallCode whose syscall returns
// to ip, and whether there is one there that a trap can replace.
func goSyscallSite(cc marshal.CopyContext, ip uintptr) (hostarch.Addr, bool) {
	if ip < goSyscallRetOffset || !goSyscallReachable(uint64(ip-goSyscallRetOffset)) {
		return 0, false
	}
	site := hostarch.Addr(ip - goSyscallRetOffset)
	code := make([]byte, len(goSyscallCode))
	if _, err := primitive.CopyUint8SliceIn(cc, site, code); err != nil {
		return 0, false
	}
	return site, bytes.Equal(code, goSyscallCode[:])
}

// guardsGoSyscall returns whether a trap at trapAddr guards a trapGoSyscall
// patch.
//
// The patch, goSyscallPatch, puts the first byte of the trap's address at the
// syscall, and the third, faultInst, at the cmp. With the first byte an
// invalid opcode, a thread that resumes at the syscall, having run the mov
// before the patch was written or the trap's copy of it, faults there, and
// one that resumes at the cmp, having made the syscall, faults there; and
// HandleFault resumes either in the trap, past its copy of the mov or at its
// copy of the cmp. A prefix would not do: the byte it would apply to, the
// second of the trap's address, may make a valid instruction of it.
func guardsGoSyscall(trapAddr hostarch.Addr) bool {
	return invalidOpcode(byte(trapAddr))
}

// goSyscallPatch returns the code of the trapGoSyscall patch that jumps to the
// trap at trapAddr: "jmp *trapAddr", then faultInst up to the end of
// goSyscallCode.
func goSyscallPatch(trapAddr hostarch.Addr) []byte {
	return guardedJmp(trapAddr, len(goSyscallCode))
}

// goSyscallPatchSteps returns the writes that replace goSyscallCode with patch,
// a trapGoSyscall patch. Throughout, a thread at each instruction of either
// runs it as it was, or faults, at an offset goSyscallFaultOffsets holds, from
// which HandleFault resumes it once the patch is written.
func goSyscallPatchSteps(patch []byte) []codeStep {
	return []codeStep{
		// The syscall faults, the guard of the trap's address there.
		{goSyscallMovLen, patch[goSyscallMovLen : goSyscallMovLen+1]},
		// The cmp faults.
		{goSyscallRetOffset, patch[goSyscallRetOffset : goSyscallRetOffset+1]},
		// The mov faults, before the bytes after it change.
		{0, faultInst[:]},
		// Bytes that no thread decodes.
		{1, patch[1:goSyscallMovLen]},
		{goSyscallMovLen + 1, patch[goSyscallMovLen+1 : goSyscallRetOffset]},
		{goSyscallRetOffset + 1, patch[goSyscallRetOffset+1:]},
		{0, patch[:1]},
	}
}

// goSyscallRetireSteps returns the writes that restore goSyscallCode in place
// of a trapGoSyscall patch, which reverse goSyscallPatchSteps.
func goSyscallRetireSteps() []codeStep {
	code := goSyscallCode[:]
	return []codeStep{
		{0, faultInst[:]},
		// Bytes that no thread decodes, while the syscall and the cmp fault.
		{1, code[1:goSyscallMovLen]},
		{goSyscallMovLen + 1, code[goSyscallMovLen+1 : goSyscallRetOffset]},
		{goSyscallRetOffset + 1, code[goSyscallRetOffset+1:]},
		{goSyscallRetOffset, code[goSyscallRetOffset : goSyscallRetOffset+1]},
		{goSyscallMovLen, code[goSyscallMovLen : goSyscallMovLen+1]},
		{0, code[:1]},
	}
}

// patchAt returns the trap that the patch of kind at site jumps to, and the
// trap's description, reading through cc, if the patch is there, whole.
func patchAt(cc marshal.CopyContext, site hostarch.Addr, kind trapKind) (hostarch.Addr, trapInfo, bool) {
	code := make([]byte, len(jmpInst))
	if _, err := primitive.CopyUint8SliceIn(cc, site, code); err != nil {
		return 0, trapInfo{}, false
	}
	trapAddr, ok := jmpTarget(code)
	if !ok {
		return 0, trapInfo{}, false
	}
	info := readTrap(cc, trapAddr)
	if info.kind != kind || info.patchAddr != uint64(site) {
		return 0, trapInfo{}, false
	}
	patch := info.patch(trapAddr)
	code = make([]byte, len(patch))
	if _, err := primitive.CopyUint8SliceIn(cc, site, code); err != nil || !bytes.Equal(code, patch) {
		return 0, trapInfo{}, false
	}
	return trapAddr, info, true
}

// stepRetireOffsets are the offsets in the trapXorCmp and trapGoSyscall
// patches of the syscall, where a syscall that the Sentry restarts resumes,
// and of the cmp, where the syscall returns.
var stepRetireOffsets = [...]struct {
	kind trapKind
	off  hostarch.Addr
}{
	{trapXorCmp, xorCmpSyscallOffset},
	{trapXorCmp, xorCmpRetOffset},
	{trapGoSyscall, goSyscallMovLen},
	{trapGoSyscall, goSyscallRetOffset},
}

// mayBeGuardedJmp returns whether code, len(jmpInst) bytes at offset off (at
// most jmpInstOpcodeLen+2) in a guardedJmp patch, may be the patch's: whether
// it has the two high bytes of the trap's address, those of every trap in
// trapTableAddrRange, where the patch has them. It spares reading the code
// before most instructions that a context steps.
func mayBeGuardedJmp(code []byte, off int) bool {
	hi := jmpInstOpcodeLen + 2 - off
	return code[hi] == byte(trapTableAddrRange.Start>>16) && code[hi+1] == byte(trapTableAddrRange.Start>>24)
}

// goSyscallFaultOffsets are the offsets in a trapGoSyscall patch, or in the
// code it replaced, of the instructions that a thread faults on: the mov,
// while PatchSyscall writes the patch or Disable retires it, the syscall and
// the cmp.
var goSyscallFaultOffsets = [...]uintptr{0, goSyscallMovLen, goSyscallRetOffset}

// handleGoSyscallFault resumes a context that faulted at a trapGoSyscall patch,
// reading the code through cc, if it did, and returns whether it did. If
// retired, the patch is retired, and the code it replaced is there.
func handleGoSyscallFault(cc marshal.CopyContext, ac *arch.Context64, retired bool) bool {
	ip := ac.IP()
	for _, off := range goSyscallFaultOffsets {
		if ip < off {
			continue
		}
		site := hostarch.Addr(ip - off)
		code := make([]byte, len(goSyscallCode))
		if _, err := primitive.CopyUint8SliceIn(cc, site, code); err != nil {
			continue
		}
		if retired {
			if !bytes.Equal(code, goSyscallCode[:]) {
				continue
			}
			// Resume at the instruction it faulted on: the thread ran those
			// before it, the mov in the trap if not here.
			return true
		}
		trapAddr, ok := jmpTarget(code[:len(jmpInst)])
		if !ok || !bytes.Equal(code, goSyscallPatch(trapAddr)) {
			continue
		}
		if info := readTrap(cc, trapAddr); info.kind != trapGoSyscall || info.patchAddr != uint64(site) {
			continue
		}
		switch off {
		case goSyscallMovLen:
			// The thread ran the mov, the original or the trap's copy, which
			// is not run again.
			ac.SetIP(uintptr(trapAddr) + goSyscallTrapResume)
		case goSyscallRetOffset:
			// The thread made the syscall.
			ac.SetIP(uintptr(trapAddr) + goSyscallTrapRet)
		default:
			ac.SetIP(uintptr(site))
		}
		return true
	}
	return false
}

// The arithmetic flags of RFLAGS.
const (
	flagCF = 1 << 0
	flagPF = 1 << 2
	flagAF = 1 << 4
	flagZF = 1 << 6
	flagSF = 1 << 7
	flagOF = 1 << 11
)

// cmpFlags returns flags with the arithmetic flags that "cmp b, a" sets, as
// a 64-bit compare of a with b.
func cmpFlags(flags, a, b uint64) uint64 {
	r := a - b
	flags &^= flagCF | flagPF | flagAF | flagZF | flagSF | flagOF
	if a < b {
		flags |= flagCF
	}
	if bits.OnesCount8(uint8(r))%2 == 0 {
		flags |= flagPF
	}
	if (a^b^r)&0x10 != 0 {
		flags |= flagAF
	}
	if r == 0 {
		flags |= flagZF
	}
	if r>>63 != 0 {
		flags |= flagSF
	}
	if ((a^b)&(a^r))>>63 != 0 {
		flags |= flagOF
	}
	return flags
}

// jmpTarget returns the trap that code, a jmpInst, jumps to.
func jmpTarget(code []byte) (hostarch.Addr, bool) {
	if len(code) != len(jmpInst) || !bytes.Equal(code[:jmpInstOpcodeLen], jmpInst[:jmpInstOpcodeLen]) {
		return 0, false
	}
	return hostarch.Addr(binary.LittleEndian.Uint32(code[jmpInstOpcodeLen:])), true
}

// GoSyscallReturn returns where the syscall that a context made from the trap
// of a trapGoSyscall patch returns natively, the cmp after the syscall in the
// code that the patch replaced, if ip, where the syscall returns in the trap,
// is such a trap's (goSyscallTrapRet).
//
// Systrap reports the syscall there, as it reports the syscalls of the other
// patches, which return to the code that they replaced: a signal that the
// syscall's return delivers then shows its handler that code, not the trap,
// the stub's. Go's runtime acts on that PC: its traceback of a crash stopped
// at an "unknown pc", and its CPU profiles counted the sample of a SIGPROF
// that came due during a syscall, which the Sentry delivers when the syscall
// returns, in no function and with no callers: all of a syscall loop's time.
// A context that resumes at the cmp unchanged resumes in the trap (systrap
// moves it back), and one that a signal handler returns there faults on the
// patch's guard, from which HandleFault resumes it in the trap.
func (s *State) GoSyscallReturn(ctx context.Context, ip uintptr) (uintptr, bool) {
	if !trapTableAddrRange.Contains(hostarch.Addr(ip)) {
		return 0, false
	}
	trapAddr := uint64(ip) - goSyscallTrapRet
	if sites := s.goSites.Load(); sites != nil {
		for _, gs := range *sites {
			if gs.trap == trapAddr {
				return uintptr(gs.site) + goSyscallRetOffset, true
			}
		}
	}
	task := kernel.TaskFromContext(ctx)
	if task == nil {
		return 0, false
	}
	return s.addGoSite(task.OwnCopyContext(usermem.IOOpts{IgnorePermissions: true}), trapAddr)
}

// addGoSite is GoSyscallReturn for the trap at trapAddr, which s.goSites does
// not hold: it reads the trap through cc, and adds it if it is a
// trapGoSyscall trap.
func (s *State) addGoSite(cc marshal.CopyContext, trapAddr uint64) (uintptr, bool) {
	info := readTrap(cc, hostarch.Addr(trapAddr))
	if info.kind != trapGoSyscall {
		return 0, false
	}
	s.goSitesMu.Lock()
	defer s.goSitesMu.Unlock()
	var sites []goSite
	if old := s.goSites.Load(); old != nil && len(*old) < maxGoSites {
		sites = append(sites, *old...)
	}
	sites = append(sites, goSite{trap: trapAddr, site: info.patchAddr})
	s.goSites.Store(&sites)
	return uintptr(info.patchAddr) + goSyscallRetOffset, true
}

// UnwindTrap moves a context that stopped in a trap before the trap deferred
// interrupts, or after its syscall returned to it, back to where the patched
// instructions would have stopped: to the jmp if it stopped at the trap's
// first instruction; to the syscall if it stopped past the copy of the mov of
// a trapStackMov or trapGoSyscall trap, or at the jmps with which a
// trapGoSyscall trap redoes a syscall that the Sentry restarts; to the cmp if
// it stopped at a trapGoSyscall trap's copy of the cmp, and past the cmp if at
// the jmp back after it. At the syscall and the cmp, a resumed thread faults
// on the patch's guard and HandleFault resumes it in the trap again. Contexts
// stop deeper in a trap only in syshandler, which reports the syscall's.
//
// Signal handlers then see the original code: glibc 2.41+ acts on a SIGCANCEL
// at once only if it interrupted __syscall_cancel_arch, so one that stopped a
// thread in the trap would leave the thread to block in its syscall, and Go's
// runtime unwinds no stack from a PC in a trap (GoSyscallReturn). And trap
// code never runs with an application GS after Disable.
//
// While the table is enabled, a context goes back only to code that redoes
// what it did (unwindTrapToRedo).
func (s *State) UnwindTrap(ctx context.Context, ac *arch.Context64) {
	if !trapTableAddrRange.Contains(hostarch.Addr(ac.IP())) {
		return
	}
	task := kernel.TaskFromContext(ctx)
	if task == nil {
		return
	}
	if atomic.LoadUint32(&s.mode) == usertrapModeDisabled {
		unwindTrap(task, ac)
		return
	}
	unwindTrapToRedo(task, ac)
}

// unwindTrapToRedo is unwindTrap for a context whose trap may run, as the
// table is enabled: it moves the context only if the patch that jumps to the
// trap, or the code that the patch replaced, is there, which redo what the
// context did. Other code there, such as a tracer's breakpoint, would undo
// it. GDB's displaced stepping steps over a breakpoint in a patch by stepping
// a copy of the patch elsewhere, which stops at the first instruction of the
// trap; the context's next run came back at once on an interrupt there (the
// stub thread's SIGCHLD), and the context went back to the breakpoint, at each
// continue. The trap goes on where the context stopped.
func unwindTrapToRedo(cc marshal.CopyContext, ac *arch.Context64) {
	trapAddr, info, to, ok := trapUnwind(cc, hostarch.Addr(ac.IP()))
	if !ok {
		return
	}
	patch := info.patch(trapAddr)
	code := make([]byte, max(len(patch), len(info.original)))
	if _, err := primitive.CopyUint8SliceIn(cc, hostarch.Addr(info.patchAddr), code); err == nil &&
		!bytes.Equal(code[:len(patch)], patch) && !bytes.Equal(code[:len(info.original)], info.original) {
		return
	}
	ac.SetIP(to)
}

// unwindTrap is UnwindTrap, reading the traps through cc.
func unwindTrap(cc marshal.CopyContext, ac *arch.Context64) {
	if _, _, to, ok := trapUnwind(cc, hostarch.Addr(ac.IP())); ok {
		ac.SetIP(to)
	}
}

// goSyscallUnwinds are the offsets in a trapGoSyscall trap that UnwindTrap
// moves a context from (trap), with the offsets in the code that the trap's
// patch replaced that it moves the context to (code).
var goSyscallUnwinds = [...]struct{ trap, code hostarch.Addr }{
	// Past the copy of the mov, and at the jmps that redo a restarted
	// syscall: the syscall.
	{goSyscallTrapResume, goSyscallMovLen},
	{goSyscallTrapRestart, goSyscallMovLen},
	{goSyscallTrapToSyscall, goSyscallMovLen},
	// The copy of the cmp: the cmp.
	{goSyscallTrapRet, goSyscallRetOffset},
	// The jmp back: past the cmp.
	{goSyscallTrapBack, hostarch.Addr(len(goSyscallCode))},
}

// trapUnwind returns the address and the description of the trap that a
// context at ip stopped in, reading the traps through cc, and where in the
// code that the trap's patch replaced it would have stopped instead, if it
// stopped where UnwindTrap moves a context from.
func trapUnwind(cc marshal.CopyContext, ip hostarch.Addr) (hostarch.Addr, trapInfo, uintptr, bool) {
	if !trapTableAddrRange.Contains(ip) {
		return 0, trapInfo{}, 0, false
	}
	// parseTrap checks the self pointer before the first instruction of a
	// trap, which identifies the trap.
	if info := readTrap(cc, ip-8); info.kind != trapNone {
		return ip - 8, info, uintptr(info.patchAddr), true
	}
	if info := readTrap(cc, ip-stackMovTrapResume); info.kind == trapStackMov {
		return ip - stackMovTrapResume, info, uintptr(info.retAddr - arch.SyscallWidth), true
	}
	for _, at := range goSyscallUnwinds {
		if info := readTrap(cc, ip-at.trap); info.kind == trapGoSyscall {
			return ip - at.trap, info, uintptr(info.patchAddr) + uintptr(at.code), true
		}
	}
	return 0, trapInfo{}, 0, false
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

	codeMu.RLock()
	defer codeMu.RUnlock()
	s.mu.RLock()
	defer s.mu.RUnlock()

	// While the table is enabled, PatchSyscall writes patches, and
	// RetireForStep retires some; Disable retires them all, and the table is
	// disabled after. A trapXorCmp patch, or the code that replaced it, is
	// recognized by all of its code, before the patches of the other kinds by
	// part of theirs.
	disabled := atomic.LoadUint32(&s.mode) == usertrapModeDisabled
	if (!disabled && handleXorCmpFault(task, ac, false)) || handleXorCmpFault(task, ac, true) {
		return ErrFaultRestart
	}
	// So is a trapGoSyscall patch, whose jmp and guards at the syscall and
	// the cmp the patches of the other kinds would take for theirs.
	if (!disabled && handleGoSyscallFault(task, ac, false)) || handleGoSyscallFault(task, ac, true) {
		return ErrFaultRestart
	}

	// During retirement, a concurrent thread may have decoded the invalid
	// guard byte before the original instruction was restored. It reaches
	// here only after retireTrap's caller releases s.mu, so restart at the
	// now-complete original sequence. Handle both the inverse guard at
	// patchAddr and the forward-patching guard at patchAddr+faultInstOffset.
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
				if info := readTrap(task, trapAddr); info.kind == trapStackMov {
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
	if info := readTrap(task, trapAddr); info.kind == trapStackMov {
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
// table, and the code patched to jump to it, will not be changed before the
// next PostFork call: a fork copies the code as it is, and the copy of a patch
// half written or half retired would stay so.
// +checklocksacquireread:s.mu
func (s *State) PreFork() {
	codeMu.RLock()
	s.mu.RLock()
}

// PostFork unlocks the trap table.
// +checklocksreleaseread:s.mu
func (s *State) PostFork() {
	s.mu.RUnlock()
	codeMu.RUnlock()
}
