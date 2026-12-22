// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package mm

import (
	"testing"

	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/sentry/contexttest"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/usermem"
)

// A read with ZeroUnallocated reads the memory that mm has not allocated as
// zeros, without allocating it, and the memory that it has allocated as it is.
func TestZeroUnallocatedReadsWithoutAllocating(t *testing.T) {
	ctx := contexttest.Context(t)
	mm := testMemoryManager(ctx, t)
	defer mm.DecUsers(ctx)
	const length = 16 << 20
	addr, err := mm.MMap(ctx, memmap.MMapOpts{
		Length:   length,
		Private:  true,
		Perms:    hostarch.ReadWrite,
		MaxPerms: hostarch.AnyAccess,
	})
	if err != nil {
		t.Fatalf("MMap: %v", err)
	}
	// Writes at the start, in the middle and at the end leave unallocated
	// memory between them.
	written := []hostarch.Addr{0, length/2 + 5, length - 1}
	for i, off := range written {
		if _, err := mm.CopyOut(ctx, addr+off, []byte{byte(i + 1)}, usermem.IOOpts{}); err != nil {
			t.Fatalf("CopyOut: %v", err)
		}
	}
	rss := mm.ResidentSetSize()
	if rss >= length {
		t.Fatalf("the writes allocated %d bytes of the %d mapped", rss, length)
	}

	buf := make([]byte, length)
	for i := range buf {
		buf[i] = 0xff
	}
	if n, err := mm.CopyIn(ctx, addr, buf, usermem.IOOpts{ZeroUnallocated: true}); n != length || err != nil {
		t.Fatalf("CopyIn: got (%d, %v), want (%d, nil)", n, err, length)
	}
	for i, off := range written {
		if buf[off] != byte(i+1) {
			t.Errorf("the byte written at %#x reads %d, want %d", off, buf[off], i+1)
		}
		buf[off] = 0
	}
	for i, b := range buf {
		if b != 0 {
			t.Fatalf("the byte at %#x reads %#x, want 0", i, b)
		}
	}
	if got := mm.ResidentSetSize(); got != rss {
		t.Errorf("the read changed the resident set from %d to %d bytes", rss, got)
	}

	// Without the option, a read allocates what it reads (or this test would
	// check nothing).
	if _, err := mm.CopyIn(ctx, addr+length/4, make([]byte, 8), usermem.IOOpts{}); err != nil {
		t.Fatalf("CopyIn: %v", err)
	}
	if got := mm.ResidentSetSize(); got == rss {
		t.Errorf("a read without ZeroUnallocated left the resident set at %d bytes", got)
	}
}

// A read with ZeroUnallocated fails where memory is not mapped, or where the
// reader may not read it, as a read without the option does.
func TestZeroUnallocatedChecksMappings(t *testing.T) {
	ctx := contexttest.Context(t)
	mm := testMemoryManager(ctx, t)
	defer mm.DecUsers(ctx)
	addr, err := mm.MMap(ctx, memmap.MMapOpts{
		Length:   2 * pageSize,
		Private:  true,
		Perms:    hostarch.ReadWrite,
		MaxPerms: hostarch.AnyAccess,
	})
	if err != nil {
		t.Fatalf("MMap: %v", err)
	}
	if err := mm.MUnmap(ctx, addr+pageSizeAddr, pageSize); err != nil {
		t.Fatalf("MUnmap: %v", err)
	}
	rss := mm.ResidentSetSize()
	buf := make([]byte, 2*pageSizeInt)
	if n, err := mm.CopyIn(ctx, addr, buf, usermem.IOOpts{ZeroUnallocated: true}); n != pageSizeInt || !linuxerr.Equals(linuxerr.EFAULT, err) {
		t.Errorf("CopyIn across the end of a mapping: got (%d, %v), want (%d, EFAULT)", n, err, pageSizeInt)
	}

	none, err := mm.MMap(ctx, memmap.MMapOpts{
		Length:   pageSize,
		Private:  true,
		Perms:    hostarch.NoAccess,
		MaxPerms: hostarch.AnyAccess,
	})
	if err != nil {
		t.Fatalf("MMap: %v", err)
	}
	if n, err := mm.CopyIn(ctx, none, buf[:8], usermem.IOOpts{ZeroUnallocated: true}); n != 0 || !linuxerr.Equals(linuxerr.EFAULT, err) {
		t.Errorf("CopyIn of PROT_NONE memory: got (%d, %v), want (0, EFAULT)", n, err)
	}
	buf[0] = 1
	if n, err := mm.CopyIn(ctx, none, buf[:8], usermem.IOOpts{IgnorePermissions: true, ZeroUnallocated: true}); n != 8 || err != nil || buf[0] != 0 {
		t.Errorf("CopyIn of PROT_NONE memory ignoring permissions: got (%d, %v) and %d, want (8, nil) and 0", n, err, buf[0])
	}
	if got := mm.ResidentSetSize(); got != rss {
		t.Errorf("the reads changed the resident set from %d to %d bytes", rss, got)
	}
}
