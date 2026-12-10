// Copyright 2023 The gVisor Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package portforward

import (
	"fmt"
	"io"
	"sync"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/atomicbitops"
	"gvisor.dev/gvisor/pkg/cleanup"
	"gvisor.dev/gvisor/pkg/context"
	fileDescriptor "gvisor.dev/gvisor/pkg/fd"
	"gvisor.dev/gvisor/pkg/fdnotifier"
	"gvisor.dev/gvisor/pkg/waiter"
)

var (
	localHost = [4]byte{127, 0, 0, 1}
)

// hostInetConn allows reading and writing to a local host socket for hostinet.
// hostInetConn implements proxyConn.
type hostInetConn struct {
	// wq is the WaitQueue registered with fdnotifier for this fd.
	wq waiter.Queue
	// fd is the file descriptor for the socket.
	fd *fileDescriptor.FD
	// port is the port on which to connect.
	port uint16
	// donated is true of a connection the Sentry was given, not one it made.
	donated bool
	// lifeline, if any, is a socket of a donated connection whose peer the
	// donor holds open while the connection may live: the donor's end
	// closes when it exits, and ends the connection, as the donor's own
	// copy of the connection's bytes would have.
	lifeline *fileDescriptor.FD
	// lifelineQueue is the WaitQueue registered with fdnotifier for lifeline.
	lifelineQueue waiter.Queue
	// lifelineEntry, registered with lifelineQueue, ends the connection.
	lifelineEntry waiter.Entry
	// ended is set when the connection has ended: its reads and writes
	// return io.EOF.
	ended atomicbitops.Bool
	// once makes sure we close only once.
	once sync.Once
}

// NewHostStreamConn creates a hostInetConn of fd, a connected host stream
// socket of any family that the caller gives up: the connection a
// published port accepted, which the proxy then reads and writes itself.
// lifeline, unless it is -1, is a socket whose peer the donor of fd holds
// open while the connection may live; the caller gives it up too.
func NewHostStreamConn(fd, lifeline int) (proxyConn, error) {
	s := &hostInetConn{fd: fileDescriptor.New(fd), donated: true}
	if lifeline >= 0 {
		s.lifeline = fileDescriptor.New(lifeline)
	}
	cu := cleanup.Make(func() {
		s.fd.Close()
		if s.lifeline != nil {
			s.lifeline.Close()
		}
	})
	defer cu.Clean()
	// The descriptor may have been passed in blocking mode, which would hold
	// a thread in each read and write and keep cancel from stopping them.
	if err := unix.SetNonblock(fd, true); err != nil {
		return nil, err
	}
	if err := fdnotifier.AddFD(int32(fd), &s.wq); err != nil {
		return nil, err
	}
	cu.Add(func() { fdnotifier.RemoveFD(int32(fd)) })
	if s.lifeline != nil {
		if err := unix.SetNonblock(lifeline, true); err != nil {
			return nil, err
		}
		if err := fdnotifier.AddFD(int32(lifeline), &s.lifelineQueue); err != nil {
			return nil, err
		}
		cu.Add(func() { fdnotifier.RemoveFD(int32(lifeline)) })
		// The donor never writes to its end, so the lifeline turns readable
		// only when that end closes.
		mask := waiter.ReadableEvents | waiter.EventHUp | waiter.EventErr
		s.lifelineEntry = waiter.NewFunctionEntry(mask, func(waiter.EventMask) { s.end() })
		s.lifelineQueue.EventRegister(&s.lifelineEntry)
		fdnotifier.UpdateFD(int32(lifeline))
		// The donor may have exited before the entry was registered.
		if fdnotifier.NonBlockingPoll(int32(lifeline), mask) != 0 {
			s.end()
		}
	}
	cu.Release()
	return s, nil
}

// end ends the connection: its reads and writes, those waiting too, return
// io.EOF, and the proxy then closes it.
func (s *hostInetConn) end() {
	s.ended.Store(true)
	s.wq.Notify(waiter.ReadableEvents | waiter.WritableEvents | waiter.EventHUp)
}

