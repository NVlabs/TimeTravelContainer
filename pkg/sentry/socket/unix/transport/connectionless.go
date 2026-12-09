// Copyright 2018 The gVisor Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package transport

import (
	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/atomicbitops"
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/syserr"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/waiter"
)

// connectionlessEndpoint is a unix endpoint for unix sockets that support operating in
// a connectionless fashion.
//
// Specifically, this means datagram unix sockets not created with
// socketpair(2).
//
// +stateify savable
type connectionlessEndpoint struct {
	baseEndpoint

	// peerWake wakes the endpoint's waiters when the last full receive
	// queue that one of its sends found gains room.
	//
	// peerWake is protected by baseEndpoint.mu.
	peerWake peerWake
}

// peerWake relays the wakeups of another socket's full receive queue to a
// datagram socket waiting to send into it, as Linux's
// unix_dgram_peer_wake_me() does. A connectionless receive queue is shared
// by every socket sending into it, so its writerWaiters are no sender's own:
// without the relay, a sender blocked in sendmsg(2), or waiting in poll(2)
// or epoll for room, would not learn that the receiver read.
//
// The relay stays registered with its target until a send finds another
// queue full or the endpoint closes, since Notify cannot unregister the entry
// it notifies; it wakes the endpoint once each time it is armed, not at every
// read that leaves the queue with room.
//
// +stateify savable
type peerWake struct {
	// entry is registered with target.writerWaiters while target is set.
	entry waiter.Entry

	// ep is the endpoint whose waiters a wakeup of target wakes. It is set
	// before entry is first registered, and never changes.
	ep *connectionlessEndpoint

	// target is the receive queue that the endpoint's last send found
	// full, or nil. The relay holds no reference on it.
	target *queue

	// woken is true if the relay woke ep since it was last armed.
	woken atomicbitops.Bool
}

// NotifyEvent implements waiter.EventListener.NotifyEvent.
func (w *peerWake) NotifyEvent(waiter.EventMask) {
	if w.woken.Swap(true) {
		return
	}
	w.ep.WaitQueue.Notify(waiter.WritableEvents)
}

// armPeerWakeLocked has the endpoint's waiters woken when q, a full receive
// queue that it sends into, gains room.
//
// Preconditions: e.mu is locked.
func (e *connectionlessEndpoint) armPeerWakeLocked(q *queue) {
	w := &e.peerWake
	w.woken.Store(false)
	if w.target == q {
		return
	}
	w.disarm()
	w.ep = e
	w.entry.Init(w, waiter.WritableEvents)
	w.target = q
	q.writerWaiters.EventRegister(&w.entry)
}

// disarm unregisters the relay.
//
// Preconditions: The owning endpoint's mu is locked.
func (w *peerWake) disarm() {
	if w.target != nil {
		w.target.writerWaiters.EventUnregister(&w.entry)
		w.target = nil
	}
}

// armPeerWakeForLocked arms the relay for the queue that s, a Sender into
// another socket's receive queue, sends into. Senders into host sockets
// have no queue here; their waiters are not woken.
//
// Preconditions: e.mu is locked.
func (e *connectionlessEndpoint) armPeerWakeForLocked(s Sender) {
	if qs, ok := s.(*queueSender); ok {
		e.armPeerWakeLocked(qs.writeQueue)
	}
}

var (
	_ = BoundEndpoint((*connectionlessEndpoint)(nil))
	_ = Endpoint((*connectionlessEndpoint)(nil))
)

// NewConnectionless creates a new unbound dgram endpoint.
func NewConnectionless(ctx context.Context) Endpoint {
	ep := &connectionlessEndpoint{baseEndpoint: baseEndpoint{WaitQueue: &waiter.Queue{}}}
	q := queue{readerWaiters: ep.WaitQueue, writerWaiters: &waiter.Queue{}, limit: defaultBufferSize}
	q.InitRefs()
	ep.receiver = &queueReceiver{readQueue: &q}
	ep.ops.InitHandler(ep, &stackHandler{}, getSendBufferLimits, getReceiveBufferLimits)
	ep.ops.SetSendBufferSize(defaultBufferSize, false /* notify */)
	ep.ops.SetReceiveBufferSize(defaultBufferSize, false /* notify */)
	return ep
}

