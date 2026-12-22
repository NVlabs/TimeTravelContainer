// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package mm

import (
	"testing"

	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/sentry/contexttest"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/platform"
	"gvisor.dev/gvisor/pkg/usermem"
)

// countingCodeIO is a platform.RemoteCodeIO that counts its calls.
type countingCodeIO struct {
	ins  int
	outs int
}

// CopyIn implements platform.RemoteCodeIO.CopyIn.
func (c *countingCodeIO) CopyIn(ctx context.Context, mm platform.MemoryManager, addr hostarch.Addr, b []byte, read func() (int, error)) (int, error) {
	c.ins++
	return read()
}

// CopyOut implements platform.RemoteCodeIO.CopyOut.
func (c *countingCodeIO) CopyOut(ctx context.Context, mm platform.MemoryManager, addr hostarch.Addr, b []byte, write func() (int, error)) (int, error) {
	c.outs++
	return write()
}

// Remote IO goes through the platform's RemoteCodeIO where an executable vma
// maps some of it, and the remote IO of data, as MPI's process_vm_readv(2)
// transfers are, does not.
func TestRemoteIOOfCodeOnly(t *testing.T) {
	ctx := contexttest.Context(t)
	mm := testMemoryManager(ctx, t)
	defer mm.DecUsers(ctx)
	var c countingCodeIO
	platform.RegisterRemoteCodeIO(&c)
	defer platform.RegisterRemoteCodeIO(nil)

	// A page of code, then a page of data.
	code, err := mm.MMap(ctx, memmap.MMapOpts{
		Length:   2 * hostarch.PageSize,
		Private:  true,
		Perms:    hostarch.ReadWrite,
		MaxPerms: hostarch.AnyAccess,
	})
	if err != nil {
		t.Fatalf("MMap: %v", err)
	}
	if err := mm.MProtect(code, hostarch.PageSize, hostarch.ReadExecute, false); err != nil {
		t.Fatalf("MProtect: %v", err)
	}
	data := code + hostarch.PageSize

	remote := usermem.IOOpts{Remote: true}
	debugger := usermem.IOOpts{IgnorePermissions: true, Remote: true}
	buf := make([]byte, 16)
	for _, tc := range []struct {
		name  string
		write bool
		addr  hostarch.Addr
		opts  usermem.IOOpts
		calls int
	}{
		{"read data", false, data, remote, 0},
		{"write data", true, data, remote, 0},
		{"read the end of data", false, data + hostarch.PageSize - 16, remote, 0},
		{"read code", false, code, remote, 1},
		{"write code", true, code, debugger, 1},
		{"read the last byte of code and data", false, data - 1, remote, 1},
		{"read code and data", false, data - 8, remote, 1},
		{"write code and data", true, data - 8, debugger, 1},
		{"local read of code", false, code, usermem.IOOpts{}, 0},
		{"local write of code", true, code, usermem.IOOpts{IgnorePermissions: true}, 0},
	} {
		c.ins, c.outs = 0, 0
		var n int
		if tc.write {
			n, err = mm.CopyOut(ctx, tc.addr, buf, tc.opts)
		} else {
			n, err = mm.CopyIn(ctx, tc.addr, buf, tc.opts)
		}
		if n != len(buf) || err != nil {
			t.Errorf("%s: got (%d, %v), want (%d, nil)", tc.name, n, err, len(buf))
		}
		calls := c.ins
		if tc.write {
			calls = c.outs
		}
		if calls != tc.calls || c.ins+c.outs != calls {
			t.Errorf("%s: %d reads and %d writes went through RemoteCodeIO, want %d", tc.name, c.ins, c.outs, tc.calls)
		}
	}

	// Once the code is data, its remote IO is the IO of data.
	if err := mm.MProtect(code, hostarch.PageSize, hostarch.ReadWrite, false); err != nil {
		t.Fatalf("MProtect: %v", err)
	}
	c.ins, c.outs = 0, 0
	if _, err := mm.CopyIn(ctx, code, buf, remote); err != nil || c.ins != 0 {
		t.Errorf("read of former code: err %v, %d reads through RemoteCodeIO, want nil, 0", err, c.ins)
	}
}
