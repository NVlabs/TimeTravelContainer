// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package protocol

import (
	"os"
	"strings"
	"testing"
)

func TestDaemonRoot(t *testing.T) {
	for _, test := range []struct {
		name string
		env  map[string]string
		want string
		err  string
	}{
		{name: "standalone", env: map[string]string{"TTC_ROOT": "/data/ttc/"}, want: "/data/ttc"},
		{name: "cluster node", env: map[string]string{"TTC_ROOT": "/shared/ttc", "TTC_LOCAL_ROOT": " /local/ttc "}, want: "/local/ttc"},
		{name: "unset", env: map[string]string{}, err: "TTC_ROOT is not set"},
		{name: "relative", env: map[string]string{"TTC_ROOT": "ttc"}, err: "not an absolute path"},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := DaemonRoot(func(name string) string { return test.env[name] })
			if test.err != "" {
				if err == nil || !strings.Contains(err.Error(), test.err) {
					t.Fatalf("DaemonRoot() = %q, %v; want an error containing %q", got, err, test.err)
				}
				return
			}
			if err != nil || got != test.want {
				t.Fatalf("DaemonRoot() = %q, %v; want %q", got, err, test.want)
			}
			if socket := DaemonSocket(got); socket != test.want+"/ttcd.sock" {
				t.Errorf("DaemonSocket(%q) = %q", got, socket)
			}
		})
	}
}

func TestCreateDaemonLogKeepsWhatOthersAppend(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(DaemonLog(root), []byte("the last daemon's\n"), 0600); err != nil {
		t.Fatal(err)
	}
	daemon, err := CreateDaemonLog(root)
	if err != nil {
		t.Fatal(err)
	}
	defer daemon.Close()
	// A sandbox opens the log to append its users' warnings.
	sandbox, err := os.OpenFile(DaemonLog(root), os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer sandbox.Close()
	for _, write := range []struct {
		f    *os.File
		line string
	}{
		{daemon, "ttcd listening\n"},
		{sandbox, "ttcd: warning: container c: a warning\n"},
		{daemon, "a later line of the daemon's\n"},
	} {
		if _, err := write.f.WriteString(write.line); err != nil {
			t.Fatal(err)
		}
	}
	got, err := os.ReadFile(DaemonLog(root))
	if err != nil {
		t.Fatal(err)
	}
	if want := "ttcd listening\nttcd: warning: container c: a warning\na later line of the daemon's\n"; string(got) != want {
		t.Errorf("log = %q, want %q", got, want)
	}
	if info, err := os.Stat(DaemonLog(root)); err != nil || info.Mode().Perm() != 0600 {
		t.Errorf("log mode = %v, %v; want 0600", info.Mode().Perm(), err)
	}
}
