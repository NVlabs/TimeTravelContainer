// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package tmpfs

import (
	"bytes"
	"io"
	"testing"

	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/fspath"
	"gvisor.dev/gvisor/pkg/sentry/contexttest"
	"gvisor.dev/gvisor/pkg/sentry/kernel/auth"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
	"gvisor.dev/gvisor/pkg/ttcvolume"
	"gvisor.dev/gvisor/pkg/usermem"
)

// A file on a volume that grows over what its object holds past the file's
// size reads zeros there, as on Linux, however it grows. A sandbox that dies
// after writing past the size the volume recorded leaves those bytes in the
// object, and growing the file again, in the next sandbox, showed them.
func TestDiskVolumeGrowthOverAnObjectTailReadsZeros(t *testing.T) {
	ctx := contexttest.RootContext(t)
	creds := auth.CredentialsFromContext(ctx)
	manager, err := ttcvolume.OpenManager(t.TempDir())
	if err != nil {
		t.Fatalf("OpenManager: %v", err)
	}
	repository, err := manager.Create("tail-test")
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
	// mount mounts the volume, as a sandbox does that starts on it.
	mount := func() (context.Context, *vfs.MountNamespace, vfs.VirtualDentry) {
		t.Helper()
		mntns, err := vfsObj.NewMountNamespace(ctx, creds, "", "tmpfs", &vfs.MountOptions{GetFilesystemOptions: opts}, nil)
		if err != nil {
			t.Fatalf("NewMountNamespace: %v", err)
		}
		mctx := vfs.WithMountNamespace(ctx, mntns)
		return mctx, mntns, mntns.Root(mctx)
	}
	open := func(mctx context.Context, root vfs.VirtualDentry, name string, flags uint32) *vfs.FileDescription {
		t.Helper()
		fd, err := vfsObj.OpenAt(mctx, creds, &vfs.PathOperation{Root: root, Start: root, Path: fspath.Parse(name)}, &vfs.OpenOptions{Flags: linux.O_CREAT | linux.O_RDWR | flags, Mode: 0644})
		if err != nil {
			t.Fatalf("open %s: %v", name, err)
		}
		return fd
	}
	const size = 8192
	names := []string{"truncate", "write", "allocate", "append"}

	// The first sandbox writes each file and syncs it.
	mctx, mntns, root := mount()
	inodes := make(map[string]uint64)
	for _, name := range names {
		fd := open(mctx, root, name, 0)
		if _, err := fd.PWrite(mctx, usermem.BytesIOSequence(bytes.Repeat([]byte{'a'}, size)), 0, vfs.WriteOptions{}); err != nil {
			t.Fatalf("pwrite %s: %v", name, err)
		}
		if err := fd.Sync(mctx); err != nil {
			t.Fatalf("fsync %s: %v", name, err)
		}
		inodes[name] = fd.Impl().(*regularFileFD).inode().ino
		fd.DecRef(mctx)
	}
	root.DecRef(mctx)
	mntns.DecRef(mctx)

	// Each object holds 16 KiB past its file, as a write leaves it whose
	// growth the sandbox died before recording.
	for _, name := range names {
		object, _, _, err := repository.OpenDataFile(ttcvolume.MainBranch, inodes[name], true)
		if err != nil {
			t.Fatalf("OpenDataFile %s: %v", name, err)
		}
		_, err = object.WriteAt(bytes.Repeat([]byte{'z'}, 16384), size)
		object.Close()
		if err != nil {
			t.Fatalf("growing the object of %s: %v", name, err)
		}
	}

	// The next sandbox grows each file.
	mctx, mntns, root = mount()
	defer mntns.DecRef(mctx)
	defer root.DecRef(mctx)
	for _, name := range names {
		fd := open(mctx, root, name, 0)
		want := bytes.Repeat([]byte{'a'}, size)
		switch name {
		case "truncate":
			if err := fd.SetStat(mctx, vfs.SetStatOptions{Stat: linux.Statx{Mask: linux.STATX_SIZE, Size: 2 * size}}); err != nil {
				t.Fatalf("truncate: %v", err)
			}
			want = append(want, make([]byte, size)...)
		case "write":
			if _, err := fd.PWrite(mctx, usermem.BytesIOSequence(bytes.Repeat([]byte{'b'}, 4096)), size+4096, vfs.WriteOptions{}); err != nil {
				t.Fatalf("pwrite past the end: %v", err)
			}
			want = append(want, make([]byte, 4096)...)
			want = append(want, bytes.Repeat([]byte{'b'}, 4096)...)
		case "allocate":
			if err := fd.Allocate(mctx, 0, 0, 2*size); err != nil {
				t.Fatalf("fallocate: %v", err)
			}
			want = append(want, make([]byte, size)...)
		case "append":
			// An append overwrites part of the tail, and a truncation then
			// grows the file over the rest.
			appendFD := open(mctx, root, name, linux.O_APPEND)
			if _, err := appendFD.Write(mctx, usermem.BytesIOSequence(bytes.Repeat([]byte{'c'}, 4096)), vfs.WriteOptions{}); err != nil {
				t.Fatalf("append: %v", err)
			}
			appendFD.DecRef(mctx)
			if err := fd.SetStat(mctx, vfs.SetStatOptions{Stat: linux.Statx{Mask: linux.STATX_SIZE, Size: 2 * size}}); err != nil {
				t.Fatalf("truncate after the append: %v", err)
			}
			want = append(want, bytes.Repeat([]byte{'c'}, 4096)...)
			want = append(want, make([]byte, 4096)...)
		}
		got := make([]byte, 32768)
		n, err := fd.PRead(mctx, usermem.BytesIOSequence(got), 0, vfs.ReadOptions{})
		if err != nil && err != io.EOF {
			t.Fatalf("pread %s: %v", name, err)
		}
		got = got[:n]
		if !bytes.Equal(got, want) {
			at := 0
			for at < min(len(got), len(want)) && got[at] == want[at] {
				at++
			}
			t.Errorf("%s: read %d bytes, want %d; they differ from %d: %q, want %q", name, len(got), len(want), at, got[at:min(at+8, len(got))], want[at:min(at+8, len(want))])
		}
		fd.DecRef(mctx)
	}
}
