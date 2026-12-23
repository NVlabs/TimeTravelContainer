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

package gofer

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/lisafs"
	"gvisor.dev/gvisor/pkg/sentry/checkpoint"
	"gvisor.dev/gvisor/pkg/sentry/contexttest"
	"gvisor.dev/gvisor/pkg/sentry/ktime"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/pgalloc"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
)

func TestBoundedFillRange(t *testing.T) {
	const limit = uint64(1 << 20)
	for _, test := range []struct {
		name               string
		required, optional memmap.MappableRange
		want               memmap.MappableRange
	}{
		{
			name:     "bounded forward readahead",
			required: memmap.MappableRange{Start: 0x2000, End: 0x3000},
			optional: memmap.MappableRange{Start: 0, End: 4 << 20},
			want:     memmap.MappableRange{Start: 0x2000, End: 0x2000 + limit},
		},
		{
			name:     "small optional range",
			required: memmap.MappableRange{Start: 0x2000, End: 0x3000},
			optional: memmap.MappableRange{Start: 0x1000, End: 0x9000},
			want:     memmap.MappableRange{Start: 0x1000, End: 0x9000},
		},
		{
			name:     "large required range",
			required: memmap.MappableRange{Start: 0x2000, End: 0x2000 + 2*limit},
			optional: memmap.MappableRange{Start: 0, End: 4 << 20},
			want:     memmap.MappableRange{Start: 0x2000, End: 0x2000 + 2*limit},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := boundedFillRange(test.required, test.optional, limit); got != test.want {
				t.Fatalf("boundedFillRange(%v, %v, %#x) = %v, want %v", test.required, test.optional, limit, got, test.want)
			}
		})
	}
}

func TestLiveForkFilesystemEligibility(t *testing.T) {
	id := checkpoint.ResourceID{ContainerName: "container", Path: "/data"}
	tests := []struct {
		name     string
		fs       filesystem
		decision vfs.LiveForkFilesystemDecision
		reason   string
	}{
		{name: "directfs", fs: filesystem{opts: filesystemOptions{directfs: directfsOpts{enabled: true}}, iopts: InternalFilesystemOptions{ReadOnly: true, UniqueID: id}}, decision: vfs.LiveForkFilesystemReject, reason: "directfs"},
		{name: "writable server", fs: filesystem{iopts: InternalFilesystemOptions{UniqueID: id}}, decision: vfs.LiveForkFilesystemReject, reason: "not read-only"},
		{name: "missing identity", fs: filesystem{iopts: InternalFilesystemOptions{ReadOnly: true}}, decision: vfs.LiveForkFilesystemReject, reason: "no stable resource ID"},
		{name: "read-only lisafs", fs: filesystem{iopts: InternalFilesystemOptions{ReadOnly: true, UniqueID: id}}, decision: vfs.LiveForkFilesystemShareExternal},
	}
	for i := range tests {
		tc := &tests[i]
		t.Run(tc.name, func(t *testing.T) {
			got := tc.fs.LiveForkFilesystemEligibility()
			if got.Decision != tc.decision {
				t.Errorf("decision: got %q, want %q", got.Decision, tc.decision)
			}
			if tc.reason != "" && !strings.Contains(got.Reason, tc.reason) {
				t.Errorf("reason %q does not contain %q", got.Reason, tc.reason)
			}
			if tc.decision == vfs.LiveForkFilesystemShareExternal {
				if !got.ReadOnly || !got.RequiresReadOnlyMount || got.StableIdentity != id.String() || got.SourceClass != "external-gofer" {
					t.Errorf("share-external eligibility: %+v", got)
				}
			}
		})
	}
}

func TestLiveForkResourcePreservesSourceConnection(t *testing.T) {
	root := &lisafsInode{}
	fs := &filesystem{root: &dentry{inode: &root.inode}}
	root.impl = root
	resource := &liveForkFilesystemResource{source: fs}
	resource.preserveSharedConnection()
	if !fs.iopts.LeakConnection {
		t.Fatal("live-fork resource left the shared LISAFS connection branch-owned")
	}
	if !root.borrowedControlFD {
		t.Fatal("live-fork resource left the shared root FD branch-owned")
	}
}

