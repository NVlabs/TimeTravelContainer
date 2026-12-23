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
		{ExecOptions, []string{"--session", "s1", "-i", "demo@main", "sh", "-t"}, []string{"--session", "s1", "-i"}},
		{ExecOptions, []string{"--name", "-t", "demo@main"}, []string{"--name", "-t"}},
		{ExecOptions, nil, nil},
	} {
		if got := test.options(test.args); !slices.Equal(got, test.want) {
			t.Errorf("options of %q: %q, want %q", test.args, got, test.want)
		}
	}
}
