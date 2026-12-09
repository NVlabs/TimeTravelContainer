// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package vfs

import (
	"cmp"
	"slices"
	"unsafe"
)

// sortFilesByAddress sorts files by their addresses.
func sortFilesByAddress(files []*FileDescription) {
	slices.SortFunc(files, func(a, b *FileDescription) int {
		return cmp.Compare(uintptr(unsafe.Pointer(a)), uintptr(unsafe.Pointer(b)))
	})
}
