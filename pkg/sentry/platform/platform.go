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

// Package platform provides a Platform abstraction.
//
// See Platform for more information.
package platform

import (
	"fmt"
	"sort"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/atomicbitops"
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/cpuid"
	"gvisor.dev/gvisor/pkg/fd"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/pinring"
	"gvisor.dev/gvisor/pkg/seccomp"
	"gvisor.dev/gvisor/pkg/seccomp/precompiledseccomp"
	"gvisor.dev/gvisor/pkg/sentry/arch"
	"gvisor.dev/gvisor/pkg/sentry/hostmm"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/timing"
	"gvisor.dev/gvisor/pkg/usermem"
)

// Platform provides abstractions for execution contexts (Context,
// AddressSpace).
type Platform interface {
	// SupportsAddressSpaceIO returns true if AddressSpaces returned by this
	// Platform support AddressSpaceIO methods.
	//
	// The value returned by SupportsAddressSpaceIO is guaranteed to remain
	// unchanged over the lifetime of the Platform.
	SupportsAddressSpaceIO() bool

	// DetectsCPUPreemption returns true if Contexts returned by the Platform
	// can reliably return ErrContextCPUPreempted.
	DetectsCPUPreemption() bool

	// HaveGlobalMemoryBarrier returns true if the GlobalMemoryBarrier method
	// is supported.
	HaveGlobalMemoryBarrier() bool

	// MapUnit returns the alignment used for optional mappings into this
	// platform's AddressSpaces. Higher values indicate lower per-page costs
	// for AddressSpace.MapFile. As a special case, a MapUnit of 0 indicates
	// that the cost of AddressSpace.MapFile is effectively independent of the
	// number of pages mapped. If MapUnit is non-zero, it must be a power-of-2
	// multiple of hostarch.PageSize.
	MapUnit() uint64

	// MinUserAddress returns the minimum mappable address on this
	// platform.
	MinUserAddress() hostarch.Addr

	// MaxUserAddress returns the maximum mappable address on this
	// platform.
	MaxUserAddress() hostarch.Addr

	// NewAddressSpace returns a new memory context for this platform.
	NewAddressSpace() (AddressSpace, error)

	// NewContext returns a new execution context.
	NewContext(context.Context) Context

	// PreemptAllCPUs causes all concurrent calls to Context.Switch() on the given CPU, as well
	// as the first following call to Context.Switch() for each Context, to
	// return ErrContextCPUPreempted.
	//
	// Precondition(s): cpu must be in the range [0, NumCPUs()).
	//
	// PreemptCPU is only supported if DetectsCPUPremption() && HasCPUNumbers() == true.
	// Platforms for which this does not hold may panic if PreemptCPU is
	// called.
	PreemptCPU(cpu int32) error

	// PreemptAllCPUs causes all concurrent calls to Context.Switch(), as well
	// as the first following call to Context.Switch() for each Context, to
	// return ErrContextCPUPreempted.
	//
	// PreemptAllCPUs is only supported if DetectsCPUPremption() == true.
	// Platforms for which this does not hold may panic if PreemptAllCPUs is
	// called.
	PreemptAllCPUs() error

	// GlobalMemoryBarrier blocks until all threads running application code
	// (via Context.Switch) and all task goroutines "have passed through a
	// state where all memory accesses to user-space addresses match program
	// order between entry to and return from [GlobalMemoryBarrier]", as for
	// membarrier(2).
	//
	// Preconditions: HaveGlobalMemoryBarrier() == true.
	GlobalMemoryBarrier() error

	// SeccompInfo returns seccomp-related information about this platform.
	SeccompInfo() SeccompInfo

	// ConcurrencyCount returns the maximum number of contexts that can run
	// in parallel. Concurrent calls to Context.Switch() beyond
	// ConcurrencyCount() may block until previous calls have returned.
	ConcurrencyCount() int

	// HasCPUNumbers returns true if the platform assigns CPU numbers to contexts.
	HasCPUNumbers() bool

	// NumCPUs returns the number of CPUs on the platform.
	NumCPUs() int
}

// RestoreReuser is implemented by platforms whose disposable execution cache
// can be reused when replacing a bootstrap Kernel with a restored Kernel.
// This is required by process-scoped hypervisors that permit only one active
// VM. The caller releases every AddressSpace owned by the bootstrap Kernel
// before calling PrepareRestore; MemoryFile backings for the restored Kernel
// may already exist.
type RestoreReuser interface {
	Platform
	PrepareRestore() error
}

// MemoryUsage reports VM-platform allocation geometry without exposing a
// concrete hypervisor or allocator implementation to Sentry control paths.
type MemoryUsage struct {
	LogicalBytes      uint64
	HostResidentBytes uint64
	IPABytesConsumed  uint64
	LogicalLimitBytes uint64
	VMEpoch           uint64
}

// MemoryAccounting is optionally implemented by platforms whose host
// residency differs from Linux's logical page accounting.
type MemoryAccounting interface {
	PlatformMemoryUsage() MemoryUsage
}

// MemoryLimiter is optionally implemented by platforms that enforce guest
// memory limits independently of host cgroups.
type MemoryLimiter interface {
	SetMemoryLimit(uint64) error
}

