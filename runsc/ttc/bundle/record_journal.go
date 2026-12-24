// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package bundle

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
)

// A family's record is two files: container.json, a snapshot of it, and
// container.journal, the changes made to it since, a JSON recordChange a line,
// which a load applies to the snapshot in order. A change writes what it
// changes, a branch's command its branch: rewriting the whole record, which
// grows with the family's branches, was most of what a command on one branch
// of a family of 300 took (7.5 of a pause's 12.8 ms, the record 174 KB). Once
// the journal would outgrow the snapshot, a change writes a new snapshot
// instead.
//
// Each snapshot that a change writes has a token of its own, which the
// journal's changes to it name, and a load applies only those: the journal of
// the previous snapshot, which the next change writes over, or one that a
// build which knows of none, or a test, kept beside the snapshot it rewrote,
// changes nothing. A record whose snapshot has no token, an earlier build's,
// takes one with its first change, which writes a snapshot.
//
// The journal of a standalone daemon's record keeps its space: zeros follow
// its changes, and a change is written over them, and only its data synced,
// which reaches the disk without a commit of the filesystem's journal, as a
// change of the file's size needs. On an ext4 disk, an append and its sync
// took 3.2 ms, most of the 7.8 of a pause, and a write over zeros 1.0. A
// sector of an append that a crash kept from the disk holds the zeros that
// were there, and a line with zeros does not decode: it ends what a load
// applies, and so does an append missing a line, which applies only whole
// (see recordAppend). The records of a cluster, on its shared root, which
// every node reads, keep changing size with each change: another node's
// client may not see a write that keeps a file's size.

// recordJournalName is the name of a family's record journal.
const recordJournalName = "container.journal"

// minRecordJournalCompaction is the size up to which a record's journal may
// grow, however small the snapshot, before a change compacts it. A load reads
// the journal with the snapshot, and decodes its changes, those of a record of
// 8 KiB or more only once (see recordDecodings). A pause or a resume of a
// small family's main appends 1.4 KB, the family's fields and the branch: at
// 4 KiB, every third change compacted, at 16 KiB every twelfth, which took
// 13-16% off a pause on average and 23% off a resume, and listing 40 such
// families took as long. Before the record cache, a journal of up to 64 KiB
// made listing and inspecting a small family 15-19% slower.
var minRecordJournalCompaction = 16 << 10

// recordJournalReserve is how far past its changes a journal that grows
// keeps zeros, up to the size that it may reach before a change compacts it:
// a journal grows by this much at a time, each time with a commit of the
// filesystem's journal.
const recordJournalReserve = 16 << 10

// recordChange is a change to a family's record.
type recordChange struct {
	// Token is the RecordToken of the snapshot that the change applies to.
	Token string `json:"token,omitempty"`
	// Family, if set, holds the record's fields but its branches, which it
	// replaces.
	Family *ContainerInfo `json:"family,omitempty"`
	// Branch, if set, replaces the branch of its ID, or follows the others.
	Branch *BranchInfo `json:"branch,omitempty"`
	// Removed, if set, is the ID of a branch that the change removes.
	Removed string `json:"removed,omitempty"`
	// Append places the change in the append that wrote it. Earlier builds
	// wrote none, and their changes apply a line at a time.
	Append *recordAppend `json:"append,omitempty"`
}

// recordAppend places a change in the append that wrote it, of the changes of
// one change of the record, a line each. An append's changes apply together,
// once its last line is read, and only where it was written: a line of an
// append that a crash cut short, which the next append wrote over in part,
// is not where its append says, and is not of the next.
type recordAppend struct {
	// At is the offset in the journal of the append's first line.
	At int `json:"at"`
	// Left is the number of the append's lines that follow the change's.
	Left int `json:"left"`
}

// containerRecord is what readContainerRecord read of a family's record.
type containerRecord struct {
	// dir is the family's directory.
	dir      string
	snapshot []byte
	// journal is the journal's whole file: its changes, and the zeros
	// past them, or what an append that did not finish wrote.
	journal []byte
	// complete is the length of the journal up to the end of its last line.
	complete int
}

