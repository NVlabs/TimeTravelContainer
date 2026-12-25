// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package copyhelper

import (
	"archive/tar"
	"bytes"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// A directory of the kernel's interfaces goes without its files, as in
// docker cp's copy: a /proc file, whose size stat(2) gives as 0, failed the
// copy, "archive/tar: write too long", and a copy of a container's root
// with it, which holds /proc.
func TestKernelInterfacesGoWithoutTheirFiles(t *testing.T) {
	files := t.TempDir()
	if kernel, err := kernelFilesystem(files); err != nil || kernel {
		t.Fatalf("a directory of files is a kernel interface's: %t (%v)", kernel, err)
	}
	if kernel, err := kernelFilesystem("/proc"); err != nil || !kernel {
		t.Fatalf("/proc is not a kernel interface's: %t (%v)", kernel, err)
	}
	names := func(source string) []string {
		t.Helper()
		var archive bytes.Buffer
		if err := WriteArchive(source, false, false, &archive); err != nil {
			t.Fatalf("archiving %s: %v", source, err)
		}
		reader := tar.NewReader(&archive)
		var names []string
		for {
			header, err := reader.Next()
			if err == io.EOF {
				return names
			}
			if err != nil {
				t.Fatal(err)
			}
			names = append(names, header.Name)
		}
	}
	if got := names("/proc/self/"); !slices.Equal(got, []string{"self/"}) {
		t.Fatalf("the archive of /proc/self/ holds %v, want the directory alone", got)
	}
	// A directory of files goes with them.
	if err := os.WriteFile(filepath.Join(files, "file"), []byte("payload"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := names(files + "/"); !slices.Equal(got, []string{filepath.Base(files) + "/", filepath.Base(files) + "/file"}) {
		t.Fatalf("the archive of a directory of files holds %v", got)
	}
}
