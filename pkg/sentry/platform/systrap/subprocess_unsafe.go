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

//go:build go1.18
// +build go1.18

// //go:linkname directives type-checked by checklinkname. Any other
// non-linkname assumptions outside the Go 1 compatibility guarantee should
// have an accompanied vet check or version guard build tag.

package systrap

import (
	"fmt"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/hostsyscall"
	"gvisor.dev/gvisor/pkg/log"
	"gvisor.dev/gvisor/pkg/sentry/arch"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/pgalloc"
	"gvisor.dev/gvisor/pkg/sentry/platform/systrap/sysmsg"
)

//go:linkname beforeFork syscall.runtime_BeforeFork
func beforeFork()

//go:linkname afterFork syscall.runtime_AfterFork
func afterFork()

//go:linkname afterForkInChild syscall.runtime_AfterForkInChild
func afterForkInChild()

// cputicks is implemented in assembly.
func cputicks() int64

// spinloop is implemented in assembly.
func spinloop()

// getThreadContextFromID returns a ThreadContext struct that corresponds to the
// given ID.
//
// Precondition: cid must be a valid thread context ID that has a mapping for it
// that exists in s.contexts.
func (s *subprocess) getThreadContextFromID(cid uint64) *sysmsg.ThreadContext {
	tcSlot := s.threadContextRegion + uintptr(cid)*sysmsg.AllocatedSizeofThreadContextStruct
	return (*sysmsg.ThreadContext)(unsafe.Pointer(tcSlot))
}

// sentryMapping returns the address in the Sentry of fr, a range of the stubs'
// memory file that the caller holds: in the Sentry's own mapping of the file,
// so that each stub costs the Sentry no host mapping of its own, of which the
// host allows a process only so many (vm.max_map_count). Where fr spans two of
// the file's mappings, it maps fr alone, and returns true: unmapFromSentry
// then unmaps it.
func sentryMapping(memoryFile *pgalloc.MemoryFile, fr memmap.FileRange) (uintptr, bool, error) {
	if bs, err := memoryFile.MapInternal(fr, hostarch.ReadWrite); err == nil && bs.NumBlocks() == 1 {
		return bs.Head().Addr(), false, nil
	}
	addr, errno := hostsyscall.RawSyscall6(
		unix.SYS_MMAP,
		0,
		uintptr(fr.Length()),
		unix.PROT_WRITE|unix.PROT_READ,
		unix.MAP_SHARED|unix.MAP_FILE,
		uintptr(memoryFile.FD()), uintptr(fr.Start))
	if errno != 0 {
		return 0, false, errno
	}
	return addr, true, nil
}

// unmapFromSentry undoes sentryMapping, which returned addr and own, for a
// range of length bytes.
func unmapFromSentry(addr, length uintptr, own bool) {
	if !own {
		return
	}
	if errno := hostsyscall.RawSyscallErrno(unix.SYS_MUNMAP, addr, length, 0); errno != 0 {
		panic(fmt.Sprintf("munmap(%#x, %#x) failed: %v", addr, length, errno))
	}
}

func mmapContextQueueForSentry(memoryFile *pgalloc.MemoryFile, opts pgalloc.AllocOpts) (memmap.FileRange, *contextQueue, bool) {
	fr, err := memoryFile.Allocate(uint64(stubContextQueueRegionLen), opts)
	if err != nil {
		panic("failed to allocate a new subprocess context memory region")
	}
	addr, own, err := sentryMapping(memoryFile, fr)
	if err != nil {
		panic(fmt.Sprintf("mmap failed for subprocess context memory region: %v", err))
	}

	return fr, (*contextQueue)(unsafe.Pointer(addr)), own
}

// freeSentryMemory unmaps from the Sentry and frees the memory that it shares
// with the stub of s, which is dead.
func (s *subprocess) freeSentryMemory() {
	s.sysmsgThreadsMu.Lock()
	for id, t := range s.sysmsgThreads {
		t.unmapStackFromSentry()
		s.memoryFile.DecRef(t.stackRange)
		delete(s.sysmsgThreads, id)
		s.stubThreads[id].Store(nil)
		s.nrStubThreads.Add(-1)
	}
	s.sysmsgThreadsMu.Unlock()
	if t := s.syscallThread; t != nil {
		if t.seccompNotify != nil {
			t.seccompNotify.Close()
		}
		if t.sentryAddr != 0 {
			unmapFromSentry(t.sentryAddr, syscallThreadMessageSize, t.sentryAddrOwn)
			s.memoryFile.DecRef(t.stackRange)
		}
	}
	if s.contextQueue != nil {
		unmapFromSentry(uintptr(unsafe.Pointer(s.contextQueue)), stubContextQueueRegionLen, s.contextQueueOwn)
		s.memoryFile.DecRef(s.contextQueueFR)
		s.contextQueue = nil
	}
	if s.threadContextRegion != 0 {
		unmapFromSentry(s.threadContextRegion, stubContextRegionLen, s.threadContextRegionOwn)
		s.memoryFile.DecRef(s.threadContextFR)
		s.threadContextRegion = 0
	}
}

