// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package user

import (
	"io"
	"testing"

	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/fspath"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
)

func TestOpenAccountsFile(t *testing.T) {
	ctx, creds, vfsObj, mns, root := newResolveTestVFS(t)
	defer mns.DecRef(ctx)
	defer root.DecRef(ctx)

	const passwd = "app:x:123:456::/:/bin/sh\n"
	const group = "app:x:456:\n"
	for _, file := range []struct {
		path     string
		contents string
		mode     linux.FileMode
	}{
		{path: "/etc/passwd", contents: passwd, mode: linux.S_IFREG | 0600},
		{path: "/etc/fifo", mode: linux.S_IFIFO | 0644},
		{path: "/etc/dir", mode: linux.S_IFDIR | 0755},
	} {
		if err := createEtcFile(ctx, vfsObj, creds, root, file.contents, file.mode, file.path); err != nil {
			t.Fatalf("creating %s: %v", file.path, err)
		}
	}
	createDir(t, ctx, creds, vfsObj, root, "/usr")
	if err := createEtcFile(ctx, vfsObj, creds, root, "", linux.S_IFDIR|0755, "/usr/lib"); err != nil {
		t.Fatalf("creating /usr/lib: %v", err)
	}
	if err := createEtcFile(ctx, vfsObj, creds, root, group, linux.S_IFREG|0644, "/usr/lib/group"); err != nil {
		t.Fatalf("creating /usr/lib/group: %v", err)
	}
	// Links resolve within the container's root: "/.." is its root.
	for path, target := range map[string]string{
		"/etc/group":   "/../../usr/lib/group",
		"/etc/to-fifo": "fifo",
		"/etc/dangles": "/nonexistent",
	} {
		if err := vfsObj.SymlinkAt(ctx, creds, &vfs.PathOperation{Root: root, Start: root, Path: fspath.Parse(path)}, target); err != nil {
			t.Fatalf("linking %s to %s: %v", path, target, err)
		}
	}

	for path, want := range map[string]string{
		"/etc/passwd": passwd,
		"/etc/group":  group,
	} {
		reader := OpenAccountsFile(ctx, mns, path)
		if reader == nil {
			t.Fatalf("OpenAccountsFile(%q) = nil, want its contents", path)
		}
		got, err := io.ReadAll(reader)
		if err != nil {
			t.Errorf("reading %s: %v", path, err)
		}
		if string(got) != want {
			t.Errorf("%s reads %q, want %q", path, got, want)
		}
		if err := reader.Close(); err != nil {
			t.Errorf("closing %s: %v", path, err)
		}
	}
	// None of these is a regular file; a FIFO's open must not wait for a
	// writer.
	for _, path := range []string{"/etc/fifo", "/etc/to-fifo", "/etc/dir", "/etc/dangles", "/etc/missing", "/etc/passwd/x"} {
		if reader := OpenAccountsFile(ctx, mns, path); reader != nil {
			reader.Close()
			t.Errorf("OpenAccountsFile(%q) opened a file, want none", path)
		}
	}
}
