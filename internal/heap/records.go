package heap

import "unsafe"

const numRecordTables = 5

// Record is implemented by Go-side runtime structures named by a record number
// (shapes, closure templates, realms, modules, compiled code) as specified in
// docs/engine-heap-design.md ("Records").
type Record interface {
	// TraceRecord visits all strong heap Refs, Values, Atoms, and child Record
	// numbers held by this record.
	TraceRecord(v *Visitor)
	// SweepRecordWeak removes dead weak entries (caches, transitions, protoInfo.users).
	// During minor GC, isRecordLive returns true for every in-use record.
	SweepRecordWeak(isMajor bool, isLive func(Ref) bool, isRecordLive func(RecordTable, uint32) bool)
	// KillRecord zeroes all references held by the record and marks it dead
	// before its record number is returned to the free list.
	KillRecord()
}

type recordSlot struct {
	rec      Record
	mark     uint32
	touched  bool
	inUse    bool
	nextFree uint32
}

type recordRef struct {
	table RecordTable
	id    uint32
}

type recordTableState struct {
	slots    []recordSlot // slot 0 is reserved (null/none)
	freeHead uint32
	live     int
}

func newRecordTableState() recordTableState {
	return recordTableState{
		slots: make([]recordSlot, 1, 16),
	}
}

// RegisterRecord inserts rec into table, assigns it a non-zero record number,
// and places it on the touched list so the next minor collection scans it.
func (h *Heap) RegisterRecord(table RecordTable, rec Record) uint32 {
	t := &h.records[table]
	var id uint32
	if t.freeHead != 0 {
		id = t.freeHead
		t.freeHead = t.slots[id].nextFree
		t.slots[id].nextFree = 0
	} else {
		id = uint32(len(t.slots))
		t.slots = append(t.slots, recordSlot{})
	}
	s := &t.slots[id]
	s.rec = rec
	s.inUse = true
	s.mark = 0
	s.touched = true
	t.live++
	h.touchedRecords = append(h.touchedRecords, recordRef{table: table, id: id})
	return id
}

// TouchRecord places an existing record on the touched list (at most once per
// GC cycle). Must be called with no safepoint between the touch and the write
// (TestHeapTouchAndWrite).
func (h *Heap) TouchRecord(table RecordTable, id uint32) {
	if id == 0 {
		return
	}
	t := &h.records[table]
	if int(id) >= len(t.slots) {
		return
	}
	s := &t.slots[id]
	if !s.inUse || s.touched {
		return
	}
	s.touched = true
	h.touchedRecords = append(h.touchedRecords, recordRef{table: table, id: id})
}

// GetRecord returns the live Record at (table, id), or nil if absent/dead.
func (h *Heap) GetRecord(table RecordTable, id uint32) Record {
	if id == 0 {
		return nil
	}
	t := &h.records[table]
	if int(id) >= len(t.slots) {
		return nil
	}
	s := &t.slots[id]
	if !s.inUse {
		return nil
	}
	return s.rec
}

// RecordCount returns the number of currently live records in table.
func (h *Heap) RecordCount(table RecordTable) int {
	return h.records[table].live
}

// IsRecordLive reports whether (table, id) is alive under the current
// collection state (for major GC: marked in the current cycle; otherwise: inUse).
func (h *Heap) IsRecordLive(table RecordTable, id uint32) bool {
	if id == 0 {
		return false
	}
	t := &h.records[table]
	if int(id) >= len(t.slots) {
		return false
	}
	s := &t.slots[id]
	if !s.inUse {
		return false
	}
	if h.recordMajorActive {
		return s.mark == h.recordMarkGen
	}
	return true
}

func (h *Heap) visitRecord(table RecordTable, id uint32, v *Visitor) {
	if id == 0 || int(table) >= numRecordTables {
		return
	}
	if h.OnVisitRecord != nil {
		h.OnVisitRecord(table, id)
	}
	t := &h.records[table]
	if int(id) >= len(t.slots) {
		return
	}
	s := &t.slots[id]
	if !s.inUse {
		return
	}
	if v.onVisitRef != nil {
		// Verifier mode: record tracing is handled via verifyRecordMark if active.
		if h.verifyRecordSeen != nil {
			key := recordRef{table: table, id: id}
			if !h.verifyRecordSeen[key] {
				h.verifyRecordSeen[key] = true
				h.verifyRecordWork = append(h.verifyRecordWork, key)
			}
		}
		return
	}
	if !v.isMajor {
		return
	}
	if s.mark == h.recordMarkGen {
		return
	}
	s.mark = h.recordMarkGen
	h.recordWorklist = append(h.recordWorklist, recordRef{table: table, id: id})
}

func (h *Heap) drainRecordWorklist(v *Visitor) {
	for len(h.recordWorklist) > 0 {
		n := len(h.recordWorklist) - 1
		rr := h.recordWorklist[n]
		h.recordWorklist = h.recordWorklist[:n]
		s := &h.records[rr.table].slots[rr.id]
		if s.inUse && s.rec != nil {
			s.rec.TraceRecord(v)
		}
	}
}

func (h *Heap) traceTouchedRecordsMinor(v *Visitor) {
	for _, rr := range h.touchedRecords {
		s := &h.records[rr.table].slots[rr.id]
		if s.inUse && s.rec != nil {
			s.rec.TraceRecord(v)
		}
	}
}

