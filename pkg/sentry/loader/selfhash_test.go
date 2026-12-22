// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package loader

import (
	"bytes"
	"debug/elf"
	"encoding/binary"
	"io"
	"testing"

	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/usermem"
)

// bytesFile is a fullReader of an ELF file in memory.
type bytesFile []byte

// ReadFull implements fullReader.ReadFull.
func (b bytesFile) ReadFull(ctx context.Context, dst usermem.IOSequence, offset int64) (int64, error) {
	if offset < 0 || offset >= int64(len(b)) {
		return 0, io.EOF
	}
	n, err := dst.CopyOut(ctx, b[offset:])
	if err == nil && int64(n) < dst.NumBytes() {
		err = io.ErrUnexpectedEOF
	}
	return int64(n), err
}

// elfWithSections returns an ELF file of a program header and the given
// sections, with their names in a last section of names. change, if not nil,
// alters the ELF header and section headers before they are written.
func elfWithSections(t *testing.T, names []string, change func(*elf.Header64, []elf.Section64)) bytesFile {
	t.Helper()
	strtab := []byte{0}
	sections := []elf.Section64{{}}
	for _, name := range append(names, ".shstrtab") {
		sections = append(sections, elf.Section64{Name: uint32(len(strtab)), Type: uint32(elf.SHT_PROGBITS)})
		strtab = append(append(strtab, name...), 0)
	}
	const headerSize, progSize, sectionSize = 64, 56, 64
	strtabSection := &sections[len(sections)-1]
	strtabSection.Type = uint32(elf.SHT_STRTAB)
	strtabSection.Off = headerSize + progSize
	strtabSection.Size = uint64(len(strtab))
	hdr := elf.Header64{
		Type: uint16(elf.ET_EXEC), Machine: uint16(elf.EM_X86_64), Version: uint32(elf.EV_CURRENT),
		Phoff: headerSize, Shoff: headerSize + progSize + uint64(len(strtab)), Ehsize: headerSize,
		Phentsize: progSize, Phnum: 1, Shentsize: sectionSize,
		Shnum: uint16(len(sections)), Shstrndx: uint16(len(sections) - 1),
	}
	copy(hdr.Ident[:], elf.ELFMAG)
	hdr.Ident[elf.EI_CLASS] = byte(elf.ELFCLASS64)
	hdr.Ident[elf.EI_DATA] = byte(elf.ELFDATA2LSB)
	hdr.Ident[elf.EI_VERSION] = byte(elf.EV_CURRENT)
	if change != nil {
		change(&hdr, sections)
	}
	var file bytes.Buffer
	if err := binary.Write(&file, binary.LittleEndian, &hdr); err != nil {
		t.Fatal(err)
	}
	prog := elf.Prog64{Type: uint32(elf.PT_LOAD), Flags: uint32(elf.PF_R | elf.PF_X), Align: 1 << 12}
	if err := binary.Write(&file, binary.LittleEndian, &prog); err != nil {
		t.Fatal(err)
	}
	file.Write(strtab)
	if err := binary.Write(&file, binary.LittleEndian, sections); err != nil {
		t.Fatal(err)
	}
	return file.Bytes()
}

func TestHasSectionNamed(t *testing.T) {
	ctx := context.Background()
	whole := elfWithSections(t, []string{SelfHashSection}, nil)
	for _, test := range []struct {
		name   string
		file   bytesFile
		answer bool
	}{
		{"ClickHouse", elfWithSections(t, []string{".text", SelfHashSection, ".data"}, nil), true},
		{"without the section", elfWithSections(t, []string{".text", ".data"}, nil), false},
		{"a longer name", elfWithSections(t, []string{SelfHashSection + "x"}, nil), false},
		{"a shorter name", elfWithSections(t, []string{SelfHashSection[1:]}, nil), false},
		{"no section headers", elfWithSections(t, []string{SelfHashSection}, func(hdr *elf.Header64, _ []elf.Section64) {
			hdr.Shoff, hdr.Shnum, hdr.Shstrndx = 0, 0, 0
		}), false},
		{"section headers past the end", elfWithSections(t, []string{SelfHashSection}, func(hdr *elf.Header64, _ []elf.Section64) {
			hdr.Shoff = 1 << 40
		}), false},
		{"names section out of range", elfWithSections(t, []string{SelfHashSection}, func(hdr *elf.Header64, _ []elf.Section64) {
			hdr.Shstrndx = hdr.Shnum
		}), false},
		{"names section of another type", elfWithSections(t, []string{SelfHashSection}, func(_ *elf.Header64, sections []elf.Section64) {
			sections[len(sections)-1].Type = uint32(elf.SHT_PROGBITS)
		}), false},
		{"names section too large", elfWithSections(t, []string{SelfHashSection}, func(_ *elf.Header64, sections []elf.Section64) {
			sections[len(sections)-1].Size = maxSectionNamesLength + 1
		}), false},
		{"names past the end", elfWithSections(t, []string{SelfHashSection}, func(_ *elf.Header64, sections []elf.Section64) {
			sections[len(sections)-1].Off = 1 << 40
		}), false},
		{"section headers of another size", elfWithSections(t, []string{SelfHashSection}, func(hdr *elf.Header64, _ []elf.Section64) {
			hdr.Shentsize = 40
		}), false},
		{"truncated in the names' section header", whole[:len(whole)-1], false},
	} {
		// Exec gives hasSectionNamed where parseHeader found the section
		// headers.
		info, err := parseHeader(ctx, test.file)
		if err != nil {
			t.Errorf("%s: parseHeader: %v", test.name, err)
			continue
		}
		if got := hasSectionNamed(ctx, test.file, info.sections, SelfHashSection); got != test.answer {
			t.Errorf("%s: hasSectionNamed = %t, want %t", test.name, got, test.answer)
		}
	}
}
