// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ttcvolume

// maxUnsyncedInodes bounds Repository.unsyncedInodes for each branch.
const maxUnsyncedInodes = 1 << 16

// noteUnsyncedLocked records the inodes that ops change in branchID: the
// inodes they record, the inodes their entries name, and the directories
// that hold the entries (see Repository.unsyncedInodes).
//
// Preconditions: r.dirtyMu is locked.
func (r *Repository) noteUnsyncedLocked(branchID string, ops []metadataOp) {
	r.metadataSequence++
	sequence := r.metadataSequence
	if _, all := r.allUnsynced[branchID]; all {
		r.allUnsynced[branchID] = sequence
		return
	}
	inodes := r.unsyncedInodes[branchID]
	if inodes == nil {
		if r.unsyncedInodes == nil {
			r.unsyncedInodes = make(map[string]map[uint64]uint64)
		}
		inodes = make(map[uint64]uint64)
		r.unsyncedInodes[branchID] = inodes
	}
	for _, op := range ops {
		switch op.Kind {
		case metadataSetInode:
			if op.Inode != nil {
				inodes[op.Inode.Number] = sequence
			}
		case metadataDeleteInode:
			inodes[op.Number] = sequence
		case metadataSetEntry:
			inodes[op.Parent] = sequence
			if op.Entry != nil {
				inodes[op.Entry.Inode] = sequence
			}
		case metadataDeleteEntry:
			inodes[op.Parent] = sequence
		}
	}
	if len(inodes) > maxUnsyncedInodes {
		delete(r.unsyncedInodes, branchID)
		if r.allUnsynced == nil {
			r.allUnsynced = make(map[string]uint64)
		}
		r.allUnsynced[branchID] = sequence
	}
}

// markSyncedThroughLocked records that the metadata of branchID that
// operations up to sequence number through changed is durable. Operations
// after it may have changed the same inodes since, which stay unsynced.
//
// Preconditions: r.dirtyMu is locked.
func (r *Repository) markSyncedThroughLocked(branchID string, through uint64) {
	if last, all := r.allUnsynced[branchID]; all && last <= through {
		delete(r.allUnsynced, branchID)
	}
	inodes := r.unsyncedInodes[branchID]
	for ino, last := range inodes {
		if last <= through {
			delete(inodes, ino)
		}
	}
	if len(inodes) == 0 {
		delete(r.unsyncedInodes, branchID)
	}
}

// markSyncedLocked records that the metadata of branchID, or of every branch
// if branchID is empty, is durable.
//
// Preconditions: r.dirtyMu is locked, and so is the repository lock, under
// which the caller published the metadata and synced the journal.
func (r *Repository) markSyncedLocked(branchID string) {
	if branchID == "" {
		r.unsyncedInodes = nil
		r.allUnsynced = nil
		return
	}
	delete(r.unsyncedInodes, branchID)
	delete(r.allUnsynced, branchID)
}

// SyncInodeMetadata is SyncBranchMetadata for an fsync(2) of inode ino in
// branchID. Unless a metadata operation has changed ino since the branch's
// metadata was last made durable, ino's metadata, and the names that reach
// it, are durable already, and it syncs nothing: as Linux's ext4 commits no
// journal transaction for an fsync of an inode that an earlier commit
// covered. dpkg, which fsyncs each file it unpacked before renaming it into
// place, committed the volume's journal for each one (the rename before it
// was new), 3.3 ms a file.
//
// An operation that has not finished when the check is made is concurrent
// with the fsync, which need not cover it.
func (r *Repository) SyncInodeMetadata(branchID string, ino uint64) error {
	r.dirtyMu.Lock()
	_, unsynced := r.unsyncedInodes[branchID][ino]
	if !unsynced {
		_, unsynced = r.allUnsynced[branchID]
	}
	r.dirtyMu.Unlock()
	if !unsynced {
		return nil
	}
	return r.SyncBranchMetadata(branchID)
}
