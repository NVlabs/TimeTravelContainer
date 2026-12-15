// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package sparsefile

import (
	"os"
	"unsafe"

	"golang.org/x/sys/unix"
)

// fpunchhole is Darwin's struct fpunchhole, the argument of F_PUNCHHOLE.
type fpunchhole struct {
	flags    uint32
	reserved uint32
	offset   int64
	length   int64
}

// punchHole deallocates the blocks wholly within length bytes of file from
// offset, which then read as zeros.
func punchHole(file *os.File, offset, length int64) error {
	const block = 4096
	start := (offset + block - 1) &^ (block - 1)
	end := (offset + length) &^ (block - 1)
	if end <= start {
		return nil
	}
	hole := fpunchhole{offset: start, length: end - start}
	if _, _, errno := unix.Syscall(unix.SYS_FCNTL, file.Fd(), unix.F_PUNCHHOLE, uintptr(unsafe.Pointer(&hole))); errno != 0 {
		return errno
	}
	return nil
}

// punchGap leaves a hole of length bytes from offset of a file being written
// that was not written there, as APFS may not without F_PUNCHHOLE. It is best
// effort: a file system without F_PUNCHHOLE keeps the zeros.
func punchGap(file *os.File, offset, length int64) {
	_ = punchHole(file, offset, length)
}
