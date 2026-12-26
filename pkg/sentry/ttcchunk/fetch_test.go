// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ttcchunk

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"math/rand"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/sentry/pgalloc"
	"gvisor.dev/gvisor/pkg/ttcsnapshot"
)

// countingRelaySource serves objects over a relay, and counts its fetches of
// each.
type countingRelaySource struct {
	objects map[ttcsnapshot.ObjectID][]byte

	mu      sync.Mutex
	fetches map[ttcsnapshot.ObjectID]int
}

// Fetch implements ttcsnapshot.ObjectSource.Fetch.
func (s *countingRelaySource) Fetch(_ context.Context, id ttcsnapshot.ObjectID) (io.ReadCloser, uint64, error) {
	data, ok := s.objects[id]
	if !ok {
		return nil, 0, os.ErrNotExist
	}
	s.mu.Lock()
	s.fetches[id]++
	s.mu.Unlock()
	return io.NopCloser(bytes.NewReader(data)), uint64(len(data)), nil
}

// count returns how many times s has served id.
func (s *countingRelaySource) count(id ttcsnapshot.ObjectID) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.fetches[id]
}

// newCountingRelay serves objects over a relay, and returns its client and
// its source.
func newCountingRelay(t *testing.T, objects map[ttcsnapshot.ObjectID][]byte) (*ttcsnapshot.ObjectRelayClient, *countingRelaySource) {
	t.Helper()
	source := &countingRelaySource{objects: objects, fetches: make(map[ttcsnapshot.ObjectID]int)}
	allowed := make(map[ttcsnapshot.ObjectID]uint64, len(objects))
	for id, contents := range objects {
		allowed[id] = uint64(len(contents))
	}
	server, client := net.Pipe()
	var token ttcsnapshot.ObjectRelayToken
	token[0] = 5
	go ttcsnapshot.ServeObjectRelay(server, token, source, allowed)
	remote, err := ttcsnapshot.NewObjectRelayClient(client, token)
	if err != nil {
		t.Fatal(err)
	}
	return remote, source
}

// fetcherTestObject returns object k of the fetcher's tests, and its random
// contents.
func fetcherTestObject(k int) (ttcsnapshot.ObjectID, []byte) {
	contents := make([]byte, pgalloc.SparseChunkBytes)
	rand.New(rand.NewSource(int64(k))).Read(contents)
	return ttcsnapshot.ObjectID{Snapshot: 9, Kind: ttcsnapshot.ObjectKindMemoryChunk, Ordinal: uint64(k)}, contents
}

// fetcherFixture is an objectFetcher of objects that its store lacks and a
// relay serves.
type fetcherFixture struct {
	dir     string
	data    *ttcsnapshot.LocalDataStore
	source  *countingRelaySource
	fetcher *objectFetcher
}

func newFetcherFixture(t *testing.T, objects map[ttcsnapshot.ObjectID][]byte) *fetcherFixture {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "objects")
	data, err := ttcsnapshot.OpenLocalDataStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { data.Close() })
	remote, source := newCountingRelay(t, objects)
	t.Cleanup(func() { remote.Close() })
	f := &fetcherFixture{dir: dir, data: data, source: source, fetcher: &objectFetcher{data: data, remote: remote}}
	t.Cleanup(f.fetcher.close)
	return f
}

// holdSweep holds the fence of the store in dir, as a node's daemon does
// while it sweeps the store, until the test ends or the function it returns
// is called. Installs wait for it.
func holdSweep(t *testing.T, dir string) func() {
	t.Helper()
	lock, err := os.OpenFile(filepath.Join(dir, ".gc.lock"), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX); err != nil {
		lock.Close()
		t.Fatal(err)
	}
	var once sync.Once
	release := func() { once.Do(func() { lock.Close() }) }
	t.Cleanup(release)
	return release
}

