// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// Package ownership defines the rootless image ownership metadata shared by
// the TTC image materializer and the gofer serving an immutable image root.
package ownership

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"
)

const (
	// Annotation names the ownership manifest for the OCI root filesystem.
	Annotation = "dev.timetravelcontainer.rootfs.ownership"

	// ManifestName is stored beside, rather than inside, the image rootfs.
	ManifestName = "ownership.json"

	currentVersion = 1
	// bytesVersion is the version of a manifest that holds some of its paths
	// as bytes (see Manifest.Bytes). Builds before it refuse such a manifest
	// rather than misread it.
	bytesVersion = 2
)

// AnnotationValue returns the rootfs ownership annotation.
func AnnotationValue(annotations map[string]string) string {
	return annotations[Annotation]
}

// Owner is the guest-visible numeric owner of one image path.
type Owner struct {
	UID uint32 `json:"uid"`
	GID uint32 `json:"gid"`
}

// Manifest maps clean root-relative paths to guest-visible metadata that an
// unprivileged host cannot represent directly. The root directory is
// represented by ".".
type Manifest struct {
	Version int              `json:"version"`
	Entries map[string]Owner `json:"entries"`
	// Modes contains guest-visible Unix mode bits for immutable image paths
	// whose host backing permissions were relaxed so an unprivileged gofer can
	// serve them. Presence in this map is significant: mode 0000 is valid.
	Modes  map[string]uint32            `json:"modes,omitempty"`
	Xattrs map[string]map[string][]byte `json:"xattrs,omitempty"`
	// Inodes, unless nil, is what the guest sees of the image's
	// non-directories beyond their owners, modes and xattrs, in place of what
	// their host inodes show: an image root may share its files' inodes with
	// the root it was made from and the roots made from it (see Inodes).
	// Manifests written before have none, and their files show the host's.
	Inodes *Inodes `json:"inodes,omitempty"`
	// Bytes is how Write writes the entry, mode and xattrs of a path that is
	// not valid UTF-8, or that has an xattr whose name is not: encoding/json
	// writes such a string with U+FFFD in place of what is not, and such a
	// path lost its owner, mode and xattrs, and such a name was another.
	// ReadFrom moves them back into the maps, and Bytes is empty otherwise.
	// Manifests without such paths are written as they were.
	Bytes []bytesEntry `json:"bytes,omitempty"`
}

// Inodes is what the guest sees of an image's non-directories that their host
// inodes cannot show once other image roots link them too: their link counts,
// which count the links of every root, and their change times, which each
// link and unlink of another root moves.
type Inodes struct {
	// Ctime is each non-directory's change time, in nanoseconds since the
	// epoch: when the root was made.
	Ctime int64 `json:"ctime"`
	// Links is the link count of each non-directory with more than one
	// link in the image, its hard links; each other has one.
	Links map[string]uint32 `json:"links,omitempty"`
}

// bytesEntry is a path's entry, mode, xattrs and links in Manifest.Bytes.
type bytesEntry struct {
	Path   []byte       `json:"path"`
	Owner  Owner        `json:"owner"`
	Mode   *uint32      `json:"mode,omitempty"`
	Xattrs []bytesXattr `json:"xattrs,omitempty"`
	Links  uint32       `json:"links,omitempty"`
}

// bytesXattr is an extended attribute in a bytesEntry.
type bytesXattr struct {
	Name  []byte `json:"name"`
	Value []byte `json:"value"`
}

// withBytes returns m as Write writes it: m, or, if a path of it or an xattr
// name of one is not valid UTF-8, a copy of bytesVersion that holds such a
// path's entry, mode, xattrs and links in Bytes.
func (m *Manifest) withBytes() *Manifest {
	var paths []string
	for name := range m.Entries {
		valid := utf8.ValidString(name)
		for attribute := range m.Xattrs[name] {
			valid = valid && utf8.ValidString(attribute)
		}
		if !valid {
			paths = append(paths, name)
		}
	}
	if len(paths) == 0 {
		return m
	}
	sort.Strings(paths)
	encoded := &Manifest{
		Version: bytesVersion,
		Entries: maps.Clone(m.Entries),
		Modes:   maps.Clone(m.Modes),
		Xattrs:  maps.Clone(m.Xattrs),
		Bytes:   make([]bytesEntry, 0, len(paths)),
	}
	if m.Inodes != nil {
		encoded.Inodes = &Inodes{Ctime: m.Inodes.Ctime, Links: maps.Clone(m.Inodes.Links)}
	}
	for _, name := range paths {
		entry := bytesEntry{Path: []byte(name), Owner: m.Entries[name]}
		if mode, ok := m.Modes[name]; ok {
			entry.Mode = &mode
		}
		attributes := m.Xattrs[name]
		for _, attribute := range sortedKeys(attributes) {
			entry.Xattrs = append(entry.Xattrs, bytesXattr{Name: []byte(attribute), Value: attributes[attribute]})
		}
		if m.Inodes != nil {
			entry.Links = m.Inodes.Links[name]
			delete(encoded.Inodes.Links, name)
		}
		delete(encoded.Entries, name)
		delete(encoded.Modes, name)
		delete(encoded.Xattrs, name)
		encoded.Bytes = append(encoded.Bytes, entry)
	}
	return encoded
}

