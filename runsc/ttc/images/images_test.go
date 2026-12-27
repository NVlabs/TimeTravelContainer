// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package images

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/containerd/containerd/v2/core/content"
	containerdimages "github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/platforms"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"gvisor.dev/gvisor/pkg/ttcvolume"
)

func TestContentReuse(t *testing.T) {
	before := map[string]int64{"sha256:old": 60}
	after := map[string]int64{"sha256:old": 60, "sha256:new": 40}
	if got, want := contentReuse(before, after, 100), (PullStats{DownloadedBytes: 40, ReusedBytes: 60}); got != want {
		t.Fatalf("contentReuse=%+v, want %+v", got, want)
	}
	if got := contentReuse(after, after, 100); got.DownloadedBytes != 0 || got.ReusedBytes != 100 {
		t.Fatalf("full reuse=%+v", got)
	}
	if got := contentReuse(nil, map[string]int64{"extra": 120}, 100); got.DownloadedBytes != 100 || got.ReusedBytes != 0 {
		t.Fatalf("capped download=%+v", got)
	}
}

func TestDefaultPlatformIsLinuxGuest(t *testing.T) {
	matcher, err := platformMatcher("")
	if err != nil {
		t.Fatal(err)
	}
	guest := platforms.Normalize(ocispec.Platform{OS: "linux", Architecture: runtime.GOARCH})
	if !matcher.Match(guest) {
		t.Fatalf("default matcher does not match guest platform %+v", guest)
	}
	if matcher.Match(ocispec.Platform{OS: "darwin", Architecture: runtime.GOARCH}) {
		t.Fatalf("default matcher unexpectedly matches Darwin host platform")
	}
}

func TestNativeCatalogPinsContentUntilFamilyRemoval(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	target := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageConfig,
		Digest:    "sha256:2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824",
		Size:      5,
	}
	store, err := openNativeStore(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := content.WriteBlob(ctx, store.content, "test-config", bytes.NewReader([]byte("hello")), target); err != nil {
		store.close()
		t.Fatal(err)
	}
	reference := "docker.io/library/test:latest"
	store.catalog.Images[reference] = imageRecord{
		Info:   Info{Reference: reference, Digest: target.Digest.String(), Platform: "linux/amd64"},
		Target: target,
	}
	if err := store.saveCatalog(); err != nil {
		store.close()
		t.Fatal(err)
	}
	store.close()

	leaseID := ContainerLeaseID("family")
	if err := CreateContentLease(ctx, ContentLeaseOptions{Root: root, LeaseID: leaseID, Digest: target.Digest.String()}); err != nil {
		t.Fatalf("CreateContentLease: %v", err)
	}
	if err := Delete(ctx, DeleteOptions{Root: root, Reference: reference, Digest: target.Digest.String()}); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	store, err = openNativeStore(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.content.Info(ctx, target.Digest); err != nil {
		store.close()
		t.Fatalf("leased content was collected: %v", err)
	}
	store.close()
	if err := DeleteContentLease(ctx, ContentLeaseOptions{Root: root, LeaseID: leaseID}); err != nil {
		t.Fatalf("DeleteContentLease: %v", err)
	}
	store, err = openNativeStore(root)
	if err != nil {
		t.Fatal(err)
	}
	defer store.close()
	if _, err := store.content.Info(ctx, target.Digest); err == nil {
		t.Fatal("unreferenced content remains after family pin removal")
	}
}

func TestNativeDeleteGuardsAgainstRetargetedTag(t *testing.T) {
	root := t.TempDir()
	store, err := openNativeStore(root)
	if err != nil {
		t.Fatal(err)
	}
	reference := "docker.io/library/test:latest"
	store.catalog.Images[reference] = imageRecord{
		Info: Info{Reference: reference, Digest: "sha256:" + strings.Repeat("a", 64)},
	}
	if err := store.saveCatalog(); err != nil {
		store.close()
		t.Fatal(err)
	}
	store.close()
	err = Delete(context.Background(), DeleteOptions{Root: root, Reference: reference, Digest: "sha256:" + strings.Repeat("b", 64)})
	if err == nil || !strings.Contains(err.Error(), "changed from") {
		t.Fatalf("Delete retarget guard error=%v", err)
	}
}

// A tag names a stored image by another reference, as Docker's does: a
// reference that named another image names this one instead, and that
// one's content is collected when nothing else keeps it.
func TestTagNamesAStoredImageByAnotherReference(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	hello := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageConfig,
		Digest:    "sha256:2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824",
		Size:      5,
	}
	world := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageConfig,
		Digest:    "sha256:486ea46224d1bb4fb680f34f7c9ad96a8f24ec88be73ea8e5a6c65260e9cb8a7",
		Size:      5,
	}
	created := time.Date(2026, time.March, 1, 0, 0, 0, 0, time.UTC)
	store, err := openNativeStore(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, blob := range []struct {
		reference string
		data      string
		target    ocispec.Descriptor
	}{{"docker.io/library/a:1", "hello", hello}, {"docker.io/library/b:1", "world", world}} {
		if err := content.WriteBlob(ctx, store.content, blob.data, bytes.NewReader([]byte(blob.data)), blob.target); err != nil {
			store.close()
			t.Fatal(err)
		}
		store.catalog.Images[blob.reference] = imageRecord{
			Info: Info{
				Reference: blob.reference, Digest: blob.target.Digest.String(), Platform: "linux/amd64",
				CreatedAt: created, Labels: map[string]string{"k": blob.data}, PullStats: &PullStats{DownloadedBytes: 5},
			},
			Target: blob.target,
		}
	}
	if err := store.saveCatalog(); err != nil {
		store.close()
		t.Fatal(err)
	}
	store.close()

	info, err := Tag(ctx, TagOptions{Root: root, Source: "a:1", Target: "c"})
	if err != nil || info.Reference != "docker.io/library/c:latest" || info.Digest != hello.Digest.String() ||
		info.PullStats != nil || info.Labels["k"] != "hello" || !info.CreatedAt.Equal(created) || info.Platform != "linux/amd64" {
		t.Fatalf("Tag a:1 as c = %+v, %v", info, err)
	}
	// By a prefix of a digest, over the name of another image.
	if _, err := Tag(ctx, TagOptions{Root: root, Source: "2cf24dba5fb0", Target: "b:1"}); err != nil {
		t.Fatalf("Tag 2cf24dba5fb0 as b:1: %v", err)
	}
	for _, test := range []struct{ source, target, want string }{
		{"nosuch", "d", `image not found: "nosuch"`},
		{"a:1", "Bad:Ref:x", `invalid image reference "Bad:Ref:x"`},
		{"a:1", "d@sha256:" + strings.Repeat("a", 64), "refusing to create a tag with a digest reference"},
	} {
		if _, err := Tag(ctx, TagOptions{Root: root, Source: test.source, Target: test.target}); err == nil || !strings.Contains(err.Error(), test.want) {
			t.Errorf("Tag %s as %s: %v, want %q", test.source, test.target, err, test.want)
		}
	}
	store, err = openNativeStore(root)
	if err != nil {
		t.Fatal(err)
	}
	defer store.close()
	var references []string
	for reference, record := range store.catalog.Images {
		references = append(references, reference)
		if record.Target.Digest != hello.Digest || record.Info.Reference != reference {
			t.Errorf("record of %s = %+v, want the image of a:1", reference, record)
		}
	}
	slices.Sort(references)
	if want := []string{"docker.io/library/a:1", "docker.io/library/b:1", "docker.io/library/c:latest"}; !slices.Equal(references, want) {
		t.Errorf("references = %q, want %q", references, want)
	}
	if _, err := store.content.Info(ctx, world.Digest); err == nil {
		t.Error("the content of the image that b:1 named remains")
	}
	if _, err := store.content.Info(ctx, hello.Digest); err != nil {
		t.Errorf("the content of the tagged image: %v", err)
	}
}

