// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ttcremote

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/pgalloc"
)

func TestSessionMetadataRoundTripAndIntegrity(t *testing.T) {
	var allocator pgalloc.LogicalAllocatorID
	allocator[0] = 1
	var versionAllocator pgalloc.LogicalAllocatorID
	versionAllocator[0] = 2
	page := pgalloc.LogicalPageID{Allocator: allocator, Sequence: 7}
	chunk, slot := page.Chunk()
	hugePage := pgalloc.LogicalPageID{Allocator: allocator, Sequence: 512}
	hugeChunk, hugeSlot := hugePage.Chunk()
	want := &SessionMetadata{
		FamilyID:          "family-1",
		SourceBranchID:    "main",
		TargetBranchID:    "worker-b",
		KernelMetadata:    bytes.Repeat([]byte{0x31}, 70<<10),
		AllocatorMetadata: bytes.Repeat([]byte{0xa7}, 19<<10),
		LoadRanges: []pgalloc.RemoteLoadRange{
			{Target: memmap.FileRange{Start: 0x1000, End: 0x9000}, StreamOffset: 0},
			{Target: memmap.FileRange{Start: 0x20000, End: 0x24000}, StreamOffset: 0x8000},
		},
		MemoryBindings: []pgalloc.CapturedPageBinding{{
			OldOffset: 0x2000, StreamOffset: 0x1000, References: 2, Page: page,
			Version: pgalloc.PageVersionID{Allocator: versionAllocator, Sequence: 9}, Chunk: chunk, Slot: slot,
		}, {
			OldOffset: 0x400000, StreamOffset: 0x2000, References: 1, Page: hugePage,
			Version: pgalloc.PageVersionID{Allocator: versionAllocator, Sequence: 1024}, Chunk: hugeChunk, Slot: hugeSlot, Huge: true,
		}},
	}
	encoded, err := want.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	limits := SessionMetadataLimits{MaxTotalBytes: 1 << 20, MaxKernelBytes: 128 << 10, MaxAllocatorBytes: 64 << 10, MaxLoadRanges: 10}
	got, err := UnmarshalSessionMetadata(encoded, limits)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("round trip mismatch: got %+v want %+v", got, want)
	}
	encoded[len(encoded)/2] ^= 0x80
	if _, err := UnmarshalSessionMetadata(encoded, limits); err == nil {
		t.Fatal("corrupt metadata passed integrity validation")
	}
}

func TestSessionMetadataDecodeLimits(t *testing.T) {
	metadata := &SessionMetadata{KernelMetadata: make([]byte, 4096), AllocatorMetadata: make([]byte, 4096)}
	encoded, err := metadata.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := UnmarshalSessionMetadata(encoded, SessionMetadataLimits{
		MaxTotalBytes: uint64(len(encoded)), MaxKernelBytes: 1024,
		MaxAllocatorBytes: 4096, MaxLoadRanges: 1,
	}); err == nil {
		t.Fatal("oversized Kernel metadata passed decode limits")
	}
}

// A family of more than 4 GiB has more than 1<<20 pages, each bound in its
// envelope: limits derived from the envelope's size admit it, and still
// refuse counts it has no room for.
func TestSessionMetadataLimitsForLargeEnvelopes(t *testing.T) {
	const ranges = 1<<20 + 1
	want := &SessionMetadata{FamilyID: "family-1", SourceBranchID: "main", TargetBranchID: "large"}
	want.LoadRanges = make([]pgalloc.RemoteLoadRange, ranges)
	for i := range want.LoadRanges {
		start := uint64(i) * 2 * 4096
		want.LoadRanges[i] = pgalloc.RemoteLoadRange{Target: memmap.FileRange{Start: start, End: start + 4096}, StreamOffset: uint64(i) * 4096}
	}
	encoded, err := want.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	got, err := UnmarshalSessionMetadata(encoded, SessionMetadataLimitsFor(uint64(len(encoded))))
	if err != nil {
		t.Fatalf("decoding %d load ranges: %v", ranges, err)
	}
	if len(got.LoadRanges) != ranges || got.LoadRanges[ranges-1] != want.LoadRanges[ranges-1] {
		t.Fatalf("decoded %d load ranges, last %+v; want %d, last %+v", len(got.LoadRanges), got.LoadRanges[len(got.LoadRanges)-1], ranges, want.LoadRanges[ranges-1])
	}
	binary.BigEndian.PutUint32(encoded[28:32], uint32(len(encoded)/sessionLoadRangeBytes+1))
	if _, err := UnmarshalSessionMetadata(encoded, SessionMetadataLimitsFor(uint64(len(encoded)))); err == nil {
		t.Fatal("an envelope claiming more bindings than it has room for was decoded")
	}
}