// read reads object id, of length bytes, with f's fetcher.
func (f *fetcherFixture) read(id ttcsnapshot.ObjectID, length int) ([]byte, error) {
	contents, err := f.fetcher.open(id, int64(length))
	if err != nil {
		return nil, err
	}
	got := make([]byte, length)
	_, readErr := contents.ReadAt(got, 0)
	return got, errors.Join(readErr, contents.Close())
}

// TestObjectFetcherReadsBeforeInstalling tests that the readers of an object
// that the store lacks read the bytes of one fetch of it without waiting for
// its install, which a sweep that holds the store's fence holds up, and that
// the object is installed once the fetcher is closed.
func TestObjectFetcherReadsBeforeInstalling(t *testing.T) {
	id, want := fetcherTestObject(1)
	f := newFetcherFixture(t, map[ttcsnapshot.ObjectID][]byte{id: want})
	release := holdSweep(t, f.dir)
	const readers = 3
	results := make(chan error, readers+1)
	read := func() {
		got, err := f.read(id, len(want))
		if err == nil && !bytes.Equal(got, want) {
			err = errors.New("read bytes that are not the object's")
		}
		results <- err
	}
	timeout := time.After(10 * time.Second)
	wait := func(what string) {
		select {
		case err := <-results:
			if err != nil {
				t.Fatalf("%s: %v", what, err)
			}
		case <-timeout:
			t.Fatalf("%s waited for the install", what)
		}
	}
	for range readers {
		go read()
	}
	for range readers {
		wait("a reader of the object")
	}
	// A reader after them, while the object is still being installed.
	go read()
	wait("a later reader of the object")
	if n := f.source.count(id); n != 1 {
		t.Errorf("the object was fetched %d times, want once", n)
	}
	if file, err := f.data.Open(id, int64(len(want))); !errors.Is(err, fs.ErrNotExist) {
		if err == nil {
			file.Close()
		}
		t.Errorf("opening the object while a sweep holds the fence: %v, want it not installed yet", err)
	}
	release()
	f.fetcher.close()
	file, err := f.data.Open(id, int64(len(want)))
	if err != nil {
		t.Fatalf("the object was not installed: %v", err)
	}
	defer file.Close()
	installed := make([]byte, len(want))
	if _, err := io.ReadFull(file, installed); err != nil || !bytes.Equal(installed, want) {
		t.Errorf("the installed object is not the one fetched (%v)", err)
	}
	if contents, err := f.fetcher.open(id, int64(len(want))); err != nil {
		t.Errorf("opening the installed object after the fetcher closed: %v", err)
	} else {
		contents.Close()
	}
}

// TestObjectFetcherFetchesAgainAfterFailedInstall tests that an object whose
// install fails is read all the same, and fetched again by a later reader.
func TestObjectFetcherFetchesAgainAfterFailedInstall(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes to the store whatever its mode")
	}
	id, want := fetcherTestObject(2)
	f := newFetcherFixture(t, map[ttcsnapshot.ObjectID][]byte{id: want})
	// The store refuses the directories and files of installs.
	if err := os.Chmod(f.dir, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(f.dir, 0700) })
	for fetches := 1; fetches <= 2; fetches++ {
		got, err := f.read(id, len(want))
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("read %d of an object whose install fails: %v", fetches, err)
		}
		// The install fails.
		f.fetcher.installs.Wait()
		if n := f.source.count(id); n != fetches {
			t.Errorf("after read %d, the object was fetched %d times", fetches, n)
		}
	}
}

// TestObjectFetcherEndsFailedFetches tests that fetches that fail end, and let
// go of what they held: as many of them as an objectFetcher installs at once,
// and more.
func TestObjectFetcherEndsFailedFetches(t *testing.T) {
	id, want := fetcherTestObject(3)
	f := newFetcherFixture(t, map[ttcsnapshot.ObjectID][]byte{id: want})
	// The relay ends at a request for an object it does not serve, and the
	// fetches after fail too.
	other, _ := fetcherTestObject(4)
	done := make(chan error, 1)
	go func() {
		for range 2 * objectFetchInstalls {
			if _, err := f.fetcher.open(other, pgalloc.SparseChunkBytes); err == nil {
				done <- errors.New("read an object that the relay does not serve")
				return
			}
		}
		done <- nil
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("failed fetches did not end")
	}
}

