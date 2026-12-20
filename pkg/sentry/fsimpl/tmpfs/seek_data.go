// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package tmpfs

import (
	"os"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/platform"
)

// blocksPerPage is the number of st_blocks units (512 bytes) in a page.
const blocksPerPage = hostarch.PageSize / 512

// addDataPagesLocked counts n pages added to rf.data.
//
// Preconditions: rf.dataMu is locked for writing.
func (rf *regularFile) addDataPagesLocked(n uint64) {
	rf.dataPages.Store(rf.dataPages.RacyLoad() + n)
}

// subDataPagesLocked counts n pages removed from rf.data.
//
// Preconditions: rf.dataMu is locked for writing.
func (rf *regularFile) subDataPagesLocked(n uint64) {
	rf.dataPages.Store(rf.dataPages.RacyLoad() - min(n, rf.dataPages.RacyLoad()))
}

// statBlocks returns the file's st_blocks: the 512-byte units of the pages
// that hold its data, as Linux's tmpfs counts the pages it allocated, so that
// a sparse file shows as one, to du(1), and to cp(1) and tar(1), which look
// for a file's holes only when it has fewer blocks than its size needs. It
// was the size's units, which showed every file dense.
//
// A volume file's data is its host object's. One without holes, as most
// are, has the blocks that its size spans, as Linux's file systems count a
// block for a partial one; that the file may have holes or preallocated
// blocks (see diskBlocks) makes them the object's, from the file's
// descriptor of it while one is open (any read or write of the file opens
// one, and keeps it). Opening the object costs far more than a stat(2), so
// only an fstat(2) (opening) does, as a read would, of a file that may have
// holes or of a large one that the Sentry has not looked at, such as a fork
// or a restore leaves: cp(1) decides on the fstat(2) of the file it copies.
//
// It returns false, for no blocks, rather than ask the host for the object's
// when the caller does not ask for them (asked): a lock from the end of a
// file that a truncation had grown fstat'ed the object for its blocks as it
// looked up the file's size, which cost two VM exits in each loop of
// stress-ng's fcntl stressor on KVM, 15% of its rate.
func (rf *regularFile) statBlocks(size uint64, asked, opening bool) (uint64, bool) {
	if rf.inode.fs.diskVolume == nil {
		return rf.dataPages.Load() * blocksPerPage, true
	}
	pages := size >> hostarch.PageShift
	if size&(hostarch.PageSize-1) != 0 {
		pages++
	}
	dense := pages * blocksPerPage
	state := rf.diskBlocks.Load()
	if state == diskBlocksDense {
		return dense, true
	}
	if !asked {
		return 0, false
	}
	blocks, ok := rf.hostBlocks()
	if !ok && opening && (state == diskBlocksHost || size >= diskBlocksOpenMin) {
		blocks, ok = rf.openHostBlocks()
	}
	if !ok {
		return dense, true
	}
	// Zeros written past the size are the object's, not the file's.
	blocks -= min(blocks, rf.diskAheadBlocks(pages))
	if state == diskBlocksUnknown {
		// Blocks past the dense count are the host's metadata or
		// preallocation that an earlier sandbox made.
		if blocks >= dense {
			rf.diskBlocks.CompareAndSwap(diskBlocksUnknown, diskBlocksDense)
			return dense, true
		}
		rf.diskBlocks.CompareAndSwap(diskBlocksUnknown, diskBlocksHost)
	}
	return blocks, true
}

// diskBlocksOpenMin is the size from which fstat(2) of a volume file that the
// Sentry has not looked at opens its object for its blocks (see statBlocks):
// holes in smaller files save little.
const diskBlocksOpenMin = 1 << 20

// What a volume file's st_blocks are (see statBlocks).
const (
	// diskBlocksUnknown is a file's state until its object is looked at:
	// a loaded one's.
	diskBlocksUnknown = iota
	// diskBlocksDense is a file's whose object had no holes below its size,
	// or that was new or empty, and has not had a write or a change of size
	// or blocks that could make one since: its blocks are those that its
	// size spans.
	diskBlocksDense
	// diskBlocksHost is a file's that may have holes, or preallocated
	// blocks: its blocks are its object's.
	diskBlocksHost
)

// noteDiskBlocksChange records a write past the file's end, a growth of its
// size, or a change of its blocks, which may leave its object with holes or
// with blocks past its size.
func (rf *regularFile) noteDiskBlocksChange() {
	rf.diskBlocks.Store(diskBlocksHost)
}

// noteDiskBlocksEmpty records that the file is new, or truncated to nothing:
// it has no holes until something makes one, so that a stat(2) of it need
// not ask the host.
func (rf *regularFile) noteDiskBlocksEmpty() {
	rf.diskBlocks.Store(diskBlocksDense)
}

