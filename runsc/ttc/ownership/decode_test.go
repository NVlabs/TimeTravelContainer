// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package ownership

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// written returns what Write writes of m.
func written(t testing.TB, m *Manifest) []byte {
	t.Helper()
	name := filepath.Join(t.TempDir(), ManifestName)
	if err := Write(name, m); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func sampleManifest() *Manifest {
	m := NewManifest()
	for _, name := range []string{".", "bin", "bin/sh", "etc", "etc/a&b<c>", "home/ü/π", "usr/lib/x86_64-linux-gnu/libc.so.6", "with \"quotes\" and \\ backslash", "tab\there"} {
		m.Entries[name] = Owner{UID: 0, GID: 0}
	}
	m.Entries["home/user"] = Owner{UID: 1000, GID: 1000}
	m.Entries["max"] = Owner{UID: 4294967295, GID: 4294967294}
	m.Modes["bin/sh"] = 04755
	m.Modes["home/user"] = 0
	m.Xattrs["bin/sh"] = map[string][]byte{"security.capability": {1, 0, 0, 2, 0x20, 0, 0, 0}, "user.empty": {}}
	return m
}

// bytesManifest returns a manifest that Write writes some paths of as bytes.
func bytesManifest() *Manifest {
	m := sampleManifest()
	m.Entries["a\xffb"] = Owner{UID: 1000, GID: 1000}
	m.Modes["a\xffb"] = 0
	m.Xattrs["a\xffb"] = map[string][]byte{"user.a": {1}, "user.\xfe": {0xff}}
	// What encoding/json wrote of the path above.
	m.Entries["a\ufffdb"] = Owner{UID: 7, GID: 8}
	m.Entries["etc/\xc3"] = Owner{UID: 4, GID: 5}
	m.Xattrs["etc"] = map[string][]byte{"user.\xff": {}, "user.b": {2}}
	return m
}

// TestDecodeManifestIsEncodingJSONs checks that what decodeManifest decodes,
// encoding/json decodes the same, and that it decodes what Write writes.
func TestDecodeManifestIsEncodingJSONs(t *testing.T) {
	sample := written(t, sampleManifest())
	compact, err := json.Marshal(sampleManifest())
	if err != nil {
		t.Fatal(err)
	}
	entriesOnly := NewManifest()
	entriesOnly.Entries["."] = Owner{}
	entriesOnly.Entries["a"] = Owner{UID: 7, GID: 8}
	for name, c := range map[string]struct {
		data string
		// fast is whether decodeManifest must decode it, rather than leave
		// it to encoding/json.
		fast bool
	}{
		"written":                   {data: string(sample), fast: true},
		"written, entries only":     {data: string(written(t, entriesOnly)), fast: true},
		"compact":                   {data: string(compact), fast: true},
		"empty":                     {data: `{}`, fast: true},
		"spaced":                    {data: " \r\n\t{ \"version\" : 1 , \"entries\" : { \".\" : { \"gid\" : 2 , \"uid\" : 1 } } } \n", fast: true},
		"owner without fields":      {data: `{"version":1,"entries":{".":{}}}`, fast: true},
		"owner of uid only":         {data: `{"version":1,"entries":{".":{"uid":5}}}`, fast: true},
		"duplicate entry":           {data: `{"version":1,"entries":{".":{"uid":1,"gid":1},".":{"uid":2}}}`, fast: true},
		"duplicate field":           {data: `{"version":1,"entries":{".":{"uid":1,"uid":3}}}`, fast: true},
		"entries twice":             {data: `{"version":1,"entries":{".":{"uid":1}},"entries":{"a":{"gid":2}}}`, fast: true},
		"modes twice":               {data: `{"version":1,"entries":{".":{}},"modes":{".":1},"modes":{".":2,"a":3}}`, fast: true},
		"empty modes and xattrs":    {data: `{"version":1,"entries":{".":{}},"modes":{},"xattrs":{}}`, fast: true},
		"null xattrs":               {data: `{"version":1,"entries":{".":{}},"xattrs":null}`, fast: true},
		"xattrs last":               {data: `{"version":1,"entries":{".":{}},"xattrs":{".":{"user.a":"AQI="}}}`, fast: true},
		"xattrs first":              {data: `{"xattrs":{".":{"user.a":"AQI=","user.b":""}},"version":1,"entries":{".":{}}}`, fast: true},
		"escaped path":              {data: `{"version":1,"entries":{"a&b\n\"c\"\\\/":{"uid":1}}}`, fast: true},
		"path not UTF-8":            {data: "{\"version\":1,\"entries\":{\"a\xffb\":{\"uid\":1}}}", fast: true},
		"version 0":                 {data: `{"version":0,"entries":{".":{}}}`, fast: true},
		"written, with bytes":       {data: string(written(t, bytesManifest())), fast: true},
		"bytes":                     {data: `{"version":2,"entries":{".":{}},"bytes":[{"path":"Yf9i","owner":{"uid":1,"gid":2},"mode":420,"xattrs":[{"name":"dXNlci7/","value":"AQ=="}]}]}`, fast: true},
		"bytes first":               {data: `{"bytes":[{"path":"YQ==","owner":{}}],"version":2,"entries":{".":{}}}`, fast: true},
		"null bytes":                {data: `{"version":2,"entries":{".":{}},"bytes":null}`, fast: true},
		"empty bytes":               {data: `{"version":2,"entries":{".":{}},"bytes":[]}`, fast: true},
		"null modes":                {data: `{"version":1,"entries":{".":{}},"modes":null}`},
		"null entries":              {data: `{"version":1,"entries":null}`},
		"null owner":                {data: `{"version":1,"entries":{".":null}}`},
		"capitalized key":           {data: `{"Version":1,"entries":{".":{}}}`},
		"capitalized field":         {data: `{"version":1,"entries":{".":{"UID":1}}}`},
		"unknown key":               {data: `{"version":1,"entries":{".":{}},"extra":[1,{"a":"}"}]}`},
		"unknown field":             {data: `{"version":1,"entries":{".":{"uid":1,"mode":2}}}`},
		"negative version":          {data: `{"version":-1,"entries":{".":{}}}`},
		"negative uid":              {data: `{"version":1,"entries":{".":{"uid":-1}}}`},
		"uid past uint32":           {data: `{"version":1,"entries":{".":{"uid":4294967296}}}`},
		"uid of many digits":        {data: `{"version":1,"entries":{".":{"uid":123456789012345678901234567890}}}`},
		"leading zero":              {data: `{"version":1,"entries":{".":{"uid":01}}}`},
		"fraction":                  {data: `{"version":1,"entries":{".":{"uid":1.0}}}`},
		"exponent":                  {data: `{"version":1,"entries":{".":{"uid":1e2}}}`},
		"quoted uid":                {data: `{"version":1,"entries":{".":{"uid":"1"}}}`},
		"control character in path": {data: "{\"version\":1,\"entries\":{\"a\x01\":{}}}"},
		"trailing data":             {data: `{"version":1,"entries":{".":{}}} {}`},
		"trailing comma":            {data: `{"version":1,"entries":{".":{},}}`},
		"unterminated":              {data: `{"version":1,"entries":{".":{}`},
		"unterminated string":       {data: `{"version":1,"entries":{"`},
		"array":                     {data: `[]`},
		"nothing":                   {data: ``},
		"bad xattr value":           {data: `{"version":1,"entries":{".":{}},"xattrs":{".":{"user.a":"not base64!"}}}`},
		"bad bytes path":            {data: `{"version":2,"entries":{".":{}},"bytes":[{"path":"not base64!","owner":{}}]}`},
		"bytes not an array":        {data: `{"version":2,"entries":{".":{}},"bytes":{}}`},
		"inodes":                    {data: `{"version":1,"entries":{".":{},"a":{}},"inodes":{"ctime":5,"links":{"a":2}}}`, fast: true},
		"inodes first":              {data: `{"inodes":{"ctime":-1},"version":1,"entries":{".":{}}}`, fast: true},
		"null inodes":               {data: `{"version":1,"entries":{".":{}},"inodes":null}`, fast: true},
		"bad inodes":                {data: `{"version":1,"entries":{".":{}},"inodes":{"ctime":"5"}}`},
	} {
		var want Manifest
		wantErr := json.Unmarshal([]byte(c.data), &want)
		var got Manifest
		ok := decodeManifest([]byte(c.data), &got)
		if c.fast && !ok {
			t.Errorf("%s: decodeManifest left it to encoding/json", name)
		}
		if !ok {
			if !reflect.DeepEqual(got, Manifest{}) {
				t.Errorf("%s: decodeManifest declined it, but changed the manifest: %+v", name, got)
			}
			continue
		}
		if wantErr != nil {
			t.Errorf("%s: decodeManifest decoded %+v, but encoding/json fails: %v", name, got, wantErr)
			continue
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: decodeManifest decoded\n%+v\nwant, as encoding/json does,\n%+v", name, got, want)
		}
	}
}

// readFromJSON is ReadFrom as it was before decodeManifest and canonical.
func readFromJSON(name string, data []byte) (*Manifest, error) {
	var manifest Manifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return nil, fmt.Errorf("decoding ownership manifest %q: %w", name, err)
	}
	if manifest.Version != currentVersion && manifest.Version != bytesVersion {
		return nil, fmt.Errorf("ownership manifest %q has version %d, want %d or %d", name, manifest.Version, currentVersion, bytesVersion)
	}
	if manifest.Entries == nil {
		return nil, fmt.Errorf("ownership manifest %q has no entries", name)
	}
	if err := manifest.restoreBytes(); err != nil {
		return nil, fmt.Errorf("invalid ownership manifest %q: %w", name, err)
	}
	for entry := range manifest.Entries {
		clean, err := CleanPath(entry)
		if err != nil {
			return nil, fmt.Errorf("invalid ownership manifest %q: %w", name, err)
		}
		if clean != entry {
			return nil, fmt.Errorf("ownership manifest %q contains non-canonical path %q", name, entry)
		}
	}
	for entry, mode := range manifest.Modes {
		clean, err := CleanPath(entry)
		if err != nil {
			return nil, fmt.Errorf("invalid ownership manifest %q modes: %w", name, err)
		}
		if clean != entry {
			return nil, fmt.Errorf("ownership manifest %q contains non-canonical mode path %q", name, entry)
		}
		if _, ok := manifest.Entries[entry]; !ok {
			return nil, fmt.Errorf("ownership manifest %q contains a mode for unknown path %q", name, entry)
		}
		if mode&^uint32(07777) != 0 {
			return nil, fmt.Errorf("ownership manifest %q contains invalid mode %#o for %q", name, mode, entry)
		}
	}
	for entry, attributes := range manifest.Xattrs {
		clean, err := CleanPath(entry)
		if err != nil {
			return nil, fmt.Errorf("invalid ownership manifest %q xattrs: %w", name, err)
		}
		if clean != entry {
			return nil, fmt.Errorf("ownership manifest %q contains non-canonical xattr path %q", name, entry)
		}
		if _, ok := manifest.Entries[entry]; !ok {
			return nil, fmt.Errorf("ownership manifest %q contains xattrs for unknown path %q", name, entry)
		}
		for attribute := range attributes {
			if attribute == "" || len(attribute) > 255 || strings.ContainsRune(attribute, 0) {
				return nil, fmt.Errorf("ownership manifest %q contains invalid xattr name %q", name, attribute)
			}
		}
	}
	if _, ok := manifest.Entries["."]; !ok {
		return nil, fmt.Errorf("ownership manifest %q does not describe the root", name)
	}
	return &manifest, nil
}

