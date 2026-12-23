// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	ttcbundle "gvisor.dev/gvisor/runsc/ttc/bundle"
	"gvisor.dev/gvisor/runsc/ttc/cluster"
)

func TestCommandEventsClassifyManagerOperations(t *testing.T) {
	for _, test := range []struct {
		args        []string
		wantType    string
		wantAction  string
		wantSubject string
	}{
		{[]string{"fork", "--paused", "demo@main", "demo@child"}, "branch", "fork", "demo@child"},
		{[]string{"exec", "-dit", "--env", "SECRET=value", "demo@child", "sh"}, "exec", "create", "demo@child"},
		{[]string{"exec", "-d", "--session", "build", "-e", "SECRET=value", "demo@child", "sh"}, "exec", "create", "demo@child"},
		{[]string{"exec", "kill", "--signal", "TERM", "demo@child:exec-one"}, "exec", "kill", "demo@child:exec-one"},
		{[]string{"unpause", "demo@child"}, "branch", "resume", "demo@child"},
		{[]string{"container", "unpause", "demo@child"}, "branch", "resume", "demo@child"},
		{[]string{"dehydrate", "demo@child"}, "branch", "dehydrate", "demo@child"},
		{[]string{"run", "--name", "web", "nginx"}, "container", "run", "web"},
		// A run that names no container has its image for its subject,
		// not the value of an option before it.
		{[]string{"run", "-d", "-e", "SECRET=value", "nginx"}, "container", "run", "nginx"},
		{[]string{"create", "--label", "SECRET=value", "--", "nginx"}, "container", "create", "nginx"},
		{[]string{"create", "--env", "SECRET=value", "-name", "web", "--name=box", "nginx", "--name", "guest"}, "container", "create", "box"},
		{[]string{"run", "-e", "SECRET=value", "nginx", "sh", "--name", "guest"}, "container", "run", "nginx"},
		{[]string{"run", "-e", "SECRET=value", "-name", "web", "nginx"}, "container", "run", "web"},
		{[]string{"logs", "--tail", "10", "demo"}, "container", "logs", "demo"},
		{[]string{"tag", "alpine:3.20", "mine:1"}, "image", "tag", "mine:1"},
		{[]string{"image", "tag", "alpine:3.20", "mine:1"}, "image", "tag", "mine:1"},
	} {
		events := commandEvents(test.args, 0)
		if len(events) != 1 {
			t.Fatalf("commandEvents(%q)=%+v", test.args, events)
		}
		event := events[0]
		if event.Type != test.wantType || event.Action != test.wantAction || event.Subject != test.wantSubject {
			t.Errorf("commandEvents(%q)=%+v, want type=%q action=%q subject=%q", test.args, event, test.wantType, test.wantAction, test.wantSubject)
		}
		data, _ := json.Marshal(event)
		if strings.Contains(string(data), "SECRET") {
			t.Errorf("event leaked command environment: %s", data)
		}
	}
}