func TestDestroyIdempotent(t *testing.T) {
	ctx := contexttest.Context(t)
	fs := filesystem{
		mf:         pgalloc.MemoryFileFromContext(ctx),
		inoByKey:   make(map[inoKey]uint64),
		inodeByKey: make(map[inoKey]*inode),
		clock:      ktime.RealtimeClockFromContext(ctx),
		// Test relies on no dentry being held in the cache.
		dentryCache: &dentryCache{maxCachedDentries: 0},
		client:      &lisafs.Client{},
	}

	parentInode := lisafs.Inode{
		ControlFD: 1,
		Stat: lisafs.Statx{
			Mask: linux.STATX_TYPE | linux.STATX_MODE,
			Mode: linux.S_IFDIR | 0666,
		},
	}
	parent, err := fs.newLisafsDentry(ctx, &parentInode)
	if err != nil {
		t.Fatalf("fs.newDentry(): %v", err)
	}

	childInode := lisafs.Inode{
		ControlFD: 2,
		Stat: lisafs.Statx{
			Mask: linux.STATX_TYPE | linux.STATX_MODE | linux.STATX_SIZE,
			Mode: linux.S_IFREG | 0666,
			Size: 0,
		},
	}

	child, err := fs.newLisafsDentry(ctx, &childInode)
	if err != nil {
		t.Fatalf("fs.newDentry(): %v", err)
	}
	parent.opMu.Lock()
	parent.childrenMu.Lock()
	parent.cacheNewChildLocked(child, "child")
	parent.childrenMu.Unlock()
	parent.opMu.Unlock()

	fs.renameMu.Lock()
	defer fs.renameMu.Unlock()
	child.checkCachingLocked(ctx, true /* renameMuWriteLocked */)
	if got := child.refs.Load(); got != -1 {
		t.Fatalf("child.refs=%d, want: -1", got)
	}
	// Parent will also be destroyed when child reference is removed.
	if got := parent.refs.Load(); got != -1 {
		t.Fatalf("parent.refs=%d, want: -1", got)
	}
	child.checkCachingLocked(ctx, true /* renameMuWriteLocked */)
	child.checkCachingLocked(ctx, true /* renameMuWriteLocked */)
}

