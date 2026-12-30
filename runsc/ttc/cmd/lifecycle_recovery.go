// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"gvisor.dev/gvisor/pkg/ttcvolume"
	"gvisor.dev/gvisor/runsc/boot"
	"gvisor.dev/gvisor/runsc/specutils"
	ttcbundle "gvisor.dev/gvisor/runsc/ttc/bundle"
	"gvisor.dev/gvisor/runsc/ttc/cluster"
	ttcstorage "gvisor.dev/gvisor/runsc/ttc/storage"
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

// reconcileInterruptedClusterDehydrations rolls back the dehydrations of this
// cluster node's branches that an abrupt ttcd exit interrupted before they
// queued their publication, which the node's publication queue finishes or
// cancels: the records of those branches say they are dehydrating, and name
// no publication. Every command refused such a branch until its family was
// removed: an exec as dehydrating, a rehydration as running, as its placement
// still said, and a stop or a dehydration as dehydrated, as its Sentry said.
// A capture the Sentry holds, the Sentry rehydrates in place, as a standalone
// daemon's that it did not record (see
// reconcileInterruptedStandaloneLifecycles), and the branch is recorded as
// the Sentry then runs it, as it is if the Sentry runs it still; the images
// the dehydration left, which no publication names, go. A family a long
// operation works on, or whose Sentry is in a transition or cannot say, is
// left to a later reconciliation, and it reports false; a family whose
// runtime is gone, to the placement reconciliation.
func (b *runtimeBackend) reconcileInterruptedClusterDehydrations() (bool, error) {
	if b == nil || b.dataRoot == "" || b.distributedSource == nil || b.nodeID == "" {
		return true, nil
	}
	store := b.containerStore()
	containers, err := store.ListContainers()
	if err != nil {
		return false, err
	}
	var sandboxes map[string]struct{}
	complete := true
	for _, container := range containers {
		var interrupted []ttcbundle.BranchInfo
		for _, branch := range container.Branches {
			if normalizeLifecycleState(branch.State) == "dehydrating" && branch.PublicationID == "" && container.BranchNodeID(branch.ID) == b.nodeID {
				interrupted = append(interrupted, branch)
			}
		}
		if len(interrupted) == 0 {
			continue
		}
		if _, busy := b.operations.lookup(container.ID); busy {
			complete = false
			continue
		}
		if sandboxes == nil {
			if sandboxes, err = b.runtimeSandboxIDs(); err != nil {
				return false, err
			}
		}
		if _, ok := sandboxes[container.ID]; !ok {
			continue
		}
		runtimeBranches, err := b.runtimeBranches(container.ID)
		if err != nil {
			complete = false
			continue
		}
		for _, branch := range interrupted {
			target := selector{container: container.ID, branch: branch.ID}
			state := ""
			for _, current := range runtimeBranches {
				if current.ID == branch.ID {
					state = normalizeLifecycleState(current.State)
				}
			}
			switch state {
			case "dehydrated":
				if _, err := b.command("timetravel", container.ID, "rehydrate", branch.ID); err != nil {
					return false, fmt.Errorf("rolling back the interrupted dehydration of %s: %w", target, err)
				}
				if state, err = b.runtimeBranchState(target); err != nil {
					return false, fmt.Errorf("reading the rolled-back dehydration of %s: %w", target, err)
				}
				if state != "running" && state != "paused" {
					return false, fmt.Errorf("the rolled-back dehydration of %s reached state %q", target, state)
				}
			case "running", "paused":
			case "dehydrating", "rehydrating", "creating", "restarting":
				complete = false
				continue
			default:
				continue
			}
			if err := b.removeInterruptedDehydrationImages(container.ID, branch); err != nil {
				return false, fmt.Errorf("removing the interrupted dehydration image of %s: %w", target, err)
			}
			if err := store.UpdateBranchState(container.ID, branch.ID, state); err != nil {
				return false, fmt.Errorf("recording the rolled-back dehydration of %s: %w", target, err)
			}
		}
	}
	return complete, nil
}

