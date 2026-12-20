// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package tmpfs

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/fspath"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/sentry/contexttest"
	"gvisor.dev/gvisor/pkg/sentry/kernel/auth"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
	"gvisor.dev/gvisor/pkg/ttcvolume"
	"gvisor.dev/gvisor/pkg/usermem"
)

// seekCase is an lseek(2) of SEEK_DATA or SEEK_HOLE and what it returns:
// an offset, or ENXIO if want is -1.
type seekCase struct {
	whence int32
	offset int64
	want   int64
}

func whenceName(whence int32) string {
	if whence == linux.SEEK_DATA {
		return "SEEK_DATA"
	}
	return "SEEK_HOLE"
}

// checkSeeks runs cases on fd, and checks that each that succeeds moves fd's
// offset to its result.
func checkSeeks(ctx context.Context, t *testing.T, step string, fd *vfs.FileDescription, cases []seekCase) {
	t.Helper()
	for _, c := range cases {
		got, err := fd.Seek(ctx, c.offset, c.whence)
		if c.want < 0 {
			if !linuxerr.Equals(linuxerr.ENXIO, err) {
				t.Errorf("%s: %s(%d) = %d, %v; want ENXIO", step, whenceName(c.whence), c.offset, got, err)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("%s: %s(%d) = %d, %v; want %d", step, whenceName(c.whence), c.offset, got, err, c.want)
			continue
		}
		if cur, err := fd.Seek(ctx, 0, linux.SEEK_CUR); err != nil || cur != c.want {
			t.Errorf("%s: the offset after %s(%d) is %d, %v; want %d", step, whenceName(c.whence), c.offset, cur, err, c.want)
		}
	}
}

// fileBlocks returns st_blocks of fd's file.
func fileBlocks(ctx context.Context, t *testing.T, fd *vfs.FileDescription) uint64 {
	t.Helper()
	stat, err := fd.Stat(ctx, vfs.StatOptions{Mask: linux.STATX_BLOCKS})
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	return stat.Blocks
}

// sizeStat returns the stat of fd's file for its size alone, as a lock from
// the file's end takes it (see vfs.FileDescription.ComputeLockRange).
func sizeStat(ctx context.Context, t *testing.T, fd *vfs.FileDescription) linux.Statx {
	t.Helper()
	stat, err := fd.Stat(ctx, vfs.StatOptions{Mask: linux.STATX_SIZE})
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if stat.Mask&linux.STATX_SIZE == 0 {
		t.Errorf("a stat for the size has mask %#x, without STATX_SIZE", stat.Mask)
	}
	return stat
}

// pathStat returns the stat(2) by path, for mask, of the file "f" at the root
// of ctx's mount namespace, as newDiskVolumeFileFD makes it, in fd's
// VFS.
func pathStat(ctx context.Context, t *testing.T, fd *vfs.FileDescription, mask uint32) linux.Statx {
	t.Helper()
	root := vfs.MountNamespaceFromContext(ctx).Root(ctx)
	defer root.DecRef(ctx)
	pop := &vfs.PathOperation{Root: root, Start: root, Path: fspath.Parse("f")}
	stat, err := fd.Mount().Filesystem().VirtualFilesystem().StatAt(ctx, auth.CredentialsFromContext(ctx), pop, &vfs.StatOptions{Mask: mask})
	if err != nil {
		t.Fatalf("StatAt: %v", err)
	}
	return stat
}

// checkDataPages checks that rf's count of its data's pages is the count.
func checkDataPages(t *testing.T, step string, rf *regularFile) {
	t.Helper()
	rf.dataMu.RLock()
	want := rf.dataSet().Span() >> hostarch.PageShift
	rf.dataMu.RUnlock()
	if got := rf.dataPages.Load(); got != want {
		t.Errorf("%s: dataPages = %d, but data has %d pages", step, got, want)
	}
}

func pwriteAt(ctx context.Context, t *testing.T, fd *vfs.FileDescription, data []byte, offset int64) {
	t.Helper()
	if n, err := fd.PWrite(ctx, usermem.BytesIOSequence(data), offset, vfs.WriteOptions{}); err != nil || n != int64(len(data)) {
		t.Fatalf("PWrite(%d bytes at %d): n=%d err=%v", len(data), offset, n, err)
	}
}

func truncateTo(ctx context.Context, t *testing.T, fd *vfs.FileDescription, size uint64) {
	t.Helper()
	if err := fd.SetStat(ctx, vfs.SetStatOptions{Stat: linux.Statx{Mask: linux.STATX_SIZE, Size: size}}); err != nil {
		t.Fatalf("truncating to %d: %v", size, err)
	}
}

// A file in memory: its pages are its data, its other offsets below its size
// its holes, and its pages its st_blocks, as Linux's tmpfs.
func TestSeekDataHole(t *testing.T) {
	ctx := contexttest.Context(t)
	fd, cleanup, err := newFileFD(ctx, 0644)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	defer fd.DecRef(ctx)
	rf := fd.Impl().(*regularFileFD).inode().impl.(*regularFile)
	const ps = hostarch.PageSize

	// An empty file has neither data nor holes.
	checkSeeks(ctx, t, "empty", fd, []seekCase{
		{linux.SEEK_DATA, 0, -1},
		{linux.SEEK_HOLE, 0, -1},
		{linux.SEEK_DATA, -1, -1},
	})
	if got := fileBlocks(ctx, t, fd); got != 0 {
		t.Errorf("an empty file has %d blocks, want 0", got)
	}

	// Data in pages 0 and 3; the file ends in page 5.
	pwriteAt(ctx, t, fd, bytes.Repeat([]byte{1}, ps), 0)
	pwriteAt(ctx, t, fd, []byte{3}, 3*ps+10)
	truncateTo(ctx, t, fd, 5*ps+100)
	checkDataPages(t, "written", rf)
	checkSeeks(ctx, t, "written", fd, []seekCase{
		{linux.SEEK_DATA, 0, 0},
		{linux.SEEK_DATA, 100, 100},
		{linux.SEEK_HOLE, 0, ps},
		{linux.SEEK_HOLE, ps - 1, ps},
		{linux.SEEK_DATA, ps, 3 * ps},
		{linux.SEEK_HOLE, ps + 5, ps + 5},
		{linux.SEEK_DATA, 3*ps + 4000, 3*ps + 4000},
		{linux.SEEK_HOLE, 3 * ps, 4 * ps},
		{linux.SEEK_DATA, 4 * ps, -1},
		{linux.SEEK_HOLE, 5 * ps, 5 * ps},
		{linux.SEEK_DATA, 5*ps + 100, -1},
		{linux.SEEK_HOLE, 5*ps + 100, -1},
		{linux.SEEK_HOLE, 1 << 40, -1},
	})
	if got, want := fileBlocks(ctx, t, fd), uint64(2*ps/512); got != want {
		t.Errorf("a file with 2 pages of data has %d blocks, want %d", got, want)
	}
	// A file in memory has its blocks without asking the host, and a stat
	// for anything has them, as Linux's tmpfs fills every field.
	if stat := sizeStat(ctx, t, fd); stat.Mask&linux.STATX_BLOCKS == 0 || stat.Blocks != uint64(2*ps/512) {
		t.Errorf("a stat for the size: mask %#x, %d blocks, want STATX_BLOCKS and %d", stat.Mask, stat.Blocks, 2*ps/512)
	}

	// Filling the hole joins the data: the hole starts after page 3.
	pwriteAt(ctx, t, fd, bytes.Repeat([]byte{2}, 2*ps), ps)
	checkDataPages(t, "filled", rf)
	checkSeeks(ctx, t, "filled", fd, []seekCase{
		{linux.SEEK_HOLE, 0, 4 * ps},
		{linux.SEEK_DATA, 4 * ps, -1},
	})

	// A punched page is a hole again, and no block.
	if err := fd.Allocate(ctx, punchMode, 0, ps); err != nil {
		t.Fatalf("punching page 0: %v", err)
	}
	checkDataPages(t, "punched", rf)
	checkSeeks(ctx, t, "punched", fd, []seekCase{
		{linux.SEEK_DATA, 0, ps},
		{linux.SEEK_HOLE, 0, 0},
	})
	if got, want := fileBlocks(ctx, t, fd), uint64(3*ps/512); got != want {
		t.Errorf("after the punch: %d blocks, want %d", got, want)
	}

	// Pages allocated past the end count as blocks, as Linux's, but are not
	// data that SEEK_DATA finds.
	if err := fd.Allocate(ctx, linux.FALLOC_FL_KEEP_SIZE, 6*ps, 2*ps); err != nil {
		t.Fatalf("Allocate with FALLOC_FL_KEEP_SIZE: %v", err)
	}
	checkDataPages(t, "preallocated", rf)
	if got, want := fileBlocks(ctx, t, fd), uint64(5*ps/512); got != want {
		t.Errorf("after preallocation: %d blocks, want %d", got, want)
	}
	checkSeeks(ctx, t, "preallocated", fd, []seekCase{
		{linux.SEEK_DATA, 4 * ps, -1},
		{linux.SEEK_HOLE, 3 * ps, 4 * ps},
	})

	// Truncation frees the pages past the new end.
	truncateTo(ctx, t, fd, 2*ps)
	checkDataPages(t, "truncated", rf)
	if got, want := fileBlocks(ctx, t, fd), uint64(ps/512); got != want {
		t.Errorf("after truncation: %d blocks, want %d", got, want)
	}
	checkSeeks(ctx, t, "truncated", fd, []seekCase{
		{linux.SEEK_DATA, 0, ps},
		{linux.SEEK_HOLE, ps, 2 * ps},
		{linux.SEEK_HOLE, 2 * ps, -1},
	})

	// A mapping's fault allocates pages: the one it needs, and those around
	// it up to the fault-around alignment and the file's end.
	truncateTo(ctx, t, fd, 8*ps)
	required := memmap.MappableRange{Start: 6 * ps, End: 7 * ps}
	if _, err := rf.Translate(ctx, required, required, hostarch.Write); err != nil {
		t.Fatalf("Translate: %v", err)
	}
	checkDataPages(t, "faulted", rf)
	checkSeeks(ctx, t, "faulted", fd, []seekCase{
		{linux.SEEK_DATA, 6 * ps, 6 * ps},
		{linux.SEEK_HOLE, 6 * ps, 8 * ps},
	})
	if got, want := fileBlocks(ctx, t, fd), rf.dataPages.Load()*blocksPerPage; got != want || got < 2*blocksPerPage {
		t.Errorf("after the fault: %d blocks, want %d (at least 2 pages)", got, want)
	}
}

// newDiskVolumeFileFD returns a description of a new file of a tmpfs on a
// new volume, the context to use it in, and the function that releases them.
func newDiskVolumeFileFD(t *testing.T, name string) (context.Context, *vfs.FileDescription, func()) {
	t.Helper()
	ctx := contexttest.RootContext(t)
	creds := auth.CredentialsFromContext(ctx)
	manager, err := ttcvolume.OpenManager(t.TempDir())
	if err != nil {
		t.Fatalf("OpenManager: %v", err)
	}
	repository, err := manager.Create(name)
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
	pop := &vfs.PathOperation{Root: root, Start: root, Path: fspath.Parse("f")}
	fd, err := vfsObj.OpenAt(ctx, creds, pop, &vfs.OpenOptions{Flags: linux.O_CREAT | linux.O_RDWR, Mode: 0644})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	return ctx, fd, func() {
		fd.DecRef(ctx)
		root.DecRef(ctx)
		mntns.DecRef(ctx)
		repository.Close()
	}
}

// hostHasHoles returns whether files in dir can have holes that lseek(2)
// finds.
func hostHasHoles(t *testing.T, dir string) bool {
	t.Helper()
	f, err := os.Create(filepath.Join(dir, "holes"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteAt([]byte{1}, 1<<20); err != nil {
		t.Fatal(err)
	}
	off, err := unix.Seek(int(f.Fd()), 0, unix.SEEK_HOLE)
	return err == nil && off == 0
}

// A volume file's data and holes, and blocks, are its host object's, bounded
// by the file's size.
func TestDiskVolumeSeekDataHole(t *testing.T) {
	if !hostHasHoles(t, t.TempDir()) {
		t.Skip("the host's temporary file system has no holes")
	}
	ctx, fd, release := newDiskVolumeFileFD(t, "seek-data-test")
	defer release()
	rf := fd.Impl().(*regularFileFD).inode().impl.(*regularFile)
	const mib = 1 << 20

	checkSeeks(ctx, t, "empty", fd, []seekCase{
		{linux.SEEK_DATA, 0, -1},
		{linux.SEEK_HOLE, 0, -1},
	})
	// A file written from its start has no holes: the blocks that its size
	// spans, which the first stat finds the object's are.
	pwriteAt(ctx, t, fd, bytes.Repeat([]byte{1}, 64<<10), 0)
	if got, want := fileBlocks(ctx, t, fd), uint64((64<<10)/512); got != want {
		t.Errorf("a file of 64 KiB written from its start has %d blocks, want %d", got, want)
	}
	if got := rf.diskBlocks.Load(); got != diskBlocksDense {
		t.Errorf("after a stat of a file written from its start, diskBlocks = %d, want dense", got)
	}
	// A write past its end may leave a hole.
	pwriteAt(ctx, t, fd, bytes.Repeat([]byte{2}, 64<<10), mib)
	if got := rf.diskBlocks.Load(); got != diskBlocksHost {
		t.Errorf("after a write past the end, diskBlocks = %d, want the host's", got)
	}
	truncateTo(ctx, t, fd, 3*mib)
	checkSeeks(ctx, t, "written", fd, []seekCase{
		{linux.SEEK_DATA, 0, 0},
		{linux.SEEK_HOLE, 0, 64 << 10},
		{linux.SEEK_DATA, 64 << 10, mib},
		{linux.SEEK_HOLE, mib, mib + 64<<10},
		{linux.SEEK_DATA, mib + 64<<10, -1},
		{linux.SEEK_HOLE, 2 * mib, 2 * mib},
		{linux.SEEK_DATA, 3 * mib, -1},
		{linux.SEEK_HOLE, 3 * mib, -1},
	})
	// The writes left the file's descriptor of its object open: the blocks
	// are the object's, far fewer than its size spans.
	if got := fileBlocks(ctx, t, fd); got < 2*(64<<10)/512 || got >= 3*mib/512 {
		t.Errorf("a 3 MiB file with 128 KiB of data has %d blocks", got)
	}
	// A stat for the size alone, as a lock from the file's end takes, has
	// no blocks rather than ask the host for them.
	stat := sizeStat(ctx, t, fd)
	st := pathStat(ctx, t, fd, linux.STATX_SIZE)
	if stat.Size != 3*mib || stat.Mask&linux.STATX_BLOCKS != 0 || stat.Blocks != 0 {
		t.Errorf("fstat for the size: size %d, mask %#x, %d blocks; want %d, no STATX_BLOCKS, none", stat.Size, stat.Mask, stat.Blocks, 3*mib)
	}
	if st.Size != 3*mib || st.Mask&linux.STATX_BLOCKS != 0 || st.Blocks != 0 {
		t.Errorf("stat by path for the size: size %d, mask %#x, %d blocks; want %d, no STATX_BLOCKS, none", st.Size, st.Mask, st.Blocks, 3*mib)
	}
	// Without it, a stat(2) by path does not open the object: the size's
	// pages.
	rf.invalidateDiskIO()
	st = pathStat(ctx, t, fd, linux.STATX_BASIC_STATS)
	if want := uint64(3 * mib / 512); st.Blocks != want || st.Mask&linux.STATX_BLOCKS == 0 {
		t.Errorf("stat by path without an open descriptor: mask %#x, %d blocks, want STATX_BLOCKS and %d", st.Mask, st.Blocks, want)
	}
	// fstat(2) opens it, as a read would, for a file that may have holes...
	if got := fileBlocks(ctx, t, fd); got >= 3*mib/512 {
		t.Errorf("fstat without an open descriptor: %d blocks, want the object's", got)
	}
	// ... and for a large one that the Sentry has not looked at, as a fork
	// or a restore leaves it.
	rf.invalidateDiskIO()
	rf.diskBlocks.Store(diskBlocksUnknown)
	if got := fileBlocks(ctx, t, fd); got >= 3*mib/512 {
		t.Errorf("fstat of a file not looked at: %d blocks, want the object's", got)
	}
	if got := rf.diskBlocks.Load(); got != diskBlocksHost {
		t.Errorf("after an fstat found holes, diskBlocks = %d, want the host's", got)
	}
	// SEEK_DATA opens it, as a read does.
	rf.invalidateDiskIO()
	checkSeeks(ctx, t, "reopened", fd, []seekCase{
		{linux.SEEK_DATA, 64 << 10, mib},
	})
	if _, ok := rf.hostBlocks(); !ok {
		t.Error("SEEK_DATA left no descriptor open")
	}

	// A punched range is a hole; the file's size ends the last one.
	if err := fd.Allocate(ctx, punchMode, 0, 64<<10); err != nil {
		t.Fatalf("punching: %v", err)
	}
	truncateTo(ctx, t, fd, mib+4096)
	checkSeeks(ctx, t, "punched and truncated", fd, []seekCase{
		{linux.SEEK_DATA, 0, mib},
		{linux.SEEK_HOLE, mib, mib + 4096},
		{linux.SEEK_DATA, mib + 4096, -1},
	})
}
