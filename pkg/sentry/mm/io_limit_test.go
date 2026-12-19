// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package mm

import (
	"bytes"
	"io"
	"testing"

	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/safemem"
	"gvisor.dev/gvisor/pkg/sentry/contexttest"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/pgalloc"
	"gvisor.dev/gvisor/pkg/usermem"
)

// ioLimitTests are I/O of length bytes at addr through each of a
// MemoryManager's ways of it, the vectored ones in two ranges, the second
// first.
var ioLimitTests = []struct {
	name string
	io   func(ctx context.Context, memMgr *MemoryManager, addr hostarch.Addr, length int) (int64, error)
}{
	{name: "ZeroOut", io: func(ctx context.Context, memMgr *MemoryManager, addr hostarch.Addr, length int) (int64, error) {
		return memMgr.ZeroOut(ctx, addr, int64(length), usermem.IOOpts{})
	}},
	{name: "CopyOut", io: func(ctx context.Context, memMgr *MemoryManager, addr hostarch.Addr, length int) (int64, error) {
		n, err := memMgr.CopyOut(ctx, addr, bytes.Repeat([]byte{0x5a}, length), usermem.IOOpts{})
		return int64(n), err
	}},
	{name: "CopyIn", io: func(ctx context.Context, memMgr *MemoryManager, addr hostarch.Addr, length int) (int64, error) {
		n, err := memMgr.CopyIn(ctx, addr, make([]byte, length), usermem.IOOpts{})
		return int64(n), err
	}},
	{name: "CopyOutFrom", io: func(ctx context.Context, memMgr *MemoryManager, addr hostarch.Addr, length int) (int64, error) {
		return memMgr.CopyOutFrom(ctx, twoRanges(addr, length), safemem.FromIOReader{Reader: bytes.NewReader(make([]byte, length))}, usermem.IOOpts{})
	}},
	{name: "CopyInTo", io: func(ctx context.Context, memMgr *MemoryManager, addr hostarch.Addr, length int) (int64, error) {
		return memMgr.CopyInTo(ctx, twoRanges(addr, length), safemem.FromIOWriter{Writer: io.Discard}, usermem.IOOpts{})
	}},
}

// twoRanges returns the halves of length bytes at addr, the second first.
func twoRanges(addr hostarch.Addr, length int) hostarch.AddrRangeSeq {
	half := hostarch.Addr(length / 2)
	return hostarch.AddrRangeSeqFromSlice([]hostarch.AddrRange{
		{Start: addr + half, End: addr + 2*half},
		{Start: addr, End: addr + half},
	})
}

// mayRestart returns ctx for a system call that may restart.
func mayRestart(ctx context.Context) context.Context {
	return context.WithValue(ctx, pgalloc.CtxSyscallMayRestart, true)
}

// A family's memory limiter stops its tasks before they run application code,
// which one system call's I/O does not reach before it has allocated all the
// memory it needs: a read(2) of 1 GiB into a buffer that its reader had not
// touched took a family past its cgroup's limit, and the host killed the
// Sentry. I/O allocates no more than the MemoryFile's commit limit leaves
// room for, and 2 MiB more, before it returns ERESTARTNOINTR, having moved
// nothing; its restarts allocate 2 MiB more each with no room left, and the
// last moves everything.
func TestLargeIOStopsAtTheCommitLimit(t *testing.T) {
	const (
		length = 64 << 20
		room   = 16 << 20
	)
	for _, test := range ioLimitTests {
		t.Run(test.name, func(t *testing.T) {
			ctx := contexttest.Context(t)
			memMgr := testMemoryManager(ctx, t)
			defer memMgr.DecUsers(ctx)
			addr, err := memMgr.MMap(ctx, memmap.MMapOpts{Length: length, Private: true, Perms: hostarch.ReadWrite, MaxPerms: hostarch.AnyAccess})
			if err != nil {
				t.Fatalf("MMap: %v", err)
			}
			mf := memMgr.mf
			before := mf.AccountedBytes()
			mf.SetCommitLimit(before + room)
			defer mf.SetCommitLimit(0)
			n, err := test.io(mayRestart(ctx), memMgr, addr, length)
			if n != 0 || !linuxerr.Equals(linuxerr.ERESTARTNOINTR, err) {
				t.Fatalf("I/O of %d MiB with room for %d MiB: n=%d, err=%v; want 0, ERESTARTNOINTR", length>>20, room>>20, n, err)
			}
			allocated := mf.AccountedBytes() - before
			if allocated < room || allocated > room+hostarch.HugePageSize {
				t.Errorf("I/O with room for %d KiB allocated %d KiB before restarting", room>>10, allocated>>10)
			}
			// What it allocated counts against a limit shared with other
			// processes until the host holds it.
			if populated, _ := mf.PopulatedUncommitted(); populated != allocated {
				t.Errorf("PopulatedUncommitted() = %d KiB with %d KiB allocated", populated>>10, allocated>>10)
			}
			restarts := 0
			for {
				n, err = test.io(mayRestart(ctx), memMgr, addr, length)
				if !linuxerr.Equals(linuxerr.ERESTARTNOINTR, err) {
					break
				}
				if n != 0 {
					t.Fatalf("a restarted I/O moved %d bytes before restarting again", n)
				}
				if restarts++; restarts > (length-room)/hostarch.HugePageSize {
					t.Fatalf("I/O restarted %d times with no room, allocating %d KiB", restarts, (mf.AccountedBytes()-before)>>10)
				}
			}
			if n != length || err != nil {
				t.Fatalf("I/O restarted %d times, then n=%d, err=%v; want %d, nil", restarts, n, err, length)
			}
			if allocated := mf.AccountedBytes() - before; allocated != length {
				t.Errorf("I/O of %d KiB allocated %d KiB", length>>10, allocated>>10)
			}
			if test.name == "CopyOut" {
				got := make([]byte, length)
				if _, err := memMgr.CopyIn(ctx, addr, got, usermem.IOOpts{}); err != nil {
					t.Fatalf("CopyIn: %v", err)
				}
				if !bytes.Equal(got, bytes.Repeat([]byte{0x5a}, length)) {
					t.Errorf("the restarted CopyOut left other bytes")
				}
			}
		})
	}
}