func (h *Heap) sweepTouchedRecordsMinor() {
	isLive := h.IsLive
	alwaysLive := func(table RecordTable, id uint32) bool {
		if id == 0 || int(table) >= numRecordTables {
			return false
		}
		t := &h.records[table]
		return int(id) < len(t.slots) && t.slots[id].inUse
	}
	for _, rr := range h.touchedRecords {
		s := &h.records[rr.table].slots[rr.id]
		if s.inUse && s.rec != nil {
			s.rec.SweepRecordWeak(false, isLive, alwaysLive)
		}
		s.touched = false
	}
	h.touchedRecords = h.touchedRecords[:0]
}

func (h *Heap) sweepRecordsMajor() {
	isLive := h.IsLive
	isRecLive := func(table RecordTable, id uint32) bool {
		if id == 0 || int(table) >= numRecordTables {
			return false
		}
		t := &h.records[table]
		return int(id) < len(t.slots) && t.slots[id].inUse && t.slots[id].mark == h.recordMarkGen
	}
	// First sweep weak entries on all surviving records.
	for tbl := RecordTable(0); tbl < numRecordTables; tbl++ {
		t := &h.records[tbl]
		for i := 1; i < len(t.slots); i++ {
			s := &t.slots[i]
			if !s.inUse {
				continue
			}
			s.touched = false
			if s.mark == h.recordMarkGen && s.rec != nil {
				s.rec.SweepRecordWeak(true, isLive, isRecLive)
			}
		}
	}
	// Then kill and free all unreachable records.
	for tbl := RecordTable(0); tbl < numRecordTables; tbl++ {
		t := &h.records[tbl]
		for i := 1; i < len(t.slots); i++ {
			s := &t.slots[i]
			if !s.inUse || s.mark == h.recordMarkGen {
				continue
			}
			if s.rec != nil {
				s.rec.KillRecord()
			}
			s.rec = nil
			s.inUse = false
			s.touched = false
			s.nextFree = t.freeHead
			t.freeHead = uint32(i)
			t.live--
		}
	}
	h.touchedRecords = h.touchedRecords[:0]
}

// --- Shared ValueArray stores (docs/engine-heap-design.md, "Shared stores") ---

// MarkStoreShared marks a ValueArray as shared (copy-on-write) and records its
// immutable literalSiteID in Header.Aux32 (never a Go pointer before slots).
func (h *Heap) MarkStoreShared(store Ref, literalSiteID uint32) {
	va := h.ValueArrayHeader(store)
	va.Flags |= FlagShared
	va.Aux32 = literalSiteID
}

// StoreLiteralSiteID returns the literal site ID recorded on a shared ValueArray.
func (h *Heap) StoreLiteralSiteID(store Ref) uint32 {
	return h.ValueArrayHeader(store).Aux32
}

// OwnArrayElems ensures arr owns a private (non-shared) ValueArray store.
// If arr's current store is FlagShared, it allocates a private copy of the
// required length while keeping arr and the old shared store rooted, copies
// elements, publishes the new store through the object barrier, and clears
// ObjFlagSharedElems. If allocation fails (e.g. ErrMemoryLimit), arr keeps the
// shared store untouched (TestHeapSharedStoreDetachOnTruncate).
func (h *Heap) OwnArrayElems(arr Ref, targetLen uint32, truncate bool) (Ref, error) {
	ah := h.ArrayHeader(arr)
	if ah.Elems == RefNull {
		return RefNull, nil
	}
	oldStore := h.cage.refOf(h.cage.addrOf(ah.Elems) - ValueArrayHdrSize)
	oldVA := h.ValueArrayHeader(oldStore)
	if !oldVA.IsShared() {
		return oldStore, nil
	}

	copyLen := oldVA.InitLen
	if truncate && targetLen < copyLen {
		copyLen = targetLen
	}
	allocCap := copyLen
	if targetLen > allocCap {
		allocCap = targetLen
	}

	mark := h.pushTempRoot(arr)
	h.pushTempRoot(oldStore)
	newStore, err := h.AllocValueArray(KindValueArray, allocCap)
	h.popTempRoots(mark)
	if err != nil {
		// Allocation failed: arr keeps the shared store untouched.
		return RefNull, err
	}

	if copyLen > 0 {
		srcBase := unsafe.Add(h.cage.ptrAt(oldStore), ValueArrayHdrSize)
		dstBase := unsafe.Add(h.cage.ptrAt(newStore), ValueArrayHdrSize)
		copy(
			unsafe.Slice((*Value)(dstBase), copyLen),
			unsafe.Slice((*Value)(srcBase), copyLen),
		)
	}
	newVA := h.ValueArrayHeader(newStore)
	newVA.InitLen = copyLen

	// Publish through the object barrier on arr and clear ObjFlagSharedElems.
	ah = h.ArrayHeader(arr)
	ah.Elems = h.cage.refOf(h.cage.addrOf(newStore) + ValueArrayHdrSize)
	ah.Length = copyLen
	ah.Aux16 &^= ObjFlagSharedElems
	h.ObjectBarrier(arr)
	return newStore, nil
}