// AddressSpaceHostMemory is optionally implemented by platforms whose
// AddressSpaces hold memory of the host's outside the Sentry, as systrap's
// stub processes do, which Linux charges to the Sentry's memory cgroup as it
// makes them.
type AddressSpaceHostMemory interface {
	// AddressSpaceHostBytes returns at least how many bytes of the host's
	// memory a new AddressSpace holds.
	AddressSpaceHostBytes() uint64
}

// CacheReleaser is optionally implemented by platforms that keep memory for
// reuse, as systrap keeps the stub processes of released AddressSpaces, which
// a family over its memory limit has them release before it kills a process.
type CacheReleaser interface {
	// ReleaseCaches releases what the platform keeps for reuse, and returns
	// true if it kept anything.
	ReleaseCaches() bool
}

// MemoryCompaction reports the physical effect of one platform memory
// compaction. Logical pages and their contents remain unchanged.
type MemoryCompaction struct {
	FramesMoved   uint64
	SlabsReleased uint64
	BytesCopied   uint64
}

// MemoryCompactor is optionally implemented by platforms with relocatable
// physical memory. The caller must first stop every Kernel sharing the
// platform and discard their cached internal PMA mappings.
type MemoryCompactor interface {
	CompactMemory(context.Context) (MemoryCompaction, error)
}

// GuestGSBaseSupport is implemented by platforms that can preserve an
// application-selected x86 GS base across context switches. It is optional so
// architecture-independent platform implementations and test fakes do not
// need to claim support for an x86-specific facility.
type GuestGSBaseSupport interface {
	SupportsGuestGSBase() bool
}

// GuestGSBasePreparer is implemented by platforms that must perform a
// one-time transition before an application thread may select its GS base.
// For example, systrap must retire syscall trampolines that use GS as private
// thread-local storage.
type GuestGSBasePreparer interface {
	PrepareGuestGSBase(ctx context.Context, mm MemoryManager) error
}

// FeatureSetSanitizer is implemented by platforms that must conceal CPU
// features which cannot be used safely with their execution fast path.
type FeatureSetSanitizer interface {
	SanitizeFeatureSet(cpuid.FeatureSet) cpuid.FeatureSet
}

// SupportsGuestGSBase reports whether p can safely preserve an
// application-selected x86 GS base.
func SupportsGuestGSBase(p Platform) bool {
	s, ok := p.(GuestGSBaseSupport)
	return ok && s.SupportsGuestGSBase()
}

// PrepareGuestGSBase prepares p and mm for an application-selected x86 GS
// base. Platforms that advertise GS support and require no transition need
// not implement GuestGSBasePreparer.
func PrepareGuestGSBase(ctx context.Context, p Platform, mm MemoryManager) error {
	if prep, ok := p.(GuestGSBasePreparer); ok {
		return prep.PrepareGuestGSBase(ctx, mm)
	}
	return nil
}

// SanitizeFeatureSet applies p's platform-specific feature restrictions.
func SanitizeFeatureSet(p Platform, fs cpuid.FeatureSet) cpuid.FeatureSet {
	if sanitizer, ok := p.(FeatureSetSanitizer); ok {
		return sanitizer.SanitizeFeatureSet(fs)
	}
	return fs
}

// SyscallPatchRunner is implemented by platforms that patch an application's
// syscall instructions into jumps to trampolines of their own, as systrap
// does unless its patching is disabled.
type SyscallPatchRunner interface {
	// RunsSyscallPatches returns whether the platform runs code patched so.
	RunsSyscallPatches() bool
}

// SyscallPatchRetirer restores the syscall instructions that a
// SyscallPatchRunner patched in mm, and moves each of threads, the registers
// of the threads that use mm, that stopped in a trampoline to where the
// original code would have stopped.
type SyscallPatchRetirer func(ctx context.Context, mm MemoryManager, threads []*arch.Context64) error

// syscallPatchRetirer is the function that RegisterSyscallPatchRetirer
// registered.
var syscallPatchRetirer SyscallPatchRetirer

// RegisterSyscallPatchRetirer registers f. The package that patches syscall
// instructions registers it when it is initialized.
func RegisterSyscallPatchRetirer(f SyscallPatchRetirer) {
	syscallPatchRetirer = f
}

// RetireForeignSyscallPatches restores the syscall instructions patched in mm,
// and moves threads out of the trampolines, unless p runs code patched so. An
// address space that ran on a platform that patched them may be restored on
// another, such as a branch saved on systrap and restored on KVM, where a
// patched syscall would jump to a trampoline that only systrap can run.
func RetireForeignSyscallPatches(ctx context.Context, p Platform, mm MemoryManager, threads []*arch.Context64) error {
	if runner, ok := p.(SyscallPatchRunner); ok && runner.RunsSyscallPatches() {
		return nil
	}
	if syscallPatchRetirer == nil {
		return nil
	}
	return syscallPatchRetirer(ctx, mm, threads)
}

