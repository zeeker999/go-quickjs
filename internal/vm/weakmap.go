package vm

import "github.com/go-quickjs/go-quickjs/internal/heap"

// WeakMap backed by Runtime.heap's KindEphemeronTable (docs/engine-heap-design.md,
// "Ephemerons and weak tables").
//
// Each entry occupies one (key, value) pair at slots (2*i, 2*i+1) of an
// open-addressed KindEphemeronTable ValueArray:
//   - heap.Undefined marks an empty slot (terminates linear probe).
//   - heap.DeletedKey marks a deleted or GC-cleared slot (skipped by probes,
//     reclaimed on rehash).
//   - Any live entry has a heap-reference key (Object or unregistered Symbol)
//     at slot 2*i and its associated JS Value at slot 2*i+1.
//
// During minor and major GC, the collector traces ephemeron pairs to a fixed
// point (marking values only when both the table and the key are live) and
// overwrites dead pairs with (DeletedKey, DeletedKey), preserving open-address
// probe chains without needing any Go weak.Pointer or runtime.AddCleanup.

// weakMapRegistry keeps per-runtime turn/call cache retention state
// (used by realm_caches.go and reg_caches.go). WeakMap entries themselves now
// live directly in Runtime.heap KindEphemeronTables.
type weakMapRegistry struct {
	turn  turnKeep
	calls regCallKeep
}

func (r *Runtime) weakMapRegistry() *weakMapRegistry {
	if r.weakMaps == nil {
		// The call caches are let go of at the collector's cycles from
		// now on (releaseRegCallsAtCycle), not at the first look, which
		// had found the cycle the process had counted before as new.
		r.weakMaps = &weakMapRegistry{calls: regCallKeep{epoch: gcEpoch.Load()}}
	}
	return r.weakMaps
}

func (r *Runtime) drainWeakMaps()   {}
func (r *Runtime) releaseWeakMaps() {}

type weakMap struct {
	owner Object
	tbl   heap.Ref
	size  int
	used  int
}

func newWeakMap(owner Object) *weakMap {
	return &weakMap{owner: owner}
}

// TracePayload traces the WeakMap's KindEphemeronTable strongly; the
// collector itself handles ephemeron key/value reachability.
func (m *weakMap) TracePayload(v *heap.Visitor) {
	if m != nil && m.tbl != heap.RefNull {
		v.VisitRef(m.tbl)
	}
}

func weakMapHash(k Value) uint32 {
	return mixHash(uint64(k))
}

func (m *weakMap) capEntries(h *heap.Heap) uint32 {
	if m.tbl == heap.RefNull {
		return 0
	}
	return h.ValueArrayHeader(m.tbl).InitLen / 2
}

// rehash allocates a fresh KindEphemeronTable of newCap (key, value) entries,
// copying live entries and dropping DeletedKey tombstones.
func (m *weakMap) rehash(r *Runtime, newCap uint32) {
	if newCap < 8 {
		newCap = 8
	}
	h := r.heap
	oldTbl := m.tbl

	// Root owner and old table across allocation.
	sc := h.OpenHandleScope()
	defer h.CloseHandleScope(sc)
	if m.owner != 0 {
		h.PinValue(Obj(m.owner).HeapValue())
	}
	if oldTbl != heap.RefNull {
		h.PinRef(oldTbl)
	}

	newTbl, err := h.AllocValueArray(heap.KindEphemeronTable, newCap*2)
	if err != nil {
		return
	}
	va := h.ValueArrayHeader(newTbl)
	va.InitLen = newCap * 2
	for i := uint32(0); i < newCap*2; i++ {
		*h.ValueArraySlotPtr(newTbl, i) = heap.Undefined
	}

	mask := newCap - 1
	live := 0
	if oldTbl != heap.RefNull {
		oldCap := h.ValueArrayHeader(oldTbl).InitLen / 2
		for i := uint32(0); i < oldCap; i++ {
			k := *h.ValueArraySlotPtr(oldTbl, 2*i)
			if k == heap.Undefined || k == heap.DeletedKey {
				continue
			}
			val := *h.ValueArraySlotPtr(oldTbl, 2*i+1)
			slot := weakMapHash(Value(k)) & mask
			for *h.ValueArraySlotPtr(newTbl, 2*slot) != heap.Undefined {
				slot = (slot + 1) & mask
			}
			h.StoreElem(newTbl, 2*slot, k)
			h.StoreElem(newTbl, 2*slot+1, val)
			live++
		}
	}

	m.tbl = newTbl
	m.size = live
	m.used = live
	if m.owner != 0 {
		h.ObjectBarrier(heap.Ref(m.owner))
	}
}

