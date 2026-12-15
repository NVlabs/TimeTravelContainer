// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package tmpfs

import (
	"bytes"
	"io"
	"testing"

	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/fspath"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/safemem"
	"gvisor.dev/gvisor/pkg/sentry/contexttest"
	"gvisor.dev/gvisor/pkg/sentry/kernel/auth"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
	"gvisor.dev/gvisor/pkg/ttcvolume"
	"gvisor.dev/gvisor/pkg/usermem"
)

const punchMode = linux.FALLOC_FL_PUNCH_HOLE | linux.FALLOC_FL_KEEP_SIZE

// fileBytes returns the first n bytes of fd's file.
func fileBytes(ctx context.Context, t *testing.T, fd *vfs.FileDescription, n int) []byte {
	t.Helper()
	got := make([]byte, n)
	m, err := fd.PRead(ctx, usermem.BytesIOSequence(got), 0, vfs.ReadOptions{})
	if err != nil && err != io.EOF {
		t.Fatalf("PRead: %v", err)
	}
	return got[:m]
}

// fileSize returns the size of fd's file.
func fileSize(ctx context.Context, t *testing.T, fd *vfs.FileDescription) uint64 {
	t.Helper()
	stat, err := fd.Stat(ctx, vfs.StatOptions{Mask: linux.STATX_SIZE})
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	return stat.Size
}

// punched returns data with [offset, offset+length) zeroed.
func punched(data []byte, offset, length int) []byte {
	want := bytes.Clone(data)
	clear(want[offset : offset+length])
	return want
}

// A hole frees the pages that it covers whole, zeroes its bytes in the pages
// at its edges, and keeps the file's size, as Linux's tmpfs does.
func TestPunchHole(t *testing.T) {
	ctx := contexttest.Context(t)
	fd, cleanup, err := newFileFD(ctx, 0644)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	defer fd.DecRef(ctx)
	fs := fd.Impl().(*regularFileFD).inode().fs

	data := bytes.Repeat([]byte{0xff}, 4*hostarch.PageSize)
	if n, err := fd.PWrite(ctx, usermem.BytesIOSequence(data), 0, vfs.WriteOptions{}); err != nil || n != int64(len(data)) {
		t.Fatalf("PWrite: n=%d err=%v", n, err)
	}
	// The hole covers page 1 whole and parts of pages 0 and 2.
	const offset, length = 100, 2*hostarch.PageSize + 50
	if err := fd.Allocate(ctx, punchMode, offset, length); err != nil {
		t.Fatalf("punching a hole: %v", err)
	}
	if got := fileSize(ctx, t, fd); got != uint64(len(data)) {
		t.Errorf("the file's size after the punch is %d, want %d", got, len(data))
	}
	if got, want := fileBytes(ctx, t, fd, len(data)), punched(data, offset, length); !bytes.Equal(got, want) {
		t.Errorf("the file's contents after the punch differ from the expected at %d", firstDiff(got, want))
	}
	if got, want := fs.AllocatedBytes(), uint64(3*hostarch.PageSize); got != want {
		t.Errorf("the filesystem holds %d bytes after the punch, want %d", got, want)
	}

	// A hole within one page only zeroes, and one past the file's end
	// changes nothing.
	if err := fd.Allocate(ctx, punchMode, 3*hostarch.PageSize+1, 2); err != nil {
		t.Fatalf("punching a hole within a page: %v", err)
	}
	if err := fd.Allocate(ctx, punchMode, uint64(len(data)), 8*hostarch.PageSize); err != nil {
		t.Fatalf("punching a hole past the end: %v", err)
	}
	want := punched(punched(data, offset, length), 3*hostarch.PageSize+1, 2)
	if got := fileBytes(ctx, t, fd, len(data)); !bytes.Equal(got, want) {
		t.Errorf("the file's contents after the small punches differ from the expected at %d", firstDiff(got, want))
	}
	if got := fileSize(ctx, t, fd); got != uint64(len(data)) {
		t.Errorf("the file's size after a punch past its end is %d, want %d", got, len(data))
	}

	// A punch of everything leaves nothing allocated, and the file writable.
	if err := fd.Allocate(ctx, punchMode, 0, uint64(len(data))); err != nil {
		t.Fatalf("punching the whole file: %v", err)
	}
	if got := fs.AllocatedBytes(); got != 0 {
		t.Errorf("the filesystem holds %d bytes after a punch of the whole file, want 0", got)
	}
	if got := fileBytes(ctx, t, fd, len(data)); !bytes.Equal(got, make([]byte, len(data))) {
		t.Errorf("after a punch of the whole file, byte %d is not zero", firstDiff(got, make([]byte, len(data))))
	}
	if n, err := fd.PWrite(ctx, usermem.BytesIOSequence([]byte("x")), hostarch.PageSize, vfs.WriteOptions{}); err != nil || n != 1 {
		t.Fatalf("PWrite into the hole: n=%d err=%v", n, err)
	}
	if got := fileBytes(ctx, t, fd, len(data)); got[hostarch.PageSize] != 'x' {
		t.Errorf("a write into the hole reads back %q", got[hostarch.PageSize])
	}
}

