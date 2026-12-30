// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package sparsefile

import (
	"archive/tar"
	"bytes"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

const mib = 1 << 20

// makeSparse makes a file of size bytes in dir whose data is the given
// extents, each filled with a byte of its own, and returns it open and its
// content.
func makeSparse(t *testing.T, dir, name string, size int64, extents []Extent) (*os.File, []byte) {
	t.Helper()
	file, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0644)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { file.Close() })
	want := make([]byte, size)
	for i, e := range extents {
		data := bytes.Repeat([]byte{byte(i + 1)}, int(e.Length))
		if _, err := file.WriteAt(data, e.Offset); err != nil {
			t.Fatal(err)
		}
		copy(want[e.Offset:], data)
	}
	// APFS allocates the gap that a write skips, and the extension of a
	// truncate when data written before it is flushed: the gaps are punched
	// once the data is flushed, and the file extended then.
	if err := file.Sync(); err != nil {
		t.Fatal(err)
	}
	if _, err := PunchZeros(file, size); err != nil {
		t.Fatal(err)
	}
	if err := file.Truncate(size); err != nil {
		t.Fatal(err)
	}
	return file, want
}

// requireHoles skips the test if dir's file system cannot tell holes.
func requireHoles(t *testing.T, dir string) {
	t.Helper()
	file, _ := makeSparse(t, dir, "probe", 4*mib, []Extent{{Offset: 0, Length: PageSize}})
	extents, err := DataExtents(file, 4*mib)
	if err != nil {
		t.Fatal(err)
	}
	if len(extents) != 1 || extents[0].Length != PageSize {
		t.Skipf("the file system of %s does not tell holes: %v", dir, extents)
	}
}

func readAll(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func allocated(t *testing.T, path string) int64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return int64(info.Sys().(*syscall.Stat_t).Blocks) * 512
}

func TestDataExtentsAndCopyFile(t *testing.T) {
	dir := t.TempDir()
	requireHoles(t, dir)
	extents := []Extent{{Offset: 0, Length: PageSize}, {Offset: 3 * mib, Length: 2 * PageSize}}
	size := int64(8*mib + 100)
	source, want := makeSparse(t, dir, "source", size, extents)
	got, err := DataExtents(source, size)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, extents) {
		t.Fatalf("DataExtents = %v, want %v", got, extents)
	}
	info, err := source.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if !MayHaveHoles(info) {
		t.Errorf("MayHaveHoles of a file with %d bytes of holes = false", HoleBytes(extents, size))
	}
	destination, err := os.Create(filepath.Join(dir, "destination"))
	if err != nil {
		t.Fatal(err)
	}
	defer destination.Close()
	if err := CopyFile(destination, source, size); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(readAll(t, destination.Name()), want) {
		t.Fatal("the copy's content differs")
	}
	copied, err := DataExtents(destination, size)
	if err != nil {
		t.Fatal(err)
	}
	// APFS allocates the extension of the copy's truncate as the data
	// written before it is flushed, and a hole is punched in whole blocks:
	// the block of the copy's last bytes may stay.
	if n := len(copied); n == len(extents)+1 && copied[n-1].Offset == size&^(PageSize-1) && copied[n-1].End() == size {
		copied = copied[:n-1]
	}
	if !reflect.DeepEqual(copied, extents) {
		t.Errorf("the copy's extents are %v, want %v", copied, extents)
	}
}

func TestMayHaveHolesOfDenseFile(t *testing.T) {
	dir := t.TempDir()
	file, _ := makeSparse(t, dir, "dense", 2*mib, []Extent{{Offset: 0, Length: 2 * mib}})
	info, err := file.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if MayHaveHoles(info) {
		t.Error("MayHaveHoles of a file with no holes = true")
	}
}