func TestCommitAppliesDockerChangesAndArchiveRoundTrips(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	var recording *refRecordingStore
	saved := newContentStore
	t.Cleanup(func() { newContentStore = saved })
	newContentStore = func(root string) (content.Store, error) {
		store, err := saved(root)
		if err != nil {
			return nil, err
		}
		recording = &refRecordingStore{Store: store}
		return recording, nil
	}
	created := time.Date(2026, time.August, 1, 0, 0, 0, 0, time.UTC)
	config := ocispec.Image{
		Created: &created, Platform: ocispec.Platform{Architecture: "amd64", OS: "linux"},
		Config: ocispec.ImageConfig{Labels: map[string]string{"base": "kept", "override": "old"}},
		RootFS: ocispec.RootFS{Type: "layers"},
	}
	configData, err := json.Marshal(&config)
	if err != nil {
		t.Fatal(err)
	}
	algorithm := ocispec.Descriptor{Digest: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}.Digest.Algorithm()
	configDescriptor := ocispec.Descriptor{MediaType: ocispec.MediaTypeImageConfig, Digest: algorithm.FromBytes(configData), Size: int64(len(configData))}
	manifest := ocispec.Manifest{
		MediaType: ocispec.MediaTypeImageManifest, Config: configDescriptor,
	}
	manifest.SchemaVersion = 2
	manifestData, err := json.Marshal(&manifest)
	if err != nil {
		t.Fatal(err)
	}
	target := ocispec.Descriptor{MediaType: ocispec.MediaTypeImageManifest, Digest: algorithm.FromBytes(manifestData), Size: int64(len(manifestData))}
	store, err := openNativeStore(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := content.WriteBlob(ctx, store.content, "base-config", bytes.NewReader(configData), configDescriptor); err != nil {
		store.close()
		t.Fatal(err)
	}
	if err := content.WriteBlob(ctx, store.content, "base-manifest", bytes.NewReader(manifestData), target); err != nil {
		store.close()
		t.Fatal(err)
	}
	baseReference := "docker.io/library/base:latest"
	store.catalog.Images[baseReference] = imageRecord{Info: Info{Reference: baseReference, Digest: target.Digest.String(), Platform: "linux/amd64"}, Target: target}
	if err := store.saveCatalog(); err != nil {
		store.close()
		t.Fatal(err)
	}
	store.close()

	layerData := make([]byte, 1024)
	var configured ocispec.ImageConfig
	info, err := Commit(ctx, CommitOptions{
		Root: root, BaseDigest: target.Digest.String(), Reference: "session:v1",
		Layer: bytes.NewReader(layerData), Author: "TTC Harness <ttc@example.com>", Message: "prepared session",
		// The container's configuration takes the image's place, and the
		// changes apply to it.
		Configure: func(base ocispec.ImageConfig) ocispec.ImageConfig {
			configured = base
			base.User, base.WorkingDir, base.Entrypoint = "123:45", "/srv", []string{"sh", "-c"}
			base.Cmd = []string{"container", "command"}
			base.Labels = map[string]string{"base": "kept", "override": "container", "container": "label"}
			return base
		},
		Changes: []string{
			"LABEL override=new timetravel.usage=prompt",
			"ENV SESSION_MODE=review",
			`CMD ["agent","run"]`,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Each write the commit made is one a store's close knows for a
	// commit's, to remove it if a killed process leaves it.
	written := slices.DeleteFunc(recording.recorded(), func(ref string) bool { return strings.HasPrefix(ref, "base-") })
	if len(written) != 3 {
		t.Errorf("the commit made writes %q, want its layer's, its config's and its manifest's", written)
	}
	for _, ref := range written {
		if !strings.HasPrefix(ref, commitIngestPrefix) {
			t.Errorf("the commit wrote under ref %q, which does not start with %q", ref, commitIngestPrefix)
		}
	}
	if configured.Labels["override"] != "old" {
		t.Fatalf("Configure was given %+v, want the base image's configuration", configured)
	}
	if info.Labels["base"] != "kept" || info.Labels["override"] != "new" || info.Labels["timetravel.usage"] != "prompt" ||
		info.Labels["container"] != "label" {
		t.Fatalf("committed labels=%v", info.Labels)
	}
	store, err = openNativeStore(root)
	if err != nil {
		t.Fatal(err)
	}
	record := store.catalog.Images["docker.io/library/session:v1"]
	committedManifest, err := containerdimages.Manifest(ctx, store.content, record.Target, platforms.DefaultStrict())
	if err != nil {
		t.Fatal(err)
	}
	if len(committedManifest.Layers) != 1 {
		t.Fatalf("committed layers=%d, want 1", len(committedManifest.Layers))
	}
	committedLayer := committedManifest.Layers[0]
	if committedLayer.MediaType != ocispec.MediaTypeImageLayerGzip || committedLayer.Size >= int64(len(layerData)) {
		t.Fatalf("committed layer=%+v, want compressed layer smaller than %d bytes", committedLayer, len(layerData))
	}
	compressedLayer, err := content.ReadBlob(ctx, store.content, committedLayer)
	if err != nil {
		t.Fatal(err)
	}
	gzipReader, err := gzip.NewReader(bytes.NewReader(compressedLayer))
	if err != nil {
		t.Fatal(err)
	}
	uncompressedLayer, err := io.ReadAll(gzipReader)
	if err != nil {
		t.Fatal(err)
	}
	if err := gzipReader.Close(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(uncompressedLayer, layerData) {
		t.Fatal("committed layer changed while compressing")
	}
	committedConfigData, err := content.ReadBlob(ctx, store.content, committedManifest.Config)
	if err != nil {
		t.Fatal(err)
	}
	var committedConfig ocispec.Image
	if err := json.Unmarshal(committedConfigData, &committedConfig); err != nil {
		t.Fatal(err)
	}
	if committedConfig.Config.Labels["base"] != "kept" || committedConfig.Config.Labels["override"] != "new" ||
		committedConfig.Config.Labels["timetravel.usage"] != "prompt" || committedConfig.Author != "TTC Harness <ttc@example.com>" ||
		!reflect.DeepEqual(committedConfig.Config.Cmd, []string{"agent", "run"}) || !slices.Contains(committedConfig.Config.Env, "SESSION_MODE=review") ||
		len(committedConfig.RootFS.DiffIDs) != 1 || committedConfig.RootFS.DiffIDs[0] != algorithm.FromBytes(layerData) ||
		committedConfig.History[len(committedConfig.History)-1].Comment != "prepared session" ||
		committedConfig.Config.User != "123:45" || committedConfig.Config.WorkingDir != "/srv" ||
		!reflect.DeepEqual(committedConfig.Config.Entrypoint, []string{"sh", "-c"}) {
		t.Fatalf("committed config=%+v", committedConfig)
	}
	alias := record
	alias.Info.Reference = "docker.io/library/session:review"
	store.catalog.Images[alias.Info.Reference] = alias
	if err := store.saveCatalog(); err != nil {
		store.close()
		t.Fatal(err)
	}
	store.close()
	// ConfigOf reads the configuration that the commit stored, which image
	// inspect shows.
	if got, err := ConfigOf(ctx, root, record.Info.Digest); err != nil || !reflect.DeepEqual(got.Config, committedConfig.Config) ||
		got.Author != committedConfig.Author || len(got.History) != len(committedConfig.History) {
		t.Fatalf("ConfigOf=(%+v, %v), want %+v", got, err, committedConfig)
	}
	if _, err := ConfigOf(ctx, root, "sha256:"+strings.Repeat("0", 64)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ConfigOf of an image not stored: %v, want ErrNotFound", err)
	}

	var archive bytes.Buffer
	if err := Save(ctx, SaveOptions{Root: root, Archive: &archive, Images: []string{"session"}}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	var compressed bytes.Buffer
	gzipWriter := gzip.NewWriter(&compressed)
	if _, err := gzipWriter.Write(archive.Bytes()); err != nil {
		t.Fatal(err)
	}
	if err := gzipWriter.Close(); err != nil {
		t.Fatal(err)
	}
	loadedRoot := t.TempDir()
	existingTarget := target.Digest.Algorithm().FromString("existing image")
	existingDigest := existingTarget.String()
	loadedStore, err := openNativeStore(loadedRoot)
	if err != nil {
		t.Fatal(err)
	}
	existingReference := "docker.io/library/session:v1"
	loadedStore.catalog.Images[existingReference] = imageRecord{
		Info: Info{Reference: existingReference, Digest: existingDigest, Platform: "linux/amd64"},
		Target: ocispec.Descriptor{
			MediaType: ocispec.MediaTypeImageManifest,
			Digest:    existingTarget,
		},
	}
	if err := loadedStore.saveCatalog(); err != nil {
		loadedStore.close()
		t.Fatal(err)
	}
	loadedStore.close()
	loaded, err := Load(ctx, LoadOptions{Root: loadedRoot, Archive: bytes.NewReader(compressed.Bytes()), Platform: "linux/amd64"})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	loadedStore, err = openNativeStore(loadedRoot)
	if err != nil {
		t.Fatal(err)
	}
	visible := loadedStore.catalog.Images
	loadedStore.close()
	if len(visible) != 1 || visible[existingReference].Info.Digest != existingDigest {
		t.Fatalf("unpublished load changed the visible catalog: %+v", visible)
	}
	if err := PublishLoaded(ctx, loadedRoot, loaded); err != nil {
		t.Fatalf("PublishLoaded: %v", err)
	}
	published, err := List(ctx, ListOptions{Root: loadedRoot})
	if err != nil {
		t.Fatal(err)
	}
	if len(published) != 2 {
		t.Fatalf("published images=%+v, want two archive tags", published)
	}
	for _, image := range published {
		if image.Reference == existingReference && image.Digest == existingDigest {
			t.Fatalf("published load retained superseded image: %+v", image)
		}
	}
	var references []string
	for _, loadedInfo := range loaded {
		references = append(references, loadedInfo.Info.Reference)
	}
	wantReferences := []string{"docker.io/library/session:review", "docker.io/library/session:v1"}
	if !reflect.DeepEqual(references, wantReferences) {
		t.Fatalf("loaded references=%q, want %q", references, wantReferences)
	}
}

func TestCommittedWhiteoutsSurviveSaveLoadAndMaterialize(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	algorithm := ocispec.Descriptor{Digest: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}.Digest.Algorithm()
	baseLayerData := makeLayer(t, false, []tarEntry{
		{name: "keep", body: "base", mode: 0644},
		{name: "deleted", body: "remove me", mode: 0644},
		{name: "tree/", mode: 0755},
		{name: "tree/old", body: "remove tree", mode: 0644},
		{name: "opaque/", mode: 0755},
		{name: "opaque/old", body: "remove child", mode: 0644},
	})
	baseLayer := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageLayer,
		Digest:    algorithm.FromBytes(baseLayerData),
		Size:      int64(len(baseLayerData)),
	}
	config := ocispec.Image{
		Platform: ocispec.Platform{Architecture: "amd64", OS: "linux"},
		RootFS:   ocispec.RootFS{Type: "layers"},
	}
	config.RootFS.DiffIDs = append(config.RootFS.DiffIDs, baseLayer.Digest)
	configData, err := json.Marshal(&config)
	if err != nil {
		t.Fatal(err)
	}
	configDescriptor := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageConfig,
		Digest:    algorithm.FromBytes(configData),
		Size:      int64(len(configData)),
	}
	manifest := ocispec.Manifest{
		MediaType: ocispec.MediaTypeImageManifest,
		Config:    configDescriptor,
		Layers:    []ocispec.Descriptor{baseLayer},
	}
	manifest.SchemaVersion = 2
	manifestData, err := json.Marshal(&manifest)
	if err != nil {
		t.Fatal(err)
	}
	target := ocispec.Descriptor{
		MediaType: ocispec.MediaTypeImageManifest,
		Digest:    algorithm.FromBytes(manifestData),
		Size:      int64(len(manifestData)),
	}
	store, err := openNativeStore(root)
	if err != nil {
		t.Fatal(err)
	}
	for name, blob := range map[string]struct {
		data       []byte
		descriptor ocispec.Descriptor
	}{
		"base-layer":    {baseLayerData, baseLayer},
		"base-config":   {configData, configDescriptor},
		"base-manifest": {manifestData, target},
	} {
		if err := content.WriteBlob(ctx, store.content, name, bytes.NewReader(blob.data), blob.descriptor); err != nil {
			store.close()
			t.Fatal(err)
		}
	}
	baseReference := "docker.io/library/whiteout-base:latest"
	store.catalog.Images[baseReference] = imageRecord{
		Info:   Info{Reference: baseReference, Digest: target.Digest.String(), Platform: "linux/amd64"},
		Target: target,
	}
	if err := store.saveCatalog(); err != nil {
		store.close()
		t.Fatal(err)
	}
	store.close()

	manager, err := ttcvolume.OpenManager(filepath.Join(t.TempDir(), "volumes"))
	if err != nil {
		t.Fatal(err)
	}
	repository, err := manager.Create("upper")
	if err != nil {
		t.Fatal(err)
	}
	deletions := []string{"deleted", "tree"}
	for _, name := range deletions {
		if _, err := repository.CreateSpecial(ttcvolume.MainBranch, ttcvolume.RootInode, name, "char", 0, 0, 0, 0, 0); err != nil {
			repository.Close()
			t.Fatal(err)
		}
	}
	opaque, err := repository.CreateDirectory(ttcvolume.MainBranch, ttcvolume.RootInode, "opaque", 0755, 0, 0)
	if err != nil {
		repository.Close()
		t.Fatal(err)
	}
	opaqueMeta, err := repository.Inode(ttcvolume.MainBranch, opaque)
	if err != nil {
		repository.Close()
		t.Fatal(err)
	}
	opaqueMeta.Xattrs = map[string]string{"trusted.overlay.opaque": "y"}
	if err := repository.UpdateMetadata(ttcvolume.MainBranch, opaqueMeta); err != nil {
		repository.Close()
		t.Fatal(err)
	}
	newFile, err := repository.CreateRegular(ttcvolume.MainBranch, opaque, "new", 0644, 0, 0)
	if err != nil {
		repository.Close()
		t.Fatal(err)
	}
	if _, _, err := repository.WriteAt(ttcvolume.MainBranch, newFile, []byte("new child"), 0); err != nil {
		repository.Close()
		t.Fatal(err)
	}
	var upperLayer bytes.Buffer
	if err := repository.WriteLayerTar(ttcvolume.MainBranch, &upperLayer); err != nil {
		repository.Close()
		t.Fatal(err)
	}
	if err := repository.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := Commit(ctx, CommitOptions{
		Root: root, BaseDigest: target.Digest.String(), Reference: "whiteout-roundtrip:latest",
		Layer: bytes.NewReader(upperLayer.Bytes()),
	}); err != nil {
		t.Fatal(err)
	}

	var imageArchive bytes.Buffer
	if err := Save(ctx, SaveOptions{Root: root, Archive: &imageArchive, Images: []string{"whiteout-roundtrip:latest"}}); err != nil {
		t.Fatal(err)
	}
	loadedRoot := t.TempDir()
	loaded, err := Load(ctx, LoadOptions{Root: loadedRoot, Archive: bytes.NewReader(imageArchive.Bytes()), Platform: "linux/amd64"})
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded) != 1 {
		t.Fatalf("loaded images=%d, want 1", len(loaded))
	}
	materialized := filepath.Join(t.TempDir(), "rootfs")
	if _, err := MaterializeImportedRootFS(ctx, RootFSOptions{
		StoreRoot: loadedRoot, Root: materialized, Platform: "linux/amd64",
	}, loaded[0]); err != nil {
		t.Fatal(err)
	}
	if err := PublishLoaded(ctx, loadedRoot, loaded); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(materialized, "keep")); err != nil || string(got) != "base" {
		t.Fatalf("unchanged base file=%q, err=%v", got, err)
	}
	for _, removed := range []string{"deleted", "tree", "opaque/old"} {
		if _, err := os.Lstat(filepath.Join(materialized, removed)); !os.IsNotExist(err) {
			t.Fatalf("deleted path %q survived commit/load: %v", removed, err)
		}
	}
	if got, err := os.ReadFile(filepath.Join(materialized, "opaque/new")); err != nil || string(got) != "new child" {
		t.Fatalf("opaque replacement file=%q, err=%v", got, err)
	}
}

// An ENTRYPOINT drops the command unless a CMD came before it, as Docker's
// commit --change does.
func TestApplyCommitChangesEntrypointDropsTheCommand(t *testing.T) {
	for _, test := range []struct {
		changes        []string
		wantEntrypoint []string
		wantCmd        []string
	}{
		{changes: []string{`ENTRYPOINT ["echo"]`}, wantEntrypoint: []string{"echo"}},
		{changes: []string{`entrypoint ["echo"]`}, wantEntrypoint: []string{"echo"}},
		{changes: []string{`CMD ["x"]`, `ENTRYPOINT ["echo"]`}, wantEntrypoint: []string{"echo"}, wantCmd: []string{"x"}},
		{changes: []string{`ENTRYPOINT ["echo"]`, `CMD ["x"]`}, wantEntrypoint: []string{"echo"}, wantCmd: []string{"x"}},
		{changes: []string{"ENTRYPOINT echo hi"}, wantEntrypoint: []string{"/bin/sh", "-c", "echo hi"}},
		{changes: []string{"CMD echo hi"}, wantEntrypoint: []string{"sh"}, wantCmd: []string{"/bin/sh", "-c", "echo hi"}},
		{changes: []string{"LABEL a=b"}, wantEntrypoint: []string{"sh"}, wantCmd: []string{"sleep", "300"}},
	} {
		config := ocispec.ImageConfig{Entrypoint: []string{"sh"}, Cmd: []string{"sleep", "300"}}
		if err := applyCommitChanges(&config, test.changes); err != nil {
			t.Fatalf("applyCommitChanges(%q): %v", test.changes, err)
		}
		if !reflect.DeepEqual(config.Entrypoint, test.wantEntrypoint) || !reflect.DeepEqual(config.Cmd, test.wantCmd) {
			t.Errorf("applyCommitChanges(%q): Entrypoint=%q Cmd=%q, want %q %q",
				test.changes, config.Entrypoint, config.Cmd, test.wantEntrypoint, test.wantCmd)
		}
	}
	config := ocispec.ImageConfig{}
	if err := applyCommitChanges(&config, []string{"LABEL a=b", "RUN echo"}); err == nil || !strings.Contains(err.Error(), `applying change "RUN echo"`) {
		t.Errorf("applyCommitChanges of RUN: %v", err)
	}
}

func TestApplyCommitChangeDockerForms(t *testing.T) {
	config := ocispec.ImageConfig{
		Env:    []string{"KEPT=yes", "REPLACED=old"},
		Labels: map[string]string{"base": "kept"},
	}
	for _, change := range []string{
		"ENV REPLACED=new ADDED='two words'",
		"EXPOSE 8080 8443/udp",
		"LABEL timetravel.usage 'agent session'",
		`ENTRYPOINT ["agent"]`,
		"CMD run --foreground",
		"USER 1000:1000",
		`VOLUME ["/work","/cache"]`,
		"WORKDIR /work",
	} {
		if err := applyCommitChange(&config, change); err != nil {
			t.Fatalf("applyCommitChange(%q): %v", change, err)
		}
	}
	if want := []string{"KEPT=yes", "REPLACED=new", "ADDED=two words"}; !reflect.DeepEqual(config.Env, want) {
		t.Errorf("Env=%q, want %q", config.Env, want)
	}
	if _, ok := config.ExposedPorts["8080/tcp"]; !ok {
		t.Errorf("ExposedPorts=%v", config.ExposedPorts)
	}
	if _, ok := config.ExposedPorts["8443/udp"]; !ok {
		t.Errorf("ExposedPorts=%v", config.ExposedPorts)
	}
	if config.Labels["base"] != "kept" || config.Labels["timetravel.usage"] != "agent session" {
		t.Errorf("Labels=%v", config.Labels)
	}
	if want := []string{"agent"}; !reflect.DeepEqual(config.Entrypoint, want) {
		t.Errorf("Entrypoint=%q, want %q", config.Entrypoint, want)
	}
	if want := []string{"/bin/sh", "-c", "run --foreground"}; !reflect.DeepEqual(config.Cmd, want) {
		t.Errorf("Cmd=%q, want %q", config.Cmd, want)
	}
	if config.User != "1000:1000" || config.WorkingDir != "/work" {
		t.Errorf("User=%q WorkingDir=%q", config.User, config.WorkingDir)
	}
	for _, volume := range []string{"/work", "/cache"} {
		if _, ok := config.Volumes[volume]; !ok {
			t.Errorf("Volumes=%v", config.Volumes)
		}
	}
	if err := applyCommitChange(&config, "RUN echo unsupported"); err == nil {
		t.Fatal("RUN unexpectedly accepted")
	}
}

func TestContainerLeaseID(t *testing.T) {
	containerID := strings.Repeat("a", 64)
	if got, want := ContainerLeaseID(containerID), "ttc-"+containerID; got != want {
		t.Fatalf("ContainerLeaseID=%q, want %q", got, want)
	}
}

func TestNormalizeReference(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{input: "ubuntu", want: "docker.io/library/ubuntu:latest"},
		{input: "example/app", want: "docker.io/example/app:latest"},
		{input: "ubuntu:24.04", want: "docker.io/library/ubuntu:24.04"},
		{input: "quay.io/example/app:v1", want: "quay.io/example/app:v1"},
		{input: "localhost:5000/app", want: "localhost:5000/app:latest"},
		{input: "busybox@sha256:73aaf090f3d85aa34ee199857f03fa3a95c8ede2ffd4cc2cdb5b94e566b11662", want: "docker.io/library/busybox@sha256:73aaf090f3d85aa34ee199857f03fa3a95c8ede2ffd4cc2cdb5b94e566b11662"},
	}
	for _, test := range tests {
		t.Run(test.input, func(t *testing.T) {
			got, err := NormalizeReference(test.input)
			if err != nil {
				t.Fatalf("NormalizeReference(%q): %v", test.input, err)
			}
			if got != test.want {
				t.Errorf("NormalizeReference(%q)=%q, want %q", test.input, got, test.want)
			}
		})
	}
}

func TestNormalizeReferenceRejectsInvalid(t *testing.T) {
	for _, input := range []string{"", "UPPERCASE", "bad reference"} {
		if got, err := NormalizeReference(input); err == nil {
			t.Errorf("NormalizeReference(%q)=%q, want error", input, got)
		}
	}
}

func TestResolveNameDigestAndAliases(t *testing.T) {
	digestA := "sha256:" + strings.Repeat("a", 64)
	digestB := "sha256:" + strings.Repeat("b", 64)
	infos := []Info{
		{Reference: "docker.io/library/ubuntu:latest", Digest: digestA},
		{Reference: "docker.io/library/ubuntu:stable", Digest: digestA},
		{Reference: "quay.io/example/tool:v1", Digest: digestB},
	}
	matches, err := Resolve(infos, "ubuntu")
	if err != nil {
		t.Fatalf("Resolve(ubuntu): %v", err)
	}
	if len(matches) != 1 || matches[0].Reference != "docker.io/library/ubuntu:latest" {
		t.Errorf("Resolve(ubuntu)=%+v", matches)
	}
	matches, err = Resolve(infos, strings.Repeat("a", 12))
	if err != nil {
		t.Fatalf("Resolve(short digest): %v", err)
	}
	wantAliases := []Info{infos[0], infos[1]}
	if !reflect.DeepEqual(matches, wantAliases) {
		t.Errorf("Resolve(short digest)=%+v, want %+v", matches, wantAliases)
	}
	matches, err = Resolve(infos, "sha256:"+strings.Repeat("b", 64))
	if err != nil {
		t.Fatalf("Resolve(full digest): %v", err)
	}
	if len(matches) != 1 || matches[0].Reference != infos[2].Reference {
		t.Errorf("Resolve(full digest)=%+v", matches)
	}
}

func TestResolveRejectsUnknownAndAmbiguousPrefixes(t *testing.T) {
	infos := []Info{
		{Reference: "example/a:v1", Digest: "sha256:abcd" + strings.Repeat("1", 60)},
		{Reference: "example/b:v1", Digest: "sha256:abcd" + strings.Repeat("2", 60)},
	}
	for _, identifier := range []string{"abcd", "missing", "1234"} {
		if matches, err := Resolve(infos, identifier); err == nil {
			t.Errorf("Resolve(%q)=%+v, want error", identifier, matches)
		}
	}
}

func TestImageCreatedAtPrefersOCIConfiguration(t *testing.T) {
	stored := time.Date(2026, time.July, 1, 0, 0, 0, 0, time.UTC)
	configured := stored.Add(-24 * time.Hour)
	if got := imageCreatedAt(stored, &configured); !got.Equal(configured) {
		t.Errorf("imageCreatedAt with config=%v, want %v", got, configured)
	}
	if got := imageCreatedAt(stored, nil); !got.Equal(stored) {
		t.Errorf("imageCreatedAt without config=%v, want %v", got, stored)
	}
}

func TestDockerCredentialsInlineAndDockerHubAlias(t *testing.T) {
	auth := base64.StdEncoding.EncodeToString([]byte("test-user:test-secret"))
	config := dockerConfigFile{Auths: map[string]dockerAuthConfig{
		"https://index.docker.io/v1/": {Auth: auth},
	}}
	username, secret, err := config.credentials("registry-1.docker.io")
	if err != nil {
		t.Fatalf("credentials: %v", err)
	}
	if username != "test-user" || secret != "test-secret" {
		t.Errorf("credentials=%q:%q, want test-user:test-secret", username, secret)
	}
}

func TestDockerCredentialHelper(t *testing.T) {
	dir := t.TempDir()
	helper := filepath.Join(dir, "docker-credential-fixture")
	script := "#!/bin/sh\nread server\nprintf \"{\\\"Username\\\":\\\"helper-user\\\",\\\"Secret\\\":\\\"helper-secret\\\"}\n\"\n"
	if err := os.WriteFile(helper, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	config := dockerConfigFile{CredHelpers: map[string]string{"registry.example": "fixture"}}
	username, secret, err := config.credentials("registry.example")
	if err != nil {
		t.Fatalf("credentials: %v", err)
	}
	if username != "helper-user" || secret != "helper-secret" {
		t.Errorf("credentials=%q:%q, want helper-user:helper-secret", username, secret)
	}
}

func TestDockerCredentialCallbackUsesDockerConfig(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DOCKER_CONFIG", dir)
	auth := base64.StdEncoding.EncodeToString([]byte("configured:secret"))
	data := []byte(fmt.Sprintf(`{"auths":{"registry.example":{"auth":%q}}}`, auth))
	if err := os.WriteFile(filepath.Join(dir, "config.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	callback, configured, err := dockerCredentialCallback()
	if err != nil {
		t.Fatalf("dockerCredentialCallback: %v", err)
	}
	if !configured {
		t.Fatal("Docker configuration was not detected")
	}
	username, secret, err := callback("registry.example")
	if err != nil || username != "configured" || secret != "secret" {
		t.Fatalf("callback credentials=%q:%q err=%v", username, secret, err)
	}
}

func TestPruneNativeIngestDirectories(t *testing.T) {
	root := t.TempDir()
	transaction := func(name string, files map[string]string) string {
		t.Helper()
		path := filepath.Join(root, name)
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
		for file, data := range files {
			if err := os.WriteFile(filepath.Join(path, file), []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
		}
		return path
	}
	now := time.Now()
	old := now.Add(-staleIngestAge - time.Minute)
	empty := transaction("empty", nil)
	nonempty := transaction("nonempty", map[string]string{"data": "pending"})
	pull := transaction("pull", map[string]string{"ref": "layer-sha256:0123", "data": "partial"})
	layer := transaction("layer", map[string]string{"ref": commitIngestPrefix + "layer-1-2", "data": "partial"})
	config := transaction("config", map[string]string{"ref": commitIngestPrefix + "config-0123", "startedat": "0"})
	// A pull's transaction is kept for a day after its last write, judged by
	// its newest file, and one without a ref is kept however old.
	stale := transaction("stale", map[string]string{"ref": "layer-sha256:4567", "data": "partial"})
	recent := transaction("recent", map[string]string{"ref": "layer-sha256:89ab", "data": "partial"})
	resumed := transaction("resumed", map[string]string{"ref": "layer-sha256:cdef", "data": "partial"})
	orphan := transaction("orphan", map[string]string{"data": "partial"})
	for path, written := range map[string]time.Time{
		filepath.Join(stale, "ref"):   old,
		filepath.Join(stale, "data"):  old,
		filepath.Join(recent, "ref"):  now.Add(-staleIngestAge + time.Minute),
		filepath.Join(recent, "data"): now.Add(-staleIngestAge + time.Minute),
		filepath.Join(resumed, "ref"): old,
		filepath.Join(orphan, "data"): old,
	} {
		if err := os.Chtimes(path, written, written); err != nil {
			t.Fatal(err)
		}
	}
	if err := pruneNativeIngestDirectories(root, now); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{empty, layer, config, stale} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("ingest directory %s remains: %v", filepath.Base(path), err)
		}
	}
	for _, path := range []string{nonempty, pull, recent, resumed, orphan} {
		if _, err := os.Stat(filepath.Join(path, "data")); err != nil {
			t.Errorf("ingest transaction %s was modified: %v", filepath.Base(path), err)
		}
	}
}

// A commit killed while it wrote its layer left the write's transaction in
// the content store, which no later write resumed, and so did a pull whose
// content no pull came for. The next store to close removes them, and keeps
// a pull's that the next pull of its content may still resume.
func TestClosingTheStoreRemovesTransactionsNoWriteWillFinish(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	store, err := openNativeStore(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, ref := range []string{commitIngestPrefix + "layer-1-2", "layer-sha256:0123", "layer-sha256:4567"} {
		writer, err := content.OpenWriter(ctx, store.content, content.WithRef(ref))
		if err != nil {
			store.close()
			t.Fatal(err)
		}
		// Written and closed, not committed: as a killed process leaves it.
		if _, err := writer.Write([]byte("partial")); err != nil {
			t.Error(err)
		}
		if err := writer.Close(); err != nil {
			t.Error(err)
		}
	}
	// The second pull's transaction was last written over a day ago.
	ingest := filepath.Join(root, "image-store", "content", "ingest")
	transactions, err := os.ReadDir(ingest)
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-staleIngestAge - time.Minute)
	for _, transaction := range transactions {
		path := filepath.Join(ingest, transaction.Name())
		if ref, err := os.ReadFile(filepath.Join(path, "ref")); err != nil || string(ref) != "layer-sha256:4567" {
			continue
		}
		files, err := os.ReadDir(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, file := range files {
			if err := os.Chtimes(filepath.Join(path, file.Name()), old, old); err != nil {
				t.Fatal(err)
			}
		}
	}
	store.close()
	store, err = openNativeStore(root)
	if err != nil {
		t.Fatal(err)
	}
	defer store.close()
	statuses, err := store.content.ListStatuses(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var left []string
	for _, status := range statuses {
		left = append(left, status.Ref)
	}
	if !slices.Equal(left, []string{"layer-sha256:0123"}) {
		t.Errorf("transactions left: %q, want only the recent pull's", left)
	}
}

// A load cut short, by an archive that ended or a disk that refused its layer
// room, left the layer it was writing in the content store for a day, which
// kept a full disk full. It now removes it.
func TestAFailedLoadLeavesNoTransaction(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	layer := bytes.Repeat([]byte("partial layer "), 8192)
	sum := sha256.Sum256(layer)
	var archive bytes.Buffer
	writer := tar.NewWriter(&archive)
	if err := writer.WriteHeader(&tar.Header{Name: "blobs/sha256/" + hex.EncodeToString(sum[:]), Mode: 0644, Size: int64(len(layer)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Write(layer); err != nil {
		t.Fatal(err)
	}
	// The archive ends halfway through the layer, past its 512-byte header.
	truncated := archive.Bytes()[:512+len(layer)/2]
	if _, err := Load(ctx, LoadOptions{Root: root, Archive: bytes.NewReader(truncated)}); err == nil {
		t.Fatal("loading a truncated archive succeeded")
	}
	store, err := openNativeStore(root)
	if err != nil {
		t.Fatal(err)
	}
	defer store.close()
	statuses, err := store.content.ListStatuses(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, status := range statuses {
		t.Errorf("the failed load left transaction %q of %d bytes", status.Ref, status.Offset)
	}
}

// noise reads pseudo-random bytes, which do not compress, without end.
type noise struct{ x uint64 }

// Read implements io.Reader.
func (n *noise) Read(p []byte) (int, error) {
	for i := range p {
		n.x ^= n.x << 13
		n.x ^= n.x >> 7
		n.x ^= n.x << 17
		p[i] = byte(n.x)
	}
	return len(p), nil
}

// A commit whose layer the disk refused room said so twice, "compressing
// committed layer: ...: no space left on device" and the refusal again on
// a line of its own, as closing the compressor returned its failed write's
// error again. It says so once.
func TestACommitTheDiskRefusesSaysSoOnce(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	refusal := error(syscall.ENOSPC)
	saved := newContentStore
	t.Cleanup(func() { newContentStore = saved })
	newContentStore = func(root string) (content.Store, error) {
		local, err := saved(root)
		if err != nil {
			return nil, err
		}
		// The layer's gzip header goes, and its first segment is refused.
		store := &refusingStore{Store: local, prefix: commitIngestPrefix + "layer-", room: 1024}
		store.err.Store(&refusal)
		return store, nil
	}
	config := ocispec.Image{
		Platform: ocispec.Platform{Architecture: runtime.GOARCH, OS: "linux"},
		RootFS:   ocispec.RootFS{Type: "layers"},
	}
	configData, err := json.Marshal(&config)
	if err != nil {
		t.Fatal(err)
	}
	algorithm := ocispec.Descriptor{Digest: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}.Digest.Algorithm()
	configDescriptor := ocispec.Descriptor{MediaType: ocispec.MediaTypeImageConfig, Digest: algorithm.FromBytes(configData), Size: int64(len(configData))}
	manifest := ocispec.Manifest{MediaType: ocispec.MediaTypeImageManifest, Config: configDescriptor}
	manifest.SchemaVersion = 2
	manifestData, err := json.Marshal(&manifest)
	if err != nil {
		t.Fatal(err)
	}
	target := ocispec.Descriptor{MediaType: ocispec.MediaTypeImageManifest, Digest: algorithm.FromBytes(manifestData), Size: int64(len(manifestData))}
	store, err := openNativeStore(root)
	if err != nil {
		t.Fatal(err)
	}
	for ref, blob := range map[string][]byte{"base-config": configData, "base-manifest": manifestData} {
		descriptor := configDescriptor
		if ref == "base-manifest" {
			descriptor = target
		}
		if err := content.WriteBlob(ctx, store.content, ref, bytes.NewReader(blob), descriptor); err != nil {
			store.close()
			t.Fatal(err)
		}
	}
	const base = "docker.io/library/base:latest"
	store.catalog.Images[base] = imageRecord{Info: Info{Reference: base, Digest: target.Digest.String(), Platform: "linux/" + runtime.GOARCH}, Target: target}
	if err := store.saveCatalog(); err != nil {
		store.close()
		t.Fatal(err)
	}
	store.close()
	// The layer has no end: only the refusal ends its copy.
	_, err = Commit(ctx, CommitOptions{Root: root, BaseDigest: target.Digest.String(), Reference: "full:v1", Layer: &noise{x: 1}})
	if !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("committing onto a full disk: got %v, want %v", err, syscall.ENOSPC)
	}
	if n := strings.Count(err.Error(), syscall.ENOSPC.Error()); n != 1 {
		t.Errorf("committing onto a full disk said %q, which names the refusal %d times, want once", err, n)
	}
}

// refRecordingStore is a content store that records the ref of each write.
type refRecordingStore struct {
	content.Store
	mu   sync.Mutex
	refs []string
}

// Writer implements content.Ingester.Writer.
func (s *refRecordingStore) Writer(ctx context.Context, opts ...content.WriterOpt) (content.Writer, error) {
	var options content.WriterOpts
	for _, opt := range opts {
		if err := opt(&options); err != nil {
			return nil, err
		}
	}
	s.mu.Lock()
	s.refs = append(s.refs, options.Ref)
	s.mu.Unlock()
	return s.Store.Writer(ctx, opts...)
}

// recorded returns the refs of the writes made so far.
func (s *refRecordingStore) recorded() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.refs)
}

func TestNativeStoreKeepsOneContentStorePerRoot(t *testing.T) {
	made := 0
	saved := newContentStore
	t.Cleanup(func() { newContentStore = saved })
	newContentStore = func(root string) (content.Store, error) {
		made++
		return saved(root)
	}
	root := t.TempDir()
	write := func(data string) {
		t.Helper()
		store, err := openNativeStore(root)
		if err != nil {
			t.Fatal(err)
		}
		defer store.close()
		algorithm := ocispec.Descriptor{Digest: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}.Digest.Algorithm()
		desc := ocispec.Descriptor{MediaType: "application/octet-stream", Digest: algorithm.FromString(data), Size: int64(len(data))}
		if err := content.WriteBlob(context.Background(), store.content, data, strings.NewReader(data), desc); err != nil {
			t.Fatalf("writing a blob: %v", err)
		}
	}
	for _, data := range []string{"a", "b", "c"} {
		write(data)
	}
	if made != 1 {
		t.Errorf("three opens of a store made %d content stores, want 1", made)
	}
	// A store made again, whose content store may be kept if its root reuses
	// the inode, is written as one made first.
	if err := os.RemoveAll(filepath.Join(root, "image-store")); err != nil {
		t.Fatal(err)
	}
	write("d")
}

func TestRemovingARootWhoseTargetIsKeptCollectsNothing(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	algorithm := ocispec.Descriptor{Digest: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}.Digest.Algorithm()
	blob := func(data string) ocispec.Descriptor {
		return ocispec.Descriptor{MediaType: ocispec.MediaTypeImageConfig, Digest: algorithm.FromString(data), Size: int64(len(data))}
	}
	target, orphan := blob("config"), blob("orphan")
	store, err := openNativeStore(root)
	if err != nil {
		t.Fatal(err)
	}
	for data, desc := range map[string]ocispec.Descriptor{"config": target, "orphan": orphan} {
		if err := content.WriteBlob(ctx, store.content, data, strings.NewReader(data), desc); err != nil {
			store.close()
			t.Fatal(err)
		}
	}
	reference := "docker.io/library/test:latest"
	store.catalog.Images[reference] = imageRecord{Info: Info{Reference: reference, Digest: target.Digest.String()}, Target: target}
	if err := store.saveCatalog(); err != nil {
		store.close()
		t.Fatal(err)
	}
	store.close()
	leaseID := ContainerLeaseID("family")
	if err := CreateContentLease(ctx, ContentLeaseOptions{Root: root, LeaseID: leaseID, Digest: target.Digest.String()}); err != nil {
		t.Fatal(err)
	}
	present := func(desc ocispec.Descriptor) bool {
		t.Helper()
		store, err := openNativeStore(root)
		if err != nil {
			t.Fatal(err)
		}
		defer store.close()
		_, err = store.content.Info(ctx, desc.Digest)
		return err == nil
	}
	// The image keeps what the lease did: nothing is collected, not even
	// content no root reaches.
	if err := DeleteContentLease(ctx, ContentLeaseOptions{Root: root, LeaseID: leaseID}); err != nil {
		t.Fatal(err)
	}
	if !present(target) || !present(orphan) {
		t.Fatalf("removing a lease whose target an image keeps collected content: target %t, orphan %t", present(target), present(orphan))
	}
	// The last root of the target goes: everything unreachable is collected.
	if err := Delete(ctx, DeleteOptions{Root: root, Reference: reference, Digest: target.Digest.String()}); err != nil {
		t.Fatal(err)
	}
	if present(target) || present(orphan) {
		t.Fatalf("removing the last root left content: target %t, orphan %t", present(target), present(orphan))
	}
}

// storeTestImage stores, as reference, an image of one layer whose file
// "which" holds which, and returns its digest.
func storeTestImage(t *testing.T, ctx context.Context, root, reference, which string) string {
	t.Helper()
	algorithm := ocispec.Descriptor{Digest: "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}.Digest.Algorithm()
	layerData := makeLayer(t, false, []tarEntry{{name: "which", body: which, mode: 0644}})
	layer := ocispec.Descriptor{MediaType: ocispec.MediaTypeImageLayer, Digest: algorithm.FromBytes(layerData), Size: int64(len(layerData))}
	config := ocispec.Image{Platform: ocispec.Platform{Architecture: "amd64", OS: "linux"}, RootFS: ocispec.RootFS{Type: "layers"}}
	config.RootFS.DiffIDs = append(config.RootFS.DiffIDs, layer.Digest)
	configData, err := json.Marshal(&config)
	if err != nil {
		t.Fatal(err)
	}
	configDescriptor := ocispec.Descriptor{MediaType: ocispec.MediaTypeImageConfig, Digest: algorithm.FromBytes(configData), Size: int64(len(configData))}
	manifest := ocispec.Manifest{MediaType: ocispec.MediaTypeImageManifest, Config: configDescriptor, Layers: []ocispec.Descriptor{layer}}
	manifest.SchemaVersion = 2
	manifestData, err := json.Marshal(&manifest)
	if err != nil {
		t.Fatal(err)
	}
	target := ocispec.Descriptor{MediaType: ocispec.MediaTypeImageManifest, Digest: algorithm.FromBytes(manifestData), Size: int64(len(manifestData))}
	store, err := openNativeStore(root)
	if err != nil {
		t.Fatal(err)
	}
	defer store.close()
	for _, blob := range []struct {
		data       []byte
		descriptor ocispec.Descriptor
	}{{layerData, layer}, {configData, configDescriptor}, {manifestData, target}} {
		if err := content.WriteBlob(ctx, store.content, which+blob.descriptor.Digest.String(), bytes.NewReader(blob.data), blob.descriptor); err != nil {
			t.Fatal(err)
		}
	}
	store.catalog.Images[reference] = imageRecord{
		Info:   Info{Reference: reference, Digest: target.Digest.String(), Platform: "linux/amd64"},
		Target: target,
	}
	if err := store.saveCatalog(); err != nil {
		t.Fatal(err)
	}
	return target.Digest.String()
}

// A family's lease keeps the image the family was made from once its tag
// names another image, as a load or a pull of the tag makes it. The image
// was found only by its tag: the family's fork or migration to another node
// could not pin it, "cannot pin unknown image target", nor its rehydration
// there find it, nor its commit find its base. Each finds it by its digest
// now, and a materialization by digest takes it over the image its tag
// names; once no lease keeps it, it is gone.
func TestAFamilysImageOutlivesItsTag(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	old := storeTestImage(t, ctx, root, "docker.io/library/app:1", "old")
	if err := CreateContentLease(ctx, ContentLeaseOptions{Root: root, LeaseID: ContainerLeaseID("family"), Digest: old}); err != nil {
		t.Fatal(err)
	}
	newer := storeTestImage(t, ctx, root, "docker.io/library/next:1", "new")
	if _, err := Tag(ctx, TagOptions{Root: root, Source: "next:1", Target: "app:1"}); err != nil {
		t.Fatal(err)
	}
	if info, found, err := Pinned(ctx, root, old, "linux/amd64"); err != nil || !found || info.Digest != old || info.Reference != "" || info.Platform != "linux/amd64" {
		t.Fatalf("Pinned of the family's image = %+v, %t, %v", info, found, err)
	}
	for _, digest := range []string{newer, "sha256:" + strings.Repeat("c", 64)} {
		if info, found, err := Pinned(ctx, root, digest, "linux/amd64"); err != nil || found {
			t.Fatalf("Pinned of %s, which a tag names or nothing keeps = %+v, %t, %v", digest, info, found, err)
		}
	}
	// A fork's, on another node.
	if err := CreateContentLease(ctx, ContentLeaseOptions{Root: root, LeaseID: ContainerLeaseID("fork"), Digest: old}); err != nil {
		t.Fatalf("pinning the family's image again: %v", err)
	}
	materialize := func(reference, digest string) string {
		t.Helper()
		dir := filepath.Join(t.TempDir(), "rootfs")
		if _, err := MaterializeRootFS(ctx, RootFSOptions{StoreRoot: root, Reference: reference, Digest: digest, Platform: "linux/amd64", Root: dir}); err != nil {
			t.Fatalf("materializing %q by %q: %v", reference, digest, err)
		}
		which, err := os.ReadFile(filepath.Join(dir, "which"))
		if err != nil {
			t.Fatal(err)
		}
		return string(which)
	}
	if got := materialize("", old); got != "old" {
		t.Errorf("the root of the family's image holds %q, want old", got)
	}
	if got := materialize("app:1", old); got != "old" {
		t.Errorf("the root of the family's image by its moved tag holds %q, want old", got)
	}
	if got := materialize("app:1", ""); got != "new" {
		t.Errorf("the root of app:1 holds %q, want new", got)
	}
	layer := makeLayer(t, false, []tarEntry{{name: "added", body: "x", mode: 0644}})
	if _, err := Commit(ctx, CommitOptions{Root: root, BaseDigest: old, Reference: "committed:1", Layer: bytes.NewReader(layer)}); err != nil {
		t.Fatalf("committing on the family's image: %v", err)
	}
	for _, family := range []string{"family", "fork"} {
		if err := DeleteContentLease(ctx, ContentLeaseOptions{Root: root, LeaseID: ContainerLeaseID(family)}); err != nil {
			t.Fatal(err)
		}
	}
	if err := Delete(ctx, DeleteOptions{Root: root, Reference: "docker.io/library/committed:1"}); err != nil {
		t.Fatal(err)
	}
	if _, found, err := Pinned(ctx, root, old, "linux/amd64"); err != nil || found {
		t.Fatalf("Pinned of an image no lease keeps = %t, %v", found, err)
	}
	if err := CreateContentLease(ctx, ContentLeaseOptions{Root: root, LeaseID: ContainerLeaseID("late"), Digest: old}); err == nil || !strings.Contains(err.Error(), "cannot pin unknown image target") {
		t.Fatalf("pinning an image no lease keeps = %v", err)
	}
}