// After a live fork, a hole leaves the pages that the file shares with the
// fork's other branch as they were: the edges it zeroes are copied first, and
// the pages it frees are only no longer the file's.
func TestPunchHoleKeepsSharedPages(t *testing.T) {
	ctx := contexttest.Context(t)
	fd, cleanup, err := newFileFD(ctx, 0644)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	defer fd.DecRef(ctx)
	rf := fd.Impl().(*regularFileFD).inode().impl.(*regularFile)
	mf := rf.inode.fs.mf

	data := bytes.Repeat([]byte{0xff}, 3*hostarch.PageSize)
	if n, err := fd.PWrite(ctx, usermem.BytesIOSequence(data), 0, vfs.WriteOptions{}); err != nil || n != int64(len(data)) {
		t.Fatalf("PWrite: n=%d err=%v", n, err)
	}
	mustPrepareLiveFork(t, rf, true /* share */)
	// The other branch's references keep the shared pages.
	rf.dataMu.RLock()
	var shared []memmap.FileRange
	for seg := rf.dataSet().FirstSegment(); seg.Ok(); seg = seg.NextSegment() {
		shared = append(shared, seg.FileRange())
	}
	rf.dataMu.RUnlock()
	for _, fr := range shared {
		mf.IncRef(fr, 0)
	}
	defer func() {
		for _, fr := range shared {
			mf.DecRef(fr)
		}
	}()

	const offset, length = 100, hostarch.PageSize + 50
	if err := fd.Allocate(ctx, punchMode, offset, length+hostarch.PageSize); err != nil {
		t.Fatalf("punching a hole: %v", err)
	}
	want := punched(data, offset, length+hostarch.PageSize)
	if got := fileBytes(ctx, t, fd, len(data)); !bytes.Equal(got, want) {
		t.Errorf("the file's contents after the punch differ from the expected at %d", firstDiff(got, want))
	}
	rf.dataMu.RLock()
	cowLeft := rf.cow != nil
	rf.dataMu.RUnlock()
	if cowLeft {
		t.Error("the punch left CoW ranges: its edges were not copied, or its pages not removed")
	}
	for _, fr := range shared {
		ims, err := mf.MapInternal(fr, hostarch.Read)
		if err != nil {
			t.Fatalf("MapInternal(%v): %v", fr, err)
		}
		got := make([]byte, fr.Length())
		if _, err := safemem.CopySeq(safemem.BlockSeqOf(safemem.BlockFromSafeSlice(got)), ims); err != nil {
			t.Fatalf("reading shared pages %v: %v", fr, err)
		}
		if !bytes.Equal(got, bytes.Repeat([]byte{0xff}, len(got))) {
			t.Errorf("the punch changed shared pages %v at %d", fr, firstDiff(got, bytes.Repeat([]byte{0xff}, len(got))))
		}
	}
}

