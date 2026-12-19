// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package pipefs_test

import (
	"testing"

	"gvisor.dev/gvisor/pkg/sentry/fsimpl/pipefs"
	"gvisor.dev/gvisor/pkg/sentry/fsimpl/testutil"
	"gvisor.dev/gvisor/pkg/sentry/kernel/pipe"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
	"gvisor.dev/gvisor/pkg/usermem"
)

// The pipes of a kernel count against the commit limit of its MemoryFile, as
// pipe2(2) makes them.
func TestPipesCountAgainstTheKernelsMemoryFile(t *testing.T) {
	k, err := testutil.Boot()
	if err != nil {
		t.Fatalf("Boot: %v", err)
	}
	ctx := k.SupervisorContext()
	r, w, err := pipefs.NewConnectedPipeFDs(ctx, k.PipeMount(), 0)
	if err != nil {
		t.Fatalf("NewConnectedPipeFDs: %v", err)
	}
	if _, err := w.Impl().(*pipe.VFSPipeFD).SetPipeSize(1 << 20); err != nil {
		t.Fatalf("SetPipeSize: %v", err)
	}
	mf := k.MemoryFile()
	const room = 256 << 10
	mf.SetCommitLimitFrom(mf.AccountedBytes(), room)
	defer mf.SetCommitLimit(0)
	if n, err := w.Write(ctx, usermem.BytesIOSequence(make([]byte, 512<<10)), vfs.WriteOptions{}); n != 512<<10 || err != nil {
		t.Fatalf("Write = %d, %v", n, err)
	}
	if !mf.OverCommitLimit() {
		t.Errorf("512 KiB in a pipe with room for 256 KiB: OverCommitLimit() = false")
	}
	w.DecRef(ctx)
	r.DecRef(ctx)
	if got, _ := mf.CommitHeadroom(); got != room {
		t.Errorf("the pipe closed: CommitHeadroom() = %d, want %d", got, room)
	}
}
