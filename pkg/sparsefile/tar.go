// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package sparsefile

import (
	"archive/tar"
	"bytes"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
)

// gnuSparsePrefix begins the PAX records of GNU's sparse formats.
const gnuSparsePrefix = "GNU.sparse."

// blockSize is the size of a tar block.
const blockSize = 512

// maxMapSize is the most that a sparse member's map takes, padded: Go's
// archive/tar refuses a member whose map takes more (errSparseTooLong).
const maxMapSize = 1 << 20

// maxMapEntries is the most entries that a map of maxMapSize holds: an
// entry is two numbers of at most 19 digits, each ended by a newline, and
// the count before them takes at most 20 bytes.
const maxMapEntries = (maxMapSize - 20) / 40

// extentLimit is the most extents of data that a sparse member's map lists:
// its last entry may be one more, at the file's end. Tests lower it.
var extentLimit = maxMapEntries - 1

// IsTarSparse returns whether header is of a sparse member, whose holes a
// tar.Reader reads as zeros.
func IsTarSparse(header *tar.Header) bool {
	if header.Typeflag == tar.TypeGNUSparse {
		return true
	}
	for key := range header.PAXRecords {
		if strings.HasPrefix(key, gnuSparsePrefix) {
			return true
		}
	}
	return false
}

// WriteTar writes a regular file to the archive that tw writes to w: the
// member of header, with header.Size bytes of file from its start. If info,
// the file's, says that it may have holes, and its holes total MinHoles or
// more, the member is a sparse one, in GNU's PAX format 1.0, which holds only
// the file's extents of data and their map; otherwise tw writes it as any
// other. The archive's readers that know the format, as Go's archive/tar,
// GNU tar and bsdtar do, read the file whole, its holes as zeros. WriteTar
// reads file at offsets, and moves its offset.
func WriteTar(tw *tar.Writer, w io.Writer, header *tar.Header, file *os.File, info fs.FileInfo) error {
	// A file shorter than its member fails as the copy of it would.
	if header.Typeflag == tar.TypeReg && info.Size() >= header.Size && MayHaveHoles(info) {
		extents, err := DataExtents(file, header.Size)
		if err != nil {
			return err
		}
		extents = limitExtents(extents, extentLimit)
		if HoleBytes(extents, header.Size) >= MinHoles {
			// The previous member ends, padded, where this one begins.
			if err := tw.Flush(); err != nil {
				return err
			}
			return writeSparseMember(w, header, extents, file)
		}
	}
	if err := tw.WriteHeader(header); err != nil {
		return err
	}
	_, err := io.CopyN(tw, io.NewSectionReader(file, 0, header.Size), header.Size)
	return err
}

// writeSparseMember writes the sparse member of header, a regular file, whose
// extents of data, in order, are those of file.
func writeSparseMember(w io.Writer, header *tar.Header, extents []Extent, file io.ReaderAt) error {
	size := header.Size
	// The member's data is the map, padded to a block, then the extents of
	// data. GNU tar ends the map of a file that ends in a hole with an
	// extent of no data at its end, and so does this.
	entries := extents
	if n := len(extents); n == 0 || extents[n-1].End() < size {
		entries = append(slices.Clip(extents), Extent{Offset: size})
	}
	sparseMap := encodeSparseMap(entries)
	physical := int64(len(sparseMap))
	for _, e := range extents {
		physical += e.Length
	}

	// The member's header is the one that tar.Writer gives a regular file of
	// the member's size, named as GNU tar names a sparse file's member, so
	// that a reader that does not know the format extracts its data apart
	// rather than in the file's place. tar.Writer leaves out records of
	// GNU's sparse formats, which the PAX header written here holds besides
	// the records it chose.
	member := *header
	member.Name = sparseMemberName(header.Name)
	member.Size = physical
	member.Format = tar.FormatPAX
	member.PAXRecords = nil
	for key, value := range header.PAXRecords {
		if key == "path" || key == "size" || strings.HasPrefix(key, gnuSparsePrefix) {
			continue
		}
		if member.PAXRecords == nil {
			member.PAXRecords = make(map[string]string, len(header.PAXRecords))
		}
		member.PAXRecords[key] = value
	}
	var encoded bytes.Buffer
	if err := tar.NewWriter(&encoded).WriteHeader(&member); err != nil {
		return err
	}
	chosen, err := tar.NewReader(bytes.NewReader(encoded.Bytes())).Next()
	if err != nil {
		return fmt.Errorf("reading back the header of sparse member %q: %w", header.Name, err)
	}
	records := make(map[string]string, len(chosen.PAXRecords)+4)
	for key, value := range chosen.PAXRecords {
		records[key] = value
	}
	// The name is the file's in the sparse format's own record.
	delete(records, "path")
	records[gnuSparsePrefix+"major"] = "1"
	records[gnuSparsePrefix+"minor"] = "0"
	records[gnuSparsePrefix+"name"] = header.Name
	records[gnuSparsePrefix+"realsize"] = strconv.FormatInt(size, 10)
	paxData := encodePAXRecords(records)
	paxHeader, err := paxHeaderBlock(int64(len(paxData)))
	if err != nil {
		return err
	}
	ustar := encoded.Bytes()[encoded.Len()-blockSize:]
	for _, b := range [][]byte{paxHeader, paxData, make([]byte, padding(int64(len(paxData)))), ustar, sparseMap} {
		if _, err := w.Write(b); err != nil {
			return err
		}
	}
	for _, e := range extents {
		if _, err := io.CopyN(w, io.NewSectionReader(file, e.Offset, e.Length), e.Length); err != nil {
			return fmt.Errorf("writing sparse member %q: %w", header.Name, err)
		}
	}
	_, err = w.Write(make([]byte, padding(physical)))
	return err
}

