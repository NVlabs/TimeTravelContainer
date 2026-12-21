// Copyright 2018 The gVisor Authors.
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

package mm

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/errors"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/memutil"
	"gvisor.dev/gvisor/pkg/safemem"
	"gvisor.dev/gvisor/pkg/sentry/arch"
	"gvisor.dev/gvisor/pkg/sentry/contexttest"
	"gvisor.dev/gvisor/pkg/sentry/limits"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/pgalloc"
	"gvisor.dev/gvisor/pkg/sentry/platform"
	"gvisor.dev/gvisor/pkg/sentry/state/stateio"
	"gvisor.dev/gvisor/pkg/sentry/usage"
	"gvisor.dev/gvisor/pkg/state"
	"gvisor.dev/gvisor/pkg/usermem"
)

// Typed versions of hostarch.PageSize, which is not a constant on all
// architectures.
var (
	pageSize     = uint64(hostarch.PageSize)
	pageSizeAddr = hostarch.Addr(hostarch.PageSize)
	pageSizeInt  = int(hostarch.PageSize)
)

func testMemoryManagerWithMmapDirection(ctx context.Context, t testing.TB, mmapDirection arch.MmapDirection) *MemoryManager {
	p := platform.FromContext(ctx)
	mm, err := NewMemoryManager(p, pgalloc.MemoryFileFromContext(ctx))
	if err != nil {
		t.Fatalf("failed to create MemoryManager: %s", err)
	}
	minAddr, ok := p.MinUserAddress().RoundUp()
	if !ok {
		t.Fatalf("MinUserAddress %#x overflows when rounded up", p.MinUserAddress())
	}
	maxAddr := p.MaxUserAddress().RoundDown()
	mm.layout = arch.MmapLayout{
		MinAddr:          minAddr,
		MaxAddr:          maxAddr,
		BottomUpBase:     minAddr,
		TopDownBase:      maxAddr,
		DefaultDirection: mmapDirection,
	}
	return mm
}

func testMemoryManager(ctx context.Context, t testing.TB) *MemoryManager {
	return testMemoryManagerWithMmapDirection(ctx, t, arch.MmapBottomUp)
}

// +checklocksexclude:mm.mappingMu
func (mm *MemoryManager) realUsageAS() uint64 {
	mm.mappingMu.RLock()
	defer mm.mappingMu.RUnlock()
	return uint64(mm.vmas.Span())
}

func cloneMemoryManagerMetadata(ctx context.Context, src *MemoryManager) (*MemoryManager, error) {
	return cloneMemoryManagerMetadataWith(ctx, src, nil)
}

// cloneMemoryManagerMetadataWith is cloneMemoryManagerMetadata, with values
// added to the load's context.
func cloneMemoryManagerMetadataWith(ctx context.Context, src *MemoryManager, values map[any]any) (*MemoryManager, error) {
	const snapshotKey = 1
	snapshot, err := src.PrepareLiveForkSnapshot(snapshotKey)
	defer src.ClearLiveForkPMASnapshot()
	if err != nil {
		return nil, err
	}
	snapshots := LiveForkPMASnapshots{snapshotKey: snapshot}
	src.mf.MarkSavable()

	var metadata bytes.Buffer
	if _, err := state.Save(ctx, &metadata, src); err != nil {
		return nil, fmt.Errorf("state.Save: %w", err)
	}
	loadValues := map[any]any{
		pgalloc.CtxLiveForkClone: true,
		CtxLiveForkPMASnapshots:  snapshots,
	}
	for k, v := range values {
		loadValues[k] = v
	}
	loadCtx := context.WithValues(ctx, loadValues)
	dst := &MemoryManager{}
	if _, err := state.Load(loadCtx, &metadata, dst); err != nil {
		return nil, fmt.Errorf("state.Load: %w", err)
	}
	return dst, nil
}

// TestLiveForkAddressSpaces checks that a live fork's child's memory manager
// takes an address space made before the fork, and that those that none
// takes are released.
func TestLiveForkAddressSpaces(t *testing.T) {
	ctx := contexttest.Context(t)
	var none *LiveForkAddressSpaces
	if none.take() != nil {
		t.Errorf("nil LiveForkAddressSpaces gave an address space")
	}
	none.Release()

	parent := testMemoryManager(ctx, t)
	defer parent.DecUsers(ctx)
	spaces := NewLiveForkAddressSpaces(platform.FromContext(ctx), 2)
	defer spaces.Release()
	if len(spaces.spaces) != 2 {
		t.Fatalf("made %d address spaces, want 2", len(spaces.spaces))
	}
	made := map[platform.AddressSpace]bool{spaces.spaces[0]: true, spaces.spaces[1]: true}
	child, err := cloneMemoryManagerMetadataWith(ctx, parent, map[any]any{CtxLiveForkAddressSpaces: spaces})
	if err != nil {
		t.Fatalf("cloneMemoryManagerMetadataWith: %v", err)
	}
	defer child.DecUsers(ctx)
	if !made[child.as] {
		t.Errorf("the child's address space %v is not one made for it", child.as)
	}
	if len(spaces.spaces) != 1 {
		t.Errorf("%d address spaces left, want 1", len(spaces.spaces))
	}
	spaces.Release()
	if spaces.take() != nil {
		t.Errorf("an address space is left after Release")
	}
}

func newRemoteCloneMemoryFile(t *testing.T) *pgalloc.MemoryFile {
	return newRemoteCloneMemoryFileWithOpts(t, pgalloc.MemoryFileOpts{
		DelayedEviction:         pgalloc.DelayedEvictionDisabled,
		DisableIMAWorkAround:    true,
		DisableMemoryAccounting: true,
	})
}

func newRemoteCloneMemoryFileWithOpts(t *testing.T, opts pgalloc.MemoryFileOpts) *pgalloc.MemoryFile {
	t.Helper()
	file, err := os.CreateTemp("", "ttc-mm-remote-")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(file.Name()); err != nil {
		file.Close()
		t.Fatal(err)
	}
	mf, err := pgalloc.NewMemoryFile(file, opts)
	if err != nil {
		file.Close()
		t.Fatal(err)
	}
	return mf
}

func TestCaptureMemoryFileRangesIncludesUnfaultedAliasedMappableOwnerOnce(t *testing.T) {
	ctx := contexttest.Context(t)
	mm := testMemoryManager(ctx, t)
	defer mm.DecUsers(ctx)
	fr, err := mm.mf.Allocate(2*hostarch.PageSize, pgalloc.AllocOpts{})
	if err != nil {
		t.Fatal(err)
	}
	mappable := NewSpecialMappable("[capture-test]", mm.mf, fr)
	defer mappable.DecRef(ctx)
	for i := 0; i < 2; i++ {
		if _, err := mm.MMap(ctx, memmap.MMapOpts{
			Length:          fr.Length(),
			MappingIdentity: mappable,
			Mappable:        mappable,
			Perms:           hostarch.Read,
			MaxPerms:        hostarch.Read,
		}); err != nil {
			t.Fatalf("MMap alias %d: %v", i, err)
		}
	}
	mm.activeMu.RLock()
	noPMAs := mm.pmas.IsEmpty()
	mm.activeMu.RUnlock()
	if !noPMAs {
		t.Fatal("unfaulted special mappings unexpectedly have PMAs")
	}
	capture := pgalloc.NewMemoryRangeCapture()
	if err := mm.CaptureMemoryFileRanges(capture); err != nil {
		t.Fatal(err)
	}
	bindings, err := capture.Bindings()
	if err != nil {
		t.Fatal(err)
	}
	if len(bindings) != 2 {
		t.Fatalf("captured %d pages, want 2", len(bindings))
	}
	for _, binding := range bindings {
		if binding.References != 1 {
			t.Fatalf("aliased Mappable page has %d captured references, want 1", binding.References)
		}
	}
}

// A futex key of a shared mapping holds a reference on the mapping's identity
// if its caller asks for one, as a waiter's must, and none otherwise, as a
// wake's need not (see futex.Target.GetSharedKey).
func TestSharedFutexKeyReferences(t *testing.T) {
	ctx := contexttest.Context(t)
	memMgr := testMemoryManager(ctx, t)
	defer memMgr.DecUsers(ctx)
	fr, err := memMgr.mf.Allocate(hostarch.PageSize, pgalloc.AllocOpts{})
	if err != nil {
		t.Fatal(err)
	}
	mappable := NewSpecialMappable("[futex-test]", memMgr.mf, fr)
	defer mappable.DecRef(ctx)
	addr, err := memMgr.MMap(ctx, memmap.MMapOpts{
		Length: hostarch.PageSize, MappingIdentity: mappable, Mappable: mappable,
		Perms: hostarch.Read, MaxPerms: hostarch.Read,
	})
	if err != nil {
		t.Fatal(err)
	}
	const off = 8
	refs := mappable.ReadRefs()
	for _, ref := range []bool{false, true} {
		k, err := memMgr.GetSharedFutexKey(ctx, addr+off, ref)
		if err != nil {
			t.Fatalf("GetSharedFutexKey(ref %t): %v", ref, err)
		}
		if k.Mappable != memmap.Mappable(mappable) || k.Offset != off {
			t.Errorf("GetSharedFutexKey(ref %t): got the key of %v at %d, want the mapping's at %d", ref, k.Mappable, k.Offset, off)
		}
		want, wantRefs := memmap.MappingIdentity(nil), refs
		if ref {
			want, wantRefs = mappable, refs+1
		}
		if k.MappingIdentity != want {
			t.Errorf("GetSharedFutexKey(ref %t): got identity %v, want %v", ref, k.MappingIdentity, want)
		}
		if got := mappable.ReadRefs(); got != wantRefs {
			t.Errorf("GetSharedFutexKey(ref %t): the identity holds %d references, want %d", ref, got, wantRefs)
		}
		if k.MappingIdentity != nil {
			k.MappingIdentity.DecRef(ctx)
		}
	}
}

// countingMappable counts the calls of its InvalidateUnsavable.
type countingMappable struct {
	*SpecialMappable
	invalidated int
}

// InvalidateUnsavable implements memmap.Mappable.InvalidateUnsavable.
func (m *countingMappable) InvalidateUnsavable(ctx context.Context) error {
	m.invalidated++
	return m.SpecialMappable.InvalidateUnsavable(ctx)
}

