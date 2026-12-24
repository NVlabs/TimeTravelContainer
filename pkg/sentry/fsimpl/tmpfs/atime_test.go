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
	"gvisor.dev/gvisor/pkg/usermem"
)

// Reads update atime as Linux's relatime does: the first read after a write
// does, a read after that does not; every read did, and on a TTC volume
// every read thus wrote metadata back when its file was closed.
func TestReadUpdatesAtimeAsRelatime(t *testing.T) {
	ctx := contexttest.Context(t)
	fd, cleanup, err := newFileFD(ctx, 0644)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	atime := func() int64 {
		t.Helper()
		stat, err := fd.Stat(ctx, vfs.StatOptions{Mask: linux.STATX_ATIME | linux.STATX_MTIME})
		if err != nil {
			t.Fatalf("Stat: %v", err)
		}
		return stat.Atime.ToNsec()
	}
	write := func() {
		t.Helper()
		time.Sleep(2 * time.Millisecond)
		if _, err := fd.PWrite(ctx, usermem.BytesIOSequence([]byte("data")), 0, vfs.WriteOptions{}); err != nil {
			t.Fatalf("PWrite: %v", err)
		}
	}
	read := func() {
		t.Helper()
		time.Sleep(2 * time.Millisecond)
		if _, err := fd.PRead(ctx, usermem.BytesIOSequence(make([]byte, 4)), 0, vfs.ReadOptions{}); err != nil {
			t.Fatalf("PRead: %v", err)
		}
	}
	write()
	before := atime()
	read()
	first := atime()
	if first <= before {
		t.Errorf("the first read after a write left atime at %d, want it after %d", first, before)
	}
	read()
	if second := atime(); second != first {
		t.Errorf("a second read moved atime from %d to %d", first, second)
	}
	write()
	read()
	if third := atime(); third <= first {
		t.Errorf("a read after another write left atime at %d, want it after %d", third, first)
	}
}

// A read through a noatime mount leaves atime as it is, also when relatime
// would update it.
func TestNoatimeMountLeavesAtime(t *testing.T) {
	ctx := contexttest.Context(t)
	creds := auth.CredentialsFromContext(ctx)
	vfsObj := &vfs.VirtualFilesystem{}
	if err := vfsObj.Init(ctx); err != nil {
		t.Fatalf("VFS init: %v", err)
	}
	vfsObj.MustRegisterFilesystemType("tmpfs", FilesystemType{}, &vfs.RegisterFilesystemTypeOptions{
		AllowUserMount: true,
	})
	mntns, err := vfsObj.NewMountNamespace(ctx, creds, "", "tmpfs", &vfs.MountOptions{
		Flags: vfs.MountFlags{NoATime: true},
	}, nil)
	if err != nil {
		t.Fatalf("NewMountNamespace: %v", err)
	}
	defer mntns.DecRef(ctx)
	root := mntns.Root(ctx)
	defer root.DecRef(ctx)
	fd, err := vfsObj.OpenAt(ctx, creds, &vfs.PathOperation{Root: root, Start: root, Path: fspath.Parse("file")}, &vfs.OpenOptions{
		Flags: linux.O_RDWR | linux.O_CREAT | linux.O_EXCL,
		Mode:  0644,
	})
	if err != nil {
		t.Fatalf("OpenAt: %v", err)
	}
	defer fd.DecRef(ctx)
	time.Sleep(2 * time.Millisecond)
	if _, err := fd.PWrite(ctx, usermem.BytesIOSequence([]byte("data")), 0, vfs.WriteOptions{}); err != nil {
		t.Fatalf("PWrite: %v", err)
	}
	stat := func() linux.Statx {
		t.Helper()
		stat, err := fd.Stat(ctx, vfs.StatOptions{Mask: linux.STATX_ATIME | linux.STATX_MTIME})
		if err != nil {
			t.Fatalf("Stat: %v", err)
		}
		return stat
	}
	before := stat()
	if before.Mtime.ToNsec() < before.Atime.ToNsec() {
		t.Fatalf("the write left mtime %d before atime %d", before.Mtime.ToNsec(), before.Atime.ToNsec())
	}
	time.Sleep(2 * time.Millisecond)
	if _, err := fd.PRead(ctx, usermem.BytesIOSequence(make([]byte, 4)), 0, vfs.ReadOptions{}); err != nil {
		t.Fatalf("PRead: %v", err)
	}
	if after := stat(); after.Atime != before.Atime {
		t.Errorf("a read through a noatime mount moved atime from %d to %d", before.Atime.ToNsec(), after.Atime.ToNsec())
	}
}

// RelatimeUpdate follows Linux's relatime_need_update.
func TestRelatimeUpdate(t *testing.T) {
	const day = int64(24 * time.Hour)
	for _, tc := range []struct {
		name                     string
		atime, mtime, ctime, now int64
		want                     bool
	}{
		{"mtime after atime", 10, 20, 5, 30, true},
		{"mtime equals atime", 10, 10, 5, 30, true},
		{"ctime after atime", 10, 5, 20, 30, true},
		{"atime after both", 20, 10, 15, 30, false},
		{"atime a day old", 20, 10, 15, 20 + day, true},
		{"atime almost a day old", 20, 10, 15, 19 + day, false},
	} {
		if got := vfs.RelatimeUpdate(tc.atime, tc.mtime, tc.ctime, tc.now); got != tc.want {
			t.Errorf("%s: RelatimeUpdate(%d, %d, %d, %d) = %t, want %t", tc.name, tc.atime, tc.mtime, tc.ctime, tc.now, got, tc.want)
		}
	}
}
