// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package kernel_test

import (
	"testing"

	"gvisor.dev/gvisor/pkg/bufcharge"
	"gvisor.dev/gvisor/pkg/sentry/fsimpl/testutil"
	"gvisor.dev/gvisor/pkg/sentry/kernel"
	"gvisor.dev/gvisor/pkg/sentry/socket/netstack"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
)

// A Kernel's network stack counts its buffers against the commit limit of the
// Kernel's own MemoryFile from the Kernel's start, as each of the Kernels that
// one Sentry runs counts against its own.
func TestNetworkStacksCountAgainstTheirKernelsMemoryFile(t *testing.T) {
	var kernels []*kernel.Kernel
	var stacks []*netstack.Stack
	for i := 0; i < 2; i++ {
		k, err := testutil.Boot()
		if err != nil {
			t.Fatalf("Boot: %v", err)
		}
		// testutil.Boot leaves the externally supplied host mount unset.
		// Kernel teardown requires one, so use the ordinary test stand-in.
		k.PipeMount().IncRef()
		k.SetHostMount(k.PipeMount())
		defer k.Release()
		s := &netstack.Stack{Stack: stack.New(stack.Options{})}
		k.RootNetworkNamespace().RestoreRootStack(s)
		k.Pause()
		if a := s.Stack.BufferAccounter(); a != nil {
			t.Errorf("kernel %d's stack counts with %v before the kernel starts, want none", i, a)
		}
		if err := k.StartPaused(); err != nil {
			t.Fatalf("StartPaused: %v", err)
		}
		kernels = append(kernels, k)
		stacks = append(stacks, s)
	}
	for i, k := range kernels {
		if got, want := stacks[i].Stack.BufferAccounter(), bufcharge.Accounter(k.MemoryFile()); got != want {
			t.Errorf("kernel %d's stack counts with %p, want its MemoryFile %p", i, got, want)
		}
	}
	if kernels[0].MemoryFile() == kernels[1].MemoryFile() {
		t.Errorf("the kernels share a MemoryFile")
	}
}
