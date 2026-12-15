// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ttcvolume

import (
	"fmt"
	"slices"

	"gvisor.dev/gvisor/pkg/ttcsnapshot"
)

// A branch's diff base is the tree that ttc diff compares the branch with:
// the fork point of a fork, the tree a branch started from otherwise. Diff
// compares the inodes' identities and attributes, never the files' bytes,
// so the base holds the metadata of the files that the branch has changed
// since, and not their objects: a branch that changes a file's data or
// deletes the file takes the object's reference out of its base (see
// hollowBaseFilesLocked), and the base's inode records it then keeps the
// file without one, as one of an empty file.
//
// A base that held every object kept a third version of a file that both
// branches of a fork rewrote, and a second one of a file that the fork
// deleted, until the fork was removed: a 90-minute soak's 24 stopped forks
// of a container of 768 MiB of files kept 34 GB. It also stopped the fork,
// and the source after it, from taking such a file over (see adoptObject),
// so each copied the whole file on a file system without reflinks.
//
// A file under baseFileMinimumBytes keeps its object in the base, as every
// file did before.
//
// A clustered repository's bases keep their objects: other nodes import a
// branch's base with the branch, and may read what it reached as the
// branch moved.

// baseFileMinimumBytes is the size from which a file that its branch has
// changed or deleted leaves its object out of the branch's diff base. Taking
// a file's object out writes a new inode record for the base, which, with
// the graph checkpoints that its journal bytes bring on, cost a fork that
// deleted 20,000 inherited files of 1 KiB a quarter more time (950 ms to
// 1.2 s); such a file holds at most 64 KiB of the host's disk.
const baseFileMinimumBytes = 64 << 10

// baseInodeLimit is the highest inode number in a branch's diff base, whose
// graph root is root.
type baseInodeLimit struct {
	root ttcsnapshot.ObjectID
	last uint64
}

// baseLastInodeLocked returns the highest inode number in the diff base of
// branchID, whose graph root is base, or 0 if the base holds no inode.
//
// Preconditions: operationMu is locked.
func (r *Repository) baseLastInodeLocked(branchID string, base ttcsnapshot.ObjectID) (uint64, error) {
	if limit, ok := r.baseLimits[branchID]; ok && limit.root == base {
		return limit.last, nil
	}
	last, _, err := r.graph.FilesystemLastInode(base)
	if err != nil {
		return 0, err
	}
	if r.baseLimits == nil {
		r.baseLimits = make(map[string]baseInodeLimit)
	}
	r.baseLimits[branchID] = baseInodeLimit{root: base, last: last}
	return last, nil
}

// hollowBaseFilesLocked takes the objects of regular files out of the diff
// base of branch: for each inode number in keep, the base's record of the
// inode stops naming its object, unless the branch still holds it there,
// which is the object keep maps the number to (none if the branch deleted
// the inode or is about to replace its object), or the file is smaller than
// baseFileMinimumBytes. The record keeps the inode's metadata, which is what
// diff compares, and an object that nothing else holds is reclaimed once the
// graph is durable.
//
// A base that it fails to change, as while an authority handoff has frozen
// the graph's references, or one whose metadata a remote source must send
// that cannot, keeps the objects, as every base did before: the error is
// returned for tests, and callers go on without.
//
// Preconditions: operationMu and the repository flock are held.
func (r *Repository) hollowBaseFilesLocked(branch Branch, keep map[uint64]ttcsnapshot.ObjectID) error {
	if r.info.Clustered || len(keep) == 0 {
		return nil
	}
	name := graphBaseRootName(branch.ID)
	base, ok := r.graph.Root(name)
	if !ok {
		return nil
	}
	last, err := r.baseLastInodeLocked(branch.ID, base)
	if err != nil {
		return fmt.Errorf("reading branch %q's diff base: %w", branch.ID, err)
	}
	numbers := make([]uint64, 0, len(keep))
	for number := range keep {
		// An inode made since the base was taken is not in it.
		if number <= last {
			numbers = append(numbers, number)
		}
	}
	if len(numbers) == 0 {
		return nil
	}
	slices.Sort(numbers)
	var operations []ttcsnapshot.FilesystemOperation
	for _, number := range numbers {
		record, found, err := r.graph.FilesystemInode(base, number)
		if err != nil {
			return fmt.Errorf("reading branch %q's diff base: %w", branch.ID, err)
		}
		if !found || record.Type != "regular" || record.File.IsZero() || record.Size < baseFileMinimumBytes || record.File == keep[number] {
			continue
		}
		record.File = ttcsnapshot.ObjectID{}
		operations = append(operations, ttcsnapshot.FilesystemOperation{PutInode: &record})
	}
	if len(operations) == 0 {
		return nil
	}
	root, reclaimed, err := r.graph.ApplyFilesystemAndReleasePinsReclaimed(
		ttcsnapshot.SnapshotID(branch.WorkingSnapshot), name, operations, nil)
	if err != nil {
		return fmt.Errorf("taking files' objects out of branch %q's diff base: %w", branch.ID, err)
	}
	r.baseLimits[branch.ID] = baseInodeLimit{root: root, last: last}
	// The branch's pointer file summarizes its roots, as it does after a
	// batch moved its tree: the next fence writes the new base there.
	r.metadataMu.Lock()
	state := r.metadata[branch.ID]
	r.metadataMu.Unlock()
	if state != nil {
		state.mu.Lock()
		state.branch.BaseRoot = root.String()
		state.mu.Unlock()
	}
	r.dirtyMu.Lock()
	if state != nil {
		if r.dirtyBranches == nil {
			r.dirtyBranches = make(map[string]*branchMetadata)
		}
		r.dirtyBranches[branch.ID] = state
	}
	if r.pendingReclaims == nil {
		r.pendingReclaims = make(map[string]ttcsnapshot.ObjectID)
	}
	for _, id := range reclaimed {
		r.pendingReclaims[id.String()] = id
	}
	r.dirtyMu.Unlock()
	return nil
}

// baseFileCandidates returns the numbers of the regular files whose objects
// ops replace or delete, as far as state shows the objects they had, and
// that were not smaller than baseFileMinimumBytes: their diff base records
// may name objects that the branch no longer holds (see
// hollowBaseFilesLocked).
//
// Preconditions: state.mu is locked, and ops are not applied to state yet.
func baseFileCandidates(state *branchMetadata, ops []metadataOp) []uint64 {
	var numbers []uint64
	for _, op := range ops {
		switch op.Kind {
		case metadataSetInode:
			if op.Inode == nil || op.Inode.Type != "regular" {
				continue
			}
			if old, known := state.inodes[op.Inode.Number]; known && (old.Object == op.Inode.Object || old.Size < baseFileMinimumBytes) {
				continue
			}
			numbers = append(numbers, op.Inode.Number)
		case metadataDeleteInode:
			if old, known := state.inodes[op.Number]; known && (old.Type != "regular" || old.Object == "" || old.Size < baseFileMinimumBytes) {
				continue
			}
			numbers = append(numbers, op.Number)
		}
	}
	return numbers
}
