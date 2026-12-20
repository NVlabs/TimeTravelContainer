// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package arch

import (
	"context"
	"testing"

	"gvisor.dev/gvisor/pkg/cpuid"
)

func TestReleasedFloatingPointDataLoads(t *testing.T) {
	cpuid.Initialize()
	c := New(AMD64)
	if fp := c.FloatingPointData(); len(*fp) == 0 {
		t.Fatal("new context has no floating-point state")
	}
	c.ReleaseFloatingPointData()
	if fp := c.FloatingPointData(); len(*fp) != 0 {
		t.Fatalf("released floating-point state has %d bytes", len(*fp))
	}
	// A save, clone or restore of a zombie's context runs afterLoad.
	c.State.afterLoad(context.Background())
	if fp := c.FloatingPointData(); len(*fp) != 0 {
		t.Fatalf("released floating-point state loaded as %d bytes", len(*fp))
	}
	// The context of a task that runs loads its state as before.
	live := New(AMD64)
	live.State.afterLoad(context.Background())
	if fp := live.FloatingPointData(); len(*fp) == 0 {
		t.Fatal("floating-point state in use loaded as none")
	}
}
