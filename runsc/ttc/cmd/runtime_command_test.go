// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"gvisor.dev/gvisor/pkg/sentry/control/controlapi"
	"gvisor.dev/gvisor/pkg/urpc"
	"gvisor.dev/gvisor/runsc/boot"
	runsccmd "gvisor.dev/gvisor/runsc/cmd"
	"gvisor.dev/gvisor/runsc/container"
)

// TestExecFailureStatus checks that an exec that fails reports Docker's exit
// status: 1 for a user the sandbox refused, 127 and 126 for a process it did
// not start for want of an executable or working directory or for lack of
// permission, and otherwise 128, which leaves the runtime's loss to be found.
func TestExecFailureStatus(t *testing.T) {
	start := func(err error) error {
		return &runsccmd.ExecStartError{Err: fmt.Errorf("executing processes for container: %w", fmt.Errorf("executing command %q in sandbox: %w", "x", err))}
	}
	for _, test := range []struct {
		name string
		err  error
		want int
	}{
		{"local error", errors.New("parsing process spec: no such file or directory"), 128},
		{"user refused", &runsccmd.ExecUserError{Err: urpc.RemoteError{Message: `resolving user "x": unable to find user x: no matching entries in passwd file`}}, 1},
		{"user unanswered", &runsccmd.ExecUserError{Err: errors.New("connecting to control server at PID 1: connection refused")}, 128},
		{"executable not found", start(urpc.RemoteError{Message: `error finding executable "nope" in PATH [/bin]: no such file or directory`}), 127},
		{"missing working directory", start(urpc.RemoteError{Message: `failed to find initial working directory "/x": no such file or directory`}), 127},
		{"executable not permitted", start(urpc.RemoteError{Message: "failed to load /etc/passwd: permission denied"}), 126},
		{"working directory a file", start(urpc.RemoteError{Message: `failed to find initial working directory "/etc/passwd": not a directory`}), 126},
		{"other start error", start(urpc.RemoteError{Message: "invalid argument"}), 128},
		{"start unanswered", start(errors.New("connecting to control server at PID 1: dial unix /run/x: connect: no such file or directory")), 128},
		{"other sandbox error", fmt.Errorf("waiting: %w", urpc.RemoteError{Message: "no such file or directory"}), 128},
	} {
		if got := execFailureStatus(test.err); got != test.want {
			t.Errorf("%s: execFailureStatus(%v) = %d, want %d", test.name, test.err, got, test.want)
		}
	}
}

func TestRunscCommandUsesEmbeddedRuntime(t *testing.T) {
	command := runscCommand("/opt/ttc/ttcd", "--root", "/tmp/root", "list")
	want := []string{"/opt/ttc/ttcd", "runsc", "--root", "/tmp/root", "list"}
	if !reflect.DeepEqual(command.Args, want) {
		t.Fatalf("runscCommand(ttcd).Args = %q, want %q", command.Args, want)
	}
}

func TestRunscCommandKeepsExplicitDevelopmentRuntime(t *testing.T) {
	command := runscCommand("/tmp/fake-runsc", "list")
	want := []string{"/tmp/fake-runsc", "list"}
	if !reflect.DeepEqual(command.Args, want) {
		t.Fatalf("runscCommand(fake-runsc).Args = %q, want %q", command.Args, want)
	}
}

