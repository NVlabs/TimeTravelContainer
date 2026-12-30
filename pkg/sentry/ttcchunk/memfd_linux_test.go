// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ttcchunk

import (
	"testing"

	"golang.org/x/sys/unix"
)

// newMemfd returns a memfd named name, as the Sentry's memory file is.
func newMemfd(t *testing.T, name string) int {
	t.Helper()
	fd, err := unix.MemfdCreate(name, 0)
	if err != nil {
		t.Fatalf("memfd_create: %v", err)
	}
	return fd
}
