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

// Package systrap provides a seccomp-based implementation of the platform
// interface.
//
// In a nutshell, it works as follows:
//
// The creation of a new address space creates a new child processes.
//
// The creation of a new stub thread creates a new system thread with a
// specified address space. To initialize this thread, the following action
// will be done:
//   - install a signal stack which is shared with the Sentry.
//   - install a signal handler for SYS, BUS, FPE, CHLD, TRAP, SEGV signals.
//     This signal handler is a key part of the systrap platform. Any stub event
//     which has to be handled in a privilege mode (by the Sentry) triggers one of
//     previous signals. The signal handler is running on the separate stack which
//     is shared with the Sentry. There is the sysmsg structure to synchronize the
//     Sentry and a stub thread.
//   - install seccomp filters to trap user system calls.
//   - send a fake SIGSEGV to stop the thread in the signal handler.
//
// A platformContext is just a collection of temporary variables. Calling Switch on a
// platformContext does the following:
//
//	Set up proper registers and an FPU state on a stub signal frame.
//	Wake up a stub thread by changing sysmsg->stage and calling FUTEX_WAKE.
//	Wait for new stub event by polling sysmsg->stage.
//
// Lock order:
//
//	subprocessPool.mu
//		subprocess.mu
//
//	subprocess.aliveMu
//		subprocess.syscallThreadMu
//		subprocess.sysmsgThreadsMu
//
// +checkalignedignore
package systrap

import (
	"fmt"
	"os"
	"runtime"
	"sync"
	"sync/atomic"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/abi/linux"
	pkgcontext "gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/fdbudget"
	"gvisor.dev/gvisor/pkg/gomaxprocs"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/memutil"
	"gvisor.dev/gvisor/pkg/sentry/arch"
	"gvisor.dev/gvisor/pkg/sentry/hostmm"
	"gvisor.dev/gvisor/pkg/sentry/pgalloc"
	"gvisor.dev/gvisor/pkg/sentry/platform"
	"gvisor.dev/gvisor/pkg/sentry/platform/interrupt"
	"gvisor.dev/gvisor/pkg/sentry/platform/systrap/sysmsg"
	"gvisor.dev/gvisor/pkg/sentry/platform/systrap/usertrap"
)

var (
	// stubStart is the link address for our stub, and determines the
	// maximum user address. This is valid only after a call to stubInit.
	//
	// We attempt to link the stub here, and adjust downward as needed.
	stubStart uintptr = stubInitAddress

	stubInitProcess uintptr

	// Memory region to store thread specific stacks.
	stubSysmsgStack uintptr
	stubSysmsgStart uintptr
	stubSysmsgEnd   uintptr
	// Memory region to store the contextQueue.
	stubContextQueueRegion    uintptr
	stubContextQueueRegionLen uintptr
	// Memory region to store instances of sysmsg.ThreadContext.
	stubContextRegion    uintptr
	stubContextRegionLen uintptr
	// The memory blob with precompiled seccomp rules.
	stubSysmsgRules     uintptr
	stubSysmsgRulesLen  uintptr
	stubSyscallRules    uintptr
	stubSyscallRulesLen uintptr

	stubSpinningThreadQueueAddr uintptr
	stubSpinningThreadQueueSize uintptr

	// stubROMapEnd is the end address of the read-only stub region that
	// contains the code and precompiled seccomp rules.
	stubROMapEnd uintptr

	// stubDataStart is the start of the stub's stacks, queues and thread
	// contexts, which end at stubEnd. Between the guard page after
	// stubROMapEnd and stubDataStart is a gap of random length that the
	// stub's processes leave unmapped (see stubRanges).
	stubDataStart uintptr

	// stubEnd is the first byte past the end of the stub, as with
	// stubStart this is valid only after a call to stubInit.
	stubEnd uintptr

	// stubInitialized controls one-time stub initialization.
	stubInitialized sync.Once

	// latencyMonitoring controls one-time initialization of the fastpath
	// control goroutine.
	latencyMonitoring sync.Once

	// archState stores architecture-specific details used in the platform.
	archState sysmsg.ArchState

	// disableSyscallPatching controls if Systrap is allowed to patch
	// syscall invocation sites.
	//
	// This is a hacky global and is not toggleable at runtime! Once it has
	// been flipped for one Systrap instance, it will apply to all previously
	// created and future instances too.
	disableSyscallPatching bool
)

