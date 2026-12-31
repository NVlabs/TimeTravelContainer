// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ttcremote

import (
	"errors"
	"io"
	"net"
	"os"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestDonatedTCPConnWaitsForNonblockingRead(t *testing.T) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, fd := range fds {
		if err := unix.SetNonblock(fd, true); err != nil {
			t.Fatal(err)
		}
	}
	source := os.NewFile(uintptr(fds[0]), "donated-source")
	peer := os.NewFile(uintptr(fds[1]), "donated-peer")
	t.Cleanup(func() {
		source.Close()
		peer.Close()
	})
	conn, err := NewDonatedTCPConn(source)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	donated := conn.(*donatedTCPConn)
	flags, err := unix.FcntlInt(donated.file.Fd(), unix.F_GETFD, 0)
	if err != nil {
		t.Fatal(err)
	}
	if flags&unix.FD_CLOEXEC == 0 {
		t.Fatal("donated connection is not close-on-exec")
	}

	readDone := make(chan error, 1)
	go func() {
		got := make([]byte, 4)
		_, err := io.ReadFull(conn, got)
		if err == nil && string(got) != "data" {
			err = &unexpectedDonatedData{got: string(got)}
		}
		readDone <- err
	}()

	select {
	case err := <-readDone:
		t.Fatalf("read returned before data was available: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	if _, err := peer.Write([]byte("data")); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-readDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("read did not wake after data became available")
	}

	readDone = make(chan error, 1)
	go func() {
		_, err := conn.Read(make([]byte, 1))
		readDone <- err
	}()
	select {
	case err := <-readDone:
		t.Fatalf("second read returned before close: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	if err := conn.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-readDone:
		if err == nil {
			t.Fatal("blocked read returned nil after close")
		}
	case <-time.After(time.Second):
		t.Fatal("close did not wake blocked donated read")
	}
}

type unexpectedDonatedData struct {
	got string
}

func (e *unexpectedDonatedData) Error() string {
	return "unexpected donated connection data: " + e.got
}

// A wait on a donated stream that closed after its read or write ends at
// once: the stream's descriptor is -1 then, which poll(2) ignores, and the
// wait lasted for good.
func TestDonatedTCPWaitOfAClosedStreamEnds(t *testing.T) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	file := os.NewFile(uintptr(fds[0]), "closed")
	unix.Close(fds[1])
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- waitDonatedFD(file, unix.POLLIN) }()
	select {
	case err := <-done:
		if !errors.Is(err, net.ErrClosed) {
			t.Errorf("the wait ended with %v, want %v", err, net.ErrClosed)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a wait on a closed donated stream waits on 10 s later")
	}
}
