// Copyright 2026 The gVisor Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package cgroup2fs

import (
	"bytes"
	"fmt"
	"math"
	"strconv"
	"strings"

	"gvisor.dev/gvisor/pkg/atomicbitops"
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/sentry/kernel"
	"gvisor.dev/gvisor/pkg/sentry/usage"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
	"gvisor.dev/gvisor/pkg/usermem"
)

// +stateify savable
type memory struct {
	c        *cgroup
	parent   *memory
	id       uint32
	detached atomicbitops.Bool

	// maxBytes is the memory limit representing the memory.max limit.
	// +checkatomic
	maxBytes atomicbitops.Int64
	// highBytes is the memory limit representing the memory.high limit.
	// +checkatomic
	highBytes atomicbitops.Int64

	// countsSandbox makes memory.current count all of the sandbox's memory:
	// see CountSandboxMemory.
	countsSandbox atomicbitops.Bool

	// events and localEvents count, by memoryEvent, what memory.events and
	// memory.events.local report: events those of the cgroup and its
	// descendants, localEvents the cgroup's own. See countEvent.
	events      [numMemoryEvents]atomicbitops.Uint64
	localEvents [numMemoryEvents]atomicbitops.Uint64

	// eventsFile and eventsLocalFile are memory.events and
	// memory.events.local, which a change of their counts notifies. They are
	// nil in an image of an older build, whose memory.events raises no
	// events, and which has no memory.events.local.
	eventsFile      *eventFile
	eventsLocalFile *eventFile
}

// memoryEvent is an event that memory.events counts.
type memoryEvent int

const (
	// memoryEventMax counts the times the cgroup's memory reached its
	// memory.max.
	memoryEventMax memoryEvent = iota
	// memoryEventOOM counts the times the cgroup ran out of memory at its
	// memory.max, and an out-of-memory killer was to kill a process for it.
	memoryEventOOM
	// memoryEventOOMKill counts the processes of the cgroup that an
	// out-of-memory killer killed.
	memoryEventOOMKill
	numMemoryEvents
)

// countEvent counts ev in m's memory.events.local, and in the memory.events
// of m and each of its ancestors, as Linux's memcg_memory_event does, and
// notifies those files' watchers.
func (m *memory) countEvent(ctx context.Context, ev memoryEvent) {
	m.localEvents[ev].Add(1)
	if f := m.eventsLocalFile; f != nil {
		f.Notify(ctx)
	}
	for cur := m; cur != nil; cur = cur.parent {
		cur.events[ev].Add(1)
		if f := cur.eventsFile; f != nil {
			f.Notify(ctx)
		}
	}
}

// CountOOMKill implements kernel.Cgroup2.CountOOMKill. As Linux does, it
// counts oom_kill where the killed process's memory is charged, in the cgroup
// of c's memory controller, and, if limitHit, max and oom where the limit
// was: in the cgroup that counts the sandbox's memory, the container's, whose
// memory.max the sandbox's limit is, if it holds c.
func (c *cgroup) CountOOMKill(ctx context.Context, limitHit bool) {
	ctrls := c.closestCtrls.Load()
	if ctrls == nil {
		return
	}
	mem, ok := ctrls[kernel.Cgroup2Memory].(*memory)
	if !ok {
		return
	}
	mem.countEvent(ctx, memoryEventOOMKill)
	if !limitHit {
		return
	}
	for cur := mem; cur != nil; cur = cur.parent {
		if cur.countsSandbox.Load() {
			cur.countEvent(ctx, memoryEventMax)
			cur.countEvent(ctx, memoryEventOOM)
			return
		}
	}
}

// CountSandboxMemory makes the memory.current of cg, a cgroup with the memory
// controller, count all of the sandbox's memory, that charged to no cgroup
// included: what the Sentry allocates for no task, and the pages that a
// restore brings back, which it charges to none, as their cgroups are not
// saved with them. All of it is the memory of a sandbox's only container, as
// TTC's are, whose cgroup cg is.
func CountSandboxMemory(cg kernel.Cgroup2) error {
	c, ok := cg.(*cgroup)
	if !ok {
		return fmt.Errorf("%T is not a cgroup of cgroup2fs", cg)
	}
	c.fs.treeMu.RLock()
	defer c.fs.treeMu.RUnlock()
	mem, ok := c.ctrls[kernel.Cgroup2Memory].(*memory)
	if !ok {
		return fmt.Errorf("cgroup %q has no memory controller", c.path)
	}
	mem.countsSandbox.Store(true)
	return nil
}

