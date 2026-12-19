// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package buffer_charge_test

import (
	"bytes"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"gvisor.dev/gvisor/pkg/bufcharge"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/link/loopback"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"
	"gvisor.dev/gvisor/pkg/waiter"
)

// counter is a bufcharge.Accounter that counts what it holds.
type counter struct {
	held atomic.Int64
}

func (c *counter) HoldKernelBytes(n int64)    { c.held.Add(n) }
func (c *counter) ReleaseKernelBytes(n int64) { c.held.Add(-n) }

// waitFor waits until cond holds, for up to 10 seconds.
func waitFor(t *testing.T, what string, a *counter, cond func(held int64) bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; {
		held := a.held.Load()
		if cond(held) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: the buffers hold %d bytes", what, held)
		}
		time.Sleep(time.Millisecond)
	}
}

// newStack returns a stack whose endpoints count with a.
func newStack(t *testing.T, a bufcharge.Accounter) *stack.Stack {
	t.Helper()
	s := stack.New(stack.Options{
		NetworkProtocols:   []stack.NetworkProtocolFactory{ipv4.NewProtocol},
		TransportProtocols: []stack.TransportProtocolFactory{tcp.NewProtocol, udp.NewProtocol},
	})
	t.Cleanup(s.Destroy)
	s.SetBufferAccounter(a)
	const nicID = 1
	if err := s.CreateNIC(nicID, loopback.New()); err != nil {
		t.Fatalf("CreateNIC: %s", err)
	}
	addr := tcpip.ProtocolAddress{
		Protocol:          header.IPv4ProtocolNumber,
		AddressWithPrefix: tcpip.AddrFrom4([4]byte{127, 0, 0, 1}).WithPrefix(),
	}
	addr.AddressWithPrefix.PrefixLen = 8
	if err := s.AddProtocolAddress(nicID, addr, stack.AddressProperties{}); err != nil {
		t.Fatalf("AddProtocolAddress: %s", err)
	}
	s.SetRouteTable([]tcpip.Route{{Destination: header.IPv4EmptySubnet, NIC: nicID}})
	return s
}

var localhost = tcpip.AddrFrom4([4]byte{127, 0, 0, 1})

// fill writes to ep until its buffers stay full, and returns how much it
// wrote.
func fill(t *testing.T, ep tcpip.Endpoint) int64 {
	t.Helper()
	chunk := make([]byte, 64<<10)
	var total int64
	// Data in flight may make room again.
	for blocked := 0; blocked < 3; {
		n, err := ep.Write(bytes.NewReader(chunk), tcpip.WriteOptions{})
		total += n
		switch err.(type) {
		case nil:
			blocked = 0
		case *tcpip.ErrWouldBlock:
			blocked++
			time.Sleep(20 * time.Millisecond)
		default:
			t.Fatalf("Write: %s", err)
		}
	}
	return total
}

// drain reads n bytes from ep.
func drain(t *testing.T, ep tcpip.Endpoint, n int64) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for n > 0 {
		res, err := ep.Read(io.Discard, tcpip.ReadOptions{})
		if err != nil {
			if _, ok := err.(*tcpip.ErrWouldBlock); !ok {
				t.Fatalf("Read: %s", err)
			}
			if time.Now().After(deadline) {
				t.Fatalf("Read: %d bytes still unread", n)
			}
			time.Sleep(time.Millisecond)
			continue
		}
		n -= int64(res.Count)
	}
}

// The data that a TCP connection holds in its send and receive buffers counts
// with its stack's bufcharge.Accounter until it is read or the connection
// closes.
func TestTCPBuffersCount(t *testing.T) {
	a := &counter{}
	s := newStack(t, a)

	var wq waiter.Queue
	we, ch := waiter.NewChannelEntry(waiter.ReadableEvents)
	wq.EventRegister(&we)
	defer wq.EventUnregister(&we)
	listener, err := s.NewEndpoint(tcp.ProtocolNumber, ipv4.ProtocolNumber, &wq)
	if err != nil {
		t.Fatalf("NewEndpoint: %s", err)
	}
	defer listener.Close()
	if err := listener.Bind(tcpip.FullAddress{Addr: localhost, Port: 80}); err != nil {
		t.Fatalf("Bind: %s", err)
	}
	if err := listener.Listen(1); err != nil {
		t.Fatalf("Listen: %s", err)
	}
	var cwq waiter.Queue
	client, err := s.NewEndpoint(tcp.ProtocolNumber, ipv4.ProtocolNumber, &cwq)
	if err != nil {
		t.Fatalf("NewEndpoint: %s", err)
	}
	defer client.Close()
	client.SocketOptions().SetSendBufferSize(1<<20, true /* notify */)
	if err := client.Connect(tcpip.FullAddress{Addr: localhost, Port: 80}); err != nil {
		if _, ok := err.(*tcpip.ErrConnectStarted); !ok {
			t.Fatalf("Connect: %s", err)
		}
	}
	<-ch
	server, _, err := listener.Accept(nil)
	if err != nil {
		t.Fatalf("Accept: %s", err)
	}
	defer server.Close()
	server.SocketOptions().SetReceiveBufferSize(1<<20, true /* notify */)

	// Both buffers fill, with more than a batch each: what the client has
	// not had acknowledged, and what the server has not read, which counts
	// its segments' memory, no less than their data.
	written := fill(t, client)
	if written < 1<<20 {
		t.Fatalf("filled with %d bytes, want at least 1 MiB", written)
	}
	waitFor(t, "filled", a, func(held int64) bool { return held >= written-2*bufcharge.Batch })

	// Read, nothing stays counted.
	drain(t, server, written)
	waitFor(t, "all read", a, func(held int64) bool { return held == 0 })

	// Filled again, then closed with unread data, nothing stays counted.
	written = fill(t, client)
	waitFor(t, "filled again", a, func(held int64) bool { return held >= written-2*bufcharge.Batch })
	server.Close()
	client.Close()
	waitFor(t, "closed", a, func(held int64) bool { return held == 0 })
}

