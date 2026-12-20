// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package tmpfs

import (
	"bytes"
	"errors"
	"fmt"
	"testing"
	"time"

	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/fspath"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/sentry/contexttest"
	"gvisor.dev/gvisor/pkg/sentry/kernel/auth"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/pgalloc"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
	"gvisor.dev/gvisor/pkg/usermem"
)

// fillLimitTests fill length bytes of a file from its start, as a write and as
// fallocate(2) do.
var fillLimitTests = []struct {
	name string
	fill func(ctx context.Context, fd *vfs.FileDescription, length int) (int64, error)
}{
	{name: "write", fill: func(ctx context.Context, fd *vfs.FileDescription, length int) (int64, error) {
		return fd.PWrite(ctx, usermem.BytesIOSequence(bytes.Repeat([]byte{0x5a}, length)), 0, vfs.WriteOptions{})
	}},
	{name: "fallocate", fill: func(ctx context.Context, fd *vfs.FileDescription, length int) (int64, error) {
		if err := fd.Allocate(ctx, 0, 0, uint64(length)); err != nil {
			return 0, err
		}
		return int64(length), nil
	}},
}

// A write to a file in memory, or fallocate(2) of it, allocates no more than
// the MemoryFile's commit limit leaves room for, and 2 MiB more, before it
// returns ERESTARTNOINTR, having written nothing and left the file's size, as
// a system call's I/O to memory does (see
// mm.MemoryManager.reserveIOLocked): a write of 1 GiB to /dev/shm took a
// family past its cgroup's limit before its task got back to the family's
// memory limiter, and the host killed the Sentry. Its restarts allocate 2 MiB
// more each with no room left, and the last fills everything.
func TestLargeFillStopsAtTheCommitLimit(t *testing.T) {
	const (
		length = 64 << 20
		room   = 16 << 20
	)
	for _, test := range fillLimitTests {
		t.Run(test.name, func(t *testing.T) {
			ctx := contexttest.Context(t)
			fd, cleanup, err := newFileFD(ctx, 0644)
			if err != nil {
				t.Fatal(err)
			}
			defer cleanup()
			defer fd.DecRef(ctx)
			mf := fd.Impl().(*regularFileFD).inode().impl.(*regularFile).inode.fs.mf
			before := mf.AccountedBytes()
			mf.SetCommitLimit(before + room)
			defer mf.SetCommitLimit(0)
			mayRestart := context.WithValue(ctx, pgalloc.CtxSyscallMayRestart, true)
			n, err := test.fill(mayRestart, fd, length)
			if n != 0 || !linuxerr.Equals(linuxerr.ERESTARTNOINTR, err) {
				t.Fatalf("filling %d MiB with room for %d MiB: n=%d, err=%v; want 0, ERESTARTNOINTR", length>>20, room>>20, n, err)
			}
			allocated := mf.AccountedBytes() - before
			if allocated < room || allocated > room+hostarch.HugePageSize {
				t.Errorf("filling with room for %d KiB allocated %d KiB before restarting", room>>10, allocated>>10)
			}
			if size := fileSize(ctx, t, fd); size != 0 {
				t.Errorf("a fill that restarts left the file %d bytes long", size)
			}
			restarts := 0
			for {
				n, err = test.fill(mayRestart, fd, length)
				if !linuxerr.Equals(linuxerr.ERESTARTNOINTR, err) {
					break
				}
				if n != 0 {
					t.Fatalf("a restarted fill wrote %d bytes before restarting again", n)
				}
				if restarts++; restarts > (length-room)/hostarch.HugePageSize {
					t.Fatalf("filling restarted %d times with no room, allocating %d KiB", restarts, (mf.AccountedBytes()-before)>>10)
				}
			}
			if n != length || err != nil {
				t.Fatalf("filling restarted %d times, then n=%d, err=%v; want %d, nil", restarts, n, err, length)
			}
			if allocated := mf.AccountedBytes() - before; allocated != length {
				t.Errorf("filling %d KiB allocated %d KiB", length>>10, allocated>>10)
			}
			if size := fileSize(ctx, t, fd); size != length {
				t.Errorf("filled, the file is %d bytes long, want %d", size, length)
			}
			if test.name == "write" {
				if got := fileBytes(ctx, t, fd, length); !bytes.Equal(got, bytes.Repeat([]byte{0x5a}, length)) {
					t.Errorf("the restarted write left other bytes")
				}
			}
		})
	}
}

