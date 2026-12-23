// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package protocol

import "testing"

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