func (m *weakMap) get(r *Runtime, k Value) (Value, bool) {
	if (!k.IsObject() && !k.IsSymbol()) || m.tbl == heap.RefNull {
		return Undefined, false
	}
	h := r.heap
	capN := m.capEntries(h)
	if capN == 0 {
		return Undefined, false
	}
	mask := capN - 1
	hk := k.HeapValue()
	for slot := weakMapHash(k) & mask; ; slot = (slot + 1) & mask {
		ek := *h.ValueArraySlotPtr(m.tbl, 2*slot)
		if ek == heap.Undefined {
			return Undefined, false
		}
		if ek == hk {
			return Value(*h.ValueArraySlotPtr(m.tbl, 2*slot+1)), true
		}
	}
}

func (m *weakMap) set(r *Runtime, k, v Value) {
	h := r.heap
	capN := m.capEntries(h)
	if capN == 0 || uint32(2*(m.used+1)) > capN {
		// Count live entries before deciding whether to grow or compact in place.
		live := 0
		if m.tbl != heap.RefNull {
			for i := uint32(0); i < capN; i++ {
				ek := *h.ValueArraySlotPtr(m.tbl, 2*i)
				if ek != heap.Undefined && ek != heap.DeletedKey {
					live++
				}
			}
		}
		newCap := uint32(8)
		for int(newCap) < 3*(live+1) {
			newCap <<= 1
		}
		sc := h.OpenHandleScope()
		h.PinValue(k.HeapValue())
		h.PinValue(v.HeapValue())
		m.rehash(r, newCap)
		h.CloseHandleScope(sc)
		capN = m.capEntries(h)
		if capN == 0 {
			return
		}
	}
	mask := capN - 1
	hk := k.HeapValue()
	hv := v.HeapValue()
	firstTomb := -1
	for slot := weakMapHash(k) & mask; ; slot = (slot + 1) & mask {
		ek := *h.ValueArraySlotPtr(m.tbl, 2*slot)
		if ek == heap.Undefined {
			target := slot
			if firstTomb >= 0 {
				target = uint32(firstTomb)
			} else {
				m.used++
			}
			h.StoreElem(m.tbl, 2*target, hk)
			h.StoreElem(m.tbl, 2*target+1, hv)
			m.size++
			return
		}
		if ek == heap.DeletedKey {
			if firstTomb < 0 {
				firstTomb = int(slot)
			}
			continue
		}
		if ek == hk {
			h.StoreElem(m.tbl, 2*slot+1, hv)
			return
		}
	}
}

func (m *weakMap) delete(r *Runtime, k Value) bool {
	if (!k.IsObject() && !k.IsSymbol()) || m.tbl == heap.RefNull {
		return false
	}
	h := r.heap
	capN := m.capEntries(h)
	if capN == 0 {
		return false
	}
	mask := capN - 1
	hk := k.HeapValue()
	for slot := weakMapHash(k) & mask; ; slot = (slot + 1) & mask {
		ek := *h.ValueArraySlotPtr(m.tbl, 2*slot)
		if ek == heap.Undefined {
			return false
		}
		if ek == hk {
			*h.ValueArraySlotPtr(m.tbl, 2*slot) = heap.DeletedKey
			*h.ValueArraySlotPtr(m.tbl, 2*slot+1) = heap.DeletedKey
			if m.size > 0 {
				m.size--
			}
			return true
		}
	}
}