// A fill of no more than 2 MiB, or whose system call cannot restart, fills
// everything at once.
func TestFillThatCannotRestartFillsAll(t *testing.T) {
	for _, test := range fillLimitTests {
		for _, c := range []struct {
			name    string
			length  int
			restart bool
		}{
			{name: "2 MiB", length: pgalloc.SyscallAllocQuantum, restart: true},
			{name: "no restart", length: 64 << 20},
		} {
			t.Run(test.name+" "+c.name, func(t *testing.T) {
				ctx := contexttest.Context(t)
				fd, cleanup, err := newFileFD(ctx, 0644)
				if err != nil {
					t.Fatal(err)
				}
				defer cleanup()
				defer fd.DecRef(ctx)
				mf := fd.Impl().(*regularFileFD).inode().impl.(*regularFile).inode.fs.mf
				mf.SetCommitLimitFrom(mf.AccountedBytes(), 0)
				defer mf.SetCommitLimit(0)
				n, err := test.fill(context.WithValue(ctx, pgalloc.CtxSyscallMayRestart, c.restart), fd, c.length)
				if n != int64(c.length) || err != nil {
					t.Errorf("filling %d KiB with no room: n=%d, err=%v; want %d, nil", c.length>>10, n, err, c.length)
				}
			})
		}
	}
}

// A fill for an application's fault is limited, as the fault's own
// allocations are (see pgalloc.IsLimited): with no room under the commit
// limit, Translate allocates nothing, and fails with a BusError of
// pgalloc.ErrOverCommitLimit, which the faulting task waits out rather than
// take its family past its limit. The same fill not limited allocates.
func TestLimitedFillStopsAtTheCommitLimit(t *testing.T) {
	ctx := contexttest.Context(t)
	fd, cleanup, err := newFileFD(ctx, 0644)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	defer fd.DecRef(ctx)
	if err := fd.SetStat(ctx, vfs.SetStatOptions{Stat: linux.Statx{Mask: linux.STATX_SIZE, Size: hostarch.HugePageSize}}); err != nil {
		t.Fatal(err)
	}
	rf := fd.Impl().(*regularFileFD).inode().impl.(*regularFile)
	mf := rf.inode.fs.mf
	before := mf.AccountedBytes()
	mf.SetCommitLimitFrom(before, 0)
	defer mf.SetCommitLimit(0)
	page := memmap.MappableRange{Start: 0, End: hostarch.PageSize}
	_, err = rf.Translate(context.WithValue(ctx, pgalloc.CtxLimited, true), page, page, hostarch.Write)
	var busErr *memmap.BusError
	if !errors.Is(err, pgalloc.ErrOverCommitLimit) || !errors.As(err, &busErr) {
		t.Errorf("a limited fill with no room: %v, want a BusError of %v", err, pgalloc.ErrOverCommitLimit)
	}
	if accounted := mf.AccountedBytes(); accounted != before {
		t.Errorf("a limited fill with no room allocated %d KiB", (accounted-before)>>10)
	}
	if ts, err := rf.Translate(ctx, page, page, hostarch.Write); err != nil || len(ts) == 0 {
		t.Fatalf("a fill that is not limited, with no room: %v, %v; want a translation", ts, err)
	}
	if accounted := mf.AccountedBytes(); accounted == before {
		t.Error("a fill that is not limited allocated nothing")
	}
}

