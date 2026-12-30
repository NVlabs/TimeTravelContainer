// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	specs "github.com/opencontainers/runtime-spec/specs-go"
	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/ttcvolume"
	"gvisor.dev/gvisor/runsc/specutils"
	ttcbundle "gvisor.dev/gvisor/runsc/ttc/bundle"
	"gvisor.dev/gvisor/runsc/ttc/cluster"
	"gvisor.dev/gvisor/runsc/ttc/copyhelper"
)

func TestDistributedCopyRoute(t *testing.T) {
	upload, ok, err := parseDistributedCopyRoute([]string{"cp", "-aL", "/host/source", "demo@main:/guest/destination"})
	if err != nil || !ok {
		t.Fatalf("parse upload = (%+v, %t, %v)", upload, ok, err)
	}
	if upload.sourceContainer || !upload.destContainer || !upload.opts.archive || !upload.opts.followLink {
		t.Fatalf("upload route = %+v", upload)
	}
	download, ok, err := parseDistributedCopyRoute([]string{"cp", "demo@main:/guest/source", "/host/destination"})
	if err != nil || !ok || !download.sourceContainer || download.destContainer {
		t.Fatalf("parse download = (%+v, %t, %v)", download, ok, err)
	}
	if got := distributedCopyArgs(upload.opts, "-", upload.destination); strings.Join(got, "\x00") != "cp\x00--archive\x00--follow-link\x00-\x00demo@main:/guest/destination" {
		t.Fatalf("rewritten upload = %q", got)
	}
	// The node of the container writes the archive that this daemon unpacks,
	// with sparse members.
	if got := distributedCopyDownloadArgs(download); strings.Join(got, "\x00") != "cp\x00--ttc-sparse-output\x00demo@main:/guest/source\x00-" {
		t.Fatalf("rewritten download = %q", got)
	}
	if download.opts.sparseOutput {
		t.Fatal("the rewrite changed the route")
	}
	opts, _, _, err := parseCopyCommandArgs(distributedCopyDownloadArgs(download)[1:])
	if err != nil || !opts.sparseOutput {
		t.Fatalf("the rewritten download parses as (%+v, %v)", opts, err)
	}
}

func TestDaemonStdinFrameReader(t *testing.T) {
	payload := bytes.Repeat([]byte("distributed-copy"), 8192)
	reader := bufio.NewReader(&daemonStdinFrameReader{raw: bytes.NewReader(payload)})
	var got bytes.Buffer
	for {
		typ, frame, err := readDaemonFrame(reader)
		if err != nil {
			t.Fatal(err)
		}
		switch typ {
		case daemonFrameStdin:
			got.Write(frame)
		case daemonFrameEOF:
			if got.String() != string(payload) {
				t.Fatalf("framed payload size=%d, want %d", got.Len(), len(payload))
			}
			return
		default:
			t.Fatalf("unexpected frame %q", typ)
		}
	}
}

func TestDistributedCopyUploadConsumesFlowControl(t *testing.T) {
	flow := newDaemonStdinFlow()
	payload := bytes.Repeat([]byte("large-distributed-copy"), daemonStdinWindowBytes/(len("large-distributed-copy"))*3)
	framed := bufio.NewReader(&daemonStdinFrameReader{raw: bytes.NewReader(payload), flow: flow})
	var response bytes.Buffer
	var responseMu sync.Mutex
	var received bytes.Buffer
	done := make(chan error, 1)
	go func() {
		for {
			typ, frame, err := readDaemonFrame(framed)
			if err != nil {
				done <- err
				return
			}
			switch typ {
			case daemonFrameStdin:
				received.Write(frame)
				if err := flow.acknowledge(len(frame)); err != nil {
					done <- err
					return
				}
			case daemonFrameEOF:
				done <- nil
				return
			default:
				done <- fmt.Errorf("unexpected frame %q", typ)
				return
			}
		}
	}()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(received.Bytes(), payload) {
		t.Fatalf("received %d bytes, want %d", received.Len(), len(payload))
	}
	// Keep imports and the framing writer exercised together; the network
	// response filter forwards non-acknowledgement frames unchanged.
	if err := writeDaemonStatus(&response, &responseMu, 0); err != nil {
		t.Fatal(err)
	}
}

