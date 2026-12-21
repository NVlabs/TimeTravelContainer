// Copyright 2019 The gVisor Authors.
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

package tmpfs

import (
	goContext "context"
	"fmt"
	"io"
	"math"
	"os"

	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/atomicbitops"
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/fdbudget"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/safemem"
	"gvisor.dev/gvisor/pkg/sentry/fsmetric"
	"gvisor.dev/gvisor/pkg/sentry/fsutil"
	"gvisor.dev/gvisor/pkg/sentry/hostfd"
	"gvisor.dev/gvisor/pkg/sentry/kernel/auth"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/pgalloc"
	"gvisor.dev/gvisor/pkg/sentry/platform"
	"gvisor.dev/gvisor/pkg/sentry/usage"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
	"gvisor.dev/gvisor/pkg/sync"
	"gvisor.dev/gvisor/pkg/usermem"
)

// regularFile is a regular (=S_IFREG) tmpfs file.
//
// +stateify savable
type regularFile struct {
	inode inode

	// memoryUsageKind is the memory accounting category under which pages backing
	// this regularFile's contents are accounted.
	memoryUsageKind usage.MemoryKind

	// mapsMu protects mappings.
	mapsMu sync.Mutex `state:"nosave"`

	// mappings tracks mappings of the file into memmap.MappingSpaces. It is
	// nil while nothing maps the file, as nothing maps most files: an empty
	// set takes 200 bytes (see mappingSet). Builds before saved the set
	// itself, which loads as a pointer to it.
	//
	// The file's set loads before its afterLoad, which reads it, as does
	// each set below: a set that a field points to is an object of its own,
	// which the file would not otherwise wait for.
	//
	// Protected by mapsMu.
	mappings *memmap.MappingSet `state:"wait"`

	// writableMappingPages tracks how many pages of virtual memory are mapped
	// as potentially writable from this file. If a page has multiple mappings,
	// each mapping is counted separately.
	//
	// This counter is susceptible to overflow as we can potentially count
	// mappings from many VMAs. We count pages rather than bytes to slightly
	// mitigate this.
	//
	// Protected by mapsMu. For a file of a TTC volume, it is also protected
	// by diskMapMu, so that Translate may read it.
	writableMappingPages uint64

	// diskMappedWrites is true if a file of a TTC volume has had a writable
	// mapping since a sync last took it (see takeDiskMappedWrites): writes
	// through one reach the host file without marking its object dirty.
	diskMappedWrites atomicbitops.Bool `state:"nosave"`

	// dataMu protects the fields below.
	dataMu sync.RWMutex `state:"nosave"`

	// data maps offsets into the file to offsets into memFile that store
	// the file's data. It is nil while the file has no data in memory, as a
	// file of a TTC volume never has: an empty set takes 200 bytes (see
	// dataSet). Builds before saved the set itself, which loads as a pointer
	// to it.
	//
	// Protected by dataMu.
	data *fsutil.FileRangeSet `state:"wait"`

	// dataPages is the number of pages that data maps, which stat(2)
	// reports as st_blocks (see statBlocks). It changes with data, with
	// dataMu locked for writing, and is read atomically; a load counts it.
	dataPages atomicbitops.Uint64 `state:"nosave"`

	// cow contains logical file ranges whose data ranges are also owned by at
	// least one sibling live-fork branch. It does not own MemoryFile refs. It
	// is nil when it would be empty, as it is for most files: only a live
	// fork of a file that has data in memory fills it.
	// Protected by dataMu.
	cow *fsutil.FileRangeSet `state:"wait"`

	// forkCopies maps, while a live fork's children load, logical file
	// ranges whose data devices' DMA uses, which the file keeps, to copies,
	// which the children take instead. It owns a reference on each copy. It
	// is nil when it would be empty.
	// Protected by dataMu.
	forkCopies *fsutil.FileRangeSet `state:"wait"`

	// seals represents file seals on this inode.
	//
	// Protected by dataMu.
	seals uint32

	// diskMapMu protects diskMap and diskObject. Translate locks it, below
	// the locks of the MemoryManager that calls it. Changes of the object
	// that the file's translations map lock it below mapsMu, and invalidate
	// translations once they unlock it.
	diskMapMu sync.Mutex `state:"nosave"`
	// diskMap maps the file's volume object, diskObject, for its
	// translations: the branch's private object, or a sealed object, which
	// files of every branch share (see diskMapping). A file whose mappings
	// may write it maps the branch's private object, and its translations
	// map no other object: a writable mapping first makes the file's
	// translations of a sealed object fault again, and a fork does so to a
	// file with writable mappings. Translations of other files map the
	// sealed object that a fork made of their branch's private object, as
	// the child's do, until a write copies it.
	diskMap    *diskMapping `state:"nosave"`
	diskObject string       `state:"nosave"`
	// diskIOStale is set when Translate copied the file's object, so that the
	// I/O cache must open it anew.
	diskIOStale atomicbitops.Bool `state:"nosave"`

	// diskDataLocal is set once ensureDiskData has found all of the file's
	// volume data local, which it then stays: a volume materializes remote
	// data, and never makes local data remote, while the Sentry holds the
	// file. Until it is set, every read, write, translation and resize of
	// the file looks its object up in the branch, a host stat() among it.
	diskDataLocal atomicbitops.Bool `state:"nosave"`

	// diskIOFile caches the host object used by read(2)/write(2). Without this
	// cache, every 64 KiB operation reopens the branch, traverses the immutable
	// metadata layer chain, and reopens the same data object. diskIOMu is held
	// across host I/O so a live fork or object CoW cannot close the descriptor
	// while it is in use: reads, and writes that change no object, share it
	// (see diskIOForRead and pwrite), and what opens, copies or closes the
	// descriptor holds it exclusively.
	diskIOMu       sync.RWMutex `state:"nosave"`
	diskIOFile     *os.File     `state:"nosave"`
	diskIOObject   string       `state:"nosave"`
	diskIOWritable bool         `state:"nosave"`
	// diskTailCut is the object that the file has made hold nothing past
	// its size (see cutDiskTailLocked). It is protected by diskIOMu.
	diskTailCut string `state:"nosave"`
	// diskAheadObject is the object that the file has written zeros to
	// past its size, up to diskAheadEnd, or "" if none (see
	// writeDiskAheadLocked). diskAheadChunk is the length of the next
	// zeros, 0 for diskAheadMin, and diskAheadOwner the description whose
	// release cuts them off. They are protected by inode.mu; stat(2) reads
	// diskAheadEnd atomically.
	diskAheadObject string              `state:"nosave"`
	diskAheadEnd    atomicbitops.Uint64 `state:"nosave"`
	diskAheadChunk  uint64              `state:"nosave"`
	diskAheadOwner  *regularFileFD      `state:"nosave"`
	// diskIOGeneration is the filesystem's diskIOGeneration when diskIOFile
	// was opened: the descriptor is stale once a live fork has sealed the
	// object since, and a write must copy the object first.
	diskIOGeneration uint64 `state:"nosave"`

	// diskIOEntry registers diskIOFile with the Sentry's budget of host
	// file descriptors, which closes it when the Sentry nears its limit and
	// nothing uses it (see CloseIdleFD); the next read or write opens it
	// again.
	diskIOEntry fdbudget.Entry `state:"nosave"`

	// diskMetadataDirty is set after data writes change branch-visible inode
	// metadata such as size or timestamps. Publishing the immutable repository
	// tree for every write turns a sequential download into dozens of host file
	// creations and fsyncs per chunk. Linux does not make ordinary write(2)
	// metadata durable until a later synchronization point or its periodic
	// writeback, so TTC coalesces publication until close, fsync/sync, live
	// fork, filesystem teardown, or the Kernel's periodic publication (see
	// kernel.metadataWritebackInterval).
	diskMetadataDirty atomicbitops.Uint64

	// diskLayoutChanges counts the changes to what fdatasync(2) must make
	// durable besides the file's bytes: its size, and the volume object that
	// holds them, which copy-on-write and materialization replace (see
	// noteDiskLayoutChange).
	diskLayoutChanges atomicbitops.Uint64 `state:"nosave"`

	// diskBlocks is what the file's st_blocks are: diskBlocksUnknown,
	// diskBlocksDense or diskBlocksHost (see statBlocks).
	diskBlocks atomicbitops.Uint32 `state:"nosave"`

	// diskLayoutDurable is 1 more than the diskLayoutChanges that the last
	// fsync(2), fdatasync(2) or synchronized write of the file made durable
	// with the volume's metadata, or 0 if none has since the file was made
	// or loaded. While it is diskLayoutChanges+1, the volume durably holds
	// the file's size and object, so that fdatasync(2) need only make the
	// file's bytes durable, as Linux's does when only timestamps changed.
	//
	// diskLayoutDurable is protected by inode.mu.
	diskLayoutDurable uint64 `state:"nosave"`

	// initiallyUnlinked is true if this file was created using NewZeroFile or
	// NewMemfd => newUnlinkedRegularFileDescription. initiallyUnlinked should
	// be true when the equivalent shmem file in Linux would use
	// shmem_anon_vm_ops rather than shmem_vm_ops.
	//
	// initiallyUnlinked is immutable, but stored here since it fits into
	// alignment padding after seals.
	initiallyUnlinked bool

	// memfd is true if this file was created using NewMemfd.
	// Immutable; fits in padding.
	memfd bool

	// huge is true if pages in this file may be hugepage-backed.
	// Fits in padding.
	huge bool

	// size is the size of data.
	//
	// Protected by both dataMu and inode.mu; reading it requires holding
	// either mutex, while writing requires holding both AND using atomics.
	// Readers that do not require consistency (like Stat) may read the
	// value atomically without holding either lock.
	size atomicbitops.Uint64
}

// newRegularFile creates a new regular file.
//
// If parentDir is not nil, certain fields (such as setgid and default ACL) will be inherited
// from parentDir.
func (fs *filesystem) newRegularFile(kuid auth.KUID, kgid auth.KGID, mode linux.FileMode, parentDir *directory) (*inode, error) {
	file := &regularFile{
		memoryUsageKind: fs.usage,
		seals:           linux.F_SEAL_SEAL,
		huge:            fs.huge,
	}
	err := file.inode.init(file, fs, kuid, kgid, linux.S_IFREG|mode, parentDir)
	if err != nil {
		return nil, err
	}
	file.inode.nlink = atomicbitops.FromUint32(1) // from parent directory
	fs.registerLiveForkFile(file)
	return &file.inode, nil
}

func (fs *filesystem) registerLiveForkFile(file *regularFile) {
	fs.liveForkMu.Lock()
	if fs.liveForkFiles == nil {
		fs.liveForkFiles = make(map[*regularFile]struct{})
	}
	fs.liveForkFiles[file] = struct{}{}
	fs.liveForkMu.Unlock()
}

func (fs *filesystem) unregisterLiveForkFile(file *regularFile) {
	fs.liveForkMu.Lock()
	delete(fs.liveForkFiles, file)
	delete(fs.diskForkFiles, file)
	// The indexes have the file under the objects it records (see
	// setDiskMmapObjectLocked). Looking for it under every object cost as
	// much as the files with a cached descriptor, at each file's release.
	updateDiskCacheIndexLocked(&fs.diskMmapObjectFiles, file, file.diskObject, "")
	updateDiskCacheIndexLocked(&fs.diskIOObjectFiles, file, file.diskIOObject, "")
	fs.liveForkMu.Unlock()
}

// noData and noMappings are the data and the mappings of each file whose
// data or mappings are nil: empty sets, which nothing changes.
var (
	noData     fsutil.FileRangeSet
	noMappings memmap.MappingSet
)

// dataSet returns the file's data for its caller to read: rf.data, or an
// empty set if that is nil. The caller must not change it; dataSetForWrite
// returns the set to change.
//
// Preconditions: rf.dataMu is locked.
func (rf *regularFile) dataSet() *fsutil.FileRangeSet {
	if data := rf.data; data != nil {
		return data
	}
	return &noData
}

// dataSetForWrite returns rf.data, which it first makes if the file has
// none, for its caller to change.
//
// Preconditions: rf.dataMu is locked for writing.
func (rf *regularFile) dataSetForWrite() *fsutil.FileRangeSet {
	if rf.data == nil {
		rf.data = &fsutil.FileRangeSet{}
	}
	return rf.data
}

// dropEmptyDataLocked drops rf.data if it is empty.
//
// Preconditions: rf.dataMu is locked for writing.
func (rf *regularFile) dropEmptyDataLocked() {
	if rf.data != nil && rf.data.IsEmpty() {
		rf.data = nil
	}
}

// mappingSet returns the file's mappings for its caller to read or
// invalidate: rf.mappings, or an empty set if that is nil. The caller must
// not change it; AddMapping and RemoveMapping change rf.mappings.
//
// Preconditions: rf.mapsMu is locked.
func (rf *regularFile) mappingSet() *memmap.MappingSet {
	if mappings := rf.mappings; mappings != nil {
		return mappings
	}
	return &noMappings
}

