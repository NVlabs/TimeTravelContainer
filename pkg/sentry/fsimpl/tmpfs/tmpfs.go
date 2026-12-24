// Copyright 2019 The gVisor Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package tmpfs provides an in-memory filesystem whose contents are
// application-mutable, consistent with Linux's tmpfs.
//
// Lock order:
//
//	filesystem.mu
//		inode.mu
//		  regularFileFD.offMu
//		    *** "memmap.Mappable/MappingIdentity locks" below this point
//		    regularFile.mapsMu
//		      *** "memmap.Mappable locks taken by Translate" below this point
//		      regularFile.dataMu
//		        fs.pagesUsedMu
//		    filesystem.ancestryMu
//		  directory.iterMu
package tmpfs

import (
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/atomicbitops"
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/log"
	"gvisor.dev/gvisor/pkg/sentry/checkpoint"
	"gvisor.dev/gvisor/pkg/sentry/kernel/auth"
	"gvisor.dev/gvisor/pkg/sentry/ktime"
	"gvisor.dev/gvisor/pkg/sentry/pgalloc"
	"gvisor.dev/gvisor/pkg/sentry/usage"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
	"gvisor.dev/gvisor/pkg/sentry/vfs/memxattr"
	"gvisor.dev/gvisor/pkg/sync"
	"gvisor.dev/gvisor/pkg/ttcvolume"
)

// Name is the default filesystem name.
const Name = "tmpfs"

// DiskVolumeName is TTC's persistent disk-backed managed-volume filesystem.
const DiskVolumeName = "ttcvol"

// Mount options for tmpfs.
const (
	optSize     = "size"
	optNrBlocks = "nr_blocks"
	optNrInodes = "nr_inodes"
	optMode     = "mode"
	optUID      = "uid"
	optGID      = "gid"
	optNoSwap   = "noswap"
	optHuge     = "huge"
)

// FilesystemType implements vfs.FilesystemType.
//
// +stateify savable
type FilesystemType struct{}

// DiskVolumeFilesystemType implements TTC's managed-volume filesystem.
//
// +stateify savable
type DiskVolumeFilesystemType struct{}

// DiskVolumeOptions configures a persistent managed-volume mount.
type DiskVolumeOptions struct {
	Repository *ttcvolume.Repository
	Branch     string
}

// +stateify savable
type diskVolumeState struct {
	ResourceID checkpoint.ResourceID
	Branch     string
	Repository *ttcvolume.Repository `state:"nosave"`
}

// filesystem implements vfs.FilesystemImpl.
//
// +stateify savable
type filesystem struct {
	vfsfs vfs.Filesystem

	// mf is used to allocate memory that stores regular file contents. mf is
	// immutable, except it is changed during restore.
	mf *pgalloc.MemoryFile `state:".(checkpoint.ResourceID)"`

	// clock is a realtime clock used to set timestamps in file operations.
	clock ktime.Clock

	// devMinor is the filesystem's minor device number. devMinor is immutable.
	devMinor uint32

	// mopts contains the tmpfs-specific mount options passed to this
	// filesystem. Immutable.
	mopts string

	// usage is the memory accounting category under which pages backing
	// files in this filesystem are accounted.
	usage usage.MemoryKind

	// huge is true if regular files in this filesystem may be hugepage-backed,
	// as the files backing shared anonymous mappings are. Immutable.
	huge bool

	// mu serializes changes to the Dentry tree.
	mu filesystemRWMutex `state:"nosave"`

	// ancestryMu additionally protects dentry.parent and dentry.name as
	// required by genericfstree.
	ancestryMu sync.RWMutex `state:"nosave"`

	// liveForkMu protects liveForkFiles. The registry includes unlinked files
	// that remain reachable through an FD or mapping.
	liveForkMu    sync.Mutex                `state:"nosave"`
	liveForkFiles map[*regularFile]struct{} `state:"nosave"`
	// diskForkFiles is the subset whose runtime-local mappings have been
	// touched since the last seal. Only these files need invalidation before
	// the repository advances to a new immutable root; a file's I/O cache
	// goes stale with diskIOGeneration instead.
	diskForkFiles map[*regularFile]struct{} `state:"nosave"`
	// diskIOGeneration counts the live forks that sealed the volume's working
	// objects. A file's I/O cache opened in an earlier one is stale (see
	// regularFile.diskIOGeneration): a fork no longer closes each of them,
	// which it did with the source stopped, 0.9 s after 200,000 files were
	// written.
	diskIOGeneration atomicbitops.Uint64 `state:"nosave"`
	// diskAheadFiles are the files that have written zeros to their objects
	// past their sizes, which a capture cuts off first (see
	// regularFile.writeDiskAheadLocked). Protected by diskAheadMu.
	diskAheadMu    sync.Mutex                `state:"nosave"`
	diskAheadFiles map[*regularFile]struct{} `state:"nosave"`
	// diskAheadHost is whether writing zeros ahead pays on the host's file
	// system of the volume's objects: diskAheadUnknown until a file's first
	// write ahead looks, then diskAheadYes or diskAheadNo.
	diskAheadHost atomicbitops.Uint32 `state:"nosave"`
	// These maps index runtime-local host caches by immutable repository
	// object. Remote materialization must not lock every touched file merely to
	// discover which ones use one object: an unrelated file may be holding
	// mapsMu while it waits for the same remote transport, creating a lock
	// cycle. Protected by liveForkMu.
	diskMmapObjectFiles map[string]diskObjectFiles `state:"nosave"`
	diskIOObjectFiles   map[string]diskObjectFiles `state:"nosave"`

	nextInoMinusOne atomicbitops.Uint64 // accessed using atomic memory operations

	root *dentry

	maxFilenameLen int

	// maxSizeInPages is the maximum permissible size for the tmpfs in terms of pages.
	// This field is immutable.
	maxSizeInPages uint64

	// maxInodes is the maximum permissible number of inodes for the tmpfs.
	// If maxInodes == 0, there is no limit on the number of inodes.
	// This field is immutable.
	maxInodes uint64

	// pagesUsed is the number of pages used by this filesystem.
	pagesUsed atomicbitops.Uint64

	// diskBytes is the page-rounded logical size of regular files in a
	// persistent ttcvol branch. It is separate from pagesUsed because ttcvol
	// data pages are owned by host files, not the tmpfs MemoryFile.
	diskBytes atomicbitops.Uint64

	// diskBytesSaturated is true once diskBytes saturated; see
	// adjustDiskBytes.
	diskBytesSaturated atomicbitops.Bool `state:"nosave"`

	// inodesUsed is the number of inodes used by this filesystem.
	inodesUsed atomicbitops.Uint64

	// allowXattrPrefix is a set of xattr namespace prefixes that this
	// tmpfs mount will allow. It is immutable.
	allowXattrPrefix map[string]struct{}

	// ovlWhiteout is the shared overlay whiteout device. It is protected by mu.
	ovlWhiteout *deviceFile

	// diskVolume is non-nil for TTC-managed persistent volumes.
	diskVolume *diskVolumeState

	// unregisterMaterializationHook removes this filesystem's backing-cache
	// invalidation hook from diskVolume.Repository. It is runtime-local state.
	unregisterMaterializationHook func() `state:"nosave"`

	// diskInodes preserves inode identity for the subset of persistent objects
	// currently instantiated by paths, file descriptions, mappings, mounts, or
	// watches. The repository owns the complete namespace; this cache is rebuilt
	// after restore and is intentionally not serialized.
	diskInodesMu sync.Mutex        `state:"nosave"`
	diskInodes   map[uint64]*inode `state:"nosave"`
	// diskDirtyMu protects the exact sets of metadata changed since the last
	// repository publication. Lifecycle barriers consume these sets directly;
	// they never scan all instantiated inodes or regular files.
	diskDirtyMu     sync.Mutex                `state:"nosave"`
	diskDirtyInodes map[*inode]struct{}       `state:"nosave"`
	diskDirtyFiles  map[*regularFile]struct{} `state:"nosave"`

	// diskSaveDentries contains only namespace entries carrying runtime state
	// outside the persistent repository, such as an open file description,
	// cwd, mount, watch, or bound socket. It permits save preparation to build
	// the serialized namespace in O(number of live runtime references * path
	// depth), independent of the total cached directory tree.
	diskSaveMu       sync.Mutex           `state:"nosave"`
	diskSaveDentries map[*dentry]struct{} `state:"nosave"`

	// diskSaveChildren temporarily holds the complete runtime namespace cache
	// while state serialization sees only entries carrying live runtime state.
	diskSaveChildren map[*directory]map[string]*dentry `state:"nosave"`
}

