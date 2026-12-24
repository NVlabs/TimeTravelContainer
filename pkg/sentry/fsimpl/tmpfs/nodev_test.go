// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package tmpfs

import (
	"testing"

	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/errors"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/fspath"
	"gvisor.dev/gvisor/pkg/sentry/contexttest"
	"gvisor.dev/gvisor/pkg/sentry/kernel/auth"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
)

// openCountingDevice is a character device whose opens fail with ENOTTY, so
// that a test sees whether an open reached it.
type openCountingDevice struct {
	opens int
}

// Open implements vfs.Device.Open.
func (d *openCountingDevice) Open(context.Context, *vfs.Mount, *vfs.Dentry, vfs.OpenOptions) (*vfs.FileDescription, error) {
	d.opens++
	return nil, linuxerr.ENOTTY
}

// TestNodevMountRefusesDevices checks that a device node on a tmpfs mounted
// nodev does not open, with EACCES as Linux's may_open_dev refuses it, before
// its device is looked up, and that one on a tmpfs mounted without nodev
// reaches its device.
func TestNodevMountRefusesDevices(t *testing.T) {
	for _, test := range []struct {
		name    string
		noDev   bool
		mode    linux.FileMode
		want    *errors.Error
		reaches bool
	}{
		{"character device", false, linux.ModeCharacterDevice, linuxerr.ENOTTY, true},
		{"character device on nodev", true, linux.ModeCharacterDevice, linuxerr.EACCES, false},
		{"unregistered block device", false, linux.ModeBlockDevice, linuxerr.ENXIO, false},
		{"block device on nodev", true, linux.ModeBlockDevice, linuxerr.EACCES, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := contexttest.Context(t)
			creds := auth.CredentialsFromContext(ctx)
			vfsObj := &vfs.VirtualFilesystem{}
			if err := vfsObj.Init(ctx); err != nil {
				t.Fatalf("VFS init: %v", err)
			}
			vfsObj.MustRegisterFilesystemType("tmpfs", FilesystemType{}, &vfs.RegisterFilesystemTypeOptions{
				AllowUserMount: true,
			})
			device := &openCountingDevice{}
			if err := vfsObj.RegisterDevice(vfs.CharDevice, 42, 7, device, &vfs.RegisterDeviceOptions{}); err != nil {
				t.Fatalf("RegisterDevice: %v", err)
			}
			mntns, err := vfsObj.NewMountNamespace(ctx, creds, "", "tmpfs", &vfs.MountOptions{
				Flags: vfs.MountFlags{NoDev: test.noDev},
			}, nil)
			if err != nil {
				t.Fatalf("NewMountNamespace: %v", err)
			}
			defer mntns.DecRef(ctx)
			root := mntns.Root(ctx)
			defer root.DecRef(ctx)
			pop := &vfs.PathOperation{Root: root, Start: root, Path: fspath.Parse("device")}
			if err := vfsObj.MknodAt(ctx, creds, pop, &vfs.MknodOptions{
				Mode:     test.mode | 0666,
				DevMajor: 42,
				DevMinor: 7,
			}); err != nil {
				t.Fatalf("MknodAt: %v", err)
			}
			fd, err := vfsObj.OpenAt(ctx, creds, pop, &vfs.OpenOptions{Flags: linux.O_RDONLY})
			if fd != nil {
				fd.DecRef(ctx)
			}
			if !linuxerr.Equals(test.want, err) {
				t.Errorf("open: %v, want %v", err, test.want)
			}
			if got := device.opens != 0; got != test.reaches {
				t.Errorf("open reached the device: %t, want %t", got, test.reaches)
			}
		})
	}
}