// RemoteCodeIO is what another process's reads and writes of an address
// space's code (usermem.IOOpts.Remote, where executable mappings are) go
// through, so that they see and change the application's code as the
// application has it, not as a SyscallPatchRunner patched it: a patch is a
// jump to a trampoline that stands in for the instructions it replaced. A
// debugger that read a patch would disassemble the jump, and a breakpoint it
// wrote into one, on the syscall instruction, say, would corrupt the jump.
type RemoteCodeIO interface {
	// CopyIn returns what read, which reads mm's memory at addr into b,
	// returns, after replacing, in what it read, the bytes of each patch
	// with the code that the patch replaced.
	CopyIn(ctx context.Context, mm MemoryManager, addr hostarch.Addr, b []byte, read func() (int, error)) (int, error)

	// CopyOut restores the code that each patch that b overlaps at addr
	// replaced, then returns what write, which writes b to mm's memory at
	// addr, returns.
	CopyOut(ctx context.Context, mm MemoryManager, addr hostarch.Addr, b []byte, write func() (int, error)) (int, error)
}

// remoteCodeIO is the RemoteCodeIO that RegisterRemoteCodeIO registered.
var remoteCodeIO RemoteCodeIO

// RegisterRemoteCodeIO registers r. The package that patches syscall
// instructions registers it when it is initialized.
func RegisterRemoteCodeIO(r RemoteCodeIO) {
	remoteCodeIO = r
}

// RemoteCopyIn is the registered RemoteCodeIO's CopyIn, or read if none is
// registered.
func RemoteCopyIn(ctx context.Context, mm MemoryManager, addr hostarch.Addr, b []byte, read func() (int, error)) (int, error) {
	if remoteCodeIO == nil {
		return read()
	}
	return remoteCodeIO.CopyIn(ctx, mm, addr, b, read)
}

// RemoteCopyOut is the registered RemoteCodeIO's CopyOut, or write if none
// is registered.
func RemoteCopyOut(ctx context.Context, mm MemoryManager, addr hostarch.Addr, b []byte, write func() (int, error)) (int, error) {
	if remoteCodeIO == nil {
		return write()
	}
	return remoteCodeIO.CopyOut(ctx, mm, addr, b, write)
}

// TSCAdjustablePlatform is an optional interface that may be implemented by a
// Platform that applies an offset to the guest TSC.
type TSCAdjustablePlatform interface {
	// TSCOffset returns the offset the platform applies to the guest TSC,
	// as a two's-complement value in host TSC cycles.
	TSCOffset() uint64

	// TSCFrequency returns the frequency in Hz at which the host TSC
	// advances, and whether the platform was able to determine it.
	TSCFrequency() (uint64, bool)
}

// NoCPUPreemptionDetection implements Platform.DetectsCPUPreemption and
// dependent methods for Platforms that do not support this feature.
type NoCPUPreemptionDetection struct{}

// DetectsCPUPreemption implements Platform.DetectsCPUPreemption.
func (NoCPUPreemptionDetection) DetectsCPUPreemption() bool {
	return false
}

// PreemptAllCPUs implements Platform.PreemptAllCPUs.
func (NoCPUPreemptionDetection) PreemptAllCPUs() error {
	panic("This platform does not support CPU preemption detection")
}

// NoCPUNumbers implements Platform.HasCPUNumbers for platforms that do
// not support it.
type NoCPUNumbers struct{}

// HasCPUNumbers implements Platform.HasCPUNumbers.
func (NoCPUNumbers) HasCPUNumbers() bool {
	return false
}

// NumCPUs implements Platform.NumCPUs.
func (NoCPUNumbers) NumCPUs() int {
	panic("platform does not support CPU numbers")
}

// PreemptCPU implements Platform.PreemptCPU.
func (NoCPUNumbers) PreemptCPU(int32) error {
	panic("platform does not support preempting a specific CPU")
}

// UseHostGlobalMemoryBarrier implements Platform.HaveGlobalMemoryBarrier and
// Platform.GlobalMemoryBarrier by invoking the host global memory barrier.
// Platforms must populate `MemBarrier` from `<-hostmm.Probe(false)`.
type UseHostGlobalMemoryBarrier struct {
	MemBarrier hostmm.HostMemBarrier
}

// HaveGlobalMemoryBarrier implements Platform.HaveGlobalMemoryBarrier.
func (u UseHostGlobalMemoryBarrier) HaveGlobalMemoryBarrier() bool {
	return u.MemBarrier.HaveGlobalMemoryBarrier()
}

// GlobalMemoryBarrier implements Platform.GlobalMemoryBarrier.
func (u UseHostGlobalMemoryBarrier) GlobalMemoryBarrier() error {
	return u.MemBarrier.GlobalMemoryBarrier()
}

// UseHostProcessMemoryBarrier implements Platform.HaveGlobalMemoryBarrier and
// Platform.GlobalMemoryBarrier by preferring a process-local (private-expedited)
// memory barrier, falling back to host global otherwise.
// This is faster than UseHostGlobalMemoryBarrier, but only appropriate for
// platforms for which application code executes while using the
// sentry's mm_struct.
// Platforms must populate `MemBarrier` from `<-hostmm.Probe(true)`.
type UseHostProcessMemoryBarrier struct {
	MemBarrier hostmm.HostMemBarrier
}

