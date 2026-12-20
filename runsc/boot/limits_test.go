// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package boot

import (
	"testing"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/sentry/limits"
)

// TestDefaultLimitsFromHost checks the limits that a sandbox takes from its
// host, whose resources and RLIM_INFINITY are not numbered as Linux's on every
// host (macOS).
func TestDefaultLimitsFromHost(t *testing.T) {
	var d defs
	if err := d.initDefaults(); err != nil {
		t.Fatalf("initDefaults: %v", err)
	}
	ls := d.set

	sigPending, err := hostSignalsPending()
	if err != nil {
		t.Fatalf("hostSignalsPending: %v", err)
	}
	if got := ls.Get(limits.SignalsPending); got != sigPending || got.Cur == 0 {
		t.Errorf("RLIMIT_SIGPENDING = %+v, want the host's %+v, not 0", got, sigPending)
	}

	fromHost := func(v uint64) uint64 {
		if v == unix.RLIM_INFINITY {
			return limits.Infinity
		}
		return v
	}
	for _, r := range []struct {
		name string
		res  int
		lt   limits.LimitType
	}{
		{"RLIMIT_FSIZE", unix.RLIMIT_FSIZE, limits.FileSize},
		{"RLIMIT_NOFILE", unix.RLIMIT_NOFILE, limits.NumberOfFiles},
	} {
		var hl unix.Rlimit
		if err := unix.Getrlimit(r.res, &hl); err != nil {
			t.Fatalf("getrlimit(%s): %v", r.name, err)
		}
		want := limits.Limit{Cur: fromHost(hl.Cur), Max: fromHost(hl.Max)}
		if got := ls.Get(r.lt); got != want {
			t.Errorf("%s = %+v, want the host's %+v", r.name, got, want)
		}
	}

	// No limit of the host's reaches a limit that the sandbox does not take
	// from it.
	if got, want := ls.Get(limits.MemoryLocked), (limits.Limit{Cur: 65536, Max: 65536}); got != want {
		t.Errorf("RLIMIT_MEMLOCK = %+v, want %+v", got, want)
	}
}
