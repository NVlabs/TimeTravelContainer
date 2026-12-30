// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package filetree

import (
	"errors"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/sparsefile"
)

// setTimes sets the access and modification times of the file at path, which
// it does not follow.
func setTimes(t *testing.T, path string, atime, mtime time.Time) {
	t.Helper()
	times := []unix.Timespec{unix.NsecToTimespec(atime.UnixNano()), unix.NsecToTimespec(mtime.UnixNano())}
	if err := unix.UtimesNanoAt(unix.AT_FDCWD, path, times, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		t.Fatal(err)
	}
}

// stat returns the stat of the file at path, which it does not follow, with
// its times in the fields of every host.
func stat(t *testing.T, path string) *unix.Stat_t {
	t.Helper()
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		t.Fatal(err)
	}
	return &st
}

// A copy of a tree has its files' modes, special bits too, times, to the
// nanosecond, extended attributes and owners, the names of a file as names
// of one copy, a sparse file's holes and a FIFO; a directory's times are its
// own, though the copy made its entries after them.
func TestCopyKeepsMetadata(t *testing.T) {
	source := filepath.Join(t.TempDir(), "source")
	if err := os.MkdirAll(filepath.Join(source, "dir"), 0700); err != nil {
		t.Fatal(err)
	}
	// Modes that the umask does not narrow.
	chmod := func(name string, mode fs.FileMode) {
		t.Helper()
		if err := os.Chmod(filepath.Join(source, name), mode); err != nil {
			t.Fatal(err)
		}
	}
	chmod(".", 0710)
	chmod("dir", 0750)
	write := func(name string, data []byte, mode fs.FileMode) {
		t.Helper()
		path := filepath.Join(source, name)
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
	}
	write("dir/file", []byte("file"), 0640)
	write("setuid", []byte("setuid"), 0755|fs.ModeSetuid|fs.ModeSetgid)
	// The sandbox that Bazel runs tests in on macOS clears the set-ID bits
	// that a chmod sets: the copy keeps those that the file has.
	setID := fs.ModeSetuid | fs.ModeSetgid
	if info, err := os.Lstat(filepath.Join(source, "setuid")); err != nil {
		t.Fatal(err)
	} else if kept := info.Mode() & setID; kept != setID {
		t.Logf("setuid: the host keeps set-ID bits %v of %v", kept, setID)
		setID = kept
	}
	write("link1", []byte("linked"), 0644)
	if err := os.Link(filepath.Join(source, "link1"), filepath.Join(source, "link2")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(source, "sticky"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(source, "sticky"), 0777|fs.ModeSticky); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("dir/file", filepath.Join(source, "symlink")); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(filepath.Join(source, "fifo"), 0600); err != nil {
		t.Fatal(err)
	}
	chmod("fifo", 0620)
	const sparseSize = 8 << 20
	sparse, err := os.Create(filepath.Join(source, "sparse"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sparse.WriteAt([]byte("data"), sparseSize/2); err != nil {
		t.Fatal(err)
	}
	if err := sparse.Truncate(sparseSize); err != nil {
		t.Fatal(err)
	}
	// APFS allocates the gap that a write skips: its holes are punched.
	if err := sparse.Sync(); err != nil {
		t.Fatal(err)
	}
	if _, err := sparsefile.PunchZeros(sparse, sparseSize); err != nil {
		t.Fatal(err)
	}
	if err := sparse.Close(); err != nil {
		t.Fatal(err)
	}
	chmod("sparse", 0644)
	xattrs := true
	if err := unix.Lsetxattr(filepath.Join(source, "dir", "file"), "user.ttc", []byte("value\x00binary"), 0); err != nil {
		if !unsupported(err) {
			t.Fatal(err)
		}
		xattrs = false
	}
	// Times of each file, all different, with nanoseconds, each access
	// after the modification: macOS moves an earlier access time to the
	// next read of the file, as a scan of each file written by an antivirus
	// is.
	names := []string{"dir/file", "setuid", "link1", "sticky", "symlink", "fifo", "sparse", "dir", "."}
	times := make(map[string][2]time.Time)
	for index, name := range names {
		atime := time.Date(2002, 3, 4, 5, 6, 7, 200+index, time.UTC)
		mtime := time.Date(2001, 2, 3, 4, 5, 6, 100+index, time.UTC)
		setTimes(t, filepath.Join(source, name), atime, mtime)
		times[name] = [2]time.Time{atime, mtime}
	}

	destination := filepath.Join(t.TempDir(), "parent", "copy")
	if err := Copy(source, destination); err != nil {
		t.Fatal(err)
	}

	for name, want := range times {
		path := filepath.Join(destination, name)
		got := stat(t, path)
		if atime := time.Unix(got.Atim.Unix()); !atime.Equal(want[0]) {
			t.Errorf("%s: access time %v, want %v", name, atime, want[0])
		}
		if mtime := time.Unix(got.Mtim.Unix()); !mtime.Equal(want[1]) {
			t.Errorf("%s: modification time %v, want %v", name, mtime, want[1])
		}
		if uid, gid := stat(t, filepath.Join(source, name)).Uid, stat(t, filepath.Join(source, name)).Gid; got.Uid != uid || got.Gid != gid {
			t.Errorf("%s: owner %d:%d, want %d:%d", name, got.Uid, got.Gid, uid, gid)
		}
	}
	for name, want := range map[string]fs.FileMode{
		".":        0710 | fs.ModeDir,
		"dir":      0750 | fs.ModeDir,
		"dir/file": 0640,
		"setuid":   0755 | setID,
		"link1":    0644,
		"sticky":   0777 | fs.ModeSticky | fs.ModeDir,
		"fifo":     0620 | fs.ModeNamedPipe,
		"sparse":   0644,
	} {
		info, err := os.Lstat(filepath.Join(destination, name))
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode() != want {
			t.Errorf("%s: mode %v, want %v", name, info.Mode(), want)
		}
	}
	if target, err := os.Readlink(filepath.Join(destination, "symlink")); err != nil || target != "dir/file" {
		t.Errorf("symlink: (%q, %v), want dir/file", target, err)
	}
	link1, link2 := stat(t, filepath.Join(destination, "link1")), stat(t, filepath.Join(destination, "link2"))
	if link1.Ino != link2.Ino || link1.Nlink != 2 {
		t.Errorf("link1 inode %d (%d links), link2 inode %d: want one file of two names", link1.Ino, link1.Nlink, link2.Ino)
	}
	if data, err := os.ReadFile(filepath.Join(destination, "link2")); err != nil || string(data) != "linked" {
		t.Errorf("link2: (%q, %v)", data, err)
	}
	copied := stat(t, filepath.Join(destination, "sparse"))
	if copied.Size != sparseSize || copied.Blocks*512 >= sparseSize/2 {
		t.Errorf("sparse: %d bytes in %d blocks, want %d bytes with holes", copied.Size, copied.Blocks, sparseSize)
	}
	data, err := os.ReadFile(filepath.Join(destination, "sparse"))
	if err != nil || string(data[sparseSize/2:sparseSize/2+4]) != "data" {
		t.Errorf("sparse: data (%v)", err)
	}
	if xattrs {
		value, ok, err := readXattr(filepath.Join(destination, "dir", "file"), "user.ttc")
		if err != nil || !ok || value != "value\x00binary" {
			t.Errorf("dir/file: user.ttc (%q, %t, %v), want value\\x00binary", value, ok, err)
		}
	}
}

// A copy of a regular file is the file.
func TestCopyFile(t *testing.T) {
	source := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(source, []byte("file"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(source, 0444); err != nil {
		t.Fatal(err)
	}
	mtime := time.Date(2003, 4, 5, 6, 7, 8, 9, time.UTC)
	setTimes(t, source, mtime, mtime)
	destination := filepath.Join(t.TempDir(), "host-mounts", "3")
	if err := Copy(source, destination); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(destination)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode() != 0444 || !info.ModTime().Equal(mtime) {
		t.Errorf("copy: mode %v, modified %v; want -r--r--r-- and %v", info.Mode(), info.ModTime(), mtime)
	}
}

// A daemon that may not give a file its owner leaves the file its own.
func TestApplyWithoutThePrivilegeToChown(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root may give a file any owner")
	}
	path := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	mtime := time.Date(2004, 5, 6, 7, 8, 9, 10, time.UTC)
	if err := Apply(path, false, Metadata{UID: 0, GID: 0, Mode: 0640, Mtime: mtime, Xattrs: map[string]string{"trusted.ttc": "x"}}); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Sys().(*syscall.Stat_t).Uid; int(got) != os.Geteuid() {
		t.Errorf("owner %d, want %d", got, os.Geteuid())
	}
	if info.Mode() != 0640 || !info.ModTime().Equal(mtime) {
		t.Errorf("mode %v, modified %v; want -rw-r----- and %v", info.Mode(), info.ModTime(), mtime)
	}
}

// A tree with a socket is not copied.
func TestCopyRefusesASocket(t *testing.T) {
	source := t.TempDir()
	listener, err := net.Listen("unix", filepath.Join(source, "socket"))
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	err = Copy(source, filepath.Join(t.TempDir(), "copy"))
	if err == nil {
		t.Fatal("copied a socket")
	}
	if errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Copy: %v", err)
	}
}

// A tree whose directories their owner may not write, or even read, is
// removed.
func TestRemoveAllUnwritable(t *testing.T) {
	root := filepath.Join(t.TempDir(), "tree")
	if err := os.MkdirAll(filepath.Join(root, "a", "b"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "a", "b", "file"), []byte("file"), 0400); err != nil {
		t.Fatal(err)
	}
	for name, mode := range map[string]fs.FileMode{"a/b": 0500, "a": 0, ".": 0555} {
		if err := os.Chmod(filepath.Join(root, name), mode); err != nil {
			t.Fatal(err)
		}
	}
	if err := RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(root); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the tree after RemoveAll: %v", err)
	}
	if err := RemoveAll(root); err != nil {
		t.Fatalf("RemoveAll of no tree: %v", err)
	}
}
