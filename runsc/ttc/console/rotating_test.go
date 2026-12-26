// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package console

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"syscall"
	"testing"
)

func TestRotatingWriterKeepsWholeFrames(t *testing.T) {
	path := filepath.Join(t.TempDir(), "console.log")
	w, err := NewRotatingWriter(path, 28)
	if err != nil {
		t.Fatalf("NewRotatingWriter: %v", err)
	}
	for _, value := range []string{"first", "second", "third"} {
		if err := WriteFrame(w, StreamStdout, []byte(value)); err != nil {
			t.Fatalf("WriteFrame(%q): %v", value, err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got, want := readFrameStrings(t, path+RotatedSuffix), []string{"first", "second"}; !reflect.DeepEqual(got, want) {
		t.Errorf("rotated frames=%q, want %q", got, want)
	}
	if got, want := readFrameStrings(t, path), []string{"third"}; !reflect.DeepEqual(got, want) {
		t.Errorf("current frames=%q, want %q", got, want)
	}
}

func TestRotatingWriterReopenAndOversizedFrame(t *testing.T) {
	path := filepath.Join(t.TempDir(), "console.log")
	w, err := NewRotatingWriter(path, 10)
	if err != nil {
		t.Fatalf("NewRotatingWriter: %v", err)
	}
	if err := WriteFrame(w, StreamStderr, []byte("larger-than-cap")); err != nil {
		t.Fatalf("WriteFrame: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	w, err = NewRotatingWriter(path, 10)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if err := WriteFrame(w, StreamStderr, []byte("next")); err != nil {
		t.Fatalf("WriteFrame(next): %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if got, want := readFrameStrings(t, path+RotatedSuffix), []string{"larger-than-cap"}; !reflect.DeepEqual(got, want) {
		t.Errorf("rotated frames=%q, want %q", got, want)
	}
	if got, want := readFrameStrings(t, path), []string{"next"}; !reflect.DeepEqual(got, want) {
		t.Errorf("current frames=%q, want %q", got, want)
	}
}

func TestRotatingWriterConfigurableGenerations(t *testing.T) {
	path := filepath.Join(t.TempDir(), "console.log")
	w, err := NewRotatingWriterWithFiles(path, 10, 3)
	if err != nil {
		t.Fatalf("NewRotatingWriterWithFiles: %v", err)
	}
	for _, value := range []string{"one", "two", "three", "four"} {
		if err := WriteFrame(w, StreamStdout, []byte(value)); err != nil {
			t.Fatalf("WriteFrame(%q): %v", value, err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	for generation, want := range map[int][]string{
		2: {"two"},
		1: {"three"},
		0: {"four"},
	} {
		if got := readFrameStrings(t, GenerationPath(path, generation)); !reflect.DeepEqual(got, want) {
			t.Errorf("generation %d frames=%q, want %q", generation, got, want)
		}
	}
	if _, err := os.Stat(GenerationPath(path, 3)); !os.IsNotExist(err) {
		t.Errorf("generation 3 exists or stat failed unexpectedly: %v", err)
	}
}

func TestRotatingWriterSingleFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "console.log")
	w, err := NewRotatingWriterWithFiles(path, 10, 1)
	if err != nil {
		t.Fatalf("NewRotatingWriterWithFiles: %v", err)
	}
	for _, value := range []string{"old", "new"} {
		if err := WriteFrame(w, StreamStderr, []byte(value)); err != nil {
			t.Fatalf("WriteFrame(%q): %v", value, err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got, want := readFrameStrings(t, path), []string{"new"}; !reflect.DeepEqual(got, want) {
		t.Errorf("current frames=%q, want %q", got, want)
	}
}

func TestRotatingWriterPersistsEvictionStats(t *testing.T) {
	path := filepath.Join(t.TempDir(), "console.log")
	statsPath := RetentionStatsPath(path)
	var encoded bytes.Buffer
	if err := WriteFrame(&encoded, StreamStdout, []byte("one")); err != nil {
		t.Fatal(err)
	}
	w, err := NewRotatingWriterWithStats(path, 10, 2, statsPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{"one", "two", "three"} {
		if err := WriteFrame(w, StreamStdout, []byte(value)); err != nil {
			t.Fatalf("WriteFrame(%q): %v", value, err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	stats, err := ReadRetentionStats(statsPath)
	if err != nil {
		t.Fatal(err)
	}
	if stats.EvictedGenerations != 1 || stats.EvictedBytes != int64(encoded.Len()) || stats.UpdatedAt.IsZero() {
		t.Fatalf("stats=%+v, want one generation and %d bytes", stats, encoded.Len())
	}
	w, err = NewRotatingWriterWithStats(path, 10, 2, statsPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := WriteFrame(w, StreamStdout, []byte("four")); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	stats, err = ReadRetentionStats(statsPath)
	if err != nil {
		t.Fatal(err)
	}
	if stats.EvictedGenerations != 2 || stats.EvictedBytes <= int64(encoded.Len()) {
		t.Fatalf("reopened stats=%+v, want cumulative eviction", stats)
	}
}

// A write that the disk cuts short, as RLIMIT_FSIZE cuts one here, leaves the
// log as it was: part of a frame would garble the frames written after it.
func TestRotatingWriterTakesBackAShortWrite(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("cuts a write short with Linux's RLIMIT_FSIZE")
	}
	path := filepath.Join(t.TempDir(), "console.log")
	w, err := NewRotatingWriter(path, 0)
	if err != nil {
		t.Fatalf("NewRotatingWriter: %v", err)
	}
	defer w.Close()
	if err := WriteFrame(w, StreamStdout, []byte("first")); err != nil {
		t.Fatalf("WriteFrame(first): %v", err)
	}
	var limit syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_FSIZE, &limit); err != nil {
		t.Fatal(err)
	}
	cut := limit
	cut.Cur = HeaderSize + 5 + 4
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &cut); err != nil {
		t.Fatal(err)
	}
	err = WriteFrame(w, StreamStdout, []byte("second"))
	if restoreErr := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &limit); restoreErr != nil {
		t.Fatal(restoreErr)
	}
	if err == nil {
		t.Fatal("a write past RLIMIT_FSIZE succeeded")
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() != HeaderSize+5 {
		t.Errorf("the log is %d bytes after the cut write, want %d", info.Size(), HeaderSize+5)
	}
	if err := WriteFrame(w, StreamStdout, []byte("third")); err != nil {
		t.Fatalf("WriteFrame(third): %v", err)
	}
	if got, want := readFrameStrings(t, path), []string{"first", "third"}; !reflect.DeepEqual(got, want) {
		t.Errorf("frames=%q, want %q", got, want)
	}
}

// A rotation that fails once it has closed the active generation, as one
// can on a full disk, is made again at the next write.
func TestRotatingWriterRotatesAgainAfterAFailedRotation(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root renames in a directory whose mode forbids it")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "console.log")
	w, err := NewRotatingWriter(path, 28)
	if err != nil {
		t.Fatalf("NewRotatingWriter: %v", err)
	}
	for _, value := range []string{"first", "second"} {
		if err := WriteFrame(w, StreamStdout, []byte(value)); err != nil {
			t.Fatalf("WriteFrame(%q): %v", value, err)
		}
	}
	if err := os.Chmod(dir, 0500); err != nil {
		t.Fatal(err)
	}
	err = WriteFrame(w, StreamStdout, []byte("third"))
	if chmodErr := os.Chmod(dir, 0700); chmodErr != nil {
		t.Fatal(chmodErr)
	}
	if err == nil {
		t.Fatal("a rotation in a directory it may not write succeeded")
	}
	if err := WriteFrame(w, StreamStdout, []byte("fourth")); err != nil {
		t.Fatalf("WriteFrame after the failed rotation: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := w.Write([]byte("closed")); !errors.Is(err, os.ErrClosed) {
		t.Errorf("Write after Close: %v, want %v", err, os.ErrClosed)
	}
	if got, want := readFrameStrings(t, path+RotatedSuffix), []string{"first", "second"}; !reflect.DeepEqual(got, want) {
		t.Errorf("rotated frames=%q, want %q", got, want)
	}
	if got, want := readFrameStrings(t, path), []string{"fourth"}; !reflect.DeepEqual(got, want) {
		t.Errorf("current frames=%q, want %q", got, want)
	}
}

func readFrameStrings(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(%q): %v", path, err)
	}
	var values []string
	for len(data) != 0 {
		frame, consumed, complete, err := DecodeFrame(data)
		if err != nil || !complete {
			t.Fatalf("DecodeFrame(%q): complete=%t err=%v", path, complete, err)
		}
		values = append(values, string(frame.Data))
		data = data[consumed:]
	}
	return values
}
