// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package bundle

import (
	"os"

	"golang.org/x/sys/unix"
)

// syncData makes what was written to f durable, as f.Sync does, but for the
// file's times: a write over blocks that the file holds then reaches the disk
// without a commit of the filesystem's journal, which f.Sync waits for.
func syncData(f *os.File) error {
	conn, err := f.SyscallConn()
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
		return err
	}
	return syncErr
}
