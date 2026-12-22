// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package transport

import (
	"bytes"
	"encoding/binary"
	"math/rand"
	"sync"
	"sync/atomic"
	"testing"

	"gvisor.dev/gvisor/pkg/syserr"
)

// Every size from just past the smallest pooled one to the largest has a
// class of buffers that hold it, less than a quarter larger, and whose size
// maps back to the class, so that putMessageBuf takes back the buffers that
// getMessageBuf makes; the classes fill the pools in order.
func TestMessageBufClasses(t *testing.T) {
	lastClass, lastSize := -1, 0
	for n := 0; n <= 1<<messageBufMaxShift+1; n++ {
		class, size, ok := messageBufClass(n)
		if want := n > 1<<messageBufMinShift && n <= 1<<messageBufMaxShift; ok != want {
			t.Fatalf("messageBufClass(%d): ok %t, want %t", n, ok, want)
		}
		if !ok {
			continue
		}
		if size < n || 4*size >= 5*n {
			t.Fatalf("messageBufClass(%d): size %d", n, size)
		}
		if class != lastClass && class != lastClass+1 || (class == lastClass) != (size == lastSize) {
			t.Fatalf("messageBufClass(%d) = %d, %d after %d, %d", n, class, size, lastClass, lastSize)
		}
		if c, s, ok := messageBufClass(size); !ok || c != class || s != size {
			t.Fatalf("messageBufClass(%d) = %d, %d, %t; want %d, %d", size, c, s, ok, class, size)
		}
		lastClass, lastSize = class, size
	}
	if lastClass != len(messageBufPools)-1 || lastSize != 1<<messageBufMaxShift {
		t.Errorf("the last class is %d of size %d, of %d pools", lastClass, lastSize, len(messageBufPools))
	}
}

// A stream socket's receiver reads back the bytes queued on it, in order,
// through reads of every size, from one to three buffers, with peeks between
// them, while the queue takes the buffers that the receiver returns for the
// messages queued next.
func TestStreamReceiverReadsPooledMessages(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	q := &queue{limit: 64 << 20}
	r := &streamQueueReceiver{queueReceiver: queueReceiver{readQueue: q}}
	// Sizes that share classes, so that buffers are reused, and some that
	// are not pooled.
	sizes := []int{1, 200, 257, 300, 4095, 4096, 4097, 5000, 16 << 10, 65<<10 + 1, 256 << 10, 256<<10 + 1}
	var pending []byte // queued, not yet read
	buf := make([]byte, 600<<10)
	for round := 0; round < 3000; round++ {
		for i := rng.Intn(3); i > 0; i-- {
			msg := make([]byte, sizes[rng.Intn(len(sizes))])
			rng.Read(msg)
			if _, _, err := q.Enqueue(nil, [][]byte{msg}, ControlMessages{}, Address{}, true, false); err != nil {
				t.Fatalf("round %d: Enqueue of %d bytes: %v", round, len(msg), err)
			}
			pending = append(pending, msg...)
		}
		if rng.Intn(4) == 0 {
			out, _, err := r.Recv(nil, [][]byte{buf[:1+rng.Intn(len(buf))]}, RecvArgs{Peek: true})
			if err != nil {
				if err == syserr.ErrWouldBlock && len(pending) == 0 {
					continue
				}
				t.Fatalf("round %d: peek: %v", round, err)
			}
			if !bytes.Equal(buf[:out.RecvLen], pending[:out.RecvLen]) {
				t.Fatalf("round %d: peeked %d bytes unlike those queued", round, out.RecvLen)
			}
		}
		// Read into up to three buffers, together up to the whole of buf.
		var data [][]byte
		rest := buf[:1+rng.Intn(len(buf))]
		for i := 1 + rng.Intn(3); i > 0 && len(rest) > 0; i-- {
			n := len(rest)
			if i > 1 {
				n = rng.Intn(len(rest) + 1)
			}
			data = append(data, rest[:n])
			rest = rest[n:]
		}
		want := len(buf) - len(rest)
		out, _, err := r.Recv(nil, data, RecvArgs{})
		if err != nil {
			if err == syserr.ErrWouldBlock && len(pending) == 0 {
				continue
			}
			t.Fatalf("round %d: read: %v", round, err)
		}
		if out.RecvLen > int64(want) || out.RecvLen > int64(len(pending)) {
			t.Fatalf("round %d: read %d bytes into %d with %d queued", round, out.RecvLen, want, len(pending))
		}
		if !bytes.Equal(buf[:out.RecvLen], pending[:out.RecvLen]) {
			t.Fatalf("round %d: read %d bytes unlike those queued", round, out.RecvLen)
		}
		pending = pending[out.RecvLen:]
	}
}

// A datagram socket's peeks never see a message's buffer once it has gone
// back to its pool for another message, as each peek copies the message
// while it is queued: a peeker and a reader that queues a message for each
// that it reads see only whole messages.
func TestDatagramPeekWhileMessagesAreRead(t *testing.T) {
	const size = 16 << 10
	q := &queue{limit: 64 << 20}
	r := &queueReceiver{readQueue: q}
	fill := func(seq uint64) []byte {
		msg := make([]byte, size)
		for i := 0; i < size; i += 8 {
			binary.LittleEndian.PutUint64(msg[i:], seq)
		}
		return msg
	}
	whole := func(msg []byte) bool {
		seq := binary.LittleEndian.Uint64(msg)
		for i := 8; i < len(msg); i += 8 {
			if binary.LittleEndian.Uint64(msg[i:]) != seq {
				return false
			}
		}
		return true
	}
	for seq := uint64(0); seq < 2; seq++ {
		if _, _, err := q.Enqueue(nil, [][]byte{fill(seq)}, ControlMessages{}, Address{}, false, false); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
	}
	var done atomic.Bool
	var torn, peeks atomic.Int64
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		buf := make([]byte, size)
		for !done.Load() {
			out, _, err := r.Recv(nil, [][]byte{buf}, RecvArgs{Peek: true})
			if err == nil && out.RecvLen == size {
				peeks.Add(1)
				if !whole(buf) {
					torn.Add(1)
				}
			}
		}
	}()
	buf := make([]byte, size)
	for seq := uint64(2); seq < 100000 && torn.Load() == 0; seq++ {
		out, _, err := r.Recv(nil, [][]byte{buf}, RecvArgs{})
		if err != nil || out.RecvLen != size || !whole(buf) {
			done.Store(true)
			wg.Wait()
			t.Fatalf("message %d: read %d bytes, whole %t, error %v", seq, out.RecvLen, whole(buf), err)
		}
		if _, _, err := q.Enqueue(nil, [][]byte{fill(seq)}, ControlMessages{}, Address{}, false, false); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
	}
	done.Store(true)
	wg.Wait()
	if torn.Load() != 0 {
		t.Errorf("%d of %d peeks saw parts of two messages", torn.Load(), peeks.Load())
	}
}
