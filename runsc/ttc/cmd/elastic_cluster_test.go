// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"gvisor.dev/gvisor/pkg/ttcsnapshot"
	"gvisor.dev/gvisor/pkg/ttcvolume"
	ttcbundle "gvisor.dev/gvisor/runsc/ttc/bundle"
	"gvisor.dev/gvisor/runsc/ttc/cluster"
	"gvisor.dev/gvisor/runsc/ttc/protocol"
	ttcstorage "gvisor.dev/gvisor/runsc/ttc/storage"
)

type transientHeartbeatCatalog struct {
	cluster.NodeCatalog
	attempts int
	success  chan struct{}
}

func (c *transientHeartbeatCatalog) Heartbeat(nodeID, incarnation string, current uint64, now time.Time, lease time.Duration) (*cluster.NodeRecord, error) {
	c.attempts++
	if c.attempts == 1 {
		return nil, errors.New("transient heartbeat failure")
	}
	select {
	case c.success <- struct{}{}:
	default:
	}
	return &cluster.NodeRecord{NodeID: nodeID, Incarnation: incarnation}, nil
}

func TestMaintainElasticNodeRetriesBeforeFencing(t *testing.T) {
	catalog := &transientHeartbeatCatalog{success: make(chan struct{}, 1)}
	done := make(chan struct{})
	defer close(done)
	fatal := make(chan error, 1)
	fenced := make(chan struct{}, 1)
	go maintainElasticNode(catalog, cluster.NodeRecord{NodeID: "node-a", Incarnation: "inc-a"}, "", 900*time.Millisecond, nil, done, nil, func() error {
		fenced <- struct{}{}
		return nil
	}, fatal)
	select {
	case <-catalog.success:
	case err := <-fatal:
		t.Fatalf("node fenced instead of retrying: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for heartbeat retry")
	}
	select {
	case <-fenced:
		t.Fatal("transient heartbeat failure fenced the node")
	default:
	}
}

func TestElasticHeartbeatAttemptBudget(t *testing.T) {
	for _, test := range []struct {
		name      string
		remaining time.Duration
		want      time.Duration
	}{
		{name: "expired", remaining: 0, want: 0},
		{name: "negative", remaining: -time.Second, want: 0},
		{name: "short", remaining: 3 * time.Millisecond, want: 2 * time.Millisecond},
		{name: "throttled control plane", remaining: 6 * time.Second, want: 4 * time.Second},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := elasticHeartbeatAttemptBudget(test.remaining); got != test.want {
				t.Fatalf("elasticHeartbeatAttemptBudget(%v)=%v, want %v", test.remaining, got, test.want)
			}
		})
	}
}

func TestSerializedAuthorityStateRefreshesAfterLock(t *testing.T) {
	stale := cluster.NewAuthorityState()
	current := stale
	fresh := cluster.NewAuthorityState()
	fresh.Placements["family@main"] = cluster.PlacementRecord{
		FamilyID:  "family",
		BranchID:  "main",
		OwnerNode: "node-a",
		Revision:  1,
	}
	locked := false
	state, unlock, err := serializedAuthorityState(func() func() {
		locked = true
		// Model a command committing placement before releasing the lifecycle
		// lock while a heartbeat is waiting to perform orphan reclamation.
		current = fresh
		return func() { locked = false }
	}, func() (*cluster.AuthorityState, error) {
		if !locked {
			t.Fatal("authority was read without the lifecycle lock")
		}
		return current, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := state.Placements["family@main"]; !ok {
		t.Fatal("serialized authority read returned the pre-lock snapshot")
	}
	if !locked {
		t.Fatal("lifecycle lock was released before local reconciliation")
	}
	unlock()
	if locked {
		t.Fatal("unlock did not release the lifecycle lock")
	}
}

func TestDistributedStatsPartitionsEveryPhysicalRuntime(t *testing.T) {
	placements := []cluster.PlacementRecord{
		{OwnerNode: "node-b", PhysicalContainer: "physical-c", BranchID: "z", State: cluster.PlacementPaused},
		{OwnerNode: "node-a", PhysicalContainer: "physical-a", BranchID: "main", State: cluster.PlacementRunning},
		{OwnerNode: "node-a", PhysicalContainer: "physical-a", BranchID: "child", State: cluster.PlacementRunning},
		{OwnerNode: "node-a", PhysicalContainer: "physical-b", BranchID: "other", State: cluster.PlacementRunning},
		{OwnerNode: "node-a", PhysicalContainer: "physical-stopped", BranchID: "cold", State: cluster.PlacementUnplaced},
		{OwnerNode: "", PhysicalContainer: "physical-none", BranchID: "none", State: cluster.PlacementRunning},
	}
	got := distributedStatsPartitions(placements)
	want := []distributedStatsPartition{
		{node: "node-a", physicalContainer: "physical-a", logicalBranch: "child"},
		{node: "node-a", physicalContainer: "physical-b", logicalBranch: "other"},
		{node: "node-b", physicalContainer: "physical-c", logicalBranch: "z"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("distributedStatsPartitions() = %#v, want %#v", got, want)
	}
}

func TestDistributedSourceRuntimeWaitsForScheduledCleanup(t *testing.T) {
	runtime := &distributedSourceRuntime{}
	release := make(chan struct{})
	started := make(chan struct{}, 2)
	runtime.scheduleHandoff(func() {
		started <- struct{}{}
		<-release
	})
	runtime.scheduleSourceMonitor(func() {
		started <- struct{}{}
		<-release
	})
	<-started
	<-started

	short, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	err := runtime.waitForBackgroundTasks(short)
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("wait returned %v while cleanup was active, want deadline", err)
	}

	close(release)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := runtime.waitForBackgroundTasks(ctx); err != nil {
		t.Fatalf("wait after cleanup: %v", err)
	}
}

func TestClusterAdvertiseResolution(t *testing.T) {
	base, name, err := parseClusterAdvertise("node-a.example:0")
	if err != nil {
		t.Fatal(err)
	}
	if name != "" {
		t.Fatalf("server name=%q", name)
	}
	resolved, err := resolveClusterAdvertise(base, "[::]:17443")
	if err != nil {
		t.Fatal(err)
	}
	if resolved != "http://node-a.example:17443" {
		t.Fatalf("resolved URL=%q", resolved)
	}
	page, err := advertisedPageAddress(base)
	if err != nil {
		t.Fatal(err)
	}
	if page != "node-a.example:0" {
		t.Fatalf("page address=%q", page)
	}
}

func TestDistributedSourceTerminalCommandPreservesActivatedMigrationFilesystem(t *testing.T) {
	for _, test := range []struct {
		name string
		tx   *cluster.Transaction
		want string
	}{
		{name: "missing", want: "distributed-cancel"},
		{name: "ordinary-fork", tx: &cluster.Transaction{}, want: "distributed-cancel"},
		{name: "migration-before-cutover", tx: &cluster.Transaction{Identity: cluster.ForkIdentity{Migration: true}}, want: "distributed-cancel"},
		{name: "activated-migration", tx: &cluster.Transaction{Identity: cluster.ForkIdentity{Migration: true}, Activated: true}, want: "distributed-complete"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := distributedSourceTerminalCommand(test.tx); got != test.want {
				t.Fatalf("distributedSourceTerminalCommand(%+v)=%q, want %q", test.tx, got, test.want)
			}
		})
	}
}

func TestTransactionTargetsRemovedPlacement(t *testing.T) {
	fork := cluster.Transaction{Identity: cluster.ForkIdentity{
		SourceContainer: "family", SourceBranch: "main", TargetContainer: "family",
		TargetVisibleBranch: "child",
	}}
	if !transactionTargetsRemovedPlacement(fork, cluster.PlacementRecord{FamilyID: "family", BranchID: "child"}) {
		t.Fatal("remote fork did not match its logical target")
	}
	if transactionTargetsRemovedPlacement(fork, cluster.PlacementRecord{FamilyID: "family", BranchID: "main"}) {
		t.Fatal("remote fork matched its source placement")
	}
	physical := fork
	physical.Identity.TargetContainer = "friendly-name"
	if !transactionTargetsRemovedPlacement(physical, cluster.PlacementRecord{FamilyID: "family", BranchID: "child"}) {
		t.Fatal("remote fork did not match the physical source-family placement")
	}
	migration := fork
	migration.Identity.Migration = true
	if !transactionTargetsRemovedPlacement(migration, cluster.PlacementRecord{FamilyID: "family", BranchID: "main"}) {
		t.Fatal("migration did not match its preserved placement")
	}
}

func TestLogicalFamilyPlacementsOrdersCanonicalRuntimeLastForRemoval(t *testing.T) {
	placements, err := cluster.OpenPlacementStore(filepath.Join(t.TempDir(), "placements"))
	if err != nil {
		t.Fatal(err)
	}
	for _, record := range []cluster.PlacementRecord{
		{FamilyID: "family", BranchID: "main", PhysicalContainer: "family", PhysicalBranch: "main", OwnerNode: "node-a", OwnerIncarnation: "inc-a", State: cluster.PlacementRunning},
		{FamilyID: "family", BranchID: "migrated", PhysicalContainer: "family", PhysicalBranch: "fork-private", OwnerNode: "node-a", OwnerIncarnation: "inc-a", State: cluster.PlacementRunning},
		{FamilyID: "family", BranchID: "remote", PhysicalContainer: "target-private", PhysicalBranch: "remote", OwnerNode: "node-b", OwnerIncarnation: "inc-b", State: cluster.PlacementRunning},
		{FamilyID: "other", BranchID: "unrelated", PhysicalContainer: "other", PhysicalBranch: "unrelated", OwnerNode: "node-b", OwnerIncarnation: "inc-b", State: cluster.PlacementRunning},
	} {
		if _, err := placements.Create(record, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	records, err := logicalFamilyPlacements(placements, "family")
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 3 {
		t.Fatalf("logical placements=%+v, want three family branches", records)
	}
	orderFamilyRemovalPlacements(records, "family")
	if got := records[len(records)-1]; got.BranchID != "main" || got.PhysicalContainer != "family" || got.PhysicalBranch != "main" {
		t.Fatalf("final family removal placement=%+v, want canonical main runtime", got)
	}
}

func TestDaemonCommandOwner(t *testing.T) {
	root := t.TempDir()
	containerDir := filepath.Join(root, "containers", "web")
	if err := os.MkdirAll(containerDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(containerDir, "bundle"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(containerDir, "bundle", "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), ttcbundle.ContainerInfo{ID: "web", Name: "web", NodeID: "node-b", BundleDir: filepath.Join(containerDir, "bundle")}); err != nil {
		t.Fatal(err)
	}
	if info, err := (ttcbundle.Store{Root: root}).LoadContainer("web"); err != nil || info.NodeID != "node-b" {
		t.Fatalf("loading routing fixture=(%+v, %v)", info, err)
	}
	placements, err := cluster.OpenPlacementStore(filepath.Join(root, "cluster", "placements"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := placements.Create(cluster.PlacementRecord{
		FamilyID: "web", BranchID: "main", PhysicalContainer: "web", PhysicalBranch: "main",
		OwnerNode: "node-b", OwnerIncarnation: "boot-b", State: cluster.PlacementRunning,
	}, time.Now()); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"exec", "-it", "web@main", "bash"},
		{"cp", "web@main:/tmp/result", "/tmp/result"},
		{"fork", "web@main", "child"},
	} {
		owner, _, err := daemonCommandPlacementWithCatalog(root, placements, args)
		if err != nil || owner != "node-b" {
			t.Fatalf("daemonCommandPlacementWithCatalog(%v)=(%q, %v)", args, owner, err)
		}
	}
	if owner, _, err := daemonCommandPlacementWithCatalog(root, placements, []string{"images"}); err != nil || owner != "" {
		t.Fatalf("image command owner=(%q, %v)", owner, err)
	}
	if owner, claims, err := daemonCommandPlacementWithCatalog(root, placements, []string{"wait", "--condition=durable", "web@main"}); err != nil || owner != "" || len(claims) != 0 {
		t.Fatalf("durable wait placement=(%q, %+v, %v)", owner, claims, err)
	}
	if owner, claims, err := daemonCommandPlacementWithCatalog(root, placements, []string{"port", "publish", "web@main", "8080:80"}); err != nil || owner != "" || len(claims) != 0 {
		t.Fatalf("port ingress placement=(%q, %+v, %v), want local daemon", owner, claims, err)
	}
	if owner, claims, err := daemonCommandPlacementWithCatalog(root, nil, []string{"_remove-canceled-fork-placement", "web@child", "fork-one"}); err != nil || owner != "" || len(claims) != 0 {
		t.Fatalf("canceled target cleanup placement=(%q, %+v, %v), want coordinator-selected node", owner, claims, err)
	}
}

// A start or a rehydration that no --node places prefers the nodes on which
// its family runs: there the branch shares again the memory it shared with
// its relatives.
func TestFamilyRuntimeNodesOfAStartOrRehydration(t *testing.T) {
	root := t.TempDir()
	containerDir := filepath.Join(root, "containers", "web")
	if err := os.MkdirAll(filepath.Join(containerDir, "bundle"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(containerDir, "bundle", "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), ttcbundle.ContainerInfo{
		ID: "web", Name: "web", BundleDir: filepath.Join(containerDir, "bundle"),
		Branches: []ttcbundle.BranchInfo{{ID: "main"}, {ID: "paused"}, {ID: "kid"}},
	}); err != nil {
		t.Fatal(err)
	}
	placements, err := cluster.OpenPlacementStore(filepath.Join(root, "cluster", "placements"))
	if err != nil {
		t.Fatal(err)
	}
	for _, record := range []cluster.PlacementRecord{
		{FamilyID: "web", BranchID: "main", PhysicalContainer: "web", PhysicalBranch: "main", OwnerNode: "node-b", OwnerIncarnation: "boot-b", State: cluster.PlacementRunning},
		{FamilyID: "web", BranchID: "paused", PhysicalContainer: "web", PhysicalBranch: "paused", OwnerNode: "node-c", OwnerIncarnation: "boot-c", State: cluster.PlacementPaused},
		{FamilyID: "web", BranchID: "kid", State: cluster.PlacementUnplaced},
	} {
		if _, err := placements.Create(record, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	for _, command := range []string{"rehydrate", "start", "restart"} {
		nodes := familyRuntimeNodes(root, placements, []string{command, "web@kid"})
		_, b := nodes["node-b"]
		_, c := nodes["node-c"]
		if len(nodes) != 2 || !b || !c {
			t.Errorf("%s web@kid prefers %v, want node-b and node-c", command, nodes)
		}
	}
	for _, args := range [][]string{
		{"run", "-d", "--name", "other", "alpine"},
		{"exec", "web@main", "true"},
		{"rehydrate", "other@kid"},
	} {
		if nodes := familyRuntimeNodes(root, placements, args); len(nodes) != 0 {
			t.Errorf("%v prefers %v, want none", args, nodes)
		}
	}
}

// A start or a rehydration claims an unplaced branch for a node before it
// makes the branch run there. A command of the branch meanwhile waits for it,
// rather than fail for its sake; one of a branch claimed long ago, which a
// failed command left so, is refused, as only a lifecycle command retries it.
func TestRoutingWaitsForAClaimUnderWay(t *testing.T) {
	root := t.TempDir()
	containerDir := filepath.Join(root, "containers", "web")
	if err := os.MkdirAll(filepath.Join(containerDir, "bundle"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(containerDir, "bundle", "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), ttcbundle.ContainerInfo{
		ID: "web", Name: "web", BundleDir: filepath.Join(containerDir, "bundle"),
		Branches: []ttcbundle.BranchInfo{{ID: "main"}, {ID: "old"}},
	}); err != nil {
		t.Fatal(err)
	}
	placements, err := cluster.OpenPlacementStore(filepath.Join(root, "cluster", "placements"))
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := placements.Create(cluster.PlacementRecord{
		FamilyID: "web", BranchID: "main", PhysicalContainer: "web", PhysicalBranch: "main",
		OwnerNode: "node-b", OwnerIncarnation: "boot-b", State: cluster.PlacementMaterializing,
	}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := placements.Create(cluster.PlacementRecord{
		FamilyID: "web", BranchID: "old", PhysicalContainer: "web", PhysicalBranch: "old",
		OwnerNode: "node-b", OwnerIncarnation: "boot-b", State: cluster.PlacementMaterializing,
	}, time.Now().Add(-2*materializingClaimWait)); err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(200 * time.Millisecond)
		_, _ = placements.UpdateStableState("web", "main", "node-b", "boot-b", claimed.Generation, cluster.PlacementRunning, time.Now())
	}()
	start := time.Now()
	owner, claims, err := placementAfterClaims(root, placements, []string{"stop", "web@main"})
	if err != nil || owner != "node-b" || len(claims) != 1 {
		t.Fatalf("a stop of a branch whose start is under way: (%q, %+v, %v), want it routed to node-b once started", owner, claims, err)
	}
	if waited := time.Since(start); waited < 150*time.Millisecond {
		t.Fatalf("the stop was routed after %v, before the start made the branch run", waited)
	}
	var refused *branchMaterializingError
	if _, _, err := placementAfterClaims(root, placements, []string{"stop", "web@old"}); !errors.As(err, &refused) {
		t.Fatalf("a stop of a branch a failed start left claimed: %v, want refused", err)
	}
}

// A command that its node lost before it answered goes again as its
// branches are placed now. The start of a branch that the node it was
// admitted to placed before it was killed goes to that node, and waits for
// it: taken for the start of an unplaced branch, whose node refused the
// connection, it went to another node, which refused it, "branch is already
// placed on node "n3", not requested node "n2"".
func TestALostStartOfABranchItsNodePlacedWaitsForTheNode(t *testing.T) {
	root := t.TempDir()
	for _, info := range []ttcbundle.ContainerInfo{
		{ID: "web", Name: "web", Branches: []ttcbundle.BranchInfo{{ID: "main", State: "running"}, {ID: "b", State: "exited"}, {ID: "d", State: "exited"}}},
		{ID: "cold", Name: "cold", Branches: []ttcbundle.BranchInfo{{ID: "main", State: "exited"}}},
	} {
		containerDir := filepath.Join(root, "containers", info.ID)
		if err := os.MkdirAll(filepath.Join(containerDir, "bundle"), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(containerDir, "bundle", "config.json"), []byte("{}\n"), 0600); err != nil {
			t.Fatal(err)
		}
		info.BundleDir = filepath.Join(containerDir, "bundle")
		if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), info); err != nil {
			t.Fatal(err)
		}
	}
	placements, err := cluster.OpenPlacementStore(filepath.Join(root, "cluster", "placements"))
	if err != nil {
		t.Fatal(err)
	}
	for _, record := range []cluster.PlacementRecord{
		{FamilyID: "web", BranchID: "main", State: cluster.PlacementRunning},
		// The start's own claim, which its node made before it was killed.
		{FamilyID: "web", BranchID: "b", State: cluster.PlacementMaterializing},
		{FamilyID: "web", BranchID: "d", State: cluster.PlacementCorrupted},
		{FamilyID: "cold", BranchID: "main", State: cluster.PlacementUnplaced},
	} {
		if record.State != cluster.PlacementCorrupted && record.State != cluster.PlacementUnplaced {
			record.PhysicalContainer, record.PhysicalBranch = record.FamilyID, record.BranchID
			record.OwnerNode, record.OwnerIncarnation = "n3", "boot-3"
		}
		if _, err := placements.Create(record, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	lost := daemonRequest{Args: []string{"start", "web@b"}, PlacementNode: "n3", AutomaticPlacement: true}
	owner, claims, automatic := rerouteLostCommand(root, placements, lost, "n3", true)
	if owner != "n3" || len(claims) != 1 || claims[0].BranchID != "b" || automatic {
		t.Errorf("a lost start of a branch its node placed goes to %q with claims %+v, automatic %t; want to n3, claiming b, no longer automatic", owner, claims, automatic)
	}
	// One of a branch that no node places, which its node lost before it
	// placed it, still admits it.
	lost.Args = []string{"start", "cold@main"}
	if owner, _, automatic := rerouteLostCommand(root, placements, lost, "n3", true); owner != "" || !automatic {
		t.Errorf("a lost start of an unplaced branch goes to %q, automatic %t; want unrouted, still automatic", owner, automatic)
	}
	// One that cannot be routed again goes as it went.
	lost.Args, lost.PlacementClaims = []string{"start", "web@d"}, []daemonPlacementClaim{{FamilyID: "web", BranchID: "d"}}
	if owner, claims, automatic := rerouteLostCommand(root, placements, lost, "n3", true); owner != "n3" || len(claims) != 1 || !automatic {
		t.Errorf("a lost start that routing refuses goes to %q with claims %+v, automatic %t; want as before: n3, its claim, automatic", owner, claims, automatic)
	}
}

// A migration places its branch on its target at its cutover. A command of
// the branch meanwhile waits for it, and goes to the target, rather than be
// refused for the migration's sake, "retry after cutover"; one of a branch
// migrating for longer than a claim is waited for is refused.
func TestRoutingWaitsForAMigrationsCutover(t *testing.T) {
	root := t.TempDir()
	containerDir := filepath.Join(root, "containers", "web")
	if err := os.MkdirAll(filepath.Join(containerDir, "bundle"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(containerDir, "bundle", "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), ttcbundle.ContainerInfo{
		ID: "web", Name: "web", BundleDir: filepath.Join(containerDir, "bundle"),
		Branches: []ttcbundle.BranchInfo{{ID: "main"}, {ID: "old"}},
	}); err != nil {
		t.Fatal(err)
	}
	placements, err := cluster.OpenPlacementStore(filepath.Join(root, "cluster", "placements"))
	if err != nil {
		t.Fatal(err)
	}
	migrate := func(branch string, at time.Time) {
		t.Helper()
		record, err := placements.Create(cluster.PlacementRecord{
			FamilyID: "web", BranchID: branch, PhysicalContainer: "web", PhysicalBranch: branch,
			OwnerNode: "node-a", OwnerIncarnation: "boot-a", State: cluster.PlacementRunning,
		}, at)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := placements.BeginMigration("web", branch, "node-a", "boot-a", record.Generation, "fork-"+branch, "node-b", at); err != nil {
			t.Fatal(err)
		}
	}
	migrate("main", time.Now())
	migrate("old", time.Now().Add(-2*materializingClaimWait))
	go func() {
		time.Sleep(200 * time.Millisecond)
		_, _ = placements.CommitMigration("web", "main", "fork-main", "node-b", "boot-b", "fork-main", "fork-main", time.Now())
	}()
	start := time.Now()
	owner, claims, err := placementAfterClaims(root, placements, []string{"stop", "web@main"})
	if err != nil || owner != "node-b" || len(claims) != 1 {
		t.Fatalf("a stop of a branch migrating: (%q, %+v, %v), want it routed to node-b after the cutover", owner, claims, err)
	}
	if waited := time.Since(start); waited < 150*time.Millisecond {
		t.Fatalf("the stop was routed after %v, before the migration's cutover", waited)
	}
	var refused *branchMigratingError
	if _, _, err := placementAfterClaims(root, placements, []string{"stop", "web@old"}); !errors.As(err, &refused) {
		t.Fatalf("a stop of a branch migrating for long: %v, want refused", err)
	}
	if _, _, err := placementAfterClaims(root, placements, []string{"stop", "web@gone"}); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("a stop of a branch with no placement: %v, want it not to exist", err)
	}
}

// A node's proxy of a daemon request ends the local daemon's stream, which
// the daemon takes for its client's going, when the request's input does:
// for a request that carries none, only when the request ends, not with its
// header.
func TestClusterProxyEndsTheStreamOfARequestWithoutInputWithIt(t *testing.T) {
	for _, test := range []struct {
		name   string
		header string
		want   string
	}{
		{"without input", `{"version":1,"action":"command","args":["pause","web@main"]}`, "open"},
		{"with input", `{"version":1,"action":"command","args":["exec","-i","web@main","cat"],"stdin":true}`, "ended"},
	} {
		t.Run(test.name, func(t *testing.T) {
			socket := shortDaemonTestSocket(t)
			listener, err := net.Listen("unix", socket)
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			seen := make(chan string, 1)
			go func() {
				conn, err := listener.Accept()
				if err != nil {
					seen <- err.Error()
					return
				}
				defer conn.Close()
				reader := bufio.NewReader(conn)
				if _, err := reader.ReadBytes('\n'); err != nil {
					seen <- err.Error()
					return
				}
				_ = conn.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
				_, err = reader.ReadByte()
				switch {
				case errors.Is(err, io.EOF):
					seen <- "ended"
				case errors.Is(err, os.ErrDeadlineExceeded):
					seen <- "open"
				default:
					seen <- fmt.Sprintf("read %v", err)
				}
				_, _ = conn.Write([]byte("done"))
			}()
			server := httptest.NewServer(daemonClusterProxy{socket: socket})
			defer server.Close()
			response, err := http.Post(server.URL+"/v1/daemon", "application/vnd.ttc.daemon-stream", strings.NewReader(test.header+"\n"))
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(response.Body)
			response.Body.Close()
			if err != nil || string(body) != "done" {
				t.Fatalf("response %q, %v, want done", body, err)
			}
			if got := <-seen; got != test.want {
				t.Errorf("the local daemon found its stream %s during the request, want %s", got, test.want)
			}
		})
	}
}

// A copy upload's request stream, which the routing daemon writes itself,
// stays open once the archive is sent, until the copy is answered: the owner's
// daemon takes the end of the stream for its caller's going.
func TestCopyUploadStreamOutlastsItsArchive(t *testing.T) {
	seen := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		controller := http.NewResponseController(w)
		if err := controller.EnableFullDuplex(); err != nil {
			seen <- err.Error()
			return
		}
		w.WriteHeader(http.StatusOK)
		_ = controller.Flush()
		reader := bufio.NewReader(r.Body)
		if _, err := reader.ReadBytes('\n'); err != nil {
			seen <- err.Error()
			return
		}
		for {
			typ, _, err := readDaemonFrame(reader)
			if err != nil {
				seen <- "reading frames: " + err.Error()
				return
			}
			if typ == daemonFrameEOF {
				break
			}
		}
		_ = controller.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
		_, err := reader.ReadByte()
		switch {
		case errors.Is(err, io.EOF):
			seen <- "ended"
		case errors.Is(err, os.ErrDeadlineExceeded):
			seen <- "open"
		default:
			seen <- fmt.Sprintf("read %v", err)
		}
	}))
	defer server.Close()
	peer, err := cluster.NewPlainClient(server.URL, "node-a", "token", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	flow := newDaemonStdinFlow()
	input := io.MultiReader(strings.NewReader("{}\n"), &daemonStdinFrameReader{raw: strings.NewReader("archive"), flow: flow})
	var output bytes.Buffer
	var outputMu sync.Mutex
	if err := proxyDistributedCopyUpload(context.Background(), peer, input, flow, &output, &outputMu); err != nil {
		t.Fatalf("proxyDistributedCopyUpload: %v", err)
	}
	if got := <-seen; got != "open" {
		t.Errorf("the owner found the copy's stream %s once its archive was sent, want open", got)
	}
}

// countingPlacements counts the requests a placement catalog is asked.
type countingPlacements struct {
	cluster.PlacementCatalog
	lookups, listings int
}

func (c *countingPlacements) Lookup(family, branch string) (*cluster.PlacementRecord, error) {
	c.lookups++
	return c.PlacementCatalog.Lookup(family, branch)
}

func (c *countingPlacements) ListFamily(family string) ([]cluster.PlacementRecord, error) {
	c.listings++
	return c.PlacementCatalog.ListFamily(family)
}

// A command naming many branches of a family, as a family's removal does
// the branches of a node, has their placements read in one listing of the
// family's, to route it and to validate its claims, rather than one request
// for each.
func TestCommandOfManyBranchesReadsTheirPlacementsOnce(t *testing.T) {
	root := t.TempDir()
	containerDir := filepath.Join(root, "containers", "web")
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), ttcbundle.ContainerInfo{ID: "web", Name: "web", NodeID: "node-b", BundleDir: bundleDir}); err != nil {
		t.Fatal(err)
	}
	store, err := cluster.OpenPlacementStore(filepath.Join(root, "cluster", "placements"))
	if err != nil {
		t.Fatal(err)
	}
	for _, branch := range []string{"main", "a", "b"} {
		if _, err := store.Create(cluster.PlacementRecord{
			FamilyID: "web", BranchID: branch, PhysicalContainer: "web", PhysicalBranch: branch,
			OwnerNode: "node-b", OwnerIncarnation: "boot-b", State: cluster.PlacementRunning,
		}, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	placements := &countingPlacements{PlacementCatalog: store}
	args := []string{"rm", "-f", "web@main", "web@a", "web@b"}
	owner, claims, err := daemonCommandPlacementWithCatalog(root, placements, args)
	if err != nil || owner != "node-b" || len(claims) != 3 {
		t.Fatalf("daemonCommandPlacementWithCatalog(%v) = (%q, %+v, %v), want node-b's three claims", args, owner, claims, err)
	}
	if placements.lookups != 0 || placements.listings != 1 {
		t.Errorf("routing three branches made %d lookups and %d listings, want one listing", placements.lookups, placements.listings)
	}
	placements.lookups, placements.listings = 0, 0
	if err := validateDaemonPlacementClaimsWithCatalog(root, "node-b", args, claims, placements); err != nil {
		t.Fatalf("validating the claims: %v", err)
	}
	if placements.lookups != 0 || placements.listings != 1 {
		t.Errorf("validating three claims made %d lookups and %d listings, want one listing", placements.lookups, placements.listings)
	}
	stale := append([]daemonPlacementClaim(nil), claims...)
	stale[1].Generation++
	if err := validateDaemonPlacementClaimsWithCatalog(root, "node-b", args, stale, placements); err == nil {
		t.Error("a claim of an older generation was valid")
	}
	gone := append([]daemonPlacementClaim(nil), claims...)
	gone[2].BranchID = "gone"
	if err := validateDaemonPlacementClaimsWithCatalog(root, "node-b", args, gone, placements); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a claim of a branch without placement: %v, want it not to exist", err)
	}
	placements.lookups, placements.listings = 0, 0
	if _, claims, err := daemonCommandPlacementWithCatalog(root, placements, []string{"rm", "-f", "web@a"}); err != nil || len(claims) != 1 {
		t.Fatalf("routing one branch = (%+v, %v)", claims, err)
	}
	if placements.lookups != 1 || placements.listings != 0 {
		t.Errorf("routing one branch made %d lookups and %d listings, want one lookup", placements.lookups, placements.listings)
	}
}

// A command routed to a branch that a removal racing it has removed since is
// refused as one of a branch that does not exist, which it names as the
// client did: the client read "validating placement <family ID>@<branch>:
// file does not exist".
func TestRoutedCommandOfARemovedBranchNamesItAsGiven(t *testing.T) {
	store, err := cluster.OpenPlacementStore(filepath.Join(t.TempDir(), "placements"))
	if err != nil {
		t.Fatal(err)
	}
	claim := daemonPlacementClaim{FamilyID: "0f3a9c", BranchID: "c2n1", OwnerNode: "node-b", OwnerIncarnation: "boot-b"}
	for _, test := range []struct {
		args []string
		want string
	}{
		{[]string{"stop", "-t", "1", "fc@c2n1"}, "branch fc@c2n1 does not exist"},
		{[]string{"fork", "fc@c2n1", "c3n4"}, "branch fc@c2n1 does not exist"},
		{[]string{"cp", "fc@c2n1:/etc/hosts", "hosts"}, "branch fc@c2n1 does not exist"},
		{[]string{"rm", "-f", "gc@c3n4", "fc@c2n1"}, "branch fc@c2n1 does not exist"},
		// Branches of two families have the claim's name: which family's
		// the claim is, the arguments do not say.
		{[]string{"rm", "-f", "fc@c2n1", "gc@c2n1"}, "branch 0f3a9c@c2n1 does not exist"},
	} {
		err := validateDaemonPlacementClaimsWithCatalog(t.TempDir(), "node-b", test.args, []daemonPlacementClaim{claim}, store)
		if err == nil || err.Error() != test.want || !errors.Is(err, os.ErrNotExist) {
			t.Errorf("validating the claim of %v: %v, want %q, not existing", test.args, err, test.want)
		}
	}
}

func TestDaemonCommandPlacementFencesCatalogGeneration(t *testing.T) {
	root := t.TempDir()
	containerDir := filepath.Join(root, "containers", "web")
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	info := ttcbundle.ContainerInfo{
		ID: "web", Name: "web", NodeID: "node-b", BundleDir: bundleDir,
		Branches: []ttcbundle.BranchInfo{{ID: "main", NodeID: "node-b", State: "running", CreatedAt: time.Unix(1, 0).UTC()}},
	}
	if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), info); err != nil {
		t.Fatal(err)
	}
	placements, err := cluster.OpenPlacementStore(filepath.Join(root, "cluster", "placements"))
	if err != nil {
		t.Fatal(err)
	}
	created, err := placements.Create(cluster.PlacementRecord{
		FamilyID: "web", BranchID: "main", PhysicalContainer: "web", PhysicalBranch: "main",
		OwnerNode: "node-b", OwnerIncarnation: "boot-b", State: cluster.PlacementRunning,
	}, time.Unix(2, 0).UTC())
	if err != nil {
		t.Fatal(err)
	}
	owner, claims, err := daemonCommandPlacementWithCatalog(root, placements, []string{"exec", "web@main", "true"})
	if err != nil {
		t.Fatal(err)
	}
	if owner != "node-b" || len(claims) != 1 || claims[0].Generation != created.Generation || claims[0].OwnerIncarnation != "boot-b" {
		t.Fatalf("placement owner=%q claims=%+v", owner, claims)
	}
	if err := validateDaemonPlacementClaimsWithCatalog(root, "node-b", []string{"exec", "web@main", "true"}, claims, placements); err != nil {
		t.Fatalf("valid claim rejected: %v", err)
	}
	if _, err := placements.BeginMigration("web", "main", "node-b", "boot-b", created.Generation, "move-one", "node-c", time.Unix(3, 0).UTC()); err != nil {
		t.Fatal(err)
	}
	if err := validateDaemonPlacementClaimsWithCatalog(root, "node-b", []string{"exec", "web@main", "true"}, claims, placements); err == nil {
		t.Fatal("stale pre-migration claim remained valid")
	}
	if _, _, err := daemonCommandPlacementWithCatalog(root, placements, []string{"exec", "web@main", "true"}); err == nil {
		t.Fatal("new command was routed into an in-progress migration")
	}
}

// A publication may commit after a command on the branch was routed to its
// owner. The unplaced branch is then the command's to claim, if it claims
// branches, as one that asks for a dehydrated branch back does, or to act
// on as it is, if it admits no branch to a node, as a logs right after a
// stop does. A command that admits a branch of its own to a node, as a
// restore or a create does, claims no other.
func TestPlacementClaimOfABranchUnplacedSinceRoutingAdmitsCommandsActingOnIt(t *testing.T) {
	root := t.TempDir()
	placements, err := cluster.OpenPlacementStore(filepath.Join(root, "cluster", "placements"))
	if err != nil {
		t.Fatal(err)
	}
	created, err := placements.Create(cluster.PlacementRecord{
		FamilyID: "web", BranchID: "main", PhysicalContainer: "web", PhysicalBranch: "main",
		OwnerNode: "node-b", OwnerIncarnation: "boot-b", State: cluster.PlacementPaused,
	}, time.Unix(2, 0).UTC())
	if err != nil {
		t.Fatal(err)
	}
	_, claims, err := daemonCommandPlacementWithCatalog(root, placements, []string{"rehydrate", "web@main"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := placements.Unplace("web", "main", "node-b", "boot-b", created.Generation, time.Unix(3, 0).UTC()); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"rehydrate", "web@main"}, {"start", "web@main"}, {"restart", "web@main"},
		{"logs", "web@main"}, {"container", "logs", "web@main"}, {"exec", "web@main", "true"},
		{"stats", "web@main"}, {"cp", "web@main:/f", "f"}, {"rm", "web@main"},
	} {
		if err := validateDaemonPlacementClaimsWithCatalog(root, "node-b", args, claims, placements); err != nil {
			t.Errorf("%v of a branch unplaced since routing: %v", args, err)
		}
	}
	for _, args := range [][]string{{"restore", "web.checkpoint"}, {"container", "create", "web@main"}} {
		if err := validateDaemonPlacementClaimsWithCatalog(root, "node-b", args, claims, placements); err == nil {
			t.Errorf("%v's claim of a branch unplaced since routing was accepted", args)
		}
	}
}

// A cluster node's listing reads the record of a family only if its
// placements cannot show it: a branch neither running nor paused, a placement
// that does not name the family, or a branch of the node's own whose Sentry
// does not run.
func TestListingReadsTheRecordsOfFamiliesPlacementsCannotShow(t *testing.T) {
	created := time.Unix(1, 0).UTC()
	placement := func(family, branch, owner string, state cluster.PlacementState) cluster.PlacementRecord {
		return cluster.PlacementRecord{
			FamilyID: family, FamilyName: family + "-name", FamilyCreatedAt: created, BranchID: branch,
			PhysicalContainer: family, PhysicalBranch: branch, OwnerNode: owner, State: state,
		}
	}
	unnamed := placement("unnamed", "main", "n2", cluster.PlacementRunning)
	unnamed.FamilyName = ""
	placements := []cluster.PlacementRecord{
		placement("remote", "main", "n2", cluster.PlacementRunning),
		placement("remote", "b1", "n3", cluster.PlacementPaused),
		placement("cold", "main", "", cluster.PlacementUnplaced),
		unnamed,
		placement("live", "main", "n1", cluster.PlacementRunning),
		placement("lost", "main", "n1", cluster.PlacementRunning),
		placement("exited", "main", "n2", cluster.PlacementRunning),
	}
	snapshot := &cluster.AuthorityState{Branches: map[string]cluster.BranchAuthority{
		"remote/main": {FamilyID: "remote", BranchID: "main", Lifecycle: "running"},
		"remote/b1":   {FamilyID: "remote", BranchID: "b1", Lifecycle: "paused"},
		"exited/b2":   {FamilyID: "exited", BranchID: "b2", Lifecycle: "exited"},
	}}
	runtimes := []Family{{ID: "live"}}
	got := familiesShownFromRecords("n1", snapshot, placements, runtimes)
	if want := []string{"cold", "exited", "lost", "unnamed"}; !slices.Equal(got, want) {
		t.Errorf("records read: %q, want %q", got, want)
	}
}

// unlistedPlacements is a placement catalog that lists no placements: a
// family's resolution through them all shows as a failure.
type unlistedPlacements struct {
	cluster.PlacementCatalog
}

func (unlistedPlacements) List() ([]cluster.PlacementRecord, error) {
	return nil, errors.New("listed every placement")
}

// A routed command finds its family by the hint of its name, which the
// placement of its branch confirms, without reading the family's record; a
// hint that no placement confirms is not taken.
func TestRoutingFindsAFamilyByAConfirmedNameHint(t *testing.T) {
	root := t.TempDir()
	id := strings.Repeat("ab", 32)
	containerDir := filepath.Join(root, "containers", id)
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	info := ttcbundle.ContainerInfo{
		ID: id, Name: "web", NodeID: "node-b", BundleDir: bundleDir,
		Branches: []ttcbundle.BranchInfo{{ID: "main", NodeID: "node-b", State: "running", CreatedAt: time.Unix(1, 0).UTC()}},
	}
	if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), info); err != nil {
		t.Fatal(err)
	}
	placements, err := cluster.OpenPlacementStore(filepath.Join(root, "cluster", "placements"))
	if err != nil {
		t.Fatal(err)
	}
	created, err := placements.Create(cluster.PlacementRecord{
		FamilyID: id, FamilyName: "web", BranchID: "main", PhysicalContainer: id, PhysicalBranch: "main",
		OwnerNode: "node-b", OwnerIncarnation: "boot-b", State: cluster.PlacementRunning,
	}, time.Unix(2, 0).UTC())
	if err != nil {
		t.Fatal(err)
	}
	// The first routing reads the record, finding it by name, which leaves
	// the name's hint.
	if owner, _, err := daemonCommandPlacementWithCatalog(root, placements, []string{"exec", "web@main", "true"}); err != nil || owner != "node-b" {
		t.Fatalf("first routing: %q, %v", owner, err)
	}
	if err := os.Rename(filepath.Join(containerDir, "container.json"), filepath.Join(root, "record")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"web", id} {
		owner, claims, err := daemonCommandPlacementWithCatalog(root, unlistedPlacements{placements}, []string{"exec", name + "@main", "true"})
		if err != nil || owner != "node-b" || len(claims) != 1 || claims[0].FamilyID != id {
			t.Errorf("routing %s@main without its record: %q, %+v, %v", name, owner, claims, err)
		}
	}
	// Once the family's placement is gone, the hint is stale, and the
	// family is looked for as before: its record is gone too.
	if err := placements.Remove(id, "main", created.Generation); err != nil {
		t.Fatal(err)
	}
	if owner, claims, err := daemonCommandPlacementWithCatalog(root, unlistedPlacements{placements}, []string{"exec", "web@main", "true"}); err != nil || owner != "" || len(claims) != 0 {
		t.Errorf("routing by a stale hint: %q, %+v, %v", owner, claims, err)
	}
}

func TestDaemonCommandPlacementRejectsMissingCurrentPlacement(t *testing.T) {
	root := t.TempDir()
	containerDir := filepath.Join(root, "containers", "web")
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	info := ttcbundle.ContainerInfo{
		ID: "web", Name: "web", NodeID: "node-b", BundleDir: bundleDir,
		Branches: []ttcbundle.BranchInfo{{ID: "main", NodeID: "node-b", State: "running", CreatedAt: time.Unix(1, 0).UTC()}},
	}
	if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), info); err != nil {
		t.Fatal(err)
	}
	placements, err := cluster.OpenPlacementStore(filepath.Join(root, "cluster", "placements"))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := daemonCommandPlacementWithCatalog(root, placements, []string{"exec", "web@main", "true"}); err == nil {
		t.Fatal("branch without a authority placement used persistent metadata as a routing fallback")
	}
}

func TestDaemonCommandPlacementUsesInjectedAuthorityCatalog(t *testing.T) {
	root := t.TempDir()
	containerDir := filepath.Join(root, "containers", "web")
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	info := ttcbundle.ContainerInfo{
		ID: "web", Name: "web", NodeID: "node-b", BundleDir: bundleDir,
		Branches: []ttcbundle.BranchInfo{{ID: "main", NodeID: "node-b", State: "running", CreatedAt: time.Unix(1, 0).UTC()}},
	}
	if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), info); err != nil {
		t.Fatal(err)
	}
	// Current-format clustered roots resolve placements only through the
	// injected authority catalog.
	authorityPlacements, err := cluster.OpenPlacementStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := authorityPlacements.Create(cluster.PlacementRecord{
		FamilyID: "web", BranchID: "main", PhysicalContainer: "web", PhysicalBranch: "main",
		OwnerNode: "node-b", OwnerIncarnation: "boot-b", State: cluster.PlacementRunning,
	}, time.Unix(2, 0).UTC()); err != nil {
		t.Fatal(err)
	}
	owner, claims, err := daemonCommandPlacementWithCatalog(root, authorityPlacements, []string{"rm", "-f", "web@main"})
	if err != nil {
		t.Fatal(err)
	}
	if owner != "node-b" || len(claims) != 1 || claims[0].BranchID != "main" {
		t.Fatalf("placement owner=%q claims=%+v", owner, claims)
	}
}

func TestLoadDistributedFamilyIdentityUsesAuthorityDuringNFSVisibilityLag(t *testing.T) {
	placements, err := cluster.OpenPlacementStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := placements.Create(cluster.PlacementRecord{
		FamilyID: "family-id", FamilyName: "web", BranchID: "main",
		PhysicalContainer: "family-id", PhysicalBranch: "main",
		OwnerNode: "node-a", OwnerIncarnation: "inc-a", State: cluster.PlacementPaused,
	}, time.Now()); err != nil {
		t.Fatal(err)
	}
	// The store deliberately contains no container directory, modeling an NFS
	// client whose negative-entry cache has not observed the owner's metadata.
	info, err := loadDistributedFamilyIdentity(ttcbundle.Store{Root: t.TempDir()}, placements, "web")
	if err != nil {
		t.Fatal(err)
	}
	if info.ID != "family-id" || info.DistributedFamilyID != "family-id" || info.Name != "web" {
		t.Fatalf("identity=%+v", info)
	}
}

func TestDaemonCommandMayAwaitColdUnplacement(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "containers", "family-id", "container.json")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	bundleDir := filepath.Join(filepath.Dir(path), "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeCurrentBundleFixture(path, ttcbundle.ContainerInfo{
		ID: "family-id", Name: "web", State: "dehydrated", BundleDir: bundleDir,
		Branches: []ttcbundle.BranchInfo{{ID: "cold", State: "dehydrated", StorageState: "publishing", PublicationID: "publication-test"}},
	}); err != nil {
		t.Fatal(err)
	}
	if !daemonCommandMayAwaitColdUnplacement(root, nil, []string{"rehydrate", "web@cold"}) {
		t.Fatal("cold rehydrate was not recognized as an asynchronous publication race")
	}
	if daemonCommandMayAwaitColdUnplacement(root, nil, []string{"exec", "web@cold", "true"}) {
		t.Fatal("non-lifecycle command may wait for cold unplacement")
	}
	info, err := (ttcbundle.Store{Root: root}).LoadContainer("web")
	if err != nil {
		t.Fatal(err)
	}
	info.Branches[0].State = "running"
	if err := writeCurrentBundleFixture(path, info); err != nil {
		t.Fatal(err)
	}
	if daemonCommandMayAwaitColdUnplacement(root, nil, []string{"rehydrate", "web@cold"}) {
		t.Fatal("running branch may wait for conflicting placement")
	}
}

type branchAwarePlacementCatalog struct {
	cluster.PlacementCatalog
	branches map[string]cluster.BranchAuthority
}

func TestRemoveContainerPlacementsResolvesMigratedPhysicalBranch(t *testing.T) {
	placements, err := cluster.OpenPlacementStore(filepath.Join(t.TempDir(), "placements"))
	if err != nil {
		t.Fatal(err)
	}
	transactions, err := cluster.OpenStore(filepath.Join(t.TempDir(), "transactions"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := placements.Create(cluster.PlacementRecord{
		FamilyID: "family", BranchID: "main", PhysicalContainer: "physical", PhysicalBranch: "migration-1",
		OwnerNode: "node-a", OwnerIncarnation: "inc-a", State: cluster.PlacementRunning,
	}, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	backend := &runtimeBackend{nodeID: "node-a", distributedSource: &distributedSourceRuntime{
		placements: placements, transactions: transactions,
	}}
	if err := backend.removeContainerPlacements(ttcbundle.ContainerInfo{
		ID: "physical", DistributedFamilyID: "family",
		Branches: []ttcbundle.BranchInfo{{ID: "migration-1"}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := placements.Lookup("family", "main"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("removed migrated placement lookup error=%v, want not exist", err)
	}
}

func TestRemoveContainerPlacementsDoesNotMatchStaleLogicalNameInPhysicalRuntime(t *testing.T) {
	placements, err := cluster.OpenPlacementStore(filepath.Join(t.TempDir(), "placements"))
	if err != nil {
		t.Fatal(err)
	}
	transactions, err := cluster.OpenStore(filepath.Join(t.TempDir(), "transactions"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := placements.Create(cluster.PlacementRecord{
		FamilyID: "family", BranchID: "child", PhysicalContainer: "physical", PhysicalBranch: "migration-current",
		OwnerNode: "node-a", OwnerIncarnation: "inc-a", State: cluster.PlacementRunning,
	}, time.Now()); err != nil {
		t.Fatal(err)
	}
	backend := &runtimeBackend{nodeID: "node-a", distributedSource: &distributedSourceRuntime{
		placements: placements, transactions: transactions,
	}}
	if err := backend.removeContainerPlacements(ttcbundle.ContainerInfo{
		ID: "physical", DistributedFamilyID: "family", DistributedForkTransactionID: "fork-original",
		Branches: []ttcbundle.BranchInfo{{ID: "child"}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := placements.Lookup("family", "child"); err != nil {
		t.Fatalf("stale physical branch removed current placement: %v", err)
	}
}

func TestRemoveLogicalBranchPlacementRemovesPublishedUnplacedBranch(t *testing.T) {
	placements, err := cluster.OpenPlacementStore(filepath.Join(t.TempDir(), "placements"))
	if err != nil {
		t.Fatal(err)
	}
	transactions, err := cluster.OpenStore(filepath.Join(t.TempDir(), "transactions"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := placements.Create(cluster.PlacementRecord{
		FamilyID: "family", BranchID: "cold", State: cluster.PlacementUnplaced,
	}, time.Now()); err != nil {
		t.Fatal(err)
	}
	backend := &runtimeBackend{nodeID: "node-a", distributedSource: &distributedSourceRuntime{
		placements: placements, transactions: transactions,
	}}
	if err := backend.removeLogicalBranchPlacement("family", "cold"); err != nil {
		t.Fatal(err)
	}
	if _, err := placements.Lookup("family", "cold"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("removed published placement lookup error=%v, want not exist", err)
	}
	// Retries after a lost response must remain harmless.
	if err := backend.removeLogicalBranchPlacement("family", "cold"); err != nil {
		t.Fatalf("idempotent removal: %v", err)
	}
}

func TestDistributedFamilyHasPeerPlacementUsesLogicalFamily(t *testing.T) {
	standalone := &runtimeBackend{}
	if peers, err := standalone.distributedFamilyHasPeerPlacement("family", "main"); err != nil || peers {
		t.Fatalf("standalone peer lookup = (%t, %v), want (false, nil)", peers, err)
	}

	placements, err := cluster.OpenPlacementStore(filepath.Join(t.TempDir(), "placements"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	for _, record := range []cluster.PlacementRecord{
		{FamilyID: "family", BranchID: "main", PhysicalContainer: "family", PhysicalBranch: "main", OwnerNode: "node-a", OwnerIncarnation: "inc-a", State: cluster.PlacementRunning},
		{FamilyID: "family", BranchID: "child", PhysicalContainer: "physical-child", PhysicalBranch: "child", OwnerNode: "node-b", OwnerIncarnation: "inc-b", State: cluster.PlacementRunning},
		{FamilyID: "other", BranchID: "main", PhysicalContainer: "other", PhysicalBranch: "main", OwnerNode: "node-a", OwnerIncarnation: "inc-a", State: cluster.PlacementRunning},
	} {
		if _, err := placements.Create(record, now); err != nil {
			t.Fatal(err)
		}
	}
	backend := &runtimeBackend{nodeID: "node-a", distributedSource: &distributedSourceRuntime{placements: placements}}
	if peers, err := backend.distributedFamilyHasPeerPlacement("family", "main"); err != nil || !peers {
		t.Fatalf("cluster peer lookup = (%t, %v), want (true, nil)", peers, err)
	}
	child, err := placements.Lookup("family", "child")
	if err != nil {
		t.Fatal(err)
	}
	if err := placements.Remove("family", "child", child.Generation); err != nil {
		t.Fatal(err)
	}
	if peers, err := backend.distributedFamilyHasPeerPlacement("family", "main"); err != nil || peers {
		t.Fatalf("final logical branch lookup = (%t, %v), want (false, nil)", peers, err)
	}
}

func (c branchAwarePlacementCatalog) Branch(family, branch string) (*cluster.BranchAuthority, error) {
	record, ok := c.branches[family+"\x00"+branch]
	if !ok {
		return nil, os.ErrNotExist
	}
	return &record, nil
}

func TestProcessFreeStartRelocationEligibility(t *testing.T) {
	root := t.TempDir()
	containerDir := filepath.Join(root, "containers", "family")
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), ttcbundle.ContainerInfo{
		ID: "family", Name: "web", BundleDir: bundleDir, State: "created",
		Branches: []ttcbundle.BranchInfo{{ID: "main", FilesystemBranch: "main", State: "created"}},
	}); err != nil {
		t.Fatal(err)
	}
	base, err := cluster.OpenPlacementStore(filepath.Join(root, "placements"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := base.Create(cluster.PlacementRecord{
		FamilyID: "family", FamilyName: "web", BranchID: "main", OwnerNode: "node-a", OwnerIncarnation: "inc-a",
		PhysicalContainer: "family", PhysicalBranch: "main", State: cluster.PlacementMaterializing,
	}, time.Now()); err != nil {
		t.Fatal(err)
	}
	catalog := branchAwarePlacementCatalog{PlacementCatalog: base, branches: map[string]cluster.BranchAuthority{
		"family\x00main": {FamilyID: "family", BranchID: "main", Lifecycle: "created"},
	}}
	operands, ok, err := processFreeStartRelocationOperands(root, catalog, []string{"start", "-a", "web@main"})
	if err != nil || !ok || !slices.Equal(operands, []string{"web@main"}) {
		t.Fatalf("created relocation = (%v, %t, %v)", operands, ok, err)
	}
	owner, claims, err := daemonCommandPlacementWithCatalog(root, catalog, []string{"cp", "/etc/hostname", "web@main:/prepared"})
	if err != nil || owner != "node-a" || len(claims) != 1 || !claims[0].AllowMaterializing {
		t.Fatalf("created cp route = (%q, %+v, %v)", owner, claims, err)
	}
	branch := catalog.branches["family\x00main"]
	branch.Lifecycle = "running"
	catalog.branches["family\x00main"] = branch
	if _, ok, err := processFreeStartRelocationOperands(root, catalog, []string{"start", "web@main"}); err != nil || ok {
		t.Fatalf("running relocation eligibility = (%t, %v), want false", ok, err)
	}
	// A branch whose rehydration failed on the node that claimed it can be
	// removed there, and nothing else can be done to it but retrying. The
	// claim made its lifecycle the placement's.
	branch.Lifecycle = "materializing"
	catalog.branches["family\x00main"] = branch
	owner, claims, err = daemonCommandPlacementWithCatalog(root, catalog, []string{"rm", "-f", "web@main"})
	if err != nil || owner != "node-a" || len(claims) != 1 || !claims[0].AllowMaterializing {
		t.Fatalf("rm of a branch whose rehydration failed routes to (%q, %+v, %v)", owner, claims, err)
	}
	for _, args := range [][]string{{"exec", "web@main", "true"}, {"cp", "/etc/hostname", "web@main:/prepared"}} {
		if _, _, err := daemonCommandPlacementWithCatalog(root, catalog, args); err == nil {
			t.Fatalf("%v of a materializing dehydrated branch was routed", args)
		}
	}
}

func TestDaemonCommandMayAwaitColdUnplacementUsesAuthority(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "containers", "family-id", "container.json")
	if err := os.MkdirAll(filepath.Join(filepath.Dir(path), "bundle"), 0700); err != nil {
		t.Fatal(err)
	}
	bundleDir := filepath.Join(filepath.Dir(path), "bundle")
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	// Deliberately stale derived metadata still describes a running branch.
	if err := writeCurrentBundleFixture(path, ttcbundle.ContainerInfo{
		ID: "family-id", Name: "web", State: "running", BundleDir: bundleDir,
		Branches: []ttcbundle.BranchInfo{{ID: "cold", State: "running"}},
	}); err != nil {
		t.Fatal(err)
	}
	base, err := cluster.OpenPlacementStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	catalog := branchAwarePlacementCatalog{
		PlacementCatalog: base,
		branches: map[string]cluster.BranchAuthority{"family-id\x00cold": {
			FamilyID: "family-id", BranchID: "cold", Generation: 3,
			Lifecycle: "dehydrating", PublicationID: "publication-3",
		}},
	}
	if !daemonCommandMayAwaitColdUnplacement(root, catalog, []string{"rehydrate", "web@cold"}) {
		t.Fatal("authority-authorized process-free publication was hidden by stale derived metadata")
	}
	// The publication committed since the command was routed by the
	// placement its commit released.
	branch := catalog.branches["family-id\x00cold"]
	branch.Lifecycle = "dehydrated"
	catalog.branches["family-id\x00cold"] = branch
	if !daemonCommandMayAwaitColdUnplacement(root, catalog, []string{"rehydrate", "web@cold"}) {
		t.Fatal("a command routed before its branch's dehydration committed may not wait for the released placement")
	}
	branch.Lifecycle = "running"
	catalog.branches["family-id\x00cold"] = branch
	if daemonCommandMayAwaitColdUnplacement(root, catalog, []string{"rehydrate", "web@cold"}) {
		t.Fatal("running authority branch may wait for conflicting placement")
	}
}

func TestAwaitDaemonColdUnplacementWaitsForSameDestinationOwner(t *testing.T) {
	root := t.TempDir()
	containerDir := filepath.Join(root, "containers", "family-id")
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	// Derived metadata may still name the old owner after stop has captured the
	// process-free state. The authority lifecycle state is authoritative for deciding
	// whether start may wait for the asynchronous placement release.
	if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), ttcbundle.ContainerInfo{
		ID: "family-id", Name: "web", State: "exited", BundleDir: bundleDir,
		Branches: []ttcbundle.BranchInfo{{ID: "cold", NodeID: "node-a", State: "exited"}},
	}); err != nil {
		t.Fatal(err)
	}
	base, err := cluster.OpenPlacementStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	record, err := base.Create(cluster.PlacementRecord{
		FamilyID: "family-id", BranchID: "cold", PhysicalContainer: "family-id", PhysicalBranch: "cold",
		OwnerNode: "node-a", OwnerIncarnation: "inc-a", State: cluster.PlacementRunning,
	}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	catalog := branchAwarePlacementCatalog{
		PlacementCatalog: base,
		branches: map[string]cluster.BranchAuthority{"family-id\x00cold": {
			FamilyID: "family-id", BranchID: "cold", Generation: record.Generation,
			Lifecycle: "exited", Roots: cluster.DurableRoots{FilesystemRoot: "cold/fs.manifest"},
		}},
	}
	if !daemonCommandMayAwaitColdUnplacement(root, catalog, []string{"start", "web@cold"}) {
		t.Fatal("exited branch was not recognized as awaiting placement release")
	}
	released := make(chan error, 1)
	go func() {
		time.Sleep(5 * time.Millisecond)
		_, err := base.Unplace("family-id", "cold", "node-a", "inc-a", record.Generation, time.Now())
		released <- err
	}()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	owner, claims, err := awaitDaemonColdUnplacement(ctx, root, catalog, []string{"start", "web@cold"})
	if err != nil {
		t.Fatal(err)
	}
	if err := <-released; err != nil {
		t.Fatal(err)
	}
	if owner != "" || len(claims) != 0 {
		t.Fatalf("awaitDaemonColdUnplacement owner=%q claims=%+v, want unplaced", owner, claims)
	}
}

func TestWaitForCommittedColdBranchMetadataRepairsPublisherCrash(t *testing.T) {
	root := t.TempDir()
	containerDir := filepath.Join(root, "containers", "family-id")
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	const publicationID = "publication-test"
	manifest := coldManifestPath(root, "family-id", "cold", publicationID)
	if err := os.MkdirAll(filepath.Dir(manifest), 0700); err != nil {
		t.Fatal(err)
	}
	encodedManifest, err := json.Marshal(coldBranchManifest{
		Version: 5, Container: "family-id", Branch: "cold", PublicationID: publicationID, Kind: "dehydrate",
		MemorySnapshot: 17,
		ControlRoot:    ttcsnapshot.ObjectID{Snapshot: 17, Ordinal: 1, Kind: ttcsnapshot.ObjectKindMetadata}.String(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manifest, append(encodedManifest, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	metadataPath := filepath.Join(containerDir, "container.json")
	initial := ttcbundle.ContainerInfo{
		ID: "family-id", Name: "web", State: "dehydrated", BundleDir: bundleDir,
		Branches: []ttcbundle.BranchInfo{{
			// Model a publisher crash after the authority committed the new roots but before
			// it replaced the physical branch's preceding shared manifest.
			ID: "cold", State: "running", StorageState: "local",
			PublicationID:   publicationID,
			StorageManifest: coldManifestPath(root, "family-id", "cold", "publication-previous"),
			SnapshotID:      17, NodeID: "node-old", CreatedAt: time.Unix(1, 0).UTC(),
		}},
	}
	if err := writeCurrentBundleFixture(metadataPath, initial); err != nil {
		t.Fatal(err)
	}
	relativeManifest, err := filepath.Rel(root, manifest)
	if err != nil {
		t.Fatal(err)
	}
	authority := cluster.BranchAuthority{
		FamilyID: "family-id", BranchID: "cold", PublicationID: publicationID, Lifecycle: "dehydrated",
		Roots: cluster.DurableRoots{FilesystemRoot: relativeManifest, MemorySnapshot: 17},
	}
	store := ttcbundle.Store{Root: root}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	info, branch, err := waitForCommittedColdBranchMetadata(ctx, store, "family-id", "cold", authority)
	if err != nil {
		t.Fatal(err)
	}
	if info.ID != "family-id" || branch.StorageState != "shared" || branch.StorageManifest != manifest || !branch.Unplaced {
		t.Fatalf("completed metadata info=%+v branch=%+v", info, branch)
	}
}

// A branch renamed after its stop began holds the stop's publication under
// its new name, and the manifest the stop published names it by the old
// one. A start of the renamed branch looked the old name up, "branch "x"
// does not exist", and a branch that took the old name since was refused
// for the publication, or completed with it, stopped and unplaced.
func TestWaitForCommittedColdBranchMetadataFollowsARenamedBranch(t *testing.T) {
	root := t.TempDir()
	containerDir := filepath.Join(root, "containers", "family-id")
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	const publicationID = "publication-test"
	manifest := coldManifestPath(root, "family-id", "x", publicationID)
	if err := os.MkdirAll(filepath.Dir(manifest), 0700); err != nil {
		t.Fatal(err)
	}
	encodedManifest, err := json.Marshal(coldBranchManifest{
		Version: 5, Container: "family-id", Branch: "x", PublicationID: publicationID, Kind: "stop",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manifest, append(encodedManifest, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	relativeManifest, err := filepath.Rel(root, manifest)
	if err != nil {
		t.Fatal(err)
	}
	primary := ttcbundle.BranchInfo{ID: "main", State: "running", StorageState: "local", NodeID: "node-a"}
	publishing := ttcbundle.BranchInfo{ID: "y", State: "exited", StorageState: "publishing", PublicationID: publicationID, NodeID: "node-a"}
	// A fork of the branch, started from the manifest, names it too.
	taken := ttcbundle.BranchInfo{ID: "x", State: "running", StorageState: "local", StorageManifest: manifest, NodeID: "node-a"}
	for _, tc := range []struct {
		name        string
		branches    []ttcbundle.BranchInfo
		publication string
	}{
		{name: "publishing", branches: []ttcbundle.BranchInfo{primary, publishing}, publication: publicationID},
		{name: "publishing, name taken", branches: []ttcbundle.BranchInfo{primary, publishing, taken}, publication: publicationID},
		// The authority consumed the publication after its worker crashed.
		{name: "consumed, name taken", branches: []ttcbundle.BranchInfo{primary, taken, publishing}},
		// The worker completed the record, and the authority consumed the
		// publication.
		{name: "completed, name taken", branches: []ttcbundle.BranchInfo{primary, taken, {
			ID: "y", State: "exited", StorageState: "shared", StorageManifest: manifest, Unplaced: true,
		}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), ttcbundle.ContainerInfo{
				ID: "family-id", Name: "web", BundleDir: bundleDir, Branches: tc.branches,
			}); err != nil {
				t.Fatal(err)
			}
			authority := cluster.BranchAuthority{
				FamilyID: "family-id", BranchID: "y", PublicationID: tc.publication, Lifecycle: "exited",
				Roots: cluster.DurableRoots{FilesystemRoot: relativeManifest},
			}
			store := ttcbundle.Store{Root: root}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			_, branch, err := waitForCommittedColdBranchMetadata(ctx, store, "family-id", "y", authority)
			if err != nil {
				t.Fatal(err)
			}
			if branch.ID != "y" || branch.StorageState != "shared" || branch.StorageManifest != manifest || !branch.Unplaced || branch.PublicationID != tc.publication {
				t.Fatalf("resolved branch %+v", branch)
			}
			info, err := store.LoadRuntimeContainer("family-id")
			if err != nil {
				t.Fatal(err)
			}
			for _, recorded := range info.Branches {
				if recorded.ID != "y" && (recorded.State != "running" || recorded.StorageState != "local" || recorded.Unplaced) {
					t.Errorf("branch %s was completed with the publication: %+v", recorded.ID, recorded)
				}
			}
		})
	}
}

func TestColdManifestBranch(t *testing.T) {
	const path = "/shared/cold/manifests/x/publication-1.json"
	manifest := coldBranchManifest{Container: "family", Branch: "x", PublicationID: "publication-1"}
	holding := ttcbundle.BranchInfo{ID: "y", State: "exited", StorageState: "publishing", PublicationID: "publication-1"}
	completed := ttcbundle.BranchInfo{ID: "y", State: "exited", StorageState: "shared", StorageManifest: "/shared/cold/manifests/x/./publication-1.json", Unplaced: true}
	activated := ttcbundle.BranchInfo{ID: "y", State: "running", StorageState: "local", StorageManifest: path}
	named := ttcbundle.BranchInfo{ID: "x", State: "running", StorageState: "local", StorageManifest: path}
	for _, tc := range []struct {
		name     string
		branches []ttcbundle.BranchInfo
		want     string // "" for an error
	}{
		{name: "not renamed", branches: []ttcbundle.BranchInfo{{ID: "main"}, {ID: "x", PublicationID: "publication-1"}}, want: "x"},
		{name: "holds the publication", branches: []ttcbundle.BranchInfo{{ID: "main"}, holding}, want: "y"},
		{name: "holds the publication, name taken", branches: []ttcbundle.BranchInfo{named, holding}, want: "y"},
		{name: "completed and consumed", branches: []ttcbundle.BranchInfo{{ID: "main"}, completed}, want: "y"},
		{name: "completed and consumed, name taken", branches: []ttcbundle.BranchInfo{named, completed}, want: "y"},
		// An activated branch names the manifest as its ancestor, which
		// does not make it the manifest's.
		{name: "activated", branches: []ttcbundle.BranchInfo{{ID: "main"}, activated}},
		{name: "activated, name taken", branches: []ttcbundle.BranchInfo{named, activated}, want: "x"},
		// A fork that its node gave up names its source's manifest.
		{name: "unplaced fork", branches: []ttcbundle.BranchInfo{{ID: "main"}, {
			ID: "y", State: "exited", StorageState: "local", StorageManifest: path, Unplaced: true,
		}}},
		{name: "completed elsewhere", branches: []ttcbundle.BranchInfo{{ID: "main"}, {
			ID: "y", State: "exited", StorageState: "shared", StorageManifest: "/shared/cold/manifests/x/publication-0.json", Unplaced: true,
		}}},
		{name: "two hold it", branches: []ttcbundle.BranchInfo{{ID: "main"}, holding, {ID: "z", PublicationID: "publication-1"}}},
		{name: "two hold it, one by the name", branches: []ttcbundle.BranchInfo{{ID: "x", PublicationID: "publication-1"}, holding}, want: "x"},
	} {
		branch, err := coldManifestBranch(ttcbundle.ContainerInfo{ID: "family", Branches: tc.branches}, manifest, path)
		if tc.want == "" {
			if err == nil {
				t.Errorf("%s: resolved %q", tc.name, branch.ID)
			}
			continue
		}
		if err != nil || branch.ID != tc.want {
			t.Errorf("%s: resolved %q, %v; want %q", tc.name, branch.ID, err, tc.want)
		}
	}
}

func TestPublicationUnderWay(t *testing.T) {
	errRead := errors.New("reading the publication")
	for _, tc := range []struct {
		name    string
		branch  *cluster.BranchAuthority
		state   cluster.PublicationState
		missing bool
		err     error
		want    bool
	}{
		{name: "no branch"},
		{name: "no publication", branch: &cluster.BranchAuthority{}, state: cluster.PublicationPreparing},
		{name: "preparing", branch: &cluster.BranchAuthority{PublicationID: "p"}, state: cluster.PublicationPreparing, want: true},
		{name: "captured", branch: &cluster.BranchAuthority{PublicationID: "p"}, state: cluster.PublicationReady, want: true},
		{name: "committed", branch: &cluster.BranchAuthority{PublicationID: "p"}, state: cluster.PublicationCommitted},
		{name: "canceled", branch: &cluster.BranchAuthority{PublicationID: "p"}, state: cluster.PublicationCanceled},
		{name: "failed", branch: &cluster.BranchAuthority{PublicationID: "p"}, state: cluster.PublicationFailed},
		{name: "missing", branch: &cluster.BranchAuthority{PublicationID: "p"}, state: cluster.PublicationPreparing, missing: true},
		{name: "unreadable", branch: &cluster.BranchAuthority{PublicationID: "p"}, state: cluster.PublicationPreparing, err: errRead},
	} {
		got, err := publicationUnderWay(tc.branch, func(id string) (cluster.PublicationRecord, bool, error) {
			if id != "p" {
				t.Errorf("%s: read publication %q", tc.name, id)
			}
			return cluster.PublicationRecord{PublicationID: id, State: tc.state}, !tc.missing, tc.err
		})
		if got != tc.want || !errors.Is(err, tc.err) {
			t.Errorf("%s: under way %t, %v; want %t, %v", tc.name, got, err, tc.want, tc.err)
		}
	}
}

func TestWaitForCommittedColdBranchMetadataWaitsForManifestVisibility(t *testing.T) {
	root := t.TempDir()
	const publicationID = "publication-delayed"
	containerDir := filepath.Join(root, "containers", "physical")
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	manifestPath := coldManifestPath(root, "physical", "cold", publicationID)
	if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), ttcbundle.ContainerInfo{
		ID: "physical", Name: "physical", DistributedFamilyID: "family", BundleDir: bundleDir,
		Branches: []ttcbundle.BranchInfo{{
			ID: "cold", State: "dehydrated", Unplaced: true, StorageState: "shared",
			PublicationID: publicationID, StorageManifest: manifestPath, SnapshotID: 19,
		}},
	}); err != nil {
		t.Fatal(err)
	}
	relativeManifest, err := filepath.Rel(root, manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	authority := cluster.BranchAuthority{
		FamilyID: "family", BranchID: "cold", PublicationID: publicationID, Lifecycle: "dehydrated",
		Roots: cluster.DurableRoots{FilesystemRoot: relativeManifest, MemorySnapshot: 19},
	}
	written := make(chan error, 1)
	go func() {
		time.Sleep(75 * time.Millisecond)
		if err := os.MkdirAll(filepath.Dir(manifestPath), 0700); err != nil {
			written <- err
			return
		}
		encoded, err := json.Marshal(coldBranchManifest{
			Version: 5, Container: "physical", Branch: "cold", PublicationID: publicationID,
			Kind: "dehydrate", MemorySnapshot: 19,
			ControlRoot: ttcsnapshot.ObjectID{Snapshot: 19, Ordinal: 1, Kind: ttcsnapshot.ObjectKindMetadata}.String(),
		})
		if err == nil {
			// Production publication installs manifests with a durable rename.
			// Preserve that atomic-visibility contract in this timing test; a
			// direct WriteFile can expose a transient empty JSON file and tests a
			// corruption path rather than delayed NFS visibility.
			err = writeDurableJSON(manifestPath, json.RawMessage(encoded))
		}
		written <- err
	}()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, branch, err := waitForCommittedColdBranchMetadata(ctx, ttcbundle.Store{Root: root}, "family", "cold", authority)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-written; err != nil {
		t.Fatal(err)
	}
	if branch.PublicationID != publicationID || branch.SnapshotID != 19 {
		t.Fatalf("resolved branch=%+v", branch)
	}
}

func TestWaitForCommittedColdBranchMetadataIgnoresLocalCacheState(t *testing.T) {
	root := t.TempDir()
	const publicationID = "publication-cold"
	containerDir := filepath.Join(root, "containers", "physical")
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	manifestPath := coldManifestPath(root, "physical", "cold", publicationID)
	if err := os.MkdirAll(filepath.Dir(manifestPath), 0700); err != nil {
		t.Fatal(err)
	}
	manifest := coldBranchManifest{
		Version: 5, Container: "physical", Branch: "cold", PublicationID: publicationID, Kind: "dehydrate",
		MemorySnapshot: 17,
		ControlRoot:    ttcsnapshot.ObjectID{Snapshot: 17, Ordinal: 1, Kind: ttcsnapshot.ObjectKindMetadata}.String(),
	}
	encoded, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manifestPath, append(encoded, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), ttcbundle.ContainerInfo{
		ID: "physical", Name: "physical", DistributedFamilyID: "family", BundleDir: bundleDir,
		Branches: []ttcbundle.BranchInfo{{
			ID: "cold", State: "dehydrated", Unplaced: true,
			StorageState: "materializing", PublicationID: publicationID, StorageManifest: manifestPath,
			SnapshotID: 17,
		}},
	}); err != nil {
		t.Fatal(err)
	}
	relativeManifest, err := filepath.Rel(root, manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	authority := cluster.BranchAuthority{
		FamilyID: "family", BranchID: "cold", PublicationID: publicationID, Lifecycle: "dehydrated",
		Roots: cluster.DurableRoots{FilesystemRoot: relativeManifest, MemorySnapshot: 17},
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, branch, err := waitForCommittedColdBranchMetadata(ctx, ttcbundle.Store{Root: root}, "family", "cold", authority)
	if err != nil {
		t.Fatal(err)
	}
	if branch.PublicationID != publicationID || branch.StorageManifest != manifestPath {
		t.Fatalf("resolved branch=%+v", branch)
	}
}

func TestWaitForCommittedColdBranchMetadataUsesFilesystemRootAfterMemoryDiscard(t *testing.T) {
	root := t.TempDir()
	const (
		publicationID  = "publication-cold"
		physicalID     = "physical-cold"
		physicalBranch = "transaction-cold"
	)
	containerDir := filepath.Join(root, "containers", physicalID)
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	manifestPath := coldManifestPath(root, physicalID, physicalBranch, publicationID)
	if err := os.MkdirAll(filepath.Dir(manifestPath), 0700); err != nil {
		t.Fatal(err)
	}
	encodedManifest, err := json.Marshal(coldBranchManifest{
		Version: 5, Container: physicalID, Branch: physicalBranch, PublicationID: publicationID, Kind: "dehydrate",
		MemorySnapshot: 17,
		ControlRoot:    ttcsnapshot.ObjectID{Snapshot: 17, Ordinal: 1, Kind: ttcsnapshot.ObjectKindMetadata}.String(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manifestPath, append(encodedManifest, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), ttcbundle.ContainerInfo{
		ID: physicalID, Name: physicalID, DistributedFamilyID: "family-id", BundleDir: bundleDir,
		Branches: []ttcbundle.BranchInfo{{
			ID: physicalBranch, State: "exited", Unplaced: true, StorageState: "shared",
			PublicationID: publicationID, StorageManifest: manifestPath,
		}},
	}); err != nil {
		t.Fatal(err)
	}
	relativeManifest, err := filepath.Rel(root, manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	authority := cluster.BranchAuthority{
		FamilyID: "family-id", BranchID: "cold", Lifecycle: "exited",
		Roots: cluster.DurableRoots{FilesystemRoot: relativeManifest},
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	info, branch, err := waitForCommittedColdBranchMetadata(ctx, ttcbundle.Store{Root: root}, "family-id", "cold", authority)
	if err != nil {
		t.Fatal(err)
	}
	if info.ID != physicalID || branch.ID != physicalBranch || branch.PublicationID != "" {
		t.Fatalf("resolved info=%q branch=%+v", info.ID, branch)
	}
}

func TestWaitForCommittedColdBranchMetadataRepairsLifecycleAfterMemoryDiscard(t *testing.T) {
	root := t.TempDir()
	const (
		publicationID  = "publication-cold"
		physicalID     = "physical-cold"
		physicalBranch = "transaction-cold"
	)
	containerDir := filepath.Join(root, "containers", physicalID)
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	manifestPath := coldManifestPath(root, physicalID, physicalBranch, publicationID)
	if err := os.MkdirAll(filepath.Dir(manifestPath), 0700); err != nil {
		t.Fatal(err)
	}
	encodedManifest, err := json.Marshal(coldBranchManifest{
		Version: 5, Container: physicalID, Branch: physicalBranch,
		PublicationID: publicationID, Kind: "dehydrate", MemorySnapshot: 17,
		ControlRoot: ttcsnapshot.ObjectID{Snapshot: 17, Ordinal: 1, Kind: ttcsnapshot.ObjectKindMetadata}.String(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manifestPath, append(encodedManifest, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	status := 137
	exitedAt := time.Unix(17, 0).UTC()
	if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), ttcbundle.ContainerInfo{
		ID: physicalID, Name: physicalID, DistributedFamilyID: "family", BundleDir: bundleDir,
		Branches: []ttcbundle.BranchInfo{{
			ID: physicalBranch, State: "dehydrated", Unplaced: true,
			ExitStatus: &status, ExitedAt: &exitedAt, StorageState: "shared",
			PublicationID: publicationID, StorageManifest: manifestPath,
		}},
	}); err != nil {
		t.Fatal(err)
	}
	relativeManifest, err := filepath.Rel(root, manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	authority := cluster.BranchAuthority{
		FamilyID: "family", BranchID: "cold", Lifecycle: "exited",
		Roots: cluster.DurableRoots{FilesystemRoot: relativeManifest},
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, branch, err := waitForCommittedColdBranchMetadata(ctx, ttcbundle.Store{Root: root}, "family", "cold", authority)
	if err != nil {
		t.Fatal(err)
	}
	if branch.State != "exited" || branch.PublicationID != "" || branch.ExitStatus == nil || *branch.ExitStatus != status || branch.ExitedAt == nil {
		t.Fatalf("repaired branch=%+v, want exited lifecycle with retained status", branch)
	}
}

// A released claim leaves the authority holding a branch "unplaced", which
// reads as what the branch's roots hold.
func TestAuthorityLifecycleOfAReleasedClaim(t *testing.T) {
	const unplaced = string(cluster.PlacementUnplaced)
	filesystem := cluster.DurableRoots{FilesystemRoot: "snapshot-packs/manifests/main.json"}
	memory := cluster.DurableRoots{FilesystemRoot: "snapshot-packs/manifests/main.json", MemoryRoot: "memory/main"}
	snapshot := cluster.DurableRoots{FilesystemRoot: "snapshot-packs/manifests/main.json", MemorySnapshot: 17}
	for _, tc := range []struct {
		name      string
		branch    cluster.BranchAuthority
		lifecycle string
		released  bool
	}{
		{name: "running", branch: cluster.BranchAuthority{Lifecycle: "running", Roots: memory}, lifecycle: "running"},
		{name: "stopped", branch: cluster.BranchAuthority{Lifecycle: "stopped", Roots: filesystem}, lifecycle: "exited"},
		{name: "dehydrated", branch: cluster.BranchAuthority{Lifecycle: "dehydrated", Roots: memory}, lifecycle: "dehydrated"},
		{name: "released start", branch: cluster.BranchAuthority{Lifecycle: unplaced, Roots: filesystem}, lifecycle: "exited"},
		{name: "released rehydration", branch: cluster.BranchAuthority{Lifecycle: unplaced, Roots: memory}, lifecycle: "dehydrated", released: true},
		{name: "released rehydration of a snapshot", branch: cluster.BranchAuthority{Lifecycle: unplaced, Roots: snapshot}, lifecycle: "dehydrated", released: true},
		{name: "released creation", branch: cluster.BranchAuthority{Lifecycle: unplaced}, lifecycle: "created"},
	} {
		if got := authorityLifecycle(tc.branch); got != tc.lifecycle {
			t.Errorf("%s: authorityLifecycle = %q, want %q", tc.name, got, tc.lifecycle)
		}
		if got := releasedDehydration(tc.branch); got != tc.released {
			t.Errorf("%s: releasedDehydration = %t, want %t", tc.name, got, tc.released)
		}
	}
}

// A branch the authority holds with no publication is durable once its
// placement is unplaced, exited with its filesystem root alone, or as a
// released claim left it: a wait for a branch that a released claim left to
// be durable never returned.
func TestUnpublishedBranchDurable(t *testing.T) {
	const unplaced = string(cluster.PlacementUnplaced)
	filesystem := cluster.DurableRoots{FilesystemRoot: "snapshot-packs/manifests/main.json"}
	memory := cluster.DurableRoots{FilesystemRoot: "snapshot-packs/manifests/main.json", MemoryRoot: "memory/main"}
	free := cluster.PlacementRecord{State: cluster.PlacementUnplaced}
	claimed := cluster.PlacementRecord{State: cluster.PlacementMaterializing, OwnerNode: "node-b"}
	for _, tc := range []struct {
		name      string
		branch    cluster.BranchAuthority
		placement cluster.PlacementRecord
		durable   bool
	}{
		{name: "exited", branch: cluster.BranchAuthority{Lifecycle: "exited", Roots: filesystem}, placement: free, durable: true},
		{name: "exited, claimed", branch: cluster.BranchAuthority{Lifecycle: "exited", Roots: filesystem}, placement: claimed},
		{name: "exited with memory", branch: cluster.BranchAuthority{Lifecycle: "exited", Roots: memory}, placement: free},
		{name: "exited without roots", branch: cluster.BranchAuthority{Lifecycle: "exited"}, placement: free},
		{name: "dehydrated", branch: cluster.BranchAuthority{Lifecycle: "dehydrated", Roots: memory}, placement: free},
		{name: "released start", branch: cluster.BranchAuthority{Lifecycle: unplaced, Roots: filesystem}, placement: free, durable: true},
		{name: "released rehydration", branch: cluster.BranchAuthority{Lifecycle: unplaced, Roots: memory}, placement: free, durable: true},
		{name: "released rehydration, claimed again", branch: cluster.BranchAuthority{Lifecycle: unplaced, Roots: memory}, placement: claimed},
		{name: "released creation", branch: cluster.BranchAuthority{Lifecycle: unplaced}, placement: free},
	} {
		if got := unpublishedBranchDurable(tc.branch, tc.placement); got != tc.durable {
			t.Errorf("%s: unpublishedBranchDurable = %t, want %t", tc.name, got, tc.durable)
		}
	}
}

// A claim that a start or a rehydration made, released before the command
// completed, leaves the authority holding the branch "unplaced", without its
// publication. Its record is repaired to what the branch's roots hold, with
// its exit and its memory snapshot: repaired to "unplaced", the branch was
// refused by every command for good.
func TestWaitForCommittedColdBranchMetadataReadsAReleasedClaim(t *testing.T) {
	for _, tc := range []struct {
		kind, state string
		snapshot    uint64
	}{
		{kind: "stop", state: "exited"},
		{kind: "dehydrate", state: "dehydrated", snapshot: 17},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			root := t.TempDir()
			const publicationID = "publication-cold"
			containerDir := filepath.Join(root, "containers", "family")
			bundleDir := filepath.Join(containerDir, "bundle")
			if err := os.MkdirAll(bundleDir, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
				t.Fatal(err)
			}
			manifestPath := coldManifestPath(root, "family", "main", publicationID)
			if err := os.MkdirAll(filepath.Dir(manifestPath), 0700); err != nil {
				t.Fatal(err)
			}
			manifest := coldBranchManifest{Version: 5, Container: "family", Branch: "main", PublicationID: publicationID, Kind: tc.kind}
			if tc.snapshot != 0 {
				manifest.MemorySnapshot = tc.snapshot
				manifest.ControlRoot = ttcsnapshot.ObjectID{Snapshot: ttcsnapshot.SnapshotID(tc.snapshot), Ordinal: 1, Kind: ttcsnapshot.ObjectKindMetadata}.String()
			}
			encoded, err := json.Marshal(manifest)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(manifestPath, append(encoded, '\n'), 0600); err != nil {
				t.Fatal(err)
			}
			// The record names the node whose claim was released.
			status := 3
			if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), ttcbundle.ContainerInfo{
				ID: "family", Name: "web", BundleDir: bundleDir,
				Branches: []ttcbundle.BranchInfo{{
					ID: "main", State: tc.state, NodeID: "node-b", ExitStatus: &status, StorageState: "shared",
					PublicationID: publicationID, StorageManifest: manifestPath, SnapshotID: tc.snapshot,
				}},
			}); err != nil {
				t.Fatal(err)
			}
			relativeManifest, err := filepath.Rel(root, manifestPath)
			if err != nil {
				t.Fatal(err)
			}
			authority := cluster.BranchAuthority{
				FamilyID: "family", BranchID: "main", Lifecycle: string(cluster.PlacementUnplaced),
				Roots: cluster.DurableRoots{FilesystemRoot: relativeManifest, MemorySnapshot: tc.snapshot},
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			_, branch, err := waitForCommittedColdBranchMetadata(ctx, ttcbundle.Store{Root: root}, "family", "main", authority)
			if err != nil {
				t.Fatal(err)
			}
			if branch.State != tc.state || branch.PublicationID != "" || !branch.Unplaced || branch.NodeID != "" ||
				branch.ExitStatus == nil || *branch.ExitStatus != status || branch.SnapshotID != tc.snapshot {
				t.Fatalf("repaired branch=%+v, want it %s and unplaced, with its exit and snapshot", branch, tc.state)
			}
		})
	}
}

// ps and inspect list a branch that a released claim left as what its roots
// hold, with its exit: it was listed "unplaced", with no exit status.
func TestListingsReadAReleasedClaim(t *testing.T) {
	released := cluster.BranchAuthority{
		FamilyID: "family", BranchID: "main", Lifecycle: string(cluster.PlacementUnplaced),
		Roots: cluster.DurableRoots{FilesystemRoot: "snapshot-packs/manifests/main.json"},
	}
	placement := cluster.PlacementRecord{FamilyID: "family", BranchID: "main", State: cluster.PlacementUnplaced}
	got := mergeAuthoritativeBranch(Family{ID: "family"}, released, placement, true, nil, "/shared")
	if len(got.Branches) != 1 || got.Branches[0].State != "exited" {
		t.Fatalf("listed %+v, want main exited", got.Branches)
	}
	snapshot := &cluster.AuthorityState{Branches: map[string]cluster.BranchAuthority{"a": released}}
	if exited := exitedBranches(snapshot); !exited["family"]["main"] {
		t.Fatalf("exitedBranches = %v, want family's main", exited)
	}
}

// releasedStopBackend's dehydrated branch is one releasedDehydration holds.
type releasedStopBackend struct {
	*fakeBackend
	finalized int
}

func (b *releasedStopBackend) coldStopRefusal(target selector) error {
	return fmt.Errorf("cannot stop %s: %w", target, errReleasedDehydration)
}

func (b *releasedStopBackend) finalizeColdStopAuthority(selector, string) (bool, error) {
	b.finalized++
	return true, nil
}

// A stop of a dehydrated branch that the authority cannot record is refused
// before anything is discarded: the discard dropped the memory from the
// branch's record, which the authority still named as the branch's, and
// every later command of the branch failed.
func TestStopRefusesAReleasedDehydrationBeforeDiscarding(t *testing.T) {
	b := &releasedStopBackend{fakeBackend: &fakeBackend{}}
	target := branchOperationTarget{selector: selector{container: "web", branch: "main"}, state: "dehydrated"}
	if err := stopBranchLifecycle(target, 15, 10, b, true); !errors.Is(err, errReleasedDehydration) {
		t.Fatalf("stopBranchLifecycle = %v, want the refusal", err)
	}
	if len(b.discards) != 0 || b.finalized != 0 {
		t.Fatalf("discarded %v and finalized %d times, want neither", b.discards, b.finalized)
	}
}

// A claim of a dehydrated branch consumes its publication, and one released
// before the branch's rehydration completed leaves its record, repaired from
// the authority, naming none: the branch's rehydration was refused, "cold
// manifest publication is ..., branch publication is ...". The manifest is
// the branch's own if it holds the branch's process state.
func TestColdManifestIdentityOfAReleasedDehydration(t *testing.T) {
	info := ttcbundle.ContainerInfo{ID: "physical"}
	for _, tc := range []struct {
		name string
		edit func(*ttcbundle.BranchInfo, *coldBranchManifest)
		ok   bool
	}{
		{"released", nil, true},
		{"claimed again", func(branch *ttcbundle.BranchInfo, _ *coldBranchManifest) {
			branch.Unplaced, branch.NodeID = false, "node-a"
		}, true},
		{"renamed", func(branch *ttcbundle.BranchInfo, _ *coldBranchManifest) { branch.ID = "renamed" }, true},
		{"another snapshot", func(branch *ttcbundle.BranchInfo, _ *coldBranchManifest) { branch.SnapshotID = 3 }, false},
		{"another control root", func(branch *ttcbundle.BranchInfo, _ *coldBranchManifest) { branch.ControlRootObject = "other" }, false},
		{"no process state", func(branch *ttcbundle.BranchInfo, manifest *coldBranchManifest) {
			branch.SnapshotID, branch.ControlRootObject = 0, ""
			manifest.MemorySnapshot, manifest.ControlRoot = 0, ""
		}, false},
		{"being published", func(branch *ttcbundle.BranchInfo, _ *coldBranchManifest) { branch.StorageState = "publishing" }, false},
		{"another publication", func(branch *ttcbundle.BranchInfo, _ *coldBranchManifest) { branch.PublicationID = "publication-other" }, false},
	} {
		manifest := coldBranchManifest{Container: "physical", Branch: "main", PublicationID: "publication-cold", MemorySnapshot: 2, ControlRoot: "control"}
		branch := ttcbundle.BranchInfo{
			ID: "main", State: "dehydrated", StorageState: "shared", Unplaced: true,
			SnapshotID: 2, ControlRootObject: "control", StorageManifest: "/shared/cold.json",
		}
		if tc.edit != nil {
			tc.edit(&branch, &manifest)
		}
		if err := validateColdManifestIdentity(info, branch, manifest); (err == nil) != tc.ok {
			t.Errorf("%s: %v, want it accepted %t", tc.name, err, tc.ok)
		}
	}
}

// A start or a rehydration that refuses its branch's state claims nothing: a
// refused start of a dehydrated branch left it materializing.
func TestLifecycleCommandAcceptsState(t *testing.T) {
	for _, test := range []struct {
		command, state string
		accepts        bool
	}{
		{"start", "exited", true}, {"start", "created", true}, {"start", "failed", true},
		{"start", "dehydrated", false}, {"start", "running", false},
		{"rehydrate", "dehydrated", true}, {"rehydrate", "exited", false}, {"rehydrate", "running", false},
		{"restart", "dehydrated", true}, {"restart", "exited", true},
	} {
		if got := lifecycleCommandAcceptsState(test.command, test.state); got != test.accepts {
			t.Errorf("%s of a %s branch accepted=%t, want %t", test.command, test.state, got, test.accepts)
		}
	}
}

// Nor does a start that its peers on the node refuse.
func TestLifecycleCommandAcceptsBranch(t *testing.T) {
	target := ttcbundle.BranchInfo{ID: "target", NodeID: "node-a", State: "exited"}
	for _, test := range []struct {
		command string
		peer    ttcbundle.BranchInfo
		accepts bool
	}{
		{command: "start", peer: ttcbundle.BranchInfo{ID: "peer", NodeID: "node-a", State: "running"}, accepts: true},
		{command: "start", peer: ttcbundle.BranchInfo{ID: "peer", NodeID: "node-a", State: "dehydrating"}, accepts: true},
		{command: "start", peer: ttcbundle.BranchInfo{ID: "peer", NodeID: "node-a", State: "rehydrating"}},
		{command: "start", peer: ttcbundle.BranchInfo{ID: "peer", NodeID: "node-b", State: "rehydrating"}, accepts: true},
		{command: "restart", peer: ttcbundle.BranchInfo{ID: "peer", NodeID: "node-a", State: "rehydrating"}, accepts: true},
	} {
		info := ttcbundle.ContainerInfo{ID: "web", Branches: []ttcbundle.BranchInfo{target, test.peer}}
		if got := lifecycleCommandAcceptsBranch(test.command, info, target, "node-a"); got != test.accepts {
			t.Errorf("%s beside a %s peer on %s accepted=%t, want %t", test.command, test.peer.State, test.peer.NodeID, got, test.accepts)
		}
	}
	if lifecycleCommandAcceptsBranch("start", ttcbundle.ContainerInfo{ID: "web", Branches: []ttcbundle.BranchInfo{{ID: "target", State: "dehydrated"}}}, ttcbundle.BranchInfo{ID: "target", State: "dehydrated"}, "node-a") {
		t.Error("a start of a dehydrated branch was accepted")
	}
}

func TestClaimUnplacedLifecycleTargetRecordsSelectedNode(t *testing.T) {
	root := t.TempDir()
	local := t.TempDir()
	containerDir := filepath.Join(root, "containers", "web")
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	info := ttcbundle.ContainerInfo{
		ID: "web", Name: "web", NodeID: "node-b", BundleDir: bundleDir,
		// Model the short interval after the authority publication unplaced the branch but
		// before the derived shared container record cleared its old owner.
		Branches: []ttcbundle.BranchInfo{{ID: "main", NodeID: "node-old", State: "dehydrated", CreatedAt: time.Unix(1, 0).UTC()}},
	}
	if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), info); err != nil {
		t.Fatal(err)
	}
	placements, err := cluster.OpenPlacementStore(filepath.Join(root, "cluster", "placements"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := placements.Create(cluster.PlacementRecord{FamilyID: "web", BranchID: "main", State: cluster.PlacementUnplaced}, time.Now()); err != nil {
		t.Fatal(err)
	}
	directory, err := cluster.OpenNodeDirectory(filepath.Join(root, "cluster", "nodes"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	node, err := directory.Register(testElasticCapacityRecord("node-a", 0, 1<<60), now, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if node, err = directory.Transition(node.NodeID, node.Incarnation, cluster.NodeReady, now, time.Minute); err != nil {
		t.Fatal(err)
	}
	server := &daemonServer{clusterDirectory: directory, clusterCapabilities: &node.Capabilities}
	backend := &runtimeBackend{
		dataRoot: root, localRoot: local, nodeID: "node-a",
		distributedSource: &distributedSourceRuntime{directory: directory, placements: placements},
	}
	for range 2 {
		if err := server.claimUnplacedLifecycleTargets(backend, []string{"rehydrate", "web@main"}); err != nil {
			t.Fatal(err)
		}
	}
	record, err := placements.Lookup("web", "main")
	if err != nil {
		t.Fatal(err)
	}
	if record.OwnerNode != "node-a" || record.OwnerIncarnation != node.Incarnation || record.State != cluster.PlacementMaterializing {
		t.Fatalf("claimed placement=%+v", record)
	}
	claimed, err := (ttcbundle.Store{Root: root, ActiveRoot: local}).LoadContainer("web")
	if err != nil {
		t.Fatal(err)
	}
	if owner := claimed.BranchNodeID("main"); owner != "node-a" || claimed.Branches[0].Unplaced {
		t.Fatalf("claimed metadata owner=%q unplaced=%t", owner, claimed.Branches[0].Unplaced)
	}
	// Model a publisher that passed its generation check just before the
	// pre-command claim and commits an unplaced durable image while rehydrate
	// is already executing. The post-command claim must repair both catalogs.
	if _, err := placements.Unplace("web", "main", "node-a", node.Incarnation, record.Generation, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := (ttcbundle.Store{Root: root, ActiveRoot: local}).CompareAndSwapBranchNodeID("web", "main", "node-a", ""); err != nil {
		t.Fatal(err)
	}
	if err := server.claimUnplacedLifecycleTargets(backend, []string{"rehydrate", "web@main"}); err != nil {
		t.Fatal(err)
	}
	reclaimed, err := placements.Lookup("web", "main")
	if err != nil {
		t.Fatal(err)
	}
	if reclaimed.OwnerNode != "node-a" || reclaimed.State != cluster.PlacementMaterializing {
		t.Fatalf("post-publication claimed placement=%+v", reclaimed)
	}
	owner, claims, err := daemonCommandPlacementWithCatalog(root, placements, []string{"rehydrate", "web@main"})
	if err != nil {
		t.Fatal(err)
	}
	if owner != "node-a" || len(claims) != 1 || !claims[0].AllowMaterializing {
		t.Fatalf("materializing rehydrate route=(%q, %+v)", owner, claims)
	}
	if err := validateDaemonPlacementClaimsWithCatalog(root, "node-a", []string{"rehydrate", "web@main"}, claims, placements); err != nil {
		t.Fatalf("materializing rehydrate claim rejected: %v", err)
	}
	if _, _, err := daemonCommandPlacementWithCatalog(root, placements, []string{"exec", "web@main", "true"}); err == nil {
		t.Fatal("materializing branch allowed guest execution")
	}
	// Its memory past its target, the node admits no cold branch, but a
	// branch it ran stays its own: the claim repeated once the command ran
	// succeeds.
	if _, err := directory.Heartbeat(node.NodeID, node.Incarnation, 1<<61, time.Now(), time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := server.claimUnplacedLifecycleTargets(backend, []string{"start", "web@main"}); err == nil || !strings.Contains(err.Error(), "state=pressured") {
		t.Fatalf("a pressured node admitted a cold branch: %v", err)
	}
	if err := server.reclaimCompletedLifecycleTargets(backend, []string{"start", "web@main"}); err != nil {
		t.Fatalf("re-claiming the branch a pressured node ran: %v", err)
	}
}

// coldClaimFixture is cluster node node-a, whose family web, of an ID that is
// not its name, has one branch, main, dehydrated and unplaced. The node's
// backend reads placements through what wrap makes of the store, if wrap is
// not nil.
func coldClaimFixture(t *testing.T, wrap func(cluster.PlacementCatalog) cluster.PlacementCatalog) (*daemonServer, *runtimeBackend, *cluster.PlacementStore, string) {
	t.Helper()
	root := t.TempDir()
	const id = "5b1f0c2e7a9d4e6f8a3b2c1d0e9f8a7b6c5d4e3f2a1b0c9d8e7f6a5b4c3d2e1f"
	containerDir := filepath.Join(root, "containers", id)
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), ttcbundle.ContainerInfo{
		ID: id, Name: "web", NodeID: "node-b", BundleDir: bundleDir,
		Branches: []ttcbundle.BranchInfo{{ID: "main", State: "dehydrated", CreatedAt: time.Unix(1, 0).UTC()}},
	}); err != nil {
		t.Fatal(err)
	}
	store, err := cluster.OpenPlacementStore(filepath.Join(root, "cluster", "placements"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Create(cluster.PlacementRecord{FamilyID: id, BranchID: "main", State: cluster.PlacementUnplaced}, time.Now()); err != nil {
		t.Fatal(err)
	}
	directory, err := cluster.OpenNodeDirectory(filepath.Join(root, "cluster", "nodes"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	node, err := directory.Register(testElasticCapacityRecord("node-a", 0, 1<<60), now, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if node, err = directory.Transition(node.NodeID, node.Incarnation, cluster.NodeReady, now, time.Minute); err != nil {
		t.Fatal(err)
	}
	var placements cluster.PlacementCatalog = store
	if wrap != nil {
		placements = wrap(store)
	}
	server := &daemonServer{clusterDirectory: directory, clusterCapabilities: &node.Capabilities}
	backend := &runtimeBackend{
		dataRoot: root, localRoot: t.TempDir(), nodeID: "node-a",
		distributedSource: &distributedSourceRuntime{directory: directory, placements: placements},
	}
	return server, backend, store, id
}

// A rehydration routed here that a removal of its branch raced, which removed
// the branch after the command was routed, was refused naming the branch
// alone, `branch "gone" does not exist`. It names it as the client did, as a
// command routed after the removal is refused.
func TestClaimOfABranchRemovedSinceNamesItAsGiven(t *testing.T) {
	server, backend, _, _ := coldClaimFixture(t, nil)
	err := server.claimUnplacedLifecycleTargets(backend, []string{"rehydrate", "web@gone"})
	if err == nil || err.Error() != "branch web@gone does not exist" || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rehydration of a branch removed since: %v, want that web@gone does not exist", err)
	}
}

// racingPlacements is a placement catalog in which another node acts on a
// placement as a command reads it: after the first lookup, or before the first
// claim.
type racingPlacements struct {
	cluster.PlacementCatalog
	afterLookup, beforeClaim func()
}

// Lookup implements cluster.PlacementCatalog.Lookup.
func (p *racingPlacements) Lookup(family, branch string) (*cluster.PlacementRecord, error) {
	record, err := p.PlacementCatalog.Lookup(family, branch)
	if hook := p.afterLookup; hook != nil {
		p.afterLookup = nil
		hook()
	}
	return record, err
}

// ClaimUnplaced implements cluster.PlacementCatalog.ClaimUnplaced.
func (p *racingPlacements) ClaimUnplaced(family, branch, owner, incarnation, physicalContainer, physicalBranch string, generation uint64, state cluster.PlacementState, now time.Time) (*cluster.PlacementRecord, error) {
	if hook := p.beforeClaim; hook != nil {
		p.beforeClaim = nil
		hook()
	}
	return p.PlacementCatalog.ClaimUnplaced(family, branch, owner, incarnation, physicalContainer, physicalBranch, generation, state, now)
}

// A start or a rehydration of a cold branch that another node claims after
// the command resolved it, as a removal there claims it, found the placement
// the other node's and was refused, "cold-branch placement for fc@c1r41
// belongs to n1/...". It is refused as routed stale, as a command that
// resolved the branch there is, naming the node, whether the claim finds the
// placement the other node's or loses its own to the other's; its router then
// sends it on. A placement claimed but owned by no node is refused as before.
func TestClaimOfABranchAnotherNodeClaimsMeanwhile(t *testing.T) {
	for _, when := range []string{"resolved", "claiming", "unowned"} {
		t.Run(when, func(t *testing.T) {
			var racing *racingPlacements
			server, backend, store, id := coldClaimFixture(t, func(store cluster.PlacementCatalog) cluster.PlacementCatalog {
				racing = &racingPlacements{PlacementCatalog: store}
				return racing
			})
			// node-b claims the branch, as its removal there would.
			claim := func() {
				record, err := store.Lookup(id, "main")
				if err != nil {
					t.Error(err)
					return
				}
				if _, err := store.ClaimUnplaced(id, "main", "node-b", "boot-b", id, "main", record.Generation, cluster.PlacementMaterializing, time.Now()); err != nil {
					t.Error(err)
				}
			}
			switch when {
			case "resolved":
				racing.afterLookup = claim
			case "claiming":
				racing.beforeClaim = claim
			case "unowned":
				record, err := store.Lookup(id, "main")
				if err != nil {
					t.Fatal(err)
				}
				if err := store.Remove(id, "main", record.Generation); err != nil {
					t.Fatal(err)
				}
				if _, err := store.Create(cluster.PlacementRecord{FamilyID: id, BranchID: "main", State: cluster.PlacementCorrupted}, time.Now()); err != nil {
					t.Fatal(err)
				}
			}
			err := server.claimUnplacedLifecycleTargets(backend, []string{"rehydrate", "web@main"})
			var moved *remoteBranchOwnershipError
			if when == "unowned" {
				if err == nil || errors.As(err, &moved) || !strings.Contains(err.Error(), "cold-branch placement for web@main belongs to") {
					t.Fatalf("claim of a branch claimed by no node: %v, want it refused as before", err)
				}
				return
			}
			if !errors.As(err, &moved) || err.Error() != `branch web@main belongs to cluster node "node-b"` {
				t.Fatalf("claim of a branch node-b claimed meanwhile: %v, want it refused as node-b's", err)
			}
			// The command claimed nothing: the branch is node-b's.
			record, err := store.Lookup(id, "main")
			if err != nil {
				t.Fatal(err)
			}
			if record.OwnerNode != "node-b" || record.State != cluster.PlacementMaterializing {
				t.Errorf("placement after the refused claim: %+v, want node-b's claim", record)
			}
		})
	}
}

// Placement reconciliation leaves alone a family that a long operation works
// on without the lifecycle lock: its runtime and records are changing.
func TestPlacementReconciliationLeavesABusyFamily(t *testing.T) {
	root := t.TempDir()
	runsc := filepath.Join(t.TempDir(), "runsc")
	if err := os.WriteFile(runsc, []byte("#!/bin/sh\n[ \"$3\" = list ] && { echo '[]'; exit 0; }\nexit 2\n"), 0755); err != nil {
		t.Fatal(err)
	}
	placements, err := cluster.OpenPlacementStore(filepath.Join(root, "cluster", "placements"))
	if err != nil {
		t.Fatal(err)
	}
	directory, err := cluster.OpenNodeDirectory(filepath.Join(root, "cluster", "nodes"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	node, err := directory.Register(testElasticCapacityRecord("node-a", 0, 1<<60), now, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if node, err = directory.Transition(node.NodeID, node.Incarnation, cluster.NodeReady, now, time.Minute); err != nil {
		t.Fatal(err)
	}
	// A running placement with neither a runtime nor a record on its node is
	// what a removal leaves while it works.
	if _, err := placements.Create(cluster.PlacementRecord{
		FamilyID: "web", BranchID: "main", PhysicalContainer: "web", PhysicalBranch: "main",
		OwnerNode: "node-a", OwnerIncarnation: node.Incarnation, State: cluster.PlacementRunning,
	}, now); err != nil {
		t.Fatal(err)
	}
	var operations familyOperations
	op := &familyOperation{id: "web", name: "web", longOperation: longOperation{state: "removing", shown: true}}
	if err := operations.begin(op); err != nil {
		t.Fatal(err)
	}
	backend := &runtimeBackend{
		root: filepath.Join(root, "runsc-root"), runsc: runsc, dataRoot: root, localRoot: t.TempDir(), nodeID: "node-a",
		operations: &operations, stdin: strings.NewReader(""), stdout: io.Discard, stderr: io.Discard,
		distributedSource: &distributedSourceRuntime{directory: directory, placements: placements},
	}
	if err := backend.reconcilePlacementCatalog(); err != nil {
		t.Fatalf("reconcilePlacementCatalog: %v", err)
	}
	if _, err := placements.Lookup("web", "main"); err != nil {
		t.Fatalf("the placement of a family a long operation works on was removed: %v", err)
	}
	operations.end(op)
	// Retiring the removed placement's transactions needs the authority,
	// which this catalog has not; the removal itself comes first.
	if err := backend.reconcilePlacementCatalog(); err != nil && !strings.Contains(err.Error(), "retiring transactions for removed placement web@main") {
		t.Fatalf("reconcilePlacementCatalog: %v", err)
	}
	if _, err := placements.Lookup("web", "main"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the stale placement of an idle family remains: %v", err)
	}
}

// A node whose daemon was killed in a run, once the run had made the
// branch's sandbox and before it recorded the branch run, deletes that
// sandbox as it joins again: the record, which has the branch created,
// decides. Left, the sandbox kept every start of the branch out, "container
// ... is already running". So does one killed in a start of a stopped
// container, whose record has the branch exited. A sandbox the node's daemon
// may be making itself, once it is admitted, is left alone, and so is
// another family's runtime.
func TestJoiningNodeDeletesTheSandboxOfAnInterruptedStart(t *testing.T) {
	for _, test := range []struct {
		name string
		// stopped has the branch recorded exited, as a start of a stopped
		// container finds it.
		stopped bool
		// ready has the node admitted, as a reconciliation after its
		// joining one is.
		ready bool
		// physical has the container the runtime of another family's
		// branch.
		physical bool
		// absent has the node run no sandbox of the container.
		absent  bool
		deleted bool
	}{
		{name: "interrupted", deleted: true},
		{name: "stopped", stopped: true, deleted: true},
		{name: "admitted", ready: true},
		{name: "stopped and admitted", stopped: true, ready: true},
		{name: "another family's runtime", physical: true},
		{name: "never made", absent: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			root, local := t.TempDir(), t.TempDir()
			runtimeRoot := filepath.Join(t.TempDir(), "runtime")
			id := "web"
			state := "created"
			if test.stopped {
				state = "exited"
			}
			info := ttcbundle.ContainerInfo{
				ID: id, Name: "web", NodeID: "node-a",
				Branches: []ttcbundle.BranchInfo{{ID: "main", NodeID: "node-a", State: state, CreatedAt: time.Unix(1, 0).UTC()}},
			}
			if test.physical {
				id = "web-runtime"
				info.ID, info.DistributedFamilyID, info.DistributedPhysicalRuntime = id, "web", true
			}
			containerDir := filepath.Join(root, "containers", id)
			info.BundleDir = filepath.Join(containerDir, "bundle")
			if err := os.MkdirAll(info.BundleDir, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(info.BundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), info); err != nil {
				t.Fatal(err)
			}
			// The runtime lists the sandbox of the Sentry whose PID is in
			// "$0.pid" until it deletes it, and records what it runs.
			runsc := filepath.Join(t.TempDir(), "runsc")
			script := `#!/bin/sh
shift 2
echo "$*" >>"$0.calls"
case "$1" in
list)
	if [ -e "$0.pid" ] && [ ! -e "$0.gone" ]; then
		printf '[{"id":"` + id + `","pid":%s,"status":"created"}]\n' "$(cat "$0.pid")"
	else
		echo '[]'
	fi
	exit 0 ;;
timetravel)
	[ "$3" = branches ] && { echo '[{"ID":"main","State":"created"}]'; exit 0; } ;;
delete)
	: >"$0.gone"
	exit 0 ;;
esac
exit 2
`
			if err := os.WriteFile(runsc, []byte(script), 0755); err != nil {
				t.Fatal(err)
			}
			if !test.absent {
				// A stand-in Sentry of the container, of shell builtins alone.
				stdin, hold, err := os.Pipe()
				if err != nil {
					t.Fatal(err)
				}
				defer hold.Close()
				defer stdin.Close()
				sentry := exec.Command("bash", "-c", "exec -a 'ttc-sentry["+id+"]' bash -c 'while :; do read -t 30 || :; done' -- --root="+runtimeRoot+" "+id)
				sentry.Stdin = stdin
				if err := sentry.Start(); err != nil {
					t.Fatal(err)
				}
				defer func() {
					_ = sentry.Process.Kill()
					_ = sentry.Wait()
				}()
				deadline := time.Now().Add(5 * time.Second)
				for {
					processes, err := sentryProcessesForRuntimeRoot(runtimeRoot)
					if err != nil {
						t.Fatal(err)
					}
					if len(processes) == 1 && processes[0].PID == sentry.Process.Pid && processes[0].ContainerID == id {
						break
					}
					if time.Now().After(deadline) {
						t.Fatalf("the stand-in Sentry %d was not found: %+v", sentry.Process.Pid, processes)
					}
					time.Sleep(time.Millisecond)
				}
				if err := os.WriteFile(runsc+".pid", []byte(fmt.Sprint(sentry.Process.Pid)), 0600); err != nil {
					t.Fatal(err)
				}
			}
			placements, err := cluster.OpenPlacementStore(filepath.Join(root, "cluster", "placements"))
			if err != nil {
				t.Fatal(err)
			}
			directory, err := cluster.OpenNodeDirectory(filepath.Join(root, "cluster", "nodes"))
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			node, err := directory.Register(testElasticCapacityRecord("node-a", 0, 1<<60), now, time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			if test.ready {
				if node, err = directory.Transition(node.NodeID, node.Incarnation, cluster.NodeReady, now, time.Minute); err != nil {
					t.Fatal(err)
				}
			}
			// A node's incarnation outlives its daemons.
			if _, err := placements.Create(cluster.PlacementRecord{
				FamilyID: "web", BranchID: "main", PhysicalContainer: id, PhysicalBranch: "main",
				OwnerNode: "node-a", OwnerIncarnation: node.Incarnation, State: cluster.PlacementMaterializing,
			}, now); err != nil {
				t.Fatal(err)
			}
			var stderr strings.Builder
			backend := &runtimeBackend{
				root: runtimeRoot, runsc: runsc, dataRoot: root, localRoot: local, nodeID: "node-a",
				operations: &familyOperations{}, stdin: strings.NewReader(""), stdout: io.Discard, stderr: &stderr,
				distributedSource: &distributedSourceRuntime{directory: directory, placements: placements, transactions: &listedTransactions{}},
			}
			if err := backend.reconcilePlacementCatalog(); err != nil {
				t.Fatalf("reconcilePlacementCatalog: %v", err)
			}
			if stderr.Len() != 0 {
				t.Errorf("the reconciliation warned: %s", stderr.String())
			}
			calls, err := os.ReadFile(runsc + ".calls")
			if err != nil {
				t.Fatal(err)
			}
			ran := strings.Split(strings.TrimSpace(string(calls)), "\n")
			if deleted := slices.Contains(ran, "delete --force "+id); deleted != test.deleted {
				t.Errorf("deleted the sandbox %t, want %t; ran %q", deleted, test.deleted, ran)
			}
			// A branch that never started, of which the node runs no
			// sandbox, costs the node no runtime command but its inventory.
			if test.absent && !slices.Equal(ran, []string{"list --format=json --sandbox"}) {
				t.Errorf("ran %q for a branch with no sandbox", ran)
			}
			// The branch stays the node's to start.
			record, err := placements.Lookup("web", "main")
			if err != nil {
				t.Fatal(err)
			}
			if record.State != cluster.PlacementMaterializing || record.OwnerNode != "node-a" || record.OwnerIncarnation != node.Incarnation {
				t.Errorf("placement=%+v, want materializing on incarnation %s", record, node.Incarnation)
			}
		})
	}
}

// A pause records its branch paused before the branch's placement follows.
// A node whose daemon was killed in between proposed the placement's new
// state as it joined, which the authority refuses a node without execution
// authority, "placement owner: node state joining has no execution
// authority": the node did not start again. The joining node leaves the
// change to its reconciliation once admitted.
func TestJoiningNodeLeavesAPlacementStateToItsReadyPass(t *testing.T) {
	root, local := t.TempDir(), t.TempDir()
	runtimeRoot := filepath.Join(t.TempDir(), "runtime")
	info := ttcbundle.ContainerInfo{
		ID: "web", Name: "web", NodeID: "node-a",
		Branches: []ttcbundle.BranchInfo{{ID: "main", NodeID: "node-a", State: "paused", CreatedAt: time.Unix(1, 0).UTC()}},
	}
	containerDir := filepath.Join(root, "containers", "web")
	info.BundleDir = filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(info.BundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(info.BundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), info); err != nil {
		t.Fatal(err)
	}
	// The runtime lists the sandbox of the Sentry whose PID is in "$0.pid".
	runsc := filepath.Join(t.TempDir(), "runsc")
	script := `#!/bin/sh
shift 2
case "$1" in
list)
	printf '[{"id":"web","pid":%s,"status":"running"}]\n' "$(cat "$0.pid")"
	exit 0 ;;
timetravel)
	[ "$3" = branches ] && { echo '[{"ID":"main","State":"paused"}]'; exit 0; } ;;
esac
exit 2
`
	if err := os.WriteFile(runsc, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	// A stand-in Sentry of the container, of shell builtins alone.
	stdin, hold, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Close()
	defer stdin.Close()
	sentry := exec.Command("bash", "-c", "exec -a 'ttc-sentry[web]' bash -c 'while :; do read -t 30 || :; done' -- --root="+runtimeRoot+" web")
	sentry.Stdin = stdin
	if err := sentry.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = sentry.Process.Kill()
		_ = sentry.Wait()
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		processes, err := sentryProcessesForRuntimeRoot(runtimeRoot)
		if err != nil {
			t.Fatal(err)
		}
		if len(processes) == 1 && processes[0].PID == sentry.Process.Pid {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the stand-in Sentry %d was not found: %+v", sentry.Process.Pid, processes)
		}
		time.Sleep(time.Millisecond)
	}
	if err := os.WriteFile(runsc+".pid", []byte(fmt.Sprint(sentry.Process.Pid)), 0600); err != nil {
		t.Fatal(err)
	}
	placements, err := cluster.OpenPlacementStore(filepath.Join(root, "cluster", "placements"))
	if err != nil {
		t.Fatal(err)
	}
	directory, err := cluster.OpenNodeDirectory(filepath.Join(root, "cluster", "nodes"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	node, err := directory.Register(testElasticCapacityRecord("node-a", 0, 1<<60), now, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := placements.Create(cluster.PlacementRecord{
		FamilyID: "web", BranchID: "main", PhysicalContainer: "web", PhysicalBranch: "main",
		OwnerNode: "node-a", OwnerIncarnation: node.Incarnation, State: cluster.PlacementRunning,
	}, now); err != nil {
		t.Fatal(err)
	}
	backend := &runtimeBackend{
		root: runtimeRoot, runsc: runsc, dataRoot: root, localRoot: local, nodeID: "node-a",
		operations: &familyOperations{}, stdin: strings.NewReader(""), stdout: io.Discard, stderr: io.Discard,
		distributedSource: &distributedSourceRuntime{directory: directory, placements: placements, transactions: &listedTransactions{}},
	}
	// Each step records the branch as given, and the placement follows the
	// record once the node executes.
	for _, step := range []struct {
		node   cluster.NodeState
		record string
		want   cluster.PlacementState
	}{
		{cluster.NodeJoining, "paused", cluster.PlacementRunning},
		{cluster.NodeReady, "paused", cluster.PlacementPaused},
		{cluster.NodePressured, "running", cluster.PlacementRunning},
		{cluster.NodeDraining, "paused", cluster.PlacementPaused},
	} {
		if step.node != node.State {
			if node, err = directory.Transition(node.NodeID, node.Incarnation, step.node, now, time.Minute); err != nil {
				t.Fatal(err)
			}
		}
		if err := backend.containerStore().UpdateBranchState("web", "main", step.record); err != nil {
			t.Fatal(err)
		}
		if err := backend.reconcilePlacementCatalog(); err != nil {
			t.Fatalf("reconcilePlacementCatalog while %s: %v", step.node, err)
		}
		record, err := placements.Lookup("web", "main")
		if err != nil {
			t.Fatal(err)
		}
		if record.State != step.want {
			t.Errorf("placement %s while the node is %s, want %s", record.State, step.node, step.want)
		}
	}
}

// A cluster node's daemon killed in a dehydration, before the dehydration
// queued its publication, left its branch dehydrating in its record, as no
// command could take it: the node's reconciliation rolls it back as the
// Sentry has it, rehydrating a capture the Sentry holds. A dehydration whose
// publication is queued is the publication queue's to finish, one on another
// node that node's, and one whose Sentry is still capturing, or whose
// family a long operation works on, a later reconciliation's.
func TestClusterReconciliationRollsBackInterruptedDehydrations(t *testing.T) {
	root, local := t.TempDir(), t.TempDir()
	// The Sentry of "web" has d1 dehydrated until rehydrated, d2 paused,
	// d3 dehydrated, d4 dehydrated, the shell its migration to node b left,
	// and d5 dehydrating until "$0.captured", then dehydrated until
	// rehydrated. "gone" has no runtime.
	runsc := filepath.Join(t.TempDir(), "runsc")
	script := `#!/bin/sh
shift 2
echo "$*" >>"$0.calls"
case "$1" in
list)
	echo '[{"id":"web","pid":1,"status":"running"}]'
	exit 0 ;;
timetravel)
	[ "$2" = web ] || exit 2
	case "$3" in
	branches)
		d1=dehydrated
		[ -e "$0.d1" ] && d1=running
		d5=dehydrating
		[ -e "$0.captured" ] && d5=dehydrated
		[ -e "$0.d5" ] && d5=running
		printf '[{"ID":"main","State":"running"},{"ID":"d1","State":"%s"},{"ID":"d2","State":"paused"},{"ID":"d3","State":"dehydrated"},{"ID":"d4","State":"dehydrated"},{"ID":"d5","State":"%s"}]\n' "$d1" "$d5"
		exit 0 ;;
	rehydrate)
		: >"$0.$4"
		exit 0 ;;
	esac ;;
esac
exit 2
`
	if err := os.WriteFile(runsc, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	branch := func(id, node, publication string) ttcbundle.BranchInfo {
		return ttcbundle.BranchInfo{ID: id, NodeID: node, FilesystemBranch: "b-" + id, State: "dehydrating", PublicationID: publication, CreatedAt: time.Unix(1, 0).UTC()}
	}
	families := map[string][]ttcbundle.BranchInfo{
		"web": {
			{ID: "main", NodeID: "node-a", FilesystemBranch: "main", State: "running", CreatedAt: time.Unix(1, 0).UTC()},
			branch("d1", "node-a", ""), branch("d2", "node-a", ""), branch("d3", "node-a", "publication-3"),
			branch("d4", "node-b", ""), branch("d5", "node-a", ""),
		},
		"gone": {branch("main", "node-a", "")},
	}
	var images []string
	for id, branches := range families {
		containerDir := filepath.Join(root, "containers", id)
		bundleDir := filepath.Join(containerDir, "bundle")
		if err := os.MkdirAll(bundleDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), ttcbundle.ContainerInfo{
			ID: id, Name: id, NodeID: "node-a", BundleDir: bundleDir, State: "running", Branches: branches,
		}); err != nil {
			t.Fatal(err)
		}
	}
	// What d1's dehydration left of its image.
	key := ttcbundle.MemoryBranchKey(families["web"][1])
	for _, name := range []string{key, "." + key + "-interrupted"} {
		path := filepath.Join(local, "containers", "web", "memory", "dehydrated", name)
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
		images = append(images, path)
	}
	var operations familyOperations
	backend := &runtimeBackend{
		root: filepath.Join(t.TempDir(), "runtime"), runsc: runsc, dataRoot: root, localRoot: local, nodeID: "node-a",
		operations: &operations, distributedSource: &distributedSourceRuntime{},
	}
	states := func() map[string]string {
		got := make(map[string]string)
		for id := range families {
			info, err := backend.containerStore().LoadContainer(id)
			if err != nil {
				t.Fatal(err)
			}
			for _, branch := range info.Branches {
				got[id+"@"+branch.ID] = branch.State
			}
		}
		return got
	}
	// A family a long operation works on is left to it.
	operation := &familyOperation{id: "web", name: "web", longOperation: longOperation{branch: "d1", state: "dehydrating", shown: true}}
	if err := operations.begin(operation); err != nil {
		t.Fatal(err)
	}
	if complete, err := backend.reconcileInterruptedClusterDehydrations(); err != nil || complete {
		t.Fatalf("with a long operation: complete=%t err=%v, want incomplete", complete, err)
	}
	if got := states()["web@d1"]; got != "dehydrating" {
		t.Errorf("with a long operation, d1 is %q, want dehydrating", got)
	}
	operations.end(operation)
	if complete, err := backend.reconcileInterruptedClusterDehydrations(); err != nil || complete {
		t.Fatalf("with d5 capturing: complete=%t err=%v, want incomplete", complete, err)
	}
	want := map[string]string{
		"web@main": "running", "web@d1": "running", "web@d2": "paused", "web@d3": "dehydrating",
		"web@d4": "dehydrating", "web@d5": "dehydrating", "gone@main": "dehydrating",
	}
	if got := states(); !maps.Equal(got, want) {
		t.Errorf("states=%v, want %v", got, want)
	}
	for _, path := range images {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("d1's interrupted image %s remains: %v", path, err)
		}
	}
	// The Sentry finishes d5's capture.
	if err := os.WriteFile(runsc+".captured", nil, 0600); err != nil {
		t.Fatal(err)
	}
	if complete, err := backend.reconcileInterruptedClusterDehydrations(); err != nil || !complete {
		t.Fatalf("complete=%t err=%v, want complete", complete, err)
	}
	want["web@d5"] = "running"
	if got := states(); !maps.Equal(got, want) {
		t.Errorf("states=%v, want %v", got, want)
	}
	calls, err := os.ReadFile(runsc + ".calls")
	if err != nil {
		t.Fatal(err)
	}
	var rehydrated []string
	for _, call := range strings.Split(strings.TrimSpace(string(calls)), "\n") {
		if strings.Contains(call, "rehydrate") {
			rehydrated = append(rehydrated, call)
		}
	}
	if want := []string{"timetravel web rehydrate d1", "timetravel web rehydrate d5"}; !slices.Equal(rehydrated, want) {
		t.Errorf("rehydrated %q, want %q", rehydrated, want)
	}
}

// A branch the Sentry paused is the cluster's to run on a node only where
// its placement runs it there, in the node's incarnation, and the authority
// has it running, with nothing to publish.
func TestClusterPlacesRunningHere(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*cluster.AuthorityState)
		want   bool
	}{
		{name: "running here", want: true},
		{name: "unknown node", change: func(s *cluster.AuthorityState) { delete(s.Nodes, "node-a") }},
		{name: "no placement", change: func(s *cluster.AuthorityState) { delete(s.Placements, "fam\x00main") }},
		{name: "placement paused", change: func(s *cluster.AuthorityState) {
			s.Placements["fam\x00main"] = withPlacement(s, func(p *cluster.PlacementRecord) { p.State = cluster.PlacementPaused })
		}},
		{name: "placement on another node", change: func(s *cluster.AuthorityState) {
			s.Placements["fam\x00main"] = withPlacement(s, func(p *cluster.PlacementRecord) { p.OwnerNode = "node-b" })
		}},
		{name: "older incarnation", change: func(s *cluster.AuthorityState) {
			s.Placements["fam\x00main"] = withPlacement(s, func(p *cluster.PlacementRecord) { p.OwnerIncarnation = "inc-0" })
		}},
		{name: "another physical branch", change: func(s *cluster.AuthorityState) {
			s.Placements["fam\x00main"] = withPlacement(s, func(p *cluster.PlacementRecord) { p.PhysicalBranch = "other" })
		}},
		{name: "corrupted", change: func(s *cluster.AuthorityState) {
			s.Branches["fam\x00main"] = cluster.BranchAuthority{Lifecycle: "running", Corrupted: true}
		}},
		{name: "publishing", change: func(s *cluster.AuthorityState) {
			s.Branches["fam\x00main"] = cluster.BranchAuthority{Lifecycle: "running", PublicationID: "publication-1"}
		}},
		{name: "authority pauses it", change: func(s *cluster.AuthorityState) {
			s.Branches["fam\x00main"] = cluster.BranchAuthority{Lifecycle: "paused"}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			state := cluster.NewAuthorityState()
			state.Nodes["node-a"] = cluster.NodeRecord{NodeID: "node-a", Incarnation: "inc-a", State: cluster.NodeReady}
			state.Placements["fam\x00main"] = cluster.PlacementRecord{
				FamilyID: "fam", BranchID: "main", PhysicalContainer: "web", PhysicalBranch: "main",
				OwnerNode: "node-a", OwnerIncarnation: "inc-a", State: cluster.PlacementRunning,
			}
			state.Branches["fam\x00main"] = cluster.BranchAuthority{Lifecycle: "running"}
			if test.change != nil {
				test.change(state)
			}
			if got := clusterPlacesRunningHere(state, "node-a", "web", "main"); got != test.want {
				t.Errorf("clusterPlacesRunningHere=%t, want %t", got, test.want)
			}
		})
	}
}

// withPlacement is state's placement of fam@main, as change changes it.
func withPlacement(state *cluster.AuthorityState, change func(*cluster.PlacementRecord)) cluster.PlacementRecord {
	placement := state.Placements["fam\x00main"]
	change(&placement)
	return placement
}

// A cluster node's daemon killed in a commit, which pauses its branch in the
// Sentry alone, or in a pause before it recorded the branch paused, left the
// branch paused for good while its record and placement ran it: every exec
// of it was refused. The node's reconciliation resumes such a branch, as the
// record runs it: not one the record pauses, places on another node or has
// publish, nor one whose publication is queued, nor one the cluster does not
// run on the node (see TestClusterPlacesRunningHere). A family a long
// operation works on, and a node without execution authority, are left to a
// later reconciliation.
func TestClusterReconciliationResumesBranchesTheSentryPaused(t *testing.T) {
	root, local := t.TempDir(), t.TempDir()
	// The Sentry of "web" runs r1 and has every other branch paused until
	// resumed.
	runsc := filepath.Join(t.TempDir(), "runsc")
	script := `#!/bin/sh
shift 2
echo "$*" >>"$0.calls"
case "$1" in
list)
	echo '[{"id":"web","pid":1,"status":"running"}]'
	exit 0 ;;
timetravel)
	[ "$2" = web ] || exit 2
	case "$3" in
	branches)
		sep='['
		for b in main p1 o1 d1 q1 s1 r1; do
			state=paused
			if [ "$b" = r1 ] || [ -e "$0.$b" ]; then
				state=running
			fi
			printf '%s{"ID":"%s","State":"%s"}' "$sep" "$b" "$state"
			sep=','
		done
		echo ']'
		exit 0 ;;
	resume)
		: >"$0.$4"
		exit 0 ;;
	esac ;;
esac
exit 2
`
	if err := os.WriteFile(runsc, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	branch := func(id, node, state string) ttcbundle.BranchInfo {
		return ttcbundle.BranchInfo{ID: id, NodeID: node, FilesystemBranch: "b-" + id, State: state, CreatedAt: time.Unix(1, 0).UTC()}
	}
	published := branch("d1", "node-a", "running")
	published.PublicationID = "publication-d1"
	info := ttcbundle.ContainerInfo{
		ID: "web", Name: "web", NodeID: "node-a", State: "running",
		Branches: []ttcbundle.BranchInfo{
			branch("main", "node-a", "running"), branch("p1", "node-a", "paused"), branch("o1", "node-b", "running"),
			published, branch("q1", "node-a", "running"), branch("s1", "node-a", "running"), branch("r1", "node-a", "running"),
		},
	}
	containerDir := filepath.Join(root, "containers", "web")
	info.BundleDir = filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(info.BundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(info.BundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), info); err != nil {
		t.Fatal(err)
	}
	placements, err := cluster.OpenPlacementStore(filepath.Join(root, "cluster", "placements"))
	if err != nil {
		t.Fatal(err)
	}
	directory, err := cluster.OpenNodeDirectory(filepath.Join(root, "cluster", "nodes"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	node, err := directory.Register(testElasticCapacityRecord("node-a", 0, 1<<60), now, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	// Every branch is placed running on node a, but s1 paused.
	for _, id := range []string{"main", "p1", "o1", "d1", "q1", "s1", "r1"} {
		state := cluster.PlacementRunning
		if id == "s1" {
			state = cluster.PlacementPaused
		}
		if _, err := placements.Create(cluster.PlacementRecord{
			FamilyID: "web", BranchID: id, PhysicalContainer: "web", PhysicalBranch: id,
			OwnerNode: "node-a", OwnerIncarnation: node.Incarnation, State: state,
		}, now); err != nil {
			t.Fatal(err)
		}
	}
	queue, err := ttcstorage.Open(filepath.Join(local, "queue"), heldPublisher{})
	if err != nil {
		t.Fatal(err)
	}
	defer queue.Close()
	if err := queue.Enqueue(ttcstorage.Intent{Container: "web", Branch: "q1", PublicationID: "publication-q1", Kind: "stop", FilesystemBranch: "ttc-publish-q1"}); err != nil {
		t.Fatal(err)
	}
	var operations familyOperations
	backend := &runtimeBackend{
		root: filepath.Join(t.TempDir(), "runtime"), runsc: runsc, dataRoot: root, localRoot: local, nodeID: "node-a",
		operations: &operations, publicationQueue: queue, stdin: strings.NewReader(""), stdout: io.Discard, stderr: io.Discard,
		distributedSource: &distributedSourceRuntime{directory: directory, placements: placements, transactions: &listedTransactions{}},
	}
	resumed := func() []string {
		calls, err := os.ReadFile(runsc + ".calls")
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		var got []string
		for _, call := range strings.Split(strings.TrimSpace(string(calls)), "\n") {
			if strings.Contains(call, " resume ") {
				got = append(got, call)
			}
		}
		return got
	}
	// A joining node has no execution authority.
	if complete, err := backend.reconcileClusterPausedBranches(); err != nil || complete {
		t.Fatalf("while joining: complete=%t err=%v, want incomplete", complete, err)
	}
	if got := resumed(); len(got) != 0 {
		t.Fatalf("while joining, resumed %q", got)
	}
	if _, err = directory.Transition(node.NodeID, node.Incarnation, cluster.NodeReady, now, time.Minute); err != nil {
		t.Fatal(err)
	}
	// A family a long operation works on is left to it.
	operation := &familyOperation{id: "web", name: "web", longOperation: longOperation{branch: "main", state: "committing"}}
	if err := operations.begin(operation); err != nil {
		t.Fatal(err)
	}
	if complete, err := backend.reconcileClusterPausedBranches(); err != nil || complete {
		t.Fatalf("with a long operation: complete=%t err=%v, want incomplete", complete, err)
	}
	if got := resumed(); len(got) != 0 {
		t.Fatalf("with a long operation, resumed %q", got)
	}
	operations.end(operation)
	// A branch a command is making is the command's.
	made := operations.beginMaking("web", "main")
	if complete, err := backend.reconcileClusterPausedBranches(); err != nil || !complete {
		t.Fatalf("with main being made: complete=%t err=%v, want complete", complete, err)
	}
	if got := resumed(); len(got) != 0 {
		t.Fatalf("with main being made, resumed %q", got)
	}
	made()
	for range 2 {
		if complete, err := backend.reconcileClusterPausedBranches(); err != nil || !complete {
			t.Fatalf("complete=%t err=%v, want complete", complete, err)
		}
		if got, want := resumed(), []string{"timetravel web resume main"}; !slices.Equal(got, want) {
			t.Errorf("resumed %q, want %q", got, want)
		}
	}
}

// A reconciliation of the families a command names repairs only theirs: the
// stale placement of another family stays until a reconciliation of every
// family.
func TestPlacementReconciliationOfOneFamily(t *testing.T) {
	root := t.TempDir()
	runsc := filepath.Join(t.TempDir(), "runsc")
	if err := os.WriteFile(runsc, []byte("#!/bin/sh\n[ \"$3\" = list ] && { echo '[]'; exit 0; }\nexit 2\n"), 0755); err != nil {
		t.Fatal(err)
	}
	placements, err := cluster.OpenPlacementStore(filepath.Join(root, "cluster", "placements"))
	if err != nil {
		t.Fatal(err)
	}
	directory, err := cluster.OpenNodeDirectory(filepath.Join(root, "cluster", "nodes"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	node, err := directory.Register(testElasticCapacityRecord("node-a", 0, 1<<60), now, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if node, err = directory.Transition(node.NodeID, node.Incarnation, cluster.NodeReady, now, time.Minute); err != nil {
		t.Fatal(err)
	}
	// Running placements with neither a runtime nor a record on their node
	// are stale.
	for _, family := range []string{"web", "db"} {
		if _, err := placements.Create(cluster.PlacementRecord{
			FamilyID: family, BranchID: "main", PhysicalContainer: family, PhysicalBranch: "main",
			OwnerNode: "node-a", OwnerIncarnation: node.Incarnation, State: cluster.PlacementRunning,
		}, now); err != nil {
			t.Fatal(err)
		}
	}
	backend := &runtimeBackend{
		root: filepath.Join(root, "runsc-root"), runsc: runsc, dataRoot: root, localRoot: t.TempDir(), nodeID: "node-a",
		operations: &familyOperations{}, stdin: strings.NewReader(""), stdout: io.Discard, stderr: io.Discard,
		distributedSource: &distributedSourceRuntime{directory: directory, placements: placements},
	}
	reconcile := func(families ...string) {
		t.Helper()
		// Retiring a removed placement's transactions needs the authority,
		// which this catalog has not; the removal itself comes first.
		if err := backend.reconcilePlacementCatalogOf(families...); err != nil && !strings.Contains(err.Error(), "retiring transactions for removed placement") {
			t.Fatalf("reconcilePlacementCatalogOf(%q): %v", families, err)
		}
	}
	reconcile("web")
	if _, err := placements.Lookup("web", "main"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the stale placement of the family reconciled remains: %v", err)
	}
	if _, err := placements.Lookup("db", "main"); err != nil {
		t.Fatalf("the placement of a family not reconciled was removed: %v", err)
	}
	reconcile()
	if _, err := placements.Lookup("db", "main"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the stale placement of another family remains after reconciling every family: %v", err)
	}
}

// A remote fork into a node that holds its family already imports its
// branch into the family's record there: the target's publication names the
// branch in the record, paused, and the authority's publication of the fork
// then places it. A reconciliation of the family in between, as a command on
// another of its branches on the node ran, placed the branch first as one of
// the record's own, and every publication of the fork failed, "file exists",
// until the fork gave up two minutes on, its branch left on the node. The
// reconciliation leaves a fork's branch to the fork's publication until the
// fork has published it, and places the family's other branches as before.
func TestPlacementReconciliationLeavesAForkToItsPublication(t *testing.T) {
	shared := cluster.NewSharedCluster(t.TempDir())
	heartbeat, err := cluster.StartHeartbeat(shared, cluster.MemberRecord{NodeID: "node-a", Incarnation: "boot-node-a", Role: cluster.RoleCompute})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(heartbeat.Stop)
	self := cluster.AuthorityRecord{NodeID: "node-a", Incarnation: "boot-node-a", Role: cluster.RoleCompute, ControlURL: "http://node-a:7443", Epoch: 1}
	if won, err := shared.ClaimEpoch(self); err != nil || !won {
		t.Fatalf("claiming epoch 1: %t, %v", won, err)
	}
	if err := shared.WriteAuthority(self); err != nil {
		t.Fatal(err)
	}
	if err := shared.PrepareEpoch(0, 1); err != nil {
		t.Fatal(err)
	}
	holder := cluster.AuthorityHolder{Cluster: shared, Heartbeat: heartbeat, Record: self}
	authorityNode := cluster.NewAuthorityNode("node-a", 0, shared.ReadAuthority)
	if err := authorityNode.Hold(cluster.AuthorityOptions{NodeID: "node-a", Dir: shared.EpochDir(1), Epoch: 1, Held: holder.Held}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = authorityNode.Close() })
	authority, err := cluster.NewAuthorityCatalog(authorityNode)
	if err != nil {
		t.Fatal(err)
	}
	incarnations := make(map[string]string)
	for _, id := range []string{"node-a", "node-b"} {
		record, err := authority.Register(testElasticCapacityRecord(id, 0, 1<<60), time.Now(), time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if record, err = authority.Transition(record.NodeID, record.Incarnation, cluster.NodeReady, time.Now(), time.Minute); err != nil {
			t.Fatal(err)
		}
		incarnations[id] = record.Incarnation
	}

	// web@main runs on node-b, and a remote fork of it into the family on
	// node-a has restored its branch there, paused.
	placements := authority.Placements()
	if _, err := placements.Create(cluster.PlacementRecord{
		FamilyID: "web", BranchID: "main", PhysicalContainer: "web", PhysicalBranch: "main", FamilyName: "web",
		OwnerNode: "node-b", OwnerIncarnation: incarnations["node-b"], State: cluster.PlacementRunning,
	}, time.Now()); err != nil {
		t.Fatal(err)
	}
	const fork = "fork-0123456789abcdef0123456789abcdef"
	digest := "sha256:" + strings.Repeat("1", 64)
	now := time.Now()
	transactions := authority.Transactions()
	if err := transactions.Create(&cluster.Transaction{
		Identity: cluster.ForkIdentity{
			TransactionID: fork, SourceNodeID: "node-b", TargetNodeID: "node-a",
			SourceContainer: "web", SourceBranch: "main", TargetContainer: "web", TargetBranch: fork, TargetVisibleBranch: "copy",
			ImageDigest: digest, RootfsDigest: digest, RepositoryID: "repository",
		},
		State: cluster.TransactionPreparing, Revision: 1, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	tx, err := transactions.Advance(fork, 1, cluster.TransactionTargetReserved, "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if tx, err = transactions.BindSession(fork, tx.Revision, "sha256:"+strings.Repeat("a", 64), time.Now()); err != nil {
		t.Fatal(err)
	}
	for _, next := range []cluster.TransactionState{cluster.TransactionTargetRestoring, cluster.TransactionTargetPaused} {
		if tx, err = transactions.Advance(fork, tx.Revision, next, "", time.Now()); err != nil {
			t.Fatal(err)
		}
	}

	// The family's record on node-a names main on node-b, a branch of its
	// own, which runs, and the fork's, which the fork's target has published
	// in it.
	root, local := t.TempDir(), t.TempDir()
	runtimeRoot := filepath.Join(t.TempDir(), "runtime")
	containerDir := filepath.Join(root, "containers", "web")
	info := ttcbundle.ContainerInfo{
		ID: "web", Name: "web", NodeID: "node-a", BundleDir: filepath.Join(containerDir, "bundle"),
		Branches: []ttcbundle.BranchInfo{
			{ID: "main", NodeID: "node-b", State: "running", CreatedAt: time.Unix(1, 0).UTC()},
			{ID: "local", NodeID: "node-a", State: "running", CreatedAt: time.Unix(2, 0).UTC()},
			{ID: "copy", ParentID: "main", NodeID: "node-a", State: "paused", StorageState: "local", SourceNode: "node-b", CreatedAt: time.Unix(3, 0).UTC(), DistributedForkTransactionID: fork},
		},
	}
	if err := os.MkdirAll(info.BundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(info.BundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), info); err != nil {
		t.Fatal(err)
	}
	// The family's Sentry runs on node-a: the runtime lists its sandbox, of
	// a stand-in Sentry whose PID is in "$0.pid".
	runsc := filepath.Join(t.TempDir(), "runsc")
	script := `#!/bin/sh
shift 2
case "$1" in
list)
	printf '[{"id":"web","pid":%s,"status":"running"}]\n' "$(cat "$0.pid")"
	exit 0 ;;
esac
exit 2
`
	if err := os.WriteFile(runsc, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	stdin, hold, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Close()
	defer stdin.Close()
	sentry := exec.Command("bash", "-c", "exec -a 'ttc-sentry[web]' bash -c 'while :; do read -t 30 || :; done' -- --root="+runtimeRoot+" web")
	sentry.Stdin = stdin
	if err := sentry.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = sentry.Process.Kill()
		_ = sentry.Wait()
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		processes, err := sentryProcessesForRuntimeRoot(runtimeRoot)
		if err != nil {
			t.Fatal(err)
		}
		if len(processes) == 1 && processes[0].PID == sentry.Process.Pid && processes[0].ContainerID == "web" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the stand-in Sentry %d was not found: %+v", sentry.Process.Pid, processes)
		}
		time.Sleep(time.Millisecond)
	}
	if err := os.WriteFile(runsc+".pid", []byte(fmt.Sprint(sentry.Process.Pid)), 0600); err != nil {
		t.Fatal(err)
	}

	var stderr strings.Builder
	backend := &runtimeBackend{
		root: runtimeRoot, runsc: runsc, dataRoot: root, localRoot: local, nodeID: "node-a",
		operations: &familyOperations{}, stdin: strings.NewReader(""), stdout: io.Discard, stderr: &stderr,
		distributedSource: &distributedSourceRuntime{
			directory: authority, placements: placements, transactions: transactions, authority: authority,
			incarnation: incarnations["node-a"],
		},
	}
	if err := backend.reconcilePlacementCatalogOf("web"); err != nil {
		t.Fatalf("reconcilePlacementCatalogOf: %v", err)
	}
	if record, err := placements.Lookup("web", "local"); err != nil || record.OwnerNode != "node-a" || record.State != cluster.PlacementRunning {
		t.Fatalf("the family's own branch was not placed: %+v, %v", record, err)
	}
	if record, err := placements.Lookup("web", "copy"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the reconciliation placed the branch of a fork under way: %+v, %v", record, err)
	}

	// The fork publishes its branch, which the authority places.
	publisher, ok := transactions.(cluster.AtomicTargetPublisher)
	if !ok {
		t.Fatal("the authority's transactions publish no fork's target")
	}
	published, err := publisher.PublishTarget(fork, tx.Revision, true, "web", "copy", "web", "copy", incarnations["node-a"])
	if err != nil {
		t.Fatalf("publishing the fork: %v", err)
	}
	if published.State != cluster.TransactionPublished {
		t.Fatalf("the fork is %s after its publication", published.State)
	}
	if err := backend.reconcilePlacementCatalogOf("web"); err != nil {
		t.Fatalf("reconcilePlacementCatalogOf after the publication: %v", err)
	}
	record, err := placements.Lookup("web", "copy")
	if err != nil || record.OwnerNode != "node-a" || record.State != cluster.PlacementPaused || record.ParentBranch != "main" {
		t.Fatalf("the fork's placement is %+v, %v", record, err)
	}
	if stderr.Len() != 0 {
		t.Errorf("the reconciliation warned: %s", stderr.String())
	}
}

// A node that serves stops a branch whose runtime is gone, its Sentry killed,
// as its stop and its drains stop one: the branch ends as a killed container
// ends, and can start again. The node's reconciliation marked it corrupted
// when it met the branch first, and the branch could only be removed: the
// cluster stage c30 killed a branch's Sentry and stopped its node with
// --stop-all, and the branch's start failed, "branch ... is corrupted; only rm
// is permitted", once in 10 runs. A node that joins again after a crash
// fences such a branch, as before.
func TestPlacementReconciliationStopsABranchOfALostRuntime(t *testing.T) {
	backend, stopped := lostRuntimeNode(t, "web", lostRuntimeRecord("web", "running"))
	if err := backend.reconcilePlacementCatalogOf("web"); err != nil {
		t.Fatalf("reconcilePlacementCatalogOf: %v", err)
	}
	if want := []string{"web@main"}; !slices.Equal(*stopped, want) {
		t.Errorf("the serving node stopped %q, want %q", *stopped, want)
	}
	placements := backend.distributedSource.placements
	if record, err := placements.Lookup("web", "main"); err != nil || record.State != cluster.PlacementRunning {
		t.Errorf("the placement of the branch the serving node stops is %+v, %v", record, err)
	}

	// The node's daemon restarts, and the node joins again.
	*stopped = nil
	if _, err := backend.distributedSource.authority.Register(testElasticCapacityRecord("node-a", 0, 1<<60), time.Now(), time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := backend.reconcilePlacementCatalogOf("web"); err != nil {
		t.Fatalf("reconcilePlacementCatalogOf while joining: %v", err)
	}
	if len(*stopped) != 0 {
		t.Errorf("the joining node stopped %q", *stopped)
	}
	if record, err := placements.Lookup("web", "main"); err != nil || record.State != cluster.PlacementCorrupted {
		t.Errorf("the placement of the branch the joining node fences is %+v, %v", record, err)
	}
}

// A cluster node stops a branch whose Sentry was killed as soon as the
// console of the branch's init ends with no exit of the init to record. ps
// and inspect showed the branch running until a command on its family found
// the runtime gone, and a start of the branch did nothing but find it so. A
// runtime of a remote fork or of a migration names the branch's logical
// family, whose placements the node reconciles; a branch whose record the
// command that ended its runtime changed, as a dehydration does, is left to
// that command.
func TestEndedInitConsoleStopsTheBranchOfALostRuntime(t *testing.T) {
	for _, test := range []struct {
		name string
		// runtime is the container of the branch's runtime, and state the
		// branch's state in its record.
		runtime, state string
		want           []string
	}{
		{name: "family runtime", runtime: "web", state: "running", want: []string{"web@main"}},
		{name: "remote fork runtime", runtime: "fork-0123", state: "running", want: []string{"web@main"}},
		{name: "dehydrated branch", runtime: "web", state: "dehydrated"},
	} {
		t.Run(test.name, func(t *testing.T) {
			backend, stopped := lostRuntimeNode(t, test.runtime, lostRuntimeRecord(test.runtime, test.state))
			var warnings bytes.Buffer
			s := &daemonServer{
				root: backend.root, runsc: backend.runsc, dataRoot: backend.dataRoot, localRoot: backend.localRoot,
				clusterCapabilities: &cluster.Capabilities{NodeID: "node-a"}, distributedSource: backend.distributedSource,
				stderr: &warnings,
			}
			s.observeInitConsoleExit(selector{container: test.runtime, branch: "main"})
			if !slices.Equal(*stopped, test.want) {
				t.Errorf("the node stopped %q, want %q; warnings: %s", *stopped, test.want, warnings.String())
			}
		})
	}
}

// lostRuntimeRecord is the record of runtime, a runtime of family web on node
// node-a, whose branch main is in state.
func lostRuntimeRecord(runtime, state string) ttcbundle.ContainerInfo {
	info := ttcbundle.ContainerInfo{
		ID: runtime, Name: runtime, NodeID: "node-a",
		Branches: []ttcbundle.BranchInfo{{ID: "main", NodeID: "node-a", State: state, CreatedAt: time.Unix(1, 0).UTC()}},
	}
	if runtime != "web" {
		info.DistributedFamilyID = "web"
	}
	return info
}

// testNodeAuthority returns the placement authority of a cluster that node-a
// holds, in which each of nodes is registered and ready, with their records.
func testNodeAuthority(t *testing.T, nodes ...string) (*cluster.AuthorityCatalog, map[string]*cluster.NodeRecord) {
	t.Helper()
	shared := cluster.NewSharedCluster(t.TempDir())
	heartbeat, err := cluster.StartHeartbeat(shared, cluster.MemberRecord{NodeID: "node-a", Incarnation: "boot-node-a", Role: cluster.RoleCompute})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(heartbeat.Stop)
	self := cluster.AuthorityRecord{NodeID: "node-a", Incarnation: "boot-node-a", Role: cluster.RoleCompute, ControlURL: "http://node-a:7443", Epoch: 1}
	if won, err := shared.ClaimEpoch(self); err != nil || !won {
		t.Fatalf("claiming epoch 1: %t, %v", won, err)
	}
	if err := shared.WriteAuthority(self); err != nil {
		t.Fatal(err)
	}
	if err := shared.PrepareEpoch(0, 1); err != nil {
		t.Fatal(err)
	}
	holder := cluster.AuthorityHolder{Cluster: shared, Heartbeat: heartbeat, Record: self}
	authorityNode := cluster.NewAuthorityNode("node-a", 0, shared.ReadAuthority)
	if err := authorityNode.Hold(cluster.AuthorityOptions{NodeID: "node-a", Dir: shared.EpochDir(1), Epoch: 1, Held: holder.Held}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = authorityNode.Close() })
	authority, err := cluster.NewAuthorityCatalog(authorityNode)
	if err != nil {
		t.Fatal(err)
	}
	records := make(map[string]*cluster.NodeRecord)
	for _, id := range nodes {
		node, err := authority.Register(testElasticCapacityRecord(id, 0, 1<<60), time.Now(), time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if records[id], err = authority.Transition(node.NodeID, node.Incarnation, cluster.NodeReady, time.Now(), time.Minute); err != nil {
			t.Fatal(err)
		}
	}
	return authority, records
}

// lostRuntimeNode returns the backend of a cluster node, node-a, ready, on
// which web@main runs in runtime by its placement, and whose runtime records
// info, while runsc lists no sandbox: web's Sentry is gone. It returns too the
// branches the node stops as those of runtimes it lost, which it does not
// stop.
func lostRuntimeNode(t *testing.T, runtime string, info ttcbundle.ContainerInfo) (*runtimeBackend, *[]string) {
	t.Helper()
	authority, nodes := testNodeAuthority(t, "node-a")
	node := nodes["node-a"]
	placements := authority.Placements()
	if _, err := placements.Create(cluster.PlacementRecord{
		FamilyID: "web", BranchID: "main", PhysicalContainer: runtime, PhysicalBranch: "main", FamilyName: "web",
		OwnerNode: "node-a", OwnerIncarnation: node.Incarnation, State: cluster.PlacementRunning,
	}, time.Now()); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	writeRuntimeRecord(t, root, info)
	// The daemon of a macOS node gives runsc the flags of its isolation before
	// the command.
	runsc := filepath.Join(t.TempDir(), "runsc")
	if err := os.WriteFile(runsc, []byte("#!/bin/sh\nfor arg; do [ \"$arg\" = list ] && { echo '[]'; exit 0; }; done\nexit 2\n"), 0755); err != nil {
		t.Fatal(err)
	}
	stopped := new([]string)
	previous := stopBranchesOfLostRuntimes
	stopBranchesOfLostRuntimes = func(_ *runtimeBackend, targets []string) error {
		*stopped = append(*stopped, targets...)
		return nil
	}
	t.Cleanup(func() { stopBranchesOfLostRuntimes = previous })
	backend := &runtimeBackend{
		root: filepath.Join(t.TempDir(), "runtime"), runsc: runsc, dataRoot: root, localRoot: t.TempDir(), nodeID: "node-a",
		operations: &familyOperations{}, stdin: strings.NewReader(""), stdout: io.Discard, stderr: io.Discard,
		distributedSource: &distributedSourceRuntime{
			directory: authority, placements: placements, transactions: authority.Transactions(), authority: authority,
			incarnation: node.Incarnation,
		},
	}
	return backend, stopped
}

// writeRuntimeRecord writes info, a runtime's record, in the data root root.
func writeRuntimeRecord(t *testing.T, root string, info ttcbundle.ContainerInfo) {
	t.Helper()
	containerDir := filepath.Join(root, "containers", info.ID)
	info.BundleDir = filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(info.BundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(info.BundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), info); err != nil {
		t.Fatal(err)
	}
}

// A cluster node's reconciliation of its runtimes reconciles the branches the
// authority places on it, in the runtimes that run them, by the names they
// have there: a remote fork's in the fork's runtime. It leaves another node's
// branches, which its runsc has no runtime for, to that node. Asked of every
// branch of the cluster by its family's name, its runsc failed, and a node
// that started while other nodes ran branches reconciled its runtimes again
// before each command. A branch it is still making is not yet live, and one
// fenced as corrupted, or whose runtime a stop released for its publication,
// is no longer. A runtime of its own that its runsc no longer has, or whose
// record it cannot read, leaves the reconciliation to be made again.
func TestClusterNodeReconcilesTheBranchesItsRuntimesRun(t *testing.T) {
	both := []string{"timetravel fork-0123 quarantine rf", "timetravel web unquarantine main"}
	for _, test := range []struct {
		name       string
		runtimes   string
		unrecorded string
		want       bool
		wantCalls  []string
	}{
		{name: "its runtimes run", runtimes: "web fork-0123 db bad pub", want: true, wantCalls: both},
		{name: "a runtime of its lost", runtimes: "web db bad pub", want: false, wantCalls: both},
		{name: "a runtime of its unrecorded", runtimes: "web fork-0123 db bad pub", unrecorded: "fork-0123", want: false, wantCalls: both[1:]},
	} {
		t.Run(test.name, func(t *testing.T) {
			authority, nodes := testNodeAuthority(t, "node-a", "node-b")
			placements := authority.Placements()
			for _, placement := range []cluster.PlacementRecord{
				{FamilyID: "web", BranchID: "main", PhysicalContainer: "web", PhysicalBranch: "main", FamilyName: "web", OwnerNode: "node-a", State: cluster.PlacementRunning},
				{FamilyID: "web", BranchID: "rf", PhysicalContainer: "fork-0123", PhysicalBranch: "rf", FamilyName: "web", OwnerNode: "node-a", State: cluster.PlacementPaused},
				{FamilyID: "api", BranchID: "main", PhysicalContainer: "api", PhysicalBranch: "main", FamilyName: "api", OwnerNode: "node-b", State: cluster.PlacementRunning},
				{FamilyID: "db", BranchID: "main", PhysicalContainer: "db", PhysicalBranch: "main", FamilyName: "db", OwnerNode: "node-a", State: cluster.PlacementMaterializing},
				{FamilyID: "bad", BranchID: "main", PhysicalContainer: "bad", PhysicalBranch: "main", FamilyName: "bad", OwnerNode: "node-a", State: cluster.PlacementRunning},
				{FamilyID: "pub", BranchID: "main", PhysicalContainer: "pub", PhysicalBranch: "main", FamilyName: "pub", OwnerNode: "node-a", State: cluster.PlacementRunning},
			} {
				placement.OwnerIncarnation = nodes[placement.OwnerNode].Incarnation
				if _, err := placements.Create(placement, time.Now()); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := authority.MarkBranchCorrupted("bad", "main", "fenced by the test"); err != nil {
				t.Fatal(err)
			}
			if _, err := authority.EnsurePublicationPreparing("pub", "main", "publication-1", "exited"); err != nil {
				t.Fatal(err)
			}
			root := t.TempDir()
			for _, info := range []ttcbundle.ContainerInfo{
				{ID: "web", Name: "web", NodeID: "node-a", Branches: []ttcbundle.BranchInfo{{ID: "main", NodeID: "node-a", State: "running", CreatedAt: time.Unix(1, 0).UTC()}}},
				{ID: "fork-0123", Name: "fork-0123", NodeID: "node-a", DistributedFamilyID: "web", Branches: []ttcbundle.BranchInfo{{ID: "rf", NodeID: "node-a", State: "paused", Quarantined: true, CreatedAt: time.Unix(1, 0).UTC()}}},
				{ID: "api", Name: "api", NodeID: "node-b", Branches: []ttcbundle.BranchInfo{{ID: "main", NodeID: "node-b", State: "running", CreatedAt: time.Unix(1, 0).UTC()}}},
				{ID: "db", Name: "db", NodeID: "node-a", Branches: []ttcbundle.BranchInfo{{ID: "main", NodeID: "node-a", State: "materializing", CreatedAt: time.Unix(1, 0).UTC()}}},
				{ID: "bad", Name: "bad", NodeID: "node-a", Branches: []ttcbundle.BranchInfo{{ID: "main", NodeID: "node-a", State: "running", CreatedAt: time.Unix(1, 0).UTC()}}},
				{ID: "pub", Name: "pub", NodeID: "node-a", Branches: []ttcbundle.BranchInfo{{ID: "main", NodeID: "node-a", State: "running", CreatedAt: time.Unix(1, 0).UTC()}}},
			} {
				if info.ID != test.unrecorded {
					writeRuntimeRecord(t, root, info)
				}
			}
			// runsc has the runtimes of test.runtimes, and nothing else.
			runsc := filepath.Join(t.TempDir(), "runsc")
			script := fmt.Sprintf(`#!/bin/sh
echo "$3 $4 $5 $6" >> "$0.log"
case "$3:$5" in
timetravel:quarantine|timetravel:unquarantine)
	case " %s " in *" $4 "*) exit 0 ;; esac
	echo "loading container: file does not exist" >&2
	exit 1
	;;
list:*)
	echo '[]'
	exit 0
	;;
esac
exit 2
`, test.runtimes)
			if err := os.WriteFile(runsc, []byte(script), 0755); err != nil {
				t.Fatal(err)
			}
			backend := &runtimeBackend{
				root: filepath.Join(t.TempDir(), "runtime"), runsc: runsc, dataRoot: root, localRoot: t.TempDir(), nodeID: "node-a",
				operations: &familyOperations{}, stdin: strings.NewReader(""), stdout: io.Discard, stderr: io.Discard,
				distributedSource: &distributedSourceRuntime{
					directory: authority, placements: placements, transactions: authority.Transactions(), authority: authority,
					incarnation: nodes["node-a"].Incarnation,
				},
			}
			// The families as the node lists them: the cluster's.
			families := []Family{
				{ID: "web", Name: "web", Branches: []Branch{{ID: "main", NodeID: "node-a", State: "running"}, {ID: "rf", NodeID: "node-a", State: "paused"}}},
				{ID: "api", Name: "api", Branches: []Branch{{ID: "main", NodeID: "node-b", State: "running"}}},
				{ID: "db", Name: "db", Branches: []Branch{{ID: "main", NodeID: "node-a", State: "materializing"}}},
			}
			s := &daemonServer{}
			if got := s.reconcileLiveBranches(backend, families); got != test.want {
				t.Errorf("the node reconciled its runtimes: %t, want %t", got, test.want)
			}
			data, err := os.ReadFile(runsc + ".log")
			if err != nil {
				t.Fatal(err)
			}
			var quarantines []string
			for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
				if fields := strings.Fields(line); len(fields) == 4 && fields[0] == "timetravel" && strings.HasSuffix(fields[2], "quarantine") {
					quarantines = append(quarantines, line)
				}
			}
			slices.Sort(quarantines)
			if !slices.Equal(quarantines, test.wantCalls) {
				t.Errorf("the node put the quarantine of %q, want %q", quarantines, test.wantCalls)
			}
		})
	}
}

// The cleanup of runtime branches a node does not own leaves alone one that a
// command there is making: a fork's new branch runs before its record names
// it, as a checkpoint's hidden branch does all its life.
func TestNonOwnedBranchCleanupLeavesABranchBeingMade(t *testing.T) {
	root := t.TempDir()
	containerDir := filepath.Join(root, "containers", "web")
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	info := ttcbundle.ContainerInfo{
		ID: "web", Name: "web", NodeID: "node-a", BundleDir: bundleDir,
		Branches: []ttcbundle.BranchInfo{{ID: "main", NodeID: "node-a", State: "running", CreatedAt: time.Unix(1, 0).UTC()}},
	}
	if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), info); err != nil {
		t.Fatal(err)
	}
	// The runtime runs main and a new b1, and logs what it is asked to do.
	calls := filepath.Join(t.TempDir(), "calls")
	runsc := filepath.Join(t.TempDir(), "runsc")
	script := "#!/bin/sh\necho \"$@\" >> " + calls + "\n" +
		"[ \"$3\" = list ] && { echo '[{\"id\":\"web\",\"status\":\"running\"}]'; exit 0; }\n" +
		"[ \"$5\" = branches ] && { echo '[{\"ID\":\"main\",\"State\":\"running\"},{\"ID\":\"b1\",\"State\":\"running\"}]'; exit 0; }\n" +
		"[ \"$5\" = destroy ] && exit 0\nexit 2\n"
	if err := os.WriteFile(runsc, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	destroyed := func() bool {
		data, err := os.ReadFile(calls)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Contains(string(data), "timetravel web destroy b1")
	}
	var operations familyOperations
	made := operations.beginMaking("web", "b1")
	backend := &runtimeBackend{
		root: filepath.Join(root, "runsc-root"), runsc: runsc, dataRoot: root, localRoot: t.TempDir(), nodeID: "node-a",
		operations: &operations, stdin: strings.NewReader(""), stdout: io.Discard, stderr: io.Discard,
	}
	if err := backend.cleanupNonOwnedRuntimeBranches(); err != nil {
		t.Fatalf("cleanupNonOwnedRuntimeBranches: %v", err)
	}
	if destroyed() {
		t.Fatal("the cleanup destroyed a branch a fork was making")
	}
	made()
	made()
	if operations.beingMade("web", "b1") {
		t.Fatal("b1 is still being made after its fork finished")
	}
	if err := backend.cleanupNonOwnedRuntimeBranches(); err != nil {
		t.Fatalf("cleanupNonOwnedRuntimeBranches: %v", err)
	}
	if !destroyed() {
		t.Fatal("the cleanup left a branch no record gives this node and no command makes")
	}
}

// A rename renames the Sentry's branch before the record's. A cluster node's
// daemon killed in between left the Sentry's branch under its new name, which
// no record named, and the cleanup of runtime branches the node does not own
// destroyed it, though ps listed it running under its recorded name. The
// cleanup gives such a branch its recorded name back: this node's recorded
// branch of the same filesystem branch, which the Sentry holds under no name
// of its own. It destroys the others as before: an unrecorded branch of a
// filesystem branch no record names, or one the Sentry holds already, or
// gives back to another, or another node's, or none.
func TestNonOwnedBranchCleanupRestoresARenamedBranch(t *testing.T) {
	root := t.TempDir()
	containerDir := filepath.Join(root, "containers", "web")
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	branch := func(id, node, filesystem string) ttcbundle.BranchInfo {
		return ttcbundle.BranchInfo{ID: id, NodeID: node, FilesystemBranch: filesystem, State: "running", CreatedAt: time.Unix(1, 0).UTC()}
	}
	info := ttcbundle.ContainerInfo{
		ID: "web", Name: "web", NodeID: "node-a", BundleDir: bundleDir,
		Branches: []ttcbundle.BranchInfo{
			branch("main", "node-a", "main"), branch("n1", "node-a", "b-n1"), branch("r1", "node-a", "b-r1"),
			branch("o1", "node-b", "b-o1"), branch("q1", "node-b", "b-q1"),
		},
	}
	if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), info); err != nil {
		t.Fatal(err)
	}
	// The Sentry runs main, n1 renamed m1, an unrecorded m1b of n1's
	// filesystem branch too, r1 and an unrecorded r2 of r1's filesystem
	// branch, an unrecorded x, an unrecorded e1 without a filesystem
	// branch, o1, and q1 renamed q2; it logs what it is asked.
	calls := filepath.Join(t.TempDir(), "calls")
	runsc := filepath.Join(t.TempDir(), "runsc")
	var listed []string
	for _, b := range [][2]string{{"main", "main"}, {"m1", "b-n1"}, {"m1b", "b-n1"}, {"r1", "b-r1"}, {"r2", "b-r1"}, {"x", "b-x"}, {"e1", ""}, {"o1", "b-o1"}, {"q2", "b-q1"}} {
		listed = append(listed, fmt.Sprintf(`{"ID":"%s","State":"running","FilesystemBranch":"%s"}`, b[0], b[1]))
	}
	script := "#!/bin/sh\necho \"$@\" >> " + calls + "\n" +
		"[ \"$3\" = list ] && { echo '[{\"id\":\"web\",\"status\":\"running\"}]'; exit 0; }\n" +
		"[ \"$5\" = branches ] && { echo '[" + strings.Join(listed, ",") + "]'; exit 0; }\n" +
		"[ \"$5\" = destroy ] && exit 0\n[ \"$5\" = rename ] && exit 0\nexit 2\n"
	if err := os.WriteFile(runsc, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	backend := &runtimeBackend{
		root: filepath.Join(root, "runsc-root"), runsc: runsc, dataRoot: root, localRoot: t.TempDir(), nodeID: "node-a",
		operations: &familyOperations{}, stdin: strings.NewReader(""), stdout: io.Discard, stderr: io.Discard,
	}
	if err := backend.cleanupNonOwnedRuntimeBranches(); err != nil {
		t.Fatalf("cleanupNonOwnedRuntimeBranches: %v", err)
	}
	data, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	var changed []string
	for _, call := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if i := strings.Index(call, "timetravel web "); i >= 0 && !strings.HasSuffix(call, " branches") {
			changed = append(changed, call[i:])
		}
	}
	slices.Sort(changed)
	want := []string{
		"timetravel web destroy e1", "timetravel web destroy m1b", "timetravel web destroy o1", "timetravel web destroy q2",
		"timetravel web destroy r2", "timetravel web destroy x", "timetravel web rename m1 n1",
	}
	if !slices.Equal(changed, want) {
		t.Errorf("the cleanup did %q, want %q", changed, want)
	}
}

// A placement of a branch in a physical runtime apart from its family, as a
// remote fork's container is, shows the family's name and image, never the
// runtime's: a listing names a family after its first placement.
func TestFamilyDisplayRecordNamesTheLogicalFamily(t *testing.T) {
	root := t.TempDir()
	backend := &runtimeBackend{dataRoot: root, stdin: strings.NewReader(""), stdout: io.Discard, stderr: io.Discard}
	wrapper := ttcbundle.ContainerInfo{ID: "fork-0123", Name: "fork-0123", DistributedFamilyID: "web", Reference: "fork-image"}
	state := cluster.NewAuthorityState()
	if _, err := backend.familyDisplayRecord(wrapper, state); err == nil {
		t.Fatal("named a placement with neither the family's record nor its placements")
	}
	// A placement made from the runtime's record names nothing; one made
	// from the family's does.
	state.Placements["web/c1n4"] = cluster.PlacementRecord{FamilyID: "web", BranchID: "c1n4", PhysicalContainer: "fork-0123", FamilyName: "fork-0123"}
	if _, err := backend.familyDisplayRecord(wrapper, state); err == nil {
		t.Fatal("named a placement after the runtime")
	}
	state.Placements["web/c1r0"] = cluster.PlacementRecord{FamilyID: "web", BranchID: "c1r0", PhysicalContainer: "fork-0123", FamilyName: "fc", ImageReference: "alpine:3.20"}
	if display, err := backend.familyDisplayRecord(wrapper, state); err != nil || display.Name != "fc" || display.Reference != "alpine:3.20" || display.ID != "web" {
		t.Fatalf("familyDisplayRecord from the placements = %+v, %v; want the family fc", display, err)
	}
	// The family's record comes first.
	bundleDir := filepath.Join(root, "containers", "web", "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeCurrentBundleFixture(filepath.Join(root, "containers", "web", "container.json"), ttcbundle.ContainerInfo{ID: "web", Name: "web-family", Reference: "busybox", BundleDir: bundleDir}); err != nil {
		t.Fatal(err)
	}
	if display, err := backend.familyDisplayRecord(wrapper, state); err != nil || display.Name != "web-family" || display.Reference != "busybox" {
		t.Fatalf("familyDisplayRecord from the record = %+v, %v; want the family's record", display, err)
	}
	// A family's own record is its own display.
	if display, err := backend.familyDisplayRecord(ttcbundle.ContainerInfo{ID: "web", Name: "web-family"}, nil); err != nil || display.Name != "web-family" {
		t.Fatalf("familyDisplayRecord of the family = %+v, %v", display, err)
	}
}

// A command making a branch of a family on the node reads the family's
// node-local state, as a fork of a dehydrated branch of the family forks its
// files in the family's repositories there: the orphan cleanup leaves the
// state to it.
func TestOrphanCleanupLeavesTheStateOfAFamilyBeingMade(t *testing.T) {
	root, local := t.TempDir(), t.TempDir()
	runsc := filepath.Join(t.TempDir(), "runsc")
	if err := os.WriteFile(runsc, []byte("#!/bin/sh\n[ \"$3\" = list ] && { echo '[]'; exit 0; }\nexit 2\n"), 0755); err != nil {
		t.Fatal(err)
	}
	upper := filepath.Join(local, "containers", "web", "rootfs-upper")
	if err := os.MkdirAll(upper, 0700); err != nil {
		t.Fatal(err)
	}
	var operations familyOperations
	made := operations.beginMaking("web", "child")
	backend := &runtimeBackend{
		root: filepath.Join(root, "runsc-root"), runsc: runsc, dataRoot: root, localRoot: local, nodeID: "node-a",
		operations: &operations, stdin: strings.NewReader(""), stdout: io.Discard, stderr: io.Discard,
	}
	state := cluster.NewAuthorityState()
	if removed, err := backend.reclaimOrphanLocalContainerDirs(state); err != nil || removed != 0 {
		t.Fatalf("reclaimOrphanLocalContainerDirs = %d, %v; want 0, nil", removed, err)
	}
	if _, err := os.Stat(upper); err != nil {
		t.Fatalf("the orphan cleanup took the state of a family a fork makes a branch of: %v", err)
	}
	made()
	if removed, err := backend.reclaimOrphanLocalContainerDirs(state); err != nil || removed != 1 {
		t.Fatalf("reclaimOrphanLocalContainerDirs = %d, %v; want 1, nil", removed, err)
	}
	if _, err := os.Stat(upper); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the orphan cleanup left the state of a family nothing needs: %v", err)
	}
}

// A family a node's daemon was killed making, between publishing the
// family's record and reserving its placement, goes whole once the orphan
// cleanup finds its node-local state, as a family whose placement could not
// be reserved does: with its record and its anonymous volumes. Its state
// alone removed, its record named a container that ps did not list, that
// start could not find, and whose name no run could take. The record of any
// other family whose state goes stays.
func TestOrphanCleanupRemovesAFamilyItsNodeNeverPlaced(t *testing.T) {
	root, local := t.TempDir(), t.TempDir()
	runsc := filepath.Join(t.TempDir(), "runsc")
	if err := os.WriteFile(runsc, []byte("#!/bin/sh\n[ \"$3\" = list ] && { echo '[]'; exit 0; }\nexit 2\n"), 0755); err != nil {
		t.Fatal(err)
	}
	manager, err := ttcvolume.OpenManager(local)
	if err != nil {
		t.Fatal(err)
	}
	created := ttcbundle.BranchInfo{ID: "main", NodeID: "node-a", FilesystemBranch: "main", State: "created"}
	families := map[string]ttcbundle.ContainerInfo{
		// The run's own.
		"unplaced": {Branches: []ttcbundle.BranchInfo{created}},
		// One the authority knows, though it placed it nowhere.
		"known": {Branches: []ttcbundle.BranchInfo{created}},
		// One that ran.
		"ran": {Branches: []ttcbundle.BranchInfo{{ID: "main", NodeID: "node-a", FilesystemBranch: "main", State: "exited"}}},
		// One made on another node.
		"elsewhere": {Branches: []ttcbundle.BranchInfo{{ID: "main", NodeID: "node-b", FilesystemBranch: "main", State: "created"}}},
		// The runtime of another family's branch.
		"runtime": {DistributedFamilyID: "web", DistributedPhysicalRuntime: true, Branches: []ttcbundle.BranchInfo{created}},
	}
	for id, info := range families {
		repository, err := manager.Create("anon-" + id)
		if err != nil {
			t.Fatal(err)
		}
		info.ID, info.Name = id, id
		info.Volumes = []ttcbundle.ManagedVolume{{Name: "anon-" + id, ID: repository.Info().ID, Destination: "/data", Anonymous: true}}
		if err := repository.Close(); err != nil {
			t.Fatal(err)
		}
		containerDir := filepath.Join(root, "containers", id)
		info.BundleDir = filepath.Join(containerDir, "bundle")
		if err := os.MkdirAll(info.BundleDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(info.BundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), info); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(local, "containers", id, "rootfs-upper"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	backend := &runtimeBackend{
		root: filepath.Join(root, "runsc-root"), runsc: runsc, dataRoot: root, localRoot: local, nodeID: "node-a",
		operations: &familyOperations{}, stdin: strings.NewReader(""), stdout: io.Discard, stderr: io.Discard,
	}
	state := cluster.NewAuthorityState()
	state.Placements["known\x00main"] = cluster.PlacementRecord{FamilyID: "known", BranchID: "main", State: cluster.PlacementUnplaced}
	if removed, err := backend.reclaimOrphanLocalContainerDirs(state); err != nil || removed != len(families) {
		t.Fatalf("reclaimOrphanLocalContainerDirs = %d, %v; want %d, nil", removed, err, len(families))
	}
	volumes, err := manager.List()
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, volume := range volumes {
		names = append(names, volume.Name)
	}
	for id := range families {
		if _, err := os.Lstat(filepath.Join(local, "containers", id)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the node-local state of %s is still there: %v", id, err)
		}
		_, recordErr := os.Lstat(filepath.Join(root, "containers", id))
		if gone := errors.Is(recordErr, os.ErrNotExist); gone != (id == "unplaced") {
			t.Errorf("the record of %s removed %t: %v", id, gone, recordErr)
		}
		if kept := slices.Contains(names, "anon-"+id); kept != (id != "unplaced") {
			t.Errorf("the anonymous volume of %s kept %t: %v", id, kept, names)
		}
	}
}

// countingNodes counts the heartbeats of a node directory: the renewals of
// a node's execution lease.
type countingNodes struct {
	cluster.NodeCatalog
	heartbeats int
}

func (c *countingNodes) Heartbeat(nodeID, incarnation string, current uint64, now time.Time, lease time.Duration) (*cluster.NodeRecord, error) {
	c.heartbeats++
	return c.NodeCatalog.Heartbeat(nodeID, incarnation, current, now, lease)
}

// Once a start has run, its node renews its execution lease, a proposal to
// the authority, only to claim a branch again, which a publication may have
// unplaced meanwhile: not when it holds the branch's placement.
func TestStartRenewsItsLeaseOnlyToClaimAgain(t *testing.T) {
	root := t.TempDir()
	containerDir := filepath.Join(root, "containers", "web")
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	info := ttcbundle.ContainerInfo{
		ID: "web", Name: "web", NodeID: "node-a", BundleDir: bundleDir,
		Branches: []ttcbundle.BranchInfo{{ID: "main", NodeID: "node-a", State: "running", CreatedAt: time.Unix(1, 0).UTC()}},
	}
	if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), info); err != nil {
		t.Fatal(err)
	}
	placements, err := cluster.OpenPlacementStore(filepath.Join(root, "cluster", "placements"))
	if err != nil {
		t.Fatal(err)
	}
	directory, err := cluster.OpenNodeDirectory(filepath.Join(root, "cluster", "nodes"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	node, err := directory.Register(testElasticCapacityRecord("node-a", 0, 1<<60), now, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if node, err = directory.Transition(node.NodeID, node.Incarnation, cluster.NodeReady, now, time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := placements.Create(cluster.PlacementRecord{
		FamilyID: "web", BranchID: "main", PhysicalContainer: "web", PhysicalBranch: "main",
		OwnerNode: "node-a", OwnerIncarnation: node.Incarnation, State: cluster.PlacementMaterializing,
	}, now); err != nil {
		t.Fatal(err)
	}
	nodes := &countingNodes{NodeCatalog: directory}
	server := &daemonServer{clusterDirectory: nodes, clusterCapabilities: &node.Capabilities}
	backend := &runtimeBackend{
		dataRoot: root, localRoot: t.TempDir(), nodeID: "node-a", operations: &familyOperations{},
		stdin: strings.NewReader(""), stdout: io.Discard, stderr: io.Discard,
		distributedSource: &distributedSourceRuntime{directory: nodes, placements: placements, incarnation: node.Incarnation},
	}
	args := []string{"start", "web@main"}
	if err := server.reclaimCompletedLifecycleTargets(backend, args); err != nil {
		t.Fatalf("reclaiming a branch the node holds: %v", err)
	}
	if nodes.heartbeats != 0 {
		t.Errorf("reclaiming a branch the node holds renewed its lease %d times", nodes.heartbeats)
	}
	// A placement that does not name this incarnation of the node is
	// claimed the whole way, which renews the lease first.
	backend.distributedSource.incarnation = "another-incarnation"
	_ = server.reclaimCompletedLifecycleTargets(backend, args)
	if nodes.heartbeats != 1 {
		t.Errorf("claiming a branch again renewed the lease %d times, want once", nodes.heartbeats)
	}
}

// A rehydration makes its branch routable even while a long operation, a
// remote fork's handoff for one, works on its family: the reconciliation
// after the command passes over such a family.
func TestRehydrationActivatesItsPlacementInABusyFamily(t *testing.T) {
	root := t.TempDir()
	local := t.TempDir()
	containerDir := filepath.Join(root, "containers", "web")
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	info := ttcbundle.ContainerInfo{
		ID: "web", Name: "web", NodeID: "node-a", BundleDir: bundleDir,
		Branches: []ttcbundle.BranchInfo{
			{ID: "main", NodeID: "node-a", State: "running", CreatedAt: time.Unix(1, 0).UTC()},
			{ID: "b1", ParentID: "main", NodeID: "node-a", State: "running", CreatedAt: time.Unix(2, 0).UTC()},
		},
	}
	if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), info); err != nil {
		t.Fatal(err)
	}
	// The runtime runs b1, and not main.
	runsc := filepath.Join(t.TempDir(), "runsc")
	if err := os.WriteFile(runsc, []byte("#!/bin/sh\nfor a; do [ \"$a\" = branches ] && { echo '[{\"ID\":\"b1\",\"State\":\"running\"}]'; exit 0; }; done\nexit 2\n"), 0755); err != nil {
		t.Fatal(err)
	}
	placements, err := cluster.OpenPlacementStore(filepath.Join(root, "cluster", "placements"))
	if err != nil {
		t.Fatal(err)
	}
	directory, err := cluster.OpenNodeDirectory(filepath.Join(root, "cluster", "nodes"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	node, err := directory.Register(testElasticCapacityRecord("node-a", 0, 1<<60), now, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if node, err = directory.Transition(node.NodeID, node.Incarnation, cluster.NodeReady, now, time.Minute); err != nil {
		t.Fatal(err)
	}
	for _, branch := range []string{"main", "b1"} {
		if _, err := placements.Create(cluster.PlacementRecord{
			FamilyID: "web", BranchID: branch, PhysicalContainer: "web", PhysicalBranch: branch,
			OwnerNode: "node-a", OwnerIncarnation: node.Incarnation, State: cluster.PlacementMaterializing,
		}, now); err != nil {
			t.Fatal(err)
		}
	}
	var operations familyOperations
	op := &familyOperation{id: "web", name: "web", longOperation: longOperation{branch: "main", state: "forking"}}
	if err := operations.begin(op); err != nil {
		t.Fatal(err)
	}
	defer operations.end(op)
	server := &daemonServer{clusterDirectory: directory, clusterCapabilities: &node.Capabilities}
	backend := &runtimeBackend{
		root: filepath.Join(root, "runsc-root"), runsc: runsc, dataRoot: root, localRoot: local, nodeID: "node-a",
		operations: &operations, stdin: strings.NewReader(""), stdout: io.Discard, stderr: io.Discard,
		distributedSource: &distributedSourceRuntime{directory: directory, placements: placements},
	}
	for _, target := range []string{"web@b1", "web@main"} {
		if err := server.activateMaterializedLifecycleTargets(backend, []string{"rehydrate", target}); err != nil {
			t.Fatal(err)
		}
	}
	if record, err := placements.Lookup("web", "b1"); err != nil || record.State != cluster.PlacementRunning {
		t.Fatalf("rehydrated placement=%+v, %v, want running", record, err)
	}
	if owner, _, err := daemonCommandPlacementWithCatalog(root, placements, []string{"exec", "web@b1", "true"}); err != nil || owner != "node-a" {
		t.Fatalf("exec on the rehydrated branch routes to (%q, %v)", owner, err)
	}
	// A branch whose runtime does not run it is not activated.
	if record, err := placements.Lookup("web", "main"); err != nil || record.State != cluster.PlacementMaterializing {
		t.Fatalf("placement of a branch with no runtime=%+v, %v, want materializing", record, err)
	}
}

func TestRegisterCreatedContainerPlacementRetainsLocalOwner(t *testing.T) {
	root := t.TempDir()
	placements, err := cluster.OpenPlacementStore(filepath.Join(root, "placements"))
	if err != nil {
		t.Fatal(err)
	}
	directory, err := cluster.OpenNodeDirectory(filepath.Join(root, "nodes"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	node, err := directory.Register(testElasticCapacityRecord("node-a", 0, 1<<60), now, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if node, err = directory.Transition(node.NodeID, node.Incarnation, cluster.NodeReady, now, time.Minute); err != nil {
		t.Fatal(err)
	}
	backend := &runtimeBackend{nodeID: "node-a", distributedSource: &distributedSourceRuntime{
		directory:  directory,
		placements: placements,
		// Presence identifies the production authority-backed cluster path. The
		// placement store remains a deterministic catalog test double.
		authority: &cluster.AuthorityCatalog{},
	}}
	created := time.Unix(123, 0).UTC()
	info := ttcbundle.ContainerInfo{
		ID: "family", Name: "web", Reference: "busybox:1.36", Digest: "sha256:image", ImageSize: 42,
		LiveForkEligible: true, CreatedAt: created,
		Branches: []ttcbundle.BranchInfo{{ID: "main", State: "created", CreatedAt: created}},
	}
	if err := backend.registerCreatedContainerPlacement(info); err != nil {
		t.Fatal(err)
	}
	record, err := placements.Lookup("family", "main")
	if err != nil {
		t.Fatal(err)
	}
	if record.State != cluster.PlacementMaterializing || record.OwnerNode != "node-a" || record.OwnerIncarnation != node.Incarnation || record.PhysicalContainer != "family" || record.PhysicalBranch != "main" || record.FamilyName != "web" || record.ImageReference != "busybox:1.36" {
		t.Fatalf("created placement=%+v", record)
	}
}

func TestClaimUnplacedDistributedPhysicalBranch(t *testing.T) {
	root := t.TempDir()
	local := t.TempDir()
	writeContainer := func(info ttcbundle.ContainerInfo) {
		t.Helper()
		containerDir := filepath.Join(root, "containers", info.ID)
		info.BundleDir = filepath.Join(containerDir, "bundle")
		if err := os.MkdirAll(info.BundleDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(info.BundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), info); err != nil {
			t.Fatal(err)
		}
	}
	writeContainer(ttcbundle.ContainerInfo{
		ID: "family", Name: "web",
		Branches: []ttcbundle.BranchInfo{{ID: "main", NodeID: "node-b", State: "running", CreatedAt: time.Unix(1, 0).UTC()}},
	})
	writeContainer(ttcbundle.ContainerInfo{
		ID: "physical-child", Name: "physical-child", DistributedFamilyID: "family", DistributedForkTransactionID: "fork-child",
		Branches: []ttcbundle.BranchInfo{{
			ID: "child", Unplaced: true, State: "dehydrated", StorageState: "shared",
			PublicationID: "publication-child", CreatedAt: time.Unix(2, 0).UTC(),
		}},
	})
	placements, err := cluster.OpenPlacementStore(filepath.Join(root, "cluster", "placements"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := placements.Create(cluster.PlacementRecord{FamilyID: "family", FamilyName: "web", BranchID: "child", State: cluster.PlacementUnplaced}, time.Now()); err != nil {
		t.Fatal(err)
	}
	directory, err := cluster.OpenNodeDirectory(filepath.Join(root, "cluster", "nodes"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	node, err := directory.Register(testElasticCapacityRecord("node-a", 0, 1<<60), now, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if node, err = directory.Transition(node.NodeID, node.Incarnation, cluster.NodeReady, now, time.Minute); err != nil {
		t.Fatal(err)
	}
	server := &daemonServer{clusterDirectory: directory, clusterCapabilities: &node.Capabilities}
	backend := &runtimeBackend{
		dataRoot: root, localRoot: local, nodeID: "node-a",
		distributedSource: &distributedSourceRuntime{directory: directory, placements: placements},
	}
	resolved, info, err := backend.resolveSelector(selector{container: "web", branch: "child"})
	if err != nil {
		t.Fatal(err)
	}
	if resolved != (selector{container: "physical-child", branch: "child"}) || info.ID != "physical-child" {
		t.Fatalf("resolved=%+v info=%q, want physical-child@child", resolved, info.ID)
	}
	if err := server.claimUnplacedLifecycleTargets(backend, []string{"rehydrate", "web@child"}); err != nil {
		t.Fatal(err)
	}
	record, err := placements.Lookup("family", "child")
	if err != nil {
		t.Fatal(err)
	}
	if record.OwnerNode != "node-a" || record.State != cluster.PlacementMaterializing || record.PhysicalContainer != "physical-child" || record.PhysicalBranch != "child" {
		t.Fatalf("claimed placement=%+v", record)
	}
	physical, err := (ttcbundle.Store{Root: root, ActiveRoot: local}).LoadRuntimeContainer("physical-child")
	if err != nil {
		t.Fatal(err)
	}
	if owner := physical.BranchNodeID("child"); owner != "node-a" || physical.Branches[0].Unplaced {
		t.Fatalf("physical metadata owner=%q unplaced=%t", owner, physical.Branches[0].Unplaced)
	}
}

// An aborted migration whose source was restored, and whose target its
// node did not answer, said so with "restoring sparse migration source:
// <nil>". Its error names only what of the abort failed.
func TestSparseMigrationAbortErrorNamesOnlyWhatFailed(t *testing.T) {
	cause := errors.New("preparing sparse migration target: deadline exceeded")
	for _, test := range []struct {
		restore, step error
		want          string
	}{
		{step: errors.New("connection refused"), want: "preparing sparse migration target: deadline exceeded; canceling sparse migration target: connection refused"},
		{restore: errors.New("resume failed"), step: errors.New("connection refused"), want: "preparing sparse migration target: deadline exceeded; restoring sparse migration source: resume failed; canceling sparse migration target: connection refused"},
		{restore: errors.New("resume failed"), want: "preparing sparse migration target: deadline exceeded; restoring sparse migration source: resume failed"},
		{want: "preparing sparse migration target: deadline exceeded"},
	} {
		err := sparseMigrationAbortError(cause, test.restore, "canceling sparse migration target", test.step)
		if err.Error() != test.want {
			t.Errorf("sparseMigrationAbortError(%v, %v) = %q, want %q", test.restore, test.step, err, test.want)
		}
		if !errors.Is(err, cause) {
			t.Errorf("sparseMigrationAbortError(%v, %v) = %q, which does not wrap its cause", test.restore, test.step, err)
		}
	}
}

// A fork to another node or a migration of a branch of a family with GPUs is
// refused before its source is captured. Neither carries the GPUs: a fork
// went on to fail after the capture, the request that prepares its target
// overflowed by the GPUs' driver files, "decoding cluster request: unexpected
// EOF", and a migration that failed so could leave its branch migrating.
func TestGPUFamilyStaysOnItsNode(t *testing.T) {
	for _, test := range []struct {
		gpu  ttcbundle.GPUOptions
		want string
	}{
		{gpu: ttcbundle.GPUOptions{NVProxy: true, NVProxyFork: ttcbundle.GPUForkDeviceLost}, want: "has NVIDIA GPUs"},
		{gpu: ttcbundle.GPUOptions{GFX: true, GFXFork: ttcbundle.GPUForkSnapshot}, want: "has the virtual GPU"},
	} {
		root := t.TempDir()
		containerDir := filepath.Join(root, "containers", "family")
		info := ttcbundle.ContainerInfo{
			ID: "family", Name: "web", LiveForkEligible: true, GPUOptions: test.gpu,
			BundleDir: filepath.Join(containerDir, "bundle"),
			Branches:  []ttcbundle.BranchInfo{{ID: "main", NodeID: "node-a", State: "running"}},
		}
		if err := os.MkdirAll(info.BundleDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(info.BundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), info); err != nil {
			t.Fatal(err)
		}
		directory, err := cluster.OpenNodeDirectory(filepath.Join(root, "cluster", "nodes"))
		if err != nil {
			t.Fatal(err)
		}
		backend := &runtimeBackend{
			dataRoot: root, localRoot: t.TempDir(), nodeID: "node-a",
			distributedSource: &distributedSourceRuntime{directory: directory, peers: map[string]*cluster.Client{"node-b": {}}},
		}
		source := selector{container: "web", branch: "main"}
		if _, err := backend.forkRemote(source, "node-b", "web@child", false); err == nil || !strings.Contains(err.Error(), test.want) {
			t.Errorf("a fork to another node: %v, want %q", err, test.want)
		}
		if _, err := backend.forkRemoteMany(source, "node-b", []string{"web@c1", "web@c2"}, false); err == nil || !strings.Contains(err.Error(), test.want) {
			t.Errorf("forks to another node: %v, want %q", err, test.want)
		}
		if err := backend.migrate(source, "node-b"); err == nil || !strings.Contains(err.Error(), test.want) {
			t.Errorf("a migration: %v, want %q", err, test.want)
		}
	}
}

func TestResolveSelectorMapsPrivateBranchInSamePhysicalFamily(t *testing.T) {
	root := t.TempDir()
	local := t.TempDir()
	bundleDir := filepath.Join(root, "containers", "family", "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeCurrentBundleFixture(filepath.Join(root, "containers", "family", "container.json"), ttcbundle.ContainerInfo{
		ID: "family", Name: "web", BundleDir: bundleDir,
		Branches: []ttcbundle.BranchInfo{
			{ID: "main", NodeID: "node-a", State: "running"},
			{ID: "fork-migration", NodeID: "node-a", State: "running", DistributedMigration: true},
		},
	}); err != nil {
		t.Fatal(err)
	}
	placements, err := cluster.OpenPlacementStore(filepath.Join(root, "cluster", "placements"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := placements.Create(cluster.PlacementRecord{
		FamilyID: "family", FamilyName: "web", BranchID: "test",
		PhysicalContainer: "family", PhysicalBranch: "fork-migration",
		OwnerNode: "node-a", OwnerIncarnation: "inc-a", State: cluster.PlacementRunning,
	}, time.Now()); err != nil {
		t.Fatal(err)
	}
	backend := &runtimeBackend{
		dataRoot: root, localRoot: local, nodeID: "node-a",
		distributedSource: &distributedSourceRuntime{placements: placements},
	}
	resolved, info, err := backend.resolveSelector(selector{container: "web", branch: "test"})
	if err != nil {
		t.Fatal(err)
	}
	if resolved != (selector{container: "family", branch: "fork-migration"}) || info.ID != "family" {
		t.Fatalf("resolved=%+v info=%q, want family@fork-migration", resolved, info.ID)
	}
}

func TestLogicalPlacementForPhysicalTransaction(t *testing.T) {
	state := &cluster.AuthorityState{
		Transactions: map[string]cluster.Transaction{
			"migration": {Identity: cluster.ForkIdentity{
				TransactionID: "migration", Migration: true,
				SourceContainer: "family", SourceBranch: "main",
				TargetContainer: "family", TargetBranch: "physical-migration",
			}, TargetPhysicalContainer: "physical", TargetPhysicalBranch: "migration"},
			"fork": {Identity: cluster.ForkIdentity{
				TransactionID: "fork", SourceContainer: "family", SourceBranch: "main",
				TargetContainer: "family", TargetBranch: "physical-fork", TargetVisibleBranch: "child",
			}, TargetPhysicalContainer: "physical", TargetPhysicalBranch: "child"},
			"placement-fallback": {Identity: cluster.ForkIdentity{
				TransactionID: "placement-fallback", SourceContainer: "fallback-family", SourceBranch: "main",
				TargetContainer: "fallback-family", TargetBranch: "physical-fallback", TargetVisibleBranch: "base",
			}},
		},
		Placements: map[string]cluster.PlacementRecord{
			"family\x00main":          {FamilyID: "family", BranchID: "main", PhysicalContainer: "physical", PhysicalBranch: "migration"},
			"family\x00child":         {FamilyID: "family", BranchID: "child", PhysicalContainer: "physical", PhysicalBranch: "child"},
			"fallback-family\x00base": {FamilyID: "fallback-family", BranchID: "base", PhysicalContainer: "fallback-physical", PhysicalBranch: "base"},
		},
	}
	for _, tc := range []struct {
		name, transaction, family, branch string
		found                             bool
	}{
		{name: "migration", transaction: "migration", family: "family", branch: "main", found: true},
		{name: "fork", transaction: "fork", family: "family", branch: "child", found: true},
		{name: "unknown", transaction: "unknown"},
		{name: "empty", transaction: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			family, branch, found := logicalPlacementForPhysicalTransaction(state, tc.transaction)
			if family != tc.family || branch != tc.branch || found != tc.found {
				t.Fatalf("resolved (%q,%q,%t), want (%q,%q,%t)", family, branch, found, tc.family, tc.branch, tc.found)
			}
		})
	}
	if family, branch, found := logicalPlacementForPhysicalTransaction(nil, "migration"); family != "" || branch != "" || found {
		t.Fatalf("nil authority resolved (%q,%q,%t)", family, branch, found)
	}
	for _, tc := range []struct {
		physical, family, branch string
		found                    bool
	}{
		{physical: "migration", family: "family", branch: "main", found: true},
		{physical: "child", family: "family", branch: "child", found: true},
		{physical: "missing"},
	} {
		family, branch, found := logicalPlacementForPhysicalRuntime(state, "physical", tc.physical)
		if family != tc.family || branch != tc.branch || found != tc.found {
			t.Fatalf("physical %q resolved (%q,%q,%t), want (%q,%q,%t)", tc.physical, family, branch, found, tc.family, tc.branch, tc.found)
		}
	}
	logical, found := logicalFamilyForPhysicalRuntime(state, "physical", []string{"migration", "child"})
	if !found || logical.ID != "family" || len(logical.Branches) != 2 || logical.Branches[0].ID != "main" || logical.Branches[1].ID != "child" {
		t.Fatalf("physical family resolved %+v, found=%t", logical, found)
	}
	if logical, found := logicalFamilyForPhysicalRuntime(state, "physical", []string{"migration", "missing"}); found || logical.ID != "" {
		t.Fatalf("partially mapped physical family resolved %+v, found=%t", logical, found)
	}
	for _, tc := range []struct {
		name, transaction, physicalContainer, physicalBranch, family, branch string
		found                                                                bool
	}{
		{name: "fork descendant", transaction: "fork", physicalContainer: "physical", physicalBranch: "grandchild", family: "family", branch: "grandchild", found: true},
		{name: "migration descendant", transaction: "migration", physicalContainer: "physical", physicalBranch: "debug", family: "family", branch: "debug", found: true},
		{name: "placement fallback", transaction: "placement-fallback", physicalContainer: "fallback-physical", physicalBranch: "sibling", family: "fallback-family", branch: "sibling", found: true},
		{name: "original branch", transaction: "fork", physicalContainer: "physical", physicalBranch: "child"},
		{name: "wrong runtime", transaction: "fork", physicalContainer: "other", physicalBranch: "grandchild"},
		{name: "unknown transaction", transaction: "missing", physicalContainer: "physical", physicalBranch: "grandchild"},
	} {
		t.Run("descendant/"+tc.name, func(t *testing.T) {
			family, branch, found := logicalPlacementForUnmappedTransactionDescendant(state, tc.transaction, tc.physicalContainer, tc.physicalBranch)
			if family != tc.family || branch != tc.branch || found != tc.found {
				t.Fatalf("resolved (%q,%q,%t), want (%q,%q,%t)", family, branch, found, tc.family, tc.branch, tc.found)
			}
		})
	}
}

func TestAuthorityProtectsLocalContainer(t *testing.T) {
	state := &cluster.AuthorityState{
		Placements: map[string]cluster.PlacementRecord{
			"placed\x00main": {
				FamilyID: "placed", PhysicalContainer: "physical-placed", OwnerNode: "node-a",
			},
		},
		Transactions: map[string]cluster.Transaction{
			"cold-source": {
				Identity: cluster.ForkIdentity{
					SourceNodeID: "node-a", SourceContainer: "logical", TargetNodeID: "node-b", TargetContainer: "logical",
				},
				SourcePhysicalContainer: "physical-cold", TargetPhysicalContainer: "physical-target", SourceNeeded: true,
			},
			"released-source": {
				Identity:                cluster.ForkIdentity{SourceNodeID: "node-a", SourceContainer: "released"},
				SourcePhysicalContainer: "physical-released", SourceNeeded: false,
			},
			"identity-fallback": {
				Identity: cluster.ForkIdentity{
					SourceNodeID: "node-a", SourceContainer: "fallback-source", TargetNodeID: "node-a", TargetContainer: "fallback-target",
				},
				SourceNeeded: true,
			},
		},
	}
	for _, test := range []struct {
		name, node, container string
		want                  bool
	}{
		{name: "placement", node: "node-a", container: "physical-placed", want: true},
		{name: "cold source", node: "node-a", container: "physical-cold", want: true},
		{name: "target", node: "node-b", container: "physical-target", want: true},
		{name: "released source", node: "node-a", container: "physical-released", want: false},
		{name: "source fallback", node: "node-a", container: "fallback-source", want: true},
		{name: "target fallback", node: "node-a", container: "fallback-target", want: true},
		{name: "wrong node", node: "node-c", container: "physical-cold", want: false},
		{name: "unknown", node: "node-a", container: "unknown", want: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := authorityProtectsLocalContainer(state, test.node, test.container); got != test.want {
				t.Fatalf("authorityProtectsLocalContainer(%q, %q)=%t, want %t", test.node, test.container, got, test.want)
			}
		})
	}
	if authorityProtectsLocalContainer(nil, "node-a", "physical-cold") {
		t.Fatal("nil authority protected local state")
	}
}

func TestForkPlacementDestinationPreflight(t *testing.T) {
	placements, err := cluster.OpenPlacementStore(filepath.Join(t.TempDir(), "placements"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := placements.Create(cluster.PlacementRecord{
		FamilyID: "logical", BranchID: "remote", PhysicalContainer: "physical-remote", PhysicalBranch: "remote",
		OwnerNode: "node-b", OwnerIncarnation: "inc-b", State: cluster.PlacementRunning,
	}, time.Now()); err != nil {
		t.Fatal(err)
	}
	backend := &runtimeBackend{distributedSource: &distributedSourceRuntime{placements: placements}}
	info := ttcbundle.ContainerInfo{ID: "physical", DistributedFamilyID: "logical"}
	if err := backend.ensureForkPlacementDestinationsAvailable(info, []string{"new-a", "new-b"}); err != nil {
		t.Fatalf("available names rejected: %v", err)
	}
	if err := backend.ensureForkPlacementDestinationsAvailable(info, []string{"new-a", "remote"}); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("remote placement conflict error=%v, want already exists", err)
	}
}

// A start or rehydration that a publication unplaced its branch beneath goes
// on from that publication: the record it leaves, running on its node from
// the publication's manifest, is the branch's, and not one to roll forward to
// the publication.
func TestActivatedFromPublication(t *testing.T) {
	store := ttcbundle.Store{Root: "/shared"}
	committed := cluster.BranchAuthority{PublicationID: "publication-1", Roots: cluster.DurableRoots{FilesystemRoot: "cold/manifests/family/main/publication-1.json"}}
	activated := ttcbundle.BranchInfo{ID: "main", State: "running", NodeID: "node-a", StorageState: "local", StorageManifest: "/shared/cold/manifests/family/main/publication-1.json"}
	if !activatedFromPublication(store, activated, committed, "node-a") {
		t.Fatal("a branch running here from the publication was not taken for activated")
	}
	for name, change := range map[string]func(*ttcbundle.BranchInfo){
		"its record names the publication": func(b *ttcbundle.BranchInfo) { b.PublicationID = "publication-1" },
		"it runs on another node":          func(b *ttcbundle.BranchInfo) { b.NodeID = "node-b" },
		"it is unplaced":                   func(b *ttcbundle.BranchInfo) { b.Unplaced = true },
		"it is exited":                     func(b *ttcbundle.BranchInfo) { b.State = "exited" },
		"it runs from an older manifest": func(b *ttcbundle.BranchInfo) {
			b.StorageManifest = "/shared/cold/manifests/family/main/publication-0.json"
		},
	} {
		branch := activated
		change(&branch)
		if activatedFromPublication(store, branch, committed, "node-a") {
			t.Errorf("a branch whose %s was taken for activated from the publication", name)
		}
	}
}

func TestResolveDistributedPersistentBranchUsesPublicationIdentity(t *testing.T) {
	root := t.TempDir()
	writeContainer := func(info ttcbundle.ContainerInfo) {
		t.Helper()
		containerDir := filepath.Join(root, "containers", info.ID)
		info.BundleDir = filepath.Join(containerDir, "bundle")
		if err := os.MkdirAll(info.BundleDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(info.BundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), info); err != nil {
			t.Fatal(err)
		}
	}
	writeContainer(ttcbundle.ContainerInfo{
		ID: "family", Name: "web", State: "running",
		Branches: []ttcbundle.BranchInfo{{ID: "main", State: "running", StorageState: "local"}},
	})
	writeContainer(ttcbundle.ContainerInfo{
		ID: "physical-old", Name: "physical-old", State: "exited", DistributedFamilyID: "family",
		Branches: []ttcbundle.BranchInfo{{ID: "transaction-old", State: "exited", StorageState: "shared", PublicationID: "publication-old", StorageManifest: "/shared/old-manifest"}},
	})
	writeContainer(ttcbundle.ContainerInfo{
		ID: "physical-current", Name: "physical-current", State: "dehydrated", DistributedFamilyID: "family",
		Branches: []ttcbundle.BranchInfo{{ID: "transaction-current", State: "dehydrated", StorageState: "shared", PublicationID: "publication-current", StorageManifest: "/shared/current-manifest"}},
	})
	store := ttcbundle.Store{Root: root}
	logical, err := store.LoadContainer("web")
	if err != nil {
		t.Fatal(err)
	}
	// Store.LoadContainer normally synthesizes the user-facing family from
	// cluster placements. Reproduce that view explicitly: the logical branch
	// advertises the current publication, but it cannot supply the physical
	// bundle/repository or cold manifest that consumes it.
	logical.Branches = []ttcbundle.BranchInfo{{
		ID:            "main",
		State:         "dehydrated",
		StorageState:  "shared",
		PublicationID: "publication-current",
	}}
	backend := &runtimeBackend{dataRoot: root}
	physical, branch, err := backend.resolveDistributedPersistentBranch(logical, "main", "publication-current")
	if err != nil {
		t.Fatal(err)
	}
	if physical.ID != "physical-current" || branch != "transaction-current" {
		t.Fatalf("resolved %s@%s, want physical-current@transaction-current", physical.ID, branch)
	}
}

func TestLastOnlineClusterNode(t *testing.T) {
	directory, err := cluster.OpenNodeDirectory(filepath.Join(t.TempDir(), "nodes"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	register := func(id string) *cluster.NodeRecord {
		record := testElasticCapacityRecord(id, 0, 1<<30)
		registered, err := directory.Register(record, now, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		ready, err := directory.Transition(id, registered.Incarnation, cluster.NodeReady, now, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		return ready
	}
	a, b := register("node-a"), register("node-b")
	if last, err := lastOnlineClusterNode(directory, a.NodeID); err != nil || last {
		t.Fatalf("two-node result=(%t,%v), want (false,nil)", last, err)
	}
	if _, err := directory.Transition(b.NodeID, b.Incarnation, cluster.NodeDraining, now, time.Minute); err != nil {
		t.Fatal(err)
	}
	if last, err := lastOnlineClusterNode(directory, a.NodeID); err != nil || last {
		t.Fatalf("draining-peer result=(%t,%v), want (false,nil)", last, err)
	}
	if _, err := directory.Transition(b.NodeID, b.Incarnation, cluster.NodeOffline, now, time.Minute); err != nil {
		t.Fatal(err)
	}
	if last, err := lastOnlineClusterNode(directory, a.NodeID); err != nil || !last {
		t.Fatalf("offline-peer result=(%t,%v), want (true,nil)", last, err)
	}
}

func TestRecoveredPublisherAdoptsAndUnplacesOldIncarnation(t *testing.T) {
	root := t.TempDir()
	placements, err := cluster.OpenPlacementStore(filepath.Join(root, "placements"))
	if err != nil {
		t.Fatal(err)
	}
	created, err := placements.Create(cluster.PlacementRecord{
		FamilyID: "family", BranchID: "main", PhysicalContainer: "family", PhysicalBranch: "main",
		OwnerNode: "node-a", OwnerIncarnation: "boot-old", State: cluster.PlacementRunning,
	}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	publisher := &branchPublisher{nodeID: "node-a", incarnation: "boot-new"}
	if err := publisher.releasePublishedPlacement(placements, "family", "main"); err != nil {
		t.Fatal(err)
	}
	released, err := placements.Lookup("family", "main")
	if err != nil {
		t.Fatal(err)
	}
	if released.State != cluster.PlacementUnplaced || released.OwnerNode != "" || released.OwnerIncarnation != "" || released.Generation != created.Generation+2 {
		t.Fatalf("released placement = %+v", released)
	}
	if err := publisher.releasePublishedPlacement(placements, "family", "main"); err != nil {
		t.Fatalf("idempotent release failed: %v", err)
	}
}

func TestClusterAdvertiseRejectsMalformedOrUnreachableAddresses(t *testing.T) {
	for _, value := range []string{
		"http://node-a.example:7443", "0.0.0.0:7443", "node-a.example", "node-a.example:7443/path",
	} {
		if _, _, err := parseClusterAdvertise(value); err == nil {
			t.Errorf("parseClusterAdvertise(%q) succeeded", value)
		}
	}
}

func TestResumeFencedElasticRuntimeChecksProcessIdentity(t *testing.T) {
	command := exec.Command("sleep", "60")
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = command.Process.Kill()
		_ = command.Wait()
	}()
	start, err := processStartTime(command.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	localRoot := t.TempDir()
	path := elasticFencePath(localRoot)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := writeDurableJSON(path, elasticFenceRecord{
		Version: 1, NodeID: "node-a", Incarnation: "old", FencedAt: time.Now(),
		Processes: []elasticFencedProcess{{PID: command.Process.Pid, StartTime: start}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := command.Process.Signal(syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	backend := &runtimeBackend{localRoot: localRoot}
	if err := resumeFencedElasticRuntimes(backend, "node-a", "new"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("execution fence remains after resume: %v", err)
	}
	deadline := time.Now().Add(time.Second)
	for {
		state, err := processState(command.Process.Pid)
		if err != nil {
			t.Fatal(err)
		}
		if state != 'T' {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("fenced process remained stopped")
		}
		time.Sleep(time.Millisecond)
	}
}

// TestResumeFencedElasticRuntimeLeavesAnotherProcessOfItsPID checks that the
// PID of a fenced Sentry that another process took, as after the host's
// reboot, is taken for a Sentry gone: the other process is not signaled, and
// the fence is lifted. Every start of the node's daemon refused it before,
// "identity changed", until the other process exited.
func TestResumeFencedElasticRuntimeLeavesAnotherProcessOfItsPID(t *testing.T) {
	command := exec.Command("sleep", "60")
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = command.Process.Kill()
		_ = command.Wait()
	}()
	pid := command.Process.Pid
	start, err := processStartTime(pid)
	if err != nil {
		t.Fatal(err)
	}
	localRoot := t.TempDir()
	path := elasticFencePath(localRoot)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := writeDurableJSON(path, elasticFenceRecord{
		Version: 1, NodeID: "node-a", Incarnation: "old", FencedAt: time.Now(),
		Processes: []elasticFencedProcess{{PID: pid, StartTime: start + "0", ContainerID: "gone"}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := command.Process.Signal(syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		state, err := processState(pid)
		if err != nil {
			t.Fatal(err)
		}
		if state == 'T' {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the process did not stop: state %c", state)
		}
		time.Sleep(time.Millisecond)
	}
	backend := &runtimeBackend{localRoot: localRoot}
	if err := resumeFencedElasticRuntimes(backend, "node-a", "new"); err != nil {
		t.Fatalf("resumeFencedElasticRuntimes: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("execution fence remains after resume: %v", err)
	}
	// A SIGCONT wakes a stopped process at once.
	for deadline := time.Now().Add(100 * time.Millisecond); time.Now().Before(deadline); {
		state, err := processState(pid)
		if err != nil {
			t.Fatal(err)
		}
		if state != 'T' {
			t.Fatalf("another process of the fenced PID was signaled: state %c", state)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestFencedRuntimeRequiresEveryBranchInCurrentIncarnation(t *testing.T) {
	family := Family{ID: "family", Branches: []Branch{{ID: "main"}, {ID: "child"}}}
	placements := map[string]cluster.PlacementRecord{
		"main":  {OwnerNode: "node-a", OwnerIncarnation: "new", State: cluster.PlacementRunning},
		"child": {OwnerNode: "node-a", OwnerIncarnation: "new", State: cluster.PlacementPaused},
	}
	lookup := func(_, branch string) (*cluster.PlacementRecord, error) {
		placement, ok := placements[branch]
		if !ok {
			return nil, os.ErrNotExist
		}
		return &placement, nil
	}
	if !fencedRuntimeAuthorized(family, "node-a", "new", lookup) {
		t.Fatal("fully re-authorized runtime was rejected")
	}
	corrupted := placements["child"]
	corrupted.State = cluster.PlacementCorrupted
	corrupted.OwnerNode, corrupted.OwnerIncarnation = "", ""
	placements["child"] = corrupted
	if fencedRuntimeAuthorized(family, "node-a", "new", lookup) {
		t.Fatal("runtime containing corrupted branch was re-authorized")
	}
}

// A fork records its new branches before it registers their placements. A
// daemon killed in between left a branch that no placement names, which
// the fence's recovery checked: the runtime failed its authority and was
// killed, and the fork's source branch was left corrupted.
func TestFencedRuntimeBranchesLeaveOutUnplacedBranches(t *testing.T) {
	state := cluster.NewAuthorityState()
	place := func(record cluster.PlacementRecord) {
		state.Placements[record.FamilyID+"\x00"+record.BranchID] = record
	}
	place(cluster.PlacementRecord{
		FamilyID: "base", BranchID: "main", PhysicalContainer: "base", PhysicalBranch: "main",
		OwnerNode: "node-a", OwnerIncarnation: "inc-a", State: cluster.PlacementRunning,
	})
	place(cluster.PlacementRecord{FamilyID: "base", BranchID: "old", State: cluster.PlacementUnplaced})
	place(cluster.PlacementRecord{
		FamilyID: "base", BranchID: "away", PhysicalContainer: "base", PhysicalBranch: "away",
		OwnerNode: "node-b", OwnerIncarnation: "inc-b", State: cluster.PlacementRunning,
	})
	info := ttcbundle.ContainerInfo{ID: "base", Name: "base", Branches: []ttcbundle.BranchInfo{
		{ID: "main", NodeID: "node-a", State: "running"},
		{ID: "f1", ParentID: "main", NodeID: "node-a", State: "running"},
		{ID: "old", NodeID: "node-a", State: "exited"},
		{ID: "away", NodeID: "node-b", State: "running"},
	}}
	check := func(want []string, wantAuthorized bool) {
		t.Helper()
		branches := fencedRuntimeBranches(state, info, "node-a")
		family, mapped := logicalFamilyForPhysicalRuntime(state, info.ID, branches)
		authorized := mapped && fencedRuntimeAuthorized(family, "node-a", "inc-a", state.PlacementOf)
		if !slices.Equal(branches, want) || authorized != wantAuthorized {
			t.Fatalf("branches=%v authorized=%t, want %v and %t", branches, authorized, want, wantAuthorized)
		}
	}
	check([]string{"main"}, true)
	// A branch whose placement another node owns, as a migration leaves its
	// source, still fails the runtime's authority.
	place(cluster.PlacementRecord{
		FamilyID: "base", BranchID: "f1", PhysicalContainer: "fork-tx", PhysicalBranch: "f1",
		OwnerNode: "node-b", OwnerIncarnation: "inc-b", State: cluster.PlacementRunning,
	})
	check([]string{"main", "f1"}, false)
	// So does one a placement names only as its physical branch.
	delete(state.Placements, "base\x00f1")
	place(cluster.PlacementRecord{
		FamilyID: "base", BranchID: "moved", PhysicalContainer: "base", PhysicalBranch: "f1",
		OwnerNode: "node-b", OwnerIncarnation: "inc-b", State: cluster.PlacementRunning,
	})
	check([]string{"main", "f1"}, false)
}

func TestRuntimeFamiliesContainToleratesConcurrentEviction(t *testing.T) {
	families := []Family{{ID: "other", Branches: []Branch{{ID: "main"}}}, {
		ID: "family", Branches: []Branch{{ID: "main"}, {ID: "child"}},
	}}
	for _, test := range []struct {
		family string
		branch string
		want   bool
	}{
		{"family", "", true},
		{"family", "child", true},
		{"family", "gone", false},
		{"gone", "", false},
	} {
		if got := runtimeFamiliesContain(families, test.family, test.branch); got != test.want {
			t.Errorf("runtimeFamiliesContain(%q, %q)=%t, want %t", test.family, test.branch, got, test.want)
		}
	}
}

// A branch of a remote fork's runtime, apart from its family, has the
// placement of the family that names the runtime and branch as its physical
// ones: looked up by the runtime's ID alone, it had none, and a fence of a
// revoked grant destroyed the runtime.
func TestBranchPlacementOfAPhysicalRuntime(t *testing.T) {
	child := cluster.PlacementRecord{
		FamilyID: "family", BranchID: "child", PhysicalContainer: "fork-tx", PhysicalBranch: "child",
		OwnerNode: "node-a", State: cluster.PlacementRunning,
	}
	lookup := func(family, branch string) (*cluster.PlacementRecord, error) {
		switch {
		case family == "family" && branch == "child":
			record := child
			return &record, nil
		case family == "family" && branch == "main":
			return &cluster.PlacementRecord{FamilyID: "family", BranchID: "main"}, nil
		}
		return nil, os.ErrNotExist
	}
	logical := &cluster.AuthorityState{Placements: map[string]cluster.PlacementRecord{"child": child}}
	if placement, err := branchPlacementOf(lookup, nil, "family", "main"); err != nil || placement.BranchID != "main" {
		t.Fatalf("the family's own branch: placement=%+v err=%v", placement, err)
	}
	if placement, err := branchPlacementOf(lookup, logical, "fork-tx", "child"); err != nil || placement.BranchID != "child" || placement.PhysicalContainer != "fork-tx" {
		t.Fatalf("a physical runtime's branch: placement=%+v err=%v", placement, err)
	}
	if _, err := branchPlacementOf(lookup, nil, "fork-tx", "child"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("without its family's placements, err=%v, want ErrNotExist", err)
	}
	if _, err := branchPlacementOf(lookup, logical, "fork-tx", "other"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a branch no placement names, err=%v, want ErrNotExist", err)
	}
}

func TestProvisionalTargetAuthorization(t *testing.T) {
	info := ttcbundle.ContainerInfo{
		ID: "family-id", Name: "family",
		DistributedForkImports: map[string]ttcbundle.DistributedForkImport{
			"tx-fork": {BranchID: "child", TargetNode: "node-b"},
		},
	}
	tx := &cluster.Transaction{
		Identity: cluster.ForkIdentity{
			TransactionID: "tx-fork", TargetNodeID: "node-b",
			TargetContainer: "family", TargetVisibleBranch: "child",
		},
		State: cluster.TransactionTargetRestoring, TargetIncarnation: "inc-b",
	}
	load := func(id string) (*cluster.Transaction, error) {
		if id != "tx-fork" {
			return nil, os.ErrNotExist
		}
		copy := *tx
		return &copy, nil
	}
	if !provisionalTargetAuthorized(info, "child", "node-b", "inc-b", load) {
		t.Fatal("current target transaction did not authorize its provisional runtime")
	}
	visible := info
	visible.DistributedForkImports = nil
	visible.Branches = []ttcbundle.BranchInfo{{
		ID: "child", NodeID: "node-b", State: "running", DistributedForkTransactionID: "tx-fork",
	}}
	if !provisionalTargetAuthorized(visible, "child", "node-b", "inc-b", load) {
		t.Fatal("visible target transaction did not authorize pre-placement runtime")
	}
	tx.State = cluster.TransactionPublished
	if !provisionalTargetAuthorized(info, "child", "node-b", "inc-b", load) {
		t.Fatal("published but unactivated migration target lost its provisional grant")
	}
	// A target made in a runtime of its own, whose record names its family.
	physical := visible
	physical.ID, physical.Name, physical.DistributedFamilyID = "fork-tx", "fork-tx", "family"
	physical.DistributedForkTransactionID, physical.DistributedForkNodeID = "tx-fork", "node-b"
	physical.Branches = []ttcbundle.BranchInfo{{ID: "child", NodeID: "node-b", State: "running"}}
	if !provisionalTargetAuthorized(physical, "child", "node-b", "inc-b", load) {
		t.Fatal("a target in a runtime of its own lost its provisional grant")
	}
	tx.State = cluster.TransactionTargetRestoring

	for _, test := range []struct {
		name   string
		mutate func(*cluster.Transaction)
	}{
		{"wrong incarnation", func(tx *cluster.Transaction) { tx.TargetIncarnation = "old" }},
		{"wrong node", func(tx *cluster.Transaction) { tx.Identity.TargetNodeID = "node-c" }},
		{"wrong branch", func(tx *cluster.Transaction) { tx.Identity.TargetVisibleBranch = "other" }},
		{"wrong family", func(tx *cluster.Transaction) { tx.Identity.TargetContainer = "other" }},
		{"canceled", func(tx *cluster.Transaction) { tx.State = cluster.TransactionCanceled }},
		{"activated without placement", func(tx *cluster.Transaction) {
			tx.State = cluster.TransactionPublished
			tx.Activated = true
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			copy := *tx
			test.mutate(&copy)
			if provisionalTargetAuthorized(info, "child", "node-b", "inc-b", func(string) (*cluster.Transaction, error) { return &copy, nil }) {
				t.Fatal("invalid transaction authorized provisional runtime")
			}
		})
	}
}

func TestLeaseGuardianFencesMatchingRuntimeRoot(t *testing.T) {
	runtimeRoot := filepath.Join(t.TempDir(), "runtime")
	// Use only shell builtins so the synthetic Sentry never has a transient
	// child that inherits the identifying --root argument between discovery
	// and fencing.
	command := exec.Command("bash", "-c", "exec -a 'ttc-sentry[guardian-test]' bash -c 'while :; do read -t 1 || :; done' -- --root="+runtimeRoot)
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = command.Process.Signal(syscall.SIGCONT)
		_ = command.Process.Kill()
		_ = command.Wait()
	}()
	localRoot := t.TempDir()
	deadline := time.Now().Add(time.Second)
	for {
		processes, err := sentryProcessesForRuntimeRoot(runtimeRoot)
		if err != nil {
			t.Fatal(err)
		}
		if len(processes) == 1 && processes[0].PID == command.Process.Pid {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("guardian did not discover process %d: %+v", command.Process.Pid, processes)
		}
		time.Sleep(time.Millisecond)
	}
	if err := fenceElasticRuntimeRoot(localRoot, runtimeRoot, "node-a", "incarnation-a"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(elasticFencePath(localRoot))
	if err != nil {
		t.Fatal(err)
	}
	var record elasticFenceRecord
	if err := json.Unmarshal(data, &record); err != nil || len(record.Processes) != 1 || record.Processes[0].PID != command.Process.Pid {
		t.Fatalf("bad guardian fence record: %+v err=%v", record, err)
	}
	deadline = time.Now().Add(time.Second)
	for {
		state, err := processState(command.Process.Pid)
		if err != nil {
			t.Fatal(err)
		}
		if state == 'T' {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("guardian target was not stopped: state %c", state)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestTerminateRetiredElasticRuntimeRoot(t *testing.T) {
	runtimeRoot := filepath.Join(t.TempDir(), "runtime")
	otherRoot := filepath.Join(t.TempDir(), "runtime")
	start := func(name, root string) *exec.Cmd {
		command := exec.Command("bash", "-c", "exec -a '"+name+"' bash -c 'while :; do read -t 1 || :; done' -- --root="+root)
		if err := command.Start(); err != nil {
			t.Fatal(err)
		}
		return command
	}
	sentry := start("ttc-sentry[retired-test]", runtimeRoot)
	gofer := start("runsc-gofer", runtimeRoot)
	unrelated := start("runsc-gofer", otherRoot)
	defer func() {
		for _, command := range []*exec.Cmd{sentry, gofer, unrelated} {
			_ = command.Process.Signal(syscall.SIGCONT)
			_ = command.Process.Kill()
			_ = command.Wait()
		}
	}()
	deadline := time.Now().Add(time.Second)
	for {
		processes, err := elasticProcessesForRuntimeRoot(runtimeRoot, false)
		if err != nil {
			t.Fatal(err)
		}
		if len(processes) == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("retired runtime helpers were not discoverable: %+v", processes)
		}
		time.Sleep(time.Millisecond)
	}
	if err := terminateRetiredElasticRuntimeRoot(runtimeRoot); err != nil {
		t.Fatal(err)
	}
	for _, command := range []*exec.Cmd{sentry, gofer} {
		state, err := processState(command.Process.Pid)
		if err == nil && state != 'Z' {
			t.Fatalf("retired runtime PID %d remains in state %c", command.Process.Pid, state)
		}
	}
	if err := unrelated.Process.Signal(syscall.Signal(0)); err != nil {
		t.Fatalf("unrelated runtime was terminated: %v", err)
	}
}

func TestTransactionPlacementOwnedByIgnoresHistoricalTargetNode(t *testing.T) {
	tx := cluster.Transaction{Identity: cluster.ForkIdentity{
		TargetNodeID:        "node-a",
		SourceContainer:     "family",
		SourceBranch:        "main",
		TargetContainer:     "family",
		TargetBranch:        "physical-child",
		TargetVisibleBranch: "child",
	}}
	state := cluster.NewAuthorityState()
	state.Placements["family@child"] = cluster.PlacementRecord{
		FamilyID: "family", BranchID: "child", OwnerNode: "node-b", OwnerIncarnation: "inc-b", State: cluster.PlacementRunning,
	}
	if transactionPlacementOwnedBy(tx, state, "node-a", "inc-a") {
		t.Fatal("historical transaction target was treated as current placement owner")
	}
	if !transactionPlacementOwnedBy(tx, state, "node-b", "inc-b") {
		t.Fatal("current placement owner was not recognized")
	}
	state.Placements["family@child"] = cluster.PlacementRecord{
		FamilyID: "family", BranchID: "child", State: cluster.PlacementUnplaced,
	}
	if transactionPlacementOwnedBy(tx, state, "node-b", "inc-b") {
		t.Fatal("unplaced branch was treated as a live graph-handoff target")
	}
}

// node rm of a node that the cluster does not have, as one that retired with
// its daemon's stop, says that it does not have it.
func TestRemovingAnUnregisteredNodeSaysSo(t *testing.T) {
	directory, err := cluster.OpenNodeDirectory(filepath.Join(t.TempDir(), "nodes"))
	if err != nil {
		t.Fatal(err)
	}
	b := &runtimeBackend{distributedSource: &distributedSourceRuntime{authority: &cluster.AuthorityCatalog{}, directory: directory}}
	if err := b.removeNode("n3"); err == nil || err.Error() != `cluster node "n3" is not registered` {
		t.Fatalf("removing an unregistered node: %v, want it not registered", err)
	}
}

func TestNodeExecutionGrantsOnlyRequireEnforcementOnRevocation(t *testing.T) {
	state := cluster.NewAuthorityState()
	state.Placements["placed"] = cluster.PlacementRecord{
		FamilyID: "family", BranchID: "main", OwnerNode: "node-a", OwnerIncarnation: "inc-a", State: cluster.PlacementRunning,
	}
	previous := nodeExecutionGrants(state, "node-a", "inc-a")
	if len(previous) != 1 {
		t.Fatalf("initial grants=%v, want one", previous)
	}
	state.Transactions["tx"] = cluster.Transaction{
		Identity:          cluster.ForkIdentity{TargetNodeID: "node-a", SourceContainer: "family", TargetContainer: "family-alias", TargetVisibleBranch: "child"},
		TargetIncarnation: "inc-a", State: cluster.TransactionTargetRestoring,
	}
	added := nodeExecutionGrants(state, "node-a", "inc-a")
	if executionGrantRevoked(previous, added) {
		t.Fatal("grant addition was classified as a revocation")
	}
	// Publication replaces the provisional transaction grant with a placement
	// grant. The user-facing target name differs from the physical family ID,
	// but the represented runtime is unchanged and must not be evicted.
	state.Transactions["tx"] = cluster.Transaction{
		Identity:          cluster.ForkIdentity{TargetNodeID: "node-a", SourceContainer: "family", TargetContainer: "family-alias", TargetVisibleBranch: "child"},
		TargetIncarnation: "inc-a", State: cluster.TransactionPublished, Activated: true,
	}
	state.Placements["child"] = cluster.PlacementRecord{
		FamilyID: "family", BranchID: "child", OwnerNode: "node-a", OwnerIncarnation: "inc-a", State: cluster.PlacementRunning,
	}
	published := nodeExecutionGrants(state, "node-a", "inc-a")
	if executionGrantRevoked(added, published) {
		t.Fatalf("transaction-to-placement handoff was classified as a revocation: before=%v after=%v", added, published)
	}
	delete(state.Placements, "placed")
	revoked := nodeExecutionGrants(state, "node-a", "inc-a")
	if !executionGrantRevoked(published, revoked) {
		t.Fatal("placement removal was not classified as a revocation")
	}
	delete(state.Placements, "child")
	state.Transactions["tx"] = cluster.Transaction{
		Identity:          cluster.ForkIdentity{TargetNodeID: "node-a", SourceContainer: "family", TargetContainer: "family-alias", TargetVisibleBranch: "child"},
		TargetIncarnation: "inc-a", State: cluster.TransactionTargetRestoring,
	}
	provisional := nodeExecutionGrants(state, "node-a", "inc-a")
	state.Transactions["tx"] = cluster.Transaction{
		Identity:          cluster.ForkIdentity{TargetNodeID: "node-a", SourceContainer: "family", TargetContainer: "family-alias", TargetVisibleBranch: "child"},
		TargetIncarnation: "inc-a", State: cluster.TransactionCanceled,
	}
	if !executionGrantRevoked(provisional, nodeExecutionGrants(state, "node-a", "inc-a")) {
		t.Fatal("provisional target cancellation was not classified as a revocation")
	}
}

func TestExecutionRevocationSkipsPausedMigrationProviderCleanup(t *testing.T) {
	const key = "family\x00branch"
	previous := map[string]struct{}{key: {}}
	current := map[string]struct{}{}
	state := cluster.NewAuthorityState()
	state.Transactions["move"] = cluster.Transaction{
		Identity: cluster.ForkIdentity{
			TransactionID: "move", Migration: true,
			SourceNodeID: "node-a", SourceContainer: "family", SourceBranch: "branch",
		},
		SourceIncarnation:  "inc-a",
		OwnershipCommitted: true,
		State:              cluster.TransactionDraining,
	}
	if executionRevocationsRequireImmediateFence(previous, current, state, "node-a", "inc-a") {
		t.Fatal("paused migration provider cleanup required an immediate node fence")
	}
	transaction := state.Transactions["move"]
	transaction.OwnershipCommitted = false
	state.Transactions["move"] = transaction
	if !executionRevocationsRequireImmediateFence(previous, current, state, "node-a", "inc-a") {
		t.Fatal("pre-cutover revocation did not require an immediate node fence")
	}
	transaction.OwnershipCommitted = true
	transaction.SourceIncarnation = "inc-old"
	state.Transactions["move"] = transaction
	if !executionRevocationsRequireImmediateFence(previous, current, state, "node-a", "inc-a") {
		t.Fatal("another incarnation's migration suppressed an immediate node fence")
	}
}

func TestPlacementHasProcessFreePublication(t *testing.T) {
	placement := cluster.PlacementRecord{
		FamilyID: "family", BranchID: "main", Generation: 7,
		OwnerNode: "node-a", OwnerIncarnation: "inc-a", State: cluster.PlacementRunning,
	}
	state := cluster.NewAuthorityState()
	state.Branches["family\x00main"] = cluster.BranchAuthority{
		FamilyID: "family", BranchID: "main", Generation: 7,
		Lifecycle: "dehydrating", PublicationID: "publication-1",
	}
	state.Publications["arbitrary-map-key"] = cluster.PublicationRecord{
		FamilyID: "family", BranchID: "main", BranchGeneration: 7,
		PublicationID: "publication-1", Lifecycle: "dehydrated", State: cluster.PublicationPreparing,
	}
	if !placementHasProcessFreePublication(state, placement) {
		t.Fatal("exact preparing dehydration publication did not authorize a process-free placement")
	}
	publication := state.Publications["arbitrary-map-key"]
	publication.State = cluster.PublicationReady
	state.Publications["arbitrary-map-key"] = publication
	if !placementHasProcessFreePublication(state, placement) {
		t.Fatal("capture-ready dehydration publication did not authorize a process-free placement")
	}
	publication.State = cluster.PublicationCommitted
	state.Publications["arbitrary-map-key"] = publication
	if placementHasProcessFreePublication(state, placement) {
		t.Fatal("committed publication authorized a stale live placement")
	}
	publication.State = cluster.PublicationPreparing
	publication.BranchGeneration++
	state.Publications["arbitrary-map-key"] = publication
	if placementHasProcessFreePublication(state, placement) {
		t.Fatal("another generation's publication authorized the placement")
	}
	publication.BranchGeneration = placement.Generation
	state.Publications["arbitrary-map-key"] = publication
	branch := state.Branches["family\x00main"]
	branch.Corrupted = true
	state.Branches["family\x00main"] = branch
	if placementHasProcessFreePublication(state, placement) {
		t.Fatal("corrupted branch publication authorized the placement")
	}
}

func TestExecutionRevocationAcceptsMigrationCleanupWithCompletedRemoval(t *testing.T) {
	previous := map[string]struct{}{
		"family\x00migrated": {},
		"family\x00removed":  {},
	}
	state := cluster.NewAuthorityState()
	state.Transactions["move"] = cluster.Transaction{
		Identity: cluster.ForkIdentity{
			TransactionID: "move", Migration: true,
			SourceNodeID: "node-a", SourceContainer: "family", SourceBranch: "migrated",
		},
		SourceIncarnation: "inc-a", OwnershipCommitted: true,
	}
	if executionRevocationsRequireImmediateFence(previous, map[string]struct{}{}, state, "node-a", "inc-a") {
		t.Fatal("independently safe migration cleanup and completed removal required a node fence")
	}
}

func TestExecutionRevocationSkipsCompactedMigrationHandoff(t *testing.T) {
	const key = "family\x00branch"
	previous := map[string]struct{}{key: {}}
	state := cluster.NewAuthorityState()
	state.Placements["replacement"] = cluster.PlacementRecord{
		FamilyID: "family", BranchID: "branch",
		OwnerNode: "node-b", OwnerIncarnation: "inc-b",
		State: cluster.PlacementRunning,
	}
	if executionRevocationsRequireImmediateFence(previous, map[string]struct{}{}, state, "node-a", "inc-a") {
		t.Fatal("completed ownership handoff required an immediate source-node fence")
	}
	placement := state.Placements["replacement"]
	placement.State = cluster.PlacementCorrupted
	state.Placements["replacement"] = placement
	if !executionRevocationsRequireImmediateFence(previous, map[string]struct{}{}, state, "node-a", "inc-a") {
		t.Fatal("corrupted replacement placement suppressed an immediate source-node fence")
	}
	delete(state.Placements, "replacement")
	if executionRevocationsRequireImmediateFence(previous, map[string]struct{}{}, state, "node-a", "inc-a") {
		t.Fatal("fully removed branch required an immediate source-node fence")
	}
	state.Branches["orphan"] = cluster.BranchAuthority{FamilyID: "family", BranchID: "branch"}
	if !executionRevocationsRequireImmediateFence(previous, map[string]struct{}{}, state, "node-a", "inc-a") {
		t.Fatal("branch without a placement suppressed an immediate source-node fence")
	}
}

func TestLifecycleCommandOperandsSkipsOptions(t *testing.T) {
	tests := []struct {
		args []string
		want []string
	}{
		{[]string{"restart", "--time", "3", "web@main", "web@child"}, []string{"web@main", "web@child"}},
		{[]string{"restart", "-t=0", "web@main"}, []string{"web@main"}},
		{[]string{"start", "-ai", "web@main"}, []string{"web@main"}},
		{[]string{"rehydrate", "web@main"}, []string{"web@main"}},
	}
	for _, test := range tests {
		got, err := lifecycleCommandOperands(test.args)
		if err != nil {
			t.Fatalf("lifecycleCommandOperands(%v): %v", test.args, err)
		}
		if !slices.Equal(got, test.want) {
			t.Errorf("lifecycleCommandOperands(%v) = %v, want %v", test.args, got, test.want)
		}
	}
}

// In a cluster as on a standalone daemon, a removal of several targets
// reports each that does not exist, and removes the others still: here, none
// exists, and the removal fails having removed nothing.
func TestDistributedFamilyMutationReportsMissingTargets(t *testing.T) {
	root := t.TempDir()
	placements, err := cluster.OpenPlacementStore(filepath.Join(root, "placements"))
	if err != nil {
		t.Fatal(err)
	}
	transactions, err := cluster.OpenStore(filepath.Join(root, "transactions"))
	if err != nil {
		t.Fatal(err)
	}
	server := &daemonServer{
		dataRoot: root, clusterPlacements: placements, clusterStore: transactions,
		clusterCapabilities: &cluster.Capabilities{NodeID: "node-a"},
	}
	handled, status, stdout, stderr, err := server.executeDistributedFamilyMutation(daemonRequest{Args: []string{"rm", "gone", "lost@main"}}, nil)
	if err != nil || !handled || status != 1 {
		t.Fatalf("handled=%t status=%d err=%v, want a handled failure", handled, status, err)
	}
	if len(stdout) != 0 {
		t.Errorf("stdout=%q, want nothing removed", stdout)
	}
	for _, name := range []string{"gone", "lost"} {
		if want := fmt.Sprintf("container %q does not exist", name); strings.Count(string(stderr), want) != 1 {
			t.Errorf("stderr=%q, want one %s", stderr, want)
		}
	}
	// As docker rm --force does, rm --force ignores them without a word.
	handled, status, stdout, stderr, err = server.executeDistributedFamilyMutation(daemonRequest{Args: []string{"rm", "-f", "gone", "/lost/@main"}}, nil)
	if err != nil || !handled || status != 0 || len(stdout) != 0 || len(stderr) != 0 {
		t.Errorf("rm -f: handled=%t status=%d stdout=%q stderr=%q err=%v, want a handled success without a word", handled, status, stdout, stderr, err)
	}
}

// A remote fork into or out of a family is under way until it publishes its
// branch or ends; a migration is not a fork.
func TestForksUnderWay(t *testing.T) {
	families := map[string]struct{}{"family": {}}
	for _, test := range []struct {
		source, target string
		state          cluster.TransactionState
		migration      bool
		want           bool
	}{
		{source: "family", target: "family", state: cluster.TransactionTargetPaused, want: true},
		{source: "family", target: "new", state: cluster.TransactionTargetReserved, want: true},
		{source: "other", target: "family", state: cluster.TransactionSourceCaptured, want: true},
		{source: "family", target: "family", state: cluster.TransactionTargetRestoring, want: true},
		{source: "family", target: "family", state: cluster.TransactionPreparing, want: true},
		{source: "family", target: "family", state: cluster.TransactionPublished},
		{source: "family", target: "family", state: cluster.TransactionDraining},
		{source: "family", target: "family", state: cluster.TransactionIndependent},
		{source: "family", target: "family", state: cluster.TransactionCanceled},
		{source: "family", target: "family", state: cluster.TransactionFailed},
		{source: "family", target: "family", state: cluster.TransactionTargetPaused, migration: true},
		{source: "other", target: "other", state: cluster.TransactionTargetPaused},
	} {
		tx := cluster.Transaction{
			Identity: cluster.ForkIdentity{SourceContainer: test.source, TargetContainer: test.target, Migration: test.migration},
			State:    test.state,
		}
		if got := forksUnderWay([]cluster.Transaction{tx}, families); got != test.want {
			t.Errorf("a fork from %s into %s, %s (migration %t), under way: %t, want %t", test.source, test.target, test.state, test.migration, got, test.want)
		}
	}
}

// A removal of a whole family waits for the remote forks of the family under
// way as it begins to publish their branches, and is planned with them.
// Planned while a fork was under way, it took the family's other branches and
// failed, "family ... still has placement for branch", and left the family
// with the fork's branch alone. A removal of a branch, or of another family,
// waits for no fork, and none waits longer than its bound.
func TestFamilyRemovalWaitsForForksUnderWay(t *testing.T) {
	original := familyForkSettleWait
	t.Cleanup(func() { familyForkSettleWait = original })
	familyForkSettleWait = 10 * time.Second
	root := t.TempDir()
	containerDir := filepath.Join(root, "containers", "family")
	info := ttcbundle.ContainerInfo{ID: "family", Name: "web", BundleDir: filepath.Join(containerDir, "bundle")}
	if err := os.MkdirAll(info.BundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(info.BundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), info); err != nil {
		t.Fatal(err)
	}
	const (
		fork  = "fork-0123456789abcdef0123456789abcdef"
		other = "fork-1123456789abcdef0123456789abcdef"
	)
	underWay := func(id, family string) cluster.Transaction {
		return cluster.Transaction{
			Identity: cluster.ForkIdentity{TransactionID: id, SourceNodeID: "node-a", TargetNodeID: "node-b", SourceContainer: family, SourceBranch: "main", TargetContainer: family, TargetBranch: id},
			State:    cluster.TransactionTargetPaused, Revision: 5,
		}
	}
	transactions := &memoryTransactionCatalog{records: map[string]cluster.Transaction{fork: underWay(fork, "family"), other: underWay(other, "elsewhere")}}
	server := &daemonServer{dataRoot: root, clusterStore: transactions}
	store := ttcbundle.Store{Root: root}
	stateOf := func(listed []cluster.Transaction, id string) cluster.TransactionState {
		for _, tx := range listed {
			if tx.Identity.TransactionID == id {
				return tx.State
			}
		}
		return ""
	}
	listed, _, err := server.familyMutationTransactions()
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(100 * time.Millisecond)
		_, _ = transactions.Advance(fork, 5, cluster.TransactionPublished, "", time.Now())
	}()
	start := time.Now()
	got, _, err := server.awaitForksOfRemovedFamilies(store, []string{"/web/"}, listed, nil)
	if err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed < 100*time.Millisecond || elapsed > 5*time.Second {
		t.Errorf("the removal was planned %v in, want once the fork published, 100 ms in", elapsed)
	}
	if state := stateOf(got, fork); state != cluster.TransactionPublished {
		t.Errorf("the removal was planned with the fork %s", state)
	}

	transactions.mu.Lock()
	transactions.records[fork] = underWay(fork, "family")
	transactions.mu.Unlock()
	if listed, _, err = server.familyMutationTransactions(); err != nil {
		t.Fatal(err)
	}
	start = time.Now()
	if _, _, err := server.awaitForksOfRemovedFamilies(store, []string{"web@main", "nosuch"}, listed, nil); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("a removal of a branch, and one of another family, waited %v for a fork", elapsed)
	}
	familyForkSettleWait = 200 * time.Millisecond
	start = time.Now()
	got, _, err = server.awaitForksOfRemovedFamilies(store, []string{"web"}, listed, nil)
	if err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed < 200*time.Millisecond || elapsed > 5*time.Second {
		t.Errorf("a removal waited %v for a fork that does not publish, want 200 ms", elapsed)
	}
	if state := stateOf(got, fork); state != cluster.TransactionTargetPaused {
		t.Errorf("the removal was planned with the fork %s, want it as it was", state)
	}
}

// A removal of a whole family removes too the branches that remote forks of
// the family published as it removed the others, which it had not planned
// to, once the forks under way have published them, by a pass of its own:
// it left the family with such a branch, and failed, "family ... still has
// placement for branch". A removal of a family's last branch leaves the
// family to them, and its local cleanups and finalizer, which failed so too,
// do not run. A removal of branches removes those alone.
func TestRemovalSettlesFamiliesForkedMeanwhile(t *testing.T) {
	const fork = "fork-0123456789abcdef0123456789abcdef"
	for _, test := range []struct {
		name string
		// branches has the family's branches as the removal begins: main
		// and b1 if none.
		branches []string
		args     []string
		// forked is how the fork goes as the removal removes the
		// branches it planned to: "published" has its branch published
		// then, and "under way" 100 ms after.
		forked string
		sent   []string
		status int
		stdout string
		stderr string
	}{
		{name: "published", args: []string{"rm", "-f", "web"}, forked: "published", sent: []string{
			"rm -f web@main web@b1", "rm -f family@c",
			"_reclaim-removed-family-local family family fork-c", "_remove-family-record family",
			"_reclaim-removed-family-local family family", "_remove-family-record family",
		}, stdout: "web\n"},
		{name: "under way", args: []string{"rm", "-f", "-v", "web"}, forked: "under way", sent: []string{
			"rm -f web@main web@b1", "rm -f family@c",
			"_reclaim-removed-family-local family family fork-c", "_remove-family-record --volumes family",
			"_reclaim-removed-family-local family family", "_remove-family-record --volumes family",
		}, stdout: "web\n"},
		// The family twice, by its name and its ID, is swept once.
		{name: "failing", args: []string{"rm", "-f", "web", "family"}, forked: "published", sent: []string{
			"rm -f web@main web@b1 family@main family@b1", "rm -f family@c",
		}, status: 3, stderr: "c failed\n"},
		{name: "branches", args: []string{"rm", "-f", "web@main", "web@b1"}, forked: "published", sent: []string{
			"rm -f web@main web@b1",
		}, stdout: "web@main\nweb@b1\n"},
		{name: "none", args: []string{"rm", "-f", "web"}, sent: []string{
			"rm -f web@main web@b1", "_reclaim-removed-family-local family family", "_remove-family-record family",
		}, stdout: "web\n"},
		{name: "last branch, published", branches: []string{"main"}, args: []string{"rm", "-f", "web@main"}, forked: "published",
			sent: []string{"rm -f web@main"}, stdout: "web@main\n"},
		{name: "last branch, under way", branches: []string{"main"}, args: []string{"rm", "-f", "web@main"}, forked: "under way",
			sent: []string{"rm -f web@main"}, stdout: "web@main\n"},
		{name: "last branch", branches: []string{"main"}, args: []string{"rm", "-f", "web@main"}, sent: []string{
			"rm -f web@main", "_reclaim-removed-family-local family family", "_remove-family-record family",
		}, stdout: "web@main\n"},
		// The family removed whole too is swept, and its cleanups run.
		{name: "last branch and family", branches: []string{"main"}, args: []string{"rm", "-f", "web@main", "web"}, forked: "published", sent: []string{
			"rm -f web@main web@main", "rm -f family@c",
			"_reclaim-removed-family-local family family fork-c", "_remove-family-record family",
			"_reclaim-removed-family-local family family", "_remove-family-record family", "_remove-family-record family",
		}, stdout: "web@main\nweb\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			writeRecord := func(info ttcbundle.ContainerInfo) {
				containerDir := filepath.Join(root, "containers", info.ID)
				info.BundleDir = filepath.Join(containerDir, "bundle")
				if err := os.MkdirAll(info.BundleDir, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(info.BundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
					t.Fatal(err)
				}
				if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), info); err != nil {
					t.Fatal(err)
				}
			}
			writeRecord(ttcbundle.ContainerInfo{ID: "family", Name: "web", NodeID: "node-a"})
			placements, err := cluster.OpenPlacementStore(filepath.Join(root, "placements"))
			if err != nil {
				t.Fatal(err)
			}
			place := func(branch, physical string) {
				if _, err := placements.Create(cluster.PlacementRecord{
					FamilyID: "family", FamilyName: "web", BranchID: branch, PhysicalContainer: physical, PhysicalBranch: branch,
					OwnerNode: "node-a", OwnerIncarnation: "boot-node-a", State: cluster.PlacementRunning,
				}, time.Now()); err != nil {
					t.Error(err)
				}
			}
			unplace := func(branch string) {
				record, err := placements.Lookup("family", branch)
				if err == nil {
					err = placements.Remove("family", branch, record.Generation)
				}
				if err != nil {
					t.Error(err)
				}
			}
			branches := test.branches
			if branches == nil {
				branches = []string{"main", "b1"}
			}
			for _, branch := range branches {
				place(branch, "family")
			}
			directory, err := cluster.OpenNodeDirectory(filepath.Join(root, "nodes"))
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			node, err := directory.Register(testElasticCapacityRecord("node-a", 0, 1<<60), now, time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			if node, err = directory.Transition(node.NodeID, node.Incarnation, cluster.NodeReady, now, time.Minute); err != nil {
				t.Fatal(err)
			}
			transactions := &memoryTransactionCatalog{records: map[string]cluster.Transaction{}}
			var failures map[string]nodeDaemonFailure
			if test.status != 0 {
				failures = map[string]nodeDaemonFailure{"rm -f family@c": {status: test.status, stderr: test.stderr}}
			}
			daemon := startRecordingNodeDaemon(t, failures)
			// The fork's branch goes into a runtime of its own.
			publish := func() {
				writeRecord(ttcbundle.ContainerInfo{ID: "fork-c", Name: "fork-c", DistributedFamilyID: "family", NodeID: "node-a"})
				place("c", "fork-c")
			}
			// forking has the fork that publishes after the removal removed
			// the branches it planned to.
			var forking sync.WaitGroup
			var mu sync.Mutex
			var requestIDs []string
			daemon.onCommand(func(command, requestID string) {
				mu.Lock()
				requestIDs = append(requestIDs, requestID)
				mu.Unlock()
				switch {
				case strings.HasPrefix(command, "rm -f web@"):
					for _, branch := range branches {
						unplace(branch)
					}
					switch test.forked {
					case "published":
						publish()
					case "under way":
						// The family's runtime went whole, with its record,
						// its last branch removed before the fork published.
						if err := os.RemoveAll(filepath.Join(root, "containers", "family")); err != nil {
							t.Error(err)
						}
						transactions.mu.Lock()
						transactions.records[fork] = cluster.Transaction{
							Identity: cluster.ForkIdentity{TransactionID: fork, SourceNodeID: "node-a", TargetNodeID: "node-a", SourceContainer: "family", SourceBranch: "main", TargetContainer: "family", TargetBranch: "c"},
							State:    cluster.TransactionTargetPaused, Revision: 5,
						}
						transactions.mu.Unlock()
						forking.Add(1)
						go func() {
							defer forking.Done()
							time.Sleep(100 * time.Millisecond)
							publish()
							if _, err := transactions.Advance(fork, 5, cluster.TransactionPublished, "", time.Now()); err != nil {
								t.Error(err)
							}
						}()
					}
				case command == "rm -f family@c" && test.status == 0:
					unplace("c")
				}
			})
			server := &daemonServer{
				dataRoot: root, socket: daemon.socket, clusterPlacements: placements, clusterStore: transactions,
				clusterDirectory: directory, clusterCapabilities: &node.Capabilities,
			}
			handled, status, stdout, stderr, err := server.executeDistributedFamilyMutation(daemonRequest{Args: test.args, RequestID: "request"}, nil)
			forking.Wait()
			if err != nil || !handled || status != test.status || string(stdout) != test.stdout || string(stderr) != test.stderr {
				t.Errorf("handled=%t status=%d stdout=%q stderr=%q err=%v, want status %d stdout %q stderr %q", handled, status, stdout, stderr, err, test.status, test.stdout, test.stderr)
			}
			if sent := daemon.take(); !slices.Equal(sent, test.sent) {
				t.Errorf("the node was sent %q, want %q", sent, test.sent)
			}
			// Each command has a request ID of its own, the sweep's too.
			if distinct := len(slices.Compact(slices.Sorted(slices.Values(requestIDs)))); distinct != len(requestIDs) {
				t.Errorf("the node was sent %d commands under %d request IDs", len(requestIDs), distinct)
			}
		})
	}
}

// A child of a family's mutation that its routing or its node refused, having
// done nothing, for a target a removal took is the child without the target,
// which goes again if it names others.
func TestChildTargetTaken(t *testing.T) {
	refusal := func(branch string) string { return "ttcd: branch " + branch + " does not exist\n" }
	unplaced := func(container, branch string) error {
		return &branchNotPlacedError{branch: selector{container: container, branch: branch}}
	}
	for _, test := range []struct {
		name   string
		args   []string
		status int
		stderr string
		err    error
		target string
		rest   []string
	}{
		{name: "done", args: []string{"stop", "web@b1"}},
		{name: "node, first", args: []string{"rm", "-f", "web@b1", "web@b2", "web@main"}, status: 1, stderr: refusal("web@b1"),
			target: "web@b1", rest: []string{"rm", "-f", "web@b2", "web@main"}},
		{name: "node, last", args: []string{"stop", "-t", "1", "web@b1", "web@main"}, status: 1, stderr: refusal("web@main"),
			target: "web@main", rest: []string{"stop", "-t", "1", "web@b1"}},
		{name: "node, only", args: []string{"dehydrate", "web@b1"}, status: 1, stderr: refusal("web@b1"), target: "web@b1"},
		{name: "routing, middle", args: []string{"rm", "-f", "web@b1", "web@b2", "web@main"}, status: 1, err: unplaced("web", "b2"),
			target: "web@b2", rest: []string{"rm", "-f", "web@b1", "web@main"}},
		{name: "routing, only", args: []string{"stop", "web@b1"}, status: 1, err: unplaced("web", "b1"), target: "web@b1"},
		// What the node or the routing refused is another branch, or for
		// another reason, or the command did something.
		{name: "node, another branch", args: []string{"stop", "web@b1"}, status: 1, stderr: refusal("web@b2")},
		{name: "routing, another branch", args: []string{"stop", "web@b1"}, status: 1, err: unplaced("web", "b2")},
		{name: "node, another status", args: []string{"stop", "web@b1"}, status: 2, stderr: refusal("web@b1")},
		{name: "node, more said", args: []string{"stop", "web@b1"}, status: 1, stderr: "web@b1\n" + refusal("web@b1")},
		{name: "command", args: []string{"stop", "web@b1"}, status: 1, stderr: "ttc: branch web@b1 does not exist\n"},
		{name: "stale", args: []string{"stop", "web@b1"}, status: 1, stderr: "ttcd: stale routed command: branch web@b1 is unplaced\n"},
		{name: "error", args: []string{"stop", "web@b1"}, status: 1, err: errors.New("branch web@b1 does not exist")},
		{name: "no target", args: []string{"_remove-family-record", "family"}, status: 1, stderr: refusal("family")},
	} {
		t.Run(test.name, func(t *testing.T) {
			target, rest := childTargetTaken(test.args, test.status, test.stderr, test.err)
			if target != test.target || !slices.Equal(rest, test.rest) || (rest == nil) != (test.rest == nil) {
				t.Errorf("childTargetTaken(%q) = (%q, %q), want (%q, %q)", test.args, target, rest, test.target, test.rest)
			}
		})
	}
	if err := unplaced("web", "b1"); err.Error() != "branch web@b1 does not exist" || errors.Is(err, os.ErrNotExist) {
		t.Errorf("the routing's refusal is %q, os.ErrNotExist %t; want it as before", err, errors.Is(err, os.ErrNotExist))
	}
}

// A family's stop, dehydration or removal that a removal raced skips the
// branches the removal took after it planned them, which a node refused it as
// branches that do not exist, or its routing found gone: it failed in their
// names. One all of whose branches went so is refused as a family that does
// not exist, or, forced, removed silently, as when the removal came first. A
// stop or a dehydration skips a remote fork that the removal canceled as the
// command ran on it, destroying the fork's runtime under it.
func TestFamilyMutationSkipsTheBranchesARemovalTook(t *testing.T) {
	const forkID = "fork-0123456789abcdef0123456789abcdef"
	forkGone := "ttc: releasing stopped execution state for web@b1: container \"" + forkID + "\" does not exist\n"
	for _, test := range []struct {
		name string
		args []string
		// all has the removal that races the command take every branch, and
		// leave the family's record; otherwise it takes b1 alone.
		all bool
		// corrupted has the family a corrupted branch, b2, too, which only
		// rm removes, and the racing removal leaves.
		corrupted bool
		// moved has a listing of the family's placements, as the routing of
		// a command of several of its branches reads them, place b1 on
		// node-b: a stop of b1 and main is stopped a branch at a time.
		moved bool
		// fork has b1 a remote fork, whose transaction the command racing
		// this one leaves in this state, as it destroys the fork's runtime
		// under this one, which fails: canceled, the removal's cancel of the
		// fork. b1's placement stays.
		fork cluster.TransactionState
		// fails has the node's removal fail, having removed its branches.
		fails bool
		// admitted has the removal take b1 as the command, admitted, runs on
		// it, which fails in the node's words.
		admitted bool
		// takes has the node's removal, admitted, fail for the branches
		// another removal took as it ran, b1, or "all", which it refuses as
		// ones that do not exist, having removed the others; kept leaves b1
		// placed.
		takes  string
		kept   bool
		sent   []string
		status int
		stdout string
		stderr string
	}{
		{name: "stop", args: []string{"stop", "-t", "1", "web"}, sent: []string{"stop -t 1 web@b1 web@main", "stop -t 1 web@main"}, stdout: "web\n"},
		{name: "dehydration", args: []string{"dehydrate", "web"}, sent: []string{"dehydrate web@b1", "dehydrate web@main"}, stdout: "web\n"},
		{name: "forced removal", args: []string{"rm", "-f", "web"}, sent: []string{
			"rm -f web@main web@b1", "rm -f web@main", "_reclaim-removed-family-local family family", "_remove-family-record family",
		}, stdout: "web\n"},
		{name: "stop of a branch", args: []string{"stop", "web@b1", "web@main"}, sent: []string{"stop web@b1 web@main", "stop web@main"},
			status: 1, stdout: "web@main\n", stderr: "ttc: branch web@b1 does not exist\n"},
		{name: "stop of branches that span nodes", args: []string{"stop", "web@b1", "web@main"}, moved: true, sent: []string{"stop web@b1", "stop web@main"},
			status: 1, stdout: "web@main\n", stderr: "ttc: branch web@b1 does not exist\n"},
		{name: "stop, every branch", args: []string{"stop", "web"}, all: true, sent: []string{"stop web@b1 web@main"},
			status: 1, stderr: "ttc: container \"web\" does not exist\n"},
		{name: "removal, every branch", args: []string{"rm", "web"}, all: true, sent: []string{
			"rm web@main web@b1", "_reclaim-removed-family-local family family", "_remove-family-record family",
		}, status: 1, stderr: "ttc: container \"web\" does not exist\n"},
		// A family named with slashes around it, as docker rm's operands
		// may be, has its branches named without them.
		{name: "removal by a name in slashes, every branch", args: []string{"rm", "/web/"}, all: true, sent: []string{
			"rm web@main web@b1", "_reclaim-removed-family-local family family", "_remove-family-record family",
		}, status: 1, stderr: "ttc: container \"web\" does not exist\n"},
		{name: "removal of a branch by a name in slashes", args: []string{"rm", "/web/@b1"}, sent: []string{"rm web@b1"},
			status: 1, stderr: "ttc: branch web@b1 does not exist\n"},
		{name: "forced removal, every branch", args: []string{"rm", "-f", "web"}, all: true, sent: []string{
			"rm -f web@main web@b1", "_reclaim-removed-family-local family family", "_remove-family-record family",
		}},
		// The removal of the family's corrupted branch is the command's.
		{name: "removal, every branch but a corrupted one", args: []string{"rm", "web"}, all: true, corrupted: true, sent: []string{
			"_remove-corrupted-branch family@b2", "rm web@main web@b1", "_reclaim-removed-family-local family family", "_remove-family-record family",
		}, stdout: "web\n"},
		{name: "stop, a remote fork canceled under it", args: []string{"stop", "-t", "1", "web"}, fork: cluster.TransactionCanceled,
			sent: []string{"stop -t 1 web@b1 web@main", "stop -t 1 web@main"}, stdout: "web\n"},
		{name: "dehydration, a remote fork canceled under it", args: []string{"dehydrate", "web"}, fork: cluster.TransactionCanceled,
			sent: []string{"dehydrate web@b1", "dehydrate web@main"}, stdout: "web\n"},
		{name: "stop of a remote fork canceled under it", args: []string{"stop", "web@b1"}, fork: cluster.TransactionCanceled,
			sent: []string{"stop web@b1"}, status: 1, stderr: "ttc: branch web@b1 does not exist\n"},
		// A fork's stop that fails otherwise fails the command.
		{name: "stop, a remote fork failing", args: []string{"stop", "-t", "1", "web"}, fork: cluster.TransactionPublished,
			sent: []string{"stop -t 1 web@b1 web@main"}, status: 1, stderr: forkGone},
		{name: "stop, a branch removed as it ran", args: []string{"stop", "-t", "1", "web"}, admitted: true,
			sent: []string{"stop -t 1 web@b1 web@main", "stop -t 1 web@main"}, stdout: "web\n"},
		// A removal that another removal took a branch from as it ran
		// removed the others; one it took every branch from is refused as
		// a family that does not exist, once.
		{name: "removal, a branch taken as it ran", args: []string{"rm", "/web/"}, takes: "b1", sent: []string{
			"rm web@main web@b1", "_reclaim-removed-family-local family family", "_remove-family-record family",
		}, stdout: "/web/\n"},
		{name: "removal, every branch taken as it ran", args: []string{"rm", "/web/"}, takes: "all", sent: []string{
			"rm web@main web@b1", "_reclaim-removed-family-local family family", "_remove-family-record family",
		}, status: 1, stderr: "ttc: container \"web\" does not exist\n"},
		{name: "removal, a branch refused that is placed", args: []string{"rm", "/web/"}, takes: "b1", kept: true,
			sent: []string{"rm web@main web@b1"}, status: 1, stderr: "ttc: branch \"b1\" does not exist\n"},
		// A removal's children remove placements themselves: one that fails,
		// having removed its branches, fails the command.
		{name: "removal failing, its branches removed", args: []string{"rm", "-f", "web"}, fails: true,
			sent: []string{"rm -f web@main web@b1"}, status: 1, stderr: "ttc: reconciling snapshot providers: boom\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			containerDir := filepath.Join(root, "containers", "family")
			info := ttcbundle.ContainerInfo{ID: "family", Name: "web", NodeID: "node-a", BundleDir: filepath.Join(containerDir, "bundle")}
			if err := os.MkdirAll(info.BundleDir, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(info.BundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), info); err != nil {
				t.Fatal(err)
			}
			placements, err := cluster.OpenPlacementStore(filepath.Join(root, "placements"))
			if err != nil {
				t.Fatal(err)
			}
			transactions := &memoryTransactionCatalog{records: map[string]cluster.Transaction{}}
			for _, branch := range []string{"main", "b1"} {
				record := cluster.PlacementRecord{
					FamilyID: "family", FamilyName: "web", BranchID: branch, PhysicalContainer: "family", PhysicalBranch: branch,
					OwnerNode: "node-a", OwnerIncarnation: "boot-node-a", State: cluster.PlacementRunning,
				}
				if branch == "b1" && test.fork != "" {
					// A published remote fork names no operation in its
					// placement, but the runtime of its own, which its
					// transaction names.
					record.PhysicalContainer = forkID
					transactions.records[forkID] = cluster.Transaction{
						Identity: cluster.ForkIdentity{
							TransactionID: forkID, SourceNodeID: "node-a", TargetNodeID: "node-a", SourceContainer: "other", SourceBranch: "main",
							TargetContainer: "family", TargetBranch: "b1", TargetVisibleBranch: "b1",
						},
						State: cluster.TransactionPublished, Revision: 1,
					}
				}
				if _, err := placements.Create(record, time.Now()); err != nil {
					t.Fatal(err)
				}
			}
			if test.corrupted {
				if _, err := placements.Create(cluster.PlacementRecord{
					FamilyID: "family", FamilyName: "web", BranchID: "b2", State: cluster.PlacementCorrupted,
				}, time.Now()); err != nil {
					t.Fatal(err)
				}
			}
			unplace := func(branch string) bool {
				record, err := placements.Lookup("family", branch)
				if errors.Is(err, os.ErrNotExist) {
					return false
				}
				if err == nil {
					err = placements.Remove("family", branch, record.Generation)
				}
				if err != nil {
					t.Error(err)
				}
				return true
			}
			directory, err := cluster.OpenNodeDirectory(filepath.Join(root, "nodes"))
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			node, err := directory.Register(testElasticCapacityRecord("node-a", 0, 1<<60), now, time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			if node, err = directory.Transition(node.NodeID, node.Incarnation, cluster.NodeReady, now, time.Minute); err != nil {
				t.Fatal(err)
			}
			daemon := startRecordingNodeDaemon(t, nil)
			// The node's daemon admits each child, refusing one that names a
			// branch removed since it was routed, first that the removal took
			// as it reached it; a removal it runs takes its branches.
			raced := false
			// unclaimed has the children that reached the node without a
			// claim of each branch they name, as routing resolved them.
			var unclaimedMu sync.Mutex
			var unclaimed []string
			daemon.answerWith(func(request daemonRequest) (nodeDaemonFailure, bool) {
				var targets []string
				branches := make(map[string]string)
				for _, arg := range request.Args[1:] {
					if selected, ok := routedSelector(arg); ok && strings.Trim(selected.container, "/") == "web" {
						targets = append(targets, arg)
						branches[arg] = selected.branch
					}
				}
				if len(request.PlacementClaims) != len(targets) {
					unclaimedMu.Lock()
					unclaimed = append(unclaimed, strings.Join(request.Args, " "))
					unclaimedMu.Unlock()
				}
				if len(targets) != 0 && !raced && !test.fails && !test.admitted && test.takes == "" {
					raced = true
					if test.fork != "" {
						transactions.mu.Lock()
						tx := transactions.records[forkID]
						tx.State = test.fork
						transactions.records[forkID] = tx
						transactions.mu.Unlock()
					} else {
						if test.all {
							unplace("main")
						}
						unplace("b1")
					}
				}
				for _, target := range targets {
					if _, err := placements.Lookup("family", branches[target]); errors.Is(err, os.ErrNotExist) {
						return nodeDaemonFailure{status: 1, stderr: "ttcd: branch " + target + " does not exist\n"}, true
					}
					if test.fork != "" && branches[target] == "b1" {
						// The command, admitted, finds the fork's runtime
						// gone.
						return nodeDaemonFailure{status: 1, stderr: forkGone}, true
					}
					if test.admitted && branches[target] == "b1" {
						unplace("b1")
						return nodeDaemonFailure{status: 1, stderr: "ttc: coordinating explicit stop of web@b1: branch web@b1 does not exist\n"}, true
					}
				}
				if request.Args[0] == "rm" && test.takes != "" {
					var refused string
					for _, target := range targets {
						if !test.kept || branches[target] != "b1" {
							unplace(branches[target])
						}
						if test.takes == "all" {
							refused += "ttc: container \"web\" does not exist\n"
						} else if branches[target] == test.takes {
							refused += "ttc: branch \"" + test.takes + "\" does not exist\n"
						}
					}
					return nodeDaemonFailure{status: 1, stderr: refused}, true
				}
				if request.Args[0] == "rm" {
					for _, target := range targets {
						unplace(branches[target])
					}
					if test.fails {
						return nodeDaemonFailure{status: 1, stderr: "ttc: reconciling snapshot providers: boom\n"}, true
					}
				}
				if request.Args[0] == "_remove-corrupted-branch" {
					unplace(strings.TrimPrefix(request.Args[1], "family@"))
				}
				return nodeDaemonFailure{}, false
			})
			server := &daemonServer{
				dataRoot: root, socket: daemon.socket, clusterPlacements: placements,
				clusterStore:     transactions,
				clusterDirectory: directory, clusterCapabilities: &node.Capabilities,
			}
			if test.moved {
				server.clusterPlacements = movedPlacements{PlacementCatalog: placements, branch: "b1", node: "node-b"}
			}
			handled, status, stdout, stderr, err := server.executeDistributedFamilyMutation(daemonRequest{Args: test.args, RequestID: "request"}, nil)
			if err != nil || !handled || status != test.status || string(stdout) != test.stdout || string(stderr) != test.stderr {
				t.Errorf("handled=%t status=%d stdout=%q stderr=%q err=%v, want status %d stdout %q stderr %q", handled, status, stdout, stderr, err, test.status, test.stdout, test.stderr)
			}
			if sent := daemon.take(); !slices.Equal(sent, test.sent) {
				t.Errorf("the node was sent %q, want %q", sent, test.sent)
			}
			unclaimedMu.Lock()
			defer unclaimedMu.Unlock()
			if unclaimed != nil {
				t.Errorf("the node was sent %q without a claim of each branch they name", unclaimed)
			}
		})
	}
}

// A removal of a family that nothing records any more, its placements all
// that is left of it, removes them once its record, not seen, could have
// been: forced, it removed nothing and said nothing. Other commands of such a
// family are refused as before, and a family that nothing names does not
// exist.
func TestRemovalOfAFamilyWithoutARecord(t *testing.T) {
	defer func(wait time.Duration) { authorityVisibleRecordWait = wait }(authorityVisibleRecordWait)
	authorityVisibleRecordWait = 100 * time.Millisecond
	removal := []string{"rm web@main web@b1", "_reclaim-removed-family-local family family", "_remove-family-record family"}
	forced := []string{"rm -f web@main web@b1", "_reclaim-removed-family-local family family", "_remove-family-record family"}
	for _, test := range []struct {
		name   string
		args   []string
		sent   []string
		status int
		stdout string
		stderr string
	}{
		{name: "removal", args: []string{"rm", "web"}, sent: removal, stdout: "web\n"},
		{name: "forced removal", args: []string{"rm", "-f", "web"}, sent: forced, stdout: "web\n"},
		{name: "stop", args: []string{"stop", "web"}, status: 1,
			stderr: "ttc: loading authority-visible container \"web\" (family): container \"family\" does not exist\n"},
		{name: "removal of a family nothing names", args: []string{"rm", "db"}, status: 1, stderr: "ttc: container \"db\" does not exist\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			placements, err := cluster.OpenPlacementStore(filepath.Join(root, "placements"))
			if err != nil {
				t.Fatal(err)
			}
			for _, branch := range []string{"main", "b1"} {
				if _, err := placements.Create(cluster.PlacementRecord{FamilyID: "family", FamilyName: "web", BranchID: branch, State: cluster.PlacementUnplaced}, time.Now()); err != nil {
					t.Fatal(err)
				}
			}
			directory, err := cluster.OpenNodeDirectory(filepath.Join(root, "nodes"))
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			node, err := directory.Register(testElasticCapacityRecord("node-a", 0, 1<<60), now, time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			if node, err = directory.Transition(node.NodeID, node.Incarnation, cluster.NodeReady, now, time.Minute); err != nil {
				t.Fatal(err)
			}
			daemon := startRecordingNodeDaemon(t, nil)
			// The node's removal of a branch of the family removes its
			// placement.
			daemon.answerWith(func(request daemonRequest) (nodeDaemonFailure, bool) {
				if request.Args[0] != "rm" {
					return nodeDaemonFailure{}, false
				}
				for _, arg := range request.Args[1:] {
					if selected, ok := routedSelector(arg); ok {
						if record, err := placements.Lookup("family", selected.branch); err == nil {
							if err := placements.Remove("family", selected.branch, record.Generation); err != nil {
								t.Error(err)
							}
						}
					}
				}
				return nodeDaemonFailure{}, false
			})
			server := &daemonServer{
				dataRoot: root, socket: daemon.socket, clusterPlacements: placements,
				clusterStore:     &memoryTransactionCatalog{records: map[string]cluster.Transaction{}},
				clusterDirectory: directory, clusterCapabilities: &node.Capabilities,
			}
			handled, status, stdout, stderr, err := server.executeDistributedFamilyMutation(daemonRequest{Args: test.args, RequestID: "request"}, nil)
			if err != nil || !handled || status != test.status || string(stdout) != test.stdout || string(stderr) != test.stderr {
				t.Errorf("handled=%t status=%d stdout=%q stderr=%q err=%v, want status %d stdout %q stderr %q", handled, status, stdout, stderr, err, test.status, test.stdout, test.stderr)
			}
			if sent := daemon.take(); !slices.Equal(sent, test.sent) {
				t.Errorf("the node was sent %q, want %q", sent, test.sent)
			}
			left, err := placements.ListFamily("family")
			if err != nil {
				t.Fatal(err)
			}
			if kept := len(left) != 0; kept != (test.sent == nil) {
				t.Errorf("the family's placements left: %+v", left)
			}
		})
	}
}

// plannedPlacements is a catalog whose first listing of a family, from which
// a removal of the family plans its children, has branch placed on node; the
// routing of the children reads the family as it is.
type plannedPlacements struct {
	cluster.PlacementCatalog
	branch, node string
	mu           sync.Mutex
	listed       bool
}

func (p *plannedPlacements) ListFamily(family string) ([]cluster.PlacementRecord, error) {
	records, err := p.PlacementCatalog.ListFamily(family)
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.listed {
		p.listed = true
		for i := range records {
			if records[i].BranchID == p.branch {
				records[i].OwnerNode = p.node
			}
		}
	}
	return records, err
}

// A removal of a family sends the removals of its unplaced branches, which
// any node may remove, to the node of its last placed branch, where they
// follow that branch's and are one command with it, which removes the family
// whole; with no branch placed, to the node that coordinates the removal.
func TestRemovalSendsAFamilysUnplacedBranchesWithItsPlacedOnes(t *testing.T) {
	unplaced := func(branch string) cluster.PlacementRecord {
		return cluster.PlacementRecord{FamilyID: "web", FamilyName: "web", BranchID: branch, State: cluster.PlacementUnplaced}
	}
	finalizers := []string{"_reclaim-removed-family-local web web", "_remove-family-record web"}
	for _, test := range []struct {
		name string
		// x is the node that the removal's plan has web@x placed on, if it
		// has it placed, and y has web@y placed on node-a, the node that
		// coordinates; both run there.
		x    string
		y    bool
		sent []string
	}{
		{name: "a branch placed on another node", x: "node-b", sent: append([]string{"rm -f web@x web@main"}, finalizers...)},
		{name: "a branch placed here", x: "node-a", sent: append([]string{"rm -f web@x web@main"}, finalizers...)},
		{name: "branches placed on two nodes", x: "node-b", y: true, sent: append([]string{"rm -f web@x", "rm -f web@y web@main"}, finalizers...)},
		{name: "no branch placed", sent: append([]string{"rm -f web@x web@main"}, finalizers...)},
	} {
		t.Run(test.name, func(t *testing.T) {
			branches := []cluster.PlacementRecord{unplaced("main"), unplaced("x")}
			if test.x != "" {
				branches[1] = runningWebBranch("x")
			}
			if test.y {
				branches = append(branches, runningWebBranch("y"))
			}
			root, store, transactions := newCoordinatedFamilyFixture(t, branches)
			placements := cluster.PlacementCatalog(store)
			if test.x != "" {
				placements = &plannedPlacements{PlacementCatalog: store, branch: "x", node: test.x}
			}
			directory, err := cluster.OpenNodeDirectory(filepath.Join(root, "nodes"))
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			node, err := directory.Register(testElasticCapacityRecord("node-a", 0, 1<<60), now, time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			if node, err = directory.Transition(node.NodeID, node.Incarnation, cluster.NodeReady, now, time.Minute); err != nil {
				t.Fatal(err)
			}
			daemon := startRecordingNodeDaemon(t, nil)
			// The node's removal of a branch of the family removes its
			// placement.
			daemon.answerWith(func(request daemonRequest) (nodeDaemonFailure, bool) {
				if request.Args[0] != "rm" {
					return nodeDaemonFailure{}, false
				}
				for _, arg := range request.Args[1:] {
					if selected, ok := routedSelector(arg); ok {
						if record, err := store.Lookup("web", selected.branch); err == nil {
							if err := store.Remove("web", selected.branch, record.Generation); err != nil {
								t.Error(err)
							}
						}
					}
				}
				return nodeDaemonFailure{}, false
			})
			server := &daemonServer{
				dataRoot: root, socket: daemon.socket, clusterPlacements: placements, clusterStore: transactions,
				clusterDirectory: directory, clusterCapabilities: &node.Capabilities,
			}
			handled, status, stdout, stderr, err := server.executeDistributedFamilyMutation(daemonRequest{Args: []string{"rm", "-f", "web"}, RequestID: "request"}, nil)
			if err != nil || !handled || status != 0 || string(stdout) != "web\n" || len(stderr) != 0 {
				t.Errorf("handled=%t status=%d stdout=%q stderr=%q err=%v, want the family removed", handled, status, stdout, stderr, err)
			}
			if sent := daemon.take(); !slices.Equal(sent, test.sent) {
				t.Errorf("the node was sent %q, want %q", sent, test.sent)
			}
		})
	}
}

// A removal's child that failed only for the targets another removal took as
// it ran, refusing them as ones that do not exist, removed the others, if none
// of its targets is placed any more: they are taken. Any other failure is the
// command's.
func TestRemovalTargetsTaken(t *testing.T) {
	placements, err := cluster.OpenPlacementStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := placements.Create(cluster.PlacementRecord{FamilyID: "family", FamilyName: "web", BranchID: "kept", State: cluster.PlacementUnplaced}, time.Now()); err != nil {
		t.Fatal(err)
	}
	server := &daemonServer{clusterPlacements: placements}
	branches := map[string]familyBranch{
		"web@main": {family: "family", branch: "main"}, "web@b1": {family: "family", branch: "b1"},
		"web@kept": {family: "family", branch: "kept"}, "db@b1": {family: "other", branch: "b1"},
	}
	missing := func(branch string) string { return "ttc: " + noSuchBranchError{branch: branch}.Error() + "\n" }
	familyGone := "ttc: " + (&ttcbundle.NotFoundError{Identifier: "web"}).Error() + "\n"
	for _, test := range []struct {
		name   string
		args   []string
		status int
		stderr string
		err    error
		want   []string
	}{
		{name: "a branch", args: []string{"rm", "web@main", "web@b1"}, status: 1, stderr: missing("b1"), want: []string{"web@b1"}},
		{name: "a branch, forced", args: []string{"rm", "-f", "web@main", "web@b1"}, status: 1, stderr: missing("main"), want: []string{"web@main"}},
		{name: "both branches", args: []string{"rm", "web@main", "web@b1"}, status: 1, stderr: missing("main") + missing("b1"), want: []string{"web@b1", "web@main"}},
		{name: "the family, for both", args: []string{"rm", "web@main", "web@b1"}, status: 1, stderr: familyGone + familyGone, want: []string{"web@b1", "web@main"}},
		// One target failed so: which, the words do not say.
		{name: "the family, for one", args: []string{"rm", "web@main", "web@b1"}, status: 1, stderr: familyGone},
		{name: "a branch of two families", args: []string{"rm", "web@b1", "db@b1"}, status: 1, stderr: missing("b1")},
		{name: "a target placed", args: []string{"rm", "web@kept", "web@b1"}, status: 1, stderr: missing("b1")},
		{name: "another failure", args: []string{"rm", "web@main"}, status: 1, stderr: "ttc: reconciling snapshot providers: boom\n"},
		{name: "another failure beside", args: []string{"rm", "web@main", "web@b1"}, status: 1, stderr: "ttc: boom\n" + missing("b1")},
		{name: "another branch", args: []string{"rm", "web@main"}, status: 1, stderr: missing("b1")},
		{name: "succeeded", args: []string{"rm", "web@main"}, stderr: missing("main")},
		{name: "routing", args: []string{"rm", "web@main"}, status: 1, stderr: missing("main"), err: errors.New("boom")},
		{name: "cut short", args: []string{"rm", "web@main"}, status: 1, stderr: strings.TrimSuffix(missing("main"), "\n")},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := server.removalTargetsTaken(test.args, test.status, test.stderr, test.err, branches)
			slices.Sort(got)
			if !slices.Equal(got, test.want) || (got == nil) != (test.want == nil) {
				t.Errorf("removalTargetsTaken(%q, %d, %q, %v) = %q, want %q", test.args, test.status, test.stderr, test.err, got, test.want)
			}
		})
	}
}

// A command a cluster node coordinates, running it as child commands, is
// journaled under its own request ID, as a standalone daemon's is: the ID is
// known to inspect; sent again under it, the command is answered with its
// first result, which planning it again would not give, or refused by the ID
// if a daemon interrupted in it left it pending; and sent again while it
// runs, it waits for it and is answered with its result.
func TestCoordinatedCommandAnswersItsRequestIDAgain(t *testing.T) {
	root, local := t.TempDir(), t.TempDir()
	placements, err := cluster.OpenPlacementStore(filepath.Join(root, "placements"))
	if err != nil {
		t.Fatal(err)
	}
	transactions, err := cluster.OpenStore(filepath.Join(root, "transactions"))
	if err != nil {
		t.Fatal(err)
	}
	server := &daemonServer{
		dataRoot: root, localRoot: local, clusterPlacements: placements, clusterStore: transactions,
		clusterCapabilities: &cluster.Capabilities{NodeID: "node-a"},
	}
	request := func(args ...string) daemonRequest {
		id, err := newDaemonRequestID()
		if err != nil {
			t.Fatal(err)
		}
		return daemonRequest{Version: daemonAPIVersion, Action: "command", RequestID: id, Args: args}
	}
	// completed journals the result of request as its first run would.
	completed := func(request daemonRequest, stdout string) {
		record, _, err := beginDaemonMutation(local, request)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := completeDaemonMutation(local, record, 0, []byte(stdout), nil); err != nil {
			t.Fatal(err)
		}
	}
	// A removal, and a pause of a family, are journaled as they are
	// answered.
	for _, request := range []daemonRequest{request("rm", "-f", "gone"), request("pause", "gone")} {
		handled, status, stdout, stderr := server.coordinate(request)
		if !handled {
			t.Fatalf("%v was not coordinated", request.Args)
		}
		record, err := inspectDaemonMutation(local, request.RequestID)
		if err != nil {
			t.Fatalf("%v: %v", request.Args, err)
		}
		if record.State != "completed" || record.Status != status || !bytes.Equal(record.Stdout, stdout) || !bytes.Equal(record.Stderr, stderr) {
			t.Errorf("%v: journaled %s status %d %q %q, answered status %d %q %q", request.Args, record.State, record.Status, record.Stdout, record.Stderr, status, stdout, stderr)
		}
	}
	// A kill of two branches of a family on two nodes killed them, and the
	// family has gone since: planned again, the kill would have been routed
	// as a kill of a family that does not exist.
	kill := request("kill", "web@main", "web@b")
	completed(kill, "web@main\nweb@b\n")
	if handled, status, stdout, stderr := server.coordinate(kill); !handled || status != 0 || string(stdout) != "web@main\nweb@b\n" || len(stderr) != 0 {
		t.Errorf("kill again: handled=%t status=%d stdout=%q stderr=%q, want its first result", handled, status, stdout, stderr)
	}
	// A daemon interrupted in a stop, or in a pause of a family, left it
	// pending.
	for _, request := range []daemonRequest{request("stop", "gone"), request("pause", "gone")} {
		if _, _, err := beginDaemonMutation(local, request); err != nil {
			t.Fatal(err)
		}
		want := "ttcd: daemon request " + request.RequestID + " has an indeterminate outcome"
		if handled, status, _, stderr := server.coordinate(request); !handled || status != 1 || !strings.HasPrefix(string(stderr), want) {
			t.Errorf("%v again: handled=%t status=%d stderr=%q, want %q", request.Args, handled, status, stderr, want)
		}
	}
	// A removal sent again while it runs, here held, waits for it.
	removal := request("rm", "-f", "app")
	release := server.coordinating.lock(removal.RequestID)
	answered := make(chan string, 1)
	go func() {
		_, status, stdout, stderr := server.coordinate(removal)
		answered <- fmt.Sprintf("%d %q %q", status, stdout, stderr)
	}()
	select {
	case answer := <-answered:
		t.Fatalf("a removal sent again while it ran was answered at once: %s", answer)
	case <-time.After(100 * time.Millisecond):
	}
	completed(removal, "app\n")
	release()
	if answer, want := <-answered, fmt.Sprintf("0 %q %q", "app\n", ""); answer != want {
		t.Errorf("removal sent again: %s, want its result %s", answer, want)
	}
}

// A family whose record a node does not see yet, as its placements do, is
// awaited until the record comes; but one whose record went, as a removal of
// the family removes it before the placements, is refused as a family that
// does not exist once the placements go too, not after the window a record
// new to the shared root is awaited for.
func TestLoadDistributedFamilyGivesUpOnARemovedFamily(t *testing.T) {
	for _, test := range []struct {
		name string
		// removed has the family's placement removed; otherwise its record
		// is written.
		removed bool
	}{{name: "record comes"}, {name: "placements go", removed: true}} {
		t.Run(test.name, func(t *testing.T) {
			placement := runningWebBranch("main")
			placement.FamilyID, placement.FamilyName, placement.PhysicalContainer = "app", "app", "app"
			root, placements, _ := newCoordinatedFamilyFixture(t, []cluster.PlacementRecord{placement})
			bundleDir := filepath.Join(root, "containers", "app", "bundle")
			go func() {
				time.Sleep(300 * time.Millisecond)
				if test.removed {
					record, err := placements.Lookup("app", "main")
					if err == nil {
						err = placements.Remove("app", "main", record.Generation)
					}
					if err != nil {
						t.Error(err)
					}
					return
				}
				if err := os.MkdirAll(bundleDir, 0700); err != nil {
					t.Error(err)
				}
				if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
					t.Error(err)
				}
				if err := writeCurrentBundleFixture(filepath.Join(root, "containers", "app", "container.json"), ttcbundle.ContainerInfo{ID: "app", Name: "app", BundleDir: bundleDir}); err != nil {
					t.Error(err)
				}
			}()
			start := time.Now()
			info, err := loadDistributedFamily(ttcbundle.Store{Root: root}, placements, "app")
			if elapsed := time.Since(start); elapsed < 250*time.Millisecond || elapsed > 5*time.Second {
				t.Errorf("loadDistributedFamily took %v, want about 300 ms", elapsed)
			}
			if test.removed {
				if !errors.Is(err, os.ErrNotExist) || err.Error() != `container "app" does not exist` {
					t.Errorf("loadDistributedFamily = (%+v, %v), want the family refused as one that does not exist", info, err)
				}
			} else if err != nil || info.ID != "app" {
				t.Errorf("loadDistributedFamily = (%+v, %v), want app's record", info, err)
			}
		})
	}
}

// A family is resolved from its placements as Docker's daemon resolves a
// container: a full ID, then an exact name, then an ID that the identifier is
// the only family's prefix of; and refused in the container store's words if
// no family is, or more than one.
func TestPlacementFamilyResolvesAsDocker(t *testing.T) {
	records := []cluster.PlacementRecord{
		{FamilyID: "c6047aa", FamilyName: "cd5", BranchID: "main"},
		{FamilyID: "c6047aa", FamilyName: "cd5", BranchID: "child"},
		{FamilyID: "d1234bb", FamilyName: "c6", BranchID: "main"},
		{FamilyID: "c6111cc", FamilyName: "web", BranchID: "main"},
		{FamilyID: "e5555dd", FamilyName: "twin", BranchID: "main"},
		{FamilyID: "e6666ee", FamilyName: "twin", BranchID: "main"},
	}
	for identifier, want := range map[string]string{
		"c6047aa": "c6047aa", "cd5": "c6047aa", "/cd5": "c6047aa", "c6": "d1234bb",
		"c60": "c6047aa", "c61": "c6111cc", "d1": "d1234bb", "e5": "e5555dd",
	} {
		got, err := placementFamilyIn(records, identifier)
		if err != nil || got != want {
			t.Errorf("placementFamilyIn(%q) = (%q, %v), want %q", identifier, got, err, want)
		}
	}
	for identifier, want := range map[string]string{
		"zz": `container "zz" does not exist`, "": `container "" does not exist`,
		"c": "multiple IDs found with provided prefix: c", "e": "multiple IDs found with provided prefix: e",
		"twin": `container name "twin" is ambiguous`,
	} {
		got, err := placementFamilyIn(records, identifier)
		if err == nil || err.Error() != want {
			t.Errorf("placementFamilyIn(%q) = (%q, %v), want %q", identifier, got, err, want)
		}
		if notFound := strings.HasSuffix(want, "does not exist"); errors.Is(err, os.ErrNotExist) != notFound {
			t.Errorf("placementFamilyIn(%q) = %v, is os.ErrNotExist %t, want %t", identifier, err, !notFound, notFound)
		}
	}
}

// A removal of a branch reads its family's placements once, to plan it and to
// find the branch, which here does not exist.
func TestDistributedBranchRemovalListsItsFamilyOnce(t *testing.T) {
	root := t.TempDir()
	containerDir := filepath.Join(root, "containers", "web")
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), ttcbundle.ContainerInfo{ID: "web", Name: "web", NodeID: "node-b", BundleDir: bundleDir}); err != nil {
		t.Fatal(err)
	}
	store, err := cluster.OpenPlacementStore(filepath.Join(root, "placements"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Create(cluster.PlacementRecord{
		FamilyID: "web", BranchID: "main", PhysicalContainer: "web", PhysicalBranch: "main",
		OwnerNode: "node-b", OwnerIncarnation: "boot-b", State: cluster.PlacementRunning,
	}, time.Now()); err != nil {
		t.Fatal(err)
	}
	transactions, err := cluster.OpenStore(filepath.Join(root, "transactions"))
	if err != nil {
		t.Fatal(err)
	}
	placements := &countingPlacements{PlacementCatalog: store}
	server := &daemonServer{
		dataRoot: root, clusterPlacements: placements, clusterStore: transactions,
		clusterCapabilities: &cluster.Capabilities{NodeID: "node-a"},
	}
	handled, status, stdout, stderr, err := server.executeDistributedFamilyMutation(daemonRequest{Args: []string{"rm", "web@gone"}}, nil)
	if err != nil || !handled || status != 1 {
		t.Fatalf("handled=%t status=%d err=%v, want a handled failure", handled, status, err)
	}
	if len(stdout) != 0 {
		t.Errorf("stdout=%q, want nothing removed", stdout)
	}
	if want := "ttc: branch web@gone does not exist\n"; string(stderr) != want {
		t.Errorf("stderr=%q, want %q", stderr, want)
	}
	if placements.lookups != 0 || placements.listings != 1 {
		t.Errorf("the removal made %d lookups and %d listings, want one listing", placements.lookups, placements.listings)
	}
	// As docker rm -f does, a forced removal of a missing branch succeeds
	// silently, and it too reads the family once.
	placements.lookups, placements.listings = 0, 0
	handled, status, stdout, stderr, err = server.executeDistributedFamilyMutation(daemonRequest{Args: []string{"rm", "-f", "web@gone"}}, nil)
	if err != nil || !handled || status != 0 || len(stdout) != 0 || len(stderr) != 0 {
		t.Fatalf("forced: handled=%t status=%d stdout=%q stderr=%q err=%v, want a silent success", handled, status, stdout, stderr, err)
	}
	if placements.lookups != 0 || placements.listings != 1 {
		t.Errorf("the forced removal made %d lookups and %d listings, want one listing", placements.lookups, placements.listings)
	}
}

// A stats of a branch that does not exist is refused in the words every
// other command of one is refused in, which name it with its family.
func TestDistributedStatsOfABranchThatDoesNotExist(t *testing.T) {
	root := t.TempDir()
	containerDir := filepath.Join(root, "containers", "web")
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), ttcbundle.ContainerInfo{ID: "web", Name: "web", NodeID: "node-b", BundleDir: bundleDir}); err != nil {
		t.Fatal(err)
	}
	store, err := cluster.OpenPlacementStore(filepath.Join(root, "placements"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Create(cluster.PlacementRecord{
		FamilyID: "web", BranchID: "main", PhysicalContainer: "web", PhysicalBranch: "main",
		OwnerNode: "node-b", OwnerIncarnation: "boot-b", State: cluster.PlacementRunning,
	}, time.Now()); err != nil {
		t.Fatal(err)
	}
	server := &daemonServer{
		dataRoot: root, clusterPlacements: store,
		clusterCapabilities: &cluster.Capabilities{NodeID: "node-a"},
	}
	handled, status, stdout, stderr := server.coordinate(daemonRequest{Args: []string{"stats", "web@gone"}})
	if !handled || status != 1 || len(stdout) != 0 {
		t.Fatalf("handled=%t status=%d stdout=%q, want a handled failure", handled, status, stdout)
	}
	if want := "ttcd: branch web@gone does not exist\n"; string(stderr) != want {
		t.Errorf("stderr=%q, want %q", stderr, want)
	}
}

// A coordinated stats whose accounting of a runtime failed, as a removal took
// the branch the stats addressed the runtime's accounting by, accounts the
// family again as it is placed after the removal, or as the removal leaves it
// that canceled the fork that placed the branch, which removes the branch's
// placement last; and one whose own branch a removal took, which the
// accounting of its runtime failed or left out, is refused as one of a branch
// that does not exist. A failure that no change of the placements follows is
// the stats', as before, and one that changes do follow ends the stats after
// a few accountings; one that a removal of the family follows, which removes
// the family's record before its placements, refuses the family as one that
// does not exist.
func TestDistributedStatsAccountsAgainAfterARemoval(t *testing.T) {
	answer := func(targets ...string) nodeDaemonFailure {
		local := FamilyResourceStats{Container: "web", Branches: []BranchResourceStats{}}
		for _, target := range targets {
			local.Branches = append(local.Branches, BranchResourceStats{Target: "web@" + target, State: "running", StorageState: "local"})
		}
		encoded, err := json.Marshal(local)
		if err != nil {
			t.Fatal(err)
		}
		return nodeDaemonFailure{stdout: string(encoded) + "\n"}
	}
	gone := nodeDaemonFailure{status: 1, stderr: "ttc: accounting web@x1: branch web@x1 does not exist\n"}
	failed := nodeDaemonFailure{status: 1, stderr: "ttc: accounting web@x1: no control socket found\n"}
	for _, test := range []struct {
		name, target string
		// x1 is the answer to the accounting of x1's runtime, which also has
		// y1, and unplaces the branch x1 has removed, if any.
		x1      nodeDaemonFailure
		removed string
		// canceled is the branch whose fork a removal canceled, if any.
		canceled string
		// churn has each failed accounting of x1's runtime place a branch
		// in a runtime of its own, which sorts after x1's.
		churn bool
		// familyRemoved has the accounting of x1's runtime remove the
		// family's record.
		familyRemoved bool
		status        int
		err           string
		stderr        string
		// accounted are the branches the stats accounts.
		accounted []string
		sent      []string
	}{
		{name: "address", target: "y1", x1: gone, removed: "x1",
			accounted: []string{"web@main", "web@y1"},
			sent:      []string{"web@x1", "web@y1", "web@main"}},
		{name: "own", target: "x1", x1: gone, removed: "x1", status: 1, err: "branch web@x1 does not exist",
			sent: []string{"web@x1"}},
		{name: "canceled", target: "main", x1: gone, canceled: "x1",
			accounted: []string{"web@main", "web@y1"},
			sent:      []string{"web@x1", "web@y1", "web@main"}},
		{name: "own-canceled", target: "x1", x1: gone, canceled: "x1", status: 1, err: "branch web@x1 does not exist",
			sent: []string{"web@x1"}},
		{name: "left-out", target: "y1", x1: answer("x1"), removed: "y1", status: 1, err: "branch web@y1 does not exist",
			sent: []string{"web@x1", "web@main"}},
		{name: "failed", target: "y1", x1: failed, status: 1, stderr: failed.stderr,
			sent: []string{"web@x1"}},
		{name: "left-out-placed", target: "y1", x1: answer("x1"),
			accounted: []string{"web@main", "web@x1"},
			sent:      []string{"web@x1", "web@main"}},
		{name: "churn", target: "main", x1: failed, churn: true, status: 1, stderr: failed.stderr,
			sent: []string{"web@x1", "web@x1", "web@x1", "web@x1"}},
		{name: "family-removed", target: "y1", x1: failed, familyRemoved: true, status: 1, err: `container "web" does not exist`,
			sent: []string{"web@x1"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			fork := func(branch string) cluster.PlacementRecord {
				placement := runningWebBranch(branch)
				placement.PhysicalContainer = "fork-1"
				return placement
			}
			root, store, transactions := newCoordinatedFamilyFixture(t, []cluster.PlacementRecord{runningWebBranch("main"), fork("x1"), fork("y1")})
			daemon := startRecordingNodeDaemon(t, nil)
			churned := 0
			daemon.answerWith(func(request daemonRequest) (nodeDaemonFailure, bool) {
				switch addressed := request.Args[len(request.Args)-1]; addressed {
				case "web@main":
					return answer("main"), true
				case "web@x1":
					if test.removed != "" {
						record, err := store.Lookup("web", test.removed)
						if err == nil {
							err = store.Remove("web", test.removed, record.Generation)
						}
						if err != nil {
							t.Error(err)
						}
					}
					if test.familyRemoved {
						if err := os.RemoveAll(filepath.Join(root, "containers", "web")); err != nil {
							t.Error(err)
						}
					}
					if test.churn {
						churned++
						placement := runningWebBranch(fmt.Sprintf("z%d", churned))
						placement.PhysicalContainer = fmt.Sprintf("other-%d", churned)
						if _, err := store.Create(placement, time.Now()); err != nil {
							t.Error(err)
						}
					}
					return test.x1, true
				case "web@y1":
					return answer("y1"), true
				default:
					t.Errorf("sent an accounting of %s", addressed)
					return answer(), true
				}
			})
			server := &daemonServer{
				dataRoot: root, socket: daemon.socket, clusterPlacements: store, clusterStore: transactions,
				clusterCapabilities: &cluster.Capabilities{NodeID: "node-a"},
			}
			if test.canceled != "" {
				server.clusterStore = &memoryTransactionCatalog{records: map[string]cluster.Transaction{
					"fork-tx": {
						Identity: cluster.ForkIdentity{
							TransactionID: "fork-tx", SourceNodeID: "node-b", TargetNodeID: "node-a",
							SourceContainer: "web", SourceBranch: "main", TargetContainer: "web",
							TargetBranch: test.canceled, TargetVisibleBranch: test.canceled,
						},
						State: cluster.TransactionCanceled, Revision: 9,
					},
				}}
			}
			handled, status, stdout, stderr, err := server.executeDistributedStats(daemonRequest{Args: []string{"stats", "--json", "web@" + test.target}})
			if !handled || status != test.status {
				t.Fatalf("handled=%t status=%d stdout=%q stderr=%q err=%v, want status %d", handled, status, stdout, stderr, err, test.status)
			}
			if test.err != "" {
				if err == nil || err.Error() != test.err {
					t.Errorf("err=%v, want %q", err, test.err)
				}
			} else if err != nil {
				t.Errorf("err=%v, want none", err)
			}
			if test.stderr != "" && !strings.Contains(string(stderr), test.stderr) {
				t.Errorf("stderr=%q, want %q", stderr, test.stderr)
			}
			if test.accounted != nil {
				var stats FamilyResourceStats
				if err := json.Unmarshal(stdout, &stats); err != nil {
					t.Fatalf("decoding %q: %v", stdout, err)
				}
				var accounted []string
				for _, branch := range stats.Branches {
					accounted = append(accounted, branch.Target)
				}
				if !slices.Equal(accounted, test.accounted) {
					t.Errorf("accounted %q, want %q", accounted, test.accounted)
				}
				if len(stderr) != 0 {
					t.Errorf("stderr=%q, want the diagnostics of the last accounting alone, none", stderr)
				}
			}
			var sent []string
			for _, command := range daemon.take() {
				addressed, ok := strings.CutPrefix(command, "_stats-local --json ")
				if !ok {
					t.Errorf("sent %q, want accountings alone", command)
				}
				sent = append(sent, addressed)
			}
			if !slices.Equal(sent, test.sent) {
				t.Errorf("accountings sent %q, want %q", sent, test.sent)
			}
		})
	}
}

// A coordinated stop stops the branches of each node with one stop, which
// signals them all before it waits for any, and those of all nodes at once:
// stopped one at a time, each branch whose init ignored its signal held the
// stop for a grace period of its own. What is no stop of branches follows,
// in its order.
func TestConcurrentNodeStopsMakesOneStopOfEachNode(t *testing.T) {
	stop := func(node, branch string) distributedChild {
		return distributedChild{node: node, args: []string{"stop", "-t", "2", "web@" + branch},
			claims: []daemonPlacementClaim{{FamilyID: "web", BranchID: branch}}}
	}
	children := []distributedChild{
		stop("node-a", "main"),
		stop("node-b", "b1"),
		{node: "node-a", args: []string{"_remove-corrupted-branch", "web@c1"}},
		stop("node-a", "b2"),
		stop("node-c", "b3"),
		{node: "node-a", args: []string{"_remove-corrupted-branch", "web@c2"}},
		stop("node-b", "b4"),
	}
	describe := func(c distributedChild) string {
		var claims, split []string
		for _, claim := range c.claims {
			claims = append(claims, claim.BranchID)
		}
		for _, one := range c.split {
			split = append(split, strings.Join(one.args, " "))
		}
		return fmt.Sprintf("%s %q concurrent=%t claims=%v split=%q", c.node, c.args, c.concurrent, claims, split)
	}
	var got []string
	for _, c := range concurrentNodeStops(children) {
		got = append(got, describe(c))
	}
	want := []string{
		`node-a ["stop" "-t" "2" "web@main" "web@b2"] concurrent=true claims=[main b2] split=["stop -t 2 web@main" "stop -t 2 web@b2"]`,
		`node-b ["stop" "-t" "2" "web@b1" "web@b4"] concurrent=true claims=[b1 b4] split=["stop -t 2 web@b1" "stop -t 2 web@b4"]`,
		`node-c ["stop" "-t" "2" "web@b3"] concurrent=true claims=[b3] split=["stop -t 2 web@b3"]`,
		`node-a ["_remove-corrupted-branch" "web@c1"] concurrent=false claims=[] split=[]`,
		`node-a ["_remove-corrupted-branch" "web@c2"] concurrent=false claims=[] split=[]`,
	}
	if !slices.Equal(got, want) {
		t.Errorf("concurrentNodeStops:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	// The children merged are left as they were.
	if first := strings.Join(children[0].args, " "); first != "stop -t 2 web@main" {
		t.Errorf("the first child became %q", first)
	}
}

// The children of a coordinated command that run at once all have their
// diagnostics reported, though one failed, and the first failure decides.
func TestReportChildOutcomesReportsEveryChild(t *testing.T) {
	lost := errors.New("lost")
	for _, test := range []struct {
		outcomes   []distributedChildOutcome
		diagnostic string
		failed     bool
		status     int
		err        error
	}{
		{[]distributedChildOutcome{{stderr: "a\n"}, {stderr: "b\n"}}, "a\nb\n", false, 0, nil},
		{[]distributedChildOutcome{{stderr: "a\n"}, {status: 3, stderr: "b\n"}, {status: 4, stderr: "c\n"}}, "a\nb\nc\n", true, 3, nil},
		{[]distributedChildOutcome{{status: 2, stderr: "a\n"}, {err: lost, stderr: "b\n"}}, "a\nb\n", true, 2, nil},
		{[]distributedChildOutcome{{stderr: "a\n"}, {status: 1, err: lost}, {status: 5}}, "a\n", true, 1, lost},
	} {
		var diagnostic bytes.Buffer
		failed, status, err := reportChildOutcomes(&diagnostic, test.outcomes)
		if failed != test.failed || status != test.status || err != test.err || diagnostic.String() != test.diagnostic {
			t.Errorf("reportChildOutcomes(%v) = %t, %d, %v, %q; want %t, %d, %v, %q", test.outcomes, failed, status, err, diagnostic.String(), test.failed, test.status, test.err, test.diagnostic)
		}
	}
}

// movedPlacements lists its families as though branch had gone to node, as a
// migration that ends after a command is planned moves it.
type movedPlacements struct {
	cluster.PlacementCatalog
	branch, node string
}

func (p movedPlacements) ListFamily(family string) ([]cluster.PlacementRecord, error) {
	records, err := p.PlacementCatalog.ListFamily(family)
	for i := range records {
		if records[i].BranchID == p.branch {
			records[i].OwnerNode = p.node
		}
	}
	return records, err
}

// newCoordinatedFamilyFixture makes, in a new data root, the record of family
// web, which node-a holds, the placements given of its branches, and an empty
// transaction store.
func newCoordinatedFamilyFixture(t *testing.T, placements []cluster.PlacementRecord) (string, *cluster.PlacementStore, *cluster.Store) {
	t.Helper()
	root := t.TempDir()
	containerDir := filepath.Join(root, "containers", "web")
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), ttcbundle.ContainerInfo{ID: "web", Name: "web", NodeID: "node-a", BundleDir: bundleDir}); err != nil {
		t.Fatal(err)
	}
	store, err := cluster.OpenPlacementStore(filepath.Join(root, "placements"))
	if err != nil {
		t.Fatal(err)
	}
	for _, placement := range placements {
		if _, err := store.Create(placement, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	transactions, err := cluster.OpenStore(filepath.Join(root, "transactions"))
	if err != nil {
		t.Fatal(err)
	}
	return root, store, transactions
}

// runningWebBranch is the placement of web@branch, running on node-a.
func runningWebBranch(branch string) cluster.PlacementRecord {
	return cluster.PlacementRecord{
		FamilyID: "web", FamilyName: "web", BranchID: branch, PhysicalContainer: "web", PhysicalBranch: branch,
		OwnerNode: "node-a", OwnerIncarnation: "boot-a", State: cluster.PlacementRunning,
	}
}

// recordingNodeDaemon is a node's daemon, served on socket, that records
// each command it is sent, its arguments joined by spaces, and answers it
// with status 0, or as failures has it fail, or its answer if it has one,
// once its hook, if it has one, has run with the command and its request ID.
type recordingNodeDaemon struct {
	socket string
	mu     sync.Mutex
	sent   []string
	hook   func(command, requestID string)
	// answer, in place of failures, reports whether to fail request, and
	// how.
	answer func(request daemonRequest) (nodeDaemonFailure, bool)
}

// answerWith makes answer d's answer.
func (d *recordingNodeDaemon) answerWith(answer func(request daemonRequest) (nodeDaemonFailure, bool)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.answer = answer
}

// onCommand makes hook d's hook.
func (d *recordingNodeDaemon) onCommand(hook func(command, requestID string)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.hook = hook
}

// nodeDaemonFailure is how a recordingNodeDaemon fails a command: with
// status, having written stdout, if any, and then stderr.
type nodeDaemonFailure struct {
	status int
	stdout string
	stderr string
}

// send writes f to w, as a node's daemon answers a command that fails.
func (f nodeDaemonFailure) send(w io.Writer) {
	var mu sync.Mutex
	if f.stdout != "" {
		_ = writeDaemonFrame(w, &mu, daemonFrameStdout, []byte(f.stdout))
	}
	_ = writeDaemonFrame(w, &mu, daemonFrameStderr, []byte(f.stderr))
	_ = writeDaemonStatus(w, &mu, f.status)
}

func startRecordingNodeDaemon(t *testing.T, failures map[string]nodeDaemonFailure) *recordingNodeDaemon {
	t.Helper()
	d := &recordingNodeDaemon{socket: shortDaemonTestSocket(t)}
	listener, err := net.Listen("unix", d.socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				header, err := bufio.NewReader(conn).ReadBytes('\n')
				if err != nil {
					return
				}
				var request daemonRequest
				if err := json.Unmarshal(header, &request); err != nil {
					return
				}
				command := strings.Join(request.Args, " ")
				d.mu.Lock()
				d.sent = append(d.sent, command)
				hook, answer := d.hook, d.answer
				d.mu.Unlock()
				if hook != nil {
					hook(command, request.RequestID)
				}
				failure, ok := failures[command]
				if answer != nil {
					failure, ok = answer(request)
				}
				if ok {
					failure.send(conn)
					return
				}
				var writeMu sync.Mutex
				_ = writeDaemonStatus(conn, &writeMu, 0)
			}()
		}
	}()
	return d
}

// take returns the commands d was sent since take last returned, which it
// forgets.
func (d *recordingNodeDaemon) take() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	sent := d.sent
	d.sent = nil
	return sent
}

// A stop of a family, or of several of its branches, sends the node that
// runs them one stop of them all; one whose branches came to span nodes
// after it was planned stops each alone, routed as it is placed then.
func TestCoordinatedStopSendsANodeOneStopOfItsBranches(t *testing.T) {
	root, store, transactions := newCoordinatedFamilyFixture(t, []cluster.PlacementRecord{
		runningWebBranch("main"), runningWebBranch("b1"), runningWebBranch("b2"),
	})
	// The node's daemon answers each stop it is sent: a stop that names
	// web@main alone fails.
	daemon := startRecordingNodeDaemon(t, map[string]nodeDaemonFailure{"stop web@main": {status: 2, stderr: "main failed\n"}})
	for _, test := range []struct {
		name       string
		placements cluster.PlacementCatalog
		args       []string
		sent       []string
		status     int
		stdout     string
		stderr     string
	}{
		{"family", store, []string{"stop", "-t", "1", "web"}, []string{"stop -t 1 web@b1 web@b2 web@main"}, 0, "web\n", ""},
		{"branches", store, []string{"stop", "web@main", "web@b2"}, []string{"stop web@main web@b2"}, 0, "web@main\nweb@b2\n", ""},
		{"branches moved since", movedPlacements{PlacementCatalog: store, branch: "b2", node: "node-b"}, []string{"stop", "web@b1", "web@b2"},
			[]string{"stop web@b1", "stop web@b2"}, 0, "web@b1\nweb@b2\n", ""},
		{"branches moved since, one failing", movedPlacements{PlacementCatalog: store, branch: "b2", node: "node-b"}, []string{"stop", "web@main", "web@b2"},
			[]string{"stop web@main", "stop web@b2"}, 2, "", "main failed\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			daemon.take()
			server := &daemonServer{
				dataRoot: root, socket: daemon.socket, clusterPlacements: test.placements, clusterStore: transactions,
				clusterCapabilities: &cluster.Capabilities{NodeID: "node-a"},
			}
			handled, status, stdout, stderr, err := server.executeDistributedFamilyMutation(daemonRequest{Args: test.args}, nil)
			if err != nil || !handled || status != test.status || string(stdout) != test.stdout || string(stderr) != test.stderr {
				t.Errorf("handled=%t status=%d stdout=%q stderr=%q err=%v, want status %d stdout %q stderr %q", handled, status, stdout, stderr, err, test.status, test.stdout, test.stderr)
			}
			if sent := daemon.take(); !slices.Equal(sent, test.sent) {
				t.Errorf("the node was sent %q, want %q", sent, test.sent)
			}
		})
	}
}

// generationPlacements is a catalog whose placements have the generation it
// holds, which a change of a branch by another command advances.
type generationPlacements struct {
	cluster.PlacementCatalog
	mu         sync.Mutex
	generation uint64
}

func (p *generationPlacements) advance(generation uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.generation = generation
}

func (p *generationPlacements) Lookup(family, branch string) (*cluster.PlacementRecord, error) {
	record, err := p.PlacementCatalog.Lookup(family, branch)
	if err != nil {
		return nil, err
	}
	copied := *record
	p.mu.Lock()
	copied.Generation = p.generation
	p.mu.Unlock()
	return &copied, nil
}

// A child of a coordinated command that its node refuses as routed stale,
// having done nothing, goes again under its ID, routed as its branch is
// placed now, on this node or on another. The refusal was the command's
// answer, which the command's journal gave every retry of the command under
// its ID: its client, which sends a command refused so again, was refused for
// a minute, and failed.
func TestCoordinatedChildRefusedAsRoutedStaleGoesAgain(t *testing.T) {
	const (
		stale = protocol.StaleRouteRefusal + " branch web@main placement changed from node-a/boot-a generation 1 to node-a/boot-a generation 3\n"
		moved = "ttcd: branch web@main belongs to cluster node node-b\n"
	)
	for _, test := range []struct {
		name string
		// answers are the node's answers to the children it is sent first.
		answers []nodeDaemonFailure
		// generations has the generation that each child sent claimed, and
		// sameID whether each after the first went under the ID of the one
		// before it.
		generations []uint64
		sameID      []bool
		// failed is whether the command fails, with the refusal.
		failed bool
	}{
		{"once", []nodeDaemonFailure{{status: 1, stderr: stale}}, []uint64{1, 3}, []bool{true}, false},
		// Its branch then gone to another node, as the node says, the child
		// goes again twice, under IDs of its own, as one not refused so does.
		{"then moved", []nodeDaemonFailure{{status: 1, stderr: stale}, {status: 1, stderr: moved}, {status: 1, stderr: moved}}, []uint64{1, 3, 3, 3}, []bool{true, false, false}, false},
		// A child that wrote output first had done something, which a
		// node's refusal is all the answer of: its answer stands.
		{"after output", []nodeDaemonFailure{{status: 1, stdout: "web@main\n", stderr: stale}}, []uint64{1}, nil, true},
	} {
		for _, remote := range []bool{false, true} {
			name := test.name + " here"
			if remote {
				name = test.name + " on another node"
			}
			t.Run(name, func(t *testing.T) {
				branch := runningWebBranch("main")
				if remote {
					branch.OwnerNode, branch.OwnerIncarnation = "node-b", "boot-b"
				}
				root, store, transactions := newCoordinatedFamilyFixture(t, []cluster.PlacementRecord{branch})
				placements := &generationPlacements{PlacementCatalog: store, generation: 1}
				var (
					mu       sync.Mutex
					children []daemonRequest
				)
				answer := func(request daemonRequest) (nodeDaemonFailure, bool) {
					mu.Lock()
					defer mu.Unlock()
					children = append(children, request)
					if len(children) > len(test.answers) {
						return nodeDaemonFailure{}, false
					}
					// Another command changed the branch after the child was
					// routed.
					placements.advance(3)
					return test.answers[len(children)-1], true
				}
				daemon := startRecordingNodeDaemon(t, nil)
				server := &daemonServer{
					dataRoot: root, socket: daemon.socket, clusterPlacements: placements, clusterStore: transactions,
					clusterCapabilities: &cluster.Capabilities{NodeID: "node-a"},
				}
				if !remote {
					daemon.answerWith(answer)
				} else {
					peer := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						line, err := bufio.NewReader(r.Body).ReadBytes('\n')
						var request daemonRequest
						if err != nil || r.URL.Path != "/v1/daemon" || json.Unmarshal(line, &request) != nil {
							http.Error(w, "not a daemon request", http.StatusBadRequest)
							return
						}
						var frames bytes.Buffer
						if failure, ok := answer(request); ok {
							failure.send(&frames)
						} else {
							var writeMu sync.Mutex
							_ = writeDaemonStatus(&frames, &writeMu, 0)
						}
						_, _ = w.Write(frames.Bytes())
					}))
					defer peer.Close()
					client, err := cluster.NewClient(peer.URL, peer.Client().Transport.(*http.Transport).TLSClientConfig, 10*time.Second)
					if err != nil {
						t.Fatal(err)
					}
					server.distributedSource = &distributedSourceRuntime{peers: map[string]*cluster.Client{"node-b": client}}
				}
				requestID, err := newDaemonRequestID()
				if err != nil {
					t.Fatal(err)
				}
				request := daemonRequest{Args: []string{"dehydrate", "web@main"}, RequestID: requestID}
				// The command, then a retry of it under its ID, which its
				// result answers.
				for _, attempt := range []string{"the command", "its retry"} {
					handled, status, stdout, stderr := server.coordinate(request)
					switch {
					case test.failed && (!handled || status != 1 || len(stdout) != 0 || string(stderr) != stale):
						t.Errorf("%s: handled=%t status=%d stdout=%q stderr=%q, want status 1 and the refusal", attempt, handled, status, stdout, stderr)
					case !test.failed && (!handled || status != 0 || string(stdout) != "web@main\n" || len(stderr) != 0):
						t.Errorf("%s: handled=%t status=%d stdout=%q stderr=%q, want status 0 and web@main", attempt, handled, status, stdout, stderr)
					}
				}
				if sent := daemon.take(); remote && len(sent) != 0 {
					t.Errorf("this node was sent %q, want none of the children of a branch on another node", sent)
				}
				mu.Lock()
				defer mu.Unlock()
				if len(children) != len(test.generations) {
					t.Fatalf("the node was sent %d children, want %d", len(children), len(test.generations))
				}
				for i, generation := range test.generations {
					if claims := children[i].PlacementClaims; len(claims) != 1 || claims[0].Generation != generation {
						t.Errorf("child %d claimed %+v, want generation %d", i, claims, generation)
					}
				}
				for i, same := range test.sameID {
					if (children[i+1].RequestID == children[i].RequestID) != same {
						t.Errorf("child %d went under ID %q after %q; want the same ID: %t", i+1, children[i+1].RequestID, children[i].RequestID, same)
					}
				}
			})
		}
	}
}

// A corrupted branch, whose runtime is lost, is left by a stop and by a
// dehydration, of it or of its family, which mutate its family's other
// branches as ever; only rm removes it.
func TestCoordinatedMutationsLeaveACorruptedBranchToRm(t *testing.T) {
	root, store, transactions := newCoordinatedFamilyFixture(t, []cluster.PlacementRecord{
		runningWebBranch("main"), runningWebBranch("b2"),
		{FamilyID: "web", FamilyName: "web", BranchID: "b1", State: cluster.PlacementCorrupted},
	})
	daemon := startRecordingNodeDaemon(t, nil)
	server := &daemonServer{
		dataRoot: root, socket: daemon.socket, clusterPlacements: store, clusterStore: transactions,
		clusterCapabilities: &cluster.Capabilities{NodeID: "node-a"},
	}
	for _, test := range []struct {
		args   []string
		sent   []string
		stdout string
	}{
		{[]string{"stop", "-t", "1", "web"}, []string{"stop -t 1 web@b2 web@main"}, "web\n"},
		{[]string{"stop", "web@b1"}, nil, "web@b1\n"},
		{[]string{"stop", "web@b1", "web@main"}, []string{"stop web@main"}, "web@b1\nweb@main\n"},
		{[]string{"dehydrate", "web"}, []string{"dehydrate web@b2", "dehydrate web@main"}, "web\n"},
		{[]string{"dehydrate", "web@b1"}, nil, "web@b1\n"},
		{[]string{"rm", "web@b1"}, []string{"_remove-corrupted-branch web@b1"}, "web@b1\n"},
	} {
		daemon.take()
		handled, status, stdout, stderr, err := server.executeDistributedFamilyMutation(daemonRequest{Args: test.args}, nil)
		if err != nil || !handled || status != 0 || string(stdout) != test.stdout || len(stderr) != 0 {
			t.Errorf("%q: handled=%t status=%d stdout=%q stderr=%q err=%v, want status 0 stdout %q", test.args, handled, status, stdout, stderr, err, test.stdout)
		}
		if sent := daemon.take(); !slices.Equal(sent, test.sent) {
			t.Errorf("%q: the node was sent %q, want %q", test.args, sent, test.sent)
		}
	}
}

// A family's removal merges the removals of branches on one node that share
// their flags into one command.
func TestBranchRemovalParts(t *testing.T) {
	for _, test := range []struct {
		args           []string
		flags, targets []string
		ok             bool
	}{
		{[]string{"rm", "-f", "fam@b1"}, []string{"rm", "-f"}, []string{"fam@b1"}, true},
		{[]string{"rm", "fam@b1", "fam@b2"}, []string{"rm"}, []string{"fam@b1", "fam@b2"}, true},
		{[]string{"rm", "-f", "fam"}, nil, nil, false},
		{[]string{"rm", "-f"}, nil, nil, false},
		{[]string{"_remove-family-record", "id"}, nil, nil, false},
		{[]string{"stop", "fam@b1"}, nil, nil, false},
	} {
		flags, targets, ok := branchRemovalParts(test.args)
		if ok != test.ok || !slices.Equal(flags, test.flags) || !slices.Equal(targets, test.targets) {
			t.Errorf("branchRemovalParts(%q) = %q, %q, %t; want %q, %q, %t", test.args, flags, targets, ok, test.flags, test.targets, test.ok)
		}
	}
}

// Enforcing placements keeps the runtime of a branch its node is
// materializing, as a rehydration does, and of one it runs; not of one
// placed elsewhere, or with another incarnation, or unplaced.
func TestPlacementKeepsRuntime(t *testing.T) {
	for _, test := range []struct {
		placement cluster.PlacementRecord
		want      bool
	}{
		{cluster.PlacementRecord{OwnerNode: "node-a", OwnerIncarnation: "inc-a", State: cluster.PlacementRunning}, true},
		{cluster.PlacementRecord{OwnerNode: "node-a", OwnerIncarnation: "inc-a", State: cluster.PlacementPaused}, true},
		{cluster.PlacementRecord{OwnerNode: "node-a", OwnerIncarnation: "inc-a", State: cluster.PlacementMigrating}, true},
		{cluster.PlacementRecord{OwnerNode: "node-a", OwnerIncarnation: "inc-a", State: cluster.PlacementMaterializing}, true},
		{cluster.PlacementRecord{OwnerNode: "node-b", OwnerIncarnation: "inc-b", State: cluster.PlacementRunning}, false},
		{cluster.PlacementRecord{OwnerNode: "node-a", OwnerIncarnation: "inc-old", State: cluster.PlacementRunning}, false},
		{cluster.PlacementRecord{State: cluster.PlacementUnplaced}, false},
		{cluster.PlacementRecord{OwnerNode: "node-a", OwnerIncarnation: "inc-a", State: cluster.PlacementCorrupted}, false},
	} {
		placement := test.placement
		if got := placementKeepsRuntime(&placement, "node-a", "inc-a"); got != test.want {
			t.Errorf("placementKeepsRuntime(%+v) = %t, want %t", placement, got, test.want)
		}
	}
}

func TestPlacementAwaitsActivation(t *testing.T) {
	placement := cluster.PlacementRecord{FamilyID: "family", BranchID: "branch", OwnerNode: "n3", PhysicalContainer: "fork-1", PhysicalBranch: "fork-1"}
	tx := cluster.Transaction{
		Identity:                cluster.ForkIdentity{TransactionID: "fork-1", TargetNodeID: "n3", Migration: true},
		State:                   cluster.TransactionPublished,
		TargetPhysicalContainer: "fork-1",
		TargetPhysicalBranch:    "fork-1",
	}
	state := &cluster.AuthorityState{Transactions: map[string]cluster.Transaction{"fork-1": tx}}
	if !placementAwaitsActivation(state, placement, "n3") {
		t.Error("the target's placement before activation was not left to the migration")
	}
	if placementAwaitsActivation(state, placement, "n2") {
		t.Error("another node's reconciliation left the placement alone")
	}
	for name, change := range map[string]func(*cluster.Transaction){
		"activated": func(tx *cluster.Transaction) { tx.Activated = true },
		"canceled":  func(tx *cluster.Transaction) { tx.State = cluster.TransactionCanceled },
		"a fork":    func(tx *cluster.Transaction) { tx.Identity.Migration = false },
		"elsewhere": func(tx *cluster.Transaction) { tx.TargetPhysicalBranch = "fork-2" },
	} {
		changed := tx
		change(&changed)
		state.Transactions["fork-1"] = changed
		if placementAwaitsActivation(state, placement, "n3") {
			t.Errorf("%s: the placement was left to the migration", name)
		}
	}
	if placementAwaitsActivation(nil, placement, "n3") {
		t.Error("a node without the authority's state left the placement alone")
	}
}

// sentryRuns takes a process whose command line names the container's Sentry
// of the runtime root for one, and no other.
func TestSentryRunsChecksTheCommandLine(t *testing.T) {
	sentry := exec.Command("/bin/sh", "-c", "sleep 30", "--root=/runtime", "container-a")
	sentry.Args[0] = "ttc-sentry[a]"
	if err := sentry.Start(); err != nil {
		t.Skipf("starting a stand-in Sentry: %v", err)
	}
	defer func() {
		_ = sentry.Process.Kill()
		_ = sentry.Wait()
	}()
	pid := sentry.Process.Pid
	// The shell's command line is in place once it runs its script.
	deadline := time.Now().Add(5 * time.Second)
	for !sentryRuns(pid, "container-a", "/runtime") {
		if time.Now().After(deadline) {
			t.Fatal("the stand-in Sentry was not found")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if sentryRuns(pid, "container-b", "/runtime") {
		t.Fatal("the Sentry of container-a was taken for container-b's")
	}
	if sentryRuns(pid, "container-a", "/other-runtime") {
		t.Fatal("the Sentry of one runtime root was taken for another's")
	}
	if sentryRuns(os.Getpid(), "container-a", "/runtime") {
		t.Fatal("a process that is no Sentry was taken for one")
	}
}

// fakeImportRuntime writes a runsc whose family's runtime the file "$0.mode"
// describes, and that records each command it runs in "$0.calls".
func fakeImportRuntime(t *testing.T) string {
	t.Helper()
	runsc := filepath.Join(t.TempDir(), "runsc")
	script := `#!/bin/sh
shift 2
echo "$*" >>"$0.calls"
case "$1" in
list)
	case "$(cat "$0.mode")" in
	absent) echo '[]' ;;
	dead) echo '[{"id":"family","pid":2147483647,"status":"running"}]' ;;
	*) printf '[{"id":"family","pid":%s,"status":"running"}]\n' "$PPID" ;;
	esac
	exit 0 ;;
timetravel)
	[ "$3" = "branches" ] || exit 0
	case "$(cat "$0.mode")" in
	beside) echo '[{"ID":"main","State":"running"},{"ID":"fork-import","State":"paused"}]' ;;
	elsewhere) echo '[{"ID":"main","State":"exited"}]' ;;
	alone|busy) echo '[{"ID":"fork-import","State":"paused"}]' ;;
	*) echo "control server unavailable" >&2; exit 1 ;;
	esac
	exit 0 ;;
delete) exit 0 ;;
esac
exit 2
`
	if err := os.WriteFile(runsc, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	return runsc
}

// fakeImportRuntimeChanges returns the commands besides listings that the
// fake runsc ran in mode.
func fakeImportRuntimeChanges(t *testing.T, runsc, mode string, run func() error) ([]string, error) {
	t.Helper()
	if err := os.WriteFile(runsc+".mode", []byte(mode+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(runsc + ".calls")
	err := run()
	calls, readErr := os.ReadFile(runsc + ".calls")
	if readErr != nil && !os.IsNotExist(readErr) {
		t.Fatal(readErr)
	}
	var changes []string
	for _, call := range strings.Split(strings.TrimSpace(string(calls)), "\n") {
		if call != "" && !strings.HasPrefix(call, "list ") && !strings.HasSuffix(call, " branches") {
			changes = append(changes, call)
		}
	}
	return changes, err
}

// The source of an interrupted migration whose Sentry died, with its daemon
// or its host, has exited, and its migration rolls back to it so. The
// rollback waited for it to run again, forever, and its branch stayed
// migrating. A source that a runtime may still run has not exited.
func TestMigrationSourceExited(t *testing.T) {
	runsc := fakeImportRuntime(t)
	b := &runtimeBackend{root: "/runtime", runsc: runsc}
	gone := errors.New("loading container: file does not exist")
	for _, test := range []struct {
		mode         string
		branch       string
		state        string
		runtimeState string
		runtimeErr   error
		want         bool
	}{
		{mode: "beside", branch: "fork-import", state: "running", runtimeState: "running"},
		{mode: "beside", branch: "fork-import", state: "exited", runtimeState: "exited", want: true},
		{mode: "beside", branch: "fork-import", state: "exited", runtimeState: "running"},
		{mode: "absent", branch: "main", state: "running", runtimeErr: gone},
		{mode: "absent", branch: "main", state: "exited", runtimeErr: gone, want: true},
		{mode: "elsewhere", branch: "main", state: "exited", runtimeErr: gone, want: true},
		{mode: "elsewhere", branch: "fork-import", state: "exited", runtimeErr: gone, want: true},
		{mode: "beside", branch: "fork-import", state: "exited", runtimeErr: gone},
		{mode: "unknown", branch: "fork-import", state: "exited", runtimeErr: gone},
	} {
		var got bool
		if _, err := fakeImportRuntimeChanges(t, runsc, test.mode, func() error {
			got = migrationSourceExited(b, "family", test.branch, test.state, test.runtimeState, test.runtimeErr)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if got != test.want {
			t.Errorf("%s: %s %s, runtime %q, %v: exited %t, want %t", test.mode, test.branch, test.state, test.runtimeState, test.runtimeErr, got, test.want)
		}
	}
}

// A canceled import, which its family's record never listed, goes from its
// family's Sentry on the node alone. The Sentry runs the family's other
// branches there: a cancel that took it for the import's own deleted it, and
// the node-local state beside it, while a stop of its last branch used both.
func TestReleaseCanceledImportTakesOnlyItsBranch(t *testing.T) {
	runsc := fakeImportRuntime(t)
	operations := &familyOperations{}
	b := &runtimeBackend{root: "/runtime", runsc: runsc, operations: operations}
	dehydration := &familyOperation{id: "family", name: "family", longOperation: longOperation{branch: "main", state: "dehydrating", shown: true}}
	if err := operations.begin(dehydration); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		mode    string
		changes []string
		failure string
	}{
		{mode: "beside", changes: []string{"timetravel family destroy fork-import"}},
		{mode: "elsewhere"},
		{mode: "absent"},
		{mode: "dead"},
		{mode: "unknown", failure: "control server unavailable"},
		{mode: "busy", failure: "is busy"},
	} {
		changes, err := fakeImportRuntimeChanges(t, runsc, test.mode, func() error {
			return b.releaseCanceledImport("family", "fork-import")
		})
		if test.failure == "" && err != nil {
			t.Errorf("%s: %v", test.mode, err)
		}
		if test.failure != "" && (err == nil || !strings.Contains(err.Error(), test.failure)) {
			t.Errorf("%s: %v, want %q", test.mode, err, test.failure)
		}
		if strings.Join(changes, "; ") != strings.Join(test.changes, "; ") {
			t.Errorf("%s: ran %q, want %q", test.mode, changes, test.changes)
		}
	}
	operations.end(dehydration)
	changes, err := fakeImportRuntimeChanges(t, runsc, "alone", func() error {
		return b.releaseCanceledImport("family", "fork-import")
	})
	if err != nil || strings.Join(changes, "; ") != "delete --force family" {
		t.Errorf("alone: ran %q, %v; want the runtime made for the import deleted", changes, err)
	}
}

// A fork of a dehydrated branch, or a rehydration, goes into its family's
// Sentry on the node if one runs there. A Sentry that runs but could not list its branches, as a
// loaded one may not at once, was taken for an exited one's shell and
// deleted, with every branch it ran.
func TestDurableRestorePeerKeepsALiveSentry(t *testing.T) {
	runsc := fakeImportRuntime(t)
	b := &runtimeBackend{root: "/runtime", runsc: runsc}
	defer func(wait time.Duration) { durableRestorePeerWait = wait }(durableRestorePeerWait)
	durableRestorePeerWait = 300 * time.Millisecond
	for _, test := range []struct {
		mode    string
		peer    bool
		changes []string
		failure string
	}{
		{mode: "beside", peer: true},
		{mode: "absent"},
		{mode: "dead", changes: []string{"delete --force family"}},
		{mode: "unknown", failure: "cannot list its branches"},
		// A Sentry that runs no branch has none to restore beside, and goes.
		{mode: "elsewhere", changes: []string{"delete --force family"}},
	} {
		var peer bool
		changes, err := fakeImportRuntimeChanges(t, runsc, test.mode, func() (err error) {
			peer, err = b.durableRestorePeer("family")
			return err
		})
		if test.failure == "" && (err != nil || peer != test.peer) {
			t.Errorf("%s: peer %t, %v; want %t", test.mode, peer, err, test.peer)
		}
		if test.failure != "" && (err == nil || !strings.Contains(err.Error(), test.failure)) {
			t.Errorf("%s: %v, want %q", test.mode, err, test.failure)
		}
		if strings.Join(changes, "; ") != strings.Join(test.changes, "; ") {
			t.Errorf("%s: ran %q, want %q", test.mode, changes, test.changes)
		}
	}
}

// listedTransactions is a transaction catalog that lists transactions.
type listedTransactions struct {
	cluster.TransactionCatalog
	transactions []cluster.Transaction
}

func (c *listedTransactions) List() ([]cluster.Transaction, error) {
	return c.transactions, nil
}

// A Sentry that runs no branch may serve a remote fork still, taken from a
// branch that has gone from it, as one that migrated away goes: it goes only
// once the fork is independent of it, or once it has exited, when it serves
// the fork no more. A rehydration onto the node deleted it to make its own,
// and the fork, whose source pushed its pages, lost every file it had yet to
// read; its processes died.
func TestIdleRuntimeServingARemoteForkGoesOnceTheForkIsIndependent(t *testing.T) {
	runsc := fakeImportRuntime(t)
	transactions := &listedTransactions{transactions: []cluster.Transaction{{
		Identity: cluster.ForkIdentity{
			TransactionID: "fork-r2", SourceNodeID: "node-a", TargetNodeID: "node-b",
			SourceContainer: "family", SourceBranch: "main", TargetContainer: "family", TargetBranch: "r2",
		},
		State: cluster.TransactionPublished, SourceNeeded: true,
	}}}
	// node-b, the fork's, cannot be reached: the fork stays dependent.
	b := &runtimeBackend{root: "/runtime", runsc: runsc, nodeID: "node-a", dataRoot: t.TempDir(),
		distributedSource: &distributedSourceRuntime{transactions: transactions}}
	releases := []struct {
		name    string
		release func() error
	}{
		{"rehydration beside", func() error {
			_, err := b.durableRestorePeer("family")
			return err
		}},
		{"import replacing", func() error {
			return b.replaceStoppedRuntime("family", true, func() error { return nil })
		}},
		{"start replacing", func() error {
			return b.removeStoppedRuntime("family", false)
		}},
	}
	for _, test := range releases {
		changes, err := fakeImportRuntimeChanges(t, runsc, "elsewhere", test.release)
		if err == nil || !strings.Contains(err.Error(), "settling the remote forks of runtime") {
			t.Errorf("%s: %v, want the fork's settlement to fail", test.name, err)
		}
		if len(changes) != 0 {
			t.Errorf("%s: ran %q, want the runtime kept", test.name, changes)
		}
	}
	if !b.runtimeServesRemoteForks("family") {
		t.Errorf("a cleanup may take the runtime the fork reads from")
	}
	// A Sentry that has exited serves the fork no more.
	changes, err := fakeImportRuntimeChanges(t, runsc, "dead", releases[1].release)
	if err != nil || strings.Join(changes, "; ") != "delete --force family" {
		t.Errorf("exited Sentry: ran %q, %v; want the runtime deleted", changes, err)
	}
	// Once the fork is independent, the runtime goes.
	transactions.transactions[0].State, transactions.transactions[0].SourceNeeded = cluster.TransactionIndependent, false
	for _, test := range releases {
		changes, err := fakeImportRuntimeChanges(t, runsc, "elsewhere", test.release)
		if err != nil || strings.Join(changes, "; ") != "delete --force family" {
			t.Errorf("%s, independent fork: ran %q, %v; want the runtime deleted", test.name, changes, err)
		}
	}
	if b.runtimeServesRemoteForks("family") {
		t.Errorf("a cleanup keeps a runtime no fork reads from")
	}
}

// A removal claims an unplaced branch before it deletes any of it, and waits
// for a claim another node made first. A removal that deleted the branch's
// record first, and found the branch claimed by a start elsewhere after,
// failed, and left a placement no command could load or remove.
func TestRemovalClaimsAnUnplacedBranchFirst(t *testing.T) {
	root := t.TempDir()
	placements, err := cluster.OpenPlacementStore(filepath.Join(root, "cluster", "placements"))
	if err != nil {
		t.Fatal(err)
	}
	directory, err := cluster.OpenNodeDirectory(filepath.Join(root, "cluster", "nodes"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	node, err := directory.Register(testElasticCapacityRecord("node-a", 0, 1<<60), now, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if node, err = directory.Transition(node.NodeID, node.Incarnation, cluster.NodeReady, now, time.Minute); err != nil {
		t.Fatal(err)
	}
	backend := &runtimeBackend{dataRoot: root, nodeID: "node-a", distributedSource: &distributedSourceRuntime{directory: directory, placements: placements}}
	create := func(branch, owner string, state cluster.PlacementState, at time.Time) *cluster.PlacementRecord {
		t.Helper()
		record := cluster.PlacementRecord{FamilyID: "web", BranchID: branch, State: state}
		if owner != "" {
			record.OwnerNode, record.OwnerIncarnation, record.PhysicalContainer, record.PhysicalBranch = owner, "boot-"+owner, "web", branch
		}
		created, err := placements.Create(record, at)
		if err != nil {
			t.Fatal(err)
		}
		return created
	}
	claimedHere := func(branch string) {
		t.Helper()
		record, err := placements.Lookup("web", branch)
		if err != nil {
			t.Fatal(err)
		}
		if record.OwnerNode != "node-a" || record.OwnerIncarnation != node.Incarnation || record.State != cluster.PlacementMaterializing {
			t.Fatalf("%s: placement %+v, want claimed by node-a", branch, record)
		}
	}

	create("cold", "", cluster.PlacementUnplaced, now)
	if err := backend.claimUnplacedForRemoval("web", "cold", "web", "cold"); err != nil {
		t.Fatal(err)
	}
	claimedHere("cold")

	// A start elsewhere claimed it first, and failed, giving it up.
	failed := create("failed-start", "node-b", cluster.PlacementMaterializing, now)
	go func() {
		time.Sleep(200 * time.Millisecond)
		_, _ = placements.Unplace("web", "failed-start", "node-b", "boot-node-b", failed.Generation, time.Now())
	}()
	if err := backend.claimUnplacedForRemoval("web", "failed-start", "web", "failed-start"); err != nil {
		t.Fatal(err)
	}
	claimedHere("failed-start")

	// A removal elsewhere claimed it first, and took it: it is a branch that
	// does not exist, which rm --force ignores.
	taken := create("taken", "node-b", cluster.PlacementMaterializing, now)
	go func() {
		time.Sleep(200 * time.Millisecond)
		_ = placements.Remove("web", "taken", taken.Generation)
	}()
	if err := backend.claimUnplacedForRemoval("web", "taken", "web", "taken"); !missingTarget(err) {
		t.Fatalf("removing a branch another removal took meanwhile: %v, want it missing", err)
	}

	// A removal elsewhere claimed it just before this one, and took it.
	create("raced", "", cluster.PlacementUnplaced, now)
	backend.distributedSource.placements = claimedFirst{PlacementStore: placements, branch: "raced"}
	if err := backend.claimUnplacedForRemoval("web", "raced", "web", "raced"); !missingTarget(err) {
		t.Fatalf("removing a branch another removal claimed first and took: %v, want it missing", err)
	}
	backend.distributedSource.placements = placements

	// A start elsewhere claimed it first, and ran it there.
	started := create("started", "node-b", cluster.PlacementMaterializing, now)
	go func() {
		time.Sleep(200 * time.Millisecond)
		_, _ = placements.UpdateStableState("web", "started", "node-b", "boot-node-b", started.Generation, cluster.PlacementRunning, time.Now())
	}()
	var elsewhere *remoteBranchOwnershipError
	if err := backend.claimUnplacedForRemoval("web", "started", "web", "started"); !errors.As(err, &elsewhere) || elsewhere.owner != "node-b" {
		t.Fatalf("removing a branch a start ran elsewhere meanwhile: %v, want it owned by node-b", err)
	}

	// A claim a failed start left long ago is lifecycle recovery's.
	create("abandoned", "node-b", cluster.PlacementMaterializing, now.Add(-2*materializingClaimWait))
	var abandoned *branchMaterializingError
	if err := backend.claimUnplacedForRemoval("web", "abandoned", "web", "abandoned"); !errors.As(err, &abandoned) {
		t.Fatalf("removing a branch a failed start left claimed: %v, want refused", err)
	}

	// A branch this node runs is the removal's as it is.
	running := create("running", "node-a", cluster.PlacementRunning, now)
	if err := backend.claimUnplacedForRemoval("web", "running", "web", "running"); err != nil {
		t.Fatal(err)
	}
	if record, err := placements.Lookup("web", "running"); err != nil || record.Generation != running.Generation || record.State != cluster.PlacementRunning {
		t.Fatalf("a branch this node runs: placement %+v, %v, want it as it was", record, err)
	}

	// A node that takes no placement, as a gateway or one draining, cannot
	// claim the branch, and removes it unclaimed.
	if _, err := directory.Transition(node.NodeID, node.Incarnation, cluster.NodeDraining, time.Now(), time.Minute); err != nil {
		t.Fatal(err)
	}
	unclaimed := create("unclaimed", "", cluster.PlacementUnplaced, now)
	if err := backend.claimUnplacedForRemoval("web", "unclaimed", "web", "unclaimed"); err != nil {
		t.Fatalf("a draining node's removal: %v", err)
	}
	if record, err := placements.Lookup("web", "unclaimed"); err != nil || record.Generation != unclaimed.Generation || record.State != cluster.PlacementUnplaced {
		t.Fatalf("a draining node's removal: placement %+v, %v, want it as it was", record, err)
	}
}

// claimedFirst is a placement catalog in which another node's removal claims
// branch, and takes it, just before this node claims it.
type claimedFirst struct {
	*cluster.PlacementStore
	branch string
}

func (c claimedFirst) ClaimUnplaced(family, branch, owner, incarnation, physicalContainer, physicalBranch string, generation uint64, state cluster.PlacementState, now time.Time) (*cluster.PlacementRecord, error) {
	if branch == c.branch {
		claimed, err := c.PlacementStore.ClaimUnplaced(family, branch, "node-b", "boot-node-b", physicalContainer, physicalBranch, generation, state, now)
		if err != nil {
			return nil, err
		}
		if err := c.PlacementStore.Remove(family, branch, claimed.Generation); err != nil {
			return nil, err
		}
	}
	return c.PlacementStore.ClaimUnplaced(family, branch, owner, incarnation, physicalContainer, physicalBranch, generation, state, now)
}

// removalWitness is a placement catalog that records the branches whose
// placements were removed without node's claim, and counts the placements read
// while the family's record, at record, is there.
type removalWitness struct {
	*cluster.PlacementStore
	node      string
	record    string
	mu        sync.Mutex
	unclaimed []string
	early     int
}

func (c *removalWitness) Lookup(family, branch string) (*cluster.PlacementRecord, error) {
	if _, err := os.Stat(c.record); err == nil {
		c.mu.Lock()
		c.early++
		c.mu.Unlock()
	}
	return c.PlacementStore.Lookup(family, branch)
}

func (c *removalWitness) Remove(family, branch string, generation uint64) error {
	if record, err := c.PlacementStore.Lookup(family, branch); err == nil && record.OwnerNode != c.node {
		c.mu.Lock()
		c.unclaimed = append(c.unclaimed, branch)
		c.mu.Unlock()
	}
	return c.PlacementStore.Remove(family, branch, generation)
}

// A node's removal of every branch of a family removes the family whole once
// it has claimed the family's branches, as a removal of one of them claims
// it. Unclaimed, a stopped family's branch was claimed by another node's
// removal of it, racing this one, which removed the family under it: both
// failed, and left placements of a family without a record. A branch that
// another removal claimed first, and took meanwhile, leaves the family to be
// removed branch by branch. The branches this node runs are its own, and
// their placements are not read again; a branch another node runs refuses the
// removal before it removes anything.
func TestWholeFamilyRemovalClaimsItsBranches(t *testing.T) {
	for _, test := range []struct {
		name string
		// state and owner are those of each branch's placement.
		state cluster.PlacementState
		owner string
		// taken has another node's removal of x claim it first, and take it.
		taken bool
		// removed is whether the family goes whole; elsewhere whether the
		// removal is refused, as one of a branch another node runs.
		removed   bool
		elsewhere bool
	}{
		{name: "stopped", state: cluster.PlacementUnplaced, removed: true},
		{name: "taken", state: cluster.PlacementUnplaced, taken: true},
		{name: "running here", state: cluster.PlacementRunning, owner: "node-a", removed: true},
		{name: "running elsewhere", state: cluster.PlacementRunning, owner: "node-b", elsewhere: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			runsc := filepath.Join(dir, "runsc")
			script := `#!/bin/sh
if [ "$1" = "--root" ] && [ "$2" = "/runtime" ] && [ "$3" = "list" ]; then
	echo '[]'
	exit 0
fi
echo "unexpected command: $*" >&2
exit 2
`
			if err := os.WriteFile(runsc, []byte(script), 0755); err != nil {
				t.Fatal(err)
			}
			dataRoot := filepath.Join(dir, "data")
			bundleDir := filepath.Join(dataRoot, "containers", "family", "bundle")
			if err := os.MkdirAll(bundleDir, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
				t.Fatal(err)
			}
			info := ttcbundle.ContainerInfo{
				ID: "family", Name: "web", State: "exited", BundleDir: bundleDir,
				Branches: []ttcbundle.BranchInfo{{ID: defaultBranchID, State: "exited"}, {ID: "x", ParentID: defaultBranchID, State: "exited"}},
			}
			record := filepath.Join(dataRoot, "containers", "family", "container.json")
			if err := writeCurrentBundleFixture(record, info); err != nil {
				t.Fatal(err)
			}
			store, err := cluster.OpenPlacementStore(filepath.Join(dataRoot, "cluster", "placements"))
			if err != nil {
				t.Fatal(err)
			}
			directory, err := cluster.OpenNodeDirectory(filepath.Join(dataRoot, "cluster", "nodes"))
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			node, err := directory.Register(testElasticCapacityRecord("node-a", 0, 1<<60), now, time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := directory.Transition(node.NodeID, node.Incarnation, cluster.NodeReady, now, time.Minute); err != nil {
				t.Fatal(err)
			}
			incarnation := ""
			switch test.owner {
			case "node-a":
				incarnation = node.Incarnation
			case "node-b":
				incarnation = "boot-node-b"
			}
			for _, branch := range []string{defaultBranchID, "x"} {
				placement := cluster.PlacementRecord{FamilyID: "family", FamilyName: "web", BranchID: branch, State: test.state}
				if test.owner != "" {
					placement.OwnerNode, placement.OwnerIncarnation = test.owner, incarnation
					placement.PhysicalContainer, placement.PhysicalBranch = "family", branch
				}
				if _, err := store.Create(placement, now); err != nil {
					t.Fatal(err)
				}
			}
			if test.taken {
				// Another node's removal of x claimed it first, and takes it:
				// x leaves the family's record, and then its placement goes.
				unplaced, err := store.Lookup("family", "x")
				if err != nil {
					t.Fatal(err)
				}
				claimed, err := store.ClaimUnplaced("family", "x", "node-b", "boot-node-b", "family", "x", unplaced.Generation, cluster.PlacementMaterializing, now)
				if err != nil {
					t.Fatal(err)
				}
				left := info
				left.Branches = info.Branches[:1]
				go func() {
					time.Sleep(200 * time.Millisecond)
					_ = writeCurrentBundleFixture(record, left)
					_ = store.Remove("family", "x", claimed.Generation)
				}()
			}
			placements := &removalWitness{PlacementStore: store, node: "node-a", record: record}
			b := &runtimeBackend{
				root: "/runtime", runsc: runsc, dataRoot: dataRoot, localRoot: t.TempDir(), nodeID: "node-a",
				stdin: strings.NewReader(""), stdout: io.Discard, stderr: io.Discard,
				distributedSource: &distributedSourceRuntime{directory: directory, placements: placements, transactions: &listedTransactions{}},
			}
			removed, err := b.removeWholeContainers([]selector{{container: "web", branch: defaultBranchID}, {container: "web", branch: "x"}}, true)
			var elsewhere *remoteBranchOwnershipError
			if test.elsewhere {
				if !errors.As(err, &elsewhere) || elsewhere.owner != "node-b" {
					t.Errorf("removing a family another node runs: %v, want it refused as node-b's", err)
				}
			} else if err != nil {
				t.Fatalf("removing the family whole: %v", err)
			}
			_, loadErr := b.containerStore().LoadContainer("family")
			if !test.removed {
				if len(removed) != 0 || loadErr != nil {
					t.Errorf("removed %v whole, the family's record %v; want the family left as it was", removed, loadErr)
				}
				return
			}
			if len(removed) != 2 || !errors.Is(loadErr, os.ErrNotExist) {
				t.Errorf("removed %v whole, the family's record %v; want both branches removed with it", removed, loadErr)
			}
			for _, branch := range []string{defaultBranchID, "x"} {
				if record, err := store.Lookup("family", branch); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("the placement of %s: %+v, %v, want it removed", branch, record, err)
				}
			}
			if len(placements.unclaimed) != 0 {
				t.Errorf("removed the placements of %v without claiming them", placements.unclaimed)
			}
			if test.owner == "node-a" && placements.early != 0 {
				t.Errorf("read %d placements of the family's branches before removing it; want none read but its listing", placements.early)
			}
		})
	}
}

// A dehydration of a family's last live branch on a node deletes the
// family's runtime there only once its Sentry runs no branch: a remote fork
// may be importing one into it, which the family's record does not list yet.
func TestRuntimeRunsNoBranch(t *testing.T) {
	runsc := fakeImportRuntime(t)
	b := &runtimeBackend{root: "/runtime", runsc: runsc}
	for mode, want := range map[string]bool{
		"elsewhere": true,  // its only branch exited
		"absent":    true,  // no runtime
		"dead":      true,  // its Sentry gone
		"alone":     false, // an import paused in it
		"beside":    false,
		"unknown":   false, // a live Sentry that cannot list its branches
	} {
		if err := os.WriteFile(runsc+".mode", []byte(mode+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if got := b.runtimeRunsNoBranch("family"); got != want {
			t.Errorf("%s: runtimeRunsNoBranch = %t, want %t", mode, got, want)
		}
	}
}

// A dehydration parks the roots it supersedes with its family while its
// Sentry has other branches, which may still load pages of the image the
// roots name.
func TestRuntimeHasOtherBranches(t *testing.T) {
	runsc := fakeImportRuntime(t)
	b := &runtimeBackend{root: "/runtime", runsc: runsc}
	for _, test := range []struct {
		mode, branch string
		want         bool
	}{
		{"beside", "fork-import", true},
		{"alone", "fork-import", false},
		{"elsewhere", "main", false},
		{"elsewhere", "fork-import", true},
		{"absent", "main", false},
		{"dead", "main", false},
		{"unknown", "main", true},
	} {
		if err := os.WriteFile(runsc+".mode", []byte(test.mode+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if got := b.runtimeHasOtherBranches("family", test.branch); got != test.want {
			t.Errorf("%s, %s: runtimeHasOtherBranches = %t, want %t", test.mode, test.branch, got, test.want)
		}
	}
}

func TestWaitForCommittedColdBranchMetadataRefusesARecordMovedOn(t *testing.T) {
	root := t.TempDir()
	const publicationID = "publication-retired"
	containerDir := filepath.Join(root, "containers", "physical")
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	manifestPath := coldManifestPath(root, "physical", "cold", publicationID)
	// The record as a stop of the branch dehydrated leaves it before it
	// changes the authority: exited, its publication retired.
	if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), ttcbundle.ContainerInfo{
		ID: "physical", Name: "physical", DistributedFamilyID: "family", BundleDir: bundleDir,
		Branches: []ttcbundle.BranchInfo{{
			ID: "cold", State: "exited", Unplaced: true, StorageState: "shared", StorageManifest: manifestPath,
		}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(manifestPath), 0700); err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(coldBranchManifest{
		Version: 5, Container: "physical", Branch: "cold", PublicationID: publicationID,
		Kind: "dehydrate", MemorySnapshot: 19,
		ControlRoot: ttcsnapshot.ObjectID{Snapshot: 19, Ordinal: 1, Kind: ttcsnapshot.ObjectKindMetadata}.String(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := writeDurableJSON(manifestPath, json.RawMessage(encoded)); err != nil {
		t.Fatal(err)
	}
	relativeManifest, err := filepath.Rel(root, manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	authority := cluster.BranchAuthority{
		FamilyID: "family", BranchID: "cold", PublicationID: publicationID, Lifecycle: "dehydrated",
		Roots: cluster.DurableRoots{FilesystemRoot: relativeManifest, MemorySnapshot: 19},
	}
	store := ttcbundle.Store{Root: root}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, _, err := waitForCommittedColdBranchMetadata(ctx, store, "family", "cold", authority); !errors.Is(err, errColdRecordMovedOn) {
		t.Fatalf("waitForCommittedColdBranchMetadata = %v, want errColdRecordMovedOn", err)
	}
	// The authority as the stop then leaves it: the record is the branch's.
	authority.PublicationID, authority.Lifecycle, authority.Roots.MemorySnapshot = "", "exited", 0
	info, branch, err := waitForCommittedColdBranchMetadata(ctx, store, "family", "cold", authority)
	if err != nil {
		t.Fatal(err)
	}
	if info.ID != "physical" || branch.ID != "cold" || branch.State != "exited" {
		t.Fatalf("resolved %s@%s in state %q, want physical@cold exited", info.ID, branch.ID, branch.State)
	}
}

// A rehydration of a branch in a remote fork's runtime, whose publication
// committed as the rehydration began, goes on from the publication; the
// runtime's record of the branch no longer names it. The rehydration's claim
// of the branch, which resolves it first, looked for the branch so activated
// in the family's own record alone, and waited for the runtime's to be rolled
// forward to the publication, which it never is: the rehydration failed after
// 30 s, "repairing committed cold branch metadata: branch "c2n16" publication
// is "", authority has ...", and so did every later command of the branch.
// The branch is taken as the rehydration left it, in the runtime's record,
// which the publication's manifest names, by the ID it has there; one that
// moved on otherwise, or was activated on another node, is not.
func TestCommittedOrActivatedColdBranchInARemoteForksRuntime(t *testing.T) {
	root := t.TempDir()
	const publicationID = "publication-1"
	manifestPath := coldManifestPath(root, "fork-1", "transaction-1", publicationID)
	writeRuntime := func(branch ttcbundle.BranchInfo) {
		t.Helper()
		containerDir := filepath.Join(root, "containers", "fork-1")
		bundleDir := filepath.Join(containerDir, "bundle")
		if err := os.MkdirAll(bundleDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), ttcbundle.ContainerInfo{
			ID: "fork-1", Name: "fork-1", DistributedFamilyID: "family", DistributedPhysicalRuntime: true, BundleDir: bundleDir,
			Branches: []ttcbundle.BranchInfo{{ID: "r", NodeID: "node-a", State: "running"}, branch},
		}); err != nil {
			t.Fatal(err)
		}
	}
	// As the rehydration on node-a left it: paused there, from the manifest.
	activated := ttcbundle.BranchInfo{
		ID: "transaction-1", ParentID: "r", NodeID: "node-a", State: "paused", StorageState: "local", StorageManifest: manifestPath,
		SnapshotID: 64,
	}
	writeRuntime(activated)
	if err := os.MkdirAll(filepath.Dir(manifestPath), 0700); err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(coldBranchManifest{
		Version: 5, Container: "fork-1", Branch: "transaction-1", PublicationID: publicationID,
		Kind: "dehydrate", MemorySnapshot: 64,
		ControlRoot: ttcsnapshot.ObjectID{Snapshot: 64, Ordinal: 1, Kind: ttcsnapshot.ObjectKindMetadata}.String(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := writeDurableJSON(manifestPath, json.RawMessage(encoded)); err != nil {
		t.Fatal(err)
	}
	relativeManifest, err := filepath.Rel(root, manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	committed := cluster.BranchAuthority{
		FamilyID: "family", BranchID: "e", PublicationID: publicationID, Lifecycle: "dehydrated",
		Roots: cluster.DurableRoots{FilesystemRoot: relativeManifest, MemorySnapshot: 64},
	}
	store := ttcbundle.Store{Root: root}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	info, branch, err := committedOrActivatedColdBranch(ctx, store, "family", "e", committed, "node-a")
	if err != nil || info.ID != "fork-1" || branch != "transaction-1" {
		t.Fatalf("the branch the rehydration activated resolves to %s@%s, %v; want fork-1@transaction-1", info.ID, branch, err)
	}
	if _, _, err := committedOrActivatedColdBranch(ctx, store, "family", "e", committed, "node-b"); !errors.Is(err, errColdRecordMovedOn) {
		t.Errorf("a branch activated on another node resolves, %v; want its record moved on", err)
	}
	// As a stop of the branch dehydrated leaves it before it changes the
	// authority: the record moved on, and the authority moves next.
	stopped := activated
	stopped.State, stopped.NodeID, stopped.Unplaced, stopped.StorageState = "exited", "", true, "shared"
	writeRuntime(stopped)
	if _, _, err := committedOrActivatedColdBranch(ctx, store, "family", "e", committed, "node-a"); !errors.Is(err, errColdRecordMovedOn) {
		t.Errorf("a branch a stop moved on resolves, %v; want its record moved on", err)
	}
	// As the publication leaves it: the branch is the publication's.
	published := activated
	published.State, published.NodeID, published.Unplaced, published.StorageState, published.PublicationID = "dehydrated", "", true, "shared", publicationID
	writeRuntime(published)
	if info, branch, err := committedOrActivatedColdBranch(ctx, store, "family", "e", committed, "node-a"); err != nil || info.ID != "fork-1" || branch != "transaction-1" {
		t.Errorf("the published branch resolves to %s@%s, %v; want fork-1@transaction-1", info.ID, branch, err)
	}
}

func TestMovedBranchEntry(t *testing.T) {
	state := &cluster.AuthorityState{Transactions: map[string]cluster.Transaction{
		"fork-1": {Identity: cluster.ForkIdentity{
			TransactionID: "fork-1", Migration: true,
			SourceContainer: "family", SourceBranch: "mv", TargetContainer: "family", TargetBranch: "fork-1",
		}},
		"fork-2": {Identity: cluster.ForkIdentity{
			TransactionID: "fork-2", SourceContainer: "family", SourceBranch: "main", TargetContainer: "family", TargetBranch: "rf",
		}},
	}}
	for _, test := range []struct {
		name      string
		record    cluster.PlacementRecord
		found     bool
		container string
		branch    string
		want      bool
	}{
		{"the branch's own placement", cluster.PlacementRecord{FamilyID: "family", BranchID: "main", PhysicalContainer: "family", PhysicalBranch: "main"}, true, "family", "main", false},
		{"a placement naming no physical branch", cluster.PlacementRecord{FamilyID: "family", BranchID: "main"}, true, "family", "main", false},
		{"a fork's runtime's branch whose placement names no physical branch", cluster.PlacementRecord{FamilyID: "family", BranchID: "rf"}, true, "fork-2", "rf", false},
		{"a branch migrated away", cluster.PlacementRecord{FamilyID: "family", BranchID: "mv", PhysicalContainer: "fork-1", PhysicalBranch: "fork-1"}, true, "family", "mv", true},
		{"a branch migrated back into its family's runtime", cluster.PlacementRecord{FamilyID: "family", BranchID: "mv", PhysicalContainer: "family", PhysicalBranch: "fork-3"}, true, "family", "mv", true},
		{"a branch a fork's runtime runs", cluster.PlacementRecord{FamilyID: "family", BranchID: "rf2", PhysicalContainer: "fork-2", PhysicalBranch: "rf2"}, true, "fork-2", "rf2", false},
		{"a migrated branch removed", cluster.PlacementRecord{}, false, "family", "mv", true},
		{"a remote fork's source", cluster.PlacementRecord{}, false, "family", "main", false},
		{"a branch never placed", cluster.PlacementRecord{}, false, "family", "other", false},
	} {
		if got := movedBranchEntry(state, test.record, test.found, test.container, test.branch); got != test.want {
			t.Errorf("%s: movedBranchEntry = %t, want %t", test.name, got, test.want)
		}
	}
	if movedBranchEntry(nil, cluster.PlacementRecord{}, false, "family", "mv") {
		t.Error("movedBranchEntry without an authority state = true, want false")
	}
}

// heldTestAuthority returns the catalog of an authority that node-a holds,
// and the node.
func heldTestAuthority(t *testing.T) (*cluster.AuthorityNode, *cluster.AuthorityCatalog) {
	t.Helper()
	shared := cluster.NewSharedCluster(t.TempDir())
	heartbeat, err := cluster.StartHeartbeat(shared, cluster.MemberRecord{NodeID: "node-a", Incarnation: "boot-node-a", Role: cluster.RoleCompute})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(heartbeat.Stop)
	self := cluster.AuthorityRecord{NodeID: "node-a", Incarnation: "boot-node-a", Role: cluster.RoleCompute, ControlURL: "http://node-a:7443", Epoch: 1}
	if won, err := shared.ClaimEpoch(self); err != nil || !won {
		t.Fatalf("claiming epoch 1: %t, %v", won, err)
	}
	if err := shared.WriteAuthority(self); err != nil {
		t.Fatal(err)
	}
	if err := shared.PrepareEpoch(0, 1); err != nil {
		t.Fatal(err)
	}
	holder := cluster.AuthorityHolder{Cluster: shared, Heartbeat: heartbeat, Record: self}
	node := cluster.NewAuthorityNode("node-a", 0, shared.ReadAuthority)
	if err := node.Hold(cluster.AuthorityOptions{NodeID: "node-a", Dir: shared.EpochDir(1), Epoch: 1, Held: holder.Held}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = node.Close() })
	authority, err := cluster.NewAuthorityCatalog(node)
	if err != nil {
		t.Fatal(err)
	}
	return node, authority
}

// readyTestNode registers node ready with lease, and returns its incarnation.
func readyTestNode(t *testing.T, authority *cluster.AuthorityCatalog, node string, lease time.Duration) string {
	t.Helper()
	record, err := authority.Register(testElasticCapacityRecord(node, 0, 1<<60), time.Now(), lease)
	if err != nil {
		t.Fatal(err)
	}
	if record, err = authority.Transition(record.NodeID, record.Incarnation, cluster.NodeReady, time.Now(), lease); err != nil {
		t.Fatal(err)
	}
	return record.Incarnation
}

// A node away for longer than its lease is dead: the holder expires it and
// removes it, which corrupts its branches, after it released the capacity
// other nodes reserved for what the node was sending them, which refused
// the removal. A node that went offline without leaving the cluster has a
// lease from then to come back. The holder renews its own lease throughout,
// as its daemon does.
func TestNodeReaperGivesUpNodesAwayLongerThanTheirLease(t *testing.T) {
	const lease = time.Second
	_, authority := heldTestAuthority(t)
	self := readyTestNode(t, authority, "node-a", time.Minute)
	away := readyTestNode(t, authority, "node-b", lease)
	stopped := readyTestNode(t, authority, "node-c", time.Minute)
	if _, err := authority.Placements().Create(cluster.PlacementRecord{
		FamilyID: "web", BranchID: "main", PhysicalContainer: "web", PhysicalBranch: "main", FamilyName: "web",
		OwnerNode: "node-b", OwnerIncarnation: away, State: cluster.PlacementRunning,
	}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := authority.ReserveIncoming("node-a", self, "fork-from-b", "node-b", 1<<20, time.Now(), time.Hour); err != nil {
		t.Fatal(err)
	}

	var output bytes.Buffer
	reaper := newNodeReaper(authority, "node-a", lease, &output)
	started := time.Now()
	var gaveUpB, offlineC, gaveUpC time.Time
	for deadline := started.Add(20 * time.Second); gaveUpC.IsZero() && time.Now().Before(deadline); time.Sleep(lease / 4) {
		if _, err := authority.Heartbeat("node-a", self, 0, time.Now(), time.Minute); err != nil {
			t.Fatal(err)
		}
		if !gaveUpB.IsZero() && offlineC.IsZero() {
			// node-c goes offline, as a daemon that is not stopped cleanly
			// does, once the reaper gives nodes up.
			offline, err := authority.Transition("node-c", stopped, cluster.NodeOffline, time.Now(), time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			offlineC = offline.LeaseExpiresAt
		}
		reaper.pass(true, time.Now())
		if _, err := authority.Lookup("node-b"); errors.Is(err, os.ErrNotExist) && gaveUpB.IsZero() {
			gaveUpB = time.Now()
		}
		if _, err := authority.Lookup("node-c"); errors.Is(err, os.ErrNotExist) {
			gaveUpC = time.Now()
		}
	}
	if gaveUpB.IsZero() || gaveUpC.IsZero() {
		t.Fatalf("the reaper did not give the nodes up: node-b at %v, node-c at %v; output:\n%s", gaveUpB, gaveUpC, output.String())
	}
	// The first pass is not on time; a lease of passes on time follows.
	if elapsed := gaveUpB.Sub(started); elapsed < lease {
		t.Errorf("node-b was given up %v after the reaper started, before a lease of steady passes", elapsed)
	}
	if gaveUpC.Before(offlineC.Add(lease)) {
		t.Errorf("node-c, offline at %v, was given up at %v, before a lease passed", offlineC, gaveUpC)
	}
	state, err := authority.AuthorityState()
	if err != nil {
		t.Fatal(err)
	}
	if state.RetiredNodes["node-b"] != away || state.RetiredNodes["node-c"] != stopped {
		t.Errorf("retired nodes %v", state.RetiredNodes)
	}
	if branch, err := authority.Branch("web", "main"); err != nil || !branch.Corrupted {
		t.Errorf("the branch of the node given up is %+v, %v; want it corrupted", branch, err)
	}
	if record, err := authority.Lookup("node-a"); err != nil {
		t.Fatal(err)
	} else if _, ok := record.IncomingReservations["fork-from-b"]; ok {
		t.Errorf("the capacity reserved for node-b's fork is still held: %+v", record.IncomingReservations)
	}
	for _, want := range []string{"gave up node node-b", "as its lease lapsed", "gave up node node-c", "did not come back"} {
		if !strings.Contains(output.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, output.String())
		}
	}
}

// A holder that stalls receives no renewals meanwhile. Once it resumes, it
// gives every node a lease of passes on time, with its own record renewed,
// before it gives up any.
func TestNodeReaperWaitsOutItsOwnStall(t *testing.T) {
	const lease = time.Second
	_, authority := heldTestAuthority(t)
	self := readyTestNode(t, authority, "node-a", time.Minute)
	readyTestNode(t, authority, "node-b", lease)
	var output bytes.Buffer
	reaper := newNodeReaper(authority, "node-a", lease, &output)
	renew := func() {
		t.Helper()
		if _, err := authority.Heartbeat("node-a", self, 0, time.Now(), time.Minute); err != nil {
			t.Fatal(err)
		}
	}
	renew()
	for i := 0; i < 6; i++ {
		reaper.pass(true, time.Now())
		time.Sleep(lease / 4)
	}
	if _, err := authority.Lookup("node-b"); err != nil {
		t.Fatalf("node-b, its lease running, is gone: %v", err)
	}
	// The holder stalls: no pass, and no renewal of its own, for two leases.
	time.Sleep(2 * lease)
	resumed := time.Now()
	var gaveUp time.Time
	for deadline := resumed.Add(20 * time.Second); gaveUp.IsZero() && time.Now().Before(deadline); time.Sleep(lease / 4) {
		reaper.pass(true, time.Now())
		renew()
		if _, err := authority.Lookup("node-b"); errors.Is(err, os.ErrNotExist) {
			gaveUp = time.Now()
		}
	}
	if gaveUp.IsZero() {
		t.Fatalf("node-b was never given up; output:\n%s", output.String())
	}
	if elapsed := gaveUp.Sub(resumed); elapsed < lease {
		t.Errorf("node-b was given up %v after the holder resumed, within a lease", elapsed)
	}
}

// A holder whose own renewals stall, as they do while the shared root holds
// its log writes, is no more able to take other nodes' renewals: however
// often it passes, it gives up no node until a lease after its own record
// is renewed again.
func TestNodeReaperWaitsForItsOwnRenewal(t *testing.T) {
	const lease = time.Second
	_, authority := heldTestAuthority(t)
	self := readyTestNode(t, authority, "node-a", time.Minute)
	readyTestNode(t, authority, "node-b", lease)
	var output bytes.Buffer
	reaper := newNodeReaper(authority, "node-a", lease, &output)
	// The holder passes on time, but its own record was last renewed as it
	// registered.
	for stale := time.Now().Add(3 * lease); time.Now().Before(stale); time.Sleep(lease / 4) {
		reaper.pass(true, time.Now())
		if _, err := authority.Lookup("node-b"); err != nil {
			t.Fatalf("node-b was given up while the holder's own renewals stalled: %v; output:\n%s", err, output.String())
		}
	}
	renewed := time.Now()
	var gaveUp time.Time
	for deadline := renewed.Add(20 * time.Second); gaveUp.IsZero() && time.Now().Before(deadline); time.Sleep(lease / 4) {
		if _, err := authority.Heartbeat("node-a", self, 0, time.Now(), time.Minute); err != nil {
			t.Fatal(err)
		}
		reaper.pass(true, time.Now())
		if _, err := authority.Lookup("node-b"); errors.Is(err, os.ErrNotExist) {
			gaveUp = time.Now()
		}
	}
	if gaveUp.IsZero() {
		t.Fatalf("node-b was never given up; output:\n%s", output.String())
	}
	// The lease runs from the last pass that found the holder's own record
	// stale, a pass before the renewals resumed.
	if elapsed := gaveUp.Sub(renewed); elapsed < lease-lease/4 {
		t.Errorf("node-b was given up %v after the holder's renewals resumed, within a lease of its last stale pass", elapsed)
	}
}

// A heartbeat that finds branches of a runtime revoked, the runtime still
// running others, aborts the imports of the revoked branches' remote forks
// that failed, as the cluster fails a fork whose source's node it gave up,
// before it stops any of them: the prepare-stop of a branch whose tasks
// waited on what its fork had yet to read from the lost source waited for
// good, and the heartbeat with it. The import of a fork that did not fail,
// as one that became independent of its source, is left as it is, and so is
// the branch the runtime still runs.
func TestRevokedBranchesOfAFailedForkAreAbortedFirst(t *testing.T) {
	const (
		fork   = "fork-0123456789abcdef0123456789abcdef"
		reason = "unrecoverable volatile-state loss: the fork's source is lost"
	)
	for _, failed := range []bool{true, false} {
		t.Run(fmt.Sprintf("failed=%t", failed), func(t *testing.T) {
			f := newLostForkFixture(t, fork, true, "")
			if _, err := f.authority.Placements().Create(cluster.PlacementRecord{
				FamilyID: "web", BranchID: "local", PhysicalContainer: fork, PhysicalBranch: "local", FamilyName: "web",
				OwnerNode: "node-b", OwnerIncarnation: f.r.incarnation, State: cluster.PlacementRunning,
			}, time.Now()); err != nil {
				t.Fatal(err)
			}
			script := "#!/bin/sh\nshift 2\necho \"$*\" >> " + f.commands + "\ncase \"$1\" in\n" +
				"list) printf '[{\"id\":\"" + fork + "\",\"pid\":%s,\"status\":\"running\"}]\\n' \"$PPID\" ;;\n" +
				"timetravel) if [ \"$3\" = branches ]; then echo '[{\"ID\":\"copy\",\"State\":\"running\"},{\"ID\":\"local\",\"State\":\"running\"}]'; fi ;;\n" +
				"esac\nexit 0\n"
			if err := os.WriteFile(f.r.backend.runsc, []byte(script), 0755); err != nil {
				t.Fatal(err)
			}
			if failed {
				if _, err := f.transactions.Advance(fork, f.tx.Revision, cluster.TransactionFailed, reason, time.Now()); err != nil {
					t.Fatal(err)
				}
			} else {
				// Activated, the fork's placement alone grants its execution;
				// independent, the fork no longer reads its source, and the
				// corruption of its branch leaves it so.
				activator, ok := f.transactions.(interface {
					MarkActivated(string, uint64, time.Time) (*cluster.Transaction, error)
				})
				if !ok {
					t.Fatalf("%T cannot record the fork activated", f.transactions)
				}
				tx, err := activator.MarkActivated(fork, f.tx.Revision, time.Now())
				if err != nil {
					t.Fatal(err)
				}
				if _, err := f.transactions.Advance(fork, tx.Revision, cluster.TransactionIndependent, "", time.Now()); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := f.authority.MarkBranchCorrupted("web", "copy", reason); err != nil {
				t.Fatal(err)
			}

			if tx, err := f.transactions.Load(fork); err != nil || (tx.State == cluster.TransactionFailed) != failed {
				t.Fatalf("the fork is %v (%v), want failed=%t", tx, err, failed)
			}

			if err := enforceLocalPlacements(f.r.backend, "node-b", f.r.incarnation); err != nil {
				t.Fatalf("enforcing the node's placements: %v", err)
			}
			data, _ := os.ReadFile(f.commands)
			commands := string(data)
			stop := strings.Index(commands, "timetravel "+fork+" prepare-stop copy")
			if stop < 0 || !strings.Contains(commands, "timetravel "+fork+" destroy copy") {
				t.Fatalf("the revoked branch was not stopped and destroyed; runtime commands:\n%s", commands)
			}
			abort := strings.Index(commands, "timetravel "+fork+" distributed-abort "+fork)
			if aborted := abort >= 0; aborted != failed || abort > stop {
				t.Errorf("the runtime aborted the fork's import=%t, want %t, before the branch's stop; runtime commands:\n%s", aborted, failed, commands)
			}
			if strings.Contains(commands, "prepare-stop local") || strings.Contains(commands, "destroy local") || strings.Contains(commands, "delete") {
				t.Errorf("the branch the runtime still runs was stopped; runtime commands:\n%s", commands)
			}
		})
	}
}
