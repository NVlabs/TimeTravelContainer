// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package bundle

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"gvisor.dev/gvisor/pkg/ttcvolume"
	"gvisor.dev/gvisor/runsc/ttc/images"
)

func TestRetryStalePathRead(t *testing.T) {
	attempts := 0
	value, err := retryStalePathRead(func() (string, error) {
		attempts++
		if attempts < 3 {
			return "", &os.PathError{Op: "read", Path: "container.json", Err: syscall.ESTALE}
		}
		return "current", nil
	})
	if err != nil || value != "current" || attempts != 3 {
		t.Fatalf("retryStalePathRead()=(%q, %v) after %d attempts, want current after 3", value, err, attempts)
	}

	attempts = 0
	_, err = retryStalePathRead(func() (string, error) {
		attempts++
		return "", os.ErrPermission
	})
	if !errors.Is(err, os.ErrPermission) || attempts != 1 {
		t.Fatalf("non-ESTALE retry returned %v after %d attempts, want permission after 1", err, attempts)
	}
}

// writeCurrentContainerFixture fills fields that every current-format writer
// persists. Tests that intentionally exercise malformed metadata use writeJSON
// directly instead.
func writeCurrentContainerFixture(path string, input *ContainerInfo) error {
	info := *input
	info.Branches = append([]BranchInfo(nil), input.Branches...)
	if info.ID == "" {
		info.ID = filepath.Base(filepath.Dir(path))
	}
	if info.State == "" {
		info.State = "created"
	}
	if len(info.Branches) == 0 {
		info.Branches = []BranchInfo{{ID: "main", CreatedAt: info.CreatedAt}}
	}
	for i := range info.Branches {
		branch := &info.Branches[i]
		if branch.FilesystemBranch == "" {
			if branch.ID == "main" {
				branch.FilesystemBranch = ttcvolume.MainBranch
			} else {
				branch.FilesystemBranch = ttcvolume.ScopedBranchID(info.ID, branch.ID)
			}
		}
		if branch.State == "" {
			branch.State = info.State
		}
		if branch.StorageState == "" {
			branch.StorageState = "local"
		}
	}
	if !info.LiveForkEligible && info.LiveForkWaiver == "" {
		if info.NetworkMode == "host" {
			info.LiveForkWaiver = "test fixture explicitly waives live fork"
		} else {
			info.LiveForkEligible = true
		}
	}
	return writeJSON(path, &info)
}

// A restore publishes its record only if every load of the container takes
// it: one that the loader refused, as an edited archive's, could be neither
// loaded nor removed, and every start of the daemon after failed.
func TestCheckNewContainerRecord(t *testing.T) {
	record := func() ContainerInfo {
		return ContainerInfo{
			ID: "restored", Name: "restored", BundleDir: "/ttc/containers/restored/bundle",
			State: "created", LiveForkEligible: true,
			Branches: []BranchInfo{{ID: "main", FilesystemBranch: ttcvolume.MainBranch, State: "created", StorageState: "local"}},
		}
	}
	valid := record()
	if err := checkNewContainerRecord("restored", &valid); err != nil {
		t.Fatalf("a record that loads: %v", err)
	}
	invalidTimeout := -2
	for _, test := range []struct {
		name   string
		change func(*ContainerInfo)
	}{
		{"log driver", func(info *ContainerInfo) { info.LogDriver = "syslog" }},
		{"no waiver", func(info *ContainerInfo) { info.LiveForkEligible = false }},
		{"stop timeout", func(info *ContainerInfo) { info.StopTimeout = &invalidTimeout }},
		{"another key", func(info *ContainerInfo) { info.ID = "another" }},
	} {
		info := record()
		test.change(&info)
		if err := checkNewContainerRecord("restored", &info); err == nil {
			t.Errorf("%s: a record that no load takes was taken", test.name)
		}
	}
}

func TestMarkedRootRejectsLegacyContainerMetadata(t *testing.T) {
	root := t.TempDir()
	marker, err := json.Marshal(map[string]any{"version": 2, "schema": "ttc-root", "role": "standalone-authority"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".ttc-root-format"), marker, 0600); err != nil {
		t.Fatal(err)
	}
	containerDir := filepath.Join(root, "containers", "container-id")
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	store := Store{Root: root}
	info := ContainerInfo{ID: "container-id", Name: "example", BundleDir: bundleDir, State: "created"}
	if err := writeJSON(filepath.Join(containerDir, "container.json"), &info); err != nil {
		t.Fatal(err)
	}
	if _, err := store.LoadContainer(info.ID); err == nil {
		t.Fatal("marked root synthesized a missing legacy branch")
	}
	info.Branches = []BranchInfo{{ID: "main", State: "created", StorageState: "local"}}
	if err := writeJSON(filepath.Join(containerDir, "container.json"), &info); err != nil {
		t.Fatal(err)
	}
	if _, err := store.LoadContainer(info.ID); err == nil {
		t.Fatal("marked root synthesized a missing filesystem identity")
	}
	info.Branches[0].FilesystemBranch = "main"
	if err := writeJSON(filepath.Join(containerDir, "container.json"), &info); err != nil {
		t.Fatal(err)
	}
	if _, err := store.LoadContainer(info.ID); err == nil {
		t.Fatal("marked root synthesized omitted live-fork eligibility")
	}
}

func TestCompareAndSwapBranchNodeIDDoesNotInheritFamilyOwner(t *testing.T) {
	root := t.TempDir()
	containerDir := filepath.Join(root, "containers", "container-id")
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeCurrentContainerFixture(filepath.Join(containerDir, "container.json"), &ContainerInfo{
		ID: "container-id", Name: "example", BundleDir: bundleDir, NodeID: "node-a",
		Branches: []BranchInfo{{ID: "main", NodeID: "node-b"}},
	}); err != nil {
		t.Fatal(err)
	}
	store := Store{Root: root}
	if err := store.CompareAndSwapBranchNodeID("example", "main", "node-b", "node-c"); err != nil {
		t.Fatal(err)
	}
	info, err := store.LoadContainer("example")
	if err != nil || info.BranchNodeID("main") != "node-c" || info.NodeID != "node-a" {
		t.Fatalf("branch placement=(%+v, %v)", info, err)
	}
	if err := store.RecordBranch("example", BranchInfo{ID: "child", ParentID: "main", FilesystemBranch: ttcvolume.ScopedBranchID("container-id", "child"), State: "running", StorageState: "local"}); err != nil {
		t.Fatal(err)
	}
	info, err = store.LoadContainer("example")
	if err != nil || info.BranchNodeID("child") != "" {
		t.Fatalf("ownerless branch inherited family placement: (%+v, %v)", info, err)
	}
}

// The record of a physical runtime keeps its last branch, with which it goes
// whole: a removal of the branch's record is refused as ErrLastPhysicalBranch,
// which tells destroy to remove the runtime's record instead.
func TestRemoveBranchRecordKeepsAPhysicalRuntimesLastBranch(t *testing.T) {
	root := t.TempDir()
	id := "fork-f886bebbd48d849a6a46affa8ffd2e77"
	containerDir := filepath.Join(root, "containers", id)
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeCurrentContainerFixture(filepath.Join(containerDir, "container.json"), &ContainerInfo{
		ID: id, Name: id, BundleDir: bundleDir, DistributedFamilyID: "family-id", DistributedPhysicalRuntime: true, State: "running",
		Branches: []BranchInfo{{ID: "a", State: "dehydrated"}, {ID: "b", ParentID: "a", State: "running"}},
	}); err != nil {
		t.Fatal(err)
	}
	store := Store{Root: root}
	if err := store.RemoveBranchRecord(id, "a"); err != nil {
		t.Fatalf("removing a branch beside another: %v", err)
	}
	if err := store.RemoveBranchRecord(id, "b"); !errors.Is(err, ErrLastPhysicalBranch) {
		t.Fatalf("removing the last branch: %v, want ErrLastPhysicalBranch", err)
	}
	info, err := store.LoadRuntimeContainer(id)
	if err != nil || len(info.Branches) != 1 || info.Branches[0].ID != "b" {
		t.Fatalf("after the refusal, branches %+v (%v), want b alone", info.Branches, err)
	}
}