// readContainerRecord reads the record of the family whose directory is dir.
func readContainerRecord(dir string) (containerRecord, error) {
	snapshot, err := readFileWithStaleRetry(filepath.Join(dir, "container.json"))
	if err != nil {
		return containerRecord{}, err
	}
	journal, err := readFileWithStaleRetry(filepath.Join(dir, recordJournalName))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return containerRecord{}, err
	}
	return containerRecord{
		dir:      dir,
		snapshot: snapshot,
		journal:  journal,
		complete: bytes.LastIndexByte(journal, '\n') + 1,
	}, nil
}

// decode returns the record: the snapshot, with the journal's changes to it
// applied.
func (r containerRecord) decode() (ContainerInfo, error) {
	return recordDecodings.decode(r)
}

// decodeScan returns the record, as decode does, and what was found of the
// journal's lines.
func (r containerRecord) decodeScan() (ContainerInfo, journalScan, error) {
	return recordDecodings.decodeScan(r)
}

// decodeRecord decodes snapshot, and applies journal, complete lines, to it.
func decodeRecord(snapshot, journal []byte) (ContainerInfo, error) {
	info, _, err := decodeRecordScan(snapshot, journal)
	return info, err
}

// decodeRecordScan is decodeRecord, which also returns what it found of the
// journal's lines.
func decodeRecordScan(snapshot, journal []byte) (ContainerInfo, journalScan, error) {
	var info ContainerInfo
	if err := json.Unmarshal(snapshot, &info); err != nil {
		return ContainerInfo{}, journalScan{}, err
	}
	return info, applyRecordChanges(&info, journal, 0, 0), nil
}

// journalScan is what applyRecordChanges found of a journal's lines.
type journalScan struct {
	// end is the offset just past the last change applied: where the next
	// append goes. What follows is another snapshot's changes, or what an
	// append that did not finish wrote.
	end int
	// whole is whether every line given was read: none ended the changes,
	// and no append was missing a line. A read of the same lines and others
	// after them may apply the others alone.
	whole bool
}

// applyRecordChanges applies to info, a decoded snapshot with the changes of
// journal's lines before offset from applied, which end at end, those of the
// lines from from: journal is a journal's complete lines. Lines of another
// snapshot are passed over. A line that does not decode, of an append that a
// crash cut short, or one not where its append says, ends the changes, and
// so does an append missing its last lines: none of the append's apply.
func applyRecordChanges(info *ContainerInfo, journal []byte, from, end int) journalScan {
	token := info.RecordToken
	if token == "" {
		// An earlier build's snapshot, which no change is of.
		return journalScan{end: end, whole: true}
	}
	// A change's line begins with its token: the lines of another snapshot
	// are passed over without decoding them, as each compaction leaves the
	// journal's changes until the next append.
	quoted, err := json.Marshal(token)
	if err != nil {
		return journalScan{end: end}
	}
	prefix := append([]byte(`{"token":`), quoted...)
	var index map[string]int
	var pending []recordChange
	for offset := from; offset < len(journal); {
		at := offset
		n := bytes.IndexByte(journal[offset:], '\n')
		if n < 0 {
			return journalScan{end: end}
		}
		line := journal[offset : offset+n]
		offset += n + 1
		if !bytes.HasPrefix(line, prefix) {
			// Another snapshot's change, or an empty line.
			if len(pending) != 0 {
				return journalScan{end: end}
			}
			continue
		}
		var change recordChange
		if err := json.Unmarshal(line, &change); err != nil || change.Token != token {
			return journalScan{end: end}
		}
		if place := change.Append; place != nil {
			if len(pending) == 0 {
				if place.At != at || place.Left < 0 {
					return journalScan{end: end}
				}
			} else if place.At != pending[0].Append.At || place.Left != pending[len(pending)-1].Append.Left-1 {
				return journalScan{end: end}
			}
			pending = append(pending, change)
			if place.Left != 0 {
				continue
			}
		} else if len(pending) != 0 {
			return journalScan{end: end}
		} else {
			pending = append(pending, change)
		}
		for i := range pending {
			applyRecordChange(info, &index, &pending[i])
		}
		pending = pending[:0]
		end = offset
	}
	return journalScan{end: end, whole: len(pending) == 0}
}