// FALLOC_FL_KEEP_SIZE allocates without growing the file; a later growth
// reads the allocated pages as zeroes.
func TestAllocateKeepSize(t *testing.T) {
	ctx := contexttest.Context(t)
	fd, cleanup, err := newFileFD(ctx, 0644)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	defer fd.DecRef(ctx)
	fs := fd.Impl().(*regularFileFD).inode().fs

	if n, err := fd.PWrite(ctx, usermem.BytesIOSequence([]byte("abc")), 0, vfs.WriteOptions{}); err != nil || n != 3 {
		t.Fatalf("PWrite: n=%d err=%v", n, err)
	}
	if err := fd.Allocate(ctx, linux.FALLOC_FL_KEEP_SIZE, 0, 3*hostarch.PageSize); err != nil {
		t.Fatalf("Allocate with FALLOC_FL_KEEP_SIZE: %v", err)
	}
	if got := fileSize(ctx, t, fd); got != 3 {
		t.Errorf("the file's size after FALLOC_FL_KEEP_SIZE is %d, want 3", got)
	}
	if got, want := fs.AllocatedBytes(), uint64(3*hostarch.PageSize); got != want {
		t.Errorf("the filesystem holds %d bytes after FALLOC_FL_KEEP_SIZE, want %d", got, want)
	}
	if err := fd.SetStat(ctx, vfs.SetStatOptions{Stat: linux.Statx{Mask: linux.STATX_SIZE, Size: 2 * hostarch.PageSize}}); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	want := append([]byte("abc"), make([]byte, 2*hostarch.PageSize-3)...)
	if got := fileBytes(ctx, t, fd, 2*hostarch.PageSize); !bytes.Equal(got, want) {
		t.Errorf("after growing the file over pages it allocated, its contents differ from the expected at %d", firstDiff(got, want))
	}
	// As Linux's, growth keeps the pages allocated past the end, and a
	// shrink frees them.
	if got, want := fs.AllocatedBytes(), uint64(3*hostarch.PageSize); got != want {
		t.Errorf("the filesystem holds %d bytes after the file grew, want %d", got, want)
	}
	if err := fd.SetStat(ctx, vfs.SetStatOptions{Stat: linux.Statx{Mask: linux.STATX_SIZE, Size: hostarch.PageSize}}); err != nil {
		t.Fatalf("truncate: %v", err)
	}
	if got, want := fs.AllocatedBytes(), uint64(hostarch.PageSize); got != want {
		t.Errorf("the filesystem holds %d bytes after the file shrank, want %d", got, want)
	}
}

// tmpfs does what Linux's does: no other modes, and no hole that changes the
// file's size; a write-sealed memfd takes no hole.
func TestAllocateModesAndSeals(t *testing.T) {
	ctx := contexttest.Context(t)
	vfsObj, root, cleanup, err := newTmpfsRoot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	_ = vfsObj
	creds := auth.CredentialsFromContext(ctx)
	fd, err := NewMemfd(ctx, creds, root.Mount(), true /* allowSeals */, "punch")
	if err != nil {
		t.Fatalf("NewMemfd: %v", err)
	}
	defer fd.DecRef(ctx)
	if n, err := fd.PWrite(ctx, usermem.BytesIOSequence(bytes.Repeat([]byte{1}, hostarch.PageSize)), 0, vfs.WriteOptions{}); err != nil || n != hostarch.PageSize {
		t.Fatalf("PWrite: n=%d err=%v", n, err)
	}
	for _, mode := range []uint64{linux.FALLOC_FL_PUNCH_HOLE, linux.FALLOC_FL_ZERO_RANGE, linux.FALLOC_FL_COLLAPSE_RANGE, linux.FALLOC_FL_INSERT_RANGE} {
		if err := fd.Allocate(ctx, mode, 0, hostarch.PageSize); !linuxerr.Equals(linuxerr.EOPNOTSUPP, err) {
			t.Errorf("Allocate with mode %#x = %v, want EOPNOTSUPP", mode, err)
		}
	}
	if err := AddSeals(fd, linux.F_SEAL_GROW); err != nil {
		t.Fatalf("AddSeals(F_SEAL_GROW): %v", err)
	}
	if err := fd.Allocate(ctx, linux.FALLOC_FL_KEEP_SIZE, 0, 2*hostarch.PageSize); !linuxerr.Equals(linuxerr.EPERM, err) {
		t.Errorf("FALLOC_FL_KEEP_SIZE past the end of a grow-sealed file = %v, want EPERM", err)
	}
	if err := fd.Allocate(ctx, linux.FALLOC_FL_KEEP_SIZE, 0, hostarch.PageSize); err != nil {
		t.Errorf("FALLOC_FL_KEEP_SIZE within a grow-sealed file = %v, want success", err)
	}
	if err := AddSeals(fd, linux.F_SEAL_WRITE); err != nil {
		t.Fatalf("AddSeals(F_SEAL_WRITE): %v", err)
	}
	if err := fd.Allocate(ctx, punchMode, 0, hostarch.PageSize); !linuxerr.Equals(linuxerr.EPERM, err) {
		t.Errorf("punching a hole in a write-sealed memfd = %v, want EPERM", err)
	}
	if got := fileBytes(ctx, t, fd, hostarch.PageSize); !bytes.Equal(got, bytes.Repeat([]byte{1}, hostarch.PageSize)) {
		t.Error("a refused punch changed the file")
	}
}

