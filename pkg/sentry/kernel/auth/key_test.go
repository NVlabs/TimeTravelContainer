// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package auth

import (
	"testing"

	"gvisor.dev/gvisor/pkg/errors/linuxerr"
)

// TestReleaseUnheldFreesRoom checks that a set full of keys that nothing holds
// takes new ones once they are released, and keeps those still held.
func TestReleaseUnheldFreesRoom(t *testing.T) {
	var s KeySet
	creds := NewRootCredentials(NewRootUserNamespace())
	const limit = 4
	var keys []*Key
	for i := 0; i < limit; i++ {
		k, err := s.Add("_ses", creds, 0, limit)
		if err != nil {
			t.Fatalf("Add #%d: %v", i, err)
		}
		keys = append(keys, k)
	}
	if _, err := s.Add("_ses", creds, 0, limit); !linuxerr.Equals(linuxerr.EDQUOT, err) {
		t.Fatalf("Add to a full set: got %v, want EDQUOT", err)
	}

	kept := keys[1]
	s.ReleaseUnheld(func(k *Key) bool { return k == kept })
	for _, k := range keys {
		got, err := s.Lookup(k.ID)
		if k == kept {
			if err != nil || got != k || k.Released() {
				t.Errorf("held key %d: Lookup = %v, %v; Released = %t", k.ID, got, err, k.Released())
			}
			continue
		}
		if !linuxerr.Equals(linuxerr.ENOKEY, err) || !k.Released() {
			t.Errorf("unheld key %d: Lookup error = %v, Released = %t; want ENOKEY, true", k.ID, err, k.Released())
		}
	}
	for i := 1; i < limit; i++ {
		if _, err := s.Add("_ses", creds, 0, limit); err != nil {
			t.Fatalf("Add #%d after the release: %v", i, err)
		}
	}
}
