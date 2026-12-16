// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package state

import (
	"context"
	"reflect"
	"strings"
	"sync"
	"unsafe"
)

// cloneHooker is implemented by the structs that go_stateify generates
// state methods for.
type cloneHooker interface {
	// StateCloneHooks returns the name of the struct's type, as its
	// StateTypeName method returns it, and its cloneHook bits.
	StateCloneHooks() (string, uint32)
}

// cloneSaveHooks is implemented by the structs of cloneHooksSave bits.
type cloneSaveHooks interface {
	// StateCloneSave does what the struct's StateSave method does besides
	// saving each field as it is: the struct's beforeSave, the checks of its
	// zerovalue fields, and the saves of its value fields, in StateSave's
	// order.
	StateCloneSave(Sink)
}

// cloneLoadHooks is implemented by the structs of cloneHooksLoad bits.
type cloneLoadHooks interface {
	// StateCloneLoad does what the struct's StateLoad method does besides
	// loading each field as it is: the loads of its value fields, and its
	// afterLoad. A clone runs it once the struct's other fields are loaded,
	// where StateLoad loads the fields in their order: loading a value
	// field must neither use nor change a saved field after it, and none
	// does.
	StateCloneLoad(context.Context, Source)
}

// Bits of cloneHooker.StateCloneHooks, which go_stateify generates.
const (
	// cloneHookBeforeSave, cloneHookZeroValue, cloneHookValues and
	// cloneHookAfterLoad are what the struct's StateSave and StateLoad
	// methods do besides saving and loading each field as it is: they call
	// its beforeSave, check that its zerovalue fields are zero, save and
	// load its value fields, and call its afterLoad.
	cloneHookBeforeSave = 1 << 0
	cloneHookZeroValue  = 1 << 1
	cloneHookValues     = 1 << 2
	cloneHookAfterLoad  = 1 << 3
	// cloneHookGenerated is whether go_stateify generated the struct's
	// StateSave and StateLoad methods, and so StateCloneSave and
	// StateCloneLoad, of its other bits.
	cloneHookGenerated = 1 << 4
	// cloneHookPlain is whether StateSave saves each field as it is and
	// StateLoad loads each, neither does anything else, and no field is
	// tagged (see plainStruct).
	cloneHookPlain = 1 << 5

	// cloneHooksSave are the bits for which StateCloneSave does something,
	// and cloneHooksLoad those for which StateCloneLoad does.
	cloneHooksSave = cloneHookBeforeSave | cloneHookZeroValue | cloneHookValues
	cloneHooksLoad = cloneHookValues | cloneHookAfterLoad
)

var (
	cloneSaveHooksType = reflect.TypeOf((*cloneSaveHooks)(nil)).Elem()
	cloneLoadHooksType = reflect.TypeOf((*cloneLoadHooks)(nil)).Elem()
)

// cloneHooksOf returns the cloneHook bits of typ, a struct type, and the
// names of the fields of its type information; or 0 if go_stateify did not
// generate them for typ: if typ has a StateCloneHooks method, it is that of
// a struct that it embeds, whose bits are not typ's.
func cloneHooksOf(typ reflect.Type) (uint32, []string) {
	h, ok := reflect.New(typ).Interface().(cloneHooker)
	if !ok {
		return 0, nil
	}
	info, ok := lookupTypeInfo(typ)
	if !ok || globalTypeDatabase[info.Name] != typ {
		// Not registered itself: its methods are another type's.
		return 0, nil
	}
	name, hooks := h.StateCloneHooks()
	if name != info.Name {
		// Registered, with state methods of its own, which take an
		// embedded struct's StateCloneHooks.
		return 0, nil
	}
	return hooks, info.Fields
}

// planOpKind is what a planOp does.
type planOpKind uint8

