// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"gvisor.dev/gvisor/pkg/ttcsnapshot"
	"gvisor.dev/gvisor/runsc/ttc/cluster"
)

const sharedPublicationBridgeIntentVersion = 1

const (
	sharedPublicationBridgeTransaction = "transaction"
	sharedPublicationBridgePublication = "publication"
	sharedPublicationBridgeOrigin      = "origin"
)

// sharedPublicationBridgeIntent is the durable crash fence for the short
// provider-to-shared interval in which an immutable origin exists in the
// shared pack store but its eventual consumer has not installed replacement
// roots yet. It is snapshot-granular: page and file identities remain outside
// the control plane.
type sharedPublicationBridgeIntent struct {
	Version       int       `json:"version"`
	Snapshot      uint64    `json:"snapshot"`
	Kind          string    `json:"kind"`
	Transaction   string    `json:"transaction,omitempty"`
	Family        string    `json:"family,omitempty"`
	Branch        string    `json:"branch,omitempty"`
	PublicationID string    `json:"publication_id,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
}

func (i sharedPublicationBridgeIntent) validate() error {
	if i.Version != sharedPublicationBridgeIntentVersion || i.Snapshot == 0 {
		return errors.New("invalid shared publication bridge intent")
	}
	switch i.Kind {
	case sharedPublicationBridgeTransaction:
		if i.Transaction == "" || i.Family != "" || i.Branch != "" || i.PublicationID != "" {
			return errors.New("invalid transaction publication bridge intent")
		}
	case sharedPublicationBridgePublication:
		if i.Transaction != "" || i.Family == "" || i.Branch == "" || i.PublicationID == "" {
			return errors.New("invalid branch publication bridge intent")
		}
	case sharedPublicationBridgeOrigin:
		if i.Transaction != "" || i.Family != "" || i.Branch != "" || i.PublicationID != "" {
			return errors.New("invalid origin publication bridge intent")
		}
	default:
		return fmt.Errorf("unknown shared publication bridge intent kind %q", i.Kind)
	}
	return nil
}

func sharedPublicationBridgeIntentPath(sharedRoot string, snapshot ttcsnapshot.SnapshotID) string {
	return filepath.Join(sharedRoot, "cluster", "reference-bridges", fmt.Sprintf("%016x.json", uint64(snapshot)))
}

func persistSharedPublicationBridgeIntent(sharedRoot string, intent sharedPublicationBridgeIntent) error {
	return persistSharedPublicationBridgeIntentWithAuthority(sharedRoot, intent, nil)
}

// persistSharedPublicationBridgeIntentWithAuthority durably transfers bridge
// ownership from a completed operation to its next operation on the same
// immutable snapshot. The bridge's ledger roots are snapshot/object-derived,
// so they remain valid across this ownership handoff. Authority terminality is the
// fence that prevents a previous publisher from resuming after adoption.
func persistSharedPublicationBridgeIntentWithAuthority(sharedRoot string, intent sharedPublicationBridgeIntent, state *cluster.AuthorityState) error {
	if sharedRoot == "" {
		return errors.New("shared root is unavailable for publication bridge")
	}
	if err := intent.validate(); err != nil {
		return err
	}
	path := sharedPublicationBridgeIntentPath(sharedRoot, ttcsnapshot.SnapshotID(intent.Snapshot))
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	// One bounded directory lock avoids leaking a lock inode for every snapshot
	// ever created. Bridge ownership changes are control-plane operations, so
	// serializing them does not enter the guest data path.
	lock, err := os.OpenFile(filepath.Join(filepath.Dir(path), ".lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	if data, err := os.ReadFile(path); err == nil {
		var current sharedPublicationBridgeIntent
		if err := json.Unmarshal(data, &current); err != nil {
			return fmt.Errorf("decoding existing publication bridge intent: %w", err)
		}
		if err := current.validate(); err != nil {
			return err
		}
		if current.Snapshot != intent.Snapshot || current.Kind != intent.Kind || current.Transaction != intent.Transaction ||
			current.Family != intent.Family || current.Branch != intent.Branch || current.PublicationID != intent.PublicationID {
			// An origin handoff has no separate authority transaction whose
			// terminality can fence a concurrent attempt, so only its exact retry
			// may reuse the intent. Transaction and branch-publication owners are
			// safely replaceable only after the authority says they are terminal.
			if publicationBridgeOwnerLive(state, current) {
				return fmt.Errorf("snapshot %d publication bridge is owned by a different operation", intent.Snapshot)
			}
			return writeDurableJSON(path, intent)
		}
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return writeDurableJSON(path, intent)
}

func removeSharedPublicationBridgeIntent(sharedRoot string, snapshot ttcsnapshot.SnapshotID) error {
	path := sharedPublicationBridgeIntentPath(sharedRoot, snapshot)
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	directory, err := os.Open(filepath.Dir(path))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	syncErr := directory.Sync()
	return errors.Join(syncErr, directory.Close())
}

// loadSharedPublicationBridgeIntent returns the bridge intent recorded for
// snapshot, if there is one.
func loadSharedPublicationBridgeIntent(sharedRoot string, snapshot ttcsnapshot.SnapshotID) (sharedPublicationBridgeIntent, bool, error) {
	data, err := os.ReadFile(sharedPublicationBridgeIntentPath(sharedRoot, snapshot))
	if errors.Is(err, os.ErrNotExist) {
		return sharedPublicationBridgeIntent{}, false, nil
	}
	if err != nil {
		return sharedPublicationBridgeIntent{}, false, err
	}
	var intent sharedPublicationBridgeIntent
	if err := json.Unmarshal(data, &intent); err != nil {
		return sharedPublicationBridgeIntent{}, false, fmt.Errorf("decoding snapshot %d publication bridge intent: %w", snapshot, err)
	}
	if err := intent.validate(); err != nil {
		return sharedPublicationBridgeIntent{}, false, err
	}
	if intent.Snapshot != uint64(snapshot) {
		return sharedPublicationBridgeIntent{}, false, fmt.Errorf("snapshot %d publication bridge intent names snapshot %d", snapshot, intent.Snapshot)
	}
	return intent, true, nil
}

func loadSharedPublicationBridgeIntents(sharedRoot string) ([]sharedPublicationBridgeIntent, error) {
	directory := filepath.Join(sharedRoot, "cluster", "reference-bridges")
	entries, err := os.ReadDir(directory)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	intents := make([]sharedPublicationBridgeIntent, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		encoded := strings.TrimSuffix(entry.Name(), ".json")
		snapshot, parseErr := strconv.ParseUint(encoded, 16, 64)
		if parseErr != nil || snapshot == 0 || fmt.Sprintf("%016x", snapshot) != encoded {
			// Unknown files are never interpreted as TTC state.
			continue
		}
		data, err := os.ReadFile(filepath.Join(directory, entry.Name()))
		if errors.Is(err, os.ErrNotExist) {
			// Its owner removed it since the directory was read, as a
			// publication that completes does, without the directory's lock:
			// it is gone, as a later reading would find.
			continue
		}
		if err != nil {
			return nil, err
		}
		var intent sharedPublicationBridgeIntent
		if err := json.Unmarshal(data, &intent); err != nil {
			return nil, fmt.Errorf("decoding publication bridge intent %q: %w", entry.Name(), err)
		}
		if err := intent.validate(); err != nil {
			return nil, fmt.Errorf("validating publication bridge intent %q: %w", entry.Name(), err)
		}
		if intent.Snapshot != snapshot {
			return nil, fmt.Errorf("publication bridge intent %q names snapshot %d", entry.Name(), intent.Snapshot)
		}
		intents = append(intents, intent)
	}
	sort.Slice(intents, func(i, j int) bool { return intents[i].Snapshot < intents[j].Snapshot })
	return intents, nil
}

func publicationBridgeIntentNeeded(state *cluster.AuthorityState, intent sharedPublicationBridgeIntent) bool {
	if state == nil {
		return true
	}
	if _, volatile := state.VolatileOrigins[intent.Snapshot]; volatile {
		return false
	}
	if state.OriginDead(intent.Snapshot) {
		return false
	}
	if intent.Kind == sharedPublicationBridgeOrigin {
		// Origin handoff is performed only after a branch/transfer reference has
		// already been retained. A rebuild obtains that replacement from node
		// inventories, so the temporary bridge must not be resurrected.
		return false
	}
	return publicationBridgeOwnerLive(state, intent)
}

// publicationBridgeOwnerLive reports whether the operation that recorded a
// bridge may still resume it, which only the authority's record of that operation
// decides: whether the origin is still volatile does not, as the owner records
// its bridge before it publishes the origin. An origin handoff has no such
// record, so its owner is always taken as live.
func publicationBridgeOwnerLive(state *cluster.AuthorityState, intent sharedPublicationBridgeIntent) bool {
	if state == nil {
		return true
	}
	switch intent.Kind {
	case sharedPublicationBridgeTransaction:
		tx, ok := state.Transactions[intent.Transaction]
		return ok && !tx.Terminal()
	case sharedPublicationBridgePublication:
		for _, publication := range state.Publications {
			if publication.FamilyID == intent.Family && publication.BranchID == intent.Branch && publication.PublicationID == intent.PublicationID {
				return publication.State == cluster.PublicationPreparing || publication.State == cluster.PublicationReady
			}
		}
		return false
	default:
		return true
	}
}

// snapshotOriginsQuery is the query of the snapshot origins' records, which
// the shared-GC coordinator's passes read.
func snapshotOriginsQuery() cluster.AuthorityQuery {
	return withSnapshotOrigins(cluster.AuthorityQuery{})
}

// withSnapshotOrigins adds the snapshot origins' records to query.
func withSnapshotOrigins(query cluster.AuthorityQuery) cluster.AuthorityQuery {
	query.VolatileOrigins = cluster.All[uint64]()
	query.SharedOrigins = cluster.All[uint64]()
	query.RetiredOrigins = cluster.All[uint64]()
	return query
}

// sharedReferenceService serializes exact shared-origin reference mutations
// through the daemon holding the authority's shared-GC lease. The hot ledger lives only
// on TTC_LOCAL_ROOT and is rebuilt for every new lease generation from shared
// immutable manifests plus each live node's durable bounded root claims.
type sharedReferenceService struct {
	mu           sync.RWMutex
	activationMu sync.Mutex
	collectionMu sync.Mutex
	claimMu      sync.Mutex
	authority    *cluster.AuthorityCatalog
	packs        *ttcsnapshot.SharedPackStore
	// directory is where the ledger was journaled before it was kept in
	// memory; see rebuildLedger.
	directory   string
	localRoot   string
	sharedRoot  string
	nodeID      string
	incarnation string
	graph       *ttcsnapshot.Store
	peers       *distributedSourceRuntime
	lease       cluster.SharedGCLease
	ledger      *ttcsnapshot.ReferenceLedger
	// compactionExamined is protected by mu. It holds, for each origin found
	// not to need shared-pack compaction, or compacted, the ledger's
	// OriginChanges count then: shared-pack compaction is needed only once
	// logical collection removes some of an origin's objects, so an origin is
	// examined again only once its count advances. A new coordinator, which has
	// none, examines every origin once. Examining every origin after each
	// collection instead, and each one by scanning all the ledger's objects,
	// took 1.9 s of a 100,000-file family's removal.
	compactionExamined map[ttcsnapshot.SnapshotID]uint64
	// elect asks the node's coordinator election to try for the lease at
	// once; see electCoordinator.
	elect chan struct{}
	// coldMu serializes reconcileAuthoritativeColdReferences, and coldPass
	// numbers its passes; see coldReferenceMutations.
	coldMu   sync.Mutex
	coldPass uint64
	// stderr, if not nil, is where the service names the references it leaves
	// out, which keep nothing; see heldReferences. staleNamed holds those it
	// has named, each once, and staleMu guards it.
	stderr     io.Writer
	staleMu    sync.Mutex
	staleNamed map[string]struct{}
}

// nameStale names, on stderr and once in the daemon's life, the reference
// name, which keeps nothing; warning says what it is. A pass of the shared GC
// finds a stale root of a durable branch each time.
func (s *sharedReferenceService) nameStale(name, warning string) {
	if s == nil || s.stderr == nil {
		return
	}
	s.staleMu.Lock()
	defer s.staleMu.Unlock()
	if _, named := s.staleNamed[name]; named {
		return
	}
	if s.staleNamed == nil {
		s.staleNamed = make(map[string]struct{})
	}
	s.staleNamed[name] = struct{}{}
	fmt.Fprintf(s.stderr, "ttcd: warning: %s\n", warning)
}

// staleColdRoot is the warning that names a durable branch's root object that
// keeps nothing, name; owner describes the root, if it is known.
func staleColdRoot(name, owner string, object ttcsnapshot.ObjectID) string {
	if owner == "" {
		owner = fmt.Sprintf("shared reference %q", name)
	}
	return fmt.Sprintf("%s is object %s, which shared origin %d no longer holds; the shared GC leaves it out", owner, object, object.Snapshot)
}

// coldRootOwner describes root, which the cold manifest of branch of family
// names for filesystem, for a warning: its tree's root, or its diff base.
func coldRootOwner(family, branch string, filesystem coldFilesystemSnapshot, root ttcsnapshot.ObjectID) string {
	what := "root"
	if root.String() != filesystem.Root.Root {
		what = "diff base"
	}
	return fmt.Sprintf("the %s of filesystem %q of branch %q of %q", what, filesystem.Root.Source, branch, family)
}

// electCoordinator asks this node's coordinator election to try for the
// lease at once, as a publication that finds no coordinator does: a node
// looks for one only a third of the lease after it last found another
// holding it, and one that held it stopped since.
func (s *sharedReferenceService) electCoordinator() {
	if s == nil {
		return
	}
	select {
	case s.elect <- struct{}{}:
	default:
	}
}

// elections is what electCoordinator sends the node's election.
func (s *sharedReferenceService) elections() <-chan struct{} {
	if s == nil {
		return nil
	}
	return s.elect
}

// activeFor reports whether the service's ledger is open under lease: whether
// this node coordinates under it yet, which its election makes it once it
// takes the lease.
func (s *sharedReferenceService) activeFor(lease cluster.SharedGCLease) bool {
	if s == nil {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.ledger != nil && s.lease.Generation == lease.Generation
}

// unexaminedOrigin is the compactionExamined count of an origin that a new
// coordinator has yet to examine.
const unexaminedOrigin = math.MaxUint64

func newSharedReferenceService(sharedRoot, localRoot, nodeID, incarnation string, authority *cluster.AuthorityCatalog, packs *ttcsnapshot.SharedPackStore, graph *ttcsnapshot.Store, peers *distributedSourceRuntime) *sharedReferenceService {
	return &sharedReferenceService{
		authority: authority, packs: packs, nodeID: nodeID, incarnation: incarnation,
		directory: filepath.Join(localRoot, "snapshot-graph", "shared-reference-ledger"), localRoot: localRoot, sharedRoot: sharedRoot,
		graph: graph, peers: peers, elect: make(chan struct{}, 1),
	}
}

// SnapshotReferenceInventory returns the locally durable claim set. The
// intent itself reserves every not-yet-released group: it is written before
// provider contact, so recovery remains safe across a lost retain response or
// coordinator turnover in the middle of a multi-root operation.
func (s *sharedReferenceService) SnapshotReferenceInventory(_ context.Context, _ string) (*cluster.SnapshotReferenceInventory, error) {
	if s == nil || s.localRoot == "" {
		return nil, errors.New("snapshot reference inventory is unavailable")
	}
	s.claimMu.Lock()
	defer s.claimMu.Unlock()
	dir := filepath.Join(s.localRoot, "graph-references")
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return &cluster.SnapshotReferenceInventory{NodeID: s.nodeID, Incarnation: s.incarnation}, nil
	}
	if err != nil {
		return nil, err
	}
	var intents []graphReferenceIntent
	named := make(map[uint64]struct{})
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		intent, err := readGraphReferenceIntent(filepath.Join(dir, entry.Name()))
		if errors.Is(err, os.ErrNotExist) {
			// Released since the directory was read: a claim's file goes only
			// once the ledger has let go of what it retained.
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("reading reference claim %q: %w", entry.Name(), err)
		}
		intents = append(intents, intent)
		for _, group := range intent.Groups {
			named[group.Origin] = struct{}{}
		}
	}
	dead := make(map[uint64]struct{})
	if s.authority != nil && len(named) != 0 {
		origins := make([]uint64, 0, len(named))
		for origin := range named {
			origins = append(origins, origin)
		}
		state, err := s.authority.AuthorityStateOf(cluster.OriginsQuery(origins...))
		if err != nil {
			return nil, fmt.Errorf("reading the claimed snapshot origins: %w", err)
		}
		for _, origin := range origins {
			if state.OriginDead(origin) {
				dead[origin] = struct{}{}
			}
		}
	}
	var claims []cluster.SnapshotReferenceClaim
	for _, intent := range intents {
		claims = append(claims, snapshotReferenceClaims(intent, dead)...)
	}
	sort.Slice(claims, func(i, j int) bool {
		if claims[i].Origin != claims[j].Origin {
			return claims[i].Origin < claims[j].Origin
		}
		return claims[i].Operation < claims[j].Operation
	})
	return &cluster.SnapshotReferenceInventory{NodeID: s.nodeID, Incarnation: s.incarnation, Claims: claims}, nil
}

func snapshotReferenceClaims(intent graphReferenceIntent, dead map[uint64]struct{}) []cluster.SnapshotReferenceClaim {
	claims := make([]cluster.SnapshotReferenceClaim, 0, len(intent.Groups))
	for _, group := range intent.Groups {
		if group.Released {
			continue
		}
		// A release reaches the exact reference ledger before the intent is
		// marked complete. If the daemon dies between those two durable
		// writes, collection may legitimately retire the now-unreferenced
		// origin. Reporting the stale local intent as a live claim would then
		// make every future ledger rebuild reject the retired origin, while
		// the release cannot finish without an active ledger. Retirement is
		// irreversible proof that this release was already applied, and an
		// abandoned origin has no references.
		if _, done := dead[group.Origin]; done {
			continue
		}
		claims = append(claims, cluster.SnapshotReferenceClaim{
			Origin: group.Origin, Operation: intent.Operation,
			Roots: append([]cluster.SnapshotRootBinding(nil), group.Roots...),
		})
	}
	return claims
}

// activeSharedClaimReferences collects the exact shared-origin roots claimed
// by every execution incarnation that has not been fenced. A node-local intent
// is written before its retain RPC and remains present until its release RPC is
// durably acknowledged, so the union is a conservative, crash-safe inventory.
//
// This inventory is deliberately queried from live nodes instead of inferred
// from the authority branch records. A branch can own roots during target preparation or
// an asynchronous handoff before its final visible record is committed.
func (s *sharedReferenceService) activeSharedClaimReferences(state *cluster.AuthorityState, deadline time.Time) (map[ttcsnapshot.SnapshotID]map[string]ttcsnapshot.ObjectID, error) {
	if s == nil || s.peers == nil || state == nil {
		return nil, errors.New("shared reference inventory is unavailable")
	}
	desired := make(map[ttcsnapshot.SnapshotID]map[string]ttcsnapshot.ObjectID)
	nodes := make([]cluster.NodeRecord, 0, len(state.Nodes))
	for _, node := range state.Nodes {
		if node.State != cluster.NodeOffline {
			nodes = append(nodes, node)
		}
	}
	sort.Slice(nodes, func(i, j int) bool { return nodes[i].NodeID < nodes[j].NodeID })
	observed := state.HolderObservedAt
	if observed.IsZero() {
		observed = time.Now()
	}
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	for _, node := range nodes {
		if !node.LeaseActive(observed) {
			return nil, fmt.Errorf("node %s/%s has not been fenced and cannot provide a current reference inventory", node.NodeID, node.Incarnation)
		}
		var inventory *cluster.SnapshotReferenceInventory
		var err error
		if node.NodeID == s.nodeID && node.Incarnation == s.incarnation {
			inventory, err = s.SnapshotReferenceInventory(ctx, s.nodeID)
		} else {
			peer, peerErr := s.peers.peer(node.NodeID, false)
			if peerErr != nil {
				return nil, peerErr
			}
			inventory, err = peer.SnapshotReferenceInventory(ctx)
		}
		if err != nil {
			return nil, fmt.Errorf("reading snapshot reference claims from node %s: %w", node.NodeID, err)
		}
		if inventory == nil || inventory.NodeID != node.NodeID || inventory.Incarnation != node.Incarnation {
			return nil, fmt.Errorf("snapshot reference inventory identity is %v/%v, want %s/%s", inventoryNodeID(inventory), inventoryIncarnation(inventory), node.NodeID, node.Incarnation)
		}
		for _, claim := range inventory.Claims {
			if _, retired := state.RetiredOrigins[claim.Origin]; retired {
				return nil, fmt.Errorf("node %s claims retired snapshot origin %d", node.NodeID, claim.Origin)
			}
			if state.OriginDead(claim.Origin) {
				// Abandoned, or retired and deleted since the node read it.
				continue
			}
			if _, volatile := state.VolatileOrigins[claim.Origin]; volatile {
				continue
			}
			origin := ttcsnapshot.SnapshotID(claim.Origin)
			roots, err := graphReferenceRoots(origin, claim.Operation, claim.Roots)
			if err != nil {
				return nil, fmt.Errorf("validating node %s reference claim: %w", node.NodeID, err)
			}
			if desired[origin] == nil {
				desired[origin] = make(map[string]ttcsnapshot.ObjectID)
			}
			for name, object := range roots {
				if previous, exists := desired[origin][name]; exists && previous != object {
					return nil, fmt.Errorf("reference claim %q selects both %s and %s", name, previous, object)
				}
				desired[origin][name] = object
			}
		}
	}
	return desired, nil
}

func (s *sharedReferenceService) drainOutbox(ctx context.Context, limit int) (int, error) {
	if limit <= 0 {
		return 0, nil
	}
	delivered := 0
	for delivered < limit {
		batchLimit := limit - delivered
		if batchLimit > 512 {
			batchLimit = 512
		}
		var pending []ttcsnapshot.OutboundReference
		if err := s.withLedger(func(ledger *ttcsnapshot.ReferenceLedger) error {
			pending = ledger.PendingOutboundBatch(batchLimit)
			return nil
		}); err != nil {
			return delivered, err
		}
		if len(pending) == 0 {
			return delivered, nil
		}
		state, err := s.authority.AuthorityStateOf(snapshotOriginsQuery())
		if err != nil {
			return delivered, err
		}
		for offset := 0; offset < len(pending); {
			outbound := pending[offset]
			if state.OriginDead(uint64(outbound.Child.Snapshot)) {
				if outbound.Retain {
					return delivered, fmt.Errorf("cannot retain abandoned or retired snapshot origin %d", outbound.Child.Snapshot)
				}
				delivered++
				offset++
				continue
			}
			provider, volatile := state.VolatileOrigins[uint64(outbound.Child.Snapshot)]
			end := offset + 1
			if !volatile {
				err = s.withLedger(func(ledger *ttcsnapshot.ReferenceLedger) error {
					mutations := make([]ttcsnapshot.SnapshotReferenceMutation, 0, len(pending)-offset)
					for end = offset; end < len(pending); end++ {
						candidate := pending[end]
						if state.OriginDead(uint64(candidate.Child.Snapshot)) {
							break
						}
						if _, candidateVolatile := state.VolatileOrigins[uint64(candidate.Child.Snapshot)]; candidateVolatile {
							break
						}
						if candidate.Retain && ledger.OwnsEdge(candidate.Parent, outboundSlot(candidate.Name), candidate.Child) {
							continue
						}
						mutations = append(mutations, ttcsnapshot.SnapshotReferenceMutation{
							Operation: candidate.Operation, Name: candidate.Name,
							Object: candidate.Child, Retain: candidate.Retain,
						})
					}
					return ledger.ApplyReferences(mutations)
				})
			} else if provider.NodeID == s.nodeID {
				roots := make(map[string]ttcsnapshot.ObjectID)
				for end = offset; end < len(pending); end++ {
					candidate := pending[end]
					candidateProvider, candidateVolatile := state.VolatileOrigins[uint64(candidate.Child.Snapshot)]
					if !candidateVolatile || candidateProvider.NodeID != s.nodeID || candidate.Retain != outbound.Retain {
						break
					}
					roots["bridge/"+candidate.Name] = candidate.Child
				}
				if outbound.Retain {
					err = s.graph.RetainRoots(roots)
				} else {
					err = s.graph.ReleaseRetainedRoots(roots)
				}
			} else {
				if s.peers == nil {
					return delivered, errors.New("cluster peer routing is unavailable")
				}
				peer, peerErr := s.peers.peer(provider.NodeID, false)
				if peerErr != nil {
					return delivered, peerErr
				}
				// The wire API remains element-addressed because a provider may
				// change at an origin boundary. Delivery is idempotent, while the
				// source acknowledgement below still commits the whole prefix once.
				for end = offset; end < len(pending); end++ {
					candidate := pending[end]
					candidateProvider, candidateVolatile := state.VolatileOrigins[uint64(candidate.Child.Snapshot)]
					if !candidateVolatile || candidateProvider.NodeID != provider.NodeID {
						break
					}
					wireOperation := fmt.Sprintf("edge-%016x-%016x", uint64(candidate.Parent.Snapshot), candidate.Sequence)
					if err = peer.ApplySnapshotReference(ctx, uint64(candidate.Child.Snapshot), wireOperation, candidate.Name, candidate.Child.String(), candidate.Retain); err != nil {
						break
					}
				}
			}
			if err != nil {
				return delivered, err
			}
			offset = end
		}
		last := pending[len(pending)-1].Sequence
		if err := s.withLedger(func(ledger *ttcsnapshot.ReferenceLedger) error {
			return ledger.AcknowledgeOutboundThrough(last)
		}); err != nil {
			return delivered, err
		}
		delivered += len(pending)
	}
	return delivered, nil
}

func outboundSlot(name string) uint16 {
	index := strings.LastIndexByte(name, '/')
	if index < 0 {
		return 0
	}
	value, err := strconv.ParseUint(name[index+1:], 16, 16)
	if err != nil {
		return 0
	}
	return uint16(value)
}

// providerBaselineReferenceName scopes provider-local roots and pins to the
// immutable origin whose handoff journal mutates them. Repository branch names
// are intentionally stable across generations, so two simultaneously live
// origins may otherwise select different objects with the same root name.
// Structural incoming-edge bridges remain canonical: they identify the parent
// object and slot globally and are replaced by that exact edge when the parent
// origin is imported.
func providerBaselineReferenceName(origin ttcsnapshot.SnapshotID, name string) string {
	if strings.HasPrefix(name, "root/bridge/edge/") ||
		(!strings.HasPrefix(name, "root/") && !strings.HasPrefix(name, "pin/")) {
		return name
	}
	digest := sha256.Sum256([]byte(name))
	return fmt.Sprintf("root/provider/%016x/%x", uint64(origin), digest)
}

func providerBaselineReferences(origin ttcsnapshot.SnapshotID, references map[string]ttcsnapshot.ObjectID) map[string]ttcsnapshot.ObjectID {
	result := make(map[string]ttcsnapshot.ObjectID, len(references))
	for name, object := range references {
		result[providerBaselineReferenceName(origin, name)] = object
	}
	return result
}

// incomingEdgeParent decodes the canonical owner-crossing edge reference
// emitted by the snapshot graph. A shared manifest is immutable, so it may
// retain historical bridge names after the parent origin is permanently
// abandoned or retired; coordinator rebuild must classify those names rather
// than treating every manifest entry as currently live.
func incomingEdgeParent(name string) (ttcsnapshot.ObjectID, bool, error) {
	effective := strings.TrimPrefix(name, "root/bridge/")
	if !strings.HasPrefix(effective, "edge/") {
		return ttcsnapshot.ObjectID{}, false, nil
	}
	parts := strings.Split(effective, "/")
	if len(parts) != 3 {
		return ttcsnapshot.ObjectID{}, true, fmt.Errorf("malformed incoming edge reference %q", name)
	}
	parent, err := ttcsnapshot.ParseObjectID(parts[1])
	if err != nil {
		return ttcsnapshot.ObjectID{}, true, fmt.Errorf("parsing incoming edge reference %q: %w", name, err)
	}
	if _, err := strconv.ParseUint(parts[2], 16, 16); err != nil {
		return ttcsnapshot.ObjectID{}, true, fmt.Errorf("parsing incoming edge slot in %q: %w", name, err)
	}
	return parent, true, nil
}

// heldReferences splits references, roots that name objects of an origin
// whose objects are objects, into those whose object the origin holds and the
// sorted names of the rest, which keep nothing. An origin's pack keeps every
// object it was published with until the coordinator collects one, once
// nothing it counts refers to it, and compacts it out.
//
// A node may claim such an object still. The coordinator counts no claim of a
// node gone offline, as a node goes whose start fails, and the node keeps its
// claims to start again with: a node whose remote fork had been rehydrated
// failed its start so, "graph memory handoff failed" (see
// refreshDistributedGraphHandoffsAtStartup), and the fork's handoff root,
// which only the node's claims kept, was collected. A node also claims a
// collected object if it died after its release reached the ledger and before
// its intent recorded that, or if it retained the object again by an
// operation the ledger had applied and released before, which the ledger
// takes for a replay and counts nothing of. A durable branch names one too:
// the fork's filesystem diff base, which only its node's claim kept, was
// collected with the handoff root, and the fork's next dehydration published
// a cold manifest that names it.
//
// Retained in a rebuild, such a reference failed it, "owned object ...
// cannot be retained", and every rebuild after: no node could coordinate the
// shared GC, no publication could commit, and a claim's own release, which
// waits for a coordinator, could not finish either. Retained by a pass of the
// coordinator's, a branch's root failed the pass, and every one after, and
// the stop of the coordinator's node with them.
func heldReferences(objects []ttcsnapshot.Object, references map[string]ttcsnapshot.ObjectID) (map[string]ttcsnapshot.ObjectID, []string) {
	if len(references) == 0 {
		return references, nil
	}
	present := make(map[ttcsnapshot.ObjectID]struct{}, len(objects))
	for _, object := range objects {
		present[object.ID] = struct{}{}
	}
	held := make(map[string]ttcsnapshot.ObjectID, len(references))
	var stale []string
	for name, object := range references {
		if _, ok := present[object]; ok {
			held[name] = object
		} else {
			stale = append(stale, name)
		}
	}
	sort.Strings(stale)
	return held, stale
}

func manifestReferenceIsLive(state *cluster.AuthorityState, name string) (bool, error) {
	parent, edge, err := incomingEdgeParent(name)
	if err != nil || !edge {
		return !edge, err
	}
	if state == nil || uint64(parent.Snapshot) >= state.NextSnapshotID {
		return false, fmt.Errorf("incoming edge reference %q names unallocated parent origin %d", name, parent.Snapshot)
	}
	return !state.OriginDead(uint64(parent.Snapshot)), nil
}

func (s *sharedReferenceService) rebuildLedger(lease cluster.SharedGCLease) (*ttcsnapshot.ReferenceLedger, error) {
	if s == nil || s.authority == nil || s.packs == nil || s.peers == nil {
		return nil, errors.New("shared reference rebuild is unavailable")
	}
	state, err := s.authority.AuthorityState()
	if err != nil {
		return nil, err
	}
	if state.SharedGC.NodeID != lease.NodeID || state.SharedGC.Incarnation != lease.Incarnation || state.SharedGC.Generation != lease.Generation || !time.Now().Before(state.SharedGC.ExpiresAt) {
		return nil, errors.New("shared reference lease changed before rebuild")
	}
	// The ledger is kept in memory. A coordinator builds it anew whenever it
	// takes the lease, from the shared manifests and every node's claims, and
	// never reads what an earlier one kept: journaled, each of its changes
	// was a write and a sync, an import a record of every object, and each
	// build and every 16 MB of changes a checkpoint of the whole ledger, for
	// nothing. The directory holds what an earlier TTC wrote.
	if err := os.RemoveAll(s.directory); err != nil {
		return nil, err
	}
	ledger := ttcsnapshot.NewReferenceLedger()
	fail := func(err error) (*ttcsnapshot.ReferenceLedger, error) {
		_ = ledger.Close()
		return nil, err
	}

	// A cold branch's original canonical roots remain live exactly while the authority
	// names its immutable memory snapshot. Cross-origin tree edges are rebuilt
	// from immutable objects, never copied reference counters.
	coldMemoryReferences := make(map[ttcsnapshot.SnapshotID]map[string]ttcsnapshot.ObjectID)
	coldFilesystemReferences := make(map[ttcsnapshot.SnapshotID]map[string]ttcsnapshot.ObjectID)
	// coldFilesystemOwners describes each of coldFilesystemReferences' roots,
	// for the warning that names one that keeps nothing.
	coldFilesystemOwners := make(map[string]string)
	addFilesystemRoots := func(family, branch, publication, relative string) error {
		if relative == "" {
			return nil
		}
		identity := coldBranchReferenceIdentity(family, branch, publication)
		path := filepath.Join(s.sharedRoot, relative)
		if err := validateColdManifestPath(s.sharedRoot, path); err != nil {
			return err
		}
		manifest, err := readColdBranchManifest(path)
		if err != nil {
			return err
		}
		for _, filesystem := range manifest.Filesystems {
			references, err := coldFilesystemRootReferences(state, identity, filesystem)
			if err != nil {
				return err
			}
			for name, root := range references {
				if coldFilesystemReferences[root.Snapshot] == nil {
					coldFilesystemReferences[root.Snapshot] = make(map[string]ttcsnapshot.ObjectID)
				}
				coldFilesystemReferences[root.Snapshot][name] = root
				coldFilesystemOwners[name] = coldRootOwner(family, branch, filesystem, root)
			}
		}
		return nil
	}
	for _, branch := range state.Branches {
		_, memoryVolatile := state.VolatileOrigins[branch.Roots.MemorySnapshot]
		if !branch.Corrupted && branch.Roots.MemorySnapshot != 0 && !memoryVolatile && !state.OriginDead(branch.Roots.MemorySnapshot) {
			origin := ttcsnapshot.SnapshotID(branch.Roots.MemorySnapshot)
			manifest, err := s.packs.Manifest(origin)
			if err != nil {
				return fail(fmt.Errorf("reading branch memory roots: %w", err))
			}
			if coldMemoryReferences[origin] == nil {
				coldMemoryReferences[origin] = make(map[string]ttcsnapshot.ObjectID)
			}
			identity := coldBranchReferenceIdentity(branch.FamilyID, branch.BranchID, branch.PublicationID)
			for name, object := range manifest.References {
				if strings.HasPrefix(name, "root/") {
					coldMemoryReferences[origin][coldMemoryReferenceName(origin, identity, name, object)] = object
				}
			}
		}
		if !branch.Corrupted {
			if err := addFilesystemRoots(branch.FamilyID, branch.BranchID, branch.PublicationID, branch.Roots.FilesystemRoot); err != nil {
				return fail(fmt.Errorf("reading branch filesystem roots: %w", err))
			}
		}
	}
	// Complete() transfers each origin's reference authority before it commits
	// the branch roots. A coordinator rebuild in that interval must retain the
	// publication's already-shared candidate roots; otherwise it can discard a
	// graph after provider handoff but immediately before the final branch CAS.
	// The candidate uses the final branch reference names, so commit changes no
	// counts. Origins that are still volatile remain protected by the provider.
	for _, publication := range state.Publications {
		if publication.State != cluster.PublicationReady || (publication.CandidateRoots.MemorySnapshot == 0 && publication.CandidateRoots.FilesystemRoot == "") {
			continue
		}
		_, memoryVolatile := state.VolatileOrigins[publication.CandidateRoots.MemorySnapshot]
		if publication.CandidateRoots.MemorySnapshot != 0 && !memoryVolatile && !state.OriginDead(publication.CandidateRoots.MemorySnapshot) {
			origin := ttcsnapshot.SnapshotID(publication.CandidateRoots.MemorySnapshot)
			manifest, err := s.packs.Manifest(origin)
			if err != nil {
				return fail(fmt.Errorf("reading publication memory roots: %w", err))
			}
			if coldMemoryReferences[origin] == nil {
				coldMemoryReferences[origin] = make(map[string]ttcsnapshot.ObjectID)
			}
			identity := coldBranchReferenceIdentity(publication.FamilyID, publication.BranchID, publication.PublicationID)
			for name, object := range manifest.References {
				if strings.HasPrefix(name, "root/") {
					coldMemoryReferences[origin][coldMemoryReferenceName(origin, identity, name, object)] = object
				}
			}
		}
		if publication.CandidateRoots.FilesystemRoot != "" {
			if err := addFilesystemRoots(publication.FamilyID, publication.BranchID, publication.PublicationID, publication.CandidateRoots.FilesystemRoot); err != nil {
				// Ready is committed before the publisher creates the cold
				// manifest. Until the first origin handoff, the provider remains
				// authoritative, so a missing candidate manifest is expected and
				// must not prevent coordinator activation.
				if !errors.Is(err, os.ErrNotExist) {
					return fail(fmt.Errorf("reading publication filesystem roots: %w", err))
				}
			}
		}
	}

	// Reconstruct the temporary roots that cover a provider-to-shared handoff.
	// The intent is written before the first coordinator mutation, so a new
	// lease holder can close every crash prefix without relying on the previous
	// coordinator's local operation receipts.
	publicationBridgeReferencesByOrigin := make(map[ttcsnapshot.SnapshotID]map[string]ttcsnapshot.ObjectID)
	bridgeIntents, err := loadSharedPublicationBridgeIntents(s.sharedRoot)
	if err != nil {
		return fail(fmt.Errorf("reading publication bridge intents: %w", err))
	}
	for _, intent := range bridgeIntents {
		if !publicationBridgeIntentNeeded(state, intent) {
			continue
		}
		origin := ttcsnapshot.SnapshotID(intent.Snapshot)
		manifest, err := s.packs.Manifest(origin)
		if err != nil {
			return fail(fmt.Errorf("reading publication bridge origin %d: %w", origin, err))
		}
		roots := make(map[string]ttcsnapshot.ObjectID)
		for _, bridge := range publicationBridgeReferences(origin, manifest.References) {
			roots[bridge.Name] = bridge.Object
		}
		publicationBridgeReferencesByOrigin[origin] = roots
	}

	// Query every unfenced execution incarnation. If one cannot prove its
	// claims, GC remains unavailable, but normal reads and execution continue.
	// Claims must be part of each origin's initial baseline: the rebuild
	// reclaims the objects nothing refers to once every origin is in, after
	// which a later retain is forbidden from resurrecting them.
	claimReferences, err := s.activeSharedClaimReferences(state, lease.ExpiresAt)
	if err != nil {
		return fail(err)
	}

	manifests, err := s.packs.Manifests()
	if err != nil {
		return fail(err)
	}
	imported := make(map[ttcsnapshot.SnapshotID]struct{}, len(manifests))
	for _, manifest := range manifests {
		if _, retired := state.RetiredOrigins[uint64(manifest.Snapshot)]; retired {
			// The coordinator completes its deletion; see RetiredSharedSnapshots.
			continue
		}
		if state.OriginDead(uint64(manifest.Snapshot)) {
			busy, discardErr := s.packs.DiscardHandoff(manifest.Snapshot)
			if discardErr != nil {
				return fail(fmt.Errorf("discarding abandoned snapshot origin %d: %w", manifest.Snapshot, discardErr))
			}
			if busy {
				return fail(fmt.Errorf("discarding abandoned snapshot origin %d: pack is busy", manifest.Snapshot))
			}
			continue
		}
		// Publication writes immutable pack bytes before authority handoff.
		// While the authority still names a volatile provider, that provider's ledger is
		// authoritative and a coordinator must not pre-import a speculative pack:
		// doing so with no local roots would make its objects reclaiming and cause
		// the later exact handoff to look like an idempotent import.
		if _, volatile := state.VolatileOrigins[uint64(manifest.Snapshot)]; volatile {
			continue
		}
		objects := make([]ttcsnapshot.Object, len(manifest.Objects))
		for index, packed := range manifest.Objects {
			objects[index] = packed.Object
		}
		// Retain every provider baseline long enough to import all origins.
		// Parent origins may sort after their children, and the ledger forbids
		// resurrecting a zero-count object. Namespacing ordinary roots avoids
		// collisions between repositories; incoming-edge bridge names stay
		// canonical so a subsequently imported parent can replace them in place.
		references := make(map[string]ttcsnapshot.ObjectID, len(manifest.References))
		for name, object := range manifest.References {
			live, err := manifestReferenceIsLive(state, name)
			if err != nil {
				return fail(fmt.Errorf("validating snapshot %d manifest reference: %w", manifest.Snapshot, err))
			}
			if !live {
				continue
			}
			if strings.HasPrefix(name, "root/bridge/edge/") {
				references[name] = object
			} else {
				references[providerBaselineReferenceName(manifest.Snapshot, name)] = object
			}
		}
		for name, object := range coldMemoryReferences[manifest.Snapshot] {
			references[name] = object
		}
		claims, stale := heldReferences(objects, claimReferences[manifest.Snapshot])
		for _, name := range stale {
			s.nameStale(name, fmt.Sprintf("shared reference claim %q names object %s, which shared origin %d no longer holds; the claim keeps nothing", name, claimReferences[manifest.Snapshot][name], manifest.Snapshot))
		}
		for name, object := range claims {
			if previous, exists := references[name]; exists && previous != object {
				return fail(fmt.Errorf("reference %q selects both %s and %s", name, previous, object))
			}
			references[name] = object
		}
		roots, stale := heldReferences(objects, coldFilesystemReferences[manifest.Snapshot])
		for _, name := range stale {
			s.nameStale(name, staleColdRoot(name, coldFilesystemOwners[name], coldFilesystemReferences[manifest.Snapshot][name]))
		}
		for name, object := range roots {
			if previous, exists := references[name]; exists && previous != object {
				return fail(fmt.Errorf("reference %q selects both %s and %s", name, previous, object))
			}
			references[name] = object
		}
		for name, object := range publicationBridgeReferencesByOrigin[manifest.Snapshot] {
			if previous, exists := references[name]; exists && previous != object {
				return fail(fmt.Errorf("reference %q selects both %s and %s", name, previous, object))
			}
			references[name] = object
		}
		// A parent origin's structural edges into this one come in with the
		// parent, and its baseline names only the references the origin had
		// when its manifest was written: an object that a later origin's edges
		// alone refer to has none in it. Imported one at a time, the object was
		// reclaiming before its parent came in, and the parent's import failed
		// for good, "object ... references unavailable owned child ...": no
		// node could take the shared GC, and a draining node's stop, waiting
		// for its handoffs, waited for good. The objects nothing refers to are
		// reclaimed once every origin is in.
		if err := ledger.ImportOriginUnreclaimed(manifest.Snapshot, objects, references); err != nil {
			return fail(fmt.Errorf("importing shared origin %d during rebuild: %w", manifest.Snapshot, err))
		}
		imported[manifest.Snapshot] = struct{}{}
	}
	origins := make([]ttcsnapshot.SnapshotID, 0, len(imported))
	for origin := range imported {
		origins = append(origins, origin)
	}
	if err := ledger.ReclaimUnreferenced(origins); err != nil {
		return fail(fmt.Errorf("reclaiming unreferenced shared objects during rebuild: %w", err))
	}
	// All structural cross-origin edges and authoritative roots are now
	// present. Remove the temporary provider baselines; only authority-selected cold
	// roots and incarnation-bound active claims remain.
	inspection := ledger.Inspect()
	for name, object := range inspection.References {
		if !strings.HasPrefix(name, "root/provider/") {
			continue
		}
		operation := fmt.Sprintf("rebuild/%016x/release/%s", lease.Generation, name)
		if err := ledger.ApplyReference(operation, name, object, false); err != nil {
			return fail(fmt.Errorf("releasing provider baseline reference %q: %w", name, err))
		}
	}
	for origin := range claimReferences {
		if _, ok := imported[origin]; !ok {
			return fail(fmt.Errorf("active references select shared origin %d without a committed manifest", origin))
		}
	}
	for origin := range coldFilesystemReferences {
		if _, ok := imported[origin]; !ok {
			return fail(fmt.Errorf("cold filesystem references shared origin %d without a committed manifest", origin))
		}
	}
	for origin := range coldMemoryReferences {
		if _, ok := imported[origin]; !ok {
			return fail(fmt.Errorf("cold memory references shared origin %d without a committed manifest", origin))
		}
	}
	for origin := range publicationBridgeReferencesByOrigin {
		if _, ok := imported[origin]; !ok {
			return fail(fmt.Errorf("publication bridge references shared origin %d without a committed manifest", origin))
		}
	}
	return ledger, nil
}

func inventoryNodeID(inventory *cluster.SnapshotReferenceInventory) string {
	if inventory == nil {
		return "<nil>"
	}
	return inventory.NodeID
}

func inventoryIncarnation(inventory *cluster.SnapshotReferenceInventory) string {
	if inventory == nil {
		return "<nil>"
	}
	return inventory.Incarnation
}

func (s *sharedReferenceService) activate(lease cluster.SharedGCLease) error {
	if s == nil || lease.Generation == 0 || lease.NodeID != s.nodeID || lease.Incarnation != s.incarnation || !time.Now().Before(lease.ExpiresAt) {
		return errors.New("invalid shared reference coordinator lease")
	}
	s.activationMu.Lock()
	defer s.activationMu.Unlock()
	s.mu.Lock()
	if s.ledger != nil && s.lease.Generation == lease.Generation {
		s.lease = lease
		s.mu.Unlock()
		return nil
	}
	if s.ledger != nil {
		_ = s.ledger.Close()
		s.ledger = nil
		s.lease = cluster.SharedGCLease{}
	}
	s.mu.Unlock()
	ledger, err := s.rebuildLedger(lease)
	if err != nil {
		return err
	}
	current, err := s.authority.SharedGCLease()
	if err != nil || current.NodeID != lease.NodeID || current.Incarnation != lease.Incarnation || current.Generation != lease.Generation || !time.Now().Before(current.ExpiresAt) {
		ledger.Close()
		if err != nil {
			return err
		}
		return errors.New("shared reference coordinator lease changed while opening ledger")
	}
	s.mu.Lock()
	s.ledger, s.lease = ledger, current
	s.compactionExamined = nil
	s.mu.Unlock()
	return nil
}

func (s *sharedReferenceService) deactivate() error {
	if s == nil {
		return nil
	}
	s.activationMu.Lock()
	defer s.activationMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	var err error
	if s.ledger != nil {
		err = s.ledger.Close()
	}
	s.ledger = nil
	s.lease = cluster.SharedGCLease{}
	s.compactionExamined = nil
	return err
}

func (s *sharedReferenceService) withLedger(fn func(*ttcsnapshot.ReferenceLedger) error) error {
	if s == nil || fn == nil {
		return errors.New("shared reference coordinator is unavailable")
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.ledger == nil || s.lease.Generation == 0 {
		return errors.New("this daemon does not hold an active shared reference lease")
	}
	current, err := s.authority.SharedGCLease()
	if err != nil {
		return err
	}
	if current.NodeID != s.lease.NodeID || current.Incarnation != s.lease.Incarnation || current.Generation != s.lease.Generation || !time.Now().Before(current.ExpiresAt) {
		return errors.New("shared reference lease is stale")
	}
	return fn(s.ledger)
}

func (s *sharedReferenceService) authorizeProvider(peer string, snapshot uint64) error {
	provider, volatile, err := s.authority.SnapshotProvider(snapshot)
	if err != nil {
		return err
	}
	if !volatile || provider.NodeID != peer {
		return fmt.Errorf("node %q is not the volatile provider for snapshot %d", peer, snapshot)
	}
	return nil
}

func (s *sharedReferenceService) ImportSharedSnapshot(_ context.Context, peer string, snapshotID uint64) error {
	if err := s.authorizeProvider(peer, snapshotID); err != nil {
		return fmt.Errorf("authorizing provider: %w", err)
	}
	var objects []ttcsnapshot.Object
	var references map[string]ttcsnapshot.ObjectID
	origin := ttcsnapshot.SnapshotID(snapshotID)
	// The ledger copies what it keeps.
	if err := s.packs.ViewManifest(origin, func(manifest *ttcsnapshot.SnapshotManifest) error {
		objects = make([]ttcsnapshot.Object, len(manifest.Objects))
		for index, packed := range manifest.Objects {
			objects[index] = packed.Object
		}
		references = providerBaselineReferences(origin, manifest.References)
		return nil
	}); err != nil {
		return fmt.Errorf("reading shared pack manifest: %w", err)
	}
	return s.withLedger(func(ledger *ttcsnapshot.ReferenceLedger) error {
		if err := ledger.ImportOrigin(origin, objects, references); err != nil {
			return fmt.Errorf("importing origin into reference ledger: %w", err)
		}
		return nil
	})
}

// ApplySharedSnapshotReference records an idempotent publication bridge at
// the shared-GC coordinator. Only the current volatile provider may create a
// bridge. After authority moves to shared storage, any authenticated member
// may release the exact bridge: the immutable name/object binding prevents it
// from releasing another consumer's reference.
func (s *sharedReferenceService) ApplySharedSnapshotReference(_ context.Context, peer string, snapshotID uint64, operation, name, objectText string, retain bool) error {
	object, err := ttcsnapshot.ParseObjectID(objectText)
	if err != nil {
		return err
	}
	if uint64(object.Snapshot) != snapshotID {
		return fmt.Errorf("shared reference object %s does not belong to snapshot %d", object, snapshotID)
	}
	wantPrefix := fmt.Sprintf("root/publication-bridge/%016x/", snapshotID)
	// The volatile provider also retains the claims on the snapshot this way,
	// its own and those other nodes retained with it, before its handoff
	// commits (keepProviderReferences). A claim is released as any other is,
	// by its bindings.
	claim := retain && strings.HasPrefix(name, fmt.Sprintf("remote/%d/", snapshotID))
	if !strings.HasPrefix(name, wantPrefix) && !claim {
		return fmt.Errorf("invalid publication bridge name %q for snapshot %d", name, snapshotID)
	}
	if retain {
		if err := s.authorizeProvider(peer, snapshotID); err != nil {
			return err
		}
	} else {
		_, volatile, err := s.authority.SnapshotProvider(snapshotID)
		if err != nil {
			return err
		}
		if volatile {
			if err := s.authorizeProvider(peer, snapshotID); err != nil {
				return err
			}
		} else if err := s.reconcileAuthoritativeColdReferences(); err != nil {
			// Cold branch roots selected by the authority must reach the ledger before
			// their temporary publication bridge is released.
			return fmt.Errorf("reconciling replacement roots: %w", err)
		}
	}
	return s.mutateReference(operation, name, object, retain)
}

func (s *sharedReferenceService) ApplySharedSnapshotHandoff(_ context.Context, peer string, snapshotID, from uint64, wire []cluster.SharedReferenceMutation) error {
	if err := s.authorizeProvider(peer, snapshotID); err != nil {
		return err
	}
	mutations := make([]ttcsnapshot.SnapshotReferenceMutation, len(wire))
	for index, input := range wire {
		object, err := ttcsnapshot.ParseObjectID(input.Object)
		if err != nil {
			return err
		}
		mutations[index] = ttcsnapshot.SnapshotReferenceMutation{
			Sequence: input.Sequence, Operation: input.Operation,
			Name:   providerBaselineReferenceName(ttcsnapshot.SnapshotID(snapshotID), input.Name),
			Object: object, Retain: input.Retain,
		}
	}
	// An incoming edge whose parent origin dies, the coordinator releases on
	// its own (see the reconciliation of bridges), and the provider then as
	// its parent object goes: the second release finds nothing to release.
	parents := make(map[uint64]struct{})
	for _, mutation := range mutations {
		if parent, edge, err := incomingEdgeParent(mutation.Name); err == nil && edge && !mutation.Retain {
			parents[uint64(parent.Snapshot)] = struct{}{}
		}
	}
	dead := make(map[uint64]bool, len(parents))
	if len(parents) != 0 {
		ids := make([]uint64, 0, len(parents))
		for id := range parents {
			ids = append(ids, id)
		}
		state, err := s.authority.AuthorityStateOf(cluster.OriginsQuery(ids...))
		if err != nil {
			return err
		}
		for _, id := range ids {
			dead[id] = state.OriginDead(id)
		}
	}
	settled := func(name string) bool {
		parent, edge, err := incomingEdgeParent(name)
		return err == nil && edge && dead[uint64(parent.Snapshot)]
	}
	return s.withLedger(func(ledger *ttcsnapshot.ReferenceLedger) error {
		return ledger.ApplyHandoffSettling(ttcsnapshot.SnapshotID(snapshotID), from, mutations, settled)
	})
}

func (s *sharedReferenceService) FlushSharedSnapshot(ctx context.Context, peer string, snapshotID uint64) error {
	if err := s.authorizeProvider(peer, snapshotID); err != nil {
		return err
	}
	for {
		pendingOrigin := false
		if err := s.withLedger(func(ledger *ttcsnapshot.ReferenceLedger) error {
			for _, outbound := range ledger.PendingOutbound() {
				if uint64(outbound.Parent.Snapshot) == snapshotID {
					pendingOrigin = true
					break
				}
			}
			return nil
		}); err != nil {
			return err
		}
		if !pendingOrigin {
			return nil
		}
		delivered, err := s.drainOutbox(ctx, 4096)
		if err != nil {
			return err
		}
		if delivered == 0 {
			return fmt.Errorf("snapshot %d outgoing references made no progress", snapshotID)
		}
	}
}

// mutateRoots applies ordinary branch lifetime references after the authority routes an
// origin to shared storage. A partial response is safe: each stable slot has
// an independent idempotency identity and the caller retries the group.
func (s *sharedReferenceService) mutateRoots(snapshot ttcsnapshot.SnapshotID, operation string, bindings []cluster.SnapshotRootBinding, retain bool) error {
	roots, err := graphReferenceRoots(snapshot, operation, bindings)
	if err != nil {
		return err
	}
	return mutateSharedRoots(s.reconcileAuthoritativeColdReferences, s.withLedger, roots, retain)
}

// mutateSharedRoots retains or releases roots, a node's claims on a shared
// origin's objects, in the ledger withLedger lends. A release first installs
// the roots the authority selects, by reconcile, as the release of a
// publication bridge does. A node releases its claims once its repository no
// longer holds their objects, and a pass installs the authority's roots only
// from time to time: a publication of a tree unchanged since a canceled
// publication's origin was rolled forward to shared storage names that
// origin's objects and has no bridge of its own, and its node released its
// claim on them once it had published. The tree's root, its last reference
// gone, was reclaimed before any pass retained it for the publication, and
// every pass after failed, "owned object ... cannot be retained", as the stop
// of the coordinator's node then did.
func mutateSharedRoots(reconcile func() error, withLedger func(func(*ttcsnapshot.ReferenceLedger) error) error, roots map[string]ttcsnapshot.ObjectID, retain bool) error {
	names := make([]string, 0, len(roots))
	for name := range roots {
		names = append(names, name)
	}
	sort.Strings(names)
	action := "release"
	if retain {
		action = "retain"
	} else if err := reconcile(); err != nil {
		return fmt.Errorf("reconciling replacement roots: %w", err)
	}
	return withLedger(func(ledger *ttcsnapshot.ReferenceLedger) error {
		return applySharedRootMutation(ledger, names, roots, action, retain)
	})
}

// applySharedRootMutation preserves release idempotency across coordinator
// rebuilds. The reference ledger keeps operation receipts while one
// coordinator is active, but a newly elected coordinator reconstructs the
// current reference set rather than every historical receipt. A crash after a
// release commit and before the branch intent advances therefore legitimately
// retries against an absent exact name. Retains remain strict, and a release
// that finds the name bound to another immutable object is still rejected.
func applySharedRootMutation(ledger *ttcsnapshot.ReferenceLedger, names []string, roots map[string]ttcsnapshot.ObjectID, action string, retain bool) error {
	if ledger == nil {
		return errors.New("shared reference ledger is unavailable")
	}
	for _, name := range names {
		id := roots[name]
		if !retain {
			current, exists := ledger.References()[name]
			if !exists {
				continue
			}
			if current != id {
				return fmt.Errorf("reference %q selects %s, not %s", name, current, id)
			}
		}
		idempotency := fmt.Sprintf("shared-%s/%s", action, name)
		if err := ledger.ApplyReference(idempotency, name, id, retain); err != nil {
			// Concurrent batches are serialized inside the ledger, but the
			// observation above is intentionally lock-free from this layer. If an
			// identical release won that race, its absent exact name is success.
			if !retain {
				if _, exists := ledger.References()[name]; !exists {
					continue
				}
			}
			return err
		}
	}
	return nil
}

func (s *sharedReferenceService) mutateReference(operation, name string, object ttcsnapshot.ObjectID, retain bool) error {
	return s.withLedger(func(ledger *ttcsnapshot.ReferenceLedger) error {
		return applySharedReferenceMutation(ledger, operation, name, object, retain)
	})
}

// applySharedReferenceMutation applies a single reference mutation while
// preserving release idempotency across coordinator rebuilds. A rebuilt
// shared ledger contains the authoritative reference set, but intentionally
// does not retain every historical operation receipt. Consequently, replaying
// a completed release against an absent exact name is success. A conflicting
// live binding remains an error and retains are always strict.
func applySharedReferenceMutation(ledger *ttcsnapshot.ReferenceLedger, operation, name string, object ttcsnapshot.ObjectID, retain bool) error {
	if ledger == nil {
		return errors.New("shared reference ledger is unavailable")
	}
	if !retain {
		current, exists := ledger.References()[name]
		if !exists {
			return nil
		}
		if current != object {
			return fmt.Errorf("reference %q selects %s, not %s", name, current, object)
		}
	}
	return ledger.ApplyReference(operation, name, object, retain)
}

func isAuthoritativeColdReference(name string) bool {
	return strings.HasPrefix(name, "root/cold-memory/") || strings.HasPrefix(name, "root/cold/")
}

func isProviderBaselineReference(name string) bool {
	if isAuthoritativeColdReference(name) || strings.HasPrefix(name, "root/bridge/edge/") || strings.HasPrefix(name, "root/publication-bridge/") {
		return false
	}
	return strings.HasPrefix(name, "root/") || strings.HasPrefix(name, "pin/")
}

func providerBaselineCanBeReleased(state *cluster.AuthorityState, name string, object ttcsnapshot.ObjectID) bool {
	if state == nil || !isProviderBaselineReference(name) {
		return false
	}
	_, volatile := state.VolatileOrigins[uint64(object.Snapshot)]
	return !volatile && !state.OriginDead(uint64(object.Snapshot))
}

// coldBranchReferenceIdentity makes a durable branch root activation unique.
// A branch may stop, restart, and stop again without changing an immutable
// filesystem root or memory snapshot. PublicationID distinguishes those
// lifetimes while remaining identical on both sides of the Ready->Committed
// authority transition, so replacement is count-neutral and an old retain receipt
// can never suppress a later activation.
func coldBranchReferenceIdentity(family, branch, publicationID string) string {
	return "branch\x00" + family + "\x00" + branch + "\x00" + publicationID
}

func coldMemoryReferenceName(origin ttcsnapshot.SnapshotID, identity, source string, object ttcsnapshot.ObjectID) string {
	digest := sha256.Sum256([]byte(identity + "\x00" + source + "\x00" + object.String()))
	return fmt.Sprintf("root/cold-memory/%016x/%x", uint64(origin), digest)
}

// coldFilesystemRootReferences returns, by name, the shared ledger's
// references to filesystem, a filesystem of the cold manifest of the
// publication identity names: to its tree's root, and to its diff base if
// that is another object. Neither is named while its origin is still its
// provider's, nor once the origin is gone.
//
// The base is no object of the tree. A fork's is its source's root at the
// fork, which no tree reaches once the source has changed: when the node
// that ran the fork let go of the origin holding it, nothing kept the base,
// and another node, which materializes a branch's base with its tree, could
// no longer read the fork.
//
// Each is named by the publication, the filesystem, and the object: replacing
// a branch's cold generation must retain the new graph before releasing the
// old one, which a stable branch-only name would make an unsafe in-place
// replacement in the ledger. A manifest whose base is its root, as every one
// published before its base was the branch's, names it once.
func coldFilesystemRootReferences(state *cluster.AuthorityState, identity string, filesystem coldFilesystemSnapshot) (map[string]ttcsnapshot.ObjectID, error) {
	encoded := []string{filesystem.Root.Root}
	if filesystem.Root.BaseRoot != "" {
		encoded = append(encoded, filesystem.Root.BaseRoot)
	}
	references := make(map[string]ttcsnapshot.ObjectID, len(encoded))
	for _, text := range encoded {
		root, err := ttcsnapshot.ParseObjectID(text)
		if err != nil {
			return nil, err
		}
		if _, volatile := state.VolatileOrigins[uint64(root.Snapshot)]; volatile {
			continue
		}
		if state.OriginDead(uint64(root.Snapshot)) {
			continue
		}
		nameHash := sha256.Sum256([]byte(identity + "\x00" + filesystem.Root.Source + "\x00" + root.String()))
		references[fmt.Sprintf("root/cold/%x", nameHash)] = root
	}
	return references, nil
}

// authoritativeColdReferences derives the small mutable root set selected by
// the authority. The immutable object graph and its per-edge counts remain outside
// consensus; only these branch-level roots change when a durable branch is
// published, replaced, or removed. It describes each filesystem root by name,
// for the warning that names one that keeps nothing (see coldRootOwner).
func (s *sharedReferenceService) authoritativeColdReferences(state *cluster.AuthorityState) (map[string]ttcsnapshot.ObjectID, map[string]string, error) {
	if s == nil || state == nil || s.packs == nil {
		return nil, nil, errors.New("shared authority roots are unavailable")
	}
	desired := make(map[string]ttcsnapshot.ObjectID)
	owners := make(map[string]string)
	memory := make(map[ttcsnapshot.SnapshotID]map[string]struct{})
	addMemory := func(snapshot uint64, identity string) {
		if snapshot == 0 {
			return
		}
		if _, volatile := state.VolatileOrigins[snapshot]; !volatile && !state.OriginDead(snapshot) {
			origin := ttcsnapshot.SnapshotID(snapshot)
			if memory[origin] == nil {
				memory[origin] = make(map[string]struct{})
			}
			memory[origin][identity] = struct{}{}
		}
	}
	addFilesystem := func(family, branch, publication, relative string) error {
		if relative == "" {
			return nil
		}
		identity := coldBranchReferenceIdentity(family, branch, publication)
		path := filepath.Join(s.sharedRoot, relative)
		if err := validateColdManifestPath(s.sharedRoot, path); err != nil {
			return err
		}
		manifest, err := readColdBranchManifest(path)
		if err != nil {
			return err
		}
		for _, filesystem := range manifest.Filesystems {
			references, err := coldFilesystemRootReferences(state, identity, filesystem)
			if err != nil {
				return err
			}
			for name, root := range references {
				if previous, ok := desired[name]; ok && previous != root {
					return fmt.Errorf("authority root %q selects both %s and %s", name, previous, root)
				}
				desired[name] = root
				owners[name] = coldRootOwner(family, branch, filesystem, root)
			}
		}
		return nil
	}
	for _, branch := range state.Branches {
		if branch.Corrupted {
			continue
		}
		identity := coldBranchReferenceIdentity(branch.FamilyID, branch.BranchID, branch.PublicationID)
		addMemory(branch.Roots.MemorySnapshot, identity)
		if err := addFilesystem(branch.FamilyID, branch.BranchID, branch.PublicationID, branch.Roots.FilesystemRoot); err != nil {
			return nil, nil, err
		}
	}
	// Candidate roots bridge the committed provider-to-shared switch and the
	// final branch-root CAS. A candidate and its final branch root have the same
	// immutable-object-qualified reference name, making that transition
	// count-neutral while still permitting generation replacement.
	for _, publication := range state.Publications {
		if publication.State != cluster.PublicationReady {
			continue
		}
		identity := coldBranchReferenceIdentity(publication.FamilyID, publication.BranchID, publication.PublicationID)
		addMemory(publication.CandidateRoots.MemorySnapshot, identity)
		if err := addFilesystem(publication.FamilyID, publication.BranchID, publication.PublicationID, publication.CandidateRoots.FilesystemRoot); err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return nil, nil, err
			}
		}
	}
	for snapshot, identities := range memory {
		manifest, err := s.packs.Manifest(snapshot)
		if err != nil {
			return nil, nil, fmt.Errorf("reading authoritative memory origin %d: %w", snapshot, err)
		}
		for identity := range identities {
			for name, object := range manifest.References {
				if !strings.HasPrefix(name, "root/") {
					continue
				}
				desired[coldMemoryReferenceName(snapshot, identity, name, object)] = object
			}
		}
	}
	return desired, owners, nil
}

// reconcileAuthoritativeColdReferences keeps coordinator-local reference
// counts synchronized with the authority's current root set without rebuilding or
// walking immutable objects. Retains precede releases so replacing one branch
// root can never expose a transient zero-count graph.
func (s *sharedReferenceService) reconcileAuthoritativeColdReferences() error {
	// A pass reads the ledger's references and changes them: two at once
	// would release one twice.
	s.coldMu.Lock()
	defer s.coldMu.Unlock()
	state, err := s.authority.AuthorityStateOf(withSnapshotOrigins(cluster.AuthorityQuery{Branches: cluster.All[string](), Publications: cluster.All[string]()}))
	if err != nil {
		return err
	}
	return s.reconcileColdReferencesOf(state, s.withLedger)
}

// reconcileColdReferencesOf is a pass of reconcileAuthoritativeColdReferences,
// which holds coldMu, over state, the authority's, in the ledger withLedger
// lends.
func (s *sharedReferenceService) reconcileColdReferencesOf(state *cluster.AuthorityState, withLedger func(func(*ttcsnapshot.ReferenceLedger) error) error) error {
	desired, owners, err := s.authoritativeColdReferences(state)
	if err != nil {
		return err
	}
	var current map[string]ttcsnapshot.ObjectID
	if err := withLedger(func(ledger *ttcsnapshot.ReferenceLedger) error {
		current = ledger.References()
		return nil
	}); err != nil {
		return err
	}
	retain := make([]string, 0)
	release := make([]string, 0)
	for name, object := range desired {
		if previous, ok := current[name]; ok {
			if previous != object {
				return fmt.Errorf("authoritative reference %q changed from %s to %s", name, previous, object)
			}
			continue
		}
		retain = append(retain, name)
	}
	for name, object := range current {
		if _, structural, err := incomingEdgeParent(name); err != nil {
			return err
		} else if structural {
			live, err := manifestReferenceIsLive(state, name)
			if err != nil {
				return err
			}
			if !live {
				// An incoming-edge bridge stands in for a parent that was not
				// present when this child origin was imported. If that parent is
				// later abandoned or permanently retired, no future import can
				// replace the bridge with a structural edge. Release it in the
				// live coordinator as well as filtering it during rebuild; waiting
				// for coordinator turnover otherwise pins the child pack forever.
				release = append(release, name)
			}
			continue
		}
		if isAuthoritativeColdReference(name) {
			if _, ok := desired[name]; !ok {
				release = append(release, name)
			}
			continue
		}
		// PublishHandoff imports the provider's exact root/pin baseline so its
		// counts remain correct until the authority moves the origin to shared storage.
		// Once that move commits, branch durability is represented by desired
		// cold roots above and live remote consumers by their durable remote/
		// claims. Keeping the provider baseline would pin an otherwise-dead
		// origin until coordinator turnover. Retains are applied before these
		// releases below, so the replacement is atomic with respect to GC.
		if providerBaselineCanBeReleased(state, name, object) {
			release = append(release, name)
		}
	}
	sort.Strings(retain)
	sort.Strings(release)
	if err := s.importMissedSharedOrigins(state, desired, retain, withLedger); err != nil {
		return err
	}
	// A root that names an object its origin no longer holds keeps nothing
	// (see heldReferences). Its retain failed this pass and every one after,
	// with them the coordinator's collections, and its node's stop.
	if err := withLedger(func(ledger *ttcsnapshot.ReferenceLedger) error {
		held := retain[:0]
		for _, name := range retain {
			if ledger.Collected(desired[name]) {
				s.nameStale(name, staleColdRoot(name, owners[name], desired[name]))
				continue
			}
			held = append(held, name)
		}
		retain = held
		return nil
	}); err != nil {
		return err
	}
	s.coldPass++
	mutations := coldReferenceMutations(desired, current, retain, release, s.coldPass)
	return withLedger(func(ledger *ttcsnapshot.ReferenceLedger) error {
		return applySharedReferenceBatches(ledger, mutations)
	})
}

// importMissedSharedOrigins imports, as a rebuild does, each shared origin
// that retain's names select and the ledger does not hold. A provider imports
// its origin while the origin is still volatile, which a rebuild leaves to the
// provider: a coordinator that rebuilt its ledger after the import reached the
// one before, and before the publication made the origin shared, held it in
// neither, and every collection after failed retaining the publication's
// roots, "owned object ... cannot be retained", a node's stop with them. The
// origin's live manifest references and the names retain selects in it are
// its baseline, so that no object reachable from them is imported unreferenced.
func (s *sharedReferenceService) importMissedSharedOrigins(state *cluster.AuthorityState, desired map[string]ttcsnapshot.ObjectID, retain []string, withLedger func(func(*ttcsnapshot.ReferenceLedger) error) error) error {
	var owned []ttcsnapshot.SnapshotID
	if err := withLedger(func(ledger *ttcsnapshot.ReferenceLedger) error {
		owned = ledger.Origins()
		return nil
	}); err != nil {
		return err
	}
	missed := missedSharedOrigins(state, owned, desired, retain)
	origins := make([]ttcsnapshot.SnapshotID, 0, len(missed))
	for origin := range missed {
		origins = append(origins, origin)
	}
	slices.Sort(origins)
	for _, origin := range origins {
		manifest, err := s.packs.Manifest(origin)
		if err != nil {
			return fmt.Errorf("reading shared origin %d the ledger missed: %w", origin, err)
		}
		objects := make([]ttcsnapshot.Object, len(manifest.Objects))
		for index, packed := range manifest.Objects {
			objects[index] = packed.Object
		}
		// A name that selects an object the origin no longer holds keeps
		// nothing; the pass leaves it out once the origin is in.
		selecting, _ := heldReferences(objects, missed[origin])
		references, err := missedOriginBaseline(state, origin, manifest.References, selecting)
		if err != nil {
			return err
		}
		if err := withLedger(func(ledger *ttcsnapshot.ReferenceLedger) error {
			return ledger.ImportOrigin(origin, objects, references)
		}); err != nil {
			return fmt.Errorf("importing shared origin %d the ledger missed: %w", origin, err)
		}
	}
	return nil
}

// missedSharedOrigins returns, by origin, retain's names that select an
// origin the authority holds shared and owned does not have.
func missedSharedOrigins(state *cluster.AuthorityState, owned []ttcsnapshot.SnapshotID, desired map[string]ttcsnapshot.ObjectID, retain []string) map[ttcsnapshot.SnapshotID]map[string]ttcsnapshot.ObjectID {
	missed := make(map[ttcsnapshot.SnapshotID]map[string]ttcsnapshot.ObjectID)
	for _, name := range retain {
		object := desired[name]
		origin := object.Snapshot
		if slices.Contains(owned, origin) || !state.SharedOrigins[uint64(origin)] || state.OriginDead(uint64(origin)) {
			continue
		}
		if _, volatile := state.VolatileOrigins[uint64(origin)]; volatile {
			continue
		}
		if _, retired := state.RetiredOrigins[uint64(origin)]; retired {
			continue
		}
		if missed[origin] == nil {
			missed[origin] = make(map[string]ttcsnapshot.ObjectID)
		}
		missed[origin][name] = object
	}
	return missed
}

// missedOriginBaseline returns what an origin the ledger missed is imported
// with, as a rebuild imports it: its manifest's live references, a
// provider's under its baseline names, and the names that select it.
func missedOriginBaseline(state *cluster.AuthorityState, origin ttcsnapshot.SnapshotID, manifestReferences, selecting map[string]ttcsnapshot.ObjectID) (map[string]ttcsnapshot.ObjectID, error) {
	references := make(map[string]ttcsnapshot.ObjectID, len(manifestReferences)+len(selecting))
	for name, object := range manifestReferences {
		live, err := manifestReferenceIsLive(state, name)
		if err != nil {
			return nil, fmt.Errorf("validating snapshot %d manifest reference: %w", origin, err)
		}
		if !live {
			continue
		}
		if strings.HasPrefix(name, "root/bridge/edge/") {
			references[name] = object
		} else {
			references[providerBaselineReferenceName(origin, name)] = object
		}
	}
	for name, object := range selecting {
		references[name] = object
	}
	return references, nil
}

// coldReferenceMutations retains each of retain's names at desired's object
// and releases each of release's at current's, as reconciliation pass pass.
// A name comes back after it was released: a branch's names are its
// publication's and its roots', and a branch running from the same roots
// twice, between two publications or after a rehydration canceled one,
// names them alike. An operation named for the name and object alone was
// then the ledger's already, and ignored, and the roots' origin, with no
// reference left, was retired from under the branch. Each pass's
// operations are its own.
func coldReferenceMutations(desired, current map[string]ttcsnapshot.ObjectID, retain, release []string, pass uint64) []ttcsnapshot.SnapshotReferenceMutation {
	mutations := make([]ttcsnapshot.SnapshotReferenceMutation, 0, len(retain)+len(release))
	for _, name := range retain {
		object := desired[name]
		digest := sha256.Sum256([]byte("retain\x00" + name + "\x00" + object.String()))
		mutations = append(mutations, ttcsnapshot.SnapshotReferenceMutation{
			Operation: fmt.Sprintf("authority-root-retain/%x/%d", digest, pass),
			Name:      name, Object: object, Retain: true,
		})
	}
	for _, name := range release {
		object := current[name]
		digest := sha256.Sum256([]byte("release\x00" + name + "\x00" + object.String()))
		mutations = append(mutations, ttcsnapshot.SnapshotReferenceMutation{
			Operation: fmt.Sprintf("authority-root-release/%x/%d", digest, pass),
			Name:      name, Object: object,
		})
	}
	return mutations
}

// reconcileInactiveGraphReferences removes active-consumer roots whose owning
// daemon incarnation has disappeared. Ordinary branch removal releases these
// roots directly. A hard node loss cannot do so, and keeping the same shared-GC
// coordinator used to leave the dead node's remote/... claims pinned until an
// unrelated coordinator election rebuilt the ledger.
//
// Only releases are synthesized here. A newly written intent appears in its
// node inventory before its retain RPC, so installing missing retains from one
// sampled inventory could race a concurrent release and resurrect a dead root.
// The normal retain path remains responsible for additions. Conversely, an
// absent remote/... name cannot be reused by another lifetime: operation names
// are branch/transaction-unique, making release-only reconciliation monotonic.
func (s *sharedReferenceService) reconcileInactiveGraphReferences(lease cluster.SharedGCLease) error {
	return reconcileInactiveClaims(s.withLedger, func() (*cluster.AuthorityState, map[string]ttcsnapshot.ObjectID, error) {
		state, err := s.authority.AuthorityStateOf(withSnapshotOrigins(cluster.AuthorityQuery{Nodes: cluster.All[string]()}))
		if err != nil {
			return nil, nil, err
		}
		desiredByOrigin, err := s.activeSharedClaimReferences(state, lease.ExpiresAt)
		if err != nil {
			return nil, nil, err
		}
		desired := make(map[string]ttcsnapshot.ObjectID)
		for _, roots := range desiredByOrigin {
			for name, object := range roots {
				desired[name] = object
			}
		}
		return state, desired, nil
	})
}

// reconcileInactiveClaims releases the ledger's remote/... references that
// claims, the authority and the inventories of the nodes' claims it returns,
// no longer name. The ledger is read first: a claim's intent is written before
// its retain reaches the ledger and goes only once its release has, so each
// reference the ledger held then is in an inventory read after, or released
// since. Read after the inventories, the ledger held what was retained in
// between, which no inventory named: a remote fork handed off to an origin
// just published lost its claim so, and the next pass retired the origin
// under the fork's lazy reads, "snapshots/...: no such file or directory".
func reconcileInactiveClaims(withLedger func(func(*ttcsnapshot.ReferenceLedger) error) error, claims func() (*cluster.AuthorityState, map[string]ttcsnapshot.ObjectID, error)) error {
	var current map[string]ttcsnapshot.ObjectID
	if err := withLedger(func(ledger *ttcsnapshot.ReferenceLedger) error {
		current = ledger.References()
		return nil
	}); err != nil {
		return err
	}
	state, desired, err := claims()
	if err != nil {
		return err
	}
	mutations, err := inactiveGraphReferenceMutations(state, current, desired)
	if err != nil || len(mutations) == 0 {
		return err
	}
	return withLedger(func(ledger *ttcsnapshot.ReferenceLedger) error {
		// A claim released by its owner since the ledger was read is gone
		// already; its release again would fail the batch.
		held := ledger.References()
		live := mutations[:0]
		for _, mutation := range mutations {
			if object, ok := held[mutation.Name]; ok && object == mutation.Object {
				live = append(live, mutation)
			}
		}
		return applySharedReferenceBatches(ledger, live)
	})
}

func inactiveGraphReferenceMutations(state *cluster.AuthorityState, current, desired map[string]ttcsnapshot.ObjectID) ([]ttcsnapshot.SnapshotReferenceMutation, error) {
	if state == nil {
		return nil, errors.New("shared authority state is unavailable")
	}
	names := make([]string, 0)
	for name, object := range current {
		if !strings.HasPrefix(name, "remote/") {
			continue
		}
		if wanted, ok := desired[name]; ok {
			if wanted != object {
				return nil, fmt.Errorf("active reference %q changed from %s to %s", name, object, wanted)
			}
			continue
		}
		// Provider authority only moves node -> shared. Restricting cleanup to
		// origins already shared in the inventory's linearizable authority view keeps
		// it disjoint from an in-progress provider handoff.
		if _, volatile := state.VolatileOrigins[uint64(object.Snapshot)]; volatile {
			continue
		}
		if state.OriginDead(uint64(object.Snapshot)) {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)
	mutations := make([]ttcsnapshot.SnapshotReferenceMutation, 0, len(names))
	for _, name := range names {
		object := current[name]
		digest := sha256.Sum256([]byte("inactive-release\x00" + name + "\x00" + object.String()))
		mutations = append(mutations, ttcsnapshot.SnapshotReferenceMutation{
			Operation: fmt.Sprintf("inactive-claim-release/%x", digest),
			Name:      name, Object: object,
		})
	}
	return mutations, nil
}

// applySharedReferenceBatches bounds both WAL record size and the number of
// full ledger-state clones/fsyncs. Reconciliation can release one structural
// edge per guest page; committing each edge independently made snapshot
// retirement quadratic and turned a modest container into minutes of busy
// shutdown work. 1024 records remain comfortably below the ledger's 8 MiB
// record limit even with maximum-length names.
func applySharedReferenceBatches(ledger *ttcsnapshot.ReferenceLedger, mutations []ttcsnapshot.SnapshotReferenceMutation) error {
	const maxBatch = 1024
	for len(mutations) != 0 {
		count := min(len(mutations), maxBatch)
		if err := ledger.ApplyReferences(mutations[:count]); err != nil {
			return err
		}
		mutations = mutations[count:]
	}
	return nil
}

// reconcilePublicationBridgeIntents rolls forward bridge cleanup after a
// publisher crash or lost response. Nonterminal operations keep their bridge;
// committed publications, terminal handoffs, and generic origin transfers
// already have replacement roots in the authority or node inventories.
func (s *sharedReferenceService) reconcilePublicationBridgeIntents() error {
	state, err := s.authority.AuthorityStateOf(withSnapshotOrigins(cluster.AuthorityQuery{Publications: cluster.All[string](), Transactions: cluster.All[string]()}))
	if err != nil {
		return err
	}
	intents, err := loadSharedPublicationBridgeIntents(s.sharedRoot)
	if err != nil {
		return err
	}
	// Install authority-selected cold roots before removing any publication bridge.
	if err := s.reconcileAuthoritativeColdReferences(); err != nil {
		return err
	}
	for _, intent := range intents {
		if _, retired := state.RetiredOrigins[intent.Snapshot]; !retired && state.OriginDead(intent.Snapshot) {
			// Abandoned; or retired, and deleted.
			origin := ttcsnapshot.SnapshotID(intent.Snapshot)
			busy, discardErr := s.packs.DiscardHandoff(origin)
			if discardErr != nil {
				return fmt.Errorf("discarding abandoned publication bridge %d: %w", origin, discardErr)
			}
			if busy {
				return fmt.Errorf("discarding abandoned publication bridge %d: pack is busy", origin)
			}
			if err := removeSharedPublicationBridgeIntent(s.sharedRoot, origin); err != nil {
				return err
			}
			continue
		}
		if _, volatile := state.VolatileOrigins[intent.Snapshot]; volatile || publicationBridgeIntentNeeded(state, intent) {
			continue
		}
		origin := ttcsnapshot.SnapshotID(intent.Snapshot)
		manifest, err := s.packs.Manifest(origin)
		if errors.Is(err, os.ErrNotExist) {
			if err := removeSharedPublicationBridgeIntent(s.sharedRoot, origin); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		for _, bridge := range publicationBridgeReferences(origin, manifest.References) {
			if err := s.mutateReference(bridge.ReleaseOperation, bridge.Name, bridge.Object, false); err != nil {
				return err
			}
		}
		if err := removeSharedPublicationBridgeIntent(s.sharedRoot, origin); err != nil {
			return err
		}
	}
	return nil
}

// collectAndRetire performs the shared origin retirement protocol in its only
// safe order: collect exact zero-count objects, deliver every resulting
// cross-origin release, prove that no physical reader remains, fence the empty
// origin permanently in the authority, remove its physical packs, and finally forget
// its ledger state. Each boundary is durable and idempotent, so a successor
// lease holder rolls an interrupted attempt forward rather than guessing from
// directory contents.
func (s *sharedReferenceService) collectAndRetire(ctx context.Context, lease cluster.SharedGCLease, limit int) (int, error) {
	if limit <= 0 {
		return 0, nil
	}
	// The periodic maintenance loop and an explicit node shutdown may both run
	// under this daemon's current lease. Reference-ledger calls are individually
	// serialized, but collection also has a physical phase between calls: one
	// pass may retire an origin while another has already selected that origin
	// for compaction. Serialize the complete logical/physical transaction so a
	// selected origin cannot disappear underneath a sibling pass.
	s.collectionMu.Lock()
	defer s.collectionMu.Unlock()
	if err := s.reconcilePublicationBridgeIntents(); err != nil {
		return 0, err
	}
	if err := s.reconcileAuthoritativeColdReferences(); err != nil {
		return 0, err
	}
	if err := s.reconcileInactiveGraphReferences(lease); err != nil {
		return 0, err
	}
	// A freshly rebuilt ledger represents cross-origin parent edges as durable
	// outbound retains. Deliver the complete finite retain frontier before
	// examining zero-count objects. Collecting first can mark a child reclaiming
	// and then reject its legitimate parent edge as an attempted resurrection.
	// Mutations are serialized by collectionMu, so reaching an empty outbox is a
	// stable barrier for this pass.
	for {
		delivered, err := s.drainOutbox(ctx, limit*4)
		if err != nil {
			return 0, err
		}
		if delivered == 0 {
			break
		}
	}
	collected := 0
	if err := s.withLedger(func(ledger *ttcsnapshot.ReferenceLedger) error {
		var err error
		collected, err = ledger.Collect(limit)
		return err
	}); err != nil {
		return 0, err
	}
	// Collection creates cross-origin releases. These may be bounded here: a
	// subsequent pass cannot reclaim their children until its leading outbox
	// barrier has delivered the remainder.
	if _, err := s.drainOutbox(ctx, limit*4); err != nil {
		return collected, err
	}
	state, err := s.authority.AuthorityStateOf(snapshotOriginsQuery())
	if err != nil {
		return collected, err
	}
	// Rewrite at most one partially-live origin per maintenance pass. Logical
	// collection is already durable in the ledger; compaction only changes its
	// reader-fenced physical representation and therefore may be retried after
	// interruption without affecting authority.
	var changes map[ttcsnapshot.SnapshotID]uint64
	if err := s.withLedger(func(ledger *ttcsnapshot.ReferenceLedger) error {
		changes = ledger.OriginChanges()
		return nil
	}); err != nil {
		return collected, err
	}
	s.mu.Lock()
	examined := s.compactionExamined
	if examined == nil {
		examined = make(map[ttcsnapshot.SnapshotID]uint64, len(changes))
		for origin := range changes {
			examined[origin] = unexaminedOrigin
		}
		s.compactionExamined = examined
	}
	s.mu.Unlock()
	// Passes are serialized by collectionMu; activation replaces the map
	// rather than changing it.
	var origins []ttcsnapshot.SnapshotID
	for origin, count := range changes {
		if last, ok := examined[origin]; ok && last == count || !ok && count == 0 {
			// Unchanged since it was examined; or added since activation, all
			// live, which makes it exactly its pack.
			continue
		}
		origins = append(origins, origin)
	}
	for origin := range examined {
		if _, ok := changes[origin]; !ok {
			delete(examined, origin)
		}
	}
	slices.Sort(origins)
	for _, origin := range origins {
		if err := ctx.Err(); err != nil {
			return collected, err
		}
		// Only a shared origin's pack is compacted.
		if !state.SharedOrigins[uint64(origin)] {
			continue
		}
		var live map[ttcsnapshot.ObjectID]struct{}
		var count uint64
		var ready bool
		if err := s.withLedger(func(ledger *ttcsnapshot.ReferenceLedger) error {
			var ok bool
			live, count, ok, ready = ledger.OriginLiveObjects(origin)
			if !ok {
				return os.ErrNotExist
			}
			return nil
		}); err != nil {
			return collected, err
		}
		if !ready {
			continue
		}
		if len(live) == 0 {
			examined[origin] = count
			continue
		}
		if _, busy, err := s.packs.Reconcile(origin); err != nil {
			return collected, err
		} else if busy {
			continue
		}
		manifest, err := s.packs.Manifest(origin)
		if err != nil {
			return collected, err
		}
		if !sharedPackNeedsCompaction(manifest, live) {
			examined[origin] = count
			continue
		}
		var objects []ttcsnapshot.Object
		var references map[string]ttcsnapshot.ObjectID
		if err := s.withLedger(func(ledger *ttcsnapshot.ReferenceLedger) error {
			var ok bool
			objects, references, ok, ready = ledger.OriginCompactionManifest(origin)
			if !ok {
				return os.ErrNotExist
			}
			return nil
		}); err != nil {
			return collected, err
		}
		if !ready {
			continue
		}
		if _, busy, err := s.packs.Compact(origin, objects, references); err != nil {
			return collected, err
		} else if busy {
			continue
		}
		// The objects compacted were at least as current as count.
		examined[origin] = count
		// Only one physical rewrite runs per pass. Revisit the remaining origins
		// after the next lease tick.
		break
	}
	var candidates []ttcsnapshot.SnapshotID
	if err := s.withLedger(func(ledger *ttcsnapshot.ReferenceLedger) error {
		candidates = ledger.EmptyOrigins()
		return nil
	}); err != nil {
		return collected, err
	}
	for _, snapshot := range candidates {
		if err := ctx.Err(); err != nil {
			return collected, err
		}
		if uint64(snapshot) >= state.NextSnapshotID {
			// The origin was imported concurrently after the bulk authority
			// read. Refresh before classifying it; an absent entry only means
			// shared authority for IDs that had already been allocated.
			state, err = s.authority.AuthorityStateOf(snapshotOriginsQuery())
			if err != nil {
				return collected, err
			}
			if uint64(snapshot) >= state.NextSnapshotID {
				continue
			}
		}
		if _, retired := state.RetiredOrigins[uint64(snapshot)]; retired {
			// Resume a crash after the irreversible authority fence. In particular,
			// the ledger and physical pack may independently have completed
			// their idempotent cleanup steps.
			if err := s.completeRetirement(snapshot); err != nil {
				return collected, err
			}
			continue
		}
		if state.OriginDead(uint64(snapshot)) {
			// A provider-to-shared handoff imports the immutable graph before
			// changing its routing authority. Cancellation may permanently
			// abandon the still-volatile origin in that interval. The publisher
			// removes the speculative pack, but an already-active coordinator
			// must also forget its now-empty imported ledger origin. A rebuilt
			// coordinator naturally omits abandoned origins.
			if err := s.completeAbandonment(snapshot); err != nil {
				return collected, err
			}
			continue
		}
		_, volatile, err := s.authority.SnapshotProvider(uint64(snapshot))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return collected, err
		}
		if volatile {
			// Import precedes the provider-to-shared authority switch. An empty
			// handoff baseline cannot be retired until that switch commits.
			continue
		}
		if _, wasVolatile := state.VolatileOrigins[uint64(snapshot)]; wasVolatile {
			// SnapshotProvider observed a provider transition after the bulk
			// state read above. Resolve that one transition again: it committed
			// either publication (ordinary shared retirement below) or permanent
			// abandonment. Once shared, an origin cannot become abandoned.
			latest, err := s.authority.AuthorityStateOf(snapshotOriginsQuery())
			if err != nil {
				return collected, err
			}
			if _, retired := latest.RetiredOrigins[uint64(snapshot)]; retired {
				if err := s.completeRetirement(snapshot); err != nil {
					return collected, err
				}
				continue
			}
			if latest.OriginDead(uint64(snapshot)) {
				if err := s.completeAbandonment(snapshot); err != nil {
					return collected, err
				}
				continue
			}
			if _, stillVolatile := latest.VolatileOrigins[uint64(snapshot)]; stillVolatile {
				// A stale read must never authorize shared-pack mutation.
				continue
			}
		}
		ready, err := s.packs.RetirementReady(snapshot)
		if err != nil {
			return collected, err
		}
		if !ready {
			// A range reader is still using this origin. Do not make the
			// irreversible authority transition until the physical data plane agrees
			// with the ledger's zero-reference result.
			continue
		}
		if _, err := s.authority.RetireSharedSnapshot(lease, uint64(snapshot)); err != nil {
			return collected, err
		}
		if err := s.completeRetirement(snapshot); err != nil {
			return collected, err
		}
	}
	return collected, nil
}

// drainBeforeShutdown finishes every immediately reachable shared-graph
// collection batch when this daemon is the elected coordinator. Node stop is
// the last guaranteed maintenance opportunity: relying on the periodic pass
// leaves dead snapshot packs behind when a family removal is followed
// immediately by cluster shutdown.
//
// The coordinator's lease may move on while the node drains, as one renewed
// on a slow shared root expires: a node with a successor leaves the rest to
// it, and the cluster's last node takes the lease again. A node's stop failed
// instead, "collecting terminal shared snapshot graph: shared reference lease
// is stale", its branches dehydrated and its work done.
func (s *sharedReferenceService) drainBeforeShutdown(ctx context.Context, requireOwnership bool) error {
	for {
		err := s.drainBeforeShutdownOnce(ctx, requireOwnership)
		if err == nil || ctx.Err() != nil || !isSharedReferenceCoordinatorTransition(err) {
			return err
		}
		if !requireOwnership {
			return nil
		}
		timer := time.NewTimer(100 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func (s *sharedReferenceService) drainBeforeShutdownOnce(ctx context.Context, requireOwnership bool) error {
	if s == nil || s.authority == nil {
		return nil
	}
	const duration = 15 * time.Second
	var lease cluster.SharedGCLease
	for {
		var err error
		lease, err = s.authority.SharedGCLease()
		if err != nil {
			return err
		}
		now := time.Now()
		if lease.Generation == 0 || !now.Before(lease.ExpiresAt) {
			lease, err = s.authority.AcquireSharedGCLease(s.nodeID, s.incarnation, duration)
			if err == nil {
				break
			}
			if !requireOwnership {
				return nil
			}
		} else if lease.NodeID == s.nodeID && lease.Incarnation == s.incarnation {
			break
		} else if !requireOwnership {
			// A different live coordinator owns shared mutation. Its ordinary
			// maintenance remains responsible; this node must not contend with it.
			return nil
		}
		// A final cluster node has no successor that can rebuild the disposable
		// ledger. Wait out a concurrently retiring coordinator's bounded lease,
		// then acquire a fresh generation and leave shared packs residue-free.
		timer := time.NewTimer(100 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
	if err := s.activate(lease); err != nil {
		return err
	}
	stopKeeper := keepSharedGCLeaseAlive(s.authority, lease, duration)
	defer func() { _, _ = stopKeeper() }()
	// One zero pass can follow a pass that only retired/compacted an origin.
	// Require two stable passes so releases emitted by that boundary are also
	// observed, while referenced live origins naturally make immediate exit.
	zeroPasses := 0
	for zeroPasses < 2 {
		if err := ctx.Err(); err != nil {
			return err
		}
		collected, err := s.collectAndRetire(ctx, lease, 64<<10)
		if err != nil {
			return err
		}
		if collected == 0 {
			zeroPasses++
		} else {
			zeroPasses = 0
		}
	}
	return nil
}

func sharedPackNeedsCompaction(manifest *ttcsnapshot.SnapshotManifest, live map[ttcsnapshot.ObjectID]struct{}) bool {
	if manifest == nil || len(live) == 0 {
		return false
	}
	if len(manifest.Packs) > 32 {
		return true
	}
	// Account for both aligned bulk extents and the manifest records that hold
	// metadata-only objects. This keeps metadata-heavy filesystem origins from
	// growing forever even though their B-tree nodes occupy no pack extents.
	var total, retained uint64
	for _, packed := range manifest.Objects {
		weight := uint64(64 + len(packed.Object.Data) + 32*len(packed.Object.Children) + 32*len(packed.Extents))
		for _, extent := range packed.Extents {
			weight += uint64((extent.Length + 4095) &^ 4095)
		}
		total += weight
		if _, ok := live[packed.Object.ID]; ok {
			retained += weight
		}
	}
	return total != 0 && retained <= total/2
}

func (s *sharedReferenceService) completeRetirement(snapshot ttcsnapshot.SnapshotID) error {
	// The authority has already made the origin unreachable to new readers. Forget the
	// logical origin durably before deleting its bytes. If the daemon crashes
	// between these steps, RetiredOrigins is the recovery work list, until the
	// retirement is forgotten once complete; deleting bytes first instead
	// leaves a live ledger origin with no pack.
	if err := s.withLedger(func(ledger *ttcsnapshot.ReferenceLedger) error {
		return ledger.RetireOrigin(snapshot)
	}); err != nil {
		return err
	}
	busy, err := s.packs.CompleteRetirement(snapshot)
	if err != nil {
		return err
	}
	if busy {
		return fmt.Errorf("shared snapshot %d still has an active reader lease", snapshot)
	}
	return nil
}

// completeAbandonment removes the speculative data-plane state left when a
// provider-to-shared handoff is canceled after coordinator import but before
// the authority switch. the authority's abandonment is already permanent, so no
// shared reader may newly acquire this origin and a missing handoff pack is an
// expected idempotent prefix rather than evidence of lost shared data.
func (s *sharedReferenceService) completeAbandonment(snapshot ttcsnapshot.SnapshotID) error {
	return s.withLedger(func(ledger *ttcsnapshot.ReferenceLedger) error {
		return discardAbandonedSnapshot(s.packs, ledger, snapshot)
	})
}

func discardAbandonedSnapshot(packs *ttcsnapshot.SharedPackStore, ledger *ttcsnapshot.ReferenceLedger, snapshot ttcsnapshot.SnapshotID) error {
	if packs == nil || ledger == nil {
		return errors.New("abandoned snapshot cleanup is unavailable")
	}
	busy, err := packs.DiscardHandoff(snapshot)
	if err != nil {
		return err
	}
	if busy {
		return fmt.Errorf("abandoned snapshot %d still has an active handoff reader lease", snapshot)
	}
	return ledger.RetireOrigin(snapshot)
}

var _ cluster.SharedSnapshotReferenceProvider = (*sharedReferenceService)(nil)
var _ cluster.SnapshotReferenceInventoryProvider = (*sharedReferenceService)(nil)
