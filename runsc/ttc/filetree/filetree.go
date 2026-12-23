// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package filetree keeps what a family sees of the files of a host tree
// besides their content when TTC makes the tree again elsewhere, as a
// checkpoint does with a family's read-only host binds: the files' owners,
// modes, times and extended attributes, which of them are names of one file,
// their holes, and FIFOs.
package filetree

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/sparsefile"
)

// ModeBits are the bits of a file's mode that Metadata keeps: its permissions
// and its setuid, setgid and sticky bits.
const ModeBits = fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky

// Metadata is what a file has besides its type and its content.
type Metadata struct {
	UID, GID int
	// Mode is the file's ModeBits.
	Mode         fs.FileMode
	Atime, Mtime time.Time
	// Xattrs are the file's extended attributes, by name.
	Xattrs map[string]string
}

// Identity identifies a file of a host, which each of its names shares.
type Identity struct {
	Dev, Ino uint64
}

// File is a file of a host tree, as Of finds it.
type File struct {
	Metadata
	Identity
	// Links is how many names the file has.
	Links uint64
}

// Of returns the file at path, whose os.Lstat info is, with its extended
// attributes.
func Of(path string, info fs.FileInfo) (File, error) {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return File{}, fmt.Errorf("%s: the host does not say its owner", path)
	}
	xattrs, err := ReadXattrs(path)
	if err != nil {
		return File{}, err
	}
	return File{
		Metadata: Metadata{
			UID:    int(stat.Uid),
			GID:    int(stat.Gid),
			Mode:   info.Mode() & ModeBits,
			Atime:  accessTime(stat),
			Mtime:  info.ModTime(),
			Xattrs: xattrs,
		},
		Identity: Identity{Dev: uint64(stat.Dev), Ino: uint64(stat.Ino)},
		Links:    uint64(stat.Nlink),
	}, nil
}

// AccessTime returns the access time that info, of a host file, holds, or
// the zero time if info does not hold one.
func AccessTime(info fs.FileInfo) time.Time {
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		return accessTime(stat)
	}
	return time.Time{}
}

// UnixMode returns the Unix permission and special bits of mode.
func UnixMode(mode fs.FileMode) uint32 {
	bits := uint32(mode.Perm())
	if mode&fs.ModeSetuid != 0 {
		bits |= unix.S_ISUID
	}
	if mode&fs.ModeSetgid != 0 {
		bits |= unix.S_ISGID
	}
	if mode&fs.ModeSticky != 0 {
		bits |= unix.S_ISVTX
	}
	return bits
}

// unsupported returns whether err says that a file system keeps no extended
// attributes, or none of a name's namespace.
func unsupported(err error) bool {
	return errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.ENOSYS)
}

// absent returns whether err says that a file has no extended attribute of a
// name.
func absent(err error) bool {
	return errors.Is(err, errNoXattr)
}

// ReadXattrs returns the extended attributes of the file at path, which it
// does not follow if it is a symbolic link: none on a file system without
// them.
func ReadXattrs(path string) (map[string]string, error) {
	names, err := readList(path)
	if err != nil {
		return nil, err
	}
	var xattrs map[string]string
	for _, name := range strings.Split(names, "\x00") {
		if name == "" {
			continue
		}
		value, ok, err := readXattr(path, name)
		if err != nil {
			return nil, err
		}
		if !ok {
			// Removed since it was listed.
			continue
		}
		if xattrs == nil {
			xattrs = make(map[string]string)
		}
		xattrs[name] = value
	}
	return xattrs, nil
}

// readList returns the names of the extended attributes of the file at path,
// each ended by a NUL.
func readList(path string) (string, error) {
	for {
		size, err := unix.Llistxattr(path, nil)
		if err != nil {
			if unsupported(err) {
				return "", nil
			}
			return "", &fs.PathError{Op: "llistxattr", Path: path, Err: err}
		}
		if size == 0 {
			return "", nil
		}
		names := make([]byte, size)
		size, err = unix.Llistxattr(path, names)
		if errors.Is(err, unix.ERANGE) {
			// One was added since its size was asked.
			continue
		}
		if err != nil {
			return "", &fs.PathError{Op: "llistxattr", Path: path, Err: err}
		}
		return string(names[:size]), nil
	}
}

// readXattr returns the value of the extended attribute name of the file at
// path, and whether it has it.
func readXattr(path, name string) (string, bool, error) {
	for {
		size, err := unix.Lgetxattr(path, name, nil)
		if absent(err) {
			return "", false, nil
		}
		if err != nil {
			return "", false, &fs.PathError{Op: "lgetxattr " + name, Path: path, Err: err}
		}
		value := make([]byte, size)
		size, err = unix.Lgetxattr(path, name, value)
		switch {
		case errors.Is(err, unix.ERANGE):
			// It grew since its size was asked.
			continue
		case absent(err):
			return "", false, nil
		case err != nil:
			return "", false, &fs.PathError{Op: "lgetxattr " + name, Path: path, Err: err}
		}
		return string(value[:size]), true, nil
	}
}

// notPermitted returns whether err says that the daemon may not give a file
// an owner or an extended attribute: a daemon that is not root may give a
// file neither another owner nor the attributes of the trusted and security
// namespaces, and one in a user namespace may not give a file an owner that
// the namespace does not map.
func notPermitted(err error) bool {
	return errors.Is(err, unix.EPERM) || errors.Is(err, unix.EACCES) || errors.Is(err, unix.EINVAL)
}

