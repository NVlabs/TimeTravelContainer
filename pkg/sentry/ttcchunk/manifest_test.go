// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ttcchunk

import (
	"bytes"
	"encoding/binary"
	"reflect"
	"strings"
	"testing"

	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/sentry/checkpoint"
	"gvisor.dev/gvisor/pkg/sentry/pgalloc"
)

// manifestOfRuns is a manifest of runs runs of a page each, of the resource
// that container and path name: each page at a slot of its own, no two
// adjacent, and in an object of its own, at the object's first page if packed
// and at its slot otherwise.
func manifestOfRuns(runs int, container, path string, packed bool) Manifest {
	manifest := Manifest{Runs: make([]ManifestRun, runs)}
	for i := range manifest.Runs {
		logical := pgalloc.LogicalChunkID{Allocator: testAllocator(1), Sequence: uint64(i / (PagesPerChunk / 2))}
		slot := uint8(2 * (i % (PagesPerChunk / 2)))
		var object ID
		binary.LittleEndian.PutUint64(object[:], uint64(i+1))
		run := ManifestRun{
			ResourceID:   checkpoint.ResourceID{ContainerName: container, Path: path},
			OldOffset:    uint64(i) * hostarch.PageSize,
			References:   1,
			FirstPage:    pgalloc.LogicalPageID{Allocator: logical.Allocator, Sequence: logical.Sequence*PagesPerChunk + uint64(slot)},
			FirstVersion: pgalloc.PageVersionID{Allocator: testAllocator(2), Sequence: uint64(i + 1)},
			Logical:      logical,
			FirstSlot:    slot,
			Pages:        1,
			Object:       object,
			ObjectPage:   slot,
		}
		if packed {
			run.ObjectPage = 0
		}
		manifest.Runs[i] = run
	}
	return manifest
}

// A manifest of any version, with names of any length, encodes to as many
// bytes as checking it says, and decodes as it was; one with a name too long
// is refused. A decoded manifest is checked as one encoded is.
func TestManifestEncodesToItsSize(t *testing.T) {
	page := pgalloc.LogicalPageID{Allocator: testAllocator(7), Sequence: 4 * 2 * PagesPerChunk}
	version := pgalloc.PageVersionID{Allocator: testAllocator(7), Sequence: 9 * 2 * PagesPerChunk}
	var lower, upper ID
	lower[0], upper[0] = 1, 2
	for name, manifest := range map[string]Manifest{
		"slotted":        manifestOfRuns(300, "", "", false),
		"slotted, named": manifestOfRuns(300, "container", "/memory/file", false),
		"packed":         manifestOfRuns(300, "c", strings.Repeat("p", 1000), true),
		"of 2 MiB pages": {Runs: hugeManifestRuns(6*hostarch.HugePageSize, page, version, lower, upper)},
	} {
		encoded, err := EncodeManifest(manifest)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if _, size, err := checkManifest(manifest); err != nil || size != len(encoded) {
			t.Errorf("%s: checking the manifest says it takes %d bytes (%v), and it took %d", name, size, err, len(encoded))
		}
		if cap(encoded) != len(encoded) {
			t.Errorf("%s: the manifest took %d bytes, in room for %d", name, len(encoded), cap(encoded))
		}
		decoded, err := DecodeManifest(encoded)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !reflect.DeepEqual(decoded, manifest) {
			t.Errorf("%s: decoded a manifest of %d runs, not as it was", name, len(decoded.Runs))
		}
	}
	if _, err := EncodeManifest(manifestOfRuns(2, "", strings.Repeat("p", maxManifestStringBytes+1), false)); err == nil {
		t.Error("a manifest with a name too long was encoded")
	}
	// The first slot of the only run, not that of its first page, is still
	// a valid encoding, of a run that is not.
	encoded, err := EncodeManifest(manifestOfRuns(1, "", "", false))
	if err != nil {
		t.Fatal(err)
	}
	slot := len(manifestMagic) + 4 + 4 + 8 + 4 + 4 + 8 + 8 + 16 + 8 + 16 + 8 + 16 + 8
	inconsistent := bytes.Clone(encoded)
	inconsistent[slot] += 2
	if _, err := DecodeManifest(inconsistent); err == nil || !strings.Contains(err.Error(), "inconsistent") {
		t.Errorf("a manifest whose run is at another slot than its first page decoded with %v", err)
	}
}

// BenchmarkDecodeManifest decodes the manifest of a capture of 64Ki pages, no
// two of them a run, as a daemon decodes a capture's.
func BenchmarkDecodeManifest(b *testing.B) {
	encoded, err := EncodeManifest(manifestOfRuns(1<<16, "", "/memory", false))
	if err != nil {
		b.Fatal(err)
	}
	b.SetBytes(int64(len(encoded)))
	b.ReportAllocs()
	for b.Loop() {
		if _, err := DecodeManifest(encoded); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkEncodeManifest encodes the manifest of a capture of 64Ki pages, no
// two of them a run, as a Sentry encodes a capture's.
func BenchmarkEncodeManifest(b *testing.B) {
	manifest := manifestOfRuns(1<<16, "", "/memory", false)
	b.ReportAllocs()
	for b.Loop() {
		if _, err := EncodeManifest(manifest); err != nil {
			b.Fatal(err)
		}
	}
}
