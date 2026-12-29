package vm

import (
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// WeakMap backed by Runtime.heap's KindEphemeronTable (docs/engine-heap-design.md,
// "Weak references").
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
	// idle is what tells the functions that no longer run (idleLook).
	idle idleKeep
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
// copying live entries and dropping DeletedKey tombstones. Returns false if
// allocation fails.
func (m *weakMap) rehash(r *Runtime, newCap uint32) bool {
	if newCap < 8 {
		newCap = 8
	}
	h := r.heap
	oldTbl := m.tbl

	newTbl, err := h.AllocValueArray(heap.KindEphemeronTable, newCap*2)
	if err != nil {
		return false
	}
	newVa := h.ValueArrayHeader(newTbl)
	newVa.InitLen = newCap * 2
	_, newSlots := r.refs.Slots(newTbl)
	for i := range newSlots {
		newSlots[i] = heap.Undefined
	}

	mask := newCap - 1
	live := 0
	if oldTbl != heap.RefNull {
		_, oldSlots := r.refs.Slots(oldTbl)
		oldCap := uint32(len(oldSlots)) / 2
		for i := uint32(0); i < oldCap; i++ {
			k := oldSlots[2*i]
			if k == heap.Undefined || k == heap.DeletedKey {
				continue
			}
			val := oldSlots[2*i+1]
			slot := weakMapHash(Value(k)) & mask
			for newSlots[2*slot] != heap.Undefined {
				slot = (slot + 1) & mask
			}
			newSlots[2*slot] = k
			newSlots[2*slot+1] = val
			live++
		}
	}
	if newVa.Flags&heap.ColorMask != heap.ColorYoung {
		h.StoreElemRange(newTbl, 0, newCap*2)
	}

	m.tbl = newTbl
	m.size = live
	m.used = live
	if m.owner != 0 {
		h.ObjectBarrier(heap.Ref(m.owner))
	}
	return true
}

// weakPair is a key and its value, which lie side by side in the table.
type weakPair struct{ key, val Value }

// slots is the header and the pairs of the table, which there is, until the
// next allocation or safepoint.
func (m *weakMap) slots(r *Runtime) (*heap.ValueArrayHeader, []weakPair) {
	va, s := r.refs.Slots(m.tbl)
	return va, (*(*[]weakPair)(unsafe.Pointer(&s)))[:len(s)/2]
}

// find is where in the pairs s, of some room, the key k is, or -1.
func (m *weakMap) find(s []weakPair, k Value) int {
	mask := len(s) - 1
	i := int(weakMapHash(k)) & mask
	for range len(s) {
		if at := s[i].key; at == k {
			return i
		} else if at == Value(heap.Undefined) {
			break
		}
		i = (i + 1) & mask
	}
	return -1
}

// room is where in the pairs s the key k is, or else, had false, where it is
// to go: the first of its probe with the mark of a key that was there, or the
// free one that ends the probe. Returns -1 if no slot is free.
func (m *weakMap) room(s []weakPair, k Value) (at int, had bool) {
	mask := len(s) - 1
	at = -1
	i := int(weakMapHash(k)) & mask
	for range len(s) {
		ek := s[i].key
		if ek == k {
			return i, true
		}
		if ek == Value(heap.Undefined) {
			if at < 0 {
				at = i
			}
			return at, false
		}
		if ek == Value(heap.DeletedKey) && at < 0 {
			at = i
		}
		i = (i + 1) & mask
	}
	return at, false
}

func (m *weakMap) get(r *Runtime, k Value) (Value, bool) {
	if (!k.IsObject() && !k.IsSymbol()) || m.tbl == heap.RefNull {
		return Undefined, false
	}
	_, s := m.slots(r)
	if len(s) == 0 {
		return Undefined, false
	}
	i := m.find(s, k)
	if i < 0 {
		return Undefined, false
	}
	return s[i].val, true
}

func (r *Runtime) isYoungValue(v Value) bool {
	hv := heap.Value(v)
	return hv.IsHeapRef() && (*heap.Header)(r.refs.Ptr(hv.Ref())).Flags&heap.ColorMask == heap.ColorYoung
}

func (m *weakMap) set(r *Runtime, k, v Value) {
	h := r.heap
	var va *heap.ValueArrayHeader
	var s []weakPair
	if m.tbl != heap.RefNull {
		va, s = m.slots(r)
	}
	if 2*(m.used+1) > len(s) {
		// Count live entries before deciding whether to grow or compact in place.
		live := 0
		for i := range s {
			if ek := s[i].key; ek != Value(heap.Undefined) && ek != Value(heap.DeletedKey) {
				live++
			}
		}
		newCap := uint32(8)
		for int(newCap) < 3*(live+1) {
			newCap <<= 1
		}
		if !m.rehash(r, newCap) {
			return
		}
		if m.capEntries(h) == 0 {
			return
		}
		va, s = m.slots(r)
	}
	i, had := m.room(s, k)
	if i < 0 {
		return
	}
	e := &s[i]
	if !had {
		if e.key == Value(heap.Undefined) {
			m.used++
		}
		e.key = k
		m.size++
	}
	e.val = v
	// One barrier for both: they lie on one card, whose slots are a power of
	// two, and one that is told of a store reads all of the store or the card.
	// Minor GC only needs barriers for references to young keys or values,
	// but an open incremental major mark also needs them for old heap refs
	// so settled ephemeron cards are rescanned.
	if va.Flags&heap.ColorMask != heap.ColorYoung {
		if h.MarkOpen() {
			if !had || !v.isImm() {
				h.ElementBarrier(m.tbl, va, uint32(2*i))
			}
		} else if !had && r.isYoungValue(k) || r.isYoungValue(v) {
			h.ElementBarrier(m.tbl, va, uint32(2*i))
		}
	}
}

func (m *weakMap) delete(r *Runtime, k Value) bool {
	if (!k.IsObject() && !k.IsSymbol()) || m.tbl == heap.RefNull {
		return false
	}
	va, s := m.slots(r)
	if len(s) == 0 {
		return false
	}
	i := m.find(s, k)
	if uint(i) >= uint(len(s)) {
		return false
	}
	if m.size > 0 {
		m.size--
	}
	h := r.heap
	oldTbl := va.Flags&heap.ColorMask != heap.ColorYoung
	mask := len(s) - 1
	hole := i
	j := (hole + 1) & mask
	for {
		jk := s[j].key
		if jk == Value(heap.Undefined) {
			// A probe that comes here ends at the next slot: it may end here,
			// and at any tombstones right before.
			for {
				s[hole] = weakPair{Value(heap.Undefined), Value(heap.Undefined)}
				m.used--
				if hole = (hole - 1) & mask; s[hole].key != Value(heap.DeletedKey) {
					return true
				}
			}
		}
		if jk == Value(heap.DeletedKey) {
			// Cannot shift past a GC-swept tombstone whose original home is unknown.
			s[hole] = weakPair{Value(heap.DeletedKey), Value(heap.DeletedKey)}
			return true
		}
		home := int(weakMapHash(jk)) & mask
		// Shift j back into hole when hole lies strictly before j in probe
		// order from home (including wrap-around).
		if (hole-home)&mask < (j-home)&mask {
			s[hole] = s[j]
			if oldTbl && (h.MarkOpen() || r.isYoungValue(jk) || r.isYoungValue(s[j].val)) {
				h.ElementBarrier(m.tbl, va, uint32(2*hole))
			}
			hole = j
		}
		j = (j + 1) & mask
	}
}
