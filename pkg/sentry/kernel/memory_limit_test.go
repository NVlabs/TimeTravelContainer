// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package kernel

import (
	"fmt"
	"math"
	"os"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/sentry/pgalloc"
	"gvisor.dev/gvisor/pkg/sentry/usage"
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
	l := &memoryLimiter{
		mf:      mf,
		limit:   &MemoryLimit{Total: 256 * mib, Current: current, Stat: stat, SwapCurrent: swap},
		slack:   32 * mib,
		kernels: make(map[*Kernel]struct{}),
	}
	// 150 MiB of memory, 30 MiB of it file cache and slab, and 50 MiB of
	// swap: 170 MiB counts, 54 MiB short of the limit less the slack.
	setCgroupFile(t, current, fmt.Sprintf("%d\n", 150*mib))
	setCgroupFile(t, stat, fmt.Sprintf("anon %d\nfile %d\nactive_file %d\ninactive_file %d\nshmem %d\nslab_reclaimable %d\n", 60*mib, 80*mib, 16*mib, 8*mib, 50*mib, 6*mib))
	setCgroupFile(t, swap, fmt.Sprintf("%d\n", 50*mib))
	if used, swap, err := l.used(); err != nil || used != 170*mib || swap != 50*mib {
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
	l := &memoryLimiter{
		mf:      mf,
		limit:   &MemoryLimit{Total: 256 * mib, Memory: 256 * mib, Current: current, Stat: stat},
		slack:   32 * mib,
		kernels: make(map[*Kernel]struct{}),
	}
	setCgroupFile(t, stat, "anon 0\nactive_file 0\ninactive_file 0\nslab_reclaimable 0\n")
	checkHeld := func(step string, wantMiB uint64, wantWithin bool, wantRoomMiB uint64) {
		t.Helper()
		used, _, within := l.checkUsed()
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
	// The cgroup holds 100 MiB, short of the limit less the slack by half the
	// unit, which takes the family over it.
	const mib = 1 << 20
	current, stat := cgroupFile(t), cgroupFile(t)
	setCgroupFile(t, current, fmt.Sprintf("%d\n", 100*mib))
	setCgroupFile(t, stat, "anon 0\nactive_file 0\ninactive_file 0\nslab_reclaimable 0\n")
	total := 100*mib + unit/2 + 4*mib
	l := &memoryLimiter{
		mf:      mf,
		limit:   &MemoryLimit{Total: total, Memory: total, Current: current, Stat: stat},
		slack:   4 * mib,
		kernels: make(map[*Kernel]struct{}),
	}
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
			l := &memoryLimiter{limit: &test.limit, slack: 10 * mib}
			setMeminfo(test.freeMiB + 10)
			if got, err := l.total(test.swapMiB * mib); err != nil || got != test.want {
				t.Errorf("total() = %d MiB, %v; want %d MiB", got/mib, err, test.want/mib)
			}
		})
	}
	// Without the host's meminfo, or swap, the cgroup's limit is all there is.
	l := &memoryLimiter{limit: &MemoryLimit{Total: 2048 * mib, Memory: 1024 * mib, Current: current, Stat: stat, SwapCurrent: swap}}
	if got, err := l.total(0); err != nil || got != 2048*mib {
		t.Errorf("total() without meminfo = %d MiB, %v; want 2048 MiB", got/mib, err)
	}
	setCgroupFile(t, meminfo, "MemTotal:       16000000 kB\n")
	l.limit.HostMeminfo = meminfo
	if _, err := l.total(0); err == nil {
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
	l := &memoryLimiter{
		mf:      mf,
		limit:   &MemoryLimit{Total: 2048 * mib, Memory: 256 * mib, Current: current, Stat: stat, SwapCurrent: swap, HostMeminfo: meminfo},
		slack:   64 * mib,
		kernels: make(map[*Kernel]struct{}),
	}
	// 256 MiB of memory and 100 MiB of swap, with 104 MiB of swap free on the
	// host, 40 MiB of it beyond the slack: the cgroup can hold 396 MiB, and
	// the family is over its limit from an eighth of that short of it, 346.5
	// MiB.
	setCgroupFile(t, current, fmt.Sprintf("%d\n", 256*mib))
	setCgroupFile(t, stat, "anon 0\nactive_file 0\ninactive_file 0\nslab_reclaimable 0\n")
	setCgroupFile(t, swap, fmt.Sprintf("%d\n", 100*mib))
	setCgroupFile(t, meminfo, fmt.Sprintf("SwapTotal: %d kB\nSwapFree: %d kB\n", 4096<<10, 104<<10))
	if used, total, within := l.checkUsed(); within || used != 356*mib || total != 396*mib {
		t.Errorf("checkUsed() = %d MiB of %d MiB, within %t; want 356 MiB of 396 MiB, over", used/mib, total/mib, within)
	}
	// With 2 GiB of swap free, the limit is the cgroup's.
	setCgroupFile(t, meminfo, fmt.Sprintf("SwapTotal: %d kB\nSwapFree: %d kB\n", 4096<<10, 2048<<10))
	if used, total, within := l.checkUsed(); !within || total != 2048*mib {
		t.Errorf("checkUsed() = %d MiB of %d MiB, within %t; want within 2048 MiB", used/mib, total/mib, within)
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
