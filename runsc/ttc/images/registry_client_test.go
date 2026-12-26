// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package images

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/remotes/docker"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

const testStallTimeout = 200 * time.Millisecond

// stallAfter writes the first n bytes of data, then stalls until the client
// gives up on the request.
func stallAfter(w http.ResponseWriter, r *http.Request, data []byte, n int) {
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data[:n])
	w.(http.Flusher).Flush()
	<-r.Context().Done()
}

func TestStalledRegistryResponseFailsAsUnexpectedEOF(t *testing.T) {
	data := []byte("first second")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		stallAfter(w, r, data, len("first"))
	}))
	defer server.Close()

	resp, err := newRegistryClient(testStallTimeout).Get(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	got := make([]byte, len("first"))
	if _, err := io.ReadFull(resp.Body, got); err != nil || string(got) != "first" {
		t.Fatalf("reading the data before the stall: got %q, err %v", got, err)
	}
	started := time.Now()
	if _, err := resp.Body.Read(make([]byte, 1)); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("reading the stalled response: got %v, want %v", err, io.ErrUnexpectedEOF)
	}
	if elapsed := time.Since(started); elapsed > 20*testStallTimeout {
		t.Errorf("the stalled read took %v to fail, want about %v", elapsed, testStallTimeout)
	}
}

func TestRegistryResponseSlowerThanTheStallTimeoutCompletes(t *testing.T) {
	data := []byte("0123456789")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.WriteHeader(http.StatusOK)
		// Each chunk arrives within the stall timeout, though the whole
		// response takes longer than it.
		for i := range data {
			_, _ = w.Write(data[i : i+1])
			w.(http.Flusher).Flush()
			time.Sleep(testStallTimeout / 4)
		}
	}))
	defer server.Close()

	resp, err := newRegistryClient(testStallTimeout).Get(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	got, err := io.ReadAll(resp.Body)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("got %q, err %v; want %q", got, err, data)
	}
}

func TestPullResumesAStalledBlob(t *testing.T) {
	blob := bytes.Repeat([]byte("layer data "), 4096)
	sum := sha256.Sum256(blob)
	dgst := "sha256:" + hex.EncodeToString(sum[:])
	var desc ocispec.Descriptor
	if err := json.Unmarshal([]byte(fmt.Sprintf(`{"mediaType":%q,"digest":%q,"size":%d}`, ocispec.MediaTypeImageLayerGzip, dgst, len(blob))), &desc); err != nil {
		t.Fatal(err)
	}
	var gets atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v2/test/image/blobs/"+dgst {
			http.NotFound(w, r)
			return
		}
		if r.Method == http.MethodGet && gets.Add(1) == 1 {
			// The first download stalls halfway, as a CDN may.
			stallAfter(w, r, blob, len(blob)/2)
			return
		}
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(blob))
	}))
	defer server.Close()

	client := newRegistryClient(testStallTimeout)
	resolver := docker.NewResolver(docker.ResolverOptions{
		Hosts: docker.ConfigureDefaultRegistries(
			docker.WithAuthorizer(docker.NewDockerAuthorizer(docker.WithAuthClient(client))),
			docker.WithClient(client),
			docker.WithPlainHTTP(docker.MatchLocalhost),
		),
	})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	fetcher, err := resolver.Fetcher(ctx, strings.TrimPrefix(server.URL, "http://")+"/test/image")
	if err != nil {
		t.Fatal(err)
	}
	reader, err := fetcher.Fetch(ctx, desc)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	got, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("reading the blob: %v", err)
	}
	if !bytes.Equal(got, blob) {
		t.Fatalf("read %d bytes that differ from the %d-byte blob", len(got), len(blob))
	}
	if n := gets.Load(); n < 2 {
		t.Errorf("blob downloaded with %d requests, want the stalled one and a resumption", n)
	}
}

// refusingStore is a content store that fails each write whose ref starts with
// prefix with its error, while it has one, once room bytes are written.
type refusingStore struct {
	content.Store
	prefix string
	room   int64
	err    atomic.Pointer[error]
}

// Writer implements content.Ingester.Writer.
func (s *refusingStore) Writer(ctx context.Context, opts ...content.WriterOpt) (content.Writer, error) {
	var options content.WriterOpts
	for _, opt := range opts {
		if err := opt(&options); err != nil {
			return nil, err
		}
	}
	writer, err := s.Store.Writer(ctx, opts...)
	if err != nil || !strings.HasPrefix(options.Ref, s.prefix) {
		return writer, err
	}
	return &refusingWriter{Writer: writer, store: s, room: s.room}, nil
}

