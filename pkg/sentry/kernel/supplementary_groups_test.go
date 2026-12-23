// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package kernel_test

import (
	"slices"
	"testing"

	"gvisor.dev/gvisor/pkg/sentry/fsimpl/testutil"
	"gvisor.dev/gvisor/pkg/sentry/fsimpl/tmpfs"
	"gvisor.dev/gvisor/pkg/sentry/kernel/auth"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
)

// TestSetExtraGIDsSorts checks that setgroups(2) leaves a process's
// supplementary groups sorted, duplicates and all, as Linux's does, so that
// getgroups(2) lists them so.
func TestSetExtraGIDsSorts(t *testing.T) {
	k, err := testutil.Boot()
	if err != nil {
		t.Fatalf("Boot: %v", err)
	}
	ctx := k.SupervisorContext()
	creds := auth.CredentialsFromContext(ctx)
	mntns, err := k.VFS().NewMountNamespace(ctx, creds, "", tmpfs.Name, &vfs.MountOptions{}, k)
	if err != nil {
		t.Fatalf("NewMountNamespace: %v", err)
	}
	root := mntns.Root(ctx)
	defer root.DecRef(ctx)
	task, err := testutil.CreateTask(ctx, "init", k.GlobalInit(), mntns, root, root)
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	if err := task.SetExtraGIDs([]auth.GID{30, 10, 20, 10}); err != nil {
		t.Fatalf("SetExtraGIDs: %v", err)
	}
	if got, want := task.Credentials().ExtraKGIDs, []auth.KGID{10, 10, 20, 30}; !slices.Equal(got, want) {
		t.Errorf("supplementary groups %v, want %v", got, want)
	}
}
