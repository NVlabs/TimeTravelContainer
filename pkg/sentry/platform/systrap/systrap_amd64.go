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

	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/cpuid"
	"gvisor.dev/gvisor/pkg/sentry/arch"
	"gvisor.dev/gvisor/pkg/sentry/platform"
)

// stubCompletesSyscalls is true: stub threads complete private FUTEX_WAKEs
// that would wake no one, from the futex waiter bits that the Sentry keeps in
// the context queue, answer getcpu(2), sleep short sleeps, read short
// getrandom(2)s, and yield for sched_yield(2) (see sighandler_amd64.c).
const stubCompletesSyscalls = true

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

// nominalTSCFreq is the assumed frequency in Hz of the x86 TSC read by
// cputicks(). The TSC is invariant (it ticks at a fixed reference rate
// independent of the core clock), but its exact frequency is not cheaply
// discoverable, so cputicksFreq() assumes this nominal ~2GHz.
const nominalTSCFreq = 2 * 1000 * 1000 * 1000

// cputicksFreq returns the frequency in Hz of the counter read by cputicks().
func cputicksFreq() uint64 {
	return nominalTSCFreq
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
