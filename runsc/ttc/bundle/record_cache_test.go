// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package bundle

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"
)

// fillValue sets every exported field that v, settable, reaches to a value
// of seed: pointers to new values, slices and maps to two elements each.
func fillValue(v reflect.Value, seed int) {
	switch v.Kind() {
	case reflect.Bool:
		v.SetBool(seed%2 == 1)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v.SetInt(int64(seed))
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		v.SetUint(uint64(seed))
	case reflect.Float32, reflect.Float64:
		v.SetFloat(float64(seed))
	case reflect.String:
		v.SetString(fmt.Sprintf("s%d", seed))
	case reflect.Pointer:
		p := reflect.New(v.Type().Elem())
		fillValue(p.Elem(), seed)
		v.Set(p)
	case reflect.Slice:
		s := reflect.MakeSlice(v.Type(), 2, 2)
		for i := range 2 {
			fillValue(s.Index(i), seed+i)
		}
		v.Set(s)
	case reflect.Array:
		for i := range v.Len() {
			fillValue(v.Index(i), seed+i)
		}
	case reflect.Map:
		m := reflect.MakeMap(v.Type())
		for i := range 2 {
			key := reflect.New(v.Type().Key()).Elem()
			fillValue(key, seed+i)
			value := reflect.New(v.Type().Elem()).Elem()
			fillValue(value, seed+i)
			m.SetMapIndex(key, value)
		}
		v.Set(m)
	case reflect.Struct:
		if v.Type() == reflect.TypeOf(time.Time{}) {
			v.Set(reflect.ValueOf(time.Unix(int64(seed), 0)))
			return
		}
		for i := range v.NumField() {
			if v.Type().Field(i).IsExported() {
				fillValue(v.Field(i), seed+i)
			}
		}
	}
}

// TestDeepCopyOfRecords checks that a deep copy of a record, with every field
// that it can have set, is equal to it, and that changing every field of the
// copy, through its pointers, slices and maps too, changes nothing of the
// record.
func TestDeepCopyOfRecords(t *testing.T) {
	var record, want ContainerInfo
	fillValue(reflect.ValueOf(&record).Elem(), 1)
	fillValue(reflect.ValueOf(&want).Elem(), 1)
	copied := deepCopy(record)
	if !reflect.DeepEqual(copied, record) {
		t.Fatalf("the copy differs from the record:\n%+v\n%+v", copied, record)
	}
	// Change every field reached through the copy's pointers, slices and
	// maps, in place.
	var change func(reflect.Value)
	change = func(v reflect.Value) {
		switch v.Kind() {
		case reflect.Pointer:
			if !v.IsNil() {
				change(v.Elem())
			}
		case reflect.Slice, reflect.Array:
			for i := range v.Len() {
				change(v.Index(i))
			}
		case reflect.Map:
			for entries := v.MapRange(); entries.Next(); {
				value := reflect.New(v.Type().Elem()).Elem()
				value.Set(entries.Value())
				change(value)
				v.SetMapIndex(entries.Key(), value)
			}
		case reflect.Struct:
			if v.Type() == reflect.TypeOf(time.Time{}) {
				v.Set(reflect.ValueOf(time.Unix(12345, 0)))
				return
			}
			for i := range v.NumField() {
				if v.Type().Field(i).IsExported() {
					change(v.Field(i))
				}
			}
		default:
			fillValue(v, 1000)
		}
	}
	change(reflect.ValueOf(&copied).Elem())
	if reflect.DeepEqual(copied, record) {
		t.Fatal("changing the copy changed nothing")
	}
	if !reflect.DeepEqual(record, want) {
		t.Fatalf("changing the copy changed the record:\n%+v\nwant\n%+v", record, want)
	}
}