// HaveGlobalMemoryBarrier implements Platform.HaveGlobalMemoryBarrier.
func (u UseHostProcessMemoryBarrier) HaveGlobalMemoryBarrier() bool {
	return u.MemBarrier.HaveProcessMemoryBarrier() || u.MemBarrier.HaveGlobalMemoryBarrier()
}

// GlobalMemoryBarrier implements Platform.GlobalMemoryBarrier.
func (u UseHostProcessMemoryBarrier) GlobalMemoryBarrier() error {
	if u.MemBarrier.HaveProcessMemoryBarrier() {
		return u.MemBarrier.ProcessMemoryBarrier()
	}
	return u.MemBarrier.GlobalMemoryBarrier()
}

// MappingPressure is implemented by AddressSpaces that map with host mappings
// of their own, of which the host lets a process have only so many.
type MappingPressure interface {
	// MappingPressure returns whether the address space has used much of
	// its share of host mappings, so that mm should rather spend memory on
	// fewer of them.
	MappingPressure() bool
}

// MappedRange is implemented by AddressSpaces that know which of their
// addresses they map.
type MappedRange interface {
	// MappedRange returns the smallest range that contains every address in
	// ar that the address space may map, which is empty if it maps none.
	MappedRange(ar hostarch.AddrRange) hostarch.AddrRange
}

// MemoryManager represents an abstraction above the platform address space
// which manages memory mappings and their contents.
type MemoryManager interface {
	//usermem.IO provides access to the contents of a virtual memory space.
	usermem.IO
	// MMap establishes a memory mapping.
	MMap(ctx context.Context, opts memmap.MMapOpts) (hostarch.Addr, error)
	// AddressSpace returns the AddressSpace bound to mm.
	AddressSpace() AddressSpace
	// FindVMAByName finds a vma with the specified name.
	FindVMAByName(ar hostarch.AddrRange, hint string) (hostarch.Addr, uint64, error)
}

// Context represents the execution context for a single thread.
type Context interface {
	// Switch resumes execution of the thread specified by the arch.Context64
	// in the provided address space. This call will block while the thread
	// is executing.
	//
	// If cpu is non-negative, and it is not the number of the CPU that the
	// thread executes on, Context should return ErrContextCPUPreempted. cpu
	// can only be non-negative if Platform.DetectsCPUPreemption() is true;
	// Contexts from Platforms for which this does not hold may ignore cpu, or
	// panic if cpu is non-negative.
	//
	// Switch may return one of the following special errors:
	//
	//	- nil: The Context invoked a system call.
	//
	//	- ErrContextSignal: The Context was interrupted by a signal. The
	//		returned *linux.SignalInfo contains information about the signal. If
	//		linux.SignalInfo.Signo == SIGSEGV, the returned hostarch.AccessType
	//		contains the access type of the triggering fault. The caller owns
	//		the returned SignalInfo.
	//
	//	- ErrContextInterrupt: The Context was interrupted by a call to
	//		Interrupt(). Switch() may return ErrContextInterrupt spuriously. In
	//		particular, most implementations of Interrupt() will cause the first
	//		following call to Switch() to return ErrContextInterrupt if there is no
	//		concurrent call to Switch().
	//
	//	- ErrContextCPUPreempted: See the definition of that error for details.
	Switch(ctx context.Context, mm MemoryManager, ac *arch.Context64, cpu int32) (*linux.SignalInfo, hostarch.AccessType, error)

	// PullFullState() pulls a full state of the application thread.
	//
	// A platform can support lazy loading/restoring of a thread state
	// which includes registers and a floating point state.
	//
	// For example, when the Sentry handles a system call, it may have only
	// syscall arguments without other registers and a floating point
	// state. And in this case, if the Sentry will need to construct a
	// signal frame to call a signal handler, it will need to call
	// PullFullState() to load all registers and FPU state.
	//
	// Preconditions: The caller must be running on the task goroutine.
	PullFullState(as AddressSpace, ac *arch.Context64) error

	// FullStateChanged() indicates that a thread state has been changed by
	// the Sentry. This happens in case of the rt_sigreturn, execve, etc.
	//
	// First, it indicates that the Sentry has the full state of the thread
	// and PullFullState() has to do nothing if it is called after
	// FullStateChanged().
	//
	// Second, it forces restoring the full state of the application
	// thread. A platform can support lazy loading/restoring of a thread
	// state. This means that if the Sentry has not changed a thread state,
	// the platform may not restore it.
	//
	// Preconditions: The caller must be running on the task goroutine.
	FullStateChanged()

	// Interrupt interrupts a concurrent call to Switch(), causing it to return
	// ErrContextInterrupt.
	Interrupt()

	// Preempt interrupts a concurrent call to Switch().
	// If Platform.ConcurrencyCount() == math.MaxInt, or if the context is not
	// running application code (e.g. it is blocked waiting for the number of
	// running contexts to drop below Platform.ConcurrencyCount(), Preempt may
	// have no effect.
	Preempt()

	// Release() releases any resources associated with this context.
	Release()

	// PrepareSleep() is called when the thread switches to the
	// interruptible sleep state.
	PrepareSleep()

	// PrepareUninterruptibleSleep is called when the thread switches to the
	// uninterruptible sleep state.
	PrepareUninterruptibleSleep()

	// PrepareStop is called when the thread enters a kernel.TaskStop.
	PrepareStop()

	// PrepareExecve is called when the thread invokes execve(), immediately
	// before switching MMs.
	PrepareExecve()

	// PrepareExit is called when the thread exits, immediately before
	// releasing its MM.
	PrepareExit()

	// LastCPUNumber returns the last CPU number that this context was running on.
	// If the context never ran on a CPU, it may return any valid CPU number, as long as the first
	// call to Switch will detect that the CPU number is incorrect and return ErrContextCPUPreempted.
	LastCPUNumber() int32
}