// platformContext is an implementation of the platform context.
type platformContext struct {
	platform.NoCPUNumbers

	// signalInfo is the signal info, if and when a signal is received.
	signalInfo linux.SignalInfo

	// interrupt is the interrupt platformContext.
	interrupt interrupt.Forwarder

	// sharedContext is everything related to this platformContext that is resident in
	// shared memory with the stub thread.
	// sharedContext is only written on the Task goroutine, but atomic because
	// NotifyInterrupt may read it from any goroutines.
	sharedContext atomic.Pointer[sharedContext]

	// needRestoreFPState indicates that the FPU state has been changed by
	// the Sentry and has to be updated on the stub thread.
	needRestoreFPState bool

	// needToPullFullState indicates that the Sentry doesn't have a full
	// state of the thread.
	needToPullFullState bool

	// hostCPU is sysmsg.ThreadContext.HostCPU as the context's last switch
	// left it.
	hostCPU atomic.Uint32

	// xorCmpRet is the address that the syscall the context made last
	// returns to if it came from a usertrap of the read(2) of glibc 2.26 to
	// 2.40, the address of the cmp that follows the syscall, or 0. If the
	// context resumes there, the Sentry runs the cmp, which the usertrap's
	// patch replaced.
	xorCmpRet uint64

	// goSyscallRet is where the syscall that the context made last returns
	// natively, if it came from a usertrap of Go's syscalls: the cmp of the
	// code that the usertrap's patch replaced, where systrap reports it
	// (usertrap.State.GoSyscallReturn), and goSyscallTrapRet where it
	// returns in the usertrap. If the context resumes at goSyscallRet,
	// it resumes at goSyscallTrapRet, as the usertrap would have.
	goSyscallRet, goSyscallTrapRet uint64
}

// LastHostCPU implements platform.HostCPUContext.LastHostCPU.
func (c *platformContext) LastHostCPU() (cpu, node int32, ok bool) {
	v := c.hostCPU.Load()
	if v == sysmsg.HostCPUUnknown {
		return 0, 0, false
	}
	// Linux's getcpu vDSO encoding; see arch/x86/include/asm/segment.h.
	return int32(v & 0xfff), int32(v >> 12), true
}

// place confines the context's application thread to the host CPUs that
// ctx's task may run on, if it is a platform.HostCPUPlacer.
func (c *platformContext) place(ctx pkgcontext.Context) {
	placer, ok := ctx.(platform.HostCPUPlacer)
	if !ok {
		return
	}
	id, mask := placer.HostCPUPlacement()
	sc := c.sharedContext.Load()
	if id == sc.placementID {
		return
	}
	shared := sc.shared
	n := copy(shared.CPUMask[:], mask)
	clear(shared.CPUMask[n:])
	atomic.StoreUint32(&shared.PlacementID, id)
	sc.placementID = id
}

// PullFullState implements platform.Context.PullFullState.
func (c *platformContext) PullFullState(as platform.AddressSpace, ac *arch.Context64) error {
	if !c.needToPullFullState {
		return nil
	}
	s := as.(*subprocess)
	if err := s.PullFullState(c, ac); err != nil {
		return err
	}
	c.needToPullFullState = false
	return nil
}

// FullStateChanged implements platform.Context.FullStateChanged.
func (c *platformContext) FullStateChanged() {
	c.needRestoreFPState = true
	c.needToPullFullState = false
}

// StubSleeping implements platform.StubSleeper.StubSleeping.
func (c *platformContext) StubSleeping() bool {
	sc := c.sharedContext.Load()
	return sc != nil && atomic.LoadUint32(&sc.shared.StubSleeping) != 0
}