func TestClearBranchMemoryGraphIfIsGenerationFenced(t *testing.T) {
	root := t.TempDir()
	containerDir := filepath.Join(root, "containers", "container-id")
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	wantRoots := []string{"memory/7/resource-0000"}
	wantObjects := []string{"0000000000000007-03-0000000000000001"}
	wantControlRoot := "control/capture/0000000000000007"
	wantControlObject := "0000000000000007-07-0000000000000002"
	if err := writeCurrentContainerFixture(filepath.Join(containerDir, "container.json"), &ContainerInfo{
		ID: "container-id", Name: "example", BundleDir: bundleDir,
		Branches: []BranchInfo{{
			ID: "main", SnapshotID: 7, MemoryRoots: wantRoots,
			MemoryRootObjects: wantObjects, DistributedGraphReferenceOperation: "retain-7",
			ControlRoot: wantControlRoot, ControlRootObject: wantControlObject,
		}},
	}); err != nil {
		t.Fatal(err)
	}
	store := Store{Root: root}
	cleared, err := store.ClearBranchMemoryGraphIf("example", "main", 6, wantRoots, wantObjects, "retain-7")
	if err != nil || cleared {
		t.Fatalf("stale snapshot clear=(%t, %v), want false, nil", cleared, err)
	}
	cleared, err = store.ClearBranchMemoryGraphIf("example", "main", 7, wantRoots, wantObjects, "retain-7")
	if err != nil || !cleared {
		t.Fatalf("matching snapshot clear=(%t, %v), want true, nil", cleared, err)
	}
	info, err := store.LoadContainer("example")
	if err != nil {
		t.Fatal(err)
	}
	branch := info.Branches[0]
	if branch.SnapshotID != 0 || len(branch.MemoryRoots) != 0 || len(branch.MemoryRootObjects) != 0 || branch.ControlRoot != "" || branch.ControlRootObject != "" || branch.DistributedGraphReferenceOperation != "" {
		t.Fatalf("cleared branch retained memory graph: %+v", branch)
	}
}

// A pruned image replaces the one it was pruned from, unless a dehydration
// superseded that meanwhile.
func TestReplaceBranchMemoryGraphIfIsFenced(t *testing.T) {
	root := t.TempDir()
	containerDir := filepath.Join(root, "containers", "example")
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	roots, objects := []string{"memory/7/resource-0000"}, []string{"7:1:memory-tree"}
	info := ContainerInfo{
		ID: "example", Name: "example", BundleDir: bundleDir, State: "running",
		Branches: []BranchInfo{{ID: "main", State: "running", SnapshotID: 7, MemoryRoots: roots, MemoryRootObjects: objects}},
	}
	if err := writeCurrentContainerFixture(filepath.Join(containerDir, "container.json"), &info); err != nil {
		t.Fatal(err)
	}
	store := Store{Root: root}
	newRoots, newObjects := []string{"memory/9/resource-0000"}, []string{"9:1:memory-tree"}
	if replaced, err := store.ReplaceBranchMemoryGraphIf("example", "main", 8, roots, objects, 9, newRoots, newObjects); err != nil || replaced {
		t.Fatalf("replacing another capture's image = %v, %v", replaced, err)
	}
	if replaced, err := store.ReplaceBranchMemoryGraphIf("example", "main", 7, roots, objects, 9, newRoots, newObjects); err != nil || !replaced {
		t.Fatalf("replacing the image = %v, %v", replaced, err)
	}
	got, err := store.LoadContainer("example")
	if err != nil {
		t.Fatal(err)
	}
	branch := got.Branches[0]
	if branch.SnapshotID != 9 || !slices.Equal(branch.MemoryRoots, newRoots) || !slices.Equal(branch.MemoryRootObjects, newObjects) {
		t.Errorf("memory = %d %v %v, want 9 %v %v", branch.SnapshotID, branch.MemoryRoots, branch.MemoryRootObjects, newRoots, newObjects)
	}
}

// A rehydrated branch gives up the control state it was restored from, and
// keeps its memory roots for its next dehydration.
func TestClearBranchControlGraphIfKeepsMemory(t *testing.T) {
	root := t.TempDir()
	containerDir := filepath.Join(root, "containers", "example")
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	roots, objects := []string{"memory/7/0"}, []string{"7:1:memory-tree"}
	info := ContainerInfo{
		ID: "example", Name: "example", BundleDir: bundleDir, State: "running",
		Branches: []BranchInfo{{ID: "main", State: "running", SnapshotID: 7, MemoryRoots: roots, MemoryRootObjects: objects, ControlRoot: "control/7", ControlRootObject: "7:2:control"}},
	}
	if err := writeCurrentContainerFixture(filepath.Join(containerDir, "container.json"), &info); err != nil {
		t.Fatal(err)
	}
	store := Store{Root: root}
	if cleared, err := store.ClearBranchControlGraphIf("example", "main", 6, "control/7", "7:2:control"); err != nil || cleared {
		t.Fatalf("clearing the control root of another capture = %v, %v", cleared, err)
	}
	if cleared, err := store.ClearBranchControlGraphIf("example", "main", 7, "control/7", "7:2:control"); err != nil || !cleared {
		t.Fatalf("clearing the control root = %v, %v", cleared, err)
	}
	got, err := store.LoadContainer("example")
	if err != nil {
		t.Fatal(err)
	}
	branch := got.Branches[0]
	if branch.ControlRoot != "" || branch.ControlRootObject != "" {
		t.Errorf("control root = %q/%q, want none", branch.ControlRoot, branch.ControlRootObject)
	}
	if branch.SnapshotID != 7 || !slices.Equal(branch.MemoryRoots, roots) || !slices.Equal(branch.MemoryRootObjects, objects) {
		t.Errorf("memory = %d %v %v, want 7 %v %v", branch.SnapshotID, branch.MemoryRoots, branch.MemoryRootObjects, roots, objects)
	}
}

func TestParkBranchMemoryGraphTransfersAuthorityToFamily(t *testing.T) {
	root := t.TempDir()
	containerDir := filepath.Join(root, "containers", "container-id")
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	branch := BranchInfo{
		ID: "child", FilesystemBranch: "b-child", SnapshotID: 9,
		MemoryRoots:       []string{"memory/9/resource-0000"},
		MemoryRootObjects: []string{"0000000000000009-03-0000000000000001"},
		ControlRoot:       "control/capture/9", ControlRootObject: "0000000000000009-07-0000000000000002",
		DistributedGraphReferenceOperation: "retain-9",
	}
	if err := writeCurrentContainerFixture(filepath.Join(containerDir, "container.json"), &ContainerInfo{
		ID: "container-id", Name: "example", BundleDir: bundleDir, Branches: []BranchInfo{branch},
	}); err != nil {
		t.Fatal(err)
	}
	store := Store{Root: root}
	backing, changed, err := store.ParkBranchMemoryGraph("example", "child")
	if err != nil || !changed {
		t.Fatalf("ParkBranchMemoryGraph=(%+v, %t, %v)", backing, changed, err)
	}
	info, err := store.LoadContainer("example")
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Branches[0]; got.SnapshotID != 0 || len(got.MemoryRoots) != 0 || got.DistributedGraphReferenceOperation != "" {
		t.Fatalf("parked branch retained graph authority: %+v", got)
	}
	if len(info.RuntimeMemoryBackings) != 1 || info.RuntimeMemoryBackings[0].ID != backing.ID || info.RuntimeMemoryBackings[0].DistributedGraphReferenceOperation != "retain-9" {
		t.Fatalf("runtime backings=%+v, want parked graph", info.RuntimeMemoryBackings)
	}
	if _, changed, err := store.ParkBranchMemoryGraph("example", "child"); err != nil || changed {
		t.Fatalf("idempotent ParkBranchMemoryGraph changed=%t err=%v", changed, err)
	}
	if err := store.RemoveRuntimeMemoryBacking("example", backing.ID); err != nil {
		t.Fatal(err)
	}
	info, err = store.LoadContainer("example")
	if err != nil || len(info.RuntimeMemoryBackings) != 0 {
		t.Fatalf("runtime backings after remove=(%+v, %v)", info.RuntimeMemoryBackings, err)
	}
}