// udpPair returns a UDP endpoint of s that receives the datagrams of 8 KiB
// that send sends it.
func udpPair(t *testing.T, s *stack.Stack) (receiver tcpip.Endpoint, send func(count int)) {
	t.Helper()
	var rwq, swq waiter.Queue
	receiver, err := s.NewEndpoint(udp.ProtocolNumber, ipv4.ProtocolNumber, &rwq)
	if err != nil {
		t.Fatalf("NewEndpoint: %s", err)
	}
	t.Cleanup(receiver.Close)
	receiver.SocketOptions().SetReceiveBufferSize(1<<20, true /* notify */)
	if err := receiver.Bind(tcpip.FullAddress{Addr: localhost, Port: 53}); err != nil {
		t.Fatalf("Bind: %s", err)
	}
	sender, err := s.NewEndpoint(udp.ProtocolNumber, ipv4.ProtocolNumber, &swq)
	if err != nil {
		t.Fatalf("NewEndpoint: %s", err)
	}
	t.Cleanup(sender.Close)
	to := tcpip.FullAddress{Addr: localhost, Port: 53}
	return receiver, func(count int) {
		t.Helper()
		for i := 0; i < count; i++ {
			if _, err := sender.Write(bytes.NewReader(make([]byte, 8<<10)), tcpip.WriteOptions{To: &to}); err != nil {
				t.Fatalf("Write: %s", err)
			}
		}
	}
}

const datagrams = 32

// The datagrams that a UDP endpoint holds unread count with its stack's
// bufcharge.Accounter until they are read or the endpoint closes.
func TestUDPBuffersCount(t *testing.T) {
	a := &counter{}
	receiver, send := udpPair(t, newStack(t, a))
	send(datagrams)
	waitFor(t, "sent", a, func(held int64) bool { return held >= datagrams*8<<10-bufcharge.Batch })
	for i := 0; i < datagrams; i++ {
		if _, err := receiver.Read(io.Discard, tcpip.ReadOptions{}); err != nil {
			t.Fatalf("Read: %s", err)
		}
	}
	waitFor(t, "all read", a, func(held int64) bool { return held == 0 })
	send(datagrams)
	waitFor(t, "sent again", a, func(held int64) bool { return held >= datagrams*8<<10-bufcharge.Batch })
	receiver.Close()
	waitFor(t, "closed", a, func(held int64) bool { return held == 0 })
}

// Each stack's endpoints count with its own bufcharge.Accounter, as each
// kernel's stacks count against their kernel's limit, or with none.
func TestStacksCountWithTheirOwn(t *testing.T) {
	first, second := &counter{}, &counter{}
	_, sendFirst := udpPair(t, newStack(t, first))
	_, sendSecond := udpPair(t, newStack(t, second))
	_, sendNone := udpPair(t, newStack(t, nil))
	sendFirst(datagrams)
	waitFor(t, "sent on the first stack", first, func(held int64) bool { return held >= datagrams*8<<10-bufcharge.Batch })
	// Loopback delivers a datagram before its send returns.
	held := first.held.Load()
	sendNone(datagrams)
	sendSecond(datagrams / 2)
	waitFor(t, "sent on the second stack", second, func(held int64) bool { return held >= datagrams/2*8<<10-bufcharge.Batch })
	if got := first.held.Load(); got != held {
		t.Errorf("the first stack's accounter holds %d bytes after the other stacks' sends, want %d as before", got, held)
	}
	if got := second.held.Load(); got >= datagrams*8<<10 {
		t.Errorf("the second stack's accounter holds %d bytes, want less than the %d that the stack without one holds", got, datagrams*8<<10)
	}
}