// restoreBytes moves the entries of m.Bytes into its maps.
func (m *Manifest) restoreBytes() error {
	for _, entry := range m.Bytes {
		name := string(entry.Path)
		if _, ok := m.Entries[name]; ok {
			return fmt.Errorf("path %q is described twice", name)
		}
		m.Entries[name] = entry.Owner
		if entry.Mode != nil {
			if m.Modes == nil {
				m.Modes = make(map[string]uint32)
			}
			m.Modes[name] = *entry.Mode
		}
		if entry.Links != 0 {
			if m.Inodes == nil {
				return fmt.Errorf("path %q has links, the manifest no inodes", name)
			}
			if m.Inodes.Links == nil {
				m.Inodes.Links = make(map[string]uint32)
			}
			m.Inodes.Links[name] = entry.Links
		}
		if len(entry.Xattrs) == 0 {
			continue
		}
		attributes := make(map[string][]byte, len(entry.Xattrs))
		for _, xattr := range entry.Xattrs {
			if _, ok := attributes[string(xattr.Name)]; ok {
				return fmt.Errorf("path %q has xattr %q twice", name, xattr.Name)
			}
			attributes[string(xattr.Name)] = xattr.Value
		}
		if m.Xattrs == nil {
			m.Xattrs = make(map[string]map[string][]byte)
		}
		m.Xattrs[name] = attributes
	}
	m.Bytes = nil
	return nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// NewManifest returns an empty manifest using the current format version.
func NewManifest() *Manifest {
	return &Manifest{
		Version: currentVersion,
		Entries: make(map[string]Owner),
		Modes:   make(map[string]uint32),
		Xattrs:  make(map[string]map[string][]byte),
	}
}

// ManifestPath returns the metadata path associated with rootfs.
func ManifestPath(rootfs string) string {
	return filepath.Join(filepath.Dir(rootfs), ManifestName)
}

// CleanPath validates and canonicalizes a root-relative manifest path.
func CleanPath(name string) (string, error) {
	name = filepath.ToSlash(name)
	clean := path.Clean(name)
	clean = strings.TrimPrefix(clean, "./")
	if clean == "" {
		clean = "."
	}
	if path.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("ownership path %q escapes the root", name)
	}
	return clean, nil
}

// Lookup returns the virtual owner for name.
func (m *Manifest) Lookup(name string) (Owner, bool) {
	if m == nil {
		return Owner{}, false
	}
	clean, err := CleanPath(name)
	if err != nil {
		return Owner{}, false
	}
	owner, ok := m.Entries[clean]
	return owner, ok
}

// LookupMode returns guest-visible Unix permission and special bits for name.
func (m *Manifest) LookupMode(name string) (uint32, bool) {
	if m == nil {
		return 0, false
	}
	clean, err := CleanPath(name)
	if err != nil {
		return 0, false
	}
	mode, ok := m.Modes[clean]
	return mode, ok
}

// LookupXattr returns a copy of a virtual extended attribute.
func (m *Manifest) LookupXattr(name, attribute string) ([]byte, bool) {
	if m == nil {
		return nil, false
	}
	clean, err := CleanPath(name)
	if err != nil {
		return nil, false
	}
	attributes := m.Xattrs[clean]
	value, ok := attributes[attribute]
	if !ok {
		return nil, false
	}
	return append([]byte(nil), value...), true
}

// HasPosixACL returns whether name has a POSIX ACL among its virtual
// extended attributes: an access ACL or a default one.
func (m *Manifest) HasPosixACL(name string) bool {
	if m == nil || len(m.Xattrs) == 0 {
		return false
	}
	clean, err := CleanPath(name)
	if err != nil {
		return false
	}
	attributes := m.Xattrs[clean]
	if attributes == nil {
		return false
	}
	_, access := attributes[posixACLAccess]
	_, dflt := attributes[posixACLDefault]
	return access || dflt
}

// The extended attributes that hold a file's POSIX ACLs.
const (
	posixACLAccess  = "system.posix_acl_access"
	posixACLDefault = "system.posix_acl_default"
)

// LookupInode returns the link count and the change time, in nanoseconds since
// the epoch, that the guest sees of the non-directory at name, if the manifest
// has them (see Inodes).
func (m *Manifest) LookupInode(name string) (uint32, int64, bool) {
	if m == nil || m.Inodes == nil {
		return 0, 0, false
	}
	links := uint32(1)
	if len(m.Inodes.Links) != 0 {
		if clean, err := CleanPath(name); err == nil {
			if count, ok := m.Inodes.Links[clean]; ok {
				links = count
			}
		}
	}
	return links, m.Inodes.Ctime, true
}

