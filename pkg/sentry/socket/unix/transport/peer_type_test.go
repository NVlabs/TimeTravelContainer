// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package transport

import (
	"fmt"
	"testing"

	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/syserr"
)

// reachErrors tries each way a socket of another type reaches server: a
// datagram socket's connect and send, and a stream or seqpacket socket's
// connect, of the types other than server's own. It returns each attempt's
// error by name.
func reachErrors(ctx context.Context, server BoundEndpoint, stype linux.SockType) map[string]*syserr.Error {
	errs := make(map[string]*syserr.Error)
	if stype != linux.SOCK_DGRAM {
		d := NewConnectionless(ctx)
		errs["dgram connect"] = d.Connect(ctx, server)
		_, notify, err := d.SendMsg(ctx, [][]byte{[]byte("x")}, ControlMessages{}, server)
		if notify != nil {
			notify()
		}
		errs["dgram send"] = err
		d.Close(ctx)
	}
	for _, ct := range []linux.SockType{linux.SOCK_STREAM, linux.SOCK_SEQPACKET} {
		if ct == stype {
			continue
		}
		c := NewConnectioned(ctx, ct, &liveForkTestIDProvider{next: 1000})
		errs[fmt.Sprintf("type %d connect", ct)] = c.Connect(ctx, server)
		c.Close(ctx)
	}
	return errs
}

// A socket that reaches a bound socket of another type fails with EPROTOTYPE
// while that socket lives, and with ECONNREFUSED once it closed, as Linux's
// unix_find_other() fails it.
func TestReachSocketOfAnotherType(t *testing.T) {
	for _, tc := range []struct {
		stype  linux.SockType
		listen bool
	}{
		{linux.SOCK_DGRAM, false},
		{linux.SOCK_STREAM, false},
		{linux.SOCK_STREAM, true},
		{linux.SOCK_SEQPACKET, true},
	} {
		name := fmt.Sprintf("type %d listening %t", tc.stype, tc.listen)
		ctx := context.Background()
		var server Endpoint
		if tc.stype == linux.SOCK_DGRAM {
			server = NewConnectionless(ctx)
		} else {
			server = NewConnectioned(ctx, tc.stype, &liveForkTestIDProvider{})
		}
		if err := server.Bind(Address{Addr: "server"}); err != nil {
			t.Fatalf("%s: Bind: %v", name, err)
		}
		if tc.listen {
			if err := server.Listen(ctx, 4); err != nil {
				t.Fatalf("%s: Listen: %v", name, err)
			}
		}
		bound := server.(BoundEndpoint)
		for what, err := range reachErrors(ctx, bound, tc.stype) {
			if err != syserr.ErrWrongProtocolForSocket {
				t.Errorf("%s: %s while it lives: got %v, want %v", name, what, err, syserr.ErrWrongProtocolForSocket)
			}
		}
		server.Close(ctx)
		for what, err := range reachErrors(ctx, bound, tc.stype) {
			if err != syserr.ErrConnectionRefused {
				t.Errorf("%s: %s after it closed: got %v, want %v", name, what, err, syserr.ErrConnectionRefused)
			}
		}
	}
}

// A datagram socket's send to a datagram socket that closed is refused, as
// its connect is, rather than failing as an invalid argument.
func TestSendToClosedDatagramSocket(t *testing.T) {
	ctx := context.Background()
	r := NewConnectionless(ctx)
	if err := r.Bind(Address{Addr: "receiver"}); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	rb := r.(BoundEndpoint)
	r.Close(ctx)
	s := NewConnectionless(ctx)
	defer s.Close(ctx)
	if _, _, err := s.SendMsg(ctx, [][]byte{[]byte("x")}, ControlMessages{}, rb); err != syserr.ErrConnectionRefused {
		t.Errorf("SendMsg: got %v, want %v", err, syserr.ErrConnectionRefused)
	}
	if err := s.Connect(ctx, rb); err != syserr.ErrConnectionRefused {
		t.Errorf("Connect: got %v, want %v", err, syserr.ErrConnectionRefused)
	}
}
