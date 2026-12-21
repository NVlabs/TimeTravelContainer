// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package overlay

import (
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
	"gvisor.dev/gvisor/pkg/sync"
)

// maxCachedDentries is the most dentries with no references that the overlays
// of a process keep, unless SetDentryCacheSize allows fewer.
const maxCachedDentries = 1000

// dentryCache lists the dentries that overlays keep with no references, which
// path walks would otherwise rebuild from every layer (see
// dentry.checkDropLocked).
//
// One cache serves every overlay of the process: each branch of a sandbox,
// and each container. A kept dentry holds its layers' dentries, and a gofer's
// hold descriptors beyond what the gofer's own cache of dentries is allowed
// (see gofer.SetDentryCacheSize). With a cache for each overlay, idle ones
// went on holding theirs, and the gofer that ran out could take none of them
// back: every path that a sandbox touched failed.
type dentryCache struct {
	// mu protects the fields below.
	mu sync.Mutex

	// dentries lists the kept dentries, most recently kept first. A dentry
	// that a walk takes a reference on stays listed, until eviction passes
	// it over.
	dentries dentryList

	// len is how many dentries are listed.
	len uint64

	// max is the most dentries kept.
	max uint64
}

// sharedDentryCache is the cache of every overlay of the process.
var sharedDentryCache = dentryCache{max: maxCachedDentries}

// SetDentryCacheSize sizes the overlays' cache from size, the size of the
// process's cache of gofer dentries (see gofer.SetDentryCacheSize): the
// overlays keep up to half as many, which hold as many gofer dentries again,
// and no more than maxCachedDentries. A negative size leaves the default.
func SetDentryCacheSize(size int) {
	if size < 0 {
		return
	}
	max := uint64(size) / 2
	if max > maxCachedDentries {
		max = maxCachedDentries
	}
	sharedDentryCache.mu.Lock()
	sharedDentryCache.max = max
	sharedDentryCache.mu.Unlock()
}

// Values of filesystem.caching.
const (
	cachingUnknown = iota
	cachingOn
	cachingOff
)

// cachesDentries returns whether fs keeps dentries with no references.
//
// An overlay over another overlay keeps none. Eviction destroys another
// overlay's dentries with its own renameMu still locked (see
// dentryCache.takeVictim), and destroying a dentry of an overlay over this
// one would lock this one's: one that keeps nothing never has its dentries
// evicted. The overlay under it keeps the dentries that it releases.
//
// Preconditions: fs.renameMu must be locked for writing.
func (fs *filesystem) cachesDentries() bool {
	if fs.caching == cachingUnknown {
		fs.caching = cachingOn
		if isOverlayLayer(fs.opts.UpperRoot) {
			fs.caching = cachingOff
		}
		for _, lowerRoot := range fs.opts.LowerRoots {
			if isOverlayLayer(lowerRoot) {
				fs.caching = cachingOff
			}
		}
	}
	return fs.caching == cachingOn
}

// isOverlayLayer returns whether the layer whose root is vd is an overlay.
func isOverlayLayer(vd vfs.VirtualDentry) bool {
	if !vd.Ok() {
		return false
	}
	_, ok := vd.Mount().Filesystem().Impl().(*filesystem)
	return ok
}

// cacheLocked lists d in the cache, or marks it referenced if it is listed,
// and trims the cache if it then lists more than it keeps. It returns false,
// leaving d to its caller to destroy, if the cache keeps nothing.
//
// Preconditions:
//   - d.fs.renameMu must be locked for writing.
//   - d.refs == 0.
func (d *dentry) cacheLocked(ctx context.Context) bool {
	if d.cached {
		// Marking it rather than moving it keeps the cache's lock, which
		// every overlay shares, out of each walk through a kept dentry.
		d.cacheReferenced.Store(true)
		return true
	}
	c := &sharedDentryCache
	c.mu.Lock()
	if c.max == 0 {
		c.mu.Unlock()
		return false
	}
	c.dentries.PushFront(&d.cacheEntry)
	c.len++
	d.cached = true
	over := c.len > c.max
	c.mu.Unlock()
	if over {
		d.fs.trimCacheLocked(ctx)
	}
	return true
}

// removeFromCacheLocked removes d from the cache, or from the dentries that
// its filesystem has yet to settle, if it is listed.
//
// Preconditions: d.fs.renameMu must be locked for writing.
func (d *dentry) removeFromCacheLocked() {
	if d.restored {
		d.fs.restoredCache.Remove(&d.cacheEntry)
		d.restored = false
		return
	}
	if d.cached {
		c := &sharedDentryCache
		c.mu.Lock()
		c.removeLocked(d)
		c.mu.Unlock()
	}
}

// removeLocked removes d from c.
//
// Preconditions:
//   - c.mu must be locked.
//   - d.fs.renameMu must be locked for writing.
//   - d.cached.
func (c *dentryCache) removeLocked(d *dentry) {
	c.dentries.Remove(&d.cacheEntry)
	c.len--
	d.cached = false
	d.cacheReferenced.Store(false)
}

