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

// A snapshot's copy of its pages reads those that the host holds none of as
// zeroes, and leaves them so, as a capture of a running process, whose pages
// the snapshot holds, must: reading them through a mapping would allocate
// them for the process. A range the host holds whole is copied as before.
func TestCopyStreamAtLeavesHolesUnallocated(t *testing.T) {
	f := newSaveTestMemoryFile(t, false /* diskBacked */)
	fr := allocateSaveTestPages(t, f)
	const page = hostarch.PageSize
	pages := int(fr.Length() / page)
	data := make([]byte, fr.Length())
	for i := range data {
		data[i] = byte(i/page + 1)
	}
	bs, err := f.MapInternal(fr, hostarch.Write)
	if err != nil {
		t.Fatalf("MapInternal: %v", err)
	}
	if _, err := safemem.CopySeq(bs, safemem.BlockSeqOf(safemem.BlockFromSafeSlice(data))); err != nil {
		t.Fatalf("writing the pages: %v", err)
	}
	// Discard the pages of the first half that are not multiples of 3; the
	// second half stays whole.
	want := append([]byte(nil), data...)
	for i := 0; i < pages/2; i++ {
		if i%3 != 0 {
			start := fr.Start + uint64(i*page)
			f.Decommit(memmap.FileRange{Start: start, End: start + page})
			clear(want[i*page : (i+1)*page])
		}
	}
	resident := f.ResidentBytes(fr)
	if wantResident := fr.Length() - 5*page; resident != wantResident {
		t.Fatalf("%d bytes resident before the copy, want %d", resident, wantResident)
	}
	snapshot, err := NewRemoteSnapshot([]RemoteSnapshotRegion{{ID: 1, File: f, Range: fr}})
	if err != nil {
		t.Fatal(err)
	}
	defer snapshot.Close()
	half := int(fr.Length() / 2)
	got := make([]byte, fr.Length())
	// The second half, then the first.
	if n, err := snapshot.CopyStreamAt(got[half:], int64(half)); n != half || err != nil {
		t.Fatalf("CopyStreamAt of the second half: %d bytes, %v", n, err)
	}
	if n, err := snapshot.CopyStreamAt(got[:half], 0); n != half || err != nil {
		t.Fatalf("CopyStreamAt of the first half: %d bytes, %v", n, err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("copied the wrong bytes")
	}
	if after := f.ResidentBytes(fr); after != resident {
		t.Errorf("%d bytes resident after the copy, want %d", after, resident)
	}
}