// TestReadFromIsAsItWas checks that ReadFrom reads what it read, and refuses
// what it refused, with the same errors.
func TestReadFromIsAsItWas(t *testing.T) {
	inputs := map[string]string{
		"written": string(written(t, sampleManifest())),
		"no root": `{"version":1,"entries":{"a":{}}}`,
	}
	for _, entry := range []string{"a//b", "./a", "a/", "/a", "../a", "a/./b", "a/../b", "..", "a/..", ".a", "a.", "..a", "a/.b", ""} {
		encoded, err := json.Marshal(entry)
		if err != nil {
			t.Fatal(err)
		}
		inputs["entry "+entry] = fmt.Sprintf(`{"version":1,"entries":{".":{},%s:{}}}`, encoded)
		inputs["mode of "+entry] = fmt.Sprintf(`{"version":1,"entries":{".":{},%s:{}},"modes":{%s:420}}`, encoded, encoded)
	}
	inputs["mode of an unknown path"] = `{"version":1,"entries":{".":{}},"modes":{"a":420}}`
	inputs["mode out of range"] = `{"version":1,"entries":{".":{}},"modes":{".":65535}}`
	inputs["version 2"] = `{"version":2,"entries":{".":{}}}`
	inputs["version 3"] = `{"version":3,"entries":{".":{}}}`
	inputs["written, with bytes"] = string(written(t, bytesManifest()))
	inputs["path in bytes and entries"] = `{"version":2,"entries":{".":{},"a":{}},"bytes":[{"path":"YQ==","owner":{}}]}`
	inputs["path in bytes twice"] = `{"version":2,"entries":{".":{}},"bytes":[{"path":"YQ==","owner":{}},{"path":"YQ==","owner":{}}]}`
	inputs["xattr in bytes twice"] = `{"version":2,"entries":{".":{}},"bytes":[{"path":"YQ==","owner":{},"xattrs":[{"name":"dXNlci5h","value":""},{"name":"dXNlci5h","value":""}]}]}`
	inputs["escape in bytes"] = `{"version":2,"entries":{".":{}},"bytes":[{"path":"Li4vYQ==","owner":{}}]}`
	inputs["mode in bytes out of range"] = `{"version":2,"entries":{".":{}},"bytes":[{"path":"YQ==","owner":{},"mode":65535}]}`
	inputs["xattr in bytes without a name"] = `{"version":2,"entries":{".":{}},"bytes":[{"path":"YQ==","owner":{},"xattrs":[{"name":"","value":""}]}]}`
	inputs["root in bytes"] = `{"version":2,"entries":{},"bytes":[{"path":"Lg==","owner":{"uid":3}}]}`
	inputs["no entries"] = `{"version":1}`
	inputs["xattrs of an unknown path"] = `{"version":1,"entries":{".":{}},"xattrs":{"a":{"user.a":""}}}`
	inputs["xattr without a name"] = `{"version":1,"entries":{".":{}},"xattrs":{".":{"":""}}}`
	for name, data := range inputs {
		want, wantErr := readFromJSON("m", []byte(data))
		got, err := ReadFrom("m", bytes.NewReader([]byte(data)))
		if fmt.Sprint(err) != fmt.Sprint(wantErr) {
			// Of several invalid paths, map order picks the one named.
			if err == nil || wantErr == nil {
				t.Errorf("%s: ReadFrom: %v, want %v", name, err, wantErr)
			}
			continue
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: ReadFrom read %+v, want %+v", name, got, want)
		}
	}
}

