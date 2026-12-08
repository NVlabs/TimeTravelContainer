// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"strconv"
	"testing"
	"time"

	"gvisor.dev/gvisor/pkg/sentry/control/controlapi"
	"gvisor.dev/gvisor/runsc/boot"
)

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
		{"timetravel", "--console", "c1", "--data-base64", "aGk=", "missing", "console-write", "main"},
		{"timetravel", "--console", "c1", "--data-base64", "!!", "family", "console-write", "main"},
		{"timetravel", "--console", "c1", "--wait-stdin", "--wait-timeout=1s", "missing", "console-wait", "main"},
		{"timetravel", "--console", "c1", "missing", "console-close-stdin", "main"},
		{"timetravel", "--console", "c1", "missing", "console-stat", "main"},
		{"timetravel", "missing", "filesystem-publish", "main"},
		{"timetravel", "missing", "filesystem-publish", "main", "b1", "b2"},
	} {
		if _, answered, err := embeddedRuntimeCommand(root, args); !answered || err == nil {
			t.Errorf("embeddedRuntimeCommand(%q) of a missing sandbox: answered %t, err %v; want an error", args, answered, err)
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
