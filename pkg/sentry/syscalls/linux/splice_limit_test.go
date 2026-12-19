// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package linux_test

import (
	"bytes"
	"testing"

	abi "gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/fspath"
	"gvisor.dev/gvisor/pkg/sentry/arch"
	"gvisor.dev/gvisor/pkg/sentry/fsimpl/testutil"
	"gvisor.dev/gvisor/pkg/sentry/fsimpl/tmpfs"
	"gvisor.dev/gvisor/pkg/sentry/kernel"
	"gvisor.dev/gvisor/pkg/sentry/kernel/auth"
	"gvisor.dev/gvisor/pkg/sentry/limits"
	"gvisor.dev/gvisor/pkg/sentry/syscalls/linux"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
	"gvisor.dev/gvisor/pkg/usermem"
)

// copiesIntoMemory are system calls that copy count bytes from the file at in
// to the file at out, from and to their file offsets, piece by piece.
var copiesIntoMemory = map[string]func(t *kernel.Task, in, out int32, count uintptr) (uintptr, error){
	"copy_file_range": func(t *kernel.Task, in, out int32, count uintptr) (uintptr, error) {
		n, _, err := linux.CopyFileRange(t, 0, arch.SyscallArguments{{Value: uintptr(in)}, {}, {Value: uintptr(out)}, {}, {Value: count}, {}})
		return n, err
	},
	"sendfile": func(t *kernel.Task, in, out int32, count uintptr) (uintptr, error) {
		n, _, err := linux.Sendfile(t, 0, arch.SyscallArguments{{Value: uintptr(out)}, {Value: uintptr(in)}, {}, {Value: count}})
		return n, err
	},
}

// A system call that copies a file into memory piece by piece stops after the
// piece that takes its family past the memory limit, with what it copied, so
// that its task gets to the limit's check before it allocates more; the next
// call goes on from there.
func TestCopiesIntoMemoryStopAtTheLimit(t *testing.T) {
	const length = 64 << 20
	const room = 8 << 20
	// A piece is at most 1 MiB, and its pages may come in huge pages.
	const slack = 3 << 20
	src := make([]byte, length)
	for i := range src {
		src[i] = byte(i>>12) ^ byte(i)
	}
	for name, copyFile := range copiesIntoMemory {
		t.Run(name, func(t *testing.T) {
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
			task, err := testutil.CreateTask(ctx, "copier", tg, mntns, root, root)
			if err != nil {
				t.Fatalf("CreateTask: %v", err)
			}
			open := func(path string) (*vfs.FileDescription, int32) {
				t.Helper()
				pop := &vfs.PathOperation{Root: root, Start: root, Path: fspath.Parse(path)}
				fd, err := k.VFS().OpenAt(ctx, creds, pop, &vfs.OpenOptions{Flags: abi.O_RDWR | abi.O_CREAT, Mode: 0o644})
				if err != nil {
					t.Fatalf("OpenAt(%q): %v", path, err)
				}
				n, err := task.NewFDFrom(0, fd, kernel.FDFlags{})
				if err != nil {
					t.Fatalf("NewFDFrom: %v", err)
				}
				return fd, n
			}
			in, inFD := open("/src")
			defer in.DecRef(ctx)
			if n, err := in.PWrite(ctx, usermem.BytesIOSequence(src), 0, vfs.WriteOptions{}); n != length || err != nil {
				t.Fatalf("writing the source: n=%d, err=%v", n, err)
			}
			out, outFD := open("/dst")
			defer out.DecRef(ctx)

			mf := k.MemoryFile()
			base := mf.AccountedBytes()
			mf.SetCommitLimitFrom(base, room)
			defer mf.SetCommitLimit(0)
			n, err := copyFile(task, inFD, outFD, length)
			if err != nil || n < room-slack || n > room+slack {
				t.Fatalf("copying %d MiB into memory with room for %d MiB: n=%d, err=%v; want about %d MiB, nil", length>>20, room>>20, n, err, room>>20)
			}
			if used := mf.AccountedBytes() - base; used > room+slack {
				t.Errorf("copying with room for %d MiB allocated %d KiB", room>>20, used>>10)
			}

			mf.SetCommitLimit(0)
			if rest, err := copyFile(task, inFD, outFD, length-n); n+rest != length || err != nil {
				t.Fatalf("copying the rest with no limit: n=%d, err=%v; want %d, nil", rest, err, length-n)
			}
			got := make([]byte, length)
			if n, err := out.PRead(ctx, usermem.BytesIOSequence(got), 0, vfs.ReadOptions{}); n != length || err != nil {
				t.Fatalf("reading the copy: n=%d, err=%v", n, err)
			}
			if !bytes.Equal(got, src) {
				t.Errorf("the copy differs from its source")
			}
		})
	}
}