func TestCopyLeavesHolesOfZeros(t *testing.T) {
	dir := t.TempDir()
	requireHoles(t, dir)
	size := int64(5*mib + 10)
	want := make([]byte, size)
	copy(want[PageSize:], bytes.Repeat([]byte{7}, 100))
	copy(want[4*mib:], bytes.Repeat([]byte{8}, PageSize+1))
	want[size-1] = 9
	file, err := os.Create(filepath.Join(dir, "copy"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	n, err := Copy(file, bytes.NewReader(want), size)
	if err != nil || n != size {
		t.Fatalf("Copy = %d, %v; want %d, nil", n, err, size)
	}
	if !bytes.Equal(readAll(t, file.Name()), want) {
		t.Fatal("the copy's content differs")
	}
	got, err := DataExtents(file, size)
	if err != nil {
		t.Fatal(err)
	}
	wantExtents := []Extent{{Offset: PageSize, Length: PageSize}, {Offset: 4 * mib, Length: 2 * PageSize}, {Offset: size &^ (PageSize - 1), Length: size % PageSize}}
	if !reflect.DeepEqual(got, wantExtents) {
		t.Errorf("the copy's extents are %v, want %v", got, wantExtents)
	}
	if _, err := Copy(file, bytes.NewReader(want[:10]), 20); err != io.EOF {
		t.Errorf("Copy of a short source: %v, want EOF", err)
	}
}

func TestPunchZeros(t *testing.T) {
	dir := t.TempDir()
	requireHoles(t, dir)
	size := int64(3*mib + 100)
	want := make([]byte, size)
	copy(want[mib:], []byte("data"))
	want[size-1] = 1
	path := filepath.Join(dir, "zeros")
	if err := os.WriteFile(path, want, 0644); err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if err := file.Sync(); err != nil {
		t.Fatal(err)
	}
	punched, err := PunchZeros(file, size)
	if err != nil {
		t.Fatal(err)
	}
	// All but the page of "data" and the last, partial, page.
	if wantPunched := size&^(PageSize-1) - PageSize; punched != wantPunched {
		t.Errorf("PunchZeros punched %d bytes, want %d", punched, wantPunched)
	}
	if !bytes.Equal(readAll(t, path), want) {
		t.Fatal("PunchZeros changed the content")
	}
	if got := allocated(t, path); got > 64<<10 {
		t.Errorf("%d bytes stay allocated", got)
	}
}

// archive writes the members of headers, each regular one's content from
// the file of the same index of files, with WriteTar, and returns the
// archive.
func archive(t *testing.T, headers []*tar.Header, files []*os.File) []byte {
	t.Helper()
	var out bytes.Buffer
	tw := tar.NewWriter(&out)
	for i, header := range headers {
		if files[i] == nil {
			if err := tw.WriteHeader(header); err != nil {
				t.Fatal(err)
			}
			continue
		}
		info, err := files[i].Stat()
		if err != nil {
			t.Fatal(err)
		}
		if err := WriteTar(tw, &out, header, files[i], info); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func TestWriteTarSparseMembers(t *testing.T) {
	dir := t.TempDir()
	requireHoles(t, dir)
	size := int64(10*mib + 100)
	sparse, sparseContent := makeSparse(t, dir, "sparse", size, []Extent{{Offset: 0, Length: mib}, {Offset: 9 * mib, Length: 3 * PageSize}})
	empty, emptyContent := makeSparse(t, dir, "holes", 4*mib, nil)
	dense, denseContent := makeSparse(t, dir, "dense", 100<<10, []Extent{{Offset: 0, Length: 100 << 10}})
	mtime := time.Unix(1700000000, 123456789)
	long := strings.Repeat("d", 120) + "/" + strings.Repeat("f", 90)
	headers := []*tar.Header{
		{Typeflag: tar.TypeDir, Name: "dir/", Mode: 0755},
		{Typeflag: tar.TypeReg, Name: "dir/sparse", Mode: 0640, Size: size, Uid: 3000000, Gid: 7, Uname: "someone", ModTime: mtime, AccessTime: mtime, Format: tar.FormatPAX,
			PAXRecords: map[string]string{"SCHILY.xattr.user.note": "a\nb\x00c"}},
		{Typeflag: tar.TypeReg, Name: long, Mode: 0600, Size: 4 * mib, ModTime: mtime},
		{Typeflag: tar.TypeReg, Name: "dense", Mode: 0644, Size: 100 << 10},
		{Typeflag: tar.TypeSymlink, Name: "link", Linkname: "dir/sparse"},
	}
	files := []*os.File{nil, sparse, empty, dense, nil}
	contents := [][]byte{nil, sparseContent, emptyContent, denseContent, nil}
	data := archive(t, headers, files)
	if limit := 2*mib + 64<<10; len(data) > limit {
		t.Errorf("the archive has %d bytes, more than %d", len(data), limit)
	}
	tr := tar.NewReader(bytes.NewReader(data))
	for i, want := range headers {
		got, err := tr.Next()
		if err != nil {
			t.Fatalf("member %d: %v", i, err)
		}
		if got.Name != want.Name || got.Typeflag != want.Typeflag || got.Size != want.Size || got.Mode != want.Mode || got.Uid != want.Uid || got.Gid != want.Gid || got.Uname != want.Uname {
			t.Errorf("member %d: header %+v, want %+v", i, got, want)
		}
		if !want.ModTime.IsZero() && !got.ModTime.Equal(want.ModTime) {
			t.Errorf("member %d: mtime %v, want %v", i, got.ModTime, want.ModTime)
		}
		for key, value := range want.PAXRecords {
			if got.PAXRecords[key] != value {
				t.Errorf("member %d: record %s = %q, want %q", i, key, got.PAXRecords[key], value)
			}
		}
		if wantSparse := i == 1 || i == 2; IsTarSparse(got) != wantSparse {
			t.Errorf("member %d: IsTarSparse = %t, want %t", i, !wantSparse, wantSparse)
		}
		if contents[i] != nil {
			content, err := io.ReadAll(tr)
			if err != nil {
				t.Fatalf("member %d: %v", i, err)
			}
			if !bytes.Equal(content, contents[i]) {
				t.Errorf("member %d: content differs", i)
			}
		}
	}
	if _, err := tr.Next(); err != io.EOF {
		t.Errorf("after the last member: %v, want EOF", err)
	}

	// GNU tar reads the archive too, and leaves the holes holes.
	gnuTar, err := exec.LookPath("tar")
	if err != nil {
		t.Skipf("no tar: %v", err)
	}
	if out, err := exec.Command(gnuTar, "--version").Output(); err != nil || !strings.Contains(string(out), "GNU tar") {
		t.Skipf("tar is not GNU tar: %v", err)
	}
	archivePath := filepath.Join(dir, "archive.tar")
	if err := os.WriteFile(archivePath, data, 0644); err != nil {
		t.Fatal(err)
	}
	extracted := filepath.Join(dir, "extracted")
	if err := os.Mkdir(extracted, 0755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(gnuTar, "-xf", archivePath, "-C", extracted).CombinedOutput(); err != nil {
		t.Fatalf("GNU tar: %v: %s", err, out)
	}
	for i, want := range contents {
		if want == nil {
			continue
		}
		path := filepath.Join(extracted, headers[i].Name)
		if !bytes.Equal(readAll(t, path), want) {
			t.Errorf("GNU tar extracted %s with different content", headers[i].Name)
		}
		if i == 1 || i == 2 {
			if got := allocated(t, path); got > 2*mib {
				t.Errorf("GNU tar extracted %s with %d bytes allocated", headers[i].Name, got)
			}
		}
	}
}

func TestLimitExtents(t *testing.T) {
	for _, test := range []struct {
		name    string
		extents []Extent
		limit   int
		want    []Extent
	}{
		{"within", []Extent{{0, 1}, {3, 1}}, 2, []Extent{{0, 1}, {3, 1}}},
		{"smallest holes", []Extent{{0, 1}, {3, 1}, {10, 1}, {12, 1}}, 2, []Extent{{0, 4}, {10, 3}}},
		{"ties in order", []Extent{{0, 1}, {6, 1}, {12, 1}, {18, 1}}, 3, []Extent{{0, 1}, {6, 1}, {12, 7}}},
		{"one", []Extent{{0, 1}, {6, 1}, {12, 1}}, 1, []Extent{{0, 13}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			before := slices.Clone(test.extents)
			if got := limitExtents(test.extents, test.limit); !reflect.DeepEqual(got, test.want) {
				t.Errorf("limitExtents(%v, %d) = %v, want %v", before, test.limit, got, test.want)
			}
			if !reflect.DeepEqual(test.extents, before) {
				t.Errorf("limitExtents changed its extents to %v", test.extents)
			}
		})
	}
}

// xReader reads as x's at every offset.
type xReader struct{}

func (xReader) ReadAt(b []byte, _ int64) (int, error) {
	for i := range b {
		b[i] = 'x'
	}
	return len(b), nil
}

// TestSparseMapLimit checks that Go's archive/tar, which reads no more than
// 1 MiB of a sparse member's map, reads a map of as many entries as
// WriteTar lists.
func TestSparseMapLimit(t *testing.T) {
	worst := make([]Extent, maxMapEntries)
	for i := range worst {
		worst[i] = Extent{Offset: math.MaxInt64, Length: math.MaxInt64}
	}
	if n := len(encodeSparseMap(worst)); n > maxMapSize {
		t.Errorf("a map of %d entries of 19 digits takes %d bytes, more than %d", maxMapEntries, n, maxMapSize)
	}

	// A member of extentLimit extents of a byte, at offsets of 19 digits,
	// and the entry at its end.
	const size = 9_000_000_000_000_000_000
	const first = 1_000_000_000_000_000_000
	extents := make([]Extent, extentLimit)
	for i := range extents {
		extents[i] = Extent{Offset: first + int64(i)*((size-first)/int64(extentLimit)), Length: 1}
	}
	var out bytes.Buffer
	tw := tar.NewWriter(&out)
	if err := writeSparseMember(&out, &tar.Header{Typeflag: tar.TypeReg, Name: "large", Mode: 0644, Size: size}, extents, xReader{}); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(bytes.NewReader(out.Bytes()))
	header, err := tr.Next()
	if err != nil {
		t.Fatalf("reading a member of %d extents: %v", extentLimit, err)
	}
	if header.Name != "large" || header.Size != size || !IsTarSparse(header) {
		t.Errorf("header %+v, want a sparse member large of %d bytes", header, int64(size))
	}
	if _, err := tr.Next(); err != io.EOF {
		t.Errorf("after the member: %v, want EOF", err)
	}
}

// TestWriteTarMergesExtents checks that a file of more extents of data than
// a map lists is archived with the smallest holes merged into its data.
func TestWriteTarMergesExtents(t *testing.T) {
	dir := t.TempDir()
	requireHoles(t, dir)
	defer func(limit int) { extentLimit = limit }(extentLimit)
	extentLimit = 3
	var extents []Extent
	for i := int64(0); i < 8; i++ {
		extents = append(extents, Extent{Offset: i * mib, Length: PageSize})
	}
	size := int64(16 * mib)
	file, want := makeSparse(t, dir, "many", size, extents)
	data := archive(t, []*tar.Header{{Typeflag: tar.TypeReg, Name: "many", Mode: 0644, Size: size}}, []*os.File{file})
	// The two holes kept are the first two, as all are of a size: the rest
	// of the data, from 2 MiB, is one extent of 5 MiB and a page.
	if least, most := int64(5*mib+3*PageSize), int64(5*mib+16*PageSize); int64(len(data)) < least || int64(len(data)) > most {
		t.Errorf("the archive has %d bytes, want %d to %d", len(data), least, most)
	}
	tr := tar.NewReader(bytes.NewReader(data))
	header, err := tr.Next()
	if err != nil {
		t.Fatal(err)
	}
	if !IsTarSparse(header) || header.Size != size {
		t.Errorf("header %+v, want a sparse member of %d bytes", header, size)
	}
	content, err := io.ReadAll(tr)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(content, want) {
		t.Errorf("content differs")
	}
}
