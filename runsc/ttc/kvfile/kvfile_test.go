// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package kvfile

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	lookup := func(name string) (string, bool) {
		if name == "SET" {
			return "from the client", true
		}
		if name == "EMPTY" {
			return "", true
		}
		return "", false
	}
	for _, test := range []struct {
		name   string
		input  string
		lookup func(string) (string, bool)
		want   []string
		err    string
	}{
		{name: "pairs", input: "A=1\nB=two words \nC==x\nD=\n", lookup: lookup, want: []string{"A=1", "B=two words ", "C==x", "D="}},
		{name: "comments and blank lines", input: "# A=1\n\n  \t\n   # B=2\nC=3\n#\n", lookup: lookup, want: []string{"C=3"}},
		{name: "leading white space", input: "  A=1\n\tB= 2\n\u00a0C=3\n", lookup: lookup, want: []string{"A=1", "B= 2", "C=3"}},
		{name: "byte order mark and carriage returns", input: "\ufeffA=1\r\nB=2\r\n\r\n", lookup: lookup, want: []string{"A=1", "B=2"}},
		{name: "byte order mark only first", input: "A=1\n\ufeffB=2\n", lookup: lookup, want: []string{"A=1", "\ufeffB=2"}},
		{name: "names alone", input: "SET\nUNSET\nEMPTY\n", lookup: lookup, want: []string{"SET=from the client", "EMPTY="}},
		{name: "names alone without lookup", input: "flag\nteam=x\n", want: []string{"team=x"}},
		{name: "empty name", input: "A=1\n=x\n", lookup: lookup, err: `line 2 names no variable: "=x"`},
		{name: "empty name after white space", input: "  =x\n", lookup: lookup, err: "line 1 names no variable"},
		{name: "space in a name", input: "A B=1\n", lookup: lookup, err: `line 1: variable "A B" contains white space`},
		{name: "tab in a name alone", input: "A\tB\n", lookup: lookup, err: "contains white space"},
		{name: "space before the equals sign", input: "A =1\n", lookup: lookup, err: "contains white space"},
		{name: "invalid UTF-8", input: "A=1\nB=\xff\n", lookup: lookup, err: "line 2 is not UTF-8"},
		{name: "line too long", input: "A=" + strings.Repeat("x", maxLine) + "\n", lookup: lookup, err: "too long"},
	} {
		got, err := Parse(strings.NewReader(test.input), test.lookup)
		if test.err != "" {
			if err == nil || !strings.Contains(err.Error(), test.err) {
				t.Errorf("%s: Parse=(%q, %v), want error %q", test.name, got, err, test.err)
			}
			continue
		}
		if err != nil || !reflect.DeepEqual(got, test.want) {
			t.Errorf("%s: Parse=(%q, %v), want %q", test.name, got, err, test.want)
		}
	}
}

func TestRead(t *testing.T) {
	dir := t.TempDir()
	name := filepath.Join(dir, "env")
	if err := os.WriteFile(name, []byte("A=1\nB C=2\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Read(name, "environment", nil); err == nil || !strings.Contains(err.Error(), "reading environment file") || !strings.Contains(err.Error(), "line 2") {
		t.Errorf("Read of an invalid file: %v", err)
	}
	if _, err := Read(filepath.Join(dir, "missing"), "label", nil); err == nil || !strings.Contains(err.Error(), "opening label file") || !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Read of a missing file: %v", err)
	}
}