// Switch runs the provided platformContext in the given address space.
func (c *platformContext) Switch(ctx pkgcontext.Context, mm platform.MemoryManager, ac *arch.Context64, cpu int32) (*linux.SignalInfo, hostarch.AccessType, error) {
	as := mm.AddressSpace()
	s := as.(*subprocess)
	if s.dead.Load() {
		return nil, hostarch.NoAccess, errDeadSubprocessContext
	}
	if err := s.activateContext(c); err != nil {
		return nil, hostarch.NoAccess, err
	}
	name := "ttc-systrap"
	if named, ok := ctx.(interface{ Name() string }); ok {
		name = named.Name()
	}
	shared := c.sharedContext.Load().shared
	shared.ThreadName = [linux.TASK_COMM_LEN]byte{}
	copy(shared.ThreadName[:linux.TASK_COMM_LEN-1], name)
	c.place(ctx)
	guestGS := disableSyscallPatching
	if !guestGS {
		var err error
		guestGS, err = s.usertrap.GuestGSMode(ctx, mm)
		if err != nil {
			return nil, hostarch.NoAccess, &platform.ContextError{Err: fmt.Errorf("loading systrap GS mode: %w", err), Errno: unix.EFAULT}
		}
	}
	if guestGS {
		atomic.StoreUint32(&shared.GuestGS, 1)
	} else {
		atomic.StoreUint32(&shared.GuestGS, 0)
	}
	// A stub thread completes the context's private FUTEX_WAKEs that would
	// wake no one, answers its getcpu(2), sleeps its short sleeps, reads
	// its short getrandom(2)s, and yields for its sched_yield(2)s, unless
	// the task's system calls must all reach the Sentry. It answers its
	// CPUID with the answers the Sentry gave the tasks of the task's tag,
	// if those are the subprocess's.
	futexWake, getcpu, sleep, getrandom, schedYield, stubCPUID := uint32(0), uint32(0), uint32(0), uint32(0), uint32(0), uint32(0)
	var cpuidTag uint64
	if stubCompletesSyscalls {
		if sc, ok := ctx.(platform.StubSyscallContext); ok {
			ss := sc.StubSyscalls()
			if ss.FutexWake {
				futexWake = 1
			}
			getcpu = sysmsg.StubGetcpuOf(&ss)
			sleep = sysmsg.StubSleepOf(&ss)
			if ss.Getrandom {
				getrandom = 1
			}
			if ss.SchedYield {
				schedYield = 1
			}
			cpuidTag = ss.CPUIDTag
			if cpuidTag != 0 && cpuidTag == s.cpuidTag.Load() {
				stubCPUID = 1
			}
		}
	}
	if atomic.LoadUint32(&shared.StubFutexWake) != futexWake {
		atomic.StoreUint32(&shared.StubFutexWake, futexWake)
	}
	if atomic.LoadUint32(&shared.StubGetcpu) != getcpu {
		atomic.StoreUint32(&shared.StubGetcpu, getcpu)
	}
	if atomic.LoadUint32(&shared.StubSleep) != sleep {
		atomic.StoreUint32(&shared.StubSleep, sleep)
	}
	if atomic.LoadUint32(&shared.StubGetrandom) != getrandom {
		atomic.StoreUint32(&shared.StubGetrandom, getrandom)
	}
	if atomic.LoadUint32(&shared.StubSchedYield) != schedYield {
		atomic.StoreUint32(&shared.StubSchedYield, schedYield)
	}
	if atomic.LoadUint32(&shared.StubCPUID) != stubCPUID {
		atomic.StoreUint32(&shared.StubCPUID, stubCPUID)
	}
	// No stub thread sleeps for the context while the Sentry has it; one
	// whose stub process died while it slept left the mark behind.
	if atomic.LoadUint32(&shared.StubSleeping) != 0 {
		atomic.StoreUint32(&shared.StubSleeping, 0)
	}

restart:
	// A context that single-steps (TF) steps through the code that a syscall
	// patch replaced, not through the patch and its trap, the stub's code.
	// One at the cmp that its syscall returned to steps that cmp: neither
	// does the Sentry run it for the context (xorCmpRet), nor resume the
	// context at the trap's copy of it (goSyscallRet), after which the step
	// would stop past the next instruction.
	if !disableSyscallPatching && ac.SingleStep() {
		if err := s.usertrap.RetireForStep(ctx, ac); err != nil {
			ctx.Warningf("Retiring a syscall patch for a single step: %v", err)
		}
		c.xorCmpRet, c.goSyscallRet = 0, 0
	}
	isSyscall, needPatch, at, err := s.switchToApp(c, ac)
	if sc := c.sharedContext.Load(); sc != nil && sc.placementID != 0 {
		// Before CPUID emulation, which reports the CPU.
		c.hostCPU.Store(atomic.LoadUint32(&sc.shared.HostCPU))
	}
	if err != nil {
		return nil, hostarch.NoAccess, err
	}
	if needPatch {
		s.usertrap.PatchSyscall(ctx, ac, mm)
	}
	if !isSyscall && linux.Signal(c.signalInfo.Signo) == linux.SIGILL {
		err := s.usertrap.HandleFault(ctx, ac, mm)
		if err == usertrap.ErrFaultSyscall {
			isSyscall = true
		} else if err == usertrap.ErrFaultRestart {
			if platform.ResumeAfterExit(ctx) {
				goto restart
			}
			return nil, hostarch.NoAccess, platform.ErrContextInterrupt
		} else if err != nil {
			ctx.Warningf("usertrap.HandleFault failed: %v", err)
		}
	}

	if isSyscall {
		if !disableSyscallPatching {
			// A syscall from the usertrap of Go's syscalls returns into
			// the usertrap; it is reported where it returns natively.
			if ret, ok := s.usertrap.GoSyscallReturn(ctx, ac.IP()); ok {
				c.goSyscallRet, c.goSyscallTrapRet = uint64(ret), uint64(ac.IP())
				ac.SetIP(ret)
			}
		}
		return nil, hostarch.NoAccess, nil
	}

	si := c.signalInfo

	// An application that sets the trap flag itself (POPF) and at once runs
	// a patched syscall steps the patch's jmp, unseen by the retirement
	// above, and stops at the first instruction of its trap, the stub's
	// code: natively it would have run the code that the patch replaced and
	// stopped after that code's first instruction. That code is restored
	// and runs instead, and the stop in the trap goes unreported. A stop
	// that retirement leaves where it is, such as one in the trap of a
	// patch that a tracer's breakpoint keeps, is reported as before.
	if linux.Signal(si.Signo) == linux.SIGTRAP && si.Code == linux.TRAP_TRACE && !disableSyscallPatching && ac.SingleStep() {
		ip := ac.IP()
		if err := s.usertrap.RetireForStep(ctx, ac); err != nil {
			ctx.Warningf("Retiring a syscall patch after a single step: %v", err)
		} else if ac.IP() != ip {
			if platform.ResumeAfterExit(ctx) {
				goto restart
			}
			return nil, hostarch.NoAccess, platform.ErrContextInterrupt
		}
	}

	// Report a context stopped early in a syscall trap as stopped in the
	// code the trap replaced, except after a single step, which would then
	// make no progress.
	if linux.Signal(si.Signo) != linux.SIGTRAP {
		s.usertrap.UnwindTrap(ctx, ac)
	}

	// See if this can be handled as a CPUID exception. With CPUID faulting,
	// CPUID raises #GP, which the host reports as SIGSEGV from SI_KERNEL. A
	// page fault (SEGV_MAPERR, SEGV_ACCERR) is never one: reading its
	// instruction would cost each fault a copy that waits for the address
	// space's lock behind the faults of the process's other threads.
	if linux.Signal(si.Signo) == linux.SIGSEGV && si.Code == linux.SI_KERNEL && s.emulateCPUID(ctx, c, mm, ac, cpuidTag) {
		if platform.ResumeAfterExit(ctx) {
			goto restart
		}
		return nil, hostarch.NoAccess, platform.ErrContextInterrupt
	}

	// Handle as a signal.
	return &si, at, platform.ErrContextSignal
}

