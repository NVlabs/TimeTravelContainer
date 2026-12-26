// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package pgalloc

import (
	"slices"
	"testing"

	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/safemem"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
)

// TestPopulateForWriteCommitsWholePages tests that PopulateForWrite commits
// the whole pages of what it is given, and not the pages it holds only part
// of, nor a page that is the only whole page it holds.
func TestPopulateForWriteCommitsWholePages(t *testing.T) {
	const pages = 16
	fd, err := unix.MemfdCreate("pgalloc-populate", 0)
	if err != nil {
		t.Fatalf("memfd_create: %v", err)
	}
	defer unix.Close(fd)
	if err := unix.Ftruncate(fd, pages*hostarch.PageSize); err != nil {
		t.Fatal(err)
	}
	m, err := unix.Mmap(fd, 0, pages*hostarch.PageSize, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Munmap(m)
	page := func(n int) int { return n * hostarch.PageSize }
	// Pages 14-15, which the host commits if it can populate at all.
	if !tryPopulateMadv(safemem.BlockFromSafeSlice(m[page(14):page(16)])) {
		t.Skip("the host cannot populate with madvise(MADV_POPULATE_WRITE)")
	}
	// Pages 1-3 whole and parts of 0 and 4; page 7 whole and parts of 6 and
	// 8; page 9 alone; part of page 10; pages 11-12 whole.
	PopulateForWrite(m[page(0)+100 : page(4)+5])
	PopulateForWrite(m[page(6)+1 : page(8)+9])
	PopulateForWrite(m[page(9):page(10)])
	PopulateForWrite(m[page(10)+100 : page(10)+200])
	PopulateForWrite(m[page(11):page(13)])
	if !canPopulateMadv() {
		t.Fatal("PopulateForWrite asked the host for what it refuses, which ends pre-population")
	}
	committed, err := hostDataRanges(fd, memmap.FileRange{Start: 0, End: pages * hostarch.PageSize})
	if err != nil {
		t.Fatal(err)
	}
	want := []memmap.FileRange{
		{Start: uint64(page(1)), End: uint64(page(4))},
		{Start: uint64(page(11)), End: uint64(page(13))},
		{Start: uint64(page(14)), End: uint64(page(16))},
	}
	if !slices.Equal(committed, want) {
		t.Errorf("committed %v, want %v", committed, want)
	}
}
