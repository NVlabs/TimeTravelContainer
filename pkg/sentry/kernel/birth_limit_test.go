// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package kernel_test

import (
	"testing"

	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/sentry/arch"
	"gvisor.dev/gvisor/pkg/sentry/fsimpl/testutil"
	"gvisor.dev/gvisor/pkg/sentry/fsimpl/tmpfs"
	"gvisor.dev/gvisor/pkg/sentry/kernel"
	"gvisor.dev/gvisor/pkg/sentry/kernel/auth"
	"gvisor.dev/gvisor/pkg/sentry/kernel/sched"
	"gvisor.dev/gvisor/pkg/sentry/limits"
	"gvisor.dev/gvisor/pkg/sentry/mm"
	"gvisor.dev/gvisor/pkg/sentry/platform"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
)

// hostBytesPlatform is a platform whose address spaces each hold bytes of the
// host's memory.
type hostBytesPlatform struct {
	platform.Platform
	bytes uint64
}

// AddressSpaceHostBytes implements
// platform.AddressSpaceHostMemory.AddressSpaceHostBytes.
func (p *hostBytesPlatform) AddressSpaceHostBytes() uint64 {
	return p.bytes
}

// A task that clone(2) makes counts against its family's memory limit as it
// is made, until the limit is next set from a check of the cgroup: more than
// the 19 KiB by which the cgroup holding the Sentry grew for each thread, and
// a process more again for its address space, more than the Sentry's 66 KiB
// and what the platform's address space holds of the host's memory. A process
// that vfork(2) makes shares its parent's address space until it execs. A
// task that clones past the room the limit leaves stops before it runs
// application code again.
func TestClonedTasksCountAgainstTheLimit(t *testing.T) {
	k, err := testutil.Boot()
	if err != nil {
		t.Fatalf("Boot: %v", err)
	}
	// Its address spaces hold the host's memory, as systrap's stubs do.
	const hostBytes = 1 << 20
	k.Platform = &hostBytesPlatform{Platform: k.Platform, bytes: hostBytes}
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
	// testutil.CreateTask's tasks have no registers for clone(2) to copy.
	m, err := mm.NewMemoryManager(k, k.MemoryFile())
	if err != nil {
		t.Fatalf("NewMemoryManager: %v", err)
	}
	config := &kernel.TaskConfig{
		Kernel:           k,
		ThreadGroup:      tg,
		TaskImage:        &kernel.TaskImage{Name: "parent", Arch: arch.New(arch.Host), MemoryManager: m},
		Credentials:      creds,
		NetworkNamespace: k.RootNetworkNamespace(),
		AllowedCPUMask:   sched.NewFullCPUSet(k.ApplicationCores()),
		UTSNamespace:     kernel.UTSNamespaceFromContext(ctx),
		IPCNamespace:     kernel.IPCNamespaceFromContext(ctx),
		CgroupNamespace:  k.RootCgroupNamespace(),
		MountNamespace:   mntns,
		FSContext:        kernel.NewFSContext(root, root, 0022),
		FDTable:          k.NewFDTable(),
		UserCounters:     k.GetUserCounters(creds.RealKUID),
	}
	config.NetworkNamespace.IncRef()
	config.CgroupNamespace.IncRef()
	config.Credentials.UserNamespace.IncRef()
	task, err := k.TaskSet().NewTask(ctx, config)
	if err != nil {
		t.Fatalf("NewTask: %v", err)
	}
	// The tasks that task clones start stopped, and never run.
	k.Pause()
	if err := k.StartPaused(); err != nil {
		t.Fatalf("StartPaused: %v", err)
	}

	clone := func(flags uint64) {
		t.Helper()
		args := linux.CloneArgs{Flags: flags}
		if flags&linux.CLONE_THREAD == 0 {
			args.ExitSignal = uint64(linux.SIGCHLD)
		}
		if _, _, err := task.Clone(&args); err != nil {
			t.Fatalf("clone(%#x): %v", flags, err)
		}
	}
	const threadFlags = linux.CLONE_VM | linux.CLONE_FS | linux.CLONE_FILES | linux.CLONE_SIGHAND | linux.CLONE_THREAD | linux.CLONE_SYSVSEM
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
	thread := counted(func() { clone(threadFlags) })
	if thread < 24<<10 {
		t.Errorf("a thread counts %d bytes; want 24 KiB at least", thread)
	}
	wantProcess := thread + 96<<10 + hostBytes
	if process := counted(func() { clone(0) }); process < wantProcess {
		t.Errorf("a process counts %d bytes; want %d at least, a thread's and an address space's", process, wantProcess)
	}
	if vforked := counted(func() { clone(linux.CLONE_VM | linux.CLONE_VFORK) }); vforked != thread {
		t.Errorf("a process that vfork(2) makes counts %d bytes; want a thread's, %d", vforked, thread)
	}

	// A task cloned past the room the limit leaves stops its parent.
	mf.SetCommitLimitFrom(mf.AccountedBytes(), 1)
	if task.OverMemoryLimit() {
		t.Fatal("over the limit before cloning")
	}
	clone(threadFlags)
	if !task.OverMemoryLimit() {
		t.Error("a thread cloned past the room the limit leaves does not stop its parent")
	}
	// The limit set from a check counts what is left of the tasks, which
	// the check saw.
	mf.SetCommitLimitFrom(mf.AccountedBytes(), 1)
	if task.OverMemoryLimit() {
		t.Error("tasks cloned before the limit was set count against it")
	}
}