// afterLoad is invoked by stateify.
func (rf *regularFile) afterLoad(ctx goContext.Context) {
	rf.inode.fs.registerLiveForkFile(rf)
	// Builds before saved both sets of every file, most of them empty.
	if rf.data != nil && rf.data.IsEmpty() {
		rf.data = nil
	}
	if rf.mappings != nil && rf.mappings.IsEmpty() {
		rf.mappings = nil
	}
	if rf.data != nil {
		if err := fsutil.RelocateFileRangeSet(ctx, rf.inode.fs.mf, rf.data); err != nil {
			panic(fmt.Sprintf("relocating tmpfs file data: %v", err))
		}
	}
	rf.dataPages.Store(rf.dataSet().Span() >> hostarch.PageShift)
	if rf.cow != nil {
		if err := fsutil.RelocateFileRangeSet(ctx, rf.inode.fs.mf, rf.cow); err != nil {
			panic(fmt.Sprintf("relocating tmpfs file CoW metadata: %v", err))
		}
	}
	// A live fork's child takes copies of the pages that devices' DMA uses
	// in its source, which keeps them (see prepareLiveFork).
	if rf.forkCopies != nil {
		data := rf.dataSet()
		for seg := rf.forkCopies.FirstSegment(); seg.Ok(); seg = seg.NextSegment() {
			dataSeg := data.FindSegment(seg.Start())
			if !dataSeg.Ok() || !dataSeg.Range().IsSupersetOf(seg.Range()) {
				panic(fmt.Sprintf("tmpfs live-fork copy of %v has no data segment", seg.Range()))
			}
			// The segment is rf.data's: noData has none.
			rf.data.Isolate(dataSeg, seg.Range()).SetValue(seg.Value())
		}
		rf.forkCopies = nil
	}
	if rf.inode.fs.diskVolume != nil {
		rf.diskMap = nil
		rf.diskObject = ""
		rf.diskIOFile = nil
		rf.diskIOObject = ""
		rf.diskIOWritable = false
		// A live fork's source may have written the file through a mapping
		// and not synced it: the copy's first sync takes it.
		rf.diskMappedWrites.Store(true)
		// VMAs are restored from state, without AddMapping: count their
		// writable mappings as it would have.
		rf.writableMappingPages = 0
		for seg := rf.mappingSet().FirstSegment(); seg.Ok(); seg = seg.NextSegment() {
			for mapping := range seg.Value() {
				if mapping.Writable {
					rf.writableMappingPages += uint64(mapping.AddrRange.Length() / hostarch.PageSize)
				}
			}
		}
		if !rf.mappingSet().IsEmpty() {
			rf.inode.fs.markDiskForkFile(rf)
		}
	}
	if !pgalloc.LiveForkCloneNeedsPageRefs(ctx) {
		return
	}
	memCgID := pgalloc.MemoryCgroupIDFromContext(ctx)
	for seg := rf.dataSet().FirstSegment(); seg.Ok(); seg = seg.NextSegment() {
		pgalloc.AcquireRestoreRef(ctx, rf.inode.fs.mf, seg.FileRange(), memCgID)
	}
}

// prepareLiveFork prepares the file for a live fork, which seals its branch's
// objects, and reports whether the file keeps translations of its object,
// which a later fork that leaves the process must invalidate.
//
// A file of a TTC volume whose mappings cannot write it keeps its
// translations, if share is set, as the fork's child takes them: what they
// map, the fork seals. Otherwise the file's translations fault again after
// the fork, to map the object that it has then.
//
// A file of the Sentry's memory makes its translations fault again, and
// marks every present page as shared with the child, which a write copies,
// but for pages that devices' DMA uses, which the file keeps: if share is
// set, the fork's children in the process take copies of those, until
// releaseLiveForkCopies. Private PMAs must be preserved: they contain
// application-owned modifications, such as dynamic linker relocations, that
// are no longer represented by the tmpfs file.
func (rf *regularFile) prepareLiveFork(share bool) (bool, error) {
	rf.mapsMu.Lock()
	defer rf.mapsMu.Unlock()
	if rf.inode.fs.diskVolume != nil {
		// Its descriptor may be writable: a write after the fork copies the
		// sealed object first.
		rf.diskIOMu.Lock()
		rf.invalidateDiskIOLocked()
		rf.diskIOMu.Unlock()
		rf.diskMapMu.Lock()
		if share && rf.writableMappingPages == 0 {
			if m := rf.diskMap; m != nil && !m.shared.Load() {
				rf.diskMap = shareDiskMapping(rf.inode.fs.diskVolume.Repository, rf.diskObject, m)
			}
			rf.diskMapMu.Unlock()
			// A fork's child maps what its parent's translations do, without
			// a mapping of its own.
			return rf.diskMap != nil || !rf.mappingSet().IsEmpty(), nil
		}
		// A mapping of the branch's object would write the sealed object, or
		// its translations could not leave the Sentry's process. The mapping
		// is closed once nothing maps its pages.
		rf.releaseDiskMapLocked()
		rf.diskMapMu.Unlock()
		rf.mappingSet().InvalidateAll(memmap.InvalidateOpts{})
		return false, nil
	}
	rf.mappingSet().InvalidateAll(memmap.InvalidateOpts{})
	rf.dataMu.Lock()
	defer rf.dataMu.Unlock()
	rf.cow = nil
	mf := rf.inode.fs.mf
	dmaPinned := mf.AnyDMAPinned()
	for seg := rf.dataSet().FirstSegment(); seg.Ok(); seg = seg.NextSegment() {
		if dmaPinned && mf.DMAPinned(seg.FileRange()) {
			// A device's DMA uses the pages, which a copy on write would
			// take from the file (see pgalloc.MemoryFile.PinForDMA): the
			// file keeps them, and the fork's children get a copy.
			if share {
				copied, err := rf.copyForLiveForkLocked(seg.FileRange())
				if err != nil {
					return false, fmt.Errorf("copying %d bytes that a device's DMA uses for a live fork: %w", seg.Range().Length(), err)
				}
				if rf.forkCopies == nil {
					rf.forkCopies = &fsutil.FileRangeSet{}
				}
				rf.forkCopies.Insert(rf.forkCopies.FindGap(seg.Start()), seg.Range(), copied.Start)
			}
			continue
		}
		if rf.cow == nil {
			rf.cow = &fsutil.FileRangeSet{}
		}
		rf.cow.Insert(rf.cow.FindGap(seg.Start()), seg.Range(), seg.Value())
	}
	return false, nil
}

// copyForLiveForkLocked returns a copy of the file's data at fr, of the
// file's MemoryFile, which holds a reference on it.
//
// Preconditions: rf.dataMu is locked for writing.
func (rf *regularFile) copyForLiveForkLocked(fr memmap.FileRange) (memmap.FileRange, error) {
	mf := rf.inode.fs.mf
	copied, err := mf.Allocate(fr.Length(), pgalloc.AllocOpts{
		Kind: rf.memoryUsageKind,
		Mode: pgalloc.AllocateAndWritePopulate,
	})
	if err != nil {
		return memmap.FileRange{}, err
	}
	mappings, lease, err := memmap.MapInternalBatchWithLease(mf, []memmap.InternalMappingRequest{
		{Range: fr, Access: hostarch.Read},
		{Range: copied, Access: hostarch.Write},
	})
	if err != nil {
		mf.DecRef(copied)
		return memmap.FileRange{}, err
	}
	n, err := safemem.CopySeq(mappings[1], mappings[0])
	if lease != nil {
		lease.Release()
	}
	if err == nil && n != fr.Length() {
		err = io.ErrUnexpectedEOF
	}
	if err != nil {
		mf.DecRef(copied)
		return memmap.FileRange{}, err
	}
	return copied, nil
}

// releaseLiveForkCopies releases the copies that prepareLiveFork made for a
// fork's children, which hold their own references on them once they loaded.
func (rf *regularFile) releaseLiveForkCopies() {
	rf.dataMu.Lock()
	defer rf.dataMu.Unlock()
	if rf.forkCopies == nil {
		return
	}
	for seg := rf.forkCopies.FirstSegment(); seg.Ok(); seg = seg.NextSegment() {
		rf.inode.fs.mf.DecRef(seg.FileRange())
	}
	rf.forkCopies = nil
}

// diskTranslationLocked returns the mapping of the file's volume object that
// a translation maps, for writing if write is set, and the translation's
// permissions.
//
// Preconditions: rf.diskMapMu is locked.
func (rf *regularFile) diskTranslationLocked(write bool) (*diskMapping, hostarch.AccessType, error) {
	if write || rf.writableMappingPages != 0 {
		// The branch's private object, which no other translation of the
		// file maps another object than (see diskMap).
		if rf.diskMap == nil || rf.diskMap.shared.Load() {
			if err := rf.privatizeDiskMapLocked(); err != nil {
				return nil, hostarch.NoAccess, err
			}
		}
		rf.inode.fs.markDiskForkFile(rf)
		return rf.diskMap, hostarch.AnyAccess, nil
	}
	if rf.diskMap == nil {
		if err := rf.openDiskMapLocked(); err != nil {
			return nil, hostarch.NoAccess, err
		}
	}
	rf.inode.fs.markDiskForkFile(rf)
	if rf.diskMap.shared.Load() {
		return rf.diskMap, hostarch.ReadExecute, nil
	}
	return rf.diskMap, hostarch.AnyAccess, nil
}

// openDiskMapLocked maps the file's object for reading: the sealed object
// that every branch shares, or else the branch's private object.
//
// Preconditions: rf.diskMapMu is locked. rf.diskMap is nil.
func (rf *regularFile) openDiskMapLocked() error {
	volume := rf.inode.fs.diskVolume
	file, meta, sealed, err := volume.Repository.OpenSealedDataFile(volume.Branch, rf.inode.ino)
	if err != nil {
		return diskVolumeError("open mmap backing", err)
	}
	if !sealed {
		file.Close()
		return rf.privatizeDiskMapLocked()
	}
	m, err := acquireSharedDiskMapping(volume.Repository, meta.Object, file)
	if err != nil {
		return err
	}
	rf.diskMap = m
	rf.setDiskMmapObjectLocked(meta.Object)
	return nil
}

// privatizeDiskMapLocked maps the branch's private object of the file, which
// it copies from the file's sealed object first if need be.
//
// Preconditions: rf.diskMapMu is locked.
func (rf *regularFile) privatizeDiskMapLocked() error {
	volume := rf.inode.fs.diskVolume
	file, meta, cloned, err := volume.Repository.OpenDataFileWithCoW(volume.Branch, rf.inode.ino, true, nil)
	if err != nil {
		return diskVolumeError("open mmap backing", err)
	}
	if cloned {
		rf.noteDiskLayoutChange()
		// The I/O cache, which Translate cannot lock, may hold the sealed
		// object.
		rf.diskIOStale.Store(true)
	}
	m, err := newDiskMapping(file, volume.Repository, meta.Object)
	if err != nil {
		return err
	}
	rf.releaseDiskMapLocked()
	rf.diskMap = m
	rf.setDiskMmapObjectLocked(meta.Object)
	return nil
}

// releaseDiskMapLocked releases the file's mapping of its object, which is
// closed once nothing maps its pages.
//
// Preconditions: rf.diskMapMu is locked.
func (rf *regularFile) releaseDiskMapLocked() {
	if rf.diskMap != nil {
		rf.diskMap.release()
		rf.diskMap = nil
	}
	rf.setDiskMmapObjectLocked("")
}

// releaseDiskMap is releaseDiskMapLocked.
func (rf *regularFile) releaseDiskMap() {
	rf.diskMapMu.Lock()
	rf.releaseDiskMapLocked()
	rf.diskMapMu.Unlock()
}

// resetDiskMapLocked makes the file's translations fault again, to map the
// object that the file has then, once a write copied the object.
//
// Preconditions: rf.mapsMu is locked. rf.diskMapMu is not.
func (rf *regularFile) resetDiskMapLocked(opts memmap.InvalidateOpts) {
	rf.releaseDiskMap()
	rf.mappingSet().InvalidateAll(opts)
}

// openDiskIOLocked returns a cached data object. A read-only descriptor is
// upgraded through OpenDataFile on the first write so branch-generation CoW
// remains lazy.
//
// Preconditions: rf.diskIOMu is locked. If writable is true, rf.mapsMu must
// precede diskIOMu and remain locked until onCoW returns.
func (rf *regularFile) openDiskIOLocked(writable bool, onCoW func()) (*os.File, bool, error) {
	generation := rf.inode.fs.diskIOGeneration.Load()
	if rf.diskIOStale.Swap(false) || rf.diskIOGeneration != generation {
		rf.invalidateDiskIOLocked()
	}
	if rf.diskIOFile != nil && (!writable || rf.diskIOWritable) {
		rf.diskIOEntry.Used()
		return rf.diskIOFile, false, nil
	}
	rf.invalidateDiskIOLocked()
	volume := rf.inode.fs.diskVolume
	file, meta, cloned, err := volume.Repository.OpenDataFileWithCoW(volume.Branch, rf.inode.ino, writable, onCoW)
	if err != nil {
		return nil, false, diskVolumeError("open regular-file data", err)
	}
	if cloned {
		rf.noteDiskLayoutChange()
	}
	rf.diskIOFile = file
	rf.setDiskIOObjectLocked(meta.Object)
	rf.diskIOWritable = writable
	// A live fork that seals the object makes the descriptor stale by the
	// generation, without visiting the file.
	rf.diskIOGeneration = generation
	fdbudget.Opened(&rf.diskIOEntry, rf, int(file.Fd()))
	return file, cloned, nil
}

// diskIOCurrentLocked reports whether the I/O cache's descriptor, if open, is
// of the object that the file has, for its branch: no copy of the object, and
// no live fork's seal, has made it stale since it was opened.
//
// Preconditions: rf.diskIOMu is locked for reading at least.
func (rf *regularFile) diskIOCurrentLocked() bool {
	return !rf.diskIOStale.Load() && rf.diskIOGeneration == rf.inode.fs.diskIOGeneration.Load()
}

// cutDiskTailLocked makes the object of the file's I/O descriptor, file,
// hold nothing past size, the file's size, before the file grows over it. A
// sandbox that died after writing past the size the volume had recorded
// leaves the object longer than its file, and the file, grown again by a
// write past its end, a truncation or an allocation, showed those bytes
// where Linux shows zeros. The file looks at each object once: what the
// Sentry writes, truncates and allocates keeps it within the file's size.
// An allocation that keeps the size leaves the object's size too.
//
// Preconditions: rf.inode.mu and rf.diskIOMu are locked; file is the I/O
// descriptor, writable.
func (rf *regularFile) cutDiskTailLocked(file *os.File, size uint64) error {
	if rf.diskTailCut == rf.diskIOObject {
		return nil
	}
	info, err := file.Stat()
	if err != nil {
		return diskVolumeError("stat regular-file data", err)
	}
	if info.Size() > int64(size) {
		if err := file.Truncate(int64(size)); err != nil {
			return diskVolumeError("cut regular-file data past its size", err)
		}
	}
	rf.diskTailCut = rf.diskIOObject
	return nil
}