func TestUpdateBranchQuarantinePersistsIndependentlyOfLifecycle(t *testing.T) {
	root := t.TempDir()
	containerDir := filepath.Join(root, "containers", "container-id")
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeCurrentContainerFixture(filepath.Join(containerDir, "container.json"), &ContainerInfo{
		ID: "container-id", Name: "example", BundleDir: bundleDir,
		Branches: []BranchInfo{{ID: "main", State: "dehydrated"}},
	}); err != nil {
		t.Fatal(err)
	}
	store := Store{Root: root}
	if err := store.UpdateBranchQuarantine("example", "main", true); err != nil {
		t.Fatal(err)
	}
	info, err := store.LoadContainer("example")
	if err != nil {
		t.Fatal(err)
	}
	if !info.Branches[0].Quarantined || info.Branches[0].State != "dehydrated" {
		t.Fatalf("updated branch=%+v", info.Branches[0])
	}
	if err := store.UpdateBranchQuarantine("example", "main", false); err != nil {
		t.Fatal(err)
	}
	info, err = store.LoadContainer("example")
	if err != nil {
		t.Fatal(err)
	}
	if info.Branches[0].Quarantined {
		t.Fatalf("quarantine flag remained set: %+v", info.Branches[0])
	}
}

func TestCompareAndSwapBranchNodeIDClaimsUnplacedBranch(t *testing.T) {
	root := t.TempDir()
	containerDir := filepath.Join(root, "containers", "container-id")
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeCurrentContainerFixture(filepath.Join(containerDir, "container.json"), &ContainerInfo{
		ID: "container-id", Name: "example", BundleDir: bundleDir, NodeID: "node-a",
		Branches: []BranchInfo{{ID: "cold", Unplaced: true, State: "dehydrated"}},
	}); err != nil {
		t.Fatal(err)
	}
	store := Store{Root: root}
	if err := store.CompareAndSwapBranchNodeID("example", "cold", "", "node-b"); err != nil {
		t.Fatalf("claiming unplaced branch: %v", err)
	}
	info, err := store.LoadContainer("example")
	if err != nil {
		t.Fatal(err)
	}
	if got := info.BranchNodeID("cold"); got != "node-b" || info.Branches[0].Unplaced {
		t.Fatalf("claimed branch owner=%q unplaced=%t", got, info.Branches[0].Unplaced)
	}
	if err := store.CompareAndSwapBranchNodeID("example", "cold", "", "node-c"); err == nil {
		t.Fatal("stale unplaced owner changed claimed branch")
	}
	// A claim that finds its change already made, as an activation makes
	// it, succeeds.
	if err := store.CompareAndSwapBranchNodeID("example", "cold", "", "node-b"); err != nil {
		t.Fatalf("claiming a branch already recorded as the claimant's: %v", err)
	}
}

func TestReconcileNodeRuntimeUnavailable(t *testing.T) {
	root := t.TempDir()
	containerDir := filepath.Join(root, "containers", "example")
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	info := ContainerInfo{
		ID: "example", Name: "example", BundleDir: bundleDir, NodeID: "node-a", State: "running",
		Branches: []BranchInfo{
			{ID: "main", NodeID: "node-a", State: "running"},
			{ID: "publishing", NodeID: "node-a", State: "dehydrating"},
			{ID: "remote", NodeID: "node-b", State: "running"},
		},
	}
	if err := writeCurrentContainerFixture(filepath.Join(containerDir, "container.json"), &info); err != nil {
		t.Fatal(err)
	}
	store := Store{Root: root}
	if err := store.ReconcileNodeRuntimeUnavailable("example", "node-a", RuntimeLoss{}); err != nil {
		t.Fatalf("ReconcileNodeRuntimeUnavailable: %v", err)
	}
	got, err := store.LoadContainer("example")
	if err != nil {
		t.Fatal(err)
	}
	if state := got.Branches[0].State; state != "exited" {
		t.Errorf("local branch state = %q, want exited", state)
	}
	if state := got.Branches[1].State; state != "dehydrating" {
		t.Errorf("process-free publishing branch state = %q, want dehydrating", state)
	}
	if state := got.Branches[2].State; state != "running" {
		t.Errorf("remote branch state = %q, want running", state)
	}
	if got.State != "running" {
		t.Errorf("family state = %q, want running", got.State)
	}
}

// A branch that loses its runtime was killed with it, unless its init had
// exited first; a family whose main was killed says why, as Docker does.
func TestRuntimeLossRecordsHowEachBranchEnded(t *testing.T) {
	for _, test := range []struct {
		name      string
		loss      RuntimeLoss
		wantMain  int
		wantChild int
		wantOOM   bool
		wantError string
	}{
		{name: "killed", loss: RuntimeLoss{}, wantMain: KilledExitStatus, wantChild: KilledExitStatus, wantError: RuntimeExitedUnexpectedly},
		{name: "out of memory", loss: RuntimeLoss{OOMKilled: true}, wantMain: KilledExitStatus, wantChild: KilledExitStatus, wantOOM: true},
		{name: "main exited first", loss: RuntimeLoss{ExitStatuses: map[string]int{"main": 3}, OOMKilled: true}, wantMain: 3, wantChild: KilledExitStatus},
		{name: "main's init killed for memory", loss: RuntimeLoss{ExitStatuses: map[string]int{"main": KilledExitStatus}, OOMKilled: true}, wantMain: KilledExitStatus, wantChild: KilledExitStatus, wantOOM: true},
		{name: "all exited", loss: RuntimeLoss{ExitStatuses: map[string]int{"main": 0, "child": 1}}, wantMain: 0, wantChild: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			containerDir := filepath.Join(root, "containers", "example")
			bundleDir := filepath.Join(containerDir, "bundle")
			if err := os.MkdirAll(bundleDir, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
				t.Fatal(err)
			}
			info := ContainerInfo{
				ID: "example", Name: "example", BundleDir: bundleDir, State: "running",
				Branches: []BranchInfo{
					{ID: "main", State: "running"},
					{ID: "child", ParentID: "main", State: "paused"},
				},
			}
			if err := writeCurrentContainerFixture(filepath.Join(containerDir, "container.json"), &info); err != nil {
				t.Fatal(err)
			}
			store := Store{Root: root}
			if err := store.ReconcileRuntimeUnavailable("example", test.loss); err != nil {
				t.Fatalf("ReconcileRuntimeUnavailable: %v", err)
			}
			got, err := store.LoadContainer("example")
			if err != nil {
				t.Fatal(err)
			}
			for index, want := range []int{test.wantMain, test.wantChild} {
				branch := got.Branches[index]
				if branch.State != "exited" || branch.ExitStatus == nil || *branch.ExitStatus != want {
					t.Errorf("%s = %s with status %v, want exited with %d", branch.ID, branch.State, branch.ExitStatus, want)
				}
			}
			if got.State != "exited" || got.ExitStatus == nil || *got.ExitStatus != test.wantMain {
				t.Errorf("family = %s with status %v, want exited with %d", got.State, got.ExitStatus, test.wantMain)
			}
			if got.OOMKilled != test.wantOOM || got.ExitError != test.wantError {
				t.Errorf("family OOMKilled = %v, ExitError = %q; want %v, %q", got.OOMKilled, got.ExitError, test.wantOOM, test.wantError)
			}
			// Starting it again forgets how it last ended.
			if err := store.UpdateBranchState("example", "main", "running"); err != nil {
				t.Fatal(err)
			}
			if got, err = store.LoadContainer("example"); err != nil {
				t.Fatal(err)
			}
			if got.ExitStatus != nil || got.OOMKilled || got.ExitError != "" {
				t.Errorf("restarted family keeps its last end: status %v, OOMKilled %v, ExitError %q", got.ExitStatus, got.OOMKilled, got.ExitError)
			}
		})
	}
}

