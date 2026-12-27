// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package images

import (
	"archive/tar"
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/containerd/containerd/v2/core/content"
	containerdimages "github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/pkg/archive"
	"github.com/containerd/containerd/v2/pkg/archive/compression"
	continuityfs "github.com/containerd/continuity/fs"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"golang.org/x/sys/unix"
	"gvisor.dev/gvisor/pkg/sparsefile"
	"gvisor.dev/gvisor/runsc/ttc/ownership"
)

// RootFSOptions identifies an image and an empty destination directory.
type RootFSOptions struct {
	StoreRoot string
	Reference string
	// Digest, if not empty, is the digest of the image to materialize:
	// Reference's image if it has that digest, or else the stored image
	// whose digest it is, which no tag may name any more (see Pinned).
	Digest   string
	Platform string
	Root     string
	Progress ProgressFunc
	// Bases are image roots that Root may be made from (see RootFSBase).
	Bases []RootFSBase
}

// RootFSInfo describes a materialized immutable image root.
type RootFSInfo struct {
	Reference    string        `json:"reference"`
	ConfigDigest string        `json:"config_digest"`
	Platform     string        `json:"platform"`
	LayerCount   int           `json:"layer_count"`
	Image        ocispec.Image `json:"image"`
	// Layers holds the digests of the blobs of the image's layers, which
	// another root's may begin with (see RootFSBase). A root made by an
	// older build has none.
	Layers []string `json:"layers,omitempty"`
}

// MaterializeRootFS applies the selected image's layers directly to an empty
// directory without a host mount or snapshotter. Physical files remain owned
// by the invoking user;
// their image UIDs and GIDs are persisted in a sidecar manifest for the gofer
// to expose to the Sentry.
func MaterializeRootFS(ctx context.Context, opts RootFSOptions) (RootFSInfo, error) {
	var reference string
	if opts.Digest == "" || opts.Reference != "" {
		var err error
		if reference, err = NormalizeReference(opts.Reference); err != nil {
			return RootFSInfo{}, err
		}
	}
	store, err := openNativeStore(opts.StoreRoot)
	if err != nil {
		return RootFSInfo{}, err
	}
	defer store.close()
	record, ok := store.catalog.Images[reference]
	if opts.Digest != "" && (!ok || record.Info.Digest != opts.Digest) {
		// The tag names another image now, or none.
		if record, ok = store.recordOfDigest(opts.Digest); !ok {
			return RootFSInfo{}, fmt.Errorf("finding image %s: %w", opts.Digest, ErrNotFound)
		}
	}
	if !ok {
		return RootFSInfo{}, fmt.Errorf("finding image %q: %w", reference, ErrNotFound)
	}
	return materializeRootFSRecord(ctx, opts, store, record)
}

// MaterializeImportedRootFS materializes an archive entry before its final tag
// is published by PublishLoaded.
func MaterializeImportedRootFS(ctx context.Context, opts RootFSOptions, imported ImportedImage) (RootFSInfo, error) {
	store, err := openNativeStore(opts.StoreRoot)
	if err != nil {
		return RootFSInfo{}, err
	}
	defer store.close()
	return materializeRootFSRecord(ctx, opts, store, imageRecord{Info: imported.Info, Target: imported.target})
}

func materializeRootFSRecord(ctx context.Context, opts RootFSOptions, store *nativeStore, record imageRecord) (RootFSInfo, error) {
	if opts.Root == "" {
		return RootFSInfo{}, fmt.Errorf("rootfs destination must not be empty")
	}
	if err := prepareEmptyRoot(opts.Root); err != nil {
		return RootFSInfo{}, err
	}
	reference := record.Info.Reference
	matcher, err := platformMatcher(opts.Platform)
	if err != nil {
		return RootFSInfo{}, err
	}
	manifest, err := containerdimages.Manifest(ctx, store.content, record.Target, matcher)
	if err != nil {
		return RootFSInfo{}, fmt.Errorf("resolving manifest for %q: %w", reference, err)
	}
	configData, err := content.ReadBlob(ctx, store.content, manifest.Config)
	if err != nil {
		return RootFSInfo{}, fmt.Errorf("reading image config for %q: %w", reference, err)
	}
	var imageConfig ocispec.Image
	if err := json.Unmarshal(configData, &imageConfig); err != nil {
		return RootFSInfo{}, fmt.Errorf("decoding image config for %q: %w", reference, err)
	}
	if imageConfig.OS != "linux" {
		return RootFSInfo{}, fmt.Errorf("image %q has unsupported OS %q", reference, imageConfig.OS)
	}

	platform := strings.TrimSuffix(imageConfig.OS+"/"+imageConfig.Architecture+"/"+imageConfig.Variant, "/")
	layers := layerDigests(manifest.Layers)
	committed := committedLayers(imageConfig, len(manifest.Layers))
	base := selectBase(opts.Bases, platform, layers)
	if base != nil && opts.Progress != nil {
		for index, layer := range manifest.Layers[:base.layers] {
			opts.Progress(ProgressEvent{Phase: ProgressExtracted, Descriptor: layer, Current: layer.Size, Total: layer.Size, Index: index + 1, Count: len(manifest.Layers)})
		}
	}
	ownerManifest, err := buildRootFS(ctx, opts.Root, len(manifest.Layers), base, func(index int, owners *ownershipState, restrictive layerDirectoryModes) error {
		layer := manifest.Layers[index]
		if err := applyContentLayer(ctx, store.content, opts.Root, layer, committed[index], owners, restrictive, opts.Progress, index+1, len(manifest.Layers)); err != nil {
			return fmt.Errorf("applying layer %s: %w", layer.Digest, err)
		}
		return nil
	})
	if err != nil {
		return RootFSInfo{}, err
	}
	if err := ownership.Write(ownership.ManifestPath(opts.Root), ownerManifest); err != nil {
		return RootFSInfo{}, fmt.Errorf("writing image ownership: %w", err)
	}
	return RootFSInfo{
		Reference:    record.Info.Reference,
		ConfigDigest: manifest.Config.Digest.String(),
		Platform:     platform,
		LayerCount:   len(manifest.Layers),
		Image:        imageConfig,
		Layers:       layers,
	}, nil
}

