// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package fs

import (
	"os"
	"testing"

	"golang.org/x/sys/unix"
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
