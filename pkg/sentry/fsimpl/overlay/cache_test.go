// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package overlay

import (
	"fmt"
	"testing"

	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/fspath"
	"gvisor.dev/gvisor/pkg/refs"
	"gvisor.dev/gvisor/pkg/sentry/contexttest"
	"gvisor.dev/gvisor/pkg/sentry/fsimpl/tmpfs"
	"gvisor.dev/gvisor/pkg/sentry/kernel/auth"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
)

// testOverlay is an overlay of two tmpfs layers.
type testOverlay struct {
	t      *testing.T
	ctx    context.Context
	creds  *auth.Credentials
	vfsObj *vfs.VirtualFilesystem
	mntns  *vfs.MountNamespace
	root   vfs.VirtualDentry
	lower  vfs.VirtualDentry
	fs     *filesystem
}

func newTestOverlay(t *testing.T) *testOverlay {
	t.Helper()
	ctx := contexttest.RootContext(t)
	creds := auth.CredentialsFromContext(ctx)
	vfsObj := &vfs.VirtualFilesystem{}
	if err := vfsObj.Init(ctx); err != nil {
		t.Fatalf("VFS init: %v", err)
	}
	vfsObj.MustRegisterFilesystemType(tmpfs.Name, &tmpfs.FilesystemType{}, &vfs.RegisterFilesystemTypeOptions{AllowUserMount: true})
	vfsObj.MustRegisterFilesystemType(Name, &FilesystemType{}, &vfs.RegisterFilesystemTypeOptions{AllowUserMount: true})
	layer := func() vfs.VirtualDentry {
		mnt, err := vfsObj.MountDisconnected(ctx, creds, "", tmpfs.Name, &vfs.MountOptions{})
		if err != nil {
			t.Fatalf("mounting a layer: %v", err)
		}
		vd := vfs.MakeVirtualDentry(mnt, mnt.Root())
		vd.IncRef()
		mnt.DecRef(ctx)
		return vd
	}
	lower, upper := layer(), layer()
	mntns, err := vfsObj.NewMountNamespace(ctx, creds, "", Name, &vfs.MountOptions{GetFilesystemOptions: vfs.GetFilesystemOptions{
		InternalData: FilesystemOptions{UpperRoot: upper, LowerRoots: []vfs.VirtualDentry{lower}},
	}}, nil)
	if err != nil {
		t.Fatalf("mounting the overlay: %v", err)
	}
	ctx = vfs.WithMountNamespace(ctx, mntns)
	root := mntns.Root(ctx)
	o := &testOverlay{t: t, ctx: ctx, creds: creds, vfsObj: vfsObj, mntns: mntns, root: root, lower: lower, fs: root.Dentry().Impl().(*dentry).fs}
	t.Cleanup(func() {
		if o.mntns != nil {
			o.release()
		}
		lower.DecRef(ctx)
		upper.DecRef(ctx)
	})
	return o
}

// release unmounts the overlay, releasing its filesystem.
func (o *testOverlay) release() {
	o.root.DecRef(o.ctx)
	o.mntns.DecRef(o.ctx)
	o.mntns = nil
}

func (o *testOverlay) pop(start vfs.VirtualDentry, path string) *vfs.PathOperation {
	return &vfs.PathOperation{Root: start, Start: start, Path: fspath.Parse(path)}
}

// mkdir and create make path in the lower layer, or the overlay if over.
func (o *testOverlay) mkdir(over bool, path string) {
	o.t.Helper()
	start := o.lower
	if over {
		start = o.root
	}
	if err := o.vfsObj.MkdirAt(o.ctx, o.creds, o.pop(start, path), &vfs.MkdirOptions{Mode: 0755}); err != nil {
		o.t.Fatalf("mkdir %s: %v", path, err)
	}
}

func (o *testOverlay) create(over bool, path string) {
	o.t.Helper()
	start := o.lower
	if over {
		start = o.root
	}
	fd, err := o.vfsObj.OpenAt(o.ctx, o.creds, o.pop(start, path), &vfs.OpenOptions{Flags: linux.O_CREAT | linux.O_WRONLY, Mode: 0644})
	if err != nil {
		o.t.Fatalf("create %s: %v", path, err)
	}
	fd.DecRef(o.ctx)
}

