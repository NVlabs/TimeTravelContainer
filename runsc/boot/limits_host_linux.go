// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package boot

import (
	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/sentry/limits"
)

// hostSignalsPending returns the RLIMIT_SIGPENDING that a container inherits
// from the host.
func hostSignalsPending() (limits.Limit, error) {
	var rl unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_SIGPENDING, &rl); err != nil {
		return limits.Limit{}, err
	}
	return fromHostRlimit(rl), nil
}