const (
	// planBytes copies bytes that hold no pointers.
	planBytes planOpKind = iota
	// planString copies a string, which the copy shares.
	planString
	// planValue copies a value of strings, as a plain struct or an array of
	// them, which refers to no objects.
	planValue
	// planPointer copies a pointer, or an array of them, to the copy of
	// what it points to.
	planPointer
	// planSlice, planMap, planInterface and planOther record and copy a
	// field as the reflective path does.
	planSlice
	planMap
	planInterface
	planOther
	// planStruct records and copies a struct, or an array of them, by its
	// own plan.
	planStruct
)

// planOp is what a clone does with a field, or, of planBytes, with fields
// next to each other.
type planOp struct {
	kind planOpKind
	// wait is whether the field is tagged wait: the struct's copy waits for
	// what it refers to, as LoadWait makes it.
	wait bool
	// off is the field's offset, and size, of planBytes, the bytes'.
	off, size uintptr
	// n is the number of a planPointer's pointers, or of a planStruct's
	// structs, stride bytes apart: more than one of an array.
	n      int
	stride uintptr
	// typ is the field's type, and elem, of a planPointer, the type it
	// points to.
	typ, elem reflect.Type
	// plan is a planStruct's.
	plan *structPlan
}

// planField is a field that a struct's StateSave method saves as it is.
type planField struct {
	slot int
	off  uintptr
	typ  reflect.Type
}

// planZero is a field that a struct's StateSave method does not save as it
// is, or, of bytes that hold no pointers, fields next to each other: a new
// struct, into which StateLoad loads, holds them as zero (see clearPlanned).
type planZero struct {
	off, size uintptr
	// typ is the field's type if it holds pointers, or nil.
	typ reflect.Type
}

// structPlan is how a clone records and copies a struct type whose state
// methods go_stateify generated, as those would, without them: with what
// their code is known to do with each field, so that a struct is copied in
// one pass over its fields rather than through a Sink.Save and a
// Source.Load for each, and its record is a snapshot of the object that
// holds it rather than a record per struct.
type structPlan struct {
	typ  reflect.Type
	tid  uintptr
	size uintptr
	// hooks are the struct's cloneHooksSave and cloneHooksLoad bits, and
	// saveItab and loadItab the itabs of cloneSaveHooks and cloneLoadHooks
	// for a pointer to the struct, of those, with which saveHooksAt and
	// loadHooksAt make the interfaces of a struct of the type from its
	// address.
	hooks              uint32
	saveItab, loadItab unsafe.Pointer
	// nfields is the number of fields of the struct's type information,
	// which the record of its value fields takes slots for.
	nfields int
	// ops is what the clone does with its fields, in their order: the
	// order of StateSave's saves and StateLoad's loads.
	ops []planOp
	// fields are the fields that StateSave saves as they are, by slot, for
	// completePlanned, and zeros those that it does not, for clearPlanned.
	fields []planField
	zeros  []planZero
	// walk is whether recording the struct, or copying it, has more to do
	// than copy its bytes: whether it has hooks, refers to objects, or
	// holds structs that do; adoptPlanned has nothing to do with a struct
	// that does not walk. clears is whether clearPlanned has anything to do
	// with it: whether it or a struct that it holds has zeros or fields
	// that the reflective path records and copies.
	walk, clears bool
	// structs is the number of structs of plans that a struct of the plan
	// is, itself and those that it holds, and bare the number of those of
	// no save hooks, which have no records (see planSaveHooks).
	structs, bare int
}

// saveHooksAt returns the cloneSaveHooks of the struct of p's type at ptr.
//
// Preconditions: p.hooks&cloneHooksSave != 0.
func (p *structPlan) saveHooksAt(ptr unsafe.Pointer) cloneSaveHooks {
	var h cloneSaveHooks
	words := (*[2]unsafe.Pointer)(unsafe.Pointer(&h))
	words[0], words[1] = p.saveItab, ptr
	return h
}

// loadHooksAt returns the cloneLoadHooks of the struct of p's type at ptr.
//
// Preconditions: p.hooks&cloneHooksLoad != 0.
func (p *structPlan) loadHooksAt(ptr unsafe.Pointer) cloneLoadHooks {
	var h cloneLoadHooks
	words := (*[2]unsafe.Pointer)(unsafe.Pointer(&h))
	words[0], words[1] = p.loadItab, ptr
	return h
}

