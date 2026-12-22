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

package systrap

import (
	"fmt"
	"sync"
	"time"

	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/cpuid"
	"gvisor.dev/gvisor/pkg/log"
	"gvisor.dev/gvisor/pkg/sentry/arch"
	"gvisor.dev/gvisor/pkg/sentry/platform"
)

// stubCompletesSyscalls is true: stub threads complete private FUTEX_WAKEs
// that would wake no one, from the futex waiter bits that the Sentry keeps in
// the context queue, answer getcpu(2), sleep short sleeps, read short
// getrandom(2)s, and yield for sched_yield(2) (see sighandler_amd64.c); and
// answer CPUID from the Sentry's answers in the context queue.
const stubCompletesSyscalls = true

// stubSIGSEGVFlags are the flags that the stub's SIGSEGV handler has beyond
// those of its other handlers. A stub thread reads a CPUID instruction that
// faulted, to answer it (see sighandler_amd64.c:stub_cpuid), in the handler
// of that fault; the fault of the read, as when another thread unmapped the
// code, must come to the handler again, which skips the read (see
// sysmsg.fault_jump), rather than kill the stub process.
const stubSIGSEGVFlags = linux.SA_NODEFER

// SupportsGuestGSBase implements platform.GuestGSBaseSupport. Systrap starts
// with its GS-dependent syscall fast path enabled and transitions each address
// space on its first ARCH_SET_GS.
func (*Systrap) SupportsGuestGSBase() bool {
	return true
}

// PrepareGuestGSBase implements platform.GuestGSBasePreparer.
func (*Systrap) PrepareGuestGSBase(ctx context.Context, mm platform.MemoryManager) error {
	if disableSyscallPatching {
		return nil
	}
	s, ok := mm.AddressSpace().(*subprocess)
	if !ok || s == nil {
		return fmt.Errorf("systrap GS transition requires an active address space")
	}
	return s.usertrap.Disable(ctx, mm)
}

// RunsSyscallPatches implements platform.SyscallPatchRunner.
func (*Systrap) RunsSyscallPatches() bool {
	return !disableSyscallPatching
}

// SanitizeFeatureSet implements platform.FeatureSetSanitizer. While any
// address space may still use GS-dependent syscall trampolines, applications
// must request GS changes through arch_prctl so systrap can observe and retire
// those trampolines first.
func (*Systrap) SanitizeFeatureSet(fs cpuid.FeatureSet) cpuid.FeatureSet {
	if disableSyscallPatching {
		return fs
	}
	return fs.UnsetFSGSBASE()
}

func stackPointer(r *arch.Registers) uintptr {
	return uintptr(r.Rsp)
}

// nominalTSCFreq is the frequency in Hz that cputicksFreq() assumes of the x86
// TSC read by cputicks() where it cannot measure it.
const nominalTSCFreq = 2 * 1000 * 1000 * 1000

const (
	// tscFreqWindow is how long, by the monotonic clock, measureTSCFreq
	// counts TSC ticks for at least.
	tscFreqWindow = 200 * time.Microsecond

	// minTSCFreq and maxTSCFreq bound the frequencies measureTSCFreq takes
	// for the TSC's.
	minTSCFreq = 100 * 1000 * 1000
	maxTSCFreq = 10 * 1000 * 1000 * 1000
)

var (
	// tscBase is when the package was initialized, by the monotonic clock:
	// tscAt counts times from it.
	tscBase = time.Now()

	// tscStartTime and tscStartTicks are a reading of the TSC from when the
	// package was initialized. measureTSCFreq counts the ticks since, which
	// takes it no wait once the process has run for tscFreqWindow, as the
	// Sentry has by the time it sets up the platform.
	tscStartTime, tscStartTicks = tscAt(tscBase)

	// tscFreq is the frequency in Hz of the TSC, measured once.
	tscFreq = sync.OnceValue(measureTSCFreq)
)

// cputicksFreq returns the frequency in Hz of the counter read by cputicks():
// the TSC's. The TSC is invariant, it ticks at a fixed reference rate
// independent of the core clock; but the rate is the CPU's own, from about 1
// to 4 GHz: 3.59 GHz on a Threadripper PRO 5975WX, 2.4 GHz on a Xeon Platinum
// 8488C. It is measured once, so that the durations of systrap's timeouts
// hold on every host: a nominal rate made them shorter or longer in
// proportion.
func cputicksFreq() uint64 {
	return tscFreq()
}

// measureTSCFreq returns the frequency in Hz of the TSC, from the ticks it
// counted since the package was initialized, or nominalTSCFreq if that is not
// between minTSCFreq and maxTSCFreq.
func measureTSCFreq() uint64 {
	return tscFreqSince(tscStartTime, tscStartTicks)
}

// tscFreqSince returns the frequency in Hz of the TSC, from the ticks it
// counts from the reading of c0 ticks at t0 (from tscAt), over tscFreqWindow
// of the monotonic clock at least, or nominalTSCFreq if that is not between
// minTSCFreq and maxTSCFreq.
func tscFreqSince(t0, c0 int64) uint64 {
	for time.Since(tscBase) < time.Duration(t0)+tscFreqWindow {
	}
	t1, c1 := tscAt(tscBase)
	if t1 <= t0 || c1 <= c0 {
		log.Warningf("systrap: cannot measure the TSC's frequency (%d ticks in %d ns); assuming %d Hz", c1-c0, t1-t0, uint64(nominalTSCFreq))
		return nominalTSCFreq
	}
	freq := uint64(float64(c1-c0) * float64(time.Second) / float64(t1-t0))
	if freq < minTSCFreq || freq > maxTSCFreq {
		log.Warningf("systrap: the TSC's frequency measured %d Hz (%d ticks in %d ns); assuming %d Hz", freq, c1-c0, t1-t0, uint64(nominalTSCFreq))
		return nominalTSCFreq
	}
	log.Infof("systrap: the TSC ticks at %d Hz", freq)
	return freq
}

// tscAt returns a time, in nanoseconds since base by the monotonic clock, and
// the TSC at that time. It reads the TSC between two reads of the clock, a few
// times, and keeps the reading that they bracket tightest: the thread may be
// preempted between them.
func tscAt(base time.Time) (int64, int64) {
	var t, c int64
	span := int64(-1)
	for i := 0; i < 5; i++ {
		before := time.Since(base)
		ticks := cputicks()
		after := time.Since(base)
		if s := int64(after - before); span < 0 || s < span {
			span = s
			t, c = int64(before)+s/2, ticks
		}
	}
	return t, c
}

// x86 use the fs_base register to store the TLS pointer which can be
// get/set in "func (t *thread) get/setRegs(regs *arch.Registers)".
// So both of the get/setTLS() operations are noop here.

// getTLS gets the thread local storage register.
func (t *thread) getTLS(tls *uint64) error {
	return nil
}

// setTLS sets the thread local storage register.
func (t *thread) setTLS(tls *uint64) error {
	return nil
}

// disablePointerAuth has no effect on amd64.
func (t *thread) disablePointerAuth() error {
	return nil
}

// configureSystrapAddressSpace is a no-op on amd64.
//
// On ARM64, this function overrides the default 48-bit address space
// parameters to support 39-bit and 52-bit VA widths. On amd64, the
// address space layout is fixed and does not require dynamic
// configuration, so this is intentionally empty.
func configureSystrapAddressSpace() {}
