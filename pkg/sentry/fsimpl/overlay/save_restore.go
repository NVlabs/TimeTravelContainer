// Copyright 2020 The gVisor Authors.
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

package overlay

import (
	"context"

	gcontext "gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/refs"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
)

var _ vfs.FilesystemImplReleaseCachesExtension = (*filesystem)(nil)

// ReleaseCachesBeforeSave implements
// vfs.FilesystemImplReleaseCachesExtension.ReleaseCachesBeforeSave. It
// destroys the dentries that only the cache keeps for the filesystem (see
// dentry.checkDropLocked), which a save, or a live fork's clone, would
// otherwise carry for nothing, before the layers prepare theirs.
func (fs *filesystem) ReleaseCachesBeforeSave(ctx gcontext.Context) {
	fs.renameMu.Lock()
	fs.evictCachedDentriesLocked(ctx)
	fs.renameMu.Unlock()
}

func (d *dentry) afterLoad(context.Context) {
	d.cacheEntry.d = d
	if d.refs.Load() != -1 {
		refs.Register(d)
	}
	// The cache's list is not saved: list the dentries that the filesystem
	// kept (see dentry.checkDropLocked) for it to settle, apart from the
	// shared cache, which other filesystems evict from while this one is
	// still being restored (see filesystem.restoredCache).
	if d.refs.Load() == 0 && !d.vfsd.IsDead() && d.watches.Size() == 0 && d.parent.Load() != nil {
		d.restored = true
		d.fs.restoredCache.PushBack(&d.cacheEntry)
	}
}

// saveParent is called by stateify.
func (d *dentry) saveParent() *dentry {
	return d.parent.Load()
}

// loadParent is called by stateify.
func (d *dentry) loadParent(_ context.Context, parent *dentry) {
	d.parent.Store(parent)
}

// saveAccessACL is called by stateify.
func (d *dentry) saveAccessACL() *vfs.PosixACL {
	return d.accessACL.Load()
}

// loadAccessACL is called by stateify.
func (d *dentry) loadAccessACL(_ context.Context, accessACL *vfs.PosixACL) {
	d.accessACL.Store(accessACL)
}

// saveDefaultACL is called by stateify.
func (d *dentry) saveDefaultACL() *vfs.PosixACL {
	return d.defaultACL.Load()
}

// loadDefaultACL is called by stateify.
func (d *dentry) loadDefaultACL(_ context.Context, defaultACL *vfs.PosixACL) {
	d.defaultACL.Store(defaultACL)
}