// On a volume, a hole reads as zeroes, and keeps the file's size;
// FALLOC_FL_KEEP_SIZE keeps it too.
func TestDiskVolumePunchHole(t *testing.T) {
	ctx := contexttest.RootContext(t)
	creds := auth.CredentialsFromContext(ctx)
	manager, err := ttcvolume.OpenManager(t.TempDir())
	if err != nil {
		t.Fatalf("OpenManager: %v", err)
	}
	repository, err := manager.Create("punch-hole-test")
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
	pop := &vfs.PathOperation{Root: root, Start: root, Path: fspath.Parse("f")}
	fd, err := vfsObj.OpenAt(ctx, creds, pop, &vfs.OpenOptions{Flags: linux.O_CREAT | linux.O_RDWR, Mode: 0644})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer fd.DecRef(ctx)
	data := bytes.Repeat([]byte{0xff}, 3*hostarch.PageSize)
	if n, err := fd.PWrite(ctx, usermem.BytesIOSequence(data), 0, vfs.WriteOptions{}); err != nil || n != int64(len(data)) {
		t.Fatalf("PWrite: n=%d err=%v", n, err)
	}
	const offset, length = 0x3ff, 0x200 + hostarch.PageSize
	if err := fd.Allocate(ctx, punchMode, offset, length); err != nil {
		t.Fatalf("punching a hole: %v", err)
	}
	if got := fileSize(ctx, t, fd); got != uint64(len(data)) {
		t.Errorf("the file's size after the punch is %d, want %d", got, len(data))
	}
	if got, want := fileBytes(ctx, t, fd, len(data)), punched(data, offset, length); !bytes.Equal(got, want) {
		t.Errorf("the file's contents after the punch differ from the expected at %d", firstDiff(got, want))
	}
	if err := fd.Allocate(ctx, linux.FALLOC_FL_KEEP_SIZE, 0, 8*hostarch.PageSize); err != nil {
		t.Fatalf("Allocate with FALLOC_FL_KEEP_SIZE: %v", err)
	}
	if got := fileSize(ctx, t, fd); got != uint64(len(data)) {
		t.Errorf("the file's size after FALLOC_FL_KEEP_SIZE is %d, want %d", got, len(data))
	}
	if err := fd.Allocate(ctx, 0, 0, 4*hostarch.PageSize); err != nil {
		t.Fatalf("Allocate: %v", err)
	}
	if got := fileSize(ctx, t, fd); got != 4*hostarch.PageSize {
		t.Errorf("the file's size after an allocation past its end is %d, want %d", got, 4*hostarch.PageSize)
	}
}

// firstDiff returns the first index at which a and b differ.
func firstDiff(a, b []byte) int {
	for i := range min(len(a), len(b)) {
		if a[i] != b[i] {
			return i
		}
	}
	return min(len(a), len(b))
}
