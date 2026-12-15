// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package loader

import (
	"bytes"
	"debug/elf"

	"gvisor.dev/gvisor/pkg/abi/linux"
	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/usermem"
)

// SelfHashSection is the section in which ClickHouse keeps a hash of its
// own code, which it checks at start against the code it reads from its
// mapping of its executable. Under systrap, whose syscall patches change that
// code, the check fails, and ClickHouse refuses to start unless its
// configuration sets skip_binary_checksum_checks.
const SelfHashSection = ".clickhouse.hash"

// maxSectionNamesLength bounds what hasSectionNamed reads: a file with more
// section names than that has none of the section.
const maxSectionNamesLength = 1 << 16

// hasSectionNamed reports whether the ELF file f has a section of the given
// name. It reads the ELF header, the section header of the section names, and
// the section names, and nothing else. A file that it cannot read so, or
// whose section headers are malformed, has none.
func hasSectionNamed(ctx context.Context, f fullReader, name string) bool {
	var hdr linux.ElfHeader64
	hdrBuf := make([]byte, header64Size)
	if _, err := f.ReadFull(ctx, usermem.BytesIOSequence(hdrBuf), 0); err != nil {
		return false
	}
	hdr.UnmarshalUnsafe(hdrBuf)
	var section linux.ElfSection64
	// A file of more sections than its header can count (Shnum 0, and
	// Shstrndx SHN_XINDEX) has its counts in its first section header, which
	// no executable needs.
	if hdr.Shoff == 0 || int(hdr.Shentsize) != section.SizeBytes() ||
		hdr.Shnum == 0 || hdr.Shstrndx == 0 || hdr.Shstrndx >= hdr.Shnum {
		return false
	}
	sectionBuf := make([]byte, section.SizeBytes())
	offset := hdr.Shoff + uint64(hdr.Shstrndx)*uint64(hdr.Shentsize)
	if offset < hdr.Shoff || offset > 1<<62 {
		return false
	}
	if _, err := f.ReadFull(ctx, usermem.BytesIOSequence(sectionBuf), int64(offset)); err != nil {
		return false
	}
	section.UnmarshalUnsafe(sectionBuf)
	if section.Type != uint32(elf.SHT_STRTAB) || section.Size == 0 ||
		section.Size > maxSectionNamesLength || section.Off > 1<<62 {
		return false
	}
	names := make([]byte, section.Size)
	if _, err := f.ReadFull(ctx, usermem.BytesIOSequence(names), int64(section.Off)); err != nil {
		return false
	}
	// The names are NUL-terminated, and the first is the empty name, so that
	// every name follows a NUL. An executable's table holds section names
	// alone (ClickHouse's: 486 bytes); one that also held symbol names could
	// at worst cause a warning that was not needed.
	return bytes.Contains(names, []byte("\x00"+name+"\x00"))
}
