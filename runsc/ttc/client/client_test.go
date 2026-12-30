// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package client

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"gvisor.dev/gvisor/runsc/ttc/protocol"
)

func TestTerminateStartedDaemonKillsStartupSession(t *testing.T) {
	command := exec.Command("sh", "-c", "trap '' TERM; sleep 60")
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- command.Wait() }()
	started := time.Now()
	terminateStartedDaemon(command, done)
	if elapsed := time.Since(started); elapsed > 3*time.Second {
		t.Fatalf("startup cleanup took %v", elapsed)
	}
	if err := command.Process.Signal(syscall.Signal(0)); err == nil {
		t.Fatal("failed daemon startup process survived cleanup")
	}
}

// ttcd killed but not yet gone accepted a start's ping, which its exit reset:
// the start failed, "checking running daemon: ... connection reset by peer".
// It waits for such a daemon to be gone, to start another.
func TestDaemonStartWaitsOutAnExitingDaemon(t *testing.T) {
	socket := filepath.Join(shortSocketDir(t), "ttcd.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	// The listener accepts nothing: its close resets the connections it
	// queued, as an exiting daemon's does, and removes its socket.
	go func() {
		time.Sleep(200 * time.Millisecond)
		listener.Close()
	}()
	if running, status, err := pingRunningDaemon(socket, io.Discard); running || status != 0 || err != nil {
		t.Fatalf("pingRunningDaemon = %t, %d, %v; want no daemon", running, status, err)
	}
}

func TestStartupWarningsAreTheDaemonsWarnings(t *testing.T) {
	log := "ttcd: warning: this daemon has access to multiple numa nodes\n" +
		"ttcd: warning: host Linux kernel 4.14.76 predates 4.14.77; disabling host GSO\n" +
		"ttcd listening on /root/ttcd.sock\n" +
		"some other line with ttcd: warning: in it\n"
	got := startupWarnings(log)
	want := []string{
		"ttcd: warning: this daemon has access to multiple numa nodes",
		"ttcd: warning: host Linux kernel 4.14.76 predates 4.14.77; disabling host GSO",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("startupWarnings() = %q, want %q", got, want)
	}
}

func TestHelpAndCompletionAreOffline(t *testing.T) {
	root := t.TempDir()
	socket := protocol.DaemonSocket(root)
	t.Setenv("TTC_ROOT", root)
	t.Setenv("TTC_LOCAL_ROOT", "")
	for _, args := range [][]string{{"--help"}, {"run", "--help"}, {"completion", "bash"}} {
		var stdout, stderr bytes.Buffer
		if status := Run(args, strings.NewReader(""), &stdout, &stderr); status != 0 || stdout.Len() == 0 || stderr.Len() != 0 {
			t.Fatalf("Run(%q): status=%d stdout=%q stderr=%q", args, status, stdout.String(), stderr.String())
		}
	}
	if _, err := os.Stat(socket); !os.IsNotExist(err) {
		t.Fatalf("offline help/completion touched daemon socket %q: %v", socket, err)
	}
}

func TestHelpRejectsUnknownCommands(t *testing.T) {
	for _, args := range [][]string{{"branch", "--help"}, {"banana", "-h"}, {"help", "banana"}} {
		var stdout, stderr bytes.Buffer
		if status := Run(args, strings.NewReader(""), &stdout, &stderr); status != 2 {
			t.Fatalf("Run(%q): status=%d, want 2", args, status)
		}
		if stdout.Len() != 0 || !strings.Contains(stderr.String(), "unknown command") {
			t.Fatalf("Run(%q): stdout=%q stderr=%q", args, stdout.String(), stderr.String())
		}
	}
}

func TestDetailedHelpIsClientLocal(t *testing.T) {
	// Help needs no daemon, nor a root to find one by.
	t.Setenv("TTC_ROOT", "")
	t.Setenv("TTC_LOCAL_ROOT", "")
	tests := []struct {
		args []string
		want []string
	}{
		{[]string{"daemon", "--help"}, []string{"Usage: ttc daemon COMMAND", "Commands:", "request inspect ID"}},
		{[]string{"daemon", "start", "--help"}, []string{"Usage: ttc daemon start", "TTC_ROOT", "starts alike", "--control-only", "512MiB/8GiB", "default: 30s", "does not advertise a TCP endpoint"}},
		{[]string{"help", "daemon", "stop"}, []string{"Usage: ttc daemon stop", "build mismatches"}},
		{[]string{"image", "--help"}, []string{"Manage Docker/OCI images", "load [OPTIONS]", "rm [OPTIONS]"}},
		{[]string{"exec", "--help"}, []string{"named detached session", "--session NAME", "--process FILE"}},
		{[]string{"node", "--help"}, []string{"distributed TTC cluster", "rm NODE", "offline", "rebalance NODE"}},
		{[]string{"run", "--help"}, []string{"--memory SIZE", "default: 64m", "HOST_PORT:CONTAINER_PORT", "default: image user"}},
		{[]string{"logs", "--help"}, []string{"default: all", "relative duration", "default: false"}},
		{[]string{"tty", "--help"}, []string{"terminal state", "watch"}},
	}
	for _, test := range tests {
		var stdout, stderr bytes.Buffer
		if status := Run(test.args, strings.NewReader(""), &stdout, &stderr); status != 0 {
			t.Fatalf("Run(%q): status=%d stderr=%q", test.args, status, stderr.String())
		}
		if stderr.Len() != 0 {
			t.Fatalf("Run(%q): stderr=%q", test.args, stderr.String())
		}
		for _, want := range test.want {
			if !strings.Contains(stdout.String(), want) {
				t.Errorf("Run(%q): help missing %q:\n%s", test.args, want, stdout.String())
			}
		}
	}
}

func TestClientRejectsRemovedRootAndDirectOptions(t *testing.T) {
	for _, option := range []string{"--root=/tmp/runtime", "--runsc=/bin/ttcd", "--data-root=/tmp/data", "--direct"} {
		var stdout, stderr bytes.Buffer
		if status := Run([]string{option, "ps"}, strings.NewReader(""), &stdout, &stderr); status != 2 || !strings.Contains(stderr.String(), "unknown global option") {
			t.Fatalf("removed option %q: status=%d stderr=%q", option, status, stderr.String())
		}
	}
}

func TestDaemonSocketIsInItsRoot(t *testing.T) {
	root := t.TempDir()
	for _, test := range []struct {
		name  string
		env   map[string]string
		args  []string
		want  string
		wantS int
	}{
		{name: "standalone", env: map[string]string{"TTC_ROOT": root}, args: []string{"ps"}, want: protocol.DaemonSocket(root), wantS: 1},
		{name: "cluster node", env: map[string]string{"TTC_ROOT": "/shared", "TTC_LOCAL_ROOT": filepath.Join(root, "local")}, args: []string{"ps"}, want: protocol.DaemonSocket(filepath.Join(root, "local")), wantS: 1},
		{name: "override", env: map[string]string{"TTC_ROOT": root}, args: []string{"--daemon-socket", filepath.Join(root, "other.sock"), "ps"}, want: filepath.Join(root, "other.sock"), wantS: 1},
		{name: "unset", env: map[string]string{}, args: []string{"ps"}, want: "TTC_ROOT is not set", wantS: 2},
		{name: "override of daemon start", env: map[string]string{"TTC_ROOT": root}, args: []string{"--daemon-socket", filepath.Join(root, "other.sock"), "daemon", "start"}, want: "does not apply to daemon start", wantS: 2},
	} {
		t.Run(test.name, func(t *testing.T) {
			for _, name := range []string{"TTC_ROOT", "TTC_LOCAL_ROOT"} {
				t.Setenv(name, test.env[name])
			}
			var stdout, stderr bytes.Buffer
			if status := Run(test.args, strings.NewReader(""), &stdout, &stderr); status != test.wantS || !strings.Contains(stderr.String(), test.want) {
				t.Fatalf("Run(%q): status=%d stderr=%q, want status %d and %q", test.args, status, stderr.String(), test.wantS, test.want)
			}
		})
	}
}

func TestDaemonStopRetriesReportedLegacyAPI(t *testing.T) {
	socket := filepath.Join(shortSocketDir(t), "ttcd.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	requests := make(chan request, 2)
	serverErr := make(chan error, 1)
	go func() {
		for attempt := 0; attempt < 2; attempt++ {
			conn, err := listener.Accept()
			if err != nil {
				serverErr <- err
				return
			}
			header, err := bufio.NewReader(conn).ReadBytes('\n')
			if err != nil {
				conn.Close()
				serverErr <- err
				return
			}
			var req request
			if err := json.Unmarshal(header, &req); err != nil {
				conn.Close()
				serverErr <- err
				return
			}
			requests <- req
			var writeMu sync.Mutex
			status := 1
			if attempt == 0 {
				err = writeFrame(conn, &writeMu, daemonFrameStderr, []byte("ttcd: unsupported API version 6 (server uses 4)\n"))
			} else {
				status = 0
				err = writeFrame(conn, &writeMu, daemonFrameStdout, []byte("stopped\n"))
			}
			var encodedStatus [4]byte
			binary.BigEndian.PutUint32(encodedStatus[:], uint32(status))
			if err == nil {
				err = writeFrame(conn, &writeMu, daemonFrameStatus, encodedStatus[:])
			}
			conn.Close()
			if err != nil {
				serverErr <- err
				return
			}
		}
		serverErr <- nil
	}()

	var stdout, stderr bytes.Buffer
	if status := stopDaemon(socket, []string{"--stop-all"}, &stdout, &stderr); status != 0 {
		t.Fatalf("stopDaemon status=%d stdout=%q stderr=%q", status, stdout.String(), stderr.String())
	}
	if stdout.String() != "stopped\n" || stderr.Len() != 0 {
		t.Fatalf("stop output stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
	first, second := <-requests, <-requests
	if first.Version != daemonAPIVersion || second.Version != 4 {
		t.Fatalf("stop request versions=(%d, %d), want (%d, 4)", first.Version, second.Version, daemonAPIVersion)
	}
	for index, req := range []request{first, second} {
		if req.Action != "stop" || req.ClientBuildID != "" || !req.ManageStop || len(req.Args) != 1 || req.Args[0] != "--stop-all" {
			t.Fatalf("stop request %d=%+v", index, req)
		}
	}
	if err := <-serverErr; err != nil {
		t.Fatal(err)
	}
}

// A node that a command was routed to refuses it, before it runs or
// journals it, when another command has moved, unplaced or claimed its branch
// since. The client sends the command again, under its request ID, and gives
// its caller only the answer that came of it.
func TestCommandRefusedAsRoutedStaleGoesAgain(t *testing.T) {
	socket := filepath.Join(shortSocketDir(t), "ttcd.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	requests := make(chan request, 2)
	serverErr := make(chan error, 1)
	go func() {
		for attempt := 0; attempt < 2; attempt++ {
			conn, err := listener.Accept()
			if err != nil {
				serverErr <- err
				return
			}
			header, err := bufio.NewReader(conn).ReadBytes('\n')
			if err != nil {
				conn.Close()
				serverErr <- err
				return
			}
			var req request
			if err := json.Unmarshal(header, &req); err != nil {
				conn.Close()
				serverErr <- err
				return
			}
			requests <- req
			var writeMu sync.Mutex
			status := 1
			if attempt == 0 {
				err = writeFrame(conn, &writeMu, daemonFrameStderr, []byte("ttcd: stale routed command: branch web@b is unplaced\n"))
			} else {
				status = 0
				err = writeFrame(conn, &writeMu, daemonFrameStdout, []byte("web@b\n"))
			}
			var encodedStatus [4]byte
			binary.BigEndian.PutUint32(encodedStatus[:], uint32(status))
			if err == nil {
				err = writeFrame(conn, &writeMu, daemonFrameStatus, encodedStatus[:])
			}
			conn.Close()
			if err != nil {
				serverErr <- err
				return
			}
		}
		serverErr <- nil
	}()
	var stdout, stderr bytes.Buffer
	status, err := runCommand(socket, []string{"stop", "web@b"}, strings.NewReader(""), &stdout, &stderr, nil, "")
	if err != nil || status != 0 || stdout.String() != "web@b\n" || stderr.Len() != 0 {
		t.Fatalf("a stop refused once as routed stale: status %d, %v, stdout %q, stderr %q", status, err, stdout.String(), stderr.String())
	}
	if err := <-serverErr; err != nil {
		t.Fatal(err)
	}
	first, second := <-requests, <-requests
	if first.RequestID == "" || first.RequestID != second.RequestID {
		t.Fatalf("the stop went again as request %q, first sent as %q", second.RequestID, first.RequestID)
	}
}

// dyingDaemon listens as ttcd that reads a command and dies before answering
// it, its socket with it. It returns the socket, and a function that returns
// the command once ttcd is gone.
func dyingDaemon(t *testing.T) (string, func() request) {
	socket := filepath.Join(shortSocketDir(t), "ttcd.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	requests := make(chan request, 1)
	serverErr := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		listener.Close()
		if err != nil {
			serverErr <- err
			return
		}
		defer conn.Close()
		header, err := bufio.NewReader(conn).ReadBytes('\n')
		if err != nil {
			serverErr <- err
			return
		}
		var req request
		if err := json.Unmarshal(header, &req); err != nil {
			serverErr <- err
			return
		}
		requests <- req
		serverErr <- nil
	}()
	return socket, func() request {
		t.Helper()
		if err := <-serverErr; err != nil {
			t.Fatal(err)
		}
		return <-requests
	}
}

// ttcd killed while it held a mutating command left it unanswered, and was
// gone when the command went again: the failure said only that ttcd was not
// running. The command may have run, so the failure names its request.
func TestCommandWhoseDaemonDiedNamesItsRequest(t *testing.T) {
	socket, received := dyingDaemon(t)
	status, err := runCommand(socket, []string{"stop", "web@main"}, strings.NewReader(""), io.Discard, io.Discard, nil, "")
	req := received()
	if status != 1 || req.RequestID == "" || err == nil || !strings.Contains(err.Error(), "daemon mutation request "+req.RequestID+": ") || !errors.Is(err, io.EOF) || !strings.Contains(err.Error(), "ttcd is not running") {
		t.Fatalf("a stop whose ttcd died unanswered: status %d, %v; sent as request %q", status, err, req.RequestID)
	}
}

// A command that ttcd keeps no record of goes once, with no request ID: its
// lost answer was reported as that of "daemon mutation request ", which named
// no request, and a query too.
func TestCommandWithoutARequestIDLosesItsAnswerPlainly(t *testing.T) {
	for _, args := range [][]string{{"volume", "create", "data"}, {"ps"}} {
		socket, received := dyingDaemon(t)
		status, err := runCommand(socket, args, strings.NewReader(""), io.Discard, io.Discard, nil, "")
		if req := received(); req.RequestID != "" {
			t.Fatalf("%q went as request %q", args, req.RequestID)
		}
		if status != 1 || !errors.Is(err, io.EOF) || strings.Contains(err.Error(), "request") {
			t.Errorf("%q whose ttcd died unanswered: status %d, %v", args, status, err)
		}
	}
}

// A caller names a mutating command by its request ID, so that ttcd runs it
// once however often the caller sends it.
func TestRequestIDNamesTheCommand(t *testing.T) {
	const id = "0123456789abcdef0123456789abcdef"
	socket := filepath.Join(shortSocketDir(t), "ttcd.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	requests := make(chan request, 1)
	serverErr := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			serverErr <- err
			return
		}
		defer conn.Close()
		header, err := bufio.NewReader(conn).ReadBytes('\n')
		if err != nil {
			serverErr <- err
			return
		}
		var req request
		if err := json.Unmarshal(header, &req); err != nil {
			serverErr <- err
			return
		}
		requests <- req
		var writeMu sync.Mutex
		serverErr <- writeFrame(conn, &writeMu, daemonFrameStatus, []byte{0, 0, 0, 0})
	}()
	var stderr bytes.Buffer
	if status := Run([]string{"--daemon-socket", socket, "--request-id", id, "fork", "web@main", "child"}, strings.NewReader(""), io.Discard, &stderr); status != 0 {
		t.Fatalf("fork with a request ID: status %d, %s", status, stderr.String())
	}
	if err := <-serverErr; err != nil {
		t.Fatal(err)
	}
	if req := <-requests; req.RequestID != id {
		t.Fatalf("the fork went as request %q, want %q", req.RequestID, id)
	}

	for _, args := range [][]string{
		{"--request-id", "not-hex", "fork", "web@main", "child"},
		{"--request-id", "0123", "fork", "web@main", "child"},
		{"--request-id"},
	} {
		stderr.Reset()
		if status := Run(args, strings.NewReader(""), io.Discard, &stderr); status != 2 || !strings.Contains(stderr.String(), "32 hexadecimal digits") {
			t.Errorf("Run(%q): status %d, %q", args, status, stderr.String())
		}
	}
	// ttcd keeps no record of a query, or of a command that consumes
	// standard input, to answer it again from.
	for _, args := range [][]string{
		{"--daemon-socket", socket, "--request-id", id, "ls"},
		{"--daemon-socket", socket, "--request-id", id, "cp", "-", "web@main:/tmp"},
		{"--daemon-socket", socket, "--request-id", id, "daemon", "status"},
	} {
		stderr.Reset()
		if status := Run(args, strings.NewReader(""), io.Discard, &stderr); status != 2 || !strings.Contains(stderr.String(), "--request-id") {
			t.Errorf("Run(%q): status %d, %q", args, status, stderr.String())
		}
	}
}

func TestReportedDaemonAPIVersion(t *testing.T) {
	for _, test := range []struct {
		diagnostic string
		want       int
		ok         bool
	}{
		{"ttcd: unsupported API version 6 (server uses 4)\n", 4, true},
		{"ttcd: unsupported API version", 0, false},
		{"ttcd: unsupported API version 6 (server uses 0)", 0, false},
		{fmt.Sprintf("ttcd: unsupported API version 6 (server uses %d)", 1<<16+1), 0, false},
	} {
		got, ok := reportedDaemonAPIVersion(test.diagnostic)
		if got != test.want || ok != test.ok {
			t.Errorf("reportedDaemonAPIVersion(%q)=(%d, %t), want (%d, %t)", test.diagnostic, got, ok, test.want, test.ok)
		}
	}
}

func TestDetachedTTYRequestKeepsTerminalControlStreamOpen(t *testing.T) {
	socket := filepath.Join(shortSocketDir(t), "ttcd.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	requests := make(chan request, 1)
	serverErr := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			serverErr <- err
			return
		}
		defer conn.Close()
		header, err := bufio.NewReader(conn).ReadBytes('\n')
		if err != nil {
			serverErr <- err
			return
		}
		var req request
		if err := json.Unmarshal(header, &req); err != nil {
			serverErr <- err
			return
		}
		requests <- req
		var status [4]byte
		var writeMu sync.Mutex
		serverErr <- writeFrame(conn, &writeMu, daemonFrameStatus, status[:])
	}()
	status, err := runCommand(socket, []string{"exec", "-td", "--session", "build", "demo@main", "sh"}, strings.NewReader(""), io.Discard, io.Discard, nil, "")
	if err != nil || status != 0 {
		t.Fatalf("runCommand status=%d err=%v", status, err)
	}
	req := <-requests
	if req.Stdin || !req.TerminalControl {
		t.Fatalf("detached TTY request stdin=%t terminal_control=%t", req.Stdin, req.TerminalControl)
	}
	if err := <-serverErr; err != nil {
		t.Fatal(err)
	}
}

// The arguments after a run's image, or an exec's container, are its guest
// command's, not its own options, though ls's -d or -i looks like one: they
// neither read the shell's stdin, which Docker's do not, nor make an attached
// run a detached one, whose output its daemon holds until it ends.
func TestGuestCommandArgumentsAreNotRunOptions(t *testing.T) {
	for _, test := range []struct {
		args                   []string
		stdin, retry, terminal bool
	}{
		{args: []string{"run", "alpine", "ls", "-dit", "/"}},
		{args: []string{"run", "--rm", "-e", "A=1", "alpine", "sh", "-c", "sleep 1", "-dit"}},
		{args: []string{"container", "run", "--", "alpine", "grep", "-i", "x"}},
		{args: []string{"exec", "demo@main", "ls", "-dit"}},
		{args: []string{"exec", "-e", "I=1", "demo@main", "grep", "-i", "x"}},
		{args: []string{"run", "-dit", "alpine", "ls"}, stdin: true, retry: true, terminal: true},
		{args: []string{"run", "--name", "web", "-d", "alpine", "top", "-d", "1"}, retry: true},
		{args: []string{"exec", "--env", "T=1", "-it", "demo@main", "sh"}, stdin: true, terminal: true},
		// Options spelled as ttcd's parsing takes them, with two dashes.
		{args: []string{"run", "--d", "--i", "alpine"}, stdin: true, retry: true},
		{args: []string{"start", "--a", "web"}, terminal: true},
		{args: []string{"start", "web"}, retry: true},
		{args: []string{"run", "-ip", "10.0.0.5", "-dns", "1.1.1.1", "alpine", "ls"}},
	} {
		if got := commandUsesStdin(test.args); got != test.stdin {
			t.Errorf("%q uses stdin: %t, want %t", test.args, got, test.stdin)
		}
		if got := commandCanRetry(test.args); got != test.retry {
			t.Errorf("%q can retry: %t, want %t", test.args, got, test.retry)
		}
		if got := protocol.CommandUsesTerminalControl(test.args); got != test.terminal {
			t.Errorf("%q uses terminal control: %t, want %t", test.args, got, test.terminal)
		}
	}
}

func TestNormalizeClientRelativePaths(t *testing.T) {
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		args  []string
		index int
	}{
		{[]string{"checkpoint", "demo@main", "state.ttc"}, 2},
		{[]string{"restore", "state.ttc"}, 1},
		{[]string{"cp", "local.txt", "demo@main:/tmp/local.txt"}, 1},
	} {
		got, err := normalizeHostPaths(test.args)
		if err != nil {
			t.Fatalf("normalizeHostPaths(%q): %v", test.args, err)
		}
		if !strings.Contains(got[test.index], cwd) {
			t.Fatalf("normalizeHostPaths(%q)=%q", test.args, got)
		}
	}
}

// ttc cp of 'DIR/.', or of '.', copies the directory's contents, as Docker's
// does, and a trailing '/' names a directory: the host operand that ttcd gets
// still ends in '/.' or '/'.
func TestNormalizeCopyContents(t *testing.T) {
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct{ args, want []string }{
		{[]string{"cp", ".", "demo@main:/app"}, []string{"cp", cwd + "/.", "demo@main:/app"}},
		{[]string{"cp", "-a", "src/.", "demo@main:/app"}, []string{"cp", "-a", cwd + "/src/.", "demo@main:/app"}},
		{[]string{"cp", "--", "src/./", "demo@main:/app"}, []string{"cp", "--", cwd + "/src/.", "demo@main:/app"}},
		{[]string{"cp", "demo@main:/app/.", "."}, []string{"cp", "demo@main:/app/.", cwd + "/."}},
		{[]string{"cp", "src", "demo@main:/app"}, []string{"cp", cwd + "/src", "demo@main:/app"}},
		{[]string{"cp", "lnk/", "demo@main:/app"}, []string{"cp", cwd + "/lnk/", "demo@main:/app"}},
		{[]string{"cp", "demo@main:/app/f", "out/"}, []string{"cp", "demo@main:/app/f", cwd + "/out/"}},
	} {
		if got, err := normalizeHostPaths(test.args); err != nil || !reflect.DeepEqual(got, test.want) {
			t.Errorf("normalizeHostPaths(%q) = %q, %v; want %q", test.args, got, err, test.want)
		}
	}
}

// An empty host operand of ttc cp, as a script's unset variable gives one,
// is refused, as Docker's cp refuses it, and not taken for the working
// directory.
func TestNormalizeCopyRefusesEmptyOperand(t *testing.T) {
	for _, test := range []struct {
		args []string
		want string
	}{
		{[]string{"cp", "", "demo@main:/app"}, "source can not be empty"},
		{[]string{"cp", "-a", "--", "", "demo@main:/app"}, "source can not be empty"},
		{[]string{"cp", "demo@main:/app", ""}, "destination can not be empty"},
	} {
		if got, err := normalizeHostPaths(test.args); err == nil || err.Error() != test.want {
			t.Errorf("normalizeHostPaths(%q) = %q, %v; want the error %q", test.args, got, err, test.want)
		}
	}
}

// An image load's or save's regular file is opened by the client and passed
// to the daemon.
func TestPrepareImageArchiveIOPassesRegularFiles(t *testing.T) {
	dir := t.TempDir()
	inputPath := filepath.Join(dir, "input.tar")
	if err := os.WriteFile(inputPath, []byte("archive-input"), 0600); err != nil {
		t.Fatal(err)
	}
	stdin := strings.NewReader("wrong")
	args, input, output, archive, closeArchive, err := prepareImageArchiveIO(
		[]string{"image", "load", "--platform", "linux/amd64", "-i", inputPath}, stdin, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if archive == nil || input != stdin || output != io.Discard {
		t.Fatalf("load archive=%v input=%v output=%v, want the file passed", archive, input, output)
	}
	data, err := io.ReadAll(archive)
	if err != nil {
		t.Fatal(err)
	}
	if err := closeArchive(true); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(args, " "); got != "image load --platform linux/amd64" || string(data) != "archive-input" {
		t.Fatalf("load args=%q data=%q", args, data)
	}

	outputPath := filepath.Join(dir, "output.tar")
	args, input, output, archive, closeArchive, err = prepareImageArchiveIO(
		[]string{"save", "--output=" + outputPath, "busybox:1.36"}, stdin, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if archive == nil || input != stdin || output != io.Discard {
		t.Fatalf("save archive=%v input=%v output=%v, want the file passed", archive, input, output)
	}
	if _, err := io.WriteString(archive, "archive-output"); err != nil {
		t.Fatal(err)
	}
	if err := closeArchive(true); err != nil {
		t.Fatal(err)
	}
	data, err = os.ReadFile(outputPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(args, " "); got != "save busybox:1.36" || string(data) != "archive-output" {
		t.Fatalf("save args=%q data=%q", args, data)
	}
}

// An image load's or save's file that is not a regular file is streamed.
func TestPrepareImageArchiveIOStreamsOtherFiles(t *testing.T) {
	args, input, output, archive, closeArchive, err := prepareImageArchiveIO(
		[]string{"load", "-i", os.DevNull}, strings.NewReader("wrong"), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if file, ok := input.(*os.File); !ok || file.Name() != os.DevNull || archive != nil || output != io.Discard || !commandUsesStdin(args) {
		t.Fatalf("load input=%v archive=%v stdin=%t, want %s streamed", input, archive, commandUsesStdin(args), os.DevNull)
	}
	if err := closeArchive(true); err != nil {
		t.Fatal(err)
	}
	args, input, output, archive, closeArchive, err = prepareImageArchiveIO(
		[]string{"save", "-o", os.DevNull, "busybox:1.36"}, strings.NewReader("stdin"), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if file, ok := output.(*os.File); !ok || file.Name() != os.DevNull || archive != nil || input == nil {
		t.Fatalf("save output=%v archive=%v, want %s streamed", output, archive, os.DevNull)
	}
	if err := closeArchive(true); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(args, " "); got != "save busybox:1.36" {
		t.Fatalf("save args=%q", args)
	}
}

// A checkpoint's or a restore's regular file is opened by the client and
// passed to the daemon.
func TestPrepareCheckpointArchiveIOPassesRegularFiles(t *testing.T) {
	dir := t.TempDir()
	outputPath := filepath.Join(dir, "output.ttc")
	stdin := strings.NewReader("stdin")
	args, input, output, archive, closeArchive, err := prepareCheckpointArchiveIO(
		[]string{"checkpoint", "demo@main", outputPath}, stdin, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if archive == nil || input != stdin || output != io.Discard {
		t.Fatalf("checkpoint archive=%v input=%v output=%v, want the file passed", archive, input, output)
	}
	if _, err := io.WriteString(archive, "checkpoint-output"); err != nil {
		t.Fatal(err)
	}
	if err := closeArchive(true); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(outputPath)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(args, " "); got != "checkpoint demo@main -" || string(data) != "checkpoint-output" {
		t.Fatalf("checkpoint args=%q data=%q", args, data)
	}

	inputPath := filepath.Join(dir, "input.ttc")
	if err := os.WriteFile(inputPath, []byte("checkpoint-input"), 0600); err != nil {
		t.Fatal(err)
	}
	args, input, output, archive, closeArchive, err = prepareCheckpointArchiveIO(
		[]string{"restore", "--node", "node-b", "--name", "copy", inputPath}, stdin, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if archive == nil || input != stdin || output != io.Discard {
		t.Fatalf("restore archive=%v input=%v output=%v, want the file passed", archive, input, output)
	}
	data, err = io.ReadAll(archive)
	if err != nil {
		t.Fatal(err)
	}
	if err := closeArchive(true); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(args, " "); got != "restore --node node-b --name copy -" || string(data) != "checkpoint-input" {
		t.Fatalf("restore args=%q data=%q", args, data)
	}
}

// A checkpoint's or a restore's file that is not a regular file is streamed.
func TestPrepareCheckpointArchiveIOStreamsOtherFiles(t *testing.T) {
	args, input, output, archive, closeArchive, err := prepareCheckpointArchiveIO(
		[]string{"checkpoint", "demo@main", os.DevNull}, strings.NewReader("stdin"), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if file, ok := output.(*os.File); !ok || file.Name() != os.DevNull || archive != nil || input == nil {
		t.Fatalf("checkpoint output=%v archive=%v, want %s streamed", output, archive, os.DevNull)
	}
	if err := closeArchive(true); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(args, " "); got != "checkpoint demo@main -" {
		t.Fatalf("checkpoint args=%q", args)
	}
	args, input, output, archive, closeArchive, err = prepareCheckpointArchiveIO(
		[]string{"restore", os.DevNull}, strings.NewReader("wrong"), io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if file, ok := input.(*os.File); !ok || file.Name() != os.DevNull || archive != nil || output != io.Discard || !commandUsesStdin(args) {
		t.Fatalf("restore input=%v archive=%v stdin=%t, want %s streamed", input, archive, commandUsesStdin(args), os.DevNull)
	}
	if err := closeArchive(true); err != nil {
		t.Fatal(err)
	}
}

// A checkpoint's or an image save's output file was opened, and truncated,
// before the daemon ran the command: one refused, a checkpoint of an exited
// branch or a save of a missing image, left an empty file at a new path, and
// emptied an older checkpoint or archive at the path. The output is written
// beside its path and takes its place only if the command succeeds, as
// Docker's save does; a symlink's target is replaced, with its permissions.
func TestArchiveOutputTakesItsPathOnlyOnSuccess(t *testing.T) {
	for _, command := range []string{"checkpoint", "save"} {
		prepare := func(path string) (*os.File, func(bool) error) {
			t.Helper()
			var archive *os.File
			var finish func(bool) error
			var err error
			if command == "checkpoint" {
				_, _, _, archive, finish, err = prepareCheckpointArchiveIO([]string{"checkpoint", "demo@main", path}, strings.NewReader(""), io.Discard)
			} else {
				_, _, _, archive, finish, err = prepareImageArchiveIO([]string{"save", "-o", path, "busybox:1.36"}, strings.NewReader(""), io.Discard)
			}
			if err != nil {
				t.Fatalf("%s to %s: %v", command, path, err)
			}
			if archive == nil {
				t.Fatalf("%s to %s passes no file", command, path)
			}
			if _, err := io.WriteString(archive, "new"); err != nil {
				t.Fatal(err)
			}
			return archive, finish
		}
		entries := func(dir string) []string {
			t.Helper()
			list, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			var names []string
			for _, entry := range list {
				names = append(names, entry.Name())
			}
			return names
		}
		check := func(path, want string, mode os.FileMode) {
			t.Helper()
			info, err := os.Stat(path)
			if err != nil {
				t.Fatalf("%s: %s: %v", command, path, err)
			}
			if data, err := os.ReadFile(path); err != nil || string(data) != want || info.Mode().Perm() != mode {
				t.Errorf("%s: %s holds %q (%v), mode %v; want %q, mode %v", command, path, data, err, info.Mode().Perm(), want, mode)
			}
		}
		dir := t.TempDir()
		older := filepath.Join(dir, "older")
		if err := os.WriteFile(older, []byte("older"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(older, 0640); err != nil {
			t.Fatal(err)
		}
		_, finish := prepare(older)
		check(older, "older", 0640)
		if err := finish(false); err != nil {
			t.Fatal(err)
		}
		check(older, "older", 0640)
		fresh := filepath.Join(dir, "fresh")
		_, finish = prepare(fresh)
		if err := finish(false); err != nil {
			t.Fatal(err)
		}
		if got := entries(dir); !slices.Equal(got, []string{"older"}) {
			t.Errorf("%s: failed commands left %q", command, got)
		}
		_, finish = prepare(older)
		if err := finish(true); err != nil {
			t.Fatal(err)
		}
		check(older, "new", 0640)
		_, finish = prepare(fresh)
		if err := finish(true); err != nil {
			t.Fatal(err)
		}
		check(fresh, "new", 0600)
		targets := t.TempDir()
		target := filepath.Join(targets, "target")
		if err := os.WriteFile(target, []byte("older"), 0600); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(dir, "link")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		_, finish = prepare(link)
		// The new file is beside the file it is to replace, in its
		// filesystem.
		if got := entries(targets); len(got) != 2 {
			t.Errorf("%s: through %s wrote %q beside its target", command, link, got)
		}
		if err := finish(true); err != nil {
			t.Fatal(err)
		}
		if info, err := os.Lstat(link); err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Errorf("%s: through %s replaced the symlink: %v", command, link, err)
		}
		check(target, "new", 0600)
		if got := entries(dir); !slices.Equal(got, []string{"fresh", "link", "older"}) {
			t.Errorf("%s: left %q", command, got)
		}
		if got := entries(targets); !slices.Equal(got, []string{"target"}) {
			t.Errorf("%s: left %q beside the symlink's target", command, got)
		}
	}
}

// serveArchiveCommand answers one command on listener as ttcd answers a
// checkpoint or an image save that it runs or refuses: it writes the
// archive file the request passed, and exits with status.
func serveArchiveCommand(listener net.Listener, status int) <-chan error {
	served := make(chan error, 1)
	go func() {
		served <- func() error {
			conn, err := listener.Accept()
			if err != nil {
				return err
			}
			defer conn.Close()
			header := make([]byte, 64<<10)
			oob := make([]byte, syscall.CmsgSpace(4))
			n, oobn, _, _, err := conn.(*net.UnixConn).ReadMsgUnix(header, oob)
			if err != nil {
				return err
			}
			messages, err := syscall.ParseSocketControlMessage(oob[:oobn])
			if err != nil || len(messages) != 1 {
				return fmt.Errorf("the request passed %d control messages: %v", len(messages), err)
			}
			fds, err := syscall.ParseUnixRights(&messages[0])
			if err != nil || len(fds) != 1 {
				return fmt.Errorf("the request passed %d files: %v", len(fds), err)
			}
			archive := os.NewFile(uintptr(fds[0]), "archive")
			defer archive.Close()
			line := header[:n]
			if !bytes.HasSuffix(line, []byte("\n")) {
				rest, err := bufio.NewReader(conn).ReadBytes('\n')
				if err != nil {
					return err
				}
				line = append(line, rest...)
			}
			var req request
			if err := json.Unmarshal(line, &req); err != nil {
				return err
			}
			if !req.ArchiveFile {
				return fmt.Errorf("request %q does not say it passes its archive file", req.Args)
			}
			if _, err := archive.WriteString("new"); err != nil {
				return err
			}
			var writeMu sync.Mutex
			if status != 0 {
				if err := writeFrame(conn, &writeMu, daemonFrameStderr, []byte("ttc: refused\n")); err != nil {
					return err
				}
			}
			var encoded [4]byte
			binary.BigEndian.PutUint32(encoded[:], uint32(status))
			return writeFrame(conn, &writeMu, daemonFrameStatus, encoded[:])
		}()
	}()
	return served
}

// The client puts an archive output in its path's place by the status of the
// command that wrote it: one refused, as a checkpoint of an exited branch
// is, leaves an older file there whole, though ttcd wrote some of the
// output.
func TestRunPutsAnArchiveOutputInPlaceOnlyOnSuccess(t *testing.T) {
	for _, test := range []struct {
		args   []string
		status int
		want   string
	}{
		{[]string{"checkpoint", "demo@x"}, 1, "older"},
		{[]string{"save", "nosuch:none", "-o"}, 1, "older"},
		{[]string{"checkpoint", "demo@main"}, 0, "new"},
		{[]string{"save", "busybox:1.36", "-o"}, 0, "new"},
	} {
		socket := filepath.Join(shortSocketDir(t), "ttcd.sock")
		listener, err := net.Listen("unix", socket)
		if err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		path := filepath.Join(dir, "out")
		if err := os.WriteFile(path, []byte("older"), 0600); err != nil {
			t.Fatal(err)
		}
		served := serveArchiveCommand(listener, test.status)
		args := append(append([]string{"--daemon-socket", socket}, test.args...), path)
		var stdout, stderr bytes.Buffer
		status := Run(args, strings.NewReader(""), &stdout, &stderr)
		err = <-served
		listener.Close()
		if err != nil {
			t.Fatal(err)
		}
		if status != test.status {
			t.Errorf("Run(%q) = %d, want %d: %s", args, status, test.status, stderr.String())
		}
		if data, err := os.ReadFile(path); err != nil || string(data) != test.want {
			t.Errorf("Run(%q) left %q (%v), want %q", args, data, err, test.want)
		}
		if list, err := os.ReadDir(dir); err != nil || len(list) != 1 {
			t.Errorf("Run(%q) left %d files beside %s: %v", args, len(list), path, err)
		}
	}
}

// shortSocketDir returns a directory for a Unix socket whose path fits in
// sockaddr_un on every host; t.TempDir can exceed Darwin's 104 bytes.
func shortSocketDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "ttc-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func TestNormalizeEnvironmentImports(t *testing.T) {
	t.Setenv("TTC_TEST_CLIENT_ENV", "from-client")
	for _, test := range []struct {
		args []string
		want []string
	}{
		{[]string{"run", "-e", "TTC_TEST_CLIENT_ENV", "alpine"}, []string{"run", "-e", "TTC_TEST_CLIENT_ENV=from-client", "alpine"}},
		{[]string{"create", "--name", "demo", "--env=TTC_TEST_CLIENT_ENV", "alpine"}, []string{"create", "--name", "demo", "--env=TTC_TEST_CLIENT_ENV=from-client", "alpine"}},
		{[]string{"container", "run", "-e=TTC_TEST_CLIENT_ENV", "alpine"}, []string{"container", "run", "-e=TTC_TEST_CLIENT_ENV=from-client", "alpine"}},
		{[]string{"run", "--env", "TTC_TEST_CLIENT_ENV=explicit", "alpine"}, []string{"run", "--env", "TTC_TEST_CLIENT_ENV=explicit", "alpine"}},
		{[]string{"run", "--env", "TTC_TEST_MISSING_ENV", "alpine"}, []string{"run", "--env", "TTC_TEST_MISSING_ENV", "alpine"}},
		{[]string{"run", "alpine", "sh", "-c", "echo", "--env", "TTC_TEST_CLIENT_ENV"}, []string{"run", "alpine", "sh", "-c", "echo", "--env", "TTC_TEST_CLIENT_ENV"}},
		{[]string{"exec", "-e", "TTC_TEST_CLIENT_ENV", "demo@main", "true"}, []string{"exec", "-e", "TTC_TEST_CLIENT_ENV=from-client", "demo@main", "true"}},
		{[]string{"container", "exec", "-it", "-u", "nobody", "--session", "s1", "--env=TTC_TEST_CLIENT_ENV", "-e", "TTC_TEST_MISSING_ENV", "demo@main", "true"}, []string{"container", "exec", "-it", "-u", "nobody", "--session", "s1", "--env=TTC_TEST_CLIENT_ENV=from-client", "-e", "TTC_TEST_MISSING_ENV", "demo@main", "true"}},
		{[]string{"exec", "demo@main", "env", "-e", "TTC_TEST_CLIENT_ENV"}, []string{"exec", "demo@main", "env", "-e", "TTC_TEST_CLIENT_ENV"}},
		{[]string{"exec", "-w", "-e", "TTC_TEST_CLIENT_ENV", "true"}, []string{"exec", "-w", "-e", "TTC_TEST_CLIENT_ENV", "true"}},
		{[]string{"exec", "--env-file", "vars", "-e", "TTC_TEST_CLIENT_ENV", "demo@main", "true"}, []string{"exec", "--env-file", "vars", "-e", "TTC_TEST_CLIENT_ENV=from-client", "demo@main", "true"}},
		// Every option of ttcd's run that takes a value, as ttcd parses
		// it, comes before the image.
		{[]string{"run", "--gfx-fork", "snapshot", "--nvproxy-fork", "device-lost", "--interface-name", "eth1", "-name", "web", "-e", "TTC_TEST_CLIENT_ENV", "alpine"}, []string{"run", "--gfx-fork", "snapshot", "--nvproxy-fork", "device-lost", "--interface-name", "eth1", "-name", "web", "-e", "TTC_TEST_CLIENT_ENV=from-client", "alpine"}},
	} {
		if got := normalizeEnvironmentImports(test.args); !reflect.DeepEqual(got, test.want) {
			t.Errorf("normalizeEnvironmentImports(%q)=%q, want %q", test.args, got, test.want)
		}
	}
}

func TestExplainDaemonExecFailure(t *testing.T) {
	killed := exec.Command("/bin/sh", "-c", "kill -KILL $$").Run()
	explained := explainDaemonExecFailure("/nonexistent/ttcd", killed)
	if runtime.GOOS == "darwin" {
		if !strings.Contains(explained.Error(), "code signature") || !strings.Contains(explained.Error(), "codesign --force") {
			t.Errorf("killed ttcd explained as %q, want its code signature and how to sign it", explained)
		}
	} else if explained != killed {
		t.Errorf("killed ttcd explained as %q, want %q", explained, killed)
	}
	failed := exec.Command("/bin/sh", "-c", "exit 3").Run()
	if got := explainDaemonExecFailure("/nonexistent/ttcd", failed); got != failed {
		t.Errorf("failed ttcd explained as %q, want %q", got, failed)
	}
}
