// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package platform

import (
	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/hostarch"
)

// MaxPortableUserAddress returns the first address that systrap gives no
// application on this host: it keeps the top 1/128 of the host's task size,
// where it places its stub at random (see systrap's maxStubUserAddress). A
// platform with more addresses gives applications no more than these, so that
// its address spaces can move to systrap, as a branch's do when it is
// restored on another platform: an address space that KVM laid out with all
// of its addresses has its stack, shared libraries and vDSO where systrap's
// stub has its own memory.
func MaxPortableUserAddress() hostarch.Addr {
	band := (linux.TaskSize >> 7) &^ (hostarch.PageSize - 1)
	return hostarch.Addr(linux.TaskSize - band)
}
