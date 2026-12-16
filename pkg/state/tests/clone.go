// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package tests

import (
	"context"

	"gvisor.dev/gvisor/pkg/state"
)

// cloneNode is a node of a graph whose aliases a clone keeps.
//
// +stateify savable
type cloneNode struct {
	next *cloneNode
	val  int
	// peer points into another node.
	peer *int
	buf  []byte
	// view shares buf's array.
	view []byte
	m    map[string]*cloneNode
	// any holds a node, or a value.
	any any
	// loaded counts the node's afterLoad calls.
	loaded int `state:"nosave"`
	// waited is the val of the node that next was when afterLoad ran.
	waited int `state:"nosave"`
	// waitFor must be complete before the node's afterLoad.
	waitFor *cloneLeaf `state:"wait"`
}

func (n *cloneNode) afterLoad(context.Context) {
	n.loaded++
	if n.waitFor != nil {
		n.waited = n.waitFor.loaded
	}
}

// cloneLeaf is what a cloneNode waits for.
//
// +stateify savable
type cloneLeaf struct {
	loaded int `state:"nosave"`
}

func (l *cloneLeaf) afterLoad(context.Context) {
	l.loaded++
}

// cloneRoot holds a graph of cloneNodes.
//
// +stateify savable
type cloneRoot struct {
	a, b  *cloneNode
	arr   [2]cloneNode
	inArr *cloneNode
	inner cloneValue
}

// cloneValue is a struct held by value.
//
// +stateify savable
type cloneValue struct {
	x int
	p *cloneNode
}

// cloneRich is a struct of many fields, as a kernel's objects are.
//
// +stateify savable
type cloneRich struct {
	a, b, c int64
	d, e    uint32
	f       bool
	name    string
	next    *cloneRich
	prev    *cloneRich
	vals    []int32
	inner   cloneValue
	arr     [4]uint64
	m       map[int]*cloneRich
	iface   any
}

// cloneDescriptor is an entry of a cloneFDTable, as a kernel's FD table's
// descriptors are.
//
// +stateify savable
type cloneDescriptor struct {
	file  *cloneRich
	flags uint32
}

// cloneFDTable holds a map of many entries, as a kernel's FD table saves its
// descriptors.
//
// +stateify savable
type cloneFDTable struct {
	files       []*cloneRich
	descriptors map[int32]cloneDescriptor
}

// newCloneFDTable returns a table of fds descriptors of files files.
func newCloneFDTable(files, fds int) *cloneFDTable {
	t := &cloneFDTable{descriptors: make(map[int32]cloneDescriptor, fds)}
	for i := 0; i < files; i++ {
		t.files = append(t.files, &cloneRich{a: int64(i), name: "file"})
	}
	for fd := 0; fd < fds; fd++ {
		t.descriptors[int32(fd)] = cloneDescriptor{file: t.files[fd%files], flags: uint32(fd % 3)}
	}
	return t
}

// cloneRegistry is what cloneRegistrants register with as they are saved, as
// the endpoints of a network stack do.
//
// +stateify savable
type cloneRegistry struct {
	entries []*cloneRegistrant
}

// cloneRegistrant registers with its registry as it is saved.
//
// +stateify savable
type cloneRegistrant struct {
	reg *cloneRegistry
	id  int
}

func (r *cloneRegistrant) beforeSave() {
	r.reg.entries = append(r.reg.entries, r)
}

// cloneRegistryRoot holds a registry, before the registrants.
//
// +stateify savable
type cloneRegistryRoot struct {
	reg         *cloneRegistry
	registrants []*cloneRegistrant
}

func newCloneRegistryRoot() *cloneRegistryRoot {
	// A full slice: the registrants' appends move its array.
	reg := &cloneRegistry{entries: make([]*cloneRegistrant, 1)}
	reg.entries[0] = &cloneRegistrant{reg: reg, id: 100}
	root := &cloneRegistryRoot{reg: reg}
	for i := 0; i < 3; i++ {
		root.registrants = append(root.registrants, &cloneRegistrant{reg: reg, id: i})
	}
	return root
}

// cloneShape is an interface with methods.
type cloneShape interface {
	area() int
}

// cloneSquare is a shape an interface holds by pointer.
//
// +stateify savable
type cloneSquare struct {
	side int
	next *cloneSquare
}

func (s *cloneSquare) area() int { return s.side * s.side }

// cloneCircle is a shape an interface holds by value.
//
// +stateify savable
type cloneCircle struct {
	r int
}

func (c cloneCircle) area() int { return 3 * c.r * c.r }

// cloneShapes holds shapes in interfaces with methods.
//
// +stateify savable
type cloneShapes struct {
	square, circle, none cloneShape
	sq                   *cloneSquare
}

// clonePlain is a struct of values, which a clone copies whole.
//
// +stateify savable
type clonePlain struct {
	_    struct{}
	a    int64
	b    uint8
	name string
	arr  [3]clonePlainInner
}

// clonePlainInner is a struct of values inside one.
//
// +stateify savable
type clonePlainInner struct {
	x, y uint32
}

// cloneHooked is a struct of values with an afterLoad method, which a clone
// copies field by field, and calls.
//
// +stateify savable
type cloneHooked struct {
	x      int
	loaded int `state:"nosave"`
}

func (h *cloneHooked) afterLoad(context.Context) {
	h.loaded++
}

// cloneUnsaved is a struct of values with a field that is not saved, which
// a clone leaves zero.
//
// +stateify savable
type cloneUnsaved struct {
	x       int
	runtime int `state:"nosave"`
}

