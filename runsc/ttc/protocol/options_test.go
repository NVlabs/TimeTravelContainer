// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package protocol

import (
	"slices"
	"testing"
)

func TestOptionTakesValue(t *testing.T) {
	for _, test := range []struct {
		takesValue func(string) bool
		arg        string
		want       bool
	}{
		{RunOptionTakesValue, "--name", true},
		{RunOptionTakesValue, "-name", true},
		{RunOptionTakesValue, "-e", true},
		{RunOptionTakesValue, "--e", true},
		{RunOptionTakesValue, "--gfx-fork", true},
		{RunOptionTakesValue, "--nvproxy-fork", true},
		{RunOptionTakesValue, "--interface-name", true},
		{RunOptionTakesValue, "--node", true},
		{RunOptionTakesValue, "-a", true},
		{RunOptionTakesValue, "--attach", true},
		{RunOptionTakesValue, "---name", false},
		{RunOptionTakesValue, "name", false},
		{RunOptionTakesValue, "--name=web", false},
		{RunOptionTakesValue, "--detach", false},
		{RunOptionTakesValue, "--nvproxy", false},
		{RunOptionTakesValue, "--session", false},
		{RunOptionTakesValue, "-", false},
		{RunOptionTakesValue, "--", false},
		{ExecOptionTakesValue, "--session", true},
		{ExecOptionTakesValue, "-e", true},
		{ExecOptionTakesValue, "--env-file", true},
		{ExecOptionTakesValue, "--name", false},
		{ExecOptionTakesValue, "-d", false},
	} {
		if got := test.takesValue(test.arg); got != test.want {
			t.Errorf("%q takes a value: %t, want %t", test.arg, got, test.want)
		}
	}
}

// A run's options end at its image, and an exec's at its container, as Go's
// flag package ends them: what follows is the guest's command.
func TestOptionsEndAtTheFirstOperand(t *testing.T) {
	for _, test := range []struct {
		options func([]string) []string
		args    []string
		want    []string
	}{
		{RunOptions, []string{"-d", "alpine", "ls", "-d"}, []string{"-d"}},
		{RunOptions, []string{"--name", "-d", "-e", "A=1", "--rm", "alpine", "-i"}, []string{"--name", "-d", "-e", "A=1", "--rm"}},
		{RunOptions, []string{"--name=web", "-it", "alpine"}, []string{"--name=web", "-it"}},
		{RunOptions, []string{"--rm", "--", "alpine", "-d"}, []string{"--rm"}},
		{RunOptions, []string{"-", "-d"}, []string{}},
		{RunOptions, []string{"-it", "--name"}, []string{"-it", "--name"}},
		{RunOptions, []string{"--session", "-d", "alpine"}, []string{"--session", "-d"}},
		{RunOptions, []string{"-a", "stdout", "-i", "alpine", "cat"}, []string{"-a", "stdout", "-i"}},
		{ExecOptions, []string{"--session", "s1", "-i", "demo@main", "sh", "-t"}, []string{"--session", "s1", "-i"}},
		{ExecOptions, []string{"--name", "-t", "demo@main"}, []string{"--name", "-t"}},
		{ExecOptions, nil, nil},
	} {
		if got := test.options(test.args); !slices.Equal(got, test.want) {
			t.Errorf("options of %q: %q, want %q", test.args, got, test.want)
		}
	}
}

// A boolean option is set as ttcd's parsing sets it: by either name, after
// one dash or two, with a value or none, or in a cluster of the command's
// short options; the last setting counts.
func TestBoolOptionReadsOptionsAsTtcdParsesThem(t *testing.T) {
	for _, test := range []struct {
		options []string
		want    bool
	}{
		{[]string{"-d"}, true},
		{[]string{"--d"}, true},
		{[]string{"-detach"}, true},
		{[]string{"--detach"}, true},
		{[]string{"--detach=false"}, false},
		{[]string{"-d=false"}, false},
		{[]string{"--d=0"}, false},
		{[]string{"-detach=true"}, true},
		{[]string{"-d", "--detach=false"}, false},
		{[]string{"--detach=false", "-dit"}, true},
		{[]string{"-ti"}, false},
		{[]string{"-tid"}, true},
		{[]string{"--detach=maybe"}, false},
		// Not clusters of -d, nor -d, though they have a d.
		{[]string{"-dns"}, false},
		{[]string{"-add-host"}, false},
		{[]string{"--dit"}, false},
		{[]string{"-dit=1"}, false},
		{[]string{"-e=X_d"}, false},
		{[]string{"---d"}, false},
		{[]string{"--", "-d"}, false},
		{[]string{"d"}, false},
		{nil, false},
	} {
		if got := BoolOption(test.options, 'd', "detach", RunShortBools); got != test.want {
			t.Errorf("BoolOption(%q) = %t, want %t", test.options, got, test.want)
		}
	}
	for _, test := range []struct {
		name string
		got  bool
		want bool
	}{
		{"run --d alpine", RunDetaches([]string{"--d", "alpine"}), true},
		{"run alpine -d", RunDetaches([]string{"alpine", "-d"}), false},
		{"run -dns 1.1.1.1 alpine", RunDetaches([]string{"-dns", "1.1.1.1", "alpine"}), false},
		{"start --a web", StartAttaches([]string{"--a", "web"}), true},
		{"start web -ai", StartAttaches([]string{"web", "-ai"}), true},
		{"start -i web", StartAttaches([]string{"-i", "web"}), false},
		{"attach --i web@main", Interactive("attach", []string{"--i", "web@main"}), true},
		{"attach -it web@main", Interactive("attach", []string{"-it", "web@main"}), false},
		{"start -ai web", Interactive("start", []string{"-ai", "web"}), true},
		{"run -ip 10.0.0.5 alpine ls", Interactive("run", []string{"-ip", "10.0.0.5", "alpine", "ls"}), false},
		{"run --interactive=true alpine", Interactive("run", []string{"--interactive=true", "alpine"}), true},
		{"exec --i web@main sh", Interactive("exec", []string{"--i", "web@main", "sh"}), true},
		{"exec web@main grep -i x", Interactive("exec", []string{"web@main", "grep", "-i", "x"}), false},
		{"ps -i", Interactive("ps", []string{"-i"}), false},
	} {
		if test.got != test.want {
			t.Errorf("%s: %t, want %t", test.name, test.got, test.want)
		}
	}
}