// Interrupt interrupts the running guest application associated with this platformContext.
func (c *platformContext) Interrupt() {
	c.interrupt.NotifyInterrupt()
}

// Preempt implements platform.Context.Preempt.
func (c *platformContext) Preempt() {}

// NotifyInterrupt implements interrupt.Receiver.NotifyInterrupt.
func (c *platformContext) NotifyInterrupt() {
	if sc := c.sharedContext.Load(); sc != nil {
		sc.NotifyInterrupt()
	}
}

// Release releases all platform resources used by the platformContext.
func (c *platformContext) Release() {
	if sc := c.sharedContext.Swap(nil); sc != nil {
		sc.release()
	}
}

// PrepareSleep implements platform.Context.PrepareSleep.
func (c *platformContext) PrepareSleep() {
	ctx := c.sharedContext.Load()
	if ctx == nil {
		return
	}
	if !ctx.sleeping {
		ctx.sleeping = true
		ctx.subprocess.decAwakeContexts()
	}
}

// PrepareUninterruptibleSleep implements
// platform.Context.PrepareUninterruptibleSleep.
func (*platformContext) PrepareUninterruptibleSleep() {}

// PrepareStop implements platform.Context.PrepareStop.
func (c *platformContext) PrepareStop() {
	c.PrepareSleep()
}

