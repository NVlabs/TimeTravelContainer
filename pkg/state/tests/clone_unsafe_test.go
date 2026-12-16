// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package tests

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"reflect"
	"sync"
	"testing"
	"time"
	"unsafe"

	"gvisor.dev/gvisor/pkg/state"
)

// cloneAliases is a graph of cloneNodes with cycles, pointers into other
// objects, slices that share arrays, shared maps, and interfaces.
type cloneAliases struct {
	root *cloneRoot
	a, b *cloneNode
	leaf *cloneLeaf
}

func newCloneAliases() cloneAliases {
	leaf := &cloneLeaf{}
	r := &cloneRoot{}
	a := &cloneNode{val: 1, waitFor: leaf}
	b := &cloneNode{val: 2, next: a, waitFor: leaf}
	a.next = b
	a.peer = &b.val
	a.buf = make([]byte, 8, 16)
	copy(a.buf, "abcdefgh")
	a.view = a.buf[2:6]
	a.m = map[string]*cloneNode{"b": b}
	b.m = a.m
	a.any = b
	b.any = cloneValue{x: 7, p: a}
	r.a, r.b = a, b
	r.arr[1].val = 3
	r.arr[1].next = a
	r.inArr = &r.arr[1]
	r.inner = cloneValue{x: 9, p: &r.arr[0]}
	return cloneAliases{root: r, a: a, b: b, leaf: leaf}
}

// check checks that c is a copy of the graph as newCloneAliases made it,
// which keeps what points where, all within the copy.
func (g cloneAliases) check(t *testing.T, c *cloneRoot) {
	t.Helper()
	a, b := g.a, g.b
	if c.a == a || c.b == b || c.a == nil || c.b == nil {
		t.Fatalf("the clone's nodes are the source's, or nil: %p %p", c.a, c.b)
	}
	if c.a.val != 1 || c.b.val != 2 || c.arr[1].val != 3 {
		t.Errorf("the nodes' values are %d, %d, %d, want 1, 2, 3", c.a.val, c.b.val, c.arr[1].val)
	}
	if c.a.next != c.b || c.b.next != c.a {
		t.Errorf("the clone's cycle is broken")
	}
	if c.a.peer != &c.b.val {
		t.Errorf("a pointer into another node points to %p, want %p", c.a.peer, &c.b.val)
	}
	if string(c.a.buf) != "abcdefgh" || cap(c.a.buf) != 16 {
		t.Errorf("buf is %q of capacity %d", c.a.buf, cap(c.a.buf))
	}
	if len(c.a.view) != 4 || cap(c.a.view) != 14 || &c.a.view[0] != &c.a.buf[2] {
		t.Errorf("view does not share buf's array")
	}
	if reflect.ValueOf(c.a.m).UnsafePointer() != reflect.ValueOf(c.b.m).UnsafePointer() ||
		reflect.ValueOf(c.a.m).UnsafePointer() == reflect.ValueOf(a.m).UnsafePointer() {
		t.Errorf("the nodes' map is not one map of the clone's")
	}
	if len(c.a.m) != 1 || c.a.m["b"] != c.b {
		t.Errorf("the map is %v, want b alone", c.a.m)
	}
	if c.a.any != any(c.b) {
		t.Errorf("an interface holds %v, want the clone's b", c.a.any)
	}
	if v, ok := c.b.any.(cloneValue); !ok || v.x != 7 || v.p != c.a {
		t.Errorf("an interface holds %#v, want a value that points to the clone's a", c.b.any)
	}
	if c.inArr != &c.arr[1] || c.arr[1].next != c.a {
		t.Errorf("a pointer into an array points to %p, want %p", c.inArr, &c.arr[1])
	}
	if c.inner.x != 9 || c.inner.p != &c.arr[0] {
		t.Errorf("a struct held by value is %#v", c.inner)
	}
	if c.a.loaded != 1 || c.b.loaded != 1 || c.arr[1].loaded != 1 {
		t.Errorf("afterLoad ran %d, %d, %d times, want once each", c.a.loaded, c.b.loaded, c.arr[1].loaded)
	}
	if c.a.waitFor == g.leaf || c.a.waitFor != c.b.waitFor || c.a.waitFor.loaded != 1 {
		t.Errorf("the leaf is not the clone's, or ran afterLoad %d times", c.a.waitFor.loaded)
	}
	if c.a.waited != 1 || c.b.waited != 1 {
		t.Errorf("a node's afterLoad ran before its leaf's")
	}
	// Nothing of the clone is the source's.
	for _, p := range []unsafe.Pointer{unsafe.Pointer(c.a.next), unsafe.Pointer(c.b.next), unsafe.Pointer(c.a.peer), unsafe.Pointer(&c.a.buf[0])} {
		for _, q := range []unsafe.Pointer{unsafe.Pointer(a), unsafe.Pointer(b), unsafe.Pointer(&b.val), unsafe.Pointer(&a.buf[0])} {
			if p == q {
				t.Errorf("the clone points to the source's %p", q)
			}
		}
	}
}