func TestEmbeddedRuntimeCommandAnswersOnlyWhatItRuns(t *testing.T) {
	root := t.TempDir()
	for _, args := range [][]string{
		{"list"},
		{"list", "--format=json"},
		{"state"},
		{"delete", "--force", "family"},
		{"timetravel", "family", "fork", "b1"},
		{"timetravel", "--source", "main", "family", "fork"},
		{"timetravel", "--source", "main", "family", "pause", "b1"},
		{"timetravel", "--source", "main", "--filesystem-origins-fd=3", "family", "fork", "b1"},
		{"timetravel", "--console", "c1", "--max-bytes", "10", "family", "console-read", "main"},
		{"timetravel", "--console", "c1", "family", "console-read", "main"},
		{"timetravel", "--console", "c1", "family", "console-write"},
		{"timetravel", "--console", "c1", "--wait-timeout=soon", "family", "console-wait", "main"},
		{"timetravel", "--signal", "15", "family", "pause", "main"},
		{"timetravel", "--signal", "TERM", "family", "signal", "main"},
		{"timetravel", "family", "signal", "main"},
		{"timetravel", "family", "ps"},
		{"timetravel", "family", "branches", "main"},
		{"timetravel", "family", "pause", "main", "extra"},
		{"timetravel", "family", "filesystem-publish"},
		{"timetravel", "family", "page-load-status"},
		{"timetravel", "--signal", "15", "family", "distributed-status", "tx1"},
		{"timetravel", "--versions", "family", "stats", "main"},
		{"timetravel", "family", "size", "main", "extra"},
	} {
		if output, answered, err := embeddedRuntimeCommand(root, args); answered {
			t.Errorf("embeddedRuntimeCommand(%q) = %q, %v, answered; want it left to the runtime", args, output, err)
		}
	}
	output, answered, err := embeddedRuntimeCommand(root, []string{"list", "--format=json", "--sandbox"})
	if !answered || err != nil || string(output) != "null" {
		t.Fatalf("listing an empty root = %q, %t, %v; want null, answered", output, answered, err)
	}
	for _, args := range [][]string{
		{"state", "missing"},
		{"timetravel", "missing", "branches"},
		{"timetravel", "missing", "pause", "main"},
		{"timetravel", "--signal", "15", "--all", "missing", "signal", "main"},
		{"timetravel", "--source", "main", "missing", "fork", "b1"},
		{"timetravel", "--source", "main", "--paused", "--quarantine", "missing", "fork", "b1", "b2"},
		{"timetravel", "--source", "main", "--wipe-on-fork", "--paused", "missing", "fork", "b1"},
		{"timetravel", "--console", "c1", "--data-base64", "aGk=", "missing", "console-write", "main"},
		{"timetravel", "--console", "c1", "--data-base64", "!!", "family", "console-write", "main"},
		{"timetravel", "--console", "c1", "--wait-stdin", "--wait-timeout=1s", "missing", "console-wait", "main"},
		{"timetravel", "--console", "c1", "missing", "console-close-stdin", "main"},
		{"timetravel", "--console", "c1", "missing", "console-stat", "main"},
		{"timetravel", "missing", "filesystem-publish", "main"},
		{"timetravel", "missing", "filesystem-publish", "main", "b1", "b2"},
		{"timetravel", "missing", "page-load-status", "main"},
		{"timetravel", "missing", "distributed-dependency", "main"},
		{"timetravel", "missing", "distributed-filesystem-drain-status", "main"},
		{"timetravel", "missing", "distributed-status", "tx1"},
		{"timetravel", "missing", "distributed-complete", "tx1"},
		{"timetravel", "missing", "distributed-cancel", "tx1"},
		{"timetravel", "missing", "distributed-drain", "main"},
		{"timetravel", "missing", "distributed-filesystem-drain", "main"},
		{"timetravel", "missing", "filesystem-reclaim", "main"},
		{"timetravel", "missing", "size", "main"},
		{"timetravel", "missing", "stats", "main"},
	} {
		_, answered, err := embeddedRuntimeCommand(root, args)
		if !answered || err == nil {
			t.Errorf("embeddedRuntimeCommand(%q) of a missing sandbox: answered %t, err %v; want an error", args, answered, err)
		}
		// A source's drain of a remote fork whose target is gone stops
		// waiting for it on the target node's answer, as it did on the
		// runtime's.
		if len(args) == 4 && strings.HasPrefix(args[2], "distributed-") && strings.HasSuffix(args[2], "drain") && !distributedTargetGone(err) {
			t.Errorf("embeddedRuntimeCommand(%q) of a missing sandbox: %v, which distributedTargetGone does not take for a target gone", args, err)
		}
	}
}