// reconcileClusterPausedBranches resumes the branches of this cluster node's
// Sentries that the Sentry has paused but whose record runs them. A commit
// pauses its branch in the Sentry alone (see commit), and a pause pauses it
// before recording it: ttcd killed in between left the branch paused for
// good, though ps listed it running, and every exec of it was refused
// ("branch "main" is paused, not running"), and every commit, which pauses
// it first. The record decides, as a standalone daemon's does (see
// reconcileRuntimeBranchesWithRecords), where the cluster agrees that the
// branch runs on this node, in this incarnation, with nothing to publish
// (see clusterPlacesRunningHere), and no publication of it is queued. A
// branch a command is making is the command's. A family a long operation
// works on, or whose Sentry cannot say, and a node without execution
// authority, are left to a later reconciliation, and it reports false.
func (b *runtimeBackend) reconcileClusterPausedBranches() (bool, error) {
	if b == nil || b.dataRoot == "" || b.distributedSource == nil || b.nodeID == "" {
		return true, nil
	}
	runs := func(info ttcbundle.ContainerInfo, branch ttcbundle.BranchInfo) bool {
		return normalizeLifecycleState(branch.State) == "running" && branch.PublicationID == "" && info.BranchNodeID(branch.ID) == b.nodeID
	}
	containers, err := b.containerStore().ListContainers()
	if err != nil {
		return false, err
	}
	var candidates []ttcbundle.ContainerInfo
	for _, info := range containers {
		if slices.ContainsFunc(info.Branches, func(branch ttcbundle.BranchInfo) bool { return runs(info, branch) }) {
			candidates = append(candidates, info)
		}
	}
	if len(candidates) == 0 {
		return true, nil
	}
	sandboxes, err := b.runtimeSandboxIDs()
	if err != nil {
		return false, err
	}
	var pending []ttcstorage.Intent
	if b.publicationQueue != nil {
		if pending, err = b.publicationQueue.Pending(); err != nil {
			return false, err
		}
	}
	// The authority is read once, and only for a branch to resume.
	var state *cluster.AuthorityState
	authority := func() (*cluster.AuthorityState, error) {
		if state != nil {
			return state, nil
		}
		if b.distributedSource.authority != nil {
			read, err := b.distributedSource.authority.AuthorityStateOf(cluster.PlacementsWithOwners)
			if err != nil {
				return nil, err
			}
			state = read
			return state, nil
		}
		node, err := b.distributedSource.directory.Lookup(b.nodeID)
		if err != nil {
			return nil, err
		}
		placements, err := b.placementCatalog()
		if err != nil {
			return nil, err
		}
		records, err := placements.List()
		if err != nil {
			return nil, err
		}
		read := cluster.NewAuthorityState()
		read.Nodes[b.nodeID] = *node
		for _, record := range records {
			read.Placements[record.FamilyID+"\x00"+record.BranchID] = record
		}
		state = read
		return state, nil
	}
	complete := true
	var result error
	for _, info := range candidates {
		if _, ok := sandboxes[info.ID]; !ok {
			continue
		}
		if _, busy := b.operations.lookup(info.ID); busy {
			complete = false
			continue
		}
		runtimeBranches, err := b.runtimeBranches(info.ID)
		if err != nil {
			complete = false
			continue
		}
		for _, runtime := range runtimeBranches {
			if normalizeLifecycleState(runtime.State) != "paused" || b.operations.beingMade(info.ID, runtime.ID) {
				continue
			}
			branch, err := persistentBranchInfo(info, runtime.ID)
			if err != nil || !runs(info, branch) {
				continue
			}
			if slices.ContainsFunc(pending, func(intent ttcstorage.Intent) bool {
				return intent.Container == info.ID && intent.Branch == branch.ID
			}) {
				continue
			}
			state, err := authority()
			if err != nil {
				return false, fmt.Errorf("reading the placements of paused branches: %w", err)
			}
			node := state.Nodes[b.nodeID]
			if node.State != cluster.NodeReady && node.State != cluster.NodePressured && node.State != cluster.NodeDraining {
				return false, nil
			}
			if !clusterPlacesRunningHere(state, b.nodeID, info.ID, branch.ID) {
				continue
			}
			if _, err := b.command("timetravel", info.ID, "resume", branch.ID); err != nil {
				result = errors.Join(result, fmt.Errorf("resuming %s@%s, which its record runs: %w", info.Name, branch.ID, err))
			}
		}
	}
	return complete, result
}

