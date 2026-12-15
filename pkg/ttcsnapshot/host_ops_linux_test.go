// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ttcsnapshot

import (
	"bytes"
	"io"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// A fence of the contents of syncfsMinObjects objects or more syncs the file
// system that holds them whole, where that makes them durable and the host
// has little else to write out, and forgets their names as a fence of fewer
// does; a fence of fewer, or of their names alone, syncs them one by one.
func TestLargeFenceSyncsTheFileSystemWhole(t *testing.T) {
	dir := t.TempDir()
	graph, err := Open(filepath.Join(dir, "graph"))
	if err != nil {
		t.Fatal(err)
	}
	defer graph.Close()
	data, err := OpenLocalDataStore(filepath.Join(dir, "objects"))
	if err != nil {
		t.Fatal(err)
	}
	defer data.Close()
	origin, err := graph.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	kinds := make([]ObjectKind, syncfsMinObjects)
	for i := range kinds {
		kinds[i] = ObjectKindFile
	}
	ids, err := graph.ReserveObjects(origin, kinds)
	if err != nil {
		t.Fatal(err)
	}
	for i, id := range ids {
		payload := []byte{byte(i), byte(i >> 8)}
		if err := data.InstallDeferred(id, bytes.NewReader(payload), int64(len(payload))); err != nil {
			t.Fatal(err)
		}
	}

	var dirty uint64
	known, asked := true, 0
	defer func(read func() (uint64, bool)) { hostDirtyBytes = read }(hostDirtyBytes)
	hostDirtyBytes = func() (uint64, bool) {
		asked++
		return dirty, known
	}
	var stat unix.Statfs_t
	if err := unix.Statfs(dir, &stat); err != nil {
		t.Fatal(err)
	}
	whole := false
	switch stat.Type {
	case unix.EXT4_SUPER_MAGIC, unix.XFS_SUPER_MAGIC, unix.BTRFS_SUPER_MAGIC:
		whole = syncfsReportsErrors
	}
	limit := uint64(syncfsMinObjects) * syncfsMaxDirtyPerObject
	for _, c := range []struct {
		n     int
		dirty uint64
		known bool
		want  bool
	}{
		{n: syncfsMinObjects - 1, known: true},
		{n: syncfsMinObjects, known: true, want: whole},
		{n: syncfsMinObjects, dirty: limit, known: true, want: whole},
		{n: syncfsMinObjects, dirty: limit + 1, known: true},
		{n: syncfsMinObjects},
	} {
		dirty, known = c.dirty, c.known
		if synced, err := data.syncFileSystem(c.n); synced != c.want || err != nil {
			t.Fatalf("a fence of %d objects with %d bytes dirty (known: %t) on file system %#x synced it whole: %t (%v), want %t", c.n, c.dirty, c.known, stat.Type, synced, err, c.want)
		}
	}

	dirty, known, asked = 0, true, 0
	if err := data.SyncObjects(ids); err != nil {
		t.Fatal(err)
	}
	if asked != 1 {
		t.Fatalf("a fence of %d objects asked how much the host has to write out %d times, want once", len(ids), asked)
	}
	if got := unsyncedNameCount(data); got != 0 {
		t.Fatalf("a fence of %d objects left %d names", len(ids), got)
	}
	for i, id := range ids {
		file, err := data.Open(id, 2)
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(file)
		file.Close()
		if err != nil || !bytes.Equal(got, []byte{byte(i), byte(i >> 8)}) {
			t.Fatalf("object %d reads %q (%v)", i, got, err)
		}
	}

	// A fence of names alone never asks.
	if err := data.SyncObjectDirectories(ids); err != nil {
		t.Fatal(err)
	}
	if err := data.SyncObjectNames(ids); err != nil {
		t.Fatal(err)
	}
	if asked != 1 {
		t.Fatalf("fences of %d names asked how much the host has to write out", len(ids))
	}
}

// The host's /proc/meminfo tells how much its file systems have to write out.
func TestReadHostDirtyBytes(t *testing.T) {
	if _, ok := readHostDirtyBytes(); !ok {
		t.Fatal("cannot read Dirty and Writeback from /proc/meminfo")
	}
}
