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
	"math/bits"

	"gvisor.dev/gvisor/pkg/atomicbitops"
	"gvisor.dev/gvisor/pkg/bufcharge"
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/sentry/pgalloc"
	"gvisor.dev/gvisor/pkg/sync"
	"gvisor.dev/gvisor/pkg/syserr"
	"gvisor.dev/gvisor/pkg/waiter"
)

// A queued message's data is in a buffer from a pool, as processes pass
// messages over unix sockets as fast as they make system calls, and a buffer
// allocated for each made the garbage collector most of the Sentry's CPU when
// two processes passed 16 KiB back and forth. The receiver that reads a
// message whole returns its buffer to the pool (putMessageBuf). A message
// that the queue drops unread, or that a restore made, leaves its buffer to
// the collector.
//
// The pools hold buffers of four sizes in each doubling from 256 bytes to 256
// KiB, so a message's buffer is less than a quarter larger than it; messages
// of other sizes get buffers of their own.
const (
	messageBufMinShift       = 8
	messageBufMaxShift       = 18
	messageBufClassesPerStep = 4
)

var messageBufPools [(messageBufMaxShift - messageBufMinShift) * messageBufClassesPerStep]sync.Pool

// messageBufClass returns the index and size of the smallest pooled buffers
// that hold n bytes, or ok false if none do.
func messageBufClass(n int) (class, size int, ok bool) {
	if n <= 1<<messageBufMinShift || n > 1<<messageBufMaxShift {
		return 0, 0, false
	}
	// 2^(k-1) < n <= 2^k, in messageBufClassesPerStep steps.
	k := bits.Len(uint(n - 1))
	base := 1 << (k - 1)
	step := base / messageBufClassesPerStep
	i := (n - base + step - 1) / step
	return (k-1-messageBufMinShift)*messageBufClassesPerStep + i - 1, base + i*step, true
}

// getMessageBuf returns a buffer of n bytes for a message's data. Its bytes
// are not zeroed.
func getMessageBuf(n int) []byte {
	class, size, ok := messageBufClass(n)
	if !ok {
		return make([]byte, n)
	}
	if b, _ := messageBufPools[class].Get().(*[]byte); b != nil {
		return (*b)[:n]
	}
	return make([]byte, n, size)
}

// putMessageBuf returns b, a message's buffer that nothing refers to any
// more, to its pool.
func putMessageBuf(b []byte) {
	class, size, ok := messageBufClass(cap(b))
	if !ok || size != cap(b) {
		return
	}
	b = b[:size]
	messageBufPools[class].Put(&b)
}

// queue is a buffer queue.
//
// +stateify savable
type queue struct {
	queueRefs

	// readerWaiters and writerWaiters route this queue's wakeups; nothing
	// registers here directly. They alias the WaitQueues of the endpoints
	// this queue affects: gaining data or closing wakes readerWaiters (the
	// endpoint that reads from this queue), freeing space wakes
	// writerWaiters (the endpoint that writes into it — or an unwatched
	// placeholder on connectionless sockets, which have no fixed writer).
	readerWaiters *waiter.Queue
	writerWaiters *waiter.Queue

	mu       queueMutex `state:"nosave"`
	closed   atomicbitops.Bool
	unread   bool
	used     int64
	limit    int64
	dataList messageList

	// charge counts used against the commit limit of the MemoryFile of its
	// senders' kernel; see package bufcharge. It is protected by mu.
	charge bufcharge.Charge `state:"nosave"`
}

// Close closes q for reading and writing. It is immediately not writable and
// will become unreadable when no more data is pending.
//
// Both the read and write queues must be notified after closing:
// q.readerWaiters.Notify(waiter.ReadableEvents)
// q.writerWaiters.Notify(waiter.WritableEvents)
func (q *queue) Close() {
	q.mu.Lock()
	q.closed.Store(true)
	q.mu.Unlock()
}

func (q *queue) isClosed() bool {
	return q.closed.Load()
}

// Reset empties the queue and Releases all of the Entries.
//
// Both the read and write queues must be notified after resetting:
// q.readerWaiters.Notify(waiter.ReadableEvents)
// q.writerWaiters.Notify(waiter.WritableEvents)
func (q *queue) Reset(ctx context.Context) {
	q.mu.Lock()
	dataList := q.dataList
	q.dataList.Reset()
	q.used = 0
	q.charge.Clear()
	q.mu.Unlock()

	for cur := dataList.Front(); cur != nil; cur = cur.Next() {
		cur.Release(ctx)
	}
}

// DecRef implements RefCounter.DecRef.
func (q *queue) DecRef(ctx context.Context) {
	q.queueRefs.DecRef(func() {
		// We don't need to notify after resetting because no one cares about
		// this queue after all references have been dropped.
		q.Reset(ctx)
	})
}

// IsReadable determines if q is currently readable.
func (q *queue) IsReadable() bool {
	q.mu.Lock()
	defer q.mu.Unlock()

	return q.closed.RacyLoad() || q.dataList.Front() != nil
}

// bufWritable returns true if there is space for writing.
//
// N.B. Linux only considers a unix socket "writable" if >75% of the buffer is
// free.
//
// See net/unix/af_unix.c:unix_writeable.
func (q *queue) bufWritable() bool {
	return 4*q.used < q.limit
}

// IsWritable determines if q is currently writable.
func (q *queue) IsWritable() bool {
	q.mu.Lock()
	defer q.mu.Unlock()

	return q.closed.RacyLoad() || q.bufWritable()
}