func TestEmbeddedRuntimeCommandWithFilesAnswersOnlyWhatItRuns(t *testing.T) {
	root := t.TempDir()
	files := make([]*os.File, 4)
	for i := range files {
		file, err := os.CreateTemp(t.TempDir(), "inherited")
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		files[i] = file
	}
	for _, args := range [][]string{
		{"timetravel", "--dehydration-fd=3", "family", "dehydrate"},
		{"timetravel", "--dehydration-fd", "3", "family", "dehydrate", "b1"},
		{"timetravel", "--dehydration-fd=three", "family", "dehydrate", "b1"},
		{"timetravel", "--dehydration-graph-stream-filtered=true", "family", "dehydrate-export", "b1"},
		{"timetravel", "--dehydration-graph-stream-filtered", "--dehydration-fd=3", "family", "dehydrate", "b1"},
		{"timetravel", "--dehydration-config-fd=3", "family", "dehydrate", "b1"},
		{"timetravel", "--dehydration-config-fd=3", "family", "dehydrate-export", "b1"},
		{"timetravel", "--dehydration-graph-stream-fd=3", "family", "dehydrate-restore", "b1"},
		{"timetravel", "--image-path=/tmp/image", "family", "checkpoint", "b1"},
		{"timetravel", "--filesystem-origins-fd=3", "--source", "main", "family", "fork", "b1"},
		{"timetravel", "--dehydration-fd=3", "family", "fork", "b1"},
		{"run", "--bundle", "/tmp/bundle", "--exec-fd", "3", "cp"},
	} {
		if output, answered, err := embeddedRuntimeCommandWithFiles(root, files, args); answered {
			t.Errorf("embeddedRuntimeCommandWithFiles(%q) = %q, %v, answered; want it left to the runtime", args, output, err)
		}
	}
	for _, args := range [][]string{
		{"timetravel", "--dehydration-fd=3", "missing", "dehydrate", "b1"},
		{"timetravel", "--dehydration-fd=7", "missing", "dehydrate", "b1"},
		{"timetravel", "--dehydration-graph-stream-fd=3", "--dehydration-graph-stream-filtered", "missing", "dehydrate-export", "b1"},
		{"timetravel", "--dehydration-graph-stream-fd=3", "--dehydration-fd=4", "missing", "dehydrate-export", "b1"},
		{"timetravel", "--dehydration-fd=4", "missing", "dehydrate-export", "b1"},
		{"timetravel", "--dehydration-graph-stream-fd=2", "missing", "dehydrate-export", "b1"},
		{"timetravel", "--dehydration-fd=3", "missing", "dehydrate-restore", "b1"},
	} {
		if _, answered, err := embeddedRuntimeCommandWithFiles(root, files, args); !answered || err == nil {
			t.Errorf("embeddedRuntimeCommandWithFiles(%q) of a missing sandbox: answered %t, err %v; want an error", args, answered, err)
		}
	}
}

func TestEmbeddedRestoreArgsAreTheRuntimes(t *testing.T) {
	config := func(t *testing.T, args boot.DurableDehydrationRestoreArgs, trailing string) *os.File {
		t.Helper()
		encoded, err := json.Marshal(&args)
		if err != nil {
			t.Fatal(err)
		}
		file, err := newConfigMemFD("restore-config", append(encoded, trailing...))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { file.Close() })
		return file
	}
	inheritedFiles := func(t *testing.T, n int) []*os.File {
		t.Helper()
		files := make([]*os.File, n)
		for i := range files {
			file, err := os.CreateTemp(t.TempDir(), "inherited")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { file.Close() })
			files[i] = file
		}
		return files
	}
	parse := func(files []*os.File, branch string, flags map[string]int) (*boot.DurableDehydrationRestoreArgs, error) {
		flag := func(name string, unset int) int {
			if n, ok := flags[name]; ok {
				return n
			}
			return unset
		}
		inherited := func(fd int, what string) (*os.File, error) {
			if fd < 3 || fd-3 >= len(files) {
				return nil, errors.New("invalid " + what)
			}
			return files[fd-3], nil
		}
		return embeddedRestoreArgs(files, branch, flag, inherited)
	}
	// As dehydrate-restore's caller passes them: config, metadata, manifest,
	// objects, the cold memory stream, targets, filesystem streams.
	files := inheritedFiles(t, 9)
	files[0] = config(t, boot.DurableDehydrationRestoreArgs{ID: "b1", GraphRemote: true, FilesystemConnections: 2}, "")
	flags := map[string]int{
		"dehydration-config-fd": 3, "dehydration-fd": 4, "dehydration-graph-manifest-fd": 5, "dehydration-graph-objects-fd": 6,
		"dehydration-memory-remote-fd": 7, "dehydration-targets-start-fd": 8, "dehydration-targets-count": 2,
		"dehydration-filesystems-start-fd": 10, "dehydration-filesystems-count": 2,
	}
	args, err := parse(files, "b1", flags)
	if err != nil {
		t.Fatalf("embeddedRestoreArgs: %v", err)
	}
	if want := files[1:]; !reflect.DeepEqual(args.FilePayload.Files, want) {
		t.Errorf("restore files %v, want %v: metadata, manifest, objects, cold memory, targets, filesystems", args.FilePayload.Files, want)
	}
	if args.ID != "b1" || !args.GraphRemote || args.FilesystemConnections != 2 {
		t.Errorf("restore arguments %+v, want those of the configuration", args)
	}
	for name, c := range map[string]struct {
		config *os.File
		branch string
		flags  map[string]int
	}{
		"another branch's":       {config: config(t, boot.DurableDehydrationRestoreArgs{ID: "b2"}, ""), branch: "b1"},
		"trailing data":          {config: config(t, boot.DurableDehydrationRestoreArgs{ID: "b1"}, "{}"), branch: "b1"},
		"no metadata":            {config: config(t, boot.DurableDehydrationRestoreArgs{ID: "b1"}, ""), branch: "b1", flags: map[string]int{"dehydration-fd": -1}},
		"no cold memory stream":  {config: config(t, boot.DurableDehydrationRestoreArgs{ID: "b1", GraphRemote: true}, ""), branch: "b1"},
		"too few filesystems":    {config: config(t, boot.DurableDehydrationRestoreArgs{ID: "b1", FilesystemConnections: 1}, ""), branch: "b1"},
		"targets past the files": {config: config(t, boot.DurableDehydrationRestoreArgs{ID: "b1"}, ""), branch: "b1", flags: map[string]int{"dehydration-targets-start-fd": 7, "dehydration-targets-count": 3}},
	} {
		files := inheritedFiles(t, 6)
		files[0] = c.config
		flags := map[string]int{"dehydration-config-fd": 3, "dehydration-fd": 4, "dehydration-graph-manifest-fd": 5, "dehydration-graph-objects-fd": 6}
		for flag, n := range c.flags {
			flags[flag] = n
		}
		if _, err := parse(files, c.branch, flags); err == nil {
			t.Errorf("%s: embeddedRestoreArgs succeeded, want an error", name)
		}
	}
}

