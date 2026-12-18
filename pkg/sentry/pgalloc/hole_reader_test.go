// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package pgalloc

import (
	"bytes"
	"testing"

	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/safemem"
	"gvisor.dev/gvisor/pkg/sentry/memmap"
)

// HoleReader reads the pages that the host holds none of as zeroes, and leaves
// them so, and the others as they are.
func TestHoleReaderLeavesHolesUnallocated(t *testing.T) {
	f := newSaveTestMemoryFile(t, false /* diskBacked */)
	fr := allocateSaveTestPages(t, f)
	const page = hostarch.PageSize
	pages := int(fr.Length() / page)
	data := bytes.Repeat([]byte{0xa5}, int(fr.Length()))
	bs, err := f.MapInternal(fr, hostarch.Write)
	if err != nil {
		t.Fatalf("MapInternal: %v", err)
	}
	if _, err := safemem.CopySeq(bs, safemem.BlockSeqOf(safemem.BlockFromSafeSlice(data))); err != nil {
		t.Fatalf("writing the pages: %v", err)
	}
	// Discard every other page.
	want := append([]byte(nil), data...)
	for i := 0; i < pages; i += 2 {
		start := fr.Start + uint64(i*page)
		f.Decommit(memmap.FileRange{Start: start, End: start + page})
		clear(want[i*page : (i+1)*page])
	}
	resident := f.ResidentBytes(fr)
	if resident != fr.Length()/2 {
		t.Fatalf("%d bytes resident before reading, want %d", resident, fr.Length()/2)
	}
	// Read in two pieces, the second before the first, as a copy of two pmas
	// would.
	half := fr.Length() / 2
	r, ok := f.HoleReader([]memmap.FileRange{{Start: fr.Start + half, End: fr.End}, {Start: fr.Start, End: fr.Start + half}})
	if !ok {
		t.Fatalf("HoleReader refused %v", fr)
	}
	got := make([]byte, fr.Length())
	if n, err := safemem.ReadFullToBlocks(r, safemem.BlockSeqOf(safemem.BlockFromSafeSlice(got))); n != fr.Length() || err != nil {
		t.Fatalf("ReadFullToBlocks: %d bytes, %v", n, err)
	}
	if !bytes.Equal(got[:half], want[half:]) || !bytes.Equal(got[half:], want[:half]) {
		t.Errorf("read the wrong bytes")
	}
	if after := f.ResidentBytes(fr); after != resident {
		t.Errorf("%d bytes resident after reading, want %d", after, resident)
	}
}
