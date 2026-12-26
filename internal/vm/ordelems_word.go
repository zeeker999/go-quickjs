package vm

import (
	"math"
	"math/bits"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// Indexed-key records for ordinary objects backed by Runtime.heap's
// KindRecordWord (for indices < 63) and KindExotic(*ordElems) (past 63),
// stored under the private atomElemsSlot property as an 8-byte
// TagElemsRecordSlot Value (zero Go pointers in Value).

const recordWordLimit = 63
const recordWordRoom = recordWordLimit

func wordRank(bits64 uint64, i uint32) int {
	return bits.OnesCount64(bits64 & (1<<i - 1))
}

func (r *Runtime) isRecordWordRef(ref heap.Ref) bool {
	return ref != heap.RefNull && r.heap.Header(ref).Kind == heap.KindRecordWord
}

func (r *Runtime) ordElemsOfRef(ref heap.Ref) *ordElems {
	if ref == heap.RefNull {
		return nil
	}
	e, _ := r.heap.ObjGetExtern(ref).(*ordElems)
	return e
}

func (r *Runtime) recordWordVals(ref heap.Ref) []Value {
	hs := r.heap.RecordWordVals(ref)
	if len(hs) == 0 {
		return nil
	}
	return unsafe.Slice((*Value)(unsafe.Pointer(unsafe.SliceData(hs))), len(hs))
}

// recordSlotIdx returns the property slot index of atomElemsSlot on o, or -1 if absent.
func (r *Runtime) recordSlotIdx(o Object) int32 {
	if r.objFlags(o)&objElemRecord == 0 {
		return -1
	}
	if s := r.objShape(o); s != nil && s.recSlot > 0 {
		return int32(s.recSlot - 1)
	}
	return r.findRecordSlotIdx(o)
}

//go:noinline
func (r *Runtime) findRecordSlotIdx(o Object) int32 {
	i := r.objFindOwn(o, atomElemsSlot)
	if i < 0 {
		panic("vm: an object marked with a record of its elements has none")
	}
	if s := r.objShape(o); s != nil && !s.loose && i < math.MaxInt16 {
		s.recSlot = int16(i + 1)
	}
	return i
}

func (r *Runtime) recordRefOf(o Object) (heap.Ref, int32) {
	idx := r.recordSlotIdx(o)
	if idx < 0 {
		return heap.RefNull, -1
	}
	v := r.objValAt(o, int(idx))
	return v.HeapValue().Ref(), idx
}

func (r *Runtime) recGet(o Object, i uint32) (Value, bool) {
	ref, _ := r.recordRefOf(o)
	if ref == heap.RefNull {
		return Undefined, false
	}
	if r.isRecordWordRef(ref) {
		rw := r.heap.RecordWordHeader(ref)
		b := rw.Mask
		if i >= recordWordLimit || b&(1<<i) == 0 {
			return Undefined, false
		}
		return r.recordWordVals(ref)[wordRank(b, i)], true
	}
	return r.ordElemsOfRef(ref).get(i)
}

func (r *Runtime) recHas(o Object, i uint32) bool {
	ref, _ := r.recordRefOf(o)
	if ref == heap.RefNull {
		return false
	}
	if r.isRecordWordRef(ref) {
		b := r.heap.RecordWordHeader(ref).Mask
		return i < recordWordLimit && b&(1<<i) != 0
	}
	return r.ordElemsOfRef(ref).has(i)
}

func (r *Runtime) recSet(o Object, i uint32, val Value) bool {
	ref, _ := r.recordRefOf(o)
	return r.recSetRef(ref, i, val)
}

func (r *Runtime) recSetRef(ref heap.Ref, i uint32, val Value) bool {
	if ref == heap.RefNull {
		return false
	}
	if r.isRecordWordRef(ref) {
		b := r.heap.RecordWordHeader(ref).Mask
		if i >= recordWordLimit || b&(1<<i) == 0 {
			return false
		}
		r.heap.SetRecordWordSlot(ref, wordRank(b, i), val.HeapValue())
		return true
	}
	return r.ordElemsOfRef(ref).set(r, i, val)
}

func (r *Runtime) recCount(o Object) int {
	ref, _ := r.recordRefOf(o)
	if ref == heap.RefNull {
		return 0
	}
	if r.isRecordWordRef(ref) {
		return bits.OnesCount64(r.heap.RecordWordHeader(ref).Mask)
	}
	return int(r.ordElemsOfRef(ref).n)
}

func (r *Runtime) recIndices(o Object, dst []uint32) []uint32 {
	ref, _ := r.recordRefOf(o)
	if ref == heap.RefNull {
		return dst
	}
	if r.isRecordWordRef(ref) {
		for b := r.heap.RecordWordHeader(ref).Mask; b != 0; b &= b - 1 {
			dst = append(dst, uint32(bits.TrailingZeros64(b)))
		}
		return dst
	}
	return r.ordElemsOfRef(ref).indices(dst)
}

func (r *Runtime) recPut(o Object, i uint32, val Value) {
	ref, slotIdx := r.recordRefOf(o)
	r.recPutAt(o, slotIdx, ref, i, val)
}

func (r *Runtime) recPutAt(o Object, slotIdx int32, ref heap.Ref, i uint32, val Value) {
	if !r.isRecordWordRef(ref) {
		r.ordElemsOfRef(ref).put(r, i, val)
		return
	}
	if i >= recordWordLimit {
		r.recordToElems(o, slotIdx, ref).put(r, i, val)
		return
	}
	rw := r.heap.RecordWordHeader(ref)
	b := rw.Mask
	n := bits.OnesCount64(b)
	room := int(rw.Aux16)
	if b>>i == 0 && n < room {
		r.heap.SetRecordWordSlot(ref, n, val.HeapValue())
		rw.Mask = b | (1 << i)
		return
	}
	j := wordRank(b, i)
	if b&(1<<i) != 0 {
		r.heap.SetRecordWordSlot(ref, j, val.HeapValue())
		return
	}
	if n == room {
		newRoom := min(max(n+1, n+n/2+recordFirstRoom), recordWordRoom)
		sc := r.heap.OpenHandleScope()
		r.heap.PinValue(Obj(o).HeapValue())
		r.heap.PinRef(ref)
		r.heap.PinValue(val.HeapValue())
		newRef, err := r.heap.AllocRecordWordCap(b|(1<<i), newRoom)
		r.heap.CloseHandleScope(sc)
		if err != nil {
			return
		}
		oldVals := r.recordWordVals(ref)
		newVals := r.recordWordVals(newRef)
		copy(newVals, oldVals[:j])
		newVals[j] = val
		copy(newVals[j+1:], oldVals[j:n])
		r.storeProp(o, slotIdx, elemsRecordValue(newRef))
		return
	}
	vals := r.recordWordVals(ref)
	for k := n; k > j; k-- {
		vals[k] = vals[k-1]
	}
	r.heap.SetRecordWordSlot(ref, j, val.HeapValue())
	rw.Mask = b | (1 << i)
}

func (r *Runtime) recRemove(o Object, i uint32) bool {
	ref, _ := r.recordRefOf(o)
	if ref == heap.RefNull {
		return false
	}
	if !r.isRecordWordRef(ref) {
		return r.ordElemsOfRef(ref).remove(i)
	}
	rw := r.heap.RecordWordHeader(ref)
	b := rw.Mask
	if i >= recordWordLimit || b&(1<<i) == 0 {
		return false
	}
	j, n := wordRank(b, i), bits.OnesCount64(b)
	rw.Mask = b &^ (1 << i)
	vals := r.recordWordVals(ref)
	for k := j; k < n-1; k++ {
		vals[k] = vals[k+1]
	}
	vals[n-1] = Undefined
	return true
}

//go:noinline
func (r *Runtime) recordToElems(o Object, slotIdx int32, ref heap.Ref) *ordElems {
	b := r.heap.RecordWordHeader(ref).Mask
	vals := r.recordWordVals(ref)
	top := 0
	if b != 0 {
		top = 64 - bits.LeadingZeros64(b)
	}
	e := newRecordRoom(max(top, recordFirstRoom))
	exRef := r.allocOrdElemsBox(o, e)
	for j, b2 := 0, b; b2 != 0; j, b2 = j+1, b2&(b2-1) {
		e.put(r, uint32(bits.TrailingZeros64(b2)), vals[j])
	}
	r.storeProp(o, slotIdx, elemsRecordValue(exRef))
	return e
}

func (r *Runtime) newWordRecord(o Object, room int) heap.Ref {
	if room <= 0 {
		room = recordFirstRoom
	}
	if room > recordWordRoom {
		room = recordWordRoom
	}
	sc := r.heap.OpenHandleScope()
	r.heap.PinValue(Obj(o).HeapValue())
	ref, err := r.heap.AllocRecordWordCap(0, room)
	r.heap.CloseHandleScope(sc)
	if err != nil {
		return heap.RefNull
	}
	r.objAppendProp(o, Property{key: atomElemsSlot, flags: propPrivate, value: elemsRecordValue(ref)})
	r.objAddFlags(o, objElemRecord)
	return ref
}

func (r *Runtime) recordWordIf(o Object) (uint64, bool) {
	if r.objFlags(o)&objElemRecord == 0 {
		return 0, false
	}
	ref, _ := r.recordRefOf(o)
	if r.isRecordWordRef(ref) {
		return r.heap.RecordWordHeader(ref).Mask, true
	}
	return 0, false
}

func (r *Runtime) recWordOf(o Object) (b uint64, vals []Value, ok bool) {
	ref, _ := r.recordRefOf(o)
	if !r.isRecordWordRef(ref) {
		return 0, nil, false
	}
	return r.heap.RecordWordHeader(ref).Mask, r.recordWordVals(ref), true
}
