// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package kvfile reads the environment and label files that ttc run, create
// and exec name, as Docker's CLI reads them: ttc reads them where it runs,
// and ttcd those that a request names.
package kvfile

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"os"
	"strings"
	"unicode"
	"unicode/utf8"
)

// maxLine is the length of the longest line a file may have.
const maxLine = 1 << 20

// Read reads name, an environment or a label file as kind says, as Parse
// does.
func Read(name, kind string, lookup func(string) (string, bool)) ([]string, error) {
	file, err := os.Open(name)
	if err != nil {
		return nil, fmt.Errorf("opening %s file %q: %w", kind, name, err)
	}
	defer file.Close()
	values, err := Parse(file, lookup)
	if err != nil {
		return nil, fmt.Errorf("reading %s file %q: %w", kind, name, err)
	}
	return values, nil
}

// Parse returns the NAME=VALUE pairs of the lines that r reads, as Docker's
// CLI has them. A line is NAME=VALUE, whose VALUE is kept as it is, or NAME
// alone, which takes the value that lookup finds for it, and is left out
// where lookup, if any, finds none. White space that a line starts with is
// dropped, as are a carriage return that it ends with and a byte order mark
// that the first starts with, and lines that are blank or start with #. A
// NAME may be neither empty nor hold a space or a tab, and the lines must be
// UTF-8.
func Parse(r io.Reader, lookup func(string) (string, bool)) ([]string, error) {
	var values []string
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 4096), maxLine)
	for number := 1; scanner.Scan(); number++ {
		line := scanner.Bytes()
		if number == 1 {
			line = bytes.TrimPrefix(line, []byte("\ufeff"))
		}
		if !utf8.Valid(line) {
			return nil, fmt.Errorf("line %d is not UTF-8", number)
		}
		text := strings.TrimLeftFunc(strings.TrimSuffix(string(line), "\r"), unicode.IsSpace)
		if text == "" || strings.HasPrefix(text, "#") {
			continue
		}
		name, value, hasValue := strings.Cut(text, "=")
		if name == "" {
			return nil, fmt.Errorf("line %d names no variable: %q", number, text)
		}
		if strings.ContainsAny(name, " \t") {
			return nil, fmt.Errorf("line %d: variable %q contains white space", number, name)
		}
		if !hasValue {
			found := false
			if lookup != nil {
				value, found = lookup(name)
			}
			if !found {
				continue
			}
		}
		values = append(values, name+"="+value)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return values, nil
}
