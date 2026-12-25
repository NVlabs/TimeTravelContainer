// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package copyhelper

import "golang.org/x/sys/unix"

// mqueueMagic is MQUEUE_MAGIC of linux/magic.h, which unix lacks.
const mqueueMagic = 0x19800202

// kernelFilesystem reports whether the directory at name is on a filesystem
// of the kernel's interfaces, as /proc and /sys are, rather than one of
// files.
func kernelFilesystem(name string) (bool, error) {
	var fs unix.Statfs_t
	if err := unix.Statfs(name, &fs); err != nil {
		return false, err
	}
	switch fs.Type {
	case unix.PROC_SUPER_MAGIC, unix.SYSFS_MAGIC, unix.DEVPTS_SUPER_MAGIC,
		unix.CGROUP_SUPER_MAGIC, unix.CGROUP2_SUPER_MAGIC, mqueueMagic,
		unix.DEBUGFS_MAGIC, unix.TRACEFS_MAGIC, unix.SECURITYFS_MAGIC,
		unix.BPF_FS_MAGIC, unix.BINFMTFS_MAGIC, unix.PSTOREFS_MAGIC,
		unix.EFIVARFS_MAGIC, unix.SELINUX_MAGIC, unix.SMACK_MAGIC,
		unix.NSFS_MAGIC:
		return true, nil
	}
	return false, nil
}