// A fill whose first pages, which it would fill before restarting, overflow
// the filesystem ends there, as a write ends short of a full filesystem,
// rather than restarting: a restart would meet the full filesystem again
// without filling anything more, for ever.
func TestFillErrorWithinTheCommitLimit(t *testing.T) {
	const (
		length = 64 << 20
		room   = 16 << 20
		size   = 8 << 20
	)
	ctx := contexttest.Context(t)
	vfsObj, root, cleanup, err := newTmpfsRootWithOpts(ctx, "size=8m")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	fd, err := vfsObj.OpenAt(ctx, auth.CredentialsFromContext(ctx), &vfs.PathOperation{
		Root:  root,
		Start: root,
		Path:  fspath.Parse("f"),
	}, &vfs.OpenOptions{
		Flags: linux.O_RDWR | linux.O_CREAT | linux.O_EXCL,
		Mode:  linux.ModeRegular | 0644,
	})
	if err != nil {
		t.Fatalf("creating the file: %v", err)
	}
	defer fd.DecRef(ctx)
	mf := fd.Impl().(*regularFileFD).inode().impl.(*regularFile).inode.fs.mf
	mf.SetCommitLimit(mf.AccountedBytes() + room)
	defer mf.SetCommitLimit(0)
	mayRestart := context.WithValue(ctx, pgalloc.CtxSyscallMayRestart, true)
	if n, err := fd.PWrite(mayRestart, usermem.BytesIOSequence(make([]byte, length)), 0, vfs.WriteOptions{}); n != size || err != nil {
		t.Errorf("writing %d MiB to a filesystem of %d MiB, with room for %d MiB: n=%d, err=%v; want %d, nil", length>>20, size>>20, room>>20, n, err, size)
	}
	if err := fd.Allocate(mayRestart, 0, 0, length); !linuxerr.Equals(linuxerr.ENOSPC, err) {
		t.Errorf("allocating %d MiB in a full filesystem of %d MiB: %v, want ENOSPC", length>>20, size>>20, err)
	}
}

// A write or fallocate(2) that never restarts, as one whose process the
// family's out-of-memory killer killed first, leaves its file as it was once
// its file description is released, as Linux's fallocate gives back what a
// fatal signal interrupts: the pages that it filled past the file's end would
// otherwise stay until the file is truncated or removed. One that completes
// keeps what it filled past the end, as fallocate(FALLOC_FL_KEEP_SIZE) does.
func TestFillThatNeverRestartsGivesBack(t *testing.T) {
	const (
		length = 64 << 20
		room   = 16 << 20
	)
	for _, test := range []struct {
		name     string
		complete bool
		fill     func(ctx context.Context, fd *vfs.FileDescription) error
	}{
		{name: "write", fill: func(ctx context.Context, fd *vfs.FileDescription) error {
			_, err := fd.PWrite(ctx, usermem.BytesIOSequence(make([]byte, length)), 0, vfs.WriteOptions{})
			return err
		}},
		{name: "fallocate", fill: func(ctx context.Context, fd *vfs.FileDescription) error {
			return fd.Allocate(ctx, 0, 0, length)
		}},
		{name: "fallocate KEEP_SIZE that completes", complete: true, fill: func(ctx context.Context, fd *vfs.FileDescription) error {
			return fd.Allocate(ctx, linux.FALLOC_FL_KEEP_SIZE, 0, length)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := contexttest.Context(t)
			fd, cleanup, err := newFileFD(ctx, 0644)
			if err != nil {
				t.Fatal(err)
			}
			defer cleanup()
			rf := fd.Impl().(*regularFileFD).inode().impl.(*regularFile)
			mf := rf.inode.fs.mf
			mf.SetCommitLimit(mf.AccountedBytes() + room)
			defer mf.SetCommitLimit(0)
			mayRestart := context.WithValue(ctx, pgalloc.CtxSyscallMayRestart, true)
			if err := test.fill(mayRestart, fd); !linuxerr.Equals(linuxerr.ERESTARTNOINTR, err) {
				t.Fatalf("filling %d MiB with room for %d MiB: %v, want ERESTARTNOINTR", length>>20, room>>20, err)
			}
			want := uint64(0)
			if test.complete {
				mf.SetCommitLimit(0)
				if err := test.fill(mayRestart, fd); err != nil {
					t.Fatalf("restarted with room to spare: %v", err)
				}
				want = length
			}
			fd.DecRef(ctx)
			var held uint64
			rf.dataMu.RLock()
			for seg := rf.dataSet().FirstSegment(); seg.Ok(); seg = seg.NextSegment() {
				held += seg.Range().Length()
			}
			rf.dataMu.RUnlock()
			if held != want {
				t.Errorf("released, the file holds %d KiB, want %d KiB", held>>10, want>>10)
			}
			if size := rf.size.Load(); size != 0 {
				t.Errorf("released, the file is %d bytes long, want 0", size)
			}
		})
	}
}

