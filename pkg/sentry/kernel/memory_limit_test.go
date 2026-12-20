// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package kernel

import (
	"fmt"
	"math"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/sentry/contexttest"
	"gvisor.dev/gvisor/pkg/sentry/fsimpl/nsfs"
	"gvisor.dev/gvisor/pkg/sentry/inet"
	"gvisor.dev/gvisor/pkg/sentry/kernel/auth"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/mm"
	"gvisor.dev/gvisor/pkg/sentry/pgalloc"
	"gvisor.dev/gvisor/pkg/sentry/platform"
	sentrytime "gvisor.dev/gvisor/pkg/sentry/time"
	"gvisor.dev/gvisor/pkg/sentry/usage"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
)

// cgroupFile stands in for a cgroup's file.
func cgroupFile(t *testing.T) *os.File {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "cgroup-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

func setCgroupFile(t *testing.T, f *os.File, content string) {
	t.Helper()
	if err := f.Truncate(0); err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte(content), 0); err != nil {
		t.Fatal(err)
	}
}

// newTestLimiter returns a memoryLimiter keeping mf within limits, each with
// slack.
func newTestLimiter(mf *pgalloc.MemoryFile, slack uint64, limits ...*MemoryLimit) *memoryLimiter {
	l := &memoryLimiter{mf: mf, kernels: make(map[*Kernel]struct{})}
	for _, limit := range limits {
		l.domains = append(l.domains, &memoryDomain{limit: limit, slack: slack})
	}
	return l
}

