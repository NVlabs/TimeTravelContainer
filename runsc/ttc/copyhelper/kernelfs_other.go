// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build !linux

package copyhelper

// kernelFilesystem reports whether the directory at name is on a filesystem
// of the kernel's interfaces, as Linux's /proc and /sys are: no other system
// has them where a copy finds them.
func kernelFilesystem(string) (bool, error) {
	return false, nil
}