// fillDistinct sets every field of v, a settable struct, and of the structs
// it holds, to a value no other field has.
func fillDistinct(v reflect.Value, next *int) {
	switch v.Kind() {
	case reflect.Struct:
		if v.Type() == reflect.TypeFor[time.Time]() {
			*next++
			v.Set(reflect.ValueOf(time.Unix(int64(1_800_000_000+*next), int64(*next)).UTC()))
			return
		}
		for i := range v.NumField() {
			if v.Type().Field(i).IsExported() {
				fillDistinct(v.Field(i), next)
			}
		}
	case reflect.String:
		*next++
		v.SetString("value-" + strconv.Itoa(*next))
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		*next++
		v.SetInt(int64(*next))
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		*next++
		v.SetUint(uint64(*next))
	}
}

// TestRunscBranchInfoOfIsItsEncoding checks that the embedded runtime's
// listing of a branch is what decoding runsc's encoding of it gives.
func TestRunscBranchInfoOfIsItsEncoding(t *testing.T) {
	var branch boot.BranchInfo
	next := 0
	fillDistinct(reflect.ValueOf(&branch).Elem(), &next)
	encoded, err := json.Marshal(branch)
	if err != nil {
		t.Fatal(err)
	}
	var want runscBranchInfo
	if err := json.Unmarshal(encoded, &want); err != nil {
		t.Fatal(err)
	}
	got := runscBranchInfoOf(branch)
	if !got.CreatedAt.Equal(want.CreatedAt) {
		t.Fatalf("CreatedAt %v, want %v", got.CreatedAt, want.CreatedAt)
	}
	got.CreatedAt, want.CreatedAt = time.Time{}, time.Time{}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("runscBranchInfoOf(%+v) = %+v, want %+v", branch, got, want)
	}
	// Each field of the listing was set.
	var zero runscBranchInfo
	wantValue, zeroValue := reflect.ValueOf(want), reflect.ValueOf(zero)
	var unset func(path string, v, z reflect.Value)
	unset = func(path string, v, z reflect.Value) {
		if v.Kind() == reflect.Struct && v.Type() != reflect.TypeFor[time.Time]() {
			for i := range v.NumField() {
				unset(path+"."+v.Type().Field(i).Name, v.Field(i), z.Field(i))
			}
			return
		}
		if v.Type() != reflect.TypeFor[time.Time]() && v.Equal(z) {
			t.Errorf("%s is not listed", path)
		}
	}
	unset("runscBranchInfo", wantValue, zeroValue)
}