// canEnter implements controller.canEnter.
func (m *memory) canEnter(ctx context.Context, t *kernel.Task) bool { return true }

// cancelEnter implements controller.cancelEnter.
func (m *memory) cancelEnter(ctx context.Context, t *kernel.Task) {}

// enter implements controller.enter.
func (m *memory) enter(ctx context.Context, t *kernel.Task) {
	t.SetMemCgID(m.id)
}

// exit implements controller.exit.
func (m *memory) exit(ctx context.Context, t *kernel.Task) {
	t.SetMemCgID(0)
}

// canAttach implements controller.canAttach.
func (m *memory) canAttach(ctx context.Context, actx *attachCtx) bool { return true }

// cancelAttach implements controller.cancelAttach.
func (m *memory) cancelAttach(ctx context.Context, actx *attachCtx) {}

// attach implements controller.attach.
func (m *memory) attach(ctx context.Context, actx *attachCtx) {
	for t := range actx.tasks {
		t.SetMemCgID(m.id)
	}
}

// interfaceFiles implements controller.interfaceFiles.
func (m *memory) interfaceFiles() []interfaceFile {
	return []interfaceFile{
		{
			name:    "memory.events",
			source:  &memoryEvents{m: m},
			perm:    0444,
			isEvent: true,
			onEventCreated: func(inode *eventFile) {
				m.eventsFile = inode
			},
		},
		{
			name:    "memory.events.local",
			source:  &memoryEventsLocal{m: m},
			perm:    0444,
			isEvent: true,
			onEventCreated: func(inode *eventFile) {
				m.eventsLocalFile = inode
			},
		},
		{name: "memory.current", source: &memoryCurrent{m: m}, perm: 0444},
		{name: "memory.max", source: &memoryMax{m: m}, perm: 0644},
		{name: "memory.high", source: &memoryHigh{m: m}, perm: 0644},
		{name: "memory.stat", source: &memoryStat{m: m}, perm: 0444, showAtRoot: true},
	}
}

// interfaceFileNames implements controller.interfaceFileNames.
func (m *memory) interfaceFileNames() []string {
	return []string{"memory.events", "memory.events.local", "memory.current", "memory.max", "memory.high", "memory.stat"}
}

// memoryEvents backs memory.events: the events of the cgroup and its
// descendants.
//
// +stateify savable
type memoryEvents struct {
	m *memory
}

// Generate implements vfs.DynamicBytesSource.Generate.
func (me *memoryEvents) Generate(ctx context.Context, buf *bytes.Buffer) error {
	writeMemoryEvents(buf, &me.m.events)
	return nil
}

// memoryEventsLocal backs memory.events.local: the cgroup's own events.
//
// +stateify savable
type memoryEventsLocal struct {
	m *memory
}

// Generate implements vfs.DynamicBytesSource.Generate.
func (me *memoryEventsLocal) Generate(ctx context.Context, buf *bytes.Buffer) error {
	writeMemoryEvents(buf, &me.m.localEvents)
	return nil
}

// writeMemoryEvents writes the keys of memory.events, in Linux's order, with
// the counts of those that a family's memory limiter counts as it kills a
// process (see CountOOMKill). The others stay 0: the Sentry does not keep a
// cgroup within memory.low or memory.high, kills no cgroup whole, as
// memory.oom.group would have it, and throttles no socket for its cgroup.
func writeMemoryEvents(buf *bytes.Buffer, counts *[numMemoryEvents]atomicbitops.Uint64) {
	fmt.Fprintf(buf, "low 0\nhigh 0\nmax %d\noom %d\noom_kill %d\noom_group_kill 0\nsock_throttled 0\n",
		counts[memoryEventMax].Load(), counts[memoryEventOOM].Load(), counts[memoryEventOOMKill].Load())
}

// +stateify savable
type memoryCurrent struct {
	m *memory
}

// Collects all the memory cgroup ids under the given cgroup.
// +checklocksread:c.fs.treeMu
func collectMemCgIDs(c *cgroup, memCgIDs map[uint32]struct{}) {
	// Add ourselves.
	if mem := c.ctrls[kernel.Cgroup2Memory]; mem != nil {
		memCgIDs[mem.(*memory).id] = struct{}{}
	}
	// Add our children.
	for child := range c.children {
		collectMemCgIDs(child, memCgIDs) // +checklocksforce: c.fs.treeMu is locked
	}
}