// fillWaiter is the context of a task that waits for room under the commit
// limit (see pgalloc.MemoryWaiter) by calling wait.
type fillWaiter struct {
	context.Context
	wait   func() bool
	killed bool
	waits  int
}

// Value implements context.Context.Value.
func (c *fillWaiter) Value(key any) any {
	if key == pgalloc.CtxMemoryWaiter {
		return c
	}
	return c.Context.Value(key)
}

// WaitForMemory implements pgalloc.MemoryWaiter.WaitForMemory.
func (c *fillWaiter) WaitForMemory() bool {
	c.waits++
	return c.wait()
}

// Killed implements pgalloc.MemoryWaiter.Killed.
func (c *fillWaiter) Killed() bool {
	return c.killed
}

// A write or fallocate(2) of 2 MiB or less, for which reserveFillLocked
// reserves no room under the commit limit, fills limited: where the limit
// refuses its pages, its task waits for the family to be within its limit,
// without the file's lock, then tries again, having written nothing. A task
// killed meanwhile returns EINTR, having filled nothing; one interrupted
// otherwise fills past the limit.
func TestSmallFillWaitsForRoom(t *testing.T) {
	const length = hostarch.HugePageSize / 2
	for _, test := range fillLimitTests {
		for _, c := range []struct {
			name                string
			interrupted, killed bool
			wantErr             error
		}{
			{name: "waits, then fills"},
			{name: "killed while it waits", interrupted: true, killed: true, wantErr: linuxerr.EINTR},
			{name: "interrupted while it waits", interrupted: true},
		} {
			t.Run(test.name+" "+c.name, func(t *testing.T) {
				base := contexttest.Context(t)
				fd, cleanup, err := newFileFD(base, 0644)
				if err != nil {
					t.Fatal(err)
				}
				defer cleanup()
				defer fd.DecRef(base)
				rf := fd.Impl().(*regularFileFD).inode().impl.(*regularFile)
				mf := rf.inode.fs.mf
				before := mf.AccountedBytes()
				mf.SetCommitLimitFrom(before, 0)
				defer mf.SetCommitLimit(0)
				waiter := &fillWaiter{Context: context.WithValue(base, pgalloc.CtxSyscallMayRestart, true), killed: c.killed}
				waiter.wait = func() bool {
					if accounted := mf.AccountedBytes(); accounted != before {
						t.Errorf("a fill that waits for room allocated %d KiB first", (accounted-before)>>10)
					}
					locked := make(chan struct{})
					go func() {
						rf.inode.mu.Lock()
						close(locked)
						rf.inode.mu.Unlock()
					}()
					select {
					case <-locked:
					case <-time.After(10 * time.Second):
						t.Errorf("the task waits holding the file's lock")
					}
					if c.interrupted {
						return false
					}
					// The family's limiter brought it within its limit.
					mf.SetCommitLimit(0)
					return true
				}
				n, err := test.fill(waiter, fd, length)
				if waiter.waits != 1 {
					t.Errorf("the task waited %d times, want 1", waiter.waits)
				}
				if c.wantErr != nil {
					if err != c.wantErr || n != 0 {
						t.Fatalf("filling %d KiB: n=%d, err=%v; want 0, %v", length>>10, n, err, c.wantErr)
					}
					if accounted := mf.AccountedBytes(); accounted != before {
						t.Errorf("a fill that failed allocated %d KiB", (accounted-before)>>10)
					}
					if size := fileSize(base, t, fd); size != 0 {
						t.Errorf("a fill that failed left the file %d bytes long", size)
					}
					return
				}
				if n != length || err != nil {
					t.Fatalf("filling %d KiB: n=%d, err=%v; want %d, nil", length>>10, n, err, length)
				}
				if size := fileSize(base, t, fd); size != length {
					t.Errorf("filled, the file is %d bytes long, want %d", size, length)
				}
			})
		}
	}
}

