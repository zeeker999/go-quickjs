//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// jitKeyedWrite is o[k] = v where storing it runs nothing and throws nothing
// (ssa.GoKeyedWrite), made if store is set, or only asked: an array's or a
// typed array's element as native code's call of Go stores it
// (jitStoreElem), and an Array's that its dense storage does not hold, in
// its table (jitStoreSparse), asked as well; or an ordinary object's
// property by a key that is a number, a string or a symbol -- converted with
// nothing called -- as setIndexed stores it: its own element or writable
// data property, or a new property of an object that may be extended, where
// nothing up its chain -- ordinary objects and arrays, no proxy among them
// -- has the key as an accessor or a property not to be written, or an
// element or a synthesized length to say anything about it. It reports false
// for any other, which it leaves as it was, and Go stores after an exit.
func (r *Runtime) jitKeyedWrite(o, k, v Value, store bool) bool {
	if !o.IsObject() {
		return false
	}
	obj := o.Object()
	cls := r.objClass(obj)
	if cls == ClassArray && k.IsNumber() {
		return store && r.jitStoreElem(obj, k.Number(), v) || r.jitStoreSparse(obj, k.Number(), v, store)
	}
	if cls == ClassArray || cls == ClassTypedArray {
		return store && k.IsNumber() && r.jitStoreElem(obj, k.Number(), v)
	}
	if cls != ClassObject || !k.IsNumber() && !k.IsString() && !k.IsSymbol() {
		return false
	}
	key, err := r.toPropertyKey(k)
	if err != nil {
		return false
	}
	slotIdx := int32(-1)
	var recRef heap.Ref
	if key.IsIndex() {
		if r.objFlags(obj)&objElemsWatched != 0 {
			// An index of a prototype the no-elements protector watches,
			// which has none: the store would break it under the code that
			// called (jitStoreElem). The interpreter's, at the code's exit.
			return false
		}
		if i := key.Index(); uint(i) < uint(len(r.objElems(obj))) && !isHole(r.objElems(obj)[i]) {
			if store {
				r.objOwnElems(obj)
				r.storeElem(obj, i, v)
			}
			return true
		}
		if r.objHasRecord(obj) {
			// A plain index of its record (ordelems.go), whose place is
			// found once: an index the record has not is added there
			// (jitStoreProp).
			recRef, slotIdx = r.recordRefOf(obj)
			if store {
				if recRef != heap.RefNull && r.recSetRef(recRef, key.Index(), v) {
					return true
				}
			} else if r.recHas(obj, key.Index()) {
				return true
			}
		}
	}
	return r.jitStoreProp(obj, key, v, store, true, slotIdx, recRef)
}

// jitStoreProp is obj.key = v, obj an ordinary object (ClassObject) whose
// elements jitKeyedWrite has asked for an index key, where storing it runs
// nothing and throws nothing, made if store is set, or only asked, as
// jitKeyedWrite says: its own writable data property, or a new property of
// an object that may be extended, nothing up its chain saying anything of
// the key but a writable data property it shadows. A keyed store's addition
// makes the object a dictionary past the soft limit (shapeAdded), as
// setIndexed's does; a named one's, set_prop's, takes the shared
// transition. It reports false for any other, which it leaves as it was.
// slotIdx/recRef is the place of obj's record where the caller found it,
// -1/0 where it did not look: nothing before the addition changes obj's
// table, so the place is the record's still.
func (r *Runtime) jitStoreProp(obj Object, key Atom, v Value, store, keyed bool, slotIdx int32, recRef heap.Ref) bool {
	const plain = propAccessor | propPrivate | propDeleted | propUninit | propWritable
	s := r.objShape(obj)
	flags := r.objFlags(obj)
	if (flags&(objElemsWatched|objGlobalBindings) != 0 || s != nil && s.side != nil && s.side.info != nil) && r.jitWriteBreaks(obj, key) {
		// A write of a prototype that breaks code -- an addition, which
		// invalidates the cells of the chains through it, or gives the
		// no-elements protector's prototypes an index -- which may be the
		// code that asks: made by Go's call with a frame, after which code
		// it broke leaves (jitRegGoCallOn), where native code would go on
		// in it after a call without one (jitGoCallPlain).
		return false
	}
	i := int32(-1)
	if !key.IsIndex() || r.tableMayHaveIndex(obj) {
		// An index is looked for in a table that may have one.
		i = r.objFindOwn(obj, key)
	}
	if i >= 0 {
		if s.keys[i].flags&plain != propWritable {
			return false
		}
		if store {
			r.written(obj, i, v)
			r.storeProp(obj, i, v)
			if !keyed {
				r.jit.megaFill(obj, key)
			}
		}
		return true
	}
	if flags&objExtensible == 0 {
		return false
	}
	for p := r.objProto(obj); p != 0; p = r.objProto(p) {
		pcls := r.objClass(p)
		if pcls != ClassObject && pcls != ClassArray {
			return false
		}
		if key.IsIndex() {
			if len(r.objElems(p)) != 0 || !r.objNoIndexKeys(p) {
				return false
			}
			continue
		}
		if pcls == ClassArray && key == atomLength {
			return false
		}
		if i := r.objFindOwn(p, key); i >= 0 {
			if r.objShape(p).keys[i].flags&plain != propWritable {
				return false
			}
			// An inherited writable data property, which the new one
			// shadows.
			break
		}
	}
	if !store {
		return true
	}
	if recRef == heap.RefNull && (r.objValn(obj) == r.objValc(obj) || flags&objInlineProps == 0) {
		// A record there is takes an index with no change of layout.
		edge := shapeEdge{key, propDefault}
		if key.IsIndex() && r.recordable(obj) {
			edge = recordEdge
		}
		if (edge != recordEdge || !r.objHasRecord(obj)) && r.jitAddApart(obj, edge) {
			// An addition that takes obj's values out of it at a layout code
			// relies on, which may be the code that asks: Go's call with a
			// frame makes it, as above.
			return false
		}
	}
	// What createOwnProp adds to an ordinary object: an element of the
	// dense storage it has, or a property, its keyed store past the soft
	// limit making it a dictionary (shapeAdded), as setIndexed's does --
	// appended, the object having been found not to have it.
	if key.IsIndex() && len(r.objElems(obj)) > 0 && uint(key.Index()) <= uint(len(r.objElems(obj))) && r.objSetElem(obj, key.Index(), v) {
		return true
	}
	if key.IsIndex() && r.recordable(obj) {
		// Its record's, which has none (jitKeyedWrite).
		if recRef == heap.RefNull && r.objHasRecord(obj) {
			recRef, slotIdx = r.recordRefOf(obj)
		}
		r.recordAdd(obj, slotIdx, recRef, key.Index(), v)
		return true
	}
	if t := r.shapes; t != nil && !key.IsIndex() && keyed {
		was := t.keyed
		t.keyed = obj
		r.objAppendProp(obj, Property{key: key, flags: propDefault, value: v})
		t.keyed = was
		return true
	}
	from := r.objShape(obj)
	r.objAppendProp(obj, Property{key: key, flags: propDefault, value: v})
	if !keyed {
		// Natively next time, by the megamorphic cache's entry.
		r.jitMegaFillAdd(obj, from, key)
	}
	return true
}

