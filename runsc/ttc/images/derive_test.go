// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package images

import (
	"archive/tar"
	"bytes"
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/runsc/ttc/ownership"
)

// derivedEntry is a member of a layer of derivationLayers.
type derivedEntry struct {
	name     string
	typeflag byte
	mode     int64
	uid      int
	body     string
	linkname string
	xattrs   map[string]string
}

// derivationLayers returns the layers of an image whose root
// TestDeriveRootFSMatchesExtraction makes from the root of an image of its
// first two: what the third does to the files of the first two covers what a
// layer can do to the files that a root made from a base links.
func derivationLayers(t *testing.T) [][]byte {
	dir := func(name string, mode int64) derivedEntry {
		return derivedEntry{name: name, typeflag: tar.TypeDir, mode: mode}
	}
	file := func(name string, mode int64, body string) derivedEntry {
		return derivedEntry{name: name, typeflag: tar.TypeReg, mode: mode, body: body}
	}
	link := func(name, target string, mode int64) derivedEntry {
		return derivedEntry{name: name, typeflag: tar.TypeLink, mode: mode, linkname: target}
	}
	layers := [][]derivedEntry{{
		dir("etc/", 0755),
		file("etc/passwd", 0644, "root:x:0:0"),
		file("etc/write-only", 0200, "w"),
		file("etc/shadow", 0000, "kept unreadable"),
		file("etc/write-only-kept", 0200, "kept write-only"),
		{name: "etc/attributed", typeflag: tar.TypeReg, mode: 0640, uid: 1000, body: "x", xattrs: map[string]string{"user.a": "1"}},
		dir("bin/", 0755),
		{name: "bin/tool", typeflag: tar.TypeReg, mode: 04755, uid: 0, body: "ELF"},
		link("bin/alias", "bin/tool", 04755),
		{name: "bin/sh", typeflag: tar.TypeSymlink, mode: 0777, linkname: "tool"},
		dir("ro/", 0555),
		file("ro/file", 0644, "in ro"),
		dir("ro/sub/", 0500),
		file("ro/sub/deep", 0600, "deep"),
		dir("locked/", 0000),
		file("locked/x", 0644, "x"),
		{name: "fifo", typeflag: tar.TypeFifo, mode: 0640},
		file("secret", 0000, "secret"),
		file("single", 0644, "single"),
		dir("keep/", 0755),
		file("keep/target", 0644, "kept"),
		dir("grp/", 0755),
		file("grp/a", 0644, "group"),
		link("grp/b", "grp/a", 0644),
		dir("g1/", 0755),
		file("g1/x", 0644, "spread"),
		dir("g2/", 0755),
		link("g2/y", "g1/x", 0644),
		dir("sticky/", 01777),
		dir("sgid/", 02755),
		file("sgid/f", 0644, "f"),
		dir("opq/", 0755),
		file("opq/old", 0644, "old"),
	}, {
		dir("etc/", 0755),
		{name: "etc/.wh.write-only", typeflag: tar.TypeReg},
		file("etc/passwd", 0644, "root:x:0:0\nuser:x:1000:1000"),
		dir("bin/", 0755),
		link("bin/alias2", "bin/tool", 04755),
		dir("grp/", 0755),
		link("grp/c", "grp/a", 0644),
		dir("opq/", 0755),
		{name: "opq/.wh..wh..opq", typeflag: tar.TypeReg},
		file("opq/new", 0644, "new"),
	}, {
		link("hl-single", "single", 0600),
		dir("grp/", 0755),
		link("grp/d", "grp/b", 0640),
		dir("bin/", 0755),
		{name: "bin/.wh.alias", typeflag: tar.TypeReg},
		link("hl-sh", "bin/sh", 0777),
		link("hl-fifo", "fifo", 0600),
		link("hl-keep", "keep/target", 0644),
		link("hl-g", "g1/x", 0444),
		link("hl-secret", "secret", 0000),
		link("hl-ro", "ro/file", 0644),
		file("ro/new", 0644, "new in ro"),
		dir("ro/", 0555),
		dir("ro/sub/", 0700),
		file("ro/sub/added", 0644, "added"),
		file("locked/y", 0644, "y"),
		dir("locked/", 0000),
		dir("etc/", 0755),
		{name: "etc/attributed", typeflag: tar.TypeReg, mode: 0600, uid: 1001, body: "replaced"},
		{name: "etc/", typeflag: tar.TypeDir, mode: 0750, xattrs: map[string]string{"user.dir": "2"}},
	}}
	var encoded [][]byte
	for number, entries := range layers {
		var output bytes.Buffer
		writer := tar.NewWriter(&output)
		for index, entry := range entries {
			mtime := time.Date(2020, 1, 2, 3, 4, 5, 0, time.UTC).
				Add(time.Duration(number*1000+index) * time.Second).
				Add(time.Duration(index*1000 + 7))
			header := &tar.Header{
				Name:     entry.name,
				Typeflag: entry.typeflag,
				Mode:     entry.mode,
				Uid:      entry.uid,
				Gid:      entry.uid,
				Linkname: entry.linkname,
				ModTime:  mtime,
				Format:   tar.FormatPAX,
			}
			if entry.typeflag == tar.TypeReg {
				header.Size = int64(len(entry.body))
			}
			for name, value := range entry.xattrs {
				if header.PAXRecords == nil {
					header.PAXRecords = make(map[string]string)
				}
				header.PAXRecords["SCHILY.xattr."+name] = value
			}
			if err := writer.WriteHeader(header); err != nil {
				t.Fatal(err)
			}
			if _, err := writer.Write([]byte(entry.body)); err != nil {
				t.Fatal(err)
			}
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		encoded = append(encoded, output.Bytes())
	}
	return encoded
}

// layersOf returns a layerFunc of layers, to root.
func layersOf(root string, layers [][]byte) layerFunc {
	return func(index int, owners *ownershipState, restrictive layerDirectoryModes) error {
		return applyLayerWithOwnership(context.Background(), root, bytes.NewReader(layers[index]), false, owners, restrictive)
	}
}

// makeRoot makes the root at a new directory of dir named name, of count
// layers of layers, from base unless it is nil, and returns it and its
// ownership manifest.
func makeRoot(t *testing.T, dir, name string, layers [][]byte, count int, base *baseRoot) (string, *ownership.Manifest) {
	t.Helper()
	root := filepath.Join(dir, name, "rootfs")
	if err := prepareEmptyRoot(root); err != nil {
		t.Fatal(err)
	}
	// Before TempDir's cleanup, which cannot remove what directories of
	// modes such as 0500 hold.
	t.Cleanup(func() {
		filepath.WalkDir(root, func(name string, entry fs.DirEntry, err error) error {
			if err == nil && entry.IsDir() {
				os.Chmod(name, 0700)
			}
			return nil
		})
	})
	manifest, err := buildRootFS(context.Background(), root, count, base, layersOf(root, layers))
	if err != nil {
		t.Fatalf("making %s: %v", name, err)
	}
	if err := ownership.Write(ownership.ManifestPath(root), manifest); err != nil {
		t.Fatal(err)
	}
	return root, manifest
}

// rootFile is what snapshotRoot holds of a file of a root.
type rootFile struct {
	kind, mode uint32
	mtime      unix.Timespec
	content    string
	key        inodeKey
}

// snapshotRoot returns the files of root.
func snapshotRoot(t *testing.T, root string) map[string]rootFile {
	t.Helper()
	files := make(map[string]rootFile)
	err := filepath.WalkDir(root, func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(root, name)
		if err != nil {
			return err
		}
		var stat unix.Stat_t
		if err := unix.Lstat(name, &stat); err != nil {
			return err
		}
		file := rootFile{
			kind:  uint32(stat.Mode) & unix.S_IFMT,
			mode:  uint32(stat.Mode) & 07777,
			mtime: stat.Mtim,
			key:   inodeKey{dev: uint64(stat.Dev), ino: stat.Ino},
		}
		switch file.kind {
		case unix.S_IFREG:
			content, err := os.ReadFile(name)
			if err != nil {
				return err
			}
			file.content = string(content)
		case unix.S_IFLNK:
			if file.content, err = os.Readlink(name); err != nil {
				return err
			}
		}
		files[filepath.ToSlash(rel)] = file
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// hardlinks returns the paths of each inode of files that more than one
// links, sorted.
func hardlinks(files map[string]rootFile) [][]string {
	byInode := make(map[inodeKey][]string)
	for name, file := range files {
		if file.kind != unix.S_IFDIR {
			byInode[file.key] = append(byInode[file.key], name)
		}
	}
	var groups [][]string
	for _, paths := range byInode {
		if len(paths) > 1 {
			sort.Strings(paths)
			groups = append(groups, paths)
		}
	}
	sort.Slice(groups, func(i, j int) bool { return groups[i][0] < groups[j][0] })
	return groups
}

// compareRoots reports how the files of the root got differ from those of
// want, but in the times that their extraction set, which are after start.
func compareRoots(t *testing.T, got, want map[string]rootFile, start time.Time) {
	t.Helper()
	for name := range want {
		if _, ok := got[name]; !ok {
			t.Errorf("%q is missing", name)
		}
	}
	extracted := func(ts unix.Timespec) bool { return !time.Unix(ts.Unix()).Before(start) }
	for name, file := range got {
		expected, ok := want[name]
		if !ok {
			t.Errorf("%q is extra", name)
			continue
		}
		if file.kind != expected.kind || file.mode != expected.mode || file.content != expected.content {
			t.Errorf("%q is kind %#o mode %#o content %q, want %#o %#o %q", name, file.kind, file.mode, file.content, expected.kind, expected.mode, expected.content)
		}
		if extracted(expected.mtime) {
			if !extracted(file.mtime) {
				t.Errorf("%q has mtime %v, want one of extraction", name, time.Unix(file.mtime.Unix()))
			}
		} else if file.mtime != expected.mtime {
			t.Errorf("%q has mtime %v, want %v", name, time.Unix(file.mtime.Unix()), time.Unix(expected.mtime.Unix()))
		}
	}
	if got, want := hardlinks(got), hardlinks(want); !reflect.DeepEqual(got, want) {
		t.Errorf("hard links %v, want %v", got, want)
	}
}

// compareManifests reports how got differs from want.
func compareManifests(t *testing.T, got, want *ownership.Manifest) {
	t.Helper()
	if !reflect.DeepEqual(got.Entries, want.Entries) {
		t.Errorf("entries %v, want %v", got.Entries, want.Entries)
	}
	if !reflect.DeepEqual(got.Modes, want.Modes) {
		t.Errorf("modes %v, want %v", got.Modes, want.Modes)
	}
	if !reflect.DeepEqual(got.Xattrs, want.Xattrs) {
		t.Errorf("xattrs %v, want %v", got.Xattrs, want.Xattrs)
	}
	if got.Inodes == nil || want.Inodes == nil || got.Inodes.Ctime == 0 {
		t.Fatalf("inodes %+v, want %+v", got.Inodes, want.Inodes)
	}
	if !reflect.DeepEqual(got.Inodes.Links, want.Inodes.Links) {
		t.Errorf("links %v, want %v", got.Inodes.Links, want.Inodes.Links)
	}
}

func readManifest(t *testing.T, root string) []byte {
	t.Helper()
	data, err := os.ReadFile(ownership.ManifestPath(root))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestDeriveRootFSMatchesExtraction(t *testing.T) {
	start := time.Now().Add(-time.Second)
	dir := t.TempDir()
	layers := derivationLayers(t)
	baseRootfs, baseManifest := makeRoot(t, dir, "base", layers, 2, nil)
	extracted, extractedManifest := makeRoot(t, dir, "extracted", layers, 3, nil)
	baseBefore := snapshotRoot(t, baseRootfs)
	baseManifestBefore := readManifest(t, baseRootfs)

	derived, derivedManifest := makeRoot(t, dir, "derived", layers, 3, &baseRoot{root: baseRootfs, manifest: baseManifest, layers: 2})

	derivedFiles := snapshotRoot(t, derived)
	compareRoots(t, derivedFiles, snapshotRoot(t, extracted), start)
	compareManifests(t, derivedManifest, extractedManifest)
	wantLinks := map[string]uint32{
		"bin/tool": 2, "bin/alias2": 2,
		"grp/a": 4, "grp/b": 4, "grp/c": 4, "grp/d": 4,
		"g1/x": 3, "g2/y": 3, "hl-g": 3,
		"single": 2, "hl-single": 2,
		"bin/sh": 2, "hl-sh": 2,
		"fifo": 2, "hl-fifo": 2,
		"keep/target": 2, "hl-keep": 2,
		"secret": 2, "hl-secret": 2,
		"ro/file": 2, "hl-ro": 2,
	}
	if !reflect.DeepEqual(derivedManifest.Inodes.Links, wantLinks) {
		t.Errorf("links %v, want %v", derivedManifest.Inodes.Links, wantLinks)
	}
	for name, want := range map[string]uint32{"etc/shadow": 0, "etc/write-only-kept": 0200, "locked": 0} {
		if mode, ok := derivedManifest.Modes[name]; !ok || mode != want {
			t.Errorf("mode of %q is %#o, %t; want %#o", name, mode, ok, want)
		}
	}
	if want := map[string]uint32{"bin/tool": 3, "bin/alias": 3, "bin/alias2": 3, "grp/a": 3, "grp/b": 3, "grp/c": 3, "g1/x": 2, "g2/y": 2}; !reflect.DeepEqual(baseManifest.Inodes.Links, want) {
		t.Errorf("base links %v, want %v", baseManifest.Inodes.Links, want)
	}

	// The base is as it was, but for its files' link counts and change
	// times, which its manifest's Inodes hides from its guests.
	compareRoots(t, snapshotRoot(t, baseRootfs), baseBefore, time.Now().Add(time.Hour))
	if !bytes.Equal(readManifest(t, baseRootfs), baseManifestBefore) {
		t.Errorf("the base's manifest changed")
	}
	// What the third layer left alone is the base's; what it linked again
	// is a copy.
	baseFiles := snapshotRoot(t, baseRootfs)
	for _, name := range []string{"etc/passwd", "etc/shadow", "etc/write-only-kept", "bin/tool", "bin/alias2", "ro/sub/deep", "locked/x", "sgid/f", "opq/new"} {
		if derivedFiles[name].key != baseFiles[name].key {
			t.Errorf("%q is not the base's file", name)
		}
	}
	for _, name := range []string{"single", "grp/a", "grp/b", "grp/c", "bin/sh", "fifo", "keep/target", "g1/x", "g2/y", "secret", "ro/file"} {
		if derivedFiles[name].key == baseFiles[name].key {
			t.Errorf("%q, which the third layer linked again, is the base's file", name)
		}
	}
}

func TestBuildRootFSFallsBackToExtraction(t *testing.T) {
	start := time.Now().Add(-time.Second)
	dir := t.TempDir()
	layers := derivationLayers(t)
	baseRootfs, baseManifest := makeRoot(t, dir, "base", layers, 2, nil)
	extracted, extractedManifest := makeRoot(t, dir, "extracted", layers, 3, nil)
	links := 0
	linkFile = func(oldname, newname string) error {
		if links++; links == 5 {
			return &os.LinkError{Op: "link", Old: oldname, New: newname, Err: unix.EMLINK}
		}
		return linkNoFollow(oldname, newname)
	}
	defer func() { linkFile = linkNoFollow }()

	derived, derivedManifest := makeRoot(t, dir, "derived", layers, 3, &baseRoot{root: baseRootfs, manifest: baseManifest, layers: 2})

	if links != 5 {
		t.Fatalf("linked %d files, want 5", links)
	}
	derivedFiles := snapshotRoot(t, derived)
	compareRoots(t, derivedFiles, snapshotRoot(t, extracted), start)
	compareManifests(t, derivedManifest, extractedManifest)
	baseFiles := snapshotRoot(t, baseRootfs)
	for name, file := range derivedFiles {
		if base, ok := baseFiles[name]; ok && file.kind != unix.S_IFDIR && file.key == base.key {
			t.Errorf("%q is the base's file", name)
		}
	}
}

func TestSelectBase(t *testing.T) {
	dir := t.TempDir()
	layers := []string{"sha256:a", "sha256:b", "sha256:c", "sha256:d"}
	base := func(name, platform string, count int, inodes bool) RootFSBase {
		root := filepath.Join(dir, name, "rootfs")
		if err := os.MkdirAll(root, 0755); err != nil {
			t.Fatal(err)
		}
		manifest := ownership.NewManifest()
		manifest.Entries["."] = ownership.Owner{}
		if inodes {
			manifest.Inodes = &ownership.Inodes{Ctime: 1}
		}
		if err := ownership.Write(ownership.ManifestPath(root), manifest); err != nil {
			t.Fatal(err)
		}
		return RootFSBase{Root: root, Info: RootFSInfo{Platform: platform, LayerCount: count, Layers: slices.Clone(layers[:count])}}
	}
	other := base("other", "linux/amd64", 2, true)
	other.Info.Layers[1] = "sha256:x"
	older := base("older", "linux/amd64", 3, true)
	older.Info.Layers = nil
	bases := []RootFSBase{
		base("one", "linux/amd64", 1, true),
		base("two", "linux/amd64", 2, true),
		other,
		older,
		base("three-no-inodes", "linux/amd64", 3, false),
		base("three-arm", "linux/arm64", 3, true),
		base("four", "linux/amd64", 4, true),
	}
	for _, test := range []struct {
		name   string
		bases  []RootFSBase
		layers []string
		want   string
	}{
		{name: "longest with inodes", bases: bases, layers: layers[:3], want: "two"},
		{name: "none", bases: bases[2:6], layers: layers[:3]},
		{name: "same layers", bases: append(slices.Clone(bases), base("three", "linux/amd64", 3, true)), layers: layers[:3], want: "three"},
		{name: "other first layer", bases: bases, layers: []string{"sha256:x", "sha256:b", "sha256:c"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := selectBase(test.bases, "linux/amd64", test.layers)
			if test.want == "" {
				if got != nil {
					t.Fatalf("selected %q, want none", got.root)
				}
				return
			}
			if got == nil || filepath.Base(filepath.Dir(got.root)) != test.want {
				t.Fatalf("selected %+v, want %q", got, test.want)
			}
			if want := len(test.bases[slices.IndexFunc(test.bases, func(base RootFSBase) bool { return base.Root == got.root })].Info.Layers); got.layers != want || got.manifest.Inodes == nil {
				t.Fatalf("selected %d layers, inodes %+v; want %d layers and inodes", got.layers, got.manifest.Inodes, want)
			}
		})
	}
}