// structPlans holds, by rtypeOf, the plan of each struct type that a clone
// met, or nil if it has none. Types do not change, and their plans are
// shared by all clones.
var structPlans sync.Map

// structPlanOf returns the plan of typ, a struct type, or nil if it has none:
// a clone records and copies the type's structs through their state methods.
func structPlanOf(typ reflect.Type) *structPlan {
	tid := rtypeOf(typ)
	if p, ok := structPlans.Load(tid); ok {
		return p.(*structPlan)
	}
	p := newStructPlan(typ)
	actual, _ := structPlans.LoadOrStore(tid, p)
	return actual.(*structPlan)
}

// newStructPlan returns the plan of typ, or nil: if go_stateify did not
// generate its state methods, or the plan would save other fields than they
// do.
func newStructPlan(typ reflect.Type) *structPlan {
	if typ.Kind() != reflect.Struct {
		return nil
	}
	hooks, fields := cloneHooksOf(typ)
	if hooks&cloneHookGenerated == 0 {
		return nil
	}
	p := &structPlan{
		typ:     typ,
		tid:     rtypeOf(typ),
		size:    typ.Size(),
		hooks:   hooks & (cloneHooksSave | cloneHooksLoad),
		nfields: len(fields),
	}
	ptr := reflect.New(typ)
	if p.hooks&cloneHooksSave != 0 {
		if !ptr.Type().Implements(cloneSaveHooksType) {
			return nil
		}
		h := ptr.Interface().(cloneSaveHooks)
		p.saveItab = (*[2]unsafe.Pointer)(unsafe.Pointer(&h))[0]
	}
	if p.hooks&cloneHooksLoad != 0 {
		if !ptr.Type().Implements(cloneLoadHooksType) {
			return nil
		}
		h := ptr.Interface().(cloneLoadHooks)
		p.loadItab = (*[2]unsafe.Pointer)(unsafe.Pointer(&h))[0]
	}
	var names []string
	p.addFields(typ, 0, &names)
	if len(names) != len(fields) {
		return nil
	}
	for i, name := range names {
		if fields[i] != name {
			return nil
		}
	}
	p.walk = p.hooks != 0
	p.clears = len(p.zeros) != 0
	p.structs = 1
	if p.hooks&cloneHooksSave == 0 {
		p.bare = 1
	}
	for i := range p.ops {
		switch op := &p.ops[i]; op.kind {
		case planBytes, planString, planValue:
		case planStruct:
			p.walk = p.walk || op.plan.walk
			p.clears = p.clears || op.plan.clears
			p.structs += op.n * op.plan.structs
			p.bare += op.n * op.plan.bare
		case planOther:
			p.walk, p.clears = true, true
		default:
			p.walk = true
		}
	}
	return p
}

// holdsPointers reports whether values of typ hold pointers.
func holdsPointers(typ reflect.Type) bool {
	switch typ.Kind() {
	case reflect.Bool, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64, reflect.Complex64, reflect.Complex128:
		return false
	case reflect.Array:
		return typ.Len() != 0 && holdsPointers(typ.Elem())
	case reflect.Struct:
		for i := 0; i < typ.NumField(); i++ {
			if holdsPointers(typ.Field(i).Type) {
				return true
			}
		}
		return false
	}
	return true
}

// addZero adds a field of type typ at off to p's zeros.
func (p *structPlan) addZero(typ reflect.Type, off uintptr) {
	size := typ.Size()
	if size == 0 {
		return
	}
	if !holdsPointers(typ) {
		if n := len(p.zeros); n > 0 && p.zeros[n-1].typ == nil && p.zeros[n-1].off+p.zeros[n-1].size == off {
			// Next to the bytes before: one clear.
			p.zeros[n-1].size += size
			return
		}
		typ = nil
	}
	p.zeros = append(p.zeros, planZero{off: off, size: size, typ: typ})
}

