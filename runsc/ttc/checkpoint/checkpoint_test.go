// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package checkpoint

import (
	"archive/tar"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/sparsefile"
	"gvisor.dev/gvisor/runsc/ttc/bundle"
)

func testManifest() Manifest {
	return Manifest{
		SourceBranch: "main",
		Container: bundle.ContainerInfo{
			ID:       "old",
			Name:     "old",
			Digest:   "sha256:test",
			Platform: "linux/amd64",
		},
	}
}

// unpack unpacks the archive at source as Unpack does.
func unpack(source, destination string, leave ...string) (map[string]Section, error) {
	archive, err := os.Open(source)
	if err != nil {
		return nil, err
	}
	defer archive.Close()
	return Unpack(archive, destination, leave...)
}

func TestPackUnpack(t *testing.T) {
	staging := t.TempDir()
	if err := os.MkdirAll(filepath.Join(staging, "state"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staging, "state", "checkpoint.img"), []byte("state"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("checkpoint.img", filepath.Join(staging, "state", "latest")); err != nil {
		t.Fatal(err)
	}
	if err := WriteManifest(staging, testManifest()); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(t.TempDir(), "snapshot.ttc")
	if err := Pack(staging, archive); err != nil {
		t.Fatal(err)
	}
	extracted := filepath.Join(t.TempDir(), "extracted")
	if _, err := unpack(archive, extracted); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(extracted, "state", "checkpoint.img"))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "state" {
		t.Fatalf("checkpoint state = %q, want state", data)
	}
	target, err := os.Readlink(filepath.Join(extracted, "state", "latest"))
	if err != nil {
		t.Fatal(err)
	}
	if target != "checkpoint.img" {
		t.Fatalf("symlink target = %q, want checkpoint.img", target)
	}
	manifest, err := ReadManifest(extracted)
	if err != nil {
		t.Fatal(err)
	}
	if manifest.Container.Digest != "sha256:test" {
		t.Fatalf("manifest = %+v", manifest)
	}
	if err := Pack(staging, archive); err == nil {
		t.Fatal("Pack overwrote an existing checkpoint")
	}
}

// dataExtents returns the [start, end) ranges of data of the file at path.
func dataExtents(t *testing.T, path string) [][2]int64 {
	t.Helper()
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		t.Fatal(err)
	}
	var extents [][2]int64
	for offset := int64(0); offset < info.Size(); {
		data, err := unix.Seek(int(file.Fd()), offset, unix.SEEK_DATA)
		if err != nil {
			break
		}
		hole, err := unix.Seek(int(file.Fd()), data, unix.SEEK_HOLE)
		if err != nil {
			t.Fatal(err)
		}
		extents = append(extents, [2]int64{data, hole})
		offset = hole
	}
	return extents
}

