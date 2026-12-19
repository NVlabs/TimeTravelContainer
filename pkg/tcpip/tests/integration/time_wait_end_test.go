// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package time_wait_end_test

import (
	"testing"
	"time"

	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/link/loopback"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/waiter"
)

var localhost = tcpip.AddrFrom4([4]byte{127, 0, 0, 1})

// newStack returns a stack with a loopback interface at 127.0.0.1.
func newStack(t *testing.T) *stack.Stack {
	t.Helper()
	s := stack.New(stack.Options{
		NetworkProtocols:   []stack.NetworkProtocolFactory{ipv4.NewProtocol},
		TransportProtocols: []stack.TransportProtocolFactory{tcp.NewProtocol},
	})
	t.Cleanup(s.Destroy)
	const nicID = 1
	if err := s.CreateNIC(nicID, loopback.New()); err != nil {
		t.Fatalf("CreateNIC: %s", err)
	}
	addr := tcpip.ProtocolAddress{
		Protocol:          header.IPv4ProtocolNumber,
		AddressWithPrefix: localhost.WithPrefix(),
	}
	addr.AddressWithPrefix.PrefixLen = 8
	if err := s.AddProtocolAddress(nicID, addr, stack.AddressProperties{}); err != nil {
		t.Fatalf("AddProtocolAddress: %s", err)
	}
	s.SetRouteTable([]tcpip.Route{{Destination: header.IPv4EmptySubnet, NIC: nicID}})
	return s
}

// registered returns true if s holds ep.
func registered(s *stack.Stack, ep *tcp.Endpoint) bool {
	for _, e := range s.RegisteredEndpoints() {
		if e == stack.TransportEndpoint(ep) {
			return true
		}
	}
	return false
}

// EndTimeWait ends the TIME-WAIT state of a connection closed by its side
// first, which its timer would end after 60 s, at once: the endpoint closes,
// its stack no longer holds it, and its port is free. It ends nothing in
// another state.
func TestEndTimeWait(t *testing.T) {
	s := newStack(t)

	var lwq waiter.Queue
	we, ch := waiter.NewChannelEntry(waiter.ReadableEvents)
	lwq.EventRegister(&we)
	defer lwq.EventUnregister(&we)
	listener, err := s.NewEndpoint(tcp.ProtocolNumber, ipv4.ProtocolNumber, &lwq)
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
	if err := client.Connect(tcpip.FullAddress{Addr: localhost, Port: 80}); err != nil {
		if _, ok := err.(*tcpip.ErrConnectStarted); !ok {
			t.Fatalf("Connect: %s", err)
		}
	}
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatal("no connection to accept after 10 s")
	}
	server, _, err := listener.Accept(nil)
	if err != nil {
		t.Fatalf("Accept: %s", err)
	}
	clientAddr, err := client.GetLocalAddress()
	if err != nil {
		t.Fatalf("GetLocalAddress: %s", err)
	}

	// The client closes first, then the server: the client's side waits in
	// TIME-WAIT.
	ep := client.(*tcp.Endpoint)
	client.Close()
	server.Close()
	for deadline := time.Now().Add(10 * time.Second); ep.EndpointState() != tcp.StateTimeWait; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the client's side is in state %s after 10 s; want TIME-WAIT", ep.EndpointState())
		}
	}
	if !registered(s, ep) {
		t.Fatal("the stack does not hold the connection in TIME-WAIT")
	}
	var bwq waiter.Queue
	binder, err := s.NewEndpoint(tcp.ProtocolNumber, ipv4.ProtocolNumber, &bwq)
	if err != nil {
		t.Fatalf("NewEndpoint: %s", err)
	}
	defer binder.Close()
	if err := binder.Bind(clientAddr); err == nil {
		t.Fatalf("bound to %v, the port of a connection in TIME-WAIT", clientAddr)
	}

	if listener.(*tcp.Endpoint).EndTimeWait() {
		t.Error("EndTimeWait ended a listener's TIME-WAIT")
	}
	if !ep.EndTimeWait() {
		t.Fatal("EndTimeWait ended no TIME-WAIT")
	}
	if got := ep.EndpointState(); got != tcp.StateClose {
		t.Errorf("the client's side is in state %s once its TIME-WAIT ended; want CLOSED", got)
	}
	if registered(s, ep) {
		t.Error("the stack still holds the connection whose TIME-WAIT ended")
	}
	if err := binder.Bind(clientAddr); err != nil {
		t.Errorf("Bind to %v, the port of the connection whose TIME-WAIT ended: %s", clientAddr, err)
	}
	if ep.EndTimeWait() {
		t.Error("EndTimeWait ended a TIME-WAIT twice")
	}
}
