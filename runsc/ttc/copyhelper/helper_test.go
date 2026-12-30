// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package copyhelper

import (
	"archive/tar"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"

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

// A tar stream cannot hold a socket: a copy leaves it out, as docker cp
// does, and copies the rest. It failed the copy, "archive/tar: sockets not
// supported". A socket named alone copies as nothing.
func TestSocketsAreLeftOut(t *testing.T) {
	source := filepath.Join(t.TempDir(), "tree")
	if err := os.Mkdir(source, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "plain"), []byte("plain"), 0644); err != nil {
		t.Fatal(err)
	}
	// Bound by its relative name, which a long temporary path would not fit.
	t.Chdir(source)
	listener, err := net.Listen("unix", "socket")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	socket := filepath.Join(source, "socket")
	archive := func(source string) ([]string, []string) {
		t.Helper()
		var stream bytes.Buffer
		var skipped []string
		if err := WriteArchiveSkipping(source, false, false, &stream, func(name string) { skipped = append(skipped, name) }); err != nil {
			t.Fatalf("archiving %s: %v", source, err)
		}
		reader := tar.NewReader(&stream)
		var names []string
		for {
			header, err := reader.Next()
			if err == io.EOF {
				return names, skipped
			}
			if err != nil {
				t.Fatal(err)
			}
			names = append(names, header.Name)
		}
	}
	if names, skipped := archive(source); !slices.Equal(names, []string{"tree/", "tree/plain"}) || !slices.Equal(skipped, []string{socket}) {
		t.Fatalf("the archive of a directory holding a socket holds %v, skipping %v", names, skipped)
	}
	if names, skipped := archive(socket); len(names) != 0 || !slices.Equal(skipped, []string{socket}) {
		t.Fatalf("the archive of a socket holds %v, skipping %v", names, skipped)
	}
	var stream bytes.Buffer
	if err := WriteArchive(source, false, false, &stream); err != nil {
		t.Fatal(err)
	}
	destination := t.TempDir()
	if err := ExtractArchive(&stream, destination, false, os.Geteuid(), os.Getegid(), false); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(destination, "tree", "plain")); err != nil || string(got) != "plain" {
		t.Fatalf("the copied file holds %q (%v)", got, err)
	}
	if _, err := os.Lstat(filepath.Join(destination, "tree", "socket")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the socket was copied (%v)", err)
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
		// The copy keeps the mode that the file has: the sandbox that Bazel
		// runs tests in on macOS clears the set-ID bits that a chmod sets.
		info, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		setID := os.ModeSetuid | os.ModeSetgid
		if kept := mode&^setID | info.Mode()&mode&setID; kept != mode {
			t.Logf("%s: the host keeps mode %v of %v", name, kept, mode)
			modes[name] = kept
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

// gnuSparseArchive returns an archive of one member, name, in GNU tar's own
// format, as GNU tar --sparse --format=gnu writes a sparse file: of type 'S',
// with the map of its data in its header, and its data alone after it. The
// file is size bytes, with texts[i] at offsets[i], in order; four at most.
func gnuSparseArchive(name string, size int64, offsets []int64, texts []string) []byte {
	header := make([]byte, 512)
	octal := func(field []byte, value int64) {
		copy(field, fmt.Sprintf("%0*o", len(field)-1, value))
	}
	copy(header[0:100], name)
	octal(header[100:108], 0644)
	octal(header[108:116], int64(os.Geteuid()))
	octal(header[116:124], int64(os.Getegid()))
	var data []byte
	for i, offset := range offsets {
		octal(header[386+i*24:398+i*24], offset)
		octal(header[398+i*24:410+i*24], int64(len(texts[i])))
		data = append(data, texts[i]...)
	}
	octal(header[124:136], int64(len(data)))
	octal(header[136:148], 1700000000)
	header[156] = 'S'
	copy(header[257:265], "ustar  \x00")
	octal(header[483:495], size)
	copy(header[148:156], "        ")
	sum := 0
	for _, b := range header {
		sum += int(b)
	}
	copy(header[148:156], fmt.Sprintf("%06o\x00 ", sum))
	archive := append(header, data...)
	archive = append(archive, make([]byte, (512-len(data)%512)%512)...)
	return append(archive, make([]byte, 1024)...)
}

func TestImportTakesGNUSparseMembers(t *testing.T) {
	const size = 16 << 20
	archive := gnuSparseArchive("sparse", size, []int64{0, 8 << 20}, []string{"head", "middle"})
	if header, err := tar.NewReader(bytes.NewReader(archive)).Next(); err != nil || header.Typeflag != tar.TypeGNUSparse || header.Size != size {
		t.Fatalf("the test's archive reads as %+v, %v", header, err)
	}
	destination := t.TempDir()
	if err := ExtractArchive(bytes.NewReader(archive), destination, false, os.Geteuid(), os.Getegid(), true); err != nil {
		t.Fatal(err)
	}
	name := filepath.Join(destination, "sparse")
	got, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	want := make([]byte, size)
	copy(want, "head")
	copy(want[8<<20:], "middle")
	if !bytes.Equal(got, want) {
		t.Fatal("the file differs from the archive's")
	}
	// Its holes, where the test's file system keeps a file's.
	probe, err := os.Create(filepath.Join(t.TempDir(), "probe"))
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()
	if _, err := probe.WriteAt([]byte("x"), size); err != nil {
		t.Fatal(err)
	}
	var stat unix.Stat_t
	if err := unix.Fstat(int(probe.Fd()), &stat); err != nil {
		t.Fatal(err)
	}
	if stat.Blocks*512 > 1<<20 {
		t.Skipf("the test's file system keeps no holes: %d blocks", stat.Blocks)
	}
	if err := unix.Stat(name, &stat); err != nil {
		t.Fatal(err)
	}
	if stat.Blocks*512 > 1<<20 {
		t.Errorf("the file takes %d bytes of blocks, want at most 1 MiB", stat.Blocks*512)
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

// A host operand whose last element is '.' copies a directory's contents,
// as Docker's cp does, and one with a trailing '/' names a directory: made
// absolute, it still ends in '/.' or '/'.
func TestAbsoluteOperand(t *testing.T) {
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct{ name, want string }{
		{".", cwd + "/."},
		{"./", cwd + "/."},
		{"dir/.", cwd + "/dir/."},
		{"dir/./", cwd + "/dir/."},
		{"./dir", cwd + "/dir"},
		{"dir/..", cwd},
		{"dir/", cwd + "/dir/"},
		{"dir//", cwd + "/dir/"},
		{"dir/../", cwd + "/"},
		{"/", "/"},
		{"/.", "/."},
		{"/abs/dir/.", "/abs/dir/."},
		{"/abs/dir/", "/abs/dir/"},
		{"", cwd},
	} {
		if got, err := AbsoluteOperand(test.name); err != nil || got != test.want {
			t.Errorf("AbsoluteOperand(%q) = %q, %v; want %q", test.name, got, err, test.want)
		}
	}
}

// linkTree makes, in a new directory, d/sub/f, a link lnk to d and a link
// flink to d/sub/f, and returns the directory.
func linkTree(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "d", "sub"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "d", "sub", "f"), []byte("data"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "d"), filepath.Join(root, "lnk")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "d", "sub", "f"), filepath.Join(root, "flink")); err != nil {
		t.Fatal(err)
	}
	return root
}

// A source that ends in '/' or '/.' names the directory that a link at its
// end leads to, as path resolution reads it and Docker's cp copies it; with
// neither, the link goes as a link. A link to a file cannot end in '/'.
func TestSourceSlashFollowsLink(t *testing.T) {
	root := linkTree(t)
	for _, test := range []struct {
		source    string
		directory bool
	}{
		{"/lnk/", true},
		{"/lnk/.", true},
		{"/lnk", false},
	} {
		var archive bytes.Buffer
		if err := WriteArchive(root+test.source, false, false, &archive); err != nil {
			t.Fatalf("WriteArchive(%q): %v", test.source, err)
		}
		out := filepath.Join(t.TempDir(), "out")
		if err := ExtractArchive(&archive, out, false, os.Geteuid(), os.Getegid(), false); err != nil {
			t.Fatalf("extracting %q: %v", test.source, err)
		}
		info, err := os.Lstat(out)
		if err != nil {
			t.Fatal(err)
		}
		if got := info.IsDir(); got != test.directory || !got && info.Mode()&os.ModeSymlink == 0 {
			t.Errorf("copy of %q made mode %v, want a directory: %t, or else a link", test.source, info.Mode(), test.directory)
			continue
		}
		if test.directory {
			if data, err := os.ReadFile(filepath.Join(out, "sub", "f")); err != nil || string(data) != "data" {
				t.Errorf("copy of %q holds sub/f %q, %v", test.source, data, err)
			}
		}
	}
	for _, source := range []string{"/flink/", "/flink/."} {
		if err := WriteArchive(root+source, false, false, io.Discard); !errors.Is(err, syscall.ENOTDIR) {
			t.Errorf("WriteArchive(%q) = %v, want ENOTDIR", source, err)
		}
	}
}

// A copy of a directory's contents that makes its destination gives it the
// source directory's mode and times, as Docker's cp does, where a destination
// that was there keeps its own.
func TestContentsCopyMetadata(t *testing.T) {
	root := t.TempDir()
	source := filepath.Join(root, "src")
	if err := os.Mkdir(source, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "f"), []byte("data"), 0644); err != nil {
		t.Fatal(err)
	}
	stamp := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := os.Chmod(source, 0751); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(source, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	have := filepath.Join(root, "have")
	if err := os.Mkdir(have, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(have, 0710); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		destination string
		mode        os.FileMode
		stamped     bool
	}{
		{filepath.Join(root, "made"), 0751, true},
		{have, 0710, false},
	} {
		var archive bytes.Buffer
		if err := WriteArchive(source+"/.", false, false, &archive); err != nil {
			t.Fatal(err)
		}
		if err := ExtractArchive(&archive, test.destination, false, os.Geteuid(), os.Getegid(), false); err != nil {
			t.Fatalf("copying to %q: %v", test.destination, err)
		}
		info, err := os.Stat(test.destination)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != test.mode || info.ModTime().Equal(stamp) != test.stamped {
			t.Errorf("%s: mode %v, mtime %v; want mode %v, the source's mtime: %t", test.destination, info.Mode().Perm(), info.ModTime(), test.mode, test.stamped)
		}
		if data, err := os.ReadFile(filepath.Join(test.destination, "f")); err != nil || string(data) != "data" {
			t.Errorf("%s/f holds %q, %v", test.destination, data, err)
		}
	}
}

// A copy to a destination that is a symbolic link writes through it, as
// Docker's cp and cp(1) do: the link stays, the file that it leads to, through
// a chain of links or a relative one, gets the copy, and a dangling link's
// file is made.
func TestDestinationLinkWrittenThrough(t *testing.T) {
	root := t.TempDir()
	write := func(name, data string) {
		if err := os.WriteFile(filepath.Join(root, name), []byte(data), 0644); err != nil {
			t.Fatal(err)
		}
	}
	write("src", "new")
	for link, target := range map[string]string{
		"abs":   filepath.Join(root, "tgt"),
		"rel":   "tgt",
		"chain": "rel",
		"dang":  filepath.Join(root, "made"),
	} {
		if err := os.Symlink(target, filepath.Join(root, link)); err != nil {
			t.Fatal(err)
		}
	}
	for _, test := range []struct{ link, target string }{
		{"abs", "tgt"}, {"rel", "tgt"}, {"chain", "tgt"}, {"dang", "made"},
	} {
		write("tgt", "orig")
		var archive bytes.Buffer
		if err := WriteArchive(filepath.Join(root, "src"), false, false, &archive); err != nil {
			t.Fatal(err)
		}
		if err := ExtractArchive(&archive, filepath.Join(root, test.link), false, os.Geteuid(), os.Getegid(), false); err != nil {
			t.Fatalf("copying to %q: %v", test.link, err)
		}
		if info, err := os.Lstat(filepath.Join(root, test.link)); err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Errorf("after a copy to %q, it is no link: %v", test.link, err)
		}
		if data, err := os.ReadFile(filepath.Join(root, test.target)); err != nil || string(data) != "new" {
			t.Errorf("after a copy to %q, %s holds %q, %v", test.link, test.target, data, err)
		}
	}
}