// applyRecordChange applies change to info, whose branches' indexes by ID
// index holds, unless it is nil.
func applyRecordChange(info *ContainerInfo, index *map[string]int, change *recordChange) {
	switch {
	case change.Family != nil:
		branches, token := info.Branches, info.RecordToken
		*info = *change.Family
		info.Branches = branches
		info.RecordToken = token
	case change.Branch != nil:
		if *index == nil {
			*index = branchIndexes(info.Branches)
		}
		if i, ok := (*index)[change.Branch.ID]; ok {
			info.Branches[i] = *change.Branch
		} else {
			(*index)[change.Branch.ID] = len(info.Branches)
			info.Branches = append(info.Branches, *change.Branch)
		}
	case change.Removed != "":
		if i := slices.IndexFunc(info.Branches, func(b BranchInfo) bool { return b.ID == change.Removed }); i >= 0 {
			info.Branches = slices.Delete(info.Branches, i, i+1)
			*index = nil
		}
	}
}

// branchIndexes returns the indexes of branches, by ID.
func branchIndexes(branches []BranchInfo) map[string]int {
	index := make(map[string]int, len(branches))
	for i := range branches {
		index[branches[i].ID] = i
	}
	return index
}

// recordChanges returns the changes that make before, a record, after, which
// a change made of a copy of it: the fields but its branches, if any changed,
// the branches removed, those changed, and those added, which follow the
// others. It returns false if after orders the branches before had in another
// way, which changes cannot.
func recordChanges(before, after *ContainerInfo) ([]recordChange, bool) {
	var changes []recordChange
	beforeFamily, afterFamily := *before, *after
	beforeFamily.Branches, afterFamily.Branches = nil, nil
	if !reflect.DeepEqual(beforeFamily, afterFamily) {
		changes = append(changes, recordChange{Family: &afterFamily})
	}
	afterIndex := branchIndexes(after.Branches)
	next := 0
	for i := range before.Branches {
		j, ok := afterIndex[before.Branches[i].ID]
		if !ok {
			changes = append(changes, recordChange{Removed: before.Branches[i].ID})
			continue
		}
		if j != next {
			return nil, false
		}
		next++
		if !reflect.DeepEqual(before.Branches[i], after.Branches[j]) {
			changes = append(changes, recordChange{Branch: &after.Branches[j]})
		}
	}
	for j := next; j < len(after.Branches); j++ {
		changes = append(changes, recordChange{Branch: &after.Branches[j]})
	}
	return changes, true
}

// writeRecord makes the record of the family whose directory is dir, which
// record read and before decoded, after, a change of before, durable: as an
// append of changes to the journal, at end, where its changes end, written
// over the zeros of its space if inPlace, or, if the journal would outgrow the
// snapshot, or the snapshot has no token, as a snapshot.
//
// Preconditions: the caller holds the record's lock.
func writeRecord(dir string, record containerRecord, end int, inPlace bool, before, after *ContainerInfo) error {
	changes, ok := recordChanges(before, after)
	if ok && len(changes) == 0 {
		return nil
	}
	var lines []byte
	if ok {
		for i, change := range changes {
			change.Token = before.RecordToken
			change.Append = &recordAppend{At: end, Left: len(changes) - 1 - i}
			line, err := json.Marshal(change)
			if err != nil {
				return err
			}
			lines = append(append(lines, line...), '\n')
		}
	}
	limit := max(len(record.snapshot), minRecordJournalCompaction)
	if !ok || before.RecordToken == "" || end+len(lines) > limit {
		return compactRecord(dir, after)
	}
	if inPlace {
		return writeRecordJournal(dir, record, end, lines, limit)
	}
	return appendRecordJournal(dir, end, lines)
}

