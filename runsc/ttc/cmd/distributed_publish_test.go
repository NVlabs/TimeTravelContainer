// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gvisor.dev/gvisor/pkg/ttcsnapshot"
	"gvisor.dev/gvisor/pkg/ttcvolume"
	"gvisor.dev/gvisor/runsc/specutils"
	ttcbundle "gvisor.dev/gvisor/runsc/ttc/bundle"
	"gvisor.dev/gvisor/runsc/ttc/cluster"
)

func TestDistributedRepositoryCachePathIsPrivateAndStable(t *testing.T) {
	active := t.TempDir()
	first := distributedRepositoryCachePath(active, "physical-a", "/run/ttc/volumes/logical-volume")
	if first != distributedRepositoryCachePath(active, "physical-a", "/run/ttc/volumes/logical-volume") {
		t.Fatal("repository cache path is not deterministic")
	}
	wantParent := filepath.Join(active, "containers", "physical-a", "repositories", "remote")
	if filepath.Dir(first) != wantParent {
		t.Fatalf("repository cache parent=%q, want %q", filepath.Dir(first), wantParent)
	}
	if first == distributedRepositoryCachePath(active, "physical-a", "/run/ttc/volumes/other") {
		t.Fatal("different repository sources alias the same cache path")
	}
}

type testSnapshotProviderLookup struct {
	found bool
	err   error
}

func (lookup testSnapshotProviderLookup) SnapshotProvider(snapshot uint64) (cluster.SnapshotOriginProvider, bool, error) {
	return cluster.SnapshotOriginProvider{SnapshotID: snapshot, NodeID: "node-a"}, lookup.found, lookup.err
}

// A rehydration may import its branch while the provider that published the
// branch has yet to complete the handoff of its snapshot: the superseded
// branch it discards keeps its root in the frozen snapshot until then, and
// the import, which replaces the root, waits for the handoff rather than
// failing.
func TestRemoteRepositoryImportWaitsOutAHandoff(t *testing.T) {
	manager, err := ttcvolume.OpenManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repository, err := manager.CreateWithOrigin("family", 100)
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	ino, err := repository.CreateRegular(ttcvolume.MainBranch, ttcvolume.RootInode, "payload", 0600, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := repository.WriteAt(ttcvolume.MainBranch, ino, []byte("payload"), 0); err != nil {
		t.Fatal(err)
	}
	if err := repository.ForkWithOrigins(ttcvolume.MainBranch, "returning", 101, 102); err != nil {
		t.Fatal(err)
	}
	descriptor, err := repository.DescribeRemoteSnapshot("returning")
	if err != nil {
		t.Fatal(err)
	}
	shared, err := ttcsnapshot.OpenSharedPackStore(filepath.Join(t.TempDir(), "shared"))
	if err != nil {
		t.Fatal(err)
	}
	if err := repository.PublishOriginHandoff(context.Background(), shared, 100); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.FreezeOriginHandoff(100); err != nil {
		t.Fatal(err)
	}
	if err := repository.RemoveBranch("returning"); err != nil {
		t.Fatal(err)
	}
	if err := repository.ImportRemoteBranchDescriptorWithOrigins(descriptor, "returning", 103, 104); !frozenForAuthorityHandoff(err) {
		t.Fatalf("import during the handoff = %v, want it refused as frozen", err)
	}
	done := make(chan error, 1)
	go func() {
		imported, created, err := importRemoteRepositoryBranch(manager, repository.Path(), manager.Capability().Mode, "peer-0", descriptor, "returning", []ttcsnapshot.SnapshotID{103, 104})
		if err == nil {
			if created {
				err = errors.New("the import created a repository where there was one")
			}
			err = errors.Join(err, imported.Close())
		}
		done <- err
	}()
	time.Sleep(300 * time.Millisecond)
	if err := repository.CompleteOriginHandoff(100); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("import across the handoff: %v", err)
	}
	if _, err := repository.Branch("returning"); err != nil {
		t.Fatalf("imported branch: %v", err)
	}
}

// A retiring node publishes the volatile origins its stores hold and
// settles the others. Its inventory of repositories also lists those of a
// container whose record is gone while its node-local state is not reclaimed
// yet, where publication does not find them: such an origin failed the
// retirement, "filesystem origin 16 is absent from node-local repositories",
// and is settled now, while one whose dependency is absent still fails it.
func TestRetiringNodeSettlesAnOriginPublicationDoesNotFind(t *testing.T) {
	var published, settled []ttcsnapshot.SnapshotID
	filesystem := map[ttcsnapshot.SnapshotID]struct{}{5: {}, 7: {}, 11: {}}
	inGraph := func(origin ttcsnapshot.SnapshotID) bool { return origin == 3 }
	publish := func(origin ttcsnapshot.SnapshotID) error {
		published = append(published, origin)
		switch origin {
		case 7:
			return absentFilesystemOrigin(origin)
		case 11:
			return fmt.Errorf("publishing backing filesystem origin 10 for origin 11: %w", absentFilesystemOrigin(10))
		}
		return nil
	}
	settle := func(origin ttcsnapshot.SnapshotID) error {
		settled = append(settled, origin)
		return nil
	}
	if err := publishRetiringOrigins([]ttcsnapshot.SnapshotID{3, 5, 7, 9}, filesystem, inGraph, publish, publish, settle); err != nil {
		t.Fatalf("retiring origins: %v", err)
	}
	if !slices.Equal(published, []ttcsnapshot.SnapshotID{3, 5, 7}) || !slices.Equal(settled, []ttcsnapshot.SnapshotID{7, 9}) {
		t.Fatalf("published %v and settled %v, want [3 5 7] and [7 9]", published, settled)
	}
	settled = nil
	err := publishRetiringOrigins([]ttcsnapshot.SnapshotID{11}, filesystem, inGraph, publish, publish, settle)
	if err == nil || !strings.Contains(err.Error(), "publishing remaining filesystem origin 11") || len(settled) != 0 {
		t.Fatalf("retiring an origin whose dependency is absent: %v, settled %v", err, settled)
	}
}

// A remote fork's handoff whose pack write failed, as on a full shared root,
// left the handoff that the publication began in the graph, which collects no
// object of an origin it hands off: the discard of the origin failed, "still
// owns 544 reachable objects", the authority kept it as the node's, and the
// node's retirement then published the whole capture, or failed for good. A
// discard cancels a handoff begun and not frozen, once a publication of the
// origin under way ends; it keeps one whose pack was committed, and refuses an
// origin frozen for its handoff, which completes instead.
func TestDiscardCancelsTheHandoffOfAFailedOrigin(t *testing.T) {
	authority, nodes := testNodeAuthority(t, "node-a")
	root := t.TempDir()
	graph, err := ttcsnapshot.Open(filepath.Join(root, "graph"))
	if err != nil {
		t.Fatal(err)
	}
	defer graph.Close()
	data, err := ttcsnapshot.OpenLocalDataStore(filepath.Join(root, "objects"))
	if err != nil {
		t.Fatal(err)
	}
	shared, err := ttcsnapshot.OpenSharedPackStore(filepath.Join(root, "snapshot-packs"))
	if err != nil {
		t.Fatal(err)
	}
	b := &runtimeBackend{
		dataRoot: root, nodeID: "node-a", snapshotGraph: graph, snapshotData: data, snapshotShared: shared,
		distributedSource: &distributedSourceRuntime{authority: authority, incarnation: nodes["node-a"].Incarnation},
	}
	// capture returns an origin of a capture whose publication began its
	// handoff. Unless published, its chunk's bulk is not in the data store,
	// which fails the publication after it began the handoff, as a pack write
	// that fails does.
	capture := func(name string, published bool) ttcsnapshot.SnapshotID {
		t.Helper()
		origin, sealState, built, err := b.allocateGraphSnapshotOrigin()
		if err != nil {
			t.Fatal(err)
		}
		defer built()
		chunk, err := graph.ReserveObject(origin, ttcsnapshot.ObjectKindMemoryChunk)
		if err != nil {
			t.Fatal(err)
		}
		if published {
			if err := data.Install(chunk, bytes.NewReader(make([]byte, 4096)), 4096); err != nil {
				t.Fatal(err)
			}
		}
		if err := graph.CommitReservedObject(chunk, name+"/pin", 4096, nil, nil); err != nil {
			t.Fatal(err)
		}
		if err := graph.SetRoot(name, chunk); err != nil {
			t.Fatal(err)
		}
		if err := graph.DeletePin(name + "/pin"); err != nil {
			t.Fatal(err)
		}
		if err := graph.Seal(origin, sealState); err != nil {
			t.Fatal(err)
		}
		if err := shared.PublishHandoff(context.Background(), graph, origin, data); (err == nil) != published {
			t.Fatalf("publishing %s: %v", name, err)
		}
		return origin
	}
	failed := capture("remote/failed", false)
	// A publication of the origin, as another's dependency, holds its lock
	// from its start to its end: the discard waits for it, rather than cancel
	// the handoff that it began.
	unlock := b.distributedSource.lockSnapshotOrigin(failed)
	discarded := make(chan error, 1)
	go func() { discarded <- b.discardFailedGraphHandoff(failed) }()
	time.Sleep(100 * time.Millisecond)
	if _, _, _, err := graph.SnapshotLedgerHandoffChanges(failed, 0); err != nil {
		t.Errorf("the discard canceled a handoff under way: %v", err)
	}
	unlock()
	if err := <-discarded; err != nil {
		t.Fatalf("discarding an origin whose handoff failed: %v", err)
	}
	if _, ok := graph.Snapshot(failed); ok {
		t.Error("the graph kept the discarded origin")
	}
	if provider, _, err := authority.SnapshotProvider(uint64(failed)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the authority kept the discarded origin: %+v, %v", provider, err)
	}
	published := capture("remote/published", true)
	_ = b.discardFailedGraphHandoff(published)
	if _, _, frozen, err := graph.SnapshotLedgerHandoffChanges(published, 0); err != nil || frozen {
		t.Errorf("the discard of an origin whose pack was committed canceled or froze its handoff: %t, %v", frozen, err)
	}
	frozen := capture("remote/frozen", false)
	if err := graph.FreezeSnapshotLedgerHandoff(frozen); err != nil {
		t.Fatal(err)
	}
	if err := b.discardFailedGraphHandoff(frozen); err == nil {
		t.Fatal("discarded an origin frozen for its handoff")
	}
	if !graph.SnapshotLedgerFrozen(frozen) {
		t.Error("the refused discard canceled the frozen handoff")
	}
	if provider, volatile, err := authority.SnapshotProvider(uint64(frozen)); err != nil || !volatile || provider.NodeID != "node-a" {
		t.Errorf("the frozen origin's provider: %+v, %t, %v; want node-a's", provider, volatile, err)
	}
}

