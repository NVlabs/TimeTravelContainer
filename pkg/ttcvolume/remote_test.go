// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ttcvolume

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/ttcsnapshot"
)

type testSharedCatalog struct{ store *ttcsnapshot.SharedPackStore }

type testRemoteCatalog interface {
	RemoteObjectReader
	RemoteObjectCatalog
}

func (c testSharedCatalog) RemoteObject(id ttcsnapshot.ObjectID) (ttcsnapshot.Object, error) {
	return c.store.Object(id)
}

func (c testSharedCatalog) ReadObjectRange(object string, destination []byte, offset int64) (int, error) {
	id, err := ttcsnapshot.ParseObjectID(object)
	if err != nil {
		return 0, err
	}
	return c.store.ReadObjectRange(context.Background(), id, destination, offset)
}

func attachTestRemote(t *testing.T, source, target *Repository, sourceBranch, targetBranch string, reader testRemoteCatalog) <-chan error {
	t.Helper()
	server, client := net.Pipe()
	var token RemoteToken
	copy(token[:], []byte("graph-only-token"))
	key := RemoteSourceKey(sha256.Sum256([]byte("rootfs-upper")))
	serverErr := make(chan error, 1)
	go func() {
		entry := RemoteObjectSource{Key: key, Repository: source, Branch: sourceBranch}
		if reader != nil {
			entry = RemoteObjectSource{Key: key, Reader: reader, Catalog: reader}
		}
		serverErr <- ServeRemoteObjects(server, token, []RemoteObjectSource{entry})
	}()
	if err := target.AttachRemoteObjectSource(client, token, key, targetBranch); err != nil {
		t.Fatal(err)
	}
	return serverErr
}