func TestUnsavableMappablesInvalidatesEachMappableOnce(t *testing.T) {
	ctx := contexttest.Context(t)
	first := testMemoryManager(ctx, t)
	defer first.DecUsers(ctx)
	second := testMemoryManager(ctx, t)
	defer second.DecUsers(ctx)
	mappable := func(name string) *countingMappable {
		fr, err := first.mf.Allocate(hostarch.PageSize, pgalloc.AllocOpts{})
		if err != nil {
			t.Fatal(err)
		}
		return &countingMappable{SpecialMappable: NewSpecialMappable(name, first.mf, fr)}
	}
	shared, own := mappable("[shared]"), mappable("[own]")
	defer shared.DecRef(ctx)
	defer own.DecRef(ctx)
	mapIn := func(memMgr *MemoryManager, m *countingMappable, times int) {
		for i := 0; i < times; i++ {
			if _, err := memMgr.MMap(ctx, memmap.MMapOpts{
				Length: hostarch.PageSize, MappingIdentity: m.SpecialMappable, Mappable: m,
				Perms: hostarch.Read, MaxPerms: hostarch.Read,
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
	// The shared mappable is mapped three times in one and twice in the
	// other, as a binary is by each process that runs it.
	mapIn(first, shared, 3)
	mapIn(second, shared, 2)
	mapIn(second, own, 1)
	refs := shared.ReadRefs()
	mappables := make(UnsavableMappables)
	first.AddUnsavableMappables(mappables)
	second.AddUnsavableMappables(mappables)
	if err := mappables.Invalidate(ctx); err != nil {
		t.Fatal(err)
	}
	if shared.invalidated != 1 || own.invalidated != 1 {
		t.Errorf("invalidated the shared mappable %d times and the other %d, want once each", shared.invalidated, own.invalidated)
	}
	if got := shared.ReadRefs(); got != refs {
		t.Errorf("the shared mappable has %d references after the invalidation, against %d before", got, refs)
	}
}

func TestInvalidateMappingsForReboundSpecialMappable(t *testing.T) {
	ctx := contexttest.Context(t)
	memMgr := testMemoryManager(ctx, t)
	defer memMgr.DecUsers(ctx)

	writePage := func(value byte) memmap.FileRange {
		fr, err := memMgr.mf.Allocate(hostarch.PageSize, pgalloc.AllocOpts{Mode: pgalloc.AllocateAndCommit})
		if err != nil {
			t.Fatal(err)
		}
		blocks, err := memMgr.mf.MapInternal(fr, hostarch.ReadWrite)
		if err != nil {
			memMgr.mf.DecRef(fr)
			t.Fatal(err)
		}
		if _, err := safemem.CopySeq(blocks, safemem.BlockSeqOf(safemem.BlockFromSafeSlice([]byte{value}))); err != nil {
			memMgr.mf.DecRef(fr)
			t.Fatal(err)
		}
		return fr
	}
	oldRange := writePage(1)
	newRange := writePage(2)
	mappable := NewSpecialMappable("[rebind-test]", memMgr.mf, oldRange)
	defer mappable.DecRef(ctx)
	addr, err := memMgr.MMap(ctx, memmap.MMapOpts{
		Length: hostarch.PageSize, MappingIdentity: mappable, Mappable: mappable,
		Perms: hostarch.Read, MaxPerms: hostarch.Read,
	})
	if err != nil {
		t.Fatal(err)
	}
	read := func() byte {
		var got [1]byte
		if n, err := memMgr.CopyIn(ctx, addr, got[:], usermem.IOOpts{}); err != nil || n != 1 {
			t.Fatalf("CopyIn: n=%d err=%v", n, err)
		}
		return got[0]
	}
	if got := read(); got != 1 {
		t.Fatalf("initial byte=%d, want 1", got)
	}
	mappable.RebindMemoryFileRange(memMgr.mf, newRange)
	memMgr.InvalidateMappingsForMappable(mappable)
	if got := read(); got != 2 {
		t.Fatalf("byte after rebind=%d, want 2", got)
	}
}

func TestSpecialMappableSparseRestoreLinearizesDiscontiguousRanges(t *testing.T) {
	ctx := contexttest.Context(t)
	memMgr := testMemoryManager(ctx, t)
	defer memMgr.DecUsers(ctx)

	allocatePage := func(value byte) memmap.FileRange {
		fr, err := memMgr.mf.Allocate(hostarch.PageSize, pgalloc.AllocOpts{Mode: pgalloc.AllocateAndCommit})
		if err != nil {
			t.Fatal(err)
		}
		blocks, err := memMgr.mf.MapInternal(fr, hostarch.ReadWrite)
		if err != nil {
			memMgr.mf.DecRef(fr)
			t.Fatal(err)
		}
		data := bytes.Repeat([]byte{value}, hostarch.PageSize)
		if _, err := safemem.CopySeq(blocks, safemem.BlockSeqOf(safemem.BlockFromSafeSlice(data))); err != nil {
			memMgr.mf.DecRef(fr)
			t.Fatal(err)
		}
		return fr
	}
	source, err := memMgr.mf.Allocate(2*hostarch.PageSize, pgalloc.AllocOpts{})
	if err != nil {
		t.Fatal(err)
	}
	first := allocatePage(0x11)
	gap := allocatePage(0x99)
	defer memMgr.mf.DecRef(gap)
	second := allocatePage(0x22)
	relocation := pgalloc.NewSparseRelocation()
	if err := relocation.Add(memMgr.mf.ResourceID(), source.Start, first.Start); err != nil {
		t.Fatal(err)
	}
	if err := relocation.Add(memMgr.mf.ResourceID(), source.Start+hostarch.PageSize, second.Start); err != nil {
		t.Fatal(err)
	}
	mappable := NewSpecialMappable("[sparse-test]", memMgr.mf, source)
	references := pgalloc.NewSparseReferenceTransaction()
	loadCtx := context.WithValues(ctx, map[any]any{
		pgalloc.CtxMemoryFile:        memMgr.mf,
		pgalloc.CtxSparseRelocation:  relocation,
		pgalloc.CtxSparseRestoreRefs: references,
		pgalloc.CtxLiveForkClone:     true,
	})
	mappable.afterLoad(loadCtx)
	if err := references.Commit(); err != nil {
		t.Fatal(err)
	}
	// In a real sparse restore the serialized source offsets do not own ranges
	// in the target MemoryFile. This test allocated them only to obtain valid
	// logical page identities.
	memMgr.mf.DecRef(source)
	memMgr.mf.DecRef(first)
	memMgr.mf.DecRef(second)
	defer mappable.DecRef(ctx)

	translations, err := mappable.Translate(ctx,
		memmap.MappableRange{End: 2 * hostarch.PageSize},
		memmap.MappableRange{End: 2 * hostarch.PageSize}, hostarch.Read)
	if err != nil {
		t.Fatal(err)
	}
	if len(translations) != 1 || translations[0].Offset == first.Start || translations[0].Offset == second.Start {
		t.Fatalf("translations=%+v, want one newly allocated contiguous range", translations)
	}
	if mappable.Length() != 2*hostarch.PageSize {
		t.Fatalf("length=%d, want %d", mappable.Length(), 2*hostarch.PageSize)
	}
	contents, err := memMgr.mf.MapInternal(mappable.FileRange(), hostarch.Read)
	if err != nil {
		t.Fatal(err)
	}
	var got [2]byte
	for i, offset := range []uint64{0, hostarch.PageSize} {
		got[i] = contents.DropFirst64(offset).Head().ToSlice()[0]
	}
	if got != [2]byte{0x11, 0x22} {
		t.Fatalf("linearized page prefixes=%#x, want 0x11,0x22", got)
	}
}

// +checklocksignore: the test inspects MemoryManagers that nothing else uses.
func TestLiveForkRemoteMemoryClone(t *testing.T) {
	ctx := contexttest.Context(t)
	parent := testMemoryManager(ctx, t)
	defer parent.DecUsers(ctx)

	addr, err := parent.MMap(ctx, memmap.MMapOpts{
		Length:   4 * hostarch.PageSize,
		Private:  true,
		Perms:    hostarch.ReadWrite,
		MaxPerms: hostarch.AnyAccess,
	})
	if err != nil {
		t.Fatalf("MMap: %v", err)
	}
	want := bytes.Repeat([]byte("remote-memory-"), 300)
	if n, err := parent.CopyOut(ctx, addr+hostarch.PageSize-100, want, usermem.IOOpts{}); err != nil || n != len(want) {
		t.Fatalf("parent.CopyOut: n=%d err=%v", n, err)
	}

	const snapshotKey = 1
	pmaSnapshot, err := parent.PrepareLiveForkSnapshot(snapshotKey)
	defer parent.ClearLiveForkPMASnapshot()
	if err != nil {
		t.Fatal(err)
	}
	pmaSnapshots := LiveForkPMASnapshots{snapshotKey: pmaSnapshot}
	parent.mf.MarkSavable()
	var metadata bytes.Buffer
	if _, err := state.Save(ctx, &metadata, parent); err != nil {
		t.Fatalf("state.Save: %v", err)
	}

	targetMF := newRemoteCloneMemoryFile(t)
	defer targetMF.Destroy()
	regions, loads, err := pgalloc.CloneMemoryFileMetadataForRemote(ctx, parent.mf, targetMF)
	if err != nil {
		t.Fatalf("CloneMemoryFileMetadataForRemote: %v", err)
	}
	snapshot, err := pgalloc.NewRemoteSnapshot(regions)
	if err != nil {
		t.Fatalf("NewRemoteSnapshot: %v", err)
	}
	// A distributed source resumes before its target necessarily faults any
	// pages. Verify that a subsequent source write cannot change the fork-time
	// bytes served to the demand-paged child.
	mutated := bytes.Repeat([]byte("source-after-fork---"), 200)
	if n, err := parent.CopyOut(ctx, addr+hostarch.PageSize-100, mutated, usermem.IOOpts{}); err != nil || n != len(mutated) {
		t.Fatalf("parent.CopyOut after snapshot: n=%d err=%v", n, err)
	}
	reader := pgalloc.NewLoopbackRemoteReader(snapshot, 64<<10, 16, 4)
	loaderDone := make(chan error, 1)
	pages, err := pgalloc.StartAsyncPagesFileLoad(reader, func(err error) { loaderDone <- err }, nil, pgalloc.AsyncPagesFileLoadOpts{})
	if err != nil {
		t.Fatalf("StartAsyncPagesFileLoad: %v", err)
	}
	if err := targetMF.AttachRemotePageLoad(pages, loads, nil, nil); err != nil {
		t.Fatalf("AttachRemotePageLoad: %v", err)
	}
	pages.MemoryFilesDone()

	loadCtx := context.WithValues(ctx, map[any]any{
		pgalloc.CtxMemoryFile:                targetMF,
		pgalloc.CtxLiveForkClone:             true,
		pgalloc.CtxLiveForkRemoteMemoryClone: true,
		CtxLiveForkPMASnapshots:              pmaSnapshots,
	})
	child := &MemoryManager{}
	if _, err := state.Load(loadCtx, bytes.NewReader(metadata.Bytes()), child); err != nil {
		t.Fatalf("state.Load: %v", err)
	}
	defer child.DecUsers(ctx)
	for pseg := child.pmas.FirstSegment(); pseg.Ok(); pseg = pseg.NextSegment() {
		if got, ok := pseg.ValuePtr().file.(*pgalloc.MemoryFile); ok && got != targetMF {
			t.Fatalf("child PMA retained source MemoryFile %p, want target %p", got, targetMF)
		}
	}

	got := make([]byte, len(want))
	if n, err := child.CopyIn(ctx, addr+hostarch.PageSize-100, got, usermem.IOOpts{}); err != nil || n != len(got) {
		t.Fatalf("child.CopyIn: n=%d err=%v", n, err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("remote-memory child observed incorrect fork-time contents")
	}
	if err := targetMF.AwaitLoadAll(); err != nil {
		t.Fatalf("AwaitLoadAll: %v", err)
	}
	if err := <-loaderDone; err != nil {
		t.Fatalf("remote loader: %v", err)
	}
	if stats := snapshot.Stats(); !stats.Closed || stats.PagesOutstanding != 0 {
		t.Fatalf("snapshot was not drained: %+v", stats)
	}

	childBytes := []byte("child-private")
	if n, err := child.CopyOut(ctx, addr, childBytes, usermem.IOOpts{}); err != nil || n != len(childBytes) {
		t.Fatalf("child.CopyOut: n=%d err=%v", n, err)
	}
	parentBytes := make([]byte, len(childBytes))
	if n, err := parent.CopyIn(ctx, addr, parentBytes, usermem.IOOpts{}); err != nil || n != len(parentBytes) {
		t.Fatalf("parent.CopyIn: n=%d err=%v", n, err)
	}
	if bytes.Equal(parentBytes, childBytes) {
		t.Fatal("remote child write changed source memory")
	}
}

// +checklocksignore: the test inspects MemoryManagers that nothing else uses.
func TestDistributedForkRemoteMemoryClone(t *testing.T) {
	ctx := contexttest.Context(t)
	parent := testMemoryManager(ctx, t)
	defer parent.DecUsers(ctx)
	addr, err := parent.MMap(ctx, memmap.MMapOpts{
		Length: 4 * hostarch.PageSize, Private: true,
		Perms: hostarch.ReadWrite, MaxPerms: hostarch.AnyAccess,
	})
	if err != nil {
		t.Fatalf("MMap: %v", err)
	}
	want := bytes.Repeat([]byte("distributed-memory-"), 200)
	if n, err := parent.CopyOut(ctx, addr+hostarch.PageSize-100, want, usermem.IOOpts{}); err != nil || n != len(want) {
		t.Fatalf("parent.CopyOut: n=%d err=%v", n, err)
	}
	parent.PrepareDistributedForkCOW()
	if parent.liveForkPMAKey != 0 {
		t.Fatalf("distributed PMA key is %d, want 0", parent.liveForkPMAKey)
	}
	savedPMAs := parent.savePmas()
	parent.activeMu.RLock()
	noPMAs := parent.pmas.IsEmpty()
	parent.activeMu.RUnlock()
	if noPMAs || len(savedPMAs) == 0 {
		t.Fatal("distributed source has no serializable PMAs")
	}
	capture := pgalloc.NewMemoryRangeCapture()
	if err := parent.CaptureMemoryFileRanges(capture); err != nil {
		t.Fatalf("CaptureMemoryFileRanges: %v", err)
	}
	bindings, err := capture.Bindings()
	if err != nil {
		t.Fatalf("capture.Bindings: %v", err)
	}
	wantCapturedPages := 0
	for _, pma := range savedPMAs {
		wantCapturedPages += int(pma.End-pma.Start) / hostarch.PageSize
	}
	if len(bindings) != wantCapturedPages {
		t.Fatalf("captured %d PMA pages, want %d", len(bindings), wantCapturedPages)
	}
	parent.mf.MarkSavable()
	var metadata bytes.Buffer
	if _, err := state.Save(ctx, &metadata, parent); err != nil {
		t.Fatalf("state.Save: %v", err)
	}
	targetMF := newRemoteCloneMemoryFile(t)
	defer targetMF.Destroy()
	regions, loads, err := pgalloc.CloneMemoryFileMetadataForRemote(ctx, parent.mf, targetMF)
	if err != nil {
		t.Fatalf("CloneMemoryFileMetadataForRemote: %v", err)
	}
	snapshot, err := pgalloc.NewRemoteSnapshot(regions)
	if err != nil {
		t.Fatalf("NewRemoteSnapshot: %v", err)
	}
	reader := pgalloc.NewLoopbackRemoteReader(snapshot, 64<<10, 16, 4)
	pages, err := pgalloc.StartAsyncPagesFileLoad(reader, nil, nil, pgalloc.AsyncPagesFileLoadOpts{})
	if err != nil {
		t.Fatalf("StartAsyncPagesFileLoad: %v", err)
	}
	if err := targetMF.AttachRemotePageLoad(pages, loads, nil, nil); err != nil {
		t.Fatalf("AttachRemotePageLoad: %v", err)
	}
	pages.MemoryFilesDone()
	loadCtx := context.WithValues(ctx, map[any]any{
		pgalloc.CtxMemoryFile:                targetMF,
		pgalloc.CtxLiveForkClone:             true,
		pgalloc.CtxLiveForkRemoteMemoryClone: true,
	})
	child := &MemoryManager{}
	if _, err := state.Load(loadCtx, bytes.NewReader(metadata.Bytes()), child); err != nil {
		t.Fatalf("state.Load: %v", err)
	}
	defer child.DecUsers(ctx)
	if child.pmas.IsEmpty() {
		t.Fatal("distributed child restored no PMAs")
	}
	got := make([]byte, len(want))
	if n, err := child.CopyIn(ctx, addr+hostarch.PageSize-100, got, usermem.IOOpts{}); err != nil || n != len(got) {
		t.Fatalf("child.CopyIn: n=%d err=%v", n, err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("distributed child observed incorrect fork-time contents")
	}
}

// +checklocksignore: the test inspects MemoryManagers that nothing else uses.
func TestLiveForkSourceCOWEmitsRemotePushHint(t *testing.T) {
	ctx := contexttest.Context(t)
	parent := testMemoryManager(ctx, t)
	defer parent.DecUsers(ctx)
	addr, err := parent.MMap(ctx, memmap.MMapOpts{
		Length: hostarch.PageSize, Private: true,
		Perms: hostarch.ReadWrite, MaxPerms: hostarch.AnyAccess,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parent.CopyOut(ctx, addr, []byte{1}, usermem.IOOpts{}); err != nil {
		t.Fatal(err)
	}
	_, err = parent.PrepareLiveForkSnapshot(1)
	defer parent.ClearLiveForkPMASnapshot()
	if err != nil {
		t.Fatal(err)
	}
	pseg := parent.pmas.FindSegment(addr)
	if !pseg.Ok() {
		t.Fatal("parent PMA missing")
	}
	fr := pseg.fileRange()
	snapshot, err := pgalloc.NewRemoteSnapshot([]pgalloc.RemoteSnapshotRegion{{ID: 1, File: parent.mf, Range: fr}})
	if err != nil {
		t.Fatal(err)
	}
	defer snapshot.Close()
	if _, err := parent.CopyOut(ctx, addr, []byte{2}, usermem.IOOpts{}); err != nil {
		t.Fatal(err)
	}
	select {
	case hint := <-snapshot.PushHints():
		if hint.StreamOffset != 0 || hint.Length != hostarch.PageSize {
			t.Fatalf("push hint=%+v", hint)
		}
	default:
		t.Fatal("source COW emitted no remote push hint")
	}
}

// +checklocksignore: the test inspects MemoryManagers that nothing else uses.
func TestLiveForkPrivateAnonymousMemoryCOW(t *testing.T) {
	ctx := contexttest.Context(t)
	parent := testMemoryManager(ctx, t)
	defer parent.DecUsers(ctx)

	addr, err := parent.MMap(ctx, memmap.MMapOpts{
		Length:   2 * hostarch.PageSize,
		Private:  true,
		Perms:    hostarch.ReadWrite,
		MaxPerms: hostarch.AnyAccess,
	})
	if err != nil {
		t.Fatalf("MMap: %v", err)
	}
	initial := []byte("parent-before-fork")
	if n, err := parent.CopyOut(ctx, addr, initial, usermem.IOOpts{}); err != nil || n != len(initial) {
		t.Fatalf("parent.CopyOut: n=%d err=%v", n, err)
	}

	child, err := cloneMemoryManagerMetadata(ctx, parent)
	if err != nil {
		t.Fatalf("cloneMemoryManagerMetadata: %v", err)
	}
	defer child.DecUsers(ctx)
	parentBefore := parent.pmas.FindSegment(addr)
	childBefore := child.pmas.FindSegment(addr)
	if !parentBefore.Ok() || !childBefore.Ok() {
		t.Fatal("forked PMA missing")
	}
	parentID, parentVersion, ok := parent.mf.LogicalPageVersionAt(parentBefore.fileRange().Start)
	if !ok {
		t.Fatal("parent PMA has no logical page identity")
	}
	childID, childVersion, ok := child.mf.LogicalPageVersionAt(childBefore.fileRange().Start)
	if !ok || childID != parentID || childVersion != parentVersion {
		t.Fatalf("child did not initially share page version: parent=(%+v,%+v) child=(%+v,%+v,%v)", parentID, parentVersion, childID, childVersion, ok)
	}

	read := func(name string, memMgr *MemoryManager) string {
		buf := make([]byte, len(initial))
		if n, err := memMgr.CopyIn(ctx, addr, buf, usermem.IOOpts{}); err != nil || n != len(buf) {
			t.Fatalf("%s.CopyIn: n=%d err=%v", name, n, err)
		}
		return string(buf)
	}
	if got := read("child", child); got != string(initial) {
		t.Fatalf("child initial bytes: got %q, want %q", got, initial)
	}

	childBytes := []byte("child--after--fork")
	if n, err := child.CopyOut(ctx, addr, childBytes, usermem.IOOpts{}); err != nil || n != len(childBytes) {
		t.Fatalf("child.CopyOut: n=%d err=%v", n, err)
	}
	childAfter := child.pmas.FindSegment(addr)
	if !childAfter.Ok() {
		t.Fatal("child PMA missing after CoW")
	}
	childID, childVersion, ok = child.mf.LogicalPageVersionAt(childAfter.fileRange().Start)
	if !ok || childID != parentID || childVersion == parentVersion {
		t.Fatalf("child CoW identities: parent=(%+v,%+v) child=(%+v,%+v,%v)", parentID, parentVersion, childID, childVersion, ok)
	}
	if got := read("parent", parent); got != string(initial) {
		t.Errorf("child write changed parent: got %q, want %q", got, initial)
	}
	if got := read("child", child); got != string(childBytes) {
		t.Errorf("child write missing in child: got %q, want %q", got, childBytes)
	}

	parentBytes := []byte("parent-after-fork")
	if n, err := parent.CopyOut(ctx, addr, parentBytes, usermem.IOOpts{}); err != nil || n != len(parentBytes) {
		t.Fatalf("parent.CopyOut after fork: n=%d err=%v", n, err)
	}
	if got := read("child", child); got != string(childBytes) {
		t.Errorf("parent write changed child: got %q, want %q", got, childBytes)
	}
}

// A live fork's new branch reads zeroes in the memory that
// madvise(MADV_WIPEONFORK) marked, as a child of fork(2) does, and keeps the
// mark; it keeps the rest of its memory, and its source keeps all of it.
//
// +checklocksignore: the test inspects MemoryManagers that nothing else uses.
func TestWipeOnForkPagesEmptyOnlyTheNewBranchsMarkedMemory(t *testing.T) {
	ctx := contexttest.Context(t)
	parent := testMemoryManager(ctx, t)
	defer parent.DecUsers(ctx)
	const length = 4 * hostarch.PageSize
	addr := populatedPrivateMapping(ctx, t, parent, length)
	data := bytes.Repeat([]byte{0xab}, length)
	if n, err := parent.CopyOut(ctx, addr, data, usermem.IOOpts{}); err != nil || n != length {
		t.Fatalf("parent.CopyOut: n=%d err=%v", n, err)
	}
	read := func(name string, memMgr *MemoryManager) []byte {
		buf := make([]byte, length)
		if n, err := memMgr.CopyIn(ctx, addr, buf, usermem.IOOpts{}); err != nil || n != length {
			t.Fatalf("%s.CopyIn: n=%d err=%v", name, n, err)
		}
		return buf
	}
	// A fork of memory with nothing marked keeps all of it.
	unmarked, err := cloneMemoryManagerMetadata(ctx, parent)
	if err != nil {
		t.Fatalf("cloneMemoryManagerMetadata: %v", err)
	}
	defer unmarked.DecUsers(ctx)
	if got := unmarked.WipeOnForkPages(); got != 0 {
		t.Errorf("WipeOnForkPages() of unmarked memory = %d, want 0", got)
	}
	if got := read("unmarked", unmarked); !bytes.Equal(got, data) {
		t.Errorf("a fork of unmarked memory reads %x, want %x", got, data)
	}
	// The middle two pages, which splits the vma.
	marked := hostarch.AddrRange{Start: addr + hostarch.PageSize, End: addr + 3*hostarch.PageSize}
	if err := parent.SetWipeOnFork(marked.Start, uint64(marked.Length()), true); err != nil {
		t.Fatalf("SetWipeOnFork: %v", err)
	}
	wiped := append([]byte(nil), data...)
	clear(wiped[hostarch.PageSize : 3*hostarch.PageSize])

	child, err := cloneMemoryManagerMetadata(ctx, parent)
	if err != nil {
		t.Fatalf("cloneMemoryManagerMetadata: %v", err)
	}
	defer child.DecUsers(ctx)
	if got := child.WipeOnForkPages(); got != uint64(marked.Length()) {
		t.Errorf("child.WipeOnForkPages() = %d, want %d", got, marked.Length())
	}
	if got := read("child", child); !bytes.Equal(got, wiped) {
		t.Errorf("child reads %x, want %x", got, wiped)
	}
	if got := read("parent", parent); !bytes.Equal(got, data) {
		t.Errorf("parent reads %x after its fork, want %x", got, data)
	}

	// The mark stays: the child's own fork drops what the child wrote there.
	if n, err := child.CopyOut(ctx, marked.Start, []byte{0xcd}, usermem.IOOpts{}); err != nil || n != 1 {
		t.Fatalf("child.CopyOut: n=%d err=%v", n, err)
	}
	grandchild, err := cloneMemoryManagerMetadata(ctx, child)
	if err != nil {
		t.Fatalf("cloneMemoryManagerMetadata(child): %v", err)
	}
	defer grandchild.DecUsers(ctx)
	if got := grandchild.WipeOnForkPages(); got == 0 {
		t.Error("grandchild.WipeOnForkPages() dropped nothing")
	}
	if got := read("grandchild", grandchild); !bytes.Equal(got, wiped) {
		t.Errorf("grandchild reads %x, want %x", got, wiped)
	}
	childData := append([]byte(nil), wiped...)
	childData[hostarch.PageSize] = 0xcd
	if got := read("child", child); !bytes.Equal(got, childData) {
		t.Errorf("child reads %x after its fork, want %x", got, childData)
	}
}

// populatedPrivateMapping maps length bytes of private anonymous memory in
// memMgr and touches every page, so that all of it is resident.
func populatedPrivateMapping(ctx context.Context, t testing.TB, memMgr *MemoryManager, length uint64) hostarch.Addr {
	t.Helper()
	addr, err := memMgr.MMap(ctx, memmap.MMapOpts{
		Length:   length,
		Private:  true,
		Perms:    hostarch.ReadWrite,
		MaxPerms: hostarch.AnyAccess,
	})
	if err != nil {
		t.Fatalf("MMap: %v", err)
	}
	for page := addr; page < addr+hostarch.Addr(length); page += hostarch.PageSize {
		if _, err := memMgr.CopyOut(ctx, page, []byte{1}, usermem.IOOpts{}); err != nil {
			t.Fatalf("faulting page %#x: %v", page, err)
		}
	}
	return addr
}

// sharesPage reports whether a and b hold the same version of the page at
// addr, which is to say that neither has copied it since they forked.
//
// +checklocksignore: the test inspects MemoryManagers that nothing else uses.
func sharesPage(t testing.TB, a, b *MemoryManager, addr hostarch.Addr) bool {
	t.Helper()
	version := func(memMgr *MemoryManager) pgalloc.PageVersionID {
		pseg := memMgr.pmas.FindSegment(addr)
		if !pseg.Ok() {
			t.Fatalf("no pma at %#x", addr)
		}
		_, v, ok := memMgr.mf.LogicalPageVersionAt(pseg.fileRange().Start + uint64(addr-pseg.Start()))
		if !ok {
			t.Fatalf("no page identity at %#x", addr)
		}
		return v
	}
	return version(a) == version(b)
}

// A write after a live fork copies the page written and nothing around it.
//
// The copy used to be widened to the surrounding huge page, so one written
// byte duplicated 2 MiB and gave all 512 pages new content versions: the
// branches diverged 512 times faster than either wrote, and every later
// capture or transfer saw 512 changed pages where one had changed.
//
// +checklocksignore: the test inspects MemoryManagers that nothing else uses.
func TestLiveForkCopyOnWriteCopiesOnlyTheWrittenPage(t *testing.T) {
	ctx := contexttest.Context(t)
	parent := testMemoryManager(ctx, t)
	defer parent.DecUsers(ctx)
	// Two huge pages of address space guarantee one aligned huge page inside.
	addr := populatedPrivateMapping(ctx, t, parent, 2*hostarch.HugePageSize)
	child, err := cloneMemoryManagerMetadata(ctx, parent)
	if err != nil {
		t.Fatalf("cloneMemoryManagerMetadata: %v", err)
	}
	defer child.DecUsers(ctx)

	target := addr.HugeRoundDown() + hostarch.HugePageSize + 7*hostarch.PageSize
	if err := child.HandleUserFault(ctx, target, hostarch.Write, 0); err != nil {
		t.Fatalf("child write fault: %v", err)
	}
	if got := child.pmas.FindSegment(target).Range().Length(); got != hostarch.PageSize {
		t.Fatalf("a one-page write fault copied %d bytes, want one page", got)
	}
	if sharesPage(t, child, parent, target) {
		t.Fatal("the written page still shares the parent's version")
	}
	for _, neighbor := range []hostarch.Addr{target - hostarch.PageSize, target + hostarch.PageSize} {
		if !sharesPage(t, child, parent, neighbor) {
			t.Fatalf("the unwritten page at %#x was copied with the written one", neighbor)
		}
	}
}

// A write fault that continues a sequential run copies ahead; any other
// copies only its page.
//
// Page-by-page copying costs a platform round trip per page, which made a
// front-to-back rewrite after a fork thirteen times slower. A run of write
// faults that each begin where the previous one ended asks for twice as much
// each time, so a sweep reaches huge-page copies quickly while scattered
// writes stay exact.
func TestLiveForkCopyOnWriteWidensOnlyForSequentialRuns(t *testing.T) {
	ctx := contexttest.Context(t)
	parent := testMemoryManager(ctx, t)
	defer parent.DecUsers(ctx)
	addr := populatedPrivateMapping(ctx, t, parent, 2*hostarch.HugePageSize)
	child, err := cloneMemoryManagerMetadata(ctx, parent)
	if err != nil {
		t.Fatalf("cloneMemoryManagerMetadata: %v", err)
	}
	defer child.DecUsers(ctx)
	base := addr.HugeRoundDown() + hostarch.HugePageSize
	page := func(n int) hostarch.Addr { return base + hostarch.Addr(n)*hostarch.PageSize }

	// A sequential run: pages 0 and 1 are written; the second copy doubles.
	for _, n := range []int{0, 1} {
		if err := child.HandleUserFault(ctx, page(n), hostarch.Write, 0); err != nil {
			t.Fatalf("write fault on page %d: %v", n, err)
		}
	}
	if sharesPage(t, child, parent, page(2)) {
		t.Fatal("a write continuing a run did not copy ahead")
	}
	if !sharesPage(t, child, parent, page(3)) {
		t.Fatal("the second copy of a run copied more than twice the first")
	}
	// A write elsewhere breaks the run and copies one page.
	if err := child.HandleUserFault(ctx, page(100), hostarch.Write, 0); err != nil {
		t.Fatalf("write fault on page 100: %v", err)
	}
	if !sharesPage(t, child, parent, page(101)) || !sharesPage(t, child, parent, page(99)) {
		t.Fatal("a write outside the run copied its neighbours")
	}
}

// Threads that each sweep their own part of one mapping after a fork, their
// faults interleaved, each keep their run, which doubles at each of their
// faults; a thread's run does not continue another's.
//
// Each fault used to replace the vma's record of the others' runs, so threads
// sweeping at once copied a page per fault: 4 threads rewriting 64 MiB after a
// fork took 7 times as long as one.
func TestLiveForkCopyOnWriteRunsArePerThread(t *testing.T) {
	ctx := contexttest.Context(t)
	parent := testMemoryManager(ctx, t)
	defer parent.DecUsers(ctx)
	addr := populatedPrivateMapping(ctx, t, parent, 2*hostarch.HugePageSize)
	child, err := cloneMemoryManagerMetadata(ctx, parent)
	if err != nil {
		t.Fatalf("cloneMemoryManagerMetadata: %v", err)
	}
	defer child.DecUsers(ctx)
	base := addr.HugeRoundDown() + hostarch.HugePageSize
	page := func(n int) hostarch.Addr { return base + hostarch.Addr(n)*hostarch.PageSize }
	var a, b, c WriteRun
	write := func(run *WriteRun, n int) {
		t.Helper()
		if err := child.HandleThreadUserFault(ctx, page(n), hostarch.Write, 0, run); err != nil {
			t.Fatalf("write fault on page %d: %v", n, err)
		}
	}
	copied := func(from, to int) {
		t.Helper()
		for n := from; n < to; n++ {
			if sharesPage(t, child, parent, page(n)) {
				t.Errorf("page %d was not copied", n)
			}
		}
		if !sharesPage(t, child, parent, page(to)) {
			t.Errorf("page %d was copied", to)
		}
	}
	// Thread a sweeps up from page 0 and thread b from page 256, in turn:
	// 1, 2 and 4 pages each.
	for _, n := range []int{0, 1, 3} {
		write(&a, n)
		write(&b, 256+n)
	}
	copied(0, 7)
	copied(256, 263)
	// Thread c, writing where thread a's run ends, begins a run of its own.
	write(&c, 7)
	copied(7, 8)
}

// guestPageTablesPlatform is a platform that writes its guests' page tables
// itself, a MapUnit at a time, as KVM does.
type guestPageTablesPlatform struct {
	platform.Platform
}

// MapUnit implements platform.Platform.MapUnit.
func (guestPageTablesPlatform) MapUnit() uint64 {
	return hostarch.HugePageSize
}

// A write fault that copies pages to break copy-on-write maps the copy
// committed where the host keeps the application's page tables, while no
// other thread of the address space faults: the copy wrote its pages, so the
// host holds them, and the application touches them, as it wrote one and a
// copy ahead is for a sweep. Mapped uncommitted, each page took a fault of the
// host's in the application, and one thread rewriting memory after a fork
// took up to 2.4 times as long. Threads that fault at once fill their own page
// tables, at once, where the stub thread that maps for them all would fill
// them in turn; threads that share the address space without faulting change
// nothing. A platform that writes its guests' page tables commits only the
// Sentry's mappings of the pages, which the copy populated, and maps the copy
// uncommitted. A fault on fresh memory maps it uncommitted in every case.
//
// +checklocksignore: the test inspects MemoryManagers that nothing else uses.
func TestLiveForkCopyOnWriteMapsCopiesCommitted(t *testing.T) {
	for _, test := range []struct {
		name     string
		guest    bool
		shared   bool
		faulting bool
		commit   bool
	}{
		{name: "host page tables", commit: true},
		{name: "host page tables, another thread", shared: true, commit: true},
		{name: "host page tables, another thread faulting", shared: true, faulting: true, commit: false},
		{name: "guest page tables", guest: true, commit: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := contexttest.Context(t)
			parent := testMemoryManager(ctx, t)
			defer parent.DecUsers(ctx)
			addr := populatedPrivateMapping(ctx, t, parent, 2*hostarch.HugePageSize)
			child, err := cloneMemoryManagerMetadata(ctx, parent)
			if err != nil {
				t.Fatalf("cloneMemoryManagerMetadata: %v", err)
			}
			defer child.DecUsers(ctx)
			if test.shared {
				// Another thread's.
				if !child.IncUsers() {
					t.Fatal("IncUsers failed")
				}
				defer child.DecUsers(ctx)
			}
			if test.faulting {
				// In HandleThreadUserFault, as another thread's fault.
				child.faulting.Add(1)
				defer child.faulting.Add(-1)
			}
			if test.guest {
				child.p = guestPageTablesPlatform{child.p}
			}
			as := &mapRecordingAddressSpace{AddressSpace: child.as, mapped: map[hostarch.Addr]bool{}}
			child.as = as
			defer func() { child.as = as.AddressSpace }()
			base := addr.HugeRoundDown() + hostarch.HugePageSize
			page := func(n int) hostarch.Addr { return base + hostarch.Addr(n)*hostarch.PageSize }

			// A sweep: pages 0, 1 and 2, then 3 to 6.
			var run WriteRun
			for _, n := range []int{0, 1, 3} {
				if err := child.HandleThreadUserFault(ctx, page(n), hostarch.Write, 0, &run); err != nil {
					t.Fatalf("write fault on page %d: %v", n, err)
				}
			}
			// And a scattered write.
			if err := child.HandleThreadUserFault(ctx, page(100), hostarch.Write, 0, &run); err != nil {
				t.Fatalf("write fault on page 100: %v", err)
			}
			for _, copied := range []hostarch.AddrRange{
				{Start: page(0), End: page(1)},
				{Start: page(1), End: page(3)},
				{Start: page(3), End: page(7)},
				{Start: page(100), End: page(101)},
			} {
				found := false
				for _, m := range as.maps {
					if m.ar.IsSupersetOf(copied) {
						found = true
						if m.precommit != test.commit {
							t.Errorf("the copy %v was mapped (%v) committed %v, want %v", copied, m.ar, m.precommit, test.commit)
						}
					}
				}
				if !found {
					t.Errorf("the copy %v was not mapped; mappings %v", copied, as.maps)
				}
			}

			// More than the 2 MiB that mmap populates as it maps anonymous
			// memory.
			fresh, err := child.MMap(ctx, memmap.MMapOpts{
				Length:   2 * hostarch.HugePageSize,
				Private:  true,
				Perms:    hostarch.ReadWrite,
				MaxPerms: hostarch.AnyAccess,
			})
			if err != nil {
				t.Fatalf("MMap: %v", err)
			}
			maps := len(as.maps)
			if err := child.HandleUserFault(ctx, fresh, hostarch.Write, 0); err != nil {
				t.Fatalf("write fault on fresh memory: %v", err)
			}
			if len(as.maps) == maps {
				t.Fatal("a fault on fresh memory mapped nothing")
			}
			for _, m := range as.maps[maps:] {
				if m.precommit {
					t.Errorf("a fault on fresh memory mapped %v committed", m.ar)
				}
			}
		})
	}
}

// hugePageParent returns a MemoryManager, in a MemoryFile whose huge memory is
// 2 MiB pages, that maps a 2 MiB page at the returned address, page n of which
// holds n.
func hugePageParent(t *testing.T) (ctx context.Context, parent *MemoryManager, base hostarch.Addr) {
	t.Helper()
	ctx = contexttest.Context(t)
	mf := newRemoteCloneMemoryFileWithOpts(t, pgalloc.MemoryFileOpts{
		DelayedEviction:         pgalloc.DelayedEvictionDisabled,
		DisableIMAWorkAround:    true,
		DisableMemoryAccounting: true,
		ExpectHugepages:         true,
	})
	t.Cleanup(mf.Destroy)
	ctx = context.WithValues(ctx, map[any]any{pgalloc.CtxMemoryFile: mf})
	parent = testMemoryManager(ctx, t)
	t.Cleanup(func() { parent.DecUsers(ctx) })
	// Two huge pages of address space hold one aligned huge page.
	addr := populatedPrivateMapping(ctx, t, parent, 2*hostarch.HugePageSize)
	base = addr.HugeRoundDown() + hostarch.HugePageSize
	for n := 0; n < hugePagePages; n++ {
		if _, err := parent.CopyOut(ctx, base+hostarch.Addr(n)*hostarch.PageSize, []byte{byte(n), byte(n >> 8)}, usermem.IOOpts{}); err != nil {
			t.Fatalf("writing page %d: %v", n, err)
		}
	}
	if _, ok := parent.mf.HugePageAt(fileOffsetAt(t, parent, base)); !ok {
		t.Fatal("setup: the parent's huge memory is not a 2 MiB page")
	}
	return ctx, parent, base
}

// hugePageFork returns hugePageParent's parent and its live fork, which share
// the 2 MiB page at the returned address.
func hugePageFork(t *testing.T) (ctx context.Context, parent, child *MemoryManager, base hostarch.Addr) {
	t.Helper()
	ctx, parent, base = hugePageParent(t)
	child, err := cloneMemoryManagerMetadata(ctx, parent)
	if err != nil {
		t.Fatalf("cloneMemoryManagerMetadata: %v", err)
	}
	t.Cleanup(func() { child.DecUsers(ctx) })
	return ctx, parent, child, base
}

const hugePagePages = hostarch.HugePageSize / hostarch.PageSize

// fileOffsetAt returns the offset of the page that memMgr maps at addr.
//
// +checklocksignore: the test inspects MemoryManagers that nothing else uses.
func fileOffsetAt(t testing.TB, memMgr *MemoryManager, addr hostarch.Addr) uint64 {
	t.Helper()
	pseg := memMgr.pmas.FindSegment(addr)
	if !pseg.Ok() {
		t.Fatalf("no pma at %#x", addr)
	}
	return pseg.fileRange().Start + uint64(addr-pseg.Start())
}

// pageVersion returns the identity and version of the page memMgr maps at
// addr.
func pageVersion(t testing.TB, memMgr *MemoryManager, addr hostarch.Addr) (pgalloc.LogicalPageID, pgalloc.PageVersionID) {
	t.Helper()
	id, version, ok := memMgr.mf.LogicalPageVersionAt(fileOffsetAt(t, memMgr, addr))
	if !ok {
		t.Fatalf("no page identity at %#x", addr)
	}
	return id, version
}

// checkHugePageContents checks that page n of the 2 MiB that memMgr maps at
// base holds n.
func checkHugePageContents(ctx context.Context, t testing.TB, memMgr *MemoryManager, base hostarch.Addr) {
	t.Helper()
	for n := 0; n < hugePagePages; n++ {
		buf := make([]byte, 2)
		if _, err := memMgr.CopyIn(ctx, base+hostarch.Addr(n)*hostarch.PageSize, buf, usermem.IOOpts{}); err != nil || buf[0] != byte(n) || buf[1] != byte(n>>8) {
			t.Fatalf("page %d holds %v (err %v), want %v", n, buf, err, []byte{byte(n), byte(n >> 8)})
		}
	}
}

// A write to a 2 MiB page that a fork shares copies it whole into a new 2 MiB
// page, which keeps its identity and takes one new version; the original
// stays one page. The page it then holds alone, its other holder takes over
// whole, writing it in place under one new version.
//
// +checklocksignore: the test inspects MemoryManagers that nothing else uses.
func TestLiveForkCopiesA2MiBPageWhole(t *testing.T) {
	ctx, parent, child, base := hugePageFork(t)
	block := hostarch.AddrRange{Start: base, End: base + hostarch.HugePageSize}
	parentOffset := fileOffsetAt(t, parent, base)
	parentID, parentVersion := pageVersion(t, parent, base)

	target := base + 7*hostarch.PageSize
	if err := child.HandleUserFault(ctx, target, hostarch.Write, 0); err != nil {
		t.Fatalf("child write fault: %v", err)
	}
	pseg := child.pmas.FindSegment(target)
	if pseg.Range() != block || !pseg.ValuePtr().huge || !hostarch.IsHugePageAligned(pseg.fileRange().Start) {
		t.Fatalf("the child's copy is pma %v (huge %t) at %#x, want one huge pma %v at an aligned offset", pseg.Range(), pseg.ValuePtr().huge, pseg.fileRange().Start, block)
	}
	if hp, ok := child.mf.HugePageAt(pseg.fileRange().Start); !ok || hp != pseg.fileRange() {
		t.Fatalf("the child's copy %v is not one 2 MiB page (%v, %t)", pseg.fileRange(), hp, ok)
	}
	for _, n := range []hostarch.Addr{0, 7, hugePagePages - 1} {
		addr := base + n*hostarch.PageSize
		id, version := pageVersion(t, child, addr)
		wantID, _ := pageVersion(t, parent, addr)
		if id != wantID || sharesPage(t, child, parent, addr) {
			t.Fatalf("the child's page %d is %+v at %+v; want the parent's identity %+v at a new version", n, id, version, wantID)
		}
	}
	checkHugePageContents(ctx, t, child, base)
	if _, ok := parent.mf.HugePageAt(parentOffset); !ok {
		t.Fatal("the parent's page stopped being one 2 MiB page")
	}
	if id, version := pageVersion(t, parent, base); id != parentID || version != parentVersion {
		t.Fatal("the child's copy changed the parent's page")
	}

	// The parent now holds its page alone.
	if err := parent.HandleUserFault(ctx, base+3*hostarch.PageSize, hostarch.Write, 0); err != nil {
		t.Fatalf("parent write fault: %v", err)
	}
	if got := fileOffsetAt(t, parent, base); got != parentOffset {
		t.Fatalf("the parent copied a 2 MiB page it held alone, to %#x from %#x", got, parentOffset)
	}
	if pseg := parent.pmas.FindSegment(base); pseg.ValuePtr().needCOW || !pseg.Range().IsSupersetOf(block) {
		t.Fatalf("the parent's page is in pma %v (needCOW %t), want an owned pma covering %v", pseg.Range(), pseg.ValuePtr().needCOW, block)
	}
	if _, ok := parent.mf.HugePageAt(parentOffset); !ok {
		t.Fatal("taking over a whole 2 MiB page split it")
	}
	if id, version := pageVersion(t, parent, base); id != parentID || version == parentVersion {
		t.Fatalf("the parent's owned page is %+v at %+v, want %+v at a new version", id, version, parentID)
	}
	checkHugePageContents(ctx, t, parent, base)
}

// noRoomAddressSpace refuses mappings, as a host that has no room for another
// (vm.max_map_count) does, until it unmaps some.
type noRoomAddressSpace struct {
	platform.AddressSpace
	full    bool
	refused int
}

// MapFile implements platform.AddressSpace.MapFile.
func (as *noRoomAddressSpace) MapFile(addr hostarch.Addr, f memmap.File, fr memmap.FileRange, at hostarch.AccessType, precommit bool) error {
	if as.full {
		as.refused++
		return fmt.Errorf("stub syscall failed with %w", unix.ENOMEM)
	}
	return as.AddressSpace.MapFile(addr, f, fr, at, precommit)
}

// Unmap implements platform.AddressSpace.Unmap.
func (as *noRoomAddressSpace) Unmap(addr hostarch.Addr, length uint64) {
	as.full = false
	as.AddressSpace.Unmap(addr, length)
}

// mapRecordingAddressSpace records the mappings and unmappings it is asked
// for, and knows which pages it maps (platform.MappedRange), as systrap does.
type mapRecordingAddressSpace struct {
	platform.AddressSpace
	maps   []recordedMapping
	unmaps []hostarch.AddrRange
	mapped map[hostarch.Addr]bool
}

// recordedMapping is a mapping that a mapRecordingAddressSpace was asked for.
type recordedMapping struct {
	ar        hostarch.AddrRange
	at        hostarch.AccessType
	precommit bool
}

// MapFile implements platform.AddressSpace.MapFile.
func (as *mapRecordingAddressSpace) MapFile(addr hostarch.Addr, f memmap.File, fr memmap.FileRange, at hostarch.AccessType, precommit bool) error {
	ar := hostarch.AddrRange{Start: addr, End: addr + hostarch.Addr(fr.Length())}
	as.maps = append(as.maps, recordedMapping{ar: ar, at: at, precommit: precommit})
	for page := ar.Start; page < ar.End; page += hostarch.PageSize {
		as.mapped[page] = true
	}
	return as.AddressSpace.MapFile(addr, f, fr, at, precommit)
}

// Unmap implements platform.AddressSpace.Unmap.
func (as *mapRecordingAddressSpace) Unmap(addr hostarch.Addr, length uint64) {
	ar := hostarch.AddrRange{Start: addr, End: addr + hostarch.Addr(length)}
	as.unmaps = append(as.unmaps, ar)
	for page := range as.mapped {
		if ar.Contains(page) {
			delete(as.mapped, page)
		}
	}
	as.AddressSpace.Unmap(addr, length)
}

// MappedRange implements platform.MappedRange.MappedRange.
func (as *mapRecordingAddressSpace) MappedRange(ar hostarch.AddrRange) hostarch.AddrRange {
	var mapped hostarch.AddrRange
	for page := range as.mapped {
		pageAR := hostarch.AddrRange{Start: page, End: page + hostarch.PageSize}.Intersect(ar)
		switch {
		case pageAR.Length() == 0:
		case mapped.Length() == 0:
			mapped = pageAR
		default:
			mapped = hostarch.AddrRange{Start: min(mapped.Start, pageAR.Start), End: max(mapped.End, pageAR.End)}
		}
	}
	return mapped
}

// checkMapped fails t unless as was asked to map the page at addr with
// access at, and never to unmap it.
func (as *mapRecordingAddressSpace) checkMapped(t *testing.T, what string, addr hostarch.Addr, at hostarch.AccessType) {
	t.Helper()
	page := hostarch.AddrRange{Start: addr, End: addr + hostarch.PageSize}
	for _, ar := range as.unmaps {
		if ar.Overlaps(page) {
			t.Errorf("%s: the page at %#x was unmapped (%v)", what, addr, ar)
		}
	}
	for _, m := range as.maps {
		if m.ar.IsSupersetOf(page) {
			if m.at != at {
				t.Errorf("%s: the page at %#x was mapped %v, want %v", what, addr, m.at, at)
			}
			return
		}
	}
	t.Errorf("%s: the page at %#x was not mapped; mappings %v", what, addr, as.maps)
}

// checkUntouched fails t if as was asked to map or unmap the page at addr.
func (as *mapRecordingAddressSpace) checkUntouched(t *testing.T, what string, addr hostarch.Addr) {
	t.Helper()
	page := hostarch.AddrRange{Start: addr, End: addr + hostarch.PageSize}
	for _, ar := range as.unmaps {
		if ar.Overlaps(page) {
			t.Errorf("%s: the page at %#x was unmapped (%v)", what, addr, ar)
		}
	}
	for _, m := range as.maps {
		if m.ar.Overlaps(page) {
			t.Errorf("%s: the page at %#x was mapped (%v)", what, addr, m.ar)
		}
	}
}

// A write by the Sentry that copies a page on write, as a read(2) into a
// buffer that a fork shares does, maps the copy into an address space that
// maps the page it copied at once, as a write fault does, rather than
// unmapping that page: the application's next access to it does not fault,
// and one call to the platform replaces two. A write to code that the
// application cannot write, as systrap's syscall patching makes, maps the
// copy without write permission. A copy of a page that the address space
// does not map needs no call at all, a read maps nothing, and a page nobody
// wrote stays shared.
func TestSentryWriteMapsWhatItCopies(t *testing.T) {
	ctx := contexttest.Context(t)
	parent := testMemoryManager(ctx, t)
	defer parent.DecUsers(ctx)
	const pages = 4
	data := populatedPrivateMapping(ctx, t, parent, pages*hostarch.PageSize)
	code, err := parent.MMap(ctx, memmap.MMapOpts{
		Length:   hostarch.PageSize,
		Private:  true,
		Perms:    hostarch.ReadExecute,
		MaxPerms: hostarch.AnyAccess,
	})
	if err != nil {
		t.Fatalf("MMap: %v", err)
	}
	if _, err := parent.CopyOut(ctx, code, []byte{0x90}, usermem.IOOpts{IgnorePermissions: true}); err != nil {
		t.Fatalf("writing the code: %v", err)
	}
	child, err := parent.Fork(ctx)
	if err != nil {
		t.Fatalf("Fork: %v", err)
	}
	defer child.DecUsers(ctx)
	// The child has touched its code and pages 0 to 2 of data, which the
	// address space maps, and not page 3.
	as := &mapRecordingAddressSpace{AddressSpace: child.as, mapped: map[hostarch.Addr]bool{code: true}}
	for i := 0; i < 3; i++ {
		as.mapped[data+hostarch.Addr(i)*hostarch.PageSize] = true
	}
	child.as = as
	defer func() { child.as = as.AddressSpace }()

	if _, err := child.CopyIn(ctx, data, make([]byte, 8), usermem.IOOpts{}); err != nil {
		t.Fatalf("CopyIn: %v", err)
	}
	if len(as.maps) != 0 {
		t.Errorf("a read mapped %v", as.maps)
	}

	page := data + hostarch.PageSize
	if _, err := child.CopyOut(ctx, page+16, []byte{2}, usermem.IOOpts{}); err != nil {
		t.Fatalf("CopyOut: %v", err)
	}
	as.checkMapped(t, "a write to a shared page", page, hostarch.ReadWrite)

	if _, err := child.CopyOut(ctx, code+1, []byte{0xcc}, usermem.IOOpts{IgnorePermissions: true}); err != nil {
		t.Fatalf("writing the child's code: %v", err)
	}
	as.checkMapped(t, "a write to code", code, hostarch.ReadExecute)

	ars := hostarch.AddrRangeSeqFromSlice([]hostarch.AddrRange{
		{Start: data + 2*hostarch.PageSize, End: data + 2*hostarch.PageSize + 8},
		{Start: data + 3*hostarch.PageSize, End: data + 3*hostarch.PageSize + 8},
	})
	if _, err := child.CopyOutFrom(ctx, ars, safemem.FromIOReader{Reader: bytes.NewReader(make([]byte, 16))}, usermem.IOOpts{}); err != nil {
		t.Fatalf("CopyOutFrom: %v", err)
	}
	as.checkMapped(t, "a vectored write", data+2*hostarch.PageSize, hostarch.ReadWrite)
	as.checkUntouched(t, "a vectored write to a page the address space does not map", data+3*hostarch.PageSize)
	if sharesPage(t, parent, child, data+3*hostarch.PageSize) {
		t.Error("a vectored write to a page the address space does not map did not copy it")
	}

	if !sharesPage(t, parent, child, data) {
		t.Error("a page that nobody wrote is not shared")
	}
	as.checkUntouched(t, "a page that nobody wrote", data)
	got := make([]byte, 17)
	if _, err := child.CopyIn(ctx, page, got, usermem.IOOpts{}); err != nil {
		t.Fatalf("CopyIn: %v", err)
	}
	if got[0] != 1 || got[16] != 2 {
		t.Errorf("the child's copy holds %d at its start and %d where it wrote, want 1 and 2", got[0], got[16])
	}
	want := make([]byte, 2)
	if _, err := parent.CopyIn(ctx, code, want, usermem.IOOpts{}); err != nil {
		t.Fatalf("CopyIn: %v", err)
	}
	if want[0] != 0x90 || want[1] != 0 {
		t.Errorf("the child's write to its code changed the parent's: %x", want)
	}
}

// A fault on a host that has no room for another mapping, as small, scattered
// pmas leave a host whose vm.max_map_count is low, unmaps the address space,
// which faults then map again, rather than failing.
func TestFaultMapsWhenTheHostRunsOutOfMappings(t *testing.T) {
	ctx := contexttest.Context(t)
	memMgr := testMemoryManager(ctx, t)
	defer memMgr.DecUsers(ctx)
	addr := populatedPrivateMapping(ctx, t, memMgr, hostarch.PageSize)
	as := &noRoomAddressSpace{AddressSpace: memMgr.as, full: true}
	memMgr.as = as
	defer func() { memMgr.as = as.AddressSpace }()
	if err := memMgr.HandleUserFault(ctx, addr, hostarch.Read, 0); err != nil {
		t.Fatalf("a fault with no room for a mapping failed: %v", err)
	}
	if as.refused != 1 || as.full {
		t.Fatalf("the host refused %d mappings and has room %t; want one refusal, then room", as.refused, !as.full)
	}
}

// A family's memory limiter stops its tasks before they run application code,
// which a population does not reach before it has committed what it
// populates: mmap(MAP_POPULATE), MAP_LOCKED, mlock and mlockall populate no
// more than the MemoryFile's commit limit leaves room for, and the rest faults
// in as it is touched. One mmap(MAP_POPULATE) of more took a family past its
// cgroup's limit, and the host killed the Sentry.
func TestPopulationStopsAtTheCommitLimit(t *testing.T) {
	const length = 64 << 20
	for _, test := range []struct {
		name string
		// prepare, if not nil, maps what populate populates, before the
		// commit limit is set, and returns its address.
		prepare  func(ctx context.Context, memMgr *MemoryManager) (hostarch.Addr, error)
		populate func(ctx context.Context, memMgr *MemoryManager, prepared hostarch.Addr) (hostarch.Addr, error)
	}{
		{name: "MAP_POPULATE", populate: func(ctx context.Context, memMgr *MemoryManager, _ hostarch.Addr) (hostarch.Addr, error) {
			return memMgr.MMap(ctx, memmap.MMapOpts{Length: length, Private: true, Perms: hostarch.ReadWrite, MaxPerms: hostarch.AnyAccess, PlatformEffect: memmap.PlatformEffectCommit})
		}},
		{name: "MAP_LOCKED", populate: func(ctx context.Context, memMgr *MemoryManager, _ hostarch.Addr) (hostarch.Addr, error) {
			return memMgr.MMap(ctx, memmap.MMapOpts{Length: length, Private: true, Perms: hostarch.ReadWrite, MaxPerms: hostarch.AnyAccess, MLockMode: memmap.MLockEager})
		}},
		{name: "mlock", populate: func(ctx context.Context, memMgr *MemoryManager, _ hostarch.Addr) (hostarch.Addr, error) {
			addr, err := memMgr.MMap(ctx, memmap.MMapOpts{Length: length, Private: true, Perms: hostarch.ReadWrite, MaxPerms: hostarch.AnyAccess})
			if err != nil {
				return 0, err
			}
			return addr, memMgr.MLock(ctx, addr, length, memmap.MLockEager)
		}},
		{name: "mlockall", populate: func(ctx context.Context, memMgr *MemoryManager, _ hostarch.Addr) (hostarch.Addr, error) {
			addr, err := memMgr.MMap(ctx, memmap.MMapOpts{Length: length, Private: true, Perms: hostarch.ReadWrite, MaxPerms: hostarch.AnyAccess})
			if err != nil {
				return 0, err
			}
			return addr, memMgr.MLockAll(ctx, MLockAllOpts{Current: true, Mode: memmap.MLockEager})
		}},
		{name: "mremap of a locked mapping", prepare: func(ctx context.Context, memMgr *MemoryManager) (hostarch.Addr, error) {
			return memMgr.MMap(ctx, memmap.MMapOpts{Length: hostarch.PageSize, Private: true, Perms: hostarch.ReadWrite, MaxPerms: hostarch.AnyAccess, MLockMode: memmap.MLockEager})
		}, populate: func(ctx context.Context, memMgr *MemoryManager, prepared hostarch.Addr) (hostarch.Addr, error) {
			return memMgr.MRemap(ctx, prepared, hostarch.PageSize, length, MRemapOpts{Move: MRemapMayMove})
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := contexttest.Context(t)
			memMgr := testMemoryManager(ctx, t)
			defer memMgr.DecUsers(ctx)
			var prepared hostarch.Addr
			if test.prepare != nil {
				var err error
				if prepared, err = test.prepare(ctx, memMgr); err != nil {
					t.Fatalf("preparing: %v", err)
				}
			}
			const room = 16 * hostarch.PageSize
			before := memMgr.mf.AccountedBytes()
			memMgr.mf.SetCommitLimit(before + room)
			// The platform leaves what it maps to the application to commit,
			// as it does a mapping of more than 1 GiB.
			as := lazyAddressSpace{memMgr.as}
			memMgr.as = as
			addr, err := test.populate(ctx, memMgr, prepared)
			memMgr.as = as.AddressSpace
			if err != nil {
				t.Fatalf("populating: %v", err)
			}
			accounted := memMgr.mf.AccountedBytes()
			if committed := accounted - before; committed > room+hostarch.HugePageSize {
				t.Errorf("populating committed %d KiB with room for %d KiB", committed>>10, room>>10)
			} else if committed == 0 {
				t.Errorf("populating allocated nothing")
			}
			// The population gave back the room it reserved.
			memMgr.mf.SetCommitLimit(accounted + room)
			if left, _ := memMgr.mf.CommitHeadroom(); left != room {
				t.Errorf("after populating, %d KiB of room left of %d KiB", left>>10, room>>10)
			}
			// What it allocated counts as populated until the host holds it,
			// which a limit shared with other processes counts, as it does
			// not count what the family has allocated otherwise without
			// committing it.
			if populated, _ := memMgr.mf.PopulatedUncommitted(); populated != accounted-before {
				t.Errorf("after populating, PopulatedUncommitted() = %d KiB with %d KiB allocated", populated>>10, (accounted-before)>>10)
			}
			memMgr.mf.SetCommitLimit(0)
			if _, err := memMgr.CopyOut(ctx, addr+length-hostarch.PageSize, []byte{1}, usermem.IOOpts{}); err != nil {
				t.Fatalf("faulting in the last page: %v", err)
			}
		})
	}
}

// A fault allocates none of the pages that would take its family past the
// commit limit, and fails with pgalloc.ErrOverCommitLimit, for its task to
// wait for the family to be within its limit and fault again (see
// kernel.runApp): neither fresh pages nor a copy of a page that a fork shares,
// nor a 2 MiB page's copy, which it makes whole or not at all. Tasks that a
// kill let run again faulted together, each copying 2 MiB, and the host
// killed the Sentry. The Sentry's own writes are not refused; reserveIOLocked
// bounds them.
//
// +checklocksignore: the test inspects MemoryManagers that nothing else uses.
func TestFaultStopsAtTheCommitLimit(t *testing.T) {
	// fault faults at addr with room under the commit limit, wanting err.
	fault := func(t *testing.T, ctx context.Context, memMgr *MemoryManager, addr hostarch.Addr, room uint64, want error) {
		t.Helper()
		before := memMgr.mf.AccountedBytes()
		memMgr.mf.SetCommitLimitFrom(before, room)
		defer memMgr.mf.SetCommitLimit(0)
		err := memMgr.HandleUserFault(ctx, addr, hostarch.Write, 0)
		if err != want {
			t.Fatalf("a write fault at %#x with %d KiB of room: %v, want %v", addr, room>>10, err, want)
		}
		if err != nil {
			if accounted := memMgr.mf.AccountedBytes(); accounted != before {
				t.Errorf("a refused fault allocated %d KiB", (accounted-before)>>10)
			}
		}
	}

	t.Run("fresh pages", func(t *testing.T) {
		ctx := contexttest.Context(t)
		memMgr := testMemoryManager(ctx, t)
		defer memMgr.DecUsers(ctx)
		// More than 2 MiB, which MMap would populate.
		addr, err := memMgr.MMap(ctx, memmap.MMapOpts{Length: 2 * hostarch.HugePageSize, Private: true, Perms: hostarch.ReadWrite, MaxPerms: hostarch.AnyAccess})
		if err != nil {
			t.Fatalf("MMap: %v", err)
		}
		fault(t, ctx, memMgr, addr, 0, pgalloc.ErrOverCommitLimit)
		if memMgr.pmas.FindSegment(addr).Ok() {
			t.Error("a refused fault left a pma")
		}
		fault(t, ctx, memMgr, addr, hostarch.HugePageSize, nil)
	})

	t.Run("a page that a fork shares", func(t *testing.T) {
		ctx := contexttest.Context(t)
		parent := testMemoryManager(ctx, t)
		defer parent.DecUsers(ctx)
		addr := populatedPrivateMapping(ctx, t, parent, 4*hostarch.PageSize)
		child, err := cloneMemoryManagerMetadata(ctx, parent)
		if err != nil {
			t.Fatalf("cloneMemoryManagerMetadata: %v", err)
		}
		defer child.DecUsers(ctx)
		fault(t, ctx, child, addr, 0, pgalloc.ErrOverCommitLimit)
		if !sharesPage(t, child, parent, addr) {
			t.Error("a refused fault copied the page")
		}
		// The Sentry's write copies the page that it writes.
		child.mf.SetCommitLimitFrom(child.mf.AccountedBytes(), 0)
		_, err = child.CopyOut(ctx, addr+hostarch.PageSize, []byte{2}, usermem.IOOpts{})
		child.mf.SetCommitLimit(0)
		if err != nil {
			t.Fatalf("CopyOut with no room: %v", err)
		}
		fault(t, ctx, child, addr, hostarch.PageSize, nil)
		if sharesPage(t, child, parent, addr) {
			t.Error("the page written still shares the parent's version")
		}
	})

	t.Run("a 2 MiB page that a fork shares", func(t *testing.T) {
		ctx, parent, child, base := hugePageFork(t)
		block := hostarch.AddrRange{Start: base, End: base + hostarch.HugePageSize}
		target := base + 7*hostarch.PageSize
		fault(t, ctx, child, target, hostarch.HugePageSize-hostarch.PageSize, pgalloc.ErrOverCommitLimit)
		for _, addr := range []hostarch.Addr{base, target, block.End - hostarch.PageSize} {
			if !sharesPage(t, child, parent, addr) {
				t.Errorf("a refused fault copied the page at %#x", addr)
			}
		}
		fault(t, ctx, child, target, hostarch.HugePageSize, nil)
		if pseg := child.pmas.FindSegment(target); pseg.Range() != block || !pseg.ValuePtr().huge {
			t.Errorf("the child's copy is pma %v (huge %t), want one huge pma %v", pseg.Range(), pseg.ValuePtr().huge, block)
		}
		checkHugePageContents(ctx, t, child, base)
	})
}

// lazyAddressSpace maps what it is asked to without committing it.
type lazyAddressSpace struct {
	platform.AddressSpace
}

// MapFile implements platform.AddressSpace.MapFile.
func (as lazyAddressSpace) MapFile(addr hostarch.Addr, f memmap.File, fr memmap.FileRange, at hostarch.AccessType, precommit bool) error {
	return as.AddressSpace.MapFile(addr, f, fr, at, false /* precommit */)
}

// Populations of several processes at once share what the commit limit
// leaves room for, with what others about to allocate have reserved: each
// took all of it, and the 64 processes of stress-ng's mmapfork, each
// populating a mapping of nearly 1 GiB, took a family past its cgroup's
// limit of 6 GiB within a second, the host killing the Sentry.
func TestPopulationsShareTheCommitLimit(t *testing.T) {
	const (
		processes = 8
		length    = 64 << 20
		room      = 16 << 20
	)
	ctx := contexttest.Context(t)
	var memMgrs []*MemoryManager
	for range processes {
		memMgr := testMemoryManager(ctx, t)
		defer memMgr.DecUsers(ctx)
		memMgrs = append(memMgrs, memMgr)
	}
	mf := memMgrs[0].mf
	before := mf.AccountedBytes()
	mf.SetCommitLimit(before + room)
	defer mf.SetCommitLimit(0)
	// Another population, about to allocate, holds half of the room.
	held, _ := mf.ReserveCommit(room / 2)
	// A population takes what it may populate out of the room until it
	// gives it back.
	ar := hostarch.AddrRange{Start: 1 << 30, End: 1<<30 + length}
	populate, p := memMgrs[0].populatable(ar)
	if populate.Length() != room/2 || p.r.Bytes() != room/2 {
		t.Errorf("populatable(%d MiB) = %d MiB, %d MiB reserved, want %d MiB, all reserved", length>>20, populate.Length()>>20, p.r.Bytes()>>20, room>>21)
	} else if left, _ := mf.CommitHeadroom(); left != 0 {
		t.Errorf("CommitHeadroom() = %d KiB with all of the room reserved", left>>10)
	}
	p.Release()
	start := make(chan struct{})
	var wg sync.WaitGroup
	for _, memMgr := range memMgrs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if _, err := memMgr.MMap(ctx, memmap.MMapOpts{Length: length, Private: true, Perms: hostarch.ReadWrite, MaxPerms: hostarch.AnyAccess, PlatformEffect: memmap.PlatformEffectCommit}); err != nil {
				t.Errorf("populating: %v", err)
			}
		}()
	}
	close(start)
	wg.Wait()
	accounted := mf.AccountedBytes()
	if committed := accounted - before; committed > room/2+processes*hostarch.HugePageSize {
		t.Errorf("%d populations at once committed %d MiB with room for %d MiB", processes, committed>>20, room>>21)
	}
	held.Release()
	if left, _ := mf.CommitHeadroom(); left != before+room-min(accounted, before+room) {
		t.Errorf("after populating, %d KiB of room left with %d KiB committed of %d KiB", left>>10, (accounted-before)>>10, room>>10)
	}
}

// A remote fork's target installs a 2 MiB page whole, in an aligned 2 MiB
// page that it maps with one huge pma and reads in one piece of the stream,
// and a write to it there copies it whole.
//
// +checklocksignore: the test inspects MemoryManagers that nothing else uses.
func TestRelocatedDistributedForkKeeps2MiBPages(t *testing.T) {
	ctx, parent, base := hugePageParent(t)
	block := hostarch.AddrRange{Start: base, End: base + hostarch.HugePageSize}
	parent.PrepareDistributedForkCOW()
	capture := pgalloc.NewMemoryRangeCapture()
	if err := parent.CaptureMemoryFileRanges(capture); err != nil {
		t.Fatalf("CaptureMemoryFileRanges: %v", err)
	}
	layout, err := capture.HugePageSnapshotLayout()
	if err != nil {
		t.Fatal(err)
	}
	if layout, err = layout.ChunkOrdered(); err != nil {
		t.Fatal(err)
	}
	bound := false
	for _, binding := range layout.Bindings {
		bound = bound || (binding.Huge && binding.OldOffset == fileOffsetAt(t, parent, base))
	}
	if !bound {
		t.Fatal("the capture does not bind the 2 MiB page whole")
	}
	parent.mf.MarkSavable()
	var metadata bytes.Buffer
	if _, err := state.Save(ctx, &metadata, parent); err != nil {
		t.Fatalf("state.Save: %v", err)
	}
	snapshot, err := pgalloc.NewRemoteSnapshot(layout.Regions)
	if err != nil {
		t.Fatal(err)
	}
	defer snapshot.Close()

	targetMF := newRemoteCloneMemoryFileWithOpts(t, pgalloc.MemoryFileOpts{
		DelayedEviction:         pgalloc.DelayedEvictionDisabled,
		DisableIMAWorkAround:    true,
		DisableMemoryAccounting: true,
		ExpectHugepages:         true,
	})
	defer targetMF.Destroy()
	installation, relocation, loads, err := targetMF.InstallRemoteBindings(layout.Bindings, usage.Anonymous, 0)
	if err != nil {
		t.Fatal(err)
	}
	reader := pgalloc.NewLoopbackRemoteReader(snapshot, hostarch.HugePageSize, hugePagePages, 4)
	pages, err := pgalloc.StartAsyncPagesFileLoadWithOpts(reader, nil, nil, pgalloc.AsyncPagesFileLoadOpts{DemandOnly: true, LogicalChunkDemand: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		pages.Cancel()
		_ = pages.Wait()
	}()
	if err := targetMF.AttachSparseChunkPageLoad(pages, loads, nil, nil); err != nil {
		t.Fatal(err)
	}
	pages.MemoryFilesDone()
	references := pgalloc.NewSparseReferenceTransaction()
	loadCtx := context.WithValues(ctx, map[any]any{
		pgalloc.CtxMemoryFile:        targetMF,
		pgalloc.CtxLiveForkClone:     true,
		pgalloc.CtxSparseRelocation:  relocation,
		pgalloc.CtxSparseRestoreRefs: references,
	})
	child := &MemoryManager{}
	if _, err := state.Load(loadCtx, bytes.NewReader(metadata.Bytes()), child); err != nil {
		t.Fatalf("state.Load: %v", err)
	}
	if err := references.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := installation.Commit(); err != nil {
		t.Fatal(err)
	}
	defer child.DecUsers(ctx)

	pseg := child.pmas.FindSegment(base)
	if !pseg.Ok() || !pseg.Range().IsSupersetOf(block) || !pseg.ValuePtr().huge || !targetMF.IsHugePages(pseg.fileRangeOf(block)) {
		t.Fatalf("the target maps the 2 MiB page with pma %v (huge %t) of %v, want one huge pma of a 2 MiB page", pseg.Range(), pseg.ValuePtr().huge, pseg.fileRangeOf(block))
	}
	checkHugePageContents(ctx, t, child, base)
	if err := child.HandleUserFault(ctx, base+7*hostarch.PageSize, hostarch.Write, 0); err != nil {
		t.Fatalf("write fault: %v", err)
	}
	if pseg := child.pmas.FindSegment(base); pseg.Range() != block || pseg.ValuePtr().needCOW || !targetMF.IsHugePages(pseg.fileRange()) {
		t.Fatalf("after a write, the target maps the page with pma %v (needCOW %t) of %v, want a whole 2 MiB page", pseg.Range(), pseg.ValuePtr().needCOW, pseg.fileRange())
	}
	checkHugePageContents(ctx, t, child, base)
}

// A 2 MiB page that mprotect has split between pmas is still one page: a
// write to either part copies it whole, and the copy keeps each part's
// permissions.
//
// +checklocksignore: the test inspects MemoryManagers that nothing else uses.
func TestLiveForkCopiesA2MiBPageMappedInPiecesWhole(t *testing.T) {
	ctx, parent, child, base := hugePageFork(t)
	half := base + hostarch.HugePageSize/2
	if err := child.MProtect(half, hostarch.HugePageSize/2, hostarch.Read, false); err != nil {
		t.Fatalf("MProtect: %v", err)
	}
	if err := child.HandleUserFault(ctx, base, hostarch.Write, 0); err != nil {
		t.Fatalf("child write fault: %v", err)
	}
	first, second := child.pmas.FindSegment(base), child.pmas.FindSegment(half)
	if first.Range() != (hostarch.AddrRange{Start: base, End: half}) || second.Range() != (hostarch.AddrRange{Start: half, End: base + hostarch.HugePageSize}) {
		t.Fatalf("the child maps its copy with pmas %v and %v, want one for each half", first.Range(), second.Range())
	}
	if first.ValuePtr().needCOW || second.ValuePtr().needCOW || second.fileRange().Start != first.fileRange().End {
		t.Fatalf("the halves map %v and %v (needCOW %t, %t), want one copy", first.fileRange(), second.fileRange(), first.ValuePtr().needCOW, second.ValuePtr().needCOW)
	}
	if !first.ValuePtr().effectivePerms.Write || second.ValuePtr().effectivePerms.Write || second.ValuePtr().maxPerms.Write != first.ValuePtr().maxPerms.Write {
		t.Fatalf("the halves have permissions %v and %v, want the vmas' %v and %v", first.ValuePtr().effectivePerms, second.ValuePtr().effectivePerms, hostarch.ReadWrite, hostarch.Read)
	}
	if hp, ok := child.mf.HugePageAt(first.fileRange().Start); !ok || hp.Start != first.fileRange().Start {
		t.Fatal("the child's copy is not one 2 MiB page")
	}
	if sharesPage(t, child, parent, half) {
		t.Fatal("the read-only half still shares the parent's version")
	}
	checkHugePageContents(ctx, t, child, base)
	checkHugePageContents(ctx, t, parent, base)
}

// A write to a 2 MiB page that the address space maps only in part copies
// only the page written, as Linux copies a base page of a huge page that a
// process maps in part; the original stays one page for those that hold all
// of it, and splits once part of it is freed.
//
// +checklocksignore: the test inspects MemoryManagers that nothing else uses.
func TestLiveForkCopiesBasePagesOfA2MiBPageMappedInPart(t *testing.T) {
	ctx, parent, child, base := hugePageFork(t)
	parentOffset := fileOffsetAt(t, parent, base)
	half := base + hostarch.HugePageSize/2
	if err := child.MUnmap(ctx, half, hostarch.HugePageSize/2); err != nil {
		t.Fatalf("MUnmap: %v", err)
	}
	if _, ok := parent.mf.HugePageAt(parentOffset); !ok {
		t.Fatal("a 2 MiB page that the parent still holds whole split")
	}
	if err := child.HandleUserFault(ctx, base, hostarch.Write, 0); err != nil {
		t.Fatalf("child write fault: %v", err)
	}
	if got := child.pmas.FindSegment(base).Range().Length(); got != hostarch.PageSize {
		t.Fatalf("a write to a 2 MiB page mapped in part copied %d bytes, want one page", got)
	}
	if !sharesPage(t, child, parent, base+hostarch.PageSize) {
		t.Fatal("the page next to the written one was copied")
	}
	if _, ok := parent.mf.HugePageAt(parentOffset); !ok {
		t.Fatal("copying a base page of a 2 MiB page split it")
	}
	// The parent unmaps the page that only it holds now: the 2 MiB page is
	// freed in part.
	if err := parent.MUnmap(ctx, base, hostarch.PageSize); err != nil {
		t.Fatalf("MUnmap: %v", err)
	}
	if _, ok := parent.mf.HugePageAt(parentOffset + hostarch.PageSize); ok {
		t.Fatal("a 2 MiB page freed in part is still one page")
	}
	if !sharesPage(t, child, parent, base+hostarch.PageSize) {
		t.Fatal("splitting a 2 MiB page changed the versions of its pages")
	}
}

// A sequential run copies ahead across the pmas that earlier page-sized copies
// split memory into, rather than faulting once per piece, and copies them into
// one allocation, rather than one per piece.
//
// Scattered writes in one fork generation leave a pma per copied page, and
// the next fork shares all of them again. Copying ahead only within the pma
// that faulted made a sweep over such memory take six times as long as it had
// with huge-page copies, and copying each piece separately still took half as
// long again.
//
// +checklocksignore: the test inspects MemoryManagers that nothing else uses.
func TestLiveForkCopyOnWriteRunCrossesSplitPMAs(t *testing.T) {
	ctx := contexttest.Context(t)
	parent := testMemoryManager(ctx, t)
	defer parent.DecUsers(ctx)
	addr := populatedPrivateMapping(ctx, t, parent, 2*hostarch.HugePageSize)
	base := addr.HugeRoundDown() + hostarch.HugePageSize
	page := func(n int) hostarch.Addr { return base + hostarch.Addr(n)*hostarch.PageSize }

	// One fork generation writes every fourth page, splitting the pmas.
	earlier, err := cloneMemoryManagerMetadata(ctx, parent)
	if err != nil {
		t.Fatalf("cloneMemoryManagerMetadata: %v", err)
	}
	for n := 2; n < 64; n += 4 {
		if err := parent.HandleUserFault(ctx, page(n), hostarch.Write, 0); err != nil {
			t.Fatalf("write fault on page %d: %v", n, err)
		}
	}
	earlier.DecUsers(ctx)
	if got := parent.pmas.FindSegment(page(2)).Range().Length(); got != hostarch.PageSize {
		t.Fatalf("setup: the page written after the first fork is in a %d-byte pma, want its own", got)
	}

	child, err := cloneMemoryManagerMetadata(ctx, parent)
	if err != nil {
		t.Fatalf("cloneMemoryManagerMetadata: %v", err)
	}
	defer child.DecUsers(ctx)
	// A run of faults at 0, 1, 3 and 7 asks for 1, 2, 4 and 8 pages; the last
	// spans pmas split at pages 10, 11, 14 and 15.
	for _, n := range []int{0, 1, 3, 7} {
		if err := child.HandleUserFault(ctx, page(n), hostarch.Write, 0); err != nil {
			t.Fatalf("write fault on page %d: %v", n, err)
		}
	}
	for n := 0; n < 15; n++ {
		if sharesPage(t, child, parent, page(n)) {
			t.Fatalf("page %d, inside the run, was not copied", n)
		}
	}
	if !sharesPage(t, child, parent, page(15)) {
		t.Fatal("the run copied past what it asked for")
	}
	// And into one allocation, which leaves the pieces joined again.
	run := hostarch.AddrRange{Start: page(7), End: page(15)}
	if got := child.pmas.FindSegment(page(7)).Range(); !got.IsSupersetOf(run) {
		t.Fatalf("the copy of %v is in a pma covering only %v", run, got)
	}
}

func TestLiveForkPrivateAnonymousMemoryApplicationWriteFault(t *testing.T) {
	ctx := contexttest.Context(t)
	parent := testMemoryManager(ctx, t)
	defer parent.DecUsers(ctx)

	addr, err := parent.MMap(ctx, memmap.MMapOpts{
		Length:   2 * hostarch.PageSize,
		Private:  true,
		Perms:    hostarch.ReadWrite,
		MaxPerms: hostarch.AnyAccess,
	})
	if err != nil {
		t.Fatalf("MMap: %v", err)
	}
	if _, err := parent.CopyOut(ctx, addr, []byte{1}, usermem.IOOpts{}); err != nil {
		t.Fatalf("faulting first parent page: %v", err)
	}
	second := addr + hostarch.PageSize
	if _, err := parent.CopyOut(ctx, second, []byte{2}, usermem.IOOpts{}); err != nil {
		t.Fatalf("faulting second parent page: %v", err)
	}

	child, err := cloneMemoryManagerMetadata(ctx, parent)
	if err != nil {
		t.Fatalf("clone child: %v", err)
	}
	defer child.DecUsers(ctx)

	if err := parent.HandleUserFault(ctx, second, hostarch.Write, 0); err != nil {
		t.Errorf("parent HandleUserFault(Write): %v", err)
	}
	if err := child.HandleUserFault(ctx, second, hostarch.Write, 0); err != nil {
		t.Errorf("child HandleUserFault(Write): %v", err)
	}
	for name, memMgr := range map[string]*MemoryManager{"parent": parent, "child": child} {
		got := make([]byte, 1)
		if _, err := memMgr.CopyIn(ctx, addr, got, usermem.IOOpts{}); err != nil {
			t.Fatalf("%s CopyIn(first page): %v", name, err)
		}
		if got[0] != 1 {
			t.Errorf("%s first page after second-page write fault: got %d, want 1", name, got[0])
		}
	}
}

// +checklocksignore: the test inspects MemoryManagers that nothing else uses.
func TestLiveForkPrivateAnonymousMemoryRepeatedRelease(t *testing.T) {
	ctx := contexttest.Context(t)
	parent := testMemoryManager(ctx, t)
	defer parent.DecUsers(ctx)

	addr, err := parent.MMap(ctx, memmap.MMapOpts{
		Length:   hostarch.PageSize,
		Private:  true,
		Perms:    hostarch.ReadWrite,
		MaxPerms: hostarch.AnyAccess,
	})
	if err != nil {
		t.Fatalf("MMap: %v", err)
	}
	if _, err := parent.CopyOut(ctx, addr, []byte{1}, usermem.IOOpts{}); err != nil {
		t.Fatalf("faulting parent page: %v", err)
	}
	pseg := parent.pmas.FirstSegment()
	if !pseg.Ok() {
		t.Fatal("fault did not create a PMA")
	}
	fr := pseg.fileRange()
	if !parent.mf.HasUniqueRef(fr) {
		t.Fatal("parent PMA is not uniquely referenced before cloning")
	}

	for i := 0; i < 100; i++ {
		child, err := cloneMemoryManagerMetadata(ctx, parent)
		if err != nil {
			t.Fatalf("clone %d: %v", i, err)
		}
		if parent.mf.HasUniqueRef(fr) {
			t.Fatalf("clone %d did not acquire a child page reference", i)
		}
		child.DecUsers(ctx)
		if !parent.mf.HasUniqueRef(fr) {
			t.Fatalf("clone %d leaked a child page reference", i)
		}
	}
}

func TestLiveForkPrivateAnonymousMemoryBranchTreeReleaseOrder(t *testing.T) {
	ctx := contexttest.Context(t)
	parent := testMemoryManager(ctx, t)

	addr, err := parent.MMap(ctx, memmap.MMapOpts{
		Length:   hostarch.PageSize,
		Private:  true,
		Perms:    hostarch.ReadWrite,
		MaxPerms: hostarch.AnyAccess,
	})
	if err != nil {
		t.Fatalf("MMap: %v", err)
	}
	write := func(name string, memMgr *MemoryManager, value byte) {
		t.Helper()
		if n, err := memMgr.CopyOut(ctx, addr, []byte{value}, usermem.IOOpts{}); err != nil || n != 1 {
			t.Fatalf("%s.CopyOut: n=%d err=%v", name, n, err)
		}
	}
	read := func(name string, memMgr *MemoryManager, want byte) {
		t.Helper()
		buf := []byte{0}
		if n, err := memMgr.CopyIn(ctx, addr, buf, usermem.IOOpts{}); err != nil || n != 1 {
			t.Fatalf("%s.CopyIn: n=%d err=%v", name, n, err)
		}
		if buf[0] != want {
			t.Fatalf("%s byte: got %#x, want %#x", name, buf[0], want)
		}
	}

	write("parent", parent, 0x11)
	child, err := cloneMemoryManagerMetadata(ctx, parent)
	if err != nil {
		t.Fatalf("clone child: %v", err)
	}
	sibling, err := cloneMemoryManagerMetadata(ctx, parent)
	if err != nil {
		t.Fatalf("clone sibling: %v", err)
	}
	write("child", child, 0x22)
	grandchild, err := cloneMemoryManagerMetadata(ctx, child)
	if err != nil {
		t.Fatalf("clone grandchild: %v", err)
	}

	// Destroy ancestors before descendants. Surviving branches must retain both
	// their page references and their branch-local view of the bytes.
	parent.DecUsers(ctx)
	read("sibling after parent release", sibling, 0x11)
	read("child after parent release", child, 0x22)
	read("grandchild after parent release", grandchild, 0x22)
	child.DecUsers(ctx)
	read("sibling after child release", sibling, 0x11)
	read("grandchild after child release", grandchild, 0x22)
	write("grandchild", grandchild, 0x33)
	read("sibling after grandchild write", sibling, 0x11)
	read("grandchild after write", grandchild, 0x33)

	sibling.DecUsers(ctx)
	read("grandchild after sibling release", grandchild, 0x33)
	grandchild.DecUsers(ctx)
}

func BenchmarkLiveForkPrivateAnonymousMemory(b *testing.B) {
	for _, size := range []uint64{1 << 20, 1 << 30} {
		b.Run(fmt.Sprintf("resident_%d_MiB", size>>20), func(b *testing.B) {
			ctx := contexttest.Context(b)
			parent := testMemoryManager(ctx, b)
			defer parent.DecUsers(ctx)
			addr, err := parent.MMap(ctx, memmap.MMapOpts{
				Length:   size,
				Private:  true,
				Perms:    hostarch.ReadWrite,
				MaxPerms: hostarch.AnyAccess,
			})
			if err != nil {
				b.Fatalf("MMap: %v", err)
			}
			one := []byte{1}
			for off := uint64(0); off < size; off += hostarch.PageSize {
				if _, err := parent.CopyOut(ctx, addr+hostarch.Addr(off), one, usermem.IOOpts{}); err != nil {
					b.Fatalf("faulting page at %#x: %v", off, err)
				}
			}

			b.ReportMetric(float64(size), "resident-bytes")
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				child, err := cloneMemoryManagerMetadata(ctx, parent)
				if err != nil {
					b.Fatalf("cloneMemoryManagerMetadata: %v", err)
				}
				b.StopTimer()
				child.DecUsers(ctx)
				b.StartTimer()
			}
		})
	}
}

func TestUsageASUpdates(t *testing.T) {
	ctx := contexttest.Context(t)
	mm := testMemoryManager(ctx, t)
	defer mm.DecUsers(ctx)

	addr, err := mm.MMap(ctx, memmap.MMapOpts{
		Length:  2 * pageSize,
		Private: true,
	})
	if err != nil {
		t.Fatalf("MMap got err %v want nil", err)
	}
	realUsage := mm.realUsageAS()
	if got := mm.VirtualMemorySize(); got != realUsage {
		t.Fatalf("usageAS believes %v bytes are mapped; %v bytes are actually mapped", got, realUsage)
	}

	mm.MUnmap(ctx, addr, pageSize)
	realUsage = mm.realUsageAS()
	if got := mm.VirtualMemorySize(); got != realUsage {
		t.Fatalf("usageAS believes %v bytes are mapped; %v bytes are actually mapped", got, realUsage)
	}
}

// +checklocksexclude:mm.mappingMu
func (mm *MemoryManager) realDataAS() uint64 {
	mm.mappingMu.RLock()
	defer mm.mappingMu.RUnlock()
	var sz uint64
	for seg := mm.vmas.FirstSegment(); seg.Ok(); seg = seg.NextSegment() {
		vma := seg.ValuePtr()
		if vma.isPrivateDataLocked() {
			sz += uint64(seg.Range().Length())
		}
	}
	return sz
}

func TestDataASUpdates(t *testing.T) {
	ctx := contexttest.Context(t)
	mm := testMemoryManager(ctx, t)
	defer mm.DecUsers(ctx)

	addr, err := mm.MMap(ctx, memmap.MMapOpts{
		Length:   3 * pageSize,
		Private:  true,
		Perms:    hostarch.Write,
		MaxPerms: hostarch.AnyAccess,
	})
	if err != nil {
		t.Fatalf("MMap got err %v want nil", err)
	}
	if mm.VirtualDataSize() == 0 {
		t.Fatalf("dataAS is 0, wanted not 0")
	}
	realDataAS := mm.realDataAS()
	if got := mm.VirtualDataSize(); got != realDataAS {
		t.Fatalf("dataAS believes %v bytes are mapped; %v bytes are actually mapped", got, realDataAS)
	}

	mm.MUnmap(ctx, addr, pageSize)
	realDataAS = mm.realDataAS()
	if got := mm.VirtualDataSize(); got != realDataAS {
		t.Fatalf("dataAS believes %v bytes are mapped; %v bytes are actually mapped", got, realDataAS)
	}

	mm.MProtect(addr+pageSizeAddr, pageSize, hostarch.Read, false)
	realDataAS = mm.realDataAS()
	if got := mm.VirtualDataSize(); got != realDataAS {
		t.Fatalf("dataAS believes %v bytes are mapped; %v bytes are actually mapped", got, realDataAS)
	}

	mm.MRemap(ctx, addr+2*pageSizeAddr, pageSize, 2*pageSize, MRemapOpts{
		Move: MRemapMayMove,
	})
	realDataAS = mm.realDataAS()
	if got := mm.VirtualDataSize(); got != realDataAS {
		t.Fatalf("dataAS believes %v bytes are mapped; %v bytes are actually mapped", got, realDataAS)
	}
}

func TestBrkDataLimitUpdates(t *testing.T) {
	limitSet := limits.NewLimitSet()
	limitSet.Set(limits.Data, limits.Limit{}, true /* privileged */) // zero RLIMIT_DATA

	ctx := contexttest.WithLimitSet(contexttest.Context(t), limitSet)
	mm := testMemoryManager(ctx, t)
	defer mm.DecUsers(ctx)

	// Try to extend the brk by one page and expect doing so to fail.
	oldBrk, _ := mm.Brk(ctx, 0)
	if newBrk, _ := mm.Brk(ctx, oldBrk+pageSizeAddr); newBrk != oldBrk {
		t.Errorf("brk() increased data segment above RLIMIT_DATA (old brk = %#x, new brk = %#x", oldBrk, newBrk)
	}
}

// TestIOAfterUnmap ensures that IO fails after unmap.
func TestIOAfterUnmap(t *testing.T) {
	ctx := contexttest.Context(t)
	mm := testMemoryManager(ctx, t)
	defer mm.DecUsers(ctx)

	addr, err := mm.MMap(ctx, memmap.MMapOpts{
		Length:   pageSize,
		Private:  true,
		Perms:    hostarch.Read,
		MaxPerms: hostarch.AnyAccess,
	})
	if err != nil {
		t.Fatalf("MMap got err %v want nil", err)
	}

	// IO works before munmap.
	b := make([]byte, 1)
	n, err := mm.CopyIn(ctx, addr, b, usermem.IOOpts{})
	if err != nil {
		t.Errorf("CopyIn got err %v want nil", err)
	}
	if n != 1 {
		t.Errorf("CopyIn got %d want 1", n)
	}

	err = mm.MUnmap(ctx, addr, pageSize)
	if err != nil {
		t.Fatalf("MUnmap got err %v want nil", err)
	}

	n, err = mm.CopyIn(ctx, addr, b, usermem.IOOpts{})
	if !linuxerr.Equals(linuxerr.EFAULT, err) {
		t.Errorf("CopyIn got err %v want EFAULT", err)
	}
	if n != 0 {
		t.Errorf("CopyIn got %d want 0", n)
	}
}

// TestIOAfterMProtect tests IO interaction with mprotect permissions.
func TestIOAfterMProtect(t *testing.T) {
	ctx := contexttest.Context(t)
	mm := testMemoryManager(ctx, t)
	defer mm.DecUsers(ctx)

	addr, err := mm.MMap(ctx, memmap.MMapOpts{
		Length:   pageSize,
		Private:  true,
		Perms:    hostarch.ReadWrite,
		MaxPerms: hostarch.AnyAccess,
	})
	if err != nil {
		t.Fatalf("MMap got err %v want nil", err)
	}

	// Writing works before mprotect.
	b := make([]byte, 1)
	n, err := mm.CopyOut(ctx, addr, b, usermem.IOOpts{})
	if err != nil {
		t.Errorf("CopyOut got err %v want nil", err)
	}
	if n != 1 {
		t.Errorf("CopyOut got %d want 1", n)
	}

	err = mm.MProtect(addr, pageSize, hostarch.Read, false)
	if err != nil {
		t.Errorf("MProtect got err %v want nil", err)
	}

	// Without IgnorePermissions, CopyOut should no longer succeed.
	n, err = mm.CopyOut(ctx, addr, b, usermem.IOOpts{})
	if !linuxerr.Equals(linuxerr.EFAULT, err) {
		t.Errorf("CopyOut got err %v want EFAULT", err)
	}
	if n != 0 {
		t.Errorf("CopyOut got %d want 0", n)
	}

	// With IgnorePermissions, CopyOut should succeed despite mprotect.
	n, err = mm.CopyOut(ctx, addr, b, usermem.IOOpts{
		IgnorePermissions: true,
	})
	if err != nil {
		t.Errorf("CopyOut got err %v want nil", err)
	}
	if n != 1 {
		t.Errorf("CopyOut got %d want 1", n)
	}
}

// TestAIOPrepareAfterDestroy tests that AIOContext should not be able to be
// prepared after destruction.
func TestAIOPrepareAfterDestroy(t *testing.T) {
	ctx := contexttest.Context(t)
	mm := testMemoryManager(ctx, t)
	defer mm.DecUsers(ctx)

	id, err := mm.NewAIOContext(ctx, 1)
	if err != nil {
		t.Fatalf("mm.NewAIOContext got err %v want nil", err)
	}
	aioCtx, ok := mm.LookupAIOContext(ctx, id)
	if !ok {
		t.Fatalf("AIOContext not found")
	}
	mm.DestroyAIOContext(ctx, id)

	// Prepare should fail because aioCtx should be destroyed.
	if err := aioCtx.Prepare(); !linuxerr.Equals(linuxerr.EINVAL, err) {
		t.Errorf("aioCtx.Prepare got err %v want nil", err)
	} else if err == nil {
		aioCtx.CancelPendingRequest()
	}
}

// TestAIOLookupAfterDestroy tests that AIOContext should not be able to be
// looked up after memory manager is destroyed.
func TestAIOLookupAfterDestroy(t *testing.T) {
	ctx := contexttest.Context(t)
	mm := testMemoryManager(ctx, t)

	id, err := mm.NewAIOContext(ctx, 1)
	if err != nil {
		mm.DecUsers(ctx)
		t.Fatalf("mm.NewAIOContext got err %v want nil", err)
	}
	mm.DecUsers(ctx) // This destroys the AIOContext manager.

	if _, ok := mm.LookupAIOContext(ctx, id); ok {
		t.Errorf("AIOContext found even after AIOContext manager is destroyed")
	}
}

func TestGetAllocationDirection(t *testing.T) {
	testCases := []struct {
		name          string
		mmapDirection arch.MmapDirection
		ar            hostarch.AddrRange
		vma           *vma
		expected      pgalloc.Direction
	}{
		{
			"No last fault in vma with mmap direction BottomUp",
			arch.MmapBottomUp,
			hostarch.AddrRange{123, 456},
			&vma{lastFault: 0},
			pgalloc.BottomUp,
		},
		{
			"No last fault in vma with mmap direction TopDown",
			arch.MmapTopDown,
			hostarch.AddrRange{123, 456},
			&vma{lastFault: 0},
			pgalloc.TopDown,
		},
		{
			"Last fault in vma equals to addr range, with mmap direction BottomUp",
			arch.MmapBottomUp,
			hostarch.AddrRange{123, 456},
			&vma{lastFault: 123},
			pgalloc.BottomUp,
		},
		{
			"Last fault in vma equals to addr range, with mmap direction TopDown",
			arch.MmapTopDown,
			hostarch.AddrRange{123, 456},
			&vma{lastFault: 123},
			pgalloc.TopDown,
		},
		{
			"Last fault in vma greater than addr range",
			arch.MmapTopDown,
			hostarch.AddrRange{123, 456},
			&vma{lastFault: 456},
			pgalloc.TopDown,
		},
		{
			"Last fault in vma smaller than addr range",
			arch.MmapTopDown,
			hostarch.AddrRange{123, 456},
			&vma{lastFault: 100},
			pgalloc.BottomUp,
		},
	}
	for _, test := range testCases {
		t.Run(test.name, func(t *testing.T) {
			ctx := contexttest.Context(t)
			mm := testMemoryManagerWithMmapDirection(ctx, t, test.mmapDirection)
			actual := mm.getAllocationDirection(test.ar, test.vma)
			if actual != test.expected {
				t.Errorf("Unexpected allocation direction. Expected: %s, Actual: %s", test.expected, actual)
			}
		})
	}
}

// BenchmarkLiveForkWriteFault measures the Sentry's side of copy-on-write
// write faults after a live fork — pma lookup, copy, identity adoption, pma
// and AddressSpace bookkeeping — per page written, for a front-to-back sweep, for
// writes scattered one per huge page, and for a sweep over memory that an
// earlier fork generation's scattered writes split into small pmas.
//
// +checklocksignore: the test inspects MemoryManagers that nothing else uses.
func BenchmarkLiveForkWriteFault(b *testing.B) {
	sequential := func(i int) int { return i }
	for _, pattern := range []struct {
		name  string
		order func(i int) int
		// split, if not zero, is the stride of pages written in an earlier
		// fork generation, each of which then has a pma of its own.
		split int
	}{
		{name: "sequential", order: sequential},
		// One page per huge page, then the next page of each, and so on.
		{name: "scattered", order: func(i int) int { return (i%32)*512 + i/32 }},
		{name: "sequential-over-split", order: sequential, split: 16},
	} {
		b.Run(pattern.name, func(b *testing.B) {
			ctx := contexttest.Context(b)
			parent := testMemoryManager(ctx, b)
			defer parent.DecUsers(ctx)
			const length = 64 << 20
			const pages = length / hostarch.PageSize
			addr := populatedPrivateMapping(ctx, b, parent, length)
			if pattern.split != 0 {
				earlier, err := cloneMemoryManagerMetadata(ctx, parent)
				if err != nil {
					b.Fatalf("cloneMemoryManagerMetadata: %v", err)
				}
				for n := pattern.split / 2; n < pages; n += pattern.split {
					if err := parent.HandleUserFault(ctx, addr+hostarch.Addr(n)*hostarch.PageSize, hostarch.Write, 0); err != nil {
						b.Fatalf("write fault: %v", err)
					}
				}
				earlier.DecUsers(ctx)
			}
			faults := 0
			b.ResetTimer()
			for done := 0; done < b.N; {
				b.StopTimer()
				child, err := cloneMemoryManagerMetadata(ctx, parent)
				if err != nil {
					b.Fatalf("cloneMemoryManagerMetadata: %v", err)
				}
				b.StartTimer()
				for i := 0; i < pages && done < b.N; i++ {
					// Only a page that is still shared faults; one copied
					// ahead is already writable.
					page := addr + hostarch.Addr(pattern.order(i))*hostarch.PageSize
					if pseg := child.pmas.FindSegment(page); !pseg.Ok() || pseg.ValuePtr().needCOW {
						if err := child.HandleUserFault(ctx, page, hostarch.Write, 0); err != nil {
							b.Fatalf("write fault: %v", err)
						}
						faults++
					}
					done++
				}
				b.StopTimer()
				child.DecUsers(ctx)
				b.StartTimer()
			}
			b.ReportMetric(float64(faults)/float64(b.N), "faults/page")
		})
	}
}

// liveForkTestFile is a File whose pages the test says are immutable, or not.
type liveForkTestFile struct {
	memmap.DefaultMemoryType
	memmap.NoBufferedIOFallback
	shared bool
	refs   uint64
}

func (f *liveForkTestFile) IncRef(fr memmap.FileRange, memCgID uint32) {
	f.refs += fr.Length() / hostarch.PageSize
}

func (f *liveForkTestFile) DecRef(fr memmap.FileRange) {
	f.refs -= fr.Length() / hostarch.PageSize
}

func (f *liveForkTestFile) MapInternal(fr memmap.FileRange, at hostarch.AccessType) (safemem.BlockSeq, error) {
	return safemem.BlockSeq{}, linuxerr.EFAULT
}

func (f *liveForkTestFile) DataFD(fr memmap.FileRange) (int, error) {
	return -1, linuxerr.EINVAL
}

func (f *liveForkTestFile) FD() int {
	return -1
}

func (f *liveForkTestFile) LiveForkShared() bool {
	return f.shared
}

// TestLiveForkChildSharesImmutableFilePMAs checks that a live fork's child
// takes its parent's translations of a file's immutable pages, with
// references of its own, and refuses translations of mutable ones.
//
// +checklocksignore: the test inspects MemoryManagers that nothing else uses.
func TestLiveForkChildSharesImmutableFilePMAs(t *testing.T) {
	ctx := contexttest.Context(t)
	for _, shared := range []bool{true, false} {
		file := &liveForkTestFile{shared: shared}
		child := &MemoryManager{}
		ar := hostarch.AddrRange{Start: 0x10000, End: 0x10000 + 2*hostarch.PageSize}
		child.pmas.Insert(child.pmas.FirstGap(), ar, pma{
			file:           file,
			translatePerms: hostarch.ReadExecute,
			effectivePerms: hostarch.Read,
			maxPerms:       hostarch.AnyAccess,
		})
		loadCtx := context.WithValue(ctx, pgalloc.CtxLiveForkClone, true)
		panicked := func() (panicked bool) {
			defer func() {
				panicked = recover() != nil
			}()
			child.afterLoad(loadCtx)
			return false
		}()
		if shared && (panicked || file.refs != 2) {
			t.Errorf("the child of a translation of immutable pages: panicked %t, took %d page references, want 2", panicked, file.refs)
		}
		if !shared && !panicked {
			t.Errorf("the child took a translation of mutable pages")
		}
	}
}

// readPinnedRange returns the current contents of the pinned range pr.
func readPinnedRange(t *testing.T, pr PinnedRange) []byte {
	t.Helper()
	ims, err := pr.File.MapInternal(pr.FileRange(), hostarch.Read)
	if err != nil {
		t.Fatalf("MapInternal got err %v want nil", err)
	}
	buf := make([]byte, pr.Source.Length())
	if _, err := safemem.CopySeq(safemem.BlockSeqOf(safemem.BlockFromSafeSlice(buf)), ims); err != nil {
		t.Fatalf("CopySeq got err %v want nil", err)
	}
	return buf
}

// TestPinnedPagesCopiedOnFork tests that Fork copies pinned pages to the
// child immediately instead of making them copy-on-write, so that the
// parent's mappings never diverge from pages registered for DMA.
func TestPinnedPagesCopiedOnFork(t *testing.T) {
	ctx := contexttest.Context(t)
	mm := testMemoryManager(ctx, t)
	defer mm.DecUsers(ctx)

	// Map 3 pages, but pin only the middle page, so that Fork must handle
	// both the pinned page and the copy-on-write pages surrounding it.
	const npages = 3
	addr, err := mm.MMap(ctx, memmap.MMapOpts{
		Length:   npages * pageSize,
		Private:  true,
		Perms:    hostarch.ReadWrite,
		MaxPerms: hostarch.AnyAccess,
	})
	if err != nil {
		t.Fatalf("MMap got err %v want nil", err)
	}
	preFork := bytes.Repeat([]byte{'A'}, npages*pageSizeInt)
	if _, err := mm.CopyOut(ctx, addr, preFork, usermem.IOOpts{}); err != nil {
		t.Fatalf("CopyOut got err %v want nil", err)
	}

	pinAR := hostarch.AddrRange{
		Start: addr + pageSizeAddr,
		End:   addr + 2*pageSizeAddr,
	}
	prs, err := mm.Pin(ctx, pinAR, hostarch.ReadWrite, false /* ignorePermissions */)
	if err != nil {
		t.Fatalf("Pin got err %v want nil", err)
	}
	defer Unpin(prs)

	// Fork twice so that both the first fork of a pinned pma, and the fork
	// of the resulting parent pma state, are tested.
	for i := 0; i < 2; i++ {
		mm2, err := mm.Fork(ctx)
		if err != nil {
			t.Fatalf("Fork got err %v want nil", err)
		}
		defer mm2.DecUsers(ctx)

		// The parent's writes to the pinned page must be visible through the
		// pinned range, i.e. the parent must not have been moved to a new
		// copy of the page by copy-on-write.
		postFork := bytes.Repeat([]byte{'B' + byte(i)}, npages*pageSizeInt)
		if _, err := mm.CopyOut(ctx, addr, postFork, usermem.IOOpts{}); err != nil {
			t.Fatalf("CopyOut got err %v want nil", err)
		}
		if got, want := readPinnedRange(t, prs[0]), postFork[:hostarch.PageSize]; !bytes.Equal(got, want) {
			t.Errorf("pinned page contains %q..., want %q...; parent's mapping of the pinned page diverged", got[:4], want[:4])
		}

		// The child must see the pre-fork contents of all pages.
		childBuf := make([]byte, npages*hostarch.PageSize)
		if _, err := mm2.CopyIn(ctx, addr, childBuf, usermem.IOOpts{}); err != nil {
			t.Fatalf("CopyIn got err %v want nil", err)
		}
		if !bytes.Equal(childBuf, preFork) {
			t.Errorf("child read %q..., want %q...", childBuf[:4], preFork[:4])
		}

		// The child's writes must not be visible through the pinned range.
		if _, err := mm2.CopyOut(ctx, addr, bytes.Repeat([]byte{'z'}, npages*pageSizeInt), usermem.IOOpts{}); err != nil {
			t.Fatalf("CopyOut got err %v want nil", err)
		}
		if got, want := readPinnedRange(t, prs[0]), postFork[:hostarch.PageSize]; !bytes.Equal(got, want) {
			t.Errorf("pinned page contains %q..., want %q...; child's writes are visible through the pinned range", got[:4], want[:4])
		}

		preFork = postFork
	}
}

// TestPinUnsharesCopyOnWritePages tests that pinning copy-on-write pages
// breaks copy-on-write, so that the pinned pages are those mapped by the
// pinning process, even if the pin does not require write access.
func TestPinUnsharesCopyOnWritePages(t *testing.T) {
	ctx := contexttest.Context(t)
	mm := testMemoryManager(ctx, t)
	defer mm.DecUsers(ctx)

	addr, err := mm.MMap(ctx, memmap.MMapOpts{
		Length:   pageSize,
		Private:  true,
		Perms:    hostarch.ReadWrite,
		MaxPerms: hostarch.AnyAccess,
	})
	if err != nil {
		t.Fatalf("MMap got err %v want nil", err)
	}
	preFork := bytes.Repeat([]byte{'A'}, pageSizeInt)
	if _, err := mm.CopyOut(ctx, addr, preFork, usermem.IOOpts{}); err != nil {
		t.Fatalf("CopyOut got err %v want nil", err)
	}

	// Make the page copy-on-write by forking, then pin it for reading only.
	mm2, err := mm.Fork(ctx)
	if err != nil {
		t.Fatalf("Fork got err %v want nil", err)
	}
	defer mm2.DecUsers(ctx)
	ar := hostarch.AddrRange{
		Start: addr,
		End:   addr + pageSizeAddr,
	}
	prs, err := mm.Pin(ctx, ar, hostarch.Read, false /* ignorePermissions */)
	if err != nil {
		t.Fatalf("Pin got err %v want nil", err)
	}
	defer Unpin(prs)

	// The parent's writes must be visible through the pinned range, and must
	// not be visible to the child.
	postFork := bytes.Repeat([]byte{'B'}, pageSizeInt)
	if _, err := mm.CopyOut(ctx, addr, postFork, usermem.IOOpts{}); err != nil {
		t.Fatalf("CopyOut got err %v want nil", err)
	}
	if got := readPinnedRange(t, prs[0]); !bytes.Equal(got, postFork) {
		t.Errorf("pinned page contains %q..., want %q...; pin did not unshare the copy-on-write page", got[:4], postFork[:4])
	}
	childBuf := make([]byte, hostarch.PageSize)
	if _, err := mm2.CopyIn(ctx, addr, childBuf, usermem.IOOpts{}); err != nil {
		t.Fatalf("CopyIn got err %v want nil", err)
	}
	if !bytes.Equal(childBuf, preFork) {
		t.Errorf("child read %q..., want %q...", childBuf[:4], preFork[:4])
	}
}

// TestUnpinnedPagesCopyOnWriteAfterFork tests that pages that were pinned but
// have been unpinned are once again made copy-on-write by Fork.
//
// +checklocksignore: the test inspects MemoryManagers that nothing else uses.
func TestUnpinnedPagesCopyOnWriteAfterFork(t *testing.T) {
	ctx := contexttest.Context(t)
	mm := testMemoryManager(ctx, t)
	defer mm.DecUsers(ctx)

	addr, err := mm.MMap(ctx, memmap.MMapOpts{
		Length:   pageSize,
		Private:  true,
		Perms:    hostarch.ReadWrite,
		MaxPerms: hostarch.AnyAccess,
	})
	if err != nil {
		t.Fatalf("MMap got err %v want nil", err)
	}
	if _, err := mm.CopyOut(ctx, addr, bytes.Repeat([]byte{'A'}, pageSizeInt), usermem.IOOpts{}); err != nil {
		t.Fatalf("CopyOut got err %v want nil", err)
	}

	ar := hostarch.AddrRange{
		Start: addr,
		End:   addr + pageSizeAddr,
	}
	prs, err := mm.Pin(ctx, ar, hostarch.ReadWrite, false /* ignorePermissions */)
	if err != nil {
		t.Fatalf("Pin got err %v want nil", err)
	}
	Unpin(prs)

	mm2, err := mm.Fork(ctx)
	if err != nil {
		t.Fatalf("Fork got err %v want nil", err)
	}
	defer mm2.DecUsers(ctx)

	// Since no pages remain pinned, all pages should be copy-on-write, not
	// copied for the child.
	mm.activeMu.RLock()
	pseg := mm.pmas.FindSegment(addr)
	if !pseg.Ok() {
		mm.activeMu.RUnlock()
		t.Fatalf("no pma for addr %#x", addr)
	}
	needCOW := pseg.ValuePtr().needCOW
	mm.activeMu.RUnlock()
	if !needCOW {
		t.Errorf("pma is not copy-on-write after fork of unpinned page")
	}
}

func TestMRemapMappableOffsetOverflow(t *testing.T) {
	ctx := contexttest.Context(t)
	mm := testMemoryManager(ctx, t)
	defer mm.DecUsers(ctx)

	mf := pgalloc.MemoryFileFromContext(ctx)
	fr, err := mf.Allocate(3*pageSize, pgalloc.AllocOpts{})
	if err != nil {
		t.Fatalf("failed to allocate memory file range: %v", err)
	}
	mappable := NewSpecialMappable("test_mappable", mf, fr)
	defer mappable.DecRef(ctx)

	// Map a page at a high offset (2^64 - 2*PageSize).
	// This mapping itself is valid because offset + length (2^64 - PageSize) does not overflow.
	addr, err := mm.MMap(ctx, memmap.MMapOpts{
		Length:          pageSize,
		MappingIdentity: mappable,
		Mappable:        mappable,
		Offset:          ^uint64(0) - 2*pageSize + 1,
		Private:         true,
		MaxPerms:        hostarch.AnyAccess,
	})
	if err != nil {
		t.Fatalf("MMap got err %v want nil", err)
	}

	// 1. A shrink should succeed, even if offset+newSize overflows.
	// We remap with oldSize = 3*PageSize, newSize = 2*PageSize.
	if _, err := mm.MRemap(ctx, addr, 3*pageSize, 2*pageSize, MRemapOpts{}); err != nil {
		t.Errorf("MRemap shrink got err %v want nil", err)
	}

	// 2. A grow should fail if offset+newSize overflows.
	// We remap with oldSize = PageSize, newSize = 3*PageSize.
	if _, err := mm.MRemap(ctx, addr, pageSize, 3*pageSize, MRemapOpts{}); !linuxerr.Equals(linuxerr.EINVAL, err) {
		t.Errorf("MRemap grow got err %v want EINVAL", err)
	}
}

// An anonymous mapping grown in place keeps its fork and NUMA attributes and
// stays one vma, as Linux's vma_expand() extends it: a MADV_DONTFORK mapping
// grown in place was two vmas, the new one copied on fork, and a move of all
// of it failed with EFAULT.
//
// +checklocksignore: the test inspects MemoryManagers that nothing else uses.
func TestMRemapGrowInPlaceKeepsAttributes(t *testing.T) {
	ctx := contexttest.Context(t)
	mm := testMemoryManager(ctx, t)
	defer mm.DecUsers(ctx)

	// Map four pages and unmap the last two, leaving room to grow in place.
	addr, err := mm.MMap(ctx, memmap.MMapOpts{
		Length:   4 * pageSize,
		Private:  true,
		Perms:    hostarch.ReadWrite,
		MaxPerms: hostarch.AnyAccess,
	})
	if err != nil {
		t.Fatalf("MMap got err %v want nil", err)
	}
	if err := mm.MUnmap(ctx, addr+2*pageSizeAddr, 2*pageSize); err != nil {
		t.Fatalf("MUnmap got err %v want nil", err)
	}
	if err := mm.SetDontFork(addr, 2*pageSize, true); err != nil {
		t.Fatalf("SetDontFork got err %v want nil", err)
	}
	if err := mm.SetNumaPolicy(addr, 2*pageSize, linux.MPOL_BIND, 1); err != nil {
		t.Fatalf("SetNumaPolicy got err %v want nil", err)
	}

	if got, err := mm.MRemap(ctx, addr, 2*pageSize, 4*pageSize, MRemapOpts{}); err != nil || got != addr {
		t.Fatalf("MRemap(grow in place) got (%#x, %v) want (%#x, nil)", got, err, addr)
	}
	mm.mappingMu.RLock()
	vseg := mm.vmas.FindSegment(addr)
	end, v := vseg.End(), *vseg.ValuePtr()
	mm.mappingMu.RUnlock()
	if want := addr + 4*pageSizeAddr; end != want {
		t.Errorf("vma at %#x ends at %#x, want %#x (one vma)", addr, end, want)
	}
	if !v.dontfork || v.numaPolicy != linux.MPOL_BIND || v.numaNodemask != 1 {
		t.Errorf("grown vma dontfork=%t numaPolicy=%d numaNodemask=%d, want true, MPOL_BIND, 1", v.dontfork, v.numaPolicy, v.numaNodemask)
	}

	// A move of all of it needs it to be one vma.
	dst, err := mm.MMap(ctx, memmap.MMapOpts{
		Length:   4 * pageSize,
		Private:  true,
		Perms:    hostarch.ReadWrite,
		MaxPerms: hostarch.AnyAccess,
	})
	if err != nil {
		t.Fatalf("MMap(destination) got err %v want nil", err)
	}
	if got, err := mm.MRemap(ctx, addr, 4*pageSize, 4*pageSize, MRemapOpts{Move: MRemapMustMove, NewAddr: dst}); err != nil || got != dst {
		t.Errorf("MRemap(move all) got (%#x, %v) want (%#x, nil)", got, err, dst)
	}
}

// pmaAt returns the offset into the backing file for the page at addr that is in mm,
// and whether the pma mapping is COW.
//
// +checklocksignore: the test inspects MemoryManagers that nothing else uses.
func pmaAt(t *testing.T, mm *MemoryManager, addr hostarch.Addr) (uint64, bool) {
	t.Helper()
	mm.activeMu.RLock()
	defer mm.activeMu.RUnlock()
	pseg := mm.pmas.FindSegment(addr)
	if !pseg.Ok() {
		t.Fatalf("no pma for addr %#x", addr)
	}
	fr := pseg.fileRangeOf(hostarch.AddrRange{
		Start: addr,
		End:   addr + pageSizeAddr,
	})
	return fr.Start, pseg.ValuePtr().needCOW
}

// lowerMaxPlatform is a platform whose addresses end below those of the
// address spaces that a test lays out, as systrap's end below those of an
// address space that KVM laid out.
type lowerMaxPlatform struct {
	platform.Platform
	max hostarch.Addr
}

// MaxUserAddress implements platform.Platform.MaxUserAddress.
func (p lowerMaxPlatform) MaxUserAddress() hostarch.Addr {
	return p.max
}

// An address space that a platform with more addresses laid out keeps its
// mappings above the maximum of the platform that it runs on, which may
// replace them, but makes no new ones there: on systrap, the stub's own
// memory is there.
func TestNewMappingsStayBelowThePlatformMaximum(t *testing.T) {
	for _, dir := range []arch.MmapDirection{arch.MmapTopDown, arch.MmapBottomUp} {
		t.Run(fmt.Sprintf("direction%d", dir), func(t *testing.T) {
			ctx := contexttest.Context(t)
			mm := testMemoryManagerWithMmapDirection(ctx, t, dir)
			defer mm.DecUsers(ctx)
			anon := func(addr hostarch.Addr, length uint64, fixed, unmap, noReplace bool) (hostarch.Addr, error) {
				return mm.MMap(ctx, memmap.MMapOpts{
					Length:    length,
					Addr:      addr,
					Fixed:     fixed,
					Unmap:     unmap,
					NoReplace: noReplace,
					Private:   true,
					Perms:     hostarch.ReadWrite,
					MaxPerms:  hostarch.AnyAccess,
				})
			}
			// The address space has two mappings of 8 pages above the
			// maximum, made before it moved to the platform.
			max := mm.layout.MaxAddr - 1<<30
			high, high2 := max+16*pageSizeAddr, max+64*pageSizeAddr
			for _, addr := range []hostarch.Addr{high, high2} {
				if _, err := anon(addr, 8*pageSize, true, true, false); err != nil {
					t.Fatalf("MMap(%#x) before the move: %v", addr, err)
				}
			}
			mm.p = lowerMaxPlatform{mm.p, max}

			for _, hint := range []hostarch.Addr{0, high + 16*pageSizeAddr} {
				if addr, err := anon(hint, 4*pageSize, false, false, false); err != nil || addr+4*pageSizeAddr > max {
					t.Errorf("MMap(hint %#x) = %#x, %v, want an address below %#x", hint, addr, err, max)
				}
			}
			free := high + 32*pageSizeAddr
			if _, err := anon(free, pageSize, true, true, false); !linuxerr.Equals(linuxerr.ENOMEM, err) {
				t.Errorf("MAP_FIXED of free addresses above the maximum: got %v, want ENOMEM", err)
			}
			if _, err := anon(free, pageSize, true, false, true); !linuxerr.Equals(linuxerr.ENOMEM, err) {
				t.Errorf("MAP_FIXED_NOREPLACE of free addresses above the maximum: got %v, want ENOMEM", err)
			}
			if _, err := anon(high, pageSize, true, false, true); !linuxerr.Equals(linuxerr.EEXIST, err) {
				t.Errorf("MAP_FIXED_NOREPLACE of a mapping above the maximum: got %v, want EEXIST", err)
			}
			if _, err := anon(max-pageSizeAddr, 2*pageSize, true, true, false); !linuxerr.Equals(linuxerr.ENOMEM, err) {
				t.Errorf("MAP_FIXED from below the maximum to free addresses above it: got %v, want ENOMEM", err)
			}
			if _, err := anon(high+6*pageSizeAddr, 4*pageSize, true, true, false); !linuxerr.Equals(linuxerr.ENOMEM, err) {
				t.Errorf("MAP_FIXED over a mapping above the maximum and past it: got %v, want ENOMEM", err)
			}
			if addr, err := anon(high+2*pageSizeAddr, 4*pageSize, true, true, false); err != nil || addr != high+2*pageSizeAddr {
				t.Errorf("MAP_FIXED over a mapping above the maximum = %#x, %v, want %#x", addr, err, high+2*pageSizeAddr)
			}
			// A mapping above the maximum grows by moving below it.
			if _, err := mm.MRemap(ctx, high2, 8*pageSize, 12*pageSize, MRemapOpts{}); !linuxerr.Equals(linuxerr.ENOMEM, err) {
				t.Errorf("MRemap(grow in place) above the maximum: got %v, want ENOMEM", err)
			}
			if _, err := mm.CopyOut(ctx, high2, []byte("kept"), usermem.IOOpts{}); err != nil {
				t.Fatalf("CopyOut above the maximum: %v", err)
			}
			moved, err := mm.MRemap(ctx, high2, 8*pageSize, 12*pageSize, MRemapOpts{Move: MRemapMayMove})
			if err != nil || moved+12*pageSizeAddr > max {
				t.Fatalf("MRemap(may move) = %#x, %v, want an address below %#x", moved, err, max)
			}
			got := make([]byte, 4)
			if _, err := mm.CopyIn(ctx, moved, got, usermem.IOOpts{}); err != nil || string(got) != "kept" {
				t.Errorf("CopyIn after the move = %q, %v, want %q", got, err, "kept")
			}
		})
	}
}

// TestForkSkipsDontForkMappings tests that Fork does not give the child
// MADV_DONTFORK mappings or the pages in them, and does not mark those pages
// as COW in the parent.
func TestForkSkipsDontForkMappings(t *testing.T) {
	ctx := contexttest.Context(t)
	mm := testMemoryManager(ctx, t)
	defer mm.DecUsers(ctx)

	// Populate both pages before applying MADV_DONTFORK to only the second, so
	// that Fork must split a pma so it can skip the MADV_DONTFORK mapping.
	const npages = 2
	addr, err := mm.MMap(ctx, memmap.MMapOpts{
		Length:   npages * pageSize,
		Private:  true,
		Perms:    hostarch.ReadWrite,
		MaxPerms: hostarch.AnyAccess,
	})
	if err != nil {
		t.Fatalf("MMap got err %v want nil", err)
	}
	preFork := bytes.Repeat([]byte{'A'}, npages*pageSizeInt)
	if _, err := mm.CopyOut(ctx, addr, preFork, usermem.IOOpts{}); err != nil {
		t.Fatalf("CopyOut got err %v want nil", err)
	}
	dontForkAddr := addr + pageSizeAddr
	if err := mm.SetDontFork(dontForkAddr, pageSize, true); err != nil {
		t.Fatalf("SetDontFork got err %v want nil", err)
	}

	mm2, err := mm.Fork(ctx)
	if err != nil {
		t.Fatalf("Fork got err %v want nil", err)
	}
	defer mm2.DecUsers(ctx)

	// The child must see the pre-fork contents of the first page, and must not
	// have the second page mapped.
	buf := make([]byte, hostarch.PageSize)
	if _, err := mm2.CopyIn(ctx, addr, buf, usermem.IOOpts{}); err != nil {
		t.Fatalf("CopyIn got err %v want nil", err)
	}
	if !bytes.Equal(buf, preFork[:hostarch.PageSize]) {
		t.Errorf("child read %q..., want %q...", buf[:4], preFork[:4])
	}
	if _, err := mm2.CopyIn(ctx, dontForkAddr, buf, usermem.IOOpts{}); !linuxerr.Equals(linuxerr.EFAULT, err) {
		t.Errorf("CopyIn of MADV_DONTFORK page got err %v want EFAULT", err)
	}

	if _, needCOW := pmaAt(t, mm, dontForkAddr); needCOW {
		t.Errorf("parent's MADV_DONTFORK pma is copy-on-write after fork")
	}
}

// TestForkCopyFailure tests that if Fork fails to copy pages for the child, it
// releases the references that it took for the child, leaving the parent's
// memory unchanged and usable.
func TestForkCopyFailure(t *testing.T) {
	for _, test := range []struct {
		name string
		// eagerForkCopy is memmap.MMapOpts.EagerForkCopy for the second page.
		eagerForkCopy bool
		// If pin is true, the second page is pinned.
		pin bool
	}{
		{
			name:          "EagerForkCopy",
			eagerForkCopy: true,
		},
		{
			name: "Pinned",
			pin:  true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := contexttest.Context(t)
			// Used to exhaust memory later.
			mm, exhaustMemory := testMemoryManagerWithExhaustibleMemory(ctx, t)
			defer mm.DecUsers(ctx)

			// Map a page that Fork marks COW, followed by a page that
			// Fork must copy, so that Fork fails after taking a reference on
			// the first page for the child. Map the pages separately, rather
			// than replacing part of a larger mapping, since MMap populates
			// small anonymous mappings, and replacing part of one would free
			// memory before exhaustMemory.
			const npages = 2
			opts := memmap.MMapOpts{
				Length:   pageSize,
				Private:  true,
				Perms:    hostarch.ReadWrite,
				MaxPerms: hostarch.AnyAccess,
			}
			addr, err := mm.MMap(ctx, opts)
			if err != nil {
				t.Fatalf("MMap got err %v want nil", err)
			}
			copyAR := hostarch.AddrRange{
				Start: addr + pageSizeAddr,
				End:   addr + npages*pageSizeAddr,
			}
			opts.Addr = copyAR.Start
			opts.Fixed = true
			opts.EagerForkCopy = test.eagerForkCopy
			if _, err := mm.MMap(ctx, opts); err != nil {
				t.Fatalf("MMap got err %v want nil", err)
			}
			if test.pin {
				prs, err := mm.Pin(ctx, copyAR, hostarch.ReadWrite, false /* ignorePermissions */)
				if err != nil {
					t.Fatalf("Pin got err %v want nil", err)
				}
				t.Cleanup(func() { Unpin(prs) })
			}
			preFork := bytes.Repeat([]byte{'A'}, npages*pageSizeInt)
			if _, err := mm.CopyOut(ctx, addr, preFork, usermem.IOOpts{}); err != nil {
				t.Fatalf("CopyOut got err %v want nil", err)
			}

			// Also map a MappingIdentity, on which Fork takes a reference for
			// the child.
			mf := pgalloc.MemoryFileFromContext(ctx)
			fr, err := mf.Allocate(pageSize, pgalloc.AllocOpts{})
			if err != nil {
				t.Fatalf("Allocate got err %v want nil", err)
			}
			mappable := NewSpecialMappable("test_mappable", mf, fr)
			defer mappable.DecRef(ctx)
			if _, err := mm.MMap(ctx, memmap.MMapOpts{
				Length:          pageSize,
				MappingIdentity: mappable,
				Mappable:        mappable,
				Private:         true,
				MaxPerms:        hostarch.AnyAccess,
			}); err != nil {
				t.Fatalf("MMap got err %v want nil", err)
			}
			wantRefs := mappable.ReadRefs()

			// Prevent Fork from allocating memory to copy pages for the child.
			exhaustMemory()
			if mm2, err := mm.Fork(ctx); err == nil {
				mm2.DecUsers(ctx)
				t.Fatalf("Fork got err nil want non-nil")
			}

			if got := mappable.ReadRefs(); got != wantRefs {
				t.Errorf("MappingIdentity has %d references after failed fork, want %d", got, wantRefs)
			}
			off, _ := pmaAt(t, mm, addr)
			if !mm.mf.HasUniqueRef(memmap.FileRange{Start: off, End: off + pageSize}) {
				t.Errorf("parent's copy-on-write page is still shared after failed fork")
			}

			// The parent's memory must be unchanged, and since the parent no
			// longer shares its pages with the child, writing to them must not
			// require allocating memory.
			buf := make([]byte, npages*hostarch.PageSize)
			if _, err := mm.CopyIn(ctx, addr, buf, usermem.IOOpts{}); err != nil {
				t.Fatalf("CopyIn got err %v want nil", err)
			}
			if !bytes.Equal(buf, preFork) {
				t.Errorf("parent read %q..., want %q...", buf[:4], preFork[:4])
			}
			if _, err := mm.CopyOut(ctx, addr, buf, usermem.IOOpts{}); err != nil {
				t.Errorf("CopyOut got err %v want nil", err)
			}
		})
	}
}

// TestEagerForkCopy tests that Fork gives the child a copy of pages in
// EagerForkCopy mappings immediately, so that later writes by the parent do
// not break COW, replacing the pages mapped by the parent.
func TestEagerForkCopy(t *testing.T) {
	ctx := contexttest.Context(t)
	mm := testMemoryManager(ctx, t)
	defer mm.DecUsers(ctx)

	// Mirror the usertrap table: read/execute for the application, but
	// written by the sentry with IgnorePermissions.
	const npages = 2
	addr, err := mm.MMap(ctx, memmap.MMapOpts{
		Length:        npages * pageSize,
		Private:       true,
		Perms:         hostarch.ReadExecute,
		MaxPerms:      hostarch.AnyAccess,
		EagerForkCopy: true,
	})
	if err != nil {
		t.Fatalf("MMap got err %v want nil", err)
	}
	ignorePerms := usermem.IOOpts{IgnorePermissions: true}
	preFork := bytes.Repeat([]byte{'A'}, npages*pageSizeInt)
	if _, err := mm.CopyOut(ctx, addr, preFork, ignorePerms); err != nil {
		t.Fatalf("CopyOut got err %v want nil", err)
	}

	offBefore, _ := pmaAt(t, mm, addr)

	// Fork twice to check that the parent's pma remains eligible for eager
	// copying after the first fork.
	for i := 0; i < 2; i++ {
		mm2, err := mm.Fork(ctx)
		if err != nil {
			t.Fatalf("Fork got err %v want nil", err)
		}
		defer mm2.DecUsers(ctx)

		if _, needCOW := pmaAt(t, mm, addr); needCOW {
			t.Errorf("parent pma is copy-on-write after fork")
		}
		childOff, childNeedCOW := pmaAt(t, mm2, addr)
		if childNeedCOW {
			t.Errorf("child pma is copy-on-write after fork")
		}
		if childOff == offBefore {
			t.Errorf("child pma shares memory with the parent at offset %#x", childOff)
		}

		// The parent's writes must not break COW.
		postFork := bytes.Repeat([]byte{'B' + byte(i)}, npages*pageSizeInt)
		if _, err := mm.CopyOut(ctx, addr, postFork, ignorePerms); err != nil {
			t.Fatalf("CopyOut got err %v want nil", err)
		}
		if off, _ := pmaAt(t, mm, addr); off != offBefore {
			t.Errorf("parent pma moved from offset %#x to %#x after write", offBefore, off)
		}

		// The child's view must be unchanged.
		childBuf := make([]byte, npages*hostarch.PageSize)
		if _, err := mm2.CopyIn(ctx, addr, childBuf, usermem.IOOpts{}); err != nil {
			t.Fatalf("CopyIn got err %v want nil", err)
		}
		if !bytes.Equal(childBuf, preFork) {
			t.Errorf("child read %q..., want %q...", childBuf[:4], preFork[:4])
		}
		preFork = postFork
	}
}

// TestEagerForkCopyAdjacentMappings tests that Fork only copies pages in
// EagerForkCopy mappings for the child, and still makes pages in adjacent
// mappings marked COW.
func TestEagerForkCopyAdjacentMappings(t *testing.T) {
	ctx := contexttest.Context(t)
	mm := testMemoryManager(ctx, t)
	defer mm.DecUsers(ctx)

	// Map an EagerForkCopy mapping between two mappings with otherwise
	// identical options, so that only EagerForkCopy distinguishes them.
	const npages = 4
	opts := memmap.MMapOpts{
		Length:   npages * pageSize,
		Private:  true,
		Perms:    hostarch.ReadWrite,
		MaxPerms: hostarch.AnyAccess,
	}
	addr, err := mm.MMap(ctx, opts)
	if err != nil {
		t.Fatalf("MMap got err %v want nil", err)
	}
	eagerAR := hostarch.AddrRange{
		Start: addr + pageSizeAddr,
		End:   addr + (npages-1)*pageSizeAddr,
	}
	opts.Length = uint64(eagerAR.Length())
	opts.Addr = eagerAR.Start
	opts.Fixed = true
	opts.Unmap = true
	opts.EagerForkCopy = true
	if _, err := mm.MMap(ctx, opts); err != nil {
		t.Fatalf("MMap got err %v want nil", err)
	}
	preFork := bytes.Repeat([]byte{'A'}, npages*pageSizeInt)
	if _, err := mm.CopyOut(ctx, addr, preFork, usermem.IOOpts{}); err != nil {
		t.Fatalf("CopyOut got err %v want nil", err)
	}

	mm2, err := mm.Fork(ctx)
	if err != nil {
		t.Fatalf("Fork got err %v want nil", err)
	}
	defer mm2.DecUsers(ctx)

	// Only the parent's pages outside of the EagerForkCopy mapping should
	// have been made copy-on-write.
	for i := 0; i < npages; i++ {
		pageAddr := addr + hostarch.Addr(i)*pageSizeAddr
		wantCOW := !eagerAR.Contains(pageAddr)
		if _, needCOW := pmaAt(t, mm, pageAddr); needCOW != wantCOW {
			t.Errorf("parent pma for page %d: got needCOW %t want %t", i, needCOW, wantCOW)
		}
	}

	// The child must see the pre-fork contents of all pages, and not the
	// parent's post-fork writes.
	postFork := bytes.Repeat([]byte{'B'}, npages*pageSizeInt)
	if _, err := mm.CopyOut(ctx, addr, postFork, usermem.IOOpts{}); err != nil {
		t.Fatalf("CopyOut got err %v want nil", err)
	}
	childBuf := make([]byte, npages*hostarch.PageSize)
	if _, err := mm2.CopyIn(ctx, addr, childBuf, usermem.IOOpts{}); err != nil {
		t.Fatalf("CopyIn got err %v want nil", err)
	}
	if !bytes.Equal(childBuf, preFork) {
		t.Errorf("child read %q..., want %q...", childBuf[:4], preFork[:4])
	}
}

// wantError reports a test error if err is not want. op describes the
// operation that returned err.
func wantError(t *testing.T, want *errors.Error, op string, err error) {
	t.Helper()
	if !linuxerr.Equals(want, err) {
		t.Errorf("%s got err %v want %v", op, err, want)
	}
}

// TestSealedMapping tests that application operations that would
// modify a sealed vma fail with EPERM, without modifying other vmas in the
// same range.
//
// +checklocksignore: the test inspects MemoryManagers that nothing else uses.
func TestSealedMapping(t *testing.T) {
	ctx := contexttest.Context(t)
	mm := testMemoryManager(ctx, t)
	defer mm.DecUsers(ctx)

	// Map three unsealed pages, then replace the middle page with a sealed
	// mapping.
	base, err := mm.MMap(ctx, memmap.MMapOpts{
		Length:   3 * pageSize,
		Private:  true,
		Perms:    hostarch.ReadWrite,
		MaxPerms: hostarch.AnyAccess,
	})
	if err != nil {
		t.Fatalf("MMap got err %v want nil", err)
	}
	sealedAddr := base + pageSizeAddr
	if _, err := mm.MMap(ctx, memmap.MMapOpts{
		Length:   pageSize,
		Addr:     sealedAddr,
		Fixed:    true,
		Unmap:    true,
		Private:  true,
		Perms:    hostarch.ReadExecute,
		MaxPerms: hostarch.AnyAccess,
		Sealed:   true,
	}); err != nil {
		t.Fatalf("MMap(Sealed) got err %v want nil", err)
	}
	all := 3 * pageSize

	wantError(t, linuxerr.EPERM, "MUnmap(sealed)", mm.MUnmap(ctx, sealedAddr, pageSize))
	wantError(t, linuxerr.EPERM, "MUnmap(all)", mm.MUnmap(ctx, base, all))
	wantError(t, linuxerr.EPERM, "MProtect(sealed)", mm.MProtect(sealedAddr, pageSize, hostarch.ReadWrite, false))
	wantError(t, linuxerr.EPERM, "MProtect(all)", mm.MProtect(base, all, hostarch.Read, false))
	wantError(t, linuxerr.EPERM, "Decommit(sealed)", mm.Decommit(sealedAddr, pageSize))
	wantError(t, linuxerr.EPERM, "SetDontFork(all)", mm.SetDontFork(base, all, true))
	_, err = mm.MRemap(ctx, sealedAddr, pageSize, 2*pageSize, MRemapOpts{Move: MRemapMayMove})
	wantError(t, linuxerr.EPERM, "MRemap(grow sealed)", err)
	_, err = mm.MRemap(ctx, sealedAddr, 0, pageSize, MRemapOpts{Move: MRemapMayMove})
	wantError(t, linuxerr.EPERM, "MRemap(copy sealed)", err)
	_, err = mm.MRemap(ctx, base, pageSize, pageSize, MRemapOpts{Move: MRemapMustMove, NewAddr: sealedAddr})
	wantError(t, linuxerr.EPERM, "MRemap(move onto sealed)", err)
	_, err = mm.MMap(ctx, memmap.MMapOpts{
		Length:   pageSize,
		Addr:     sealedAddr,
		Fixed:    true,
		Unmap:    true,
		Private:  true,
		Perms:    hostarch.ReadWrite,
		MaxPerms: hostarch.AnyAccess,
	})
	wantError(t, linuxerr.EPERM, "MMap(MAP_FIXED over sealed)", err)

	// None of the above should have modified the unsealed neighbors.
	b := []byte{'x'}
	for _, addr := range []hostarch.Addr{base, base + 2*pageSizeAddr} {
		if _, err := mm.CopyOut(ctx, addr, b, usermem.IOOpts{}); err != nil {
			t.Errorf("CopyOut(%#x) got err %v want nil", addr, err)
		}
	}
	mm.mappingMu.RLock()
	dontfork := mm.vmas.FindSegment(base).ValuePtr().dontfork
	mm.mappingMu.RUnlock()
	if dontfork {
		t.Errorf("unsealed vma became MADV_DONTFORK after failed SetDontFork")
	}

	// madvise operations are refused on sealed vmas, even ones that
	// would be no-ops.
	wantError(t, linuxerr.EPERM, "SetDontFork(sealed, false)", mm.SetDontFork(sealedAddr, pageSize, false))
	wantError(t, linuxerr.EPERM, "SetVMAAnonName(sealed)", mm.SetVMAAnonName(sealedAddr, pageSize, "x", false))

	// Operations that don't touch the sealed vma still work.
	if err := mm.MUnmap(ctx, base, pageSize); err != nil {
		t.Errorf("MUnmap(unsealed neighbor) got err %v want nil", err)
	}

	// Seals are inherited across fork.
	mm2, err := mm.Fork(ctx)
	if err != nil {
		t.Fatalf("Fork got err %v want nil", err)
	}
	defer mm2.DecUsers(ctx)
	wantError(t, linuxerr.EPERM, "child MUnmap(sealed)", mm2.MUnmap(ctx, sealedAddr, pageSize))
}

// gatedReaderAt blocks reads past offset from until `gate` is closed.
type gatedReaderAt struct {
	io.ReaderAt
	from int64
	gate chan struct{}
}

// ReadAt implements `io.ReaderAt.ReadAt`.
func (g *gatedReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if off+int64(len(p)) > g.from {
		<-g.gate
	}
	return g.ReaderAt.ReadAt(p, off)
}

func newTestMemoryFile(t *testing.T) *pgalloc.MemoryFile {
	memfd, err := memutil.CreateMemFD("mm-test-memory", 0)
	if err != nil {
		t.Fatalf("CreateMemFD: got err %v, want nil", err)
	}
	memfile := os.NewFile(uintptr(memfd), "mm-test-memory")
	mf, err := pgalloc.NewMemoryFile(memfile, pgalloc.MemoryFileOpts{
		DisableMemoryAccounting: true,
	})
	if err != nil {
		memfile.Close()
		t.Fatalf("NewMemoryFile: got err %v, want nil", err)
	}
	t.Cleanup(mf.Destroy)
	return mf
}

// asyncLoadingMapping returns a MemoryManager that maps size bytes of pages
// that hold 1s at the returned address, with one private pma of a MemoryFile
// that loads them asynchronously: those past offset gated once gate is
// closed. The load's result is sent on the returned channel. If cow is true,
// the pma is copy-on-write, and another reference is held on its pages, as a
// fork's child holds them.
//
// +checklocksignore: the test inspects MemoryManagers that nothing else uses.
func asyncLoadingMapping(ctx context.Context, t *testing.T, size, gated int, cow bool) (*MemoryManager, hostarch.Addr, chan struct{}, chan error) {
	t.Helper()
	src := newTestMemoryFile(t)
	fr, err := src.Allocate(uint64(size), pgalloc.AllocOpts{Kind: usage.Anonymous})
	if err != nil {
		t.Fatalf("Allocate got err %v want nil", err)
	}
	if _, err := unix.Pwrite(src.FD(), bytes.Repeat([]byte{1}, size), int64(fr.Start)); err != nil {
		t.Fatalf("Pwrite got err %v want nil", err)
	}
	var metadata, pages bytes.Buffer
	saveDone := make(chan error, 1)
	apfs, err := pgalloc.StartAsyncPagesFileSave(stateio.NewIOWriter(&pages, 1<<20, 1, 1), func(err error) { saveDone <- err })
	if err != nil {
		t.Fatalf("StartAsyncPagesFileSave got err %v want nil", err)
	}
	if err := src.SaveTo(ctx, &metadata, &pgalloc.SaveOpts{PagesFile: apfs}); err != nil {
		t.Fatalf("SaveTo got err %v want nil", err)
	}
	apfs.MemoryFilesDone()
	if err := <-saveDone; err != nil {
		t.Fatalf("async page save got err %v want nil", err)
	}

	mf := newTestMemoryFile(t)
	gate := make(chan struct{})
	loadDone := make(chan error, 1)
	apfl, err := pgalloc.StartAsyncPagesFileLoad(stateio.NewIOReader(&gatedReaderAt{bytes.NewReader(pages.Bytes()), int64(gated), gate}, 1<<20, 1, 2), func(err error) { loadDone <- err }, nil, pgalloc.AsyncPagesFileLoadOpts{})
	if err != nil {
		t.Fatalf("StartAsyncPagesFileLoad got err %v want nil", err)
	}
	if err := mf.LoadFrom(ctx, &metadata, &pgalloc.LoadOpts{PagesFile: apfl}); err != nil {
		t.Fatalf("LoadFrom got err %v want nil", err)
	}
	apfl.MemoryFilesDone()

	// Map the restored pages with a single pma.
	mm := testMemoryManager(ctx, t)
	mm.mf = mf // mm has no mappings yet.
	t.Cleanup(func() { mm.DecUsers(ctx) })
	addr, err := mm.MMap(ctx, memmap.MMapOpts{
		Length:   uint64(size),
		Private:  true,
		Perms:    hostarch.ReadWrite,
		MaxPerms: hostarch.AnyAccess,
	})
	if err != nil {
		t.Fatalf("MMap got err %v want nil", err)
	}
	ar := hostarch.AddrRange{addr, addr + hostarch.Addr(size)}
	p := pma{
		file:           mf,
		off:            fr.Start,
		translatePerms: hostarch.AnyAccess,
		effectivePerms: hostarch.ReadWrite,
		maxPerms:       hostarch.AnyAccess,
		private:        true,
	}
	if cow {
		mf.IncRef(fr, 0)
		p.effectivePerms.Write = false
		p.maxPerms.Write = false
		p.needCOW = true
	}
	mm.activeMu.Lock()
	mm.pmas.Insert(mm.pmas.FindGap(ar.Start), ar, p)
	mm.addRSSLocked(ar)
	mm.activeMu.Unlock()
	return mm, addr, gate, loadDone
}

// TestIODuringAsyncPageLoad tests that I/O to part of a pma whose pages are
// being loaded asynchronously does not wait for the rest of the pma to load.
func TestIODuringAsyncPageLoad(t *testing.T) {
	const (
		size  = 2 * asyncLoadMapUnit
		gated = asyncLoadMapUnit
	)
	ctx := contexttest.Context(t)
	mm, addr, gate, loadDone := asyncLoadingMapping(ctx, t, size, gated, false /* cow */)

	timer := time.AfterFunc(10*time.Second, func() {
		t.Errorf("CopyIn waited for pages past offset %#x", gated)
		close(gate)
	})
	b := make([]byte, 8)
	_, err := mm.CopyIn(ctx, addr+pageSizeAddr, b, usermem.IOOpts{})
	if timer.Stop() {
		close(gate)
	}
	if err := <-loadDone; err != nil {
		t.Errorf("async page load got err %v want nil", err)
	}
	if err != nil {
		t.Fatalf("CopyIn got err %v want nil", err)
	}
	if want := bytes.Repeat([]byte{1}, len(b)); !bytes.Equal(b, want) {
		t.Errorf("CopyIn got %v want %v", b, want)
	}
}

// TestCopyOnWriteDuringAsyncPageLoad tests that a write that copies part of a
// pma whose pages are being loaded asynchronously waits only for the pages
// that it copies to load. A copy for a write once mapped the whole pma, and
// waited for all of it: the first write to memory that a rehydrate restored
// loaded all of its pma, and the host allocated it.
//
// +checklocksignore: the test inspects MemoryManagers that nothing else uses.
func TestCopyOnWriteDuringAsyncPageLoad(t *testing.T) {
	const (
		size  = 2 * asyncLoadMapUnit
		gated = asyncLoadMapUnit
	)
	ctx := contexttest.Context(t)
	mm, addr, gate, loadDone := asyncLoadingMapping(ctx, t, size, gated, true /* cow */)

	timer := time.AfterFunc(10*time.Second, func() {
		t.Errorf("CopyOut waited for pages past offset %#x", gated)
		close(gate)
	})
	_, err := mm.CopyOut(ctx, addr+pageSizeAddr, []byte{2}, usermem.IOOpts{})
	if timer.Stop() {
		close(gate)
	}
	if err := <-loadDone; err != nil {
		t.Errorf("async page load got err %v want nil", err)
	}
	if err != nil {
		t.Fatalf("CopyOut got err %v want nil", err)
	}
	// The written page is a copy, and the rest of the pma is the original.
	mm.activeMu.RLock()
	for _, page := range []hostarch.Addr{addr, addr + pageSizeAddr, addr + 2*pageSizeAddr} {
		if got, want := mm.pmas.FindSegment(page).ValuePtr().needCOW, page != addr+pageSizeAddr; got != want {
			t.Errorf("pma at %#x has needCOW %t, want %t", page, got, want)
		}
	}
	mm.activeMu.RUnlock()
	b := make([]byte, 3)
	if _, err := mm.CopyIn(ctx, addr+pageSizeAddr-1, b, usermem.IOOpts{}); err != nil {
		t.Fatalf("CopyIn got err %v want nil", err)
	}
	if want := []byte{1, 2, 1}; !bytes.Equal(b, want) {
		t.Errorf("CopyIn got %v want %v", b, want)
	}
}

// ResidentSetSizes splits mm's RSS as /proc/[pid]/smaps does: the pages that
// mm maps privately, its anonymous memory and the copies that its writes make
// of a file's pages, are anon, and the pages of what it maps shared are file.
func TestResidentSetSizesSplitsPrivatePages(t *testing.T) {
	ctx := contexttest.Context(t)
	memMgr := testMemoryManager(ctx, t)
	defer memMgr.DecUsers(ctx)

	// 3 pages of anonymous memory, written.
	anon, err := memMgr.MMap(ctx, memmap.MMapOpts{
		Length: 3 * pageSize, Private: true, Perms: hostarch.ReadWrite, MaxPerms: hostarch.AnyAccess,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := memMgr.CopyOut(ctx, anon, make([]byte, 3*pageSizeInt), usermem.IOOpts{}); err != nil {
		t.Fatal(err)
	}
	// A file of 2 pages, mapped shared and read, and its first page mapped
	// privately and written.
	fr, err := memMgr.mf.Allocate(2*pageSize, pgalloc.AllocOpts{Mode: pgalloc.AllocateAndCommit})
	if err != nil {
		t.Fatal(err)
	}
	file := NewSpecialMappable("[rss-test]", memMgr.mf, fr)
	defer file.DecRef(ctx)
	shared, err := memMgr.MMap(ctx, memmap.MMapOpts{
		Length: 2 * pageSize, MappingIdentity: file, Mappable: file, Perms: hostarch.Read, MaxPerms: hostarch.Read,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := memMgr.CopyIn(ctx, shared, make([]byte, 2*pageSizeInt), usermem.IOOpts{}); err != nil {
		t.Fatal(err)
	}
	private, err := memMgr.MMap(ctx, memmap.MMapOpts{
		Length: pageSize, MappingIdentity: file, Mappable: file, Private: true, Perms: hostarch.ReadWrite, MaxPerms: hostarch.AnyAccess,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := memMgr.CopyOut(ctx, private, []byte{1}, usermem.IOOpts{}); err != nil {
		t.Fatal(err)
	}

	gotAnon, gotFile := memMgr.ResidentSetSizes()
	if gotAnon != 4*pageSize || gotFile != 2*pageSize {
		t.Errorf("ResidentSetSizes() = %d, %d; want %d, %d", gotAnon, gotFile, 4*pageSize, 2*pageSize)
	}
	if rss := memMgr.ResidentSetSize(); gotAnon+gotFile != rss {
		t.Errorf("ResidentSetSizes() = %d, %d; want them to sum to ResidentSetSize() = %d", gotAnon, gotFile, rss)
	}
}
