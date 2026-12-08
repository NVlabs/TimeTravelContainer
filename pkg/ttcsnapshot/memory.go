// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ttcsnapshot

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/maphash"
	"math"
	"math/bits"
	"os"
	"slices"
	"sort"
)

// A branch's memory is one tree per MemoryFile, which maps the file's page
// indexes (offset / 4 KiB) to the bytes and identities of its pages. Five
// levels of 256-way MemoryNode objects lead to MemoryTable objects, each of
// which describes 256 consecutive page indexes, 1 MiB of the file: for every
// page mapped there, which bulk memory chunk holds its bytes and where, and
// the identity the guest's memory manager gave it. A table's children are the
// chunks it refers to.
//
// Branches share memory a table at a time: a fork that has not written to a
// megabyte maps the same table as its source. A table that differs in one
// page is a new table, whose other pages still share their bytes.
//
// A 2 MiB page, one page with one identity and version (see
// pgalloc.LogicalPageRange.Huge), is described by the two tables of its page
// indexes, each of which holds its half whole, in a chunk of its own, and
// records the page's identity once (memoryTableFormatHugeHalf). They list its
// base pages as a table of the first format would, the identities they derive
// from it, marked Huge.
//
// Graphs written before tables existed map each page index, through a sixth
// level of MemoryNode, to a Page object that records one page. Those trees are
// read, and their pages shared, but never written.
const (
	memoryTreeLevels = 6
	// MemoryChunkBytes is the maximum cold transfer and storage unit. Resident
	// pages retain independent 4-KiB identities and CoW protection.
	MemoryChunkBytes = 1 << 20
	memoryPageBytes  = 1 << 12
	pagesPerChunk    = MemoryChunkBytes / memoryPageBytes
	// PagesPerMemoryTable is the number of page indexes a table describes.
	PagesPerMemoryTable = 256
)

// MemoryPageIdentity preserves the guest memory manager's stable logical page
// and content-version identities across dehydration. Logical identity remains
// unchanged by CoW; Version changes when one branch writes the page.
// References is deliberately part of it: it is branch-scoped restore
// metadata, so pages whose counts differ may not be shared.
type MemoryPageIdentity struct {
	LogicalAllocator [16]byte
	LogicalSequence  uint64
	VersionAllocator [16]byte
	VersionSequence  uint64
	References       uint64
}

func (identity MemoryPageIdentity) complete() bool {
	return identity.LogicalAllocator != ([16]byte{}) && identity.VersionAllocator != ([16]byte{}) && identity.References != 0
}

// MemoryPageLocation is where a page's bytes are: page Page of the bulk memory
// chunk Chunk. The zero location is nowhere. Huge is true if the chunk is half
// of a 2 MiB page, which holds the base page at its slot.
type MemoryPageLocation struct {
	Chunk ObjectID
	Page  uint8
	Huge  bool
}

// MemoryPageEntry is one page a memory tree maps. Huge is true if it is a base
// page of a 2 MiB page, whose identity it derives from.
type MemoryPageEntry struct {
	Index    uint64
	Location MemoryPageLocation
	Identity MemoryPageIdentity
	Huge     bool
}

// MemoryTableEntry is one page of a table: its slot among the table's page
// indexes, where its bytes are, and its identity. Huge is true if it is a
// base page of a 2 MiB page: a table of such entries is all 256 base pages of
// one half of the page, each at its slot of the half's chunk.
type MemoryTableEntry struct {
	Slot     uint8
	Location MemoryPageLocation
	Identity MemoryPageIdentity
	Huge     bool
}

// NewMemoryTable is a table to map in a memory tree: the tree's root name,
// the first page index the table describes, a multiple of
// PagesPerMemoryTable, and its pages in ascending slot order. A table of a
// half of a 2 MiB page may instead be given by Half, the entry of its first
// base page, at slot 0, from which those of the others derive: base page i
// of the half is at slot i, page i of the same chunk, and its logical and
// version sequences are i more. A table has Entries or Half, not both.
type NewMemoryTable struct {
	Root    string
	Index   uint64
	Entries []MemoryTableEntry
	Half    *MemoryTableEntry
}

// A table's data is a format byte, a bitmap of the slots it maps, and then,
// for each of those in order, the index of its chunk among the table's
// children, its page in that chunk, and its identity. The children are the
// distinct chunks in ascending ID order.
const (
	memoryTableFormat     = 1
	memoryTableHeaderSize = 1 + PagesPerMemoryTable/8
	memoryTableEntrySize  = 1 + 1 + 16 + 8 + 16 + 8 + 8
)

// A table of a half of a 2 MiB page is the format byte, the half, and the
// identity of the page, whose logical and version sequences are multiples of
// 512: its base page i of the half is page i of the table's one child, with
// sequences 256 * half + i more. Builds that predate 2 MiB pages refuse it.
const (
	memoryTableFormatHugeHalf = 2
	memoryTableHugeHalfSize   = 1 + 1 + 16 + 8 + 16 + 8 + 8
	// pagesPerHugePage is the number of base pages of a 2 MiB page.
	pagesPerHugePage = 2 * PagesPerMemoryTable
)

func compareObjectIDs(a, b ObjectID) int {
	switch {
	case a.Snapshot != b.Snapshot:
		return cmp.Compare(a.Snapshot, b.Snapshot)
	case a.Kind != b.Kind:
		return cmp.Compare(a.Kind, b.Kind)
	default:
		return cmp.Compare(a.Ordinal, b.Ordinal)
	}
}

// memoryTableEncoder encodes tables in room it reuses: the data and children
// of a table it encodes are the encoder's until it encodes the next.
type memoryTableEncoder struct {
	data     []byte
	children []Edge
	chunks   []ObjectID
}

// encode returns the data and children of the table of entries, which are in
// ascending slot order.
func (e *memoryTableEncoder) encode(entries []MemoryTableEntry) ([]byte, []Edge, error) {
	if len(entries) == 0 || len(entries) > PagesPerMemoryTable {
		return nil, nil, fmt.Errorf("a memory table of %d pages", len(entries))
	}
	if entries[0].Huge {
		return e.encodeHugeHalf(entries)
	}
	chunks := e.chunks[:0]
	for index, entry := range entries {
		if index != 0 && entry.Slot <= entries[index-1].Slot {
			return nil, nil, fmt.Errorf("memory table slot %d follows slot %d", entry.Slot, entries[index-1].Slot)
		}
		if entry.Location.Chunk.Kind != ObjectKindMemoryChunk || entry.Location.Chunk.validate() != nil {
			return nil, nil, fmt.Errorf("memory table slot %d is in %s, not a memory chunk", entry.Slot, entry.Location.Chunk.key())
		}
		if !entry.Identity.complete() {
			return nil, nil, fmt.Errorf("memory table slot %d has an incomplete identity", entry.Slot)
		}
		if entry.Huge || entry.Location.Huge {
			return nil, nil, fmt.Errorf("memory table slot %d is of a 2 MiB page, among pages that are not", entry.Slot)
		}
		// Most pages are in the chunk of the page before.
		if len(chunks) == 0 || chunks[len(chunks)-1] != entry.Location.Chunk {
			chunks = append(chunks, entry.Location.Chunk)
		}
	}
	slices.SortFunc(chunks, compareObjectIDs)
	chunks = slices.Compact(chunks)
	e.chunks = chunks
	if len(chunks) > maxObjectEdges {
		return nil, nil, fmt.Errorf("a memory table refers to %d chunks", len(chunks))
	}
	data := slices.Grow(e.data[:0], memoryTableHeaderSize+len(entries)*memoryTableEntrySize)[:memoryTableHeaderSize]
	clear(data)
	data[0] = memoryTableFormat
	for _, entry := range entries {
		data[1+entry.Slot/8] |= 1 << (entry.Slot % 8)
		edge, _ := slices.BinarySearchFunc(chunks, entry.Location.Chunk, compareObjectIDs)
		data = append(data, byte(edge), entry.Location.Page)
		data = append(data, entry.Identity.LogicalAllocator[:]...)
		data = binary.BigEndian.AppendUint64(data, entry.Identity.LogicalSequence)
		data = append(data, entry.Identity.VersionAllocator[:]...)
		data = binary.BigEndian.AppendUint64(data, entry.Identity.VersionSequence)
		data = binary.BigEndian.AppendUint64(data, entry.Identity.References)
	}
	children := slices.Grow(e.children[:0], len(chunks))
	for index, chunk := range chunks {
		children = append(children, Edge{Slot: uint16(index), Child: chunk})
	}
	e.data, e.children = data, children
	return data, children, nil
}

// encodeHugeHalf returns the data and children of the table of entries, the
// base pages of a half of a 2 MiB page in slot order.
func (e *memoryTableEncoder) encodeHugeHalf(entries []MemoryTableEntry) ([]byte, []Edge, error) {
	first := &entries[0]
	if len(entries) != PagesPerMemoryTable {
		return nil, nil, fmt.Errorf("a memory table of %d pages of a 2 MiB page from %+v", len(entries), first.Identity)
	}
	// Each entry is compared where it is, field by field: copied, and
	// compared with a copy of the first made for it, the entries of a 6 GiB
	// branch's tables took a fifth of committing them.
	for slot := range entries {
		entry := &entries[slot]
		if entry.Slot != uint8(slot) || entry.Location.Page != uint8(slot) || !entry.Location.Huge || !entry.Huge ||
			entry.Location.Chunk != first.Location.Chunk || entry.Identity.References != first.Identity.References ||
			entry.Identity.LogicalSequence != first.Identity.LogicalSequence+uint64(slot) ||
			entry.Identity.VersionSequence != first.Identity.VersionSequence+uint64(slot) ||
			entry.Identity.LogicalAllocator != first.Identity.LogicalAllocator || entry.Identity.VersionAllocator != first.Identity.VersionAllocator {
			return nil, nil, fmt.Errorf("memory table slot %d is not page %d of a half of a 2 MiB page: %+v", slot, slot, *entry)
		}
	}
	return e.encodeHalf(first)
}