// commitCreatedBy is how an image's history names the layers that ttc commit
// wrote.
const commitCreatedBy = "ttc commit"

// committedLayers reports which of an image's count layers ttc commit wrote,
// as config's history tells, which may hold sparse members: no layer if the
// history does not name each layer.
func committedLayers(config ocispec.Image, count int) []bool {
	committed := make([]bool, count)
	var layers []ocispec.History
	for _, entry := range config.History {
		if !entry.EmptyLayer {
			layers = append(layers, entry)
		}
	}
	if len(layers) != count {
		return committed
	}
	for index, entry := range layers {
		committed[index] = entry.CreatedBy == commitCreatedBy
	}
	return committed
}

func prepareEmptyRoot(root string) error {
	if err := os.MkdirAll(root, 0755); err != nil {
		return fmt.Errorf("creating rootfs destination %q: %w", root, err)
	}
	dir, err := os.Open(root)
	if err != nil {
		return fmt.Errorf("opening rootfs destination %q: %w", root, err)
	}
	defer dir.Close()
	if _, err := dir.Readdirnames(1); err == nil {
		return fmt.Errorf("rootfs destination %q is not empty", root)
	} else if err != io.EOF {
		return fmt.Errorf("checking rootfs destination %q: %w", root, err)
	}
	// Storage parents are private, but the directory itself becomes guest /.
	// Normalize an existing cache directory so host metadata does not make the
	// guest root unsearchable by non-root users. A layer entry for . may still
	// override this default during extraction.
	if err := os.Chmod(root, 0755); err != nil {
		return fmt.Errorf("setting rootfs destination mode: %w", err)
	}
	return nil
}

func applyContentLayer(ctx context.Context, store content.Store, root string, layer ocispec.Descriptor, committed bool, owners *ownershipState, restrictive layerDirectoryModes, progress ProgressFunc, index, count int) error {
	readerAt, err := store.ReaderAt(ctx, layer)
	if err != nil {
		return err
	}
	defer readerAt.Close()
	reader := io.Reader(content.NewReader(readerAt))
	if progress != nil {
		progress(ProgressEvent{Phase: ProgressExtracting, Descriptor: layer, Total: layer.Size, Index: index, Count: count})
		reader = &progressReader{reader: reader, desc: layer, progress: progress, index: index, count: count}
	}
	if err := applyLayerWithOwnership(ctx, root, reader, committed, owners, restrictive); err != nil {
		return err
	}
	if progress != nil {
		progress(ProgressEvent{Phase: ProgressExtracted, Descriptor: layer, Current: layer.Size, Total: layer.Size, Index: index, Count: count})
	}
	return nil
}

type progressReader struct {
	reader   io.Reader
	desc     ocispec.Descriptor
	progress ProgressFunc
	current  int64
	index    int
	count    int
}

func (r *progressReader) Read(dst []byte) (int, error) {
	n, err := r.reader.Read(dst)
	r.current += int64(n)
	if n != 0 {
		r.progress(ProgressEvent{Phase: ProgressExtracting, Descriptor: r.desc, Current: r.current, Total: r.desc.Size, Index: r.index, Count: r.count})
	}
	return n, err
}

func applyLayer(ctx context.Context, root string, compressed io.Reader) error {
	return applyLayerWithOwnership(ctx, root, compressed, false, nil, nil)
}

