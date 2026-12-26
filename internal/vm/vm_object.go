package vm

import (
	"slices"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// Class identifies an object's exotic behaviour. Values 0..63 map 1-to-1 to
// heap.Kind so the 1-byte Kind at offset 0 of every engine-heap object header
// IS the object's Class:
//   - ClassObject (0)   -> heap.KindObject (16 B ObjectHeader, or 32 B ExoticHeader if objHasExt)
//   - ClassArray (1)    -> heap.KindArray (32 B ArrayHeader)
//   - ClassFunction (2) -> heap.KindFunction (48 B FunctionHeader)
//   - ClassError (3)..  -> heap.KindExotic..63 (32 B ExoticHeader)
type Class uint8

const (
	ClassObject Class = iota
	ClassArray
	ClassFunction
	ClassError
	ClassArguments
	ClassBooleanWrapper
	ClassNumberWrapper
	ClassStringWrapper
	ClassSymbolWrapper
	ClassBigIntWrapper
	ClassDate
	ClassRegExp
	ClassMap
	ClassSet
	ClassWeakMap
	ClassWeakSet
	ClassIteratorHelper
	ClassIteratorWrap
	ClassWeakRef
	ClassFinalizationRegistry
	ClassPromise
	ClassGenerator
	ClassAsyncGenerator
	ClassArrayBuffer
	ClassDataView
	ClassTypedArray
	ClassProxy
	ClassIterator
	ClassMathObject
	ClassModuleNamespace
	ClassJSONObject
	ClassCursor
)

// propFlags holds a property's attributes.
type propFlags uint8

const (
	propWritable propFlags = 1 << iota
	propEnumerable
	propConfigurable
	propAccessor
	propDeleted
	propPrivate
	propNamespaceExport
	propUninit
)

// propDefault is the attribute set for an ordinary assignment.
const propDefault = propWritable | propEnumerable | propConfigurable

// Object is a 32-bit compressed engine-heap reference to a JS object inside
// Runtime.heap (Kind 0..63). Zero (Object(0)) represents nil/none.
type Object uint32

// accessor is a 32-bit compressed engine-heap reference to a 16-byte
// KindAccessor getter/setter pair inside Runtime.heap.
type accessor uint32

// Property is one own property of an object, as a value.
type Property struct {
	key   Atom
	flags propFlags
	value Value
}

func (p *Property) isAccessor() bool       { return p.flags&propAccessor != 0 }
func (p *Property) getterSetter() accessor { return p.value.accessorPair() }

// propKey is a property's key and attributes kept in a shape.
type propKey struct {
	key   Atom
	flags propFlags
}

func (k propKey) isAccessor() bool { return k.flags&propAccessor != 0 }

// ownProp is an object's own property located at slot i (-1 if absent).
// It is a stack-only return value carrying r so callers can read and write
// through Runtime.heap barriers without changing call sites.
type ownProp struct {
	r *Runtime
	o Object
	i int32
}

func (p ownProp) ok() bool               { return p.i >= 0 }
func (p ownProp) value() Value           { return p.r.objValAt(p.o, int(p.i)) }
func (p ownProp) flags() propFlags       { return p.r.objShape(p.o).keys[p.i].flags }
func (p ownProp) isAccessor() bool       { return p.flags()&propAccessor != 0 }
func (p ownProp) getterSetter() accessor { return p.value().accessorPair() }
func (p ownProp) setValue(v Value)       { p.r.storeProp(p.o, p.i, v) }
func (p ownProp) setFlags(f propFlags)   { p.r.objSetFlagsAt(p.o, p.i, f) }

// objFlags holds per-object booleans stored in ObjectHeader.Aux16 (+2).
type objFlags uint16

const (
	objExtensible objFlags = 1 << iota
	objArrayLengthWritable
	objHasSparseElements
	objMappedArguments
	objHasExt
	objHasData
	objHTMLDDA
	objSharedElems
	objEvalVars
	objImmutableProto
	objProtoMet
	objPolyProto
	objInlineProps
	objGlobalBindings
	objElemsWatched
	objElemRecord
)

// linearScanLimit is the property count below which lookup scans keys linearly.
const linearScanLimit = 8

// maxHoleRun is the longest run of holes an array writes into dense elements.
const maxHoleRun = 1024

// maxBlockRoom is the maximum inline property count allocated beside an object header.
const maxBlockRoom = 78

// blockRoom rounds n up to match legacy shape slack sizing.
func blockRoom(n int) int {
	switch {
	case n <= 14:
		return n
	case n <= 30:
		return (n + 1) &^ 1
	case n <= 46:
		return 30 + (n-30+3)&^3
	}
	return 46 + (n-46+7)&^7
}

// ---------------------------------------------------------------------------
// Object constructors on Runtime.heap
// ---------------------------------------------------------------------------

// newObj returns a bare object with the given prototype and class.
func (r *Runtime) newObj(proto Object, class Class) Object {
	flags := objExtensible
	if class == ClassArray {
		flags |= objArrayLengthWritable
	}
	if class == ClassObject {
		if r.polyable(proto) {
			return r.newPolyObject(proto, 1)
		}
		s := r.rootFor(class, proto)
		sid := r.ensureShapeRecord(s)
		ref, err := r.heap.AllocObjectWithFlags(sid, 0, uint16(flags))
		if err != nil {
			return 0
		}
		return Object(ref)
	}
	return r.newObjExt(proto, class, flags)
}

// newCreated creates an ordinary object with prototype proto (Object.create).
func (r *Runtime) newCreated(proto Object) Object {
	if proto != 0 && !r.polyable(proto) {
		if r.objFlags(proto)&objPolyProto != 0 || (r.objShape(proto) != nil && !r.objShape(proto).unique) {
			r.optimizeAsPrototype(proto)
		}
		if root := r.rootFor(ClassObject, proto); root != nil && root.slack != 0 {
			return r.newShapedLiteral(root, ClassObject, min(int(root.slack), maxSlack))
		}
	}
	return r.newObj(proto, ClassObject)
}

// newObjExt returns an object with side fields (ArrayHeader, FunctionHeader, or ExoticHeader).
func (r *Runtime) newObjExt(proto Object, class Class, flags objFlags) Object {
	s := r.rootFor(class, proto)
	sid := r.ensureShapeRecord(s)
	if class == ClassArray {
		ref, err := r.heap.AllocArrayWithFlags(sid, 0, uint16(flags|objHasExt))
		if err != nil {
			return 0
		}
		return Object(ref)
	}
	if class == ClassFunction {
		ref, err := r.heap.AllocFunction(sid, 0, 0)
		if err != nil {
			return 0
		}
		r.heap.ObjectHeader(ref).Aux16 = uint16(flags | objHasExt | objHasData)
		return Object(ref)
	}
	ref, err := r.heap.AllocExotic(heap.Kind(class), sid, 0, uint16(flags|objHasExt|objHasData))
	if err != nil {
		return 0
	}
	return Object(ref)
}

// newLiteralObject returns an object about to be given n properties.
func (r *Runtime) newLiteralObject(proto Object, class Class, n int) Object {
	return r.newShapedLiteral(r.rootFor(class, proto), class, n)
}

// newShapedLiteral allocates an object of shape s with room for n inline properties.
func (r *Runtime) newShapedLiteral(s *shape, class Class, n int) Object {
	if n <= 0 {
		n = 3
	}
	sid := r.ensureShapeRecord(s)
	if n <= maxBlockRoom && class == ClassObject {
		ref, err := r.heap.AllocObjectWithFlags(sid, uint8(n), uint16(objExtensible|objInlineProps))
		if err != nil {
			return 0
		}
		return Object(ref)
	}
	if class != ClassObject {
		inlineCap := uint8(min(n, maxBlockRoom))
		ref, err := r.heap.AllocExotic(heap.Kind(class), sid, inlineCap, uint16(objExtensible|objHasExt|objHasData|objInlineProps))
		if err != nil {
			return 0
		}
		return Object(ref)
	}
	ref, err := r.heap.AllocObjectWithFlags(sid, 0, uint16(objExtensible))
	if err != nil {
		return 0
	}
	o := Object(ref)
	_ = r.heap.ObjReserveProps(ref, uint32(n))
	if s != nil {
		r.noteApart(o, apartMade)
	}
	return o
}

// newShapedRecord allocates an object of shape s with room for n properties.
func (r *Runtime) newShapedRecord(s *shape, class Class, n, rec int) Object {
	return r.newShapedLiteral(s, class, max(n, 1))
}

func (r *Runtime) newRoomyObject(s *shape, class Class, n int) Object {
	if n > maxBlockRoom && jitApartBreaks(s) {
		n = maxBlockRoom
	}
	return r.newShapedLiteral(s, class, n)
}

func (r *Runtime) newRoomyRecord(s *shape, class Class, n, rec int) Object {
	return r.newRoomyObject(s, class, max(n, 1))
}

// newLiteralPair makes an ordinary object of shape s with its two values inline.
func (r *Runtime) newLiteralPair(s *shape, first, second Value) Object {
	sid := r.ensureShapeRecord(s)
	sc := r.heap.OpenHandleScope()
	r.heap.PinValue(first.HeapValue())
	r.heap.PinValue(second.HeapValue())
	ref, err := r.heap.AllocObjectWithFlags(sid, 2, uint16(objExtensible|objInlineProps))
	r.heap.CloseHandleScope(sc)
	if err != nil {
		return 0
	}
	r.heap.ObjSetValn(ref, 2)
	r.heap.SetInlineProp(ref, 0, first.HeapValue())
	r.heap.SetInlineProp(ref, 1, second.HeapValue())
	return Object(ref)
}

// objectPair is the JSON parser's fast path for a two-property object.
func (p *jsonParser) objectPair(s *shape, mark int) Object {
	vals := p.scratch[mark:]
	if len(vals) != 2 {
		return p.objectOf(s, mark, 0)
	}
	o := p.rt.newLiteralPair(s, vals[0], vals[1])
	clear(vals)
	p.scratch = p.scratch[:mark]
	if verifyShapes {
		p.rt.checkShape(o)
	}
	return o
}

// newErrorObject allocates a ClassError object with inline slots and a Thrown payload.
func (r *Runtime) newErrorObject(proto Object) Object {
	s := r.rootFor(ClassError, proto)
	sid := r.ensureShapeRecord(s)
	ref, err := r.heap.AllocExotic(heap.Kind(ClassError), sid, 3, uint16(objExtensible|objInlineProps|objHasExt|objHasData))
	if err != nil {
		return 0
	}
	o := Object(ref)
	t := &Thrown{rt: r, errorDetails: &errorDetails{}}
	r.objSetData(o, t)
	return o
}

// TracePayload traces the thrown JS value and captured stack trace held by an
// Error's Thrown payload.
func (t *Thrown) TracePayload(v *heap.Visitor) {
	if t != nil {
		v.VisitValue(t.Value.HeapValue())
		if t.errorDetails != nil {
			t.errorDetails.trace.TracePayload(v)
		}
	}
}

// newArrObj returns an array about to be given n elements.
func (r *Runtime) newArrObj(proto Object, n int) Object {
	s := r.rootFor(ClassArray, proto)
	sid := r.ensureShapeRecord(s)
	ref, err := r.heap.AllocArrayWithFlags(sid, 0, uint16(objExtensible|objArrayLengthWritable|objHasExt))
	if err != nil {
		return 0
	}
	o := Object(ref)
	if n > 0 {
		sc := r.heap.OpenHandleScope()
		r.heap.PinValue(Obj(o).HeapValue())
		store, err := r.heap.AllocValueArray(heap.KindValueArray, uint32(n))
		r.heap.CloseHandleScope(sc)
		if err != nil {
			return o
		}
		dst := unsafe.Slice((*Value)(unsafe.Add(r.heap.Ptr(store), heap.ValueArrayHdrSize)), n)
		clear(dst)
		r.heap.ValueArrayHeader(store).InitLen = uint32(n)
		r.heap.ObjSetElems(ref, store)
	}
	return o
}

// newMatchResult returns a match's array with inline room for index/input/groups/indices
// and n dense elements.
func (r *Runtime) newMatchResult(proto Object, n int, indices bool) Object {
	s := r.rootFor(ClassArray, proto)
	sid := r.ensureShapeRecord(s)
	inlineCap := uint8(3)
	if indices {
		inlineCap = 4
	}
	ref, err := r.heap.AllocArrayWithFlags(sid, inlineCap, uint16(objExtensible|objArrayLengthWritable|objInlineProps|objHasExt))
	if err != nil {
		return 0
	}
	o := Object(ref)
	if n > 0 {
		sc := r.heap.OpenHandleScope()
		r.heap.PinValue(Obj(o).HeapValue())
		store, err := r.heap.AllocValueArray(heap.KindValueArray, uint32(n))
		r.heap.CloseHandleScope(sc)
		if err != nil {
			return o
		}
		dst := unsafe.Slice((*Value)(unsafe.Add(r.heap.Ptr(store), heap.ValueArrayHdrSize)), n)
		clear(dst)
		r.heap.ValueArrayHeader(store).InitLen = uint32(n)
		r.heap.ObjSetElems(ref, store)
	}
	return o
}

// newFuncObject creates a callable object on Runtime.heap and returns its funcData.
func (r *Runtime) newFuncObject(proto Object, class Class) (Object, *funcData) {
	s := r.rootFor(class, proto)
	sid := r.ensureShapeRecord(s)
	ref, err := r.heap.AllocFunction(sid, 0, 0)
	if err != nil {
		return 0, &funcData{}
	}
	r.heap.ObjectHeader(ref).Aux16 = uint16(objExtensible | objHasExt | objHasData)
	if r.Realm != nil && r.Realm.recordID != 0 {
		r.heap.FunctionHeader(ref).Realm = r.Realm.recordID
	}
	o := Object(ref)
	fd := &funcData{}
	r.objSetData(o, fd)
	return o, fd
}

// newSlabFuncObject creates a callable object on Runtime.heap.
func (r *Runtime) newSlabFuncObject(proto Object, class Class) (Object, *funcData) {
	return r.newFuncObject(proto, class)
}

// newScriptFuncObject creates a callable object together with its closure,
// upvalues slice, and (for an arrow) its funcExtra packed into a single Go
// allocation while funcData remains a Go-side Extern payload.
type scriptFuncBlock struct {
	fd   funcData
	cl   closure
	caps [4]upvalue
}

type scriptFuncBlockExtra struct {
	fd    funcData
	cl    closure
	extra funcExtra
}

func (r *Runtime) newScriptFuncObjectInParts(proto Object, class Class, fd *funcData, cl *closure, captured []upvalue, extra *funcExtra) (Object, *funcData, *closure, []upvalue, *funcExtra) {
	s := r.rootFor(class, proto)
	sid := r.ensureShapeRecord(s)
	ref, err := r.heap.AllocFunction(sid, 0, 0)
	if err != nil {
		return 0, fd, cl, nil, extra
	}
	r.heap.ObjectHeader(ref).Aux16 = uint16(objExtensible | objHasExt | objHasData)
	if r.Realm != nil && r.Realm.recordID != 0 {
		r.heap.FunctionHeader(ref).Realm = r.Realm.recordID
	}
	o := Object(ref)
	r.objSetData(o, fd)
	return o, fd, cl, captured, extra
}

func (r *Runtime) newScriptFuncObject(proto Object, class Class, upvalues int, arrow bool) (Object, *funcData, *closure, []upvalue, *funcExtra) {
	s := r.rootFor(class, proto)
	sid := r.ensureShapeRecord(s)
	ref, err := r.heap.AllocFunction(sid, 0, 0)
	if err != nil {
		return 0, &funcData{}, &closure{}, nil, nil
	}
	r.heap.ObjectHeader(ref).Aux16 = uint16(objExtensible | objHasExt | objHasData)
	if r.Realm != nil && r.Realm.recordID != 0 {
		r.heap.FunctionHeader(ref).Realm = r.Realm.recordID
	}
	o := Object(ref)
	if !arrow && upvalues <= 4 {
		var blk struct {
			fd   funcData
			cl   closure
			caps [4]upvalue
		}
		r.objSetData(o, &blk.fd)
		var captured []upvalue
		if upvalues > 0 {
			captured = blk.caps[:upvalues]
		}
		return o, &blk.fd, &blk.cl, captured, nil
	}
	if arrow && upvalues <= 4 {
		var blk struct {
			fd    funcData
			cl    closure
			extra funcExtra
			caps  [4]upvalue
		}
		r.objSetData(o, &blk.fd)
		var captured []upvalue
		if upvalues > 0 {
			captured = blk.caps[:upvalues]
		}
		return o, &blk.fd, &blk.cl, captured, &blk.extra
	}
	var blk struct {
		fd    funcData
		cl    closure
		extra funcExtra
	}
	r.objSetData(o, &blk.fd)
	captured := make([]upvalue, upvalues)
	var extra *funcExtra
	if arrow {
		extra = &blk.extra
	}
	return o, &blk.fd, &blk.cl, captured, extra
}

// isArray reports whether v is an Array (or proxy to an Array), throwing on a revoked proxy.
func (r *Runtime) isArray(v Value) (bool, error) {
	if !v.IsObject() {
		return false, nil
	}
	o := v.Object()
	for {
		if r.objClass(o) == ClassArray {
			return true, nil
		}
		p := r.proxyOf(o)
		if p == nil {
			return false, nil
		}
		if p.revoked {
			return false, r.throwTypeError("cannot perform an operation on a revoked proxy")
		}
		o = p.target
	}
}

func (r *Runtime) isArrayUnchecked(o Object) bool {
	for {
		if r.objClass(o) == ClassArray {
			return true
		}
		p := r.proxyOf(o)
		if p == nil {
			return false
		}
		o = p.target
	}
}

// ---------------------------------------------------------------------------
// Own property access
// ---------------------------------------------------------------------------

type propIndex struct {
	slots     slotTable
	recent    [16]recentKey
	indexKeys bool
}

type recentKey struct {
	key Atom
	idx int32
}

func newPropIndex(n int) *propIndex {
	x := &propIndex{}
	x.slots.init(n)
	return x
}

type slotTable struct {
	e       []slotEntry
	n, used int
}

type slotEntry struct {
	key Atom
	idx int32
}

const (
	slotEmpty   = -2
	slotDeleted = -1
)

func (t *slotTable) init(n int) {
	size := 8
	for size < 2*n {
		size *= 2
	}
	t.e = make([]slotEntry, size)
	for i := range t.e {
		t.e[i].idx = slotEmpty
	}
	t.n, t.used = 0, 0
}

func (t *slotTable) home(key Atom) int {
	return int((uint32(key) * slotHomeMul) >> slotHomeShift)
}

const (
	slotHomeMul   = 0x9e3779b1
	slotHomeShift = 7
)

func (t *slotTable) get(key Atom) (int32, bool) {
	mask := len(t.e) - 1
	for i := t.home(key) & mask; ; i = (i + 1) & mask {
		e := &t.e[i]
		if e.idx == slotEmpty {
			return 0, false
		}
		if e.key == key {
			return e.idx, e.idx >= 0
		}
	}
}

func (t *slotTable) set(key Atom, idx int32) {
	if 2*(t.used+1) > len(t.e) {
		t.grow()
	}
	mask := len(t.e) - 1
	for i := t.home(key) & mask; ; i = (i + 1) & mask {
		e := &t.e[i]
		if e.idx == slotEmpty {
			*e = slotEntry{key, idx}
			t.n++
			t.used++
			return
		}
		if e.key == key {
			if e.idx < 0 {
				t.n++
			}
			e.idx = idx
			return
		}
	}
}

func (t *slotTable) del(key Atom) {
	mask := len(t.e) - 1
	for i := t.home(key) & mask; ; i = (i + 1) & mask {
		e := &t.e[i]
		if e.idx == slotEmpty {
			return
		}
		if e.key == key {
			if e.idx >= 0 {
				e.idx = slotDeleted
				t.n--
			}
			return
		}
	}
}

func (t *slotTable) grow() {
	old := t.e
	t.init(t.n + 1)
	for _, e := range old {
		if e.idx >= 0 {
			t.set(e.key, e.idx)
		}
	}
}

func (t *slotTable) all(f func(Atom, int32)) {
	for _, e := range t.e {
		if e.idx >= 0 {
			f(e.key, e.idx)
		}
	}
}

func (x *propIndex) add(key Atom, i int32) {
	x.slots.set(key, i)
	x.recent[key&15] = recentKey{key, i}
	if key.IsIndex() || key == atomElemsSlot {
		x.indexKeys = true
	}
}

func (r *Runtime) noIndexKeys(o Object) bool {
	return r.objFlags(o)&objElemRecord == 0 && r.noTableIndexKeys(o)
}

func (r *Runtime) noTableIndexKeys(o Object) bool {
	if x := r.shapeIndex(o); x != nil {
		return !x.indexKeys
	}
	for _, k := range r.objKeys(o) {
		if k.key.IsIndex() {
			return false
		}
	}
	return true
}

func (r *Runtime) objKeys(o Object) []propKey {
	n := r.objValn(o)
	if n == 0 {
		return nil
	}
	return r.objShape(o).keys[:int(n)]
}

func (r *Runtime) objPropAt(o Object, i int32) Property {
	k := r.objShape(o).keys[i]
	return Property{key: k.key, flags: k.flags, value: r.objValAt(o, int(i))}
}

func (r *Runtime) objSetFlagsAt(o Object, i int32, flags propFlags) {
	r.redefined(o, i)
	s := r.objShape(o)
	if s.keys[i].flags == flags {
		return
	}
	if t := s.reconfigured(i, flags); t != nil {
		r.objSetShape(o, t)
		r.noteApart(o, apartMoved)
		if t.index == nil && int(r.objValn(o)) > linearScanLimit {
			r.objBuildIndex(o)
		}
		if verifyShapes {
			r.checkShape(o)
		}
		return
	}
	r.layoutChanged(o)
	r.objShape(o).keys[i].flags = flags
}

func (r *Runtime) objFindOwn(o Object, key Atom) int32 {
	if x := r.shapeIndex(o); x != nil {
		keys := r.objKeys(o)
		c := &x.recent[key&15]
		if c.key == key {
			if c.idx < 0 || int(c.idx) >= len(keys) {
				return -1
			}
			if k := keys[c.idx]; k.key == key && k.flags&propDeleted == 0 {
				return c.idx
			}
		}
		i, ok := x.slots.get(key)
		if !ok {
			i = -1
		}
		c.key, c.idx = key, i
		if i >= 0 && (int(i) >= len(keys) || keys[i].key != key || keys[i].flags&propDeleted != 0) {
			return -1
		}
		return i
	}
	for i, k := range r.objKeys(o) {
		if k.key == key && k.flags&propDeleted == 0 {
			return int32(i)
		}
	}
	return -1
}

func (r *Runtime) objBuildIndex(o Object) {
	n := int(r.objValn(o))
	x := newPropIndex(n * 2)
	for i, k := range r.objKeys(o) {
		if k.flags&propDeleted == 0 {
			x.add(k.key, int32(i))
		}
	}
	s := r.objShape(o)
	s.index = x
	s.borrowed = false
}

func (r *Runtime) objGetOwn(o Object, key Atom) ownProp {
	return ownProp{r: r, o: o, i: r.objFindOwn(o, key)}
}

func (r *Runtime) objGetOwnVisible(o Object, key Atom) ownProp {
	p := r.objGetOwn(o, key)
	if p.ok() && p.flags()&propPrivate != 0 {
		p.i = -1
	}
	return p
}

func (r *Runtime) reserveProps(o Object, n int) {
	if int(r.objValc(o)) >= n {
		return
	}
	r.reserveTable(o, n)
	if r.objShape(o) != nil {
		r.noteApart(o, apartReserved)
	}
}

func (r *Runtime) reserveTable(o Object, n int) {
	if int(r.objValc(o)) >= n {
		return
	}
	if r.objFlags(o)&objInlineProps != 0 {
		if s := r.objShape(o); s != nil {
			s.noteGrowth(n)
		}
		r.objClearFlags(o, objInlineProps)
	}
	_ = r.heap.ObjReserveProps(heap.Ref(o), uint32(n))
}

func (r *Runtime) objSetOwnRaw(o Object, key Atom, value Value, flags propFlags) {
	if key.IsIndex() && r.recordable(o) && r.setOwnRecord(o, key.Index(), value, flags) {
		return
	}
	if i := r.objFindOwn(o, key); i >= 0 {
		r.objSetFlagsAt(o, i, flags)
		r.storeProp(o, i, value)
		return
	}
	if r.objClass(o) == ClassArray && key.IsIndex() {
		r.objMarkSparse(o)
	}
	r.objAppendProp(o, Property{key: key, flags: flags, value: value})
}

func (r *Runtime) objPrependProps(o Object, ps []Property) {
	if r.objFn(o) == nil {
		panic("prependProps on an object that is no function")
	}
	if len(ps) == 0 {
		return
	}
	sc := r.heap.OpenHandleScope()
	r.heap.PinValue(Obj(o).HeapValue())
	for i := range ps {
		if ps[i].value.IsHeapRef() {
			r.heap.PinValue(ps[i].value.HeapValue())
		}
	}
	for i := len(ps) - 1; i >= 0; i-- {
		r.objInsertProp(o, 0, ps[i])
	}
	r.heap.CloseHandleScope(sc)
}

func (r *Runtime) leaveInlineProps(o Object, more int) {
	n := int(r.objValn(o))
	c := int(r.objValc(o))
	if s := r.objShape(o); s != nil {
		s.noteGrowth(n + more)
	}
	_ = r.heap.ObjReserveProps(heap.Ref(o), uint32(max(2*c+more, n+more)))
	r.objClearFlags(o, objInlineProps)
}

func (r *Runtime) objInsertProp(o Object, at int, p Property) {
	if r.objFn(o) == nil {
		panic("insertProp on an object that is no function")
	}
	if at >= int(r.objValn(o)) {
		r.objAppendProp(o, p)
		return
	}
	r.layoutChanged(o)
	if r.objFlags(o)&objInlineProps != 0 && r.objValn(o) == r.objValc(o) {
		if p.value.IsHeapRef() {
			sc := r.heap.OpenHandleScope()
			r.heap.PinValue(p.value.HeapValue())
			r.leaveInlineProps(o, 1)
			r.heap.CloseHandleScope(sc)
		} else {
			r.leaveInlineProps(o, 1)
		}
	}
	r.objInsertVal(o, at, p.value)
	s := r.objShape(o)
	s.keys = slices.Insert(s.keys[:s.n], at, propKey{p.key, p.flags})
	s.n = int32(r.objValn(o))
	if r.shapeIndex(o) != nil || int(r.objValn(o)) > linearScanLimit {
		r.objBuildIndex(o)
	}
}

func (r *Runtime) objAppendProp(o Object, p Property) {
	if r.objValn(o) == r.objValc(o) {
		if p.value.IsHeapRef() {
			sc := r.heap.OpenHandleScope()
			r.heap.PinValue(p.value.HeapValue())
			r.outgrowProps(o)
			r.heap.CloseHandleScope(sc)
		} else {
			r.outgrowProps(o)
		}
	}
	r.objAppendVal(o, p.value)
	r.shapeAdded(o, propKey{p.key, p.flags})
}

func (r *Runtime) outgrowProps(o Object) {
	if r.objFlags(o)&objInlineProps != 0 {
		r.leaveInlineProps(o, 1)
	} else {
		_ = r.heap.ObjReserveProps(heap.Ref(o), r.objValn(o)+1)
	}
	s := r.objShape(o)
	if s == nil || s.unique || s.loose || s.tree.keyed == o {
		return
	}
	root := s.root()
	limit := root.roomLimit()
	if int(root.slack) >= limit {
		return
	}
	n := int(r.objValn(o)) + 1
	for c := s.firstTransition(); c != nil && n < limit; c = c.firstTransition() {
		n = int(c.n)
	}
	root.growRoom(n)
}

func (r *Runtime) objDeleteOwn(o Object, key Atom) bool {
	i := r.objFindOwn(o, key)
	if i < 0 {
		return true
	}
	if r.objShape(o).keys[i].flags&propConfigurable == 0 {
		return false
	}
	if s := r.objShape(o); !s.unique && !s.loose && s.parent != nil && i == s.n-1 {
		r.objDropLast(o)
		return true
	}
	r.objTombstone(o, i)
	return true
}

func (r *Runtime) objDropLast(o Object) {
	s := r.objShape(o)
	i := s.n - 1
	r.storeProp(o, i, 0)
	r.objSetValn(o, uint32(i))
	r.objSetShape(o, s.parent)
	r.noteApart(o, apartMoved)
	if verifyShapes {
		r.checkShape(o)
	}
}

func (r *Runtime) objTombstone(o Object, i int32) {
	key := r.objShape(o).keys[i].key
	if jitBuilt && r.objFlags(o)&objGlobalBindings != 0 {
		r.globalDeleted(o, i)
	}
	r.layoutChanged(o)
	s := r.objShape(o)
	s.keys[i] = propKey{key: atomEmpty, flags: propDeleted}
	r.storeProp(o, i, 0)
	if x := r.shapeIndex(o); x != nil && !s.borrowed {
		x.slots.del(key)
	}
}

func (r *Runtime) objOwnKeys(o Object, includeSymbols bool, atoms *atomTable) []Atom {
	elems := r.objElems(o)
	keys := make([]Atom, 0, len(elems)+int(r.objValn(o))+2)
	cls := r.objClass(o)

	if cls == ClassTypedArray {
		if t, ok := r.objData(o).(*typedArrayData); ok {
			for i := 0; i < t.count(); i++ {
				keys = append(keys, atoms.indexAtom(uint32(i)))
			}
		}
	}

	if cls == ClassStringWrapper {
		if sb, ok := r.objData(o).(*stringBox); ok && sb != nil {
			for i := 0; i < r.strLen(sb.s); i++ {
				keys = append(keys, atoms.indexAtom(uint32(i)))
			}
		}
	}

	dense := len(keys)
	for i, v := range elems {
		if isHole(v) {
			continue
		}
		keys = append(keys, atoms.indexAtom(uint32(i)))
	}
	if r.objHasRecord(o) {
		for _, i := range r.recIndices(o, nil) {
			keys = append(keys, Atom(atomIndexTag|i))
		}
	}

	var indexKeys []indexedAtom
	for _, p := range r.objKeys(o) {
		if p.flags&propDeleted != 0 {
			continue
		}
		if ix, ok := atoms.arrayIndex(p.key); ok {
			indexKeys = append(indexKeys, indexedAtom{p.key, ix})
		}
	}
	if len(indexKeys) > 0 {
		sortIndexedAtoms(indexKeys)
		el := append([]Atom(nil), keys[dense:]...)
		keys = keys[:dense]
		i := 0
		for _, k := range indexKeys {
			for i < len(el) && el[i].Index() < k.index {
				keys = append(keys, el[i])
				i++
			}
			keys = append(keys, k.atom)
		}
		keys = append(keys, el[i:]...)
	}

	if cls == ClassArray {
		keys = append(keys, atomLength)
	}
	if cls == ClassStringWrapper && !r.objGetOwn(o, atomLength).ok() {
		if _, ok := r.objData(o).(*stringBox); ok {
			keys = append(keys, atomLength)
		}
	}

	if cls == ClassFunction {
		if fd := r.objFn(o); fd != nil && !fd.propsMaterialized {
			if !r.objGetOwn(o, atomLength).ok() {
				keys = append(keys, atomLength)
			}
			if !r.objGetOwn(o, atomName).ok() {
				keys = append(keys, atomName)
			}
		}
	}

	for _, p := range r.objKeys(o) {
		if p.flags&(propDeleted|propPrivate) != 0 {
			continue
		}
		if _, isIndex := atoms.arrayIndex(p.key); isIndex {
			continue
		}
		if atoms.IsSymbol(p.key) {
			continue
		}
		keys = append(keys, p.key)
	}

	if includeSymbols {
		for _, p := range r.objKeys(o) {
			if p.flags&(propDeleted|propPrivate) != 0 || p.key.IsIndex() {
				continue
			}
			if atoms.IsSymbol(p.key) {
				keys = append(keys, p.key)
			}
		}
	}
	return keys
}

type indexedAtom struct {
	atom  Atom
	index uint32
}

func sortIndexedAtoms(a []indexedAtom) {
	sortIndexed[struct{}](a)
}

// ---------------------------------------------------------------------------
// Dense elements
// ---------------------------------------------------------------------------

const elemHole Value = Value(tagHole)

func isHole(v Value) bool { return v == elemHole }

const holeBits = tagHole

func (r *Runtime) objGetElem(o Object, i uint32) (Value, bool) {
	elems := r.objElems(o)
	if uint(i) >= uint(len(elems)) {
		if r.objFlags(o)&objElemRecord != 0 {
			return r.recordGet(o, i)
		}
		return Undefined, false
	}
	v := elems[i]
	if isHole(v) {
		return Undefined, false
	}
	if r.objFlags(o)&objMappedArguments != 0 {
		if u := r.objArgumentBinding(o, i); u != 0 {
			return r.getUpval(u), true
		}
	}
	return v, true
}

func (r *Runtime) objArgumentBinding(o Object, i uint32) upvalue {
	d, _ := r.objData(o).(*argumentsData)
	if d == nil || uint(i) >= uint(len(d.mapped)) {
		return 0
	}
	return d.mapped[i]
}

func (r *Runtime) objUnmapArgument(o Object, i uint32) {
	if r.objFlags(o)&objMappedArguments == 0 {
		return
	}
	if d, _ := r.objData(o).(*argumentsData); d != nil && uint(i) < uint(len(d.mapped)) {
		d.mapped[i] = 0
	}
}

func (r *Runtime) objOwnElems(o Object) {
	if r.objFlags(o)&objSharedElems == 0 {
		return
	}
	if oldStore := r.heap.ObjElemsStore(heap.Ref(o)); oldStore != heap.RefNull {
		hdr := r.heap.ValueArrayHeader(oldStore)
		if hdr.Aux32 < sharedGiveUp {
			hdr.Aux32++
		}
	}
	n := r.heap.ObjElemsLen(heap.Ref(o))
	_, _ = r.heap.OwnArrayElems(heap.Ref(o), n, false)
	r.objClearFlags(o, objSharedElems)
}

func (r *Runtime) objAppendElem(o Object, v Value) {
	n := r.heap.ObjElemsLen(heap.Ref(o))
	sc := r.heap.OpenHandleScope()
	r.heap.PinValue(Obj(o).HeapValue())
	r.heap.PinValue(v.HeapValue())
	store, err := r.heap.ObjEnsureElemsCap(heap.Ref(o), n+1)
	r.heap.CloseHandleScope(sc)
	if err != nil {
		return
	}
	r.heap.ValueArrayHeader(store).InitLen = n + 1
	r.heap.ObjSetElemsLen(heap.Ref(o), n+1)
	r.heap.StoreElem(store, n, v.HeapValue())
}

func (r *Runtime) objSetElem(o Object, i uint32, v Value) bool {
	elems := r.objElems(o)
	if r.objFlags(o)&objMappedArguments != 0 && uint(i) < uint(len(elems)) {
		if u := r.objArgumentBinding(o, i); u != 0 {
			r.storeUpval(u, v)
			r.storeElem(o, i, v)
			return true
		}
	}
	r.objOwnElems(o)
	n := r.heap.ObjElemsLen(heap.Ref(o))
	switch {
	case i < n:
		r.storeElem(o, i, v)
		return true
	case i == n && r.objFlags(o)&objHasSparseElements == 0:
		if r.objFlags(o)&objElemsWatched != 0 {
			r.elemsBroken(o)
		}
		r.objAppendElem(o, v)
		return true
	}

	if uint(i)-uint(n) > maxHoleRun {
		return false
	}
	if r.objFlags(o)&objElemsWatched != 0 {
		r.elemsBroken(o)
	}
	sc := r.heap.OpenHandleScope()
	r.heap.PinValue(Obj(o).HeapValue())
	r.heap.PinValue(v.HeapValue())
	store, err := r.heap.ObjEnsureElemsCap(heap.Ref(o), i+1)
	r.heap.CloseHandleScope(sc)
	if err != nil {
		return false
	}
	for k := n; k < i; k++ {
		*r.heap.ValueArraySlotPtr(store, k) = elemHole.HeapValue()
	}
	r.heap.ObjSetElemsLen(heap.Ref(o), i+1)
	r.heap.StoreElem(store, i, v.HeapValue())
	r.densify(o)
	return true
}

func (r *Runtime) objArrayLen(o Object) uint32 {
	n := r.heap.ObjElemsLen(heap.Ref(o))
	if r.objFlags(o)&objHasSparseElements != 0 {
		if al := r.objArrayLenRaw(o); al > n {
			return al
		}
	}
	return n
}

func (r *Runtime) objMarkSparse(o Object) {
	if r.objFlags(o)&objHasSparseElements == 0 {
		if r.objFlags(o)&objElemsWatched != 0 {
			r.elemsBroken(o)
		}
		if r.objClass(o) == ClassArray {
			r.objSetArrayLenRaw(o, r.heap.ObjElemsLen(heap.Ref(o)))
		}
		r.objAddFlags(o, objHasSparseElements)
	}
}

func (r *Runtime) objNoteArrayIndex(o Object, i uint32) {
	r.objMarkSparse(o)
	if i+1 > r.objArrayLenRaw(o) {
		r.objSetArrayLenRaw(o, i+1)
	}
}

func (r *Runtime) objSetArrayLen(o Object, n uint32) {
	cur := r.heap.ObjElemsLen(heap.Ref(o))
	if r.objFlags(o)&objSharedElems != 0 {
		truncate := n < cur
		_, _ = r.heap.OwnArrayElems(heap.Ref(o), n, truncate)
		r.objClearFlags(o, objSharedElems)
		cur = r.heap.ObjElemsLen(heap.Ref(o))
	}
	switch {
	case n < cur:
		r.heap.ObjSetElemsLen(heap.Ref(o), n)
		if r.objFlags(o)&objHasSparseElements != 0 {
			r.objSetArrayLenRaw(o, n)
		}
	case n > cur:
		if r.objFlags(o)&objElemsWatched != 0 {
			r.elemsBroken(o)
		}
		if holes := uint(n) - uint(cur); r.objFlags(o)&objHasSparseElements == 0 && holes <= max(maxHoleRun, uint(cur)) {
			store, err := r.heap.ObjEnsureElemsCap(heap.Ref(o), n)
			if err == nil {
				for i := cur; i < n; i++ {
					*r.heap.ValueArraySlotPtr(store, i) = elemHole.HeapValue()
				}
				r.heap.ObjSetElemsLen(heap.Ref(o), n)
			}
		} else {
			r.objMarkSparse(o)
			r.objSetArrayLenRaw(o, n)
		}
	default:
		if r.objFlags(o)&objHasSparseElements != 0 {
			r.objSetArrayLenRaw(o, n)
		}
	}
	if r.objFlags(o)&objHasSparseElements != 0 {
		for i, p := range r.objKeys(o) {
			if key := p.key; p.flags&propDeleted == 0 && key.IsIndex() && key.Index() >= n {
				r.objTombstone(o, int32(i))
			}
		}
	}
}

// ---------------------------------------------------------------------------
// Function objects
// ---------------------------------------------------------------------------

// funcData holds the internal slots that make an object callable.
type funcData struct {
	native            NativeFunc
	closure           *closure
	name              string
	realm             *Realm
	cls               *funcClass
	ctorRoot          *shape
	length            int32
	ctorKind          ctorKind
	propsMaterialized bool
	protoPending      bool
	mathOp            uint8
	elemOp            uint8
	iterNext          uint8
	arrow             bool
	bound             bool
	planned           bool
	callerMade        bool
	callOp            uint8
	extra             *funcExtra
	regCall           *regCode
}

// TracePayload traces every engine-heap reference and record owned by fd.
func (fd *funcData) TracePayload(v *heap.Visitor) {
	if fd == nil {
		return
	}
	traceClosure(fd.closure, v)
	if fd.realm != nil && fd.realm.recordID != 0 {
		v.VisitRecord(heap.RecordRealm, fd.realm.recordID)
	}
	if fd.ctorRoot != nil && fd.ctorRoot.recordID != 0 {
		v.VisitRecord(heap.RecordShape, fd.ctorRoot.recordID)
	}
	if c := fd.cls; c != nil {
		if c.home != 0 {
			v.VisitRef(heap.Ref(c.home))
		}
		if c.superCtor != 0 {
			v.VisitRef(heap.Ref(c.superCtor))
		}
		if c.fieldInit != 0 {
			v.VisitRef(heap.Ref(c.fieldInit))
		}
	}
	if x := fd.extra; x != nil {
		v.VisitValue(x.lexThis.HeapValue())
		if x.lexThisRef != nil {
			v.VisitValue(x.lexThisRef.value.HeapValue())
		}
		if r := x.rare; r != nil {
			if r.lexEvalVars != 0 {
				v.VisitRef(heap.Ref(r.lexEvalVars))
			}
			for _, o := range r.lexWith {
				if o != 0 {
					v.VisitRef(heap.Ref(o))
				}
			}
			v.VisitValue(r.lexNewTarget.HeapValue())
			if r.boundTarget != 0 {
				v.VisitRef(heap.Ref(r.boundTarget))
			}
			v.VisitValue(r.boundThis.HeapValue())
			for _, a := range r.boundArgs {
				v.VisitValue(a.HeapValue())
			}
			for _, c := range r.captures {
				v.VisitValue(c.HeapValue())
			}
		}
	}
}

type funcClass struct {
	home      Object
	superCtor Object
	fieldInit Object
}

func (fd *funcData) homeObject() Object {
	if c := fd.cls; c != nil {
		return c.home
	}
	return 0
}

func (fd *funcData) ctorShape() *shape { return fd.ctorRoot }

func (fd *funcData) superCtor() Object {
	if c := fd.cls; c != nil {
		return c.superCtor
	}
	return 0
}

func (fd *funcData) fieldInit() Object {
	if c := fd.cls; c != nil {
		return c.fieldInit
	}
	return 0
}

func (fd *funcData) classPart() *funcClass {
	switch {
	case fd.cls == nil:
		fd.cls = &funcClass{}
	case fd.arrow:
		c := *fd.cls
		fd.cls = &c
	}
	return fd.cls
}

func (fd *funcData) setHomeObject(o Object) {
	if o != 0 || fd.cls != nil {
		fd.classPart().home = o
	}
}

func (fd *funcData) setCtorShape(s *shape) { fd.ctorRoot = s }

func (fd *funcData) setSuperCtor(o Object) {
	if o != 0 || fd.cls != nil {
		fd.classPart().superCtor = o
	}
}

func (fd *funcData) setFieldInit(o Object) {
	if o != 0 || fd.cls != nil {
		fd.classPart().fieldInit = o
	}
}

type funcExtra struct {
	lexThis    Value
	lexThisRef *thisBinding
	rare       *funcRare
}

func (e *funcExtra) newTarget() Value {
	if r := e.rare; r != nil {
		return r.lexNewTarget
	}
	return Undefined
}

func (e *funcExtra) setNewTarget(v Value) {
	if v.IsUndefined() && e.rare == nil {
		return
	}
	if e.rare == nil {
		e.rare = &funcRare{}
	}
	e.rare.lexNewTarget = v
}

type funcRare struct {
	lexEvalVars  Object
	lexWith      []Object
	lexNewTarget Value
	boundTarget  Object
	boundThis    Value
	boundArgs    []Value
	captures     []Value
}

func (fd *funcData) capture(i int) Value {
	return fd.extra.rare.captures[i]
}

func (x *funcExtra) with() []Object {
	if x == nil || x.rare == nil {
		return nil
	}
	return x.rare.lexWith
}

func (x *funcExtra) evalVars() Object {
	if x == nil || x.rare == nil {
		return 0
	}
	return x.rare.lexEvalVars
}

//go:noinline
func (f *frame) captureScopes() *funcRare {
	if len(f.withScopes) == 0 && f.evalVars == 0 {
		return nil
	}
	if len(f.withScopes) == 1 && &f.withScopes[0] == &f.scope[0] {
		f.withScopes = []Object{f.scope[0]}
		f.scope[0] = 0
	}
	return &funcRare{lexWith: f.withScopes, lexEvalVars: f.evalVars}
}

type boundExtra struct {
	funcExtra
	r funcRare
}

type ctorKind uint8

const (
	ctorNone ctorKind = iota
	ctorBase
	ctorDerived
)

// NativeFunc is a function implemented in Go.
type NativeFunc func(rt *Runtime, this Value, args []Value) (Value, error)