// AllocatedBytes returns the logical number of bytes allocated by this tmpfs.
// It intentionally reports branch-local logical usage after a live fork even
// when the underlying MemoryFile pages are physically shared copy-on-write.
func (fs *filesystem) AllocatedBytes() uint64 {
	if fs.diskVolume != nil {
		return fs.diskBytes.Load()
	}
	return fs.pagesUsed.Load() * hostarch.PageSize
}

// Name implements vfs.FilesystemType.Name.
func (FilesystemType) Name() string {
	return Name
}

// Name implements vfs.FilesystemType.Name.
func (DiskVolumeFilesystemType) Name() string {
	return DiskVolumeName
}

// Release implements vfs.FilesystemType.Release.
func (FilesystemType) Release(ctx context.Context) {}

// Release implements vfs.FilesystemType.Release.
func (DiskVolumeFilesystemType) Release(ctx context.Context) {}

// FilesystemOpts is used to pass configuration data to tmpfs.
//
// +stateify savable
type FilesystemOpts struct {
	// RootFileType is the FileType of the filesystem root. Valid values
	// are: S_IFDIR, S_IFREG, and S_IFLNK. Defaults to S_IFDIR.
	RootFileType uint16

	// RootSymlinkTarget is the target of the root symlink. Only valid if
	// RootFileType == S_IFLNK.
	RootSymlinkTarget string

	// FilesystemType allows setting a different FilesystemType for this
	// tmpfs filesystem. This allows tmpfs to "impersonate" other
	// filesystems, like ramdiskfs and cgroupfs.
	FilesystemType vfs.FilesystemType

	// Usage is the memory accounting category under which pages backing files in
	// the filesystem are accounted.
	Usage *usage.MemoryKind

	// MaxFilenameLen is the maximum filename length allowed by the tmpfs.
	MaxFilenameLen int

	// MemoryFile is the memory file that will be used to store file data. If
	// this is nil, then MemoryFileFromContext() is used.
	MemoryFile *pgalloc.MemoryFile

	// DisableDefaultSizeLimit disables setting a default size limit. In Linux,
	// SB_KERNMOUNT has this effect on tmpfs mounts; see mm/shmem.c:shmem_fill_super().
	DisableDefaultSizeLimit bool

	// AllowXattrPrefix is a set of xattr namespace prefixes that this
	// tmpfs mount will allow.
	AllowXattrPrefix []string

	// SourceTar is the source tar file to be untarred into the tmpfs.
	// Ownership is transferred to GetFilesystem, whether or not it returns an
	// error. If SourceTarFSCheckpoint is true, SourceTar was produced by a
	// call to FSCheckpoint, and the caller is responsible for restoring
	// MemoryFile's contents; otherwise, SourceTar was produced by a call to
	// TarWrite.
	SourceTar             io.ReadCloser
	SourceTarFSCheckpoint bool

	// DiskVolume selects TTC's persistent repository for namespace metadata
	// and regular-file contents.
	DiskVolume *DiskVolumeOptions `state:"nosave"`
}

// Amount of total physical RAM, in bytes. It is immutable after initialization.
var totalHostMem uint64

// SetTotalHostMem tells the tmpfs implementation how much physical RAM is available,
// which is used to calculate size limits for tmpfs mounts. For tmpfs mounts that do
// not specify a size= mount option, the default is 50% of the available memory.
// Userspace can also specify a percentage in terms of this value.
func SetTotalHostMem(hostMem uint64) {
	totalHostMem = hostMem
}

func getDefaultSizeLimit(disable bool) uint64 {
	// As per tmpfs(5), the default size limit is 50% of total physical RAM.
	// See mm/shmem.c:shmem_default_max_blocks().
	defaultSizeLimit := totalHostMem / 2

	if disable || defaultSizeLimit == 0 {
		// The size limit is used to populate statfs(2) results. If Linux tmpfs is
		// mounted with no size option, then statfs(2) returns f_blocks == f_bfree
		// == f_bavail == 0. However, many applications treat this as having a size
		// limit of 0. To work around this, return a very large but non-zero size
		// limit, chosen to ensure that it does not overflow int64.
		return math.MaxInt64
	}
	return defaultSizeLimit
}

func getDefaultInodeLimit(disable bool) uint64 {
	if disable {
		return 0
	}

	return (totalHostMem >> hostarch.PageShift) / 2
}

// GetFilesystem implements vfs.FilesystemType.GetFilesystem.
func (fstype DiskVolumeFilesystemType) GetFilesystem(ctx context.Context, vfsObj *vfs.VirtualFilesystem, creds *auth.Credentials, source string, opts vfs.GetFilesystemOptions) (*vfs.Filesystem, *vfs.Dentry, error) {
	tmpfsOpts, ok := opts.InternalData.(FilesystemOpts)
	if !ok || tmpfsOpts.DiskVolume == nil {
		return nil, nil, linuxerr.EINVAL
	}
	tmpfsOpts.FilesystemType = &fstype
	opts.InternalData = tmpfsOpts
	return FilesystemType{}.GetFilesystem(ctx, vfsObj, creds, source, opts)
}

