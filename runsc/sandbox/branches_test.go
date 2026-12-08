// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package sandbox_test

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"gvisor.dev/gvisor/pkg/control/server"
	"gvisor.dev/gvisor/pkg/sentry/control/controlapi"
	"gvisor.dev/gvisor/runsc/boot"
	"gvisor.dev/gvisor/runsc/sandbox"
)

// containerManager answers the calls that list what a family's branches run,
// as the family's Sentry does: its name is that of the Sentry's receiver of
// the calls, which is why this test's package is apart from the sandbox's,
// whose tests have a containerManager of their own. Its value has the calls
// for one branch alone, as a Sentry of a build before the calls for several
// has; its pointer has those calls too.
type containerManager struct {
	processes map[string][]*controlapi.Process
	// calls counts the calls for one branch.
	calls *int
}

var errNoBranch = errors.New("no such branch")

func (cm containerManager) BranchProcesses(args *boot.BranchProcessesArgs, out *[]*controlapi.Process) error {
	*cm.calls++
	processes, ok := cm.processes[args.BranchID]
	if !ok {
		return errNoBranch
	}
	*out = processes
	return nil
}

func (cm *containerManager) BranchesProcesses(args *boot.BranchesProcessesArgs, out *[]boot.BranchProcessesResult) error {
	for _, id := range args.BranchIDs {
		processes, ok := cm.processes[id]
		if !ok {
			*out = append(*out, boot.BranchProcessesResult{Error: errNoBranch.Error()})
			continue
		}
		*out = append(*out, boot.BranchProcessesResult{Processes: processes})
	}
	return nil
}

// serve answers the calls of a sandbox it returns with manager, as a Sentry
// of a build with the calls for several branches does if batched, and as one
// before them does otherwise.
func serve(t *testing.T, manager *containerManager, batched bool) *sandbox.Sandbox {
	t.Helper()
	dir, err := os.MkdirTemp("", "ttcctl-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "control")
	srv, err := server.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if batched {
		srv.Register(manager)
	} else {
		srv.Register(*manager)
	}
	srv.StartServing()
	t.Cleanup(func() { srv.Stop(0) })
	return &sandbox.Sandbox{ID: "family", ControlSocketPath: path}
}

func TestBranchesProcesses(t *testing.T) {
	branches := map[string][]*controlapi.Process{
		"a": {{PID: 1, Cmd: "init"}},
		"b": {{PID: 1, Cmd: "init"}, {PID: 7, PPID: 1, Cmd: "sh"}},
	}
	for _, batched := range []bool{true, false} {
		calls := 0
		s := serve(t, &containerManager{processes: branches, calls: &calls}, batched)
		processes, errs, err := s.BranchesProcesses([]string{"a", "gone", "b"}, "family")
		if err != nil {
			t.Fatalf("batched=%t: %v", batched, err)
		}
		if !reflect.DeepEqual(processes, [][]*controlapi.Process{branches["a"], nil, branches["b"]}) {
			t.Errorf("batched=%t: processes %v", batched, processes)
		}
		want := `listing processes in live branch "gone": no such branch`
		if errs[0] != nil || errs[2] != nil || errs[1] == nil || errs[1].Error() != want {
			t.Errorf("batched=%t: errors %v, want only %q", batched, errs, want)
		}
		// A Sentry without the call for several branches is asked for each.
		if want := map[bool]int{true: 0, false: 3}[batched]; calls != want {
			t.Errorf("batched=%t: %d calls for one branch, want %d", batched, calls, want)
		}
	}
}
