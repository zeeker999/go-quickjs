package vm

import "github.com/go-quickjs/go-quickjs/internal/heap"

// Array literals of constants whose arrays share their elements.
//
// An array literal whose elements are all constants is made with a shared
// KindValueArray store marked FlagShared and objSharedElems. The first write
// detaches via Heap.OwnArrayElems (copy-on-write), counting copies in the
// shared store's Aux32 until sharedGiveUp.

// sharedGiveUp is how many copies of a site's arrays the site makes before
// it stops sharing their elements.
const sharedGiveUp = 8

// sharedMade is a site's storage of the constants vals, and the array that
// holds it for the site.
var sharedMade func(r *Runtime, vals []Value) Object

// sharedShare is an array over t's storage, the site ic's, or one of its
// own where the site has given sharing up.
var sharedShare func(r *Runtime, ic *propCache, t Object) Object

func init() {
	sharedMade = func(r *Runtime, vals []Value) Object {
		t := r.newArrayFrom(vals)
		if store := r.heap.ObjElemsStore(heap.Ref(t)); store != heap.RefNull {
			r.heap.MarkStoreShared(store, 0)
			r.objAddFlags(t, objSharedElems)
		}
		return t
	}
	sharedShare = func(r *Runtime, ic *propCache, t Object) Object {
		store := r.heap.ObjElemsStore(heap.Ref(t))
		if ic.idx < 0 || store == heap.RefNull || r.heap.StoreLiteralSiteID(store) >= sharedGiveUp {
			ic.idx = -1
			return r.newArrayFrom(r.objElems(t))
		}
		return r.arrayOverShared(t)
	}
}

// arrayOverShared makes a distinct array over t's complete shared store.
func (r *Runtime) arrayOverShared(t Object) Object {
	store := r.heap.ObjElemsStore(heap.Ref(t))
	if store == heap.RefNull {
		return r.newArrayFrom(r.objElems(t))
	}
	n := r.heap.ObjElemsLen(heap.Ref(t))
	sc := r.heap.OpenHandleScope()
	r.heap.PinRef(store)
	o := r.newObj(r.proto.array, ClassArray)
	r.heap.CloseHandleScope(sc)
	r.heap.ObjSetElems(heap.Ref(o), store)
	r.heap.ObjSetElemsLen(heap.Ref(o), n)
	r.objAddFlags(o, objSharedElems)
	return o
}