// addFields adds the fields of typ, a struct type at off in p's, to p, and
// the names of those that its type information lists to names, as
// go_stateify's scanFields scans them.
func (p *structPlan) addFields(typ reflect.Type, off uintptr, names *[]string) {
	for i := 0; i < typ.NumField(); i++ {
		f := typ.Field(i)
		if f.Name == "_" {
			p.addZero(f.Type, off+f.Offset)
			continue
		}
		tag := f.Tag.Get("state")
		if f.Type.Kind() == reflect.Struct && f.Type.Name() == "" && tag == "" {
			// The fields of an anonymous struct are the struct's own.
			p.addFields(f.Type, off+f.Offset, names)
			continue
		}
		wait := false
		switch tag {
		case "":
		case "wait":
			wait = true
		default:
			if strings.HasPrefix(tag, ".(") && strings.HasSuffix(tag, ")") {
				// Saved and loaded by StateCloneSave and StateCloneLoad.
				*names = append(*names, f.Name)
			}
			// zerovalue, manual, nosave and ignore fields are not saved.
			p.addZero(f.Type, off+f.Offset)
			continue
		}
		p.fields = append(p.fields, planField{slot: len(*names), off: off + f.Offset, typ: f.Type})
		*names = append(*names, f.Name)
		p.addOp(f.Type, off+f.Offset, wait)
	}
}

// addOp adds what the clone does with a field of type typ at off.
func (p *structPlan) addOp(typ reflect.Type, off uintptr, wait bool) {
	op := planOp{kind: planOther, wait: wait, off: off, size: typ.Size(), n: 1, stride: typ.Size(), typ: typ}
	switch typ.Kind() {
	case reflect.Bool, reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr,
		reflect.Float32, reflect.Float64, reflect.Complex64, reflect.Complex128:
		op.kind = planBytes
	case reflect.String:
		op.kind = planString
	case reflect.Ptr:
		op.kind, op.elem = planPointer, typ.Elem()
	case reflect.Slice:
		op.kind = planSlice
	case reflect.Map:
		op.kind = planMap
	case reflect.Interface:
		op.kind = planInterface
	case reflect.Struct, reflect.Array:
		if plain, pointers := plainValue(typ); plain {
			// Copied whole, as copyPlainStruct and copyValue do.
			op.kind = planBytes
			if pointers {
				op.kind = planValue
			}
		} else if typ.Kind() == reflect.Struct {
			if sp := structPlanOf(typ); sp != nil {
				op.kind, op.plan = planStruct, sp
			}
		} else if typ.Len() == 0 {
			// Nothing to record or copy.
			return
		} else {
			switch elem := typ.Elem(); elem.Kind() {
			case reflect.Ptr:
				// As copyValue copies an array: each element's copy
				// waits for what it points to.
				op.kind, op.elem, op.wait = planPointer, elem.Elem(), true
				op.n, op.stride = typ.Len(), elem.Size()
			case reflect.Struct:
				if sp := structPlanOf(elem); sp != nil {
					op.kind, op.plan = planStruct, sp
					op.n, op.stride = typ.Len(), elem.Size()
				}
			}
		}
	}
	if op.kind == planBytes {
		if op.size == 0 {
			return
		}
		if n := len(p.ops); n > 0 && p.ops[n-1].kind == planBytes && p.ops[n-1].off+p.ops[n-1].size == off {
			// Next to the bytes before: one copy.
			p.ops[n-1].size += op.size
			return
		}
	}
	p.ops = append(p.ops, op)
}

// emptyStructRecord is the record of the value fields of a struct that has
// none.
var emptyStructRecord = &structRecord{}