// I/O of no more than 2 MiB never restarts, so that the kernel's own, such as
// a signal frame's, need not: the 2 MiB pages it touches are allocated whole,
// up to 4 MiB in all, with no room left.
func TestSmallIONeverRestarts(t *testing.T) {
	ctx := contexttest.Context(t)
	memMgr := testMemoryManager(ctx, t)
	defer memMgr.DecUsers(ctx)
	addr, err := memMgr.MMap(ctx, memmap.MMapOpts{Length: 8 << 20, Private: true, Perms: hostarch.ReadWrite, MaxPerms: hostarch.AnyAccess})
	if err != nil {
		t.Fatalf("MMap: %v", err)
	}
	mf := memMgr.mf
	mf.SetCommitLimit(mf.AccountedBytes())
	defer mf.SetCommitLimit(0)
	at := addr + hostarch.HugePageSize - hostarch.PageSize
	if n, err := memMgr.ZeroOut(mayRestart(ctx), at, pgalloc.SyscallAllocQuantum, usermem.IOOpts{}); n != pgalloc.SyscallAllocQuantum || err != nil {
		t.Errorf("ZeroOut of 2 MiB with no room: n=%d, err=%v; want %d, nil", n, err, pgalloc.SyscallAllocQuantum)
	}
}

// I/O whose system call cannot restart, as an AIO's or an io_uring's, which
// a completion takes the result of, allocates all it needs.
func TestIOThatCannotRestartAllocatesAll(t *testing.T) {
	const (
		length = 64 << 20
		room   = 16 << 20
	)
	for _, test := range ioLimitTests {
		t.Run(test.name, func(t *testing.T) {
			ctx := contexttest.Context(t)
			memMgr := testMemoryManager(ctx, t)
			defer memMgr.DecUsers(ctx)
			addr, err := memMgr.MMap(ctx, memmap.MMapOpts{Length: length, Private: true, Perms: hostarch.ReadWrite, MaxPerms: hostarch.AnyAccess})
			if err != nil {
				t.Fatalf("MMap: %v", err)
			}
			mf := memMgr.mf
			mf.SetCommitLimit(mf.AccountedBytes() + room)
			defer mf.SetCommitLimit(0)
			noRestart := context.WithValue(ctx, pgalloc.CtxSyscallMayRestart, false)
			if n, err := test.io(noRestart, memMgr, addr, length); n != length || err != nil {
				t.Errorf("I/O of %d MiB that cannot restart, with room for %d MiB: n=%d, err=%v; want %d, nil", length>>20, room>>20, n, err, length)
			}
		})
	}
}

// I/O whose first pages, which it would allocate before restarting, hold an
// error, ends there rather than restarting: a restart would meet it again
// without allocating anything more, for ever.
func TestIOErrorWithinTheCommitLimit(t *testing.T) {
	const (
		length = 64 << 20
		room   = 16 << 20
		held   = 4 << 20
	)
	ctx := contexttest.Context(t)
	memMgr := testMemoryManager(ctx, t)
	defer memMgr.DecUsers(ctx)
	fr, err := memMgr.mf.Allocate(held, pgalloc.AllocOpts{})
	if err != nil {
		t.Fatalf("Allocate: %v", err)
	}
	mappable := NewSpecialMappable("[io-limit-test]", memMgr.mf, fr)
	defer mappable.DecRef(ctx)
	// The mapping is longer than what maps it: faults past its first 4 MiB
	// are bus errors.
	addr, err := memMgr.MMap(ctx, memmap.MMapOpts{
		Length:          length,
		MappingIdentity: mappable,
		Mappable:        mappable,
		Perms:           hostarch.ReadWrite,
		MaxPerms:        hostarch.AnyAccess,
	})
	if err != nil {
		t.Fatalf("MMap: %v", err)
	}
	mf := memMgr.mf
	mf.SetCommitLimit(mf.AccountedBytes() + room)
	defer mf.SetCommitLimit(0)
	n, err := memMgr.ZeroOut(mayRestart(ctx), addr, length, usermem.IOOpts{})
	if n != held || !linuxerr.Equals(linuxerr.EFAULT, err) {
		t.Errorf("ZeroOut of %d MiB of a mapping of %d MiB: n=%d, err=%v; want %d, EFAULT", length>>20, held>>20, n, err, held)
	}
}
