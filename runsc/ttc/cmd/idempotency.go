// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	daemonMutationSchemaVersion = 1
	daemonMutationRetention     = 2048
	// Directory enumeration and JSON parsing are O(retained requests). Keep
	// them off the foreground path while still bounding durable replay history.
	daemonMutationCompactionInterval = 128
)

type daemonMutationRecord struct {
	Version     int       `json:"version"`
	RequestID   string    `json:"request_id"`
	Fingerprint string    `json:"fingerprint"`
	Command     []string  `json:"command,omitempty"`
	State       string    `json:"state"`
	Status      int       `json:"status,omitempty"`
	Stdout      []byte    `json:"stdout,omitempty"`
	Stderr      []byte    `json:"stderr,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
	CompletedAt time.Time `json:"completed_at,omitempty"`
	Resolution  string    `json:"resolution,omitempty"`
	Note        string    `json:"note,omitempty"`
	// Requester is who asked for the request.
	Requester *daemonRequester `json:"requester,omitempty"`
}

func newDaemonRequestID() (string, error) {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return "", fmt.Errorf("generating daemon request ID: %w", err)
	}
	return hex.EncodeToString(id[:]), nil
}

func daemonMutationFingerprint(request daemonRequest) (string, error) {
	value := struct {
		Version int      `json:"version"`
		Action  string   `json:"action"`
		Args    []string `json:"args"`
		Stdin   bool     `json:"stdin"`
	}{request.Version, request.Action, request.Args, request.Stdin}
	data, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:]), nil
}

func validateDaemonRequestID(requestID string) error {
	decoded, err := hex.DecodeString(requestID)
	if err != nil || len(decoded) != 16 {
		return fmt.Errorf("invalid daemon request ID %q", requestID)
	}
	return nil
}

// loadDaemonMutation reads a record an earlier daemon kept as a file of its
// own, at path; the journal takes them in.
func loadDaemonMutation(path string) (daemonMutationRecord, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return daemonMutationRecord{}, err
	}
	var record daemonMutationRecord
	if err := json.Unmarshal(data, &record); err != nil {
		return daemonMutationRecord{}, err
	}
	if err := validateDaemonMutationRecord(record); err != nil {
		return daemonMutationRecord{}, err
	}
	return record, nil
}

func validateDaemonMutationRecord(record daemonMutationRecord) error {
	if record.Version != daemonMutationSchemaVersion {
		return fmt.Errorf("unsupported daemon mutation record version %d", record.Version)
	}
	if record.State != "pending" && record.State != "completed" {
		return fmt.Errorf("invalid daemon mutation state %q", record.State)
	}
	return validateDaemonRequestID(record.RequestID)
}

// writeDurableJSONIfChanged is writeDurableJSON, but leaves a file that holds
// what it would write as it is: unchanged, it takes no room, as on a full
// filesystem.
func writeDurableJSONIfChanged(path string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	if recorded, err := os.ReadFile(path); err == nil && bytes.Equal(recorded, append(data, '\n')) {
		return nil
	}
	return writeDurableJSON(path, value)
}

func writeDurableJSON(path string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	temp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-")
	if err != nil {
		return err
	}
	tempName := temp.Name()
	defer os.Remove(tempName)
	if err := temp.Chmod(0600); err != nil {
		temp.Close()
		return err
	}
	if err := writeDaemonBytes(temp, data); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Sync(); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tempName, path); err != nil {
		return err
	}
	directory, err := os.Open(dir)
	if err != nil {
		return err
	}
	err = directory.Sync()
	closeErr := directory.Close()
	if err != nil {
		return err
	}
	return closeErr
}

func beginDaemonMutation(dataRoot string, request daemonRequest) (daemonMutationRecord, bool, error) {
	if err := validateDaemonRequestID(request.RequestID); err != nil {
		return daemonMutationRecord{}, false, err
	}
	fingerprint, err := daemonMutationFingerprint(request)
	if err != nil {
		return daemonMutationRecord{}, false, err
	}
	journal, err := openMutationJournal(dataRoot)
	if err != nil {
		return daemonMutationRecord{}, false, fmt.Errorf("loading daemon mutation record: %w", err)
	}
	record, ok, err := journal.lookup(request.RequestID)
	if err != nil {
		return daemonMutationRecord{}, false, fmt.Errorf("loading daemon mutation record: %w", err)
	}
	if ok {
		if record.RequestID != request.RequestID || record.Fingerprint != fingerprint {
			return daemonMutationRecord{}, false, fmt.Errorf("daemon request ID %s was reused for a different command", request.RequestID)
		}
		if record.State == "completed" {
			return record, true, nil
		}
		return daemonMutationRecord{}, false, fmt.Errorf("daemon request %s has an indeterminate outcome after daemon interruption; inspect state before retrying with a new request", request.RequestID)
	}
	record = daemonMutationRecord{
		Version: daemonMutationSchemaVersion, RequestID: request.RequestID,
		Fingerprint: fingerprint, Command: append([]string(nil), request.Args...),
		State: "pending", CreatedAt: time.Now().UTC(), Requester: request.Requester,
	}
	if err := journal.append(record); err != nil {
		return daemonMutationRecord{}, false, fmt.Errorf("persisting daemon mutation intent: %w", err)
	}
	return record, false, nil
}

// replayCompletedDaemonMutation returns a previously committed result without
// creating a new journal entry. Callers use this before validating mutable
// routing and lifecycle state: a successful mutation may have intentionally
// removed the very placement or runtime that guarded its first execution, and
// a lost response must still replay that committed result. Fresh requests are
// journaled only after ordinary preflight succeeds.
func replayCompletedDaemonMutation(dataRoot string, request daemonRequest) (daemonMutationRecord, bool, error) {
	if err := validateDaemonRequestID(request.RequestID); err != nil {
		return daemonMutationRecord{}, false, err
	}
	fingerprint, err := daemonMutationFingerprint(request)
	if err != nil {
		return daemonMutationRecord{}, false, err
	}
	journal, err := openMutationJournal(dataRoot)
	if err != nil {
		return daemonMutationRecord{}, false, fmt.Errorf("loading daemon mutation record: %w", err)
	}
	record, ok, err := journal.lookup(request.RequestID)
	if err != nil {
		return daemonMutationRecord{}, false, fmt.Errorf("loading daemon mutation record: %w", err)
	}
	if !ok {
		return daemonMutationRecord{}, false, nil
	}
	if record.RequestID != request.RequestID || record.Fingerprint != fingerprint {
		return daemonMutationRecord{}, false, fmt.Errorf("daemon request ID %s was reused for a different command", request.RequestID)
	}
	if record.State != "completed" {
		return daemonMutationRecord{}, false, nil
	}
	return record, true, nil
}

func completeDaemonMutation(dataRoot string, record daemonMutationRecord, status int, stdout, stderr []byte) (daemonMutationRecord, error) {
	if err := validateDaemonRequestID(record.RequestID); err != nil {
		return daemonMutationRecord{}, err
	}
	journal, err := openMutationJournal(dataRoot)
	if err != nil {
		return daemonMutationRecord{}, fmt.Errorf("persisting daemon mutation result: %w", err)
	}
	record.State = "completed"
	record.Status = status
	record.Stdout = append([]byte(nil), stdout...)
	record.Stderr = append([]byte(nil), stderr...)
	record.CompletedAt = time.Now().UTC()
	if err := journal.append(record); err != nil {
		return daemonMutationRecord{}, fmt.Errorf("persisting daemon mutation result: %w", err)
	}
	return record, nil
}

// coordinatedMutation is the journal entry of a command that a cluster node
// coordinates, running it as child commands on the nodes of the branches it
// names: rm, stop or dehydrate, pause or resume of a family, or a command of
// targets on several nodes. Each child is journaled where it runs, under an
// ID derived from the command's; the command is journaled under its own ID
// on the node that coordinates it, as a standalone daemon journals a
// command. Journaled only as its children were, a command was unknown by its
// ID: `ttc daemon request inspect` said it did not exist, a daemon killed in
// it refused its retry by its child's ID, and a retry of it, planned again,
// was not answered with its first result: an `rm -f` of a family it had
// removed answered nothing.
type coordinatedMutation struct {
	server  *daemonServer
	root    string
	request daemonRequest
	record  daemonMutationRecord
	begun   bool
	unlock  func()
}

// coordinatedMutation returns the journal entry of request, a command this
// node may coordinate, with the request's ID held, or nil for a command it
// does not journal: one without an ID, or another command. If the ID's
// command completed, it returns the command's result instead, which answers
// the request again.
func (s *daemonServer) coordinatedMutation(request daemonRequest) (*coordinatedMutation, *daemonMutationRecord, error) {
	if request.RequestID == "" || !daemonCommandNeedsMutationJournal(request.Args) || !coordinatedCommand(request.Args) {
		return nil, nil, nil
	}
	root := s.mutationRoot()
	unlock := s.coordinating.lock(request.RequestID)
	// The command's result answers a retry before the command is planned
	// again: it may have removed what it names.
	record, replay, err := replayCompletedDaemonMutation(root, request)
	if err != nil || replay {
		unlock()
		if err != nil {
			return nil, nil, err
		}
		return nil, &record, nil
	}
	return &coordinatedMutation{server: s, root: root, request: request, unlock: unlock}, nil, nil
}

// begin journals the command as pending before its first child runs, and
// reports false; or it reports true, and the command's answer: its first
// result, or its refusal if a daemon interrupted in it left it pending.
func (m *coordinatedMutation) begin() (bool, int, []byte, []byte, error) {
	if m == nil {
		return false, 0, nil, nil, nil
	}
	record, replay, err := beginDaemonMutation(m.root, m.request)
	if err != nil {
		return true, 1, nil, nil, err
	}
	if replay {
		return true, record.Status, record.Stdout, record.Stderr, nil
	}
	m.record, m.begun = record, true
	return false, 0, nil, nil, nil
}

// complete journals the command's result, if it began, and returns the
// answer to the command, which an error of the command's is.
func (m *coordinatedMutation) complete(status int, stdout, stderr []byte, err error) (int, []byte, []byte) {
	if err != nil {
		status, stdout, stderr = 1, nil, []byte("ttcd: "+err.Error()+"\n")
	}
	if m == nil || !m.begun {
		return status, stdout, stderr
	}
	completed, err := completeDaemonMutation(m.root, m.record, status, stdout, stderr)
	if err != nil {
		return 1, stdout, append(append([]byte(nil), stderr...), fmt.Sprintf("ttcd: %v; command outcome is indeterminate\n", err)...)
	}
	m.server.maybeCompactDaemonMutations(m.root)
	return completed.Status, completed.Stdout, completed.Stderr
}

// release lets another request of the command's ID go on.
func (m *coordinatedMutation) release() {
	if m != nil {
		m.unlock()
	}
}

// requestLocks holds the IDs of the commands a node coordinates: a command
// sent again under its ID while it runs, as by a client whose connection to
// it was lost, waits for it, and is answered with its result, as a
// standalone daemon's waits behind its family's lock. Not waiting, it was
// refused, its command's record pending as a daemon interrupted in it leaves
// one.
type requestLocks struct {
	mu   sync.Mutex
	held map[string]*requestLock
}

type requestLock struct {
	sync.Mutex
	users int
}

// lock holds id, once no other request holds it, until the function it
// returns is called.
func (l *requestLocks) lock(id string) func() {
	l.mu.Lock()
	if l.held == nil {
		l.held = make(map[string]*requestLock)
	}
	held := l.held[id]
	if held == nil {
		held = &requestLock{}
		l.held[id] = held
	}
	held.users++
	l.mu.Unlock()
	held.Lock()
	return func() { l.unlock(id, held) }
}

// unlock gives up held, the lock of id that lock took.
//
// +checklocksignore: the lock is a map value, which checklocks cannot follow
// from lock.
func (l *requestLocks) unlock(id string, held *requestLock) {
	held.Unlock()
	l.mu.Lock()
	if held.users--; held.users == 0 {
		delete(l.held, id)
	}
	l.mu.Unlock()
}

func listDaemonMutations(dataRoot, state string) ([]daemonMutationRecord, error) {
	if state != "" && state != "pending" && state != "completed" {
		return nil, fmt.Errorf("invalid daemon mutation state %q", state)
	}
	journal, err := openMutationJournal(dataRoot)
	if err != nil {
		return nil, err
	}
	return journal.list(state)
}

func inspectDaemonMutation(dataRoot, requestID string) (daemonMutationRecord, error) {
	if err := validateDaemonRequestID(requestID); err != nil {
		return daemonMutationRecord{}, err
	}
	journal, err := openMutationJournal(dataRoot)
	if err != nil {
		return daemonMutationRecord{}, err
	}
	record, ok, err := journal.lookup(requestID)
	if err != nil {
		return daemonMutationRecord{}, err
	}
	if !ok {
		return daemonMutationRecord{}, fmt.Errorf("daemon mutation request %s does not exist", requestID)
	}
	return record, nil
}

func resolveDaemonMutation(dataRoot, requestID, outcome, note string) (daemonMutationRecord, error) {
	record, err := inspectDaemonMutation(dataRoot, requestID)
	if err != nil {
		return daemonMutationRecord{}, err
	}
	if record.State != "pending" {
		return daemonMutationRecord{}, fmt.Errorf("daemon mutation request %s is already %s", requestID, record.State)
	}
	switch outcome {
	case "succeeded":
		record.Status = 0
	case "failed":
		record.Status = 1
	case "abandoned":
		record.Status = 125
	default:
		return daemonMutationRecord{}, fmt.Errorf("invalid resolution outcome %q (want succeeded, failed, or abandoned)", outcome)
	}
	record.State = "completed"
	record.CompletedAt = time.Now().UTC()
	record.Resolution = outcome
	record.Note = note
	if len(record.Stderr) == 0 {
		record.Stderr = []byte(fmt.Sprintf("ttcd: interrupted mutation was resolved by an operator as %s; it was not re-executed\n", outcome))
	}
	journal, err := openMutationJournal(dataRoot)
	if err != nil {
		return daemonMutationRecord{}, err
	}
	if err := journal.append(record); err != nil {
		return daemonMutationRecord{}, fmt.Errorf("persisting daemon mutation resolution: %w", err)
	}
	_ = compactDaemonMutations(dataRoot, daemonMutationRetention)
	return record, nil
}

func compactDaemonMutations(dataRoot string, keepCompleted int) error {
	if keepCompleted < 0 {
		return fmt.Errorf("completed daemon mutation retention must not be negative")
	}
	journal, err := openMutationJournal(dataRoot)
	if err != nil {
		return err
	}
	return journal.compact(keepCompleted)
}
