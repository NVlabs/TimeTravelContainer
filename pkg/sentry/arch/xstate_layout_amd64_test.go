// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package arch

import (
	"bytes"
	"context"
	"testing"

	"gvisor.dev/gvisor/pkg/cpuid"
	"gvisor.dev/gvisor/pkg/sentry/arch/fpu"
	"gvisor.dev/gvisor/pkg/state"
)

// TestStatesShareTheHostXstateLayout checks that new, forked and loaded
// states all point to the one host layout, and that a state saves the layout
// itself.
func TestStatesShareTheHostXstateLayout(t *testing.T) {
	cpuid.Initialize()
	host := fpu.SharedHostXstateLayout()
	if fpu.SharedHostXstateLayout() != host {
		t.Fatalf("SharedHostXstateLayout returns a new layout each time")
	}
	if host.Size == 0 {
		t.Fatalf("the host's layout is empty")
	}
	c := New(AMD64)
	if c.State.fpStateLayout != host {
		t.Errorf("a new state has a layout of its own")
	}
	if f := c.Fork(); f.State.fpStateLayout != host {
		t.Errorf("a forked state has a layout of its own")
	}
	if got := c.State.saveFpStateLayout(); got != *host {
		t.Errorf("a state saves layout %+v, want the host's %+v", got, *host)
	}
	if got := (&State{}).saveFpStateLayout(); got != *host {
		t.Errorf("a state without a layout saves %+v, want the host's %+v", got, *host)
	}

	const mxcsr = 0x1f80 | 0x6000
	c.State.fpState.SetMXCSR(mxcsr)
	var image bytes.Buffer
	if _, err := state.Save(context.Background(), &image, c); err != nil {
		t.Fatalf("state.Save: %v", err)
	}
	loaded := &Context64{}
	if _, err := state.Load(context.Background(), bytes.NewReader(image.Bytes()), loaded); err != nil {
		t.Fatalf("state.Load: %v", err)
	}
	if loaded.State.fpStateLayout != host {
		t.Errorf("a loaded state has a layout of its own")
	}
	if got := loaded.State.fpState.GetMXCSR(); got != mxcsr {
		t.Errorf("a loaded state's MXCSR = %#x, want %#x", got, mxcsr)
	}
}