// A family whose init the out-of-memory killer took says so, as Docker does,
// though the host killed that process alone and not the family's runtime.
func TestRecordBranchExitRecordsOutOfMemory(t *testing.T) {
	for _, oomKilled := range []bool{false, true} {
		root := t.TempDir()
		containerDir := filepath.Join(root, "containers", "example")
		bundleDir := filepath.Join(containerDir, "bundle")
		if err := os.MkdirAll(bundleDir, 0700); err != nil {
			t.Fatal(err)
		}
		info := ContainerInfo{
			ID: "example", Name: "example", BundleDir: bundleDir, State: "running",
			Branches: []BranchInfo{{ID: "main", State: "running"}},
		}
		if err := writeCurrentContainerFixture(filepath.Join(containerDir, "container.json"), &info); err != nil {
			t.Fatal(err)
		}
		store := Store{Root: root}
		if err := store.RecordBranchExit("example", "main", KilledExitStatus, oomKilled); err != nil {
			t.Fatalf("RecordBranchExit: %v", err)
		}
		got, err := store.LoadContainer("example")
		if err != nil {
			t.Fatal(err)
		}
		if got.State != "exited" || got.ExitStatus == nil || *got.ExitStatus != KilledExitStatus || got.OOMKilled != oomKilled {
			t.Errorf("family = %s with status %v, OOMKilled %v; want exited with %d, OOMKilled %v", got.State, got.ExitStatus, got.OOMKilled, KilledExitStatus, oomKilled)
		}
	}
}

// A stop consumes a dehydrated branch's process snapshot, and retires its
// publication with it; a branch already exited has none, and its
// publication, its stop's of its filesystem, is the one the authority keeps.
func TestStopBranchKeepsAnExitedBranchsPublication(t *testing.T) {
	root := t.TempDir()
	containerDir := filepath.Join(root, "containers", "example")
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	info := ContainerInfo{
		ID: "example", Name: "example", BundleDir: bundleDir, State: "exited",
		Branches: []BranchInfo{
			{ID: "exited", State: "exited", StorageState: "shared", PublicationID: "publication-stop", StorageManifest: "stop.json"},
			{ID: "dehydrated", State: "dehydrated", StorageState: "shared", PublicationID: "publication-dehydrate", StorageManifest: "dehydrate.json"},
		},
	}
	if err := writeCurrentContainerFixture(filepath.Join(containerDir, "container.json"), &info); err != nil {
		t.Fatal(err)
	}
	store := Store{Root: root}
	for _, id := range []string{"exited", "dehydrated"} {
		if err := store.StopBranch("example", id, 137); err != nil {
			t.Fatal(err)
		}
	}
	got, err := store.LoadContainer("example")
	if err != nil {
		t.Fatal(err)
	}
	for _, branch := range got.Branches {
		want := ""
		if branch.ID == "exited" {
			want = "publication-stop"
		}
		if branch.PublicationID != want || branch.State != "exited" {
			t.Errorf("stopped %s branch: %s with publication %q, want exited with %q", branch.ID, branch.State, branch.PublicationID, want)
		}
	}
}

// A resident dehydration's capture lives only in its family's runtime: made
// durable it is an ordinary dehydrated branch, stopped it gives the capture up,
// and a runtime that disappears takes it the way it takes a running branch.
func TestResidentDehydrationLifecycle(t *testing.T) {
	root := t.TempDir()
	containerDir := filepath.Join(root, "containers", "example")
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	info := ContainerInfo{
		ID: "example", Name: "example", BundleDir: bundleDir, State: "running",
		Branches: []BranchInfo{
			{ID: "main", State: "running", StorageState: "local"},
			{ID: "resident", State: "running", StorageState: "local"},
			{ID: "stopped", State: "running", StorageState: "local"},
			{ID: "durable", State: "running", StorageState: "local"},
			{ID: "cold", State: "dehydrated", StorageState: "local"},
		},
	}
	if err := writeCurrentContainerFixture(filepath.Join(containerDir, "container.json"), &info); err != nil {
		t.Fatal(err)
	}
	store := Store{Root: root}
	for _, id := range []string{"resident", "stopped", "durable"} {
		if err := store.MarkBranchDehydratedResident("example", id); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.MarkBranchDehydrationDurable("example", "durable"); err != nil {
		t.Fatal(err)
	}
	if err := store.StopBranch("example", "stopped", 137); err != nil {
		t.Fatal(err)
	}
	branches := func() map[string]BranchInfo {
		got, err := store.LoadContainer("example")
		if err != nil {
			t.Fatal(err)
		}
		byID := make(map[string]BranchInfo)
		for _, branch := range got.Branches {
			byID[branch.ID] = branch
		}
		return byID
	}
	before := branches()
	if b := before["resident"]; !ResidentDehydration(b) {
		t.Fatalf("marked branch = %s/%s, want dehydrated/resident", b.State, b.StorageState)
	}
	if b := before["durable"]; ResidentDehydration(b) || b.State != "dehydrated" || b.StorageState != "local" {
		t.Fatalf("durable branch = %s/%s, want dehydrated/local", b.State, b.StorageState)
	}
	if b := before["stopped"]; b.State != "exited" || b.StorageState != "local" {
		t.Fatalf("stopped resident branch = %s/%s, want exited/local", b.State, b.StorageState)
	}
	if err := store.ReconcileNodeRuntimeUnavailable("example", "", RuntimeLoss{}); err != nil {
		t.Fatal(err)
	}
	after := branches()
	for id, want := range map[string]string{"main": "exited", "resident": "exited", "durable": "dehydrated", "cold": "dehydrated"} {
		if b := after[id]; b.State != want || b.StorageState == StorageResident {
			t.Errorf("%s after runtime loss = %s/%s, want %s", id, b.State, b.StorageState, want)
		}
	}
}

func TestRenameBranchKeepsStableMemoryAndRenamesConsoleState(t *testing.T) {
	root := t.TempDir()
	containerID := "container-id"
	containerDir := filepath.Join(root, "containers", containerID)
	bundleDir := filepath.Join(root, "bundle")
	for _, dir := range []string{
		filepath.Join(containerDir, "console", "exec"),
		filepath.Join(containerDir, "memory", "dehydrated"),
		bundleDir,
	} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	branch := BranchInfo{ID: "old", ParentID: "parent", FilesystemBranch: "stable-memory-identity", State: "dehydrated"}
	info := ContainerInfo{
		ID: containerID, Name: "example", BundleDir: bundleDir, State: "dehydrated",
		Branches: []BranchInfo{branch, {ID: "child", ParentID: "old", FilesystemBranch: "child-memory", State: "dehydrated"}},
	}
	if err := writeCurrentContainerFixture(filepath.Join(containerDir, "container.json"), &info); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(containerDir, "console", "old.log"), []byte("console"), 0600); err != nil {
		t.Fatal(err)
	}
	stableMemory := filepath.Join(containerDir, "memory", "dehydrated", MemoryBranchKey(branch))
	if err := os.MkdirAll(stableMemory, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stableMemory, "control.json"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}

	store := Store{Root: root}
	if err := store.RenameBranch("example", "old", "new"); err != nil {
		t.Fatalf("RenameBranch: %v", err)
	}
	if _, err := os.Stat(filepath.Join(containerDir, "console", "new.log")); err != nil {
		t.Errorf("renamed console: %v", err)
	}
	if _, err := os.Stat(filepath.Join(stableMemory, "control.json")); err != nil {
		t.Errorf("stable memory: %v", err)
	}
	loaded, err := store.LoadContainer("example")
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Branches[0].ID != "new" || loaded.Branches[1].ParentID != "new" {
		t.Fatalf("renamed branches = %+v", loaded.Branches)
	}

	if err := store.RenameBranch("example", "new", "again"); err != nil {
		t.Fatalf("second RenameBranch: %v", err)
	}
	if _, err := os.Stat(filepath.Join(stableMemory, "control.json")); err != nil {
		t.Errorf("stable memory moved on second rename: %v", err)
	}
}

