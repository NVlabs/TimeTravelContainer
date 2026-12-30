// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ttcsnapshot

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	store, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	})
	return store
}

func withExternalTransaction(t *testing.T, store *Store, fn func()) {
	t.Helper()
	if err := store.BeginExternalTransaction(); err != nil {
		t.Fatal(err)
	}
	fn()
	if err := store.EndExternalTransaction(); err != nil {
		t.Fatal(err)
	}
}

func TestSnapshotIDsNeverReuse(t *testing.T) {
	dir := t.TempDir()
	store, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	first, err := store.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	second, err := store.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	if first != 1 || second != 2 {
		t.Fatalf("snapshot IDs=(%d,%d), want (1,2)", first, second)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	third, err := store.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	if third != 3 {
		t.Fatalf("snapshot ID after reopen=%d, want 3", third)
	}
}

// A graph whose directory a removal renames away while its preflight looks at
// it is not-exist to the preflight, as it is to everything after: the
// inventory of a node's repositories, which a removal of one family's state
// races, takes that for a repository gone, where "the graph head is not a
// regular file" failed it, and the command it was taken for.
func TestPreflightOfAGraphRenamedAwayIsNotExist(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "graph")
	away := filepath.Join(root, "away")
	store, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	var renames sync.WaitGroup
	renames.Add(1)
	go func() {
		defer renames.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			_ = os.Rename(dir, away)
			_ = os.Rename(away, dir)
		}
	}()
	for deadline := time.Now().Add(300 * time.Millisecond); time.Now().Before(deadline); {
		if _, err := preflightGraphDirectory(dir); err != nil && !errors.Is(err, fs.ErrNotExist) {
			close(stop)
			renames.Wait()
			t.Fatalf("preflight of a graph renamed away meanwhile: %v", err)
		}
	}
	close(stop)
	renames.Wait()
}

