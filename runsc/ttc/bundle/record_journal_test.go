// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package bundle

import (
	"bytes"
	"encoding/json"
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
	var info ContainerInfo
	for i := 0; info.RecordToken == "" || info.RecordToken == "t0"; i++ {
		if i == 100 {
			t.Fatalf("100 changes never compacted the journal")
		}
		state := []string{"paused", "running"}[i%2]
		if err := store.UpdateBranchState("demo", "b1", state); err != nil {
			t.Fatalf("UpdateBranchState: %v", err)
		}
		var err error
		if info, err = store.LoadContainer("demo"); err != nil {
			t.Fatal(err)
		}
	}
	before := branchStates(t, store)
	// A journal of the previous snapshot changes nothing.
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
	info, err := store.LoadContainer("demo")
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
	if journal := bytes.TrimRight(readRecordFile(t, dir, recordJournalName), "\x00"); bytes.Count(journal, []byte("\n")) != 2 || !bytes.HasSuffix(journal, []byte("\n")) {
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
	info, err := store.LoadContainer("demo")
	if err != nil {
		t.Fatal(err)
	}
	if info.RecordToken == "t0" || bytes.Contains(readRecordFile(t, dir, recordJournalName), []byte(info.RecordToken)) {
		t.Errorf("a reordering appended to the journal of snapshot %q", info.RecordToken)
	}
	if got, want := branchStates(t, store), []string{"b3=running", "b2=running", "b1=paused", "main=running"}; !slices.Equal(got, want) {
		t.Errorf("branches are %v, want %v", got, want)
	}
}

// TestRecordJournalRandomChanges checks, against a model, that loads see what
// a random sequence of changes, removals and additions made, through
// compactions, in the journals of a standalone daemon's records and of a
// cluster's.
func TestRecordJournalRandomChanges(t *testing.T) {
	defer func(saved int) { minRecordJournalCompaction = saved }(minRecordJournalCompaction)
	minRecordJournalCompaction = 4 << 10
	for _, shared := range []bool{false, true} {
		// A cluster's records, on its shared root, change size with each
		// change; a standalone daemon's keep their space.
		t.Run(fmt.Sprintf("shared=%t", shared), func(t *testing.T) {
			store, _ := newJournalFamily(t, 8)
			if shared {
				store.ActiveRoot = t.TempDir()
			}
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
		})
	}
}

// TestRecordJournalKeepsItsSpace checks that the journal of a standalone
// daemon's record keeps zeros past its changes, which a change is written
// over, and that the change after a compaction writes over the changes of
// the previous snapshot, from the journal's start, and zeros what follows.
func TestRecordJournalKeepsItsSpace(t *testing.T) {
	defer func(saved int) { minRecordJournalCompaction = saved }(minRecordJournalCompaction)
	minRecordJournalCompaction = 4 << 10
	store, dir := newJournalFamily(t, 3)
	if !store.localRecords() {
		t.Fatal("a standalone store's records are not its own")
	}
	if err := store.UpdateBranchState("demo", "b1", "paused"); err != nil {
		t.Fatal(err)
	}
	journal := readRecordFile(t, dir, recordJournalName)
	first := bytes.IndexByte(journal, '\n') + 1
	if len(journal) != 4096 || first == 0 || len(bytes.TrimRight(journal, "\x00")) != first {
		t.Fatalf("the journal is %d bytes, of which %d are its change, want 4096 of one change and zeros", len(journal), first)
	}
	if err := store.UpdateBranchState("demo", "b2", "paused"); err != nil {
		t.Fatal(err)
	}
	journal = readRecordFile(t, dir, recordJournalName)
	if place := fmt.Sprintf(`"append":{"at":%d,"left":0}`, first); len(journal) != 4096 || bytes.Count(journal, []byte("\n")) != 2 || !bytes.Contains(journal, []byte(place)) {
		t.Fatalf("the journal after a second change is %d bytes, %q, want the change at %d", len(journal), bytes.TrimRight(journal, "\x00"), first)
	}
	info := ContainerInfo{RecordToken: "t0"}
	for i := 0; info.RecordToken == "t0"; i++ {
		if i == 100 {
			t.Fatal("100 changes never compacted the record")
		}
		if err := store.UpdateBranchState("demo", "b1", []string{"running", "paused"}[i%2]); err != nil {
			t.Fatal(err)
		}
		var err error
		if info, err = store.LoadContainer("demo"); err != nil {
			t.Fatal(err)
		}
	}
	journal = readRecordFile(t, dir, recordJournalName)
	if len(journal) != 4096 || !bytes.Contains(journal, []byte(`"token":"t0"`)) || bytes.Contains(journal, []byte(info.RecordToken)) {
		t.Fatalf("the compaction left the journal %q, want the changes of t0", bytes.TrimRight(journal, "\x00"))
	}
	want := branchStates(t, store)
	if err := store.UpdateBranchState("demo", "b2", "running"); err != nil {
		t.Fatal(err)
	}
	journal = readRecordFile(t, dir, recordJournalName)
	changes := bytes.TrimRight(journal, "\x00")
	if len(journal) != 4096 || !bytes.HasPrefix(changes, []byte(`{"token":"`+info.RecordToken+`"`)) || bytes.Contains(journal, []byte(`"token":"t0"`)) || bytes.Count(changes, []byte("\n")) != 1 {
		t.Fatalf("the change after the compaction left the journal %q, want it alone, from the start", changes)
	}
	want[2] = "b2=running"
	if got := branchStates(t, store); !slices.Equal(got, want) {
		t.Errorf("branches are %v, want %v", got, want)
	}
}

// TestRecordJournalAppliesWholeAppends checks that a load applies the changes
// of an append once it has read the append's last line, and only where the
// append says: an append that a crash cut short, a sector of it zeros or its
// last line not written, or a line that the next append left, of the one
// that it wrote over, apply nothing. The next change writes over them.
func TestRecordJournalAppliesWholeAppends(t *testing.T) {
	store, dir := newJournalFamily(t, 3)
	if err := store.UpdateBranchState("demo", "b1", "paused"); err != nil {
		t.Fatal(err)
	}
	info, err := store.LoadContainer("demo")
	if err != nil {
		t.Fatal(err)
	}
	prefix := readRecordFile(t, dir, recordJournalName)
	end := bytes.IndexByte(prefix, '\n') + 1
	prefix = prefix[:end]
	line := func(at, left int, id, state string) []byte {
		t.Helper()
		var branch BranchInfo
		for _, b := range info.Branches {
			if b.ID == id {
				branch = b
			}
		}
		branch.State = state
		data, err := json.Marshal(recordChange{Token: info.RecordToken, Branch: &branch, Append: &recordAppend{At: at, Left: left}})
		if err != nil {
			t.Fatal(err)
		}
		return append(data, '\n')
	}
	torn := line(end, 0, "main", "paused")
	copy(torn[20:40], make([]byte, 20))
	whole := line(end, 0, "b2", "paused")
	for _, test := range []struct {
		name  string
		lines [][]byte
		want  []string
	}{
		{"whole", [][]byte{line(end, 1, "b2", "paused"), line(end, 0, "main", "paused")}, []string{"main=paused", "b1=paused", "b2=paused"}},
		{"zeros", [][]byte{line(end, 1, "b2", "paused"), torn}, []string{"main=running", "b1=paused", "b2=running"}},
		{"unwritten last line", [][]byte{line(end, 1, "b2", "paused")}, []string{"main=running", "b1=paused", "b2=running"}},
		{"out of place", [][]byte{whole, line(end, 0, "main", "exited")}, []string{"main=running", "b1=paused", "b2=paused"}},
		{"out of order", [][]byte{line(end, 1, "b2", "paused"), line(end, 1, "main", "paused"), line(end, 0, "main", "exited")}, []string{"main=running", "b1=paused", "b2=running"}},
		{"another snapshot's amid an append", [][]byte{line(end, 1, "b2", "paused"), []byte(`{"token":"t9","removed":"b1"}` + "\n"), line(end, 0, "main", "paused")}, []string{"main=running", "b1=paused", "b2=running"}},
		{"an earlier build's amid an append", [][]byte{line(end, 1, "b2", "paused"), []byte(`{"token":"t0","removed":"b1"}` + "\n")}, []string{"main=running", "b1=paused", "b2=running"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			journal := slices.Concat(append([][]byte{prefix}, test.lines...)...)
			journal = append(journal, make([]byte, 4096-len(journal))...)
			if err := os.WriteFile(filepath.Join(dir, recordJournalName), journal, 0600); err != nil {
				t.Fatal(err)
			}
			if got := branchStates(t, store); !slices.Equal(got, test.want) {
				t.Fatalf("branches are %v, want %v", got, test.want)
			}
			// The next change goes where the changes applied end, and
			// zeros what follows.
			applied := len(prefix)
			if test.name == "whole" {
				applied += len(test.lines[0]) + len(test.lines[1])
			} else if test.name == "out of place" {
				applied += len(whole)
			}
			if err := store.UpdateBranchState("demo", "b1", "stopped"); err != nil {
				t.Fatal(err)
			}
			journal = readRecordFile(t, dir, recordJournalName)
			changes := bytes.TrimRight(journal, "\x00")
			next := bytes.Split(bytes.TrimSuffix(changes[min(applied, len(changes)):], []byte("\n")), []byte("\n"))
			for _, line := range next {
				if !bytes.Contains(line, []byte(fmt.Sprintf(`"at":%d,`, applied))) {
					t.Fatalf("the next change left the journal %q, want it at %d, and zeros after it", changes, applied)
				}
			}
			if len(journal) != 4096 || !bytes.HasSuffix(changes, []byte("\n")) {
				t.Fatalf("the next change left the journal %q, of %d bytes, want 4096", changes, len(journal))
			}
			want := slices.Clone(test.want)
			want[1] = "b1=stopped"
			if got := branchStates(t, store); !slices.Equal(got, want) {
				t.Errorf("branches after the next change are %v, want %v", got, want)
			}
		})
	}
}

// TestRecordJournalAppliesEarlierBuildsChanges checks that the changes of
// earlier builds' appends, a line each without a place, apply in turn, after
// and before those of appends that have one.
func TestRecordJournalAppliesEarlierBuildsChanges(t *testing.T) {
	store, dir := newJournalFamily(t, 3)
	if err := store.UpdateBranchState("demo", "b1", "paused"); err != nil {
		t.Fatal(err)
	}
	journal := readRecordFile(t, dir, recordJournalName)
	journal = journal[:bytes.IndexByte(journal, '\n')+1]
	// An earlier build appends where the last line ends, and cuts the
	// zeros off.
	journal = append(journal, `{"token":"t0","branch":{"id":"b2","state":"paused","filesystem_branch":"b2","storage_state":"local","parent_id":"main"}}`+"\n"...)
	journal = append(journal, `{"token":"t0","removed":"b1"}`+"\n"...)
	if err := os.WriteFile(filepath.Join(dir, recordJournalName), journal, 0600); err != nil {
		t.Fatal(err)
	}
	if got, want := branchStates(t, store), []string{"main=running", "b2=paused"}; !slices.Equal(got, want) {
		t.Fatalf("branches are %v, want %v", got, want)
	}
	if err := store.UpdateBranchState("demo", "b2", "running"); err != nil {
		t.Fatal(err)
	}
	if got, want := branchStates(t, store), []string{"main=running", "b2=running"}; !slices.Equal(got, want) {
		t.Fatalf("branches are %v, want %v", got, want)
	}
	if after := readRecordFile(t, dir, recordJournalName); !bytes.HasPrefix(after, journal) || !bytes.Contains(after, []byte(fmt.Sprintf(`"at":%d,`, len(journal)))) {
		t.Errorf("the change after an earlier build's left the journal %q, want it after them", bytes.TrimRight(after, "\x00"))
	}
}

// TestRecordJournalOnASharedRootChangesItsSize checks that the journal of a
// cluster's record, on its shared root, which every node reads, ends with
// its changes.
func TestRecordJournalOnASharedRootChangesItsSize(t *testing.T) {
	store, dir := newJournalFamily(t, 3)
	store.ActiveRoot = t.TempDir()
	if store.localRecords() {
		t.Fatal("a cluster store's records are its own")
	}
	for _, state := range []string{"paused", "running", "paused"} {
		if err := store.UpdateBranchState("demo", "b1", state); err != nil {
			t.Fatal(err)
		}
		if journal := readRecordFile(t, dir, recordJournalName); len(journal) == 0 || journal[len(journal)-1] != '\n' || bytes.IndexByte(journal, 0) >= 0 {
			t.Fatalf("the journal is %q, want its changes alone", journal)
		}
	}
	if got, want := branchStates(t, store), []string{"main=running", "b1=paused", "b2=running"}; !slices.Equal(got, want) {
		t.Errorf("branches are %v, want %v", got, want)
	}
}
