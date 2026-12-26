// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package cluster

import (
	"os"

	"golang.org/x/sys/unix"
)

// reserveSpace allocates file's blocks up to size without changing its size,
// so that writing there takes no more room of its filesystem.
func reserveSpace(file *os.File, size int64) error {
	conn, err := file.SyscallConn()
	if err != nil {
		return err
	}
	var allocateErr error
	if err := conn.Control(func(fd uintptr) {
		for {
			allocateErr = unix.Fallocate(int(fd), unix.FALLOC_FL_KEEP_SIZE, 0, size)
			if allocateErr != unix.EINTR {
				return
			}
		}
	}); err != nil {
		return err
	}
	if allocateErr != nil {
		return os.NewSyscallError("fallocate", allocateErr)
	}
	return nil
}

// openShared opens path with direct I/O, or without it where the filesystem
// does not allow it.
func openShared(path string, flags int) (int, error) {
	fd, err := unix.Open(path, flags|unix.O_DIRECT|unix.O_CLOEXEC, 0600)
	if err == unix.EINVAL {
		fd, err = unix.Open(path, flags|unix.O_CLOEXEC, 0600)
	}
	if err != nil {
		return -1, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return fd, nil
}
