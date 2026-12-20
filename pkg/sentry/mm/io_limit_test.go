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
	mf.SetCommitLimitFrom(mf.AccountedBytes(), 0)
	defer mf.SetCommitLimit(0)
	at := addr + hostarch.HugePageSize - hostarch.PageSize
	if n, err := memMgr.ZeroOut(mayRestart(ctx), at, pgalloc.SyscallAllocQuantum, usermem.IOOpts{}); n != pgalloc.SyscallAllocQuantum || err != nil {
		t.Errorf("ZeroOut of 2 MiB with no room: n=%d, err=%v; want %d, nil", n, err, pgalloc.SyscallAllocQuantum)
	}
}

// scattered returns n ranges of length bytes, one at the start of each of the
// n 2 MiB pages from addr.
func scattered(addr hostarch.Addr, n int, length hostarch.Addr) hostarch.AddrRangeSeq {
	ars := make([]hostarch.AddrRange, n)
	for i := range ars {
		start := addr + hostarch.Addr(i)*hostarch.HugePageSize
		ars[i] = hostarch.AddrRange{Start: start, End: start + length}
	}
	return hostarch.AddrRangeSeqFromSlice(ars)
}

// hugeAlignedMapping maps length bytes of private anonymous memory, starting
// at a 2 MiB boundary, and returns their address.
func hugeAlignedMapping(ctx context.Context, t *testing.T, memMgr *MemoryManager, length uint64) hostarch.Addr {
	t.Helper()
	addr, err := memMgr.MMap(ctx, memmap.MMapOpts{Length: length + hostarch.HugePageSize, Private: true, Perms: hostarch.ReadWrite, MaxPerms: hostarch.AnyAccess})
	if err != nil {
		t.Fatalf("MMap: %v", err)
	}
	aligned, ok := addr.HugeRoundUp()
	if !ok {
		t.Fatalf("%#x rounds up past the address space", addr)
	}
	return aligned
}

// scatteredIOTests are vectored I/O to ars through each of a MemoryManager's
// ways of it.
var scatteredIOTests = []struct {
	name string
	io   func(ctx context.Context, memMgr *MemoryManager, ars hostarch.AddrRangeSeq) (int64, error)
}{
	{name: "CopyOutFrom", io: func(ctx context.Context, memMgr *MemoryManager, ars hostarch.AddrRangeSeq) (int64, error) {
		return memMgr.CopyOutFrom(ctx, ars, safemem.FromIOReader{Reader: bytes.NewReader(bytes.Repeat([]byte{0x5a}, int(ars.NumBytes())))}, usermem.IOOpts{})
	}},
	{name: "CopyInTo", io: func(ctx context.Context, memMgr *MemoryManager, ars hostarch.AddrRangeSeq) (int64, error) {
		return memMgr.CopyInTo(ctx, ars, safemem.FromIOWriter{Writer: io.Discard}, usermem.IOOpts{})
	}},
}

