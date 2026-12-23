// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package vfs

import (
	"testing"

	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/sentry/contexttest"
)

// saveDevice is a device with save preparations, which it counts.
type saveDevice struct {
	prepared, resumed int
}

// Open implements Device.Open.
func (*saveDevice) Open(context.Context, *Mount, *Dentry, OpenOptions) (*FileDescription, error) {
	panic("not opened")
}

// PrepareSave implements DeviceSaveRestoreExtension.PrepareSave.
func (d *saveDevice) PrepareSave(context.Context) error {
	d.prepared++
	return nil
}

// BeforeResume implements DeviceSaveRestoreExtension.BeforeResume.
func (d *saveDevice) BeforeResume(context.Context) {
	d.resumed++
}

// A branch loaded from its own image beside a peer takes the peer's
// filesystem resources and nothing of its devices. Their preparation made a
// GPU refuse a peer whose processes used it, for want of a cuda-checkpoint
// that nothing needed, and the load failed.
func TestPrepareSaveFilesystemsLeavesTheDevices(t *testing.T) {
	ctx := contexttest.Context(t)
	vfsObj := &VirtualFilesystem{}
	if err := vfsObj.Init(ctx); err != nil {
		t.Fatalf("VFS init: %v", err)
	}
	dev := &saveDevice{}
	if err := vfsObj.RegisterDevice(CharDevice, 195, 255, dev, &RegisterDeviceOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := vfsObj.PrepareSaveFilesystems(ctx, PrepareSaveOptions{}); err != nil {
		t.Fatal(err)
	}
	vfsObj.BeforeResumeFilesystems(ctx)
	if dev.prepared != 0 || dev.resumed != 0 {
		t.Fatalf("the filesystems alone: the device was prepared %d times and resumed %d", dev.prepared, dev.resumed)
	}
	if err := vfsObj.PrepareSave(ctx, PrepareSaveOptions{}); err != nil {
		t.Fatal(err)
	}
	vfsObj.BeforeResume(ctx)
	if dev.prepared != 1 || dev.resumed != 1 {
		t.Fatalf("a save: the device was prepared %d times and resumed %d, want once each", dev.prepared, dev.resumed)
	}
}