// Returns the memory usage for all cgroup ids in memCgIDs.
func getUsage(k *kernel.Kernel, memCgIDs map[uint32]struct{}) uint64 {
	k.MemoryFile().UpdateUsage(memCgIDs)
	var totalBytes uint64
	for id := range memCgIDs {
		_, bytes := usage.MemoryAccounting.CopyPerCg(id)
		totalBytes += bytes
	}
	return totalBytes
}

// Generate implements vfs.DynamicBytesSource.Generate.
func (mc *memoryCurrent) Generate(ctx context.Context, buf *bytes.Buffer) error {
	k := kernel.KernelFromContext(ctx)

	memCgIDs := make(map[uint32]struct{})
	mc.m.c.fs.treeMu.RLock()
	collectMemCgIDs(mc.m.c, memCgIDs)
	mc.m.c.fs.treeMu.RUnlock()

	var totalBytes uint64
	if mc.m.countsSandbox.Load() {
		// The pages charged to no cgroup, which ID 0 stands for, and those
		// charged to the cgroup and its descendants, are all of the
		// sandbox's.
		memCgIDs[0] = struct{}{}
		k.MemoryFile().UpdateUsage(memCgIDs)
		_, totalBytes = usage.MemoryAccounting.CopyPerCg(0)
	} else {
		totalBytes = getUsage(k, memCgIDs)
	}
	fmt.Fprintf(buf, "%d\n", totalBytes)
	return nil
}

// memoryStat backs memory.stat: the memory that memory.current counts, by
// kind. As in Linux, the root has one too, which counts all of the
// sandbox's memory.
//
// +stateify savable
type memoryStat struct {
	m *memory
}

// Generate implements vfs.DynamicBytesSource.Generate.
func (ms *memoryStat) Generate(ctx context.Context, buf *bytes.Buffer) error {
	k := kernel.KernelFromContext(ctx)

	memCgIDs := make(map[uint32]struct{})
	ms.m.c.fs.treeMu.RLock()
	collectMemCgIDs(ms.m.c, memCgIDs)
	ms.m.c.fs.treeMu.RUnlock()

	var stats usage.MemoryStats
	var dirty, writeback uint64
	if ms.m.countsSandbox.Load() || ms.m.parent == nil {
		// As in memoryCurrent.Generate. Only the sandbox's dirty and
		// writeback memory is counted, so only its cgroups have them.
		memCgIDs[0] = struct{}{}
		k.MemoryFile().UpdateUsage(memCgIDs)
		stats, _ = usage.MemoryAccounting.CopyPerCg(0)
		dirty, writeback = usage.DirtyMemoryAccounting.Copy()
	} else {
		k.MemoryFile().UpdateUsage(memCgIDs)
		for id := range memCgIDs {
			s, _ := usage.MemoryAccounting.CopyPerCg(id)
			stats.System += s.System
			stats.Anonymous += s.Anonymous
			stats.PageCache += s.PageCache
			stats.Tmpfs += s.Tmpfs
			stats.Mapped += s.Mapped
			stats.Ramdiskfs += s.Ramdiskfs
		}
	}
	writeMemoryStat(buf, stats, dirty, writeback)
	return nil
}

// writeMemoryStat writes memory.stat's keys that the Sentry's memory
// accounting has, in Linux's order. Linux's file memory includes tmpfs
// (shmem), and its anon and file LRUs, which the Sentry does not have, are
// made up as /proc/meminfo makes them up: tmpfs is on the anon one, all of
// which is active, and the other files' pages are split in halves.
func writeMemoryStat(buf *bytes.Buffer, s usage.MemoryStats, dirty, writeback uint64) {
	file := s.PageCache + s.Mapped + s.Ramdiskfs
	activeFile := hostarch.PageRoundDown(file / 2)
	fmt.Fprintf(buf, "anon %d\n", s.Anonymous)
	fmt.Fprintf(buf, "file %d\n", file+s.Tmpfs)
	fmt.Fprintf(buf, "kernel %d\n", s.System)
	fmt.Fprintf(buf, "shmem %d\n", s.Tmpfs)
	fmt.Fprintf(buf, "file_mapped %d\n", s.Mapped)
	fmt.Fprintf(buf, "file_dirty %d\n", dirty)
	fmt.Fprintf(buf, "file_writeback %d\n", writeback)
	fmt.Fprintf(buf, "inactive_anon 0\n")
	fmt.Fprintf(buf, "active_anon %d\n", s.Anonymous+s.Tmpfs)
	fmt.Fprintf(buf, "inactive_file %d\n", file-activeFile)
	fmt.Fprintf(buf, "active_file %d\n", activeFile)
	fmt.Fprintf(buf, "unevictable 0\n")
}