// recordPlannedObject records object oes, a struct of plan p, or an array of
// n of them if n is not zero, into cl: a snapshot of the object, each struct
// taken once its hooks ran, and the objects that it refers to.
func (cs *cloneState) recordPlannedObject(oes *objectEncodeState, cl *cloneObject, p *structPlan, n int) {
	obj := oes.obj
	cl.snapshot = reflect.New(obj.Type()).Elem()
	cl.plan, cl.planLen = p, int32(n)
	cl.resolvedAt = int32(len(cs.resolved))
	snap := unsafe.Pointer(cl.snapshot.UnsafeAddr())
	if !p.walk {
		// Nothing of it runs hooks or refers to objects.
		cl.snapshot.Set(obj)
	} else {
		cs.recordPlannedStructs(p, n, unsafe.Pointer(obj.UnsafeAddr()), snap)
	}
	if p.clears {
		for i := 0; i < max(n, 1); i++ {
			cs.clearPlanned(p, unsafe.Add(snap, uintptr(i)*p.size))
		}
	}
}

// clearPlanned clears what snap, a struct of plan p in a snapshot, holds of
// the source that its copy does not take: the fields that the struct's
// StateSave method does not save as they are, which a new struct holds as
// zero, and those that the reflective path records at their addresses in
// the source, which load into new, zero values. A copy that adopts the
// snapshot (see adoptPlanned) so finds them as a new struct holds them.
//
// Recording clears them, before any copy runs load hooks: the hooks of a
// struct that the copy makes first may set fields of a struct that it
// adopts later, as a TCP endpoint's loadState counts the endpoint in its
// protocol's restore coordinator, which its protocol does not save; as a
// load leaves them, the copy must not clear them afterward.
func (cs *cloneState) clearPlanned(p *structPlan, snap unsafe.Pointer) {
	for i := range p.zeros {
		z := &p.zeros[i]
		at := unsafe.Add(snap, z.off)
		if z.typ == nil {
			clear(unsafe.Slice((*byte)(at), z.size))
		} else {
			reflect.NewAt(z.typ, at).Elem().SetZero()
		}
	}
	for i := range p.ops {
		switch op := &p.ops[i]; op.kind {
		case planStruct:
			if !op.plan.clears {
				continue
			}
			for j := 0; j < op.n; j++ {
				cs.clearPlanned(op.plan, unsafe.Add(snap, op.off+uintptr(j)*op.stride))
			}
		case planOther:
			if cs.typeInfo(op.typ).structs {
				reflect.NewAt(op.typ, unsafe.Add(snap, op.off)).Elem().SetZero()
			}
		}
	}
}

// recordPlannedStructs records the struct of plan p at live, or the array of
// n of them if n is not zero, into snap, its snapshot, or the struct itself
// if snap is live: one struct after the other, as saving them would, each
// taken once its hooks ran, and the objects that they refer to.
//
// Preconditions: p.walk.
func (cs *cloneState) recordPlannedStructs(p *structPlan, n int, live, snap unsafe.Pointer) {
	for i := 0; i < max(n, 1); i++ {
		off := uintptr(i) * p.size
		l, s := unsafe.Add(live, off), unsafe.Add(snap, off)
		if p.hooks&cloneHooksSave != 0 {
			// StateSave runs them before it saves any field.
			cs.planSaveHooks(p, l)
		}
		if s != l {
			reflect.NewAt(p.typ, s).Elem().Set(reflect.NewAt(p.typ, l).Elem())
		}
		cs.recordPlanned(p, l, s)
	}
}