// GetFilesystem implements vfs.FilesystemType.GetFilesystem.
func (fstype FilesystemType) GetFilesystem(ctx context.Context, vfsObj *vfs.VirtualFilesystem, creds *auth.Credentials, _ string, opts vfs.GetFilesystemOptions) (*vfs.Filesystem, *vfs.Dentry, error) {
	mf := pgalloc.MemoryFileFromContext(ctx)
	if mf == nil {
		panic("CtxMemoryFile returned nil")
	}
	rootFileType := uint16(linux.S_IFDIR)
	disableDefaultSizeLimit := false
	newFSType := vfs.FilesystemType(&fstype)

	// By default we support only "trusted", "user", and "system" namespaces.
	// Linux also supports "security".
	allowXattrPrefix := map[string]struct{}{
		linux.XATTR_TRUSTED_PREFIX: {},
		linux.XATTR_USER_PREFIX:    {},
		// Only the "security.capability" xattr is supported.
		linux.XATTR_SECURITY_PREFIX: {},
		// Only the system.posix_acl_access and system.posix_acl_default
		// xattrs are supported.
		linux.XATTR_SYSTEM_PREFIX: {},
	}

	tmpfsOpts, tmpfsOptsOk := opts.InternalData.(FilesystemOpts)
	if tmpfsOptsOk {
		if tmpfsOpts.RootFileType != 0 {
			rootFileType = tmpfsOpts.RootFileType
		}
		if tmpfsOpts.FilesystemType != nil {
			newFSType = tmpfsOpts.FilesystemType
		}
		disableDefaultSizeLimit = tmpfsOpts.DisableDefaultSizeLimit
		if tmpfsOpts.MemoryFile != nil {
			mf = tmpfsOpts.MemoryFile
		}
		for _, xattr := range tmpfsOpts.AllowXattrPrefix {
			allowXattrPrefix[xattr] = struct{}{}
		}
		if tmpfsOpts.SourceTar != nil {
			defer tmpfsOpts.SourceTar.Close()
		}
	}

	rootMode := linux.FileMode(0777)
	if rootFileType == linux.S_IFDIR {
		rootMode = 01777
	}

	maxSizeInPages := getDefaultSizeLimit(disableDefaultSizeLimit) >> hostarch.PageShift
	maxInodes := getDefaultInodeLimit(disableDefaultSizeLimit)
	rootKUID := creds.FilesystemKUID
	rootKGID := creds.FilesystemKGID
	huge := false

	printedOptsMap := make(map[string]string)

	for _, opt := range vfs.GenericParseMountOptionsOrdered(opts.Data) {
		key := opt.Key
		value := opt.Value

		switch key {
		case optSize:
			maxSizeInBytes, _, err := parseSize(value)
			if err != nil {
				ctx.Debugf("tmpfs.FilesystemType.GetFilesystem: parseSize() failed for size: %v", err)
				return nil, nil, linuxerr.EINVAL
			}
			var printedSize uint64
			if maxSizeInBytes > 0 {
				var ok bool
				maxSizeInPages, ok = hostarch.ToPagesRoundUp(maxSizeInBytes)
				if !ok {
					ctx.Warningf("tmpfs.FilesystemType.GetFilesystem: Pages RoundUp Overflow error")
					return nil, nil, linuxerr.EINVAL
				}
				printedSize = (maxSizeInPages*uint64(hostarch.PageSize) + 1023) / 1024
			} else {
				maxSizeInPages = math.MaxInt64
				printedSize = 0
			}
			printedOptsMap[optSize] = fmt.Sprintf("size=%vk", printedSize)

		case optNrBlocks:
			maxBlocks, percentageSpecified, err := parseSize(value)
			if percentageSpecified {
				ctx.Debugf("tmpfs.FilesystemType.GetFilesystem: percentage not allowed for nr_blocks")
				return nil, nil, linuxerr.EINVAL
			}
			if err != nil {
				ctx.Debugf("tmpfs.FilesystemType.GetFilesystem: parseSize() failed for nr_blocks: %v", err)
				return nil, nil, linuxerr.EINVAL
			}
			maxSizeInPages = maxBlocks
			printedSize := (maxSizeInPages*uint64(hostarch.PageSize) + 1023) / 1024
			printedOptsMap[optSize] = fmt.Sprintf("size=%vk", printedSize)

		case optNrInodes:
			var err error
			var percentageSpecified bool
			maxInodes, percentageSpecified, err = parseSize(value)
			if percentageSpecified {
				ctx.Debugf("tmpfs.FilesystemType.GetFilesystem: percentage not allowed for nr_inodes")
				return nil, nil, linuxerr.EINVAL
			}
			if err != nil {
				ctx.Debugf("tmpfs.FilesystemType.GetFilesystem: parseSize() failed for nr_inodes: %v", err)
				return nil, nil, linuxerr.EINVAL
			}
			printedOptsMap[optNrInodes] = fmt.Sprintf("nr_inodes=%v", maxInodes)

		case optMode:
			mode, err := strconv.ParseUint(value, 8, 32)
			if err != nil {
				ctx.Warningf("tmpfs.FilesystemType.GetFilesystem: invalid mode: %q", value)
				return nil, nil, linuxerr.EINVAL
			}
			rootMode = linux.FileMode(mode & 07777)
			printedOptsMap[optMode] = fmt.Sprintf("mode=%s", value)

		case optUID:
			uid, err := strconv.ParseUint(value, 10, 32)
			if err != nil {
				ctx.Warningf("tmpfs.FilesystemType.GetFilesystem: invalid uid: %q", value)
				return nil, nil, linuxerr.EINVAL
			}
			kuid := creds.UserNamespace.MapToKUID(auth.UID(uid))
			if !kuid.Ok() {
				ctx.Warningf("tmpfs.FilesystemType.GetFilesystem: unmapped uid: %d", uid)
				return nil, nil, linuxerr.EINVAL
			}
			rootKUID = kuid
			printedOptsMap[optUID] = fmt.Sprintf("uid=%s", value)

		case optGID:
			gid, err := strconv.ParseUint(value, 10, 32)
			if err != nil {
				ctx.Warningf("tmpfs.FilesystemType.GetFilesystem: invalid gid: %q", value)
				return nil, nil, linuxerr.EINVAL
			}
			kgid := creds.UserNamespace.MapToKGID(auth.GID(gid))
			if !kgid.Ok() {
				ctx.Warningf("tmpfs.FilesystemType.GetFilesystem: unmapped gid: %d", gid)
				return nil, nil, linuxerr.EINVAL
			}
			rootKGID = kgid
			printedOptsMap[optGID] = fmt.Sprintf("gid=%s", value)

		case optNoSwap:
			// Accept, but ignore, noswap.

		case optHuge:
			switch value {
			case "always", "within_size":
				// Fills allocate huge pages only for hugepage-aligned ranges
				// within a file's size, so these behave the same.
				huge = true
			case "never", "advise":
				// Hugepage advice on mappings isn't tracked, so advise can't
				// enable huge pages.
				huge = false
			default:
				ctx.Warningf("tmpfs.FilesystemType.GetFilesystem: invalid huge: %q", value)
				return nil, nil, linuxerr.EINVAL
			}
			if value != "never" {
				printedOptsMap[optHuge] = fmt.Sprintf("huge=%s", value)
			}

		default:
			ctx.Warningf("tmpfs.FilesystemType.GetFilesystem: unknown option: %s", key)
			return nil, nil, linuxerr.EINVAL
		}
	}

	var printedOpts []string
	for _, key := range []string{optSize, optNrInodes, optMode, optUID, optGID, optHuge} {
		if val, ok := printedOptsMap[key]; ok {
			printedOpts = append(printedOpts, val)
		}
	}

	devMinor, err := vfsObj.GetAnonBlockDevMinor()
	if err != nil {
		return nil, nil, err
	}
	clock := ktime.RealtimeClockFromContext(ctx)
	memUsage := usage.Tmpfs
	if tmpfsOpts.Usage != nil {
		memUsage = *tmpfsOpts.Usage
	}
	fs := filesystem{
		mf:               mf,
		clock:            clock,
		devMinor:         devMinor,
		mopts:            strings.Join(printedOpts, ","),
		usage:            memUsage,
		huge:             huge,
		maxFilenameLen:   linux.NAME_MAX,
		maxSizeInPages:   maxSizeInPages,
		maxInodes:        maxInodes,
		allowXattrPrefix: allowXattrPrefix,
		liveForkFiles:    make(map[*regularFile]struct{}),
	}
	if tmpfsOptsOk && tmpfsOpts.DiskVolume != nil {
		if tmpfsOpts.DiskVolume.Repository == nil {
			return nil, nil, errors.New("ttcvol requires a repository")
		}
		branch := tmpfsOpts.DiskVolume.Branch
		if branch == "" {
			branch = ttcvolume.MainBranch
		}
		info := tmpfsOpts.DiskVolume.Repository.Info()
		fs.diskVolume = &diskVolumeState{
			ResourceID: checkpoint.ResourceID{ContainerName: "ttc-volume", Path: info.ID},
			Branch:     branch,
			Repository: tmpfsOpts.DiskVolume.Repository,
		}
	}
	fs.vfsfs.Init(vfsObj, newFSType, &fs)
	if tmpfsOptsOk && tmpfsOpts.MaxFilenameLen > 0 {
		fs.maxFilenameLen = tmpfsOpts.MaxFilenameLen
	}

	var root *dentry
	if fs.diskVolume != nil {
		fs.registerDiskMaterializationHook()
		root, err = fs.loadDiskVolume(ctx)
		if err != nil {
			fs.vfsfs.DecRef(ctx)
			return nil, nil, fmt.Errorf("loading TTC volume %q branch %q: %w", fs.diskVolume.ResourceID.Path, fs.diskVolume.Branch, err)
		}
	} else {
		switch rootFileType {
		case linux.S_IFREG:
			inode, err := fs.newRegularFile(rootKUID, rootKGID, rootMode, nil /* parentDir */)
			if err != nil {
				return nil, nil, err
			}
			root = fs.newDentry(inode)
		case linux.S_IFLNK:
			inode, err := fs.newSymlink(rootKUID, rootKGID, rootMode, tmpfsOpts.RootSymlinkTarget, nil /* parentDir */)
			if err != nil {
				return nil, nil, err
			}
			root = fs.newDentry(inode)
		case linux.S_IFDIR:
			dirInode, err := fs.newDirectory(rootKUID, rootKGID, rootMode, nil /* parentDir */)
			if err != nil {
				return nil, nil, err
			}
			root = &dirInode.dentry
		default:
			fs.vfsfs.DecRef(ctx)
			return nil, nil, fmt.Errorf("invalid tmpfs root file type: %#o", rootFileType)
		}
	}
	fs.root = root

	if tmpfsOptsOk && tmpfsOpts.SourceTar != nil {
		var cb tarReaderCallbacks
		if tmpfsOpts.SourceTarFSCheckpoint {
			cb = &fsckptTarReaderCallbacks{fs: &fs}
		} else {
			cb = tarDefaultReaderCallbacks{}
		}
		timeUntarStart := time.Now()
		if err := fs.tarRead(ctx, tmpfsOpts.SourceTar, cb); err != nil {
			fs.vfsfs.DecRef(ctx)
			return nil, nil, err
		}
		ctx.Infof("tmpfs.filesystem: loaded SourceTar in %s", time.Since(timeUntarStart))
	}

	return &fs.vfsfs, &root.vfsd, nil
}

// LiveForkFilesystemEligibility implements vfs.FilesystemImplLiveForkExtension.
func (fs *filesystem) LiveForkFilesystemEligibility() vfs.LiveForkFilesystemEligibility {
	if fs.diskVolume != nil {
		return vfs.LiveForkFilesystemEligibility{
			// The repository descriptor is physically shared, but the mounted
			// filesystem is logically cloned: PrepareSave publishes a distinct
			// branch root and regular-file objects pass through first-writer
			// CoW before either branch may modify them.
			Decision:       vfs.LiveForkFilesystemClone,
			StableIdentity: fs.diskVolume.ResourceID.String(),
			SourceClass:    "ttc-managed-volume",
			Reason:         "persistent namespace root and regular-file objects are branch copy-on-write",
		}
	}
	return vfs.LiveForkFilesystemEligibility{Decision: vfs.LiveForkFilesystemClone, Reason: "Sentry-owned tmpfs state is cloned with MemoryFile page CoW"}
}