// applyLayerWithOwnership extracts a layer into root. committed reports
// whether ttc commit wrote the layer, whose sparse members a sparseFiller
// extracts. restrictive, unless nil, holds the directories of root whose
// modes deny their owner a permission, which it relaxes for the layer's
// extraction alone, and updates: root started empty and gained its
// directories from the layers that updated restrictive, the only ones whose
// modes can deny a permission. With restrictive nil, it relaxes what a walk
// of root finds.
func applyLayerWithOwnership(ctx context.Context, root string, compressed io.Reader, committed bool, owners *ownershipState, restrictive layerDirectoryModes) error {
	stream, err := compression.DecompressStream(compressed)
	if err != nil {
		return fmt.Errorf("decompressing layer: %w", err)
	}
	defer stream.Close()

	// OCI directory modes describe the completed layer, not permissions that
	// should prevent extraction of later entries. A privileged extractor can
	// traverse and write through modes such as 0550 using CAP_DAC_OVERRIDE,
	// but TTC's rootless extractor cannot. Temporarily grant the invoking user
	// access to existing and newly declared directories, then restore the
	// image's exact modes after the complete layer has been applied.
	directoryModes := make(layerDirectoryModes)
	relax := directoryModes.relaxExisting
	if restrictive != nil {
		relax = func(root string) error { return directoryModes.relaxRestrictive(root, restrictive) }
	}
	if err := relax(root); err != nil {
		return fmt.Errorf("preparing layer directories: %w", err)
	}
	// The regular files that the layer holds as sparse members, which
	// containerd writes whole, unless a sparseFiller extracts them.
	var sparse []string
	layer := io.Reader(stream)
	var filler *sparseFiller
	if committed {
		filler, layer = newSparseFiller(root, stream)
	}
	filter := func(header *tar.Header) (bool, error) {
		if filler != nil {
			if fill, err := filler.filter(header); fill || err != nil {
				return false, err
			}
		}
		// containerd skips device nodes only when it detects that extraction is
		// running inside a host user namespace. TTC is rootless in both daemon
		// isolation modes, so unsafe-no-host-isolation would otherwise attempt a
		// host mknod(2) and fail with EPERM. Container /dev is supplied by the
		// Sentry, not by immutable image contents.
		if header.Typeflag == tar.TypeBlock || header.Typeflag == tar.TypeChar {
			return false, nil
		}
		if owners != nil {
			accepted, err := owners.record(header)
			if err != nil || !accepted {
				return accepted, err
			}
		}
		accepted, err := directoryModes.record(header)
		if accepted && err == nil {
			if filler != nil {
				filler.accepted(header)
			} else if header.Typeflag == tar.TypeReg && sparsefile.IsTarSparse(header) {
				sparse = append(sparse, header.Name)
			}
			// containerd gives the inode that a hard link links the link's
			// mode and times.
			if header.Typeflag == tar.TypeLink && owners != nil {
				if err := owners.inherited.copyUp(root, header.Linkname); err != nil {
					return false, fmt.Errorf("copying %q up from the base root: %w", header.Linkname, err)
				}
			}
		}
		return accepted, err
	}
	_, applyErr := archive.Apply(ctx, root, layer, archive.WithNoSameOwner(), archive.WithFilter(filter))
	// containerd defers directory timestamps until the complete tar stream has
	// been applied. A valid diff may declare a directory and then remove it with
	// a later whiteout (dpkg-generated TTC layers do this for transient
	// *.dpkg-new trees). In that case extraction is complete and the only
	// failure is the deferred timestamp syscall observing the intended final
	// absence. Do not reject the otherwise fully applied layer. Keep the string
	// qualification narrow: an unrelated ENOENT during entry extraction still
	// indicates a malformed layer.
	if applyErr != nil && errors.Is(applyErr, os.ErrNotExist) &&
		strings.Contains(applyErr.Error(), "failed call to UtimesNanoAt for ") {
		applyErr = nil
	}
	if filler != nil {
		if err := filler.stop(); err != nil && applyErr == nil {
			applyErr = err
		}
	}
	if applyErr == nil {
		holeSparseMembers(root, sparse)
	}
	restoreErr := directoryModes.restore(root, restrictive)
	if applyErr != nil {
		if restoreErr != nil {
			return fmt.Errorf("extracting layer: %w (also restoring directory modes: %v)", applyErr, restoreErr)
		}
		return fmt.Errorf("extracting layer: %w", applyErr)
	}
	if restoreErr != nil {
		return fmt.Errorf("restoring layer directory modes: %w", restoreErr)
	}
	return nil
}

// holeSparseMembers makes holes again of the pages of zeros of the regular
// files that a layer held as sparse members, named names, which containerd
// wrote whole: of a layer that ttc commit did not write, which no
// sparseFiller reads. It is best effort: a file it cannot make holes of
// keeps its zeros, the same content.
func holeSparseMembers(root string, names []string) {
	for _, name := range names {
		target, err := extractedPath(root, name)
		if err != nil {
			continue
		}
		_ = holeZeros(target)
	}
}

// extractedPath returns where beneath root containerd extracts the member
// named name, as containerd resolves the name: through the symbolic links of
// its directories, beneath root.
func extractedPath(root, name string) (string, error) {
	parent, base := filepath.Split(name)
	parent, err := continuityfs.RootPath(root, parent)
	if err != nil {
		return "", err
	}
	return filepath.Join(parent, filepath.Join("/", base)), nil
}

