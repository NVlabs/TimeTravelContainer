// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"gvisor.dev/gvisor/pkg/ttcsnapshot"
	"gvisor.dev/gvisor/pkg/ttcvolume"
	"gvisor.dev/gvisor/runsc/specutils"
	ttcbundle "gvisor.dev/gvisor/runsc/ttc/bundle"
	"gvisor.dev/gvisor/runsc/ttc/cluster"
)

func TestSnapshotReferenceRequesterAuthorization(t *testing.T) {
	tx := &cluster.Transaction{Identity: cluster.ForkIdentity{
		TransactionID: "fork-move", SourceNodeID: "node-source", TargetNodeID: "node-target", Migration: true,
	}}
	for _, test := range []struct {
		name, peer, operation string
		want                  bool
	}{
		{name: "target ordinary", peer: "node-target", operation: "branch-pin", want: true},
		{name: "source transfer", peer: "node-source", operation: "transfer-fork-move", want: true},
		{name: "source ordinary denied", peer: "node-source", operation: "branch-pin"},
		{name: "other transfer denied", peer: "node-other", operation: "transfer-fork-move"},
		{name: "wrong transfer transaction denied", peer: "node-source", operation: "transfer-fork-other"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := snapshotReferenceRequesterAuthorized(tx, test.peer, test.operation); got != test.want {
				t.Fatalf("authorized=%t, want %t", got, test.want)
			}
		})
	}
	nonMigration := *tx
	nonMigration.Identity.Migration = false
	if snapshotReferenceRequesterAuthorized(&nonMigration, "node-source", "transfer-fork-move") {
		t.Fatal("non-migration source received transfer authority")
	}
}

func TestGraphReferenceAuthorizationTransaction(t *testing.T) {
	for _, test := range []struct {
		name   string
		intent graphReferenceIntent
		want   string
	}{
		{
			name: "remote import",
			intent: graphReferenceIntent{
				Purpose: graphReferencePurposeBranch, Transaction: "fork-1", Operation: "fork-1",
			},
			want: "fork-1",
		},
		{
			name: "local descendant",
			intent: graphReferenceIntent{
				Purpose: graphReferencePurposeBranch, Transaction: "fork-1", Operation: "branch-2",
			},
		},
		{
			name: "fork of a branch no transaction produced",
			intent: graphReferenceIntent{
				Purpose: graphReferencePurposeBranch, Operation: "branch-2",
			},
		},
		{
			name: "sparse handoff replacement",
			intent: graphReferenceIntent{
				Purpose: graphReferencePurposeBranch, Transaction: "fork-1", Operation: graphHandoffReferenceOperation("fork-1", 42),
			},
			want: "fork-1",
		},
		{
			name: "migration transfer",
			intent: graphReferenceIntent{
				Purpose: graphReferencePurposeTransfer, Transaction: "fork-1", Operation: "transfer-fork-1",
			},
			want: "fork-1",
		},
		{
			name: "provider claim",
			intent: graphReferenceIntent{
				Purpose: graphReferencePurposeProvider, Transaction: "provider-1", Operation: "provider-1",
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := graphReferenceAuthorizationTransaction(test.intent); got != test.want {
				t.Fatalf("authorization transaction=%q, want %q", got, test.want)
			}
		})
	}
}

func TestGraphReferenceOperationIsBranchScoped(t *testing.T) {
	info := ttcbundle.ContainerInfo{DistributedForkTransactionID: "family-transaction"}
	initial := ttcbundle.BranchInfo{ID: "remote"}
	if got := graphReferenceOperationForBranch(info, initial); got != "" {
		t.Fatalf("initial operation=%q, want no implicit family fallback", got)
	}
	child := ttcbundle.BranchInfo{
		ID: "local", DistributedForkTransactionID: "family-transaction",
		DistributedGraphReferenceOperation: "branch-independent",
	}
	if got := graphReferenceOperationForBranch(info, child); got != "branch-independent" {
		t.Fatalf("child operation=%q, want independent branch identity", got)
	}
}

func TestGraphReferenceIntentSurvivesRenameAndNameReuse(t *testing.T) {
	intent := graphReferenceIntent{
		Transaction: "fork-original", Operation: "branch-reference", Branch: "original-name",
	}
	info := ttcbundle.ContainerInfo{Branches: []ttcbundle.BranchInfo{
		{
			ID: "renamed", DistributedForkTransactionID: "fork-original",
			DistributedGraphReferenceOperation: "branch-reference",
		},
		{
			ID: "original-name", DistributedForkTransactionID: "fork-reused",
			DistributedGraphReferenceOperation: "other-reference",
		},
	}}
	if !containerHasGraphReferenceIntent(info, intent) {
		t.Fatal("renamed branch no longer owns its graph reference intent")
	}
	info.Branches = info.Branches[1:]
	if containerHasGraphReferenceIntent(info, intent) {
		t.Fatal("reused visible name was mistaken for the original branch")
	}
}

func TestPublishedOriginReleasesOnlyItsProviderRoots(t *testing.T) {
	graph, err := ttcsnapshot.Open(filepath.Join(t.TempDir(), "graph"))
	if err != nil {
		t.Fatal(err)
	}
	defer graph.Close()
	first, err := graph.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	firstObject, err := graph.CreateObject(first, "build/first", ttcsnapshot.ObjectKindMemoryNode, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := graph.Seal(first, ttcsnapshot.SnapshotSealedVolatile); err != nil {
		t.Fatal(err)
	}
	second, err := graph.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	secondObject, err := graph.CreateObject(second, "build/second", ttcsnapshot.ObjectKindMemoryNode, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := graph.Seal(second, ttcsnapshot.SnapshotSealedVolatile); err != nil {
		t.Fatal(err)
	}
	bindings := map[string]ttcsnapshot.ObjectID{
		"remote/1/op/00000000":           firstObject,
		"memory/published/resource-0000": firstObject,
		"remote/2/op/00000000":           secondObject,
	}
	if err := graph.RetainRoots(bindings); err != nil {
		t.Fatal(err)
	}
	if err := graph.DeletePins([]string{"build/first", "build/second"}); err != nil {
		t.Fatal(err)
	}
	if err := graph.MarkShared(first); err != nil {
		t.Fatal(err)
	}
	if err := releasePublishedProviderGraphRoots(graph, nil, first, []string{"memory/published/resource-0000"}); err != nil {
		t.Fatal(err)
	}
	if _, ok := graph.Root("remote/1/op/00000000"); ok {
		t.Fatal("published provider root remains")
	}
	if _, ok := graph.Root("memory/published/resource-0000"); ok {
		t.Fatal("published branch-local root remains")
	}
	if _, ok := graph.Object(firstObject); ok {
		t.Fatal("published provider-only object remains in local graph")
	}
	if got, ok := graph.Root("remote/2/op/00000000"); !ok || got != secondObject {
		t.Fatalf("unrelated provider root=(%s,%t), want %s", got, ok, secondObject)
	}
}

func TestGraphReferenceIdentitySurvivesProviderPublication(t *testing.T) {
	left := graphReferenceIntent{
		Version: graphReferenceIntentVersion, Transaction: "tx", Operation: "op", Purpose: graphReferencePurposeBranch, Container: "family", Branch: "branch",
		Groups: []graphReferenceGroup{{Origin: 1, Provider: "node-a", Roots: []cluster.SnapshotRootBinding{{Slot: 0, Object: "0000000000000001-03-0000000000000001"}}}},
	}
	right := left
	right.Groups = append([]graphReferenceGroup(nil), left.Groups...)
	right.Groups[0].Provider = ""
	if !graphReferenceIntentEqualIdentity(left, right) {
		t.Fatal("node-to-shared provider transition changed operation identity")
	}
	right.Groups[0].Roots = []cluster.SnapshotRootBinding{{Slot: 0, Object: "0000000000000001-03-0000000000000002"}}
	if graphReferenceIntentEqualIdentity(left, right) {
		t.Fatal("different root object reused operation identity")
	}
}

// A handoff retried after its branch's rename names the branch by its new
// name, and must resume the intent it recorded under the old one.
func TestGraphReferenceIdentitySurvivesRename(t *testing.T) {
	recorded := graphReferenceIntent{
		Version: graphReferenceIntentVersion, Transaction: "tx", Operation: "handoff-tx-0000000000000001",
		Purpose: graphReferencePurposeBranch, Container: "family", Branch: "remote1",
		Groups: []graphReferenceGroup{{Origin: 1, Roots: []cluster.SnapshotRootBinding{{Slot: 0, Object: "0000000000000001-03-0000000000000001"}}}},
	}
	retry := recorded
	retry.Branch = "renamed"
	if !graphReferenceIntentEqualIdentity(recorded, retry) {
		t.Fatal("a retry after the branch's rename was refused its own intent")
	}
	retry.Container = "other-family"
	if graphReferenceIntentEqualIdentity(recorded, retry) {
		t.Fatal("another family's operation reused the intent's identity")
	}
}

func TestGraphReferenceTransferLifetimeFollowsTransaction(t *testing.T) {
	intent := graphReferenceIntent{Purpose: graphReferencePurposeTransfer, State: "active"}
	for _, state := range []cluster.TransactionState{cluster.TransactionPreparing, cluster.TransactionTargetPaused, cluster.TransactionPublished, cluster.TransactionDraining, cluster.TransactionFailed} {
		if graphReferenceIntentShouldRelease(intent, &cluster.Transaction{State: state}, nil, false) {
			t.Fatalf("transfer intent released in %s", state)
		}
	}
	for _, state := range []cluster.TransactionState{cluster.TransactionIndependent, cluster.TransactionCanceled} {
		if !graphReferenceIntentShouldRelease(intent, &cluster.Transaction{State: state}, nil, true) {
			t.Fatalf("transfer intent retained in %s", state)
		}
	}
	if graphReferenceIntentShouldRelease(intent, nil, os.ErrNotExist, false) {
		t.Fatal("transfer intent released while transaction authority was unavailable")
	}
	branch := graphReferenceIntent{Purpose: graphReferencePurposeBranch, State: "active", Transaction: "fork-1", Operation: "fork-1"}
	for _, state := range []cluster.TransactionState{
		cluster.TransactionPreparing,
		cluster.TransactionTargetReserved,
		cluster.TransactionSourceCaptured,
		cluster.TransactionTargetRestoring,
	} {
		if graphReferenceIntentShouldRelease(branch, &cluster.Transaction{State: state}, nil, false) {
			t.Fatalf("branch intent released before ownership handoff in %s", state)
		}
	}
	for _, state := range []cluster.TransactionState{
		cluster.TransactionTargetPaused,
		cluster.TransactionPublished,
		cluster.TransactionDraining,
		cluster.TransactionIndependent,
		cluster.TransactionCanceled,
		cluster.TransactionFailed,
	} {
		if !graphReferenceIntentShouldRelease(branch, &cluster.Transaction{State: state}, nil, false) {
			t.Fatalf("orphaned branch intent was retained in %s", state)
		}
	}
	if graphReferenceIntentShouldRelease(branch, nil, errors.New("temporary authority failure"), false) {
		t.Fatal("transient transaction lookup failure released a branch intent")
	}
	if !graphReferenceIntentShouldRelease(branch, nil, os.ErrNotExist, false) {
		t.Fatal("missing transaction and branch retained an unreachable intent")
	}
	if graphReferenceIntentShouldRelease(branch, &cluster.Transaction{State: cluster.TransactionIndependent}, nil, true) {
		t.Fatal("live branch intent was released after transaction independence")
	}
}

// A local fork's references, whether or not a transaction brought its source
// here, are kept exactly as long as the fork is: rehydrated from a durable
// image, a branch has no transaction, and a transaction that brought its
// ancestor may be canceled or retired while the fork lives on.
func TestDescendantGraphReferenceIntentFollowsItsBranch(t *testing.T) {
	for _, intent := range []graphReferenceIntent{
		{Purpose: graphReferencePurposeBranch, State: "active", Transaction: "fork-1", Operation: "branch-2"},
		{Purpose: graphReferencePurposeBranch, State: "active", Operation: "branch-3"},
	} {
		for _, tx := range []*cluster.Transaction{
			nil,
			{State: cluster.TransactionPublished},
			{State: cluster.TransactionIndependent},
			{State: cluster.TransactionCanceled},
			{State: cluster.TransactionFailed},
		} {
			for _, txErr := range []error{nil, os.ErrNotExist} {
				if graphReferenceIntentShouldRelease(intent, tx, txErr, true) {
					t.Fatalf("intent %+v of a live branch released with transaction %+v (%v)", intent, tx, txErr)
				}
				if !graphReferenceIntentShouldRelease(intent, tx, txErr, false) {
					t.Fatalf("intent %+v of a removed branch kept with transaction %+v (%v)", intent, tx, txErr)
				}
			}
		}
	}
	info := ttcbundle.ContainerInfo{
		Branches: []ttcbundle.BranchInfo{{ID: "c", DistributedGraphReferenceOperation: "branch-3"}},
		RuntimeMemoryBackings: []ttcbundle.RuntimeMemoryBacking{{
			ID: "parked", DistributedGraphReferenceOperation: "fork-1",
		}},
	}
	if !containerHasGraphReferenceIntent(info, graphReferenceIntent{Operation: "branch-3"}) {
		t.Fatal("a branch that no transaction produced does not own its intent")
	}
	if !containerHasGraphReferenceIntent(info, graphReferenceIntent{Transaction: "fork-1", Operation: "fork-1"}) {
		t.Fatal("a parked runtime backing does not own the intent its branch did")
	}
	if containerHasGraphReferenceIntent(info, graphReferenceIntent{Operation: "branch-4"}) {
		t.Fatal("an intent nothing records is owned")
	}
	group := []graphReferenceGroup{{Origin: 1, Roots: []cluster.SnapshotRootBinding{{Slot: 0, Object: "0000000000000001-03-0000000000000001"}}}}
	for _, test := range []struct {
		purpose string
		valid   bool
	}{
		{purpose: graphReferencePurposeBranch, valid: true},
		{purpose: graphReferencePurposeTransfer},
	} {
		path := filepath.Join(t.TempDir(), "intent.json")
		intent := graphReferenceIntent{
			Version: graphReferenceIntentVersion, Operation: "branch-3", Purpose: test.purpose,
			Container: "family", Branch: "c", State: "active", Groups: group, CreatedAt: time.Now().UTC(),
		}
		if err := writeDurableJSON(path, &intent); err != nil {
			t.Fatal(err)
		}
		if _, err := readGraphReferenceIntent(path); (err == nil) != test.valid {
			t.Fatalf("reading a %s intent without a transaction: %v, want valid %t", test.purpose, err, test.valid)
		}
	}
}

// The reconciler loads no transaction for an intent that none authorizes,
// and keeps the intents that a branch or a parked runtime backing owns.
func TestReconcileKeepsOwnedGraphReferenceIntents(t *testing.T) {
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
		ID: "family", Name: "family", BundleDir: bundleDir,
		Branches: []ttcbundle.BranchInfo{
			{ID: "c", DistributedGraphReferenceOperation: "branch-c"},
			{ID: "d", DistributedForkTransactionID: "fork-1", DistributedGraphReferenceOperation: "branch-d"},
		},
		RuntimeMemoryBackings: []ttcbundle.RuntimeMemoryBacking{{
			ID: "parked", SnapshotID: 1, MemoryRoots: []string{"root"}, MemoryRootObjects: []string{"0000000000000001-03-0000000000000001"},
			DistributedGraphReferenceOperation: "fork-2",
		}},
	}); err != nil {
		t.Fatal(err)
	}
	group := []graphReferenceGroup{{Origin: 1, Roots: []cluster.SnapshotRootBinding{{Slot: 0, Object: "0000000000000001-03-0000000000000001"}}, Retained: true}}
	intents := []graphReferenceIntent{
		{Operation: "branch-c", Branch: "c"},
		{Transaction: "fork-1", Operation: "branch-d", Branch: "d"},
		{Transaction: "fork-2", Operation: "fork-2", Branch: "parked"},
	}
	paths := make([]string, len(intents))
	for i := range intents {
		intents[i].Version, intents[i].Purpose, intents[i].Container = graphReferenceIntentVersion, graphReferencePurposeBranch, "family"
		intents[i].State, intents[i].Groups, intents[i].CreatedAt = "active", group, time.Now().UTC()
		path, err := graphReferenceIntentPath(root, intents[i].Operation)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := writeDurableJSON(path, &intents[i]); err != nil {
			t.Fatal(err)
		}
		paths[i] = path
	}
	var loaded []string
	backend := &runtimeBackend{dataRoot: root, distributedSource: &distributedSourceRuntime{
		transactions: transactionLoadCatalog{load: func(id string) (*cluster.Transaction, error) {
			loaded = append(loaded, id)
			// The transaction that brought the parked branch here is gone
			// from the authority's history.
			return nil, os.ErrNotExist
		}},
	}}
	if err := backend.reconcileDistributedGraphReferences(true, nil); err != nil {
		t.Fatal(err)
	}
	if len(loaded) != 1 || loaded[0] != "fork-2" {
		t.Fatalf("loaded transactions %q, want only the parked import's", loaded)
	}
	for _, path := range paths {
		if intent, err := readGraphReferenceIntent(path); err != nil || intent.State != "active" {
			t.Fatalf("owned intent %s is %+v (%v)", filepath.Base(path), intent, err)
		}
	}
}