// A retiring node publishes what its repositories hold. A fork of a
// dehydrated branch copies the branch's image to the node that runs it, and
// the copy's catalog refers to the image, which the shared GC retires once
// the node the branch ran on again removed it: publishing the catalog failed
// the retirement for good, "resolving filesystem origin 229 dependency 61:
// file does not exist". The retirement discards the copies of branches that
// no longer run on the node first, and keeps those whose branch's state they
// may hold, and every copy of a family that a transaction still reads from
// the node.
func TestRetiringNodeDiscardsCopiesOfSharedImages(t *testing.T) {
	root := t.TempDir()
	manager, err := ttcvolume.OpenManager(root)
	if err != nil {
		t.Fatal(err)
	}
	// The image, which another node published of a branch.
	source, err := manager.CreatePrivateWithOrigin(filepath.Join(root, "source"), "source", 100)
	if err != nil {
		t.Fatal(err)
	}
	ino, err := source.CreateRegular(ttcvolume.MainBranch, ttcvolume.RootInode, "payload", 0600, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := source.WriteAt(ttcvolume.MainBranch, ino, []byte("payload"), 0); err != nil {
		t.Fatal(err)
	}
	descriptor, err := source.DescribeRemoteSnapshot(ttcvolume.MainBranch)
	if err != nil {
		t.Fatal(err)
	}
	if err := source.Close(); err != nil {
		t.Fatal(err)
	}
	descriptor.Shared = true
	// The family's repository here, with a copy of the image for each branch.
	containerDir := filepath.Join(root, "containers", "family")
	path := filepath.Join(containerDir, "repositories", "upper")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	repository, err := manager.CreatePrivateWithOrigin(path, "family", 200)
	if err != nil {
		t.Fatal(err)
	}
	copies := []string{"b-removed", "b-shared", "b-elsewhere", "b-here", "b-publishing", "b-importing"}
	catalogs := make(map[string]ttcsnapshot.SnapshotID)
	for i, branch := range copies {
		catalogs[branch] = ttcsnapshot.SnapshotID(202 + 2*i)
		if err := repository.ImportRemoteBranchDescriptorWithOrigins(descriptor, branch, ttcsnapshot.SnapshotID(201+2*i), catalogs[branch]); err != nil {
			t.Fatal(err)
		}
	}
	if err := repository.Close(); err != nil {
		t.Fatal(err)
	}
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	repositories := fmt.Sprintf(`[{"source":"/upper","path":%q,"branch":"main","copy_mode":"full-copy","private":true}]`, path)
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
			{ID: "main", NodeID: "node-b"},
			{ID: "shared", FilesystemBranch: "b-shared", Unplaced: true, StorageState: "shared"},
			{ID: "elsewhere", FilesystemBranch: "b-elsewhere", NodeID: "node-b"},
			{ID: "here", FilesystemBranch: "b-here", NodeID: "node-a"},
			{ID: "publishing", FilesystemBranch: "b-publishing", Unplaced: true, StorageState: "publishing"},
		},
		DistributedForkImports: map[string]ttcbundle.DistributedForkImport{
			"import": {BranchID: "importing", FilesystemBranch: "b-importing"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	// The control state of two dehydrated branches' copies.
	control := func(branch string) string {
		return existingMemoryBranchDir(root, "family", "dehydrated", ttcbundle.BranchInfo{FilesystemBranch: branch})
	}
	for _, branch := range []string{"b-removed", "b-here"} {
		if err := os.MkdirAll(control(branch), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(control(branch), "control.json"), []byte("{}"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	branches := func() []string {
		t.Helper()
		names, err := manager.PrivateBranches(path)
		if err != nil {
			t.Fatal(err)
		}
		slices.Sort(names)
		return names
	}
	all := branches()
	backend := &runtimeBackend{dataRoot: root, nodeID: "node-a"}
	reading := &cluster.AuthorityState{Transactions: map[string]cluster.Transaction{"fork": {
		Identity:     cluster.ForkIdentity{TransactionID: "fork", SourceNodeID: "node-a", SourceContainer: "family"},
		SourceNeeded: true,
	}}}
	if err := backend.discardColdImageCopies(reading); err != nil {
		t.Fatal(err)
	}
	if got := branches(); !slices.Equal(got, all) {
		t.Fatalf("branches while a transaction reads the family from the node = %v, want all of %v", got, all)
	}
	for range 2 {
		if err := backend.discardColdImageCopies(&cluster.AuthorityState{}); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := branches(), []string{"b-here", "b-importing", "b-publishing", "main"}; !slices.Equal(got, want) {
		t.Fatalf("branches after the discard = %v, want %v", got, want)
	}
	if _, err := os.Stat(control("b-removed")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the removed branch's copy kept its control state (%v)", err)
	}
	if _, err := os.Stat(control("b-here")); err != nil {
		t.Fatalf("the control state of a branch placed here: %v", err)
	}
	// What the discarded copies held of the image is gone, for the
	// retirement to abandon their origins instead of publishing them.
	repository, err = manager.OpenPrivate(path)
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	for branch, catalog := range catalogs {
		empty, err := repository.OriginEmpty(catalog)
		if err != nil {
			t.Fatal(err)
		}
		discarded := branch == "b-removed" || branch == "b-shared" || branch == "b-elsewhere"
		if empty != discarded {
			t.Fatalf("catalog origin %d of %s empty=%t, want %t", catalog, branch, empty, discarded)
		}
	}
}

func TestSnapshotOriginAuthorityDistinguishesTombstones(t *testing.T) {
	for _, test := range []struct {
		name     string
		lookup   testSnapshotProviderLookup
		terminal bool
		wantErr  bool
	}{
		{name: "volatile", lookup: testSnapshotProviderLookup{found: true}},
		{name: "shared", lookup: testSnapshotProviderLookup{}},
		{name: "terminal", lookup: testSnapshotProviderLookup{err: os.ErrNotExist}, terminal: true},
		{name: "authority failure", lookup: testSnapshotProviderLookup{err: errors.New("authority unavailable")}, wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, volatile, terminal, err := snapshotOriginAuthority(test.lookup, 17)
			if volatile != test.lookup.found || terminal != test.terminal || (err != nil) != test.wantErr {
				t.Fatalf("snapshotOriginAuthority() = (volatile=%t, terminal=%t, err=%v), want (volatile=%t, terminal=%t, error=%t)", volatile, terminal, err, test.lookup.found, test.terminal, test.wantErr)
			}
		})
	}
}

func TestProviderBaselineReleaseWaitsForSharedAuthority(t *testing.T) {
	object := ttcsnapshot.ObjectID{Snapshot: 17, Kind: ttcsnapshot.ObjectKindMetadata, Ordinal: 1}
	state := &cluster.AuthorityState{
		NextSnapshotID:  64,
		VolatileOrigins: map[uint64]cluster.SnapshotOriginProvider{17: {NodeID: "node-a"}},
		SharedOrigins:   map[uint64]bool{},
	}
	publish := func() {
		delete(state.VolatileOrigins, 17)
		state.SharedOrigins[17] = true
	}
	for _, name := range []string{"root/filesystem/branch-a", "pin/open/branch-a"} {
		if providerBaselineCanBeReleased(state, name, object) {
			t.Fatalf("volatile provider baseline %q was releasable", name)
		}
		publish()
		if !providerBaselineCanBeReleased(state, name, object) {
			t.Fatalf("shared provider baseline %q was not releasable", name)
		}
		delete(state.SharedOrigins, 17)
		if providerBaselineCanBeReleased(state, name, object) {
			t.Fatalf("dead provider baseline %q was releasable", name)
		}
		state.VolatileOrigins[17] = cluster.SnapshotOriginProvider{NodeID: "node-a"}
	}
	publish()
	for _, name := range []string{"remote/17/operation/00000000", "edge/parent/0000", "root/bridge/edge/parent/0000", "root/cold/memory"} {
		if providerBaselineCanBeReleased(state, name, object) {
			t.Fatalf("non-provider reference %q was releasable", name)
		}
	}
}

func TestInactiveGraphReferenceReconciliationReleasesOnlyFencedClaims(t *testing.T) {
	sharedDead := ttcsnapshot.ObjectID{Snapshot: 17, Kind: ttcsnapshot.ObjectKindMetadata, Ordinal: 1}
	sharedLive := ttcsnapshot.ObjectID{Snapshot: 17, Kind: ttcsnapshot.ObjectKindMetadata, Ordinal: 2}
	volatileDead := ttcsnapshot.ObjectID{Snapshot: 19, Kind: ttcsnapshot.ObjectKindMetadata, Ordinal: 1}
	current := map[string]ttcsnapshot.ObjectID{
		"remote/17/dead/00000000":    sharedDead,
		"remote/17/live/00000000":    sharedLive,
		"remote/19/handoff/00000000": volatileDead,
		"root/cold-memory/17/stable": sharedDead,
	}
	desired := map[string]ttcsnapshot.ObjectID{"remote/17/live/00000000": sharedLive}
	state := cluster.NewAuthorityState()
	state.VolatileOrigins[19] = cluster.SnapshotOriginProvider{NodeID: "provider"}
	mutations, err := inactiveGraphReferenceMutations(state, current, desired)
	if err != nil {
		t.Fatal(err)
	}
	if len(mutations) != 1 || mutations[0].Name != "remote/17/dead/00000000" || mutations[0].Retain {
		t.Fatalf("inactive mutations=%+v, want one release for the fenced shared claim", mutations)
	}
	ledger := ttcsnapshot.NewReferenceLedger()
	objects := []ttcsnapshot.Object{
		{ID: sharedDead, State: ttcsnapshot.ObjectLive},
		{ID: sharedLive, State: ttcsnapshot.ObjectLive},
	}
	if err := ledger.ImportOrigin(sharedDead.Snapshot, objects, map[string]ttcsnapshot.ObjectID{
		"remote/17/dead/00000000":    sharedDead,
		"remote/17/live/00000000":    sharedLive,
		"root/cold-memory/17/stable": sharedDead,
	}); err != nil {
		t.Fatal(err)
	}
	if err := applySharedReferenceBatches(ledger, mutations); err != nil {
		t.Fatal(err)
	}
	references := ledger.References()
	if _, ok := references["remote/17/dead/00000000"]; ok {
		t.Fatal("fenced node claim remains in the shared ledger")
	}
	if references["remote/17/live/00000000"] != sharedLive || references["root/cold-memory/17/stable"] != sharedDead {
		t.Fatalf("reconciliation changed live references: %+v", references)
	}
}

func TestInactiveClaimReconciliationKeepsAClaimRetainedMeanwhile(t *testing.T) {
	inherited := ttcsnapshot.ObjectID{Snapshot: 17, Kind: ttcsnapshot.ObjectKindMetadata, Ordinal: 1}
	handoff := ttcsnapshot.ObjectID{Snapshot: 17, Kind: ttcsnapshot.ObjectKindMetadata, Ordinal: 2}
	ledger := ttcsnapshot.NewReferenceLedger()
	if err := ledger.ImportOrigin(17, []ttcsnapshot.Object{
		{ID: inherited, State: ttcsnapshot.ObjectLive},
		{ID: handoff, State: ttcsnapshot.ObjectLive},
	}, map[string]ttcsnapshot.ObjectID{
		"remote/17/fenced/00000000":   inherited,
		"remote/17/released/00000000": inherited,
		"root/cold-memory/17/stable":  handoff,
	}); err != nil {
		t.Fatal(err)
	}
	state := cluster.NewAuthorityState()
	state.NextSnapshotID = 18
	state.SharedOrigins[17] = true
	withLedger := func(fn func(*ttcsnapshot.ReferenceLedger) error) error { return fn(ledger) }
	claims := func() (*cluster.AuthorityState, map[string]ttcsnapshot.ObjectID, error) {
		// While the nodes' inventories are read, which name neither: a remote
		// fork's handoff writes its claim's intent after its node's was read
		// and retains the claim, and another claim's owner releases it.
		if err := ledger.ApplyReference("retain-handoff", "remote/17/handoff/00000000", handoff, true); err != nil {
			return nil, nil, err
		}
		if err := ledger.ApplyReference("release-released", "remote/17/released/00000000", inherited, false); err != nil {
			return nil, nil, err
		}
		return state, map[string]ttcsnapshot.ObjectID{}, nil
	}
	if err := reconcileInactiveClaims(withLedger, claims); err != nil {
		t.Fatal(err)
	}
	references := ledger.References()
	if references["remote/17/handoff/00000000"] != handoff {
		t.Fatalf("the claim retained while the inventories were read was released: %+v", references)
	}
	if _, ok := references["remote/17/fenced/00000000"]; ok {
		t.Fatalf("the claim no inventory names was kept: %+v", references)
	}
}

// A branch's cold reference names come back: running from the same roots
// twice, between two publications or after a rehydration canceled one, a
// branch names them alike. Each reconciliation pass retains and releases
// them anew, and the roots' origin keeps its reference.
func TestColdReferenceNamesComeBack(t *testing.T) {
	root := ttcsnapshot.ObjectID{Snapshot: 1, Ordinal: 6, Kind: ttcsnapshot.ObjectKindMetadata}
	ledger := ttcsnapshot.NewReferenceLedger()
	const baseline = "root/provider/1/baseline"
	if err := ledger.ImportOrigin(1, []ttcsnapshot.Object{{ID: root, State: ttcsnapshot.ObjectLive}}, map[string]ttcsnapshot.ObjectID{baseline: root}); err != nil {
		t.Fatal(err)
	}
	const running, published = "root/cold/running", "root/cold/published"
	previous := baseline
	for pass, name := range []string{running, published, running, published, running} {
		desired := map[string]ttcsnapshot.ObjectID{name: root}
		mutations := coldReferenceMutations(desired, ledger.References(), []string{name}, []string{previous}, uint64(pass+1))
		if err := applySharedReferenceBatches(ledger, mutations); err != nil {
			t.Fatalf("pass %d: %v", pass+1, err)
		}
		previous = name
		if references := ledger.References(); len(references) != 1 || references[name] != root {
			t.Fatalf("after pass %d to %q, references are %v", pass+1, name, references)
		}
	}
	if collected, err := ledger.Collect(16); err != nil || collected != 0 {
		t.Fatalf("collection of a referenced origin = (%d, %v), want nothing", collected, err)
	}
}

// A coordinator that rebuilt its ledger while a publication's origin was
// still volatile, its provider's import having reached the ledger before,
// holds the origin in no ledger once the publication makes it shared:
// reconciliation imports it, as a rebuild would, before it retains the
// publication's roots, which every pass failed to retain before.
func TestReconciliationImportsAnOriginTheLedgerMissed(t *testing.T) {
	ledger := ttcsnapshot.NewReferenceLedger()
	old := ttcsnapshot.ObjectID{Snapshot: 1, Ordinal: 1, Kind: ttcsnapshot.ObjectKindMetadata}
	if err := ledger.ImportOrigin(1, []ttcsnapshot.Object{{ID: old, State: ttcsnapshot.ObjectLive}}, map[string]ttcsnapshot.ObjectID{"root/cold/old": old}); err != nil {
		t.Fatal(err)
	}
	root := ttcsnapshot.ObjectID{Snapshot: 2, Ordinal: 3, Kind: ttcsnapshot.ObjectKindMetadata}
	state := &cluster.AuthorityState{NextSnapshotID: 4, SharedOrigins: map[uint64]bool{1: true, 2: true}}
	desired := map[string]ttcsnapshot.ObjectID{"root/cold/old": old, "root/cold/new": root}
	retain := []string{"root/cold/new"}
	if err := applySharedReferenceBatches(ledger, coldReferenceMutations(desired, ledger.References(), retain, nil, 1)); err == nil || !strings.Contains(err.Error(), "cannot be retained") {
		t.Fatalf("retaining a root of an origin the ledger missed = %v, want it refused", err)
	}
	missed := missedSharedOrigins(state, ledger.Origins(), desired, retain)
	if len(missed) != 1 || len(missed[2]) != 1 || missed[2]["root/cold/new"] != root {
		t.Fatalf("missed origins = %v, want origin 2's new root", missed)
	}
	references, err := missedOriginBaseline(state, 2, map[string]ttcsnapshot.ObjectID{"root/memory": root}, missed[2])
	if err != nil {
		t.Fatal(err)
	}
	if err := ledger.ImportOrigin(2, []ttcsnapshot.Object{{ID: root, State: ttcsnapshot.ObjectLive}}, references); err != nil {
		t.Fatal(err)
	}
	if err := applySharedReferenceBatches(ledger, coldReferenceMutations(desired, ledger.References(), retain, nil, 2)); err != nil {
		t.Fatalf("retaining the root once its origin is imported: %v", err)
	}
	if got := ledger.References()["root/cold/new"]; got != root {
		t.Fatalf("the publication's root selects %s, want %s", got, root)
	}

	// An origin still volatile is its provider's, and one retired is gone:
	// neither is imported so.
	volatile := ttcsnapshot.ObjectID{Snapshot: 3, Ordinal: 1, Kind: ttcsnapshot.ObjectKindMetadata}
	state.SharedOrigins[3] = true
	state.VolatileOrigins = map[uint64]cluster.SnapshotOriginProvider{3: {SnapshotID: 3, NodeID: "node-a"}}
	if missed := missedSharedOrigins(state, ledger.Origins(), map[string]ttcsnapshot.ObjectID{"root/cold/volatile": volatile}, []string{"root/cold/volatile"}); len(missed) != 0 {
		t.Fatalf("a volatile origin was taken for missed: %v", missed)
	}
	delete(state.VolatileOrigins, 3)
	state.RetiredOrigins = map[uint64]cluster.SharedPackRetirement{3: {}}
	if missed := missedSharedOrigins(state, ledger.Origins(), map[string]ttcsnapshot.ObjectID{"root/cold/volatile": volatile}, []string{"root/cold/volatile"}); len(missed) != 0 {
		t.Fatalf("a retired origin was taken for missed: %v", missed)
	}
}

// A node releases its claims on a shared origin's objects once its repository
// no longer holds them, and a pass installs the roots the authority selects
// only from time to time. A publication of a tree unchanged since a canceled
// publication's origin was rolled forward to shared storage names that
// origin's objects, with no bridge of its own: once its node released its
// claim, the tree's root was reclaimed before any pass retained it, and every
// pass after failed, "owned object ... cannot be retained". A release installs
// the authority's roots first; a retain, which takes no reference away, waits
// for no pass.
func TestClaimReleaseKeepsAPublishedRoot(t *testing.T) {
	sharedRoot := t.TempDir()
	packs, err := ttcsnapshot.OpenSharedPackStore(filepath.Join(sharedRoot, "snapshot-packs"))
	if err != nil {
		t.Fatal(err)
	}
	service := &sharedReferenceService{sharedRoot: sharedRoot, packs: packs}
	root := ttcsnapshot.ObjectID{Snapshot: 9, Ordinal: 0x0f, Kind: ttcsnapshot.ObjectKindMetadata}
	claim := func(operation string) map[string]ttcsnapshot.ObjectID {
		roots, err := graphReferenceRoots(9, operation, []cluster.SnapshotRootBinding{{Object: root.String()}})
		if err != nil {
			t.Fatal(err)
		}
		return roots
	}
	// The canceled publication's origin, with its provider's baseline and
	// the claim of the node that kept its tree.
	kept := claim("branch-kept")
	references := providerBaselineReferences(9, map[string]ttcsnapshot.ObjectID{"root/filesystem/main": root})
	for name, object := range kept {
		references[name] = object
	}
	ledger := ttcsnapshot.NewReferenceLedger()
	if err := ledger.ImportOrigin(9, []ttcsnapshot.Object{{ID: root, State: ttcsnapshot.ObjectLive}}, references); err != nil {
		t.Fatal(err)
	}
	withLedger := func(fn func(*ttcsnapshot.ReferenceLedger) error) error { return fn(ledger) }
	// Shared, the origin is no longer its provider's: a pass releases the
	// provider's baseline, and the claim is the root's last reference.
	state := &cluster.AuthorityState{NextSnapshotID: 10, SharedOrigins: map[uint64]bool{9: true}, Branches: map[string]cluster.BranchAuthority{}}
	if err := service.reconcileColdReferencesOf(state, withLedger); err != nil {
		t.Fatal(err)
	}
	if got := ledger.References(); len(got) != 1 {
		t.Fatalf("once the origin is shared, references are %v, want the claim alone", got)
	}
	// The publication of the unchanged tree commits.
	manifest := coldBranchManifest{
		Version: 5, Container: "family", Branch: "main", PublicationID: "publication-2", Kind: "stop",
		CreatedAt: time.Now().UTC(), Filesystems: []coldFilesystemSnapshot{{
			Root: cluster.FilesystemRootDescriptor{
				Source: "rootfs", RepositoryID: "repository", RestoreID: "repository", BranchID: "ttc-publish-2",
				Root: root.String(), NextInode: 10,
			},
			Origins: []uint64{9},
		}},
	}
	path := coldManifestPath(sharedRoot, manifest.Container, manifest.Branch, manifest.PublicationID)
	if err := writeDurableJSON(path, &manifest); err != nil {
		t.Fatal(err)
	}
	relative, err := filepath.Rel(sharedRoot, path)
	if err != nil {
		t.Fatal(err)
	}
	state.Branches["main"] = cluster.BranchAuthority{FamilyID: "family", BranchID: "main", PublicationID: manifest.PublicationID, Roots: cluster.DurableRoots{FilesystemRoot: relative}}
	passes := 0
	reconcile := func() error {
		passes++
		return service.reconcileColdReferencesOf(state, withLedger)
	}
	// A release whose pass fails releases nothing.
	failing := func() error { return errors.New("authority unavailable") }
	if err := mutateSharedRoots(failing, withLedger, kept, false); err == nil || !strings.Contains(err.Error(), "authority unavailable") {
		t.Fatalf("a release whose pass failed = %v, want its error", err)
	}
	for name, object := range kept {
		if ledger.References()[name] != object {
			t.Fatalf("a release whose pass failed took the claim %q", name)
		}
	}
	if err := mutateSharedRoots(reconcile, withLedger, kept, false); err != nil {
		t.Fatalf("releasing the node's claim: %v", err)
	}
	if passes != 1 {
		t.Fatalf("the release made %d passes first, want 1", passes)
	}
	if collected, err := ledger.Collect(16); err != nil || collected != 0 {
		t.Fatalf("collection after the claim's release = (%d, %v), want nothing", collected, err)
	}
	if err := service.reconcileColdReferencesOf(state, withLedger); err != nil {
		t.Fatalf("a pass after the claim's release: %v", err)
	}
	identity := coldBranchReferenceIdentity("family", "main", manifest.PublicationID)
	rootName := fmt.Sprintf("root/cold/%x", sha256.Sum256([]byte(identity+"\x00rootfs\x00"+root.String())))
	if got := ledger.References(); len(got) != 1 || got[rootName] != root {
		t.Fatalf("references are %v, want the publication's root alone as %q", got, rootName)
	}
	fork := claim("fork")
	if err := mutateSharedRoots(reconcile, withLedger, fork, true); err != nil || passes != 1 {
		t.Fatalf("retaining a claim = %v after %d passes, want it retained after the release's one", err, passes)
	}
	for name, object := range fork {
		if ledger.References()[name] != object {
			t.Fatalf("the retained claim %q is not the ledger's", name)
		}
	}
}

func TestTerminalSourceAction(t *testing.T) {
	tests := []struct {
		name   string
		tx     *cluster.Transaction
		err    error
		action string
		done   bool
	}{
		{name: "independent", tx: &cluster.Transaction{State: cluster.TransactionIndependent}, action: "distributed-complete", done: true},
		{name: "canceled", tx: &cluster.Transaction{State: cluster.TransactionCanceled}, action: "distributed-cancel", done: true},
		{name: "failed", tx: &cluster.Transaction{State: cluster.TransactionFailed}, action: "distributed-cancel", done: true},
		{name: "retired", err: os.ErrNotExist, action: "distributed-cancel", done: true},
		{name: "published", tx: &cluster.Transaction{State: cluster.TransactionPublished}},
		{name: "read error", err: errors.New("authority unavailable")},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			action, done := terminalSourceAction(test.tx, test.err)
			if action != test.action || done != test.done {
				t.Fatalf("terminalSourceAction() = (%q, %t), want (%q, %t)", action, done, test.action, test.done)
			}
		})
	}
}

// A durable branch's diff base is kept with its tree's root, though no tree
// reaches it: a fork's, the fork point, once its source has changed and the
// node that ran the fork has let go of its origin. A base that is the root,
// as every manifest's was before, adds no reference, and the root's name is
// the one it always had.
func TestColdFilesystemReferencesKeepTheDiffBase(t *testing.T) {
	sharedRoot := t.TempDir()
	packs, err := ttcsnapshot.OpenSharedPackStore(filepath.Join(sharedRoot, "snapshot-packs"))
	if err != nil {
		t.Fatal(err)
	}
	root := ttcsnapshot.ObjectID{Snapshot: 3, Ordinal: 0x112, Kind: ttcsnapshot.ObjectKindMetadata}
	base := ttcsnapshot.ObjectID{Snapshot: 1, Ordinal: 6, Kind: ttcsnapshot.ObjectKindMetadata}
	state := &cluster.AuthorityState{
		NextSnapshotID:  8,
		SharedOrigins:   map[uint64]bool{1: true, 3: true},
		VolatileOrigins: map[uint64]cluster.SnapshotOriginProvider{5: {SnapshotID: 5, NodeID: "node-a"}},
		Branches:        map[string]cluster.BranchAuthority{},
	}
	filesystem := func(base string) coldFilesystemSnapshot {
		return coldFilesystemSnapshot{
			Root: cluster.FilesystemRootDescriptor{
				Source: "rootfs", RepositoryID: "repository", RestoreID: "repository", BranchID: "ttc-publish-1",
				Root: root.String(), BaseRoot: base, NextInode: 10,
			},
			Origins: []uint64{3},
		}
	}
	manifest := coldBranchManifest{
		Version: 5, Container: "container", Branch: "fork", PublicationID: "publication-1", Kind: "stop",
		CreatedAt: time.Now().UTC(), Filesystems: []coldFilesystemSnapshot{filesystem(base.String())},
	}
	path := coldManifestPath(sharedRoot, manifest.Container, manifest.Branch, manifest.PublicationID)
	if err := writeDurableJSON(path, &manifest); err != nil {
		t.Fatal(err)
	}
	relative, err := filepath.Rel(sharedRoot, path)
	if err != nil {
		t.Fatal(err)
	}
	state.Branches["fork"] = cluster.BranchAuthority{FamilyID: "family", BranchID: "fork", PublicationID: manifest.PublicationID, Roots: cluster.DurableRoots{FilesystemRoot: relative}}
	service := &sharedReferenceService{sharedRoot: sharedRoot, packs: packs}
	desired, owners, err := service.authoritativeColdReferences(state)
	if err != nil {
		t.Fatal(err)
	}
	identity := coldBranchReferenceIdentity("family", "fork", manifest.PublicationID)
	rootName := fmt.Sprintf("root/cold/%x", sha256.Sum256([]byte(identity+"\x00rootfs\x00"+root.String())))
	if len(desired) != 2 || desired[rootName] != root {
		t.Fatalf("the references of a fork's publication are %v, want its root as %q and its base", desired, rootName)
	}
	for name, object := range desired {
		what := "root"
		if name != rootName {
			if object != base {
				t.Fatalf("reference %q selects %s, want the base %s", name, object, base)
			}
			what = "diff base"
		}
		if want := fmt.Sprintf("the %s of filesystem \"rootfs\" of branch \"fork\" of \"family\"", what); owners[name] != want {
			t.Fatalf("reference %q is described as %q, want %q", name, owners[name], want)
		}
	}
	for _, test := range []struct {
		name string
		base string
	}{
		{name: "a base that is the root", base: root.String()},
		{name: "no base", base: ""},
		{name: "a base its provider still holds", base: ttcsnapshot.ObjectID{Snapshot: 5, Ordinal: 1, Kind: ttcsnapshot.ObjectKindMetadata}.String()},
		{name: "a base whose origin is gone", base: ttcsnapshot.ObjectID{Snapshot: 2, Ordinal: 1, Kind: ttcsnapshot.ObjectKindMetadata}.String()},
	} {
		references, err := coldFilesystemRootReferences(state, identity, filesystem(test.base))
		if err != nil || len(references) != 1 || references[rootName] != root {
			t.Fatalf("%s: references = (%v, %v), want the root alone as %q", test.name, references, err, rootName)
		}
	}
}

// A durable branch's root that names an object its origin no longer holds
// keeps nothing, and a pass of the coordinator's leaves it out, naming it
// once, as it does when the ledger missed the origin. Its retain failed every
// pass, and with them the coordinator's collections and its node's stop: a
// remote fork's filesystem diff base, which only its node's claim kept, was
// collected while the node was offline, and the fork's next dehydration
// published a cold manifest that names it.
func TestColdRootsOfCollectedObjectsKeepNothing(t *testing.T) {
	sharedRoot, localRoot := t.TempDir(), t.TempDir()
	packs, err := ttcsnapshot.OpenSharedPackStore(filepath.Join(sharedRoot, "snapshot-packs"))
	if err != nil {
		t.Fatal(err)
	}
	// Origin 9, which the ledger has, holds the fork's tree and no longer
	// its diff base.
	tree := ttcsnapshot.ObjectID{Snapshot: 9, Ordinal: 0x10, Kind: ttcsnapshot.ObjectKindMetadata}
	base := ttcsnapshot.ObjectID{Snapshot: 9, Ordinal: 0x01, Kind: ttcsnapshot.ObjectKindMetadata}
	ledger := ttcsnapshot.NewReferenceLedger()
	if err := ledger.ImportOrigin(9, []ttcsnapshot.Object{{ID: tree, State: ttcsnapshot.ObjectLive}}, map[string]ttcsnapshot.ObjectID{"remote/9/branch-f/00000000": tree}); err != nil {
		t.Fatal(err)
	}
	// Origin 11, which the ledger missed, holds another branch's tree and
	// no longer its diff base.
	graph, err := ttcsnapshot.Open(filepath.Join(localRoot, "graph"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { graph.Close() })
	local, err := ttcsnapshot.OpenLocalDataStore(filepath.Join(localRoot, "local"))
	if err != nil {
		t.Fatal(err)
	}
	if err := graph.AdoptWorking(11); err != nil {
		t.Fatal(err)
	}
	missedTree, err := graph.CreateObject(11, "construction/tree", ttcsnapshot.ObjectKindMetadata, []byte("tree"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := graph.Seal(11, ttcsnapshot.SnapshotSealedLocal); err != nil {
		t.Fatal(err)
	}
	if err := packs.Publish(context.Background(), graph, 11, local); err != nil {
		t.Fatal(err)
	}
	missedBase := ttcsnapshot.ObjectID{Snapshot: 11, Ordinal: 0x77, Kind: ttcsnapshot.ObjectKindMetadata}
	state := &cluster.AuthorityState{NextSnapshotID: 12, SharedOrigins: map[uint64]bool{9: true, 11: true}, Branches: map[string]cluster.BranchAuthority{}}
	type branchRoot struct {
		family, branch string
		object         ttcsnapshot.ObjectID
	}
	publish := func(tree, base branchRoot) {
		t.Helper()
		manifest := coldBranchManifest{
			Version: 5, Container: tree.family, Branch: tree.branch, PublicationID: "publication-" + tree.branch, Kind: "stop",
			CreatedAt: time.Now().UTC(), Filesystems: []coldFilesystemSnapshot{{
				Root: cluster.FilesystemRootDescriptor{
					Source: "rootfs", RepositoryID: "repository", RestoreID: "repository", BranchID: "ttc-publish-" + tree.branch,
					Root: tree.object.String(), BaseRoot: base.object.String(), NextInode: 10,
				},
				Origins: []uint64{uint64(tree.object.Snapshot)},
			}},
		}
		path := coldManifestPath(sharedRoot, manifest.Container, manifest.Branch, manifest.PublicationID)
		if err := writeDurableJSON(path, &manifest); err != nil {
			t.Fatal(err)
		}
		relative, err := filepath.Rel(sharedRoot, path)
		if err != nil {
			t.Fatal(err)
		}
		state.Branches[tree.branch] = cluster.BranchAuthority{FamilyID: tree.family, BranchID: tree.branch, PublicationID: manifest.PublicationID, Roots: cluster.DurableRoots{FilesystemRoot: relative}}
	}
	trees := []branchRoot{{"fork-1", "f", tree}, {"family", "g", missedTree}}
	bases := []branchRoot{{"fork-1", "f", base}, {"family", "g", missedBase}}
	for index := range trees {
		publish(trees[index], bases[index])
	}
	var log bytes.Buffer
	service := &sharedReferenceService{sharedRoot: sharedRoot, packs: packs, stderr: &log}
	withLedger := func(fn func(*ttcsnapshot.ReferenceLedger) error) error { return fn(ledger) }
	for pass := 1; pass <= 2; pass++ {
		if err := service.reconcileColdReferencesOf(state, withLedger); err != nil {
			t.Fatalf("pass %d with roots on collected objects: %v", pass, err)
		}
	}
	name := func(root branchRoot) string {
		identity := coldBranchReferenceIdentity(root.family, root.branch, "publication-"+root.branch)
		return fmt.Sprintf("root/cold/%x", sha256.Sum256([]byte(identity+"\x00rootfs\x00"+root.object.String())))
	}
	references := ledger.References()
	for _, root := range trees {
		if got := references[name(root)]; got != root.object {
			t.Fatalf("branch %q's tree is not retained: the references are %v", root.branch, references)
		}
	}
	var want []string
	for _, root := range bases {
		if got, ok := references[name(root)]; ok {
			t.Fatalf("branch %q's diff base is retained as %s", root.branch, got)
		}
		want = append(want, fmt.Sprintf("ttcd: warning: the diff base of filesystem \"rootfs\" of branch %q of %q is object %s, which shared origin %d no longer holds; the shared GC leaves it out", root.branch, root.family, root.object, root.object.Snapshot))
	}
	got := strings.Split(strings.TrimSuffix(log.String(), "\n"), "\n")
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("the passes logged %q, want %q, each once", got, want)
	}
	// Collection goes on, and keeps the trees.
	if _, err := ledger.Collect(16); err != nil {
		t.Fatal(err)
	}
	for _, root := range trees {
		if ledger.Collected(root.object) {
			t.Fatalf("branch %q's tree was collected", root.branch)
		}
	}
}

func TestColdReferenceIdentityIsScopedToPublication(t *testing.T) {
	first := coldBranchReferenceIdentity("family", "main", "publication-first")
	second := coldBranchReferenceIdentity("family", "main", "publication-second")
	if first == second {
		t.Fatal("two durable activations reused one reference identity")
	}
	origin := ttcsnapshot.SnapshotID(17)
	object := ttcsnapshot.ObjectID{Snapshot: origin, Kind: ttcsnapshot.ObjectKindMetadata, Ordinal: 1}
	if coldMemoryReferenceName(origin, first, "root/control", object) == coldMemoryReferenceName(origin, second, "root/control", object) {
		t.Fatal("two durable memory activations reused one named reference")
	}
	// Ready and Committed both carry the same publication ID, so the candidate
	// pin and final branch pin are deliberately identical across the atomic
	// authority transition.
	if got := coldBranchReferenceIdentity("family", "main", "publication-first"); got != first {
		t.Fatalf("stable publication identity=%q, want %q", got, first)
	}
}

func TestProviderBaselineReferencesAreOriginScoped(t *testing.T) {
	ledger := ttcsnapshot.NewReferenceLedger()
	const providerName = "root/filesystem-base/stable-branch"
	for _, origin := range []ttcsnapshot.SnapshotID{11, 13} {
		root := ttcsnapshot.ObjectID{Snapshot: origin, Kind: ttcsnapshot.ObjectKindMetadata, Ordinal: 1}
		references := providerBaselineReferences(origin, map[string]ttcsnapshot.ObjectID{providerName: root})
		if err := ledger.ImportOrigin(origin, []ttcsnapshot.Object{{ID: root, State: ttcsnapshot.ObjectLive}}, references); err != nil {
			t.Fatalf("import origin %d: %v", origin, err)
		}
		wantName := providerBaselineReferenceName(origin, providerName)
		if got := ledger.References()[wantName]; got != root {
			t.Fatalf("origin %d provider reference=%s, want %s", origin, got, root)
		}
	}
	if first, second := providerBaselineReferenceName(11, providerName), providerBaselineReferenceName(13, providerName); first == second {
		t.Fatalf("provider generations reused reference name %q", first)
	}
	bridge := "root/bridge/edge/parent/0000"
	if got := providerBaselineReferenceName(13, bridge); got != bridge {
		t.Fatalf("structural bridge was namespaced as %q", got)
	}
}

func TestManifestReferenceLivenessFollowsParentAuthority(t *testing.T) {
	state := &cluster.AuthorityState{
		NextSnapshotID:  64,
		VolatileOrigins: map[uint64]cluster.SnapshotOriginProvider{},
		SharedOrigins:   map[uint64]bool{17: true},
		RetiredOrigins:  map[uint64]cluster.SharedPackRetirement{},
	}
	parent := ttcsnapshot.ObjectID{Snapshot: 17, Kind: ttcsnapshot.ObjectKindMemoryNode, Ordinal: 3}
	edge := "edge/" + parent.String() + "/0004"
	for _, name := range []string{edge, "root/bridge/" + edge, "root/branch/main"} {
		if live, err := manifestReferenceIsLive(state, name); err != nil || !live {
			t.Fatalf("live reference %q = (%t, %v), want (true, nil)", name, live, err)
		}
	}
	// Neither volatile nor shared: abandoned, or retired.
	delete(state.SharedOrigins, 17)
	if live, err := manifestReferenceIsLive(state, edge); err != nil || live {
		t.Fatalf("dead parent edge = (%t, %v), want (false, nil)", live, err)
	}
	state.RetiredOrigins[17] = cluster.SharedPackRetirement{SnapshotID: 17, GCGeneration: 1, RetiredAt: time.Unix(1, 0)}
	if live, err := manifestReferenceIsLive(state, edge); err != nil || live {
		t.Fatalf("retired parent edge = (%t, %v), want (false, nil)", live, err)
	}
	if _, err := manifestReferenceIsLive(state, "edge/not-an-object/0001"); err == nil {
		t.Fatal("malformed structural edge was accepted")
	}
	future := ttcsnapshot.ObjectID{Snapshot: 64, Kind: ttcsnapshot.ObjectKindMemoryNode, Ordinal: 1}
	if _, err := manifestReferenceIsLive(state, "edge/"+future.String()+"/0000"); err == nil {
		t.Fatal("unallocated parent origin was accepted")
	}
}

func TestPublicationBridgePinsProviderRootsAcrossHandoff(t *testing.T) {
	provider := ttcsnapshot.NewReferenceLedger()
	shared := ttcsnapshot.NewReferenceLedger()
	origin := ttcsnapshot.SnapshotID(17)
	root := ttcsnapshot.ObjectID{Snapshot: origin, Kind: ttcsnapshot.ObjectKindMetadata, Ordinal: 1}
	objects := []ttcsnapshot.Object{{ID: root, State: ttcsnapshot.ObjectLive}}
	baseline := map[string]ttcsnapshot.ObjectID{"root/branch/main": root}
	if err := provider.ImportOrigin(origin, objects, baseline); err != nil {
		t.Fatal(err)
	}
	if err := shared.ImportOrigin(origin, objects, baseline); err != nil {
		t.Fatal(err)
	}
	bridges := publicationBridgeReferences(origin, baseline)
	if len(bridges) != 1 {
		t.Fatalf("bridges=%+v, want one", bridges)
	}
	bridge := bridges[0]
	if isProviderBaselineReference(bridge.Name) {
		t.Fatalf("publication bridge %q was classified as a disposable provider baseline", bridge.Name)
	}
	if matched := regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`).MatchString(bridge.RetainOperation); !matched {
		t.Fatalf("publication bridge operation %q is not a valid cluster operation ID", bridge.RetainOperation)
	}
	if err := shared.ApplyReference(bridge.RetainOperation, bridge.Name, bridge.Object, true); err != nil {
		t.Fatal(err)
	}
	// This is the mutation that raced the bulk pack write: the provider's
	// branch root disappeared before the final publication commit.
	if err := shared.ApplyHandoff(origin, 0, []ttcsnapshot.SnapshotReferenceMutation{{
		Sequence: 1, Operation: "release-provider-root", Name: "root/branch/main", Object: root, Retain: false,
	}}); err != nil {
		t.Fatal(err)
	}
	if err := shared.ApplyReference("retain-cold-root", "root/cold/branch", root, true); err != nil {
		t.Fatalf("cold root could not replace publication bridge: %v", err)
	}
	if err := shared.ApplyReference("release-publication-bridge", bridge.Name, root, false); err != nil {
		t.Fatal(err)
	}
	inspection := shared.Inspect()
	if got := inspection.Objects[root]; got != 1 {
		t.Fatalf("root refs=%d, want one durable cold root; inspection=%+v", got, inspection)
	}
}

func TestPublicationBridgeIntentLifetime(t *testing.T) {
	state := cluster.NewAuthorityState()
	state.Transactions["fork-live"] = cluster.Transaction{State: cluster.TransactionPublished}
	transaction := sharedPublicationBridgeIntent{
		Version: sharedPublicationBridgeIntentVersion, Snapshot: 17,
		Kind: sharedPublicationBridgeTransaction, Transaction: "fork-live", CreatedAt: time.Now(),
	}
	if !publicationBridgeIntentNeeded(state, transaction) {
		t.Fatal("nonterminal graph handoff did not preserve its publication bridge")
	}
	completed := state.Transactions["fork-live"]
	completed.State = cluster.TransactionIndependent
	state.Transactions["fork-live"] = completed
	if publicationBridgeIntentNeeded(state, transaction) {
		t.Fatal("terminal graph handoff retained its publication bridge")
	}

	publication := sharedPublicationBridgeIntent{
		Version: sharedPublicationBridgeIntentVersion, Snapshot: 19,
		Kind: sharedPublicationBridgePublication, Family: "family", Branch: "main", PublicationID: "publish-1", CreatedAt: time.Now(),
	}
	state.Publications["arbitrary-map-key"] = cluster.PublicationRecord{
		FamilyID: "family", BranchID: "main", PublicationID: "publish-1", State: cluster.PublicationReady,
	}
	if !publicationBridgeIntentNeeded(state, publication) {
		t.Fatal("ready branch publication did not preserve its publication bridge")
	}
	record := state.Publications["arbitrary-map-key"]
	record.State = cluster.PublicationCommitted
	state.Publications["arbitrary-map-key"] = record
	if publicationBridgeIntentNeeded(state, publication) {
		t.Fatal("committed branch publication retained its publication bridge")
	}
}

func TestPublicationBridgeIntentRoundTrip(t *testing.T) {
	root := t.TempDir()
	intent := sharedPublicationBridgeIntent{
		Version: sharedPublicationBridgeIntentVersion, Snapshot: 23,
		Kind: sharedPublicationBridgeTransaction, Transaction: "fork-roundtrip", CreatedAt: time.Now().UTC(),
	}
	if err := persistSharedPublicationBridgeIntent(root, intent); err != nil {
		t.Fatal(err)
	}
	intents, err := loadSharedPublicationBridgeIntents(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(intents) != 1 || intents[0].Snapshot != intent.Snapshot || intents[0].Transaction != intent.Transaction {
		t.Fatalf("loaded intents=%+v, want %+v", intents, intent)
	}
	if err := removeSharedPublicationBridgeIntent(root, ttcsnapshot.SnapshotID(intent.Snapshot)); err != nil {
		t.Fatal(err)
	}
	intents, err = loadSharedPublicationBridgeIntents(root)
	if err != nil || len(intents) != 0 {
		t.Fatalf("intents after removal=%+v, err=%v", intents, err)
	}
}

// A bridge its owner removes after the shared GC listed the bridges, but
// before the GC read it, is gone: the GC passes over it rather than failing.
func TestPublicationBridgeIntentsPassOverOneRemovedSinceListed(t *testing.T) {
	root := t.TempDir()
	intent := sharedPublicationBridgeIntent{
		Version: sharedPublicationBridgeIntentVersion, Snapshot: 23,
		Kind: sharedPublicationBridgeTransaction, Transaction: "fork-kept", CreatedAt: time.Now().UTC(),
	}
	if err := persistSharedPublicationBridgeIntent(root, intent); err != nil {
		t.Fatal(err)
	}
	// A name the directory lists that no longer opens, as one removed since.
	removed := sharedPublicationBridgeIntentPath(root, ttcsnapshot.SnapshotID(42))
	if err := os.Symlink(removed+".gone", removed); err != nil {
		t.Fatal(err)
	}
	intents, err := loadSharedPublicationBridgeIntents(root)
	if err != nil {
		t.Fatalf("loading bridges with one removed since listed: %v", err)
	}
	if len(intents) != 1 || intents[0].Snapshot != intent.Snapshot {
		t.Fatalf("loaded intents=%+v, want only snapshot %d's", intents, intent.Snapshot)
	}
}

func TestPublicationBridgeIntentAdoptsTerminalTransaction(t *testing.T) {
	root := t.TempDir()
	old := sharedPublicationBridgeIntent{
		Version: sharedPublicationBridgeIntentVersion, Snapshot: 29,
		Kind: sharedPublicationBridgeTransaction, Transaction: "fork-finished", CreatedAt: time.Now().UTC(),
	}
	if err := persistSharedPublicationBridgeIntent(root, old); err != nil {
		t.Fatal(err)
	}
	replacement := sharedPublicationBridgeIntent{
		Version: sharedPublicationBridgeIntentVersion, Snapshot: old.Snapshot,
		Kind: sharedPublicationBridgeOrigin, CreatedAt: old.CreatedAt.Add(time.Second),
	}
	state := cluster.NewAuthorityState()
	state.VolatileOrigins[old.Snapshot] = cluster.SnapshotOriginProvider{NodeID: "node-a"}
	state.Transactions[old.Transaction] = cluster.Transaction{State: cluster.TransactionPublished}
	if err := persistSharedPublicationBridgeIntentWithAuthority(root, replacement, state); err == nil {
		t.Fatal("live transaction bridge was adopted")
	}
	finished := state.Transactions[old.Transaction]
	finished.State = cluster.TransactionIndependent
	state.Transactions[old.Transaction] = finished
	if err := persistSharedPublicationBridgeIntentWithAuthority(root, replacement, state); err != nil {
		t.Fatalf("adopting terminal transaction bridge: %v", err)
	}
	intents, err := loadSharedPublicationBridgeIntents(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(intents) != 1 || intents[0].Kind != sharedPublicationBridgeOrigin || intents[0].Snapshot != old.Snapshot {
		t.Fatalf("adopted intents=%+v, want origin bridge for snapshot %d", intents, old.Snapshot)
	}
}

func TestSharedSnapshotReaderScopesRestartedRelayToManifestOrigins(t *testing.T) {
	root := ttcsnapshot.ObjectID{Snapshot: 7, Kind: ttcsnapshot.ObjectKindMetadata, Ordinal: 1}
	reader := &sharedSnapshotObjectReader{
		allowed:        map[ttcsnapshot.ObjectID]struct{}{root: {}},
		allowedOrigins: map[ttcsnapshot.SnapshotID]struct{}{3: {}},
	}
	if !reader.authorize(root) {
		t.Fatal("root was not authorized")
	}
	// A restarted resolver may request a deep immutable source object directly,
	// without first walking from the exported root in this relay session.
	deepSource := ttcsnapshot.ObjectID{Snapshot: 3, Kind: ttcsnapshot.ObjectKindFile, Ordinal: 4096}
	if !reader.authorize(deepSource) {
		t.Fatal("object from a manifest origin was not authorized")
	}
	outside := ttcsnapshot.ObjectID{Snapshot: 4, Kind: ttcsnapshot.ObjectKindFile, Ordinal: 4096}
	if reader.authorize(outside) {
		t.Fatal("object outside the manifest origin scope was authorized")
	}
}

func TestConfigMemFDSupportsWideBatchPayload(t *testing.T) {
	payload := bytes.Repeat([]byte("wide-sibling-batch\n"), 1<<16)
	file, err := newConfigMemFD("ttc-config-test", payload)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	got, err := io.ReadAll(file)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("read %d bytes, want %d", len(got), len(payload))
	}
}

func TestRunBoundedBatchCapsConcurrentWork(t *testing.T) {
	const (
		items = 97
		limit = 7
	)
	var active atomic.Int32
	var maximum atomic.Int32
	var completed atomic.Int32
	runBoundedBatch(items, limit, func(int) {
		current := active.Add(1)
		for old := maximum.Load(); current > old && !maximum.CompareAndSwap(old, current); old = maximum.Load() {
		}
		time.Sleep(time.Millisecond)
		active.Add(-1)
		completed.Add(1)
	})
	if got := completed.Load(); got != items {
		t.Fatalf("completed %d items, want %d", got, items)
	}
	if got := maximum.Load(); got <= 1 || got > limit {
		t.Fatalf("maximum concurrency=%d, want 2..%d", got, limit)
	}
}

func TestDistributedHandoffSchedulerCapsConcurrentWork(t *testing.T) {
	runtime := &distributedSourceRuntime{}
	const items = 31
	var active atomic.Int32
	var maximum atomic.Int32
	completed := make(chan struct{}, items)
	release := make(chan struct{})
	for range items {
		runtime.scheduleHandoff(func() {
			current := active.Add(1)
			for old := maximum.Load(); current > old && !maximum.CompareAndSwap(old, current); old = maximum.Load() {
			}
			<-release
			active.Add(-1)
			completed <- struct{}{}
		})
	}
	deadline := time.Now().Add(time.Second)
	for active.Load() != distributedHandoffConcurrency && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if got := active.Load(); got != distributedHandoffConcurrency {
		t.Fatalf("active handoffs=%d, want %d", got, distributedHandoffConcurrency)
	}
	close(release)
	for range items {
		select {
		case <-completed:
		case <-time.After(time.Second):
			t.Fatal("scheduled handoffs did not drain")
		}
	}
	if got := maximum.Load(); got != distributedHandoffConcurrency {
		t.Fatalf("maximum handoff concurrency=%d, want %d", got, distributedHandoffConcurrency)
	}
}

// A handoff scheduled for later is pending meanwhile, so that retirement waits
// for it, but leaves every worker to the handoffs scheduled now.
func TestDelayedHandoffHoldsNoWorker(t *testing.T) {
	runtime := &distributedSourceRuntime{}
	delayed := make(chan struct{})
	runtime.scheduleHandoffAfter(200*time.Millisecond, func() { close(delayed) })
	if pending := runtime.handoffCount.Load(); pending != 1 {
		t.Fatalf("%d handoffs pending, want the delayed one", pending)
	}
	started := make(chan struct{}, distributedHandoffConcurrency)
	release := make(chan struct{})
	for i := 0; i < distributedHandoffConcurrency; i++ {
		runtime.scheduleHandoff(func() {
			started <- struct{}{}
			<-release
		})
	}
	for i := 0; i < distributedHandoffConcurrency; i++ {
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatalf("%d of %d handoffs scheduled now started while a delayed one waited", i, distributedHandoffConcurrency)
		}
	}
	close(release)
	select {
	case <-delayed:
	case <-time.After(5 * time.Second):
		t.Fatal("the delayed handoff never ran")
	}
	deadline := time.Now().Add(5 * time.Second)
	for runtime.handoffCount.Load() != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("%d handoffs still pending after all ran", runtime.handoffCount.Load())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestDistributedSourceMonitorPollingIsBounded(t *testing.T) {
	runtime := &distributedSourceRuntime{}
	finish := make(chan struct{})
	for range 256 {
		runtime.scheduleSourceMonitor(func() { <-finish })
	}
	if got := runtime.sourceMonitorInterval(); got != 16*time.Second {
		t.Fatalf("256-monitor interval=%s, want 16s", got)
	}
	first, ok := runtime.trySourcePoll()
	if !ok {
		t.Fatal("first source poll was rejected")
	}
	second, ok := runtime.trySourcePoll()
	if !ok {
		t.Fatal("second source poll was rejected")
	}
	if release, ok := runtime.trySourcePoll(); ok {
		release()
		t.Fatal("source poll concurrency exceeded its bound")
	}
	first()
	if release, ok := runtime.trySourcePoll(); !ok {
		t.Fatal("source poll slot was not released")
	} else {
		release()
	}
	second()
	close(finish)
	deadline := time.Now().Add(5 * time.Second)
	for runtime.monitorCount.Load() != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("monitor count=%d, want 0", runtime.monitorCount.Load())
		}
		time.Sleep(time.Millisecond)
	}
}

func TestDistributedSourceCleanupIsSerializedPerFamily(t *testing.T) {
	runtime := &distributedSourceRuntime{}
	unlock := runtime.lockSourceFamily("family-a")
	entered := make(chan struct{})
	released := make(chan struct{})
	go func() {
		defer close(released)
		defer runtime.lockSourceFamily("family-a")()
		close(entered)
	}()
	select {
	case <-entered:
		t.Fatal("same-family cleanup entered concurrently")
	case <-time.After(20 * time.Millisecond):
	}
	// Another family must not be serialized behind family-a.
	other := runtime.lockSourceFamily("family-b")
	other()
	unlock()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("same-family cleanup did not resume")
	}
	<-released
}

func TestDistributedSourceReclamationIsSerializedAcrossFamilies(t *testing.T) {
	runtime := &distributedSourceRuntime{}
	unlock := runtime.lockReclamation()
	entered := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer runtime.lockReclamation()()
		close(entered)
	}()
	select {
	case <-entered:
		t.Fatal("repository-wide reclamation entered concurrently")
	case <-time.After(20 * time.Millisecond):
	}
	unlock()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("repository-wide reclamation did not resume")
	}
	<-done
}

// Captures share the snapshot handoff gate, and a final switch of an
// origin's references holds it alone: it waits for the captures under way,
// and new captures wait for it.
func TestSnapshotCapturesShareTheHandoffGate(t *testing.T) {
	runtime := &distributedSourceRuntime{}
	first := runtime.beginCapture()
	second, ok := runtime.tryBeginCapture()
	if !ok {
		t.Fatal("a capture waited for another")
	}
	switched := make(chan func())
	go func() { switched <- runtime.beginFinalSnapshotSwitch() }()
	select {
	case <-switched:
		t.Fatal("a final switch passed captures under way")
	case <-time.After(20 * time.Millisecond):
	}
	if finish, ok := runtime.tryBeginCapture(); ok {
		finish()
		t.Fatal("a capture passed a waiting final switch")
	}
	later := make(chan func())
	go func() { later <- runtime.beginCapture() }()
	first()
	second()
	var finishSwitch func()
	select {
	case finishSwitch = <-switched:
	case <-time.After(time.Second):
		t.Fatal("the final switch did not start once the captures ended")
	}
	select {
	case <-later:
		t.Fatal("a capture started during the final switch")
	case <-time.After(20 * time.Millisecond):
	}
	finishSwitch()
	select {
	case finish := <-later:
		finish()
	case <-time.After(time.Second):
		t.Fatal("the waiting capture did not start after the switch")
	}
	abandoned := runtime.beginCapture()
	if _, ok := runtime.beginFinalSnapshotSwitchUnless(func() bool { return true }); ok {
		t.Fatal("an abandoned switch took the gate from a capture")
	}
	abandoned()
}

// A publication attempt that a cancellation waits for stops waiting for an
// origin's lock, and for the snapshot handoff gate, once its context ends:
// their holders may wait for what the cancellation's caller holds.
func TestOriginPublicationGivesWayToItsCancellation(t *testing.T) {
	runtime := &distributedSourceRuntime{}
	// waits ends begin's context once begin has waited a while.
	waits := func(what string, begin func(context.Context) (func(), error)) {
		t.Helper()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		result := make(chan error, 1)
		go func() {
			finish, err := begin(ctx)
			if err == nil {
				finish()
			}
			result <- err
		}()
		select {
		case err := <-result:
			t.Fatalf("%s did not wait: %v", what, err)
		case <-time.After(50 * time.Millisecond):
		}
		cancel()
		select {
		case err := <-result:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("%s ended with %v, want %v", what, err, context.Canceled)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s went on waiting once its context ended", what)
		}
	}
	unlock := runtime.lockSnapshotOrigin(7)
	waits("the origin's lock", func(ctx context.Context) (func(), error) {
		return runtime.lockSnapshotOriginContext(ctx, 7)
	})
	unlock()
	finishCapture := runtime.beginCapture()
	waits("the final switch", runtime.beginFinalSnapshotSwitchContext)
	// Not canceled, the switch takes the gate once the capture ends.
	switched := make(chan error, 1)
	ctx, end := context.WithCancel(context.Background())
	defer end()
	go func() {
		finish, err := runtime.beginFinalSnapshotSwitchContext(ctx)
		if err == nil {
			finish()
		}
		switched <- err
	}()
	finishCapture()
	select {
	case err := <-switched:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the final switch did not take the gate once the capture ended")
	}
}

func TestDistributedColdCollectionCoalescesRequests(t *testing.T) {
	runtime := &distributedSourceRuntime{}
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	var calls atomic.Int32
	collect := func() {
		calls.Add(1)
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
	}
	runtime.scheduleColdCollection(collect)
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("cold collection did not start")
	}
	for range 100 {
		runtime.scheduleColdCollection(collect)
	}
	close(release)
	deadline := time.Now().Add(time.Second)
	for (runtime.collectActive.Load() || runtime.collectNeeded.Load()) && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if runtime.collectActive.Load() || runtime.collectNeeded.Load() {
		t.Fatal("coalesced cold collection did not quiesce")
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("cold collection ran %d times, want one active plus one coalesced pass", got)
	}
}

func TestPublishRemoteTargetRetriesPausedAuthorityGap(t *testing.T) {
	const transactionID = "fork-publish-retry"
	var publishes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		tx := cluster.Transaction{State: cluster.TransactionTargetPaused, Revision: 7}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/forks/"+transactionID:
			_ = json.NewEncoder(w).Encode(tx)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/forks/"+transactionID+"/publish":
			if publishes.Add(1) == 1 {
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "remote fork target node has no valid execution authority"})
				return
			}
			tx.State = cluster.TransactionPublished
			tx.Revision++
			_ = json.NewEncoder(w).Encode(tx)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	peer, err := cluster.NewPlainClient(server.URL, "source", "test-cluster-token", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	tx, err := publishRemoteTarget(ctx, peer, transactionID, 7, false)
	if err != nil {
		t.Fatal(err)
	}
	if tx.State != cluster.TransactionPublished || publishes.Load() != 2 {
		t.Fatalf("publish result=(%s, attempts=%d), want (published, 2)", tx.State, publishes.Load())
	}
}

func TestActivateRemoteMigrationRetriesAdvancedIndependentRevision(t *testing.T) {
	const transactionID = "fork-activate-retry"
	var activates atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		tx := cluster.Transaction{
			Identity: cluster.ForkIdentity{TransactionID: transactionID, Migration: true},
			State:    cluster.TransactionIndependent, Revision: 8, OwnershipCommitted: true,
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/forks/"+transactionID:
			_ = json.NewEncoder(w).Encode(tx)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/forks/"+transactionID+"/activate":
			if activates.Add(1) == 1 {
				w.WriteHeader(http.StatusConflict)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "stale transaction revision"})
				return
			}
			tx.Activated = true
			tx.Revision++
			_ = json.NewEncoder(w).Encode(tx)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	peer, err := cluster.NewPlainClient(server.URL, "source", "test-cluster-token", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	tx, err := activateRemoteMigration(ctx, peer, transactionID, 7)
	if err != nil {
		t.Fatal(err)
	}
	if !tx.Activated || tx.Revision != 9 || activates.Load() != 2 {
		t.Fatalf("activation result=(activated=%t, revision=%d, attempts=%d), want (true, 9, 2)", tx.Activated, tx.Revision, activates.Load())
	}
}

// cancelTarget is a remote fork's target that refuses the first refusals of
// its fork's cancels, as a target that fenced and restarts does, and takes the
// cancel after them.
type cancelTarget struct {
	refusals int32
	cancels  atomic.Int32
	mu       sync.Mutex
	taken    []uint64
}

func (c *cancelTarget) serve(transactionID string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		tx := cluster.Transaction{State: cluster.TransactionTargetRestoring, Revision: 9}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/forks/"+transactionID:
			if c.cancels.Load() < c.refusals {
				w.WriteHeader(http.StatusServiceUnavailable)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "ttcd: waiting for the cluster"})
				return
			}
			_ = json.NewEncoder(w).Encode(tx)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/forks/"+transactionID+"/cancel":
			var request cluster.CancelRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if c.cancels.Add(1) <= c.refusals {
				w.WriteHeader(http.StatusServiceUnavailable)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "ttcd: waiting for the cluster"})
				return
			}
			c.mu.Lock()
			c.taken = append(c.taken, request.Revision)
			c.mu.Unlock()
			tx.State = cluster.TransactionCanceled
			tx.Revision++
			_ = json.NewEncoder(w).Encode(tx)
		default:
			http.NotFound(w, r)
		}
	}))
}

func (c *cancelTarget) takenRevisions() []uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.taken)
}

// A remote fork that failed while its target could not answer was left
// reserved there: the target kept its image, and a removal of the family
// waited 30 s for the fork to settle.
func TestFailedRemoteForkCancelIsAskedAgainUntilTaken(t *testing.T) {
	defer func(retry time.Duration) { remoteForkCancelRetry = retry }(remoteForkCancelRetry)
	remoteForkCancelRetry = time.Millisecond
	const transactionID = "fork-cancel-retry"
	for _, tc := range []struct {
		name     string
		refusals int32
		endedAt  int32
		cancels  int32
		taken    []uint64
		checked  bool
	}{
		{name: "taken at once", refusals: 0, cancels: 1, taken: []uint64{9}},
		{name: "taken once the target answers", refusals: 3, cancels: 4, taken: []uint64{9}, checked: true},
		{name: "ended meanwhile", refusals: 1 << 20, endedAt: 3, cancels: 3, checked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := &cancelTarget{refusals: tc.refusals}
			server := target.serve(transactionID)
			defer server.Close()
			peer, err := cluster.NewPlainClient(server.URL, "source", "test-cluster-token", time.Second)
			if err != nil {
				t.Fatal(err)
			}
			var checks atomic.Int32
			done := make(chan struct{})
			cancelFailedRemoteFork(peer, transactionID, 4, func(id string) bool {
				if id != transactionID {
					t.Errorf("ended asked about %q, want %q", id, transactionID)
				}
				if checks.Add(1) == tc.endedAt {
					close(done)
					return true
				}
				return false
			})
			deadline := time.Now().Add(10 * time.Second)
			for len(target.takenRevisions()) < len(tc.taken) && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			if tc.endedAt != 0 {
				select {
				case <-done:
				case <-time.After(time.Until(deadline)):
					t.Fatalf("ended was asked %d times, want %d", checks.Load(), tc.endedAt)
				}
			}
			// The retries have stopped: none comes after the cancel is taken
			// or the fork has ended.
			time.Sleep(100 * time.Millisecond)
			if got := target.cancels.Load(); got != tc.cancels {
				t.Errorf("target was asked to cancel %d times, want %d", got, tc.cancels)
			}
			if got := target.takenRevisions(); !slices.Equal(got, tc.taken) {
				t.Errorf("target took cancels at revisions %v, want %v", got, tc.taken)
			}
			if got := checks.Load() != 0; got != tc.checked {
				t.Errorf("ended checked=%t, want %t", got, tc.checked)
			}
		})
	}
}

// A failed fork's cancel is asked again until the fork is canceled or gone;
// a target still reclaims what it made for a fork that failed when asked.
func TestRemoteForkEndedOnceCanceledOrGone(t *testing.T) {
	if (&runtimeBackend{}).remoteForkEnded("fork-unknown") {
		t.Fatal("a node without a cluster reports a fork ended")
	}
	transactions, err := cluster.OpenStore(filepath.Join(t.TempDir(), "transactions"))
	if err != nil {
		t.Fatal(err)
	}
	backend := &runtimeBackend{distributedSource: &distributedSourceRuntime{transactions: transactions}}
	now := time.Now()
	digest := "sha256:" + strings.Repeat("1", 64)
	id := func(n int) string { return fmt.Sprintf("fork-0123456789abcdef0123456789abcd%02d", n) }
	for n, state := range []cluster.TransactionState{cluster.TransactionTargetReserved, cluster.TransactionCanceled, cluster.TransactionFailed} {
		if err := transactions.Create(&cluster.Transaction{
			Identity: cluster.ForkIdentity{
				TransactionID: id(n), SourceNodeID: "node-a", TargetNodeID: "node-b",
				SourceContainer: "family", SourceBranch: "main", TargetContainer: "family",
				TargetBranch: id(n), TargetVisibleBranch: "fork",
				ImageDigest: digest, RootfsDigest: digest, RepositoryID: "repository",
			},
			State: cluster.TransactionPreparing, Revision: 1, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
		failure := ""
		if state == cluster.TransactionFailed {
			failure = "target node expired"
		}
		if _, err := transactions.Advance(id(n), 1, state, failure, now); err != nil {
			t.Fatal(err)
		}
	}
	for n, want := range []bool{false, true, false, true} {
		if got := backend.remoteForkEnded(id(n)); got != want {
			t.Errorf("fork %d ended=%t, want %t", n, got, want)
		}
	}
}

// A remote fork from a node whose daemon ended before the fork published is
// canceled as the node's next daemon starts, in the source's runtime and at
// the fork's target. A fork from the node that ended, failed or canceled, is
// released in the source's runtime: its target fails one that lost what it
// read from the source's page relay while no daemon of the node ran, and the
// capture for it, which only the daemon released, kept the source's runtime.
// Forks from other nodes, and migrations, which their recovery settles, are
// left alone.
func TestInterruptedRemoteForksAreCanceledAtStart(t *testing.T) {
	transactions, err := cluster.OpenStore(filepath.Join(t.TempDir(), "transactions"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	digest := "sha256:" + strings.Repeat("1", 64)
	id := func(n int) string { return fmt.Sprintf("fork-0123456789abcdef0123456789abcd%02d", n) }
	steps := []cluster.TransactionState{cluster.TransactionTargetReserved, cluster.TransactionSourceCaptured,
		cluster.TransactionTargetRestoring, cluster.TransactionTargetPaused}
	fork := func(n int, source string, state cluster.TransactionState, migration bool, physical string) {
		identity := cluster.ForkIdentity{
			TransactionID: id(n), SourceNodeID: source, TargetNodeID: "node-b",
			SourceContainer: "family", SourceBranch: "main", TargetContainer: "family",
			TargetBranch: id(n), TargetVisibleBranch: "fork", Migration: migration,
			ImageDigest: digest, RootfsDigest: digest, RepositoryID: "repository",
		}
		if migration {
			identity.TargetVisibleBranch = "main"
		}
		tx := &cluster.Transaction{Identity: identity, State: cluster.TransactionPreparing, Revision: 1, CreatedAt: now, UpdatedAt: now}
		if physical != "" {
			tx.SourcePhysicalContainer, tx.SourcePhysicalBranch = physical, "main"
		}
		if err := transactions.Create(tx); err != nil {
			t.Fatal(err)
		}
		path := []cluster.TransactionState{state}
		if i := slices.Index(steps, state); i >= 0 {
			path = steps[:i+1]
		} else if state == cluster.TransactionPreparing {
			path = nil
		}
		for i, next := range path {
			failure := ""
			if next == cluster.TransactionFailed {
				failure = "the fork failed"
			}
			if _, err := transactions.Advance(id(n), uint64(i+1), next, failure, now); err != nil {
				t.Fatal(err)
			}
		}
	}
	fork(1, "node-a", cluster.TransactionTargetReserved, false, "runtime-1")
	fork(2, "node-a", cluster.TransactionTargetPaused, false, "")
	fork(3, "node-a", cluster.TransactionPreparing, false, "")
	fork(4, "node-c", cluster.TransactionTargetReserved, false, "")
	fork(5, "node-a", cluster.TransactionTargetReserved, true, "")
	fork(6, "node-a", cluster.TransactionCanceled, false, "")
	fork(7, "node-a", cluster.TransactionFailed, false, "runtime-7")
	fork(8, "node-a", cluster.TransactionFailed, true, "")
	fork(9, "node-c", cluster.TransactionFailed, false, "")

	var mu sync.Mutex
	canceled := make(map[string]uint64)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		transactionID, action, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/v1/forks/"), "/")
		tx := cluster.Transaction{State: cluster.TransactionTargetRestoring, Revision: 9}
		switch {
		case r.Method == http.MethodGet && action == "":
			_ = json.NewEncoder(w).Encode(tx)
		case r.Method == http.MethodPost && action == "cancel":
			var request cluster.CancelRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			canceled[transactionID] = request.Revision
			mu.Unlock()
			tx.State, tx.Revision = cluster.TransactionCanceled, 10
			_ = json.NewEncoder(w).Encode(tx)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	commands := filepath.Join(t.TempDir(), "commands")
	runsc := filepath.Join(t.TempDir(), "runsc")
	if err := os.WriteFile(runsc, []byte("#!/bin/sh\nshift 2\necho \"$*\" >> "+commands+"\n"), 0755); err != nil {
		t.Fatal(err)
	}
	source := &distributedSourceRuntime{
		capabilities: cluster.Capabilities{NodeID: "node-a"},
		peers:        map[string]*cluster.Client{"node-b": {BaseURL: server.URL, HTTP: server.Client()}},
		transactions: transactions,
	}
	backend := &runtimeBackend{
		dataRoot: t.TempDir(), root: t.TempDir(), runsc: runsc, stdin: strings.NewReader(""), stdout: io.Discard, stderr: io.Discard,
		distributedSource: source,
	}
	runtime := &daemonClusterRuntime{
		controlPlane: &cluster.ControlPlane{Store: transactions, Capabilities: cluster.Capabilities{NodeID: "node-a"}},
		source:       source,
	}
	resumeDistributedForkMonitors(&daemonTargetRuntime{nodeID: "node-a", backend: backend}, backend, runtime)

	wantCanceled := map[string]uint64{id(1): 9, id(2): 9, id(3): 9}
	wantCommands := []string{
		"timetravel family distributed-cancel " + id(2),
		"timetravel family distributed-cancel " + id(3),
		"timetravel family distributed-cancel " + id(6),
		"timetravel runtime-1 distributed-cancel " + id(1),
		"timetravel runtime-7 distributed-cancel " + id(7),
	}
	read := func() (map[string]uint64, []string) {
		mu.Lock()
		gotCanceled := maps.Clone(canceled)
		mu.Unlock()
		var gotCommands []string
		if data, _ := os.ReadFile(commands); len(data) != 0 {
			gotCommands = strings.Split(strings.TrimSpace(string(data)), "\n")
		}
		slices.Sort(gotCommands)
		return gotCanceled, gotCommands
	}
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		gotCanceled, gotCommands := read()
		if len(gotCanceled) >= len(wantCanceled) && len(gotCommands) >= len(wantCommands) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("after 10 s: target cancels %v, runtime commands %q", gotCanceled, gotCommands)
		}
	}
	// Nothing else follows.
	time.Sleep(200 * time.Millisecond)
	gotCanceled, gotCommands := read()
	if !maps.Equal(gotCanceled, wantCanceled) {
		t.Errorf("target cancels %v, want %v", gotCanceled, wantCanceled)
	}
	if !slices.Equal(gotCommands, wantCommands) {
		t.Errorf("runtime commands %q, want %q", gotCommands, wantCommands)
	}
}

func TestCancelRemoteForkTargetRetriesAdvancedRevision(t *testing.T) {
	const transactionID = "fork-cancel-retry"
	var cancels atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		tx := cluster.Transaction{
			Identity: cluster.ForkIdentity{TransactionID: transactionID},
			State:    cluster.TransactionPublished, Revision: 8,
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/forks/"+transactionID:
			_ = json.NewEncoder(w).Encode(tx)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/forks/"+transactionID+"/cancel":
			var request cluster.CancelRequest
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Error(err)
			}
			attempt := cancels.Add(1)
			if attempt == 1 {
				if request.Revision != 7 {
					t.Errorf("first cancellation revision=%d, want 7", request.Revision)
				}
				w.WriteHeader(http.StatusConflict)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "stale transaction revision"})
				return
			}
			if request.Revision != 8 {
				t.Errorf("retried cancellation revision=%d, want 8", request.Revision)
			}
			tx.State = cluster.TransactionCanceled
			tx.Revision = 9
			_ = json.NewEncoder(w).Encode(tx)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	peer, err := cluster.NewPlainClient(server.URL, "source", "test-cluster-token", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	tx, err := cancelRemoteForkTarget(ctx, peer, transactionID, 7)
	if err != nil {
		t.Fatal(err)
	}
	if tx.State != cluster.TransactionCanceled || tx.Revision != 9 || cancels.Load() != 2 {
		t.Fatalf("cancellation result=(%s, revision=%d, attempts=%d), want (canceled, 9, 2)", tx.State, tx.Revision, cancels.Load())
	}
}

func TestReserveRemoteTargetWaitsForNewEpochLease(t *testing.T) {
	var attempts atomic.Int32
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	tx, err := reserveRemoteTarget(ctx, "node-b", func(node string) (*cluster.NodeRecord, error) {
		if node != "node-b" {
			t.Fatalf("lookup node=%q, want node-b", node)
		}
		return &cluster.NodeRecord{NodeID: node, State: cluster.NodeReady}, nil
	}, func(context.Context) (*cluster.Transaction, error) {
		if attempts.Add(1) < 3 {
			return nil, errors.New("cluster peer: transaction target is not accepting placement")
		}
		return &cluster.Transaction{State: cluster.TransactionTargetReserved}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if tx.State != cluster.TransactionTargetReserved || attempts.Load() != 3 {
		t.Fatalf("reservation=(%s, attempts=%d), want (target-reserved, 3)", tx.State, attempts.Load())
	}
}

func TestReserveRemoteTargetDoesNotRetryDrainingNode(t *testing.T) {
	var attempts atomic.Int32
	want := errors.New("cluster peer: transaction target is not accepting placement")
	_, err := reserveRemoteTarget(context.Background(), "node-b", func(string) (*cluster.NodeRecord, error) {
		return &cluster.NodeRecord{NodeID: "node-b", State: cluster.NodeDraining}, nil
	}, func(context.Context) (*cluster.Transaction, error) {
		attempts.Add(1)
		return nil, want
	})
	if !errors.Is(err, want) || attempts.Load() != 1 {
		t.Fatalf("reservation error=%v attempts=%d, want original error after one attempt", err, attempts.Load())
	}
}

// An export of a branch that came to its node by a remote fork or a migration
// waits, until its deadline, for that import's handoff of the branch's memory
// to the shared store, whose image it then shares: while the import is
// published, and while it drains by the handoff until the branch's record
// names the image. It does not wait for an import that drains eagerly or has
// ended, for a branch no import made, or once its own transaction has ended.
func TestExportWaitsForItsImportHandoff(t *testing.T) {
	transactions, err := cluster.OpenStore(filepath.Join(t.TempDir(), "transactions"))
	if err != nil {
		t.Fatal(err)
	}
	digest := "sha256:" + strings.Repeat("1", 64)
	now := time.Now()
	id := func(n int) string { return fmt.Sprintf("fork-0123456789abcdef0123456789abcd%02d", n) }
	// Imports 1-3 brought branches b1-b3 of "physical" to node-b; exports
	// 11-14 take b1-b4 on to node-c, and export 15 b1 too.
	create := func(tx, source, target, sourceContainer, sourceBranch, targetContainer, targetBranch string) {
		t.Helper()
		if err := transactions.Create(&cluster.Transaction{
			Identity: cluster.ForkIdentity{
				TransactionID: tx, SourceNodeID: source, TargetNodeID: target,
				SourceContainer: sourceContainer, SourceBranch: sourceBranch, TargetContainer: targetContainer,
				TargetBranch: targetBranch, TargetVisibleBranch: "v" + targetBranch,
				ImageDigest: digest, RootfsDigest: digest, RepositoryID: "repository",
			},
			State: cluster.TransactionPreparing, Revision: 1, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
	}
	publish := func(tx string) *cluster.Transaction {
		t.Helper()
		record, err := transactions.Advance(tx, 1, cluster.TransactionTargetReserved, "", now)
		if err != nil {
			t.Fatal(err)
		}
		if record, err = transactions.BindSession(tx, record.Revision, "sha256:"+strings.Repeat("a", 64), now); err != nil {
			t.Fatal(err)
		}
		for _, next := range []cluster.TransactionState{cluster.TransactionTargetRestoring, cluster.TransactionTargetPaused} {
			if record, err = transactions.Advance(tx, record.Revision, next, "", now); err != nil {
				t.Fatal(err)
			}
		}
		if record, err = transactions.Publish(tx, record.Revision, false, true, now); err != nil {
			t.Fatal(err)
		}
		return record
	}
	for n := 1; n <= 3; n++ {
		create(id(n), "node-a", "node-b", "web", "main", "physical", fmt.Sprintf("b%d", n))
	}
	for n := 11; n <= 15; n++ {
		branch := fmt.Sprintf("b%d", n-10)
		if n == 15 {
			branch = "b1"
		}
		create(id(n), "node-b", "node-c", "physical", branch, "other", id(n))
	}
	imported := publish(id(1))
	// Import 2 drains eagerly, by no handoff; import 3 was canceled.
	eager := publish(id(2))
	if _, err := transactions.Advance(id(2), eager.Revision, cluster.TransactionDraining, "", now); err != nil {
		t.Fatal(err)
	}
	if _, err := transactions.Advance(id(3), 1, cluster.TransactionCanceled, "", now); err != nil {
		t.Fatal(err)
	}
	// Export 15 was canceled.
	if _, err := transactions.Advance(id(15), 1, cluster.TransactionCanceled, "", now); err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	containerDir := filepath.Join(root, "containers", "physical")
	info := ttcbundle.ContainerInfo{
		ID: "physical", Name: "physical", NodeID: "node-b", BundleDir: filepath.Join(containerDir, "bundle"),
		Branches: []ttcbundle.BranchInfo{
			{ID: "b1", NodeID: "node-b", State: "running", CreatedAt: time.Unix(1, 0).UTC(), DistributedForkTransactionID: id(1)},
			{ID: "b2", NodeID: "node-b", State: "running", CreatedAt: time.Unix(2, 0).UTC(), DistributedForkTransactionID: id(2)},
			{ID: "b3", NodeID: "node-b", State: "running", CreatedAt: time.Unix(3, 0).UTC(), DistributedForkTransactionID: id(3)},
			{ID: "b4", NodeID: "node-b", State: "running", CreatedAt: time.Unix(4, 0).UTC()},
		},
	}
	if err := os.MkdirAll(info.BundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(info.BundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	write := func() {
		t.Helper()
		if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), info); err != nil {
			t.Fatal(err)
		}
	}
	write()
	backend := &runtimeBackend{dataRoot: root, nodeID: "node-b", distributedSource: &distributedSourceRuntime{transactions: transactions}}

	retried := make(chan string, 16)
	later := time.Now().Add(time.Minute)
	waits := func(export string, deadline time.Time) bool {
		return backend.deferExportForImportHandoff("physical", export, deadline, func() { retried <- export })
	}
	check := func(what, export string, want bool) {
		t.Helper()
		if got := waits(export, later); got != want {
			t.Fatalf("%s: the export waits=%t, want %t", what, got, want)
		}
	}
	check("an import awaiting its handoff", id(11), true)
	select {
	case export := <-retried:
		if export != id(11) {
			t.Fatalf("export %s looked again, want %s", export, id(11))
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the waiting export did not look again")
	}
	if waits(id(11), time.Now()) {
		t.Fatal("the export waits past its deadline")
	}
	check("an export that was canceled", id(15), false)
	check("an import that drains eagerly", id(12), false)
	check("an import that was canceled", id(13), false)
	check("a branch no import made", id(14), false)

	handoff := cluster.GraphHandoffDescriptor{
		GraphManifest: "cluster/memory-manifests/import.manifest", GraphSnapshot: 9,
		GraphRootObjects: "0000000000000009-03-0000000000000c62",
	}
	if imported, err = transactions.BindGraphHandoff(id(1), imported.Revision, handoff, now); err != nil {
		t.Fatal(err)
	}
	check("an import whose handoff is bound", id(11), true)
	if imported, err = transactions.Advance(id(1), imported.Revision, cluster.TransactionDraining, "", now); err != nil {
		t.Fatal(err)
	}
	check("an import draining by its handoff", id(11), true)
	info.Branches[0].SnapshotID = 9
	info.Branches[0].MemoryRootObjects = []string{handoff.GraphRootObjects}
	write()
	check("a branch whose record names the image", id(11), false)
	info.Branches[0].SnapshotID, info.Branches[0].MemoryRootObjects = 0, nil
	write()
	if _, err := transactions.Advance(id(1), imported.Revision, cluster.TransactionCanceled, "", now); err != nil {
		t.Fatal(err)
	}
	check("an import that ended", id(11), false)
	for len(retried) != 0 {
		<-retried
	}
}

// A canceled publication adopts the frozen handoff it began of a filesystem
// origin, which a roll-forward completes in the repository at its path. A
// family removed meanwhile took the repository, and the handoff with it, and
// the roll-forward retried every 30 s for good: "open .../rootfs-upper: no
// such file or directory". It ends once the path is gone, and asks for the
// node's origins to be reconciled; while the path is there, a repository it
// cannot open is retried.
func TestRepositoryOriginRollForwardEndsWithItsRepository(t *testing.T) {
	authority, nodes := testNodeAuthority(t, "node-a")
	node := nodes["node-a"]
	allocation, err := authority.AllocateSnapshotOrigins(node.NodeID, node.Incarnation, 1)
	if err != nil {
		t.Fatal(err)
	}
	origin := ttcsnapshot.SnapshotID(allocation.First)
	publisher := &branchPublisher{
		sharedRoot: t.TempDir(), nodeID: node.NodeID, incarnation: node.Incarnation,
		authority: authority, peers: &distributedSourceRuntime{},
	}
	// An empty directory is no repository: opening it fails while the path
	// is there.
	path := filepath.Join(t.TempDir(), "rootfs-upper")
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	running := func() bool {
		_, ok := publisher.peers.rollingForward.Load(origin)
		return ok
	}
	publisher.rollForwardRepositoryOrigin(path, ttcvolume.CopyModeFull, origin)
	// The first two attempts fail.
	time.Sleep(1500 * time.Millisecond)
	if !running() {
		t.Fatal("the roll-forward ended while its repository's path is there")
	}
	if publisher.peers.reconcileOrigins.Load() {
		t.Fatal("a roll-forward that goes on asked for the node's origins to be reconciled")
	}
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for running() {
		if time.Now().After(deadline) {
			t.Fatal("the roll-forward of a removed repository's origin did not end")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !publisher.peers.reconcileOrigins.Load() {
		t.Fatal("the roll-forward of a removed repository's origin did not ask for the node's origins to be reconciled")
	}
}
