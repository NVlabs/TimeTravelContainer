// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package cmd

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// A child's exit is awaited in the poller, not in a system call that holds a
// thread.
func TestAwaitExitWaitsInThePoller(t *testing.T) {
	// A kernel before 5.10, or a container's seccomp policy, has no pidfd
	// that polls, and awaitExit returns at once for a Wait to wait.
	fd, err := unix.PidfdOpen(os.Getpid(), unix.PIDFD_NONBLOCK)
	if err != nil {
		t.Skipf("no pidfd that polls here: %v", err)
	}
	unix.Close(fd)
	child := exec.Command("sleep", "0.3")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	done := make(chan time.Duration)
	go func() {
		awaitExit(child.Process.Pid)
		done <- time.Since(started)
	}()
	time.Sleep(100 * time.Millisecond)
	stacks := make([]byte, 1<<20)
	stacks = stacks[:runtime.Stack(stacks, true)]
	for _, stack := range strings.Split(string(stacks), "\n\n") {
		if strings.Contains(stack, "awaitExit") && !strings.Contains(stack, "[IO wait") {
			t.Errorf("the goroutine awaiting the exit is not in the poller:\n%s", stack)
		}
	}
	if waited := <-done; waited < 250*time.Millisecond {
		t.Errorf("awaitExit returned after %v, before the child exited", waited)
	}
	if err := child.Wait(); err != nil {
		t.Fatal(err)
	}
}

// A wait for an exit that came before it began, whose readiness the poller
// took as it took the pidfd, ends. The console followers of the daemon's
// families, and their exec sidecars, which can exit at once, were awaited
// forever, unreaped, and their families' exits went unobserved.
func TestAwaitPidfdSeesAnEarlierExit(t *testing.T) {
	child := exec.Command("true")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	// The child exits, and stays to be waited for.
	var info unix.Siginfo
	if err := unix.Waitid(unix.P_PID, child.Process.Pid, &info, unix.WEXITED|unix.WNOWAIT, nil); err != nil {
		t.Fatal(err)
	}
	fd, err := unix.PidfdOpen(child.Process.Pid, unix.PIDFD_NONBLOCK)
	if err != nil {
		t.Skipf("no pidfd that polls here: %v", err)
	}
	pidfd := os.NewFile(uintptr(fd), "pidfd")
	defer pidfd.Close()
	// Idle, the scheduler polls, and the poller takes the pidfd's readiness.
	time.Sleep(50 * time.Millisecond)
	done := make(chan struct{})
	go func() {
		awaitPidfd(pidfd)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the wait missed an exit that came before it began")
	}
	if err := child.Wait(); err != nil {
		t.Fatal(err)
	}
}

// The daemon names its client, and with a shared access, admits the owner
// without reading its groups.
func TestCheckDaemonPeerNamesTheClient(t *testing.T) {
	server, client := connectedUnixPair(t)
	defer client.Close()
	defer server.Close()
	peer, err := checkDaemonPeer(server, daemonAccess{shared: true, group: "proj", gid: 2147483000})
	if err != nil || peer.UID != os.Geteuid() || peer.GID != os.Getegid() {
		t.Fatalf("peer=(%+v, %v)", peer, err)
	}
}

// SO_PEERGROUPS, and on an older kernel /proc, tell the client's groups.
func TestPeerGroupsAreTheClientsGroups(t *testing.T) {
	server, client := connectedUnixPair(t)
	defer client.Close()
	defer server.Close()
	want, err := os.Getgroups()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := server.(*net.UnixConn).SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var groups []int
	var groupsErr error
	if err := raw.Control(func(fd uintptr) {
		groups, groupsErr = peerGroups(int(fd), os.Getpid())
	}); err != nil {
		t.Fatal(err)
	}
	slices.Sort(groups)
	slices.Sort(want)
	if groupsErr != nil || !slices.Equal(groups, want) {
		t.Fatalf("peer groups=(%v, %v), want %v", groups, groupsErr, want)
	}
	process, err := processGroups(os.Getpid())
	slices.Sort(process)
	if err != nil || !slices.Equal(process, want) {
		t.Fatalf("process groups=(%v, %v), want %v", process, err, want)
	}
}

func connectedUnixPair(t *testing.T) (net.Conn, net.Conn) {
	t.Helper()
	listener, err := net.Listen("unix", filepath.Join(t.TempDir(), "s"))
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		conn, _ := listener.Accept()
		accepted <- conn
	}()
	client, err := net.Dial("unix", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	server := <-accepted
	if server == nil {
		t.Fatal("accepting the client failed")
	}
	return server, client
}

// TestChildFDTablesBeginGrown checks that a process that the daemon starts,
// once it has grown its children's descriptor tables, begins with a table of
// childFDTableSize descriptors, which it opens up to without growing it.
func TestChildFDTablesBeginGrown(t *testing.T) {
	var limit unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_NOFILE, &limit); err != nil || limit.Cur < childFDTableSize {
		t.Skipf("a limit of %d descriptors (%v) leaves the tables as they are", limit.Cur, err)
	}
	GrowChildFDTables()
	GrowChildFDTables()
	out, err := exec.Command("cat", "/proc/self/status").Output()
	if err != nil {
		t.Fatalf("reading a child's status: %v", err)
	}
	for _, line := range strings.Split(string(out), "\n") {
		if size, ok := strings.CutPrefix(line, "FDSize:"); ok {
			if n, err := strconv.Atoi(strings.TrimSpace(size)); err != nil || n < childFDTableSize {
				t.Fatalf("a child's table has room for %q descriptors, want at least %d", size, childFDTableSize)
			}
			// The daemon keeps one descriptor for the purpose, however
			// often it grows the tables.
			kept := 0
			entries, err := os.ReadDir("/proc/self/fd")
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range entries {
				if n, err := strconv.Atoi(entry.Name()); err == nil && n >= childFDTableSize-1 {
					kept++
				}
			}
			if kept != 1 {
				t.Fatalf("%d descriptors from %d, want 1", kept, childFDTableSize-1)
			}
			return
		}
	}
	t.Fatalf("no FDSize in a child's status:\n%s", out)
}
