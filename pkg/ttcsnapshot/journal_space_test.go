// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ttcsnapshot

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// journalFile reads the journal of store's generation.
func journalFile(t *testing.T, dir string, generation uint64) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, graphJournalName(generation)))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// journalRecordsEnd returns where the records of a journal written ahead
// end: at the zero word after them.
func journalRecordsEnd(t *testing.T, data []byte) int {
	t.Helper()
	at := journalStart
	for !bytes.Equal(data[at:at+journalFrameBytes], make([]byte, journalFrameBytes)) {
		at += journalFrameBytes + int(binary.BigEndian.Uint32(data[at:]))
		if at+journalFrameBytes > len(data) {
			t.Fatalf("journal records run past its %d bytes", len(data))
		}
	}
	return at
}

func journalSyncedEnd(data []byte) int64 {
	return int64(binary.BigEndian.Uint64(data[len(journalHeader):]))
}

// copyGraph copies the graph in dir to a new directory, changing the files
// change names, and returns the directory. A new directory is a graph this
// process has not cached the state of.
func copyGraph(t *testing.T, dir string, change map[string][]byte) string {
	t.Helper()
	files := readGraphTestFiles(t, dir)
	for name, data := range change {
		files[name] = data
	}
	copied := filepath.Join(t.TempDir(), "graph")
	if err := os.Mkdir(copied, 0700); err != nil {
		t.Fatal(err)
	}
	writeGraphTestFiles(t, copied, files)
	return copied
}

func allocate(t *testing.T, store *Store, n int) {
	t.Helper()
	for range n {
		if _, err := store.AllocateWorking(); err != nil {
			t.Fatal(err)
		}
	}
}

// A record appended overwrites space written ahead: the journal's file keeps
// its size until its records need more, and then grows by as much as it
// holds.
func TestJournalAppendsKeepItsFileSize(t *testing.T) {
	dir := t.TempDir()
	store, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	allocate(t, store, 50)
	data := journalFile(t, dir, store.generation)
	if len(data) != journalSpaceMin {
		t.Fatalf("journal of 50 records is %d bytes, want %d", len(data), journalSpaceMin)
	}
	end := journalRecordsEnd(t, data)
	if int64(end) != store.journalEnd || end <= journalStart {
		t.Fatalf("records end at %d, the store's at %d", end, store.journalEnd)
	}
	// Each commit of a store of its own is synced, and noted.
	if synced := journalSyncedEnd(data); synced != store.journalEnd {
		t.Fatalf("journal noted %d synced, its records end at %d", synced, store.journalEnd)
	}
	origin, err := store.AllocateWorking()
	if err != nil {
		t.Fatal(err)
	}
	for index := 0; store.journalEnd < journalSpaceMin; index++ {
		if _, err := store.CreateObject(origin, fmt.Sprintf("big/%d", index), ObjectKindMetadata, bytes.Repeat([]byte{byte(index)}, 16<<10), nil); err != nil {
			t.Fatal(err)
		}
	}
	data = journalFile(t, dir, store.generation)
	if len(data) != 2*journalSpaceMin || journalRecordsEnd(t, data) != int(store.journalEnd) {
		t.Fatalf("journal of %d bytes of records is %d bytes, want %d", store.journalEnd, len(data), 2*journalSpaceMin)
	}
	want := store.Inspect()
	reopened, err := Open(copyGraph(t, dir, nil))
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if got := reopened.Inspect(); !reflect.DeepEqual(got, want) {
		t.Fatalf("reopened graph differs:\n got %+v\nwant %+v", got, want)
	}
}

// sizedGraph returns a copy of the graph in dir as a build before journals
// written ahead kept it: its head of sizedJournalFormatVersion, its journal
// the same records after sizedJournalHeader, and then tail.
func sizedGraph(t *testing.T, dir string, generation uint64, tail []byte) string {
	t.Helper()
	data := journalFile(t, dir, generation)
	sized := append([]byte(sizedJournalHeader), data[journalStart:journalRecordsEnd(t, data)]...)
	return copyGraph(t, dir, map[string][]byte{
		graphJournalName(generation): append(sized, tail...),
		headFileName:                 []byte(fmt.Sprintf("{\"version\":%d,\"generation\":%d}\n", sizedJournalFormatVersion, generation)),
	})
}

