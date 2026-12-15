// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ownership

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestManifestRoundTrip(t *testing.T) {
	name := filepath.Join(t.TempDir(), ManifestName)
	want := NewManifest()
	want.Entries["."] = Owner{UID: 0, GID: 0}
	want.Entries["var/lib/app"] = Owner{UID: 123, GID: 456}
	want.Modes["var/lib/app"] = 0
	want.Xattrs["var/lib/app"] = map[string][]byte{"security.capability": {0, 1, 2, 0xff}}
	if err := Write(name, want); err != nil {
		t.Fatalf("Write: %v", err)
	}
	got, err := Read(name)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if owner, ok := got.Lookup("./var/lib/app"); !ok || owner != (Owner{UID: 123, GID: 456}) {
		t.Fatalf("Lookup: owner=%+v, ok=%t", owner, ok)
	}
	if mode, ok := got.LookupMode("./var/lib/app"); !ok || mode != 0 {
		t.Fatalf("LookupMode: mode=%#o, ok=%t", mode, ok)
	}
	if value, ok := got.LookupXattr("./var/lib/app", "security.capability"); !ok || string(value) != string([]byte{0, 1, 2, 0xff}) {
		t.Fatalf("LookupXattr: value=%v, ok=%t", value, ok)
	}
	if names := got.ListXattrs("var/lib/app"); len(names) != 1 || names[0] != "security.capability" {
		t.Fatalf("ListXattrs: %v", names)
	}
}