// cutDiskTailForResizeLocked is cutDiskTailLocked before a truncation or an
// allocation grows the file to more than size: it opens the file's object
// for writing first, which copies the object if the file shares it.
//
// Preconditions: rf.inode.mu, rf.mapsMu and rf.diskIOMu are locked.
func (rf *regularFile) cutDiskTailForResizeLocked(size uint64) error {
	if rf.diskIOFile != nil && rf.diskIOWritable && rf.diskIOCurrentLocked() && rf.diskTailCut == rf.diskIOObject {
		return nil
	}
	file, cloned, err := rf.openDiskIOLocked(true, nil)
	if err != nil {
		return err
	}
	if cloned {
		// The file's translations map the object that it had.
		rf.resetDiskMapLocked(memmap.InvalidateOpts{})
	}
	return rf.cutDiskTailLocked(file, size)
}

// Preconditions: rf.diskIOMu is locked.
func (rf *regularFile) invalidateDiskIOLocked() {
	if rf.diskIOFile != nil {
		_ = rf.diskIOFile.Close()
		rf.diskIOFile = nil
		fdbudget.Closed(&rf.diskIOEntry)
	}
	rf.setDiskIOObjectLocked("")
	rf.diskIOWritable = false
}

// CloseIdleFD implements fdbudget.Holder.CloseIdleFD for the descriptor of
// the I/O cache, unless a read or write is using it. It leaves the cache's
// object in the file's index (see setDiskIOObjectLocked), whose lock it may
// not wait for: an invalidation of the object finds no descriptor to close,
// and the next open updates the index.
func (rf *regularFile) CloseIdleFD() bool {
	if !rf.diskIOMu.TryLock() {
		return false
	}
	defer rf.diskIOMu.Unlock()
	if rf.diskIOFile != nil {
		_ = rf.diskIOFile.Close()
		rf.diskIOFile = nil
		rf.diskIOWritable = false
	}
	return true
}

func (rf *regularFile) invalidateDiskIO() {
	rf.diskIOMu.Lock()
	rf.invalidateDiskIOLocked()
	rf.diskIOMu.Unlock()
}

// ensureDiskData materializes a remotely inherited whole-file object before
// any runtime cache can open it. Materialization is
// deliberately outside mapsMu and diskIOMu: repository callbacks acquire
// those locks to invalidate caches in every branch sharing the repository.
func (rf *regularFile) ensureDiskData() error {
	if rf.inode.fs.diskVolume == nil || rf.diskDataLocal.Load() {
		return nil
	}
	size := int64(rf.size.Load())
	if err := diskVolumeError("materialize file", rf.inode.fs.diskVolume.Repository.EnsureDataRange(
		rf.inode.fs.diskVolume.Branch, rf.inode.ino, 0, size)); err != nil {
		return err
	}
	rf.noteDiskLayoutChange()
	rf.diskDataLocal.Store(true)
	return nil
}

// markDiskMetadataDirty defers repository metadata publication. The flag is
// atomic because atime may be updated by concurrent readers without inode.mu.
func (rf *regularFile) markDiskMetadataDirty() {
	if rf.inode.fs.diskVolume != nil {
		rf.inode.fs.markDiskFileDirty(rf)
	}
}

// markDiskMetadataDirtyLocked is the write-side spelling used when inode.mu is
// already held.
func (rf *regularFile) markDiskMetadataDirtyLocked() {
	rf.markDiskMetadataDirty()
}

// noteDiskLayoutChange records a change to the file's size or volume object,
// which fdatasync(2) must make durable with the volume's metadata. It is
// called once the volume has the change, or, with inode.mu held, once the
// file's coalesced metadata does. A synchronization reads the count before it
// publishes the file's metadata and syncs the volume's, so the changes counted
// before it are durable after it, and one counted after it makes the next
// fdatasync sync the volume's metadata again.
func (rf *regularFile) noteDiskLayoutChange() {
	rf.diskLayoutChanges.Add(1)
}

// diskLayoutIsDurableLocked returns whether the volume durably holds the
// file's size and object, so that fdatasync(2) need only make its bytes
// durable.
//
// Preconditions: rf.inode.mu is locked.
func (rf *regularFile) diskLayoutIsDurableLocked() bool {
	return rf.diskLayoutDurable == rf.diskLayoutChanges.Load()+1
}

// flushDiskMetadataLocked publishes coalesced write metadata.
//
// Preconditions: rf.inode.mu is locked.
func (rf *regularFile) flushDiskMetadataLocked() error {
	return diskVolumeError("publish written inode metadata", rf.flushDiskMetadataRawLocked())
}

// flushDiskMetadataRawLocked preserves repository diagnostics for lifecycle
// operations that are not guest syscall boundaries.
//
// Preconditions: rf.inode.mu is locked.
func (rf *regularFile) flushDiskMetadataRawLocked() error {
	if rf.inode.fs.diskVolume == nil {
		return nil
	}
	generation := rf.diskMetadataDirty.Load()
	if generation == 0 {
		return nil
	}
	if err := rf.inode.fs.persistDiskWriteMetadataRaw(&rf.inode); err != nil && !diskInodeReaped(&rf.inode, err) {
		return err
	}
	rf.inode.fs.finishDiskFileMetadata(rf, generation)
	return nil
}

func (rf *regularFile) flushDiskMetadata() error {
	rf.inode.mu.Lock()
	defer rf.inode.mu.Unlock()
	return rf.flushDiskMetadataLocked()
}

func (rf *regularFile) flushDiskMetadataRaw() error {
	if rf.diskMetadataDirty.Load() == 0 {
		return nil
	}
	rf.inode.mu.Lock()
	defer rf.inode.mu.Unlock()
	return rf.flushDiskMetadataRawLocked()
}

// copyOnWriteLocked gives rf private backing for shared pages in mr.
//
// Preconditions:
//   - rf.dataMu is locked for writing.
//   - mr is page-aligned.
func (rf *regularFile) copyOnWriteLocked(ctx context.Context, mr memmap.MappableRange) error {
	if rf.cow == nil {
		return nil
	}
	memCgID := pgalloc.MemoryCgroupIDFromContext(ctx)
	for cowSeg := rf.cow.LowerBoundSegment(mr.Start); cowSeg.Ok() && cowSeg.Start() < mr.End; {
		// LowerBoundSegment may return the segment immediately preceding mr
		// when that segment ends exactly at mr.Start. It is adjacent, not an
		// overlapping CoW range, and must not reach MemoryFile.Allocate with a
		// zero length.
		if cowSeg.End() <= mr.Start {
			cowSeg = cowSeg.NextSegment()
			continue
		}
		cowRange := cowSeg.Range().Intersect(mr)
		dataSeg := rf.dataSet().FindSegment(cowRange.Start)
		if !dataSeg.Ok() {
			return fmt.Errorf("tmpfs live-fork CoW range %v has no data segment", cowRange)
		}
		// The two sets map the same pages, but need not split them at the
		// same offsets: data may hold as two segments what CoW merged into
		// one, as a fork's rehydrated child's did. Copy what this data
		// segment holds; the CoW range's rest is the next iteration's.
		cowRange = cowRange.Intersect(dataSeg.Range())
		cowSeg = rf.cow.Isolate(cowSeg, cowRange)
		dataSeg = rf.data.Isolate(dataSeg, cowRange)
		oldRange := dataSeg.FileRange()
		newRange, err := rf.inode.fs.mf.Allocate(cowRange.Length(), pgalloc.AllocOpts{
			Kind:    rf.memoryUsageKind,
			MemCgID: memCgID,
			Mode:    pgalloc.AllocateAndWritePopulate,
			Huge:    rf.huge && hostarch.IsHugePageAligned(cowRange.Start) && hostarch.IsHugePageAligned(cowRange.End),
			Limited: pgalloc.IsLimited(ctx),
		})
		if err != nil {
			return err
		}
		mappings, mappingLease, err := memmap.MapInternalBatchWithLease(rf.inode.fs.mf, []memmap.InternalMappingRequest{
			{Range: oldRange, Access: hostarch.Read},
			{Range: newRange, Access: hostarch.Write},
		})
		if err != nil {
			rf.inode.fs.mf.DecRef(newRange)
			return err
		}
		oldIMS, newIMS := mappings[0], mappings[1]
		n, copyErr := safemem.CopySeq(newIMS, oldIMS)
		if mappingLease != nil {
			mappingLease.Release()
		}
		if copyErr != nil || n != cowRange.Length() {
			rf.inode.fs.mf.DecRef(newRange)
			if copyErr != nil {
				return copyErr
			}
			return io.ErrUnexpectedEOF
		}
		dataSeg.SetValue(newRange.Start)
		rf.inode.fs.mf.DecRef(oldRange)
		gap := rf.cow.Remove(cowSeg)
		// Removing the final CoW segment empties the set and returns a
		// terminal gap. Calling NextSegment on that gap dereferences a nil
		// set node. There cannot be more work when the set is empty.
		if !gap.Ok() {
			break
		}
		cowSeg = gap.NextSegment()
	}
	if rf.cow.IsEmpty() {
		rf.cow = nil
	}
	return nil
}

// newUnlinkedRegularFileDescription creates a regular file on the tmpfs
// filesystem represented by mount and returns an FD representing that file.
// The new file is not reachable by path traversal from any other file.
//
// newUnlinkedRegularFileDescription is analogous to Linux's
// mm/shmem.c:__shmem_file_setup().
//
// Preconditions: mount must be a tmpfs mount.
func newUnlinkedRegularFileDescription(ctx context.Context, creds *auth.Credentials, mount *vfs.Mount, name string) (*regularFileFD, error) {
	fs, ok := mount.Filesystem().Impl().(*filesystem)
	if !ok {
		panic("tmpfs.newUnlinkedRegularFileDescription() called with non-tmpfs mount")
	}

	inode, err := fs.newRegularFile(creds.FilesystemKUID, creds.FilesystemKGID, 0777, nil /* parentDir */)
	if err != nil {
		return nil, err
	}
	inode.impl.(*regularFile).initiallyUnlinked = true
	d := fs.newDentry(inode)
	defer d.DecRef(ctx)
	d.name = name

	fd := &regularFileFD{}
	fd.Init(&inode.locks)
	flags := uint32(linux.O_RDWR)
	if err := fd.vfsfd.Init(fd, flags, creds, mount, &d.vfsd, &vfs.FileDescriptionOptions{}); err != nil {
		return nil, err
	}
	return fd, nil
}

// NewZeroFile creates a new regular file and file description as for
// mmap(MAP_SHARED | MAP_ANONYMOUS). The file has the given size and is
// initially (implicitly) filled with zeroes.
//
// Preconditions: mount must be a tmpfs mount.
func NewZeroFile(ctx context.Context, creds *auth.Credentials, mount *vfs.Mount, size uint64) (*vfs.FileDescription, error) {
	// Compare mm/shmem.c:shmem_zero_setup().
	fd, err := newUnlinkedRegularFileDescription(ctx, creds, mount, "dev/zero")
	if err != nil {
		return nil, err
	}
	rf := fd.inode().impl.(*regularFile)
	rf.memoryUsageKind = usage.Anonymous
	rf.huge = true
	rf.size.Store(size)
	return &fd.vfsfd, err
}

// NewMemfd creates a new regular file and file description as for
// memfd_create.
//
// Preconditions: mount must be a tmpfs mount.
func NewMemfd(ctx context.Context, creds *auth.Credentials, mount *vfs.Mount, allowSeals bool, name string) (*vfs.FileDescription, error) {
	fd, err := newUnlinkedRegularFileDescription(ctx, creds, mount, name)
	if err != nil {
		return nil, err
	}
	countFile(ctx)
	rf := fd.inode().impl.(*regularFile)
	rf.memfd = true
	if allowSeals {
		rf.seals = 0
	}
	return &fd.vfsfd, nil
}

// truncate grows or shrinks the file to the given size, for open(2) with
// O_TRUNC. It unconditionally updates mtime and ctime.
func (rf *regularFile) truncate(newSize uint64) error {
	rf.inode.mu.Lock()
	defer rf.inode.mu.Unlock()
	if err := rf.truncateNoTimeUpdateLocked(newSize); err != nil {
		return err
	}
	rf.inode.touchCMtimeLocked()
	// A disk volume has the new size already. The times wait for the file's
	// coalesced metadata, as a write's do: the file description being opened
	// publishes them when it is closed or synced, and a live fork or a
	// checkpoint before that does (see flushDiskWriteMetadataRaw). They took
	// a repository operation of their own, one in three of an open(O_TRUNC),
	// write and close.
	rf.markDiskMetadataDirtyLocked()
	return nil
}

// Preconditions:
//   - rf.inode.mu must be held.
//   - rf.dataMu must be locked for writing.
//   - newSize > rf.size.
func (rf *regularFile) growLocked(newSize uint64) error {
	// Can we grow the file?
	if rf.seals&linux.F_SEAL_GROW != 0 {
		return linuxerr.EPERM
	}
	rf.size.Store(newSize)
	return nil
}

