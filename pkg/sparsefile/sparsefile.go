// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package sparsefile keeps the holes of the sparse files that TTC copies and
// archives. It finds a file's extents of data, copies a file or a stream
// without writing its holes, makes holes of a written file's pages of zeros,
// and writes the tar members, in GNU's PAX sparse format 1.0, that hold only
// a file's data and the map of it.
package sparsefile

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// Extent is Length bytes of a file from Offset.
type Extent struct {
	Offset, Length int64
}

// End returns where the extent ends.
func (e Extent) End() int64 {
	return e.Offset + e.Length
}

// PageSize is the granularity at which Copy and PunchZeros find zeros.
const PageSize = 4096

// MinHoles is the least that a file's holes total for this package to copy
// or archive the file without them: below it, a sparse tar member's headers
// and map would take about as much as the zeros they save.
const MinHoles = 64 << 10

// copyBufferSize is the size of the buffers that copies use.
const copyBufferSize = 1 << 20

// MayHaveHoles returns whether the regular file that info describes may have
// holes of MinHoles or more: whether it has that many fewer bytes of blocks
// than its size, when info says.
func MayHaveHoles(info fs.FileInfo) bool {
	if !info.Mode().IsRegular() || info.Size() < MinHoles {
		return false
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		return int64(stat.Blocks)*512 <= info.Size()-MinHoles
	}
	return true
}

// DataExtents returns the extents of data among the first size bytes of
// file, as SEEK_DATA and SEEK_HOLE find them: all of them, if the file system
// cannot tell holes. It moves the file's offset.
func DataExtents(file *os.File, size int64) ([]Extent, error) {
	var extents []Extent
	fd := int(file.Fd())
	for offset := int64(0); offset < size; {
		data, err := unix.Seek(fd, offset, unix.SEEK_DATA)
		switch {
		case errors.Is(err, unix.ENXIO):
			// No data at or after offset.
			return extents, nil
		case errors.Is(err, unix.EINVAL):
			// The file system cannot tell holes: the rest is data.
			return append(extents, Extent{Offset: offset, Length: size - offset}), nil
		case err != nil:
			return nil, err
		}
		if data >= size {
			return extents, nil
		}
		hole, err := unix.Seek(fd, data, unix.SEEK_HOLE)
		if err != nil {
			return nil, err
		}
		hole = min(hole, size)
		if hole <= data {
			// The file changed under us: take the rest as data.
			return append(extents, Extent{Offset: data, Length: size - data}), nil
		}
		extents = append(extents, Extent{Offset: data, Length: hole - data})
		offset = hole
	}
	return extents, nil
}

// HoleBytes returns how many of size bytes extents leave out.
func HoleBytes(extents []Extent, size int64) int64 {
	holes := size
	for _, e := range extents {
		holes -= e.Length
	}
	return holes
}

// CopyFile copies the size bytes of source, a file with holes, to
// destination, an empty file, and leaves a hole of destination wherever
// source has one. It reads and writes at offsets.
func CopyFile(destination, source *os.File, size int64) error {
	extents, err := DataExtents(source, size)
	if err != nil {
		return err
	}
	buffer := make([]byte, min(copyBufferSize, max(size, 1)))
	var dataEnd int64
	for _, e := range extents {
		for offset := e.Offset; offset < e.End(); {
			n, err := source.ReadAt(buffer[:min(int64(len(buffer)), e.End()-offset)], offset)
			if n > 0 {
				if _, err := destination.WriteAt(buffer[:n], offset); err != nil {
					return err
				}
				offset += int64(n)
			}
			if err != nil {
				if errors.Is(err, io.EOF) {
					// The file shrank as it was copied.
					return io.ErrUnexpectedEOF
				}
				return err
			}
		}
		// The gap before the extent, which APFS allocated as the extent's
		// write skipped it: it is past the end until the write.
		punchGap(destination, dataEnd, e.Offset-dataEnd)
		dataEnd = e.End()
	}
	if err := destination.Truncate(size); err != nil {
		return err
	}
	punchGap(destination, dataEnd, size-dataEnd)
	return nil
}

var zeroPage [PageSize]byte

// Copy copies exactly length bytes of source to file, an empty file, from
// its start, and leaves a hole wherever a page of them is all zeros. It
// returns how many bytes it read from source.
func Copy(file *os.File, source io.Reader, length int64) (int64, error) {
	buffer := make([]byte, min(copyBufferSize, max(length, 1)))
	var offset, dataEnd int64
	for offset < length {
		n, err := io.ReadFull(source, buffer[:min(int64(len(buffer)), length-offset)])
		if err != nil {
			if errors.Is(err, io.ErrUnexpectedEOF) {
				err = io.EOF
			}
			return offset + int64(n), err
		}
		for start := 0; start < n; {
			end := min(start+PageSize, n)
			if bytes.Equal(buffer[start:end], zeroPage[:end-start]) {
				start = end
				continue
			}
			for end < n {
				next := min(end+PageSize, n)
				if bytes.Equal(buffer[end:next], zeroPage[:next-end]) {
					break
				}
				end = next
			}
			at := offset + int64(start)
			if _, err := file.WriteAt(buffer[start:end], at); err != nil {
				return at, err
			}
			punchGap(file, dataEnd, at-dataEnd)
			dataEnd = offset + int64(end)
			start = end
		}
		offset += int64(n)
	}
	if err := file.Truncate(length); err != nil {
		return offset, err
	}
	punchGap(file, dataEnd, length-dataEnd)
	return offset, nil
}

// PunchZeros makes a hole of each page of zeros among the first size bytes
// of file, which must be open for writing, and returns how many bytes it made
// holes of. Like any write, it sets the file's modification time. A file
// system that cannot punch holes keeps the zeros: they are the same content.
func PunchZeros(file *os.File, size int64) (int64, error) {
	buffer := make([]byte, min(copyBufferSize, max(size, 1)))
	var punched int64
	// The run of whole pages of zeros not yet punched.
	runStart, runEnd := int64(-1), int64(-1)
	// flush punches the run, and returns false if no more can be.
	flush := func() (bool, error) {
		if runStart < 0 {
			return true, nil
		}
		offset, length := runStart, runEnd-runStart
		runStart = -1
		if err := punchHole(file, offset, length); err != nil {
			if errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.ENOTSUP) {
				return false, nil
			}
			return false, err
		}
		punched += length
		return true, nil
	}
	for offset := int64(0); offset < size; {
		n, err := file.ReadAt(buffer[:min(int64(len(buffer)), size-offset)], offset)
		if n == 0 && err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return punched, err
		}
		for start := 0; start < n; start += PageSize {
			end := min(start+PageSize, n)
			page := offset + int64(start)
			if end-start == PageSize && bytes.Equal(buffer[start:end], zeroPage[:]) {
				if runStart < 0 {
					runStart = page
				}
				runEnd = page + PageSize
				continue
			}
			if more, err := flush(); !more {
				return punched, err
			}
		}
		offset += int64(n)
	}
	_, err := flush()
	return punched, err
}
