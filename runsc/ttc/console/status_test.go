// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package console

import (
	"os"
	"path/filepath"
	"testing"
)

func TestWaitStatusRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "init.wait-status")
	if _, found, err := ReadWaitStatus(path); err != nil || found {
		t.Fatalf("missing ReadWaitStatus=(found=%t, err=%v)", found, err)
	}
	if err := WriteWaitStatus(path, 9); err != nil {
		t.Fatal(err)
	}
	status, found, err := ReadWaitStatus(path)
	if err != nil || !found || status != 9 {
		t.Fatalf("ReadWaitStatus=(%d,%t,%v), want (9,true,nil)", status, found, err)
	}
}

// TestReadWaitStatusOfAnEmptyFile checks that an empty status, which a write
// in place that a full disk cut short, or a host's crash, left, reads as none,
// and that one that is not a status is refused.
func TestReadWaitStatusOfAnEmptyFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "init.wait-status")
	for _, content := range []string{"", "\n", " \n"} {
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		if status, found, err := ReadWaitStatus(path); err != nil || found || status != 0 {
			t.Errorf("ReadWaitStatus of %q=(%d,%t,%v), want (0,false,nil)", content, status, found, err)
		}
	}
	if err := os.WriteFile(path, []byte("partial"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := ReadWaitStatus(path); err == nil {
		t.Error("ReadWaitStatus accepted a status that is not one")
	}
}
