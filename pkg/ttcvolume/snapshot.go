// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ttcvolume

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/sparsefile"
	"gvisor.dev/gvisor/pkg/ttcsnapshot"
)

const (
	snapshotFormatVersion = 2
	// snapshotBytesFormatVersion is the format of a snapshot whose
	// metadata.json holds some strings as bytes (see snapshotMetadata).
	// Builds before it refuse such a snapshot rather than restore it
	// corrupted.
	snapshotBytesFormatVersion  = 3
	remoteSnapshotFormatVersion = 6
)

// SnapshotInfo describes one self-contained repository branch snapshot.
type SnapshotInfo struct {
	FormatVersion int       `json:"format_version"`
	RepositoryID  string    `json:"repository_id"`
	BranchID      string    `json:"branch_id"`
	Root          string    `json:"root"`
	NextInode     uint64    `json:"next_inode"`
	LogicalBytes  uint64    `json:"logical_bytes"`
	CreatedAt     time.Time `json:"created_at"`
}

// snapshotMetadata is a snapshot's metadata.json.
//
// A file name, a symlink target and an extended attribute's name and value
// are arbitrary bytes, but encoding/json replaces invalid UTF-8 in a string
// with U+FFFD: a restore renamed such files and corrupted such attributes. An
// inode or entry with such a string holds its strings in base64 byte fields
// instead (see holdAsBytes), and the snapshot is of
// snapshotBytesFormatVersion. Records whose strings are all valid UTF-8 keep
// their encoding byte for byte, as pkg/ttcsnapshot's records do.
type snapshotMetadata struct {
	Inodes  []snapshotInode          `json:"inodes"`
	Entries []snapshotDirectoryEntry `json:"entries"`
}

type snapshotInode struct {
	Inode
	// TargetBytes is Target, if it is not valid UTF-8.
	TargetBytes []byte `json:"target_bytes,omitempty"`
	// XattrList is Xattrs, if a name or value of it is not valid UTF-8.
	XattrList []snapshotXattr `json:"xattr_list,omitempty"`
}

type snapshotXattr struct {
	Name  []byte `json:"name"`
	Value []byte `json:"value"`
}

type snapshotDirectoryEntry struct {
	Parent uint64 `json:"parent"`
	DirectoryEntry
	// NameBytes is Name, if it is not valid UTF-8.
	NameBytes []byte `json:"name_bytes,omitempty"`
}

// holdAsBytes moves each string of metadata that is not valid UTF-8 to its
// byte field, and returns whether it moved any.
func (metadata *snapshotMetadata) holdAsBytes() bool {
	moved := false
	for i := range metadata.Inodes {
		inode := &metadata.Inodes[i]
		if !utf8.ValidString(inode.Target) {
			inode.TargetBytes = []byte(inode.Target)
			inode.Target = ""
			moved = true
		}
		valid := true
		for name, value := range inode.Xattrs {
			valid = valid && utf8.ValidString(name) && utf8.ValidString(value)
		}
		if !valid {
			names := make([]string, 0, len(inode.Xattrs))
			for name := range inode.Xattrs {
				names = append(names, name)
			}
			sort.Strings(names)
			inode.XattrList = make([]snapshotXattr, 0, len(names))
			for _, name := range names {
				inode.XattrList = append(inode.XattrList, snapshotXattr{Name: []byte(name), Value: []byte(inode.Xattrs[name])})
			}
			inode.Xattrs = nil
			moved = true
		}
	}
	for i := range metadata.Entries {
		entry := &metadata.Entries[i]
		if !utf8.ValidString(entry.Name) {
			entry.NameBytes = []byte(entry.Name)
			entry.Name = ""
			moved = true
		}
	}
	return moved
}

// restoreFromBytes moves each string that holdAsBytes moved to its byte field
// back.
func (metadata *snapshotMetadata) restoreFromBytes() error {
	for i := range metadata.Inodes {
		inode := &metadata.Inodes[i]
		if inode.TargetBytes != nil {
			if inode.Target != "" {
				return fmt.Errorf("snapshot inode %d has both a target and target bytes", inode.Number)
			}
			inode.Target = string(inode.TargetBytes)
			inode.TargetBytes = nil
		}
		if inode.XattrList != nil {
			if inode.Xattrs != nil {
				return fmt.Errorf("snapshot inode %d has both xattrs and an xattr list", inode.Number)
			}
			inode.Xattrs = make(map[string]string, len(inode.XattrList))
			for _, xattr := range inode.XattrList {
				name := string(xattr.Name)
				if _, ok := inode.Xattrs[name]; ok || name == "" {
					return fmt.Errorf("snapshot inode %d has an empty or duplicate xattr name %q", inode.Number, name)
				}
				inode.Xattrs[name] = string(xattr.Value)
			}
			inode.XattrList = nil
		}
	}
	for i := range metadata.Entries {
		entry := &metadata.Entries[i]
		if entry.NameBytes != nil {
			if entry.Name != "" {
				return fmt.Errorf("snapshot directory entry %d/%q has both a name and name bytes", entry.Parent, entry.Name)
			}
			entry.Name = string(entry.NameBytes)
			entry.NameBytes = nil
		}
	}
	return nil
}

