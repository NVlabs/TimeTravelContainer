// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ttcremote

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"

	"gvisor.dev/gvisor/pkg/sentry/memmap"
	"gvisor.dev/gvisor/pkg/sentry/pgalloc"
)

const (
	// sessionMetadataVersion 3 added each binding's flags: version 2's
	// bindings were all of base pages.
	sessionMetadataVersion = 3
	sessionMetadataHeader  = 32
	sessionMetadataDigest  = sha256.Size
	sessionLoadRangeBytes  = 24
	sessionBindingBytes    = 80
)

// sessionBindingHuge marks, in a binding's flags, the binding of a 2 MiB page;
// see pgalloc.CapturedPageBinding.Huge.
const sessionBindingHuge = 1

var sessionMetadataMagic = [4]byte{'T', 'T', 'C', 'M'}

// SessionMetadata is the portable, non-page portion of a distributed fork.
// KernelMetadata is loaded by state.Load; AllocatorMetadata reconstructs the
// target MemoryFile; LoadRanges map the packed source stream into that file.
type SessionMetadata struct {
	FamilyID          string
	SourceBranchID    string
	TargetBranchID    string
	KernelMetadata    []byte
	AllocatorMetadata []byte
	LoadRanges        []pgalloc.RemoteLoadRange
	// MemoryBindings describe allocator-wide page identities in the same packed
	// stream as LoadRanges. They let an existing family relocate and reuse
	// identical resident chunks without importing a second allocator.
	MemoryBindings []pgalloc.CapturedPageBinding
}

// SessionMetadataLimits bounds allocations made while decoding an untrusted
// peer envelope.
type SessionMetadataLimits struct {
	MaxTotalBytes     uint64
	MaxKernelBytes    uint64
	MaxAllocatorBytes uint64
	MaxLoadRanges     uint32
}

// SessionMetadataLimitsFor returns the limits to decode an envelope of size
// bytes under: no field larger than the envelope, and no more load ranges or
// memory bindings than it has room for, so that what decoding allocates is
// bounded by what the peer sent. A fixed count of 1<<20 refused the fork of
// any family of more than 4 GiB, as an envelope binds each page.
func SessionMetadataLimitsFor(size uint64) SessionMetadataLimits {
	return SessionMetadataLimits{
		MaxTotalBytes: size, MaxKernelBytes: size, MaxAllocatorBytes: size,
		MaxLoadRanges: uint32(min(size/sessionLoadRangeBytes, math.MaxUint32)),
	}
}

