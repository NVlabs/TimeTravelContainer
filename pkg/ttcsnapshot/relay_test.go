// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ttcsnapshot

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math/rand"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

type relayObjectSource map[ObjectID][]byte

func (source relayObjectSource) Fetch(_ context.Context, id ObjectID) (io.ReadCloser, uint64, error) {
	data, ok := source[id]
	if !ok {
		return nil, 0, io.EOF
	}
	return io.NopCloser(bytes.NewReader(data)), uint64(len(data)), nil
}

func TestObjectRelayTransfersAllowedObject(t *testing.T) {
	server, client := net.Pipe()
	var token ObjectRelayToken
	token[0] = 42
	id := ObjectID{Snapshot: 7, Kind: ObjectKindMemoryChunk, Ordinal: 9}
	want := bytes.Repeat([]byte{0x5a}, 8192)
	done := make(chan error, 1)
	go func() {
		done <- ServeObjectRelay(server, token, relayObjectSource{id: want}, map[ObjectID]uint64{id: uint64(len(want))})
	}()
	remote, err := NewObjectRelayClient(client, token)
	if err != nil {
		t.Fatal(err)
	}
	got, err := remote.Fetch(id, uint64(len(want)))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("relayed object bytes differ")
	}
	if err := remote.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil && err != io.EOF {
		t.Fatal(err)
	}
}

// relayTestStore publishes objects of the given lengths, of random bytes,
// to a shared pack store, as a fork's handoff leaves a family's memory, and
// returns the store, the objects' IDs and their bytes.
func relayTestStore(b testing.TB, lengths []int) (*SharedPackStore, []ObjectID, [][]byte) {
	directory := b.TempDir()
	graph, err := Open(filepath.Join(directory, "graph"))
	if err != nil {
		b.Fatal(err)
	}
	defer graph.Close()
	local, err := OpenLocalDataStore(filepath.Join(directory, "local"))
	if err != nil {
		b.Fatal(err)
	}
	shared, err := OpenSharedPackStore(filepath.Join(directory, "shared"))
	if err != nil {
		b.Fatal(err)
	}
	origin, err := graph.AllocateWorking()
	if err != nil {
		b.Fatal(err)
	}
	random := rand.New(rand.NewSource(1))
	ids := make([]ObjectID, 0, len(lengths))
	contents := make([][]byte, 0, len(lengths))
	for index, length := range lengths {
		data := make([]byte, length)
		random.Read(data)
		contents = append(contents, data)
		id, err := graph.ReserveObject(origin, ObjectKindFile)
		if err != nil {
			b.Fatal(err)
		}
		if err := local.Install(id, bytes.NewReader(data), int64(len(data))); err != nil {
			b.Fatal(err)
		}
		if err := graph.CommitReservedObject(id, fmt.Sprintf("bench/%d", index), uint64(len(data)), []byte("bench"), nil); err != nil {
			b.Fatal(err)
		}
		ids = append(ids, id)
	}
	if err := graph.Seal(origin, SnapshotSealedLocal); err != nil {
		b.Fatal(err)
	}
	if err := shared.Publish(context.Background(), graph, origin, local); err != nil {
		b.Fatal(err)
	}
	return shared, ids, contents
}

// relaySocketPair returns the two ends of a stream socket pair, as a relay
// helper and the Sentry it serves hold them, nonblocking if asked. The flags
// are set apart, as macOS takes none in socketpair(2).
func relaySocketPair(t testing.TB, nonblocking bool) (*os.File, *os.File) {
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, fd := range fds {
		syscall.CloseOnExec(fd)
		if err := syscall.SetNonblock(fd, nonblocking); err != nil {
			t.Fatal(err)
		}
	}
	return os.NewFile(uintptr(fds[0]), "relay-server"), os.NewFile(uintptr(fds[1]), "relay-client")
}