// RemoteSnapshotDescriptor is the bounded, path-free metadata needed to
// install an immutable filesystem root on another node. It intentionally does
// not contain file bytes or a host path. It preserves immutable object
// identities and bounded B-tree structure while regular-file bytes are resolved
// by ObjectID through the transaction-fenced provider selected by the caller.
type RemoteSnapshotDescriptor struct {
	Snapshot SnapshotInfo         `json:"snapshot"`
	Root     ttcsnapshot.ObjectID `json:"root"`
	// BaseRoot is the branch-parent view used by diff: its metadata, and the
	// objects of the files that the branch has not changed since, and of the
	// small ones it has (see hollowBaseFilesLocked). It is resolved lazily
	// through the same catalog as Root and may be zero for a branch with no
	// parent boundary.
	BaseRoot ttcsnapshot.ObjectID `json:"base_root,omitempty"`
	// Shared means that Root is an image of the shared store, as a durable
	// publication's is: see Branch.RemoteShared.
	Shared bool `json:"shared,omitempty"`
}

// BaseRootString returns the wire representation of BaseRoot, preserving an
// absent diff boundary as the empty string rather than encoding the zero ID.
func (d RemoteSnapshotDescriptor) BaseRootString() string {
	if d.BaseRoot.IsZero() {
		return ""
	}
	return d.BaseRoot.String()
}

// NewRemoteSnapshotDescriptor reconstructs a wire descriptor after the
// cluster layer has validated its path-free scalar fields.
func NewRemoteSnapshotDescriptor(repositoryID, branchID, root, baseRoot string, nextInode, logicalBytes uint64) (RemoteSnapshotDescriptor, error) {
	object, err := ttcsnapshot.ParseObjectID(root)
	if err != nil || object.Kind != ttcsnapshot.ObjectKindMetadata {
		return RemoteSnapshotDescriptor{}, fmt.Errorf("invalid remote filesystem root %q", root)
	}
	var base ttcsnapshot.ObjectID
	if baseRoot != "" {
		base, err = ttcsnapshot.ParseObjectID(baseRoot)
		if err != nil || base.Kind != ttcsnapshot.ObjectKindMetadata {
			return RemoteSnapshotDescriptor{}, fmt.Errorf("invalid remote filesystem base root %q", baseRoot)
		}
	}
	return RemoteSnapshotDescriptor{
		Snapshot: SnapshotInfo{
			FormatVersion: remoteSnapshotFormatVersion, RepositoryID: repositoryID,
			BranchID: branchID, Root: root, NextInode: nextInode,
			LogicalBytes: logicalBytes, CreatedAt: time.Now().UTC(),
		},
		Root: object, BaseRoot: base,
	}, nil
}

// DescribeRemoteSnapshot returns the immutable root descriptor for branchID
// without writing a staging directory or walking the filesystem tree.
func (r *Repository) DescribeRemoteSnapshot(branchID string) (RemoteSnapshotDescriptor, error) {
	if r == nil || r.path == "" {
		return RemoteSnapshotDescriptor{}, errors.New("remote snapshot description requires a manager-side repository")
	}
	branch, err := r.Branch(branchID)
	if err != nil {
		return RemoteSnapshotDescriptor{}, err
	}
	info := r.Info()
	root, ok := r.graph.Root(graphRootName(branchID))
	if !ok {
		return RemoteSnapshotDescriptor{}, fmt.Errorf("branch %q has no snapshot graph root", branchID)
	}
	rootObject, ok := r.graph.Object(root)
	if !ok || rootObject.State != ttcsnapshot.ObjectLive || rootObject.ID.Kind != ttcsnapshot.ObjectKindMetadata {
		return RemoteSnapshotDescriptor{}, errors.New("remote filesystem graph omits its live root metadata")
	}
	logicalBytes := branch.RemoteLogicalBytes
	if !rootObject.Deferred {
		logicalBytes, err = r.graph.FilesystemBulkBytes(root)
		if err != nil {
			return RemoteSnapshotDescriptor{}, fmt.Errorf("reading filesystem byte aggregate: %w", err)
		}
	}
	var baseRoot ttcsnapshot.ObjectID
	if branch.BaseRoot != "" {
		baseRoot, ok = r.graph.Root(graphBaseRootName(branchID))
		if !ok || baseRoot.Kind != ttcsnapshot.ObjectKindMetadata {
			return RemoteSnapshotDescriptor{}, fmt.Errorf("branch %q has no valid diff base root", branchID)
		}
	}
	return RemoteSnapshotDescriptor{
		Snapshot: SnapshotInfo{
			FormatVersion: remoteSnapshotFormatVersion,
			RepositoryID:  info.ID,
			BranchID:      branch.ID,
			Root:          root.String(),
			NextInode:     info.NextInode,
			LogicalBytes:  logicalBytes,
			CreatedAt:     time.Now().UTC(),
		},
		Root: root, BaseRoot: baseRoot,
	}, nil
}