func (o *testOverlay) stat(path string) error {
	_, err := o.vfsObj.StatAt(o.ctx, o.creds, o.pop(o.root, path), &vfs.StatOptions{Mask: linux.STATX_BASIC_STATS})
	return err
}

// child returns the overlay's dentry of path, which must exist.
func (o *testOverlay) child(path ...string) *dentry {
	o.t.Helper()
	d := o.root.Dentry().Impl().(*dentry)
	for _, name := range path {
		next, ok := d.children[name]
		if !ok {
			o.t.Fatalf("no dentry for %q in %v", name, path)
		}
		d = next
	}
	return d
}

// cachedOf returns how many of fs's dentries the shared cache lists.
func cachedOf(fs *filesystem) int {
	c := &sharedDentryCache
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for e := c.dentries.Front(); e != nil; e = e.Next() {
		if e.d.fs == fs {
			n++
		}
	}
	return n
}

// cachedLen returns how many dentries the shared cache counts, and how many
// it lists.
func cachedLen() (uint64, int) {
	c := &sharedDentryCache
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.len, c.dentries.Len()
}

// checkCacheEmpty fails t if the shared cache lists dentries, which another
// test's overlays left.
func checkCacheEmpty(t *testing.T) {
	t.Helper()
	if n, listed := cachedLen(); n != 0 || listed != 0 {
		t.Fatalf("the shared cache counts %d dentries and lists %d at the start", n, listed)
	}
}

// setCacheMax has the shared cache keep at most max dentries until t ends.
func setCacheMax(t *testing.T, max uint64) {
	c := &sharedDentryCache
	c.mu.Lock()
	old := c.max
	c.max = max
	c.mu.Unlock()
	t.Cleanup(func() {
		c.mu.Lock()
		c.max = old
		c.mu.Unlock()
	})
}

// walkFiles makes n files in dir in the lower layer, walks each in the
// overlay, and returns their dentries.
func (o *testOverlay) walkFiles(dir string, n int) []*dentry {
	o.t.Helper()
	ds := make([]*dentry, 0, n)
	for i := 0; i < n; i++ {
		o.create(false, fmt.Sprintf("%s/f%d", dir, i))
		if err := o.stat(fmt.Sprintf("%s/f%d", dir, i)); err != nil {
			o.t.Fatalf("stat %s/f%d: %v", dir, i, err)
		}
		ds = append(ds, o.child(dir, fmt.Sprintf("f%d", i)))
	}
	return ds
}

