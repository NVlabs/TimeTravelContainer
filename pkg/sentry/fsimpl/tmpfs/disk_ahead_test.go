// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package tmpfs

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/fspath"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/sentry/contexttest"
	"gvisor.dev/gvisor/pkg/sentry/kernel/auth"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
	"gvisor.dev/gvisor/pkg/ttcvolume"
	"gvisor.dev/gvisor/pkg/usermem"
)

// diskAheadVolume is a tmpfs on a new volume, for tests of writing ahead.
type diskAheadVolume struct {
	t          *testing.T
	ctx        context.Context
	vfsObj     *vfs.VirtualFilesystem
	creds      *auth.Credentials
	root       vfs.VirtualDentry
	repository *ttcvolume.Repository
}

// newDiskAheadVolume mounts a tmpfs on a new volume, or skips the test if
// the host's temporary file system is not one that volumes write ahead on.
func newDiskAheadVolume(t *testing.T) *diskAheadVolume {
	t.Helper()
	dir := t.TempDir()
	probe, err := os.Create(filepath.Join(dir, "probe"))
	if err != nil {
		t.Fatal(err)
	}
	writesAhead := hostFileWritesAhead(int(probe.Fd()))
	probe.Close()
	if !writesAhead {
		t.Skip("volumes write no zeros ahead on the host's temporary file system")
	}
	ctx := contexttest.RootContext(t)
	creds := auth.CredentialsFromContext(ctx)
	manager, err := ttcvolume.OpenManager(filepath.Join(dir, "volumes"))
	if err != nil {
		t.Fatalf("OpenManager: %v", err)
	}
	repository, err := manager.Create("ahead-test")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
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
	ctx = vfs.WithMountNamespace(ctx, mntns)
	root := mntns.Root(ctx)
	t.Cleanup(func() {
		root.DecRef(ctx)
		mntns.DecRef(ctx)
		repository.Close()
	})
	return &diskAheadVolume{t: t, ctx: ctx, vfsObj: vfsObj, creds: creds, root: root, repository: repository}
}

// open opens the volume's file name, creating it.
func (v *diskAheadVolume) open(name string, flags uint32) *vfs.FileDescription {
	v.t.Helper()
	fd, err := v.vfsObj.OpenAt(v.ctx, v.creds, &vfs.PathOperation{Root: v.root, Start: v.root, Path: fspath.Parse(name)}, &vfs.OpenOptions{Flags: linux.O_CREAT | linux.O_RDWR | flags, Mode: 0644})
	if err != nil {
		v.t.Fatalf("open %s: %v", name, err)
	}
	return fd
}

// appendSync appends a page of b to the file of fd and syncs it.
func (v *diskAheadVolume) appendSync(fd *vfs.FileDescription, b byte) {
	v.t.Helper()
	rf := fd.Impl().(*regularFileFD).inode().impl.(*regularFile)
	pwriteAt(v.ctx, v.t, fd, bytes.Repeat([]byte{b}, hostarch.PageSize), int64(rf.size.Load()))
	if err := fd.Sync(v.ctx); err != nil {
		v.t.Fatalf("fsync: %v", err)
	}
}

// objectSize returns the size of the host object of the file of fd.
func (v *diskAheadVolume) objectSize(fd *vfs.FileDescription) int64 {
	v.t.Helper()
	object, _, _, err := v.repository.OpenDataFile(ttcvolume.MainBranch, fd.Impl().(*regularFileFD).inode().ino, false)
	if err != nil {
		v.t.Fatalf("OpenDataFile: %v", err)
	}
	defer object.Close()
	info, err := object.Stat()
	if err != nil {
		v.t.Fatalf("stat of the object: %v", err)
	}
	return info.Size()
}

// checkContents checks that the file of fd holds want, and nothing past it.
func (v *diskAheadVolume) checkContents(fd *vfs.FileDescription, want []byte) {
	v.t.Helper()
	got := make([]byte, len(want)+hostarch.PageSize)
	n, err := fd.PRead(v.ctx, usermem.BytesIOSequence(got), 0, vfs.ReadOptions{})
	if err != nil && err != io.EOF {
		v.t.Fatalf("pread: %v", err)
	}
	if !bytes.Equal(got[:n], want) {
		v.t.Fatalf("the file reads %d bytes, want %d of %q...", n, len(want), want[:1])
	}
}

