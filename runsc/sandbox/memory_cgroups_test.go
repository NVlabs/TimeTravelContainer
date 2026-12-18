// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package sandbox

import (
	"os"
	"path/filepath"
	"testing"
)

// The cgroup whose memory limit binds a sandbox is the one with the tightest
// limit of those holding the sandbox's own cgroup, or holding the sandbox, the
// cgroup it is in among them, up to the root of the hierarchy, which in a
// cgroup namespace may have a limit too.
func TestEnclosingMemoryCgroup(t *testing.T) {
	const gib = 1 << 30
	hierarchy := func(t *testing.T, limits map[string]string) string {
		t.Helper()
		root := t.TempDir()
		if err := os.WriteFile(filepath.Join(root, "cgroup.controllers"), []byte("cpu memory pids\n"), 0644); err != nil {
			t.Fatal(err)
		}
		for _, dir := range []string{"a/b/c/d", "a/x"} {
			if err := os.MkdirAll(filepath.Join(root, dir), 0755); err != nil {
				t.Fatal(err)
			}
		}
		for dir, limit := range limits {
			if err := os.WriteFile(filepath.Join(root, dir, "memory.max"), []byte(limit+"\n"), 0644); err != nil {
				t.Fatal(err)
			}
		}
		return root
	}
	procCgroup := func(t *testing.T, content string) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "cgroup")
		if err := os.WriteFile(path, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	limits := map[string]string{"a": "max", "a/b": "4294967296", "a/b/c": "8589934592", "a/b/c/d": "1073741824"}
	for _, test := range []struct {
		name     string
		limits   map[string]string
		own      string
		proc     string
		wantDir  string
		wantSize uint64
	}{
		{name: "own cgroup's ancestors", limits: limits, own: "a/b/c/d", wantDir: "a/b", wantSize: 4 * gib},
		{name: "the daemon's cgroup and its ancestors", limits: limits, proc: "0::/a/b/c\n", wantDir: "a/b", wantSize: 4 * gib},
		{name: "the daemon's cgroup itself", limits: limits, proc: "0::/a/b/c/d\n", wantDir: "a/b/c/d", wantSize: gib},
		{name: "a namespace's root", limits: map[string]string{".": "2147483648", "a/b": "4294967296"}, proc: "0::/a/b/c\n", wantDir: ".", wantSize: 2 * gib},
		{name: "no limit", limits: map[string]string{"a": "max"}, proc: "0::/a/b/c\n"},
		{name: "a sibling's limit", limits: map[string]string{"a/x": "1073741824"}, proc: "0::/a/b/c\n"},
		{name: "cgroup v1", limits: limits, proc: "12:memory:/a/b/c\n"},
		{name: "not under the hierarchy", limits: limits, proc: "0::/elsewhere\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := hierarchy(t, test.limits)
			own := ""
			if test.own != "" {
				own = filepath.Join(root, test.own)
			}
			proc := filepath.Join(t.TempDir(), "missing")
			if test.proc != "" {
				proc = procCgroup(t, test.proc)
			}
			dir, size, ok := enclosingMemoryCgroup(root, proc, own)
			if test.wantDir == "" {
				if ok {
					t.Errorf("enclosingMemoryCgroup() = %s, %d; want none", dir, size)
				}
				return
			}
			if want := filepath.Join(root, test.wantDir); !ok || dir != want || size != test.wantSize {
				t.Errorf("enclosingMemoryCgroup() = %s, %d, %t; want %s, %d", dir, size, ok, want, test.wantSize)
			}
		})
	}
	// Without a cgroup v2 hierarchy, there is none.
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "a"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "a", "memory.max"), []byte("1073741824\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if dir, _, ok := enclosingMemoryCgroup(root, procCgroup(t, "0::/a\n"), ""); ok {
		t.Errorf("enclosingMemoryCgroup() without cgroup.controllers = %s; want none", dir)
	}
	// Nor for an own cgroup outside the hierarchy, as a cgroup v1's.
	if dir, _, ok := enclosingMemoryCgroup(hierarchy(t, limits), "", "/sys/fs/cgroup/memory/a/b/c/d"); ok {
		t.Errorf("enclosingMemoryCgroup() of a cgroup outside the hierarchy = %s; want none", dir)
	}
}