// Apply gives the file at path, a symbolic link if symlink, metadata: its
// owner, its extended attributes, its mode and its times, in that order, as a
// change of owner clears a file's setuid and setgid bits and its
// capabilities, its mode may keep the daemon from setting its attributes,
// and each change but of the times sets its change time. An owner or an
// extended attribute that the daemon may not give, or that the file system
// does not keep, the file goes without, as a copy that the daemon made
// without them would. A file system without times keeps none.
func Apply(path string, symlink bool, metadata Metadata) error {
	if err := os.Lchown(path, metadata.UID, metadata.GID); err != nil && !notPermitted(err) {
		return err
	}
	for name, value := range metadata.Xattrs {
		if err := unix.Lsetxattr(path, name, []byte(value), 0); err != nil && !notPermitted(err) && !unsupported(err) {
			return &fs.PathError{Op: "lsetxattr " + name, Path: path, Err: err}
		}
	}
	if !symlink {
		if err := os.Chmod(path, metadata.Mode&ModeBits); err != nil {
			return err
		}
	}
	mtime := metadata.Mtime
	if mtime.IsZero() {
		return nil
	}
	atime := metadata.Atime
	if atime.IsZero() {
		atime = mtime
	}
	times := make([]unix.Timespec, 2)
	for index, t := range []time.Time{atime, mtime} {
		ts, err := unix.TimeToTimespec(t)
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		times[index] = ts
	}
	if err := unix.UtimesNanoAt(unix.AT_FDCWD, path, times, unix.AT_SYMLINK_NOFOLLOW); err != nil && !unsupported(err) {
		return &fs.PathError{Op: "utimensat", Path: path, Err: err}
	}
	return nil
}

// Copy copies the tree at source, a directory or a regular file, to
// destination, which must not exist: each file with its Metadata (see Apply),
// a file with holes without them, the names in the tree of one file as names
// of its copy, and FIFOs. A socket or a device in the tree makes it fail.
func Copy(source, destination string) error {
	if err := os.MkdirAll(filepath.Dir(destination), 0700); err != nil {
		return err
	}
	// The copies of the files of more than one name, by the identity of the
	// file.
	copies := make(map[Identity]string)
	type directory struct {
		path     string
		metadata Metadata
	}
	var directories []directory
	err := filepath.WalkDir(source, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		target := filepath.Join(destination, relative)
		info, err := entry.Info()
		if err != nil {
			return err
		}
		file, err := Of(path, info)
		if err != nil {
			return err
		}
		switch mode := info.Mode(); {
		case mode.IsDir():
			// Its metadata once its entries are there: making them sets its
			// times, and its mode may not let the daemon make them.
			if err := os.Mkdir(target, 0700); err != nil {
				return err
			}
			directories = append(directories, directory{path: target, metadata: file.Metadata})
			return nil
		case mode.IsRegular():
			if first, ok := copies[file.Identity]; ok {
				return os.Link(first, target)
			}
			if file.Links > 1 {
				copies[file.Identity] = target
			}
			if err := copyFile(path, target, info); err != nil {
				return err
			}
		case mode&fs.ModeSymlink != 0:
			link, err := os.Readlink(path)
			if err != nil {
				return err
			}
			if err := os.Symlink(link, target); err != nil {
				return err
			}
			return Apply(target, true, file.Metadata)
		case mode&fs.ModeNamedPipe != 0:
			if err := unix.Mkfifo(target, 0600); err != nil {
				return &fs.PathError{Op: "mkfifo", Path: target, Err: err}
			}
		default:
			return fmt.Errorf("%s has mode %v, which a copy cannot make", path, mode)
		}
		return Apply(target, false, file.Metadata)
	})
	// The walk reaches a directory before what is in it: the deepest first.
	for index := len(directories) - 1; index >= 0; index-- {
		if applyErr := Apply(directories[index].path, false, directories[index].metadata); err == nil {
			err = applyErr
		}
	}
	return err
}

// RemoveAll removes the tree at path as os.RemoveAll does, though the daemon
// may not write some of its directories, as it may not those of a tree that
// Copy or Apply made of a host's if it is not root: once a removal fails so,
// it makes each directory of the tree writable, and removes the tree again.
func RemoveAll(path string) error {
	err := os.RemoveAll(path)
	if !errors.Is(err, fs.ErrPermission) {
		return err
	}
	_ = filepath.WalkDir(path, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.IsDir() {
			return nil
		}
		if info, err := entry.Info(); err == nil && info.Mode().Perm()&0700 != 0700 {
			_ = os.Chmod(path, info.Mode().Perm()|0700)
		}
		return nil
	})
	return os.RemoveAll(path)
}

// copyFile copies the regular file at source, whose info is, to destination,
// which must not exist, without its holes.
func copyFile(source, destination string, info fs.FileInfo) error {
	input, err := os.Open(source)
	if err != nil {
		return err
	}
	defer input.Close()
	output, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if sparsefile.MayHaveHoles(info) {
		err = sparsefile.CopyFile(output, input, info.Size())
	} else {
		_, err = io.Copy(output, input)
	}
	return errors.Join(err, output.Close())
}