// TestRemoteSourceServesOnlyItsBranch serves one sealed branch of a
// repository holding a sibling's private file: a client with the right token
// reads the branch's files, and neither the sibling's file nor its tree.
func TestRemoteSourceServesOnlyItsBranch(t *testing.T) {
	manager := openTestManager(t)
	source, err := manager.Create("source")
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	write := func(branch, name string, mode uint32, data string) {
		t.Helper()
		ino, err := source.CreateRegular(branch, RootInode, name, mode, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		if n, _, err := source.WriteAt(branch, ino, []byte(data), 0); err != nil || n != len(data) {
			t.Fatalf("WriteAt: %d, %v", n, err)
		}
	}
	write(MainBranch, "shared", 0644, "bytes every branch has")
	if err := source.Fork(MainBranch, "sibling"); err != nil {
		t.Fatal(err)
	}
	write("sibling", "secret", 0600, "bytes only the sibling has")
	for _, fork := range [][2]string{{"sibling", "sibling-sealed"}, {MainBranch, "sealed"}} {
		if err := source.Fork(fork[0], fork[1]); err != nil {
			t.Fatal(err)
		}
	}
	served, err := source.BranchObjects("sealed")
	if err != nil {
		t.Fatal(err)
	}
	siblings, err := source.BranchObjects("sibling-sealed")
	if err != nil {
		t.Fatal(err)
	}
	var shared, secret string
	for object := range siblings {
		if _, ok := served[object]; ok {
			shared = object
		} else {
			secret = object
		}
	}
	siblingRoot, ok := source.graph.Root(graphRootName("sibling-sealed"))
	if shared == "" || secret == "" || !ok {
		t.Fatalf("objects: shared %q, sibling's own %q, sibling's root %t", shared, secret, ok)
	}
	var token RemoteToken
	copy(token[:], []byte("one-branch-token"))
	key := RemoteSourceKey(sha256.Sum256([]byte("rootfs-upper")))
	request := func(kind remoteMessageType, object string, length uint32) ([]byte, error) {
		server, client := net.Pipe()
		defer client.Close()
		go ServeRemoteObjects(server, token, []RemoteObjectSource{{Key: key, Repository: source, Branch: "sealed"}})
		remote := &remoteObjectClient{conn: client, token: token, source: key}
		return remote.request(kind, object, 0, length)
	}
	if got, err := request(remotePull, shared, uint32(served[shared])); err != nil || string(got) != "bytes every branch has" {
		t.Fatalf("the branch's own file: %q, %v", got, err)
	}
	for _, denied := range []struct {
		kind   remoteMessageType
		object string
		length uint32
	}{
		{remotePull, secret, uint32(siblings[secret])},
		{remoteMetadataPull, secret, 0},
		{remoteMetadataPull, siblingRoot.String(), 0},
	} {
		if got, err := request(denied.kind, denied.object, denied.length); err == nil {
			t.Errorf("request %d of the sibling's %s served %q", denied.kind, denied.object, got)
		}
	}
	// A migration's source serves the diff base of the branch it moves too.
	siblingBase, ok := source.graph.Root(graphBaseRootName("sibling"))
	if !ok {
		t.Fatal("the sibling has no diff base")
	}
	withBase := func(kind remoteMessageType, object string, length uint32) ([]byte, error) {
		server, client := net.Pipe()
		defer client.Close()
		go ServeRemoteObjects(server, token, []RemoteObjectSource{{Key: key, Repository: source, Branch: "sealed", BaseOf: "sibling"}})
		remote := &remoteObjectClient{conn: client, token: token, source: key}
		return remote.request(kind, object, 0, length)
	}
	if _, err := withBase(remoteMetadataPull, siblingBase.String(), 0); err != nil {
		t.Errorf("the moved branch's diff base: %v", err)
	}
	if got, err := withBase(remotePull, secret, uint32(siblings[secret])); err == nil {
		t.Errorf("a source with the sibling's diff base served its file %q", got)
	}
	// A source names the branch it serves, or serves nothing.
	server, client := net.Pipe()
	defer client.Close()
	go ServeRemoteObjects(server, token, []RemoteObjectSource{{Key: key, Repository: source}})
	remote := &remoteObjectClient{conn: client, token: token, source: key}
	if got, err := remote.request(remotePull, shared, 0, uint32(served[shared])); err == nil {
		t.Errorf("a source of no branch served %q", got)
	}
}

// sealBranch seals the branch "sealed" of source with one file, and returns
// the file's object and its bytes.
func sealBranch(t *testing.T, source *Repository) (string, string) {
	t.Helper()
	const data = "bytes of the sealed branch"
	ino, err := source.CreateRegular(MainBranch, RootInode, "file", 0644, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if n, _, err := source.WriteAt(MainBranch, ino, []byte(data), 0); err != nil || n != len(data) {
		t.Fatalf("WriteAt: %d, %v", n, err)
	}
	if err := source.Fork(MainBranch, "sealed"); err != nil {
		t.Fatal(err)
	}
	served, err := source.BranchObjects("sealed")
	if err != nil || len(served) != 1 {
		t.Fatalf("the sealed branch's objects: %v, %v", served, err)
	}
	for object := range served {
		return object, data
	}
	panic("unreachable")
}

// pullWithin pulls object from a server of sources, and fails the test unless
// it answers data within 5 s.
func pullWithin(t *testing.T, sources []RemoteObjectSource, key RemoteSourceKey, object, data string) {
	t.Helper()
	var token RemoteToken
	copy(token[:], []byte("one-branch-token"))
	server, client := net.Pipe()
	defer client.Close()
	go ServeRemoteObjects(server, token, sources)
	remote := &remoteObjectClient{conn: client, token: token, source: key}
	answered := make(chan error, 1)
	go func() {
		got, err := remote.request(remotePull, object, 0, uint32(len(data)))
		if err == nil && string(got) != data {
			err = fmt.Errorf("pulled %q", got)
		}
		answered <- err
	}()
	select {
	case err := <-answered:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the server did not answer in 5 s")
	}
}

// TestRemoteSourceServesWhileItsRepositoriesAreFenced serves a sealed branch
// while mutations hold the fences of its repository and of another repository
// of the runtime. A runtime's drain of its own import holds the fence while it
// reads metadata from the import's source, which may be a runtime draining an
// import from this one: two runtimes that forked to each other waited on each
// other for good.
func TestRemoteSourceServesWhileItsRepositoriesAreFenced(t *testing.T) {
	manager := openTestManager(t)
	source, err := manager.Create("source")
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	object, data := sealBranch(t, source)
	other, err := manager.Create("other")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	fenced := make(chan struct{})
	release := make(chan struct{})
	var holders sync.WaitGroup
	defer holders.Wait()
	defer close(release)
	for _, repository := range []*Repository{other, source} {
		holders.Add(1)
		go func() {
			defer holders.Done()
			_ = repository.withLock(func() error {
				fenced <- struct{}{}
				<-release
				return nil
			})
		}()
		<-fenced
	}
	key := RemoteSourceKey(sha256.Sum256([]byte("rootfs-upper")))
	pullWithin(t, []RemoteObjectSource{
		{Key: RemoteSourceKey(sha256.Sum256([]byte("other"))), Repository: other, Branch: "sealed", BaseOf: MainBranch},
		{Key: key, Repository: source, Branch: "sealed", BaseOf: MainBranch},
	}, key, object, data)
}

// TestRemoteSourceServesABranchSealedAfterItOpened serves a branch that
// another handle of the repository sealed after the serving one loaded its
// graph.
func TestRemoteSourceServesABranchSealedAfterItOpened(t *testing.T) {
	manager := openTestManager(t)
	source, err := manager.Create("source")
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	early, err := manager.Open("source")
	if err != nil {
		t.Fatal(err)
	}
	defer early.Close()
	object, data := sealBranch(t, source)
	key := RemoteSourceKey(sha256.Sum256([]byte("rootfs-upper")))
	pullWithin(t, []RemoteObjectSource{{Key: key, Repository: early, Branch: "sealed"}}, key, object, data)
}

func TestRemoteClientPreservesFirstTerminalProtocolError(t *testing.T) {
	server, client := net.Pipe()
	defer client.Close()
	var token RemoteToken
	copy(token[:], []byte("terminal-error"))
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer server.Close()
		request, err := readRemoteHeader(server)
		if err != nil {
			return
		}
		_ = writeRemoteFailure(server, request, "authoritative object is unavailable")
	}()
	remote := &remoteObjectClient{conn: client, token: token}
	_, first := remote.request(remotePull, "object", 0, 1)
	if first == nil || !strings.Contains(first.Error(), "authoritative object is unavailable") {
		t.Fatalf("first request error=%v", first)
	}
	<-done
	_, second := remote.request(remotePull, "object", 0, 1)
	if second == nil || second.Error() != first.Error() {
		t.Fatalf("second request error=%v, want preserved %q", second, first)
	}
}

func finishTestRemote(t *testing.T, target *Repository, serverErr <-chan error) {
	t.Helper()
	if err := target.MaterializeRemoteObjects(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-serverErr:
		if err != nil && !errors.Is(err, io.EOF) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("source stream remained open after target materialization")
	}
}

func TestRemoteDescriptorFetchesWholeFileAndPrivatizesWrites(t *testing.T) {
	sourceManager := openTestManager(t)
	source, err := sourceManager.Create("source")
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	ino, err := source.CreateRegular(MainBranch, RootInode, "large", 0644, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	payload := make([]byte, 2*remoteExtentBytes+12345)
	for i := range payload {
		payload[i] = byte(i*31 + 7)
	}
	if n, _, err := source.WriteAt(MainBranch, ino, payload, 0); err != nil || n != len(payload) {
		t.Fatalf("WriteAt: %d, %v", n, err)
	}
	if err := source.Fork(MainBranch, "sealed"); err != nil {
		t.Fatal(err)
	}
	descriptor, err := source.DescribeRemoteSnapshot("sealed")
	if err != nil {
		t.Fatal(err)
	}
	if descriptor.Snapshot.LogicalBytes != uint64(len(payload)) {
		t.Fatalf("logical bytes=%d, want %d", descriptor.Snapshot.LogicalBytes, len(payload))
	}
	targetManager := openTestManager(t)
	target, err := targetManager.ImportPrivateRemoteDescriptor(filepath.Join(targetManager.root, "target"), "target", descriptor, "imported")
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	serverErr := attachTestRemote(t, source, target, "sealed", "imported", nil)
	var materialized []string
	unregister := target.RegisterMaterializationHook(func(object string) { materialized = append(materialized, object) })
	defer unregister()
	got := make([]byte, 4096)
	offset := int64(remoteExtentBytes + 123)
	if n, err := target.ReadAt("imported", ino, got, offset); err != nil || n != len(got) {
		t.Fatalf("remote ReadAt: %d, %v", n, err)
	}
	if !bytes.Equal(got, payload[offset:offset+int64(len(got))]) || len(materialized) != 1 {
		t.Fatalf("whole-file materialization mismatch; hooks=%v", materialized)
	}
	if n, cloned, err := target.WriteAt("imported", ino, []byte("TARGET"), 17); err != nil || n != 6 || !cloned {
		t.Fatalf("target WriteAt: n=%d cloned=%t err=%v", n, cloned, err)
	}
	if got := readAll(t, source, "sealed", ino); !bytes.Equal([]byte(got), payload) {
		t.Fatal("target write changed source")
	}
	finishTestRemote(t, target, serverErr)
}

// countingConn counts the bytes a client reads from its source.
type countingConn struct {
	net.Conn
	read atomic.Int64
}

func (c *countingConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.read.Add(int64(n))
	return n, err
}

// A sparse file crosses to a client without its zeros from a source that
// says it answers a range of zeros with none, and with them, as before,
// from a source of an earlier release, which does not say so.
func TestRemoteSparseFileCrossesWithoutItsZeros(t *testing.T) {
	for _, zeroRanges := range []bool{true, false} {
		t.Run(fmt.Sprintf("zeroRanges=%t", zeroRanges), func(t *testing.T) {
			defer func(served bool) { remoteServesZeroRanges = served }(remoteServesZeroRanges)
			remoteServesZeroRanges = zeroRanges
			source, err := openTestManager(t).Create("source")
			if err != nil {
				t.Fatal(err)
			}
			defer source.Close()
			ino, err := source.CreateRegular(MainBranch, RootInode, "sparse", 0644, 0, 0)
			if err != nil {
				t.Fatal(err)
			}
			// Data in three of a file's nine ranges: the first, the fourth,
			// across two of its pages, and the last, partial.
			want := make([]byte, 8*remoteExtentBytes+100)
			for _, data := range []struct {
				offset int
				value  string
			}{{0, "the first page"}, {3*remoteExtentBytes + 4090, "across two pages"}, {len(want) - 100, strings.Repeat("e", 100)}} {
				copy(want[data.offset:], data.value)
				write(t, source, MainBranch, ino, data.value, int64(data.offset))
			}
			if err := source.Fork(MainBranch, "sealed"); err != nil {
				t.Fatal(err)
			}
			descriptor, err := source.DescribeRemoteSnapshot("sealed")
			if err != nil {
				t.Fatal(err)
			}
			targetManager := openTestManager(t)
			target, err := targetManager.ImportPrivateRemoteDescriptor(filepath.Join(targetManager.root, "target"), "target", descriptor, "imported")
			if err != nil {
				t.Fatal(err)
			}
			defer target.Close()
			server, client := net.Pipe()
			var token RemoteToken
			copy(token[:], []byte("sparse-file-tokn"))
			key := RemoteSourceKey(sha256.Sum256([]byte("rootfs-upper")))
			serverErr := make(chan error, 1)
			go func() {
				serverErr <- ServeRemoteObjects(server, token, []RemoteObjectSource{{Key: key, Repository: source, Branch: "sealed"}})
			}()
			counted := &countingConn{Conn: client}
			if err := target.AttachRemoteObjectSource(counted, token, key, "imported"); err != nil {
				t.Fatal(err)
			}
			if got := readAll(t, target, "imported", ino); got != string(want) {
				t.Fatalf("the file read %d bytes, not the %d it has, or other bytes", len(got), len(want))
			}
			read := counted.read.Load()
			if zeroRanges && read > 3*remoteExtentBytes+64<<10 {
				t.Errorf("the client read %d bytes for 3 ranges of data", read)
			}
			if !zeroRanges && read < int64(len(want)) {
				t.Errorf("the client read %d bytes of a source of an earlier release, for a file of %d", read, len(want))
			}
			finishTestRemote(t, target, serverErr)
		})
	}
}

// A repository's source tells a range in a hole of a file without reading
// it, and reads one with data.
func TestRepositoryReaderTellsHolesUnread(t *testing.T) {
	source, err := openTestManager(t).Create("source")
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	ino, err := source.CreateRegular(MainBranch, RootInode, "sparse", 0644, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	write(t, source, MainBranch, ino, "data", 3*remoteExtentBytes)
	if err := source.Fork(MainBranch, "sealed"); err != nil {
		t.Fatal(err)
	}
	objects, err := source.BranchObjects("sealed")
	if err != nil {
		t.Fatal(err)
	}
	var object string
	for name, size := range objects {
		if size == 3*remoteExtentBytes+4 {
			object = name
		}
	}
	file, err := source.openObject(object, os.O_RDONLY)
	if err != nil {
		t.Fatal(err)
	}
	data, err := unix.Seek(int(file.Fd()), 0, unix.SEEK_DATA)
	file.Close()
	if err != nil || data == 0 {
		t.Skipf("the host tells no hole of the file (%d, %v)", data, err)
	}
	reader := repositoryObjectReader{repository: source}
	buffer := bytes.Repeat([]byte{0xff}, remoteExtentBytes)
	if n, zeros, err := reader.readObjectRangeOrZeros(object, buffer, remoteExtentBytes); err != nil || n != len(buffer) || !zeros {
		t.Fatalf("a range of the hole: %d, zeros %t, %v", n, zeros, err)
	}
	if !bytes.Equal(buffer, bytes.Repeat([]byte{0xff}, remoteExtentBytes)) {
		t.Error("the range of the hole was read")
	}
	if n, zeros, err := reader.readObjectRangeOrZeros(object, buffer[:4], 3*remoteExtentBytes); err != nil || n != 4 || zeros || string(buffer[:4]) != "data" {
		t.Fatalf("the range of data: %q, zeros %t, %v", buffer[:n], zeros, err)
	}
}

// A repository holds a remote fork's import, whose provider serves it only
// while the fork's transaction lasts, until a drain replaces its source; the
// source of an image of the shared store, which serves it for good, it does
// not hold so.
func TestRepositoryHoldsTransactionSourcesUntilDrained(t *testing.T) {
	for _, shared := range []bool{false, true} {
		sourceManager := openTestManager(t)
		source, err := sourceManager.Create("source")
		if err != nil {
			t.Fatal(err)
		}
		defer source.Close()
		ino, err := source.CreateRegular(MainBranch, RootInode, "file", 0644, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := source.WriteAt(MainBranch, ino, bytes.Repeat([]byte("not read yet"), 4096), 0); err != nil {
			t.Fatal(err)
		}
		if err := source.Fork(MainBranch, "sealed"); err != nil {
			t.Fatal(err)
		}
		descriptor, err := source.DescribeRemoteSnapshot("sealed")
		if err != nil {
			t.Fatal(err)
		}
		descriptor.Shared = shared
		targetManager := openTestManager(t)
		target, err := targetManager.ImportPrivateRemoteDescriptor(filepath.Join(targetManager.root, "target"), "target", descriptor, "imported")
		if err != nil {
			t.Fatal(err)
		}
		defer target.Close()
		if target.HoldsTransactionSources() {
			t.Fatalf("shared=%t: a repository with no source attached holds one", shared)
		}
		serverErr := attachTestRemote(t, source, target, "sealed", "imported", nil)
		if got := target.HoldsTransactionSources(); got != !shared {
			t.Fatalf("shared=%t: attached, HoldsTransactionSources() = %t, want %t", shared, got, !shared)
		}
		finishTestRemote(t, target, serverErr)
		if target.HoldsTransactionSources() {
			t.Fatalf("shared=%t: drained, the repository still holds a transaction source", shared)
		}
	}
}

// A source attached for a restore that then fails is undone: the catalog it
// took over from the source attached before it, of the same import, goes
// back to that source, which serves the import's files once the failed
// restore's connection is gone, and the repository holds the undone source
// no longer.
func TestUndoneRemoteSourceGivesBackWhatItTookOver(t *testing.T) {
	sourceManager := openTestManager(t)
	source, err := sourceManager.Create("source")
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	ino, err := source.CreateRegular(MainBranch, RootInode, "file", 0644, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	payload := bytes.Repeat([]byte("served by the first source\n"), 4096)
	if n, _, err := source.WriteAt(MainBranch, ino, payload, 0); err != nil || n != len(payload) {
		t.Fatalf("WriteAt: %d, %v", n, err)
	}
	if err := source.Fork(MainBranch, "sealed"); err != nil {
		t.Fatal(err)
	}
	descriptor, err := source.DescribeRemoteSnapshot("sealed")
	if err != nil {
		t.Fatal(err)
	}
	targetManager := openTestManager(t)
	target, err := targetManager.ImportPrivateRemoteDescriptor(filepath.Join(targetManager.root, "target"), "target", descriptor, "imported")
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	firstServer := attachTestRemote(t, source, target, "sealed", "imported", nil)

	server, client := net.Pipe()
	var token RemoteToken
	copy(token[:], []byte("graph-only-token"))
	undo, err := target.AttachRemoteObjectSourceUndoable(client, token, RemoteSourceKey(sha256.Sum256([]byte("rootfs-upper"))), "imported")
	if err != nil {
		t.Fatal(err)
	}
	server.Close()
	undo()
	if got := readAll(t, target, "imported", ino); got != string(payload) {
		t.Fatalf("read %d bytes through the first source, want %d", len(got), len(payload))
	}
	finishTestRemote(t, target, firstServer)
	if target.HoldsTransactionSources() {
		t.Fatal("the drained repository still holds a transaction source")
	}
}

func TestSyncDataMaterializesRemoteWholeFile(t *testing.T) {
	sourceManager := openTestManager(t)
	source, err := sourceManager.Create("source")
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	ino, err := source.CreateRegular(MainBranch, RootInode, "database-wal", 0600, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	payload := bytes.Repeat([]byte("sqlite-wal"), 8192)
	if n, _, err := source.WriteAt(MainBranch, ino, payload, 0); err != nil || n != len(payload) {
		t.Fatalf("WriteAt: %d, %v", n, err)
	}
	if err := source.Fork(MainBranch, "sealed"); err != nil {
		t.Fatal(err)
	}
	descriptor, err := source.DescribeRemoteSnapshot("sealed")
	if err != nil {
		t.Fatal(err)
	}
	targetManager := openTestManager(t)
	target, err := targetManager.ImportPrivateRemoteDescriptor(filepath.Join(targetManager.root, "target"), "target", descriptor, "imported")
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	serverErr := attachTestRemote(t, source, target, "sealed", "imported", nil)

	// No read, write, or mmap fault precedes this synchronization. This models
	// SQLite recovery immediately fsyncing an inherited WAL after migration.
	if err := target.SyncData("imported", ino); err != nil {
		t.Fatalf("SyncData on untouched remote file: %v", err)
	}
	got := make([]byte, len(payload))
	if n, err := target.ReadAt("imported", ino, got, 0); err != nil || n != len(got) {
		t.Fatalf("ReadAt after SyncData: %d, %v", n, err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatal("SyncData installed incorrect remote contents")
	}
	finishTestRemote(t, target, serverErr)
}

func TestMaterializationHookMayEnterRepositoryMutation(t *testing.T) {
	sourceManager := openTestManager(t)
	source, err := sourceManager.Create("source")
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	ino, err := source.CreateRegular(MainBranch, RootInode, "artifact", 0644, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := source.WriteAt(MainBranch, ino, []byte("remote data"), 0); err != nil {
		t.Fatal(err)
	}
	if err := source.Fork(MainBranch, "sealed"); err != nil {
		t.Fatal(err)
	}
	descriptor, err := source.DescribeRemoteSnapshot("sealed")
	if err != nil {
		t.Fatal(err)
	}
	targetManager := openTestManager(t)
	target, err := targetManager.ImportPrivateRemoteDescriptor(filepath.Join(targetManager.root, "target"), "target", descriptor, "imported")
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	serverErr := attachTestRemote(t, source, target, "sealed", "imported", nil)
	unregister := target.RegisterMaterializationHook(func(string) {
		// Runtime hooks acquire their own file locks before repository mutation.
		// Entering withLock here is a compact regression model for that ordering.
		if err := target.withLock(func() error { return nil }); err != nil {
			t.Errorf("hook repository mutation: %v", err)
		}
	})
	defer unregister()
	done := make(chan error, 1)
	go func() { done <- target.MaterializeRemoteObjects() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("remote materialization deadlocked with its runtime invalidation hook")
	}
	select {
	case err := <-serverErr:
		if err != nil && !errors.Is(err, io.EOF) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("source stream remained open after target materialization")
	}
}

func TestRemoteRestorePinDefersRepositoryMaterialization(t *testing.T) {
	sourceManager := openTestManager(t)
	source, err := sourceManager.Create("source")
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	ino, err := source.CreateRegular(MainBranch, RootInode, "artifact", 0644, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := source.WriteAt(MainBranch, ino, []byte("remote data"), 0); err != nil {
		t.Fatal(err)
	}
	if err := source.Fork(MainBranch, "sealed"); err != nil {
		t.Fatal(err)
	}
	descriptor, err := source.DescribeRemoteSnapshot("sealed")
	if err != nil {
		t.Fatal(err)
	}
	targetManager := openTestManager(t)
	target, err := targetManager.ImportPrivateRemoteDescriptor(filepath.Join(targetManager.root, "target"), "target", descriptor, "imported")
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	release := target.PinRemoteRestore()
	serverErr := attachTestRemote(t, source, target, "sealed", "imported", nil)
	done := make(chan error, 1)
	go func() { done <- target.MaterializeRemoteObjects() }()
	select {
	case err := <-done:
		t.Fatalf("materialization passed an active restore pin: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	// Lazy catalog expansion must remain available for the whole restore, not
	// merely for the AttachRemoteObjectSource call.
	if _, err := target.Lookup("imported", RootInode, "artifact"); err != nil {
		t.Fatalf("lookup while restore is pinned: %v", err)
	}
	release()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("materialization remained blocked after restore pin release")
	}
	select {
	case err := <-serverErr:
		if err != nil && !errors.Is(err, io.EOF) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("source stream remained open after materialization")
	}
}

func TestMaterializeRemoteObjectsRacesLazyCatalogExpansion(t *testing.T) {
	const files = 128
	sourceManager := openTestManager(t)
	source, err := sourceManager.Create("source")
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	for i := 0; i < files; i++ {
		name := fmt.Sprintf("artifact-%03d", i)
		ino, err := source.CreateRegular(MainBranch, RootInode, name, 0644, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := source.WriteAt(MainBranch, ino, []byte(name), 0); err != nil {
			t.Fatal(err)
		}
	}
	if err := source.Fork(MainBranch, "sealed"); err != nil {
		t.Fatal(err)
	}
	descriptor, err := source.DescribeRemoteSnapshot("sealed")
	if err != nil {
		t.Fatal(err)
	}
	targetManager := openTestManager(t)
	target, err := targetManager.ImportPrivateRemoteDescriptor(filepath.Join(targetManager.root, "target"), "target", descriptor, "imported")
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	serverErr := attachTestRemote(t, source, target, "sealed", "imported", nil)

	start := make(chan struct{})
	errs := make(chan error, files+1)
	var wg sync.WaitGroup
	for i := 0; i < files; i++ {
		name := fmt.Sprintf("artifact-%03d", i)
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, err := target.Lookup("imported", RootInode, name)
			if err != nil {
				errs <- fmt.Errorf("lookup %s: %w", name, err)
			}
		}()
	}
	materialized := make(chan error, 1)
	go func() {
		<-start
		materialized <- target.MaterializeRemoteObjects()
	}()
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if err := <-materialized; err != nil {
		t.Fatal(err)
	}
	for i := 0; i < files; i++ {
		name := fmt.Sprintf("artifact-%03d", i)
		ino, err := target.Lookup("imported", RootInode, name)
		if err != nil {
			t.Fatal(err)
		}
		got := make([]byte, len(name))
		if n, err := target.ReadAt("imported", ino, got, 0); err != nil || n != len(got) || string(got) != name {
			t.Fatalf("ReadAt(%s)=(%q, %d, %v)", name, got, n, err)
		}
	}
	select {
	case err := <-serverErr:
		if err != nil && !errors.Is(err, io.EOF) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("source stream remained open after racing materialization")
	}
}

func TestRemoteMarkerRetirementSerializesWithMetadataSync(t *testing.T) {
	sourceManager := openTestManager(t)
	source, err := sourceManager.Create("source")
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	ino, err := source.CreateRegular(MainBranch, RootInode, "database-wal", 0600, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := source.WriteAt(MainBranch, ino, []byte("wal contents"), 0); err != nil {
		t.Fatal(err)
	}
	if err := source.Fork(MainBranch, "sealed"); err != nil {
		t.Fatal(err)
	}
	descriptor, err := source.DescribeRemoteSnapshot("sealed")
	if err != nil {
		t.Fatal(err)
	}
	targetManager := openTestManager(t)
	target, err := targetManager.ImportPrivateRemoteDescriptor(filepath.Join(targetManager.root, "target"), "target", descriptor, "imported")
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	serverErr := attachTestRemote(t, source, target, "sealed", "imported", nil)

	meta, err := target.Inode("imported", ino)
	if err != nil {
		t.Fatal(err)
	}
	target.remoteMu.Lock()
	remote := target.remoteByObject[meta.Object]
	target.remoteMu.Unlock()
	if remote == nil {
		t.Fatal("imported object has no remote provider")
	}

	locked := make(chan struct{})
	release := make(chan struct{})
	lockDone := make(chan struct{})
	go func() {
		target.remoteMarkerSyncMu.Lock()
		close(locked)
		<-release
		target.remoteMarkerSyncMu.Unlock()
		close(lockDone)
	}()
	<-locked

	materialized := make(chan error, 1)
	go func() { materialized <- remote.ensure(meta.Object, meta.Size, 0, meta.Size) }()
	select {
	case err := <-materialized:
		t.Fatalf("materialization retired its dirty marker outside the repository mutation fence: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	<-lockDone
	select {
	case err := <-materialized:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("materialization did not resume after the metadata fence")
	}
	if err := target.SyncMetadata(); err != nil {
		t.Fatalf("SyncMetadata after marker retirement: %v", err)
	}
	finishTestRemote(t, target, serverErr)
}

func TestRemoteMarkerRetirementDoesNotWaitForRepositoryMutation(t *testing.T) {
	sourceManager := openTestManager(t)
	source, err := sourceManager.Create("source")
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	ino, err := source.CreateRegular(MainBranch, RootInode, "artifact", 0600, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := source.WriteAt(MainBranch, ino, []byte("contents"), 0); err != nil {
		t.Fatal(err)
	}
	if err := source.Fork(MainBranch, "sealed"); err != nil {
		t.Fatal(err)
	}
	descriptor, err := source.DescribeRemoteSnapshot("sealed")
	if err != nil {
		t.Fatal(err)
	}
	targetManager := openTestManager(t)
	target, err := targetManager.ImportPrivateRemoteDescriptor(filepath.Join(targetManager.root, "target"), "target", descriptor, "imported")
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	serverErr := attachTestRemote(t, source, target, "sealed", "imported", nil)

	// Runtime filesystem operations may retain file or mapping locks while a
	// different goroutine owns operationMu. Completing a remote read must not
	// join that lock cycle merely to retire its pending marker.
	target.operationMu.Lock()
	readDone := make(chan error, 1)
	go func() { readDone <- target.EnsureDataRange("imported", ino, 0, 1) }()
	select {
	case err := <-readDone:
		if err != nil {
			target.operationMu.Unlock()
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		target.operationMu.Unlock()
		t.Fatal("remote marker retirement waited for the repository mutation lock")
	}
	target.operationMu.Unlock()
	finishTestRemote(t, target, serverErr)
}

func TestRemoteFetchDoesNotHoldBranchViewLock(t *testing.T) {
	sourceManager := openTestManager(t)
	source, err := sourceManager.Create("source")
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	ino, err := source.CreateRegular(MainBranch, RootInode, "artifact", 0644, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := source.WriteAt(MainBranch, ino, []byte("remote data"), 0); err != nil {
		t.Fatal(err)
	}
	if err := source.Fork(MainBranch, "sealed"); err != nil {
		t.Fatal(err)
	}
	descriptor, err := source.DescribeRemoteSnapshot("sealed")
	if err != nil {
		t.Fatal(err)
	}
	targetManager := openTestManager(t)
	target, err := targetManager.ImportPrivateRemoteDescriptor(filepath.Join(targetManager.root, "target"), "target", descriptor, "imported")
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	serverErr := attachTestRemote(t, source, target, "sealed", "imported", nil)
	imported, err := target.Inode("imported", ino)
	if err != nil {
		t.Fatal(err)
	}

	// Hold the provider lock so EnsureDataRange reaches the bulk-transfer
	// boundary but cannot complete. Repository mutation must remain possible in
	// this state; runtime invalidation hooks may need exactly that ordering.
	target.remoteMu.Lock()
	remote := target.remoteByObject[imported.Object]
	if remote == nil {
		target.remoteMu.Unlock()
		t.Fatal("imported object has no remote provider")
	}
	remote.mu.Lock()
	target.remoteMu.Unlock()

	readDone := make(chan error, 1)
	go func() { readDone <- target.EnsureDataRange("imported", ino, 0, 1) }()
	// Give the reader several scheduling turns to reach remote.mu. The assertion
	// below is bounded and cleanup always releases the artificial barrier.
	for i := 0; i < 20; i++ {
		runtime.Gosched()
		time.Sleep(time.Millisecond)
	}
	mutationDone := make(chan error, 1)
	go func() { mutationDone <- target.withLock(func() error { return nil }) }()
	select {
	case err := <-mutationDone:
		if err != nil {
			remote.mu.Unlock()
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		remote.mu.Unlock()
		<-readDone
		t.Fatal("remote fetch retained the branch view lock while waiting for its provider")
	}
	remote.mu.Unlock()
	if err := <-readDone; err != nil {
		t.Fatal(err)
	}
	finishTestRemote(t, target, serverErr)
}

func TestRemoteDescriptorReadsCatalogAndFilesFromSharedPacks(t *testing.T) {
	sourceManager := openTestManager(t)
	source, err := sourceManager.Create("source")
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	ino, err := source.CreateRegular(MainBranch, RootInode, "artifact", 0644, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	payload := bytes.Repeat([]byte("shared graph range\n"), 140000)
	if n, _, err := source.WriteAt(MainBranch, ino, payload, 0); err != nil || n != len(payload) {
		t.Fatalf("WriteAt: %d, %v", n, err)
	}
	if err := source.Fork(MainBranch, "sealed"); err != nil {
		t.Fatal(err)
	}
	descriptor, err := source.DescribeRemoteSnapshot("sealed")
	if err != nil {
		t.Fatal(err)
	}
	shared, err := ttcsnapshot.OpenSharedPackStore(filepath.Join(t.TempDir(), "shared"))
	if err != nil {
		t.Fatal(err)
	}
	for _, snapshot := range source.graph.Inspect().Snapshots {
		if snapshot.State != ttcsnapshot.SnapshotWorking {
			if err := shared.Publish(context.Background(), source.graph, snapshot.ID, source.data); err != nil {
				t.Fatal(err)
			}
		}
	}
	targetManager := openTestManager(t)
	target, err := targetManager.ImportPrivateRemoteDescriptor(filepath.Join(targetManager.root, "target"), "target", descriptor, "imported")
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	catalog := testSharedCatalog{store: shared}
	serverErr := attachTestRemote(t, source, target, "sealed", "imported", catalog)
	if got := readAll(t, target, "imported", ino); !bytes.Equal([]byte(got), payload) {
		t.Fatal("shared graph pack returned different contents")
	}
	finishTestRemote(t, target, serverErr)
}

// A lazily imported branch reads and becomes independent of a source the
// process reads itself, as it does of one served over a stream.
func TestLocalObjectSourceServesSharedPacks(t *testing.T) {
	sourceManager := openTestManager(t)
	source, err := sourceManager.Create("source-local")
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	ino, err := source.CreateRegular(MainBranch, RootInode, "artifact", 0644, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	payload := bytes.Repeat([]byte("read in process\n"), 90000)
	if n, _, err := source.WriteAt(MainBranch, ino, payload, 0); err != nil || n != len(payload) {
		t.Fatalf("WriteAt: %d, %v", n, err)
	}
	if err := source.Fork(MainBranch, "sealed"); err != nil {
		t.Fatal(err)
	}
	descriptor, err := source.DescribeRemoteSnapshot("sealed")
	if err != nil {
		t.Fatal(err)
	}
	shared, err := ttcsnapshot.OpenSharedPackStore(filepath.Join(t.TempDir(), "shared"))
	if err != nil {
		t.Fatal(err)
	}
	for _, snapshot := range source.graph.Inspect().Snapshots {
		if snapshot.State != ttcsnapshot.SnapshotWorking {
			if err := shared.Publish(context.Background(), source.graph, snapshot.ID, source.data); err != nil {
				t.Fatal(err)
			}
		}
	}
	targetManager := openTestManager(t)
	target, err := targetManager.ImportPrivateRemoteDescriptorWithOrigins(filepath.Join(targetManager.root, "target-local"), "target-local", descriptor, "imported", 100, 101)
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	catalog := testSharedCatalog{store: shared}
	key := RemoteSourceKey(sha256.Sum256([]byte("rootfs-upper")))
	if err := target.AttachLocalObjectSource(RemoteObjectSource{Key: key, Reader: catalog, Catalog: catalog}, "imported"); err != nil {
		t.Fatal(err)
	}
	if got := readAll(t, target, "imported", ino); !bytes.Equal([]byte(got), payload) {
		t.Fatal("the local source returned different contents")
	}
	if err := target.MaterializeRemoteObjects(); err != nil {
		t.Fatal(err)
	}
	if pending, err := target.BranchRemoteSourceObjects("imported"); err != nil || len(pending) != 0 {
		t.Fatalf("objects left pending: %v, %v", pending, err)
	}
	target.remoteMu.Lock()
	attached := len(target.remotes)
	target.remoteMu.Unlock()
	if attached != 0 {
		t.Fatalf("%d sources still attached after materialization", attached)
	}
	if got := readAll(t, target, "imported", ino); !bytes.Equal([]byte(got), payload) {
		t.Fatal("the materialized file differs")
	}
}

func TestPrepareBranchPublicationSealsLazyCatalog(t *testing.T) {
	sourceManager := openTestManager(t)
	source, err := sourceManager.Create("source")
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	ino, err := source.CreateRegular(MainBranch, RootInode, "artifact", 0644, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := source.WriteAt(MainBranch, ino, []byte("published through lazy catalog"), 0); err != nil {
		t.Fatal(err)
	}
	if err := source.Fork(MainBranch, "sealed"); err != nil {
		t.Fatal(err)
	}
	descriptor, err := source.DescribeRemoteSnapshot("sealed")
	if err != nil {
		t.Fatal(err)
	}
	shared, err := ttcsnapshot.OpenSharedPackStore(filepath.Join(t.TempDir(), "shared"))
	if err != nil {
		t.Fatal(err)
	}
	for _, snapshot := range source.graph.Inspect().Snapshots {
		if snapshot.State != ttcsnapshot.SnapshotWorking {
			if err := shared.Publish(context.Background(), source.graph, snapshot.ID, source.data); err != nil {
				t.Fatal(err)
			}
		}
	}
	targetManager := openTestManager(t)
	target, err := targetManager.ImportPrivateRemoteDescriptorWithOrigins(filepath.Join(targetManager.root, "target"), "target", descriptor, "imported", 100, 101)
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	catalog := testSharedCatalog{store: shared}
	serverErr := attachTestRemote(t, source, target, "sealed", "imported", catalog)
	if _, err := target.Lookup("imported", RootInode, "artifact"); err != nil {
		t.Fatal(err)
	}
	if err := target.Unlink("imported", RootInode, "artifact"); err != nil {
		t.Fatal(err)
	}
	if _, err := target.CreateRegular("imported", RootInode, "target-local", 0644, 0, 0); err != nil {
		t.Fatal(err)
	}
	changes, err := target.BranchDiff("imported")
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 2 || changes[0].Path != "/artifact" || changes[0].Kind != "delete" || changes[1].Path != "/target-local" || changes[1].Kind != "add" {
		t.Fatalf("changes before publication=%+v, want inherited deletion and local addition", changes)
	}
	imported, err := target.Branch("imported")
	if err != nil {
		t.Fatal(err)
	}
	if err := target.withLock(func() error {
		return target.graph.Seal(ttcsnapshot.SnapshotID(imported.WorkingSnapshot), ttcsnapshot.SnapshotSealedVolatile)
	}); err != nil {
		t.Fatal(err)
	}
	origins, err := target.PrepareBranchPublication("imported")
	if err != nil {
		t.Fatal(err)
	}
	for _, branchID := range []string{"imported"} {
		branch, err := target.Branch(branchID)
		if err != nil {
			t.Fatal(err)
		}
		if branch.RemoteCatalog != "" || branch.RemoteCatalogSnapshot != 0 || branch.RemoteLogicalBytes != 0 {
			t.Fatalf("branch %s retained remote catalog state: %+v", branchID, branch)
		}
	}
	if want := []ttcsnapshot.SnapshotID{101, 100}; !slices.Equal(origins, want) {
		t.Fatalf("publication origins=%v, want %v", origins, want)
	}
	for _, origin := range origins {
		record, ok := target.graph.Snapshot(origin)
		if !ok || record.State != ttcsnapshot.SnapshotSealedVolatile {
			t.Fatalf("origin %d=(%+v,%t), want sealed-volatile", origin, record, ok)
		}
	}
	if err := <-serverErr; err != nil && !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
	changes, err = target.BranchDiff("imported")
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 2 || changes[0].Path != "/artifact" || changes[0].Kind != "delete" || changes[1].Path != "/target-local" || changes[1].Kind != "add" {
		t.Fatalf("changes=%+v, want inherited deletion and local addition after provider detach", changes)
	}
}

// A branch that expands an image of the shared store is published by
// reference: its catalog stays lazy and unpublished, what it never read is not
// fetched, and what it reaches of the catalog unchanged, the publication names
// by the image's own identities. A fork of the branch inherits the catalog
// until its own publication.
func TestPrepareBranchPublicationRefersToSharedImage(t *testing.T) {
	sourceManager := openTestManager(t)
	source, err := sourceManager.Create("source")
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	ino, err := source.CreateRegular(MainBranch, RootInode, "artifact", 0644, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := source.WriteAt(MainBranch, ino, bytes.Repeat([]byte("never read"), 4096), 0); err != nil {
		t.Fatal(err)
	}
	if err := source.Fork(MainBranch, "sealed"); err != nil {
		t.Fatal(err)
	}
	descriptor, err := source.DescribeRemoteSnapshot("sealed")
	if err != nil {
		t.Fatal(err)
	}
	descriptor.Shared = true
	shared, err := ttcsnapshot.OpenSharedPackStore(filepath.Join(t.TempDir(), "shared"))
	if err != nil {
		t.Fatal(err)
	}
	sourceOrigins := make(map[ttcsnapshot.SnapshotID]bool)
	for _, snapshot := range source.graph.Inspect().Snapshots {
		if snapshot.State != ttcsnapshot.SnapshotWorking {
			if err := shared.Publish(context.Background(), source.graph, snapshot.ID, source.data); err != nil {
				t.Fatal(err)
			}
			sourceOrigins[snapshot.ID] = true
		}
	}
	targetManager := openTestManager(t)
	target, err := targetManager.ImportPrivateRemoteDescriptorWithOrigins(filepath.Join(targetManager.root, "target"), "target", descriptor, "imported", 100, 101)
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	serverErr := attachTestRemote(t, source, target, "sealed", "imported", testSharedCatalog{store: shared})
	artifactIno, err := target.Lookup("imported", RootInode, "artifact")
	if err != nil {
		t.Fatal(err)
	}
	artifact, err := target.Inode("imported", artifactIno)
	if err != nil {
		t.Fatal(err)
	}
	fork, err := target.BeginForkWithOrigins("imported", "child", 102, 103)
	if err != nil {
		t.Fatal(err)
	}
	if err := fork.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := target.CreateRegular("imported", RootInode, "target-local", 0644, 0, 0); err != nil {
		t.Fatal(err)
	}
	imported, err := target.Branch("imported")
	if err != nil {
		t.Fatal(err)
	}
	if !imported.RemoteShared || imported.RemoteInherited {
		t.Fatalf("imported branch %+v, want its shared catalog its own", imported)
	}
	if child, err := target.Branch("child"); err != nil || !child.RemoteShared || !child.RemoteInherited {
		t.Fatalf("child branch %+v (%v), want the shared catalog inherited", child, err)
	}
	if err := target.withLock(func() error {
		return target.graph.Seal(ttcsnapshot.SnapshotID(imported.WorkingSnapshot), ttcsnapshot.SnapshotSealedVolatile)
	}); err != nil {
		t.Fatal(err)
	}
	published, err := target.DescribePublishedSnapshot("imported")
	if err != nil {
		t.Fatal(err)
	}
	origins, err := target.PrepareBranchPublication("imported")
	if err != nil {
		t.Fatal(err)
	}
	if want := []ttcsnapshot.SnapshotID{ttcsnapshot.SnapshotID(imported.WorkingSnapshot)}; !slices.Equal(origins, want) {
		t.Fatalf("publication origins %v, want only the branch's own %v", origins, want)
	}
	if record, ok := target.graph.Snapshot(101); !ok || record.State != ttcsnapshot.SnapshotWorking {
		t.Fatalf("catalog origin %+v (%t), want it working", record, ok)
	}
	if kept, err := target.Branch("imported"); err != nil || kept.RemoteCatalog != imported.RemoteCatalog {
		t.Fatalf("branch after preparation %+v (%v), want its catalog kept", kept, err)
	}
	if pending, err := target.remoteObjectPending(artifact.Object); err == nil && !pending {
		if file, err := target.data.Open(mustParseObjectID(t, artifact.Object), artifact.Size); err == nil {
			file.Close()
			t.Fatal("the unread file was fetched for the publication")
		}
	}
	for _, origin := range origins {
		if err := target.PublishOriginHandoffByReference(context.Background(), shared, origin); err != nil {
			t.Fatal(err)
		}
	}
	manifest, err := shared.Manifest(origins[0])
	if err != nil {
		t.Fatal(err)
	}
	referred := false
	for _, packed := range manifest.Objects {
		for _, edge := range packed.Object.Children {
			if edge.Child.Snapshot == 101 {
				t.Fatalf("published object %s names catalog object %s", packed.Object.ID, edge.Child)
			}
			referred = referred || sourceOrigins[edge.Child.Snapshot]
		}
	}
	if !referred || published.Root.Snapshot != ttcsnapshot.SnapshotID(imported.WorkingSnapshot) {
		t.Fatalf("publication of root %s refers to the image: %t", published.Root, referred)
	}
	if err := target.MarkBranchPublished("child"); err != nil {
		t.Fatal(err)
	}
	if child, err := target.Branch("child"); err != nil || child.RemoteInherited {
		t.Fatalf("child branch after its publication %+v (%v)", child, err)
	}
	finishTestRemote(t, target, serverErr)
}

// A publication's capture of a branch took the branch's tree for its diff
// base, as a fork's child takes the fork point, and was published so: a
// stopped or dehydrated branch started or rehydrated on another node showed
// none of the changes it had made before. A capture keeps its source's base,
// or none, and the publication hands off the base's origins too: a fork that
// deleted what main had added before the fork reaches nothing of the origin
// that holds its base.
func TestPublishedCaptureKeepsItsSourcesDiffBase(t *testing.T) {
	sourceManager := openTestManager(t)
	source, err := sourceManager.CreateWithOrigin("source", 100)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	create := func(branch, name string) uint64 {
		t.Helper()
		ino, err := source.CreateRegular(branch, RootInode, name, 0644, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := source.WriteAt(branch, ino, []byte(name), 0); err != nil {
			t.Fatal(err)
		}
		return ino
	}
	create(MainBranch, "kept")
	if err := source.ForkWithOrigins(MainBranch, "earlier", 101, 102); err != nil {
		t.Fatal(err)
	}
	// Main's tree, the fork's base, is then of origin 101, which holds the
	// file the fork deletes, and nothing the fork keeps once the file is
	// reaped, as a stopped branch's are.
	inherited := create(MainBranch, "inherited")
	if err := source.ForkWithOrigins(MainBranch, "fork", 103, 104); err != nil {
		t.Fatal(err)
	}
	if err := source.Unlink("fork", RootInode, "inherited"); err != nil {
		t.Fatal(err)
	}
	if err := source.ReapOrphan("fork", inherited); err != nil {
		t.Fatal(err)
	}
	create("fork", "own")
	if err := source.GarbageCollect(); err != nil {
		t.Fatal(err)
	}
	shared, err := ttcsnapshot.OpenSharedPackStore(filepath.Join(t.TempDir(), "shared"))
	if err != nil {
		t.Fatal(err)
	}
	targetManager := openTestManager(t)
	kinds := func(changes []PathChange) []string {
		out := make([]string, 0, len(changes))
		for _, change := range changes {
			out = append(out, change.Kind+" "+change.Path)
		}
		slices.Sort(out)
		return out
	}
	origin := ttcsnapshot.SnapshotID(105)
	for _, branch := range []string{"fork", MainBranch} {
		changes, err := source.BranchDiff(branch)
		if err != nil {
			t.Fatal(err)
		}
		want := kinds(changes)
		if branch == "fork" && (!slices.Contains(want, "delete /inherited") || !slices.Contains(want, "add /own")) {
			t.Fatalf("diff of the fork %v, want the inherited file deleted and its own added", want)
		}
		// An aborted capture leaves nothing behind, with a base or none.
		capture := "capture-" + branch
		tx, err := source.BeginCaptureForkWithOrigins(branch, capture, origin, origin+1)
		if err != nil {
			t.Fatal(err)
		}
		if err := tx.Abort(); err != nil {
			t.Fatalf("aborting the capture of %s: %v", branch, err)
		}
		if tx, err = source.BeginCaptureForkWithOrigins(branch, capture, origin+2, origin+3); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		origin += 4
		if changes, err := source.BranchDiff(capture); err != nil || !slices.Equal(kinds(changes), want) {
			t.Fatalf("diff of the capture of %s %v (%v), want %v", branch, kinds(changes), err, want)
		}
		descriptor, err := source.DescribePublishedSnapshot(capture)
		if err != nil {
			t.Fatal(err)
		}
		if descriptor.BaseRoot.IsZero() != (branch == MainBranch) {
			t.Fatalf("published base of the capture of %s %s, want one only for the fork", branch, descriptor.BaseRoot)
		}
		origins, err := source.PrepareBranchPublication(capture)
		if err != nil {
			t.Fatal(err)
		}
		if branch == "fork" && !slices.Contains(origins, descriptor.BaseRoot.Snapshot) {
			t.Fatalf("publication origins %v omit %d, the base's", origins, descriptor.BaseRoot.Snapshot)
		}
		for _, published := range origins {
			if err := source.PublishOriginHandoffByReference(context.Background(), shared, published); err != nil {
				t.Fatal(err)
			}
			if _, err := source.FreezeOriginHandoff(published); err != nil {
				t.Fatal(err)
			}
			if err := source.CompleteOriginHandoff(published); err != nil {
				t.Fatal(err)
			}
		}
		descriptor.Shared = true
		name := "target-" + branch
		target, err := targetManager.ImportPrivateRemoteDescriptorWithOrigins(filepath.Join(targetManager.root, name), name, descriptor, "imported", 200, 201)
		if err != nil {
			t.Fatal(err)
		}
		defer target.Close()
		if err := target.AttachImmutableMetadataSource("imported", shared.Object); err != nil {
			t.Fatal(err)
		}
		if changes, err := target.BranchDiff("imported"); err != nil || !slices.Equal(kinds(changes), want) {
			t.Fatalf("diff of %s published and imported %v (%v), want %v", branch, kinds(changes), err, want)
		}
	}
}

func mustParseObjectID(t *testing.T, text string) ttcsnapshot.ObjectID {
	t.Helper()
	id, err := ttcsnapshot.ParseObjectID(text)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestPrepareRetirementPublicationSealsWorkingRemoteBranch(t *testing.T) {
	sourceManager := openTestManager(t)
	source, err := sourceManager.Create("source")
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	ino, err := source.CreateRegular(MainBranch, RootInode, "artifact", 0644, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	payload := bytes.Repeat([]byte("retirement materialization\n"), 10000)
	if written, _, err := source.WriteAt(MainBranch, ino, payload, 0); err != nil || written != len(payload) {
		t.Fatalf("WriteAt: %d, %v", written, err)
	}
	if err := source.Fork(MainBranch, "sealed"); err != nil {
		t.Fatal(err)
	}
	descriptor, err := source.DescribeRemoteSnapshot("sealed")
	if err != nil {
		t.Fatal(err)
	}

	targetManager := openTestManager(t)
	target, err := targetManager.ImportPrivateRemoteDescriptorWithOrigins(filepath.Join(targetManager.root, "target"), "target", descriptor, "imported", 100, 101)
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	serverErr := attachTestRemote(t, source, target, "sealed", "imported", nil)
	if _, err := target.CreateRegular("imported", RootInode, "target-local", 0644, 0, 0); err != nil {
		t.Fatal(err)
	}

	origins, err := target.PrepareRetirementPublication()
	if err != nil {
		t.Fatal(err)
	}
	if want := []ttcsnapshot.SnapshotID{101, 100}; !slices.Equal(origins, want) {
		t.Fatalf("retirement origins=%v, want %v", origins, want)
	}
	for _, origin := range origins {
		record, ok := target.graph.Snapshot(origin)
		if !ok || record.State != ttcsnapshot.SnapshotSealedVolatile {
			t.Fatalf("origin %d=(%+v,%t), want sealed-volatile", origin, record, ok)
		}
	}
	branch, err := target.Branch("imported")
	if err != nil {
		t.Fatal(err)
	}
	if branch.RemoteCatalog != "" || branch.RemoteCatalogSnapshot != 0 || branch.RemoteLogicalBytes != 0 {
		t.Fatalf("retired branch retained remote catalog state: %+v", branch)
	}
	if got := readAll(t, target, "imported", ino); !bytes.Equal([]byte(got), payload) {
		t.Fatal("retirement materialization changed file contents")
	}
	finishTestRemote(t, target, serverErr)
}

func TestIndependentRemoteImportsOfSameRootHaveDistinctCatalogs(t *testing.T) {
	sourceManager := openTestManager(t)
	source, err := sourceManager.Create("source")
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	ino, err := source.CreateRegular(MainBranch, RootInode, "artifact", 0644, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	payload := bytes.Repeat([]byte("independent imported catalog\n"), 10000)
	if n, _, err := source.WriteAt(MainBranch, ino, payload, 0); err != nil || n != len(payload) {
		t.Fatalf("WriteAt: %d, %v", n, err)
	}
	if err := source.Fork(MainBranch, "sealed"); err != nil {
		t.Fatal(err)
	}
	descriptor, err := source.DescribeRemoteSnapshot("sealed")
	if err != nil {
		t.Fatal(err)
	}

	targetManager := openTestManager(t)
	target, err := targetManager.ImportPrivateRemoteDescriptorWithOrigins(filepath.Join(targetManager.root, "target"), "target", descriptor, "first", 100, 101)
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	if err := target.ImportRemoteBranchDescriptorWithOrigins(descriptor, "second", 102, 103); err != nil {
		t.Fatal(err)
	}
	first, err := target.Branch("first")
	if err != nil {
		t.Fatal(err)
	}
	second, err := target.Branch("second")
	if err != nil {
		t.Fatal(err)
	}
	if first.RemoteCatalog == second.RemoteCatalog {
		t.Fatalf("independent imports share catalog %q", first.RemoteCatalog)
	}
	if first.RemoteCatalogSnapshot != 101 || second.RemoteCatalogSnapshot != 103 {
		t.Fatalf("catalog origins first=%d second=%d, want 101 and 103", first.RemoteCatalogSnapshot, second.RemoteCatalogSnapshot)
	}
	for _, origin := range []ttcsnapshot.SnapshotID{101, 103} {
		snapshot, ok := target.graph.Snapshot(origin)
		if !ok || snapshot.State != ttcsnapshot.SnapshotWorking {
			t.Fatalf("catalog origin %d=(%+v,%t), want working", origin, snapshot, ok)
		}
	}

	firstServer := attachTestRemote(t, source, target, "sealed", "first", nil)
	secondServer := attachTestRemote(t, source, target, "sealed", "second", nil)
	if got := readAll(t, target, "first", ino); !bytes.Equal([]byte(got), payload) {
		t.Fatal("first import returned different contents")
	}
	if got := readAll(t, target, "second", ino); !bytes.Equal([]byte(got), payload) {
		t.Fatal("second import returned different contents")
	}
	finishTestRemote(t, target, firstServer)
	finishTestRemote(t, target, secondServer)
}

func TestDeferredMetadataObservationDoesNotRequireBulkTransport(t *testing.T) {
	sourceManager := openTestManager(t)
	source, err := sourceManager.Create("source-observation")
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	ino, err := source.CreateRegular(MainBranch, RootInode, "artifact", 0644, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := source.WriteAt(MainBranch, ino, []byte("immutable payload"), 0); err != nil {
		t.Fatal(err)
	}
	if err := source.Fork(MainBranch, "sealed"); err != nil {
		t.Fatal(err)
	}
	descriptor, err := source.DescribeRemoteSnapshot("sealed")
	if err != nil {
		t.Fatal(err)
	}

	targetManager := openTestManager(t)
	target, err := targetManager.ImportPrivateRemoteDescriptorWithOrigins(filepath.Join(targetManager.root, "target-observation"), "target-observation", descriptor, "imported", 100, 101)
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	if err := target.AttachImmutableMetadataSource("imported", source.graph.ResolveObject); err != nil {
		t.Fatal(err)
	}
	usage, err := target.BranchSetUsage([]string{"imported"})
	if err != nil {
		t.Fatal(err)
	}
	if len(usage.Branches) != 1 || usage.Branches[0].Inodes != 2 || usage.Branches[0].TotalBytes != uint64(hostarch.PageSize) {
		t.Fatalf("usage=%+v, want two inodes and one page", usage)
	}
	branch, err := target.Branch("imported")
	if err != nil {
		t.Fatal(err)
	}
	root, err := ttcsnapshot.ParseObjectID(branch.Root)
	if err != nil {
		t.Fatal(err)
	}
	inodes, _, err := target.graph.FilesystemRecords(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, inode := range inodes {
		if inode.Type != "regular" {
			continue
		}
		if file, err := target.data.Open(inode.File, int64(inode.Size)); err == nil {
			file.Close()
			t.Fatalf("metadata observation materialized regular-file object %s", inode.File)
		} else if !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
	}
	if _, err := target.CreateRegular("imported", RootInode, "local", 0644, 0, 0); err != nil {
		t.Fatal(err)
	}
	changes, err := target.BranchDiff("imported")
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 1 || changes[0].Path != "/local" || changes[0].Kind != "add" {
		t.Fatalf("changes=%+v, want local addition", changes)
	}
}

// importCatalogOriginTestBranch imports a branch, "imported", lazily into a
// repository of targetManager at path, from an empty repository, with the
// branch's working origin 100 and catalog origin 101, and creates a file,
// "local", in it: the branch's tree is copied out of the catalog, of which
// it reaches nothing after. It imports the branch as a durable publication
// of a container's writable layer is, shared and with no diff base, which
// would reach the catalog.
func importCatalogOriginTestBranch(t *testing.T, targetManager *Manager, path string) (*Repository, *Repository) {
	t.Helper()
	source, err := openTestManager(t).Create("source-catalog-origin")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { source.Close() })
	if err := source.Fork(MainBranch, "sealed"); err != nil {
		t.Fatal(err)
	}
	descriptor, err := source.DescribeRemoteSnapshot("sealed")
	if err != nil {
		t.Fatal(err)
	}
	descriptor.BaseRoot = ttcsnapshot.ObjectID{}
	descriptor.Shared = true
	target, err := targetManager.ImportPrivateRemoteDescriptorWithOrigins(path, filepath.Base(path), descriptor, "imported", 100, 101)
	if err != nil {
		t.Fatal(err)
	}
	attachTestRemote(t, source, target, "sealed", "imported", nil)
	if _, err := target.CreateRegular("imported", RootInode, "local", 0644, 0, 0); err != nil {
		target.Close()
		t.Fatal(err)
	}
	return source, target
}

// A collection keeps the origin a branch expands its lazy catalog into while
// the branch names it, though the branch reaches nothing of the catalog any
// more and the origin owns no object: the next attachment of the catalog
// needs it. Collected, the restart of a cluster branch right after it exited
// failed for good, "deferred TTC catalog expansion origin N is not working".
func TestCollectionKeepsTheCatalogOriginABranchNames(t *testing.T) {
	targetManager := openTestManager(t)
	source, target := importCatalogOriginTestBranch(t, targetManager, filepath.Join(targetManager.root, "target-catalog-origin"))
	defer target.Close()
	collected, err := target.GarbageCollectIdle()
	if err != nil {
		t.Fatal(err)
	}
	if !collected {
		t.Fatal("the collection passed over the repository")
	}
	if snapshot, ok := target.graph.Snapshot(101); !ok || snapshot.State != ttcsnapshot.SnapshotWorking {
		t.Fatalf("catalog origin 101 after the collection: %+v, %v; want it working", snapshot, ok)
	}
	if err := target.AttachImmutableMetadataSource("imported", source.graph.ResolveObject); err != nil {
		t.Fatalf("attaching the catalog after the collection: %v", err)
	}
	if _, err := target.CreateRegular("imported", RootInode, "after", 0644, 0, 0); err != nil {
		t.Fatal(err)
	}
}

// An open retires the catalog of a branch whose catalog origin a collection
// that did not keep it removed: the branch reaches nothing of the catalog,
// and attaching it failed every start of the branch.
func TestOpenRetiresTheCatalogOfACollectedOrigin(t *testing.T) {
	targetManager := openTestManager(t)
	path := filepath.Join(targetManager.root, "target-collected-origin")
	source, target := importCatalogOriginTestBranch(t, targetManager, path)
	// The collection as it was: it kept only the branch's working origin.
	if err := target.withLock(func() error {
		if err := target.flushAllMetadataBatchesLocked(); err != nil {
			return err
		}
		for {
			collected, err := target.graph.Collect(1024)
			if err != nil {
				return err
			}
			if collected == 0 {
				break
			}
		}
		if _, err := target.graph.CollectEmptySnapshots([]ttcsnapshot.SnapshotID{100}); err != nil {
			return err
		}
		return target.graph.Sync()
	}); err != nil {
		target.Close()
		t.Fatal(err)
	}
	if _, ok := target.graph.Snapshot(101); ok {
		target.Close()
		t.Fatal("the collection kept catalog origin 101")
	}
	if err := target.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := targetManager.OpenPrivate(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	branch, err := reopened.Branch("imported")
	if err != nil {
		t.Fatal(err)
	}
	if branch.RemoteCatalog != "" || branch.RemoteCatalogSnapshot != 0 || branch.RemoteShared || branch.RemoteLogicalBytes != 0 {
		t.Fatalf("branch after the open: %+v, want its catalog retired", branch)
	}
	if err := reopened.AttachImmutableMetadataSource("imported", source.graph.ResolveObject); err != nil {
		t.Fatalf("attaching the branch's source after the open: %v", err)
	}
	if _, err := reopened.CreateRegular("imported", RootInode, "after", 0644, 0, 0); err != nil {
		t.Fatal(err)
	}
	changes, err := reopened.BranchDiff("imported")
	if err != nil {
		t.Fatal(err)
	}
	// With no diff base, the branch's whole tree is its change.
	var paths []string
	for _, change := range changes {
		if change.Kind != "add" {
			t.Fatalf("changes=%+v, want additions only", changes)
		}
		paths = append(paths, change.Path)
	}
	if !slices.Equal(paths, []string{"/", "/after", "/local"}) {
		t.Fatalf("changes=%+v, want the root, after and local", changes)
	}
}

// An export of a lazily imported branch, whose repository reads pending
// objects through a reader of its own, holds the files' bytes, read from
// their source, and installs none of them: the process that runs the branch
// fetches them itself.
func TestExportOfLazyImportReadsPendingObjectsThrough(t *testing.T) {
	sourceManager := openTestManager(t)
	source, err := sourceManager.Create("source-export")
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	ino, err := source.CreateRegular(MainBranch, RootInode, "artifact", 0644, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	payload := bytes.Repeat([]byte("exported without installing\n"), 3000)
	if _, _, err := source.WriteAt(MainBranch, ino, payload, 0); err != nil {
		t.Fatal(err)
	}
	if err := source.Fork(MainBranch, "sealed"); err != nil {
		t.Fatal(err)
	}
	descriptor, err := source.DescribeRemoteSnapshot("sealed")
	if err != nil {
		t.Fatal(err)
	}
	targetManager := openTestManager(t)
	target, err := targetManager.ImportPrivateRemoteDescriptorWithOrigins(filepath.Join(targetManager.root, "target-export"), "target-export", descriptor, "imported", 100, 101)
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	if err := target.AttachImmutableMetadataSource("imported", source.graph.ResolveObject); err != nil {
		t.Fatal(err)
	}
	target.ReadPendingObjectsFrom(repositoryObjectReader{repository: source})

	var layer bytes.Buffer
	if err := target.WriteLayerTar("imported", &layer); err != nil {
		t.Fatal(err)
	}
	found := false
	reader := tar.NewReader(&layer)
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if strings.TrimPrefix(header.Name, "./") != "artifact" {
			continue
		}
		content, err := io.ReadAll(reader)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(content, payload) {
			t.Fatalf("the layer's artifact has %d bytes, want the source's %d", len(content), len(payload))
		}
		found = true
	}
	if !found {
		t.Fatal("the layer has no artifact")
	}
	exported := filepath.Join(t.TempDir(), "snapshot")
	if _, err := target.ExportSnapshot("imported", exported); err != nil {
		t.Fatal(err)
	}
	branch, err := target.Branch("imported")
	if err != nil {
		t.Fatal(err)
	}
	root, err := ttcsnapshot.ParseObjectID(branch.Root)
	if err != nil {
		t.Fatal(err)
	}
	inodes, _, err := target.graph.FilesystemRecords(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, inode := range inodes {
		if inode.Type != "regular" {
			continue
		}
		content, err := os.ReadFile(filepath.Join(exported, "objects", inode.File.String()))
		if err != nil || !bytes.Equal(content, payload) {
			t.Fatalf("the snapshot's object %s: %d bytes, %v; want the source's %d", inode.File, len(content), err, len(payload))
		}
		if file, err := target.data.Open(inode.File, int64(inode.Size)); err == nil {
			file.Close()
			t.Fatalf("the export installed object %s", inode.File)
		} else if !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
	}
}

// An open of a deferred file that looked for its bytes before a fetch of them
// ended registers the file only after the fetch: it must not mark the file
// pending again, a marker no source would retire, nor fail once a drain has
// detached the source.
func TestDeferredFileRegisteredAfterItsFetch(t *testing.T) {
	sourceManager := openTestManager(t)
	source, err := sourceManager.Create("source-fetched")
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	ino, err := source.CreateRegular(MainBranch, RootInode, "artifact", 0644, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	payload := bytes.Repeat([]byte("fetched before its open registered it\n"), 1000)
	if n, _, err := source.WriteAt(MainBranch, ino, payload, 0); err != nil || n != len(payload) {
		t.Fatalf("WriteAt: %d, %v", n, err)
	}
	if err := source.Fork(MainBranch, "sealed"); err != nil {
		t.Fatal(err)
	}
	descriptor, err := source.DescribeRemoteSnapshot("sealed")
	if err != nil {
		t.Fatal(err)
	}
	targetManager := openTestManager(t)
	target, err := targetManager.ImportPrivateRemoteDescriptorWithOrigins(filepath.Join(targetManager.root, "target-fetched"), "target-fetched", descriptor, "imported", 100, 101)
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	serverErr := attachTestRemote(t, source, target, "sealed", "imported", nil)
	inode, err := target.Inode("imported", ino)
	if err != nil {
		t.Fatal(err)
	}
	id, err := ttcsnapshot.ParseObjectID(inode.Object)
	if err != nil {
		t.Fatal(err)
	}
	catalog, sourceID, deferred := target.graph.DeferredSource(id)
	if !deferred {
		t.Fatalf("imported file object %s is not deferred", id)
	}
	// A reader fetches the file while the source stays attached; then the
	// open that looked before registers it.
	if got := readAll(t, target, "imported", ino); !bytes.Equal([]byte(got), payload) {
		t.Fatal("the fetched file differs")
	}
	if err := target.registerDeferredFileObject(id, inode.Size, catalog, sourceID); err != nil {
		t.Fatal(err)
	}
	if pending, err := target.remoteObjectPending(inode.Object); err != nil || pending {
		t.Fatalf("a fetched file is pending again: %t, %v", pending, err)
	}
	// The drain detaches the source: the file stays readable, and an open
	// that looked before registers it without the source.
	finishTestRemote(t, target, serverErr)
	if err := target.registerDeferredFileObject(id, inode.Size, catalog, sourceID); err != nil {
		t.Fatalf("registering a file fetched before its source detached: %v", err)
	}
	if got := readAll(t, target, "imported", ino); !bytes.Equal([]byte(got), payload) {
		t.Fatal("the fetched file differs after its source detached")
	}
}

// An empty deferred file has no bytes to fetch: preparing it installs it at
// once, neither registered with its source nor marked pending.
func TestEmptyDeferredFileNeedsNoSource(t *testing.T) {
	sourceManager := openTestManager(t)
	source, err := sourceManager.Create("source-empty")
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	emptyIno, err := source.CreateRegular(MainBranch, RootInode, "empty", 0644, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	fullIno, err := source.CreateRegular(MainBranch, RootInode, "full", 0644, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	payload := []byte("fetched from its source\n")
	if n, _, err := source.WriteAt(MainBranch, fullIno, payload, 0); err != nil || n != len(payload) {
		t.Fatalf("WriteAt: %d, %v", n, err)
	}
	if err := source.Fork(MainBranch, "sealed"); err != nil {
		t.Fatal(err)
	}
	descriptor, err := source.DescribeRemoteSnapshot("sealed")
	if err != nil {
		t.Fatal(err)
	}
	targetManager := openTestManager(t)
	target, err := targetManager.ImportPrivateRemoteDescriptorWithOrigins(filepath.Join(targetManager.root, "target-empty"), "target-empty", descriptor, "imported", 100, 101)
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	serverErr := attachTestRemote(t, source, target, "sealed", "imported", nil)
	inode, err := target.Inode("imported", emptyIno)
	if err != nil {
		t.Fatal(err)
	}
	id, err := ttcsnapshot.ParseObjectID(inode.Object)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, deferred := target.graph.DeferredSource(id); !deferred {
		t.Fatalf("imported empty file object %s is not deferred", id)
	}
	if err := target.prepareDeferredInode(&inode); err != nil {
		t.Fatal(err)
	}
	target.remoteMu.Lock()
	registered := target.remoteByObject[inode.Object] != nil
	target.remoteMu.Unlock()
	if registered {
		t.Fatal("an empty file was registered with its source")
	}
	if pending, err := target.remoteObjectPending(inode.Object); err != nil || pending {
		t.Fatalf("an empty file is pending: %t, %v", pending, err)
	}
	if local, err := target.deferredObjectLocal(id, 0); err != nil || !local {
		t.Fatalf("an empty file is not local: %t, %v", local, err)
	}
	finishTestRemote(t, target, serverErr)
	if got := readAll(t, target, "imported", emptyIno); got != "" {
		t.Fatalf("empty file reads %q", got)
	}
	if got := readAll(t, target, "imported", fullIno); got != string(payload) {
		t.Fatalf("full file reads %q", got)
	}
	if pending, err := target.BranchRemoteSourceObjects("imported"); err != nil || len(pending) != 0 {
		t.Fatalf("objects left pending: %v, %v", pending, err)
	}
}

func TestResolveBranchesMetadata(t *testing.T) {
	manager := openTestManager(t)
	repo, err := manager.Create("resolve-many")
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	ino, err := repo.CreateRegular(MainBranch, RootInode, "file", 0644, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	branches := []string{MainBranch}
	for i := range 3 {
		branch := fmt.Sprintf("b%d", i)
		if err := repo.Fork(MainBranch, branch); err != nil {
			t.Fatal(err)
		}
		if _, _, err := repo.WriteAt(branch, ino, []byte(branch), 0); err != nil {
			t.Fatal(err)
		}
		branches = append(branches, branch)
	}
	if err := repo.ResolveBranchesMetadata(branches); err != nil {
		t.Fatalf("ResolveBranchesMetadata(%q): %v", branches, err)
	}
	// Again, as the next stats does, with a branch named twice.
	if err := repo.ResolveBranchesMetadata(append(branches, "b1")); err != nil {
		t.Fatalf("ResolveBranchesMetadata again: %v", err)
	}
	if err := repo.ResolveBranchesMetadata([]string{"b0", "missing"}); !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), `"missing"`) {
		t.Fatalf("ResolveBranchesMetadata of a missing branch: %v, want its error, naming it", err)
	}
	if err := repo.ResolveBranchMetadata("b2"); err != nil {
		t.Fatalf("ResolveBranchMetadata(b2): %v", err)
	}
}

func TestRemoteDescriptorPreservesDiffBase(t *testing.T) {
	sourceManager := openTestManager(t)
	source, err := sourceManager.Create("source-diff")
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	ino, err := source.CreateRegular(MainBranch, RootInode, "artifact", 0644, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := source.WriteAt(MainBranch, ino, []byte("base"), 0); err != nil {
		t.Fatal(err)
	}
	if err := source.Fork(MainBranch, "migrating"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := source.WriteAt("migrating", ino, []byte("changed"), 0); err != nil {
		t.Fatal(err)
	}
	migrating, err := source.Branch("migrating")
	if err != nil {
		t.Fatal(err)
	}
	if err := source.withLock(func() error {
		return source.graph.Seal(ttcsnapshot.SnapshotID(migrating.WorkingSnapshot), ttcsnapshot.SnapshotSealedVolatile)
	}); err != nil {
		t.Fatal(err)
	}
	descriptor, err := source.DescribeRemoteSnapshot("migrating")
	if err != nil {
		t.Fatal(err)
	}
	if descriptor.BaseRoot.IsZero() || descriptor.BaseRoot == descriptor.Root {
		t.Fatalf("descriptor roots current=%s base=%s", descriptor.Root, descriptor.BaseRoot)
	}
	targetManager := openTestManager(t)
	target, err := targetManager.ImportPrivateRemoteDescriptorWithOrigins(filepath.Join(targetManager.root, "target-diff"), "target-diff", descriptor, "imported", 100, 101)
	if err != nil {
		t.Fatal(err)
	}
	serverErr := attachTestRemote(t, source, target, "migrating", "imported", nil)
	if err := target.ResolveBranchMetadata("imported"); err != nil {
		t.Fatal(err)
	}
	branch, err := target.Branch("imported")
	if err != nil {
		t.Fatal(err)
	}
	// Model the manager-side observer: it can reopen persistent metadata, but
	// does not own the Sentry's process-local lazy-catalog resolver.
	target.graph.DetachDeferredResolver(branch.RemoteCatalog)
	changes, err := target.BranchDiff("imported")
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 1 || changes[0].Path != "/artifact" || changes[0].Kind != "modify" {
		t.Fatalf("changes=%+v, want migrated artifact modification", changes)
	}
	root, err := ttcsnapshot.ParseObjectID(branch.Root)
	if err != nil {
		t.Fatal(err)
	}
	inodes, _, err := target.graph.FilesystemRecords(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, inode := range inodes {
		if inode.Type != "regular" {
			continue
		}
		if file, err := target.data.Open(inode.File, int64(inode.Size)); err == nil {
			file.Close()
			t.Fatalf("metadata resolution materialized regular-file object %s", inode.File)
		} else if !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
	}
	if err := target.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-serverErr; err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) {
		t.Fatal(err)
	}
}

func TestMaterializeRemoteObjectsAfterImportedBranchRemoval(t *testing.T) {
	sourceManager := openTestManager(t)
	source, err := sourceManager.Create("source")
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	ino, err := source.CreateRegular(MainBranch, RootInode, "artifact", 0644, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	payload := bytes.Repeat([]byte("inherited lazy data\n"), 100000)
	if n, _, err := source.WriteAt(MainBranch, ino, payload, 0); err != nil || n != len(payload) {
		t.Fatalf("WriteAt: %d, %v", n, err)
	}
	if err := source.Fork(MainBranch, "sealed"); err != nil {
		t.Fatal(err)
	}
	descriptor, err := source.DescribeRemoteSnapshot("sealed")
	if err != nil {
		t.Fatal(err)
	}
	targetManager := openTestManager(t)
	target, err := targetManager.ImportPrivateRemoteDescriptorWithOrigins(filepath.Join(targetManager.root, "target"), "target", descriptor, "imported", 100, 101)
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	serverErr := attachTestRemote(t, source, target, "sealed", "imported", nil)
	tx, err := target.BeginForkWithOrigins("imported", "survivor", 102, 103)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := target.RemoveBranch("imported"); err != nil {
		t.Fatal(err)
	}
	finishTestRemote(t, target, serverErr)
	if got := readAll(t, target, "survivor", ino); !bytes.Equal([]byte(got), payload) {
		t.Fatal("surviving child lost data after its imported parent was removed")
	}
}

// A source serves the tree of the branch it was attached for, and another
// branch of its catalog may reach more: a node's import of a dehydrated
// branch, which a fork was taken from there, reaches the branch's diff base,
// and a source of the fork's publication serves the fork's tree alone. The
// repository made to stand alone through that source is refused the base.
// The fork made to stand alone is not: it reads its files once the source is
// gone, and the import's base stays lazy, for a source of its own to serve.
func TestMaterializeRemoteBranchObjectsLeavesItsCatalogsOtherBranches(t *testing.T) {
	sourceManager := openTestManager(t)
	source, err := sourceManager.Create("source")
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	ino, err := source.CreateRegular(MainBranch, RootInode, "artifact", 0644, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := source.WriteAt(MainBranch, ino, []byte("base"), 0); err != nil {
		t.Fatal(err)
	}
	// The dehydrated branch changed its file since its fork point, its diff
	// base, and the fork's publication is its tree's, base and all.
	if err := source.Fork(MainBranch, "dehydrated"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := source.WriteAt("dehydrated", ino, []byte("changed"), 0); err != nil {
		t.Fatal(err)
	}
	if err := source.Fork("dehydrated", "published"); err != nil {
		t.Fatal(err)
	}
	descriptor, err := source.DescribeRemoteSnapshot("dehydrated")
	if err != nil {
		t.Fatal(err)
	}
	if descriptor.BaseRoot.IsZero() || descriptor.BaseRoot == descriptor.Root {
		t.Fatalf("descriptor roots current=%s base=%s", descriptor.Root, descriptor.BaseRoot)
	}
	targetManager := openTestManager(t)
	importAndFork := func(name string) (*Repository, <-chan error) {
		t.Helper()
		target, err := targetManager.ImportPrivateRemoteDescriptorWithOrigins(filepath.Join(targetManager.root, name), name, descriptor, "imported", 100, 101)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { target.Close() })
		tx, err := target.BeginForkWithOrigins("imported", "fork", 102, 103)
		if err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		return target, attachTestRemote(t, source, target, "published", "fork", nil)
	}
	whole, _ := importAndFork("whole")
	if err := whole.MaterializeRemoteObjects(); err == nil {
		t.Fatal("the repository stood alone through a source that does not reach the import's diff base")
	}
	target, serverErr := importAndFork("fork")
	if err := target.MaterializeRemoteBranchObjects("fork"); err != nil {
		t.Fatalf("making the fork stand alone: %v", err)
	}
	select {
	case err := <-serverErr:
		if err != nil && !errors.Is(err, io.EOF) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("source stream remained open after the fork stood alone")
	}
	if got := readAll(t, target, "fork", ino); got != "changed" {
		t.Fatalf("the fork reads %q once its source is gone, want %q", got, "changed")
	}
	base, ok := target.graph.Root(graphBaseRootName("imported"))
	if !ok {
		t.Fatal("the import has no diff base")
	}
	if object, ok := target.graph.Object(base); !ok || !object.Deferred {
		t.Fatalf("the import's diff base %s was expanded through the fork's source", base)
	}
	if err := target.MaterializeRemoteBranchObjects("absent"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("making an absent branch stand alone: %v, want it not to exist", err)
	}
}

// A Sentry's drain hands back the sources attached to its repository. There,
// a node's import of a shared image of a dehydrated branch, which no source
// was attached for, sits beside a fork taken from it, which reads through a
// source of the fork's publication; the source does not reach the import's
// diff base, and the repository made to stand alone through it is refused
// the base. The drain leaves the import lazy, for a source of its own to
// serve, and makes the fork stand alone. An import with a source of its own,
// and a fork with none, which the runtime may run, stand alone after it.
func TestMaterializeAttachedRemoteObjectsLeavesAnUnsourcedImport(t *testing.T) {
	sourceManager := openTestManager(t)
	source, err := sourceManager.Create("source")
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	ino, err := source.CreateRegular(MainBranch, RootInode, "artifact", 0644, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := source.WriteAt(MainBranch, ino, []byte("base"), 0); err != nil {
		t.Fatal(err)
	}
	if err := source.Fork(MainBranch, "dehydrated"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := source.WriteAt("dehydrated", ino, []byte("changed"), 0); err != nil {
		t.Fatal(err)
	}
	// The fork's publication, which reaches the dehydrated branch's tree and
	// not its diff base.
	if err := source.Fork("dehydrated", "published"); err != nil {
		t.Fatal(err)
	}
	descriptor, err := source.DescribeRemoteSnapshot("dehydrated")
	if err != nil {
		t.Fatal(err)
	}
	if descriptor.BaseRoot.IsZero() || descriptor.BaseRoot == descriptor.Root {
		t.Fatalf("descriptor roots current=%s base=%s", descriptor.Root, descriptor.BaseRoot)
	}
	private := descriptor
	descriptor.Shared = true
	targetManager := openTestManager(t)
	importDescriptor := func(name string, descriptor RemoteSnapshotDescriptor) *Repository {
		t.Helper()
		target, err := targetManager.ImportPrivateRemoteDescriptorWithOrigins(filepath.Join(targetManager.root, name), name, descriptor, "imported", 100, 101)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { target.Close() })
		return target
	}
	importShared := func(name string) *Repository {
		t.Helper()
		return importDescriptor(name, descriptor)
	}
	fork := func(target *Repository, from, to string, working, sealed ttcsnapshot.SnapshotID) {
		t.Helper()
		tx, err := target.BeginForkWithOrigins(from, to, working, sealed)
		if err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	baseDeferred := func(target *Repository, branch string) bool {
		t.Helper()
		base, ok := target.graph.Root(graphBaseRootName(branch))
		if !ok {
			t.Fatalf("branch %q has no diff base", branch)
		}
		object, ok := target.graph.Object(base)
		return ok && object.Deferred
	}

	whole := importShared("whole")
	fork(whole, "imported", "fork", 102, 103)
	attachTestRemote(t, source, whole, "published", "fork", nil)
	if err := whole.MaterializeRemoteObjects(); err == nil {
		t.Fatal("the repository stood alone through a source that does not reach the import's diff base")
	}

	target := importShared("drained")
	fork(target, "imported", "fork", 102, 103)
	serverErr := attachTestRemote(t, source, target, "published", "fork", nil)
	if err := target.MaterializeAttachedRemoteObjects(); err != nil {
		t.Fatalf("draining the fork's source: %v", err)
	}
	select {
	case err := <-serverErr:
		if err != nil && !errors.Is(err, io.EOF) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("the fork's source remained attached after the drain")
	}
	if got := readAll(t, target, "fork", ino); got != "changed" {
		t.Fatalf("the fork reads %q once its source is gone, want %q", got, "changed")
	}
	if !baseDeferred(target, "imported") {
		t.Fatal("the drain expanded the import's diff base, which no source of its own served")
	}

	// Attached last, the import's own source serves the catalog.
	sourced := importShared("sourced")
	fork(sourced, "imported", "fork", 102, 103)
	attachTestRemote(t, source, sourced, "published", "fork", nil)
	attachTestRemote(t, source, sourced, "dehydrated", "imported", nil)
	if err := sourced.MaterializeAttachedRemoteObjects(); err != nil {
		t.Fatalf("draining the import's own source: %v", err)
	}
	if baseDeferred(sourced, "imported") {
		t.Fatal("the drain left lazy the diff base of an import with a source of its own")
	}

	// A fork with no source of its own that emptied the artifact reaches its
	// bytes through its diff base, the import's tree, and the fork taken from
	// it since, whose source the drain hands back, does not. It empties the
	// artifact through a source attached for it and detached again.
	inherited := importShared("inherited")
	fork(inherited, "imported", "emptied", 102, 103)
	server, client := net.Pipe()
	var token RemoteToken
	copy(token[:], []byte("graph-only-token"))
	key := RemoteSourceKey(sha256.Sum256([]byte("rootfs-upper")))
	go func() {
		_ = ServeRemoteObjects(server, token, []RemoteObjectSource{{Key: key, Repository: source, Branch: "dehydrated"}})
	}()
	detach, err := inherited.AttachRemoteObjectSourceUndoable(client, token, key, "emptied")
	if err != nil {
		t.Fatal(err)
	}
	artifact, err := inherited.Inode("emptied", ino)
	if err != nil {
		t.Fatal(err)
	}
	object, err := ttcsnapshot.ParseObjectID(artifact.Object)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := inherited.Truncate("emptied", ino, 0); err != nil {
		t.Fatal(err)
	}
	detach()
	fork(inherited, "emptied", "fork", 104, 105)
	attachTestRemote(t, source, inherited, "dehydrated", "fork", nil)
	if err := inherited.MaterializeAttachedRemoteObjects(); err != nil {
		t.Fatalf("draining the fork's source: %v", err)
	}
	if local, err := inherited.deferredObjectLocal(object, artifact.Size); err != nil || !local {
		t.Fatalf("the drain left lazy the bytes a fork with no source of its own reaches: local %t, %v", local, err)
	}
	if !baseDeferred(inherited, "imported") {
		t.Fatal("the drain expanded the import's diff base, which no source of its own served")
	}

	// A private import, a remote fork's, reads through the source of the
	// transaction that the drain ends, which no other will serve: it stands
	// alone after the drain, with no source of its own too.
	transaction := importDescriptor("private", private)
	fork(transaction, "imported", "fork", 102, 103)
	attachTestRemote(t, source, transaction, "dehydrated", "fork", nil)
	if err := transaction.MaterializeAttachedRemoteObjects(); err != nil {
		t.Fatalf("draining the transaction's source: %v", err)
	}
	if baseDeferred(transaction, "imported") {
		t.Fatal("the drain left lazy the diff base of a private import")
	}
}

// A node that forks a dehydrated branch imports the branch's shared image
// beside the fork, with the branch's diff base, which nothing there reads
// and which a Sentry's drain leaves lazy. The node's retirement prepares
// every branch of its repositories for publication, and refused the
// import's base, a deferred stub, for good: "filesystem graph object ... is
// missing, deferred, or not live". It publishes the stub as it is, and the
// publication path-compresses it through its source in the shared store.
func TestRetirementPublishesAnImportsLazyDiffBase(t *testing.T) {
	sourceManager := openTestManager(t)
	source, err := sourceManager.Create("source")
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	ino, err := source.CreateRegular(MainBranch, RootInode, "artifact", 0644, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := source.WriteAt(MainBranch, ino, []byte("base"), 0); err != nil {
		t.Fatal(err)
	}
	if err := source.Fork(MainBranch, "dehydrated"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := source.WriteAt("dehydrated", ino, []byte("changed"), 0); err != nil {
		t.Fatal(err)
	}
	if err := source.Fork("dehydrated", "sealed"); err != nil {
		t.Fatal(err)
	}
	descriptor, err := source.DescribeRemoteSnapshot("dehydrated")
	if err != nil {
		t.Fatal(err)
	}
	if descriptor.BaseRoot.IsZero() || descriptor.BaseRoot == descriptor.Root {
		t.Fatalf("descriptor roots current=%s base=%s", descriptor.Root, descriptor.BaseRoot)
	}
	descriptor.Shared = true
	shared, err := ttcsnapshot.OpenSharedPackStore(filepath.Join(t.TempDir(), "shared"))
	if err != nil {
		t.Fatal(err)
	}
	for _, snapshot := range source.graph.Inspect().Snapshots {
		if snapshot.State != ttcsnapshot.SnapshotWorking {
			if err := shared.Publish(context.Background(), source.graph, snapshot.ID, source.data); err != nil {
				t.Fatal(err)
			}
		}
	}

	targetManager := openTestManager(t)
	target, err := targetManager.ImportPrivateRemoteDescriptorWithOrigins(filepath.Join(targetManager.root, "target"), "target", descriptor, "imported", 100, 101)
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	tx, err := target.BeginForkWithOrigins("imported", "fork", 102, 103)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	serverErr := attachTestRemote(t, source, target, "dehydrated", "fork", testSharedCatalog{store: shared})
	if err := target.MaterializeAttachedRemoteObjects(); err != nil {
		t.Fatalf("draining the fork's source: %v", err)
	}
	select {
	case err := <-serverErr:
		if err != nil && !errors.Is(err, io.EOF) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("the fork's source remained attached after the drain")
	}
	if got := readAll(t, target, "fork", ino); got != "changed" {
		t.Fatalf("the fork reads %q once its source is gone, want %q", got, "changed")
	}
	base, ok := target.graph.Root(graphBaseRootName("imported"))
	if !ok {
		t.Fatal("the import has no diff base")
	}
	if stub, ok := target.graph.Object(base); !ok || !stub.Deferred {
		t.Fatalf("the import's diff base %s after the drain (%+v, %t), want a deferred stub", base, stub, ok)
	}

	retired, err := target.PrepareRetirementPublication()
	if err != nil {
		t.Fatalf("preparing the retirement: %v", err)
	}
	if !slices.Contains(retired, base.Snapshot) {
		t.Fatalf("retirement origins %v omit %d, the import's base's", retired, base.Snapshot)
	}
	for _, origin := range retired {
		if empty, err := target.OriginEmpty(origin); err != nil || empty {
			continue
		}
		if err := target.PublishOriginHandoff(context.Background(), shared, origin); err != nil {
			t.Fatalf("publishing retired origin %d: %v", origin, err)
		}
	}
	published, err := shared.Object(base)
	if err != nil {
		t.Fatalf("the import's diff base %s was not published: %v", base, err)
	}
	want, ok := source.graph.Object(descriptor.BaseRoot)
	if !ok {
		t.Fatalf("the source has no diff base %s", descriptor.BaseRoot)
	}
	if published.Deferred || !bytes.Equal(published.Data, want.Data) || !slices.Equal(published.Children, want.Children) {
		t.Fatalf("published diff base %+v, want its source %+v", published, want)
	}
}

// A retiring node may hold an import of a shared image that nothing on it
// read, its tree a deferred stub: no runtime attached a source for it, and
// the sources the node's runtimes read through went with them. The
// retirement proved each branch of an imported catalog independent of its
// source, and refused the import: "proving branch ... filesystem
// independence: filesystem root ... is missing", "deferred TTC catalog ...
// has no attached authoritative source". It leaves such an import lazy and
// publishes its stubs as they are, through their sources in the shared
// store. A private import, which a drain makes local before its source
// goes, is refused still, and so is a shared one whose source fails.
func TestRetirementPublishesAnUnreadImport(t *testing.T) {
	errSourceFailed := errors.New("the source failed")
	for _, tc := range []struct {
		name    string
		private bool
		fork    bool
		failing bool
	}{
		{name: "an unread import"},
		{name: "an unread import and its fork", fork: true},
		{name: "an unread private import", private: true},
		{name: "an import whose source fails", failing: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sourceManager := openTestManager(t)
			source, err := sourceManager.Create("source")
			if err != nil {
				t.Fatal(err)
			}
			defer source.Close()
			ino, err := source.CreateRegular(MainBranch, RootInode, "artifact", 0644, 0, 0)
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := source.WriteAt(MainBranch, ino, []byte("base"), 0); err != nil {
				t.Fatal(err)
			}
			if err := source.Fork(MainBranch, "dehydrated"); err != nil {
				t.Fatal(err)
			}
			if _, _, err := source.WriteAt("dehydrated", ino, []byte("changed"), 0); err != nil {
				t.Fatal(err)
			}
			if err := source.Fork("dehydrated", "sealed"); err != nil {
				t.Fatal(err)
			}
			descriptor, err := source.DescribeRemoteSnapshot("dehydrated")
			if err != nil {
				t.Fatal(err)
			}
			descriptor.Shared = !tc.private
			shared, err := ttcsnapshot.OpenSharedPackStore(filepath.Join(t.TempDir(), "shared"))
			if err != nil {
				t.Fatal(err)
			}
			for _, snapshot := range source.graph.Inspect().Snapshots {
				if snapshot.State != ttcsnapshot.SnapshotWorking {
					if err := shared.Publish(context.Background(), source.graph, snapshot.ID, source.data); err != nil {
						t.Fatal(err)
					}
				}
			}

			targetManager := openTestManager(t)
			target, err := targetManager.ImportPrivateRemoteDescriptorWithOrigins(filepath.Join(targetManager.root, "target"), "target", descriptor, "imported", 100, 101)
			if err != nil {
				t.Fatal(err)
			}
			defer target.Close()
			if tc.fork {
				tx, err := target.BeginForkWithOrigins("imported", "fork", 102, 103)
				if err != nil {
					t.Fatal(err)
				}
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
			}
			if tc.failing {
				failing := func(ttcsnapshot.ObjectID) (ttcsnapshot.Object, error) {
					return ttcsnapshot.Object{}, errSourceFailed
				}
				if err := target.AttachImmutableMetadataSource("imported", failing); err != nil {
					t.Fatal(err)
				}
			}
			root, ok := target.graph.Root(graphRootName("imported"))
			if !ok {
				t.Fatal("the import has no root")
			}
			if stub, ok := target.graph.Object(root); !ok || !stub.Deferred {
				t.Fatalf("the import's root %s (%+v, %t), want a deferred stub", root, stub, ok)
			}

			retired, err := target.PrepareRetirementPublication()
			switch {
			case tc.private:
				if !errors.Is(err, ttcsnapshot.ErrDeferredSourceUnattached) {
					t.Fatalf("preparing the retirement of a private import: %v, want its refusal for want of a source", err)
				}
				return
			case tc.failing:
				if !errors.Is(err, errSourceFailed) {
					t.Fatalf("preparing the retirement of an import whose source fails: %v, want %v", err, errSourceFailed)
				}
				return
			case err != nil:
				t.Fatalf("preparing the retirement: %v", err)
			}
			// The import is no more independent of the image for being
			// retired.
			for _, id := range []string{"imported", "fork"} {
				if id == "fork" && !tc.fork {
					continue
				}
				if branch, err := target.Branch(id); err != nil || branch.RemoteCatalog == "" {
					t.Fatalf("branch %q after the retirement (%+v, %v), want it still bound to its catalog", id, branch, err)
				}
			}
			if !slices.Contains(retired, root.Snapshot) {
				t.Fatalf("retirement origins %v omit %d, the import's root's", retired, root.Snapshot)
			}
			for _, origin := range retired {
				if empty, err := target.OriginEmpty(origin); err != nil || empty {
					continue
				}
				if err := target.PublishOriginHandoff(context.Background(), shared, origin); err != nil {
					t.Fatalf("publishing retired origin %d: %v", origin, err)
				}
			}
			published, err := shared.Object(root)
			if err != nil {
				t.Fatalf("the import's root %s was not published: %v", root, err)
			}
			want, ok := source.graph.Object(descriptor.Root)
			if !ok {
				t.Fatalf("the source has no root %s", descriptor.Root)
			}
			if published.Deferred || !bytes.Equal(published.Data, want.Data) || !slices.Equal(published.Children, want.Children) {
				t.Fatalf("published root %+v, want its source %+v", published, want)
			}
		})
	}
}

// A node that started a dehydrated branch mirrors the branch's shared image,
// and its capture of the branch, published by reference, names what it
// reaches of the mirror by the image's own identities, while the node's graph
// reaches the mirror. The node's retirement publishes the mirror, and the
// shared ledger, which counted the capture's edges into it by nothing,
// collected what the capture alone reached, the file the branch had changed
// from its diff base. The branch, resumed on the node when it came back,
// never published again: "object ... references unavailable owned child
// ...". The retirement names such an edge as the node's own, as it does a
// pin, and the node keeps a claim on what the edge reaches.
func TestRetirementKeepsTheMirrorThatAPublishedCaptureReaches(t *testing.T) {
	sourceManager := openTestManager(t)
	source, err := sourceManager.Create("source")
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	ino, err := source.CreateRegular(MainBranch, RootInode, "lineage", 0644, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := source.WriteAt(MainBranch, ino, []byte("base"), 0); err != nil {
		t.Fatal(err)
	}
	if err := source.Fork(MainBranch, "dehydrated"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := source.WriteAt("dehydrated", ino, []byte("changed"), 0); err != nil {
		t.Fatal(err)
	}
	if err := source.Fork("dehydrated", "sealed"); err != nil {
		t.Fatal(err)
	}
	descriptor, err := source.DescribeRemoteSnapshot("dehydrated")
	if err != nil {
		t.Fatal(err)
	}
	descriptor.Shared = true
	shared, err := ttcsnapshot.OpenSharedPackStore(filepath.Join(t.TempDir(), "shared"))
	if err != nil {
		t.Fatal(err)
	}
	for _, snapshot := range source.graph.Inspect().Snapshots {
		if snapshot.State != ttcsnapshot.SnapshotWorking {
			if err := shared.Publish(context.Background(), source.graph, snapshot.ID, source.data); err != nil {
				t.Fatal(err)
			}
		}
	}
	// The shared ledger imports each origin as the coordinator does, and
	// collects what nothing counts.
	ledger := ttcsnapshot.NewReferenceLedger()
	defer ledger.Close()
	imported := make(map[ttcsnapshot.SnapshotID]bool)
	importOrigins := func() error {
		manifests, err := shared.Manifests()
		if err != nil {
			return err
		}
		slices.SortFunc(manifests, func(a, b *ttcsnapshot.SnapshotManifest) int { return int(a.Snapshot) - int(b.Snapshot) })
		for _, manifest := range manifests {
			if imported[manifest.Snapshot] {
				continue
			}
			objects := make([]ttcsnapshot.Object, len(manifest.Objects))
			for index, packed := range manifest.Objects {
				objects[index] = packed.Object
			}
			if err := ledger.ImportOrigin(manifest.Snapshot, objects, manifest.References); err != nil {
				return fmt.Errorf("importing origin %d: %w", manifest.Snapshot, err)
			}
			imported[manifest.Snapshot] = true
			if _, err := ledger.Collect(1 << 20); err != nil {
				return err
			}
		}
		return nil
	}
	if err := importOrigins(); err != nil {
		t.Fatal(err)
	}

	targetManager := openTestManager(t)
	target, err := targetManager.ImportPrivateRemoteDescriptorWithOrigins(filepath.Join(targetManager.root, "target"), "target", descriptor, "branch", 100, 101)
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	serverErr := attachTestRemote(t, source, target, "dehydrated", "branch", testSharedCatalog{store: shared})
	if got := readAll(t, target, "branch", ino); got != "changed" {
		t.Fatalf("the branch reads %q, want %q", got, "changed")
	}
	// The capture changes the branch's root directory alone.
	if _, err := target.CreateRegular("branch", RootInode, "captured", 0644, 0, 0); err != nil {
		t.Fatal(err)
	}
	branch, err := target.Branch("branch")
	if err != nil {
		t.Fatal(err)
	}
	if err := target.withLock(func() error {
		return target.graph.Seal(ttcsnapshot.SnapshotID(branch.WorkingSnapshot), ttcsnapshot.SnapshotSealedVolatile)
	}); err != nil {
		t.Fatal(err)
	}
	captured, err := target.PrepareBranchPublication("branch")
	if err != nil {
		t.Fatal(err)
	}
	mirrored := make(map[ttcsnapshot.ObjectID]bool)
	for _, origin := range captured {
		if err := target.PublishOriginHandoffByReference(context.Background(), shared, origin); err != nil {
			t.Fatal(err)
		}
		if err := target.CompleteOriginHandoff(origin); err != nil {
			t.Fatal(err)
		}
		objects, err := target.graph.SnapshotObjects(origin)
		if err != nil {
			t.Fatal(err)
		}
		for _, object := range objects {
			for _, edge := range object.Children {
				if edge.Child.Snapshot == 101 {
					mirrored[edge.Child] = true
				}
			}
		}
	}
	if len(mirrored) == 0 {
		t.Fatal("the capture reaches nothing of the mirror")
	}
	if err := importOrigins(); err != nil {
		t.Fatal(err)
	}
	if err := target.MaterializeAttachedRemoteObjects(); err != nil {
		t.Fatalf("draining the branch's source: %v", err)
	}
	select {
	case err := <-serverErr:
		if err != nil && !errors.Is(err, io.EOF) {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("the branch's source remained attached after the drain")
	}

	retired, err := target.PrepareRetirementPublication()
	if err != nil {
		t.Fatalf("preparing the retirement: %v", err)
	}
	if !slices.Contains(retired, 101) {
		t.Fatalf("retirement origins %v omit the mirror's, 101", retired)
	}
	for _, origin := range retired {
		if empty, err := target.OriginEmpty(origin); err != nil || empty {
			continue
		}
		if err := target.PublishOriginHandoff(context.Background(), shared, origin); err != nil {
			t.Fatalf("publishing retired origin %d: %v", origin, err)
		}
		if err := target.CompleteOriginHandoff(origin); err != nil {
			t.Fatal(err)
		}
	}
	if err := importOrigins(); err != nil {
		t.Fatal(err)
	}
	references, _ := target.OriginReferences(101)
	live := ledger.Inspect().Objects
	for id := range mirrored {
		if _, ok := live[id]; !ok {
			t.Errorf("the shared ledger collected %s, which the published capture reaches in the node's graph", id)
		}
		claimed := false
		for name, object := range references {
			claimed = claimed || object == id && strings.HasPrefix(name, "pin/")
		}
		if !claimed {
			t.Errorf("the node claims nothing of %s, which its graph reaches: %v", id, references)
		}
	}

	// The branch, resumed, publishes its next capture, which names the mirror
	// by its own identities now.
	if _, err := target.InstallBranchWorkingOrigin("branch", 104); err != nil {
		t.Fatal(err)
	}
	if _, err := target.CreateRegular("branch", RootInode, "resumed", 0644, 0, 0); err != nil {
		t.Fatal(err)
	}
	if err := target.withLock(func() error {
		return target.graph.Seal(104, ttcsnapshot.SnapshotSealedVolatile)
	}); err != nil {
		t.Fatal(err)
	}
	next, err := target.PrepareBranchPublication("branch")
	if err != nil {
		t.Fatalf("preparing the resumed branch's publication: %v", err)
	}
	for _, origin := range next {
		if err := target.PublishOriginHandoffByReference(context.Background(), shared, origin); err != nil {
			t.Fatal(err)
		}
	}
	if err := importOrigins(); err != nil {
		t.Fatalf("the resumed branch's publication: %v", err)
	}
	if got := readAll(t, target, "branch", ino); got != "changed" {
		t.Fatalf("the resumed branch reads %q, want %q", got, "changed")
	}
}

// RemoteCatalogs names, by branch, the catalog each branch of a repository
// still expands, a local fork inheriting its source's, from the branch
// records alone.
func TestRemoteCatalogs(t *testing.T) {
	sourceManager := openTestManager(t)
	source, err := sourceManager.Create("source")
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	if _, err := source.CreateRegular(MainBranch, RootInode, "file", 0644, 0, 0); err != nil {
		t.Fatal(err)
	}
	if err := source.Fork(MainBranch, "sealed"); err != nil {
		t.Fatal(err)
	}
	descriptor, err := source.DescribeRemoteSnapshot("sealed")
	if err != nil {
		t.Fatal(err)
	}
	targetManager := openTestManager(t)
	path := filepath.Join(targetManager.root, "target")
	target, err := targetManager.ImportPrivateRemoteDescriptor(path, "target", descriptor, "imported")
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	if err := target.Fork("imported", "child"); err != nil {
		t.Fatal(err)
	}
	catalogs, err := RemoteCatalogs(path)
	if err != nil {
		t.Fatal(err)
	}
	imported, err := target.Branch("imported")
	if err != nil {
		t.Fatal(err)
	}
	if imported.RemoteCatalog == "" || len(catalogs) != 2 || catalogs["imported"].RemoteCatalog != imported.RemoteCatalog || catalogs["child"].RemoteCatalog != imported.RemoteCatalog {
		t.Fatalf("catalogs %v, want imported and child naming %q", catalogs, imported.RemoteCatalog)
	}
	if catalogs["imported"].RemoteInherited || !catalogs["child"].RemoteInherited {
		t.Fatalf("catalogs %v, want only the child's inherited", catalogs)
	}
	if err := target.RemoveBranch("child"); err != nil {
		t.Fatal(err)
	}
	if catalogs, err := RemoteCatalogs(path); err != nil || len(catalogs) != 1 || catalogs["imported"].RemoteCatalog != imported.RemoteCatalog {
		t.Fatalf("after the child's removal, catalogs %v (%v)", catalogs, err)
	}
	if catalogs, err := RemoteCatalogs(source.path); err != nil || len(catalogs) != 0 {
		t.Fatalf("the source repository's catalogs %v (%v), want none", catalogs, err)
	}
	if _, err := RemoteCatalogs(filepath.Join(targetManager.root, "missing")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a missing repository's catalogs: %v", err)
	}
}