// isBound returns true iff the endpoint is bound.
func (e *connectionlessEndpoint) isBound() bool {
	return e.path != ""
}

// Close puts the endpoint in a closed state and frees all resources associated
// with it.
func (e *connectionlessEndpoint) Close(ctx context.Context) {
	e.Lock()
	e.peerWake.disarm()
	peer := e.peer
	e.peer = nil

	if e.isBound() {
		e.path = ""
	}

	e.receiver.CloseRecv()
	r := e.receiver
	e.receiver = nil
	e.Unlock()

	if peer != nil {
		peer.Release(ctx)
	}
	r.NotifyStateChange()
	r.Release(ctx)
}

// BidirectionalConnect implements BoundEndpoint.BidirectionalConnect. A
// stream or seqpacket socket cannot connect to a datagram socket: Linux's
// unix_find_other() fails it with EPROTOTYPE while the datagram socket lives
// at the address, and with ECONNREFUSED once it closed.
func (e *connectionlessEndpoint) BidirectionalConnect(ctx context.Context, ce ConnectingEndpoint, returnConnect func(Receiver, Sender)) *syserr.Error {
	e.Lock()
	live := e.isBound()
	e.Unlock()
	if t := ce.Type(); live && (t == linux.SOCK_STREAM || t == linux.SOCK_SEQPACKET) {
		return syserr.ErrWrongProtocolForSocket
	}
	return syserr.ErrConnectionRefused
}

// UnidirectionalConnect implements BoundEndpoint.UnidirectionalConnect.
func (e *connectionlessEndpoint) UnidirectionalConnect(ctx context.Context) (Sender, *syserr.Error) {
	e.Lock()
	r := e.receiver
	e.Unlock()
	if r == nil {
		return nil, syserr.ErrConnectionRefused
	}
	q := r.(*queueReceiver).readQueue
	if !q.TryIncRef() {
		return nil, syserr.ErrConnectionRefused
	}
	return &queueSender{
		endpoint:   e,
		writeQueue: q,
	}, nil
}

// SendMsg writes data and a control message to the specified endpoint.
// This method does not block if the data cannot be written.
func (e *connectionlessEndpoint) SendMsg(ctx context.Context, data [][]byte, c ControlMessages, to BoundEndpoint) (int64, func(), *syserr.Error) {
	if to == nil {
		n, notify, err := e.baseEndpoint.SendMsg(ctx, data, c, nil)
		if err == syserr.ErrWouldBlock {
			// The queue may have gained room since; a sender waiting for
			// it retries the send after it registers to be woken, as the
			// socket layer's blocking sends do.
			e.Lock()
			if e.peer != nil {
				e.armPeerWakeForLocked(e.peer)
			}
			e.Unlock()
		}
		return n, notify, err
	}

	// Fail as connect(2) to the address would: ECONNREFUSED if its socket
	// closed, EPROTOTYPE if it is not a datagram socket (it was EINVAL).
	peer, err := to.UnidirectionalConnect(ctx)
	if err != nil {
		return 0, nil, err
	}
	defer peer.Release(ctx)

	e.Lock()
	if e.sendShutdown {
		e.Unlock()
		return 0, nil, syserr.ErrClosedForSend
	}
	n, notify, err := peer.Send(ctx, data, c, Address{Addr: e.path})
	if err == syserr.ErrWouldBlock {
		e.armPeerWakeForLocked(peer)
	}
	e.Unlock()

	var notifyFn func()
	if notify {
		notifyFn = peer.NotifyDataReady
	}

	return n, notifyFn, err
}

// Type implements Endpoint.Type.
func (e *connectionlessEndpoint) Type() linux.SockType {
	return linux.SOCK_DGRAM
}

// Connect attempts to connect directly to server.
func (e *connectionlessEndpoint) Connect(ctx context.Context, server BoundEndpoint) *syserr.Error {
	peer, err := server.UnidirectionalConnect(ctx)
	if err != nil {
		return err
	}

	e.Lock()
	if e.peer != nil {
		e.peer.Release(ctx)
	}
	e.peer = peer
	e.Unlock()

	return nil
}

