// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/cpuid"
	"gvisor.dev/gvisor/pkg/cputopology"
	"gvisor.dev/gvisor/pkg/sentry/pgalloc"
	ttcpolicy "gvisor.dev/gvisor/pkg/ttcremote"
	"gvisor.dev/gvisor/pkg/ttcsnapshot"
	"gvisor.dev/gvisor/pkg/ttcvolume"
	"gvisor.dev/gvisor/runsc/specutils"
	ttcbundle "gvisor.dev/gvisor/runsc/ttc/bundle"
	"gvisor.dev/gvisor/runsc/ttc/cluster"
	"gvisor.dev/gvisor/runsc/ttc/protocol"
	ttcstorage "gvisor.dev/gvisor/runsc/ttc/storage"
	"gvisor.dev/gvisor/runsc/version"
)

// shortDaemonTestRoot returns a new daemon root short enough for the paths of
// the daemon's Unix sockets.
func shortDaemonTestRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "ttcr-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func shortDaemonTestSocket(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "ttc-daemon-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "ttcd.sock")
}

type transactionLoadCatalog struct {
	cluster.TransactionCatalog
	load func(string) (*cluster.Transaction, error)
}

type failFirstRoundTripper struct {
	remaining int
	next      http.RoundTripper
}

func (r *failFirstRoundTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	if r.remaining > 0 {
		r.remaining--
		return nil, errors.New("seed listener is not ready")
	}
	return r.next.RoundTrip(request)
}

func (c transactionLoadCatalog) Load(id string) (*cluster.Transaction, error) {
	return c.load(id)
}

type transactionListCatalog struct {
	cluster.TransactionCatalog
	records []cluster.Transaction
}

func TestMigrationSourceIncarnationFenced(t *testing.T) {
	now := time.Unix(1000, 0)
	tx := cluster.Transaction{
		Identity:          cluster.ForkIdentity{SourceNodeID: "source"},
		SourceIncarnation: "old",
	}
	tests := []struct {
		name  string
		state *cluster.AuthorityState
		want  bool
	}{
		{name: "missing state", state: nil},
		{name: "missing node", state: cluster.NewAuthorityState()},
		{name: "gracefully retired", state: func() *cluster.AuthorityState {
			state := cluster.NewAuthorityState()
			state.RetiredNodes["source"] = "old"
			return state
		}(), want: true},
		// The node restarted after a clean stop, as a new incarnation, and
		// then retired: its record names the new incarnation only.
		{name: "retired after its replacement", state: func() *cluster.AuthorityState {
			state := cluster.NewAuthorityState()
			state.RetiredNodes["source"] = "new"
			return state
		}(), want: true},
		{name: "replacement incarnation", state: func() *cluster.AuthorityState {
			state := cluster.NewAuthorityState()
			state.Nodes["source"] = cluster.NodeRecord{NodeID: "source", Incarnation: "new", State: cluster.NodeReady, LeaseExpiresAt: now.Add(time.Minute)}
			return state
		}(), want: true},
		{name: "exact incarnation live", state: func() *cluster.AuthorityState {
			state := cluster.NewAuthorityState()
			state.Nodes["source"] = cluster.NodeRecord{NodeID: "source", Incarnation: "old", State: cluster.NodeReady, LeaseExpiresAt: now.Add(time.Minute)}
			return state
		}()},
		{name: "exact incarnation expired", state: func() *cluster.AuthorityState {
			state := cluster.NewAuthorityState()
			state.Nodes["source"] = cluster.NodeRecord{NodeID: "source", Incarnation: "old", State: cluster.NodeReady, LeaseExpiresAt: now.Add(-time.Second)}
			return state
		}(), want: true},
		{name: "exact incarnation offline", state: func() *cluster.AuthorityState {
			state := cluster.NewAuthorityState()
			state.Nodes["source"] = cluster.NodeRecord{NodeID: "source", Incarnation: "old", State: cluster.NodeOffline, LeaseExpiresAt: now.Add(time.Minute)}
			return state
		}(), want: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := migrationSourceIncarnationFenced(test.state, tx, now); got != test.want {
				t.Fatalf("migrationSourceIncarnationFenced() = %t, want %t", got, test.want)
			}
		})
	}
}

func TestCanceledForkOwnsPlacement(t *testing.T) {
	tx := cluster.Transaction{Identity: cluster.ForkIdentity{
		SourceNodeID: "node-a", TargetNodeID: "node-b",
		SourceContainer: "family", SourceBranch: "main",
		TargetContainer: "family", TargetVisibleBranch: "child",
	}}
	placement := cluster.PlacementRecord{
		FamilyID: "family", BranchID: "child", OwnerNode: "node-b",
		PhysicalContainer: "fork-runtime", PhysicalBranch: "private-branch",
	}
	if !canceledForkOwnsPlacement(tx, placement, "node-b") {
		t.Fatal("ordinary fork did not own its authoritative target placement")
	}
	for name, mutate := range map[string]func(*cluster.Transaction, *cluster.PlacementRecord){
		"migration":       func(tx *cluster.Transaction, _ *cluster.PlacementRecord) { tx.Identity.Migration = true },
		"family":          func(_ *cluster.Transaction, p *cluster.PlacementRecord) { p.FamilyID = "other" },
		"branch":          func(_ *cluster.Transaction, p *cluster.PlacementRecord) { p.BranchID = "other" },
		"target node":     func(tx *cluster.Transaction, _ *cluster.PlacementRecord) { tx.Identity.TargetNodeID = "node-c" },
		"placement owner": func(_ *cluster.Transaction, p *cluster.PlacementRecord) { p.OwnerNode = "node-c" },
	} {
		t.Run(name, func(t *testing.T) {
			changedTx, changedPlacement := tx, placement
			mutate(&changedTx, &changedPlacement)
			if canceledForkOwnsPlacement(changedTx, changedPlacement, "node-b") {
				t.Fatal("mismatched transaction retained placement authority")
			}
		})
	}
	renamedTx, renamedPlacement := tx, placement
	renamedTx.Identity.TransactionID = "fork-rename"
	renamedPlacement.BranchID = "renamed-child"
	renamedPlacement.LastOperationID = "fork-rename"
	if !canceledForkOwnsPlacement(renamedTx, renamedPlacement, "node-b") {
		t.Fatal("operation-fenced renamed target placement lost cancellation ownership")
	}
}

func TestDependencyMonitorIntervalBoundsAggregatePolling(t *testing.T) {
	for _, test := range []struct {
		watchers int64
		want     time.Duration
	}{
		{watchers: 1, want: 250 * time.Millisecond},
		{watchers: 4, want: 250 * time.Millisecond},
		{watchers: 16, want: time.Second},
		{watchers: 80, want: 5 * time.Second},
		{watchers: 1000, want: 5 * time.Second},
	} {
		if got := dependencyMonitorInterval(test.watchers); got != test.want {
			t.Errorf("dependencyMonitorInterval(%d)=%s, want %s", test.watchers, got, test.want)
		}
	}
}

func TestReusablePhysicalTarget(t *testing.T) {
	records := []cluster.PlacementRecord{
		{FamilyID: "family", BranchID: "source", OwnerNode: "source-node", PhysicalContainer: "source-runtime", State: cluster.PlacementRunning},
		{FamilyID: "family", BranchID: "sibling", OwnerNode: "target-node", PhysicalContainer: "target-runtime", State: cluster.PlacementPaused},
		{FamilyID: "other", BranchID: "main", OwnerNode: "target-node", PhysicalContainer: "other-runtime", State: cluster.PlacementRunning},
	}
	got, found, err := reusablePhysicalTarget(records, "family", "target-node")
	if err != nil || !found || got != "target-runtime" {
		t.Fatalf("reusablePhysicalTarget=%q,%t,%v, want target-runtime,true,nil", got, found, err)
	}

	records = append(records, cluster.PlacementRecord{
		FamilyID: "family", BranchID: "split", OwnerNode: "target-node", PhysicalContainer: "second-runtime", State: cluster.PlacementRunning,
	})
	got, found, err = reusablePhysicalTarget(records, "family", "target-node")
	if err != nil || !found || got != "second-runtime" {
		t.Fatalf("reusablePhysicalTarget split tie=%q,%t,%v, want second-runtime,true,nil", got, found, err)
	}
	records = append(records,
		cluster.PlacementRecord{FamilyID: "family", BranchID: "split-2", OwnerNode: "target-node", PhysicalContainer: "second-runtime", State: cluster.PlacementPaused},
		cluster.PlacementRecord{FamilyID: "family", BranchID: "canonical", OwnerNode: "target-node", PhysicalContainer: "family", State: cluster.PlacementRunning},
	)
	got, found, err = reusablePhysicalTarget(records, "family", "target-node")
	if err != nil || !found || got != "family" {
		t.Fatalf("reusablePhysicalTarget canonical=%q,%t,%v, want family,true,nil", got, found, err)
	}
}

// An import into the family's runtime on the node names the container made
// for it, should the runtime be gone by then, by the transaction's ID, which
// the transaction finds it by; as it names the container of an import into
// no runtime.
func TestDistributedImportTargetNamesTheTransactionsOwn(t *testing.T) {
	records := []cluster.PlacementRecord{
		{FamilyID: "family", BranchID: "sibling", OwnerNode: "target-node", PhysicalContainer: "target-runtime", State: cluster.PlacementRunning},
	}
	for _, test := range []struct {
		node, name string
	}{
		{node: "target-node", name: "target-runtime"},
		{node: "other-node", name: "fork-1"},
	} {
		name, id, err := distributedImportTarget(records, "family", test.node, "fork-1")
		if err != nil || name != test.name || id != "fork-1" {
			t.Errorf("distributedImportTarget on %s=%q, %q, %v, want %q, fork-1", test.node, name, id, err, test.name)
		}
	}
}

func TestRemoteForkTargetUsesImmutableFamilyID(t *testing.T) {
	// A new branch is named as FAMILY@BRANCH by the client, so its transaction
	// may carry the user-facing family name even though placement authority is
	// keyed by the immutable ID from authenticated family metadata.
	source := ttcbundle.ContainerInfo{ID: "family-id", Name: "friendly-name"}
	physicalFamily := source.DistributedFamilyID
	if physicalFamily == "" {
		physicalFamily = source.ID
	}
	records := []cluster.PlacementRecord{{
		FamilyID: "family-id", BranchID: "first", OwnerNode: "target-node",
		PhysicalContainer: "target-runtime", State: cluster.PlacementRunning,
	}}
	got, found, err := reusablePhysicalTarget(records, physicalFamily, "target-node")
	if err != nil || !found || got != "target-runtime" {
		t.Fatalf("reusablePhysicalTarget=%q,%t,%v, want target-runtime,true,nil", got, found, err)
	}
}

func TestDependencyMonitorPollAdmissionIsNonBlocking(t *testing.T) {
	runtime := &daemonTargetRuntime{}
	releases := make([]func(), 0, dependencyMonitorConcurrency)
	for range dependencyMonitorConcurrency {
		release, ok := runtime.tryDependencyPoll()
		if !ok {
			t.Fatal("poll slot rejected below the concurrency limit")
		}
		releases = append(releases, release)
	}
	if _, ok := runtime.tryDependencyPoll(); ok {
		t.Fatal("poll slot admitted work above the concurrency limit")
	}
	releases[0]()
	if release, ok := runtime.tryDependencyPoll(); !ok {
		t.Fatal("released poll slot was not reusable")
	} else {
		release()
	}
	for _, release := range releases[1:] {
		release()
	}
}

func TestOpenDistributedSharedArtifactRetriesVisibilityErrors(t *testing.T) {
	path := filepath.Join(t.TempDir(), "artifact")
	contents := []byte("published")
	if err := os.WriteFile(path, contents, 0600); err != nil {
		t.Fatal(err)
	}
	wantBytes := uint64(len(contents))
	attempts := 0
	file, err := openDistributedSharedArtifactWith(context.Background(), path, &wantBytes, func(path string) (*os.File, error) {
		attempts++
		switch attempts {
		case 1:
			return nil, os.ErrNotExist
		case 2:
			return nil, unix.ESTALE
		default:
			return os.Open(path)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	file.Close()
	if attempts != 3 {
		t.Fatalf("open attempts=%d, want 3", attempts)
	}
}

func TestOpenDistributedSharedArtifactDoesNotHideProtocolErrors(t *testing.T) {
	permanent := errors.New("permission denied by protocol")
	attempts := 0
	_, err := openDistributedSharedArtifactWith(context.Background(), "unused", nil, func(string) (*os.File, error) {
		attempts++
		return nil, permanent
	})
	if !errors.Is(err, permanent) {
		t.Fatalf("open error=%v, want %v", err, permanent)
	}
	if attempts != 1 {
		t.Fatalf("open attempts=%d, want 1", attempts)
	}
}

func (c transactionListCatalog) List() ([]cluster.Transaction, error) {
	return append([]cluster.Transaction(nil), c.records...), nil
}

func TestDistributedSourceNoLongerNeeded(t *testing.T) {
	for _, test := range []struct {
		name string
		tx   *cluster.Transaction
		err  error
		want bool
	}{
		{name: "published", tx: &cluster.Transaction{State: cluster.TransactionPublished, SourceNeeded: true}},
		{name: "draining", tx: &cluster.Transaction{State: cluster.TransactionDraining, SourceNeeded: true}},
		{name: "source released", tx: &cluster.Transaction{State: cluster.TransactionPublished}, want: true},
		{name: "independent", tx: &cluster.Transaction{State: cluster.TransactionIndependent}, want: true},
		{name: "retired", err: os.ErrNotExist, want: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			catalog := transactionLoadCatalog{load: func(string) (*cluster.Transaction, error) { return test.tx, test.err }}
			got, err := distributedSourceNoLongerNeeded(catalog, "fork-race")
			if err != nil {
				t.Fatal(err)
			}
			if got != test.want {
				t.Fatalf("distributedSourceNoLongerNeeded=%t, want %t", got, test.want)
			}
		})
	}
}

func TestDistributedDrainRetryable(t *testing.T) {
	for _, test := range []struct {
		err  error
		want bool
	}{
		{err: context.DeadlineExceeded, want: true},
		{err: io.EOF, want: true},
		{err: errors.New("cluster peer: distributed memory drain is still in progress"), want: true},
		{err: errors.New("graph memory handoff was reinstalled and is still in progress"), want: true},
		{err: errors.New("distributed memory drain failed: remote page server: I/O error")},
		{err: errors.New("distributed filesystem drain failed: object is missing")},
	} {
		if got := distributedDrainRetryable(test.err); got != test.want {
			t.Errorf("distributedDrainRetryable(%q)=%t, want %t", test.err, got, test.want)
		}
	}
}

// A removal of a remote fork takes its target's branch and cancels its
// transaction, in either order: a drain of the fork's source, as a
// dehydration of the source makes, waits out the gap between the two and goes
// on once the transaction is canceled, its source session canceled too.
func TestSourceDrainSettlesAForkRemovedMeanwhile(t *testing.T) {
	const id = "fork-0123456789abcdef0123456789abcdef"
	var statuses atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/forks/"+id+"/drain":
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": `distributed fork transaction "` + id + `" target branch is unavailable`})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/forks/"+id:
			tx := cluster.Transaction{Identity: cluster.ForkIdentity{TransactionID: id, SourceNodeID: "node-a", TargetNodeID: "node-b", SourceContainer: "web", SourceBranch: "main", TargetContainer: id}, State: cluster.TransactionPublished, Revision: 6}
			if statuses.Add(1) >= 3 {
				tx.State, tx.Revision = cluster.TransactionCanceled, 7
			}
			_ = json.NewEncoder(w).Encode(&tx)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	calls := filepath.Join(t.TempDir(), "calls")
	runsc := filepath.Join(t.TempDir(), "runsc")
	if err := os.WriteFile(runsc, []byte("#!/bin/sh\necho \"$@\" >> "+calls+"\n"), 0755); err != nil {
		t.Fatal(err)
	}
	backend := &runtimeBackend{root: t.TempDir(), runsc: runsc, stdin: strings.NewReader(""), stdout: io.Discard, stderr: io.Discard}
	source := &distributedSourceRuntime{peers: map[string]*cluster.Client{"node-b": {BaseURL: server.URL, HTTP: server.Client()}}}
	tx := cluster.Transaction{
		Identity: cluster.ForkIdentity{TransactionID: id, SourceNodeID: "node-a", TargetNodeID: "node-b", SourceContainer: "web", SourceBranch: "main", TargetContainer: id},
		State:    cluster.TransactionPublished, Revision: 6, SourceNeeded: true,
	}
	if err := drainSourceDependency(backend, source, nil, tx); err != nil {
		t.Fatalf("drainSourceDependency: %v", err)
	}
	data, err := os.ReadFile(calls)
	if err != nil || !strings.Contains(string(data), "timetravel web distributed-cancel "+id) {
		t.Fatalf("the source's session was not canceled: %q, %v", data, err)
	}
}

// memoryTransactionCatalog is a transaction authority in memory, enough for a
// source's drain and a removal's retirement.
type memoryTransactionCatalog struct {
	cluster.TransactionCatalog
	mu      sync.Mutex
	records map[string]cluster.Transaction
}

func (c *memoryTransactionCatalog) List() ([]cluster.Transaction, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	transactions := make([]cluster.Transaction, 0, len(c.records))
	for _, tx := range c.records {
		transactions = append(transactions, tx)
	}
	return transactions, nil
}

func (c *memoryTransactionCatalog) Load(id string) (*cluster.Transaction, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	tx, ok := c.records[id]
	if !ok {
		return nil, os.ErrNotExist
	}
	return &tx, nil
}

func (c *memoryTransactionCatalog) Advance(id string, revision uint64, next cluster.TransactionState, failure string, now time.Time) (*cluster.Transaction, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	tx, ok := c.records[id]
	if !ok {
		return nil, os.ErrNotExist
	}
	if tx.State != next && tx.Revision != revision {
		return nil, errors.New("stale transaction revision")
	}
	if err := tx.Advance(next, failure, now); err != nil {
		return nil, err
	}
	c.records[id] = tx
	return &tx, nil
}

func (c *memoryTransactionCatalog) Delete(id string, revision uint64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	tx, ok := c.records[id]
	if !ok {
		return os.ErrNotExist
	}
	if tx.Revision != revision {
		return errors.New("stale transaction revision")
	}
	delete(c.records, id)
	return nil
}

// A removal cancels a remote fork whose target an aborted migration had moved
// on once it discards the migration's source, the fork's target. The fork's
// graph handoff may have begun draining it meanwhile, which its target then
// cancels no longer, and draining a target gone waits for a cancel: the
// removal's own, which cancels it then rather than wait for itself.
func TestRemovalCancelsADrainingForkWhoseTargetIsGone(t *testing.T) {
	const id = "fork-0123456789abcdef0123456789abcdef"
	transactions := &memoryTransactionCatalog{records: map[string]cluster.Transaction{id: {
		Identity: cluster.ForkIdentity{TransactionID: id, SourceNodeID: "node-a", TargetNodeID: "node-b", SourceContainer: "web", SourceBranch: "main", TargetContainer: "web", TargetBranch: id},
		State:    cluster.TransactionDraining, Revision: 8, SourceNeeded: true,
	}}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/forks/"+id+"/independent":
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "loading container: file does not exist"})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/forks/"+id+"/cancel":
			// The target leaves a draining fork to the independence barrier.
			tx, _ := transactions.Load(id)
			_ = json.NewEncoder(w).Encode(tx)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/forks/"+id:
			tx, err := transactions.Load(id)
			if err != nil {
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
				return
			}
			_ = json.NewEncoder(w).Encode(tx)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	placements, err := cluster.OpenPlacementStore(filepath.Join(t.TempDir(), "placements"))
	if err != nil {
		t.Fatal(err)
	}
	calls := filepath.Join(t.TempDir(), "calls")
	runsc := filepath.Join(t.TempDir(), "runsc")
	if err := os.WriteFile(runsc, []byte("#!/bin/sh\necho \"$@\" >> "+calls+"\n"), 0755); err != nil {
		t.Fatal(err)
	}
	backend := &runtimeBackend{
		root: t.TempDir(), runsc: runsc, nodeID: "node-a", stdin: strings.NewReader(""), stdout: io.Discard, stderr: io.Discard,
		distributedSource: &distributedSourceRuntime{
			peers:        map[string]*cluster.Client{"node-b": {BaseURL: server.URL, HTTP: server.Client()}},
			placements:   placements,
			transactions: transactions,
		},
	}
	done := make(chan error, 1)
	go func() { done <- backend.cancelDistributedForkTargets([]string{id}) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("cancelDistributedForkTargets: %v", err)
		}
	case <-time.After(distributedTargetGoneWait / 2):
		t.Fatal("the removal waited for a cancel of its own")
	}
	if tx, err := transactions.Load(id); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the fork's transaction remains: %+v, %v", tx, err)
	}
	data, err := os.ReadFile(calls)
	if err != nil || !strings.Contains(string(data), "timetravel web distributed-cancel "+id) {
		t.Fatalf("the source's session was not canceled: %q, %v", data, err)
	}
}

// racedRetirements is a transaction authority that another command asks to
// retire a transaction, or to change it, as this one asks to retire it:
// the other is first.
type racedRetirements struct {
	*memoryTransactionCatalog
	// change advances the transaction's revision, where it is retired
	// otherwise.
	change bool
}

func (c racedRetirements) Delete(id string, revision uint64) error {
	c.mu.Lock()
	if tx, ok := c.records[id]; ok && c.change {
		tx.Revision++
		c.records[id] = tx
	} else {
		delete(c.records, id)
	}
	c.mu.Unlock()
	return c.memoryTransactionCatalog.Delete(id, revision)
}

// A removal of a family whose remote fork was canceled removes the fork's
// placement, which a removal racing it may have removed already, and retires
// the fork's transaction: retired by the other removal since, it is done.
// One of two removals racing so failed, "file does not exist". A transaction
// changed since still fails the removal.
func TestRemovingACanceledForkAnotherRemovalRetired(t *testing.T) {
	const id = "fork-0123456789abcdef0123456789abcdef"
	for _, change := range []bool{false, true} {
		transactions := &memoryTransactionCatalog{records: map[string]cluster.Transaction{id: {
			Identity: cluster.ForkIdentity{TransactionID: id, SourceNodeID: "node-a", TargetNodeID: "node-b", SourceContainer: "web", SourceBranch: "main", TargetContainer: "web", TargetBranch: "x"},
			State:    cluster.TransactionCanceled, Revision: 9,
		}}}
		placements, err := cluster.OpenPlacementStore(filepath.Join(t.TempDir(), "placements"))
		if err != nil {
			t.Fatal(err)
		}
		backend := &runtimeBackend{
			root: t.TempDir(), nodeID: "node-a",
			distributedSource: &distributedSourceRuntime{placements: placements, transactions: racedRetirements{transactions, change}},
		}
		err = backend.removeCanceledForkPlacement(selector{container: "web", branch: "x"}, id)
		if change && (err == nil || !strings.Contains(err.Error(), "stale transaction revision")) {
			t.Errorf("removing a canceled fork whose transaction changed since: %v, want the authority's refusal", err)
		}
		if !change && err != nil {
			t.Errorf("removing a canceled fork whose transaction another removal retired: %v", err)
		}
	}
}