// A gofer with no descriptors left gets some back.
//
// The cache is where they are: the gofer holds one host descriptor for every
// dentry cached here, and it cannot close what this side still refers to.
// Evicting only when the cache passed its own count left a gofer at EMFILE
// sitting on thousands of dentries nobody was using, and the sandbox failed
// every path it touched from then until it was restarted.
func TestAGoferOutOfDescriptorsHasTheCacheGivenBack(t *testing.T) {
	ctx := contexttest.Context(t)
	fs := filesystem{
		mf:          pgalloc.MemoryFileFromContext(ctx),
		inoByKey:    make(map[inoKey]uint64),
		inodeByKey:  make(map[inoKey]*inode),
		clock:       ktime.RealtimeClockFromContext(ctx),
		dentryCache: &dentryCache{maxCachedDentries: 8},
		client:      &lisafs.Client{},
	}
	parent, err := fs.newLisafsDentry(ctx, &lisafs.Inode{
		ControlFD: 1,
		Stat: lisafs.Statx{
			Mask: linux.STATX_TYPE | linux.STATX_MODE,
			Mode: linux.S_IFDIR | 0666,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Enough idle children to fill the cache.
	for i := 0; i < 8; i++ {
		child, err := fs.newLisafsDentry(ctx, &lisafs.Inode{
			ControlFD: lisafs.FDID(i + 2),
			Stat: lisafs.Statx{
				Mask: linux.STATX_TYPE | linux.STATX_MODE | linux.STATX_SIZE,
				Mode: linux.S_IFREG | 0666,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		parent.opMu.Lock()
		parent.childrenMu.Lock()
		parent.cacheNewChildLocked(child, fmt.Sprintf("child%d", i))
		parent.childrenMu.Unlock()
		parent.opMu.Unlock()
		fs.renameMu.Lock()
		child.checkCachingLocked(ctx, true /* renameMuWriteLocked */)
		fs.renameMu.Unlock()
	}
	fs.dentryCache.mu.Lock()
	filled := fs.dentryCache.dentriesLen
	fs.dentryCache.mu.Unlock()
	if filled == 0 {
		t.Fatal("nothing was cached, so there is nothing this test can be about")
	}

	// Nothing has said anything is wrong, so the cache stays.
	fs.renameMu.Lock()
	parent.checkCachingLocked(ctx, true /* renameMuWriteLocked */)
	fs.renameMu.Unlock()
	fs.dentryCache.mu.Lock()
	quiet := fs.dentryCache.dentriesLen
	fs.dentryCache.mu.Unlock()
	if quiet < filled {
		t.Fatalf("the cache dropped from %d to %d with no shortage reported", filled, quiet)
	}

	// A gofer says it is out. The next dentry that goes idle gives half back —
	// and it need not be one on the connection that was refused, which is the
	// point of keeping this beside the cache.
	fs.dentryCache.starved.Store(true)
	fs.renameMu.Lock()
	parent.checkCachingLocked(ctx, true /* renameMuWriteLocked */)
	fs.renameMu.Unlock()
	fs.dentryCache.mu.Lock()
	after := fs.dentryCache.dentriesLen
	fs.dentryCache.mu.Unlock()
	if after > fs.dentryCache.maxCachedDentries/2 {
		t.Fatalf("a gofer out of descriptors was left holding %d of %d cached dentries", after, quiet)
	}
}

// newCachingTestFilesystem returns a filesystem on cache with a directory
// whose n idle children cache has taken.
func newCachingTestFilesystem(t *testing.T, cache *dentryCache, n int) *filesystem {
	t.Helper()
	ctx := contexttest.Context(t)
	fs := &filesystem{
		mf:          pgalloc.MemoryFileFromContext(ctx),
		inoByKey:    make(map[inoKey]uint64),
		inodeByKey:  make(map[inoKey]*inode),
		clock:       ktime.RealtimeClockFromContext(ctx),
		dentryCache: cache,
		client:      &lisafs.Client{},
	}
	parent, err := fs.newLisafsDentry(ctx, &lisafs.Inode{
		ControlFD: 1,
		Stat: lisafs.Statx{
			Mask: linux.STATX_TYPE | linux.STATX_MODE,
			Mode: linux.S_IFDIR | 0666,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < n; i++ {
		child, err := fs.newLisafsDentry(ctx, &lisafs.Inode{
			ControlFD: lisafs.FDID(i + 2),
			Stat: lisafs.Statx{
				Mask: linux.STATX_TYPE | linux.STATX_MODE | linux.STATX_SIZE,
				Mode: linux.S_IFREG | 0666,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		parent.opMu.Lock()
		parent.childrenMu.Lock()
		parent.cacheNewChildLocked(child, fmt.Sprintf("child%d", i))
		parent.childrenMu.Unlock()
		parent.opMu.Unlock()
		fs.renameMu.Lock()
		child.checkCachingLocked(ctx, true /* renameMuWriteLocked */)
		fs.renameMu.Unlock()
	}
	return fs
}

// cachedOf returns how many of cache's dentries are fs's.
func cachedOf(cache *dentryCache, fs *filesystem) int {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	n := 0
	for e := cache.dentries.Front(); e != nil; e = e.Next() {
		if e.d.inode.fs == fs {
			n++
		}
	}
	return n
}

// Saving or releasing one filesystem empties the cache of its own dentries
// only. The cache is shared by every gofer filesystem of a sandbox, those of
// its other branches among them, which go on running meanwhile: evicting
// theirs emptied every branch's cache whenever one was forked.
func TestEvictAllLeavesOtherFilesystemsDentries(t *testing.T) {
	ctx := contexttest.Context(t)
	shared := &dentryCache{maxCachedDentries: 100}
	saved := newCachingTestFilesystem(t, shared, 4)
	running := newCachingTestFilesystem(t, shared, 3)
	if cachedOf(shared, saved) == 0 || cachedOf(shared, running) == 0 {
		t.Fatalf("cached %d and %d dentries, so there is nothing this test can be about", cachedOf(shared, saved), cachedOf(shared, running))
	}
	before := cachedOf(shared, running)

	saved.renameMu.Lock()
	saved.evictAllCachedDentriesLocked(ctx)
	saved.renameMu.Unlock()

	if got := cachedOf(shared, saved); got != 0 {
		t.Errorf("%d of the evicted filesystem's dentries are still cached", got)
	}
	if got := cachedOf(shared, running); got != before {
		t.Errorf("the other filesystem's cached dentries went from %d to %d", before, got)
	}
}

// A restored filesystem uses this process's global cache when there is one,
// as a new one does, rather than the copy of its source's that its image
// holds: a live fork's branches must share one, since they share their gofers'
// descriptors.
func TestRestoredFilesystemUsesGlobalCache(t *testing.T) {
	ctx := contexttest.Context(t)
	old := globalDentryCache
	defer func() { globalDentryCache = old }()

	globalDentryCache = nil
	own := &dentryCache{maxCachedDentries: 5}
	fs := &filesystem{dentryCache: own}
	fs.afterLoad(ctx)
	if fs.dentryCache != own {
		t.Errorf("with no global cache, a restored filesystem lost its own")
	}

	globalDentryCache = &dentryCache{maxCachedDentries: 9}
	fs = &filesystem{dentryCache: &dentryCache{maxCachedDentries: 5}}
	fs.afterLoad(ctx)
	if fs.dentryCache != globalDentryCache {
		t.Errorf("a restored filesystem kept its image's cache rather than the global one")
	}
}

func TestStringFixedCache(t *testing.T) {
	names := []string{"a", "b", "c"}
	cache := stringFixedCache{}

	cache.init(uint64(len(names)))
	if inited := cache.isInited(); !inited {
		t.Fatalf("cache.isInited(): %v, want: true", inited)
	}
	for _, s := range names {
		victim := cache.add(s)
		if victim != "" {
			t.Fatalf("cache.add(): %v, want: \"\"", victim)
		}
	}
	for _, s := range names {
		victim := cache.add("something")
		if victim != s {
			t.Fatalf("cache.add(): %v, want: %v", victim, s)
		}
	}
}

func TestXattrCacheValues(t *testing.T) {
	ino := &inode{}

	// 1. Initial state
	if _, _, found := ino.xattrCache.get("user.foo"); found {
		t.Errorf("get(user.foo) got found=true, want false")
	}

	// 2. Cache present xattr
	ino.xattrCache.add("user.foo", "bar")
	val, negative, found := ino.xattrCache.get("user.foo")
	if !found || negative || val != "bar" {
		t.Errorf("get(user.foo) = (%q, %v, %v), want (%q, false, true)", val, negative, found, "bar")
	}

	// 3. Cache negative xattr
	ino.xattrCache.addNegative("user.neg")
	val, negative, found = ino.xattrCache.get("user.neg")
	if !found || !negative || val != "" {
		t.Errorf("get(user.neg) = (%q, %v, %v), want (%q, true, true)", val, negative, found, "")
	}

	// Overwrite negative xattr with present xattr
	ino.xattrCache.add("user.neg", "baz")
	val, negative, found = ino.xattrCache.get("user.neg")
	if !found || negative || val != "baz" {
		t.Errorf("get(user.neg) = (%q, %v, %v), want (%q, false, true)", val, negative, found, "baz")
	}

	// 4. Overlay opaque xattr
	ino.xattrCache.addNegative(xattrOverlayOpaque)
	val, negative, found = ino.xattrCache.get(xattrOverlayOpaque)
	if !found || !negative || val != "" {
		t.Errorf("get(xattrOverlayOpaque) = (%q, %v, %v), want (%q, true, true)", val, negative, found, "")
	}

	// Overwrite overlay opaque xattr with present xattr
	ino.xattrCache.add(xattrOverlayOpaque, "y")
	val, negative, found = ino.xattrCache.get(xattrOverlayOpaque)
	if !found || negative || val != "y" {
		t.Errorf("get(xattrOverlayOpaque) = (%q, %v, %v), want (%q, false, true)", val, negative, found, "y")
	}
}

func TestXattrCacheList(t *testing.T) {
	ino := &inode{}

	// 1. Initial state
	if _, found := ino.xattrCache.getList(); found {
		t.Errorf("getList() got found=true, want false")
	}

	// 2. Cache empty list
	ino.xattrCache.setList([]string{})
	list, found := ino.xattrCache.getList()
	if !found || len(list) != 0 {
		t.Errorf("getList() = (%v, %v), want ([], true)", list, found)
	}

	// 3. Cache non-empty list
	initialList := []string{"user.foo", "user.bar"}
	ino.xattrCache.setList(initialList)
	list, found = ino.xattrCache.getList()
	if !found || !slices.Equal(list, initialList) {
		t.Errorf("getList() = (%v, %v), want (%v, true)", list, found, initialList)
	}

	// 4. Cache new xattr updates list
	ino.xattrCache.add("user.baz", "val")
	wantList := []string{"user.foo", "user.bar", "user.baz"}
	list, found = ino.xattrCache.getList()
	if !found || !slices.Equal(list, wantList) {
		t.Errorf("getList() = (%v, %v), want (%v, true)", list, found, wantList)
	}

	// 5. Cache existing xattr does not duplicate in list
	ino.xattrCache.add("user.foo", "val2")
	list, found = ino.xattrCache.getList()
	if !found || !slices.Equal(list, wantList) {
		t.Errorf("getList() = (%v, %v), want (%v, true)", list, found, wantList)
	}

	// 6. Cache negative xattr removes from list
	ino.xattrCache.addNegative("user.bar")
	wantList = []string{"user.foo", "user.baz"}
	list, found = ino.xattrCache.getList()
	if !found || !slices.Equal(list, wantList) {
		t.Errorf("getList() = (%v, %v), want (%v, true)", list, found, wantList)
	}
}

func hostKey(ino uint64) inoKey  { return inoKey{ino: ino, devMajor: 8, devMinor: 1} }
func otherKey(ino uint64) inoKey { return inoKey{ino: ino, devMajor: 8, devMinor: 2} }

type inoTree struct {
	fs                  *filesystem
	dir, file, off, syn *dentry
}

// newInoTree returns a filesystem whose root, on host device 8:1, holds the
// directory "dir" with the regular file "file", the regular file "off" on
// device 8:2 and the synthetic directory "syn".
func newInoTree(t *testing.T) *inoTree {
	t.Helper()
	ctx := contexttest.Context(t)
	fs := &filesystem{
		mf:           pgalloc.MemoryFileFromContext(ctx),
		inoByKey:     make(map[inoKey]uint64),
		inodeByKey:   make(map[inoKey]*inode),
		clock:        ktime.RealtimeClockFromContext(ctx),
		dentryCache:  &dentryCache{maxCachedDentries: 100},
		client:       &lisafs.Client{},
		hostDevMajor: 8,
		hostDevMinor: 1,
	}
	fd := lisafs.FDID(0)
	add := func(parent *dentry, name string, mode uint16, key inoKey) *dentry {
		fd++
		d, err := fs.newLisafsDentry(ctx, &lisafs.Inode{
			ControlFD: fd,
			Stat: lisafs.Statx{
				Mask:     linux.STATX_TYPE | linux.STATX_MODE | linux.STATX_SIZE | linux.STATX_INO,
				Mode:     mode | 0755,
				Ino:      key.ino,
				DevMajor: key.devMajor,
				DevMinor: key.devMinor,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if parent != nil {
			linkInoTestChild(parent, name, d)
		}
		return d
	}
	fs.root = add(nil, "", linux.S_IFDIR, hostKey(2))
	tree := &inoTree{fs: fs}
	tree.dir = add(fs.root, "dir", linux.S_IFDIR, hostKey(10))
	tree.file = add(tree.dir, "file", linux.S_IFREG, hostKey(100))
	tree.off = add(fs.root, "off", linux.S_IFREG, otherKey(7))
	tree.syn = fs.newSyntheticDentry(&createSyntheticOpts{name: "syn", mode: linux.ModeDirectory | 0755})
	linkInoTestChild(fs.root, "syn", tree.syn)
	return tree
}

func linkInoTestChild(parent *dentry, name string, child *dentry) {
	parent.opMu.Lock()
	parent.childrenMu.Lock()
	parent.cacheNewChildLocked(child, name)
	parent.childrenMu.Unlock()
	parent.opMu.Unlock()
}

func wantIno(t *testing.T, fs *filesystem, key inoKey, want uint64) {
	t.Helper()
	if got := fs.inoFromKey(key); got != want {
		t.Errorf("inoFromKey(%+v) = %d, want %d", key, got, want)
	}
}

// wantNew checks that the files with the given keys take new numbers from
// the counter, which they keep.
func wantNew(t *testing.T, fs *filesystem, keys ...inoKey) {
	t.Helper()
	last := directInoLimit + fs.lastIno.Load()
	for _, key := range keys {
		ino := fs.inoFromKey(key)
		if ino <= last {
			t.Errorf("inoFromKey(%+v) = %d, want a new number above %d", key, ino, last)
		}
		wantIno(t, fs, key, ino)
	}
}

// Files on the root's host device report their host inode numbers, without
// entries in inoByKey. Other files are numbered from a counter, above every
// host inode number that files report.
func TestFilesReportHostInodeNumbers(t *testing.T) {
	tree := newInoTree(t)
	fs := tree.fs
	for _, c := range []struct {
		d    *dentry
		want uint64
	}{{fs.root, 2}, {tree.dir, 10}, {tree.file, 100}} {
		if c.d.inode.ino != c.want {
			t.Errorf("%q has inode number %d, want its host inode number %d", c.d.name, c.d.inode.ino, c.want)
		}
	}
	wantIno(t, fs, hostKey(5000), 5000)
	numbered := []uint64{tree.off.inode.ino, tree.syn.inode.ino, fs.inoFromKey(hostKey(directInoLimit)), fs.inoFromKey(hostKey(0))}
	seen := make(map[uint64]bool)
	for _, ino := range numbered {
		if ino <= directInoLimit || seen[ino] {
			t.Errorf("counter numbers %v are not distinct numbers above %d", numbered, uint64(directInoLimit))
			break
		}
		seen[ino] = true
	}
	wantIno(t, fs, otherKey(7), tree.off.inode.ino)
	if len(fs.inoByKey) != 3 {
		t.Errorf("inoByKey = %v, want only the 3 files numbered from the counter", fs.inoByKey)
	}
}

// Restored files keep their numbers. Other files keep reporting their host
// inode numbers unless restored files hold them.
func TestRestoredFilesKeepInodeNumbers(t *testing.T) {
	t.Run("same host", func(t *testing.T) {
		tree := newInoTree(t)
		fs := tree.fs
		off := tree.off.inode.ino
		fs.finishRestoringInos()
		if fs.inoSlow.Load() {
			t.Errorf("restoring on the same host left inoByKey %v and reserved numbers %v in the way", fs.inoByKey, fs.inoReserved)
		}
		wantIno(t, fs, hostKey(100), 100)
		wantIno(t, fs, hostKey(300), 300)
		wantIno(t, fs, otherKey(7), off)
	})
	t.Run("other host", func(t *testing.T) {
		tree := newInoTree(t)
		fs := tree.fs
		off := tree.off.inode.ino
		moved := func(ino uint64) inoKey { return inoKey{ino: ino, devMajor: 9, devMinor: 1} }
		movedOff := inoKey{ino: 7, devMajor: 9, devMinor: 2}
		fs.root.inode.inoKey = moved(2)
		tree.dir.inode.inoKey = moved(11)
		tree.file.inode.inoKey = moved(12)
		tree.off.inode.inoKey = movedOff
		fs.finishRestoringInos()
		wantIno(t, fs, moved(2), 2)
		wantIno(t, fs, moved(11), 10)
		wantIno(t, fs, moved(12), 100)
		wantIno(t, fs, movedOff, off)
		wantIno(t, fs, moved(300), 300)
		// Files whose host inode numbers restored files hold, and the key that
		// "off" had, take new numbers.
		wantNew(t, fs, moved(10), moved(100), otherKey(7))
	})
	t.Run("image of an older build", func(t *testing.T) {
		tree := newInoTree(t)
		fs := tree.fs
		// Older builds numbered every file from 1 and did not save inoByKey.
		for i, d := range []*dentry{fs.root, tree.dir, tree.file, tree.off, tree.syn} {
			d.inode.ino = uint64(i + 1)
		}
		fs.lastIno.Store(5)
		fs.inoByKey = make(map[inoKey]uint64)
		fs.finishRestoringInos()
		wantIno(t, fs, hostKey(2), 1)
		wantIno(t, fs, hostKey(10), 2)
		wantIno(t, fs, hostKey(100), 3)
		wantIno(t, fs, otherKey(7), 4)
		wantIno(t, fs, hostKey(300), 300)
		wantNew(t, fs, hostKey(1), hostKey(3), hostKey(4), hostKey(5))
	})
	t.Run("deleted file", func(t *testing.T) {
		tree := newInoTree(t)
		fs := tree.fs
		tree.file.setDeleted()
		fs.finishRestoringInos()
		// The host can give the deleted file's number to a new file.
		wantNew(t, fs, hostKey(100))
	})
}
