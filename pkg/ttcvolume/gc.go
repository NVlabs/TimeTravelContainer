// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ttcvolume

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/hostthread"
	"gvisor.dev/gvisor/pkg/ttcsnapshot"
)

// ErrEmptyRepository reports a repository whose last branch pointer was
// already removed by the runtime before daemon-side lifecycle cleanup. The
// caller may remove a family-private repository as a whole; named repositories
// retain the error because losing their canonical pointer is corruption.
var ErrEmptyRepository = errors.New("repository has no published branches")

// GarbageCollect removes graph metadata and data objects that are unreachable
// from every published branch pointer. Repository mutation and collection use
// the same cross-process flock, so a concurrent Sentry fork or write either
// precedes the reachability scan or follows all removals.
//
// GarbageCollect requires a path-backed Repository opened by Manager. Donated
// Sentry repositories intentionally omit their host path and only unlink
// branch pointers; ttcd performs collection after the Kernel is gone.
func (r *Repository) GarbageCollect() error {
	_, err := r.GarbageCollectIdle()
	return err
}

// GraphVersion returns the version of the repository's graph as it is now,
// which ttcsnapshot.GraphUnchanged checks later without opening the
// repository.
func (r *Repository) GraphVersion() (ttcsnapshot.GraphVersion, error) {
	var version ttcsnapshot.GraphVersion
	err := r.withLock(func() error {
		var err error
		version, err = r.graph.Version()
		return err
	})
	return version, err
}

// GarbageCollectIdle is GarbageCollect, and reports whether it collected: it
// passes over a repository a runtime has open.
func (r *Repository) GarbageCollectIdle() (bool, error) {
	if r == nil || r.path == "" {
		return false, errors.New("garbage collection requires a path-backed repository")
	}
	// A live Sentry may have installed complete bulk bytes whose corresponding
	// graph objects are intentionally still in its bounded metadata batch. That
	// process-local tail is invisible to a separately opened manager handle.
	// Skip this maintenance pass while any descriptor-backed runtime holds a
	// shared lifecycle lease; the Sentry flushes the tail on close, and a later
	// pass (including crash recovery) can then collect safely.
	active, err := os.OpenFile(filepath.Join(r.path, "active.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return false, fmt.Errorf("opening repository lifecycle lock: %w", err)
	}
	if err := unix.Flock(int(active.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		closeErr := active.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return false, closeErr
		}
		return false, errors.Join(fmt.Errorf("locking repository lifecycle: %w", err), closeErr)
	}
	defer func() {
		_ = unix.Flock(int(active.Fd()), unix.LOCK_UN)
		_ = active.Close()
	}()
	return true, r.withLock(func() error { return r.garbageCollectLocked(true) })
}

// RepositoryLeased reports whether a runtime holds the lifecycle lease of the
// repository at path, which makes GarbageCollectIdle skip it, without opening
// the repository: an opening loads its whole graph with the graph's lock held,
// and the runtime's file operations waited for it, 0.8 s for a graph of
// 200,000 files, at each pass of a collection that then skipped it. A
// runtime may take the lease once this returns; GarbageCollectIdle looks
// again.
func RepositoryLeased(path string) (bool, error) {
	active, err := os.OpenFile(filepath.Join(path, "active.lock"), os.O_RDWR, 0)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("opening repository lifecycle lock: %w", err)
	}
	defer active.Close()
	if err := unix.Flock(int(active.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		if errors.Is(err, unix.EWOULDBLOCK) {
			return true, nil
		}
		return false, fmt.Errorf("probing repository lifecycle lock: %w", err)
	}
	return false, unix.Flock(int(active.Fd()), unix.LOCK_UN)
}

// GarbageCollectActive performs collection from a descriptor-backed runtime
// repository when this runtime is its only active user. The lifecycle lock is
// upgraded while holding the repository mutation lock, so another Sentry's
// unpublished metadata tail can never be mistaken for unreachable data. If a
// peer runtime also has the repository open, collection is safely deferred to
// a later branch teardown or manager-side pass.
func (r *Repository) GarbageCollectActive() (collected bool, result error) {
	return r.garbageCollectActive(false)
}

// GarbageCollectActiveFull is GarbageCollectActive, but it also removes the
// data objects that no graph object names, as a manager's full collection
// does: those of a branch that ttcd removed while this runtime had the
// repository open, which no collection of this runtime's own reclaims.
func (r *Repository) GarbageCollectActiveFull() (collected bool, result error) {
	return r.garbageCollectActive(true)
}

func (r *Repository) garbageCollectActive(full bool) (collected bool, result error) {
	if r == nil || r.activeLock == nil {
		return false, errors.New("active garbage collection requires a donated runtime repository")
	}
	err := r.withLock(func() (innerErr error) {
		fd := int(r.activeLock.Fd())
		if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
			// flock upgrades are not guaranteed to retain the old shared lock
			// after a failed conversion. Reacquire it before returning.
			relockErr := hostthread.Flock(fd, unix.LOCK_SH)
			if errors.Is(err, unix.EWOULDBLOCK) {
				return relockErr
			}
			return errors.Join(fmt.Errorf("upgrading repository lifecycle lock: %w", err), relockErr)
		}
		defer func() {
			innerErr = errors.Join(innerErr, hostthread.Flock(fd, unix.LOCK_SH))
		}()
		if err := r.garbageCollectLocked(full); err != nil {
			return err
		}
		collected = true
		return nil
	})
	return collected, err
}

