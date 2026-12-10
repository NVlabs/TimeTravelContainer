// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package tmpfs

import (
	"encoding/binary"
	"fmt"
	"slices"
	"testing"

	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/fspath"
	"gvisor.dev/gvisor/pkg/sentry/contexttest"
	"gvisor.dev/gvisor/pkg/sentry/kernel/auth"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
	"gvisor.dev/gvisor/pkg/ttcvolume"
)

// aclXattr returns a POSIX ACL as Linux's xattr interface has it, of entries
// of a tag, permissions and an ID.
func aclXattr(entries ...[3]uint32) string {
	b := binary.LittleEndian.AppendUint32(nil, linux.POSIX_ACL_XATTR_VERSION)
	for _, entry := range entries {
		b = binary.LittleEndian.AppendUint16(b, uint16(entry[0]))
		b = binary.LittleEndian.AppendUint16(b, uint16(entry[1]))
		b = binary.LittleEndian.AppendUint32(b, entry[2])
	}
	return string(b)
}

// aclState is what a path's stat and xattrs say of its ACLs.
type aclState struct {
	mode    uint16
	access  string
	def     string
	listed  []string
	missing bool
}

func (s aclState) String() string {
	if s.missing {
		return "missing"
	}
	return fmt.Sprintf("{mode %#o, access ACL %q, default ACL %q, listed %q}", s.mode, s.access, s.def, s.listed)
}

