// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build darwin

package boot

import (
	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/sentry/limits"
)

// hostSignalsPending returns the RLIMIT_SIGPENDING that a Linux host with the
// Mac's memory would give a container, as macOS has no such limit. Linux sets
// it to half of its default thread limit, which gives the threads' kernel
// stacks (16 KiB on amd64 and arm64) an eighth of memory: one queued signal for
// every 256 KiB, and at least 10 (kernel/fork.c:set_max_threads()).
func hostSignalsPending() (limits.Limit, error) {
	mem, err := unix.SysctlUint64("hw.memsize")
	if err != nil {
		return limits.Limit{}, err
	}
	n := max(mem/(256<<10), 10)
	return limits.Limit{Cur: n, Max: n}, nil
}
