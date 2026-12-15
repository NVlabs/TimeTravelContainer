// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package kernel

import (
	"sync"

	"gvisor.dev/gvisor/pkg/log"
	"gvisor.dev/gvisor/pkg/sentry/arch"
	"gvisor.dev/gvisor/pkg/sentry/loader"
	"gvisor.dev/gvisor/pkg/sentry/mm"
	"gvisor.dev/gvisor/pkg/sentry/platform"
)

// SelfHashedExecutableWarning is called, if not nil, once for each
// executable that keeps a hash of its own code to check at start (see
// loader.SelfHashSection) and that a task execs where the platform patches
// the syscall instructions of the programs it runs, which changes that code.
// The sandbox sets it to tell its user what to do about it.
var SelfHashedExecutableWarning func(name string)

// selfHashedWarned holds the names of the executables that warnSelfHashed
// warned of.
var selfHashedWarned sync.Map

// warnSelfHashed warns, once for each name, that the executable name checks
// a hash of its own code, which the syscall patches change.
func warnSelfHashed(name string) {
	if _, warned := selfHashedWarned.LoadOrStore(name, struct{}{}); warned {
		return
	}
	log.Warningf("%s checks a hash of its own code (ELF section %s), which the syscall patches change", name, loader.SelfHashSection)
	if warn := SelfHashedExecutableWarning; warn != nil {
		warn(name)
	}
}

// runsSyscallPatches reports whether k's platform patches the syscall
// instructions of the programs it runs.
func (k *Kernel) runsSyscallPatches() bool {
	runner, ok := k.Platform.(platform.SyscallPatchRunner)
	return ok && runner.RunsSyscallPatches()
}

// retireForeignSyscallPatches restores, before any task runs, the syscall
// instructions that systrap patched in k's address spaces, unless k's
// platform runs such patches, and moves tasks that systrap stopped in a
// trampoline's first instructions back to the restored code. A branch that
// ran on systrap may be restored on KVM, or on systrap with patching
// disabled, where a patched syscall would jump to a trampoline that stores
// through GS and fault.
//
// +checklocksexclude:k.tasks.mu
func (k *Kernel) retireForeignSyscallPatches() {
	if k.runsSyscallPatches() {
		return
	}
	threads := make(map[*mm.MemoryManager][]*arch.Context64)
	k.tasks.mu.RLock()
	k.tasks.forEachTaskLocked(func(t *Task) {
		t.mu.Lock()
		m, ac := t.image.MemoryManager, t.image.Arch
		t.mu.Unlock()
		if m != nil {
			threads[m] = append(threads[m], ac)
		}
	})
	k.tasks.mu.RUnlock()
	ctx := k.SupervisorContext()
	for m, acs := range threads {
		if err := platform.RetireForeignSyscallPatches(ctx, k.Platform, m, acs); err != nil {
			log.Warningf("Restoring the syscalls that systrap patched in an address space: %v", err)
		}
	}
}