// TestCloneAliases checks that a clone keeps what points where.
func TestCloneAliases(t *testing.T) {
	g := newCloneAliases()
	var c cloneRoot
	if _, err := state.Clone(context.Background(), context.Background(), g.root, &c, state.SaveOptions{}); err != nil {
		t.Fatalf("Clone: %v", err)
	}
	g.check(t, &c)
}

// TestSaveKeepsSharedArrays checks that a save leaves alone the unused
// capacity of a slice where another slice of the same array holds live
// elements, and that a load keeps them and the slices' sharing. (The encoder,
// unlike a clone, has no way to refer to an array from inside another one, so
// the slices start together.)
func TestSaveKeepsSharedArrays(t *testing.T) {
	n := &cloneNode{buf: make([]byte, 8, 16)}
	copy(n.buf, "abcdefgh")
	n.view = n.buf[:4]
	var saved bytes.Buffer
	if _, err := state.Save(context.Background(), &saved, n); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if string(n.buf) != "abcdefgh" {
		t.Errorf("the save changed buf to %q", n.buf)
	}
	var c cloneNode
	if _, err := state.Load(context.Background(), &saved, &c); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if string(c.buf) != "abcdefgh" || cap(c.buf) != 16 {
		t.Errorf("loaded buf is %q of capacity %d", c.buf, cap(c.buf))
	}
	if string(c.view) != "abcd" || cap(c.view) != 16 || &c.view[0] != &c.buf[0] {
		t.Errorf("loaded view %q of capacity %d does not share buf's array", c.view, cap(c.view))
	}
}

// TestRecordingCopies checks that copies of a recording, made at once, are
// each a copy of the source as it was recorded, of its own.
func TestRecordingCopies(t *testing.T) {
	g := newCloneAliases()
	rec, err := state.Record(context.Background(), g.root, state.SaveOptions{})
	if err != nil {
		t.Fatalf("Record: %v", err)
	}
	// What changes after the recording is no copy's.
	g.a.val, g.b.val, g.root.arr[1].val = 10, 20, 30
	copy(g.a.buf, "ABCDEFGH")
	g.a.m["c"] = g.a
	g.b.any = cloneValue{x: 70}

	copies := make([]cloneRoot, 4)
	errs := make([]error, len(copies))
	var wg sync.WaitGroup
	for i := range copies {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = rec.Copy(context.Background(), &copies[i])
		}()
	}
	wg.Wait()
	for i := range copies {
		if errs[i] != nil {
			t.Fatalf("Copy %d: %v", i, errs[i])
		}
		g.check(t, &copies[i])
	}
	c0, c1 := &copies[0], &copies[1]
	if c0.a == c1.a || &c0.a.buf[0] == &c1.a.buf[0] || c0.inArr == c1.inArr ||
		reflect.ValueOf(c0.a.m).UnsafePointer() == reflect.ValueOf(c1.a.m).UnsafePointer() {
		t.Errorf("copies share objects")
	}
	var wrong cloneValue
	if _, err := rec.Copy(context.Background(), &wrong); err == nil {
		t.Errorf("Copy of a cloneRoot into a cloneValue succeeded")
	}
}