// ListXattrs returns the virtual extended-attribute names for name.
func (m *Manifest) ListXattrs(name string) []string {
	if m == nil {
		return nil
	}
	clean, err := CleanPath(name)
	if err != nil {
		return nil
	}
	attributes := m.Xattrs[clean]
	result := make([]string, 0, len(attributes))
	for attribute := range attributes {
		result = append(result, attribute)
	}
	sort.Strings(result)
	return result
}

// Read loads and validates a manifest.
func Read(name string) (*Manifest, error) {
	file, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return ReadFrom(name, file)
}

// maxValidManifests bounds validManifests: once it holds that many, it is
// forgotten, and each manifest is read again the next time it is validated.
const maxValidManifests = 1024

// validManifests maps the path of each manifest Validate found valid to the
// file it found there.
var validManifests struct {
	mu    sync.Mutex
	files map[string]os.FileInfo
}

// Validate returns the error Read would return for name, without the
// manifest. A process reads each version of a manifest only once: Write
// replaces the file, so a file Validate has found valid before, still the
// same size and modification time, is valid. A manifest describes every file
// of an image, and an image's is read each time a container is made of it:
// the 0.5 MB one of a Python image took 8 ms to read.
func Validate(name string) error {
	info, err := os.Stat(name)
	if err != nil {
		return err
	}
	validManifests.mu.Lock()
	known, ok := validManifests.files[name]
	validManifests.mu.Unlock()
	if ok && os.SameFile(known, info) && known.Size() == info.Size() && known.ModTime().Equal(info.ModTime()) {
		return nil
	}
	file, err := os.Open(name)
	if err != nil {
		return err
	}
	defer file.Close()
	// What is read is the file opened, which may have replaced the one
	// statted: remember that one.
	if info, err = file.Stat(); err != nil {
		return err
	}
	if _, err := ReadFrom(name, file); err != nil {
		return err
	}
	validManifests.mu.Lock()
	if validManifests.files == nil || len(validManifests.files) >= maxValidManifests {
		validManifests.files = make(map[string]os.FileInfo)
	}
	validManifests.files[name] = info
	validManifests.mu.Unlock()
	return nil
}

// ReadFrom loads and validates a manifest from r. name identifies the source
// in validation errors.
func ReadFrom(name string, r io.Reader) (*Manifest, error) {
	data, err := readAll(r)
	if err != nil {
		return nil, fmt.Errorf("reading ownership manifest %q: %w", name, err)
	}
	var manifest Manifest
	if !decodeManifest(data, &manifest) {
		if err := json.Unmarshal(data, &manifest); err != nil {
			return nil, fmt.Errorf("decoding ownership manifest %q: %w", name, err)
		}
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
		if canonical(entry) {
			continue
		}
		clean, err := CleanPath(entry)
		if err != nil {
			return nil, fmt.Errorf("invalid ownership manifest %q: %w", name, err)
		}
		if clean != entry {
			return nil, fmt.Errorf("ownership manifest %q contains non-canonical path %q", name, entry)
		}
	}
	for entry, mode := range manifest.Modes {
		if !canonical(entry) {
			clean, err := CleanPath(entry)
			if err != nil {
				return nil, fmt.Errorf("invalid ownership manifest %q modes: %w", name, err)
			}
			if clean != entry {
				return nil, fmt.Errorf("ownership manifest %q contains non-canonical mode path %q", name, entry)
			}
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
	if manifest.Inodes != nil {
		for entry, links := range manifest.Inodes.Links {
			if !canonical(entry) {
				clean, err := CleanPath(entry)
				if err != nil {
					return nil, fmt.Errorf("invalid ownership manifest %q links: %w", name, err)
				}
				if clean != entry {
					return nil, fmt.Errorf("ownership manifest %q contains non-canonical link path %q", name, entry)
				}
			}
			if _, ok := manifest.Entries[entry]; !ok {
				return nil, fmt.Errorf("ownership manifest %q contains links for unknown path %q", name, entry)
			}
			if links == 0 {
				return nil, fmt.Errorf("ownership manifest %q gives %q no links", name, entry)
			}
		}
	}
	if _, ok := manifest.Entries["."]; !ok {
		return nil, fmt.Errorf("ownership manifest %q does not describe the root", name)
	}
	return &manifest, nil
}

// Write atomically writes manifest to name.
func Write(name string, manifest *Manifest) error {
	if manifest == nil {
		return fmt.Errorf("ownership manifest must not be nil")
	}
	manifest.Version = currentVersion
	data, err := json.MarshalIndent(manifest.withBytes(), "", "  ")
	if err != nil {
		return fmt.Errorf("encoding ownership manifest: %w", err)
	}
	data = append(data, '\n')
	temp, err := os.CreateTemp(filepath.Dir(name), ".ownership-*.tmp")
	if err != nil {
		return err
	}
	tempName := temp.Name()
	defer os.Remove(tempName)
	if err := temp.Chmod(0600); err != nil {
		temp.Close()
		return err
	}
	if _, err := temp.Write(data); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	return os.Rename(tempName, name)
}
