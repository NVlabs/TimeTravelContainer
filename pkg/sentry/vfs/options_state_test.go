// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package vfs

import (
	"bytes"
	"context"
	"testing"

	"gvisor.dev/gvisor/pkg/state"
)

// TestMountOptionsSaveRestore verifies that the options an fsopen(2) context
// holds between FSCONFIG_CMD_CREATE and fsmount(2) survive a checkpoint. A
// sandbox holding such a context failed every checkpoint while
// GetFilesystemOptions was not savable.
func TestMountOptionsSaveRestore(t *testing.T) {
	source := &MountOptions{
		Flags:    MountFlags{NoExec: true, NoSUID: true},
		ReadOnly: true,
		GetFilesystemOptions: GetFilesystemOptions{
			InternalMount: true,
			Data:          "nr_inodes=23456,mode=0755",
		},
	}
	var image bytes.Buffer
	if _, err := state.Save(context.Background(), &image, source); err != nil {
		t.Fatalf("state.Save: %v", err)
	}
	var restored MountOptions
	if _, err := state.Load(context.Background(), bytes.NewReader(image.Bytes()), &restored); err != nil {
		t.Fatalf("state.Load: %v", err)
	}
	if restored != *source {
		t.Fatalf("restored %+v, want %+v", restored, *source)
	}
}
