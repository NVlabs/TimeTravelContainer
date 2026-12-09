// Copyright 2023 The gVisor Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package kernel

import (
	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/sentry/kernel/auth"
)

// releaseUnheldKeyringsLocked releases the keys of s that no task holds as its
// session keyring: those of tasks that exited, or that joined another one
// since. Every key operation of a task does this first, so that what a
// task can see of keys is as if each was freed when its last holder let it
// go, as in Linux.
//
// A task's session keyring changes only with the TaskSet mutex locked for
// writing, so no task can take a key meanwhile.
//
// +checklocks:ts.mu
func (ts *TaskSet) releaseUnheldKeyringsLocked(s *auth.KeySet) {
	held := make(map[*auth.Key]struct{})
	ts.forEachTaskLocked(func(t *Task) {
		// Written only with ts.mu locked for writing, which the caller holds.
		if key := t.sessionKeyring; key != nil { // +checklocksignore
			held[key] = struct{}{}
		}
	})
	s.ReleaseUnheld(func(key *auth.Key) bool {
		_, ok := held[key]
		return ok
	})
}

// joinNewSessionKeyringLocked creates a new session keyring with the given
// description, and joins it immediately.
// Preconditions: t.mu is held, and the TaskSet mutex for writing.
//
// +checklocks:t.mu
func (t *Task) joinNewSessionKeyringLocked(newKeyDesc string, newKeyPerms auth.KeyPermissions) (*auth.Key, error) {
	creds := t.Credentials()
	maxKeys := int(t.Kernel().MaxKeySetSize.Load())
	sessionKeyring, err := t.UserNamespace().Keys.Add(newKeyDesc, creds, newKeyPerms, maxKeys)
	if err != nil {
		return nil, err
	}
	t.Debugf("Joining newly-created session keyring with ID %d, permissions %v", sessionKeyring.ID, newKeyPerms)
	t.sessionKeyring = sessionKeyring
	return sessionKeyring, nil
}

// JoinSessionKeyring causes the task to join a keyring with the given
// key description (not ID).
// If `keyDesc` is nil, then the task joins a newly-instantiated session
// keyring instead.
func (t *Task) JoinSessionKeyring(keyDesc *string) (*auth.Key, error) {
	ts := t.k.tasks
	ts.mu.Lock()
	defer ts.mu.Unlock()
	ts.releaseUnheldKeyringsLocked(&t.UserNamespace().Keys)
	t.mu.Lock()
	defer t.mu.Unlock()
	creds := t.Credentials()
	possessed := creds.PossessedKeys(t.sessionKeyring, nil, nil)
	var sessionKeyring *auth.Key
	newKeyPerms := auth.DefaultUnnamedSessionKeyringPermissions
	newKeyDesc := auth.DefaultSessionKeyringName
	if keyDesc != nil {
		creds.UserNamespace.Keys.ForEach(func(k *auth.Key) bool {
			if k.Description == *keyDesc && creds.HasKeyPermission(k, possessed, auth.KeySearch) {
				sessionKeyring = k
				return true
			}
			return false
		})
		if sessionKeyring != nil {
			t.Debugf("Joining existing session keyring with ID %d", sessionKeyring.ID)
			t.sessionKeyring = sessionKeyring
			return sessionKeyring, nil
		}
		newKeyDesc = *keyDesc
		newKeyPerms = auth.DefaultNamedSessionKeyringPermissions
	}
	return t.joinNewSessionKeyringLocked(newKeyDesc, newKeyPerms)
}

// lookupKeyLocked resolves a key ID without checking permissions. The caller
// must check the permissions required by its operation. If the session keyring
// is requested but unset, it is implicitly initialized.
//
// Preconditions: t.mu is held, and the TaskSet mutex for writing.
//
// +checklocks:t.mu
func (t *Task) lookupKeyLocked(keyID auth.KeySerial) (*auth.Key, error) {
	if keyID == linux.KEY_SPEC_SESSION_KEYRING {
		if t.sessionKeyring == nil {
			return t.joinNewSessionKeyringLocked(auth.DefaultSessionKeyringName, auth.DefaultUnnamedSessionKeyringPermissions)
		}
		return t.sessionKeyring, nil
	}
	// The session keyring may belong to a previous user namespace.
	if key := t.sessionKeyring; key != nil && key.ID == keyID {
		return key, nil
	}
	return t.UserNamespace().Keys.Lookup(keyID)
}

// LookupKey looks up a key by ID and checks search permission using this task's
// credentials. keyID may be KEY_SPEC_SESSION_KEYRING.
func (t *Task) LookupKey(keyID auth.KeySerial) (*auth.Key, error) {
	ts := t.k.tasks
	ts.mu.Lock()
	defer ts.mu.Unlock()
	ts.releaseUnheldKeyringsLocked(&t.UserNamespace().Keys)
	t.mu.Lock()
	defer t.mu.Unlock()
	key, err := t.lookupKeyLocked(keyID)
	if err != nil {
		return nil, err
	}
	creds := t.Credentials()
	if !creds.HasKeyPermission(key, creds.PossessedKeys(t.sessionKeyring, nil, nil), auth.KeySearch) {
		return nil, linuxerr.EACCES
	}
	return key, nil
}

// SetPermsOnKey sets the permission bits on the given key using the task's
// credentials. keyID may be KEY_SPEC_SESSION_KEYRING.
func (t *Task) SetPermsOnKey(keyID auth.KeySerial, perms auth.KeyPermissions) error {
	ts := t.k.tasks
	ts.mu.Lock()
	defer ts.mu.Unlock()
	ts.releaseUnheldKeyringsLocked(&t.UserNamespace().Keys)
	t.mu.Lock()
	defer t.mu.Unlock()
	key, err := t.lookupKeyLocked(keyID)
	if err != nil {
		return err
	}
	creds := t.Credentials()
	possessed := creds.PossessedKeys(t.sessionKeyring, nil, nil)
	return key.SetPermsIfAllowed(creds, possessed, perms)
}
