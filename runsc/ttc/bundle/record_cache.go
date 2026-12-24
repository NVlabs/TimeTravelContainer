// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package bundle

import (
	"bytes"
	"reflect"
	"sync"
)

// A family's record is read by most commands on the family, by some many
// times, and decoding it, which grows with the family's branches, is most of
// what a read takes: 1.2 ms of a family of 300 branches, whose snapshot
// holds 174 KB, which a stop read 13 times and decoded 6 times more for the
// 3 changes it made, about 24 ms of its 66. recordDecodings keeps, for each
// family's directory, the decoding of the record it held when last read: a
// read of the same record copies it, and of the same snapshot with changes
// appended to its journal since, copies it and decodes those. A read of that
// family takes 0.3 ms.
//
// The bytes, not the files' sizes and times, tell that the record is the
// same: a file's times are as coarse as the kernel's clock tick, and a change
// may keep its size. Comparing them costs a few microseconds of the
// millisecond that decoding them did.
var recordDecodings = recordCache{entries: make(map[string]*recordCacheEntry)}

// maxRecordCacheBytes bounds the size of the records whose decodings the cache
// keeps, those of 24 families of 300 branches. The cache holds their bytes,
// which reads compare, and their decodings, which take about as much memory
// again: about 9 MiB in all.
const maxRecordCacheBytes = 4 << 20

// minCachedRecordBytes is the size of the smallest record whose decoding the
// cache keeps. A smaller record decodes in microseconds, 10 of a family of 5
// branches, of which a copy would save 7, and a read that the cache did not
// answer would also copy what it decoded, for the cache.
const minCachedRecordBytes = 8 << 10

type recordCache struct {
	mu sync.Mutex
	// entries are the decodings, by the directory of their record.
	entries map[string]*recordCacheEntry
	// bytes is the size of the records of entries.
	bytes int
}

type recordCacheEntry struct {
	snapshot []byte
	// journal is the journal's complete changes that info holds.
	journal []byte
	// info is the record's decoding, which no caller holds: decode returns
	// copies of it.
	info ContainerInfo
	// scan is what the decoding found of the journal's lines.
	scan journalScan
}

func (e *recordCacheEntry) size() int {
	return len(e.snapshot) + len(e.journal)
}

// decode returns the decoding of r.
func (c *recordCache) decode(r containerRecord) (ContainerInfo, error) {
	info, _, err := c.decodeScan(r)
	return info, err
}

// decodeScan returns the decoding of r, and what it found of the journal's
// lines.
func (c *recordCache) decodeScan(r containerRecord) (ContainerInfo, journalScan, error) {
	journal := r.journal[:r.complete]
	size := len(r.snapshot) + len(journal)
	if size < minCachedRecordBytes || size > maxRecordCacheBytes {
		return decodeRecordScan(r.snapshot, journal)
	}
	c.mu.Lock()
	entry := c.entries[r.dir]
	c.mu.Unlock()
	var info ContainerInfo
	var scan journalScan
	var snapshot []byte
	// The lines that follow those that the entry's decoding read whole apply
	// to it alone.
	if entry != nil && bytes.Equal(entry.snapshot, r.snapshot) && bytes.HasPrefix(journal, entry.journal) && (len(entry.journal) == len(journal) || entry.scan.whole) {
		info = deepCopy(entry.info)
		if len(entry.journal) == len(journal) {
			return info, entry.scan, nil
		}
		// Kept already.
		snapshot = entry.snapshot
		scan = applyRecordChanges(&info, journal, len(entry.journal), entry.scan.end)
	} else {
		var err error
		if info, scan, err = decodeRecordScan(r.snapshot, journal); err != nil {
			return ContainerInfo{}, journalScan{}, err
		}
		snapshot = bytes.Clone(r.snapshot)
	}
	updated := &recordCacheEntry{snapshot: snapshot, journal: bytes.Clone(journal), info: deepCopy(info), scan: scan}
	c.mu.Lock()
	defer c.mu.Unlock()
	if previous := c.entries[r.dir]; previous != nil {
		c.bytes -= previous.size()
		delete(c.entries, r.dir)
	}
	for other, e := range c.entries {
		if c.bytes+size <= maxRecordCacheBytes {
			break
		}
		c.bytes -= e.size()
		delete(c.entries, other)
	}
	c.entries[r.dir] = updated
	c.bytes += size
	return info, scan, nil
}