// A small write that has written a byte fills the rest past the limit rather
// than wait: a write writes all its bytes or none.
func TestSmallWriteThatHasWrittenFillsPastTheLimit(t *testing.T) {
	base := contexttest.Context(t)
	fd, cleanup, err := newFileFD(base, 0644)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	defer fd.DecRef(base)
	if n, err := fd.PWrite(base, usermem.BytesIOSequence(make([]byte, hostarch.PageSize)), 0, vfs.WriteOptions{}); n != hostarch.PageSize || err != nil {
		t.Fatalf("writing a page: n=%d, err=%v", n, err)
	}
	mf := fd.Impl().(*regularFileFD).inode().impl.(*regularFile).inode.fs.mf
	mf.SetCommitLimitFrom(mf.AccountedBytes(), 0)
	defer mf.SetCommitLimit(0)
	waiter := &fillWaiter{Context: context.WithValue(base, pgalloc.CtxSyscallMayRestart, true), wait: func() bool { return false }}
	if n, err := fd.PWrite(waiter, usermem.BytesIOSequence(make([]byte, 2*hostarch.PageSize)), 0, vfs.WriteOptions{}); n != 2*hostarch.PageSize || err != nil {
		t.Errorf("writing over a page and a hole with no room: n=%d, err=%v; want %d, nil", n, err, 2*hostarch.PageSize)
	}
	if waiter.waits != 0 {
		t.Errorf("the task waited %d times, want 0", waiter.waits)
	}
}

// A small write over a page that its file shares with another branch since a
// live fork copies it limited, and waits for room as a write to a hole does.
func TestSmallSharedWriteWaitsForRoom(t *testing.T) {
	base := contexttest.Context(t)
	fd, cleanup, err := newFileFD(base, 0644)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	defer fd.DecRef(base)
	if n, err := fd.PWrite(base, usermem.BytesIOSequence(bytes.Repeat([]byte{0x11}, hostarch.PageSize)), 0, vfs.WriteOptions{}); n != hostarch.PageSize || err != nil {
		t.Fatalf("writing a page: n=%d, err=%v", n, err)
	}
	rf := fd.Impl().(*regularFileFD).inode().impl.(*regularFile)
	mf := rf.inode.fs.mf
	mustPrepareLiveFork(t, rf, true /* share */)
	var shared []memmap.FileRange
	rf.dataMu.RLock()
	for seg := rf.dataSet().FirstSegment(); seg.Ok(); seg = seg.NextSegment() {
		shared = append(shared, seg.FileRange())
	}
	rf.dataMu.RUnlock()
	for _, fr := range shared {
		mf.IncRef(fr, 0)
	}
	defer func() {
		for _, fr := range shared {
			mf.DecRef(fr)
		}
	}()
	before := mf.AccountedBytes()
	mf.SetCommitLimitFrom(before, 0)
	defer mf.SetCommitLimit(0)
	waiter := &fillWaiter{Context: context.WithValue(base, pgalloc.CtxSyscallMayRestart, true)}
	waiter.wait = func() bool {
		if accounted := mf.AccountedBytes(); accounted != before {
			t.Errorf("a write that waits for room copied %d KiB first", (accounted-before)>>10)
		}
		mf.SetCommitLimit(0)
		return true
	}
	if n, err := fd.PWrite(waiter, usermem.BytesIOSequence(bytes.Repeat([]byte{0x5a}, hostarch.PageSize)), 0, vfs.WriteOptions{}); n != hostarch.PageSize || err != nil {
		t.Fatalf("writing over a shared page: n=%d, err=%v", n, err)
	}
	if waiter.waits != 1 {
		t.Errorf("the task waited %d times, want 1", waiter.waits)
	}
	if got := fileBytes(base, t, fd, hostarch.PageSize); !bytes.Equal(got, bytes.Repeat([]byte{0x5a}, hostarch.PageSize)) {
		t.Errorf("the write left other bytes")
	}
}

