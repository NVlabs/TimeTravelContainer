// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package pipe

import (
	"testing"

	"gvisor.dev/gvisor/pkg/sentry/contexttest"
	"gvisor.dev/gvisor/pkg/sentry/pgalloc"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
	"gvisor.dev/gvisor/pkg/usermem"
)

// A pipe's buffer counts against the commit limit of its family's MemoryFile
// from its growth, so that a family filling pipes stops at its limit, until
// the pipe has no reader or writer left.
func TestPipeBufferCountsAgainstTheCommitLimit(t *testing.T) {
	ctx := contexttest.Context(t)
	vfsObj := &vfs.VirtualFilesystem{}
	if err := vfsObj.Init(ctx); err != nil {
		t.Fatalf("VFS init: %v", err)
	}
	vd := vfsObj.NewAnonVirtualDentry("pipe")
	defer vd.DecRef(ctx)
	r, w, err := NewVFSPipe(false /* isNamed */, MaximumPipeSize).ReaderWriterPair(ctx, vd.Mount(), vd.Dentry(), 0)
	if err != nil {
		t.Fatalf("ReaderWriterPair failed: %v", err)
	}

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
	write := func(n int) {
		t.Helper()
		if got, err := w.Write(ctx, usermem.BytesIOSequence(make([]byte, n)), vfs.WriteOptions{}); got != int64(n) || err != nil {
			t.Fatalf("Write(%d bytes) = %d, %v", n, got, err)
		}
	}
	// The buffer doubles as it grows, to 128 KiB, then 512 KiB.
	write(128 << 10)
	headroom("128 KiB written", room-128<<10)
	if mf.OverCommitLimit() {
		t.Errorf("128 KiB written with room for 256 KiB: OverCommitLimit() = true")
	}
	write(256 << 10)
	headroom("384 KiB written", 0)
	if !mf.OverCommitLimit() {
		t.Errorf("384 KiB written with room for 256 KiB: OverCommitLimit() = false")
	}
	if got, err := r.Read(ctx, usermem.BytesIOSequence(make([]byte, 384<<10)), vfs.ReadOptions{}); got != 384<<10 || err != nil {
		t.Fatalf("Read = %d, %v", got, err)
	}
	headroom("all read: the buffer stays", 0)
	w.DecRef(ctx)
	headroom("the writer closed", 0)
	r.DecRef(ctx)
	headroom("the reader closed too", room)
}