// Release implements vfs.FilesystemImpl.Release.
func (fs *filesystem) Release(ctx context.Context) {
	if fs.unregisterMaterializationHook != nil {
		fs.unregisterMaterializationHook()
		fs.unregisterMaterializationHook = nil
	}
	// The writes of a branch being deleted need not become durable.
	if fs.diskVolume == nil || !fs.diskVolume.Repository.Discarding(fs.diskVolume.Branch) {
		if err := fs.flushDiskWriteMetadata(); err != nil {
			ctx.Warningf("flushing TTC volume metadata during filesystem release: %v", err)
		}
		if fs.diskVolume != nil {
			if err := fs.syncDiskData(); err != nil {
				ctx.Warningf("syncing TTC volume data during filesystem release: %v", err)
			}
			if err := waitOutHandoffUninterruptibly(fs.diskVolume.Repository.SyncMetadata); err != nil {
				ctx.Warningf("syncing TTC volume metadata during filesystem release: %v", err)
			}
		}
	}
	fs.vfsfs.VirtualFilesystem().PutAnonBlockDevMinor(fs.devMinor)
	fs.mu.Lock()
	// GetFilesystem drops its initial reference when persistent-volume loading
	// fails. In that constructor-error path no root has been installed yet.
	if fs.root != nil && fs.root.inode.isDir() {
		fs.root.releaseChildrenLocked(ctx)
	}
	if fs.ovlWhiteout != nil {
		fs.ovlWhiteout.inode.decLinksLocked(ctx)
	}
	fs.mu.Unlock()
	if fs.mf.ResourceID().Ok() {
		// If ResourceID is set, then this is a private MemoryFile which needs
		// to be destroyed since this tmpfs is the only user.
		fs.mf.Destroy()
	}
}

// releaseChildrenLocked is called on the mount point by filesystem.Release() to
// destroy all objects in the mount. It performs a depth-first walk of the
// filesystem and "unlinks" everything by decrementing link counts
// appropriately. There should be no open file descriptors when this is called,
// so each inode should only have one outstanding reference that is removed once
// its link count hits zero.
//
// Note that we do not update filesystem state precisely while tearing down (for
// instance, the child maps are ignored)--we only care to remove all remaining
// references so that every filesystem object gets destroyed. Also note that we
// do not need to trigger DecRef on the mount point itself or any child mount;
// these are taken care of by the destructor of the enclosing MountNamespace.
//
// Precondition: filesystem.mu is held.
func (d *dentry) releaseChildrenLocked(ctx context.Context) {
	dir := d.inode.impl.(*directory)
	for _, child := range dir.childMap {
		if child.inode.isDir() {
			child.releaseChildrenLocked(ctx)
			child.inode.decLinksLocked(ctx) // link for child/.
			dir.inode.decLinksLocked(ctx)   // link for child/..
		}
		child.inode.decLinksLocked(ctx) // link for child
	}
}

func (fs *filesystem) statFS() linux.Statfs {
	st := linux.Statfs{
		Type:         linux.TMPFS_MAGIC,
		BlockSize:    int64(hostarch.PageSize),
		FragmentSize: int64(hostarch.PageSize),
		NameLength:   linux.NAME_MAX,
	}

	// If size is set for tmpfs return set values.
	st.Blocks = fs.maxSizeInPages
	pagesUsed := fs.pagesUsed.Load()
	st.BlocksFree = fs.maxSizeInPages - pagesUsed
	st.BlocksAvailable = fs.maxSizeInPages - pagesUsed

	// If nr_inodes is set for tmpfs return set values.
	st.Files = fs.maxInodes
	inodesUsed := fs.inodesUsed.Load()
	if fs.maxInodes == 0 {
		st.FilesFree = 0
	} else {
		st.FilesFree = fs.maxInodes - inodesUsed
	}

	// A TTC volume without a size limit is as large as the host filesystem
	// that stores it, as Linux's overlayfs is with an upper layer on a disk.
	// The placeholder limit would overflow the arithmetic of applications
	// that scale it, as Android's storage services do.
	if fs.diskVolume != nil && fs.maxSizeInPages >= getDefaultSizeLimit(true)/hostarch.PageSize {
		if capacity, err := fs.diskVolume.Repository.Capacity(); err == nil {
			st.Blocks = capacity.TotalBytes / hostarch.PageSize
			st.BlocksFree = capacity.FreeBytes / hostarch.PageSize
			st.BlocksAvailable = capacity.AvailableBytes / hostarch.PageSize
			if fs.maxInodes == 0 {
				st.Files = capacity.TotalFiles
				st.FilesFree = capacity.FreeFiles
			}
		}
	}

	return st
}

// dentry implements vfs.DentryImpl.
//
// +stateify savable
type dentry struct {
	vfsd vfs.Dentry

	// parent is this dentry's parent directory. Each referenced dentry holds a
	// reference on parent.dentry. If this dentry is a filesystem root, parent
	// is nil. parent is protected by filesystem.mu.
	parent atomic.Pointer[dentry] `state:".(*dentry)"`

	// name is the name of this dentry in its parent. If this dentry is a
	// filesystem root, name is the empty string. name is protected by
	// filesystem.mu.
	name string

	// dentryEntry (ugh) links dentries into their parent directory.childList.
	dentryEntry

	// inode is the inode represented by this dentry. Multiple Dentries may
	// share a single non-directory inode (with hard links). inode is
	// immutable.
	//
	// tmpfs doesn't count references on dentries; because the dentry tree is
	// the sole source of truth, it is by definition always consistent with the
	// state of the filesystem. However, it does count references on inodes,
	// because inode resources are released when all references are dropped.
	// dentry therefore forwards reference counting directly to inode.
	inode *inode

	// diskSaveRefs counts references acquired through the VFS dentry API.
	// Directory-link lifetime references are acquired directly on inode and
	// are intentionally excluded. This value is serialized so a live-fork
	// child can rebuild diskSaveDentries without walking the repository tree.
	diskSaveRefs atomicbitops.Int64
	// diskSavePersistent retains namespace-bound runtime objects, including
	// Unix-domain socket endpoints and inotify watches, even when no VFS dentry
	// reference exists. Bits are diskSavePersistent* below.
	diskSavePersistent atomicbitops.Uint32
}

const (
	diskSavePersistentSocket uint32 = 1 << iota
	diskSavePersistentWatch
)

func (d *dentry) setDiskSavePersistent(flag uint32) {
	fs := d.inode.fs
	if fs.diskVolume == nil || d == fs.root {
		return
	}
	fs.diskSaveMu.Lock()
	old := d.diskSavePersistent.Load()
	if old&flag == 0 {
		d.diskSavePersistent.Store(old | flag)
		if fs.diskSaveDentries == nil {
			fs.diskSaveDentries = make(map[*dentry]struct{})
		}
		fs.diskSaveDentries[d] = struct{}{}
	}
	fs.diskSaveMu.Unlock()
}

func (d *dentry) clearDiskSavePersistent(flag uint32) {
	fs := d.inode.fs
	if fs.diskVolume == nil || d == fs.root {
		return
	}
	fs.diskSaveMu.Lock()
	old := d.diskSavePersistent.Load()
	updated := old &^ flag
	d.diskSavePersistent.Store(updated)
	if updated == 0 && d.diskSaveRefs.Load() == 0 {
		delete(fs.diskSaveDentries, d)
	}
	fs.diskSaveMu.Unlock()
}

func (d *dentry) incDiskSaveRef() {
	fs := d.inode.fs
	if fs.diskVolume == nil || d == fs.root {
		return
	}
	fs.diskSaveMu.Lock()
	d.diskSaveRefs.Add(1)
	if fs.diskSaveDentries == nil {
		fs.diskSaveDentries = make(map[*dentry]struct{})
	}
	fs.diskSaveDentries[d] = struct{}{}
	fs.diskSaveMu.Unlock()
}

func (d *dentry) decDiskSaveRef() {
	fs := d.inode.fs
	if fs.diskVolume == nil || d == fs.root {
		return
	}
	fs.diskSaveMu.Lock()
	refs := d.diskSaveRefs.Load()
	// Some structural VFS references are installed as part of mount setup
	// without passing through DentryImpl.IncRef. Their matching DecRef must not
	// be mistaken for a tracked runtime reference.
	if refs != 0 {
		d.diskSaveRefs.Store(refs - 1)
		if refs == 1 && d.diskSavePersistent.Load() == 0 {
			delete(fs.diskSaveDentries, d)
		}
	}
	fs.diskSaveMu.Unlock()
}