// TestProcessInfosOfIsTheirEncoding checks that the embedded runtime's lists
// of a branch's processes are what decoding runsc's encoding of them gives.
func TestProcessInfosOfIsTheirEncoding(t *testing.T) {
	var process controlapi.Process
	next := 0
	fillDistinct(reflect.ValueOf(&process).Elem(), &next)
	process.Threads = []int32{7, 9}
	for _, listed := range [][]*controlapi.Process{nil, {}, {&process, nil, {PID: 3, Threads: []int32{}}}} {
		encoded, err := json.Marshal(listed)
		if err != nil {
			t.Fatal(err)
		}
		var want []ProcessInfo
		if err := json.Unmarshal(encoded, &want); err != nil {
			t.Fatal(err)
		}
		if got := processInfosOf(listed); !reflect.DeepEqual(got, want) {
			t.Fatalf("processInfosOf(%s) = %+v, want %+v", encoded, got, want)
		}
	}
	// Each field of a process was set.
	got := processInfosOf([]*controlapi.Process{&process})[0]
	value := reflect.ValueOf(got)
	for i := range value.NumField() {
		if value.Field(i).IsZero() {
			t.Errorf("ProcessInfo.%s is not listed", value.Type().Field(i).Name)
		}
	}
}

func TestEmbeddedContainersAreCurrent(t *testing.T) {
	root := t.TempDir()
	id := container.FullID{SandboxID: "family", ContainerID: "family"}
	encode := func(status container.Status) []byte {
		t.Helper()
		data, err := json.Marshal(map[string]any{
			"id": id.ContainerID, "spec": map[string]any{}, "status": status,
			"sandbox": map[string]any{"id": id.SandboxID},
		})
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	stateFile := &container.StateFile{RootDir: root, ID: id}
	if err := stateFile.LockForNew(); err != nil {
		t.Fatal(err)
	}
	if err := stateFile.SaveLocked(json.RawMessage(encode(container.Running))); err != nil {
		t.Fatal(err)
	}
	stateFile.UnlockOrDie()
	paths, err := filepath.Glob(filepath.Join(root, "*.state"))
	if err != nil || len(paths) != 1 {
		t.Fatalf("state files %v, %v; want one", paths, err)
	}
	// save replaces the state file, as StateFile.SaveLocked does.
	save := func(status container.Status) {
		t.Helper()
		if err := os.WriteFile(paths[0]+".tmp", encode(status), 0640); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(paths[0]+".tmp", paths[0]); err != nil {
			t.Fatal(err)
		}
	}
	cache := embeddedContainerCache{max: 2}
	first, err := cache.load(root, id)
	if err != nil {
		t.Fatal(err)
	}
	if first.Status != container.Running {
		t.Errorf("loaded %v, want running", first.Status)
	}
	if again, err := cache.load(root, id); err != nil || again != first {
		t.Errorf("loaded again %p, %v; want the same container, %p", again, err, first)
	}
	save(container.Paused)
	saved, err := cache.load(root, id)
	if err != nil {
		t.Fatal(err)
	}
	if saved == first || saved.Status != container.Paused {
		t.Errorf("after a save, loaded %p, %v; want a new container, paused", saved, saved.Status)
	}
	if first.Status != container.Running {
		t.Errorf("the container loaded before the save is %v now, want running", first.Status)
	}
	// Through loadEmbeddedContainer, only a load without the check is
	// shared.
	if c, err := loadEmbeddedContainer(root, id.ContainerID, container.LoadOpts{SkipCheck: true}); err != nil || c == nil || c.Status != container.Paused {
		t.Errorf("loadEmbeddedContainer: %v, %v; want paused", c, err)
	} else if other, err := loadEmbeddedContainer(root, id.ContainerID, container.LoadOpts{SkipCheck: true}); err != nil || other != c {
		t.Errorf("loadEmbeddedContainer again: %p, %v; want %p", other, err, c)
	}
	if err := os.Remove(paths[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := cache.load(root, id); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("after the state file went: %v, want not exist", err)
	}
	if len(cache.entries) != 0 {
		t.Errorf("after the state file went, the cache keeps %d", len(cache.entries))
	}
	// The cache keeps at most max.
	for i := 0; i < 3; i++ {
		other := container.FullID{SandboxID: fmt.Sprintf("other%d", i), ContainerID: fmt.Sprintf("other%d", i)}
		stateFile := &container.StateFile{RootDir: root, ID: other}
		if err := stateFile.LockForNew(); err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(map[string]any{
			"id": other.ContainerID, "spec": map[string]any{}, "status": container.Running,
			"sandbox": map[string]any{"id": other.SandboxID},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := stateFile.SaveLocked(json.RawMessage(data)); err != nil {
			t.Fatal(err)
		}
		stateFile.UnlockOrDie()
		if _, err := cache.load(root, other); err != nil {
			t.Fatal(err)
		}
	}
	if len(cache.entries) != 2 {
		t.Errorf("the cache keeps %d, want 2", len(cache.entries))
	}
}

func TestEmbeddedRuntimeFamiliesLeaveSharedContainers(t *testing.T) {
	root := t.TempDir()
	id := container.FullID{SandboxID: "gone", ContainerID: "gone"}
	stateFile := &container.StateFile{RootDir: root, ID: id}
	if err := stateFile.LockForNew(); err != nil {
		t.Fatal(err)
	}
	// A running container whose sandbox is gone: its process is none.
	data, err := json.Marshal(map[string]any{
		"id": id.ContainerID, "spec": map[string]any{}, "status": container.Running,
		"sandbox": map[string]any{"id": id.SandboxID, "pid": 0},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := stateFile.SaveLocked(json.RawMessage(data)); err != nil {
		t.Fatal(err)
	}
	stateFile.UnlockOrDie()
	families, err := embeddedRuntimeFamilies(root, []string{id.ContainerID}, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(families) != 1 || families[0].ID != id.ContainerID {
		t.Fatalf("families %+v, want %s alone", families, id.ContainerID)
	}
	if got := normalizeLifecycleState(families[0].State); got != "stopped" && got != "exited" {
		t.Errorf("%s lists as %q, want it stopped", id.ContainerID, families[0].State)
	}
	c, err := embeddedContainers.load(root, id)
	if err != nil {
		t.Fatal(err)
	}
	if c.Status != container.Running {
		t.Errorf("the shared container is %v after the listing, want running as its state says", c.Status)
	}
}

// A look for a container that is not there, by its exact ID, leaves nothing
// in the runtime's root. ttcd looks for a family's runtime on a node that may
// no longer run it, and runsc locked the container before finding it
// missing, which made its lock file: a node kept one for each runtime it had
// deleted and then looked for, until it restarted.
func TestLookingForAMissingContainerLeavesNothing(t *testing.T) {
	root := t.TempDir()
	id := container.FullID{SandboxID: "family", ContainerID: "family"}
	stateFile := &container.StateFile{RootDir: root, ID: id}
	if err := stateFile.LockForNew(); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(map[string]any{
		"id": id.ContainerID, "spec": map[string]any{}, "status": container.Running,
		"sandbox": map[string]any{"id": id.SandboxID},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := stateFile.SaveLocked(json.RawMessage(data)); err != nil {
		t.Fatal(err)
	}
	stateFile.UnlockOrDie()
	// The cache holds the container, as a listing before its deletion
	// left it; the deletion removes its state and its lock.
	cache := embeddedContainerCache{max: 2}
	if _, err := cache.load(root, id); err != nil {
		t.Fatal(err)
	}
	if err := stateFile.Destroy(); err != nil {
		t.Fatal(err)
	}
	leftNothing := func(after string) {
		t.Helper()
		entries, err := os.ReadDir(root)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			t.Errorf("after %s, the root holds %s", after, entry.Name())
		}
	}
	leftNothing("the deletion")
	for _, look := range []struct {
		name string
		load func() (*container.Container, error)
	}{
		{"a load of the container the cache held", func() (*container.Container, error) {
			return cache.load(root, id)
		}},
		{"a shared load", func() (*container.Container, error) {
			return loadEmbeddedContainer(root, id.ContainerID, container.LoadOpts{SkipCheck: true})
		}},
		{"a checked load", func() (*container.Container, error) {
			return loadEmbeddedContainer(root, id.ContainerID, container.LoadOpts{})
		}},
		{"runsc's load", func() (*container.Container, error) {
			return container.Load(root, id, container.LoadOpts{Exact: true})
		}},
	} {
		if c, err := look.load(); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: %v, %v; want not exist", look.name, c, err)
		}
		leftNothing(look.name)
	}
	if families, err := embeddedRuntimeFamilies(root, []string{id.ContainerID}, true); err != nil || len(families) != 0 {
		t.Errorf("listing: %+v, %v; want none", families, err)
	}
	leftNothing("a listing")
}