// TestManifestKeepsPathsThatAreNotUTF8 checks that Read reads paths and xattr
// names that are not valid UTF-8 as Write was given them, and that Write
// writes a manifest without any as it did before there was Manifest.Bytes.
func TestManifestKeepsPathsThatAreNotUTF8(t *testing.T) {
	want := bytesManifest()
	given := bytesManifest()
	data := written(t, given)
	if !reflect.DeepEqual(given, want) {
		t.Errorf("Write changed the manifest it wrote to\n%+v\nfrom\n%+v", given, want)
	}
	if !bytes.Contains(data, []byte(`"version": 2,`)) {
		t.Errorf("Write wrote a manifest with paths that are not UTF-8 without version 2:\n%s", data)
	}
	got, err := ReadFrom("m", bytes.NewReader(data))
	if err != nil {
		t.Fatalf("ReadFrom: %v", err)
	}
	if !reflect.DeepEqual(got.Entries, want.Entries) || !reflect.DeepEqual(got.Modes, want.Modes) || !reflect.DeepEqual(got.Xattrs, want.Xattrs) || got.Bytes != nil {
		t.Errorf("ReadFrom read\n%+v\nwant\n%+v", got, want)
	}
	if owner, ok := got.Lookup("a\xffb"); !ok || owner != (Owner{UID: 1000, GID: 1000}) {
		t.Errorf("Lookup: owner=%+v, ok=%t", owner, ok)
	}
	if mode, ok := got.LookupMode("a\xffb"); !ok || mode != 0 {
		t.Errorf("LookupMode: mode=%#o, ok=%t", mode, ok)
	}
	if value, ok := got.LookupXattr("etc", "user.\xff"); !ok || len(value) != 0 {
		t.Errorf("LookupXattr: value=%v, ok=%t", value, ok)
	}
	if names := got.ListXattrs("a\xffb"); !reflect.DeepEqual(names, []string{"user.a", "user.\xfe"}) {
		t.Errorf("ListXattrs: %q", names)
	}

	// Without such paths, what Write writes is what it wrote before.
	clean := sampleManifest()
	clean.Version = currentVersion
	before, err := json.MarshalIndent(clean, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if data := written(t, sampleManifest()); !bytes.Equal(data, append(before, '\n')) || bytes.Contains(data, []byte(`"bytes"`)) {
		t.Errorf("Write wrote\n%s\nwant\n%s", data, before)
	}
}

func TestCleanPathRejectsEscape(t *testing.T) {
	for _, name := range []string{"../etc/passwd", "/etc/passwd", "a/../../b"} {
		if _, err := CleanPath(name); err == nil {
			t.Errorf("CleanPath(%q) succeeded", name)
		}
	}
}

func TestValidateReadsEachVersionOfAManifestOnce(t *testing.T) {
	name := filepath.Join(t.TempDir(), ManifestName)
	if err := Validate(name); !os.IsNotExist(err) {
		t.Fatalf("Validate of a missing manifest: %v, want one that does not exist", err)
	}
	manifest := NewManifest()
	manifest.Entries["."] = Owner{}
	if err := Write(name, manifest); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := Validate(name); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	// The version found valid is not read again: one changed in place,
	// keeping its size and modification time, is still found valid.
	info, err := os.Stat(name)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, bytes.Repeat([]byte("x"), int(info.Size())), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(name, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err := Validate(name); err != nil {
		t.Fatalf("Validate of the version found valid: %v", err)
	}
	// A manifest replaced, as Write replaces one, is read.
	invalid := filepath.Join(filepath.Dir(name), "invalid")
	if err := os.WriteFile(invalid, []byte(`{"version":1,"entries":{"a":{}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(invalid, name); err != nil {
		t.Fatal(err)
	}
	if err := Validate(name); err == nil {
		t.Fatal("Validate of a manifest that does not describe the root succeeded")
	}
	if err := Write(name, manifest); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := Validate(name); err != nil {
		t.Fatalf("Validate of a manifest written again: %v", err)
	}
}

func TestManifestHasPosixACL(t *testing.T) {
	manifest := NewManifest()
	manifest.Xattrs["acl"] = map[string][]byte{"system.posix_acl_access": {2, 0, 0, 0}}
	manifest.Xattrs["dir"] = map[string][]byte{"system.posix_acl_default": {2, 0, 0, 0}}
	manifest.Xattrs["cap"] = map[string][]byte{"security.capability": []byte("cap")}
	for name, want := range map[string]bool{
		"acl": true, "./acl": true, "dir": true, "cap": false, "none": false, "../acl": false,
	} {
		if got := manifest.HasPosixACL(name); got != want {
			t.Errorf("HasPosixACL(%q) = %t, want %t", name, got, want)
		}
	}
	var none *Manifest
	if none.HasPosixACL("acl") {
		t.Error("a nil manifest has an ACL")
	}
}

// TestManifestInodes checks that Read reads a manifest's inodes as Write was
// given them, paths that are not UTF-8 too, that LookupInode gives each
// non-directory one link unless the manifest says more, and nothing for a
// manifest without them.
func TestManifestInodes(t *testing.T) {
	want := bytesManifest()
	want.Inodes = &Inodes{Ctime: 1700000000123456789, Links: map[string]uint32{"bin/sh": 2, "a\xffb": 3}}
	given := bytesManifest()
	given.Inodes = &Inodes{Ctime: want.Inodes.Ctime, Links: map[string]uint32{"bin/sh": 2, "a\xffb": 3}}
	data := written(t, given)
	if !reflect.DeepEqual(given, want) {
		t.Errorf("Write changed the manifest it wrote to\n%+v\nfrom\n%+v", given, want)
	}
	got, err := ReadFrom("m", bytes.NewReader(data))
	if err != nil {
		t.Fatalf("ReadFrom: %v", err)
	}
	if !reflect.DeepEqual(got.Inodes, want.Inodes) {
		t.Errorf("ReadFrom read inodes %+v, want %+v", got.Inodes, want.Inodes)
	}
	for _, tc := range []struct {
		name  string
		links uint32
	}{{"./bin/sh", 2}, {"a\xffb", 3}, {"etc/a&b<c>", 1}, {"unknown", 1}} {
		if links, ctime, ok := got.LookupInode(tc.name); !ok || links != tc.links || ctime != want.Inodes.Ctime {
			t.Errorf("LookupInode(%q) = %d, %d, %t; want %d, %d, true", tc.name, links, ctime, ok, tc.links, want.Inodes.Ctime)
		}
	}
	if _, _, ok := sampleManifest().LookupInode("bin/sh"); ok {
		t.Errorf("LookupInode of a manifest without inodes found them")
	}
	var none *Manifest
	if _, _, ok := none.LookupInode("bin/sh"); ok {
		t.Errorf("LookupInode of no manifest found inodes")
	}
}

// TestReadFromRefusesBadLinks checks that ReadFrom refuses links of a path the
// manifest does not describe, of one that is not canonical, and none.
func TestReadFromRefusesBadLinks(t *testing.T) {
	for name, data := range map[string]string{
		"unknown path":   `{"version":1,"entries":{".":{}},"inodes":{"ctime":1,"links":{"a":2}}}`,
		"not canonical":  `{"version":1,"entries":{".":{},"a":{}},"inodes":{"ctime":1,"links":{"./a":2}}}`,
		"no links":       `{"version":1,"entries":{".":{},"a":{}},"inodes":{"ctime":1,"links":{"a":0}}}`,
		"bytes, no node": `{"version":2,"entries":{".":{}},"bytes":[{"path":"Yf9i","owner":{},"links":2}]}`,
	} {
		if _, err := ReadFrom("m", strings.NewReader(data)); err == nil {
			t.Errorf("%s: ReadFrom read it", name)
		}
	}
}
