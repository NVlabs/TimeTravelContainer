// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package copyhelper

import (
	"archive/tar"
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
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
	if err := WriteArchive(source, false, &stream); err != nil {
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
	if err := WriteArchive(source, false, &stream); err != nil {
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