func TestDaemonEventIncludesOutputRetentionSnapshot(t *testing.T) {
	root := t.TempDir()
	containerDir := filepath.Join(root, "containers", "demo")
	bundleDir := filepath.Join(containerDir, "bundle")
	if err := os.MkdirAll(bundleDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(containerDir, "console"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := writeCurrentBundleFixture(filepath.Join(containerDir, "container.json"), ttcbundle.ContainerInfo{ID: "demo", Name: "demo", BundleDir: bundleDir}); err != nil {
		t.Fatal(err)
	}
	paths, err := (ttcbundle.Store{Root: root}).BranchConsolePaths("demo", "main")
	if err != nil {
		t.Fatal(err)
	}
	statsPath := paths.RetentionStats
	if err := os.WriteFile(statsPath, []byte(`{"evicted_bytes":99,"evicted_generations":3}`), 0600); err != nil {
		t.Fatal(err)
	}
	server := &daemonServer{}
	event := DaemonEvent{Type: "container", Action: "logs", Subject: "demo@main"}
	server.enrichConsoleRetentionEvent(root, &event, nil)
	if event.Attributes["output_evicted_bytes"] != "99" || event.Attributes["output_evicted_generations"] != "3" {
		t.Fatalf("retention event attributes=%v", event.Attributes)
	}
	execPaths, err := (ttcbundle.Store{Root: root}).ExecConsolePaths("demo", "main", "job")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(execPaths.RetentionStats, []byte(`{"evicted_bytes":17,"evicted_generations":1}`), 0600); err != nil {
		t.Fatal(err)
	}
	execEvent := DaemonEvent{Type: "exec", Action: "exit", Subject: "demo@main:job"}
	server.enrichConsoleRetentionEvent(root, &execEvent, nil)
	if execEvent.Attributes["output_evicted_bytes"] != "17" || execEvent.Attributes["output_evicted_generations"] != "1" {
		t.Fatalf("exec retention event attributes=%v", execEvent.Attributes)
	}
}

// A cluster node keeps its branches' consoles in its own root, and a command
// resolved its container before its event is recorded: the event reads the
// console's retention there, and neither reads the record again nor makes
// anything in the shared root.
func TestDaemonEventRetentionSnapshotOnClusterNode(t *testing.T) {
	shared, local := t.TempDir(), t.TempDir()
	paths := (ttcbundle.Store{Root: shared, ActiveRoot: local}).BranchConsolePathsOf("demo-id", "main")
	if err := os.MkdirAll(paths.FamilyDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.RetentionStats, []byte(`{"evicted_bytes":5,"evicted_generations":2}`), 0600); err != nil {
		t.Fatal(err)
	}
	resolved := &familySet{}
	resolved.resolved("demo", ttcbundle.ContainerInfo{ID: "demo-id", Name: "demo"})
	server := &daemonServer{localRoot: local}
	event := DaemonEvent{Type: "container", Action: "pause", Subject: "demo@main"}
	server.enrichConsoleRetentionEvent(shared, &event, resolved)
	if event.Attributes["output_evicted_bytes"] != "5" || event.Attributes["output_evicted_generations"] != "2" {
		t.Fatalf("retention event attributes=%v", event.Attributes)
	}
	if entries, err := os.ReadDir(shared); err != nil || len(entries) != 0 {
		t.Fatalf("the shared root holds %v (%v), want nothing", entries, err)
	}
}

func TestDaemonEventsPersistFilterAndTimeBound(t *testing.T) {
	root := t.TempDir()
	server := &daemonServer{}
	firstTime := time.Now().Add(-time.Minute).UTC()
	server.recordEvent(root, DaemonEvent{Type: "container", Action: "start", Subject: "demo", Status: 0})
	server.recordEvent(root, DaemonEvent{Type: "branch", Action: "fork", Subject: "demo@child", Parent: "demo@main", Status: 0})

	var output bytes.Buffer
	if err := server.streamEvents(root, []string{"--json", "--filter", "type=branch", "--since", firstTime.Format(time.RFC3339Nano)}, &output); err != nil {
		t.Fatalf("streamEvents: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(output.String()), "\n")
	if len(lines) != 1 {
		t.Fatalf("filtered event lines=%q", lines)
	}
	var event DaemonEvent
	if err := json.Unmarshal([]byte(lines[0]), &event); err != nil {
		t.Fatal(err)
	}
	if event.Version != daemonEventSchemaVersion || event.Type != "branch" || event.Action != "fork" || event.Subject != "demo@child" || event.ID == "" {
		t.Fatalf("persisted event=%+v", event)
	}

	output.Reset()
	if err := server.streamEvents(root, []string{"--filter=action=start"}, &output); err != nil {
		t.Fatalf("streamEvents text: %v", err)
	}
	if got := output.String(); !strings.Contains(got, " container start demo status=0 id=") {
		t.Fatalf("text event output=%q", got)
	}
}

func TestDaemonEventLogRotationIsBounded(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "events.jsonl")
	writeCurrent := func(data string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeCurrent("first")
	if err := rotateDaemonEventLog(path, 1, 5, 3); err != nil {
		t.Fatal(err)
	}
	writeCurrent("second")
	if err := rotateDaemonEventLog(path, 1, 5, 3); err != nil {
		t.Fatal(err)
	}
	writeCurrent("third")
	if err := rotateDaemonEventLog(path, 1, 5, 3); err != nil {
		t.Fatal(err)
	}
	writeCurrent("fourth")
	if err := rotateDaemonEventLog(path, 1, 5, 3); err != nil {
		t.Fatal(err)
	}
	for generation, want := range map[int]string{1: "fourth", 2: "third"} {
		data, err := os.ReadFile(daemonEventLogPath(path, generation))
		if err != nil {
			t.Fatal(err)
		}
		if string(data) != want {
			t.Errorf("generation %d=%q, want %q", generation, data, want)
		}
	}
	if _, err := os.Stat(daemonEventLogPath(path, 3)); !os.IsNotExist(err) {
		t.Fatalf("rotation exceeded configured generations: %v", err)
	}
}

func TestRecordedEventMakesTheLogsDirectoryAndRotatesAFullLog(t *testing.T) {
	root := t.TempDir()
	server := &daemonServer{}
	path := server.eventLogPath(root)
	server.recordEvent(root, DaemonEvent{Type: "container", Action: "start", Subject: "first"})
	if data, err := os.ReadFile(path); err != nil || !strings.Contains(string(data), `"subject":"first"`) {
		t.Fatalf("the first event in a root without a log: %q, %v", data, err)
	}
	if err := os.Truncate(path, daemonEventMaxBytes); err != nil {
		t.Fatal(err)
	}
	// The daemon, its log's only writer, keeps the log open and its size
	// as it writes; one that opens it again finds what grew it meanwhile.
	server.eventLog.close()
	server.recordEvent(root, DaemonEvent{Type: "container", Action: "start", Subject: "second"})
	if info, err := os.Stat(daemonEventLogPath(path, 1)); err != nil || info.Size() != daemonEventMaxBytes {
		t.Fatalf("a full log was not rotated: %v, %v", info, err)
	}
	if data, err := os.ReadFile(path); err != nil || !strings.Contains(string(data), `"subject":"second"`) || strings.Contains(string(data), `"subject":"first"`) {
		t.Fatalf("the log after a rotation: %q, %v", data, err)
	}
}

func TestEventLogSyncerSyncsEveryLogAndStops(t *testing.T) {
	dir := t.TempDir()
	var logs []*os.File
	for _, name := range []string{"events.jsonl", "events.jsonl.1"} {
		file, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		logs = append(logs, file)
	}
	// A log removed once written is synced through its descriptor still.
	if err := os.Remove(logs[1].Name()); err != nil {
		t.Fatal(err)
	}
	var syncer eventLogSyncer
	idle := func() bool {
		syncer.mu.Lock()
		defer syncer.mu.Unlock()
		return !syncer.running && len(syncer.pending) == 0
	}
	for _, file := range []*os.File{logs[0], logs[1], logs[0]} {
		if _, err := file.Write([]byte("{}\n")); err != nil {
			t.Fatal(err)
		}
		syncer.syncSoon(file)
	}
	deadline := time.Now().Add(10 * time.Second)
	for !idle() {
		if time.Now().After(deadline) {
			t.Fatal("the syncer did not finish")
		}
		time.Sleep(time.Millisecond)
	}
	// The daemon's descriptors stay open, and a write to one starts the
	// syncer again.
	if _, err := logs[0].Write([]byte("{}\n")); err != nil {
		t.Fatalf("the daemon's descriptor after a sync: %v", err)
	}
	syncer.syncSoon(logs[0])
	syncer.mu.Lock()
	running := syncer.running
	syncer.mu.Unlock()
	if !running {
		t.Error("the syncer did not start again")
	}
	for !idle() {
		if time.Now().After(deadline) {
			t.Fatal("the syncer did not finish again")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestDaemonEventsReadRetainedGenerationsOldestFirst(t *testing.T) {
	root := t.TempDir()
	path := daemonEventsPath(root)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	writeEvent := func(path, id string) {
		t.Helper()
		data, err := json.Marshal(DaemonEvent{Version: daemonEventSchemaVersion, ID: id, Time: time.Now().UTC(), Type: "branch", Action: "fork"})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, append(data, '\n'), 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeEvent(daemonEventLogPath(path, 1), "older")
	writeEvent(path, "newer")
	var output bytes.Buffer
	if err := (&daemonServer{}).streamEvents(root, []string{"--json"}, &output); err != nil {
		t.Fatal(err)
	}
	if got := strings.Split(strings.TrimSpace(output.String()), "\n"); len(got) != 2 || !strings.Contains(got[0], `"id":"older"`) || !strings.Contains(got[1], `"id":"newer"`) {
		t.Fatalf("retained event order=%q", got)
	}
}

func TestDaemonEventsFollowNewAppend(t *testing.T) {
	root := t.TempDir()
	server := &daemonServer{}
	until := time.Now().Add(500 * time.Millisecond).UTC().Format(time.RFC3339Nano)
	var output bytes.Buffer
	done := make(chan error, 1)
	go func() {
		done <- server.streamEvents(root, []string{"--json", "--follow", "--until", until}, &output)
	}()
	time.Sleep(25 * time.Millisecond)
	server.recordEvent(root, DaemonEvent{Type: "exec", Action: "create", Subject: "demo@child", Status: 0})
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("streamEvents follow: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("event follower did not honor --until")
	}
	if got := output.String(); !strings.Contains(got, "\"type\":\"exec\"") || !strings.Contains(got, "\"subject\":\"demo@child\"") {
		t.Fatalf("followed events=%q", got)
	}
}

func TestCommandEventsExposeExitAndDestroy(t *testing.T) {
	stopEvents := commandEvents([]string{"stop", "demo@child"}, 0)
	if len(stopEvents) != 2 || stopEvents[0].Action != "stop" || stopEvents[1].Action != "exit" {
		t.Fatalf("stop events=%+v", stopEvents)
	}
	for _, test := range []struct {
		args       []string
		wantType   string
		wantAction string
	}{
		{[]string{"rm", "demo"}, "container", "destroy"},
		{[]string{"image", "pull", "alpine"}, "image", "pull"},
		{[]string{"rm", "demo@child"}, "branch", "destroy"},
		{[]string{"exec", "wait", "demo@child:exec-one"}, "exec", "exit"},
	} {
		events := commandEvents(test.args, 0)
		if len(events) != 1 || events[0].Type != test.wantType || events[0].Action != test.wantAction {
			t.Errorf("commandEvents(%q)=%+v, want %s/%s", test.args, events, test.wantType, test.wantAction)
		}
	}
}

// In a cluster each node writes its own log, and a reader merges them all as
// the events happened, and follows a node's log across its rotation.
func TestDaemonEventsMergeNodeLogs(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Dir(daemonEventsPath(root))
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	base := time.Now().UTC().Add(-time.Minute)
	write := func(node string, events ...DaemonEvent) {
		t.Helper()
		file, err := os.OpenFile(filepath.Join(dir, "node-"+node+".jsonl"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		for _, event := range events {
			data, err := json.Marshal(event)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := file.Write(append(data, '\n')); err != nil {
				t.Fatal(err)
			}
		}
	}
	event := func(id string, offset time.Duration) DaemonEvent {
		return DaemonEvent{Version: daemonEventSchemaVersion, ID: id, Time: base.Add(offset), Type: "branch", Action: "fork"}
	}
	write("n1", event("first", 0), event("third", 2*time.Second))
	write("n2", event("second", time.Second))
	var output bytes.Buffer
	if err := (&daemonServer{}).streamEvents(root, []string{"--json"}, &output); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, line := range strings.Split(strings.TrimSpace(output.String()), "\n") {
		var got DaemonEvent
		if err := json.Unmarshal([]byte(line), &got); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, got.ID)
	}
	if strings.Join(ids, ",") != "first,second,third" {
		t.Fatalf("merged events %v, want first, second, third", ids)
	}

	// n2 records and rotates while a reader follows.
	n2 := &daemonServer{clusterCapabilities: &cluster.Capabilities{NodeID: "n2"}}
	until := time.Now().Add(700 * time.Millisecond).UTC().Format(time.RFC3339Nano)
	output.Reset()
	done := make(chan error, 1)
	go func() {
		done <- (&daemonServer{}).streamEvents(root, []string{"--json", "--follow", "--until", until, "--filter", "action=start"}, &output)
	}()
	time.Sleep(150 * time.Millisecond)
	n2.recordEvent(root, DaemonEvent{Type: "container", Action: "start", Subject: "before"})
	if err := rotateDaemonEventLog(n2.eventLogPath(root), 1<<30, 1, daemonEventFiles); err != nil {
		t.Fatal(err)
	}
	// A daemon rotates its own log as it appends to it, and opens it anew.
	n2.eventLog.close()
	n2.recordEvent(root, DaemonEvent{Type: "container", Action: "start", Subject: "after"})
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := output.String(); !strings.Contains(got, `"subject":"before"`) || !strings.Contains(got, `"subject":"after"`) {
		t.Fatalf("followed %q across a rotation, want both events", got)
	}
}

// The daemon keeps its event log open from one event to the next, rotates it
// by the size it has written, and opens it again once rotated.
func TestEventLogStaysOpenAndRotatesByWhatItWrote(t *testing.T) {
	root := t.TempDir()
	server := &daemonServer{}
	path := server.eventLogPath(root)
	server.recordEvent(root, DaemonEvent{Type: "container", Action: "start", Subject: "first"})
	opened := server.eventLog.file
	if opened == nil {
		t.Fatal("the event log was not kept open")
	}
	server.recordEvent(root, DaemonEvent{Type: "container", Action: "start", Subject: "second"})
	if server.eventLog.file != opened {
		t.Fatal("the event log was opened again for the next event")
	}
	data, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(data), `"subject":"first"`) || !strings.Contains(string(data), `"subject":"second"`) {
		t.Fatalf("the log after two events: %q, %v", data, err)
	}
	if server.eventLog.size != int64(len(data)) {
		t.Errorf("the size kept is %d, the log's %d", server.eventLog.size, len(data))
	}
	// As if the daemon had written the log full.
	if err := os.Truncate(path, daemonEventMaxBytes); err != nil {
		t.Fatal(err)
	}
	server.eventLog.size = daemonEventMaxBytes
	server.recordEvent(root, DaemonEvent{Type: "container", Action: "start", Subject: "third"})
	if server.eventLog.file == opened {
		t.Error("a full log was not opened again")
	}
	if data, err := os.ReadFile(path); err != nil || strings.Contains(string(data), `"subject":"first"`) {
		t.Errorf("the log after it was full: %q, %v; want it rotated", data, err)
	}
}