// ImportRemoteBranchDescriptor installs descriptor as a deferred immutable
// graph root without a temporary host directory or shared-storage write.
func (r *Repository) ImportRemoteBranchDescriptor(descriptor RemoteSnapshotDescriptor, targetBranch string) error {
	return r.importRemoteBranchDescriptor(descriptor, targetBranch, 0, 0)
}

// DescribePublishedSnapshot is DescribeRemoteSnapshot for a publication by
// PrepareBranchPublication: a root still in a shared image's catalog, it
// names by the image's own identity.
func (r *Repository) DescribePublishedSnapshot(branchID string) (RemoteSnapshotDescriptor, error) {
	descriptor, err := r.DescribeRemoteSnapshot(branchID)
	if err != nil {
		return RemoteSnapshotDescriptor{}, err
	}
	var mirrors map[ttcsnapshot.SnapshotID]struct{}
	if err := r.withLock(func() error {
		var err error
		mirrors, err = r.sharedCatalogOriginsLocked()
		return err
	}); err != nil {
		return RemoteSnapshotDescriptor{}, err
	}
	if descriptor.Root, _, err = r.publishedIdentity(mirrors, descriptor.Root); err != nil {
		return RemoteSnapshotDescriptor{}, err
	}
	descriptor.Snapshot.Root = descriptor.Root.String()
	if !descriptor.BaseRoot.IsZero() {
		if descriptor.BaseRoot, _, err = r.publishedIdentity(mirrors, descriptor.BaseRoot); err != nil {
			return RemoteSnapshotDescriptor{}, err
		}
	}
	return descriptor, nil
}

// ImportRemoteBranchDescriptorWithOrigins installs a deferred root using
// exact authority-allocated working and catalog origins.
func (r *Repository) ImportRemoteBranchDescriptorWithOrigins(descriptor RemoteSnapshotDescriptor, targetBranch string, working, catalogWorking ttcsnapshot.SnapshotID) error {
	if working == 0 || catalogWorking == 0 || working == catalogWorking {
		return errors.New("clustered remote filesystem import requires two distinct working origins")
	}
	return r.importRemoteBranchDescriptor(descriptor, targetBranch, working, catalogWorking)
}