// refusingWriter writes room bytes, and then fails with its store's error.
type refusingWriter struct {
	content.Writer
	store *refusingStore
	room  int64
}

// Write implements io.Writer.
func (w *refusingWriter) Write(p []byte) (int, error) {
	refusal := w.store.err.Load()
	if refusal == nil || int64(len(p)) <= w.room {
		n, err := w.Writer.Write(p)
		w.room -= int64(n)
		return n, err
	}
	n, err := w.Writer.Write(p[:w.room])
	w.room -= int64(n)
	if err == nil {
		err = *refusal
	}
	return n, err
}

// A pull whose layer the disk refused room left the half it had written in
// the content store for a retry to resume, for a day, which kept the disk
// full. It now removes it, and keeps the layers of a pull that failed
// otherwise, for a retry to resume as before.
func TestAPullTheDiskRefusesLeavesNoTransaction(t *testing.T) {
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	digestOf := func(data []byte) string {
		sum := sha256.Sum256(data)
		return "sha256:" + hex.EncodeToString(sum[:])
	}
	layer := bytes.Repeat([]byte("layer data "), 16384)
	config := []byte(fmt.Sprintf(`{"architecture":%q,"os":"linux","rootfs":{"type":"layers","diff_ids":[%q]}}`, runtime.GOARCH, digestOf(layer)))
	manifest := []byte(fmt.Sprintf(`{"schemaVersion":2,"mediaType":%q,"config":{"mediaType":%q,"digest":%q,"size":%d},"layers":[{"mediaType":%q,"digest":%q,"size":%d}]}`,
		ocispec.MediaTypeImageManifest, ocispec.MediaTypeImageConfig, digestOf(config), len(config), ocispec.MediaTypeImageLayerGzip, digestOf(layer), len(layer)))
	blobs := map[string][]byte{digestOf(config): config, digestOf(layer): layer}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v2/test/image/manifests/1" || r.URL.Path == "/v2/test/image/manifests/"+digestOf(manifest) {
			w.Header().Set("Content-Type", ocispec.MediaTypeImageManifest)
			w.Header().Set("Docker-Content-Digest", digestOf(manifest))
			http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(manifest))
			return
		}
		blob, ok := blobs[strings.TrimPrefix(r.URL.Path, "/v2/test/image/blobs/")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(blob))
	}))
	defer server.Close()
	reference := strings.TrimPrefix(server.URL, "http://") + "/test/image:1"
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	for _, test := range []struct {
		name  string
		err   error
		kept  int
		retry bool
	}{
		{name: "full", err: syscall.ENOSPC, kept: 0, retry: true},
		{name: "over quota", err: syscall.EDQUOT, kept: 0},
		{name: "failing otherwise", err: syscall.EIO, kept: 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			var store *refusingStore
			saved := newContentStore
			t.Cleanup(func() { newContentStore = saved })
			newContentStore = func(root string) (content.Store, error) {
				local, err := saved(root)
				if err != nil {
					return nil, err
				}
				// Each layer write is refused once its first half is written.
				store = &refusingStore{Store: local, prefix: "layer-", room: int64(len(layer) / 2)}
				store.err.Store(&test.err)
				return store, nil
			}
			if _, err := Pull(ctx, PullOptions{Root: root, Reference: reference}); !errors.Is(err, test.err) {
				t.Fatalf("pulling with the layer refused: got %v, want %v", err, test.err)
			}
			statuses, err := store.ListStatuses(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var layers []string
			for _, status := range statuses {
				// A fetch the failure cancelled may have left its own.
				if strings.HasPrefix(status.Ref, "layer-") {
					layers = append(layers, status.Ref)
				} else if test.kept == 0 {
					t.Errorf("transaction %q left", status.Ref)
				}
			}
			if len(layers) != test.kept {
				t.Errorf("layer transactions left: %q, want %d", layers, test.kept)
			}
			if !test.retry {
				return
			}
			store.err.Store(nil)
			if _, err := Pull(ctx, PullOptions{Root: root, Reference: reference}); err != nil {
				t.Fatalf("pulling again with room: %v", err)
			}
		})
	}
}