// WriteCount implements vfs.WriteCounter.WriteCount.
func (d *dentry) WriteCount() *vfs.WriteCount {
	return &d.inode.writeCount
}

func (fs *filesystem) newDentry(inode *inode) *dentry {
	d := &dentry{
		inode: inode,
	}
	d.vfsd.Init(d)
	return d
}

// IncRef implements vfs.DentryImpl.IncRef.
func (d *dentry) IncRef() {
	d.inode.incRef()
	d.incDiskSaveRef()
}

// TryIncRef implements vfs.DentryImpl.TryIncRef.
func (d *dentry) TryIncRef() bool {
	if !d.inode.tryIncRef() {
		return false
	}
	d.incDiskSaveRef()
	return true
}

// DecRef implements vfs.DentryImpl.DecRef.
func (d *dentry) DecRef(ctx context.Context) {
	d.decDiskSaveRef()
	d.inode.decRef(ctx)
}

// InotifyWithParent implements vfs.DentryImpl.InotifyWithParent.
func (d *dentry) InotifyWithParent(ctx context.Context, events, cookie uint32, et vfs.EventType) {
	if d.inode.isDir() {
		events |= linux.IN_ISDIR
	}

	// tmpfs never calls VFS.InvalidateDentry(), so d.vfsd.IsDead() indicates
	// that d was deleted.
	deleted := d.vfsd.IsDead()

	d.inode.fs.ancestryMu.RLock()
	// The ordering below is important, Linux always notifies the parent first.
	parent := d.parent.Load()
	if parent != nil {
		parent.inode.watches.Notify(ctx, d.name, events, cookie, et, deleted)
	}
	d.inode.watches.Notify(ctx, "", events, cookie, et, deleted)
	d.inode.fs.ancestryMu.RUnlock()
}

// Watches implements vfs.DentryImpl.Watches.
func (d *dentry) Watches() *vfs.Watches {
	if d.inode.fs.diskVolume != nil {
		d.setDiskSavePersistent(diskSavePersistentWatch)
	}
	return &d.inode.watches
}

// OnZeroWatches implements vfs.Dentry.OnZeroWatches.
func (d *dentry) OnZeroWatches(context.Context) {
	d.clearDiskSavePersistent(diskSavePersistentWatch)
}

// inode represents a filesystem object.
//
// +stateify savable
type inode struct {
	// fs is the owning filesystem. fs is immutable.
	fs *filesystem

	// A reference is held on all inodes as long as they are reachable in the
	// filesystem tree, i.e. nlink is nonzero. This reference is dropped when
	// nlink reaches 0.
	//
	// A directory inode also holds a reference on its parent directory. This is
	// to ensure that the parent directory is not destroyed before the child is
	// destroyed because the parent is still reachable via
	// `/proc/self/fd/<dir_fd>/..` even after both directories are unlinked.
	refs inodeRefs

	// xattrs implements extended attributes.
	//
	// TODO(b/148380782): Support xattrs other than user.*
	xattrs memxattr.SimpleExtendedAttributes

	// Inode metadata. Writing multiple fields atomically requires holding
	// mu, otherwise atomic operations can be used.
	mu         inodeMutex                   `state:"nosave"`
	mode       atomicbitops.Uint32          // file type and mode
	accessACL  atomic.Pointer[vfs.PosixACL] `state:".(*vfs.PosixACL)"`
	defaultACL atomic.Pointer[vfs.PosixACL] `state:".(*vfs.PosixACL)"`
	nlink      atomicbitops.Uint32          // protected by filesystem.mu instead of inode.mu
	uid        atomicbitops.Uint32          // auth.KUID, but stored as raw uint32 for sync/atomic
	gid        atomicbitops.Uint32          // auth.KGID, but ...
	ino        uint64                       // immutable

	atime atomicbitops.Int64 // nanoseconds
	btime atomicbitops.Int64 // nanoseconds
	ctime atomicbitops.Int64 // nanoseconds
	mtime atomicbitops.Int64 // nanoseconds

	// diskMetadataGeneration is incremented when branch-visible metadata is
	// changed without an immediate repository transaction. It is runtime-only:
	// save preparation flushes it before serialization.
	diskMetadataGeneration atomicbitops.Uint64 `state:"nosave"`

	locks vfs.FileLocks

	// writeCount tracks write access to this inode's contents, and is used to
	// prevent a file from being written while it is being executed. See
	// vfs.WriteCount.
	writeCount vfs.WriteCount

	// Inotify watches for this inode.
	watches vfs.Watches

	impl any // immutable
}

const maxLinks = math.MaxUint32

// init creates an inode and increments the total inode count associated with the filesystem.
// Returns ENOSPC if the maximum inode count has been exhausted and no more inodes can be allocated.
//
// If parentDir is not nil, the setgid bit and default ACL will be inherited from parentDir.
func (i *inode) init(impl any, fs *filesystem, kuid auth.KUID, kgid auth.KGID, mode linux.FileMode, parentDir *directory) error {
	if mode.FileType() == 0 {
		panic("file type is required in FileMode")
	}

	// Account for the new inode
	if !fs.accountInode() {
		return linuxerr.ENOSPC
	}

	// Inherit the group and setgid bit as in fs/inode.c:inode_init_owner().
	if parentDir != nil && parentDir.inode.mode.Load()&linux.S_ISGID == linux.S_ISGID {
		kgid = auth.KGID(parentDir.inode.gid.Load())
		if mode&linux.S_IFMT == linux.S_IFDIR {
			mode |= linux.S_ISGID
		}
	}

	// Inherit the parent's default mode and ACL as appropriate
	i.mode = atomicbitops.FromUint32(uint32(mode))
	if parentDir != nil && mode.FileType() != linux.ModeSymlink {
		parentDefaultACL := parentDir.inode.defaultACL.Load()

		if parentDefaultACL != nil {
			// TODO(gvisor.dev/issues/13688): Linux only masks in the process's umask when creating
			// in a directory with no default ACL. In gVisor, the umask is masked in by the syscall
			// layer and not passed along to VFS and the filesystems, so skipping the umask in this
			// case will require some refactoring.
			//
			// This will never lead to overly-permissive file permissions, only too-strict.

			newACL := parentDefaultACL.MaskNewFileMode(uint16(mode))
			equivMode, equiv := newACL.Mode()
			if !equiv {
				i.accessACL.Store(&newACL)
			}
			newMode := (uint16(equivMode) & linux.PermissionsMask) | (uint16(mode) &^ linux.PermissionsMask)
			i.mode = atomicbitops.FromUint32(uint32(newMode))

			if mode.IsDir() {
				i.defaultACL.Store(parentDefaultACL)
			}

		}
	}

	i.fs = fs
	i.uid = atomicbitops.FromUint32(uint32(kuid))
	i.gid = atomicbitops.FromUint32(uint32(kgid))
	i.ino = fs.nextInoMinusOne.Add(1)
	// Tmpfs creation sets atime, btime, ctime, and mtime to current time.
	now := fs.clock.Now().Nanoseconds()
	i.atime = atomicbitops.FromInt64(now)
	i.btime = atomicbitops.FromInt64(now)
	i.ctime = atomicbitops.FromInt64(now)
	i.mtime = atomicbitops.FromInt64(now)
	// i.nlink initialized by caller
	i.impl = impl
	i.refs.InitRefs()

	return nil
}

// incLinksLocked increments i's link count.
//
// Preconditions:
//   - filesystem.mu must be locked for writing.
//   - i.nlink != 0.
//   - i.nlink < maxLinks.
func (i *inode) incLinksLocked() {
	if i.nlink.RacyLoad() == 0 {
		panic("tmpfs.inode.incLinksLocked() called with no existing links")
	}
	if i.nlink.RacyLoad() == maxLinks {
		panic("tmpfs.inode.incLinksLocked() called with maximum link count")
	}
	i.nlink.Add(1)
}

// decLinksLocked decrements i's link count. If the link count reaches 0, we
// remove a reference on i as well.
//
// Preconditions:
//   - filesystem.mu must be locked for writing.
//   - i.nlink != 0.
func (i *inode) decLinksLocked(ctx context.Context) {
	if i.nlink.RacyLoad() == 0 {
		panic("tmpfs.inode.decLinksLocked() called with no existing links")
	}
	if i.nlink.Add(^uint32(0)) == 0 {
		i.decRef(ctx)
	}
}

func (i *inode) incRef() {
	i.refs.IncRef()
}

func (i *inode) tryIncRef() bool {
	return i.refs.TryIncRef()
}