// jitGoAddProp is ssa.GoAddProp: a write's addition of its property along
// its transition to an object whose table native code found full. The code
// has checked what an addition to one with room asks, and nothing has run
// since: the object is of the transition's shape, which has not the key,
// is extensible, and its prototypes are those the write's cache found to
// let the key pass. So the property goes along the transition as a cached
// write of the interpreter's puts it (appendTransition): the object given
// room (outgrowProps), its values leaving the room its allocation carries
// for a table of their own where they were there, the root of its layout
// noting the room its objects come to need. The key is not looked for
// again, on it or up its chain, and the megamorphic cache is given no
// entry, which would not serve the next object of the shape: it has no
// room either.
//
// It refuses, changing nothing, an object that is no ordinary one, a key
// that is an index, which goes to an object's elements, a shape whose
// transition by the key is not to the next shape the code adds along,
// which the code takes the object to have after the write, and what would
// break code that the call, without a frame, may go back into: a change to
// an object code depends on (jitBreaksCode), or an object's values leaving
// it at a layout code relies on (jitApartBreaks), as jitAddApart answers.
func (r *Runtime) jitGoAddProp(ctx *abi.Context) bool {
	o := jitGoObjArg(ctx, 0)
	if o == 0 || r.objClass(o) != ClassObject || r.objFlags(o)&objExtensible == 0 || o == r.global {
		return false
	}
	s, edge := r.objShape(o), shapeEdge{Atom(uint32(ctx.GoOp >> abi.GoOpIndexShift)), propDefault}
	if s == nil || s.unique || s.loose || edge.key.IsIndex() {
		return false
	}
	next := s.peek(edge)
	if next == nil || uintptr(unsafe.Pointer(next)) != uintptr(ctx.GoArgs[2].Num) || s.marks&shapeDropped != 0 || r.jitBreaksCode(o) || jitApartBreaks(next) {
		return false
	}
	if verifyShapes {
		r.verifyStoreCache(&propCache{shape: s, next: next}, o, edge.key)
		if r.objFindOwn(o, edge.key) >= 0 {
			panic("native code adds " + r.atoms.name(edge.key) + " to an object that has it")
		}
	}
	r.appendTransition(o, jitGoArg(ctx, 1), next)
	return true
}

// jitKeyFill is ssa.GoKeyFill: a keyed store's test of its key, the string
// in ctx's first operand, which keyAtoms has no entry for or one of none,
// converted as a property read converts it (toPropertyName), which looks
// its atom up, making none, and remembers the answer; then whether it
// names the atom of the second operand -- with the call's index
// ssa.KeyIsAny, any atom but an index's -- 1 or 0 in the first's number
// word. The entry an eviction took is so filled and gone on from, and
// what the store does is what the key names, wherever the table's sets
// fall.
func (r *Runtime) jitKeyFill(ctx *abi.Context) bool {
	is := false
	if s := jitGoStrArg(ctx, 0); s != 0 {
		if p, err := r.toPropertyName(Str(s)); err == nil && p.hasAtom {
			if ctx.GoOp>>abi.GoOpIndexShift&ssa.KeyIsAny != 0 {
				is = !p.atom.IsIndex()
			} else {
				is = p.atom == Atom(uint32(ctx.GoArgs[1].Num))
			}
		}
	}
	ctx.GoArgs[0].Num = 0
	if is {
		ctx.GoArgs[0].Num = 1
	}
	return true
}