func TestDaemonCopyArchiveReader(t *testing.T) {
	var frames bytes.Buffer
	var mu sync.Mutex
	if err := writeDaemonFrame(&frames, &mu, daemonFrameStdout, []byte("first")); err != nil {
		t.Fatal(err)
	}
	if err := writeDaemonFrame(&frames, &mu, daemonFrameStderr, []byte("diagnostic")); err != nil {
		t.Fatal(err)
	}
	if err := writeDaemonFrame(&frames, &mu, daemonFrameStdout, []byte("second")); err != nil {
		t.Fatal(err)
	}
	if err := writeDaemonStatus(&frames, &mu, 7); err != nil {
		t.Fatal(err)
	}
	reader := newDaemonCopyArchiveReader(&frames)
	got, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "firstsecond" || reader.diagnostic.String() != "diagnostic" || !reader.statusSeen || reader.status != 7 {
		t.Fatalf("archive=%q diagnostic=%q status=(%t,%d)", got, reader.diagnostic.String(), reader.statusSeen, reader.status)
	}
}

func TestParseCopyCommandArgs(t *testing.T) {
	opts, source, destination, err := parseCopyCommandArgs([]string{"-aL", "demo@child:/src/.", "/tmp/dest"})
	if err != nil {
		t.Fatal(err)
	}
	if !opts.archive || !opts.followLink || source != "demo@child:/src/." || destination != "/tmp/dest" {
		t.Fatalf("parseCopyCommandArgs = (%+v, %q, %q), want both options and original operands", opts, source, destination)
	}
	if _, _, _, err := parseCopyCommandArgs([]string{"--bogus", "a", "b"}); err == nil {
		t.Fatal("unknown option unexpectedly accepted")
	}
	// Docker's -q, which quiets a progress that ttc cp does not show.
	for _, args := range [][]string{
		{"-q", "demo@main:/x", "out"},
		{"--quiet", "demo@main:/x", "out"},
		{"-aqL", "demo@main:/x", "out"},
	} {
		opts, source, destination, err := parseCopyCommandArgs(args)
		if err != nil || source != "demo@main:/x" || destination != "out" || opts.archive != (args[0] == "-aqL") {
			t.Errorf("parseCopyCommandArgs(%q) = (%+v, %q, %q, %v)", args, opts, source, destination, err)
		}
	}
	// An empty operand, as Docker's cp refuses it.
	for _, test := range []struct {
		args []string
		want string
	}{
		{[]string{"", "demo@main:/x"}, "source can not be empty"},
		{[]string{"-a", "", "demo@main:/x"}, "source can not be empty"},
		{[]string{"demo@main:/x", ""}, "destination can not be empty"},
	} {
		if _, _, _, err := parseCopyCommandArgs(test.args); err == nil || err.Error() != test.want {
			t.Errorf("parseCopyCommandArgs(%q) = %v, want the error %q", test.args, err, test.want)
		}
	}
}

func TestSplitCopyContainerEndpoint(t *testing.T) {
	for _, test := range []struct {
		value     string
		container bool
		target    selector
		path      string
	}{
		{"demo@child:/src/.", true, selector{container: "demo", branch: "child"}, "/src/."},
		{"demo@main:relative", true, selector{container: "demo", branch: defaultBranchID}, "/relative"},
		{"demo@main:/.", true, selector{container: "demo", branch: defaultBranchID}, "/"},
		// A trailing '/' names a directory, as Docker's cp reads it.
		{"demo@main:/lnk/", true, selector{container: "demo", branch: defaultBranchID}, "/lnk/"},
		{"demo@main:/d//", true, selector{container: "demo", branch: defaultBranchID}, "/d/"},
		{"demo@main:/d/./", true, selector{container: "demo", branch: defaultBranchID}, "/d/."},
		{"demo@main:.", true, selector{container: "demo", branch: defaultBranchID}, "/"},
		{"demo@main:", true, selector{container: "demo", branch: defaultBranchID}, "/"},
		{"demo@main:/", true, selector{container: "demo", branch: defaultBranchID}, "/"},
		{"demo@main:/d/..", true, selector{container: "demo", branch: defaultBranchID}, "/"},
		{"./local:name", false, selector{}, ""},
		{"/tmp/local", false, selector{}, ""},
	} {
		got, container, err := splitCopyContainerEndpoint(test.value)
		if err != nil {
			t.Fatalf("splitCopyContainerEndpoint(%q): %v", test.value, err)
		}
		if container != test.container || got != (copyContainerEndpoint{target: test.target, path: test.path}) {
			t.Errorf("splitCopyContainerEndpoint(%q) = (%+v, %t), want (%+v, %t)", test.value, got, container, copyContainerEndpoint{target: test.target, path: test.path}, test.container)
		}
	}
}