func TestCanonicalIsCleanPaths(t *testing.T) {
	for _, name := range []string{".", "a", "a/b", "a/b/c", ".a", "a.", "..a", "a..", "a/.b", "a/..b", "...", "a b/ c", "ü/π",
		"", "/", "/a", "a/", "a//b", "./a", "a/.", "a/./b", "..", "../a", "a/..", "a/../b", "./", "//", "a\\b", "a/b/",
		"a/...", ".../a", "a/.../b", "a/b/..", "a/b/.", ".a/b", "a/.b/c", "a./b", "a../b", "a.b/c.d", "a/b//c", "a/.b/", "./.."} {
		clean, err := CleanPath(name)
		if want := err == nil && clean == name; canonical(name) != want {
			t.Errorf("canonical(%q) = %t, want %t (CleanPath: %q, %v)", name, !want, want, clean, err)
		}
	}
}

// BenchmarkReadFrom reads the manifest of an image of 30,000 paths.
func BenchmarkReadFrom(b *testing.B) {
	m := NewManifest()
	m.Entries["."] = Owner{}
	for i := 0; i < 30000; i++ {
		m.Entries[fmt.Sprintf("usr/lib/python3.12/site-packages/package%03d/module%05d.py", i%300, i)] = Owner{UID: uint32(i % 3), GID: uint32(i % 5)}
	}
	data := written(b, m)
	b.SetBytes(int64(len(data)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := ReadFrom("m", bytes.NewReader(data)); err != nil {
			b.Fatal(err)
		}
	}
}
