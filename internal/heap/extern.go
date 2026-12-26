package heap

import "unsafe"

// ExternKind classifies external memory attached to an externTable handle so
// retention stats never double-count Go-backed slices against Go's HeapAlloc (H-09).
type ExternKind uint8

const (
	ExternGoHeap ExternKind = iota // Go []byte / string (already in Go HeapAlloc)
	ExternNonGo                    // Non-Go OS/external memory (disjoint from Go HeapAlloc)
)

// Payload is implemented by Go-side exotic payloads stored in externTable that
// contain strong JS references, records, or atoms (H-01, H-19).
type Payload interface {
	TracePayload(v *Visitor)
}

// ExternSlot is one entry in Heap's externTable. Data and InUse are exported
// for nativegen layout verification.
type ExternSlot struct {
	Data     any
	bytes    uint64
	kind     ExternKind
	InUse    bool
	owner    Ref
	onFree   func(data any) // optional non-JS resource release hook (e.g. test counter)
	dedupKey uintptr        // optional identity for HostSized deduplication
}

// externTable maps uint32 handles (1-based; 0 is none) to Go-owned payloads.
type externTable struct {
	slots      []ExternSlot
	freeList   []uint32
	dedupCount map[uintptr]int
	goBytes    uint64
	nonGoBytes uint64
}

func newExternTable() externTable {
	return externTable{
		slots: make([]ExternSlot, 1), // slot 0 reserved as null handle
	}
}

func (t *externTable) alloc(owner Ref, data any, bytes uint64, kind ExternKind, dedupKey uintptr, onFree func(any)) (handle uint32, addedBytes uint64) {
	if n := len(t.freeList); n > 0 {
		handle = t.freeList[n-1]
		t.freeList = t.freeList[:n-1]
	} else {
		handle = uint32(len(t.slots))
		t.slots = append(t.slots, ExternSlot{})
	}
	charge := bytes
	if dedupKey != 0 {
		if t.dedupCount == nil {
			t.dedupCount = make(map[uintptr]int)
		}
		if t.dedupCount[dedupKey] > 0 {
			charge = 0
		}
		t.dedupCount[dedupKey]++
	}
	t.slots[handle] = ExternSlot{
		Data:     data,
		bytes:    bytes,
		kind:     kind,
		InUse:    true,
		owner:    owner,
		onFree:   onFree,
		dedupKey: dedupKey,
	}
	if charge > 0 {
		if kind == ExternGoHeap {
			t.goBytes += charge
		} else {
			t.nonGoBytes += charge
		}
	}
	return handle, charge
}

func (t *externTable) get(handle uint32) any {
	if handle == 0 || int(handle) >= len(t.slots) || !t.slots[handle].InUse {
		return nil
	}
	return t.slots[handle].Data
}

func (t *externTable) updateBytes(handle uint32, newBytes uint64) (delta int64) {
	if handle == 0 || int(handle) >= len(t.slots) || !t.slots[handle].InUse {
		return 0
	}
	s := &t.slots[handle]
	old := s.bytes
	if old == newBytes {
		return 0
	}
	s.bytes = newBytes
	if s.dedupKey != 0 && t.dedupCount[s.dedupKey] > 1 {
		// Shared backing store: still update charge once.
	}
	if newBytes > old {
		diff := newBytes - old
		if s.kind == ExternGoHeap {
			t.goBytes += diff
		} else {
			t.nonGoBytes += diff
		}
		return int64(diff)
	}
	diff := old - newBytes
	if s.kind == ExternGoHeap {
		t.goBytes -= diff
	} else {
		t.nonGoBytes -= diff
	}
	return -int64(diff)
}

func (t *externTable) release(handle uint32) (freedBytes uint64, ok bool) {
	if handle == 0 || int(handle) >= len(t.slots) || !t.slots[handle].InUse {
		return 0, false
	}
	s := t.slots[handle]
	t.slots[handle] = ExternSlot{}
	t.freeList = append(t.freeList, handle)

	uncharge := s.bytes
	if s.dedupKey != 0 {
		t.dedupCount[s.dedupKey]--
		if t.dedupCount[s.dedupKey] > 0 {
			uncharge = 0
		} else {
			delete(t.dedupCount, s.dedupKey)
		}
	}
	if uncharge > 0 {
		if s.kind == ExternGoHeap {
			t.goBytes -= uncharge
		} else {
			t.nonGoBytes -= uncharge
		}
	}
	if s.onFree != nil {
		s.onFree(s.Data)
	}
	return uncharge, true
}

func (t *externTable) count() int {
	return len(t.slots) - 1 - len(t.freeList)
}

// ExternSlotsHeader returns the address of the externTable's slots slice header
// inside h (fixed for the lifetime of h) for native handlers.
func (h *Heap) ExternSlotsHeader() uintptr {
	return uintptr(unsafe.Pointer(&h.externs.slots))
}

// GetExternForOwner returns the Go payload for handle only if the slot is
// currently live and owned by owner, preventing stale or forged weak Ref
// lookups from matching an unrelated object.
func (h *Heap) GetExternForOwner(handle uint32, owner Ref) any {
	if handle == 0 || owner == RefNull || int(handle) >= len(h.externs.slots) {
		return nil
	}
	s := &h.externs.slots[handle]
	if !s.InUse || s.owner != owner {
		return nil
	}
	return s.Data
}
