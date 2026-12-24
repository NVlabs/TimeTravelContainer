// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package linux_test

import (
	"strings"
	"testing"

	"gvisor.dev/gvisor/pkg/abi"
	abilinux "gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/sentry/arch"
	"gvisor.dev/gvisor/pkg/sentry/fsimpl/testutil"
	"gvisor.dev/gvisor/pkg/sentry/fsimpl/tmpfs"
	"gvisor.dev/gvisor/pkg/sentry/kernel"
	"gvisor.dev/gvisor/pkg/sentry/kernel/auth"
	"gvisor.dev/gvisor/pkg/sentry/limits"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/syscalls/linux"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
)

// TestUTSNamesEndAsLinuxEndsThem checks that a UTS namespace keeps the first
// 64 bytes of a longer name that an OCI spec gives it, the most that Linux
// holds, when it is made and when it is restored, and that uname(2) ends each
// name with a NUL even when its namespace holds a longer one, as a namespace
// restored from an image saved before may.
func TestUTSNamesEndAsLinuxEndsThem(t *testing.T) {
	host, domain := strings.Repeat("h", 70), strings.Repeat("d", 70)
	uts := kernel.NewUTSNamespace(host, domain, auth.NewRootUserNamespace())
	if got, want := uts.HostName(), host[:abilinux.UTSLen]; got != want {
		t.Errorf("new namespace's hostname %q, want %q", got, want)
	}
	if got, want := uts.DomainName(), domain[:abilinux.UTSLen]; got != want {
		t.Errorf("new namespace's domain name %q, want %q", got, want)
	}
	restored := kernel.NewUTSNamespace("saved", "saved", auth.NewRootUserNamespace())
	restored.RestoreSpecValues(host, domain)
	if got, want := restored.HostName(), host[:abilinux.UTSLen]; got != want {
		t.Errorf("restored namespace's hostname %q, want %q", got, want)
	}
	if got, want := restored.DomainName(), domain[:abilinux.UTSLen]; got != want {
		t.Errorf("restored namespace's domain name %q, want %q", got, want)
	}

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
	tg := k.NewThreadGroup(k.RootPIDNamespace(), kernel.NewSignalHandlers(), abilinux.SIGCHLD, ls)
	task, err := testutil.CreateTask(ctx, "uname", tg, mntns, root, root)
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	// uname(2) names the machine of its task's system calls.
	table, ok := kernel.LookupSyscallTable(abi.Linux, arch.Host)
	if !ok {
		t.Fatalf("no system call table for %v", arch.Host)
	}
	task.TestOnlySetArchAndSyscallTable(arch.New(table.Arch), table)
	if _, err := task.MemoryManager().SetMmapLayout(arch.New(arch.Host), ls, false /* randomize */); err != nil {
		t.Fatalf("SetMmapLayout: %v", err)
	}
	addr, err := task.MemoryManager().MMap(ctx, memmap.MMapOpts{
		Length:   hostarch.PageSize,
		Private:  true,
		Perms:    hostarch.ReadWrite,
		MaxPerms: hostarch.AnyAccess,
	})
	if err != nil {
		t.Fatalf("MMap: %v", err)
	}
	for _, name := range []struct {
		host, domain string
	}{
		{"short", "example"},
		{host[:abilinux.UTSLen], domain[:abilinux.UTSLen]},
		// A namespace restored from an image that a build saved before
		// NewUTSNamespace cut a spec's names.
		{host, domain},
	} {
		task.UTSNamespace().SetHostName(ctx, name.host)
		task.UTSNamespace().SetDomainName(ctx, name.domain)
		if _, _, err := linux.Uname(task, 0, arch.SyscallArguments{{Value: uintptr(addr)}}); err != nil {
			t.Fatalf("uname: %v", err)
		}
		var u abilinux.UtsName
		if _, err := u.CopyIn(task, addr); err != nil {
			t.Fatalf("CopyIn: %v", err)
		}
		for _, field := range []struct {
			what  string
			value [abilinux.UTSLen + 1]byte
			want  string
		}{
			{"nodename", u.Nodename, name.host},
			{"domainname", u.Domainname, name.domain},
		} {
			end := strings.IndexByte(string(field.value[:]), 0)
			if end < 0 {
				t.Errorf("%s of a %d-byte name has no NUL: %q", field.what, len(field.want), field.value)
				continue
			}
			if got, want := string(field.value[:end]), field.want[:min(len(field.want), abilinux.UTSLen)]; got != want {
				t.Errorf("%s of a %d-byte name is %q, want %q", field.what, len(field.want), got, want)
			}
		}
	}
}