// A binding of a 2 MiB page must name one: at an aligned offset, with
// identities aligned as a 2 MiB page's are. Flags it does not know are
// refused.
func TestSessionMetadataRefusesInvalidHugeBindings(t *testing.T) {
	var allocator pgalloc.LogicalAllocatorID
	allocator[0] = 1
	valid := pgalloc.CapturedPageBinding{
		OldOffset: 2 << 20, References: 1, Huge: true,
		Page:    pgalloc.LogicalPageID{Allocator: allocator, Sequence: 512},
		Version: pgalloc.PageVersionID{Allocator: allocator, Sequence: 1024},
	}
	limits := SessionMetadataLimits{MaxTotalBytes: 1 << 20, MaxKernelBytes: 1 << 10, MaxAllocatorBytes: 1 << 10, MaxLoadRanges: 10}
	for _, test := range []struct {
		name   string
		mutate func(*pgalloc.CapturedPageBinding)
		ok     bool
	}{
		{"valid", func(*pgalloc.CapturedPageBinding) {}, true},
		{"unaligned offset", func(b *pgalloc.CapturedPageBinding) { b.OldOffset += 4096 }, false},
		{"unaligned page", func(b *pgalloc.CapturedPageBinding) { b.Page.Sequence++ }, false},
		{"unaligned version", func(b *pgalloc.CapturedPageBinding) { b.Version.Sequence += 256 }, false},
	} {
		binding := valid
		test.mutate(&binding)
		metadata := &SessionMetadata{MemoryBindings: []pgalloc.CapturedPageBinding{binding}}
		encoded, err := metadata.MarshalBinary()
		if err != nil {
			t.Fatalf("%s: %v", test.name, err)
		}
		if _, err := UnmarshalSessionMetadata(encoded, limits); (err == nil) != test.ok {
			t.Errorf("%s: decoding returned %v, want ok %t", test.name, err, test.ok)
		}
	}
	metadata := &SessionMetadata{MemoryBindings: []pgalloc.CapturedPageBinding{valid}}
	encoded, err := metadata.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	// The flags are the last 8 bytes of the binding, before the digest.
	flags := len(encoded) - sessionMetadataDigest - 8
	encoded[flags] |= 0x80
	digest := sha256.Sum256(encoded[:len(encoded)-sessionMetadataDigest])
	copy(encoded[len(encoded)-sessionMetadataDigest:], digest[:])
	if _, err := UnmarshalSessionMetadata(encoded, limits); err == nil {
		t.Error("a binding with unknown flags was decoded")
	}
}

// stableMetadataFixture is a session envelope of each kind of field, whose
// encoding TestSessionMetadataEncodingIsStable pins.
func stableMetadataFixture() *SessionMetadata {
	var allocator, versionAllocator pgalloc.LogicalAllocatorID
	for i := range allocator {
		allocator[i] = byte(i + 1)
		versionAllocator[i] = byte(0xf0 - i)
	}
	m := &SessionMetadata{
		FamilyID:          "family-1",
		SourceBranchID:    "main",
		TargetBranchID:    "worker-b",
		KernelMetadata:    []byte("kernel state"),
		AllocatorMetadata: []byte("allocator"),
		LoadRanges: []pgalloc.RemoteLoadRange{
			{Target: memmap.FileRange{Start: 0x1000, End: 0x9000}, StreamOffset: 0},
			{Target: memmap.FileRange{Start: 0x20000, End: 0x24000}, StreamOffset: 0x8000},
		},
	}
	for i := uint64(0); i < 3; i++ {
		page := pgalloc.LogicalPageID{Allocator: allocator, Sequence: 7 + i}
		chunk, slot := page.Chunk()
		m.MemoryBindings = append(m.MemoryBindings, pgalloc.CapturedPageBinding{
			OldOffset: 0x2000 + i*0x1000, StreamOffset: i * 0x1000, References: 1 + i, Page: page,
			Version: pgalloc.PageVersionID{Allocator: versionAllocator, Sequence: 9 + i}, Chunk: chunk, Slot: slot,
		})
	}
	hugePage := pgalloc.LogicalPageID{Allocator: allocator, Sequence: 512}
	hugeChunk, hugeSlot := hugePage.Chunk()
	m.MemoryBindings = append(m.MemoryBindings, pgalloc.CapturedPageBinding{
		OldOffset: 0x400000, StreamOffset: 0x3000, References: 1, Page: hugePage,
		Version: pgalloc.PageVersionID{Allocator: versionAllocator, Sequence: 1024}, Chunk: hugeChunk, Slot: hugeSlot, Huge: true,
	})
	return m
}

