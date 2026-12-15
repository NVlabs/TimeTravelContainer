// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package sparsefile

import (
	"os"

	"golang.org/x/sys/unix"
)

// punchHole deallocates length bytes of file from offset, which then read as
// zeros.
func punchHole(file *os.File, offset, length int64) error {
	return unix.Fallocate(int(file.Fd()), unix.FALLOC_FL_PUNCH_HOLE|unix.FALLOC_FL_KEEP_SIZE, offset, length)
}

// punchGap leaves a hole of length bytes from offset of a file being written
// that was not written there: on Linux, a range never written is one.
func punchGap(*os.File, int64, int64) {}
