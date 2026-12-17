// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package tmpfs

import (
	"fmt"
	"io"
	"testing"

	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/fspath"
	"gvisor.dev/gvisor/pkg/sentry/contexttest"
	"gvisor.dev/gvisor/pkg/sentry/kernel/auth"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
	"gvisor.dev/gvisor/pkg/ttcvolume"
)

// readDirents reads up to max entries, "." and ".." among them, from fd in
// one IterDirents call, as a getdents64(2) whose buffer fills does, and
// returns the names but "." and "..".
func readDirents(ctx context.Context, t *testing.T, fd *vfs.FileDescription, max int) []string {
	t.Helper()
	var names []string
	handled := 0
	err := fd.IterDirents(ctx, vfs.IterDirentsCallbackFunc(func(dirent vfs.Dirent) error {
		if handled == max {
			return io.EOF
		}
		handled++
		if dirent.Name != "." && dirent.Name != ".." {
			names = append(names, dirent.Name)
		}
		return nil
	}))
	if err != nil && err != io.EOF {
		t.Fatalf("IterDirents: %v", err)
	}
	return names
}

// TestVolumeDirectoryReadsContinueTheirListing: a program that removes the
// entries each getdents64(2) returns before it reads the next, as busybox's
// rm -rf does, sees every entry of a directory on a volume, as it does on
// Linux's tmpfs. Each read listed the directory anew and went on at its
// offset in that listing, which the removals had shifted: rm -rf of a
// directory of 1,000 files left 490 of them. A rewind lists it anew.
func TestVolumeDirectoryReadsContinueTheirListing(t *testing.T) {
	ctx := contexttest.RootContext(t)
	creds := auth.CredentialsFromContext(ctx)
	vfsObj := &vfs.VirtualFilesystem{}
	if err := vfsObj.Init(ctx); err != nil {
		t.Fatalf("VFS init: %v", err)
	}
	vfsObj.MustRegisterFilesystemType("tmpfs", FilesystemType{}, &vfs.RegisterFilesystemTypeOptions{AllowUserMount: true})
	manager, err := ttcvolume.OpenManager(t.TempDir())
	if err != nil {
		t.Fatalf("OpenManager: %v", err)
	}
	repository, err := manager.Create("dirents-test")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	defer repository.Close()
	opts := vfs.GetFilesystemOptions{InternalData: FilesystemOpts{DiskVolume: &DiskVolumeOptions{Repository: repository, Branch: ttcvolume.MainBranch}}}
	mntns, err := vfsObj.NewMountNamespace(ctx, creds, "", "tmpfs", &vfs.MountOptions{GetFilesystemOptions: opts}, nil)
	if err != nil {
		t.Fatalf("NewMountNamespace: %v", err)
	}
	defer mntns.DecRef(ctx)
	ctx = vfs.WithMountNamespace(ctx, mntns)
	root := mntns.Root(ctx)
	defer root.DecRef(ctx)
	at := func(path string) *vfs.PathOperation {
		return &vfs.PathOperation{Root: root, Start: root, Path: fspath.Parse(path)}
	}
	create := func(path string) {
		t.Helper()
		fd, err := vfsObj.OpenAt(ctx, creds, at(path), &vfs.OpenOptions{Flags: linux.O_CREAT | linux.O_EXCL | linux.O_WRONLY, Mode: 0644})
		if err != nil {
			t.Fatalf("create %q: %v", path, err)
		}
		fd.DecRef(ctx)
	}

	if err := vfsObj.MkdirAt(ctx, creds, at("d"), &vfs.MkdirOptions{Mode: 0755}); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	const files = 100
	for i := 0; i < files; i++ {
		create(fmt.Sprintf("d/f%03d", i))
	}
	dir, err := vfsObj.OpenAt(ctx, creds, at("d"), &vfs.OpenOptions{Flags: linux.O_RDONLY | linux.O_DIRECTORY})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer dir.DecRef(ctx)
	seen := make(map[string]bool)
	for {
		names := readDirents(ctx, t, dir, 10)
		if len(names) == 0 {
			break
		}
		for _, name := range names {
			if seen[name] {
				t.Errorf("%q listed twice", name)
			}
			seen[name] = true
			if err := vfsObj.UnlinkAt(ctx, creds, at("d/"+name)); err != nil {
				t.Fatalf("unlink %q: %v", name, err)
			}
		}
	}
	if len(seen) != files {
		t.Errorf("listed %d of %d files while removing them", len(seen), files)
	}

	create("d/new")
	if _, err := dir.Seek(ctx, 0, linux.SEEK_SET); err != nil {
		t.Fatalf("rewind: %v", err)
	}
	if names := readDirents(ctx, t, dir, 1000); len(names) != 1 || names[0] != "new" {
		t.Errorf("after a rewind: listed %q, want [new]", names)
	}
	if err := vfsObj.UnlinkAt(ctx, creds, at("d/new")); err != nil {
		t.Fatalf("unlink new: %v", err)
	}
	if err := vfsObj.RmdirAt(ctx, creds, at("d")); err != nil {
		t.Errorf("rmdir: %v", err)
	}
}