// zeroInPlaceContexts is the most context slots that zeroUsedContexts zeroes
// in place; it decommits more, whose memory a pooled subprocess then does
// not keep.
const zeroInPlaceContexts = 16

// zeroUsedContexts zeroes the context slots that the contexts of s took since
// it last did, for the address space that s serves next, which can read every
// slot: those slots keep the registers of the address space it served before.
// Zeroing only them, in the Sentry's mapping, spares the host freeing the
// whole region, and the Sentry and the stub unmapping it and faulting its
// pages in again.
func (s *subprocess) zeroUsedContexts() {
	s.mu.Lock()
	n := s.contextsUsed
	s.contextsUsed = 0
	s.mu.Unlock()
	size := n * uint64(sysmsg.AllocatedSizeofThreadContextStruct)
	if n > zeroInPlaceContexts {
		s.memoryFile.Decommit(memmap.FileRange{Start: s.threadContextFR.Start, End: s.threadContextFR.Start + size})
		return
	}
	clear(unsafe.Slice((*byte)(unsafe.Pointer(s.threadContextRegion)), size))
}

func saveFPState(ctx *sharedContext, ac *arch.Context64) {
	fpState := ac.FloatingPointData().BytePointer()
	dst := unsafe.Slice(fpState, archState.FpLen())
	src := ctx.shared.FPState[:]
	copy(dst, src)
}

// restoreFPStateDecoupledContext writes FPState from c to the thread context
// shared memory region if there is any need to do so.
func restoreFPState(ctx *sharedContext, c *platformContext, ac *arch.Context64) {
	if !c.needRestoreFPState {
		return
	}
	c.needRestoreFPState = false
	ctx.setFPStateChanged()

	fpState := ac.FloatingPointData().BytePointer()
	src := unsafe.Slice(fpState, archState.FpLen())
	dst := ctx.shared.FPState[:]
	copy(dst, src)
}

// alive returns true if the subprocess is alive.
func (s *subprocess) alive() bool {
	if s.dead.Load() {
		return false
	}

	// Wait4 doesn't support WNOWAIT, but here is no other way to find out
	// whether a process exited or was stopped by ptrace.
	siginfo := linux.SignalInfo{}
	_, _, errno := unix.Syscall6(
		unix.SYS_WAITID,
		unix.P_PID,
		uintptr(s.syscallThread.thread.tid),
		uintptr(unsafe.Pointer(&siginfo)),
		uintptr(unix.WEXITED|unix.WNOHANG|unix.WNOWAIT),
		0, 0)
	if errno == 0 && siginfo.PID() == 0 {
		return true
	}
	if errno == 0 && siginfo.Code != linux.CLD_EXITED && siginfo.Code != linux.CLD_KILLED {
		return true
	}

	// The process is dead, let's collect its zombie.
	wstatus := unix.WaitStatus(0)
	pid, err := unix.Wait4(int(s.syscallThread.thread.tid), &wstatus, unix.WNOHANG, nil)
	log.Warningf("the subprocess %d exited (status: %d, err %s)", pid, wstatus, err)
	s.dead.Store(true)
	return false
}

// waitStubExit waits up to timeout for the stub of s, which was killed, to
// exit, and returns true if it did: then none of its threads runs, and it maps
// nothing. Its zombie stays for alive or reapDestroyed to collect.
func (s *subprocess) waitStubExit(timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for {
		siginfo := linux.SignalInfo{}
		_, _, errno := unix.Syscall6(
			unix.SYS_WAITID,
			unix.P_PID,
			uintptr(s.syscallThread.thread.tid),
			uintptr(unsafe.Pointer(&siginfo)),
			uintptr(unix.WEXITED|unix.WNOHANG|unix.WNOWAIT),
			0, 0)
		if errno != 0 {
			// ECHILD: it was reaped already.
			return true
		}
		if siginfo.PID() != 0 && (siginfo.Code == linux.CLD_EXITED || siginfo.Code == linux.CLD_KILLED) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(100 * time.Microsecond)
	}
}

// wakeAllContexts transitions all active context slots in ContextStateNone to
// ContextStateUnexpectedDeath and wakes their futex.
func (s *subprocess) wakeAllContexts() {
	if s.threadContextRegion == 0 {
		return
	}
	for i := uint64(0); i < maxGuestContexts; i++ {
		tc := s.getThreadContextFromID(i)
		if tc.State.CompareAndSwap(sysmsg.ContextStateNone, sysmsg.ContextStateUnexpectedDeath) {
			futexWakeUint32((*uint32)(unsafe.Pointer(&tc.State)))
		}
	}
}