func (i *inode) decRef(ctx context.Context) {
	i.refs.DecRef(func() {
		i.watches.HandleDeletion(ctx)
		i.fs.unregisterDiskInode(i)
		if regular, ok := i.impl.(*regularFile); ok {
			// Remove a dead regular file from both save-time caches before its
			// persistent orphan is reaped. Otherwise PrepareSave may race this
			// callback, observe an inode whose repository record is already gone,
			// and fail a live fork with ENOENT.
			i.fs.unregisterLiveForkFile(regular)
		}
		if i.fs.diskVolume != nil && i.nlink.Load() == 0 {
			if err := i.fs.diskVolume.Repository.ReapOrphan(i.fs.diskVolume.Branch, i.ino); err != nil {
				log.Warningf("failed to reclaim TTC volume inode %d: %v", i.ino, err)
			}
		}
		// Remove pages used if child being removed is a SymLink or Regular File.
		switch impl := i.impl.(type) {
		case *directory:
			// Release the reference that child directories hold on their parent.
			if parent := impl.dentry.parent.Load(); parent != nil {
				parent.inode.decRef(ctx)
			}
		case *symlink:
			if len(impl.target) >= shortSymlinkLen {
				impl.inode.fs.unaccountPages(1)
			}
		case *regularFile:
			if i.fs.diskVolume != nil {
				impl.invalidateDiskIO()
				i.fs.adjustDiskBytes(impl.size.Load(), 0)
				impl.releaseDiskMap()
				break
			}
			// Release memory used by regFile to store data. Since regFile is
			// no longer usable, we don't need to grab any locks or update any
			// metadata.
			if impl.data != nil {
				pagesDec := impl.data.DropAll(i.fs.mf)
				impl.inode.fs.unaccountPages(pagesDec)
			}
		}

		// Account for deletion of the inode itself
		i.fs.unaccountInode()
	})
}

func (i *inode) checkPermissions(creds *auth.Credentials, ats vfs.AccessTypes) error {
	mode := linux.FileMode(i.mode.Load())
	acl := i.accessACL.Load()
	return vfs.GenericCheckPermissions(creds, ats, mode, acl, auth.KUID(i.uid.Load()), auth.KGID(i.gid.Load()))
}

// Go won't inline this function, and returning linux.Statx (which is quite
// big) means spending a lot of time in runtime.duffcopy(), so instead it's an
// output parameter.
//
// Note that Linux does not guarantee to return consistent data (in the case of
// a concurrent modification), so we do not require holding inode.mu.
//
// mask is what the caller asked for. A volume file's st_blocks may be its
// object's, which cost an fstat(2) of the object, a VM exit on KVM: a caller
// that does not ask for them, as a lock from the file's end that wants only
// its size, gets none instead (see regularFile.statBlocks).
func (i *inode) statTo(stat *linux.Statx, mask uint32) {
	i.statToOpening(stat, mask, false)
}

// statToOpening is statTo; opening says whether a volume file's st_blocks may
// open its object, as fstat(2)'s may (see regularFile.statBlocks).
func (i *inode) statToOpening(stat *linux.Statx, mask uint32, opening bool) {
	stat.Mask = linux.STATX_TYPE | linux.STATX_MODE | linux.STATX_NLINK |
		linux.STATX_UID | linux.STATX_GID | linux.STATX_INO | linux.STATX_SIZE |
		linux.STATX_BLOCKS | linux.STATX_ATIME | linux.STATX_BTIME |
		linux.STATX_CTIME | linux.STATX_MTIME
	stat.Blksize = uint32(hostarch.PageSize)
	stat.Nlink = i.nlink.Load()
	stat.UID = i.uid.Load()
	stat.GID = i.gid.Load()
	stat.Mode = uint16(i.mode.Load())
	stat.Ino = i.ino
	stat.Atime = linux.NsecToStatxTimestamp(i.atime.Load())
	stat.Btime = linux.NsecToStatxTimestamp(i.btime.Load())
	stat.Ctime = linux.NsecToStatxTimestamp(i.ctime.Load())
	stat.Mtime = linux.NsecToStatxTimestamp(i.mtime.Load())
	stat.DevMajor = linux.UNNAMED_MAJOR
	stat.DevMinor = i.fs.devMinor
	switch impl := i.impl.(type) {
	case *regularFile:
		stat.Size = uint64(impl.size.Load())
		if blocks, ok := impl.statBlocks(stat.Size, mask&linux.STATX_BLOCKS != 0, opening); ok {
			stat.Blocks = blocks
		} else {
			stat.Mask &^= linux.STATX_BLOCKS
		}
	case *directory:
		stat.Size = direntSize * (2 + uint64(impl.numChildren.Load()))
		// stat.Blocks is 0.
	case *symlink:
		stat.Size = uint64(len(impl.target))
		// stat.Blocks is 0.
	case *namedPipe, *socketFile:
		// stat.Size and stat.Blocks are 0.
	case *deviceFile:
		// stat.Size and stat.Blocks are 0.
		stat.RdevMajor = impl.major
		stat.RdevMinor = impl.minor
	default:
		panic(fmt.Sprintf("unknown inode type: %T", i.impl))
	}
}

func (i *inode) setStat(ctx context.Context, creds *auth.Credentials, opts *vfs.SetStatOptions) error {
	stat := &opts.Stat
	if stat.Mask == 0 {
		return nil
	}
	if stat.Mask&^(linux.STATX_MODE|linux.STATX_UID|linux.STATX_GID|linux.STATX_ATIME|linux.STATX_MTIME|linux.STATX_CTIME|linux.STATX_SIZE) != 0 {
		return linuxerr.EPERM
	}
	mode := linux.FileMode(i.mode.Load())
	if err := vfs.CheckSetStat(ctx, creds, opts, mode, i.accessACL.Load(), auth.KUID(i.uid.Load()), auth.KGID(i.gid.Load())); err != nil {
		return err
	}
	if opts.NeedWritePerm {
		// truncate(2), unlike ftruncate(2), acquires write access to the file
		// and so fails with ETXTBSY if it is being executed. See
		// fs/open.c:do_sys_truncate().
		if err := i.writeCount.CheckWrite(); err != nil {
			return err
		}
	}

	i.mu.Lock()
	defer i.mu.Unlock()
	var (
		needsMtimeBump bool
		needsCtimeBump bool
	)
	mask := stat.Mask
	if mask&linux.STATX_SIZE != 0 {
		switch impl := i.impl.(type) {
		case *regularFile:
			if err := impl.truncateNoTimeUpdateLocked(stat.Size); err != nil {
				return err
			}
			needsMtimeBump = true
			needsCtimeBump = true
		case *directory:
			return linuxerr.EISDIR
		default:
			return linuxerr.EINVAL
		}
	}
	if mask&linux.STATX_UID != 0 {
		i.uid.Store(stat.UID)
		needsCtimeBump = true
	}
	if mask&linux.STATX_GID != 0 {
		i.gid.Store(stat.GID)
		needsCtimeBump = true
	}

	clearSID := opts.ClearPrivs
	if mask&linux.STATX_MODE != 0 {
		// Compute a new ACL (and equivalent mode) from the specified stat.Mode.
		acl := i.accessACL.Load()
		newPerm := stat.Mode & linux.PermissionsMask
		if acl != nil {
			newACL := acl.Chmod(uint16(stat.Mode & linux.PermissionsMask))
			var equiv bool
			newPerm, equiv = newACL.Mode()

			if !equiv {
				i.accessACL.Store(&newACL)
			} else {
				i.accessACL.Store(nil)
			}
		}

		// Swap in the new (or equivalent, if updating an ACL) mode.
		for {
			oldMode := i.mode.Load()
			newMode := uint32(oldMode&linux.FileTypeMask) | uint32(stat.Mode&^(linux.FileTypeMask|linux.PermissionsMask)) | uint32(newPerm&linux.PermissionsMask)
			if clearSID {
				newMode = vfs.ClearSUIDAndSGID(newMode)
			}
			if swapped := i.mode.CompareAndSwap(oldMode, newMode); swapped {
				clearSID = false
				break
			}
		}

		needsCtimeBump = true
	}
	now := i.fs.clock.Now().Nanoseconds()
	if mask&linux.STATX_ATIME != 0 {
		if stat.Atime.Nsec == linux.UTIME_NOW {
			i.atime.Store(now)
		} else {
			i.atime.Store(stat.Atime.ToNsecCapped())
		}
		needsCtimeBump = true
	}
	if mask&linux.STATX_MTIME != 0 {
		if stat.Mtime.Nsec == linux.UTIME_NOW {
			i.mtime.Store(now)
		} else {
			i.mtime.Store(stat.Mtime.ToNsecCapped())
		}
		needsCtimeBump = true
		// Ignore the mtime bump, since we just set it ourselves.
		needsMtimeBump = false
	}
	if mask&linux.STATX_CTIME != 0 {
		if stat.Ctime.Nsec == linux.UTIME_NOW {
			i.ctime.Store(now)
		} else {
			i.ctime.Store(stat.Ctime.ToNsecCapped())
		}
		// Ignore the ctime bump, since we just set it ourselves.
		needsCtimeBump = false
	}

	// We may have to clear the SUID/SGID bits, but didn't do so as part of
	// STATX_MODE.
	if clearSID {
		for {
			old := i.mode.Load()
			newMode := vfs.ClearSUIDAndSGID(old)
			if swapped := i.mode.CompareAndSwap(old, newMode); swapped {
				break
			}
		}
		needsCtimeBump = true
	}
	if opts.ClearPrivs {
		i.xattrs.KillPriv()
	}

	if needsMtimeBump {
		i.mtime.Store(now)
	}
	if needsCtimeBump {
		i.ctime.Store(now)
	}

	// On a volume, the mode, owners and times wait for the volume's next
	// flush, as those that writes and changes of names set do: fsync(2) of
	// the file, sync(2), the periodic metadata writeback, a live fork or a
	// checkpoint. A truncation has published the size already (see
	// truncateNoTimeUpdateLocked). Each took a repository operation of its
	// own, which shares the repository's lock with every other process.
	i.markDiskMetadataDirty()
	return nil
}