// What counts against a cgroup's limit is its memory and swap but the file
// cache and slab its reclaim may take. A family may allocate what its cgroup
// may still hold, less the slack, before it checks again, and is over its
// limit once it holds more than the limit less the slack.
func TestMemoryLimiterCheck(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "memory-")
	if err != nil {
		t.Fatal(err)
	}
	mf, err := pgalloc.NewMemoryFile(file, pgalloc.MemoryFileOpts{
		DelayedEviction:         pgalloc.DelayedEvictionDisabled,
		DisableIMAWorkAround:    true,
		DisableMemoryAccounting: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mf.Destroy()
	const mib = 1 << 20
	current, stat, swap := cgroupFile(t), cgroupFile(t), cgroupFile(t)
	l := newTestLimiter(mf, 32*mib, &MemoryLimit{Total: 256 * mib, Current: current, Stat: stat, SwapCurrent: swap})
	// 150 MiB of memory, 30 MiB of it file cache and slab, and 50 MiB of
	// swap: 170 MiB counts, 54 MiB short of the limit less the slack.
	setCgroupFile(t, current, fmt.Sprintf("%d\n", 150*mib))
	setCgroupFile(t, stat, fmt.Sprintf("anon %d\nfile %d\nactive_file %d\ninactive_file %d\nshmem %d\nslab_reclaimable %d\n", 60*mib, 80*mib, 16*mib, 8*mib, 50*mib, 6*mib))
	setCgroupFile(t, swap, fmt.Sprintf("%d\n", 50*mib))
	if used, swap, err := l.domains[0].used(); err != nil || used != 170*mib || swap != 50*mib {
		t.Fatalf("used() = %d MiB, %d MiB of swap, %v; want 170 MiB, 50 MiB of swap", used/mib, swap/mib, err)
	}
	if !l.check() {
		t.Fatal("check() says a family 54 MiB short of its limit is over it")
	}
	if mf.OverCommitLimit() {
		t.Fatal("a family that has allocated nothing since its check may not allocate")
	}
	if _, err := mf.Allocate(50*mib, pgalloc.AllocOpts{Kind: usage.Anonymous, Mode: pgalloc.AllocateAndCommit}); err != nil {
		t.Fatal(err)
	}
	if mf.OverCommitLimit() {
		t.Error("allocating 50 of the 54 MiB its cgroup may still hold has a family checked")
	}
	if _, err := mf.Allocate(8*mib, pgalloc.AllocOpts{Kind: usage.Anonymous, Mode: pgalloc.AllocateAndCommit}); err != nil {
		t.Fatal(err)
	}
	if !mf.OverCommitLimit() {
		t.Error("allocating past what its cgroup may still hold does not have a family checked")
	}
	// The cgroup now holds the 58 MiB committed, 228 MiB that count.
	setCgroupFile(t, current, fmt.Sprintf("%d\n", 208*mib))
	if l.check() {
		t.Error("check() says a family 4 MiB over its limit less the slack is within it")
	}
}

// A family is within its limit only with room under it for a fault's
// allocation: a fault refused for want of room waits for the family to be
// within its limit, then faults again (see pgalloc.AllocOpts.Limited), which,
// with less room, it would be again and again, as the out-of-memory killer,
// finding the family within its limit, would kill nothing.
func TestMemoryLimiterLeavesRoomForAFault(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "memory-")
	if err != nil {
		t.Fatal(err)
	}
	mf, err := pgalloc.NewMemoryFile(file, pgalloc.MemoryFileOpts{
		DelayedEviction:         pgalloc.DelayedEvictionDisabled,
		DisableIMAWorkAround:    true,
		DisableMemoryAccounting: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mf.Destroy()
	const mib = 1 << 20
	current, stat := cgroupFile(t), cgroupFile(t)
	l := newTestLimiter(mf, 32*mib, &MemoryLimit{Total: 256 * mib, Memory: 256 * mib, Current: current, Stat: stat})
	setCgroupFile(t, stat, "anon 0\nactive_file 0\ninactive_file 0\nslab_reclaimable 0\n")
	// The limit less the slack is 224 MiB.
	setCgroupFile(t, current, fmt.Sprintf("%d\n", 223*mib))
	if l.check() {
		t.Error("check() says a family 1 MiB short of its limit less the slack is within it")
	}
	setCgroupFile(t, current, fmt.Sprintf("%d\n", 222*mib))
	if !l.check() {
		t.Fatal("check() says a family 2 MiB short of its limit less the slack is over it")
	}
	if room, _ := mf.CommitHeadroom(); room != 2*mib {
		t.Errorf("CommitHeadroom() = %d KiB, want 2 MiB", room>>10)
	}
	fr, err := mf.Allocate(2*mib, pgalloc.AllocOpts{Kind: usage.Anonymous, Limited: true})
	if err != nil {
		t.Fatalf("a fault's allocation of 2 MiB with room for it: %v", err)
	}
	mf.SetCommitLimit(0)
	mf.DecRef(fr)
}

// A family holds what its MemoryFile has allocated but not committed, which
// its cgroup shows only once its processes touch it, as well as what the
// cgroup holds, and what they touched it holds once.
func TestMemoryLimiterCountsUncommittedMemory(t *testing.T) {
	// A memfd, as a MemoryFile's is, whose blocks are its pages alone.
	fd, err := unix.MemfdCreate("memory-limit-test", 0)
	if err != nil {
		t.Fatal(err)
	}
	file := os.NewFile(uintptr(fd), "memory-limit-test")
	mf, err := pgalloc.NewMemoryFile(file, pgalloc.MemoryFileOpts{
		DelayedEviction:         pgalloc.DelayedEvictionDisabled,
		DisableIMAWorkAround:    true,
		DisableMemoryAccounting: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mf.Destroy()
	const mib = 1 << 20
	current, stat := cgroupFile(t), cgroupFile(t)
	l := newTestLimiter(mf, 32*mib, &MemoryLimit{Total: 256 * mib, Memory: 256 * mib, Current: current, Stat: stat})
	setCgroupFile(t, stat, "anon 0\nactive_file 0\ninactive_file 0\nslab_reclaimable 0\n")
	checkHeld := func(step string, wantMiB uint64, wantWithin bool, wantRoomMiB uint64) {
		t.Helper()
		c := l.checkUsed()
		used, within := c.used, c.within
		if used != wantMiB*mib || within != wantWithin {
			t.Fatalf("%s: checkUsed() = %d MiB, within %t; want %d MiB, within %t", step, used/mib, within, wantMiB, wantWithin)
		}
		if !within {
			return
		}
		if room, limited := mf.CommitHeadroom(); room != wantRoomMiB*mib || !limited {
			t.Fatalf("%s: CommitHeadroom() = %d MiB, %t; want %d MiB, true", step, room/mib, limited, wantRoomMiB)
		}
	}
	// The cgroup holds 100 MiB, and the family populates a 100 MiB mapping
	// its processes have yet to touch: it holds 200 MiB, and may allocate the
	// 24 MiB left short of its limit less the slack, not 124.
	setCgroupFile(t, current, fmt.Sprintf("%d\n", 100*mib))
	fr, err := mf.Allocate(100*mib, pgalloc.AllocOpts{Kind: usage.Anonymous, Mode: pgalloc.AllocateCallerIndirectCommit})
	if err != nil {
		t.Fatal(err)
	}
	checkHeld("populated", 200, true, 24)
	// Touching the mapping commits it, and the cgroup holds it.
	if err := unix.Fallocate(int(file.Fd()), 0, int64(fr.Start), int64(fr.Length())); err != nil {
		t.Skipf("committing the MemoryFile's pages: %v", err)
	}
	setCgroupFile(t, current, fmt.Sprintf("%d\n", 200*mib))
	checkHeld("touched", 200, true, 24)
	// Allocating 30 MiB more, which the cgroup shows none of, takes it over.
	if _, err := mf.Allocate(30*mib, pgalloc.AllocOpts{Kind: usage.Anonymous}); err != nil {
		t.Fatal(err)
	}
	if !mf.OverCommitLimit() {
		t.Error("allocating past what its cgroup may still hold does not have a family checked")
	}
	checkHeld("allocated past the limit", 230, false, 0)
}

// A family over its limit frees the restored memory that no branch uses any
// more, which it keeps for its later restores, before it kills a process.
func TestMemoryLimiterFreesUnusedRestoredMemoryFirst(t *testing.T) {
	fd, err := unix.MemfdCreate("memory-limit-test", 0)
	if err != nil {
		t.Fatal(err)
	}
	mf, err := pgalloc.NewMemoryFile(os.NewFile(uintptr(fd), "memory-limit-test"), pgalloc.MemoryFileOpts{
		DelayedEviction:         pgalloc.DelayedEvictionDisabled,
		DisableIMAWorkAround:    true,
		DisableMemoryAccounting: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mf.Destroy()
	// A unit a rehydration installed, every page of which its branch has
	// since copied out or freed: only the family's cache of it keeps it.
	var object pgalloc.SparseChunkObjectID
	object[0] = 1
	var allocator pgalloc.LogicalAllocatorID
	allocator[0] = 1
	installation, err := mf.InstallSparseChunks([]pgalloc.SparseChunkInstall{{
		Object: object,
		Kind:   usage.Anonymous,
		Runs: []pgalloc.SparseChunkRun{{
			Pages:   1,
			Page:    pgalloc.LogicalPageID{Allocator: allocator, Sequence: 7 * uint64(pgalloc.PagesPerSparseChunk())},
			Version: pgalloc.PageVersionID{Allocator: allocator, Sequence: 30},
		}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := installation.Commit(); err != nil {
		t.Fatal(err)
	}
	unit := mf.AccountedBytes()
	if unit == 0 {
		t.Fatal("the installed unit is not accounted")
	}
	// The cgroup holds 100 MiB, short of the limit less the slack and a
	// fault's room by half the unit, which takes the family over it.
	const mib = 1 << 20
	current, stat := cgroupFile(t), cgroupFile(t)
	setCgroupFile(t, current, fmt.Sprintf("%d\n", 100*mib))
	setCgroupFile(t, stat, "anon 0\nactive_file 0\ninactive_file 0\nslab_reclaimable 0\n")
	total := 100*mib + unit/2 + 4*mib + faultAllocMax
	l := newTestLimiter(mf, 4*mib, &MemoryLimit{Total: total, Memory: total, Current: current, Stat: stat})
	if l.check() {
		t.Fatal("check() says a family that the unit takes over its limit is within it")
	}
	select {
	case <-l.outOfMemory():
	case <-time.After(10 * time.Second):
		t.Fatal("the family is still over its limit after 10 s")
	}
	l.mu.Lock()
	gaveUp := l.gaveUp
	l.mu.Unlock()
	if gaveUp {
		t.Error("the family went to kill a process, and found none, rather than free the unit")
	}
	if !l.check() {
		t.Error("check() says the family is over its limit after freeing the unit")
	}
	if _, ok := mf.SparseChunkRange(object); ok {
		t.Error("the unit is still resident")
	}
	if reclaimed := mf.ReclaimedSparseChunks(); len(reclaimed) != 1 || reclaimed[0] != object {
		t.Errorf("ReclaimedSparseChunks() = %x; want the unit's, for ttcd's image pruning", reclaimed)
	}
}

// A cgroup that may swap holds no more than the swap free on the host lets it:
// its memory limit, the swap it holds and the host's free swap but the slack,
// if less than its limit. With unlimited swap, that is all it holds.
func TestMemoryLimiterTotal(t *testing.T) {
	const mib = 1 << 20
	current, stat, swap, meminfo := cgroupFile(t), cgroupFile(t), cgroupFile(t), cgroupFile(t)
	setMeminfo := func(freeMiB uint64) {
		setCgroupFile(t, meminfo, fmt.Sprintf("MemTotal:       16000000 kB\nSwapCached:        12345 kB\nSwapTotal:       4019196 kB\nSwapFree:      %8d kB\nZswap:                 0 kB\n", freeMiB<<10))
	}
	for _, test := range []struct {
		name    string
		limit   MemoryLimit
		swapMiB uint64
		freeMiB uint64
		want    uint64
	}{
		{
			name:    "host swap short of the limit",
			limit:   MemoryLimit{Total: 2048 * mib, Memory: 1024 * mib},
			swapMiB: 100,
			freeMiB: 300,
			want:    1424 * mib,
		},
		{
			name:    "host swap enough for the limit",
			limit:   MemoryLimit{Total: 2048 * mib, Memory: 1024 * mib},
			swapMiB: 100,
			freeMiB: 2000,
			want:    2048 * mib,
		},
		{
			name:  "no host swap",
			limit: MemoryLimit{Total: 2048 * mib, Memory: 1024 * mib},
			want:  1024 * mib,
		},
		{
			name:    "unlimited swap",
			limit:   MemoryLimit{Total: math.MaxUint64, Memory: 1024 * mib},
			swapMiB: 700,
			freeMiB: 300,
			want:    2024 * mib,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			test.limit.Current, test.limit.Stat, test.limit.SwapCurrent, test.limit.HostMeminfo = current, stat, swap, meminfo
			d := &memoryDomain{limit: &test.limit, slack: 10 * mib}
			setMeminfo(test.freeMiB + 10)
			if got, err := d.total(test.swapMiB * mib); err != nil || got != test.want {
				t.Errorf("total() = %d MiB, %v; want %d MiB", got/mib, err, test.want/mib)
			}
		})
	}
	// Without the host's meminfo, or swap, the cgroup's limit is all there is.
	d := &memoryDomain{limit: &MemoryLimit{Total: 2048 * mib, Memory: 1024 * mib, Current: current, Stat: stat, SwapCurrent: swap}}
	if got, err := d.total(0); err != nil || got != 2048*mib {
		t.Errorf("total() without meminfo = %d MiB, %v; want 2048 MiB", got/mib, err)
	}
	setCgroupFile(t, meminfo, "MemTotal:       16000000 kB\n")
	d.limit.HostMeminfo = meminfo
	if _, err := d.total(0); err == nil {
		t.Error("total() with a meminfo without SwapFree succeeded")
	}
}

// A family whose cgroup can hold less than its limit, as the host has little
// swap free, is over its limit once it holds what its cgroup can, less the
// slack, which is at most an eighth of that.
func TestMemoryLimiterCheckHostSwap(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "memory-")
	if err != nil {
		t.Fatal(err)
	}
	mf, err := pgalloc.NewMemoryFile(file, pgalloc.MemoryFileOpts{
		DelayedEviction:         pgalloc.DelayedEvictionDisabled,
		DisableIMAWorkAround:    true,
		DisableMemoryAccounting: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mf.Destroy()
	const mib = 1 << 20
	current, stat, swap, meminfo := cgroupFile(t), cgroupFile(t), cgroupFile(t), cgroupFile(t)
	l := newTestLimiter(mf, 64*mib, &MemoryLimit{Total: 2048 * mib, Memory: 256 * mib, Current: current, Stat: stat, SwapCurrent: swap, HostMeminfo: meminfo})
	// 256 MiB of memory and 100 MiB of swap, with 104 MiB of swap free on the
	// host, 40 MiB of it beyond the slack: the cgroup can hold 396 MiB, and
	// the family is over its limit from an eighth of that short of it, 346.5
	// MiB.
	setCgroupFile(t, current, fmt.Sprintf("%d\n", 256*mib))
	setCgroupFile(t, stat, "anon 0\nactive_file 0\ninactive_file 0\nslab_reclaimable 0\n")
	setCgroupFile(t, swap, fmt.Sprintf("%d\n", 100*mib))
	setCgroupFile(t, meminfo, fmt.Sprintf("SwapTotal: %d kB\nSwapFree: %d kB\n", 4096<<10, 104<<10))
	if c := l.checkUsed(); c.within || c.used != 356*mib || c.total != 396*mib {
		t.Errorf("checkUsed() = %d MiB of %d MiB, within %t; want 356 MiB of 396 MiB, over", c.used/mib, c.total/mib, c.within)
	}
	// With 2 GiB of swap free, the limit is the cgroup's.
	setCgroupFile(t, meminfo, fmt.Sprintf("SwapTotal: %d kB\nSwapFree: %d kB\n", 4096<<10, 2048<<10))
	if c := l.checkUsed(); !c.within || c.total != 2048*mib {
		t.Errorf("checkUsed() = %d MiB of %d MiB, within %t; want within 2048 MiB", c.used/mib, c.total/mib, c.within)
	}
}

// A family over its limit kills a process only once nothing frees memory any
// more: not while what was freed is being released, nor while the processes it
// killed exit, which took 0.2 s with the Sentry swapped out, nor before what
// its cgroup holds had time to show their memory gone. A family whose last
// victim took most of that time to exit killed its init.
func TestMemoryReclaimStalled(t *testing.T) {
	const mib = 1 << 20
	t0 := time.Now()
	killed := memoryReclaim{killed: true, least: 250 * mib, progressAt: t0}
	type step struct {
		ms      int
		usedMiB uint64
		exited  bool
		waste   bool
		kill    bool
	}
	for _, test := range []struct {
		name  string
		r     memoryReclaim
		steps []step
	}{
		{
			name:  "nothing killed, nothing freeing memory",
			r:     memoryReclaim{least: math.MaxUint64},
			steps: []step{{0, 240, true, false, true}},
		},
		{
			name: "nothing killed, what was freed being released",
			r:    memoryReclaim{least: math.MaxUint64},
			steps: []step{
				{0, 240, true, true, false},
				{10, 240, true, false, true},
			},
		},
		{
			name: "nothing killed, a release freeing too little",
			r:    memoryReclaim{least: math.MaxUint64},
			steps: []step{
				{0, 240, true, true, false},
				{1000, 200, true, true, false},
				{2999, 200, true, true, false},
				{3000, 200, true, true, true},
			},
		},
		{
			name: "a killed process slow to exit",
			r:    killed,
			steps: []step{
				{240, 250, false, false, false},
				{242, 250, true, true, false},
				{260, 250, true, false, false},
				{509, 250, true, false, false},
				{510, 250, true, false, true},
			},
		},
		{
			name: "a killed process that does not exit",
			r:    killed,
			steps: []step{
				{1999, 250, false, false, false},
				{2000, 250, false, false, true},
			},
		},
		{
			name: "a killed process shrinking as it exits",
			r:    killed,
			steps: []step{
				{1500, 240, false, false, false},
				{3499, 240, false, false, false},
				{3500, 240, false, false, true},
			},
		},
		{
			name: "what the cgroup holds shrinking after the exit",
			r:    killed,
			steps: []step{
				{10, 250, true, false, false},
				{200, 200, true, false, false},
				{449, 200, true, false, false},
				{450, 200, true, false, true},
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			r := test.r
			for _, s := range test.steps {
				now := t0.Add(time.Duration(s.ms) * time.Millisecond)
				if got := r.stalled(now, s.usedMiB*mib, s.exited, s.waste); got != s.kill {
					t.Fatalf("at %d ms, holding %d MiB, exited %t, waste %t: stalled() = %t, want %t", s.ms, s.usedMiB, s.exited, s.waste, got, s.kill)
				}
			}
		})
	}
}

// A family over its limit again soon after it killed processes for it, as
// after what its cgroup holds dipped under its limit for a moment, goes on
// waiting for their memory rather than killing another: it killed its init
// while the process it killed first still exited. Once they have exited and a
// while has passed, it kills at once.
func TestMemoryReclaimWaitsForEarlierVictims(t *testing.T) {
	const mib = 1 << 20
	t0 := time.Now()
	at := func(ms int) time.Time { return t0.Add(time.Duration(ms) * time.Millisecond) }
	victim := &ThreadGroup{threadGroupNode: threadGroupNode{pidns: &PIDNamespace{owner: &TaskSet{}}, liveTasks: 1}}
	l := &memoryLimiter{
		victims:   []*ThreadGroup{victim},
		reclaimed: memoryReclaim{killed: true, killedAt: t0, least: 250 * mib, progressAt: t0},
	}
	victims, r := l.startReclaim(at(300))
	if len(victims) != 1 || !r.killed {
		t.Fatalf("startReclaim() = %d processes, killed %t; want the process that exits, killed", len(victims), r.killed)
	}
	if r.stalled(at(300), 250*mib, allExited(victims), false) {
		t.Error("killed another process while the one killed before exits")
	}
	victim.liveTasks = 0
	victims, r = l.startReclaim(at(1000))
	if len(victims) != 1 {
		t.Fatalf("startReclaim() = %d processes; want the process that exited 1 s after it was killed", len(victims))
	}
	if r.stalled(at(1000), 250*mib, allExited(victims), false) {
		t.Error("killed another process before what the cgroup holds had time to show the memory freed")
	}
	if !r.stalled(at(1250), 250*mib, allExited(victims), false) {
		t.Error("did not kill another process once the cgroup had time to show the memory freed")
	}
	if victims, r := l.startReclaim(at(2000)); len(victims) != 0 || r.killed {
		t.Errorf("startReclaim() = %d processes, killed %t; want none, 2 s after the process killed before", len(victims), r.killed)
	}
}

// newMemfdMemoryFile returns a MemoryFile on a memfd, whose blocks are its
// committed pages alone.
func newMemfdMemoryFile(t *testing.T) *pgalloc.MemoryFile {
	t.Helper()
	fd, err := unix.MemfdCreate("memory-limit-test", 0)
	if err != nil {
		t.Fatal(err)
	}
	mf, err := pgalloc.NewMemoryFile(os.NewFile(uintptr(fd), "memory-limit-test"), pgalloc.MemoryFileOpts{
		DelayedEviction:         pgalloc.DelayedEvictionDisabled,
		DisableIMAWorkAround:    true,
		DisableMemoryAccounting: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mf.Destroy)
	return mf
}

// A family with no limit of its own keeps within the host's memory and swap,
// less a slack and a reserve for the host's other processes, as long as it
// holds at least half of what the host has in use: out of memory, the host
// would kill the Sentry, holding the most, every branch with it. Holding less,
// it leaves the host to kill, which kills another process, holding more, as
// the family would otherwise kill its processes one after another for one
// that is not its own.
func TestMemoryLimiterHost(t *testing.T) {
	const mib = 1 << 20
	mf := newMemfdMemoryFile(t)
	// The family commits 160 MiB.
	if _, err := mf.Allocate(160*mib, pgalloc.AllocOpts{Kind: usage.Anonymous, Mode: pgalloc.AllocateAndCommit}); err != nil {
		t.Fatal(err)
	}
	if committed, err := mf.TotalUsage(); err != nil || committed != 160*mib {
		t.Skipf("the memfd shows %d MiB committed, %v; want 160 MiB", committed/mib, err)
	}
	meminfo := cgroupFile(t)
	// A host with 512 MiB of memory and no swap: the slack is 16 MiB and the
	// reserve 8 MiB, so that the family is out of memory with 488 MiB in use.
	setHost := func(availableMiB uint64) {
		setCgroupFile(t, meminfo, fmt.Sprintf("MemTotal:         524288 kB\nMemFree:          %d kB\nMemAvailable:     %d kB\nSwapTotal:             0 kB\nSwapFree:              0 kB\n", availableMiB<<10, availableMiB<<10))
	}
	l := newTestLimiter(mf, 0, &MemoryLimit{Name: "the host's memory", Host: true, Shared: true, HostMeminfo: meminfo})
	// 312 MiB in use, the family's 160 among them: it may allocate 176 MiB.
	setHost(200)
	if c := l.checkUsed(); !c.within || c.used != 312*mib || c.total != 512*mib {
		t.Fatalf("checkUsed() = %d MiB of %d MiB, within %t; want within, 312 MiB of 512 MiB", c.used/mib, c.total/mib, c.within)
	}
	if room, limited := mf.CommitHeadroom(); !limited || room != 176*mib {
		t.Errorf("CommitHeadroom() = %d MiB, %t; want 176 MiB", room/mib, limited)
	}
	// 502 MiB in use, 342 of them not the family's: the host would kill
	// another process than the Sentry, and the family may allocate as it
	// would without a limit.
	setHost(10)
	if !l.check() {
		t.Error("check() says a family holding a third of a host out of memory is over its limit")
	}
	if _, limited := mf.CommitHeadroom(); limited {
		t.Error("a family holding a third of a host out of memory may not allocate what the host lets it")
	}
	// The family allocates 1 GiB, as a restore does, which it has yet to
	// load: the host holds none of it, and it is within the host's memory
	// while the host has some available, ...
	if _, err := mf.Allocate(1024*mib, pgalloc.AllocOpts{Kind: usage.Anonymous, Mode: pgalloc.AllocateCallerIndirectCommit}); err != nil {
		t.Fatal(err)
	}
	setHost(200)
	if c := l.checkUsed(); !c.within || c.used != 312*mib {
		t.Errorf("checkUsed() = %d MiB, within %t; want within, 312 MiB, with 1 GiB allocated and not committed", c.used/mib, c.within)
	}
	// ... and once it commits 200 MiB more of its own, 502 MiB in use, 360
	// of them its own, more than the rest, it is over it.
	if _, err := mf.Allocate(200*mib, pgalloc.AllocOpts{Kind: usage.Anonymous, Mode: pgalloc.AllocateAndCommit}); err != nil {
		t.Fatal(err)
	}
	setHost(10)
	if c := l.checkUsed(); c.within || c.used != 502*mib || c.name != "the host's memory" {
		t.Errorf("checkUsed() = %d MiB of %q, within %t; want over, with 502 MiB of the host's memory in use", c.used/mib, c.name, c.within)
	}
	// Once the host has memory available again, the family may allocate it.
	setHost(300)
	if !l.check() {
		t.Error("check() says a family is over its limit with 300 MiB of the host's memory available")
	}
}

// A family keeps within each of its limits: what it may allocate before it
// checks again is what the limit nearest to full lets it, and it is over its
// own cgroup's limit whatever else holds memory, but over a shared one only
// while it holds at least half of what counts against it.
func TestMemoryLimiterSharedCgroup(t *testing.T) {
	const mib = 1 << 20
	mf := newMemfdMemoryFile(t)
	if _, err := mf.Allocate(64*mib, pgalloc.AllocOpts{Kind: usage.Anonymous, Mode: pgalloc.AllocateAndCommit}); err != nil {
		t.Fatal(err)
	}
	if committed, err := mf.TotalUsage(); err != nil || committed != 64*mib {
		t.Skipf("the memfd shows %d MiB committed, %v; want 64 MiB", committed/mib, err)
	}
	ownCurrent, ownStat, current, stat := cgroupFile(t), cgroupFile(t), cgroupFile(t), cgroupFile(t)
	noCache := "anon 0\nactive_file 0\ninactive_file 0\nslab_reclaimable 0\n"
	setCgroupFile(t, ownStat, noCache)
	setCgroupFile(t, stat, noCache)
	own := &MemoryLimit{Name: "its cgroup's limit", Total: 256 * mib, Memory: 256 * mib, Current: ownCurrent, Stat: ownStat}
	enclosing := &MemoryLimit{Name: "the limit of the cgroup holding it", Total: 512 * mib, Memory: 512 * mib, Current: current, Stat: stat, Shared: true}
	l := newTestLimiter(mf, 16*mib, own, enclosing)
	// Its own cgroup holds 64 MiB, 176 short of its limit less the slack, and
	// the enclosing one 400 MiB, 96 short: the enclosing one is nearest.
	setCgroupFile(t, ownCurrent, fmt.Sprintf("%d\n", 64*mib))
	setCgroupFile(t, current, fmt.Sprintf("%d\n", 400*mib))
	if c := l.checkUsed(); !c.within || c.name != enclosing.Name {
		t.Fatalf("checkUsed() = %q, within %t; want within, nearest %q", c.name, c.within, enclosing.Name)
	}
	if room, limited := mf.CommitHeadroom(); !limited || room != 96*mib {
		t.Errorf("CommitHeadroom() = %d MiB, %t; want 96 MiB", room/mib, limited)
	}
	// The enclosing cgroup is full, the family's 64 MiB of its 500: the
	// family is within its limits, and what its own cgroup lets it allocate.
	setCgroupFile(t, current, fmt.Sprintf("%d\n", 500*mib))
	if c := l.checkUsed(); !c.within || c.name != own.Name {
		t.Errorf("checkUsed() = %q, within %t; want within, nearest %q, leaving the full shared cgroup to the host", c.name, c.within, own.Name)
	}
	if room, limited := mf.CommitHeadroom(); !limited || room != 176*mib {
		t.Errorf("CommitHeadroom() = %d MiB, %t; want 176 MiB", room/mib, limited)
	}
	// The family's own cgroup is full: it is over its limit, whatever else
	// the enclosing cgroup holds.
	setCgroupFile(t, ownCurrent, fmt.Sprintf("%d\n", 250*mib))
	if c := l.checkUsed(); c.within || c.name != own.Name {
		t.Errorf("checkUsed() = %q, within %t; want over %q", c.name, c.within, own.Name)
	}
	// With its own cgroup's limit raised to 2 GiB, the family commits 192
	// MiB more: the enclosing cgroup, full, holds more of the family's memory
	// than else, and the family is over its limit. Memory it has allocated
	// and not committed counts against its own cgroup's limit, not the
	// enclosing one's.
	own.Total, own.Memory = 2048*mib, 2048*mib
	if _, err := mf.Allocate(192*mib, pgalloc.AllocOpts{Kind: usage.Anonymous, Mode: pgalloc.AllocateAndCommit}); err != nil {
		t.Fatal(err)
	}
	if _, err := mf.Allocate(100*mib, pgalloc.AllocOpts{Kind: usage.Anonymous, Mode: pgalloc.AllocateCallerIndirectCommit}); err != nil {
		t.Fatal(err)
	}
	setCgroupFile(t, ownCurrent, fmt.Sprintf("%d\n", 256*mib))
	setCgroupFile(t, current, fmt.Sprintf("%d\n", 500*mib))
	if c := l.checkUsed(); c.within || c.name != enclosing.Name || c.used != 500*mib {
		t.Errorf("checkUsed() = %d MiB of %q, within %t; want over %q, 500 MiB", c.used/mib, c.name, c.within, enclosing.Name)
	}
	setCgroupFile(t, current, fmt.Sprintf("%d\n", 300*mib))
	if c := l.checkUsed(); !c.within || c.name != enclosing.Name || c.used != 300*mib {
		t.Errorf("checkUsed() = %d MiB of %q, within %t; want within, nearest %q, 300 MiB", c.used/mib, c.name, c.within, enclosing.Name)
	}
}

// What populations allocated counts against a shared limit until the host
// holds it, which the family's other memory not yet committed does not: the
// processes of stress-ng's mmapfork had allocated 1.7 GiB of populated pages
// that the cgroup holding the family did not show yet when the limiter
// checked, which let the family allocate as much again, and the host killed
// the Sentry.
func TestMemoryLimiterCountsPopulationsAgainstSharedLimits(t *testing.T) {
	const mib = 1 << 20
	mf := newMemfdMemoryFile(t)
	if _, err := mf.Allocate(64*mib, pgalloc.AllocOpts{Kind: usage.Anonymous, Mode: pgalloc.AllocateAndCommit}); err != nil {
		t.Fatal(err)
	}
	if committed, err := mf.TotalUsage(); err != nil || committed != 64*mib {
		t.Skipf("the memfd shows %d MiB committed, %v; want 64 MiB", committed/mib, err)
	}
	current, stat := cgroupFile(t), cgroupFile(t)
	setCgroupFile(t, stat, "anon 0\nactive_file 0\ninactive_file 0\nslab_reclaimable 0\n")
	enclosing := &MemoryLimit{Name: "the limit of the cgroup holding it", Total: 512 * mib, Memory: 512 * mib, Current: current, Stat: stat, Shared: true}
	l := newTestLimiter(mf, 16*mib, enclosing)
	checkHeld := func(step string, wantMiB, wantRoomMiB uint64) {
		t.Helper()
		if c := l.checkUsed(); !c.within || c.used != wantMiB*mib {
			t.Fatalf("%s: checkUsed() = %d MiB, within %t; want %d MiB, within", step, c.used/mib, c.within, wantMiB)
		}
		if room, limited := mf.CommitHeadroom(); room != wantRoomMiB*mib || !limited {
			t.Fatalf("%s: CommitHeadroom() = %d MiB, %t; want %d MiB, true", step, room/mib, limited, wantRoomMiB)
		}
	}
	commit := func(fr memmap.FileRange) {
		t.Helper()
		if err := unix.Fallocate(int(mf.File().Fd()), 0, int64(fr.Start), int64(fr.Length())); err != nil {
			t.Skipf("committing the MemoryFile's pages: %v", err)
		}
	}
	// The cgroup holds 200 MiB, 296 short of its limit less the slack.
	setCgroupFile(t, current, fmt.Sprintf("%d\n", 200*mib))
	checkHeld("before populating", 200, 296)
	// A population reserves 200 MiB, which other allocations may not take.
	r, _ := mf.ReserveCommit(200 * mib)
	if r.Bytes() != 200*mib {
		t.Fatalf("ReserveCommit(200 MiB) = %d MiB", r.Bytes()/mib)
	}
	if room, _ := mf.CommitHeadroom(); room != 96*mib {
		t.Errorf("CommitHeadroom() = %d MiB with 200 MiB reserved; want 96 MiB", room/mib)
	}
	// It allocates them, and releases its reservation. The cgroup does not
	// show them until the application commits them: the family holds them
	// already, and may allocate 96 MiB more, not 296.
	populated, err := mf.Allocate(200*mib, pgalloc.AllocOpts{Kind: usage.Anonymous, Mode: pgalloc.AllocateCallerIndirectCommit, Populating: true})
	if err != nil {
		t.Fatal(err)
	}
	r.Release()
	if mf.OverCommitLimit() {
		t.Error("OverCommitLimit() = true once a population allocated what it reserved")
	}
	checkHeld("populated", 400, 96)
	// Memory allocated otherwise, which the application may never touch, as
	// the pages around those a fault touched, or those restored and not yet
	// loaded, does not count against a shared limit.
	other, err := mf.Allocate(1024*mib, pgalloc.AllocOpts{Kind: usage.Anonymous, Mode: pgalloc.AllocateUncommitted})
	if err != nil {
		t.Fatal(err)
	}
	checkHeld("populated, with 1 GiB allocated otherwise", 400, 96)
	// The application touches half of what was populated, which the cgroup
	// then holds.
	commit(memmap.FileRange{Start: populated.Start, End: populated.Start + 100*mib})
	setCgroupFile(t, current, fmt.Sprintf("%d\n", 300*mib))
	checkHeld("half touched", 400, 96)
	// It discards the other half, which it may never touch again.
	mf.Decommit(memmap.FileRange{Start: populated.Start + 100*mib, End: populated.End})
	checkHeld("half discarded", 300, 196)
	// What the application touches of other memory counts once the cgroup
	// holds it.
	commit(memmap.FileRange{Start: other.Start, End: other.Start + 50*mib})
	setCgroupFile(t, current, fmt.Sprintf("%d\n", 350*mib))
	checkHeld("other touched", 350, 146)
	mf.DecRef(populated)
	mf.DecRef(other)
}

// What populations allocated is the family's, against a shared limit: a family
// over it by pages that populations allocated and the host does not hold yet
// holds most of what counts against it, and is over it, rather than leaving it
// to the host.
func TestMemoryLimiterPopulatedMemoryIsTheFamilys(t *testing.T) {
	const mib = 1 << 20
	mf := newMemfdMemoryFile(t)
	if _, err := mf.Allocate(64*mib, pgalloc.AllocOpts{Kind: usage.Anonymous, Mode: pgalloc.AllocateAndCommit}); err != nil {
		t.Fatal(err)
	}
	if committed, err := mf.TotalUsage(); err != nil || committed != 64*mib {
		t.Skipf("the memfd shows %d MiB committed, %v; want 64 MiB", committed/mib, err)
	}
	current, stat := cgroupFile(t), cgroupFile(t)
	setCgroupFile(t, stat, "anon 0\nactive_file 0\ninactive_file 0\nslab_reclaimable 0\n")
	enclosing := &MemoryLimit{Name: "the limit of the cgroup holding it", Total: 512 * mib, Memory: 512 * mib, Current: current, Stat: stat, Shared: true}
	l := newTestLimiter(mf, 16*mib, enclosing)
	// The cgroup holds the family's 64 MiB and 36 MiB of other processes'.
	setCgroupFile(t, current, fmt.Sprintf("%d\n", 100*mib))
	if c := l.checkUsed(); !c.within || c.used != 100*mib {
		t.Fatalf("checkUsed() = %d MiB, within %t; want 100 MiB, within", c.used/mib, c.within)
	}
	// Populations allocate 450 MiB, of which the cgroup shows none yet.
	populated, err := mf.Allocate(450*mib, pgalloc.AllocOpts{Kind: usage.Anonymous, Mode: pgalloc.AllocateCallerIndirectCommit, Populating: true})
	if err != nil {
		t.Fatal(err)
	}
	defer mf.DecRef(populated)
	if c := l.checkUsed(); c.within || c.used != 550*mib {
		t.Errorf("checkUsed() = %d MiB, within %t, with 514 MiB of 550 the family's; want 550 MiB, over", c.used/mib, c.within)
	}
}

// A meminfo field is read in bytes, and a meminfo without one of the fields
// asked for is an error.
func TestReadMeminfoFields(t *testing.T) {
	f := cgroupFile(t)
	setCgroupFile(t, f, "MemTotal:       16000000 kB\nMemFree:          100000 kB\nMemAvailable:    2000000 kB\nSwapTotal:       4019196 kB\nSwapFree:        3036312 kB\n")
	v := make([]uint64, 3)
	if err := readMeminfoFields(f, nil, v, "SwapFree", "MemAvailable", "MemTotal"); err != nil || v[0] != 3036312<<10 || v[1] != 2000000<<10 || v[2] != 16000000<<10 {
		t.Errorf("readMeminfoFields() = %v, %v; want [%d %d %d]", v, err, 3036312<<10, 2000000<<10, 16000000<<10)
	}
	if err := readMeminfoFields(f, nil, make([]uint64, 2), "MemTotal", "Hugetlb"); err == nil {
		t.Error("readMeminfoFields() of a field the meminfo lacks succeeded")
	}
	for _, line := range []string{"MemTotal:       16000000\n", "MemTotal:       16000000 MB\n", "MemTotal:       16000000 kB 1\n", "MemTotal:       16 000 kB\n"} {
		bad := cgroupFile(t)
		setCgroupFile(t, bad, line)
		if err := readMeminfoFields(bad, nil, make([]uint64, 1), "MemTotal"); err == nil {
			t.Errorf("readMeminfoFields() of %q succeeded", line)
		}
	}
	used, total, err := hostUsed(f, nil)
	if err != nil || total != (16000000+4019196)<<10 || used != (16000000-2000000+4019196-3036312)<<10 {
		t.Errorf("hostUsed() = %d, %d, %v; want %d of %d", used, total, err, (16000000-2000000+4019196-3036312)<<10, (16000000+4019196)<<10)
	}
}

// stoppedClocks are clocks that stand at 0.
type stoppedClocks struct{}

// Update implements sentrytime.Clocks.Update.
func (stoppedClocks) Update(parked bool) sentrytime.UpdateResult {
	return sentrytime.UpdateResult{}
}

// GetTime implements sentrytime.Clocks.GetTime.
func (stoppedClocks) GetTime(c sentrytime.ClockID) (int64, error) {
	return 0, nil
}

// MonotonicRawEnabled implements sentrytime.Clocks.MonotonicRawEnabled.
func (stoppedClocks) MonotonicRawEnabled() bool {
	return false
}

// TSCSnapshot implements sentrytime.Clocks.TSCSnapshot.
func (stoppedClocks) TSCSnapshot() (sentrytime.TSCSnapshot, bool) {
	return sentrytime.TSCSnapshot{}, false
}

// newKillTestKernel returns a started Kernel with only the state that the
// limiter's kill uses, its clocks included, stopped at 0, and the one process
// it holds, whose oom_score_adj is adj.
func newKillTestKernel(t *testing.T, adj int32) (*Kernel, *ThreadGroup) {
	mf := newMemfdMemoryFile(t)
	fr, err := mf.Allocate(hostarch.PageSize, pgalloc.AllocOpts{Kind: usage.Anonymous})
	if err != nil {
		t.Fatal(err)
	}
	tk := NewTimekeeper()
	tk.SetClocks(stoppedClocks{}, NewVDSOParamPage(mf, fr))
	t.Cleanup(tk.Destroy)
	ts := newTaskSet(NewRootPIDNamespace(nil))
	k := &Kernel{tasks: ts, cgroupRegistry: sharedFakeRegistry, timekeeper: tk}
	tg := &ThreadGroup{
		threadGroupNode: threadGroupNode{pidns: ts.Root},
		signalHandlers:  NewSignalHandlers(),
	}
	tg.oomScoreAdj.Store(adj)
	leader := newSignalTestTask(k, tg)
	leader.image.MemoryManager = &mm.MemoryManager{}
	ts.mu.Lock()
	tg.leader = leader
	tg.liveTasks = 1
	ts.Root.tgids[tg] = 1
	ts.mu.Unlock()
	return k, tg
}

// oomKillCountingCgroup is a cgroup that records the kills that an
// out-of-memory killer counts in it, whether each was for its container's
// limit.
type oomKillCountingCgroup struct {
	Cgroup2
	limitHits []bool
}

// CountOOMKill implements Cgroup2.CountOOMKill.
func (c *oomKillCountingCgroup) CountOOMKill(ctx context.Context, limitHit bool) {
	c.limitHits = append(c.limitHits, limitHit)
}

// A family's limiter reports a kill as Linux's out-of-memory killer does: in
// the kernel log, naming the process and its memory, as a memory cgroup's
// kill for a limit of the family's own, and as the machine's for a limit it
// shares, and in the memory.events of the process's cgroup.
func TestMemoryLimiterReportsKills(t *testing.T) {
	for _, tc := range []struct {
		name   string
		shared bool
		want   string
	}{
		{"own limit", false, "Memory cgroup out of memory: Killed process 1 (hog) total-vm:0kB, anon-rss:0kB, file-rss:0kB"},
		{"shared limit", true, "Out of memory: Killed process 1 (hog) total-vm:0kB, anon-rss:0kB, file-rss:0kB"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newTestLimiter(newMemfdMemoryFile(t), 32<<20)
			k, tg := newKillTestKernel(t, 0)
			l.mu.Lock()
			l.kernels[k] = struct{}{}
			l.mu.Unlock()
			cg := &oomKillCountingCgroup{}
			tg.leader.SetCgroup2(cg)
			tg.leader.image.Name = "hog"
			next := k.Syslog().NextSeq()
			killed, _ := l.kill(memoryCheck{used: 250 << 20, total: 256 << 20, name: "its cgroup's memory limit", shared: tc.shared})
			if len(killed) != 1 || killed[0] != tg || !tg.oomKilled.Load() {
				t.Fatalf("the family killed %v; want its process", killed)
			}
			r, _, ok := k.Syslog().Record(next)
			if !ok {
				t.Fatal("the kill left no record in the kernel log")
			}
			if r.Msg != tc.want || r.Prio != syslogKernErr {
				t.Errorf("the kernel log has %q at level %d; want %q at %d", r.Msg, r.Prio, tc.want, syslogKernErr)
			}
			if _, _, ok := k.Syslog().Record(next + 1); ok {
				t.Error("the kill left more than one record in the kernel log")
			}
			if len(cg.limitHits) != 1 || cg.limitHits[0] != !tc.shared {
				t.Errorf("the process's cgroup counted kills %v; want one, for its container's limit %v", cg.limitHits, !tc.shared)
			}
		})
	}
}

// A family over its limit whose only processes it may kill are in a paused
// branch, as one is while it forks, waits for the branch to resume and kills
// one of them then, rather than leave its limit to the host, which would let
// every process run as the branch resumed. A paused branch holding no process
// it may kill does not keep it waiting.
func TestMemoryLimiterWaitsForPausedBranches(t *testing.T) {
	const mib = 1 << 20
	for _, tc := range []struct {
		name string
		adj  int32
	}{
		{"killable", 0},
		{"unkillable", oomScoreAdjMin},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mf := newMemfdMemoryFile(t)
			current, stat := cgroupFile(t), cgroupFile(t)
			setCgroupFile(t, current, fmt.Sprintf("%d\n", 250*mib))
			setCgroupFile(t, stat, "anon 0\nactive_file 0\ninactive_file 0\nslab_reclaimable 0\n")
			l := newTestLimiter(mf, 32*mib, &MemoryLimit{Total: 256 * mib, Memory: 256 * mib, Current: current, Stat: stat})
			k, tg := newKillTestKernel(t, tc.adj)
			k.setPaused(true)
			l.mu.Lock()
			l.kernels[k] = struct{}{}
			l.mu.Unlock()
			gaveUp := func() bool {
				l.mu.Lock()
				defer l.mu.Unlock()
				return l.gaveUp
			}
			done := l.outOfMemory()
			if tc.adj == oomScoreAdjMin {
				select {
				case <-done:
				case <-time.After(10 * time.Second):
					t.Fatal("the family waits for a paused branch holding no process it may kill")
				}
				if !gaveUp() {
					t.Error("the family is within its limit, though nothing freed memory")
				}
				return
			}
			select {
			case <-done:
				t.Fatalf("the family stopped bringing itself within its limit while its branch was paused; left it to the host: %t", gaveUp())
			case <-time.After(200 * time.Millisecond):
			}
			if tg.oomKilled.Load() {
				t.Fatal("the family killed a process in a paused branch")
			}
			k.setPaused(false)
			// The family marks the process killed for memory, for its exit to
			// tell, and then sends it SIGKILL.
			sigkill := uint64(linux.SignalSetOf(linux.SIGKILL))
			for deadline := time.Now().Add(10 * time.Second); !tg.oomKilled.Load() || tg.pendingSignals.pendingSet.Load()&sigkill == 0; time.Sleep(time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatalf("the family killed no process 10 s after its branch resumed: killed for memory %t, SIGKILL pending %t", tg.oomKilled.Load(), tg.pendingSignals.pendingSet.Load()&sigkill != 0)
				}
			}
			// The process's memory is freed.
			setCgroupFile(t, current, fmt.Sprintf("%d\n", 100*mib))
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("the family is still over its limit 10 s after the process's memory was freed")
			}
			if gaveUp() {
				t.Error("the family left its limit to the host")
			}
		})
	}
}

// A task waits for room under its family's memory limit (see
// pgalloc.MemoryWaiter) only on its own goroutine, while it runs the Sentry's
// code: I/O that the platform does for it as it runs application code, as
// systrap's patching of a system call instruction in the application's text,
// may not block it, and allocates past the limit. Blocking there panicked
// the Sentry, and the family was lost.
func TestMemoryWaiterOnlyInTheSentry(t *testing.T) {
	_, tg := newKillTestKernel(t, 0)
	task := tg.leader
	for _, c := range []struct {
		state         TaskGoroutineState
		taskGoroutine bool
		want          bool
	}{
		{state: TaskGoroutineRunningSys, taskGoroutine: true, want: true},
		{state: TaskGoroutineRunningApp, taskGoroutine: true, want: false},
		{state: TaskGoroutineRunningSys, taskGoroutine: false, want: false},
	} {
		task.setGostate(c.state)
		if got := task.contextValue(pgalloc.CtxMemoryWaiter, c.taskGoroutine) != nil; got != c.want {
			t.Errorf("a task in state %v, on its goroutine: %t, is a memory waiter: %t, want %t", c.state, c.taskGoroutine, got, c.want)
		}
	}
}

// A task whose I/O's pages the commit limit refused, in a family that a check
// finds within its limit, allocates them past the commit limit at once rather
// than wait: they may be two 2 MiB pages, where a family within its limit is
// sure to have room for one, and the I/O would be refused again and again.
func TestIOWaiterWithinTheLimitAllocates(t *testing.T) {
	const mib = 1 << 20
	mf := newMemfdMemoryFile(t)
	current, stat := cgroupFile(t), cgroupFile(t)
	// 3 MiB under the limit of 256 MiB less its slack of 32 MiB.
	setCgroupFile(t, current, fmt.Sprintf("%d\n", 221*mib))
	setCgroupFile(t, stat, "anon 0\nactive_file 0\ninactive_file 0\nslab_reclaimable 0\n")
	l := newTestLimiter(mf, 32*mib, &MemoryLimit{Total: 256 * mib, Memory: 256 * mib, Current: current, Stat: stat})
	blocked := false
	block := func(c <-chan struct{}) error {
		blocked = true
		<-c
		return nil
	}
	if l.waitForIOMemory(block, func() bool { return false }) {
		t.Error("I/O refused in a family within its limit tries again limited, as it would again and again")
	}
	if blocked {
		t.Error("I/O refused in a family within its limit waited")
	}
	l.mu.Lock()
	oom, waiters := l.oom, l.ioWaiters
	l.mu.Unlock()
	if oom != nil {
		t.Error("a family within its limit started to bring itself back within it")
	}
	if waiters != 0 {
		t.Errorf("%d I/O waiters counted, none waiting", waiters)
	}
}

// A family over its limit whose victim has not exited once nothing has freed
// memory for memoryKillPatience may have it wait for a lock that a task whose
// I/O waits for memory holds: before it kills another process, it lets the
// tasks that wait allocate past its limit, if they are too few to take it
// past what it may hold, and waits for its victim again.
func TestMemoryLimiterReleasesIOWaitersBeforeKillingAgain(t *testing.T) {
	const mib = 1 << 20
	for _, tc := range []struct {
		name    string
		waiters int
		// released is true if the family lets the waiters allocate past its
		// limit, under which it has room for 4.
		released bool
	}{
		{"few waiters", 2, true},
		{"too many waiters", 5, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mf := newMemfdMemoryFile(t)
			current, stat := cgroupFile(t), cgroupFile(t)
			// Over the limit of 256 MiB less its slack of 32 MiB, with 33
			// MiB left under it.
			setCgroupFile(t, current, fmt.Sprintf("%d\n", 223*mib))
			setCgroupFile(t, stat, "anon 0\nactive_file 0\ninactive_file 0\nslab_reclaimable 0\n")
			l := newTestLimiter(mf, 32*mib, &MemoryLimit{Total: 256 * mib, Memory: 256 * mib, Current: current, Stat: stat})
			// The process killed first, which never exits, and the one
			// killed next.
			kFirst, first := newKillTestKernel(t, 500)
			kNext, next := newKillTestKernel(t, 0)
			l.mu.Lock()
			l.kernels[kFirst] = struct{}{}
			l.kernels[kNext] = struct{}{}
			l.mu.Unlock()
			old := freeSentryHeap
			freeSentryHeap = func() {}
			t.Cleanup(func() { freeSentryHeap = old })
			sentryHeapFrees.mu.Lock()
			sentryHeapFrees.last = time.Time{}
			sentryHeapFrees.mu.Unlock()

			// woke receives, from each waiter as it wakes, true if the
			// family let it allocate past its limit.
			done := l.outOfMemory()
			woke := make(chan bool, tc.waiters)
			block := func(c <-chan struct{}) error {
				<-c
				return nil
			}
			for range tc.waiters {
				go func() {
					woke <- !l.waitForIOMemory(block, func() bool { return false })
				}()
			}
			for deadline := time.Now().Add(10 * time.Second); !first.oomKilled.Load(); time.Sleep(time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("the family killed no process in 10 s, over its limit")
				}
			}
			killedAt := time.Now()
			if tc.released {
				for range tc.waiters {
					select {
					case released := <-woke:
						if !released {
							t.Fatal("a waiter woke with the family within its limit")
						}
					case <-time.After(10 * time.Second):
						t.Fatal("the family let no waiter allocate in 10 s, its victim not exiting")
					}
				}
				if since := time.Since(killedAt); since < memoryKillPatience-100*time.Millisecond {
					t.Errorf("the family let the waiters allocate %v after it killed, before its victim had %v to exit", since, memoryKillPatience)
				}
				// The victim has memoryKillPatience again to exit.
				time.Sleep(memoryKillPatience / 2)
				if next.oomKilled.Load() {
					t.Error("the family killed another process, having let the waiters allocate, before its victim had time to exit")
				}
			}
			for deadline := time.Now().Add(10 * time.Second); !next.oomKilled.Load(); time.Sleep(time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("the family killed no other process in 10 s, its victim not exiting")
				}
			}
			if !tc.released {
				select {
				case <-woke:
					t.Error("a waiter woke before the family was within its limit")
				default:
				}
			}
			// The memory is freed.
			setCgroupFile(t, current, fmt.Sprintf("%d\n", 100*mib))
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("the family is still over its limit 10 s after its memory was freed")
			}
			if !tc.released {
				for range tc.waiters {
					select {
					case released := <-woke:
						if released {
							t.Error("the family let more waiters allocate past its limit than it has room for")
						}
					case <-time.After(10 * time.Second):
						t.Fatal("a waiter did not wake in 10 s, the family within its limit")
					}
				}
			}
			l.mu.Lock()
			waiters := l.ioWaiters
			l.mu.Unlock()
			if waiters != 0 {
				t.Errorf("%d waiters counted once all woke", waiters)
			}
		})
	}
}

// A family over its limit returns the Sentry's free heap memory to the host,
// with what a collection finds dead, before it kills a process, and again
// once the process it killed has exited, before it kills another: Linux frees
// a process's sockets as it exits, and the Sentry's are dead then. Two
// families, or two reclaims of one, return it memoryKillGrace apart at least.
func TestMemoryLimiterFreesTheSentryHeapBeforeKilling(t *testing.T) {
	const mib = 1 << 20
	for _, tc := range []struct {
		name string
		// deadAt is the call of freeSentryHeap that finds the memory over
		// the family's limit dead: the first, before a process is
		// killed, or the second, once the process killed has exited.
		deadAt int32
	}{
		{"dead before a kill", 1},
		{"dead once the killed process exits", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mf := newMemfdMemoryFile(t)
			current, stat := cgroupFile(t), cgroupFile(t)
			setCgroupFile(t, current, fmt.Sprintf("%d\n", 250*mib))
			setCgroupFile(t, stat, "anon 0\nactive_file 0\ninactive_file 0\nslab_reclaimable 0\n")
			l := newTestLimiter(mf, 32*mib, &MemoryLimit{Total: 256 * mib, Memory: 256 * mib, Current: current, Stat: stat})
			k, tg := newKillTestKernel(t, 0)
			l.mu.Lock()
			l.kernels[k] = struct{}{}
			l.mu.Unlock()
			var (
				frees  atomic.Int32
				mu     sync.Mutex
				calls  []time.Time
				killed []bool
			)
			old := freeSentryHeap
			freeSentryHeap = func() {
				mu.Lock()
				calls = append(calls, time.Now())
				killed = append(killed, tg.oomKilled.Load())
				mu.Unlock()
				if frees.Add(1) == tc.deadAt {
					setCgroupFile(t, current, fmt.Sprintf("%d\n", 100*mib))
				}
			}
			sentryHeapFrees.mu.Lock()
			sentryHeapFrees.last = time.Time{}
			sentryHeapFrees.mu.Unlock()
			t.Cleanup(func() { freeSentryHeap = old })
			gaveUp := func() bool {
				l.mu.Lock()
				defer l.mu.Unlock()
				return l.gaveUp
			}
			done := l.outOfMemory()
			if tc.deadAt == 2 {
				for deadline := time.Now().Add(10 * time.Second); !tg.oomKilled.Load(); time.Sleep(time.Millisecond) {
					if time.Now().After(deadline) {
						t.Fatalf("the family killed no process in 10 s, over its limit; returned the heap %d times", frees.Load())
					}
				}
				// The process exits. Without the heap's dead memory
				// returned, the family is over its limit with no process
				// left to kill.
				k.tasks.mu.Lock()
				tg.liveTasks = 0
				k.tasks.mu.Unlock()
			}
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatalf("the family is still over its limit after 10 s; returned the heap %d times", frees.Load())
			}
			if gaveUp() {
				t.Error("the family left its limit to the host, finding no process to kill, rather than return the heap")
			}
			mu.Lock()
			if len(calls) != int(tc.deadAt) {
				t.Fatalf("the family returned the heap %d times; want %d", len(calls), tc.deadAt)
			}
			if killed[0] {
				t.Error("the family killed a process before it returned the heap")
			}
			if tc.deadAt == 1 && tg.oomKilled.Load() {
				t.Error("the family killed a process, though returning the heap brought it within its limit")
			}
			if tc.deadAt == 2 && !killed[1] {
				t.Error("the family returned the heap twice before it killed a process")
			}
			mu.Unlock()
			// Over its limit again at once, the family returns the heap
			// again rather than kill, but memoryKillGrace after it last
			// did.
			setCgroupFile(t, current, fmt.Sprintf("%d\n", 250*mib))
			wasKilled := tg.oomKilled.Load()
			tc.deadAt = frees.Load() + 1
			select {
			case <-l.outOfMemory():
			case <-time.After(10 * time.Second):
				t.Fatal("the family is still over its limit after 10 s")
			}
			mu.Lock()
			defer mu.Unlock()
			if n := len(calls); n != int(tc.deadAt) {
				t.Fatalf("the family returned the heap %d times; want %d", n, tc.deadAt)
			}
			if gap := calls[len(calls)-1].Sub(calls[len(calls)-2]); gap < memoryKillGrace {
				t.Errorf("the family returned the heap %v after it last did; want %v at least", gap, memoryKillGrace)
			}
			if tg.oomKilled.Load() != wasKilled || gaveUp() {
				t.Error("the family killed, or left its limit to the host, rather than return the heap")
			}
		})
	}
}