// LastCPUNumber implements Context.LastCPUNumber.
func (NoCPUNumbers) LastCPUNumber() int32 {
	panic("context does not support last CPU number")
}

// HostCPUPlacer is implemented by the context.Context that Context.Switch is
// given for a task whose application thread must run on certain host CPUs.
type HostCPUPlacer interface {
	// HostCPUPlacement returns, as a Linux CPU mask, the host CPUs where the
	// task's application thread may run, and an ID that is the same for
	// every equal mask; ID 0 is no placement, and the mask is then nil.
	HostCPUPlacement() (id uint32, mask []uint64)
}

// HostCPUContext is implemented by a Context that confines its application
// thread to the host CPUs HostCPUPlacer asks for, and knows where it ran.
type HostCPUContext interface {
	// LastHostCPU returns the host CPU, and its memory node, that last ran
	// the context's application thread, as Linux's getcpu(2) reports them;
	// or ok false if none has since the context was placed.
	LastHostCPU() (cpu, node int32, ok bool)
}

// StubSyscalls are the system calls that a task's application thread may
// complete without the Sentry, on a platform whose threads can (see
// StubSyscallContext).
type StubSyscalls struct {
	// FutexWake is true if the thread may complete a private FUTEX_WAKE that
	// would wake no one, as a FutexWaiterBitsAddressSpace's threads can.
	FutexWake bool

	// Getcpu is true if the thread may answer getcpu(2) as the Sentry would:
	// with CPU and Node; or, if HostCPU, with the host CPU it runs on and
	// that CPU's memory node, if the CPU is below CPUs.
	Getcpu    bool
	CPU, Node int32
	HostCPU   bool
	CPUs      int32

	// Nanosleep and ClockNanosleep are true if the thread may complete
	// nanosleep(2), and clock_nanosleep(2) of a relative time on
	// CLOCK_REALTIME, CLOCK_MONOTONIC or CLOCK_BOOTTIME, of up to a few
	// milliseconds, by sleeping itself: the Sentry's sleeps end a
	// millisecond late or more, at the resolution of its host waits (see
	// StubSleeper).
	Nanosleep      bool
	ClockNanosleep bool

	// Getrandom is true if the thread may complete a short getrandom(2) by
	// reading the host's urandom pool, as the Sentry's does whatever the
	// flags, which it only checks.
	Getrandom bool

	// SchedYield is true if the thread may complete sched_yield(2) by
	// yielding its host CPU: the host then runs another thread that waits
	// for that CPU, as it would for the application natively, where the
	// Sentry's only lets other goroutines run.
	SchedYield bool

	// CPUIDTag, unless zero, is the tag of the task's answers to CPUID (see
	// cpuid.FeatureSet.StubTag): the thread may answer a CPUID that faults
	// itself, with what the Sentry answered a task of the same tag, where
	// cpuid.FeatureSet.StubShareable allows.
	CPUIDTag uint64
}

// StubSleeper is implemented by a Context whose application thread may sleep
// in a system call that it completes without the Sentry (see
// StubSyscalls.Nanosleep). It sleeps for at most a few milliseconds, during
// which the Context's interrupts wait.
type StubSleeper interface {
	// StubSleeping returns true if the application thread sleeps so now: its
	// task sleeps, rather than runs application code.
	StubSleeping() bool
}

// StubSyscallContext is implemented by the context.Context that
// Context.Switch is given for a task.
type StubSyscallContext interface {
	// StubSyscalls returns the system calls that the task's application
	// thread may complete without the Sentry: none that seccomp filters, a
	// tracer, or the tracing of system calls must see.
	StubSyscalls() StubSyscalls
}

// FutexWaiterBitsAddressSpace is implemented by an AddressSpace whose
// application threads read, for the private futexes of its futex.Manager, a
// bit per bucket that is set while a thread waits in the bucket (see
// futex.WaiterBits). A thread whose task's StubSyscalls allow it completes a
// private FUTEX_WAKE itself when it finds the bit clear.
type FutexWaiterBitsAddressSpace interface {
	// FutexWaiterBits returns the bits.
	FutexWaiterBits() *[32]atomicbitops.Uint32
}

// ContextError is one of the possible errors returned by Context.Switch().
type ContextError struct {
	// Err is the underlying error.
	Err error
	// Errno is an approximation of what type of error this is supposed to
	// be as defined by the linux errnos.
	Errno unix.Errno
}

func (e *ContextError) Error() string {
	return e.Err.Error()
}

