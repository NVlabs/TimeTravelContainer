// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package kernel_test

import (
	"testing"

	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/sentry/arch"
	"gvisor.dev/gvisor/pkg/sentry/fsimpl/testutil"
	"gvisor.dev/gvisor/pkg/sentry/fsimpl/tmpfs"
	"gvisor.dev/gvisor/pkg/sentry/kernel"
	"gvisor.dev/gvisor/pkg/sentry/kernel/auth"
	"gvisor.dev/gvisor/pkg/sentry/limits"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
)

// A copy of more than 2 MiB to memory that its task has not touched, with no
// room left under the commit limit, stops short and has its system call
// restart, unless it copies what the call has already taken, as a message it
// received: then it allocates all the memory it needs, as a restart would
// lose what the call took.
func TestConsumedCopiesNeverRestart(t *testing.T) {
	k, err := testutil.Boot()
	if err != nil {
		t.Fatalf("Boot: %v", err)
	}
	ctx := k.SupervisorContext()
	creds := auth.CredentialsFromContext(ctx)
	mntns, err := k.VFS().NewMountNamespace(ctx, creds, "", tmpfs.Name, &vfs.MountOptions{}, nil)
	if err != nil {
		t.Fatalf("NewMountNamespace: %v", err)
	}
	root := mntns.Root(ctx)
	defer root.DecRef(ctx)
	ls, err := limits.NewLinuxLimitSet()
	if err != nil {
		t.Fatal(err)
	}
	tg := k.NewThreadGroup(k.RootPIDNamespace(), kernel.NewSignalHandlers(), linux.SIGCHLD, ls)
	task, err := testutil.CreateTask(ctx, "copier", tg, mntns, root, root)
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	mm := task.MemoryManager()
	if _, err := mm.SetMmapLayout(arch.New(arch.Host), ls, false /* randomize */); err != nil {
		t.Fatalf("SetMmapLayout: %v", err)
	}
	const length = 8 << 20
	untouched := func() hostarch.Addr {
		t.Helper()
		addr, err := mm.MMap(ctx, memmap.MMapOpts{
			Length:   length,
			Private:  true,
			Perms:    hostarch.ReadWrite,
			MaxPerms: hostarch.AnyAccess,
		})
		if err != nil {
			t.Fatalf("MMap: %v", err)
		}
		return addr
	}
	mf := k.MemoryFile()
	mf.SetCommitLimitFrom(mf.AccountedBytes(), 0)
	defer mf.SetCommitLimit(0)
	src := make([]byte, length)
	if n, err := task.CopyOutBytes(untouched(), src); n != 0 || !linuxerr.Equals(linuxerr.ERESTARTNOINTR, err) {
		t.Errorf("copying %d MiB out with no room: n=%d, err=%v; want 0, ERESTARTNOINTR", length>>20, n, err)
	}
	if n, err := task.ConsumedCopyContext().CopyOutBytes(untouched(), src); n != length || err != nil {
		t.Errorf("copying %d MiB that a system call took out with no room: n=%d, err=%v; want %d, nil", length>>20, n, err, length)
	}
	dst := make([]byte, length)
	if n, err := task.ConsumedCopyContext().CopyInBytes(untouched(), dst); n != length || err != nil {
		t.Errorf("copying %d MiB in for a system call that took something, with no room: n=%d, err=%v; want %d, nil", length>>20, n, err, length)
	}
}