// cacheTestPlatform is a platform that keeps memory for reuse, which release
// releases.
type cacheTestPlatform struct {
	platform.Platform
	release func() bool
}

// ReleaseCaches implements platform.CacheReleaser.ReleaseCaches.
func (p *cacheTestPlatform) ReleaseCaches() bool {
	return p.release()
}

// A family over its limit has its platform release what it keeps for reuse,
// as systrap keeps stub processes, before it kills a process, as Linux frees
// its caches before it kills, and kills none if that brings it within its
// limit as the host frees it, a moment later. Otherwise, or once the platform
// keeps nothing, it kills.
func TestMemoryLimiterReleasesPlatformCachesBeforeKilling(t *testing.T) {
	const mib = 1 << 20
	for _, tc := range []struct {
		name string
		// kept is whether the platform keeps anything for reuse, and
		// enough whether freeing it brings the family within its limit.
		kept, enough bool
	}{
		{"the caches hold what is over the limit", true, true},
		{"the caches hold less than is over the limit", true, false},
		{"the platform keeps nothing", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mf := newMemfdMemoryFile(t)
			current, stat := cgroupFile(t), cgroupFile(t)
			setCgroupFile(t, current, fmt.Sprintf("%d\n", 250*mib))
			setCgroupFile(t, stat, "anon 0\nactive_file 0\ninactive_file 0\nslab_reclaimable 0\n")
			l := newTestLimiter(mf, 32*mib, &MemoryLimit{Total: 256 * mib, Memory: 256 * mib, Current: current, Stat: stat})
			k, tg := newKillTestKernel(t, 0)
			var (
				mu sync.Mutex
				// killed records, for each release, whether the family
				// had killed its process before it.
				killed []bool
				// releasedAt is when the platform released what it kept.
				releasedAt time.Time
			)
			kept := tc.kept
			k.Platform = &cacheTestPlatform{release: func() bool {
				mu.Lock()
				defer mu.Unlock()
				killed = append(killed, tg.oomKilled.Load())
				if !kept {
					return false
				}
				kept = false
				releasedAt = time.Now()
				if tc.enough {
					// The host frees it as the processes that held it
					// exit. The file is rewritten in place, as long as
					// it was, so that no check reads it empty.
					time.AfterFunc(memoryKillGrace/2, func() {
						if _, err := current.WriteAt([]byte(fmt.Sprintf("%d\n", 100*mib)), 0); err != nil {
							t.Errorf("WriteAt: %v", err)
						}
					})
				}
				return true
			}}
			l.mu.Lock()
			l.kernels[k] = struct{}{}
			l.mu.Unlock()
			// The Sentry's heap holds nothing to free.
			old := freeSentryHeap
			freeSentryHeap = func() {}
			t.Cleanup(func() { freeSentryHeap = old })
			sentryHeapFrees.mu.Lock()
			sentryHeapFrees.last = time.Time{}
			sentryHeapFrees.mu.Unlock()
			done := l.outOfMemory()
			if !tc.enough {
				for deadline := time.Now().Add(10 * time.Second); !tg.oomKilled.Load(); time.Sleep(time.Millisecond) {
					if time.Now().After(deadline) {
						t.Fatal("the family killed no process in 10 s, over its limit")
					}
				}
				// What the platform released is freed as its processes
				// exit, which the family waits for before it kills.
				mu.Lock()
				held := time.Since(releasedAt)
				mu.Unlock()
				if tc.kept && held < memoryKillGrace/2 {
					t.Errorf("the family killed a process %v after its platform released what it kept; want %v at least, for the host to free it", held, memoryKillGrace/2)
				}
				// The process exits, and its memory is freed.
				k.tasks.mu.Lock()
				tg.liveTasks = 0
				k.tasks.mu.Unlock()
				if _, err := current.WriteAt([]byte(fmt.Sprintf("%d\n", 100*mib)), 0); err != nil {
					t.Fatalf("WriteAt: %v", err)
				}
			}
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("the family is still over its limit after 10 s")
			}
			mu.Lock()
			defer mu.Unlock()
			if len(killed) == 0 {
				t.Fatal("the family never had its platform release what it keeps")
			}
			if killed[0] {
				t.Error("the family killed a process before its platform released what it keeps")
			}
			if tc.enough && tg.oomKilled.Load() {
				t.Error("the family killed a process, though what its platform released brought it within its limit")
			}
		})
	}
}

