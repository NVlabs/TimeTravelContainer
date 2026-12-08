// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package ttcchunk implements TTC's bounded memory capture transport and the
// adapters between Sentry memory and the authoritative snapshot graph.
package ttcchunk

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"

	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/sentry/pgalloc"
)

const (
	// PagesPerChunk is the number of independently-CoW base pages loaded and
	// evicted as one sparse-memory unit.
	PagesPerChunk = 256
	formatVersion = 1
	headerBytes   = 16 + 8 + 16 + 8 + 32 + 32
	entryBytes    = 1 + 16 + 8
)

var formatMagic = [16]byte{'T', 'T', 'C', 'M', 'E', 'M', 'C', 'H', 'U', 'N', 'K', 0, 0, 0, 0, 1}

// ID is an opaque, transaction-local memory object identity. Persistent graph
// objects use ttcsnapshot.ObjectID instead.
type ID [32]byte

// String returns the lowercase hexadecimal transport identity.
func (id ID) String() string { return hex.EncodeToString(id[:]) }

// Page is one valid logical slot. Data must contain exactly one base page.
// Zero pages may omit Data and set Zero.
type Page struct {
	Slot    uint8
	Version pgalloc.PageVersionID
	Zero    bool
	Data    []byte
}

// Chunk is one immutable version of a stable logical 256-page coordinate.
type Chunk struct {
	Logical pgalloc.LogicalChunkID
	Pages   []Page
}

// slotBitmapBytes is the size of a bitmap with a bit for each slot of a chunk.
const slotBitmapBytes = PagesPerChunk / 8

func setBit(bitmap *[slotBitmapBytes]byte, slot uint8) { bitmap[slot/8] |= byte(1 << (slot % 8)) }
func hasBit(bitmap *[slotBitmapBytes]byte, slot uint8) bool {
	return bitmap[slot/8]&(byte(1)<<(slot%8)) != 0
}

// Encode validates and encodes a chunk for an ephemeral capture stream.
func Encode(chunk Chunk) ([]byte, error) {
	encoded, payload, err := encodeHeader(chunk, payloadPagesOf(chunk))
	if err != nil {
		return nil, err
	}
	for _, data := range payload {
		encoded = append(encoded, data...)
	}
	return encoded, nil
}

// payloadPagesOf returns how many of chunk's pages are not zero.
func payloadPagesOf(chunk Chunk) int {
	n := 0
	for i := range chunk.Pages {
		if !chunk.Pages[i].Zero {
			n++
		}
	}
	return n
}

// encodeHeader returns chunk's encoding but for its pages' data, in a slice
// with room for payloadPages pages more, and the data of each page that is
// not zero, in slot order, which follows it in the encoding.
func encodeHeader(chunk Chunk, payloadPages int) ([]byte, [][]byte, error) {
	var pages [PagesPerChunk]*Page
	valid, zero, err := slotPages(chunk, &pages)
	if err != nil {
		return nil, nil, err
	}
	encoded := appendSlotHeader(make([]byte, 0, headerBytes+len(chunk.Pages)*entryBytes+payloadPages*hostarch.PageSize), chunk.Logical, &pages, &valid, &zero)
	payload := make([][]byte, 0, payloadPages)
	for _, page := range pages {
		if page != nil && !page.Zero {
			payload = append(payload, page.Data)
		}
	}
	return encoded, payload, nil
}

// appendHeader appends chunk's encoding but for its pages' data, of
// headerBytes+len(chunk.Pages)*entryBytes bytes, to dst.
func appendHeader(dst []byte, chunk Chunk) ([]byte, error) {
	var pages [PagesPerChunk]*Page
	valid, zero, err := slotPages(chunk, &pages)
	if err != nil {
		return nil, err
	}
	return appendSlotHeader(dst, chunk.Logical, &pages, &valid, &zero), nil
}

// slotPages checks chunk's pages, and sets pages to each by its slot, and
// returns the bitmaps of the slots they are in and of those that are zero.
func slotPages(chunk Chunk, pages *[PagesPerChunk]*Page) (valid, zero [slotBitmapBytes]byte, err error) {
	if chunk.Logical.Allocator == (pgalloc.LogicalAllocatorID{}) {
		return valid, zero, errors.New("memory chunk has zero logical allocator ID")
	}
	if len(chunk.Pages) == 0 || len(chunk.Pages) > PagesPerChunk {
		return valid, zero, fmt.Errorf("memory chunk has %d pages", len(chunk.Pages))
	}
	for i := range chunk.Pages {
		page := &chunk.Pages[i]
		if pages[page.Slot] != nil {
			return valid, zero, fmt.Errorf("memory chunk repeats slot %d", page.Slot)
		}
		if page.Version.Allocator == (pgalloc.LogicalAllocatorID{}) {
			return valid, zero, fmt.Errorf("memory chunk slot %d has zero version allocator ID", page.Slot)
		}
		if page.Zero {
			if len(page.Data) != 0 {
				return valid, zero, fmt.Errorf("zero memory chunk slot %d has payload", page.Slot)
			}
			setBit(&zero, page.Slot)
		} else if len(page.Data) != hostarch.PageSize {
			return valid, zero, fmt.Errorf("memory chunk slot %d has %d payload bytes, want %d", page.Slot, len(page.Data), hostarch.PageSize)
		}
		setBit(&valid, page.Slot)
		pages[page.Slot] = page
	}
	return valid, zero, nil
}

