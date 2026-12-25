// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"gvisor.dev/gvisor/pkg/ttcsnapshot"
	"gvisor.dev/gvisor/pkg/ttcvolume"
	"gvisor.dev/gvisor/runsc/boot"
	"gvisor.dev/gvisor/runsc/specutils"
	ttcbundle "gvisor.dev/gvisor/runsc/ttc/bundle"
	"gvisor.dev/gvisor/runsc/ttc/cluster"
	ttcconsole "gvisor.dev/gvisor/runsc/ttc/console"
	ttcstorage "gvisor.dev/gvisor/runsc/ttc/storage"
)

type sharedSnapshotObjectReader struct {
	store *ttcsnapshot.SharedPackStore
	// view serves the reader's metadata.
	view           *ttcsnapshot.SharedPackView
	mu             sync.Mutex
	allowed        map[ttcsnapshot.ObjectID]struct{}
	allowedOrigins map[ttcsnapshot.SnapshotID]struct{}
	// unexpanded holds the allowed objects whose children are not allowed
	// yet.
	unexpanded []ttcsnapshot.ObjectID
}

// newSharedSnapshotObjectReader returns the reader of the tree below root in
// store, and of its diff base below base, if base is not empty.
//
// A publication hands off only the origins it makes, and a base is no tree
// root's descendant: a fork's base, its source's root at the fork, lies in
// an origin another publication of the family made, the source's, a
// sibling's, or the fork's own, once dehydrated, and its publication names
// that origin no more than it reaches the base. Served by neither, the base
// was refused: another node failed to commit the branch, to copy out of it,
// and to diff it once it ran there, "remote filesystem source became
// unavailable: permission denied".
func newSharedSnapshotObjectReader(store *ttcsnapshot.SharedPackStore, root, base string) (*sharedSnapshotObjectReader, error) {
	roots := []string{root}
	if base != "" {
		roots = append(roots, base)
	}
	reader := &sharedSnapshotObjectReader{store: store, view: store.View(), allowed: make(map[ttcsnapshot.ObjectID]struct{}, len(roots))}
	for _, name := range roots {
		id, err := ttcsnapshot.ParseObjectID(name)
		if err != nil {
			return nil, err
		}
		if _, ok := reader.allowed[id]; !ok {
			reader.allowed[id] = struct{}{}
			reader.unexpanded = append(reader.unexpanded, id)
		}
	}
	return reader, nil
}

// authorize reports whether id is in the tree the reader serves: the root or
// the diff base, an object of an origin the tree's publication made, or an
// object below another it allows.
func (r *sharedSnapshotObjectReader) authorize(id ttcsnapshot.ObjectID) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.allowed[id]; ok {
		return true
	}
	if _, ok := r.allowedOrigins[id.Snapshot]; ok {
		return true
	}
	// A repository that expanded part of the tree through an earlier relay,
	// as a branch rehydrated on a node before does, resumes below objects
	// this relay has yet to serve. Look for id below the allowed objects,
	// once each.
	for len(r.unexpanded) != 0 {
		next := r.unexpanded[len(r.unexpanded)-1]
		r.unexpanded = r.unexpanded[:len(r.unexpanded)-1]
		object, err := r.view.Object(next)
		if err != nil {
			continue
		}
		r.allowLocked(object)
		if _, ok := r.allowed[id]; ok {
			return true
		}
	}
	return false
}

// allowLocked allows the objects below object.
//
// +checklocks:r.mu
func (r *sharedSnapshotObjectReader) allowLocked(object ttcsnapshot.Object) {
	allow := func(id ttcsnapshot.ObjectID) {
		if _, ok := r.allowed[id]; !ok {
			r.allowed[id] = struct{}{}
			r.unexpanded = append(r.unexpanded, id)
		}
	}
	for _, edge := range object.Children {
		allow(edge.Child)
	}
	if object.Deferred && !object.SourceObject.IsZero() {
		allow(object.SourceObject)
	}
}

func (r *sharedSnapshotObjectReader) ReadObjectRange(object string, destination []byte, offset int64) (int, error) {
	id, err := ttcsnapshot.ParseObjectID(object)
	if err != nil {
		return 0, err
	}
	if !r.authorize(id) {
		return 0, os.ErrPermission
	}
	return r.store.ReadObjectRange(context.Background(), id, destination, offset)
}

func (r *sharedSnapshotObjectReader) RemoteObject(id ttcsnapshot.ObjectID) (ttcsnapshot.Object, error) {
	if !r.authorize(id) {
		return ttcsnapshot.Object{}, os.ErrPermission
	}
	object, err := r.view.Object(id)
	if err != nil {
		return ttcsnapshot.Object{}, err
	}
	r.mu.Lock()
	r.allowLocked(object)
	r.mu.Unlock()
	return object, nil
}

// newSharedFilesystemSource returns the source a shared filesystem relay
// serves, for the process to read itself: the tree below root in store, its
// diff base below base, and the origins its publication made.
func newSharedFilesystemSource(store *ttcsnapshot.SharedPackStore, root, base, sourceName string, origins []uint64) (ttcvolume.RemoteObjectSource, error) {
	if store == nil {
		return ttcvolume.RemoteObjectSource{}, errors.New("shared snapshot packs are unavailable")
	}
	reader, err := newSharedSnapshotObjectReader(store, root, base)
	if err != nil {
		return ttcvolume.RemoteObjectSource{}, err
	}
	reader.allowedOrigins = make(map[ttcsnapshot.SnapshotID]struct{}, len(origins))
	for _, origin := range origins {
		if origin == 0 {
			return ttcvolume.RemoteObjectSource{}, errors.New("shared filesystem source contains zero origin")
		}
		reader.allowedOrigins[ttcsnapshot.SnapshotID(origin)] = struct{}{}
	}
	key := ttcvolume.RemoteSourceKey(sha256.Sum256([]byte(sourceName)))
	return ttcvolume.RemoteObjectSource{Key: key, Reader: reader, Catalog: reader}, nil
}

type coldFilesystemRelays struct {
	token   ttcvolume.RemoteToken
	clients []*os.File
	done    []<-chan error
}

const sharedMemoryRelayCatalogVersion = 1

type sharedMemoryRelayObject struct {
	ID     string `json:"id"`
	Length uint64 `json:"length"`
	// Spare marks a chunk the node's store holds, asked for only if the
	// store loses it: the packs need not hold it yet when the helper starts.
	Spare bool `json:"spare,omitempty"`
}

type sharedMemoryRelayCatalog struct {
	Version int                       `json:"version"`
	Objects []sharedMemoryRelayObject `json:"objects"`
}

// RunSharedMemoryRelay serves immutable graph-memory chunks from shared packs
// over inherited fd 3. The bounded allowlist is read from inherited fd 4.
// Like the filesystem relay, this helper is detached from the control daemon:
// a rehydrated Sentry may continue faulting cold pages across ttcd restarts.
func RunSharedMemoryRelay(args []string, stderr io.Writer) int {
	if len(args) != 2 {
		fmt.Fprintln(stderr, "ttcd shared memory relay: invalid arguments")
		return 2
	}
	store, err := ttcsnapshot.OpenSharedPackStore(args[0])
	if err != nil {
		fmt.Fprintf(stderr, "ttcd shared memory relay: opening packs: %v\n", err)
		return 1
	}
	var token ttcsnapshot.ObjectRelayToken
	if decoded, decodeErr := hex.DecodeString(args[1]); decodeErr != nil || len(decoded) != len(token) {
		fmt.Fprintln(stderr, "ttcd shared memory relay: invalid token")
		return 2
	} else {
		copy(token[:], decoded)
	}
	catalogFile := os.NewFile(4, "ttcd-shared-memory-catalog")
	if catalogFile == nil {
		fmt.Fprintln(stderr, "ttcd shared memory relay: inherited catalog is unavailable")
		return 2
	}
	defer catalogFile.Close()
	var catalog sharedMemoryRelayCatalog
	decoder := json.NewDecoder(io.LimitReader(catalogFile, 64<<20))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&catalog); err != nil || decoder.Decode(&struct{}{}) != io.EOF || catalog.Version != sharedMemoryRelayCatalogVersion || len(catalog.Objects) == 0 {
		fmt.Fprintln(stderr, "ttcd shared memory relay: invalid catalog")
		return 2
	}
	requested := make([]ttcsnapshot.ObjectID, 0, len(catalog.Objects))
	expected := make(map[ttcsnapshot.ObjectID]uint64, len(catalog.Objects))
	for _, encoded := range catalog.Objects {
		id, err := ttcsnapshot.ParseObjectID(encoded.ID)
		if err != nil || encoded.Length == 0 || encoded.Length > ttcsnapshot.MemoryChunkBytes {
			fmt.Fprintln(stderr, "ttcd shared memory relay: invalid catalog object")
			return 2
		}
		if _, duplicate := expected[id]; duplicate {
			fmt.Fprintln(stderr, "ttcd shared memory relay: duplicate catalog object")
			return 2
		}
		if !encoded.Spare {
			requested = append(requested, id)
		}
		expected[id] = encoded.Length
	}
	objects, err := store.Objects(requested)
	if err != nil {
		fmt.Fprintln(stderr, "ttcd shared memory relay: catalog object is unavailable")
		return 1
	}
	for id, object := range objects {
		if object.BulkLength != expected[id] {
			fmt.Fprintln(stderr, "ttcd shared memory relay: catalog object is unavailable")
			return 1
		}
	}
	connection := os.NewFile(3, "ttcd-shared-memory-relay")
	if connection == nil {
		fmt.Fprintln(stderr, "ttcd shared memory relay: inherited connection is unavailable")
		return 2
	}
	err = ttcsnapshot.ServeObjectRelay(connection, token, store, expected)
	if err == nil || errors.Is(err, io.EOF) || errors.Is(err, os.ErrClosed) || errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ECONNRESET) {
		return 0
	}
	fmt.Fprintf(stderr, "ttcd shared memory relay: %v\n", err)
	return 1
}

func startSharedMemoryRelay(sharedRoot string, objects map[ttcsnapshot.ObjectID]ttcsnapshot.Object, spare map[ttcsnapshot.ObjectID]bool, token ttcsnapshot.ObjectRelayToken) (*os.File, <-chan error, error) {
	if len(objects) == 0 {
		return nil, nil, errors.New("shared memory relay has no immutable objects")
	}
	catalog := sharedMemoryRelayCatalog{Version: sharedMemoryRelayCatalogVersion, Objects: make([]sharedMemoryRelayObject, 0, len(objects))}
	for id, object := range objects {
		if id.IsZero() || object.ID != id || object.BulkLength == 0 || object.BulkLength > ttcsnapshot.MemoryChunkBytes {
			return nil, nil, fmt.Errorf("invalid shared memory relay object %s", id)
		}
		catalog.Objects = append(catalog.Objects, sharedMemoryRelayObject{ID: id.String(), Length: object.BulkLength, Spare: spare[id]})
	}
	sort.Slice(catalog.Objects, func(i, j int) bool { return catalog.Objects[i].ID < catalog.Objects[j].ID })
	encoded, err := json.Marshal(&catalog)
	if err != nil {
		return nil, nil, err
	}
	catalogFile, err := newConfigMemFD("ttc-shared-memory-catalog", encoded)
	if err != nil {
		return nil, nil, err
	}
	defer catalogFile.Close()
	fds, err := cloexecStreamSocketpair()
	if err != nil {
		return nil, nil, err
	}
	server := os.NewFile(uintptr(fds[0]), "ttc-shared-memory-server")
	client := os.NewFile(uintptr(fds[1]), "ttc-shared-memory-client")
	executable, err := os.Executable()
	if err != nil {
		server.Close()
		client.Close()
		return nil, nil, err
	}
	command := exec.Command(executable, "_shared-memory-relay", filepath.Join(sharedRoot, "snapshot-packs"), hex.EncodeToString(token[:]))
	command.ExtraFiles = []*os.File{server, catalogFile}
	command.Stdin, command.Stdout, command.Stderr = nil, nil, os.Stderr
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := command.Start(); err != nil {
		server.Close()
		client.Close()
		return nil, nil, err
	}
	server.Close()
	done := make(chan error, 1)
	go func() {
		done <- command.Wait()
		close(done)
	}()
	return client, done, nil
}

// RunSharedFilesystemRelay serves one immutable filesystem tree from shared
// packs over inherited fd 3. It runs in a tiny detached ttcd helper so a live
// Sentry's lazy reads do not depend on the control daemon's process lifetime.
func RunSharedFilesystemRelay(args []string, stderr io.Writer) int {
	root, base, ok := sharedRelayRoots(args)
	if !ok {
		fmt.Fprintln(stderr, "ttcd shared filesystem relay: invalid arguments")
		return 2
	}
	store, err := ttcsnapshot.OpenSharedPackStore(args[0])
	if err != nil {
		fmt.Fprintf(stderr, "ttcd shared filesystem relay: opening packs: %v\n", err)
		return 1
	}
	reader, err := newSharedSnapshotObjectReader(store, root, base)
	if err != nil {
		fmt.Fprintf(stderr, "ttcd shared filesystem relay: opening root: %v\n", err)
		return 1
	}
	if reader.allowedOrigins, err = parseSharedRelayOriginScope(args[4]); err != nil {
		fmt.Fprintf(stderr, "ttcd shared filesystem relay: %v\n", err)
		return 2
	}
	var token ttcvolume.RemoteToken
	var source ttcvolume.RemoteSourceKey
	if decoded, decodeErr := hex.DecodeString(args[2]); decodeErr != nil || len(decoded) != len(token) {
		fmt.Fprintln(stderr, "ttcd shared filesystem relay: invalid token")
		return 2
	} else {
		copy(token[:], decoded)
	}
	if decoded, decodeErr := hex.DecodeString(args[3]); decodeErr != nil || len(decoded) != len(source) {
		fmt.Fprintln(stderr, "ttcd shared filesystem relay: invalid source key")
		return 2
	} else {
		copy(source[:], decoded)
	}
	connection := os.NewFile(3, "ttcd-shared-filesystem-relay")
	if connection == nil {
		fmt.Fprintln(stderr, "ttcd shared filesystem relay: inherited connection is unavailable")
		return 2
	}
	err = ttcvolume.ServeRemoteObjects(connection, token, []ttcvolume.RemoteObjectSource{{
		Key: source, Reader: reader, Catalog: reader,
	}})
	if err == nil || errors.Is(err, io.EOF) || errors.Is(err, os.ErrClosed) || errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ECONNRESET) {
		return 0
	}
	fmt.Fprintf(stderr, "ttcd shared filesystem relay: %v\n", err)
	return 1
}

// parseSharedRelayOriginScope decodes a shared filesystem relay's origin
// scope, the origins whose objects it serves without finding them below the
// root: those the tree's publication handed off. A publication that changed
// nothing of the tree handed off none, and its relay finds every object
// below the root.
func parseSharedRelayOriginScope(encoded string) (map[ttcsnapshot.SnapshotID]struct{}, error) {
	origins := make(map[ttcsnapshot.SnapshotID]struct{})
	if encoded == "" {
		return origins, nil
	}
	for _, field := range strings.Split(encoded, ",") {
		origin, err := strconv.ParseUint(field, 16, 64)
		if err != nil || origin == 0 {
			return nil, errors.New("invalid origin scope")
		}
		origins[ttcsnapshot.SnapshotID(origin)] = struct{}{}
	}
	return origins, nil
}

// sharedFilesystemRelayArgs returns the arguments of the shared filesystem
// relay helper that serves, from the packs under sharedRoot, the tree below
// root, its diff base below base, and the origins its publication made, over
// the stream token authenticates for key. A base apart from the root follows
// the five arguments a helper took before it served bases, which a daemon of
// such a build still gives a helper of this one.
func sharedFilesystemRelayArgs(sharedRoot, root, base string, origins []uint64, token ttcvolume.RemoteToken, key ttcvolume.RemoteSourceKey) ([]string, error) {
	encodedOrigins := make([]string, len(origins))
	for index, origin := range origins {
		if origin == 0 {
			return nil, errors.New("shared filesystem relay contains zero origin")
		}
		encodedOrigins[index] = fmt.Sprintf("%016x", origin)
	}
	args := []string{filepath.Join(sharedRoot, "snapshot-packs"), root, hex.EncodeToString(token[:]), hex.EncodeToString(key[:]), strings.Join(encodedOrigins, ",")}
	if base != "" && base != root {
		args = append(args, base)
	}
	return args, nil
}

// sharedRelayRoots returns the root and the diff base, if it has one, of the
// tree that a shared filesystem relay helper started with args serves, or
// false if args are not a relay's.
func sharedRelayRoots(args []string) (root, base string, ok bool) {
	switch len(args) {
	case 5:
		return args[1], "", true
	case 6:
		return args[1], args[5], true
	}
	return "", "", false
}

func startSharedFilesystemRelay(sharedRoot, root, base, sourceName string, origins []uint64, token ttcvolume.RemoteToken) (*os.File, <-chan error, error) {
	key := ttcvolume.RemoteSourceKey(sha256.Sum256([]byte(sourceName)))
	args, err := sharedFilesystemRelayArgs(sharedRoot, root, base, origins, token, key)
	if err != nil {
		return nil, nil, err
	}
	fds, err := cloexecStreamSocketpair()
	if err != nil {
		return nil, nil, err
	}
	server := os.NewFile(uintptr(fds[0]), "ttc-cold-graph-server")
	client := os.NewFile(uintptr(fds[1]), "ttc-cold-graph-client")
	executable, err := os.Executable()
	if err != nil {
		server.Close()
		client.Close()
		return nil, nil, err
	}
	command := exec.Command(executable, append([]string{"_shared-fs-relay"}, args...)...)
	command.ExtraFiles = []*os.File{server}
	command.Stdin, command.Stdout, command.Stderr = nil, nil, os.Stderr
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := command.Start(); err != nil {
		server.Close()
		client.Close()
		return nil, nil, err
	}
	server.Close()
	done := make(chan error, 1)
	go func() {
		done <- command.Wait()
		close(done)
	}()
	return client, done, nil
}

func (b *runtimeBackend) reportColdRelayError(kind string, err error) {
	if err == nil || errors.Is(err, io.EOF) || errors.Is(err, os.ErrClosed) || errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ECONNRESET) {
		return
	}
	if b.stderr != nil {
		fmt.Fprintf(b.stderr, "ttc: warning: %s cold-storage relay failed: %v\n", kind, err)
	}
}

func (r *coldFilesystemRelays) close() {
	if r == nil {
		return
	}
	for _, file := range r.clients {
		_ = file.Close()
	}
}

type coldFilesystemSnapshot struct {
	Root    cluster.FilesystemRootDescriptor `json:"root"`
	Origins []uint64                         `json:"origins"`
}

type coldBranchManifest struct {
	Version       int       `json:"version"`
	Container     string    `json:"container"`
	Branch        string    `json:"branch"`
	PublicationID string    `json:"publication_id"`
	Kind          string    `json:"kind"`
	CreatedAt     time.Time `json:"created_at"`
	// MemorySnapshot names the graph-native immutable capture origin. Its
	// ControlRoot is a filesystem-tree object in that same origin containing
	// serialized process/kernel state; pages and auxiliary state therefore use
	// one authority, resolver, publication, and GC protocol.
	MemorySnapshot uint64                            `json:"memory_snapshot,omitempty"`
	ControlRoot    string                            `json:"control_root,omitempty"`
	Filesystems    []coldFilesystemSnapshot          `json:"filesystems,omitempty"`
	InternalMounts []cluster.InternalMountDescriptor `json:"internal_mounts,omitempty"`
	// ExecConsoleLogs indexes immutable retained-output byte ranges in the
	// publication's adjacent .console.pack file. Console output is runtime
	// state, not guest filesystem state; publishing it here keeps named exec
	// sessions reattachable when a cold branch is claimed on another node.
	ExecConsoleLogs []coldExecConsoleLog `json:"exec_console_logs,omitempty"`
	ConsolePackSize uint64               `json:"console_pack_size,omitempty"`
	// ConsoleLog is the branch's own console log, as `ttc logs` reads it,
	// which the publication keeps beside the manifest (see
	// captureColdConsoleLog). A publication of an older build kept none.
	ConsoleLog *coldConsoleLog `json:"console_log,omitempty"`
}