// A session envelope is a wire format: its peers may be of other builds.
func TestSessionMetadataEncodingIsStable(t *testing.T) {
	const want = "a4233bc04e8b6585df9922c0e3d5ecf8b2c128cd5d1f440a68c964d6992f5f1e"
	encoded, err := stableMetadataFixture().MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprintf("%x", sha256.Sum256(encoded)); got != want {
		t.Fatalf("the envelope's SHA-256 is %s, want %s", got, want)
	}
	got, err := UnmarshalSessionMetadata(encoded, SessionMetadataLimitsFor(uint64(len(encoded))))
	if err != nil {
		t.Fatal(err)
	}
	if want := stableMetadataFixture(); !reflect.DeepEqual(got, want) {
		t.Fatalf("decoded %+v, want %+v", got, want)
	}
}

// partsMetadataFixture is an envelope of bindings enough for several
// parts of its encoding, their fields varied: base pages of several
// chunks and versions, and 2 MiB pages among them.
func partsMetadataFixture() *SessionMetadata {
	m := stableMetadataFixture()
	m.MemoryBindings = nil
	var allocator, versionAllocator pgalloc.LogicalAllocatorID
	for i := range allocator {
		allocator[i] = byte(3*i + 1)
		versionAllocator[i] = byte(0x80 ^ i)
	}
	stream := uint64(0)
	for i := uint64(0); i < 50021; i++ {
		page := pgalloc.LogicalPageID{Allocator: allocator, Sequence: i*7 + i%5}
		version := pgalloc.PageVersionID{Allocator: versionAllocator, Sequence: i*11 + i%3}
		huge := i%997 == 0
		if huge {
			page.Sequence = i * 512
			version.Sequence = i * 1024
		}
		chunk, slot := page.Chunk()
		binding := pgalloc.CapturedPageBinding{
			OldOffset: i*0x1000 + (i%7)<<32, StreamOffset: stream, References: 1 + i%4, Page: page,
			Version: version, Chunk: chunk, Slot: slot, Huge: huge,
		}
		if huge {
			binding.OldOffset = i * 0x200000
		}
		stream += binding.Length()
		m.MemoryBindings = append(m.MemoryBindings, binding)
	}
	return m
}

// An envelope encoded and decoded in parts is the one encoded whole.
func TestSessionMetadataEncodingIsStableInParts(t *testing.T) {
	const want = "c6a1aa1afd4af54ab584af459af1fc937f2f129cf4cc4e368f32c45c72f03f51"
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(4))
	encoded, err := partsMetadataFixture().MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprintf("%x", sha256.Sum256(encoded)); got != want {
		t.Fatalf("the envelope's SHA-256 is %s, want %s", got, want)
	}
	got, err := UnmarshalSessionMetadata(encoded, SessionMetadataLimitsFor(uint64(len(encoded))))
	if err != nil {
		t.Fatal(err)
	}
	if want := partsMetadataFixture(); !reflect.DeepEqual(got, want) {
		t.Fatal("decoded bindings differ from those encoded")
	}
}