// A remote fork's target that became independent before a removal of its
// family canceled it is removed as any branch is, holding its family's
// lifecycle: the removal waits for a stop of the branch, here in its grace
// period, and looks at the fork again. Removed meanwhile, it is gone;
// published unplaced by the stop, it is destroyed as a stopped branch is,
// from its durable record, which here there is none of; placed since on
// another node, it fails. Taking no lock of the family, the removal
// destroyed the fork's runtime under the stop, which failed, "releasing
// stopped execution state for ...: container "fork-..." does not exist".
func TestRemovingAnIndependentForkWaitsForItsFamily(t *testing.T) {
	const id = "fork-0123456789abcdef0123456789abcdef"
	for _, test := range []struct {
		name string
		// meanwhile is what a command on the family does to the fork's
		// placement, record, as the removal waits.
		meanwhile func(placements *cluster.PlacementStore, record cluster.PlacementRecord) error
		// gone is whether the removal finds the fork gone; otherwise it
		// fails, saying want.
		gone bool
		want string
	}{
		{name: "removed meanwhile", gone: true, meanwhile: func(placements *cluster.PlacementStore, record cluster.PlacementRecord) error {
			return placements.Remove(record.FamilyID, record.BranchID, record.Generation)
		}},
		{name: "published unplaced meanwhile", want: "loading durable physical branch for web@x", meanwhile: func(placements *cluster.PlacementStore, record cluster.PlacementRecord) error {
			_, err := placements.Unplace(record.FamilyID, record.BranchID, record.OwnerNode, record.OwnerIncarnation, record.Generation, time.Now())
			return err
		}},
		{name: "placed on another node meanwhile", want: "placement changed before removal", meanwhile: func(placements *cluster.PlacementStore, record cluster.PlacementRecord) error {
			unplaced, err := placements.Unplace(record.FamilyID, record.BranchID, record.OwnerNode, record.OwnerIncarnation, record.Generation, time.Now())
			if err != nil {
				return err
			}
			_, err = placements.ClaimUnplaced(record.FamilyID, record.BranchID, "node-c", "boot-c", "web", "x", unplaced.Generation, cluster.PlacementRunning, time.Now())
			return err
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			transactions := &memoryTransactionCatalog{records: map[string]cluster.Transaction{id: {
				Identity: cluster.ForkIdentity{TransactionID: id, SourceNodeID: "node-b", TargetNodeID: "node-a", SourceContainer: "web", SourceBranch: "main", TargetContainer: "web", TargetBranch: "x"},
				State:    cluster.TransactionIndependent, Revision: 9,
			}}}
			placements, err := cluster.OpenPlacementStore(filepath.Join(t.TempDir(), "placements"))
			if err != nil {
				t.Fatal(err)
			}
			record, err := placements.Create(cluster.PlacementRecord{FamilyID: "web", BranchID: "x", PhysicalContainer: id, PhysicalBranch: "x", OwnerNode: "node-a", OwnerIncarnation: "boot-a", State: cluster.PlacementRunning}, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			operations := &familyOperations{}
			stop := &familyOperation{longOperation: longOperation{branch: "x", state: "stopping"}, id: "web", name: "web", started: time.Now(), owner: &runtimeBackend{}}
			if err := operations.begin(stop); err != nil {
				t.Fatal(err)
			}
			backend := &runtimeBackend{
				root: t.TempDir(), nodeID: "node-a", stdin: strings.NewReader(""), stdout: io.Discard, stderr: io.Discard,
				operations:        operations,
				distributedSource: &distributedSourceRuntime{placements: placements, transactions: transactions},
			}
			done := make(chan error, 1)
			go func() { done <- backend.removeCanceledForkPlacement(selector{container: "web", branch: "x"}, id) }()
			select {
			case err := <-done:
				t.Fatalf("the removal went on under a stop of the branch: %v", err)
			case <-time.After(200 * time.Millisecond):
			}
			if err := test.meanwhile(placements, *record); err != nil {
				t.Fatal(err)
			}
			operations.end(stop)
			select {
			case err = <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("the removal waited on once the stop was done")
			}
			if test.gone {
				if err != nil {
					t.Errorf("removing an independent fork that a stop's family removed meanwhile: %v", err)
				}
				if tx, loadErr := transactions.Load(id); !errors.Is(loadErr, os.ErrNotExist) {
					t.Errorf("the fork's transaction remains: %+v, %v", tx, loadErr)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Errorf("removing the independent fork: %v, want %q", err, test.want)
			}
		})
	}
}

// A transaction canceled before its preparation made the target's runtime,
// as a migration whose source failed its capture is, has no runtime to
// delete, and runsc's delete of it fails. The cancel failed with it: the
// migration's recovery retried it forever, and its branch stayed migrating.
// A runtime that is there and refuses its delete still fails the cancel.
func TestCancelOfATargetWithoutRuntime(t *testing.T) {
	const id = "fork-0123456789abcdef0123456789abcdef"
	for _, present := range []bool{false, true} {
		root := t.TempDir()
		containerDir := filepath.Join(root, "containers", id)
		info := ttcbundle.ContainerInfo{
			ID: id, Name: id, DistributedFamilyID: "family", DistributedForkTransactionID: id,
			BundleDir: filepath.Join(containerDir, "bundle"),
			Branches:  []ttcbundle.BranchInfo{{ID: "main", State: "created", DistributedForkTransactionID: id}},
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
		listing := "[]"
		if present {
			listing = `[{"id":"` + id + `","pid":1,"status":"running"}]`
		}
		runsc := filepath.Join(t.TempDir(), "runsc")
		script := "#!/bin/sh\nshift 2\ncase \"$1\" in\n" +
			"list) echo '" + listing + "' ;;\n" +
			"timetravel) echo '[]' ;;\n" +
			"delete) echo 'loading container: no such file or directory' >&2; exit 128 ;;\n" +
			"esac\n"
		if err := os.WriteFile(runsc, []byte(script), 0755); err != nil {
			t.Fatal(err)
		}
		r := &daemonTargetRuntime{backend: &runtimeBackend{
			dataRoot: root, root: t.TempDir(), runsc: runsc, stdin: strings.NewReader(""), stdout: io.Discard, stderr: io.Discard,
		}}
		tx := &cluster.Transaction{Identity: cluster.ForkIdentity{TransactionID: id, TargetContainer: "family"}}
		err := r.Cancel(context.Background(), tx)
		_, _, _, lookupErr := r.backend.containerStore().DistributedForkTargetBranch("family", id)
		if present {
			if err == nil || lookupErr != nil {
				t.Errorf("a cancel whose runtime refused its delete: %v; its target: %v", err, lookupErr)
			}
			continue
		}
		if err != nil {
			t.Fatalf("the cancel of a target without runtime: %v", err)
		}
		if lookupErr == nil {
			t.Error("the canceled target's record remains")
		}
	}
}

// The node reclaims what it made as the target of each remote fork to it that
// ended, failed or canceled, unpublished, whose cancel never came: a fork
// whose source's daemon ended during it left its target's runtime and record,
// and its half-made branch kept the node from retiring. A published fork that
// failed keeps its branch, corrupted; a fork under way keeps what it has; a
// migration's target is its recovery's; and a fork to another node, whose
// record the node sees in the shared root, is that node's.
func TestEndedUnpublishedForkTargetsAreReclaimed(t *testing.T) {
	root := t.TempDir()
	id := func(n int) string { return fmt.Sprintf("fork-0123456789abcdef0123456789abcd%02d", n) }
	for n, hidden := range map[int]bool{1: true, 2: true, 3: false, 4: true, 5: true, 6: true} {
		containerDir := filepath.Join(root, "containers", id(n))
		info := ttcbundle.ContainerInfo{
			ID: id(n), Name: id(n), DistributedFamilyID: "family", DistributedForkTransactionID: id(n),
			DistributedForkHidden: hidden, BundleDir: filepath.Join(containerDir, "bundle"),
			Branches: []ttcbundle.BranchInfo{{ID: "main", State: "created", DistributedForkTransactionID: id(n)}},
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
	}
	runsc := filepath.Join(t.TempDir(), "runsc")
	script := "#!/bin/sh\nshift 2\ncase \"$1\" in\n" +
		"list) echo '[]' ;;\n" +
		"timetravel) echo '[]' ;;\n" +
		"delete) echo 'loading container: no such file or directory' >&2; exit 128 ;;\n" +
		"esac\n"
	if err := os.WriteFile(runsc, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	r := &daemonTargetRuntime{nodeID: "node-b", backend: &runtimeBackend{
		dataRoot: root, root: t.TempDir(), runsc: runsc, stdin: strings.NewReader(""), stdout: io.Discard, stderr: io.Discard,
	}}
	fork := func(n int, target string, state cluster.TransactionState, migration bool) cluster.Transaction {
		return cluster.Transaction{
			Identity: cluster.ForkIdentity{TransactionID: id(n), TargetContainer: "family", TargetNodeID: target, Migration: migration},
			State:    state,
		}
	}
	err := r.reclaimEndedForkTargets([]cluster.Transaction{
		fork(1, "node-b", cluster.TransactionFailed, false),
		fork(2, "node-b", cluster.TransactionCanceled, false),
		fork(3, "node-b", cluster.TransactionFailed, false),
		fork(4, "node-b", cluster.TransactionTargetRestoring, false),
		fork(5, "node-b", cluster.TransactionFailed, true),
		fork(6, "node-a", cluster.TransactionFailed, false),
	})
	if err != nil {
		t.Fatal(err)
	}
	for n, kept := range map[int]bool{1: false, 2: false, 3: true, 4: true, 5: true, 6: true} {
		_, _, _, err := r.backend.containerStore().DistributedForkTargetBranch("family", id(n))
		if got := err == nil; got != kept {
			t.Errorf("fork %d's target kept=%t, want %t (%v)", n, got, kept, err)
		}
	}
	// An import into the family's runtime is unpublished while pending.
	imports := map[string]ttcbundle.DistributedForkImport{id(7): {}}
	if !unpublishedForkTarget(ttcbundle.ContainerInfo{DistributedForkImports: imports}, id(7)) {
		t.Error("a pending import is not unpublished")
	}
	if unpublishedForkTarget(ttcbundle.ContainerInfo{DistributedForkImports: imports}, id(8)) {
		t.Error("another fork's pending import makes a published target unpublished")
	}
}

// lostForkFixture is the target of a remote fork for tests of one whose
// source's files are lost: web@main runs on node-a, and its remote fork copy,
// of transaction fork, on node-b, published, in a runtime of its own, whose
// drains fail with failure. The runtime's commands are logged in commands.
type lostForkFixture struct {
	r            *daemonTargetRuntime
	tx           *cluster.Transaction
	authority    *cluster.AuthorityCatalog
	transactions cluster.TransactionCatalog
	root         string
	commands     string
}

// newLostForkFixture returns a lostForkFixture; memory is whether the fork
// still reads memory from its source, which a drain loads with its files.
func newLostForkFixture(t *testing.T, fork string, memory bool, failure string) lostForkFixture {
	t.Helper()
	shared := cluster.NewSharedCluster(t.TempDir())
	heartbeat, err := cluster.StartHeartbeat(shared, cluster.MemberRecord{NodeID: "node-b", Incarnation: "boot-node-b", Role: cluster.RoleCompute})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(heartbeat.Stop)
	self := cluster.AuthorityRecord{NodeID: "node-b", Incarnation: "boot-node-b", Role: cluster.RoleCompute, ControlURL: "http://node-b:7443", Epoch: 1}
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
	authorityNode := cluster.NewAuthorityNode("node-b", 0, shared.ReadAuthority)
	if err := authorityNode.Hold(cluster.AuthorityOptions{NodeID: "node-b", Dir: shared.EpochDir(1), Epoch: 1, Held: holder.Held}); err != nil {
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
	// web@main runs on node-a, and its remote fork copy on node-b, published.
	if _, err := authority.Placements().Create(cluster.PlacementRecord{
		FamilyID: "web", BranchID: "main", PhysicalContainer: "web", PhysicalBranch: "main", FamilyName: "web",
		OwnerNode: "node-a", OwnerIncarnation: incarnations["node-a"], State: cluster.PlacementRunning,
	}, time.Now()); err != nil {
		t.Fatal(err)
	}
	digest := "sha256:" + strings.Repeat("1", 64)
	now := time.Now()
	transactions := authority.Transactions()
	if err := transactions.Create(&cluster.Transaction{
		Identity: cluster.ForkIdentity{
			TransactionID: fork, SourceNodeID: "node-a", TargetNodeID: "node-b",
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
	if tx, err = transactions.(cluster.AtomicTargetPublisher).PublishTarget(fork, tx.Revision, false, "web", "copy", fork, "copy", incarnations["node-b"]); err != nil {
		t.Fatal(err)
	}

	root := t.TempDir()
	containerDir := filepath.Join(root, "containers", fork)
	var dependentMemory uint64
	if memory {
		dependentMemory = 1 << 20
	}
	info := ttcbundle.ContainerInfo{
		ID: fork, Name: fork, NodeID: "node-b", DistributedFamilyID: "web", DistributedForkTransactionID: fork,
		DistributedPhysicalRuntime: true, BundleDir: filepath.Join(containerDir, "bundle"),
		Branches: []ttcbundle.BranchInfo{{
			ID: "copy", NodeID: "node-b", State: "running", StorageState: "local", SourceNode: "node-a",
			DistributedForkTransactionID: fork, DependentMemoryBytes: dependentMemory, DependentFilesystemBytes: 4096,
		}},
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
	// The fork's runtime runs it, and its drains fail so.
	commands := filepath.Join(t.TempDir(), "commands")
	runsc := filepath.Join(t.TempDir(), "runsc")
	script := "#!/bin/sh\nshift 2\necho \"$*\" >> " + commands + "\ncase \"$1 $3\" in\n" +
		"'timetravel branches') echo '[{\"ID\":\"copy\",\"State\":\"running\"}]' ;;\n" +
		"'timetravel distributed-drain') echo '" + failure + "' >&2; exit 1 ;;\n" +
		"'timetravel distributed-filesystem-drain-status') echo '{\"done\":true,\"error\":\"" + failure + "\"}' ;;\n" +
		"esac\n"
	if err := os.WriteFile(runsc, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	backend := &runtimeBackend{
		dataRoot: root, root: t.TempDir(), runsc: runsc, nodeID: "node-b",
		stdin: strings.NewReader(""), stdout: io.Discard, stderr: io.Discard,
		distributedSource: &distributedSourceRuntime{authority: authority, transactions: transactions, incarnation: incarnations["node-b"]},
	}
	r := &daemonTargetRuntime{
		backend: backend, nodeID: "node-b", incarnation: incarnations["node-b"],
		store: transactions, authority: authority,
	}
	return lostForkFixture{r: r, tx: tx, authority: authority, transactions: transactions, root: root, commands: commands}
}

// A remote fork's target that finds lost what the fork had yet to read from
// its source, its reader of the source's files failed for good, fails the fork
// and marks its branch corrupted, as the loss of the source's node does: a
// fork whose source's daemon was killed after the fork published drained for
// good, every stop and removal of its family failing, "draining distributed
// target ... failed permanently". So it does whether a drain found the loss,
// the independence the source asks of the fork, or a stop or the exit of the
// fork's init. A drain that failed otherwise, as on a full disk, leaves the
// fork as it is, to be drained again.
func TestRemoteForkThatLostItsSourceIsCorrupted(t *testing.T) {
	const (
		fork = "fork-0123456789abcdef0123456789abcdef"
		lost = "loading deferred TTC object 0000000000000001-07-0000000000000112: remote filesystem source became unavailable: EOF"
		full = "writing deferred TTC object 0000000000000001-07-0000000000000112: no space left on device"
	)
	for _, test := range []struct {
		name    string
		failure string
		// memory is whether the fork still reads memory from its source,
		// which a drain loads with its files.
		memory bool
		entry  func(*daemonTargetRuntime, *cluster.Transaction) error
	}{
		{"drain", lost, true, func(r *daemonTargetRuntime, tx *cluster.Transaction) error {
			return r.Drain(context.Background(), tx)
		}},
		{"independence", lost, false, func(r *daemonTargetRuntime, tx *cluster.Transaction) error {
			return r.MarkIndependent(context.Background(), tx)
		}},
		{"stop", lost, false, func(r *daemonTargetRuntime, tx *cluster.Transaction) error {
			info, branch, _, err := r.backend.containerStore().DistributedForkTargetBranch("web", fork)
			if err != nil {
				t.Fatal(err)
			}
			return r.backend.ensureDistributedTargetMemoryIndependent(info, branch)
		}},
		{"full disk", full, false, func(r *daemonTargetRuntime, tx *cluster.Transaction) error {
			return r.MarkIndependent(context.Background(), tx)
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newLostForkFixture(t, fork, test.memory, test.failure)
			r, tx, authority, transactions, backend, commands := f.r, f.tx, f.authority, f.transactions, f.r.backend, f.commands

			err := test.entry(r, tx)
			wantLost := test.failure == lost
			if err == nil || !strings.Contains(err.Error(), test.failure[strings.LastIndex(test.failure, ": ")+2:]) {
				t.Fatalf("the drain of the fork: %v, want its failure", err)
			}
			current, err := transactions.Load(fork)
			if err != nil {
				t.Fatal(err)
			}
			if failed := current.State == cluster.TransactionFailed && strings.Contains(current.Failure, "unrecoverable volatile-state loss") && strings.Contains(current.Failure, "remote filesystem source became unavailable"); failed != wantLost {
				t.Errorf("the fork is %s (%q), want failed=%t", current.State, current.Failure, wantLost)
			}
			if !wantLost && current.State != cluster.TransactionPublished {
				t.Errorf("the fork is %s, want published", current.State)
			}
			branch, err := authority.Branch("web", "copy")
			if err != nil {
				t.Fatal(err)
			}
			if branch.Corrupted != wantLost {
				t.Errorf("the authority has the fork's branch corrupted=%t, want %t", branch.Corrupted, wantLost)
			}
			local, err := backend.containerStore().LoadRuntimeContainer(fork)
			if err != nil {
				t.Fatal(err)
			}
			wantState := "running"
			if wantLost {
				wantState = "corrupted"
			}
			if got := local.Branches[0].State; got != wantState {
				t.Errorf("the fork's branch is %q on its node, want %q", got, wantState)
			}
			data, _ := os.ReadFile(commands)
			if paused := strings.Contains(string(data), "timetravel "+fork+" pause copy"); paused != wantLost {
				t.Errorf("the fork's runtime paused it=%t, want %t; runtime commands:\n%s", paused, wantLost, data)
			}
			// The fork's import is aborted before the pause, which waits on
			// the fork's tasks, as they do on what the import reads.
			abort := strings.Index(string(data), "timetravel "+fork+" distributed-abort "+fork)
			if aborted := abort >= 0; aborted != wantLost || (wantLost && abort > strings.Index(string(data), "timetravel "+fork+" pause copy")) {
				t.Errorf("the fork's runtime aborted its import=%t, want %t, before the pause; runtime commands:\n%s", aborted, wantLost, data)
			}
		})
	}
}

// A remote fork's target reclaims the runtime of a published fork that failed
// whose branch the authority holds corrupted, or no longer holds, as a cancel
// of the fork does, unless a fork from the node still reads from the branch:
// only rm is let through to such a branch, which removes it from the authority
// alone, and the runtime kept what it held, paused, until the family's
// removal. A published fork that failed otherwise, or has not failed, keeps its
// runtime. A target that finds the fork's source lost reclaims the runtime
// right after it marks the branch corrupted, and one whose fork the authority
// failed, as it does a fork whose source's node it lost, once it sees it.
func TestLostRemoteForkTargetIsReclaimed(t *testing.T) {
	const (
		fork   = "fork-0123456789abcdef0123456789abcdef"
		taker  = "fork-1123456789abcdef0123456789abcdef"
		lost   = "loading deferred TTC object 0000000000000001-07-0000000000000112: remote filesystem source became unavailable: EOF"
		reason = "unrecoverable volatile-state loss: the fork's source is lost"
	)
	for _, test := range []struct {
		name string
		// failure fails the fork, if set.
		failure string
		// corrupt marks the fork's branch corrupted, and remove then removes
		// it, as rm does.
		corrupt, remove bool
		// taken has a fork from the fork's branch, to another node, still
		// read from it.
		taken     bool
		reclaimed bool
	}{
		{name: "corrupted", failure: reason, corrupt: true, reclaimed: true},
		{name: "removed", failure: reason, corrupt: true, remove: true, reclaimed: true},
		{name: "exited", failure: `dependent target exited before remote memory drain completed (runtime state "stopped")`},
		{name: "published"},
		{name: "taken from", failure: reason, corrupt: true, taken: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newLostForkFixture(t, fork, false, lost)
			if test.failure != "" {
				if _, err := f.transactions.Advance(fork, f.tx.Revision, cluster.TransactionFailed, test.failure, time.Now()); err != nil {
					t.Fatal(err)
				}
			}
			if test.corrupt {
				if _, err := f.authority.MarkBranchCorrupted("web", "copy", test.failure); err != nil {
					t.Fatal(err)
				}
			}
			if test.remove {
				if err := f.authority.RemoveCorruptedBranch("web", "copy"); err != nil {
					t.Fatal(err)
				}
			}
			transactions, err := f.transactions.List()
			if err != nil {
				t.Fatal(err)
			}
			if test.taken {
				transactions = append(transactions, cluster.Transaction{
					Identity: cluster.ForkIdentity{
						TransactionID: taker, SourceNodeID: "node-b", TargetNodeID: "node-a",
						SourceContainer: "web", SourceBranch: "copy", TargetContainer: "web", TargetBranch: taker, TargetVisibleBranch: "copy2",
					},
					State: cluster.TransactionPublished, SourceNeeded: true,
				})
			}

			if err := f.r.reclaimEndedForkTargets(transactions); err != nil {
				t.Fatalf("reclaiming the node's ended forks: %v", err)
			}
			data, _ := os.ReadFile(f.commands)
			if deleted := strings.Contains(string(data), "delete --force "+fork); deleted != test.reclaimed {
				t.Errorf("the fork's runtime deleted=%t, want %t; runtime commands:\n%s", deleted, test.reclaimed, data)
			}
			abort := strings.Index(string(data), "timetravel "+fork+" distributed-abort "+fork)
			if aborted := abort >= 0; aborted != test.reclaimed || (aborted && abort > strings.Index(string(data), "delete --force "+fork)) {
				t.Errorf("the fork's runtime aborted its import=%t, want %t, before the deletion; runtime commands:\n%s", aborted, test.reclaimed, data)
			}
			_, statErr := os.Stat(filepath.Join(f.root, "containers", fork))
			if left := statErr == nil; left == test.reclaimed {
				t.Errorf("the fork's record left=%t, want %t (%v)", left, !test.reclaimed, statErr)
			}
		})
	}
	// reclaiming returns a fixture whose node reclaims its lost forks, and
	// a wait for it to reclaim the fork, which fails the test after 10 s.
	reclaiming := func(t *testing.T) (lostForkFixture, func()) {
		f := newLostForkFixture(t, fork, true, lost)
		f.r.backend.distributedSource.reclaimEndedTargets = func() error {
			transactions, err := f.transactions.List()
			if err != nil {
				return err
			}
			return f.r.reclaimEndedForkTargets(transactions)
		}
		return f, func() {
			t.Helper()
			for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
				_, statErr := os.Stat(filepath.Join(f.root, "containers", fork))
				if errors.Is(statErr, os.ErrNotExist) {
					break
				}
				if time.Now().After(deadline) {
					data, _ := os.ReadFile(f.commands)
					t.Fatalf("the fork's record is left 10 s on (%v); runtime commands:\n%s", statErr, data)
				}
			}
			data, _ := os.ReadFile(f.commands)
			if !strings.Contains(string(data), "delete --force "+fork) {
				t.Errorf("the fork's runtime was not deleted; runtime commands:\n%s", data)
			}
			if abort := strings.Index(string(data), "timetravel "+fork+" distributed-abort "+fork); abort < 0 || abort > strings.Index(string(data), "delete --force "+fork) {
				t.Errorf("the fork's runtime did not abort its import before its deletion; runtime commands:\n%s", data)
			}
		}
	}
	t.Run("lost", func(t *testing.T) {
		f, wait := reclaiming(t)
		if err := f.r.Drain(context.Background(), f.tx); err == nil {
			t.Fatal("the drain of the fork succeeded, want its failure")
		}
		wait()
	})
	t.Run("failed by the authority", func(t *testing.T) {
		f, wait := reclaiming(t)
		done := make(chan struct{})
		defer close(done)
		f.r.done = done
		if _, err := f.transactions.Advance(fork, f.tx.Revision, cluster.TransactionFailed, reason, time.Now()); err != nil {
			t.Fatal(err)
		}
		if _, err := f.authority.MarkBranchCorrupted("web", "copy", reason); err != nil {
			t.Fatal(err)
		}
		f.r.monitorDependency(fork, fork)
		wait()
	})
}

// A remote fork's target that sees the fork failed, as the cluster fails a
// fork whose source's node it gave up, aborts the fork's import, whether or
// not it reclaims the fork's runtime: it keeps one that a fork taken from it
// reads from, whose tasks waited on what it had yet to read from the lost
// source for good.
func TestMonitorOfAFailedForkAbortsItsImport(t *testing.T) {
	const fork = "fork-0123456789abcdef0123456789abcdef"
	f := newLostForkFixture(t, fork, true, "")
	done := make(chan struct{})
	defer close(done)
	f.r.done = done
	if _, err := f.transactions.Advance(fork, f.tx.Revision, cluster.TransactionFailed, "unrecoverable volatile-state loss: the fork's source is lost", time.Now()); err != nil {
		t.Fatal(err)
	}
	f.r.monitorDependency(fork, fork)
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		data, _ := os.ReadFile(f.commands)
		if strings.Contains(string(data), "timetravel "+fork+" distributed-abort "+fork) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the failed fork's import was not aborted 10 s on; runtime commands:\n%s", data)
		}
	}
}

// A remote fork's restore that the fork's failure overtakes, as the cluster
// fails a fork whose source's node it gave up, has its import aborted: the
// restore's reads of the fork's metadata and pages waited for good. The
// restore of a fork that does not fail is left to finish.
func TestRestoreOfAFailedForkIsAborted(t *testing.T) {
	const fork = "fork-0123456789abcdef0123456789abcdef"
	defer func(saved time.Duration) { importAbortPollInterval = saved }(importAbortPollInterval)
	importAbortPollInterval = 5 * time.Millisecond
	f := newLostForkFixture(t, fork, true, "")
	aborts := func() int {
		data, _ := os.ReadFile(f.commands)
		return strings.Count(string(data), "timetravel "+fork+" distributed-abort "+fork)
	}

	end := f.r.abortImportIfFailed(fork, fork)
	time.Sleep(100 * time.Millisecond)
	end()
	if n := aborts(); n != 0 {
		t.Fatalf("the restore of a fork that did not fail was aborted %d times", n)
	}

	end = f.r.abortImportIfFailed(fork, fork)
	defer end()
	if _, err := f.transactions.Advance(fork, f.tx.Revision, cluster.TransactionFailed, "unrecoverable volatile-state loss: the fork's source is lost", time.Now()); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); aborts() == 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			data, _ := os.ReadFile(f.commands)
			t.Fatalf("the restore of the failed fork was not aborted 10 s on; runtime commands:\n%s", data)
		}
	}
	time.Sleep(50 * time.Millisecond)
	if n := aborts(); n != 1 {
		t.Errorf("the restore of the failed fork was aborted %d times, want once", n)
	}
}

// The removal of a family's record removes the records of the family's
// physical runtimes left, once the family has no placement, whether or not
// its own record is still there: the removal of its final branch, which its
// record hosted, removes that record, and the record of a remote fork of the
// family whose corrupted branch was removed before stayed for good. The
// records of another family's runtimes stay, and so do the family's while it
// has a placement.
func TestFamilyRecordRemovalRemovesPhysicalRecordsLeft(t *testing.T) {
	const (
		fork  = "fork-0123456789abcdef0123456789abcdef"
		other = "fork-1123456789abcdef0123456789abcdef"
	)
	for _, test := range []struct {
		name string
		// record is whether the family's own record is still there.
		record bool
		// placed is whether the family still has a placement.
		placed bool
	}{
		{"record removed", false, false},
		{"record left", true, false},
		{"record removed, family placed", false, true},
		{"record left, family placed", true, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			write := func(info ttcbundle.ContainerInfo) {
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
			digest := "sha256:" + strings.Repeat("1", 64)
			physical := func(id, family string) ttcbundle.ContainerInfo {
				return ttcbundle.ContainerInfo{
					ID: id, Name: id, NodeID: "node-b", DistributedFamilyID: family, DistributedForkTransactionID: id,
					DistributedPhysicalRuntime: true, Digest: digest, Platform: "linux/amd64",
					Branches: []ttcbundle.BranchInfo{{ID: "copy", NodeID: "node-b", State: "corrupted", StorageState: "local"}},
				}
			}
			write(physical(fork, "web"))
			write(physical(other, "db"))
			if test.record {
				write(ttcbundle.ContainerInfo{
					ID: "web", Name: "web", Digest: digest, Platform: "linux/amd64",
					Branches: []ttcbundle.BranchInfo{{ID: "main", NodeID: "node-a", State: "exited", StorageState: "local"}},
				})
			}
			placements, err := cluster.OpenPlacementStore(filepath.Join(t.TempDir(), "placements"))
			if err != nil {
				t.Fatal(err)
			}
			if test.placed {
				if _, err := placements.Create(cluster.PlacementRecord{
					FamilyID: "web", BranchID: "main", PhysicalContainer: "web", PhysicalBranch: "main", FamilyName: "web",
					OwnerNode: "node-a", OwnerIncarnation: "boot-a", State: cluster.PlacementRunning,
				}, time.Now()); err != nil {
					t.Fatal(err)
				}
			}
			backend := &runtimeBackend{
				dataRoot: root, root: t.TempDir(), nodeID: "node-a",
				stdin: strings.NewReader(""), stdout: io.Discard, stderr: io.Discard,
				distributedSource: &distributedSourceRuntime{placements: placements},
			}

			err = backend.removeDistributedFamilyRecord("web", false)
			if refused := err != nil; refused != (test.record && test.placed) {
				t.Fatalf("removing the family's record: %v", err)
			}
			if err != nil && !strings.Contains(err.Error(), `cannot remove family record "web" while branch "main" still has placement state running`) {
				t.Errorf("removing the family's record: %v, want it refused for its placement", err)
			}
			for _, want := range []struct {
				id   string
				left bool
			}{
				{"web", test.record && test.placed},
				{fork, test.placed},
				{other, true},
			} {
				_, statErr := os.Stat(filepath.Join(root, "containers", want.id))
				if left := statErr == nil; left != want.left {
					t.Errorf("record %s left=%t, want %t (%v)", want.id, left, want.left, statErr)
				}
			}
		})
	}
}

// A cancel of a remote fork removes the runtime made for the fork whole when
// the runtime holds the fork's branch alone, and with it another fork's
// import into the runtime: that fork's publication found its target gone. The
// target refuses such a cancel, and lets through one that takes the fork's
// branch alone, from a runtime that other forks are imported into. A cancel
// let through marks the runtime it removes until the cancel is over, and an
// import reserved meanwhile goes into a container of its own.
func TestCancelTakingAnotherForksImportIsRefused(t *testing.T) {
	const (
		own   = "fork-0123456789abcdef0123456789abcdef"
		other = "fork-1123456789abcdef0123456789abcdef"
		third = "fork-2123456789abcdef0123456789abcdef"
		next  = "fork-3123456789abcdef0123456789abcdef"
	)
	newRuntime := func(info ttcbundle.ContainerInfo) *daemonTargetRuntime {
		root := t.TempDir()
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
		return &daemonTargetRuntime{backend: &runtimeBackend{dataRoot: root, root: t.TempDir()}}
	}
	cancelOf := func(id string) *cluster.Transaction {
		return &cluster.Transaction{Identity: cluster.ForkIdentity{TransactionID: id, TargetContainer: "family"}}
	}
	ownRuntime := ttcbundle.ContainerInfo{
		ID: own, Name: own, DistributedFamilyID: "family", DistributedForkTransactionID: own,
		Branches: []ttcbundle.BranchInfo{{ID: "a", State: "running", DistributedForkTransactionID: own}},
	}

	shared := ownRuntime
	shared.DistributedForkImports = map[string]ttcbundle.DistributedForkImport{other: {BranchID: "c", State: "created"}}
	r := newRuntime(shared)
	if done, err := r.GuardCancel(cancelOf(own)); err == nil || !strings.Contains(err.Error(), remoteForkCancelShared) {
		if done != nil {
			done()
		}
		t.Errorf("a cancel taking another fork's import with its runtime: %v", err)
	}
	if got := r.importTargetName(own, next); got != own {
		t.Errorf("an import beside a refused cancel goes into %q, want %q", got, own)
	}

	r = newRuntime(ttcbundle.ContainerInfo{
		ID: "family", Name: "web", DistributedFamilyID: "family",
		Branches: []ttcbundle.BranchInfo{{ID: "main", State: "running"}},
		DistributedForkImports: map[string]ttcbundle.DistributedForkImport{
			other: {BranchID: "c", State: "created"}, third: {BranchID: "d", State: "created"},
		},
	})
	done, err := r.GuardCancel(cancelOf(other))
	if err != nil {
		t.Fatalf("a cancel taking its import alone: %v", err)
	}
	if got := r.importTargetName("family", next); got != "family" {
		t.Errorf("an import beside a cancel taking another import alone goes into %q", got)
	}
	done()

	r = newRuntime(ownRuntime)
	done, err = r.GuardCancel(cancelOf(own))
	if err != nil {
		t.Fatalf("a cancel taking the fork's own runtime: %v", err)
	}
	if got := r.importTargetName(own, next); got != next {
		t.Errorf("an import reserved while a cancel removes its runtime goes into %q, want %q", got, next)
	}
	if got := r.importTargetName(own, ""); got != own {
		t.Errorf("an import that names no container of its own goes into %q, want %q", got, own)
	}
	done()
	if got := r.importTargetName(own, next); got != own {
		t.Errorf("an import reserved after the cancel goes into %q, want %q", got, own)
	}
}

// A removal settles a remote fork whose target refused its cancel, as its
// runtime holds another fork's import, as it does one that began draining
// before its removal canceled it: the fork goes on to independence, and its
// removal then takes its branch alone, by the ordinary path.
func TestRemovalSettlesAForkWhoseCancelItsTargetRefused(t *testing.T) {
	const id = "fork-0123456789abcdef0123456789abcdef"
	transactions := &memoryTransactionCatalog{records: map[string]cluster.Transaction{id: {
		Identity: cluster.ForkIdentity{TransactionID: id, SourceNodeID: "node-a", TargetNodeID: "node-b", SourceContainer: "web", SourceBranch: "main", TargetContainer: "web", TargetBranch: id},
		State:    cluster.TransactionPublished, Revision: 6, SourceNeeded: true,
	}}}
	var (
		mu       sync.Mutex
		requests []string
	)
	advance := func(w http.ResponseWriter, next cluster.TransactionState) {
		current, err := transactions.Load(id)
		if err == nil {
			current, err = transactions.Advance(id, current.Revision, next, "", time.Now())
		}
		if err != nil {
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		_ = json.NewEncoder(w).Encode(current)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, r.Method+" "+strings.TrimPrefix(r.URL.Path, "/v1/forks/"+id))
		mu.Unlock()
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/forks/"+id+"/cancel":
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": `canceling remote fork "` + id + `": ` + remoteForkCancelShared})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/forks/"+id+"/drain":
			advance(w, cluster.TransactionDraining)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/forks/"+id+"/independent":
			advance(w, cluster.TransactionIndependent)
		case r.Method == http.MethodGet && r.URL.Path == "/v1/forks/"+id:
			tx, err := transactions.Load(id)
			if err != nil {
				w.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
				return
			}
			_ = json.NewEncoder(w).Encode(tx)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	placements, err := cluster.OpenPlacementStore(filepath.Join(t.TempDir(), "placements"))
	if err != nil {
		t.Fatal(err)
	}
	runsc := filepath.Join(t.TempDir(), "runsc")
	if err := os.WriteFile(runsc, []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}
	backend := &runtimeBackend{
		root: t.TempDir(), runsc: runsc, nodeID: "node-a", stdin: strings.NewReader(""), stdout: io.Discard, stderr: io.Discard,
		distributedSource: &distributedSourceRuntime{
			peers:        map[string]*cluster.Client{"node-b": {BaseURL: server.URL, HTTP: server.Client()}},
			placements:   placements,
			transactions: transactions,
		},
	}
	if err := backend.cancelDistributedForkTargets([]string{id}); err != nil {
		t.Fatalf("a removal of a fork whose cancel its target refused: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	want := []string{"POST /cancel", "GET ", "POST /drain", "POST /independent"}
	if !slices.Equal(requests, want) {
		t.Errorf("the target was asked %q, want %q", requests, want)
	}
	if tx, err := transactions.Load(id); err == nil && tx.State != cluster.TransactionIndependent {
		t.Errorf("the fork whose cancel its target refused is %s", tx.State)
	}
}

// A publication of a remote fork whose target is gone, as a removal can take
// it, fails as gone, which fails the fork's transaction (see
// cluster.ErrTargetGone): its source tried the publication again until the
// fork gave up, two minutes on. A target that cannot be read is not gone.
func TestPublicationOfATargetGoneIsFinal(t *testing.T) {
	const id = "fork-0123456789abcdef0123456789abcdef"
	tx := &cluster.Transaction{Identity: cluster.ForkIdentity{TransactionID: id, TargetContainer: "family"}}
	r := &daemonTargetRuntime{backend: &runtimeBackend{dataRoot: t.TempDir(), root: t.TempDir()}}
	if err := r.Publish(context.Background(), tx, true); !errors.Is(err, cluster.ErrTargetGone) {
		t.Errorf("the publication of a target gone: %v", err)
	}
	root := t.TempDir()
	containerDir := filepath.Join(root, "containers", id)
	if err := os.MkdirAll(containerDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(containerDir, "container.json"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	r = &daemonTargetRuntime{backend: &runtimeBackend{dataRoot: root, root: t.TempDir()}}
	if err := r.Publish(context.Background(), tx, true); err == nil || errors.Is(err, cluster.ErrTargetGone) {
		t.Errorf("the publication of a target that cannot be read: %v", err)
	}
}

func TestDistributedTargetGone(t *testing.T) {
	for _, test := range []struct {
		err  error
		want bool
	}{
		{err: errors.New(`cluster peer: distributed fork transaction "fork-1" target branch is unavailable`), want: true},
		{err: errors.New("cluster peer: loading container: file does not exist"), want: true},
		{err: errors.New(`cluster peer: container "4f0c" does not exist`), want: true},
		{err: errors.New(`cluster peer: container "4f0c" does not exist: file does not exist`), want: true},
		{err: errors.New(`cluster peer: container "4f0c" is running`)},
		{err: errors.New(`cluster peer: branch "main" does not exist`)},
		{err: errors.New("distributed memory drain failed: remote page server: I/O error")},
		{err: errors.New("cluster peer: distributed memory drain is still in progress")},
	} {
		if got := distributedTargetGone(test.err); got != test.want {
			t.Errorf("distributedTargetGone(%q)=%t, want %t", test.err, got, test.want)
		}
	}
}

func TestDistributedDrainStepAdvanced(t *testing.T) {
	for _, test := range []struct {
		previous cluster.TransactionState
		current  cluster.TransactionState
		want     bool
	}{
		{cluster.TransactionPublished, cluster.TransactionDraining, true},
		{cluster.TransactionPublished, cluster.TransactionIndependent, true},
		{cluster.TransactionDraining, cluster.TransactionIndependent, true},
		{cluster.TransactionPublished, cluster.TransactionPublished, false},
		{cluster.TransactionDraining, cluster.TransactionDraining, false},
		{cluster.TransactionDraining, cluster.TransactionFailed, false},
	} {
		if got := distributedDrainStepAdvanced(test.previous, test.current); got != test.want {
			t.Errorf("distributedDrainStepAdvanced(%q, %q)=%t, want %t", test.previous, test.current, got, test.want)
		}
	}
}

func TestLocalNodeIncarnationPersistsForRootEpoch(t *testing.T) {
	root := t.TempDir()
	first, err := localNodeIncarnation(root, "node-a")
	if err != nil {
		t.Fatal(err)
	}
	second, err := localNodeIncarnation(root, "node-a")
	if err != nil {
		t.Fatal(err)
	}
	if first == "" || second != first {
		t.Fatalf("local incarnation changed across reopen: first=%q second=%q", first, second)
	}
	if _, err := localNodeIncarnation(root, "node-b"); err == nil {
		t.Fatal("local root accepted a different node identity")
	}
}

func TestCleanRetirementRotatesLocalNodeIncarnation(t *testing.T) {
	root := t.TempDir()
	first, err := localNodeIncarnation(root, "node-a")
	if err != nil {
		t.Fatal(err)
	}
	if err := removeLocalNodeIncarnation(root, "node-a", first); err != nil {
		t.Fatal(err)
	}
	second, err := localNodeIncarnation(root, "node-a")
	if err != nil {
		t.Fatal(err)
	}
	if second == first {
		t.Fatalf("cleanly retired incarnation was reused: %q", first)
	}
}

func TestLocalNodeIncarnationRejectsMalformedRecord(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "cluster", "node-incarnation.json")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"version":1,"node_id":"node-a","incarnation":"not-hex"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := localNodeIncarnation(root, "node-a"); err == nil {
		t.Fatal("malformed local incarnation was accepted")
	}
}

func TestDaemonRequestOptionsUseServerDefaults(t *testing.T) {
	server := &daemonServer{
		socket:                "/run/ttc/ttcd.sock",
		root:                  "/run/ttc/runsc",
		runsc:                 "/opt/ttc/bin/ttcd",
		dataRoot:              "/var/lib/ttc",
		runtimePlatform:       "kvm",
		unsafeNoHostIsolation: true,
		disableHostGSO:        true,
		noCPUIDFaulting:       true,
	}
	opts := server.optionsFromRequest()
	if got, want := opts.root, server.root; got != want {
		t.Errorf("root=%q, want %q", got, want)
	}
	if got, want := opts.runsc, server.runsc; got != want {
		t.Errorf("runsc=%q, want %q", got, want)
	}
	if got, want := opts.dataRoot, server.dataRoot; got != want {
		t.Errorf("data root=%q, want %q", got, want)
	}
	if got, want := opts.daemonSocket, server.socket; got != want {
		t.Errorf("daemon socket=%q, want %q", got, want)
	}
	if got, want := opts.runtimePlatform, "kvm"; got != want {
		t.Errorf("runtime platform=%q, want %q", got, want)
	}
	if !opts.unsafeNoHostIsolation {
		t.Error("unsafe-no-host-isolation daemon mode was not applied")
	}
	if !opts.disableHostGSO {
		t.Error("daemon host-GSO compatibility mode was not applied")
	}
	if !opts.disableSyscallPatching {
		t.Error("a cluster without CPUID faulting kept syscall patching")
	}
}

func TestDaemonRequestOptionsCannotOverrideServerRuntime(t *testing.T) {
	server := &daemonServer{
		root:     "/default/root",
		runsc:    "/default/ttcd",
		dataRoot: "/daemon/data",
	}
	opts := server.optionsFromRequest()
	if got, want := opts.root, server.root; got != want {
		t.Errorf("root=%q, want %q", got, want)
	}
	if got, want := opts.runsc, server.runsc; got != want {
		t.Errorf("runsc=%q, want %q", got, want)
	}
	if got, want := opts.dataRoot, server.dataRoot; got != want {
		t.Errorf("data root=%q, want daemon-owned %q", got, want)
	}
}

func TestHostKernelCompatibility(t *testing.T) {
	for _, test := range []struct {
		release        string
		version        hostKernelVersion
		disableHostGSO bool
		wantError      bool
	}{
		{release: "3.16.99", wantError: true},
		{release: "3.17", version: hostKernelVersion{major: 3, minor: 17}, disableHostGSO: true},
		{release: "3.17.0-custom", version: hostKernelVersion{major: 3, minor: 17}, disableHostGSO: true},
		{release: "4.14-legacy", version: hostKernelVersion{major: 4, minor: 14}, disableHostGSO: true},
		{release: "4.14.76-generic", version: hostKernelVersion{major: 4, minor: 14, patch: 76}, disableHostGSO: true},
		{release: "4.14.77-generic", version: hostKernelVersion{major: 4, minor: 14, patch: 77}},
		{release: "4.15.0", version: hostKernelVersion{major: 4, minor: 15}},
		{release: "6.8.0-60-generic", version: hostKernelVersion{major: 6, minor: 8}},
		{release: "", wantError: true},
		{release: "not-a-kernel", wantError: true},
		{release: "4", wantError: true},
		{release: "4.x", wantError: true},
	} {
		t.Run(test.release, func(t *testing.T) {
			compatibility, err := evaluateHostKernelCompatibility(test.release)
			if test.wantError {
				if err == nil {
					t.Fatalf("evaluateHostKernelCompatibility(%q) succeeded: %+v", test.release, compatibility)
				}
				return
			}
			if err != nil {
				t.Fatalf("evaluateHostKernelCompatibility(%q): %v", test.release, err)
			}
			if compatibility.version != test.version || compatibility.release != test.release || compatibility.disableHostGSO != test.disableHostGSO {
				t.Errorf("evaluateHostKernelCompatibility(%q)=%+v, want version=%+v disableHostGSO=%t", test.release, compatibility, test.version, test.disableHostGSO)
			}
		})
	}
}

func TestRuntimePlatformValidation(t *testing.T) {
	tests := []struct {
		value string
		want  string
		ok    bool
	}{
		{value: defaultRuntimePlatform, want: defaultRuntimePlatform, ok: true},
		{value: "ptrace"},
		{value: ""},
	}
	if testLinuxHost {
		tests = append(tests, struct {
			value string
			want  string
			ok    bool
		}{value: "KVM", want: "kvm", ok: true})
	}
	for _, test := range tests {
		got, err := normalizeRuntimePlatform(test.value)
		if test.ok {
			if err != nil || got != test.want {
				t.Errorf("normalizeRuntimePlatform(%q)=(%q, %v), want %q", test.value, got, err, test.want)
			}
		} else if err == nil {
			t.Errorf("normalizeRuntimePlatform(%q)=%q, want error", test.value, got)
		}
	}
}

func TestDaemonKVMPreflightFailure(t *testing.T) {
	if !testLinuxHost {
		t.Skip("KVM preflight is Linux-specific")
	}
	t.Setenv("TTC_ROOT", shortDaemonTestRoot(t))
	original := daemonPlatformPreflight
	defer func() { daemonPlatformPreflight = original }()
	var gotPlatform string
	daemonPlatformPreflight = func(platform string) error {
		gotPlatform = platform
		return errors.New("test KVM unavailable")
	}
	var stdout, stderr bytes.Buffer
	status := RunDaemon([]string{"--platform=kvm"}, &stdout, &stderr)
	if status != 1 || gotPlatform != "kvm" || !strings.Contains(stderr.String(), "test KVM unavailable") {
		t.Fatalf("KVM preflight: status=%d platform=%q stdout=%q stderr=%q", status, gotPlatform, stdout.String(), stderr.String())
	}
}

func TestDaemonRejectsUnsupportedRuntimePlatform(t *testing.T) {
	t.Setenv("TTC_ROOT", shortDaemonTestRoot(t))
	var stdout, stderr bytes.Buffer
	status := RunDaemon([]string{"--platform=ptrace"}, &stdout, &stderr)
	if status != 2 || stdout.Len() != 0 || !strings.Contains(stderr.String(), "unsupported runtime platform") {
		t.Fatalf("unsupported platform: status=%d stdout=%q stderr=%q", status, stdout.String(), stderr.String())
	}
}

// A graph handoff that found an inherited load not yet durable is reinstalled
// until it succeeds, but not more often than once an interval: each attempt
// starts a relay. Any other failure is final.
func TestGraphHandoffAwaitingAnInheritedLoadIsReinstalled(t *testing.T) {
	if !graphHandoffAwaitsInheritedLoad("inherited distributed memory load is not durable yet") {
		t.Error("a handoff awaiting an inherited load is not retried")
	}
	if graphHandoffAwaitsInheritedLoad("inherited distributed memory load failed before graph handoff: EIO") {
		t.Error("a handoff whose inherited load failed is retried")
	}
	r := &daemonTargetRuntime{backend: &runtimeBackend{dataRoot: t.TempDir()}}
	tx := &cluster.Transaction{
		Identity:     cluster.ForkIdentity{TransactionID: "fork-1", TargetContainer: "family"},
		GraphHandoff: &cluster.GraphHandoffDescriptor{GraphSnapshot: 1},
	}
	// The target is missing, so an attempt fails.
	if err := r.reinstallGraphHandoffEventually(context.Background(), tx); err == nil {
		t.Fatal("reinstalling the handoff of a missing target succeeded")
	}
	if err := r.reinstallGraphHandoffEventually(context.Background(), tx); err != nil {
		t.Fatalf("a handoff was reinstalled again within the interval: %v", err)
	}
	r.handoffReinstalls.Store(tx.Identity.TransactionID, time.Now().Add(-graphHandoffReinstallInterval))
	if err := r.reinstallGraphHandoffEventually(context.Background(), tx); err == nil {
		t.Fatal("a handoff was not reinstalled once the interval passed")
	}
}

// A remote fork's target dehydrated and rehydrated since its graph handoff
// names the image it was rehydrated from, and its runtime reads nothing
// through the handoff. A node's restart refreshed the handoff all the same:
// it recorded the handoff's origin over the image and switched what the
// runtime had yet to load to the origin's pages, and the node refused to
// start, "graph manifest offset 0x0 has no packed load range", on every
// restart after. No install of the handoff touches such a branch now, nor
// does the fork's release fence ask its runtime for the handoff; and a
// refresh that fails for a fork the handoff serves, or cannot locate the
// fork's branch, warns, and the node starts.
func TestGraphHandoffLeavesARehydratedForkBe(t *testing.T) {
	const fork = "fork-0123456789abcdef0123456789abcdef"
	f := newLostForkFixture(t, fork, false, "")
	graph := cluster.GraphHandoffDescriptor{
		GraphManifest: "handoffs/" + fork, GraphSnapshot: 6, GraphRootObjects: "0000000000000006-03-0000000000000001",
	}
	tx, err := f.transactions.BindGraphHandoff(fork, f.tx.Revision, graph, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	store := f.r.backend.containerStore()
	image := []string{"0000000000000007-03-0000000000000001"}
	if err := store.UpdateBranchMemoryGraph(fork, "copy", 7, graphMemoryRootNames("copy", 1), image, ""); err != nil {
		t.Fatal(err)
	}
	unchanged := func(when string) {
		t.Helper()
		_, branch, _, err := store.DistributedForkTargetBranch(fork, fork)
		if err != nil {
			t.Fatal(err)
		}
		if branch.SnapshotID != 7 || !slices.Equal(branch.MemoryRootObjects, image) || branch.DistributedGraphReferenceOperation != "" {
			t.Errorf("%s, the rehydrated fork's record names snapshot %d, roots %v, reference %q; want its image's",
				when, branch.SnapshotID, branch.MemoryRootObjects, branch.DistributedGraphReferenceOperation)
		}
		if commands, _ := os.ReadFile(f.commands); bytes.Contains(commands, []byte("distributed-handoff")) {
			t.Errorf("%s, the rehydrated fork's runtime was asked of the handoff: %s", when, commands)
		}
	}
	var stderr bytes.Buffer
	if err := refreshDistributedGraphHandoffsAtStartup(f.r, &stderr); err != nil || stderr.Len() != 0 {
		t.Fatalf("refreshing the handoffs at startup: %v, %q", err, stderr.String())
	}
	unchanged("refreshed at startup")
	if err := f.r.Handoff(context.Background(), tx, graph); err != nil {
		t.Fatalf("handing the rehydrated fork's memory off: %v", err)
	}
	unchanged("handed off")
	if err := f.r.MarkIndependent(context.Background(), tx); err != nil {
		t.Fatalf("the rehydrated fork's release fence: %v", err)
	}
	unchanged("released")

	// A fork the handoff serves, handed off or not yet, refreshes it; here
	// the handoff's manifest is missing, which fails the refresh.
	handedOff := func() error {
		return store.UpdateBranchMemoryGraph(fork, "copy", 6, graphMemoryRootNames("copy", 1),
			strings.Split(graph.GraphRootObjects, ","), graphHandoffReferenceOperation(fork, 6))
	}
	notYet := func() error {
		if err := store.UpdateBranchMemoryGraph(fork, "copy", 0, nil, nil, ""); err != nil {
			return err
		}
		return store.UpdateDistributedForkDependencies(fork, fork, 4096, 0)
	}
	for _, served := range []struct {
		name string
		set  func() error
	}{{"handed off", handedOff}, {"not yet handed off", notYet}} {
		if err := served.set(); err != nil {
			t.Fatal(err)
		}
		stderr.Reset()
		if err := refreshDistributedGraphHandoffsAtStartup(f.r, &stderr); err != nil {
			t.Fatalf("a failed refresh of a fork %s refused the node: %v", served.name, err)
		}
		if !strings.Contains(stderr.String(), `warning: refreshing the graph handoff of remote fork "`+fork+`"`) {
			t.Errorf("a failed refresh of a fork %s warned %q", served.name, stderr.String())
		}
	}

	// So does a refresh that cannot tell which branch of its target a fork is.
	const unlocatable = "fork-0123456789abcdef0123456789abcde0"
	g := newLostForkFixture(t, unlocatable, false, "")
	if _, err := g.transactions.BindGraphHandoff(unlocatable, g.tx.Revision, cluster.GraphHandoffDescriptor{
		GraphManifest: "handoffs/" + unlocatable, GraphSnapshot: 6, GraphRootObjects: graph.GraphRootObjects,
	}, time.Now()); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(g.root, "containers", unlocatable, "container.json")
	encoded, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var info ttcbundle.ContainerInfo
	if err := json.Unmarshal(encoded, &info); err != nil {
		t.Fatal(err)
	}
	info.Branches[0].DistributedForkTransactionID = ""
	info.Branches = append(info.Branches, ttcbundle.BranchInfo{ID: "other", NodeID: "node-b", State: "running"})
	if err := writeCurrentBundleFixture(path, info); err != nil {
		t.Fatal(err)
	}
	stderr.Reset()
	if err := refreshDistributedGraphHandoffsAtStartup(g.r, &stderr); err != nil {
		t.Fatalf("a refresh that cannot locate a fork's target refused the node: %v", err)
	}
	if !strings.Contains(stderr.String(), `warning: locating the target of remote fork "`+unlocatable+`"`) {
		t.Errorf("a refresh that cannot locate a fork's target warned %q", stderr.String())
	}
}

// A start that deferred the retain of the roots of a remote fork's graph
// handoff, no node coordinating the shared GC, leaves the fork's handoff as it
// is: its refresh retains the roots again, and waited 45 s for a coordinator,
// which the node could not be until it was ready, a fork at a time. Once a
// node coordinates, the refresh is made.
func TestGraphHandoffRefreshLeavesADeferredRetain(t *testing.T) {
	const fork = "fork-0123456789abcdef0123456789abcdef"
	f := newLostForkFixture(t, fork, false, "")
	graph := cluster.GraphHandoffDescriptor{
		GraphManifest: "handoffs/" + fork, GraphSnapshot: 6, GraphRootObjects: "0000000000000006-03-0000000000000001",
	}
	if _, err := f.transactions.BindGraphHandoff(fork, f.tx.Revision, graph, time.Now()); err != nil {
		t.Fatal(err)
	}
	operation := graphHandoffReferenceOperation(fork, 6)
	if err := f.r.backend.containerStore().UpdateBranchMemoryGraph(fork, "copy", 6, graphMemoryRootNames("copy", 1),
		strings.Split(graph.GraphRootObjects, ","), operation); err != nil {
		t.Fatal(err)
	}
	// A crash interrupted the retain of the handoff's roots.
	path, err := graphReferenceIntentPath(f.root, operation)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	intent := graphReferenceIntent{
		Version: graphReferenceIntentVersion, Transaction: fork, Operation: operation, Purpose: graphReferencePurposeBranch,
		Container: fork, Branch: "copy", State: "retaining", CreatedAt: time.Now().UTC(),
		Groups: []graphReferenceGroup{{Origin: 6, Roots: []cluster.SnapshotRootBinding{{Slot: 0, Object: graph.GraphRootObjects}}}},
	}
	if err := writeDurableJSON(path, &intent); err != nil {
		t.Fatal(err)
	}
	refresh := func() string {
		t.Helper()
		var stderr bytes.Buffer
		started := time.Now()
		if err := refreshDistributedGraphHandoffsAtStartup(f.r, &stderr); err != nil {
			t.Fatalf("refreshing the handoffs at startup: %v", err)
		}
		if elapsed := time.Since(started); elapsed > 10*time.Second {
			t.Fatalf("the refresh took %v", elapsed)
		}
		return stderr.String()
	}
	deferred := `warning: the graph handoff of remote fork "` + fork + `" waits for its roots' retain`
	if log := refresh(); !strings.Contains(log, deferred) {
		t.Fatalf("no node coordinating, the refresh warned %q, want %q", log, deferred)
	}
	if commands, _ := os.ReadFile(f.commands); bytes.Contains(commands, []byte("distributed-handoff")) {
		t.Fatalf("the fork's runtime was asked of the handoff: %s", commands)
	}
	// A retain that finished needs no coordinator: the refresh is made, and
	// fails here, the handoff's origin unknown to the authority.
	made := `warning: refreshing the graph handoff of remote fork "` + fork + `"`
	retained := intent
	retained.State = "active"
	retained.Groups = []graphReferenceGroup{intent.Groups[0]}
	retained.Groups[0].Retained = true
	if err := writeDurableJSON(path, &retained); err != nil {
		t.Fatal(err)
	}
	if log := refresh(); strings.Contains(log, deferred) || !strings.Contains(log, made) {
		t.Fatalf("its retain finished, the refresh warned %q, want it made", log)
	}
	// A node coordinates: the refresh of a retain left is made.
	if err := writeDurableJSON(path, &intent); err != nil {
		t.Fatal(err)
	}
	if _, err := f.authority.AcquireSharedGCLease("node-b", f.r.incarnation, 15*time.Second); err != nil {
		t.Fatal(err)
	}
	if log := refresh(); strings.Contains(log, deferred) || !strings.Contains(log, made) {
		t.Fatalf("a node coordinating, the refresh warned %q, want it made", log)
	}
}

func TestDaemonRootMustBeOnALocalFilesystem(t *testing.T) {
	original := daemonStatfs
	t.Cleanup(func() { daemonStatfs = original })
	root := filepath.Join(t.TempDir(), "not", "yet", "made")
	for _, test := range []struct {
		name    string
		statfs  func(*unix.Statfs_t)
		allow   bool
		wantErr string
		wantFS  bool
	}{
		{name: "local", statfs: setTestLocalStatfs},
		{name: "NFS", statfs: setTestNFSStatfs, wantErr: "network filesystem"},
		{name: "Lustre", statfs: setTestLustreStatfs, wantErr: "network filesystem"},
		{name: "allowed NFS", statfs: setTestNFSStatfs, allow: true, wantFS: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var checked []string
			daemonStatfs = func(path string, statfs *unix.Statfs_t) error {
				checked = append(checked, path)
				if _, err := os.Stat(path); err != nil {
					return unix.ENOENT
				}
				*statfs = unix.Statfs_t{}
				test.statfs(statfs)
				return nil
			}
			name, err := checkDaemonRootFilesystem("TTC_ROOT", root, test.allow)
			if test.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantErr) || !strings.Contains(err.Error(), "--allow-network-filesystem-root") {
					t.Fatalf("checkDaemonRootFilesystem = %q, %v; want an error containing %q", name, err, test.wantErr)
				}
				return
			}
			if err != nil || (name != "") != test.wantFS {
				t.Fatalf("checkDaemonRootFilesystem = %q, %v", name, err)
			}
			// A root not yet made is on the filesystem of its nearest ancestor.
			if last := checked[len(checked)-1]; last != filepath.Dir(filepath.Dir(filepath.Dir(root))) {
				t.Errorf("checked %q last, want the root's nearest existing ancestor", checked)
			}
		})
	}
}

func TestDaemonRootMustFitUnixSocketPaths(t *testing.T) {
	short := newDaemonLayout("/ttc")
	if err := checkDaemonSocketPaths(short); err != nil {
		t.Fatalf("checkDaemonSocketPaths(%q): %v", short.root, err)
	}
	long := newDaemonLayout("/" + strings.Repeat("r", daemonUnixPathMax))
	if err := checkDaemonSocketPaths(long); err == nil || !strings.Contains(err.Error(), "too long") {
		t.Fatalf("checkDaemonSocketPaths(%d-byte root) = %v, want an error", len(long.root), err)
	}
	// The longest root admitted still fits every socket.
	longest := newDaemonLayout("/" + strings.Repeat("r", daemonUnixPathMax-len("/run/")-daemonRunNameMax-2))
	if err := checkDaemonSocketPaths(longest); err != nil {
		t.Fatalf("checkDaemonSocketPaths(%d-byte root): %v", len(longest.root), err)
	}
	if got := len(filepath.Join(longest.run, daemonRunSocketName("f", "any console directory"))); got >= daemonUnixPathMax {
		t.Fatalf("socket path of %d bytes in an admitted root", got)
	}
}

func TestControlOnlyDaemonLayoutHasNoRuntimeRoot(t *testing.T) {
	// prepareDaemonLayout sets both for the processes the daemon starts.
	t.Setenv("TMPDIR", os.Getenv("TMPDIR"))
	t.Setenv(daemonRunDirEnv, os.Getenv(daemonRunDirEnv))
	layout := newDaemonLayout(shortDaemonTestRoot(t))
	if err := prepareDaemonLayout(layout, ""); err != nil {
		t.Fatalf("prepareDaemonLayout without a runtime root: %v", err)
	}
	for _, dir := range []string{layout.run, layout.tmp} {
		if info, err := os.Stat(dir); err != nil || !info.IsDir() {
			t.Errorf("stat %q: %v", dir, err)
		}
	}
}

func TestControlOnlyDaemonRootMustFitItsHoldersSockets(t *testing.T) {
	// A gateway's root that fits its own sockets, but not those of its
	// control holder, whose root is in it.
	root := "/" + strings.Repeat("r", daemonUnixPathMax-len("/run/")-daemonRunNameMax-2)
	if err := checkDaemonSocketPaths(newDaemonLayout(root)); err != nil {
		t.Fatalf("checkDaemonSocketPaths(%d-byte root): %v", len(root), err)
	}
	t.Setenv("TTC_ROOT", shortDaemonTestRoot(t))
	t.Setenv("TTC_LOCAL_ROOT", root)
	var stdout, stderr bytes.Buffer
	if status := RunDaemon([]string{"--control-only"}, &stdout, &stderr); status != 2 || !strings.Contains(stderr.String(), "too long") {
		t.Fatalf("control-only daemon whose holder's sockets do not fit: status=%d stderr=%q", status, stderr.String())
	}
}

func TestDaemonSocketIsItsRoots(t *testing.T) {
	root := shortDaemonTestRoot(t)
	t.Setenv("TTC_ROOT", root)
	t.Setenv("TTC_LOCAL_ROOT", "")
	var stdout, stderr bytes.Buffer
	status := RunDaemon([]string{"--socket", filepath.Join(t.TempDir(), "ttcd.sock")}, &stdout, &stderr)
	if status != 2 || !strings.Contains(stderr.String(), "is not the socket of the daemon's root") {
		t.Fatalf("socket outside the root: status=%d stderr=%q", status, stderr.String())
	}
	if got, want := daemonSocketFromEnvironment(), filepath.Join(root, "ttcd.sock"); got != want {
		t.Fatalf("daemonSocketFromEnvironment() = %q, want %q", got, want)
	}
}

func TestDaemonRefusesNetworkRootUnlessAllowed(t *testing.T) {
	t.Setenv("TTC_ROOT", shortDaemonTestRoot(t))
	t.Setenv("TTC_LOCAL_ROOT", "")
	originalStatfs, originalPreflight := daemonStatfs, daemonPlatformPreflight
	t.Cleanup(func() { daemonStatfs, daemonPlatformPreflight = originalStatfs, originalPreflight })
	daemonStatfs = func(_ string, statfs *unix.Statfs_t) error {
		setTestNFSStatfs(statfs)
		return nil
	}
	daemonPlatformPreflight = func(string) error { return errors.New("fixture stops startup after the root checks") }
	var stdout, stderr bytes.Buffer
	if status := RunDaemon(nil, &stdout, &stderr); status != 1 || !strings.Contains(stderr.String(), "network filesystem") {
		t.Fatalf("network root: status=%d stderr=%q", status, stderr.String())
	}
	stderr.Reset()
	status := RunDaemon([]string{"--allow-network-filesystem-root"}, &stdout, &stderr)
	if status != 1 || !strings.Contains(stderr.String(), "warning") || !strings.Contains(stderr.String(), "fixture stops startup") {
		t.Fatalf("allowed network root: status=%d stderr=%q", status, stderr.String())
	}
}

func TestSweepDaemonFilesAfterRestartOfTheHost(t *testing.T) {
	originalBoot := hostBootID
	t.Cleanup(func() { hostBootID = originalBoot })
	hostBootID = func() (string, error) { return "this-boot", nil }
	layout := newDaemonLayout(shortDaemonTestRoot(t))
	runtimeRoot := filepath.Join(layout.root, "runtime", "runsc")
	for _, dir := range []string{layout.run, layout.tmp, filepath.Join(runtimeRoot, transientBundleDirName, ".branch-start-1")} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	files := map[string]string{
		filepath.Join(layout.run, daemonBootName):       "an-earlier-boot\n",
		filepath.Join(layout.run, "c0123.sock"):         "",
		filepath.Join(layout.tmp, "leftover"):           "",
		filepath.Join(runtimeRoot, "a_sandbox:a.state"): `{"id":"a","sandbox":{"pid":1}}`,
		filepath.Join(runtimeRoot, "a_sandbox:a.lock"):  "",
		filepath.Join(runtimeRoot, "sentry-panic.log"):  "kept",
	}
	for path, data := range files {
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	sweepDaemonFiles(layout, runtimeRoot, func(id string) error {
		t.Errorf("deleted sandbox %q of an earlier boot through runsc, whose PIDs may be others' now", id)
		return nil
	}, nil)
	for path := range files {
		_, err := os.Stat(path)
		switch filepath.Base(path) {
		case daemonBootName, "sentry-panic.log":
			if err != nil {
				t.Errorf("%s: %v, want it kept", path, err)
			}
		default:
			if !errors.Is(err, os.ErrNotExist) {
				t.Errorf("%s: %v, want it removed", path, err)
			}
		}
	}
	if data, _ := os.ReadFile(filepath.Join(layout.run, daemonBootName)); string(data) != "this-boot\n" {
		t.Errorf("recorded boot %q, want this one", data)
	}
	if _, err := os.Stat(filepath.Join(runtimeRoot, transientBundleDirName)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("transient bundles of an earlier boot: %v, want them removed", err)
	}
}

func TestSweepDaemonFilesRemovesWhatServesNoProcess(t *testing.T) {
	originalBoot := hostBootID
	t.Cleanup(func() { hostBootID = originalBoot })
	hostBootID = func() (string, error) { return "this-boot", nil }
	layout := newDaemonLayout(shortDaemonTestRoot(t))
	runtimeRoot := filepath.Join(layout.root, "runtime", "runsc")
	for _, dir := range []string{layout.run, layout.tmp, runtimeRoot} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(layout.run, daemonBootName), []byte("this-boot\n"), 0600); err != nil {
		t.Fatal(err)
	}
	live, err := net.Listen("unix", filepath.Join(layout.run, "flive.sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close()
	dead, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(layout.run, "cdead.sock"), Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	dead.SetUnlinkOnClose(false)
	dead.Close()
	// A reaped child's PID names no process.
	child := exec.Command("true")
	if err := child.Run(); err != nil {
		t.Fatal(err)
	}
	// A bootstrap's Sentry runs, paused for a start no daemon runs any more.
	states := map[string]int{"gone": child.Process.Pid, "alive": os.Getpid(), bootstrapRuntimePrefix + "1": os.Getpid()}
	for id, pid := range states {
		state := fmt.Sprintf(`{"id":%q,"sandbox":{"pid":%d}}`, id, pid)
		if err := os.WriteFile(filepath.Join(runtimeRoot, id+"_sandbox:"+id+".state"), []byte(state), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(runtimeRoot, id+"_sandbox:"+id+".lock"), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(runtimeRoot, "deleted_sandbox:deleted.lock"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	old, recent := filepath.Join(layout.tmp, "old"), filepath.Join(layout.tmp, "recent")
	for _, path := range []string{old, recent} {
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	bundles := filepath.Join(runtimeRoot, transientBundleDirName)
	oldBundle, recentBundle := filepath.Join(bundles, ".branch-start-old"), filepath.Join(bundles, ".branch-start-recent")
	for _, dir := range []string{oldBundle, recentBundle} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "config.json"), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	long := time.Now().Add(-2 * daemonTmpStaleAge)
	for _, path := range []string{old, oldBundle} {
		if err := os.Chtimes(path, long, long); err != nil {
			t.Fatal(err)
		}
	}
	var deleted []string
	sweepDaemonFiles(layout, runtimeRoot, func(id string) error {
		deleted = append(deleted, id)
		return nil
	}, nil)
	if want := []string{"gone", bootstrapRuntimePrefix + "1"}; !reflect.DeepEqual(deleted, want) {
		t.Errorf("deleted sandboxes %q, want %q: the one whose Sentry is gone and the bootstrap", deleted, want)
	}
	for path, want := range map[string]bool{
		filepath.Join(layout.run, "flive.sock"):                    true,
		filepath.Join(layout.run, "cdead.sock"):                    false,
		filepath.Join(runtimeRoot, "alive_sandbox:alive.lock"):     true,
		filepath.Join(runtimeRoot, "deleted_sandbox:deleted.lock"): false,
		old:          false,
		recent:       true,
		oldBundle:    false,
		recentBundle: true,
	} {
		if _, err := os.Stat(path); (err == nil) != want {
			t.Errorf("%s: stat error %v, want kept=%t", path, err, want)
		}
	}
}

// startSandboxProcess starts a process named name whose arguments end with
// root's --root flag and then id, as those of a Sentry of sandbox id do, and
// returns it with a channel that its exit closes.
func startSandboxProcess(t *testing.T, name, root, id string) (*exec.Cmd, <-chan struct{}) {
	t.Helper()
	shell, err := exec.LookPath("sh")
	if err != nil {
		t.Skipf("no shell: %v", err)
	}
	command := &exec.Cmd{Path: shell, Args: []string{name, "-c", "read line", "--root=" + root, id}}
	stdin, err := command.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() {
		_ = command.Wait()
		close(exited)
	}()
	t.Cleanup(func() {
		_ = command.Process.Kill()
		_ = stdin.Close()
		<-exited
	})
	return command, exited
}

// A node whose lease lapsed while a start ran its bootstrap restarted, its
// Sentries stopped, and its startup sweep deleted the bootstrap: runsc delete
// waited for the sandbox's lock, which the start, left running by the
// node's earlier image, held while it waited for the stopped Sentry. The node
// never served again, and the cluster, whose authority it held, waited for it.
func TestSweepKillsTheSentryOfAnInterruptedStartsBootstrapFirst(t *testing.T) {
	if !testLinuxHost {
		t.Skip("a lease fence stops the Sentries of Linux hosts")
	}
	originalBoot := hostBootID
	t.Cleanup(func() { hostBootID = originalBoot })
	hostBootID = func() (string, error) { return "this-boot", nil }
	layout := newDaemonLayout(shortDaemonTestRoot(t))
	runtimeRoot := filepath.Join(layout.root, "runtime", "runsc")
	for _, dir := range []string{layout.run, layout.tmp, runtimeRoot} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(layout.run, daemonBootName), []byte("this-boot\n"), 0600); err != nil {
		t.Fatal(err)
	}
	lockPath := func(id string) string {
		return filepath.Join(runtimeRoot, id+"_sandbox:"+id+".lock")
	}
	writeState := func(id string, pid int, identity uint64) {
		state := fmt.Sprintf(`{"id":%q,"sandbox":{"pid":%d,"pidIdentity":%d}}`, id, pid, identity)
		if err := os.WriteFile(filepath.Join(runtimeRoot, id+"_sandbox:"+id+".state"), []byte(state), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(lockPath(id), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	// The bootstrap of the interrupted start: its Sentry is stopped, and the
	// start holds the sandbox's lock until the Sentry ends.
	stopped := bootstrapRuntimePrefix + "1"
	sentry, sentryExited := startSandboxProcess(t, "ttc-sentry[f@family]", runtimeRoot, stopped)
	identity, err := specutils.ProcessIdentity(sentry.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(sentry.Process.Pid, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	writeState(stopped, sentry.Process.Pid, identity)
	start, err := os.Open(lockPath(stopped))
	if err != nil {
		t.Fatal(err)
	}
	defer start.Close()
	if err := syscall.Flock(int(start.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	go func() {
		<-sentryExited
		_ = start.Close()
	}()
	// The states of other bootstraps name processes that are not their
	// Sentries, which the sweep leaves alone: a Sentry of another sandbox,
	// one of another runtime root, a runsc command for the bootstrap, and,
	// on hosts with process identities, one of a PID that another process
	// took.
	others := map[string]<-chan struct{}{}
	for i, process := range []struct{ name, root, id string }{
		{"ttc-sentry[g@family]", runtimeRoot, "family"},
		{"ttc-sentry[h@family]", filepath.Join(layout.root, "other"), bootstrapRuntimePrefix + "3"},
		{"runsc", runtimeRoot, bootstrapRuntimePrefix + "4"},
		{"ttc-sentry[i@family]", runtimeRoot, bootstrapRuntimePrefix + "5"},
	} {
		id := fmt.Sprintf("%s%d", bootstrapRuntimePrefix, i+2)
		recorded := uint64(0)
		if i == 3 {
			if identity == 0 {
				continue
			}
			recorded = identity
		}
		command, exited := startSandboxProcess(t, process.name, process.root, process.id)
		writeState(id, command.Process.Pid, recorded)
		others[id] = exited
	}
	deleted := map[string]bool{}
	var warnings bytes.Buffer
	sweepDaemonFiles(layout, runtimeRoot, func(id string) error {
		// runsc delete waits for the sandbox's lock; this, a while.
		lock, err := os.Open(lockPath(id))
		if err != nil {
			return err
		}
		defer lock.Close()
		deadline := time.Now().Add(3 * time.Second)
		for syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
			if time.Now().After(deadline) {
				return fmt.Errorf("the lock of %s is held", id)
			}
			time.Sleep(10 * time.Millisecond)
		}
		deleted[id] = true
		return nil
	}, &warnings)
	if !deleted[stopped] {
		t.Errorf("the bootstrap of the interrupted start was not deleted: its deletion waited for the start, which waited for its stopped Sentry; warnings: %s", warnings.String())
	}
	select {
	case <-sentryExited:
		if status, ok := sentry.ProcessState.Sys().(syscall.WaitStatus); !ok || status.Signal() != syscall.SIGKILL {
			t.Errorf("the bootstrap's Sentry ended with %v, want killed", sentry.ProcessState)
		}
	case <-time.After(5 * time.Second):
		t.Error("the bootstrap's stopped Sentry still runs")
	}
	for id, exited := range others {
		select {
		case <-exited:
			t.Errorf("the sweep killed the process that the state of %s names, which is not its Sentry", id)
		case <-time.After(200 * time.Millisecond):
		}
		if !deleted[id] {
			t.Errorf("the bootstrap %s was not deleted; warnings: %s", id, warnings.String())
		}
	}
}

func TestDaemonRejectsUnsupportedHostKernel(t *testing.T) {
	if !testLinuxHost {
		t.Skip("Linux host-kernel compatibility is Linux-specific")
	}
	original := daemonKernelRelease
	defer func() {
		daemonKernelRelease = original
	}()
	daemonKernelRelease = func() (string, error) {
		return "3.16.99-legacy", nil
	}

	root := shortDaemonTestRoot(t)
	t.Setenv("TTC_ROOT", root)
	socket := filepath.Join(root, "ttcd.sock")
	var stdout, stderr bytes.Buffer
	status := RunDaemon([]string{
		"--unsafe-no-host-isolation",
	}, &stdout, &stderr)
	if status != 1 || stdout.Len() != 0 || !strings.Contains(stderr.String(), "requires Linux 3.17 or newer") {
		t.Fatalf("unsupported kernel: status=%d stdout=%q stderr=%q", status, stdout.String(), stderr.String())
	}
	if _, err := os.Stat(socket); !os.IsNotExist(err) {
		t.Fatalf("unsupported kernel created daemon socket: %v", err)
	}
}

func TestDaemonWarnsWhenHostGSOMustBeDisabled(t *testing.T) {
	if !testLinuxHost {
		t.Skip("Linux host-GSO fallback is Linux-specific")
	}
	original := daemonKernelRelease
	originalProbe := createDaemonRootlessProbe
	originalEUID := daemonEffectiveUID
	defer func() {
		daemonKernelRelease = original
		createDaemonRootlessProbe = originalProbe
		daemonEffectiveUID = originalEUID
	}()
	daemonKernelRelease = func() (string, error) {
		return "4.14.76-legacy", nil
	}
	daemonEffectiveUID = func() int { return 1000 }
	createDaemonRootlessProbe = func() error { return errors.New("fixture stops startup after kernel warning") }

	dataRoot := shortDaemonTestRoot(t)
	t.Setenv("TTC_ROOT", dataRoot)
	var stdout, stderr bytes.Buffer
	status := RunDaemon(nil, &stdout, &stderr)
	if status != 1 || stdout.Len() != 0 {
		t.Fatalf("old kernel startup fixture: status=%d stdout=%q stderr=%q", status, stdout.String(), stderr.String())
	}
	if diagnostic := stderr.String(); !strings.Contains(diagnostic, "disabling host GSO") || !strings.Contains(diagnostic, "large payloads") {
		t.Fatalf("old kernel startup diagnostic=%q", diagnostic)
	}
}

// ttcd killed but not yet gone accepted a start's ping, which its exit reset:
// the start failed, "checking running daemon: ... connection reset by peer".
// It waits for such a daemon to be gone, to start another.
func TestDaemonStartWaitsOutAnExitingDaemon(t *testing.T) {
	socket := shortDaemonTestSocket(t)
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	// The listener accepts nothing: its close resets the connections it
	// queued, as an exiting daemon's does, and removes its socket.
	go func() {
		time.Sleep(200 * time.Millisecond)
		listener.Close()
	}()
	if running, status, err := pingRunningDaemon(socket, io.Discard); running || status != 0 || err != nil {
		t.Fatalf("pingRunningDaemon = %t, %d, %v; want no daemon", running, status, err)
	}
}

// ttcd waiting for its cluster, as a node whose sandboxes a fence stopped
// waits for as long as the cluster is away, listened on its socket and
// answered nothing: every command hung, ttc ps and ttc daemon status too. It
// answers that it waits, and why, and leaves the socket to its own server
// once it no longer waits.
func TestADaemonWaitingForItsClusterAnswersWhy(t *testing.T) {
	socket := shortDaemonTestSocket(t)
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	waiting := &clusterWaitResponder{listener: listener, fenced: true}
	waiting.waiting(errors.New("the shared root is full"))
	var stderr bytes.Buffer
	if running, status, err := pingRunningDaemon(socket, &stderr); !running || status != 1 || err != nil {
		t.Fatalf("pingRunningDaemon = %t, %d, %v; want a refusal", running, status, err)
	}
	if want := "ttcd: waiting for the cluster, with this node's sandboxes stopped: the shared root is full\n"; stderr.String() != want {
		t.Fatalf("the waiting daemon answered %q, want %q", stderr.String(), want)
	}
	waiting.waiting(errors.New("the authority does not answer"))
	stderr.Reset()
	if running, status, err := pingRunningDaemon(socket, &stderr); !running || status != 1 || err != nil || !strings.Contains(stderr.String(), ": the authority does not answer\n") {
		t.Fatalf("pingRunningDaemon = %t, %d, %v, %q; want the latest reason", running, status, err, stderr.String())
	}
	waiting.stop()
	// The daemon's own server answers from now on.
	served := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			// The close resets the ping's connection, which then fails.
			listener.Close()
			served <- err
			return
		}
		defer conn.Close()
		if _, _, _, err := readDaemonRequestHeader(conn); err != nil {
			served <- err
			return
		}
		var writeMu sync.Mutex
		served <- writeDaemonStatus(conn, &writeMu, 0)
	}()
	stderr.Reset()
	if running, status, err := pingRunningDaemon(socket, &stderr); !running || status != 0 || err != nil {
		t.Fatalf("pingRunningDaemon once registered = %t, %d, %v, %q; want an answer", running, status, err, stderr.String())
	}
	if err := <-served; err != nil {
		t.Fatal(err)
	}
	// A node that is not fenced waits without its sandboxes stopped.
	other := shortDaemonTestSocket(t)
	unfenced, err := net.Listen("unix", other)
	if err != nil {
		t.Fatal(err)
	}
	defer unfenced.Close()
	waiting = &clusterWaitResponder{listener: unfenced}
	waiting.waiting(errors.New("the shared root is full"))
	defer waiting.stop()
	stderr.Reset()
	if _, _, err := pingRunningDaemon(other, &stderr); err != nil || stderr.String() != "ttcd: waiting for the cluster: the shared root is full\n" {
		t.Fatalf("an unfenced waiting daemon answered %q, %v", stderr.String(), err)
	}
}

// failingRegistrations is a node directory whose first registrations fail.
type failingRegistrations struct {
	cluster.NodeCatalog
	failures int
}

func (n *failingRegistrations) Register(record cluster.NodeRecord, _ time.Time, _ time.Duration) (*cluster.NodeRecord, error) {
	if n.failures > 0 {
		n.failures--
		return nil, fmt.Errorf("the shared root is full (%d more)", n.failures)
	}
	return &record, nil
}

// A daemon's registration that fails says it waits only once it has failed
// for clusterWaitAnswer, so that a start's brief wait answers its clients
// as before, once it registers; a longer one tells each why.
func TestARegistrationThatKeepsFailingSaysWhy(t *testing.T) {
	answer := clusterWaitAnswer
	t.Cleanup(func() { clusterWaitAnswer = answer })
	var reasons []string
	waiting := func(err error) { reasons = append(reasons, err.Error()) }
	record := cluster.NodeRecord{NodeID: "n1"}
	clusterWaitAnswer = time.Hour
	if registered, err := registerClusterNodeWithRetry(&failingRegistrations{failures: 2}, record, time.Second, true, io.Discard, waiting); err != nil || registered.NodeID != "n1" || len(reasons) != 0 {
		t.Fatalf("a brief wait = %v, %v, said %q; want no answer", registered, err, reasons)
	}
	clusterWaitAnswer = 0
	if registered, err := registerClusterNodeWithRetry(&failingRegistrations{failures: 3}, record, time.Second, true, io.Discard, waiting); err != nil || registered.NodeID != "n1" {
		t.Fatalf("registerClusterNodeWithRetry = %v, %v", registered, err)
	}
	if want := []string{"the shared root is full (2 more)", "the shared root is full (1 more)", "the shared root is full (0 more)"}; !reflect.DeepEqual(reasons, want) {
		t.Fatalf("a long wait said %q, want %q", reasons, want)
	}
}

// retiredRegistrations is a node directory that refuses every registration,
// as the authority refuses an incarnation that the cluster gave up.
type retiredRegistrations struct {
	cluster.NodeCatalog
	attempts int
}

func (n *retiredRegistrations) Register(cluster.NodeRecord, time.Time, time.Duration) (*cluster.NodeRecord, error) {
	n.attempts++
	return nil, fmt.Errorf("cluster peer: %s", cluster.RetiredIncarnation)
}

// A node that the cluster gave up while it was away is dead, however long its
// daemon waits: the registration ends at once, for the daemon to reset the
// node and join as a new incarnation, even for a node whose fenced sandboxes
// would otherwise have it wait for as long as the cluster is away.
func TestARegistrationOfAGivenUpNodeEndsAtOnce(t *testing.T) {
	directory := &retiredRegistrations{}
	_, err := registerClusterNodeWithRetry(directory, cluster.NodeRecord{NodeID: "n1"}, time.Second, true, io.Discard, nil)
	if !errors.Is(err, errNodeIncarnationRetired) || directory.attempts != 1 {
		t.Fatalf("registerClusterNodeWithRetry = %v after %d attempts; want %v after 1", err, directory.attempts, errNodeIncarnationRetired)
	}
}

// A node whose sandboxes a fence stopped waits to join its cluster's
// authority before its daemon listens, for as long as the cluster is away:
// its clients were told that ttcd was not running, and to start it, which
// the daemon running refused. Once it has waited for clusterWaitAnswer, it
// answers them why, over an earlier daemon's socket, and leaves no socket
// for its own server to find.
func TestADaemonWaitingToJoinItsClusterAnswersWhy(t *testing.T) {
	answer := clusterWaitAnswer
	t.Cleanup(func() { clusterWaitAnswer = answer })
	socket := shortDaemonTestSocket(t)
	stale, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	stale.(*net.UnixListener).SetUnlinkOnClose(false)
	stale.Close()
	// A wait shorter than clusterWaitAnswer answers no one.
	clusterWaitAnswer = time.Hour
	brief := &clusterJoinAnswer{socket: socket}
	brief.waiting(errors.New("joining the cluster authority, which has not answered yet"))
	time.Sleep(100 * time.Millisecond)
	if running, _, err := pingRunningDaemon(socket, io.Discard); running || err != nil {
		t.Fatalf("a brief wait answered: %t, %v", running, err)
	}
	brief.stop()
	clusterWaitAnswer = 0
	joining := &clusterJoinAnswer{socket: socket}
	joining.waiting(errors.New("joining the cluster authority, which has not answered yet"))
	defer joining.stop()
	var stderr bytes.Buffer
	for deadline := time.Now().Add(10 * time.Second); ; {
		stderr.Reset()
		running, status, err := pingRunningDaemon(socket, &stderr)
		if err != nil {
			t.Fatal(err)
		}
		if running {
			if status != 1 {
				t.Fatalf("the waiting daemon answered status %d, %q", status, stderr.String())
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the waiting daemon never answered")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if want := "ttcd: waiting for the cluster, with this node's sandboxes stopped: joining the cluster authority, which has not answered yet\n"; stderr.String() != want {
		t.Fatalf("the waiting daemon answered %q, want %q", stderr.String(), want)
	}
	joining.waiting(errors.New("joining the cluster authority, node n1: context deadline exceeded"))
	stderr.Reset()
	if _, status, err := pingRunningDaemon(socket, &stderr); status != 1 || err != nil || !strings.HasSuffix(stderr.String(), ": joining the cluster authority, node n1: context deadline exceeded\n") {
		t.Fatalf("pingRunningDaemon = %d, %v, %q; want the latest reason", status, err, stderr.String())
	}
	joining.stop()
	if _, err := os.Lstat(socket); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the wait left its socket: %v", err)
	}
	joining.waiting(errors.New("joining the cluster authority, node n1: connection refused"))
	if running, _, err := pingRunningDaemon(socket, io.Discard); running || err != nil {
		t.Fatalf("pingRunningDaemon after the wait = %t, %v; want no daemon", running, err)
	}
}

// A daemon that restarts after a fence, or for its cluster's new authority,
// closed its socket as it stopped serving: through its shutdown, which can
// wait on the cluster (15 s in encl5.sh), its clients were told that ttcd
// was not running, and to start it. It answers why at once, until it ends.
func TestARestartingDaemonAnswersWhyAtOnce(t *testing.T) {
	answer := clusterWaitAnswer
	t.Cleanup(func() { clusterWaitAnswer = answer })
	clusterWaitAnswer = time.Hour
	socket := shortDaemonTestSocket(t)
	restarting := &clusterJoinAnswer{socket: socket}
	restarting.answerNow(errors.New("the node's execution lease ran out, and ttcd restarts"), true)
	defer restarting.stop()
	var stderr bytes.Buffer
	if running, status, err := pingRunningDaemon(socket, &stderr); !running || status != 1 || err != nil {
		t.Fatalf("pingRunningDaemon = %t, %d, %v, %q; want a refusal", running, status, err, stderr.String())
	}
	if want := "ttcd: waiting for the cluster, with this node's sandboxes stopped: the node's execution lease ran out, and ttcd restarts\n"; stderr.String() != want {
		t.Fatalf("the restarting daemon answered %q, want %q", stderr.String(), want)
	}
	restarting.answerNow(errors.New("the cluster's authority changed hands, and ttcd restarts"), true)
	stderr.Reset()
	if _, _, err := pingRunningDaemon(socket, &stderr); err != nil || !strings.HasSuffix(stderr.String(), ": the cluster's authority changed hands, and ttcd restarts\n") {
		t.Fatalf("pingRunningDaemon = %v, %q; want the latest reason", err, stderr.String())
	}
	restarting.stop()
	if _, err := os.Lstat(socket); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the restart left its socket: %v", err)
	}
	// An authority that changed hands has the shutdown stop the sandboxes,
	// after the daemon stops serving: the answer does not say they stopped.
	changed := &clusterJoinAnswer{socket: socket}
	changed.answerNow(errors.New("the cluster's authority changed hands, and ttcd restarts"), false)
	defer changed.stop()
	stderr.Reset()
	if _, _, err := pingRunningDaemon(socket, &stderr); err != nil || stderr.String() != "ttcd: waiting for the cluster: the cluster's authority changed hands, and ttcd restarts\n" {
		t.Fatalf("pingRunningDaemon = %v, %q; want the restart without stopped sandboxes", err, stderr.String())
	}
}

// The image that a daemon restarting for its cluster executed answered its
// clients only once it had waited 5 s to join the cluster: for those 5 s
// (encl5.sh), they were told that ttcd was not running, and to start it. The
// restarting daemon tells its next image why it restarts, and the image
// answers why at once, until its node joins.
func TestADaemonRestartedForItsClusterAnswersAtOnce(t *testing.T) {
	answer := clusterWaitAnswer
	t.Cleanup(func() { clusterWaitAnswer = answer })
	clusterWaitAnswer = time.Hour
	t.Setenv(daemonRestartEnv, "")
	if restart := takeDaemonRestart(); restart != "" {
		t.Fatalf("a daemon that did not restart took %q", restart)
	}
	markDaemonRestart(daemonRestartLease)
	restart := takeDaemonRestart()
	if restart != daemonRestartLease {
		t.Fatalf("the next image took %q, want %q", restart, daemonRestartLease)
	}
	if value, ok := os.LookupEnv(daemonRestartEnv); ok {
		t.Fatalf("the daemon left %s=%q to the processes it starts", daemonRestartEnv, value)
	}
	socket := shortDaemonTestSocket(t)
	joining := &clusterJoinAnswer{socket: socket}
	joining.answerNow(errors.New(restart), true)
	defer joining.stop()
	var stderr bytes.Buffer
	if _, _, err := pingRunningDaemon(socket, &stderr); err != nil || stderr.String() != "ttcd: waiting for the cluster, with this node's sandboxes stopped: the node's execution lease ran out, and ttcd restarts\n" {
		t.Fatalf("pingRunningDaemon = %v, %q; want the restart's reason at once", err, stderr.String())
	}
	joining.waiting(errors.New("joining the cluster authority, which has not answered yet"))
	stderr.Reset()
	if _, _, err := pingRunningDaemon(socket, &stderr); err != nil || !strings.HasSuffix(stderr.String(), ": joining the cluster authority, which has not answered yet\n") {
		t.Fatalf("pingRunningDaemon = %v, %q; want the join's reason", err, stderr.String())
	}
	joining.stop()
	if _, err := os.Lstat(socket); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the join left its socket: %v", err)
	}
}

// ttcd killed while it held a mutating command left it unanswered, and was
// gone when the command went again: the failure said only that ttcd was not
// running. The command may have run, so the failure names its request.
func TestCommandWhoseDaemonDiedNamesItsRequest(t *testing.T) {
	socket := shortDaemonTestSocket(t)
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	requests := make(chan daemonRequest, 1)
	serverErr := make(chan error, 1)
	go func() {
		// ttcd reads the command and dies before answering it, its socket
		// with it.
		conn, err := listener.Accept()
		listener.Close()
		if err != nil {
			serverErr <- err
			return
		}
		defer conn.Close()
		header, err := bufio.NewReader(conn).ReadBytes('\n')
		if err != nil {
			serverErr <- err
			return
		}
		var request daemonRequest
		if err := json.Unmarshal(header, &request); err != nil {
			serverErr <- err
			return
		}
		requests <- request
		serverErr <- nil
	}()
	status, err := runViaDaemon(options{daemonSocket: socket}, []string{"stop", "web@main"}, strings.NewReader(""), io.Discard, io.Discard)
	if serveErr := <-serverErr; serveErr != nil {
		t.Fatal(serveErr)
	}
	request := <-requests
	if status != 1 || request.RequestID == "" || err == nil || !strings.Contains(err.Error(), "daemon mutation request "+request.RequestID+": ") || !errors.Is(err, io.EOF) || !strings.Contains(err.Error(), "ttcd is not running") {
		t.Fatalf("a stop whose ttcd died unanswered: status %d, %v; sent as request %q", status, err, request.RequestID)
	}
}

func TestClientRequiresExplicitDaemonStart(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "runtime", "ttcd.sock")
	var stdout, stderr bytes.Buffer
	status := Run([]string{"--daemon-socket", socket, "ps"}, strings.NewReader(""), &stdout, &stderr)
	if status != 1 || stdout.Len() != 0 || !strings.Contains(stderr.String(), "start it explicitly with 'ttc daemon start'") {
		t.Fatalf("missing daemon command: status=%d stdout=%q stderr=%q", status, stdout.String(), stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	status = Run([]string{"--daemon-socket", socket, "completion", "bash"}, strings.NewReader(""), &stdout, &stderr)
	if status != 0 || !strings.Contains(stdout.String(), "_ttc_completion") || stderr.Len() != 0 {
		t.Fatalf("offline completion: status=%d stdout=%q stderr=%q", status, stdout.String(), stderr.String())
	}
}

func TestReportDaemonStartupFailureIncludesDaemonDiagnostic(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "ttcd.log")
	if err := os.WriteFile(logPath, []byte("ttcd: volume backing filesystem does not support FICLONE\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	reportDaemonStartupFailure(&stderr, logPath, errors.New("exit status 1"))
	got := stderr.String()
	if !strings.Contains(got, logPath) || !strings.Contains(got, "exit status 1") || !strings.Contains(got, "does not support FICLONE") {
		t.Fatalf("startup diagnostic=%q, want log path, process status, and daemon error", got)
	}
}

func TestReportDaemonStartupWarningsSurfacesHostGSOFallback(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "ttcd.log")
	log := "ttcd: warning: unrelated warning\n" +
		"ttcd: warning: host Linux kernel 4.14.76 predates 4.14.77; disabling host GSO for compatibility; network performance will be reduced\n" +
		"ttcd listening\n"
	if err := os.WriteFile(logPath, []byte(log), 0600); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	reportDaemonStartupWarnings(&stderr, logPath)
	if diagnostic := stderr.String(); !strings.Contains(diagnostic, "disabling host GSO") || strings.Contains(diagnostic, "unrelated warning") {
		t.Fatalf("surfaced startup warnings=%q", diagnostic)
	}
}

func TestReportDaemonStartupWarningsSurfacesCPUTopologyWarning(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "ttcd.log")
	log := "ttcd: warning: unrelated warning\n" +
		"ttcd: warning: " + daemonCPUTopologyWarning + "\n" +
		"ttcd listening\n"
	if err := os.WriteFile(logPath, []byte(log), 0600); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	reportDaemonStartupWarnings(&stderr, logPath)
	if diagnostic := stderr.String(); diagnostic != "ttcd: warning: "+daemonCPUTopologyWarning+"\n" {
		t.Fatalf("surfaced startup warnings=%q", diagnostic)
	}
}

func TestStopDaemonContainersTreatsLineageAsDisplayOnly(t *testing.T) {
	b := &fakeBackend{
		families: []Family{{
			ID: "web",
			Branches: []Branch{
				{ID: defaultBranchID, State: "running"},
				{ID: "child", ParentID: defaultBranchID, State: "paused"},
				{ID: "grandchild", ParentID: "child", State: "running"},
				{ID: "old", ParentID: defaultBranchID, State: "exited"},
			},
		}},
		inspectInfo: InspectInfo{TTC: TTCInspectInfo{Branches: []InspectBranch{
			{Metadata: Branch{ID: defaultBranchID, State: "running"}},
			{Metadata: Branch{ID: "child", ParentID: defaultBranchID, State: "paused"}},
			{Metadata: Branch{ID: "grandchild", ParentID: "child", State: "running"}},
			{Metadata: Branch{ID: "old", ParentID: defaultBranchID, State: "exited"}},
		}}},
	}
	if err := stopDaemonContainers(b); err != nil {
		t.Fatalf("stopDaemonContainers: %v", err)
	}
	if b.resumed.container != "" {
		t.Errorf("daemon stop resumed paused branch: %+v", b.resumed)
	}
	wantOrder := []selector{
		{container: "web", branch: "grandchild"},
		{container: "web", branch: defaultBranchID},
	}
	if len(b.signals) != len(wantOrder) {
		t.Fatalf("signals=%+v, want targets %+v", b.signals, wantOrder)
	}
	for i, want := range wantOrder {
		if b.signals[i].target != want {
			t.Errorf("signal[%d] target=%+v, want %+v", i, b.signals[i].target, want)
		}
	}
}

func TestMigrationSourceRuntimeUsesPhysicalIdentity(t *testing.T) {
	tx := cluster.Transaction{
		Identity:                cluster.ForkIdentity{SourceContainer: "family", SourceBranch: "test"},
		SourcePhysicalContainer: "fork-original", SourcePhysicalBranch: "test",
	}
	container, branch := migrationSourceRuntime(tx)
	if container != "fork-original" || branch != "test" {
		t.Fatalf("migration source runtime = %s@%s, want fork-original@test", container, branch)
	}
	tx.SourcePhysicalContainer, tx.SourcePhysicalBranch = "", ""
	container, branch = migrationSourceRuntime(tx)
	if container != "family" || branch != "test" {
		t.Fatalf("legacy migration source runtime = %s@%s, want family@test", container, branch)
	}
}

func TestTransactionSourcedFromMatchesFamilyAndRuntime(t *testing.T) {
	tx := cluster.Transaction{
		Identity:                cluster.ForkIdentity{SourceContainer: "family", SourceBranch: "visible"},
		SourcePhysicalContainer: "fork-target", SourcePhysicalBranch: "physical",
	}
	for _, tc := range []struct {
		container, branch string
		want              bool
	}{
		{"family", "visible", true},
		{"family", "", true},
		{"fork-target", "physical", true},
		{"fork-target", "", true},
		{"", "physical", true},
		{"", "", true},
		{"family", "physical", false},
		{"fork-target", "visible", false},
		{"other", "", false},
		{"fork-target", "other", false},
	} {
		if got := transactionSourcedFrom(tx, tc.container, tc.branch); got != tc.want {
			t.Errorf("transactionSourcedFrom(%s@%s) = %t, want %t", tc.container, tc.branch, got, tc.want)
		}
	}
	// A transaction recorded before physical sources were is matched by
	// its family alone.
	tx.SourcePhysicalContainer, tx.SourcePhysicalBranch = "", ""
	if !transactionSourcedFrom(tx, "family", "visible") || transactionSourcedFrom(tx, "fork-target", "physical") {
		t.Errorf("a transaction without a physical source is not matched by its family alone")
	}
}

// A command a standalone daemon runs on each of its targets in turn splits
// into its options and its targets, the signal kill names last among the
// options.
func TestEachTargetCommand(t *testing.T) {
	for _, test := range []struct {
		args            []string
		prefix, targets []string
		ok              bool
	}{
		{args: []string{"pause", "f@a", "g"}, prefix: []string{"pause"}, targets: []string{"f@a", "g"}, ok: true},
		{args: []string{"kill", "--all", "-s", "TERM", "f@a", "f@b"}, prefix: []string{"kill", "--all", "-s", "TERM"}, targets: []string{"f@a", "f@b"}, ok: true},
		{args: []string{"kill", "f@a", "f@b", "TERM"}, prefix: []string{"kill", "--signal", "TERM"}, targets: []string{"f@a", "f@b"}, ok: true},
		{args: []string{"restart", "-t", "0", "--force", "f@a"}, prefix: []string{"restart", "-t", "0", "--force"}, targets: []string{"f@a"}, ok: true},
		{args: []string{"restart", "--bogus", "f@a"}},
		{args: []string{"stop", "f@a"}},
		{args: []string{"pause"}},
	} {
		prefix, targets, ok := eachTargetCommand(test.args)
		if ok != test.ok || !slices.Equal(prefix, test.prefix) || !slices.Equal(targets, test.targets) {
			t.Errorf("eachTargetCommand(%q) = %q, %q, %t; want %q, %q, %t", test.args, prefix, targets, ok, test.prefix, test.targets, test.ok)
		}
	}
}

// A start's or a restart's container operand names its main branch.
func TestMainBranchOperands(t *testing.T) {
	for _, test := range []struct{ args, want []string }{
		{args: []string{"restart", "-t", "3", "fam", "fam@a"}, want: []string{"restart", "-t", "3", "fam@main", "fam@a"}},
		{args: []string{"start", "-ai", "fam"}, want: []string{"start", "-ai", "fam@main"}},
		{args: []string{"start", "fam@b"}, want: []string{"start", "fam@b"}},
		{args: []string{"kill", "fam"}, want: []string{"kill", "fam"}},
		{args: []string{"restart", "--bogus", "fam"}, want: []string{"restart", "--bogus", "fam"}},
	} {
		if got := mainBranchOperands(test.args); !slices.Equal(got, test.want) {
			t.Errorf("mainBranchOperands(%q) = %q, want %q", test.args, got, test.want)
		}
	}
}

// An import whose runtime runs no branch replaces the runtime with its own,
// under the lifecycle lock; one that runs a branch it goes beside; and either
// way the import's mark on the runtime is held once the replacement returns,
// unless the import gave up first, when nothing is done.
func TestReplaceRuntimeForImport(t *testing.T) {
	for _, test := range []struct {
		name, branches string
		gaveUp         bool
		wantCreated    bool
		wantDeleted    bool
	}{
		{name: "stopped", branches: `[{"ID":"x","State":"exited"},{"ID":"d","State":"dehydrated"}]`, wantCreated: true, wantDeleted: true},
		{name: "live", branches: `[{"ID":"x","State":"running"}]`},
		{name: "gave up", branches: `[{"ID":"x","State":"exited"}]`, gaveUp: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			runsc := filepath.Join(dir, "runsc")
			script := `#!/bin/sh
case "$3" in
list)
	if [ -f "$0.deleted" ]; then echo '[]'; else printf '[{"id":"family","pid":%s,"status":"stopped"}]\n' "$PPID"; fi
	;;
timetravel)
	cat "$0.branches"
	;;
delete)
	touch "$0.deleted"
	;;
*)
	echo "unexpected command: $*" >&2
	exit 2
	;;
esac
`
			if err := os.WriteFile(runsc, []byte(script), 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(runsc+".branches", []byte(test.branches), 0644); err != nil {
				t.Fatal(err)
			}
			b := &runtimeBackend{root: "/runtime", runsc: runsc, dataRoot: filepath.Join(dir, "shared"), localRoot: filepath.Join(dir, "local"), operations: &familyOperations{}}
			handover := &importReplacement{}
			if test.gaveUp && !handover.giveUp() {
				t.Fatal("an import could not give up before its replacement began")
			}
			created := false
			replaced, making, err := b.replaceRuntimeForImport("family", "y", func() error {
				created = true
				return nil
			}, handover)
			if test.gaveUp {
				if !errors.Is(err, errImportGaveUp) || created || replaced {
					t.Fatalf("replacement for an import that gave up = %t, %v, create called %t", replaced, err, created)
				}
				if b.operations.beingMade("family", "y") {
					t.Fatal("a replacement for an import that gave up left its mark")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			_, statErr := os.Stat(runsc + ".deleted")
			if replaced != test.wantCreated || created != test.wantCreated || (statErr == nil) != test.wantDeleted {
				t.Fatalf("replaced %t, create called %t, deleted %t; want %t, %t, %t", replaced, created, statErr == nil, test.wantCreated, test.wantCreated, test.wantDeleted)
			}
			if !b.operations.beingMade("family", "y") {
				t.Fatal("the import's mark is not held after the replacement")
			}
			making()
			if b.operations.beingMade("family", "y") {
				t.Fatal("the import's mark outlived its end")
			}
		})
	}
}

// A replacement begins only if the import still waits, and an import gives
// up only before the replacement begins.
func TestImportReplacementHandover(t *testing.T) {
	waiting := &importReplacement{}
	if !waiting.begin() || waiting.giveUp() || waiting.abandoned() {
		t.Fatal("an import gave up after its replacement began")
	}
	gone := &importReplacement{}
	if !gone.giveUp() || gone.begin() || !gone.abandoned() {
		t.Fatal("a replacement began after its import gave up")
	}
}

func TestRestoreLostItsPeer(t *testing.T) {
	for message, want := range map[string]bool{
		"timetravel distributed-restore failed: restoring distributed fork \"t\": no active peer is available for dehydration restore": true,
		"sandbox is stopped, not available for distributed peer import":                                                                true,
		"dehydration restore peer \"x\" became exited":                                                                                 true,
		"connecting donated distributed page stream 1/4: connection refused":                                                           false,
	} {
		if got := restoreLostItsPeer(errors.New(message)); got != want {
			t.Errorf("restoreLostItsPeer(%q) = %t, want %t", message, got, want)
		}
	}
}

func TestStopDaemonContainersRemovesRuntimeWithoutFamilyMetadata(t *testing.T) {
	dir := t.TempDir()
	runsc := filepath.Join(dir, "runsc")
	script := `#!/bin/sh
if [ "$1" != "--root" ] || [ "$2" != "/runtime" ]; then
	echo "unexpected globals: $*" >&2
	exit 2
fi
case "$3" in
list)
	printf '[{"id":"orphan","pid":%s,"status":"running"}]\n' "$PPID"
	;;
timetravel)
	echo 'connecting to control server: connection refused' >&2
	exit 128
	;;
delete)
	if [ "$4" != "--force" ] || [ "$5" != "orphan" ]; then
		echo "unexpected delete: $*" >&2
		exit 2
	fi
	touch "$0.deleted"
	;;
*)
	echo "unexpected command: $*" >&2
	exit 2
	;;
esac
`
	if err := os.WriteFile(runsc, []byte(script), 0755); err != nil {
		t.Fatalf("writing fake runsc: %v", err)
	}
	sharedRoot := filepath.Join(dir, "shared")
	localRoot := filepath.Join(dir, "local")
	orphanDir := filepath.Join(localRoot, "containers", "orphan")
	if err := os.MkdirAll(orphanDir, 0700); err != nil {
		t.Fatal(err)
	}
	b := &runtimeBackend{
		root:      "/runtime",
		runsc:     runsc,
		dataRoot:  sharedRoot,
		localRoot: localRoot,
	}
	if err := stopDaemonContainers(b); err != nil {
		t.Fatalf("stopDaemonContainers: %v", err)
	}
	if _, err := os.Stat(runsc + ".deleted"); err != nil {
		t.Errorf("orphan runtime was not force-deleted: %v", err)
	}
	if _, err := os.Stat(orphanDir); !os.IsNotExist(err) {
		t.Errorf("orphan local state still exists or could not be inspected: %v", err)
	}
}

// TestStopDaemonContainersSignalsEveryBranchBeforeWaiting checks that a
// daemon's stop sends each running branch its stop signal before it waits for
// any to exit: stopped one after another, each branch whose init ignored the
// signal held the stop for a grace period of its own.
func TestStopDaemonContainersSignalsEveryBranchBeforeWaiting(t *testing.T) {
	timeout := 0
	branches := []Branch{
		{ID: defaultBranchID, State: "running"},
		{ID: "b1", ParentID: defaultBranchID, State: "running"},
		{ID: "b2", ParentID: defaultBranchID, State: "running"},
	}
	var inspected []InspectBranch
	for _, branch := range branches {
		inspected = append(inspected, InspectBranch{Metadata: branch})
	}
	b := &fakeBackend{
		// No branch's init exits on its stop signal: waits end once one is
		// killed.
		waitRelease: make(chan struct{}),
		families:    []Family{{ID: "web", Branches: branches}},
		inspectInfo: InspectInfo{
			HostConfig: InspectHostConfig{StopTimeout: &timeout},
			TTC:        TTCInspectInfo{Branches: inspected},
		},
	}
	if err := stopDaemonContainers(b); err != nil {
		t.Fatalf("stopDaemonContainers: %v", err)
	}
	stops := 0
	for _, call := range b.signals {
		if call.signal == 9 {
			break
		}
		stops++
	}
	if stops != len(branches) {
		t.Errorf("signals=%+v: %d stop signals before the first kill, want %d", b.signals, stops, len(branches))
	}
	if len(b.discards) != len(branches) {
		t.Errorf("discards=%+v, want each of the %d branches released", b.discards, len(branches))
	}
}

// lostRuntimeBackend is a fakeBackend whose Sentry exited with the inits of
// its branches: a wait for one loses its reply, a stop's preparation fails
// with prepareErr if set, and the runtime is gone, as runtimeGoneFor finds,
// if gone.
type lostRuntimeBackend struct {
	*fakeBackend
	prepareErr error
	gone       bool
}

func (b *lostRuntimeBackend) prepareStop(target selector) error {
	if b.prepareErr != nil {
		return b.prepareErr
	}
	return b.fakeBackend.prepareStop(target)
}

func (b *lostRuntimeBackend) wait(target selector) (uint32, error) {
	_, _ = b.fakeBackend.wait(target)
	return 0, errors.New("waiting in live branch: connecting to control server: connection refused")
}

func (b *lostRuntimeBackend) runtimeGoneFor(selector) bool {
	return b.gone
}

// The final physical branch on an elastic node tears down its Sentry as its
// init exits, and a cluster node shows a branch whose runtime is gone as its
// placement does, running: a daemon's stop that lost the reply to its wait
// for a branch, or then could not prepare it, "loading container: file does
// not exist", failed, and the daemon never stopped. A stop finishes a branch
// whose runtime is gone, and fails for one whose runtime may still run it.
func TestStopFinishesABranchWhoseRuntimeIsGone(t *testing.T) {
	timeout := 10
	branches := []Branch{
		{ID: defaultBranchID, State: "running"},
		{ID: "b", ParentID: defaultBranchID, State: "running"},
	}
	var inspected []InspectBranch
	for _, branch := range branches {
		inspected = append(inspected, InspectBranch{Metadata: branch})
	}
	for _, test := range []struct {
		name       string
		prepareErr error
		gone       bool
	}{
		{name: "lost wait, runtime gone", gone: true},
		{name: "lost wait, runtime there"},
		{name: "runtime gone before the stop", prepareErr: errors.New("loading container: file does not exist"), gone: true},
		{name: "preparation failed, runtime there", prepareErr: errors.New("loading container: file does not exist")},
	} {
		t.Run(test.name, func(t *testing.T) {
			b := &lostRuntimeBackend{
				fakeBackend: &fakeBackend{
					families: []Family{{ID: "web", Branches: branches}},
					inspectInfo: InspectInfo{
						HostConfig: InspectHostConfig{StopTimeout: &timeout},
						TTC:        TTCInspectInfo{Branches: inspected},
					},
				},
				prepareErr: test.prepareErr,
				gone:       test.gone,
			}
			err := stopDaemonContainers(b)
			if test.gone {
				if err != nil {
					t.Fatalf("stopDaemonContainers: %v", err)
				}
				if len(b.discards) != len(branches) {
					t.Errorf("discards=%+v, want each of the %d branches released", b.discards, len(branches))
				}
				return
			}
			if err == nil {
				t.Fatal("a stop that could not end a branch the runtime may still run succeeded")
			}
			if len(b.discards) != 0 {
				t.Errorf("discards=%+v, want none", b.discards)
			}
		})
	}
}

// refusingDaemonStopBackend is a fakeBackend that fails with err each
// dehydration, publication and stop of a daemon's stop.
type refusingDaemonStopBackend struct {
	*fakeBackend
	err error
}

func (b *refusingDaemonStopBackend) dehydrate(selector) error {
	return b.err
}

func (b *refusingDaemonStopBackend) queueBranchPublication(selector, string) error {
	return b.err
}

func (b *refusingDaemonStopBackend) prepareStop(selector) error {
	return b.err
}

// A daemon's stop addresses each branch by its family's ID, and named it so
// in what it said, though the user never sees the ID: "managed branches are
// still active: 226f6ccb3d2a...@f1 (running), 226f6ccb3d2a...@main
// (running)", or "dehydrating 226f6ccb3d2a...@main: ... no space left on
// device". It names the branch by its family's name.
func TestDaemonStopNamesBranchesByTheirFamilyName(t *testing.T) {
	const id = "226f6ccb3d2a8f0e4c1b9a7d5e3f2a1b0c9d8e7f6a5b4c3d2e1f0a9b8c7d6e5f"
	refused := errors.New("no space left on device")
	publish := func(b backend) error {
		_, err := publishCreatedDaemonContainers(b)
		return err
	}
	for _, test := range []struct {
		name   string
		stop   func(backend) error
		states []string
		want   string
	}{
		{
			name:   "refused for active branches",
			stop:   rejectActiveDaemonContainers,
			states: []string{"running", "running"},
			want:   "managed branches are still active: fam@f1 (running), fam@main (running); use --migrate-all, --dehydrate-all, or --stop-all",
		},
		{
			name:   "dehydration failed",
			stop:   dehydrateDaemonContainers,
			states: []string{"running"},
			want:   "dehydrating fam@main: no space left on device",
		},
		{
			name:   "dehydration of a branch in another state",
			stop:   dehydrateDaemonContainers,
			states: []string{"unavailable"},
			want:   "branch fam@main is unavailable",
		},
		{
			name:   "publication failed",
			stop:   publish,
			states: []string{"created"},
			want:   "publishing prepared branch fam@main: ",
		},
		{
			name:   "stop failed",
			stop:   stopDaemonContainers,
			states: []string{"running"},
			want:   "stopping fam@main: ",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			var branches []Branch
			var inspected []InspectBranch
			for i, state := range test.states {
				branch := Branch{ID: []string{defaultBranchID, "f1"}[i], State: state}
				branches = append(branches, branch)
				inspected = append(inspected, InspectBranch{Metadata: branch})
			}
			b := &refusingDaemonStopBackend{
				fakeBackend: &fakeBackend{
					families:    []Family{{ID: id, Name: "fam", Branches: branches}},
					inspectInfo: InspectInfo{TTC: TTCInspectInfo{Branches: inspected}},
				},
				err: refused,
			}
			err := test.stop(b)
			if err == nil {
				t.Fatal("the stop succeeded")
			}
			t.Logf("said %q", err)
			if !strings.HasPrefix(err.Error(), test.want) {
				t.Errorf("said %q, want it to begin %q", err, test.want)
			}
		})
	}
}

func TestBranchOwnedByBackendRequiresExplicitBranchOwner(t *testing.T) {
	backend := &runtimeBackend{nodeID: "node-a"}
	if branchOwnedByBackend(backend, Family{NodeID: "node-b"}, Branch{ID: "main"}) {
		t.Fatal("branch with no explicit owner inherited a remote family owner")
	}
	if !branchOwnedByBackend(backend, Family{NodeID: "node-b"}, Branch{ID: "main", NodeID: "node-a"}) {
		t.Fatal("explicit branch owner did not override the family owner")
	}
	if branchOwnedByBackend(backend, Family{}, Branch{ID: "main"}) {
		t.Fatal("unowned clustered branch was treated as locally owned")
	}
}

func TestConfigureCommandBackendIncludesDistributedRuntime(t *testing.T) {
	source := &distributedSourceRuntime{}
	capabilities := &cluster.Capabilities{NodeID: "node-a"}
	server := &daemonServer{
		distributedSource:   source,
		clusterCapabilities: capabilities,
	}
	backend := &runtimeBackend{}
	server.configureCommandBackend(backend)
	if backend.distributedSource != source {
		t.Fatal("command backend omitted distributed source runtime")
	}
	if backend.nodeID != capabilities.NodeID {
		t.Fatalf("command backend node=%q, want %q", backend.nodeID, capabilities.NodeID)
	}
	if backend.consoleSidecars != server {
		t.Fatal("command backend omitted daemon sidecar manager")
	}
}

func TestClientCannotSelectDaemonIsolationMode(t *testing.T) {
	var stdout, stderr bytes.Buffer
	status := Run([]string{"--unsafe-no-host-isolation", "completion", "bash"}, strings.NewReader(""), &stdout, &stderr)
	if status != 2 || stdout.Len() != 0 || !strings.Contains(stderr.String(), "ordinary commands inherit the running daemon's mode") {
		t.Fatalf("per-command mode: status=%d stdout=%q stderr=%q", status, stdout.String(), stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	status = Run([]string{"--unsafe-no-host-isolation", "daemon", "status"}, strings.NewReader(""), &stdout, &stderr)
	if status != 2 || !strings.Contains(stderr.String(), "valid with 'daemon start' only") {
		t.Fatalf("daemon status mode: status=%d stdout=%q stderr=%q", status, stdout.String(), stderr.String())
	}
}

func TestRootlessDaemonStartupPreflight(t *testing.T) {
	if !testLinuxHost {
		t.Skip("Linux rootless namespace preflight is Linux-specific")
	}
	original := createDaemonRootlessProbe
	originalEUID := daemonEffectiveUID
	defer func() {
		createDaemonRootlessProbe = original
		daemonEffectiveUID = originalEUID
	}()
	daemonEffectiveUID = func() int { return 1000 }
	calls := 0
	createDaemonRootlessProbe = func() error {
		calls++
		return errors.New("permission denied")
	}

	if err := preflightDaemonIsolation(true); err != nil {
		t.Fatalf("unsafe preflight: %v", err)
	}
	if calls != 0 {
		t.Fatalf("unsafe mode ran %d rootless probes, want zero", calls)
	}

	root := shortDaemonTestRoot(t)
	t.Setenv("TTC_ROOT", root)
	socket := filepath.Join(root, "ttcd.sock")
	var stdout, stderr bytes.Buffer
	status := RunDaemon(nil, &stdout, &stderr)
	if status != 1 || !strings.Contains(stderr.String(), "rootless mode is unavailable") {
		t.Fatalf("ttcd preflight: status=%d stdout=%q stderr=%q", status, stdout.String(), stderr.String())
	}
	if calls != 1 {
		t.Fatalf("ttcd startup ran %d rootless probes, want one", calls)
	}
	if _, err := os.Stat(socket); !os.IsNotExist(err) {
		t.Fatalf("failed preflight created daemon socket: %v", err)
	}
}

func TestDaemonRootsRequireExplicitFreshEnvironment(t *testing.T) {
	t.Setenv("TTC_ROOT", "")
	t.Setenv("TTC_LOCAL_ROOT", "")
	t.Setenv("TTC_DATA_ROOT", "")
	if _, err := daemonRootsFromEnvironment(false); err == nil || !strings.Contains(err.Error(), "TTC_ROOT") {
		t.Fatalf("missing TTC_ROOT error=%v", err)
	}
	t.Setenv("TTC_DATA_ROOT", "/legacy")
	if _, err := daemonRootsFromEnvironment(false); err == nil || !strings.Contains(err.Error(), "no longer supported") {
		t.Fatalf("legacy root error=%v", err)
	}
	t.Setenv("TTC_DATA_ROOT", "")
	t.Setenv("TTC_ROOT", "relative")
	if _, err := daemonRootsFromEnvironment(false); err == nil || !strings.Contains(err.Error(), "absolute") {
		t.Fatalf("relative root error=%v", err)
	}
	shared := filepath.Join(t.TempDir(), "shared")
	t.Setenv("TTC_ROOT", shared)
	if roots, err := daemonRootsFromEnvironment(false); err != nil || roots.shared != shared || roots.local != shared || roots.runtime != filepath.Join(shared, "runtime", "runsc") {
		t.Fatalf("standalone roots=%+v err=%v", roots, err)
	}
	// A client would look for a standalone daemon in its TTC_LOCAL_ROOT.
	t.Setenv("TTC_LOCAL_ROOT", filepath.Join(t.TempDir(), "local"))
	if _, err := daemonRootsFromEnvironment(false); err == nil || !strings.Contains(err.Error(), "TTC_LOCAL_ROOT") {
		t.Fatalf("standalone daemon with TTC_LOCAL_ROOT: err=%v", err)
	}
	t.Setenv("TTC_LOCAL_ROOT", "")
	if _, err := daemonRootsFromEnvironment(true); err == nil || !strings.Contains(err.Error(), "TTC_LOCAL_ROOT") {
		t.Fatalf("missing cluster local root error=%v", err)
	}
	t.Setenv("TTC_LOCAL_ROOT", shared)
	if _, err := daemonRootsFromEnvironment(true); err == nil || !strings.Contains(err.Error(), "distinct") {
		t.Fatalf("aliased cluster roots error=%v", err)
	}
	local := filepath.Join(t.TempDir(), "local")
	t.Setenv("TTC_LOCAL_ROOT", local)
	if roots, err := daemonRootsFromEnvironment(true); err != nil || roots.shared != shared || roots.local != local || roots.runtime != filepath.Join(local, "runtime", "runsc") {
		t.Fatalf("cluster roots=%+v err=%v", roots, err)
	}
	if err := os.MkdirAll(shared, 0700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(t.TempDir(), "shared-alias")
	if err := os.Symlink(shared, alias); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TTC_LOCAL_ROOT", alias)
	if _, err := daemonRootsFromEnvironment(true); err == nil || !strings.Contains(err.Error(), "distinct") {
		t.Fatalf("symlink-aliased cluster roots error=%v", err)
	}
}

func TestDaemonStorageRootRejectsOldLayoutAndLocksLocalRoot(t *testing.T) {
	old := t.TempDir()
	if err := os.WriteFile(filepath.Join(old, "containers"), []byte("legacy"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := prepareDaemonStorageRoot(old, daemonRootRoleStandaloneAuthority, "", ""); err == nil || !strings.Contains(err.Error(), "not a fresh TTC root") {
		t.Fatalf("old root error=%v", err)
	}
	fresh := filepath.Join(t.TempDir(), "fresh")
	if err := prepareDaemonStorageRoot(fresh, daemonRootRoleClusterLocal, "repo", "node-a"); err != nil {
		t.Fatal(err)
	}
	if err := prepareDaemonStorageRoot(fresh, daemonRootRoleClusterLocal, "repo", "node-a"); err != nil {
		t.Fatalf("reopening matching root: %v", err)
	}
	if err := prepareDaemonStorageRoot(fresh, daemonRootRoleClusterLocal, "repo", "node-b"); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("mismatched node marker error=%v", err)
	}
	markerData, err := os.ReadFile(filepath.Join(fresh, ".ttc-root-format"))
	if err != nil {
		t.Fatal(err)
	}
	var marker daemonRootMarker
	if err := json.Unmarshal(markerData, &marker); err != nil {
		t.Fatal(err)
	}
	want := daemonRootMarker{Version: daemonClusterRootFormatVersion, Schema: daemonRootSchema, Role: daemonRootRoleClusterLocal, RepositoryID: "repo", NodeID: "node-a"}
	if marker != want {
		t.Fatalf("root marker=%+v, want %+v", marker, want)
	}
	first, err := lockDaemonLocalRoot(fresh)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	if second, err := lockDaemonLocalRoot(fresh); err == nil {
		second.Close()
		t.Fatal("local root was locked by two daemons")
	}
}

func TestFreshDaemonRootAllowsOnlyActiveStartupLog(t *testing.T) {
	root := t.TempDir()
	logPath := filepath.Join(root, "ttcd.log")
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer logFile.Close()
	logInfo, err := logFile.Stat()
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 1 {
		t.Fatalf("reading startup root: entries=%v err=%v", entries, err)
	}
	if !freshDaemonRootEntryAllowed(entries[0], logInfo) {
		t.Fatal("active startup log was not admitted")
	}
	other, err := os.CreateTemp(t.TempDir(), "other-log-")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	otherInfo, err := other.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if freshDaemonRootEntryAllowed(entries[0], otherInfo) {
		t.Fatal("stale startup log was admitted")
	}
}

func TestFreshDaemonRootRejectsNestedStartupLog(t *testing.T) {
	// A daemon's log is in its root; a directory holding one is another's.
	root := t.TempDir()
	run := filepath.Join(root, "run", "daemon")
	if err := os.MkdirAll(run, 0700); err != nil {
		t.Fatal(err)
	}
	logFile, err := os.OpenFile(filepath.Join(run, "ttcd.log"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer logFile.Close()
	logInfo, err := logFile.Stat()
	if err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 1 || freshDaemonRootEntryAllowed(entries[0], logInfo) {
		t.Fatalf("a directory holding the startup log was admitted: entries=%v err=%v", entries, err)
	}
}

func TestDaemonStorageRootRejectsOldMarkerWithoutMutation(t *testing.T) {
	for _, test := range []struct {
		name    string
		version int
		role    string
	}{
		{name: "standalone-v1", version: 1, role: daemonRootRoleStandaloneAuthority},
		{name: "cluster-v4", version: 4, role: daemonRootRoleClusterShared},
		{name: "future", version: daemonClusterRootFormatVersion + 1, role: daemonRootRoleClusterShared},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			markerPath := filepath.Join(root, ".ttc-root-format")
			original := []byte(fmt.Sprintf("{\"version\":%d,\"kind\":\"shared\"}\n", test.version))
			if err := os.WriteFile(markerPath, original, 0600); err != nil {
				t.Fatal(err)
			}
			err := inspectDaemonStorageRoot(root, test.role)
			if err == nil || !strings.Contains(err.Error(), "does not migrate existing roots") {
				t.Fatalf("inspect old root error=%v", err)
			}
			after, readErr := os.ReadFile(markerPath)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if !bytes.Equal(after, original) {
				t.Fatalf("old marker changed from %q to %q", original, after)
			}
		})
	}
}

func TestDaemonStorageRootRejectsMalformedMarkerWithoutMutation(t *testing.T) {
	root := t.TempDir()
	markerPath := filepath.Join(root, ".ttc-root-format")
	original := []byte("{not-json\n")
	if err := os.WriteFile(markerPath, original, 0600); err != nil {
		t.Fatal(err)
	}
	if err := inspectDaemonStorageRoot(root, daemonRootRoleStandaloneAuthority); err == nil || !strings.Contains(err.Error(), "invalid root marker") {
		t.Fatalf("malformed root marker error=%v", err)
	}
	after, err := os.ReadFile(markerPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, original) {
		t.Fatalf("malformed marker changed from %q to %q", original, after)
	}
}

func TestDaemonStorageRootRejectsPreviousSnapshotGraphSchema(t *testing.T) {
	root := t.TempDir()
	markerPath := filepath.Join(root, ".ttc-root-format")
	old := daemonRootMarker{
		Version: daemonClusterRootFormatVersion, Schema: "snapshot-graph-v1",
		Role: daemonRootRoleClusterShared, RepositoryID: "repo",
	}
	data, err := json.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(markerPath, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := inspectDaemonStorageRoot(root, daemonRootRoleClusterShared); err == nil || !strings.Contains(err.Error(), "schema/role") {
		t.Fatalf("previous snapshot-graph schema error=%v", err)
	}
	after, err := os.ReadFile(markerPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, data) {
		t.Fatalf("previous-schema marker was modified: got %q, want %q", after, data)
	}
}

func TestPrepareDaemonStorageRootConcurrentInitialization(t *testing.T) {
	root := filepath.Join(t.TempDir(), "shared")
	const initializers = 32
	errorsByInitializer := make([]error, initializers)
	start := make(chan struct{})
	var wait sync.WaitGroup
	for i := range errorsByInitializer {
		wait.Add(1)
		go func(index int) {
			defer wait.Done()
			<-start
			errorsByInitializer[index] = prepareDaemonStorageRoot(root, daemonRootRoleClusterShared, "repository", "")
		}(i)
	}
	close(start)
	wait.Wait()
	for i, err := range errorsByInitializer {
		if err != nil {
			t.Fatalf("initializer %d: %v", i, err)
		}
	}
	data, err := os.ReadFile(filepath.Join(root, ".ttc-root-format"))
	if err != nil {
		t.Fatal(err)
	}
	var got daemonRootMarker
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	want, err := daemonRootMarkerFor(daemonRootRoleClusterShared, "repository", "")
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("concurrent marker=%+v, want %+v", got, want)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != ".ttc-root-format" {
		t.Fatalf("concurrent initialization residue=%v", entries)
	}
}

func TestPrepareDaemonStorageRootConcurrentConflictDoesNotReplaceWinner(t *testing.T) {
	root := filepath.Join(t.TempDir(), "shared")
	if err := prepareDaemonStorageRoot(root, daemonRootRoleClusterShared, "winner", ""); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(filepath.Join(root, ".ttc-root-format"))
	if err != nil {
		t.Fatal(err)
	}
	if err := prepareDaemonStorageRoot(root, daemonRootRoleClusterShared, "loser", ""); err == nil || !strings.Contains(err.Error(), "does not match requested") {
		t.Fatalf("conflicting initialization error=%v", err)
	}
	after, err := os.ReadFile(filepath.Join(root, ".ttc-root-format"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, before) {
		t.Fatalf("conflicting initializer changed marker from %q to %q", before, after)
	}
}

func TestDaemonStorageRootRejectsWrongRole(t *testing.T) {
	root := t.TempDir()
	if err := prepareDaemonStorageRoot(root, daemonRootRoleStandaloneAuthority, "", ""); err != nil {
		t.Fatal(err)
	}
	if err := inspectDaemonStorageRoot(root, daemonRootRoleClusterShared); err == nil || !strings.Contains(err.Error(), "incompatible format") {
		t.Fatalf("wrong root role error=%v", err)
	}
}

func TestStrictSnapshotGraphRootRejectsLegacyArtifacts(t *testing.T) {
	root := t.TempDir()
	current := filepath.Join(root, "containers", "family", "memory", "application.mem")
	if err := os.MkdirAll(filepath.Dir(current), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(current, []byte("legacy"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := validateStrictSnapshotGraphRoot(root); err == nil || !strings.Contains(err.Error(), "removed legacy storage artifact") {
		t.Fatalf("strict validation error=%v", err)
	}
	if err := os.Remove(current); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".ttc-root-format"), []byte("current"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := validateStrictSnapshotGraphRoot(root); err != nil {
		t.Fatalf("strict current root: %v", err)
	}
}

func TestDaemonRejectsOldRootBeforePlatformProbe(t *testing.T) {
	root := shortDaemonTestRoot(t)
	markerPath := filepath.Join(root, ".ttc-root-format")
	original := []byte("{\"version\":1,\"kind\":\"shared\"}\n")
	if err := os.WriteFile(markerPath, original, 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TTC_ROOT", root)
	oldPreflight := daemonPlatformPreflight
	t.Cleanup(func() { daemonPlatformPreflight = oldPreflight })
	preflightCalls := 0
	daemonPlatformPreflight = func(string) error {
		preflightCalls++
		return nil
	}
	var stdout, stderr bytes.Buffer
	status := RunDaemon([]string{"--unsafe-no-host-isolation"}, &stdout, &stderr)
	if status != 1 || !strings.Contains(stderr.String(), "does not migrate existing roots") {
		t.Fatalf("old-root startup: status=%d stdout=%q stderr=%q", status, stdout.String(), stderr.String())
	}
	if preflightCalls != 0 {
		t.Fatalf("old-root startup ran %d platform probes, want zero", preflightCalls)
	}
	after, err := os.ReadFile(markerPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, original) {
		t.Fatalf("old marker changed from %q to %q", original, after)
	}
}

func TestDaemonOwnsAndReapsConsoleSidecars(t *testing.T) {
	command := exec.Command("sleep", "30")
	if err := command.Start(); err != nil {
		t.Fatalf("starting sidecar fixture: %v", err)
	}
	server := &daemonServer{}
	if err := server.OwnConsoleSidecar("console-lock", command, selector{}, false); err != nil {
		_ = command.Process.Kill()
		_ = command.Wait()
		t.Fatalf("OwnConsoleSidecar: %v", err)
	}
	if got := server.ownedConsoleSidecars(); got != 1 {
		t.Fatalf("owned sidecars=%d, want 1", got)
	}
	if err := server.OwnConsoleSidecar("console-lock", exec.Command("true"), selector{}, false); err == nil {
		t.Fatal("duplicate console sidecar ownership succeeded")
	}
	if err := command.Process.Kill(); err != nil {
		t.Fatalf("stopping sidecar fixture: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for server.ownedConsoleSidecars() != 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if got := server.ownedConsoleSidecars(); got != 0 {
		t.Fatalf("owned sidecars after exit=%d, want 0", got)
	}
	if command.ProcessState == nil {
		t.Fatalf("sidecar was not reaped: state=%v", command.ProcessState)
	}
}

func TestDaemonSuppressesExplicitConsoleExitOnce(t *testing.T) {
	command := exec.Command("sleep", "30")
	if err := command.Start(); err != nil {
		t.Fatalf("starting sidecar fixture: %v", err)
	}
	server := &daemonServer{}
	const key = "console-lock"
	if err := server.OwnConsoleSidecar(key, command, selector{}, false); err != nil {
		_ = command.Process.Kill()
		_ = command.Wait()
		t.Fatalf("OwnConsoleSidecar: %v", err)
	}

	finish := server.SuppressConsoleExitOnce(key)
	finish(true)
	if !server.consumeSuppressedConsoleExit(key) {
		t.Fatal("committed explicit stop fence was not consumed")
	}
	if server.consumeSuppressedConsoleExit(key) {
		t.Fatal("one-shot explicit stop fence was consumed twice")
	}

	finish = server.SuppressConsoleExitOnce(key)
	finish(false)
	if server.consumeSuppressedConsoleExit(key) {
		t.Fatal("cancelled explicit stop fence remained active")
	}

	if err := command.Process.Kill(); err != nil {
		t.Fatalf("stopping sidecar fixture: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for server.ownedConsoleSidecars() != 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
}

func TestDaemonObservesInheritedConsoleSidecarOnce(t *testing.T) {
	lockPath := filepath.Join(t.TempDir(), "console.lock")
	lockFile, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer lockFile.Close()
	if err := unix.Flock(int(lockFile.Fd()), unix.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	server := &daemonServer{}
	target := selector{container: "demo", branch: "main"}
	server.ObserveInheritedConsoleSidecar(lockPath, target, false)
	server.ObserveInheritedConsoleSidecar(lockPath, target, false)
	server.sidecarMu.Lock()
	watchers := len(server.inheritedConsole)
	server.sidecarMu.Unlock()
	if watchers != 1 {
		t.Fatalf("inherited watcher count=%d, want 1", watchers)
	}
	if err := unix.Flock(int(lockFile.Fd()), unix.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		server.sidecarMu.Lock()
		watchers = len(server.inheritedConsole)
		server.sidecarMu.Unlock()
		if watchers == 0 {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("inherited watcher did not observe lock release")
}

func TestDaemonSidecarRunsExitCallbackAfterReaping(t *testing.T) {
	command := exec.Command("true")
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	server := &daemonServer{}
	called := make(chan struct{})
	if err := server.ownSidecar("console", "console-lock", command, func() {
		if got := server.ownedConsoleSidecars(); got != 0 {
			t.Errorf("callback observed %d owned sidecars, want 0", got)
		}
		close(called)
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-called:
	case <-time.After(5 * time.Second):
		t.Fatal("sidecar exit callback did not run")
	}
	if command.ProcessState == nil {
		t.Fatal("callback ran before child was reaped")
	}
}

func TestDaemonQuiescesConsoleClientsBeforeArtifactRemoval(t *testing.T) {
	server := &daemonServer{}
	target := selector{container: "demo", branch: "main"}
	canceled := make(chan struct{})
	releaseClient, err := server.RegisterConsoleClient(target, func() { close(canceled) })
	if err != nil {
		t.Fatalf("RegisterConsoleClient: %v", err)
	}
	type quiesceResult struct {
		release func()
		err     error
	}
	result := make(chan quiesceResult, 1)
	go func() {
		release, err := server.QuiesceConsoleClients(selector{container: target.container})
		result <- quiesceResult{release: release, err: err}
	}()
	select {
	case <-canceled:
	case <-time.After(5 * time.Second):
		t.Fatal("family quiescing did not cancel the active console client")
	}
	select {
	case got := <-result:
		if got.release != nil {
			got.release()
		}
		t.Fatalf("quiescing returned before the console reader closed: %v", got.err)
	case <-time.After(20 * time.Millisecond):
	}
	releaseClient()
	var got quiesceResult
	select {
	case got = <-result:
	case <-time.After(5 * time.Second):
		t.Fatal("quiescing did not finish after the console reader closed")
	}
	if got.err != nil {
		t.Fatalf("QuiesceConsoleClients: %v", got.err)
	}
	if release, err := server.RegisterConsoleClient(target, func() {}); err == nil {
		release()
		t.Fatal("console reader registered while artifact removal was fenced")
	}
	got.release()
	release, err := server.RegisterConsoleClient(target, func() {})
	if err != nil {
		t.Fatalf("console reader remained fenced after removal: %v", err)
	}
	release()
}

func TestDaemonStopsOwnedPortSidecar(t *testing.T) {
	command := exec.Command("sleep", "30")
	if err := command.Start(); err != nil {
		t.Fatalf("starting port sidecar fixture: %v", err)
	}
	server := &daemonServer{}
	if err := server.OwnPortSidecar("port-lock", command); err != nil {
		_ = command.Process.Kill()
		_ = command.Wait()
		t.Fatalf("OwnPortSidecar: %v", err)
	}
	stopped, err := server.StopPortSidecar("port-lock")
	if err != nil || !stopped {
		t.Fatalf("StopPortSidecar=(%t, %v), want true, nil", stopped, err)
	}
	if command.ProcessState == nil {
		t.Fatal("port sidecar was not reaped")
	}
	if stopped, err := server.StopPortSidecar("missing"); err != nil || stopped {
		t.Fatalf("StopPortSidecar missing=(%t, %v), want false, nil", stopped, err)
	}
}

func TestDaemonCommandUsesStdin(t *testing.T) {
	for _, test := range []struct {
		args []string
		want bool
	}{
		{[]string{"attach", "-i", "demo"}, true},
		{[]string{"container", "attach", "-i", "demo"}, true},
		{[]string{"exec", "-dit", "demo@main", "sh"}, true},
		{[]string{"run", "--interactive", "alpine"}, true},
		{[]string{"start", "-ai", "demo"}, true},
		{[]string{"cp", "-", "demo@main:/tmp"}, true},
		{[]string{"cp", "local", "demo@main:/tmp"}, false},
		{[]string{"cp", "demo@main:/tmp", "-"}, false},
		{[]string{"load"}, true},
		{[]string{"load", "--platform", "linux/amd64"}, true},
		{[]string{"load", "-i", "/tmp/images.tar"}, false},
		{[]string{"image", "load"}, true},
		{[]string{"image", "load", "--input=/tmp/images.tar"}, false},
		{[]string{"restore", "--name", "copy", "-"}, true},
		{[]string{"restore", "--name", "copy", "/tmp/state.ttc"}, false},
		{[]string{"exec", "ls", "demo"}, false},
		{[]string{"exec", "demo@main", "true"}, false},
		{[]string{"logs", "-f", "demo"}, false},
		// A guest command's arguments are not the run's or the exec's.
		{[]string{"run", "alpine", "ls", "-li"}, false},
		{[]string{"container", "run", "-e", "A=1", "alpine", "grep", "-i", "x"}, false},
		{[]string{"exec", "--env", "I=1", "demo@main", "grep", "-i", "x"}, false},
		{[]string{"exec", "--env", "I=1", "-i", "demo@main", "sh"}, true},
		{[]string{"start", "--a", "--i", "demo"}, true},
		{[]string{"run", "-ip", "10.0.0.5", "alpine", "ls"}, false},
	} {
		if got := daemonCommandUsesStdin(test.args); got != test.want {
			t.Errorf("daemonCommandUsesStdin(%q)=%t, want %t", test.args, got, test.want)
		}
	}
}

func TestDaemonCommandUsesTerminalControl(t *testing.T) {
	for _, test := range []struct {
		args []string
		want bool
	}{
		{[]string{"attach", "demo@main"}, true},
		{[]string{"container", "attach", "demo@main"}, true},
		{[]string{"exec", "-td", "demo@main", "sh"}, true},
		{[]string{"exec", "--tty", "demo@main", "sh"}, true},
		{[]string{"exec", "ls", "demo@main"}, false},
		{[]string{"run", "-itd", "alpine"}, true},
		{[]string{"run", "--detach", "alpine"}, false},
		{[]string{"start", "-a", "demo@main"}, true},
		{[]string{"start", "demo@main"}, false},
		{[]string{"logs", "-f", "demo@main"}, false},
		{[]string{"run", "alpine", "ls", "-t"}, false},
		{[]string{"run", "-e", "T=1", "-t", "alpine"}, true},
		{[]string{"exec", "demo@main", "ls", "-t"}, false},
	} {
		if got := daemonCommandUsesTerminalControl(test.args); got != test.want {
			t.Errorf("daemonCommandUsesTerminalControl(%q)=%t, want %t", test.args, got, test.want)
		}
	}
}

func TestDaemonTerminalControlStreamsWithoutGuestStdin(t *testing.T) {
	request := daemonRequest{TerminalControl: true}
	if !request.streamsClientFrames() {
		t.Fatal("terminal control did not keep client frames routable")
	}
	if request.Stdin {
		t.Fatal("terminal control unexpectedly enabled guest stdin")
	}
}

func TestNormalizeDaemonImageArchivePaths(t *testing.T) {
	workingDirectory, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		args []string
		want []string
	}{
		{[]string{"load", "-i", "images.tar"}, []string{"load", "-i", filepath.Join(workingDirectory, "images.tar")}},
		{[]string{"image", "load", "--input=images.tar.gz"}, []string{"image", "load", "--input=" + filepath.Join(workingDirectory, "images.tar.gz")}},
		{[]string{"save", "-o=out.tar", "alpine"}, []string{"save", "-o=" + filepath.Join(workingDirectory, "out.tar"), "alpine"}},
		{[]string{"image", "save", "--output", "/tmp/out.tar", "alpine"}, []string{"image", "save", "--output", "/tmp/out.tar", "alpine"}},
		{[]string{"load"}, []string{"load"}},
		{[]string{"pull", "alpine"}, []string{"pull", "alpine"}},
	} {
		got, err := normalizeDaemonImageArchivePaths(test.args)
		if err != nil {
			t.Errorf("normalizeDaemonImageArchivePaths(%q): %v", test.args, err)
			continue
		}
		if !reflect.DeepEqual(got, test.want) {
			t.Errorf("normalizeDaemonImageArchivePaths(%q)=%q, want %q", test.args, got, test.want)
		}
	}
}

func TestDaemonCommandNeedsMutationLock(t *testing.T) {
	for _, test := range []struct {
		args []string
		want bool
	}{
		{[]string{"fork", "--check", "demo"}, true},
		{[]string{"pause", "demo"}, true},
		{[]string{"container", "restart", "demo"}, true},
		{[]string{"image", "rm", "alpine"}, true},
		{[]string{"tag", "alpine", "mine"}, true},
		{[]string{"image", "tag", "alpine", "mine"}, true},
		{[]string{"image", "pull", "alpine"}, true},
		{[]string{"load"}, true},
		{[]string{"image", "load"}, true},
		{[]string{"save", "alpine"}, true},
		{[]string{"image", "save", "alpine"}, true},
		{[]string{"commit", "demo@main", "local/demo:latest"}, true},
		{[]string{"rm", "demo@child"}, true},
		{[]string{"port", "publish", "demo@main", "8080:80"}, true},
		{[]string{"port", "unpublish", "demo@main", "8080:80"}, true},
		{[]string{"port", "ls", "demo"}, false},
		{[]string{"run", "-d", "alpine"}, true},
		{[]string{"run", "--detach=false", "alpine"}, false},
		{[]string{"run", "alpine"}, false},
		{[]string{"run", "alpine", "date", "-d", "@0"}, false},
		{[]string{"container", "run", "--rm", "alpine", "sh", "-c", "sleep 1", "-d"}, false},
		{[]string{"run", "--name", "web", "-d", "alpine", "top", "-d", "1"}, true},
		// The spellings that ttcd's parsing takes, and no more.
		{[]string{"run", "--d", "alpine"}, true},
		{[]string{"run", "-dns", "1.1.1.1", "alpine"}, false},
		{[]string{"start", "--a", "demo"}, false},
		{[]string{"start", "demo"}, true},
		{[]string{"start", "-ai", "demo"}, false},
		{[]string{"start", "--attach=false", "demo"}, true},
		{[]string{"cp", "local", "demo@main:/tmp"}, true},
		{[]string{"cp", "demo@main:/tmp", "local"}, true},
		{[]string{"checkpoint", "demo@main", "/tmp/demo.ttc"}, true},
		{[]string{"restore", "--name", "recovered", "/tmp/demo.ttc"}, true},
		{[]string{"exec", "-d", "demo@main", "true"}, false},
		{[]string{"logs", "-f", "demo@main"}, false},
		{[]string{"wait", "demo@main"}, false},
	} {
		if got := daemonCommandNeedsMutationLock(test.args); got != test.want {
			t.Errorf("daemonCommandNeedsMutationLock(%q)=%t, want %t", test.args, got, test.want)
		}
	}
}

func TestDaemonCommandNeedsMutationJournal(t *testing.T) {
	for _, test := range []struct {
		args []string
		want bool
	}{
		{[]string{"cp", "local", "demo@main:/tmp"}, true},
		{[]string{"cp", "-", "demo@main:/tmp"}, true},
		{[]string{"cp", "demo@main:/tmp", "local"}, false},
		{[]string{"cp", "demo@main:/tmp", "-"}, false},
		{[]string{"fork", "demo@main", "demo@child"}, true},
		{[]string{"checkpoint", "demo@main", "/tmp/demo.ttc"}, false},
		{[]string{"restore", "--name", "recovered", "/tmp/demo.ttc"}, true},
		{[]string{"pull", "alpine"}, false},
		{[]string{"image", "pull", "alpine"}, false},
		{[]string{"load"}, false},
		{[]string{"image", "load"}, false},
		{[]string{"save", "alpine"}, false},
		{[]string{"image", "save", "alpine"}, false},
		{[]string{"commit", "demo@main", "local/demo:latest"}, false},
		{[]string{"logs", "demo@main"}, false},
	} {
		if got := daemonCommandNeedsMutationJournal(test.args); got != test.want {
			t.Errorf("daemonCommandNeedsMutationJournal(%q)=%t, want %t", test.args, got, test.want)
		}
	}
}

func TestDaemonMutationLocksAreScopedByDataRoot(t *testing.T) {
	server := &daemonServer{}
	root := filepath.Join(t.TempDir(), "state")
	unlockFirst := server.lockDataRoot(root)

	secondAcquired := make(chan func(), 1)
	go func() {
		secondAcquired <- server.lockDataRoot(root)
	}()
	select {
	case unlock := <-secondAcquired:
		unlock()
		t.Fatal("a second request acquired the same data-root lock")
	case <-time.After(50 * time.Millisecond):
	}
	unlockOther := server.lockDataRoot(root + "-other")
	unlockOther()

	unlockFirst()
	select {
	case unlock := <-secondAcquired:
		unlock()
	case <-time.After(5 * time.Second):
		t.Fatal("lifecycle operation remained blocked after unlock")
	}
}

func TestDaemonLifecycleReadsDoNotEnterMutationJournal(t *testing.T) {
	for _, args := range [][]string{{"ps", "-a"}, {"ls", "--json"}, {"inspect", "demo@main"}, {"container", "stats", "demo@main"}, {"run", "alpine"}, {"run", "alpine", "ls", "-d"}, {"start", "-a", "demo@main"}, {"start", "--a", "demo@main"}} {
		if !daemonCommandReadsLifecycle(args) {
			t.Errorf("%v does not take the lifecycle lock", args)
		}
		if daemonCommandNeedsMutationJournal(args) {
			t.Errorf("%v unnecessarily enters the mutation journal", args)
		}
	}
	for _, args := range [][]string{{"run", "-d", "alpine"}, {"run", "--d", "alpine"}, {"start", "demo@main"}, {"ps", "-a"}} {
		if got := daemonCommandReleasesLifecycleAfterStart(args); got {
			t.Errorf("%v unexpectedly releases an attached lifecycle lock", args)
		}
	}
}

// Listings may run without the lifecycle lock, rather than wait for a long
// mutation to release it; sizing, and anything that mutates, may not.
func TestDaemonInventoryListingsMayRunWithoutTheLock(t *testing.T) {
	for _, args := range [][]string{{"ps", "-a"}, {"ls", "--json"}, {"inspect", "demo"}, {"container", "inspect", "-f", "{{.SizeRw}}", "demo"}, {"top", "demo@main"}, {"container", "ls"}} {
		if !daemonCommandListsInventory(args) {
			t.Errorf("%v must be able to list without the lifecycle lock", args)
		}
	}
	for _, args := range [][]string{{"ps", "--size"}, {"ps", "-as"}, {"inspect", "-s", "demo"}, {"container", "inspect", "demo", "--size"}, {"ps", "--s"}, {"inspect", "--s", "demo"}, {"stats", "demo@main"}, {"diff", "demo@main"}, {"rm", "demo"}, {"dehydrate", "demo"}} {
		if daemonCommandListsInventory(args) {
			t.Errorf("%v must not run without the lifecycle lock", args)
		}
	}
	server := &daemonServer{}
	root := t.TempDir()
	unlock := server.lockDataRoot(root)
	if _, locked := server.tryLockDataRoot(root); locked {
		t.Fatal("tryLockDataRoot took a held lock")
	}
	unlock()
	unlock, locked := server.tryLockDataRoot(root)
	if !locked {
		t.Fatal("tryLockDataRoot did not take a free lock")
	}
	unlock()
}

func TestDaemonStdinLeaseRejectsAndTakesOver(t *testing.T) {
	server := &daemonServer{}
	cancelOld := make(chan struct{})
	releaseOld, err := server.acquireStdinLease("root\x00demo", false, func() { close(cancelOld) })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := server.acquireStdinLease("root\x00demo", false, func() {}); err == nil || !strings.Contains(err.Error(), "--takeover") {
		t.Fatalf("second lease error=%v", err)
	}

	released := make(chan struct{})
	go func() {
		<-cancelOld
		releaseOld()
		close(released)
	}()
	releaseSecond, err := server.acquireStdinLease("root\x00demo", true, func() {})
	if err != nil {
		t.Fatalf("takeover: %v", err)
	}
	select {
	case <-released:
	case <-time.After(5 * time.Second):
		t.Fatal("old stdin owner was not detached")
	}
	releaseSecond()
}

func TestDaemonAttachTakeoverParsing(t *testing.T) {
	clean, key, takeover, err := daemonAttachStdinLease(options{}, []string{"attach", "-i", "--takeover", "--no-stdout"}, true)
	if err != nil || key != "" || !takeover || strings.Contains(strings.Join(clean, " "), "takeover") {
		t.Fatalf("takeover parse=(%q, %q, %t, %v)", clean, key, takeover, err)
	}
	if _, _, _, err := daemonAttachStdinLease(options{}, []string{"attach", "--takeover", "demo"}, false); err == nil {
		t.Fatal("takeover without interactive stdin was accepted")
	}
	clean, key, takeover, err = daemonAttachStdinLease(options{}, []string{"run", "image", "--takeover"}, false)
	if err != nil || key != "" || takeover || !strings.Contains(strings.Join(clean, " "), "--takeover") {
		t.Fatalf("non-attach args were modified: (%q, %q, %t, %v)", clean, key, takeover, err)
	}
}

func TestDaemonVersionedCommandTransport(t *testing.T) {
	socket := shortDaemonTestSocket(t)
	dataRoot := t.TempDir()
	done := make(chan error, 1)
	go func() {
		done <- serveDaemon(socket, defaultRuntimePlatform, true, hostKernelCompatibility{release: "6.8.0"}, dataRoot, "/runtime", "/runsc", ttcvolume.Capability{Mode: ttcvolume.CopyModeFull}, io.Discard, io.Discard)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		conn, err := connectDaemon(socket)
		if err == nil {
			conn.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("daemon did not become ready: %v", err)
		}
		time.Sleep(time.Millisecond)
	}

	exchange := func(request daemonRequest) (int, string, string) {
		t.Helper()
		conn, err := connectDaemon(socket)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		var stdout, stderr bytes.Buffer
		status, err := exchangeDaemon(conn, request, strings.NewReader(""), &stdout, &stderr)
		if err != nil {
			t.Fatalf("exchangeDaemon: %v", err)
		}
		return status, stdout.String(), stderr.String()
	}

	status, stdout, stderr := exchange(daemonRequest{
		Version: daemonAPIVersion,
		Action:  "command",
		Args:    []string{"completion", "bash"},
	})
	if status != 0 || !strings.Contains(stdout, "_ttc_completion()") || stderr != "" {
		t.Fatalf("completion response: status=%d stdout=%q stderr=%q", status, stdout, stderr)
	}

	status, stdout, stderr = exchange(daemonRequest{Version: daemonAPIVersion, Action: "ping"})
	if status != 0 ||
		!strings.Contains(stdout, `"build_id":"`+version.Version()+`"`) ||
		!strings.Contains(stdout, `"features":["batch-fork"`) ||
		!strings.Contains(stdout, `"filesystem-object-paging"`) ||
		strings.Contains(stdout, `"filesystem-range-paging"`) ||
		!strings.Contains(stdout, `"runtime_platform":"`+defaultRuntimePlatform+`"`) ||
		!strings.Contains(stdout, `"isolation_mode":"unsafe-no-host-isolation"`) ||
		!strings.Contains(stdout, `"unsafe_no_host_isolation":true`) ||
		!strings.Contains(stdout, `"host_kernel_release":"6.8.0"`) ||
		!strings.Contains(stdout, `"host_gso_enabled":true`) ||
		!strings.Contains(stdout, `"data_root":"`+dataRoot+`"`) ||
		!strings.Contains(stdout, `"volume_copy_mode":"full-copy"`) ||
		stderr != "" {
		t.Fatalf("daemon mode status: status=%d stdout=%q stderr=%q", status, stdout, stderr)
	}
	status, _, stderr = exchange(daemonRequest{Version: daemonAPIVersion, ClientBuildID: "different-build", Action: "ping"})
	if status == 0 || !strings.Contains(stderr, "does not match daemon build") {
		t.Fatalf("build mismatch response: status=%d stderr=%q", status, stderr)
	}
	requestID, err := newDaemonRequestID()
	if err != nil {
		t.Fatal(err)
	}
	mutation := daemonRequest{
		Version: daemonAPIVersion, Action: "command", RequestID: requestID,
		Args: []string{"image", "rm", "missing"},
	}
	status, firstStdout, stderr := exchange(mutation)
	if status == 0 || firstStdout != "" || stderr == "" {
		t.Fatalf("first mutation: status=%d stdout=%q stderr=%q", status, firstStdout, stderr)
	}
	firstStatus, firstStderr := status, stderr
	status, replayStdout, stderr := exchange(mutation)
	if status != firstStatus || replayStdout != firstStdout || stderr != firstStderr {
		t.Fatalf("replayed mutation: status=%d stdout=%q stderr=%q, want status=%d stdout=%q stderr=%q", status, replayStdout, stderr, firstStatus, firstStdout, firstStderr)
	}
	records, err := listDaemonMutations(dataRoot, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 1 {
		t.Fatalf("idempotent replay recorded %d mutations, want 1", len(records))
	}
	// A command in its container form runs, and is journaled, in its bare
	// form, which a cluster routes (see bareDaemonCommand).
	containerRequestID, err := newDaemonRequestID()
	if err != nil {
		t.Fatal(err)
	}
	exchange(daemonRequest{
		Version: daemonAPIVersion, Action: "command", RequestID: containerRequestID,
		Args: []string{"container", "stop", "missing@main"},
	})
	records, err = listDaemonMutations(dataRoot, "")
	if err != nil {
		t.Fatal(err)
	}
	journaled := false
	for _, record := range records {
		if record.RequestID == containerRequestID {
			journaled = true
			if want := []string{"stop", "missing@main"}; !reflect.DeepEqual(record.Command, want) {
				t.Fatalf("container stop was journaled as %q, want %q", record.Command, want)
			}
		}
	}
	if !journaled {
		t.Fatalf("container stop was not journaled: %+v", records)
	}

	status, _, stderr = exchange(daemonRequest{Version: daemonAPIVersion + 1, Action: "ping"})
	if status != 1 || !strings.Contains(stderr, "unsupported API version") {
		t.Fatalf("version rejection: status=%d stderr=%q", status, stderr)
	}

	status, _, stderr = exchange(daemonRequest{Version: daemonAPIVersion + 100, ClientBuildID: "different-build", Action: "stop"})
	if status != 0 || stderr != "" {
		t.Fatalf("stop response: status=%d stderr=%q", status, stderr)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serveDaemon: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("daemon did not stop")
	}
}

func TestBareDaemonCommand(t *testing.T) {
	for _, test := range []struct {
		args, want []string
	}{
		{args: []string{"container", "start", "--node=node-c", "demo@main"}, want: []string{"start", "--node=node-c", "demo@main"}},
		{args: []string{"container", "restart", "-t", "1", "demo@x"}, want: []string{"restart", "-t", "1", "demo@x"}},
		{args: []string{"container", "run", "-d", "alpine"}, want: []string{"run", "-d", "alpine"}},
		{args: []string{"container", "stop", "demo@x"}, want: []string{"stop", "demo@x"}},
		{args: []string{"container", "ps", "-a"}, want: []string{"ps", "-a"}},
		// Bare, these are other commands: inspect of anything, ls of
		// families.
		{args: []string{"container", "inspect", "demo"}, want: []string{"container", "inspect", "demo"}},
		{args: []string{"container", "ls", "-a"}, want: []string{"container", "ls", "-a"}},
		{args: []string{"container"}, want: []string{"container"}},
		{args: []string{"start", "demo@main"}, want: []string{"start", "demo@main"}},
		{args: []string{"volume", "rm", "data"}, want: []string{"volume", "rm", "data"}},
		{args: []string{"image", "rm", "alpine"}, want: []string{"image", "rm", "alpine"}},
	} {
		if got := bareDaemonCommand(test.args); !reflect.DeepEqual(got, test.want) {
			t.Errorf("bareDaemonCommand(%q)=%q, want %q", test.args, got, test.want)
		}
	}
}

func TestExtractPlacementNode(t *testing.T) {
	for _, test := range []struct {
		name string
		args []string
		want []string
		node string
	}{
		{name: "run", args: []string{"run", "--node", "node-b", "--name", "demo", "alpine", "echo"}, want: []string{"run", "--name", "demo", "alpine", "echo"}, node: "node-b"},
		{name: "create", args: []string{"create", "--node", "node-b", "--name", "demo", "alpine", "echo"}, want: []string{"create", "--name", "demo", "alpine", "echo"}, node: "node-b"},
		{name: "container start", args: []string{"container", "start", "--node=node-c", "demo@main"}, want: []string{"container", "start", "demo@main"}, node: "node-c"},
		{name: "restore", args: []string{"restore", "--name", "copy", "--node", "node-b", "/tmp/state.ttc"}, want: []string{"restore", "--name", "copy", "/tmp/state.ttc"}, node: "node-b"},
		{name: "guest argument", args: []string{"run", "alpine", "tool", "--node", "guest-value"}, want: []string{"run", "alpine", "tool", "--node", "guest-value"}},
		{name: "explicit separator", args: []string{"run", "--node", "node-b", "alpine", "--", "--node", "guest-value"}, want: []string{"run", "alpine", "--", "--node", "guest-value"}, node: "node-b"},
		{name: "after GPU options", args: []string{"run", "--gfx-fork", "snapshot", "--nvproxy-fork", "device-lost", "--node", "node-b", "alpine"}, want: []string{"run", "--gfx-fork", "snapshot", "--nvproxy-fork", "device-lost", "alpine"}, node: "node-b"},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, node, err := extractPlacementNode(test.args)
			if err != nil || node != test.node || !reflect.DeepEqual(got, test.want) {
				t.Fatalf("extractPlacementNode(%q)=(%q, %q, %v), want (%q, %q, nil)", test.args, got, node, err, test.want, test.node)
			}
		})
	}
	if _, _, err := extractPlacementNode([]string{"start", "--node", "a", "--node", "b", "demo@main"}); err == nil || !strings.Contains(err.Error(), "conflicting") {
		t.Fatalf("conflicting placement error=%v", err)
	}
}

func TestForkPlacementIsSelectedByForkCommand(t *testing.T) {
	if daemonCommandNeedsPlacementAdmission([]string{"fork", "--node", "node-b", "demo@main", "child"}) {
		t.Fatal("fork was pre-routed as placement admission; --node is its destination")
	}
	if !daemonCommandNeedsPlacementAdmission([]string{"rehydrate", "--node", "node-b", "demo@main"}) {
		t.Fatal("rehydrate must retain placement admission routing")
	}
}

func TestConsumeDaemonClusterOptions(t *testing.T) {
	args := []string{
		"--cluster-listen=127.0.0.1:7443",
		"--cluster-node-id", "node-a",
		"--cluster-repository-id", "repo",
		"--cluster-advertise", "node-a.example:0",
		"--cluster-memory-target", "8GiB",
		"--cluster-auto-rebalance",
		"--cluster-capacity-command", "/usr/bin/provision-ttc",
		"--cluster-lease", "30s",
		"--cluster-max-transactions", "17",
		"--cluster-page-listen", "0.0.0.0:0",
		"--cluster-page-advertise", "node-a.example:0",
		"--cluster-transfer-bytes", "131072",
		"--cluster-max-outstanding-bytes", "8388608",
		"--cluster-max-parallel", "8",
		"--cluster-ack-batch-pages", "128",
		"--cluster-ack-interval", "250us",
		"--cluster-prefetch", "adaptive",
		"--cluster-push", "eager-drain",
	}
	opts := defaultDaemonClusterOptions()
	for len(args) != 0 {
		consumed, err := consumeDaemonClusterOption(args, &opts)
		if err != nil {
			t.Fatal(err)
		}
		if consumed == 0 {
			t.Fatalf("option was not consumed: %q", args[0])
		}
		args = args[consumed:]
	}
	if !opts.Configured || opts.Listen != "127.0.0.1:7443" || opts.NodeID != "node-a" ||
		opts.RepositoryID != "repo" || opts.Advertise != "node-a.example:0" ||
		opts.MemoryTarget != 8<<30 || !opts.AutoRebalance || opts.CapacityCommand != "/usr/bin/provision-ttc" || opts.LeaseDuration != 30*time.Second || opts.MaxTransactions != 17 || opts.PageListen != "0.0.0.0:0" ||
		opts.PageAdvertise != "node-a.example:0" || opts.PagingPolicy.TransferBytes != 128<<10 ||
		opts.PagingPolicy.MaxOutstandingBytes != 8<<20 || opts.PagingPolicy.MaxConcurrency != 8 ||
		opts.PagingPolicy.AckBatchPages != 128 || opts.PagingPolicy.AckInterval != 250*time.Microsecond ||
		opts.PagingPolicy.Prefetch != ttcpolicy.PrefetchAdaptive || !opts.PagingPolicy.Adaptive ||
		opts.PagingPolicy.Push != ttcpolicy.PushEagerDrain {
		t.Fatalf("cluster options=%+v", opts)
	}
	if node, url, name, err := parseClusterPeer("node-b=10.0.0.2:7443"); err != nil || node != "node-b" || url != "http://10.0.0.2:7443" || name != "" {
		t.Fatalf("parseClusterPeer=(%q, %q, %q, %v)", node, url, name, err)
	}
}

func TestDefaultClusterTransactionCapacitySupportsHighFanout(t *testing.T) {
	if got := defaultDaemonClusterOptions().MaxTransactions; got < 1024 {
		t.Fatalf("default max transactions=%d, want at least 1024 for batch remote fork", got)
	}
}

// Every node of a cluster starts alike: its shared root anchors the cluster.
func TestSimpleClusterOptions(t *testing.T) {
	opts := defaultDaemonClusterOptions()
	args := []string{"--node", "node-a", "--listen", "127.0.0.1:7443", "--advertise", "node-a.example:7443", "--memory-target", "8GiB"}
	for len(args) != 0 {
		consumed, err := consumeDaemonClusterOption(args, &opts)
		if err != nil || consumed == 0 {
			t.Fatalf("consuming %q: consumed=%d err=%v", args[0], consumed, err)
		}
		args = args[consumed:]
	}
	roots := daemonRoots{shared: t.TempDir(), local: t.TempDir()}
	if err := resolveSimpleClusterOptions(&opts, roots); err != nil {
		t.Fatal(err)
	}
	if !opts.Configured || opts.NodeID != "node-a" || opts.MemoryTarget != 8<<30 || opts.Listen != "127.0.0.1:7443" || opts.Advertise != "node-a.example:7443" || opts.RepositoryID == "" || !opts.RepositoryGenerated {
		t.Fatalf("simple cluster options=%+v", opts)
	}
	// A node finds the repository of a shared root that has one.
	if err := prepareDaemonStorageRoot(roots.shared, daemonRootRoleClusterShared, "repo-found", ""); err != nil {
		t.Fatal(err)
	}
	found := defaultDaemonClusterOptions()
	found.Configured, found.NodeID = true, "node-b"
	if err := resolveSimpleClusterOptions(&found, roots); err != nil || found.RepositoryID != "repo-found" || found.RepositoryGenerated {
		t.Fatalf("options=%+v, %v, want repo-found", found, err)
	}
	for _, gone := range [][]string{{"--cluster-init"}, {"--cluster-join", "node-a.example:7443"}, {"--cluster-join=node-a.example:7443"}, {"--cluster-peer", "node-b=10.0.0.2:7443"}} {
		if _, err := consumeDaemonClusterOption(gone, &found); err == nil || !strings.Contains(err.Error(), "is gone") {
			t.Fatalf("consuming %q: %v, want it gone", gone, err)
		}
	}
}

func TestReadClusterSharedRootMarkerWaitsForInitialization(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "shared")
	created := make(chan error, 1)
	go func() {
		time.Sleep(50 * time.Millisecond)
		created <- prepareDaemonStorageRoot(root, daemonRootRoleClusterShared, "repo-visible", "")
	}()
	started := time.Now()
	marker, err := readClusterSharedRootMarker(root, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-created; err != nil {
		t.Fatal(err)
	}
	if marker.RepositoryID != "repo-visible" {
		t.Fatalf("marker=%+v", marker)
	}
	if elapsed := time.Since(started); elapsed < 40*time.Millisecond {
		t.Fatalf("marker read returned before delayed initialization: %v", elapsed)
	}
}

func TestReadClusterSharedRootMarkerTimeout(t *testing.T) {
	root := filepath.Join(t.TempDir(), "missing")
	started := time.Now()
	_, err := readClusterSharedRootMarker(root, 25*time.Millisecond)
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read error=%v, want ENOENT", err)
	}
	if elapsed := time.Since(started); elapsed < 20*time.Millisecond {
		t.Fatalf("missing marker returned before visibility grace: %v", elapsed)
	}
}

func TestControlOnlyClusterOptions(t *testing.T) {
	shared := t.TempDir()
	if err := prepareDaemonStorageRoot(shared, daemonRootRoleClusterShared, "repo-control", ""); err != nil {
		t.Fatal(err)
	}
	roots := daemonRoots{shared: shared, local: shared}
	opts := defaultDaemonClusterOptions()
	args := []string{"--control-only", "--node", "login-gateway"}
	for len(args) != 0 {
		consumed, err := consumeDaemonClusterOption(args, &opts)
		if err != nil || consumed == 0 {
			t.Fatalf("consuming %q: consumed=%d err=%v", args[0], consumed, err)
		}
		args = args[consumed:]
	}
	if err := resolveSimpleClusterOptions(&opts, roots); err != nil {
		t.Fatal(err)
	}
	if !opts.ControlOnly || opts.NodeID != "login-gateway" || opts.RepositoryID != "repo-control" || opts.Listen != "" || opts.Advertise != "" || opts.PageListen != "" || opts.PageAdvertise != "" {
		t.Fatalf("control-only options=%+v", opts)
	}

	for _, test := range []struct {
		name string
		edit func(*daemonClusterOptions)
		want string
	}{
		{name: "listen", edit: func(o *daemonClusterOptions) { o.Listen = "0.0.0.0:7443" }, want: "outbound-only"},
		{name: "advertise", edit: func(o *daemonClusterOptions) { o.Advertise = "login.example:7443" }, want: "outbound-only"},
		{name: "capacity", edit: func(o *daemonClusterOptions) { o.MemoryTarget = 1 << 30 }, want: "capacity"},
	} {
		t.Run(test.name, func(t *testing.T) {
			bad := defaultDaemonClusterOptions()
			bad.ControlOnly, bad.Configured = true, true
			bad.Peers = []string{"seed=compute-a.example:7443"}
			bad.NodeID = "login-gateway"
			test.edit(&bad)
			if err := resolveSimpleClusterOptions(&bad, roots); err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("resolve error=%v, want substring %q", err, test.want)
			}
		})
	}
}

// TestClusterAuthToken makes a cluster's token in its shared root once, keeps
// it readable by the root's owner alone, and refuses a token too short.
func TestClusterAuthToken(t *testing.T) {
	root := t.TempDir()
	token, err := clusterAuthToken(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := hex.DecodeString(token); err != nil || len(token) != 64 {
		t.Fatalf("token %q, want 32 bytes in hexadecimal", token)
	}
	path := filepath.Join(root, clusterTokenFile)
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("token file: %v, %v", info, err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if again, err := clusterAuthToken(root); err != nil || again != token {
		t.Fatalf("token read again: %q, %v; want %q", again, err, token)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("token file after a read: %v, %v", info, err)
	}
	if err := os.WriteFile(path, []byte("short\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := clusterAuthToken(root); err == nil {
		t.Fatal("a short token was taken")
	}
}

func TestPrepareControlOnlyClusterProbesComputeSeed(t *testing.T) {
	var gotNode string
	seed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotNode = r.Header.Get("X-TTC-Node")
		if r.URL.Path != "/v1/daemon" {
			http.NotFound(w, r)
			return
		}
		var request daemonRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if request.Action != "ping" || request.ClientBuildID != version.Version() {
			http.Error(w, "unexpected probe", http.StatusBadRequest)
			return
		}
		payload, _ := json.Marshal(map[string]any{
			"build_id": version.Version(),
			"cluster": map[string]any{"capabilities": cluster.Capabilities{
				NodeID: "compute-a", RepositoryID: "repo-control",
			}},
		})
		var mu sync.Mutex
		_ = writeDaemonFrame(w, &mu, daemonFrameStdout, append(payload, '\n'))
		_ = writeDaemonStatus(w, &mu, 0)
	}))
	defer seed.Close()

	opts := defaultDaemonClusterOptions()
	opts.Configured, opts.ControlOnly = true, true
	opts.NodeID, opts.RepositoryID = "login-gateway", "repo-control"
	opts.AuthToken = "test-cluster-token"
	opts.Peers = []string{"seed=" + strings.TrimPrefix(seed.URL, "http://")}
	control, err := prepareControlOnlyCluster(opts, "/shared/ttc")
	if err != nil {
		t.Fatal(err)
	}
	if gotNode != "login-gateway" || len(control.peerSnapshot()) != 1 || control.repositoryID != "repo-control" {
		t.Fatalf("probe node=%q control=%+v", gotNode, control)
	}
	opts.RepositoryID = "another-repository"
	if _, err := prepareControlOnlyCluster(opts, "/shared/ttc"); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("mismatched repository error=%v", err)
	}
}

// gatewayPlacements are the placements of family app, by name, that
// fakeGatewayRouter's authority answers with.
var gatewayPlacements = map[string]cluster.PlacementRecord{
	"main": {FamilyID: "family", FamilyName: "app", BranchID: "main", PhysicalContainer: "physical", PhysicalBranch: "main", OwnerNode: "compute-a", OwnerIncarnation: "boot-a", State: cluster.PlacementRunning},
	"x":    {FamilyID: "family", FamilyName: "app", BranchID: "x", State: cluster.PlacementUnplaced},
}

// fakeGatewayRouter is a control-only gateway's published-port router, whose
// one compute node answers every read of the authority with placements, and
// the count of those reads.
func fakeGatewayRouter(t *testing.T, placements map[string]cluster.PlacementRecord) (controlOnlyPortIngressRouter, *atomic.Int32) {
	t.Helper()
	queries := new(atomic.Int32)
	authority := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		queries.Add(1)
		_ = json.NewEncoder(w).Encode(cluster.AuthorityState{Placements: placements})
	}))
	t.Cleanup(authority.Close)
	client, err := cluster.NewPlainClient(authority.URL, "login-gateway", "test-cluster-token", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	control := &controlOnlyCluster{nodeID: "login-gateway", peers: []controlOnlyPeer{{nodeID: "compute-a", url: authority.URL, client: client}}}
	return controlOnlyPortIngressRouter{cluster: control, root: t.TempDir()}, queries
}

// A control-only gateway, which runs a port command itself, tells whether a
// branch whose published ports a port ls lists exists from a read of the
// authority's placements, whatever the branch's state.
func TestControlOnlyPortBranchExists(t *testing.T) {
	router, queries := fakeGatewayRouter(t, gatewayPlacements)
	gateway := &runtimeBackend{portIngress: newRoutedPortIngressManager(router)}
	for _, tc := range []struct {
		target  selector
		wantErr string
	}{
		{target: selector{container: "app", branch: "main"}},
		{target: selector{container: "app", branch: "x"}},
		{target: selector{container: "family", branch: "x"}},
		{target: selector{container: "app", branch: "nosuch"}, wantErr: "branch app@nosuch does not exist"},
		{target: selector{container: "web", branch: "main"}, wantErr: `container "web" does not exist`},
	} {
		before := queries.Load()
		err := gateway.portBranchExists(tc.target)
		if tc.wantErr == "" && err != nil || tc.wantErr != "" && (err == nil || err.Error() != tc.wantErr) {
			t.Errorf("portBranchExists(%s)=%v, want %q", tc.target, err, tc.wantErr)
		}
		if queries.Load() != before+1 {
			t.Errorf("portBranchExists(%s) read the authority %d times, want once", tc.target, queries.Load()-before)
		}
	}
	unavailable := &runtimeBackend{portIngress: newRoutedPortIngressManager(controlOnlyPortIngressRouter{})}
	if err := unavailable.portBranchExists(selector{container: "app", branch: "main"}); err == nil || err.Error() != "control-only cluster is unavailable" {
		t.Errorf("portBranchExists with no cluster=%v", err)
	}
}

// A port command of a family that does not exist is refused on a control-only
// gateway as every other command of one is, where a port publish said the
// branch did not exist; one of a branch its family lacks, as one of a branch
// that does not exist.
func TestControlOnlyPortCommandsOfAFamilyThatDoesNotExist(t *testing.T) {
	router, _ := fakeGatewayRouter(t, gatewayPlacements)
	manager := newRoutedPortIngressManager(router)
	binding := ttcbundle.PortBinding{HostIP: "127.0.0.1", HostPort: 1, ContainerPort: 80, Protocol: "tcp"}
	missing := selector{container: "nosuch", branch: "main"}
	notFound := `container "nosuch" does not exist`
	for _, tc := range []struct {
		name    string
		run     func() error
		wantErr string
	}{
		{name: "publish", run: func() error { return manager.Publish(missing, binding) }, wantErr: notFound},
		{name: "unpublish", run: func() error { return manager.Unpublish(missing, binding) }, wantErr: notFound},
		{name: "ls", run: func() error { _, err := manager.List("nosuch"); return err }, wantErr: notFound},
		{name: "resolve", run: func() error { _, err := router.Resolve(missing); return err }, wantErr: notFound},
		{name: "publish of a missing branch", run: func() error {
			return manager.Publish(selector{container: "app", branch: "nosuch"}, binding)
		}, wantErr: "branch app@nosuch does not exist"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.run()
			if err == nil || err.Error() != tc.wantErr {
				t.Fatalf("err=%v, want %q", err, tc.wantErr)
			}
			if tc.wantErr == notFound && !errors.Is(err, os.ErrNotExist) {
				t.Errorf("err=%v is not os.ErrNotExist", err)
			}
		})
	}
}

// Between holders, a join asks again.
func TestJoinAuthorityWaitsForAHolder(t *testing.T) {
	calls := 0
	seed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/authority/join" {
			http.NotFound(w, r)
			return
		}
		calls++
		w.Header().Set("Content-Type", "application/json")
		if calls < 3 {
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error":      "the TTC cluster authority has no holder",
				"not_holder": true,
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"node_id": "joining"})
	}))
	defer seed.Close()
	client, err := cluster.NewPlainClient(seed.URL, "joining", "test-cluster-token", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	request := cluster.AuthorityJoinRequest{NodeID: "joining"}
	if err := joinAuthorityThroughSeed(ctx, client, request, "joining", "test-cluster-token"); err != nil {
		t.Fatal(err)
	}
	if calls != 3 {
		t.Fatalf("join calls=%d, want 3", calls)
	}
}

func TestJoinAuthorityWaitsForSeedListener(t *testing.T) {
	calls := 0
	seed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		_ = json.NewEncoder(w).Encode(map[string]string{"node_id": "joining"})
	}))
	defer seed.Close()
	client, err := cluster.NewPlainClient(seed.URL, "joining", "test-cluster-token", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	client.HTTP.Transport = &failFirstRoundTripper{remaining: 2, next: http.DefaultTransport}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	request := cluster.AuthorityJoinRequest{NodeID: "joining"}
	if err := joinAuthorityThroughSeed(ctx, client, request, "joining", "test-cluster-token"); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("successful seed calls=%d, want 1", calls)
	}
}

func TestControlOnlyClusterDiscoversComputePeers(t *testing.T) {
	var second *httptest.Server
	second = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/authority/query" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(cluster.AuthorityState{Nodes: map[string]cluster.NodeRecord{
			"compute-a": {NodeID: "compute-a", State: cluster.NodeReady, ControlURL: second.URL},
		}})
	}))
	defer second.Close()

	var seed *httptest.Server
	seed = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/daemon":
			payload, _ := json.Marshal(map[string]any{
				"build_id": version.Version(),
				"cluster": map[string]any{"capabilities": cluster.Capabilities{
					NodeID: "seed", RepositoryID: "repo-control",
				}},
			})
			var mu sync.Mutex
			_ = writeDaemonFrame(w, &mu, daemonFrameStdout, append(payload, '\n'))
			_ = writeDaemonStatus(w, &mu, 0)
		case "/v1/authority/query":
			_ = json.NewEncoder(w).Encode(cluster.AuthorityState{Nodes: map[string]cluster.NodeRecord{
				"seed":      {NodeID: "seed", State: cluster.NodeReady, ControlURL: seed.URL},
				"compute-a": {NodeID: "compute-a", State: cluster.NodeReady, ControlURL: second.URL},
			}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer seed.Close()

	opts := defaultDaemonClusterOptions()
	opts.Configured, opts.ControlOnly = true, true
	opts.NodeID, opts.RepositoryID = "login-gateway", "repo-control"
	opts.AuthToken = "test-cluster-token"
	opts.Peers = []string{"seed=" + strings.TrimPrefix(seed.URL, "http://")}
	control, err := prepareControlOnlyCluster(opts, "/shared/ttc")
	if err != nil {
		t.Fatal(err)
	}
	got := control.seedURLs()
	want := []string{second.URL, seed.URL}
	sort.Strings(want)
	if !slices.Equal(got, want) {
		t.Fatalf("discovered peers=%v, want %v", got, want)
	}
}

func TestControlOnlyClusterFollowsTheHolderRedirect(t *testing.T) {
	var leader *httptest.Server
	leader = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/authority/query" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(cluster.AuthorityState{Nodes: map[string]cluster.NodeRecord{
			"leader": {NodeID: "leader", State: cluster.NodeReady, ControlURL: leader.URL},
		}})
	}))
	defer leader.Close()

	follower := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/daemon":
			payload, _ := json.Marshal(map[string]any{
				"build_id": version.Version(),
				"cluster": map[string]any{"capabilities": cluster.Capabilities{
					NodeID: "follower", RepositoryID: "repo-control",
				}},
			})
			var mu sync.Mutex
			_ = writeDaemonFrame(w, &mu, daemonFrameStdout, append(payload, '\n'))
			_ = writeDaemonStatus(w, &mu, 0)
		case "/v1/authority/query":
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": "not the holder", "not_holder": true, "holder_id": "leader",
				"holder_control_url": leader.URL,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer follower.Close()

	opts := defaultDaemonClusterOptions()
	opts.Configured, opts.ControlOnly = true, true
	opts.NodeID, opts.RepositoryID = "login-gateway", "repo-control"
	opts.AuthToken = "test-cluster-token"
	opts.Peers = []string{"follower=" + strings.TrimPrefix(follower.URL, "http://")}
	control, err := prepareControlOnlyCluster(opts, "/shared/ttc")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := control.seedURLs(), []string{leader.URL}; !slices.Equal(got, want) {
		t.Fatalf("peers after leader redirect=%v, want %v", got, want)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	state, err := control.authorityState(ctx, cluster.AuthorityQuery{Nodes: cluster.All[string]()})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := state.Nodes["leader"]; !ok {
		t.Fatalf("redirected authority state=%+v", state.Nodes)
	}
}

// An owner refuses a command routed by a placement that another command has
// changed since, before the command does anything. The entry routes it again
// rather than give the client the refusal: it holds back the first frame of
// the answer, however the answer comes in pieces, until it knows. Any other
// answer reaches the client as it came.
func TestStaleRouteFilter(t *testing.T) {
	frames := func(write func(io.Writer, *sync.Mutex)) []byte {
		var buffer bytes.Buffer
		var mu sync.Mutex
		write(&buffer, &mu)
		return buffer.Bytes()
	}
	refusal := frames(func(w io.Writer, mu *sync.Mutex) {
		_ = writeDaemonFrame(w, mu, daemonFrameStderr, []byte("ttcd: stale routed command: branch f@b is unplaced\n"))
		_ = writeDaemonStatus(w, mu, 1)
	})
	other := frames(func(w io.Writer, mu *sync.Mutex) {
		_ = writeDaemonFrame(w, mu, daemonFrameStderr, []byte("ttcd: cannot pause f@b: branch is exited\n"))
		_ = writeDaemonStatus(w, mu, 1)
	})
	output := frames(func(w io.Writer, mu *sync.Mutex) {
		_ = writeDaemonFrame(w, mu, daemonFrameStdout, []byte("f@b\n"))
		_ = writeDaemonStatus(w, mu, 0)
	})
	for _, chunk := range []int{1, 3, 7, len(refusal)} {
		feed := func(filter *staleRouteFilter, data []byte) {
			for len(data) != 0 {
				n := min(chunk, len(data))
				if written, err := filter.Write(data[:n]); err != nil || written != n {
					t.Fatalf("writing %d bytes: %d, %v", n, written, err)
				}
				data = data[n:]
			}
		}
		var client bytes.Buffer
		filter := &staleRouteFilter{next: &client}
		feed(filter, refusal)
		if !filter.refused || client.Len() != 0 {
			t.Fatalf("in pieces of %d, a stale route's refusal: refused %t, %d bytes reached the client", chunk, filter.refused, client.Len())
		}
		if err := filter.release(); err != nil || !bytes.Equal(client.Bytes(), refusal) {
			t.Fatalf("in pieces of %d, the refusal released after the last retry: %q, %v", chunk, client.Bytes(), err)
		}
		if !protocol.StaleRouteAnswer("ttcd: stale routed command: branch f@b is unplaced\n") ||
			protocol.StaleRouteAnswer("ttcd: cannot pause f@b: branch is exited\n") ||
			protocol.StaleRouteAnswer("ttc: warning: x\nttcd: stale routed command: branch f@b is unplaced\n") ||
			protocol.StaleRouteAnswer("ttcd: stale routed command: branch f@b is unplaced\nttc: more\n") {
			t.Fatal("a client's answer was misjudged as, or not as, a stale route's refusal alone")
		}
		for _, answer := range [][]byte{other, output} {
			client.Reset()
			filter := &staleRouteFilter{next: &client}
			feed(filter, answer)
			if err := filter.release(); err != nil {
				t.Fatal(err)
			}
			if filter.refused || !bytes.Equal(client.Bytes(), answer) {
				t.Fatalf("in pieces of %d, answer %q reached the client as %q (refused %t)", chunk, answer, client.Bytes(), filter.refused)
			}
		}
	}
}

// A routed command that its node lost before answering goes to it again
// while the node may run it once: with a request ID, without streamed input,
// for a lost connection, until ownerLossWait passes.
func TestOwnerLossRetry(t *testing.T) {
	withID := daemonRequest{RequestID: "0123456789abcdef0123456789abcdef"}
	lostErr := fmt.Errorf("Post \"http://node/v1/daemon\": %w", io.EOF)
	var loss ownerLoss
	if !ownerLossRetry(withID, false, lostErr, &loss) {
		t.Error("a command with a request ID was not sent again once its node lost it")
	}
	for _, test := range []struct {
		name      string
		request   daemonRequest
		automatic bool
		err       error
	}{
		{"without a request ID", daemonRequest{}, false, lostErr},
		{"with streamed input", daemonRequest{RequestID: withID.RequestID, Stdin: true}, false, lostErr},
		{"answered with an error", withID, false, errors.New("the node refused the command")},
		{"refused by a node chosen for it", withID, true, fmt.Errorf("dial: %w", syscall.ECONNREFUSED)},
	} {
		var loss ownerLoss
		if ownerLossRetry(test.request, test.automatic, test.err, &loss) {
			t.Errorf("a command %s was sent again", test.name)
		}
	}
	loss.deadline = time.Now().Add(-time.Second)
	if ownerLossRetry(withID, false, lostErr, &loss) {
		t.Error("a command was sent again after ownerLossWait")
	}
}

func TestControlOnlyProxyInputDoesNotWaitForUnusedStdin(t *testing.T) {
	blocked := make(chan struct{})
	reader := io.Reader(readerFunc(func([]byte) (int, error) {
		<-blocked
		return 0, io.EOF
	}))
	done := make(chan string, 1)
	go func() {
		data, _ := io.ReadAll(controlOnlyProxyInput("header\n", reader, false))
		done <- string(data)
	}()
	select {
	case got := <-done:
		if got != "header\n" {
			t.Fatalf("proxy input=%q", got)
		}
	case <-time.After(time.Second):
		t.Fatal("non-streaming proxy input waited for Unix client EOF")
	}
	close(blocked)
}

type readerFunc func([]byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

func TestPrepareDaemonClusterRejectsPartialConfiguration(t *testing.T) {
	_, err := prepareDaemonCluster(daemonClusterOptions{Configured: true, Listen: "127.0.0.1:0", MaxTransactions: 1}, t.TempDir(), t.TempDir(), "systrap", io.Discard, nil)
	if err == nil || !strings.Contains(err.Error(), "requires") {
		t.Fatalf("partial cluster configuration error=%v", err)
	}
}

func TestValidateClusterCPUEnforcement(t *testing.T) {
	if err := validateClusterCPUEnforcement("systrap", false, false); err == nil || !strings.Contains(err.Error(), "CPUID faulting") || !strings.Contains(err.Error(), "--experimental-no-cpuid-faulting") {
		t.Fatalf("systrap without CPUID faulting: %v", err)
	}
	if err := validateClusterCPUEnforcement("systrap", true, false); err != nil {
		t.Fatalf("systrap with CPUID faulting: %v", err)
	}
	if err := validateClusterCPUEnforcement("systrap", false, true); err != nil {
		t.Fatalf("systrap without CPUID faulting in a cluster that waives it: %v", err)
	}
	if err := validateClusterCPUEnforcement("kvm", false, false); err != nil {
		t.Fatalf("KVM without host CPUID faulting: %v", err)
	}
}

func TestNoCPUIDFaultingOption(t *testing.T) {
	opts := defaultDaemonClusterOptions()
	if consumed, err := consumeDaemonCPUOption([]string{"--experimental-no-cpuid-faulting", "--node", "n1"}, &opts); consumed != 1 || err != nil || !opts.NoCPUIDFaulting {
		t.Fatalf("consumed=%d err=%v waived=%v", consumed, err, opts.NoCPUIDFaulting)
	}
	if err := validateNoCPUIDFaultingOption(opts); err == nil || !strings.Contains(err.Error(), "compute nodes") {
		t.Fatalf("standalone daemon with the option: %v", err)
	}
	opts.Configured = true
	if err := validateNoCPUIDFaultingOption(opts); err != nil {
		t.Fatalf("cluster node with the option: %v", err)
	}
	opts.ControlOnly = true
	if err := validateNoCPUIDFaultingOption(opts); err == nil {
		t.Fatal("control-only daemon accepted the option")
	}
}

func TestCPUProfileWithoutFaultingWarning(t *testing.T) {
	portable := daemonCPUProfile{Mode: "portable"}
	if got := cpuProfileWithoutFaultingWarning(portable, "systrap", false); !strings.Contains(got, "not the portable CPU profile") {
		t.Errorf("portable profile on a systrap host without CPUID faulting: %q", got)
	}
	for _, test := range []struct {
		profile  daemonCPUProfile
		platform string
		faulting bool
	}{
		{profile: portable, platform: "systrap", faulting: true},
		{profile: portable, platform: "kvm", faulting: false},
		{profile: daemonCPUProfile{Mode: "host"}, platform: "systrap", faulting: false},
		{profile: daemonCPUProfile{Mode: "host", NoCPUIDFaulting: true}, platform: "systrap", faulting: false},
	} {
		if got := cpuProfileWithoutFaultingWarning(test.profile, test.platform, test.faulting); got != "" {
			t.Errorf("%+v on %s, faulting %t: %q, want no warning", test.profile, test.platform, test.faulting, got)
		}
	}
}

func TestCPUTopologyOption(t *testing.T) {
	for _, test := range []struct {
		args     []string
		consumed int
		want     string
	}{
		{args: []string{"--cpu-topology", "host", "--node", "n1"}, consumed: 2, want: "host"},
		{args: []string{"--cpu-topology=Single"}, consumed: 1, want: "single"},
	} {
		opts := defaultDaemonClusterOptions()
		if consumed, err := consumeDaemonCPUOption(test.args, &opts); consumed != test.consumed || err != nil || opts.CPUTopology != test.want || !opts.CPUTopologySet {
			t.Errorf("%q: consumed=%d err=%v topology=%q set=%v", test.args, consumed, err, opts.CPUTopology, opts.CPUTopologySet)
		}
	}
	for _, args := range [][]string{{"--cpu-topology", "numa"}, {"--cpu-topology"}, {"--cpu-topology="}} {
		opts := defaultDaemonClusterOptions()
		if _, err := consumeDaemonCPUOption(args, &opts); err == nil {
			t.Errorf("%q accepted", args)
		}
	}
	opts := defaultDaemonClusterOptions()
	opts.CPUTopology, opts.CPUTopologySet = "host", true
	if err := validateCPUTopologyOption(opts); err != nil {
		t.Errorf("a daemon that runs containers: %v", err)
	}
	opts.ControlOnly = true
	if err := validateCPUTopologyOption(opts); err == nil {
		t.Error("a control-only daemon accepted --cpu-topology")
	}
}

func TestResolveDaemonCPUTopology(t *testing.T) {
	for _, mode := range []string{"", cputopology.Single} {
		if got, err := resolveDaemonCPUTopology(mode, ""); err != nil || got.Mode != cputopology.Single || cpuTopologyAnnotation(got) != "" {
			t.Errorf("resolveDaemonCPUTopology(%q) = (%+v, %v), want the single topology, which needs no annotation", mode, got, err)
		}
	}
	if _, err := resolveDaemonCPUTopology("numa", ""); err == nil {
		t.Error("an unknown topology was resolved")
	}
	host, err := resolveDaemonCPUTopology(cputopology.Host, "")
	if err != nil {
		t.Skipf("this host's CPU topology cannot be read: %v", err)
	}
	if parsed, err := cputopology.Parse(cpuTopologyAnnotation(host)); err != nil || parsed.Fingerprint() != host.Fingerprint() {
		t.Errorf("the host topology's annotation parses as (%+v, %v)", parsed, err)
	}
	if _, err := resolveDaemonCPUTopology(cputopology.Host, host.Fingerprint()); err != nil {
		t.Errorf("this host against its own fingerprint: %v", err)
	}
	if _, err := resolveDaemonCPUTopology(cputopology.Host, "host;0:another"); err == nil || !strings.Contains(err.Error(), "differs from the cluster's") {
		t.Errorf("this host against another's fingerprint: %v", err)
	}
}

func TestImmutableClusterConfigRecordsCPUTopology(t *testing.T) {
	root := t.TempDir()
	profile := daemonCPUProfile{Version: daemonCPUProfileVersion, Mode: "host", Features: []string{"sse", "sse2"}, Topology: cputopology.Host, TopologyFingerprint: "host;0:0.0.0.0.0/0/0"}
	bootstrap := defaultDaemonClusterOptions()
	bootstrap.CPUProfileSet, bootstrap.CPUTopology, bootstrap.CPUTopologySet, bootstrap.ResolvedCPU = true, cputopology.Host, true, profile
	if _, err := applyImmutableClusterConfig(root, &bootstrap); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(root, ".ttc-cluster-config.json"))
	if err != nil {
		t.Fatal(err)
	}
	var stored daemonImmutableClusterConfig
	if err := json.Unmarshal(data, &stored); err != nil {
		t.Fatal(err)
	}
	// A build that predates the choice refuses it.
	if stored.Version != daemonImmutableClusterConfigHostTopologyVersion || !reflect.DeepEqual(stored.CPUProfile, profile) {
		t.Fatalf("stored configuration=%+v", stored)
	}
	// A node that does not choose adopts the cluster's topology.
	join := defaultDaemonClusterOptions()
	if _, err := applyImmutableClusterConfig(root, &join); err != nil {
		t.Fatal(err)
	}
	if join.ResolvedCPU.cpuTopologyMode() != cputopology.Host || join.ResolvedCPU.TopologyFingerprint != profile.TopologyFingerprint {
		t.Fatalf("joining node's profile=%+v", join.ResolvedCPU)
	}
	// One that chooses another is refused.
	other := defaultDaemonClusterOptions()
	other.CPUTopology, other.CPUTopologySet = cputopology.Single, true
	if _, err := applyImmutableClusterConfig(root, &other); err == nil || !strings.Contains(err.Error(), "differs from this cluster's CPU topology") {
		t.Fatalf("a node asking for the single topology: %v", err)
	}
	// A cluster recorded without a choice shows the single topology.
	plain := t.TempDir()
	first := defaultDaemonClusterOptions()
	first.CPUProfileSet = true
	first.ResolvedCPU = daemonCPUProfile{Version: daemonCPUProfileVersion, Mode: "host", Features: []string{"sse", "sse2"}}
	if _, err := applyImmutableClusterConfig(plain, &first); err != nil {
		t.Fatal(err)
	}
	host := defaultDaemonClusterOptions()
	host.CPUTopology, host.CPUTopologySet = cputopology.Host, true
	if _, err := applyImmutableClusterConfig(plain, &host); err == nil || !strings.Contains(err.Error(), "this cluster's CPU topology, single") {
		t.Fatalf("a node asking for the host topology of a single-topology cluster: %v", err)
	}
}

func TestCPUIDFaultingWaiverHoldsNodesToTheRecordedCPU(t *testing.T) {
	if runtime.GOARCH != "amd64" {
		t.Skip("x86 CPUID")
	}
	host, err := resolveDaemonCPUProfile("host", "", "systrap")
	if err != nil {
		t.Fatal(err)
	}
	waived, err := waiveCPUIDFaulting(host, "systrap")
	if err != nil {
		t.Fatal(err)
	}
	if !waived.NoCPUIDFaulting || waived.CPUID != cpuid.HostCPUIDFeatures() || !slices.Equal(waived.Features, host.Features) {
		t.Fatalf("waived profile=%+v", waived)
	}
	if err := validateDaemonCPUProfile(waived, "systrap"); err != nil {
		t.Fatalf("the CPU the cluster records was refused: %v", err)
	}
	if err := validateDaemonCPUProfile(waived, "kvm"); err == nil || !strings.Contains(err.Error(), "systrap only") {
		t.Fatalf("KVM node of a cluster without CPUID faulting: %v", err)
	}
	other := waived
	other.CPUID += ";ffffff.0.eax=1"
	if err := validateDaemonCPUProfile(other, "systrap"); err == nil || !strings.Contains(err.Error(), "ffffff.0.eax is 1 in the cluster, 0 here") {
		t.Fatalf("another CPU: %v", err)
	}
	unrecorded := waived
	unrecorded.CPUID = ""
	if err := validateDaemonCPUProfile(unrecorded, "systrap"); err == nil || !strings.Contains(err.Error(), "invalid") {
		t.Fatalf("waiver without a CPU: %v", err)
	}
	portable, err := resolveDaemonCPUProfile("portable", "", "systrap")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := waiveCPUIDFaulting(portable, "systrap"); err == nil || !strings.Contains(err.Error(), "requires --cpu-profile host") {
		t.Fatalf("portable profile: %v", err)
	}
	if _, err := waiveCPUIDFaulting(host, "kvm"); err == nil || !strings.Contains(err.Error(), "applies to systrap nodes") {
		t.Fatalf("KVM node: %v", err)
	}
}

func TestCPUIDDifferences(t *testing.T) {
	got := cpuidDifferences("vendor=AuthenticAMD;1.0.ecx=1;7.0.ebx=20", "vendor=AuthenticAMD;1.0.ecx=3;7.1.eax=10")
	want := []string{"1.0.ecx is 1 in the cluster, 3 here", "7.0.ebx is 20 in the cluster, 0 here", "7.1.eax is 0 in the cluster, 10 here"}
	if !slices.Equal(got, want) {
		t.Fatalf("differences=%q, want %q", got, want)
	}
}

func TestImmutableClusterConfigWaivesCPUIDFaulting(t *testing.T) {
	root := t.TempDir()
	if waived, err := clusterWaivesCPUIDFaulting(root, defaultDaemonClusterOptions()); err != nil || waived {
		t.Fatalf("a cluster not yet created waives CPUID faulting: (%v, %v)", waived, err)
	}
	profile := daemonCPUProfile{Version: daemonCPUProfileVersion, Mode: "host", Features: []string{"sse", "sse2"}, NoCPUIDFaulting: true, CPUID: "vendor=TestVendor;1.0.edx=1"}
	bootstrap := defaultDaemonClusterOptions()
	bootstrap.CPUProfileSet, bootstrap.NoCPUIDFaulting, bootstrap.ResolvedCPU = true, true, profile
	if pending, err := applyImmutableClusterConfig(root, &bootstrap); err != nil || pending != nil {
		t.Fatalf("creating the cluster=(%+v, %v)", pending, err)
	}
	data, err := os.ReadFile(filepath.Join(root, ".ttc-cluster-config.json"))
	if err != nil {
		t.Fatal(err)
	}
	var stored daemonImmutableClusterConfig
	if err := json.Unmarshal(data, &stored); err != nil {
		t.Fatal(err)
	}
	// A build that predates the waiver refuses all but version 2.
	if stored.Version != daemonImmutableClusterConfigNoCPUIDFaultingVersion || !reflect.DeepEqual(stored.CPUProfile, profile) {
		t.Fatalf("stored configuration=%+v", stored)
	}
	// A node that does not ask for it adopts it, as it adopts the profile.
	join := defaultDaemonClusterOptions()
	if _, err := applyImmutableClusterConfig(root, &join); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(join.ResolvedCPU, profile) {
		t.Fatalf("joining node's profile=%+v, want %+v", join.ResolvedCPU, profile)
	}
	if waived, err := clusterWaivesCPUIDFaulting(root, defaultDaemonClusterOptions()); err != nil || !waived {
		t.Fatalf("the cluster's waiver was not found: (%v, %v)", waived, err)
	}
	// One that asks for it adopts the CPU the cluster records, which
	// validateDaemonCPUProfile holds it to.
	again := bootstrap
	again.ResolvedCPU.CPUID = "vendor=TestVendor;1.0.edx=3"
	if pending, err := applyImmutableClusterConfig(root, &again); err != nil || pending != nil || !reflect.DeepEqual(again.ResolvedCPU, profile) {
		t.Fatalf("node asking for the waiver=(%+v, %v), profile %+v", pending, err, again.ResolvedCPU)
	}

	// A cluster created requiring CPUID faulting cannot waive it later.
	plain := t.TempDir()
	first := defaultDaemonClusterOptions()
	first.CPUProfileSet = true
	first.ResolvedCPU = daemonCPUProfile{Version: daemonCPUProfileVersion, Mode: "host", Features: []string{"sse", "sse2"}}
	if _, err := applyImmutableClusterConfig(plain, &first); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(plain, ".ttc-cluster-config.json")); err != nil || !strings.Contains(string(data), `"version":2,`) || strings.Contains(string(data), "cpuid") {
		t.Fatalf("configuration requiring CPUID faulting=(%s, %v)", data, err)
	}
	late := bootstrap
	if _, err := applyImmutableClusterConfig(plain, &late); err == nil || !strings.Contains(err.Error(), "applies when a cluster is created") {
		t.Fatalf("waiving CPUID faulting in an existing cluster: %v", err)
	}

	// A configuration whose version does not match its waiver is refused.
	mismatched := t.TempDir()
	stored.Version = daemonImmutableClusterConfigVersion
	if err := writeDurableJSON(filepath.Join(mismatched, ".ttc-cluster-config.json"), stored); err != nil {
		t.Fatal(err)
	}
	reread := defaultDaemonClusterOptions()
	if _, err := applyImmutableClusterConfig(mismatched, &reread); err == nil || !strings.Contains(err.Error(), "unsupported immutable cluster configuration version 2") {
		t.Fatalf("version 2 configuration that waives CPUID faulting: %v", err)
	}
}

func TestAnUnchangedClusterPolicyIsNotWrittenAgain(t *testing.T) {
	root := t.TempDir()
	options := defaultDaemonClusterOptions()
	if _, err := applyImmutableClusterConfig(root, &options); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, ".ttc-cluster-config.json")
	base := immutableClusterConfigFromOptions(options)
	policy := clusterRuntimePolicy(base)
	if err := persistClusterRuntimePolicy(root, base, policy); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	// A start that finds the policy recorded writes nothing, as on a full
	// shared root, where writing it failed.
	if err := persistClusterRuntimePolicy(root, base, policy); err != nil {
		t.Fatal(err)
	}
	if after, err := os.Stat(path); err != nil || !os.SameFile(before, after) {
		t.Fatalf("the unchanged policy was written again: %v", err)
	}
	policy.MaxTransactions++
	if err := persistClusterRuntimePolicy(root, base, policy); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var recorded daemonImmutableClusterConfig
	if err := json.Unmarshal(data, &recorded); err != nil || recorded.MaxTransactions != policy.MaxTransactions {
		t.Fatalf("the changed policy recorded %d transactions, want %d: %v", recorded.MaxTransactions, policy.MaxTransactions, err)
	}
}

func TestImmutableClusterConfigCreatedAndAdopted(t *testing.T) {
	root := t.TempDir()
	bootstrap := defaultDaemonClusterOptions()
	bootstrap.PagingPolicy.MaxConcurrency = 7
	bootstrap.LeaseDuration = 23 * time.Second
	bootstrap.MaxTransactions = 41
	bootstrap.AutoRebalance = true
	bootstrap.ResolvedCPU = daemonCPUProfile{Version: daemonCPUProfileVersion, Mode: "portable", Features: []string{"sse", "sse2"}}
	if pending, err := applyImmutableClusterConfig(root, &bootstrap); err != nil || pending != nil {
		t.Fatal(err)
	}
	// A later daemon adopts it, and asks the authority for the policy it
	// asks for, if it differs.
	join := defaultDaemonClusterOptions()
	pending, err := applyImmutableClusterConfig(root, &join)
	if err != nil || pending == nil {
		t.Fatalf("policy change=(%+v, %v), want a pending change", pending, err)
	}
	if join.PagingPolicy != bootstrap.PagingPolicy || join.LeaseDuration != bootstrap.LeaseDuration || join.MaxTransactions != bootstrap.MaxTransactions || join.AutoRebalance != bootstrap.AutoRebalance {
		t.Fatalf("joining policy=%+v, want bootstrap policy=%+v", join, bootstrap)
	}
	same := bootstrap
	if pending, err := applyImmutableClusterConfig(root, &same); err != nil || pending != nil {
		t.Fatalf("same policy=(%+v, %v), want no change", pending, err)
	}
}

func TestStandaloneCPUProfileIsImmutable(t *testing.T) {
	root := t.TempDir()
	profile, err := applyStandaloneCPUProfile(root, "portable", "", "systrap", false)
	if err != nil {
		t.Fatal(err)
	}
	if profile.Mode != "portable" || len(profile.Features) == 0 {
		t.Fatalf("profile=%+v", profile)
	}
	for _, feature := range profile.Features {
		if strings.HasPrefix(feature, "avx512") || feature == "fsgsbase" {
			t.Fatalf("portable systrap profile exposed %q", feature)
		}
	}
	if _, err := applyStandaloneCPUProfile(root, "host", "", "systrap", true); err == nil || !strings.Contains(err.Error(), "differs") {
		t.Fatalf("changed immutable CPU profile error=%v", err)
	}
	adopted, err := applyStandaloneCPUProfile(root, "host", "", "systrap", false)
	if err != nil || !reflect.DeepEqual(adopted, profile) {
		t.Fatalf("implicit restart profile=(%+v, %v), want %+v", adopted, err, profile)
	}
}

// TestNamedCPUProfileAcrossBuilds checks that a daemon that names its root's
// CPU profile adopts it as recorded, though this build resolves the name to
// more features, as a later build that knows more of a host's features does,
// and that an explicit profile still asks for its features.
func TestNamedCPUProfileAcrossBuilds(t *testing.T) {
	current, err := resolveDaemonCPUProfile("host", "", "systrap")
	if err != nil {
		t.Fatal(err)
	}
	if len(current.Features) < 2 {
		t.Skipf("host profile has too few features: %v", current.Features)
	}
	older := current
	older.Features = slices.Clone(current.Features[:len(current.Features)-1])

	root := t.TempDir()
	if err := writeDurableJSON(filepath.Join(root, ".ttc-cpu-profile.json"), older); err != nil {
		t.Fatal(err)
	}
	if adopted, err := applyStandaloneCPUProfile(root, "host", "", "systrap", true); err != nil || !reflect.DeepEqual(adopted, older) {
		t.Fatalf("host profile of an older build=(%+v, %v), want %+v", adopted, err, older)
	}
	if _, err := applyStandaloneCPUProfile(root, "portable", "", "systrap", true); err == nil || !strings.Contains(err.Error(), "differs") {
		t.Fatalf("other named profile error=%v", err)
	}

	clusterRoot := t.TempDir()
	first := defaultDaemonClusterOptions()
	first.CPUProfileSet, first.ResolvedCPU = true, older
	if pending, err := applyImmutableClusterConfig(clusterRoot, &first); err != nil || pending != nil {
		t.Fatalf("creating the cluster=(%+v, %v)", pending, err)
	}
	later := defaultDaemonClusterOptions()
	later.CPUProfileSet, later.ResolvedCPU = true, current
	if pending, err := applyImmutableClusterConfig(clusterRoot, &later); err != nil || pending != nil || !reflect.DeepEqual(later.ResolvedCPU, older) {
		t.Fatalf("a later build's node=(%+v, %v), profile %+v, want %+v", pending, err, later.ResolvedCPU, older)
	}

	if runtime.GOARCH != "amd64" {
		return
	}
	explicit := t.TempDir()
	if _, err := applyStandaloneCPUProfile(explicit, "explicit", "fpu,sse,sse2", "systrap", true); err != nil {
		t.Fatal(err)
	}
	if _, err := applyStandaloneCPUProfile(explicit, "explicit", "sse2,fpu,sse", "systrap", true); err != nil {
		t.Fatalf("the same explicit features in another order: %v", err)
	}
	if _, err := applyStandaloneCPUProfile(explicit, "explicit", "fpu,sse", "systrap", true); err == nil || !strings.Contains(err.Error(), "differs") {
		t.Fatalf("other explicit features error=%v", err)
	}
}

func TestPortableCPUProfileIsHostIndependent(t *testing.T) {
	profile, err := resolveDaemonCPUProfile("portable", "", "systrap")
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOARCH == "amd64" && !slices.Equal(profile.Features, portableAMD64Features) {
		t.Fatalf("portable features=%v, want fixed baseline %v", profile.Features, portableAMD64Features)
	}
	for _, feature := range profile.Features {
		if strings.HasPrefix(feature, "avx") || strings.HasPrefix(feature, "amx_") || strings.Contains(feature, "xsave") {
			t.Fatalf("portable profile exposed optional extended-state feature %q", feature)
		}
	}
}

func TestExplicitCPUProfileXsaveABI(t *testing.T) {
	if runtime.GOARCH != "amd64" {
		t.Skip("x86 XSAVE contract")
	}
	if _, err := resolveDaemonCPUProfile("explicit", "fpu,sse,sse2", "systrap"); err != nil {
		t.Fatalf("FXSAVE profile rejected: %v", err)
	}
	profile, err := resolveDaemonCPUProfile("explicit", "fpu,sse,sse2,xsave,osxsave", "systrap")
	if err != nil {
		t.Fatalf("complete XSAVE contract rejected: %v", err)
	}
	if profile.XsaveABI == "" {
		t.Fatal("XSAVE profile has no physical ABI")
	}
	if err := validateDaemonCPUProfile(profile, "systrap"); err != nil {
		t.Fatalf("local XSAVE ABI rejected: %v", err)
	}
	profile.XsaveABI += ";different-node"
	if err := validateDaemonCPUProfile(profile, "systrap"); err == nil || !strings.Contains(err.Error(), "XSAVE ABI differs") {
		t.Fatalf("incompatible native XSAVE ABI error=%v", err)
	}
}

func TestClusterPageAddressesRequireEphemeralPorts(t *testing.T) {
	for _, address := range []string{"127.0.0.1:0", "[::1]:0", "node-a.example:0"} {
		if err := requireEphemeralClusterPagePort("--cluster-page-listen", address); err != nil {
			t.Errorf("ephemeral address %q rejected: %v", address, err)
		}
	}
	if err := requireEphemeralClusterPagePort("--cluster-page-listen", "127.0.0.1:7444"); err == nil || !strings.Contains(err.Error(), "port 0") {
		t.Fatalf("fixed cluster page port error=%v, want port 0 guidance", err)
	}
}

// A cluster's first daemon records its identity, which every later one
// shares, and binds its local root to it.
func TestClusterIdentity(t *testing.T) {
	shared := t.TempDir()
	localA := t.TempDir()
	clusterID, err := prepareClusterIdentity(shared, localA, "repository", "node-a")
	if err != nil {
		t.Fatal(err)
	}
	if clusterID == "" {
		t.Fatal("the first daemon produced an empty cluster ID")
	}
	if retry, err := prepareClusterIdentity(shared, localA, "repository", "node-a"); err != nil || retry != clusterID {
		t.Fatalf("same-root retry=(%q, %v), want %q", retry, err, clusterID)
	}
	if joined, err := prepareClusterIdentity(shared, t.TempDir(), "repository", "node-b"); err != nil || joined != clusterID {
		t.Fatalf("second node's identity=(%q, %v), want %q", joined, err, clusterID)
	}
	if _, err := prepareClusterIdentity(shared, t.TempDir(), "another-repository", "node-c"); err == nil {
		t.Fatal("mismatched repository joined the cluster")
	}
	if _, err := prepareClusterIdentity(t.TempDir(), localA, "repository", "node-a"); err == nil || !strings.Contains(err.Error(), "another cluster") {
		t.Fatalf("a local root of another cluster: %v", err)
	}
}

// A local root whose binding to its cluster a full disk, a kill or a host's
// crash left empty is bound again: every start refused it, "belongs to
// another cluster".
func TestClusterIdentityBindsAnEmptyBindingAgain(t *testing.T) {
	shared := t.TempDir()
	clusterID, err := prepareClusterIdentity(shared, t.TempDir(), "repository", "node-a")
	if err != nil {
		t.Fatal(err)
	}
	for _, content := range []string{"", "\n"} {
		local := t.TempDir()
		path := filepath.Join(local, "cluster", "cluster-id")
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		if bound, err := prepareClusterIdentity(shared, local, "repository", "node-b"); err != nil || bound != clusterID {
			t.Fatalf("binding %q: (%q, %v), want %q", content, bound, err, clusterID)
		}
		if data, err := os.ReadFile(path); err != nil || string(data) != clusterID+"\n" {
			t.Fatalf("binding %q became (%q, %v), want %q", content, data, err, clusterID+"\n")
		}
		entries, err := os.ReadDir(filepath.Dir(path))
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 1 {
			t.Fatalf("the binding left %d files, want 1", len(entries))
		}
	}
	// A binding to another cluster is refused, as before.
	other := t.TempDir()
	if err := os.MkdirAll(filepath.Join(other, "cluster"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(other, "cluster", "cluster-id"), []byte("another\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := prepareClusterIdentity(shared, other, "repository", "node-c"); err == nil || !strings.Contains(err.Error(), "another cluster") {
		t.Fatalf("a local root of another cluster: %v", err)
	}
}

func TestLocalIncarnationReset(t *testing.T) {
	const (
		node        = "node-a"
		incarnation = "incarnation-a"
	)
	for _, test := range []struct {
		name    string
		state   *cluster.AuthorityState
		want    bool
		wantErr bool
	}{
		{name: "forgotten member", state: cluster.NewAuthorityState(), want: true},
		{name: "expired offline member", state: &cluster.AuthorityState{Nodes: map[string]cluster.NodeRecord{
			node: {NodeID: node, Incarnation: incarnation, State: cluster.NodeOffline},
		}}},
		{name: "live matching member", state: &cluster.AuthorityState{Nodes: map[string]cluster.NodeRecord{
			node: {NodeID: node, Incarnation: incarnation, State: cluster.NodeReady},
		}}},
		{name: "same name has new identity", state: &cluster.AuthorityState{Nodes: map[string]cluster.NodeRecord{
			node: {NodeID: node, Incarnation: "incarnation-new", State: cluster.NodeReady},
		}}, wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := localIncarnationReset(test.state, node, incarnation)
			if (err != nil) != test.wantErr || got != test.want {
				t.Fatalf("localIncarnationReset()=(%t, %v), want (%t, err=%t)", got, err, test.want, test.wantErr)
			}
		})
	}
}

func TestDiscardRetiredLocalAuthority(t *testing.T) {
	root := t.TempDir()
	removed := []string{
		"catalog", "cluster", "containers", "daemon", "filesystems",
		"graph-references", "objects", "publication-queue",
		"publication-staging", "runtime", "snapshot-graph",
	}
	for _, name := range removed {
		path := filepath.Join(root, name, "stale")
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(path, "state"), []byte("old incarnation"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"images", "future-version-data"} {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(path, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(path, "keep"), []byte("immutable or unknown"), 0600); err != nil {
			t.Fatal(err)
		}
	}

	if err := discardRetiredLocalAuthority(root); err != nil {
		t.Fatalf("discardRetiredLocalAuthority: %v", err)
	}
	for _, name := range removed {
		if _, err := os.Stat(filepath.Join(root, name)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("retired directory %q remains: %v", name, err)
		}
	}
	for _, name := range []string{"images", "future-version-data"} {
		if data, err := os.ReadFile(filepath.Join(root, name, "keep")); err != nil || string(data) != "immutable or unknown" {
			t.Errorf("preserved directory %q = %q, %v", name, data, err)
		}
	}
}

// A daemon that the cluster refused, as it gave its node up while it was
// away, marks the node for reset, and its next image discards what the node
// kept and starts as a new incarnation of the same cluster. The mark stays
// until the reset is done.
func TestRetiredNodeResetDiscardsAndRotates(t *testing.T) {
	shared, local := t.TempDir(), t.TempDir()
	clusterID, err := prepareClusterIdentity(shared, local, "repository", "node-a")
	if err != nil {
		t.Fatal(err)
	}
	retired, err := localNodeIncarnation(local, "node-a")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"containers/web", "runtime/runsc", "images/layer"} {
		if err := os.MkdirAll(filepath.Join(local, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if pending, err := retiredNodeResetPending(local); err != nil || pending {
		t.Fatalf("retiredNodeResetPending() before the mark = %t, %v", pending, err)
	}
	// Discarding leaves the mark, for a reset cut short to be done again.
	cut := t.TempDir()
	if err := markRetiredNodeReset(cut, "node-a", retired); err != nil {
		t.Fatal(err)
	}
	if err := discardRetiredLocalAuthority(cut); err != nil {
		t.Fatal(err)
	}
	if pending, err := retiredNodeResetPending(cut); err != nil || !pending {
		t.Fatalf("retiredNodeResetPending() after a discard = %t, %v", pending, err)
	}
	if err := markRetiredNodeReset(local, "node-a", retired); err != nil {
		t.Fatal(err)
	}
	incarnation, err := resetRetiredLocalNode(shared, local, "repository", "node-a")
	if err != nil {
		t.Fatalf("resetRetiredLocalNode: %v", err)
	}
	if incarnation == retired {
		t.Fatalf("the reset node kept its incarnation %q", incarnation)
	}
	if again, err := localNodeIncarnation(local, "node-a"); err != nil || again != incarnation {
		t.Fatalf("local incarnation after the reset = %q, %v; want %q", again, err, incarnation)
	}
	if bound, err := prepareClusterIdentity(shared, local, "repository", "node-a"); err != nil || bound != clusterID {
		t.Fatalf("the reset node's cluster = %q, %v; want %q", bound, err, clusterID)
	}
	for _, name := range []string{"containers", "runtime"} {
		if _, err := os.Stat(filepath.Join(local, name)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s remains after the reset: %v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(local, "images", "layer")); err != nil {
		t.Errorf("the image cache was discarded: %v", err)
	}
	if pending, err := retiredNodeResetPending(local); err != nil || pending {
		t.Fatalf("retiredNodeResetPending() after the reset = %t, %v", pending, err)
	}
}

func TestAdaptivePrefetchControllerHysteresis(t *testing.T) {
	policy := ttcpolicy.DefaultPolicy()
	// A window that can grow: the default starts at the 2 MiB maximum.
	policy.TransferBytes = 1 << 20
	policy.MaxConcurrency = 4
	policy.MaxOutstandingBytes = 8 << 20
	controller := newAdaptivePrefetchController(policy)
	now := time.Unix(1000, 0)
	status := pgalloc.AsyncPagesFileLoadStats{PrefetchBytes: policy.TransferBytes - policy.PageSize}
	if _, _, changed := controller.observe(status, now); changed {
		t.Fatal("initial observation changed the prefetch window")
	}
	status.BytesLoaded = policy.TransferBytes
	status.BytesWaited = policy.PageSize
	status.TotalWaiters = 1
	status.Faults = 4
	status.SequentialFaults = 3
	behind, ahead, changed := controller.observe(status, now.Add(600*time.Millisecond))
	if !changed || behind != 0 || ahead != controller.maxAhead {
		t.Fatalf("blocking-fault update=(%d,%d,%t)", behind, ahead, changed)
	}
	grownAhead := ahead
	for i := 0; i < 8; i++ {
		status.BytesLoaded += 4 * (grownAhead + policy.PageSize)
		behind, ahead, changed = controller.observe(status, now.Add(3*time.Second+time.Duration(i)*250*time.Millisecond))
	}
	wantShrunk := (grownAhead+policy.PageSize)/2 - policy.PageSize
	if !changed || behind != 0 || ahead != wantShrunk {
		t.Fatalf("quiet-throughput update=(%d,%d,%t)", behind, ahead, changed)
	}
}

func TestAdaptivePrefetchControllerShrinksRandomFaults(t *testing.T) {
	policy := ttcpolicy.DefaultPolicy()
	// A window that can grow: the default starts at the 2 MiB maximum.
	policy.TransferBytes = 1 << 20
	policy.MaxConcurrency = 4
	controller := newAdaptivePrefetchController(policy)
	now := time.Unix(2000, 0)
	status := pgalloc.AsyncPagesFileLoadStats{PrefetchBytes: policy.TransferBytes - policy.PageSize}
	if _, _, changed := controller.observe(status, now); changed {
		t.Fatal("initial observation changed the prefetch window")
	}
	status.BytesLoaded = 8 * policy.TransferBytes
	status.BytesWaited = 8 * policy.PageSize
	status.TotalWaiters = 8
	status.Faults = 8
	behind, ahead, changed := controller.observe(status, now.Add(300*time.Millisecond))
	if !changed || behind != 0 || ahead != policy.TransferBytes/2-policy.PageSize {
		t.Fatalf("random-fault update=(%d,%d,%t)", behind, ahead, changed)
	}
}

func TestAdaptivePrefetchControllerAccumulatesLocalitySamples(t *testing.T) {
	policy := ttcpolicy.DefaultPolicy()
	// A window that can grow: the default starts at the 2 MiB maximum.
	policy.TransferBytes = 1 << 20
	policy.MaxConcurrency = 4
	controller := newAdaptivePrefetchController(policy)
	now := time.Unix(3000, 0)
	status := pgalloc.AsyncPagesFileLoadStats{PrefetchBytes: policy.TransferBytes - policy.PageSize}
	controller.observe(status, now)
	status.BytesWaited = 2 * policy.PageSize
	status.TotalWaiters = 2
	status.Faults = 2
	status.SequentialFaults = 2
	if _, _, changed := controller.observe(status, now.Add(60*time.Millisecond)); changed {
		t.Fatal("two locality samples changed the window")
	}
	status.BytesWaited += 2 * policy.PageSize
	status.TotalWaiters += 2
	status.Faults += 2
	status.SequentialFaults += 2
	behind, ahead, changed := controller.observe(status, now.Add(120*time.Millisecond))
	if !changed || behind != 0 || ahead != controller.maxAhead {
		t.Fatalf("accumulated sequential update=(%d,%d,%t)", behind, ahead, changed)
	}
}

func TestDecodeRuntimeStateStatusDistinguishesStoppedSandbox(t *testing.T) {
	for _, test := range []struct {
		name    string
		encoded string
		want    string
		wantErr bool
	}{
		{name: "running", encoded: `{"status":"running","pid":123}`, want: "running"},
		{name: "stopped", encoded: `{"status":"stopped","pid":-1}`, want: "stopped"},
		{name: "normalized", encoded: `{"status":" Paused "}`, want: "paused"},
		{name: "missing", encoded: `{"pid":123}`, wantErr: true},
		{name: "malformed", encoded: `{`, wantErr: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := decodeRuntimeStateStatus([]byte(test.encoded))
			if (err != nil) != test.wantErr {
				t.Fatalf("decodeRuntimeStateStatus(%q)=(%q,%v), want error=%t", test.encoded, got, err, test.wantErr)
			}
			if got != test.want {
				t.Fatalf("decodeRuntimeStateStatus(%q)=%q, want %q", test.encoded, got, test.want)
			}
		})
	}
}

// TestCommandReconciledFamilies checks which families a command's placement
// reconciliation covers: those it resolved if it changes only them, the
// family whose record it removed, or every family, nil, otherwise; and that
// an image command calls for none.
func TestCommandReconciledFamilies(t *testing.T) {
	resolved := &runtimeBackend{resolvedFamilies: &familySet{}}
	resolved.resolvedFamilies.add("family-id")
	for _, test := range []struct {
		args      []string
		want      []string
		reconcile bool
	}{
		{[]string{"pause", "web@main"}, []string{"family-id"}, true},
		{[]string{"rm", "-f", "web@main"}, []string{"family-id"}, true},
		{[]string{"_auto-remove-now", "web@main"}, []string{"family-id"}, true},
		{[]string{"checkpoint", "web@main", "/tmp/checkpoint"}, []string{"family-id"}, true},
		{[]string{"commit", "web@main", "image:tag"}, []string{"family-id"}, true},
		{[]string{"restore", "/tmp/checkpoint", "web2"}, []string{"family-id"}, true},
		{[]string{"_remove-family-record", "removed-id"}, []string{"removed-id"}, true},
		{[]string{"_remove-family-record", "--volumes", "removed-id"}, []string{"removed-id"}, true},
		{[]string{"_remove-family-record"}, nil, true},
		{[]string{"node", "drain", "n1"}, nil, true},
		{[]string{"pull", "alpine"}, nil, false},
		{[]string{"load", "-i", "alpine.tar"}, nil, false},
		{[]string{"rmi", "alpine"}, nil, false},
		{[]string{"image", "rm", "alpine"}, nil, false},
		{[]string{"tag", "alpine", "mine"}, nil, false},
		{[]string{"image", "tag", "alpine", "mine"}, nil, false},
	} {
		got, reconcile := commandReconciledFamilies(test.args, resolved)
		if !slices.Equal(got, test.want) || reconcile != test.reconcile {
			t.Errorf("commandReconciledFamilies(%q) = %q, %t, want %q, %t", test.args, got, reconcile, test.want, test.reconcile)
		}
	}
}

// A command routed to a cluster node is locked by the family its claims
// name, read from the family's record by the node it came through, when it
// names one family; otherwise the node reads the records itself.
func TestClaimedFamily(t *testing.T) {
	claim := func(family, branch string) daemonPlacementClaim {
		return daemonPlacementClaim{FamilyID: family, BranchID: branch}
	}
	for _, test := range []struct {
		names  []string
		claims []daemonPlacementClaim
		want   string
		ok     bool
	}{
		{[]string{"web"}, []daemonPlacementClaim{claim("id-1", "main")}, "id-1", true},
		{[]string{"web", "web"}, []daemonPlacementClaim{claim("id-1", "a"), claim("id-1", "b")}, "id-1", true},
		{[]string{"web"}, nil, "", false},
		{[]string{"web", "db"}, []daemonPlacementClaim{claim("id-1", "main")}, "", false},
		{[]string{"web"}, []daemonPlacementClaim{claim("id-1", "a"), claim("id-2", "b")}, "", false},
		{[]string{"web"}, []daemonPlacementClaim{claim("", "main")}, "", false},
	} {
		if got, ok := claimedFamily(test.names, test.claims); got != test.want || ok != test.ok {
			t.Errorf("claimedFamily(%q, %+v) = (%q, %t), want (%q, %t)", test.names, test.claims, got, ok, test.want, test.ok)
		}
	}
}

// A routed command's first resolution takes what the authority said of the
// branch its claim names, if it resolves that branch; nothing takes it after.
func TestClaimedBranchAuthorityIsTakenOnce(t *testing.T) {
	state := &cluster.AuthorityState{}
	claimed := &claimedBranchAuthority{family: "web", branch: "main", state: state}
	if got := claimed.take("web", "main"); got != state {
		t.Fatalf("the first take of the claimed branch = %p, want %p", got, state)
	}
	if got := claimed.take("web", "main"); got != nil {
		t.Errorf("a second take = %p, want none", got)
	}
	other := &claimedBranchAuthority{family: "web", branch: "main", state: state}
	if got := other.take("web", "a"); got != nil {
		t.Errorf("a take of another branch = %p, want none", got)
	}
	if got := other.take("web", "main"); got != nil {
		t.Errorf("a take after another branch's = %p, want none", got)
	}
	discarded := &claimedBranchAuthority{family: "web", branch: "main", state: state}
	discarded.discard()
	if got := discarded.take("web", "main"); got != nil {
		t.Errorf("a take after a discard = %p, want none", got)
	}
	var none *claimedBranchAuthority
	none.discard()
	if got := none.take("web", "main"); got != nil {
		t.Errorf("a take of nothing = %p, want none", got)
	}
}

// listedNodes is a node directory whose members are what list returns.
type listedNodes struct {
	cluster.NodeCatalog
	list func() []cluster.NodeRecord
}

func (n listedNodes) List() ([]cluster.NodeRecord, error) { return n.list(), nil }

// A node that starts again while a peer that died with it still holds its
// lease waits for that lease to run out, past the validation's own window,
// and is not refused because the peer does not answer. A peer that renews its
// lease and does not answer still refuses the start, once the lease it held
// at its first unanswered probe has run out, and so does one whose lease
// reads far ahead, a lease after that probe.
func TestTopologyWaitsOutTheLeaseOfAPeerThatDoesNotAnswer(t *testing.T) {
	window, probe := topologyValidationWindow, topologyProbeTimeout
	topologyValidationWindow, topologyProbeTimeout = 300*time.Millisecond, 200*time.Millisecond
	t.Cleanup(func() { topologyValidationWindow, topologyProbeTimeout = window, probe })
	// A port nothing listens on, whose probes are refused at once.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	deadURL := "http://" + listener.Addr().String()
	listener.Close()
	self := cluster.NodeRecord{NodeID: "n2", Incarnation: "i2", State: cluster.NodeJoining, LeaseExpiresAt: time.Now().Add(time.Minute)}
	validate := func(list func() []cluster.NodeRecord, stderr io.Writer) (time.Duration, error) {
		runtime := &daemonClusterRuntime{
			directory: listedNodes{list: list},
			source: &distributedSourceRuntime{
				capabilities: cluster.Capabilities{NodeID: "n2"},
				dynamicPeers: make(map[string]dynamicClusterPeer), authToken: "test-cluster-token",
			},
			lease: time.Second,
		}
		started := time.Now()
		result := make(chan error, 1)
		go func() { result <- validateClusterTopology(runtime, self, stderr) }()
		select {
		case err := <-result:
			return time.Since(started), err
		case <-time.After(10 * time.Second):
			t.Fatal("the validation did not end in 10 s")
			return 0, nil
		}
	}
	crashed := cluster.NodeRecord{NodeID: "n3", Incarnation: "i3", State: cluster.NodeReady, ControlURL: deadURL, LeaseExpiresAt: time.Now().Add(time.Second)}
	control := cluster.NodeRecord{
		NodeID: "gw", Incarnation: "ig", State: cluster.NodeReady, ControlURL: deadURL, LeaseExpiresAt: time.Now().Add(time.Minute),
		Labels: map[string]string{cluster.NodeRoleLabel: cluster.RoleControl},
	}
	var told bytes.Buffer
	took, err := validate(func() []cluster.NodeRecord { return []cluster.NodeRecord{self, crashed, control} }, &told)
	if err != nil {
		t.Fatalf("a start while a dead peer's lease ran: %v", err)
	}
	if took < 600*time.Millisecond {
		t.Errorf("the start took %v, before the dead peer's lease ran out", took)
	}
	if n := strings.Count(told.String(), `ttcd: node "n3" does not answer: `); n != 1 || strings.Contains(told.String(), `"gw"`) {
		t.Errorf("the start told %q, want n3's silence told once", told.String())
	}
	refused := `node "n3" is not bidirectionally reachable`
	took, err = validate(func() []cluster.NodeRecord {
		renewing := crashed
		renewing.LeaseExpiresAt = time.Now().Add(500 * time.Millisecond)
		return []cluster.NodeRecord{self, renewing}
	}, nil)
	if err == nil || !strings.Contains(err.Error(), refused) {
		t.Errorf("a start beside a peer that renews and does not answer = %v, want it refused", err)
	} else if took > 3*time.Second {
		t.Errorf("the refusal took %v, want the lease of the first unanswered probe", took)
	}
	ahead := crashed
	ahead.LeaseExpiresAt = time.Now().Add(time.Hour)
	took, err = validate(func() []cluster.NodeRecord { return []cluster.NodeRecord{self, ahead} }, nil)
	if err == nil || !strings.Contains(err.Error(), refused) {
		t.Errorf("a start beside a peer whose lease reads an hour ahead = %v, want it refused", err)
	} else if took > 4*time.Second {
		t.Errorf("the refusal took %v, want a lease after the first unanswered probe", took)
	}
}

// A command routed by a placement read with its owner's node record is sent
// to the peer made from that record, which is checked as a lookup of it alone
// is; with no record read, the owner is looked up.
func TestRoutedPeerChecksTheRecordReadWithThePlacement(t *testing.T) {
	source := &distributedSourceRuntime{
		capabilities: cluster.Capabilities{NodeID: "n1", RepositoryID: "repository", BuildID: "build"},
		dynamicPeers: make(map[string]dynamicClusterPeer), authToken: "test-cluster-token",
	}
	server := &daemonServer{distributedSource: source}
	live := cluster.NodeRecord{
		NodeID: "n2", Incarnation: "i2", State: cluster.NodeReady, ControlURL: "http://127.0.0.1:1",
		Capabilities:   cluster.Capabilities{NodeID: "n2", RepositoryID: "repository", BuildID: "build"},
		LeaseExpiresAt: time.Now().Add(time.Minute),
	}
	routing := &routingPlacements{server: server, nodes: map[string]cluster.NodeRecord{"n2": live}}
	if peer, err := server.routedPeer("n2", routing); err != nil || peer == nil {
		t.Fatalf("routedPeer of a live owner = %v, %v", peer, err)
	}
	expired := live
	expired.LeaseExpiresAt = time.Now().Add(-time.Second)
	routing.nodes["n2"] = expired
	if _, err := server.routedPeer("n2", routing); err == nil {
		t.Error("a command was routed to an owner whose lease expired")
	}
	other := live
	other.Capabilities.BuildID = "another build"
	routing.nodes["n2"] = other
	if _, err := server.routedPeer("n2", routing); err == nil {
		t.Error("a command was routed to an owner of another build")
	}
	if _, err := server.routedPeer("n3", routing); err == nil {
		t.Error("a command was routed to an owner neither read nor looked up")
	}
	var hints routeHints
	hints.set("family", "n2")
	if got := hints.get("family"); got != "n2" {
		t.Errorf("hint = %q, want n2", got)
	}
	for i := 0; i < maxRouteHints; i++ {
		hints.set(fmt.Sprint(i), "n3")
	}
	if len(hints.owner) > maxRouteHints {
		t.Errorf("%d hints kept, want at most %d", len(hints.owner), maxRouteHints)
	}
}

// Routing by the authority's placements asks the authority of a branch being
// made whether a command may take it, as routing by the catalog does: a
// family whose rehydration failed is removed so.
func TestRoutingPlacementsKeepTheBranchAuthority(t *testing.T) {
	catalog := branchAwarePlacementCatalog{branches: map[string]cluster.BranchAuthority{
		"family\x00main": {FamilyID: "family", BranchID: "main", Lifecycle: "materializing"},
	}}
	var placements cluster.PlacementCatalog = &routingPlacements{PlacementCatalog: catalog}
	authority, ok := placements.(interface {
		Branch(family, branch string) (*cluster.BranchAuthority, error)
	})
	if !ok {
		t.Fatal("routing placements have no branch authorities")
	}
	if branch, err := authority.Branch("family", "main"); err != nil || branch.Lifecycle != "materializing" {
		t.Errorf("Branch = %+v, %v; want the catalog's, materializing", branch, err)
	}
	if _, err := (&routingPlacements{}).Branch("family", "main"); !errors.Is(err, errors.ErrUnsupported) {
		t.Errorf("Branch of placements without authorities: %v, want %v", err, errors.ErrUnsupported)
	}
}

// A request that makes a family beside other commands reserves the family's
// name, refusing one being made, and takes the new family's lock once it has
// an ID; one that would change more than its family takes the lifecycle lock
// alone.
// stats and diff read one branch beside the commands on every other family:
// they share the lifecycle lock, and take no family's lock.
func TestBranchReadersShareTheLifecycleLock(t *testing.T) {
	server := &daemonServer{}
	backend := &runtimeBackend{lockFamily: func(string) func() { return func() {} }}
	for _, args := range [][]string{{"stats", "demo@main"}, {"container", "stats", "--json", "demo@main"}, {"diff", "demo@b1"}} {
		if families, shared := server.requestFamilies(backend, args, nil); len(families) != 0 || !shared {
			t.Errorf("%q takes the locks of %q, the lifecycle lock shared %t: want none, and shared", args, families, shared)
		}
	}
	if _, shared := server.requestFamilies(backend, []string{"ps", "--size"}, nil); shared {
		t.Error("ps --size, which sizes every family, shares the lifecycle lock")
	}
}

func TestFamilyMakingReservesItsNameAndClaimsItsLock(t *testing.T) {
	server := &daemonServer{}
	root := t.TempDir()
	var released []string
	shared := server.lockDataRootShared(root)
	hold := &lifecycleHold{acquire: func() func() { return server.lockDataRootShared(root) }, release: shared}
	exclusive := 0
	making := &familyMaking{
		server: server, dataRoot: root, hold: hold,
		exclusive: func() func() {
			exclusive++
			return server.lockDataRoot(root)
		},
		holding: func(release func()) {
			released = append(released, "family")
			// An attached run releases its locks twice: once its family
			// runs, and once it is done.
			release()
			release()
		},
	}
	done, err := making.begin(runRequest{name: "web"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := making.begin(runRequest{name: "web"}); err == nil {
		t.Error("a second family named web was made at once")
	}
	if other, err := making.begin(runRequest{name: "db"}); err != nil {
		t.Errorf("a family of another name: %v", err)
	} else {
		other()
	}
	done()
	if again, err := making.begin(runRequest{name: "web"}); err != nil {
		t.Errorf("web once made: %v", err)
	} else {
		again()
	}
	b := &runtimeBackend{}
	if err := making.claim(b, "id-1"); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(b.heldFamilies, "id-1") || len(released) != 1 {
		t.Errorf("claim held %v, released %v", b.heldFamilies, released)
	}
	if lock := server.familyLock(root, "id-1"); lock.tryLock() {
		lock.unlock(nil)
	} else {
		t.Error("the claimed family's lock was not given back")
	}
	if exclusive != 0 {
		t.Fatalf("a family changing only itself took the lifecycle lock alone")
	}
	if _, err := making.begin(runRequest{name: "vol", managedVolumes: []ttcbundle.ManagedVolume{{Name: "data", Destination: "/data"}}}); err != nil {
		t.Fatal(err)
	}
	if exclusive != 1 {
		t.Errorf("a family attaching a named volume took the lifecycle lock alone %d times, want once", exclusive)
	}
	hold.unlock()
	for _, request := range []runRequest{
		{publishedPorts: []ttcbundle.PortBinding{{HostIP: "127.0.0.1", HostPort: 8080, ContainerPort: 80, Protocol: "tcp"}}},
		{gpu: ttcbundle.GPUOptions{NVProxy: true}},
	} {
		if request.makesOnlyItsFamily() {
			t.Errorf("%+v makes only its family", request)
		}
	}
	if !(runRequest{managedVolumes: []ttcbundle.ManagedVolume{{Destination: "/anonymous"}}}).makesOnlyItsFamily() {
		t.Error("an anonymous volume is more than the family's own")
	}
}

func TestRemoveMovedBranchEntry(t *testing.T) {
	root := t.TempDir()
	write := func(info ttcbundle.ContainerInfo) {
		t.Helper()
		dir := filepath.Join(root, "containers", info.ID)
		info.BundleDir = filepath.Join(dir, "bundle")
		if err := os.MkdirAll(info.BundleDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(info.BundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := writeCurrentBundleFixture(filepath.Join(dir, "container.json"), info); err != nil {
			t.Fatal(err)
		}
	}
	// The family's record keeps the entry its migration left of mv, and mv's
	// fork, beside main; the migration's record holds the branch itself.
	write(ttcbundle.ContainerInfo{ID: "family", Name: "family", Branches: []ttcbundle.BranchInfo{
		{ID: "main", State: "running", NodeID: "n1", FilesystemBranch: "main"},
		{ID: "mv", ParentID: "main", State: "running", NodeID: "n1", FilesystemBranch: "b-mv"},
		{ID: "child", ParentID: "mv", State: "running", NodeID: "n1", FilesystemBranch: "b-child"},
	}})
	write(ttcbundle.ContainerInfo{
		ID: "fork-1", Name: "fork-1", DistributedFamilyID: "family", DistributedForkTransactionID: "fork-1",
		DistributedPhysicalRuntime: true,
		Branches:                   []ttcbundle.BranchInfo{{ID: "fork-1", ParentID: "main", State: "running", NodeID: "n2", FilesystemBranch: "b-1"}},
	})
	b := &runtimeBackend{dataRoot: root}
	if err := b.removeMovedBranchEntry("family", "mv"); err != nil {
		t.Fatal(err)
	}
	store := ttcbundle.Store{Root: root}
	family, err := store.LoadRuntimeContainer("family")
	if err != nil {
		t.Fatal(err)
	}
	var branches []string
	for _, branch := range family.Branches {
		branches = append(branches, branch.ID+"<"+branch.ParentID)
	}
	if want := []string{"main<", "child<main"}; !slices.Equal(branches, want) {
		t.Fatalf("family branches after removal = %v, want %v", branches, want)
	}
	// Again, and of a physical runtime's record: nothing to remove.
	if err := b.removeMovedBranchEntry("family", "mv"); err != nil {
		t.Fatal(err)
	}
	if err := b.removeMovedBranchEntry("fork-1", "fork-1"); err != nil {
		t.Fatal(err)
	}
	if physical, err := store.LoadRuntimeContainer("fork-1"); err != nil || len(physical.Branches) != 1 {
		t.Fatalf("physical runtime record = %+v, %v; want its branch kept", physical, err)
	}
	if err := b.removeMovedBranchEntry("gone", "mv"); err != nil {
		t.Fatal(err)
	}
}

// heldPublisher keeps every intent pending: its capture is never available.
type heldPublisher struct{}

func (heldPublisher) CaptureAvailable(ttcstorage.Intent) (bool, error) { return false, nil }
func (heldPublisher) Publish(context.Context, ttcstorage.Intent) (ttcstorage.Result, error) {
	return ttcstorage.Result{}, errors.New("held")
}
func (heldPublisher) Complete(ttcstorage.Intent, ttcstorage.Result) error { return nil }
func (heldPublisher) Failed(ttcstorage.Intent, error, time.Time) error    { return nil }
func (heldPublisher) Cleanup(ttcstorage.Intent) error                     { return nil }

// A migration from a runtime that a dehydration has just released leaves
// the runtime's node-local state, whose capture the dehydration's publication
// reads until it is done, and the state of a branch that needs the runtime.
// A journaled command whose first resolution found its branch on another
// node goes there, routed as the branch is placed now, under its request ID,
// and that node's answer is the command's.
func TestForwardMovedCommandSendsItToTheBranchsNode(t *testing.T) {
	root := t.TempDir()
	bundleDir := filepath.Join(root, "containers", "web", "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeCurrentBundleFixture(filepath.Join(root, "containers", "web", "container.json"), ttcbundle.ContainerInfo{ID: "web", Name: "web", NodeID: "node-b", BundleDir: bundleDir}); err != nil {
		t.Fatal(err)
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
	var received daemonRequest
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/daemon" {
			http.NotFound(w, r)
			return
		}
		line, _ := bufio.NewReader(r.Body).ReadBytes('\n')
		_ = json.Unmarshal(line, &received)
		var frames bytes.Buffer
		var mu sync.Mutex
		_ = writeDaemonFrame(&frames, &mu, daemonFrameStdout, []byte("web@main\n"))
		_ = writeDaemonStatus(&frames, &mu, 0)
		_, _ = w.Write(frames.Bytes())
	}))
	defer server.Close()
	peer, err := cluster.NewClient(server.URL, server.Client().Transport.(*http.Transport).TLSClientConfig, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	s := &daemonServer{
		dataRoot: root, clusterPlacements: placements, clusterCapabilities: &cluster.Capabilities{NodeID: "node-a"},
		distributedSource: &distributedSourceRuntime{peers: map[string]*cluster.Client{"node-b": peer}},
	}
	status, stdout, _, err := s.forwardMovedCommand(daemonRequest{Version: daemonAPIVersion, Action: "command", RequestID: "request-1", Args: []string{"pause", "web@main"}, Route: []string{"gw"}})
	if err != nil || status != 0 || stdout != "web@main\n" {
		t.Fatalf("forwardMovedCommand = %d, %q, %v; want node-b's answer", status, stdout, err)
	}
	if received.RequestID != "request-1" || !reflect.DeepEqual(received.Route, []string{"gw", "node-a"}) ||
		len(received.PlacementClaims) != 1 || received.PlacementClaims[0].OwnerNode != "node-b" {
		t.Fatalf("node-b received %+v, want the command under its request ID, routed by its claim", received)
	}
	// A node the command came through is not sent it again.
	if _, _, _, err := s.forwardMovedCommand(daemonRequest{Version: daemonAPIVersion, Action: "command", RequestID: "request-2", Args: []string{"pause", "web@main"}, Route: []string{"node-b"}}); err == nil {
		t.Fatal("forwardMovedCommand sent a command back to a node it came through")
	}
}

// Only a command's first resolution of a branch, before the command did
// anything, can leave it undone for its daemon to send on.
func TestCommandMovesNotesTheFirstResolution(t *testing.T) {
	moved := &remoteBranchOwnershipError{target: selector{container: "web", branch: "main"}, owner: "node-b"}
	var first commandMoves
	first.note(fmt.Errorf("resolving: %w", moved))
	if first.movedTo() != "node-b" {
		t.Fatalf("movedTo = %q after a first resolution that found the branch on node-b", first.movedTo())
	}
	var later commandMoves
	later.note(nil)
	later.note(moved)
	if later.movedTo() != "" {
		t.Fatalf("movedTo = %q after a resolution that followed another", later.movedTo())
	}
	var none *commandMoves
	none.note(moved)
	if none.movedTo() != "" {
		t.Fatal("a command without a record of moves recorded one")
	}
	// A routed command that is not journaled is refused as routed stale.
	refused := &runtimeBackend{moves: &commandMoves{refuse: true}}
	if refused.refusedAsMoved() {
		t.Fatal("a command was refused before it found its branch moved")
	}
	refused.moves.note(moved)
	if !refused.refusedAsMoved() {
		t.Fatal("a routed command whose branch moved was not refused as routed stale")
	}
	var status bytes.Buffer
	if code := runCommand([]string{"pause", "web@main"}, io.Discard, &status, &movedPauseBackend{runtimeBackend: refused}); code != 1 || !strings.HasPrefix(status.String(), protocol.StaleRouteRefusal) {
		t.Fatalf("runCommand = %d, %q; want the stale-route refusal", code, status.String())
	}
	if got := branchSelectorCount([]string{"exec", "-t", "web@main", "echo", "a"}); got != 1 {
		t.Fatalf("branchSelectorCount = %d, want 1", got)
	}
	for _, test := range []struct {
		args    []string
		archive bool
		want    bool
	}{
		{args: []string{"pause", "fc@main"}, want: true},
		{args: []string{"fork", "--node", "n2", "fc@main", "child"}, want: true},
		{args: []string{"migrate", "--node", "n3", "fc@c4n11"}, want: true},
		{args: []string{"stop", "fc@a", "fc@b"}},
		{args: []string{"rm", "fc"}},
		{args: []string{"cp", "fc@main:/x", "/tmp/x"}},
		{args: []string{"exec", "fc@main", "true"}},
		{args: []string{"pause", "fc@main"}, archive: true},
	} {
		if got := movableDaemonCommand(daemonRequest{Args: test.args}, test.archive); got != test.want {
			t.Errorf("movableDaemonCommand(%q, %t) = %t, want %t", test.args, test.archive, got, test.want)
		}
	}
}

// movedPauseBackend fails every pause on its branch's move to node-b.
type movedPauseBackend struct {
	*runtimeBackend
}

func (b *movedPauseBackend) pause(target selector) error {
	return &remoteBranchOwnershipError{target: target, owner: "node-b"}
}

// A command making a branch in a migration's source runtime keeps the
// runtime, and its node-local state, from the source's release: only the
// source's branch goes. A stop or a removal of the migrated branch, which
// releases the source at once, failed on a release that refused instead.
func TestMigratedSourceReleaseKeepsARuntimeBeingMade(t *testing.T) {
	calls := filepath.Join(t.TempDir(), "calls")
	runsc := filepath.Join(t.TempDir(), "runsc")
	script := "#!/bin/sh\necho \"$@\" >> " + calls + "\n" +
		"[ \"$3\" = list ] && { echo '[{\"id\":\"fork-0123\",\"status\":\"paused\"}]'; exit 0; }\n" +
		"[ \"$5\" = destroy ] && exit 0\nexit 2\n"
	if err := os.WriteFile(runsc, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	local := t.TempDir()
	state := filepath.Join(local, "containers", "fork-0123")
	if err := os.MkdirAll(state, 0700); err != nil {
		t.Fatal(err)
	}
	var operations familyOperations
	made := operations.beginMaking("fork-0123", "child")
	defer made()
	backend := &runtimeBackend{root: filepath.Join(t.TempDir(), "runsc-root"), runsc: runsc, dataRoot: t.TempDir(), localRoot: local,
		nodeID: "node-a", operations: &operations, stdin: strings.NewReader(""), stdout: io.Discard, stderr: io.Discard}
	if err := backend.removeUnrecordedMigratedSourceRuntime("fork-0123", "moved", nil); err != nil {
		t.Fatalf("removeUnrecordedMigratedSourceRuntime: %v", err)
	}
	data, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "timetravel fork-0123 destroy moved") || strings.Contains(string(data), "delete") {
		t.Fatalf("runtime calls %q, want the source's branch destroyed and the runtime kept", data)
	}
	if _, err := os.Stat(state); err != nil {
		t.Fatalf("the runtime's node-local state went: %v", err)
	}
}

func TestUnrecordedMigratedSourceKeepsWhatItsBranchesNeed(t *testing.T) {
	for _, test := range []struct {
		name    string
		state   string
		pending bool
		kept    bool
	}{
		{name: "a publication pending", state: "dehydrated", pending: true, kept: true},
		{name: "nothing pending", state: "dehydrated"},
		{name: "a branch that needs the runtime", state: "dehydrating", kept: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			runsc := filepath.Join(dir, "runsc")
			script := "#!/bin/sh\ncase \"$3\" in\nlist) echo '[]' ;;\n*) echo \"unexpected command: $*\" >&2; exit 2 ;;\nesac\n"
			if err := os.WriteFile(runsc, []byte(script), 0755); err != nil {
				t.Fatal(err)
			}
			queue, err := ttcstorage.Open(filepath.Join(dir, "queue"), heldPublisher{})
			if err != nil {
				t.Fatal(err)
			}
			defer queue.Close()
			if test.pending {
				if err := queue.Enqueue(ttcstorage.Intent{Container: "fork-1", Branch: "x", PublicationID: "publication-1", Kind: "dehydrate", FilesystemBranch: "b-x"}); err != nil {
					t.Fatal(err)
				}
			}
			b := &runtimeBackend{root: "/runtime", runsc: runsc, dataRoot: filepath.Join(dir, "shared"), localRoot: filepath.Join(dir, "local"),
				operations: &familyOperations{}, publicationQueue: queue, nodeID: "n3"}
			capture := filepath.Join(dir, "local", "containers", "fork-1", "capture")
			if err := os.MkdirAll(filepath.Dir(capture), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(capture, []byte("pages"), 0600); err != nil {
				t.Fatal(err)
			}
			info := ttcbundle.ContainerInfo{
				ID: "fork-1", Name: "fork-1", DistributedFamilyID: "family", DistributedPhysicalRuntime: true,
				Branches: []ttcbundle.BranchInfo{{ID: "x", State: test.state, NodeID: "n3"}},
			}
			if err := b.removeUnrecordedMigratedSourceRuntime("fork-1", "y", &info); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(capture); (err == nil) != test.kept {
				t.Fatalf("the runtime's node-local state kept: %t, want %t", err == nil, test.kept)
			}
		})
	}
}

// A daemon starts on the records that a prune of a rehydrated branch's image
// leaves, whose control root is of an earlier snapshot than their memory: the
// record of the branch, which runs, and that of a runtime memory backing
// parked from it, as a dehydration of the branch parks one while another
// branch may still load from its image. The daemon refused to start on them,
// "control root object ... is not a filesystem root" (GitHub issue 10). A
// control root that is not a filesystem root is still refused, and a
// capture's record, as a dehydration publishes one or a fork of a dehydrated
// branch clones it, must have its control root of its own snapshot.
func TestStartupAcceptsTheControlRootOfAPrunedImage(t *testing.T) {
	memory := ttcsnapshot.ObjectID{Snapshot: 2, Kind: ttcsnapshot.ObjectKindMemoryNode, Ordinal: 0x90}.String()
	control := ttcsnapshot.ObjectID{Snapshot: 1, Kind: ttcsnapshot.ObjectKindMetadata, Ordinal: 0x6c}.String()
	notFilesystem := ttcsnapshot.ObjectID{Snapshot: 1, Kind: ttcsnapshot.ObjectKindMemoryNode, Ordinal: 0x6c}.String()
	pruned := func(object string) ttcbundle.BranchInfo {
		return ttcbundle.BranchInfo{
			ID: "main", State: "running", SnapshotID: 2,
			MemoryRoots: []string{"memory/0000000000000002/0"}, MemoryRootObjects: []string{memory},
			ControlRoot: "control/capture/0000000000000001", ControlRootObject: object,
		}
	}
	parked := func(object string) []ttcbundle.RuntimeMemoryBacking {
		branch := pruned(object)
		return []ttcbundle.RuntimeMemoryBacking{{
			ID: "main-0000000000000002", SnapshotID: branch.SnapshotID,
			MemoryRoots: branch.MemoryRoots, MemoryRootObjects: branch.MemoryRootObjects,
			ControlRoot: branch.ControlRoot, ControlRootObject: branch.ControlRootObject,
		}}
	}
	exited := ttcbundle.BranchInfo{ID: "main", State: "exited"}
	for _, test := range []struct {
		name     string
		branch   ttcbundle.BranchInfo
		backings []ttcbundle.RuntimeMemoryBacking
		err      string
	}{
		{name: "pruned branch", branch: pruned(control)},
		{name: "backing parked from a pruned branch", branch: exited, backings: parked(control)},
		{
			name: "branch whose control root is no filesystem root", branch: pruned(notFilesystem),
			err: "c@main: control root object " + notFilesystem + " is not a filesystem root; this root predates graph-native process control state and is not migrated",
		},
		{
			name: "backing whose control root is no filesystem root", branch: exited, backings: parked(notFilesystem),
			err: "c runtime memory backing main-0000000000000002: control root object " + notFilesystem + " is not a filesystem root",
		},
	} {
		dataRoot := t.TempDir()
		containerDir := filepath.Join(dataRoot, "containers", "c")
		info := ttcbundle.ContainerInfo{
			ID: "c", Name: "c", State: test.branch.State, BundleDir: filepath.Join(containerDir, "bundle"),
			Branches: []ttcbundle.BranchInfo{test.branch}, RuntimeMemoryBackings: test.backings,
		}
		if err := os.MkdirAll(info.BundleDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), info); err != nil {
			t.Fatal(err)
		}
		err := validatePersistedMemoryGraph(ttcbundle.Store{Root: dataRoot})
		if got := fmt.Sprint(err); err == nil && test.err != "" || err != nil && got != test.err {
			t.Errorf("%s: startup validation: %v, want %q", test.name, err, test.err)
		}
	}
	branch := pruned(control)
	for _, test := range []struct {
		snapshot     uint64
		root, object string
		err          string
	}{
		{snapshot: 2, root: branch.ControlRoot, object: control, err: "control root object " + control + " is not of snapshot 2"},
		{snapshot: 1, root: branch.ControlRoot, object: control},
		{snapshot: 2},
		{snapshot: 1, root: branch.ControlRoot, object: notFilesystem, err: "control root object " + notFilesystem + " is not a filesystem root"},
	} {
		err := validateGraphControlRoot(test.snapshot, test.root, test.object)
		if got := fmt.Sprint(err); err == nil && test.err != "" || err != nil && got != test.err {
			t.Errorf("capture of snapshot %d, control root %q: %v, want %q", test.snapshot, test.object, err, test.err)
		}
	}
}

// A daemon starts on the record of a branch dehydrated beside a live branch
// of its family, whose capture stays in the family's Sentry: it names the
// memory roots of the image it was forked from, and no control root. ttcd
// killed after such a dehydration never started again, "c@x: dehydrated
// branch omits graph-native process control state; this root is not
// migrated". A dehydrated branch whose capture is durable must still name
// its control root.
func TestStartupAcceptsAResidentDehydration(t *testing.T) {
	memory := ttcsnapshot.ObjectID{Snapshot: 1, Kind: ttcsnapshot.ObjectKindMemoryNode, Ordinal: 0x90}.String()
	for _, test := range []struct{ storage, err string }{
		{storage: ttcbundle.StorageResident},
		{storage: "local", err: "c@x: dehydrated branch omits graph-native process control state; this root is not migrated"},
	} {
		dataRoot := t.TempDir()
		containerDir := filepath.Join(dataRoot, "containers", "c")
		image := ttcbundle.BranchInfo{
			ID: "main", State: "running", SnapshotID: 1,
			MemoryRoots: []string{"memory/0000000000000001/0"}, MemoryRootObjects: []string{memory},
		}
		dehydrated := image
		dehydrated.ID, dehydrated.State, dehydrated.StorageState = "x", "dehydrated", test.storage
		info := ttcbundle.ContainerInfo{
			ID: "c", Name: "c", State: "running", BundleDir: filepath.Join(containerDir, "bundle"),
			Branches: []ttcbundle.BranchInfo{image, dehydrated},
		}
		if err := os.MkdirAll(info.BundleDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), info); err != nil {
			t.Fatal(err)
		}
		err := validatePersistedMemoryGraph(ttcbundle.Store{Root: dataRoot})
		if got := fmt.Sprint(err); err == nil && test.err != "" || err != nil && got != test.err {
			t.Errorf("a %s dehydration: startup validation: %v, want %q", test.storage, err, test.err)
		}
	}
}