// A walk keeps the dentries that it made, for the next to find; unlinking or
// renaming a kept dentry, and releasing the filesystem, do to it what they
// did before; and the filesystem keeps no more than maxCachedDentries.
func TestOverlayCachesDentries(t *testing.T) {
	checkCacheEmpty(t)
	o := newTestOverlay(t)
	o.mkdir(false, "a")
	o.mkdir(false, "a/b")
	o.create(false, "a/b/c")

	if err := o.stat("a/b/c"); err != nil {
		t.Fatalf("stat a/b/c: %v", err)
	}
	c := o.child("a", "b", "c")
	if c.refs.Load() != 0 || !c.cached {
		t.Fatalf("after a walk, a/b/c has %d references, cached %t; want 0, cached", c.refs.Load(), c.cached)
	}
	if err := o.stat("a/b/c"); err != nil {
		t.Fatalf("stat a/b/c again: %v", err)
	}
	if again := o.child("a", "b", "c"); again != c {
		t.Errorf("a second walk made a/b/c's dentry again")
	}

	// Unlinking a kept dentry destroys it, and its parent, which it alone
	// held, is kept in its stead.
	if err := o.vfsObj.UnlinkAt(o.ctx, o.creds, o.pop(o.root, "a/b/c")); err != nil {
		t.Fatalf("unlink a/b/c: %v", err)
	}
	if c.refs.Load() != -1 || c.cached {
		t.Errorf("after unlinking a/b/c, its dentry has %d references, cached %t; want destroyed", c.refs.Load(), c.cached)
	}
	if b := o.child("a", "b"); b.refs.Load() != 0 || !b.cached || cachedOf(o.fs) != 1 {
		t.Errorf("after unlinking a/b/c, a/b has %d references, cached %t, and %d are cached; want it alone cached", b.refs.Load(), b.cached, cachedOf(o.fs))
	}
	if err := o.stat("a/b/c"); !linuxerr.Equals(linuxerr.ENOENT, err) {
		t.Errorf("stat a/b/c after its unlink: %v, want ENOENT", err)
	}

	// Renaming a kept dentry moves it.
	o.create(true, "a/x")
	if err := o.stat("a/x"); err != nil {
		t.Fatalf("stat a/x: %v", err)
	}
	x := o.child("a", "x")
	if err := o.vfsObj.RenameAt(o.ctx, o.creds, o.pop(o.root, "a/x"), o.pop(o.root, "a/b/y"), &vfs.RenameOptions{}); err != nil {
		t.Fatalf("rename a/x a/b/y: %v", err)
	}
	if err := o.stat("a/b/y"); err != nil {
		t.Errorf("stat a/b/y: %v", err)
	}
	if err := o.stat("a/x"); !linuxerr.Equals(linuxerr.ENOENT, err) {
		t.Errorf("stat a/x after its rename: %v, want ENOENT", err)
	}
	if y := o.child("a", "b", "y"); y != x || x.refs.Load() != 0 || !x.cached {
		t.Errorf("a/b/y's dentry is not a/x's, kept (refs %d, cached %t)", x.refs.Load(), x.cached)
	}

	// The cache keeps no more than maxCachedDentries.
	o.mkdir(false, "m")
	const n = maxCachedDentries + 100
	for i := 0; i < n; i++ {
		o.create(false, fmt.Sprintf("m/f%d", i))
	}
	first := (*dentry)(nil)
	for i := 0; i < n; i++ {
		if err := o.stat(fmt.Sprintf("m/f%d", i)); err != nil {
			t.Fatalf("stat m/f%d: %v", i, err)
		}
		if i == 0 {
			first = o.child("m", "f0")
		}
	}
	if got, listed := cachedLen(); got > maxCachedDentries || got != uint64(listed) {
		t.Errorf("%d dentries cached (%d listed), want at most %d", got, listed, maxCachedDentries)
	}
	if first.refs.Load() != -1 {
		t.Errorf("the first of %d files walked has %d references, want evicted", n, first.refs.Load())
	}

	// Preparing a save destroys the dentries that the cache kept, which the
	// save would carry, before tmpfs prepares.
	if err := o.stat("m/f1050"); err != nil {
		t.Fatalf("stat m/f1050: %v", err)
	}
	kept := o.child("m", "f1050")
	if err := o.vfsObj.PrepareSave(o.ctx, vfs.PrepareSaveOptions{}); err != nil {
		t.Fatalf("PrepareSave: %v", err)
	}
	if kept.refs.Load() != -1 || cachedOf(o.fs) != 0 {
		t.Errorf("after PrepareSave, a kept dentry has %d references and %d are cached; want none", kept.refs.Load(), cachedOf(o.fs))
	}
	o.vfsObj.BeforeResume(o.ctx)
	if err := o.stat("a/b/y"); err != nil {
		t.Fatalf("stat a/b/y after PrepareSave: %v", err)
	}
	x = o.child("a", "b", "y")

	// Releasing the filesystem destroys the dentries that it kept.
	b := o.child("a", "b")
	fs := o.fs
	o.release()
	for _, d := range []*dentry{x, b} {
		if d.refs.Load() != -1 {
			t.Errorf("after release, a kept dentry has %d references, want destroyed", d.refs.Load())
		}
	}
	if n := cachedOf(fs); n != 0 {
		t.Errorf("after release, %d dentries are cached", n)
	}
}