// coldConsoleLog is a branch's console log that a publication keeps, at
// coldConsoleLogPath: its generations' contents, oldest first, one after
// another, unless they are empty.
type coldConsoleLog struct {
	// Generations are the log's files, oldest first, as the node the branch
	// ran on kept them: each one's number, as ttcconsole.GenerationPath has
	// it, and size.
	Generations []coldConsoleLogGeneration `json:"generations,omitempty"`
	// Retention is what the log's retention had dropped of it, if anything.
	Retention *ttcconsole.RetentionStats `json:"retention,omitempty"`
}

type coldConsoleLogGeneration struct {
	Generation int    `json:"generation"`
	Size       uint64 `json:"size"`
}

// size is the size of the file the log is published in.
func (l *coldConsoleLog) size() uint64 {
	var size uint64
	for _, generation := range l.Generations {
		size += generation.Size
	}
	return size
}

type coldExecConsoleLog struct {
	ExecID string `json:"exec_id"`
	Offset uint64 `json:"offset"`
	Length uint64 `json:"length"`
}

type branchPublisher struct {
	sharedRoot   string
	localRoot    string
	nodeID       string
	incarnation  string
	placements   cluster.PlacementCatalog
	transactions cluster.TransactionCatalog
	authority    *cluster.AuthorityCatalog
	graph        *ttcsnapshot.Store
	graphData    *ttcsnapshot.LocalDataStore
	graphShared  *ttcsnapshot.SharedPackStore
	sharedRefs   *sharedReferenceService
	peers        *distributedSourceRuntime
	event        func(DaemonEvent)
}

func publicationAuthorityIdentity(info ttcbundle.ContainerInfo, intent ttcstorage.Intent) (string, string) {
	if intent.AuthorityContainer != "" && intent.AuthorityBranch != "" {
		return intent.AuthorityContainer, intent.AuthorityBranch
	}
	return logicalFamilyID(info), intent.Branch
}

// FenceCancellation orders cancellation against the publication's one
// irreversible authority command before waiting for data-plane cleanup. It
// returns ttcstorage.ErrPublicationCommitted if that command came first.
func (p *branchPublisher) FenceCancellation(intent ttcstorage.Intent) error {
	if p.authority == nil {
		return nil
	}
	store := ttcbundle.Store{Root: p.sharedRoot, ActiveRoot: p.localRoot}
	info, err := store.LoadContainer(intent.Container)
	if err != nil {
		return err
	}
	family, branch := publicationAuthorityIdentity(info, intent)
	committed, err := p.authority.CancelUncommittedPublication(family, branch, intent.PublicationID)
	if err == nil && committed {
		return ttcstorage.ErrPublicationCommitted
	}
	return err
}

// PublicationState reads, without changing it, how a publication that this
// node's queue does not hold stands in the authority: committed, or still
// under way on the node that captured its branch.
func (p *branchPublisher) PublicationState(container, branch, publicationID string) (committed, underWay bool, err error) {
	if p.authority == nil {
		return false, false, nil
	}
	store := ttcbundle.Store{Root: p.sharedRoot, ActiveRoot: p.localRoot}
	info, err := store.LoadContainer(container)
	if errors.Is(err, os.ErrNotExist) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	family, authorityBranch := publicationAuthorityIdentity(info, ttcstorage.Intent{Container: container, Branch: branch})
	record, ok, err := p.authority.Publication(family, authorityBranch, publicationID)
	if err != nil || !ok {
		return false, false, err
	}
	switch record.State {
	case cluster.PublicationCommitted:
		return true, false, nil
	case cluster.PublicationPreparing, cluster.PublicationReady:
		return false, true, nil
	}
	return false, false, nil
}

// branchRemoved reports whether the branch intent publishes was removed:
// err, reading its container's record, finds the record gone, and the
// authority, which drops a branch's publications as it removes the branch,
// holds no branch of the name. Its publication can never complete then, and
// nothing of it is left to cancel: a removal elsewhere than the node that
// captured the branch canceled nothing in this node's queue, whose intent was
// retried, failing, for good, and every drain of the queue, as a node's stop,
// waited for it.
func (p *branchPublisher) branchRemoved(intent ttcstorage.Intent, err error) bool {
	return errors.Is(err, os.ErrNotExist) && p.authorityDroppedBranch(intent)
}

// authorityDroppedBranch reports whether the authority holds no branch of
// the name intent publishes, as once a removal took the branch.
func (p *branchPublisher) authorityDroppedBranch(intent ttcstorage.Intent) bool {
	if p.authority == nil {
		return true
	}
	family, branch := intent.AuthorityContainer, intent.AuthorityBranch
	if family == "" || branch == "" {
		family, branch = intent.Container, intent.Branch
	}
	_, err := p.authority.Branch(family, branch)
	return errors.Is(err, os.ErrNotExist)
}

// publishedBranch returns the records of the container and the branch that
// intent publishes, and ErrPublicationSuperseded once the branch was
// removed. A physical runtime's record outlives a branch it hosted: a
// removal takes the branch out of the record, which stays while it hosts
// other branches of the family. A removal on another node left the intent
// of such a branch failing for good, "branch "c4n5" does not exist", and
// the node's retirement waited for it: "waiting for durable branch
// publication: 1 publications remain pending".
func (p *branchPublisher) publishedBranch(store ttcbundle.Store, intent ttcstorage.Intent) (ttcbundle.ContainerInfo, ttcbundle.BranchInfo, error) {
	info, err := store.LoadContainer(intent.Container)
	if p.branchRemoved(intent, err) {
		return ttcbundle.ContainerInfo{}, ttcbundle.BranchInfo{}, fmt.Errorf("%w: the branch was removed: %v", ttcstorage.ErrPublicationSuperseded, err)
	}
	if err != nil {
		return ttcbundle.ContainerInfo{}, ttcbundle.BranchInfo{}, err
	}
	branch, err := persistentBranchInfo(info, intent.Branch)
	if err != nil && p.authorityDroppedBranch(intent) {
		return ttcbundle.ContainerInfo{}, ttcbundle.BranchInfo{}, fmt.Errorf("%w: the branch was removed: %v", ttcstorage.ErrPublicationSuperseded, err)
	}
	return info, branch, err
}

func (p *branchPublisher) Publish(ctx context.Context, intent ttcstorage.Intent) (ttcstorage.Result, error) {
	store := ttcbundle.Store{Root: p.sharedRoot, ActiveRoot: p.localRoot}
	info, branch, err := p.publishedBranch(store, intent)
	if err != nil {
		return ttcstorage.Result{}, err
	}
	if branch.PublicationID != intent.PublicationID {
		return ttcstorage.Result{}, fmt.Errorf("%w: branch now names %q", ttcstorage.ErrPublicationSuperseded, branch.PublicationID)
	}
	if p.authority != nil && intent.Kind == "dehydrate" && branch.SnapshotID != 0 && len(branch.MemoryRoots) != 0 {
		// The older origins the capture reaches become shared here, without
		// the snapshot handoff gate: Complete holds it alone, and an origin's
		// own final switch takes it. A capture reaches a volatile origin of
		// its node once its branch went on from a capture whose publication a
		// rehydration canceled.
		snapshot := ttcsnapshot.SnapshotID(branch.SnapshotID)
		if err := p.publishGraphDependencies(ctx, snapshot); err != nil {
			return ttcstorage.Result{}, fmt.Errorf("publishing durable memory dependencies for snapshot origin %d: %w", branch.SnapshotID, err)
		}
	}
	path := coldManifestPath(p.sharedRoot, info.ID, branch.ID, intent.PublicationID)
	if existing, leftOut, err := readColdBranchManifestFile(path); err == nil {
		if existing.Container != info.ID || existing.Branch != branch.ID || existing.PublicationID != intent.PublicationID || existing.Kind != intent.Kind {
			return ttcstorage.Result{}, errors.New("existing cold manifest has a conflicting identity")
		}
		for _, filesystem := range existing.Filesystems {
			// A tree that changed nothing of the image it was restored from
			// publishes no origin of its own.
			if filesystem.Root.Root == "" {
				return ttcstorage.Result{}, errors.New("existing cold manifest has an incomplete filesystem snapshot")
			}
			for _, origin := range filesystem.Origins {
				if err := p.graphShared.CheckManifest(ttcsnapshot.SnapshotID(origin)); err != nil {
					return ttcstorage.Result{}, fmt.Errorf("validating published filesystem origin %d: %w", origin, err)
				}
			}
		}
		if existing.MemorySnapshot != 0 {
			if existing.MemorySnapshot != branch.SnapshotID || p.graphShared == nil {
				return ttcstorage.Result{}, errors.New("existing cold manifest has a conflicting graph memory snapshot")
			}
			published, err := p.graphShared.Manifest(ttcsnapshot.SnapshotID(existing.MemorySnapshot))
			if err != nil {
				return ttcstorage.Result{}, fmt.Errorf("validating published graph memory snapshot: %w", err)
			}
			control, err := ttcsnapshot.ParseObjectID(existing.ControlRoot)
			if err != nil {
				return ttcstorage.Result{}, fmt.Errorf("validating published graph control root: %w", err)
			}
			found := false
			for _, object := range published.Objects {
				if object.Object.ID == control {
					found = true
					break
				}
			}
			if !found {
				return ttcstorage.Result{}, fmt.Errorf("published graph control root %s is missing", control)
			}
		}
		if leftOut {
			// An older build wrote the node's files into it, which every
			// reader leaves out, and reads first: a gigabyte for NVIDIA's
			// drivers.
			if err := writeDurableJSON(path, &existing); err != nil {
				return ttcstorage.Result{}, fmt.Errorf("rewriting cold manifest without the node's files: %w", err)
			}
		}
		return ttcstorage.Result{Manifest: path}, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return ttcstorage.Result{}, err
	}
	// The branch's console log is copied out as its filesystems publish, and
	// every return waits for the copy.
	consoleLog := make(chan capturedColdConsoleLog, 1)
	go func(info ttcbundle.ContainerInfo, branch, manifest string) {
		log, err := captureColdConsoleLog(store, info, branch, manifest)
		consoleLog <- capturedColdConsoleLog{log: log, err: err}
	}(info, branch.ID, path)
	consoleLogPending := true
	defer func() {
		if consoleLogPending {
			<-consoleLog
		}
	}()
	// A branch rehydrated lazily from an older cold snapshot may still contain
	// deferred graph nodes. Reattach their immutable shared source before
	// sealing the next snapshot; resolver attachments are intentionally
	// process-local and must be reconstructible after a daemon restart.
	priorFilesystems := make(map[string]coldFilesystemSnapshot)
	if branch.StorageManifest != "" {
		prior, err := readColdBranchManifest(branch.StorageManifest)
		if err != nil {
			return ttcstorage.Result{}, fmt.Errorf("reading prior cold filesystem manifest: %w", err)
		}
		for _, filesystem := range prior.Filesystems {
			priorFilesystems[filesystem.Root.Source] = filesystem
		}
	}
	staging := filepath.Join(p.localRoot, "publication-staging", intent.ID)
	if err := os.RemoveAll(staging); err != nil {
		return ttcstorage.Result{}, err
	}
	if err := os.MkdirAll(staging, 0700); err != nil {
		return ttcstorage.Result{}, err
	}
	defer os.RemoveAll(staging)
	manifest := coldBranchManifest{Version: 5, Container: info.ID, Branch: branch.ID, PublicationID: intent.PublicationID, Kind: intent.Kind, CreatedAt: time.Now().UTC()}
	internalMounts, err := store.PortableInternalMounts(info.ID)
	if err != nil {
		return ttcstorage.Result{}, fmt.Errorf("capturing portable internal mounts: %w", err)
	}
	manifest.InternalMounts = make([]cluster.InternalMountDescriptor, len(internalMounts))
	for i, mount := range internalMounts {
		manifest.InternalMounts[i] = cluster.InternalMountDescriptor{
			Destination: mount.Destination,
			Contents:    append([]byte(nil), mount.Contents...),
			Mode:        uint32(mount.Mode.Perm()),
		}
	}
	spec, err := store.LoadSpecOf(info)
	if err != nil {
		return ttcstorage.Result{}, err
	}
	repositories, err := specutils.TTCVolumeRepositories(spec)
	if err != nil {
		return ttcstorage.Result{}, err
	}
	seen := make(map[string]struct{})
	for _, config := range repositories {
		path := filepath.Clean(config.Path)
		if _, ok := seen[path]; ok {
			continue
		}
		seen[path] = struct{}{}
		repository, err := ttcvolume.OpenRepository(path, ttcvolume.CopyMode(config.CopyMode))
		if err != nil {
			return ttcstorage.Result{}, fmt.Errorf("opening active repository %q: %w", config.Source, err)
		}
		physicalBranch := repositoryPhysicalBranch(config, intent.FilesystemBranch)
		if prior, ok := priorFilesystems[config.Source]; ok {
			// The publisher reads the shared packs itself: what a runtime reaches
			// through a relay process, it reads in process, as the relay would.
			source, err := newSharedFilesystemSource(p.graphShared, prior.Root.Root, prior.Root.BaseRoot, config.Source, prior.Origins)
			if err == nil {
				err = repository.AttachLocalObjectSource(source, physicalBranch)
			}
			if err != nil {
				repository.Close()
				return ttcstorage.Result{}, fmt.Errorf("attaching shared filesystem resolver for %q: %w", config.Source, err)
			}
		}
		// What the branch reaches of a shared image unchanged, the publication
		// names by the image's own identities, and does not copy.
		descriptor, snapshotErr := repository.DescribePublishedSnapshot(physicalBranch)
		origins, originsErr := repository.PrepareBranchPublication(physicalBranch)
		snapshotErr = errors.Join(snapshotErr, originsErr)
		for _, origin := range origins {
			if snapshotErr == nil {
				snapshotErr = repository.PublishOriginHandoffByReference(context.Background(), p.graphShared, origin)
			}
		}
		closeErr := repository.Close()
		if snapshotErr != nil || closeErr != nil {
			return ttcstorage.Result{}, errors.Join(snapshotErr, closeErr)
		}
		encodedOrigins := make([]uint64, len(origins))
		for i, origin := range origins {
			encodedOrigins[i] = uint64(origin)
		}
		manifest.Filesystems = append(manifest.Filesystems, coldFilesystemSnapshot{
			Root: cluster.FilesystemRootDescriptor{
				Source: config.Source, RepositoryID: descriptor.Snapshot.RepositoryID,
				// The captured Sentry has already canonicalized this filesystem
				// to its node-local repository. Persist that exact identity;
				// config.RestoreID may still describe an earlier import hop.
				RestoreID: descriptor.Snapshot.RepositoryID,
				BranchID:  descriptor.Snapshot.BranchID, Root: descriptor.Root.String(), BaseRoot: descriptor.BaseRootString(),
				NextInode: descriptor.Snapshot.NextInode, LogicalBytes: descriptor.Snapshot.LogicalBytes,
			},
			Origins: encodedOrigins,
		})
	}
	if intent.Kind == "dehydrate" {
		if branch.SnapshotID != 0 && len(branch.MemoryRoots) != 0 {
			if p.graph == nil || p.graphData == nil || p.graphShared == nil {
				return ttcstorage.Result{}, errors.New("graph-native snapshot publication is unavailable")
			}
			snapshot := ttcsnapshot.SnapshotID(branch.SnapshotID)
			if err := p.graphShared.PublishHandoff(context.Background(), p.graph, snapshot, p.graphData); err != nil {
				return ttcstorage.Result{}, fmt.Errorf("publishing graph memory snapshot %d: %w", snapshot, err)
			}
			manifest.MemorySnapshot = branch.SnapshotID
			if err := validateGraphControlRoot(branch.SnapshotID, branch.ControlRoot, branch.ControlRootObject); err != nil {
				return ttcstorage.Result{}, fmt.Errorf("validating graph-native control root: %w", err)
			}
			manifest.ControlRoot = branch.ControlRootObject
		} else {
			return ttcstorage.Result{}, errors.New("new-format dehydration branch lacks graph-native snapshot identity")
		}
	}
	sort.Slice(manifest.Filesystems, func(i, j int) bool { return manifest.Filesystems[i].Root.Source < manifest.Filesystems[j].Root.Source })
	activeRoot := p.localRoot
	if activeRoot == "" {
		activeRoot = p.sharedRoot
	}
	manifest.ExecConsoleLogs, manifest.ConsolePackSize, err = captureColdExecConsolePack(activeRoot, info, branch.ID, path)
	if err != nil {
		return ttcstorage.Result{}, fmt.Errorf("capturing retained exec output: %w", err)
	}
	captured := <-consoleLog
	consoleLogPending = false
	if captured.err != nil {
		return ttcstorage.Result{}, fmt.Errorf("capturing the branch's console log: %w", captured.err)
	}
	manifest.ConsoleLog = captured.log
	directory := filepath.Dir(path)
	if err := os.MkdirAll(directory, 0700); err != nil {
		return ttcstorage.Result{}, err
	}
	if err := writeDurableJSON(path, &manifest); err != nil {
		return ttcstorage.Result{}, err
	}
	return ttcstorage.Result{Manifest: path}, nil
}

func validateColdManifestPath(sharedRoot, path string) error {
	base := filepath.Join(sharedRoot, "cold", "manifests")
	relative, err := filepath.Rel(base, path)
	if err != nil || relative == "." || relative == ".." || filepath.IsAbs(relative) || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return fmt.Errorf("cold manifest %q escapes TTC_ROOT", path)
	}
	return nil
}

func coldManifestPath(sharedRoot, container, branch, publicationID string) string {
	return filepath.Join(sharedRoot, "cold", "manifests", hex.EncodeToString([]byte(container)), hex.EncodeToString([]byte(branch)), hex.EncodeToString([]byte(publicationID))+".json")
}

func coldConsolePackPath(manifestPath string) string {
	return strings.TrimSuffix(manifestPath, filepath.Ext(manifestPath)) + ".console.pack"
}

// coldConsoleLogPath is where the publication whose manifest is at
// manifestPath keeps its branch's own console log.
func coldConsoleLogPath(manifestPath string) string {
	return strings.TrimSuffix(manifestPath, filepath.Ext(manifestPath)) + ".console.log"
}

// capturedColdConsoleLog is what captureColdConsoleLog returned.
type capturedColdConsoleLog struct {
	log *coldConsoleLog
	err error
}

// errConsoleLogRotated is a console log's generation going as it was read,
// as one does that a follower rotates.
var errConsoleLogRotated = errors.New("the console log rotated as it was read")

// captureColdConsoleLog keeps the console log of branch, a branch of the
// family info, beside the manifest at manifestPath (see coldConsoleLog). The
// node a branch runs on keeps its log in the node's own root, which no other
// node reads, and removes it with the family's files once no branch of the
// family runs there: the logs of a stopped or dehydrated cluster branch
// failed on every other node, "opening console log: file does not exist",
// and on its own seconds later, and a branch rehydrated on another node went
// on with a log that had none of what it had printed before.
func captureColdConsoleLog(store ttcbundle.Store, info ttcbundle.ContainerInfo, branch, manifestPath string) (*coldConsoleLog, error) {
	_, maxFiles := consoleRetentionOf(info)
	paths := store.BranchConsolePathsOf(info.ID, branch)
	for attempt := 1; ; attempt++ {
		generations, err := writeColdConsoleLog(paths.Log, maxFiles, coldConsoleLogPath(manifestPath))
		if errors.Is(err, errConsoleLogRotated) && attempt < 4 {
			continue
		}
		if err != nil {
			return nil, err
		}
		log := &coldConsoleLog{Generations: generations}
		retention, err := ttcconsole.ReadRetentionStats(paths.RetentionStats)
		if err != nil {
			return nil, err
		}
		if retention.EvictedBytes != 0 || retention.EvictedGenerations != 0 {
			log.Retention = &retention
		}
		return log, nil
	}
}