// encodeHalf returns the data and children of the table of a half of a 2 MiB
// page whose first base page is first, as NewMemoryTable.Half gives it.
func (e *memoryTableEncoder) encodeHalf(first *MemoryTableEntry) ([]byte, []Edge, error) {
	half := first.Identity.LogicalSequence / PagesPerMemoryTable % 2
	// The 2 MiB page's sequences leave room for all its pages, as pgalloc's
	// do and as decodeHugeHalfTable reads them.
	if first.Slot != 0 || first.Location.Page != 0 || !first.Location.Huge || !first.Huge ||
		first.Identity.LogicalSequence%PagesPerMemoryTable != 0 || first.Identity.VersionSequence%PagesPerMemoryTable != 0 ||
		first.Identity.VersionSequence/PagesPerMemoryTable%2 != half ||
		first.Identity.LogicalSequence-half*PagesPerMemoryTable > math.MaxUint64-pagesPerHugePage ||
		first.Identity.VersionSequence-half*PagesPerMemoryTable > math.MaxUint64-pagesPerHugePage ||
		first.Location.Chunk.Kind != ObjectKindMemoryChunk || first.Location.Chunk.validate() != nil || !first.Identity.complete() {
		return nil, nil, fmt.Errorf("a memory table of a half of a 2 MiB page from %+v", *first)
	}
	data := slices.Grow(e.data[:0], memoryTableHugeHalfSize)
	data = append(data, memoryTableFormatHugeHalf, byte(half))
	data = append(data, first.Identity.LogicalAllocator[:]...)
	data = binary.BigEndian.AppendUint64(data, first.Identity.LogicalSequence-half*PagesPerMemoryTable)
	data = append(data, first.Identity.VersionAllocator[:]...)
	data = binary.BigEndian.AppendUint64(data, first.Identity.VersionSequence-half*PagesPerMemoryTable)
	data = binary.BigEndian.AppendUint64(data, first.Identity.References)
	children := append(e.children[:0], Edge{Slot: 0, Child: first.Location.Chunk})
	e.data, e.children = data, children
	return data, children, nil
}

// decodeMemoryTable returns the entries of table in ascending slot order.
func decodeMemoryTable(table Object) ([]MemoryTableEntry, error) {
	return appendMemoryTable(nil, table)
}