// deepCopy returns a copy of v that shares nothing with it that a change
// through its exported fields could reach: what a caller changes of the one,
// the other keeps. What unexported fields refer to, both share.
func deepCopy[T any](v T) T {
	var out T
	src := reflect.ValueOf(&v).Elem()
	copyInto(copyPlanOf(src.Type()), reflect.ValueOf(&out).Elem(), src)
	return out
}

// copyInto sets dst, which is settable and of src's type, whose plan is plan,
// to a deep copy of src.
func copyInto(plan *copyPlan, dst, src reflect.Value) {
	if !plan.references {
		dst.Set(src)
		return
	}
	switch src.Kind() {
	case reflect.Pointer:
		if src.IsNil() {
			dst.SetZero()
			return
		}
		p := reflect.New(src.Type().Elem())
		copyInto(plan.elem, p.Elem(), src.Elem())
		dst.Set(p)
	case reflect.Slice:
		if src.IsNil() {
			dst.SetZero()
			return
		}
		s := reflect.MakeSlice(src.Type(), src.Len(), src.Len())
		if plan.elem.references {
			for i := range src.Len() {
				copyInto(plan.elem, s.Index(i), src.Index(i))
			}
		} else {
			reflect.Copy(s, src)
		}
		dst.Set(s)
	case reflect.Map:
		if src.IsNil() {
			dst.SetZero()
			return
		}
		m := reflect.MakeMapWithSize(src.Type(), src.Len())
		for entries := src.MapRange(); entries.Next(); {
			value := reflect.New(src.Type().Elem()).Elem()
			copyInto(plan.elem, value, entries.Value())
			m.SetMapIndex(entries.Key(), value)
		}
		dst.Set(m)
	case reflect.Array:
		for i := range src.Len() {
			copyInto(plan.elem, dst.Index(i), src.Index(i))
		}
	case reflect.Struct:
		dst.Set(src)
		for _, field := range plan.fields {
			copyInto(field.plan, dst.Field(field.index), src.Field(field.index))
		}
	case reflect.Interface:
		if src.IsNil() {
			dst.SetZero()
			return
		}
		dynamic := src.Elem()
		value := reflect.New(dynamic.Type()).Elem()
		copyInto(copyPlanOf(dynamic.Type()), value, dynamic)
		dst.Set(value)
	default:
		// Channels and functions are shared.
		dst.Set(src)
	}
}

// copyPlan is how copyInto copies values of a type.
type copyPlan struct {
	// references is whether a value of the type refers to memory that a
	// copy must not share: a copy of one that does not is its value.
	references bool
	// elem is the plan of the elements of a pointer, slice, array or map.
	elem *copyPlan
	// fields are a struct's exported fields whose values refer to memory.
	fields []fieldCopyPlan
}

type fieldCopyPlan struct {
	index int
	plan  *copyPlan
}

var (
	copyPlansMu sync.Mutex
	// copyPlans are the plans of the types copied.
	copyPlans = make(map[reflect.Type]*copyPlan)
)

func copyPlanOf(t reflect.Type) *copyPlan {
	copyPlansMu.Lock()
	defer copyPlansMu.Unlock()
	return copyPlanLocked(t)
}

// copyPlanLocked returns the plan of t, which may still be in the making, as
// that of a type that refers to itself through a pointer is when the
// pointer's is made.
//
// Preconditions: copyPlansMu is locked.
func copyPlanLocked(t reflect.Type) *copyPlan {
	if plan, ok := copyPlans[t]; ok {
		return plan
	}
	plan := &copyPlan{}
	copyPlans[t] = plan
	switch t.Kind() {
	case reflect.Pointer, reflect.Slice, reflect.Map:
		plan.references = true
		plan.elem = copyPlanLocked(t.Elem())
	case reflect.Interface:
		plan.references = true
	case reflect.Array:
		plan.elem = copyPlanLocked(t.Elem())
		plan.references = plan.elem.references
	case reflect.Struct:
		for i := range t.NumField() {
			field := t.Field(i)
			if !field.IsExported() {
				continue
			}
			// A struct holds no value of its own type but through a
			// pointer, slice or map, whose plan refers to memory before it
			// is made.
			if fieldPlan := copyPlanLocked(field.Type); fieldPlan.references {
				plan.fields = append(plan.fields, fieldCopyPlan{index: i, plan: fieldPlan})
			}
		}
		plan.references = len(plan.fields) != 0
	}
	return plan
}
