// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package kernel

import (
	"bytes"
	"testing"

	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/sentry/vfs"
)

// countedCgroup2FS is a cgroup v2 filesystem that reports whether it was
// mounted and how many cgroups it has; its other methods are never called.
type countedCgroup2FS struct {
	vfs.FilesystemImpl
	Cgroup2FS
	mounted bool
	cgroups uint64
}

func (fs countedCgroup2FS) EverMounted() bool  { return fs.mounted }
func (fs countedCgroup2FS) NumCgroups() uint64 { return fs.cgroups }

// boundController is a controller of a v1 hierarchy with two cgroups.
type boundController struct {
	CgroupController
	ctype       CgroupControllerType
	hierarchyID uint32
}

func (c boundController) Type() CgroupControllerType { return c.ctype }
func (c boundController) HierarchyID() uint32        { return c.hierarchyID }
func (c boundController) NumCgroups() uint64         { return 2 }
func (c boundController) Enabled() bool              { return true }

func TestGenerateProcCgroupsListsCgroup2Controllers(t *testing.T) {
	vfsObj := &vfs.VirtualFilesystem{}
	if err := vfsObj.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	const header = "#subsys_name\thierarchy\tnum_cgroups\tenabled\n"
	memoryAt3 := map[CgroupControllerType]CgroupController{
		CgroupControllerMemory: boundController{ctype: CgroupControllerMemory, hierarchyID: 3},
	}
	for _, tc := range []struct {
		name        string
		fs          countedCgroup2FS
		controllers map[CgroupControllerType]CgroupController
		want        string
	}{
		{
			name:        "v1 only",
			fs:          countedCgroup2FS{},
			controllers: memoryAt3,
			want:        header + "memory\t3\t2\t1\n",
		},
		{
			name: "v2",
			fs:   countedCgroup2FS{mounted: true, cgroups: 4},
			want: header +
				"cpu\t0\t4\t1\n" +
				"cpuacct\t0\t4\t1\n" +
				"cpuset\t0\t4\t1\n" +
				"devices\t0\t4\t1\n" +
				"job\t0\t4\t1\n" +
				"memory\t0\t4\t1\n" +
				"pids\t0\t4\t1\n",
		},
		{
			name:        "v2 and a v1 hierarchy",
			fs:          countedCgroup2FS{mounted: true, cgroups: 4},
			controllers: memoryAt3,
			want: header +
				"cpu\t0\t4\t1\n" +
				"cpuacct\t0\t4\t1\n" +
				"cpuset\t0\t4\t1\n" +
				"devices\t0\t4\t1\n" +
				"job\t0\t4\t1\n" +
				"memory\t3\t2\t1\n" +
				"pids\t0\t4\t1\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := &vfs.Filesystem{}
			fs.Init(vfsObj, nil /* fsType, never queried */, tc.fs)
			r := &CgroupRegistry{v2fs: fs, controllers: tc.controllers}
			var buf bytes.Buffer
			r.GenerateProcCgroups(&buf)
			if got := buf.String(); got != tc.want {
				t.Errorf("/proc/cgroups:\n%s\nwant:\n%s", got, tc.want)
			}
		})
	}
}
