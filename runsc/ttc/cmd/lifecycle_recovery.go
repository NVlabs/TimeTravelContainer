// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	ttcbundle "gvisor.dev/gvisor/runsc/ttc/bundle"
)

// reconcileInterruptedStandaloneLifecycles repairs the two process-free
// dehydration commit windows that can survive an abrupt ttcd exit:
//
//  1. The Sentry captured the branch, but ttcd did not finish importing and
//     recording its graph roots. Rehydrate the still-owned capture and roll
//     persistent state back to the exact running/paused state remembered by
//     the Sentry.
//  2. The durable graph capture was recorded, but ttcd did not remove the now
//     process-free runtime shell. Commit the durable lifecycle and delete the
//     shell.
//
// It returns false without changing an actively transitioning Sentry so the
// daemon retries reconciliation on a later request. Clustered dehydration has
// additional authority/publication fences and is reconciled by its data plane.
func (b *runtimeBackend) reconcileInterruptedStandaloneLifecycles() (bool, error) {
	if b == nil || b.dataRoot == "" || b.distributedSource != nil {
		return true, nil
	}
	store := b.containerStore()
	containers, err := store.ListContainersForGC()
	if err != nil {
		return false, err
	}
	if len(containers) == 0 {
		return true, nil
	}
	runtimes, err := b.listRuntimeFamilies()
	if err != nil {
		return false, err
	}
	runtimeByID := make(map[string]Family, len(runtimes))
	for _, family := range runtimes {
		runtimeByID[family.ID] = family
	}
	complete := true
	for _, container := range containers {
		// A long operation's dehydration is in progress, not interrupted.
		if _, busy := b.operations.lookup(container.ID); busy {
			complete = false
			continue
		}
		runtime, runtimePresent := runtimeByID[container.ID]
		for _, branch := range container.Branches {
			if normalizeLifecycleState(branch.State) != "dehydrating" {
				continue
			}
			if !runtimePresent || runtimeFamilyUnavailable(runtime) {
				// No live in-Sentry capture remains. A fully recorded standalone
				// graph image is independently recoverable; otherwise the abrupt
				// runtime loss destroyed the only authoritative process state.
				state := "exited"
				if b.standaloneDehydrationCaptureComplete(container.ID, branch) {
					state = "dehydrated"
				} else if err := b.removeInterruptedDehydrationImages(container.ID, branch); err != nil {
					return false, fmt.Errorf("removing incomplete dehydration for %s@%s: %w", container.ID, branch.ID, err)
				}
				if err := store.UpdateBranchState(container.ID, branch.ID, state); err != nil {
					return false, fmt.Errorf("reconciling lost dehydration runtime for %s@%s: %w", container.ID, branch.ID, err)
				}
				continue
			}
			runtimeState := ""
			for _, current := range runtime.Branches {
				if current.ID == branch.ID {
					runtimeState = normalizeLifecycleState(current.State)
					break
				}
			}
			switch runtimeState {
			case "dehydrating", "rehydrating", "creating", "restarting":
				complete = false
				continue
			case "dehydrated":
				if b.standaloneDehydrationCaptureComplete(container.ID, branch) {
					if err := store.UpdateBranchState(container.ID, branch.ID, "dehydrated"); err != nil {
						return false, fmt.Errorf("committing recovered dehydration for %s@%s: %w", container.ID, branch.ID, err)
					}
					continue
				}
				if _, err := b.command("timetravel", container.ID, "rehydrate", branch.ID); err != nil {
					return false, fmt.Errorf("rolling back interrupted dehydration for %s@%s: %w", container.ID, branch.ID, err)
				}
				state, err := b.runtimeBranchState(selector{container: container.ID, branch: branch.ID})
				if err != nil {
					return false, fmt.Errorf("reading rolled-back dehydration state for %s@%s: %w", container.ID, branch.ID, err)
				}
				runtimeState = state
			case "running", "paused":
				// The Sentry already rolled back a failed capture before ttcd
				// exited; only its persistent transition marker remains.
			case "":
				complete = false
				continue
			default:
				return false, fmt.Errorf("interrupted dehydration for %s@%s has runtime state %q", container.ID, branch.ID, runtimeState)
			}
			if runtimeState != "running" && runtimeState != "paused" {
				return false, fmt.Errorf("rolled-back dehydration for %s@%s reached state %q", container.ID, branch.ID, runtimeState)
			}
			if err := b.removeInterruptedDehydrationImages(container.ID, branch); err != nil {
				return false, fmt.Errorf("removing interrupted dehydration image for %s@%s: %w", container.ID, branch.ID, err)
			}
			if err := store.UpdateBranchState(container.ID, branch.ID, runtimeState); err != nil {
				return false, fmt.Errorf("rolling back dehydration state for %s@%s: %w", container.ID, branch.ID, err)
			}
		}
	}

	// A crash after the durable lifecycle commit but before runsc delete leaves
	// a stopped shell that may still retain the complete in-Sentry capture. The
	// persistent record is authoritative at this point, so release every such
	// shell; this is idempotent across repeated daemon restarts.
	containers, err = store.ListContainersForGC()
	if err != nil {
		return false, err
	}
	for _, container := range containers {
		if _, busy := b.operations.lookup(container.ID); busy {
			complete = false
			continue
		}
		if err := b.deleteRuntimeIfProcessFree(container); err != nil {
			return false, err
		}
	}
	return complete, nil
}

