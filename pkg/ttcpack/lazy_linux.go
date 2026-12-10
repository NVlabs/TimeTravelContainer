// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package ttcpack

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// openForReading opens path to read it without changing its access time, as
// writing a pack reads every file of an image: with O_NOATIME, which only the
// file's owner may ask for, and as usual where it may not.
func openForReading(path string) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOATIME, 0)
	if errors.Is(err, unix.EPERM) {
		return os.Open(path)
	}
	return file, err
}

// startWriteback starts writing the data of the file fd back, so that the
// sync of a fetch's first file commits every file's: see populate.
func startWriteback(fd int) {
	_ = unix.SyncFileRange(fd, 0, 0, unix.SYNC_FILE_RANGE_WRITE)
}
