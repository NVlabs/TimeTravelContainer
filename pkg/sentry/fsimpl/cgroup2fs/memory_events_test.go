// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package cgroup2fs

import (
	"bytes"
	"fmt"
	"testing"

	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/sentry/kernel"
	"gvisor.dev/gvisor/pkg/state"
)

// memoryEventsOf returns what m's memory.events, or memory.events.local if
// local, reads.
func memoryEventsOf(t *testing.T, m *memory, local bool) string {
	t.Helper()
	ctx := context.Background()
	var buf bytes.Buffer
	var err error
	if local {
		err = (&memoryEventsLocal{m: m}).Generate(ctx, &buf)
	} else {
		err = (&memoryEvents{m: m}).Generate(ctx, &buf)
	}
	if err != nil {
		t.Fatal(err)
	}
	return buf.String()
}

// cgroupCharging returns a cgroup whose processes' memory m's cgroup is
// charged with.
func cgroupCharging(m *memory) *cgroup {
	c := &cgroup{}
	c.closestCtrls.Store(&ctrlSet{kernel.Cgroup2Memory: m})
	return c
}

// A kill by an out-of-memory killer counts in memory.events as Linux counts
// it: oom_kill in the cgroup charged with the killed process's memory and in
// each of its ancestors; and, for its container's limit, max and oom in the
// container's cgroup, the one that counts the sandbox's memory, and in each
// of its ancestors. memory.events.local counts the cgroup's own, and each
// count notifies the files that change.
func TestCountOOMKill(t *testing.T) {
	ctx := context.Background()
	root := &memory{}
	container := &memory{parent: root}
	container.countsSandbox.Store(true)
	unit := &memory{parent: container}
	files := map[string]*eventFile{}
	for name, m := range map[string]*memory{"root": root, "container": container, "unit": unit} {
		m.eventsFile, m.eventsLocalFile = &eventFile{}, &eventFile{}
		files[name], files[name+" local"] = m.eventsFile, m.eventsLocalFile
	}

	// A process of the unit killed for the container's limit, then one for
	// a limit the container shares; and a process outside the container,
	// for the container's limit, as a sandbox's cgroup holding none would.
	cgroupCharging(unit).CountOOMKill(ctx, true)
	cgroupCharging(unit).CountOOMKill(ctx, false)
	cgroupCharging(root).CountOOMKill(ctx, true)

	events := func(max, oom, oomKill int) string {
		return fmt.Sprintf("low 0\nhigh 0\nmax %d\noom %d\noom_kill %d\noom_group_kill 0\nsock_throttled 0\n", max, oom, oomKill)
	}
	for _, tc := range []struct {
		name    string
		m       *memory
		local   bool
		want    string
		notices uint64
	}{
		{"unit", unit, false, events(0, 0, 2), 2},
		{"unit local", unit, true, events(0, 0, 2), 2},
		{"container", container, false, events(1, 1, 2), 4},
		{"container local", container, true, events(1, 1, 0), 2},
		{"root", root, false, events(1, 1, 3), 5},
		{"root local", root, true, events(0, 0, 1), 1},
	} {
		if got := memoryEventsOf(t, tc.m, tc.local); got != tc.want {
			t.Errorf("%s: memory.events reads %q; want %q", tc.name, got, tc.want)
		}
		if got := files[tc.name].eventSeq.Load(); got != tc.notices {
			t.Errorf("%s: memory.events notified %d times; want %d", tc.name, got, tc.notices)
		}
	}

	// A cgroup charged with no memory controller's memory counts nothing.
	(&cgroup{}).CountOOMKill(ctx, true)
	none := &cgroup{}
	none.closestCtrls.Store(&ctrlSet{})
	none.CountOOMKill(ctx, true)
}

// A memory controller that an older build saved loads, its events counting
// from 0: one of the release before the cgroup that counts the sandbox's
// memory, and one of a build since, which counted no events.
func TestMemoryOfOlderBuildsLoads(t *testing.T) {
	for _, fields := range [][]string{
		{"c", "parent", "id", "detached", "maxBytes", "highBytes"},
		{"c", "parent", "id", "detached", "maxBytes", "highBytes", "countsSandbox"},
	} {
		if err := state.CheckMigration("pkg/sentry/fsimpl/cgroup2fs.memory", state.SchemaType{Fields: fields}); err != nil {
			t.Errorf("a memory controller saved with fields %v: %v", fields, err)
		}
	}
}
