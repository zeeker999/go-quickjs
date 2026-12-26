package vm

import (
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// Runtime-scoped operations for engine-heap-backed VM values (Symbol, BigInt,
// Accessor, Cell/upvalue, Object, and Value predicates that dereference
// engine-heap objects).

// --- Symbol operations ---

func (r *Runtime) newSymbol(desc string, has bool) Symbol {
	var descRef heap.Ref
	var flags uint16
	if has {
		flags |= heap.SymFlagHasDesc
		if desc != "" {
			descRef = heap.Ref(r.newString(desc))
		}
	}
	ref, err := r.heap.AllocSymbolDesc(descRef, flags, 0)
	if err != nil {
		return 0
	}
	return Symbol(ref)
}

func (r *Runtime) symbolDesc(s Symbol) string {
	if s == 0 {
		return ""
	}
	hdr := r.heap.SymbolHeader(heap.Ref(s))
	if hdr.Desc == heap.RefNull {
		return ""
	}
	return r.strGo(String(hdr.Desc))
}

func (r *Runtime) symbolHasDesc(s Symbol) bool {
	if s == 0 {
		return false
	}
	return r.heap.SymbolHeader(heap.Ref(s)).Aux16&heap.SymFlagHasDesc != 0
}

func (r *Runtime) symbolRegistered(s Symbol) bool {
	if s == 0 {
		return false
	}
	return r.heap.SymbolHeader(heap.Ref(s)).Aux16&heap.SymFlagRegistered != 0
}

func (r *Runtime) symbolSetRegistered(s Symbol) {
	if s == 0 {
		return
	}
	r.heap.SymbolHeader(heap.Ref(s)).Aux16 |= heap.SymFlagRegistered
}

func (r *Runtime) symbolAtom(s Symbol) Atom {
	if s == 0 {
		return 0
	}
	return Atom(r.heap.SymbolHeader(heap.Ref(s)).Atom)
}

func (r *Runtime) symbolSetAtom(s Symbol, a Atom) {
	if s == 0 {
		return
	}
	r.heap.SymbolHeader(heap.Ref(s)).Atom = uint32(a)
}

func (r *Runtime) symbolString(s Symbol) string {
	return "Symbol(" + r.symbolDesc(s) + ")"
}

// SymbolString formats s as Symbol.prototype.toString does.
func (r *Runtime) SymbolString(s Symbol) string { return r.symbolString(s) }

// --- Accessor operations ---

func (r *Runtime) newAccessor(getter, setter Object) Value {
	ref, err := r.heap.AllocAccessor(heap.Ref(getter), heap.Ref(setter))
	if err != nil {
		return Undefined
	}
	return accessorValue(accessor(ref))
}

func (r *Runtime) accessorOf(v Value) (getter, setter Object, ok bool) {
	a := v.accessorPair()
	if a == 0 {
		return 0, 0, false
	}
	hdr := r.heap.AccessorHeader(heap.Ref(a))
	return Object(hdr.Getter), Object(hdr.Setter), true
}

func (r *Runtime) accessorGetter(a accessor) Object {
	if a == 0 {
		return 0
	}
	return Object(r.heap.AccessorHeader(heap.Ref(a)).Getter)
}

func (r *Runtime) accessorSetter(a accessor) Object {
	if a == 0 {
		return 0
	}
	return Object(r.heap.AccessorHeader(heap.Ref(a)).Setter)
}

func (r *Runtime) accessorSetGetter(a accessor, g Object) {
	hdr := r.heap.AccessorHeader(heap.Ref(a))
	r.heap.StoreRef(heap.Ref(a), &hdr.Getter, heap.Ref(g))
}

func (r *Runtime) accessorSetSetter(a accessor, s Object) {
	hdr := r.heap.AccessorHeader(heap.Ref(a))
	r.heap.StoreRef(heap.Ref(a), &hdr.Setter, heap.Ref(s))
}

// --- Upvalue / Cell operations ---

func (r *Runtime) newOpenUpval(slotIdx int) upvalue {
	ref, err := r.heap.AllocOpenCell(r.heapStack.SlotRef(uint32(slotIdx)))
	if err != nil {
		return 0
	}
	return upvalue(ref)
}

func (r *Runtime) newClosedUpval(v Value) upvalue {
	ref, err := r.heap.AllocCell(v.HeapValue())
	if err != nil {
		return 0
	}
	return upvalue(ref)
}

func (r *Runtime) getUpval(u upvalue) Value {
	return Value(r.heap.ReadCell(heap.Ref(u)))
}

func (r *Runtime) upvalIsOpen(u upvalue) bool {
	return u != 0 && r.heap.CellHeader(heap.Ref(u)).Aux16&heap.CellOpen != 0
}

func (r *Runtime) upvalSlotRef(u upvalue) heap.Ref {
	return heap.Ref(r.heap.CellHeader(heap.Ref(u)).Aux32)
}

func (r *Runtime) upvalPointsToSlot(u upvalue, slotIdx int) bool {
	ch := r.heap.CellHeader(heap.Ref(u))
	return ch.Aux16&heap.CellOpen != 0 && heap.Ref(ch.Aux32) == r.heapStack.SlotRef(uint32(slotIdx))
}

func (r *Runtime) upvalSlotPtr(u upvalue) *Value {
	if u == 0 {
		return nil
	}
	ch := r.heap.CellHeader(heap.Ref(u))
	if ch.Aux16&heap.CellOpen != 0 {
		return (*Value)(r.heap.Ptr(heap.Ref(ch.Aux32)))
	}
	return (*Value)(unsafe.Pointer(&ch.Value))
}

func (r *Runtime) stackSlotIndex(p *Value) (int, bool) {
	if r.heapStack == nil || p == nil {
		return 0, false
	}
	base := uintptr(r.heapStack.BasePtr())
	addr := uintptr(unsafe.Pointer(p))
	capBytes := uintptr(r.heapStack.Cap()) * heap.ValueSize
	if addr >= base && addr < base+capBytes {
		return int((addr - base) / heap.ValueSize), true
	}
	return 0, false
}

// --- Value heap-inspecting operations ---

// StrictEquals reports whether a === b in r (nil-safe for primitive values).
func (r *Runtime) StrictEquals(a, b Value) bool {
	if a.IsString() && b.IsString() {
		return r.strEquals(a.stringUnsafe(), b.stringUnsafe())
	}
	if a.isHeapBig() && b.isHeapBig() {
		return r.bigIntCmp(a.heapBigInt(), b.heapBigInt()) == 0
	}
	return a.StrictEquals(b)
}

// SameValueZero reports whether SameValueZero(a, b) holds in r.
func (r *Runtime) SameValueZero(a, b Value) bool {
	if a.IsString() && b.IsString() {
		return r.strEquals(a.stringUnsafe(), b.stringUnsafe())
	}
	if a.isHeapBig() && b.isHeapBig() {
		return r.bigIntCmp(a.heapBigInt(), b.heapBigInt()) == 0
	}
	return a.SameValueZero(b)
}

// SameValue reports whether Object.is(a, b) holds in r.
func (r *Runtime) SameValue(a, b Value) bool {
	if a.IsString() && b.IsString() {
		return r.strEquals(a.stringUnsafe(), b.stringUnsafe())
	}
	if a.isHeapBig() && b.isHeapBig() {
		return r.bigIntCmp(a.heapBigInt(), b.heapBigInt()) == 0
	}
	return a.SameValue(b)
}

// Truthy reports ToBoolean(v) in r (nil-safe for primitive values).
func (r *Runtime) Truthy(v Value) bool {
	if v.IsObject() {
		if r == nil || r.heap == nil || r.heapClosed {
			return true
		}
		return r.objFlags(v.object())&objHTMLDDA == 0
	}
	return v.Truthy()
}

// TypeOf returns the typeof string of v in r.
func (r *Runtime) TypeOf(v Value) string {
	if v.IsObject() {
		if r == nil || r.heap == nil || r.heapClosed {
			return "object"
		}
		o := v.object()
		if r.objFlags(o)&objHTMLDDA != 0 {
			return "undefined"
		}
		if r.objIsCallable(o) {
			return "function"
		}
		return "object"
	}
	return v.TypeOf()
}

// ValueBigIntText formats a BigInt Value in decimal for external hosts.
func (r *Runtime) ValueBigIntText(v Value) string { return r.bigValText(v, 10) }

// --- BigInt operations ---

func (r *Runtime) valueBigInt(v Value) BigInt {
	if v.isShortBig() {
		return r.newBigInt(v.int64Big())
	}
	if v.isHeapBig() {
		return v.heapBigInt()
	}
	return 0
}

func (r *Runtime) bigVal(b BigInt) Value {
	if b == 0 {
		return shortBigConst(0)
	}
	neg, w := r.bigIntParts(b)
	return r.bigOf(neg, w)
}

// --- Object operations backed directly on r.heap ---

func (r *Runtime) objClass(o Object) Class {
	if o == 0 {
		return ClassObject
	}
	return Class(r.heap.Header(heap.Ref(o)).Kind)
}

func (r *Runtime) objFlags(o Object) objFlags {
	if o == 0 {
		return 0
	}
	return objFlags(r.heap.ObjectHeader(heap.Ref(o)).Aux16)
}

func (r *Runtime) objAddFlags(o Object, f objFlags) {
	r.heap.ObjectHeader(heap.Ref(o)).Aux16 |= uint16(f)
}

func (r *Runtime) objClearFlags(o Object, f objFlags) {
	r.heap.ObjectHeader(heap.Ref(o)).Aux16 &^= uint16(f)
}

func (r *Runtime) objShape(o Object) *shape {
	if o == 0 {
		return nil
	}
	id := r.heap.ObjectHeader(heap.Ref(o)).Aux32
	if id == 0 {
		return nil
	}
	return r.shapeByID(id)
}

func (r *Runtime) objSetShape(o Object, s *shape) {
	var id uint32
	if s != nil {
		id = r.ensureShapeRecord(s)
	}
	r.heap.ObjectHeader(heap.Ref(o)).Aux32 = id
}

func (r *Runtime) objValn(o Object) uint32 {
	if o == 0 || o == absentHolder {
		return 0
	}
	return r.heap.ObjValsLen(heap.Ref(o))
}

func (r *Runtime) objValc(o Object) uint32 {
	if o == 0 || o == absentHolder {
		return 0
	}
	return r.heap.ObjValsCap(heap.Ref(o))
}

func (r *Runtime) objVals(o Object) []Value {
	if o == 0 || o == absentHolder {
		return nil
	}
	hs := r.heap.ObjValsSlice(heap.Ref(o))
	if len(hs) == 0 && cap(hs) == 0 {
		return nil
	}
	return unsafe.Slice((*Value)(unsafe.Pointer(unsafe.SliceData(hs))), cap(hs))[:len(hs)]
}

func (r *Runtime) objValAt(o Object, i int) Value {
	if o == absentHolder {
		return Undefined
	}
	oh := r.heap.ObjectHeader(heap.Ref(o))
	return *(*Value)(unsafe.Add(r.heap.Ptr(oh.Vals), uintptr(i)*heap.ValueSize))
}

func (r *Runtime) objSetValn(o Object, n uint32) {
	r.heap.ObjSetValn(heap.Ref(o), n)
}

func (r *Runtime) objAppendVal(o Object, v Value) {
	_, _ = r.heap.ObjAppendProp(heap.Ref(o), v.HeapValue())
}

func (r *Runtime) objInsertVal(o Object, pos int, v Value) {
	_ = r.heap.ObjInsertProp(heap.Ref(o), uint32(pos), v.HeapValue())
}

func (r *Runtime) objReserveProps(o Object, needCap int) {
	r.reserveProps(o, needCap)
}

func (r *Runtime) objElems(o Object) []Value {
	if o == 0 || r.objFlags(o)&objHasExt == 0 {
		return nil
	}
	hs := r.heap.ObjElemsSlice(heap.Ref(o))
	if len(hs) == 0 && cap(hs) == 0 {
		return nil
	}
	return unsafe.Slice((*Value)(unsafe.Pointer(unsafe.SliceData(hs))), cap(hs))[:len(hs)]
}

func (r *Runtime) objSetElemsSlice(o Object, vals []Value) {
	if len(vals) == 0 {
		r.heap.ObjSetElems(heap.Ref(o), heap.RefNull)
		r.objClearFlags(o, objSharedElems)
		return
	}
	store, err := r.heap.AllocValueArray(heap.KindValueArray, uint32(len(vals)))
	if err != nil {
		return
	}
	dst := unsafe.Slice((*Value)(unsafe.Add(r.heap.Ptr(store), heap.ValueArrayHdrSize)), len(vals))
	copy(dst, vals)
	r.heap.ValueArrayHeader(store).InitLen = uint32(len(vals))
	r.heap.ObjSetElems(heap.Ref(o), store)
	r.objClearFlags(o, objSharedElems)
}

func (r *Runtime) objData(o Object) any {
	if o == 0 || r.objFlags(o)&objHasData == 0 {
		return nil
	}
	return r.heap.ObjGetExtern(heap.Ref(o))
}

func (r *Runtime) objSetData(o Object, d any) {
	if r.objFlags(o)&objHasData == 0 {
		panic("vm: internal slots given an object with no room for them")
	}
	switch p := d.(type) {
	case *jsMap:
		p.owner = o
	case *promiseData:
		p.owner = o
	case *iterHelperData:
		p.owner = o
	case *fromAsyncState:
		p.owner = o
	case *disposableStackData:
		p.owner = o
	}
	_, _ = r.heap.ObjSetExtern(heap.Ref(o), d, 0, heap.ExternGoHeap, 0, nil)
}

func (r *Runtime) objSetDataSized(o Object, d any, extBytes uint64, kind heap.ExternKind, dedupKey uintptr, onFree func(any)) error {
	if r.objFlags(o)&objHasData == 0 {
		panic("vm: internal slots given an object with no room for them")
	}
	_, err := r.heap.ObjSetExtern(heap.Ref(o), d, extBytes, kind, dedupKey, onFree)
	return err
}

func (r *Runtime) objFn(o Object) *funcData {
	if o == 0 {
		return nil
	}
	fd, _ := r.heap.ObjGetFuncExtern(heap.Ref(o)).(*funcData)
	return fd
}

func (r *Runtime) objRegExpData(o Object) *regexpData {
	if o == 0 {
		return nil
	}
	d, _ := r.heap.ObjGetExoticKindExtern(heap.Ref(o), heap.Kind(ClassRegExp)).(*regexpData)
	return d
}

func (r *Runtime) objIsCallable(o Object) bool {
	if o == 0 {
		return false
	}
	switch r.objClass(o) {
	case ClassFunction:
		return true
	case ClassProxy:
		p, ok := r.objData(o).(*proxyData)
		return ok && p.callable
	}
	return false
}

func (r *Runtime) objIsArray(o Object) bool {
	return o != 0 && r.objClass(o) == ClassArray
}

func (r *Runtime) objIsExtensible(o Object) bool {
	return o != 0 && r.objFlags(o)&objExtensible != 0
}

func (r *Runtime) objHasRecord(o Object) bool {
	return o != 0 && r.objFlags(o)&objElemRecord != 0
}

func (r *Runtime) objNoIndexKeys(o Object) bool {
	return r.noIndexKeys(o)
}

func (r *Runtime) objUndrop(o Object) {
	r.undrop(o)
}

func (r *Runtime) objCacheShape(o Object) *shape {
	return r.cacheShape(o)
}

func (r *Runtime) MarkHTMLDDA(o Object) {
	if o != 0 {
		r.objAddFlags(o, objHTMLDDA)
	}
}

func (r *Runtime) ObjProto(o Object) Object {
	return r.objProto(o)
}

// ObjClass returns the Class of engine-heap object o.
func (r *Runtime) ObjClass(o Object) Class {
	return r.objClass(o)
}

func (r *Runtime) ArrayElements(o Object) []Value {
	return r.objElems(o)
}

func (r *Runtime) IsCallable(v Value) bool {
	return v.IsObject() && r.objIsCallable(v.object())
}

func (r *Runtime) isCallable(v Value) bool {
	return v.IsObject() && r.objIsCallable(v.object())
}

func (r *Runtime) IsArray(v Value) bool {
	return v.IsObject() && r.objIsArray(v.object())
}

func (r *Runtime) objArrayLenRaw(o Object) uint32 {
	return r.heap.ArrayHeader(heap.Ref(o)).ArrayLen
}

func (r *Runtime) objSetArrayLenRaw(o Object, n uint32) {
	r.heap.ArrayHeader(heap.Ref(o)).ArrayLen = n
}

func (r *Runtime) objDensifyAt(o Object) uint32 {
	return r.heap.ArrayHeader(heap.Ref(o)).DensifyAt
}

func (r *Runtime) objSetDensifyAt(o Object, n uint32) {
	r.heap.ArrayHeader(heap.Ref(o)).DensifyAt = n
}

// templateOf returns the *closure template for a template Value constant.
func (r *Runtime) templateOf(v Value) *closure {
	id := v.templateID()
	if id == 0 {
		return nil
	}
	return r.templateClosureByID(id)
}

// newTemplateValue registers template closure cl in r.templateTable and
// returns its 8-byte RecordTemplate Value.
func (r *Runtime) newTemplateValue(cl *closure) Value {
	id := r.registerTemplateClosure(cl)
	return templateValueID(id)
}

func (r *Runtime) newRegisteredSymbol(desc string) Symbol {
	s := r.newSymbol(desc, true)
	r.symbolSetRegistered(s)
	return s
}

func (r *Runtime) newOpenUpvalPtr(slot *Value) upvalue {
	lo := uintptr(unsafe.Pointer(&r.stack[0]))
	idx := int((uintptr(unsafe.Pointer(slot)) - lo) / unsafe.Sizeof(Value(0)))
	return r.newOpenUpval(idx)
}

func (r *Runtime) upvalRead(u upvalue) Value {
	return r.getUpval(u)
}

func (r *Runtime) objSetElems(o Object, elems []Value) {
	if len(elems) == 0 {
		r.heap.ObjSetElems(heap.Ref(o), heap.RefNull)
		r.objClearFlags(o, objSharedElems)
		return
	}
	sc := r.heap.OpenHandleScope()
	r.heap.PinValue(Obj(o).HeapValue())
	for _, v := range elems {
		r.heap.PinValue(v.HeapValue())
	}
	store, err := r.heap.AllocValueArray(heap.KindValueArray, uint32(len(elems)))
	r.heap.CloseHandleScope(sc)
	if err != nil {
		return
	}
	r.heap.ObjSetElems(heap.Ref(o), store)
	r.heap.ObjSetElemsLen(heap.Ref(o), uint32(len(elems)))
	for i, v := range elems {
		r.storeElem(o, uint32(i), v)
	}
	r.objClearFlags(o, objSharedElems)
}

func (r *Runtime) objSetElemsLen(o Object, n int) {
	if store := r.heap.ObjElemsStore(heap.Ref(o)); store != heap.RefNull && r.heap.ValueArrayHeader(store).IsShared() {
		if n == 0 {
			r.heap.ObjSetElems(heap.Ref(o), heap.RefNull)
			r.objClearFlags(o, objSharedElems)
			return
		}
		_, _ = r.heap.OwnArrayElems(heap.Ref(o), uint32(n), true)
		r.objClearFlags(o, objSharedElems)
	}
	r.heap.ObjSetElemsLen(heap.Ref(o), uint32(n))
}

func (r *Runtime) objEnsureElemsCap(o Object, capNeeded int) {
	if store := r.heap.ObjElemsStore(heap.Ref(o)); store != heap.RefNull && r.heap.ValueArrayHeader(store).IsShared() {
		r.objOwnElems(o)
	}
	_, _ = r.heap.ObjEnsureElemsCap(heap.Ref(o), uint32(capNeeded))
}

func (r *Runtime) objShapeIndex(o Object) *propIndex {
	if s := r.objShape(o); s != nil {
		return s.index
	}
	return nil
}

func (r *Runtime) objLayoutProto(o Object) Object {
	if s := r.objShape(o); s != nil {
		return s.proto
	}
	return 0
}

func (r *Runtime) objNoTableIndexKeys(o Object) bool {
	return r.noIndexKeys(o)
}

func (r *Runtime) objRecWord(o Object) (uint64, []Value, bool) {
	ref, idx := r.recordRefOf(o)
	if idx < 0 || !r.isRecordWordRef(ref) {
		return 0, nil, false
	}
	return r.heap.RecordWordHeader(ref).Mask, r.recordWordVals(ref), true
}

func (r *Runtime) objOrdElems(o Object) *ordElems {
	ref, idx := r.recordRefOf(o)
	if idx < 0 || ref == heap.RefNull || r.isRecordWordRef(ref) {
		return nil
	}
	return r.ordElemsOfRef(ref)
}

func (r *Runtime) objRecHas(o Object, i uint32) bool {
	return r.recHas(o, i)
}

func (r *Runtime) objArrayLength(o Object) uint32 {
	return r.objArrayLen(o)
}

func (r *Runtime) objAppendTransition(o Object, v Value, next *shape) {
	r.appendTransition(o, v, next)
}

func (r *Runtime) objLayoutChanged(o Object) {
	r.layoutChanged(o)
}

func (r *Runtime) objNoteApart(o Object, why apartWhy) {
	r.noteApart(o, why)
}

func (r *Runtime) objWritten(o Object, i int32, v Value) {
	r.written(o, i, v)
}