// A starting node is still joining, and a joining node takes no
// shared-reference lease: the start defers a release that only a coordinator
// can take to the node's reference maintenance, its intent kept, instead of
// waiting for a coordinator the cluster cannot elect until the node is ready.
// A release that fails otherwise still fails the start's reconciliation.
func TestStartDefersReleasesNoCoordinatorTakes(t *testing.T) {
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
	record, err := authority.Register(testElasticCapacityRecord("node-a", 0, 1<<60), time.Now(), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if record, err = authority.Transition(record.NodeID, record.Incarnation, cluster.NodeReady, time.Now(), time.Minute); err != nil {
		t.Fatal(err)
	}
	allocation, err := authority.AllocateSnapshotOrigins(record.NodeID, record.Incarnation, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := authority.PublishSnapshotOrigin(record.NodeID, record.Incarnation, allocation.First); err != nil {
		t.Fatal(err)
	}
	// The node starts again, and joins.
	if record, err = authority.Register(testElasticCapacityRecord("node-a", 0, 1<<60), time.Now(), time.Minute); err != nil || record.State != cluster.NodeJoining {
		t.Fatalf("registering again: %+v, %v", record, err)
	}
	if lease, err := authority.AcquireSharedGCLease(record.NodeID, record.Incarnation, 15*time.Second); err == nil {
		t.Fatalf("a joining node took shared-GC lease %+v", lease)
	}

	root := t.TempDir()
	graph, err := ttcsnapshot.Open(filepath.Join(root, "graph"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { graph.Close() })
	backend := &runtimeBackend{
		dataRoot: root, nodeID: "node-a", snapshotGraph: graph,
		distributedSource: &distributedSourceRuntime{authority: authority, incarnation: record.Incarnation},
	}
	// The removals of two branches were interrupted: one released references
	// from the published origin, the other from an origin the authority has
	// never allocated.
	paths := make(map[uint64]string)
	for _, origin := range []uint64{allocation.First, allocation.First + 40} {
		operation := fmt.Sprintf("branch-%d", origin)
		object := fmt.Sprintf("%016x-03-0000000000000001", origin)
		intent := graphReferenceIntent{
			Version: graphReferenceIntentVersion, Purpose: graphReferencePurposeBranch, Operation: operation,
			Container: "family", Branch: operation, State: "releasing", CreatedAt: time.Now().UTC(),
			Groups: []graphReferenceGroup{{Origin: origin, Roots: []cluster.SnapshotRootBinding{{Slot: 0, Object: object}}, Retained: true}},
		}
		path, err := graphReferenceIntentPath(root, operation)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := writeDurableJSON(path, &intent); err != nil {
			t.Fatal(err)
		}
		paths[origin] = path
	}
	started := time.Now()
	var log bytes.Buffer
	err = backend.reconcileDistributedGraphReferences(true, &log)
	if elapsed := time.Since(started); elapsed > 10*time.Second {
		t.Fatalf("the start's reconciliation took %v", elapsed)
	}
	published, unallocated := fmt.Sprintf("%q", fmt.Sprintf("branch-%d", allocation.First)), fmt.Sprintf("%q", fmt.Sprintf("branch-%d", allocation.First+40))
	if err == nil || !strings.Contains(err.Error(), unallocated) || strings.Contains(err.Error(), published) {
		t.Fatalf("the start's reconciliation returned %v, want only the unallocated origin's release", err)
	}
	if !strings.Contains(log.String(), "deferred graph-reference release "+published) || !strings.Contains(log.String(), "no active lease") {
		t.Fatalf("no deferral logged: %q", log.String())
	}
	for origin, path := range paths {
		intent, err := readGraphReferenceIntent(path)
		if err != nil || intent.State != "releasing" || intent.Groups[0].Released {
			t.Fatalf("release of origin %d: %+v (%v), want it pending", origin, intent, err)
		}
	}
}

// joiningNodeFixture is a cluster of two ready compute nodes, node-a and
// node-b, in which node-a allocated snapshot origins; rejoin starts node-a
// again, with retains of a family's branches that a crash interrupted.
type joiningNodeFixture struct {
	authority  *cluster.AuthorityCatalog
	records    map[string]cluster.NodeRecord
	allocation cluster.SnapshotAllocation
	root       string
	backend    *runtimeBackend
	info       ttcbundle.ContainerInfo
}

func newJoiningNodeFixture(t *testing.T, origins uint32) *joiningNodeFixture {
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
	f := &joiningNodeFixture{authority: authority, records: make(map[string]cluster.NodeRecord)}
	for _, id := range []string{"node-a", "node-b"} {
		record, err := authority.Register(testElasticCapacityRecord(id, 0, 1<<60), time.Now(), time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		if record, err = authority.Transition(record.NodeID, record.Incarnation, cluster.NodeReady, time.Now(), time.Minute); err != nil {
			t.Fatal(err)
		}
		f.records[id] = *record
	}
	if f.allocation, err = authority.AllocateSnapshotOrigins("node-a", f.records["node-a"].Incarnation, origins); err != nil {
		t.Fatal(err)
	}
	return f
}

// rejoin starts node-a again: it registers, joining, with the runtime
// backend its start reconciles in, from which node-b is unreachable.
func (f *joiningNodeFixture) rejoin(t *testing.T) {
	t.Helper()
	record, err := f.authority.Register(testElasticCapacityRecord("node-a", 0, 1<<60), time.Now(), time.Minute)
	if err != nil || record.State != cluster.NodeJoining {
		t.Fatalf("registering again: %+v, %v", record, err)
	}
	f.root = t.TempDir()
	graph, err := ttcsnapshot.Open(filepath.Join(f.root, "graph"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { graph.Close() })
	f.backend = &runtimeBackend{
		dataRoot: f.root, nodeID: "node-a", snapshotGraph: graph,
		distributedSource: &distributedSourceRuntime{
			authority: f.authority, incarnation: record.Incarnation,
			// Nothing listens on port 1: node-b, if it coordinates, is
			// unreachable.
			peers: map[string]*cluster.Client{"node-b": {BaseURL: "http://127.0.0.1:1", HTTP: &http.Client{Timeout: time.Second}}},
		},
	}
	f.info = ttcbundle.ContainerInfo{ID: "family", Name: "family", BundleDir: filepath.Join(f.root, "containers", "family", "bundle")}
}

// retain records a retain by a branch of the family, operation, of a root of
// each of origins, which a crash interrupted. It returns the operation, quoted,
// and the path of its intent.
func (f *joiningNodeFixture) retain(t *testing.T, operation string, origins ...uint64) (string, string) {
	t.Helper()
	f.info.Branches = append(f.info.Branches, ttcbundle.BranchInfo{ID: operation, State: "running", DistributedGraphReferenceOperation: operation})
	intent := graphReferenceIntent{
		Version: graphReferenceIntentVersion, Purpose: graphReferencePurposeBranch, Operation: operation,
		Container: "family", Branch: operation, State: "retaining", CreatedAt: time.Now().UTC(),
	}
	for _, origin := range origins {
		object := fmt.Sprintf("%016x-03-0000000000000001", origin)
		intent.Groups = append(intent.Groups, graphReferenceGroup{Origin: origin, Roots: []cluster.SnapshotRootBinding{{Slot: 0, Object: object}}})
	}
	path, err := graphReferenceIntentPath(f.root, operation)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := writeDurableJSON(path, &intent); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(f.info.BundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.info.BundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeCurrentBundleFixture(filepath.Join(f.root, "containers", "family", "container.json"), f.info); err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("%q", operation), path
}

// reconcile is node-a's start's reconciliation; it returns what it logged.
func (f *joiningNodeFixture) reconcile(t *testing.T) (string, error) {
	t.Helper()
	started := time.Now()
	var log bytes.Buffer
	err := f.backend.reconcileDistributedGraphReferences(true, &log)
	if elapsed := time.Since(started); elapsed > 10*time.Second {
		t.Fatalf("the start's reconciliation took %v", elapsed)
	}
	return log.String(), err
}

// A start defers a retain that a crash interrupted while no coordinator holds
// the shared-GC lease, as it defers a release: the cluster's last compute
// node, killed in a retain of its remote fork's handoff and started again
// alone once its lease had run out, waited for a coordinator that only a
// ready node can be, and failed, "resuming graph reference retain ...: shared
// reference coordinator has no active lease", on every start. No origin is
// collected without a coordinator, and the next one's ledger counts the
// retaining claim. While a coordinator holds the lease, a retain it cannot
// take is not deferred, nor is one that fails otherwise: the start fails.
func TestStartDefersRetainsWhileNoCoordinatorHoldsTheLease(t *testing.T) {
	f := newJoiningNodeFixture(t, 1)
	if err := f.authority.PublishSnapshotOrigin("node-a", f.records["node-a"].Incarnation, f.allocation.First); err != nil {
		t.Fatal(err)
	}
	f.rejoin(t)
	retaining := func(path string) {
		t.Helper()
		if intent, err := readGraphReferenceIntent(path); err != nil || intent.State != "retaining" || intent.Groups[0].Retained {
			t.Fatalf("the interrupted retain: %+v (%v), want it retaining", intent, err)
		}
	}

	// Two branches of the family retain roots: one of the published origin,
	// one of an origin the authority never allocated. A crash interrupted
	// each retain. No coordinator: the start defers the retain from the
	// published origin.
	published, publishedPath := f.retain(t, fmt.Sprintf("branch-%d", f.allocation.First), f.allocation.First)
	log, err := f.reconcile(t)
	if err != nil {
		t.Fatalf("the start's reconciliation, no coordinator holding the lease: %v", err)
	}
	if !strings.Contains(log, "deferred graph-reference retain "+published) || !strings.Contains(log, "no active lease") {
		t.Fatalf("no deferral logged: %q", log)
	}
	retaining(publishedPath)

	// A retain that fails otherwise fails the start.
	unallocated, unallocatedPath := f.retain(t, fmt.Sprintf("branch-%d", f.allocation.First+40), f.allocation.First+40)
	if _, err := f.reconcile(t); err == nil || !strings.Contains(err.Error(), unallocated) {
		t.Fatalf("the start's reconciliation returned %v, want the unallocated origin's retain", err)
	}
	if err := os.Remove(unallocatedPath); err != nil {
		t.Fatal(err)
	}

	// node-b holds the lease and is unreachable: the start fails.
	if _, err := f.authority.AcquireSharedGCLease("node-b", f.records["node-b"].Incarnation, 15*time.Second); err != nil {
		t.Fatal(err)
	}
	if log, err := f.reconcile(t); err == nil || !strings.Contains(err.Error(), published) || strings.Contains(log, "deferred graph-reference retain") {
		t.Fatalf("the start's reconciliation, an unreachable coordinator holding the lease: %v, %q", err, log)
	}
	retaining(publishedPath)
}

// A start settles the part of a retain a crash interrupted whose origin died
// since: the shared GC retired it, or its provider abandoned it. A node
// killed in a retain of its remote fork's handoff, and started again after
// its node lease had run out, found the handoff's origin retired by a
// coordinator that counted no claim of the node gone offline, and failed,
// "resuming graph reference retain ...: file does not exist", on every start.
// The start names what it settles; the rest of the retain is made, or
// deferred, as any other.
func TestStartSettlesRetainsFromDeadOrigins(t *testing.T) {
	f := newJoiningNodeFixture(t, 3)
	incarnation := f.records["node-a"].Incarnation
	published, abandoned, retired := f.allocation.First, f.allocation.First+1, f.allocation.First+2
	for _, origin := range []uint64{published, retired} {
		if err := f.authority.PublishSnapshotOrigin("node-a", incarnation, origin); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.authority.AbandonSnapshotOrigin("node-a", incarnation, abandoned); err != nil {
		t.Fatal(err)
	}
	lease, err := f.authority.AcquireSharedGCLease("node-b", f.records["node-b"].Incarnation, 15*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.authority.RetireSharedSnapshot(lease, retired); err != nil {
		t.Fatal(err)
	}
	if err := f.authority.ReleaseSharedGCLease(lease); err != nil {
		t.Fatal(err)
	}
	f.rejoin(t)
	settled := func(operation string, origin uint64) string {
		return fmt.Sprintf("ttcd: warning: graph-reference retain %s leaves out snapshot origins [%d], which the shared GC retired or their providers abandoned", operation, origin)
	}
	intentOf := func(path string) graphReferenceIntent {
		t.Helper()
		intent, err := readGraphReferenceIntent(path)
		if err != nil {
			t.Fatal(err)
		}
		return intent
	}

	// One retain is of the published origin and the abandoned one, another
	// of the retired origin, and a third of the published origin, which it
	// made, and the retired one. No coordinator: the start settles the dead
	// origins' groups, and defers the rest.
	mixed, mixedPath := f.retain(t, "branch-mixed", published, abandoned)
	gone, gonePath := f.retain(t, "branch-gone", retired)
	half, halfPath := f.retain(t, "branch-half", published, retired)
	made := intentOf(halfPath)
	made.Groups[0].Retained = true
	if err := writeDurableJSON(halfPath, &made); err != nil {
		t.Fatal(err)
	}
	log, err := f.reconcile(t)
	if err != nil {
		t.Fatalf("the start's reconciliation, with retains from dead origins: %v", err)
	}
	for _, want := range []string{settled(mixed, abandoned), settled(gone, retired), settled(half, retired), "deferred graph-reference retain " + mixed} {
		if strings.Count(log, want) != 1 {
			t.Fatalf("the start logged %q, want %q once", log, want)
		}
	}
	if intent := intentOf(mixedPath); intent.State != "retaining" || intent.Groups[0].Retained || intent.Groups[0].Released || intent.Groups[1].Retained || !intent.Groups[1].Released {
		t.Fatalf("the retain from a live and a dead origin is %+v, want the dead one's group released and the rest retaining", intent)
	}
	if intent := intentOf(gonePath); intent.State != "active" || intent.Groups[0].Retained || !intent.Groups[0].Released {
		t.Fatalf("the retain from a dead origin alone is %+v, want it active, its group released", intent)
	}
	if intent := intentOf(halfPath); intent.State != "active" || !intent.Groups[0].Retained || intent.Groups[0].Released || intent.Groups[1].Retained || !intent.Groups[1].Released {
		t.Fatalf("the retain made from a live origin and not from a dead one is %+v, want it active, the dead one's group released", intent)
	}
	if claims := snapshotReferenceClaims(intentOf(mixedPath), nil); len(claims) != 1 || claims[0].Origin != published {
		t.Fatalf("the settled retain claims %+v, want the published origin's root alone", claims)
	}

	// The next start settles nothing again.
	if log, err := f.reconcile(t); err != nil || strings.Contains(log, "leaves out") || !strings.Contains(log, "deferred graph-reference retain "+mixed) {
		t.Fatalf("the next start: %v, %q", err, log)
	}

	// node-b coordinates, unreachable: a retain from a dead origin alone is
	// settled with no word to it.
	if err := os.Remove(mixedPath); err != nil {
		t.Fatal(err)
	}
	if _, err := f.authority.AcquireSharedGCLease("node-b", f.records["node-b"].Incarnation, 15*time.Second); err != nil {
		t.Fatal(err)
	}
	again, againPath := f.retain(t, "branch-again", abandoned)
	if log, err := f.reconcile(t); err != nil || !strings.Contains(log, settled(again, abandoned)) {
		t.Fatalf("the start's reconciliation, a coordinator holding the lease: %v, %q", err, log)
	}
	if intent := intentOf(againPath); intent.State != "active" || !intent.Groups[0].Released {
		t.Fatalf("the retain from an abandoned origin is %+v, want it active, its group released", intent)
	}
}

func TestGraphHandoffIntentIsKeptUntilRecorded(t *testing.T) {
	handoff := graphReferenceIntent{
		Purpose: graphReferencePurposeBranch, State: "active",
		Transaction: "tx", Operation: graphHandoffReferenceOperation("tx", 233),
	}
	if graphReferenceIntentShouldRelease(handoff, &cluster.Transaction{State: cluster.TransactionPublished}, nil, false) {
		t.Fatal("a graph handoff's intent was released before the branch recorded it")
	}
	for _, state := range []cluster.TransactionState{
		cluster.TransactionTargetPaused,
		cluster.TransactionDraining,
		cluster.TransactionIndependent,
		cluster.TransactionCanceled,
		cluster.TransactionFailed,
	} {
		if !graphReferenceIntentShouldRelease(handoff, &cluster.Transaction{State: state}, nil, false) {
			t.Fatalf("orphaned graph handoff intent was retained in %s", state)
		}
	}
	other := handoff
	other.Operation = graphHandoffReferenceOperation("other", 233)
	if !graphReferenceIntentShouldRelease(other, &cluster.Transaction{State: cluster.TransactionPublished}, nil, false) {
		t.Fatal("another transaction's orphaned handoff intent was retained")
	}
}

func TestGraphReferenceIntentRejectsOldVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "intent.json")
	legacy := `{"version":1,"transaction":"tx","operation":"op","container":"family","branch":"child","state":"active","groups":[{"origin":1,"roots":[{"slot":0,"object":"0000000000000001-03-0000000000000001"}]}]}`
	if err := os.WriteFile(path, []byte(legacy), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := readGraphReferenceIntent(path); err == nil {
		t.Fatal("old graph reference intent was accepted")
	}
}

func TestSharedReferenceCoordinatorTransitionClassification(t *testing.T) {
	for _, message := range []string{
		"shared reference coordinator has no active lease",
		"cluster peer: this daemon does not hold an active shared reference lease",
		"shared reference lease is stale",
		"cluster target node \"node-a\" is ready or its lease has expired",
		"snapshot 17 references are frozen for authority handoff",
		"snapshot 17 objects are frozen for authority handoff",
	} {
		if !isSharedReferenceCoordinatorTransition(errors.New(message)) {
			t.Fatalf("%q was not classified as coordinator turnover", message)
		}
	}
	if isSharedReferenceCoordinatorTransition(errors.New("snapshot root is missing")) {
		t.Fatal("permanent graph corruption was classified as coordinator turnover")
	}
}

// A publication asks its node's coordinator election to try for the lease at
// once without waiting on it, however often it asks; the election hears it
// once, and a node without a service is asked nothing.
func TestCoordinatorElectionIsAskedWithoutWaiting(t *testing.T) {
	s := newSharedReferenceService(t.TempDir(), t.TempDir(), "node-a", "incarnation-a", nil, nil, nil, nil)
	for i := 0; i < 3; i++ {
		s.electCoordinator()
	}
	select {
	case <-s.elections():
	default:
		t.Fatal("the election was not asked")
	}
	select {
	case <-s.elections():
		t.Fatal("asked three times at once, the election heard it twice")
	default:
	}
	if s.activeFor(cluster.SharedGCLease{Generation: 1}) {
		t.Error("a service whose ledger is not open is active")
	}
	var none *sharedReferenceService
	none.electCoordinator()
	if none.elections() != nil || none.activeFor(cluster.SharedGCLease{Generation: 1}) {
		t.Error("no service has an election or an open ledger")
	}
}

func TestSharedRootReleaseSurvivesCoordinatorReceiptLoss(t *testing.T) {
	ledger := ttcsnapshot.NewReferenceLedger()
	origin := ttcsnapshot.SnapshotID(17)
	object := ttcsnapshot.Object{ID: ttcsnapshot.ObjectID{Snapshot: origin, Kind: ttcsnapshot.ObjectKindMemoryNode, Ordinal: 1}}
	if err := ledger.ImportOrigin(origin, []ttcsnapshot.Object{object}, map[string]ttcsnapshot.ObjectID{"root/source": object.ID}); err != nil {
		t.Fatal(err)
	}
	name := "remote/17/branch-test/00000000"
	roots := map[string]ttcsnapshot.ObjectID{name: object.ID}
	if err := applySharedRootMutation(ledger, []string{name}, roots, "retain", true); err != nil {
		t.Fatal(err)
	}
	if err := applySharedRootMutation(ledger, []string{name}, roots, "release", false); err != nil {
		t.Fatal(err)
	}
	// A rebuilt coordinator has the resulting reference set, but not the old
	// release receipt. Replaying the branch intent must still be a no-op.
	rebuilt := ttcsnapshot.NewReferenceLedger()
	objects, references, ok := ledger.OriginManifest(origin)
	if !ok {
		t.Fatal("released origin disappeared before coordinator rebuild")
	}
	if err := rebuilt.ImportOrigin(origin, objects, references); err != nil {
		t.Fatal(err)
	}
	if err := applySharedRootMutation(rebuilt, []string{name}, roots, "release", false); err != nil {
		t.Fatalf("release replay after coordinator rebuild: %v", err)
	}
}

func TestSharedSingleReleaseSurvivesCoordinatorReceiptLoss(t *testing.T) {
	ledger := ttcsnapshot.NewReferenceLedger()
	origin := ttcsnapshot.SnapshotID(23)
	object := ttcsnapshot.Object{ID: ttcsnapshot.ObjectID{Snapshot: origin, Kind: ttcsnapshot.ObjectKindMemoryNode, Ordinal: 1}}
	if err := ledger.ImportOrigin(origin, []ttcsnapshot.Object{object}, map[string]ttcsnapshot.ObjectID{"root/source": object.ID}); err != nil {
		t.Fatal(err)
	}
	name := "root/memory/branch-test"
	if err := applySharedReferenceMutation(ledger, "retain-single", name, object.ID, true); err != nil {
		t.Fatal(err)
	}
	if err := applySharedReferenceMutation(ledger, "release-single", name, object.ID, false); err != nil {
		t.Fatal(err)
	}
	if err := applySharedReferenceMutation(ledger, "release-single-replayed", name, object.ID, false); err != nil {
		t.Fatalf("release replay against an absent exact name: %v", err)
	}
	if err := applySharedReferenceMutation(ledger, "retain-conflict", name, object.ID, true); err != nil {
		t.Fatal(err)
	}
	wrong := ttcsnapshot.ObjectID{Snapshot: origin, Kind: ttcsnapshot.ObjectKindMemoryNode, Ordinal: 2}
	if err := applySharedReferenceMutation(ledger, "release-wrong-object", name, wrong, false); err == nil {
		t.Fatal("release of a conflicting live binding succeeded")
	}
}

// rebuildFixture is a cluster of one node, node-a, whose authority has a
// shared origin published with one object, kept.
type rebuildFixture struct {
	authority             *cluster.AuthorityCatalog
	incarnation           string
	origin                ttcsnapshot.SnapshotID
	kept                  ttcsnapshot.ObjectID
	sharedRoot, localRoot string
	packs                 *ttcsnapshot.SharedPackStore
	graph                 *ttcsnapshot.Store
}

func newRebuildFixture(t *testing.T) *rebuildFixture {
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
	record, err := authority.Register(testElasticCapacityRecord("node-a", 0, 1<<60), time.Now(), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if record, err = authority.Transition(record.NodeID, record.Incarnation, cluster.NodeReady, time.Now(), time.Minute); err != nil {
		t.Fatal(err)
	}
	allocation, err := authority.AllocateSnapshotOrigins("node-a", record.Incarnation, 1)
	if err != nil {
		t.Fatal(err)
	}
	origin := ttcsnapshot.SnapshotID(allocation.First)

	// The origin, published with one object.
	sharedRoot, localRoot := t.TempDir(), t.TempDir()
	graph, err := ttcsnapshot.Open(filepath.Join(localRoot, "graph"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { graph.Close() })
	local, err := ttcsnapshot.OpenLocalDataStore(filepath.Join(localRoot, "local"))
	if err != nil {
		t.Fatal(err)
	}
	packs, err := ttcsnapshot.OpenSharedPackStore(filepath.Join(sharedRoot, "snapshot-packs"))
	if err != nil {
		t.Fatal(err)
	}
	if err := graph.AdoptWorking(origin); err != nil {
		t.Fatal(err)
	}
	kept, err := graph.CreateObject(origin, "construction/kept", ttcsnapshot.ObjectKindMetadata, []byte("kept"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := graph.Seal(origin, ttcsnapshot.SnapshotSealedLocal); err != nil {
		t.Fatal(err)
	}
	if err := packs.Publish(context.Background(), graph, origin, local); err != nil {
		t.Fatal(err)
	}
	if err := authority.PublishSnapshotOrigin("node-a", record.Incarnation, uint64(origin)); err != nil {
		t.Fatal(err)
	}
	return &rebuildFixture{
		authority: authority, incarnation: record.Incarnation, origin: origin, kept: kept,
		sharedRoot: sharedRoot, localRoot: localRoot, packs: packs, graph: graph,
	}
}

// coordinator returns the fixture's node's shared reference service, which
// names what it leaves out on log, and the shared-GC lease it takes.
func (f *rebuildFixture) coordinator(t *testing.T, log *bytes.Buffer) (*sharedReferenceService, cluster.SharedGCLease) {
	t.Helper()
	service := newSharedReferenceService(f.sharedRoot, f.localRoot, "node-a", f.incarnation, f.authority, f.packs, f.graph, &distributedSourceRuntime{})
	service.stderr = log
	lease, err := f.authority.AcquireSharedGCLease("node-a", f.incarnation, 15*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	return service, lease
}

// A node's claim on an object that its shared origin no longer holds keeps
// nothing, and a coordinator's rebuild leaves it out. The claim failed every
// rebuild, "owned object ... cannot be retained", and with them the cluster's
// shared GC and every publication, for good. A node whose remote fork had
// been rehydrated failed its start, "graph memory handoff failed", and went
// offline: the coordinator collected the fork's handoff root, which only the
// node's claims had kept, and compacted it out of the origin's pack, and the
// node started again with the claims.
func TestCoordinatorRebuildLeavesOutClaimsOnCollectedObjects(t *testing.T) {
	f := newRebuildFixture(t)
	origin, kept := f.origin, f.kept
	// The node's claims: one on the kept object, and one on an object the
	// origin's pack no longer holds, its release not yet recorded.
	collected := ttcsnapshot.ObjectID{Snapshot: origin, Ordinal: 0x97, Kind: ttcsnapshot.ObjectKindMemoryNode}
	claim := func(operation, state string, object ttcsnapshot.ObjectID) string {
		t.Helper()
		intent := graphReferenceIntent{
			Version: graphReferenceIntentVersion, Purpose: graphReferencePurposeBranch, Transaction: "fork-1", Operation: operation,
			Container: "family", Branch: "f", State: state, CreatedAt: time.Now().UTC(),
			Groups: []graphReferenceGroup{{Origin: uint64(origin), Roots: []cluster.SnapshotRootBinding{{Slot: 0, Object: object.String()}}, Retained: true}},
		}
		path, err := graphReferenceIntentPath(f.localRoot, operation)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := writeDurableJSON(path, &intent); err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("remote/%d/%s/00000000", origin, operation)
	}
	keptName := claim("branch-kept", "active", kept)
	collectedName := claim("handoff-fork-1-collected", "releasing", collected)

	var log bytes.Buffer
	service, lease := f.coordinator(t, &log)
	if err := service.activate(lease); err != nil {
		t.Fatalf("activating the coordinator with a claim on a collected object: %v", err)
	}
	var references map[string]ttcsnapshot.ObjectID
	if err := service.withLedger(func(ledger *ttcsnapshot.ReferenceLedger) error {
		references = ledger.References()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got, ok := references[keptName]; !ok || got != kept {
		t.Fatalf("the rebuilt ledger's references are %v, want %q on %s", references, keptName, kept)
	}
	if got, ok := references[collectedName]; ok {
		t.Fatalf("the rebuilt ledger retained %q on %s", collectedName, got)
	}
	want := fmt.Sprintf("ttcd: warning: shared reference claim %q names object %s, which shared origin %d no longer holds; the claim keeps nothing\n", collectedName, collected, origin)
	if log.String() != want {
		t.Fatalf("the rebuild logged %q, want %q", log.String(), want)
	}
	// The claim's release, which waited for a coordinator, finishes.
	if err := service.mutateRoots(origin, "handoff-fork-1-collected", []cluster.SnapshotRootBinding{{Slot: 0, Object: collected.String()}}, false); err != nil {
		t.Fatalf("releasing the claim on the collected object: %v", err)
	}
}

// A durable branch's root that names an object its shared origin no longer
// holds keeps nothing, and a coordinator's rebuild and its passes leave it
// out, naming it once. It failed every rebuild and every pass, "owned object
// ... cannot be retained", and with them the cluster's shared GC, every
// publication and the stop of the coordinator's node, for good: a remote
// fork's filesystem diff base, which only its node's claim kept, was
// collected while the node was offline, and the fork's next dehydration
// published a cold manifest that names it.
func TestCoordinatorLeavesOutColdRootsOfCollectedObjects(t *testing.T) {
	f := newRebuildFixture(t)
	collected := ttcsnapshot.ObjectID{Snapshot: f.origin, Ordinal: 0x51, Kind: ttcsnapshot.ObjectKindMetadata}
	// The fork's dehydration: its tree's root is the kept object, and its
	// diff base the collected one.
	const source = "/run/ttc/rootfs-upper"
	filesystem := coldFilesystemSnapshot{
		Root: cluster.FilesystemRootDescriptor{
			Source: source, RepositoryID: "repository", RestoreID: "repository", BranchID: "ttc-publish-1",
			Root: f.kept.String(), BaseRoot: collected.String(), NextInode: 10,
		},
		Origins: []uint64{uint64(f.origin)},
	}
	manifest := coldBranchManifest{
		Version: 5, Container: "fork-1", Branch: "f", PublicationID: "publication-1", Kind: "stop",
		CreatedAt: time.Now().UTC(), Filesystems: []coldFilesystemSnapshot{filesystem},
	}
	path := coldManifestPath(f.sharedRoot, manifest.Container, manifest.Branch, manifest.PublicationID)
	if err := writeDurableJSON(path, &manifest); err != nil {
		t.Fatal(err)
	}
	relative, err := filepath.Rel(f.sharedRoot, path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.authority.Create(cluster.PlacementRecord{
		FamilyID: "fork-1", BranchID: "f", PhysicalContainer: "fork-1", PhysicalBranch: "f",
		OwnerNode: "node-a", OwnerIncarnation: f.incarnation, State: cluster.PlacementRunning,
	}, time.Now()); err != nil {
		t.Fatal(err)
	}
	roots := cluster.DurableRoots{FilesystemRoot: relative}
	if _, err := f.authority.EnsurePublicationReady("fork-1", "f", manifest.PublicationID, "exited", roots); err != nil {
		t.Fatal(err)
	}
	if _, err := f.authority.CommitPublication("fork-1", "f", manifest.PublicationID, roots, "node-a", f.incarnation, nil); err != nil {
		t.Fatal(err)
	}
	// The names of the branch's roots, the tree's and the base's.
	names, err := coldFilesystemRootReferences(&cluster.AuthorityState{NextSnapshotID: uint64(f.origin) + 1, SharedOrigins: map[uint64]bool{uint64(f.origin): true}},
		coldBranchReferenceIdentity("fork-1", "f", manifest.PublicationID), filesystem)
	if err != nil || len(names) != 2 {
		t.Fatalf("the branch's root names are (%v, %v), want two", names, err)
	}
	var treeName, baseName string
	for name, object := range names {
		if object == f.kept {
			treeName = name
		} else {
			baseName = name
		}
	}

	var log bytes.Buffer
	service, lease := f.coordinator(t, &log)
	if err := service.activate(lease); err != nil {
		t.Fatalf("activating the coordinator with a branch root on a collected object: %v", err)
	}
	check := func(when string) {
		t.Helper()
		var references map[string]ttcsnapshot.ObjectID
		if err := service.withLedger(func(ledger *ttcsnapshot.ReferenceLedger) error {
			references = ledger.References()
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if got := references[treeName]; got != f.kept {
			t.Fatalf("%s, the ledger's references are %v, want the tree's root %s as %q", when, references, f.kept, treeName)
		}
		if got, ok := references[baseName]; ok {
			t.Fatalf("%s, the ledger retained the diff base as %s", when, got)
		}
	}
	check("after the rebuild")
	// The coordinator's passes go on, as its node's stop then does.
	for pass := 1; pass <= 2; pass++ {
		if _, err := service.collectAndRetire(context.Background(), lease, 64); err != nil {
			t.Fatalf("collection pass %d: %v", pass, err)
		}
	}
	check("after two collection passes")
	want := fmt.Sprintf("ttcd: warning: the diff base of filesystem %q of branch \"f\" of \"fork-1\" is object %s, which shared origin %d no longer holds; the shared GC leaves it out\n", source, collected, f.origin)
	if log.String() != want {
		t.Fatalf("the coordinator logged %q, want %q", log.String(), want)
	}
}

func TestSharedReferenceBatchesLargeReconciliation(t *testing.T) {
	ledger := ttcsnapshot.NewReferenceLedger()
	origin := ttcsnapshot.SnapshotID(29)
	object := ttcsnapshot.Object{ID: ttcsnapshot.ObjectID{Snapshot: origin, Kind: ttcsnapshot.ObjectKindMemoryNode, Ordinal: 1}}
	references := make(map[string]ttcsnapshot.ObjectID, 2050)
	mutations := make([]ttcsnapshot.SnapshotReferenceMutation, 0, 2050)
	for i := 0; i < 2050; i++ {
		name := fmt.Sprintf("edge/page/%04x", i)
		references[name] = object.ID
		mutations = append(mutations, ttcsnapshot.SnapshotReferenceMutation{
			Operation: fmt.Sprintf("release-page-%04x", i), Name: name, Object: object.ID,
		})
	}
	if err := ledger.ImportOrigin(origin, []ttcsnapshot.Object{object}, references); err != nil {
		t.Fatal(err)
	}
	if err := applySharedReferenceBatches(ledger, mutations); err != nil {
		t.Fatal(err)
	}
	if got := len(ledger.References()); got != 0 {
		t.Fatalf("references after batched release = %d, want 0", got)
	}
}

func TestSnapshotReferenceInventoryReservesEveryUnreleasedGroup(t *testing.T) {
	localRoot := t.TempDir()
	service := &sharedReferenceService{localRoot: localRoot, nodeID: "node-a", incarnation: "boot-a"}
	intent := graphReferenceIntent{
		Version: graphReferenceIntentVersion, Transaction: "tx", Operation: "branch-op", Purpose: graphReferencePurposeBranch,
		Container: "family", Branch: "branch", State: "releasing", CreatedAt: time.Unix(1, 0),
		Groups: []graphReferenceGroup{
			{Origin: 1, Roots: []cluster.SnapshotRootBinding{{Slot: 0, Object: "0000000000000001-03-0000000000000001"}}},
			{Origin: 2, Roots: []cluster.SnapshotRootBinding{{Slot: 1, Object: "0000000000000002-03-0000000000000001"}}, Retained: true},
			{Origin: 3, Roots: []cluster.SnapshotRootBinding{{Slot: 2, Object: "0000000000000003-03-0000000000000001"}}, Retained: true, Released: true},
		},
	}
	path, err := graphReferenceIntentPath(localRoot, intent.Operation)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeDurableJSON(path, &intent); err != nil {
		t.Fatal(err)
	}
	inventory, err := service.SnapshotReferenceInventory(context.Background(), "coordinator")
	if err != nil {
		t.Fatal(err)
	}
	claims := inventory.Claims
	if inventory.NodeID != "node-a" || inventory.Incarnation != "boot-a" {
		t.Fatalf("inventory identity=%s/%s, want node-a/boot-a", inventory.NodeID, inventory.Incarnation)
	}
	if len(claims) != 2 || claims[0].Origin != 1 || claims[1].Origin != 2 || claims[0].Operation != intent.Operation || len(claims[0].Roots) != 1 || claims[0].Roots[0] != intent.Groups[0].Roots[0] || claims[1].Roots[0] != intent.Groups[1].Roots[0] {
		t.Fatalf("claims=%+v, want unreleased origins 1 and 2", claims)
	}
}

func TestProviderClaimKeepsTheNodesOwnReferences(t *testing.T) {
	localRoot := t.TempDir()
	service := &sharedReferenceService{localRoot: localRoot, nodeID: "node-a", incarnation: "boot-a"}
	publisher := &branchPublisher{nodeID: "node-a", sharedRefs: service}
	object := func(text string) ttcsnapshot.ObjectID {
		id, err := ttcsnapshot.ParseObjectID(text)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	live := object("0000000000000007-03-0000000000000001")
	pinned := object("0000000000000007-03-0000000000000002")
	references := map[string]ttcsnapshot.ObjectID{
		// Two live branches forked from one another share their roots.
		"root/memory/branch/a/resource-0000": live,
		"root/memory/branch/b/resource-0000": live,
		"pin/observe/reader":                 pinned,
		// A consumer keeps its own claim, and the ledger counts bridge edges.
		"root/remote/7/branch-op/00000000":                      pinned,
		"root/bridge/edge/0000000000000009-03-0000000000000001": pinned,
	}
	path, err := publisher.recordProviderReferences(7, "", references)
	if err != nil || path == "" {
		t.Fatalf("recordProviderReferences = %q, %v", path, err)
	}
	intent, err := readGraphReferenceIntent(path)
	if err != nil {
		t.Fatal(err)
	}
	want := []cluster.SnapshotRootBinding{{Slot: 0, Object: live.String()}, {Slot: 1, Object: pinned.String()}}
	if intent.Purpose != graphReferencePurposeProvider || intent.State != "retaining" || len(intent.Groups) != 1 ||
		intent.Groups[0].Origin != 7 || intent.Groups[0].Provider != "node-a" || fmt.Sprint(intent.Groups[0].Roots) != fmt.Sprint(want) {
		t.Fatalf("claim = %+v, want the two own objects of origin 7", intent)
	}
	if graphReferenceAuthorizationTransaction(intent) != "" {
		t.Fatal("a provider claim names a transaction to authorize")
	}
	// A retried handoff finds the claim it recorded.
	if again, err := publisher.recordProviderReferences(7, "", references); err != nil || again != path {
		t.Fatalf("recording again = %q, %v; want %q", again, err, path)
	}
	// A repository's claim on the same origin is another.
	if other, err := publisher.recordProviderReferences(7, "/repositories/rootfs", references); err != nil || other == "" || other == path {
		t.Fatalf("repository claim = %q, %v", other, err)
	}
	inventory, err := service.SnapshotReferenceInventory(context.Background(), "coordinator")
	if err != nil {
		t.Fatal(err)
	}
	if len(inventory.Claims) != 2 || inventory.Claims[0].Origin != 7 || inventory.Claims[1].Origin != 7 {
		t.Fatalf("inventory claims = %+v, want both claims on origin 7", inventory.Claims)
	}
	// A graph with no references of its own claims nothing.
	if none, err := publisher.recordProviderReferences(8, "", map[string]ttcsnapshot.ObjectID{
		"root/remote/8/branch-op/00000000": object("0000000000000008-03-0000000000000001"),
	}); err != nil || none != "" {
		t.Fatalf("claim without own references = %q, %v", none, err)
	}
}

// A capture claim is the node's, is reported to the coordinator like any
// claim, and is kept while the node's memory graph refers to an origin its
// image reaches.
func TestCaptureClaim(t *testing.T) {
	localRoot := t.TempDir()
	graph, err := ttcsnapshot.Open(filepath.Join(t.TempDir(), "graph"))
	if err != nil {
		t.Fatal(err)
	}
	defer graph.Close()
	origin, err := graph.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := graph.CreateObject(origin, "capture/adopted/0/held/x", ttcsnapshot.ObjectKindMetadata, nil, nil); err != nil {
		t.Fatal(err)
	}
	operation := captureClaimPrefix + "0000000000000007-op"
	path, err := graphReferenceIntentPath(localRoot, operation)
	if err != nil {
		t.Fatal(err)
	}
	intent := graphReferenceIntent{
		Version: graphReferenceIntentVersion, Transaction: operation, Operation: operation,
		Purpose: graphReferencePurposeCapture, State: "active", CreatedAt: time.Now().UTC(),
		Groups:  []graphReferenceGroup{{Origin: 7, Roots: []cluster.SnapshotRootBinding{{Slot: 0, Object: "0000000000000007-04-0000000000000001"}}, Retained: true}},
		Origins: []uint64{7, uint64(origin)},
	}
	if err := writeDurableJSON(path, &intent); err != nil {
		t.Fatal(err)
	}
	read, err := readGraphReferenceIntent(path)
	if err != nil {
		t.Fatal(err)
	}
	if graphReferenceAuthorizationTransaction(read) != "" {
		t.Fatal("a capture claim names a transaction to authorize")
	}
	service := &sharedReferenceService{localRoot: localRoot, nodeID: "node-a", incarnation: "boot-a"}
	inventory, err := service.SnapshotReferenceInventory(context.Background(), "coordinator")
	if err != nil {
		t.Fatal(err)
	}
	if len(inventory.Claims) != 1 || inventory.Claims[0].Origin != 7 || inventory.Claims[0].Operation != operation {
		t.Fatalf("inventory claims = %+v, want the capture claim on origin 7", inventory.Claims)
	}
	for _, malformed := range []func(*graphReferenceIntent){
		func(intent *graphReferenceIntent) { intent.Origins = nil },
		func(intent *graphReferenceIntent) { intent.Container = "family" },
		func(intent *graphReferenceIntent) { intent.Groups = append(intent.Groups, intent.Groups[0]) },
	} {
		bad := read
		bad.Groups = append([]graphReferenceGroup(nil), read.Groups...)
		malformed(&bad)
		badPath := filepath.Join(t.TempDir(), "bad.json")
		if err := writeDurableJSON(badPath, &bad); err != nil {
			t.Fatal(err)
		}
		if _, err := readGraphReferenceIntent(badPath); err == nil {
			t.Fatalf("malformed capture claim %+v was read", bad)
		}
	}
	// Kept while the graph pins what an origin of it holds...
	backend := &runtimeBackend{snapshotGraph: graph, distributedSource: &distributedSourceRuntime{}}
	if err := backend.reconcileCaptureClaim(path, read); err != nil {
		t.Fatal(err)
	}
	if kept, err := readGraphReferenceIntent(path); err != nil || kept.State != "active" {
		t.Fatalf("a needed claim is %+v (%v)", kept, err)
	}
	// ... and checked again only later.
	if err := graph.DeletePin("capture/adopted/0/held/x"); err != nil {
		t.Fatal(err)
	}
	if err := backend.reconcileCaptureClaim(path, read); err != nil {
		t.Fatal(err)
	}
	if kept, err := readGraphReferenceIntent(path); err != nil || kept.State != "active" {
		t.Fatalf("a claim checked before its time is %+v (%v)", kept, err)
	}
	backend.distributedSource.providerChecks.Delete(operation)
	if err := backend.reconcileCaptureClaim(path, read); err != nil {
		t.Fatal(err)
	}
	released, err := readGraphReferenceIntent(path)
	if err != nil || released.State != "releasing" || !released.Groups[0].Retained {
		t.Fatalf("an unneeded claim is %+v (%v), want it releasing", released, err)
	}
}

// A catalog claim is the node's, is reported to the coordinator like any
// claim, and is kept while a branch that its family places on the node names
// its catalog in its repository.
func TestCatalogClaim(t *testing.T) {
	root := t.TempDir()
	repository := filepath.Join(root, "repository")
	const catalog = "repo:0000000000000007-03-0000000000000001:9"
	writeBranch := func(id, catalog string, inherited bool) {
		t.Helper()
		data := fmt.Sprintf(`{"id":%q,"remote_catalog":%q,"remote_inherited":%t}`, id, catalog, inherited)
		if err := os.MkdirAll(filepath.Join(repository, "branches"), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repository, "branches", id+".json"), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	containerDir := filepath.Join(root, "containers", "family")
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	repositories := fmt.Sprintf(`[{"source":"/upper","path":%q,"branch":"main","copy_mode":"full-copy","private":true}]`, repository)
	config, err := json.Marshal(map[string]any{"annotations": map[string]string{specutils.AnnotationTTCVolumeRepositories: repositories}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), config, 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), ttcbundle.ContainerInfo{
		ID: "family", Name: "family", BundleDir: bundleDir,
		Branches: []ttcbundle.BranchInfo{
			{ID: "c", NodeID: "node-a"},
			{ID: "p", Unplaced: true, StorageState: "shared"},
			{ID: "e", NodeID: "node-b"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	writeBranch("c", catalog, true)
	writeBranch("p", catalog, false)
	writeBranch("e", catalog, true)
	operation := catalogClaimPrefix + "0000000000000007-op"
	path, err := graphReferenceIntentPath(root, operation)
	if err != nil {
		t.Fatal(err)
	}
	intent := graphReferenceIntent{
		Version: graphReferenceIntentVersion, Transaction: operation, Operation: operation,
		Purpose: graphReferencePurposeCatalog, Container: "family", State: "active", CreatedAt: time.Now().UTC(),
		Groups:     []graphReferenceGroup{{Origin: 7, Roots: []cluster.SnapshotRootBinding{{Slot: 0, Object: "0000000000000007-03-0000000000000001"}}, Retained: true}},
		Repository: repository, Catalog: catalog,
	}
	if err := writeDurableJSON(path, &intent); err != nil {
		t.Fatal(err)
	}
	read, err := readGraphReferenceIntent(path)
	if err != nil {
		t.Fatal(err)
	}
	if graphReferenceAuthorizationTransaction(read) != "" {
		t.Fatal("a catalog claim names a transaction to authorize")
	}
	for _, malformed := range []func(*graphReferenceIntent){
		func(intent *graphReferenceIntent) { intent.Catalog = "" },
		func(intent *graphReferenceIntent) { intent.Repository = "" },
		func(intent *graphReferenceIntent) { intent.Container = "" },
		func(intent *graphReferenceIntent) { intent.Branch = "c" },
		func(intent *graphReferenceIntent) {
			intent.Groups[0].Roots = append(intent.Groups[0].Roots, intent.Groups[0].Roots[0])
		},
	} {
		bad := read
		bad.Groups = []graphReferenceGroup{read.Groups[0]}
		bad.Groups[0].Roots = append([]cluster.SnapshotRootBinding(nil), read.Groups[0].Roots...)
		malformed(&bad)
		badPath := filepath.Join(t.TempDir(), "bad.json")
		if err := writeDurableJSON(badPath, &bad); err != nil {
			t.Fatal(err)
		}
		if _, err := readGraphReferenceIntent(badPath); err == nil {
			t.Fatalf("malformed catalog claim %+v was read", bad)
		}
	}
	service := &sharedReferenceService{localRoot: root, nodeID: "node-a", incarnation: "boot-a"}
	inventory, err := service.SnapshotReferenceInventory(context.Background(), "coordinator")
	if err != nil {
		t.Fatal(err)
	}
	if len(inventory.Claims) != 1 || inventory.Claims[0].Origin != 7 || inventory.Claims[0].Operation != operation {
		t.Fatalf("inventory claims = %+v, want the catalog claim on origin 7", inventory.Claims)
	}
	backend := &runtimeBackend{dataRoot: root, nodeID: "node-a", distributedSource: &distributedSourceRuntime{}}
	// A second fork finds the claim.
	if err := backend.claimCatalog("family", repository, catalog, ttcsnapshot.ObjectID{Snapshot: 7, Ordinal: 1, Kind: ttcsnapshot.ObjectKindMetadata}); err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(filepath.Dir(path)); err != nil || len(entries) != 1 {
		t.Fatalf("claims after a second fork: %v (%v), want the one", entries, err)
	}
	// Kept while the fork placed here names the catalog it inherited...
	if err := backend.reconcileCatalogClaim(path, read); err != nil {
		t.Fatal(err)
	}
	if kept, err := readGraphReferenceIntent(path); err != nil || kept.State != "active" {
		t.Fatalf("a needed claim is %+v (%v)", kept, err)
	}
	// ... but not once it is published, nor for the branch that imported the
	// image, a copy of the unplaced source, nor for a branch placed on another
	// node.
	writeBranch("c", catalog, false)
	writeBranch("p", catalog, true)
	backend.distributedSource.providerChecks.Delete(operation)
	if needed, err := backend.catalogClaimNeeded(read); err != nil || needed {
		t.Fatalf("claim needed=%t (%v) once only other nodes' branches name the catalog", needed, err)
	}
	if err := backend.reconcileCatalogClaim(path, read); err != nil {
		t.Fatal(err)
	}
	released, err := readGraphReferenceIntent(path)
	if err != nil || released.State != "releasing" || !released.Groups[0].Retained {
		t.Fatalf("an unneeded claim is %+v (%v), want it releasing", released, err)
	}
}

// A fork claims the shared image its branch expands, but not a remote fork's
// or migration's source, which the transaction keeps while the target needs
// it and retires once it is over.
func TestForkCatalogClaimed(t *testing.T) {
	gone := fmt.Errorf("origins: %w", os.ErrNotExist)
	for _, test := range []struct {
		name     string
		branch   ttcvolume.Branch
		volatile bool
		err      error
		claim    bool
		fails    bool
	}{
		{name: "shared image", branch: ttcvolume.Branch{RemoteShared: true}, claim: true},
		{name: "transaction source", volatile: true},
		{name: "ended transaction's source", err: gone},
		{name: "transaction source published since"},
		{name: "retired shared image", branch: ttcvolume.Branch{RemoteShared: true}, err: gone, fails: true},
		{name: "unreachable authority", branch: ttcvolume.Branch{RemoteShared: true}, err: errors.New("authority unavailable"), fails: true},
	} {
		claim, err := forkCatalogClaimed(test.branch, test.volatile, test.err)
		if claim != test.claim || (err != nil) != test.fails {
			t.Errorf("%s: claim=%t err=%v, want claim=%t failing=%t", test.name, claim, err, test.claim, test.fails)
		}
	}
}

// A capture shares the image its branch was restored from first, then those
// of its family, each once.
func TestBranchCaptureImages(t *testing.T) {
	info := ttcbundle.ContainerInfo{
		Branches: []ttcbundle.BranchInfo{
			{ID: "main", SnapshotID: 7, MemoryRootObjects: []string{"root-7"}},
			{ID: "fork"},
			{ID: "other", SnapshotID: 9, MemoryRootObjects: []string{"root-9"}},
			{ID: "sibling", SnapshotID: 7, MemoryRootObjects: []string{"root-7"}},
		},
		RuntimeMemoryBackings: []ttcbundle.RuntimeMemoryBacking{{ID: "parked", SnapshotID: 11, MemoryRootObjects: []string{"root-11"}}},
	}
	for _, test := range []struct {
		branch string
		want   []uint64
	}{
		{branch: "other", want: []uint64{9, 7, 11}},
		{branch: "fork", want: []uint64{7, 9, 11}},
	} {
		var got []uint64
		for _, image := range branchCaptureImages(info, test.branch) {
			got = append(got, image.snapshot)
			// The backing's image alone is parked.
			if image.parked != (image.snapshot == 11) {
				t.Errorf("image %d of %s parked=%t", image.snapshot, test.branch, image.parked)
			}
		}
		if fmt.Sprint(got) != fmt.Sprint(test.want) {
			t.Errorf("images of %s = %v, want %v", test.branch, got, test.want)
		}
	}
	for i := 0; i < 2*captureImagesLimit; i++ {
		info.Branches = append(info.Branches, ttcbundle.BranchInfo{ID: fmt.Sprint(i), SnapshotID: uint64(100 + i), MemoryRootObjects: []string{"root"}})
	}
	if images := branchCaptureImages(info, "fork"); len(images) != captureImagesLimit {
		t.Errorf("a capture shares %d images, want at most %d", len(images), captureImagesLimit)
	}
}

// A capture that cannot share the image of a branch says so, and one that
// cannot share the image of one of the family's runtime memory backings, a
// branch's that a dehydration superseded and the shared GC may since have
// dropped the roots of, does not: every later dehydration of a branch on the
// node warned that the image it was restored from could not be shared.
func TestCaptureReuseIsQuietForParkedImages(t *testing.T) {
	var stderr bytes.Buffer
	// No graph: no image can be claimed.
	b := &runtimeBackend{stderr: &stderr}
	branch := captureImage{snapshot: 7, roots: []string{"root-7"}}
	parked := captureImage{snapshot: 11, roots: []string{"root-11"}, parked: true}
	for _, test := range []struct {
		images   []captureImage
		warnings int
	}{
		{[]captureImage{branch, parked}, 1},
		{[]captureImage{parked}, 0},
	} {
		stderr.Reset()
		reuse, release := b.captureReuse("capture", test.images)
		release()
		if len(reuse.Origins) != 0 {
			t.Fatalf("a capture shares %v", reuse.Origins)
		}
		if got := strings.Count(stderr.String(), "ttc: warning: capturing all of the branch's memory"); got != test.warnings {
			t.Errorf("sharing %+v warned %d times, want %d: %q", test.images, got, test.warnings, stderr.String())
		}
	}
}

func TestProviderReferencesNeeded(t *testing.T) {
	object := ttcsnapshot.ObjectID{Snapshot: 7}
	for _, test := range []struct {
		name       string
		references map[string]ttcsnapshot.ObjectID
		edges      bool
		want       bool
	}{
		{name: "nothing"},
		{name: "a consumer's claim", references: map[string]ttcsnapshot.ObjectID{"root/remote/7/op/00000000": object}},
		{name: "a bridge edge", references: map[string]ttcsnapshot.ObjectID{"root/bridge/edge/x/0001": object}},
		{name: "a root", references: map[string]ttcsnapshot.ObjectID{"root/memory/branch/a/resource-0000": object}, want: true},
		{name: "a pin", references: map[string]ttcsnapshot.ObjectID{"pin/observe/x": object}, want: true},
		{name: "an edge", edges: true, want: true},
	} {
		if got := providerReferencesNeeded(test.references, test.edges); got != test.want {
			t.Errorf("%s: providerReferencesNeeded = %t, want %t", test.name, got, test.want)
		}
	}
}

func TestConsumerClaimRoot(t *testing.T) {
	for root, want := range map[string]bool{
		"remote/7/branch-op/00000000": true,
		"remote/7/branch-op/0000000a": true,
		// A live export's capture roots are no claim.
		"remote/7/tx/resource-0000":         false,
		"remote/8/branch-op/00000000":       false,
		"remote/7/branch-op/0000000g":       false,
		"remote/7//00000000":                false,
		"memory/branch/a/resource-0000":     false,
		"remote/7/branch-op/00000000/extra": false,
	} {
		if got := consumerClaimRoot(root, 7); got != want {
			t.Errorf("consumerClaimRoot(%q, 7) = %t, want %t", root, got, want)
		}
	}
}

func TestSnapshotReferenceInventoryOmitsRetiredCrashPrefix(t *testing.T) {
	intent := graphReferenceIntent{
		Operation: "release-after-ledger-commit",
		Groups: []graphReferenceGroup{
			{Origin: 10, Roots: []cluster.SnapshotRootBinding{{Slot: 0, Object: "000000000000000a-03-0000000000000001"}}, Retained: true},
			{Origin: 11, Roots: []cluster.SnapshotRootBinding{{Slot: 1, Object: "000000000000000b-03-0000000000000001"}}, Retained: true},
		},
	}
	claims := snapshotReferenceClaims(intent, map[uint64]struct{}{11: {}})
	if len(claims) != 1 || claims[0].Origin != 10 {
		t.Fatalf("claims=%+v, want only non-retired origin 10", claims)
	}
}

func TestDiscardAbandonedSnapshotForgetsImportedEmptyOrigin(t *testing.T) {
	root := t.TempDir()
	packs, err := ttcsnapshot.OpenSharedPackStore(root)
	if err != nil {
		t.Fatal(err)
	}
	ledger := ttcsnapshot.NewReferenceLedger()
	origin := ttcsnapshot.SnapshotID(41)
	// This is the publication crash prefix where the coordinator imported the
	// origin, but cancellation won authority before shared publication.
	if err := ledger.ImportOrigin(origin, nil, nil); err != nil {
		t.Fatal(err)
	}
	namespace := filepath.Join(root, "snapshots", "0000000000000029")
	if err := os.MkdirAll(namespace, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(namespace, "handoff.tmp"), []byte("speculative"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := discardAbandonedSnapshot(packs, ledger, origin); err != nil {
		t.Fatal(err)
	}
	if got := ledger.Inspect(); len(got.Origins) != 0 {
		t.Fatalf("abandoned origin remains in ledger: %+v", got)
	}
	if _, err := os.Stat(namespace); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("abandoned handoff namespace stat error=%v, want not-exist", err)
	}
	if err := discardAbandonedSnapshot(packs, ledger, origin); err != nil {
		t.Fatalf("idempotent abandoned cleanup: %v", err)
	}
}

func TestGraphReferenceIntentCrashPrefixes(t *testing.T) {
	for failAt := 0; failAt < 2; failAt++ {
		t.Run(string(rune('0'+failAt)), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "references", "operation.json")
			intent := graphReferenceIntent{
				Version: graphReferenceIntentVersion, Transaction: "tx", Operation: "operation", Purpose: graphReferencePurposeBranch,
				Container: "family", Branch: "child", State: "retaining", CreatedAt: time.Unix(1, 0),
				Groups: []graphReferenceGroup{
					{Origin: 1, Provider: "node-a", Roots: []cluster.SnapshotRootBinding{{Slot: 0, Object: "0000000000000001-03-0000000000000001"}}},
					{Origin: 2, Provider: "node-b", Roots: []cluster.SnapshotRootBinding{{Slot: 1, Object: "0000000000000002-03-0000000000000001"}}},
				},
			}
			if err := writeDurableJSON(path, &intent); err != nil {
				t.Fatal(err)
			}
			retained := make(map[uint64]bool)
			calls := 0
			failure := errors.New("injected crash after provider commit")
			err := advanceGraphReferenceRetain(path, &intent, func(group graphReferenceGroup) error {
				retained[group.Origin] = true
				if calls == failAt {
					calls++
					return failure
				}
				calls++
				return nil
			})
			if !errors.Is(err, failure) {
				t.Fatalf("first retain error=%v, want injected failure", err)
			}
			recovered, err := readGraphReferenceIntent(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := advanceGraphReferenceRetain(path, &recovered, func(group graphReferenceGroup) error {
				// Replaying the provider operation is deliberately a no-op.
				retained[group.Origin] = true
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			recovered, err = readGraphReferenceIntent(path)
			if err != nil {
				t.Fatal(err)
			}
			if recovered.State != "active" || len(retained) != 2 {
				t.Fatalf("recovered retain=%+v providers=%+v", recovered, retained)
			}

			recovered.State = "releasing"
			if err := writeDurableJSON(path, &recovered); err != nil {
				t.Fatal(err)
			}
			released := make(map[uint64]bool)
			calls = 0
			err = advanceGraphReferenceRelease(path, &recovered, func(group graphReferenceGroup) error {
				released[group.Origin] = true
				if calls == failAt {
					calls++
					return failure
				}
				calls++
				return nil
			})
			if !errors.Is(err, failure) {
				t.Fatalf("first release error=%v, want injected failure", err)
			}
			recovered, err = readGraphReferenceIntent(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := advanceGraphReferenceRelease(path, &recovered, func(group graphReferenceGroup) error {
				released[group.Origin] = true
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if len(released) != 2 {
				t.Fatalf("released providers=%+v", released)
			}
		})
	}
}

// testGraphOriginPublisher returns a publisher of a new graph, and the
// graph's one origin, sealed and rooted. The publisher's authority has no
// cluster authority, which the tests using it never reach.
func testGraphOriginPublisher(t *testing.T) (*branchPublisher, ttcsnapshot.SnapshotID) {
	t.Helper()
	graph, err := ttcsnapshot.Open(filepath.Join(t.TempDir(), "graph"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { graph.Close() })
	origin, err := graph.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	child, err := graph.CreateObject(origin, "build/child", ttcsnapshot.ObjectKindFile, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := graph.SetRoot("branch/main", child); err != nil {
		t.Fatal(err)
	}
	if err := graph.DeletePin("build/child"); err != nil {
		t.Fatal(err)
	}
	if err := graph.Seal(origin, ttcsnapshot.SnapshotSealedVolatile); err != nil {
		t.Fatal(err)
	}
	return &branchPublisher{
		sharedRoot: t.TempDir(), nodeID: "node-a", incarnation: "boot-a",
		authority: &cluster.AuthorityCatalog{}, graph: graph, graphShared: &ttcsnapshot.SharedPackStore{},
		sharedRefs: &sharedReferenceService{}, peers: &distributedSourceRuntime{},
	}, origin
}

// freezeForBranchPublication freezes origin's ledger as a branch publication
// does, and records the publication's bridge.
func freezeForBranchPublication(t *testing.T, publisher *branchPublisher, origin ttcsnapshot.SnapshotID) {
	t.Helper()
	if _, _, err := publisher.graph.FreezeSnapshotLedger(origin); err != nil {
		t.Fatal(err)
	}
	if err := persistSharedPublicationBridgeIntent(publisher.sharedRoot, sharedPublicationBridgeIntent{
		Version: sharedPublicationBridgeIntentVersion, Snapshot: uint64(origin), Kind: sharedPublicationBridgePublication,
		Family: "family", Branch: "main", PublicationID: "publication", CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
}

func TestResumeFrozenGraphOriginLeavesABranchPublicationItsOwn(t *testing.T) {
	publisher, origin := testGraphOriginPublisher(t)
	if err := publisher.resumeFrozenGraphOrigin(context.Background(), origin); err != nil {
		t.Fatalf("resuming an origin that is not frozen: %v", err)
	}
	freezeForBranchPublication(t, publisher, origin)
	if err := publisher.resumeFrozenGraphOrigin(context.Background(), origin); !errors.Is(err, errFrozenOriginOwned) {
		t.Fatalf("resuming a branch publication's origin = %v, want %v", err, errFrozenOriginOwned)
	}
	if !publisher.graph.SnapshotLedgerFrozen(origin) {
		t.Fatal("the resume released a branch publication's freeze")
	}
}

// One roll-forward at a time completes an origin's frozen handoff, and it
// ends once the handoff is not its to complete.
func TestFrozenOriginRollsForwardOnce(t *testing.T) {
	publisher, origin := testGraphOriginPublisher(t)
	freezeForBranchPublication(t, publisher, origin)
	// Holding the origin keeps the first roll-forward waiting.
	unlock := publisher.peers.lockSnapshotOrigin(origin)
	publisher.rollForwardFrozenOrigin(origin)
	publisher.rollForwardFrozenOrigin(origin)
	if _, running := publisher.peers.rollingForward.Load(origin); !running {
		unlock()
		t.Fatal("no roll-forward is running")
	}
	unlock()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, running := publisher.peers.rollingForward.Load(origin); !running {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the roll-forward of a branch publication's origin did not end")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !publisher.graph.SnapshotLedgerFrozen(origin) {
		t.Fatal("the roll-forward released a branch publication's freeze")
	}
}

// A repository that expanded part of a tree through an earlier relay asks a
// new relay for objects below ones this relay has not served, and in origins
// published before the tree's own: the relay finds them below its root.
func TestSharedSnapshotReaderFindsObjectsBelowItsRoot(t *testing.T) {
	directory := t.TempDir()
	graph, err := ttcsnapshot.Open(filepath.Join(directory, "graph"))
	if err != nil {
		t.Fatal(err)
	}
	defer graph.Close()
	local, err := ttcsnapshot.OpenLocalDataStore(filepath.Join(directory, "local"))
	if err != nil {
		t.Fatal(err)
	}
	shared, err := ttcsnapshot.OpenSharedPackStore(filepath.Join(directory, "shared"))
	if err != nil {
		t.Fatal(err)
	}
	origin, err := graph.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	data := []byte("file contents")
	file, err := graph.ReserveObject(origin, ttcsnapshot.ObjectKindFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := local.Install(file, bytes.NewReader(data), int64(len(data))); err != nil {
		t.Fatal(err)
	}
	if err := graph.CommitReservedObject(file, "construction/file", uint64(len(data)), nil, nil); err != nil {
		t.Fatal(err)
	}
	directoryObject, err := graph.CreateObject(origin, "construction/directory", ttcsnapshot.ObjectKindMetadata, []byte("directory"), []ttcsnapshot.Edge{{Slot: 0, Child: file}})
	if err != nil {
		t.Fatal(err)
	}
	root, err := graph.CreateObject(origin, "construction/root", ttcsnapshot.ObjectKindMetadata, []byte("root"), []ttcsnapshot.Edge{{Slot: 0, Child: directoryObject}})
	if err != nil {
		t.Fatal(err)
	}
	unrelated, err := graph.CreateObject(origin, "construction/unrelated", ttcsnapshot.ObjectKindMetadata, []byte("unrelated"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := graph.Seal(origin, ttcsnapshot.SnapshotSealedLocal); err != nil {
		t.Fatal(err)
	}
	if err := shared.Publish(context.Background(), graph, origin, local); err != nil {
		t.Fatal(err)
	}
	reader, err := newSharedSnapshotObjectReader(shared, root.String(), "")
	if err != nil {
		t.Fatal(err)
	}
	// The tree's publication made none of its origins.
	reader.allowedOrigins = map[ttcsnapshot.SnapshotID]struct{}{}
	got := make([]byte, len(data))
	if n, err := reader.ReadObjectRange(file.String(), got, 0); err != nil || !bytes.Equal(got[:n], data) {
		t.Fatalf("reading a file below the root, unserved: %q, %v", got[:n], err)
	}
	if _, err := reader.RemoteObject(unrelated); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("an object outside the tree: %v, want permission denied", err)
	}
}

// A relay serves the tree's diff base as it serves its root, though neither
// the tree reaches the base nor did its publication make the base's origin:
// a fork's base, the fork point, lies in an origin that the source's, a
// sibling's, or the fork's own earlier publication made. A diff on another
// node reads what the fork deleted there.
func TestSharedRelayServesTheTreesDiffBase(t *testing.T) {
	directory := t.TempDir()
	graph, err := ttcsnapshot.Open(filepath.Join(directory, "graph"))
	if err != nil {
		t.Fatal(err)
	}
	defer graph.Close()
	local, err := ttcsnapshot.OpenLocalDataStore(filepath.Join(directory, "local"))
	if err != nil {
		t.Fatal(err)
	}
	shared, err := ttcsnapshot.OpenSharedPackStore(filepath.Join(directory, "snapshot-packs"))
	if err != nil {
		t.Fatal(err)
	}
	origin, err := graph.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	files := make(map[string]ttcsnapshot.ObjectID)
	for _, name := range []string{"kept", "deleted"} {
		data := []byte(name)
		file, err := graph.ReserveObject(origin, ttcsnapshot.ObjectKindFile)
		if err != nil {
			t.Fatal(err)
		}
		if err := local.Install(file, bytes.NewReader(data), int64(len(data))); err != nil {
			t.Fatal(err)
		}
		if err := graph.CommitReservedObject(file, "construction/"+name, uint64(len(data)), nil, nil); err != nil {
			t.Fatal(err)
		}
		files[name] = file
	}
	// The fork point held both files, and the fork deleted one.
	base, err := graph.CreateObject(origin, "construction/base", ttcsnapshot.ObjectKindMetadata, []byte("base"), []ttcsnapshot.Edge{{Slot: 0, Child: files["kept"]}, {Slot: 1, Child: files["deleted"]}})
	if err != nil {
		t.Fatal(err)
	}
	root, err := graph.CreateObject(origin, "construction/root", ttcsnapshot.ObjectKindMetadata, []byte("root"), []ttcsnapshot.Edge{{Slot: 0, Child: files["kept"]}})
	if err != nil {
		t.Fatal(err)
	}
	unrelated, err := graph.CreateObject(origin, "construction/unrelated", ttcsnapshot.ObjectKindMetadata, []byte("unrelated"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := graph.Seal(origin, ttcsnapshot.SnapshotSealedLocal); err != nil {
		t.Fatal(err)
	}
	if err := shared.Publish(context.Background(), graph, origin, local); err != nil {
		t.Fatal(err)
	}
	var token ttcvolume.RemoteToken
	var key ttcvolume.RemoteSourceKey
	relay := func(base string) *sharedSnapshotObjectReader {
		t.Helper()
		args, err := sharedFilesystemRelayArgs(directory, root.String(), base, nil, token, key)
		if err != nil {
			t.Fatal(err)
		}
		want := 5
		if base != "" {
			want = 6
		}
		if len(args) != want || want == 6 && args[5] != base {
			t.Fatalf("relay arguments for base %q = %q", base, args)
		}
		gotRoot, gotBase, ok := sharedRelayRoots(args)
		if !ok || gotRoot != root.String() || gotBase != base {
			t.Fatalf("relay roots of %q = (%q, %q, %t)", args, gotRoot, gotBase, ok)
		}
		store, err := ttcsnapshot.OpenSharedPackStore(args[0])
		if err != nil {
			t.Fatal(err)
		}
		reader, err := newSharedSnapshotObjectReader(store, gotRoot, gotBase)
		if err != nil {
			t.Fatal(err)
		}
		// The tree's publication made none of the base's origins.
		if reader.allowedOrigins, err = parseSharedRelayOriginScope(args[4]); err != nil {
			t.Fatal(err)
		}
		return reader
	}
	reader := relay(base.String())
	if _, err := reader.RemoteObject(base); err != nil {
		t.Fatalf("reading the diff base: %v", err)
	}
	got := make([]byte, len("deleted"))
	if n, err := reader.ReadObjectRange(files["deleted"].String(), got, 0); err != nil || string(got[:n]) != "deleted" {
		t.Fatalf("reading a file only the base holds: %q, %v", got[:n], err)
	}
	if _, err := reader.RemoteObject(unrelated); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("an object outside the tree and its base: %v, want permission denied", err)
	}
	// Without a base, as a tree published before bases were, the relay
	// serves the tree alone.
	reader = relay("")
	if _, err := reader.RemoteObject(base); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("the base of a relay given none: %v, want permission denied", err)
	}
	got = make([]byte, len("kept"))
	if n, err := reader.ReadObjectRange(files["kept"].String(), got, 0); err != nil || string(got[:n]) != "kept" {
		t.Fatalf("reading a file of the tree: %q, %v", got[:n], err)
	}
	// A base that is the tree itself, as a tree published before bases were
	// has, adds nothing a helper of an earlier build could not take.
	if args, err := sharedFilesystemRelayArgs(directory, root.String(), root.String(), nil, token, key); err != nil || len(args) != 5 {
		t.Fatalf("relay arguments for a base that is the root = (%q, %v)", args, err)
	}
	for _, args := range [][]string{nil, make([]string, 4), make([]string, 7)} {
		if _, _, ok := sharedRelayRoots(args); ok {
			t.Fatalf("%d relay arguments were accepted", len(args))
		}
	}
}

// A fresh start or a cp makes its branch self-contained in the node's
// repository through the relay of the branch's publication, which serves the
// publication's tree and diff base alone. A fork's, taken on the node from a
// dehydrated branch the node imported, is the branch's tree, and the import
// reaches the branch's diff base too, which the relay refuses: the
// repository made whole through it is refused, and the fork alone is made
// self-contained.
func TestMaterializeSourceBranchesLeavesTheImportsBase(t *testing.T) {
	sourceManager, err := ttcvolume.OpenManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	source, err := sourceManager.CreateWithOrigin("source", 100)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	ino, err := source.CreateRegular(ttcvolume.MainBranch, ttcvolume.RootInode, "artifact", 0644, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := source.WriteAt(ttcvolume.MainBranch, ino, []byte("base"), 0); err != nil {
		t.Fatal(err)
	}
	// The dehydrated branch changed its file since its fork point, the diff
	// base its capture keeps.
	if err := source.ForkWithOrigins(ttcvolume.MainBranch, "dehydrated", 101, 102); err != nil {
		t.Fatal(err)
	}
	if _, _, err := source.WriteAt("dehydrated", ino, []byte("changed"), 0); err != nil {
		t.Fatal(err)
	}
	tx, err := source.BeginCaptureForkWithOrigins("dehydrated", "capture", 103, 104)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	descriptor, err := source.DescribePublishedSnapshot("capture")
	if err != nil {
		t.Fatal(err)
	}
	if descriptor.BaseRoot.IsZero() || descriptor.BaseRoot == descriptor.Root {
		t.Fatalf("the capture's roots: tree %s, base %s", descriptor.Root, descriptor.BaseRoot)
	}
	shared, err := ttcsnapshot.OpenSharedPackStore(filepath.Join(t.TempDir(), "snapshot-packs"))
	if err != nil {
		t.Fatal(err)
	}
	origins, err := source.PrepareBranchPublication("capture")
	if err != nil {
		t.Fatal(err)
	}
	for _, origin := range origins {
		if err := source.PublishOriginHandoffByReference(context.Background(), shared, origin); err != nil {
			t.Fatal(err)
		}
		if _, err := source.FreezeOriginHandoff(origin); err != nil {
			t.Fatal(err)
		}
		if err := source.CompleteOriginHandoff(origin); err != nil {
			t.Fatal(err)
		}
	}
	descriptor.Shared = true
	targetRoot := t.TempDir()
	targetManager, err := ttcvolume.OpenManager(targetRoot)
	if err != nil {
		t.Fatal(err)
	}
	importAndFork := func(name string) []ttcvolume.RemoteObjectSource {
		t.Helper()
		target, err := targetManager.ImportPrivateRemoteDescriptorWithOrigins(filepath.Join(targetRoot, name), name, descriptor, "imported", 200, 201)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { target.Close() })
		tx, err := target.BeginForkWithOrigins("imported", "fork", 202, 203)
		if err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		// The fork's publication, of the tree it was forked at: its base too,
		// and no origin of its own.
		relay, err := newSharedFilesystemSource(shared, descriptor.Root.String(), descriptor.Root.String(), "rootfs-upper", nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := target.AttachLocalObjectSource(relay, "fork"); err != nil {
			t.Fatal(err)
		}
		return []ttcvolume.RemoteObjectSource{{Key: relay.Key, Repository: target, Branch: "fork"}}
	}
	if err := importAndFork("whole")[0].Repository.MaterializeRemoteObjects(); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("the repository made whole through the fork's relay: %v, want the import's base refused", err)
	}
	if err := materializeSourceBranches(importAndFork("target")); err != nil {
		t.Fatalf("making the fork self-contained: %v", err)
	}
	// The fork's files are the repository's own: it opened again, with no
	// source, reads them.
	target, err := ttcvolume.OpenRepository(filepath.Join(targetRoot, "target"), ttcvolume.CopyModeFull)
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	forked, err := target.Lookup("fork", ttcvolume.RootInode, "artifact")
	if err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len("changed"))
	if n, err := target.ReadAt("fork", forked, got, 0); err != nil || string(got[:n]) != "changed" {
		t.Fatalf("the fork reads %q (%v) with no source, want %q", got[:n], err, "changed")
	}
}

// A publication that changed nothing of its tree hands off no origin, and a
// relay of that tree, as the next publication and a rehydration start, has
// an empty scope: it finds every object below the root.
func TestSharedRelayOriginScope(t *testing.T) {
	if origins, err := parseSharedRelayOriginScope(""); err != nil || len(origins) != 0 {
		t.Fatalf("empty scope = (%v, %v), want no origins", origins, err)
	}
	origins, err := parseSharedRelayOriginScope(fmt.Sprintf("%016x,%016x", 3, 0x2a))
	if err != nil || len(origins) != 2 {
		t.Fatalf("scope of two origins = (%v, %v)", origins, err)
	}
	for _, origin := range []ttcsnapshot.SnapshotID{3, 0x2a} {
		if _, ok := origins[origin]; !ok {
			t.Fatalf("scope %v lacks origin %d", origins, origin)
		}
	}
	for _, invalid := range []string{"0000000000000000", "zz", "3,", ","} {
		if _, err := parseSharedRelayOriginScope(invalid); err == nil {
			t.Fatalf("scope %q was accepted", invalid)
		}
	}
}

// A claim released while a coordinator reads the node's claims is gone from
// the inventory, not an error: its file goes once the ledger let go of it.
func TestSnapshotReferenceInventoryPassesOverReleasedClaims(t *testing.T) {
	localRoot := t.TempDir()
	dir := filepath.Join(localRoot, "graph-references")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	// A name listed whose file is gone by the time it is read.
	if err := os.Symlink(filepath.Join(dir, "released"), filepath.Join(dir, "provider-0000000000000007-memory-x.json")); err != nil {
		t.Fatal(err)
	}
	service := &sharedReferenceService{localRoot: localRoot, nodeID: "node-a", incarnation: "boot-a"}
	inventory, err := service.SnapshotReferenceInventory(context.Background(), "coordinator")
	if err != nil {
		t.Fatal(err)
	}
	if len(inventory.Claims) != 0 {
		t.Fatalf("inventory claims = %+v", inventory.Claims)
	}
}

// A stale origin whose building ends while the repositories are listed, as a
// rehydration's does once it has installed the origin, which the listing may
// miss, is not an orphan: which origins are building is read first.
func TestStaleOriginOrphansReadsBuildingFirst(t *testing.T) {
	building := map[uint64]bool{7: true}
	inventory := func() (map[ttcsnapshot.SnapshotID]struct{}, error) {
		listing := map[ttcsnapshot.SnapshotID]struct{}{9: {}}
		// Origin 7 is installed in a repository after the listing, and then
		// stops building.
		building[7] = false
		return listing, nil
	}
	live := func(origin uint64, filesystem map[ttcsnapshot.SnapshotID]struct{}) (bool, error) {
		if building[origin] {
			return true, nil
		}
		_, ok := filesystem[ttcsnapshot.SnapshotID(origin)]
		return ok, nil
	}
	orphans, err := staleOriginOrphans([]uint64{7, 8, 9}, func(origin uint64) bool { return building[origin] }, inventory, live)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(orphans, []uint64{8}) {
		t.Fatalf("orphans %v, want [8]", orphans)
	}
	if orphans, err := staleOriginOrphans(nil, nil, nil, nil); err != nil || orphans != nil {
		t.Fatalf("no locked origin gave orphans %v, %v", orphans, err)
	}
}

// A prune drops an image's pages in the chunks the Sentry freed, and a 2 MiB
// page whole once it freed either half: the other half may be in use still,
// as base pages of another image's. It makes the tables of the pages it keeps
// graphTablesPerPruneTransaction at a time, a half of a 2 MiB page given by
// its first page, and the graph maps those pages from them.
func TestPruneDropsA2MiBPageWhole(t *testing.T) {
	graph, err := ttcsnapshot.Open(filepath.Join(t.TempDir(), "graph"))
	if err != nil {
		t.Fatal(err)
	}
	defer graph.Close()
	origin, err := graph.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	kinds := make([]ttcsnapshot.ObjectKind, 8)
	for i := range kinds {
		kinds[i] = ttcsnapshot.ObjectKindMemoryChunk
	}
	chunks, err := graph.ReserveObjects(origin, kinds)
	if err != nil {
		t.Fatal(err)
	}
	identity := func(sequence uint64) ttcsnapshot.MemoryPageIdentity {
		return ttcsnapshot.MemoryPageIdentity{LogicalAllocator: [16]byte{1}, LogicalSequence: sequence, VersionAllocator: [16]byte{2}, VersionSequence: sequence, References: 1}
	}
	// half returns the first page of a half of the 2 MiB page from page
	// index page*pagesPerHugePage, whose sequences are its indexes'.
	half := func(page, half uint64, chunk ttcsnapshot.ObjectID) *ttcsnapshot.MemoryTableEntry {
		return &ttcsnapshot.MemoryTableEntry{Location: ttcsnapshot.MemoryPageLocation{Chunk: chunk, Huge: true}, Identity: identity(page*pagesPerHugePage + half*ttcsnapshot.PagesPerMemoryTable), Huge: true}
	}
	// Pages 0 and 1, in chunks 0 and 1; 2 MiB pages from page indexes 512
	// and 1024, with halves in chunks 2 and 3, and 4 and 5; and a page in
	// each of 300 tables from page index 4096, in chunks 6 and 7.
	tables := []ttcsnapshot.NewMemoryTable{
		{Root: "memory/a", Index: 0, Entries: []ttcsnapshot.MemoryTableEntry{
			{Slot: 0, Location: ttcsnapshot.MemoryPageLocation{Chunk: chunks[0]}, Identity: identity(1)},
			{Slot: 1, Location: ttcsnapshot.MemoryPageLocation{Chunk: chunks[1]}, Identity: identity(2)},
		}},
		{Root: "memory/a", Index: pagesPerHugePage, Half: half(1, 0, chunks[2])},
		{Root: "memory/a", Index: pagesPerHugePage + ttcsnapshot.PagesPerMemoryTable, Half: half(1, 1, chunks[3])},
		{Root: "memory/a", Index: 2 * pagesPerHugePage, Half: half(2, 0, chunks[4])},
		{Root: "memory/a", Index: 2*pagesPerHugePage + ttcsnapshot.PagesPerMemoryTable, Half: half(2, 1, chunks[5])},
	}
	for k := range uint64(300) {
		tables = append(tables, ttcsnapshot.NewMemoryTable{Root: "memory/a", Index: 4096 + k*ttcsnapshot.PagesPerMemoryTable, Entries: []ttcsnapshot.MemoryTableEntry{
			{Slot: 5, Location: ttcsnapshot.MemoryPageLocation{Chunk: chunks[6+k/256], Page: uint8(k % 256)}, Identity: identity(10000 + k)},
		}})
	}
	if err := graph.CommitMemoryTables(origin, tables, chunks); err != nil {
		t.Fatal(err)
	}
	root, ok := graph.Root("memory/a")
	if !ok {
		t.Fatal("memory/a has no root")
	}
	entries, err := graph.MemoryPageEntries(root)
	if err != nil {
		t.Fatal(err)
	}

	if _, dropped, err := staleImagePages(graph, []ttcsnapshot.ObjectID{root}, map[ttcsnapshot.ObjectID]bool{{Snapshot: origin + 1, Kind: ttcsnapshot.ObjectKindMemoryChunk, Ordinal: 1}: true}); err != nil || dropped {
		t.Fatalf("an image with no page in a stale chunk loses one: %t, %v", dropped, err)
	}
	stale := map[ttcsnapshot.ObjectID]bool{chunks[1]: true, chunks[3]: true}
	staleHuge, dropped, err := staleImagePages(graph, []ttcsnapshot.ObjectID{root}, stale)
	if err != nil || !dropped || !reflect.DeepEqual(staleHuge, []map[uint64]bool{{1: true}}) {
		t.Fatalf("stale 2 MiB pages %v, dropped %t, %v; want the 2 MiB page from 512 and some dropped", staleHuge, dropped, err)
	}
	var kept []ttcsnapshot.NewMemoryTable
	var batches []int
	for from, more := uint64(0), true; more; {
		var batch []ttcsnapshot.NewMemoryTable
		if batch, from, more, err = keptImageTables(graph, root, from, "memory/b", stale, staleHuge[0]); err != nil {
			t.Fatal(err)
		}
		kept = append(kept, batch...)
		batches = append(batches, len(batch))
	}
	if !reflect.DeepEqual(batches, []int{graphTablesPerPruneTransaction, graphTablesPerPruneTransaction, 303 - 2*graphTablesPerPruneTransaction}) {
		t.Fatalf("the prune made batches of %v tables, want 303 tables, %d at a time", batches, graphTablesPerPruneTransaction)
	}
	want := []ttcsnapshot.NewMemoryTable{
		{Root: "memory/b", Index: 0, Entries: []ttcsnapshot.MemoryTableEntry{{Slot: 0, Location: ttcsnapshot.MemoryPageLocation{Chunk: chunks[0]}, Identity: identity(1)}}},
		{Root: "memory/b", Index: 2 * pagesPerHugePage, Half: half(2, 0, chunks[4])},
		{Root: "memory/b", Index: 2*pagesPerHugePage + ttcsnapshot.PagesPerMemoryTable, Half: half(2, 1, chunks[5])},
	}
	for _, table := range tables[5:] {
		table.Root = "memory/b"
		want = append(want, table)
	}
	if !reflect.DeepEqual(kept, want) {
		t.Fatalf("the prune kept the tables\n%+v\nwant\n%+v", kept, want)
	}

	// The graph maps from them the pages the image did, but those dropped.
	pruned, err := graph.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	if err := graph.CommitMemoryTables(pruned, kept, nil, ttcsnapshot.SnapshotWorking); err != nil {
		t.Fatal(err)
	}
	prunedRoot, ok := graph.Root("memory/b")
	if !ok {
		t.Fatal("memory/b has no root")
	}
	got, err := graph.MemoryPageEntries(prunedRoot)
	if err != nil {
		t.Fatal(err)
	}
	var wantEntries []ttcsnapshot.MemoryPageEntry
	for _, entry := range entries {
		if entry.Index != 1 && entry.Index/pagesPerHugePage != 1 {
			wantEntries = append(wantEntries, entry)
		}
	}
	if len(got) != 1+pagesPerHugePage+300 || !reflect.DeepEqual(got, wantEntries) {
		t.Fatalf("the pruned image maps %d pages, want %d: those of the image but page 1 and the 2 MiB page from 512", len(got), len(wantEntries))
	}
}