// truncateNoTimeUpdateLocked grows or shrinks the file to the given size.
// Callers are responsible for updating timestamps.
//
// Preconditions: rf.inode.mu must be held.
func (rf *regularFile) truncateNoTimeUpdateLocked(newSize uint64) error {
	oldSize := rf.size.RacyLoad()
	if newSize == oldSize {
		// Nothing to do.
		return nil
	}
	if rf.inode.fs.diskVolume != nil {
		if err := rf.ensureDiskData(); err != nil {
			return err
		}
		if newSize > oldSize {
			if rf.seals&linux.F_SEAL_GROW != 0 {
				return linuxerr.EPERM
			}
		} else if rf.seals&linux.F_SEAL_SHRINK != 0 {
			return linuxerr.EPERM
		}
		rf.mapsMu.Lock()
		rf.diskIOMu.Lock()
		var (
			cloned bool
			err    error
		)
		if newSize > oldSize {
			err = rf.cutDiskTailForResizeLocked(oldSize)
		}
		if err == nil {
			cloned, err = rf.inode.fs.diskVolume.Repository.TruncateWithCoW(
				rf.inode.fs.diskVolume.Branch, rf.inode.ino, int64(newSize), func() {
					rf.invalidateDiskIOLocked()
				})
		}
		rf.diskIOMu.Unlock()
		if err != nil {
			rf.mapsMu.Unlock()
			return diskVolumeError("truncate", err)
		}
		rf.size.Store(newSize)
		rf.noteDiskLayoutChange()
		// The object ends at the new size: zeros written past the old one
		// are cut off it, or hold the file's bytes. A file that its program
		// empties, as a log that it recycles, grows anew.
		rf.forgetDiskAheadLocked()
		rf.diskAheadChunk = 0
		if newSize > oldSize {
			rf.noteDiskBlocksChange()
		} else if newSize == 0 {
			rf.noteDiskBlocksEmpty()
		}
		rf.inode.fs.adjustDiskBytes(oldSize, newSize)
		if cloned {
			// The file's translations map the object that it had.
			rf.resetDiskMapLocked(memmap.InvalidateOpts{})
		}
		if newSize < oldSize {
			rf.mappingSet().Invalidate(memmap.MappableRange{offsetPageEnd(int64(newSize)), offsetPageEnd(int64(oldSize))}, memmap.InvalidateOpts{InvalidatePrivate: true})
		}
		rf.mapsMu.Unlock()
		return nil
	}

	// Need to hold inode.mu and dataMu while modifying size.
	rf.dataMu.Lock()
	if newSize > oldSize {
		err := rf.growLocked(newSize)
		rf.dataMu.Unlock()
		return err
	}

	// We are shrinking the file. First check if this is allowed.
	if rf.seals&linux.F_SEAL_SHRINK != 0 {
		rf.dataMu.Unlock()
		return linuxerr.EPERM
	}
	if newSize&uint64(hostarch.PageSize-1) != 0 {
		pageStart := uint64(hostarch.PageRoundDown(newSize))
		if err := rf.copyOnWriteLocked(context.Background(), memmap.MappableRange{Start: pageStart, End: pageStart + hostarch.PageSize}); err != nil {
			rf.dataMu.Unlock()
			return err
		}
	}

	rf.size.Store(newSize)
	rf.dataMu.Unlock()

	// Invalidate past translations of truncated pages.
	oldpgend := offsetPageEnd(int64(oldSize))
	newpgend := offsetPageEnd(int64(newSize))
	if newpgend < oldpgend {
		rf.mapsMu.Lock()
		rf.mappingSet().Invalidate(memmap.MappableRange{newpgend, oldpgend}, memmap.InvalidateOpts{
			// Compare Linux's mm/shmem.c:shmem_setattr() =>
			// mm/memory.c:unmap_mapping_range(evencows=1).
			InvalidatePrivate: true,
		})
		rf.mapsMu.Unlock()
	}

	// We are now guaranteed that there are no translations of truncated pages,
	// and can remove them.
	rf.dataMu.Lock()
	if rf.cow != nil {
		rf.cow.RemoveRange(memmap.MappableRange{newpgend, oldpgend})
		if rf.cow.IsEmpty() {
			rf.cow = nil
		}
	}
	var decPages uint64
	if rf.data != nil {
		decPages = rf.data.Truncate(newSize, rf.inode.fs.mf)
		rf.dropEmptyDataLocked()
	}
	rf.subDataPagesLocked(decPages)
	rf.dataMu.Unlock()
	rf.inode.fs.unaccountPages(decPages)
	return nil
}

// ValidateLiveForkMapping implements memmap.LiveForkMappingValidator. A tmpfs
// file's contents are the Sentry's memory, which a live fork clones with the
// filesystem, whatever the mount that shows the file: devtmpfs is a tmpfs,
// and Android, for one, maps its system properties from /dev/__properties__.
func (rf *regularFile) ValidateLiveForkMapping() error {
	return nil
}

// addMappingLocked adds a mapping to rf.mappings, which it first makes if
// nothing maps the file.
//
// Preconditions: rf.mapsMu is locked.
func (rf *regularFile) addMappingLocked(ms memmap.MappingSpace, ar hostarch.AddrRange, offset uint64, writable bool) {
	if rf.mappings == nil {
		rf.mappings = &memmap.MappingSet{}
	}
	rf.mappings.AddMapping(ms, ar, offset, writable)
}

// AddMapping implements memmap.Mappable.AddMapping.
func (rf *regularFile) AddMapping(ctx context.Context, ms memmap.MappingSpace, ar hostarch.AddrRange, offset uint64, writable bool) error {
	rf.mapsMu.Lock()
	defer rf.mapsMu.Unlock()
	if rf.inode.fs.diskVolume != nil {
		rf.addMappingLocked(ms, ar, offset, writable)
		rf.inode.fs.markDiskForkFile(rf)
		if !writable {
			return nil
		}
		rf.diskMappedWrites.Store(true)
		rf.diskMapMu.Lock()
		pagesBefore := rf.writableMappingPages
		rf.writableMappingPages += uint64(ar.Length() / hostarch.PageSize)
		if rf.writableMappingPages < pagesBefore {
			panic(fmt.Sprintf("Overflow while mapping potentially writable pages pointing to a tmpfs file. Before %v, after %v", pagesBefore, rf.writableMappingPages))
		}
		// The file's translations may map its sealed object, which a write
		// copies first, if it has no mapping of the branch's object (a fork's
		// child takes its parent's translations): the mapping writes the
		// copy, which they must map.
		reset := pagesBefore == 0 && (rf.diskMap == nil || rf.diskMap.shared.Load())
		if reset {
			rf.releaseDiskMapLocked()
		}
		rf.diskMapMu.Unlock()
		if reset {
			rf.mappingSet().InvalidateAll(memmap.InvalidateOpts{})
		}
		return nil
	}
	rf.dataMu.RLock()
	defer rf.dataMu.RUnlock()

	// Reject writable mapping if F_SEAL_WRITE is set.
	if rf.seals&linux.F_SEAL_WRITE != 0 && writable {
		return linuxerr.EPERM
	}

	rf.addMappingLocked(ms, ar, offset, writable)
	if writable {
		pagesBefore := rf.writableMappingPages

		// ar is guaranteed to be page aligned per memmap.Mappable.
		rf.writableMappingPages += uint64(ar.Length() >> hostarch.PageShift)

		if rf.writableMappingPages < pagesBefore {
			panic(fmt.Sprintf("Overflow while mapping potentially writable pages pointing to a tmpfs file. Before %v, after %v", pagesBefore, rf.writableMappingPages))
		}
	}

	return nil
}

// RemoveMapping implements memmap.Mappable.RemoveMapping.
func (rf *regularFile) RemoveMapping(ctx context.Context, ms memmap.MappingSpace, ar hostarch.AddrRange, offset uint64, writable bool) {
	rf.mapsMu.Lock()
	defer rf.mapsMu.Unlock()

	// Removing a mapping that AddMapping did not add panics, as
	// MappingSet.RemoveMapping does.
	rf.mappings.RemoveMapping(ms, ar, offset, writable)
	if rf.mappings.IsEmpty() {
		rf.mappings = nil
	}
	if rf.inode.fs.diskVolume != nil {
		if writable {
			// The mapping may have written since a sync took the file.
			rf.diskMappedWrites.Store(true)
			rf.diskMapMu.Lock()
			pagesBefore := rf.writableMappingPages
			rf.writableMappingPages -= uint64(ar.Length() / hostarch.PageSize)
			if rf.writableMappingPages > pagesBefore {
				panic(fmt.Sprintf("Underflow while unmapping potentially writable pages pointing to a tmpfs file. Before %v, after %v", pagesBefore, rf.writableMappingPages))
			}
			rf.diskMapMu.Unlock()
		}
		return
	}

	if writable {
		pagesBefore := rf.writableMappingPages

		// ar is guaranteed to be page aligned per memmap.Mappable.
		rf.writableMappingPages -= uint64(ar.Length() >> hostarch.PageShift)

		if rf.writableMappingPages > pagesBefore {
			panic(fmt.Sprintf("Underflow while unmapping potentially writable pages pointing to a tmpfs file. Before %v, after %v", pagesBefore, rf.writableMappingPages))
		}
	}
}

// CopyMapping implements memmap.Mappable.CopyMapping.
func (rf *regularFile) CopyMapping(ctx context.Context, ms memmap.MappingSpace, srcAR, dstAR hostarch.AddrRange, offset uint64, writable bool) error {
	return rf.AddMapping(ctx, ms, dstAR, offset, writable)
}

// Translate implements memmap.Mappable.Translate.
func (rf *regularFile) Translate(ctx context.Context, required, optional memmap.MappableRange, at hostarch.AccessType) ([]memmap.Translation, error) {
	if rf.inode.fs.diskVolume != nil {
		if err := rf.ensureDiskData(); err != nil {
			return nil, &memmap.BusError{err}
		}
		pgend := offsetPageEnd(int64(rf.size.Load()))
		if required.Start >= pgend {
			return nil, &memmap.BusError{io.EOF}
		}
		if optional.End > pgend {
			optional.End = pgend
		}
		if required.End > pgend {
			required.End = pgend
		}
		// Translate cannot invalidate translations, under the
		// MemoryManager's locks: it takes no lock that a change of the
		// file's object holds while it does (see diskMap).
		rf.diskMapMu.Lock()
		defer rf.diskMapMu.Unlock()
		m, perms, err := rf.diskTranslationLocked(at.Write)
		if err != nil {
			return nil, &memmap.BusError{err}
		}
		return []memmap.Translation{{
			Source: optional,
			File:   m,
			Offset: optional.Start,
			Perms:  perms,
		}}, nil
	}
	memCgID := pgalloc.MemoryCgroupIDFromContext(ctx)
	mayHuge := rf.huge && rf.inode.fs.mf.HugepagesEnabled()

	// Constrain allocation to required, rounded to the nearest
	// faultAroundAlignment.
	faultAroundAlignment := uint64(64 << 10) // 64 KB, matches Linux's default fault_around_pages
	if mayHuge {
		faultAroundAlignment = hostarch.HugePageSize
	}
	faultAroundMask := faultAroundAlignment - 1
	fillRange := memmap.MappableRange{
		Start: required.Start &^ faultAroundMask,
		End:   required.End,
	}
	if fillEnd := (required.End + faultAroundMask) &^ faultAroundMask; fillRange.End < fillEnd { // no overflow
		fillRange.End = fillEnd
	}

	rf.dataMu.Lock()
	defer rf.dataMu.Unlock()

	// Constrain both allocation and translation to f.attr.Size (rounded up) to
	// avoid pages that may be concurrently truncated.
	pgend := offsetPageEnd(int64(rf.size.RacyLoad()))
	var beyondEOF bool
	if required.End > pgend {
		if required.Start >= pgend {
			return nil, &memmap.BusError{io.EOF}
		}
		beyondEOF = true
		required.End = pgend
	}
	if fillRange.End > pgend {
		fillRange.End = pgend
	}
	if optional.End > pgend {
		optional.End = pgend
	}

	// Detach required mapped pages on their first post-fork fault. Translate
	// cannot invalidate other MappingSpaces while called under MM fault locks,
	// so detaching on first access (including reads) ensures that no stale
	// translation exists within this branch when a later shared write occurs.
	if err := rf.copyOnWriteLocked(ctx, required); err != nil {
		return nil, &memmap.BusError{err}
	}

	pagesToFill := rf.dataSet().PagesToFill(required, fillRange)
	if !rf.inode.fs.accountPages(pagesToFill) {
		// If we can not accommodate pagesToFill pages, then retry with just
		// the required range. Because fillRange may be larger than required.
		// Only error out if even the required range can not be allocated for.
		pagesToFill = rf.dataSet().PagesToFill(required, required)
		if !rf.inode.fs.accountPages(pagesToFill) {
			return nil, &memmap.BusError{linuxerr.ENOSPC}
		}
		fillRange = required
	}
	// The first access to any page of a huge page commits all of it, so when
	// the fill is whole huge pages that each contain part of required, the
	// application commits every page of the fill as soon as it touches it.
	// Existing pages in the range make Fill() allocate small pages instead.
	allocMode := pgalloc.AllocateUncommitted
	if mayHuge && hostarch.IsHugePageAligned(fillRange.Start) && hostarch.IsHugePageAligned(fillRange.End) && pagesToFill<<hostarch.PageShift == fillRange.Length() {
		allocMode = pgalloc.AllocateCallerIndirectCommit
	}
	data := rf.dataSetForWrite()
	pagesAlloced, cerr := data.Fill(ctx, required, fillRange, rf.size.RacyLoad(), rf.inode.fs.mf, pgalloc.AllocOpts{
		Kind:       rf.memoryUsageKind,
		MemCgID:    memCgID,
		Mode:       allocMode,
		Huge:       mayHuge,
		Populating: pgalloc.IsPopulating(ctx),
		Limited:    pgalloc.IsLimited(ctx),
	}, nil)
	// rf.data.Fill() may fail mid-way. We still want to account any pages that
	// were allocated, irrespective of an error.
	rf.inode.fs.adjustPageAcct(pagesToFill, pagesAlloced)
	rf.addDataPagesLocked(pagesAlloced)

	// translateRange bounds how far Translate extends the returned translation
	// over pages that are *already* present, beyond the allocation-bounded
	// fillRange. Extending a translation over present pages does not allocate,
	// so it can use a much larger window than fillRange without affecting tmpfs
	// size accounting. Under gVisor each translation becomes a pma that requires
	// establishing a host AddressSpace mapping (platform.AddressSpace.MapFile),
	// so returning larger translations substantially reduces the number of such
	// mappings (and faults) during sequential access of large mmap'd files and
	// /dev/shm segments.
	const maxTranslateBytes = 2 << 20 // 2 MiB
	translateRange := maxOptionalRange(required, optional, maxTranslateBytes)
	if rf.cow != nil {
		// Do not speculatively translate pages that have not detached yet.
		translateRange = required
	}

	var ts []memmap.Translation
	var translatedEnd uint64
	for seg := data.FindSegment(required.Start); seg.Ok() && seg.Start() < required.End; seg, _ = seg.NextNonEmpty() {
		segMR := seg.Range().Intersect(translateRange)
		ts = append(ts, memmap.Translation{
			Source: segMR,
			File:   rf.inode.fs.mf,
			Offset: seg.FileRangeOf(segMR).Start,
			Perms:  hostarch.AnyAccess,
		})
		translatedEnd = segMR.End
	}

	// Don't return the error returned by f.data.Fill if it occurred outside of
	// required.
	if translatedEnd < required.End && cerr != nil {
		return ts, &memmap.BusError{cerr}
	}
	if beyondEOF {
		return ts, &memmap.BusError{io.EOF}
	}
	return ts, nil
}

