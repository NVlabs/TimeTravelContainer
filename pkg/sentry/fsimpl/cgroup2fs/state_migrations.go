// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package cgroup2fs

import (
	"gvisor.dev/gvisor/pkg/state"
)

// How this package's types load from what builds before TTC's merge of
// upstream gVisor through 2026-10-28 (TTC's dailies through 20261023) saved;
// see pkg/state/migrate.go, and runsc/ttcd/schemas for their shapes.
func init() {
	// Older builds had no cgroup.freeze: no cgroup was frozen, and no task held
	// a freeze credit.
	state.RegisterMigration(state.Migration{
		Type:   "pkg/sentry/fsimpl/cgroup2fs.cgroup",
		Fields: []string{"InodeAttrs", "InodeDirectoryNoNewChildren", "InodeNoopRefCount", "InodeNotAnonymous", "InodeNotSymlink", "InodeWatches", "OrderedChildren", "InodeFSOwned", "implStatFS", "locks", "fs", "parent", "eventsFile", "path", "level", "deleted", "children", "subtreeCtrls", "tasks", "tasksCount", "ctrls", "closestCtrls", "nrPopulatedChildren", "maxDescendants", "maxDepth", "nrDescendants", "killSeq", "xattrs", "bpf"},
		Zero:   []string{"freezeRequested", "nrFreezeCredits", "nrChildrenWithCredits"},
	})
	// Older builds, those since the merge too, counted the sandbox's memory
	// in no cgroup's memory.current, but each cgroup's own: TTC's containers
	// had cgroup v1 hierarchies, which nothing mounted, and no cgroup v2. They
	// counted no memory events either (see below).
	state.RegisterMigration(state.Migration{
		Type:   "pkg/sentry/fsimpl/cgroup2fs.memory",
		Fields: []string{"c", "parent", "id", "detached", "maxBytes", "highBytes"},
		Zero:   []string{"countsSandbox", "events", "localEvents", "eventsFile", "eventsLocalFile"},
	})
	// Older builds, those that counted the sandbox's memory in its
	// container's cgroup too, counted no memory events, so a cgroup restored
	// from one counts from 0, as a new one does. Their memory.events, a plain
	// file, raises no events, and they had no memory.events.local.
	state.RegisterMigration(state.Migration{
		Type:   "pkg/sentry/fsimpl/cgroup2fs.memory",
		Fields: []string{"c", "parent", "id", "detached", "maxBytes", "highBytes", "countsSandbox"},
		Zero:   []string{"events", "localEvents", "eventsFile", "eventsLocalFile"},
	})
}