func (r *Repository) importRemoteBranchDescriptor(descriptor RemoteSnapshotDescriptor, targetBranch string, externalWorking, externalCatalog ttcsnapshot.SnapshotID) error {
	if err := validateName(targetBranch, "branch"); err != nil {
		return err
	}
	snapshot := descriptor.Snapshot
	if snapshot.FormatVersion != remoteSnapshotFormatVersion || !validID(snapshot.RepositoryID) || snapshot.NextInode <= rootInode ||
		descriptor.Root.String() != snapshot.Root || descriptor.Root.Kind != ttcsnapshot.ObjectKindMetadata ||
		(!descriptor.BaseRoot.IsZero() && descriptor.BaseRoot.Kind != ttcsnapshot.ObjectKindMetadata) {
		return errors.New("invalid remote graph snapshot descriptor")
	}
	return r.withLock(func() error {
		if _, err := r.readBranch(targetBranch); err == nil {
			return nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		working, catalogWorking := externalWorking, externalCatalog
		var err error
		if working == 0 {
			working, err = r.graph.AllocateWorking()
			if err == nil {
				catalogWorking, err = r.graph.AllocateWorking()
			}
		} else {
			err = r.graph.AdoptWorking(working)
			if err == nil {
				err = r.graph.AdoptWorking(catalogWorking)
			}
		}
		if err != nil {
			return err
		}
		if snapshot.NextInode > r.info.NextInode {
			r.info.NextInode = snapshot.NextInode
			write := writeJSONAtomic
			if r.unsynced {
				write = writeJSONUnsynced
			}
			if err := write(filepath.Join(r.path, "staging"), filepath.Join(r.path, "volume.json"), r.info); err != nil {
				return err
			}
		}
		// A deferred catalog is a local expansion namespace, not merely the
		// identity of the foreign root. Independent imports of the same foreign
		// root may coexist in one repository (for example, remote fan-out into
		// sibling branches). They have distinct range streams and distinct
		// catalog-working origins. Reusing the repository/root pair would make
		// ImportDeferredFilesystemRoot reuse an object owned by the first
		// origin, leaving the later origin empty and eligible for collection;
		// it would also make the later resolver replace the first one. Include
		// the never-reused expansion origin to keep both ownership and resolver
		// lifetime exact. Local forks continue to share this catalog string and
		// its expansion origin intentionally.
		catalog := fmt.Sprintf("%s:%s:%d", snapshot.RepositoryID, snapshot.Root, catalogWorking)
		root, err := r.graph.ImportDeferredFilesystemRoot(catalogWorking, graphRootName(targetBranch), catalog, descriptor.Root)
		if err != nil {
			return err
		}
		var baseRoot ttcsnapshot.ObjectID
		if !descriptor.BaseRoot.IsZero() {
			baseRoot, err = r.graph.ImportDeferredFilesystemRoot(catalogWorking, graphBaseRootName(targetBranch), catalog, descriptor.BaseRoot)
			if err != nil {
				return err
			}
		}
		branch := Branch{ID: targetBranch, Root: root.String(), RemoteCatalog: catalog, RemoteCatalogSnapshot: uint64(catalogWorking), RemoteLogicalBytes: snapshot.LogicalBytes, RemoteShared: descriptor.Shared, WorkingSnapshot: uint64(working), Generation: 1, CreatedAt: time.Now().UTC()}
		if !baseRoot.IsZero() {
			branch.BaseRoot = baseRoot.String()
		}
		return r.writeBranch(branch)
	})
}

// ExportSnapshot writes the immutable metadata and regular-file objects
// reachable from branch into a new directory. It never serializes unrelated
// branches.
func (r *Repository) ExportSnapshot(branchID, destination string) (SnapshotInfo, error) {
	return r.exportSnapshot(branchID, destination)
}

func (r *Repository) exportSnapshot(branchID, destination string) (SnapshotInfo, error) {
	if r == nil || r.path == "" {
		return SnapshotInfo{}, errors.New("snapshot export requires a manager-side repository")
	}
	branch, err := r.Branch(branchID)
	if err != nil {
		return SnapshotInfo{}, err
	}
	info := r.Info()
	snapshot := SnapshotInfo{
		FormatVersion: snapshotFormatVersion,
		RepositoryID:  info.ID,
		BranchID:      branch.ID,
		Root:          branch.Root,
		NextInode:     info.NextInode,
		CreatedAt:     time.Now().UTC(),
	}
	root, err := ttcsnapshot.ParseObjectID(branch.Root)
	if err != nil {
		return SnapshotInfo{}, fmt.Errorf("parsing filesystem graph root: %w", err)
	}
	snapshot.LogicalBytes, err = r.graph.FilesystemBulkBytes(root)
	if err != nil {
		return SnapshotInfo{}, fmt.Errorf("reading filesystem byte aggregate: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(destination), 0700); err != nil {
		return SnapshotInfo{}, fmt.Errorf("creating snapshot parent directory: %w", err)
	}
	if err := os.Mkdir(destination, 0700); err != nil {
		return SnapshotInfo{}, err
	}
	keep := false
	defer func() {
		if !keep {
			_ = os.RemoveAll(destination)
		}
	}()
	if err := os.Mkdir(filepath.Join(destination, "objects"), 0700); err != nil {
		return SnapshotInfo{}, err
	}
	state, err := r.metadataForBranch(branch)
	if err != nil {
		return SnapshotInfo{}, err
	}
	if err := r.completeMetadata(state); err != nil {
		return SnapshotInfo{}, err
	}
	state.mu.RLock()
	defer state.mu.RUnlock()
	metadata := snapshotMetadata{
		Inodes:  make([]snapshotInode, 0, len(state.inodes)),
		Entries: make([]snapshotDirectoryEntry, 0, len(state.entries)),
	}
	objects := make(map[string]int64)
	for _, inode := range state.inodes {
		metadata.Inodes = append(metadata.Inodes, snapshotInode{Inode: inode})
		if inode.Object != "" {
			if !validObjectID(inode.Object) {
				return SnapshotInfo{}, fmt.Errorf("inode %d has invalid object ID %q", inode.Number, inode.Object)
			}
			objects[inode.Object] = inode.Size
		}
	}
	for key, entry := range state.entries {
		metadata.Entries = append(metadata.Entries, snapshotDirectoryEntry{Parent: key.Parent, DirectoryEntry: entry})
	}
	sort.Slice(metadata.Inodes, func(i, j int) bool { return metadata.Inodes[i].Number < metadata.Inodes[j].Number })
	sort.Slice(metadata.Entries, func(i, j int) bool {
		if metadata.Entries[i].Parent != metadata.Entries[j].Parent {
			return metadata.Entries[i].Parent < metadata.Entries[j].Parent
		}
		return metadata.Entries[i].Name < metadata.Entries[j].Name
	})
	if metadata.holdAsBytes() {
		snapshot.FormatVersion = snapshotBytesFormatVersion
	}
	if err := writeJSONAtomic(destination, filepath.Join(destination, "metadata.json"), metadata); err != nil {
		return SnapshotInfo{}, err
	}

	objectIDs := make([]string, 0, len(objects))
	for id := range objects {
		objectIDs = append(objectIDs, id)
	}
	sort.Strings(objectIDs)
	local := objectIDs[:0:0]
	for _, id := range objectIDs {
		if r.pendingReader != nil {
			source, pending, err := r.remoteSourceObject(id)
			if err != nil {
				return SnapshotInfo{}, err
			}
			if pending {
				if err := r.exportPendingObject(source, objects[id], filepath.Join(destination, "objects", id)); err != nil {
					return SnapshotInfo{}, fmt.Errorf("exporting remote object %q: %w", id, err)
				}
				continue
			}
		}
		if err := r.ensureObjectRange(id, objects[id], 0, objects[id]); err != nil {
			return SnapshotInfo{}, fmt.Errorf("materializing remote object %q: %w", id, err)
		}
		local = append(local, id)
	}
	if err := r.exportSnapshotObjects(local, filepath.Join(destination, "objects")); err != nil {
		return SnapshotInfo{}, err
	}
	if err := writeJSONAtomic(destination, filepath.Join(destination, "snapshot.json"), snapshot); err != nil {
		return SnapshotInfo{}, err
	}
	keep = true
	return snapshot, nil
}

// exportPendingObject writes to destination the size bytes of source, an
// object still to come from its source, through the repository's reader of
// pending objects; see ReadPendingObjectsFrom.
func (r *Repository) exportPendingObject(source string, size int64, destination string) error {
	file, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	// The source sends a sparse file's holes as zeros, which stay holes.
	_, copyErr := sparsefile.Copy(file, io.NewSectionReader(objectRangeReaderAt{reader: r.pendingReader, object: source}, 0, size), size)
	if closeErr := file.Close(); copyErr == nil {
		copyErr = closeErr
	}
	return copyErr
}

// exportSnapshotObjects stages immutable, already-local branch objects
// concurrently. The
// exported directory is an intermediate representation: checkpoint.Pack()
// fsyncs the atomically published archive, so flushing every individual APFS
// clone here adds no durability and makes large package trees prohibitively
// slow. Importing a snapshot still requests durable object copies below.
func (r *Repository) exportSnapshotObjects(objectIDs []string, destination string) error {
	workers := min(runtime.GOMAXPROCS(0), 16)
	if workers > len(objectIDs) {
		workers = len(objectIDs)
	}
	if workers == 0 {
		return nil
	}

	var next atomic.Uint64
	var failed atomic.Bool
	var firstErr error
	var errOnce sync.Once
	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			for !failed.Load() {
				index := int(next.Add(1) - 1)
				if index >= len(objectIDs) {
					return
				}
				id := objectIDs[index]
				source := filepath.Join(r.path, r.objectPath(id))
				if err := snapshotCopyFile(source, filepath.Join(destination, id), r.copyMode == CopyModeReflink, false); err != nil {
					errOnce.Do(func() {
						firstErr = fmt.Errorf("copying object %q: %w", id, err)
						failed.Store(true)
					})
					return
				}
			}
		}()
	}
	wg.Wait()
	return firstErr
}