// A family near its limit has the Go runtime collect the Sentry's garbage
// before the runtime holds more than the family's room, and half its slack,
// beyond what it held as the family was checked: the host would kill the
// Sentry once the family filled its cgroup between two checks. Far from its
// limit, the runtime collects as it would without one. The nearest family
// sets the runtime's limit, and a family whose limiter is gone, or left its
// limits to the host, sets none.
func TestMemoryLimiterLimitsGoMemory(t *testing.T) {
	const mib = 1 << 20
	goMemory.mu.Lock()
	oldLimits, oldSet := goMemory.limits, goMemory.set
	goMemory.limits, goMemory.set = nil, 0
	goMemory.mu.Unlock()
	oldRuntimeMemory, oldSetLimit := goRuntimeMemory, setGoMemoryLimit
	var limit int64
	held := uint64(50 * mib)
	goRuntimeMemory = func() uint64 { return held }
	setGoMemoryLimit = func(n int64) int64 {
		old := limit
		limit = n
		return old
	}
	t.Cleanup(func() {
		goRuntimeMemory, setGoMemoryLimit = oldRuntimeMemory, oldSetLimit
		goMemory.mu.Lock()
		goMemory.limits, goMemory.set = oldLimits, oldSet
		goMemory.mu.Unlock()
	})
	// family returns the limiter of a family holding used MiB of a cgroup
	// limited to 256 MiB, with a slack of 32 MiB, and the cgroup's
	// memory.current.
	family := func(used uint64) (*memoryLimiter, *os.File) {
		current, stat := cgroupFile(t), cgroupFile(t)
		setCgroupFile(t, current, fmt.Sprintf("%d\n", used*mib))
		setCgroupFile(t, stat, "anon 0\nactive_file 0\ninactive_file 0\nslab_reclaimable 0\n")
		return newTestLimiter(newMemfdMemoryFile(t), 32*mib, &MemoryLimit{Total: 256 * mib, Memory: 256 * mib, Current: current, Stat: stat}), current
	}
	expect := func(what string, want int64) {
		t.Helper()
		if limit != want {
			t.Errorf("%s: the Go runtime's memory limit is %d KiB; want %d KiB", what, limit>>10, want>>10)
		}
	}
	a, current := family(200)
	a.check()
	expect("200 MiB of 256, 24 MiB short of the threshold", (50+24+16)*mib)
	// What the runtime gains counts against the limit: the soft limit stays.
	held = 70 * mib
	setCgroupFile(t, current, fmt.Sprintf("%d\n", 220*mib))
	a.check()
	expect("the runtime 20 MiB larger", (70+4+16)*mib)
	// The limiter checks every 2 ms while a family is over its limit: a
	// change of less than 1 MiB waits.
	held += 512 << 10
	a.check()
	expect("the runtime 512 KiB larger", (70+4+16)*mib)
	held = 50 * mib
	setCgroupFile(t, current, fmt.Sprintf("%d\n", 230*mib))
	if a.check() {
		t.Fatal("a family holding 230 MiB of 256 is within its limit")
	}
	expect("6 MiB over the threshold", (50+10)*mib)
	setCgroupFile(t, current, fmt.Sprintf("%d\n", 250*mib))
	a.check()
	expect("past halfway to the limit", 50*mib)
	setCgroupFile(t, current, fmt.Sprintf("%d\n", 100*mib))
	a.check()
	expect("100 MiB of 256", (50+124+16)*mib)
	b, bCurrent := family(214)
	b.check()
	expect("another family 10 MiB short of its threshold", (50+10+16)*mib)

	// The other family's last Kernel goes, and its limiter with it.
	k := &Kernel{}
	b.mu.Lock()
	b.kernels[k] = struct{}{}
	b.mu.Unlock()
	if !b.remove(k) {
		t.Fatal("a limiter whose only Kernel was removed has Kernels left")
	}
	expect("the nearer family's limiter removed", (50+124+16)*mib)
	// A check that its reclaim makes later finds its family within its limit:
	// another limiter may keep its MemoryFile within it by then.
	setCgroupFile(t, bCurrent, fmt.Sprintf("%d\n", 250*mib))
	if !b.check() {
		t.Error("a removed limiter finds its family over its limit")
	}
	expect("a removed limiter checked", (50+124+16)*mib)

	a.mu.Lock()
	a.failed = true
	a.mu.Unlock()
	a.check()
	expect("the last family's limits left to the host", math.MaxInt64)
}

