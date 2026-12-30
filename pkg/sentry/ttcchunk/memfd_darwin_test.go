// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ttcchunk

import "testing"

// newMemfd skips the test: the host has no memfd, whose pages, and huge
// pages, the test counts as the Sentry's memory file holds them on Linux.
func newMemfd(t *testing.T, name string) int {
	t.Helper()
	t.Skipf("the host has no memfd to make %s of", name)
	return -1
}