// ImportPrivateSnapshot creates a private repository and installs snapshot as
// its main branch. The new repository has a new identity; RestoreID reconnects
// checkpoint state to it.
func (m *Manager) ImportPrivateSnapshot(path, name, source string) (*Repository, SnapshotInfo, error) {
	return m.importPrivateSnapshot(path, name, source, 0)
}

// ImportPrivateSnapshotWithOrigin is ImportPrivateSnapshot for a clustered
// repository, whose working origin the cluster authority allocated.
func (m *Manager) ImportPrivateSnapshotWithOrigin(path, name, source string, working ttcsnapshot.SnapshotID) (*Repository, SnapshotInfo, error) {
	if working == 0 {
		return nil, SnapshotInfo{}, errors.New("clustered repository requires an allocated working snapshot origin")
	}
	return m.importPrivateSnapshot(path, name, source, working)
}

func (m *Manager) importPrivateSnapshot(path, name, source string, working ttcsnapshot.SnapshotID) (*Repository, SnapshotInfo, error) {
	repository, err := m.createPrivate(path, name, working)
	if err != nil {
		return nil, SnapshotInfo{}, err
	}
	if snapshot, err := repository.importSnapshot(source); err != nil {
		repository.Close()
		_ = os.RemoveAll(path)
		return nil, SnapshotInfo{}, err
	} else {
		return repository, snapshot, nil
	}
}

// ImportPrivateRemoteDescriptor creates a private repository whose first
// branch is backed by descriptor.
func (m *Manager) ImportPrivateRemoteDescriptor(path, name string, descriptor RemoteSnapshotDescriptor, targetBranch string) (*Repository, error) {
	return m.importPrivateRemoteDescriptor(path, name, descriptor, targetBranch, 0, 0)
}

// ImportPrivateRemoteDescriptorWithOrigins creates a clustered private
// repository and deferred branch using exact branch and catalog origins
// allocated by the authority. No dummy main branch or local snapshot origin is created.
func (m *Manager) ImportPrivateRemoteDescriptorWithOrigins(path, name string, descriptor RemoteSnapshotDescriptor, targetBranch string, working, catalogWorking ttcsnapshot.SnapshotID) (*Repository, error) {
	if working == 0 || catalogWorking == 0 || working == catalogWorking {
		return nil, errors.New("clustered private remote import requires two distinct working origins")
	}
	return m.importPrivateRemoteDescriptor(path, name, descriptor, targetBranch, working, catalogWorking)
}

