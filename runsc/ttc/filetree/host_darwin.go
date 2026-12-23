// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package filetree

import (
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// errNoXattr is the error of a file without an extended attribute of a name.
const errNoXattr = unix.ENOATTR

// accessTime returns the access time that stat holds.
func accessTime(stat *syscall.Stat_t) time.Time {
	return time.Unix(stat.Atimespec.Unix())
}