// Vectored I/O of no more than 2 MiB whose ranges lie in more than two 2 MiB
// pages of a private anonymous mapping, which allocates them whole, stops at
// the commit limit as larger I/O does, rather than allocate them all at once:
// a readv(2) of 2 MiB in 1,024 iovecs, each in a 2 MiB page of its own, would
// allocate 2 GiB. Its restarts allocate 2 MiB each with no room left, until
// the pages it has yet to allocate are those of two 2 MiB pages, which it
// allocates as other small I/O does.
func TestScatteredSmallIOStopsAtTheCommitLimit(t *testing.T) {
	const (
		pages = 32
		room  = 16 << 20
	)
	for _, test := range scatteredIOTests {
		t.Run(test.name, func(t *testing.T) {
			ctx := contexttest.Context(t)
			memMgr := testMemoryManager(ctx, t)
			defer memMgr.DecUsers(ctx)
			addr := hugeAlignedMapping(ctx, t, memMgr, pages*hostarch.HugePageSize)
			ars := scattered(addr, pages, hostarch.PageSize)
			mf := memMgr.mf
			before := mf.AccountedBytes()
			mf.SetCommitLimit(before + room)
			defer mf.SetCommitLimit(0)
			n, err := test.io(mayRestart(ctx), memMgr, ars)
			if n != 0 || !linuxerr.Equals(linuxerr.ERESTARTNOINTR, err) {
				t.Fatalf("I/O of %d KiB in %d 2 MiB pages with room for %d MiB: n=%d, err=%v; want 0, ERESTARTNOINTR", ars.NumBytes()>>10, pages, room>>20, n, err)
			}
			if allocated := mf.AccountedBytes() - before; allocated < room || allocated > room+hostarch.HugePageSize {
				t.Errorf("I/O with room for %d KiB allocated %d KiB before restarting", room>>10, allocated>>10)
			}
			restarts := 0
			for {
				n, err = test.io(mayRestart(ctx), memMgr, ars)
				if !linuxerr.Equals(linuxerr.ERESTARTNOINTR, err) {
					break
				}
				if n != 0 {
					t.Fatalf("a restarted I/O moved %d bytes before restarting again", n)
				}
				if restarts++; restarts > pages {
					t.Fatalf("I/O restarted %d times, allocating %d KiB", restarts, (mf.AccountedBytes()-before)>>10)
				}
			}
			if n != ars.NumBytes() || err != nil {
				t.Fatalf("I/O restarted %d times, then n=%d, err=%v; want %d, nil", restarts, n, err, ars.NumBytes())
			}
			if allocated := mf.AccountedBytes() - before; allocated != pages*hostarch.HugePageSize {
				t.Errorf("I/O in %d 2 MiB pages allocated %d KiB", pages, allocated>>10)
			}
		})
	}
}

