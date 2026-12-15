// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package cgroup2fs

import (
	"bytes"
	"slices"
	"testing"

	"gvisor.dev/gvisor/pkg/bitmap"
	"gvisor.dev/gvisor/pkg/sentry/usage"
)

// childCpuset returns a cpuset under parent whose cpuset.cpus and cpuset.mems
// are cpus and mems, nil for empty files.
func childCpuset(parent *cpuset, cpus, mems []uint32) *cpuset {
	cs := &cpuset{parent: parent}
	set := func(list []uint32) *bitmap.Bitmap {
		if list == nil {
			return nil
		}
		b := bitmap.New(64)
		for _, i := range list {
			b.Add(i)
		}
		return &b
	}
	cs.mu.Lock()
	cs.cpus = set(cpus)
	cs.mems = set(mems)
	cs.mu.Unlock()
	return cs
}

func TestCpusetEffective(t *testing.T) {
	root := childCpuset(nil, nil, nil)
	container := childCpuset(root, nil, nil)
	pinned := childCpuset(container, []uint32{1, 3}, []uint32{0})
	narrowed := childCpuset(pinned, []uint32{0, 1}, nil)
	disjoint := childCpuset(pinned, []uint32{0, 2}, nil)
	for _, tc := range []struct {
		name string
		cs   *cpuset
		cpus []uint32
	}{
		{name: "root", cs: root, cpus: []uint32{0, 1, 2, 3}},
		{name: "unset inherits", cs: container, cpus: []uint32{0, 1, 2, 3}},
		{name: "own", cs: pinned, cpus: []uint32{1, 3}},
		{name: "within the parent's", cs: narrowed, cpus: []uint32{1}},
		{name: "none of the parent's", cs: disjoint, cpus: []uint32{1, 3}},
	} {
		if got := tc.cs.effective(true /* cpus */, 4); !slices.Equal(got, tc.cpus) {
			t.Errorf("%s: effective CPUs %v, want %v", tc.name, got, tc.cpus)
		}
		if got := tc.cs.effective(false /* cpus */, 1); !slices.Equal(got, []uint32{0}) {
			t.Errorf("%s: effective memory nodes %v, want [0]", tc.name, got)
		}
	}
}

func TestWriteMemoryStat(t *testing.T) {
	var buf bytes.Buffer
	writeMemoryStat(&buf, usage.MemoryStats{
		System:    1 << 20,
		Anonymous: 300 << 20,
		PageCache: 8 << 20,
		Tmpfs:     2 << 20,
		Mapped:    4 << 20,
	}, 4096, 8192)
	const want = "anon 314572800\n" +
		"file 14680064\n" +
		"kernel 1048576\n" +
		"shmem 2097152\n" +
		"file_mapped 4194304\n" +
		"file_dirty 4096\n" +
		"file_writeback 8192\n" +
		"inactive_anon 0\n" +
		"active_anon 316669952\n" +
		"inactive_file 6291456\n" +
		"active_file 6291456\n" +
		"unevictable 0\n"
	if got := buf.String(); got != want {
		t.Errorf("memory.stat:\n%s\nwant:\n%s", got, want)
	}
}