// encodeSparseMap returns the map of a sparse member whose entries are
// entries, padded to a block, as the member's data begins with it.
func encodeSparseMap(entries []Extent) []byte {
	sparseMap := strconv.AppendInt(nil, int64(len(entries)), 10)
	sparseMap = append(sparseMap, '\n')
	for _, e := range entries {
		sparseMap = strconv.AppendInt(sparseMap, e.Offset, 10)
		sparseMap = append(sparseMap, '\n')
		sparseMap = strconv.AppendInt(sparseMap, e.Length, 10)
		sparseMap = append(sparseMap, '\n')
	}
	return append(sparseMap, make([]byte, padding(int64(len(sparseMap))))...)
}

// limitExtents returns extents, in order, merged across their smallest holes
// until at most limit, at least one, remain: the zeros of a hole merged
// across are data of the merged extent.
func limitExtents(extents []Extent, limit int) []Extent {
	if len(extents) <= limit {
		return extents
	}
	last := extents[len(extents)-1]
	if limit <= 1 {
		return []Extent{{Offset: extents[0].Offset, Length: last.End() - extents[0].Offset}}
	}
	holes := make([]int64, len(extents)-1)
	for i := range holes {
		holes[i] = extents[i+1].Offset - extents[i].End()
	}
	// The limit-1 largest holes stay: every hole larger than the smallest
	// of them, and as many holes of its size as it takes.
	sorted := slices.Clone(holes)
	slices.Sort(sorted)
	kept := sorted[len(sorted)-(limit-1):]
	smallest := kept[0]
	ofSmallest := 0
	for ofSmallest < len(kept) && kept[ofSmallest] == smallest {
		ofSmallest++
	}
	merged := make([]Extent, 0, limit)
	merged = append(merged, extents[0])
	for i, hole := range holes {
		next := extents[i+1]
		if hole > smallest || (hole == smallest && ofSmallest > 0) {
			if hole == smallest {
				ofSmallest--
			}
			merged = append(merged, next)
			continue
		}
		previous := &merged[len(merged)-1]
		previous.Length = next.End() - previous.Offset
	}
	return merged
}

// sparseMemberName returns the name under which GNU tar archives the sparse
// file name, in the format's own record.
func sparseMemberName(name string) string {
	return path.Join(path.Dir(name), "GNUSparseFile.0", path.Base(name))
}

// padding returns how many bytes pad size bytes to a whole block.
func padding(size int64) int64 {
	return -size & (blockSize - 1)
}

// encodePAXRecords returns records as the data of a PAX extended header, in
// the order of their keys, as tar.Writer writes them.
func encodePAXRecords(records map[string]string) []byte {
	keys := make([]string, 0, len(records))
	for key := range records {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	var data []byte
	for _, key := range keys {
		// "%d %s=%s\n", the length counting its own digits.
		body := " " + key + "=" + records[key] + "\n"
		length := len(body) + len(strconv.Itoa(len(body)))
		if len(strconv.Itoa(length)) > len(strconv.Itoa(len(body))) {
			length++
		}
		data = strconv.AppendInt(data, int64(length), 10)
		data = append(data, body...)
	}
	return data
}

// The offsets in a tar header block of its checksum and its type.
const (
	checksumOffset = 148
	checksumLength = 8
	typeflagOffset = 156
)

// paxHeaderBlock returns the header block of a PAX extended header of size
// bytes of records. tar.Writer does not write one on its own, so this is the
// block it writes for a regular file of that size, retyped.
func paxHeaderBlock(size int64) ([]byte, error) {
	var encoded bytes.Buffer
	if err := tar.NewWriter(&encoded).WriteHeader(&tar.Header{
		Typeflag: tar.TypeReg, Name: "PaxHeaders.0/GNUSparseFile.0", Mode: 0644, Size: size, Format: tar.FormatUSTAR,
	}); err != nil {
		return nil, err
	}
	block := encoded.Bytes()
	if len(block) != blockSize {
		return nil, fmt.Errorf("PAX header block has %d bytes", len(block))
	}
	block[typeflagOffset] = tar.TypeXHeader
	for i := checksumOffset; i < checksumOffset+checksumLength; i++ {
		block[i] = ' '
	}
	var sum int64
	for _, c := range block {
		sum += int64(c)
	}
	// Six octal digits, a NUL and a space, as tar.Writer writes them.
	copy(block[checksumOffset:checksumOffset+checksumLength], fmt.Sprintf("%06o\x00 ", sum))
	return block, nil
}