// trimCacheLocked destroys the dentries that the cache lists beyond what it
// keeps, least recently used first, as far as fs can evict them (see
// dentryCache.takeVictim).
//
// Preconditions: fs.renameMu must be locked for writing.
//
// +checklocksignore: takeVictim locks the renameMu of the victim's filesystem.
func (fs *filesystem) trimCacheLocked(ctx context.Context) {
	if fs.trimming {
		return
	}
	fs.trimming = true
	for {
		victim := sharedDentryCache.takeVictim(fs)
		if victim == nil {
			break
		}
		// A dentry that a walk took a reference on comes back to the cache
		// when its last reference goes; one with watches stays as long as
		// they do (see dentry.checkDropLocked).
		if victim.refs.Load() == 0 && victim.watches.Size() == 0 {
			// This may cache the victim's parent, which only the victim held,
			// and which a later turn evicts if the cache is still full.
			victim.destroyLocked(ctx)
		}
		if owner := victim.fs; owner != fs {
			owner.trimming = false
			owner.renameMu.mu.Unlock()
			owner.vfsfs.DecRef(ctx)
		}
	}
	fs.trimming = false
}

// takeVictim removes from c, and returns, the dentry that fs evicts next: the
// least recently used, but that one marked referenced since eviction last
// passed it over gets a second chance. It returns nil if c lists no more than
// it keeps, or none that fs can evict.
//
// A victim of another filesystem is taken with a reference on that filesystem
// and its renameMu locked for writing, and its trimming set, which the caller
// undoes after it evicts the victim. takeVictim passes over the dentries of a
// filesystem whose renameMu is held, or that is being released: it may not
// wait for another overlay's renameMu with fs's locked, and the filesystem
// trims or evicts its own once it is done.
//
// Preconditions: fs.renameMu must be locked for writing.
//
// +checklocksignore: the victim's filesystem's renameMu is locked by TryLock.
func (c *dentryCache) takeVictim(fs *filesystem) *dentry {
	c.mu.Lock()
	defer c.mu.Unlock()
	// Each listed dentry is looked at no more than twice: once to clear its
	// mark, once to evict it.
	for e, budget := c.dentries.Back(), 2*c.len; e != nil && budget > 0 && c.len > c.max; budget-- {
		d := e.d
		prev := e.Prev()
		if d.cacheReferenced.Load() {
			d.cacheReferenced.Store(false)
			c.dentries.Remove(e)
			c.dentries.PushFront(e)
		} else if owner := d.fs; owner == fs {
			c.removeLocked(d)
			return d
		} else if owner.renameMu.mu.TryLock() {
			if !owner.released && owner.vfsfs.TryIncRef() {
				owner.trimming = true
				c.removeLocked(d)
				return d
			}
			owner.renameMu.mu.Unlock()
		}
		if prev == nil {
			// Go around again, to the dentries that were given a second
			// chance.
			prev = c.dentries.Back()
		}
		e = prev
	}
	return nil
}

// evictCachedDentriesLocked destroys the dentries that fs kept, and their
// parents that only they held.
//
// It leaves other filesystems' dentries in the cache: they may be those of
// another branch of the sandbox, which goes on running while this one is
// saved or released.
//
// Preconditions: fs.renameMu must be locked for writing.
func (fs *filesystem) evictCachedDentriesLocked(ctx context.Context) {
	fs.settleRestoredLocked(ctx)
	trimming := fs.trimming
	fs.trimming = true
	var victims []*dentry
	for {
		victims = victims[:0]
		c := &sharedDentryCache
		c.mu.Lock()
		for e := c.dentries.Front(); e != nil; e = e.Next() {
			if e.d.fs == fs {
				victims = append(victims, e.d)
			}
		}
		c.mu.Unlock()
		if len(victims) == 0 {
			break
		}
		for _, d := range victims {
			d.removeFromCacheLocked()
			if d.refs.Load() == 0 {
				// This may cache d's parent, which only d held, and the next
				// pass destroys it.
				d.destroyLocked(ctx)
			}
		}
	}
	fs.trimming = trimming
}

// settleRestoredLocked keeps or destroys, as dentry.checkDropLocked would, the
// dentries that fs kept when it was saved (see filesystem.restoredCache).
//
// Preconditions: fs.renameMu must be locked for writing.
func (fs *filesystem) settleRestoredLocked(ctx context.Context) {
	if fs.restoredCache.Empty() {
		return
	}
	var restored []*dentry
	for !fs.restoredCache.Empty() {
		d := fs.restoredCache.Front().d
		d.removeFromCacheLocked()
		restored = append(restored, d)
	}
	for _, d := range restored {
		d.checkDropLocked(ctx)
	}
}
