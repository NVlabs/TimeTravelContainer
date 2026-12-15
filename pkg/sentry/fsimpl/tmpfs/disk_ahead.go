// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package tmpfs

import (
	"os"

	"gvisor.dev/gvisor/pkg/hostarch"
)

// How a volume file's object is written ahead (see
// regularFile.writeDiskAheadLocked).
const (
	// diskAheadSyncs is how many syncs through a description, each after
	// the description grew its file, come before one writes the file's
	// object ahead: a file that its program writes whole, syncs and
	// renames, as most files that are synced, is not.
	diskAheadSyncs = 2
	// diskAheadMin and diskAheadMax bound the zeros that a sync writes
	// ahead: diskAheadMin the first time, then twice as many as the last
	// time, up to diskAheadMax.
	diskAheadMin = 64 << 10
	diskAheadMax = 1 << 20
	// diskAheadGrowthMax is the most that a description may have grown
	// its file by since its last sync for the sync to write ahead: zeros
	// ahead of larger writes would spare few commits of the host's journal,
	// and double the bytes that the host writes.
	diskAheadGrowthMax = 64 << 10
)

// What filesystem.diskAheadHost knows.
const (
	diskAheadUnknown = iota
	diskAheadYes
	diskAheadNo
)

// diskAheadZeros are the zeros that writeDiskAheadLocked writes. Nothing
// writes them, and the host reads them from its zero page: they take no
// memory.
var diskAheadZeros [diskAheadMax]byte

// noteDiskGrowthLocked records that a write through fd grew its file from
// oldSize.
//
// Preconditions: The file's inode.mu is locked.
func (fd *regularFileFD) noteDiskGrowthLocked(oldSize uint64) {
	if !fd.diskGrew {
		fd.diskGrew = true
		fd.diskGrewFrom = oldSize
	}
}

// takeDiskGrowthLocked is called by a sync through fd of its file. It
// reports whether the sync is to write the file's object ahead, and if so
// the size that the description has grown the file from since its last
// sync.
//
// Preconditions: The file's inode.mu is locked.
func (fd *regularFileFD) takeDiskGrowthLocked() (uint64, bool) {
	if !fd.diskGrew {
		return 0, false
	}
	fd.diskGrew = false
	if fd.diskGrowthSyncs < diskAheadSyncs {
		fd.diskGrowthSyncs++
		return 0, false
	}
	return fd.diskGrewFrom, true
}

// writeDiskAheadLocked writes zeros past the size of rf, a file of a TTC
// volume, to its object, of which file is the I/O descriptor, before a sync
// through fd makes the object durable, after fd grew the file from from.
//
// A sync that follows a file's growth makes the host commit its journal for
// the object's new size and blocks, 2-3 ms on top of the flush of the data:
// a program that appends to a log and syncs it each time, as a database
// does its write-ahead log, paid that at every sync. Zeros that the sync
// commits with the growth hold the blocks and the size of the appends that
// follow, whose syncs then flush their data alone, as Linux's do of a file
// that a program wrote whole first or of a log that it recycles. The object
// then ends past the file, which nothing reads: reads, and every copy of
// the volume's files, stop at a file's size. The description that wrote
// the zeros cuts them off when it is released, as a truncation does, and a
// capture of the volume (see trimDiskAheadLocked); a sandbox that dies
// leaves them, which the file's growth over them shows as the zeros that
// Linux shows for a hole (see cutDiskTailLocked).
//
// Preconditions: rf.inode.mu and rf.diskIOMu are locked, diskIOMu for
// reading at least. file is the I/O descriptor, writable and current.
func (rf *regularFile) writeDiskAheadLocked(fd *regularFileFD, file *os.File, from uint64) {
	if rf.diskTailCut != rf.diskIOObject {
		// What the object holds past the file's size is unknown.
		return
	}
	size := rf.size.Load()
	if rf.diskAheadObject == rf.diskIOObject && size <= rf.diskAheadEnd.Load() {
		// The zeros hold the growth: the sync commits nothing for it.
		return
	}
	if size < from || size-from > diskAheadGrowthMax || !rf.inode.fs.hostWritesAhead(file) {
		return
	}
	chunk := max(rf.diskAheadChunk, diskAheadMin)
	end, ok := hostarch.PageRoundUp(size + chunk)
	if !ok || end < size {
		return
	}
	for off := size; off < end; {
		n, err := file.WriteAt(diskAheadZeros[:min(end-off, uint64(len(diskAheadZeros)))], int64(off))
		off += uint64(n)
		if err != nil {
			// A full disk, say. The file's growth must not fail for it.
			_ = file.Truncate(int64(size))
			return
		}
	}
	rf.diskAheadObject = rf.diskIOObject
	rf.diskAheadEnd.Store(end)
	rf.diskAheadChunk = min(2*chunk, diskAheadMax)
	rf.diskAheadOwner = fd
	rf.inode.fs.addDiskAheadFile(rf)
}

