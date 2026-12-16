// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package images

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	continuityfs "github.com/containerd/continuity/fs"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/sparsefile"
	"gvisor.dev/gvisor/runsc/ttc/ownership"
)

// RootFSBase is an image root that the root of another image may be made
// from, if the other image's layers begin with all of the base's image's:
// with the base's files linked into it, not those layers extracted again.
type RootFSBase struct {
	// Root is the base's rootfs directory.
	Root string
	// Info is what materializing the base returned.
	Info RootFSInfo
}

// baseRoot is a base that a root is made from.
type baseRoot struct {
	root     string
	manifest *ownership.Manifest
	// layers is how many of the image's first layers the base's image has.
	layers int
}

// layerDigests returns the digests of layers.
func layerDigests(layers []ocispec.Descriptor) []string {
	digests := make([]string, 0, len(layers))
	for _, layer := range layers {
		digests = append(digests, layer.Digest.String())
	}
	return digests
}

// selectBase returns the base of bases that the root of an image whose
// platform is platform, and whose layers' digests are layers, is best made
// from: of those whose images' layers are the first of its, and whose
// ownership manifests have Inodes, which keep the base's guests from seeing
// the links of the roots made from it, the one whose image has the most. It
// returns nil if there is none.
//
// The layers' digests are those of their blobs, which the content store
// checks: an image's config names the digests of its layers' contents too,
// but nothing checks those, and an image whose config named another's could
// give the roots made from its root files of its own.
func selectBase(bases []RootFSBase, platform string, layers []string) *baseRoot {
	var candidates []RootFSBase
	for _, base := range bases {
		have := base.Info.Layers
		if base.Info.Platform != platform || len(have) == 0 || len(have) > len(layers) ||
			base.Info.LayerCount != len(have) || !slices.Equal(have, layers[:len(have)]) {
			continue
		}
		candidates = append(candidates, base)
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		return len(candidates[i].Info.Layers) > len(candidates[j].Info.Layers)
	})
	for _, base := range candidates {
		manifest, err := ownership.Read(ownership.ManifestPath(base.Root))
		if err == nil && manifest.Inodes != nil {
			return &baseRoot{root: base.Root, manifest: manifest, layers: len(base.Info.Layers)}
		}
	}
	return nil
}

// layerFunc applies the layer at index of an image to its root, which owners
// and restrictive describe (see applyLayerWithOwnership).
type layerFunc func(index int, owners *ownershipState, restrictive layerDirectoryModes) error

// buildRootFS makes root, an empty directory, the root of an image of count
// layers, which apply applies, and returns its ownership manifest. Unless
// base is nil, it makes root from base, whose image has the image's first
// base.layers layers; if that fails but ctx is not done, it empties root and
// applies every layer.
func buildRootFS(ctx context.Context, root string, count int, base *baseRoot, apply layerFunc) (*ownership.Manifest, error) {
	if base != nil {
		manifest, err := deriveRootFS(root, count, base, apply)
		if err == nil || ctx.Err() != nil {
			return manifest, err
		}
		// Linking can fail where extracting does not: a file that the base
		// and the roots made from it link too often, a base on another file
		// system.
		if err := clearRoot(root); err != nil {
			return nil, fmt.Errorf("emptying the root made from %q: %w", base.root, err)
		}
	}
	owners := newOwnershipState()
	// The root is empty: no directory of it is restrictive yet.
	restrictive := make(layerDirectoryModes)
	for index := 0; index < count; index++ {
		if err := apply(index, owners, restrictive); err != nil {
			return nil, err
		}
	}
	manifest, err := owners.finalize(root)
	if err != nil {
		return nil, fmt.Errorf("finalizing image ownership: %w", err)
	}
	return manifest, nil
}

// deriveRootFS makes root, an empty directory, the root of an image of count
// layers, which apply applies, from base: it links base's files into root
// and applies the layers that base's image does not have. Nothing it does
// changes a file of base.
func deriveRootFS(root string, count int, base *baseRoot, apply layerFunc) (*ownership.Manifest, error) {
	owners, restrictive, err := linkBaseRoot(base.root, root, base.manifest)
	if err != nil {
		return nil, fmt.Errorf("linking base root %q: %w", base.root, err)
	}
	for index := base.layers; index < count; index++ {
		if err := apply(index, owners, restrictive); err != nil {
			return nil, err
		}
	}
	manifest, err := owners.finalize(root)
	if err != nil {
		return nil, fmt.Errorf("finalizing image ownership: %w", err)
	}
	return manifest, nil
}

