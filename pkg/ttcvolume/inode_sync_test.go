// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ttcvolume

import (
	"testing"
	"time"
)

// pendingOperations returns how many metadata operations branchID has that
// are not published yet.
func pendingOperations(r *Repository, branchID string) int {
	r.dirtyMu.Lock()
	defer r.dirtyMu.Unlock()
	if batch := r.pendingMetadata[branchID]; batch != nil {
		return batch.len()
	}
	return 0
}

// An fsync of an inode that no metadata operation has changed since the
// branch's metadata was last made durable syncs nothing; one of an inode that
// an operation changed, or of the directory holding a changed entry, publishes
// and syncs the branch's metadata.
func TestSyncInodeMetadataSkipsDurableInodes(t *testing.T) {
	manager, err := OpenManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo, err := manager.Create("inode-sync")
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	dir, err := repo.CreateDirectory(MainBranch, RootInode, "d", 0755, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	a, err := repo.CreateRegular(MainBranch, dir, "a.new", 0644, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	b, err := repo.CreateRegular(MainBranch, dir, "b.new", 0644, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if n := pendingOperations(repo, MainBranch); n == 0 {
		t.Fatal("creating files left no metadata to publish")
	}
	// Everything is new: an fsync of b publishes all of it.
	if err := repo.SyncInodeMetadata(MainBranch, b); err != nil {
		t.Fatalf("SyncInodeMetadata(b): %v", err)
	}
	if n := pendingOperations(repo, MainBranch); n != 0 {
		t.Errorf("an fsync of a new file left %d operations unpublished", n)
	}

	// dpkg's order: a's fsync, a's rename, then b's fsync, which has
	// nothing of b's left to make durable.
	if err := repo.SyncInodeMetadata(MainBranch, a); err != nil {
		t.Fatalf("SyncInodeMetadata(a): %v", err)
	}
	if err := repo.Rename(MainBranch, dir, "a.new", dir, "a", false); err != nil {
		t.Fatal(err)
	}
	if err := repo.SyncInodeMetadata(MainBranch, b); err != nil {
		t.Fatalf("SyncInodeMetadata(b): %v", err)
	}
	if n := pendingOperations(repo, MainBranch); n == 0 {
		t.Error("an fsync of an unchanged file published another's rename")
	}
	// The rename changed a's names and its directory's entries.
	if err := repo.SyncInodeMetadata(MainBranch, dir); err != nil {
		t.Fatalf("SyncInodeMetadata(dir): %v", err)
	}
	if n := pendingOperations(repo, MainBranch); n != 0 {
		t.Errorf("an fsync of the directory of a rename left %d operations unpublished", n)
	}

	// A change of b's attributes makes it unsynced.
	meta, err := repo.Inode(MainBranch, b)
	if err != nil {
		t.Fatal(err)
	}
	meta.Mode = 0600
	if err := repo.UpdateMetadata(MainBranch, meta); err != nil {
		t.Fatal(err)
	}
	if err := repo.SyncInodeMetadata(MainBranch, a); err != nil {
		t.Fatalf("SyncInodeMetadata(a): %v", err)
	}
	if n := pendingOperations(repo, MainBranch); n == 0 {
		t.Error("an fsync of an unchanged file published another's change")
	}
	if err := repo.SyncInodeMetadata(MainBranch, b); err != nil {
		t.Fatalf("SyncInodeMetadata(b): %v", err)
	}
	if n := pendingOperations(repo, MainBranch); n != 0 {
		t.Errorf("an fsync of a changed file left %d operations unpublished", n)
	}

	// Past the bound, the branch is unsynced as a whole.
	meta.Mode = 0640
	if err := repo.UpdateMetadata(MainBranch, meta); err != nil {
		t.Fatal(err)
	}
	repo.dirtyMu.Lock()
	ops := make([]metadataOp, 0, maxUnsyncedInodes+1)
	for i := uint64(0); i <= maxUnsyncedInodes; i++ {
		ops = append(ops, metadataOp{Kind: metadataDeleteInode, Number: 1<<40 + i})
	}
	repo.noteUnsyncedLocked(MainBranch, ops)
	_, all := repo.allUnsynced[MainBranch]
	tracked := len(repo.unsyncedInodes[MainBranch])
	repo.dirtyMu.Unlock()
	if !all || tracked != 0 {
		t.Fatalf("past the bound: unsynced as a whole %t, %d inodes tracked", all, tracked)
	}
	if err := repo.SyncInodeMetadata(MainBranch, a); err != nil {
		t.Fatalf("SyncInodeMetadata(a): %v", err)
	}
	if n := pendingOperations(repo, MainBranch); n != 0 {
		t.Errorf("an fsync of a branch unsynced as a whole left %d operations unpublished", n)
	}
	repo.dirtyMu.Lock()
	_, all = repo.allUnsynced[MainBranch]
	repo.dirtyMu.Unlock()
	if all {
		t.Error("a sync left the branch unsynced as a whole")
	}

	// The branch reads back what the fsyncs published.
	got, err := repo.Inode(MainBranch, b)
	if err != nil {
		t.Fatal(err)
	}
	if got.Mode&0777 != 0640 {
		t.Errorf("b's mode is %#o, want 0640", got.Mode&0777)
	}
}

// A sync marks synced only the operations it published: an inode that an
// operation changes after the sync published, while it makes the journal
// durable without the repository lock, stays unsynced, as does a branch
// unsynced as a whole.
func TestMarkSyncedThroughKeepsLaterChanges(t *testing.T) {
	var r Repository
	r.dirtyMu.Lock()
	defer r.dirtyMu.Unlock()
	r.noteUnsyncedLocked(MainBranch, []metadataOp{{Kind: metadataDeleteInode, Number: 7}, {Kind: metadataDeleteInode, Number: 8}})
	published := r.metadataSequence
	r.noteUnsyncedLocked(MainBranch, []metadataOp{{Kind: metadataDeleteInode, Number: 8}})
	r.markSyncedThroughLocked(MainBranch, published)
	if _, ok := r.unsyncedInodes[MainBranch][7]; ok {
		t.Error("an inode that the sync published stayed unsynced")
	}
	if _, ok := r.unsyncedInodes[MainBranch][8]; !ok {
		t.Error("an inode changed after the sync published was marked synced")
	}
	r.markSyncedThroughLocked(MainBranch, r.metadataSequence)
	if _, ok := r.unsyncedInodes[MainBranch]; ok {
		t.Error("a sync of every operation left the branch's inodes unsynced")
	}

	ops := make([]metadataOp, 0, maxUnsyncedInodes+1)
	for i := uint64(0); i <= maxUnsyncedInodes; i++ {
		ops = append(ops, metadataOp{Kind: metadataDeleteInode, Number: 1<<40 + i})
	}
	r.noteUnsyncedLocked(MainBranch, ops)
	published = r.metadataSequence
	r.noteUnsyncedLocked(MainBranch, []metadataOp{{Kind: metadataDeleteInode, Number: 9}})
	r.markSyncedThroughLocked(MainBranch, published)
	if _, all := r.allUnsynced[MainBranch]; !all {
		t.Error("a branch changed after the sync published was marked synced as a whole")
	}
	r.markSyncedThroughLocked(MainBranch, r.metadataSequence)
	if _, all := r.allUnsynced[MainBranch]; all {
		t.Error("a sync of every operation left the branch unsynced as a whole")
	}
}

// An fsync's wait for the journal does not hold the repository: a metadata
// operation of another process goes on meanwhile, and stays unsynced.
func TestSyncBranchMetadataLetsOperationsRunWhileTheJournalSyncs(t *testing.T) {
	manager, err := OpenManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo, err := manager.Create("journal-sync")
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	dir, err := repo.CreateDirectory(MainBranch, RootInode, "d", 0755, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.CreateRegular(MainBranch, dir, "a.new", 0644, 0, 0); err != nil {
		t.Fatal(err)
	}
	renamed := make(chan error, 1)
	duringBranchJournalSync = func(r *Repository) {
		if r != repo {
			return
		}
		go func() { renamed <- repo.Rename(MainBranch, dir, "a.new", dir, "a", false) }()
		select {
		case err := <-renamed:
			if err != nil {
				t.Errorf("Rename during the journal sync: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("a rename waited for the journal sync")
		}
	}
	defer func() { duringBranchJournalSync = nil }()
	if err := repo.SyncInodeMetadata(MainBranch, dir); err != nil {
		t.Fatalf("SyncInodeMetadata(dir): %v", err)
	}
	duringBranchJournalSync = nil
	if n := pendingOperations(repo, MainBranch); n == 0 {
		t.Fatal("the rename during the journal sync left no metadata to publish")
	}
	repo.dirtyMu.Lock()
	_, unsynced := repo.unsyncedInodes[MainBranch][dir]
	repo.dirtyMu.Unlock()
	if !unsynced {
		t.Error("the directory of a rename during the journal sync was marked synced")
	}
	if err := repo.SyncInodeMetadata(MainBranch, dir); err != nil {
		t.Fatalf("SyncInodeMetadata(dir) again: %v", err)
	}
	if n := pendingOperations(repo, MainBranch); n != 0 {
		t.Errorf("a second fsync of the directory left %d operations unpublished", n)
	}
}

// An fsync of a new file makes its object's name durable before it writes
// the batch that names the object to the journal: written first, the batch
// changed the journal's times, which the host's fsync of the object's
// directory then committed.
func TestSyncInodeMetadataSyncsNewNamesBeforeWritingTheJournal(t *testing.T) {
	manager, err := OpenManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo, err := manager.Create("names-first")
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	if err := repo.SyncMetadata(); err != nil {
		t.Fatal(err)
	}
	ino, err := repo.CreateRegular(MainBranch, RootInode, "journal", 0644, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if n := repo.data.UnsyncedNames(); n == 0 {
		t.Fatal("creating a file left no new name for a fence")
	}
	flushed := false
	beforeBranchBatchFlush = func(r *Repository) {
		if r != repo {
			return
		}
		flushed = true
		if n := r.data.UnsyncedNames(); n != 0 {
			t.Errorf("the batch was written to the journal before %d new names were durable", n)
		}
	}
	defer func() { beforeBranchBatchFlush = nil }()
	if err := repo.SyncInodeMetadata(MainBranch, ino); err != nil {
		t.Fatalf("SyncInodeMetadata: %v", err)
	}
	beforeBranchBatchFlush = nil
	if !flushed {
		t.Fatal("the fsync of a new file wrote no batch")
	}
	if n := repo.data.UnsyncedNames(); n != 0 {
		t.Errorf("the fsync of a new file left %d names for a fence", n)
	}
	if n := pendingOperations(repo, MainBranch); n != 0 {
		t.Errorf("the fsync of a new file left %d operations unpublished", n)
	}
}