// reconcileRuntimeBranchesWithRecords repairs the branches of a live
// standalone Sentry that an abrupt ttcd exit left unlike their records. A fork
// makes its branches in the Sentry before ttcd records them, as a checkpoint
// makes its hidden copy, and a rename renames the Sentry's branch before its
// record: ttcd killed in between left a branch that ps listed as running, that
// exec and rm could not find ("branch does not exist"), and whose name a fork
// could not take ("already exists"), until the whole family was removed. A
// commit pauses its branch in the Sentry alone. The record decides. A branch
// the Sentry renamed takes its recorded name back: it is known by its
// filesystem branch, which a rename keeps and a fork makes anew. A branch no
// record names is destroyed, and its filesystems and artifacts reclaimed, as a
// fork that fails to record its branches does. A branch the Sentry has paused
// that its record runs is resumed. A branch a command here is making is its
// own, and so is a family a long operation works on. A cluster node's runtimes
// are cleanupNonOwnedRuntimeBranches'.
func (b *runtimeBackend) reconcileRuntimeBranchesWithRecords() error {
	if b == nil || b.dataRoot == "" || b.nodeID != "" {
		return nil
	}
	store := b.containerStore()
	records, err := store.ListContainers()
	if err != nil {
		return err
	}
	if len(records) == 0 {
		return nil
	}
	recordByID := make(map[string]ttcbundle.ContainerInfo, len(records))
	for _, info := range records {
		recordByID[info.ID] = info
	}
	runtimes, err := b.listRuntimeFamilies()
	if err != nil {
		return err
	}
	var result error
	for _, runtime := range runtimes {
		// A runtime that could not list its branches may run any.
		if runtime.Error != "" {
			continue
		}
		if _, busy := b.operations.lookup(runtime.ID); busy {
			continue
		}
		// A runtime without a record is removed as such: see
		// removeOrphanRuntime.
		info, ok := recordByID[runtime.ID]
		if !ok {
			continue
		}
		unrecorded := make(map[string]bool)
		for _, branch := range runtime.Branches {
			if b.operations.beingMade(runtime.ID, branch.ID) {
				continue
			}
			recorded, err := persistentBranchInfo(info, branch.ID)
			if err != nil {
				unrecorded[branch.ID] = true
				continue
			}
			if branch.State == "paused" && normalizeLifecycleState(recorded.State) == "running" {
				if _, err := b.command("timetravel", info.ID, "resume", branch.ID); err != nil {
					result = errors.Join(result, fmt.Errorf("resuming %s@%s, which its record runs: %w", info.Name, branch.ID, err))
				}
			}
		}
		if len(unrecorded) == 0 {
			continue
		}
		branches, err := b.runtimeBranches(info.ID)
		if err != nil {
			result = errors.Join(result, fmt.Errorf("listing the branches of %s: %w", info.Name, err))
			continue
		}
		present := make(map[string]bool, len(branches))
		for _, branch := range branches {
			present[branch.ID] = true
		}
		recorded := make(map[string]bool, len(info.Branches))
		for _, branch := range info.Branches {
			recorded[branch.FilesystemBranch] = true
		}
		for _, branch := range branches {
			if !unrecorded[branch.ID] {
				continue
			}
			if name := renamedRuntimeBranch(info, branch, present); name != "" {
				if _, err := b.command("timetravel", info.ID, "rename", branch.ID, name); err != nil {
					result = errors.Join(result, fmt.Errorf("restoring the recorded name of %s@%s: %w", info.Name, name, err))
					continue
				}
				present[name] = true
				continue
			}
			if _, err := b.command("timetravel", info.ID, "destroy-reclaim", branch.ID); err != nil {
				result = errors.Join(result, fmt.Errorf("destroying unrecorded branch %s@%s: %w", info.Name, branch.ID, err))
				continue
			}
			// A fork's filesystem branch is its own. One a record names is
			// that branch's, and none would be every branch's: see
			// MemoryBranchKey.
			if branch.FilesystemBranch == "" || recorded[branch.FilesystemBranch] {
				continue
			}
			record := ttcbundle.BranchInfo{ID: branch.ID, FilesystemBranch: branch.FilesystemBranch}
			if err := store.RemoveBranchFilesystems(info.ID, record); err != nil {
				result = errors.Join(result, fmt.Errorf("reclaiming the filesystems of unrecorded branch %s@%s: %w", info.Name, branch.ID, err))
			}
			if err := store.RemoveBranchArtifacts(info.ID, record); err != nil {
				result = errors.Join(result, fmt.Errorf("removing the artifacts of unrecorded branch %s@%s: %w", info.Name, branch.ID, err))
			}
		}
	}
	return result
}

