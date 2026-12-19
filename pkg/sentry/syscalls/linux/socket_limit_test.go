// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package linux_test

import (
	"testing"

	abi "gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/sentry/arch"
	"gvisor.dev/gvisor/pkg/sentry/fsimpl/testutil"
	"gvisor.dev/gvisor/pkg/sentry/fsimpl/tmpfs"
	"gvisor.dev/gvisor/pkg/sentry/kernel"
	"gvisor.dev/gvisor/pkg/sentry/kernel/auth"
	"gvisor.dev/gvisor/pkg/sentry/limits"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/socket"
	_ "gvisor.dev/gvisor/pkg/sentry/socket/unix" // AF_UNIX's provider.
	"gvisor.dev/gvisor/pkg/sentry/syscalls/linux"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
)

// A socket that socket(2) or socketpair(2) makes, and one that accept(2)
// takes, counts against its family's memory limit as it is made, until the
// limit is next set from a check of the cgroup: twice what the cgroup holding
// the Sentry grew by for each TCP socket, 3.5 KiB, and for each TCP
// connection over loopback, 20 KiB with its client's socket, at least. A task
// that makes more than the limit leaves room for stops before it runs
// application code again.
func TestMadeSocketsCountAgainstTheLimit(t *testing.T) {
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
	tg := k.NewThreadGroup(k.RootPIDNamespace(), kernel.NewSignalHandlers(), abi.SIGCHLD, ls)
	task, err := testutil.CreateTask(ctx, "maker", tg, mntns, root, root)
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	// socketpair(2) copies the descriptors out to the task's memory.
	if _, err := task.MemoryManager().SetMmapLayout(arch.New(arch.Host), ls, false /* randomize */); err != nil {
		t.Fatalf("SetMmapLayout: %v", err)
	}
	fds, err := task.MemoryManager().MMap(ctx, memmap.MMapOpts{
		Length:   hostarch.PageSize,
		Private:  true,
		Perms:    hostarch.ReadWrite,
		MaxPerms: hostarch.AnyAccess,
	})
	if err != nil {
		t.Fatalf("MMap: %v", err)
	}
	newSocket := func() int32 {
		t.Helper()
		fd, _, err := linux.Socket(task, 0, arch.SyscallArguments{{Value: abi.AF_UNIX}, {Value: uintptr(abi.SOCK_STREAM)}, {}})
		if err != nil {
			t.Fatalf("socket: %v", err)
		}
		return int32(fd)
	}
	impl := func(fd int32) socket.Socket {
		t.Helper()
		file := task.GetFile(fd)
		if file == nil {
			t.Fatalf("no file at %d", fd)
		}
		defer file.DecRef(task)
		return file.Impl().(socket.Socket)
	}
	// A listener in the abstract namespace, made before any limit is set.
	addr := []byte{abi.AF_UNIX, 0, 0, 'l'}
	listener := newSocket()
	if err := impl(listener).Bind(task, addr); err != nil {
		t.Fatalf("bind: %v", err)
	}
	if err := impl(listener).Listen(task, 16); err != nil {
		t.Fatalf("listen: %v", err)
	}

	mf := k.MemoryFile()
	defer mf.SetCommitLimit(0)
	// counted returns how much do counts against the limit.
	counted := func(do func()) uint64 {
		t.Helper()
		mf.SetCommitLimitFrom(mf.AccountedBytes(), 1<<30)
		before, _ := mf.CommitHeadroom()
		do()
		after, _ := mf.CommitHeadroom()
		if mf.OverCommitLimit() {
			t.Fatal("over a commit limit of 1 GiB")
		}
		return before - after
	}
	single := counted(func() { newSocket() })
	if single < 7<<10 {
		t.Errorf("socket(2) counts %d bytes; want 7 KiB at least", single)
	}
	if pair := counted(func() {
		if _, _, err := linux.SocketPair(task, 0, arch.SyscallArguments{{Value: abi.AF_UNIX}, {Value: uintptr(abi.SOCK_STREAM)}, {}, {Value: uintptr(fds)}}); err != nil {
			t.Fatalf("socketpair: %v", err)
		}
	}); pair != 2*single {
		t.Errorf("socketpair(2) counts %d bytes; want %d, two sockets'", pair, 2*single)
	}
	var client int32
	clientCounted := counted(func() {
		client = newSocket()
		if err := impl(client).Connect(task, addr, false /* blocking */); err != nil {
			t.Fatalf("connect: %v", err)
		}
	})
	accept := func() {
		if _, _, err := linux.Accept(task, 0, arch.SyscallArguments{{Value: uintptr(listener)}, {}, {}}); err != nil {
			t.Fatalf("accept: %v", err)
		}
	}
	if connection := clientCounted + counted(accept); connection < 40<<10 {
		t.Errorf("a connection that accept(2) takes counts %d bytes with its client's socket; want 40 KiB at least", connection)
	}

	// A socket made past the room the limit leaves stops its task.
	mf.SetCommitLimitFrom(mf.AccountedBytes(), 1)
	if task.OverMemoryLimit() {
		t.Fatal("over the limit before making a socket")
	}
	newSocket()
	if !task.OverMemoryLimit() {
		t.Error("a socket made past the room the limit leaves does not stop its task")
	}
	// The limit set from a check counts what is left of the sockets, which
	// the check saw.
	mf.SetCommitLimitFrom(mf.AccountedBytes(), 1)
	if task.OverMemoryLimit() {
		t.Error("sockets made before the limit was set count against it")
	}
}
