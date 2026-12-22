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

package systrap

import (
	"errors"
	"fmt"
	"math/bits"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/atomicbitops"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/hostsyscall"
	"gvisor.dev/gvisor/pkg/log"
	"gvisor.dev/gvisor/pkg/pool"
	"gvisor.dev/gvisor/pkg/seccomp"
	"gvisor.dev/gvisor/pkg/sentry/arch"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/pgalloc"
	"gvisor.dev/gvisor/pkg/sentry/platform"
	"gvisor.dev/gvisor/pkg/sentry/platform/systrap/sysmsg"
	"gvisor.dev/gvisor/pkg/sentry/platform/systrap/usertrap"
	"gvisor.dev/gvisor/pkg/sentry/usage"
)

var (
	// globalPool tracks all subprocesses in various state: active or available for
	// reuse.
	globalPool = subprocessPool{}

	// maximumUserAddress is the largest possible user address.
	maximumUserAddress = linux.TaskSize

	// stubInitAddress is the initial attempt link address for the stub.
	stubInitAddress = linux.TaskSize

	// maxRandomOffsetOfStubAddress is the maximum offset for randomizing a
	// stub address. It is set to the default value of mm.mmap_rnd_bits.
	//
	// Note: Tools like ThreadSanitizer don't like when the memory layout
	// is changed significantly.
	maxRandomOffsetOfStubAddress = (linux.TaskSize >> 7) & ^(uintptr(hostarch.PageSize) - 1)

	// maxStubUserAddress is the largest possible user address for
	// processes running inside gVisor. It is fixed because
	// * we don't want to reveal a stub address.
	// * it has to be the same across checkpoint/restore.
	maxStubUserAddress = maximumUserAddress - maxRandomOffsetOfStubAddress
)

// Linux kernel errnos which "should never be seen by user programs", but will
// be revealed to ptrace syscall exit tracing.
//
// These constants are only used in subprocess.go.
const (
	ERESTARTSYS           = unix.Errno(512)
	ERESTARTNOINTR        = unix.Errno(513)
	ERESTARTNOHAND        = unix.Errno(514)
	ERESTART_RESTARTBLOCK = unix.Errno(516)
)

// thread is a traced thread; it is a thread identifier.
//
// This is a convenience type for defining ptrace operations.
type thread struct {
	tgid int32
	tid  int32

	// sysmsgStackID is a stack ID in subprocess.sysmsgStackPool.
	sysmsgStackID uint64

	// initRegs are the initial registers for the first thread.
	//
	// These are used for the register set for system calls.
	initRegs arch.Registers

	logPrefix atomic.Pointer[string]
}

// requestThread is used to request a new sysmsg thread. A thread identifier will
// be sent into the thread channel.
type requestThread struct {
	thread chan *thread
}

// requestStub is used to request a new stub process.
type requestStub struct {
	done chan *thread
}

// maxSysmsgThreads is the number of sysmsg threads of a subprocess that the
// fast path's heuristics and the kernel's preemption expect to run at once.
// It is based on base GOMAXPROCS and set once, so it must be set after base
// GOMAXPROCS has been set (see loader.go:Args.NumCPU).
var maxSysmsgThreads = 0

// maxStubThreads is the maximum number of sysmsg threads that a subprocess
// can create: twice maxSysmsgThreads. A context waits for a sysmsg thread of
// its subprocess whenever it returns from the Sentry, and a sysmsg thread
// running a context that never traps is not given back (Preempt does
// nothing), so with as many threads as CPUs, a process with that many
// threads busy in user code starved its others: an LMDB writer beside 4
// readers on a host of 4 CPUs committed 56 times a second instead of 390.
// More threads leave the multiplexing to the host's scheduler, as Linux's
// own threads have it.
var maxStubThreads = 0

// maxChildThreads is the max number of all child system threads that a
// subprocess can create, including sysmsg threads.
var maxChildThreads = 0

const (
	// maxGuestContexts specifies the maximum number of task contexts that a
	// subprocess can handle.
	maxGuestContexts = 4095
	// invalidContextID specifies an invalid ID.
	invalidContextID uint32 = 0xfefefefe
	// invalidThreadID is used to indicate that a context is not being worked on by
	// any sysmsg thread.
	invalidThreadID uint32 = 0xfefefefe
)

// subprocess is a collection of threads being traced.
type subprocess struct {
	platform.NoAddressSpaceIO
	subprocessRefs

	// hostMaps tracks the stub's host mappings of application addresses,
	// which MapFile and Unmap make and remove, to keep them within the
	// host's limit.
	hostMaps hostMappings

	// requests is used to signal creation of new threads.
	requests chan any

	// dispatcher is the dispatcher that the goroutines of the subprocess's
	// contexts wait through (see dispatchers). It is set when the
	// subprocess is made, and kept as the pool hands the subprocess on.
	dispatcher *fastPathDispatcher

	// sysmsgInitRegs is used to reset sysemu regs.
	sysmsgInitRegs arch.Registers

	// mu protects the following fields.
	mu sync.Mutex

	// faultedContexts is the set of contexts for which it's possible that
	// platformContext.lastFaultSP == this subprocess.
	faultedContexts map[*platformContext]struct{}

	// sysmsgStackPool is a pool of available sysmsg stacks.
	sysmsgStackPool pool.Pool

	// threadContextPool is a pool of available sysmsg.ThreadContext IDs.
	threadContextPool pool.Pool

	// contextsUsed is how many context slots, from the first, the contexts
	// of the subprocess took since newSubprocess last zeroed them: no other
	// slot holds registers of an address space that it served.
	//
	// +checklocks:mu
	contextsUsed uint64

	// threadContextRegion defines the ThreadContext memory region start
	// within the sentry address space.
	threadContextRegion uintptr

	// threadContextFR is the range of memoryFile that backs the
	// ThreadContext region.
	threadContextFR memmap.FileRange

	// contextQueueFR is the range of memoryFile that backs contextQueue.
	contextQueueFR memmap.FileRange

	// threadContextRegionOwn and contextQueueOwn are set if the Sentry maps
	// those regions with mappings of their own (see sentryMapping).
	threadContextRegionOwn bool
	contextQueueOwn        bool

	// memoryFile is used to allocate a sysmsg stack which is shared between a
	// stub process and the Sentry.
	memoryFile *pgalloc.MemoryFile

	// usertrap is the state of the usertrap table which contains syscall
	// trampolines.
	usertrap *usertrap.State

	syscallThreadMu sync.Mutex
	syscallThread   *syscallThread

	// sysmsgThreadsMu protects sysmsgThreads
	sysmsgThreadsMu sync.RWMutex
	// sysmsgThreads is a collection of all active sysmsg threads in the
	// subprocess.
	sysmsgThreads map[uint32]*sysmsgThread
	// stubThreads has the threads of sysmsgThreads by ID, which is below
	// maxChildThreads, for switchToApp to read without sysmsgThreadsMu.
	stubThreads []atomic.Pointer[sysmsgThread]
	// nrStubThreads is the number of threads in stubThreads.
	nrStubThreads atomic.Int32

	// kickSysmsgMu protects numSysmsgThreads and sentry-side write access to
	// s.contextQueue.numThreadsToWakeup
	kickSysmsgMu sync.Mutex
	// numSysmsgThreads counts the number of active sysmsg threads; we use a
	// counter instead of using len(sysmsgThreads) because we need to synchronize
	// how many threads get created _before_ the creation happens.
	numSysmsgThreads int

	// contextQueue is a queue of all contexts that are ready to switch back to
	// user mode.
	contextQueue *contextQueue

	// cpuidMu serializes learnCPUID.
	cpuidMu sync.Mutex
	// cpuidTag is the tag (see platform.StubSyscalls.CPUIDTag) of the
	// answers to CPUID in cpuidAnswers, or 0 if there are none.
	cpuidTag atomicbitops.Uint64
	// cpuidAnswers are the answers to CPUID that the Sentry wrote in
	// contextQueue.cpuid, where the application can change them: the
	// subprocess's next address space gets these (see restoreCPUIDAnswers).
	//
	// +checklocks:cpuidMu
	cpuidAnswers []stubCPUIDEntry

	// aliveMu synchronizes active subprocess operations with termination.
	aliveMu sync.RWMutex

	// dead indicates whether the subprocess is alive or not.
	dead atomicbitops.Bool
}

var seccompNotifyIsSupported = false

func initSeccompNotify() {
	errno := hostsyscall.RawSyscallErrno(seccomp.SYS_SECCOMP, linux.SECCOMP_SET_MODE_FILTER, linux.SECCOMP_FILTER_FLAG_NEW_LISTENER, 0)
	switch errno {
	case unix.EFAULT:
		// seccomp unotify is supported.
		seccompNotifyIsSupported = true
	case unix.EINVAL:
		log.Warningf("Seccomp user-space notification mechanism isn't " +
			"supported by the kernel (available since Linux 5.0).")
	default:
		panic(fmt.Sprintf("seccomp returns unexpected code: %d", errno))
	}
}

func (s *subprocess) initSyscallThread(ptraceThread *thread, seccompNotify bool) error {
	s.syscallThreadMu.Lock()
	defer s.syscallThreadMu.Unlock()

	id, ok := s.sysmsgStackPool.Get()
	if !ok {
		return fmt.Errorf("unable to allocate a sysmsg stub thread")
	}
	if id != syscallThreadStackID {
		// The futex calls of sysmsg threads reach every slot but this
		// one (see stubFutexStart).
		s.sysmsgStackPool.Put(id)
		return fmt.Errorf("the syscall thread took per-thread slot %d, want %d", id, syscallThreadStackID)
	}

	ptraceThread.sysmsgStackID = id
	t := syscallThread{
		subproc: s,
		thread:  ptraceThread,
	}

	if err := t.init(seccompNotify); err != nil {
		return fmt.Errorf("failed to create a syscall thread: %w", err)
	}
	s.syscallThread = &t

	s.syscallThread.detach()
	copy(t.sentryMessage.name[:linux.TASK_COMM_LEN-1], "ttc-systrap")
	if _, err := t.syscall(unix.SYS_PRCTL,
		arch.SyscallArgument{Value: unix.PR_SET_NAME},
		arch.SyscallArgument{Value: t.stubAddr + syscallThreadNameOffset}); err != nil {
		return fmt.Errorf("naming systrap control thread: %w", err)
	}

	return nil
}

