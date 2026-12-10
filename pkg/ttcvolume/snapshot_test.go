// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ttcvolume

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// TestSnapshotRoundTripKeepsArbitraryBytes checks that a snapshot keeps a file
// name, a symlink target and extended attribute names and values that are not
// valid UTF-8 byte for byte, and that a snapshot without such strings is of
// the format before.
func TestSnapshotRoundTripKeepsArbitraryBytes(t *testing.T) {
	const (
		badName      = "name\xff\xfe"
		badTarget    = "target\x80\xc3"
		badXattrName = "user.\xffname"
	)
	binary := make([]byte, 256)
	for i := range binary {
		binary[i] = byte(i)
	}
	manager := openTestManager(t)
	source, err := manager.Create("source")
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	ino, err := source.CreateRegular(MainBranch, RootInode, badName, 0644, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	write(t, source, MainBranch, ino, "bytes", 0)
	if _, err := source.CreateSymlink(MainBranch, RootInode, "link", badTarget, 0, 0); err != nil {
		t.Fatal(err)
	}
	plain, err := source.CreateRegular(MainBranch, RootInode, "plain", 0644, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	meta, err := source.Inode(MainBranch, plain)
	if err != nil {
		t.Fatal(err)
	}
	meta.Xattrs = map[string]string{"user.bin": string(binary), badXattrName: "v", "user.text": "text"}
	if err := source.UpdateMetadata(MainBranch, meta); err != nil {
		t.Fatal(err)
	}

	snapshotDir := filepath.Join(t.TempDir(), "snapshot")
	snapshot, err := source.ExportSnapshot(MainBranch, snapshotDir)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.FormatVersion != snapshotBytesFormatVersion {
		t.Errorf("snapshot format = %d, want %d", snapshot.FormatVersion, snapshotBytesFormatVersion)
	}
	restored, _, err := manager.ImportPrivateSnapshot(filepath.Join(manager.root, "restored"), "restored", snapshotDir)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	gotIno, err := restored.Lookup(MainBranch, RootInode, badName)
	if err != nil {
		t.Fatalf("Lookup(%q) in the restored repository: %v", badName, err)
	}
	if got := readAll(t, restored, MainBranch, gotIno); got != "bytes" {
		t.Errorf("restored data = %q, want %q", got, "bytes")
	}
	link, err := restored.Lookup(MainBranch, RootInode, "link")
	if err != nil {
		t.Fatal(err)
	}
	if linkMeta, err := restored.Inode(MainBranch, link); err != nil {
		t.Fatal(err)
	} else if linkMeta.Target != badTarget {
		t.Errorf("restored symlink target = %q, want %q", linkMeta.Target, badTarget)
	}
	gotPlain, err := restored.Lookup(MainBranch, RootInode, "plain")
	if err != nil {
		t.Fatal(err)
	}
	if plainMeta, err := restored.Inode(MainBranch, gotPlain); err != nil {
		t.Fatal(err)
	} else if !reflect.DeepEqual(plainMeta.Xattrs, meta.Xattrs) {
		t.Errorf("restored xattrs = %q, want %q", plainMeta.Xattrs, meta.Xattrs)
	}

	clean, err := manager.Create("clean")
	if err != nil {
		t.Fatal(err)
	}
	defer clean.Close()
	cleanIno, err := clean.CreateRegular(MainBranch, RootInode, "plain", 0644, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	cleanMeta, err := clean.Inode(MainBranch, cleanIno)
	if err != nil {
		t.Fatal(err)
	}
	cleanMeta.Xattrs = map[string]string{"user.text": "ünïcødé"}
	if err := clean.UpdateMetadata(MainBranch, cleanMeta); err != nil {
		t.Fatal(err)
	}
	cleanDir := filepath.Join(t.TempDir(), "clean")
	cleanSnapshot, err := clean.ExportSnapshot(MainBranch, cleanDir)
	if err != nil {
		t.Fatal(err)
	}
	if cleanSnapshot.FormatVersion != snapshotFormatVersion {
		t.Errorf("format of a snapshot whose strings are valid UTF-8 = %d, want %d", cleanSnapshot.FormatVersion, snapshotFormatVersion)
	}
	data, err := os.ReadFile(filepath.Join(cleanDir, "metadata.json"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(data, []byte("_bytes")) || bytes.Contains(data, []byte("xattr_list")) {
		t.Errorf("metadata.json of a snapshot whose strings are valid UTF-8 has byte fields: %s", data)
	}
}

// TestSnapshotMetadataEncodingKeepsUTF8Records checks that records whose
// strings are valid UTF-8 encode as they did before snapshotMetadata had byte
// fields.
func TestSnapshotMetadataEncodingKeepsUTF8Records(t *testing.T) {
	inode := Inode{Number: 7, Type: "symlink", Mode: 0777, Nlink: 1, Target: "ünïcødé target", MtimeNsec: 5, Xattrs: map[string]string{"user.a": "b", "user.c": ""}}
	entry := DirectoryEntry{Name: "ünïcødé", Inode: 7}
	type oldEntry struct {
		Parent uint64 `json:"parent"`
		DirectoryEntry
	}
	old, err := json.Marshal(struct {
		Inodes  []Inode    `json:"inodes"`
		Entries []oldEntry `json:"entries"`
	}{[]Inode{inode}, []oldEntry{{Parent: 1, DirectoryEntry: entry}}})
	if err != nil {
		t.Fatal(err)
	}
	metadata := snapshotMetadata{
		Inodes:  []snapshotInode{{Inode: inode}},
		Entries: []snapshotDirectoryEntry{{Parent: 1, DirectoryEntry: entry}},
	}
	if metadata.holdAsBytes() {
		t.Errorf("holdAsBytes moved a valid UTF-8 string")
	}
	got, err := json.Marshal(metadata)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, old) {
		t.Errorf("encoding = %s, want %s", got, old)
	}
}

// TestSnapshotMetadataRejectsAmbiguousBytes checks that a record holding a
// string both ways, or an xattr name twice, is refused.
func TestSnapshotMetadataRejectsAmbiguousBytes(t *testing.T) {
	for _, tc := range []struct {
		name     string
		metadata snapshotMetadata
	}{
		{"target", snapshotMetadata{Inodes: []snapshotInode{{Inode: Inode{Number: 2, Target: "a"}, TargetBytes: []byte("b")}}}},
		{"xattrs", snapshotMetadata{Inodes: []snapshotInode{{Inode: Inode{Number: 2, Xattrs: map[string]string{"user.a": "b"}}, XattrList: []snapshotXattr{{Name: []byte("user.c")}}}}}},
		{"xattr name twice", snapshotMetadata{Inodes: []snapshotInode{{Inode: Inode{Number: 2}, XattrList: []snapshotXattr{{Name: []byte("user.c")}, {Name: []byte("user.c")}}}}}},
		{"empty xattr name", snapshotMetadata{Inodes: []snapshotInode{{Inode: Inode{Number: 2}, XattrList: []snapshotXattr{{Name: []byte{}}}}}}},
		{"entry name", snapshotMetadata{Entries: []snapshotDirectoryEntry{{Parent: 1, DirectoryEntry: DirectoryEntry{Name: "a", Inode: 2}, NameBytes: []byte("b")}}}},
	} {
		if err := tc.metadata.restoreFromBytes(); err == nil {
			t.Errorf("%s: restoreFromBytes accepted a record holding a string both ways or twice", tc.name)
		}
	}
}
