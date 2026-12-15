// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ttcvolume

import (
	"bytes"
	"errors"
	"os"
	"strings"
	"testing"

	"gvisor.dev/gvisor/pkg/ttcsnapshot"
)

// largeFile creates name in branch holding a file just over the size a fork
// may leave to one branch without a copy, and returns its inode and contents.
func largeFile(t *testing.T, repo *Repository, branch, name string) (uint64, []byte) {
	t.Helper()
	ino, err := repo.CreateRegular(branch, RootInode, name, 0644, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	contents := bytes.Repeat([]byte("0123456789abcdef"), (adoptFileMinimumBytes+4096)/16)
	write(t, repo, branch, ino, string(contents), 0)
	return ino, contents
}

func objectOf(t *testing.T, repo *Repository, branch string, ino uint64) string {
	t.Helper()
	inode, err := repo.Inode(branch, ino)
	if err != nil {
		t.Fatal(err)
	}
	return inode.Object
}

// sameHostFile reports whether two objects are names for one host file.
func sameHostFile(t *testing.T, repo *Repository, a, b string) bool {
	t.Helper()
	stat := func(object string) os.FileInfo {
		file, err := repo.openObject(object, os.O_RDONLY)
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		info, err := file.Stat()
		if err != nil {
			t.Fatal(err)
		}
		return info
	}
	return os.SameFile(stat(a), stat(b))
}

func objectExists(t *testing.T, repo *Repository, object string) bool {
	t.Helper()
	id, err := ttcsnapshot.ParseObjectID(object)
	if err != nil {
		t.Fatal(err)
	}
	file, err := repo.data.Open(id, -1)
	if errors.Is(err, os.ErrNotExist) {
		return false
	}
	if err != nil {
		t.Fatal(err)
	}
	file.Close()
	return true
}

// A file that a fork shared, and that the fork's removal left to one branch,
// is taken over by that branch's first write instead of copied: the new
// object is a second name for the same host file, and the sealed name goes
// once the metadata that stopped using it is durable.
func TestAFileLeftToOneBranchIsTakenOverNotCopied(t *testing.T) {
	manager := openTestManager(t)
	repo, err := manager.Create("adopt")
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	ino, contents := largeFile(t, repo, MainBranch, "big")
	if err := repo.Fork(MainBranch, "child"); err != nil {
		t.Fatal(err)
	}
	if err := repo.RemoveBranch("child"); err != nil {
		t.Fatal(err)
	}
	sealed := objectOf(t, repo, MainBranch, ino)
	if cloned := write(t, repo, MainBranch, ino, "X", 0); !cloned {
		t.Fatal("the first write after the fork kept the sealed object")
	}
	taken := objectOf(t, repo, MainBranch, ino)
	if taken == sealed {
		t.Fatal("the branch still writes the sealed object")
	}
	if !sameHostFile(t, repo, sealed, taken) {
		t.Fatal("the file was copied although nothing else could read it")
	}
	want := append([]byte("X"), contents[1:]...)
	if got := readAll(t, repo, MainBranch, ino); got != string(want) {
		t.Fatalf("read %d bytes after the takeover that differ from what was written", len(got))
	}
	if cloned := write(t, repo, MainBranch, ino, "Y", 1); cloned {
		t.Fatal("a second write in the same generation privatized the file again")
	}
	if err := repo.SyncMetadata(); err != nil {
		t.Fatal(err)
	}
	if objectExists(t, repo, sealed) {
		t.Fatal("the sealed name survived the fence that made its release durable")
	}
	want[1] = 'Y'
	if got := readAll(t, repo, MainBranch, ino); got != string(want) {
		t.Fatal("the file changed when its sealed name was reclaimed")
	}
}

// While the fork that shares a file exists, a write copies it, and the fork
// keeps reading what it had.
func TestAFileStillSharedIsCopied(t *testing.T) {
	manager := openTestManager(t)
	repo, err := manager.Create("adopt-shared")
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	ino, contents := largeFile(t, repo, MainBranch, "big")
	if err := repo.Fork(MainBranch, "child"); err != nil {
		t.Fatal(err)
	}
	sealed := objectOf(t, repo, MainBranch, ino)
	write(t, repo, MainBranch, ino, "X", 0)
	if sameHostFile(t, repo, sealed, objectOf(t, repo, MainBranch, ino)) {
		t.Fatal("a file the fork still reads was taken over")
	}
	if got := readAll(t, repo, "child", ino); got != string(contents) {
		t.Fatal("the fork saw its source's write")
	}
}

// Below the size where a copy costs less than the journal sync a takeover
// needs, the file is copied.
func TestASmallFileLeftToOneBranchIsCopied(t *testing.T) {
	manager := openTestManager(t)
	repo, err := manager.Create("adopt-small")
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	ino, err := repo.CreateRegular(MainBranch, RootInode, "small", 0644, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	write(t, repo, MainBranch, ino, "small file", 0)
	if err := repo.Fork(MainBranch, "child"); err != nil {
		t.Fatal(err)
	}
	if err := repo.RemoveBranch("child"); err != nil {
		t.Fatal(err)
	}
	sealed := objectOf(t, repo, MainBranch, ino)
	write(t, repo, MainBranch, ino, "S", 0)
	if sameHostFile(t, repo, sealed, objectOf(t, repo, MainBranch, ino)) {
		t.Fatal("a small file was taken over")
	}
}

// diffOf returns what BranchDiff shows of branch, by path.
func diffOf(t *testing.T, repo *Repository, branch string) map[string]PathChange {
	t.Helper()
	changes, err := repo.BranchDiff(branch)
	if err != nil {
		t.Fatal(err)
	}
	byPath := make(map[string]PathChange, len(changes))
	for _, change := range changes {
		byPath[change.Path] = change
	}
	return byPath
}

// baseFileOf returns the object that branch's diff base names for ino, ""
// if none.
func baseFileOf(t *testing.T, repo *Repository, branch string, ino uint64) string {
	t.Helper()
	base, ok := repo.graph.Root(graphBaseRootName(branch))
	if !ok {
		t.Fatalf("branch %q has no diff base", branch)
	}
	record, found, err := repo.graph.FilesystemInode(base, ino)
	if err != nil || !found {
		t.Fatalf("branch %q's diff base has no inode %d: %v", branch, ino, err)
	}
	if record.File.IsZero() {
		return ""
	}
	return record.File.String()
}

// A fork that copied a file for its own write leaves the original to its
// source: the fork's diff base, the fork point, keeps the file's metadata
// and not its object, so the source takes the file over rather than copy
// it. Each branch keeps its own bytes, and diff shows the fork's change.
func TestAForkLeavesWhatItCopiedToItsSource(t *testing.T) {
	manager := openTestManager(t)
	repo, err := manager.Create("adopt-sibling")
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	first, contents := largeFile(t, repo, MainBranch, "first")
	second, _ := largeFile(t, repo, MainBranch, "second")
	if err := repo.Fork(MainBranch, "child"); err != nil {
		t.Fatal(err)
	}
	sealed := objectOf(t, repo, MainBranch, first)
	write(t, repo, "child", first, "C", 0)
	if sameHostFile(t, repo, sealed, objectOf(t, repo, "child", first)) {
		t.Fatal("the fork took over a file its source still reads")
	}
	if got := baseFileOf(t, repo, "child", first); got != "" {
		t.Fatalf("the fork's diff base still names %s, which the fork no longer holds", got)
	}
	// The fork's tree names its copy once its batch is published, as the
	// guest's fsync or the metadata writeback publishes it.
	if err := repo.SyncMetadata(); err != nil {
		t.Fatal(err)
	}
	write(t, repo, MainBranch, first, "M", 0)
	if !sameHostFile(t, repo, sealed, objectOf(t, repo, MainBranch, first)) {
		t.Fatal("the source copied a file that only it held")
	}
	if got := readAll(t, repo, "child", first); got != "C"+string(contents[1:]) {
		t.Fatal("the fork saw its source's write")
	}
	if got := readAll(t, repo, MainBranch, first); got != "M"+string(contents[1:]) {
		t.Fatal("the source lost its write")
	}
	diff := diffOf(t, repo, "child")
	if got := diff["/first"]; got.Kind != "modify" || got.Type != "regular" {
		t.Fatalf("the fork's rewritten file is reported as %+v", got)
	}
	if got, ok := diff["/second"]; ok {
		t.Fatalf("a file the fork did not change is reported as %+v", got)
	}
	// A file that the fork left alone, it shares with its source until the
	// source writes it.
	write(t, repo, MainBranch, second, "M", 0)
	if got := baseFileOf(t, repo, "child", second); got == "" {
		t.Fatal("the fork's diff base lost the object of a file the fork still holds")
	}
	if err := repo.SyncMetadata(); err != nil {
		t.Fatal(err)
	}
	if objectExists(t, repo, sealed) {
		t.Fatal("the sealed name of the file taken over survived the fence that made its release durable")
	}
}

// A fork whose source is gone takes over a file it inherited: its diff base,
// the fork point, keeps the file's metadata and not its object.
func TestAForkTakesOverWhatItInheritedOnceItsSourceIsGone(t *testing.T) {
	manager := openTestManager(t)
	repo, err := manager.Create("adopt-base")
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	ino, contents := largeFile(t, repo, MainBranch, "big")
	if err := repo.Fork(MainBranch, "child"); err != nil {
		t.Fatal(err)
	}
	if err := repo.RemoveBranch(MainBranch); err != nil {
		t.Fatal(err)
	}
	sealed := objectOf(t, repo, "child", ino)
	write(t, repo, "child", ino, "X", 0)
	if !sameHostFile(t, repo, sealed, objectOf(t, repo, "child", ino)) {
		t.Fatal("a fork copied a file that nothing but its diff base named besides it")
	}
	if got := readAll(t, repo, "child", ino); got != "X"+string(contents[1:]) {
		t.Fatal("the fork lost its write")
	}
	if got := diffOf(t, repo, "child")["/big"]; got.Kind != "modify" || got.Type != "regular" {
		t.Fatalf("the fork's rewritten file is reported as %+v", got)
	}
}

// A file that a fork's source rewrote and the fork deleted leaves the host's
// disk with the deletion: the fork's diff base keeps the file's metadata,
// which diff shows deleted, and not its object. A file too small to be taken
// over leaves all the same, and one under baseFileMinimumBytes stays in the
// base.
func TestAFileAForkDeletedLeavesItsDiffBase(t *testing.T) {
	for _, test := range []struct {
		size   int
		leaves bool
	}{
		{size: baseFileMinimumBytes + 4096, leaves: true},
		{size: baseFileMinimumBytes - 1, leaves: false},
	} {
		manager := openTestManager(t)
		repo, err := manager.Create("base-delete")
		if err != nil {
			t.Fatal(err)
		}
		ino, err := repo.CreateRegular(MainBranch, RootInode, "file", 0644, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		contents := strings.Repeat("f", test.size)
		write(t, repo, MainBranch, ino, contents, 0)
		if err := repo.Fork(MainBranch, "child"); err != nil {
			t.Fatal(err)
		}
		sealed := objectOf(t, repo, MainBranch, ino)
		write(t, repo, MainBranch, ino, "S", 0)
		if err := repo.Unlink("child", RootInode, "file"); err != nil {
			t.Fatal(err)
		}
		if err := repo.ReapOrphan("child", ino); err != nil {
			t.Fatal(err)
		}
		if err := repo.SyncMetadata(); err != nil {
			t.Fatal(err)
		}
		if got := objectExists(t, repo, sealed); got == test.leaves {
			t.Errorf("%d bytes: the fork point's object exists=%t after the last branch that held it left it", test.size, got)
		}
		if got := diffOf(t, repo, "child")["/file"]; got.Kind != "delete" || got.Type != "regular" {
			t.Errorf("%d bytes: the fork's deleted file is reported as %+v", test.size, got)
		}
		if got := readAll(t, repo, MainBranch, ino); got != "S"+contents[1:] {
			t.Errorf("%d bytes: the source lost its write after the fork deleted the file", test.size)
		}
		if err := repo.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

// A clustered repository's diff bases keep their objects: other nodes import
// a branch's base with the branch.
func TestAClusteredDiffBaseKeepsItsObjects(t *testing.T) {
	manager := openTestManager(t)
	repo, err := manager.CreateWithOrigin("base-clustered", 100)
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	ino, err := repo.CreateRegular(MainBranch, RootInode, "file", 0644, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	write(t, repo, MainBranch, ino, strings.Repeat("f", baseFileMinimumBytes+4096), 0)
	if err := repo.ForkWithOrigins(MainBranch, "child", 101, 102); err != nil {
		t.Fatal(err)
	}
	sealed := objectOf(t, repo, MainBranch, ino)
	write(t, repo, MainBranch, ino, "S", 0)
	if err := repo.Unlink("child", RootInode, "file"); err != nil {
		t.Fatal(err)
	}
	if err := repo.ReapOrphan("child", ino); err != nil {
		t.Fatal(err)
	}
	if err := repo.SyncMetadata(); err != nil {
		t.Fatal(err)
	}
	if got := baseFileOf(t, repo, "child", ino); got != sealed {
		t.Fatalf("the clustered fork's diff base names %q, not %s", got, sealed)
	}
	if !objectExists(t, repo, sealed) {
		t.Fatal("a clustered fork's diff base lost its object")
	}
}

// An observation pins the root it reads, and what it reads must not change
// under it.
func TestAnObservedFileIsCopied(t *testing.T) {
	manager := openTestManager(t)
	repo, err := manager.Create("adopt-observed")
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	ino, _ := largeFile(t, repo, MainBranch, "big")
	if err := repo.Fork(MainBranch, "child"); err != nil {
		t.Fatal(err)
	}
	if err := repo.RemoveBranch("child"); err != nil {
		t.Fatal(err)
	}
	_, pins, err := repo.pinGraphRoots([]string{graphRootName(MainBranch)})
	if err != nil {
		t.Fatal(err)
	}
	sealed := objectOf(t, repo, MainBranch, ino)
	write(t, repo, MainBranch, ino, "X", 0)
	if sameHostFile(t, repo, sealed, objectOf(t, repo, MainBranch, ino)) {
		t.Fatal("a file under an observation pin was taken over")
	}
	if err := repo.releaseGraphObservation(pins); err != nil {
		t.Fatal(err)
	}
}

// The Sentry opens files for writing through OpenDataFileWithCoW and drops
// its descriptors and mappings of the old object when told the file moved. A
// takeover moves the file to a new object, so it must say so.
func TestATakeoverIsReportedToTheOpener(t *testing.T) {
	manager := openTestManager(t)
	repo, err := manager.Create("adopt-open")
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	ino, _ := largeFile(t, repo, MainBranch, "big")
	if err := repo.Fork(MainBranch, "child"); err != nil {
		t.Fatal(err)
	}
	if err := repo.RemoveBranch("child"); err != nil {
		t.Fatal(err)
	}
	sealed := objectOf(t, repo, MainBranch, ino)
	notified := false
	file, inode, cloned, err := repo.OpenDataFileWithCoW(MainBranch, ino, true, func() { notified = true })
	if err != nil {
		t.Fatal(err)
	}
	file.Close()
	if !cloned || !notified {
		t.Fatalf("cloned=%v notified=%v, want both", cloned, notified)
	}
	if inode.Object == sealed || !sameHostFile(t, repo, sealed, inode.Object) {
		t.Fatal("the opener was not given the taken-over object")
	}
}

// A crash after a takeover recovers the file through its new name, and the
// sealed name is garbage.
func TestATakenOverFileSurvivesACrash(t *testing.T) {
	root := t.TempDir()
	manager, err := OpenManager(root)
	if err != nil {
		t.Fatal(err)
	}
	repo, err := manager.Create("adopt-crash")
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	ino, contents := largeFile(t, repo, MainBranch, "big")
	if err := repo.Fork(MainBranch, "child"); err != nil {
		t.Fatal(err)
	}
	if err := repo.RemoveBranch("child"); err != nil {
		t.Fatal(err)
	}
	sealed := objectOf(t, repo, MainBranch, ino)
	write(t, repo, MainBranch, ino, "X", 0)
	if !sameHostFile(t, repo, sealed, objectOf(t, repo, MainBranch, ino)) {
		t.Fatal("setup: the file was copied")
	}
	crashed := t.TempDir()
	copyTree(t, root, crashed)
	recoveredManager, err := OpenManager(crashed)
	if err != nil {
		t.Fatal(err)
	}
	recovered, err := recoveredManager.Open("adopt-crash")
	if err != nil {
		t.Fatal(err)
	}
	defer recovered.Close()
	want := append([]byte("X"), contents[1:]...)
	if got := readAll(t, recovered, MainBranch, ino); got != string(want) {
		t.Fatal("the recovered file differs from what was written")
	}
	if err := recovered.GarbageCollect(); err != nil {
		t.Fatal(err)
	}
	if objectExists(t, recovered, sealed) {
		t.Fatal("the sealed name survived recovery and collection")
	}
	if got := readAll(t, recovered, MainBranch, ino); got != string(want) {
		t.Fatal("collection changed the recovered file")
	}
}