// clearRoot empties root, whose directories' modes may deny their owner
// access to them.
func clearRoot(root string) error {
	err := filepath.WalkDir(root, func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !entry.IsDir() {
			return nil
		}
		return os.Chmod(name, 0700)
	})
	if err != nil {
		return err
	}
	if err := os.RemoveAll(root); err != nil {
		return err
	}
	return prepareEmptyRoot(root)
}

// linkFile links a base's file into a root made from it.
var linkFile = linkNoFollow

// linkNoFollow links newname to oldname itself, a symbolic link too, which
// Darwin's link(2), and so os.Link there, follows.
func linkNoFollow(oldname, newname string) error {
	if err := unix.Linkat(unix.AT_FDCWD, oldname, unix.AT_FDCWD, newname, 0); err != nil {
		return &os.LinkError{Op: "link", Old: oldname, New: newname, Err: err}
	}
	return nil
}

// linkBaseRoot makes root, an empty directory, what extracting the layers of
// base's image to it makes it, given base's ownership manifest: it makes
// base's directories in root, with the modes and the times that base's
// guests see, and links base's other files into them. It returns the
// ownership state of root, whose inherited holds base's inodes, and the
// directories of root whose modes deny their owner a permission.
func linkBaseRoot(base, root string, manifest *ownership.Manifest) (*ownershipState, layerDirectoryModes, error) {
	owners := newOwnershipState()
	owners.inherited = &inheritance{
		byPath: make(map[string]inheritedInode),
		paths:  make(map[inodeKey][]string),
	}
	type directory struct {
		rel          string
		mode         os.FileMode
		atime, mtime unix.Timespec
	}
	var directories []directory
	// The hardlink group of each of base's inodes.
	groups := make(map[inodeKey]uint64)
	err := filepath.WalkDir(base, func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(base, name)
		if err != nil {
			return err
		}
		if rel, err = ownership.CleanPath(rel); err != nil {
			return err
		}
		owner, ok := manifest.Entries[rel]
		if !ok {
			return fmt.Errorf("base path %q has no owner", rel)
		}
		var stat unix.Stat_t
		if err := unix.Lstat(name, &stat); err != nil {
			return err
		}
		guestMode := uint32(stat.Mode) & 07777
		if mode, ok := manifest.Modes[rel]; ok {
			guestMode = mode & 07777
		}
		owners.sequence++
		owners.entries[rel] = ownershipRecord{
			owner:         owner,
			virtualXattrs: mergeVirtualXattrs(nil, manifest.Xattrs[rel]),
			sequence:      owners.sequence,
		}
		target := filepath.Join(root, rel)
		if entry.IsDir() {
			if rel != "." {
				// Writable until what it holds is linked into it.
				if err := os.Mkdir(target, 0700); err != nil {
					return err
				}
				owners.index(rel)
			}
			directories = append(directories, directory{
				rel:   rel,
				mode:  fileMode(guestMode) | os.ModeDir,
				atime: stat.Atim,
				mtime: stat.Mtim,
			})
			return nil
		}
		if err := linkFile(name, target); err != nil {
			return err
		}
		key := inodeKey{dev: uint64(stat.Dev), ino: stat.Ino}
		group, ok := groups[key]
		if !ok {
			owners.nextGroup++
			group = owners.nextGroup
			groups[key] = group
		}
		owners.join(rel, group)
		owners.inherited.add(rel, inheritedInode{key: key, hostMode: uint32(stat.Mode), guestMode: guestMode})
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	// Deepest first: a directory's mode may deny its owner the search of it
	// that its subdirectories' need.
	sort.SliceStable(directories, func(i, j int) bool {
		return directoryDepth(directories[i].rel) > directoryDepth(directories[j].rel)
	})
	restrictive := make(layerDirectoryModes)
	for _, directory := range directories {
		target := filepath.Join(root, directory.rel)
		if err := os.Chmod(target, directory.mode); err != nil {
			return nil, nil, err
		}
		times := []unix.Timespec{directory.atime, directory.mtime}
		if err := unix.UtimesNanoAt(unix.AT_FDCWD, target, times, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return nil, nil, fmt.Errorf("setting the times of %q: %w", directory.rel, err)
		}
		if directory.mode.Perm()&0700 != 0700 {
			restrictive[directory.rel] = directory.mode
		}
	}
	return owners, restrictive, nil
}

// fileMode returns the os.FileMode of mode's permission and special bits.
func fileMode(mode uint32) os.FileMode {
	fileMode := os.FileMode(mode & 0777)
	if mode&unix.S_ISUID != 0 {
		fileMode |= os.ModeSetuid
	}
	if mode&unix.S_ISGID != 0 {
		fileMode |= os.ModeSetgid
	}
	if mode&unix.S_ISVTX != 0 {
		fileMode |= os.ModeSticky
	}
	return fileMode
}

// inheritance is what a root made from a base holds of the base's inodes,
// which no layer applied to the root may change: the base shows them too,
// and so do the other roots made from it.
type inheritance struct {
	// byPath holds the inode that each path linked when it was linked.
	byPath map[string]inheritedInode
	// paths holds the paths that link each inherited inode. No path of root
	// links one but those: copyUp copies an inode up before a layer links it
	// again.
	paths map[inodeKey][]string
}

// inheritedInode is an inode of a base that a root made from it links.
type inheritedInode struct {
	key inodeKey
	// hostMode is its st_mode, and guestMode the permission and special
	// bits that the base's guests see, those of the base's image, to which
	// the base's finalize may have added on the host.
	hostMode, guestMode uint32
}

func (h *inheritance) add(rel string, inode inheritedInode) {
	h.byPath[rel] = inode
	h.paths[inode.key] = append(h.paths[inode.key], rel)
}

// holds reports whether key is an inherited inode.
func (h *inheritance) holds(key inodeKey) bool {
	if h == nil {
		return false
	}
	_, ok := h.paths[key]
	return ok
}

// guestMode returns the guest mode of the file at rel, whose inode is key and
// whose st_mode is hostMode, if it is the inherited inode that rel linked.
func (h *inheritance) guestMode(rel string, key inodeKey, hostMode uint32) (uint32, bool) {
	if h == nil {
		return 0, false
	}
	inode, ok := h.byPath[rel]
	if !ok || inode.key != key || inode.hostMode != hostMode {
		return 0, false
	}
	return inode.guestMode, true
}

// alone reports whether key is an inherited inode that one path of root
// links at most.
func (h *inheritance) alone(key inodeKey) bool {
	if h == nil {
		return false
	}
	paths, ok := h.paths[key]
	return ok && len(paths) < 2
}

// copyUp gives the paths of root that link the inherited inode, if any, that
// a hard link to linkname links a copy of it instead, as containerd sets the
// link's mode and times on the inode it links.
func (h *inheritance) copyUp(root, linkname string) error {
	if h == nil || len(h.paths) == 0 {
		return nil
	}
	target, err := hardlinkTarget(root, linkname)
	if err != nil {
		// containerd fails the same.
		return nil
	}
	var stat unix.Stat_t
	if err := unix.Lstat(target, &stat); err != nil {
		// There is nothing to link: containerd fails.
		return nil
	}
	key := inodeKey{dev: uint64(stat.Dev), ino: stat.Ino}
	paths, ok := h.paths[key]
	if !ok {
		return nil
	}
	targetRel, err := filepath.Rel(root, target)
	if err != nil {
		return err
	}
	if targetRel, err = ownership.CleanPath(targetRel); err != nil {
		return err
	}
	rootDir, err := os.Open(root)
	if err != nil {
		return err
	}
	defer rootDir.Close()
	// The times of the directories whose entries copying up changes, which
	// it restores: extracting the layers would not change them.
	times := make(map[string][2]unix.Timespec)
	openParent := func(rel string) (*os.File, error) {
		dirRel := path.Dir(rel)
		dir, err := openDirectoryBeneath(rootDir, dirRel)
		if err != nil || dir == nil {
			return dir, err
		}
		if _, ok := times[dirRel]; !ok {
			var dirStat unix.Stat_t
			if err := unix.Fstat(int(dir.Fd()), &dirStat); err != nil {
				dir.Close()
				return nil, err
			}
			times[dirRel] = [2]unix.Timespec{dirStat.Atim, dirStat.Mtim}
		}
		return dir, nil
	}
	copyDir, err := openParent(targetRel)
	if err != nil {
		return err
	}
	if copyDir == nil {
		return fmt.Errorf("finding the directory of %q", targetRel)
	}
	defer copyDir.Close()
	copyName, err := makeCopy(root, path.Dir(targetRel), copyDir, path.Base(targetRel), &stat, h.byPath[paths[0]].guestMode)
	if err != nil {
		return err
	}
	relinkErr := func() error {
		for _, rel := range paths {
			if err := relinkCopy(openParent, rel, &stat, copyDir, copyName); err != nil {
				return fmt.Errorf("linking %q to its copy: %w", rel, err)
			}
		}
		return nil
	}()
	removeErr := unix.Unlinkat(int(copyDir.Fd()), copyName, 0)
	if relinkErr != nil {
		return relinkErr
	}
	if removeErr != nil {
		return removeErr
	}
	for dirRel, dirTimes := range times {
		dir, err := openDirectoryBeneath(rootDir, dirRel)
		if err != nil {
			return err
		}
		if dir == nil {
			continue
		}
		err = unix.UtimesNanoAt(int(dir.Fd()), ".", dirTimes[:], 0)
		dir.Close()
		if err != nil {
			return fmt.Errorf("restoring the times of %q: %w", dirRel, err)
		}
	}
	for _, rel := range paths {
		delete(h.byPath, rel)
	}
	delete(h.paths, key)
	return nil
}

// hardlinkTarget returns the path that containerd links a hard link to
// linkname to, in root.
func hardlinkTarget(root, linkname string) (string, error) {
	parent, base := filepath.Split(linkname)
	parent, err := continuityfs.RootPath(root, parent)
	if err != nil {
		return "", err
	}
	target := filepath.Join(parent, base)
	if !strings.HasPrefix(target, root) {
		target = root
	}
	return target, nil
}

// copyUpName returns a name for a copy that copyUp makes.
func copyUpName() string {
	var random [8]byte
	rand.Read(random[:])
	return ".ttc-copy-up-" + hex.EncodeToString(random[:])
}

// makeCopy makes a copy of the file at name in dir, which is dirRel in root
// and whose lstat is stat, in dir, with the permission and special bits mode
// and its times, and returns the copy's name.
func makeCopy(root, dirRel string, dir *os.File, name string, stat *unix.Stat_t, mode uint32) (_ string, retErr error) {
	dirFD := int(dir.Fd())
	copyName := copyUpName()
	defer func() {
		if retErr != nil {
			unix.Unlinkat(dirFD, copyName, 0)
		}
	}()
	switch uint32(stat.Mode) & unix.S_IFMT {
	case unix.S_IFREG:
		sourceFD, err := unix.Openat(dirFD, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			return "", err
		}
		source := os.NewFile(uintptr(sourceFD), name)
		defer source.Close()
		copyFD, err := unix.Openat(dirFD, copyName, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
		if err != nil {
			return "", err
		}
		copied := os.NewFile(uintptr(copyFD), copyName)
		err = sparsefile.CopyFile(copied, source, stat.Size)
		if err == nil {
			// After the writes, which may clear set-user-ID and
			// set-group-ID bits.
			err = copied.Chmod(fileMode(mode))
		}
		if closeErr := copied.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return "", err
		}
	case unix.S_IFLNK:
		buffer := make([]byte, max(stat.Size, 0)+1)
		n, err := unix.Readlinkat(dirFD, name, buffer)
		if err != nil {
			return "", err
		}
		if n == len(buffer) {
			return "", fmt.Errorf("symbolic link %q grew", name)
		}
		if err := unix.Symlinkat(string(buffer[:n]), dirFD, copyName); err != nil {
			return "", err
		}
	case unix.S_IFIFO:
		// No symbolic link is beneath root on the way to dir, which
		// openDirectoryBeneath opened.
		copyPath := filepath.Join(root, dirRel, copyName)
		if err := unix.Mkfifo(copyPath, mode); err != nil {
			return "", err
		}
		if err := unix.Fchmodat(dirFD, copyName, mode, 0); err != nil {
			return "", err
		}
	default:
		return "", fmt.Errorf("copying %q of type %#o", name, uint32(stat.Mode)&unix.S_IFMT)
	}
	times := []unix.Timespec{stat.Atim, stat.Mtim}
	if err := unix.UtimesNanoAt(dirFD, copyName, times, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return "", err
	}
	return copyName, nil
}

// relinkCopy makes rel, if it still links the inode whose lstat is stat, link
// the copy of it at copyName in copyDir instead.
func relinkCopy(openParent func(string) (*os.File, error), rel string, stat *unix.Stat_t, copyDir *os.File, copyName string) error {
	dir, err := openParent(rel)
	if err != nil {
		return err
	}
	if dir == nil {
		// A layer replaced a directory on the way to it.
		return nil
	}
	defer dir.Close()
	dirFD := int(dir.Fd())
	name := path.Base(rel)
	var current unix.Stat_t
	if err := unix.Fstatat(dirFD, name, &current, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil
		}
		return err
	}
	if current.Dev != stat.Dev || current.Ino != stat.Ino {
		// A layer replaced it.
		return nil
	}
	staged := copyUpName()
	if err := unix.Linkat(int(copyDir.Fd()), copyName, dirFD, staged, 0); err != nil {
		return err
	}
	if err := unix.Renameat(dirFD, staged, dirFD, name); err != nil {
		unix.Unlinkat(dirFD, staged, 0)
		return err
	}
	return nil
}