// TestCloneBinaryTime checks that a clone copies a time.Time, which the
// encoder saves through its binary codec, as a save and a load do: the same
// instant and zone offset, without the monotonic reading, and pointers to it
// still point to it.
func TestCloneBinaryTime(t *testing.T) {
	for name, timestamp := range map[string]time.Time{
		"zero":      {},
		"zone":      time.Date(2026, time.October, 7, 12, 0, 0, 1, time.FixedZone("offset", 3661)),
		"monotonic": time.Now(),
	} {
		t.Run(name, func(t *testing.T) {
			original := timeContainer{timestamp: timestamp}
			original.pointer = &original.timestamp
			var c timeContainer
			if _, err := state.Clone(context.Background(), context.Background(), &original, &c, state.SaveOptions{}); err != nil {
				t.Fatalf("Clone: %v", err)
			}
			if !c.timestamp.Equal(timestamp) {
				t.Errorf("timestamp = %v, want %v", c.timestamp, timestamp)
			}
			_, wantOffset := timestamp.Zone()
			if _, gotOffset := c.timestamp.Zone(); gotOffset != wantOffset {
				t.Errorf("zone offset = %d, want %d", gotOffset, wantOffset)
			}
			if c.timestamp != c.timestamp.Round(0) {
				t.Errorf("cloned timestamp contains a monotonic reading: %v", c.timestamp)
			}
			if c.pointer != &c.timestamp {
				t.Errorf("pointer = %p, want alias %p", c.pointer, &c.timestamp)
			}
		})
	}
}

// TestCloneRejectsSecondRoot checks that a clone, like a save, refuses a
// graph that reaches another object of the root's type.
func TestCloneRejectsSecondRoot(t *testing.T) {
	other := &cloneRoot{}
	r := &cloneRoot{a: &cloneNode{any: other}}
	var c cloneRoot
	if _, err := state.Clone(context.Background(), context.Background(), r, &c, state.SaveOptions{RejectMultipleRootObjects: true}); err == nil {
		t.Errorf("Clone reached a second root")
	}
}

func BenchmarkClone(b *testing.B) {
	for objName, objInfo := range allObjects {
		b.Run(objName, func(b *testing.B) {
			v := objInfo.New(1024)
			b.ReportAllocs()
			for b.Loop() {
				// v points to the object.
				dst := reflect.New(reflect.TypeOf(v).Elem())
				if _, err := state.Clone(context.Background(), context.Background(), v, dst.Interface(), state.SaveOptions{}); err != nil {
					b.Errorf("clone failed: %v", err)
				}
			}
		})
	}
}

// buildRich builds a ring of n cloneRich, which refer to each other.
func buildRich(n int) any {
	nodes := make([]*cloneRich, n)
	for i := range nodes {
		nodes[i] = &cloneRich{a: int64(i), b: 2, c: 3, d: 4, e: 5, f: true, name: "node", vals: []int32{1, 2, 3}, arr: [4]uint64{1, 2, 3, 4}}
	}
	for i, n := range nodes {
		n.next = nodes[(i+1)%len(nodes)]
		n.prev = nodes[(i+len(nodes)-1)%len(nodes)]
		n.inner = cloneValue{x: i, p: nil}
		if i%16 == 0 {
			n.m = map[int]*cloneRich{i: n.next}
		}
		n.iface = n.prev
	}
	return &nodes
}

func BenchmarkRich(b *testing.B) {
	const n = 1000
	v := buildRich(n)
	b.Run("encode", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			if _, err := state.Save(context.Background(), io.Discard, v); err != nil {
				b.Fatal(err)
			}
		}
	})
	var buf bytes.Buffer
	if _, err := state.Save(context.Background(), &buf, v); err != nil {
		b.Fatal(err)
	}
	b.Run("decode", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			dst := reflect.New(reflect.TypeOf(v).Elem())
			if _, err := state.Load(context.Background(), bytes.NewReader(buf.Bytes()), dst.Interface()); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("clone", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			dst := reflect.New(reflect.TypeOf(v).Elem())
			if _, err := state.Clone(context.Background(), context.Background(), v, dst.Interface(), state.SaveOptions{}); err != nil {
				b.Fatal(err)
			}
		}
	})
}

