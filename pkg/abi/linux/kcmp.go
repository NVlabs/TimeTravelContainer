// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package linux

// Types for kcmp(2), from include/uapi/linux/kcmp.h.
const (
	KCMP_FILE      = 0
	KCMP_VM        = 1
	KCMP_FILES     = 2
	KCMP_FS        = 3
	KCMP_SIGHAND   = 4
	KCMP_IO        = 5
	KCMP_SYSVSEM   = 6
	KCMP_EPOLL_TFD = 7
)

// KcmpEpollSlot is struct kcmp_epoll_slot, from include/uapi/linux/kcmp.h.
//
// +marshal
type KcmpEpollSlot struct {
	EFD  uint32
	TFD  uint32
	TOff uint32
}