func handlePtraceSyscallRequestError(req any, format string, values ...any) {
	switch req := req.(type) {
	case requestThread:
		req.thread <- nil
	case requestStub:
		req.done <- nil
	}
	log.BugTracebackf("handlePtraceSyscallRequest failed: "+format, values...)
}

// handlePtraceSyscallRequest executes system calls that can't be run via
// syscallThread without using ptrace. Look at the description of syscallThread
// to get more details about its limitations.
func (s *subprocess) handlePtraceSyscallRequest(req any) {
	defer func() {
		if r := recover(); r != nil {
			if !stubDied(s, r) {
				panic(r)
			}
			switch req := req.(type) {
			case requestThread:
				req.thread <- nil
			case requestStub:
				req.done <- nil
			}
		}
	}()
	s.syscallThreadMu.Lock()
	defer s.syscallThreadMu.Unlock()
	if s.dead.Load() {
		switch req := req.(type) {
		case requestThread:
			req.thread <- nil
		case requestStub:
			req.done <- nil
		}
		return
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := s.syscallThread.attach(); err != nil {
		handlePtraceSyscallRequestError(req, err.Error())
		return
	}
	defer s.syscallThread.detach()

	ptraceThread := s.syscallThread.thread

	switch r := req.(type) {
	case requestThread:
		t, err := ptraceThread.clone()
		if err != nil {
			handlePtraceSyscallRequestError(req, "error initializing thread: %v", err)
			return
		}

		// Since the new thread was created with
		// clone(CLONE_PTRACE), it will begin execution with
		// SIGSTOP pending and with this thread as its tracer.
		// (Hopefully nobody tgkilled it with a signal <
		// SIGSTOP before the SIGSTOP was delivered, in which
		// case that signal would be delivered before SIGSTOP.)
		if sig, err := t.wait(stopped); err != nil || sig != unix.SIGSTOP {
			handlePtraceSyscallRequestError(req, "error waiting for new clone: expected SIGSTOP, got %v (err: %v)", sig, err)
			return
		}

		t.initRegs = ptraceThread.initRegs
		// Set the parent death signal to SIGKILL.
		_, err = t.syscallIgnoreInterrupt(&t.initRegs, unix.SYS_PRCTL,
			arch.SyscallArgument{Value: linux.PR_SET_PDEATHSIG},
			arch.SyscallArgument{Value: uintptr(unix.SIGKILL)},
			arch.SyscallArgument{Value: 0},
			arch.SyscallArgument{Value: 0},
			arch.SyscallArgument{Value: 0},
			arch.SyscallArgument{Value: 0},
		)
		if err != nil {
			handlePtraceSyscallRequestError(req, "prctl: %v", err)
			return
		}

		// Enable syscall user dispatch for trapping guest system calls.
		// This mechanism, introduced in kernel 5.11, is generally more
		// efficient than seccomp. On old kernels, syscalls will be
		// trapped by seccomp.
		_, err = t.syscallIgnoreInterrupt(&t.initRegs, unix.SYS_PRCTL,
			arch.SyscallArgument{Value: unix.PR_SET_SYSCALL_USER_DISPATCH},
			arch.SyscallArgument{Value: unix.PR_SYS_DISPATCH_ON},
			arch.SyscallArgument{Value: stubStart},
			arch.SyscallArgument{Value: stubROMapEnd - stubStart},
			arch.SyscallArgument{Value: 0})
		if err != nil {
			if errors.Is(err, unix.EINVAL) {
				t.Debugf("PR_SET_SYSCALL_USER_DISPATCH isn't supported. User syscalls will be trapped by seccomp.")
			} else {
				handlePtraceSyscallRequestError(req, "prctl: %v", err)
				return
			}
		}

		id, ok := s.sysmsgStackPool.Get()
		if !ok {
			handlePtraceSyscallRequestError(req, "unable to allocate a sysmsg stub thread")
			return
		}
		t.sysmsgStackID = id

		if e := hostsyscall.RawSyscallErrno(unix.SYS_TGKILL, uintptr(t.tgid), uintptr(t.tid), uintptr(unix.SIGSTOP)); e != 0 {
			handlePtraceSyscallRequestError(req, "tkill failed: %v", e)
			return
		}

		// Detach the thread.
		t.detach()

		// Return the thread.
		r.thread <- t
	case requestStub:
		t, err := ptraceThread.createStub()
		if err != nil {
			handlePtraceSyscallRequestError(req, "unable to create a stub process: %v", err)
			return
		}
		r.done <- t

	}
}

// stubThreadsAsleepTimeout bounds how long the stub threads of a pooled
// subprocess take to fall asleep. With no context to run, a stub thread spins
// for twice deepSleepTimeout at most.
const stubThreadsAsleepTimeout = time.Second

// resetSleepers sets the bits of the subprocess's stub threads, which sleep,
// in contextQueue.sleepers, and clears the others: the application of the
// subprocess's last address space could set or clear any, and a thread whose
// bit is clear is not woken.
func (s *subprocess) resetSleepers() {
	q := s.contextQueue
	for i := range q.sleepers {
		atomic.StoreUint32(&q.sleepers[i], 0)
	}
	s.sysmsgThreadsMu.RLock()
	defer s.sysmsgThreadsMu.RUnlock()
	for tid := range s.sysmsgThreads {
		// A thread that does not sleep yet sets its bit itself; a Sentry
		// that claims it before wakes it to no avail.
		q.setSleeper(tid)
	}
}

// waitStubThreadsAsleep waits until every stub thread of s sleeps. A stub
// thread zeroes what its stacks keep of the contexts it ran before it says it
// sleeps (see sysmsg_lib.c:scrub_stacks). It reports false if one does not
// sleep in stubThreadsAsleepTimeout.
func (s *subprocess) waitStubThreadsAsleep() bool {
	deadline := time.Now().Add(stubThreadsAsleepTimeout)
	s.sysmsgThreadsMu.RLock()
	defer s.sysmsgThreadsMu.RUnlock()
	for _, t := range s.sysmsgThreads {
		for t.msg.State.Get() != sysmsg.ThreadStateAsleep {
			if time.Now().After(deadline) {
				return false
			}
			runtime.Gosched()
		}
	}
	return true
}

// newSubprocess returns a usable subprocess.
//
// This will either be a newly created subprocess, or one from the global pool.
// The create function will be called in the latter case, which is guaranteed
// to happen with the runtime thread locked.
//
// seccompNotify indicates a ways of communications with syscall threads.
// If it is false, futex-s are used. Otherwise, seccomp-unotify is used.
// seccomp-unotify can't be used for the source pool process, because it is a
// parent of all other stub processes, but only one filter can be installed
// with SECCOMP_FILTER_FLAG_NEW_LISTENER.
func newSubprocess(create func() (*thread, error), memoryFile *pgalloc.MemoryFile, seccompNotify bool) (*subprocess, error) {
	for sp := globalPool.fetchAvailable(); sp != nil; sp = globalPool.fetchAvailable() {
		if !sp.alive() {
			// Its stub was killed while it was pooled.
			sp.release()
			continue
		}
		// The address space the subprocess served before may be another
		// branch's, or another user's process, and the new one can read
		// the stacks of its stub threads and every context slot: wait for
		// the threads to zero what their stacks keep of it, and zero the
		// registers its contexts left.
		if !sp.waitStubThreadsAsleep() {
			log.Warningf("Stub threads of a pooled subprocess did not fall asleep; killing it")
			sp.destroy()
			continue
		}
		sp.zeroUsedContexts()
		// Its old address space's application could set or clear any.
		sp.contextQueue.clearFutexWaiters()
		// And change any answer to CPUID.
		sp.restoreCPUIDAnswers()
		sp.resetSleepers()
		sp.subprocessRefs.InitRefs()
		sp.usertrap = usertrap.New()
		return sp, nil
	}

	// The following goroutine is responsible for creating the first traced
	// thread, and responding to requests to make additional threads in the
	// traced process. The process will be killed and reaped when the
	// request channel is closed, which happens in Release below.
	requests := make(chan any)

	// Ready.
	sp := &subprocess{
		requests:          requests,
		dispatcher:        nextDispatcher(),
		faultedContexts:   make(map[*platformContext]struct{}),
		sysmsgStackPool:   pool.Pool{Start: 0, Limit: uint64(maxChildThreads)},
		threadContextPool: pool.Pool{Start: 0, Limit: maxGuestContexts},
		memoryFile:        memoryFile,
		sysmsgThreads:     make(map[uint32]*sysmsgThread),
		stubThreads:       make([]atomic.Pointer[sysmsgThread], maxChildThreads),
	}
	sp.subprocessRefs.InitRefs()
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	// Initialize the syscall thread.
	ptraceThread, err := create()
	if err != nil {
		return nil, err
	}
	sp.sysmsgInitRegs = ptraceThread.initRegs

	if err := sp.initSyscallThread(ptraceThread, seccompNotify); err != nil {
		return nil, err
	}

	go func() { // S/R-SAFE: Platform-related.

		// Wait for requests to create threads, until the subprocess is
		// destroyed.
		for req := range requests {
			sp.handlePtraceSyscallRequest(req)
		}
	}()

	sp.unmap()
	sp.usertrap = usertrap.New()
	sp.mapSharedRegions()
	sp.mapPrivateRegions()

	// The main stub doesn't need sysmsg threads.
	if seccompNotify {
		// Create the initial sysmsg thread.
		atomic.AddUint32(&sp.contextQueue.numThreadsToWakeup, 1)
		if err := sp.createSysmsgThread(); err != nil {
			return nil, err
		}
		sp.numSysmsgThreads++
	}

	return sp, nil
}

// mapSharedRegions maps the shared regions that are used between the subprocess
// and ALL of the subsequently created sysmsg threads into both the sentry and
// the syscall thread.
//
// Should be called before any sysmsg threads are created.
// Initializes s.contextQueue and s.threadContextRegion.
func (s *subprocess) mapSharedRegions() {
	if s.contextQueue != nil || s.threadContextRegion != 0 {
		panic("contextQueue or threadContextRegion was already initialized")
	}

	opts := pgalloc.AllocOpts{
		Kind: usage.System,
		Dir:  pgalloc.TopDown,
	}

	// Map shared regions into the sentry.
	contextQueueFR, contextQueue, contextQueueOwn := mmapContextQueueForSentry(s.memoryFile, opts)
	contextQueue.init()

	// Map thread context region into the syscall thread.
	_, err := s.syscallThread.syscall(
		unix.SYS_MMAP,
		arch.SyscallArgument{Value: uintptr(stubContextQueueRegion)},
		arch.SyscallArgument{Value: uintptr(contextQueueFR.Length())},
		arch.SyscallArgument{Value: uintptr(unix.PROT_READ | unix.PROT_WRITE)},
		arch.SyscallArgument{Value: uintptr(unix.MAP_SHARED | unix.MAP_FILE | unix.MAP_FIXED)},
		arch.SyscallArgument{Value: uintptr(s.memoryFile.FD())},
		arch.SyscallArgument{Value: uintptr(contextQueueFR.Start)})
	if err != nil {
		panic(fmt.Sprintf("failed to mmap context queue region into syscall thread: %v", err))
	}

	s.contextQueue = contextQueue
	s.contextQueueFR = contextQueueFR
	s.contextQueueOwn = contextQueueOwn

	// Map thread context region into the sentry.
	threadContextFR, err := s.memoryFile.Allocate(uint64(stubContextRegionLen), opts)
	if err != nil {
		panic("failed to allocate a new subprocess context memory region")
	}
	sentryThreadContextRegionAddr, threadContextRegionOwn, err := sentryMapping(s.memoryFile, threadContextFR)
	if err != nil {
		panic(fmt.Sprintf("mmap failed for subprocess context memory region: %v", err))
	}

	// Map thread context region into the syscall thread.
	if _, err := s.syscallThread.syscall(
		unix.SYS_MMAP,
		arch.SyscallArgument{Value: uintptr(stubContextRegion)},
		arch.SyscallArgument{Value: uintptr(threadContextFR.Length())},
		arch.SyscallArgument{Value: uintptr(unix.PROT_READ | unix.PROT_WRITE)},
		arch.SyscallArgument{Value: uintptr(unix.MAP_SHARED | unix.MAP_FILE | unix.MAP_FIXED)},
		arch.SyscallArgument{Value: uintptr(s.memoryFile.FD())},
		arch.SyscallArgument{Value: uintptr(threadContextFR.Start)}); err != nil {
		panic(fmt.Sprintf("failed to mmap context queue region into syscall thread: %v", err))
	}

	s.threadContextRegion = sentryThreadContextRegionAddr
	s.threadContextFR = threadContextFR
	s.threadContextRegionOwn = threadContextRegionOwn
}

func (s *subprocess) mapPrivateRegions() {
	_, err := s.syscallThread.syscall(
		unix.SYS_MMAP,
		arch.SyscallArgument{Value: uintptr(stubSpinningThreadQueueAddr)},
		arch.SyscallArgument{Value: uintptr(sysmsg.SpinningQueueMemSize)},
		arch.SyscallArgument{Value: uintptr(unix.PROT_READ | unix.PROT_WRITE)},
		arch.SyscallArgument{Value: uintptr(unix.MAP_PRIVATE | unix.MAP_ANONYMOUS | unix.MAP_FIXED)},
		arch.SyscallArgument{Value: 0},
		arch.SyscallArgument{Value: 0})
	if err != nil {
		panic(fmt.Sprintf("failed to mmap spinning queue region into syscall thread: %v", err))
	}
}

// unmap unmaps non-stub regions of the process.
//
// This will panic on failure (which should never happen).
func (s *subprocess) unmap() {
	s.hostMaps.mu.Lock()
	defer s.hostMaps.mu.Unlock()
	// Not by Unmap, which skips addresses that hostMaps holds no mappings of:
	// a new stub may have mappings that it inherited.
	if err := s.unmapApplicationAddresses(); err != nil && err != errDeadSubprocess {
		if !s.replyForgeable() {
			panic(fmt.Sprintf("unmapping application addresses: %v", err))
		}
		s.killForgedReply("unmapping application addresses", err)
	}
	s.hostMaps.resetLocked()
}

// replyForgeable returns true if the guest can forge the results that the
// syscall thread of s gives the Sentry: without a seccomp listener, the
// thread leaves them in its message, which the guest can write (see
// syscallThread.syscall).
func (s *subprocess) replyForgeable() bool {
	return s.syscallThread.seccompNotify == nil
}

// killForgedReply kills the stub of s, whose syscall thread reported that op
// failed although the Sentry never has it fail: the guest may have written
// the result (see replyForgeable), and the stub may map what the Sentry takes
// for unmapped. It returns once the stub has exited, so that none of its
// threads runs while the Sentry frees that memory: a SIGKILL stops the
// threads that run on other CPUs a little after it is sent.
func (s *subprocess) killForgedReply(op string, err error) {
	log.Warningf("%s failed in a stub whose results the guest can write: %v; killing the stub", op, err)
	s.syscallThread.kill()
	if !s.waitStubExit(time.Second) {
		log.Warningf("The stub %d did not exit within a second of its SIGKILL", s.syscallThread.thread.tid)
	}
}

// restoreCPUIDAnswers writes the answers to CPUID that the Sentry gave the
// stub threads of s in the context queue again, for the address space that
// s serves next: the application of the previous one could change them.
func (s *subprocess) restoreCPUIDAnswers() {
	s.cpuidMu.Lock()
	defer s.cpuidMu.Unlock()
	q := s.contextQueue
	n := copy(q.cpuid[:], s.cpuidAnswers)
	clear(q.cpuid[n:])
	atomic.StoreUint32(&q.cpuidCount, uint32(n))
}

// FutexWaiterBits implements
// platform.FutexWaiterBitsAddressSpace.FutexWaiterBits. It returns nil where
// stub threads do not read them.
func (s *subprocess) FutexWaiterBits() *[futexWaiterWords]atomicbitops.Uint32 {
	if !stubCompletesSyscalls {
		return nil
	}
	return &s.contextQueue.futexWaiters
}

// Release makes the subprocess available for reuse, or cleans it up if it died
// an unexpected death.
func (s *subprocess) Release() {
	deaths.remove(s)
	if s.alive() {
		s.unmap()
	}
	s.DecRef(s.release)
}

func (s *subprocess) release() {
	if s.alive() && globalPool.markAvailable(s) {
		return
	}
	s.destroy()
}

// destroy kills the stub of s, which no address space uses, reaps it, and then
// frees the memory and the mappings that the Sentry keeps for it.
func (s *subprocess) destroy() {
	// Unlike kill, wake no contexts: none uses s, and waking them would touch
	// every context's page of memory before it is freed.
	s.aliveMu.Lock()
	killed := s.dead.CompareAndSwap(false, true) && s.syscallThread != nil && s.syscallThread.thread != nil
	if killed {
		s.syscallThread.thread.kill()
	}
	s.aliveMu.Unlock()
	reaperOnce.Do(func() {
		go reapDestroyed() // S/R-SAFE: platform-related.
	})
	destroyed <- destroyedSubprocess{s: s, killed: killed}
}

// destroyedSubprocess is a subprocess that destroy queued for
// reapDestroyed; killed is whether destroy killed its stub.
type destroyedSubprocess struct {
	s      *subprocess
	killed bool
}

var (
	// destroyed queues the subprocesses that destroy killed for
	// reapDestroyed.
	destroyed = make(chan destroyedSubprocess, 4096)

	// reaperOnce starts reapDestroyed.
	reaperOnce sync.Once
)

// reapDestroyed reaps the stubs of destroyed subprocesses one at a time, and
// frees what the Sentry kept for them: a goroutine waiting for each stub
// would hold a host thread, of which Go allows a process 10,000, and
// thousands of processes may exit at once.
func reapDestroyed() {
	for d := range destroyed {
		s := d.s
		if s.syscallThread != nil {
			// Wait for the stub that destroy killed. One that died before
			// was reaped by alive, unless it is a zombie still.
			options := unix.WNOHANG
			if d.killed {
				options = 0
			}
			wstatus := unix.WaitStatus(0)
			for {
				if _, err := unix.Wait4(int(s.syscallThread.thread.tid), &wstatus, options, nil); err != unix.EINTR {
					break
				}
			}
		}
		s.freeSentryMemory()
		close(s.requests)
	}
}

// withAliveRLock executes fn while holding aliveMu.RLock(), ensuring the subprocess is alive.
func (s *subprocess) withAliveRLock(fn func() error) error {
	if s.dead.Load() {
		return errDeadSubprocess
	}
	s.aliveMu.RLock()
	defer s.aliveMu.RUnlock()
	if s.dead.Load() {
		return errDeadSubprocess
	}
	return fn()
}

// kill marks the subprocess dead, terminates the stub process, and unblocks
// all contexts waiting in waitOnState or sleepOnState.
//
// This is only done on expected events that indicate we can't proceed using this
// subprocess (e.g. stub threads unexpectedly die during execution). Well-behaved
// subprocesses do no call this.
func (s *subprocess) kill() {
	if !s.dead.CompareAndSwap(false, true) {
		return
	}

	// Broadcast to sleeping task goroutines that it's time to go.
	s.wakeAllContexts()

	// Ensure in-flight createSysmsgThread and syscalls (MapFile/Unmap)
	// complete before killing.
	s.aliveMu.Lock()
	defer s.aliveMu.Unlock()

	if s.syscallThread != nil && s.syscallThread.thread != nil {
		s.syscallThread.thread.kill()
	}
}

// attach attaches to the thread.
func (t *thread) attach() error {
	if errno := hostsyscall.RawSyscallErrno(unix.SYS_PTRACE, unix.PTRACE_ATTACH, uintptr(t.tid), 0); errno != 0 {
		return fmt.Errorf("unable to attach: %v", errno)
	}

	// PTRACE_ATTACH sends SIGSTOP, and wakes the tracee if it was already
	// stopped from the SIGSTOP queued by CLONE_PTRACE (see inner loop of
	// newSubprocess), so we always expect to see signal-delivery-stop with
	// SIGSTOP.
	if sig, err := t.wait(stopped); err != nil {
		return fmt.Errorf("wait failed: %w", err)
	} else if sig != unix.SIGSTOP {
		return fmt.Errorf("wait failed: expected SIGSTOP, got %v", sig)
	}

	// Initialize options.
	return t.init()
}

func (t *thread) grabInitRegs() {
	// Grab registers.
	//
	// Note that we adjust the current register RIP value to be just before
	// the current system call executed. This depends on the definition of
	// the stub itself.
	if err := t.getRegs(&t.initRegs); err != nil {
		panic(fmt.Sprintf("ptrace get regs failed: %v", err))
	}
	t.adjustInitRegsRip()
	t.initRegs.SetStackPointer(0)
}

// detach detaches from the thread.
//
// Because the SIGSTOP is not suppressed, the thread will enter group-stop.
func (t *thread) detach() {
	if errno := hostsyscall.RawSyscallErrno6(unix.SYS_PTRACE, unix.PTRACE_DETACH, uintptr(t.tid), 0, uintptr(unix.SIGSTOP), 0, 0); errno != 0 {
		panic(fmt.Sprintf("can't detach new clone: %v", errno))
	}
}

// waitOutcome is used for wait below.
type waitOutcome int

const (
	// stopped indicates that the process was stopped.
	stopped waitOutcome = iota

	// killed indicates that the process was killed.
	killed
)

func (t *thread) loadLogPrefix() *string {
	p := t.logPrefix.Load()
	if p == nil {
		prefix := fmt.Sprintf("[% 4d:% 4d] ", t.tgid, t.tid)
		t.logPrefix.Store(&prefix)
		p = &prefix
	}
	return p
}

// Debugf logs with the debugging severity.
func (t *thread) Debugf(format string, v ...any) {
	if log.IsLogging(log.Debug) {
		log.DebugfAtDepth(1, *t.loadLogPrefix()+format, v...)
	}
}

// Warningf logs with the warning severity.
func (t *thread) Warningf(format string, v ...any) {
	if log.IsLogging(log.Warning) {
		log.WarningfAtDepth(1, *t.loadLogPrefix()+format, v...)
	}
}

func (t *thread) dumpAndPanic(message string) {
	var regs arch.Registers
	message += "\n"
	if err := t.getRegs(&regs); err == nil {
		message += dumpRegs(&regs)
	} else {
		log.Warningf("unable to get registers: %v", err)
	}
	message += fmt.Sprintf("stubStart\t = %016x\n", stubStart)
	panic(message)
}

func (t *thread) dumpRegs(message string) {
	var regs arch.Registers
	message += "\n"
	if err := t.getRegs(&regs); err == nil {
		message += dumpRegs(&regs)
	} else {
		log.Warningf("unable to get registers: %v", err)
	}
	log.Infof("%s", message)
}

func (t *thread) unexpectedStubExit() error {
	msg, err := t.getEventMessage()
	status := unix.WaitStatus(msg)
	if status.Signaled() && status.Signal() == unix.SIGKILL {
		// SIGKILL can be only sent by a user or OOM-killer. In both
		// these cases, there is no reason to think that something is
		// wrong in gVisor. The tasks the stub ran die for it, and not the
		// Sentry: the operation's caller recovers (see stubDied).
		log.Warningf("The ptrace stub process %v has been killed by SIGKILL.", t.tgid)
	}
	return fmt.Errorf("wait failed: the process %d:%d exited: %x (err %v): %w", t.tgid, t.tid, msg, err, errDeadSubprocess)
}

// wait waits for a stop event.
//
// Precondition: outcome is a valid waitOutcome.
func (t *thread) wait(outcome waitOutcome) (unix.Signal, error) {
	var status unix.WaitStatus

	for {
		r, err := unix.Wait4(int(t.tid), &status, unix.WALL|unix.WUNTRACED, nil)
		if err == unix.EINTR || err == unix.EAGAIN {
			// Wait was interrupted; wait again.
			continue
		} else if err != nil {
			return 0, fmt.Errorf("ptrace wait failed: %w", err)
		}
		if int(r) != int(t.tid) {
			return 0, fmt.Errorf("ptrace wait returned %v, expected %v", r, t.tid)
		}
		switch outcome {
		case stopped:
			if !status.Stopped() {
				return 0, fmt.Errorf("ptrace status unexpected: got %v, wanted stopped (%w)", status, errDeadSubprocess)
			}
			stopSig := status.StopSignal()
			if stopSig == 0 {
				continue // Spurious stop.
			}
			if stopSig == unix.SIGTRAP {
				if status.TrapCause() == unix.PTRACE_EVENT_EXIT {
					return 0, t.unexpectedStubExit()
				}
				// Re-encode the trap cause the way it's expected.
				return stopSig | unix.Signal(status.TrapCause()<<8), nil
			}
			// Not a trap signal.
			return stopSig, nil
		case killed:
			if !status.Exited() && !status.Signaled() {
				return 0, fmt.Errorf("ptrace status unexpected: got %v, wanted exited", status)
			}
			return unix.Signal(status.ExitStatus()), nil
		default:
			// Should not happen.
			t.dumpAndPanic(fmt.Sprintf("unknown outcome: %v", outcome))
		}
	}
}

// kill kills the thread.
func (t *thread) kill() {
	unix.Tgkill(int(t.tgid), int(t.tid), unix.Signal(unix.SIGKILL))
}

// destroy kills and waits on the thread.
//
// Note that this should not be used in the general case; the death of threads
// will typically cause the death of the parent. This is a utility method for
// manually created threads.
func (t *thread) destroy() {
	t.detach()
	unix.Tgkill(int(t.tgid), int(t.tid), unix.Signal(unix.SIGKILL))
	t.wait(killed)
}

// init initializes trace options.
func (t *thread) init() error {
	// Set the TRACESYSGOOD option to differentiate real SIGTRAP.
	// set PTRACE_O_EXITKILL to ensure that the unexpected exit of the
	// sentry will immediately kill the associated stubs.
	errno := hostsyscall.RawSyscallErrno6(
		unix.SYS_PTRACE,
		unix.PTRACE_SETOPTIONS,
		uintptr(t.tid),
		0,
		unix.PTRACE_O_TRACESYSGOOD|unix.PTRACE_O_TRACEEXIT|unix.PTRACE_O_EXITKILL,
		0, 0)
	if errno != 0 {
		return fmt.Errorf("ptrace set options failed: %w", errno)
	}
	return nil
}

// syscall executes a system call cycle in the traced context.
//
// This is _not_ for use by application system calls, rather it is for use when
// a system call must be injected into the remote context (e.g. mmap, munmap).
// Note that clones are handled separately.
func (t *thread) syscall(regs *arch.Registers) (uintptr, error) {
	// Set registers.
	if err := t.setRegs(regs); err != nil {
		return 0, fmt.Errorf("ptrace set regs failed: %w", err)
	}

	for {
		// Execute the syscall instruction. The task has to stop on the
		// trap instruction which is right after the syscall
		// instruction.
		if errno := hostsyscall.RawSyscallErrno(unix.SYS_PTRACE, unix.PTRACE_CONT, uintptr(t.tid), 0); errno != 0 {
			return 0, fmt.Errorf("ptrace syscall-enter failed: %w", errno)
		}

		sig, err := t.wait(stopped)
		if err != nil {
			return 0, err
		}
		if sig == unix.SIGTRAP {
			// Reached syscall-enter-stop.
			break
		} else {
			// Some other signal caused a thread stop; ignore.
			if sig != unix.SIGSTOP && sig != unix.SIGCHLD {
				log.Warningf("The thread %d:%d has been interrupted by %d", t.tgid, t.tid, sig)
			}
			continue
		}
	}

	// Grab registers.
	if err := t.getRegs(regs); err != nil {
		return 0, fmt.Errorf("ptrace get regs failed: %w", err)
	}
	return syscallReturnValue(regs)
}

// syscallIgnoreInterrupt ignores interrupts on the system call thread and
// restarts the syscall if the kernel indicates that should happen.
func (t *thread) syscallIgnoreInterrupt(
	initRegs *arch.Registers,
	sysno uintptr,
	args ...arch.SyscallArgument) (uintptr, error) {
	for {
		regs := createSyscallRegs(initRegs, sysno, args...)
		rval, err := t.syscall(&regs)
		switch err {
		case ERESTARTSYS:
			continue
		case ERESTARTNOINTR:
			continue
		case ERESTARTNOHAND:
			continue
		default:
			return rval, err
		}
	}
}

// NotifyInterrupt implements interrupt.Receiver.NotifyInterrupt.
func (t *thread) NotifyInterrupt() {
	unix.Tgkill(int(t.tgid), int(t.tid), unix.Signal(platform.SignalInterrupt))
}

func (s *subprocess) incAwakeContexts() {
	nr := atomic.AddUint32(&s.contextQueue.numAwakeContexts, 1)
	if nr > uint32(maxSysmsgThreads) {
		return
	}
	fastpath.nrMaxAwakeStubThreads.Add(1)
}

func (s *subprocess) decAwakeContexts() {
	nr := atomic.AddUint32(&s.contextQueue.numAwakeContexts, ^uint32(0))
	if nr >= uint32(maxSysmsgThreads) {
		return
	}
	fastpath.nrMaxAwakeStubThreads.Add(^uint32(0))
}

// switchToApp is called from the main SwitchToApp entrypoint.
//
// This function returns true on a system call, false on a signal.
// The second return value is true if a syscall instruction can be replaced on
// a function call.
func (s *subprocess) switchToApp(c *platformContext, ac *arch.Context64) (isSyscall bool, shouldPatchSyscall bool, at hostarch.AccessType, err *platform.ContextError) {
	// Reset necessary registers.
	regs := &ac.StateData().Regs
	s.resetSysemuRegs(regs)
	if c.xorCmpRet != 0 {
		if uint64(ac.IP()) == c.xorCmpRet {
			completeXorCmp(regs)
		}
		c.xorCmpRet = 0
	}
	if c.goSyscallRet != 0 {
		if uint64(ac.IP()) == c.goSyscallRet {
			ac.SetIP(uintptr(c.goSyscallTrapRet))
		}
		c.goSyscallRet = 0
	}
	ctx := c.sharedContext.Load()
	ctx.shared.Regs = regs.PtraceRegs
	restoreArchSpecificState(ctx.shared, ac)

	// Check for interrupts, and ensure that future interrupts signal the context.
	if !c.interrupt.Enable() {
		// Pending interrupt; simulate.
		ctx.clearInterrupt()
		c.signalInfo = linux.SignalInfo{Signo: int32(platform.SignalInterrupt)}
		return false, false, hostarch.NoAccess, nil
	}
	defer func() {
		ctx.clearInterrupt()
		c.interrupt.Disable()
	}()

	restoreFPState(ctx, c, ac)

	// Place the context onto the context queue.
	if ctx.sleeping {
		ctx.sleeping = false
		s.incAwakeContexts()
		// Whoever woke the task chose the processor its goroutine runs on.
		ctx.dispatcherWoke = false
	}
	ctx.setState(sysmsg.ContextStateNone)
	handedOff, wake := s.handOff(ctx)
	if !handedOff {
		// A thread that takes the context from the queue sees whom it is
		// left to. Each store is a full barrier, which waits for the
		// stores of the registers before it: store only what changes.
		if wake != invalidThreadID {
			atomic.StoreUint64(&ctx.shared.WakeTime, uint64(cputicks()))
			atomic.StoreUint32(&ctx.shared.WakeThreadID, wake)
		} else if atomic.LoadUint32(&ctx.shared.WakeThreadID) != invalidThreadID {
			atomic.StoreUint32(&ctx.shared.WakeThreadID, invalidThreadID)
		}
		if err := s.contextQueue.add(ctx); err != nil {
			return false, false, hostarch.NoAccess, err
		}
	}

	if err := s.waitOnState(ctx, wake, handedOff); err != nil {
		if errors.Is(err, errDeadSubprocess) {
			return false, false, hostarch.NoAccess, errDeadSubprocessContext
		}
		return false, false, hostarch.NoAccess, corruptedSharedMemoryErr(err.Error())
	}

	ctxState := ctx.state()

	// Check if there's been an error.
	if ctxState == sysmsg.ContextStateUnexpectedDeath {
		threadID := ctx.threadID()
		if threadID == invalidThreadID {
			// switch_context() clears ThreadID once it has handed the
			// context back. A stub can still fail after that point while
			// restoring the next context (for example, while changing
			// FS/GS), so consult LastThreadID as well.
			threadID = ctx.lastThreadID()
		}
		s.sysmsgThreadsMu.RLock()
		sysThread, ok := s.sysmsgThreads[threadID]
		s.sysmsgThreadsMu.RUnlock()
		if ok && sysThread.msg.Err != 0 {
			sysmsgErr := sysThread.msg.ConvertSysmsgErr()
			log.BugTraceback(sysmsgErr)
			return false, false, hostarch.NoAccess, sysmsgErr
		}
		return false, false, hostarch.NoAccess, &platform.ContextError{
			Err:   fmt.Errorf("systrap unexpected death"),
			Errno: unix.ECHILD,
		}
	}

	// Copy register state locally.
	regs.PtraceRegs = ctx.shared.Regs
	retrieveArchSpecificState(ctx.shared, ac)
	c.needToPullFullState = true
	// We have a signal. We verify however, that the signal was
	// either delivered from the kernel or from this process. We
	// don't respect other signals.
	c.signalInfo = ctx.shared.SignalInfo
	if ctxState == sysmsg.ContextStateSyscallCanBePatched {
		ctxState = sysmsg.ContextStateSyscall
		shouldPatchSyscall = true
	}
	if ctxState == sysmsg.ContextStateSyscall || ctxState == sysmsg.ContextStateSyscallTrap {
		if maybePatchSignalInfo(regs, &c.signalInfo) {
			return false, false, hostarch.Execute, nil
		}
		if updateSyscallRegs(regs, ctxState) {
			c.xorCmpRet = uint64(ac.IP())
		}
		return true, shouldPatchSyscall, hostarch.NoAccess, nil
	} else if ctxState != sysmsg.ContextStateFault {
		return false, false, hostarch.NoAccess, corruptedSharedMemoryErr(fmt.Sprintf("unknown context state: %v", ctxState))
	}

	at = hostarch.NoAccess
	if c.signalInfo.Signo == int32(linux.SIGSEGV) {
		at = sigErrorToAccessType(ctx.shared.SigError)
	}
	return false, false, at, nil
}

// handOff gives ctx to the sysmsg thread that ran it last if that thread spins
// for a context, as it does for a while after it gives one to the Sentry, so
// that the context keeps its host thread and the host CPU the host's
// scheduler placed the thread on, as a host thread keeps its own across a
// system call. A thread that takes the next context in the queue instead takes
// the place of another context's: two application threads that wake each
// other end up on the sibling hardware threads of one core while another core
// idles, and run at half speed. Otherwise handOff returns that thread if it
// sleeps, for waitOnState to wake it rather than any thread, or
// invalidThreadID.
//
// It returns a sleeping thread only if the context ran at least placeRun in
// it last. A wake costs the Sentry a system call, and the context the time
// the thread takes to wake up, while other threads leave the context to it;
// a context that runs for less keeps little of its caches worth the wait,
// and any thread can take it, one that spins at once. Where many threads of
// a process make system calls, most come back to a thread that fell asleep
// while the Sentry handled the others' calls.
//
// The context of a subprocess with one stub thread goes back to that thread
// either way: handOff hands it over if the thread spins, and otherwise leaves
// it to the queue, without reading the thread's state. The thread writes its
// sysmsg as it spins and sleeps, and each line of it the Sentry reads waits
// for the thread's CPU to give it up: where many such processes keep the
// Sentry busy, their threads mostly sleep by the time their contexts come
// back.
func (s *subprocess) handOff(ctx *sharedContext) (bool, uint32) {
	one := s.nrStubThreads.Load() < 2
	// The stub writes the ID, in memory the application can write.
	tid := ctx.lastThreadID()
	if tid >= uint32(len(s.stubThreads)) {
		return false, invalidThreadID
	}
	t := s.stubThreads[tid].Load()
	if t == nil {
		return false, invalidThreadID
	}
	if h := atomic.LoadUint32(&t.msg.Handoff); h == sysmsg.HandoffOpen || h == sysmsg.HandoffHeld {
		// As contextQueue.add accounts a context it queues, and tells the
		// stub threads whether to spin. A held handoff keeps the count of
		// the context the thread gave back last, which ctx takes over.
		ctx.startWaitingTS = cputicks()
		fastpath.recordActivity()
		s.contextQueue.setFastPathDisabled(!fastpath.stubFastPath())
		if h == sysmsg.HandoffOpen {
			atomic.AddUint32(&s.contextQueue.numActiveContexts, 1)
		}
		if atomic.CompareAndSwapUint32(&t.msg.Handoff, h, sysmsg.HandoffContext+ctx.contextID) {
			s.contextQueue.takeUsedFastPath()
			return true, invalidThreadID
		}
		if h == sysmsg.HandoffOpen {
			atomic.AddUint32(&s.contextQueue.numActiveContexts, ^uint32(0))
		}
	}
	if one {
		return false, invalidThreadID
	}
	if uint64(ctx.ran) >= placeRun && t.msg.State.Get() == sysmsg.ThreadStateAsleep {
		return false, tid
	}
	return false, invalidThreadID
}

// waitOnState waits for the stub to run ctx until it traps back. If wake is a
// thread ID, the thread sleeps and the context, queued, is left to it: it is
// woken first. If handedOff, handOff gave the context to a stub thread, which
// alone can take it: no thread is kicked for it, which would find nothing to
// run, and go back to sleep.
func (s *subprocess) waitOnState(ctx *sharedContext, wake uint32, handedOff bool) error {
	if s.dead.Load() {
		return errDeadSubprocess
	}
	ctx.kicked = handedOff
	slowPath := false
	if wake != invalidThreadID {
		ctx.kicked = s.wakeSysmsgThread(ctx, wake)
	}
	if !ctx.kicked && (!s.contextQueue.fastPathEnabled() || atomic.LoadUint32(&s.contextQueue.numActiveThreads) == 0) {
		ctx.kicked = s.kickSysmsgThread()
	}
	s.pollState(ctx)
	ctx.dispatcherWoke = false
	for curState := ctx.state(); curState == sysmsg.ContextStateNone; curState = ctx.state() {
		if !slowPath {
			events, shared := s.dispatcher.waitFor(ctx)
			if shared {
				ctx.dispatcherWoke = true
			}
			if events&sharedContextKicked != 0 {
				if ctx.kicked {
					continue
				}
				if ctx.isAcked() {
					ctx.kicked = true
					continue
				}
				s.kickSysmsgThread()
				ctx.kicked = true
				continue
			}
			if events&sharedContextSlowPath != 0 {
				ctx.disableSentryFastPath()
				slowPath = true
				continue
			}
		} else {
			// If the context already received a handshake then it knows it's being
			// worked on.
			if !ctx.kicked && !ctx.isAcked() {
				ctx.kicked = s.kickSysmsgThread()
			}

			ctx.dispatcherWoke = false
			if err := ctx.sleepOnState(curState); err != nil {
				return err
			}
		}
	}

	ctx.recordLatency()
	ctx.roundTrip = ctx.stubRoundTrip()
	if ctx.roundTrip >= ctx.roundTripPeak {
		ctx.roundTripPeak = ctx.roundTrip
	} else {
		ctx.roundTripPeak -= (ctx.roundTripPeak - ctx.roundTrip) / 8
	}
	ctx.ran = ctx.stubRan()
	ctx.resetLatencyMeasures()
	ctx.enableSentryFastPath()

	return nil
}

// pollState polls the state of ctx until the stub gives the context back, for
// at most pollBudget, if the stub took less than selfPollTimeout the last
// time; s's dispatcher waits for it after that.
//
// The dispatcher polls the state of every context a goroutine waits for, and
// wakes the goroutine of each it finds changed on the processor the
// dispatcher runs on, to run there next: the goroutines of contexts that
// stub threads give back fast take turns on that processor, and the Sentry
// handles the system calls of the subprocesses that share the dispatcher as
// on one CPU (see dispatchers). A goroutine that polls itself keeps its
// processor.
//
// It does so only if other contexts wait in s's dispatcher already, or if
// the stub took less than selfPollAlone, when the dispatcher's own work
// would be a good part of the wait: the goroutine of a context alone in the
// dispatcher runs the dispatcher, which polls the context much as the
// goroutine would. And it does so only if its context mayPoll, which spares
// host CPUs for the contexts' own threads.
//
// But where the stub took longer than selfPollAlone, a goroutine that shares
// its processor with the dispatcher does not poll: one that another
// goroutine's round of the dispatcher woke runs on that processor, where the
// dispatcher's next round waits to run behind it as long as it polls, and the
// goroutines of the contexts that come back meanwhile wait for that round; and
// one that ran the dispatcher and handed it on has the goroutine it handed it
// to wait behind it. A shorter poll delays them little, and spares its context
// a wait through the dispatcher. The goroutine is free to poll again once a
// wait for its context ends without the dispatcher, or in a dispatcher that it
// ran alone and left to no other goroutine, or once its task sleeps: whoever
// wakes the task decides where its goroutine runs.
func (s *subprocess) pollState(ctx *sharedContext) {
	rt := ctx.roundTrip
	if rt <= 0 || uint64(rt) > selfPollTimeout || !fastpath.sentryFastPath() || !ctx.mayPoll() ||
		(uint64(rt) > selfPollAlone && (ctx.dispatcherWoke || !s.dispatcher.waiting.Load())) {
		// The goroutine waits through the dispatcher, which lets other
		// goroutines run on its processor.
		ctx.polledSince = 0
		return
	}
	budget := s.pollBudget(ctx, rt)
	spun := false
	now := cputicks()
	for ctx.state() == sysmsg.ContextStateNone {
		waited := uint64(now - ctx.startWaitingTS)
		if waited > budget {
			ctx.polledSince = 0
			break
		}
		if !ctx.kicked && waited > handshakeTimeout {
			// As the dispatcher has the goroutine do.
			if !ctx.isAcked() {
				s.kickSysmsgThread()
			}
			ctx.kicked = true
		}
		spun = true
		spinloop()
		now = cputicks()
	}
	if spun && !fastpath.usedSentryFastPath.Load() {
		fastpath.usedSentryFastPath.Store(true)
	}
	if ctx.state() == sysmsg.ContextStateNone {
		return
	}
	// The goroutine keeps its processor from goroutines that wait for one,
	// the dispatcher among them, as long as it polls: let them run now and
	// then.
	if ctx.polledSince == 0 {
		ctx.polledSince = now
	} else if uint64(now-ctx.polledSince) > selfPollYield {
		ctx.polledSince = now
		yield()
	}
}

// pollBudget returns how long, in cputicks, the goroutine of ctx polls the
// state of ctx in pollState, the stub having taken rt the last time: twice
// as long as the stub took at most of late (roundTripPeak), or, if the
// subprocess has more than peakContexts awake contexts, twice rt; and at
// most selfPollTimeout.
//
// The peak of round trips, rather than the last one, sets how long it polls:
// a process that takes turns with another, as through signals, has its stub
// take round trips of different lengths in turn, as a signal handler's after
// a short one; and a poll that misses has the goroutine wait through the
// dispatcher, where the goroutines that wait together take turns on one
// processor.
//
// But not in a subprocess with many awake contexts: there a poll that lasts
// keeps a stub thread spinning for each context and the goroutine of each
// polling for it, over more CPUs, and more L3 caches, than the contexts' own
// threads need, where fewer stub threads that take turns running the
// contexts, while their goroutines wait through the dispatcher, make more
// system calls. See peakContexts. The count of awake contexts is in memory
// the stub threads can write: a process that changes it changes only how
// long its own goroutines poll, at most selfPollTimeout as ever.
func (s *subprocess) pollBudget(ctx *sharedContext, rt int64) uint64 {
	peak := ctx.roundTripPeak
	if atomic.LoadUint32(&s.contextQueue.numAwakeContexts) > peakContexts {
		peak = 0
	}
	return min(2*uint64(max(rt, peak)), selfPollTimeout)
}

// canKickSysmsgThread returns true if a new thread can be kicked.
// The second return value is the expected number of threads after kicking a
// new one.
func (s *subprocess) canKickSysmsgThread() (bool, uint32) {
	if s.dead.Load() {
		return false, 0
	}
	// numActiveContexts and numActiveThreads can be changed from stub
	// threads that handles the contextQueue without any locks. The idea
	// here is that any stub thread that gets CPU time can make some
	// progress. In stub threads, we can use only spinlock-like
	// synchronizations, but they don't work well because a thread that
	// holds a lock can be preempted by another thread that is waiting for
	// the same lock.
	nrActiveThreads := atomic.LoadUint32(&s.contextQueue.numActiveThreads)
	nrThreadsToWakeup := atomic.LoadUint32(&s.contextQueue.numThreadsToWakeup)
	nrActiveContexts := atomic.LoadUint32(&s.contextQueue.numActiveContexts)

	nrActiveThreads += nrThreadsToWakeup + 1
	if nrActiveThreads > nrActiveContexts {
		// This can happen when one or more stub threads are
		// waiting for cpu time. The host probably has more
		// running tasks than a number of cpu-s.
		return false, nrActiveThreads
	}
	return true, nrActiveThreads
}

// kickSysmsgThread returns true if it was able to wake up or create a new sysmsg
// stub thread.
func (s *subprocess) kickSysmsgThread() bool {
	kick, _ := s.canKickSysmsgThread()
	if !kick {
		return false
	}

	s.kickSysmsgMu.Lock()
	kick, nrThreads := s.canKickSysmsgThread()
	if !kick {
		s.kickSysmsgMu.Unlock()
		return false
	}
	numTimesStubKicked.Increment()
	atomic.AddUint32(&s.contextQueue.numThreadsToWakeup, 1)
	if s.numSysmsgThreads < maxStubThreads && s.numSysmsgThreads < int(nrThreads) {
		s.numSysmsgThreads++
		s.kickSysmsgMu.Unlock()
		if err := s.createSysmsgThread(); err != nil {
			log.Warningf("Unable to create a new stub thread: %s", err)
			s.kickSysmsgMu.Lock()
			s.numSysmsgThreads--
			s.kickSysmsgMu.Unlock()
		}
	} else {
		s.kickSysmsgMu.Unlock()
	}
	s.wakeAnySleeper()

	return true
}

// wakeAnySleeper wakes a stub thread that sleeps for a context, and returns
// whether it found one: the thread that went to sleep last and still sleeps,
// of the last recentSleeperSlots that did, or else any. The host CPU of the
// last is likely still awake and fast, and its caches warm; and the work of a
// subprocess stays on the threads it needs, rather than spread over every
// thread it ever had, each on a host CPU of its own. None sleeps if every
// thread runs, or is about to sleep and finds the request the caller made
// for a thread in contextQueue.numThreadsToWakeup.
func (s *subprocess) wakeAnySleeper() bool {
	q := s.contextQueue
	// Stub threads write the slots and bits, in memory the application can
	// write: wakeSleeper checks the IDs.
	idx := atomic.LoadUint32(&q.recentSleeperIdx)
	for i := uint32(1); i <= recentSleeperSlots; i++ {
		if s.wakeSleeper(atomic.LoadUint32(&q.recentSleepers[(idx-i)%recentSleeperSlots])) {
			return true
		}
	}
	words := min((len(s.stubThreads)+31)/32, len(q.sleepers))
	for i := 0; i < words; i++ {
		for w := atomic.LoadUint32(&q.sleepers[i]); w != 0; w &= w - 1 {
			if s.wakeSleeper(uint32(i*32 + bits.TrailingZeros32(w))) {
				return true
			}
		}
	}
	return false
}

// wakeSleeper wakes the stub thread tid if it sleeps for a context, and returns
// whether it did. The caller made a request for a thread in
// contextQueue.numThreadsToWakeup first.
//
// The thread sleeps on a futex of its own (see
// sysmsg_lib.c:stub_thread_sleep): its wake costs the Sentry one system call
// that finds the thread at once, and takes no lock that the sleeps and wakes
// of the subprocess's other threads take.
func (s *subprocess) wakeSleeper(tid uint32) bool {
	if tid >= uint32(len(s.stubThreads)) {
		return false
	}
	t := s.stubThreads[tid].Load()
	if t == nil || !s.contextQueue.claimSleeper(tid) {
		return false
	}
	wakeStubThread(t.msg)
	return true
}

// wakeSysmsgThread wakes the sleeping sysmsg thread tid for ctx, which is queued
// and left to it. If the thread is not waiting to be woken, it leaves ctx to any
// thread, and wakes any.
func (s *subprocess) wakeSysmsgThread(ctx *sharedContext, tid uint32) bool {
	s.kickSysmsgMu.Lock()
	atomic.AddUint32(&s.contextQueue.numThreadsToWakeup, 1)
	s.kickSysmsgMu.Unlock()
	numTimesStubKicked.Increment()
	if s.wakeSleeper(tid) {
		return true
	}
	// The thread is not waiting yet, or no longer: any thread can take ctx,
	// and the request.
	atomic.StoreUint32(&ctx.shared.WakeThreadID, invalidThreadID)
	s.wakeAnySleeper()
	return true
}

// syscall executes the given system call without handling interruptions.
func (s *subprocess) syscall(sysno uintptr, args ...arch.SyscallArgument) (uintptr, error) {
	var ret uintptr
	err := s.withAliveRLock(func() error {
		s.syscallThreadMu.Lock()
		defer s.syscallThreadMu.Unlock()
		r, err := s.syscallThread.syscall(sysno, args...)
		ret = r
		return err
	})
	return ret, err
}

// MapFile implements platform.AddressSpace.MapFile.
func (s *subprocess) MapFile(addr hostarch.Addr, f memmap.File, fr memmap.FileRange, at hostarch.AccessType, precommit bool) error {
	var (
		fd  int
		err error
	)
	if mf, ok := f.(*pgalloc.MemoryFile); ok {
		// Application memory, whose descriptor stays open.
		fd, err = mf.DataFD(fr)
	} else if fd, err = memmap.PinDataFD(f, fr); err == nil {
		defer memmap.UnpinDataFD(f)
	}
	if err != nil {
		return err
	}
	var flags int
	if precommit {
		flags |= unix.MAP_POPULATE
	}
	ar := hostarch.AddrRange{addr, addr + hostarch.Addr(fr.Length())}
	if overlapsStub(ar) {
		// The stub's own memory is there, in an address space laid out
		// with more addresses than systrap gives (see stubRanges), and
		// mapping over it would break the stub: the application's
		// faults there fail instead.
		stubOverlapWarning.Do(func() {
			log.Warningf("The application's memory at %v overlaps the systrap stub's in an address space that another platform laid out; faults there fail", ar)
		})
		return unix.EFAULT
	}
	s.hostMaps.mu.Lock()
	defer s.hostMaps.mu.Unlock()
	s.hostMaps.makeRoomLocked(s, ar)
	_, err = s.syscall(
		unix.SYS_MMAP,
		arch.SyscallArgument{Value: uintptr(addr)},
		arch.SyscallArgument{Value: uintptr(fr.Length())},
		arch.SyscallArgument{Value: uintptr(at.Prot())},
		arch.SyscallArgument{Value: uintptr(flags | unix.MAP_SHARED | unix.MAP_FIXED)},
		arch.SyscallArgument{Value: uintptr(fd)},
		arch.SyscallArgument{Value: uintptr(fr.Start)})
	if err == nil {
		s.hostMaps.mappedLocked(ar, fd, fr.Start, at)
	} else if err != errDeadSubprocess {
		// A failed mmap may have unmapped what it was to replace, or not:
		// unmap it, so that hostMaps holds all that the stub maps.
		s.unmapLocked(ar)
	}
	return err
}

// MappedRange implements platform.MappedRange.MappedRange.
func (s *subprocess) MappedRange(ar hostarch.AddrRange) hostarch.AddrRange {
	s.hostMaps.mu.Lock()
	defer s.hostMaps.mu.Unlock()
	return s.hostMaps.mappedRangeLocked(ar)
}

// Unmap implements platform.AddressSpace.Unmap.
func (s *subprocess) Unmap(addr hostarch.Addr, length uint64) {
	ar := hostarch.AddrRange{addr, addr + hostarch.Addr(length)}
	s.hostMaps.mu.Lock()
	defer s.hostMaps.mu.Unlock()
	// The application's addresses may lie on both sides of the stub's own
	// memory (see stubRanges), which an unmap of all of the address space
	// spans: unmap only the application's.
	for _, sr := range stubRanges() {
		if ar.End <= sr.Start {
			break
		}
		if ar.Start < sr.Start {
			s.unmapMappedLocked(hostarch.AddrRange{ar.Start, sr.Start})
		}
		if ar.Start = max(ar.Start, sr.End); ar.Start >= ar.End {
			return
		}
	}
	s.unmapMappedLocked(ar)
}

// unmapMappedLocked unmaps ar, a range of the application's addresses, in
// s's stub if the stub maps any of it.
//
// +checklocks:s.hostMaps.mu
func (s *subprocess) unmapMappedLocked(ar hostarch.AddrRange) {
	if s.hostMaps.mappedRangeLocked(ar).Length() == 0 {
		// The stub maps none of ar, as when mm replaces pages that it never
		// faulted: spare it the munmap.
		return
	}
	s.unmapLocked(ar)
}

// stubOverlapWarning logs the first application mapping that MapFile refuses
// because the stub's own memory is there.
var stubOverlapWarning sync.Once

// stubRanges returns the stub's own memory in its processes, in address
// order: its code and read-only data, with the guard page after them, and
// its stacks, queues and thread contexts. The stub's processes leave the gap
// between them unmapped, as they do the rest of [maxStubUserAddress,
// maximumUserAddress). Applications have no addresses there, but for an
// address space laid out with more addresses than systrap gives, as KVM's
// were (they reached maximumUserAddress), which keeps its mappings there.
func stubRanges() [2]hostarch.AddrRange {
	return [2]hostarch.AddrRange{
		{hostarch.Addr(stubStart), hostarch.Addr(stubROMapEnd) + hostarch.PageSize},
		{hostarch.Addr(stubDataStart), hostarch.Addr(stubEnd)},
	}
}

// syscallThreadStackID is the per-thread slot of a subprocess's syscall
// thread: the first, which its subprocess takes before any sysmsg thread.
const syscallThreadStackID = 0

// stubFutexStart returns the start of the stub's memory where its sysmsg
// threads use futexes: their own per-thread slots, which follow the syscall
// thread's, and the context queue and thread contexts above them. Their
// seccomp program keeps their futex calls above it, off the syscall thread's
// messages (see stubfilter.SysmsgThread).
func stubFutexStart() uintptr {
	return stubSysmsgStack + sysmsg.PerThreadMemSize*(syscallThreadStackID+1)
}

// overlapsStub returns true if ar overlaps the stub's own memory.
func overlapsStub(ar hostarch.AddrRange) bool {
	if ar.Length() == 0 {
		return false
	}
	for _, sr := range stubRanges() {
		if ar.Overlaps(sr) {
			return true
		}
	}
	return false
}

// unmapLocked unmaps ar in s's stub.
//
// +checklocks:s.hostMaps.mu
func (s *subprocess) unmapLocked(ar hostarch.AddrRange) {
	// Unmapping part of a host mapping splits it in two.
	s.hostMaps.makeRoomLocked(s, ar)
	err := s.munmap(ar.Start, uint64(ar.Length()))
	if err == unix.ENOMEM {
		// Unmapping part of a host mapping splits it in two, which the host
		// refuses to a process that has as many mappings as it allows
		// (vm.max_map_count). Unmap all of the application's addresses
		// instead, which splits none: they are only a cache of the address
		// space's mappings, which faults map again.
		err = s.unmapApplicationAddresses()
		s.hostMaps.resetLocked()
	} else {
		s.hostMaps.unmappedLocked(ar)
	}
	if err != nil && err != errDeadSubprocess {
		if s.replyForgeable() {
			s.killForgedReply(fmt.Sprintf("munmap(%x, %x)", ar.Start, ar.Length()), err)
			return
		}
		// We never expect this to happen.
		panic(fmt.Sprintf("munmap(%x, %x)) failed: %v", ar.Start, ar.Length(), err))
	}
}

// unmapApplicationAddresses unmaps all of the application's addresses in s's
// stub, which splits none of its mappings: those below the stub's own memory,
// and those between and above its ranges (see stubRanges).
func (s *subprocess) unmapApplicationAddresses() error {
	var start hostarch.Addr
	for _, sr := range stubRanges() {
		if start < sr.Start {
			if err := s.munmap(start, uint64(sr.Start-start)); err != nil {
				return err
			}
		}
		start = sr.End
	}
	if end := hostarch.Addr(maximumUserAddress); start < end {
		return s.munmap(start, uint64(end-start))
	}
	return nil
}

// munmap unmaps length bytes at addr in s's stub.
func (s *subprocess) munmap(addr hostarch.Addr, length uint64) error {
	_, err := s.syscall(
		unix.SYS_MUNMAP,
		arch.SyscallArgument{Value: uintptr(addr)},
		arch.SyscallArgument{Value: uintptr(length)})
	return err
}

func (s *subprocess) PullFullState(c *platformContext, ac *arch.Context64) error {
	sc := c.sharedContext.Load()
	if !sc.isActiveInSubprocess(s) {
		panic("Attempted to PullFullState for context that is not used in subprocess")
	}
	saveFPState(sc, ac)
	return nil
}

var (
	sysmsgThreadPriorityOnce sync.Once
	sysmsgThreadPriority     int
)

// initSysmsgThreadPriority looks at the current priority of the process
// and updates `sysmsgThreadPriority` accordingly.
func initSysmsgThreadPriority() {
	sysmsgThreadPriorityOnce.Do(func() {
		prio, err := unix.Getpriority(unix.PRIO_PROCESS, 0)
		if err != nil {
			panic("unable to get current scheduling priority")
		}
		// Sysmsg threads are executed with a priority one lower than the Sentry.
		sysmsgThreadPriority = 20 - prio + 1
	})
}

// createSysmsgThread creates a new sysmsg thread.
// The thread starts processing any available context in the context queue.
func (s *subprocess) createSysmsgThread() (err error) {
	defer func() {
		if r := recover(); r != nil {
			if !stubDied(s, r) {
				panic(r)
			}
			err = errDeadSubprocess
		}
	}()
	return s.withAliveRLock(s.createSysmsgThreadLocked)
}

// +checklocksread:s.aliveMu
func (s *subprocess) createSysmsgThreadLocked() error {
	// Create a new seccomp process.
	var r requestThread
	r.thread = make(chan *thread)
	s.requests <- r
	p := <-r.thread
	if p == nil {
		return fmt.Errorf("createSysmsgThread: failed to get clone")
	}
	success := false
	defer func() {
		if !success {
			s.sysmsgStackPool.Put(p.sysmsgStackID)
		}
	}()

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := p.attach(); err != nil {
		return err
	}

	// Skip SIGSTOP.
	if errno := hostsyscall.RawSyscallErrno(unix.SYS_PTRACE, unix.PTRACE_CONT, uintptr(p.tid), 0); errno != 0 {
		return fmt.Errorf("ptrace cont failed: %w", errno)
	}
	sig, err := p.wait(stopped)
	if err != nil {
		return fmt.Errorf("error waiting for new clone: %w", err)
	}
	if sig != unix.SIGSTOP {
		return fmt.Errorf("error waiting for new clone: expected SIGSTOP, got %v", sig)
	}

	// Allocate a new stack for the BPF process.
	opts := pgalloc.AllocOpts{
		Kind: usage.System,
		Dir:  pgalloc.TopDown,
	}
	fr, err := s.memoryFile.Allocate(uint64(sysmsg.PerThreadSharedStackSize), opts)
	if err != nil {
		return fmt.Errorf("failed to allocate a new stack: %w", err)
	}
	defer func() {
		if !success {
			s.memoryFile.DecRef(fr)
		}
	}()
	sysThread := &sysmsgThread{
		thread:     p,
		subproc:    s,
		stackRange: fr,
	}
	// Use the sysmsgStackID as a handle on this thread instead of host tid in
	// order to be able to reliably specify invalidThreadID.
	threadID := uint32(p.sysmsgStackID)

	// Map the stack into the sentry.
	sentryStackAddr, own, err := sentryMapping(s.memoryFile, fr)
	if err != nil {
		return fmt.Errorf("mmap failed: %w", err)
	}
	sysThread.stackOwn = own
	defer func() {
		if !success {
			unmapFromSentry(sentryStackAddr, sysmsg.PerThreadSharedStackSize, own)
		}
	}()

	// Before installing the stub syscall filters, we need to call a few
	// system calls (e.g. sigaltstack, sigaction) which have in-memory
	// arguments.  We need to prevent changing these parameters by other
	// stub threads, so lets map the future BPF stack as read-only and
	// fill syscall arguments from the Sentry.
	sysmsgStackAddr := sysThread.sysmsgPerThreadMemAddr() + sysmsg.PerThreadSharedStackOffset
	err = sysThread.mapStack(sysmsgStackAddr, true)
	if err != nil {
		return fmt.Errorf("mmap failed: %w", err)
	}

	if err := sysThread.init(sentryStackAddr, sysmsgStackAddr); err != nil {
		return err
	}

	// Map the stack into the BPF process.
	err = sysThread.mapStack(sysmsgStackAddr, false)
	if err != nil {
		return fmt.Errorf("mmap failed: %w", err)
	}

	// Map the stack into the BPF process.
	privateStackAddr := sysThread.sysmsgPerThreadMemAddr() + sysmsg.PerThreadPrivateStackOffset
	err = sysThread.mapPrivateStack(privateStackAddr, sysmsg.PerThreadPrivateStackSize)
	if err != nil {
		return fmt.Errorf("mmap failed: %w", err)
	}

	sysThread.setMsg(sysmsg.StackAddrToMsg(sentryStackAddr))
	sysThread.msg.Init(threadID)
	sysThread.msg.Self = uint64(sysmsgStackAddr + sysmsg.MsgOffsetFromSharedStack)
	sysThread.msg.SyshandlerStack = uint64(sysmsg.StackAddrToSyshandlerStack(sysThread.sysmsgPerThreadMemAddr()))
	sysThread.msg.Syshandler = uint64(stubSysmsgStart + uintptr(sysmsg.Sighandler_blob_offset____export_syshandler))

	sysThread.msg.State.Set(sysmsg.ThreadStateInitializing)

	if err := unix.Setpriority(unix.PRIO_PROCESS, int(p.tid), sysmsgThreadPriority); err != nil {
		log.Warningf("Unable to change priority of a stub thread: %s", err)
	}

	// Install a pre-compiled seccomp rules for the BPF process.
	_, err = p.syscallIgnoreInterrupt(&p.initRegs, unix.SYS_PRCTL,
		arch.SyscallArgument{Value: uintptr(linux.PR_SET_NO_NEW_PRIVS)},
		arch.SyscallArgument{Value: uintptr(1)},
		arch.SyscallArgument{Value: uintptr(0)},
		arch.SyscallArgument{Value: uintptr(0)},
		arch.SyscallArgument{Value: uintptr(0)},
		arch.SyscallArgument{Value: uintptr(0)})
	if err != nil {
		return fmt.Errorf("prctl(PR_SET_NO_NEW_PRIVS) failed: %w", err)
	}

	_, err = p.syscallIgnoreInterrupt(&p.initRegs, seccomp.SYS_SECCOMP,
		arch.SyscallArgument{Value: uintptr(linux.SECCOMP_SET_MODE_FILTER)},
		arch.SyscallArgument{Value: uintptr(0)},
		arch.SyscallArgument{Value: stubSysmsgRules})
	if err != nil {
		return fmt.Errorf("seccomp failed: %w", err)
	}

	// Prepare to start the BPF process.
	tregs := &arch.Registers{}
	s.resetSysemuRegs(tregs)
	setArchSpecificRegs(sysThread, tregs)
	if err := p.setRegs(tregs); err != nil {
		return fmt.Errorf("ptrace set regs failed: %w", err)
	}
	// Send a fake event to stop the BPF process so that it enters the sighandler.
	if e := hostsyscall.RawSyscallErrno(unix.SYS_TGKILL, uintptr(sysThread.thread.tgid), uintptr(sysThread.thread.tid), uintptr(unix.SIGSEGV)); e != 0 {
		return fmt.Errorf("tkill failed: %w", e)
	}
	// Skip SIGSTOP.
	if e := hostsyscall.RawSyscallErrno(unix.SYS_TGKILL, uintptr(p.tgid), uintptr(p.tid), uintptr(unix.SIGCONT)); e != 0 {
		return fmt.Errorf("tkill failed: %w", e)
	}
	s.sysmsgThreadsMu.Lock()
	s.sysmsgThreads[threadID] = sysThread
	s.stubThreads[threadID].Store(sysThread)
	s.nrStubThreads.Add(1)
	s.sysmsgThreadsMu.Unlock()

	// Resume the BPF process.
	if errno := hostsyscall.RawSyscallErrno(unix.SYS_PTRACE, unix.PTRACE_DETACH, uintptr(p.tid), 0); errno != 0 {
		s.sysmsgThreadsMu.Lock()
		delete(s.sysmsgThreads, threadID)
		s.stubThreads[threadID].Store(nil)
		s.nrStubThreads.Add(-1)
		s.sysmsgThreadsMu.Unlock()
		return fmt.Errorf("can't detach new clone: %w", errno)
	}

	success = true
	return nil
}

// PreFork implements platform.AddressSpace.PreFork.
// We need to take the usertrap lock to be sure that fork() will not be in the
// middle of applying a binary patch.
func (s *subprocess) PreFork() {
	s.usertrap.PreFork()
}

// PostFork implements platform.AddressSpace.PostFork.
func (s *subprocess) PostFork() {
	s.usertrap.PostFork() // +checklocksforce: PreFork acquires, above.
}

// activateContext activates the context in this subprocess.
// No-op if the context is already active within the subprocess; if not,
// deactivates it from its last subprocess.
func (s *subprocess) activateContext(c *platformContext) error {
	if !c.sharedContext.Load().isActiveInSubprocess(s) {
		if sc := c.sharedContext.Swap(nil); sc != nil {
			sc.release()
		}

		shared, err := s.getSharedContext()
		if err != nil {
			return err
		}
		c.sharedContext.Store(shared)
	}
	return nil
}