func TestObjectRelaySendsSharedPackObjects(t *testing.T) {
	shared, ids, contents := relayTestStore(t, []int{MemoryChunkBytes, 4096, MemoryChunkBytes - 4096 + 17, 1})
	server, client := relaySocketPair(t, false)
	var token ObjectRelayToken
	token[0] = 11
	allowed := make(map[ObjectID]uint64, len(ids))
	for index, id := range ids {
		allowed[id] = uint64(len(contents[index]))
	}
	done := make(chan error, 1)
	go func() {
		done <- ServeObjectRelay(server, token, shared, allowed)
	}()
	remote, err := NewObjectRelayClient(client, token)
	if err != nil {
		t.Fatal(err)
	}
	for round := 0; round < 2; round++ {
		for index, id := range ids {
			got, err := remote.Fetch(id, uint64(len(contents[index])))
			if err != nil {
				t.Fatalf("fetching object %d: %v", index, err)
			}
			if !bytes.Equal(got, contents[index]) {
				t.Fatalf("relayed object %d differs", index)
			}
		}
	}
	if err := remote.Close(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil && err != io.EOF {
		t.Fatal(err)
	}
}

func TestSharedPackObjectSendsExtents(t *testing.T) {
	// An object of three extents, sent whole, cut short, and past its end.
	length := 2*int(sharedPackExtent) + 12345
	shared, ids, contents := relayTestStore(t, []int{length})
	for _, test := range []struct {
		name string
		n    int64
		want int
		err  error
	}{
		{name: "whole", n: int64(length), want: length},
		{name: "first-extent", n: sharedPackExtent, want: int(sharedPackExtent)},
		{name: "into-third-extent", n: 2*sharedPackExtent + 100, want: 2*int(sharedPackExtent) + 100},
		{name: "past-end", n: int64(length) + 1, want: length, err: io.EOF},
	} {
		for _, socket := range []struct {
			name        string
			nonblocking bool
		}{
			{name: "blocking"},
			// A nonblocking socket takes part of an extent at a time.
			{name: "nonblocking", nonblocking: true},
		} {
			t.Run(test.name+"-"+socket.name, func(t *testing.T) {
				reader, _, err := shared.Fetch(context.Background(), ids[0])
				if err != nil {
					t.Fatal(err)
				}
				defer reader.Close()
				server, client := relaySocketPair(t, socket.nonblocking)
				received := make(chan []byte, 1)
				go func() {
					data, _ := io.ReadAll(client)
					client.Close()
					received <- data
				}()
				sent, err := reader.(objectSender).sendObject(server, test.n)
				server.Close()
				if sent != int64(test.want) || err != test.err {
					t.Fatalf("sent %d bytes, err %v; want %d, %v", sent, err, test.want, test.err)
				}
				if got := <-received; !bytes.Equal(got, contents[0][:test.want]) {
					t.Fatalf("received %d bytes that differ from the object's first %d", len(got), test.want)
				}
				if rest, err := io.ReadAll(reader); len(rest) != 0 || err != nil {
					t.Fatalf("the sent reader still reads %d bytes, err %v", len(rest), err)
				}
			})
		}
	}
}

// macOS's sendfile(2), as Go's syscall.Sendfile calls it, leaves the offset
// where it was, and may send part of what it is asked to before it says
// EAGAIN, as a nonblocking socket fills, or EINTR: an object sent so is the
// object. The relay sent the extent again from where it began after each
// part, and did not count the part that came with EAGAIN: on macOS, the
// test of a nonblocking socket above sent the first extent until the host
// killed it for its memory.
func TestSharedPackObjectSendsAsMacOSSendfileDoes(t *testing.T) {
	length := 2*int(sharedPackExtent) + 12345
	shared, ids, contents := relayTestStore(t, []int{length})
	defer func(saved func(int, int, *int64, int) (int, error)) {
		sendfile = saved
	}(sendfile)
	for _, nonblocking := range []bool{false, true} {
		t.Run(fmt.Sprintf("nonblocking=%t", nonblocking), func(t *testing.T) {
			// It sends a page at most, and leaves the offset be; of each
			// three calls that send, the first says EAGAIN and the second
			// EINTR.
			calls := 0
			sendfile = func(outfd, infd int, offset *int64, count int) (int, error) {
				page := make([]byte, min(count, 4096))
				n, err := syscall.Pread(infd, page, *offset)
				if n <= 0 {
					return 0, err
				}
				if n, err = syscall.Write(outfd, page[:n]); n <= 0 {
					return 0, err
				}
				calls++
				switch calls % 3 {
				case 1:
					return n, syscall.EAGAIN
				case 2:
					return n, syscall.EINTR
				}
				return n, nil
			}
			reader, _, err := shared.Fetch(context.Background(), ids[0])
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
			server, client := relaySocketPair(t, nonblocking)
			received := make(chan []byte, 1)
			go func() {
				// More than the object is no use to read.
				data, _ := io.ReadAll(io.LimitReader(client, int64(length)+1))
				client.Close()
				received <- data
			}()
			sent, err := reader.(objectSender).sendObject(server, int64(length))
			server.Close()
			if sent != int64(length) || err != nil {
				t.Fatalf("sent %d bytes, err %v; want %d, nil", sent, err, length)
			}
			if got := <-received; !bytes.Equal(got, contents[0]) {
				t.Fatalf("received %d bytes that differ from the object's %d", len(got), length)
			}
		})
	}
}

func TestSharedPackObjectCopiesWithoutSendfile(t *testing.T) {
	length := int(sharedPackExtent) + 4321
	shared, ids, contents := relayTestStore(t, []int{length})
	defer func(saved func(int, int, *int64, int) (int, error)) {
		sendfile = saved
	}(sendfile)
	for _, test := range []struct {
		name string
		// sent is how many bytes sendfile sends before it fails.
		sent int
		want int
		err  error
	}{
		// A filesystem whose files sendfile does not send is copied from.
		{name: "unsupported", want: length},
		// A failure after part of the object is sent is the send's.
		{name: "failed-midway", sent: 4096, want: 4096, err: syscall.EINVAL},
	} {
		t.Run(test.name, func(t *testing.T) {
			calls := 0
			sendfile = func(outfd, infd int, offset *int64, count int) (int, error) {
				calls++
				if calls == 1 && test.sent != 0 {
					return syscall.Sendfile(outfd, infd, offset, test.sent)
				}
				return -1, syscall.EINVAL
			}
			reader, _, err := shared.Fetch(context.Background(), ids[0])
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
			server, client := relaySocketPair(t, false)
			received := make(chan []byte, 1)
			go func() {
				data, _ := io.ReadAll(client)
				client.Close()
				received <- data
			}()
			sent, err := reader.(objectSender).sendObject(server, int64(length))
			server.Close()
			if sent != int64(test.want) || err != test.err {
				t.Fatalf("sent %d bytes, err %v; want %d, %v", sent, err, test.want, test.err)
			}
			if got := <-received; !bytes.Equal(got, contents[0][:test.want]) {
				t.Fatalf("received %d bytes that differ from the object's first %d", len(got), test.want)
			}
		})
	}
}

func TestSharedPackObjectCopiesToWriters(t *testing.T) {
	// A writer that is no socket, and a reader already read from, are
	// copied to as io.CopyN would.
	length := int(sharedPackExtent) + 999
	shared, ids, contents := relayTestStore(t, []int{length})
	reader, _, err := shared.Fetch(context.Background(), ids[0])
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	var buffer bytes.Buffer
	if sent, err := reader.(objectSender).sendObject(&buffer, 1000); sent != 1000 || err != nil || !bytes.Equal(buffer.Bytes(), contents[0][:1000]) {
		t.Fatalf("sent %d bytes to a buffer, err %v", sent, err)
	}
	server, client := relaySocketPair(t, false)
	received := make(chan []byte, 1)
	go func() {
		data, _ := io.ReadAll(client)
		client.Close()
		received <- data
	}()
	sent, err := reader.(objectSender).sendObject(server, int64(length))
	server.Close()
	if sent != int64(length-1000) || err != io.EOF {
		t.Fatalf("sent %d bytes after a read, err %v; want %d, EOF", sent, err, length-1000)
	}
	if got := <-received; !bytes.Equal(got, contents[0][1000:]) {
		t.Fatal("bytes sent after a read differ from the object's rest")
	}
}

// BenchmarkObjectRelayFetch fetches 1 MiB objects of a shared pack store
// through the relay over a socket pair, as a fork's target reads its
// memory through its relay helper.
func BenchmarkObjectRelayFetch(b *testing.B) {
	lengths := make([]int, 64)
	for index := range lengths {
		lengths[index] = MemoryChunkBytes
	}
	shared, ids, _ := relayTestStore(b, lengths)
	server, client := relaySocketPair(b, false)
	var token ObjectRelayToken
	token[0] = 7
	allowed := make(map[ObjectID]uint64, len(ids))
	for _, id := range ids {
		allowed[id] = MemoryChunkBytes
	}
	done := make(chan error, 1)
	go func() {
		done <- ServeObjectRelay(server, token, shared, allowed)
	}()
	remote, err := NewObjectRelayClient(client, token)
	if err != nil {
		b.Fatal(err)
	}
	b.SetBytes(MemoryChunkBytes)
	b.ResetTimer()
	for index := 0; index < b.N; index++ {
		if _, err := remote.Fetch(ids[index%len(ids)], MemoryChunkBytes); err != nil {
			b.Fatal(err)
		}
	}
	b.StopTimer()
	if err := remote.Close(); err != nil {
		b.Fatal(err)
	}
	<-done
}