// +stateify savable
type memoryMax struct {
	m *memory
}

// Generate implements vfs.DynamicBytesSource.Generate.
func (mm *memoryMax) Generate(ctx context.Context, buf *bytes.Buffer) error {
	val := mm.m.maxBytes.Load()
	if val == math.MaxInt64 {
		buf.WriteString("max\n")
	} else {
		fmt.Fprintf(buf, "%d\n", val)
	}
	return nil
}

// Write implements vfs.WritableDynamicBytesSource.Write.
//
// Note: Although memory.max is writable and remembers the value, nothing is enforced.
func (mm *memoryMax) Write(ctx context.Context, _ *vfs.FileDescription, src usermem.IOSequence, offset int64) (int64, error) {
	if src.NumBytes() > 1024 {
		return 0, linuxerr.EINVAL
	}
	buf := make([]byte, src.NumBytes())
	if _, err := src.CopyIn(ctx, buf); err != nil {
		return 0, err
	}
	str := strings.TrimSpace(string(buf))
	val, err := parseMemoryLimit(str)
	if err != nil {
		return 0, linuxerr.EINVAL
	}
	mm.m.maxBytes.Store(val)
	return int64(len(buf)), nil
}

// +stateify savable
type memoryHigh struct {
	m *memory
}

// Generate implements vfs.DynamicBytesSource.Generate.
func (mh *memoryHigh) Generate(ctx context.Context, buf *bytes.Buffer) error {
	val := mh.m.highBytes.Load()
	if val == math.MaxInt64 {
		buf.WriteString("max\n")
	} else {
		fmt.Fprintf(buf, "%d\n", val)
	}
	return nil
}

// Write implements vfs.WritableDynamicBytesSource.Write.
//
// Note: Although memory.high is writable and remembers the value, nothing is enforced.
func (mh *memoryHigh) Write(ctx context.Context, _ *vfs.FileDescription, src usermem.IOSequence, offset int64) (int64, error) {
	if src.NumBytes() > 1024 {
		return 0, linuxerr.EINVAL
	}
	buf := make([]byte, src.NumBytes())
	if _, err := src.CopyIn(ctx, buf); err != nil {
		return 0, err
	}
	str := strings.TrimSpace(string(buf))
	val, err := parseMemoryLimit(str)
	if err != nil {
		return 0, linuxerr.EINVAL
	}
	mh.m.highBytes.Store(val)
	return int64(len(buf)), nil
}

// detach implements controller.detach.
func (m *memory) detach() {
	m.detached.Store(true)
}

// isActive implements controller.isActive.
func (m *memory) isActive() bool {
	return !m.detached.Load()
}

func parseMemoryLimit(str string) (int64, error) {
	if str == "max" {
		return math.MaxInt64, nil
	}
	if len(str) == 0 {
		return 0, fmt.Errorf("empty memory limit")
	}

	idx := -1
	for i := 0; i < len(str); i++ {
		c := str[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			idx = i
			break
		}
	}

	var numStr, suffix string
	if idx == -1 {
		numStr = str
	} else {
		numStr = str[:idx]
		suffix = strings.ToLower(str[idx:])
	}

	val, err := strconv.ParseInt(numStr, 10, 64)
	if err != nil {
		return 0, err
	}
	if val < 0 {
		return 0, fmt.Errorf("negative memory limit: %d", val)
	}

	result := val
	if suffix != "" {
		var shift uint
		switch {
		case strings.HasPrefix(suffix, "k"):
			shift = 10
		case strings.HasPrefix(suffix, "m"):
			shift = 20
		case strings.HasPrefix(suffix, "g"):
			shift = 30
		case strings.HasPrefix(suffix, "t"):
			shift = 40
		case strings.HasPrefix(suffix, "p"):
			shift = 50
		case strings.HasPrefix(suffix, "e"):
			shift = 60
		default:
			return 0, fmt.Errorf("invalid suffix %q", suffix)
		}

		rem := suffix[1:]
		if rem != "" && rem != "b" && rem != "ib" {
			return 0, fmt.Errorf("invalid suffix configuration %q", suffix)
		}

		if val > (math.MaxInt64 >> shift) {
			return 0, fmt.Errorf("value overflowed")
		}
		result = val << shift
	}

	if result != math.MaxInt64 {
		result = result &^ int64(hostarch.PageSize-1)
	}
	return result, nil
}
