// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package kvm

import (
	"testing"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/safemem"
)

// commitTestMapping returns a shared mapping of a new memfd of size bytes, as
// a MemoryFile's internal mappings are, and the memfd.
func commitTestMapping(t *testing.T, size int) ([]byte, int) {
	t.Helper()
	fd, err := unix.MemfdCreate("kvm-commit-test", 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { unix.Close(fd) })
	if err := unix.Ftruncate(fd, int64(size)); err != nil {
		t.Fatal(err)
	}
	m, err := unix.Mmap(fd, 0, size, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { unix.Munmap(m) })
	return m, fd
}

// committedBytes returns the bytes of the memfd fd that are committed.
func committedBytes(t *testing.T, fd int) int64 {
	t.Helper()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		t.Fatal(err)
	}
	return st.Blocks * 512
}

// A precommitted mapping of ordinary memory is committed, as the
// mmap(MAP_POPULATE) that asked for it means, rather than as the guest touches
// it, without the Sentry. Device memory, which a read may change, is not read.
func TestCommitInternal(t *testing.T) {
	if !hostPopulates {
		t.Skip("the host has no MADV_POPULATE_READ")
	}
	const size = 4 << 20
	m, fd := commitTestMapping(t, size)
	// In two blocks, as a MemoryFile maps pages apart in its file.
	commitInternal(safemem.BlockSeqFromSlice([]safemem.Block{
		safemem.BlockFromSafeSlice(m[:size/2]),
		safemem.BlockFromSafeSlice(m[size/2:]),
	}), hostarch.MemoryTypeWriteBack)
	if got := committedBytes(t, fd); got != size {
		t.Errorf("%d bytes of a precommitted %d-byte mapping are committed", got, size)
	}
	device, deviceFD := commitTestMapping(t, size)
	commitInternal(safemem.BlockSeqOf(safemem.BlockFromSafeSlice(device)), hostarch.MemoryTypeUncached)
	if got := committedBytes(t, deviceFD); got != 0 {
		t.Errorf("%d bytes of a precommitted mapping of device memory are committed", got)
	}
}
