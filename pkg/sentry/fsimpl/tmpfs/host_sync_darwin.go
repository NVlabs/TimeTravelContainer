// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build darwin

package tmpfs

import "golang.org/x/sys/unix"

func syncFileData(fd int) error { return unix.Fsync(fd) }

// adviseFile: Darwin has no posix_fadvise(2); its page cache takes no
// advice.
func adviseFile(fd int, offset, length int64, advice int32) error {
	return nil
}

// syncFileRange: Darwin has no sync_file_range(2). Waiting for the range's
// write-out syncs the file's data; starting it does nothing.
func syncFileRange(fd int, offset, nbytes int64, flags uint32) error {
	const waitAfter = 4 // linux.SYNC_FILE_RANGE_WAIT_AFTER
	if flags&waitAfter != 0 {
		return unix.Fsync(fd)
	}
	return nil
}

// hostFileWritesAhead: APFS is a copy-on-write file system, which allocates
// blocks for every write: zeros written ahead would spare its syncs nothing.
func hostFileWritesAhead(fd int) bool {
	return false
}