// recordPlanned records what a struct of plan p, whose hooks ran, refers to,
// and runs the hooks of the structs that it holds, as their StateSave
// methods would. live is the struct in the source, and snap its snapshot in
// the record.
func (cs *cloneState) recordPlanned(p *structPlan, live, snap unsafe.Pointer) {
	for i := range p.ops {
		op := &p.ops[i]
		fsnap := unsafe.Add(snap, op.off)
		switch op.kind {
		case planPointer:
			for j := 0; j < op.n; j++ {
				if ptr := *(*unsafe.Pointer)(unsafe.Add(fsnap, uintptr(j)*op.stride)); ptr != nil {
					cs.resolved = append(cs.resolved, cs.resolve(reflect.NewAt(op.elem, ptr)))
				}
			}
		case planStruct:
			sp := op.plan
			if !sp.walk {
				continue
			}
			for j := 0; j < op.n; j++ {
				o := op.off + uintptr(j)*op.stride
				slive, ssnap := unsafe.Add(live, o), unsafe.Add(snap, o)
				if sp.hooks&cloneHooksSave != 0 && cs.planSaveHooks(sp, slive) && ssnap != slive {
					// What StateSave saves is the struct as its hooks
					// left it.
					reflect.NewAt(sp.typ, ssnap).Elem().Set(reflect.NewAt(sp.typ, slive).Elem())
				}
				cs.recordPlanned(sp, slive, ssnap)
			}
		case planSlice, planMap, planInterface:
			// As cloneRecorder.save records a field that refers to objects
			// and holds no structs: as the snapshot has it.
			cs.visit(reflect.NewAt(op.typ, fsnap).Elem())
		case planOther:
			// As cloneRecorder.save records a field: structs at their
			// addresses in the source, where their records are found, and
			// other values as the snapshot has them.
			ti := cs.typeInfo(op.typ)
			if ti.structs {
				cs.visit(reflect.NewAt(op.typ, unsafe.Add(live, op.off)).Elem())
			} else if ti.refs {
				cs.visit(reflect.NewAt(op.typ, fsnap).Elem())
			}
		}
	}
}

// planSaveHooks runs StateCloneSave of the struct of plan p at live, unless
// its StateSave ran (on the reflective path) or StateCloneSave did, which
// records the struct, and returns whether it ran: a struct's StateSave method
// runs once. The record holds what it saved, the struct's value fields.
func (cs *cloneState) planSaveHooks(p *structPlan, live unsafe.Pointer) bool {
	addr := uintptr(live)
	if cs.lookupStruct(addr, p.tid) != nil {
		return false
	}
	rec := cs.newStructRecord(p.nfields)
	rec.typ, rec.planned = p.tid, true
	rec.next = cs.structs[addr]
	cs.structs[addr] = rec
	cr := cs.pushRecorder()
	cr.rec = rec
	cr.ti = cs.typeInfo(p.typ)
	cr.live = reflect.NewAt(p.typ, live).Elem()
	cr.base = addr
	cr.size = p.size
	cr.snap = nil
	p.saveHooksAt(live).StateCloneSave(Sink{internal: objectEncoder{cr: cr}})
	cs.popRecorder(cr)
	return true
}

// completePlanned completes rec, the record of the struct obj that
// planSaveHooks made, for the reflective path, which loads the struct
// through its StateLoad method: it records the fields that the struct's
// StateSave method saves as they are, which its plan copied.
func (cs *cloneState) completePlanned(rec *structRecord, obj reflect.Value) {
	rec.planned = false
	p := structPlanOf(obj.Type())
	cr := cs.pushRecorder()
	cr.rec = rec
	cr.ti = cs.typeInfo(obj.Type())
	cr.live = obj
	cr.base = obj.UnsafeAddr()
	cr.size = p.size
	cr.snap = nil
	base := unsafe.Pointer(obj.UnsafeAddr())
	for _, f := range p.fields {
		cr.save(f.slot, reflect.NewAt(f.typ, unsafe.Add(base, f.off)).Elem())
	}
	cs.popRecorder(cr)
}

// copyPlannedObject fills the copy of object oes, which cl recorded by plan
// (see recordPlannedObject), or makes the snapshot, if the copy adopted it,
// the copy.
func (r *copyRun) copyPlannedObject(oes *objectEncodeState, cl *cloneObject) {
	snap, live := unsafe.Pointer(cl.snapshot.UnsafeAddr()), unsafe.Pointer(oes.obj.UnsafeAddr())
	ids := r.cs.resolved[cl.resolvedAt:]
	if dst := r.object(oes).base; dst != snap {
		r.copyPlannedStructs(oes, cl.plan, int(cl.planLen), dst, snap, live, &ids)
		return
	}
	n := max(int(cl.planLen), 1)
	r.planned += n * cl.plan.structs
	r.plannedBare += n * cl.plan.bare
	if !cl.plan.walk {
		// The snapshot is what copyPlanned would make of it.
		return
	}
	for i := 0; i < n; i++ {
		off := uintptr(i) * cl.plan.size
		r.adoptPlanned(oes, cl.plan, unsafe.Add(snap, off), unsafe.Add(live, off), &ids)
	}
}