func (i *inode) direntType() uint8 {
	switch impl := i.impl.(type) {
	case *regularFile:
		return linux.DT_REG
	case *directory:
		return linux.DT_DIR
	case *symlink:
		return linux.DT_LNK
	case *socketFile:
		return linux.DT_SOCK
	case *namedPipe:
		return linux.DT_FIFO
	case *deviceFile:
		switch impl.kind {
		case vfs.BlockDevice:
			return linux.DT_BLK
		case vfs.CharDevice:
			return linux.DT_CHR
		default:
			panic(fmt.Sprintf("unknown vfs.DeviceKind: %v", impl.kind))
		}
	default:
		panic(fmt.Sprintf("unknown inode type: %T", i.impl))
	}
}

func (i *inode) isDir() bool {
	mode := linux.FileMode(i.mode.Load())
	return mode.FileType() == linux.S_IFDIR
}

// touchAtime updates i's atime for a read through mnt, as relatime does. The
// relatime rule, which takes no lock, leaves the atime of most reads as it is;
// only for a read whose atime it would update are mnt's options read, which
// takes the mounts' lock.
func (i *inode) touchAtime(mnt *vfs.Mount) {
	now := i.fs.clock.Now().Nanoseconds()
	if !vfs.RelatimeUpdate(i.atime.Load(), i.mtime.Load(), i.ctime.Load(), now) {
		return
	}
	if mnt.Options().Flags.NoATime {
		return
	}
	if err := mnt.CheckBeginWrite(); err != nil {
		return
	}
	i.mu.Lock()
	i.atime.Store(now)
	i.markDiskMetadataDirty()
	i.mu.Unlock()
	mnt.EndWrite()
}

// Preconditions: The caller has called vfs.Mount.CheckBeginWrite().
func (i *inode) touchCtime() {
	now := i.fs.clock.Now().Nanoseconds()
	i.mu.Lock()
	i.ctime.Store(now)
	i.markDiskMetadataDirty()
	i.mu.Unlock()
}

// Preconditions: The caller has called vfs.Mount.CheckBeginWrite().
func (i *inode) touchCMtime() {
	now := i.fs.clock.Now().Nanoseconds()
	i.mu.Lock()
	i.mtime.Store(now)
	i.ctime.Store(now)
	i.markDiskMetadataDirty()
	i.mu.Unlock()
}

// Preconditions:
//   - The caller has called vfs.Mount.CheckBeginWrite().
//   - inode.mu must be locked.
func (i *inode) touchCMtimeLocked() {
	now := i.fs.clock.Now().Nanoseconds()
	i.mtime.Store(now)
	i.ctime.Store(now)
	i.markDiskMetadataDirty()
}

func (i *inode) markDiskMetadataDirty() {
	if i.fs.diskVolume != nil {
		i.fs.markDiskInodeDirty(i)
	}
}

func (i *inode) checkXattrPrefix(name string) error {
	for prefix := range i.fs.allowXattrPrefix {
		if strings.HasPrefix(name, prefix) {
			return nil
		}
	}
	return linuxerr.EOPNOTSUPP
}

func (i *inode) listXattr(creds *auth.Credentials, size uint64) ([]string, error) {
	xattrs, err := i.xattrs.ListXattr(creds, size)
	if err != nil {
		return nil, err
	}

	if i.accessACL.Load() != nil {
		xattrs = append(xattrs, linux.XATTR_NAME_POSIX_ACL_ACCESS)
	}
	if i.defaultACL.Load() != nil {
		xattrs = append(xattrs, linux.XATTR_NAME_POSIX_ACL_DEFAULT)
	}

	return xattrs, nil
}

func (i *inode) getXattr(creds *auth.Credentials, opts *vfs.GetXattrOptions) (string, error) {
	mode := linux.FileMode(i.mode.Load())
	kuid := auth.KUID(i.uid.Load())
	kgid := auth.KGID(i.gid.Load())

	// Linux requires read permission for xattr reads outside the security.*,
	// system.*, and trusted.* namespaces, and applies the check before any
	// handler-specific rejection; see fs/xattr.c:xattr_permission().
	if vfs.XattrReadNeedsFilePermission(opts.Name) {
		acl := i.accessACL.Load()
		if err := vfs.GenericCheckPermissions(creds, vfs.MayRead, mode, acl, kuid, kgid); err != nil {
			return "", err
		}
	}
	if err := i.checkXattrPrefix(opts.Name); err != nil {
		return "", err
	}

	if strings.HasPrefix(opts.Name, linux.XATTR_SYSTEM_PREFIX) {
		// Handle POSIX ACL xattrs
		xattr, err := vfs.ACLGetXattr(creds, opts, mode, i.accessACL.Load(), i.defaultACL.Load())
		return xattr, err
	}

	return i.xattrs.GetXattr(creds, mode, kuid, opts)
}

func (i *inode) setXattr(creds *auth.Credentials, opts *vfs.SetXattrOptions) error {
	if err := i.checkXattrPrefix(opts.Name); err != nil {
		return err
	}
	mode := linux.FileMode(i.mode.Load())
	kuid := auth.KUID(i.uid.Load())
	kgid := auth.KGID(i.gid.Load())

	if strings.HasPrefix(opts.Name, linux.XATTR_SYSTEM_PREFIX) {
		// Handle POSIX ACLs

		acl, aclType, err := vfs.ACLSetXattr(creds, opts, mode, kuid)
		if err != nil {
			return err
		}

		// Set the ACL
		_, _, err = i.setPosixACL(creds, aclType, acl, true /* clearSGID */)
		return err
	}

	acl := i.accessACL.Load()
	if err := vfs.GenericCheckPermissions(creds, vfs.MayWrite, mode, acl, kuid, kgid); err != nil {
		return err
	}
	if err := i.xattrs.SetXattr(creds, mode, kuid, kgid, opts); err != nil {
		return err
	}
	// Changing an xattr changes the inode, as in Linux's
	// shmem_xattr_handler_set: persistDiskMetadata stores both.
	i.ctime.Store(i.fs.clock.Now().Nanoseconds())
	return i.fs.persistDiskMetadata(i)
}

func (i *inode) removeXattr(creds *auth.Credentials, name string) error {
	if err := i.checkXattrPrefix(name); err != nil {
		return err
	}
	mode := linux.FileMode(i.mode.Load())
	acl := i.accessACL.Load()
	kuid := auth.KUID(i.uid.Load())
	kgid := auth.KGID(i.gid.Load())

	if strings.HasPrefix(name, linux.XATTR_SYSTEM_PREFIX) {
		aclType, err := vfs.ACLRemoveXattr(creds, name, mode, kuid)
		if err != nil {
			return err
		}

		// Clear the ACL
		_, _, err = i.setPosixACL(creds, aclType, nil /* acl */, true /* clearSGID */)
		return err
	}
	if err := vfs.GenericCheckPermissions(creds, vfs.MayWrite, mode, acl, kuid, kgid); err != nil {
		return err
	}

	if err := i.xattrs.RemoveXattr(creds, mode, kuid, name); err != nil {
		return err
	}
	i.ctime.Store(i.fs.clock.Now().Nanoseconds())
	return i.fs.persistDiskMetadata(i)
}