// maxOptionalRange returns the largest subrange of optional that contains
// required and is at most maxBytes long, or required itself if it already
// exceeds maxBytes. It is used to bound how far Translate fills/translates
// ahead of required. This applies the same logic as gofer.maxFillRange().
//
// Preconditions: optional.IsSupersetOf(required).
func maxOptionalRange(required, optional memmap.MappableRange, maxBytes uint64) memmap.MappableRange {
	if required.Length() >= maxBytes {
		return required
	}
	if optional.Length() <= maxBytes {
		return optional
	}
	optional.Start = required.Start
	if optional.Length() <= maxBytes {
		return optional
	}
	optional.End = optional.Start + maxBytes
	return optional
}

// MayUseHugepages implements memmap.Mappable.MayUseHugepages.
func (rf *regularFile) MayUseHugepages() bool {
	return rf.huge && rf.inode.fs.mf.HugepagesEnabled()
}

// InvalidateUnsavable implements memmap.Mappable.InvalidateUnsavable.
func (*regularFile) InvalidateUnsavable(context.Context) error {
	return nil
}

// +stateify savable
type regularFileFD struct {
	fileDescription

	// off is the file offset. off is accessed using atomic memory operations.
	// offMu serializes operations that may mutate off.
	off   int64
	offMu sync.Mutex `state:"nosave"`

	// diskGrew is set when a write through the description grows its file,
	// a file of a TTC volume, from diskGrewFrom, and cleared by the
	// description's next sync of the file, which diskGrowthSyncs counts, up
	// to diskAheadSyncs (see writeDiskAheadLocked). They are protected by
	// the file's inode.mu.
	diskGrew        bool   `state:"nosave"`
	diskGrewFrom    uint64 `state:"nosave"`
	diskGrowthSyncs uint8  `state:"nosave"`

	// filledAhead spans what a write or fallocate(2) through the description
	// filled of its file before it restarted (see reserveFillLocked), until
	// a call through it completes. The description's release gives back
	// what of it lies past the file's end: a call whose process the
	// family's out-of-memory killer killed before it restarted would
	// otherwise leave it there, where Linux's fallocate gives back what a
	// fatal signal interrupts. It is protected by the file's inode.mu.
	filledAhead memmap.MappableRange `state:"nosave"`
}

// Release implements vfs.FileDescriptionImpl.Release.
func (fd *regularFileFD) Release(ctx context.Context) {
	f := fd.inode().impl.(*regularFile)
	if err := f.flushDiskMetadata(); err != nil {
		ctx.Warningf("flushing TTC volume inode %d on release: %v", fd.inode().ino, err)
	}
	if f.diskAheadEnd.Load() != 0 {
		f.inode.mu.Lock()
		if f.diskAheadOwner == fd {
			f.trimDiskAheadLocked()
		}
		f.inode.mu.Unlock()
	}
	if fd.filledAhead.Length() != 0 {
		f.inode.mu.Lock()
		f.dropFilledAheadLocked(ctx, fd.filledAhead)
		fd.filledAhead = memmap.MappableRange{}
		f.inode.mu.Unlock()
	}
	// The host descriptor of the file's data stays for the next open, which
	// opening it again cost dozens of microseconds: the descriptor budget
	// closes it when it goes idle as others are needed (see CloseIdleFD), and
	// the inode's release closes it too.
}

// OnClose publishes coalesced inode metadata while allowing close(2) to
// report a persistence error to the application.
func (fd *regularFileFD) OnClose(context.Context) error {
	return fd.inode().impl.(*regularFile).flushDiskMetadata()
}

// Sync synchronizes data before publishing the size and timestamps that make
// those bytes reachable after restart.
func (fd *regularFileFD) Sync(ctx context.Context, opts vfs.SyncOptions) error {
	f := fd.inode().impl.(*regularFile)
	if f.inode.fs.diskVolume == nil {
		return nil
	}
	f.inode.mu.Lock()
	defer f.inode.mu.Unlock()
	if from, ahead := fd.takeDiskGrowthLocked(); ahead {
		f.diskIOMu.RLock()
		if file := f.diskIOFile; file != nil && f.diskIOWritable && f.diskIOCurrentLocked() {
			f.writeDiskAheadLocked(fd, file, from)
		}
		f.diskIOMu.RUnlock()
	}
	if err := f.inode.fs.diskVolume.Repository.SyncData(f.inode.fs.diskVolume.Branch, f.inode.ino); err != nil {
		// Sync failures are never an expected pathname-control-flow result. Keep
		// the repository cause even when it maps to a familiar errno such as
		// ENOENT or EINVAL; applications such as SQLite collapse all of these to
		// SQLITE_IOERR_FSYNC, which otherwise conceals lifecycle races.
		reportDiskVolumeFailure("sync regular-file data", err)
		return diskVolumeError("sync regular-file data", err)
	}
	if opts.DataOnly && f.diskLayoutIsDurableLocked() {
		// As Linux's fdatasync(2), which skips metadata that reading the
		// data back does not need, such as timestamps: they stay coalesced
		// until the file's next fsync, close or flush.
		return nil
	}
	changes := f.diskLayoutChanges.Load()
	if err := f.flushDiskMetadataLocked(); err != nil {
		return err
	}
	// What a chmod(2), chown(2) or utimes(2) set, unless the file's write
	// metadata above carried it; fdatasync(2) promises none of it.
	if !opts.DataOnly {
		if err := f.inode.fs.flushDiskInodeMetadataLocked(&f.inode); err != nil {
			return err
		}
	}
	// This file's metadata and names, not the repository's every dirty
	// object: fsync(2) promises this file, and sync(2) is the call that
	// promises everything. They may be durable already.
	if err := waitOutHandoff(ctx, func() error {
		return f.inode.fs.diskVolume.Repository.SyncInodeMetadata(f.inode.fs.diskVolume.Branch, f.inode.ino)
	}); err != nil {
		if linuxerr.Equals(linuxerr.ERESTARTNOINTR, err) {
			return err
		}
		reportDiskVolumeFailure("sync filesystem metadata", err)
		return diskVolumeError("sync filesystem metadata", err)
	}
	f.diskLayoutDurable = changes + 1
	return nil
}

// allocate implements Allocate. As Linux's mm/shmem.c:shmem_fallocate(), it
// allocates the range, growing the file to its end unless mode has
// FALLOC_FL_KEEP_SIZE, or with FALLOC_FL_PUNCH_HOLE gives up the range's data
// (see punchHoleLocked). If limited, the pages it fills beyond the room that
// reserveFillLocked reserves are limited (see pgalloc.AllocOpts.Limited).
func (fd *regularFileFD) allocate(ctx context.Context, mode, offset, length uint64, limited bool) error {
	if mode&^uint64(linux.FALLOC_FL_KEEP_SIZE|linux.FALLOC_FL_PUNCH_HOLE) != 0 || mode == linux.FALLOC_FL_PUNCH_HOLE {
		return linuxerr.EOPNOTSUPP
	}
	keepSize := mode&linux.FALLOC_FL_KEEP_SIZE != 0
	f := fd.inode().impl.(*regularFile)

	// To be consistent with Linux, inode.mu must be locked throughout.
	f.inode.mu.Lock()
	defer f.inode.mu.Unlock()
	end := offset + length
	if end < offset {
		return linuxerr.EFBIG
	}
	if mode&linux.FALLOC_FL_PUNCH_HOLE != 0 {
		return f.punchHoleLocked(ctx, offset, end)
	}
	f.dataMu.RLock()
	growSealed := f.seals&linux.F_SEAL_GROW != 0 && end > f.size.Load()
	f.dataMu.RUnlock()
	if growSealed {
		return linuxerr.EPERM
	}
	if f.inode.fs.diskVolume != nil {
		if err := f.ensureDiskData(); err != nil {
			return err
		}
		oldSize := f.size.Load()
		f.mapsMu.Lock()
		f.diskIOMu.Lock()
		var (
			cloned bool
			err    error
		)
		if !keepSize && end > oldSize {
			err = f.cutDiskTailForResizeLocked(oldSize)
		}
		if err == nil {
			cloned, err = f.inode.fs.diskVolume.Repository.AllocateWithCoW(
				f.inode.fs.diskVolume.Branch, f.inode.ino, int64(offset), int64(length), keepSize, func() {
					f.invalidateDiskIOLocked()
				})
		}
		f.diskIOMu.Unlock()
		if err == nil && cloned {
			// The file's translations map the object that it had.
			f.resetDiskMapLocked(memmap.InvalidateOpts{})
		}
		f.mapsMu.Unlock()
		// Even a failed allocation may have allocated some blocks.
		f.noteDiskBlocksChange()
		if err != nil {
			return diskVolumeError("allocate file range", err)
		}
		if !keepSize && end > f.size.Load() {
			// An allocation leaves zeros written past the old size (see
			// writeDiskAheadLocked): fallocate(2) shrinks no file.
			f.size.Store(end)
		}
		f.inode.fs.adjustDiskBytes(oldSize, f.size.Load())
		f.inode.touchCMtimeLocked()
		err = f.inode.fs.persistDiskMetadata(&f.inode)
		// Allocated blocks are what reads of them need, as a size is.
		f.noteDiskLayoutChange()
		return err
	}
	memCgID := pgalloc.MemoryCgroupIDFromContext(ctx)
	pgEnd, ok := hostarch.PageRoundUp(end)
	if !ok {
		return linuxerr.EFBIG
	}
	fillRange := memmap.MappableRange{Start: hostarch.PageRoundDown(offset), End: pgEnd}
	r, ok := fd.reserveFillLocked(ctx, fillRange, false /* write */)
	if !ok {
		return linuxerr.ERESTARTNOINTR
	}
	defer r.Release()
	fillCtx := ctx
	if limited && r.Bytes() == 0 {
		fillCtx = context.WithValue(ctx, pgalloc.CtxLimited, true)
	}
	// Allocate in chunks for the following reasons:
	// 1. Size limit may permit really large fallocate, which can take a long
	//    time to execute on the host. This can cause watchdog to timeout and
	//    crash the system. Watchdog needs petting.
	// 2. Linux allocates folios iteratively while checking for interrupts. In
	//    gVisor, we need to manually check for interrupts between chunks.
	const chunkSize = 4 << 30 // 4 GiB
	for curPgStart := hostarch.PageRoundDown(offset); curPgStart < pgEnd; {
		curPgEnd := pgEnd
		newSize := end
		if curPgEnd-curPgStart > chunkSize {
			curPgEnd = curPgStart + chunkSize
			newSize = curPgEnd
		}
		required := memmap.MappableRange{Start: curPgStart, End: curPgEnd}
		if err := f.allocateLocked(fillCtx, mode, newSize, required, memCgID); err != nil {
			fd.noteRefusedFillLocked(err, fillRange)
			return err
		}
		// This loop can take a long time to process, so periodically check for
		// interrupts. This also pets the watchdog.
		if ctx.Interrupted() {
			return linuxerr.EINTR
		}
		// Advance curPgStart.
		curPgStart = curPgEnd
	}
	f.inode.touchCMtimeLocked()
	return nil
}

// Preconditions:
// - rf.inode.mu is locked.
// - required must be page-aligned.
// - required.Start < newSize <= required.End.
func (rf *regularFile) allocateLocked(ctx context.Context, mode, newSize uint64, required memmap.MappableRange, memCgID uint32) error {
	rf.dataMu.Lock()
	defer rf.dataMu.Unlock()

	// We must allocate pages in the range specified by offset and length.
	// Even if newSize <= oldSize, there might not be actual memory backing this
	// range, so any gaps must be filled by calling f.data.Fill().
	// "After a successful call, subsequent writes into the range
	// specified by offset and len are guaranteed not to fail because of
	// lack of disk space."  - fallocate(2)
	pagesToFill := rf.dataSet().PagesToFill(required, required)
	if !rf.inode.fs.accountPages(pagesToFill) {
		return linuxerr.ENOSPC
	}
	// Given our definitions in pgalloc, fallocate(2) semantics imply that pages
	// in the MemoryFile must be committed, in addition to being allocated.
	allocMode := pgalloc.AllocateAndCommit
	if !rf.inode.fs.mf.IsDiskBacked() {
		// Upgrade to AllocateAndWritePopulate for memory(shmem)-backed files. We
		// take a more aggressive approach in populating pages for memory-backed
		// MemoryFiles. shmem pages are subject to swap rather than disk writeback.
		// They are not likely to be swapped before they are written to. Hence it
		// is beneficial to populate (in addition to commit) shmem pages to avoid
		// faulting page-by-page when these pages are written to in the future.
		allocMode = pgalloc.AllocateAndWritePopulate
	}
	pagesAlloced, err := rf.dataSetForWrite().Fill(ctx, required, required, newSize, rf.inode.fs.mf, pgalloc.AllocOpts{
		Kind:    rf.memoryUsageKind,
		MemCgID: memCgID,
		Mode:    allocMode,
		Huge:    rf.huge && rf.inode.fs.mf.HugepagesEnabled(),
		Limited: pgalloc.IsLimited(ctx),
	}, nil /* r */)
	// f.data.Fill() may fail mid-way. We still want to account any pages that
	// were allocated, irrespective of an error.
	rf.inode.fs.adjustPageAcct(pagesToFill, pagesAlloced)
	rf.addDataPagesLocked(pagesAlloced)
	if err != nil && err != io.EOF {
		return err
	}

	oldSize := rf.size.Load()
	if oldSize >= newSize || mode&linux.FALLOC_FL_KEEP_SIZE != 0 {
		return nil
	}
	return rf.growLocked(newSize)
}