// Each subdirectory's dirent carries the inode number that stat returns for
// it, whether it is in the lower layer, the upper or both, and whether or not
// it was looked up before its parent was read; files' always did.
func TestOverlayDirentInodesMatchStat(t *testing.T) {
	o := newTestOverlay(t)
	o.mkdir(false, "lowerdir")
	o.mkdir(false, "merged")
	o.create(false, "lowerfile")
	o.mkdir(true, "merged/sub")
	o.mkdir(true, "upperdir")
	o.create(true, "upperfile")
	if err := o.stat("lowerdir"); err != nil {
		t.Fatalf("stat lowerdir: %v", err)
	}
	for _, dir := range []string{".", "merged"} {
		fd, err := o.vfsObj.OpenAt(o.ctx, o.creds, o.pop(o.root, dir), &vfs.OpenOptions{Flags: linux.O_RDONLY | linux.O_DIRECTORY})
		if err != nil {
			t.Fatalf("open %s: %v", dir, err)
		}
		var dirents []vfs.Dirent
		err = fd.IterDirents(o.ctx, vfs.IterDirentsCallbackFunc(func(d vfs.Dirent) error {
			dirents = append(dirents, d)
			return nil
		}))
		fd.DecRef(o.ctx)
		if err != nil {
			t.Fatalf("IterDirents %s: %v", dir, err)
		}
		checked := 0
		for _, d := range dirents {
			if d.Name == ".." {
				continue
			}
			st, err := o.vfsObj.StatAt(o.ctx, o.creds, o.pop(o.root, dir+"/"+d.Name), &vfs.StatOptions{Mask: linux.STATX_INO})
			if err != nil {
				t.Fatalf("stat %s/%s: %v", dir, d.Name, err)
			}
			if d.Ino != st.Ino {
				t.Errorf("%s/%s: dirent inode %d, stat inode %d", dir, d.Name, d.Ino, st.Ino)
			}
			checked++
		}
		if want := map[string]int{".": 6, "merged": 2}[dir]; checked != want {
			t.Errorf("%s: checked %d entries, want %d", dir, checked, want)
		}
	}
}

// Overlays share one cache: one that walks evicts the dentries that another
// kept longest ago, which no longer hold their layers' dentries, but passes
// over those of an overlay whose renameMu is held. Preparing a save, or a
// release, destroys only the overlay's own.
func TestOverlaysShareDentryCache(t *testing.T) {
	checkCacheEmpty(t)
	a, b := newTestOverlay(t), newTestOverlay(t)
	setCacheMax(t, 16)
	a.mkdir(false, "d")
	b.mkdir(false, "d")

	aFiles := a.walkFiles("d", 10)
	if n := cachedOf(a.fs); n != 10 {
		t.Fatalf("a keeps %d dentries, want 10", n)
	}
	b.walkFiles("d", 10)
	if na, nb := cachedOf(a.fs), cachedOf(b.fs); na != 6 || nb != 10 {
		t.Errorf("after b walked 10 files, a keeps %d dentries and b %d; want 6 and 10", na, nb)
	}
	for i, d := range aFiles {
		if destroyed := d.refs.Load() == -1; destroyed != (i < 4) {
			t.Errorf("a's d/f%d has %d references, cached %t; want the first 4 evicted, the rest kept", i, d.refs.Load(), d.cached)
		}
	}

	// b evicts its own while a's renameMu is held.
	a.fs.renameMu.Lock()
	b.mkdir(false, "e")
	b.walkFiles("e", 4)
	a.fs.renameMu.Unlock()
	if na, nb := cachedOf(a.fs), cachedOf(b.fs); na != 6 || nb != 10 {
		t.Errorf("after b walked 4 files with a's renameMu held, a keeps %d dentries and b %d; want 6 and 10", na, nb)
	}
	if n, listed := cachedLen(); n != 16 || listed != 16 {
		t.Errorf("the cache counts %d dentries and lists %d, want 16", n, listed)
	}

	// Preparing b's save destroys b's and leaves a's.
	if err := b.vfsObj.PrepareSave(b.ctx, vfs.PrepareSaveOptions{}); err != nil {
		t.Fatalf("PrepareSave: %v", err)
	}
	b.vfsObj.BeforeResume(b.ctx)
	if na, nb := cachedOf(a.fs), cachedOf(b.fs); na != 6 || nb != 0 {
		t.Errorf("after b prepared a save, a keeps %d dentries and b %d; want 6 and 0", na, nb)
	}

	// Releasing a destroys a's and leaves b's.
	b.walkFiles("d", 3)
	aFS := a.fs
	a.release()
	if na, nb := cachedOf(aFS), cachedOf(b.fs); na != 0 || nb != 3 {
		t.Errorf("after a was released, a keeps %d dentries and b %d; want 0 and 3", na, nb)
	}
	for i, d := range aFiles {
		if d.refs.Load() != -1 {
			t.Errorf("after a was released, its d/f%d has %d references, want destroyed", i, d.refs.Load())
		}
	}
}

