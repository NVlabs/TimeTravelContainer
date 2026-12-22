// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package loader

import (
	"debug/elf"
	"testing"

	"gvisor.dev/gvisor/pkg/context"
	"gvisor.dev/gvisor/pkg/errors/linuxerr"
	"gvisor.dev/gvisor/pkg/usermem"
)

// countingFile is a bytesFile that counts its reads.
type countingFile struct {
	bytesFile
	reads int
}

// ReadFull implements fullReader.ReadFull.
func (f *countingFile) ReadFull(ctx context.Context, dst usermem.IOSequence, offset int64) (int64, error) {
	f.reads++
	return f.bytesFile.ReadFull(ctx, dst, offset)
}

// errorFile is a file whose reads fail.
type errorFile struct{}

// ReadFull implements fullReader.ReadFull.
func (errorFile) ReadFull(context.Context, usermem.IOSequence, int64) (int64, error) {
	return 0, linuxerr.EIO
}

// TestELFHeaderReads checks how often an exec reads the headers of an ELF
// file, through the file system, before it maps the file: parseHeader reads
// the ELF header and the program headers, once each, and hasSectionNamed,
// which takes the place of the section headers from parseHeader, reads the
// section header of the names and the names.
func TestELFHeaderReads(t *testing.T) {
	ctx := context.Background()
	f := &countingFile{bytesFile: elfWithSections(t, []string{".text", SelfHashSection}, nil)}
	info, err := parseHeader(ctx, f)
	if err != nil {
		t.Fatalf("parseHeader: %v", err)
	}
	if f.reads != 2 {
		t.Errorf("parseHeader read the file %d times, want 2", f.reads)
	}
	f.reads = 0
	if !hasSectionNamed(ctx, f, info.sections, SelfHashSection) {
		t.Errorf("hasSectionNamed = false, want true")
	}
	if f.reads != 2 {
		t.Errorf("hasSectionNamed read the file %d times, want 2", f.reads)
	}
}

// TestParseHeaderRejects checks what parseHeader, which reads the ident with
// the rest of the ELF header, returns for files that are no ELF that loads:
// ENOEXEC for a file too short for the header, whatever its ident, or whose
// ident is not one of an ELF that loads, and the error of a read that fails.
func TestParseHeaderRejects(t *testing.T) {
	ctx := context.Background()
	file := elfWithSections(t, nil, nil)
	if _, err := parseHeader(ctx, file); err != nil {
		t.Fatalf("parseHeader of the whole file: %v", err)
	}
	changed := func(i int, b byte) bytesFile {
		c := append(bytesFile(nil), file...)
		c[i] = b
		return c
	}
	for _, test := range []struct {
		name string
		file fullReader
		want error
	}{
		{"empty", bytesFile{}, linuxerr.ENOEXEC},
		{"shorter than an ident", file[:elf.EI_NIDENT-1], linuxerr.ENOEXEC},
		{"an ident alone", file[:elf.EI_NIDENT], linuxerr.ENOEXEC},
		{"shorter than an ELF header", file[:header64Size-1], linuxerr.ENOEXEC},
		{"not an ELF", changed(0, 'x'), linuxerr.ENOEXEC},
		{"32-bit", changed(elf.EI_CLASS, byte(elf.ELFCLASS32)), linuxerr.ENOEXEC},
		{"big-endian", changed(elf.EI_DATA, byte(elf.ELFDATA2MSB)), linuxerr.ENOEXEC},
		{"another ELF version", changed(elf.EI_VERSION, 2), linuxerr.ENOEXEC},
		{"a failing read", errorFile{}, linuxerr.EIO},
	} {
		if _, err := parseHeader(ctx, test.file); err != test.want {
			t.Errorf("%s: parseHeader = %v, want %v", test.name, err, test.want)
		}
	}
}