// trimDiskAheadLocked cuts the zeros that rf wrote past its size off its
// object again (see writeDiskAheadLocked).
//
// Preconditions: rf.inode.mu is locked; rf.diskIOMu is not.
func (rf *regularFile) trimDiskAheadLocked() {
	object := rf.diskAheadObject
	if object == "" {
		return
	}
	rf.forgetDiskAheadLocked()
	rf.diskIOMu.RLock()
	defer rf.diskIOMu.RUnlock()
	// The zeros stay in an object whose descriptor the budget of host
	// descriptors has closed, or that the file no longer writes, past its
	// size, where nothing reads them, until a file grows over them (see
	// cutDiskTailLocked).
	if file := rf.diskIOFile; file != nil && rf.diskIOWritable && rf.diskIOCurrentLocked() && rf.diskIOObject == object {
		_ = file.Truncate(int64(rf.size.Load()))
	}
}

// forgetDiskAheadLocked forgets the zeros that rf wrote to its object past
// its size, which the object no longer holds there.
//
// Preconditions: rf.inode.mu is locked.
func (rf *regularFile) forgetDiskAheadLocked() {
	if rf.diskAheadObject == "" {
		return
	}
	rf.diskAheadObject = ""
	rf.diskAheadEnd.Store(0)
	rf.diskAheadOwner = nil
	rf.inode.fs.removeDiskAheadFile(rf)
}

// diskAheadBlocks returns the st_blocks of the zeros that rf wrote to its
// object past its size, which ends with pages pages.
func (rf *regularFile) diskAheadBlocks(pages uint64) uint64 {
	end := rf.diskAheadEnd.Load()
	if dense := pages << hostarch.PageShift; end > dense {
		return (end - dense) / 512
	}
	return 0
}

// hostWritesAhead reports whether writing zeros ahead pays on the host's
// file system of the volume's objects, of which file is one (see
// hostFileWritesAhead).
func (fs *filesystem) hostWritesAhead(file *os.File) bool {
	switch fs.diskAheadHost.Load() {
	case diskAheadYes:
		return true
	case diskAheadNo:
		return false
	}
	if hostFileWritesAhead(int(file.Fd())) {
		fs.diskAheadHost.Store(diskAheadYes)
		return true
	}
	fs.diskAheadHost.Store(diskAheadNo)
	return false
}

// addDiskAheadFile records that file has written zeros past its size.
func (fs *filesystem) addDiskAheadFile(file *regularFile) {
	fs.diskAheadMu.Lock()
	if fs.diskAheadFiles == nil {
		fs.diskAheadFiles = make(map[*regularFile]struct{})
	}
	fs.diskAheadFiles[file] = struct{}{}
	fs.diskAheadMu.Unlock()
}

// removeDiskAheadFile records that file holds no zeros past its size.
func (fs *filesystem) removeDiskAheadFile(file *regularFile) {
	fs.diskAheadMu.Lock()
	delete(fs.diskAheadFiles, file)
	fs.diskAheadMu.Unlock()
}

// trimDiskAhead cuts the zeros that the volume's files wrote past their
// sizes off their objects, before a capture seals the objects: the capture's
// copies, and the volume's other branches that the objects become, would
// carry them. The files write ahead again at their next sync.
func (fs *filesystem) trimDiskAhead() {
	fs.diskAheadMu.Lock()
	files := make([]*regularFile, 0, len(fs.diskAheadFiles))
	for file := range fs.diskAheadFiles {
		files = append(files, file)
	}
	fs.diskAheadMu.Unlock()
	for _, file := range files {
		file.inode.mu.Lock()
		file.trimDiskAheadLocked()
		file.inode.mu.Unlock()
	}
}
