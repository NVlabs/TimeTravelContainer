// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package fs

import (
	"os"
	"testing"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/lisafs"
	"gvisor.dev/gvisor/runsc/ttc/ownership"
)

func TestConnectionStatScopesVirtualOwnership(t *testing.T) {
	name := t.TempDir() + "/file"
	if err := os.WriteFile(name, []byte("data"), 0644); err != nil {
		t.Fatal(err)
	}
	hostFD, err := unix.Open(name, unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(hostFD)
	raw, err := fstatTo(hostFD)
	if err != nil {
		t.Fatal(err)
	}
	manifest := ownership.NewManifest()
	manifest.Entries["."] = ownership.Owner{}
	manifest.Entries["file"] = ownership.Owner{UID: 1234, GID: 5678}
	manifest.Modes["file"] = 0
	manifest.Xattrs["file"] = map[string][]byte{"security.capability": []byte("virtual-cap")}
	virtual := &connectionImpl{config: &Config{VirtualOwners: manifest}}
	got, err := virtual.stat(hostFD, "file")
	if err != nil {
		t.Fatal(err)
	}
	if got.UID != 1234 || got.GID != 5678 {
		t.Fatalf("virtual owner=%d:%d, want 1234:5678", got.UID, got.GID)
	}
	if got.Ino != raw.Ino || got.Mode != raw.Mode&unix.S_IFMT || got.Size != raw.Size {
		t.Fatalf("virtual stat changed non-owner fields: got=%+v raw=%+v", got, raw)
	}
	unmapped, err := virtual.stat(hostFD, "other")
	if err != nil {
		t.Fatal(err)
	}
	if unmapped.UID != raw.UID || unmapped.GID != raw.GID {
		t.Fatalf("unmapped owner=%d:%d, want host %d:%d", unmapped.UID, unmapped.GID, raw.UID, raw.GID)
	}
	hostBind := &connectionImpl{config: &Config{}}
	unscoped, err := hostBind.stat(hostFD, "file")
	if err != nil {
		t.Fatal(err)
	}
	if unscoped.UID != raw.UID || unscoped.GID != raw.GID {
		t.Fatalf("host-bind owner=%d:%d, want host %d:%d", unscoped.UID, unscoped.GID, raw.UID, raw.GID)
	}
	if value, ok := virtual.virtualXattr("file", "security.capability"); !ok || string(value) != "virtual-cap" {
		t.Fatalf("virtual xattr=%q, ok=%t", value, ok)
	}
	if names := virtual.virtualXattrNames("file"); len(names) != 1 || names[0] != "security.capability" {
		t.Fatalf("virtual xattr names=%v", names)
	}
	if _, ok := hostBind.virtualXattr("file", "security.capability"); ok {
		t.Fatal("host bind unexpectedly received image virtual xattr")
	}
}

func TestConnectionStatReportsPosixACLs(t *testing.T) {
	dir := t.TempDir()
	hostFD, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(hostFD)
	manifest := ownership.NewManifest()
	manifest.Xattrs["access"] = map[string][]byte{"system.posix_acl_access": {2, 0, 0, 0}}
	manifest.Xattrs["default"] = map[string][]byte{"system.posix_acl_default": {2, 0, 0, 0}}
	manifest.Xattrs["cap"] = map[string][]byte{"security.capability": []byte("cap")}
	image := &connectionImpl{config: &Config{VirtualOwners: manifest}}
	hostBind := &connectionImpl{config: &Config{}}
	for _, tc := range []struct {
		name string
		conn *connectionImpl
		path string
		want bool
	}{
		{name: "access ACL", conn: image, path: "access", want: true},
		{name: "default ACL", conn: image, path: "default", want: true},
		{name: "other xattr", conn: image, path: "cap"},
		{name: "no xattr", conn: image, path: "none"},
		{name: "host bind", conn: hostBind, path: "access"},
	} {
		stat, err := tc.conn.stat(hostFD, tc.path)
		if err != nil {
			t.Fatal(err)
		}
		if stat.AttributesMask&lisafs.StatxAttrPosixACL == 0 {
			t.Errorf("%s: the gofer does not say which files have ACLs", tc.name)
		}
		if got := stat.Attributes&lisafs.StatxAttrPosixACL != 0; got != tc.want {
			t.Errorf("%s: has an ACL = %t, want %t", tc.name, got, tc.want)
		}
	}
}

// An image whose manifest has inodes shows each non-directory with its links
// in the image and the root's change time, whatever other roots that link
// its inode do to the host's; a directory, and an image without them, show
// the host's.
func TestConnectionStatVirtualizesSharedInodes(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"one", "linked"} {
		if err := os.WriteFile(dir+"/"+name, []byte("data"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	// Other roots' links to the files.
	for _, link := range [][2]string{{"one", "elsewhere1"}, {"linked", "elsewhere2"}, {"linked", "elsewhere3"}} {
		if err := os.Link(dir+"/"+link[0], dir+"/"+link[1]); err != nil {
			t.Fatal(err)
		}
	}
	manifest := ownership.NewManifest()
	manifest.Entries["."] = ownership.Owner{}
	manifest.Entries["one"] = ownership.Owner{}
	manifest.Entries["linked"] = ownership.Owner{}
	const ctime int64 = 1700000000123456789
	manifest.Inodes = &ownership.Inodes{Ctime: ctime, Links: map[string]uint32{"linked": 2}}
	image := &connectionImpl{config: &Config{VirtualOwners: manifest}}
	old := &connectionImpl{config: &Config{VirtualOwners: ownership.NewManifest()}}
	for _, tc := range []struct {
		name      string
		conn      *connectionImpl
		path      string
		wantLinks uint32
		virtual   bool
	}{
		{name: "one link", conn: image, path: "one", wantLinks: 1, virtual: true},
		{name: "hard links", conn: image, path: "linked", wantLinks: 2, virtual: true},
		{name: "directory", conn: image, path: "."},
		{name: "image without inodes", conn: old, path: "one"},
	} {
		hostFD, err := unix.Open(dir+"/"+tc.path, unix.O_RDONLY|unix.O_CLOEXEC, 0)
		if err != nil {
			t.Fatal(err)
		}
		raw, err := fstatTo(hostFD)
		if err != nil {
			unix.Close(hostFD)
			t.Fatal(err)
		}
		got, err := tc.conn.stat(hostFD, tc.path)
		unix.Close(hostFD)
		if err != nil {
			t.Fatal(err)
		}
		if !tc.virtual {
			if got.Nlink != raw.Nlink || got.Ctime != raw.Ctime {
				t.Errorf("%s: links %d, ctime %+v; want the host's %d, %+v", tc.name, got.Nlink, got.Ctime, raw.Nlink, raw.Ctime)
			}
			continue
		}
		if got.Nlink != tc.wantLinks {
			t.Errorf("%s: %d links (host %d), want %d", tc.name, got.Nlink, raw.Nlink, tc.wantLinks)
		}
		if got.Ctime.Sec != ctime/1e9 || got.Ctime.Nsec != uint32(ctime%1e9) {
			t.Errorf("%s: ctime %+v, want %d", tc.name, got.Ctime, ctime)
		}
		if want := uint32(linux.STATX_NLINK | linux.STATX_CTIME); got.Mask&want != want {
			t.Errorf("%s: mask %#x lacks links or ctime", tc.name, got.Mask)
		}
	}
}