// A small write over pages that its file shares with another branch, which
// it moves through a bounce buffer (see copyInToWithBounce), makes the copies
// and fills of its later chunks past the limit once an earlier chunk has
// written: a write writes all its bytes or none.
func TestSmallSharedWriteThatHasWrittenCopiesPastTheLimit(t *testing.T) {
	const (
		chunk  = diskBounceBytes
		length = 2 * chunk
	)
	base := contexttest.Context(t)
	fd, cleanup, err := newFileFD(base, 0644)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	defer fd.DecRef(base)
	// A page at the start of the second chunk, which a live fork shares.
	if n, err := fd.PWrite(base, usermem.BytesIOSequence(bytes.Repeat([]byte{0x11}, hostarch.PageSize)), chunk, vfs.WriteOptions{}); n != hostarch.PageSize || err != nil {
		t.Fatalf("writing a page: n=%d, err=%v", n, err)
	}
	rf := fd.Impl().(*regularFileFD).inode().impl.(*regularFile)
	mf := rf.inode.fs.mf
	mustPrepareLiveFork(t, rf, true /* share */)
	var shared []memmap.FileRange
	rf.dataMu.RLock()
	for seg := rf.dataSet().FirstSegment(); seg.Ok(); seg = seg.NextSegment() {
		shared = append(shared, seg.FileRange())
	}
	rf.dataMu.RUnlock()
	for _, fr := range shared {
		mf.IncRef(fr, 0)
	}
	defer func() {
		for _, fr := range shared {
			mf.DecRef(fr)
		}
	}()
	// The first chunk, which the file holds of its own.
	if n, err := fd.PWrite(base, usermem.BytesIOSequence(make([]byte, chunk)), 0, vfs.WriteOptions{}); n != chunk || err != nil {
		t.Fatalf("writing the first chunk: n=%d, err=%v", n, err)
	}
	mf.SetCommitLimitFrom(mf.AccountedBytes(), 0)
	defer mf.SetCommitLimit(0)
	waiter := &fillWaiter{Context: context.WithValue(base, pgalloc.CtxSyscallMayRestart, true), wait: func() bool { return false }}
	if n, err := fd.PWrite(waiter, usermem.BytesIOSequence(bytes.Repeat([]byte{0x5a}, length)), 0, vfs.WriteOptions{}); n != length || err != nil {
		t.Errorf("writing %d KiB over a page of the file's own, a shared page and a hole, with no room: n=%d, err=%v; want %d, nil", length>>10, n, err, length)
	}
	if waiter.waits != 0 {
		t.Errorf("the task waited %d times, want 0", waiter.waits)
	}
	if got := fileBytes(base, t, fd, length); !bytes.Equal(got, bytes.Repeat([]byte{0x5a}, length)) {
		t.Errorf("the write left other bytes")
	}
}

