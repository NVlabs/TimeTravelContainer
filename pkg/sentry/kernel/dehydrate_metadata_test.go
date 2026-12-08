// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package kernel

import (
	"bytes"
	"encoding/json"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"syscall"
	"testing"

	"gvisor.dev/gvisor/pkg/sentry/checkpoint"
)

func metadataOf(size int, fill byte) DurableDehydrationMetadata {
	return DurableDehydrationMetadata{
		Version: durableDehydrationVersion, KernelMetadata: bytes.Repeat([]byte{fill}, size),
		Memories: []DurableDehydrationMemory{{StreamBytes: 4096}},
	}
}

func readMetadata(t *testing.T, file *os.File) []byte {
	t.Helper()
	got, err := ReadDurableDehydrationMetadata(file)
	if err != nil {
		t.Fatalf("reading the record: %v", err)
	}
	return got.KernelMetadata
}

// A rewrite of a dehydration's metadata record that runs out of space leaves
// the record it was to replace, as one that fits replaces it, longer or
// shorter. The file size limit stands in for a full disk.
func TestDehydrationMetadataRewriteOutOfSpaceKeepsTheRecord(t *testing.T) {
	file, err := os.Create(filepath.Join(t.TempDir(), "metadata.state"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	small := metadataOf(1000, 'a')
	if err := writeDehydrationMetadata(file, small); err != nil {
		t.Fatal(err)
	}

	var limit syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_FSIZE, &limit); err != nil {
		t.Fatal(err)
	}
	lowered := limit
	lowered.Cur = 64 << 10
	if lowered.Cur > limit.Max {
		t.Skipf("the file size limit is already %d", limit.Max)
	}
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &lowered); err != nil {
		t.Fatal(err)
	}
	writeErr := writeDehydrationMetadata(file, metadataOf(1<<20, 'b'))
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &limit); err != nil {
		t.Fatal(err)
	}
	if writeErr == nil {
		t.Fatal("a rewrite past the file size limit succeeded")
	}
	if got := readMetadata(t, file); !bytes.Equal(got, small.KernelMetadata) {
		t.Fatalf("after a rewrite that ran out of space, the record holds %d bytes, want the %d it had", len(got), len(small.KernelMetadata))
	}

	for _, rewrite := range []DurableDehydrationMetadata{metadataOf(200000, 'c'), metadataOf(10, 'd')} {
		if err := writeDehydrationMetadata(file, rewrite); err != nil {
			t.Fatal(err)
		}
		if got := readMetadata(t, file); !bytes.Equal(got, rewrite.KernelMetadata) {
			t.Fatalf("the record holds %d bytes, want the %d rewritten", len(got), len(rewrite.KernelMetadata))
		}
	}
	info, err := file.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if want := int64(48 + len(`{"version":`)); info.Size() < want || info.Size() > 400 {
		t.Fatalf("after a shorter rewrite the file is %d bytes, want the record alone", info.Size())
	}
}

// decodesAsJSON checks that decodeDurableDehydrationMetadata decodes encoded
// as json.Unmarshal does.
func decodesAsJSON(t *testing.T, encoded []byte) {
	t.Helper()
	var want DurableDehydrationMetadata
	wantErr := json.Unmarshal(encoded, &want)
	got, err := decodeDurableDehydrationMetadata(encoded)
	if (err != nil) != (wantErr != nil) || err == nil && !reflect.DeepEqual(got, want) {
		t.Errorf("decoding %.80q: %+v, %v; json.Unmarshal: %+v, %v", encoded, got, err, want, wantErr)
	}
}

// A record as writeDehydrationMetadata writes it is decoded past
// json.Unmarshal, and as it decodes it; any other record by json.Unmarshal.
func TestDecodeDurableDehydrationMetadataAsJSON(t *testing.T) {
	random := make([]byte, 1<<20+1)
	rand.New(rand.NewSource(1)).Read(random)
	for _, image := range []DurableDehydrationMetadata{
		metadataOf(0, 'a'),
		metadataOf(1, 'b'),
		metadataOf(2, 'c'),
		{Version: durableDehydrationVersion, KernelMetadata: random, Memories: []DurableDehydrationMemory{
			{StreamBytes: 4096},
			{ResourceID: checkpoint.ResourceID{ContainerName: "c", Path: "/dev/shm"}, StreamBytes: 1 << 40},
		}},
		{Version: 12345, KernelMetadata: []byte{1, 2, 3}},
		{Version: durableDehydrationVersion, Memories: []DurableDehydrationMemory{{StreamBytes: 1}}},
	} {
		encoded, err := json.Marshal(image)
		if err != nil {
			t.Fatal(err)
		}
		// A Kernel state of null is left to json.Unmarshal.
		if _, written := decodeWrittenDehydrationMetadata(encoded); written != (image.KernelMetadata != nil) {
			t.Errorf("%.80q decoded past json.Unmarshal: %t, want %t", encoded, written, image.KernelMetadata != nil)
		}
		decodesAsJSON(t, encoded)
	}
	for _, other := range []string{
		`{"version": 1, "kernel_metadata": "AQID", "memories": []}`,
		`{"version":1,"kernel_metadata":"AQID","memories":[],"kernel_metadata":null}`,
		`{"version":1,"kernel_metadata":"AQID","memories":[],"KERNEL_METADATA":"BAUG"}`,
		`{"version":1,"kernel_metadata":"AQ\/D","memories":[]}`,
		"{\"version\":1,\"kernel_metadata\":\"AQ\nID\",\"memories\":[]}",
		"{\"version\":1,\"kernel_metadata\":\"AQ\rID\",\"memories\":[]}",
		`{"version":01,"kernel_metadata":"AQID","memories":[]}`,
		`{"version":-1,"kernel_metadata":"AQID","memories":[]}`,
		`{"version":1,"kernel_metadata":"AQI","memories":[]}`,
		`{"version":1,"kernel_metadata":"AQID","memories":[]`,
		`{"version":1,"kernel_metadata":"AQID","memories":[]} x`,
		`{"version":1,"kernel_metadata":"AQID"}`,
		`{"version":1,"kernel_metadata":"AQID`,
		`{"memories":[],"version":1,"kernel_metadata":"AQID"}`,
		`{"version":1,"kernel_metadata":"AQID","memories":[{"stream_bytes":"x"}]}`,
	} {
		if _, written := decodeWrittenDehydrationMetadata([]byte(other)); written && other != `{"version":1,"kernel_metadata":"AQID"}` {
			t.Errorf("%q decoded past json.Unmarshal", other)
		}
		decodesAsJSON(t, []byte(other))
	}
}

// BenchmarkDecodeDurableDehydrationMetadata decodes a record of a MiB of
// Kernel state.
func BenchmarkDecodeDurableDehydrationMetadata(b *testing.B) {
	kernel := make([]byte, 1<<20)
	rand.New(rand.NewSource(1)).Read(kernel)
	encoded, err := json.Marshal(DurableDehydrationMetadata{Version: durableDehydrationVersion, KernelMetadata: kernel, Memories: []DurableDehydrationMemory{{StreamBytes: 4096}}})
	if err != nil {
		b.Fatal(err)
	}
	b.SetBytes(int64(len(encoded)))
	for b.Loop() {
		if _, err := decodeDurableDehydrationMetadata(encoded); err != nil {
			b.Fatal(err)
		}
	}
}