// TestRecordCacheRandomChanges checks that the cache's decodings of a
// family's record are those of its files, through random changes, journaled
// and compacted, that loads read what was written, and that a change of a
// loaded record, or of a decoding the cache returned, changes nothing that a
// later load reads.
func TestRecordCacheRandomChanges(t *testing.T) {
	defer func(saved int) { minRecordJournalCompaction = saved }(minRecordJournalCompaction)
	minRecordJournalCompaction = 4 << 10
	store, dir := newJournalFamily(t, 60)
	if size := len(readRecordFile(t, dir, "container.json")); size < minCachedRecordBytes {
		t.Fatalf("the family's record holds %d bytes, which the cache does not keep", size)
	}
	model := branchStates(t, store)
	random := rand.New(rand.NewSource(1))
	next := 60
	for step := 0; step < 400; step++ {
		switch op := random.Intn(10); {
		case op < 6 && len(model) > 1:
			i := 1 + random.Intn(len(model)-1)
			id := model[i][:bytes.IndexByte([]byte(model[i]), '=')]
			state := []string{"running", "paused", "stopped"}[random.Intn(3)]
			if err := store.UpdateBranchState("demo", id, state); err != nil {
				t.Fatalf("step %d: UpdateBranchState: %v", step, err)
			}
			model[i] = id + "=" + state
		case op < 8 && len(model) > 1:
			i := 1 + random.Intn(len(model)-1)
			id := model[i][:bytes.IndexByte([]byte(model[i]), '=')]
			if err := store.RemoveBranchRecord("demo", id); err != nil {
				t.Fatalf("step %d: RemoveBranchRecord: %v", step, err)
			}
			model = slices.Delete(model, i, i+1)
		default:
			id := fmt.Sprintf("b%d", next)
			next++
			if err := store.RecordBranches("demo", []BranchInfo{{ID: id, ParentID: "main", State: "running", FilesystemBranch: id, StorageState: "local"}}); err != nil {
				t.Fatalf("step %d: RecordBranches: %v", step, err)
			}
			model = append(model, id+"=running")
		}
		record, err := readContainerRecord(dir)
		if err != nil {
			t.Fatalf("step %d: readContainerRecord: %v", step, err)
		}
		cached, err := recordDecodings.decode(record)
		if err != nil {
			t.Fatalf("step %d: decode: %v", step, err)
		}
		uncached, err := decodeRecord(record.snapshot, record.journal[:record.complete])
		if err != nil {
			t.Fatalf("step %d: decodeRecord: %v", step, err)
		}
		if !reflect.DeepEqual(cached, uncached) {
			t.Fatalf("step %d: the cache's decoding differs from the record's files", step)
		}
		// What a caller changes of a loaded record, the next load does not
		// read.
		loaded, err := store.LoadContainer("demo")
		if err != nil {
			t.Fatalf("step %d: LoadContainer: %v", step, err)
		}
		loaded.Branches[0].State = "changed"
		loaded.Branches = loaded.Branches[:1]
		cached.Branches[1].State = "changed"
		if got := branchStates(t, store); !slices.Equal(got, model) {
			t.Fatalf("step %d: branches are %v, want %v", step, got, model)
		}
	}
}

// TestRecordCacheSameSizeChange checks that a record rewritten to the same
// size, as its file's time may also stay, is read anew.
func TestRecordCacheSameSizeChange(t *testing.T) {
	store, dir := newJournalFamily(t, 60)
	if got := branchStates(t, store)[7]; got != "b7=running" {
		t.Fatalf("b7 is %q, want running", got)
	}
	path := filepath.Join(dir, "container.json")
	snapshot, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot) < minCachedRecordBytes {
		t.Fatalf("the family's record holds %d bytes, which the cache does not keep", len(snapshot))
	}
	var info ContainerInfo
	if err := json.Unmarshal(snapshot, &info); err != nil {
		t.Fatal(err)
	}
	// "running" and "stopped" are of one size.
	info.Branches[7].State = "stopped"
	changed, err := json.MarshalIndent(&info, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	changed = append(changed, '\n')
	if len(changed) != len(snapshot) {
		t.Fatalf("the changed record holds %d bytes, the record %d", len(changed), len(snapshot))
	}
	if err := os.WriteFile(path, changed, 0600); err != nil {
		t.Fatal(err)
	}
	if got := branchStates(t, store)[7]; got != "b7=stopped" {
		t.Fatalf("b7 is %q, want stopped", got)
	}
}

// benchmarkLoad loads the record of a family of n branches.
func benchmarkLoad(b *testing.B, n int) {
	store, _ := newJournalFamily(b, n)
	if _, err := store.LoadContainer("demo"); err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for range b.N {
		if _, err := store.LoadContainer("demo"); err != nil {
			b.Fatal(err)
		}
	}
}

// benchmarkDecode decodes the record of a family of n branches, as a load did
// before the cache kept decodings.
func benchmarkDecode(b *testing.B, n int) {
	_, dir := newJournalFamily(b, n)
	record, err := readContainerRecord(dir)
	if err != nil {
		b.Fatal(err)
	}
	b.ResetTimer()
	for range b.N {
		if _, err := decodeRecord(record.snapshot, record.journal[:record.complete]); err != nil {
			b.Fatal(err)
		}
	}
}

// benchmarkCopy copies the decoding of the record of a family of n branches,
// as a load that the cache answers does.
func benchmarkCopy(b *testing.B, n int) {
	_, dir := newJournalFamily(b, n)
	record, err := readContainerRecord(dir)
	if err != nil {
		b.Fatal(err)
	}
	info, err := decodeRecord(record.snapshot, record.journal[:record.complete])
	if err != nil {
		b.Fatal(err)
	}
	b.ReportMetric(float64(len(record.snapshot)), "record-bytes")
	b.ResetTimer()
	for range b.N {
		_ = deepCopy(info)
	}
}

func BenchmarkLoadFamily5(b *testing.B)     { benchmarkLoad(b, 5) }
func BenchmarkLoadFamily300(b *testing.B)   { benchmarkLoad(b, 300) }
func BenchmarkDecodeFamily5(b *testing.B)   { benchmarkDecode(b, 5) }
func BenchmarkDecodeFamily300(b *testing.B) { benchmarkDecode(b, 300) }
func BenchmarkCopyFamily5(b *testing.B)     { benchmarkCopy(b, 5) }
func BenchmarkCopyFamily300(b *testing.B)   { benchmarkCopy(b, 300) }
