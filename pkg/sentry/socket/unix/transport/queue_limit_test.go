// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package transport

import (
	"testing"

	"gvisor.dev/gvisor/pkg/bufcharge"
	"gvisor.dev/gvisor/pkg/sentry/contexttest"
	"gvisor.dev/gvisor/pkg/sentry/pgalloc"
)

// The data queued on a unix socket counts against the commit limit of its
// family's MemoryFile while it is queued, so that a family filling sockets
// stops at its limit.
func TestQueuedDataCountsAgainstTheCommitLimit(t *testing.T) {
	ctx := contexttest.Context(t)
	mf := pgalloc.MemoryFileFromContext(ctx)
	const room = 256 << 10
	mf.SetCommitLimitFrom(mf.AccountedBytes(), room)
	defer mf.SetCommitLimit(0)
	headroom := func(when string, want uint64) {
		t.Helper()
		if got, _ := mf.CommitHeadroom(); got != want {
			t.Errorf("%s: CommitHeadroom() = %d, want %d", when, got, want)
		}
	}
	q := &queue{limit: 1 << 20}
	enqueue := func(n int) {
		t.Helper()
		if got, _, err := q.Enqueue(ctx, [][]byte{make([]byte, n)}, ControlMessages{}, Address{}, false /* discardEmpty */, false /* truncate */); got != int64(n) || err != nil {
			t.Fatalf("Enqueue(%d bytes) = %d, %v", n, got, err)
		}
	}
	dequeue := func() {
		t.Helper()
		if _, _, err := q.Dequeue(); err != nil {
			t.Fatalf("Dequeue: %v", err)
		}
	}
	// A queue holding less than a batch counts none of it.
	enqueue(bufcharge.Batch - 1)
	headroom("less than a batch queued", room)
	dequeue()
	headroom("less than a batch read", room)
	enqueue(128 << 10)
	enqueue(128 << 10)
	headroom("256 KiB queued", 0)
	if mf.OverCommitLimit() {
		t.Errorf("256 KiB queued with room for 256 KiB: OverCommitLimit() = true")
	}
	enqueue(bufcharge.Batch)
	if !mf.OverCommitLimit() {
		t.Errorf("256 KiB and a batch queued with room for 256 KiB: OverCommitLimit() = false")
	}
	dequeue()
	headroom("128 KiB read", 128<<10-bufcharge.Batch)
	q.Reset(ctx)
	headroom("the queue reset", room)
	mf.SetCommitLimitFrom(mf.AccountedBytes(), room)
	if mf.OverCommitLimit() {
		t.Errorf("the queue empty, a limit set again: OverCommitLimit() = true")
	}
}