// NewHostInetConn creates a hostInetConn backed by a host socket on the localhost address.
func NewHostInetConn(port uint16) (proxyConn, error) {
	// NOTE: Options must match sandbox seccomp filters. See filter/config.go
	fd, err := newNonblockingTCPSocket()
	if err != nil {
		return nil, err
	}
	s := hostInetConn{
		fd:   fileDescriptor.New(fd),
		port: port,
	}

	cu := cleanup.Make(func() {
		s.fd.Close()
	})
	defer cu.Clean()
	if err := fdnotifier.AddFD(int32(s.fd.FD()), &s.wq); err != nil {
		return nil, err
	}
	cu.Add(func() { fdnotifier.RemoveFD(int32(s.fd.FD())) })
	sockAddr := &unix.SockaddrInet4{
		Addr: localHost,
		Port: int(s.port),
	}

	if err := unix.Connect(s.fd.FD(), sockAddr); err != nil {
		if err != unix.EINPROGRESS {
			return nil, fmt.Errorf("unix.Connect: %w", err)
		}

		// Connect is in progress. Wait for the socket to be writable.
		mask := waiter.WritableEvents
		waitEntry, notifyCh := waiter.NewTransientChannelEntry(mask)
		s.eventRegister(&waitEntry)
		defer s.eventUnregister(&waitEntry)

		// Wait for connect to succeed.
		// Check the current socket state and if not ready, wait for the event.
		if fdnotifier.NonBlockingPoll(int32(s.fd.FD()), mask)&mask == 0 {
			<-notifyCh
		}

		// Call getsockopt to get the connection result.
		val, err := unix.GetsockoptInt(s.fd.FD(), unix.SOL_SOCKET, unix.SO_ERROR)
		if err != nil {
			return nil, fmt.Errorf("unix.GetSockoptInt: %w", err)
		}
		if val != 0 {
			return nil, fmt.Errorf("unix.GetSockoptInt: %w", unix.Errno(val))
		}
	}
	cu.Release()
	return &s, nil
}

func (s *hostInetConn) Name() string {
	if s.donated {
		return fmt.Sprintf("connection:fd:%d", s.fd.FD())
	}
	return fmt.Sprintf("localhost:port:%d", s.port)
}

// Read implements io.Reader.Read. It performs a blocking read on the fd.
func (s *hostInetConn) Read(ctx context.Context, buf []byte, cancel <-chan struct{}) (int, error) {
	if s.ended.Load() {
		return 0, io.EOF
	}
	var ch chan struct{}
	var e waiter.Entry
	n, err := s.fd.Read(buf)
	for ctx.Err() == nil && isHostWouldBlock(err) {
		if ch == nil {
			e, ch = waiter.NewTransientChannelEntry(waiter.ReadableEvents | waiter.EventHUp | waiter.EventErr)
			// Register for when the endpoint is writable or disconnected.
			s.eventRegister(&e)
			defer s.eventUnregister(&e)
		}
		// After the entry is registered, end cannot pass unseen.
		if s.ended.Load() {
			return 0, io.EOF
		}
		select {
		case <-ch:
		case <-cancel:
			return 0, io.EOF
		case <-ctx.Done():
			return 0, ctx.Err()
		}
		n, err = s.fd.Read(buf)
	}
	return n, err
}

// Write implements io.Writer.Write. It performs a blocking write on the fd.
func (s *hostInetConn) Write(ctx context.Context, buf []byte, cancel <-chan struct{}) (int, error) {
	if s.ended.Load() {
		return 0, io.EOF
	}
	var ch chan struct{}
	var e waiter.Entry
	n, err := s.fd.Write(buf)
	for ctx.Err() == nil && isHostWouldBlock(err) {
		// The write may have made progress before the socket's queue filled,
		// as fileDescriptionConn's may: return the prefix written, which the
		// caller follows with the rest, rather than write buf again whole.
		if n > 0 {
			return n, nil
		}
		if ch == nil {
			e, ch = waiter.NewTransientChannelEntry(waiter.WritableEvents | waiter.EventHUp | waiter.EventErr)
			// Register for when the endpoint is writable or disconnected.
			s.eventRegister(&e)
			defer s.eventUnregister(&e)

		}
		// After the entry is registered, end cannot pass unseen.
		if s.ended.Load() {
			return 0, io.EOF
		}
		select {
		case <-ch:
		case <-cancel:
			return 0, io.EOF
		case <-ctx.Done():
			return 0, ctx.Err()
		}
		n, err = s.fd.Write(buf)
	}
	return n, err
}

// isHostWouldBlock returns true if err, from an operation on a host FD, means
// that the operation would block. Host errnos differ from Linux's on Darwin.
func isHostWouldBlock(err error) bool {
	return err == unix.EAGAIN || err == unix.EWOULDBLOCK
}

func (s *hostInetConn) eventRegister(e *waiter.Entry) {
	s.wq.EventRegister(e)
	fdnotifier.UpdateFD(int32(s.fd.FD()))
}

func (s *hostInetConn) eventUnregister(e *waiter.Entry) {
	s.wq.EventUnregister(e)
	fdnotifier.UpdateFD(int32(s.fd.FD()))
}

// Close closes the host socket and removes it from notifications.
func (s *hostInetConn) Close(_ context.Context) {
	s.once.Do(func() {
		if s.lifeline != nil {
			s.lifelineQueue.EventUnregister(&s.lifelineEntry)
			fdnotifier.RemoveFD(int32(s.lifeline.FD()))
			s.lifeline.Close()
		}
		fdnotifier.RemoveFD(int32(s.fd.FD()))
		s.fd.Close()
	})
}