// clusterPlacesRunningHere reports whether state places the branch of the
// physical runtime container@branch running on node nodeID, in the node's
// incarnation, with nothing to publish: what reconcileClusterPausedBranches
// needs to resume a branch the Sentry paused.
func clusterPlacesRunningHere(state *cluster.AuthorityState, nodeID, container, branch string) bool {
	node, ok := state.Nodes[nodeID]
	if !ok {
		return false
	}
	family, logical, found := logicalPlacementForPhysicalRuntime(state, container, branch)
	if !found {
		return false
	}
	key := family + "\x00" + logical
	if authority, ok := state.Branches[key]; ok && (authority.Corrupted || authority.PublicationID != "" || normalizeLifecycleState(authority.Lifecycle) != "running") {
		return false
	}
	placement := state.Placements[key]
	return placement.State == cluster.PlacementRunning && placement.OwnerNode == nodeID && placement.OwnerIncarnation == node.Incarnation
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
// that its record runs is resumed, and one it runs that its record has paused
// is paused: a resume that ttcd did not record left one that ps listed as
// running, that exec refused as paused, and a resume as running. A branch the
// Sentry runs that its record has dehydrated is the exception, recorded as it
// runs: see completeInterruptedRehydration. A branch its record runs or
// pauses that the Sentry does not have, and of which no filesystem is left,
// a removal left: see finishInterruptedRemovals. A branch a command here is
// making is its own, and so is a family a long operation works on. A cluster node's runtimes
// are cleanupNonOwnedRuntimeBranches', and their paused branches
// reconcileClusterPausedBranches'. It reports false while a long operation
// works, or a rehydration's runsc, which outlives ttcd, does, for the daemon
// to reconcile again.
func (b *runtimeBackend) reconcileRuntimeBranchesWithRecords() (bool, error) {
	if b == nil || b.dataRoot == "" || b.nodeID != "" {
		return true, nil
	}
	store := b.containerStore()
	records, err := store.ListContainers()
	if err != nil {
		return false, err
	}
	if len(records) == 0 {
		return true, nil
	}
	recordByID := make(map[string]ttcbundle.ContainerInfo, len(records))
	for _, info := range records {
		recordByID[info.ID] = info
	}
	runtimes, err := b.listRuntimeFamilies()
	if err != nil {
		return false, err
	}
	complete := true
	var result error
	for _, runtime := range runtimes {
		// A runtime that could not list its branches may run any.
		if runtime.Error != "" {
			continue
		}
		if _, busy := b.operations.lookup(runtime.ID); busy {
			complete = false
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
			if branch.State == "running" && normalizeLifecycleState(recorded.State) == "paused" {
				if _, err := b.command("timetravel", info.ID, "pause", branch.ID); err != nil {
					result = errors.Join(result, fmt.Errorf("pausing %s@%s, which its record pauses: %w", info.Name, branch.ID, err))
				}
			}
			if normalizeLifecycleState(recorded.State) != "dehydrated" {
				continue
			}
			if branch.State == "rehydrating" {
				complete = false
			} else if rehydratedBranch(info, branch) {
				if err := b.completeInterruptedRehydration(info, recorded, branch.State); err != nil {
					result = errors.Join(result, fmt.Errorf("recording the rehydration of %s@%s: %w", info.Name, branch.ID, err))
				}
			}
		}
		if err := b.finishInterruptedRemovals(info, runtime); err != nil {
			result = errors.Join(result, err)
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
	return complete, result
}

// finishInterruptedRemovals finishes the removal of each branch that info,
// the record of a family whose live Sentry listed its branches in runtime,
// runs or pauses, but that the Sentry does not have, and of which no
// repository of the family keeps a filesystem branch. A removal destroys its
// branch in the Sentry, and its filesystems and artifacts, before it removes
// the branch's record: one whose record could not be written, as on a full
// disk, or that ttcd was killed in, left a branch that ps listed as running,
// and that exec could not find ("branch "f1" does not exist"), after a
// restart too, until the removal was made again. A branch whose init exited,
// as a stop that could not record the exit left one, keeps its filesystems,
// and its wait status, from which reconcileObservedInitExits records its
// exit. A branch the Sentry has under another name, as a rename left it,
// keeps its filesystems too. A branch a command here is making, or another
// request is removing, is the command's.
// A record none of whose branches the Sentry has is left as it is.
func (b *runtimeBackend) finishInterruptedRemovals(info ttcbundle.ContainerInfo, runtime Family) error {
	listed := make(map[string]bool, len(runtime.Branches))
	for _, branch := range runtime.Branches {
		listed[branch.ID] = true
	}
	if !slices.ContainsFunc(info.Branches, func(branch ttcbundle.BranchInfo) bool { return listed[branch.ID] }) {
		return nil
	}
	store := b.containerStore()
	var result error
	for _, branch := range info.Branches {
		switch normalizeLifecycleState(branch.State) {
		case "running", "paused":
		default:
			continue
		}
		if listed[branch.ID] || b.operations.beingMade(info.ID, branch.ID) || b.operations.beingRemoved(info.ID, branch.ID, b) {
			continue
		}
		paths := store.BranchConsolePathsOf(info.ID, branch.ID)
		if _, exited, err := readConsoleWaitStatus(paths.WaitStatus); err != nil || exited {
			result = errors.Join(result, err)
			continue
		}
		if removed, err := store.BranchFilesystemsRemoved(info.ID, branch); err != nil || !removed {
			result = errors.Join(result, err)
			continue
		}
		if err := b.finishRemoval(info, branch, paths); err != nil {
			result = errors.Join(result, fmt.Errorf("finishing the removal of %s@%s: %w", info.Name, branch.ID, err))
		}
	}
	return result
}

// finishRemoval does for branch of info, which the family's Sentry has no
// more, and whose filesystems are gone, what its removal does after it
// destroys the branch in the Sentry, as the removal made again does: it stops
// following its console, stops its published ports, releases what backed it,
// and removes its artifacts and its record.
func (b *runtimeBackend) finishRemoval(info ttcbundle.ContainerInfo, branch ttcbundle.BranchInfo, paths ttcbundle.ConsolePaths) error {
	if err := b.stopConsoleDrain(paths); err != nil {
		return fmt.Errorf("stopping its console follower: %w", err)
	}
	portErr := b.stopPublishedPortsForBranch(info, branch.ID)
	if err := b.reclaimBranchBacking(info, branch); err != nil {
		return errors.Join(fmt.Errorf("reclaiming its backing: %w", err), portErr)
	}
	store := b.containerStore()
	if err := store.RemoveBranchArtifacts(info.ID, branch); err != nil {
		return errors.Join(fmt.Errorf("removing its artifacts: %w", err), portErr)
	}
	if err := store.RemoveBranchRecord(info.ID, branch.ID); err != nil {
		return errors.Join(fmt.Errorf("removing its record: %w", err), portErr)
	}
	return portErr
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

// rehydratedBranch reports whether runtime, a branch of info's Sentry that
// info has dehydrated, is as a rehydration left it. A rehydration in a Sentry
// that runs a branch of the family, from the capture the Sentry holds or from
// the image, leaves the branch as it was captured, running or paused. One
// that makes the family's runtime anew, for a family info has no live branch
// of, restores the branch paused, then starts the runtime and runs the branch:
// killed before that, it left a branch that has not run, or one without an
// init process yet, and deleteRuntimeIfProcessFree removes the runtime, as the
// image restores the branch as well.
func rehydratedBranch(info ttcbundle.ContainerInfo, runtime Branch) bool {
	if runtime.InitPID <= 0 {
		return false
	}
	return runtime.State == "running" || (runtime.State == "paused" && !persistentFamilyProcessFree(info))
}

// completeInterruptedRehydration records branch, which its record has
// dehydrated, in state, in which the Sentry runs it as a rehydration left it.
// A rehydration runs its branch in the Sentry before ttcd records it: ttcd
// killed in between left a branch that ps listed as running, that exec
// refused as dehydrated and a second rehydration as running, until the family
// was removed. The record cannot decide here. The Sentry consumed the capture
// it held, and a branch restored from its image may have gone on from it, its
// filesystems with it: made to run that image again, it would find them
// changed under it. So the rehydration is completed as it would have been.
func (b *runtimeBackend) completeInterruptedRehydration(info ttcbundle.ContainerInfo, branch ttcbundle.BranchInfo, state string) error {
	store := b.containerStore()
	// A restore from the image named the filesystems as its capture did:
	// see CommitActiveRepositoryRestoreIDs.
	if err := store.CommitActiveRepositoryRestoreIDsOf(info); err != nil {
		return err
	}
	if err := store.RecordBranchActivation(info.ID, branch.ID, state, b.nodeID); err != nil {
		return err
	}
	b.releaseConsumedStandaloneMemoryBacking(selector{container: info.ID, branch: branch.ID}, branch)
	b.retainRehydrationPageSource(info.ID, branch, "")
	return nil
}

// A command snapshots a branch's filesystems as branches of the family's
// repositories, which it removes once done: a commit its root filesystem,
// whose layer it writes from the snapshot, and a stop of a paused branch every
// repository. A snapshot's branch is its prefix and 24 random hex digits.
const (
	commitSnapshotPrefix     = "commit-"
	pausedStopSnapshotPrefix = "paused-stop-"
)

// temporarySnapshotBranch returns a new name for a snapshot with prefix.
func temporarySnapshotBranch(prefix string) (string, error) {
	var random [12]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(random[:]), nil
}

// isTemporarySnapshotBranch reports whether id is a name that
// temporarySnapshotBranch returns.
func isTemporarySnapshotBranch(id string) bool {
	for _, prefix := range []string{commitSnapshotPrefix, pausedStopSnapshotPrefix} {
		if random, ok := strings.CutPrefix(id, prefix); ok && len(random) == 24 && strings.ToLower(random) == random {
			if _, err := hex.DecodeString(random); err == nil {
				return true
			}
		}
	}
	return false
}

// reconcileTemporarySnapshots removes from a standalone daemon's repositories
// the snapshots of the commands an abrupt ttcd exit cut short. A commit, or a
// stop of a paused branch, removes its snapshot once done: ttcd killed before
// that left it, and the space of every file the branch changed since, until
// the family was removed. A long operation's family is its own, and a branch
// a record names is kept whatever its name.
func (b *runtimeBackend) reconcileTemporarySnapshots() error {
	if b == nil || b.dataRoot == "" || b.nodeID != "" {
		return nil
	}
	store := b.containerStore()
	records, err := store.ListContainers()
	if err != nil {
		return err
	}
	// A repository may be several families', as a named volume is.
	named := make(map[string]bool)
	for _, info := range records {
		for _, branch := range info.Branches {
			named[branch.ID] = true
			named[branch.FilesystemBranch] = true
		}
	}
	var result error
	seen := make(map[string]bool)
	for _, info := range records {
		if _, busy := b.operations.lookup(info.ID); busy {
			continue
		}
		spec, err := store.LoadSpecOf(info)
		if err != nil {
			result = errors.Join(result, fmt.Errorf("loading the spec of %s: %w", info.Name, err))
			continue
		}
		configs, err := specutils.TTCVolumeRepositories(spec)
		if err != nil {
			result = errors.Join(result, fmt.Errorf("reading the repositories of %s: %w", info.Name, err))
			continue
		}
		for _, config := range configs {
			path := filepath.Clean(config.Path)
			if seen[path] {
				continue
			}
			seen[path] = true
			ids, err := ttcvolume.BranchIDs(path)
			if err != nil {
				// A repository not here, as a dehydrated family's may not be,
				// has nothing of this node's commands.
				if !errors.Is(err, os.ErrNotExist) {
					result = errors.Join(result, fmt.Errorf("listing the branches of %s: %w", path, err))
				}
				continue
			}
			var stale []string
			for _, id := range ids {
				if isTemporarySnapshotBranch(id) && !named[id] {
					stale = append(stale, id)
				}
			}
			if len(stale) == 0 {
				continue
			}
			repository, err := ttcvolume.OpenRepository(path, ttcvolume.CopyMode(config.CopyMode))
			if err != nil {
				result = errors.Join(result, fmt.Errorf("opening %s: %w", path, err))
				continue
			}
			removed := false
			for _, id := range stale {
				if err := repository.RemoveBranch(id); err != nil && !errors.Is(err, os.ErrNotExist) {
					result = errors.Join(result, fmt.Errorf("removing snapshot %s of %s: %w", id, path, err))
				} else if err == nil {
					removed = true
				}
			}
			if removed {
				if err := repository.GarbageCollect(); err != nil {
					result = errors.Join(result, fmt.Errorf("collecting %s: %w", path, err))
				}
			}
			result = errors.Join(result, repository.Close())
		}
	}
	return result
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

// standaloneDehydrationCaptureComplete reports whether branch's record, that
// of a branch whose dehydration was interrupted, names the dehydration's
// capture: the dehydration publishes the capture's image in the branch's
// dehydrated directory first, and then records the capture's roots. Until it
// does, the record of a rehydrated branch names the image the branch was
// rehydrated from, or a prune of it, with its control root while the Kernel
// still reads from that image, so the published image must be of the record's
// snapshot. Taken for the capture, the image a branch was rehydrated from had
// its record committed dehydrated, the runtime that held the capture deleted,
// and the capture's roots, which no record named, released: the branch could
// not be rehydrated, "branch ... has no local capture or committed shared
// manifest".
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
	control, err := os.ReadFile(filepath.Join(dir, "control.json"))
	if err != nil {
		return false
	}
	var capture boot.BranchDehydrateInfo
	if err := json.Unmarshal(control, &capture); err != nil {
		return false
	}
	return capture.SnapshotID == branch.SnapshotID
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