// MarshalBinary returns a deterministic, SHA-256-protected wire envelope.
func (m *SessionMetadata) MarshalBinary() ([]byte, error) {
	strings := []string{m.FamilyID, m.SourceBranchID, m.TargetBranchID}
	for _, value := range strings {
		if len(value) > int(^uint16(0)) {
			return nil, errors.New("distributed branch identity exceeds 65535 bytes")
		}
	}
	if uint64(len(m.KernelMetadata)) > uint64(^uint32(0)) || uint64(len(m.AllocatorMetadata)) > uint64(^uint32(0)) || uint64(len(m.LoadRanges)) > uint64(^uint32(0)) || uint64(len(m.MemoryBindings)) > uint64(^uint32(0)) {
		return nil, errors.New("distributed metadata field exceeds protocol limit")
	}
	// The body is encoded in place: an envelope binds each page of the
	// family, 80 bytes for each 4 KiB, which encoding each field with its
	// own call made the bulk of a capture's time with its source paused.
	bodyLen := len(m.KernelMetadata) + len(m.AllocatorMetadata) +
		len(m.LoadRanges)*sessionLoadRangeBytes + len(m.MemoryBindings)*sessionBindingBytes
	for _, value := range strings {
		bodyLen += 2 + len(value)
	}
	encoded := make([]byte, sessionMetadataHeader+bodyLen+sessionMetadataDigest)
	body := encoded[sessionMetadataHeader : sessionMetadataHeader+bodyLen]
	off := 0
	for _, value := range strings {
		binary.BigEndian.PutUint16(body[off:], uint16(len(value)))
		off += 2
		off += copy(body[off:], value)
	}
	off += copy(body[off:], m.KernelMetadata)
	off += copy(body[off:], m.AllocatorMetadata)
	for _, load := range m.LoadRanges {
		if !load.Target.WellFormed() || load.Target.Length() == 0 {
			return nil, fmt.Errorf("invalid remote load range %+v", load)
		}
		encodedLoad := body[off : off+sessionLoadRangeBytes]
		binary.BigEndian.PutUint64(encodedLoad[0:], load.Target.Start)
		binary.BigEndian.PutUint64(encodedLoad[8:], load.Target.End)
		binary.BigEndian.PutUint64(encodedLoad[16:], load.StreamOffset)
		off += sessionLoadRangeBytes
	}
	for i := range m.MemoryBindings {
		binding := &m.MemoryBindings[i]
		if binding.ResourceID.Ok() || binding.References == 0 || binding.Page.Allocator == (pgalloc.LogicalAllocatorID{}) || binding.Version.Allocator == (pgalloc.LogicalAllocatorID{}) {
			return nil, fmt.Errorf("invalid distributed memory binding %+v", *binding)
		}
		encodedBinding := body[off : off+sessionBindingBytes]
		binary.BigEndian.PutUint64(encodedBinding[0:], binding.OldOffset)
		binary.BigEndian.PutUint64(encodedBinding[8:], binding.StreamOffset)
		binary.BigEndian.PutUint64(encodedBinding[16:], binding.References)
		copy(encodedBinding[24:40], binding.Page.Allocator[:])
		binary.BigEndian.PutUint64(encodedBinding[40:], binding.Page.Sequence)
		copy(encodedBinding[48:64], binding.Version.Allocator[:])
		binary.BigEndian.PutUint64(encodedBinding[64:], binding.Version.Sequence)
		var flags uint64
		if binding.Huge {
			flags |= sessionBindingHuge
		}
		binary.BigEndian.PutUint64(encodedBinding[72:], flags)
		off += sessionBindingBytes
	}
	copy(encoded[:4], sessionMetadataMagic[:])
	binary.BigEndian.PutUint16(encoded[4:6], sessionMetadataVersion)
	binary.BigEndian.PutUint32(encoded[8:12], uint32(len(m.KernelMetadata)))
	binary.BigEndian.PutUint32(encoded[12:16], uint32(len(m.AllocatorMetadata)))
	binary.BigEndian.PutUint32(encoded[16:20], uint32(len(m.LoadRanges)))
	binary.BigEndian.PutUint64(encoded[20:28], uint64(bodyLen))
	binary.BigEndian.PutUint32(encoded[28:32], uint32(len(m.MemoryBindings)))
	digest := sha256.Sum256(encoded[:len(encoded)-sessionMetadataDigest])
	copy(encoded[len(encoded)-sessionMetadataDigest:], digest[:])
	return encoded, nil
}