// Of an envelope's invalid bindings, encoding names the first, whatever
// part it is in; decoding refuses one in any part, and an envelope that
// does not match its digest is refused for that first.
func TestSessionMetadataRefusesInvalidBindingsInAnyPart(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(4))
	for _, invalid := range [][]int{{50020}, {30000, 50020}, {1, 50020}} {
		m := partsMetadataFixture()
		for _, i := range invalid {
			m.MemoryBindings[i].References = 0
		}
		_, err := m.MarshalBinary()
		if want := fmt.Sprintf("StreamOffset:%d ", m.MemoryBindings[invalid[0]].StreamOffset); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("encoding bindings %v invalid: %v, want the error of binding %d", invalid, err, invalid[0])
		}
	}
	encoded, err := partsMetadataFixture().MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	seal := func(encoded []byte) []byte {
		digest := sha256.Sum256(encoded[:len(encoded)-sessionMetadataDigest])
		copy(encoded[len(encoded)-sessionMetadataDigest:], digest[:])
		return encoded
	}
	bindings := len(encoded) - sessionMetadataDigest - 50021*sessionBindingBytes
	for _, i := range []int{0, 20000, 50020} {
		// Binding i's references are zero.
		invalid := append([]byte(nil), encoded...)
		binary.BigEndian.PutUint64(invalid[bindings+i*sessionBindingBytes+16:], 0)
		limits := SessionMetadataLimitsFor(uint64(len(invalid)))
		if _, err := UnmarshalSessionMetadata(invalid, limits); err == nil || !strings.Contains(err.Error(), "digest mismatch") {
			t.Errorf("binding %d invalid, digest stale: %v, want a digest mismatch", i, err)
		}
		if _, err := UnmarshalSessionMetadata(seal(invalid), limits); err == nil || !strings.Contains(err.Error(), "invalid memory binding") {
			t.Errorf("binding %d invalid, digest sealed: %v, want an invalid binding", i, err)
		}
	}
}

// An envelope whose strings run past its body, or that has none, is refused.
func TestSessionMetadataRefusesTruncatedStrings(t *testing.T) {
	seal := func(encoded []byte) []byte {
		digest := sha256.Sum256(encoded[:len(encoded)-sessionMetadataDigest])
		copy(encoded[len(encoded)-sessionMetadataDigest:], digest[:])
		return encoded
	}
	encoded, err := (&SessionMetadata{FamilyID: "family-1"}).MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	long := append([]byte(nil), encoded...)
	binary.BigEndian.PutUint16(long[sessionMetadataHeader:], 0xffff)
	empty := make([]byte, sessionMetadataHeader+sessionMetadataDigest)
	copy(empty, encoded[:sessionMetadataHeader])
	binary.BigEndian.PutUint64(empty[20:28], 0)
	for name, envelope := range map[string][]byte{"long string": seal(long), "no strings": seal(empty)} {
		if _, err := UnmarshalSessionMetadata(envelope, SessionMetadataLimitsFor(uint64(len(envelope)))); err == nil {
			t.Errorf("%s: decoded", name)
		}
	}
}

// largeSessionMetadata is the envelope of a family of pages base pages, as a
// distributed fork's capture binds them.
func largeSessionMetadata(pages int) *SessionMetadata {
	var allocator pgalloc.LogicalAllocatorID
	allocator[0] = 1
	m := &SessionMetadata{
		FamilyID: "family-1", SourceBranchID: "main", TargetBranchID: "worker-b",
		KernelMetadata: make([]byte, 160<<10),
		LoadRanges:     []pgalloc.RemoteLoadRange{{Target: memmap.FileRange{Start: 0, End: uint64(pages) * 4096}}},
		MemoryBindings: make([]pgalloc.CapturedPageBinding, pages),
	}
	for i := range m.MemoryBindings {
		page := pgalloc.LogicalPageID{Allocator: allocator, Sequence: uint64(i)}
		chunk, slot := page.Chunk()
		m.MemoryBindings[i] = pgalloc.CapturedPageBinding{
			OldOffset: uint64(i) * 4096, StreamOffset: uint64(i) * 4096, References: 1, Page: page,
			Version: pgalloc.PageVersionID{Allocator: allocator, Sequence: uint64(i)}, Chunk: chunk, Slot: slot,
		}
	}
	return m
}

// The envelope of a family of 2 GiB of base pages.
func BenchmarkSessionMetadataMarshal(b *testing.B) {
	m := largeSessionMetadata(1 << 19)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := m.MarshalBinary(); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkSessionMetadataUnmarshal(b *testing.B) {
	encoded, err := largeSessionMetadata(1 << 19).MarshalBinary()
	if err != nil {
		b.Fatal(err)
	}
	limits := SessionMetadataLimitsFor(uint64(len(encoded)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := UnmarshalSessionMetadata(encoded, limits); err != nil {
			b.Fatal(err)
		}
	}
}
