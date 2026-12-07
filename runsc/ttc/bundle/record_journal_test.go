// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package bundle

import (
	"bytes"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// newJournalFamily writes the record of family "demo" of n branches, main and
// b1..b(n-1), all running, and returns its store and directory.
func newJournalFamily(t testing.TB, n int) (Store, string) {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "containers", "demo")
	bundleDir := filepath.Join(dir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	info := ContainerInfo{Name: "demo", BundleDir: bundleDir, State: "running", CreatedAt: time.Now(), RecordToken: "t0"}
	info.Branches = append(info.Branches, BranchInfo{ID: "main", State: "running"})
	for i := 1; i < n; i++ {
		info.Branches = append(info.Branches, BranchInfo{ID: fmt.Sprintf("b%d", i), ParentID: "main", State: "running"})
	}
	if err := writeCurrentContainerFixture(filepath.Join(dir, "container.json"), &info); err != nil {
		t.Fatal(err)
	}
	return Store{Root: root}, dir
}

func readRecordFile(t *testing.T, dir, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return data
}

// branchStates returns the IDs and states of the branches of family demo, in
// order.
func branchStates(t *testing.T, store Store) []string {
	t.Helper()
	info, err := store.LoadContainer("demo")
	if err != nil {
		t.Fatalf("LoadContainer: %v", err)
	}
	var states []string
	for _, branch := range info.Branches {
		states = append(states, branch.ID+"="+branch.State)
	}
	return states
}

// TestRecordJournalWritesChanges checks that a change to one branch of a
// family leaves the snapshot of its record as it was, and appends the branch
// alone to the journal, which loads apply: changes, removals and additions.
func TestRecordJournalWritesChanges(t *testing.T) {
	store, dir := newJournalFamily(t, 50)
	snapshot := readRecordFile(t, dir, "container.json")
	if err := store.UpdateBranchState("demo", "b7", "paused"); err != nil {
		t.Fatalf("UpdateBranchState: %v", err)
	}
	if !bytes.Equal(readRecordFile(t, dir, "container.json"), snapshot) {
		t.Errorf("a branch's change rewrote the snapshot")
	}
	journal := readRecordFile(t, dir, recordJournalName)
	if lines := bytes.Count(journal, []byte("\n")); lines != 1 || !bytes.Contains(journal, []byte(`"b7"`)) || bytes.Contains(journal, []byte(`"b8"`)) {
		t.Errorf("journal is %q, want one change, of b7", journal)
	}
	if err := store.RemoveBranchRecord("demo", "b3"); err != nil {
		t.Fatalf("RemoveBranchRecord: %v", err)
	}
	if err := store.RecordBranches("demo", []BranchInfo{{ID: "added", ParentID: "b7", State: "paused", FilesystemBranch: "added", StorageState: "local"}}); err != nil {
		t.Fatalf("RecordBranches: %v", err)
	}
	want := []string{"main=running"}
	for i := 1; i < 50; i++ {
		switch i {
		case 3:
		case 7:
			want = append(want, "b7=paused")
		default:
			want = append(want, fmt.Sprintf("b%d=running", i))
		}
	}
	want = append(want, "added=paused")
	if got := branchStates(t, store); !slices.Equal(got, want) {
		t.Errorf("branches are %v, want %v", got, want)
	}
	if !bytes.Equal(readRecordFile(t, dir, "container.json"), snapshot) {
		t.Errorf("small changes rewrote the snapshot")
	}
}

// TestRecordJournalCompacts checks that a journal that would outgrow the
// snapshot is compacted into a snapshot of a token of its own, whose loads
// ignore what a journal holds for another, and that a snapshot rewritten
// whole, as an earlier build rewrites one, ignores the journal beside it.
func TestRecordJournalCompacts(t *testing.T) {
	defer func(saved int) { minRecordJournalCompaction = saved }(minRecordJournalCompaction)
	minRecordJournalCompaction = 0
	store, dir := newJournalFamily(t, 3)
	for i := 0; readRecordFile(t, dir, recordJournalName) != nil || i == 0; i++ {
		if i == 100 {
			t.Fatalf("100 changes never compacted the journal")
		}
		state := []string{"paused", "running"}[i%2]
		if err := store.UpdateBranchState("demo", "b1", state); err != nil {
			t.Fatalf("UpdateBranchState: %v", err)
		}
	}
	info, err := store.LoadContainer("demo")
	if err != nil {
		t.Fatal(err)
	}
	if info.RecordToken == "" || info.RecordToken == "t0" {
		t.Fatalf("compacted record's token is %q, want a new one", info.RecordToken)
	}
	before := branchStates(t, store)
	// A journal of the previous snapshot, whose removal a crash undid,
	// changes nothing.
	stale := `{"token":"t0","branch":{"id":"b2","state":"exited","filesystem_branch":"b2","storage_state":"local"}}` + "\n"
	if err := os.WriteFile(filepath.Join(dir, recordJournalName), []byte(stale), 0600); err != nil {
		t.Fatal(err)
	}
	if got := branchStates(t, store); !slices.Equal(got, before) {
		t.Errorf("a stale journal changed the branches to %v, from %v", got, before)
	}
	// What follows applies.
	if err := store.UpdateBranchState("demo", "b2", "paused"); err != nil {
		t.Fatalf("UpdateBranchState: %v", err)
	}
	if got := branchStates(t, store); got[2] != "b2=paused" {
		t.Errorf("branches are %v, want b2 paused", got)
	}
	// A snapshot rewritten whole, without a token, ignores the journal
	// beside it; its first change gives it one.
	if journal := readRecordFile(t, dir, recordJournalName); journal == nil {
		t.Fatal("no journal to leave behind")
	}
	info, err = store.LoadContainer("demo")
	if err != nil {
		t.Fatal(err)
	}
	for i := range info.Branches {
		info.Branches[i].State = "stopped"
	}
	info.RecordToken = ""
	if err := writeCurrentContainerFixture(filepath.Join(dir, "container.json"), &info); err != nil {
		t.Fatal(err)
	}
	if got, want := branchStates(t, store), []string{"main=stopped", "b1=stopped", "b2=stopped"}; !slices.Equal(got, want) {
		t.Errorf("branches of a rewritten snapshot are %v, want %v", got, want)
	}
	if err := store.UpdateBranchState("demo", "b1", "running"); err != nil {
		t.Fatal(err)
	}
	if got, want := branchStates(t, store), []string{"main=stopped", "b1=running", "b2=stopped"}; !slices.Equal(got, want) {
		t.Errorf("branches are %v, want %v", got, want)
	}
}

// TestRecordJournalIgnoresIncompleteAppend checks that a journal's last line,
// of an append that did not finish, is not of the record, and that the next
// change replaces it.
func TestRecordJournalIgnoresIncompleteAppend(t *testing.T) {
	store, dir := newJournalFamily(t, 3)
	if err := store.UpdateBranchState("demo", "b1", "paused"); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(filepath.Join(dir, recordJournalName), os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"branch":{"id":"b2","sta`); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if got, want := branchStates(t, store), []string{"main=running", "b1=paused", "b2=running"}; !slices.Equal(got, want) {
		t.Errorf("branches are %v, want %v", got, want)
	}
	if err := store.UpdateBranchState("demo", "b2", "paused"); err != nil {
		t.Fatalf("UpdateBranchState after an incomplete append: %v", err)
	}
	if got, want := branchStates(t, store), []string{"main=running", "b1=paused", "b2=paused"}; !slices.Equal(got, want) {
		t.Errorf("branches are %v, want %v", got, want)
	}
	if journal := readRecordFile(t, dir, recordJournalName); bytes.Count(journal, []byte("\n")) != 2 || !bytes.HasSuffix(journal, []byte("\n")) {
		t.Errorf("journal is %q, want two complete changes", journal)
	}
}

// TestRecordJournalReorderCompacts checks that a change that orders branches
// anew, which changes cannot, writes a snapshot.
func TestRecordJournalReorderCompacts(t *testing.T) {
	store, dir := newJournalFamily(t, 4)
	if err := store.UpdateBranchState("demo", "b1", "paused"); err != nil {
		t.Fatal(err)
	}
	if err := store.mutateContainer("demo", func(info *ContainerInfo) (bool, error) {
		slices.Reverse(info.Branches)
		return true, nil
	}); err != nil {
		t.Fatal(err)
	}
	if journal := readRecordFile(t, dir, recordJournalName); journal != nil {
		t.Errorf("a reordering left the journal %q", journal)
	}
	if got, want := branchStates(t, store), []string{"b3=running", "b2=running", "b1=paused", "main=running"}; !slices.Equal(got, want) {
		t.Errorf("branches are %v, want %v", got, want)
	}
}

// TestRecordJournalRandomChanges checks, against a model, that loads see what
// a random sequence of changes, removals and additions made, through
// compactions.
func TestRecordJournalRandomChanges(t *testing.T) {
	defer func(saved int) { minRecordJournalCompaction = saved }(minRecordJournalCompaction)
	minRecordJournalCompaction = 4 << 10
	store, _ := newJournalFamily(t, 8)
	model := branchStates(t, store)
	random := rand.New(rand.NewSource(1))
	next := 8
	for step := 0; step < 400; step++ {
		switch op := random.Intn(10); {
		case op < 6 && len(model) > 1:
			i := 1 + random.Intn(len(model)-1)
			id := model[i][:bytes.IndexByte([]byte(model[i]), '=')]
			state := []string{"running", "paused", "stopped"}[random.Intn(3)]
			if err := store.UpdateBranchState("demo", id, state); err != nil {
				t.Fatalf("step %d: UpdateBranchState: %v", step, err)
			}
			model[i] = id + "=" + state
		case op < 8 && len(model) > 1:
			i := 1 + random.Intn(len(model)-1)
			id := model[i][:bytes.IndexByte([]byte(model[i]), '=')]
			if err := store.RemoveBranchRecord("demo", id); err != nil {
				t.Fatalf("step %d: RemoveBranchRecord: %v", step, err)
			}
			model = slices.Delete(model, i, i+1)
		default:
			id := fmt.Sprintf("b%d", next)
			next++
			if err := store.RecordBranches("demo", []BranchInfo{{ID: id, ParentID: "main", State: "running", FilesystemBranch: id, StorageState: "local"}}); err != nil {
				t.Fatalf("step %d: RecordBranches: %v", step, err)
			}
			model = append(model, id+"=running")
		}
		if got := branchStates(t, store); !slices.Equal(got, model) {
			t.Fatalf("step %d: branches are %v, want %v", step, got, model)
		}
	}
}