func TestRemoveBranchArtifactsRemovesStableMemory(t *testing.T) {
	root := t.TempDir()
	containerID := "container-id"
	containerDir := filepath.Join(root, "containers", containerID)
	bundleDir := filepath.Join(root, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	branch := BranchInfo{ID: "reused", FilesystemBranch: "stable-filesystem-branch", State: "dehydrated"}
	info := ContainerInfo{
		ID: containerID, Name: "example", BundleDir: bundleDir, State: "dehydrated",
		Branches: []BranchInfo{branch},
	}
	if err := os.MkdirAll(containerDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := writeCurrentContainerFixture(filepath.Join(containerDir, "container.json"), &info); err != nil {
		t.Fatal(err)
	}
	stableKey := MemoryBranchKey(branch)
	legacyKey := hex.EncodeToString([]byte(branch.ID))
	for _, kind := range []string{"active", "dehydrated"} {
		path := filepath.Join(containerDir, "memory", kind, stableKey)
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(path, "control.json"), []byte("{}"), 0600); err != nil {
			t.Fatal(err)
		}
		// An unknown old-layout entry is not interpreted as branch state in the
		// current format and must not widen branch removal's ownership scope.
		if err := os.MkdirAll(filepath.Join(containerDir, "memory", kind, legacyKey), 0700); err != nil {
			t.Fatal(err)
		}
	}

	store := Store{Root: root}
	if err := store.RemoveBranchArtifacts("example", branch); err != nil {
		t.Fatalf("RemoveBranchArtifacts: %v", err)
	}
	for _, kind := range []string{"active", "dehydrated"} {
		if _, err := os.Lstat(filepath.Join(containerDir, "memory", kind, stableKey)); !os.IsNotExist(err) {
			t.Errorf("%s/%s remains after removal: %v", kind, stableKey, err)
		}
		if _, err := os.Lstat(filepath.Join(containerDir, "memory", kind, legacyKey)); err != nil {
			t.Errorf("unknown %s/%s was unexpectedly removed: %v", kind, legacyKey, err)
		}
	}
}

func TestBeginBranchPublicationIfDoesNotSupersedeChangedIdentity(t *testing.T) {
	root := t.TempDir()
	containerID := "container-id"
	containerDir := filepath.Join(root, "containers", containerID)
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	info := ContainerInfo{ID: containerID, Name: "example", BundleDir: bundleDir, State: "exited", Branches: []BranchInfo{{
		ID: "main", FilesystemBranch: "main", State: "exited", PublicationID: "publication-old",
		StorageState: "publishing", StorageManifest: "old-manifest",
	}}}
	if err := writeCurrentContainerFixture(filepath.Join(containerDir, "container.json"), &info); err != nil {
		t.Fatal(err)
	}
	store := Store{Root: root}
	previous, err := store.BeginBranchPublicationIf("example", "main", "publication-old", "publication-new")
	if err != nil {
		t.Fatal(err)
	}
	if previous.PublicationID != "publication-old" || previous.StorageManifest != "old-manifest" {
		t.Fatalf("replaced metadata = %+v", previous)
	}
	if _, err := store.BeginBranchPublicationIf("example", "main", "publication-old", "publication-stale"); err == nil {
		t.Fatal("stale publication compare-and-swap succeeded")
	}
	loaded, err := store.LoadContainer("example")
	if err != nil {
		t.Fatal(err)
	}
	branch := loaded.Branches[0]
	if branch.PublicationID != "publication-new" || branch.StorageState != "publishing" || branch.StorageManifest != "old-manifest" {
		t.Fatalf("branch after stale begin = %+v", branch)
	}
}

// A publication that committed is not abandoned: its worker finished before
// the cancellation began, and a record that no longer named it could not be
// repaired to what the authority holds.
func TestAbandonBranchPublicationLeavesACommittedOne(t *testing.T) {
	root := t.TempDir()
	containerID := "container-id"
	containerDir := filepath.Join(root, "containers", containerID)
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	info := ContainerInfo{ID: containerID, Name: "example", BundleDir: bundleDir, State: "exited", Branches: []BranchInfo{{
		ID: "main", FilesystemBranch: "main", State: "exited", PublicationID: "publication-1",
		StorageState: "publishing", StorageManifest: "older-manifest",
	}}}
	if err := writeCurrentContainerFixture(filepath.Join(containerDir, "container.json"), &info); err != nil {
		t.Fatal(err)
	}
	store := Store{Root: root}
	if err := store.CompleteBranchPublication("example", "main", "publication-1", "manifest-1", "exited", true); err != nil {
		t.Fatal(err)
	}
	if err := store.AbandonBranchPublication("example", "main", "publication-1"); !errors.Is(err, ErrPublicationCommitted) {
		t.Fatalf("abandoning a committed publication = %v, want %v", err, ErrPublicationCommitted)
	}
	loaded, err := store.LoadContainer("example")
	if err != nil {
		t.Fatal(err)
	}
	if branch := loaded.Branches[0]; branch.PublicationID != "publication-1" || branch.StorageState != "shared" || branch.StorageManifest != "manifest-1" {
		t.Fatalf("committed branch after the abandon = %+v", branch)
	}
	if _, err := store.BeginBranchPublicationIf("example", "main", "publication-1", "publication-2"); err != nil {
		t.Fatal(err)
	}
	if err := store.AbandonBranchPublication("example", "main", "publication-2"); err != nil {
		t.Fatalf("abandoning a pending publication: %v", err)
	}
}

// A branch renamed since its publication began, whose old name another
// branch took since, holds the publication under its new name: the
// publication's failure and its completion, which name the old one, are
// the branch's.
func TestPublicationWorkerFindsABranchRenamedSince(t *testing.T) {
	root := t.TempDir()
	containerID := "container-id"
	containerDir := filepath.Join(root, "containers", containerID)
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	info := ContainerInfo{ID: containerID, Name: "example", BundleDir: bundleDir, State: "running", Branches: []BranchInfo{
		{ID: "main", FilesystemBranch: "main", State: "running", StorageState: "local"},
		{ID: "y", FilesystemBranch: "b-renamed", State: "exited", PublicationID: "publication-1", StorageState: "publishing", NodeID: "node-a"},
		{ID: "x", FilesystemBranch: "b-new", State: "running", StorageState: "local", NodeID: "node-a"},
	}}
	if err := writeCurrentContainerFixture(filepath.Join(containerDir, "container.json"), &info); err != nil {
		t.Fatal(err)
	}
	store := Store{Root: root}
	if err := store.UpdateBranchStorage("example", "x", "publication-1", "error", "uploading: no space", time.Time{}); err != nil {
		t.Fatal(err)
	}
	failed, err := store.LoadContainer("example")
	if err != nil {
		t.Fatal(err)
	}
	for _, branch := range failed.Branches {
		if failing := branch.ID == "y"; failing != (branch.StorageState == "error") || failing != (branch.StorageError == "uploading: no space") {
			t.Errorf("branch %s after the publication failed = %+v", branch.ID, branch)
		}
	}
	if err := store.UpdateBranchStorage("example", "x", "publication-2", "error", "uploading: no space", time.Time{}); err == nil {
		t.Error("failed a publication that no branch holds")
	}
	if err := store.CompleteBranchPublication("example", "x", "publication-1", "manifest-1", "exited", true); err != nil {
		t.Fatal(err)
	}
	loaded, err := store.LoadContainer("example")
	if err != nil {
		t.Fatal(err)
	}
	for _, branch := range loaded.Branches {
		switch branch.ID {
		case "y":
			if branch.StorageState != "shared" || branch.StorageManifest != "manifest-1" || !branch.Unplaced || branch.NodeID != "" {
				t.Errorf("renamed branch after its publication's completion = %+v", branch)
			}
		case "x":
			if branch.StorageState != "local" || branch.StorageManifest != "" || branch.Unplaced || branch.NodeID != "node-a" {
				t.Errorf("branch that took the old name = %+v", branch)
			}
		}
	}
	if err := store.CompleteBranchPublication("example", "x", "publication-2", "manifest-2", "exited", true); err == nil {
		t.Error("completed a publication that no branch holds")
	}
}

func TestPublishingBranch(t *testing.T) {
	branches := []BranchInfo{{ID: "main"}, {ID: "y", PublicationID: "p1"}, {ID: "x", PublicationID: "p2"}, {ID: "c", PublicationID: "p3"}, {ID: "d", PublicationID: "p3"}}
	for _, test := range []struct {
		branch, publication string
		want                int
	}{
		{"x", "p2", 2},
		{"x", "p1", 1},
		{"gone", "p1", 1},
		{"gone", "p9", -1},
		{"x", "p9", 2},
		{"main", "", 0},
		{"x", "p3", 2},
		{"gone", "p3", -1},
	} {
		if got := PublishingBranch(branches, test.branch, test.publication); got != test.want {
			t.Errorf("PublishingBranch(%q, %q) = %d, want %d", test.branch, test.publication, got, test.want)
		}
	}
}

// A branch's start, or rehydration, is its own, and the family's is its main
// branch's, which ps lists main up since and inspect gives: another branch's
// start moved the family's, and main was listed up since then.
func TestBranchStartIsTheBranchs(t *testing.T) {
	root := t.TempDir()
	containerDir := filepath.Join(root, "containers", "container-id")
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	familyStarted := time.Date(2026, time.December, 24, 1, 0, 0, 0, time.UTC)
	info := ContainerInfo{ID: "container-id", Name: "example", BundleDir: bundleDir, State: "running", StartedAt: &familyStarted, Branches: []BranchInfo{
		{ID: "main", FilesystemBranch: "main", State: "running", StorageState: "local"},
		{ID: "y", FilesystemBranch: "b-y", State: "exited", StorageState: "local"},
	}}
	if err := writeCurrentContainerFixture(filepath.Join(containerDir, "container.json"), &info); err != nil {
		t.Fatal(err)
	}
	store := Store{Root: root}
	load := func() ContainerInfo {
		t.Helper()
		loaded, err := store.LoadContainer("example")
		if err != nil {
			t.Fatal(err)
		}
		return loaded
	}
	before := time.Now().UTC()
	if err := store.RecordBranchStart("example", "y", ""); err != nil {
		t.Fatal(err)
	}
	loaded := load()
	if started := loaded.Branches[1].StartedAt; started == nil || started.Before(before) {
		t.Errorf("the branch's start is %v, want after %v", started, before)
	}
	if loaded.StartedAt == nil || !loaded.StartedAt.Equal(familyStarted) || loaded.Branches[0].StartedAt != nil {
		t.Errorf("a branch's start moved main's to %v, the family's to %v", loaded.Branches[0].StartedAt, loaded.StartedAt)
	}
	if err := store.RecordBranchActivation("example", "main", "paused", ""); err != nil {
		t.Fatal(err)
	}
	loaded = load()
	if started := loaded.Branches[0].StartedAt; started == nil || started.Before(before) || loaded.StartedAt == nil || !loaded.StartedAt.Equal(*started) {
		t.Errorf("main's rehydration started it at %v, the family at %v", started, loaded.StartedAt)
	}
	// A checkpoint's restore starts main.
	afterRehydration := time.Now().UTC()
	if err := store.UpdateState("example", "running", nil); err != nil {
		t.Fatal(err)
	}
	loaded = load()
	if started := loaded.Branches[0].StartedAt; started == nil || started.Before(afterRehydration) || loaded.StartedAt == nil || !loaded.StartedAt.Equal(*started) {
		t.Errorf("a restore started main at %v, the family at %v", started, loaded.StartedAt)
	}
}

// A name that resolved once resolves again without a full listing, and still
// follows the records when a family is renamed, removed, or its name reused.
// A container's name never changes, but it can be removed, and its name taken
// by another.
func TestLoadContainerByNameFollowsRemovalAndReuse(t *testing.T) {
	root := t.TempDir()
	store := Store{Root: root}
	write := func(id, name string) {
		t.Helper()
		containerDir := filepath.Join(root, "containers", id)
		bundleDir := filepath.Join(containerDir, "bundle")
		if err := os.MkdirAll(bundleDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := writeCurrentContainerFixture(filepath.Join(containerDir, "container.json"), &ContainerInfo{ID: id, Name: name, BundleDir: bundleDir}); err != nil {
			t.Fatal(err)
		}
	}
	want := func(name, id string) {
		t.Helper()
		info, err := store.LoadContainer(name)
		if id == "" {
			if !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("LoadContainer(%q) = (%q, %v), want it not to exist", name, info.ID, err)
			}
			return
		}
		if err != nil || info.ID != id {
			t.Fatalf("LoadContainer(%q) = (%q, %v), want %q", name, info.ID, err, id)
		}
	}
	write("id-one", "web")
	write("id-two", "db")
	want("web", "id-one")
	want("db", "id-two")
	want("id-o", "id-one")
	if err := os.RemoveAll(filepath.Join(root, "containers", "id-two")); err != nil {
		t.Fatal(err)
	}
	want("db", "")
	want("id-t", "")
	write("id-three", "db")
	want("db", "id-three")
	want("id-t", "id-three")
	if _, err := store.LoadContainer("id-"); err == nil || err.Error() != "multiple IDs found with provided prefix: id-" {
		t.Fatalf("LoadContainer(%q) = %v, want an ambiguous ID prefix", "id-", err)
	}
	// As Docker's daemon does: a name may have the slash Docker's API puts
	// before names; an exact name comes before an ID it is a prefix of; and
	// the error of a container that does not exist is a NotFoundError.
	want("/db", "id-three")
	write("id-four", "id-th")
	want("id-th", "id-four")
	want("id-thr", "id-three")
	var notFound *NotFoundError
	if _, err := store.LoadContainer("nothing"); !errors.As(err, &notFound) || notFound.Identifier != "nothing" || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("LoadContainer(%q) = %v, want a NotFoundError", "nothing", err)
	}
	// It says so once, without os.ErrNotExist's words after its own.
	if got, want := notFound.Error(), `container "nothing" does not exist`; got != want {
		t.Errorf("NotFoundError says %q, want %q", got, want)
	}
	// A name that no container can have, as an image's reference, is an
	// InvalidNameError, which says so.
	var invalid *InvalidNameError
	if _, err := store.LoadContainer("alpine:3.20"); !errors.As(err, &invalid) || invalid.Name != "alpine:3.20" || err.Error() != `invalid container name "alpine:3.20"` {
		t.Fatalf("LoadContainer(%q) = %v, want an InvalidNameError", "alpine:3.20", err)
	}
}