// holeZeros makes a hole of each page of zeros of the regular file at path,
// which keeps its mode and its times.
func holeZeros(path string) error {
	var stat unix.Stat_t
	if err := unix.Lstat(path, &stat); err != nil {
		return err
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFREG {
		return nil
	}
	mode := uint32(stat.Mode & 07777)
	if mode&0600 != 0600 {
		if err := unix.Chmod(path, mode|0600); err != nil {
			return err
		}
	}
	// A write, as punching a hole is, may clear set-user-ID and
	// set-group-ID bits, which the mode gets back too.
	defer unix.Chmod(path, mode)
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	file := os.NewFile(uintptr(fd), path)
	_, punchErr := sparsefile.PunchZeros(file, stat.Size)
	closeErr := file.Close()
	// Punching holes set the modification time: the layer's stays.
	timesErr := unix.UtimesNanoAt(unix.AT_FDCWD, path, []unix.Timespec{stat.Atim, stat.Mtim}, unix.AT_SYMLINK_NOFOLLOW)
	return errors.Join(punchErr, closeErr, timesErr)
}

// sparseRecord is the PAX record that marks the members a sparseFiller puts
// in a sparse member's place, its value sparsePlaceholder or sparseFill.
const (
	sparseRecord      = "TTC.sparse"
	sparsePlaceholder = "placeholder"
	sparseFill        = "fill"
)

// sparseFillerBuffer is how much of a layer a sparseFiller buffers on each
// side of its pipe to containerd.
const sparseFillerBuffer = 1 << 20

// errExtractionStopped stops a sparseFiller whose extraction stopped.
var errExtractionStopped = errors.New("layer extraction stopped")

// sparseFiller extracts the sparse members of a layer that containerd
// extracts, holes and all: containerd writes each zero of a sparse member to
// the host's disk, which took a container of an image committed with two
// sparse files of 1 GiB 2 s longer to start, and punching the holes again
// afterwards took longer still.
//
// It reads the layer and gives containerd, in each sparse member's place, an
// empty placeholder member, which containerd makes as it would the member,
// with its mode, times and extended attributes, and right after it a fill
// member, which containerd's filter skips: by the time the filter gets the
// fill member, containerd made the placeholder, and containerd then waits for
// the rest of the layer while the filler writes the member's content into the
// file the filter found.
type sparseFiller struct {
	root string
	// pending is the name of the placeholder that containerd's filter
	// accepted last, until the filter gets the next member.
	pending string
	// targets passes the file of each placeholder from the filter to the
	// filler: "" if containerd made none.
	targets chan string
	// stopped is closed once containerd's extraction stopped.
	stopped chan struct{}
	reader  *io.PipeReader
	result  chan error
}

// newSparseFiller returns a sparseFiller of the layer that stream reads, and
// the layer it gives containerd to extract beneath root.
func newSparseFiller(root string, stream io.Reader) (*sparseFiller, io.Reader) {
	reader, writer := io.Pipe()
	f := &sparseFiller{
		root:    filepath.Clean(root),
		targets: make(chan string, 1),
		stopped: make(chan struct{}),
		reader:  reader,
		result:  make(chan error, 1),
	}
	go func() {
		err := f.copy(stream, writer)
		writer.CloseWithError(err)
		f.result <- err
	}()
	return f, bufio.NewReaderSize(reader, sparseFillerBuffer)
}

// copy copies the layer that stream reads to output, and fills each sparse
// member once containerd made its placeholder.
func (f *sparseFiller) copy(stream io.Reader, output io.Writer) error {
	buffered := bufio.NewWriterSize(output, sparseFillerBuffer)
	reader := tar.NewReader(stream)
	writer := tar.NewWriter(buffered)
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			if err := writer.Close(); err != nil {
				return err
			}
			return buffered.Flush()
		}
		if err != nil {
			return err
		}
		// Only the filler marks members.
		delete(header.PAXRecords, sparseRecord)
		if header.Typeflag != tar.TypeReg || !sparsefile.IsTarSparse(header) || strings.HasPrefix(path.Base(header.Name), ".wh.") {
			if err := writer.WriteHeader(header); err != nil {
				return err
			}
			if _, err := io.Copy(writer, reader); err != nil {
				return err
			}
			continue
		}
		placeholder := *header
		placeholder.Size = 0
		placeholder.PAXRecords = maps.Clone(header.PAXRecords)
		if placeholder.PAXRecords == nil {
			placeholder.PAXRecords = make(map[string]string)
		}
		placeholder.PAXRecords[sparseRecord] = sparsePlaceholder
		placeholder.Format = tar.FormatPAX
		fill := tar.Header{
			Typeflag:   tar.TypeReg,
			Name:       header.Name,
			Mode:       0600,
			ModTime:    time.Unix(0, 0),
			PAXRecords: map[string]string{sparseRecord: sparseFill},
			Format:     tar.FormatPAX,
		}
		if err := writer.WriteHeader(&placeholder); err != nil {
			return err
		}
		if err := writer.WriteHeader(&fill); err != nil {
			return err
		}
		if err := buffered.Flush(); err != nil {
			return err
		}
		var target string
		select {
		case target = <-f.targets:
		case <-f.stopped:
			return errExtractionStopped
		}
		if target == "" {
			// containerd made no file of the member, whose content
			// Next skips.
			continue
		}
		if err := fillSparse(target, reader, header.Size); err != nil {
			return fmt.Errorf("extracting sparse member %q: %w", header.Name, err)
		}
	}
}