func (r *Repository) branchNamesLocked() ([]string, error) {
	branchDir, err := r.openFile("branches", os.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		return nil, err
	}
	names, readErr := branchDir.Readdirnames(-1)
	closeErr := branchDir.Close()
	if readErr != nil || closeErr != nil {
		return nil, errors.Join(readErr, closeErr)
	}
	return names, nil
}

// garbageCollectLocked collects what no branch reaches. A full collection
// reads every data object's name to find what to remove; otherwise only the
// data of what this collection freed goes, as after a runtime's branch
// removal, and a manager's full collection later finds the rest.
func (r *Repository) garbageCollectLocked(full bool) error {
	if err := r.flushAllMetadataBatchesLocked(); err != nil {
		return fmt.Errorf("publishing metadata before garbage collection: %w", err)
	}
	names, err := r.branchNamesLocked()
	if err != nil {
		return err
	}
	liveBranchIDs := make(map[string]struct{})
	var retainedOrigins []ttcsnapshot.SnapshotID
	for _, name := range names {
		if !strings.HasSuffix(name, ".json") {
			continue
		}
		id := strings.TrimSuffix(name, ".json")
		if err := validateName(id, "branch"); err != nil {
			return fmt.Errorf("invalid branch pointer %q during garbage collection: %w", name, err)
		}
		branch, err := r.readBranch(id)
		if err != nil {
			return err
		}
		liveBranchIDs[id] = struct{}{}
		retainedOrigins = append(retainedOrigins, ttcsnapshot.SnapshotID(branch.WorkingSnapshot))
		// The origin a branch expands its lazy catalog into owns no object
		// once the branch's writes have copied out all it reached of the
		// catalog, but the branch names it still, and every later attachment
		// of the catalog needs it working. Collected, the restart of a branch
		// of a cluster family right after it exited failed, as did every
		// later one, and the branch's next publication retried for good,
		// "deferred TTC catalog expansion origin N is not working".
		if branch.RemoteCatalogSnapshot != 0 {
			retainedOrigins = append(retainedOrigins, ttcsnapshot.SnapshotID(branch.RemoteCatalogSnapshot))
		}
	}
	if len(liveBranchIDs) == 0 {
		return ErrEmptyRepository
	}

	// Drop decoded state for removed branch IDs before graph collection.
	r.metadataMu.Lock()
	for id := range r.metadata {
		if _, ok := liveBranchIDs[id]; !ok {
			delete(r.metadata, id)
		}
	}
	r.metadataMu.Unlock()

	for {
		collected, err := r.graph.Collect(1024)
		if err != nil {
			return err
		}
		if collected == 0 {
			break
		}
	}
	if _, err := r.graph.CollectEmptySnapshots(retainedOrigins); err != nil {
		return err
	}
	// A repository's graph commits are durable only at a sync: make the
	// collection so before removing what it collected, which a crash must not
	// bring back without its data.
	if err := r.graph.Sync(); err != nil {
		return err
	}
	collected := r.graph.TakeCollectedBulk()
	if full {
		_, _, err = r.data.ReclaimUnreferenced(r.graph)
	} else {
		_, err = r.data.ReclaimCollected(r.graph, collected)
	}
	if err != nil {
		return err
	}
	// ReclaimUnreferenced may remove objects dirtied before their branch was
	// deleted. Drop only bookkeeping whose graph object is now absent; a later
	// durability fence must not try to reopen reclaimed payloads.
	r.dirtyMu.Lock()
	for name := range r.dirtyData {
		id, parseErr := ttcsnapshot.ParseObjectID(name)
		if parseErr != nil {
			continue
		}
		if _, ok := r.graph.Object(id); !ok {
			delete(r.dirtyData, name)
			delete(r.pendingReclaims, name)
		}
	}
	r.dirtyMu.Unlock()
	// A checkpoint costs in proportion to the whole graph: take one when the
	// journal has outgrown the last, as at other durability boundaries, not
	// after every collection. Removing a branch of 100,000 files spent 1 s
	// encoding the rest of the graph.
	if r.graph.CheckpointDue(reclaimJournalBytes) {
		return r.graph.CheckpointExternallyCoordinated()
	}
	return nil
}