// A name that resolved once resolves by its hint without a look for a record
// under it, which no ID TTC makes can be; an identifier of an ID's form is
// looked for as an ID first.
func TestLoadContainerByHintedNameLooksForNoRecordUnderIt(t *testing.T) {
	root := t.TempDir()
	store := Store{Root: root}
	write := func(id, name string) {
		t.Helper()
		containerDir := filepath.Join(root, "containers", id)
		bundleDir := filepath.Join(containerDir, "bundle")
		if err := os.MkdirAll(bundleDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := writeCurrentContainerFixture(filepath.Join(containerDir, "container.json"), &ContainerInfo{ID: id, Name: name, BundleDir: bundleDir}); err != nil {
			t.Fatal(err)
		}
	}
	want := func(identifier, id string) {
		t.Helper()
		if info, err := store.LoadContainer(identifier); err != nil || info.ID != id {
			t.Fatalf("LoadContainer(%q) = (%q, %v), want %q", identifier, info.ID, err, id)
		}
	}
	family, other := strings.Repeat("a", 2*containerIDBytes), strings.Repeat("b", 2*containerIDBytes)
	write(family, "web")
	want("web", family)
	if err := os.MkdirAll(filepath.Join(root, "containers", "web"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "containers", "web", "container.json"), []byte("not a record"), 0600); err != nil {
		t.Fatal(err)
	}
	want("web", family)
	// A container named as another's ID: the ID comes first.
	write(other, family)
	want(family, family)
	for identifier, generated := range map[string]bool{
		family: true, "fork-0123456789abcdef0123456789abcdef": true, "fork-": false, family[1:]: false,
		strings.ToUpper(family): false, "web": false, "id-one": false,
	} {
		if got := generatedContainerID(identifier); got != generated {
			t.Errorf("generatedContainerID(%q) = %t, want %t", identifier, got, generated)
		}
	}
}

// A container removed after it was listed holds no repository an inventory
// must keep; one still present whose spec cannot be read fails the inventory.
func TestRepositoryInventoryPassesOverAContainerRemovedSinceListing(t *testing.T) {
	root := t.TempDir()
	store := Store{Root: root}
	paths := make(map[string]struct{})
	removed := ContainerInfo{ID: "removed-since-listing", Name: "gone"}
	if err := store.addContainerRepositoryPaths(paths, []ContainerInfo{removed}); err != nil {
		t.Fatalf("inventory of a container removed since listing: %v", err)
	}
	if len(paths) != 0 {
		t.Fatalf("inventory of a removed container = %v, want nothing", paths)
	}
	present := ContainerInfo{ID: "present", Name: "present"}
	if err := os.MkdirAll(filepath.Join(root, "containers", present.ID), 0700); err != nil {
		t.Fatal(err)
	}
	if err := store.addContainerRepositoryPaths(paths, []ContainerInfo{present}); err == nil {
		t.Fatal("inventory of a present container whose spec cannot be read succeeded")
	}
}

func TestTTCNetworkInterface(t *testing.T) {
	if got := (ContainerInfo{NetworkInterface: "eth1"}).TTCNetworkInterface(); got != "eth1" {
		t.Errorf("TTCNetworkInterface()=%q, want eth1", got)
	}
	// Containers recorded before their interface's name was keep the name
	// that they were created with.
	if got := (ContainerInfo{}).TTCNetworkInterface(); got != LegacyNetworkInterface {
		t.Errorf("TTCNetworkInterface() of a legacy record=%q, want %q", got, LegacyNetworkInterface)
	}
}

// A mutation names its container as loadContainer does: an ID TTC makes
// by its record, read under the lock, and anything else, or an ID that is no
// record's but a container's name, by resolving it. mutate runs once.
func TestMutateContainerResolvesAsLoadingDoes(t *testing.T) {
	root := t.TempDir()
	store := Store{Root: root}
	write := func(id, name string) {
		t.Helper()
		containerDir := filepath.Join(root, "containers", id)
		bundleDir := filepath.Join(containerDir, "bundle")
		if err := os.MkdirAll(bundleDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := writeCurrentContainerFixture(filepath.Join(containerDir, "container.json"), &ContainerInfo{ID: id, Name: name, BundleDir: bundleDir}); err != nil {
			t.Fatal(err)
		}
	}
	family, named := strings.Repeat("a", 2*containerIDBytes), strings.Repeat("b", 2*containerIDBytes)
	unrecorded := strings.Repeat("c", 2*containerIDBytes)
	write(family, "web")
	// Named as an ID no record has.
	write(named, unrecorded)
	mutated := func(identifier, wantID string) {
		t.Helper()
		calls := 0
		err := store.mutateContainer(identifier, func(info *ContainerInfo) (bool, error) {
			calls++
			if info.ID != wantID {
				return false, fmt.Errorf("mutating %q, not %q", info.ID, wantID)
			}
			info.ExitError = "mutated as " + identifier
			return true, nil
		})
		if err != nil || calls != 1 {
			t.Fatalf("mutateContainer(%q) = %v, mutate called %d times", identifier, err, calls)
		}
		info, err := store.loadContainerKey(wantID)
		if err != nil || info.ExitError != "mutated as "+identifier {
			t.Fatalf("record of %q after mutating it as %q: %q, %v", wantID, identifier, info.ExitError, err)
		}
	}
	mutated(family, family)
	mutated("web", family)
	mutated(unrecorded, named)
	// A directory without a record, as one being made has, is no container.
	if err := os.MkdirAll(filepath.Join(root, "containers", strings.Repeat("d", 2*containerIDBytes)), 0700); err != nil {
		t.Fatal(err)
	}
	for _, identifier := range []string{strings.Repeat("d", 2*containerIDBytes), strings.Repeat("e", 2*containerIDBytes), "missing"} {
		err := store.mutateContainer(identifier, func(*ContainerInfo) (bool, error) {
			t.Fatalf("mutate ran for %q", identifier)
			return false, nil
		})
		if !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("mutateContainer(%q) = %v, want one that does not exist", identifier, err)
		}
	}
	// mutate's error is returned, mutate run once.
	calls := 0
	wantErr := errors.New("refused")
	if err := store.mutateContainer(family, func(*ContainerInfo) (bool, error) { calls++; return false, wantErr }); err != wantErr || calls != 1 {
		t.Errorf("mutateContainer with a failing mutate = %v, called %d times", err, calls)
	}
}

// A cluster node lists the images of its containers from each one's record
// the first time it lists the container, and forgets a container whose
// state is gone.
func TestActiveContainerImagesReadsEachRecordOnce(t *testing.T) {
	shared, local := t.TempDir(), t.TempDir()
	store := Store{Root: shared, ActiveRoot: local}
	write := func(id, digest string) {
		t.Helper()
		containerDir := filepath.Join(shared, "containers", id)
		bundleDir := filepath.Join(containerDir, "bundle")
		if err := os.MkdirAll(bundleDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := writeCurrentContainerFixture(filepath.Join(containerDir, "container.json"), &ContainerInfo{ID: id, Name: "name-" + id[:4], BundleDir: bundleDir, Digest: digest, Platform: "linux/amd64"}); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(local, "containers", id), 0700); err != nil {
			t.Fatal(err)
		}
	}
	images := func() map[string]string {
		t.Helper()
		containers, err := store.activeContainerImages()
		if err != nil {
			t.Fatalf("activeContainerImages: %v", err)
		}
		got := make(map[string]string)
		for _, info := range containers {
			got[info.ID] = info.Digest + " " + info.Platform + " " + info.Name
		}
		return got
	}
	first, second := strings.Repeat("a", 2*containerIDBytes), strings.Repeat("b", 2*containerIDBytes)
	write(first, "sha256:one")
	write(second, "sha256:two")
	want := map[string]string{first: "sha256:one linux/amd64 name-aaaa", second: "sha256:two linux/amd64 name-bbbb"}
	if got := images(); !maps.Equal(got, want) {
		t.Fatalf("images = %v, want %v", got, want)
	}
	// Records listed before are not read again: a container's image never
	// changes, so this one, written over, keeps the image first read.
	write(first, "sha256:rewritten")
	if got := images(); !maps.Equal(got, want) {
		t.Fatalf("images after a record changed = %v, want %v", got, want)
	}
	// A container whose state left the node is forgotten: made again, its
	// record is read again.
	if err := os.RemoveAll(filepath.Join(local, "containers", first)); err != nil {
		t.Fatal(err)
	}
	delete(want, first)
	if got := images(); !maps.Equal(got, want) {
		t.Fatalf("images after a container left = %v, want %v", got, want)
	}
	write(first, "sha256:again")
	want[first] = "sha256:again linux/amd64 name-aaaa"
	if got := images(); !maps.Equal(got, want) {
		t.Fatalf("images after a container came back = %v, want %v", got, want)
	}
}

// savedImage is an archive of an image named name with one layer, as
// `docker save` writes it.
func savedImage(t *testing.T, name string) []byte {
	t.Helper()
	tarOf := func(files ...[2]string) []byte {
		var buffer bytes.Buffer
		writer := tar.NewWriter(&buffer)
		for _, file := range files {
			if err := writer.WriteHeader(&tar.Header{Name: file[0], Mode: 0644, Size: int64(len(file[1])), Typeflag: tar.TypeReg}); err != nil {
				t.Fatal(err)
			}
			if _, err := writer.Write([]byte(file[1])); err != nil {
				t.Fatal(err)
			}
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		return buffer.Bytes()
	}
	layer := tarOf([2]string{"hello", "hello\n"})
	diffID := sha256.Sum256(layer)
	config, err := json.Marshal(map[string]any{
		"architecture": runtime.GOARCH,
		"os":           "linux",
		"config":       map[string]any{"Cmd": []string{"/hello"}},
		"rootfs":       map[string]any{"type": "layers", "diff_ids": []string{"sha256:" + hex.EncodeToString(diffID[:])}},
	})
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := json.Marshal([]map[string]any{{"Config": "config.json", "RepoTags": []string{name}, "Layers": []string{"layer.tar"}}})
	if err != nil {
		t.Fatal(err)
	}
	return tarOf([2]string{"config.json", string(config)}, [2]string{"layer.tar", string(layer)}, [2]string{"manifest.json", string(manifest)})
}

// A family's image, which a load or a pull of its tag made another image's,
// is still its family's, whose lease keeps it: a node that rehydrated or
// restored the family, or took its fork or migration, found the image by
// its tag only, "image ... is not present locally and pull policy is
// never", and the rehydrated branch stayed materializing. It finds it by
// its digest now, and unpacks its root, not the root of the image that its
// tag names.
func TestAFamilysImageIsFoundAfterItsTagMoves(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	imported, err := images.Load(ctx, images.LoadOptions{Root: root, Archive: bytes.NewReader(savedImage(t, "local:1"))})
	if err != nil {
		t.Fatalf("loading the image: %v", err)
	}
	if err := images.PublishLoaded(ctx, root, imported); err != nil {
		t.Fatalf("publishing the image: %v", err)
	}
	digest := imported[0].Info.Digest
	if err := images.CreateContentLease(ctx, images.ContentLeaseOptions{Root: root, LeaseID: images.ContainerLeaseID("family"), Digest: digest}); err != nil {
		t.Fatal(err)
	}
	var layer bytes.Buffer
	writer := tar.NewWriter(&layer)
	if err := writer.WriteHeader(&tar.Header{Name: "added", Mode: 0644, Size: 1, Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := images.Commit(ctx, images.CommitOptions{Root: root, BaseDigest: digest, Reference: "local:2", Layer: &layer}); err != nil {
		t.Fatal(err)
	}
	if _, err := images.Tag(ctx, images.TagOptions{Root: root, Source: "local:2", Target: "local:1"}); err != nil {
		t.Fatal(err)
	}
	store := Store{Root: root}
	platform := "linux/" + runtime.GOARCH
	resolved, _, err := store.resolveImage(ctx, digest, platform, "never", nil)
	if err != nil || resolved.Digest != digest {
		t.Fatalf("resolving the family's image = %+v, %v", resolved, err)
	}
	info := ContainerInfo{Name: "family", Digest: digest, Platform: platform}
	if err := store.PrepareContainerImageRootOf(ctx, info); err != nil {
		t.Fatalf("preparing the family's image root: %v", err)
	}
	rootfs := filepath.Join(store.imageRootDir(), imageRootKey(digest, platform), "rootfs")
	if got, err := os.ReadFile(filepath.Join(rootfs, "hello")); err != nil || string(got) != "hello\n" {
		t.Fatalf("the family's image root holds hello = %q, %v", got, err)
	}
	if _, err := os.Lstat(filepath.Join(rootfs, "added")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the family's image root holds the file of the image its tag names: %v", err)
	}
}

// An image that is here already, one a commit made say, has its root
// unpacked without a pull's progress, as Docker runs a local image without
// a word: running it printed "Pull complete" for each of its layers.
func TestPrepareImageOfALocalImageReportsNoPull(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	imported, err := images.Load(ctx, images.LoadOptions{Root: root, Archive: bytes.NewReader(savedImage(t, "local:1"))})
	if err != nil {
		t.Fatalf("loading the image: %v", err)
	}
	if err := images.PublishLoaded(ctx, root, imported); err != nil {
		t.Fatalf("publishing the image: %v", err)
	}
	store := Store{Root: root}
	if _, ready, err := store.ImageReady(ctx, "local:1", "", "missing"); err != nil || ready {
		t.Fatalf("ImageReady before preparing=(%t, %v), want an image whose root is not unpacked", ready, err)
	}
	var events []images.ProgressEvent
	progress := func(event images.ProgressEvent) { events = append(events, event) }
	if err := store.PrepareImage(ctx, "local:1", "", "missing", progress); err != nil {
		t.Fatalf("PrepareImage: %v", err)
	}
	if len(events) != 0 {
		t.Errorf("preparing an image that was here reported %+v", events)
	}
	if _, ready, err := store.ImageReady(ctx, "local:1", "", "missing"); err != nil || !ready {
		t.Fatalf("ImageReady after preparing=(%t, %v), want its root unpacked", ready, err)
	}
}