func (m *Manager) importPrivateRemoteDescriptor(path, name string, descriptor RemoteSnapshotDescriptor, targetBranch string, working, catalogWorking ttcsnapshot.SnapshotID) (*Repository, error) {
	if err := validateName(targetBranch, "branch"); err != nil {
		return nil, err
	}
	path = filepath.Clean(path)
	if _, err := os.Lstat(path); err == nil {
		return nil, fmt.Errorf("private repository path %q already exists", path)
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	parent := filepath.Dir(path)
	if err := os.MkdirAll(parent, 0700); err != nil {
		return nil, err
	}
	stage, err := os.MkdirTemp(parent, "."+filepath.Base(path)+".remote-import-")
	if err != nil {
		return nil, err
	}
	if err := os.Remove(stage); err != nil {
		return nil, err
	}
	keepStage := false
	defer func() {
		if !keepStage {
			_ = os.RemoveAll(stage)
		}
	}()
	for _, dir := range []string{stage, filepath.Join(stage, "staging"), filepath.Join(stage, "branches"), filepath.Join(stage, "graph"), filepath.Join(stage, "data")} {
		if err := os.Mkdir(dir, 0700); err != nil {
			return nil, fmt.Errorf("creating remote volume repository: %w", err)
		}
	}
	id, err := randomID()
	if err != nil {
		return nil, err
	}
	info := VolumeInfo{ID: id, Name: name, CreatedAt: time.Now().UTC(), NextInode: rootInode + 1, Clustered: working != 0}
	// As createAt makes a repository, the stage is made without a sync, and
	// made durable at once before its rename publishes it: its files and
	// directories synced one after another took thirteen syncs, 31 ms of a
	// cluster's start of a stopped branch on another node.
	repository, err := m.openNewPath(stage, info)
	if err != nil {
		return nil, err
	}
	if err := writeJSONUnsynced(filepath.Join(stage, "staging"), filepath.Join(stage, "volume.json"), info); err != nil {
		repository.Close()
		return nil, err
	}
	var importErr error
	if working == 0 {
		importErr = repository.ImportRemoteBranchDescriptor(descriptor, targetBranch)
	} else {
		importErr = repository.ImportRemoteBranchDescriptorWithOrigins(descriptor, targetBranch, working, catalogWorking)
	}
	if importErr == nil {
		importErr = os.WriteFile(filepath.Join(stage, "format"), []byte(strconv.Itoa(formatVersion)+"\n"), 0600)
	}
	if importErr == nil {
		importErr = repository.SyncMetadata()
	}
	if importErr == nil {
		if importErr = syncTree(stage); importErr == nil {
			repository.graph.Synced()
			repository.unsynced = false
		}
	}
	closeErr := repository.Close()
	if importErr != nil || closeErr != nil {
		return nil, errors.Join(importErr, closeErr)
	}
	if err := os.Rename(stage, path); err != nil {
		return nil, err
	}
	keepStage = true
	repository, err = m.OpenPrivate(path)
	if err != nil {
		_ = os.RemoveAll(path)
		return nil, err
	}
	return repository, nil
}

// ImportSnapshot creates a catalogued managed volume from snapshot.
func (m *Manager) ImportSnapshot(name, source string) (*Repository, SnapshotInfo, error) {
	return m.importSnapshot(name, source, 0)
}

// ImportSnapshotWithOrigin is ImportSnapshot for a clustered volume, whose
// working origin the cluster authority allocated.
func (m *Manager) ImportSnapshotWithOrigin(name, source string, working ttcsnapshot.SnapshotID) (*Repository, SnapshotInfo, error) {
	if working == 0 {
		return nil, SnapshotInfo{}, errors.New("clustered repository requires an allocated working snapshot origin")
	}
	return m.importSnapshot(name, source, working)
}

func (m *Manager) importSnapshot(name, source string, working ttcsnapshot.SnapshotID) (*Repository, SnapshotInfo, error) {
	repository, err := m.create(name, working)
	if err != nil {
		return nil, SnapshotInfo{}, err
	}
	path := repository.path
	if snapshot, err := repository.importSnapshot(source); err != nil {
		repository.Close()
		_ = os.RemoveAll(path)
		return nil, SnapshotInfo{}, err
	} else {
		return repository, snapshot, nil
	}
}

func (r *Repository) importSnapshot(source string) (SnapshotInfo, error) {
	var snapshot SnapshotInfo
	err := r.withLock(func() error {
		var err error
		snapshot, err = r.importPortableSnapshotMode(source, mainBranch)
		return err
	})
	return snapshot, err
}

func (r *Repository) importPortableSnapshotMode(source, targetBranch string) (SnapshotInfo, error) {
	if err := requireSnapshotDirectory(source); err != nil {
		return SnapshotInfo{}, err
	}
	snapshotPath := filepath.Join(source, "snapshot.json")
	if err := requireSnapshotRegularFile(snapshotPath); err != nil {
		return SnapshotInfo{}, err
	}
	var snapshot SnapshotInfo
	if err := readJSON(snapshotPath, &snapshot); err != nil {
		return SnapshotInfo{}, err
	}
	if (snapshot.FormatVersion != snapshotFormatVersion && snapshot.FormatVersion != snapshotBytesFormatVersion) || !validID(snapshot.RepositoryID) || snapshot.Root == "" || snapshot.NextInode <= rootInode {
		return SnapshotInfo{}, fmt.Errorf("invalid TTC volume snapshot metadata %+v", snapshot)
	}
	metadataPath := filepath.Join(source, "metadata.json")
	if err := requireSnapshotRegularFile(metadataPath); err != nil {
		return SnapshotInfo{}, err
	}
	var metadata snapshotMetadata
	if err := readJSON(metadataPath, &metadata); err != nil {
		return SnapshotInfo{}, err
	}
	if err := metadata.restoreFromBytes(); err != nil {
		return SnapshotInfo{}, err
	}
	inodes := make(map[uint64]Inode, len(metadata.Inodes))
	objects := make(map[string]int64)
	for _, inode := range metadata.Inodes {
		if inode.Number == 0 || inode.Type == "" {
			return SnapshotInfo{}, fmt.Errorf("invalid snapshot inode %+v", inode.Inode)
		}
		if _, exists := inodes[inode.Number]; exists {
			return SnapshotInfo{}, fmt.Errorf("duplicate snapshot inode %d", inode.Number)
		}
		inodes[inode.Number] = inode.Inode
		if inode.Object != "" {
			if !validObjectID(inode.Object) {
				return SnapshotInfo{}, fmt.Errorf("inode %d has invalid object ID %q", inode.Number, inode.Object)
			}
			if previous, ok := objects[inode.Object]; ok && previous != inode.Size {
				return SnapshotInfo{}, fmt.Errorf("object %q has inconsistent sizes %d and %d", inode.Object, previous, inode.Size)
			}
			objects[inode.Object] = inode.Size
		}
	}
	if _, ok := inodes[rootInode]; !ok {
		return SnapshotInfo{}, errors.New("snapshot omits root inode")
	}
	seenEntries := make(map[metadataEntryKey]struct{}, len(metadata.Entries))
	for _, entry := range metadata.Entries {
		key := metadataEntryKey{Parent: entry.Parent, Name: entry.Name}
		if validateEntryName(entry.Name) != nil || entry.Parent == 0 || entry.Inode == 0 {
			return SnapshotInfo{}, fmt.Errorf("invalid snapshot directory entry %+v", entry)
		}
		if _, ok := inodes[entry.Parent]; !ok {
			return SnapshotInfo{}, fmt.Errorf("directory entry %q has missing parent inode %d", entry.Name, entry.Parent)
		}
		if _, ok := inodes[entry.Inode]; !ok {
			return SnapshotInfo{}, fmt.Errorf("directory entry %q has missing inode %d", entry.Name, entry.Inode)
		}
		if _, exists := seenEntries[key]; exists {
			return SnapshotInfo{}, fmt.Errorf("duplicate directory entry %d/%q", entry.Parent, entry.Name)
		}
		seenEntries[key] = struct{}{}
	}
	objectsDir := filepath.Join(source, "objects")
	if err := requireSnapshotDirectory(objectsDir); err != nil {
		return SnapshotInfo{}, err
	}
	branch, err := r.readBranch(targetBranch)
	if errors.Is(err, os.ErrNotExist) {
		working, allocErr := r.graph.AllocateWorking()
		if allocErr != nil {
			return SnapshotInfo{}, allocErr
		}
		branch = Branch{ID: targetBranch, WorkingSnapshot: uint64(working), Generation: 1, CreatedAt: time.Now().UTC()}
	} else if err != nil {
		return SnapshotInfo{}, err
	}
	if err := r.importGraphFiles(&metadata, objectsDir, objects, ttcsnapshot.SnapshotID(branch.WorkingSnapshot)); err != nil {
		return SnapshotInfo{}, err
	}
	r.info.NextInode = snapshot.NextInode
	if err := writeJSONAtomic(filepath.Join(r.path, "staging"), filepath.Join(r.path, "volume.json"), r.info); err != nil {
		return SnapshotInfo{}, err
	}
	state := newBranchMetadata(branch)
	const transactionOps = 1000
	ops := make([]metadataOp, 0, transactionOps)
	flush := func() error {
		if len(ops) == 0 {
			return nil
		}
		if err := r.commitMetadata(&branch, state, ops); err != nil {
			return err
		}
		ops = ops[:0]
		return nil
	}
	for i := range metadata.Inodes {
		ops = append(ops, metadataOp{Kind: metadataSetInode, Inode: &metadata.Inodes[i].Inode})
		if len(ops) == cap(ops) {
			if err := flush(); err != nil {
				return SnapshotInfo{}, err
			}
		}
	}
	for i := range metadata.Entries {
		item := &metadata.Entries[i]
		ops = append(ops, metadataOp{Kind: metadataSetEntry, Parent: item.Parent, Entry: &item.DirectoryEntry})
		if len(ops) == cap(ops) {
			if err := flush(); err != nil {
				return SnapshotInfo{}, err
			}
		}
	}
	if err := flush(); err != nil {
		return SnapshotInfo{}, err
	}
	if err := r.flushMetadataBatchLocked(targetBranch); err != nil {
		return SnapshotInfo{}, err
	}
	state.mu.RLock()
	branch = state.branch
	state.mu.RUnlock()
	if err := r.writeBranch(branch); err != nil {
		return SnapshotInfo{}, err
	}
	return snapshot, nil
}

// importGraphFiles re-origins imported whole-file objects into the target
// repository's working snapshot.
// importCommitBatch is how many imported objects one journal transaction
// names.
const importCommitBatch = 512

func (r *Repository) importGraphFiles(metadata *snapshotMetadata, objectsDir string, objects map[string]int64, working ttcsnapshot.SnapshotID) error {
	translated := make(map[string]string, len(objects))
	keys := make([]string, 0, len(objects))
	for source := range objects {
		keys = append(keys, source)
	}
	sort.Strings(keys)
	// The objects are installed without a durability barrier each, made
	// durable together, and only then named by the journal, a batch of them
	// per transaction: a sync and a journal commit per object made a
	// restore of a 400 MB checkpoint, 2,600 objects, take 17 s. The graph
	// mutation spans it all, so that no collector reclaims an object before
	// the journal names it.
	var reserved []ttcsnapshot.ReservedObject
	committed := 0
	err := r.data.WithGraphMutation(func() error {
		for _, source := range keys {
			size := objects[source]
			id, err := r.graph.ReserveObject(working, ttcsnapshot.ObjectKindFile)
			if err != nil {
				return err
			}
			file, err := os.Open(filepath.Join(objectsDir, source))
			if err != nil {
				return err
			}
			err = r.data.InstallDeferred(id, file, size)
			if closeErr := file.Close(); err == nil {
				err = closeErr
			}
			if err != nil {
				_ = r.data.Remove(id)
				return err
			}
			reserved = append(reserved, ttcsnapshot.ReservedObject{ID: id, Pin: graphConstructionPin(id), BulkLength: uint64(size)})
			translated[source] = id.String()
		}
		ids := make([]ttcsnapshot.ObjectID, len(reserved))
		for i := range reserved {
			ids[i] = reserved[i].ID
		}
		// The journal must never name data that a crash could lose.
		if err := r.data.SyncObjects(ids); err != nil {
			return err
		}
		for committed < len(reserved) {
			batch := reserved[committed:min(committed+importCommitBatch, len(reserved))]
			if err := r.graph.CommitReservedObjects(batch); err != nil {
				return err
			}
			committed += len(batch)
		}
		return nil
	})
	if err != nil {
		// What the journal names stays; the rest is nobody's.
		for _, object := range reserved[committed:] {
			_ = r.data.Remove(object.ID)
		}
		return err
	}
	for index := range metadata.Inodes {
		if target, ok := translated[metadata.Inodes[index].Object]; ok {
			metadata.Inodes[index].Object = target
			metadata.Inodes[index].DataGeneration = uint64(working)
		}
	}
	return nil
}

func snapshotCopyFile(source, destination string, reflink, durable bool) error {
	fd, err := unix.Open(source, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	src := os.NewFile(uintptr(fd), source)
	defer src.Close()
	dst, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	keep := false
	defer func() {
		if dst != nil {
			_ = dst.Close()
		}
		if !keep {
			_ = os.Remove(destination)
		}
	}()
	if reflink {
		if cloned, err := cloneFile(src, dst, unix.AT_FDCWD, destination); err == nil {
			dst = cloned
			if durable {
				if err := dst.Sync(); err != nil {
					return err
				}
			}
			keep = true
			return nil
		} else {
			dst = cloned
			if dst == nil {
				return err
			}
		}
	}
	// io.Copy copies within the kernel, but writes a hole's zeros: a
	// checkpoint staged each sparse file of a volume at its full size.
	info, err := src.Stat()
	if err != nil {
		return err
	}
	if sparsefile.MayHaveHoles(info) {
		err = sparsefile.CopyFile(dst, src, info.Size())
	} else {
		_, err = io.Copy(dst, src)
	}
	if err != nil {
		return err
	}
	if durable {
		if err := dst.Sync(); err != nil {
			return err
		}
	}
	keep = true
	return nil
}

func requireSnapshotDirectory(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("snapshot path %q is not a directory", path)
	}
	return nil
}

func requireSnapshotRegularFile(path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("snapshot path %q is not a regular file", path)
	}
	return nil
}
