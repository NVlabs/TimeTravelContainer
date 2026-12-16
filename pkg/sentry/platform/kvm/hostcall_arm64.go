// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build arm64
// +build arm64

package kvm

// bluepillHostCall handles an I/O exit: arm64 makes no host calls (see
// hostcall_amd64.go), so none requests one.
//
//go:nosplit
func bluepillHostCall(c *vCPU) bool {
	return false
}
