// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package ttcsnapshot

import (
	"bytes"
	"os"
	"strconv"
	"syscall"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/hostos"
)

// startWriteback asks the kernel to begin writing file's dirty pages. It is
// only a hint; a later sync is what makes the data durable.
func startWriteback(file *os.File) {
	_ = unix.SyncFileRange(int(file.Fd()), 0, 0, unix.SYNC_FILE_RANGE_WRITE)
}

// syncFileData makes file's data durable, and what reading it back needs,
// such as its size, but not its times: fdatasync(2), which, for data
// overwritten in place, flushes it without a commit of the host's journal.
// Like File.Sync, it holds the file open across the call, so a concurrent
// Close cannot hand its descriptor to another file first, and it reports a
// file closed before as os.ErrClosed.
func syncFileData(file *os.File) error {
	conn, err := file.SyscallConn()
	if err != nil {
		return err
	}
	var syncErr error
	if err := conn.Control(func(fd uintptr) {
		for {
			if syncErr = unix.Fdatasync(int(fd)); syncErr != unix.EINTR {
				return
			}
		}
	}); err != nil {
		return &os.PathError{Op: "fdatasync", Path: file.Name(), Err: os.ErrClosed}
	}
	if syncErr != nil {
		return &os.PathError{Op: "fdatasync", Path: file.Name(), Err: syncErr}
	}
	return nil
}

// createEmptyFile creates the empty regular file path, relative to
// directoryFD, which must not exist. mknodat creates it without opening it:
// opening and closing it took an eighth of creating a file in a repository.
func createEmptyFile(directoryFD int, path string) error {
	return unix.Mknodat(directoryFD, path, unix.S_IFREG|0600, 0)
}

// cloneFile reflinks source into the open, empty destination. It returns the
// file that holds the destination afterward, which is destination itself.
func cloneFile(source, destination *os.File, _ int, _ string) (*os.File, error) {
	return destination, unix.IoctlFileClone(int(destination.Fd()), int(source.Fd()))
}

func statTimesNsec(stat *syscall.Stat_t) (atime, ctime, mtime int64) {
	return stat.Atim.Sec*1e9 + stat.Atim.Nsec, stat.Ctim.Sec*1e9 + stat.Ctim.Nsec, stat.Mtim.Sec*1e9 + stat.Mtim.Nsec
}

// punchHole is a no-op: Linux filesystems leave the zeros of a sparse write
// or an extending truncate as holes already.
func punchHole(*os.File, int64, int64) {}

// syncfsReportsErrors is true if syncfs(2) returns the writeback errors of the
// file system it syncs, as it does from Linux 5.8: before, it returned success
// whatever it failed to write. It is read as the process starts, before the
// Sentry's seccomp filters, which do not allow uname(2).
var syncfsReportsErrors = func() bool {
	version, err := hostos.KernelVersion()
	return err == nil && version.AtLeast(5, 8)
}()

// syncWholeFileSystem syncs the whole host file system that holds directory
// with one syncfs(2), and returns true, where that makes durable all that
// syncing each file and directory would: ext4's, XFS's and Btrfs's syncfs
// writes out every dirty file and commits the journal or transaction, and
// reports what it failed to write. FUSE's, for one, makes nothing durable on
// its server's disk unless the server asks to be told; NFS is left alone too.
func syncWholeFileSystem(directory int) (bool, error) {
	if !syncfsReportsErrors {
		return false, nil
	}
	var stat unix.Statfs_t
	if err := unix.Fstatfs(directory, &stat); err != nil {
		return false, nil
	}
	switch stat.Type {
	case unix.EXT4_SUPER_MAGIC, unix.XFS_SUPER_MAGIC, unix.BTRFS_SUPER_MAGIC:
	default:
		return false, nil
	}
	return true, unix.Syncfs(directory)
}

// hostMeminfo is the host's /proc/meminfo, or nil. It is opened as the
// process starts: a Sentry may read it under its seccomp filters, but not
// open it.
var hostMeminfo, _ = os.Open("/proc/meminfo")

// readHostDirtyBytes returns the data that the host's file systems hold to be
// written out, Dirty and Writeback in /proc/meminfo, or false if it cannot
// read them.
func readHostDirtyBytes() (uint64, bool) {
	if hostMeminfo == nil {
		return 0, false
	}
	var buf [8 << 10]byte
	n, err := hostMeminfo.ReadAt(buf[:], 0)
	if err != nil && n == 0 {
		return 0, false
	}
	var total uint64
	found := 0
	for _, line := range bytes.Split(buf[:n], []byte{'\n'}) {
		key, value, ok := bytes.Cut(line, []byte{':'})
		if !ok || (string(key) != "Dirty" && string(key) != "Writeback") {
			continue
		}
		// As in "Dirty:              356 kB".
		fields := bytes.Fields(value)
		if len(fields) != 2 || string(fields[1]) != "kB" {
			return 0, false
		}
		kib, err := strconv.ParseUint(string(fields[0]), 10, 64)
		if err != nil {
			return 0, false
		}
		total += kib << 10
		found++
	}
	return total, found == 2
}