// fallocate(2) whose pages the limit refuses after it filled some past its
// file's end, and whose process is killed while it waits for room, leaves the
// file as it was once its file description is released, as one that restarts
// does (see TestFillThatNeverRestartsGivesBack).
func TestRefusedSmallFallocateGivesBack(t *testing.T) {
	const (
		length = hostarch.HugePageSize
		room   = length / 2
	)
	base := contexttest.Context(t)
	fd, cleanup, err := newFileFD(base, 0644)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	rf := fd.Impl().(*regularFileFD).inode().impl.(*regularFile)
	mf := rf.inode.fs.mf
	// A page past the file's end, in the middle of what the fallocate fills,
	// so that it fills two holes.
	if err := fd.Allocate(base, linux.FALLOC_FL_KEEP_SIZE, room, hostarch.PageSize); err != nil {
		t.Fatalf("allocating a page past the end: %v", err)
	}
	before := mf.AccountedBytes()
	mf.SetCommitLimitFrom(before, room)
	defer mf.SetCommitLimit(0)
	waiter := &fillWaiter{Context: context.WithValue(base, pgalloc.CtxSyscallMayRestart, true), killed: true}
	waiter.wait = func() bool {
		if allocated := mf.AccountedBytes() - before; allocated != room {
			t.Errorf("fallocate with room for %d KiB allocated %d KiB before it waited", room>>10, allocated>>10)
		}
		return false
	}
	if err := fd.Allocate(waiter, 0, 0, length); err != linuxerr.EINTR {
		t.Fatalf("fallocate of %d KiB killed while it waits: %v, want EINTR", length>>10, err)
	}
	fd.DecRef(base)
	var held uint64
	rf.dataMu.RLock()
	for seg := rf.dataSet().FirstSegment(); seg.Ok(); seg = seg.NextSegment() {
		held += seg.Range().Length()
	}
	rf.dataMu.RUnlock()
	if held != 0 {
		t.Errorf("released, the file holds %d KiB, want 0", held>>10)
	}
	if size := rf.size.Load(); size != 0 {
		t.Errorf("released, the file is %d bytes long, want 0", size)
	}
}

// A write over pages that its file shares with another branch since a live
// fork copies them (see regularFile.copyOnWriteLocked), and the copies count
// as what the write allocates: it stops at the commit limit, as a write to
// holes does, having written nothing, and its restarts copy the rest.
func TestLargeSharedWriteStopsAtTheCommitLimit(t *testing.T) {
	const (
		length = 64 << 20
		room   = 16 << 20
	)
	ctx := contexttest.Context(t)
	fd, cleanup, err := newFileFD(ctx, 0644)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	defer fd.DecRef(ctx)
	old := bytes.Repeat([]byte{0x11}, length)
	if n, err := fd.PWrite(ctx, usermem.BytesIOSequence(old), 0, vfs.WriteOptions{}); n != length || err != nil {
		t.Fatalf("writing %d MiB: n=%d, err=%v", length>>20, n, err)
	}
	rf := fd.Impl().(*regularFileFD).inode().impl.(*regularFile)
	mf := rf.inode.fs.mf
	mustPrepareLiveFork(t, rf, true /* share */)
	// The other branch's references to the pages, which keep them after the
	// file has copies of its own.
	var shared []memmap.FileRange
	rf.dataMu.RLock()
	for seg := rf.dataSet().FirstSegment(); seg.Ok(); seg = seg.NextSegment() {
		shared = append(shared, seg.FileRange())
	}
	rf.dataMu.RUnlock()
	for _, fr := range shared {
		mf.IncRef(fr, 0)
	}
	defer func() {
		for _, fr := range shared {
			mf.DecRef(fr)
		}
	}()
	before := mf.AccountedBytes()
	mf.SetCommitLimit(before + room)
	defer mf.SetCommitLimit(0)
	mayRestart := context.WithValue(ctx, pgalloc.CtxSyscallMayRestart, true)
	write := func() (int64, error) {
		return fd.PWrite(mayRestart, usermem.BytesIOSequence(bytes.Repeat([]byte{0x5a}, length)), 0, vfs.WriteOptions{})
	}
	n, err := write()
	if n != 0 || !linuxerr.Equals(linuxerr.ERESTARTNOINTR, err) {
		t.Fatalf("writing %d MiB over shared pages with room for %d MiB: n=%d, err=%v; want 0, ERESTARTNOINTR", length>>20, room>>20, n, err)
	}
	if allocated := mf.AccountedBytes() - before; allocated < room || allocated > room+hostarch.HugePageSize {
		t.Errorf("writing over shared pages with room for %d KiB allocated %d KiB before restarting", room>>10, allocated>>10)
	}
	if got := fileBytes(ctx, t, fd, length); !bytes.Equal(got, old) {
		t.Errorf("a write that restarts changed the file")
	}
	restarts := 0
	for {
		n, err = write()
		if !linuxerr.Equals(linuxerr.ERESTARTNOINTR, err) {
			break
		}
		if n != 0 {
			t.Fatalf("a restarted write wrote %d bytes before restarting again", n)
		}
		if restarts++; restarts > (length-room)/hostarch.HugePageSize {
			t.Fatalf("writing restarted %d times with no room, allocating %d KiB", restarts, (mf.AccountedBytes()-before)>>10)
		}
	}
	if n != length || err != nil {
		t.Fatalf("writing restarted %d times, then n=%d, err=%v; want %d, nil", restarts, n, err, length)
	}
	if allocated := mf.AccountedBytes() - before; allocated != length {
		t.Errorf("writing %d KiB over shared pages allocated %d KiB", length>>10, allocated>>10)
	}
	if got := fileBytes(ctx, t, fd, length); !bytes.Equal(got, bytes.Repeat([]byte{0x5a}, length)) {
		t.Errorf("the restarted write left other bytes")
	}
	rf.dataMu.RLock()
	stillShared := rf.cow != nil
	rf.dataMu.RUnlock()
	if stillShared {
		t.Errorf("the write left pages shared")
	}
}