// A clone of a map of structs that refer to objects holds the entries, which
// refer to the copies of the objects.
func TestCloneMapOfStructs(t *testing.T) {
	const files, fds = 7, 1000
	src := newCloneFDTable(files, fds)
	var c cloneFDTable
	if _, err := state.Clone(context.Background(), context.Background(), src, &c, state.SaveOptions{}); err != nil {
		t.Fatalf("Clone: %v", err)
	}
	if len(c.files) != files || len(c.descriptors) != fds {
		t.Fatalf("clone has %d files, %d descriptors; want %d, %d", len(c.files), len(c.descriptors), files, fds)
	}
	for fd := int32(0); fd < fds; fd++ {
		d, ok := c.descriptors[fd]
		if !ok {
			t.Fatalf("clone has no descriptor %d", fd)
		}
		if want := c.files[int(fd)%files]; d.file != want {
			t.Fatalf("descriptor %d refers to %p, want the copy %p", fd, d.file, want)
		}
		if d.file == src.files[int(fd)%files] {
			t.Fatalf("descriptor %d refers to the source's file", fd)
		}
		if want := uint32(fd % 3); d.flags != want {
			t.Fatalf("descriptor %d has flags %d, want %d", fd, d.flags, want)
		}
	}
}

// BenchmarkCloneMap clones a map of many entries, as a fork of a branch of a
// process of many files clones its FD table.
func BenchmarkCloneMap(b *testing.B) {
	src := newCloneFDTable(1000, 150000)
	b.ReportAllocs()
	for b.Loop() {
		var c cloneFDTable
		if _, err := state.Clone(context.Background(), context.Background(), src, &c, state.SaveOptions{}); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkCloneLarge clones a ring of cloneRich too large for the CPU's
// caches, as a fork of a branch of many objects clones its kernel.
func BenchmarkCloneLarge(b *testing.B) {
	v := buildRich(200000)
	b.ReportAllocs()
	for b.Loop() {
		dst := reflect.New(reflect.TypeOf(v).Elem())
		if _, err := state.Clone(context.Background(), context.Background(), v, dst.Interface(), state.SaveOptions{}); err != nil {
			b.Fatal(err)
		}
	}
}

// TestCloneTakesValuesWhenSaved checks that a clone takes what a struct's
// StateSave method saved as it was then, as the encoder does, though what
// another object's StateSave method does later changes it.
func TestCloneTakesValuesWhenSaved(t *testing.T) {
	var buf bytes.Buffer
	if _, err := state.Save(context.Background(), &buf, newCloneRegistryRoot()); err != nil {
		t.Fatalf("Save: %v", err)
	}
	var loaded cloneRegistryRoot
	if _, err := state.Load(context.Background(), &buf, &loaded); err != nil {
		t.Fatalf("Load: %v", err)
	}
	var cloned cloneRegistryRoot
	if _, err := state.Clone(context.Background(), context.Background(), newCloneRegistryRoot(), &cloned, state.SaveOptions{}); err != nil {
		t.Fatalf("Clone: %v", err)
	}
	if !reflect.DeepEqual(loaded, cloned) {
		t.Errorf("the clone differs from the load:\n\tloaded: %#v\n\tcloned: %#v", loaded, cloned)
	}
	if len(cloned.reg.entries) != len(loaded.reg.entries) {
		t.Errorf("the clone's registry has %d entries, the load's %d", len(cloned.reg.entries), len(loaded.reg.entries))
	}
}

// TestCloneInterfacesWithMethods checks that the copies of interfaces with
// methods hold copies of what the source's hold, by pointer and by value,
// and copies of a recording too.
func TestCloneInterfacesWithMethods(t *testing.T) {
	sq := &cloneSquare{side: 3}
	sq.next = sq
	src := &cloneShapes{square: sq, circle: cloneCircle{r: 2}, sq: sq}
	check := func(c *cloneShapes) {
		t.Helper()
		square, ok := c.square.(*cloneSquare)
		if !ok || square == sq || square != c.sq || square.next != square || c.square.area() != 9 {
			t.Errorf("the square is %#v, want a copy of the source's that the clone points to", c.square)
		}
		if circle, ok := c.circle.(cloneCircle); !ok || circle.r != 2 || c.circle.area() != 12 {
			t.Errorf("the circle is %#v, want cloneCircle{r: 2}", c.circle)
		}
		if c.none != nil {
			t.Errorf("an interface that held nothing holds %#v", c.none)
		}
	}
	var c cloneShapes
	if _, err := state.Clone(context.Background(), context.Background(), src, &c, state.SaveOptions{}); err != nil {
		t.Fatalf("Clone: %v", err)
	}
	check(&c)
	rec, err := state.Record(context.Background(), src, state.SaveOptions{})
	if err != nil {
		t.Fatalf("Record: %v", err)
	}
	copies := make([]cloneShapes, 3)
	for i := range copies {
		if _, err := rec.Copy(context.Background(), &copies[i]); err != nil {
			t.Fatalf("Copy %d: %v", i, err)
		}
		check(&copies[i])
	}
	if copies[0].sq == copies[1].sq {
		t.Errorf("copies share a square")
	}
}

func newClonePlainHolder() *clonePlainHolder {
	p := &clonePlain{a: -2, b: 7, name: "object", arr: [3]clonePlainInner{{1, 2}, {3, 4}, {5, 6}}}
	return &clonePlainHolder{
		v:       clonePlain{a: 1, name: "field", arr: [3]clonePlainInner{{x: 9}}},
		p:       p,
		inner:   &p.arr[1],
		vs:      []clonePlain{{a: 3}, {b: 4, name: "element"}},
		iface:   clonePlain{a: 5, name: "held"},
		hooked:  cloneHooked{x: 6},
		unsaved: cloneUnsaved{x: 8, runtime: 9},
	}
}

// checkClonePlainHolder checks that c is a copy of what newClonePlainHolder
// made, src, of its own.
func checkClonePlainHolder(t *testing.T, src, c *clonePlainHolder) {
	t.Helper()
	if c.v != src.v {
		t.Errorf("the field is %+v, want %+v", c.v, src.v)
	}
	if c.p == src.p || c.p == nil || *c.p != *src.p {
		t.Errorf("the object is %p %+v, want a copy of %+v", c.p, c.p, *src.p)
	}
	if c.inner != &c.p.arr[1] {
		t.Errorf("the pointer into the object points to %p, want %p", c.inner, &c.p.arr[1])
	}
	if len(c.vs) != 2 || &c.vs[0] == &src.vs[0] || c.vs[0] != src.vs[0] || c.vs[1] != src.vs[1] {
		t.Errorf("the array is %+v, want a copy of %+v", c.vs, src.vs)
	}
	if held, ok := c.iface.(clonePlain); !ok || held != src.iface.(clonePlain) {
		t.Errorf("the interface holds %#v, want %#v", c.iface, src.iface)
	}
	if c.hooked.x != 6 || c.hooked.loaded != 1 {
		t.Errorf("the hooked struct is %+v, want x 6, loaded once", c.hooked)
	}
	if c.unsaved.x != 8 || c.unsaved.runtime != 0 {
		t.Errorf("the struct with an unsaved field is %+v, want x 8 and runtime 0", c.unsaved)
	}
}

// TestClonePlainStructs checks that a clone copies structs of values, which
// it copies whole, as a save and a load do, wherever it meets them: and so
// that it does not copy whole a struct of values that does more than save
// its fields.
func TestClonePlainStructs(t *testing.T) {
	// cloneHookPlain, of package state.
	const plainBit = 1 << 5
	plain := func(h interface{ StateCloneHooks() (string, uint32) }) bool {
		_, hooks := h.StateCloneHooks()
		return hooks&plainBit != 0
	}
	if !plain(&clonePlain{}) || !plain(&clonePlainInner{}) {
		t.Errorf("structs of saved values are not plain")
	}
	if plain(&cloneHooked{}) || plain(&cloneUnsaved{}) {
		t.Errorf("a struct with an afterLoad method, or an unsaved field, is plain")
	}
	src := newClonePlainHolder()
	var buf bytes.Buffer
	if _, err := state.Save(context.Background(), &buf, src); err != nil {
		t.Fatalf("Save: %v", err)
	}
	var loaded clonePlainHolder
	if _, err := state.Load(context.Background(), &buf, &loaded); err != nil {
		t.Fatalf("Load: %v", err)
	}
	checkClonePlainHolder(t, src, &loaded)
	var cloned clonePlainHolder
	if _, err := state.Clone(context.Background(), context.Background(), src, &cloned, state.SaveOptions{}); err != nil {
		t.Fatalf("Clone: %v", err)
	}
	checkClonePlainHolder(t, src, &cloned)

	// A recording keeps the values as they were.
	rec, err := state.Record(context.Background(), src, state.SaveOptions{})
	if err != nil {
		t.Fatalf("Record: %v", err)
	}
	want := newClonePlainHolder()
	src.v.a, src.p.arr[1].x, src.vs[1].name, src.iface = 100, 101, "changed", clonePlain{a: 102}
	for i := 0; i < 2; i++ {
		var c clonePlainHolder
		if _, err := rec.Copy(context.Background(), &c); err != nil {
			t.Fatalf("Copy: %v", err)
		}
		checkClonePlainHolder(t, want, &c)
	}
}

// TestClonePlainRootFields checks that a clone into a root that holds values
// already leaves those of its fields of value that the source has zero, as
// a load does.
func TestClonePlainRootFields(t *testing.T) {
	src := &clonePlain{b: 5, arr: [3]clonePlainInner{{x: 1}}}
	preset := func() clonePlain {
		return clonePlain{a: 42, name: "kept", arr: [3]clonePlainInner{{y: 7}, {x: 8}}}
	}
	var buf bytes.Buffer
	if _, err := state.Save(context.Background(), &buf, &clonePlainHolder{v: *src}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	loaded := clonePlainHolder{v: preset()}
	if _, err := state.Load(context.Background(), &buf, &loaded); err != nil {
		t.Fatalf("Load: %v", err)
	}
	cloned := clonePlainHolder{v: preset()}
	if _, err := state.Clone(context.Background(), context.Background(), &clonePlainHolder{v: *src}, &cloned, state.SaveOptions{}); err != nil {
		t.Fatalf("Clone: %v", err)
	}
	if cloned.v != loaded.v {
		t.Errorf("the clone's field is %+v, the load's %+v", cloned.v, loaded.v)
	}
}

// BenchmarkClonePlain clones threads' worth of layouts.
func BenchmarkClonePlain(b *testing.B) {
	layouts := make([]*cloneXstate, 200)
	for i := range layouts {
		layouts[i] = &cloneXstate{useXsave: true, size: 2696}
		for j := range layouts[i].components {
			layouts[i].components[j] = clonePlainInner{x: uint32(j), y: uint32(j * 64)}
		}
	}
	b.ReportAllocs()
	for b.Loop() {
		var dst []*cloneXstate
		if _, err := state.Clone(context.Background(), context.Background(), &layouts, &dst, state.SaveOptions{}); err != nil {
			b.Fatal(err)
		}
	}
}

// newClonePlanRoot returns a clonePlanRoot, with each cloneCounted's
// beforeSave calls counted in its own element of counts, which it returns.
func newClonePlanRoot() (*clonePlanRoot, []int) {
	h := &cloneCountedHolder{}
	r := &clonePlanRoot{
		later:           &h,
		vs:              make([]cloneCounted, 3),
		manualEmbed:     &cloneManualEmbed{},
		registeredEmbed: &cloneRegisteredEmbed{},
	}
	all := []*cloneCounted{&h.manual.inner, &h.direct, &h.arr[0], &h.arr[1], &r.vs[0], &r.vs[1], &r.vs[2], &r.manualEmbed.cloneCounted, &r.registeredEmbed.cloneCounted}
	// And two outside the ring, the map's and the interface's, last.
	counts := make([]int, len(all)+2)
	for i, c := range all {
		c.saves = &counts[i]
		c.x = 10 + i
		c.v = int64(20 + i)
		c.next = all[(i+1)%len(all)]
		// Not saved: a copy's starts at zero.
		c.loaded = 30 + i
	}
	r.inManual, r.inDirect, r.inArr, r.shared = &h.manual.inner, &h.direct, &h.arr[1], &r.vs[1]
	h.ptrs = [3]*cloneCounted{&h.arr[0], nil, &h.direct}
	r.byKey = map[int]cloneCounted{1: {saves: &counts[len(all)], x: 1, v: 2, loaded: 5}}
	r.held = cloneCounted{saves: &counts[len(all)+1], x: 3, v: 4, loaded: 6}
	return r, counts
}

// checkClonePlanRoot checks that c is a copy of what newClonePlanRoot made,
// src, of its own, and loaded as a load would.
func checkClonePlanRoot(t *testing.T, src, c *clonePlanRoot) {
	t.Helper()
	if c.later == nil || *c.later == nil || *c.later == *src.later {
		t.Fatalf("the holder is %p, want a copy of %p", c.later, *src.later)
	}
	h := *c.later
	if c.inManual != &h.manual.inner || c.inDirect != &h.direct || c.inArr != &h.arr[1] || c.shared != &c.vs[1] {
		t.Errorf("the pointers into the holder and the array point elsewhere")
	}
	if h.ptrs != [3]*cloneCounted{&h.arr[0], nil, &h.direct} {
		t.Errorf("the holder's array of pointers is %v, want %p, nil, %p", h.ptrs, &h.arr[0], &h.direct)
	}
	if c.manualEmbed == nil || c.registeredEmbed == nil {
		t.Fatalf("the structs that embed cloneCounteds were not copied")
	}
	all := []*cloneCounted{&h.manual.inner, &h.direct, &h.arr[0], &h.arr[1], &c.vs[0], &c.vs[1], &c.vs[2], &c.manualEmbed.cloneCounted, &c.registeredEmbed.cloneCounted}
	for i, cc := range all {
		if cc.x != 10+i || cc.v != int64(20+i) || cc.next != all[(i+1)%len(all)] || cc.loaded != 1 || cc.saves != nil {
			t.Errorf("struct %d is %+v, want x %d, v %d, the copy's next, loaded once, no saves", i, *cc, 10+i, 20+i)
		}
	}
	if e, ok := c.byKey[1]; len(c.byKey) != 1 || !ok || e.x != 1 {
		t.Errorf("the map is %+v, want 1: x 1", c.byKey)
	}
	if e, ok := c.held.(cloneCounted); !ok || e.x != 3 {
		t.Errorf("the interface holds %+v, want a cloneCounted of x 3", c.held)
	}
	if c.manualEmbed.loads != 1 || c.registeredEmbed.loads != 1 {
		t.Errorf("the structs that embed cloneCounteds loaded themselves %d and %d times, want once each", c.manualEmbed.loads, c.registeredEmbed.loads)
	}
}

// checkClonePlanValues checks that c's map and interface hold what loaded's
// do: a load runs the afterLoad methods of their values on copies of them,
// as a clone does.
func checkClonePlanValues(t *testing.T, loaded, c *clonePlanRoot) {
	t.Helper()
	if !reflect.DeepEqual(c.byKey, loaded.byKey) || !reflect.DeepEqual(c.held, loaded.held) {
		t.Errorf("the map and the interface hold %+v and %+v, want %+v and %+v, as loaded", c.byKey, c.held, loaded.byKey, loaded.held)
	}
}

// TestClonePlans checks that a clone records and copies structs by their
// plans as a save and a load do, wherever it meets them: their beforeSave
// methods run once each, though the clone meets them as objects of their
// own first, their value fields are saved and loaded through their methods,
// and their afterLoad methods run once each.
func TestClonePlans(t *testing.T) {
	src, counts := newClonePlanRoot()
	var buf bytes.Buffer
	if _, err := state.Save(context.Background(), &buf, src); err != nil {
		t.Fatalf("Save: %v", err)
	}
	for i, n := range counts {
		if n != 1 {
			t.Fatalf("Save ran beforeSave of struct %d %d times", i, n)
		}
		counts[i] = 0
	}
	var loaded clonePlanRoot
	if _, err := state.Load(context.Background(), &buf, &loaded); err != nil {
		t.Fatalf("Load: %v", err)
	}
	checkClonePlanRoot(t, src, &loaded)

	var cloned clonePlanRoot
	stats, err := state.Clone(context.Background(), context.Background(), src, &cloned, state.SaveOptions{})
	if err != nil {
		t.Fatalf("Clone: %v", err)
	}
	// The holder, its direct and arr's two cloneCounteds, vs's three, and
	// the map's value.
	const planned = 1 + 1 + 2 + 3 + 1
	if stats.Planned != planned {
		t.Errorf("Clone copied %d structs by their plans, want %d", stats.Planned, planned)
	}
	checkClonePlanRoot(t, src, &cloned)
	checkClonePlanValues(t, &loaded, &cloned)
	for i, n := range counts {
		if n != 1 {
			t.Errorf("Clone ran beforeSave of struct %d %d times, want once", i, n)
		}
		counts[i] = 0
	}

	rec, err := state.Record(context.Background(), src, state.SaveOptions{})
	if err != nil {
		t.Fatalf("Record: %v", err)
	}
	for i := 0; i < 2; i++ {
		var c clonePlanRoot
		stats, err := rec.Copy(context.Background(), &c)
		if err != nil {
			t.Fatalf("Copy %d: %v", i, err)
		}
		if stats.Planned != planned {
			t.Errorf("Copy %d copied %d structs by their plans, want %d", i, stats.Planned, planned)
		}
		checkClonePlanRoot(t, src, &c)
		checkClonePlanValues(t, &loaded, &c)
	}
	for i, n := range counts {
		if n != 1 {
			t.Errorf("Record ran beforeSave of struct %d %d times, want once", i, n)
		}
	}
}

// TestClonePlanRejectsNonZero checks that a clone fails as a save does when a
// zerovalue field is not zero.
func TestClonePlanRejectsNonZero(t *testing.T) {
	src, _ := newClonePlanRoot()
	(*src.later).direct.zero = 1
	if _, err := state.Save(context.Background(), io.Discard, src); err == nil {
		t.Fatalf("Save succeeded with a zerovalue field set")
	}
	var c clonePlanRoot
	if _, err := state.Clone(context.Background(), context.Background(), src, &c, state.SaveOptions{}); err == nil {
		t.Errorf("Clone succeeded with a zerovalue field set")
	}
}

// TestClonePlanKeepsLoadedUnsavedFields checks that a clone leaves a field
// that a struct does not save as other structs' load hooks set it, as a load
// does, though it copies the struct after them: a copy that adopts the
// struct's snapshot must not clear the field afterward.
func TestClonePlanKeepsLoadedUnsavedFields(t *testing.T) {
	coord := &cloneCoordinator{name: "r", members: 7}
	src := &cloneCoordinatorRoot{coordinator: coord}
	for i := range src.members {
		src.members[i] = &cloneMember{coordinator: coord, v: 10 + i}
	}
	check := func(what string, c *cloneCoordinatorRoot) {
		t.Helper()
		if c.coordinator == nil || c.coordinator == coord || c.coordinator.name != "r" {
			t.Fatalf("%s: the coordinator is %+v, want a copy of %p", what, c.coordinator, coord)
		}
		if c.coordinator.members != len(src.members) {
			t.Errorf("%s: the coordinator counts %d members, want %d", what, c.coordinator.members, len(src.members))
		}
		for i, r := range c.members {
			if r == nil || r == src.members[i] || r.coordinator != c.coordinator || r.v != 10+i {
				t.Errorf("%s: member %d is %+v, want a copy of v %d in the copy's coordinator", what, i, r, 10+i)
			}
		}
	}
	var buf bytes.Buffer
	if _, err := state.Save(context.Background(), &buf, src); err != nil {
		t.Fatalf("Save: %v", err)
	}
	var loaded cloneCoordinatorRoot
	if _, err := state.Load(context.Background(), &buf, &loaded); err != nil {
		t.Fatalf("Load: %v", err)
	}
	check("Load", &loaded)

	var cloned cloneCoordinatorRoot
	if _, err := state.Clone(context.Background(), context.Background(), src, &cloned, state.SaveOptions{}); err != nil {
		t.Fatalf("Clone: %v", err)
	}
	check("Clone", &cloned)

	rec, err := state.Record(context.Background(), src, state.SaveOptions{})
	if err != nil {
		t.Fatalf("Record: %v", err)
	}
	for i := 0; i < 2; i++ {
		var c cloneCoordinatorRoot
		if _, err := rec.Copy(context.Background(), &c); err != nil {
			t.Fatalf("Copy %d: %v", i, err)
		}
		check(fmt.Sprintf("Copy %d", i), &c)
	}
	if coord.members != 7 {
		t.Errorf("the source's coordinator counts %d members, want 7 as it was", coord.members)
	}
}