// UnmarshalSessionMetadata validates and decodes a portable session envelope.
func UnmarshalSessionMetadata(encoded []byte, limits SessionMetadataLimits) (*SessionMetadata, error) {
	if len(encoded) < sessionMetadataHeader+sessionMetadataDigest || uint64(len(encoded)) > limits.MaxTotalBytes {
		return nil, errors.New("distributed metadata size is outside configured limits")
	}
	if !bytes.Equal(encoded[:4], sessionMetadataMagic[:]) || binary.BigEndian.Uint16(encoded[4:6]) != sessionMetadataVersion {
		return nil, errors.New("invalid distributed metadata magic or version")
	}
	if encoded[6] != 0 || encoded[7] != 0 {
		return nil, errors.New("distributed metadata reserved fields are nonzero")
	}
	kernelLen := uint64(binary.BigEndian.Uint32(encoded[8:12]))
	allocatorLen := uint64(binary.BigEndian.Uint32(encoded[12:16]))
	rangeCount := binary.BigEndian.Uint32(encoded[16:20])
	bindingCount := binary.BigEndian.Uint32(encoded[28:32])
	bodyLen := binary.BigEndian.Uint64(encoded[20:28])
	if kernelLen > limits.MaxKernelBytes || allocatorLen > limits.MaxAllocatorBytes || rangeCount > limits.MaxLoadRanges || bindingCount > limits.MaxLoadRanges ||
		bodyLen != uint64(len(encoded)-sessionMetadataHeader-sessionMetadataDigest) {
		return nil, errors.New("distributed metadata fields exceed configured limits or size is inconsistent")
	}
	want := sha256.Sum256(encoded[:len(encoded)-sessionMetadataDigest])
	if !bytes.Equal(want[:], encoded[len(encoded)-sessionMetadataDigest:]) {
		return nil, errors.New("distributed metadata digest mismatch")
	}
	// The body is decoded in place, as MarshalBinary encodes it.
	body := encoded[sessionMetadataHeader : len(encoded)-sessionMetadataDigest]
	readString := func() (string, error) {
		if len(body) < 2 {
			return "", io.ErrUnexpectedEOF
		}
		length := int(binary.BigEndian.Uint16(body))
		if len(body) < 2+length {
			return "", io.ErrUnexpectedEOF
		}
		value := string(body[2 : 2+length])
		body = body[2+length:]
		return value, nil
	}
	m := &SessionMetadata{}
	var err error
	if m.FamilyID, err = readString(); err != nil {
		return nil, err
	}
	if m.SourceBranchID, err = readString(); err != nil {
		return nil, err
	}
	if m.TargetBranchID, err = readString(); err != nil {
		return nil, err
	}
	// The rest of the body is fixed-size fields, which this bounds.
	if kernelLen+allocatorLen+uint64(rangeCount)*sessionLoadRangeBytes+uint64(bindingCount)*sessionBindingBytes != uint64(len(body)) {
		return nil, errors.New("distributed metadata payload layout is inconsistent")
	}
	m.KernelMetadata = append([]byte{}, body[:kernelLen]...)
	body = body[kernelLen:]
	m.AllocatorMetadata = append([]byte{}, body[:allocatorLen]...)
	body = body[allocatorLen:]
	m.LoadRanges = make([]pgalloc.RemoteLoadRange, rangeCount)
	for i := range m.LoadRanges {
		encodedLoad := body[:sessionLoadRangeBytes]
		body = body[sessionLoadRangeBytes:]
		m.LoadRanges[i] = pgalloc.RemoteLoadRange{
			Target: memmap.FileRange{
				Start: binary.BigEndian.Uint64(encodedLoad[0:]),
				End:   binary.BigEndian.Uint64(encodedLoad[8:]),
			},
			StreamOffset: binary.BigEndian.Uint64(encodedLoad[16:]),
		}
		if !m.LoadRanges[i].Target.WellFormed() || m.LoadRanges[i].Target.Length() == 0 {
			return nil, errors.New("distributed metadata contains invalid load range")
		}
	}
	m.MemoryBindings = make([]pgalloc.CapturedPageBinding, bindingCount)
	for i := range m.MemoryBindings {
		binding := &m.MemoryBindings[i]
		encodedBinding := body[:sessionBindingBytes]
		body = body[sessionBindingBytes:]
		binding.OldOffset = binary.BigEndian.Uint64(encodedBinding[0:])
		binding.StreamOffset = binary.BigEndian.Uint64(encodedBinding[8:])
		binding.References = binary.BigEndian.Uint64(encodedBinding[16:])
		copy(binding.Page.Allocator[:], encodedBinding[24:40])
		binding.Page.Sequence = binary.BigEndian.Uint64(encodedBinding[40:])
		copy(binding.Version.Allocator[:], encodedBinding[48:64])
		binding.Version.Sequence = binary.BigEndian.Uint64(encodedBinding[64:])
		flags := binary.BigEndian.Uint64(encodedBinding[72:])
		binding.Huge = flags&sessionBindingHuge != 0
		if binding.References == 0 || binding.Page.Allocator == (pgalloc.LogicalAllocatorID{}) || binding.Version.Allocator == (pgalloc.LogicalAllocatorID{}) ||
			flags&^sessionBindingHuge != 0 || (binding.Huge && !pgalloc.ValidHugePageBinding(binding)) {
			return nil, errors.New("distributed metadata contains invalid memory binding")
		}
		binding.Chunk, binding.Slot = binding.Page.Chunk()
	}
	return m, nil
}