func TestOpenRejectsUnmarkedLegacyGraphWithoutModification(t *testing.T) {
	dir := t.TempDir()
	legacy := filepath.Join(dir, "graph.journal")
	contents := []byte("legacy graph data")
	if err := os.WriteFile(legacy, contents, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(dir); err == nil {
		t.Fatal("Open accepted an unmarked legacy graph")
	}
	got, err := os.ReadFile(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, contents) {
		t.Fatalf("legacy graph changed from %q to %q", contents, got)
	}
	if _, err := os.Stat(filepath.Join(dir, headFileName)); !os.IsNotExist(err) {
		t.Fatalf("failed open created graph head: %v", err)
	}
}

// A first creation of a graph that a kill or a full disk cut short leaves what
// it wrote before the head, which it writes last: generation 1's checkpoint and
// journal, or the temporary file of either or of the head. Every open after
// refused the graph, "unmarked or legacy TTC snapshot graph contains ...", and
// a daemon whose graph it was never started again. The creation is made again;
// a journal that holds records is no creation's, and is refused as it is.
func TestOpenMakesAnInterruptedFirstCreationAgain(t *testing.T) {
	made := t.TempDir()
	store, err := Open(made)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	checkpoint, err := os.ReadFile(filepath.Join(made, graphCheckpointName(1)))
	if err != nil {
		t.Fatal(err)
	}
	journal, err := os.ReadFile(filepath.Join(made, graphJournalName(1)))
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name  string
		files map[string][]byte
	}{
		{name: "checkpoint", files: map[string][]byte{graphCheckpointName(1): checkpoint, ".graph-journal-0000000000000007": journal[:100]}},
		{name: "journal", files: map[string][]byte{graphCheckpointName(1): checkpoint, graphJournalName(1): journal}},
		{name: "head's temporary", files: map[string][]byte{graphCheckpointName(1): checkpoint, graphJournalName(1): journal, ".graph-head-0000000000000009": nil}},
		{name: "checkpoint's temporary", files: map[string][]byte{".graph-checkpoint-0000000000000003": checkpoint[:10]}},
	} {
		t.Run(test.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, data := range test.files {
				if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(dir, "graph.lock"), nil, 0600); err != nil {
				t.Fatal(err)
			}
			store, err := Open(dir)
			if err != nil {
				t.Fatalf("opening the graph of an interrupted creation: %v", err)
			}
			if _, err := store.AllocateWorking(); err != nil {
				t.Fatal(err)
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			if store, err = Open(dir); err != nil {
				t.Fatalf("opening the graph again: %v", err)
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range entries {
				if strings.HasPrefix(entry.Name(), ".graph-") {
					t.Errorf("the creation's temporary file %q stays", entry.Name())
				}
			}
		})
	}

	// A graph whose journal holds records lost its head otherwise.
	dir := t.TempDir()
	if store, err = Open(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AllocateWorking(); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	recorded, err := os.ReadFile(filepath.Join(dir, graphJournalName(1)))
	if err != nil {
		t.Fatal(err)
	}
	if journalHoldsNoRecords(recorded) {
		t.Fatal("the journal of a graph that allocated a snapshot holds no records")
	}
	if err := os.Remove(filepath.Join(dir, headFileName)); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(dir); err == nil || !strings.Contains(err.Error(), "unmarked or legacy TTC snapshot graph contains") {
		t.Fatalf("opening a graph without its head whose journal holds records: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(dir, graphJournalName(1))); err != nil || !bytes.Equal(got, recorded) {
		t.Fatalf("the refused graph's journal changed: %v", err)
	}

	// A journal synced past its start holds records, whatever follows, and so
	// does one with bytes after its start.
	if !journalHoldsNoRecords(newJournal()) {
		t.Error("a new generation's journal holds records")
	}
	synced := newJournal()
	binary.BigEndian.PutUint64(synced[len(journalHeader):], uint64(journalStart+16))
	sized := newJournal()
	copy(sized, sizedJournalHeader)
	unsynced := newJournal()
	unsynced[journalStart+5] = 1
	for name, data := range map[string][]byte{"synced past its start": synced, "of the sized format": sized, "short": synced[:journalStart-1], "with a record not synced": unsynced} {
		if journalHoldsNoRecords(data) {
			t.Errorf("a journal %s holds no records", name)
		}
	}
}

func TestCollectEmptySnapshotsNeverReusesIdentity(t *testing.T) {
	store := openTestStore(t)
	first, err := store.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	retained, err := store.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	if collected, err := store.CollectEmptySnapshots([]SnapshotID{retained}); err != nil || collected != 1 {
		t.Fatalf("CollectEmptySnapshots collected=%d err=%v, want 1", collected, err)
	}
	if _, ok := store.Snapshot(first); ok {
		t.Fatalf("empty snapshot %d survived collection", first)
	}
	if _, ok := store.Snapshot(retained); !ok {
		t.Fatalf("retained snapshot %d was collected", retained)
	}
	next, err := store.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	if next != retained+1 {
		t.Fatalf("snapshot identity after collection=%d, want %d", next, retained+1)
	}
}

func TestAdoptWorkingPreservesExternalIdentityAndLocalMonotonicity(t *testing.T) {
	store := openTestStore(t)
	if err := store.AdoptWorking(42); err != nil {
		t.Fatal(err)
	}
	if err := store.AdoptWorking(42); err != nil {
		t.Fatalf("idempotent adoption: %v", err)
	}
	if snapshot, ok := store.Snapshot(42); !ok || snapshot.State != SnapshotWorking {
		t.Fatalf("adopted snapshot=(%+v,%t), want working", snapshot, ok)
	}
	next, err := store.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	if next != 43 {
		t.Fatalf("next local snapshot=%d, want 43", next)
	}
	if err := store.Seal(42, SnapshotSealedVolatile); err != nil {
		t.Fatal(err)
	}
	if err := store.AdoptWorking(42); err == nil {
		t.Fatal("immutable snapshot regressed to working")
	}
	if err := store.AdoptWorking(0); err == nil {
		t.Fatal("zero external snapshot was accepted")
	}
}

func TestMarkSharedRequiresImmutableSnapshot(t *testing.T) {
	store := openTestStore(t)
	origin, err := store.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	if err := store.MarkShared(origin); err == nil {
		t.Fatal("working snapshot became shared without being sealed")
	}
	if err := store.Seal(origin, SnapshotSealedVolatile); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkShared(origin); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkShared(origin); err != nil {
		t.Fatalf("idempotent shared transition failed: %v", err)
	}
	if snapshot, ok := store.Snapshot(origin); !ok || snapshot.State != SnapshotShared {
		t.Fatalf("shared snapshot=(%+v,%t)", snapshot, ok)
	}
}

func TestExternallyCoordinatedStoresReload(t *testing.T) {
	dir := t.TempDir()
	first, err := OpenExternallyCoordinated(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := OpenExternallyCoordinated(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	var one SnapshotID
	withExternalTransaction(t, first, func() {
		one, err = first.AllocateWorking()
		if err != nil {
			t.Fatal(err)
		}
	})
	if err := second.Reload(); err != nil {
		t.Fatal(err)
	}
	var two SnapshotID
	withExternalTransaction(t, second, func() {
		two, err = second.AllocateWorking()
		if err != nil {
			t.Fatal(err)
		}
	})
	if two != one+1 {
		t.Fatalf("second snapshot = %d, want %d", two, one+1)
	}
	if err := first.Reload(); err != nil {
		t.Fatal(err)
	}
	if _, ok := first.Snapshot(two); !ok {
		t.Fatalf("first store did not observe snapshot %d after reload", two)
	}
}

func TestExternallyCoordinatedMutationRequiresWriterTransaction(t *testing.T) {
	store, err := OpenExternallyCoordinated(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.AllocateWorking(); err == nil {
		t.Fatal("unfenced externally-coordinated mutation succeeded")
	}
	withExternalTransaction(t, store, func() {
		if _, err := store.AllocateWorking(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestExternallyCoordinatedReloadReplaysJournalSuffix(t *testing.T) {
	dir := t.TempDir()
	writer, err := OpenExternallyCoordinated(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	reader, err := OpenExternallyCoordinated(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	journal := reader.journal

	withExternalTransaction(t, writer, func() {
		origin, err := writer.AllocateWorking()
		if err != nil {
			t.Fatal(err)
		}
		leaf, err := writer.CreateObject(origin, "construction/leaf", ObjectKindFile, []byte("leaf"), nil)
		if err != nil {
			t.Fatal(err)
		}
		parent, err := writer.CreateObject(origin, "construction/parent", ObjectKindMetadata, []byte("parent"), []Edge{{Slot: 0, Child: leaf}})
		if err != nil {
			t.Fatal(err)
		}
		if err := writer.SetRoot("branch/main", parent); err != nil {
			t.Fatal(err)
		}
		if err := writer.DeletePin("construction/leaf"); err != nil {
			t.Fatal(err)
		}
		if err := writer.DeletePin("construction/parent"); err != nil {
			t.Fatal(err)
		}
		if err := writer.DeleteRoot("branch/main"); err != nil {
			t.Fatal(err)
		}
		if _, err := writer.Collect(16); err != nil {
			t.Fatal(err)
		}
	})

	if err := reader.Reload(); err != nil {
		t.Fatal(err)
	}
	if reader.journal != journal {
		t.Fatal("same-generation reload reopened the journal instead of replaying its suffix")
	}
	if err := reader.Verify(); err != nil {
		t.Fatalf("incrementally replayed graph is invalid: %v", err)
	}
	if got, want := reader.Inspect(), writer.Inspect(); !reflect.DeepEqual(got, want) {
		t.Fatalf("incremental replay differs from writer:\nreader=%+v\nwriter=%+v", got, want)
	}
}

// The objects a load decodes that one import made share one string of its
// catalog, whether the checkpoint holds them, the journal, or the end of it
// a reload replays.
func TestLoadedObjectsShareTheirCatalogs(t *testing.T) {
	dir := t.TempDir()
	writer, err := OpenExternallyCoordinated(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	reader, err := OpenExternallyCoordinated(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	withExternalTransaction(t, writer, func() {
		for index := 0; index < 6; index++ {
			origin, err := writer.AllocateWorking()
			if err != nil {
				t.Fatal(err)
			}
			// A string of its own, as each import's catalog is.
			catalog := fmt.Sprintf("repository:root:%d", index%2)
			root := ObjectID{Snapshot: 9, Kind: ObjectKindMetadata, Ordinal: uint64(1 + index)}
			if _, err := writer.ImportDeferredFilesystemRoot(origin, fmt.Sprintf("branch/b%d", index), catalog, root); err != nil {
				t.Fatal(err)
			}
		}
	})
	shared := func(graph *Store, how string) {
		t.Helper()
		var objects []Object
		for _, object := range graph.state.Objects {
			objects = append(objects, object)
		}
		if got := catalogsShared(t, how, objects); got != 6 {
			t.Fatalf("%s: %d objects of a catalog, want 6", how, got)
		}
	}
	if err := reader.Reload(); err != nil {
		t.Fatal(err)
	}
	shared(reader, "a reload")
	load := func(how string) {
		t.Helper()
		graphStates.mu.Lock()
		graphStates.entries = make(map[graphFileIdentity]*cachedGraphState)
		graphStates.objects = 0
		graphStates.mu.Unlock()
		graph, err := OpenExternallyCoordinated(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer graph.Close()
		shared(graph, how)
	}
	load("a load of the journal")
	withExternalTransaction(t, writer, func() {
		if err := writer.CheckpointExternallyCoordinated(); err != nil {
			t.Fatal(err)
		}
	})
	load("a load of the checkpoint")
}

// The index of imported objects a load rebuilds is sized before it is
// filled: growing it to the 500,000 objects of a family's imports took 70 MB.
func TestDeferredIndexRebuildIsSized(t *testing.T) {
	graph := &Store{state: newGraphState()}
	for index := 0; index < 5000; index++ {
		id := ObjectID{Snapshot: 1, Kind: ObjectKindMetadata, Ordinal: uint64(1 + index)}
		graph.state.Objects[id] = Object{ID: id, State: ObjectLive, Refs: 1, SourceCatalog: "catalog", SourceObject: ObjectID{Snapshot: 9, Kind: ObjectKindMetadata, Ordinal: uint64(1 + index)}}
	}
	id := ObjectID{Snapshot: 1, Kind: ObjectKindFile, Ordinal: 6000}
	graph.state.Objects[id] = Object{ID: id, State: ObjectLive, Refs: 1}
	graph.rebuildDeferredObjectsLocked()
	if len(graph.deferredObjects) != 5000 {
		t.Fatalf("the index holds %d objects, want 5000", len(graph.deferredObjects))
	}
	keys := make([]deferredKey, 0, len(graph.deferredObjects))
	for key := range graph.deferredObjects {
		keys = append(keys, key)
	}
	var index map[deferredKey]ObjectID
	sized := testing.AllocsPerRun(5, func() {
		// Kept, as the store keeps its index.
		index = make(map[deferredKey]ObjectID, len(keys))
		for _, key := range keys {
			index[key] = ObjectID{}
		}
	})
	if rebuilt := testing.AllocsPerRun(5, graph.rebuildDeferredObjectsLocked); rebuilt > sized {
		t.Fatalf("rebuilding the index took %v allocations, a sized index %v", rebuilt, sized)
	}
}

func TestExternallyCoordinatedCheckpointSwitchesGeneration(t *testing.T) {
	dir := t.TempDir()
	writer, err := OpenExternallyCoordinated(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	reader, err := OpenExternallyCoordinated(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	var origin SnapshotID
	withExternalTransaction(t, writer, func() {
		origin, err = writer.AllocateWorking()
		if err != nil {
			t.Fatal(err)
		}
	})
	if err := writer.CheckpointExternallyCoordinated(); err != nil {
		t.Fatal(err)
	}
	if writer.generation != 2 {
		t.Fatalf("checkpoint generation=%d, want 2", writer.generation)
	}
	if _, err := os.Stat(filepath.Join(dir, graphJournalName(1))); !os.IsNotExist(err) {
		t.Fatalf("retired generation journal survived: %v", err)
	}
	if err := reader.Reload(); err != nil {
		t.Fatal(err)
	}
	if reader.generation != 2 {
		t.Fatalf("reader generation=%d, want 2", reader.generation)
	}
	if _, ok := reader.Snapshot(origin); !ok {
		t.Fatalf("reader lost snapshot %d across generation switch", origin)
	}
	var next SnapshotID
	withExternalTransaction(t, reader, func() {
		next, err = reader.AllocateWorking()
		if err != nil {
			t.Fatal(err)
		}
	})
	if next != origin+1 {
		t.Fatalf("snapshot after generation switch=%d, want %d", next, origin+1)
	}
	if err := writer.Reload(); err != nil {
		t.Fatal(err)
	}
	if _, ok := writer.Snapshot(next); !ok {
		t.Fatalf("writer did not observe post-checkpoint snapshot %d", next)
	}
}

func TestExternalReaderSurvivesConcurrentAppendAndCompaction(t *testing.T) {
	dir := t.TempDir()
	writer, err := OpenExternallyCoordinated(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	reader, err := OpenExternallyCoordinated(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()

	const snapshots = 200
	done := make(chan struct{})
	errorsCh := make(chan error, 1)
	var wait sync.WaitGroup
	wait.Add(1)
	go func() {
		defer wait.Done()
		for {
			select {
			case <-done:
				return
			default:
			}
			if err := reader.Reload(); err != nil {
				select {
				case errorsCh <- err:
				default:
				}
				return
			}
			if err := reader.Verify(); err != nil {
				select {
				case errorsCh <- err:
				default:
				}
				return
			}
		}
	}()
	for index := 0; index < snapshots; index++ {
		withExternalTransaction(t, writer, func() {
			if _, err := writer.AllocateWorking(); err != nil {
				t.Fatal(err)
			}
			if index%7 == 6 {
				if err := writer.CheckpointExternallyCoordinated(); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
	close(done)
	wait.Wait()
	select {
	case err := <-errorsCh:
		t.Fatal(err)
	default:
	}
	if err := reader.Reload(); err != nil {
		t.Fatal(err)
	}
	if got := reader.Stats().Snapshots; got != snapshots {
		t.Fatalf("reader snapshots=%d, want %d", got, snapshots)
	}
}

func TestRootSharingAndZeroCountCascade(t *testing.T) {
	store := openTestStore(t)
	origin, err := store.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	page, err := store.CreateObject(origin, "build/page", ObjectKindPage, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	node, err := store.CreateObject(origin, "build/node", ObjectKindMemoryNode, []byte{1}, []Edge{{Slot: 7, Child: page}})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.DeletePin("build/page"); err != nil {
		t.Fatal(err)
	}
	if err := store.SetRoot("family@main/memory", node); err != nil {
		t.Fatal(err)
	}
	if err := store.SetRoot("family@child/memory", node); err != nil {
		t.Fatal(err)
	}
	if err := store.DeletePin("build/node"); err != nil {
		t.Fatal(err)
	}
	gotNode, _ := store.Object(node)
	gotPage, _ := store.Object(page)
	if gotNode.Refs != 2 || gotPage.Refs != 1 {
		t.Fatalf("shared refs: node=%d page=%d, want 2/1", gotNode.Refs, gotPage.Refs)
	}
	if err := store.DeleteRoot("family@main/memory"); err != nil {
		t.Fatal(err)
	}
	gotNode, _ = store.Object(node)
	if gotNode.Refs != 1 {
		t.Fatalf("node refs after first delete=%d, want 1", gotNode.Refs)
	}
	if err := store.DeleteRoot("family@child/memory"); err != nil {
		t.Fatal(err)
	}
	// The last reference's release collects what it held at once, down
	// through the page, rather than leaving both for Collect.
	if _, ok := store.Object(node); ok {
		t.Fatal("the node outlived its last reference")
	}
	if _, ok := store.Object(page); ok {
		t.Fatal("the page outlived the node that held it")
	}
	if err := store.SetPin("resurrect", node); err == nil {
		t.Fatal("retained a released object")
	}
	if count, err := store.Collect(8); err != nil || count != 0 {
		t.Fatalf("Collect()=(%d,%v), want nothing left", count, err)
	}
	if stats := store.Stats(); stats.Objects != 0 || stats.Roots != 0 {
		t.Fatalf("stats after collection=%+v", stats)
	}
}

func TestCheckpointAndTruncatedTailRecovery(t *testing.T) {
	dir := t.TempDir()
	store, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	origin, err := store.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	object, err := store.CreateObject(origin, "build/object", ObjectKindMetadata, []byte("stable"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetRoot("root", object); err != nil {
		t.Fatal(err)
	}
	if err := store.DeletePin("build/object"); err != nil {
		t.Fatal(err)
	}
	if err := store.Checkpoint(); err != nil {
		t.Fatal(err)
	}
	journal := store.journal.Name()
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	// A record its writer crashed appending: where the next goes.
	file, err := os.OpenFile(journal, os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	var length [4]byte
	binary.BigEndian.PutUint32(length[:], 100)
	if _, err := file.WriteAt(append(length[:], []byte("partial")...), int64(journalStart)); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if got, ok := store.Root("root"); !ok || got != object {
		t.Fatalf("root after recovery=(%+v,%t), want %+v", got, ok, object)
	}
	data, err := os.ReadFile(journal)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) != journalSpaceMin || !bytes.Equal(data[journalStart:], make([]byte, len(data)-journalStart)) {
		t.Fatalf("journal after recovery is %d bytes, its records not cleared", len(data))
	}
}

func TestCheckpointHeadPublicationBoundary(t *testing.T) {
	dir := t.TempDir()
	store, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	first, err := store.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Checkpoint(); err != nil {
		t.Fatal(err)
	}
	if store.generation != 2 {
		t.Fatalf("baseline generation=%d, want 2", store.generation)
	}
	checkpoint, err := encodeGraphCheckpoint(&store.state)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	baseline := readGraphTestFiles(t, dir)

	nextCheckpoint := checkpoint
	nextJournal := newJournal()
	nextHead, err := json.Marshal(graphHead{Version: formatVersion, Generation: 3})
	if err != nil {
		t.Fatal(err)
	}
	nextHead = append(nextHead, '\n')

	tests := []struct {
		name       string
		files      map[string][]byte
		remove     []string
		wantError  bool
		wantGen    uint64
		wantNextID SnapshotID
	}{
		{
			name:       "checkpoint prepared",
			files:      map[string][]byte{graphCheckpointName(3): nextCheckpoint},
			wantGen:    2,
			wantNextID: first + 1,
		},
		{
			name: "checkpoint and journal prepared",
			files: map[string][]byte{
				graphCheckpointName(3): nextCheckpoint,
				graphJournalName(3):    nextJournal,
			},
			wantGen:    2,
			wantNextID: first + 1,
		},
		{
			name: "head temp prepared",
			files: map[string][]byte{
				graphCheckpointName(3): nextCheckpoint,
				graphJournalName(3):    nextJournal,
				".graph-head-deadbeef": nextHead,
			},
			wantGen:    2,
			wantNextID: first + 1,
		},
		{
			name: "head published",
			files: map[string][]byte{
				graphCheckpointName(3): nextCheckpoint,
				graphJournalName(3):    nextJournal,
				headFileName:           nextHead,
			},
			wantGen:    3,
			wantNextID: first + 1,
		},
		{
			name: "old generation retired",
			files: map[string][]byte{
				graphCheckpointName(3): nextCheckpoint,
				graphJournalName(3):    nextJournal,
				headFileName:           nextHead,
			},
			remove:     []string{graphCheckpointName(2), graphJournalName(2)},
			wantGen:    3,
			wantNextID: first + 1,
		},
		{
			name: "published head missing checkpoint",
			files: map[string][]byte{
				graphJournalName(3): nextJournal,
				headFileName:        nextHead,
			},
			wantError: true,
		},
		{
			name: "published head missing journal",
			files: map[string][]byte{
				graphCheckpointName(3): nextCheckpoint,
				headFileName:           nextHead,
			},
			wantError: true,
		},
		{
			name: "published head truncated checkpoint",
			files: map[string][]byte{
				graphCheckpointName(3): nextCheckpoint[:len(nextCheckpoint)/2],
				graphJournalName(3):    nextJournal,
				headFileName:           nextHead,
			},
			wantError: true,
		},
		{
			name: "truncated published head",
			files: map[string][]byte{
				graphCheckpointName(3): nextCheckpoint,
				graphJournalName(3):    nextJournal,
				headFileName:           nextHead[:len(nextHead)/2],
			},
			wantError: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			caseDir := t.TempDir()
			writeGraphTestFiles(t, caseDir, baseline)
			writeGraphTestFiles(t, caseDir, test.files)
			for _, name := range test.remove {
				if err := os.Remove(filepath.Join(caseDir, name)); err != nil {
					t.Fatal(err)
				}
			}
			recovered, err := Open(caseDir)
			if test.wantError {
				if err == nil {
					recovered.Close()
					t.Fatal("Open accepted an incomplete published generation")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer recovered.Close()
			if recovered.generation != test.wantGen {
				t.Fatalf("generation=%d, want %d", recovered.generation, test.wantGen)
			}
			if _, ok := recovered.Snapshot(first); !ok {
				t.Fatalf("snapshot %d disappeared", first)
			}
			next, err := recovered.AllocateWorking()
			if err != nil {
				t.Fatal(err)
			}
			if next != test.wantNextID {
				t.Fatalf("next snapshot=%d, want %d", next, test.wantNextID)
			}
		})
	}
}

func TestSealIsConstantGraphMutation(t *testing.T) {
	store := openTestStore(t)
	origin, err := store.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 100; i++ {
		if _, err := store.CreateObject(origin, fmt.Sprintf("build/page-%d", i), ObjectKindPage, nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	before := store.Stats().Sequence
	if err := store.Seal(origin, SnapshotSealedLocal); err != nil {
		t.Fatal(err)
	}
	if after := store.Stats().Sequence; after != before+1 {
		t.Fatalf("seal journal records=%d, want 1", after-before)
	}
	if _, err := store.CreateObject(origin, "sealed", ObjectKindPage, nil, nil); err == nil {
		t.Fatal("created object in sealed origin")
	}
}

func TestSealAndBatchForkIsOneTransaction(t *testing.T) {
	store := openTestStore(t)
	origin, err := store.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	root := commitTestMemory(t, store, origin, "family/main/memory", 7)
	copies := make(map[string]string)
	for i := 0; i < 20; i++ {
		copies[fmt.Sprintf("family/child-%d/memory", i)] = "family/main/memory"
	}
	before := store.Stats().Sequence
	working, err := store.SealAndFork(origin, SnapshotSealedLocal, copies, 21)
	if err != nil {
		t.Fatal(err)
	}
	if len(working) != 21 || working[0] != origin+1 || working[20] != origin+21 {
		t.Fatalf("fresh working origins=%v", working)
	}
	if got := store.Stats().Sequence - before; got != 1 {
		t.Fatalf("batch seal/fork used %d journal records, want 1", got)
	}
	object, _ := store.Object(root)
	if object.Refs != 21 {
		t.Fatalf("shared root references=%d, want 21", object.Refs)
	}
}

func TestSealAndForkWithExternallyAllocatedOrigins(t *testing.T) {
	store := openTestStore(t)
	origin, err := store.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	root := commitTestMemory(t, store, origin, "family/main/memory", 7)
	before := store.Stats().Sequence
	working := []SnapshotID{1001, 1002}
	if err := store.SealAndForkWithOrigins(origin, SnapshotSealedVolatile, map[string]string{
		"family/child/memory": "family/main/memory",
	}, working); err != nil {
		t.Fatal(err)
	}
	if got := store.Stats().Sequence - before; got != 1 {
		t.Fatalf("external seal/fork used %d journal records, want 1", got)
	}
	for _, id := range working {
		snapshot, ok := store.Snapshot(id)
		if !ok || snapshot.State != SnapshotWorking {
			t.Fatalf("external working snapshot %d=(%+v,%t)", id, snapshot, ok)
		}
	}
	object, _ := store.Object(root)
	if object.Refs != 2 {
		t.Fatalf("shared root references=%d, want 2", object.Refs)
	}
	if next, err := store.AllocateWorking(); err != nil || next != 1003 {
		t.Fatalf("next local allocation=(%d,%v), want (1003,nil)", next, err)
	}
	if err := store.SealAndForkWithOrigins(working[0], SnapshotSealedVolatile, map[string]string{
		"family/duplicate/memory": "family/main/memory",
	}, []SnapshotID{working[1]}); err == nil {
		t.Fatal("accepted an already-present external working origin")
	}
}

func TestRetainRootsIsAtomicAndIdempotent(t *testing.T) {
	store := openTestStore(t)
	origin, err := store.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	first, err := store.CreateObject(origin, "build/first-root", ObjectKindMetadata, []byte("first"), nil)
	if err != nil {
		t.Fatal(err)
	}
	second, err := store.CreateObject(origin, "build/second-root", ObjectKindMetadata, []byte("second"), nil)
	if err != nil {
		t.Fatal(err)
	}
	before := store.Stats().Sequence
	bindings := map[string]ObjectID{
		"remote/operation-a/root-0": first,
		"remote/operation-a/root-1": first,
		"remote/operation-a/root-2": second,
	}
	if err := store.RetainRoots(bindings); err != nil {
		t.Fatal(err)
	}
	if err := store.DeletePins([]string{"build/first-root", "build/second-root"}); err != nil {
		t.Fatal(err)
	}
	if got := store.Stats().Sequence - before; got != 2 {
		t.Fatalf("RetainRoots plus construction-pin handoff used %d journal records, want 2", got)
	}
	firstObject, _ := store.Object(first)
	secondObject, _ := store.Object(second)
	if firstObject.Refs != 2 || secondObject.Refs != 1 {
		t.Fatalf("retained refs=(%d,%d), want (2,1)", firstObject.Refs, secondObject.Refs)
	}

	before = store.Stats().Sequence
	if err := store.RetainRoots(bindings); err != nil {
		t.Fatalf("idempotent replay: %v", err)
	}
	if got := store.Stats().Sequence; got != before {
		t.Fatalf("idempotent replay advanced sequence from %d to %d", before, got)
	}
	if err := store.RetainRoots(map[string]ObjectID{
		"remote/operation-a/root-0": second,
		"remote/operation-b/root-0": second,
	}); err == nil {
		t.Fatal("mismatched replay replaced an authoritative root")
	}
	if _, ok := store.Root("remote/operation-b/root-0"); ok {
		t.Fatal("failed batch left a partial root")
	}
	secondObject, _ = store.Object(second)
	if secondObject.Refs != 1 {
		t.Fatalf("failed batch changed second refs to %d", secondObject.Refs)
	}

	wrongRelease := map[string]ObjectID{
		"remote/operation-a/root-0": second,
		"remote/operation-a/root-1": first,
	}
	if err := store.ReleaseRetainedRoots(wrongRelease); err == nil {
		t.Fatal("mismatched release removed an authoritative root")
	}
	if got, ok := store.Root("remote/operation-a/root-1"); !ok || got != first {
		t.Fatalf("failed release changed sibling root=(%s,%t)", got, ok)
	}
	if err := store.ReleaseRetainedRoots(bindings); err != nil {
		t.Fatal(err)
	}
	if err := store.ReleaseRetainedRoots(bindings); err != nil {
		t.Fatalf("idempotent release: %v", err)
	}
	if collected, err := store.Collect(8); err != nil || collected != 2 {
		t.Fatalf("Collect()=(%d,%v), want (2,nil)", collected, err)
	}
}

func TestRetainRootsJournalPrefixRecovery(t *testing.T) {
	base := t.TempDir()
	store, err := Open(base)
	if err != nil {
		t.Fatal(err)
	}
	origin, err := store.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	object, err := store.CreateObject(origin, "build/crash-root", ObjectKindMetadata, []byte("stable"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetRoot("branch/source", object); err != nil {
		t.Fatal(err)
	}
	if err := store.DeletePin("build/crash-root"); err != nil {
		t.Fatal(err)
	}
	if err := store.Checkpoint(); err != nil {
		t.Fatal(err)
	}
	journalName := filepath.Base(store.journal.Name())
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	baseline := readGraphTestFiles(t, base)

	store, err = Open(base)
	if err != nil {
		t.Fatal(err)
	}
	binding := map[string]ObjectID{"remote/tx/root-0": object}
	if err := store.RetainRoots(binding); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	journal, err := os.ReadFile(filepath.Join(base, journalName))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(journal[journalStart:journalStart+journalFrameBytes], make([]byte, journalFrameBytes)) {
		t.Fatal("retain transaction did not append a journal record")
	}
	record := journal[journalStart : journalStart+journalFrameBytes+int(binary.BigEndian.Uint32(journal[journalStart:]))]
	// The journal's space past its records is zeros, so a prefix that lacks
	// only the record's trailing zeros leaves the whole record.
	whole := len(bytes.TrimRight(record, "\x00"))

	for prefix := 0; prefix <= len(record); prefix++ {
		dir := filepath.Join(t.TempDir(), fmt.Sprintf("prefix-%04d", prefix))
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		writeGraphTestFiles(t, dir, baseline)
		file, err := os.OpenFile(filepath.Join(dir, journalName), os.O_WRONLY, 0600)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := file.WriteAt(record[:prefix], int64(journalStart)); err != nil {
			file.Close()
			t.Fatal(err)
		}
		if err := file.Close(); err != nil {
			t.Fatal(err)
		}
		recovered, err := Open(dir)
		if err != nil {
			t.Fatalf("prefix %d/%d: %v", prefix, len(record), err)
		}
		root, retained := recovered.Root("remote/tx/root-0")
		gotObject, exists := recovered.Object(object)
		if !exists {
			recovered.Close()
			t.Fatalf("prefix %d removed baseline object", prefix)
		}
		complete := prefix >= whole
		if retained != complete || retained && root != object {
			recovered.Close()
			t.Fatalf("prefix %d retained=(%s,%t), complete=%t", prefix, root, retained, complete)
		}
		wantRefs := uint64(1)
		if complete {
			wantRefs = 2
		}
		if gotObject.Refs != wantRefs {
			recovered.Close()
			t.Fatalf("prefix %d refs=%d, want %d", prefix, gotObject.Refs, wantRefs)
		}
		if err := recovered.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func readGraphTestFiles(t *testing.T, dir string) map[string][]byte {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	files := make(map[string][]byte)
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		files[entry.Name()] = data
	}
	return files
}

func writeGraphTestFiles(t *testing.T, dir string, files map[string][]byte) {
	t.Helper()
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestReachableBulkObjectsUsesImmutableIdentity(t *testing.T) {
	store := openTestStore(t)
	origin, err := store.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	commitBulk := func(pin string, kind ObjectKind, length uint64) ObjectID {
		t.Helper()
		id, err := store.ReserveObject(origin, kind)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.CommitReservedObject(id, pin, length, nil, nil); err != nil {
			t.Fatal(err)
		}
		return id
	}
	shared := commitBulk("build/shared", ObjectKindFile, 4096)
	private := commitBulk("build/private", ObjectKindMemoryChunk, MemoryChunkBytes)
	root, err := store.CreateObject(origin, "build/root", ObjectKindMetadata, nil, []Edge{{Slot: 0, Child: shared}, {Slot: 1, Child: private}})
	if err != nil {
		t.Fatal(err)
	}
	objects, err := ReachableBulkObjects(store, []ObjectID{root, root})
	if err != nil {
		t.Fatal(err)
	}
	if len(objects) != 2 || objects[shared] != 4096 || objects[private] != MemoryChunkBytes {
		t.Fatalf("reachable bulk objects = %+v", objects)
	}
	missing := ObjectID{Snapshot: origin, Kind: ObjectKindMetadata, Ordinal: 9999}
	if _, err := ReachableBulkObjects(store, []ObjectID{missing}); err == nil {
		t.Fatal("missing reachable object was silently ignored")
	}
}

func testPageIdentity(sequence uint64) MemoryPageIdentity {
	return MemoryPageIdentity{LogicalAllocator: [16]byte{1}, LogicalSequence: sequence, VersionAllocator: [16]byte{2}, VersionSequence: sequence, References: 1}
}

// commitTestMemory maps one page, of a new chunk, at index of the memory tree
// named root, and returns the tree.
func commitTestMemory(t *testing.T, store *Store, origin SnapshotID, root string, index uint64) ObjectID {
	t.Helper()
	chunks, err := store.ReserveObjects(origin, []ObjectKind{ObjectKindMemoryChunk})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CommitMemoryTables(origin, []NewMemoryTable{{Root: root, Index: index &^ 0xff, Entries: []MemoryTableEntry{
		{Slot: uint8(index), Location: MemoryPageLocation{Chunk: chunks[0], Page: uint8(index)}, Identity: testPageIdentity(index)},
	}}}, chunks); err != nil {
		t.Fatal(err)
	}
	id, ok := store.Root(root)
	if !ok {
		t.Fatalf("root %q was not created", root)
	}
	return id
}

// legacyMemoryPageRecord encodes a Page object's record, from before tables.
func legacyMemoryPageRecord(offset uint32, identity MemoryPageIdentity) []byte {
	data := binary.BigEndian.AppendUint32(nil, offset)
	data = append(data, identity.LogicalAllocator[:]...)
	data = binary.BigEndian.AppendUint64(data, identity.LogicalSequence)
	data = append(data, identity.VersionAllocator[:]...)
	data = binary.BigEndian.AppendUint64(data, identity.VersionSequence)
	return binary.BigEndian.AppendUint64(data, identity.References)
}

func memoryEntriesByIndex(t *testing.T, store *Store, root string) map[uint64]MemoryPageEntry {
	t.Helper()
	id, ok := store.Root(root)
	if !ok {
		t.Fatalf("root %q is missing", root)
	}
	entries, err := store.MemoryPageEntries(id)
	if err != nil {
		t.Fatal(err)
	}
	byIndex := make(map[uint64]MemoryPageEntry, len(entries))
	for index, entry := range entries {
		if index != 0 && entry.Index <= entries[index-1].Index {
			t.Fatalf("entries of %q are out of order at %d", root, entry.Index)
		}
		byIndex[entry.Index] = entry
	}
	return byIndex
}

// Tables map pages into several trees in one transaction, which replays after
// a reopen; a table the same as a live one is shared; and nothing remains
// once the trees are gone.
func TestMemoryTablesMapPagesAndShareIdenticalOnes(t *testing.T) {
	directory := t.TempDir()
	store, err := Open(directory)
	if err != nil {
		t.Fatal(err)
	}
	origin, err := store.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	chunks, err := store.ReserveObjects(origin, []ObjectKind{ObjectKindMemoryChunk, ObjectKindMemoryChunk})
	if err != nil {
		t.Fatal(err)
	}
	dense := make([]MemoryTableEntry, PagesPerMemoryTable)
	for slot := range dense {
		dense[slot] = MemoryTableEntry{Slot: uint8(slot), Location: MemoryPageLocation{Chunk: chunks[0], Page: uint8(slot)}, Identity: testPageIdentity(uint64(slot))}
	}
	mixed := []MemoryTableEntry{
		{Slot: 3, Location: MemoryPageLocation{Chunk: chunks[1], Page: 9}, Identity: testPageIdentity(1000)},
		{Slot: 4, Location: MemoryPageLocation{Chunk: chunks[0], Page: 4}, Identity: testPageIdentity(4)},
	}
	before := store.Stats().Objects
	if err := store.CommitMemoryTables(origin, []NewMemoryTable{
		{Root: "memory/a", Index: 0x1234500, Entries: dense},
		{Root: "memory/b", Index: 0, Entries: mixed},
	}, chunks); err != nil {
		t.Fatal(err)
	}
	// Two chunks, two tables, and five nodes above each.
	if got := store.Stats().Objects - before; got != 2+2+2*(memoryTreeLevels-1) {
		t.Fatalf("mapping two tables created %d objects", got)
	}
	check := func(store *Store) {
		t.Helper()
		a := memoryEntriesByIndex(t, store, "memory/a")
		if len(a) != PagesPerMemoryTable {
			t.Fatalf("memory/a maps %d pages", len(a))
		}
		for _, entry := range dense {
			if got := a[0x1234500+uint64(entry.Slot)]; got.Location != entry.Location || got.Identity != entry.Identity {
				t.Fatalf("memory/a slot %d is %+v, want %+v", entry.Slot, got, entry)
			}
		}
		b := memoryEntriesByIndex(t, store, "memory/b")
		if len(b) != 2 || b[3].Location != mixed[0].Location || b[4].Identity != mixed[1].Identity {
			t.Fatalf("memory/b maps %+v", b)
		}
	}
	check(store)

	// The same pages elsewhere share the table; only the nodes above it are
	// new.
	before = store.Stats().Objects
	if err := store.CommitMemoryTables(origin, []NewMemoryTable{{Root: "memory/c", Index: 0x1234500, Entries: dense}}, nil); err != nil {
		t.Fatal(err)
	}
	if got := store.Stats().Objects - before; got != memoryTreeLevels-1 {
		t.Fatalf("mapping an existing table created %d objects, want only %d nodes", got, memoryTreeLevels-1)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = Open(directory)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	check(store)
	if pins := store.Inspect().Pins; len(pins) != 0 {
		t.Fatalf("pins %v remain", pins)
	}
	for _, name := range []string{"memory/a", "memory/b", "memory/c"} {
		if err := store.DeleteRoot(name); err != nil {
			t.Fatal(err)
		}
	}
	for store.Stats().Objects != 0 {
		collected, err := store.Collect(4096)
		if err != nil {
			t.Fatal(err)
		}
		if collected == 0 {
			t.Fatalf("GC stalled with stats %+v", store.Stats())
		}
	}
}

func TestCommitMemoryTablesRefusesBadTables(t *testing.T) {
	store := openTestStore(t)
	origin, err := store.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	chunks, err := store.ReserveObjects(origin, []ObjectKind{ObjectKindMemoryChunk})
	if err != nil {
		t.Fatal(err)
	}
	unreserved := chunks[0]
	unreserved.Ordinal += 100
	page := func(slot uint8, chunk ObjectID, identity MemoryPageIdentity) MemoryTableEntry {
		return MemoryTableEntry{Slot: slot, Location: MemoryPageLocation{Chunk: chunk, Page: slot}, Identity: identity}
	}
	good := page(1, chunks[0], testPageIdentity(1))
	for name, commit := range map[string]func() error{
		"an unreserved chunk": func() error {
			return store.CommitMemoryTables(origin, []NewMemoryTable{{Root: "memory/a", Entries: []MemoryTableEntry{page(1, unreserved, testPageIdentity(1))}}}, []ObjectID{unreserved})
		},
		"a chunk nothing holds": func() error {
			return store.CommitMemoryTables(origin, []NewMemoryTable{{Root: "memory/a", Entries: []MemoryTableEntry{good}}}, nil)
		},
		"an incomplete identity": func() error {
			return store.CommitMemoryTables(origin, []NewMemoryTable{{Root: "memory/a", Entries: []MemoryTableEntry{page(1, chunks[0], MemoryPageIdentity{})}}}, chunks)
		},
		"slots out of order": func() error {
			return store.CommitMemoryTables(origin, []NewMemoryTable{{Root: "memory/a", Entries: []MemoryTableEntry{page(2, chunks[0], testPageIdentity(2)), good}}}, chunks)
		},
		"an unaligned table": func() error {
			return store.CommitMemoryTables(origin, []NewMemoryTable{{Root: "memory/a", Index: 7, Entries: []MemoryTableEntry{good}}}, chunks)
		},
		"one table twice": func() error {
			return store.CommitMemoryTables(origin, []NewMemoryTable{{Root: "memory/a", Entries: []MemoryTableEntry{good}}, {Root: "memory/a", Entries: []MemoryTableEntry{good}}}, chunks)
		},
	} {
		if err := commit(); err == nil {
			t.Errorf("committed %s", name)
		}
	}
	if _, ok := store.Root("memory/a"); ok {
		t.Fatal("a refused commit created its root")
	}
}

// Holding pages finds those the graph has, in origins in the given states,
// and pins their chunks, which outlive every tree that held them until the
// pins go.
func TestHoldMemoryPagesFindsAndPinsWhatTheGraphHas(t *testing.T) {
	directory := t.TempDir()
	store, err := Open(directory)
	if err != nil {
		t.Fatal(err)
	}
	first, err := store.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	commitTestMemory(t, store, first, "first/memory", 4)
	held := testPageIdentity(4)
	chunk := memoryEntriesByIndex(t, store, "first/memory")[4].Location.Chunk
	if err := store.Seal(first, SnapshotSealedLocal); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	// The index is rebuilt from the tables.
	store, err = Open(directory)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	unknown := testPageIdentity(5)
	locations, pins, err := store.HoldMemoryPages("hold/volatile", []MemoryPageIdentity{held, unknown}, SnapshotSealedVolatile)
	if err != nil || len(pins) != 0 || !locations[0].Chunk.IsZero() || !locations[1].Chunk.IsZero() {
		t.Fatalf("looking only in volatile origins found %v, pinned %v (%v)", locations, pins, err)
	}
	locations, pins, err = store.HoldMemoryPages("hold/any", []MemoryPageIdentity{held, unknown})
	if err != nil {
		t.Fatal(err)
	}
	if want := (MemoryPageLocation{Chunk: chunk, Page: 4}); locations[0] != want || !locations[1].Chunk.IsZero() || len(pins) != 1 {
		t.Fatalf("found %v and pinned %v, want only %v", locations, pins, want)
	}
	if err := store.DeleteRoot("first/memory"); err != nil {
		t.Fatal(err)
	}
	for {
		collected, err := store.Collect(4096)
		if err != nil {
			t.Fatal(err)
		}
		if collected == 0 {
			break
		}
	}
	if _, ok := store.Object(chunk); !ok {
		t.Fatal("a held chunk was collected")
	}
	// A new tree may still refer to it, until the pins go.
	second, err := store.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CommitMemoryTables(second, []NewMemoryTable{{Root: "second/memory", Entries: []MemoryTableEntry{{Slot: 4, Location: locations[0], Identity: held}}}}, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.DeletePins(pins); err != nil {
		t.Fatal(err)
	}
	if got := memoryEntriesByIndex(t, store, "second/memory")[4]; got.Location != locations[0] {
		t.Fatalf("the second tree maps %+v", got)
	}
	// The page is no longer where no live table holds it.
	if err := store.DeleteRoot("second/memory"); err != nil {
		t.Fatal(err)
	}
	for store.Stats().Objects != 0 {
		collected, err := store.Collect(4096)
		if err != nil {
			t.Fatal(err)
		}
		if collected == 0 {
			t.Fatalf("GC stalled with stats %+v", store.Stats())
		}
	}
	if locations, _, err := store.HoldMemoryPages("hold/gone", []MemoryPageIdentity{held}); err != nil || !locations[0].Chunk.IsZero() {
		t.Fatalf("after collection the page is at %v (%v)", locations, err)
	}
}

// A clustered capture may not share pages whose reference authority moved to
// the shared ledger.
func TestHoldMemoryPagesFiltersSnapshotAuthorityState(t *testing.T) {
	store := openTestStore(t)
	origin, err := store.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	commitTestMemory(t, store, origin, "authority/memory", 7)
	identity := testPageIdentity(7)
	if err := store.Seal(origin, SnapshotSealedVolatile); err != nil {
		t.Fatal(err)
	}
	if locations, pins, err := store.HoldMemoryPages("hold/volatile", []MemoryPageIdentity{identity}, SnapshotSealedVolatile); err != nil || locations[0].Chunk.IsZero() {
		t.Fatalf("volatile lookup = (%v, %v)", locations, err)
	} else if err := store.DeletePins(pins); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkShared(origin); err != nil {
		t.Fatal(err)
	}
	if locations, _, err := store.HoldMemoryPages("hold/volatile-only", []MemoryPageIdentity{identity}, SnapshotWorking, SnapshotSealedVolatile); err != nil || !locations[0].Chunk.IsZero() {
		t.Fatalf("volatile-only lookup of a shared page = (%v, %v)", locations, err)
	}
	if locations, _, err := store.HoldMemoryPages("hold/shared", []MemoryPageIdentity{identity}, SnapshotShared); err != nil || locations[0].Chunk.IsZero() {
		t.Fatalf("shared lookup = (%v, %v)", locations, err)
	}
}

// sharedTestMemory returns the tables and chunks of the memory tree root of a
// store's origin 100, which maps pages 4 and 300, each in its own chunk: as
// another node's graph published them.
func sharedTestMemory(t *testing.T, root string) ([]Object, []Object) {
	t.Helper()
	provider := openTestStore(t)
	if err := provider.AdoptWorking(100); err != nil {
		t.Fatal(err)
	}
	commitTestMemory(t, provider, 100, root, 4)
	commitTestMemory(t, provider, 100, root, 300)
	if err := provider.Seal(100, SnapshotSealedVolatile); err != nil {
		t.Fatal(err)
	}
	objects, err := provider.SnapshotObjects(100)
	if err != nil {
		t.Fatal(err)
	}
	var tables, chunks []Object
	for _, object := range objects {
		switch object.ID.Kind {
		case ObjectKindMemoryTable:
			tables = append(tables, object)
		case ObjectKindMemoryChunk:
			chunks = append(chunks, object)
		}
	}
	if len(tables) != 2 || len(chunks) != 2 {
		t.Fatalf("the provider has %d tables and %d chunks", len(tables), len(chunks))
	}
	return tables, chunks
}

// A graph adopts another node's shared memory tables, and a capture shares
// them, or their pages, while its caller names their origin as reusable.
func TestAdoptSharedMemory(t *testing.T) {
	tables, chunks := sharedTestMemory(t, "provider/memory")
	directory := t.TempDir()
	store, err := Open(directory)
	if err != nil {
		t.Fatal(err)
	}
	pins, err := store.AdoptSharedMemory("capture/adopted/held", tables, chunks)
	if err != nil {
		t.Fatal(err)
	}
	if len(pins) != 2 {
		t.Fatalf("adoption pinned %v", pins)
	}
	// It is durable, and the graph it leaves is valid.
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if store, err = Open(directory); err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if snapshot, ok := store.Snapshot(100); !ok || snapshot.State != SnapshotShared {
		t.Fatalf("the adopted origin is %+v", snapshot)
	}
	first, second := testPageIdentity(4), testPageIdentity(300)
	if locations, held, err := store.HoldMemoryPagesReusing("hold/volatile", []MemoryPageIdentity{first}, MemoryReuse{States: []SnapshotState{SnapshotSealedVolatile}}); err != nil || !locations[0].Chunk.IsZero() || len(held) != 0 {
		t.Fatalf("pages of an origin not named were found: %v, %v", locations, err)
	}
	reuse := MemoryReuse{States: []SnapshotState{SnapshotSealedVolatile}, Origins: []SnapshotID{100}}
	locations, held, err := store.HoldMemoryPagesReusing("hold/adopted", []MemoryPageIdentity{first, second}, reuse)
	if err != nil || locations[0].Chunk.Snapshot != 100 || locations[1].Chunk.Snapshot != 100 {
		t.Fatalf("adopted pages are at %v (%v)", locations, err)
	}
	// A capture that did not change the first page's table shares it; one
	// page changed in the second's is a new table, sharing the other page.
	capture, err := store.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := store.ReserveObjects(capture, []ObjectKind{ObjectKindMemoryChunk})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CommitMemoryTablesReusing(capture, []NewMemoryTable{
		{Root: "capture/memory", Index: 0, Entries: []MemoryTableEntry{{Slot: 4, Location: locations[0], Identity: first}}},
		{Root: "capture/memory", Index: 256, Entries: []MemoryTableEntry{
			{Slot: 44, Location: locations[1], Identity: second},
			{Slot: 45, Location: MemoryPageLocation{Chunk: fresh[0], Page: 0}, Identity: testPageIdentity(301)},
		}},
	}, fresh, reuse); err != nil {
		t.Fatal(err)
	}
	if err := store.DeletePins(append(held, pins...)); err != nil {
		t.Fatal(err)
	}
	for {
		collected, err := store.Collect(4096)
		if err != nil {
			t.Fatal(err)
		}
		if collected == 0 {
			break
		}
	}
	entries := memoryEntriesByIndex(t, store, "capture/memory")
	if entries[4].Location != locations[0] || entries[300].Location != locations[1] || entries[301].Location.Chunk != fresh[0] {
		t.Fatalf("the capture maps %+v", entries)
	}
	var shared, own int
	objects, err := store.SnapshotObjects(100)
	if err != nil {
		t.Fatal(err)
	}
	for _, object := range objects {
		if object.ID.Kind == ObjectKindMemoryTable {
			shared++
		}
	}
	captured, err := store.SnapshotObjects(capture)
	if err != nil {
		t.Fatal(err)
	}
	for _, object := range captured {
		if object.ID.Kind == ObjectKindMemoryTable {
			own++
		}
	}
	// The unchanged table is the adopted one; the changed one's adopted
	// table is collected, but not its chunk, which the new table shares.
	if shared != 1 || own != 1 || len(objects) != 3 {
		t.Fatalf("origin 100 keeps %d objects, %d tables; the capture has %d tables", len(objects), shared, own)
	}
	if _, edges := store.OriginReferences(100); !edges {
		t.Fatal("the capture's edges into the adopted origin are not reported")
	}
	// Adopting again what the graph has pins it, and adds only what it lacks.
	again, err := store.AdoptSharedMemory("again/adopted/held", tables, chunks)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.DeletePins(again); err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteRoot("capture/memory"); err != nil {
		t.Fatal(err)
	}
	for store.Stats().Objects != 0 {
		collected, err := store.Collect(4096)
		if err != nil {
			t.Fatal(err)
		}
		if collected == 0 {
			t.Fatalf("GC stalled with stats %+v", store.Stats())
		}
	}
	if references, edges := store.OriginReferences(100); len(references) != 0 || edges {
		t.Fatalf("after collection the graph references %v of origin 100 (edges %v)", references, edges)
	}
}

func TestAdoptSharedMemoryRefusals(t *testing.T) {
	tables, chunks := sharedTestMemory(t, "provider/memory")
	store := openTestStore(t)
	if _, err := store.AdoptSharedMemory("adopted/held", tables, chunks[:1]); err == nil {
		t.Fatal("a table whose chunk was not given was adopted")
	}
	if err := store.AdoptWorking(100); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AdoptSharedMemory("adopted/held", tables, chunks); err == nil {
		t.Fatal("objects of an origin the graph holds as its own were adopted as shared")
	}
	if stats := store.Stats(); stats.Objects != 0 || stats.Pins != 0 {
		t.Fatalf("refused adoptions left %+v", stats)
	}
}

// Trees written before tables, a Page object per page, are read, and their
// pages shared with tables.
func TestLegacyMemoryPagesAreReadAndShared(t *testing.T) {
	store := openTestStore(t)
	origin, err := store.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	ids, err := store.ReserveObjects(origin, []ObjectKind{ObjectKindMemoryChunk, ObjectKindPage, ObjectKindPage})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CommitReservedObjects([]ReservedObject{
		{ID: ids[0], Pin: "legacy/chunk", BulkLength: MemoryChunkBytes},
		{ID: ids[1], Pin: "legacy/page-1", Data: legacyMemoryPageRecord(1*memoryPageBytes, testPageIdentity(1)), Children: []Edge{{Slot: 0, Child: ids[0]}}},
		{ID: ids[2], Pin: "legacy/page-2", Data: legacyMemoryPageRecord(2*memoryPageBytes, testPageIdentity(2)), Children: []Edge{{Slot: 0, Child: ids[0]}}},
	}); err != nil {
		t.Fatal(err)
	}
	node, err := store.CreateObject(origin, "legacy/node-0", ObjectKindMemoryNode, []byte{0}, []Edge{{Slot: 1, Child: ids[1]}, {Slot: 2, Child: ids[2]}})
	if err != nil {
		t.Fatal(err)
	}
	pins := []string{"legacy/chunk", "legacy/page-1", "legacy/page-2", "legacy/node-0"}
	for level := 1; level < memoryTreeLevels; level++ {
		pin := fmt.Sprintf("legacy/node-%d", level)
		if node, err = store.CreateObject(origin, pin, ObjectKindMemoryNode, []byte{byte(level)}, []Edge{{Slot: 0, Child: node}}); err != nil {
			t.Fatal(err)
		}
		pins = append(pins, pin)
	}
	if err := store.SetRoot("legacy/memory", node); err != nil {
		t.Fatal(err)
	}
	if err := store.DeletePins(pins); err != nil {
		t.Fatal(err)
	}
	entries := memoryEntriesByIndex(t, store, "legacy/memory")
	if len(entries) != 2 || entries[2].Location != (MemoryPageLocation{Chunk: ids[0], Page: 2}) || entries[1].Identity != testPageIdentity(1) {
		t.Fatalf("the legacy tree maps %+v", entries)
	}
	locations, holds, err := store.HoldMemoryPages("hold/legacy", []MemoryPageIdentity{testPageIdentity(2)})
	if err != nil || locations[0] != entries[2].Location {
		t.Fatalf("holding a legacy page found %v (%v)", locations, err)
	}
	if err := store.CommitMemoryTables(origin, []NewMemoryTable{{Root: "table/memory", Entries: []MemoryTableEntry{{Slot: 9, Location: locations[0], Identity: testPageIdentity(2)}}}}, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.DeletePins(holds); err != nil {
		t.Fatal(err)
	}
	if got := memoryEntriesByIndex(t, store, "table/memory")[9]; got.Location != locations[0] {
		t.Fatalf("the table maps %+v", got)
	}
}

func TestReservedBatchReferencesAndPinRelease(t *testing.T) {
	store := openTestStore(t)
	origin, err := store.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	ids, err := store.ReserveObjects(origin, []ObjectKind{ObjectKindMemoryChunk, ObjectKindPage})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CommitReservedObjects([]ReservedObject{
		{ID: ids[0], Pin: "build/chunk", BulkLength: MemoryChunkBytes},
		{ID: ids[1], Pin: "build/page", Data: legacyMemoryPageRecord(0, testPageIdentity(0)), Children: []Edge{{Slot: 0, Child: ids[0]}}},
	}); err != nil {
		t.Fatal(err)
	}
	chunk, _ := store.Object(ids[0])
	if chunk.Refs != 2 {
		t.Fatalf("chunk refs=%d, want construction pin plus page edge", chunk.Refs)
	}
	if err := store.DeletePins([]string{"build/chunk", "build/page"}); err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		if _, ok := store.Object(id); ok {
			t.Fatalf("object %s outlived its pins", id)
		}
	}
	if collected, err := store.Collect(16); err != nil || collected != 0 {
		t.Fatalf("Collect()=(%d,%v), want nothing left", collected, err)
	}
}

func TestCloneRootsIsAtomicAndReferenceCounted(t *testing.T) {
	store, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	origin, err := store.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	object, err := store.CreateObject(origin, "construction/root", ObjectKindMetadata, []byte("root"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetRoot("memory/source/0", object); err != nil {
		t.Fatal(err)
	}
	if err := store.DeletePin("construction/root"); err != nil {
		t.Fatal(err)
	}
	if err := store.CloneRoots(map[string]string{
		"memory/child-a/0": "memory/source/0",
		"memory/child-b/0": "memory/source/0",
	}); err != nil {
		t.Fatal(err)
	}
	got, ok := store.Object(object)
	if !ok || got.Refs != 3 {
		t.Fatalf("shared object=(%+v,%t), want three root references", got, ok)
	}
	if err := store.CloneRoots(map[string]string{
		"memory/child-c/0": "memory/source/0",
		"memory/child-a/0": "memory/source/0",
	}); err == nil {
		t.Fatal("CloneRoots replaced an existing destination")
	}
	if _, ok := store.Root("memory/child-c/0"); ok {
		t.Fatal("failed CloneRoots left a partial destination")
	}
	got, _ = store.Object(object)
	if got.Refs != 3 {
		t.Fatalf("failed CloneRoots changed refs to %d", got.Refs)
	}
	if err := store.ReleaseRoots([]string{"memory/child-a/0", "memory/missing/0"}); err != nil {
		t.Fatal(err)
	}
	if err := store.ReleaseRoots([]string{"memory/child-a/0"}); err != nil {
		t.Fatalf("idempotent ReleaseRoots: %v", err)
	}
	got, _ = store.Object(object)
	if got.Refs != 2 {
		t.Fatalf("ReleaseRoots left refs=%d, want 2", got.Refs)
	}
}

// A lookup searches a node in place, and finds the entry decoding the node
// and positioning the key in it would.
func TestBTreeNodeSearchAgreesWithDecoding(t *testing.T) {
	keys := [][]byte{[]byte("b"), []byte("d"), []byte("dd"), []byte("f")}
	children := make([]ObjectID, len(keys))
	for index := range children {
		children[index] = ObjectID{Snapshot: 1, Kind: ObjectKindInode, Ordinal: uint64(index + 1)}
	}
	for _, leaf := range []bool{true, false} {
		data, edges, err := encodeBTreeNode(bTreeNode{leaf: leaf, keys: keys, children: children})
		if err != nil {
			t.Fatal(err)
		}
		object := Object{ID: ObjectID{Snapshot: 1, Kind: ObjectKindDirectoryNode, Ordinal: 9}, Data: data, Children: edges}
		node, err := decodeBTreeNode(object, ObjectKindDirectoryNode)
		if err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{"a", "b", "c", "d", "da", "dd", "de", "f", "g"} {
			index := bTreePosition(node.keys, []byte(key))
			gotLeaf, entry, child, err := searchBTreeNode(object, ObjectKindDirectoryNode, []byte(key))
			if err != nil {
				t.Fatal(err)
			}
			if gotLeaf != leaf || !bytes.Equal(entry, node.keys[index]) || child != node.children[index] {
				t.Errorf("searching %q in a node of %q (leaf %t) found %q, %v, leaf %t, want %q, %v", key, keys, leaf, entry, child, gotLeaf, node.keys[index], node.children[index])
			}
		}
	}
}

func TestPersistentBTreeSplitsAndHardlinks(t *testing.T) {
	store := openTestStore(t)
	origin, err := store.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	values := make(map[string]ObjectID)
	for i := 0; i < 200; i++ {
		name := fmt.Sprintf("entry-%04d", i)
		pin := "build/" + name
		inode, err := store.CreateObject(origin, pin, ObjectKindInode, []byte(name), nil)
		if err != nil {
			t.Fatal(err)
		}
		values[name] = inode
		if _, err := store.BTreeSet(origin, "branch/main/directory", ObjectKindDirectoryNode, []byte(name), inode); err != nil {
			t.Fatal(err)
		}
		if err := store.DeletePin(pin); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Collect(4096); err != nil {
			t.Fatal(err)
		}
	}
	root, ok := store.Root("branch/main/directory")
	if !ok {
		t.Fatal("directory root is absent")
	}
	for name, want := range values {
		got, ok, err := store.BTreeLookup(root, ObjectKindDirectoryNode, []byte(name))
		if err != nil || !ok || got != want {
			t.Fatalf("lookup %q=(%+v,%t,%v), want %+v", name, got, ok, err, want)
		}
	}
	linked := values["entry-0007"]
	if _, err := store.BTreeSet(origin, "branch/main/directory", ObjectKindDirectoryNode, []byte("second-link"), linked); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Collect(4096); err != nil {
		t.Fatal(err)
	}
	root, _ = store.Root("branch/main/directory")
	if got, ok, err := store.BTreeLookup(root, ObjectKindDirectoryNode, []byte("second-link")); err != nil || !ok || got != linked {
		t.Fatalf("hardlink lookup=(%+v,%t,%v), want %+v", got, ok, err, linked)
	}
	if err := store.DeleteRoot("branch/main/directory"); err != nil {
		t.Fatal(err)
	}
	for store.Stats().Objects != 0 {
		count, err := store.Collect(4096)
		if err != nil {
			t.Fatal(err)
		}
		if count == 0 {
			t.Fatalf("GC stalled with stats %+v", store.Stats())
		}
	}
}

// bTreeShapeForTest returns the depths of the shallowest and deepest leaves of
// the tree at root, and its entries' keys, in order.
func bTreeShapeForTest(t *testing.T, objectFor func(ObjectID) (Object, bool), root ObjectID, kind ObjectKind) (int, int, [][]byte) {
	t.Helper()
	shallowest, deepest := 0, 0
	var keys [][]byte
	var visit func(ObjectID, int)
	visit = func(id ObjectID, depth int) {
		object, ok := objectFor(id)
		if !ok {
			t.Fatalf("B-tree node %s is missing", id.key())
		}
		node, err := decodeBTreeNode(object, kind)
		if err != nil {
			t.Fatal(err)
		}
		if !node.leaf {
			for _, child := range node.children {
				visit(child, depth+1)
			}
			return
		}
		if shallowest == 0 || depth < shallowest {
			shallowest = depth
		}
		deepest = max(deepest, depth)
		keys = append(keys, node.keys...)
	}
	visit(root, 1)
	return shallowest, deepest, keys
}

// appendBTreeEntries appends count entries, of increasing keys from first, to
// the tree at root, batch at a time, as files made one after another add
// their inodes, and returns the tree's root.
func appendBTreeEntries(t *testing.T, builder *bTreeBuilder, root ObjectID, first, count, batch int, value ObjectID) ObjectID {
	t.Helper()
	for key := first; key < first+count; key += batch {
		var edits []bTreeEdit
		for k := key; k < min(key+batch, first+count); k++ {
			edits = append(edits, bTreeEdit{key: InodeKey(uint64(k)), value: value})
		}
		var err error
		if root, err = builder.apply(root, edits); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// A B-tree that gains entries a few at a time keeps every leaf at one depth,
// that of a full tree of its entries. Older releases replaced each inner node
// left with one child by that child, and splits of the root then drove its
// leaves' depths apart: a container's builds made its inode tree 68 deep, and
// its lookups failed.
func TestBTreesStayBalanced(t *testing.T) {
	store := openTestStore(t)
	origin, err := store.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	value, err := store.CreateObject(origin, "build/value", ObjectKindInode, []byte("value"), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, batch := range []int{1, 2, 3, 64} {
		for _, balanced := range []bool{false, true} {
			mutation, err := newGraphMutation(store, origin)
			if err != nil {
				t.Fatal(err)
			}
			builder := &bTreeBuilder{mutation: mutation, kind: ObjectKindInodeNode, balanced: balanced}
			root := appendBTreeEntries(t, builder, ObjectID{}, 1, 3000, batch, value)
			shallowest, deepest, keys := bTreeShapeForTest(t, mutation.object, root, ObjectKindInodeNode)
			if len(keys) != 3000 {
				t.Fatalf("batch %d: the tree has %d entries, want 3000", batch, len(keys))
			}
			if !balanced {
				t.Logf("batch %d, unbalanced as older releases made it: leaves %d to %d deep", batch, shallowest, deepest)
				continue
			}
			// 3000 entries fill 97 leaves, under 4 inner nodes and a root.
			if shallowest != deepest || deepest > 3 {
				t.Errorf("batch %d: leaves %d to %d deep, want all at most 3", batch, shallowest, deepest)
			}
		}
	}
}

// A balanced builder rebuilds a tree that an older release left unbalanced,
// with the edits it applies, when it finds it deeper than any balanced tree.
func TestBTreeApplyRebuildsAnUnbalancedTree(t *testing.T) {
	store := openTestStore(t)
	origin, err := store.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	value, err := store.CreateObject(origin, "build/value", ObjectKindInode, []byte("value"), nil)
	if err != nil {
		t.Fatal(err)
	}
	other, err := store.CreateObject(origin, "build/other", ObjectKindInode, []byte("other"), nil)
	if err != nil {
		t.Fatal(err)
	}
	mutation, err := newGraphMutation(store, origin)
	if err != nil {
		t.Fatal(err)
	}
	// A tree as older releases left a growing one: each inner node holds the
	// tree so far and a leaf of the next keys.
	builder := &bTreeBuilder{mutation: mutation, kind: ObjectKindInodeNode}
	root, err := builder.makeNode(bTreeNode{leaf: true, keys: [][]byte{InodeKey(0)}, children: []ObjectID{value}})
	if err != nil {
		t.Fatal(err)
	}
	for key := uint64(1); key < 40; key++ {
		leaf, err := builder.makeNode(bTreeNode{leaf: true, keys: [][]byte{InodeKey(key)}, children: []ObjectID{value}})
		if err != nil {
			t.Fatal(err)
		}
		if root, err = builder.makeNode(bTreeNode{keys: [][]byte{InodeKey(0), InodeKey(key)}, children: []ObjectID{root, leaf}}); err != nil {
			t.Fatal(err)
		}
	}
	if _, deepest, _ := bTreeShapeForTest(t, mutation.object, root, ObjectKindInodeNode); deepest != 40 {
		t.Fatalf("the unbalanced tree is %d deep, want 40", deepest)
	}
	builder.balanced = true
	root, err = builder.apply(root, []bTreeEdit{
		{key: InodeKey(3), delete: true},
		{key: InodeKey(7), value: other},
		{key: InodeKey(50), value: other},
	})
	if err != nil {
		t.Fatal(err)
	}
	shallowest, deepest, keys := bTreeShapeForTest(t, mutation.object, root, ObjectKindInodeNode)
	if shallowest != deepest || deepest != 2 {
		t.Errorf("the rebuilt tree's leaves are %d to %d deep, want all 2", shallowest, deepest)
	}
	var want [][]byte
	for key := uint64(0); key < 40; key++ {
		if key != 3 {
			want = append(want, InodeKey(key))
		}
	}
	want = append(want, InodeKey(50))
	if !slices.EqualFunc(keys, want, bytes.Equal) {
		t.Errorf("the rebuilt tree has keys %x, want %x", keys, want)
	}
	if got, ok, err := bTreeLookupMutation(mutation, root, ObjectKindInodeNode, InodeKey(7)); err != nil || !ok || got != other {
		t.Errorf("key 7 = %s, %t, %v; want %s", got.key(), ok, err, other.key())
	}
}

// copyGraphForTest copies the graph in directory to a new directory, which it
// returns: opening the copy replays its journal, where reopening directory
// would find the state that closing it kept.
func copyGraphForTest(t *testing.T, directory string) string {
	t.Helper()
	copied := t.TempDir()
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		data, err := os.ReadFile(filepath.Join(directory, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(copied, entry.Name()), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	return copied
}

// A journal's filesystem mutations replay as they were made: those of older
// releases, whose trees were unbalanced, as such, and later ones balanced, so
// that a store opens to the roots it committed.
func TestFilesystemJournalReplaysUnbalancedMutations(t *testing.T) {
	dir := t.TempDir()
	store, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	origin, err := store.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	const name = "branch/main/filesystem"
	apply := func(balanced bool, operations []FilesystemOperation) {
		t.Helper()
		store.mu.Lock()
		defer store.mu.Unlock()
		mutation, root, err := buildFilesystemMutationStore(store, origin, name, operations, nil, balanced)
		if err != nil {
			t.Fatal(err)
		}
		journal := filesystemJournalMutation{Origin: origin, RootName: name, Operations: operations, Result: root, Balanced: balanced}
		if err := store.commitLockedPrepared([]journalOp{{ApplyFilesystem: &journal}}, nil, func(state *graphState) error {
			_, err := installGraphMutation(state, mutation, name, root, nil)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	// inodeDepths returns the depths of the inode tree's shallowest and
	// deepest leaves.
	inodeDepths := func(s *Store) [2]int {
		t.Helper()
		rootID, ok := s.Root(name)
		if !ok {
			t.Fatal("the filesystem has no root")
		}
		root, err := decodeFilesystemRoot(s.state.Objects[rootID])
		if err != nil {
			t.Fatal(err)
		}
		shallowest, deepest, _ := bTreeShapeForTest(t, func(id ObjectID) (Object, bool) {
			object, ok := s.state.Objects[id]
			return object, ok
		}, root.inodes, ObjectKindInodeNode)
		return [2]int{shallowest, deepest}
	}
	// Files made one at a time, as an older release recorded them.
	for number := uint64(1); number <= 1500; number++ {
		inode := InodeRecord{Number: number, Type: "regular", Mode: 0644, Nlink: 1}
		apply(false, []FilesystemOperation{{PutInode: &inode}})
	}
	unbalanced := inodeDepths(store)
	if unbalanced[0] == unbalanced[1] {
		t.Fatalf("the older mutations made a tree whose leaves are all %d deep, as a balanced one's are", unbalanced[0])
	}
	committed, _ := store.Root(name)
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	dir = copyGraphForTest(t, dir)
	store, err = Open(dir)
	if err != nil {
		t.Fatalf("reopening the store of older mutations: %v", err)
	}
	if root, _ := store.Root(name); root != committed || inodeDepths(store) != unbalanced {
		t.Fatalf("the older mutations replayed to root %s, leaves %v deep; want %s, %v", root.key(), inodeDepths(store), committed.key(), unbalanced)
	}
	// Later files, balanced.
	for number := uint64(1501); number <= 1600; number++ {
		inode := InodeRecord{Number: number, Type: "regular", Mode: 0644, Nlink: 1}
		apply(true, []FilesystemOperation{{PutInode: &inode}})
	}
	committed, _ = store.Root(name)
	depths := inodeDepths(store)
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = Open(copyGraphForTest(t, dir))
	if err != nil {
		t.Fatalf("reopening the store of both: %v", err)
	}
	defer store.Close()
	if root, _ := store.Root(name); root != committed || inodeDepths(store) != depths {
		t.Fatalf("both replayed to root %s, leaves %v deep; want %s, %v", root.key(), inodeDepths(store), committed.key(), depths)
	}
}

// FilesystemLastInode finds the highest inode number of a tree of one leaf
// and of one of several levels, and none of a filesystem without inodes.
func TestFilesystemLastInode(t *testing.T) {
	store := openTestStore(t)
	origin, err := store.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	const name = "branch/main/filesystem"
	apply := func(operations []FilesystemOperation) ObjectID {
		t.Helper()
		root, err := store.ApplyFilesystem(origin, name, operations)
		if err != nil {
			t.Fatal(err)
		}
		return root
	}
	put := func(numbers ...uint64) ObjectID {
		t.Helper()
		operations := make([]FilesystemOperation, 0, len(numbers))
		for _, number := range numbers {
			inode := InodeRecord{Number: number, Type: "regular", Mode: 0644, Nlink: 1}
			operations = append(operations, FilesystemOperation{PutInode: &inode})
		}
		return apply(operations)
	}
	expect := func(root ObjectID, want uint64, wantOK bool) {
		t.Helper()
		if got, ok, err := store.FilesystemLastInode(root); err != nil || got != want || ok != wantOK {
			t.Fatalf("FilesystemLastInode = %d, %t, %v; want %d, %t", got, ok, err, want, wantOK)
		}
	}
	expect(put(1, 7, 3), 7, true)
	many := make([]uint64, 0, 4*bTreeMaxEntries)
	for number := uint64(8); len(many) < cap(many); number += 3 {
		many = append(many, number)
	}
	// More inodes than a leaf holds make a tree of several levels.
	expect(put(many...), many[len(many)-1], true)
	// A transaction leaves no filesystem empty: the last inode left is the
	// first.
	operations := make([]FilesystemOperation, 0, len(many)+2)
	for _, number := range append([]uint64{3, 7}, many...) {
		operations = append(operations, FilesystemOperation{DeleteInode: number})
	}
	expect(apply(operations), 1, true)
}

func TestFilesystemAtomicMetadataAndDeletion(t *testing.T) {
	store := openTestStore(t)
	origin, err := store.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	file, err := store.CreateObject(origin, "build/file", ObjectKindFile, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	rootInode := InodeRecord{Number: 1, Type: "directory", Mode: 0755, Nlink: 2}
	regular := InodeRecord{Number: 2, Type: "regular", Mode: 0640, UID: 1000, GID: 1000, Nlink: 2, Size: 7, File: file, Xattrs: map[string][]byte{"user.test": []byte("value")}}
	root, err := store.ApplyFilesystem(origin, "branch/main/filesystem", []FilesystemOperation{
		{PutInode: &rootInode},
		{PutInode: &regular},
		{PutEntry: &DirectoryEntryRecord{Parent: 1, Name: "first", Inode: 2}},
		{PutEntry: &DirectoryEntryRecord{Parent: 1, Name: "second", Inode: 2}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.DeletePin("build/file"); err != nil {
		t.Fatal(err)
	}
	if got, ok, err := store.FilesystemInode(root, 2); err != nil || !ok || got.File != file || string(got.Xattrs["user.test"]) != "value" {
		t.Fatalf("inode=(%+v,%t,%v)", got, ok, err)
	}
	if got, err := store.FilesystemBulkBytes(root); err != nil || got != 7 {
		t.Fatalf("FilesystemBulkBytes=%d, %v; want 7, nil", got, err)
	}
	entries, err := store.FilesystemDirectory(root, 1)
	if err != nil || len(entries) != 2 || entries[0].Name != "first" || entries[1].Name != "second" {
		t.Fatalf("directory=(%+v,%v)", entries, err)
	}
	root, err = store.ApplyFilesystem(origin, "branch/main/filesystem", []FilesystemOperation{
		{DeleteEntry: &DirectoryEntryRecord{Parent: 1, Name: "first"}},
		{DeleteEntry: &DirectoryEntryRecord{Parent: 1, Name: "second"}},
		{DeleteInode: 2},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := store.FilesystemLookup(root, 1, "first"); err != nil || ok {
		t.Fatalf("deleted entry lookup=(%t,%v), want (false,nil)", ok, err)
	}
	if _, ok, err := store.FilesystemInode(root, 2); err != nil || ok {
		t.Fatalf("deleted inode lookup=(%t,%v), want (false,nil)", ok, err)
	}
	if got, err := store.FilesystemBulkBytes(root); err != nil || got != 0 {
		t.Fatalf("FilesystemBulkBytes after delete=%d, %v; want 0, nil", got, err)
	}
	if _, err := store.Collect(10000); err != nil {
		t.Fatal(err)
	}
	if err := store.Verify(); err != nil {
		t.Fatal(err)
	}
}

func TestFilesystemBulkBytesTracksInodesNotDirectoryEntries(t *testing.T) {
	store := openTestStore(t)
	origin, err := store.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	file1, err := store.CreateObject(origin, "build/file-1", ObjectKindFile, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	file2, err := store.CreateObject(origin, "build/file-2", ObjectKindFile, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	rootInode := InodeRecord{Number: 1, Type: "directory", Mode: 0755, Nlink: 2}
	first := InodeRecord{Number: 2, Type: "regular", Mode: 0644, Nlink: 2, Size: 100, File: file1}
	root, err := store.ApplyFilesystem(origin, "branch/main/filesystem", []FilesystemOperation{
		{PutInode: &rootInode}, {PutInode: &first},
		{PutEntry: &DirectoryEntryRecord{Parent: 1, Name: "one", Inode: 2}},
		{PutEntry: &DirectoryEntryRecord{Parent: 1, Name: "hardlink", Inode: 2}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := store.FilesystemBulkBytes(root); err != nil || got != 100 {
		t.Fatalf("hard-linked aggregate=%d, %v; want 100, nil", got, err)
	}
	first.Size = 40
	second := InodeRecord{Number: 3, Type: "regular", Mode: 0644, Nlink: 1, Size: 25, File: file2}
	root, err = store.ApplyFilesystem(origin, "branch/main/filesystem", []FilesystemOperation{
		{PutInode: &first}, {PutInode: &second},
		{DeleteEntry: &DirectoryEntryRecord{Parent: 1, Name: "one"}},
		{PutEntry: &DirectoryEntryRecord{Parent: 1, Name: "two", Inode: 3}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := store.FilesystemBulkBytes(root); err != nil || got != 65 {
		t.Fatalf("updated aggregate=%d, %v; want 65, nil", got, err)
	}
	forked := "branch/peer/filesystem"
	if err := store.CloneRoots(map[string]string{forked: "branch/main/filesystem"}); err != nil {
		t.Fatal(err)
	}
	peerRoot, ok := store.Root(forked)
	if !ok {
		t.Fatal("forked filesystem root is missing")
	}
	if got, err := store.FilesystemBulkBytes(peerRoot); err != nil || got != 65 {
		t.Fatalf("forked aggregate=%d, %v; want 65, nil", got, err)
	}
}

func TestFilesystemLargeBatchCopiesEachTreePathOnce(t *testing.T) {
	dir := t.TempDir()
	store, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	origin, err := store.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	const files = 512
	rootInode := InodeRecord{Number: 1, Type: "directory", Mode: 0755, Nlink: 2}
	operations := []FilesystemOperation{{PutInode: &rootInode}}
	for index := 0; index < files; index++ {
		inode := InodeRecord{Number: uint64(index + 2), Type: "regular", Mode: 0644, Nlink: 1}
		entry := DirectoryEntryRecord{Parent: 1, Name: fmt.Sprintf("file-%04d", index), Inode: inode.Number}
		operations = append(operations, FilesystemOperation{PutInode: &inode}, FilesystemOperation{PutEntry: &entry})
	}
	root, err := store.ApplyFilesystem(origin, "branch/main/filesystem", operations)
	if err != nil {
		t.Fatal(err)
	}
	if entries, err := store.FilesystemDirectory(root, 1); err != nil || len(entries) != files {
		t.Fatalf("directory entries=%d err=%v, want %d", len(entries), err, files)
	}
	// One inode value and one directory-entry value per file dominate this
	// graph. A generous linear bound catches accidental per-operation path-copy
	// chains without depending on exact B-tree packing.
	if objects := store.Stats().Objects; objects > 3*files {
		t.Fatalf("batched filesystem created %d live objects for %d files", objects, files)
	}
	if err := store.Verify(); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	replayed, ok := store.Root("branch/main/filesystem")
	if !ok || replayed != root {
		t.Fatalf("replayed root=(%s,%t), want %s", replayed, ok, root)
	}
	if entry, ok, err := store.FilesystemLookup(replayed, 1, "file-0511"); err != nil || !ok || entry.Inode != 513 {
		t.Fatalf("replayed lookup=(%+v,%t,%v)", entry, ok, err)
	}
}

// TestFilesystemCopiesTakeReferences applies random filesystem transactions,
// some to a tree other roots share, and checks every object's references
// after each: a copy of a node a transaction replaces takes the node's
// references to the children it keeps if the node goes, and retains them
// anew if it stays.
func TestFilesystemCopiesTakeReferences(t *testing.T) {
	dir := t.TempDir()
	store, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	origin, err := store.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	const rootName = "branch/main/filesystem"
	random := rand.New(rand.NewSource(7))
	// The model: each directory's entries, and where each file is.
	type location struct {
		parent uint64
		name   string
	}
	directories := map[uint64]map[string]uint64{1: {}}
	directoryNumbers := []uint64{1}
	files := map[uint64]location{}
	next := uint64(2)
	operations := []FilesystemOperation{{PutInode: &InodeRecord{Number: 1, Type: "directory", Mode: 0755, Nlink: 2}}}
	for index := 0; index < 8; index++ {
		inode := InodeRecord{Number: next, Type: "directory", Mode: 0755, Nlink: 2}
		entry := DirectoryEntryRecord{Parent: 1, Name: fmt.Sprintf("d%d", index), Inode: next}
		operations = append(operations, FilesystemOperation{PutInode: &inode}, FilesystemOperation{PutEntry: &entry})
		directories[next] = map[string]uint64{}
		directories[1][entry.Name] = next
		directoryNumbers = append(directoryNumbers, next)
		next++
	}
	root, err := store.ApplyFilesystem(origin, rootName, operations)
	if err != nil {
		t.Fatal(err)
	}
	check := func(step int, root ObjectID) {
		t.Helper()
		for parent, entries := range directories {
			listed, err := store.FilesystemDirectory(root, parent)
			if err != nil {
				t.Fatalf("step %d: listing %d: %v", step, parent, err)
			}
			if len(listed) != len(entries) {
				t.Fatalf("step %d: directory %d lists %d entries, want %d", step, parent, len(listed), len(entries))
			}
			for _, entry := range listed {
				if entries[entry.Name] != entry.Inode {
					t.Fatalf("step %d: directory %d lists %q as %d, want %d", step, parent, entry.Name, entry.Inode, entries[entry.Name])
				}
			}
		}
	}
	var copies []string
	for step := 0; step < 300; step++ {
		switch choice := random.Intn(10); {
		case choice == 0:
			// Another root shares the tree: the copies the next transaction
			// makes replace nodes that stay.
			name := fmt.Sprintf("branch/copy-%d/filesystem", step)
			if err := store.SetRoot(name, root); err != nil {
				t.Fatalf("step %d: %v", step, err)
			}
			copies = append(copies, name)
		case choice == 1 && len(copies) != 0:
			index := random.Intn(len(copies))
			if err := store.DeleteRoot(copies[index]); err != nil {
				t.Fatalf("step %d: %v", step, err)
			}
			copies = append(copies[:index], copies[index+1:]...)
			if _, err := store.Collect(1 << 20); err != nil {
				t.Fatalf("step %d: %v", step, err)
			}
		default:
			operations = operations[:0]
			touched := map[uint64]bool{}
			numbers := make([]uint64, 0, len(files))
			for number := range files {
				numbers = append(numbers, number)
			}
			sort.Slice(numbers, func(i, j int) bool { return numbers[i] < numbers[j] })
			for count := 1 + random.Intn(160); count > 0; count-- {
				// A file is changed once a transaction at most.
				number := uint64(0)
				if len(numbers) != 0 {
					number = numbers[random.Intn(len(numbers))]
				}
				switch kind := random.Intn(10); {
				case kind < 6 || number == 0:
					parent := directoryNumbers[random.Intn(len(directoryNumbers))]
					inode := InodeRecord{Number: next, Type: "regular", Mode: 0644, Nlink: 1}
					entry := DirectoryEntryRecord{Parent: parent, Name: fmt.Sprintf("f%06d", next), Inode: next}
					operations = append(operations, FilesystemOperation{PutInode: &inode}, FilesystemOperation{PutEntry: &entry})
					directories[parent][entry.Name] = next
					files[next] = location{parent, entry.Name}
					touched[next] = true
					next++
				case kind < 8:
					if touched[number] {
						continue
					}
					at := files[number]
					operations = append(operations,
						FilesystemOperation{DeleteEntry: &DirectoryEntryRecord{Parent: at.parent, Name: at.name}},
						FilesystemOperation{DeleteInode: number})
					delete(directories[at.parent], at.name)
					delete(files, number)
					touched[number] = true
				case kind < 9:
					if touched[number] {
						continue
					}
					inode := InodeRecord{Number: number, Type: "regular", Mode: uint32(0600 + random.Intn(0100)), Nlink: 1}
					operations = append(operations, FilesystemOperation{PutInode: &inode})
					touched[number] = true
				default:
					if touched[number] {
						continue
					}
					at := files[number]
					parent := directoryNumbers[random.Intn(len(directoryNumbers))]
					if parent == at.parent {
						continue
					}
					entry := DirectoryEntryRecord{Parent: parent, Name: at.name, Inode: number}
					operations = append(operations,
						FilesystemOperation{DeleteEntry: &DirectoryEntryRecord{Parent: at.parent, Name: at.name}},
						FilesystemOperation{PutEntry: &entry})
					delete(directories[at.parent], at.name)
					directories[parent][at.name] = number
					files[number] = location{parent, at.name}
					touched[number] = true
				}
			}
			if len(operations) == 0 {
				continue
			}
			if root, err = store.ApplyFilesystem(origin, rootName, operations); err != nil {
				t.Fatalf("step %d: %v", step, err)
			}
		}
		// A reference miscounted stays so: checking every few steps finds it.
		if step%5 == 0 {
			if err := store.Verify(); err != nil {
				t.Fatalf("step %d: %v", step, err)
			}
		}
		if step%25 == 0 {
			check(step, root)
		}
	}
	if err := store.Verify(); err != nil {
		t.Fatal(err)
	}
	check(-1, root)
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	ExpireGraphStates(-1)
	if store, err = Open(dir); err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if replayed, ok := store.Root(rootName); !ok || replayed != root {
		t.Fatalf("replayed root=(%s,%t), want %s", replayed, ok, root)
	}
	if err := store.Verify(); err != nil {
		t.Fatal(err)
	}
	check(-2, root)
}

func TestLocalDataStoreReserveInstallCloneAndReclaim(t *testing.T) {
	dir := t.TempDir()
	graph, err := Open(filepath.Join(dir, "graph"))
	if err != nil {
		t.Fatal(err)
	}
	defer graph.Close()
	data, err := OpenLocalDataStore(filepath.Join(dir, "objects"))
	if err != nil {
		t.Fatal(err)
	}
	origin, err := graph.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	source, err := graph.ReserveObject(origin, ObjectKindFile)
	if err != nil {
		t.Fatal(err)
	}
	contents := bytes.Repeat([]byte("snapshot-data"), 4096)
	if err := data.Install(source, bytes.NewReader(contents), int64(len(contents))); err != nil {
		t.Fatal(err)
	}
	if err := graph.CommitReservedObject(source, "build/source", uint64(len(contents)), nil, nil); err != nil {
		t.Fatal(err)
	}
	clone, err := graph.ReserveObject(origin, ObjectKindFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := data.Clone(source, clone, true); err != nil {
		t.Fatal(err)
	}
	if err := graph.CommitReservedObject(clone, "build/clone", uint64(len(contents)), nil, nil); err != nil {
		t.Fatal(err)
	}
	clonePath, err := data.objectPath(clone)
	if err != nil {
		t.Fatal(err)
	}
	cloneFile, err := os.OpenFile(clonePath, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cloneFile.WriteAt([]byte("private"), 0); err != nil {
		t.Fatal(err)
	}
	cloneFile.Close()
	sourceFile, err := data.Open(source, int64(len(contents)))
	if err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len("snapshot-data"))
	if _, err := sourceFile.Read(got); err != nil {
		t.Fatal(err)
	}
	sourceFile.Close()
	if !bytes.Equal(got, []byte("snapshot-data")) {
		t.Fatalf("clone write changed source to %q", got)
	}
	if err := graph.DeletePin("build/source"); err != nil {
		t.Fatal(err)
	}
	if err := graph.DeletePin("build/clone"); err != nil {
		t.Fatal(err)
	}
	if _, err := graph.Collect(16); err != nil {
		t.Fatal(err)
	}
	removed, quarantined, err := data.ReclaimUnreferenced(graph)
	if err != nil || removed != 2 || quarantined != 0 {
		t.Fatalf("reclaim=(%d,%d,%v), want (2,0,nil)", removed, quarantined, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "objects", "files", snapshotKey(origin))); !os.IsNotExist(err) {
		t.Fatalf("empty snapshot data directory survived reclaim: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "objects", "files")); !os.IsNotExist(err) {
		t.Fatalf("empty object-kind directory survived reclaim: %v", err)
	}
}

func TestLocalDataStoreReclaimWaitsForGraphCommit(t *testing.T) {
	directory := t.TempDir()
	graph, err := Open(filepath.Join(directory, "graph"))
	if err != nil {
		t.Fatal(err)
	}
	defer graph.Close()
	data, err := OpenLocalDataStore(filepath.Join(directory, "objects"))
	if err != nil {
		t.Fatal(err)
	}
	defer data.Close()
	collector, err := OpenLocalDataStore(filepath.Join(directory, "objects"))
	if err != nil {
		t.Fatal(err)
	}
	defer collector.Close()
	origin, err := graph.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	id, err := graph.ReserveObject(origin, ObjectKindMemoryChunk)
	if err != nil {
		t.Fatal(err)
	}

	installed := make(chan struct{})
	commit := make(chan struct{})
	mutationDone := make(chan error, 1)
	go func() {
		mutationDone <- data.WithGraphMutation(func() error {
			if err := data.Install(id, strings.NewReader("data"), 4); err != nil {
				return err
			}
			close(installed)
			<-commit
			return graph.CommitReservedObject(id, "build/object", 4, nil, nil)
		})
	}()
	<-installed

	reclaimDone := make(chan error, 1)
	go func() {
		_, _, err := collector.ReclaimUnreferenced(graph)
		reclaimDone <- err
	}()
	select {
	case err := <-reclaimDone:
		t.Fatalf("reclamation crossed an uncommitted graph mutation: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(commit)
	if err := <-mutationDone; err != nil {
		t.Fatal(err)
	}
	if err := <-reclaimDone; err != nil {
		t.Fatal(err)
	}
	file, err := data.Open(id, 4)
	if err != nil {
		t.Fatalf("committed bulk object was reclaimed: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}

// A store's graph mutations hold its lock together: one that ends leaves it
// held for those still under way, whose objects another process's sweep, as
// collector's is, must not remove. Once the first to end released it for
// all, a Sentry fetching chunks at once lost those it was installing.
func TestLocalDataStoreReclaimWaitsForEveryGraphMutation(t *testing.T) {
	directory := t.TempDir()
	graph, err := Open(filepath.Join(directory, "graph"))
	if err != nil {
		t.Fatal(err)
	}
	defer graph.Close()
	data, err := OpenLocalDataStore(filepath.Join(directory, "objects"))
	if err != nil {
		t.Fatal(err)
	}
	defer data.Close()
	collector, err := OpenLocalDataStore(filepath.Join(directory, "objects"))
	if err != nil {
		t.Fatal(err)
	}
	defer collector.Close()
	origin, err := graph.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	id, err := graph.ReserveObject(origin, ObjectKindMemoryChunk)
	if err != nil {
		t.Fatal(err)
	}

	firstIn, firstOut := make(chan struct{}), make(chan struct{})
	first := make(chan error, 1)
	go func() {
		first <- data.WithGraphMutation(func() error {
			close(firstIn)
			<-firstOut
			return nil
		})
	}()
	<-firstIn
	installed, commit := make(chan struct{}), make(chan struct{})
	second := make(chan error, 1)
	go func() {
		second <- data.WithGraphMutation(func() error {
			if err := data.Install(id, strings.NewReader("data"), 4); err != nil {
				return err
			}
			close(installed)
			<-commit
			return graph.CommitReservedObject(id, "build/object", 4, nil, nil)
		})
	}()
	<-installed
	close(firstOut)
	if err := <-first; err != nil {
		t.Fatal(err)
	}

	reclaimDone := make(chan error, 1)
	go func() {
		_, _, err := collector.ReclaimUnreferenced(graph)
		reclaimDone <- err
	}()
	select {
	case err := <-reclaimDone:
		t.Fatalf("reclamation crossed a graph mutation still under way once another ended: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(commit)
	if err := <-second; err != nil {
		t.Fatal(err)
	}
	if err := <-reclaimDone; err != nil {
		t.Fatal(err)
	}
	file, err := data.Open(id, 4)
	if err != nil {
		t.Fatalf("the object a mutation installed was reclaimed: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestLocalDataStoreConcurrentReclaimIsIdempotent(t *testing.T) {
	dir := t.TempDir()
	graph, err := Open(filepath.Join(dir, "graph"))
	if err != nil {
		t.Fatal(err)
	}
	defer graph.Close()
	data, err := OpenLocalDataStore(filepath.Join(dir, "objects"))
	if err != nil {
		t.Fatal(err)
	}
	origin, err := graph.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	const objects = 128
	for i := 0; i < objects; i++ {
		id, err := graph.ReserveObject(origin, ObjectKindMemoryChunk)
		if err != nil {
			t.Fatal(err)
		}
		if err := data.Install(id, bytes.NewReader([]byte{byte(i)}), 1); err != nil {
			t.Fatal(err)
		}
		pin := fmt.Sprintf("concurrent/%d", i)
		if err := graph.CommitReservedObject(id, pin, 1, nil, nil); err != nil {
			t.Fatal(err)
		}
		if err := graph.DeletePin(pin); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := graph.Collect(objects); err != nil {
		t.Fatal(err)
	}
	var wait sync.WaitGroup
	errorsByWorker := make(chan error, 8)
	removedByWorker := make(chan int, 8)
	for i := 0; i < 8; i++ {
		wait.Add(1)
		go func() {
			defer wait.Done()
			removed, quarantined, err := data.ReclaimUnreferenced(graph)
			if err == nil && quarantined != 0 {
				err = fmt.Errorf("quarantined %d known objects", quarantined)
			}
			removedByWorker <- removed
			errorsByWorker <- err
		}()
	}
	wait.Wait()
	close(errorsByWorker)
	close(removedByWorker)
	for err := range errorsByWorker {
		if err != nil {
			t.Fatal(err)
		}
	}
	removed := 0
	for count := range removedByWorker {
		removed += count
	}
	if removed != objects {
		t.Fatalf("concurrent reclaim removed %d objects, want %d", removed, objects)
	}
}

// Deleting a root collects what it alone held in the same transaction, as far
// as a collection transaction goes, and leaves the rest to Collect.
func TestDeletingARootCollectsWhatItHeldWithinABound(t *testing.T) {
	store := openTestStore(t)
	origin, err := store.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	const children = maxCollectObjectsPerTransaction + 10
	edges := make([]Edge, 0, children)
	for i := 0; i < children; i++ {
		id, err := store.CreateObject(origin, fmt.Sprintf("build/child-%d", i), ObjectKindMetadata, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		edges = append(edges, Edge{Slot: uint16(i), Child: id})
	}
	node, err := store.CreateObject(origin, "build/node", ObjectKindMetadata, nil, edges)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < children; i++ {
		if err := store.DeletePin(fmt.Sprintf("build/child-%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.SetRoot("root", node); err != nil {
		t.Fatal(err)
	}
	if err := store.DeletePin("build/node"); err != nil {
		t.Fatal(err)
	}
	if stats := store.Stats(); stats.Objects != children+1 || stats.Reclaiming != 0 {
		t.Fatalf("stats while rooted=%+v", stats)
	}
	if err := store.DeleteRoot("root"); err != nil {
		t.Fatal(err)
	}
	// The node first, then its children breadth first, to the bound.
	left := children + 1 - maxCollectObjectsPerTransaction
	if stats := store.Stats(); stats.Objects != left || stats.Reclaiming != left {
		t.Fatalf("stats after the delete=%+v, want %d objects left reclaiming", stats, left)
	}
	if got, err := store.Collect(4096); err != nil || got != left {
		t.Fatalf("Collect(4096)=(%d,%v), want (%d,nil)", got, err, left)
	}
	if stats := store.Stats(); stats.Objects != 0 {
		t.Fatalf("stats after collection=%+v", stats)
	}
}

// A checkpoint is due once the journal has grown past both the minimum and
// the checkpoint it would replace, as reopening the graph also knows.
func TestCheckpointDueWaitsForTheJournalToOutgrowTheCheckpoint(t *testing.T) {
	dir := t.TempDir()
	store, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	origin, err := store.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	next := 0
	create := func() {
		if _, err := store.CreateObject(origin, fmt.Sprintf("due/%d", next), ObjectKindMetadata, nil, nil); err != nil {
			t.Fatal(err)
		}
		next++
	}
	for i := 0; i < 64; i++ {
		create()
	}
	if err := store.Checkpoint(); err != nil {
		t.Fatal(err)
	}
	checkpoint := store.checkpointBytes
	for store.JournalBytes() < checkpoint {
		if store.CheckpointDue(1) {
			t.Fatalf("checkpoint due with a %d-byte journal and a %d-byte checkpoint", store.JournalBytes(), checkpoint)
		}
		create()
	}
	if !store.CheckpointDue(1) {
		t.Fatalf("checkpoint not due with a %d-byte journal and a %d-byte checkpoint", store.JournalBytes(), checkpoint)
	}
	if store.CheckpointDue(store.JournalBytes() + 1) {
		t.Fatal("checkpoint due below its minimum")
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if reopened.checkpointBytes != checkpoint || !reopened.CheckpointDue(1) {
		t.Fatalf("reopened graph has a %d-byte checkpoint, due %t; want %d, due", reopened.checkpointBytes, reopened.CheckpointDue(1), checkpoint)
	}
}

// A checkpoint is also due, before the journal outgrows it and whatever the
// minimum, once the graph has shrunk to under half of what the checkpoint
// holds, as after a large removal; reopening the graph knows what its
// checkpoint holds.
func TestCheckpointDueOnceTheGraphHasShrunk(t *testing.T) {
	dir := t.TempDir()
	store, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	origin, err := store.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	var pins []string
	for i := 0; i < 64; i++ {
		pin := fmt.Sprintf("shrink/%d", i)
		if _, err := store.CreateObject(origin, pin, ObjectKindMetadata, bytes.Repeat([]byte{1}, 256), nil); err != nil {
			t.Fatal(err)
		}
		pins = append(pins, pin)
	}
	if err := store.Checkpoint(); err != nil {
		t.Fatal(err)
	}
	if err := store.DeletePins(pins[:31]); err != nil {
		t.Fatal(err)
	}
	for {
		collected, err := store.Collect(4096)
		if err != nil {
			t.Fatal(err)
		}
		if collected == 0 {
			break
		}
	}
	if store.CheckpointDue(1) {
		t.Fatal("checkpoint due with more than half the graph left")
	}
	if err := store.DeletePins(pins[31:33]); err != nil {
		t.Fatal(err)
	}
	for {
		collected, err := store.Collect(4096)
		if err != nil {
			t.Fatal(err)
		}
		if collected == 0 {
			break
		}
	}
	if store.JournalBytes() >= store.checkpointBytes {
		t.Fatalf("the journal of %d bytes outgrew the %d-byte checkpoint", store.JournalBytes(), store.checkpointBytes)
	}
	if !store.CheckpointDue(1) {
		t.Fatal("checkpoint not due with half the graph removed")
	}
	if !store.CheckpointDue(store.JournalBytes() + 1) {
		t.Fatal("a shrunk graph's checkpoint waits for its journal to reach a minimum")
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if !reopened.CheckpointDue(1) {
		t.Fatal("the reopened graph does not know it has shrunk")
	}
	if err := reopened.Checkpoint(); err != nil {
		t.Fatal(err)
	}
	if reopened.CheckpointDue(1) {
		t.Fatal("checkpoint still due after one was taken")
	}
}

// Collect collects up to its limit in one call, in transactions bounded by
// the objects they delete and the reference counts they update.
func TestCollectCommitsBoundedTransactions(t *testing.T) {
	store := openTestStore(t)
	origin, err := store.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	// Three nodes of four children each. Releasing retained roots leaves the
	// nodes for Collect, where deleting a root or pin would collect them.
	retained := make(map[string]ObjectID)
	for i := 0; i < 3; i++ {
		edges := make([]Edge, 0, 4)
		for j := 0; j < 4; j++ {
			pin := fmt.Sprintf("batch/%d/%d", i, j)
			id, err := store.CreateObject(origin, pin, ObjectKindMetadata, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			edges = append(edges, Edge{Slot: uint16(j), Child: id})
		}
		pin := fmt.Sprintf("batch/%d", i)
		id, err := store.CreateObject(origin, pin, ObjectKindMetadata, nil, edges)
		if err != nil {
			t.Fatal(err)
		}
		for j := 0; j < 4; j++ {
			if err := store.DeletePin(fmt.Sprintf("batch/%d/%d", i, j)); err != nil {
				t.Fatal(err)
			}
		}
		if err := store.SetRoot(pin, id); err != nil {
			t.Fatal(err)
		}
		if err := store.DeletePin(pin); err != nil {
			t.Fatal(err)
		}
		retained[pin] = id
	}
	if err := store.ReleaseRetainedRoots(retained); err != nil {
		t.Fatal(err)
	}
	if stats := store.Stats(); stats.Objects != 15 || stats.Reclaiming != 3 {
		t.Fatalf("stats after the release=%+v, want 15 objects, 3 reclaiming", stats)
	}
	// A limit is honoured across transactions.
	sequence := store.Stats().Sequence
	if got, err := store.collect(2, 4096, 4); err != nil || got != 2 {
		t.Fatalf("collect(2)=(%d,%v), want (2,nil)", got, err)
	}
	if stats := store.Stats(); stats.Sequence != sequence+2 {
		t.Fatalf("collect(2) committed %d transactions, want 2", stats.Sequence-sequence)
	}
	// The call carries on from where the last one stopped: the last node,
	// whose four counts fill a transaction, then all twelve children, which
	// update none.
	sequence = store.Stats().Sequence
	if got, err := store.collect(4096, 4096, 4); err != nil || got != 13 {
		t.Fatalf("collect(4096)=(%d,%v), want (13,nil)", got, err)
	}
	if stats := store.Stats(); stats.Objects != 0 || stats.Sequence != sequence+2 {
		t.Fatalf("stats after collection=%+v, want no objects after 2 transactions from %d", stats, sequence)
	}
}

// Collect carries on from where its last call stopped, and still finds what
// was released since before it reports that nothing is left.
func TestCollectFindsWhatWasReleasedSinceItsLastCall(t *testing.T) {
	store := openTestStore(t)
	origin, err := store.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	retain := func(first, count int) map[string]ObjectID {
		retained := make(map[string]ObjectID, count)
		for i := first; i < first+count; i++ {
			pin := fmt.Sprintf("later/%d", i)
			id, err := store.CreateObject(origin, pin, ObjectKindMetadata, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := store.SetRoot(pin, id); err != nil {
				t.Fatal(err)
			}
			if err := store.DeletePin(pin); err != nil {
				t.Fatal(err)
			}
			retained[pin] = id
		}
		return retained
	}
	early, late := retain(0, 5), retain(5, 1)
	if err := store.ReleaseRetainedRoots(early); err != nil {
		t.Fatal(err)
	}
	if got, err := store.Collect(2); err != nil || got != 2 {
		t.Fatalf("Collect(2)=(%d,%v), want (2,nil)", got, err)
	}
	if err := store.ReleaseRetainedRoots(late); err != nil {
		t.Fatal(err)
	}
	total := 0
	for {
		got, err := store.Collect(4096)
		if err != nil {
			t.Fatal(err)
		}
		if got == 0 {
			break
		}
		total += got
	}
	if stats := store.Stats(); total != 4 || stats.Objects != 0 {
		t.Fatalf("Collect until zero collected %d, left %+v; want 4, nothing left", total, stats)
	}
}

// Collect is not capped at one transaction's worth per call.
func TestCollectTakesMoreThanOneTransactionPerCall(t *testing.T) {
	store := openTestStore(t)
	origin, err := store.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	const objects = 10
	retained := make(map[string]ObjectID, objects)
	for i := 0; i < objects; i++ {
		pin := fmt.Sprintf("batch/%d", i)
		id, err := store.CreateObject(origin, pin, ObjectKindMetadata, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.SetRoot(pin, id); err != nil {
			t.Fatal(err)
		}
		if err := store.DeletePin(pin); err != nil {
			t.Fatal(err)
		}
		retained[pin] = id
	}
	if err := store.ReleaseRetainedRoots(retained); err != nil {
		t.Fatal(err)
	}
	sequence := store.Stats().Sequence
	if got, err := store.collect(4096, 4, 4096); err != nil || got != objects {
		t.Fatalf("collect(4096)=(%d,%v), want (%d,nil)", got, err, objects)
	}
	if stats := store.Stats(); stats.Objects != 0 || stats.Sequence != sequence+3 {
		t.Fatalf("stats after collection=%+v, want no objects after 3 transactions from %d", stats, sequence)
	}
}

// Install leaves a hole for each zero page of an object, which still reads
// back whole.
func TestLocalDataStoreInstallLeavesZeroPagesAsHoles(t *testing.T) {
	dir := t.TempDir()
	graph, err := Open(filepath.Join(dir, "graph"))
	if err != nil {
		t.Fatal(err)
	}
	defer graph.Close()
	data, err := OpenLocalDataStore(filepath.Join(dir, "objects"))
	if err != nil {
		t.Fatal(err)
	}
	origin, err := graph.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	ids, err := graph.ReserveObjects(origin, []ObjectKind{ObjectKindMemoryChunk, ObjectKindMemoryChunk})
	if err != nil {
		t.Fatal(err)
	}
	// Two pages with data among 64 zero ones, and a partial zero page at the
	// end.
	contents := make([]byte, 64*sparsePageSize+100)
	copy(contents[5*sparsePageSize:], bytes.Repeat([]byte("x"), sparsePageSize))
	copy(contents[40*sparsePageSize+17:], "middle")
	if err := data.Install(ids[0], bytes.NewReader(contents), int64(len(contents))); err != nil {
		t.Fatal(err)
	}
	file, err := data.Open(ids[0], int64(len(contents)))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	got, err := io.ReadAll(file)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, contents) {
		t.Fatal("installed object does not read back as written")
	}
	info, err := file.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if allocated := info.Sys().(*syscall.Stat_t).Blocks * 512; allocated >= int64(len(contents))/2 {
		t.Fatalf("object of %d bytes has %d allocated, want its zero pages left as holes", len(contents), allocated)
	}
	if err := data.Install(ids[1], bytes.NewReader(contents[:10]), int64(len(contents))); err == nil {
		t.Fatal("Install of a short source succeeded")
	}
}

func TestLocalDataStoreInstallCrashBoundaries(t *testing.T) {
	dir := t.TempDir()
	graph, err := Open(filepath.Join(dir, "graph"))
	if err != nil {
		t.Fatal(err)
	}
	defer graph.Close()
	data, err := OpenLocalDataStore(filepath.Join(dir, "objects"))
	if err != nil {
		t.Fatal(err)
	}

	origin, err := graph.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	ids, err := graph.ReserveObjects(origin, []ObjectKind{ObjectKindFile, ObjectKindFile})
	if err != nil {
		t.Fatal(err)
	}
	committed, abandoned := ids[0], ids[1]
	contents := bytes.Repeat([]byte("complete immutable bytes"), 1024)
	if err := data.Install(committed, bytes.NewReader(contents), int64(len(contents))); err != nil {
		t.Fatal(err)
	}
	if err := graph.CommitReservedObject(committed, "build/committed", uint64(len(contents)), nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := data.Install(abandoned, bytes.NewReader(contents), int64(len(contents))); err != nil {
		t.Fatal(err)
	}

	// A crash before link(2) can leave only a hidden temporary. It is never
	// authoritative, even if its byte length happens to be complete.
	abandonedPath, err := data.objectPath(abandoned)
	if err != nil {
		t.Fatal(err)
	}
	temporary := filepath.Join(filepath.Dir(abandonedPath), ".object-crash-boundary")
	if err := os.WriteFile(temporary, contents[:17], 0600); err != nil {
		t.Fatal(err)
	}
	committedPath, err := data.objectPath(committed)
	if err != nil {
		t.Fatal(err)
	}
	for _, directory := range []string{filepath.Dir(committedPath), filepath.Dir(abandonedPath)} {
		if err := os.WriteFile(filepath.Join(directory, ".foreign"), []byte("unknown"), 0600); err != nil {
			t.Fatal(err)
		}
	}

	if err := data.VerifyReferenced(graph); err != nil {
		t.Fatalf("complete committed object failed validation: %v", err)
	}
	removed, quarantined, err := data.ReclaimUnreferenced(graph)
	if err != nil || removed != 2 || quarantined != 2 {
		t.Fatalf("reclaim crash residue=(%d,%d,%v), want (2,2,nil)", removed, quarantined, err)
	}
	if _, err := os.Stat(abandonedPath); !os.IsNotExist(err) {
		t.Fatalf("uncommitted published bytes survived: %v", err)
	}
	if _, err := os.Stat(temporary); !os.IsNotExist(err) {
		t.Fatalf("unpublished temporary survived: %v", err)
	}
	quarantine, err := os.ReadDir(filepath.Join(dir, "objects", "quarantine"))
	if err != nil || len(quarantine) != 2 {
		t.Fatalf("quarantine entries=%d err=%v, want 2", len(quarantine), err)
	}
	if err := os.Truncate(committedPath, int64(len(contents)-1)); err != nil {
		t.Fatal(err)
	}
	if err := data.VerifyReferenced(graph); err == nil {
		t.Fatal("truncated referenced object passed validation")
	}
}

func TestLocalDataStoreReplaceDeferredIsAtomic(t *testing.T) {
	dir := t.TempDir()
	data, err := OpenLocalDataStore(filepath.Join(dir, "objects"))
	if err != nil {
		t.Fatal(err)
	}
	id := ObjectID{Snapshot: 1, Kind: ObjectKindFile, Ordinal: 1}
	old := []byte("previous-complete-object")
	if err := data.InstallDeferred(id, bytes.NewReader(old), int64(len(old))); err != nil {
		t.Fatal(err)
	}
	// An interrupted replacement cannot expose its prefix as a complete cache
	// object or destroy the previous complete object.
	if err := data.ReplaceDeferred(id, bytes.NewReader([]byte("short")), 100); err == nil {
		t.Fatal("short replacement unexpectedly succeeded")
	}
	file, err := data.Open(id, int64(len(old)))
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(file)
	file.Close()
	if err != nil || !bytes.Equal(got, old) {
		t.Fatalf("object changed after interrupted replacement: %q, %v", got, err)
	}

	replacement := bytes.Repeat([]byte("complete"), 4096)
	if err := data.ReplaceDeferred(id, bytes.NewReader(replacement), int64(len(replacement))); err != nil {
		t.Fatal(err)
	}
	file, err = data.Open(id, int64(len(replacement)))
	if err != nil {
		t.Fatal(err)
	}
	got, err = io.ReadAll(file)
	file.Close()
	if err != nil || !bytes.Equal(got, replacement) {
		t.Fatalf("replacement bytes=%d err=%v", len(got), err)
	}
}

// ReplaceDeferred, by a store's path or a descriptor of its directory, leaves
// a hole for each page of zeros, as Install does: a remote source sends a
// sparse file's holes as zeros.
func TestLocalDataStoreReplaceDeferredLeavesZeroPagesAsHoles(t *testing.T) {
	for _, descriptor := range []bool{false, true} {
		root := filepath.Join(t.TempDir(), "objects")
		data, err := OpenLocalDataStore(root)
		if err != nil {
			t.Fatal(err)
		}
		if descriptor {
			data.Close()
			directory, err := os.Open(root)
			if err != nil {
				t.Fatal(err)
			}
			if data, err = OpenLocalDataStoreFD(directory); err != nil {
				t.Fatal(err)
			}
			directory.Close()
		}
		// Two pages with data among 1024 zero ones, and a partial zero page at
		// the end.
		contents := make([]byte, 1024*sparsePageSize+100)
		copy(contents[5*sparsePageSize:], bytes.Repeat([]byte("x"), sparsePageSize))
		copy(contents[700*sparsePageSize+17:], "middle")
		id := ObjectID{Snapshot: 1, Kind: ObjectKindFile, Ordinal: 1}
		if err := data.ReplaceDeferred(id, bytes.NewReader(contents), int64(len(contents))); err != nil {
			t.Fatal(err)
		}
		file, err := data.Open(id, int64(len(contents)))
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(file)
		if err != nil || !bytes.Equal(got, contents) {
			t.Fatalf("descriptor %t: replaced object does not read back as written: %d bytes, %v", descriptor, len(got), err)
		}
		info, err := file.Stat()
		file.Close()
		if err != nil {
			t.Fatal(err)
		}
		if allocated := info.Sys().(*syscall.Stat_t).Blocks * 512; allocated > 64*sparsePageSize {
			t.Errorf("descriptor %t: object of %d bytes with 2 pages of data has %d allocated, want its zero pages left as holes", descriptor, len(contents), allocated)
		}
		data.Close()
	}
}

// A store, by its path or by a descriptor of its directory, finds an object
// present as Open would open it: absent if it has no file, and an error if
// its file is not a regular file of the length asked for.
func TestLocalDataStorePresent(t *testing.T) {
	for _, descriptor := range []bool{false, true} {
		root := filepath.Join(t.TempDir(), "objects")
		data, err := OpenLocalDataStore(root)
		if err != nil {
			t.Fatal(err)
		}
		if descriptor {
			data.Close()
			directory, err := os.Open(root)
			if err != nil {
				t.Fatal(err)
			}
			if data, err = OpenLocalDataStoreFD(directory); err != nil {
				t.Fatal(err)
			}
			directory.Close()
		}
		installed := ObjectID{Snapshot: 1, Kind: ObjectKindMemoryChunk, Ordinal: 1}
		if err := data.Install(installed, bytes.NewReader(make([]byte, 4096)), 4096); err != nil {
			t.Fatal(err)
		}
		absent := ObjectID{Snapshot: 1, Kind: ObjectKindMemoryChunk, Ordinal: 2}
		for _, test := range []struct {
			id      ObjectID
			length  int64
			present bool
			fails   bool
		}{
			{installed, 4096, true, false},
			{installed, -1, true, false},
			{installed, 8192, false, true},
			{absent, 4096, false, false},
		} {
			present, err := data.Present(test.id, test.length)
			if present != test.present || (err != nil) != test.fails {
				t.Errorf("descriptor %t: %s of %d bytes is present %t (%v), want %t, failing %t", descriptor, test.id.key(), test.length, present, err, test.present, test.fails)
			}
			file, openErr := data.Open(test.id, test.length)
			if openErr == nil {
				file.Close()
			}
			if opened := openErr == nil; opened != test.present || (openErr != nil && !errors.Is(openErr, os.ErrNotExist)) != test.fails {
				t.Errorf("descriptor %t: %s of %d bytes opens %t (%v), unlike its presence", descriptor, test.id.key(), test.length, opened, openErr)
			}
		}
		// A directory where an object's file would be is no object.
		relative, err := objectRelativePath(absent)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(root, relative), 0o700); err != nil {
			t.Fatal(err)
		}
		if present, err := data.Present(absent, 4096); present || err == nil {
			t.Errorf("descriptor %t: a directory is a present object (%t, %v)", descriptor, present, err)
		}
		if err := os.Remove(filepath.Join(root, relative)); err != nil {
			t.Fatal(err)
		}
		data.Close()
	}
}

// PresentAll answers for each object as Present does, whether it checks them
// one at a time, for a few, or in parallel, for many, and fails if any check
// fails.
func TestLocalDataStorePresentAll(t *testing.T) {
	data, err := OpenLocalDataStore(filepath.Join(t.TempDir(), "objects"))
	if err != nil {
		t.Fatal(err)
	}
	defer data.Close()
	ids := make([]ObjectID, 1000)
	for index := range ids {
		ids[index] = ObjectID{Snapshot: 1, Kind: ObjectKindMemoryChunk, Ordinal: uint64(index + 1)}
		if index%3 == 0 {
			if err := data.Install(ids[index], bytes.NewReader(make([]byte, 512)), 512); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, count := range []int{0, 5, len(ids)} {
		present, err := data.PresentAll(ids[:count], 512)
		if err != nil || len(present) != count {
			t.Fatalf("PresentAll of %d objects = %d answers, %v", count, len(present), err)
		}
		for index, got := range present {
			if want := index%3 == 0; got != want {
				t.Errorf("PresentAll of %d objects: object %d is present %t, want %t", count, index, got, want)
			}
		}
	}
	// An object near the end is the wrong length.
	if err := data.Install(ids[len(ids)-2], bytes.NewReader(make([]byte, 256)), 256); err != nil {
		t.Fatal(err)
	}
	if present, err := data.PresentAll(ids, 512); err == nil {
		t.Errorf("PresentAll with an object of the wrong length = %d answers, no error", len(present))
	}
}

// An empty object is created in place, without a temporary file, in a store
// with a host path and in one with only a directory descriptor. Installing it
// again finds it there; replacing an object with an empty one replaces it
// whatever it held.
func TestLocalDataStoreEmptyObjects(t *testing.T) {
	for _, descriptor := range []bool{false, true} {
		root := filepath.Join(t.TempDir(), "objects")
		data, err := OpenLocalDataStore(root)
		if err != nil {
			t.Fatal(err)
		}
		if descriptor {
			data.Close()
			directory, err := os.Open(root)
			if err != nil {
				t.Fatal(err)
			}
			if data, err = OpenLocalDataStoreFD(directory); err != nil {
				t.Fatal(err)
			}
			directory.Close()
		}
		empty := func(id ObjectID) {
			t.Helper()
			file, err := data.Open(id, 0)
			if err != nil {
				t.Fatalf("descriptor %t: %v", descriptor, err)
			}
			file.Close()
		}
		installed := ObjectID{Snapshot: 1, Kind: ObjectKindFile, Ordinal: 1}
		for i := 0; i < 2; i++ {
			if err := data.Install(installed, bytes.NewReader(nil), 0); err != nil {
				t.Fatalf("descriptor %t: installing an empty object (%d): %v", descriptor, i, err)
			}
			empty(installed)
		}
		replaced := ObjectID{Snapshot: 1, Kind: ObjectKindFile, Ordinal: 2}
		for i := 0; i < 2; i++ {
			if err := data.ReplaceDeferred(replaced, bytes.NewReader(nil), 0); err != nil {
				t.Fatalf("descriptor %t: replacing with an empty object (%d): %v", descriptor, i, err)
			}
			empty(replaced)
		}
		deferred := ObjectID{Snapshot: 1, Kind: ObjectKindFile, Ordinal: 4}
		for i, want := range []bool{true, false} {
			if created, err := data.InstallEmptyDeferred(deferred); err != nil || created != want {
				t.Fatalf("descriptor %t: installing an empty deferred object (%d): created %t, %v", descriptor, i, created, err)
			}
			empty(deferred)
		}
		full := ObjectID{Snapshot: 1, Kind: ObjectKindFile, Ordinal: 3}
		if err := data.InstallDeferred(full, bytes.NewReader([]byte("previous")), 8); err != nil {
			t.Fatal(err)
		}
		if err := data.Install(full, bytes.NewReader(nil), 0); err == nil {
			t.Fatalf("descriptor %t: installed an empty object over a full one", descriptor)
		}
		if _, err := data.InstallEmptyDeferred(full); err == nil {
			t.Fatalf("descriptor %t: found a full object an empty one", descriptor)
		}
		if err := data.ReplaceDeferred(full, bytes.NewReader(nil), 0); err != nil {
			t.Fatalf("descriptor %t: replacing a full object with an empty one: %v", descriptor, err)
		}
		empty(full)
		objects := 0
		if err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() || entry.Name() == ".gc.lock" {
				return err
			}
			if strings.HasPrefix(entry.Name(), ".") {
				return fmt.Errorf("temporary file %s left", path)
			}
			objects++
			return nil
		}); err != nil || objects != 4 {
			t.Fatalf("descriptor %t: %d objects, %v", descriptor, objects, err)
		}
		data.Close()
	}
}

// A store whose directory is gone, as a repository's is once its family's
// node-local state is moved aside to be removed, does not make the directory
// again, neither opened nor writing an object: the repository's path, made
// again, refused every later import of the repository on its node.
func TestLocalDataStoreDoesNotMakeItsDirectoryAgain(t *testing.T) {
	repository := filepath.Join(t.TempDir(), "repository")
	if data, err := OpenLocalDataStore(filepath.Join(repository, "data")); err == nil {
		data.Close()
		t.Fatal("opened a store in a directory that does not exist")
	}
	if _, err := os.Lstat(repository); !os.IsNotExist(err) {
		t.Fatalf("opening the store made its repository's directory: %v", err)
	}
	if err := os.Mkdir(repository, 0700); err != nil {
		t.Fatal(err)
	}
	data, err := OpenLocalDataStore(filepath.Join(repository, "data"))
	if err != nil {
		t.Fatal(err)
	}
	defer data.Close()
	if err := os.Rename(repository, repository+".removed"); err != nil {
		t.Fatal(err)
	}
	id := ObjectID{Snapshot: 1, Kind: ObjectKindFile, Ordinal: 1}
	if err := data.Install(id, bytes.NewReader([]byte("contents")), 8); err == nil {
		t.Error("installed an object in a store whose directory is gone")
	}
	if created, err := data.InstallEmptyDeferred(id); err == nil {
		t.Errorf("installed an empty object in a store whose directory is gone (created %t)", created)
	}
	if err := data.ReplaceDeferred(id, bytes.NewReader([]byte("contents")), 8); err == nil {
		t.Error("replaced an object in a store whose directory is gone")
	}
	if _, err := os.Lstat(repository); !os.IsNotExist(err) {
		t.Fatalf("writing objects made the store's repository's directory again: %v", err)
	}
}

func assertGraphReferenceModel(t *testing.T, store *Store) {
	t.Helper()
	inspection := store.Inspect()
	want := make(map[string]uint64, len(inspection.Objects))
	objects := make(map[string]Object, len(inspection.Objects))
	for _, object := range inspection.Objects {
		objects[object.ID.key()] = object
		want[object.ID.key()] = 0
	}
	retain := func(id ObjectID, source string) {
		if _, ok := objects[id.key()]; !ok {
			t.Fatalf("%s references missing object %s", source, id.key())
		}
		want[id.key()]++
	}
	for name, id := range inspection.Roots {
		retain(id, "root "+name)
	}
	for name, id := range inspection.Pins {
		retain(id, "pin "+name)
	}
	for _, object := range inspection.Objects {
		for _, edge := range object.Children {
			retain(edge.Child, "object "+object.ID.key())
		}
	}
	for key, object := range objects {
		if object.Refs != want[key] {
			t.Fatalf("object %s refs=%d, independently computed %d", key, object.Refs, want[key])
		}
		wantState := ObjectLive
		if want[key] == 0 {
			wantState = ObjectReclaiming
		}
		if object.State != wantState {
			t.Fatalf("object %s state=%q, want %q for %d refs", key, object.State, wantState, want[key])
		}
	}
	if err := store.Verify(); err != nil {
		t.Fatalf("graph verification: %v", err)
	}
}

func TestRandomGraphReferenceAndReplayModel(t *testing.T) {
	dir := t.TempDir()
	store, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	origin, err := store.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}

	var random uint64 = 0x7c4a7f19d2e85b61
	nextRandom := func(limit int) int {
		random ^= random << 13
		random ^= random >> 7
		random ^= random << 17
		return int(random % uint64(limit))
	}
	names := func(values map[string]ObjectID) []string {
		result := make([]string, 0, len(values))
		for name := range values {
			result = append(result, name)
		}
		sort.Strings(result)
		return result
	}
	liveObjects := func() []ObjectID {
		var result []ObjectID
		for _, object := range store.Inspect().Objects {
			if object.State == ObjectLive {
				result = append(result, object.ID)
			}
		}
		return result
	}

	for step := 0; step < 1000; step++ {
		inspection := store.Inspect()
		live := liveObjects()
		switch nextRandom(8) {
		case 0, 1:
			children := make([]Edge, 0, 3)
			if len(live) != 0 {
				for slot, count := 0, nextRandom(4); slot < count; slot++ {
					children = append(children, Edge{Slot: uint16(slot), Child: live[nextRandom(len(live))]})
				}
			}
			if _, err := store.CreateObject(origin, fmt.Sprintf("construction/%04d", step), ObjectKindMetadata, []byte{byte(step)}, children); err != nil {
				t.Fatalf("step %d create: %v", step, err)
			}
		case 2:
			if len(live) != 0 {
				if err := store.SetRoot(fmt.Sprintf("branch/%02d", nextRandom(32)), live[nextRandom(len(live))]); err != nil {
					t.Fatalf("step %d set root: %v", step, err)
				}
			}
		case 3:
			rootNames := names(inspection.Roots)
			if len(rootNames) != 0 {
				if err := store.DeleteRoot(rootNames[nextRandom(len(rootNames))]); err != nil {
					t.Fatalf("step %d delete root: %v", step, err)
				}
			}
		case 4:
			if len(live) != 0 {
				if err := store.SetPin(fmt.Sprintf("open/%02d", nextRandom(32)), live[nextRandom(len(live))]); err != nil {
					t.Fatalf("step %d set pin: %v", step, err)
				}
			}
		case 5:
			pinNames := names(inspection.Pins)
			if len(pinNames) != 0 {
				if err := store.DeletePin(pinNames[nextRandom(len(pinNames))]); err != nil {
					t.Fatalf("step %d delete pin: %v", step, err)
				}
			}
		case 6:
			if _, err := store.Collect(1 + nextRandom(8)); err != nil {
				t.Fatalf("step %d collect: %v", step, err)
			}
		case 7:
			rootNames := names(inspection.Roots)
			if len(rootNames) != 0 {
				source := rootNames[nextRandom(len(rootNames))]
				working, forkErr := store.SealAndFork(origin, SnapshotSealedLocal, map[string]string{
					fmt.Sprintf("fork/%04d", step): source,
				}, 1)
				if forkErr != nil {
					t.Fatalf("step %d fork: %v", step, forkErr)
				}
				origin = working[0]
			}
		}
		assertGraphReferenceModel(t, store)
		if step%113 == 112 {
			if err := store.Checkpoint(); err != nil {
				t.Fatalf("step %d checkpoint: %v", step, err)
			}
			if err := store.Close(); err != nil {
				t.Fatalf("step %d close: %v", step, err)
			}
			store, err = Open(dir)
			if err != nil {
				t.Fatalf("step %d reopen: %v", step, err)
			}
			assertGraphReferenceModel(t, store)
		}
	}

	inspection := store.Inspect()
	for _, name := range names(inspection.Roots) {
		if err := store.DeleteRoot(name); err != nil {
			t.Fatal(err)
		}
	}
	inspection = store.Inspect()
	for _, name := range names(inspection.Pins) {
		if err := store.DeletePin(name); err != nil {
			t.Fatal(err)
		}
	}
	for store.Stats().Objects != 0 {
		collected, err := store.Collect(64)
		if err != nil {
			t.Fatal(err)
		}
		if collected == 0 {
			t.Fatal("unreachable objects remained but collection made no progress")
		}
	}
	assertGraphReferenceModel(t, store)
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
}

// A cluster node's store keeps, within its bound, the memory chunks its graph
// released of origins it does not hold as its own, whose images the shared
// store has; the oldest go first. It removes the chunks of its graph's own
// origins and of retired origins, and every other kind of object, as before.
func TestReclaimUnreferencedKeepsCachedChunks(t *testing.T) {
	for _, byDescriptor := range []bool{false, true} {
		graph := openTestStore(t)
		root := filepath.Join(t.TempDir(), "objects")
		data, err := OpenLocalDataStore(root)
		if err != nil {
			t.Fatal(err)
		}
		if byDescriptor {
			directory, err := os.Open(root)
			if err != nil {
				t.Fatal(err)
			}
			data, err = OpenLocalDataStoreFD(directory)
			directory.Close()
			if err != nil {
				t.Fatal(err)
			}
		}
		own, err := graph.AllocateWorking()
		if err != nil {
			t.Fatal(err)
		}
		shared, retired := own+100, own+200
		data.EnableMemoryChunkCache(func(origin SnapshotID) bool { return origin == retired })
		now := time.Now()
		path := func(id ObjectID) string {
			relative, err := objectRelativePath(id)
			if err != nil {
				t.Fatal(err)
			}
			return filepath.Join(root, relative)
		}
		install := func(id ObjectID, age time.Duration) {
			if err := data.Install(id, strings.NewReader("chunk"), 5); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(path(id), now.Add(-age), now.Add(-age)); err != nil {
				t.Fatal(err)
			}
		}
		exists := func(id ObjectID) bool {
			_, err := os.Stat(path(id))
			return err == nil
		}
		older := ObjectID{Snapshot: shared, Kind: ObjectKindMemoryChunk, Ordinal: 1}
		newer := ObjectID{Snapshot: shared, Kind: ObjectKindMemoryChunk, Ordinal: 2}
		ownChunk := ObjectID{Snapshot: own, Kind: ObjectKindMemoryChunk, Ordinal: 1}
		sharedFile := ObjectID{Snapshot: shared, Kind: ObjectKindFile, Ordinal: 3}
		retiredChunk := ObjectID{Snapshot: retired, Kind: ObjectKindMemoryChunk, Ordinal: 1}
		install(older, 2*time.Hour)
		install(newer, time.Hour)
		install(ownChunk, 0)
		install(sharedFile, 0)
		install(retiredChunk, 0)
		if removed, _, err := data.ReclaimUnreferenced(graph); err != nil || removed != 3 {
			t.Fatalf("reclaim removed %d, %v; want the own origin's chunk, the file and the retired origin's chunk", removed, err)
		}
		if !exists(older) || !exists(newer) || exists(ownChunk) || exists(sharedFile) || exists(retiredChunk) {
			t.Fatalf("kept older %t newer %t own %t file %t retired %t; want only the live shared chunks", exists(older), exists(newer), exists(ownChunk), exists(sharedFile), exists(retiredChunk))
		}
		info, err := os.Stat(path(newer))
		if err != nil {
			t.Fatal(err)
		}
		data.chunkCacheLimit = info.Sys().(*syscall.Stat_t).Blocks * 512
		if removed, _, err := data.ReclaimUnreferenced(graph); err != nil || removed != 1 || exists(older) || !exists(newer) {
			t.Fatalf("over its bound, reclaim removed %d, %v, kept older %t newer %t; want the older gone", removed, err, exists(older), exists(newer))
		}
		if err := data.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

// Reclaiming by descriptor tells files from directories by their entries:
// an unreferenced object goes, a temporary goes, a stray name or a symbolic
// link is quarantined, and a referenced object stays.
func TestReclaimUnreferencedByDescriptorClassifiesEntries(t *testing.T) {
	graph := openTestStore(t)
	root := filepath.Join(t.TempDir(), "objects")
	if _, err := OpenLocalDataStore(root); err != nil {
		t.Fatal(err)
	}
	directory, err := os.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	data, err := OpenLocalDataStoreFD(directory)
	directory.Close()
	if err != nil {
		t.Fatal(err)
	}
	defer data.Close()
	origin, err := graph.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	kept, err := graph.CreateObject(origin, "root/kept", ObjectKindFile, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	gone := ObjectID{Snapshot: origin, Kind: ObjectKindFile, Ordinal: 100}
	for _, id := range []ObjectID{kept, gone} {
		if err := data.Install(id, strings.NewReader("bytes"), 5); err != nil {
			t.Fatal(err)
		}
	}
	relative, err := objectRelativePath(gone)
	if err != nil {
		t.Fatal(err)
	}
	directoryPath := filepath.Join(root, filepath.Dir(relative))
	stray := filepath.Join(directoryPath, "stray")
	temporary := filepath.Join(directoryPath, ".object-1")
	link := filepath.Join(directoryPath, ObjectID{Snapshot: origin, Kind: ObjectKindFile, Ordinal: 101}.key()+".data")
	for _, path := range []string{stray, temporary} {
		if err := os.WriteFile(path, []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(stray, link); err != nil {
		t.Fatal(err)
	}
	removed, quarantined, err := data.ReclaimUnreferenced(graph)
	if err != nil || removed != 2 || quarantined != 2 {
		t.Fatalf("reclaim=(%d,%d,%v), want the unreferenced object and the temporary removed, the stray and the link quarantined", removed, quarantined, err)
	}
	keptRelative, err := objectRelativePath(kept)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, keptRelative)); err != nil {
		t.Fatalf("referenced object: %v", err)
	}
	for _, path := range []string{filepath.Join(root, relative), stray, temporary, link} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s remains: %v", path, err)
		}
	}
}

// A Store that records its collection hands the objects with data it
// deleted to ReclaimCollected, which removes their data by name and leaves
// every other file, whatever it is, to ReclaimUnreferenced.
func TestReclaimCollectedRemovesWhatCollectionFreed(t *testing.T) {
	for _, byDescriptor := range []bool{false, true} {
		graph := openTestStore(t)
		graph.RecordCollectedBulk()
		root := filepath.Join(t.TempDir(), "objects")
		data, err := OpenLocalDataStore(root)
		if err != nil {
			t.Fatal(err)
		}
		if byDescriptor {
			directory, err := os.Open(root)
			if err != nil {
				t.Fatal(err)
			}
			data, err = OpenLocalDataStoreFD(directory)
			directory.Close()
			if err != nil {
				t.Fatal(err)
			}
		}
		origin, err := graph.AllocateWorking()
		if err != nil {
			t.Fatal(err)
		}
		freed, err := graph.CreateObject(origin, "root/freed", ObjectKindFile, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		kept, err := graph.CreateObject(origin, "root/kept", ObjectKindFile, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		stray := ObjectID{Snapshot: origin, Kind: ObjectKindFile, Ordinal: 1000}
		for _, id := range []ObjectID{freed, kept, stray} {
			if err := data.Install(id, strings.NewReader("bytes"), 5); err != nil {
				t.Fatal(err)
			}
		}
		exists := func(id ObjectID) bool {
			relative, err := objectRelativePath(id)
			if err != nil {
				t.Fatal(err)
			}
			_, err = os.Stat(filepath.Join(root, relative))
			return err == nil
		}
		if err := graph.DeletePins([]string{"root/freed"}); err != nil {
			t.Fatal(err)
		}
		for {
			collected, err := graph.Collect(1024)
			if err != nil {
				t.Fatal(err)
			}
			if collected == 0 {
				break
			}
		}
		ids := graph.TakeCollectedBulk()
		if len(ids) != 1 || ids[0] != freed {
			t.Fatalf("collected %v, want %s", ids, freed)
		}
		if again := graph.TakeCollectedBulk(); len(again) != 0 {
			t.Fatalf("taken twice: %v", again)
		}
		if removed, err := data.ReclaimCollected(graph, ids); err != nil || removed != 1 {
			t.Fatalf("reclaimed %d, %v; want 1", removed, err)
		}
		if exists(freed) || !exists(kept) || !exists(stray) {
			t.Fatalf("freed %t kept %t stray %t; want only the freed object gone", exists(freed), exists(kept), exists(stray))
		}
		if removed, _, err := data.ReclaimUnreferenced(graph); err != nil || removed != 1 || exists(stray) {
			t.Fatalf("the whole reading removed %d, %v, stray %t; want the stray gone", removed, err, exists(stray))
		}
		data.Close()
	}
}

// removeFiles removes every name, many at once, and counts those it removed,
// not those already gone; a removal that fails fails it, with its error.
func TestRemoveFiles(t *testing.T) {
	directory := t.TempDir()
	var names []string
	for i := range 3*removeParallelism + 1 {
		name := filepath.Join(directory, fmt.Sprintf("file-%d", i))
		if err := os.WriteFile(name, []byte("bytes"), 0600); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
	}
	removed, err := removeFiles(append(names, filepath.Join(directory, "gone")), os.Remove)
	if err != nil || removed != len(names) {
		t.Fatalf("removed %d, %v; want %d", removed, err, len(names))
	}
	if entries, err := os.ReadDir(directory); err != nil || len(entries) != 0 {
		t.Fatalf("left %d files, %v", len(entries), err)
	}
	failure := errors.New("cannot remove")
	var calls atomic.Int64
	removed, err = removeFiles(names, func(name string) error {
		calls.Add(1)
		if name == names[1] {
			return failure
		}
		return nil
	})
	if !errors.Is(err, failure) || int64(removed) != calls.Load()-1 {
		t.Fatalf("removed %d of %d removals, %v; want all but the one that failed with %v", removed, calls.Load(), err, failure)
	}
}

// A sweep of more objects than it removes at once removes them all, and
// then the directories they leave empty, whether the store has its directory
// by name or by descriptor; so does a removal of what collection freed.
func TestSweepsRemoveManyObjects(t *testing.T) {
	for _, collected := range []bool{false, true} {
		for _, byDescriptor := range []bool{false, true} {
			graph := openTestStore(t)
			graph.RecordCollectedBulk()
			root := filepath.Join(t.TempDir(), "objects")
			data, err := OpenLocalDataStore(root)
			if err != nil {
				t.Fatal(err)
			}
			if byDescriptor {
				directory, err := os.Open(root)
				if err != nil {
					t.Fatal(err)
				}
				data, err = OpenLocalDataStoreFD(directory)
				directory.Close()
				if err != nil {
					t.Fatal(err)
				}
			}
			var pins []string
			var ids []ObjectID
			for range 2 {
				origin, err := graph.AllocateWorking()
				if err != nil {
					t.Fatal(err)
				}
				for i := range 2 * removeParallelism {
					pin := fmt.Sprintf("root/%d/%d", origin, i)
					id, err := graph.CreateObject(origin, pin, ObjectKindFile, nil, nil)
					if err != nil {
						t.Fatal(err)
					}
					if err := data.InstallDeferred(id, strings.NewReader("bytes"), 5); err != nil {
						t.Fatal(err)
					}
					pins = append(pins, pin)
					ids = append(ids, id)
				}
			}
			if err := graph.DeletePins(pins); err != nil {
				t.Fatal(err)
			}
			for {
				n, err := graph.Collect(1024)
				if err != nil {
					t.Fatal(err)
				}
				if n == 0 {
					break
				}
			}
			freed := graph.TakeCollectedBulk()
			var removed int
			if collected {
				removed, err = data.ReclaimCollected(graph, freed)
			} else {
				removed, _, err = data.ReclaimUnreferenced(graph)
			}
			if err != nil || removed != len(ids) {
				t.Fatalf("collected %t, by descriptor %t: removed %d, %v; want %d", collected, byDescriptor, removed, err, len(ids))
			}
			for _, id := range ids {
				relative, err := objectRelativePath(id)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := os.Stat(filepath.Join(root, relative)); !os.IsNotExist(err) {
					t.Fatalf("collected %t, by descriptor %t: %s is still there: %v", collected, byDescriptor, id, err)
				}
			}
			if !collected {
				if _, err := os.Stat(filepath.Join(root, "files")); !os.IsNotExist(err) {
					t.Fatalf("by descriptor %t: the emptied object directory is still there: %v", byDescriptor, err)
				}
			}
			data.Close()
		}
	}
}

// A graph reopened by the process that closed it starts from the state it
// cached and replays only what was journaled after, and the result is the
// graph a full load gives; a journal shorter than the cached position, or a
// new generation, loads in full.
func TestGraphReopenFromCachedState(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "graph")
	forget := func() {
		graphStates.mu.Lock()
		defer graphStates.mu.Unlock()
		graphStates.entries = make(map[graphFileIdentity]*cachedGraphState)
		graphStates.objects = 0
	}
	open := func() *Store {
		t.Helper()
		graph, err := OpenExternallyCoordinated(dir)
		if err != nil {
			t.Fatal(err)
		}
		if err := graph.BeginExternalTransaction(); err != nil {
			t.Fatal(err)
		}
		return graph
	}
	closeGraph := func(graph *Store) {
		t.Helper()
		if err := graph.EndExternalTransaction(); err != nil {
			t.Fatal(err)
		}
		if err := graph.Close(); err != nil {
			t.Fatal(err)
		}
	}
	graph := open()
	origin, err := graph.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	for index := 0; index < 20; index++ {
		if _, err := graph.CreateObject(origin, fmt.Sprintf("build/%d", index), ObjectKindFile, []byte{byte(index)}, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := graph.CheckpointExternallyCoordinated(); err != nil {
		t.Fatal(err)
	}
	if _, err := graph.CreateObject(origin, "build/after-checkpoint", ObjectKindFile, nil, nil); err != nil {
		t.Fatal(err)
	}
	closeGraph(graph)

	// A first handle takes the cached state; a second, opened meanwhile,
	// loads the graph afresh and appends. The first caches its state as it
	// closes, and a third takes that and replays what the second appended.
	first, err := OpenExternallyCoordinated(dir)
	if err != nil {
		t.Fatal(err)
	}
	second := open()
	if _, err := second.CreateObject(origin, "build/second", ObjectKindFile, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := second.EndExternalTransaction(); err != nil {
		t.Fatal(err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	// Read without a transaction, whose start would replay the journal too.
	third, err := OpenExternallyCoordinated(dir)
	if err != nil {
		t.Fatal(err)
	}
	cached := third.Inspect()
	if err := third.Close(); err != nil {
		t.Fatal(err)
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
	forget()
	full := open()
	if !reflect.DeepEqual(full.Inspect(), cached) {
		t.Fatal("the graph opened from the cached state differs from a full load")
	}
	closeGraph(full)

	// With the checkpoint's bytes damaged but its identity kept, an open that
	// succeeds read the cached state.
	head, err := os.ReadFile(filepath.Join(dir, headFileName))
	if err != nil {
		t.Fatal(err)
	}
	var current graphHead
	if err := json.Unmarshal(head, &current); err != nil {
		t.Fatal(err)
	}
	checkpoint := filepath.Join(dir, graphCheckpointName(current.Generation))
	info, err := os.Stat(checkpoint)
	if err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(checkpoint, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteAt([]byte("#"), 0); err != nil {
		t.Fatal(err)
	}
	file.Close()
	if err := os.Chtimes(checkpoint, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	fromCache, err := OpenExternallyCoordinated(dir)
	if err != nil {
		t.Fatalf("opening over a damaged checkpoint with its identity kept: %v", err)
	}
	if !reflect.DeepEqual(fromCache.Inspect(), cached) {
		t.Fatal("the graph opened over a damaged checkpoint did not come from the cached state")
	}
	if err := fromCache.Close(); err != nil {
		t.Fatal(err)
	}

	// A journal shorter than the cached position loads in full, and so
	// reports the damaged checkpoint.
	journal := filepath.Join(dir, graphJournalName(current.Generation))
	if err := os.Truncate(journal, int64(len(journalHeader))); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenExternallyCoordinated(dir); err == nil {
		t.Fatal("a journal cut below the cached position was not loaded in full")
	}
}

// validateGraphState takes a consistent graph and refuses each
// inconsistency of its references, alike whether its objects' IDs pack into
// keys or not.
func TestValidateGraphStateReferences(t *testing.T) {
	root := ObjectID{Snapshot: 1, Kind: ObjectKindMetadata, Ordinal: 1}
	child := ObjectID{Snapshot: 1, Kind: ObjectKindInode, Ordinal: 2}
	// The objects' IDs pack where the snapshot's next ordinal is 1,000, and
	// not where it is past the last that packs, as is an object's there.
	nexts := []uint64{1000, 1<<packedOrdinalBits + 1}
	consistent := func(next uint64) graphState {
		state := graphState{
			Version: formatVersion, NextSnapshot: 2,
			Snapshots: map[SnapshotID]Snapshot{1: {ID: 1, State: SnapshotWorking, NextOrdinal: next}},
			Objects: map[ObjectID]Object{
				root:  {ID: root, State: ObjectLive, Refs: 1, Children: []Edge{{Slot: 0, Child: child}}},
				child: {ID: child, State: ObjectLive, Refs: 2},
			},
			Roots:  map[string]ObjectID{"filesystem/main": root},
			Pins:   map[string]ObjectID{"construct/x": child},
			Frozen: map[SnapshotID]bool{}, Handoffs: map[SnapshotID]SnapshotLedgerHandoff{},
		}
		// Enough roots that their references are sorted.
		for index := uint64(0); index < 200; index++ {
			id := ObjectID{Snapshot: 1, Kind: ObjectKindFile, Ordinal: 10 + index}
			state.Objects[id] = Object{ID: id, State: ObjectLive, Refs: 1}
			state.Roots[fmt.Sprintf("filesystem/f%d", index)] = id
		}
		if next > 1<<packedOrdinalBits {
			id := ObjectID{Snapshot: 1, Kind: ObjectKindFile, Ordinal: 1 << packedOrdinalBits}
			state.Objects[id] = Object{ID: id, State: ObjectLive, Refs: 1}
			state.Roots["filesystem/last"] = id
		}
		return state
	}
	for _, next := range nexts {
		state := consistent(next)
		if err := validateGraphState(&state); err != nil {
			t.Fatalf("next ordinal %d: %v", next, err)
		}
	}
	missing := ObjectID{Snapshot: 1, Kind: ObjectKindInode, Ordinal: 3}
	for _, test := range []struct {
		name    string
		corrupt func(*graphState)
		want    string
	}{
		{"missing child", func(state *graphState) {
			object := state.Objects[root]
			object.Children = append(object.Children, Edge{Slot: 1, Child: missing})
			state.Objects[root] = object
		}, "references missing child"},
		{"missing child of an ID that does not pack", func(state *graphState) {
			object := state.Objects[root]
			object.Children = append(object.Children, Edge{Slot: 1, Child: ObjectID{Snapshot: 1, Kind: ObjectKindInode, Ordinal: 1 << 40}})
			state.Objects[root] = object
		}, "references missing child"},
		{"missing root", func(state *graphState) { state.Roots["filesystem/other"] = missing }, "references missing object"},
		{"missing root of an ID that does not pack", func(state *graphState) {
			state.Roots["filesystem/other"] = ObjectID{Snapshot: 1 << 40, Kind: ObjectKindMetadata, Ordinal: 1}
		}, "references missing object"},
		{"missing pin", func(state *graphState) { state.Pins["construct/y"] = missing }, "references missing object"},
		{"too few references", func(state *graphState) { delete(state.Pins, "construct/x") }, "has 2 references, graph has 1"},
		{"too many references", func(state *graphState) { state.Pins["construct/y"] = root }, "has 1 references, graph has 2"},
		{"live object of no references", func(state *graphState) {
			state.Objects[missing] = Object{ID: missing, State: ObjectLive}
		}, "state disagrees with reference count 0"},
		{"key of another object", func(state *graphState) {
			state.Objects[missing] = state.Objects[child]
			delete(state.Objects, child)
		}, "does not match"},
	} {
		var errs []string
		for _, next := range nexts {
			state := consistent(next)
			test.corrupt(&state)
			err := validateGraphState(&state)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("%s, next ordinal %d: %v, want an error of %q", test.name, next, err, test.want)
			}
			errs = append(errs, err.Error())
		}
		if errs[0] != errs[1] {
			t.Errorf("%s: %q where the IDs pack, %q where they do not", test.name, errs[0], errs[1])
		}
	}
}

// An object ID's key, where it has one, sorts as the ID does and unpacks to
// it.
func TestPackedObjectIDs(t *testing.T) {
	random := rand.New(rand.NewSource(5))
	ids := []ObjectID{{}, {Snapshot: 1<<packedSnapshotBits - 1, Kind: 255, Ordinal: 1<<packedOrdinalBits - 1}}
	for index := 0; index < 1000; index++ {
		ids = append(ids, ObjectID{
			Snapshot: SnapshotID(random.Uint64() >> (64 - packedSnapshotBits)), Kind: ObjectKind(random.Intn(256)),
			Ordinal: random.Uint64() >> (64 - packedOrdinalBits),
		})
	}
	for _, id := range ids {
		key, ok := packObjectID(id)
		if !ok || unpackObjectID(key) != id {
			t.Fatalf("%+v packs (%t) into %#x, which unpacks to %+v", id, ok, key, unpackObjectID(key))
		}
		for _, other := range ids[:100] {
			otherKey, _ := packObjectID(other)
			if got, want := cmp.Compare(key, otherKey), compareObjectIDs(id, other); got != want {
				t.Fatalf("%+v and %+v compare %d by key, %d by ID", id, other, got, want)
			}
		}
	}
	for _, id := range []ObjectID{{Snapshot: 1 << packedSnapshotBits, Kind: 1, Ordinal: 1}, {Snapshot: 1, Kind: 1, Ordinal: 1 << packedOrdinalBits}} {
		if _, ok := packObjectID(id); ok {
			t.Fatalf("%+v packs", id)
		}
	}
}

// A graph opened while another handle holds its cached state loads afresh;
// the state is cached again when that handle closes.
func TestGraphStateCacheIsTakenWhileOpen(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "graph")
	graph, err := OpenExternallyCoordinated(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := graph.BeginExternalTransaction(); err != nil {
		t.Fatal(err)
	}
	origin, err := graph.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := graph.CreateObject(origin, "build/one", ObjectKindFile, []byte{1}, nil); err != nil {
		t.Fatal(err)
	}
	if err := graph.CheckpointExternallyCoordinated(); err != nil {
		t.Fatal(err)
	}
	if err := graph.EndExternalTransaction(); err != nil {
		t.Fatal(err)
	}
	want := graph.Inspect()
	if err := graph.Close(); err != nil {
		t.Fatal(err)
	}
	holder, err := OpenExternallyCoordinated(dir)
	if err != nil {
		t.Fatal(err)
	}
	// Damage the checkpoint's bytes, keeping its identity: only an open
	// from the cached state succeeds now.
	head, err := os.ReadFile(filepath.Join(dir, headFileName))
	if err != nil {
		t.Fatal(err)
	}
	var current graphHead
	if err := json.Unmarshal(head, &current); err != nil {
		t.Fatal(err)
	}
	checkpoint := filepath.Join(dir, graphCheckpointName(current.Generation))
	info, err := os.Stat(checkpoint)
	if err != nil {
		t.Fatal(err)
	}
	file, err := os.OpenFile(checkpoint, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteAt([]byte("#"), 0); err != nil {
		t.Fatal(err)
	}
	file.Close()
	if err := os.Chtimes(checkpoint, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if meanwhile, err := OpenExternallyCoordinated(dir); err == nil {
		meanwhile.Close()
		t.Fatal("an open while the cached state was held did not load the damaged checkpoint")
	}
	if err := holder.Close(); err != nil {
		t.Fatal(err)
	}
	after, err := OpenExternallyCoordinated(dir)
	if err != nil {
		t.Fatalf("an open after the holder closed did not take its state: %v", err)
	}
	defer after.Close()
	if got := after.Inspect(); !reflect.DeepEqual(got, want) {
		t.Fatal("the state taken again differs from the graph")
	}
}

// GraphHeld reports a graph whose cached state an open store took, until
// the store closes.
func TestGraphHeld(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "graph")
	held := func(want bool) {
		t.Helper()
		if got, err := GraphHeld(dir); err != nil || got != want {
			t.Fatalf("GraphHeld = %t, %v; want %t", got, err, want)
		}
	}
	open := func() *Store {
		t.Helper()
		graph, err := OpenExternallyCoordinated(dir)
		if err != nil {
			t.Fatal(err)
		}
		return graph
	}
	closeGraph := func(graph *Store) {
		t.Helper()
		if err := graph.Close(); err != nil {
			t.Fatal(err)
		}
	}
	loaded := open()
	held(false)
	closeGraph(loaded)
	held(false)
	taker := open()
	held(true)
	// Opened meanwhile, the graph is loaded afresh, and holds nothing.
	meanwhile := open()
	closeGraph(meanwhile)
	held(true)
	closeGraph(taker)
	held(false)
	again := open()
	held(true)
	closeGraph(again)
	held(false)
}

// A store that takes a graph's cached state takes the indexes of it too, and
// they are what a rebuild gives, after it replays what another appended.
func TestGraphReopenKeepsIndexes(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "graph")
	open := func() *Store {
		t.Helper()
		graph, err := OpenExternallyCoordinated(dir)
		if err != nil {
			t.Fatal(err)
		}
		return graph
	}
	write := func(graph *Store, change func()) {
		t.Helper()
		if err := graph.BeginExternalTransaction(); err != nil {
			t.Fatal(err)
		}
		change()
		if err := graph.EndExternalTransaction(); err != nil {
			t.Fatal(err)
		}
	}
	graph := open()
	var origin SnapshotID
	write(graph, func() {
		var err error
		if origin, err = graph.AllocateWorking(); err != nil {
			t.Fatal(err)
		}
		commitTestMemory(t, graph, origin, "memory/a", 0x100)
		if _, err := graph.ImportDeferredFilesystemRoot(origin, "filesystem/a", "catalog-a", ObjectID{Snapshot: 99, Kind: ObjectKindMetadata, Ordinal: 1}); err != nil {
			t.Fatal(err)
		}
	})
	if err := graph.Close(); err != nil {
		t.Fatal(err)
	}
	first := open()
	second := open()
	write(second, func() {
		commitTestMemory(t, second, origin, "memory/b", 0x205)
		if _, err := second.ImportDeferredFilesystemRoot(origin, "filesystem/b", "catalog-b", ObjectID{Snapshot: 98, Kind: ObjectKindMetadata, Ordinal: 1}); err != nil {
			t.Fatal(err)
		}
	})
	for _, closed := range []*Store{first, second} {
		if err := closed.Close(); err != nil {
			t.Fatal(err)
		}
	}
	// Keep only first's state cached, which is behind second's changes.
	third := open()
	defer third.Close()
	third.mu.Lock()
	defer third.mu.Unlock()
	taken := graphIndexes{third.deferredObjects, nil, third.memoryTables, third.memoryTableSeed}
	takenPages := memoryPageIndexContents(third.memoryPages)
	third.rebuildDeferredObjectsLocked()
	third.rebuildMemoryIndexesLocked()
	rebuilt := graphIndexes{third.deferredObjects, nil, third.memoryTables, third.memoryTableSeed}
	rebuiltPages := memoryPageIndexContents(third.memoryPages)
	if !reflect.DeepEqual(taken, rebuilt) || !reflect.DeepEqual(takenPages, rebuiltPages) {
		t.Fatalf("taken indexes\n%+v %+v\nrebuilt\n%+v %+v", taken, takenPages, rebuilt, rebuiltPages)
	}
	pages := 0
	for _, records := range rebuiltPages {
		pages += len(records)
	}
	if len(rebuilt.deferredObjects) != 2 || pages != 2 {
		t.Fatalf("indexes of %d deferred objects and %d pages, want 2 and 2", len(rebuilt.deferredObjects), pages)
	}
}

// A checkpoint that decodes but whose graph is inconsistent is refused, as
// its journal's replay validates the graph whole.
func TestInconsistentCheckpointIsRefused(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "graph")
	graph, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	origin, err := graph.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := graph.CreateObject(origin, "build/one", ObjectKindFile, []byte{1}, nil); err != nil {
		t.Fatal(err)
	}
	if err := graph.Checkpoint(); err != nil {
		t.Fatal(err)
	}
	if err := graph.Close(); err != nil {
		t.Fatal(err)
	}
	head, err := os.ReadFile(filepath.Join(dir, headFileName))
	if err != nil {
		t.Fatal(err)
	}
	var current graphHead
	if err := json.Unmarshal(head, &current); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, graphCheckpointName(current.Generation))
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Sealed with a checksum of its own, which it passes.
	state, err := decodeGraphCheckpoint(data)
	if err != nil {
		t.Fatal(err)
	}
	for id, object := range state.Objects {
		if id.Kind == ObjectKindFile {
			object.Refs++
			state.Objects[id] = object
		}
	}
	damaged, err := encodeGraphCheckpoint(&state)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, damaged, 0600); err != nil {
		t.Fatal(err)
	}
	graphStates.mu.Lock()
	graphStates.entries = make(map[graphFileIdentity]*cachedGraphState)
	graphStates.objects = 0
	graphStates.mu.Unlock()
	if reopened, err := Open(dir); err == nil {
		reopened.Close()
		t.Fatal("a checkpoint with a wrong reference count was taken")
	}
}

// Snapshot keys and object paths are built as fmt and filepath built them.
func TestSnapshotKeysAndObjectPaths(t *testing.T) {
	random := rand.New(rand.NewSource(11))
	for round := 0; round < 2000; round++ {
		id := ObjectID{Snapshot: SnapshotID(random.Uint64()), Ordinal: random.Uint64(), Kind: []ObjectKind{ObjectKindFile, ObjectKindPage, ObjectKindMemoryChunk}[random.Intn(3)]}
		if round%3 == 0 {
			id.Snapshot, id.Ordinal = SnapshotID(1+random.Intn(300)), uint64(1+random.Intn(300))
		}
		if got, want := snapshotKey(id.Snapshot), fmt.Sprintf("%016x", uint64(id.Snapshot)); got != want {
			t.Fatalf("snapshotKey(%d) = %q, want %q", id.Snapshot, got, want)
		}
		name, err := objectKindName(id.Kind)
		if err != nil {
			t.Fatal(err)
		}
		want := filepath.Join(name, fmt.Sprintf("%016x", uint64(id.Snapshot)), fmt.Sprintf("%02x", byte(id.Ordinal)), id.key()+".data")
		if got, err := objectRelativePath(id); err != nil || got != want {
			t.Fatalf("objectRelativePath(%s) = %q, %v; want %q", id, got, err, want)
		}
		if got := string(appendObjectKey(nil, id)); got != id.key() {
			t.Fatalf("appendObjectKey(%s) = %q, want %q", id, got, id.key())
		}
	}
	if _, err := objectRelativePath(ObjectID{Snapshot: 1, Ordinal: 1, Kind: ObjectKindMetadata}); err == nil {
		t.Fatal("a metadata object has a data path")
	}
}

// Once most of the blocks the page index held have left it, it is made anew
// at the size of those left, which it still holds, where in place it kept the
// room of all it ever held.
func TestMemoryPageIndexCompacts(t *testing.T) {
	index := newMemoryPageIndex()
	identity := func(block int) *MemoryPageIdentity {
		return &MemoryPageIdentity{LogicalSequence: uint64(block) * memoryPageBlockPages, VersionSequence: 1}
	}
	here := MemoryPageLocation{Chunk: ObjectID{Snapshot: 1, Kind: ObjectKindMemoryChunk, Ordinal: 1}}
	there := MemoryPageLocation{Chunk: ObjectID{Snapshot: 1, Kind: ObjectKindMemoryChunk, Ordinal: 2}}
	const held, kept = 3 * memoryIndexCompaction, memoryIndexCompaction / 2
	for i := range held {
		index.hold(identity(i), here)
	}
	index.hold(identity(0), there)
	before := reflect.ValueOf(index.blocks).Pointer()
	for i := kept; i < held; i++ {
		index.release(identity(i), here)
	}
	if reflect.ValueOf(index.blocks).Pointer() == before {
		t.Fatalf("the page index was not made anew after %d of %d blocks left it", held-kept, held)
	}
	if index.released != 0 || len(index.blocks) != kept {
		t.Fatalf("after compaction: %d released, %d blocks; want 0, %d", index.released, len(index.blocks), kept)
	}
	for i := range kept {
		holdings := index.holdings(identity(i))
		want := 1
		if i == 0 {
			// Here and there.
			want = 2
		}
		if len(holdings) != want || index.location(&holdings[0]) != here || holdings[0].holders != 1 {
			t.Fatalf("page %d is held %+v after compaction", i, holdings)
		}
	}
	if holdings := index.holdings(identity(0)); index.location(&holdings[1]) != there || holdings[1].holders != 1 {
		t.Fatalf("page 0 is held %+v after compaction", holdings)
	}
	// Fewer released blocks than those left make no copy.
	after := reflect.ValueOf(index.blocks).Pointer()
	index.release(identity(1), here)
	if reflect.ValueOf(index.blocks).Pointer() != after {
		t.Fatal("the page index was made anew after one block left it")
	}
}

// memoryPageIndexHolding is a record of a page index, its interned values
// resolved.
type memoryPageIndexHolding struct {
	slot             uint8
	versionAllocator [16]byte
	versionSequence  uint64
	references       uint64
	location         MemoryPageLocation
	holders          uint32
}

// memoryPageIndexContents is what index holds: two indexes alike in content
// compare equal, however they interned their values.
func memoryPageIndexContents(index *memoryPageIndex) map[memoryPageBlockKey][]memoryPageIndexHolding {
	contents := make(map[memoryPageBlockKey][]memoryPageIndexHolding, len(index.blocks))
	for key, block := range index.blocks {
		for i := range block.records {
			record := &block.records[i]
			contents[key] = append(contents[key], memoryPageIndexHolding{
				slot: record.slot, versionAllocator: index.allocators.values[record.allocator],
				versionSequence: record.versionSequence, references: record.references,
				location: index.location(record), holders: record.holders,
			})
		}
	}
	return contents
}

// The page index answers as a map of each page and place to its holders
// does, through any holds and releases, one at a time or several together,
// giving a page's places in order, and lets go of the allocators and chunks
// no record names.
func TestMemoryPageIndexMatchesAMap(t *testing.T) {
	type key struct {
		identity MemoryPageIdentity
		location MemoryPageLocation
	}
	type held struct {
		location MemoryPageLocation
		holders  uint32
	}
	rng := rand.New(rand.NewSource(1))
	identities := make([]MemoryPageIdentity, 64)
	for i := range identities {
		identities[i] = MemoryPageIdentity{
			LogicalAllocator: [16]byte{byte(1 + i%2)}, LogicalSequence: uint64(rng.Intn(600)),
			VersionAllocator: [16]byte{byte(1 + rng.Intn(3))}, VersionSequence: uint64(rng.Intn(4)), References: uint64(1 + rng.Intn(2)),
		}
	}
	locations := make([]MemoryPageLocation, 12)
	for i := range locations {
		locations[i] = MemoryPageLocation{Chunk: ObjectID{Snapshot: SnapshotID(1 + rng.Intn(3)), Kind: ObjectKindMemoryChunk, Ordinal: uint64(1 + rng.Intn(4))}, Page: uint8(rng.Intn(3)), Huge: rng.Intn(4) == 0}
	}
	// The place with no chunk, which a page may have too.
	locations[0] = MemoryPageLocation{}
	index := newMemoryPageIndex()
	model := make(map[key]uint32)
	check := func(step int) {
		// Each block's records are in order, each place of a page once.
		for _, block := range index.blocks {
			for r := 1; r < len(block.records); r++ {
				record := &block.records[r]
				probe := memoryPageProbe{
					slot: record.slot, versionAllocator: index.allocators.values[record.allocator],
					versionSequence: record.versionSequence, references: record.references, location: index.location(record),
				}
				if index.compare(&block.records[r-1], &probe) >= 0 {
					t.Fatalf("step %d: a block's record %d is not after the one before it", step, r)
				}
			}
		}
		for i := range identities {
			var want []held
			for k, holders := range model {
				if k.identity == identities[i] {
					want = append(want, held{k.location, holders})
				}
			}
			sort.Slice(want, func(a, b int) bool {
				if c := compareObjectIDs(want[a].location.Chunk, want[b].location.Chunk); c != 0 {
					return c < 0
				}
				return want[a].location.Page < want[b].location.Page
			})
			records := index.holdings(&identities[i])
			got := make([]held, 0, len(records))
			for r := range records {
				got = append(got, held{index.location(&records[r]), records[r].holders})
			}
			if len(want) == 0 && len(got) == 0 {
				continue
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("step %d: page %+v is held %+v, want %+v", step, identities[i], got, want)
			}
		}
	}
	for step := 0; step < 30000; step++ {
		k := key{identities[rng.Intn(len(identities))], locations[rng.Intn(len(locations))]}
		switch rng.Intn(4) {
		case 0:
			index.hold(&k.identity, k.location)
			model[k]++
		case 1:
			if model[k] != 0 {
				index.release(&k.identity, k.location)
				if model[k]--; model[k] == 0 {
					delete(model, k)
				}
			}
		case 2:
			// Several pages released together, as a table's are: held or
			// not, some more than once, of blocks in a row or not.
			batch := make([]MemoryTableEntry, 1+rng.Intn(8))
			for i := range batch {
				k := key{identities[rng.Intn(len(identities))], locations[rng.Intn(len(locations))]}
				if i != 0 && rng.Intn(4) == 0 {
					k.identity = batch[i-1].Identity
				}
				batch[i] = MemoryTableEntry{Identity: k.identity, Location: k.location}
			}
			if rng.Intn(2) == 0 {
				sort.Slice(batch, func(a, b int) bool {
					if c := bytes.Compare(batch[a].Identity.LogicalAllocator[:], batch[b].Identity.LogicalAllocator[:]); c != 0 {
						return c < 0
					}
					return batch[a].Identity.LogicalSequence < batch[b].Identity.LogicalSequence
				})
			}
			index.releaseAll(batch)
			for _, entry := range batch {
				k := key{entry.Identity, entry.Location}
				if model[k] != 0 {
					if model[k]--; model[k] == 0 {
						delete(model, k)
					}
				}
			}
		case 3:
			// Several pages held together, as a table's are: some more than
			// once, of blocks in a row or not, in order or not.
			batch := make([]MemoryTableEntry, 1+rng.Intn(8))
			for i := range batch {
				k := key{identities[rng.Intn(len(identities))], locations[rng.Intn(len(locations))]}
				if i != 0 && rng.Intn(4) == 0 {
					k = key{batch[i-1].Identity, batch[i-1].Location}
				}
				batch[i] = MemoryTableEntry{Identity: k.identity, Location: k.location}
			}
			if rng.Intn(2) == 0 {
				sort.Slice(batch, func(a, b int) bool {
					if c := bytes.Compare(batch[a].Identity.LogicalAllocator[:], batch[b].Identity.LogicalAllocator[:]); c != 0 {
						return c < 0
					}
					return batch[a].Identity.LogicalSequence < batch[b].Identity.LogicalSequence
				})
			}
			index.holdAll(batch)
			for _, entry := range batch {
				model[key{entry.Identity, entry.Location}]++
			}
		}
		if step%97 == 0 {
			check(step)
		}
	}
	check(30000)
	for k, holders := range model {
		for ; holders != 0; holders-- {
			index.release(&k.identity, k.location)
		}
	}
	if len(index.blocks) != 0 || len(index.allocators.indexes) != 0 || len(index.chunks.indexes) != 0 {
		t.Fatalf("emptied, the index holds %d blocks, %d allocators and %d chunks", len(index.blocks), len(index.allocators.indexes), len(index.chunks.indexes))
	}
}

// A table's pages held at once go into the page index as held one at a
// time do: those of a whole block, and of a block that holds other versions
// of them, in order or not, some listed twice.
func TestMemoryPageIndexHoldsTablesAtOnce(t *testing.T) {
	table := func(version uint64, chunk ObjectID, twice, reverse bool) []MemoryTableEntry {
		entries := make([]MemoryTableEntry, 0, PagesPerMemoryTable+PagesPerMemoryTable/3)
		for slot := 0; slot < PagesPerMemoryTable; slot++ {
			// The table spans two blocks: its pages are of 128 to 383.
			sequence := uint64(128 + slot)
			entry := MemoryTableEntry{
				Slot:     uint8(slot),
				Identity: MemoryPageIdentity{LogicalAllocator: [16]byte{1}, LogicalSequence: sequence, VersionAllocator: [16]byte{2}, VersionSequence: version<<32 | sequence, References: 1},
				Location: MemoryPageLocation{Chunk: chunk, Page: uint8(slot)},
			}
			entries = append(entries, entry)
			if twice && slot%3 == 0 {
				entries = append(entries, entry)
			}
		}
		if reverse {
			slices.Reverse(entries)
		}
		return entries
	}
	chunk := func(ordinal uint64) ObjectID {
		return ObjectID{Snapshot: 1, Kind: ObjectKindMemoryChunk, Ordinal: ordinal}
	}
	tables := [][]MemoryTableEntry{
		table(1, chunk(1), false, false),
		table(2, chunk(2), false, false), // Every page rewritten.
		table(1, chunk(1), false, false), // Shared whole.
		table(2, chunk(3), true, false),  // Elsewhere, some twice.
		table(3, chunk(4), true, true),   // Rewritten again, backwards.
		table(1, chunk(1), false, true),
	}
	batched, single := newMemoryPageIndex(), newMemoryPageIndex()
	type record struct {
		slot            uint8
		versionSequence uint64
		location        MemoryPageLocation
		holders         uint32
	}
	records := func(index *memoryPageIndex) map[memoryPageBlockKey][]record {
		blocks := make(map[memoryPageBlockKey][]record)
		for key, block := range index.blocks {
			for r := range block.records {
				blocks[key] = append(blocks[key], record{block.records[r].slot, block.records[r].versionSequence, index.location(&block.records[r]), block.records[r].holders})
			}
		}
		return blocks
	}
	for i, entries := range tables {
		batched.holdAll(entries)
		for _, entry := range entries {
			single.hold(&entry.Identity, entry.Location)
		}
		if got, want := records(batched), records(single); !reflect.DeepEqual(got, want) {
			t.Fatalf("after table %d, the index holds %+v, want %+v", i, got, want)
		}
	}
	for _, entries := range tables {
		batched.releaseAll(entries)
	}
	if len(batched.blocks) != 0 || len(batched.allocators.indexes) != 0 || len(batched.chunks.indexes) != 0 {
		t.Fatalf("emptied, the index holds %d blocks, %d allocators and %d chunks", len(batched.blocks), len(batched.allocators.indexes), len(batched.chunks.indexes))
	}
}

// An object removed and installed again while a sync of names is under way
// stays to be synced, though the sync began with it; and the store lets go
// of its record of names once it is empty.
func TestUnsyncedNameReinstalledDuringSync(t *testing.T) {
	store, err := OpenLocalDataStore(filepath.Join(t.TempDir(), "objects"))
	if err != nil {
		t.Fatal(err)
	}
	id := ObjectID{Snapshot: 1, Kind: ObjectKindMemoryChunk, Ordinal: 1}
	store.noteUnsyncedName(id)
	syncing := store.unsyncedNamesOf([]ObjectID{id})
	store.forgetUnsyncedName(id)
	if store.unsyncedNames != nil {
		t.Fatalf("an empty record of unsynced names is kept: %v", store.unsyncedNames)
	}
	store.noteUnsyncedName(id)
	store.forgetSyncedNames(syncing)
	if _, ok := store.unsyncedNames[id]; !ok {
		t.Fatal("a sync that began before the object was installed again forgot its name")
	}
	store.forgetSyncedNames(store.unsyncedNamesOf([]ObjectID{id}))
	if store.unsyncedNames != nil {
		t.Fatalf("names synced, the record is kept: %v", store.unsyncedNames)
	}
}

// The cached chunks of a retired origin go when the cache next looks, with
// their directories; a live origin's stay, and so do the graph's own.
func TestEvictDeadCachedChunks(t *testing.T) {
	for _, byDescriptor := range []bool{false, true} {
		graph := openTestStore(t)
		root := filepath.Join(t.TempDir(), "objects")
		data, err := OpenLocalDataStore(root)
		if err != nil {
			t.Fatal(err)
		}
		if byDescriptor {
			directory, err := os.Open(root)
			if err != nil {
				t.Fatal(err)
			}
			data, err = OpenLocalDataStoreFD(directory)
			directory.Close()
			if err != nil {
				t.Fatal(err)
			}
		}
		own, err := graph.AllocateWorking()
		if err != nil {
			t.Fatal(err)
		}
		live, retired := own+100, own+200
		data.EnableMemoryChunkCache(func(origin SnapshotID) bool { return origin == retired || origin == own })
		path := func(id ObjectID) string {
			relative, err := objectRelativePath(id)
			if err != nil {
				t.Fatal(err)
			}
			return filepath.Join(root, relative)
		}
		exists := func(name string) bool {
			_, err := os.Stat(name)
			return err == nil
		}
		var liveChunks, retiredChunks []ObjectID
		for ordinal := uint64(1); ordinal <= 3; ordinal++ {
			liveChunks = append(liveChunks, ObjectID{Snapshot: live, Kind: ObjectKindMemoryChunk, Ordinal: ordinal})
			retiredChunks = append(retiredChunks, ObjectID{Snapshot: retired, Kind: ObjectKindMemoryChunk, Ordinal: ordinal * 300})
		}
		ownChunk := ObjectID{Snapshot: own, Kind: ObjectKindMemoryChunk, Ordinal: 1}
		for _, id := range append(append(append([]ObjectID(nil), liveChunks...), retiredChunks...), ownChunk) {
			if err := data.Install(id, strings.NewReader("chunk"), 5); err != nil {
				t.Fatal(err)
			}
		}
		removed, err := data.EvictDeadCachedChunks(graph)
		if err != nil || removed != len(retiredChunks) {
			t.Fatalf("evicted %d, %v; want the %d chunks of the retired origin", removed, err, len(retiredChunks))
		}
		for _, id := range retiredChunks {
			if exists(path(id)) {
				t.Fatalf("the retired origin's chunk %v remains", id)
			}
		}
		if exists(filepath.Dir(filepath.Dir(path(retiredChunks[0])))) {
			t.Fatal("the retired origin's directory remains")
		}
		for _, id := range append(liveChunks, ownChunk) {
			if !exists(path(id)) {
				t.Fatalf("chunk %v of a live or the graph's own origin was evicted", id)
			}
		}
		if err := data.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

// A closed graph's cached state is forgotten once nothing has opened it for
// the idle time given.
func TestExpireGraphStates(t *testing.T) {
	graphStates.mu.Lock()
	graphStates.entries = make(map[graphFileIdentity]*cachedGraphState)
	graphStates.objects = 0
	graphStates.mu.Unlock()
	dir := filepath.Join(t.TempDir(), "graph")
	graph, err := OpenExternallyCoordinated(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := graph.BeginExternalTransaction(); err != nil {
		t.Fatal(err)
	}
	origin, err := graph.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := graph.CreateObject(origin, "build/one", ObjectKindFile, []byte{1}, nil); err != nil {
		t.Fatal(err)
	}
	if err := graph.CheckpointExternallyCoordinated(); err != nil {
		t.Fatal(err)
	}
	if err := graph.EndExternalTransaction(); err != nil {
		t.Fatal(err)
	}
	if err := graph.Close(); err != nil {
		t.Fatal(err)
	}
	cached := func() int {
		graphStates.mu.Lock()
		defer graphStates.mu.Unlock()
		return len(graphStates.entries)
	}
	if cached() != 1 {
		t.Fatalf("%d states cached, want the closed graph's", cached())
	}
	if expired := ExpireGraphStates(time.Minute); expired != 0 || cached() != 1 {
		t.Fatalf("a state cached a moment ago expired: %d objects, %d left", expired, cached())
	}
	graphStates.mu.Lock()
	for _, entry := range graphStates.entries {
		entry.cachedAt = time.Now().Add(-2 * time.Minute)
	}
	graphStates.mu.Unlock()
	if expired := ExpireGraphStates(time.Minute); expired == 0 || cached() != 0 {
		t.Fatalf("an idle state did not expire: %d objects, %d left", expired, cached())
	}
	graphStates.mu.Lock()
	objects := graphStates.objects
	graphStates.mu.Unlock()
	if objects != 0 {
		t.Fatalf("the cache counts %d objects with no state", objects)
	}
}

// A graph's version holds while nothing commits, and no longer once a store
// commits, this one or another, or a checkpoint starts a generation: also
// after a commit that leaves the journal's modification time as it was, as
// two commits within a tick of the host's clock do, and, to a journal written
// ahead, its size.
func TestGraphUnchanged(t *testing.T) {
	for _, sized := range []bool{false, true} {
		t.Run(fmt.Sprintf("sized=%t", sized), func(t *testing.T) {
			testGraphUnchanged(t, sized)
		})
	}
}

func testGraphUnchanged(t *testing.T, sized bool) {
	dir := filepath.Join(t.TempDir(), "graph")
	if sized {
		store, err := Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		allocate(t, store, 1)
		generation := store.generation
		if err := store.Close(); err != nil {
			t.Fatal(err)
		}
		dir = sizedGraph(t, dir, generation, nil)
	}
	graph, err := OpenExternallyCoordinated(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer graph.Close()
	if graph.sizedJournal != sized {
		t.Fatalf("the graph's journal is sized: %t, want %t", graph.sizedJournal, sized)
	}
	version := func(store *Store) GraphVersion {
		t.Helper()
		v, err := store.Version()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	unchanged := func(v GraphVersion) bool {
		t.Helper()
		ok, err := GraphUnchanged(dir, v)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	// commit has store commit, and sets the journal's modification time
	// back to what it was.
	commit := func(store *Store) {
		t.Helper()
		journal := filepath.Join(dir, graphJournalName(store.generation))
		before, err := os.Stat(journal)
		if err != nil {
			t.Fatal(err)
		}
		withExternalTransaction(t, store, func() { allocate(t, store, 1) })
		after, err := os.Stat(journal)
		if err != nil {
			t.Fatal(err)
		}
		if !sized && after.Size() != before.Size() {
			t.Fatalf("the journal written ahead grew from %d to %d bytes", before.Size(), after.Size())
		}
		if err := os.Chtimes(journal, before.ModTime(), before.ModTime()); err != nil {
			t.Fatal(err)
		}
	}
	first := version(graph)
	// A check leaves the version as it was.
	for i := 0; i < 2; i++ {
		if !unchanged(first) {
			t.Fatalf("check %d: a graph nothing committed to changed", i)
		}
	}
	other, err := OpenExternallyCoordinated(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	commit(other)
	if unchanged(first) {
		t.Fatal("another store's commit left the graph's version as it was")
	}
	if !unchanged(version(other)) {
		t.Fatal("the graph changed after the other store's commit")
	}
	commit(graph)
	committed := version(graph)
	if unchanged(first) || !unchanged(committed) {
		t.Fatal("the store's own commit was not the graph's last")
	}
	withExternalTransaction(t, graph, func() {
		if err := graph.CheckpointExternallyCoordinated(); err != nil {
			t.Fatal(err)
		}
	})
	if unchanged(committed) {
		t.Fatal("a checkpoint left the graph's version as it was")
	}
	if !unchanged(version(graph)) {
		t.Fatal("the graph changed after its checkpoint")
	}
	if _, err := GraphUnchanged(filepath.Join(t.TempDir(), "absent"), committed); err == nil {
		t.Fatal("an absent graph has a version")
	}
}

// BenchmarkOpenFilesystemGraph opens, with nothing cached, the graph of a
// filesystem of 100,000 files in 100 directories: checkpointed, and as the
// journal of its creation holds it.
func BenchmarkOpenFilesystemGraph(b *testing.B) {
	for _, checkpointed := range []bool{true, false} {
		name := "journal"
		if checkpointed {
			name = "checkpoint"
		}
		b.Run(name, func(b *testing.B) {
			dir := filepath.Join(b.TempDir(), "graph")
			objects, checkpoint, journal := createFilesystemGraph(b, dir, 100000, checkpointed)
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				ExpireGraphStates(-1)
				b.StartTimer()
				reopened, err := Open(dir)
				if err != nil {
					b.Fatal(err)
				}
				b.StopTimer()
				if err := reopened.Close(); err != nil {
					b.Fatal(err)
				}
				b.StartTimer()
			}
			b.ReportMetric(float64(objects), "objects")
			b.ReportMetric(float64(checkpoint), "checkpoint-bytes")
			b.ReportMetric(float64(journal), "journal-bytes")
		})
	}
}

// BenchmarkCheckpointFilesystemGraph checkpoints the graph of a filesystem
// of 200,000 files, as a repository does when its journal has outgrown the
// last checkpoint, with the graph's lock held: its encoding alone, and the
// whole checkpoint, written and synced.
func BenchmarkCheckpointFilesystemGraph(b *testing.B) {
	dir := filepath.Join(b.TempDir(), "graph")
	createFilesystemGraph(b, dir, 200000, false)
	store, err := Open(dir)
	if err != nil {
		b.Fatal(err)
	}
	defer store.Close()
	b.Run("encode", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			data, err := encodeGraphCheckpoint(&store.state)
			if err != nil {
				b.Fatal(err)
			}
			b.SetBytes(int64(len(data)))
		}
	})
	b.Run("checkpoint", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			if err := store.Checkpoint(); err != nil {
				b.Fatal(err)
			}
		}
		b.ReportMetric(float64(store.checkpointBytes), "checkpoint-bytes")
	})
}

// createFilesystemGraph makes at dir the graph of a filesystem of files files
// in 100 directories, 1,024 files a transaction, and checkpoints it if asked.
// It returns the graph's objects and the sizes of its checkpoint and journal.
func createFilesystemGraph(b *testing.B, dir string, files int, checkpointed bool) (int, int64, int64) {
	const batch, directories = 1024, 100
	store, err := Open(dir)
	if err != nil {
		b.Fatal(err)
	}
	origin, err := store.AllocateWorking()
	if err != nil {
		b.Fatal(err)
	}
	operations := []FilesystemOperation{{PutInode: &InodeRecord{Number: 1, Type: "directory", Mode: 0755, Nlink: 2 + directories}}}
	for d := uint64(0); d < directories; d++ {
		operations = append(operations,
			FilesystemOperation{PutInode: &InodeRecord{Number: 2 + d, Type: "directory", Mode: 0755, Nlink: 2}},
			FilesystemOperation{PutEntry: &DirectoryEntryRecord{Parent: 1, Name: fmt.Sprintf("dir-%03d", d), Inode: 2 + d}})
	}
	if _, err := store.ApplyFilesystem(origin, "branch/main", operations); err != nil {
		b.Fatal(err)
	}
	for created := 0; created < files; created += batch {
		count := min(batch, files-created)
		kinds := make([]ObjectKind, count)
		for i := range kinds {
			kinds[i] = ObjectKindFile
		}
		ids, err := store.ReserveObjects(origin, kinds)
		if err != nil {
			b.Fatal(err)
		}
		reserved := make([]ReservedObject, count)
		pins := make([]string, count)
		operations := make([]FilesystemOperation, 0, 2*count)
		for i, id := range ids {
			file := created + i
			number := uint64(2 + directories + file)
			pins[i] = fmt.Sprintf("file-%d", file)
			reserved[i] = ReservedObject{ID: id, Pin: pins[i], BulkLength: 4096}
			operations = append(operations,
				FilesystemOperation{PutInode: &InodeRecord{Number: number, Type: "regular", Mode: 0644, Nlink: 1, Size: 4096, File: id, MtimeNsec: int64(file)}},
				FilesystemOperation{PutEntry: &DirectoryEntryRecord{Parent: 2 + uint64(file%directories), Name: fmt.Sprintf("file-%06d", file), Inode: number}})
		}
		if err := store.CommitReservedObjects(reserved); err != nil {
			b.Fatal(err)
		}
		if _, err := store.ApplyFilesystemAndReleasePins(origin, "branch/main", operations, pins); err != nil {
			b.Fatal(err)
		}
	}
	if checkpointed {
		if err := store.Checkpoint(); err != nil {
			b.Fatal(err)
		}
	}
	objects, checkpoint, journal := len(store.state.Objects), store.checkpointBytes, store.journalEnd
	if err := store.Close(); err != nil {
		b.Fatal(err)
	}
	return objects, checkpoint, journal
}

// BenchmarkCreateFiles creates b.N files in a graph embedded in a repository,
// as a repository does: in transactions of 128 files, each file's object
// published before the transaction that names it, and the graph checkpointed
// when due. It reports the bytes of journal and checkpoint written per file,
// and how long opening the graph then takes, with nothing cached.
func BenchmarkCreateFiles(b *testing.B) {
	const batch, directories = 128, 100
	dir := filepath.Join(b.TempDir(), "graph")
	store, err := OpenExternallyCoordinated(dir)
	if err != nil {
		b.Fatal(err)
	}
	transaction := func(body func() error) {
		if err := store.BeginExternalTransaction(); err != nil {
			b.Fatal(err)
		}
		if err := body(); err != nil {
			b.Fatal(err)
		}
		if err := store.EndExternalTransaction(); err != nil {
			b.Fatal(err)
		}
	}
	var origin SnapshotID
	transaction(func() error {
		origin, err = store.AllocateWorking()
		if err != nil {
			return err
		}
		operations := []FilesystemOperation{{PutInode: &InodeRecord{Number: 1, Type: "directory", Mode: 0755, Nlink: 2 + directories}}}
		for d := uint64(0); d < directories; d++ {
			operations = append(operations,
				FilesystemOperation{PutInode: &InodeRecord{Number: 2 + d, Type: "directory", Mode: 0755, Nlink: 2}},
				FilesystemOperation{PutEntry: &DirectoryEntryRecord{Parent: 1, Name: fmt.Sprintf("dir-%03d", d), Inode: 2 + d}})
		}
		_, err := store.ApplyFilesystem(origin, "branch/main", operations)
		return err
	})
	var written int64
	b.ResetTimer()
	for created := 0; created < b.N; created += batch {
		count := min(batch, b.N-created)
		transaction(func() error {
			kinds := make([]ObjectKind, count)
			for i := range kinds {
				kinds[i] = ObjectKindFile
			}
			ids, err := store.ReserveObjects(origin, kinds)
			if err != nil {
				return err
			}
			reserved := make([]ReservedObject, count)
			pins := make([]string, count)
			operations := make([]FilesystemOperation, 0, 2*count)
			for i, id := range ids {
				file := created + i
				number := uint64(2 + directories + file)
				pins[i] = fmt.Sprintf("file-%d", file)
				reserved[i] = ReservedObject{ID: id, Pin: pins[i], BulkLength: 4096}
				operations = append(operations,
					FilesystemOperation{PutInode: &InodeRecord{Number: number, Type: "regular", Mode: 0644, Nlink: 1, Size: 4096, File: id, MtimeNsec: int64(file)}},
					FilesystemOperation{PutEntry: &DirectoryEntryRecord{Parent: 2 + uint64(file%directories), Name: fmt.Sprintf("file-%06d", file), Inode: number}})
			}
			if err := store.CommitReservedObjects(reserved); err != nil {
				return err
			}
			if _, err := store.ApplyFilesystemAndReleasePins(origin, "branch/main", operations, pins); err != nil {
				return err
			}
			if store.CheckpointDue(8 << 20) {
				written += store.journalEnd
				if err := store.CheckpointExternallyCoordinated(); err != nil {
					return err
				}
				written += store.checkpointBytes
			}
			return nil
		})
	}
	b.StopTimer()
	written += store.journalEnd
	b.ReportMetric(float64(written)/float64(b.N), "bytes/file")
	if err := store.Close(); err != nil {
		b.Fatal(err)
	}
	ExpireGraphStates(-1)
	start := time.Now()
	reopened, err := OpenExternallyCoordinated(dir)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportMetric(float64(time.Since(start).Milliseconds()), "open-ms")
	reopened.Close()
}

// SyncConcurrent syncs the journal without holding the store. A journal that
// a checkpoint retires meanwhile counts as synced, and leaves the store
// usable: the checkpoint made durable what it held.
func TestSyncConcurrentAcrossACheckpoint(t *testing.T) {
	store, err := OpenExternallyCoordinated(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	withExternalTransaction(t, store, func() {
		if _, err := store.AllocateWorking(); err != nil {
			t.Fatal(err)
		}
	})
	if err := store.SyncConcurrent(); err != nil {
		t.Fatalf("SyncConcurrent: %v", err)
	}
	store.mu.RLock()
	retired := store.journal
	store.mu.RUnlock()
	if err := store.CheckpointExternallyCoordinated(); err != nil {
		t.Fatal(err)
	}
	if err := store.syncJournal(retired); err != nil {
		t.Fatalf("syncing the journal that a checkpoint retired: %v", err)
	}
	store.mu.RLock()
	poisoned := store.poisoned
	store.mu.RUnlock()
	if poisoned != nil {
		t.Fatalf("a retired journal poisoned the store: %v", poisoned)
	}
	withExternalTransaction(t, store, func() {
		if _, err := store.AllocateWorking(); err != nil {
			t.Fatal(err)
		}
	})
	if err := store.SyncConcurrent(); err != nil {
		t.Fatalf("SyncConcurrent after the checkpoint: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if err := store.SyncConcurrent(); err == nil || !strings.Contains(err.Error(), "closed") {
		t.Fatalf("SyncConcurrent of a closed store = %v, want an error saying it is closed", err)
	}
}