// punchHoleLocked implements fallocate(FALLOC_FL_PUNCH_HOLE |
// FALLOC_FL_KEEP_SIZE) of [offset, end), as Linux's
// mm/shmem.c:shmem_fallocate() does: the file gives up the pages that the
// range covers whole, and the bytes that it covers of the pages at its edges
// read as zeroes; the file's size stays. Shared mappings of the file see the
// zeroes; the copies of its pages that MAP_PRIVATE mappings made stay theirs.
//
// Preconditions:
//   - rf.inode.mu is locked.
//   - offset < end.
func (rf *regularFile) punchHoleLocked(ctx context.Context, offset, end uint64) error {
	if rf.inode.fs.diskVolume != nil {
		if err := rf.ensureDiskData(); err != nil {
			return err
		}
		rf.mapsMu.Lock()
		rf.diskIOMu.Lock()
		// The volume's object is the file's data and shared mappings' pages:
		// the host frees and zeroes what they map.
		cloned, err := rf.inode.fs.diskVolume.Repository.PunchHoleWithCoW(
			rf.inode.fs.diskVolume.Branch, rf.inode.ino, int64(offset), int64(end-offset), func() {
				rf.invalidateDiskIOLocked()
			})
		rf.diskIOMu.Unlock()
		if err == nil && cloned {
			// The file's translations map the object that it had.
			rf.resetDiskMapLocked(memmap.InvalidateOpts{})
		}
		rf.mapsMu.Unlock()
		rf.noteDiskBlocksChange()
		if err != nil {
			return diskVolumeError("punch file hole", err)
		}
		if cloned {
			rf.noteDiskLayoutChange()
		}
		rf.inode.touchCMtimeLocked()
		return rf.inode.fs.persistDiskMetadata(&rf.inode)
	}

	rf.mapsMu.Lock()
	defer rf.mapsMu.Unlock()
	rf.dataMu.Lock()
	if rf.seals&linux.F_SEAL_WRITE != 0 {
		rf.dataMu.Unlock()
		return linuxerr.EPERM
	}
	// whole is the pages that the hole covers whole; the pages at its edges
	// keep the bytes outside it.
	wholeStart, _ := hostarch.PageRoundUp(offset)
	whole := memmap.MappableRange{Start: wholeStart, End: hostarch.PageRoundDown(end)}
	var edges [2]memmap.MappableRange
	if whole.Start > whole.End {
		// The hole lies within one page.
		edges[0] = memmap.MappableRange{Start: offset, End: end}
		whole = memmap.MappableRange{}
	} else {
		edges[0] = memmap.MappableRange{Start: offset, End: whole.Start}
		edges[1] = memmap.MappableRange{Start: whole.End, End: end}
	}
	// Zeroing an edge writes the page, which must be the file's own (see
	// copyOnWriteLocked); its translations map the copy after.
	var edgePages []memmap.MappableRange
	for _, edge := range edges {
		if edge.Length() == 0 || rf.dataSet().IsEmptyRange(edge) {
			continue
		}
		pageEnd, _ := hostarch.PageRoundUp(edge.End)
		page := memmap.MappableRange{Start: hostarch.PageRoundDown(edge.Start), End: pageEnd}
		if rf.cow != nil && !rf.cow.IsEmptyRange(page) {
			edgePages = append(edgePages, page)
		}
	}
	if len(edgePages) != 0 {
		rf.dataMu.Unlock()
		for _, page := range edgePages {
			rf.mappingSet().Invalidate(page, memmap.InvalidateOpts{})
		}
		rf.dataMu.Lock()
		for _, page := range edgePages {
			if err := rf.copyOnWriteLocked(ctx, page); err != nil {
				rf.dataMu.Unlock()
				return err
			}
		}
	}
	for _, edge := range edges {
		if edge.Length() == 0 {
			continue
		}
		if err := rf.zeroLocked(edge); err != nil {
			rf.dataMu.Unlock()
			return err
		}
	}
	// The pages leave the file before its translations do, so that a fault
	// in between gives a mapping a new page of zeroes; the file keeps its
	// references to them until no translation maps them.
	var freed []memmap.FileRange
	if whole.Length() != 0 {
		if rf.cow != nil {
			rf.cow.RemoveRange(whole)
			if rf.cow.IsEmpty() {
				rf.cow = nil
			}
		}
		if rf.data != nil {
			rf.data.RemoveRangeWith(whole, func(seg fsutil.FileRangeIterator) {
				freed = append(freed, seg.FileRange())
				rf.subDataPagesLocked(seg.Range().Length() >> hostarch.PageShift)
			})
			rf.dropEmptyDataLocked()
		}
	}
	rf.dataMu.Unlock()
	if whole.Length() != 0 {
		// Compare Linux's mm/shmem.c:shmem_fallocate() =>
		// mm/memory.c:unmap_mapping_range(even_cows=0).
		rf.mappingSet().Invalidate(whole, memmap.InvalidateOpts{})
	}
	var pages uint64
	for _, fr := range freed {
		rf.inode.fs.mf.DecRef(fr)
		pages += fr.Length() >> hostarch.PageShift
	}
	rf.inode.fs.unaccountPages(pages)
	rf.inode.touchCMtimeLocked()
	return nil
}

