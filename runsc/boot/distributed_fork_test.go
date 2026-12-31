// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package boot

import (
	"errors"
	"io"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/sentry/checkpoint"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
	"gvisor.dev/gvisor/runsc/boot/sentryapi"
)

func TestAliasLiveForkFilesystemResources(t *testing.T) {
	current := checkpoint.ResourceID{ContainerName: "ttc-volume", Path: "node-a-repository"}
	incoming := checkpoint.ResourceID{ContainerName: "ttc-volume", Path: "node-b-repository"}
	resource := new(int)
	resources := vfs.LiveForkFilesystemResources{current: resource}

	aliased, err := aliasLiveForkFilesystemResources(resources, map[string]string{current.Path: incoming.Path})
	if err != nil {
		t.Fatalf("aliasLiveForkFilesystemResources: %v", err)
	}
	if got := aliased[current]; got != resource {
		t.Fatalf("current identity maps to %p, want %p", got, resource)
	}
	if got := aliased[incoming]; got != resource {
		t.Fatalf("incoming identity maps to %p, want %p", got, resource)
	}
	if _, ok := resources[incoming]; ok {
		t.Fatal("aliasing mutated the caller's resource map")
	}
}

func TestAliasLiveForkFilesystemResourcesRejectsMissingCurrent(t *testing.T) {
	_, err := aliasLiveForkFilesystemResources(vfs.LiveForkFilesystemResources{}, map[string]string{"missing": "incoming"})
	if err == nil {
		t.Fatal("aliasLiveForkFilesystemResources succeeded without the active resource")
	}
}

func TestAliasRestoreFilesystemResourcesAcrossReturnHop(t *testing.T) {
	current := checkpoint.ResourceID{ContainerName: "ttc-volume", Path: "node-b-current"}
	stale := checkpoint.ResourceID{ContainerName: "ttc-volume", Path: "node-b-first-import"}
	incoming := checkpoint.ResourceID{ContainerName: "ttc-volume", Path: "node-a-return-hop"}
	resource := vfs.RestoreFilesystemResource{Resource: new(int), Branch: "branch"}
	resources := vfs.RestoreFilesystemResources{current: resource, stale: resource}

	aliased, err := aliasRestoreFilesystemResources(resources, map[string]string{current.Path: incoming.Path})
	if err != nil {
		t.Fatalf("aliasRestoreFilesystemResources: %v", err)
	}
	for _, id := range []checkpoint.ResourceID{current, stale, incoming} {
		if got, ok := aliased[id]; !ok || got.Resource != resource.Resource || got.Branch != resource.Branch {
			t.Fatalf("identity %q maps to %+v, want %+v", id, got, resource)
		}
	}
	if _, ok := resources[incoming]; ok {
		t.Fatal("aliasing mutated the caller's resource map")
	}
}

func TestAliasRestoreFilesystemResourcesRejectsMissingCurrent(t *testing.T) {
	_, err := aliasRestoreFilesystemResources(vfs.RestoreFilesystemResources{}, map[string]string{"missing": "incoming"})
	if err == nil {
		t.Fatal("aliasRestoreFilesystemResources succeeded without the active resource")
	}
}