// PrepareExecve implements platform.Context.PrepareExecve.
func (*platformContext) PrepareExecve() {}

// PrepareExit implements platform.Context.PrepareExit.
func (*platformContext) PrepareExit() {}

// Systrap represents a collection of seccomp subprocesses.
type Systrap struct {
	platform.NoCPUPreemptionDetection
	platform.UseHostGlobalMemoryBarrier
	platform.NoCPUNumbers

	// memoryFile is used to create a stub sysmsg stack which is shared with
	// the Sentry. Since memoryFile is platform-private, it is never restored,
	// so it is safe to call memoryFile.FD() rather than memoryFile.DataFD().
	memoryFile *pgalloc.MemoryFile
}

// MinUserAddress implements platform.MinUserAddress.
func (*Systrap) MinUserAddress() hostarch.Addr {
	return platform.SystemMMapMinAddr()
}

// New returns a new seccomp-based implementation of the platform interface.
func New(opts platform.Options) (*Systrap, error) {
	mbCh := hostmm.Probe(false)
	if !disableSyscallPatching {
		disableSyscallPatching = opts.DisableSyscallPatching
	}

	if maxSysmsgThreads == 0 {
		// CPUID information has been initialized at this point.
		archState.Init()
		// Base GOMAXPROCS has been set at this point.
		maxSysmsgThreads = gomaxprocs.Base()
		// Stub thread IDs have a bit of contextQueue.sleepers each.
		maxStubThreads = min(2*maxSysmsgThreads, maxStubSleepers-1)
		// Account for syscall thread.
		maxChildThreads = maxStubThreads + 1
		initHostMappingBudget()
		fdbudget.AddShrinker(globalPool.shrink)
	}

	mf, err := createMemoryFile()
	if err != nil {
		return nil, err
	}
	opts.StartupTimer.Reached("systrap memory file created")

	var stubErr error
	stubInitialized.Do(func() {
		// Configure address space parameters for the current host's
		// VA width. Must be called before any Context64 is created.
		configureSystrapAddressSpace()
		// Don't use sentry and stub fast paths if here is just one cpu,
		// or if the fast path has been explicitly disabled.
		neverEnableFastPath = opts.DisableFastPath || min(runtime.NumCPU(), gomaxprocs.Base()) == 1
		selfPollCPUs = uint32(min(runtime.NumCPU(), gomaxprocs.Base()))
		if opts.CPULimit > 0 {
			selfPollCPUs = min(selfPollCPUs, uint32(opts.CPULimit))
		}
		initDispatchers(selfPollCPUs)

		// Convert the spin/deep-sleep timeouts into cputicks() units for
		// the current architecture. Must happen before stubInit(), which
		// copies deepSleepTimeout into the stub.
		initSleepTimeouts()

		// Initialize the stub.
		stubInit()
		opts.StartupTimer.Reached("systrap stub initialized")

		// Create the source process for the global pool. This must be
		// done before initializing any other processes.
		source, err := newSubprocess(createStub, mf, false)
		if err != nil {
			stubErr = fmt.Errorf("initialize systrap: %w", err)
			return
		}
		opts.StartupTimer.Reached("systrap source process created")
		// The source subprocess is never released explicitly by a MM.
		source.DecRef(nil)

		globalPool.source = source

		initSysmsgThreadPriority()

		initSeccompNotify()

		deaths.watch()
	})
	if stubErr != nil {
		mf.Destroy()
		return nil, stubErr
	}

	if !neverEnableFastPath {
		latencyMonitoring.Do(func() {
			go controlFastPath()
		})
	}

	opts.StartupTimer.Reached("waiting for membarrier")
	memBarrier := <-mbCh
	opts.StartupTimer.Reached("host membarrier probed")
	return &Systrap{
		UseHostGlobalMemoryBarrier: platform.UseHostGlobalMemoryBarrier{MemBarrier: memBarrier},
		memoryFile:                 mf,
	}, nil
}