// A file that a process makes counts madeFileBytes against its family's
// memory limit as it is made, as the file that open(2) makes, a directory, a
// named pipe, a symbolic link, a hard link or a memfd does, until the limit is
// next set from a check of the cgroup; see countFile.
func TestMadeFilesCountAgainstTheCommitLimit(t *testing.T) {
	ctx := contexttest.Context(t)
	creds := auth.CredentialsFromContext(ctx)
	vfsObj, root, cleanup, err := newTmpfsRoot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	pop := func(name string) *vfs.PathOperation {
		return &vfs.PathOperation{Root: root, Start: root, Path: fspath.Parse(name)}
	}
	open := func(name string) error {
		fd, err := vfsObj.OpenAt(ctx, creds, pop(name), &vfs.OpenOptions{Flags: linux.O_RDWR | linux.O_CREAT | linux.O_EXCL, Mode: linux.ModeRegular | 0644})
		if err == nil {
			fd.DecRef(ctx)
		}
		return err
	}
	if err := open("linked"); err != nil {
		t.Fatal(err)
	}
	mf := pgalloc.MemoryFileFromContext(ctx)
	defer mf.SetCommitLimit(0)
	for _, maker := range []struct {
		name string
		make func(name string) error
	}{
		{"open", open},
		{"mkdir", func(name string) error {
			return vfsObj.MkdirAt(ctx, creds, pop(name), &vfs.MkdirOptions{Mode: linux.ModeDirectory | 0755})
		}},
		{"mknod", func(name string) error {
			return vfsObj.MknodAt(ctx, creds, pop(name), &vfs.MknodOptions{Mode: linux.ModeNamedPipe | 0644})
		}},
		{"symlink", func(name string) error {
			return vfsObj.SymlinkAt(ctx, creds, pop(name), "linked")
		}},
		{"link", func(name string) error {
			return vfsObj.LinkAt(ctx, creds, pop("linked"), pop(name))
		}},
		{"memfd", func(name string) error {
			fd, err := NewMemfd(ctx, creds, root.Mount(), false /* allowSeals */, name)
			if err == nil {
				fd.DecRef(ctx)
			}
			return err
		}},
	} {
		t.Run(maker.name, func(t *testing.T) {
			// Room for two files.
			mf.SetCommitLimitFrom(mf.AccountedBytes(), 2*madeFileBytes)
			for i := 0; i < 3; i++ {
				if mf.OverCommitLimit() {
					t.Fatalf("over the commit limit after making %d files with room for 2", i)
				}
				if err := maker.make(fmt.Sprintf("%s-%d", maker.name, i)); err != nil {
					t.Fatal(err)
				}
			}
			if !mf.OverCommitLimit() {
				t.Error("making 3 files with room for 2 leaves the family within its commit limit")
			}
			mf.SetCommitLimitFrom(mf.AccountedBytes(), 2*madeFileBytes)
			if mf.OverCommitLimit() {
				t.Error("files made before the limit was set count against it")
			}
		})
	}
}
