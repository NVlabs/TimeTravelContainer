// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ownership

import (
	"bytes"
	"encoding/json"
	"io"
	"io/fs"
	"math"
	"strings"
	"unicode/utf8"
)

// readAll reads all of r: at once, into a buffer of the size that r has, if
// it is a file or a reader that says. io.ReadAll grew its buffer to the size
// of a 2.8 MB manifest from 512 bytes, copying the manifest twice over.
func readAll(r io.Reader) ([]byte, error) {
	size := 0
	switch sized := r.(type) {
	case interface{ Len() int }:
		size = sized.Len()
	case interface{ Stat() (fs.FileInfo, error) }:
		if info, err := sized.Stat(); err == nil && info.Mode().IsRegular() && info.Size() < math.MaxInt32 {
			size = int(info.Size())
		}
	}
	if size <= 0 {
		return io.ReadAll(r)
	}
	// ReadFrom reads until EOF into at least MinRead bytes it has room
	// for, which is all the room it needs, unless the file has grown.
	var buffer bytes.Buffer
	buffer.Grow(size + bytes.MinRead)
	_, err := buffer.ReadFrom(r)
	return buffer.Bytes(), err
}

// decodeManifest decodes data into m, which is empty, if data is a manifest
// as Write writes one: an object of the version, the entries, and the modes,
// extended attributes, paths held as bytes and inodes if there are any, whose
// keys have no other names or cases, and whose owners are each an object of a
// decimal uid and gid. It reports false for any other data, which
// encoding/json then decodes as before, with m left as it was. A gofer
// decodes its image's manifest each time a sandbox starts, and for the 2.8 MB
// manifest of an image of 29,000 paths, encoding/json took 39 ms of it.
//
// Each path is a substring of data, copied once into a string, and the map of
// the entries is made as large as the manifest's count of them: a string of
// its own for each path, and the map's growth, were most of the decoding.
func decodeManifest(data []byte, m *Manifest) bool {
	var decoded Manifest
	d := manifestDecoder{data: string(data)}
	if !d.consume('{') {
		return false
	}
	if !d.consume('}') {
		for {
			key, ok := d.str()
			if !ok || !d.consume(':') {
				return false
			}
			switch key {
			case "version":
				version, ok := d.uint32()
				if !ok || version > math.MaxInt32 {
					return false
				}
				decoded.Version = int(version)
			case "entries":
				if decoded.Entries == nil {
					// Write writes three colons for each entry, the path's,
					// its uid's and its gid's, which a few paths add to.
					decoded.Entries = make(map[string]Owner, strings.Count(d.data, ":")/3)
				}
				if !d.owners(decoded.Entries) {
					return false
				}
			case "modes":
				if decoded.Modes == nil {
					decoded.Modes = make(map[string]uint32)
				}
				if !d.modes(decoded.Modes) {
					return false
				}
			case "xattrs":
				// Few images have any: encoding/json decodes them.
				raw, ok := d.value()
				if !ok || json.Unmarshal([]byte(raw), &decoded.Xattrs) != nil {
					return false
				}
			case "bytes":
				// Fewer still have any of these.
				raw, ok := d.value()
				if !ok || json.Unmarshal([]byte(raw), &decoded.Bytes) != nil {
					return false
				}
			case "inodes":
				// A change time, and the few paths with hard links.
				raw, ok := d.value()
				if !ok || json.Unmarshal([]byte(raw), &decoded.Inodes) != nil {
					return false
				}
			default:
				return false
			}
			if d.consume(',') {
				continue
			}
			if !d.consume('}') {
				return false
			}
			break
		}
	}
	d.space()
	if d.pos != len(d.data) {
		return false
	}
	*m = decoded
	return true
}

// manifestDecoder reads the JSON of a manifest from data, at pos.
type manifestDecoder struct {
	data string
	pos  int
}

// space skips white space.
func (d *manifestDecoder) space() {
	for d.pos < len(d.data) {
		switch d.data[d.pos] {
		case ' ', '\t', '\n', '\r':
			d.pos++
		default:
			return
		}
	}
}

// consume skips white space, then c, if c is next, and reports whether it
// was.
func (d *manifestDecoder) consume(c byte) bool {
	d.space()
	if d.pos < len(d.data) && d.data[d.pos] == c {
		d.pos++
		return true
	}
	return false
}

