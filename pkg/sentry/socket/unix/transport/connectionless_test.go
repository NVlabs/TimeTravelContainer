// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package transport

import (
	"testing"

	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/syserr"
	"gvisor.dev/gvisor/pkg/waiter"
)

// fillQueue sends datagrams from s to r until one would block.
func fillQueue(t *testing.T, ctx context.Context, s Endpoint, to BoundEndpoint) {
	t.Helper()
	data := [][]byte{make([]byte, 1024)}
	for i := 0; i < 100000; i++ {
		_, notify, err := s.SendMsg(ctx, data, ControlMessages{}, to)
		if notify != nil {
			notify()
		}
		if err == syserr.ErrWouldBlock {
			return
		}
		if err != nil {
			t.Fatalf("SendMsg: %v", err)
		}
	}
	t.Fatal("the receive queue never filled")
}

// drainQueue receives every datagram queued at r, calling the notifications
// that the socket layer would.
func drainQueue(t *testing.T, ctx context.Context, r Endpoint) {
	t.Helper()
	buf := [][]byte{make([]byte, 2048)}
	for {
		_, notify, err := r.RecvMsg(ctx, buf, RecvArgs{})
		if notify != nil {
			notify()
		}
		if err == syserr.ErrWouldBlock {
			return
		}
		if err != nil {
			t.Fatalf("RecvMsg: %v", err)
		}
	}
}

// A datagram socket waiting for room in a full receive queue, connected to
// it or sending to its address, is woken once the receiver reads, and once
// for that wait, not at each read after.
func TestDatagramSenderWokenByReceive(t *testing.T) {
	for _, connected := range []bool{false, true} {
		ctx := context.Background()
		r := NewConnectionless(ctx)
		defer r.Close(ctx)
		if err := r.Bind(Address{Addr: "receiver"}); err != nil {
			t.Fatalf("Bind: %v", err)
		}
		rb := r.(BoundEndpoint)
		s := NewConnectionless(ctx)
		defer s.Close(ctx)
		var to BoundEndpoint
		if connected {
			if err := s.Connect(ctx, rb); err != nil {
				t.Fatalf("Connect: %v", err)
			}
		} else {
			to = rb
		}
		if s.Readiness(waiter.WritableEvents) == 0 {
			t.Errorf("connected=%t: a sender with room is not writable", connected)
		}
		fillQueue(t, ctx, s, to)
		if got := s.Readiness(waiter.WritableEvents); got != 0 {
			t.Errorf("connected=%t: a sender to a full queue is writable (%#x)", connected, got)
		}

		woken := 0
		e := waiter.NewFunctionEntry(waiter.WritableEvents, func(waiter.EventMask) { woken++ })
		if err := s.EventRegister(&e); err != nil {
			t.Fatalf("EventRegister: %v", err)
		}
		drainQueue(t, ctx, r)
		if woken != 1 {
			t.Errorf("connected=%t: the sender was woken %d times by the receiver's reads, want 1", connected, woken)
		}
		if s.Readiness(waiter.WritableEvents) == 0 {
			t.Errorf("connected=%t: the sender is not writable after the receiver read", connected)
		}
		// Reads that leave the queue with room do not wake it again.
		data := [][]byte{make([]byte, 1024)}
		for i := 0; i < 3; i++ {
			if _, _, err := s.SendMsg(ctx, data, ControlMessages{}, to); err != nil {
				t.Fatalf("SendMsg: %v", err)
			}
		}
		drainQueue(t, ctx, r)
		if woken != 1 {
			t.Errorf("connected=%t: the sender was woken %d times, want 1", connected, woken)
		}
		s.EventUnregister(&e)
	}
}

// Every sender waiting for the same queue is woken.
func TestDatagramSendersWokenByReceive(t *testing.T) {
	ctx := context.Background()
	r := NewConnectionless(ctx)
	defer r.Close(ctx)
	if err := r.Bind(Address{Addr: "receiver"}); err != nil {
		t.Fatalf("Bind: %v", err)
	}
	rb := r.(BoundEndpoint)
	const senders = 3
	var woken [senders]int
	for i := 0; i < senders; i++ {
		s := NewConnectionless(ctx)
		defer s.Close(ctx)
		if i == 0 {
			fillQueue(t, ctx, s, rb)
		} else {
			// The queue is full: this one's first send finds it so.
			data := [][]byte{make([]byte, 1024)}
			if _, _, err := s.SendMsg(ctx, data, ControlMessages{}, rb); err != syserr.ErrWouldBlock {
				t.Fatalf("SendMsg into a full queue: got %v, want %v", err, syserr.ErrWouldBlock)
			}
		}
		i := i
		e := waiter.NewFunctionEntry(waiter.WritableEvents, func(waiter.EventMask) { woken[i]++ })
		if err := s.EventRegister(&e); err != nil {
			t.Fatalf("EventRegister: %v", err)
		}
		defer s.EventUnregister(&e)
	}
	drainQueue(t, ctx, r)
	for i, n := range woken {
		if n != 1 {
			t.Errorf("sender %d was woken %d times, want 1", i, n)
		}
	}
}