// TestObjectContentsReadsFetchedBytes tests what reads of an object's fetched
// bytes return.
func TestObjectContentsReadsFetchedBytes(t *testing.T) {
	contents := objectContents{data: []byte("0123456789")}
	for _, c := range []struct {
		offset int64
		length int
		want   string
		err    error
	}{
		{offset: 0, length: 4, want: "0123"},
		{offset: 6, length: 4, want: "6789"},
		{offset: 8, length: 4, want: "89", err: io.EOF},
		{offset: 10, length: 1, err: io.EOF},
	} {
		got := make([]byte, c.length)
		n, err := contents.ReadAt(got, c.offset)
		if string(got[:n]) != c.want || err != c.err {
			t.Errorf("ReadAt(%d bytes at %d) = %q, %v; want %q, %v", c.length, c.offset, got[:n], err, c.want, c.err)
		}
	}
	if _, err := contents.ReadAt(make([]byte, 1), -1); err == nil {
		t.Error("a read at a negative offset succeeded")
	}
}

// TestGraphPackedManifestReaderReadsRelayedObjects tests that a reader whose
// store lacks the objects reads, from the objects that a relay serves, what a
// reader of a store that holds them reads, with reads at once, while a sweep
// holds up their installs, and that closing it waits for those installs.
func TestGraphPackedManifestReaderReadsRelayedObjects(t *testing.T) {
	f := packedReaderTestFixture(t)
	objects := make(map[ttcsnapshot.ObjectID][]byte)
	for _, id := range f.objects {
		file, err := f.data.Open(id, pgalloc.SparseChunkBytes)
		if err != nil {
			t.Fatal(err)
		}
		contents := make([]byte, pgalloc.SparseChunkBytes)
		_, err = io.ReadFull(file, contents)
		file.Close()
		if err != nil {
			t.Fatal(err)
		}
		objects[id] = contents
	}
	emptyDir := filepath.Join(t.TempDir(), "empty")
	empty, err := ttcsnapshot.OpenLocalDataStore(emptyDir)
	if err != nil {
		t.Fatal(err)
	}
	defer empty.Close()
	// Each object's install holds a slot until the sweep ends.
	if len(f.objects) > objectFetchInstalls {
		t.Fatalf("%d objects, more than the %d that installs hold up at once", len(f.objects), objectFetchInstalls)
	}
	release := holdSweep(t, emptyDir)
	remote, source := newCountingRelay(t, objects)
	reader, err := NewGraphPackedManifestReader(empty, remote, f.manifest, f.loads, false)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for g := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rng := rand.New(rand.NewSource(int64(10 + g)))
			for range 200 {
				offset := rng.Int63n(270 * hostarch.PageSize)
				length := 1 + rng.Int63n(40*hostarch.PageSize)
				got := make([]byte, length)
				want := make([]byte, length)
				n, err := reader.ReadAt(got, offset)
				wantN, wantErr := f.readAt(want, offset)
				if n != wantN || err != wantErr || !bytes.Equal(got[:n], want[:wantN]) {
					errs <- errors.New("a reader of relayed objects read what a reader of the store does not")
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	closed := make(chan error, 1)
	go func() { closed <- reader.Close() }()
	select {
	case err := <-closed:
		t.Fatalf("the reader closed (%v) while a sweep held up its installs", err)
	case <-time.After(100 * time.Millisecond):
	}
	release()
	if err := <-closed; err != nil {
		t.Fatal(err)
	}
	for _, id := range f.objects {
		n := source.count(id)
		if n == 0 {
			continue
		}
		if n > 1 {
			t.Errorf("object %s was fetched %d times, while it was being installed", id, n)
		}
		file, err := empty.Open(id, pgalloc.SparseChunkBytes)
		if err != nil {
			t.Errorf("object %s was read but not installed: %v", id, err)
			continue
		}
		file.Close()
	}
}