// A description that appends to its file and syncs it, as a program does its
// log, writes zeros past the file's size to its object from its third such
// sync on, which the syncs of the appends over them then need not commit
// the host's journal for. Nothing shows them: reads and stat(2) show the
// file, and the description's release cuts them off.
func TestDiskVolumeAppendSyncsWriteAhead(t *testing.T) {
	v := newDiskAheadVolume(t)
	fd := v.open("log", 0)
	rf := fd.Impl().(*regularFileFD).inode().impl.(*regularFile)
	var want []byte
	appendSync := func(b byte) {
		t.Helper()
		v.appendSync(fd, b)
		want = append(want, bytes.Repeat([]byte{b}, hostarch.PageSize)...)
	}

	// A file written and synced once or twice, as most that are synced,
	// has no zeros written ahead.
	appendSync('a')
	appendSync('b')
	if got := v.objectSize(fd); got != 2*hostarch.PageSize {
		t.Fatalf("after two syncs, the object holds %d bytes, want the file's %d", got, 2*hostarch.PageSize)
	}
	appendSync('c')
	firstEnd := int64(3*hostarch.PageSize + diskAheadMin)
	if got := v.objectSize(fd); got != firstEnd {
		t.Fatalf("after the third sync, the object holds %d bytes, want %d", got, firstEnd)
	}
	appendSync('d')
	if got := v.objectSize(fd); got != firstEnd {
		t.Fatalf("an append over the zeros made the object %d bytes, want %d", got, firstEnd)
	}
	v.checkContents(fd, want)
	stat, err := fd.Stat(v.ctx, vfs.StatOptions{Mask: linux.STATX_SIZE | linux.STATX_BLOCKS})
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if stat.Size != uint64(len(want)) {
		t.Errorf("stat shows %d bytes, want %d", stat.Size, len(want))
	}
	// The object's blocks, of a file that may have holes, are the file's,
	// without the zeros past its size. XFS shows the blocks that it
	// allocated past the object's end besides.
	rf.noteDiskBlocksChange()
	var fsStat unix.Statfs_t
	if err := unix.Statfs(t.TempDir(), &fsStat); err == nil && fsStat.Type == unix.EXT4_SUPER_MAGIC {
		if got, want := fileBlocks(v.ctx, t, fd), uint64(len(want)/512); got != want {
			t.Errorf("stat shows %d blocks, want the file's %d", got, want)
		}
	}

	// The appends that outgrow the zeros write twice as many ahead.
	for len(want) <= int(firstEnd) {
		appendSync('e')
	}
	if got, want := v.objectSize(fd), int64(len(want)+2*diskAheadMin); got != want {
		t.Fatalf("after the appends outgrew the zeros, the object holds %d bytes, want %d", got, want)
	}
	v.checkContents(fd, want)

	// The description's release cuts the zeros off.
	reader := v.open("log", linux.O_RDONLY)
	defer reader.DecRef(v.ctx)
	fd.DecRef(v.ctx)
	if got := v.objectSize(reader); got != int64(len(want)) {
		t.Fatalf("after the release, the object holds %d bytes, want the file's %d", got, len(want))
	}
	if rf.diskAheadObject != "" || rf.diskAheadEnd.Load() != 0 {
		t.Errorf("after the release, the file has zeros ahead in %q to %d", rf.diskAheadObject, rf.diskAheadEnd.Load())
	}
	v.checkContents(reader, want)
}

// Writes with O_DSYNC write ahead as syncs do, and a truncation, which cuts
// the object to the file's new size, forgets the zeros.
func TestDiskVolumeSynchronizedAppendsWriteAhead(t *testing.T) {
	v := newDiskAheadVolume(t)
	fd := v.open("log", linux.O_DSYNC|linux.O_APPEND)
	defer fd.DecRef(v.ctx)
	rf := fd.Impl().(*regularFileFD).inode().impl.(*regularFile)
	for i := 0; i < 3; i++ {
		if _, err := fd.Write(v.ctx, usermem.BytesIOSequence(bytes.Repeat([]byte{'a'}, 100)), vfs.WriteOptions{}); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	end, _ := hostarch.PageRoundUp(uint64(300 + diskAheadMin))
	if got := v.objectSize(fd); got != int64(end) {
		t.Fatalf("after three synchronized appends, the object holds %d bytes, want %d", got, end)
	}
	v.checkContents(fd, bytes.Repeat([]byte{'a'}, 300))
	truncateTo(v.ctx, t, fd, 200)
	if got := v.objectSize(fd); got != 200 {
		t.Fatalf("after a truncation, the object holds %d bytes, want 200", got)
	}
	if rf.diskAheadObject != "" || rf.diskAheadEnd.Load() != 0 || rf.diskAheadChunk != 0 {
		t.Errorf("after a truncation, the file has zeros ahead in %q to %d, next %d", rf.diskAheadObject, rf.diskAheadEnd.Load(), rf.diskAheadChunk)
	}
	// The file grows over what the zeros were, and reads zeros there.
	truncateTo(v.ctx, t, fd, 400)
	v.checkContents(fd, append(bytes.Repeat([]byte{'a'}, 200), make([]byte, 200)...))
}

// A capture cuts the zeros off the objects that it seals, which the
// description that wrote them then has no zeros to cut off.
func TestDiskVolumeCaptureTrimsWriteAhead(t *testing.T) {
	v := newDiskAheadVolume(t)
	fd := v.open("log", 0)
	rf := fd.Impl().(*regularFileFD).inode().impl.(*regularFile)
	for i := 0; i < 3; i++ {
		v.appendSync(fd, 'a')
	}
	if got := v.objectSize(fd); got <= 3*hostarch.PageSize {
		t.Fatalf("after three syncs, the object holds %d bytes, want zeros past the file's %d", got, 3*hostarch.PageSize)
	}
	// What PrepareSave does before the capture.
	rf.inode.fs.trimDiskAhead()
	if got := v.objectSize(fd); got != 3*hostarch.PageSize {
		t.Fatalf("after the capture's trim, the object holds %d bytes, want the file's %d", got, 3*hostarch.PageSize)
	}
	rf.inode.fs.diskAheadMu.Lock()
	files := len(rf.inode.fs.diskAheadFiles)
	rf.inode.fs.diskAheadMu.Unlock()
	if files != 0 || rf.diskAheadOwner != nil {
		t.Errorf("after the capture's trim, %d files have zeros ahead; the file's owner is %p", files, rf.diskAheadOwner)
	}
	// The next sync after growth writes ahead again.
	v.appendSync(fd, 'b')
	if got := v.objectSize(fd); got <= 4*hostarch.PageSize {
		t.Fatalf("after the next sync, the object holds %d bytes, want zeros past the file's %d", got, 4*hostarch.PageSize)
	}
	fd.DecRef(v.ctx)
	if rf.diskAheadObject != "" {
		t.Errorf("after the release, the file has zeros ahead in %q", rf.diskAheadObject)
	}
}