// writeColdConsoleLog writes the generations of the console log at log to
// target, oldest first, and returns them; empty ones, or none, leave no
// file. Each generation is copied as it was listed: one that a rotation
// replaced or cut short meanwhile fails the copy with errConsoleLogRotated,
// for the log to be listed again. The file's data is durable; its name is
// once the caller's manifest, which it writes beside it after, is.
func writeColdConsoleLog(log string, maxFiles int, target string) ([]coldConsoleLogGeneration, error) {
	listed, err := listConsoleLogGenerations(log, maxFiles)
	if err != nil {
		return nil, err
	}
	generations := make([]coldConsoleLogGeneration, 0, len(listed))
	var size uint64
	for _, generation := range listed {
		generations = append(generations, coldConsoleLogGeneration{Generation: generation.generation, Size: uint64(generation.info.Size())})
		size += uint64(generation.info.Size())
	}
	if size == 0 {
		if err := os.Remove(target); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		return generations, nil
	}
	if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
		return nil, err
	}
	temporary, err := os.CreateTemp(filepath.Dir(target), "."+filepath.Base(target)+".tmp-")
	if err != nil {
		return nil, err
	}
	keep := false
	defer func() {
		_ = temporary.Close()
		if !keep {
			_ = os.Remove(temporary.Name())
		}
	}()
	for _, generation := range listed {
		input, err := os.Open(generation.path)
		if errors.Is(err, os.ErrNotExist) {
			return nil, errConsoleLogRotated
		}
		if err != nil {
			return nil, err
		}
		if opened, err := input.Stat(); err != nil || !os.SameFile(opened, generation.info) {
			_ = input.Close()
			if err != nil {
				return nil, err
			}
			return nil, errConsoleLogRotated
		}
		copied, copyErr := io.CopyN(temporary, input, generation.info.Size())
		closeErr := input.Close()
		if errors.Is(copyErr, io.EOF) {
			return nil, fmt.Errorf("%w: generation %d has %d of its %d bytes", errConsoleLogRotated, generation.generation, copied, generation.info.Size())
		}
		if copyErr != nil || closeErr != nil {
			return nil, errors.Join(copyErr, closeErr)
		}
	}
	if err := temporary.Sync(); err != nil {
		return nil, err
	}
	if err := temporary.Close(); err != nil {
		return nil, err
	}
	if err := os.Rename(temporary.Name(), target); err != nil {
		return nil, err
	}
	keep = true
	return generations, nil
}

// installColdConsoleLog puts the console log that the publication at
// manifestPath kept of branch, a branch of the family info, in this node's
// root as the node it ran on kept it, generation by generation, for the
// branch rehydrated here to go on writing it. It replaces what this node
// holds of the branch's log from an earlier residence: the publication's is
// the whole log of the branch's run, of which the node's is a part, or of a
// run since left behind. A publication of an older build kept none, and
// leaves the node's log as it is.
//
// What a crash of the node loses of it, the branch rehydrated here loses
// too, and the publication has again.
func installColdConsoleLog(store ttcbundle.Store, info ttcbundle.ContainerInfo, branch string, manifest coldBranchManifest, manifestPath string) error {
	published := manifest.ConsoleLog
	if published == nil {
		return nil
	}
	_, maxFiles := consoleRetentionOf(info)
	paths, err := store.BranchConsolePathsIn(info, branch)
	if err != nil {
		return err
	}
	var source *os.File
	if published.size() != 0 {
		if source, err = os.Open(coldConsoleLogPath(manifestPath)); err != nil {
			return err
		}
		defer source.Close()
	}
	// The generations written, by number, each to the file renamed to it.
	written := make(map[int]string, len(published.Generations))
	defer func() {
		for _, temporary := range written {
			_ = os.Remove(temporary)
		}
	}()
	for _, generation := range published.Generations {
		if generation.Generation >= maxFiles {
			return fmt.Errorf("the published console log has generation %d of the family's %d", generation.Generation, maxFiles)
		}
		temporary, err := os.CreateTemp(paths.FamilyDir, "."+filepath.Base(paths.Log)+".cold-")
		if err != nil {
			return err
		}
		written[generation.Generation] = temporary.Name()
		var copyErr error
		if generation.Size != 0 {
			var copied int64
			if copied, copyErr = io.CopyN(temporary, source, int64(generation.Size)); copyErr != nil {
				copyErr = fmt.Errorf("copying %d of generation %d's %d bytes: %w", copied, generation.Generation, generation.Size, copyErr)
			}
		}
		if err := errors.Join(copyErr, temporary.Close()); err != nil {
			return err
		}
	}
	// What retention dropped of the log is the publication's count: the
	// node's is of the log replaced.
	if published.Retention != nil {
		if err := writeDurableJSON(paths.RetentionStats, published.Retention); err != nil {
			return err
		}
	} else if err := os.Remove(paths.RetentionStats); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for generation := 0; generation < maxFiles; generation++ {
		path := ttcconsole.GenerationPath(paths.Log, generation)
		temporary, ok := written[generation]
		if !ok {
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			continue
		}
		if err := os.Rename(temporary, path); err != nil {
			return err
		}
		delete(written, generation)
	}
	return nil
}

func validColdExecID(value string) bool {
	if value == "" || len(value) > 4096 {
		return false
	}
	for index, r := range value {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || (index > 0 && strings.ContainsRune("_.-", r)) {
			continue
		}
		return false
	}
	return true
}

func coldExecConsoleDir(activeRoot, container, branch string) string {
	return filepath.Join(activeRoot, "containers", container, "console", "exec", branch)
}

// captureColdExecConsolePack serializes the retained output streams while
// their followers are stopped. Generations are concatenated oldest-first so
// the pack preserves exactly the byte stream observed by `ttc logs`.
func captureColdExecConsolePack(activeRoot string, info ttcbundle.ContainerInfo, branch, manifestPath string) ([]coldExecConsoleLog, uint64, error) {
	directory := coldExecConsoleDir(activeRoot, info.ID, branch)
	entries, err := os.ReadDir(directory)
	if errors.Is(err, os.ErrNotExist) {
		_ = os.Remove(coldConsolePackPath(manifestPath))
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, fmt.Errorf("listing retained exec output: %w", err)
	}
	maxFiles := info.ConsoleLogMaxFiles
	if maxFiles < 1 {
		maxFiles = defaultConsoleLogFiles
	}
	var execIDs []string
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".log") || strings.HasSuffix(name, ".error.log") {
			continue
		}
		execID := strings.TrimSuffix(name, ".log")
		if validColdExecID(execID) {
			execIDs = append(execIDs, execID)
		}
	}
	sort.Strings(execIDs)
	packPath := coldConsolePackPath(manifestPath)
	if err := os.MkdirAll(filepath.Dir(packPath), 0700); err != nil {
		return nil, 0, err
	}
	temporary, err := os.CreateTemp(filepath.Dir(packPath), "."+filepath.Base(packPath)+".tmp-")
	if err != nil {
		return nil, 0, err
	}
	temporaryPath := temporary.Name()
	keep := false
	defer func() {
		_ = temporary.Close()
		if !keep {
			_ = os.Remove(temporaryPath)
		}
	}()
	if err := temporary.Chmod(0600); err != nil {
		return nil, 0, err
	}
	var descriptors []coldExecConsoleLog
	var offset uint64
	for _, execID := range execIDs {
		generations, err := listConsoleLogGenerations(filepath.Join(directory, execID+".log"), maxFiles)
		if err != nil {
			return nil, 0, fmt.Errorf("listing retained output for exec session %q: %w", execID, err)
		}
		start := offset
		for _, generation := range generations {
			if generation.info.Size() < 0 || uint64(generation.info.Size()) > ^uint64(0)-offset {
				return nil, 0, fmt.Errorf("retained output for exec session %q is too large", execID)
			}
			input, err := os.Open(generation.path)
			if err != nil {
				return nil, 0, err
			}
			written, copyErr := io.Copy(temporary, input)
			closeErr := input.Close()
			if copyErr != nil || closeErr != nil {
				return nil, 0, errors.Join(copyErr, closeErr)
			}
			if written != generation.info.Size() {
				return nil, 0, fmt.Errorf("retained output for exec session %q changed during capture", execID)
			}
			offset += uint64(written)
		}
		if offset != start {
			descriptors = append(descriptors, coldExecConsoleLog{ExecID: execID, Offset: start, Length: offset - start})
		}
	}
	if offset == 0 {
		if err := temporary.Close(); err != nil {
			return nil, 0, err
		}
		_ = os.Remove(temporaryPath)
		_ = os.Remove(packPath)
		keep = true
		return nil, 0, nil
	}
	if err := temporary.Sync(); err != nil {
		return nil, 0, err
	}
	if err := temporary.Close(); err != nil {
		return nil, 0, err
	}
	if err := os.Rename(temporaryPath, packPath); err != nil {
		return nil, 0, err
	}
	directoryFile, err := os.Open(filepath.Dir(packPath))
	if err != nil {
		return nil, 0, err
	}
	syncErr := directoryFile.Sync()
	closeErr := directoryFile.Close()
	if syncErr != nil || closeErr != nil {
		return nil, 0, errors.Join(syncErr, closeErr)
	}
	keep = true
	return descriptors, offset, nil
}