// compactRecord writes info as the family's snapshot, with a token of its
// own. The journal, whose changes the snapshot holds, is left as it is: they
// are another snapshot's, which loads pass over, and the next append writes
// over them.
func compactRecord(dir string, info *ContainerInfo) error {
	snapshot := *info
	token, err := newRecordToken()
	if err != nil {
		return err
	}
	snapshot.RecordToken = token
	return writeJSON(filepath.Join(dir, "container.json"), &snapshot)
}

// newRecordToken returns a new snapshot's token.
func newRecordToken() (string, error) {
	var token [8]byte
	if _, err := rand.Read(token[:]); err != nil {
		return "", fmt.Errorf("making a record token: %w", err)
	}
	return hex.EncodeToString(token[:]), nil
}

// openRecordJournal opens the journal of the family whose directory is dir to
// write it, and makes it, which created says, if there is none.
func openRecordJournal(dir string) (journal *os.File, created bool, err error) {
	path := filepath.Join(dir, recordJournalName)
	journal, err = os.OpenFile(path, os.O_WRONLY, 0)
	if errors.Is(err, fs.ErrNotExist) {
		journal, err = os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		created = true
	}
	if err != nil {
		return nil, false, fmt.Errorf("opening record journal: %w", err)
	}
	return journal, created, nil
}

// appendRecordJournal writes lines, an append of changes, to the journal of
// the family whose directory is dir, at offset, the end of its changes, as
// its end, durably: what followed them is another snapshot's changes, or of
// an append that did not finish.
func appendRecordJournal(dir string, offset int, lines []byte) error {
	journal, created, err := openRecordJournal(dir)
	if err != nil {
		return err
	}
	defer journal.Close()
	if _, err := journal.WriteAt(lines, int64(offset)); err != nil {
		return fmt.Errorf("writing record journal: %w", err)
	}
	if err := journal.Truncate(int64(offset + len(lines))); err != nil {
		return fmt.Errorf("truncating record journal: %w", err)
	}
	if err := journal.Sync(); err != nil {
		return fmt.Errorf("syncing record journal: %w", err)
	}
	if created {
		// The journal's name must be as durable as what it holds.
		return syncDirectory(dir)
	}
	return nil
}

// writeRecordJournal writes lines, an append of changes, to the journal of
// the family whose directory is dir, which record read, at offset, the end of
// its changes, over the zeros that follow them, and syncs their data. What
// follows the changes is zeroed first, and synced, if it is not zeros: the
// lines of another snapshot, or what an append that did not finish wrote. A
// sector of the lines that a crash keeps from the disk then holds zeros. A
// journal that the lines outgrow grows, with zeros past them up to
// recordJournalReserve, and to limit at most, the size that it may reach
// before a change compacts it, and is synced whole.
func writeRecordJournal(dir string, record containerRecord, offset int, lines []byte, limit int) error {
	journal, created, err := openRecordJournal(dir)
	if err != nil {
		return err
	}
	defer journal.Close()
	size := len(record.journal)
	if created {
		size = 0
	}
	if offset < size {
		if dirty := len(bytes.TrimRight(record.journal[offset:size], "\x00")); dirty != 0 {
			if _, err := journal.WriteAt(make([]byte, dirty), int64(offset)); err != nil {
				return fmt.Errorf("zeroing record journal: %w", err)
			}
			if err := syncData(journal); err != nil {
				return fmt.Errorf("syncing record journal: %w", err)
			}
		}
	}
	end := offset + len(lines)
	if end <= size {
		if _, err := journal.WriteAt(lines, int64(offset)); err != nil {
			return fmt.Errorf("writing record journal: %w", err)
		}
		if err := syncData(journal); err != nil {
			return fmt.Errorf("syncing record journal: %w", err)
		}
		return nil
	}
	grown := (min(max(limit, end), end+recordJournalReserve) + 4095) &^ 4095
	space := make([]byte, grown-offset)
	copy(space, lines)
	if _, err := journal.WriteAt(space, int64(offset)); err != nil {
		return fmt.Errorf("writing record journal: %w", err)
	}
	if err := journal.Sync(); err != nil {
		return fmt.Errorf("syncing record journal: %w", err)
	}
	if created {
		// The journal's name must be as durable as what it holds.
		return syncDirectory(dir)
	}
	return nil
}
