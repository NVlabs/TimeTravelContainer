// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package copyhelper

import (
	"archive/tar"
	"bytes"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/sparsefile"
)

func TestRoundTrip(t *testing.T) {
	source := filepath.Join(t.TempDir(), "tree")
	if err := os.MkdirAll(filepath.Join(source, "nested"), 0750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "nested", "value"), []byte("payload\x00data"), 0640); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("nested/value", filepath.Join(source, "link")); err != nil {
		t.Fatal(err)
	}
	var stream bytes.Buffer
	if err := WriteArchive(source, false, false, &stream); err != nil {
		t.Fatal(err)
	}
	destination := t.TempDir()
	if err := ExtractArchive(&stream, destination, false, os.Geteuid(), os.Getegid(), false); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(destination, "tree", "nested", "value"))
	if err != nil || string(got) != "payload\x00data" {
		t.Fatalf("round-trip value=%q err=%v", got, err)
	}
	if got, err := os.Readlink(filepath.Join(destination, "tree", "link")); err != nil || got != "nested/value" {
		t.Fatalf("round-trip link=%q err=%v", got, err)
	}
}

// A copy keeps the setuid, setgid and sticky bits of the files it copies.
func TestRoundTripKeepsSpecialModeBits(t *testing.T) {
	// A setuid file, a setgid directory and a sticky one.
	modes := map[string]os.FileMode{
		"suid":   0755 | os.ModeSetuid,
		"sgid":   os.ModeDir | 0775 | os.ModeSetgid,
		"sticky": os.ModeDir | 0777 | os.ModeSticky,
	}
	source := filepath.Join(t.TempDir(), "tree")
	if err := os.Mkdir(source, 0755); err != nil {
		t.Fatal(err)
	}
	for name, mode := range modes {
		path := filepath.Join(source, name)
		var err error
		if mode.IsDir() {
			err = os.Mkdir(path, 0700)
		} else {
			err = os.WriteFile(path, []byte(name), 0600)
		}
		if err == nil {
			err = os.Chmod(path, mode)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	var stream bytes.Buffer
	if err := WriteArchive(source, false, false, &stream); err != nil {
		t.Fatal(err)
	}
	destination := t.TempDir()
	if err := ExtractArchive(&stream, destination, false, os.Geteuid(), os.Getegid(), false); err != nil {
		t.Fatal(err)
	}
	for name, want := range modes {
		info, err := os.Lstat(filepath.Join(destination, "tree", name))
		if err != nil {
			t.Fatal(err)
		}
		if got := info.Mode(); got != want {
			t.Errorf("%s: mode %v, want %v", name, got, want)
		}
	}
}

// A copy sets the attributes of a file that its mode makes read-only, and
// leaves out those that it may not set rather than failing.
func TestExtractKeepsAttributesOfReadOnlyFiles(t *testing.T) {
	probe := filepath.Join(t.TempDir(), "probe")
	if err := os.WriteFile(probe, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := unix.Lsetxattr(probe, "user.ttc", []byte("x"), 0); err != nil {
		t.Skipf("no user attributes here: %v", err)
	}
	var stream bytes.Buffer
	writer := tar.NewWriter(&stream)
	for _, header := range []*tar.Header{
		{Typeflag: tar.TypeDir, Name: "tree/", Mode: 0755},
		{Typeflag: tar.TypeReg, Name: "tree/ro", Mode: 0444, Size: 2, PAXRecords: map[string]string{"SCHILY.xattr.user.ttc": "readonly"}},
		// A user attribute of a symbolic link, which Linux refuses (EPERM),
		// and a trusted one, which only root may set.
		{Typeflag: tar.TypeSymlink, Name: "tree/link", Linkname: "ro", Mode: 0777, PAXRecords: map[string]string{"SCHILY.xattr.user.ttc": "link"}},
		{Typeflag: tar.TypeReg, Name: "tree/trusted", Mode: 0644, PAXRecords: map[string]string{"SCHILY.xattr.trusted.ttc": "x"}},
	} {
		if err := writer.WriteHeader(header); err != nil {
			t.Fatal(err)
		}
		if _, err := writer.Write([]byte("ro")[:header.Size]); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	destination := t.TempDir()
	if err := ExtractArchive(&stream, destination, false, os.Geteuid(), os.Getegid(), false); err != nil {
		t.Fatal(err)
	}
	ro := filepath.Join(destination, "tree", "ro")
	value := make([]byte, 64)
	n, err := unix.Lgetxattr(ro, "user.ttc", value)
	if err != nil || string(value[:n]) != "readonly" {
		t.Errorf("user.ttc of the read-only file: %q, %v", value[:max(n, 0)], err)
	}
	if info, err := os.Stat(ro); err != nil || info.Mode().Perm() != 0444 {
		t.Errorf("the read-only file: %v, %v", info, err)
	}
}

// A copy into a container leaves a hole of each page of zeros.
func TestExtractKeepsHoles(t *testing.T) {
	const size = 16 << 20
	data := map[int64]string{0: "head", 8 << 20: "middle"}
	source := filepath.Join(t.TempDir(), "tree")
	if err := os.Mkdir(source, 0755); err != nil {
		t.Fatal(err)
	}
	file, err := os.Create(filepath.Join(source, "sparse"))
	if err != nil {
		t.Fatal(err)
	}
	for offset, text := range data {
		if _, err := file.WriteAt([]byte(text), offset); err != nil {
			t.Fatal(err)
		}
	}
	if err := file.Truncate(size); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	// check checks the copy of the file in destination.
	check := func(t *testing.T, destination string) {
		t.Helper()
		name := filepath.Join(destination, "tree", "sparse")
		got, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		want := make([]byte, size)
		for offset, text := range data {
			copy(want[offset:], text)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("the copy of the sparse file differs from it")
		}
		var stat unix.Stat_t
		if err := unix.Stat(name, &stat); err != nil {
			t.Fatal(err)
		}
		if stat.Blocks*512 > 1<<20 {
			t.Errorf("the copy takes %d bytes of blocks, want at most 1 MiB", stat.Blocks*512)
		}
	}
	var stat unix.Stat_t
	if err := unix.Stat(filepath.Join(source, "sparse"), &stat); err != nil {
		t.Fatal(err)
	}
	if stat.Blocks*512 > 1<<20 {
		t.Skipf("the test's file system keeps no holes: %d blocks", stat.Blocks)
	}
	var stream bytes.Buffer
	if err := WriteArchive(source, false, true, &stream); err != nil {
		t.Fatal(err)
	}
	if stream.Len() > 1<<20 {
		t.Errorf("the sparse archive of the sparse file takes %d bytes, want at most 1 MiB", stream.Len())
	}
	destination := t.TempDir()
	if err := ExtractArchive(&stream, destination, false, os.Geteuid(), os.Getegid(), false); err != nil {
		t.Fatal(err)
	}
	check(t, destination)

	// The archive of a user's copy to '-' is a plain one, which any tar
	// reads.
	var plain bytes.Buffer
	if status := Run([]string{"export", source}, nil, &plain, io.Discard); status != 0 {
		t.Fatalf("export status %d", status)
	}
	var sparse bytes.Buffer
	if status := Run([]string{"export", "--sparse", source}, nil, &sparse, io.Discard); status != 0 {
		t.Fatalf("export --sparse status %d", status)
	}
	for _, archive := range []struct {
		name   string
		stream *bytes.Buffer
		sparse bool
	}{{"export", &plain, false}, {"export --sparse", &sparse, true}} {
		reader := tar.NewReader(archive.stream)
		for {
			header, err := reader.Next()
			if err != nil {
				t.Fatalf("%s: no sparse file in the archive: %v", archive.name, err)
			}
			if header.Typeflag == tar.TypeReg {
				if got := sparsefile.IsTarSparse(header); got != archive.sparse || header.Size != size {
					t.Errorf("%s: the file's member of %d bytes is sparse: %t, want %t", archive.name, header.Size, got, archive.sparse)
				}
				break
			}
		}
	}

	// To stat(2), a TTC volume's file that the Sentry has not opened has
	// every block that its size spans; the export finds its holes still.
	saved := lstat
	defer func() { lstat = saved }()
	lstat = func(name string) (os.FileInfo, error) {
		info, err := os.Lstat(name)
		if err != nil || !info.Mode().IsRegular() {
			return info, err
		}
		return denseInfo{info}, nil
	}
	var unopened bytes.Buffer
	if err := WriteArchive(source, false, true, &unopened); err != nil {
		t.Fatal(err)
	}
	if unopened.Len() > 1<<20 {
		t.Errorf("the sparse archive of the file that stat(2) shows dense takes %d bytes, want at most 1 MiB", unopened.Len())
	}
	unopenedDestination := t.TempDir()
	if err := ExtractArchive(&unopened, unopenedDestination, false, os.Geteuid(), os.Getegid(), false); err != nil {
		t.Fatal(err)
	}
	check(t, unopenedDestination)
}

// denseInfo is a regular file's information with every block that its size
// spans, as the Sentry's stat(2) gives a TTC volume's file that it has not
// opened.
type denseInfo struct {
	os.FileInfo
}

// Sys implements os.FileInfo.Sys.
func (i denseInfo) Sys() any {
	stat := *i.FileInfo.Sys().(*syscall.Stat_t)
	stat.Blocks = (i.Size() + 4095) / 4096 * 8
	return &stat
}

func TestRejectsTraversalAndSymlinkAncestor(t *testing.T) {
	for _, test := range []struct {
		name    string
		headers []*tar.Header
	}{
		{"traversal", []*tar.Header{{Name: "../escape", Typeflag: tar.TypeReg, Mode: 0644, Size: 1}}},
		{"symlink ancestor", []*tar.Header{
			{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "../outside", Mode: 0777},
			{Name: "link/payload", Typeflag: tar.TypeReg, Mode: 0644, Size: 1},
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			var stream bytes.Buffer
			writer := tar.NewWriter(&stream)
			for _, header := range test.headers {
				if err := writer.WriteHeader(header); err != nil {
					t.Fatal(err)
				}
				if header.Size != 0 {
					if _, err := writer.Write([]byte("x")); err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := writer.Close(); err != nil {
				t.Fatal(err)
			}
			parent := t.TempDir()
			destination := filepath.Join(parent, "destination")
			if err := os.Mkdir(destination, 0755); err != nil {
				t.Fatal(err)
			}
			if err := ExtractArchive(&stream, destination, false, os.Geteuid(), os.Getegid(), true); err == nil {
				t.Fatal("unsafe archive unexpectedly extracted")
			}
		})
	}
}

func TestRunValidation(t *testing.T) {
	var stderr bytes.Buffer
	if status := Run(nil, bytes.NewReader(nil), &bytes.Buffer{}, &stderr); status != 2 {
		t.Fatalf("Run(nil) status=%d, stderr=%q", status, stderr.String())
	}
	stderr.Reset()
	if status := Run([]string{"unknown"}, bytes.NewReader(nil), &bytes.Buffer{}, &stderr); status != 1 {
		t.Fatalf("Run(unknown) status=%d, stderr=%q", status, stderr.String())
	}
}