// planTarget returns the ID of the object that ptr, a pointer to elem that
// recordPlanned resolved to object id, points into, and the address in its
// copy that the copy of the pointer points to.
func (r *copyRun) planTarget(id objectID, elem reflect.Type, ptr unsafe.Pointer) (objectID, unsafe.Pointer) {
	if co := &r.objects[id-1]; co.base != nil {
		return id, unsafe.Add(co.base, uintptr(ptr)-co.start)
	}
	// An object that contains it replaced the object afterward, under
	// the ID of another that it contains.
	target, q := r.lookup(reflect.NewAt(elem, ptr))
	return target.id, q
}

// copyPlannedStructs fills dst, a struct of plan p in the copy of object
// oes, or an array of n of them if n is not zero, from snap, as
// recordPlannedStructs recorded it from live, with ids the IDs that its
// pointers resolved to (see cloneState.resolved), which it consumes.
func (r *copyRun) copyPlannedStructs(oes *objectEncodeState, p *structPlan, n int, dst, snap, live unsafe.Pointer, ids *[]objectID) {
	n = max(n, 1)
	r.planned += n * p.structs
	r.plannedBare += n * p.bare
	for i := 0; i < n; i++ {
		off := uintptr(i) * p.size
		r.copyPlanned(oes, p, unsafe.Add(dst, off), unsafe.Add(snap, off), unsafe.Add(live, off), ids)
	}
}

// adoptPlanned makes snap, a struct of plan p in the snapshot of object oes,
// which the copy adopted as its own, what copyPlanned would make of a new
// struct from it: recording cleared the fields that a new struct holds as
// zero (see clearPlanned), and it points the others at the copies of what
// they refer to, in order; then the struct's value fields load and its
// afterLoad runs. live is the struct in the source. ids are as
// copyPlannedStructs's.
func (r *copyRun) adoptPlanned(oes *objectEncodeState, p *structPlan, snap, live unsafe.Pointer, ids *[]objectID) {
	cs := r.cs
	for i := range p.ops {
		op := &p.ops[i]
		fsnap := unsafe.Add(snap, op.off)
		switch op.kind {
		case planBytes, planString, planValue:
			// As copyPlanned copies them.
		case planPointer:
			for j := 0; j < op.n; j++ {
				at := (*unsafe.Pointer)(unsafe.Add(fsnap, uintptr(j)*op.stride))
				if *at == nil {
					continue
				}
				id, q := r.planTarget((*ids)[0], op.elem, *at)
				*ids = (*ids)[1:]
				*at = q
				if op.wait {
					r.wait(oes, cs.objects[id-1], nil)
				}
			}
		case planStruct:
			if !op.plan.walk {
				continue
			}
			for j := 0; j < op.n; j++ {
				o := op.off + uintptr(j)*op.stride
				r.adoptPlanned(oes, op.plan, unsafe.Add(snap, o), unsafe.Add(live, o), ids)
			}
		case planSlice, planMap, planInterface:
			// copyValue reads what it copies before it sets dst, and
			// leaves it as it is if it is nil.
			dst := reflect.NewAt(op.typ, fsnap).Elem()
			r.copyValue(oes, dst, dst, nil, op.wait, nil)
		default:
			// copyValue reads what it copies before it sets dst.
			ti := cs.typeInfo(op.typ)
			dst := reflect.NewAt(op.typ, fsnap).Elem()
			src := dst
			if ti.structs {
				// Recorded at its address in the source (see
				// recordPlanned), it loads into a new, zero value,
				// which recording made it (see clearPlanned).
				src = reflect.NewAt(op.typ, unsafe.Add(live, op.off)).Elem()
			}
			if cs.isZeroPrimitive(src, ti) {
				continue
			}
			r.copyValue(oes, dst, src, ti, op.wait, nil)
		}
	}
	r.loadPlanned(oes, p, snap, live)
}