// renamedRuntimeBranch returns the recorded name of runtime, a branch of
// info's Sentry that no record names, if a rename left it under its new name
// before its record took it: the recorded branch of the same filesystem
// branch, which the Sentry holds under no name of its own. It is "" for any
// other branch, as for one without a filesystem branch, which every record
// names.
func renamedRuntimeBranch(info ttcbundle.ContainerInfo, runtime runscBranchInfo, present map[string]bool) string {
	for _, branch := range info.Branches {
		if branch.FilesystemBranch == runtime.FilesystemBranch && !present[branch.ID] {
			return branch.ID
		}
	}
	return ""
}

func (b *runtimeBackend) runtimeBranchState(target selector) (string, error) {
	branches, err := b.runtimeBranches(target.container)
	if err != nil {
		return "", err
	}
	for _, branch := range branches {
		if branch.ID == target.branch {
			return normalizeLifecycleState(branch.State), nil
		}
	}
	return "", fmt.Errorf("branch %q does not exist", target.branch)
}

func (b *runtimeBackend) standaloneDehydrationCaptureComplete(containerID string, branch ttcbundle.BranchInfo) bool {
	if branch.SnapshotID == 0 || len(branch.MemoryRoots) == 0 || len(branch.MemoryRootObjects) == 0 ||
		branch.ControlRoot == "" || branch.ControlRootObject == "" {
		return false
	}
	dir := existingMemoryBranchDir(b.activeDataRoot(), containerID, "dehydrated", branch)
	for _, name := range []string{"control.json", "metadata.state"} {
		info, err := os.Stat(filepath.Join(dir, name))
		if err != nil || !info.Mode().IsRegular() {
			return false
		}
	}
	return true
}

func (b *runtimeBackend) removeInterruptedDehydrationImages(containerID string, branch ttcbundle.BranchInfo) error {
	root := filepath.Join(b.activeDataRoot(), "containers", containerID, "memory", "dehydrated")
	key := ttcbundle.MemoryBranchKey(branch)
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Name() != key && !strings.HasPrefix(entry.Name(), "."+key+"-") {
			continue
		}
		if err := os.RemoveAll(filepath.Join(root, entry.Name())); err != nil {
			return err
		}
	}
	dir, err := os.Open(root)
	if err != nil {
		return err
	}
	err = dir.Sync()
	err = errors.Join(err, dir.Close())
	return err
}
