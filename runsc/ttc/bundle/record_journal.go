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
// instead, and removes the journal.
//
// Each snapshot that a change writes has a token of its own, which the
// journal's changes to it name, and a load applies only those: a journal that
// a crash kept past its removal, or that a build which knows of none, or a
// test, kept beside the snapshot it rewrote, changes nothing. A record whose
// snapshot has no token, an earlier build's, takes one with its first change,
// which writes a snapshot.

// recordJournalName is the name of a family's record journal.
const recordJournalName = "container.journal"

// minRecordJournalCompaction is the size up to which a record's journal may
// grow, however small the snapshot, before a change compacts it. A load reads
// the journal with the snapshot, and so takes up to twice as long as the
// snapshot's alone, a small one's a little more: up to 64 KiB, a small
// family's journal made listing and inspecting it 15-19% slower.
var minRecordJournalCompaction = 4 << 10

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
}

// containerRecord is what readContainerRecord read of a family's record.
type containerRecord struct {
	// dir is the family's directory.
	dir      string
	snapshot []byte
	journal  []byte
	// complete is the length of the journal's complete lines. What follows
	// is an append that did not finish, and of no change that was made.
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

// decodeRecord decodes snapshot, and applies journal, complete changes, to it.
func decodeRecord(snapshot, journal []byte) (ContainerInfo, error) {
	var info ContainerInfo
	if err := json.Unmarshal(snapshot, &info); err != nil {
		return ContainerInfo{}, err
	}
	if err := applyRecordChanges(&info, journal); err != nil {
		return ContainerInfo{}, err
	}
	return info, nil
}

// applyRecordChanges applies journal, complete changes, to info, a decoded
// snapshot with those before them applied.
func applyRecordChanges(info *ContainerInfo, journal []byte) error {
	token := info.RecordToken
	var index map[string]int
	for len(journal) != 0 {
		end := bytes.IndexByte(journal, '\n')
		line := journal[:end]
		journal = journal[end+1:]
		if len(line) == 0 {
			continue
		}
		var change recordChange
		if err := json.Unmarshal(line, &change); err != nil {
			return fmt.Errorf("decoding record journal: %w", err)
		}
		if token == "" || change.Token != token {
			// A change to another snapshot.
			continue
		}
		switch {
		case change.Family != nil:
			branches := info.Branches
			*info = *change.Family
			info.Branches = branches
			info.RecordToken = token
		case change.Branch != nil:
			if index == nil {
				index = branchIndexes(info.Branches)
			}
			if i, ok := index[change.Branch.ID]; ok {
				info.Branches[i] = *change.Branch
			} else {
				index[change.Branch.ID] = len(info.Branches)
				info.Branches = append(info.Branches, *change.Branch)
			}
		case change.Removed != "":
			if i := slices.IndexFunc(info.Branches, func(b BranchInfo) bool { return b.ID == change.Removed }); i >= 0 {
				info.Branches = slices.Delete(info.Branches, i, i+1)
				index = nil
			}
		}
	}
	return nil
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
// record read and before decoded, after, a change of before, durable: as
// changes appended to the journal, or, if the journal would outgrow the
// snapshot, or the snapshot has no token, as a snapshot.
//
// Preconditions: the caller holds the record's lock.
func writeRecord(dir string, record containerRecord, before, after *ContainerInfo) error {
	changes, ok := recordChanges(before, after)
	if ok && len(changes) == 0 {
		return nil
	}
	var lines []byte
	if ok {
		for _, change := range changes {
			change.Token = before.RecordToken
			line, err := json.Marshal(change)
			if err != nil {
				return err
			}
			lines = append(append(lines, line...), '\n')
		}
	}
	if !ok || before.RecordToken == "" || record.complete+len(lines) > max(len(record.snapshot), minRecordJournalCompaction) {
		return compactRecord(dir, after)
	}
	return appendRecordJournal(dir, record, lines)
}

// compactRecord writes info as the family's snapshot, with a token of its
// own, and removes the journal, whose changes the snapshot holds.
func compactRecord(dir string, info *ContainerInfo) error {
	snapshot := *info
	token, err := newRecordToken()
	if err != nil {
		return err
	}
	snapshot.RecordToken = token
	if err := writeJSON(filepath.Join(dir, "container.json"), &snapshot); err != nil {
		return err
	}
	// A journal that outlives its removal holds changes to the previous
	// snapshot, which loads ignore.
	if err := os.Remove(filepath.Join(dir, recordJournalName)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("removing record journal: %w", err)
	}
	return nil
}

// newRecordToken returns a new snapshot's token.
func newRecordToken() (string, error) {
	var token [8]byte
	if _, err := rand.Read(token[:]); err != nil {
		return "", fmt.Errorf("making a record token: %w", err)
	}
	return hex.EncodeToString(token[:]), nil
}

// appendRecordJournal appends lines, complete changes, to the journal of the
// family whose directory is dir, which record read, durably.
func appendRecordJournal(dir string, record containerRecord, lines []byte) error {
	path := filepath.Join(dir, recordJournalName)
	created := false
	journal, err := os.OpenFile(path, os.O_WRONLY, 0)
	if errors.Is(err, fs.ErrNotExist) {
		journal, err = os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		created = true
	}
	if err != nil {
		return fmt.Errorf("opening record journal: %w", err)
	}
	defer journal.Close()
	// What follows the journal's complete changes is of an append that did
	// not finish, which the lines replace.
	offset := int64(record.complete)
	if created {
		offset = 0
	}
	if _, err := journal.WriteAt(lines, offset); err != nil {
		return fmt.Errorf("writing record journal: %w", err)
	}
	if err := journal.Truncate(offset + int64(len(lines))); err != nil {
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