// While a restore holds the loader's lock, a runtime that asks whether the
// container still runs is told at once that it is being created, instead of
// waiting for the restore to finish.
func TestContainerRuntimeStateDuringRestore(t *testing.T) {
	l := &Loader{}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.restoring.Store(true)
	defer l.restoring.Store(false)
	answered := make(chan sentryapi.ContainerRuntimeState, 1)
	go func() { answered <- l.containerRuntimeState("restoring") }()
	select {
	case state := <-answered:
		if state != sentryapi.RuntimeStateCreating {
			t.Errorf("containerRuntimeState during a restore=%v, want %v", state, sentryapi.RuntimeStateCreating)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("containerRuntimeState waited for the restore")
	}
}

// An abort of a remote fork's import closes the streams with which it reads
// the fork's source, and the reads that wait on them end, of that import
// alone. A stream that it opens later is closed as it opens. Its graph
// relay's socket is shut down and left to the relay client, which closes
// it. A stream that closes leaves the import's record, and so does an import
// whose streams all closed, unless it was aborted.
func TestAbortDistributedImport(t *testing.T) {
	l := &Loader{}
	pipe := func() (net.Conn, net.Conn) {
		a, b := net.Pipe()
		t.Cleanup(func() {
			a.Close()
			b.Close()
		})
		return a, b
	}
	conn, _ := pipe()
	second, _ := pipe()
	other, otherPeer := pipe()
	stream := l.trackDistributedImport("fork", conn)
	secondStream := l.trackDistributedImport("fork", second)
	otherStream := l.trackDistributedImport("other", other)
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	relayFile := os.NewFile(uintptr(fds[0]), "relay")
	relayPeer := os.NewFile(uintptr(fds[1]), "relay-peer")
	t.Cleanup(func() { relayPeer.Close() })
	relay := l.trackDistributedImportFile("fork", relayFile)

	read := func(r io.Reader) <-chan error {
		done := make(chan error, 1)
		go func() {
			_, err := r.Read(make([]byte, 1))
			done <- err
		}()
		return done
	}
	reads := map[string]<-chan error{"stream": read(stream), "relay": read(relay)}
	for name, done := range reads {
		select {
		case err := <-done:
			t.Fatalf("a read of the silent %s ended: %v", name, err)
		case <-time.After(50 * time.Millisecond):
		}
	}

	if closed := l.abortDistributedImport("fork"); closed != 3 {
		t.Errorf("the abort closed %d streams, want 3", closed)
	}
	for name, done := range reads {
		select {
		case err := <-done:
			if err == nil {
				t.Errorf("the read of the %s ended without an error", name)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("the read of the %s waits on 10 s after the abort", name)
		}
	}
	// closed reports whether conn is closed: a write to an open net.Pipe end
	// waits for a reader, until its deadline.
	closed := func(conn net.Conn) bool {
		conn.SetWriteDeadline(time.Now().Add(time.Second))
		_, err := conn.Write([]byte{1})
		return errors.Is(err, io.ErrClosedPipe)
	}
	if !closed(secondStream) {
		t.Error("the import's second stream is open after the abort")
	}
	if err := relay.Close(); err != nil {
		t.Errorf("the relay client's close of its socket: %v, want the socket still open", err)
	}
	if !l.distributedImportAborted("fork") || l.distributedImportAborted("other") {
		t.Errorf("aborted: the import %t, the other %t; want true, false", l.distributedImportAborted("fork"), l.distributedImportAborted("other"))
	}

	// The other import reads on.
	go otherPeer.Write([]byte{7})
	got := make([]byte, 1)
	if _, err := otherStream.Read(got); err != nil || got[0] != 7 {
		t.Errorf("the other import's read: %v, %v; want 7", got, err)
	}

	// A stream that the aborted import opens later is closed as it opens.
	late, _ := pipe()
	if !closed(l.trackDistributedImport("fork", late)) {
		t.Error("a stream that the aborted import opened later is open")
	}

	if err := otherStream.Close(); err != nil {
		t.Fatal(err)
	}
	l.distributedImportsMu.Lock()
	_, otherLeft := l.distributedImports["other"]
	aborted := l.distributedImports["fork"]
	l.distributedImportsMu.Unlock()
	if otherLeft {
		t.Error("the record of an import whose streams all closed is left")
	}
	if aborted == nil || len(aborted.streams) != 0 {
		t.Errorf("the aborted import's record is %+v, want one with no streams", aborted)
	}

	// A restore of the aborted import is refused before it opens anything.
	_, err = l.restoreDistributedFork(&DistributedForkRestoreArgs{
		SessionID: "fork", FamilyID: "family", TargetBranchID: "branch", Address: "source:1",
		MetadataBytes: 1, MaxTransferBytes: 1, MaxParallel: 1, Timeout: time.Second, AckBatchPages: 1,
	})
	if err == nil || !strings.Contains(err.Error(), "was aborted") {
		t.Errorf("the restore of the aborted import: %v, want its refusal", err)
	}
}