// filter handles, from containerd's filter, a member that containerd is
// about to extract: it reports whether the member is a fill member, which
// containerd must skip.
func (f *sparseFiller) filter(header *tar.Header) (bool, error) {
	pending := f.pending
	f.pending = ""
	if header.PAXRecords[sparseRecord] != sparseFill {
		return false, nil
	}
	target := ""
	if pending != "" {
		var err error
		if target, err = extractedPath(f.root, pending); err != nil {
			return true, err
		}
		if target == f.root {
			// containerd ignores such a member.
			target = ""
		}
	}
	select {
	case f.targets <- target:
		return true, nil
	default:
		return true, fmt.Errorf("fill member %q follows another", header.Name)
	}
}

// accepted notes, from containerd's filter, a member that containerd will
// extract.
func (f *sparseFiller) accepted(header *tar.Header) {
	if header.PAXRecords[sparseRecord] == sparsePlaceholder {
		f.pending = header.Name
	}
}

// stop stops the filler, once containerd's extraction stopped, and returns
// its error.
func (f *sparseFiller) stop() error {
	close(f.stopped)
	f.reader.CloseWithError(errExtractionStopped)
	if err := <-f.result; !errors.Is(err, errExtractionStopped) {
		return err
	}
	return nil
}

// fillSparse writes size bytes of content, holes and all, into the empty
// regular file at path, which keeps its mode and its times.
func fillSparse(path string, content io.Reader, size int64) error {
	var stat unix.Stat_t
	if err := unix.Lstat(path, &stat); err != nil {
		return err
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFREG || stat.Size != 0 {
		return fmt.Errorf("%s is not the empty file of the member", path)
	}
	mode := uint32(stat.Mode & 07777)
	if mode&0200 == 0 {
		if err := unix.Chmod(path, mode|0200); err != nil {
			return err
		}
	}
	err := writeSparse(path, content, size, stat.Ino)
	timesErr := unix.UtimesNanoAt(unix.AT_FDCWD, path, []unix.Timespec{stat.Atim, stat.Mtim}, unix.AT_SYMLINK_NOFOLLOW)
	// A write may clear set-user-ID and set-group-ID bits, which the mode
	// gets back too.
	return errors.Join(err, timesErr, unix.Chmod(path, mode))
}

// writeSparse writes size bytes of content, holes and all, into the empty
// regular file at path, of inode ino.
func writeSparse(path string, content io.Reader, size int64, ino uint64) error {
	fd, err := unix.Open(path, unix.O_WRONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	file := os.NewFile(uintptr(fd), path)
	defer file.Close()
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return err
	}
	if stat.Ino != ino || stat.Size != 0 {
		return fmt.Errorf("%s changed", path)
	}
	// A size beyond the file system's fails before its holes are read, which
	// Go's tar.Reader yields as zeros.
	if err := file.Truncate(size); err != nil {
		return err
	}
	if _, err := sparsefile.Copy(file, content, size); err != nil {
		return err
	}
	return file.Close()
}

type layerDirectoryModes map[string]os.FileMode

func (m layerDirectoryModes) relaxExisting(root string) (retErr error) {
	err := filepath.WalkDir(root, func(current string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(root, current)
		if err != nil {
			return err
		}
		relative = filepath.ToSlash(relative)
		m[relative] = info.Mode()
		if info.Mode().Perm()&0700 == 0700 {
			return nil
		}
		return os.Chmod(current, info.Mode()|0700)
	})
	if err == nil {
		return nil
	}
	if restoreErr := m.restore(root, nil); restoreErr != nil {
		return fmt.Errorf("%w (also rolling back directory modes: %v)", err, restoreErr)
	}
	return err
}

// relaxRestrictive is relaxExisting of the directories restrictive holds,
// with the modes it holds for them, parents first. It opens none of them, as
// their modes may deny reading them, but their parents, beneath root.
func (m layerDirectoryModes) relaxRestrictive(root string, restrictive layerDirectoryModes) (retErr error) {
	paths := make([]string, 0, len(restrictive))
	for relative := range restrictive {
		paths = append(paths, relative)
	}
	sort.Slice(paths, func(i, j int) bool {
		if di, dj := directoryDepth(paths[i]), directoryDepth(paths[j]); di != dj {
			return di < dj
		}
		return paths[i] < paths[j]
	})
	defer func() {
		if retErr != nil {
			if restoreErr := m.restore(root, nil); restoreErr != nil {
				retErr = fmt.Errorf("%w (also rolling back directory modes: %v)", retErr, restoreErr)
			}
		}
	}()
	var rootDir *os.File
	defer func() {
		if rootDir != nil {
			rootDir.Close()
		}
	}()
	for _, relative := range paths {
		mode := restrictive[relative]
		if relative != "." {
			if rootDir == nil {
				var err error
				if rootDir, err = os.Open(root); err != nil {
					return err
				}
			}
			parent, err := openDirectoryBeneath(rootDir, path.Dir(relative))
			if err != nil {
				return err
			}
			if parent == nil {
				continue
			}
			var stat unix.Stat_t
			err = unix.Fstatat(int(parent.Fd()), path.Base(relative), &stat, unix.AT_SYMLINK_NOFOLLOW)
			parent.Close()
			if errors.Is(err, unix.ENOENT) || (err == nil && stat.Mode&unix.S_IFMT != unix.S_IFDIR) {
				continue
			}
			if err != nil {
				return fmt.Errorf("finding %q: %w", relative, err)
			}
		}
		m[relative] = mode
		if err := os.Chmod(filepath.Join(root, relative), mode|0700); err != nil {
			return err
		}
	}
	return nil
}

func (m layerDirectoryModes) record(header *tar.Header) (bool, error) {
	if header.Typeflag != tar.TypeDir {
		return true, nil
	}
	relative, err := ownership.CleanPath(header.Name)
	if err != nil {
		return false, err
	}
	m[relative] = header.FileInfo().Mode()
	header.Mode |= 0700
	return true, nil
}

func directoryDepth(relative string) int {
	if relative == "." {
		return 0
	}
	return strings.Count(relative, "/") + 1
}

// restore gives each directory of m that is still there its mode, and,
// unless restrictive is nil, makes restrictive hold those whose modes deny
// their owner a permission.
func (m layerDirectoryModes) restore(root string, restrictive layerDirectoryModes) error {
	paths := make([]string, 0, len(m))
	for relative := range m {
		paths = append(paths, relative)
	}
	// Restore children before parents so a final non-searchable parent cannot
	// prevent restoration of entries beneath it.
	sort.Slice(paths, func(i, j int) bool {
		iDepth := directoryDepth(paths[i])
		jDepth := directoryDepth(paths[j])
		if iDepth != jDepth {
			return iDepth > jDepth
		}
		return paths[i] < paths[j]
	})
	clear(restrictive)
	rootDir, err := os.Open(root)
	if err != nil {
		return err
	}
	defer rootDir.Close()
	for _, relative := range paths {
		dir, err := openDirectoryBeneath(rootDir, relative)
		if err != nil {
			return err
		}
		if dir == nil {
			continue
		}
		err = dir.Chmod(m[relative])
		dir.Close()
		if err != nil {
			return err
		}
		if restrictive != nil && m[relative].Perm()&0700 != 0700 {
			restrictive[relative] = m[relative]
		}
	}
	return nil
}

// openDirectoryBeneath opens the directory at relative, a slash-separated
// path beneath root, through no symbolic link: a layer may have replaced a
// directory recorded before it was applied, or one of its ancestors, with a
// link, even one out of the image, and what is now at the path is not the
// directory recorded. It returns nil if no directory is there so.
func openDirectoryBeneath(root *os.File, relative string) (*os.File, error) {
	fd, err := unix.Dup(int(root.Fd()))
	if err != nil {
		return nil, err
	}
	for _, component := range strings.Split(relative, "/") {
		if component == "." || component == "" {
			continue
		}
		next, err := unix.Openat(fd, component, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		unix.Close(fd)
		if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.ELOOP) {
			return nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("opening %q: %w", relative, err)
		}
		fd = next
	}
	return os.NewFile(uintptr(fd), relative), nil
}

type ownershipRecord struct {
	owner         ownership.Owner
	virtualXattrs map[string][]byte
	sequence      uint64
}

type ownershipState struct {
	entries map[string]ownershipRecord
	groups  map[string]uint64
	// members holds the paths of each hardlink group, and children the
	// recorded paths directly beneath each path, recorded or implied. With
	// them, relinking a group or deleting a subtree costs what the group or
	// subtree holds, not a scan of every path recorded so far: each file of
	// a layer deletes the subtree it may replace, and a layer of 200,000
	// files took seven minutes.
	members   map[uint64]map[string]struct{}
	children  map[string]map[string]struct{}
	sequence  uint64
	nextGroup uint64
	// inherited, unless nil, holds the inodes of the base that the root was
	// made from (see linkBaseRoot).
	inherited *inheritance
}

func newOwnershipState() *ownershipState {
	return &ownershipState{
		entries: map[string]ownershipRecord{
			".": {owner: ownership.Owner{}},
		},
		groups:   make(map[string]uint64),
		members:  make(map[uint64]map[string]struct{}),
		children: make(map[string]map[string]struct{}),
	}
}

// index records rel beneath each of its ancestors. Every path beneath an
// indexed path is indexed up to the root, so indexing stops at the first
// ancestor that already is.
func (s *ownershipState) index(rel string) {
	for rel != "." {
		parent := path.Dir(rel)
		siblings := s.children[parent]
		if siblings == nil {
			siblings = make(map[string]struct{})
			s.children[parent] = siblings
		}
		if _, ok := siblings[rel]; ok {
			return
		}
		siblings[rel] = struct{}{}
		rel = parent
	}
}

// join puts rel in hardlink group, and out of any other.
func (s *ownershipState) join(rel string, group uint64) {
	s.leave(rel)
	s.groups[rel] = group
	members := s.members[group]
	if members == nil {
		members = make(map[string]struct{})
		s.members[group] = members
	}
	members[rel] = struct{}{}
	s.index(rel)
}

// leave takes rel out of its hardlink group, if it is in one.
func (s *ownershipState) leave(rel string) {
	group, ok := s.groups[rel]
	if !ok {
		return
	}
	delete(s.groups, rel)
	delete(s.members[group], rel)
	if len(s.members[group]) == 0 {
		delete(s.members, group)
	}
}

// forget deletes what is recorded for rel itself.
func (s *ownershipState) forget(rel string) {
	delete(s.entries, rel)
	s.leave(rel)
}

func (s *ownershipState) record(header *tar.Header) (bool, error) {
	rel, err := ownership.CleanPath(header.Name)
	if err != nil {
		return false, err
	}
	base := path.Base(rel)
	dir := path.Dir(rel)
	if base == ".wh..wh..opq" {
		s.deleteChildren(dir)
		return true, nil
	}
	if strings.HasPrefix(base, ".wh.") {
		target, err := ownership.CleanPath(path.Join(dir, strings.TrimPrefix(base, ".wh.")))
		if err != nil {
			return false, err
		}
		s.deleteSubtree(target)
		return true, nil
	}
	if header.Typeflag == tar.TypeXGlobalHeader {
		return true, nil
	}
	if header.Uid < 0 || uint64(header.Uid) > math.MaxUint32 || header.Gid < 0 || uint64(header.Gid) > math.MaxUint32 {
		return false, fmt.Errorf("image path %q has invalid owner %d:%d", header.Name, header.Uid, header.Gid)
	}
	virtualXattrs := takeVirtualXattrs(header)
	s.sequence++
	record := ownershipRecord{
		owner:         ownership.Owner{UID: uint32(header.Uid), GID: uint32(header.Gid)},
		virtualXattrs: virtualXattrs,
		sequence:      s.sequence,
	}
	switch header.Typeflag {
	case tar.TypeDir:
		// A directory header merges with an existing directory, but replaces a
		// non-directory at the same path. Either way it is not a hardlink.
		_, replacesNonDirectory := s.groups[rel]
		if previous, ok := s.entries[rel]; ok && !replacesNonDirectory {
			record.virtualXattrs = mergeVirtualXattrs(previous.virtualXattrs, virtualXattrs)
		}
		s.leave(rel)
		s.entries[rel] = record
		s.index(rel)
	case tar.TypeLink:
		s.deleteSubtree(rel)
		target, err := ownership.CleanPath(header.Linkname)
		if err != nil {
			return false, fmt.Errorf("invalid hardlink target for %q: %w", header.Name, err)
		}
		if targetRecord, ok := s.entries[target]; ok {
			record.virtualXattrs = mergeVirtualXattrs(targetRecord.virtualXattrs, virtualXattrs)
		}
		group, ok := s.groups[target]
		if !ok {
			s.nextGroup++
			group = s.nextGroup
			s.join(target, group)
		}
		// The archive extractor applies the link header owner with lchown(2), which changes
		// the shared inode and therefore every existing alias.
		for name := range s.members[group] {
			s.entries[name] = record
		}
		s.join(rel, group)
		s.entries[rel] = record
	default:
		s.deleteSubtree(rel)
		s.nextGroup++
		s.join(rel, s.nextGroup)
		s.entries[rel] = record
	}
	return true, nil
}

func takeVirtualXattrs(header *tar.Header) map[string][]byte {
	var virtual map[string][]byte
	for key, value := range header.PAXRecords {
		if !strings.HasPrefix(key, "SCHILY.xattr.") {
			continue
		}
		attribute := strings.TrimPrefix(key, "SCHILY.xattr.")
		if virtual == nil {
			virtual = make(map[string][]byte)
		}
		virtual[attribute] = []byte(value)
		// Immutable image xattrs are guest metadata. Keeping every namespace in
		// TTC's manifest avoids depending on host xattr support (notably NFS) and
		// avoids privileged security.*, trusted.*, and ACL operations. The image
		// gofer merges these values with any host-backed attributes when serving
		// the guest.
		delete(header.PAXRecords, key)
	}
	return virtual
}

func mergeVirtualXattrs(base, updates map[string][]byte) map[string][]byte {
	if len(base) == 0 && len(updates) == 0 {
		return nil
	}
	merged := make(map[string][]byte, len(base)+len(updates))
	for name, value := range base {
		merged[name] = append([]byte(nil), value...)
	}
	for name, value := range updates {
		merged[name] = append([]byte(nil), value...)
	}
	return merged
}

// deleteSubtree deletes what is recorded for rel and every path beneath it.
func (s *ownershipState) deleteSubtree(rel string) {
	if rel != "." {
		s.deleteChildren(rel)
	}
	s.forget(rel)
}

// deleteChildren deletes what is recorded for every path beneath rel.
func (s *ownershipState) deleteChildren(rel string) {
	for child := range s.children[rel] {
		s.deleteChildren(child)
		s.forget(child)
	}
	delete(s.children, rel)
}

type inodeKey struct {
	dev uint64
	ino uint64
}

type inodeOwners struct {
	paths    []string
	winner   ownershipRecord
	hasOwner bool
}

func (s *ownershipState) finalize(root string) (*ownership.Manifest, error) {
	manifest := ownership.NewManifest()
	// The roots made from this one may link its files (see RootFSBase): its
	// guests see the link counts and the change times that it alone gives
	// its files.
	manifest.Inodes = &ownership.Inodes{Ctime: time.Now().UnixNano()}
	inodes := make(map[inodeKey]*inodeOwners)
	// chmod(2) on one hard link changes every alias. Retain the first observed
	// image mode so all aliases receive the same guest-visible mode even after
	// the first path is made host-readable.
	inodeModes := make(map[inodeKey]uint32)
	err := filepath.WalkDir(root, func(name string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(root, name)
		if err != nil {
			return err
		}
		rel, err = ownership.CleanPath(rel)
		if err != nil {
			return err
		}
		record, ok := s.entries[rel]
		if !ok {
			record = ownershipRecord{owner: ownership.Owner{}}
		}
		manifest.Entries[rel] = record.owner
		if len(record.virtualXattrs) != 0 {
			manifest.Xattrs[rel] = mergeVirtualXattrs(nil, record.virtualXattrs)
		}

		info, err := entry.Info()
		if err != nil {
			return err
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			return fmt.Errorf("image path %q has unsupported stat metadata", name)
		}
		key := inodeKey{dev: uint64(stat.Dev), ino: stat.Ino}
		inherited := s.inherited.holds(key)
		guestMode, seenMode := inodeModes[key]
		if !seenMode {
			guestMode = uint32(stat.Mode) & 07777
			if inherited {
				// The base's finalize may have relaxed it.
				mode, ok := s.inherited.guestMode(rel, key, uint32(stat.Mode))
				if !ok {
					return fmt.Errorf("image path %q changed a file of the base root", rel)
				}
				guestMode = mode
			}
			inodeModes[key] = guestMode
		}
		var relaxed os.FileMode
		switch {
		case entry.IsDir() && guestMode&0500 != 0500:
			relaxed = 0500
		case info.Mode().IsRegular() && guestMode&0400 == 0:
			relaxed = 0400
		}
		hostMode := uint32(stat.Mode) & 07777
		if info.Mode()|relaxed != info.Mode() {
			if inherited {
				return fmt.Errorf("image path %q would change a file of the base root", rel)
			}
			// The immutable image gofer is read-only, so these extra host bits
			// provide backing access without granting guest writes. fsgofer
			// reports guestMode from the manifest instead.
			if err := os.Chmod(name, info.Mode()|relaxed); err != nil {
				return fmt.Errorf("making immutable image path %q host-readable: %w", name, err)
			}
			hostMode |= uint32(relaxed)
		}
		// A prior hard-link alias, or the base's finalize, may already have
		// relaxed the shared inode: the common pre-relaxation mode stays.
		if hostMode != guestMode {
			manifest.Modes[rel] = guestMode
		}
		// No path but one links an inherited inode that one path linked:
		// copyUp copies one up before a layer links it again.
		if stat.Nlink < 2 || entry.IsDir() || s.inherited.alone(key) {
			return nil
		}
		group := inodes[key]
		if group == nil {
			group = &inodeOwners{}
			inodes[key] = group
		}
		group.paths = append(group.paths, rel)
		if !group.hasOwner || record.sequence > group.winner.sequence {
			group.winner = record
			group.hasOwner = true
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, group := range inodes {
		for _, rel := range group.paths {
			manifest.Entries[rel] = group.winner.owner
			if len(group.winner.virtualXattrs) != 0 {
				manifest.Xattrs[rel] = mergeVirtualXattrs(nil, group.winner.virtualXattrs)
			} else {
				delete(manifest.Xattrs, rel)
			}
			if len(group.paths) > 1 {
				if manifest.Inodes.Links == nil {
					manifest.Inodes.Links = make(map[string]uint32)
				}
				manifest.Inodes.Links[rel] = uint32(len(group.paths))
			}
		}
	}
	return manifest, nil
}