// A graph of the previous format, whose journal ends at its file's end, is
// read as it is and appended to as it was, and its next generation is
// written ahead.
func TestSizedJournalGraphIsReadAndCheckpointedAhead(t *testing.T) {
	dir := t.TempDir()
	store, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	allocate(t, store, 5)
	generation, want := store.generation, store.Inspect()
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	var cut [4]byte
	binary.BigEndian.PutUint32(cut[:], 100)
	sizedDir := sizedGraph(t, dir, generation, append(cut[:], "partial"...))

	store, err = Open(sizedDir)
	if err != nil {
		t.Fatal(err)
	}
	if !store.sizedJournal {
		t.Fatal("a sized journal was read as one written ahead")
	}
	if got := store.Inspect(); !reflect.DeepEqual(got, want) {
		t.Fatalf("sized graph differs:\n got %+v\nwant %+v", got, want)
	}
	data := journalFile(t, sizedDir, generation)
	if string(data[:len(sizedJournalHeader)]) != sizedJournalHeader || int64(len(data)) != store.journalEnd {
		t.Fatalf("sized journal of %d bytes after recovery, its records end at %d", len(data), store.journalEnd)
	}
	allocate(t, store, 3)
	if data = journalFile(t, sizedDir, generation); int64(len(data)) != store.journalEnd {
		t.Fatalf("sized journal of %d bytes after appends, its records end at %d", len(data), store.journalEnd)
	}
	want = store.Inspect()

	// Another store reads what it appends, by its size.
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	external := sizedGraph(t, dir, generation, nil)
	writer, err := OpenExternallyCoordinated(external)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	reader, err := OpenExternallyCoordinated(external)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	withExternalTransaction(t, writer, func() { allocate(t, writer, 2) })
	if err := reader.Reload(); err != nil {
		t.Fatal(err)
	}
	if got, want := reader.Inspect(), writer.Inspect(); !reflect.DeepEqual(got, want) {
		t.Fatalf("reader of a sized journal differs from its writer:\n got %+v\nwant %+v", got, want)
	}

	store, err = Open(sizedDir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if got := store.Inspect(); !reflect.DeepEqual(got, want) {
		t.Fatalf("reopened sized graph differs:\n got %+v\nwant %+v", got, want)
	}
	if err := store.Checkpoint(); err != nil {
		t.Fatal(err)
	}
	head, err := os.ReadFile(filepath.Join(sizedDir, headFileName))
	if err != nil {
		t.Fatal(err)
	}
	if want := fmt.Sprintf("{\"version\":%d,\"generation\":%d}\n", formatVersion, generation+1); string(head) != want {
		t.Fatalf("head after a checkpoint is %q, want %q", head, want)
	}
	data = journalFile(t, sizedDir, generation+1)
	if store.sizedJournal || len(data) != journalSpaceMin || string(data[:len(journalHeader)]) != journalHeader {
		t.Fatalf("checkpointed journal: sized %t, %d bytes, header %q", store.sizedJournal, len(data), data[:len(journalHeader)])
	}
	allocate(t, store, 2)
	if data = journalFile(t, sizedDir, generation+1); len(data) != journalSpaceMin || journalRecordsEnd(t, data) != int(store.journalEnd) {
		t.Fatalf("journal written ahead after appends: %d bytes, records end at %d", len(data), store.journalEnd)
	}
}

// Past a lost record a host may have written records back: they are cleared
// before any record follows, by the store that opens the graph, or, if it
// may not write it then, by its next append.
func TestJournalSpacePastRecordsIsCleared(t *testing.T) {
	dir := t.TempDir()
	store, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	allocate(t, store, 1)
	first := store.Inspect()
	firstEnd := store.journalEnd
	allocate(t, store, 1)
	generation := store.generation
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	data := journalFile(t, dir, generation)
	end := journalRecordsEnd(t, data)
	lost := append([]byte(nil), data[firstEnd:end]...)
	// The second record lost, written back further on.
	damaged := append([]byte(nil), data...)
	copy(damaged[firstEnd:end], make([]byte, end-int(firstEnd)))
	copy(damaged[end+100:], lost)
	binary.BigEndian.PutUint64(damaged[len(journalHeader):], uint64(journalStart))
	change := map[string][]byte{graphJournalName(generation): damaged}

	opened, err := Open(copyGraph(t, dir, change))
	if err != nil {
		t.Fatal(err)
	}
	if got := opened.Inspect(); !reflect.DeepEqual(got, first) {
		t.Fatalf("graph with a record lost differs:\n got %+v\nwant %+v", got, first)
	}
	if data := journalFile(t, opened.dir, generation); !bytes.Equal(data[firstEnd:], make([]byte, len(data)-int(firstEnd))) {
		t.Fatal("an exclusive open left records past the lost one")
	}
	if err := opened.Close(); err != nil {
		t.Fatal(err)
	}

	externalDir := copyGraph(t, dir, change)
	external, err := OpenExternallyCoordinated(externalDir)
	if err != nil {
		t.Fatal(err)
	}
	defer external.Close()
	if !external.journalTailDirty {
		t.Fatal("an external open did not note the records past the lost one")
	}
	withExternalTransaction(t, external, func() { allocate(t, external, 1) })
	want := external.Inspect()
	data = journalFile(t, externalDir, generation)
	if end := journalRecordsEnd(t, data); !bytes.Equal(data[end:], make([]byte, len(data)-end)) {
		t.Fatal("an append left records past its own")
	}
	reopened, err := Open(copyGraph(t, externalDir, nil))
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if got := reopened.Inspect(); !reflect.DeepEqual(got, want) {
		t.Fatalf("reopened graph differs:\n got %+v\nwant %+v", got, want)
	}
}

// A record that a sync made durable is whole after any crash: one damaged
// before the journal's synced end is refused, where one after it is a record
// a crash cut short.
func TestJournalDamageBeforeSyncedEndIsRefused(t *testing.T) {
	dir := t.TempDir()
	store, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	before := store.Inspect()
	allocate(t, store, 3)
	generation := store.generation
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	data := journalFile(t, dir, generation)
	damaged := append([]byte(nil), data...)
	damaged[journalStart+journalFrameBytes] ^= 0xff
	if _, err := Open(copyGraph(t, dir, map[string][]byte{graphJournalName(generation): damaged})); err == nil || !strings.Contains(err.Error(), "damaged") {
		t.Fatalf("a graph whose synced record is damaged opened: %v", err)
	}
	// Synced as far as its start only, as when the note of a later sync was
	// lost.
	binary.BigEndian.PutUint64(damaged[len(journalHeader):], uint64(journalStart))
	opened, err := Open(copyGraph(t, dir, map[string][]byte{graphJournalName(generation): damaged}))
	if err != nil {
		t.Fatal(err)
	}
	defer opened.Close()
	if got := opened.Inspect(); !reflect.DeepEqual(got, before) {
		t.Fatalf("graph whose unsynced records a crash cut differs:\n got %+v\nwant %+v", got, before)
	}
}

// A store sees another's appends by the word at its records' end, and a
// writer that crashed appending leaves part of a record there: readers skip
// it, and the next writer clears it.
func TestJournalReadersSeeAppendsAndCrashedWriters(t *testing.T) {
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
	withExternalTransaction(t, writer, func() { allocate(t, writer, 2) })
	if err := reader.Reload(); err != nil {
		t.Fatal(err)
	}
	if reader.journal != journal {
		t.Fatal("same-generation reload reopened the journal instead of replaying its suffix")
	}
	if got, want := reader.Inspect(), writer.Inspect(); !reflect.DeepEqual(got, want) {
		t.Fatalf("reader differs from writer:\n got %+v\nwant %+v", got, want)
	}

	// A writer crashed appending.
	var cut [4]byte
	binary.BigEndian.PutUint32(cut[:], 100)
	if _, err := writer.journal.WriteAt(append(cut[:], "partial"...), writer.journalEnd); err != nil {
		t.Fatal(err)
	}
	before := reader.Inspect()
	if err := reader.Reload(); err != nil {
		t.Fatal(err)
	}
	if got := reader.Inspect(); !reflect.DeepEqual(got, before) {
		t.Fatal("a reader changed over part of a record")
	}
	next, err := OpenExternallyCoordinated(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	withExternalTransaction(t, next, func() { allocate(t, next, 1) })
	data := journalFile(t, dir, next.generation)
	if end := journalRecordsEnd(t, data); int64(end) != next.journalEnd || !bytes.Equal(data[end:], make([]byte, len(data)-end)) {
		t.Fatal("the next writer left part of a record past its own")
	}
	for _, store := range []*Store{reader, writer} {
		if err := store.Reload(); err != nil {
			t.Fatal(err)
		}
		if got, want := store.Inspect(), next.Inspect(); !reflect.DeepEqual(got, want) {
			t.Fatalf("store differs from the next writer:\n got %+v\nwant %+v", got, want)
		}
	}
}

// An externally-coordinated store syncs at the repository's fences, and notes
// in its journal how far.
func TestJournalSyncNotesTheSyncedEnd(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenExternallyCoordinated(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	withExternalTransaction(t, store, func() { allocate(t, store, 2) })
	if synced := journalSyncedEnd(journalFile(t, dir, store.generation)); synced != int64(journalStart) {
		t.Fatalf("journal noted %d synced before any sync", synced)
	}
	if err := store.Sync(); err != nil {
		t.Fatal(err)
	}
	if synced := journalSyncedEnd(journalFile(t, dir, store.generation)); synced != store.journalEnd {
		t.Fatalf("journal noted %d synced, its records end at %d", synced, store.journalEnd)
	}
	withExternalTransaction(t, store, func() { allocate(t, store, 2) })
	if err := store.SyncConcurrent(); err != nil {
		t.Fatal(err)
	}
	if synced := journalSyncedEnd(journalFile(t, dir, store.generation)); synced != store.journalEnd {
		t.Fatalf("journal noted %d synced concurrently, its records end at %d", synced, store.journalEnd)
	}
}

// failAppends gives store its journal read-only, so that an append fails and
// the zeros meant to take it back fail as well, as a disk that is full can
// refuse both. The function it returns gives the journal back, as freeing
// the disk does.
func failAppends(t *testing.T, store *Store) func() {
	t.Helper()
	readOnly, err := os.Open(filepath.Join(store.dir, graphJournalName(store.generation)))
	if err != nil {
		t.Fatal(err)
	}
	writable := store.journal
	store.journal = readOnly
	return func() {
		store.journal = writable
		readOnly.Close()
	}
}

// writeJournalAt writes data to the journal of store's generation at offset,
// as an append that failed may have.
func writeJournalAt(t *testing.T, store *Store, data []byte, offset int64) {
	t.Helper()
	file, err := os.OpenFile(filepath.Join(store.dir, graphJournalName(store.generation)), os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if _, err := file.WriteAt(data, offset); err != nil {
		t.Fatal(err)
	}
}

// tornRecord is the start of a record, as an append that failed can leave.
func tornRecord() []byte {
	var size [4]byte
	binary.BigEndian.PutUint32(size[:], 100)
	return append(size[:], "partial"...)
}

// failAllocation makes an allocation of store's fail with its rollback, and
// checks the poison it leaves.
func failAllocation(t *testing.T, store *Store) {
	t.Helper()
	allocateFailing := func() {
		if _, err := store.AllocateWorking(); err == nil {
			t.Fatal("an append to a journal that cannot be written succeeded")
		}
	}
	if store.externallyCoordinated {
		withExternalTransaction(t, store, allocateFailing)
	} else {
		allocateFailing()
	}
	if store.poisoned == nil || store.poisoned != store.rollbackPoison {
		t.Fatalf("a failed rollback left the store's poison %v", store.poisoned)
	}
}

// checkReopened checks that a reopened copy of store's graph is store's.
func checkReopened(t *testing.T, store *Store) {
	t.Helper()
	reopened, err := Open(copyGraph(t, store.dir, nil))
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if got, want := reopened.Inspect(), store.Inspect(); !reflect.DeepEqual(got, want) {
		t.Fatalf("reopened graph differs:\n got %+v\nwant %+v", got, want)
	}
}

// checkRecordsEnd checks that the journal of store's generation holds nothing
// but zeros past the store's records.
func checkRecordsEnd(t *testing.T, store *Store) {
	t.Helper()
	data := journalFile(t, store.dir, store.generation)
	if end := journalRecordsEnd(t, data); int64(end) != store.journalEnd || !bytes.Equal(data[end:], make([]byte, len(data)-end)) {
		t.Fatal("an append after recovering left part of the failed record past its own")
	}
}

// An append that fails, and whose rollback fails too, as both can on a full
// disk, leaves the journal holding any of its record. The store stays
// poisoned while it cannot repair the journal, and its next operation once
// it can reloads as reopening it would, and goes on.
func TestJournalRollbackFailureRecovers(t *testing.T) {
	for _, entry := range []struct {
		name string
		call func(*Store) error
	}{
		{"Reload", (*Store).Reload},
		{"ReloadForWrite", (*Store).ReloadForWrite},
		{"BeginExternalTransaction", func(store *Store) error {
			if err := store.BeginExternalTransaction(); err != nil {
				return err
			}
			return store.EndExternalTransaction()
		}},
		{"Sync", (*Store).Sync},
		{"SyncConcurrent", (*Store).SyncConcurrent},
	} {
		t.Run(entry.name, func(t *testing.T) {
			store, err := OpenExternallyCoordinated(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			withExternalTransaction(t, store, func() { allocate(t, store, 2) })
			want := store.Inspect()
			giveBack := failAppends(t, store)
			failAllocation(t, store)
			writeJournalAt(t, store, tornRecord(), store.journalEnd)
			if err := entry.call(store); err == nil {
				t.Fatalf("%s repaired a journal that cannot be written", entry.name)
			}
			if store.poisoned == nil || store.poisoned != store.rollbackPoison {
				t.Fatalf("a failed recovery left the store's poison %v", store.poisoned)
			}
			giveBack()
			if err := entry.call(store); err != nil {
				t.Fatalf("%s once the journal can be written: %v", entry.name, err)
			}
			if store.poisoned != nil {
				t.Fatalf("recovered store is still poisoned: %v", store.poisoned)
			}
			if got := store.Inspect(); !reflect.DeepEqual(got, want) {
				t.Fatalf("recovered graph differs:\n got %+v\nwant %+v", got, want)
			}
			withExternalTransaction(t, store, func() { allocate(t, store, 1) })
			checkRecordsEnd(t, store)
			checkReopened(t, store)
		})
	}
}

// The zeros meant to take back a record may be written in part too, leaving
// the word at the records' end zero and part of the record past it: a store
// that recovers clears the space past its records before it appends.
func TestJournalRollbackFailureClearsWhatTheRecordLeft(t *testing.T) {
	store, err := OpenExternallyCoordinated(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	withExternalTransaction(t, store, func() { allocate(t, store, 2) })
	giveBack := failAppends(t, store)
	failAllocation(t, store)
	writeJournalAt(t, store, []byte("the rest of a record"), store.journalEnd+4096)
	giveBack()
	if err := store.Reload(); err != nil {
		t.Fatal(err)
	}
	withExternalTransaction(t, store, func() { allocate(t, store, 1) })
	checkRecordsEnd(t, store)
	checkReopened(t, store)
}

// An append that reports failing may have written its record whole: a store
// that recovers reads it back, as reopening it would, and as every other
// store of the graph does.
func TestJournalRollbackFailureReadsBackAWholeRecord(t *testing.T) {
	dir := t.TempDir()
	store, err := OpenExternallyCoordinated(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	withExternalTransaction(t, store, func() { allocate(t, store, 2) })
	// The same allocation in a copy of the graph appends the record.
	copied, err := OpenExternallyCoordinated(copyGraph(t, dir, nil))
	if err != nil {
		t.Fatal(err)
	}
	defer copied.Close()
	start := copied.journalEnd
	withExternalTransaction(t, copied, func() { allocate(t, copied, 1) })
	record := journalFile(t, copied.dir, copied.generation)[start:copied.journalEnd]
	giveBack := failAppends(t, store)
	failAllocation(t, store)
	writeJournalAt(t, store, record, store.journalEnd)
	giveBack()
	if err := store.Reload(); err != nil {
		t.Fatal(err)
	}
	if got, want := store.Inspect(), copied.Inspect(); !reflect.DeepEqual(got, want) {
		t.Fatalf("recovered graph differs from the one the record was appended to:\n got %+v\nwant %+v", got, want)
	}
	withExternalTransaction(t, store, func() { allocate(t, store, 1) })
	checkRecordsEnd(t, store)
	checkReopened(t, store)
}

// A store of its own recovers at its next commit, and refuses one prepared
// before a record that it reads back whole.
func TestJournalRollbackFailureRecoversAtACommit(t *testing.T) {
	for _, whole := range []bool{false, true} {
		t.Run(fmt.Sprintf("whole=%t", whole), func(t *testing.T) {
			dir := t.TempDir()
			store, err := Open(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			allocate(t, store, 2)
			copied, err := Open(copyGraph(t, dir, nil))
			if err != nil {
				t.Fatal(err)
			}
			defer copied.Close()
			start := copied.journalEnd
			allocate(t, copied, 1)
			record := journalFile(t, copied.dir, copied.generation)[start:copied.journalEnd]
			giveBack := failAppends(t, store)
			failAllocation(t, store)
			if whole {
				writeJournalAt(t, store, record, store.journalEnd)
			} else {
				writeJournalAt(t, store, tornRecord(), store.journalEnd)
			}
			giveBack()
			id, err := store.AllocateWorking()
			if whole {
				if err == nil {
					t.Fatalf("a commit prepared before the record read back allocated %d", id)
				}
				if got, want := store.Inspect(), copied.Inspect(); !reflect.DeepEqual(got, want) {
					t.Fatalf("recovered graph differs from the one the record was appended to:\n got %+v\nwant %+v", got, want)
				}
				if id, err = store.AllocateWorking(); err != nil {
					t.Fatal(err)
				}
			} else if err != nil {
				t.Fatalf("a commit once the journal can be written: %v", err)
			}
			if store.poisoned != nil {
				t.Fatalf("recovered store is still poisoned: %v", store.poisoned)
			}
			if want := SnapshotID(4); whole && id != want || !whole && id != want-1 {
				t.Fatalf("recovered store allocated %d", id)
			}
			checkRecordsEnd(t, store)
			checkReopened(t, store)
		})
	}
}

// Any other poison, such as a sync that failed, still needs a reopen.
func TestJournalOtherPoisonNeedsReopen(t *testing.T) {
	store, err := OpenExternallyCoordinated(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	poison := errors.New("sync failed")
	store.poisoned = poison
	if err := store.Reload(); err == nil || !errors.Is(err, poison) || !strings.Contains(err.Error(), "requires reopen") {
		t.Fatalf("a store a sync poisoned reloaded: %v", err)
	}
	if store.poisoned != poison {
		t.Fatalf("store's poison is %v, want %v", store.poisoned, poison)
	}
}
