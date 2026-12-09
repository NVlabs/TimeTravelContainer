// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package kernel

import (
	"gvisor.dev/gvisor/pkg/log"
	"gvisor.dev/gvisor/pkg/sentry/arch"
	"gvisor.dev/gvisor/pkg/sentry/mm"
	"gvisor.dev/gvisor/pkg/sentry/platform"
)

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
	if runner, ok := k.Platform.(platform.SyscallPatchRunner); ok && runner.RunsSyscallPatches() {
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