var (
	// ErrContextSignal is returned by Context.Switch() to indicate that the
	// Context was interrupted by a signal.
	ErrContextSignal = fmt.Errorf("interrupted by signal")

	// ErrContextInterrupt is returned by Context.Switch() to indicate that the
	// Context was interrupted by a call to Context.Interrupt().
	ErrContextInterrupt = fmt.Errorf("interrupted by platform.Context.Interrupt()")

	// ErrContextCPUPreempted is returned by Context.Switch() to indicate that
	// one of the following occurred:
	//
	//	- The CPU executing the Context is not the CPU passed to
	//		Context.Switch().
	//
	//	- The CPU executing the Context may have executed another Context since
	//		the last time it executed this one; or the CPU has previously executed
	//		another Context, and has never executed this one.
	//
	//	- Platform.PreemptAllCPUs() was called since the last return from
	//		Context.Switch().
	ErrContextCPUPreempted = fmt.Errorf("interrupted by CPU preemption")
)

// ResumeAfterExit reports whether a Context.Switch that handled an exit of the
// application itself, as by emulating the CPUID instruction that faulted, may
// run the application again without returning: not once ctx, the task whose
// application it runs, has been interrupted. An Interrupt that comes as the
// application exits finds it no longer running, and takes the exit for the
// one it asks for; the task alone knows of it then, and running the
// application again would leave it unseen until the application's next system
// call or fault, forever for a loop of CPUID instructions, whose task then
// neither handles the signal it was sent nor stops for a checkpoint. A
// Context.Switch that may not resume returns ErrContextInterrupt.
func ResumeAfterExit(ctx context.Context) bool {
	return !ctx.Interrupted()
}

// SignalInterrupt is a signal reserved for use by implementations of
// Context.Interrupt(). The sentry guarantees that it will ignore delivery of
// this signal both to Contexts and to the sentry itself, under the assumption
// that they originate from races with Context.Interrupt().
//
// NOTE(b/23420492): The Go runtime only guarantees that a small subset
// of signals will be always be unblocked on all threads, one of which
// is SIGCHLD.
const SignalInterrupt = linux.SIGCHLD

// AddressSpace represents a virtual address space in which a Context can
// execute.
type AddressSpace interface {
	// MapFile creates a shared mapping of offsets fr from f at address addr.
	// Any existing overlapping mappings are silently replaced.
	//
	// If precommit is true, the platform should eagerly commit resources (e.g.
	// physical memory) to the mapping. The precommit flag is advisory and
	// implementations may choose to ignore it.
	//
	// Preconditions:
	//	* addr and fr must be page-aligned.
	//	* fr.Length() > 0.
	//	* at.Any() == true.
	//	* At least one reference must be held on all pages in fr, and must
	//		continue to be held as long as pages are mapped.
	MapFile(addr hostarch.Addr, f memmap.File, fr memmap.FileRange, at hostarch.AccessType, precommit bool) error

	// Unmap unmaps the given range.
	//
	// Preconditions:
	//	* addr is page-aligned.
	//	* length > 0.
	Unmap(addr hostarch.Addr, length uint64)

	// Release releases this address space. After releasing, a new AddressSpace
	// must be acquired via platform.NewAddressSpace().
	Release()

	// PreFork() is called before creating a copy of AddressSpace. This
	// guarantees that this address space will be in a consistent state.
	PreFork()

	// PostFork() is called after creating a copy of AddressSpace.
	PostFork()

	// AddressSpaceIO methods are supported iff the associated platform's
	// Platform.SupportsAddressSpaceIO() == true. AddressSpaces for which this
	// does not hold may panic if AddressSpaceIO methods are invoked.
	AddressSpaceIO
}

// AddressSpaceCoherence is optionally implemented by AddressSpaces whose
// guest-visible data plane is not automatically coherent with every
// memmap.File. Linux platforms do not need to implement it.
//
// SyncRange makes guest writes in [addr, addr+length) visible to the backing
// memmap.Files before their MappingIdentity.Msync methods run. Implementations
// retain asynchronous writeback failures until a synchronous call can report
// them.
type AddressSpaceCoherence interface {
	SyncRange(ctx context.Context, addr hostarch.Addr, length uint64) error
}

// FileCoherence is optionally implemented by Platforms whose address spaces
// map copies of host-backed memmap.Files' pages, not the pages themselves, as
// the VM platforms' staging does: a file's own reads and writes of its host
// file then meet the copies through it. Linux platforms do not need to
// implement it.
type FileCoherence interface {
	// FlushFile makes guest writes to the copies of file's pages in fr
	// visible to its host file, as a read of fr from the host file needs.
	FlushFile(file memmap.File, fr memmap.FileRange) error

	// UpdateFile writes data, just written to file's host file at offset,
	// into the copies of its pages that address spaces map.
	UpdateFile(file memmap.File, offset uint64, data []byte) error
}

// CheckpointCoherence is optionally implemented by Platforms that must flush
// execution caches or staged writable mappings before portable memory and
// filesystem state is captured. Linux platforms do not need to implement it.
type CheckpointCoherence interface {
	FlushForCheckpoint(ctx context.Context) error
}

