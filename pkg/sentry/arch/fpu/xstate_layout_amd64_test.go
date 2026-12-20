// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package fpu

import (
	"testing"

	"gvisor.dev/gvisor/pkg/cpuid"
)

// TestSharedHostXstateLayout checks that the layout the first call makes is
// the one every call returns.
func TestSharedHostXstateLayout(t *testing.T) {
	cpuid.Initialize()
	hostXstateLayout.Store(nil)
	first := SharedHostXstateLayout()
	if first.Size == 0 {
		t.Fatalf("the host's layout is empty")
	}
	if SharedHostXstateLayout() != first {
		t.Errorf("the first call returned a layout of its own")
	}
	if HostXstateLayout() != *first {
		t.Errorf("HostXstateLayout() differs from the shared layout")
	}
}