func TestOfflineCopySpecSelectsPersistentBranchAndHelper(t *testing.T) {
	repositories := []specutils.TTCVolumeRepository{
		{Source: specutils.TTCRootfsUpperSource, Path: "/data/root", Branch: ttcvolume.MainBranch, CopyMode: string(ttcvolume.CopyModeReflink)},
		{Source: "/run/ttc/volumes/data", Path: "/data/volume", Branch: ttcvolume.MainBranch, CopyMode: string(ttcvolume.CopyModeReflink)},
	}
	encoded, err := json.Marshal(repositories)
	if err != nil {
		t.Fatal(err)
	}
	original := &specs.Spec{
		Process: &specs.Process{
			Args:     []string{"/image-entrypoint"},
			Terminal: true,
			User:     specs.User{UID: 1000, GID: 1000},
		},
		Root: &specs.Root{Path: "/image"},
		Linux: &specs.Linux{
			CgroupsPath: "ttc/original",
			Resources:   &specs.LinuxResources{},
		},
		Annotations: map[string]string{
			specutils.AnnotationTTCVolumeRepositories:  string(encoded),
			"dev.timetravelcontainer.internal-console": "init",
			ttcbundle.PidsLimitAnnotation:              "sentry",
		},
	}
	cloned, err := offlineCopySpec(original, ttcbundle.ContainerInfo{ID: "family"}, "child", []string{"export", "/tmp/value"})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := cloned.Process.Args, []string{"ttc", copyHelperArg, "export", "/tmp/value"}; strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("helper args = %q, want %q", got, want)
	}
	if cloned.Process.Terminal || cloned.Process.User.UID != 0 || cloned.Process.Capabilities == nil {
		t.Fatalf("helper process = %+v", cloned.Process)
	}
	if cloned.Linux.CgroupsPath != "" || cloned.Linux.Resources != nil {
		t.Fatalf("offline helper retained cgroup settings: %+v", cloned.Linux)
	}
	if _, ok := cloned.Annotations["dev.timetravelcontainer.internal-console"]; ok {
		t.Fatal("offline helper retained TTC console interception")
	}
	if _, ok := cloned.Annotations[ttcbundle.PidsLimitAnnotation]; ok {
		t.Fatal("offline helper retained Sentry PID-limit marker after dropping Linux resources")
	}
	gotRepositories, err := specutils.TTCVolumeRepositories(cloned)
	if err != nil {
		t.Fatal(err)
	}
	wantBranch := ttcvolume.ScopedBranchID("family", "child")
	for _, repository := range gotRepositories {
		if repository.Branch != wantBranch {
			t.Fatalf("repository %q branch = %q, want %q", repository.Source, repository.Branch, wantBranch)
		}
	}
	if original.Process.Args[0] != "/image-entrypoint" || original.Linux.CgroupsPath != "ttc/original" {
		t.Fatal("offline copy mutated the stored container spec")
	}
}

func TestOfflineCopySpecRejectsLegacyWritableRoot(t *testing.T) {
	_, err := offlineCopySpec(&specs.Spec{
		Process: &specs.Process{Args: []string{"true"}},
		Root:    &specs.Root{Path: "/image"},
	}, ttcbundle.ContainerInfo{ID: "family"}, defaultBranchID, []string{"export", "/"})
	if err == nil || !strings.Contains(err.Error(), "predates persistent rootfs") {
		t.Fatalf("offlineCopySpec error = %v", err)
	}
}

func TestOpenEmbeddedGuestCopyHelper(t *testing.T) {
	previous := guestCopyHelper
	t.Cleanup(func() { SetGuestCopyHelper(previous) })
	want := []byte("guest-elf-fixture")
	SetGuestCopyHelper(want)
	// Every copy gets a descriptor of its own for the one staged file.
	for i := 0; i < 2; i++ {
		helper, err := (&runtimeBackend{}).openCopyHelper()
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(io.NewSectionReader(helper, 0, int64(len(want))+1))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("embedded helper = %q, want %q", got, want)
		}
		if _, err := os.Stat(helper.Name()); !os.IsNotExist(err) {
			t.Fatalf("embedded helper path remains after open: %v", err)
		}
		if err := helper.Close(); err != nil {
			t.Fatal(err)
		}
	}
	// Another helper replaces the staged one.
	want = []byte("another-guest-elf-fixture")
	SetGuestCopyHelper(want)
	helper, err := (&runtimeBackend{}).openCopyHelper()
	if err != nil {
		t.Fatal(err)
	}
	defer helper.Close()
	got, err := io.ReadAll(io.NewSectionReader(helper, 0, int64(len(want))+1))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("replaced embedded helper = %q, want %q", got, want)
	}
}