// As Docker's cp copies to a destination that ends in '/', a file needs the
// directory to exist, while a directory makes it.
func TestDestinationSlash(t *testing.T) {
	root := linkTree(t)
	archiveOf := func(source string) *bytes.Buffer {
		var archive bytes.Buffer
		if err := WriteArchive(filepath.Join(root, source), false, false, &archive); err != nil {
			t.Fatal(err)
		}
		return &archive
	}
	extract := func(archive io.Reader, destination string) error {
		return ExtractArchive(archive, destination, false, os.Geteuid(), os.Getegid(), false)
	}
	if err := extract(archiveOf("d/sub/f"), root+"/new/"); err == nil {
		t.Error("a file copied to a new 'new/' made it")
	}
	if _, err := os.Lstat(filepath.Join(root, "new")); !os.IsNotExist(err) {
		t.Errorf("after a file copied to 'new/', new: %v", err)
	}
	if err := extract(archiveOf("d/sub/f"), root+"/d/sub/f/"); err == nil {
		t.Error("a file copied to 'f/', a file, was taken")
	}
	if err := extract(archiveOf("d"), root+"/made/"); err != nil {
		t.Fatalf("a directory copied to a new 'made/': %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(root, "made", "sub", "f")); err != nil || string(data) != "data" {
		t.Errorf("made/sub/f holds %q, %v", data, err)
	}
	if err := extract(archiveOf("d/sub/f"), root+"/lnk/"); err != nil {
		t.Fatalf("a file copied to 'lnk/', a link to a directory: %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(root, "d", "f")); err != nil || string(data) != "data" {
		t.Errorf("d/f holds %q, %v", data, err)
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