// zeroLocked zeroes the file's data in mr. Gaps in the file's data already
// read as zeroes.
//
// Preconditions:
//   - rf.dataMu is locked for writing.
//   - rf's pages in mr are its own (see copyOnWriteLocked).
func (rf *regularFile) zeroLocked(mr memmap.MappableRange) error {
	for seg := rf.dataSet().LowerBoundSegment(mr.Start); seg.Ok() && seg.Start() < mr.End; seg = seg.NextSegment() {
		segMR := seg.Range().Intersect(mr)
		if segMR.Length() == 0 {
			continue
		}
		ims, mappingLease, err := memmap.MapInternalWithLease(rf.inode.fs.mf, seg.FileRangeOf(segMR), hostarch.Write)
		if err != nil {
			return err
		}
		_, err = safemem.ZeroSeq(ims)
		if mappingLease != nil {
			mappingLease.Release()
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// PRead implements vfs.FileDescriptionImpl.PRead.
func (fd *regularFileFD) PRead(ctx context.Context, dst usermem.IOSequence, offset int64, opts vfs.ReadOptions) (int64, error) {
	start := fsmetric.StartReadWait()
	defer fsmetric.FinishReadWait(fsmetric.TmpfsReadWait, start)
	fsmetric.TmpfsReads.Increment()

	if offset < 0 {
		return 0, linuxerr.EINVAL
	}

	// Check that flags are supported. RWF_DSYNC/RWF_SYNC can be ignored since
	// all state is in-memory.
	//
	// TODO(gvisor.dev/issue/2601): Support select preadv2 flags.
	if opts.Flags&^(linux.RWF_HIPRI|linux.RWF_DSYNC|linux.RWF_SYNC) != 0 {
		return 0, linuxerr.EOPNOTSUPP
	}

	if dst.NumBytes() == 0 {
		return 0, nil
	}
	f := fd.inode().impl.(*regularFile)
	if f.inode.fs.diskVolume != nil {
		n, err, updateAtime := f.preadDisk(ctx, dst, offset)
		// Writers take inode.mu before diskIOMu. Release diskIOMu before
		// touchAtime takes inode.mu to preserve that global order; retaining
		// diskIOMu here deadlocks a growing writer against a concurrent reader.
		if updateAtime {
			oldAtime := f.inode.atime.Load()
			f.inode.touchAtime(fd.vfsfd.Mount())
			if f.inode.atime.Load() != oldAtime {
				f.markDiskMetadataDirty()
			}
		}
		return n, err
	}
	// memCgID can be 0 here because regularFileReadWriter.ReadToBlocks() never
	// allocates from pgalloc.
	rw := getRegularFileReadWriter(f, offset, 0)
	n, err := dst.CopyOutFrom(ctx, rw)
	putRegularFileReadWriter(rw)
	fd.inode().touchAtime(fd.vfsfd.Mount())
	return n, err
}

// preadDisk reads from the branch's current disk object. updateAtime reports
// whether the read reached an ordinary completion point. The caller must apply
// that metadata update only after this method releases diskIOMu.
func (rf *regularFile) preadDisk(ctx context.Context, dst usermem.IOSequence, offset int64) (done int64, err error, updateAtime bool) {
	if err := rf.ensureDiskData(); err != nil {
		return 0, err, false
	}
	// On a platform whose address spaces map copies of the file's pages,
	// what guests write through their mappings is in the copies until it is
	// flushed (see platform.FileCoherence).
	if coherence := platform.FileCoherenceFromContext(ctx); coherence != nil {
		if m := rf.writableDiskMap(); m != nil {
			fr := memmap.FileRange{Start: uint64(offset), End: uint64(offset) + uint64(dst.NumBytes())}
			if err := coherence.FlushFile(m, fr); err != nil {
				return 0, diskVolumeError("flush mapped writes", err), false
			}
		}
	}
	file, unlock, err := rf.diskIOForRead()
	if err != nil {
		return 0, err, false
	}
	defer unlock()
	// Reads end at the file's size, not its object's: a sandbox that died
	// leaves an object longer than its file where the volume never recorded
	// a write's growth, and reads returned those bytes past st_size. Writes
	// set the size before they release diskIOMu.
	size := int64(rf.size.Load())
	if offset >= size {
		return 0, io.EOF, true
	}
	if rem := size - offset; dst.NumBytes() > rem {
		dst = dst.TakeFirst64(rem)
	}
	// The host reads into dst's memory itself: through a bounce buffer, every
	// byte was copied twice, which cost large reads a third of their speed.
	// The reader takes no lock of the Sentry's, which dst's MemoryManager may
	// hold while it calls it; diskIOMu comes before the MemoryManager's
	// locks here, as in writes, which copy from their source under it.
	r := diskReader{fd: int32(file.Fd()), offset: offset}
	for dst.NumBytes() != 0 {
		n, err := dst.CopyOutFrom(ctx, &r)
		done += n
		dst = dst.DropFirst64(n)
		if err != nil {
			if err == io.EOF {
				// The object ends before the file's size: a sandbox that
				// died left the volume a size that its object never reached.
				if done != 0 {
					err = nil
				}
				return done, err, true
			}
			return done, err, false
		}
		if n == 0 {
			return done, io.ErrNoProgress, false
		}
	}
	return done, nil, true
}

// diskWriter writes a TTC volume's host object from offset on, from the blocks
// it is given: safemem.Writer. A partial write, as on a full disk, returns how
// much it wrote, and the next its error.
type diskWriter struct {
	fd     int32
	offset int64
}

// WriteFromBlocks implements safemem.Writer.WriteFromBlocks.
func (w *diskWriter) WriteFromBlocks(srcs safemem.BlockSeq) (uint64, error) {
	n, err := hostfd.Pwritev2(w.fd, srcs, w.offset, 0)
	w.offset += int64(n)
	return n, err
}

// diskReader reads a TTC volume's host object from offset on, into the blocks
// it is given: safemem.Reader.
type diskReader struct {
	fd     int32
	offset int64
}

// ReadToBlocks implements safemem.Reader.ReadToBlocks.
func (r *diskReader) ReadToBlocks(dsts safemem.BlockSeq) (uint64, error) {
	n, err := hostfd.Preadv2(r.fd, dsts, r.offset, 0)
	r.offset += int64(n)
	return n, err
}

// diskIOForRead returns the I/O cache's descriptor, for a read, with diskIOMu
// held so that nothing closes it while the read uses it, and the function
// that releases diskIOMu. While the descriptor is open and current, reads
// share diskIOMu and run in parallel, as Linux's do: one held it
// exclusively, and the reads of a file waited for each other's disk I/O, so
// that four threads reading a file at random read as fast as one.
func (rf *regularFile) diskIOForRead() (*os.File, func(), error) {
	rf.diskIOMu.RLock()
	if file := rf.diskIOFile; file != nil && rf.diskIOCurrentLocked() {
		rf.diskIOEntry.Used()
		return file, rf.diskIOMu.RUnlock, nil
	}
	rf.diskIOMu.RUnlock()
	rf.diskIOMu.Lock()
	file, _, err := rf.openDiskIOLocked(false, nil)
	if err != nil {
		rf.diskIOMu.Unlock()
		return nil, nil, err
	}
	return file, rf.diskIOMu.Unlock, nil
}

// writableDiskMap returns the mapping of the file's object that its writable
// mappings map, or nil if none does.
func (rf *regularFile) writableDiskMap() *diskMapping {
	rf.mapsMu.Lock()
	defer rf.mapsMu.Unlock()
	if rf.writableMappingPages == 0 {
		return nil
	}
	rf.diskMapMu.Lock()
	defer rf.diskMapMu.Unlock()
	return rf.diskMap
}

// Read implements vfs.FileDescriptionImpl.Read.
func (fd *regularFileFD) Read(ctx context.Context, dst usermem.IOSequence, opts vfs.ReadOptions) (int64, error) {
	fd.offMu.Lock()
	n, err := fd.PRead(ctx, dst, fd.off, opts)
	fd.off += n
	fd.offMu.Unlock()
	return n, err
}

// PWrite implements vfs.FileDescriptionImpl.PWrite.
func (fd *regularFileFD) PWrite(ctx context.Context, src usermem.IOSequence, offset int64, opts vfs.WriteOptions) (int64, error) {
	n, _, err := fd.pwrite(ctx, src, offset, opts)
	return n, err
}

// pwriteOnce implements pwrite. If limited, the pages that the write
// allocates beyond the room that reserveFillLocked reserves are limited until
// it writes a byte (see regularFileReadWriter.limited).
func (fd *regularFileFD) pwriteOnce(ctx context.Context, src usermem.IOSequence, offset int64, opts vfs.WriteOptions, limited bool) (written, finalOff int64, err error) {
	if offset < 0 {
		return 0, offset, linuxerr.EINVAL
	}

	// Check that flags are supported. RWF_DSYNC/RWF_SYNC can be ignored since
	// all state is in-memory.
	//
	// TODO(gvisor.dev/issue/2601): Support select preadv2 flags.
	if opts.Flags&^(linux.RWF_HIPRI|linux.RWF_DSYNC|linux.RWF_SYNC) != 0 {
		return 0, offset, linuxerr.EOPNOTSUPP
	}

	srclen := src.NumBytes()
	if srclen == 0 {
		return 0, offset, nil
	}
	f := fd.inode().impl.(*regularFile)
	f.inode.mu.Lock()
	defer f.inode.mu.Unlock()
	// If the file is opened with O_APPEND, update offset to file size.
	if fd.vfsfd.StatusFlags()&linux.O_APPEND != 0 {
		// Locking f.inode.mu is sufficient for reading f.size.
		offset = int64(f.size.RacyLoad())
	}
	end := offset + srclen
	if end < offset {
		// Overflow.
		return 0, offset, linuxerr.EINVAL
	}

	srclen, err = vfs.CheckLimit(ctx, offset, srclen)
	if err != nil {
		return 0, offset, err
	}
	src = src.TakeFirst64(srclen)

	if f.inode.fs.diskVolume != nil {
		if err := f.ensureDiskData(); err != nil {
			return 0, offset, err
		}
		oldSize := f.size.Load()
		// A write that grows the file over an object that it has not looked
		// past its size first takes the slow path, which does (see
		// cutDiskTailLocked).
		grows := uint64(end) > oldSize
		coherence := platform.FileCoherenceFromContext(ctx)
		var (
			file   *os.File
			mapped *diskMapping
		)
		// A write whose descriptor is writable and current changes no object:
		// it shares diskIOMu with reads (writes are serialized by inode.mu).
		// A platform that maps copies of the file's pages updates them below,
		// with diskIOMu held exclusively.
		f.diskIOMu.RLock()
		if coherence == nil && f.diskIOFile != nil && f.diskIOWritable && f.diskIOCurrentLocked() && (!grows || f.diskTailCut == f.diskIOObject) {
			f.diskIOEntry.Used()
			file = f.diskIOFile
			defer f.diskIOMu.RUnlock()
		} else {
			f.diskIOMu.RUnlock()
			// Object transitions always take mapsMu before diskIOMu. Mappings
			// of the object that a CoW leaves remain open until nothing maps
			// their pages: the object's bytes remain until then, and what maps
			// them faults again before this write returns.
			f.mapsMu.Lock()
			f.diskIOMu.Lock()
			var cloned bool
			var err error
			file, cloned, err = f.openDiskIOLocked(true, nil)
			if err == nil && cloned {
				f.resetDiskMapLocked(memmap.InvalidateOpts{})
			}
			if err == nil && grows {
				err = f.cutDiskTailLocked(file, oldSize)
			}
			// On a platform whose address spaces map copies of the file's
			// pages, the write must reach the copies too (see
			// platform.FileCoherence). A shared mapping is of a sealed
			// object, which the write does not change.
			if err == nil && coherence != nil && !f.mappingSet().IsEmpty() {
				f.diskMapMu.Lock()
				if m := f.diskMap; m != nil && !m.shared.Load() {
					mapped = m
				}
				f.diskMapMu.Unlock()
			}
			f.mapsMu.Unlock()
			if err != nil {
				f.diskIOMu.Unlock()
				return 0, offset, err
			}
			defer f.diskIOMu.Unlock()
		}
		var done int64
		// stopErr is what stopped the write before the end of src, such as
		// a bad address in it, or a full disk once part of it was written.
		var stopErr error
		if mapped == nil {
			// The host writes from src's memory itself: through a bounce
			// buffer, every byte was copied twice. The writer takes no lock
			// of the Sentry's, which src's MemoryManager may hold while it
			// calls it; diskIOMu comes before the MemoryManager's locks, as
			// in reads.
			w := diskWriter{fd: int32(file.Fd()), offset: offset}
			for src.NumBytes() != 0 {
				n, err := src.CopyInTo(ctx, &w)
				done += n
				src = src.DropFirst64(n)
				if err != nil {
					stopErr = err
					break
				}
				if n == 0 {
					stopErr = io.ErrNoProgress
					break
				}
			}
		} else {
			// The bytes written also go to the platform's copies of the
			// file's pages (see platform.FileCoherence), from the buffer.
			bounce, buf := getDiskBounceBuffer(srclen)
			defer diskBounceBufferPool.Put(bounce)
			for src.NumBytes() != 0 {
				want := min(src.NumBytes(), int64(len(buf)))
				n, readErr := src.TakeFirst64(want).CopyIn(ctx, buf[:want])
				if n != 0 {
					written, writeErr := file.WriteAt(buf[:n], offset+done)
					if written > 0 {
						if err := coherence.UpdateFile(mapped, uint64(offset+done), buf[:written]); err != nil && writeErr == nil {
							writeErr = diskVolumeError("update mapped pages", err)
						}
					}
					done += int64(written)
					src = src.DropFirst(written)
					if writeErr != nil {
						stopErr = writeErr
						break
					}
					if written != n {
						stopErr = io.ErrShortWrite
						break
					}
				}
				if readErr != nil {
					stopErr = readErr
					break
				}
				if n == 0 {
					stopErr = io.ErrNoProgress
					break
				}
			}
		}
		if done == 0 {
			return 0, offset, stopErr
		}
		if uint64(offset) > oldSize {
			f.noteDiskBlocksChange()
		}
		// What the write did write is the file's, as on Linux, whose write
		// returns how much it wrote: its size and times change, and
		// O_DSYNC syncs it. A write that stopped at a bad address used to
		// leave the bytes past the file's size.
		if end := uint64(offset + done); end > f.size.Load() {
			f.size.Store(end)
			f.noteDiskLayoutChange()
			fd.noteDiskGrowthLocked(oldSize)
		}
		f.inode.fs.adjustDiskBytes(oldSize, f.size.Load())
		f.inode.touchCMtimeLocked()
		for {
			old := f.inode.mode.Load()
			if f.inode.mode.CompareAndSwap(old, vfs.ClearSUIDAndSGID(old)) {
				break
			}
		}
		f.inode.xattrs.KillPriv()
		f.markDiskMetadataDirtyLocked()
		if err := f.inode.fs.diskVolume.Repository.MarkDataDirty(f.diskIOObject); err != nil {
			return done, offset + done, diskVolumeError("mark regular-file data dirty", err)
		}
		// The size and times this write changed are published with the
		// file's other dirty metadata: when it is closed, released or
		// synced, and before anything captures or observes the filesystem
		// (a live fork, a dehydration, a save, or the daemon's publication
		// for diff and stats; see flushDiskWriteMetadataRaw), even if the
		// writing task has exited and its FD-table teardown has not yet
		// closed the file. Publishing it here, after every write that grew
		// the file, took the repository's lock and half a dozen host
		// system calls each time, a quarter of the time a program spent
		// writing files 4 KiB at a time.
		status := fd.vfsfd.StatusFlags()
		if opts.Flags&(linux.RWF_DSYNC|linux.RWF_SYNC) != 0 || status&(linux.O_DSYNC|linux.O_SYNC) != 0 {
			dataOnly := opts.Flags&linux.RWF_SYNC == 0 && status&linux.O_SYNC == 0
			if from, ahead := fd.takeDiskGrowthLocked(); ahead {
				f.writeDiskAheadLocked(fd, file, from)
			}
			// The object's data, as fdatasync(2), for O_SYNC as for O_DSYNC:
			// the file's times are the volume's metadata, which
			// SyncInodeMetadata below makes durable, not the object's (see
			// ttcvolume.Repository.SyncData).
			if err := syncFileData(int(file.Fd())); err != nil {
				return done, offset + done, err
			}
			// O_DSYNC, as fdatasync(2) (see regularFileFD.Sync).
			if dataOnly && f.diskLayoutIsDurableLocked() {
				return done, offset + done, stopErr
			}
			changes := f.diskLayoutChanges.Load()
			if err := f.flushDiskMetadataLocked(); err != nil {
				return done, offset + done, err
			}
			if err := waitOutHandoffUninterruptibly(func() error {
				return f.inode.fs.diskVolume.Repository.SyncInodeMetadata(f.inode.fs.diskVolume.Branch, f.inode.ino)
			}); err != nil {
				return done, offset + done, diskVolumeError("sync filesystem metadata", err)
			}
			f.diskLayoutDurable = changes + 1
		}
		return done, offset + done, stopErr
	}

	// Perform the write.
	pageEnd, _ := hostarch.Addr(offset + srclen).RoundUp()
	writeRange := memmap.MappableRange{Start: uint64(hostarch.Addr(offset).RoundDown()), End: uint64(pageEnd)}
	r, ok := fd.reserveFillLocked(ctx, writeRange, true /* write */)
	if !ok {
		return 0, offset, linuxerr.ERESTARTNOINTR
	}
	defer r.Release()
	rw := getRegularFileReadWriter(f, offset, pgalloc.MemoryCgroupIDFromContext(ctx))
	rw.limited = limited && r.Bytes() == 0
	f.dataMu.RLock()
	shared := f.cow != nil && !f.cow.IsEmptyRange(writeRange)
	f.dataMu.RUnlock()
	var n int64
	if shared {
		// WriteFromBlocks must invalidate this file's mappings before it
		// detaches live-fork-shared pages. CopyInTo may call WriteFromBlocks
		// while holding the source MemoryManager's activeMu for reading. If
		// this file is mapped in that same MemoryManager, invalidation needs
		// activeMu for writing and deadlocks recursively. Bounce only CoW
		// writes so all source-MM locks are released before invalidation.
		n, err = copyInToWithBounce(ctx, src, rw)
	} else {
		n, err = src.CopyInTo(ctx, rw)
	}

	f.inode.touchCMtimeLocked()
	for {
		old := f.inode.mode.Load()
		new := vfs.ClearSUIDAndSGID(old)
		if swapped := f.inode.mode.CompareAndSwap(old, new); swapped {
			break
		}
	}
	f.inode.xattrs.KillPriv()
	putRegularFileReadWriter(rw)
	return n, n + offset, err
}

// copyInToWithBounce copies src to dst without calling dst while src's
// user-memory implementation may hold MemoryManager locks.
func copyInToWithBounce(ctx context.Context, src usermem.IOSequence, dst safemem.Writer) (int64, error) {
	bounce, buf := getDiskBounceBuffer(src.NumBytes())
	defer diskBounceBufferPool.Put(bounce)
	var done int64
	for src.NumBytes() != 0 {
		want := min(src.NumBytes(), int64(len(buf)))
		n, readErr := src.TakeFirst64(want).CopyIn(ctx, buf[:want])
		if n != 0 {
			written, writeErr := dst.WriteFromBlocks(safemem.BlockSeqOf(safemem.BlockFromSafeSlice(buf[:n])))
			done += int64(written)
			if writeErr != nil {
				return done, writeErr
			}
			if written != uint64(n) {
				// safemem.Writer permits a partial write without an error, and
				// regularFileReadWriter uses that for partial ENOSPC writes.
				return done, nil
			}
			src = src.DropFirst(n)
		}
		if readErr != nil {
			return done, readErr
		}
		if n == 0 {
			return done, io.ErrNoProgress
		}
	}
	return done, nil
}

// Write implements vfs.FileDescriptionImpl.Write.
func (fd *regularFileFD) Write(ctx context.Context, src usermem.IOSequence, opts vfs.WriteOptions) (int64, error) {
	fd.offMu.Lock()
	n, off, err := fd.pwrite(ctx, src, fd.off, opts)
	fd.off = off
	fd.offMu.Unlock()
	return n, err
}

// Seek implements vfs.FileDescriptionImpl.Seek.
func (fd *regularFileFD) Seek(ctx context.Context, offset int64, whence int32) (int64, error) {
	fd.offMu.Lock()
	defer fd.offMu.Unlock()
	switch whence {
	case linux.SEEK_SET:
		// use offset as specified
	case linux.SEEK_CUR:
		offset += fd.off
	case linux.SEEK_END:
		offset += int64(fd.inode().impl.(*regularFile).size.Load())
	case linux.SEEK_DATA, linux.SEEK_HOLE:
		off, err := fd.inode().impl.(*regularFile).seekDataOrHole(ctx, offset, whence == linux.SEEK_DATA)
		if err != nil {
			return 0, err
		}
		fd.off = off
		return off, nil
	default:
		return 0, linuxerr.EINVAL
	}
	if offset < 0 {
		return 0, linuxerr.EINVAL
	}
	fd.off = offset
	return offset, nil
}

// ConfigureMMap implements vfs.FileDescriptionImpl.ConfigureMMap.
func (fd *regularFileFD) ConfigureMMap(ctx context.Context, opts *memmap.MMapOpts) error {
	file := fd.inode().impl.(*regularFile)
	opts.SentryOwnedContent = true
	if file.initiallyUnlinked {
		opts.NameMut = memmap.NameMutAnonShmem
	}
	return vfs.GenericConfigureMMap(&fd.vfsfd, file, opts)
}

// offsetPageEnd returns the file offset rounded up to the nearest
// page boundary. offsetPageEnd panics if rounding up causes overflow,
// which shouldn't be possible given that offset is an int64.
func offsetPageEnd(offset int64) uint64 {
	end, ok := hostarch.Addr(offset).RoundUp()
	if !ok {
		panic("impossible overflow")
	}
	return uint64(end)
}

// regularFileReadWriter implements safemem.Reader and Safemem.Writer.
type regularFileReadWriter struct {
	file *regularFile

	// Offset into the file to read/write at. Note that this may be
	// different from the FD offset if PRead/PWrite is used.
	off uint64

	// memCgID is the memory cgroup ID used for accounting the allocated
	// pages.
	memCgID uint32

	// limited is true if the pages that WriteFromBlocks allocates, and the
	// copies it makes of pages shared with another branch, are limited (see
	// pgalloc.AllocOpts.Limited) until it has written a byte: a write whose
	// pages the limit refuses writes nothing (see regularFileFD.pwrite).
	limited bool
}

var regularFileReadWriterPool = sync.Pool{
	New: func() any {
		return &regularFileReadWriter{}
	},
}

func getRegularFileReadWriter(file *regularFile, offset int64, memCgID uint32) *regularFileReadWriter {
	rw := regularFileReadWriterPool.Get().(*regularFileReadWriter)
	rw.file = file
	rw.off = uint64(offset)
	rw.memCgID = memCgID
	rw.limited = false
	return rw
}

func putRegularFileReadWriter(rw *regularFileReadWriter) {
	rw.file = nil
	regularFileReadWriterPool.Put(rw)
}

// diskBounceBytes is the most that a read or write of a TTC volume's file
// moves through a bounce buffer at a time.
const diskBounceBytes = 64 << 10

// diskBounceBufferPool holds bounce buffers of diskBounceBytes. Allocated for
// each call, the buffers of a stream of 4 KiB writes and of the reads back
// cost a fifth of the Sentry's time, in its garbage collector.
var diskBounceBufferPool = sync.Pool{
	New: func() any {
		buf := make([]byte, diskBounceBytes)
		return &buf
	},
}

// getDiskBounceBuffer returns a bounce buffer, which the caller gives back
// with diskBounceBufferPool.Put, and its first min(want, diskBounceBytes)
// bytes.
func getDiskBounceBuffer(want int64) (*[]byte, []byte) {
	buf := diskBounceBufferPool.Get().(*[]byte)
	return buf, (*buf)[:min(want, diskBounceBytes)]
}

// ReadToBlocks implements safemem.Reader.ReadToBlocks.
func (rw *regularFileReadWriter) ReadToBlocks(dsts safemem.BlockSeq) (uint64, error) {
	rw.file.dataMu.RLock()
	defer rw.file.dataMu.RUnlock()
	size := rw.file.size.RacyLoad()

	// Compute the range to read (limited by file size and overflow-checked).
	if rw.off >= size {
		return 0, io.EOF
	}
	end := size
	if rend := rw.off + dsts.NumBytes(); rend > rw.off && rend < end {
		end = rend
	}

	var done uint64
	seg, gap := rw.file.dataSet().Find(uint64(rw.off))
	for rw.off < end {
		mr := memmap.MappableRange{uint64(rw.off), uint64(end)}
		switch {
		case seg.Ok():
			// Get internal mappings.
			ims, mappingLease, err := memmap.MapInternalWithLease(rw.file.inode.fs.mf, seg.FileRangeOf(seg.Range().Intersect(mr)), hostarch.Read)
			if err != nil {
				return done, err
			}

			// Copy from internal mappings.
			n, err := safemem.CopySeq(dsts, ims)
			if mappingLease != nil {
				mappingLease.Release()
			}
			done += n
			rw.off += uint64(n)
			dsts = dsts.DropFirst64(n)
			if err != nil {
				return done, err
			}

			// Continue.
			seg, gap = seg.NextNonEmpty()

		case gap.Ok():
			// Tmpfs holes are zero-filled.
			gapmr := gap.Range().Intersect(mr)
			dst := dsts.TakeFirst64(gapmr.Length())
			n, err := safemem.ZeroSeq(dst)
			done += n
			rw.off += uint64(n)
			dsts = dsts.DropFirst64(n)
			if err != nil {
				return done, err
			}

			// Continue.
			seg, gap = gap.NextSegment(), fsutil.FileRangeGapIterator{}
		}
	}
	return done, nil
}

// WriteFromBlocks implements safemem.Writer.WriteFromBlocks.
//
// Preconditions: rw.file.inode.mu must be held.
func (rw *regularFileReadWriter) WriteFromBlocks(srcs safemem.BlockSeq) (uint64, error) {
	if srcs.IsEmpty() {
		return 0, nil
	}

	// Compute the range to write (overflow-checked).
	end := rw.off + srcs.NumBytes()
	if end <= rw.off {
		end = math.MaxInt64
	}
	initialPageEnd, _ := hostarch.Addr(end).RoundUp()
	initialRange := memmap.MappableRange{uint64(hostarch.Addr(rw.off).RoundDown()), uint64(initialPageEnd)}
	rw.file.mapsMu.Lock()
	rw.file.dataMu.RLock()
	shared := rw.file.cow != nil && !rw.file.cow.IsEmptyRange(initialRange)
	rw.file.dataMu.RUnlock()
	if shared {
		// The write gives the file pages of its own for those it shares
		// (copyOnWriteLocked), which its translations must map again. The
		// copies that MAP_PRIVATE mappings made of its pages stay theirs, as
		// on Linux.
		rw.file.mappingSet().Invalidate(initialRange, memmap.InvalidateOpts{})
	}
	rw.file.dataMu.Lock()
	defer rw.file.dataMu.Unlock()
	defer rw.file.mapsMu.Unlock()

	// Check if seals prevent either file growth or all writes.
	switch {
	case rw.file.seals&linux.F_SEAL_WRITE != 0: // Write sealed
		return 0, linuxerr.EPERM
	case end > rw.file.size.RacyLoad() && rw.file.seals&linux.F_SEAL_GROW != 0: // Grow sealed
		// When growth is sealed, Linux effectively allows writes which would
		// normally grow the file to partially succeed up to the current EOF,
		// rounded down to the page boundary before the EOF.
		//
		// This happens because writes (and thus the growth check) for tmpfs
		// files proceed page-by-page on Linux, and the final write to the page
		// containing EOF fails, resulting in a partial write up to the start of
		// that page.
		//
		// To emulate this behaviour, artificially truncate the write to the
		// start of the page containing the current EOF.
		//
		// See Linux, mm/filemap.c:generic_perform_write() and
		// mm/shmem.c:shmem_write_begin().
		if pgstart := uint64(hostarch.Addr(rw.file.size.RacyLoad()).RoundDown()); end > pgstart {
			end = pgstart
		}
		if end <= rw.off {
			// Truncation would result in no data being written.
			return 0, linuxerr.EPERM
		}
	}

	// Page-aligned mr for when we need to allocate memory. RoundUp can't
	// overflow since end is an int64.
	pgstartaddr := hostarch.Addr(rw.off).RoundDown()
	pgendaddr, _ := hostarch.Addr(end).RoundUp()
	pgMR := memmap.MappableRange{uint64(pgstartaddr), uint64(pgendaddr)}
	cowCtx := context.Background()
	if rw.limited {
		cowCtx = limitedContext
	}
	if err := rw.file.copyOnWriteLocked(cowCtx, pgMR); err != nil {
		return 0, err
	}
	fs := rw.file.inode.fs
	mayHuge := rw.file.huge && fs.mf.HugepagesEnabled()

	var (
		done   uint64
		retErr error
	)
	data := rw.file.dataSetForWrite()
	seg, gap := data.Find(uint64(rw.off))
	for rw.off < end {
		mr := memmap.MappableRange{uint64(rw.off), uint64(end)}
		switch {
		case seg.Ok():
			n, err := rw.writeToMF(seg.FileRangeOf(seg.Range().Intersect(mr)), srcs)
			done += n
			rw.off += uint64(n)
			srcs = srcs.DropFirst64(n)
			if err != nil {
				retErr = err
				goto exitLoop
			}

			// Continue.
			seg, gap = seg.NextNonEmpty()

		case gap.Ok():
			// Allocate memory for the write.
			gapMR := gap.Range().Intersect(pgMR)
			pagesToFill := gapMR.Length() >> hostarch.PageShift
			pagesReserved := fs.accountPagesPartial(pagesToFill)
			if pagesReserved == 0 {
				if done == 0 {
					retErr = linuxerr.ENOSPC
					goto exitLoop
				}
				retErr = nil
				goto exitLoop
			}
			gapMR.End = gapMR.Start + (uint64(hostarch.PageSize) * pagesReserved)
			allocMode := pgalloc.AllocateAndWritePopulate
			if fs.mf.IsDiskBacked() {
				// Don't populate pages for disk-backed files. Benchmarking showed that
				// disk-backed pages are likely to be written back to disk before we
				// can write to them. The pages fault again on write anyways. In total,
				// prepopulating disk-backed pages deteriorates performance as it fails
				// to eliminate future page faults and we also additionally incur
				// useless disk writebacks.
				allocMode = pgalloc.AllocateCallerIndirectCommit
			}
			fr, err := fs.mf.Allocate(gapMR.Length(), pgalloc.AllocOpts{
				Kind:    rw.file.memoryUsageKind,
				MemCgID: rw.memCgID,
				Mode:    allocMode,
				// TODO: If mayHuge is true and gap spans at least one aligned
				// hugepage, but either start or end are not hugepage-aligned,
				// consider allocating small pages on either end and huge pages
				// in the middle.
				Huge:    mayHuge && hostarch.IsHugePageAligned(gapMR.Start) && hostarch.IsHugePageAligned(gapMR.End),
				Limited: rw.limited && done == 0,
			})
			if err != nil {
				retErr = err
				fs.unaccountPages(pagesReserved)
				goto exitLoop
			}

			// Write to that memory as usual.
			seg, gap = data.Insert(gap, gapMR, fr.Start), fsutil.FileRangeGapIterator{}
			rw.file.addDataPagesLocked(gapMR.Length() >> hostarch.PageShift)
		default:
			panic("unreachable")
		}
	}
exitLoop:
	// If the write ends beyond the file's previous size, it causes the
	// file to grow.
	if rw.off > rw.file.size.RacyLoad() {
		rw.file.size.Store(rw.off)
	}
	// A write that failed before it filled a page leaves no data.
	rw.file.dropEmptyDataLocked()
	if done != 0 {
		rw.limited = false
	}
	return done, retErr
}

// hostWriteThreshold is the smallest contiguous write to a disk-backed
// MemoryFile that is issued as a host write syscall rather than copied
// through the internal mapping. Disk-backed pages are not pre-populated, so
// copying faults them in one by one, while a single write syscall faults
// them all at once. Below the threshold the syscall dominates: on platforms
// where the sentry runs in guest mode (KVM) a host syscall costs a VM exit,
// far more than a page fault, and rewrites of already-populated pages cost
// nothing when copied.
var hostWriteThreshold = 16 * uint64(hostarch.PageSize)

func (rw *regularFileReadWriter) writeToMF(fr memmap.FileRange, srcs safemem.BlockSeq) (uint64, error) {
	if rw.file.inode.fs.mf.IsDiskBacked() && fr.Length() >= hostWriteThreshold {
		fd, err := rw.file.inode.fs.mf.DataFD(fr)
		if err != nil {
			return 0, err
		}
		return hostfd.Pwritev2(
			int32(fd),                     // fd
			srcs.TakeFirst64(fr.Length()), // srcs
			int64(fr.Start),               // offset
			0,                             // flags
		)
	}
	// Get internal mappings.
	ims, mappingLease, err := memmap.MapInternalWithLease(rw.file.inode.fs.mf, fr, hostarch.Write)
	if err != nil {
		return 0, err
	}
	if mappingLease != nil {
		defer mappingLease.Release()
	}
	// Copy to internal mappings.
	return safemem.CopySeq(ims, srcs)
}

// GetSeals returns the current set of seals on a memfd inode.
func GetSeals(fd *vfs.FileDescription) (uint32, error) {
	f, ok := fd.Impl().(*regularFileFD)
	if !ok {
		return 0, linuxerr.EINVAL
	}
	rf := f.inode().impl.(*regularFile)
	rf.dataMu.RLock()
	defer rf.dataMu.RUnlock()
	return rf.seals, nil
}

// AddSeals adds new file seals to a memfd inode.
func AddSeals(fd *vfs.FileDescription, val uint32) error {
	f, ok := fd.Impl().(*regularFileFD)
	if !ok {
		return linuxerr.EINVAL
	}
	rf := f.inode().impl.(*regularFile)
	rf.mapsMu.Lock()
	defer rf.mapsMu.Unlock()
	rf.dataMu.Lock()
	defer rf.dataMu.Unlock()

	if rf.seals&linux.F_SEAL_SEAL != 0 {
		// Seal applied which prevents addition of any new seals.
		return linuxerr.EPERM
	}

	// F_SEAL_WRITE can only be added if there are no active writable maps.
	if rf.seals&linux.F_SEAL_WRITE == 0 && val&linux.F_SEAL_WRITE != 0 {
		if rf.writableMappingPages > 0 {
			return linuxerr.EBUSY
		}
	}

	// Seals can only be added, never removed.
	rf.seals |= val
	return nil
}

// IsMemfd returns whether fd represents a memfd.
func IsMemfd(fd *vfs.FileDescription) bool {
	if fd == nil {
		return false
	}
	return IsMemfdDentry(fd.Dentry())
}

// IsMemfdDentry returns whether d represents a memfd.
func IsMemfdDentry(d *vfs.Dentry) bool {
	if d == nil {
		return false
	}
	f, ok := d.Impl().(*dentry)
	if !ok {
		return false
	}
	rf, ok := f.inode.impl.(*regularFile)
	if !ok {
		return false
	}
	return rf.memfd
}