// str reads a string, a substring of data unless it has escapes.
func (d *manifestDecoder) str() (string, bool) {
	d.space()
	if d.pos >= len(d.data) || d.data[d.pos] != '"' {
		return "", false
	}
	start := d.pos
	plain := true
	i := start + 1
	for ; i < len(d.data); i++ {
		c := d.data[i]
		if c == '"' {
			break
		}
		if c < 0x20 {
			return "", false
		}
		if c == '\\' {
			plain = false
			i++
		} else if c >= utf8.RuneSelf {
			plain = false
		}
	}
	if i >= len(d.data) {
		return "", false
	}
	d.pos = i + 1
	if plain {
		return d.data[start+1 : i], true
	}
	// Escapes, and bytes that are not ASCII, which encoding/json replaces
	// where they are not UTF-8, are its to decode.
	var s string
	if json.Unmarshal([]byte(d.data[start:d.pos]), &s) != nil {
		return "", false
	}
	return s, true
}

// uint32 reads a decimal number that a uint32 holds.
func (d *manifestDecoder) uint32() (uint32, bool) {
	d.space()
	start := d.pos
	var n uint64
	for d.pos < len(d.data) && d.data[d.pos] >= '0' && d.data[d.pos] <= '9' {
		n = n*10 + uint64(d.data[d.pos]-'0')
		if n > math.MaxUint32 {
			return 0, false
		}
		d.pos++
	}
	digits := d.pos - start
	if digits == 0 || (digits > 1 && d.data[start] == '0') {
		return 0, false
	}
	// A fraction or an exponent is not a uint32's.
	if d.pos < len(d.data) {
		switch d.data[d.pos] {
		case '.', 'e', 'E':
			return 0, false
		}
	}
	return uint32(n), true
}

// owners reads an object of owners into owners.
func (d *manifestDecoder) owners(owners map[string]Owner) bool {
	if !d.consume('{') {
		return false
	}
	if d.consume('}') {
		return true
	}
	for {
		name, ok := d.str()
		if !ok || !d.consume(':') || !d.consume('{') {
			return false
		}
		var owner Owner
		if !d.consume('}') {
			for {
				field, ok := d.str()
				if !ok || !d.consume(':') {
					return false
				}
				id, ok := d.uint32()
				if !ok {
					return false
				}
				switch field {
				case "uid":
					owner.UID = id
				case "gid":
					owner.GID = id
				default:
					return false
				}
				if d.consume(',') {
					continue
				}
				if !d.consume('}') {
					return false
				}
				break
			}
		}
		owners[name] = owner
		if d.consume(',') {
			continue
		}
		return d.consume('}')
	}
}

// modes reads an object of modes into modes.
func (d *manifestDecoder) modes(modes map[string]uint32) bool {
	if !d.consume('{') {
		return false
	}
	if d.consume('}') {
		return true
	}
	for {
		name, ok := d.str()
		if !ok || !d.consume(':') {
			return false
		}
		mode, ok := d.uint32()
		if !ok {
			return false
		}
		modes[name] = mode
		if d.consume(',') {
			continue
		}
		return d.consume('}')
	}
}

// value reads a value of any kind, and returns its JSON, which it has not
// validated beyond finding where it ends.
func (d *manifestDecoder) value() (string, bool) {
	d.space()
	start := d.pos
	depth := 0
	for d.pos < len(d.data) {
		c := d.data[d.pos]
		switch {
		case c == '"':
			if _, ok := d.str(); !ok {
				return "", false
			}
		case c == '{' || c == '[':
			depth++
			d.pos++
		case c == '}' || c == ']':
			if depth == 0 {
				return d.data[start:d.pos], d.pos > start
			}
			depth--
			d.pos++
		case c == ',' && depth == 0:
			return d.data[start:d.pos], d.pos > start
		default:
			d.pos++
		}
		if depth == 0 && d.pos > start && (c == '"' || c == '}' || c == ']') {
			return d.data[start:d.pos], true
		}
	}
	return "", false
}

// canonical reports whether CleanPath(name) is name, as it is of each path
// Write writes, without the allocations of CleanPath, and without looking at
// each byte of name alone: of a manifest's thousands of paths, that took a
// fifth of the time of decoding the manifest.
func canonical(name string) bool {
	if name == "." {
		return true
	}
	if name == "" || name[0] == '/' || name[len(name)-1] == '/' || strings.Contains(name, "//") {
		return false
	}
	// A segment "." or ".." begins with a dot at the start of name or after
	// a slash.
	for i := 0; ; i++ {
		dot := strings.IndexByte(name[i:], '.')
		if dot < 0 {
			return true
		}
		i += dot
		if i == 0 || name[i-1] == '/' {
			end := i + 1
			if end < len(name) && name[end] == '.' {
				end++
			}
			if end == len(name) || name[end] == '/' {
				return false
			}
		}
	}
}