// hostBlocks returns the st_blocks of the file's volume object, from the
// file's descriptor of it, if the file has one open and nothing is opening or
// copying one.
func (rf *regularFile) hostBlocks() (uint64, bool) {
	if !rf.diskIOMu.TryRLock() {
		return 0, false
	}
	defer rf.diskIOMu.RUnlock()
	file := rf.diskIOFile
	if file == nil || !rf.diskIOCurrentLocked() {
		return 0, false
	}
	return hostFileBlocks(file)
}

// openHostBlocks returns the st_blocks of the file's volume object, opening
// the file's descriptor of it as a read does. It does not fetch a remote
// file's data, which a read would.
func (rf *regularFile) openHostBlocks() (uint64, bool) {
	if !rf.diskDataLocal.Load() {
		if rf.inode.fs.diskVolume.Repository.HasRemoteObjects() {
			return 0, false
		}
		if err := rf.ensureDiskData(); err != nil {
			return 0, false
		}
	}
	file, unlock, err := rf.diskIOForRead()
	if err != nil {
		return 0, false
	}
	defer unlock()
	return hostFileBlocks(file)
}

// hostFileBlocks returns the host file's st_blocks.
func hostFileBlocks(file *os.File) (uint64, bool) {
	var st unix.Stat_t
	if err := unix.Fstat(int(file.Fd()), &st); err != nil || st.Blocks < 0 {
		return 0, false
	}
	return uint64(st.Blocks), true
}

// seekDataOrHole implements lseek(2)'s SEEK_DATA (data is true) and
// SEEK_HOLE for the file: the first offset at or after offset that holds data
// or is in a hole, where the file's end starts a hole. Like Linux's tmpfs
// (mm/shmem.c:shmem_file_llseek()), the file's pages are its data, and an
// offset at or past the file's size, or SEEK_DATA's without data after it,
// is ENXIO. It returned EINVAL, as no Linux file system does for a regular
// file, and cp(1) and tar(1) copy holes as zeroes without it.
func (rf *regularFile) seekDataOrHole(ctx context.Context, offset int64, data bool) (int64, error) {
	if offset < 0 {
		return 0, linuxerr.ENXIO
	}
	if rf.inode.fs.diskVolume != nil {
		return rf.seekDiskDataOrHole(ctx, uint64(offset), data)
	}
	rf.dataMu.RLock()
	defer rf.dataMu.RUnlock()
	off := uint64(offset)
	size := rf.size.Load()
	if off >= size {
		return 0, linuxerr.ENXIO
	}
	if data {
		seg := rf.dataSet().LowerBoundSegment(off)
		if !seg.Ok() || seg.Start() >= size {
			return 0, linuxerr.ENXIO
		}
		return int64(max(off, seg.Start())), nil
	}
	seg := rf.dataSet().FindSegment(off)
	if !seg.Ok() {
		return offset, nil
	}
	// The hole starts where the run of data around off ends.
	for {
		next := seg.NextSegment()
		if !next.Ok() || next.Start() != seg.End() {
			break
		}
		seg = next
	}
	return int64(min(seg.End(), size)), nil
}

// seekDiskDataOrHole implements seekDataOrHole for a volume file, whose host
// object has its data and holes.
func (rf *regularFile) seekDiskDataOrHole(ctx context.Context, off uint64, data bool) (int64, error) {
	if off >= rf.size.Load() {
		return 0, linuxerr.ENXIO
	}
	if err := rf.ensureDiskData(); err != nil {
		return 0, err
	}
	// What guests wrote through mappings may be in copies of the file's pages
	// (see preadDisk).
	if coherence := platform.FileCoherenceFromContext(ctx); coherence != nil {
		if m := rf.writableDiskMap(); m != nil {
			if size := rf.size.Load(); off < size {
				if err := coherence.FlushFile(m, memmap.FileRange{Start: off, End: size}); err != nil {
					return 0, diskVolumeError("flush mapped writes", err)
				}
			}
		}
	}
	file, unlock, err := rf.diskIOForRead()
	if err != nil {
		return 0, err
	}
	defer unlock()
	// The file's size bounds its object's data, as reads (see preadDisk).
	size := rf.size.Load()
	if off >= size {
		return 0, linuxerr.ENXIO
	}
	whence := unix.SEEK_HOLE
	if data {
		whence = unix.SEEK_DATA
	}
	got, err := unix.Seek(int(file.Fd()), int64(off), whence)
	switch err {
	case nil:
	case unix.ENXIO:
		// The object ends before off, so the file's hole runs from it to
		// the file's end.
		if data {
			return 0, linuxerr.ENXIO
		}
		return int64(off), nil
	case unix.EINVAL:
		// A host file system that cannot tell holes has none.
		if data {
			return int64(off), nil
		}
		return int64(size), nil
	default:
		return 0, diskVolumeError("seek data or hole", err)
	}
	if data {
		if uint64(got) >= size {
			return 0, linuxerr.ENXIO
		}
		return got, nil
	}
	return min(got, int64(size)), nil
}