// AddressSpaceDeathNotifier is optionally implemented by Platforms whose
// AddressSpaces are host processes of their own, which the host may kill
// apart from the Sentry, as its out-of-memory killer does.
type AddressSpaceDeathNotifier interface {
	// NotifyAddressSpaceDeath has f called with each AddressSpace in use
	// whose host process dies, until stop is called. f is called on a
	// goroutine of the Platform's, and must not block.
	NotifyAddressSpaceDeath(f func(AddressSpace)) (stop func())
}

// AddressSpaceIO supports IO through the memory mappings installed in an
// AddressSpace.
//
// AddressSpaceIO implementers are responsible for ensuring that address ranges
// are application-mappable.
type AddressSpaceIO interface {
	// CopyOut copies len(src) bytes from src to the memory mapped at addr. It
	// returns the number of bytes copied. If the number of bytes copied is <
	// len(src), it returns a non-nil error explaining why.
	CopyOut(addr hostarch.Addr, src []byte) (int, error)

	// CopyIn copies len(dst) bytes from the memory mapped at addr to dst.
	// It returns the number of bytes copied. If the number of bytes copied is
	// < len(dst), it returns a non-nil error explaining why.
	CopyIn(addr hostarch.Addr, dst []byte) (int, error)

	// ZeroOut sets toZero bytes to 0, starting at addr. It returns the number
	// of bytes zeroed. If the number of bytes zeroed is < toZero, it returns a
	// non-nil error explaining why.
	ZeroOut(addr hostarch.Addr, toZero uintptr) (uintptr, error)

	// SwapUint32 atomically sets the uint32 value at addr to new and returns
	// the previous value.
	//
	// Preconditions: addr must be aligned to a 4-byte boundary.
	SwapUint32(addr hostarch.Addr, new uint32) (uint32, error)

	// CompareAndSwapUint32 atomically compares the uint32 value at addr to
	// old; if they are equal, the value in memory is replaced by new. In
	// either case, the previous value stored in memory is returned.
	//
	// Preconditions: addr must be aligned to a 4-byte boundary.
	CompareAndSwapUint32(addr hostarch.Addr, old, new uint32) (uint32, error)

	// LoadUint32 atomically loads the uint32 value at addr and returns it.
	//
	// Preconditions: addr must be aligned to a 4-byte boundary.
	LoadUint32(addr hostarch.Addr) (uint32, error)
}

// NoAddressSpaceIO implements AddressSpaceIO methods by panicking.
type NoAddressSpaceIO struct{}

// CopyOut implements AddressSpaceIO.CopyOut.
func (NoAddressSpaceIO) CopyOut(addr hostarch.Addr, src []byte) (int, error) {
	panic("This platform does not support AddressSpaceIO")
}

// CopyIn implements AddressSpaceIO.CopyIn.
func (NoAddressSpaceIO) CopyIn(addr hostarch.Addr, dst []byte) (int, error) {
	panic("This platform does not support AddressSpaceIO")
}

// ZeroOut implements AddressSpaceIO.ZeroOut.
func (NoAddressSpaceIO) ZeroOut(addr hostarch.Addr, toZero uintptr) (uintptr, error) {
	panic("This platform does not support AddressSpaceIO")
}

// SwapUint32 implements AddressSpaceIO.SwapUint32.
func (NoAddressSpaceIO) SwapUint32(addr hostarch.Addr, new uint32) (uint32, error) {
	panic("This platform does not support AddressSpaceIO")
}

// CompareAndSwapUint32 implements AddressSpaceIO.CompareAndSwapUint32.
func (NoAddressSpaceIO) CompareAndSwapUint32(addr hostarch.Addr, old, new uint32) (uint32, error) {
	panic("This platform does not support AddressSpaceIO")
}

// LoadUint32 implements AddressSpaceIO.LoadUint32.
func (NoAddressSpaceIO) LoadUint32(addr hostarch.Addr) (uint32, error) {
	panic("This platform does not support AddressSpaceIO")
}

// SegmentationFault is an error returned by AddressSpaceIO methods when IO
// fails due to access of an unmapped page, or a mapped page with insufficient
// permissions.
type SegmentationFault struct {
	// Addr is the address at which the fault occurred.
	Addr hostarch.Addr
}

// Error implements error.Error.
func (f SegmentationFault) Error() string {
	return fmt.Sprintf("segmentation fault at %#x", f.Addr)
}

// AddressSpaceIOUnavailable is an error returned by AddressSpaceIO methods
// when AddressSpaceIO is unavailable for this operation due to implementation
// limitations, such that the caller should fall back to I/O through other
// means (rather than returning an error).
type AddressSpaceIOUnavailable struct{}

// Error implements error.Error.
func (AddressSpaceIOUnavailable) Error() string {
	return "platform.AddressSpaceIO currently unavailable"
}