func TestNormalizeCopyCommandArgsResolvesHostPath(t *testing.T) {
	args, err := normalizeCopyCommandArgs([]string{"cp", "-a", "local/.", "demo@main:/dest"})
	if err != nil {
		t.Fatal(err)
	}
	want, err := filepath.Abs("local")
	if err != nil {
		t.Fatal(err)
	}
	if got := args[len(args)-2]; got != want+string(filepath.Separator)+"." {
		t.Fatalf("normalized source=%q, want %q", got, want+string(filepath.Separator)+".")
	}
	if args[len(args)-1] != "demo@main:/dest" {
		t.Fatalf("container destination changed to %q", args[len(args)-1])
	}
	// '.' itself, as Docker's cp tells it, copies a directory's contents.
	cwd := filepath.Dir(want)
	for _, test := range []struct{ name, want string }{
		{".", cwd + "/."},
		{"local/./", want + "/."},
		{"/.", "/."},
		{"local/", want + "/"},
	} {
		args, err := normalizeCopyCommandArgs([]string{"cp", test.name, "demo@main:/dest"})
		if err != nil {
			t.Fatal(err)
		}
		if got := args[len(args)-2]; got != test.want {
			t.Errorf("normalized %q = %q, want %q", test.name, got, test.want)
		}
	}
}

