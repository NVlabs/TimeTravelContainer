// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package msgqueue

import (
	"testing"

	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/sentry/contexttest"
	"gvisor.dev/gvisor/pkg/sentry/kernel/auth"
	"gvisor.dev/gvisor/pkg/sentry/pgalloc"
)

// A message queue's messages count against the commit limit of the
// MemoryFile of its senders' kernel at once, each with the memory of its
// header, until they are received or the queue is removed.
func TestMessagesCountAgainstTheCommitLimit(t *testing.T) {
	ctx := contexttest.Context(t)
	mf := pgalloc.MemoryFileFromContext(ctx)
	const room = 64 << 10
	mf.SetCommitLimitFrom(mf.AccountedBytes(), room)
	defer mf.SetCommitLimit(0)
	headroom := func(when string, want uint64) {
		t.Helper()
		if got, _ := mf.CommitHeadroom(); got != want {
			t.Errorf("%s: CommitHeadroom() = %d, want %d", when, got, want)
		}
	}
	creds := auth.CredentialsFromContext(ctx)
	r := NewRegistry(creds.UserNamespace)
	q, err := r.FindOrCreate(ctx, linux.IPC_PRIVATE, 0600, true /* private */, true /* create */, false /* exclusive */)
	if err != nil {
		t.Fatalf("FindOrCreate: %v", err)
	}
	send := func(n int) {
		t.Helper()
		if err := q.Send(ctx, Message{Type: 1, Text: make([]byte, n)}, false /* wait */, 1 /* pid */); err != nil {
			t.Fatalf("Send(%d bytes): %v", n, err)
		}
	}
	send(100)
	headroom("a message of 100 bytes sent", room-100-messageSize)
	send(0)
	headroom("an empty message more", room-100-2*messageSize)
	if _, err := q.Receive(ctx, 0 /* mType */, 1<<20, linux.IPC_NOWAIT, 1 /* pid */); err != nil {
		t.Fatalf("Receive: %v", err)
	}
	headroom("the first received", room-messageSize)
	send(8 << 10)
	headroom("8 KiB more sent", room-2*messageSize-8<<10)
	if err := r.Remove(q.ID(), creds); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	headroom("the queue removed", room)
}