// copyPlanned fills dst, a struct of plan p in the copy of object oes, from
// snap, the struct's snapshot, as its StateLoad method would load it: fields
// in order, then its value fields and its afterLoad. live is the struct in
// the source, by whose address its records were made. ids are as
// copyPlannedStructs's.
func (r *copyRun) copyPlanned(oes *objectEncodeState, p *structPlan, dst, snap, live unsafe.Pointer, ids *[]objectID) {
	cs := r.cs
	for i := range p.ops {
		op := &p.ops[i]
		fdst, fsnap := unsafe.Add(dst, op.off), unsafe.Add(snap, op.off)
		switch op.kind {
		case planBytes:
			copy(unsafe.Slice((*byte)(fdst), op.size), unsafe.Slice((*byte)(fsnap), op.size))
		case planString:
			*(*string)(fdst) = *(*string)(fsnap)
		case planValue:
			reflect.NewAt(op.typ, fdst).Elem().Set(reflect.NewAt(op.typ, fsnap).Elem())
		case planPointer:
			for j := 0; j < op.n; j++ {
				o := uintptr(j) * op.stride
				ptr := *(*unsafe.Pointer)(unsafe.Add(fsnap, o))
				if ptr == nil {
					continue
				}
				id, q := r.planTarget((*ids)[0], op.elem, ptr)
				*ids = (*ids)[1:]
				*(*unsafe.Pointer)(unsafe.Add(fdst, o)) = q
				if op.wait {
					r.wait(oes, cs.objects[id-1], nil)
				}
			}
		case planStruct:
			for j := 0; j < op.n; j++ {
				o := uintptr(j) * op.stride
				r.copyPlanned(oes, op.plan, unsafe.Add(fdst, o), unsafe.Add(fsnap, o), unsafe.Add(live, op.off+o), ids)
			}
		case planSlice, planMap, planInterface:
			// As cloneLoader.load loads what cloneRecorder.save recorded
			// (see recordPlanned): copyValue leaves nil ones be.
			r.copyValue(oes, reflect.NewAt(op.typ, fdst).Elem(), reflect.NewAt(op.typ, fsnap).Elem(), nil, op.wait, nil)
		default:
			// As cloneLoader.load loads what cloneRecorder.save recorded
			// (see recordPlanned).
			ti := cs.typeInfo(op.typ)
			src := reflect.NewAt(op.typ, fsnap).Elem()
			if ti.structs {
				src = reflect.NewAt(op.typ, unsafe.Add(live, op.off)).Elem()
			}
			if cs.isZeroPrimitive(src, ti) {
				continue
			}
			r.copyValue(oes, reflect.NewAt(op.typ, fdst).Elem(), src, ti, op.wait, nil)
		}
	}
	r.loadPlanned(oes, p, dst, live)
}

// loadPlanned loads the value fields of dst, a struct of plan p in the copy
// of object oes, from the record of live, the struct in the source, and
// registers its afterLoad, as the end of its StateLoad method would.
func (r *copyRun) loadPlanned(oes *objectEncodeState, p *structPlan, dst, live unsafe.Pointer) {
	if p.hooks&cloneHooksLoad == 0 {
		return
	}
	cs := r.cs
	rec := emptyStructRecord
	if p.hooks&cloneHookValues != 0 {
		if rec = cs.lookupStruct(uintptr(live), p.tid); rec == nil {
			Failf("struct %v at %#x was not recorded", p.typ, uintptr(live))
		}
	}
	cl := r.pushLoader()
	cl.oes, cl.rec = oes, rec
	p.loadHooksAt(dst).StateCloneLoad(r.ctx, Source{internal: objectDecoder{cl: cl}})
	r.popLoader(cl)
}
