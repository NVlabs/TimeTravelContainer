// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package tmpfs

import (
	"bytes"
	"testing"

	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/fspath"
	"gvisor.dev/gvisor/pkg/sentry/contexttest"
	"gvisor.dev/gvisor/pkg/sentry/kernel/auth"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
	"gvisor.dev/gvisor/pkg/ttcvolume"
	"gvisor.dev/gvisor/pkg/usermem"
)

// On a volume, fdatasync(2) and O_DSYNC writes sync the volume's metadata only
// when the file's size or object changed since the file's last sync, as
// Linux's skip timestamps; fsync(2) syncs it every time. A database that
// overwrites its preallocated log and fdatasyncs each commit synced the
// volume's journal for each commit's mtime.
func TestDiskVolumeFdatasyncSkipsTimestamps(t *testing.T) {
	ctx := contexttest.RootContext(t)
	creds := auth.CredentialsFromContext(ctx)
	manager, err := ttcvolume.OpenManager(t.TempDir())
	if err != nil {
		t.Fatalf("OpenManager: %v", err)
	}
	repository, err := manager.Create("fdatasync-test")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	defer repository.Close()
	vfsObj := &vfs.VirtualFilesystem{}
	if err := vfsObj.Init(ctx); err != nil {
		t.Fatalf("VFS init: %v", err)
	}
	vfsObj.MustRegisterFilesystemType("tmpfs", FilesystemType{}, &vfs.RegisterFilesystemTypeOptions{AllowUserMount: true})
	opts := vfs.GetFilesystemOptions{InternalData: FilesystemOpts{DiskVolume: &DiskVolumeOptions{Repository: repository, Branch: ttcvolume.MainBranch}}}
	mntns, err := vfsObj.NewMountNamespace(ctx, creds, "", "tmpfs", &vfs.MountOptions{GetFilesystemOptions: opts}, nil)
	if err != nil {
		t.Fatalf("NewMountNamespace: %v", err)
	}
	defer mntns.DecRef(ctx)
	ctx = vfs.WithMountNamespace(ctx, mntns)
	root := mntns.Root(ctx)
	defer root.DecRef(ctx)
	pop := &vfs.PathOperation{Root: root, Start: root, Path: fspath.Parse("log")}
	open := func(flags uint32) *vfs.FileDescription {
		t.Helper()
		fd, err := vfsObj.OpenAt(ctx, creds, pop, &vfs.OpenOptions{Flags: linux.O_CREAT | linux.O_RDWR | flags, Mode: 0644})
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		return fd
	}
	fd := open(0)
	defer fd.DecRef(ctx)
	rf := fd.Impl().(*regularFileFD).inode().impl.(*regularFile)
	ino := rf.inode.ino

	var want []byte
	write := func(fd *vfs.FileDescription, off int64, n int, b byte) {
		t.Helper()
		data := bytes.Repeat([]byte{b}, n)
		if _, err := fd.PWrite(ctx, usermem.BytesIOSequence(data), off, vfs.WriteOptions{}); err != nil {
			t.Fatalf("pwrite: %v", err)
		}
		if end := int(off) + n; end > len(want) {
			want = append(want, make([]byte, end-len(want))...)
		}
		copy(want[off:], data)
	}
	// coalesced reports whether the file has metadata that no sync has
	// published: what the volume's journal has yet to record.
	coalesced := func() bool { return rf.diskMetadataDirty.Load() != 0 }
	durable := func() bool {
		rf.inode.mu.Lock()
		defer rf.inode.mu.Unlock()
		return rf.diskLayoutIsDurableLocked()
	}
	fdatasync := func(step string, wantCoalesced bool) {
		t.Helper()
		if err := fd.SyncData(ctx); err != nil {
			t.Fatalf("%s: fdatasync: %v", step, err)
		}
		if !durable() {
			t.Errorf("%s: after fdatasync, the file's size and object are not durable", step)
		}
		if got := coalesced(); got != wantCoalesced {
			t.Errorf("%s: after fdatasync, metadata coalesced = %t, want %t", step, got, wantCoalesced)
		}
	}
	checkVolume := func(step string) {
		t.Helper()
		meta, err := repository.Inode(ttcvolume.MainBranch, ino)
		if err != nil {
			t.Fatalf("%s: Inode: %v", step, err)
		}
		if meta.Size != int64(len(want)) {
			t.Errorf("%s: the volume's size is %d, want %d", step, meta.Size, len(want))
		}
		got := make([]byte, len(want))
		if _, err := repository.ReadAt(ttcvolume.MainBranch, ino, got, 0); err != nil {
			t.Fatalf("%s: ReadAt: %v", step, err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s: the volume's bytes differ from those written", step)
		}
	}

	if durable() {
		t.Error("a new file's size and object are durable before any sync")
	}
	write(fd, 0, 64<<10, 'a')
	fdatasync("growing write", false)
	checkVolume("growing write")

	// Overwrites change only timestamps, which fdatasync leaves coalesced.
	write(fd, 8<<10, 8<<10, 'b')
	fdatasync("overwrite", true)
	write(fd, 16<<10, 8<<10, 'c')
	fdatasync("second overwrite", true)
	if err := fd.Sync(ctx); err != nil {
		t.Fatalf("fsync: %v", err)
	}
	if coalesced() {
		t.Error("fsync left metadata coalesced")
	}
	checkVolume("fsync")

	write(fd, 64<<10, 8<<10, 'd')
	if durable() {
		t.Error("after an append, the file's size is durable before a sync")
	}
	fdatasync("append", false)
	checkVolume("append")

	// O_DSYNC writes sync as fdatasync does.
	dsync := open(linux.O_DSYNC)
	defer dsync.DecRef(ctx)
	write(dsync, 0, 8<<10, 'e')
	if !durable() || !coalesced() {
		t.Errorf("after an O_DSYNC overwrite: durable %t, coalesced %t, want true, true", durable(), coalesced())
	}
	write(dsync, 72<<10, 8<<10, 'f')
	if !durable() || coalesced() {
		t.Errorf("after an O_DSYNC append: durable %t, coalesced %t, want true, false", durable(), coalesced())
	}
	checkVolume("O_DSYNC append")

	if err := vfsObj.SetStatAt(ctx, creds, pop, &vfs.SetStatOptions{Stat: linux.Statx{Mask: linux.STATX_SIZE, Size: 32 << 10}}); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	want = want[:32<<10]
	if durable() {
		t.Error("after a truncate, the file's size is durable before a sync")
	}
	fdatasync("truncate", false)
	checkVolume("truncate")

	if err := fd.Allocate(ctx, 0, 0, 48<<10); err != nil {
		t.Fatalf("fallocate: %v", err)
	}
	want = append(want, make([]byte, 16<<10)...)
	if durable() {
		t.Error("after a fallocate, the file's size is durable before a sync")
	}
	fdatasync("fallocate", false)
	checkVolume("fallocate")

	// A copy-on-write gives the file a new object, which the volume's
	// journal must record before fdatasync can skip it again.
	rf.noteDiskLayoutChange()
	if durable() {
		t.Error("after a change of object, the file's object is durable before a sync")
	}
	write(fd, 0, 8<<10, 'g')
	fdatasync("new object", false)
	checkVolume("new object")
}

// A directory's fdatasync(2) leaves the times that a change of its entries
// set for its fsync(2), as a file's leaves its own: SQLite fdatasyncs the
// directory of each journal it creates, whose entry the journal's own sync
// made durable.
func TestDiskVolumeDirectoryFdatasyncSkipsTimes(t *testing.T) {
	ctx := contexttest.RootContext(t)
	creds := auth.CredentialsFromContext(ctx)
	manager, err := ttcvolume.OpenManager(t.TempDir())
	if err != nil {
		t.Fatalf("OpenManager: %v", err)
	}
	repository, err := manager.Create("dir-fdatasync-test")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	defer repository.Close()
	vfsObj := &vfs.VirtualFilesystem{}
	if err := vfsObj.Init(ctx); err != nil {
		t.Fatalf("VFS init: %v", err)
	}
	vfsObj.MustRegisterFilesystemType("tmpfs", FilesystemType{}, &vfs.RegisterFilesystemTypeOptions{AllowUserMount: true})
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
	if err := vfsObj.MkdirAt(ctx, creds, at("d"), &vfs.MkdirOptions{Mode: 0755}); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	const old = int64(1e9)
	if err := vfsObj.SetStatAt(ctx, creds, at("d"), &vfs.SetStatOptions{Stat: linux.Statx{Mask: linux.STATX_MTIME, Mtime: linux.StatxTimestamp{Sec: old / 1e9}}}); err != nil {
		t.Fatalf("utimes: %v", err)
	}
	dir, err := vfsObj.OpenAt(ctx, creds, at("d"), &vfs.OpenOptions{Flags: linux.O_RDONLY | linux.O_DIRECTORY})
	if err != nil {
		t.Fatalf("open d: %v", err)
	}
	defer dir.DecRef(ctx)
	node := dir.Impl().(*directoryFD).inode()
	// published returns the directory's mtime as the volume has it.
	published := func() int64 {
		t.Helper()
		meta, err := repository.Inode(ttcvolume.MainBranch, node.ino)
		if err != nil {
			t.Fatalf("Inode: %v", err)
		}
		return meta.MtimeNsec
	}
	if err := dir.Sync(ctx); err != nil {
		t.Fatalf("fsync d: %v", err)
	}
	if got := published(); got != old {
		t.Fatalf("after fsync, the volume has the directory's mtime %d, want %d", got, old)
	}

	journal, err := vfsObj.OpenAt(ctx, creds, at("d/journal"), &vfs.OpenOptions{Flags: linux.O_CREAT | linux.O_RDWR, Mode: 0644})
	if err != nil {
		t.Fatalf("create d/journal: %v", err)
	}
	defer journal.DecRef(ctx)
	if _, err := journal.PWrite(ctx, usermem.BytesIOSequence([]byte("journal")), 0, vfs.WriteOptions{}); err != nil {
		t.Fatalf("pwrite: %v", err)
	}
	if err := journal.SyncData(ctx); err != nil {
		t.Fatalf("fdatasync d/journal: %v", err)
	}
	mtime := node.mtime.Load()
	if mtime == old {
		t.Fatal("creating a file left its directory's mtime")
	}
	if err := dir.SyncData(ctx); err != nil {
		t.Fatalf("fdatasync d: %v", err)
	}
	if got := published(); got != old {
		t.Errorf("fdatasync of the directory published its mtime %d, want it left at %d", got, old)
	}
	if err := dir.Sync(ctx); err != nil {
		t.Fatalf("fsync d: %v", err)
	}
	if got := published(); got != mtime {
		t.Errorf("after fsync of the directory, the volume has its mtime %d, want %d", got, mtime)
	}
}