// A check reads the limit's files into a buffer of the limit's own: the
// limiter checks every 2 ms while its family is over its limit, and a buffer
// for each check made 8 MB of garbage a second, which counts against the
// limit until the Go runtime collects it.
func TestMemoryLimiterChecksReuseTheirBuffer(t *testing.T) {
	const mib = 1 << 20
	current, stat, swap, meminfo := cgroupFile(t), cgroupFile(t), cgroupFile(t), cgroupFile(t)
	setCgroupFile(t, current, fmt.Sprintf("%d\n", 150*mib))
	setCgroupFile(t, stat, fmt.Sprintf("anon %d\nfile %d\nactive_file %d\ninactive_file %d\nshmem %d\nslab_reclaimable %d\n", 60*mib, 80*mib, 16*mib, 8*mib, 50*mib, 6*mib))
	setCgroupFile(t, swap, fmt.Sprintf("%d\n", 10*mib))
	setCgroupFile(t, meminfo, "MemTotal:       16000000 kB\nMemFree:         1000000 kB\nMemAvailable:    2000000 kB\nSwapTotal:       4019196 kB\nSwapFree:        3036312 kB\n")
	for _, d := range []*memoryDomain{
		{limit: &MemoryLimit{Name: "a cgroup's limit", Total: 512 * mib, Memory: 256 * mib, Current: current, Stat: stat, SwapCurrent: swap, HostMeminfo: meminfo}, slack: 32 * mib},
		{limit: &MemoryLimit{Name: "the host's limit", Host: true, HostMeminfo: meminfo}},
	} {
		if _, _, err := d.use(); err != nil {
			t.Fatalf("use: %v", err)
		}
		var before, after runtime.MemStats
		const checks = 1000
		runtime.ReadMemStats(&before)
		for i := 0; i < checks; i++ {
			d.use()
		}
		runtime.ReadMemStats(&after)
		// A check allocates nothing, but what else the test's process runs
		// may.
		if per := (after.TotalAlloc - before.TotalAlloc) / checks; per >= 64 {
			t.Errorf("%s: a check allocates %d bytes; want none", d.limit.Name, per)
		}
	}
}