// Shutdown implements Endpoint.Shutdown. The peer of a datagram socket is
// unaffected by the socket shutting down its write side: only local sends
// start failing (see unix_shutdown() in net/unix/af_unix.c).
func (e *connectionlessEndpoint) Shutdown(flags tcpip.ShutdownFlags) *syserr.Error {
	closePeerRead := false
	return e.shutdown(flags, closePeerRead)
}

// Listen starts listening on the connection.
func (*connectionlessEndpoint) Listen(context.Context, int) *syserr.Error {
	return syserr.ErrNotSupported
}

// Accept accepts a new connection.
func (*connectionlessEndpoint) Accept(context.Context, *Address) (Endpoint, *syserr.Error) {
	return nil, syserr.ErrNotSupported
}

func (e *connectionlessEndpoint) PeerCreds() CredentialsControlMessage {
	return nil
}

func (e *connectionlessEndpoint) SetPeerCreds(creds CredentialsControlMessage) {
	// no-op
}

// Bind binds the connection.
//
// For Unix endpoints, this _only sets the address associated with the socket_.
// Work associated with sockets in the filesystem or finding those sockets must
// be done by a higher level.
//
// Bind will fail only if the socket is connected, bound or the passed address
// is invalid (the empty string).
func (e *connectionlessEndpoint) Bind(addr Address) *syserr.Error {
	e.Lock()
	defer e.Unlock()
	if e.isBound() {
		return syserr.ErrAlreadyBound
	}
	if addr.Addr == "" {
		// The empty string is not permitted.
		return syserr.ErrBadLocalAddress
	}

	// Save the bound address.
	e.path = addr.Addr
	return nil
}

// Readiness returns the current readiness of the endpoint. For example, if
// waiter.EventIn is set, the endpoint is immediately readable.
func (e *connectionlessEndpoint) Readiness(mask waiter.EventMask) waiter.EventMask {
	e.Lock()
	defer e.Unlock()

	if e.receiver == nil {
		panic("connectionlessEndpoint.Readiness called with receiver=nil")
	}
	ready := waiter.EventMask(0)
	if mask&waiter.ReadableEvents != 0 && e.receiver.Readable() {
		ready |= waiter.ReadableEvents
	}

	if mask&waiter.WritableEvents != 0 {
		if e.Connected() {
			if e.peer.Writable() {
				ready |= waiter.WritableEvents
			} else {
				// Have the waiters woken when the queue gains room, as
				// Linux's unix_dgram_poll() does, and look again: it may
				// have gained room before the relay was armed.
				e.armPeerWakeForLocked(e.peer)
				if e.peer.Writable() {
					ready |= waiter.WritableEvents
				}
			}
		} else if t := e.peerWake.target; t == nil || t.IsWritable() {
			// An unconnected socket is writable unless the queue that its
			// last send found full still is. Linux's is writable while its
			// own send buffer, which its queued datagrams fill, has room.
			ready |= waiter.WritableEvents
		}
	}

	// Linux reports EPOLLRDHUP if the read side is shut down, and
	// additionally EPOLLHUP if the write side is too (see
	// unix_dgram_poll() in net/unix/af_unix.c). A datagram write shutdown
	// is endpoint-local (sendShutdown): it never closes a queue.
	if mask&(waiter.EventHUp|waiter.EventRdHUp) != 0 && e.receiver.IsRecvClosed() {
		ready |= waiter.EventRdHUp
		if mask&waiter.EventHUp != 0 && e.sendShutdown {
			ready |= waiter.EventHUp
		}
	}

	return ready
}

// State implements socket.Socket.State.
func (e *connectionlessEndpoint) State() uint32 {
	e.Lock()
	defer e.Unlock()

	switch {
	case e.isBound():
		return linux.SS_UNCONNECTED
	case e.Connected():
		return linux.SS_CONNECTING
	default:
		return linux.SS_DISCONNECTING
	}
}

// OnSetSendBufferSize implements tcpip.SocketOptionsHandler.OnSetSendBufferSize.
func (e *connectionlessEndpoint) OnSetSendBufferSize(v int64) (newSz int64) {
	e.Lock()
	defer e.Unlock()
	if e.Connected() {
		return e.baseEndpoint.peer.SetSendBufferSize(v)
	}
	return v
}

// WakeupWriters implements tcpip.SocketOptionsHandler.WakeupWriters.
func (e *connectionlessEndpoint) WakeupWriters() {}
