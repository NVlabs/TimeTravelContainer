// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package tmpfs

import (
	"testing"
	"time"

	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/fspath"
	"gvisor.dev/gvisor/pkg/sentry/contexttest"
	"gvisor.dev/gvisor/pkg/sentry/kernel/auth"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
	"gvisor.dev/gvisor/pkg/ttcvolume"
)

// TestLinksAndXattrsChangeCtime: link(2), unlink(2) of one of a file's
// links, setxattr(2) and removexattr(2) change the file's ctime, as Linux's
// do (mm/shmem.c: shmem_link(), shmem_unlink(), shmem_xattr_handler_set()),
// on a tmpfs and on a volume; they left it as it was. The unlink of a file's
// last link, while a file description holds it, changes its ctime too, and
// a sync on a volume then stores it.
func TestLinksAndXattrsChangeCtime(t *testing.T) {
	for _, volume := range []bool{false, true} {
		name := "tmpfs"
		if volume {
			name = "volume"
		}
		t.Run(name, func(t *testing.T) {
			// A volume's root is root's, mode 0755.
			ctx := contexttest.RootContext(t)
			creds := auth.CredentialsFromContext(ctx)
			vfsObj := &vfs.VirtualFilesystem{}
			if err := vfsObj.Init(ctx); err != nil {
				t.Fatalf("VFS init: %v", err)
			}
			vfsObj.MustRegisterFilesystemType("tmpfs", FilesystemType{}, &vfs.RegisterFilesystemTypeOptions{AllowUserMount: true})
			var opts vfs.GetFilesystemOptions
			if volume {
				manager, err := ttcvolume.OpenManager(t.TempDir())
				if err != nil {
					t.Fatalf("OpenManager: %v", err)
				}
				repository, err := manager.Create("ctime-test")
				if err != nil {
					t.Fatalf("Create: %v", err)
				}
				defer repository.Close()
				opts.InternalData = FilesystemOpts{DiskVolume: &DiskVolumeOptions{Repository: repository, Branch: ttcvolume.MainBranch}}
			}
			mntns, err := vfsObj.NewMountNamespace(ctx, creds, "", "tmpfs", &vfs.MountOptions{GetFilesystemOptions: opts}, nil)
			if err != nil {
				t.Fatalf("NewMountNamespace: %v", err)
			}
			defer mntns.DecRef(ctx)
			// Unlink takes the mount namespace from the context.
			ctx = vfs.WithMountNamespace(ctx, mntns)
			root := mntns.Root(ctx)
			defer root.DecRef(ctx)
			pop := func(path string) *vfs.PathOperation {
				return &vfs.PathOperation{Root: root, Start: root, Path: fspath.Parse(path)}
			}
			fd, err := vfsObj.OpenAt(ctx, creds, pop("a"), &vfs.OpenOptions{Flags: linux.O_CREAT | linux.O_RDWR, Mode: 0644})
			if err != nil {
				t.Fatalf("create: %v", err)
			}
			defer fd.DecRef(ctx)
			ctime := func() int64 {
				t.Helper()
				stat, err := fd.Stat(ctx, vfs.StatOptions{Mask: linux.STATX_CTIME})
				if err != nil {
					t.Fatalf("fstat: %v", err)
				}
				return stat.Ctime.ToNsec()
			}
			for _, op := range []struct {
				name string
				do   func() error
			}{
				{"link", func() error { return vfsObj.LinkAt(ctx, creds, pop("a"), pop("b")) }},
				{"setxattr", func() error {
					return vfsObj.SetXattrAt(ctx, creds, pop("a"), &vfs.SetXattrOptions{Name: "user.t", Value: "v"})
				}},
				{"removexattr", func() error { return vfsObj.RemoveXattrAt(ctx, creds, pop("a"), "user.t") }},
				{"unlink of another link", func() error { return vfsObj.UnlinkAt(ctx, creds, pop("b")) }},
				{"unlink of the last link", func() error { return vfsObj.UnlinkAt(ctx, creds, pop("a")) }},
			} {
				before := ctime()
				time.Sleep(2 * time.Millisecond)
				if err := op.do(); err != nil {
					t.Fatalf("%s: %v", op.name, err)
				}
				if after := ctime(); after <= before {
					t.Errorf("%s left the file's ctime at %d, want it after %d", op.name, after, before)
				}
			}
			if err := vfsObj.SyncAllFilesystems(ctx); err != nil {
				t.Errorf("sync after the unlink of the last link: %v", err)
			}
		})
	}
}