// SupportsAddressSpaceIO implements platform.Platform.SupportsAddressSpaceIO.
func (*Systrap) SupportsAddressSpaceIO() bool {
	return false
}

// MapUnit implements platform.Platform.MapUnit.
func (*Systrap) MapUnit() uint64 {
	// The host kernel manages page tables and arbitrary-sized mappings
	// have effectively the same cost.
	return 0
}

// MaxUserAddress returns the first address that may not be used by user
// applications.
func (*Systrap) MaxUserAddress() hostarch.Addr {
	return hostarch.Addr(maxStubUserAddress)
}

// stubHostBytes is what a stub process holds of the host's memory, at least:
// more than its page tables, the kernel stacks of its two threads and its
// other kernel objects, 155 KiB, by which the Sentry's cgroup grew for each
// of a thousand processes that an application made.
const stubHostBytes = 256 << 10

// AddressSpaceHostBytes implements
// platform.AddressSpaceHostMemory.AddressSpaceHostBytes.
func (*Systrap) AddressSpaceHostBytes() uint64 {
	return stubHostBytes
}

// ReleaseCaches implements platform.CacheReleaser.ReleaseCaches: it destroys
// the subprocesses that the pool keeps for reuse.
func (*Systrap) ReleaseCaches() bool {
	return globalPool.release() > 0
}

// NewAddressSpace returns a new subprocess.
func (p *Systrap) NewAddressSpace() (platform.AddressSpace, error) {
	s, err := newSubprocess(globalPool.source.createStub, p.memoryFile, true)
	if err != nil {
		return nil, err
	}
	deaths.add(s)
	return s, nil
}

// NewContext returns an interruptible platformContext.
func (*Systrap) NewContext(ctx pkgcontext.Context) platform.Context {
	c := &platformContext{
		needRestoreFPState:  true,
		needToPullFullState: false,
	}
	c.hostCPU.Store(sysmsg.HostCPUUnknown)
	c.interrupt.Dst = c
	return c
}

// ConcurrencyCount implements platform.Platform.ConcurrencyCount.
func (*Systrap) ConcurrencyCount() int {
	return maxSysmsgThreads
}

type constructor struct{}

func (*constructor) New(opts platform.Options) (platform.Platform, error) {
	return New(opts)
}

func init() {
	platform.Register("systrap", &constructor{})
}

func createMemoryFile() (*pgalloc.MemoryFile, error) {
	const memfileName = "systrap-memory"
	fd, err := memutil.CreateMemFD(memfileName, 0)
	if err != nil {
		return nil, fmt.Errorf("error creating memfd: %v", err)
	}
	memfile := os.NewFile(uintptr(fd), memfileName)
	mf, err := pgalloc.NewMemoryFile(memfile, pgalloc.MemoryFileOpts{})
	if err != nil {
		memfile.Close()
		return nil, fmt.Errorf("error creating pgalloc.MemoryFile: %v", err)
	}
	return mf, nil
}

func corruptedSharedMemoryErr(additional string) *platform.ContextError {
	return &platform.ContextError{
		Err:   fmt.Errorf("systrap corrupted memory: %s", additional),
		Errno: unix.EPERM,
	}
}