// A copy of a directory's contents that makes its destination on the host
// gives it the source directory's mode and times, as Docker's cp does, where
// a destination that was there keeps its own.
func TestCopyContentsMetadata(t *testing.T) {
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
		if err := writeCopyArchive(source+"/.", false, &archive); err != nil {
			t.Fatal(err)
		}
		if err := extractCopyArchive(&archive, test.destination, false, os.Geteuid(), os.Getegid(), false); err != nil {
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

// A copy to a host destination that is a symbolic link writes through it, as
// Docker's cp and cp(1) do: the link stays, the file that it leads to, through
// a chain of links or a relative one, gets the copy, and a dangling link's
// file is made.
func TestCopyToLinkWritesThrough(t *testing.T) {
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
		if err := writeCopyArchive(filepath.Join(root, "src"), false, &archive); err != nil {
			t.Fatal(err)
		}
		if err := extractCopyArchive(&archive, filepath.Join(root, test.link), false, os.Geteuid(), os.Getegid(), false); err != nil {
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

// The host side of ttc cp reads a trailing '/' as Docker's cp does: a source
// that ends in '/' or '/.' names the directory that a link at its end leads
// to, and a destination that ends in '/' must exist for a file, while a
// directory copied there makes it.
func TestCopyArchiveSlashes(t *testing.T) {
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
	copyTo := func(source, destination string) error {
		var archive bytes.Buffer
		if err := writeCopyArchive(source, false, &archive); err != nil {
			return err
		}
		return extractCopyArchive(&archive, destination, false, os.Geteuid(), os.Getegid(), false)
	}
	for i, source := range []string{root + "/lnk/", root + "/lnk/."} {
		out := filepath.Join(root, fmt.Sprintf("out%d", i))
		if err := copyTo(source, out); err != nil {
			t.Fatalf("copying %q: %v", source, err)
		}
		if info, err := os.Lstat(out); err != nil || !info.IsDir() {
			t.Errorf("copy of %q is not a directory: %v", source, err)
		}
		if data, err := os.ReadFile(filepath.Join(out, "sub", "f")); err != nil || string(data) != "data" {
			t.Errorf("copy of %q holds sub/f %q, %v", source, data, err)
		}
	}
	if err := copyTo(root+"/lnk", filepath.Join(root, "outlink")); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Lstat(filepath.Join(root, "outlink")); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Errorf("copy of 'lnk' is not a link: %v", err)
	}
	if err := copyTo(root+"/flink/", filepath.Join(root, "outf")); !errors.Is(err, unix.ENOTDIR) {
		t.Errorf("copy of 'flink/' = %v, want ENOTDIR", err)
	}
	if err := copyTo(root+"/d/sub/f", root+"/new/"); err == nil {
		t.Error("a file copied to a new 'new/' made it")
	}
	if err := copyTo(root+"/d", root+"/made/"); err != nil {
		t.Fatalf("a directory copied to a new 'made/': %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(root, "made", "sub", "f")); err != nil || string(data) != "data" {
		t.Errorf("made/sub/f holds %q, %v", data, err)
	}
}

func TestCopyArchiveRoundTrip(t *testing.T) {
	sourceParent := t.TempDir()
	source := filepath.Join(sourceParent, "tree")
	if err := os.Mkdir(source, 0751); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(source, "nested"), 0750); err != nil {
		t.Fatal(err)
	}
	regular := filepath.Join(source, "nested", "file")
	if err := os.WriteFile(regular, []byte("payload\x00with binary"), 0640); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(regular, filepath.Join(source, "hard")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("nested/file", filepath.Join(source, "symbolic")); err != nil {
		t.Fatal(err)
	}

	var archive bytes.Buffer
	if err := writeCopyArchive(source, false, &archive); err != nil {
		t.Fatal(err)
	}
	destination := t.TempDir()
	if err := extractCopyArchive(&archive, destination, false, os.Geteuid(), os.Getegid(), false); err != nil {
		t.Fatal(err)
	}
	copied := filepath.Join(destination, "tree")
	data, err := os.ReadFile(filepath.Join(copied, "nested", "file"))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "payload\x00with binary" {
		t.Errorf("copied data=%q", data)
	}
	link, err := os.Readlink(filepath.Join(copied, "symbolic"))
	if err != nil || link != "nested/file" {
		t.Errorf("symlink=(%q, %v), want nested/file", link, err)
	}
	first, err := os.Stat(filepath.Join(copied, "nested", "file"))
	if err != nil {
		t.Fatal(err)
	}
	second, err := os.Stat(filepath.Join(copied, "hard"))
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(first, second) {
		t.Error("hard link was materialized as a distinct file")
	}
}

// A copy keeps the setuid, setgid and sticky bits of the files it copies.
func TestCopyArchiveKeepsSpecialModeBits(t *testing.T) {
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
	var archive bytes.Buffer
	if err := writeCopyArchive(source, false, &archive); err != nil {
		t.Fatal(err)
	}
	destination := t.TempDir()
	if err := extractCopyArchive(&archive, destination, false, os.Geteuid(), os.Getegid(), false); err != nil {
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
func TestExtractCopyArchiveKeepsAttributesOfReadOnlyFiles(t *testing.T) {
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
	if err := extractCopyArchive(&stream, destination, false, os.Geteuid(), os.Getegid(), false); err != nil {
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

// A copy into a container sends the data of a sparse file alone, which the
// container's helper unpacks with its holes; a copy out of one unpacks each
// page of zeros as a hole.
func TestCopyArchiveKeepsHoles(t *testing.T) {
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
	var archive bytes.Buffer
	if err := writeCopyArchive(source, false, &archive); err != nil {
		t.Fatal(err)
	}
	if archive.Len() > 1<<20 {
		t.Errorf("the archive of the sparse file takes %d bytes, want at most 1 MiB", archive.Len())
	}
	helperDestination := t.TempDir()
	if err := copyhelper.ExtractArchive(bytes.NewReader(archive.Bytes()), helperDestination, false, os.Geteuid(), os.Getegid(), false); err != nil {
		t.Fatal(err)
	}
	check(t, helperDestination)

	var exported bytes.Buffer
	if err := copyhelper.WriteArchive(source, false, true, &exported); err != nil {
		t.Fatal(err)
	}
	destination := t.TempDir()
	if err := extractCopyArchive(&exported, destination, false, os.Geteuid(), os.Getegid(), false); err != nil {
		t.Fatal(err)
	}
	check(t, destination)

	// A copy to a host path from a container on another node: there its
	// helper writes the archive, as the cp that this daemon routes asks,
	// which this daemon unpacks.
	var routedArchive atomic.Int64
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request daemonRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil || len(request.Args) == 0 {
			http.Error(w, fmt.Sprintf("request %q: %v", request.Args, err), http.StatusBadRequest)
			return
		}
		opts, _, _, err := parseCopyCommandArgs(request.Args[1:])
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var archive bytes.Buffer
		if err := copyhelper.WriteArchive(source, opts.followLink, opts.sparseOutput, &archive); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		routedArchive.Store(int64(archive.Len()))
		var mu sync.Mutex
		_ = writeDaemonFrame(w, &mu, daemonFrameStdout, archive.Bytes())
		_ = writeDaemonStatus(w, &mu, 0)
	}))
	defer node.Close()
	peer, err := cluster.NewPlainClient(node.URL, "ingress", "test-cluster-token", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	routedDestination := t.TempDir()
	args := []string{"cp", "demo@main:/tree", routedDestination}
	route, _, err := parseDistributedCopyRoute(args)
	if err != nil {
		t.Fatal(err)
	}
	var answer bytes.Buffer
	var answerMu sync.Mutex
	if err := proxyDistributedCopyDownload(context.Background(), peer, t.TempDir(), daemonRequest{Version: daemonAPIVersion, Action: "command", Args: args}, route, &answer, &answerMu); err != nil {
		t.Fatal(err)
	}
	if typ, payload, err := readDaemonFrame(&answer); err != nil || typ != daemonFrameStatus || !bytes.Equal(payload, []byte{0, 0, 0, 0}) {
		t.Fatalf("the routed copy's answer = (%q, %q, %v), want status 0", typ, payload, err)
	}
	check(t, routedDestination)
	if routedArchive.Load() > 1<<20 {
		t.Errorf("the routed archive of the sparse file takes %d bytes, want at most 1 MiB", routedArchive.Load())
	}

	if got, want := copyHelperExportArgs("/f", true, true), []string{"export", "--follow-link", "--sparse", "/f"}; !slices.Equal(got, want) {
		t.Errorf("copyHelperExportArgs = %q, want %q", got, want)
	}
	if got, want := copyHelperExportArgs("/f", false, false), []string{"export", "/f"}; !slices.Equal(got, want) {
		t.Errorf("copyHelperExportArgs = %q, want %q", got, want)
	}
}

func TestCopyDirectoryContents(t *testing.T) {
	source := filepath.Join(t.TempDir(), "source")
	if err := os.Mkdir(source, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "child"), []byte("contents"), 0644); err != nil {
		t.Fatal(err)
	}
	var archive bytes.Buffer
	if err := writeCopyArchive(source+string(filepath.Separator)+".", false, &archive); err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(t.TempDir(), "new-destination")
	if err := extractCopyArchive(&archive, destination, false, os.Geteuid(), os.Getegid(), false); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(destination, "child")); err != nil || string(data) != "contents" {
		t.Fatalf("copied child=(%q, %v)", data, err)
	}
	if _, err := os.Stat(filepath.Join(destination, "source")); !os.IsNotExist(err) {
		t.Fatalf("source directory was nested despite trailing '/.': %v", err)
	}
}

func TestExtractCopyArchiveRejectsTraversal(t *testing.T) {
	var archive bytes.Buffer
	writer := tar.NewWriter(&archive)
	if err := writer.WriteHeader(&tar.Header{Name: "../escape", Typeflag: tar.TypeReg, Mode: 0644, Size: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	parent := t.TempDir()
	destination := filepath.Join(parent, "destination")
	if err := os.Mkdir(destination, 0755); err != nil {
		t.Fatal(err)
	}
	if err := extractCopyArchive(&archive, destination, false, os.Geteuid(), os.Getegid(), true); err == nil {
		t.Fatal("path traversal archive unexpectedly extracted")
	}
	if _, err := os.Stat(filepath.Join(parent, "escape")); !os.IsNotExist(err) {
		t.Fatalf("escape path exists after rejected archive: %v", err)
	}
}

func TestExtractCopyArchiveRejectsSymlinkAncestor(t *testing.T) {
	var archive bytes.Buffer
	writer := tar.NewWriter(&archive)
	headers := []*tar.Header{
		{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "../outside", Mode: 0777},
		{Name: "link/payload", Typeflag: tar.TypeReg, Mode: 0644, Size: 1},
	}
	for _, header := range headers {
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
	outside := filepath.Join(parent, "outside")
	if err := os.Mkdir(destination, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(outside, 0755); err != nil {
		t.Fatal(err)
	}
	if err := extractCopyArchive(&archive, destination, false, os.Geteuid(), os.Getegid(), true); err == nil {
		t.Fatal("symlink-ancestor archive unexpectedly extracted")
	}
	if _, err := os.Stat(filepath.Join(outside, "payload")); !os.IsNotExist(err) {
		t.Fatalf("outside payload exists after rejected archive: %v", err)
	}
}

func TestRunCopyStreamsBothDirections(t *testing.T) {
	t.Run("container to stdout", func(t *testing.T) {
		backend := &fakeBackend{copyExportData: []byte("archive")}
		var stdout bytes.Buffer
		if err := runCopy([]string{"-L", "demo@child:/source", "-"}, &stdout, io.Discard, backend); err != nil {
			t.Fatal(err)
		}
		if stdout.String() != "archive" || backend.copyExportTarget != (selector{container: "demo", branch: "child"}) ||
			backend.copyExportPath != "/source" || !backend.copyExportFollow || backend.copyExportSparse {
			t.Fatalf("export result=%q target=%+v path=%q follow=%t sparse=%t", stdout.String(), backend.copyExportTarget, backend.copyExportPath, backend.copyExportFollow, backend.copyExportSparse)
		}
	})

	t.Run("container to stdout that ttc unpacks", func(t *testing.T) {
		backend := &fakeBackend{copyExportData: []byte("archive")}
		var stdout bytes.Buffer
		if err := runCopy([]string{copySparseOutputArg, "--", "demo@child:/source", "-"}, &stdout, io.Discard, backend); err != nil {
			t.Fatal(err)
		}
		if stdout.String() != "archive" || backend.copyExportPath != "/source" || backend.copyExportFollow || !backend.copyExportSparse {
			t.Fatalf("export result=%q path=%q follow=%t sparse=%t", stdout.String(), backend.copyExportPath, backend.copyExportFollow, backend.copyExportSparse)
		}
	})

	t.Run("container to a host path", func(t *testing.T) {
		source := filepath.Join(t.TempDir(), "source")
		if err := os.WriteFile(source, []byte("data"), 0644); err != nil {
			t.Fatal(err)
		}
		var archive bytes.Buffer
		if err := copyhelper.WriteArchive(source, false, true, &archive); err != nil {
			t.Fatal(err)
		}
		backend := &fakeBackend{copyExportData: archive.Bytes()}
		destination := filepath.Join(t.TempDir(), "copy")
		if err := runCopy([]string{"demo@child:/source", destination}, io.Discard, io.Discard, backend); err != nil {
			t.Fatal(err)
		}
		if data, err := os.ReadFile(destination); err != nil || string(data) != "data" {
			t.Fatalf("copy = %q, %v", data, err)
		}
		// ttc unpacks the archive itself, sparse members too.
		if !backend.copyExportSparse {
			t.Fatal("the copy to a host path asked for a plain archive")
		}
	})

	t.Run("stdin archive to container", func(t *testing.T) {
		backend := &fakeBackend{copyStdin: strings.NewReader("archive")}
		if err := runCopy([]string{"-a", "-", "demo@child:/destination"}, io.Discard, io.Discard, backend); err != nil {
			t.Fatal(err)
		}
		if string(backend.copyImportData) != "archive" || backend.copyImportTarget != (selector{container: "demo", branch: "child"}) ||
			backend.copyImportPath != "/destination" || !backend.copyImportArchive || !backend.copyImportRaw {
			t.Fatalf("import data=%q target=%+v path=%q archive=%t raw=%t", backend.copyImportData, backend.copyImportTarget, backend.copyImportPath, backend.copyImportArchive, backend.copyImportRaw)
		}
	})

	t.Run("prepared archive to container", func(t *testing.T) {
		backend := &fakeBackend{copyStdin: strings.NewReader("archive")}
		if err := runCopy([]string{copyPreparedInputArg, "-", "demo@child:/destination"}, io.Discard, io.Discard, backend); err != nil {
			t.Fatal(err)
		}
		if string(backend.copyImportData) != "archive" || backend.copyImportRaw {
			t.Fatalf("prepared import data=%q raw=%t", backend.copyImportData, backend.copyImportRaw)
		}
	})
}

// helperCopyBackend copies through a helper that fails as a container's
// does. One that exports writes exportData and then fails with exportErr, or
// dies of SIGPIPE once nothing reads it. One that imports reads importRead
// bytes and fails with importErr, if it has one, or else reads the archive
// to its end, and fails if it ends early. A failure of a helper's never
// wraps this process's: the helper is a process of its own.
type helperCopyBackend struct {
	*fakeBackend
	exportData []byte
	exportErr  error
	importRead int64
	importErr  error
}

var (
	errCopyHelperSIGPIPE   = errors.New("container copy helper exited with status 141")
	errCopyHelperTruncated = errors.New("container copy helper exited with status 1")
)

func (b *helperCopyBackend) exportContainerPath(_ selector, _ string, _, _ bool, output io.Writer) error {
	if _, err := output.Write(b.exportData); err != nil {
		return errCopyHelperSIGPIPE
	}
	return b.exportErr
}

func (b *helperCopyBackend) importContainerPath(_ selector, _ string, _, _ bool, input io.Reader) error {
	if b.importErr != nil {
		_, _ = io.CopyN(io.Discard, input, b.importRead)
		return b.importErr
	}
	if _, err := io.Copy(io.Discard, input); err != nil {
		return errCopyHelperTruncated
	}
	return nil
}

// A copy whose helper failed said so twice, "container copy helper exited
// with status 2" and then that again, or "archiving ...: container copy
// helper exited with status 2", as the pipe passed the helper's failure on
// to this process's side, which failed with it too. A copy whose side here
// failed, as on a full disk, said so and "container copy helper exited with
// status 141", as the helper died of SIGPIPE once nothing read it, or "...
// status 1", as the archive it read ended early. A copy says the failure that
// came first, once.
func TestACopySaysTheFailureThatCameFirstOnce(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads and writes whatever the modes say")
	}
	dir := t.TempDir()
	// A file of 1 MiB, more than a pipe holds at once.
	source := filepath.Join(dir, "source")
	if err := os.WriteFile(source, bytes.Repeat([]byte("x"), 1<<20), 0644); err != nil {
		t.Fatal(err)
	}
	var archive bytes.Buffer
	if err := copyhelper.WriteArchive(source, false, true, &archive); err != nil {
		t.Fatal(err)
	}
	readOnly := filepath.Join(dir, "read-only")
	if err := os.Mkdir(readOnly, 0500); err != nil {
		t.Fatal(err)
	}
	unreadable := filepath.Join(dir, "unreadable")
	if err := os.Mkdir(unreadable, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(unreadable, "secret"), []byte("secret"), 0); err != nil {
		t.Fatal(err)
	}
	helperFailed := errors.New("container copy helper exited with status 2")
	for _, test := range []struct {
		name    string
		args    []string
		backend *helperCopyBackend
		// want is the failure's text, if the helper's, and errHere says
		// it is this side's, which denied a file's permission.
		want    string
		errHere bool
	}{
		{"the helper's export", []string{"demo@main:/source", filepath.Join(dir, "out")}, &helperCopyBackend{exportData: archive.Bytes()[:4096], exportErr: helperFailed}, helperFailed.Error(), false},
		{"the extraction here", []string{"demo@main:/source", filepath.Join(readOnly, "out")}, &helperCopyBackend{exportData: archive.Bytes()}, "", true},
		{"the helper's import", []string{source, "demo@main:/destination"}, &helperCopyBackend{importRead: 4096, importErr: helperFailed}, helperFailed.Error(), false},
		{"the archive here", []string{unreadable, "demo@main:/destination"}, &helperCopyBackend{}, "", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			test.backend.fakeBackend = &fakeBackend{}
			err := runCopy(test.args, io.Discard, io.Discard, test.backend)
			switch {
			case err == nil:
				t.Fatal("the copy succeeded")
			case test.errHere && (!errors.Is(err, os.ErrPermission) || strings.Contains(err.Error(), "exited with status")):
				t.Errorf("the copy failed with %q, want only this side's denied permission", err)
			case !test.errHere && err.Error() != test.want:
				t.Errorf("the copy failed with %q, want %q", err, test.want)
			}
		})
	}
}

// A copy from the host leaves a socket out, which a tar stream cannot hold,
// and warns of it, as docker cp does, and copies the rest, whether this
// daemon unpacks the archive or routes it to the node of the container: it
// failed, "archive/tar: sockets not supported". A socket named alone copies
// as nothing.
func TestCopyFromTheHostLeavesSocketsOut(t *testing.T) {
	source := filepath.Join(t.TempDir(), "data")
	if err := os.Mkdir(source, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "f"), []byte("hello"), 0644); err != nil {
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
	warning := "ttc: warning: not copying " + socket + ": a socket cannot be copied\n"
	names := func(archive io.Reader) []string {
		t.Helper()
		var names []string
		reader := tar.NewReader(archive)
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

	for _, test := range []struct {
		source string
		want   []string
	}{
		{source, []string{"data/", "data/f"}},
		{socket, nil},
	} {
		var archive bytes.Buffer
		var skipped []string
		if err := writeCopyArchiveSkipping(test.source, false, &archive, func(name string) { skipped = append(skipped, name) }); err != nil {
			t.Fatalf("archiving %s: %v", test.source, err)
		}
		if got := names(&archive); !slices.Equal(got, test.want) || !slices.Equal(skipped, []string{socket}) {
			t.Fatalf("the archive of %s holds %q, skipping %q", test.source, got, skipped)
		}
	}

	backend := &fakeBackend{}
	var stderr bytes.Buffer
	if err := runCopy([]string{source, "demo@child:/destination"}, io.Discard, &stderr, backend); err != nil {
		t.Fatal(err)
	}
	if got := names(bytes.NewReader(backend.copyImportData)); !slices.Equal(got, []string{"data/", "data/f"}) {
		t.Fatalf("the copy imported %q", got)
	}
	if stderr.String() != warning {
		t.Fatalf("stderr=%q, want %q", stderr.String(), warning)
	}

	// A daemon routing the copy to the node of the container tells its
	// caller of the socket.
	args := []string{"cp", source, "demo@main:/destination"}
	route, ok, err := parseDistributedCopyRoute(args)
	if err != nil || !ok {
		t.Fatalf("parse upload = (%+v, %t, %v)", route, ok, err)
	}
	stderr.Reset()
	_, input, _, cleanup, err := prepareDistributedCopyUpload(t.TempDir(), daemonRequest{Args: args}, route, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if stderr.String() != warning {
		t.Fatalf("stderr=%q, want %q", stderr.String(), warning)
	}
	framed := bufio.NewReader(input)
	if _, err := framed.ReadBytes('\n'); err != nil {
		t.Fatal(err)
	}
	var archive bytes.Buffer
	for {
		typ, frame, err := readDaemonFrame(framed)
		if err != nil {
			t.Fatal(err)
		}
		if typ == daemonFrameEOF {
			break
		}
		archive.Write(frame)
	}
	if got := names(&archive); !slices.Equal(got, []string{"data/", "data/f"}) {
		t.Fatalf("the routed copy carries %q", got)
	}
}

func TestOfflineCopyState(t *testing.T) {
	for _, state := range []string{"dehydrated", "exited", "stopped"} {
		if !offlineCopyState(state) {
			t.Errorf("offlineCopyState(%q)=false, want true", state)
		}
	}
	for _, state := range []string{"", "created", "running", "paused", "dehydrating"} {
		if offlineCopyState(state) {
			t.Errorf("offlineCopyState(%q)=true, want false", state)
		}
	}
}