// SeccompInfo represents seccomp-bpf data for a given platform.
type SeccompInfo interface {
	// Variables returns a map from named variables to the value they should
	// have with the platform as currently initialized.
	// Variables are known only at runtime, but are not part of a platform's
	// configuration. For example, the KVM platform having an FD representing
	// the KVM VM is a variable: it is only known at runtime, but does not
	// change the structure of the syscall rules.
	// The set of variable names must be static regardless of platform
	// configuration.
	Variables() precompiledseccomp.Values

	// ConfigKey returns a string that uniquely represents the set of
	// configuration information from which syscall rules are derived,
	// other than variables or CPU architecture.
	// This should at least contain the platform name.
	// If syscall rules are dependent on the platform's configuration,
	// this should return a string that encapsulates the values of these
	// configuration options.
	// For example, if some option of the platform causes it to require a
	// new syscall to be allowed, this option should be part of this string.
	ConfigKey() string

	// SyscallFilters returns syscalls made exclusively by this platform.
	// `vars` maps variable names (as returned by `Variables()`) to values,
	// and **the rules should depend on `vars`**. These will not necessarily
	// map to the result of calling `Variables()` on the current `SeccompInfo`;
	// during seccomp rule precompilation, these will be set to placeholder
	// values.
	SyscallFilters(vars precompiledseccomp.Values) seccomp.SyscallRules

	// HottestSyscalls returns the list of syscall numbers that this platform
	// calls most often, most-frequently-called first. No more than a dozen
	// syscalls. Returning an empty or a nil slice is OK.
	// This is used to produce a more efficient seccomp-bpf program that can
	// check for the most frequently called syscalls first.
	// What matters here is only the frequency at which a syscall is called,
	// not the total amount of CPU time that is used to process it in the host
	// kernel.
	HottestSyscalls() []uintptr
}

// StaticSeccompInfo implements `SeccompInfo` for platforms which don't have
// any configuration or variables.
type StaticSeccompInfo struct {
	// PlatformName is the platform name.
	PlatformName string

	// Filters is the platform's syscall filters.
	Filters seccomp.SyscallRules

	// HotSyscalls is the list of syscalls numbers that this platform
	// calls most often, most-frequently-called first.
	// See `SeccompInfo.HottestSyscalls` for more.
	HotSyscalls []uintptr
}

// Variables implements `SeccompInfo.Variables`.
func (StaticSeccompInfo) Variables() precompiledseccomp.Values {
	return nil
}

// ConfigKey implements `SeccompInfo.ConfigKey`.
func (s StaticSeccompInfo) ConfigKey() string {
	return s.PlatformName
}

// SyscallFilters implements `SeccompInfo.SyscallFilters`.
func (s StaticSeccompInfo) SyscallFilters(precompiledseccomp.Values) seccomp.SyscallRules {
	return s.Filters
}

// HottestSyscalls implements `SeccompInfo.HottestSyscalls`.
func (s StaticSeccompInfo) HottestSyscalls() []uintptr {
	return s.HotSyscalls
}

// Options is a collection variables and flags for platform initialization.
type Options struct {
	// DeviceFile is the device file to use (e.g. /dev/kvm for the KVM
	// platform).
	DeviceFile *fd.FD

	// DisableSyscallPatching controls whether Systrap is allowed to patch
	// syscalls invocations sites at runtime.
	DisableSyscallPatching bool

	// DisableFastPath, if true, completely disables the Systrap fast path.
	DisableFastPath bool

	// ApplicationCores is used by KVM to determine the correct amount of
	// vCPUs to create.
	ApplicationCores int

	// CPULimit is the number of host CPUs the sandbox's CPU quota lets it
	// use, rounded up, or 0 if it has no quota.
	CPULimit int

	// UseCPUNums is used by KVM to determine whether to use KVM CPU numbers
	// as CPU numbers in the sentry. This is necessary to support features like
	// rseq
	UseCPUNums bool

	// SandboxID is the sandbox identifier, used by slimvm to pass to the
	// host kernel module for sandbox identification.
	SandboxID string

	// StartupTimer is the timer tracking overall sandbox startup.
	// Platform constructors should record any relevant midpoints on it.
	StartupTimer *timing.Timer

	// PinRing is as an accumulator for host FDs that are expensive to release.
	// It allows releasing them asynchronously.
	// See `//pkg/pinring`.
	PinRing *pinring.PinRing

	// TSCOffset is an offset to apply to the guest TSC counter (currently KVM only).
	TSCOffset uint64
}

// Constructor represents a platform type.
type Constructor interface {
	// New returns a new platform instance.
	//
	// Arguments:
	//
	//	* opts - Platform customization bits.
	New(opts Options) (Platform, error)

	// PrecompiledSeccompInfo returns a list of `SeccompInfo`s that is
	// useful to precompile into the Sentry.
	PrecompiledSeccompInfo() []SeccompInfo
}

// platforms contains all available platform types.
var platforms = map[string]Constructor{}

// Register registers a new platform type.
func Register(name string, platform Constructor) {
	platforms[name] = platform
}

// List lists available platforms.
func List() (available []string) {
	for name := range platforms {
		available = append(available, name)
	}
	sort.Strings(available)
	return
}

// Lookup looks up the platform constructor by name.
func Lookup(name string) (Constructor, error) {
	p, ok := platforms[name]
	if !ok {
		return nil, fmt.Errorf("unknown platform: %v", name)
	}
	return p, nil
}
