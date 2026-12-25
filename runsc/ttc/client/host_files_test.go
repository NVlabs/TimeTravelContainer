// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package client

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"

	"gvisor.dev/gvisor/runsc/ttc/copyhelper"
	"gvisor.dev/gvisor/runsc/ttc/protocol"
)

func TestReadKeyValueFileOptions(t *testing.T) {
	dir := t.TempDir()
	env := filepath.Join(dir, "env")
	if err := os.WriteFile(env, []byte("\ufeffA=1\r\n# comment\n\n  \nTTC_TEST_IMPORTED\nTTC_TEST_UNSET\n  B=two words\n"), 0600); err != nil {
		t.Fatal(err)
	}
	labels := filepath.Join(dir, "labels")
	if err := os.WriteFile(labels, []byte("team=x\nflag\nTTC_TEST_IMPORTED\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TTC_TEST_IMPORTED", "from the client")
	got, err := readKeyValueFileOptions([]string{"container", "run", "--name", "box", "--env-file", env, "-e", "A=override", "--label-file=" + labels, "-d", "alpine", "--env-file", "an-argument"})
	if err != nil {
		t.Fatal(err)
	}
	// A file's variables come first, as ttcd lets the command's own options
	// take precedence over them. As Docker's CLI does, ttc leaves out a
	// variable or a label named without a value that it has none for.
	want := []string{"container", "run",
		"--env", "A=1", "--env", "TTC_TEST_IMPORTED=from the client", "--env", "B=two words",
		"--label", "team=x",
		"--name", "box", "-e", "A=override", "-d", "alpine", "--env-file", "an-argument"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("expanded args=%q\nwant %q", got, want)
	}
	// Docker's exec reads an environment file, and has no label file.
	got, err = readKeyValueFileOptions([]string{"exec", "-d", "--session", "s1", "--env-file=" + env, "-e", "A=override", "--label-file", labels, "box@main", "env", "--env-file", "an-argument"})
	if err != nil {
		t.Fatal(err)
	}
	want = []string{"exec",
		"--env", "A=1", "--env", "TTC_TEST_IMPORTED=from the client", "--env", "B=two words",
		"-d", "--session", "s1", "-e", "A=override", "--label-file", labels, "box@main", "env", "--env-file", "an-argument"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("expanded exec args=%q\nwant %q", got, want)
	}
	// Every option of ttcd's run that takes a value comes before the image,
	// as ttcd parses it, with one dash or two.
	got, err = readKeyValueFileOptions([]string{"run", "-name", "box", "--nvproxy-fork", "snapshot", "--env-file", env, "alpine"})
	if err != nil {
		t.Fatal(err)
	}
	want = []string{"run",
		"--env", "A=1", "--env", "TTC_TEST_IMPORTED=from the client", "--env", "B=two words",
		"-name", "box", "--nvproxy-fork", "snapshot", "alpine"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("expanded args=%q\nwant %q", got, want)
	}
	unchanged := []string{"exec", "ls", "--json", "box@main"}
	if got, err := readKeyValueFileOptions(unchanged); err != nil || !reflect.DeepEqual(got, unchanged) {
		t.Fatalf("exec ls args=(%q, %v)", got, err)
	}
	// A file that sets nothing is read all the same: ttcd, which would read
	// it as its owner, gets none to read.
	comments := filepath.Join(dir, "comments")
	if err := os.WriteFile(comments, []byte("# nothing\nTTC_TEST_UNSET\n"), 0600); err != nil {
		t.Fatal(err)
	}
	got, err = readKeyValueFileOptions([]string{"run", "--env-file", comments, "--label-file", comments, "alpine"})
	if err != nil || !reflect.DeepEqual(got, []string{"run", "alpine"}) {
		t.Fatalf("file that sets nothing: (%q, %v)", got, err)
	}
	// A file that ttc cannot read fails the command as it fails Docker's.
	invalid := filepath.Join(dir, "invalid")
	if err := os.WriteFile(invalid, []byte("export A=1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		args   []string
		status int
		err    string
	}{
		{[]string{"create", "--env-file", filepath.Join(dir, "missing"), "alpine"}, 125, "opening environment file"},
		{[]string{"run", "--label-file", invalid, "alpine"}, 125, `variable "export A" contains white space`},
		{[]string{"exec", "--env-file", filepath.Join(dir, "missing"), "box@main", "true"}, 1, "opening environment file"},
		{[]string{"exec", "--env-file", invalid, "box@main", "true"}, 1, "reading environment file"},
		{[]string{"exec", "--env-file"}, 125, "--env-file requires a file"},
	} {
		_, err := readKeyValueFileOptions(test.args)
		var failure commandFailure
		if !errors.As(err, &failure) || failure.status != test.status || !strings.Contains(err.Error(), test.err) {
			t.Errorf("%q: error %v, want status %d and %q", test.args, err, test.status, test.err)
		}
	}
}

func TestRunFailsWithAFileStatus(t *testing.T) {
	var stdout, stderr strings.Builder
	missing := filepath.Join(t.TempDir(), "missing")
	if status := Run([]string{"--daemon-socket", filepath.Join(t.TempDir(), "none.sock"), "exec", "--env-file", missing, "box@main", "true"}, strings.NewReader(""), &stdout, &stderr); status != 1 || !strings.Contains(stderr.String(), "opening environment file") {
		t.Errorf("exec with a missing file: status=%d, stderr=%q", status, stderr.String())
	}
	// A load's, a save's, a checkpoint's or a restore's file that cannot be
	// opened fails the command, as Docker's load fails, and is no usage
	// error.
	unwritable := filepath.Join(missing, "out.tar")
	for _, test := range []struct {
		args []string
		err  string
	}{
		{[]string{"load", "-i", missing}, "opening image archive: open " + missing},
		{[]string{"image", "load", "--input=" + missing}, "opening image archive: open " + missing},
		{[]string{"save", "-o", unwritable, "alpine"}, "opening image archive output: open " + unwritable},
		{[]string{"checkpoint", "box@main", unwritable}, "opening checkpoint output: open " + unwritable},
		{[]string{"restore", missing}, "opening checkpoint input: open " + missing},
	} {
		stdout.Reset()
		stderr.Reset()
		args := append([]string{"--daemon-socket", filepath.Join(t.TempDir(), "none.sock")}, test.args...)
		if status := Run(args, strings.NewReader(""), &stdout, &stderr); status != 1 || !strings.HasPrefix(stderr.String(), "ttc: "+test.err) {
			t.Errorf("%q: status=%d, stderr=%q, want status 1 and %q", test.args, status, stderr.String(), test.err)
		}
	}
	// A usage error is still one.
	stderr.Reset()
	if status := Run([]string{"--daemon-socket", filepath.Join(t.TempDir(), "none.sock"), "load", "-i"}, strings.NewReader(""), &stdout, &stderr); status != 2 || !strings.Contains(stderr.String(), "requires a path") {
		t.Errorf("load -i without a path: status=%d, stderr=%q, want status 2", status, stderr.String())
	}
}

func TestPrepareMemberCopyFromTheHost(t *testing.T) {
	source := filepath.Join(t.TempDir(), "data")
	if err := os.Mkdir(source, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "f"), []byte("hello"), 0644); err != nil {
		t.Fatal(err)
	}
	// A file with holes, which ttcd's copy helper takes as a sparse member.
	sparse, err := os.Create(filepath.Join(source, "sparse"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sparse.WriteAt([]byte("tail"), 8<<20); err != nil {
		t.Fatal(err)
	}
	if err := sparse.Truncate(16 << 20); err != nil {
		t.Fatal(err)
	}
	info, err := sparse.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if err := sparse.Close(); err != nil {
		t.Fatal(err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	holes := ok && stat.Blocks*512 <= 1<<20
	args, stdin, _, finish, err := prepareMemberCopy([]string{"cp", "-aL", source, "box@main:/tmp/"}, nil, io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"cp", protocol.CopyPreparedInput, "--archive", "--", "-", "box@main:/tmp/"}
	if !reflect.DeepEqual(args, want) || finish == nil {
		t.Fatalf("args=%q, want %q", args, want)
	}
	contents := make(map[string]string)
	reader := tar.NewReader(stdin)
	for {
		header, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(reader)
		if err != nil {
			t.Fatal(err)
		}
		if header.Name == "data/sparse" {
			member := false
			for key := range header.PAXRecords {
				member = member || strings.HasPrefix(key, "GNU.sparse.")
			}
			if holes && !member {
				t.Error("the file with holes went whole")
			}
			if len(data) != 16<<20 || string(data[8<<20:8<<20+4]) != "tail" {
				t.Errorf("the file with holes: %d bytes", len(data))
			}
			continue
		}
		contents[header.Name] = string(data)
	}
	if contents["data/f"] != "hello" {
		t.Fatalf("archive=%q", contents)
	}
	if status := finish(0); status != 0 {
		t.Fatalf("status=%d", status)
	}
}

// A copy from the host leaves a socket out and warns of it, as docker cp
// does, and copies the rest: it failed, "archive/tar: sockets not
// supported".
func TestPrepareMemberCopyLeavesSocketsOut(t *testing.T) {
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
	var stderr bytes.Buffer
	_, stdin, _, finish, err := prepareMemberCopy([]string{"cp", source, "box@main:/tmp/"}, nil, io.Discard, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	reader := tar.NewReader(stdin)
	for {
		header, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, header.Name)
	}
	if !reflect.DeepEqual(names, []string{"data/", "data/f"}) {
		t.Fatalf("the archive holds %q", names)
	}
	if status := finish(0); status != 0 {
		t.Fatalf("status=%d: %s", status, stderr.String())
	}
	if want := "ttc: warning: not copying " + filepath.Join(source, "socket") + ": a socket cannot be copied\n"; stderr.String() != want {
		t.Fatalf("stderr=%q, want %q", stderr.String(), want)
	}
}

func TestPrepareMemberCopyToTheHost(t *testing.T) {
	dir := t.TempDir()
	guest := filepath.Join(dir, "hostname")
	if err := os.WriteFile(guest, []byte("box\n"), 0644); err != nil {
		t.Fatal(err)
	}
	destination := filepath.Join(dir, "copied")
	args, stdin, stdout, finish, err := prepareMemberCopy([]string{"cp", "box@main:/etc/hostname", destination}, strings.NewReader("the user's input"), io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"cp", protocol.CopySparseOutput, "--", "box@main:/etc/hostname", "-"}; !reflect.DeepEqual(args, want) || finish == nil {
		t.Fatalf("args=%q, want %q", args, want)
	}
	if input, _ := io.ReadAll(stdin); len(input) != 0 {
		t.Fatalf("the command reads the user's input %q", input)
	}
	// What ttcd writes of the container's file, as its copy helper does.
	if err := copyhelper.WriteArchive(guest, false, false, stdout); err != nil {
		t.Fatal(err)
	}
	if status := finish(0); status != 0 {
		t.Fatalf("status=%d", status)
	}
	if data, err := os.ReadFile(destination); err != nil || string(data) != "box\n" {
		t.Fatalf("copied file=(%q, %v)", data, err)
	}
}

// A member's copy with Docker's -q, which ttc cp takes, is one that ttc copies
// itself, as without it.
func TestPrepareMemberCopyTakesQuiet(t *testing.T) {
	source := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(source, []byte("hello"), 0644); err != nil {
		t.Fatal(err)
	}
	for _, flag := range []string{"-q", "--quiet", "-aq"} {
		args, stdin, _, finish, err := prepareMemberCopy([]string{"cp", flag, source, "box@main:/tmp/"}, nil, io.Discard, io.Discard)
		if err != nil || finish == nil || len(args) < 2 || args[1] != protocol.CopyPreparedInput {
			t.Errorf("%s: args=%q, finish %t, %v", flag, args, finish != nil, err)
			continue
		}
		if _, err := io.Copy(io.Discard, stdin); err != nil {
			t.Fatal(err)
		}
		if status := finish(0); status != 0 {
			t.Errorf("%s: status %d", flag, status)
		}
	}
}

func TestPrepareMemberCopyLeavesStreamsToTTCD(t *testing.T) {
	for _, args := range [][]string{
		{"cp", "-", "box@main:/tmp/"},
		{"cp", "box@main:/etc", "-"},
		{"cp", "box@main:/etc"},
		{"ps"},
	} {
		got, _, _, finish, err := prepareMemberCopy(args, nil, io.Discard, io.Discard)
		if err != nil || finish != nil || !reflect.DeepEqual(got, args) {
			t.Errorf("args %q=(%q, finish %t, %v)", args, got, finish != nil, err)
		}
	}
	if _, _, _, _, err := prepareMemberCopy([]string{"cp", filepath.Join(t.TempDir(), "missing"), "box@main:/"}, nil, io.Discard, io.Discard); err == nil {
		t.Fatal("a missing source was copied")
	}
}

func TestSharedDaemonMemberOfOwnDaemon(t *testing.T) {
	socket := filepath.Join(shortSocketDir(t), "ttcd.sock")
	if sharedDaemonMember(socket) {
		t.Fatal("a missing socket is another user's")
	}
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if sharedDaemonMember(socket) {
		t.Fatal("this user's socket is another user's")
	}
}