// Enqueue adds an entry to the data queue if room is available.
//
// If discardEmpty is true and there are zero bytes of data, the packet is
// dropped.
//
// If truncate is true, Enqueue may truncate the message before enqueuing it.
// Otherwise, the entire message must fit. If l is less than the size of data,
// err indicates why.
//
// Ownership of c.Rights transfers to the queue if and only if the message is
// consumed: either enqueued, which includes a truncated write returning a
// non-zero l along with syserr.ErrWouldBlock, or dropped on account of
// discardEmpty, in which case the rights are released here. Whenever Enqueue
// instead bails out early with an error and l == 0, the caller retains
// ownership of c.Rights and remains responsible for releasing them.
//
// If notify is true, readerWaiters.Notify must be called:
// q.readerWaiters.Notify(waiter.ReadableEvents)
func (q *queue) Enqueue(ctx context.Context, data [][]byte, c ControlMessages, from Address, discardEmpty bool, truncate bool) (l int64, notify bool, err *syserr.Error) {
	q.mu.Lock()

	if q.closed.RacyLoad() {
		q.mu.Unlock()
		return 0, false, syserr.ErrClosedForSend
	}

	for _, d := range data {
		l += int64(len(d))
	}
	if discardEmpty && l == 0 {
		q.mu.Unlock()
		c.Release(ctx)
		return 0, false, nil
	}

	free := q.limit - q.used

	if l > free && truncate {
		if free <= 0 {
			// Message can't fit right now.
			q.mu.Unlock()
			return 0, false, syserr.ErrWouldBlock
		}

		l = free
		err = syserr.ErrWouldBlock
	}

	if l > q.limit {
		// Message is too big to ever fit.
		q.mu.Unlock()
		return 0, false, syserr.ErrMessageTooLong
	}

	if l > free {
		// Message can't fit right now, and could not be truncated.
		q.mu.Unlock()
		return 0, false, syserr.ErrWouldBlock
	}

	// Aggregate l bytes of data, which fill v whole. This will truncate the
	// data if l is less than the total bytes held in data.
	v := getMessageBuf(int(l))
	for i, b := 0, v; i < len(data) && len(b) > 0; i++ {
		n := copy(b, data[i])
		b = b[n:]
	}

	notify = true
	q.used += l
	q.charge.Add(pgalloc.BufferAccounterFromContext(ctx), l)
	if c.Rights != nil {
		// `c` is passed by value, but `c.Rights` is an interface over a
		// pointer pointing to the same `RightsControlMessage` implementation
		// (e.g. `*RightsFiles`) regardless of `c` being passed by value.
		// Here we empty that underlying shared `RightsControlMessage`
		// implementation and allocate a new one specifically so that we can
		// queue it as such with the queued `ControlMessages` being the only
		// one that has it.
		c.Rights = c.Rights.TransferRights()
	}
	q.dataList.PushBack(&message{
		Data:    v,
		Control: c,
		Address: from,
	})

	q.mu.Unlock()

	return l, notify, err
}

// Dequeue removes the first entry in the data queue, if one exists.
//
// If notify is true, writerWaiters.Notify must be called:
// q.writerWaiters.Notify(waiter.WritableEvents)
func (q *queue) Dequeue() (e *message, notify bool, err *syserr.Error) {
	q.mu.Lock()

	if q.dataList.Front() == nil {
		err := syserr.ErrWouldBlock
		if q.closed.RacyLoad() {
			err = syserr.ErrClosedForReceive
			if q.unread {
				err = syserr.ErrConnectionReset
			}
		}
		q.mu.Unlock()

		return nil, false, err
	}

	e = q.dataList.Front()
	q.dataList.Remove(e)
	q.used -= e.Length()
	q.charge.Sub(e.Length())

	notify = q.bufWritable()

	q.mu.Unlock()

	return e, notify, nil
}

// PeekInto copies the data of the first entry in the data queue, if one
// exists, into data, and returns the bytes it copied, the entry's length, a
// clone of its control messages and its address. It copies with q.mu held:
// once q.mu is released the entry may be dequeued, and its buffer reused for
// another message.
func (q *queue) PeekInto(data [][]byte) (copied, msgLen int64, c ControlMessages, from Address, err *syserr.Error) {
	q.mu.Lock()
	defer q.mu.Unlock()

	if q.dataList.Front() == nil {
		err := syserr.ErrWouldBlock
		if q.closed.RacyLoad() {
			if err = syserr.ErrClosedForReceive; q.unread {
				err = syserr.ErrConnectionReset
			}
		}
		return 0, 0, ControlMessages{}, Address{}, err
	}

	m := q.dataList.Front()
	return copyMessageData(data, m.Data), m.Length(), m.Control.Clone(), m.Address, nil
}

// copyMessageData copies src into data, in order, as much as data holds.
func copyMessageData(data [][]byte, src []byte) int64 {
	var copied int64
	for i := 0; i < len(data) && len(src) > 0; i++ {
		n := copy(data[i], src)
		copied += int64(n)
		src = src[n:]
	}
	return copied
}

// QueuedSize returns the number of bytes currently in the queue, that is, the
// number of readable bytes.
func (q *queue) QueuedSize() int64 {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.used
}

// MaxQueueSize returns the maximum number of bytes storable in the queue.
func (q *queue) MaxQueueSize() int64 {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.limit
}

// SetMaxQueueSize sets the maximum number of bytes storable in the queue.
func (q *queue) SetMaxQueueSize(v int64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.limit = v
}

// CloseUnread sets flag to indicate that the peer is closed (not shutdown)
// with unread data. So if read on this queue shall return ECONNRESET error.
func (q *queue) CloseUnread() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.unread = true
}