// clonePlainHolder holds clonePlains in each way a clone meets them.
//
// +stateify savable
type clonePlainHolder struct {
	// v is a field, p an object of its own, inner a pointer into p, vs an
	// array of them, and iface an interface that holds one.
	v       clonePlain
	p       *clonePlain
	inner   *clonePlainInner
	vs      []clonePlain
	iface   any
	hooked  cloneHooked
	unsaved cloneUnsaved
}

// cloneXstate is what a thread's floating point state's layout is to a
// clone: a struct of many structs of values.
//
// +stateify savable
type cloneXstate struct {
	useXsave   bool
	size       uint32
	components [64]clonePlainInner
}

// cloneCounted is a struct with every hook that go_stateify generates for: a
// beforeSave method, which counts its calls in saves, a field saved as a
// value, and an afterLoad method. A clone records and copies it by its plan.
//
// +stateify savable
type cloneCounted struct {
	saves  *int `state:"nosave"`
	x      int
	next   *cloneCounted
	v      int64 `state:".(int64)"`
	zero   int   `state:"zerovalue"`
	loaded int   `state:"nosave"`
}

func (c *cloneCounted) beforeSave() {
	if c.saves != nil {
		*c.saves++
	}
}

// saveV saves v doubled, which loadV halves.
func (c *cloneCounted) saveV() int64 {
	return c.v * 2
}

func (c *cloneCounted) loadV(_ context.Context, v int64) {
	c.v = v / 2
}

func (c *cloneCounted) afterLoad(context.Context) {
	c.loaded++
}

// cloneManual saves and loads its field itself, as waiter.Queue does: a
// clone records and copies it through its StateSave and StateLoad methods.
//
// +stateify type
type cloneManual struct {
	inner cloneCounted
}

func (m *cloneManual) StateSave(s state.Sink) {
	s.Save(0, &m.inner)
}

func (m *cloneManual) StateLoad(_ context.Context, s state.Source) {
	s.Load(0, &m.inner)
}

// cloneManualEmbed saves and loads itself, and embeds a cloneCounted, whose
// StateCloneSave and StateCloneLoad methods it so has: a clone records and
// copies it through its own StateSave and StateLoad methods, which count the
// loads.
//
// +stateify type
type cloneManualEmbed struct {
	cloneCounted
	loads int `state:"nosave"`
}

func (e *cloneManualEmbed) StateSave(s state.Sink) {
	s.Save(0, &e.cloneCounted)
}

func (e *cloneManualEmbed) StateLoad(_ context.Context, s state.Source) {
	s.Load(0, &e.cloneCounted)
	e.loads++
}

// cloneRegisteredEmbed is as cloneManualEmbed, with state methods written by
// hand rather than generated, but for its StateCloneHooks method, which it
// has of the cloneCounted that it embeds.
type cloneRegisteredEmbed struct {
	cloneCounted
	loads int
}

func (*cloneRegisteredEmbed) StateTypeName() string {
	return "pkg/state/tests.cloneRegisteredEmbed"
}

func (*cloneRegisteredEmbed) StateFields() []string {
	return []string{"cloneCounted"}
}

func (e *cloneRegisteredEmbed) StateSave(s state.Sink) {
	s.Save(0, &e.cloneCounted)
}

func (e *cloneRegisteredEmbed) StateLoad(_ context.Context, s state.Source) {
	s.Load(0, &e.cloneCounted)
	e.loads++
}

func init() {
	state.Register((*cloneRegisteredEmbed)(nil))
}

// cloneCountedHolder holds cloneCounteds by value: in a struct that saves
// them itself, directly, and in an array.
//
// +stateify savable
type cloneCountedHolder struct {
	manual cloneManual
	direct cloneCounted
	arr    [2]cloneCounted
	// ptrs points to arr[0], nothing and direct.
	ptrs [3]*cloneCounted
}

// clonePlanRoot reaches cloneCounteds in each way a clone meets them, and
// structs inside its holder before the holder, so that they are recorded as
// objects of their own first.
//
// +stateify savable
type clonePlanRoot struct {
	inManual *cloneCounted
	inDirect *cloneCounted
	inArr    *cloneCounted
	// later points to the holder, which the clone so meets only once it
	// recorded the pointers above.
	later  **cloneCountedHolder
	vs     []cloneCounted
	shared *cloneCounted
	// manualEmbed and registeredEmbed embed cloneCounteds in structs that
	// save and load themselves.
	manualEmbed     *cloneManualEmbed
	registeredEmbed *cloneRegisteredEmbed
	// byKey and held hold cloneCounteds as a map's values and an
	// interface's.
	byKey map[int]cloneCounted
	held  any
}

// cloneCoordinator is counted in by its members as they load, in a field
// that it does not save, as a TCP endpoint's loadState counts the endpoint
// in its protocol's restore coordinator.
//
// +stateify savable
type cloneCoordinator struct {
	name    string
	members int `state:"nosave"`
}

// cloneMember counts itself in its coordinator as its value field loads.
//
// +stateify savable
type cloneMember struct {
	coordinator *cloneCoordinator
	v           int `state:".(int)"`
}

func (m *cloneMember) saveV() int {
	return m.v
}

func (m *cloneMember) loadV(_ context.Context, v int) {
	m.v = v
	m.coordinator.members++
}

// cloneCoordinatorRoot reaches its members before their coordinator, which a
// clone so copies after the first of them.
//
// +stateify savable
type cloneCoordinatorRoot struct {
	members     [3]*cloneMember
	coordinator *cloneCoordinator
}