// setPosixACL is setPosixACLInMemory, and stores the change in the inode's
// volume record, as setStat does (see diskXattrs).
func (i *inode) setPosixACL(creds *auth.Credentials, t vfs.ACLType, acl *vfs.PosixACL, clearSGID bool) (*vfs.PosixACL, linux.FileMode, error) {
	newACL, mode, err := i.setPosixACLInMemory(creds, t, acl, clearSGID)
	if err != nil {
		return nil, 0, err
	}
	if err := i.fs.persistDiskMetadata(i); err != nil {
		return nil, 0, err
	}
	return newACL, mode, nil
}

func (i *inode) setPosixACLInMemory(creds *auth.Credentials, t vfs.ACLType, acl *vfs.PosixACL, clearSGID bool) (*vfs.PosixACL, linux.FileMode, error) {
	kuid := auth.KUID(i.uid.Load())
	kgid := auth.KGID(i.gid.Load())
	mode := linux.FileMode(i.mode.Load())

	// Update ctime
	if t != vfs.DefaultACL || mode.IsDir() {
		// Skip ctime update for clearing default ACLs on non-directories,
		// since this does not change anything
		now := i.fs.clock.Now().Nanoseconds()
		i.ctime.Store(now)
	}

	switch t {
	case vfs.AccessACL:
		i.mu.Lock()
		defer i.mu.Unlock()

		// If acl == nil, use the current mode. We still need to enter the loop to
		// potentially clear the SGID bit.
		mode, equiv := uint16(i.mode.Load()), true
		if acl != nil {
			// Otherwise if an ACL is provided, compute the equivalent mode from it.
			mode, equiv = acl.Mode()
		}
		var newMode uint32
		for {
			old := i.mode.Load()
			newMode = (old &^ linux.PermissionsMask) | uint32(mode)
			if clearSGID && vfs.ShouldClearSGID(creds, linux.FileMode(newMode), kuid, kgid) {
				newMode &^= linux.S_ISGID
			}
			if swapped := i.mode.CompareAndSwap(old, newMode); swapped {
				break
			}
		}

		if equiv {
			// If the ACL can be represented simply as a mode, no need for the ACL.
			i.accessACL.Store(nil)
			return nil, linux.FileMode(newMode), nil
		}
		// Otherwise, store the ACL too for permission checking.
		i.accessACL.Store(acl)
		return acl, linux.FileMode(newMode), nil
	case vfs.DefaultACL:
		i.defaultACL.Store(acl)
		return acl, linux.FileMode(i.mode.Load()), nil
	}

	return nil, 0, linuxerr.EOPNOTSUPP
}

// fileDescription is embedded by tmpfs implementations of
// vfs.FileDescriptionImpl.
//
// +stateify savable
type fileDescription struct {
	vfsfd vfs.FileDescription
	vfs.FileDescriptionDefaultImpl
	vfs.LockFD
}

func (fd *fileDescription) filesystem() *filesystem {
	return fd.vfsfd.Mount().Filesystem().Impl().(*filesystem)
}

func (fd *fileDescription) dentry() *dentry {
	return fd.vfsfd.Dentry().Impl().(*dentry)
}

func (fd *fileDescription) inode() *inode {
	return fd.dentry().inode
}

// Stat implements vfs.FileDescriptionImpl.Stat.
func (fd *fileDescription) Stat(ctx context.Context, opts vfs.StatOptions) (linux.Statx, error) {
	var stat linux.Statx
	fd.inode().statToOpening(&stat, opts.Mask, true)
	return stat, nil
}

// SetStat implements vfs.FileDescriptionImpl.SetStat.
func (fd *fileDescription) SetStat(ctx context.Context, opts vfs.SetStatOptions) error {
	return fd.dentry().inode.setStat(ctx, auth.CredentialsFromContext(ctx), &opts)
}

// StatFS implements vfs.FileDescriptionImpl.StatFS.
func (fd *fileDescription) StatFS(ctx context.Context) (linux.Statfs, error) {
	return fd.filesystem().statFS(), nil
}

// ListXattr implements vfs.FileDescriptionImpl.ListXattr.
func (fd *fileDescription) ListXattr(ctx context.Context, size uint64) ([]string, error) {
	return fd.inode().listXattr(auth.CredentialsFromContext(ctx), size)
}

// GetXattr implements vfs.FileDescriptionImpl.GetXattr.
func (fd *fileDescription) GetXattr(ctx context.Context, opts vfs.GetXattrOptions) (string, error) {
	return fd.inode().getXattr(auth.CredentialsFromContext(ctx), &opts)
}

// SetXattr implements vfs.FileDescriptionImpl.SetXattr.
func (fd *fileDescription) SetXattr(ctx context.Context, opts vfs.SetXattrOptions) error {
	return fd.dentry().inode.setXattr(auth.CredentialsFromContext(ctx), &opts)
}

// RemoveXattr implements vfs.FileDescriptionImpl.RemoveXattr.
func (fd *fileDescription) RemoveXattr(ctx context.Context, name string) error {
	return fd.dentry().inode.removeXattr(auth.CredentialsFromContext(ctx), name)
}

// GetPosixACL implements vfs.FileDescriptionImpl.GetPosixACL.
func (fd *fileDescription) GetPosixACL(ctx context.Context, t vfs.ACLType) (*vfs.PosixACL, error) {
	switch t {
	case vfs.AccessACL:
		return fd.dentry().inode.accessACL.Load(), nil
	case vfs.DefaultACL:
		return fd.dentry().inode.defaultACL.Load(), nil
	default:
		return nil, linuxerr.EOPNOTSUPP
	}
}

// SetPosixACL implements vfs.FileDescriptionImpl.SetPosixACL.
func (fd *fileDescription) SetPosixACL(ctx context.Context, t vfs.ACLType, acl *vfs.PosixACL, clearSGID bool) (*vfs.PosixACL, linux.FileMode, error) {
	return fd.dentry().inode.setPosixACL(auth.CredentialsFromContext(ctx), t, acl, clearSGID)
}

// Sync implements vfs.FileDescriptionImpl.Sync.
func (fd *fileDescription) Sync(ctx context.Context, opts vfs.SyncOptions) error {
	if fs := fd.filesystem(); fs.diskVolume != nil {
		if _, ok := fd.inode().impl.(*regularFile); ok {
			return diskVolumeError("sync inode data", fs.diskVolume.Repository.SyncData(fs.diskVolume.Branch, fd.inode().ino))
		}
		// A directory's fsync promises its entries, which are this branch's
		// published namespace, and its own metadata; no file's data rides
		// along. They may be durable already.
		//
		// Its fdatasync promises the entries alone, the directory's data:
		// as a file's, it leaves the times that an entry's change set for
		// the directory's next fsync or flush. SQLite fdatasyncs the
		// directory of each journal it creates, after the journal, whose
		// sync made the entry durable; publishing the directory's times
		// synced the volume's journal again, 1.1 ms of each commit.
		node := fd.inode()
		if !opts.DataOnly {
			node.mu.Lock()
			err := fs.flushDiskInodeMetadataLocked(node)
			node.mu.Unlock()
			if err != nil {
				return err
			}
		}
		return diskVolumeError("sync inode metadata", waitOutHandoff(ctx, func() error {
			return fs.diskVolume.Repository.SyncInodeMetadata(fs.diskVolume.Branch, fd.inode().ino)
		}))
	}
	return nil
}

// parseSize converts size in string to an integer bytes.
// Supported suffixes in string are: K, M, G, T, P, E, %.
// Note that for percentages, the result depends on the
// total available physical RAM.
// Returns the parsed size, whether it was computed as a percentage
// of total memory, and potentially an error.
func parseSize(s string) (uint64, bool, error) {
	if len(s) == 0 {
		return 0, false, fmt.Errorf("size parameter empty")
	}
	suffix := s[len(s)-1]
	var count uint64 = 1
	percentageUsed := false
	switch suffix {
	case 'e', 'E':
		count = count << 10
		fallthrough
	case 'p', 'P':
		count = count << 10
		fallthrough
	case 't', 'T':
		count = count << 10
		fallthrough
	case 'g', 'G':
		count = count << 10
		fallthrough
	case 'm', 'M':
		count = count << 10
		fallthrough
	case 'k', 'K':
		count = count << 10
		s = s[:len(s)-1]
	case '%':
		if totalHostMem == 0 {
			return 0, false, fmt.Errorf("could not determine size limit as total system memory is unknown")
		}
		count *= totalHostMem / 100
		s = s[:len(s)-1]
		percentageUsed = true
	}
	byteTmp, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return 0, percentageUsed, linuxerr.EINVAL
	}
	// Check for overflow.
	bytes := byteTmp * count
	if byteTmp != 0 && bytes/byteTmp != count {
		return 0, percentageUsed, fmt.Errorf("size overflow")
	}
	return bytes, percentageUsed, err
}