// timeWaitTestStack is a network stack holding endpoints, some of them in
// TIME-WAIT.
type timeWaitTestStack struct {
	*inet.TestStack
	endpoints []stack.TransportEndpoint
}

// RegisteredEndpoints implements inet.Stack.RegisteredEndpoints.
func (s *timeWaitTestStack) RegisteredEndpoints() []stack.TransportEndpoint {
	return s.endpoints
}

// timeWaitTestEndpoint is a TCP endpoint, in TIME-WAIT while timeWait is
// true, which counts in ended the TIME-WAIT states that it ends.
type timeWaitTestEndpoint struct {
	stack.TransportEndpoint
	timeWait atomic.Bool
	ended    *atomic.Int32
}

// EndTimeWait implements timeWaitEnder.EndTimeWait.
func (e *timeWaitTestEndpoint) EndTimeWait() bool {
	if !e.timeWait.Swap(false) {
		return false
	}
	e.ended.Add(1)
	return true
}

// A family over its limit ends the TIME-WAIT state of its TCP connections,
// whose endpoints the Sentry's heap holds where Linux keeps far less, before
// it returns the heap to the host, and kills no process if what they held
// brings it within its limit. It leaves its network namespaces with the
// references it found them with.
func TestMemoryLimiterEndsTimeWaitsBeforeKilling(t *testing.T) {
	const mib = 1 << 20
	ctx := contexttest.Context(t)
	mf := newMemfdMemoryFile(t)
	current, stat := cgroupFile(t), cgroupFile(t)
	setCgroupFile(t, current, fmt.Sprintf("%d\n", 250*mib))
	setCgroupFile(t, stat, "anon 0\nactive_file 0\ninactive_file 0\nslab_reclaimable 0\n")
	l := newTestLimiter(mf, 32*mib, &MemoryLimit{Total: 256 * mib, Memory: 256 * mib, Current: current, Stat: stat})
	k, tg := newKillTestKernel(t, 0)

	// Two of the family's three connections are in TIME-WAIT.
	var ended atomic.Int32
	s := &timeWaitTestStack{TestStack: inet.NewTestStack()}
	for i := 0; i < 3; i++ {
		ep := &timeWaitTestEndpoint{ended: &ended}
		ep.timeWait.Store(i != 1)
		s.endpoints = append(s.endpoints, ep)
	}
	vfsObj := &vfs.VirtualFilesystem{}
	if err := vfsObj.Init(ctx); err != nil {
		t.Fatalf("VFS init: %v", err)
	}
	fs, err := nsfs.NewFilesystem(vfsObj)
	if err != nil {
		t.Fatalf("nsfs.NewFilesystem: %v", err)
	}
	mnt := vfsObj.NewDisconnectedMount(fs, nil, &vfs.MountOptions{})
	fs.DecRef(ctx)
	k.rootNetworkNamespace = inet.NewRootNamespace(s, nil, auth.NewRootUserNamespace())
	inode := nsfs.NewInode(ctx, mnt, k.rootNetworkNamespace)
	k.rootNetworkNamespace.SetInode(inode)
	refs := inode.ReadRefs()
	l.mu.Lock()
	l.kernels[k] = struct{}{}
	l.mu.Unlock()

	// The connections' endpoints are what the family holds over its limit,
	// dead once their TIME-WAIT state ends, and freed as the heap returns to
	// the host.
	var (
		mu          sync.Mutex
		endedAtFree []int32
	)
	old := freeSentryHeap
	freeSentryHeap = func() {
		mu.Lock()
		endedAtFree = append(endedAtFree, ended.Load())
		mu.Unlock()
		if ended.Load() == 2 {
			setCgroupFile(t, current, fmt.Sprintf("%d\n", 100*mib))
		}
	}
	sentryHeapFrees.mu.Lock()
	sentryHeapFrees.last = time.Time{}
	sentryHeapFrees.mu.Unlock()
	t.Cleanup(func() { freeSentryHeap = old })

	select {
	case <-l.outOfMemory():
	case <-time.After(10 * time.Second):
		t.Fatalf("the family is still over its limit after 10 s; ended %d TIME-WAIT states", ended.Load())
	}
	l.mu.Lock()
	gaveUp := l.gaveUp
	l.mu.Unlock()
	if tg.oomKilled.Load() || gaveUp {
		t.Errorf("the family killed a process (%t), or left its limit to the host (%t), rather than end its connections' TIME-WAIT", tg.oomKilled.Load(), gaveUp)
	}
	if n := ended.Load(); n != 2 {
		t.Errorf("the family ended %d TIME-WAIT states; want 2", n)
	}
	mu.Lock()
	if len(endedAtFree) != 1 || endedAtFree[0] != 2 {
		t.Errorf("the family returned the heap with %v TIME-WAIT states ended; want once, with 2", endedAtFree)
	}
	mu.Unlock()
	if got := inode.ReadRefs(); got != refs {
		t.Errorf("the network namespace holds %d references; want %d, as before", got, refs)
	}
}