// A restored overlay keeps the dentries that it was saved with apart from the
// shared cache, where another overlay could evict one that is still being
// restored, until it next releases a dentry.
func TestRestoredDentriesWaitApart(t *testing.T) {
	checkCacheEmpty(t)
	a, b := newTestOverlay(t), newTestOverlay(t)
	setCacheMax(t, 4)
	a.create(false, "kept")
	if err := a.stat("kept"); err != nil {
		t.Fatalf("stat kept: %v", err)
	}
	kept := a.child("kept")

	// Load it again, as a restore would: the cache's list is not saved.
	a.fs.renameMu.Lock()
	kept.removeFromCacheLocked()
	a.fs.renameMu.Unlock()
	refs.Unregister(kept)
	kept.afterLoad(a.ctx)
	if !kept.restored || kept.cached || cachedOf(a.fs) != 0 {
		t.Fatalf("after load, kept is restored %t, cached %t, and a has %d dentries in the cache; want restored, apart", kept.restored, kept.cached, cachedOf(a.fs))
	}

	b.mkdir(false, "d")
	b.walkFiles("d", 8)
	if kept.refs.Load() != 0 || !kept.restored {
		t.Errorf("after b walked 8 files, kept has %d references, restored %t; want it untouched", kept.refs.Load(), kept.restored)
	}

	a.create(false, "next")
	if err := a.stat("next"); err != nil {
		t.Fatalf("stat next: %v", err)
	}
	if kept.refs.Load() != 0 || kept.restored || !kept.cached {
		t.Errorf("after a released a dentry, kept has %d references, restored %t, cached %t; want it cached", kept.refs.Load(), kept.restored, kept.cached)
	}
	if n, listed := cachedLen(); n != 4 || listed != 4 {
		t.Errorf("the cache counts %d dentries and lists %d, want 4", n, listed)
	}
}

// An overlay over another keeps no dentries; the one under it keeps those of
// its own that the upper one releases.
func TestNestedOverlayKeepsNoDentries(t *testing.T) {
	checkCacheEmpty(t)
	o := newTestOverlay(t)
	o.mkdir(true, "d")
	o.create(true, "d/f")

	upperMnt, err := o.vfsObj.MountDisconnected(o.ctx, o.creds, "", tmpfs.Name, &vfs.MountOptions{})
	if err != nil {
		t.Fatalf("mounting the nested overlay's upper layer: %v", err)
	}
	upper := vfs.MakeVirtualDentry(upperMnt, upperMnt.Root())
	upper.IncRef()
	upperMnt.DecRef(o.ctx)
	defer upper.DecRef(o.ctx)
	mnt, err := o.vfsObj.MountDisconnected(o.ctx, o.creds, "", Name, &vfs.MountOptions{GetFilesystemOptions: vfs.GetFilesystemOptions{
		InternalData: FilesystemOptions{UpperRoot: upper, LowerRoots: []vfs.VirtualDentry{o.root}},
	}})
	if err != nil {
		t.Fatalf("mounting the nested overlay: %v", err)
	}
	defer mnt.DecRef(o.ctx)
	nested := mnt.Root().Impl().(*dentry).fs

	root := vfs.MakeVirtualDentry(mnt, mnt.Root())
	if _, err := o.vfsObj.StatAt(o.ctx, o.creds, o.pop(root, "d/f"), &vfs.StatOptions{Mask: linux.STATX_BASIC_STATS}); err != nil {
		t.Fatalf("stat d/f in the nested overlay: %v", err)
	}
	if n := cachedOf(nested); n != 0 {
		t.Errorf("the nested overlay keeps %d dentries, want none", n)
	}
	if n := cachedOf(o.fs); n != 1 {
		t.Errorf("the overlay under it keeps %d dentries, want d/f", n)
	}
}

// The overlays keep half as many dentries as the gofers' cache, and no more
// than maxCachedDentries.
func TestSetDentryCacheSize(t *testing.T) {
	setCacheMax(t, maxCachedDentries)
	for _, tc := range []struct {
		size int
		want uint64
	}{
		{size: -1, want: maxCachedDentries},
		{size: 256, want: 128},
		{size: 8000, want: maxCachedDentries},
		{size: 0, want: 0},
		{size: -1, want: 0},
	} {
		SetDentryCacheSize(tc.size)
		if got := sharedDentryCache.max; got != tc.want {
			t.Errorf("after SetDentryCacheSize(%d), the cache keeps %d, want %d", tc.size, got, tc.want)
		}
	}
}
