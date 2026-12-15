// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package tmpfs

import "golang.org/x/sys/unix"

func syncFileData(fd int) error { return unix.Fdatasync(fd) }

// adviseFile passes posix_fadvise(2) advice to the host file fd.
func adviseFile(fd int, offset, length int64, advice int32) error {
	return unix.Fadvise(fd, offset, length, int(advice))
}

// syncFileRange passes sync_file_range(2) to the host file fd.
func syncFileRange(fd int, offset, nbytes int64, flags uint32) error {
	return unix.SyncFileRange(fd, offset, nbytes, int(flags))
}

// hostFileWritesAhead reports whether zeros written past the end of the
// host file fd make the syncs of what is written over them cheaper (see
// regularFile.writeDiskAheadLocked): on ext4 and XFS, whose fdatasync(2)
// commits the journal for a file's new size and blocks, and not for its
// times. A copy-on-write file system allocates blocks for every write, a
// network one would send the zeros, and tmpfs syncs nothing.
func hostFileWritesAhead(fd int) bool {
	var st unix.Statfs_t
	if err := unix.Fstatfs(fd, &st); err != nil {
		return false
	}
	return st.Type == unix.EXT4_SUPER_MAGIC || st.Type == unix.XFS_SUPER_MAGIC
}