// installColdExecConsolePack restores retained output before console followers
// are restarted. Existing node-local bytes can be an older prefix or segment
// from a previous residence, so use the same idempotent merge as migration.
func installColdExecConsolePack(activeRoot string, info ttcbundle.ContainerInfo, branch string, manifest coldBranchManifest, manifestPath string) error {
	if len(manifest.ExecConsoleLogs) == 0 {
		return nil
	}
	pack, err := os.Open(coldConsolePackPath(manifestPath))
	if err != nil {
		return fmt.Errorf("opening retained exec output pack: %w", err)
	}
	defer pack.Close()
	directory := coldExecConsoleDir(activeRoot, info.ID, branch)
	if err := os.MkdirAll(directory, 0700); err != nil {
		return err
	}
	for _, descriptor := range manifest.ExecConsoleLogs {
		destination := filepath.Join(directory, descriptor.ExecID+".log")
		temporary := destination + ".cold-partial"
		_ = os.Remove(temporary)
		output, err := os.OpenFile(temporary, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		reader := io.NewSectionReader(pack, int64(descriptor.Offset), int64(descriptor.Length))
		written, copyErr := io.Copy(output, reader)
		syncErr := output.Sync()
		closeErr := output.Close()
		if copyErr != nil || syncErr != nil || closeErr != nil || uint64(written) != descriptor.Length {
			_ = os.Remove(temporary)
			return errors.Join(copyErr, syncErr, closeErr, func() error {
				if uint64(written) != descriptor.Length {
					return io.ErrUnexpectedEOF
				}
				return nil
			}())
		}
		if err := reconcileRemoteConsoleLog(destination, temporary); err != nil {
			_ = os.Remove(temporary)
			return fmt.Errorf("installing retained output for exec session %q: %w", descriptor.ExecID, err)
		}
	}
	return nil
}

func (p *branchPublisher) CaptureAvailable(intent ttcstorage.Intent) (bool, error) {
	store := ttcbundle.Store{Root: p.sharedRoot, ActiveRoot: p.localRoot}
	info, branch, err := p.publishedBranch(store, intent)
	if err != nil {
		return false, err
	}
	// An enqueued capture is deliberately invisible while its hidden roots are
	// being built. Do not cancel the predecessor or authorize this transaction
	// until BeginBranchPublicationIf has installed the complete capture.
	if branch.PublicationID != intent.PublicationID {
		return false, nil
	}
	spec, err := store.LoadSpecOf(info)
	if err != nil {
		return false, err
	}
	repositories, err := specutils.TTCVolumeRepositories(spec)
	if err != nil {
		return false, err
	}
	seen := make(map[string]struct{})
	for _, config := range repositories {
		path := filepath.Clean(config.Path)
		if _, ok := seen[path]; ok {
			continue
		}
		seen[path] = struct{}{}
		repository, err := ttcvolume.OpenRepository(path, ttcvolume.CopyMode(config.CopyMode))
		if err != nil {
			return false, err
		}
		_, branchErr := repository.Branch(repositoryPhysicalBranch(config, intent.FilesystemBranch))
		closeErr := repository.Close()
		if errors.Is(branchErr, os.ErrNotExist) {
			return false, closeErr
		}
		if branchErr != nil || closeErr != nil {
			return false, errors.Join(branchErr, closeErr)
		}
	}
	if intent.Kind == "dehydrate" {
		branch, branchErr := persistentBranchInfo(info, intent.Branch)
		if branchErr != nil {
			return false, branchErr
		}
		if branch.SnapshotID != 0 && len(branch.MemoryRoots) != 0 {
			if p.graph == nil || p.graphShared == nil || p.graphData == nil {
				return false, errors.New("graph-native snapshot publication is unavailable")
			}
			snapshot := ttcsnapshot.SnapshotID(branch.SnapshotID)
			record, ok := p.graph.Snapshot(snapshot)
			if !ok || (record.State != ttcsnapshot.SnapshotSealedVolatile && record.State != ttcsnapshot.SnapshotShared) {
				return false, nil
			}
			if record.State == ttcsnapshot.SnapshotShared {
				if err := p.graphShared.CheckManifest(snapshot); err != nil {
					if errors.Is(err, os.ErrNotExist) {
						return false, nil
					}
					return false, err
				}
			}
			if err := validateGraphControlRoot(branch.SnapshotID, branch.ControlRoot, branch.ControlRootObject); err != nil {
				return false, err
			}
		} else {
			return false, errors.New("new-format dehydration branch lacks graph-native snapshot identity")
		}
	}
	if p.authority != nil {
		family, authorityBranch := publicationAuthorityIdentity(info, intent)
		if intent.SupersedesPublicationID != "" && intent.SupersedesPublicationID != intent.PublicationID {
			if err := p.authority.CancelPublication(family, authorityBranch, intent.SupersedesPublicationID); err != nil {
				return false, fmt.Errorf("fencing superseded publication in the authority: %w", err)
			}
		}
		lifecycle := "exited"
		manifestPath := coldManifestPath(p.sharedRoot, info.ID, intent.Branch, intent.PublicationID)
		relativeManifest, err := filepath.Rel(p.sharedRoot, manifestPath)
		if err != nil || filepath.IsAbs(relativeManifest) || strings.HasPrefix(relativeManifest, ".."+string(filepath.Separator)) {
			return false, fmt.Errorf("cold manifest %q is outside shared root", manifestPath)
		}
		captureRoots := cluster.DurableRoots{FilesystemRoot: relativeManifest}
		if intent.Kind == "dehydrate" {
			lifecycle = "dehydrated"
			branch, err := persistentBranchInfo(info, intent.Branch)
			if err != nil {
				return false, err
			}
			if branch.SnapshotID == 0 || len(branch.MemoryRoots) == 0 {
				return false, errors.New("new-format dehydration branch lacks graph-native snapshot identity")
			}
			captureRoots.MemorySnapshot = branch.SnapshotID
		}
		if _, err := p.authority.EnsurePublicationReady(family, authorityBranch, intent.PublicationID, lifecycle, captureRoots); err != nil {
			return false, fmt.Errorf("authorizing publication capture in the authority: %w", err)
		}
	}
	return true, nil
}

func (p *branchPublisher) Cleanup(intent ttcstorage.Intent) error {
	store := ttcbundle.Store{Root: p.sharedRoot, ActiveRoot: p.localRoot}
	info, err := store.LoadContainer(intent.Container)
	if p.branchRemoved(intent, err) {
		return nil
	}
	if err != nil {
		return err
	}
	family, authorityBranch := publicationAuthorityIdentity(info, intent)
	canceled := p.authority != nil
	if p.authority != nil {
		if err := p.authority.CancelPublication(family, authorityBranch, intent.PublicationID); err != nil {
			return fmt.Errorf("canceling publication authority: %w", err)
		}
		record, ok, err := p.authority.Publication(family, authorityBranch, intent.PublicationID)
		if err != nil {
			return fmt.Errorf("reading publication authority after cleanup fence: %w", err)
		}
		canceled = ok && record.State == cluster.PublicationCanceled
	}
	manifestPath := coldManifestPath(p.sharedRoot, intent.Container, intent.Branch, intent.PublicationID)
	var published coldBranchManifest
	haveManifest := false
	if manifest, err := readColdBranchManifest(manifestPath); err == nil {
		published, haveManifest = manifest, true
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("reading canceled publication manifest: %w", err)
	}
	spec, err := store.LoadSpecOf(info)
	if err != nil {
		return err
	}
	repositories, err := specutils.TTCVolumeRepositories(spec)
	if err != nil {
		return err
	}
	seen := make(map[string]struct{})
	filesystemOrigins := make(map[string][]uint64)
	for _, filesystem := range published.Filesystems {
		filesystemOrigins[filesystem.Root.Source] = append(filesystemOrigins[filesystem.Root.Source], filesystem.Origins...)
	}
	emptyFilesystemOrigins := make(map[uint64]bool)
	keptHandoffs := make(map[uint64]bool)
	for _, config := range repositories {
		path := filepath.Clean(config.Path)
		if _, ok := seen[path]; ok {
			continue
		}
		seen[path] = struct{}{}
		repository, err := ttcvolume.OpenRepository(path, ttcvolume.CopyMode(config.CopyMode))
		if err != nil {
			// Cancellation is also the recovery path for a capture whose local
			// active tier was lost before this daemon learned about the pending
			// intent. In that case there is no branch or local reference ledger
			// left to mutate. Treat every origin named by the immutable manifest
			// as locally empty so the authority/pack cleanup below can retire it.
			// Do not absorb malformed or unreadable repositories: only a path
			// whose absence is independently confirmed has this meaning.
			if errors.Is(err, os.ErrNotExist) {
				if _, statErr := os.Stat(path); errors.Is(statErr, os.ErrNotExist) {
					for _, encodedOrigin := range filesystemOrigins[config.Source] {
						emptyFilesystemOrigins[encodedOrigin] = true
					}
					continue
				} else if statErr != nil {
					return fmt.Errorf("stating canceled publication repository %q: %w", config.Source, statErr)
				}
			}
			return err
		}
		for _, encodedOrigin := range filesystemOrigins[config.Source] {
			if !canceled {
				break
			}
			origin := ttcsnapshot.SnapshotID(encodedOrigin)
			provider, volatile, providerErr := p.authority.SnapshotProvider(encodedOrigin)
			if errors.Is(providerErr, os.ErrNotExist) {
				// Abandoned or retired, the origin has no handoff left to
				// cancel. Failing here, a publication that named a dead
				// origin could never be canceled: its branch could neither
				// start nor be removed, nor its node stop.
				continue
			}
			if providerErr != nil {
				repository.Close()
				return providerErr
			}
			if volatile && provider.NodeID == p.nodeID {
				cancel, rollForward, err := p.canceledOriginHandoff(intent, origin)
				if err != nil {
					repository.Close()
					return err
				}
				if !cancel {
					keptHandoffs[encodedOrigin] = true
					if rollForward {
						defer p.rollForwardRepositoryOrigin(path, ttcvolume.CopyMode(config.CopyMode), origin)
					}
					continue
				}
				if err := repository.CancelOriginHandoff(origin); err != nil {
					repository.Close()
					return fmt.Errorf("canceling filesystem origin %d handoff: %w", origin, err)
				}
			}
		}
		removeErr := repository.RemoveBranch(repositoryPhysicalBranch(config, intent.FilesystemBranch))
		if errors.Is(removeErr, os.ErrNotExist) {
			removeErr = nil
		}
		gcErr := repository.GarbageCollect()
		for _, encodedOrigin := range filesystemOrigins[config.Source] {
			empty, emptyErr := repository.OriginEmpty(ttcsnapshot.SnapshotID(encodedOrigin))
			if emptyErr != nil {
				closeErr := repository.Close()
				return errors.Join(emptyErr, closeErr)
			}
			emptyFilesystemOrigins[encodedOrigin] = empty
		}
		closeErr := repository.Close()
		if removeErr != nil || gcErr != nil || closeErr != nil {
			return errors.Join(removeErr, gcErr, closeErr)
		}
	}
	// The capture's branch took a working origin of its own, which no
	// repository holds now.
	p.peers.requestOriginReconcile()
	for encodedOrigin, empty := range emptyFilesystemOrigins {
		if !canceled {
			break
		}
		if keptHandoffs[encodedOrigin] {
			continue
		}
		provider, volatile, err := p.authority.SnapshotProvider(encodedOrigin)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !volatile || provider.NodeID != p.nodeID {
			continue
		}
		if p.graphShared != nil {
			busy, err := p.graphShared.DiscardHandoff(ttcsnapshot.SnapshotID(encodedOrigin))
			if err != nil || busy {
				return errors.Join(err, func() error {
					if busy {
						return fmt.Errorf("filesystem origin %d handoff pack is busy", encodedOrigin)
					}
					return nil
				}())
			}
		}
		if empty {
			if err := p.authority.AbandonSnapshotOrigin(p.nodeID, p.incarnation, encodedOrigin); err != nil {
				return fmt.Errorf("abandoning empty filesystem origin %d: %w", encodedOrigin, err)
			}
		}
	}
	if canceled && haveManifest && published.MemorySnapshot != 0 && p.graph != nil && p.graphShared != nil {
		snapshot := ttcsnapshot.SnapshotID(published.MemorySnapshot)
		provider, volatile, err := p.authority.SnapshotProvider(published.MemorySnapshot)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		cancel := err == nil && volatile && provider.NodeID == p.nodeID
		if cancel {
			var rollForward bool
			if cancel, rollForward, err = p.canceledOriginHandoff(intent, snapshot); err != nil {
				return err
			}
			if rollForward {
				p.rollForwardFrozenOrigin(snapshot)
			}
		}
		if cancel {
			if err := p.graph.UnfreezeSnapshotLedger(snapshot); err != nil {
				return fmt.Errorf("canceling memory origin %d handoff: %w", snapshot, err)
			}
			busy, err := p.graphShared.DiscardHandoff(snapshot)
			if err != nil || busy {
				return errors.Join(err, func() error {
					if busy {
						return fmt.Errorf("memory origin %d handoff pack is busy", snapshot)
					}
					return nil
				}())
			}
		}
	}
	if canceled && haveManifest {
		if err := os.Remove(coldConsolePackPath(manifestPath)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := os.Remove(coldConsoleLogPath(manifestPath)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := os.Remove(manifestPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		// The publication manifest is authoritative; its branch/family
		// directories are only namespace scaffolding. Remove empty scaffolding
		// after cancellation so repeated branch creation does not leave one
		// directory per historical name. Non-empty directories contain another
		// live publication or branch and are retained.
		for _, directory := range []string{filepath.Dir(manifestPath), filepath.Dir(filepath.Dir(manifestPath))} {
			if err := os.Remove(directory); err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTEMPTY) && !errors.Is(err, syscall.EEXIST) {
				return err
			}
		}
	}
	return nil
}

// canceledOriginHandoff says what a canceled publication's cleanup does with
// its handoff of origin, frozen on this node, by the bridge recorded for
// origin. A publication records its bridge before it first contacts the
// shared coordinator. Without one, no coordinator holds anything of the
// handoff, which is canceled. One of the publication's own may have reached
// the coordinator, which then holds the handoff's baseline and its mutations
// as numbered: the handoff goes on as the origin's own, as a roll-forward,
// and the origin becomes shared. Canceled, its next handoff numbered its
// mutations from one again, which the coordinator refused for good, "handoff
// retry does not match mutation 1", and the origin stayed frozen: a fork of a
// branch sharing it waited five minutes, and every command of the family
// behind it. One of another operation's, which froze origin as well, is that
// operation's to finish.
func (p *branchPublisher) canceledOriginHandoff(intent ttcstorage.Intent, origin ttcsnapshot.SnapshotID) (cancel, rollForward bool, err error) {
	cancel, adopt, err := canceledOriginHandoffBridge(p.sharedRoot, intent.PublicationID, origin)
	if err != nil || !adopt {
		return cancel, false, err
	}
	state, err := p.authority.AuthorityStateOf(cluster.AuthorityQuery{
		Transactions: cluster.All[string](), Publications: cluster.All[string](),
	})
	if err != nil {
		return false, false, fmt.Errorf("reading publication bridge authority: %w", err)
	}
	if err := adoptOriginHandoff(p.sharedRoot, origin, state); err != nil {
		return false, false, err
	}
	return false, true, nil
}

// canceledOriginHandoffBridge reports, by the bridge recorded for origin,
// whether the canceled publication publicationID cancels its handoff of
// origin, or adopts it as the origin's own (see canceledOriginHandoff).
func canceledOriginHandoffBridge(sharedRoot, publicationID string, origin ttcsnapshot.SnapshotID) (cancel, adopt bool, err error) {
	bridge, found, err := loadSharedPublicationBridgeIntent(sharedRoot, origin)
	if err != nil {
		return false, false, err
	}
	if !found {
		return true, false, nil
	}
	return false, bridge.Kind == sharedPublicationBridgePublication && bridge.PublicationID == publicationID, nil
}

// adoptOriginHandoff records the handoff of origin, which a publication that
// state says has ended began, as the origin's own, which a roll-forward
// completes.
func adoptOriginHandoff(sharedRoot string, origin ttcsnapshot.SnapshotID, state *cluster.AuthorityState) error {
	own := sharedPublicationBridgeIntent{
		Version: sharedPublicationBridgeIntentVersion, Snapshot: uint64(origin),
		Kind: sharedPublicationBridgeOrigin, CreatedAt: time.Now().UTC(),
	}
	if err := persistSharedPublicationBridgeIntentWithAuthority(sharedRoot, own, state); err != nil {
		return fmt.Errorf("adopting snapshot origin %d handoff: %w", origin, err)
	}
	return nil
}

// releasePublishedProviderGraphRoots drops the temporary roots installed for
// remote consumers once the authority routes the origin to its committed shared pack.
// Branch-local roots remain untouched, and targets now resolve the immutable
// data from shared storage, so the provider copy is cache rather than
// authority after this boundary.
func releasePublishedProviderGraphRoots(graph *ttcsnapshot.Store, data *ttcsnapshot.LocalDataStore, snapshot ttcsnapshot.SnapshotID, exactRoots ...[]string) error {
	if graph == nil || snapshot == 0 {
		return nil
	}
	prefix := fmt.Sprintf("remote/%d/", snapshot)
	exact := make(map[string]struct{})
	if len(exactRoots) != 0 {
		for _, name := range exactRoots[0] {
			exact[name] = struct{}{}
		}
	}
	bindings := make(map[string]ttcsnapshot.ObjectID)
	for name, object := range graph.InspectWithoutObjects().Roots {
		_, explicitlySelected := exact[name]
		if !explicitlySelected && !strings.HasPrefix(name, prefix) && !(strings.HasPrefix(name, "bridge/edge/") && object.Snapshot == snapshot) {
			continue
		}
		if object.Snapshot != snapshot {
			return fmt.Errorf("provider root %q selects foreign object %s", name, object)
		}
		bindings[name] = object
	}
	if err := graph.ReleaseRetainedRoots(bindings); err != nil {
		return err
	}
	for {
		collected, err := graph.Collect(4096)
		if err != nil {
			return err
		}
		if collected == 0 {
			break
		}
	}
	if data != nil {
		if _, _, err := data.ReclaimUnreferenced(graph); err != nil {
			return err
		}
	}
	return nil
}

// publishGraphDependencies makes every older origin reached directly by an
// immutable origin durable before the parent can become a durable root. The
// graph is a DAG, so recursively publishing children first makes lookup
// independent of ancestry depth without putting page/file identities in
// the authority. Remote owners perform their own recursive publication through the
// authenticated provider endpoint.
func (p *branchPublisher) publishGraphDependencies(ctx context.Context, snapshot ttcsnapshot.SnapshotID) error {
	dependencies, err := p.graphDependencies(snapshot)
	if err != nil {
		return err
	}
	for _, dependency := range dependencies {
		if err := p.ensureGraphOriginShared(ctx, dependency); err != nil {
			return fmt.Errorf("publishing backing snapshot origin %d for origin %d: %w", dependency, snapshot, err)
		}
	}
	return nil
}

// requireGraphDependenciesShared checks, publishing none, that every older
// origin snapshot reaches directly is shared. Its caller holds the snapshot
// handoff gate alone, which an origin's publication takes itself.
func (p *branchPublisher) requireGraphDependenciesShared(snapshot ttcsnapshot.SnapshotID) error {
	dependencies, err := p.graphDependencies(snapshot)
	if err != nil {
		return err
	}
	for _, dependency := range dependencies {
		_, volatile, err := p.authority.SnapshotProvider(uint64(dependency))
		if err != nil {
			return err
		}
		if volatile {
			return fmt.Errorf("backing snapshot origin %d for origin %d is not shared yet", dependency, snapshot)
		}
		if err := p.graphShared.CheckManifest(dependency); err != nil {
			return fmt.Errorf("backing snapshot origin %d for origin %d has shared authority without a manifest: %w", dependency, snapshot, err)
		}
	}
	return nil
}

// graphDependencies returns, in order, the older origins that snapshot's
// objects reach directly: none for a shared origin whose provider metadata a
// concurrent publication has reclaimed.
func (p *branchPublisher) graphDependencies(snapshot ttcsnapshot.SnapshotID) ([]ttcsnapshot.SnapshotID, error) {
	if p == nil || p.graph == nil || p.authority == nil || p.graphShared == nil || snapshot == 0 {
		return nil, errors.New("distributed graph dependency publication is unavailable")
	}
	objects, err := p.graph.SnapshotObjects(snapshot)
	if err != nil {
		// A concurrent idempotent publisher may have completed and reclaimed the
		// provider metadata after the initial authority read.
		if _, volatile, authorityErr := p.authority.SnapshotProvider(uint64(snapshot)); authorityErr == nil && !volatile {
			return nil, p.graphShared.CheckManifest(snapshot)
		}
		return nil, err
	}
	dependencies := make(map[ttcsnapshot.SnapshotID]struct{})
	for _, object := range objects {
		seen := make(map[ttcsnapshot.ObjectID]struct{})
		for object.Deferred {
			if object.SourceObject.IsZero() {
				return nil, fmt.Errorf("deferred object %s has no source identity", object.ID)
			}
			if _, duplicate := seen[object.SourceObject]; duplicate {
				return nil, fmt.Errorf("deferred object %s has a source cycle through %s", object.ID, object.SourceObject)
			}
			seen[object.SourceObject] = struct{}{}
			if local, ok := p.graph.Object(object.SourceObject); ok {
				object = local
				continue
			}
			shared, sharedErr := p.graphShared.Object(object.SourceObject)
			if sharedErr != nil {
				return nil, fmt.Errorf("resolving deferred source %s for object %s: %w", object.SourceObject, object.ID, sharedErr)
			}
			object = shared
		}
		for _, edge := range object.Children {
			if edge.Child.Snapshot != snapshot {
				dependencies[edge.Child.Snapshot] = struct{}{}
			}
		}
	}
	ordered := make([]ttcsnapshot.SnapshotID, 0, len(dependencies))
	for dependency := range dependencies {
		ordered = append(ordered, dependency)
	}
	sort.Slice(ordered, func(i, j int) bool { return ordered[i] < ordered[j] })
	return ordered, nil
}

func (p *branchPublisher) ensureGraphOriginShared(ctx context.Context, snapshot ttcsnapshot.SnapshotID) error {
	provider, volatile, err := p.authority.SnapshotProvider(uint64(snapshot))
	if err != nil {
		return err
	}
	if !volatile {
		if err := p.graphShared.CheckManifest(snapshot); err != nil {
			return fmt.Errorf("snapshot origin %d has shared authority without a manifest: %w", snapshot, err)
		}
		return nil
	}
	if provider.NodeID == p.nodeID {
		return p.publishVolatileGraphOrigin(ctx, snapshot)
	}
	if p.peers == nil {
		return fmt.Errorf("snapshot origin %d belongs to remote node %q but peer routing is unavailable", snapshot, provider.NodeID)
	}
	peer, err := p.peers.peer(provider.NodeID, false)
	if err != nil {
		return err
	}
	if err := peer.PublishSnapshot(ctx, uint64(snapshot)); err != nil {
		return fmt.Errorf("requesting publication from node %q: %w", provider.NodeID, err)
	}
	if _, volatile, err := p.authority.SnapshotProvider(uint64(snapshot)); err != nil {
		return err
	} else if volatile {
		return fmt.Errorf("node %q returned before snapshot origin %d became shared", provider.NodeID, snapshot)
	}
	if err := p.graphShared.CheckManifest(snapshot); err != nil {
		return fmt.Errorf("opening remotely published snapshot origin %d: %w", snapshot, err)
	}
	return nil
}

func (p *branchPublisher) publishVolatileGraphOrigin(ctx context.Context, snapshot ttcsnapshot.SnapshotID) (retErr error) {
	if p == nil || snapshot == 0 || p.graph == nil || p.graphData == nil || p.graphShared == nil ||
		p.authority == nil || p.sharedRefs == nil || p.peers == nil {
		return errors.New("distributed graph publication is unavailable")
	}
	provider, volatile, err := p.authority.SnapshotProvider(uint64(snapshot))
	if err != nil {
		return err
	}
	if !volatile {
		if err := p.graphShared.CheckManifest(snapshot); err != nil {
			return fmt.Errorf("snapshot origin %d has neither volatile nor shared authority: %w", snapshot, err)
		}
		return nil
	}
	if provider.NodeID != p.nodeID {
		return fmt.Errorf("snapshot origin %d belongs to node %q, not %q", snapshot, provider.NodeID, p.nodeID)
	}
	// Do not hold an origin lock while recursively publishing dependencies: a
	// bounded lock stripe may legitimately be shared by parent and child.
	if err := p.publishGraphDependencies(ctx, snapshot); err != nil {
		return err
	}
	unlock, err := p.peers.lockSnapshotOriginContext(ctx, snapshot)
	if err != nil {
		return err
	}
	defer unlock()
	provider, volatile, err = p.authority.SnapshotProvider(uint64(snapshot))
	if err != nil {
		return err
	}
	if !volatile {
		if err := p.graphShared.CheckManifest(snapshot); err != nil {
			return fmt.Errorf("snapshot origin %d has shared authority without a manifest: %w", snapshot, err)
		}
		return nil
	}
	if provider.NodeID != p.nodeID {
		return fmt.Errorf("snapshot origin %d provider changed to node %q", snapshot, provider.NodeID)
	}
	record, ok := p.graph.Snapshot(snapshot)
	if !ok || record.State != ttcsnapshot.SnapshotSealedVolatile {
		return fmt.Errorf("snapshot origin %d is not locally sealed for publication", snapshot)
	}
	if err := p.graphShared.PublishHandoff(ctx, p.graph, snapshot, p.graphData); err != nil {
		return fmt.Errorf("publishing snapshot origin %d: %w", snapshot, err)
	}

	finishHandoff, err := p.peers.beginFinalSnapshotSwitchContext(ctx)
	if err != nil {
		return err
	}
	defer finishHandoff()
	ledgerFrozen := false
	defer func() {
		if retErr != nil && ledgerFrozen {
			p.rollForwardFrozenOrigin(snapshot)
		}
	}()
	if err := p.graph.FreezeSnapshotLedgerHandoff(snapshot); err != nil {
		return err
	}
	ledgerFrozen = true
	changes, _, frozen, err := p.graph.SnapshotLedgerHandoffChanges(snapshot, 0)
	if err != nil {
		return err
	}
	if !frozen {
		return fmt.Errorf("snapshot origin %d reference handoff did not freeze", snapshot)
	}
	bridgeIntent := sharedPublicationBridgeIntent{Kind: sharedPublicationBridgeOrigin}
	if err := retryGraphReferenceMutation(func(context.Context) error {
		return p.publishSharedReferenceLedger(snapshot, changes, bridgeIntent)
	}); err != nil {
		return fmt.Errorf("transferring snapshot origin %d reference authority: %w", snapshot, err)
	}
	references, _ := p.graph.OriginReferences(snapshot)
	if err := p.keepProviderReferences(snapshot, "", references); err != nil {
		return err
	}
	if err := p.authority.PublishSnapshotOrigin(p.nodeID, p.incarnation, uint64(snapshot)); err != nil {
		return fmt.Errorf("publishing snapshot origin %d authority: %w", snapshot, err)
	}
	if err := p.graph.MarkShared(snapshot); err != nil {
		return err
	}
	if err := p.graph.UnfreezeSnapshotLedger(snapshot); err != nil {
		return err
	}
	ledgerFrozen = false
	if err := retryGraphReferenceMutation(func(context.Context) error {
		return p.releaseSharedPublicationBridge(snapshot)
	}); err != nil {
		return fmt.Errorf("releasing snapshot origin %d publication bridge: %w", snapshot, err)
	}
	return releasePublishedProviderGraphRoots(p.graph, p.graphData, snapshot)
}

// BeginCompletion takes, for Complete, the snapshot handoff gate: the final
// provider-to-shared ledger switch freezes reference changes, which live and
// dehydration captures, creating new DAG edges to these immutable origins,
// must not make meanwhile. Slow pack construction happened before and does not
// hold the gate. The queue takes it before its own lock: a capture keeps the
// gate while it waits for the lifecycle lock, whose holder may wait for the
// queue, as a removal canceling the branch's publications does; and that
// removal waits, holding the lifecycle lock, for the attempt waiting for the
// gate, which so gives up once abandon reports the publication canceled.
func (p *branchPublisher) BeginCompletion(abandon func() bool) (func(), bool) {
	if p.authority == nil {
		return func() {}, true
	}
	return p.peers.beginFinalSnapshotSwitchUnless(abandon)
}

// rollForwardFrozenOrigin completes, in the background, the handoff of
// snapshot, whose reference ledger a failed or interrupted handoff left
// frozen, retrying until it completes. The handoff cannot be canceled: its
// pack's manifest, which no retry replaces, holds the baseline that its
// recorded mutations follow, and a new handoff would freeze another. At most
// one roll-forward runs for an origin.
func (p *branchPublisher) rollForwardFrozenOrigin(snapshot ttcsnapshot.SnapshotID) {
	if p == nil || p.peers == nil || p.graph == nil || snapshot == 0 {
		return
	}
	if _, running := p.peers.rollingForward.LoadOrStore(snapshot, struct{}{}); running {
		return
	}
	go func() {
		defer p.peers.rollingForward.Delete(snapshot)
		for delay := time.Second; p.graph.SnapshotLedgerFrozen(snapshot); delay = min(2*delay, 30*time.Second) {
			err := p.resumeFrozenGraphOrigin(context.Background(), snapshot)
			if err == nil || errors.Is(err, errFrozenOriginOwned) {
				return
			}
			fmt.Fprintf(os.Stderr, "ttcd: completing the frozen handoff of snapshot origin %d: %v\n", snapshot, err)
			time.Sleep(delay)
		}
	}()
}

// errFrozenOriginOwned reports a frozen origin whose handoff belongs to a
// branch publication, which the publication queue resumes.
var errFrozenOriginOwned = errors.New("snapshot origin handoff belongs to a branch publication")

// resumeFrozenGraphOrigin rolls forward the handoff of snapshot, an origin of
// this node's that a crash left frozen at its final barrier. The shared
// coordinator may already hold the handoff's baseline, so the handoff cannot be
// canceled; and until it completes, the freeze refuses every new reference to
// the origin, as a fork or a graph handoff's capture makes. Every step is
// idempotent, and one that fails leaves the freeze for the next attempt.
func (p *branchPublisher) resumeFrozenGraphOrigin(ctx context.Context, snapshot ttcsnapshot.SnapshotID) error {
	if p == nil || snapshot == 0 || p.graph == nil || p.graphShared == nil || p.authority == nil ||
		p.sharedRefs == nil || p.peers == nil {
		return errors.New("distributed graph publication is unavailable")
	}
	unlock := p.peers.lockSnapshotOrigin(snapshot)
	defer unlock()
	if !p.graph.SnapshotLedgerFrozen(snapshot) {
		return nil
	}
	// Only the exact retry of the operation that recorded a bridge may reuse
	// it. Without one recorded yet, the handoff proceeds as the origin's own.
	bridgeIntent, found, err := loadSharedPublicationBridgeIntent(p.sharedRoot, snapshot)
	if err != nil {
		return err
	}
	if !found {
		bridgeIntent = sharedPublicationBridgeIntent{Kind: sharedPublicationBridgeOrigin}
	} else if bridgeIntent.Kind == sharedPublicationBridgePublication {
		return errFrozenOriginOwned
	}
	provider, volatile, err := p.authority.SnapshotProvider(uint64(snapshot))
	if errors.Is(err, os.ErrNotExist) {
		// The origin was abandoned or retired: no handoff of it completes, and
		// no shared ledger counts its references any more.
		return p.graph.UnfreezeSnapshotLedger(snapshot)
	}
	if err != nil {
		return err
	}
	if volatile && provider.NodeID != p.nodeID {
		return fmt.Errorf("snapshot origin %d is frozen here but provided by node %q", snapshot, provider.NodeID)
	}
	if err := p.graphShared.CheckManifest(snapshot); err != nil {
		return fmt.Errorf("reading frozen snapshot origin %d manifest: %w", snapshot, err)
	}
	finishHandoff := p.peers.beginFinalSnapshotSwitch()
	defer finishHandoff()
	if volatile {
		changes, _, frozen, err := p.graph.SnapshotLedgerHandoffChanges(snapshot, 0)
		if err != nil {
			return err
		}
		if !frozen {
			return fmt.Errorf("snapshot origin %d reference handoff did not freeze", snapshot)
		}
		if err := retryGraphReferenceMutation(func(context.Context) error {
			return p.publishSharedReferenceLedger(snapshot, changes, bridgeIntent)
		}); err != nil {
			return fmt.Errorf("transferring snapshot origin %d reference authority: %w", snapshot, err)
		}
		references, _ := p.graph.OriginReferences(snapshot)
		if err := p.keepProviderReferences(snapshot, "", references); err != nil {
			return err
		}
		if err := p.authority.PublishSnapshotOrigin(p.nodeID, p.incarnation, uint64(snapshot)); err != nil {
			return fmt.Errorf("publishing snapshot origin %d authority: %w", snapshot, err)
		}
	}
	if record, ok := p.graph.Snapshot(snapshot); ok && record.State == ttcsnapshot.SnapshotSealedVolatile {
		if err := p.graph.MarkShared(snapshot); err != nil {
			return err
		}
	}
	if err := p.graph.UnfreezeSnapshotLedger(snapshot); err != nil {
		return err
	}
	// A graph handoff's bridge lasts until its transaction ends, when the
	// shared coordinator releases it. The origin's own ends here.
	if bridgeIntent.Kind == sharedPublicationBridgeOrigin {
		if err := retryGraphReferenceMutation(func(context.Context) error {
			return p.releaseSharedPublicationBridge(snapshot)
		}); err != nil {
			return fmt.Errorf("releasing snapshot origin %d publication bridge: %w", snapshot, err)
		}
	}
	return releasePublishedProviderGraphRoots(p.graph, p.graphData, snapshot)
}

func (p *branchPublisher) Complete(intent ttcstorage.Intent, result ttcstorage.Result) error {
	store := ttcbundle.Store{Root: p.sharedRoot, ActiveRoot: p.localRoot}
	info, err := store.LoadContainer(intent.Container)
	if err != nil {
		return err
	}
	lifecycle := "exited"
	if intent.Kind == "dehydrate" {
		lifecycle = "dehydrated"
	}
	if p.authority != nil {
		family, authorityBranch := publicationAuthorityIdentity(info, intent)
		bridgeIntent := sharedPublicationBridgeIntent{
			Kind: sharedPublicationBridgePublication, Family: family, Branch: authorityBranch, PublicationID: intent.PublicationID,
		}
		branch, branchErr := persistentBranchInfo(info, intent.Branch)
		if branchErr != nil {
			return branchErr
		}
		manifest, err := readColdBranchManifest(result.Manifest)
		if err != nil {
			return fmt.Errorf("reading committed cold manifest: %w", err)
		}
		var handoffOrigins []uint64
		if intent.Kind == "dehydrate" && branch.SnapshotID != 0 && len(branch.MemoryRoots) != 0 {
			snapshot := ttcsnapshot.SnapshotID(branch.SnapshotID)
			// Publish made them shared, without the gate this holds.
			if err := p.requireGraphDependenciesShared(snapshot); err != nil {
				return fmt.Errorf("durable memory dependencies of snapshot origin %d: %w", branch.SnapshotID, err)
			}
			_, volatile, err := p.authority.SnapshotProvider(branch.SnapshotID)
			if err != nil {
				return err
			}
			if volatile {
				if p.graph == nil {
					return errors.New("snapshot graph is unavailable for shared reference handoff")
				}
				if err := p.graph.FreezeSnapshotLedgerHandoff(snapshot); err != nil {
					return fmt.Errorf("freezing snapshot origin %d reference handoff: %w", branch.SnapshotID, err)
				}
				changes, _, frozen, err := p.graph.SnapshotLedgerHandoffChanges(snapshot, 0)
				if err != nil {
					return fmt.Errorf("reading snapshot origin %d reference catch-up: %w", branch.SnapshotID, err)
				}
				if !frozen {
					return fmt.Errorf("snapshot origin %d reference handoff is not frozen", branch.SnapshotID)
				}
				if err := p.publishSharedReferenceLedger(snapshot, changes, bridgeIntent); err != nil {
					return fmt.Errorf("transferring snapshot origin %d reference authority: %w", branch.SnapshotID, err)
				}
				references, _ := p.graph.OriginReferences(snapshot)
				if err := p.keepProviderReferences(snapshot, "", references); err != nil {
					return err
				}
				handoffOrigins = append(handoffOrigins, branch.SnapshotID)
			}
		}
		spec, err := store.LoadSpecOf(info)
		if err != nil {
			return err
		}
		configs, err := specutils.TTCVolumeRepositories(spec)
		if err != nil {
			return err
		}
		configBySource := make(map[string]specutils.TTCVolumeRepository, len(configs))
		for _, config := range configs {
			configBySource[config.Source] = config
		}
		for _, filesystem := range manifest.Filesystems {
			config, ok := configBySource[filesystem.Root.Source]
			if !ok {
				return fmt.Errorf("published filesystem source %q is absent from the container spec", filesystem.Root.Source)
			}
			repository, err := ttcvolume.OpenRepository(config.Path, ttcvolume.CopyMode(config.CopyMode))
			if err != nil {
				return err
			}
			for _, encodedOrigin := range filesystem.Origins {
				origin := ttcsnapshot.SnapshotID(encodedOrigin)
				if err := p.graphShared.CheckManifest(origin); err != nil {
					repository.Close()
					return fmt.Errorf("validating filesystem snapshot origin %d: %w", origin, err)
				}
				_, volatile, err := p.authority.SnapshotProvider(encodedOrigin)
				if err != nil {
					repository.Close()
					return err
				}
				if volatile {
					changes, err := repository.FreezeOriginHandoff(origin)
					if err != nil {
						repository.Close()
						return fmt.Errorf("freezing filesystem snapshot origin %d: %w", origin, err)
					}
					if err := p.publishSharedReferenceLedger(origin, changes, bridgeIntent); err != nil {
						repository.Close()
						return fmt.Errorf("transferring filesystem snapshot origin %d reference authority: %w", origin, err)
					}
					references, _ := repository.OriginReferences(origin)
					if err := p.keepProviderReferences(origin, repository.Path(), references); err != nil {
						repository.Close()
						return err
					}
					handoffOrigins = append(handoffOrigins, encodedOrigin)
				}
			}
			if err := repository.Close(); err != nil {
				return err
			}
		}
		relativeManifest, err := filepath.Rel(p.sharedRoot, result.Manifest)
		if err != nil || filepath.IsAbs(relativeManifest) || strings.HasPrefix(relativeManifest, ".."+string(filepath.Separator)) {
			return fmt.Errorf("cold manifest %q is outside shared root", result.Manifest)
		}
		roots := cluster.DurableRoots{FilesystemRoot: relativeManifest}
		if intent.Kind == "dehydrate" {
			if branch.SnapshotID == 0 || len(branch.MemoryRoots) == 0 {
				return errors.New("new-format dehydration branch lacks graph-native snapshot identity")
			}
			// Snapshot identity, not a runtime checksum, is the protocol root.
			roots.MemorySnapshot = branch.SnapshotID
		}
		// This single authority command is the irreversible publication boundary. It
		// installs branch roots, releases placement, and changes every prepared
		// origin from provider-owned to shared together. Cancellation before it
		// reverses every handoff; cancellation after it is a no-op.
		if _, err := p.authority.CommitPublication(family, authorityBranch, intent.PublicationID, roots, p.nodeID, p.incarnation, handoffOrigins); err != nil {
			return fmt.Errorf("committing publication roots in the authority: %w", err)
		}
		for _, encodedOrigin := range handoffOrigins {
			if err := p.releaseSharedPublicationBridge(ttcsnapshot.SnapshotID(encodedOrigin)); err != nil {
				return fmt.Errorf("releasing publication bridge for snapshot origin %d: %w", encodedOrigin, err)
			}
		}
		if intent.Kind == "dehydrate" && branch.SnapshotID != 0 && p.graph != nil {
			snapshot := ttcsnapshot.SnapshotID(branch.SnapshotID)
			if err := p.graph.MarkShared(snapshot); err != nil {
				return fmt.Errorf("marking snapshot origin %d shared: %w", branch.SnapshotID, err)
			}
			if err := p.graph.UnfreezeSnapshotLedger(snapshot); err != nil {
				return fmt.Errorf("consuming snapshot origin %d reference handoff: %w", branch.SnapshotID, err)
			}
			if err := releasePublishedProviderGraphRoots(p.graph, p.graphData, snapshot, branchGraphRootNames(branch)); err != nil {
				return fmt.Errorf("releasing volatile provider roots for snapshot origin %d: %w", branch.SnapshotID, err)
			}
		}
		for _, filesystem := range manifest.Filesystems {
			config := configBySource[filesystem.Root.Source]
			repository, err := ttcvolume.OpenRepository(config.Path, ttcvolume.CopyMode(config.CopyMode))
			if err != nil {
				// CommitPublication already moved these origins to shared
				// authority. If the provider's disposable active tier was lost
				// after that irreversible boundary, its local handoff ledger is
				// gone as well and completion is already satisfied locally.
				if errors.Is(err, os.ErrNotExist) {
					if _, statErr := os.Stat(config.Path); errors.Is(statErr, os.ErrNotExist) {
						continue
					} else if statErr != nil {
						return fmt.Errorf("stating published filesystem source %q: %w", filesystem.Root.Source, statErr)
					}
				}
				return err
			}
			for _, encodedOrigin := range filesystem.Origins {
				if err := repository.CompleteOriginHandoff(ttcsnapshot.SnapshotID(encodedOrigin)); err != nil {
					repository.Close()
					return fmt.Errorf("completing filesystem snapshot origin %d handoff: %w", encodedOrigin, err)
				}
			}
			// The publication keeps what the branch reaches of an image its
			// repository expands: a catalog claim no longer need.
			if err := repository.MarkBranchPublished(repositoryPhysicalBranch(config, intent.FilesystemBranch)); err != nil {
				repository.Close()
				return fmt.Errorf("recording the publication of filesystem source %q: %w", filesystem.Root.Source, err)
			}
			if err := repository.Close(); err != nil {
				return err
			}
		}
	} else if p.nodeID != "" {
		if p.placements == nil {
			return errors.New("placement authority is unavailable")
		}
		if err := p.releasePublishedPlacement(p.placements, info.ID, intent.Branch); err != nil {
			return err
		}
	}
	// Publish branch-visible durability only after the placement is unplaced.
	// Thus wait --condition=durable cannot return during the narrow interval in
	// which a cold branch is still routed to a dead runtime incarnation.
	if err := store.CompleteBranchPublication(intent.Container, intent.Branch, intent.PublicationID, result.Manifest, lifecycle, true); err != nil {
		return err
	}
	if intent.Kind != "dehydrate" {
		p.recordStorageEvent(intent, "shared", "", result.Manifest)
		return nil
	}
	info, err = store.LoadContainer(intent.Container)
	if err != nil {
		return err
	}
	// The branch holds the publication under the name a rename since gave
	// it, as its completion found it.
	index := ttcbundle.PublishingBranch(info.Branches, intent.Branch, intent.PublicationID)
	if index < 0 {
		return fmt.Errorf("branch %q does not exist", intent.Branch)
	}
	branch := info.Branches[index]
	transactionID := transactionIDForBranch(info, branch)
	if transactionID == "" {
		p.recordStorageEvent(intent, "shared", "", result.Manifest)
		return nil
	}
	if p.transactions == nil {
		return errors.New("transaction authority is unavailable")
	}
	if err := advanceDehydratedFork(p.transactions, transactionID); err != nil {
		return err
	}
	p.recordStorageEvent(intent, "shared", "", result.Manifest)
	return nil
}

// advanceDehydratedFork makes independent transactionID, the distributed fork
// that made a branch whose dehydration a publication has made durable: the
// branch needs the fork's source no longer. The authority retires only a
// terminal transaction whose target holds no placement, and a branch forked
// in the target's container since names the container's transaction: one
// retired needs nothing. Its lookup failed every completion of the branch's
// publications, "file does not exist", and left the branch's record in error.
func advanceDehydratedFork(transactions cluster.TransactionCatalog, transactionID string) error {
	tx, err := transactions.Load(transactionID)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	switch tx.State {
	case cluster.TransactionPublished, cluster.TransactionDraining:
		_, err = transactions.Advance(transactionID, tx.Revision, cluster.TransactionIndependent, "", time.Now())
		return err
	case cluster.TransactionIndependent:
		return nil
	default:
		return fmt.Errorf("distributed fork transaction %q is %s", transactionID, tx.State)
	}
}

func (p *branchPublisher) publishSharedReferenceLedger(snapshot ttcsnapshot.SnapshotID, changes []ttcsnapshot.SnapshotReferenceMutation, intent sharedPublicationBridgeIntent) error {
	if p == nil || p.authority == nil || p.graphShared == nil || snapshot == 0 {
		return errors.New("shared reference publication is unavailable")
	}
	intent.Version = sharedPublicationBridgeIntentVersion
	intent.Snapshot = uint64(snapshot)
	if intent.CreatedAt.IsZero() {
		intent.CreatedAt = time.Now().UTC()
	}
	state, err := p.authority.AuthorityStateOf(cluster.AuthorityQuery{
		Transactions: cluster.All[string](), Publications: cluster.All[string](),
	})
	if err != nil {
		return fmt.Errorf("reading publication bridge authority: %w", err)
	}
	if err := persistSharedPublicationBridgeIntentWithAuthority(p.sharedRoot, intent, state); err != nil {
		return fmt.Errorf("persisting publication bridge intent: %w", err)
	}
	lease, err := p.sharedCoordinatorLease()
	if err != nil {
		return err
	}
	var importOrigin func(context.Context, uint64) error
	var retainBridge func(context.Context, uint64, string, string, string) error
	var applyHandoff func(context.Context, uint64, uint64, []cluster.SharedReferenceMutation) error
	var flushOrigin func(context.Context, uint64) error
	if lease.NodeID == p.nodeID && lease.Incarnation == p.incarnation {
		importOrigin = func(ctx context.Context, snapshot uint64) error {
			return p.sharedRefs.ImportSharedSnapshot(ctx, p.nodeID, snapshot)
		}
		retainBridge = func(_ context.Context, _ uint64, operation, name, object string) error {
			parsed, err := ttcsnapshot.ParseObjectID(object)
			if err != nil {
				return err
			}
			return p.sharedRefs.mutateReference(operation, name, parsed, true)
		}
		applyHandoff = func(ctx context.Context, snapshot, from uint64, mutations []cluster.SharedReferenceMutation) error {
			return p.sharedRefs.ApplySharedSnapshotHandoff(ctx, p.nodeID, snapshot, from, mutations)
		}
		flushOrigin = func(ctx context.Context, snapshot uint64) error {
			return p.sharedRefs.FlushSharedSnapshot(ctx, p.nodeID, snapshot)
		}
	} else {
		if p.peers == nil {
			return errors.New("cluster peer routing is unavailable")
		}
		peer, err := p.peers.peer(lease.NodeID, false)
		if err != nil {
			return err
		}
		importOrigin = peer.ImportSharedSnapshot
		retainBridge = func(ctx context.Context, snapshot uint64, operation, name, object string) error {
			return peer.ApplySharedSnapshotReference(ctx, snapshot, operation, name, object, true)
		}
		applyHandoff = peer.ApplySharedSnapshotHandoff
		flushOrigin = peer.FlushSharedSnapshot
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := importOrigin(ctx, uint64(snapshot)); err != nil {
		return err
	}
	// The pack baseline may contain roots that disappear while bulk data is
	// being written (for example when a stopped branch releases its runtime
	// roots). Pin those roots under publication-owned names before replaying the
	// handoff delta. Otherwise the last provider-root release can put an object
	// into the irreversible reclaiming state immediately before the authority publishes
	// the equivalent cold branch root. Authority reconciliation retains the
	// final cold roots before releasing these bridge roots after the atomic
	// provider-to-shared transition.
	bridges, err := p.publicationBridges(snapshot)
	if err != nil {
		return fmt.Errorf("reading publication bridge roots: %w", err)
	}
	for _, bridge := range bridges {
		if err := retainBridge(ctx, uint64(snapshot), bridge.RetainOperation, bridge.Name, bridge.Object.String()); err != nil {
			return fmt.Errorf("retaining publication bridge %q: %w", bridge.Name, err)
		}
	}
	// A mutation includes stable string identities and is substantially larger
	// than an ObjectID. Keep batches below both the 8 MiB ledger record bound
	// and the 1 MiB peer control-body bound even for maximum-length names.
	const batchSize = 256
	from := uint64(0)
	for len(changes) != 0 {
		count := min(len(changes), batchSize)
		wire := make([]cluster.SharedReferenceMutation, count)
		for index, mutation := range changes[:count] {
			wire[index] = cluster.SharedReferenceMutation{
				Sequence: mutation.Sequence, Operation: mutation.Operation, Name: mutation.Name,
				Object: mutation.Object.String(), Retain: mutation.Retain,
			}
		}
		if err := applyHandoff(ctx, uint64(snapshot), from, wire); err != nil {
			return err
		}
		from = wire[len(wire)-1].Sequence
		changes = changes[count:]
	}
	return flushOrigin(ctx, uint64(snapshot))
}

// publicationBridges returns the bridges of the roots and pins of
// snapshot's manifest, which it reads in place: copying it, of hundreds of
// thousands of objects, for its few references took 50-70 ms each time.
func (p *branchPublisher) publicationBridges(snapshot ttcsnapshot.SnapshotID) ([]publicationBridgeReference, error) {
	var bridges []publicationBridgeReference
	err := p.graphShared.ViewManifest(snapshot, func(manifest *ttcsnapshot.SnapshotManifest) error {
		bridges = publicationBridgeReferences(snapshot, manifest.References)
		return nil
	})
	return bridges, err
}

type publicationBridgeReference struct {
	RetainOperation  string
	ReleaseOperation string
	Name             string
	Object           ttcsnapshot.ObjectID
}

func publicationBridgeReferences(snapshot ttcsnapshot.SnapshotID, references map[string]ttcsnapshot.ObjectID) []publicationBridgeReference {
	bridges := make([]publicationBridgeReference, 0)
	for name, object := range references {
		if !strings.HasPrefix(name, "root/") && !strings.HasPrefix(name, "pin/") {
			continue
		}
		digest := sha256.Sum256([]byte(name + "\x00" + object.String()))
		bridgeName := fmt.Sprintf("root/publication-bridge/%016x/%x", uint64(snapshot), digest)
		bridges = append(bridges, publicationBridgeReference{
			// Operation crosses the cluster control protocol and therefore uses
			// its bounded opaque-ID alphabet. Name is ledger-local and may retain
			// the hierarchical spelling.
			RetainOperation:  fmt.Sprintf("publication-bridge-retain-%016x-%x", uint64(snapshot), digest),
			ReleaseOperation: fmt.Sprintf("publication-bridge-release-%016x-%x", uint64(snapshot), digest),
			Name:             bridgeName,
			Object:           object,
		})
	}
	sort.Slice(bridges, func(i, j int) bool { return bridges[i].Name < bridges[j].Name })
	return bridges
}

// sharedCoordinatorLease is the lease of the shared reference coordinator.
// With no node holding it, as after the node that held it stopped, another
// node looked for it only a third of the lease on: the branch's publication
// failed meanwhile, and its retries waited longer still, 7 s in all. Its
// node's election tries for it at once, and the lease is looked for a few
// times, a twentieth of a second apart; once this node holds it, until its
// ledger is open.
func (p *branchPublisher) sharedCoordinatorLease() (cluster.SharedGCLease, error) {
	deadline := time.Now().Add(2 * time.Second)
	for {
		lease, err := p.authority.SharedGCLease()
		if err != nil {
			return lease, err
		}
		held := lease.Generation != 0 && time.Now().Before(lease.ExpiresAt)
		ours := lease.NodeID == p.nodeID && lease.Incarnation == p.incarnation
		if held && (!ours || p.sharedRefs.activeFor(lease)) {
			return lease, nil
		}
		if !time.Now().Before(deadline) {
			if held {
				return lease, nil
			}
			return lease, errors.New("shared reference coordinator has no active lease")
		}
		if !held {
			p.sharedRefs.electCoordinator()
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// releaseSharedPublicationBridge removes the temporary provider-to-shared
// roots only after their replacement authority is durable. It is idempotent
// across lost responses and coordinator turnover.
func (p *branchPublisher) releaseSharedPublicationBridge(snapshot ttcsnapshot.SnapshotID) error {
	if p == nil || p.authority == nil || p.graphShared == nil || p.sharedRefs == nil || snapshot == 0 {
		return errors.New("shared publication bridge release is unavailable")
	}
	bridges, err := p.publicationBridges(snapshot)
	if err != nil {
		return fmt.Errorf("reading publication bridge roots: %w", err)
	}
	lease, err := p.sharedCoordinatorLease()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if lease.NodeID == p.nodeID && lease.Incarnation == p.incarnation {
		if err := p.sharedRefs.reconcileAuthoritativeColdReferences(); err != nil {
			return fmt.Errorf("reconciling replacement roots: %w", err)
		}
		for _, bridge := range bridges {
			if err := p.sharedRefs.mutateReference(bridge.ReleaseOperation, bridge.Name, bridge.Object, false); err != nil {
				return fmt.Errorf("releasing publication bridge %q: %w", bridge.Name, err)
			}
		}
	} else {
		if p.peers == nil {
			return errors.New("cluster peer routing is unavailable")
		}
		peer, err := p.peers.peer(lease.NodeID, false)
		if err != nil {
			return err
		}
		for _, bridge := range bridges {
			if err := peer.ApplySharedSnapshotReference(ctx, uint64(snapshot), bridge.ReleaseOperation, bridge.Name, bridge.Object.String(), false); err != nil {
				return fmt.Errorf("releasing publication bridge %q: %w", bridge.Name, err)
			}
		}
	}
	return removeSharedPublicationBridgeIntent(p.sharedRoot, snapshot)
}

func fileSHA256Digest(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	hash := sha256.New()
	_, copyErr := io.Copy(hash, file)
	return "sha256:" + hex.EncodeToString(hash.Sum(nil)), errors.Join(copyErr, file.Close())
}

// releasePublishedPlacement releases runtime ownership after a process-free
// branch has become durable. A daemon that recovered an activated publication
// intent may have a new incarnation. Node admission already proves that the
// previous incarnation of the same node ID has expired, so adopt it before
// releasing the placement. Both transitions are identity-fenced and a
// crash between them is safe to retry from the next incarnation.
func (p *branchPublisher) releasePublishedPlacement(placements cluster.PlacementCatalog, family, branch string) error {
	record, err := placements.Lookup(family, branch)
	switch {
	case errors.Is(err, os.ErrNotExist):
		// Families created before the placement catalog are still valid.
		return nil
	case err != nil:
		return err
	case record.State == cluster.PlacementUnplaced:
		return nil
	case record.OwnerNode != p.nodeID:
		return fmt.Errorf("published branch placement belongs to %s/%s, not local incarnation %s/%s", record.OwnerNode, record.OwnerIncarnation, p.nodeID, p.incarnation)
	}
	if record.OwnerIncarnation != p.incarnation {
		record, err = placements.AdoptOwnerIncarnation(family, branch, p.nodeID, record.OwnerIncarnation, p.incarnation, record.Generation, time.Now())
		if err != nil {
			return fmt.Errorf("adopting recovered publication placement: %w", err)
		}
	}
	if _, err := placements.Unplace(record.FamilyID, record.BranchID, p.nodeID, p.incarnation, record.Generation, time.Now()); err != nil {
		return fmt.Errorf("releasing durable branch placement: %w", err)
	}
	return nil
}

func (p *branchPublisher) Failed(intent ttcstorage.Intent, cause error, retryAt time.Time) error {
	store := ttcbundle.Store{Root: p.sharedRoot, ActiveRoot: p.localRoot}
	err := store.UpdateBranchStorage(intent.Container, intent.Branch, intent.PublicationID, "error", cause.Error(), retryAt)
	if err == nil {
		p.recordStorageEvent(intent, "error", cause.Error(), "")
	}
	return err
}

func (p *branchPublisher) recordStorageEvent(intent ttcstorage.Intent, state, storageError, manifest string) {
	if p.event == nil {
		return
	}
	attributes := map[string]string{"state": state, "publication_id": intent.PublicationID, "kind": intent.Kind}
	if storageError != "" {
		attributes["error"] = storageError
	}
	if manifest != "" {
		attributes["manifest"] = manifest
	}
	p.event(DaemonEvent{Type: "storage", Action: state, Subject: intent.Container + "@" + intent.Branch, Attributes: attributes})
}

func readColdBranchManifest(path string) (coldBranchManifest, error) {
	manifest, _, err := readColdBranchManifestFile(path)
	return manifest, err
}

// readColdBranchManifestFile is readColdBranchManifest, which also reports
// whether the file holds internal mounts of an older build that it leaves out
// (see leaveOutNodeInternalMounts).
func readColdBranchManifestFile(path string) (coldBranchManifest, bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return coldBranchManifest{}, false, err
	}
	var manifest coldBranchManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return coldBranchManifest{}, false, err
	}
	leftOut := leaveOutNodeInternalMounts(&manifest)
	manifest, err = validateColdBranchManifest(path, manifest)
	return manifest, leftOut, err
}

// leaveOutNodeInternalMounts removes from manifest the internal mounts whose
// files are the node's, not TTC's (see ttcbundle.GeneratedInternalMount), and
// reports whether it held any. Older builds published those of a family with
// GPUs, its device mounts: the drivers' files, a gigabyte of NVIDIA's, which
// no reader accepted, so that the publication never completed, and its
// branch could neither start nor be removed. The node that restores the
// branch binds its own.
func leaveOutNodeInternalMounts(manifest *coldBranchManifest) bool {
	kept := manifest.InternalMounts[:0]
	for _, mount := range manifest.InternalMounts {
		if ttcbundle.GeneratedInternalMount(mount.Destination) {
			kept = append(kept, mount)
		}
	}
	leftOut := len(kept) != len(manifest.InternalMounts)
	manifest.InternalMounts = kept
	return leftOut
}

func validateColdBranchManifest(path string, manifest coldBranchManifest) (coldBranchManifest, error) {
	if manifest.Version != 5 {
		return coldBranchManifest{}, fmt.Errorf("cold manifest format %d is unsupported; TTC requires snapshot-graph format 5", manifest.Version)
	}
	if manifest.Container == "" || manifest.Branch == "" || !transactionIDPatternForDaemon(manifest.PublicationID) || (manifest.Kind != "stop" && manifest.Kind != "dehydrate") {
		return coldBranchManifest{}, errors.New("cold manifest has invalid identity or lifecycle metadata")
	}
	if len(manifest.ExecConsoleLogs) == 0 {
		if manifest.ConsolePackSize != 0 {
			return coldBranchManifest{}, errors.New("cold manifest has an unindexed exec console pack")
		}
	} else {
		if manifest.ConsolePackSize == 0 || manifest.ConsolePackSize > math.MaxInt64 {
			return coldBranchManifest{}, errors.New("cold manifest has an invalid exec console pack size")
		}
		seenExec := make(map[string]struct{}, len(manifest.ExecConsoleLogs))
		var end uint64
		for _, descriptor := range manifest.ExecConsoleLogs {
			if !validColdExecID(descriptor.ExecID) || descriptor.Length == 0 || descriptor.Offset != end || descriptor.Offset > manifest.ConsolePackSize || descriptor.Length > manifest.ConsolePackSize-descriptor.Offset {
				return coldBranchManifest{}, fmt.Errorf("cold manifest contains invalid retained output for exec session %q", descriptor.ExecID)
			}
			if _, duplicate := seenExec[descriptor.ExecID]; duplicate {
				return coldBranchManifest{}, fmt.Errorf("cold manifest repeats retained output for exec session %q", descriptor.ExecID)
			}
			seenExec[descriptor.ExecID] = struct{}{}
			end = descriptor.Offset + descriptor.Length
		}
		if end != manifest.ConsolePackSize {
			return coldBranchManifest{}, errors.New("cold manifest does not cover its exec console pack")
		}
		packInfo, err := os.Stat(coldConsolePackPath(path))
		if err != nil {
			return coldBranchManifest{}, fmt.Errorf("opening cold exec console pack: %w", err)
		}
		if packInfo.Size() < 0 || uint64(packInfo.Size()) != manifest.ConsolePackSize {
			return coldBranchManifest{}, fmt.Errorf("cold exec console pack has size %d, want %d", packInfo.Size(), manifest.ConsolePackSize)
		}
	}
	if log := manifest.ConsoleLog; log != nil {
		// Oldest first, as a log's generations are numbered newest first.
		var size uint64
		for i, generation := range log.Generations {
			if generation.Generation < 0 || (i > 0 && generation.Generation >= log.Generations[i-1].Generation) || generation.Size > math.MaxInt64-size {
				return coldBranchManifest{}, errors.New("cold manifest has invalid console log generations")
			}
			size += generation.Size
		}
		if size != 0 {
			logInfo, err := os.Stat(coldConsoleLogPath(path))
			if err != nil {
				return coldBranchManifest{}, fmt.Errorf("opening cold console log: %w", err)
			}
			if uint64(logInfo.Size()) != size {
				return coldBranchManifest{}, fmt.Errorf("cold console log has size %d, want %d", logInfo.Size(), size)
			}
		}
	}
	seenMounts := make(map[string]struct{}, len(manifest.InternalMounts))
	totalMountBytes := 0
	for _, mount := range manifest.InternalMounts {
		destination := filepath.Clean(mount.Destination)
		if destination != mount.Destination || !filepath.IsAbs(destination) || destination == "/" || mount.Mode&^0777 != 0 || len(mount.Contents) > 1<<20 {
			return coldBranchManifest{}, fmt.Errorf("cold manifest contains invalid internal mount %q", mount.Destination)
		}
		if _, duplicate := seenMounts[destination]; duplicate {
			return coldBranchManifest{}, fmt.Errorf("cold manifest repeats internal mount %q", destination)
		}
		seenMounts[destination] = struct{}{}
		totalMountBytes += len(mount.Contents)
		if totalMountBytes > 4<<20 {
			return coldBranchManifest{}, errors.New("cold manifest internal mounts exceed 4 MiB")
		}
	}
	seenSources := make(map[string]struct{}, len(manifest.Filesystems))
	seenOrigins := make(map[uint64]struct{})
	for _, filesystem := range manifest.Filesystems {
		root := filesystem.Root
		if root.Source == "" || root.RepositoryID == "" || root.RestoreID == "" || root.BranchID == "" || root.Root == "" || root.NextInode < 2 {
			return coldBranchManifest{}, errors.New("cold manifest contains an incomplete filesystem root")
		}
		if _, duplicate := seenSources[root.Source]; duplicate {
			return coldBranchManifest{}, fmt.Errorf("cold manifest repeats filesystem source %q", root.Source)
		}
		seenSources[root.Source] = struct{}{}
		if _, err := ttcvolume.NewRemoteSnapshotDescriptor(root.RepositoryID, root.BranchID, root.Root, root.BaseRoot, root.NextInode, root.LogicalBytes); err != nil {
			return coldBranchManifest{}, fmt.Errorf("validating filesystem source %q: %w", root.Source, err)
		}
		for _, origin := range filesystem.Origins {
			if origin == 0 {
				return coldBranchManifest{}, errors.New("cold manifest contains snapshot origin zero")
			}
			if _, duplicate := seenOrigins[origin]; duplicate {
				return coldBranchManifest{}, fmt.Errorf("cold manifest repeats snapshot origin %d", origin)
			}
			seenOrigins[origin] = struct{}{}
		}
	}
	if manifest.Kind == "dehydrate" {
		if manifest.MemorySnapshot == 0 {
			return coldBranchManifest{}, errors.New("dehydration manifest omits graph-native memory snapshot")
		}
		controlRoot, err := ttcsnapshot.ParseObjectID(manifest.ControlRoot)
		if err != nil || controlRoot.Kind != ttcsnapshot.ObjectKindMetadata || uint64(controlRoot.Snapshot) != manifest.MemorySnapshot {
			return coldBranchManifest{}, errors.New("dehydration manifest omits graph-native control state")
		}
	}
	return manifest, nil
}

func coldFilesystemRoots(manifest coldBranchManifest) []cluster.FilesystemRootDescriptor {
	roots := make([]cluster.FilesystemRootDescriptor, len(manifest.Filesystems))
	for index := range manifest.Filesystems {
		roots[index] = manifest.Filesystems[index].Root
	}
	return roots
}

func localGraphCaptureMatches(path string, branch ttcbundle.BranchInfo) bool {
	if branch.SnapshotID == 0 || len(branch.MemoryRoots) == 0 {
		return false
	}
	control, err := os.ReadFile(filepath.Join(path, "control.json"))
	if err != nil {
		return false
	}
	var capture boot.BranchDehydrateInfo
	if err := json.Unmarshal(control, &capture); err != nil {
		return false
	}
	if capture.SnapshotID != branch.SnapshotID || len(capture.MemoryRoots) != len(branch.MemoryRoots) || len(branch.MemoryRootObjects) != len(branch.MemoryRoots) {
		return false
	}
	wanted := make(map[string]string, len(branch.MemoryRoots))
	for index, name := range branch.MemoryRoots {
		wanted[name] = branch.MemoryRootObjects[index]
	}
	for _, root := range capture.MemoryRoots {
		if object, ok := wanted[root.Name]; !ok || object != root.Root {
			return false
		}
		delete(wanted, root.Name)
	}
	return len(wanted) == 0
}

func materializeSharedGraphFilesystem(ctx context.Context, shared *ttcsnapshot.SharedPackStore, snapshot ttcsnapshot.SnapshotID, encodedRoot, destination string) error {
	if shared == nil {
		return errors.New("shared graph snapshot repository is unavailable")
	}
	root, err := ttcsnapshot.ParseObjectID(encodedRoot)
	if err != nil || root.Snapshot != snapshot || root.Kind != ttcsnapshot.ObjectKindMetadata {
		return fmt.Errorf("invalid graph filesystem root %q for snapshot %d", encodedRoot, snapshot)
	}
	manifest, err := shared.Manifest(snapshot)
	if err != nil {
		return err
	}
	objects := make([]ttcsnapshot.Object, len(manifest.Objects))
	for index := range manifest.Objects {
		objects[index] = manifest.Objects[index].Object
	}
	catalog, err := ttcsnapshot.NewImmutableCatalog(objects)
	if err != nil {
		return err
	}
	return ttcsnapshot.MaterializeFilesystemFrom(ctx, catalog, func(ctx context.Context, id ttcsnapshot.ObjectID, expected int64) (io.ReadCloser, error) {
		reader, length, err := shared.Fetch(ctx, id)
		if err != nil {
			return nil, err
		}
		if length != uint64(expected) {
			_ = reader.Close()
			return nil, fmt.Errorf("graph object %s has length %d, want %d", id, length, expected)
		}
		return reader, nil
	}, root, destination)
}

func portableInternalMountsFromColdManifest(manifest coldBranchManifest) []ttcbundle.PortableInternalMount {
	mounts := make([]ttcbundle.PortableInternalMount, len(manifest.InternalMounts))
	for i, mount := range manifest.InternalMounts {
		mounts[i] = ttcbundle.PortableInternalMount{
			Destination: mount.Destination,
			Contents:    append([]byte(nil), mount.Contents...),
			Mode:        os.FileMode(mount.Mode),
		}
	}
	return mounts
}

// validateColdManifestIdentity distinguishes a cold publication transaction
// from the immutable filesystem ancestor that remains after activation.
// RecordBranchActivation clears PublicationID to fence the consumed one-shot
// transaction, but deliberately retains StorageManifest: a later stop/start
// or incremental publication may still use those immutable roots. The
// container and branch identity must always match; only an activated local
// incarnation may refer to the retained manifest without retaining its
// transaction ID.
//
// A branch renamed since the manifest was published is still the
// manifest's, whose name is the old one, while it holds the manifest's
// publication, or, once the authority consumed that, while its record,
// unplaced and shared, names the manifest it was completed with (see
// coldManifestBranch). A fork's record names its source's manifest too, but
// as a local branch, of the source's name, until it publishes its own.
func validateColdManifestIdentity(info ttcbundle.ContainerInfo, branch ttcbundle.BranchInfo, manifest coldBranchManifest) error {
	renamed := manifest.PublicationID != "" && branch.PublicationID == manifest.PublicationID ||
		branch.PublicationID == "" && branch.Unplaced && branch.StorageState == "shared"
	if manifest.Container != info.ID || manifest.Branch != branch.ID && !renamed {
		return fmt.Errorf("cold manifest belongs to %s@%s, branch is %s@%s", manifest.Container, manifest.Branch, info.ID, branch.ID)
	}
	if manifest.PublicationID == branch.PublicationID {
		return nil
	}
	state := normalizeLifecycleState(branch.State)
	if branch.PublicationID == "" && branch.StorageState == "local" &&
		(state == "running" || state == "paused" || state == "exited" || state == "failed" || state == "dead") {
		return nil
	}
	// Explicit stop of a durable dehydrated branch consumes its process
	// snapshot and publication transaction without consuming the immutable
	// filesystem ancestor. Until fresh-start materialization commits, that
	// exited branch correctly remains shared with an empty PublicationID. A
	// publication that failed after its commit, and a stop retired, left the
	// branch in error, which leaves the manifest its ancestor as well: a
	// failure must not make durable data unreachable.
	if branch.PublicationID == "" && (branch.StorageState == "shared" || branch.StorageState == "error") && state == "exited" {
		return nil
	}
	// A claim of a dehydrated branch consumes its publication, and one
	// released before the branch's rehydration completed (see
	// authorityLifecycle) leaves the branch dehydrated and shared, naming
	// none. The manifest is still the branch's own if it holds the branch's
	// process state, its memory snapshot and its control root: the branch's
	// rehydration was refused, "cold manifest publication is ..., branch
	// publication is ...", and it could only be removed.
	if branch.PublicationID == "" && branch.StorageState == "shared" && state == "dehydrated" &&
		branch.SnapshotID != 0 && manifest.MemorySnapshot == branch.SnapshotID && manifest.ControlRoot == branch.ControlRootObject {
		return nil
	}
	return fmt.Errorf("cold manifest publication is %q, branch publication is %q", manifest.PublicationID, branch.PublicationID)
}

func (b *runtimeBackend) installColdInternalMounts(info ttcbundle.ContainerInfo, branch ttcbundle.BranchInfo) error {
	if branch.StorageManifest == "" {
		return nil
	}
	manifest, err := readColdBranchManifest(branch.StorageManifest)
	if err != nil {
		return err
	}
	if err := validateColdManifestIdentity(info, branch, manifest); err != nil {
		return err
	}
	if err := b.containerStore().InstallPortableInternalMountsOf(info, portableInternalMountsFromColdManifest(manifest)); err != nil {
		return fmt.Errorf("materializing portable internal mounts: %w", err)
	}
	return nil
}

func (b *runtimeBackend) installColdExecConsoleLogs(info ttcbundle.ContainerInfo, branch ttcbundle.BranchInfo) error {
	if branch.StorageManifest == "" {
		return nil
	}
	manifest, err := readColdBranchManifest(branch.StorageManifest)
	if err != nil {
		return err
	}
	if err := validateColdManifestIdentity(info, branch, manifest); err != nil {
		return err
	}
	if err := installColdExecConsolePack(b.activeDataRoot(), info, branch.ID, manifest, branch.StorageManifest); err != nil {
		return fmt.Errorf("materializing retained exec output: %w", err)
	}
	return nil
}

// coldCaptureLocal reports whether this node holds branch's current capture,
// which a cold branch's commands read instead of its image in the shared
// store; see ensureLocalColdBranch.
func (b *runtimeBackend) coldCaptureLocal(info ttcbundle.ContainerInfo, branch ttcbundle.BranchInfo) bool {
	localImage := existingMemoryBranchDir(b.activeDataRoot(), info.ID, "dehydrated", branch)
	if _, err := os.Stat(localImage); err != nil {
		return false
	}
	return branch.SnapshotID == 0 || localGraphCaptureMatches(localImage, branch)
}

func (b *runtimeBackend) ensureLocalColdBranch(info ttcbundle.ContainerInfo, branch ttcbundle.BranchInfo) error {
	localImage := existingMemoryBranchDir(b.activeDataRoot(), info.ID, "dehydrated", branch)
	_, localErr := os.Stat(localImage)
	if localErr != nil && !errors.Is(localErr, os.ErrNotExist) {
		return localErr
	}
	localCurrent := localErr == nil && (branch.SnapshotID == 0 || localGraphCaptureMatches(localImage, branch))
	// A local branch's capture here is its current state, with the internal
	// mounts and exec output this node keeps: a manifest it names is an older
	// ancestor, as when a rehydration canceled the publication of the
	// capture. Installing from it would put back older files, and refused a
	// branch that the ancestor's publication no longer describes. So is a
	// publishing branch's, which its publication is made from: its record
	// names the publication under way and its manifest the last one, and a
	// fork of the branch just dehydrated was refused, "cold manifest
	// publication is ..., branch publication is ...".
	if localCurrent && (branch.StorageState == "local" || branch.StorageState == "publishing") {
		return nil
	}
	// Portable internal mounts are not part of a TTC volume repository. Restore
	// them even when a valid local control image is already cached: the branch
	// may have returned to a node after its prior authoritative local state was
	// reclaimed.
	if err := b.installColdInternalMounts(info, branch); err != nil {
		return err
	}
	if err := b.installColdExecConsoleLogs(info, branch); err != nil {
		return err
	}
	if localErr == nil {
		if localCurrent {
			return nil
		}
		// A branch may return to a node after another node captured a newer
		// snapshot. Branch-name-only local control paths are caches, not
		// authority; discard an old or malformed tree before materializing the
		// manifest selected by the persistent branch publication identity.
		if err := os.RemoveAll(localImage); err != nil {
			return fmt.Errorf("discarding stale local dehydration control state: %w", err)
		}
	}
	// A prior materialization failure records storage_state=error while
	// preserving the committed manifest. Rehydration is retryable from that
	// manifest; lifecycle state must not make durable data unreachable.
	if branch.StorageManifest == "" {
		return fmt.Errorf("branch %s@%s has no local capture or committed shared manifest", info.Name, branch.ID)
	}
	if err := validateColdManifestPath(b.dataRoot, branch.StorageManifest); err != nil {
		return err
	}
	manifest, err := readColdBranchManifest(branch.StorageManifest)
	if err != nil {
		return err
	}
	if err := validateColdManifestIdentity(info, branch, manifest); err != nil {
		return err
	}
	if manifest.MemorySnapshot != branch.SnapshotID || manifest.ControlRoot != branch.ControlRootObject {
		return errors.New("cold manifest process-state roots do not match branch metadata")
	}
	if err := os.MkdirAll(filepath.Join(b.activeDataRoot(), "containers", info.ID), 0700); err != nil {
		return err
	}
	// The branch's log goes on from what its publication kept: the node it
	// ran on kept it in its own root.
	if err := installColdConsoleLog(b.containerStore(), info, branch.ID, manifest, branch.StorageManifest); err != nil {
		return fmt.Errorf("materializing the branch's console log: %w", err)
	}
	if len(manifest.Filesystems) == 0 {
		return errors.New("cold manifest omits filesystem graph roots")
	}
	if err := b.discardSupersededBranchFilesystems(info, branch, coldFilesystemRoots(manifest)); err != nil {
		return err
	}
	if _, _, err := b.materializeDistributedFilesystemRoots(info, branch.FilesystemBranch, coldFilesystemRoots(manifest), true, true); err != nil {
		return err
	}
	if manifest.ControlRoot == "" {
		return errors.New("cold manifest omits dehydration control state")
	}
	if _, err := os.Stat(localImage); errors.Is(err, os.ErrNotExist) {
		if err := materializeSharedGraphFilesystem(context.Background(), b.snapshotShared, ttcsnapshot.SnapshotID(manifest.MemorySnapshot), manifest.ControlRoot, localImage); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	if manifest.MemorySnapshot != 0 {
		if manifest.MemorySnapshot != branch.SnapshotID || len(branch.MemoryRoots) == 0 {
			return errors.New("cold manifest graph snapshot disagrees with branch memory roots")
		}
		if b.snapshotShared == nil {
			return errors.New("shared graph snapshot repository is unavailable")
		}
		if err := b.snapshotShared.CheckManifest(ttcsnapshot.SnapshotID(manifest.MemorySnapshot)); err != nil {
			return fmt.Errorf("opening shared graph memory snapshot: %w", err)
		}
		return nil
	}
	return errors.New("new-format cold manifest omits graph-native memory snapshot")
}

// ensureLocalColdFilesystem materializes the filesystem portion of a durable
// stopped branch without requiring dehydration memory records. A stopped
// branch has deliberately discarded execution state, but its next fresh start
// must still reconstruct the committed writable repositories on whichever
// node claims its unplaced authority record.
func (b *runtimeBackend) ensureLocalColdFilesystem(info ttcbundle.ContainerInfo, branch ttcbundle.BranchInfo) error {
	if branch.StorageManifest == "" {
		return nil
	}
	if err := b.installColdExecConsoleLogs(info, branch); err != nil {
		return err
	}
	if err := validateColdManifestPath(b.dataRoot, branch.StorageManifest); err != nil {
		return err
	}
	// Materializing a committed snapshot into this node's disposable cache is
	// not an authority transition. In particular, cp and cold-fork source
	// preparation may run on any node while the branch remains unplaced. The
	// caller records "local" only after it has claimed placement and committed
	// a live runtime.
	return b.materializeColdFilesystem(info, branch)
}

// offlineFilesystemHeldHere reports whether node holds branch's current
// filesystem: the branch ran here, and no publication has yet made it the
// shared root's, for any node to read. A manifest the branch's record names
// is then an older ancestor, as a rehydration leaves it; a publication under
// way is of what this node holds, and names a newer manifest only once it
// has unplaced the branch.
func offlineFilesystemHeldHere(node string, branch ttcbundle.BranchInfo) bool {
	return !branch.Unplaced && branch.NodeID == node && (branch.StorageState == "local" || branch.StorageState == "publishing")
}

// coldRecordOfPublication reports whether branch, the record of a branch
// whose committed publication is publicationID, is that publication's
// record for node, which a command of the branch there takes for the
// branch's: any record if publicationID is "", one whose filesystem node
// holds (see offlineFilesystemHeldHere), and otherwise one that the
// publication's completion has written. Until then, the record that another
// node publishes names an older manifest, or none: a rehydration leaves its
// dehydration's, which a command of the branch right after its stop, on a
// node that did not hold it, read for the branch's. A logs failed "opening
// console log: file does not exist", and a cp "cold manifest publication is
// ..., branch publication is ...". The branch's authority, which names the
// publication's manifest, resolves such a record, and rolls it forward.
func coldRecordOfPublication(node string, branch ttcbundle.BranchInfo, publicationID string) bool {
	switch {
	case publicationID == "":
		return true
	case branch.PublicationID != publicationID:
		return false
	case offlineFilesystemHeldHere(node, branch):
		return true
	default:
		return branch.StorageManifest != "" && branch.StorageState != "publishing" && branch.StorageState != "error"
	}
}

// publishedConsoleLog returns the console log that the publication of
// branch, a branch of the family info, kept (see captureColdConsoleLog), its
// size, and whether this node reads the branch's log there: an unplaced
// branch's, which no node has held since that publication. A placed branch's
// log is its node's, which commands on the branch are routed to. A
// publication of an older build kept none, and the branch's log is the
// node's, as it was.
func (b *runtimeBackend) publishedConsoleLog(info ttcbundle.ContainerInfo, branch ttcbundle.BranchInfo) (string, uint64, bool, error) {
	if b.nodeID == "" || !branch.Unplaced || branch.StorageManifest == "" {
		return "", 0, false, nil
	}
	if err := validateColdManifestPath(b.dataRoot, branch.StorageManifest); err != nil {
		return "", 0, false, err
	}
	manifest, err := readColdBranchManifest(branch.StorageManifest)
	if err != nil {
		return "", 0, false, err
	}
	if err := validateColdManifestIdentity(info, branch, manifest); err != nil {
		return "", 0, false, err
	}
	if manifest.ConsoleLog == nil {
		return "", 0, false, nil
	}
	return coldConsoleLogPath(branch.StorageManifest), manifest.ConsoleLog.size(), true, nil
}

// readyOfflineFilesystem readies, on this node, the filesystem of branch,
// which no runtime has, for a command that reads it offline. A durable
// branch's filesystem is the one its cold manifest names, which this node
// materializes, with the image the branch starts from, as any node may,
// unless this node holds the branch's current filesystem, which it reads as
// it is. The manifest of a branch a stop's publication had not yet unplaced
// was such an ancestor: a cp out of the branch right after its stop failed,
// "cold manifest publication is ..., branch publication is ...". It returns
// the family's record and the branch's, refreshed if they were.
func (b *runtimeBackend) readyOfflineFilesystem(info ttcbundle.ContainerInfo, branch ttcbundle.BranchInfo) (ttcbundle.ContainerInfo, ttcbundle.BranchInfo, error) {
	return b.readyOfflineBranch(info, branch, true)
}

// readyOfflineMetadata is readyOfflineFilesystem for a command that reads the
// metadata of the branch's filesystem alone, as a diff does: of a durable
// branch's cold manifest, it imports the roots, below which the command
// reads the metadata from the shared packs as it walks them (see
// ttcvolume.Repository.AttachImmutableMetadataSource), and none of the
// files' data. Readied as readyOfflineFilesystem readies it, a branch would
// be pulled whole to be diffed on a node that did not hold it: 256 MiB to
// list 2,001 changed paths.
func (b *runtimeBackend) readyOfflineMetadata(info ttcbundle.ContainerInfo, branch ttcbundle.BranchInfo) (ttcbundle.ContainerInfo, ttcbundle.BranchInfo, error) {
	return b.readyOfflineBranch(info, branch, false)
}

// readyOfflineBranch is readyOfflineFilesystem, which readies the data of the
// branch's files too if data, and readyOfflineMetadata otherwise.
func (b *runtimeBackend) readyOfflineBranch(info ttcbundle.ContainerInfo, branch ttcbundle.BranchInfo, data bool) (ttcbundle.ContainerInfo, ttcbundle.BranchInfo, error) {
	if b.nodeID == "" || branch.StorageManifest == "" || offlineFilesystemHeldHere(b.nodeID, branch) {
		return info, branch, nil
	}
	// The canonical OCI spec records image identity, but its rootfs path was
	// created on the branch's previous owner. An offline command has no live
	// target runtime that would normally populate this node's image cache, so
	// do it explicitly before opening the rewritten local path.
	refreshed, err := b.containerStore().RefreshContainerImageRoot(context.Background(), info.ID)
	if err != nil {
		return info, branch, fmt.Errorf("materializing the image of durable branch %q: %w", branch.ID, err)
	}
	branch, err = persistentBranchInfo(refreshed, branch.ID)
	if err != nil {
		return info, branch, err
	}
	// StorageState describes an in-progress local cache/placement action,
	// not whether the durable immutable backing ceased to exist. A cold fork
	// can leave its dehydrated source marked materializing while the child
	// starts from the same lazy repository. Offline helpers have no donated
	// relay FDs, so a command that reads the files of a manifested cold
	// branch makes it self-contained; one that reads the metadata alone
	// reads it from the shared packs.
	ready := b.materializeColdFilesystem
	if !data {
		ready = b.importColdFilesystem
	}
	if err := ready(refreshed, branch); err != nil {
		return info, branch, fmt.Errorf("materializing filesystem for durable branch %q: %w", branch.ID, err)
	}
	return refreshed, branch, nil
}

// discardSupersededBranchFilesystems removes branch's filesystems from this
// node's repositories if they are not the ones roots, the branch's committed
// filesystems, name. An earlier incarnation of the branch here leaves them,
// and importing roots keeps a branch a repository already has: a branch that
// ran and was captured elsewhere since would come back to its older files.
// A branch last committed here, or imported from roots, is kept.
func (b *runtimeBackend) discardSupersededBranchFilesystems(info ttcbundle.ContainerInfo, branch ttcbundle.BranchInfo, roots []cluster.FilesystemRootDescriptor) error {
	spec, err := b.containerStore().LoadSpecOf(info)
	if err != nil {
		return err
	}
	configs, err := specutils.TTCVolumeRepositories(spec)
	if err != nil {
		return err
	}
	bySource := make(map[string]string, len(roots))
	for _, root := range roots {
		bySource[root.Source] = root.Root
	}
	superseded := false
	seen := make(map[string]bool)
	for _, config := range configs {
		want, ok := bySource[config.Source]
		if !ok {
			continue
		}
		for _, path := range []string{config.Path, distributedRepositoryCachePath(b.activeDataRoot(), info.ID, config.Source)} {
			path = filepath.Clean(path)
			if seen[path] {
				continue
			}
			seen[path] = true
			if _, err := os.Stat(filepath.Join(path, "volume.json")); errors.Is(err, os.ErrNotExist) {
				continue
			} else if err != nil {
				return err
			}
			repository, err := ttcvolume.OpenRepository(path, ttcvolume.CopyMode(config.CopyMode))
			if err != nil {
				return err
			}
			current, branchErr := repository.Branch(branch.FilesystemBranch)
			if err := repository.Close(); err != nil {
				return err
			}
			if errors.Is(branchErr, os.ErrNotExist) {
				continue
			}
			if branchErr != nil {
				return branchErr
			}
			if current.Root != want && remoteCatalogRoot(current.RemoteCatalog) != want {
				superseded = true
			}
		}
	}
	if !superseded {
		return nil
	}
	if err := b.containerStore().RemoveBranchFilesystems(info.ID, branch); err != nil {
		return fmt.Errorf("discarding superseded local filesystems of %s@%s: %w", info.Name, branch.ID, err)
	}
	b.distributedSource.requestOriginReconcile()
	return nil
}

// remoteCatalogRoot returns the root that a branch imported from a remote
// descriptor was imported from, as its catalog names it, or "".
func remoteCatalogRoot(catalog string) string {
	parts := strings.Split(catalog, ":")
	if len(parts) != 3 {
		return ""
	}
	return parts[1]
}

// materializeColdFilesystem installs one committed filesystem snapshot in the
// node-local cache without changing branch lifecycle or storage authority. It
// is used by read-only management operations such as cp-from-dehydrated; the
// shared manifest remains authoritative and the local files are disposable.
func (b *runtimeBackend) materializeColdFilesystem(info ttcbundle.ContainerInfo, branch ttcbundle.BranchInfo) error {
	if branch.StorageManifest == "" {
		return nil
	}
	if err := b.importColdFilesystem(info, branch); err != nil {
		return err
	}
	// An ordinary rehydrated Sentry receives shared-pack relay FDs and keeps
	// this imported repository lazy. The short-lived offline cp helper has no
	// control RPC before its init process starts, so make its host repository
	// self-contained first. Whole-file materialization preserves repository
	// identity and CoW metadata; only this explicit management path pays the
	// recursive cost.
	return b.materializeRemoteFilesystemObjects(info, branch)
}

// importColdFilesystem is materializeColdFilesystem, but leaves what the
// node's repositories import of the snapshot lazy: the roots of its
// filesystems, below which the shared packs hold the rest.
func (b *runtimeBackend) importColdFilesystem(info ttcbundle.ContainerInfo, branch ttcbundle.BranchInfo) error {
	if branch.StorageManifest == "" {
		return nil
	}
	if err := validateColdManifestPath(b.dataRoot, branch.StorageManifest); err != nil {
		return err
	}
	manifest, err := readColdBranchManifest(branch.StorageManifest)
	if err != nil {
		return err
	}
	if err := validateColdManifestIdentity(info, branch, manifest); err != nil {
		return err
	}
	// Hostname, hosts, and resolv.conf are TTC-owned bind mounts outside the
	// volume graph. A cold branch may be inspected on any node, so materialize
	// these small portable objects alongside the repository cache rather than
	// leaving canonical paths that point into the former owner's scratch root.
	if err := b.containerStore().InstallPortableInternalMountsOf(info, portableInternalMountsFromColdManifest(manifest)); err != nil {
		return fmt.Errorf("materializing portable internal mounts: %w", err)
	}
	if len(manifest.Filesystems) == 0 {
		return errors.New("cold manifest omits filesystem graph roots")
	}
	if err := b.discardSupersededBranchFilesystems(info, branch, coldFilesystemRoots(manifest)); err != nil {
		return err
	}
	_, _, err = b.materializeDistributedFilesystemRoots(info, branch.FilesystemBranch, coldFilesystemRoots(manifest), true, true)
	return err
}

// materializeRemoteFilesystemObjects makes branch self-contained in this
// node's repositories: what they hold of the publication the branch's
// manifest names only as lazy placeholders, they read from its shared packs.
func (b *runtimeBackend) materializeRemoteFilesystemObjects(info ttcbundle.ContainerInfo, branch ttcbundle.BranchInfo) error {
	sources, cleanup, err := b.prepareColdDirectFilesystemSources(info, branch, branch.FilesystemBranch)
	if err != nil {
		return err
	}
	defer cleanup()
	if err := materializeSourceBranches(sources); err != nil {
		return fmt.Errorf("materializing repository for %q: %w", branch.ID, err)
	}
	return nil
}

// materializeSourceBranches makes the branch of each source self-contained
// in its repository, through the source, and no other branch of the
// repository. A source serves the publication of its branch alone, and the
// repository's other branches may reach what the publication does not: a
// node's import of a dehydrated branch, which a fork was taken from there,
// reaches the branch's diff base, which no publication of the fork names.
// The whole repository made self-contained through the fork's source was
// refused the base, and the fork's fresh start failed, "materializing
// repository for ...: resolving branch ... filesystem diff base: ...
// loading deferred TTC object ...: remote filesystem source became
// unavailable: permission denied".
func materializeSourceBranches(sources []ttcvolume.RemoteObjectSource) error {
	for _, source := range sources {
		if source.Repository == nil {
			continue
		}
		if err := source.Repository.MaterializeRemoteBranchObjects(source.Branch); err != nil {
			return err
		}
	}
	return nil
}

func (b *runtimeBackend) filesystemRestoreIDs(container string) (map[string]string, error) {
	spec, err := b.containerStore().LoadSpec(container)
	if err != nil {
		return nil, err
	}
	repositories, err := specutils.TTCVolumeRepositories(spec)
	if err != nil {
		return nil, err
	}
	ids := make(map[string]string)
	for _, repository := range repositories {
		if repository.RestoreID == "" {
			continue
		}
		// Only the repository's identity is needed, which opening the
		// repository read after loading its whole graph, on each restore.
		info, err := ttcvolume.ReadRepositoryInfo(repository.Path)
		if err != nil {
			return nil, fmt.Errorf("reading active repository %q: %w", repository.Source, err)
		}
		ids[info.ID] = repository.RestoreID
	}
	return ids, nil
}

// dehydrationRestoreIDs is filesystemRestoreIDs for a restore of the
// dehydration capture that described made: the branch restored, or the source
// whose capture a dehydrated fork's child copies. The publication of the
// capture recorded the repository identities the capture names, those of the
// repositories its Sentry had, and a restore of it maps this node's
// repositories to them, whatever this node's repository map names by then.
// The map keeps one identity per repository, written by each restore here and
// replaced when one completes: a dehydrated fork's child, restored after its
// source was materialized here, found the map rewritten by another restore
// meanwhile, and the child's filesystem "was not provided". A capture made
// since its branch's publication was made here, of this node's repositories,
// and is restored as the map has it.
func (b *runtimeBackend) dehydrationRestoreIDs(info ttcbundle.ContainerInfo, described ttcbundle.BranchInfo) (map[string]string, error) {
	ids, err := b.filesystemRestoreIDs(info.ID)
	if err != nil {
		return nil, err
	}
	if described.StorageManifest == "" || described.SnapshotID == 0 {
		return ids, nil
	}
	manifest, err := readColdBranchManifest(described.StorageManifest)
	if err != nil {
		return nil, err
	}
	if manifest.MemorySnapshot != described.SnapshotID {
		return ids, nil
	}
	bySource := make(map[string]string, len(manifest.Filesystems))
	for _, filesystem := range manifest.Filesystems {
		bySource[filesystem.Root.Source] = filesystem.Root.RestoreID
	}
	spec, err := b.containerStore().LoadSpecOf(info)
	if err != nil {
		return nil, err
	}
	repositories, err := specutils.TTCVolumeRepositories(spec)
	if err != nil {
		return nil, err
	}
	for _, repository := range repositories {
		restoreID := bySource[repository.Source]
		if restoreID == "" {
			continue
		}
		current, err := ttcvolume.ReadRepositoryInfo(repository.Path)
		if err != nil {
			return nil, fmt.Errorf("reading active repository %q: %w", repository.Source, err)
		}
		ids[current.ID] = restoreID
	}
	return ids, nil
}

// prepareColdFilesystemRelays exposes shared packs through the same fenced
// 1 MiB range protocol used by cross-node forks. The donated client ends are
// owned by the Sentry after a successful restore.
func (b *runtimeBackend) prepareColdFilesystemRelays(info ttcbundle.ContainerInfo, branch ttcbundle.BranchInfo) (*coldFilesystemRelays, error) {
	if branch.StorageManifest == "" {
		return nil, nil
	}
	manifest, err := readColdBranchManifest(branch.StorageManifest)
	if err != nil {
		return nil, err
	}
	store := b.containerStore()
	spec, err := store.LoadSpecOf(info)
	if err != nil {
		return nil, err
	}
	repositories, err := specutils.TTCVolumeRepositories(spec)
	if err != nil {
		return nil, err
	}
	sort.Slice(repositories, func(i, j int) bool { return repositories[i].Source < repositories[j].Source })
	relays := &coldFilesystemRelays{}
	if _, err := rand.Read(relays.token[:]); err != nil {
		return nil, err
	}
	fail := func(err error) (*coldFilesystemRelays, error) {
		relays.close()
		return nil, err
	}
	if b.snapshotShared == nil {
		return fail(errors.New("shared snapshot graph store is unavailable"))
	}
	bySource := make(map[string]coldFilesystemSnapshot, len(manifest.Filesystems))
	for _, filesystem := range manifest.Filesystems {
		bySource[filesystem.Root.Source] = filesystem
	}
	seenPaths := make(map[string]struct{})
	for _, config := range repositories {
		path := filepath.Clean(config.Path)
		if _, duplicate := seenPaths[path]; duplicate {
			continue
		}
		seenPaths[path] = struct{}{}
		filesystem, ok := bySource[config.Source]
		if !ok {
			return fail(fmt.Errorf("cold manifest omits repository %q", config.Source))
		}
		client, done, err := startSharedFilesystemRelay(b.dataRoot, filesystem.Root.Root, filesystem.Root.BaseRoot, config.Source, filesystem.Origins, relays.token)
		if err != nil {
			return fail(err)
		}
		relays.clients = append(relays.clients, client)
		relays.done = append(relays.done, done)
	}
	// Graph-native memory is resolved independently through the snapshot
	// origin resolver, from the capture restored, which the manifest need
	// not describe: a branch dehydrated again names its last publication's
	// manifest, a stop's as well, until its new publication commits, and the
	// files of its repository that the last publication left lazy still read
	// through it. Refusing a manifest without memory failed the start of a
	// fork of such a branch, "new-format cold manifest omits graph-native
	// memory snapshot".
	return relays, nil
}

// prepareColdDirectFilesystemSources opens the process-free equivalent of
// prepareColdFilesystemRelays. Each manager-side repository resolves its lazy
// local placeholders from the committed shared pack chain, then serves its
// graph metadata and immutable files directly to a remote child. The returned
// cleanup owns every repository and upstream pack stream.
func (b *runtimeBackend) prepareColdDirectFilesystemSources(info ttcbundle.ContainerInfo, branch ttcbundle.BranchInfo, filesystemBranch string) ([]ttcvolume.RemoteObjectSource, func(), error) {
	if branch.StorageManifest == "" {
		return nil, nil, errors.New("dehydrated branch has no durable filesystem manifest")
	}
	manifest, err := readColdBranchManifest(branch.StorageManifest)
	if err != nil {
		return nil, nil, err
	}
	spec, err := b.containerStore().LoadSpecOf(info)
	if err != nil {
		return nil, nil, err
	}
	configs, err := specutils.TTCVolumeRepositories(spec)
	if err != nil {
		return nil, nil, err
	}
	sort.Slice(configs, func(i, j int) bool { return configs[i].Source < configs[j].Source })
	var repositories []*ttcvolume.Repository
	var clients []io.Closer
	cleanup := func() {
		for _, repository := range repositories {
			_ = repository.Close()
		}
		for _, client := range clients {
			_ = client.Close()
		}
	}
	fail := func(err error) ([]ttcvolume.RemoteObjectSource, func(), error) {
		cleanup()
		return nil, nil, err
	}
	sources := make([]ttcvolume.RemoteObjectSource, 0, len(configs))
	if b.snapshotShared == nil {
		return fail(errors.New("shared snapshot graph store is unavailable"))
	}
	bySource := make(map[string]coldFilesystemSnapshot, len(manifest.Filesystems))
	for _, filesystem := range manifest.Filesystems {
		bySource[filesystem.Root.Source] = filesystem
	}
	seenPaths := make(map[string]struct{})
	for _, config := range configs {
		path := filepath.Clean(config.Path)
		if _, duplicate := seenPaths[path]; duplicate {
			continue
		}
		seenPaths[path] = struct{}{}
		filesystem, ok := bySource[config.Source]
		if !ok {
			return fail(fmt.Errorf("cold manifest omits repository %q", config.Source))
		}
		repository, err := ttcvolume.OpenRepository(config.Path, ttcvolume.CopyMode(config.CopyMode))
		if err != nil {
			return fail(err)
		}
		physicalBranch := repositoryPhysicalBranch(config, filesystemBranch)
		var token ttcvolume.RemoteToken
		if _, err := rand.Read(token[:]); err != nil {
			repository.Close()
			return fail(err)
		}
		key := ttcvolume.RemoteSourceKey(sha256.Sum256([]byte(config.Source)))
		client, _, err := startSharedFilesystemRelay(b.dataRoot, filesystem.Root.Root, filesystem.Root.BaseRoot, config.Source, filesystem.Origins, token)
		if err != nil {
			repository.Close()
			return fail(err)
		}
		if err := repository.AttachRemoteObjectSource(client, token, key, physicalBranch); err != nil {
			client.Close()
			repository.Close()
			return fail(err)
		}
		repositories = append(repositories, repository)
		clients = append(clients, client)
		sources = append(sources, ttcvolume.RemoteObjectSource{Key: key, Repository: repository, Branch: physicalBranch})
	}
	if len(sources) == 0 {
		cleanup()
		return nil, nil, errors.New("dehydrated branch has no managed filesystem repositories")
	}
	return sources, cleanup, nil
}

// prepareLocalDirectFilesystemSources serves a process-free capture from the
// provider's authoritative local repositories while its asynchronous shared
// publication is still pending. The hidden filesystem branch pins every
// immutable object until the remote transaction becomes independent, so no
// shared manifest or bulk upload is required on the fork critical path.
func (b *runtimeBackend) prepareLocalDirectFilesystemSources(info ttcbundle.ContainerInfo, filesystemBranch string) ([]ttcvolume.RemoteObjectSource, func(), error) {
	spec, err := b.containerStore().LoadSpecOf(info)
	if err != nil {
		return nil, nil, err
	}
	configs, err := specutils.TTCVolumeRepositories(spec)
	if err != nil {
		return nil, nil, err
	}
	sort.Slice(configs, func(i, j int) bool { return configs[i].Source < configs[j].Source })
	var repositories []*ttcvolume.Repository
	cleanup := func() {
		for _, repository := range repositories {
			_ = repository.Close()
		}
	}
	fail := func(err error) ([]ttcvolume.RemoteObjectSource, func(), error) {
		cleanup()
		return nil, nil, err
	}
	sources := make([]ttcvolume.RemoteObjectSource, 0, len(configs))
	seenPaths := make(map[string]struct{})
	for _, config := range configs {
		path := filepath.Clean(config.Path)
		if _, duplicate := seenPaths[path]; duplicate {
			continue
		}
		seenPaths[path] = struct{}{}
		repository, err := ttcvolume.OpenRepository(config.Path, ttcvolume.CopyMode(config.CopyMode))
		if err != nil {
			return fail(err)
		}
		physicalBranch := repositoryPhysicalBranch(config, filesystemBranch)
		if _, err := repository.DescribeRemoteSnapshot(physicalBranch); err != nil {
			_ = repository.Close()
			return fail(fmt.Errorf("opening local filesystem generation %q: %w", config.Source, err))
		}
		repositories = append(repositories, repository)
		key := ttcvolume.RemoteSourceKey(sha256.Sum256([]byte(config.Source)))
		sources = append(sources, ttcvolume.RemoteObjectSource{Key: key, Repository: repository, Branch: physicalBranch})
	}
	if len(sources) == 0 {
		cleanup()
		return nil, nil, errors.New("dehydrated branch has no managed filesystem repositories")
	}
	return sources, cleanup, nil
}

// coldRootsQuery is the query of the authority records collectColdStorage
// reads: the branches, whose roots keep their cold manifests.
var coldRootsQuery = cluster.AuthorityQuery{Branches: cluster.All[string]()}

// collectColdStorage traces every authoritative and pending manifest before
// reclaiming immutable packs. A grace period protects a publisher between
// writing its pack and atomically committing its manifest.
func collectColdStorage(sharedRoot, localRoot string, publications *ttcstorage.Queue, transactions cluster.TransactionCatalog, authority *cluster.AuthorityState) error {
	return collectColdStorageOlderThan(sharedRoot, localRoot, publications, transactions, authority, time.Now().Add(-10*time.Minute))
}

// collectColdStorageOlderThan is the common tracer with an explicit physical
// publication grace. Periodic callers retain the ordinary ten-minute window
// that protects pack-before-manifest publication. The last clean cluster node
// may pass a future boundary after every node's publication queue has drained,
// because no unfenced publisher remains that could still name an unreferenced
// object.
func collectColdStorageOlderThan(sharedRoot, localRoot string, publications *ttcstorage.Queue, transactions cluster.TransactionCatalog, authority *cluster.AuthorityState, olderThan time.Time) error {
	store := ttcbundle.Store{Root: sharedRoot, ActiveRoot: localRoot}
	// Destructive tracing must include internal distributed physical records.
	// User-facing ListContainers intentionally hides them, but their cold
	// manifests remain authoritative after the authority unplaces a remote branch.
	containers, err := store.ListContainersForGC()
	if err != nil {
		return err
	}
	queue := make([]string, 0)
	for _, info := range containers {
		for _, branch := range info.Branches {
			if branch.StorageManifest != "" {
				queue = append(queue, branch.StorageManifest)
			}
		}
	}
	// A live clustered branch may continue faulting immutable files from the
	// publication that materialized it after its old physical source record has
	// been reclaimed. The authority deliberately retains that filesystem root until a
	// later publication replaces it or branch removal drops it. Include those
	// logical roots directly: deriving reachability only from physical
	// container.json records creates a window in which ordinary cold GC can
	// delete the backing manifest of a running migrated branch.
	if authority != nil {
		for _, branch := range authority.Branches {
			if branch.Corrupted || branch.Roots.FilesystemRoot == "" {
				continue
			}
			queue = append(queue, filepath.Join(sharedRoot, branch.Roots.FilesystemRoot))
		}
	}
	if publications != nil {
		pending, err := publications.Pending()
		if err != nil {
			return err
		}
		for _, intent := range pending {
			path := coldManifestPath(sharedRoot, intent.Container, intent.Branch, intent.PublicationID)
			if _, err := os.Stat(path); err == nil {
				queue = append(queue, path)
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	manifests := make(map[string]struct{})
	transactionsByID := make(map[string]cluster.Transaction)
	if transactions != nil {
		records, err := transactions.List()
		if err != nil {
			return err
		}
		for _, tx := range records {
			transactionsByID[tx.Identity.TransactionID] = tx
		}
	}
	for len(queue) != 0 {
		path := queue[len(queue)-1]
		queue = queue[:len(queue)-1]
		if _, ok := manifests[path]; ok {
			continue
		}
		if err := validateColdManifestPath(sharedRoot, path); err != nil {
			return err
		}
		if _, err := readColdBranchManifest(path); err != nil {
			return fmt.Errorf("tracing cold manifest %q: %w", path, err)
		}
		manifests[path] = struct{}{}
	}
	// Graph handoff manifests are transaction-scoped restore descriptors. A
	// bound manifest remains authoritative after the transaction becomes
	// independent: the target may still contain unfaulted pages and needs the
	// mapping to recreate its detached shared-pack reader after a restart. Keep
	// it until the transaction itself is retired. A terminal transaction that
	// never bound this exact handoff may reclaim its abandoned candidate.
	memoryManifestRoot := filepath.Join(sharedRoot, "cluster", "memory-manifests")
	memoryManifests, err := os.ReadDir(memoryManifestRoot)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, entry := range memoryManifests {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".manifest" {
			continue
		}
		transactionID := strings.TrimSuffix(entry.Name(), ".manifest")
		if !strings.HasPrefix(transactionID, "fork-") || !transactionIDPatternForDaemon(transactionID) {
			// Unknown files are never interpreted as TTC state or allowed to stop
			// collection of recognized objects.
			continue
		}
		if tx, exists := transactionsByID[transactionID]; exists {
			if !tx.Terminal() {
				continue
			}
			if tx.GraphHandoff != nil && filepath.Clean(tx.GraphHandoff.GraphManifest) == filepath.Join("cluster", "memory-manifests", entry.Name()) {
				continue
			}
		}
		if err := os.Remove(filepath.Join(memoryManifestRoot, entry.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	root := filepath.Join(sharedRoot, "cold", "manifests")
	if err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if errors.Is(walkErr, os.ErrNotExist) {
			return nil
		}
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
			return nil
		}
		if _, ok := manifests[path]; ok {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.ModTime().After(olderThan) {
			return nil
		}
		if err := os.Remove(coldConsolePackPath(path)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := os.Remove(coldConsoleLogPath(path)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return os.Remove(path)
	}); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	// A crash may leave a fully-written console pack, or console log, before
	// its manifest was atomically published. Reclaim only TTC-named orphans
	// after the same grace boundary used for manifests; unknown files remain
	// untouched.
	if err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if errors.Is(walkErr, os.ErrNotExist) {
			return nil
		}
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		var manifestPath string
		switch name := entry.Name(); {
		case strings.HasSuffix(name, ".console.pack"):
			manifestPath = strings.TrimSuffix(path, ".console.pack") + ".json"
		case strings.HasSuffix(name, ".console.log"):
			manifestPath = strings.TrimSuffix(path, ".console.log") + ".json"
		default:
			return nil
		}
		if _, err := os.Stat(manifestPath); err == nil {
			return nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.ModTime().After(olderThan) {
			return nil
		}
		return os.Remove(path)
	}); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := pruneEmptyColdManifestDirectories(root); err != nil {
		return err
	}
	return nil
}

func pruneEmptyColdManifestDirectories(root string) error {
	var directories []string
	if err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if errors.Is(walkErr, os.ErrNotExist) {
			return nil
		}
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() && path != root {
			directories = append(directories, path)
		}
		return nil
	}); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	sort.Slice(directories, func(i, j int) bool {
		return strings.Count(directories[i], string(filepath.Separator)) > strings.Count(directories[j], string(filepath.Separator))
	})
	for _, directory := range directories {
		if err := os.Remove(directory); err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ENOTEMPTY) && !errors.Is(err, syscall.EEXIST) {
			return err
		}
	}
	return nil
}

// collectTerminalColdStorage is the best-effort terminal hook for asynchronous
// distributed transfers. Periodic maintenance remains the crash-recovery
// fallback, but the ordinary path must leave no unreachable packs merely
// because the source daemon shuts down before another timer tick.
func (b *runtimeBackend) collectTerminalColdStorage() {
	transactions, err := b.transactionCatalog()
	var authority *cluster.AuthorityState
	if err == nil && b.distributedSource != nil && b.distributedSource.authority != nil {
		authority, err = b.distributedSource.authority.AuthorityStateOf(coldRootsQuery)
	}
	if err == nil {
		err = collectColdStorage(b.dataRoot, b.activeDataRoot(), b.publicationQueue, transactions, authority)
	}
	if err != nil && b.stderr != nil {
		fmt.Fprintf(b.stderr, "ttcd: warning: collecting terminal distributed storage: %v\n", err)
	}
}
