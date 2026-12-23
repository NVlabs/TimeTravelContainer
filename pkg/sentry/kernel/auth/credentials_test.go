// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package auth

import (
	"slices"
	"testing"
)

// TestNewUserCredentialsSortsSupplementaryGroups checks that a process's
// supplementary groups are sorted, duplicates and all, as Linux's
// setgroups(2) sorts them, without changing the caller's list.
func TestNewUserCredentialsSortsSupplementaryGroups(t *testing.T) {
	given := []KGID{5678, 10, 20, 10}
	creds := NewUserCredentials(1234, 5678, given, nil, NewRootUserNamespace())
	if want := []KGID{10, 10, 20, 5678}; !slices.Equal(creds.ExtraKGIDs, want) {
		t.Errorf("supplementary groups %v, want %v", creds.ExtraKGIDs, want)
	}
	if want := []KGID{5678, 10, 20, 10}; !slices.Equal(given, want) {
		t.Errorf("the given groups became %v, want %v", given, want)
	}
}