// A sparse file of a checkpoint takes the archive its data alone, and is
// unpacked with its holes; an archive whose member holds the zeros, as older
// builds wrote one, unpacks as it did.
func TestPackUnpackSparseFile(t *testing.T) {
	staging := t.TempDir()
	objects := filepath.Join(staging, "repositories", "r", "objects")
	if err := os.MkdirAll(objects, 0700); err != nil {
		t.Fatal(err)
	}
	const size = 64<<20 + 100
	want := make([]byte, size)
	sparse, err := os.Create(filepath.Join(objects, "sparse"))
	if err != nil {
		t.Fatal(err)
	}
	for _, offset := range []int64{0, 32 << 20, size - 1} {
		data := []byte(fmt.Sprintf("data at %d", offset))
		data = data[:min(int64(len(data)), size-offset)]
		if _, err := sparse.WriteAt(data, offset); err != nil {
			t.Fatal(err)
		}
		copy(want[offset:], data)
	}
	if err := sparse.Truncate(size); err != nil {
		t.Fatal(err)
	}
	if err := sparse.Close(); err != nil {
		t.Fatal(err)
	}
	sourceExtents := dataExtents(t, sparse.Name())
	if len(sourceExtents) != 3 {
		t.Skipf("the file system cannot tell holes: %v", sourceExtents)
	}
	if err := WriteManifest(staging, testManifest()); err != nil {
		t.Fatal(err)
	}
	packed := filepath.Join(t.TempDir(), "sparse.ttc")
	if err := Pack(staging, packed); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(packed)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() > 1<<20 {
		t.Errorf("the archive of a sparse file of %d bytes has %d", size, info.Size())
	}
	extracted := filepath.Join(t.TempDir(), "extracted")
	if _, err := unpack(packed, extracted); err != nil {
		t.Fatal(err)
	}
	unpacked := filepath.Join(extracted, "repositories", "r", "objects", "sparse")
	data, err := os.ReadFile(unpacked)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(data, want) {
		t.Fatal("the unpacked sparse file differs")
	}
	if got := dataExtents(t, unpacked); len(got) != len(sourceExtents) {
		t.Errorf("the unpacked file's extents of data are %v, want %v", got, sourceExtents)
	}

	// An archive of the file as a regular member, zeros and all.
	dense := filepath.Join(t.TempDir(), "dense.ttc")
	out, err := os.Create(dense)
	if err != nil {
		t.Fatal(err)
	}
	tw := tar.NewWriter(out)
	manifest, err := os.ReadFile(filepath.Join(staging, ManifestName))
	if err != nil {
		t.Fatal(err)
	}
	for _, member := range []struct {
		name string
		data []byte
	}{{ManifestName, manifest}, {"repositories/r/objects/sparse", want}} {
		if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: member.name, Mode: 0600, Size: int64(len(member.data))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(member.data); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
	extractedDense := filepath.Join(t.TempDir(), "extracted")
	if _, err := unpack(dense, extractedDense); err != nil {
		t.Fatal(err)
	}
	data, err = os.ReadFile(filepath.Join(extractedDense, "repositories", "r", "objects", "sparse"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(data, want) {
		t.Fatal("the file unpacked from a regular member differs")
	}
}

// Unpack refuses to leave a sparse member in its archive: its content there
// is its map and its data, not the file.
func TestUnpackLeavesNoSparseMember(t *testing.T) {
	dir := t.TempDir()
	file, err := os.Create(filepath.Join(dir, "memory"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if _, err := file.WriteAt([]byte("data"), 0); err != nil {
		t.Fatal(err)
	}
	if err := file.Truncate(8 << 20); err != nil {
		t.Fatal(err)
	}
	info, err := file.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if !sparsefile.MayHaveHoles(info) {
		t.Skip("the file system made no holes")
	}
	path := filepath.Join(dir, "sparse.ttc")
	out, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	tw := tar.NewWriter(out)
	if err := sparsefile.WriteTar(tw, out, &tar.Header{Typeflag: tar.TypeReg, Name: "state/memory", Mode: 0600, Size: info.Size()}, file, info); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
	archive, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer archive.Close()
	if _, err := Unpack(archive, filepath.Join(dir, "unpacked"), "state/memory"); err == nil || !strings.Contains(err.Error(), "is sparse") {
		t.Errorf("Unpack leaving a sparse member: %v, want an error that it is sparse", err)
	}
}

// A member streamed into an archive comes first, its size recorded once it is
// written, and the staging tree's entries follow it: Unpack extracts both.
func TestArchiveStreamsAMemberFirst(t *testing.T) {
	staging := t.TempDir()
	if err := os.MkdirAll(filepath.Join(staging, "state"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staging, "state", "metadata.state"), []byte("metadata"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := WriteManifest(staging, testManifest()); err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(t.TempDir(), "snapshot.ttc")
	archive, err := CreateArchive(filepath.Dir(destination))
	if err != nil {
		t.Fatal(err)
	}
	defer archive.Abort()
	// Not a whole number of blocks, and written in pieces.
	memory := bytes.Repeat([]byte("page"), 3000)
	if err := archive.Stream("state/memory.stream", 0600, func(w *os.File) error {
		for rest := memory; len(rest) != 0; {
			n := min(len(rest), 1000)
			if _, err := w.Write(rest[:n]); err != nil {
				return err
			}
			rest = rest[n:]
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := archive.Stream("state/memory.stream", 0600, func(*os.File) error { return nil }); err == nil {
		t.Fatal("a member was streamed twice")
	}
	if err := archive.Finish(staging); err != nil {
		t.Fatal(err)
	}
	contents, err := io.ReadAll(archive.Contents())
	if err != nil {
		t.Fatal(err)
	}
	if err := archive.Publish(destination); err != nil {
		t.Fatal(err)
	}
	if published, err := os.ReadFile(destination); err != nil || !bytes.Equal(published, contents) {
		t.Fatalf("the published archive differs from its contents (%v)", err)
	}
	file, err := os.Open(destination)
	if err != nil {
		t.Fatal(err)
	}
	first, err := tar.NewReader(file).Next()
	file.Close()
	if err != nil || first.Name != "state/memory.stream" || first.Size != int64(len(memory)) {
		t.Fatalf("the archive begins with %+v (%v), want the streamed member", first, err)
	}
	extracted := filepath.Join(t.TempDir(), "extracted")
	if _, err := unpack(destination, extracted); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string][]byte{"state/memory.stream": memory, "state/metadata.state": []byte("metadata")} {
		got, err := os.ReadFile(filepath.Join(extracted, name))
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("%s holds %d bytes (%v), want %d", name, len(got), err, len(want))
		}
	}
}

// Unpack leaves a member it is asked to in the archive, wherever it is, and
// says where its content is.
func TestUnpackLeavesAMemberInTheArchive(t *testing.T) {
	memory := bytes.Repeat([]byte("page"), 3000)
	staging := t.TempDir()
	if err := os.MkdirAll(filepath.Join(staging, "state"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := WriteManifest(staging, testManifest()); err != nil {
		t.Fatal(err)
	}
	// Packed after the manifest, as a staged file.
	if err := os.WriteFile(filepath.Join(staging, "state", "memory.stream"), memory, 0600); err != nil {
		t.Fatal(err)
	}
	packed := filepath.Join(t.TempDir(), "packed.ttc")
	if err := Pack(staging, packed); err != nil {
		t.Fatal(err)
	}
	// Streamed first.
	if err := os.Remove(filepath.Join(staging, "state", "memory.stream")); err != nil {
		t.Fatal(err)
	}
	streamed := filepath.Join(t.TempDir(), "streamed.ttc")
	archive, err := CreateArchive(filepath.Dir(streamed))
	if err != nil {
		t.Fatal(err)
	}
	defer archive.Abort()
	if err := archive.Stream("state/memory.stream", 0600, func(w *os.File) error {
		_, err := w.Write(memory)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := archive.Finish(staging); err != nil {
		t.Fatal(err)
	}
	if err := archive.Publish(streamed); err != nil {
		t.Fatal(err)
	}
	for _, source := range []string{packed, streamed} {
		file, err := os.Open(source)
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		extracted := filepath.Join(t.TempDir(), "extracted")
		sections, err := Unpack(file, extracted, "state/memory.stream")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(filepath.Join(extracted, "state", "memory.stream")); !os.IsNotExist(err) {
			t.Fatalf("%s: the member left in the archive was extracted (%v)", source, err)
		}
		if _, err := ReadManifest(extracted); err != nil {
			t.Fatalf("%s: %v", source, err)
		}
		section, ok := sections["state/memory.stream"]
		if !ok {
			t.Fatalf("%s: Unpack returned %v, without the member", source, sections)
		}
		got := make([]byte, section.Size)
		if _, err := file.ReadAt(got, section.Offset); err != nil || !bytes.Equal(got, memory) {
			t.Fatalf("%s: the section at %d holds %d bytes (%v), not the member's %d", source, section.Offset, len(got), err, len(memory))
		}
	}
}

// An archive read rather than published is removed, unsynced, by Abort.
func TestArchiveReadAndDiscarded(t *testing.T) {
	staging := t.TempDir()
	if err := WriteManifest(staging, testManifest()); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	archive, err := CreateArchive(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := archive.Finish(staging); err != nil {
		t.Fatal(err)
	}
	header, err := tar.NewReader(archive.Contents()).Next()
	if err != nil || header.Name != "manifest.json" {
		t.Fatalf("the archive begins with %+v (%v), want the manifest", header, err)
	}
	archive.Abort()
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("the discarded archive's directory holds %v (%v)", entries, err)
	}
}

// An archive written into its caller's file stays there once finished, and
// Unpack reads it wherever the file's offset is; one that is not finished is
// emptied by Abort.
func TestWriteArchiveIntoACallersFile(t *testing.T) {
	staging := t.TempDir()
	if err := WriteManifest(staging, testManifest()); err != nil {
		t.Fatal(err)
	}
	file, err := os.Create(filepath.Join(t.TempDir(), "client.ttc"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	unfinished := WriteArchive(file)
	if err := unfinished.Stream("state/memory.stream", 0600, func(w *os.File) error {
		_, err := w.Write([]byte("partial"))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	unfinished.Abort()
	info, err := file.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() != 0 {
		t.Fatalf("an unfinished archive left %d bytes in its caller's file", info.Size())
	}
	archive := WriteArchive(file)
	memory := bytes.Repeat([]byte("page"), 3000)
	if err := archive.Stream("state/memory.stream", 0600, func(w *os.File) error {
		_, err := w.Write(memory)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := archive.Finish(staging); err != nil {
		t.Fatal(err)
	}
	if err := archive.Publish(filepath.Join(t.TempDir(), "elsewhere.ttc")); err == nil {
		t.Fatal("an archive in its caller's file was published")
	}
	archive.Abort()
	if _, err := file.Seek(0, io.SeekEnd); err != nil {
		t.Fatal(err)
	}
	extracted := filepath.Join(t.TempDir(), "extracted")
	sections, err := Unpack(file, extracted, "state/memory.stream")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ReadManifest(extracted); err != nil {
		t.Fatal(err)
	}
	section := sections["state/memory.stream"]
	got := make([]byte, section.Size)
	if _, err := file.ReadAt(got, section.Offset); err != nil || !bytes.Equal(got, memory) {
		t.Fatalf("the section at %d holds %d bytes (%v), not the member's %d", section.Offset, len(got), err, len(memory))
	}
}

// A streamed member's header records a size beyond 8 GiB in its one block.
func TestStreamedHeaderRecordsLargeSizes(t *testing.T) {
	const size = 10 << 30
	header, err := streamedHeader("state/memory.stream", 0600, size)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := tar.NewReader(bytes.NewReader(header)).Next()
	if err != nil || parsed.Name != "state/memory.stream" || parsed.Size != size {
		t.Fatalf("the header reads as %+v (%v), want a member of %d bytes", parsed, err, int64(size))
	}
}

func TestUnpackRejectsFileBeneathSymlink(t *testing.T) {
	archivePath := filepath.Join(t.TempDir(), "bad.ttc")
	file, err := os.Create(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	writer := tar.NewWriter(file)
	entries := []tar.Header{
		{Name: ManifestName, Typeflag: tar.TypeReg, Size: int64(len(`{"format_version":1}`)), Mode: 0600},
		{Name: "mount", Typeflag: tar.TypeSymlink, Linkname: "../../escape", Mode: 0777},
		{Name: "mount/file", Typeflag: tar.TypeReg, Size: 1, Mode: 0600},
	}
	for index := range entries {
		if err := writer.WriteHeader(&entries[index]); err != nil {
			t.Fatal(err)
		}
		switch entries[index].Name {
		case ManifestName:
			if _, err := writer.Write([]byte(`{"format_version":1}`)); err != nil {
				t.Fatal(err)
			}
		case "mount/file":
			if _, err := writer.Write([]byte("x")); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(t.TempDir(), "out")
	if _, err := unpack(archivePath, destination); err == nil {
		t.Fatal("Unpack accepted a file beneath a symlink")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(destination), "escape", "file")); !os.IsNotExist(err) {
		t.Fatalf("symlink traversal target exists: %v", err)
	}
}

func TestUnpackRejectsTraversal(t *testing.T) {
	archivePath := filepath.Join(t.TempDir(), "bad.ttc")
	file, err := os.Create(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	writer := tar.NewWriter(file)
	if err := writer.WriteHeader(&tar.Header{Name: "../escape", Typeflag: tar.TypeReg, Size: 1, Mode: 0600}); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(t.TempDir(), "out")
	if _, err := unpack(archivePath, destination); err == nil {
		t.Fatal("Unpack accepted traversal")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(destination), "escape")); !os.IsNotExist(err) {
		t.Fatalf("traversal target exists: %v", err)
	}
}

func TestReadManifestRejectsRepositorySymlink(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "repositories"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "repositories", "0")); err != nil {
		t.Fatal(err)
	}
	manifest := testManifest()
	manifest.Repositories = []RepositorySnapshot{{Source: "rootfs", Path: "repositories/0"}}
	if err := WriteManifest(root, manifest); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadManifest(root); err == nil {
		t.Fatal("ReadManifest accepted a repository snapshot symlink")
	}
}

func TestReadManifestRejectsSymlinkedSnapshotParent(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "repositories")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(outside, "0"), 0700); err != nil {
		t.Fatal(err)
	}
	manifest := testManifest()
	manifest.Repositories = []RepositorySnapshot{{Source: "rootfs", Path: "repositories/0"}}
	if err := WriteManifest(root, manifest); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadManifest(root); err == nil {
		t.Fatal("ReadManifest followed a symlinked repository parent")
	}
}

// A checkpoint of the format before this one held a gVisor checkpoint that
// only the build which wrote it could restore; reading one says so.
func TestReadManifestRefusesAKernelCheckpoint(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, ManifestName), []byte(`{"format_version":1}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadManifest(root); err == nil || !strings.Contains(err.Error(), "earlier TTC build") {
		t.Fatalf("ReadManifest of a format 1 checkpoint: %v", err)
	}
}

// fileTimes returns the access and modification times of the file at path,
// which it does not follow.
func fileTimes(t *testing.T, path string) (time.Time, time.Time) {
	t.Helper()
	var stat unix.Stat_t
	if err := unix.Lstat(path, &stat); err != nil {
		t.Fatal(err)
	}
	return time.Unix(stat.Atim.Unix()), time.Unix(stat.Mtim.Unix())
}

// A checkpoint's host mount restores with its files' owners, modes, special
// bits too, times, to the nanosecond, and extended attributes, its names of
// one file as names of one file, its FIFOs, and its sparse files' holes,
// which the archive holds no zeros of.
func TestCaptureKeepsHostMountMetadata(t *testing.T) {
	// macOS gives a new file its directory's group rather than its
	// creator's: under /tmp, where the GitLab runner's tests make their
	// temporary directories, wheel's. The source's files take their
	// creator's group from the source directory, and the restore, which
	// makes its files under /tmp too, has to give that group back.
	source := filepath.Join(t.TempDir(), "source")
	if err := os.Mkdir(source, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(source, -1, os.Getegid()); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"dir", "sticky"} {
		if err := os.MkdirAll(filepath.Join(source, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	for name, contents := range map[string]string{"dir/file": "file", "setuid": "setuid", "link1": "linked"} {
		if err := os.WriteFile(filepath.Join(source, name), []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Link(filepath.Join(source, "link1"), filepath.Join(source, "link2")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("dir/file", filepath.Join(source, "symlink")); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(filepath.Join(source, "fifo"), 0600); err != nil {
		t.Fatal(err)
	}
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
	modes := map[string]fs.FileMode{
		".":        0750 | fs.ModeDir,
		"dir":      0710 | fs.ModeDir,
		"dir/file": 0640,
		"setuid":   0755 | fs.ModeSetuid | fs.ModeSetgid,
		"link1":    0604,
		"sticky":   0777 | fs.ModeSticky | fs.ModeDir,
		"fifo":     0620 | fs.ModeNamedPipe,
		"sparse":   0644,
	}
	for name, mode := range modes {
		path := filepath.Join(source, name)
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		// The sandbox that Bazel runs tests in on macOS clears the set-ID
		// bits that a chmod sets: the restore keeps those the file has.
		info, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		setID := fs.ModeSetuid | fs.ModeSetgid
		if kept := mode&^setID | info.Mode()&mode&setID; kept != mode {
			t.Logf("%s: the host keeps mode %v of %v", name, kept, mode)
			modes[name] = kept
		}
	}
	xattrs := true
	if err := unix.Lsetxattr(filepath.Join(source, "dir", "file"), "user.ttc", []byte("value\x00binary"), 0); err != nil {
		if !errors.Is(err, unix.ENOTSUP) {
			t.Fatal(err)
		}
		xattrs = false
	}
	// Times of each file, all different, with nanoseconds, of directories
	// once their entries are there, each access after the modification:
	// macOS moves an earlier access time to the next read of the file, as a
	// scan of each file written by an antivirus is.
	times := make(map[string][2]time.Time)
	for index, name := range []string{"dir/file", "setuid", "link1", "symlink", "fifo", "sparse", "sticky", "dir", "."} {
		atime := time.Date(2002, 3, 4, 5, 6, 7, 200+index, time.UTC)
		mtime := time.Date(2001, 2, 3, 4, 5, 6, 100+index, time.UTC)
		ts := []unix.Timespec{unix.NsecToTimespec(atime.UnixNano()), unix.NsecToTimespec(mtime.UnixNano())}
		if err := unix.UtimesNanoAt(unix.AT_FDCWD, filepath.Join(source, name), ts, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			t.Fatal(err)
		}
		times[name] = [2]time.Time{atime, mtime}
	}
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, []byte("bound file"), 0600); err != nil {
		t.Fatal(err)
	}
	fileModified := time.Date(2003, 4, 5, 6, 7, 8, 9, time.UTC)
	if err := os.Chtimes(file, fileModified, fileModified); err != nil {
		t.Fatal(err)
	}

	staging := t.TempDir()
	manifest := testManifest()
	manifest.HostMounts = []HostMountSnapshot{
		{MountIndex: 2, Source: "/data", Path: "host-mounts/2"},
		{MountIndex: 5, Source: "/file", Path: "host-mounts/5"},
	}
	if err := WriteManifest(staging, manifest); err != nil {
		t.Fatal(err)
	}
	archive, err := CreateArchive(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer archive.Abort()
	if err := archive.Capture("host-mounts/2", source); err != nil {
		t.Fatal(err)
	}
	if err := archive.Capture("host-mounts/5", file); err != nil {
		t.Fatal(err)
	}
	if err := archive.Capture("host-mounts/5", file); err == nil {
		t.Error("captured host-mounts/5 twice")
	}
	if err := archive.Capture("state/x", file); err == nil {
		t.Error("captured a host mount outside host-mounts")
	}
	if err := archive.Finish(staging); err != nil {
		t.Fatal(err)
	}
	published := filepath.Join(t.TempDir(), "checkpoint.ttc")
	if err := archive.Publish(published); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(published)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() > 1<<20 {
		t.Errorf("the archive has %d bytes: it holds the zeros of a sparse file", info.Size())
	}

	extracted := filepath.Join(t.TempDir(), "extracted")
	if _, err := unpack(published, extracted); err != nil {
		t.Fatal(err)
	}
	restored := filepath.Join(extracted, "host-mounts", "2")
	for name, want := range times {
		atime, mtime := fileTimes(t, filepath.Join(restored, name))
		if !atime.Equal(want[0]) || !mtime.Equal(want[1]) {
			t.Errorf("%s: times %v, %v; want %v, %v", name, atime, mtime, want[0], want[1])
		}
	}
	for name, want := range modes {
		info, err := os.Lstat(filepath.Join(restored, name))
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode() != want {
			t.Errorf("%s: mode %v, want %v", name, info.Mode(), want)
		}
		if stat := info.Sys().(*syscall.Stat_t); int(stat.Uid) != os.Geteuid() || int(stat.Gid) != os.Getegid() {
			t.Errorf("%s: owner %d:%d, want %d:%d", name, stat.Uid, stat.Gid, os.Geteuid(), os.Getegid())
		}
	}
	if target, err := os.Readlink(filepath.Join(restored, "symlink")); err != nil || target != "dir/file" {
		t.Errorf("symlink: (%q, %v), want dir/file", target, err)
	}
	link1, err := os.Lstat(filepath.Join(restored, "link1"))
	if err != nil {
		t.Fatal(err)
	}
	link2, err := os.Lstat(filepath.Join(restored, "link2"))
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(link1, link2) || link1.Sys().(*syscall.Stat_t).Nlink != 2 {
		t.Errorf("link1 and link2 are not one file of two names")
	}
	if data, err := os.ReadFile(filepath.Join(restored, "link2")); err != nil || string(data) != "linked" {
		t.Errorf("link2: (%q, %v)", data, err)
	}
	if extents := dataExtents(t, filepath.Join(restored, "sparse")); len(extents) != 1 || extents[0][1]-extents[0][0] > 1<<20 {
		t.Errorf("sparse: data %v, want one extent with holes about it", extents)
	}
	if xattrs {
		value, err := unix.Lgetxattr(filepath.Join(restored, "dir", "file"), "user.ttc", make([]byte, 64))
		if err != nil || value != len("value\x00binary") {
			t.Errorf("dir/file: user.ttc (%d bytes, %v)", value, err)
		}
	}
	data, err := os.ReadFile(filepath.Join(extracted, "host-mounts", "5"))
	if err != nil || string(data) != "bound file" {
		t.Fatalf("host-mounts/5: (%q, %v)", data, err)
	}
	if _, mtime := fileTimes(t, filepath.Join(extracted, "host-mounts", "5")); !mtime.Equal(fileModified) {
		t.Errorf("host-mounts/5: modified %v, want %v", mtime, fileModified)
	}
	if _, err := ReadManifest(extracted); err != nil {
		t.Fatal(err)
	}
}

// A host mount that a checkpoint of an earlier build captured, its staged
// copy packed with the owner root and its permissions alone, restores with
// its permissions as they were, which the umask does not narrow, and the
// times of the copies.
func TestUnpackAnEarlierBuildsHostMount(t *testing.T) {
	staging := t.TempDir()
	mount := filepath.Join(staging, "host-mounts", "1")
	if err := os.MkdirAll(mount, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mount, "file"), []byte("file"), 0600); err != nil {
		t.Fatal(err)
	}
	copied := time.Date(2005, 6, 7, 8, 9, 10, 0, time.UTC)
	for name, mode := range map[string]fs.FileMode{"file": 0666, ".": 0755} {
		if err := os.Chmod(filepath.Join(mount, name), mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(filepath.Join(mount, name), copied, copied); err != nil {
			t.Fatal(err)
		}
	}
	manifest := testManifest()
	manifest.HostMounts = []HostMountSnapshot{{MountIndex: 1, Source: "/data", Path: "host-mounts/1"}}
	if err := WriteManifest(staging, manifest); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(t.TempDir(), "earlier.ttc")
	if err := Pack(staging, archive); err != nil {
		t.Fatal(err)
	}
	extracted := filepath.Join(t.TempDir(), "extracted")
	if _, err := unpack(archive, extracted); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]fs.FileMode{"file": 0666, ".": 0755 | fs.ModeDir} {
		path := filepath.Join(extracted, "host-mounts", "1", name)
		info, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		if _, mtime := fileTimes(t, path); info.Mode() != want || !mtime.Equal(copied) {
			t.Errorf("%s: mode %v, modified %v; want %v, %v", name, info.Mode(), mtime, want, copied)
		}
	}
}

// writeArchive writes an archive of headers, each regular file of one byte,
// and returns its path.
func writeArchive(t *testing.T, headers []tar.Header) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "archive.ttc")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	writer := tar.NewWriter(file)
	for index := range headers {
		header := &headers[index]
		if header.Typeflag == tar.TypeReg {
			header.Size = 1
		}
		if err := writer.WriteHeader(header); err != nil {
			t.Fatal(err)
		}
		if header.Typeflag == tar.TypeReg {
			if _, err := writer.Write([]byte("x")); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

// An archive's hard link names a regular file before it of its host mount,
// and its FIFOs are of host mounts.
func TestUnpackRejectsLinksBeyondAHostMount(t *testing.T) {
	for _, test := range []struct {
		name    string
		headers []tar.Header
		// want is what the refusal says.
		want string
	}{
		{
			name: "link outside the host mounts",
			want: "not within a host mount",
			headers: []tar.Header{
				{Name: "state/file", Typeflag: tar.TypeReg, Mode: 0600},
				{Name: "state/link", Typeflag: tar.TypeLink, Linkname: "state/file"},
			},
		},
		{
			name: "link to another host mount's file",
			want: "not within a host mount",
			headers: []tar.Header{
				{Name: "host-mounts/1/file", Typeflag: tar.TypeReg, Mode: 0600},
				{Name: "host-mounts/2", Typeflag: tar.TypeDir, Mode: 0700},
				{Name: "host-mounts/2/link", Typeflag: tar.TypeLink, Linkname: "host-mounts/1/file"},
			},
		},
		{
			name: "link to a file outside the host mounts",
			want: "not within a host mount",
			headers: []tar.Header{
				{Name: "manifest", Typeflag: tar.TypeReg, Mode: 0600},
				{Name: "host-mounts/2/link", Typeflag: tar.TypeLink, Linkname: "manifest"},
			},
		},
		{
			name: "link to a symlink",
			want: "no regular file before it",
			headers: []tar.Header{
				{Name: "host-mounts/1/symlink", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"},
				{Name: "host-mounts/1/link", Typeflag: tar.TypeLink, Linkname: "host-mounts/1/symlink"},
			},
		},
		{
			name: "link to a file after it",
			want: "no regular file before it",
			headers: []tar.Header{
				{Name: "host-mounts/1/link", Typeflag: tar.TypeLink, Linkname: "host-mounts/1/file"},
				{Name: "host-mounts/1/file", Typeflag: tar.TypeReg, Mode: 0600},
			},
		},
		{
			name: "FIFO outside the host mounts",
			want: "unsupported checkpoint archive entry",
			headers: []tar.Header{
				{Name: "state/fifo", Typeflag: tar.TypeFifo, Mode: 0600},
			},
		},
		{
			name: "device in a host mount",
			want: "unsupported checkpoint archive entry",
			headers: []tar.Header{
				{Name: "host-mounts/1/null", Typeflag: tar.TypeChar, Mode: 0666, Devmajor: 1, Devminor: 3},
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			destination := filepath.Join(t.TempDir(), "out")
			if _, err := unpack(writeArchive(t, test.headers), destination); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("unpacking the archive: %v, want an error that says %q", err, test.want)
			}
			if _, err := os.Lstat(destination); !os.IsNotExist(err) {
				t.Errorf("the archive left %s: %v", destination, err)
			}
		})
	}
}