// TestDiskVolumePosixACLsPersist: a volume's POSIX ACLs are in its inodes'
// records, so a filesystem that loads them, as one does after a rehydration,
// a fork, a restart or a restore, has them. They were only in memory, and all
// of those lost them, and the mode that an access ACL gave a file. A file
// that a directory held before it had a default ACL does not inherit it when
// it is loaded.
func TestDiskVolumePosixACLsPersist(t *testing.T) {
	ctx := contexttest.RootContext(t)
	creds := auth.CredentialsFromContext(ctx)
	manager, err := ttcvolume.OpenManager(t.TempDir())
	if err != nil {
		t.Fatalf("OpenManager: %v", err)
	}
	repository, err := manager.Create("acl-test")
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

	access := aclXattr(
		[3]uint32{linux.ACL_USER_OBJ, 6, linux.ACL_UNDEFINED_ID},
		[3]uint32{linux.ACL_USER, 4, 1000},
		[3]uint32{linux.ACL_GROUP_OBJ, 4, linux.ACL_UNDEFINED_ID},
		[3]uint32{linux.ACL_GROUP, 6, 2000},
		[3]uint32{linux.ACL_MASK, 6, linux.ACL_UNDEFINED_ID},
		[3]uint32{linux.ACL_OTHER, 0, linux.ACL_UNDEFINED_ID})
	def := aclXattr(
		[3]uint32{linux.ACL_USER_OBJ, 7, linux.ACL_UNDEFINED_ID},
		[3]uint32{linux.ACL_USER, 7, 1000},
		[3]uint32{linux.ACL_GROUP_OBJ, 5, linux.ACL_UNDEFINED_ID},
		[3]uint32{linux.ACL_MASK, 7, linux.ACL_UNDEFINED_ID},
		[3]uint32{linux.ACL_OTHER, 5, linux.ACL_UNDEFINED_ID})
	paths := []string{"f", "chmodded", "removed", "d", "d/before", "d/child", "d/sub", "d/fifo"}

	// state describes the paths in the filesystem of mntns.
	state := func(mntns *vfs.MountNamespace) map[string]aclState {
		root := mntns.Root(ctx)
		defer root.DecRef(ctx)
		states := make(map[string]aclState)
		for _, path := range paths {
			pop := &vfs.PathOperation{Root: root, Start: root, Path: fspath.Parse(path)}
			stat, err := vfsObj.StatAt(ctx, creds, pop, &vfs.StatOptions{Mask: linux.STATX_MODE})
			if err != nil {
				states[path] = aclState{missing: true}
				continue
			}
			get := func(name string) string {
				value, err := vfsObj.GetXattrAt(ctx, creds, pop, &vfs.GetXattrOptions{Name: name, Size: linux.XATTR_SIZE_MAX})
				if linuxerr.Equals(linuxerr.ENODATA, err) {
					return "-"
				}
				if err != nil {
					t.Fatalf("getxattr(%q, %q): %v", path, name, err)
				}
				return value
			}
			listed, err := vfsObj.ListXattrAt(ctx, creds, pop, linux.XATTR_LIST_MAX)
			if err != nil {
				t.Fatalf("listxattr(%q): %v", path, err)
			}
			slices.Sort(listed)
			states[path] = aclState{
				mode:   stat.Mode &^ linux.S_IFMT,
				access: get(linux.XATTR_NAME_POSIX_ACL_ACCESS),
				def:    get(linux.XATTR_NAME_POSIX_ACL_DEFAULT),
				listed: listed,
			}
		}
		return states
	}

	mntns, err := vfsObj.NewMountNamespace(ctx, creds, "", "tmpfs", &vfs.MountOptions{GetFilesystemOptions: opts}, nil)
	if err != nil {
		t.Fatalf("NewMountNamespace: %v", err)
	}
	root := mntns.Root(ctx)
	pop := func(path string) *vfs.PathOperation {
		return &vfs.PathOperation{Root: root, Start: root, Path: fspath.Parse(path)}
	}
	create := func(path string, mode linux.FileMode) {
		fd, err := vfsObj.OpenAt(ctx, creds, pop(path), &vfs.OpenOptions{Flags: linux.O_CREAT | linux.O_EXCL | linux.O_RDWR, Mode: mode})
		if err != nil {
			t.Fatalf("create %q: %v", path, err)
		}
		fd.DecRef(ctx)
	}
	setxattr := func(path, name, value string) {
		if err := vfsObj.SetXattrAt(ctx, creds, pop(path), &vfs.SetXattrOptions{Name: name, Value: value}); err != nil {
			t.Fatalf("setxattr(%q, %q): %v", path, name, err)
		}
	}
	mkdir := func(path string) {
		if err := vfsObj.MkdirAt(ctx, creds, pop(path), &vfs.MkdirOptions{Mode: 0755}); err != nil {
			t.Fatalf("mkdir %q: %v", path, err)
		}
	}
	for _, path := range []string{"f", "chmodded", "removed"} {
		create(path, 0640)
		setxattr(path, linux.XATTR_NAME_POSIX_ACL_ACCESS, access)
	}
	setxattr("f", "user.plain", "kept")
	// chmod sets the ACL's mask, as Linux's posix_acl_chmod() does.
	if err := vfsObj.SetStatAt(ctx, creds, pop("chmodded"), &vfs.SetStatOptions{Stat: linux.Statx{Mask: linux.STATX_MODE, Mode: 0600}}); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	if err := vfsObj.RemoveXattrAt(ctx, creds, pop("removed"), linux.XATTR_NAME_POSIX_ACL_ACCESS); err != nil {
		t.Fatalf("removexattr: %v", err)
	}
	mkdir("d")
	create("d/before", 0644)
	setxattr("d", linux.XATTR_NAME_POSIX_ACL_DEFAULT, def)
	create("d/child", 0644)
	mkdir("d/sub")
	if err := vfsObj.MknodAt(ctx, creds, pop("d/fifo"), &vfs.MknodOptions{Mode: linux.S_IFIFO | 0644}); err != nil {
		t.Fatalf("mknod: %v", err)
	}
	want := state(mntns)
	root.DecRef(ctx)
	mntns.DecRef(ctx)

	if got := want["f"]; got.mode != 0660 || got.access != access || got.def != "-" ||
		!slices.Equal(got.listed, []string{linux.XATTR_NAME_POSIX_ACL_ACCESS, "user.plain"}) {
		t.Fatalf("before the reload, f is %v, want mode 0660, the access ACL set, and its name and user.plain listed", got)
	}
	if got := want["chmodded"]; got.mode != 0600 || got.access == "-" || got.access == access {
		t.Fatalf("before the reload, chmodded is %v, want mode 0600 and an access ACL masked to nothing", got)
	}
	if got := want["removed"]; got.access != "-" || len(got.listed) != 0 {
		t.Fatalf("before the reload, removed is %v, want no ACL", got)
	}
	if got := want["d"]; got.def != def || got.access != "-" {
		t.Fatalf("before the reload, d is %v, want the default ACL set and no access ACL", got)
	}
	if got := want["d/before"]; got.access != "-" || got.def != "-" {
		t.Fatalf("before the reload, d/before is %v, want no ACL", got)
	}
	for _, path := range []string{"d/child", "d/sub", "d/fifo"} {
		if got := want[path]; got.access == "-" {
			t.Fatalf("before the reload, %s is %v, want an access ACL inherited from d's default ACL", path, got)
		}
	}
	if got := want["d/sub"]; got.def != def {
		t.Fatalf("before the reload, d/sub is %v, want d's default ACL inherited", got)
	}

	// A filesystem of the same branch loads every inode from its record, as
	// one does after a rehydration, a fork, a restart or a restore.
	mntns, err = vfsObj.NewMountNamespace(ctx, creds, "", "tmpfs", &vfs.MountOptions{GetFilesystemOptions: opts}, nil)
	if err != nil {
		t.Fatalf("NewMountNamespace again: %v", err)
	}
	defer mntns.DecRef(ctx)
	got := state(mntns)
	for _, path := range paths {
		w, g := want[path], got[path]
		if g.missing || g.mode != w.mode || g.access != w.access || g.def != w.def || !slices.Equal(g.listed, w.listed) {
			t.Errorf("after the reload, %s is %v, want %v", path, g, w)
		}
	}
}