// appendMemoryTable appends to entries those of table, in ascending slot
// order.
func appendMemoryTable(entries []MemoryTableEntry, table Object) ([]MemoryTableEntry, error) {
	data := table.Data
	if table.ID.Kind == ObjectKindMemoryTable && len(data) != 0 && data[0] == memoryTableFormatHugeHalf {
		return appendHugeHalfTable(entries, table)
	}
	if table.ID.Kind != ObjectKindMemoryTable || len(data) < memoryTableHeaderSize || data[0] != memoryTableFormat {
		return nil, fmt.Errorf("object %s is not a memory table", table.ID.key())
	}
	count := 0
	for _, b := range data[1:memoryTableHeaderSize] {
		count += bits.OnesCount8(b)
	}
	if count == 0 || len(data) != memoryTableHeaderSize+count*memoryTableEntrySize {
		return nil, fmt.Errorf("memory table %s has %d bytes for %d pages", table.ID.key(), len(data), count)
	}
	if len(table.Children) == 0 {
		return nil, fmt.Errorf("memory table %s refers to no chunk", table.ID.key())
	}
	for index, edge := range table.Children {
		if int(edge.Slot) != index || edge.Child.Kind != ObjectKindMemoryChunk {
			return nil, fmt.Errorf("memory table %s child %d is %s in slot %d", table.ID.key(), index, edge.Child.key(), edge.Slot)
		}
	}
	entries = slices.Grow(entries, count)
	offset := memoryTableHeaderSize
	for slot := 0; slot < PagesPerMemoryTable; slot++ {
		if data[1+slot/8]&(1<<(slot%8)) == 0 {
			continue
		}
		record := data[offset : offset+memoryTableEntrySize]
		offset += memoryTableEntrySize
		if int(record[0]) >= len(table.Children) {
			return nil, fmt.Errorf("memory table %s slot %d refers to child %d of %d", table.ID.key(), slot, record[0], len(table.Children))
		}
		entry := MemoryTableEntry{
			Slot:     uint8(slot),
			Location: MemoryPageLocation{Chunk: table.Children[record[0]].Child, Page: record[1]},
		}
		copy(entry.Identity.LogicalAllocator[:], record[2:18])
		entry.Identity.LogicalSequence = binary.BigEndian.Uint64(record[18:26])
		copy(entry.Identity.VersionAllocator[:], record[26:42])
		entry.Identity.VersionSequence = binary.BigEndian.Uint64(record[42:50])
		entry.Identity.References = binary.BigEndian.Uint64(record[50:58])
		if !entry.Identity.complete() {
			return nil, fmt.Errorf("memory table %s slot %d has an incomplete identity", table.ID.key(), slot)
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

// appendHugeHalfTable appends to entries those of table, a table of a half of
// a 2 MiB page, in ascending slot order.
func appendHugeHalfTable(entries []MemoryTableEntry, table Object) ([]MemoryTableEntry, error) {
	page, half, chunk, err := decodeHugeHalfTable(table)
	if err != nil {
		return nil, err
	}
	entries = slices.Grow(entries, PagesPerMemoryTable)
	for slot := uint64(0); slot < PagesPerMemoryTable; slot++ {
		identity := page
		identity.LogicalSequence += half*PagesPerMemoryTable + slot
		identity.VersionSequence += half*PagesPerMemoryTable + slot
		entries = append(entries, MemoryTableEntry{
			Slot: uint8(slot), Location: MemoryPageLocation{Chunk: chunk, Page: uint8(slot), Huge: true}, Identity: identity, Huge: true,
		})
	}
	return entries, nil
}

// decodeHugeHalfTable returns what table, a table of a half of a 2 MiB page,
// records: the identity of the page, the half, and the half's chunk.
func decodeHugeHalfTable(table Object) (MemoryPageIdentity, uint64, ObjectID, error) {
	data := table.Data
	if table.ID.Kind != ObjectKindMemoryTable || len(data) != memoryTableHugeHalfSize || data[0] != memoryTableFormatHugeHalf || data[1] > 1 ||
		len(table.Children) != 1 || table.Children[0].Slot != 0 || table.Children[0].Child.Kind != ObjectKindMemoryChunk {
		return MemoryPageIdentity{}, 0, ObjectID{}, fmt.Errorf("object %s is not a table of a half of a 2 MiB page", table.ID.key())
	}
	half := uint64(data[1])
	var page MemoryPageIdentity
	copy(page.LogicalAllocator[:], data[2:18])
	page.LogicalSequence = binary.BigEndian.Uint64(data[18:26])
	copy(page.VersionAllocator[:], data[26:42])
	page.VersionSequence = binary.BigEndian.Uint64(data[42:50])
	page.References = binary.BigEndian.Uint64(data[50:58])
	if !page.complete() || page.LogicalSequence%pagesPerHugePage != 0 || page.VersionSequence%pagesPerHugePage != 0 ||
		page.LogicalSequence > math.MaxUint64-pagesPerHugePage || page.VersionSequence > math.MaxUint64-pagesPerHugePage {
		return MemoryPageIdentity{}, 0, ObjectID{}, fmt.Errorf("table %s has a 2 MiB page of identity %+v", table.ID.key(), page)
	}
	return page, half, table.Children[0].Child, nil
}

// legacyMemoryPageRecordSize is the size of a Page object's record, from
// before tables: its byte offset in its chunk, and its identity.
const legacyMemoryPageRecordSize = 4 + 16 + 8 + 16 + 8 + 8

// decodeLegacyMemoryPage returns where page, a Page object, holds its bytes,
// and its identity.
func decodeLegacyMemoryPage(page Object) (MemoryPageLocation, MemoryPageIdentity, error) {
	if page.ID.Kind != ObjectKindPage || len(page.Children) != 1 || page.Children[0].Slot != 0 || page.Children[0].Child.Kind != ObjectKindMemoryChunk {
		return MemoryPageLocation{}, MemoryPageIdentity{}, fmt.Errorf("object %s is not a chunk-backed memory page", page.ID.key())
	}
	data := page.Data
	if len(data) != legacyMemoryPageRecordSize {
		return MemoryPageLocation{}, MemoryPageIdentity{}, fmt.Errorf("memory page %s record has %d bytes, want %d", page.ID.key(), len(data), legacyMemoryPageRecordSize)
	}
	offset := binary.BigEndian.Uint32(data[0:4])
	if offset%memoryPageBytes != 0 || offset >= MemoryChunkBytes {
		return MemoryPageLocation{}, MemoryPageIdentity{}, fmt.Errorf("memory page %s has chunk offset %d", page.ID.key(), offset)
	}
	var identity MemoryPageIdentity
	copy(identity.LogicalAllocator[:], data[4:20])
	identity.LogicalSequence = binary.BigEndian.Uint64(data[20:28])
	copy(identity.VersionAllocator[:], data[28:44])
	identity.VersionSequence = binary.BigEndian.Uint64(data[44:52])
	identity.References = binary.BigEndian.Uint64(data[52:60])
	return MemoryPageLocation{Chunk: page.Children[0].Child, Page: uint8(offset / memoryPageBytes)}, identity, nil
}

func validateMemoryNode(object Object, level int) error {
	if object.ID.Kind != ObjectKindMemoryNode || len(object.Data) != 1 || int(object.Data[0]) != level {
		return fmt.Errorf("object %s is not a level-%d memory node", object.ID.key(), level)
	}
	return nil
}

// memoryPageEntries enumerates, in ascending index order, the pages mapped by
// the memory tree at root, reading its objects with lookup. Every chunk it
// names is a whole memory chunk.
func memoryPageEntries(root ObjectID, lookup func(ObjectID) (Object, bool)) ([]MemoryPageEntry, error) {
	var entries []MemoryPageEntry
	if err := visitMemoryPageRuns(root, lookup, func(first *MemoryPageEntry, pages int) error {
		for page := range pages {
			entries = append(entries, first.Following(page))
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return entries, nil
}

// Following returns the page pages after first in a run of pages, as a visit
// of a memory tree's runs gives them (MemoryCatalog.VisitMemoryPageRuns): at
// the index pages after first's, in the page pages after first's of its chunk,
// with the sequences pages after first's of its identity's allocators.
func (first *MemoryPageEntry) Following(pages int) MemoryPageEntry {
	entry := *first
	entry.Index += uint64(pages)
	entry.Location.Page += uint8(pages)
	entry.Identity.LogicalSequence += uint64(pages)
	entry.Identity.VersionSequence += uint64(pages)
	return entry
}

// visitMemoryPageRuns calls visit with each run of pages the memory tree at
// root maps, in ascending index order, reading its objects with lookup, until
// visit fails: first, the run's first page, and pages, how many it has (see
// MemoryCatalog.VisitMemoryPageRuns). A half of a 2 MiB page is a run, and any
// other page a run of its own. Every chunk it names is a whole memory chunk.
// The entry is visit's only for the call.
func visitMemoryPageRuns(root ObjectID, lookup func(ObjectID) (Object, bool), visit func(first *MemoryPageEntry, pages int) error) error {
	return visitMemoryPageRunsFrom(root, 0, lookup, visit)
}

// visitMemoryPageRunsFrom is visitMemoryPageRuns, but passes over the runs that
// begin before the page index from, and the objects that map only those.
func visitMemoryPageRunsFrom(root ObjectID, from uint64, lookup func(ObjectID) (Object, bool), visit func(first *MemoryPageEntry, pages int) error) error {
	chunks := make(map[ObjectID]struct{})
	// Most pages are in the chunk of the page before.
	var checked ObjectID
	checkChunk := func(chunk ObjectID) error {
		if chunk == checked && chunk != (ObjectID{}) {
			return nil
		}
		if _, ok := chunks[chunk]; !ok {
			object, ok := lookup(chunk)
			if !ok || object.ID.Kind != ObjectKindMemoryChunk || object.BulkLength != MemoryChunkBytes {
				return fmt.Errorf("memory chunk %s is missing or incomplete", chunk.key())
			}
			chunks[chunk] = struct{}{}
		}
		checked = chunk
		return nil
	}
	var (
		table []MemoryTableEntry
		entry MemoryPageEntry
	)
	var visitNode func(ObjectID, int, uint64) error
	visitNode = func(id ObjectID, level int, prefix uint64) error {
		// A node maps page indexes from prefix, as many as 256 to the power
		// of one more than its level.
		if prefix|(uint64(1)<<(8*(level+1))-1) < from {
			return nil
		}
		object, ok := lookup(id)
		if !ok {
			return fmt.Errorf("memory tree object %s does not exist", id.key())
		}
		if level == 0 && object.ID.Kind == ObjectKindMemoryTable {
			if len(object.Data) != 0 && object.Data[0] == memoryTableFormatHugeHalf {
				if prefix < from {
					return nil
				}
				// The half's pages follow its first: visited one at a time,
				// the 1.5 million pages of a 6 GiB branch of 2 MiB pages took
				// most of the 100 ms its rehydration's manifest took.
				page, half, chunk, err := decodeHugeHalfTable(object)
				if err != nil {
					return err
				}
				if err := checkChunk(chunk); err != nil {
					return err
				}
				page.LogicalSequence += half * PagesPerMemoryTable
				page.VersionSequence += half * PagesPerMemoryTable
				entry = MemoryPageEntry{Index: prefix, Location: MemoryPageLocation{Chunk: chunk, Huge: true}, Identity: page, Huge: true}
				return visit(&entry, PagesPerMemoryTable)
			}
			var err error
			if table, err = appendMemoryTable(table[:0], object); err != nil {
				return err
			}
			for i := range table {
				page := &table[i]
				if prefix|uint64(page.Slot) < from {
					continue
				}
				if err := checkChunk(page.Location.Chunk); err != nil {
					return err
				}
				entry = MemoryPageEntry{Index: prefix | uint64(page.Slot), Location: page.Location, Identity: page.Identity, Huge: page.Huge}
				if err := visit(&entry, 1); err != nil {
					return err
				}
			}
			return nil
		}
		if err := validateMemoryNode(object, level); err != nil {
			return err
		}
		for index, edge := range object.Children {
			if edge.Slot > 255 || (index != 0 && edge.Slot <= object.Children[index-1].Slot) {
				return fmt.Errorf("memory node %s has slot %d out of order", id.key(), edge.Slot)
			}
			child := prefix | uint64(edge.Slot)<<(8*level)
			if level != 0 {
				if err := visitNode(edge.Child, level-1, child); err != nil {
					return err
				}
				continue
			}
			if child < from {
				continue
			}
			page, ok := lookup(edge.Child)
			if !ok {
				return fmt.Errorf("memory page %s does not exist", edge.Child.key())
			}
			location, identity, err := decodeLegacyMemoryPage(page)
			if err != nil {
				return err
			}
			if err := checkChunk(location.Chunk); err != nil {
				return err
			}
			entry = MemoryPageEntry{Index: child, Location: location, Identity: identity}
			if err := visit(&entry, 1); err != nil {
				return err
			}
		}
		return nil
	}
	return visitNode(root, memoryTreeLevels-1, 0)
}

// MemoryPageEntries enumerates, in ascending index order, the pages mapped by
// the memory tree at root. Rehydration necessarily visits each mapped page to
// reconstruct the guest MemoryFile; ordinary lookup and fork never call it.
func (s *Store) MemoryPageEntries(root ObjectID) ([]MemoryPageEntry, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return memoryPageEntries(root, s.lookupObjectLocked)
}

// VisitMemoryPageRuns implements MemoryCatalog.VisitMemoryPageRuns. visit
// must not call s.
func (s *Store) VisitMemoryPageRuns(root ObjectID, visit func(first *MemoryPageEntry, pages int) error) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return visitMemoryPageRuns(root, s.lookupObjectLocked, visit)
}

// VisitMemoryPageRunsFrom is VisitMemoryPageRuns, but passes over the runs
// that begin before the page index from: a visit that stopped before a run
// resumes from its first page. visit must not call s.
func (s *Store) VisitMemoryPageRunsFrom(root ObjectID, from uint64, visit func(first *MemoryPageEntry, pages int) error) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return visitMemoryPageRunsFrom(root, from, s.lookupObjectLocked, visit)
}

// lookupObjectLocked returns the object id names.
//
// Preconditions: s.mu is locked.
func (s *Store) lookupObjectLocked(id ObjectID) (Object, bool) {
	object, ok := s.state.Objects[id]
	return object, ok
}

// memoryPageIndex is where the graph holds each page, by the stable
// logical/version identity the guest's memory manager gave it: see
// Store.memoryPages. It keeps the pages of each 256 logical pages of an
// allocator together, a block. Tables and captures list pages a block at a
// time, which then share one lookup of their block, and a search of it;
// a map of every page sent each lookup to its own place among tens of
// megabytes, which the processor's caches missed.
//
// A record names the version allocator of its page, and the chunk of its
// place, by their indexes among those the index interns, which the records of
// thousands of pages share. A record is 32 bytes: it was 80, and the index of
// a dehydrated branch's pages took 22 MB a GiB of its memory, which the
// daemon kept as long as the branch stayed dehydrated.
type memoryPageIndex struct {
	blocks map[memoryPageBlockKey]*memoryPageBlock
	// released is how many blocks have left blocks since it was made: see
	// compact.
	released   int
	allocators memoryInterned[[16]byte]
	chunks     memoryInterned[ObjectID]
	// lacking is room holdAll reuses: see holdInBlock.
	lacking []memoryPageHold
}

// memoryPageBlockKey names a block: its allocator and the sequence of its
// first page, divided by memoryPageBlockPages.
type memoryPageBlockKey struct {
	allocator [16]byte
	block     uint64
}

// memoryPageBlockPages is the number of logical pages of a block.
const memoryPageBlockPages = 256

// memoryPageBlock is the places the graph holds pages of a block, by their
// slots, the pages' sequences in the block, then the rest of the pages'
// identities, then the places. Most slots have one.
type memoryPageBlock struct {
	records []memoryPageRecord
}

// memoryPageRecord is a place the graph holds a page of a block.
type memoryPageRecord struct {
	slot uint8
	// page is the page of the chunk the place is.
	page uint8
	// huge is true if the chunk is half of a 2 MiB page.
	huge bool
	// allocator is the page's version allocator, and chunk the chunk of the
	// place, as the index interns them.
	allocator, chunk uint32
	// holders counts the live tables and pages that map the page there.
	holders         uint32
	versionSequence uint64
	references      uint64
}

// memoryPageProbe is a page, and a place of it, as the records of a block
// are searched for them.
type memoryPageProbe struct {
	slot             uint8
	versionAllocator [16]byte
	versionSequence  uint64
	references       uint64
	location         MemoryPageLocation
}

// memoryInterned interns the values records name, each by its index while a
// record names it. Index 0 is the zero value's, always.
type memoryInterned[T comparable] struct {
	values []T
	// uses counts the records that name each value.
	uses    []uint32
	indexes map[T]uint32
	// free are the indexes no record names.
	free []uint32
	// last is the index interned last, which the next most often is.
	last uint32
}

func newMemoryInterned[T comparable]() memoryInterned[T] {
	var zero T
	return memoryInterned[T]{values: []T{zero}, uses: []uint32{0}, indexes: make(map[T]uint32)}
}

// memoryIntern returns the index of value in t, which one more record names.
// (A function: stateify takes no generic receiver.)
func memoryIntern[T comparable](t *memoryInterned[T], value T) uint32 {
	return memoryInternFor(t, value, 1)
}

// memoryInternFor returns the index of value in t, which records more records
// name.
func memoryInternFor[T comparable](t *memoryInterned[T], value T, records uint32) uint32 {
	var zero T
	if value == zero {
		return 0
	}
	index := t.last
	if index == 0 || t.values[index] != value {
		var ok bool
		if index, ok = t.indexes[value]; !ok {
			if n := len(t.free); n != 0 {
				index, t.free = t.free[n-1], t.free[:n-1]
				t.values[index] = value
			} else {
				index = uint32(len(t.values))
				t.values = append(t.values, value)
				t.uses = append(t.uses, 0)
			}
			t.indexes[value] = index
		}
		t.last = index
	}
	t.uses[index] += records
	return index
}

// memoryRelease records that one fewer record names the value of index in t.
func memoryRelease[T comparable](t *memoryInterned[T], index uint32) {
	memoryReleaseFor(t, index, 1)
}

// memoryReleaseFor records that records fewer records name the value of index
// in t.
func memoryReleaseFor[T comparable](t *memoryInterned[T], index uint32, records uint32) {
	if index == 0 {
		return
	}
	if t.uses[index] -= records; t.uses[index] == 0 {
		var zero T
		delete(t.indexes, t.values[index])
		t.values[index] = zero
		t.free = append(t.free, index)
		if t.last == index {
			t.last = 0
		}
	}
}

func newMemoryPageIndex() *memoryPageIndex {
	return &memoryPageIndex{
		blocks:     make(map[memoryPageBlockKey]*memoryPageBlock),
		allocators: newMemoryInterned[[16]byte](),
		chunks:     newMemoryInterned[ObjectID](),
	}
}

// memoryPageProbeOf returns the block of the page with identity, and the
// probe of it at location.
func memoryPageProbeOf(identity *MemoryPageIdentity, location MemoryPageLocation) (memoryPageBlockKey, memoryPageProbe) {
	return memoryPageBlockKey{allocator: identity.LogicalAllocator, block: identity.LogicalSequence / memoryPageBlockPages},
		memoryPageProbe{
			slot: uint8(identity.LogicalSequence % memoryPageBlockPages), versionAllocator: identity.VersionAllocator,
			versionSequence: identity.VersionSequence, references: identity.References, location: location,
		}
}

// location returns the place of record.
func (index *memoryPageIndex) location(record *memoryPageRecord) MemoryPageLocation {
	return MemoryPageLocation{Chunk: index.chunks.values[record.chunk], Page: record.page, Huge: record.huge}
}

// comparePage orders record against probe by their pages.
func (index *memoryPageIndex) comparePage(record *memoryPageRecord, probe *memoryPageProbe) int {
	if c := cmp.Compare(record.slot, probe.slot); c != 0 {
		return c
	}
	if allocator := &index.allocators.values[record.allocator]; *allocator != probe.versionAllocator {
		return bytes.Compare(allocator[:], probe.versionAllocator[:])
	}
	if c := cmp.Compare(record.versionSequence, probe.versionSequence); c != 0 {
		return c
	}
	return cmp.Compare(record.references, probe.references)
}

// compare orders record against probe as a block holds records: a page's by
// place, the place with no chunk first.
func (index *memoryPageIndex) compare(record *memoryPageRecord, probe *memoryPageProbe) int {
	if c := index.comparePage(record, probe); c != 0 {
		return c
	}
	if c := compareObjectIDs(index.chunks.values[record.chunk], probe.location.Chunk); c != 0 {
		return c
	}
	if c := cmp.Compare(record.page, probe.location.Page); c != 0 {
		return c
	}
	if record.huge != probe.location.Huge {
		if record.huge {
			return 1
		}
		return -1
	}
	return 0
}

// samePage reports whether record is of probe's page.
func (index *memoryPageIndex) samePage(record *memoryPageRecord, probe *memoryPageProbe) bool {
	return record.slot == probe.slot && record.versionSequence == probe.versionSequence && record.references == probe.references &&
		index.allocators.values[record.allocator] == probe.versionAllocator
}

// slot returns the records of slot, from begin to end.
func (block *memoryPageBlock) slot(slot uint8) (begin, end int) {
	records := block.records
	// Most blocks hold a record of each slot, at its index.
	if at := int(slot); at < len(records) && records[at].slot == slot && (at == 0 || records[at-1].slot < slot) {
		begin = at
	} else {
		begin = sort.Search(len(records), func(i int) bool { return records[i].slot >= slot })
	}
	end = begin
	for end < len(records) && records[end].slot == slot {
		end++
	}
	return begin, end
}

// search returns where probe goes in block, and whether block has it there.
func (index *memoryPageIndex) search(block *memoryPageBlock, probe *memoryPageProbe) (int, bool) {
	records := block.records
	// Tables list most pages in slot order: they go last.
	if n := len(records); n == 0 || index.compare(&records[n-1], probe) < 0 {
		return n, false
	}
	begin, end := block.slot(probe.slot)
	for at := begin; at < end; at++ {
		if c := index.compare(&records[at], probe); c >= 0 {
			return at, c == 0
		}
	}
	return end, false
}

// hold records that one more live table or page maps the page with identity
// at location.
func (index *memoryPageIndex) hold(identity *MemoryPageIdentity, location MemoryPageLocation) {
	index.holdAll([]MemoryTableEntry{{Identity: *identity, Location: location}})
}

// holdAll holds each of pages, as hold does one after another. The pages of
// a block that follow one another, as a table lists them, share one lookup
// of the block, and those it has no record of go into it together, in one
// pass over its records. Inserted one at a time, each moved the records
// after it: the image of a 6 GiB branch whose every page was rewritten
// since its last, which the graph still held, took a quarter longer to
// commit than its first, and more the more images held the pages.
func (index *memoryPageIndex) holdAll(pages []MemoryTableEntry) {
	for begin := 0; begin < len(pages); {
		key, _ := memoryPageProbeOf(&pages[begin].Identity, pages[begin].Location)
		end := begin + 1
		for end < len(pages) && pages[end].Identity.LogicalAllocator == key.allocator && pages[end].Identity.LogicalSequence/memoryPageBlockPages == key.block {
			end++
		}
		index.lacking = index.holdInBlock(key, pages[begin:end], index.lacking[:0])
		begin = end
	}
}

// memoryPageHold is a page that a block has no record of, and how many of
// the pages held at once are it.
type memoryPageHold struct {
	probe   memoryPageProbe
	holders uint32
}

// compareProbes orders probes as compare orders a record against a probe.
func compareProbes(left, right *memoryPageProbe) int {
	if c := cmp.Compare(left.slot, right.slot); c != 0 {
		return c
	}
	if left.versionAllocator != right.versionAllocator {
		return bytes.Compare(left.versionAllocator[:], right.versionAllocator[:])
	}
	if c := cmp.Compare(left.versionSequence, right.versionSequence); c != 0 {
		return c
	}
	if c := cmp.Compare(left.references, right.references); c != 0 {
		return c
	}
	if c := compareObjectIDs(left.location.Chunk, right.location.Chunk); c != 0 {
		return c
	}
	if c := cmp.Compare(left.location.Page, right.location.Page); c != 0 {
		return c
	}
	if left.location.Huge != right.location.Huge {
		if left.location.Huge {
			return 1
		}
		return -1
	}
	return 0
}

// holdInBlock holds pages, all of the block key, and returns lacking, room
// it used for those the block has no record of, for the next block's: made
// for each table, it was 123 MB of garbage for each 6 GiB image committed.
func (index *memoryPageIndex) holdInBlock(key memoryPageBlockKey, pages []MemoryTableEntry, lacking []memoryPageHold) []memoryPageHold {
	block := index.blocks[key]
	if block == nil {
		block = &memoryPageBlock{}
		index.blocks[key] = block
	}
	if len(block.records) == 0 && index.holdInNewBlock(block, pages) {
		return lacking
	}
	// The block's records stay as they are until all of pages are looked
	// for in them.
	for i := range pages {
		_, probe := memoryPageProbeOf(&pages[i].Identity, pages[i].Location)
		if len(block.records) != 0 {
			if at, found := index.search(block, &probe); found {
				block.records[at].holders++
				continue
			}
		}
		lacking = append(lacking, memoryPageHold{probe: probe, holders: 1})
	}
	if len(lacking) == 0 {
		return lacking
	}
	// Tables list most pages in order, and each once.
	ordered := true
	for i := 1; i < len(lacking) && ordered; i++ {
		ordered = compareProbes(&lacking[i-1].probe, &lacking[i].probe) < 0
	}
	if !ordered {
		// A page listed more than once is held as often, by one record.
		slices.SortFunc(lacking, func(left, right memoryPageHold) int { return compareProbes(&left.probe, &right.probe) })
		distinct := 1
		for i := 1; i < len(lacking); i++ {
			if compareProbes(&lacking[distinct-1].probe, &lacking[i].probe) == 0 {
				lacking[distinct-1].holders += lacking[i].holders
				continue
			}
			lacking[distinct] = lacking[i]
			distinct++
		}
		lacking = lacking[:distinct]
	}
	// The block's records and the new ones merge from the back, each record
	// moved once.
	records := block.records
	n := len(records)
	records = slices.Grow(records, len(lacking))[:n+len(lacking)]
	at, next := n-1, len(records)-1
	for i := len(lacking) - 1; i >= 0; next-- {
		if at >= 0 && index.compare(&records[at], &lacking[i].probe) > 0 {
			records[next] = records[at]
			at--
			continue
		}
		hold := &lacking[i]
		records[next] = memoryPageRecord{
			slot: hold.probe.slot, page: hold.probe.location.Page, huge: hold.probe.location.Huge,
			allocator: memoryIntern(&index.allocators, hold.probe.versionAllocator), chunk: memoryIntern(&index.chunks, hold.probe.location.Chunk),
			holders: hold.holders, versionSequence: hold.probe.versionSequence, references: hold.probe.references,
		}
		i--
	}
	block.records = records
	return lacking
}

// holdInNewBlock makes pages the records of block, which has none, if they
// are of slots in ascending order, one page in each, as a table lists those
// of a new block, and reports whether it did. Such pages need not be looked
// for, sorted or merged: as holdInBlock holds them, each was copied twice,
// and holding the pages of a 6 GiB branch's first image took a third of
// committing it.
func (index *memoryPageIndex) holdInNewBlock(block *memoryPageBlock, pages []MemoryTableEntry) bool {
	for i := 1; i < len(pages); i++ {
		if pages[i-1].Identity.LogicalSequence >= pages[i].Identity.LogicalSequence {
			return false
		}
	}
	records := make([]memoryPageRecord, len(pages))
	for i := range pages {
		page := &pages[i]
		records[i] = memoryPageRecord{
			slot: uint8(page.Identity.LogicalSequence % memoryPageBlockPages), page: page.Location.Page, huge: page.Location.Huge,
			allocator: memoryIntern(&index.allocators, page.Identity.VersionAllocator), chunk: memoryIntern(&index.chunks, page.Location.Chunk),
			holders: 1, versionSequence: page.Identity.VersionSequence, references: page.Identity.References,
		}
	}
	block.records = records
	return true
}

// A half of a 2 MiB page is one block, as holdNewHugeHalf makes it.
const _ = uint(memoryPageBlockPages-PagesPerMemoryTable) + uint(PagesPerMemoryTable-memoryPageBlockPages)

// holdNewHugeHalf holds the pages of a half of a 2 MiB page, whose identity
// is page, in chunk, as holdAll holds them, if their block has no records, as
// when the graph first maps the half, and reports whether it did. The half's
// pages are the block's, one in each slot: their records are made from the
// page's identity, with the values they name interned once. Decoded into its
// pages, held, and each interned, the tables of a 6 GiB branch of 2 MiB pages
// took half of committing them.
func (index *memoryPageIndex) holdNewHugeHalf(page *MemoryPageIdentity, half uint64, chunk ObjectID) bool {
	first := page.LogicalSequence + half*PagesPerMemoryTable
	key := memoryPageBlockKey{allocator: page.LogicalAllocator, block: first / memoryPageBlockPages}
	block := index.blocks[key]
	if block == nil {
		block = &memoryPageBlock{}
		index.blocks[key] = block
	} else if len(block.records) != 0 {
		return false
	}
	records := make([]memoryPageRecord, PagesPerMemoryTable)
	allocator := memoryInternFor(&index.allocators, page.VersionAllocator, PagesPerMemoryTable)
	interned := memoryInternFor(&index.chunks, chunk, PagesPerMemoryTable)
	version := page.VersionSequence + half*PagesPerMemoryTable
	for slot := range records {
		records[slot] = memoryPageRecord{
			slot: uint8(slot), page: uint8(slot), huge: true, allocator: allocator, chunk: interned,
			holders: 1, versionSequence: version + uint64(slot), references: page.References,
		}
	}
	block.records = records
	return true
}

// release records that one fewer live table or page maps the page with
// identity at location.
func (index *memoryPageIndex) release(identity *MemoryPageIdentity, location MemoryPageLocation) {
	index.releaseAll([]MemoryTableEntry{{Identity: *identity, Location: location}})
}

// holdsHugeHalf reports whether the graph holds each base page of the half of a
// 2 MiB page whose first page is first in chunk, at its slot, as a table of
// the half does. cache is as holdingsVia takes it.
func (index *memoryPageIndex) holdsHugeHalf(cache *memoryPageBlockCache, first *MemoryPageIdentity, chunk ObjectID) bool {
	key := memoryPageBlockKey{allocator: first.LogicalAllocator, block: first.LogicalSequence / memoryPageBlockPages}
	if !cache.found || cache.key != key {
		cache.key, cache.block, cache.found = key, index.blocks[key], true
	}
	block := cache.block
	if block == nil || len(block.records) < PagesPerMemoryTable || first.LogicalSequence%memoryPageBlockPages != 0 {
		return false
	}
	interned, ok := index.chunks.indexes[chunk]
	if !ok {
		return false
	}
	allocator, ok := index.allocators.indexes[first.VersionAllocator]
	if !ok {
		return false
	}
	// The records are in slot order: next is the slot none of whose records
	// is the page's in chunk yet.
	next := 0
	for i := range block.records {
		record := &block.records[i]
		if slot := int(record.slot); slot < next {
			continue
		} else if slot > next {
			return false
		}
		if record.page == record.slot && record.huge && record.chunk == interned && record.allocator == allocator &&
			record.versionSequence == first.VersionSequence+uint64(next) && record.references == first.References {
			next++
		}
	}
	return next == PagesPerMemoryTable
}

// releaseHugeHalf releases the pages of half of the 2 MiB page with identity
// page, whose bytes chunk holds, as releaseAll would those of its table, if
// they are all its block holds, each held once, as when no other table maps
// the block's pages; it reports whether it did. Released one at a time, the
// pages of the halves of a 6 GiB branch, each first decoded from its table,
// took most of the time its image was collected in.
func (index *memoryPageIndex) releaseHugeHalf(page *MemoryPageIdentity, half uint64, chunk ObjectID) bool {
	first := page.LogicalSequence + half*PagesPerMemoryTable
	key := memoryPageBlockKey{allocator: page.LogicalAllocator, block: first / memoryPageBlockPages}
	block := index.blocks[key]
	if block == nil || len(block.records) != PagesPerMemoryTable {
		return false
	}
	records := block.records
	allocator, interned := records[0].allocator, records[0].chunk
	if index.allocators.values[allocator] != page.VersionAllocator || index.chunks.values[interned] != chunk {
		return false
	}
	version := page.VersionSequence + half*PagesPerMemoryTable
	for slot := range records {
		if record := &records[slot]; record.slot != uint8(slot) || record.page != uint8(slot) || !record.huge || record.allocator != allocator ||
			record.chunk != interned || record.holders != 1 || record.versionSequence != version+uint64(slot) || record.references != page.References {
			return false
		}
	}
	memoryReleaseFor(&index.allocators, allocator, PagesPerMemoryTable)
	memoryReleaseFor(&index.chunks, interned, PagesPerMemoryTable)
	delete(index.blocks, key)
	index.released++
	index.compact()
	return true
}

// releaseAll releases each of pages, as release does one after another. The
// pages of a block that follow one another, as a table lists them, share one
// lookup of the block, and the records they leave held by none go from it
// together: removed one at a time, each moved the records after it, and the
// release of a 6 GiB branch's image spent most of its 0.24 s doing so.
func (index *memoryPageIndex) releaseAll(pages []MemoryTableEntry) {
	for begin := 0; begin < len(pages); {
		key, _ := memoryPageProbeOf(&pages[begin].Identity, pages[begin].Location)
		end := begin + 1
		for end < len(pages) && pages[end].Identity.LogicalAllocator == key.allocator && pages[end].Identity.LogicalSequence/memoryPageBlockPages == key.block {
			end++
		}
		index.releaseFromBlock(key, pages[begin:end])
		begin = end
	}
}

// releaseFromBlock releases pages, all of the block key.
func (index *memoryPageIndex) releaseFromBlock(key memoryPageBlockKey, pages []MemoryTableEntry) {
	block := index.blocks[key]
	if block == nil {
		return
	}
	// A record held by none stays where it is, and as it is, until the
	// block's other pages are found: its interned values are let go of
	// only then, since a search compares records by them.
	unheld := false
	for i := range pages {
		_, probe := memoryPageProbeOf(&pages[i].Identity, pages[i].Location)
		at, found := index.search(block, &probe)
		if !found || block.records[at].holders == 0 {
			continue
		}
		block.records[at].holders--
		unheld = unheld || block.records[at].holders == 0
	}
	if !unheld {
		return
	}
	block.records = slices.DeleteFunc(block.records, func(record memoryPageRecord) bool {
		if record.holders != 0 {
			return false
		}
		memoryRelease(&index.allocators, record.allocator)
		memoryRelease(&index.chunks, record.chunk)
		return true
	})
	if len(block.records) == 0 {
		delete(index.blocks, key)
		index.released++
		index.compact()
	}
}

// holdings returns the records of the places the graph holds the page with
// identity, in order; location gives each place.
func (index *memoryPageIndex) holdings(identity *MemoryPageIdentity) []memoryPageRecord {
	return index.holdingsVia(&memoryPageBlockCache{}, identity)
}

// memoryPageBlockCache is the block of the page index a lookup found last.
type memoryPageBlockCache struct {
	key   memoryPageBlockKey
	block *memoryPageBlock
	found bool
}

// holdingsVia is holdings, which looks up the page's block again only if it
// is not cache's: a capture's pages come a block at a time, and finding the
// block of each took three tenths of holding them.
func (index *memoryPageIndex) holdingsVia(cache *memoryPageBlockCache, identity *MemoryPageIdentity) []memoryPageRecord {
	key, probe := memoryPageProbeOf(identity, MemoryPageLocation{})
	if !cache.found || cache.key != key {
		cache.key, cache.block, cache.found = key, index.blocks[key], true
	}
	block := cache.block
	if block == nil {
		return nil
	}
	begin, end := block.slot(probe.slot)
	for begin < end && !index.samePage(&block.records[begin], &probe) {
		begin++
	}
	last := begin
	for last < end && index.samePage(&block.records[last], &probe) {
		last++
	}
	return block.records[begin:last]
}

// memoryIndexCompaction is how many blocks must leave the page index, as
// many as it still holds at least, before compact makes it anew.
const memoryIndexCompaction = 1 << 4

// compact copies the blocks into a map of their present size once those that
// left it outnumber those left: a map keeps the room of its largest size,
// however few blocks it holds since. Each block that left pays for the copy
// of one that stays.
func (index *memoryPageIndex) compact() {
	if index.released < memoryIndexCompaction || index.released < len(index.blocks) {
		return
	}
	blocks := make(map[memoryPageBlockKey]*memoryPageBlock, len(index.blocks))
	for key, block := range index.blocks {
		blocks[key] = block
	}
	index.blocks, index.released = blocks, 0
}

// appendMemoryObjectPages appends to pages those of a table or legacy page.
func appendMemoryObjectPages(pages []MemoryTableEntry, object Object) ([]MemoryTableEntry, error) {
	if object.ID.Kind == ObjectKindPage {
		location, identity, err := decodeLegacyMemoryPage(object)
		if err != nil {
			return nil, err
		}
		return append(pages, MemoryTableEntry{Location: location, Identity: identity}), nil
	}
	return appendMemoryTable(pages, object)
}

// memoryObjectIndexable reports whether object is a live, materialized table
// or page, whose pages the memory indexes know.
func memoryObjectIndexable(object Object) bool {
	return (object.ID.Kind == ObjectKindMemoryTable || object.ID.Kind == ObjectKindPage) &&
		object.State == ObjectLive && object.Refs != 0 && !object.Deferred
}

// memoryObjectIndexedAlike reports whether the memory indexes know before and
// after, two versions of an object, the same way.
func memoryObjectIndexedAlike(before, after Object) bool {
	if before.ID.Kind != ObjectKindMemoryTable && before.ID.Kind != ObjectKindPage {
		return true
	}
	return memoryObjectIndexable(before) == memoryObjectIndexable(after) &&
		bytes.Equal(before.Data, after.Data) && slices.Equal(before.Children, after.Children)
}

// memoryObjectPagesLocked returns the pages of a table or legacy page,
// decoded where the next call decodes them.
//
// Preconditions: s.mu is locked.
func (s *Store) memoryObjectPagesLocked(object Object) ([]MemoryTableEntry, error) {
	pages, err := appendMemoryObjectPages(s.memoryPageScratch[:0], object)
	if err == nil {
		s.memoryPageScratch = pages
	}
	return pages, err
}

func (s *Store) indexMemoryObjectLocked(object Object) {
	if !memoryObjectIndexable(object) {
		return
	}
	held := false
	if object.ID.Kind == ObjectKindMemoryTable && len(object.Data) != 0 && object.Data[0] == memoryTableFormatHugeHalf {
		page, half, chunk, err := decodeHugeHalfTable(object)
		if err != nil {
			return
		}
		held = s.memoryPages.holdNewHugeHalf(&page, half, chunk)
	}
	if !held {
		pages, err := s.memoryObjectPagesLocked(object)
		if err != nil {
			return
		}
		s.memoryPages.holdAll(pages)
	}
	if object.ID.Kind == ObjectKindMemoryTable {
		key := s.memoryTableKey(object.Data, object.Children)
		s.memoryTables[key] = append(s.memoryTables[key], object.ID)
	}
}

func (s *Store) unindexMemoryObjectLocked(object Object) {
	if !memoryObjectIndexable(object) {
		return
	}
	released := false
	if object.ID.Kind == ObjectKindMemoryTable && len(object.Data) != 0 && object.Data[0] == memoryTableFormatHugeHalf {
		page, half, chunk, err := decodeHugeHalfTable(object)
		if err != nil {
			return
		}
		released = s.memoryPages.releaseHugeHalf(&page, half, chunk)
	}
	if !released {
		pages, err := s.memoryObjectPagesLocked(object)
		if err != nil {
			return
		}
		s.memoryPages.releaseAll(pages)
	}
	if object.ID.Kind == ObjectKindMemoryTable {
		key := s.memoryTableKey(object.Data, object.Children)
		tables := slices.DeleteFunc(s.memoryTables[key], func(id ObjectID) bool { return id == object.ID })
		if len(tables) == 0 {
			delete(s.memoryTables, key)
		} else {
			s.memoryTables[key] = tables
		}
	}
}

func (s *Store) rebuildMemoryIndexesLocked() {
	s.memoryPages = newMemoryPageIndex()
	s.memoryTables = make(map[uint64][]ObjectID)
	for _, object := range s.state.Objects {
		s.indexMemoryObjectLocked(object)
	}
}

// memoryPageLocationLocked returns where the graph holds the page with
// identity in an origin reuse allows, choosing the least chunk when there are
// several, and only in a half of a 2 MiB page if huge. A page that is not
// huge is a base page wherever it is, as a table of the first format refers
// to it, even in a half of a 2 MiB page: the base pages of a 2 MiB page that
// was split keep its identities.
func (s *Store) memoryPageLocationLocked(identity MemoryPageIdentity, huge bool, reuse reuseFilter, origins map[SnapshotID]bool, blocks *memoryPageBlockCache) (MemoryPageLocation, bool) {
	holdings := s.memoryPages.holdingsVia(blocks, &identity)
	for index := range holdings {
		if huge && !holdings[index].huge {
			continue
		}
		location := s.memoryPages.location(&holdings[index])
		location.Huge = huge
		// An origin's state is found by a formatted key: remember it for
		// the many pages a capture looks up in the same few origins.
		origin := location.Chunk.Snapshot
		permitted, known := origins[origin]
		if !known {
			permitted = s.originAllowedLocked(origin, reuse)
			origins[origin] = permitted
		}
		if permitted {
			return location, true
		}
	}
	return MemoryPageLocation{}, false
}

func (s *Store) originAllowedLocked(origin SnapshotID, reuse reuseFilter) bool {
	if _, ok := reuse.origins[origin]; ok {
		return true
	}
	if len(reuse.states) == 0 {
		return true
	}
	snapshot, ok := s.state.Snapshots[origin]
	if !ok {
		return false
	}
	_, ok = reuse.states[snapshot.State]
	return ok
}

func (s *Store) memoryTableKey(data []byte, children []Edge) uint64 {
	var hash maphash.Hash
	hash.SetSeed(s.memoryTableSeed)
	_, _ = hash.Write(data)
	var id [17]byte
	for _, edge := range children {
		binary.BigEndian.PutUint64(id[0:8], uint64(edge.Child.Snapshot))
		id[8] = byte(edge.Child.Kind)
		binary.BigEndian.PutUint64(id[9:17], edge.Child.Ordinal)
		_, _ = hash.Write(id[:])
	}
	return hash.Sum64()
}

// existingMemoryTableLocked returns a live table, in an origin reuse allows,
// with exactly data and children.
func (s *Store) existingMemoryTableLocked(data []byte, children []Edge, reuse reuseFilter) (ObjectID, bool) {
	for _, id := range s.memoryTables[s.memoryTableKey(data, children)] {
		table, ok := s.state.Objects[id]
		if !ok || !memoryObjectIndexable(table) || !s.originAllowedLocked(id.Snapshot, reuse) {
			continue
		}
		if bytes.Equal(table.Data, data) && slices.Equal(table.Children, children) {
			return id, true
		}
	}
	return ObjectID{}, false
}

// ErrObjectReclaiming is returned by AdoptSharedMemory for an object the graph
// let go of and has not collected yet: a record is not taken back once its
// count reached zero, so Collect it first.
var ErrObjectReclaiming = errors.New("TTC graph object is being reclaimed")

// MemoryReuse selects the origins whose pages and tables a capture may share:
// those whose state is one of States, any live origin if States is empty, and
// those of Origins whatever their state. A shared origin's objects are counted
// by its shared ledger, which knows nothing of the references a graph's own
// objects hold of them: a caller names one in Origins only while it holds a
// claim there on what the capture may share, as on what AdoptSharedMemory
// adopted of it.
type MemoryReuse struct {
	States  []SnapshotState
	Origins []SnapshotID
}

// reuseFilter is a MemoryReuse as sets: an empty states accepts every origin.
type reuseFilter struct {
	states  map[SnapshotState]struct{}
	origins map[SnapshotID]struct{}
}

func (reuse MemoryReuse) filter() (reuseFilter, error) {
	filter := reuseFilter{states: make(map[SnapshotState]struct{}, len(reuse.States))}
	for _, state := range reuse.States {
		if !state.valid() {
			return reuseFilter{}, fmt.Errorf("invalid reusable memory snapshot state %q", state)
		}
		filter.states[state] = struct{}{}
	}
	if len(reuse.Origins) != 0 {
		filter.origins = make(map[SnapshotID]struct{}, len(reuse.Origins))
		for _, origin := range reuse.Origins {
			filter.origins[origin] = struct{}{}
		}
	}
	return filter, nil
}

// HoldMemoryPages is HoldMemoryPagesReusing for the origins whose state is
// one of reusableStates, any live origin if none are given.
func (s *Store) HoldMemoryPages(pinPrefix string, identities []MemoryPageIdentity, reusableStates ...SnapshotState) ([]MemoryPageLocation, []string, error) {
	return s.HoldMemoryPagesReusing(pinPrefix, identities, MemoryReuse{States: reusableStates})
}

// HoldMemoryPagesReusing returns where the graph holds each page of
// identities, in an origin reuse selects, and the zero location for those it
// does not hold. Every chunk it returns is pinned under pinPrefix in the same
// transaction, so that none is collected before a capture's tables refer to
// it; DeletePins removes the pins it returns.
func (s *Store) HoldMemoryPagesReusing(pinPrefix string, identities []MemoryPageIdentity, reuse MemoryReuse) ([]MemoryPageLocation, []string, error) {
	return s.HoldMemoryPagesOfReusing(pinPrefix, identities, nil, reuse)
}

// HoldMemoryPagesOfReusing is HoldMemoryPagesReusing, but finds a page that
// huge marks, a base page of a 2 MiB page, only in the half of a 2 MiB page
// that holds it: one stored so, which a 2 MiB page may share. Another page is
// found as a base page wherever it is. huge is nil or as long as identities.
func (s *Store) HoldMemoryPagesOfReusing(pinPrefix string, identities []MemoryPageIdentity, huge []bool, reuse MemoryReuse) ([]MemoryPageLocation, []string, error) {
	if huge != nil && len(huge) != len(identities) {
		return nil, nil, fmt.Errorf("%d memory pages, of which %d are marked", len(identities), len(huge))
	}
	// The pages are looked up as the runs of those that continue the
	// identity of the page before, alike marked; starts has the index of
	// each run's first.
	var runs []MemoryPageRun
	var starts []int
	for index := range identities {
		identity := &identities[index]
		if !identity.complete() {
			return nil, nil, fmt.Errorf("memory page %d has an incomplete identity", index)
		}
		marked := huge != nil && huge[index]
		if last := len(runs) - 1; last >= 0 && runs[last].Huge == marked && runs[last].ContinuedBy(identity) {
			runs[last].Pages++
			continue
		}
		runs = append(runs, MemoryPageRun{First: *identity, Pages: 1, Huge: marked})
		starts = append(starts, index)
	}
	locations := make([]MemoryPageLocation, len(identities))
	pins, err := s.HoldMemoryPageRunsReusing(pinPrefix, runs, reuse, func(run, page int, location MemoryPageLocation) {
		locations[starts[run]+page] = location
	})
	if err != nil {
		return nil, nil, err
	}
	return locations, pins, nil
}

// MemoryPageRun is Pages pages whose identities continue First's: the logical
// and version sequences of each are one more than those of the page before.
// Huge is true if they are base pages of 2 MiB pages, as
// HoldMemoryPagesOfReusing marks them.
type MemoryPageRun struct {
	First MemoryPageIdentity
	Pages int
	Huge  bool
}

// ContinuedBy reports whether identity is that of the page after run's last.
func (run *MemoryPageRun) ContinuedBy(identity *MemoryPageIdentity) bool {
	pages := uint64(run.Pages)
	return identity.LogicalSequence-run.First.LogicalSequence == pages && identity.VersionSequence-run.First.VersionSequence == pages &&
		identity.LogicalSequence > run.First.LogicalSequence && identity.VersionSequence > run.First.VersionSequence &&
		identity.References == run.First.References && identity.LogicalAllocator == run.First.LogicalAllocator &&
		identity.VersionAllocator == run.First.VersionAllocator
}

// HoldMemoryPageRunsReusing is HoldMemoryPagesOfReusing for the pages of
// runs, which it does not return the locations of: it calls found with each
// page the graph holds, by the index of its run and its own in the run, and
// where it is, in run and page order. found is called with the graph locked,
// and must not call it. A capture of 6 GiB of 2 MiB pages has 1.5 million
// base pages, but 6,144 runs.
func (s *Store) HoldMemoryPageRunsReusing(pinPrefix string, runs []MemoryPageRun, reuse MemoryReuse, found func(run, page int, location MemoryPageLocation)) ([]string, error) {
	if err := validateRootName(pinPrefix); err != nil {
		return nil, err
	}
	for index := range runs {
		run := &runs[index]
		// A run's last page may have the greatest sequence, as any page may.
		if run.Pages < 0 || !run.First.complete() || run.Pages > 0 &&
			(uint64(run.Pages-1) > math.MaxUint64-run.First.LogicalSequence || uint64(run.Pages-1) > math.MaxUint64-run.First.VersionSequence) {
			return nil, fmt.Errorf("memory page run %d of %d pages from %+v", index, run.Pages, run.First)
		}
	}
	allowed, err := reuse.filter()
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	chunks := make(map[ObjectID]struct{})
	origins := make(map[SnapshotID]bool)
	// Most pages are in the chunk of the page before, and in its block of
	// the page index.
	var chunk ObjectID
	var blocks memoryPageBlockCache
	for index := range runs {
		run := &runs[index]
		identity := run.First
		for page := 0; page < run.Pages; page++ {
			location, ok := s.memoryPageLocationLocked(identity, run.Huge, allowed, origins, &blocks)
			if ok && location.Chunk != chunk {
				chunk = location.Chunk
				chunks[chunk] = struct{}{}
			}
			if ok && run.Huge && location.Page == 0 && run.Pages-page >= PagesPerMemoryTable &&
				s.memoryPages.holdsHugeHalf(&blocks, &identity, location.Chunk) {
				// The graph holds a half of a 2 MiB page only whole, by a
				// table of the half, so the least chunk that holds its
				// first page is the least that holds each, at its slot:
				// checked in one pass over the block (holdsHugeHalf).
				// Looked up one at a time, holding 1.5 GiB of 2 MiB
				// pages the graph holds took 23 ms, this way 9
				// (BenchmarkHoldHugeMemoryPageRuns).
				for k := range PagesPerMemoryTable {
					location.Page = uint8(k)
					found(index, page+k, location)
				}
				page += PagesPerMemoryTable - 1
				identity.LogicalSequence += PagesPerMemoryTable - 1
				identity.VersionSequence += PagesPerMemoryTable - 1
			} else if ok {
				found(index, page, location)
			} else if run.Huge && identity.LogicalSequence%PagesPerMemoryTable == 0 {
				// The base pages that a half of a 2 MiB page holds continue
				// the identity of its first: the graph holds none of those
				// of a half whose first it does not hold, and they are not
				// looked up. Looked up, the 1.5 million pages of a capture
				// of 6 GiB of new 2 MiB pages took most of the time it took
				// to find that the graph holds none.
				skip := min(PagesPerMemoryTable-1, run.Pages-1-page)
				page += skip
				identity.LogicalSequence += uint64(skip)
				identity.VersionSequence += uint64(skip)
			}
			identity.LogicalSequence++
			identity.VersionSequence++
		}
	}
	// A pin is named once per chunk, not per page: a chunk holds up to 256
	// of them.
	pins := make(map[string]ObjectID, len(chunks))
	for chunk := range chunks {
		pins[pinPrefix+"/"+chunk.key()] = chunk
	}
	if err := s.addPinsLocked(pins); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(pins))
	for name := range pins {
		names = append(names, name)
	}
	sort.Strings(names)
	return names, nil
}

// CommitMemoryTables is CommitMemoryTablesReusing for the origins whose state
// is one of reusableStates, any live origin if none are given.
func (s *Store) CommitMemoryTables(origin SnapshotID, tables []NewMemoryTable, chunks []ObjectID, reusableStates ...SnapshotState) error {
	return s.CommitMemoryTablesReusing(origin, tables, chunks, MemoryReuse{States: reusableStates})
}

// CommitMemoryTablesReusing maps each of tables in its tree in the working
// snapshot origin, in one durable transaction. A table with the same pages as
// a live one, in an origin reuse selects, shares it rather than being written
// again. chunks are the bulk chunks that tables refer to and the graph does not
// have yet: reserved in origin with ReserveObjects, installed, and made
// durable. Every chunk tables refer to must be one of them or be held, as by
// HoldMemoryPagesReusing.
func (s *Store) CommitMemoryTablesReusing(origin SnapshotID, tables []NewMemoryTable, chunks []ObjectID, reuse MemoryReuse) error {
	if len(tables) == 0 {
		return errors.New("cannot commit an empty TTC memory table batch")
	}
	allowed, err := reuse.filter()
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	mutation, err := newGraphMutation(s, origin)
	if err != nil {
		return err
	}
	// Its tables are copied from the encoder's room, and its nodes made
	// anew: copying them again, as the graph took them, took a tenth of
	// committing the image of a 6 GiB branch.
	mutation.owned = true
	for _, chunk := range chunks {
		if chunk.Kind != ObjectKindMemoryChunk {
			return fmt.Errorf("object %s is not a memory chunk", chunk.key())
		}
		if err := mutation.putReserved(Object{ID: chunk, State: ObjectLive, BulkLength: MemoryChunkBytes}); err != nil {
			return err
		}
	}
	trees := make(map[string]map[uint64]ObjectID)
	// Most tables are shared, and their encodings only looked up.
	var encoder memoryTableEncoder
	for _, table := range tables {
		if err := validateRootName(table.Root); err != nil {
			return err
		}
		if table.Index%PagesPerMemoryTable != 0 || table.Index >= uint64(1)<<(8*memoryTreeLevels) {
			return fmt.Errorf("memory table at page index %#x", table.Index)
		}
		var data []byte
		var children []Edge
		switch {
		case table.Half == nil:
			data, children, err = encoder.encode(table.Entries)
		case len(table.Entries) != 0:
			err = errors.New("a table given both by a half of a 2 MiB page and by entries")
		default:
			data, children, err = encoder.encodeHalf(table.Half)
		}
		if err != nil {
			return fmt.Errorf("memory table at page index %#x of %q: %w", table.Index, table.Root, err)
		}
		id, ok := s.existingMemoryTableLocked(data, children, allowed)
		if !ok {
			if id, err = mutation.create(ObjectKindMemoryTable, bytes.Clone(data), slices.Clone(children)); err != nil {
				return err
			}
		}
		tree := trees[table.Root]
		if tree == nil {
			tree = make(map[uint64]ObjectID)
			trees[table.Root] = tree
		}
		key := table.Index / PagesPerMemoryTable
		if _, ok := tree[key]; ok {
			return fmt.Errorf("memory table at page index %#x of %q twice", table.Index, table.Root)
		}
		tree[key] = id
	}
	roots := make(map[string]ObjectID, len(trees))
	for name, tree := range trees {
		keys := make([]uint64, 0, len(tree))
		for key := range tree {
			keys = append(keys, key)
		}
		sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
		root, err := rewriteMemoryTree(mutation, memoryTreeLevels-1, s.state.Roots[name], keys, tree)
		if err != nil {
			return err
		}
		roots[name] = root
	}
	if err := mutation.setRoots(roots); err != nil {
		return err
	}
	return mutation.commitRoots(roots)
}

// AdoptSharedMemory adds to the graph tables, memory tables of shared origins,
// and those of chunks that they refer to, as far as the graph lacks them, and
// pins each of tables under pinPrefix, in one transaction. The graph records
// their origins as shared, whose objects the shared ledger counts: it counts
// only the references it holds itself. A capture may then share the tables,
// and the pages in them, with MemoryReuse naming their origins, as it shares
// the node's own; the caller holds a claim at the shared ledger on what it
// adopts while the graph refers to it. Every chunk a table refers to must be
// one of chunks or be in the graph already. It returns the pins, which
// DeletePins removes.
func (s *Store) AdoptSharedMemory(pinPrefix string, tables, chunks []Object) ([]string, error) {
	if err := validateRootName(pinPrefix); err != nil {
		return nil, err
	}
	if len(tables) == 0 {
		return nil, nil
	}
	offered := make(map[ObjectID]Object, len(chunks))
	for _, chunk := range chunks {
		if chunk.ID.Kind != ObjectKindMemoryChunk || chunk.BulkLength == 0 || chunk.BulkLength > MemoryChunkBytes || len(chunk.Data) != 0 || len(chunk.Children) != 0 || chunk.Deferred {
			return nil, fmt.Errorf("object %s is not a memory chunk", chunk.ID.key())
		}
		offered[chunk.ID] = chunk
	}
	sorted := slices.Clone(tables)
	slices.SortFunc(sorted, func(a, b Object) int { return compareObjectIDs(a.ID, b.ID) })
	for index, table := range sorted {
		if index != 0 && table.ID == sorted[index-1].ID {
			return nil, fmt.Errorf("memory table %s is adopted twice", table.ID.key())
		}
		if _, err := decodeMemoryTable(table); err != nil {
			return nil, err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// added are the objects the graph lacks, with the references the
	// adoption gives them; touched, those it has, with theirs.
	added := make(map[ObjectID]Object)
	touched := make(map[ObjectID]Object)
	reference := func(id ObjectID) error {
		if object, ok := added[id]; ok {
			object.Refs++
			added[id] = object
			return nil
		}
		object, ok := touched[id]
		if !ok {
			if object, ok = s.state.Objects[id]; !ok {
				return os.ErrNotExist
			}
		}
		if object.State != ObjectLive {
			return fmt.Errorf("object %s: %w", id.key(), ErrObjectReclaiming)
		}
		if object.Refs == math.MaxUint64 {
			return fmt.Errorf("object %s cannot be retained", id.key())
		}
		object.Refs++
		touched[id] = object
		return nil
	}
	pins := make(map[string]ObjectID, len(sorted))
	names := make([]string, 0, len(sorted))
	for _, table := range sorted {
		name := pinPrefix + "/" + table.ID.key()
		if _, exists := s.state.Pins[name]; exists {
			return nil, fmt.Errorf("pin %q already exists", name)
		}
		pins[name] = table.ID
		names = append(names, name)
		if existing, ok := s.state.Objects[table.ID]; ok {
			if !bytes.Equal(existing.Data, table.Data) || !slices.Equal(existing.Children, table.Children) {
				return nil, fmt.Errorf("memory table %s differs from the graph's", table.ID.key())
			}
			if err := reference(table.ID); err != nil {
				return nil, err
			}
			continue
		}
		added[table.ID] = Object{ID: table.ID, State: ObjectLive, Refs: 1, Data: slices.Clone(table.Data), Children: slices.Clone(table.Children)}
		for _, edge := range table.Children {
			err := reference(edge.Child)
			if errors.Is(err, os.ErrNotExist) {
				chunk, ok := offered[edge.Child]
				if !ok {
					return nil, fmt.Errorf("memory table %s refers to chunk %s, which is not adopted", table.ID.key(), edge.Child.key())
				}
				added[edge.Child] = Object{ID: chunk.ID, State: ObjectLive, Refs: 1, BulkLength: chunk.BulkLength}
				err = nil
			}
			if err != nil {
				return nil, err
			}
		}
	}
	// The origins of what is added are shared: recorded so, or recorded
	// anew, each up to its greatest ordinal.
	next := make(map[SnapshotID]uint64)
	for id := range added {
		next[id.Snapshot] = max(next[id.Snapshot], id.Ordinal+1)
	}
	var ops []journalOp
	origins := make([]SnapshotID, 0, len(next))
	for origin := range next {
		origins = append(origins, origin)
	}
	slices.Sort(origins)
	nextSnapshot := s.state.NextSnapshot
	for _, origin := range origins {
		snapshot, ok := s.state.Snapshots[origin]
		if ok && snapshot.State != SnapshotShared {
			return nil, fmt.Errorf("snapshot %d is %s, not shared", origin, snapshot.State)
		}
		if ok && snapshot.NextOrdinal >= next[origin] {
			continue
		}
		snapshot = Snapshot{ID: origin, State: SnapshotShared, NextOrdinal: max(snapshot.NextOrdinal, next[origin])}
		ops = append(ops, journalOp{PutSnapshot: &snapshot})
		if origin >= nextSnapshot {
			nextSnapshot = origin + 1
		}
	}
	if nextSnapshot != s.state.NextSnapshot {
		ops = append(ops, journalOp{SetNextSnapshot: &nextSnapshot})
	}
	for _, objects := range []map[ObjectID]Object{added, touched} {
		ids := make([]ObjectID, 0, len(objects))
		for id := range objects {
			ids = append(ids, id)
		}
		slices.SortFunc(ids, compareObjectIDs)
		for _, id := range ids {
			object := objects[id]
			ops = append(ops, journalOp{PutObject: &object})
		}
	}
	for _, name := range names {
		id := pins[name]
		ops = append(ops, journalOp{PinName: name, PutPin: &id})
	}
	if err := s.commitLocked(ops); err != nil {
		return nil, err
	}
	return names, nil
}

// rewriteMemoryTree path-copies the memory node at level, down to the nodes
// above tables, so that it leads to tables, keyed by page index / 256. keys
// are those keys in ascending order.
func rewriteMemoryTree(mutation *graphMutation, level int, old ObjectID, keys []uint64, tables map[uint64]ObjectID) (ObjectID, error) {
	var children []Edge
	if !old.IsZero() {
		object, ok := mutation.object(old)
		if !ok {
			return ObjectID{}, fmt.Errorf("memory tree references missing object %s", old.key())
		}
		if err := validateMemoryNode(object, level); err != nil {
			return ObjectID{}, err
		}
		children = object.Children
	}
	slotOf := func(key uint64) uint16 { return uint16((key >> (8 * (level - 1))) & 0xff) }
	var updates []Edge
	for begin := 0; begin < len(keys); {
		slot := slotOf(keys[begin])
		end := begin + 1
		for end < len(keys) && slotOf(keys[end]) == slot {
			end++
		}
		var child ObjectID
		if level == 1 {
			if end != begin+1 {
				return ObjectID{}, errors.New("duplicate TTC memory table index")
			}
			child = tables[keys[begin]]
		} else {
			oldChild, _ := edgeChild(children, slot)
			var err error
			if child, err = rewriteMemoryTree(mutation, level-1, oldChild, keys[begin:end], tables); err != nil {
				return ObjectID{}, err
			}
		}
		updates = append(updates, Edge{Slot: slot, Child: child})
		begin = end
	}
	return mutation.create(ObjectKindMemoryNode, []byte{byte(level)}, mergeEdges(children, updates))
}

func edgeChild(edges []Edge, slot uint16) (ObjectID, bool) {
	index := sort.Search(len(edges), func(i int) bool { return edges[i].Slot >= slot })
	if index == len(edges) || edges[index].Slot != slot {
		return ObjectID{}, false
	}
	return edges[index].Child, true
}

// mergeEdges returns edges with updates applied, both sorted by slot: an
// update replaces the edge in its slot, or adds one.
func mergeEdges(edges, updates []Edge) []Edge {
	result := make([]Edge, 0, len(edges)+len(updates))
	for len(edges) != 0 || len(updates) != 0 {
		switch {
		case len(updates) == 0 || (len(edges) != 0 && edges[0].Slot < updates[0].Slot):
			result = append(result, edges[0])
			edges = edges[1:]
		case len(edges) == 0 || updates[0].Slot < edges[0].Slot:
			result = append(result, updates[0])
			updates = updates[1:]
		default:
			result = append(result, updates[0])
			edges, updates = edges[1:], updates[1:]
		}
	}
	return result
}