// appendSlotHeader appends to dst the header of the chunk of logical whose
// pages, by slot, are pages, in the slots of valid, of which those of zero
// are zero.
func appendSlotHeader(dst []byte, logical pgalloc.LogicalChunkID, pages *[PagesPerChunk]*Page, valid, zero *[slotBitmapBytes]byte) []byte {
	dst = append(dst, formatMagic[:]...)
	dst = binary.LittleEndian.AppendUint32(dst, formatVersion)
	dst = binary.LittleEndian.AppendUint32(dst, uint32(hostarch.PageSize))
	dst = append(dst, logical.Allocator[:]...)
	dst = binary.LittleEndian.AppendUint64(dst, logical.Sequence)
	dst = append(dst, valid[:]...)
	dst = append(dst, zero[:]...)
	for slot, page := range pages {
		if page == nil {
			continue
		}
		dst = append(dst, byte(slot))
		dst = append(dst, page.Version.Allocator[:]...)
		dst = binary.LittleEndian.AppendUint64(dst, page.Version.Sequence)
	}
	return dst
}

// Decode validates capture-stream chunk data.
func Decode(data []byte) (Chunk, error) {
	chunk, err := decodeInPlace(data, nil)
	if err != nil {
		return Chunk{}, err
	}
	for i := range chunk.Pages {
		if chunk.Pages[i].Data != nil {
			chunk.Pages[i].Data = append([]byte(nil), chunk.Pages[i].Data...)
		}
	}
	return chunk, nil
}

// decodeInPlace is Decode, except that the pages' data are slices of data,
// and their list is pages, if it has room for them.
func decodeInPlace(data []byte, pages []Page) (Chunk, error) {
	if len(data) < headerBytes || !bytes.Equal(data[:16], formatMagic[:]) {
		return Chunk{}, errors.New("invalid TTC memory chunk header")
	}
	if version := binary.LittleEndian.Uint32(data[16:20]); version != formatVersion {
		return Chunk{}, fmt.Errorf("unsupported TTC memory chunk version %d", version)
	}
	if pageSize := binary.LittleEndian.Uint32(data[20:24]); pageSize != uint32(hostarch.PageSize) {
		return Chunk{}, fmt.Errorf("memory chunk page size is %d, want %d", pageSize, hostarch.PageSize)
	}
	var result Chunk
	copy(result.Logical.Allocator[:], data[24:40])
	result.Logical.Sequence = binary.LittleEndian.Uint64(data[40:48])
	if result.Logical.Allocator == (pgalloc.LogicalAllocatorID{}) {
		return Chunk{}, errors.New("memory chunk has zero logical allocator ID")
	}
	var valid, zero [32]byte
	copy(valid[:], data[48:80])
	copy(zero[:], data[80:112])
	for i := range zero {
		if zero[i]&^valid[i] != 0 {
			return Chunk{}, errors.New("memory chunk marks an invalid slot as zero")
		}
	}
	validPages := 0
	zeroPages := 0
	for slot := 0; slot < PagesPerChunk; slot++ {
		if hasBit(&valid, uint8(slot)) {
			validPages++
		}
		if hasBit(&zero, uint8(slot)) {
			zeroPages++
		}
	}
	if validPages == 0 {
		return Chunk{}, errors.New("memory chunk has no valid pages")
	}
	metadataEnd := headerBytes + validPages*entryBytes
	payloadEnd := metadataEnd + (validPages-zeroPages)*hostarch.PageSize
	if payloadEnd != len(data) {
		return Chunk{}, fmt.Errorf("memory chunk has %d bytes, expected %d", len(data), payloadEnd)
	}
	if cap(pages) < validPages {
		pages = make([]Page, 0, validPages)
	}
	result.Pages = pages[:0]
	offset := headerBytes
	payloadOffset := metadataEnd
	for slot := 0; slot < PagesPerChunk; slot++ {
		if !hasBit(&valid, uint8(slot)) {
			continue
		}
		if gotSlot := data[offset]; gotSlot != byte(slot) {
			return Chunk{}, fmt.Errorf("memory chunk entry slot is %d, want %d", gotSlot, slot)
		}
		page := Page{Slot: uint8(slot), Zero: hasBit(&zero, uint8(slot))}
		copy(page.Version.Allocator[:], data[offset+1:offset+17])
		page.Version.Sequence = binary.LittleEndian.Uint64(data[offset+17 : offset+25])
		if page.Version.Allocator == (pgalloc.LogicalAllocatorID{}) {
			return Chunk{}, fmt.Errorf("memory chunk slot %d has zero version allocator ID", slot)
		}
		offset += entryBytes
		if !page.Zero {
			page.Data = data[payloadOffset : payloadOffset+hostarch.PageSize : payloadOffset+hostarch.PageSize]
			payloadOffset += hostarch.PageSize
		}
		result.Pages = append(result.Pages, page)
	}
	return result, nil
}

// Read decodes one bounded chunk stream.
func Read(reader io.Reader) (Chunk, error) {
	const maxEncodedBytes = headerBytes + PagesPerChunk*entryBytes + PagesPerChunk*hostarch.PageSize
	data, err := io.ReadAll(io.LimitReader(reader, maxEncodedBytes+1))
	if err != nil {
		return Chunk{}, err
	}
	if len(data) > maxEncodedBytes {
		return Chunk{}, errors.New("TTC memory chunk exceeds maximum encoded size")
	}
	return Decode(data)
}
