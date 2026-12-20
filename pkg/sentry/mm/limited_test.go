// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package mm

import (
	"errors"
	"testing"

	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/sentry/contexttest"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/pgalloc"
)

// A population of no more than 2 MiB, which reserves no room under the commit
// limit (see populatable), as mmap makes of a small anonymous mapping,
// allocates its pages limited: where the room it found is gone by the time
// it allocates, taken by other tasks, it allocates nothing, and leaves the
// pages to fault in.
//
// +checklocksignore: the test inspects a MemoryManager that nothing else uses.
func TestSmallPopulationIsLimited(t *testing.T) {
	ctx := contexttest.Context(t)
	memMgr := testMemoryManager(ctx, t)
	defer memMgr.DecUsers(ctx)
	// More than 2 MiB, which MMap would populate.
	addr, err := memMgr.MMap(ctx, memmap.MMapOpts{Length: 2 * hostarch.HugePageSize, Private: true, Perms: hostarch.ReadWrite, MaxPerms: hostarch.AnyAccess})
	if err != nil {
		t.Fatalf("MMap: %v", err)
	}
	ar := hostarch.AddrRange{Start: addr, End: addr + hostarch.HugePageSize}

	// Without a commit limit, nothing limits a population.
	if _, p := memMgr.populatable(ar); p.limited || p.r.Bytes() != 0 {
		t.Errorf("populatable(%v) with no commit limit: limited %t, reserved %d bytes; want neither", ar, p.limited, p.r.Bytes())
	}
	before := memMgr.mf.AccountedBytes()
	memMgr.mf.SetCommitLimitFrom(before, hostarch.HugePageSize)
	defer memMgr.mf.SetCommitLimit(0)
	got, p := memMgr.populatable(ar)
	defer p.Release()
	if got != ar || !p.limited || p.r.Bytes() != 0 {
		t.Fatalf("populatable(%v) with room for it: %v, limited %t, reserved %d bytes; want all of it, limited, nothing reserved", ar, got, p.limited, p.r.Bytes())
	}

	// Other tasks take the room.
	r, _ := memMgr.mf.ReserveCommit(hostarch.HugePageSize)
	defer r.Release()
	memMgr.mappingMu.RLock()
	memMgr.activeMu.Lock()
	_, _, err = memMgr.getPMAsLocked(populating(ctx, &p), memMgr.vmas.FindSegment(addr), ar, hostarch.NoAccess, false /* callerIndirectCommit */, false /* forPin */)
	hasPMA := memMgr.pmas.FindSegment(addr).Ok()
	memMgr.activeMu.Unlock()
	memMgr.mappingMu.RUnlock()
	if !errors.Is(err, pgalloc.ErrOverCommitLimit) {
		t.Errorf("a population with no room left: %v, want %v", err, pgalloc.ErrOverCommitLimit)
	}
	if hasPMA {
		t.Error("a refused population left a pma")
	}
	if accounted := memMgr.mf.AccountedBytes(); accounted != before {
		t.Errorf("a refused population allocated %d KiB", (accounted-before)>>10)
	}
}

// limitedMappable is a SpecialMappable whose Translate notes whether its
// context limits what it allocates to fill the pages it translates (see
// pgalloc.IsLimited), and refuses to fill them, as a memory limit with no room
// would, while full is true.
type limitedMappable struct {
	*SpecialMappable
	limited []bool
	full    bool
}

// Translate implements memmap.Mappable.Translate.
func (m *limitedMappable) Translate(ctx context.Context, required, optional memmap.MappableRange, at hostarch.AccessType) ([]memmap.Translation, error) {
	limited := pgalloc.IsLimited(ctx)
	m.limited = append(m.limited, limited)
	if m.full && limited {
		return nil, &memmap.BusError{Err: pgalloc.ErrOverCommitLimit}
	}
	return m.SpecialMappable.Translate(ctx, required, optional, at)
}

// An application's fault on a mapping of a Mappable has it fill the pages
// limited (see pgalloc.IsLimited), as the fault's own allocations are: where
// the limit refuses them, the fault fails with the refusal, which its task
// waits out (see kernel.runApp), rather than with a SIGBUS.
func TestFaultFillIsLimited(t *testing.T) {
	ctx := contexttest.Context(t)
	memMgr := testMemoryManager(ctx, t)
	defer memMgr.DecUsers(ctx)
	fr, err := memMgr.mf.Allocate(hostarch.PageSize, pgalloc.AllocOpts{Mode: pgalloc.AllocateAndCommit})
	if err != nil {
		t.Fatalf("Allocate: %v", err)
	}
	m := &limitedMappable{SpecialMappable: NewSpecialMappable("[limited-test]", memMgr.mf, fr), full: true}
	defer m.DecRef(ctx)
	addr, err := memMgr.MMap(ctx, memmap.MMapOpts{Length: hostarch.PageSize, MappingIdentity: m, Mappable: m, Perms: hostarch.ReadWrite, MaxPerms: hostarch.AnyAccess})
	if err != nil {
		t.Fatalf("MMap: %v", err)
	}

	err = memMgr.HandleUserFault(ctx, addr, hostarch.Read, 0)
	var busErr *memmap.BusError
	if !errors.Is(err, pgalloc.ErrOverCommitLimit) || !errors.As(err, &busErr) {
		t.Fatalf("a fault whose fill the limit refused: %v, want a BusError of %v", err, pgalloc.ErrOverCommitLimit)
	}
	m.full = false
	if err := memMgr.HandleUserFault(ctx, addr, hostarch.Read, 0); err != nil {
		t.Fatalf("a fault with room: %v", err)
	}
	if len(m.limited) != 2 || !m.limited[0] || !m.limited[1] {
		t.Errorf("Translate's contexts were limited %v, want [true true]", m.limited)
	}
}