// Vectored I/O of no more than 2 MiB whose ranges lie in two 2 MiB pages
// allocates them, as I/O of one range may, rather than restart.
func TestSmallIOInTwoHugePagesNeverRestarts(t *testing.T) {
	for _, test := range scatteredIOTests {
		t.Run(test.name, func(t *testing.T) {
			ctx := contexttest.Context(t)
			memMgr := testMemoryManager(ctx, t)
			defer memMgr.DecUsers(ctx)
			addr := hugeAlignedMapping(ctx, t, memMgr, 2*hostarch.HugePageSize)
			ars := scattered(addr, 2, hostarch.PageSize)
			mf := memMgr.mf
			mf.SetCommitLimitFrom(mf.AccountedBytes(), 0)
			defer mf.SetCommitLimit(0)
			if n, err := test.io(mayRestart(ctx), memMgr, ars); n != ars.NumBytes() || err != nil {
				t.Errorf("I/O of %d KiB in two 2 MiB pages with no room: n=%d, err=%v; want %d, nil", ars.NumBytes()>>10, n, err, ars.NumBytes())
			}
		})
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

// waitingContext is the context of a task that waits for room under the
// commit limit (see pgalloc.MemoryWaiter) by calling wait.
type waitingContext struct {
	context.Context
	wait   func() bool
	killed bool
	waits  int
}

// Value implements context.Context.Value.
func (c *waitingContext) Value(key any) any {
	if key == pgalloc.CtxMemoryWaiter {
		return c
	}
	return c.Context.Value(key)
}

// WaitForMemory implements pgalloc.MemoryWaiter.WaitForMemory.
func (c *waitingContext) WaitForMemory() bool {
	c.waits++
	return c.wait()
}

// Killed implements pgalloc.MemoryWaiter.Killed.
func (c *waitingContext) Killed() bool {
	return c.killed
}

// I/O of no more than 2 MiB, which reserves no room under the commit limit
// (see reserveIOLocked), allocates its pages limited: where the limit refuses
// them, its task waits for the family to be within its limit, and the I/O
// tries again, having done nothing. A task killed meanwhile returns EINTR,
// having allocated nothing; one interrupted otherwise, and I/O with no task to
// wait, allocate past the limit.
func TestIOWaitsForRoom(t *testing.T) {
	const length = hostarch.HugePageSize / 2
	for _, test := range []struct {
		name string
		// noWaiter is true if the I/O's context has no task to wait.
		noWaiter bool
		// interrupted is true if the wait is interrupted, and killed if
		// the waiting task is killed.
		interrupted, killed bool
		// vec is true if the I/O is to two ranges of addresses.
		vec bool

		wantWaits int
		wantErr   error
	}{
		{name: "waits, then copies", wantWaits: 1},
		{name: "waits, then copies to two ranges", vec: true, wantWaits: 1},
		{name: "killed while it waits", interrupted: true, killed: true, wantWaits: 1, wantErr: linuxerr.EINTR},
		{name: "killed while it waits, two ranges", interrupted: true, killed: true, vec: true, wantWaits: 1, wantErr: linuxerr.EINTR},
		{name: "interrupted while it waits", interrupted: true, wantWaits: 1},
		{name: "no task to wait", noWaiter: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			base := contexttest.Context(t)
			memMgr := testMemoryManager(base, t)
			defer memMgr.DecUsers(base)
			// More than 2 MiB, which MMap would populate.
			addr, err := memMgr.MMap(base, memmap.MMapOpts{Length: 2 * hostarch.HugePageSize, Private: true, Perms: hostarch.ReadWrite, MaxPerms: hostarch.AnyAccess})
			if err != nil {
				t.Fatalf("MMap: %v", err)
			}
			before := memMgr.mf.AccountedBytes()
			memMgr.mf.SetCommitLimitFrom(before, 0)
			defer memMgr.mf.SetCommitLimit(0)

			waiter := &waitingContext{Context: base, killed: test.killed}
			waiter.wait = func() bool {
				if accounted := memMgr.mf.AccountedBytes(); accounted != before {
					t.Errorf("I/O that waits for room allocated %d KiB first", (accounted-before)>>10)
				}
				if test.interrupted {
					return false
				}
				// The family's limiter brought it within its limit.
				memMgr.mf.SetCommitLimit(0)
				return true
			}
			var ctx context.Context = waiter
			if test.noWaiter {
				ctx = base
			}

			src := bytes.Repeat([]byte{7}, length)
			var n int64
			if test.vec {
				ars := hostarch.AddrRangeSeqFromSlice([]hostarch.AddrRange{
					{Start: addr, End: addr + length/2},
					{Start: addr + hostarch.HugePageSize, End: addr + hostarch.HugePageSize + length/2},
				})
				n, err = memMgr.CopyOutFrom(ctx, ars, safemem.FromIOReader{Reader: bytes.NewReader(src)}, usermem.IOOpts{})
			} else {
				var m int
				m, err = memMgr.CopyOut(ctx, addr, src, usermem.IOOpts{})
				n = int64(m)
			}
			if waiter.waits != test.wantWaits {
				t.Errorf("the task waited %d times, want %d", waiter.waits, test.wantWaits)
			}
			if test.wantErr != nil {
				if err != test.wantErr || n != 0 {
					t.Fatalf("I/O: %d bytes, %v; want 0 bytes, %v", n, err, test.wantErr)
				}
				if accounted := memMgr.mf.AccountedBytes(); accounted != before {
					t.Errorf("I/O that failed allocated %d KiB", (accounted-before)>>10)
				}
				return
			}
			if err != nil || n != length {
				t.Fatalf("I/O: %d bytes, %v; want %d bytes", n, err, length)
			}
			got := make([]byte, length/2)
			for _, a := range []hostarch.Addr{addr, addr + hostarch.HugePageSize} {
				if !test.vec && a != addr {
					break
				}
				if _, err := memMgr.CopyIn(base, a, got, usermem.IOOpts{}); err != nil {
					t.Fatalf("CopyIn at %#x: %v", a, err)
				}
				if !bytes.Equal(got, src[:length/2]) {
					t.Errorf("at %#x, read back other than what the I/O wrote", a)
				}
			}
		})
	}
}
