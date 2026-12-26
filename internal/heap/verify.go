package heap

import (
	"fmt"
	"unsafe"
)

// VerifyMinor performs an independent full-heap reachability trace from roots
// (ignoring sticky marks and the remembered set) and verifies that every
// strongly reachable object (including ephemeron fixed-point discoveries) is
// live under the minor GC's marks BEFORE weak clearing (H-25).
func (h *Heap) VerifyMinor() {
	seen := make(map[Ref]bool, 256)
	var work []Ref
	var ephs []Ref

	mark := func(ref Ref) {
		if ref == RefNull || seen[ref] {
			return
		}
		seen[ref] = true
		hdr := h.Header(ref)
		if hdr.Kind == KindEphemeronTable {
			ephs = append(ephs, ref)
			return
		}
		work = append(work, ref)
	}

	v := &Visitor{
		h:          h,
		isMajor:    true,
		onVisitRef: mark,
	}
	h.verifyRecordSeen = make(map[recordRef]bool, 32)
	h.verifyRecordWork = h.verifyRecordWork[:0]
	defer func() {
		h.verifyRecordSeen = nil
		h.verifyRecordWork = h.verifyRecordWork[:0]
	}()

	for _, st := range h.stacks {
		st.prepareAndTrace(v, false)
	}
	h.prepareAndTraceHandles(v, false)
	h.traceHostRoots(v)
	for i := 0; i < h.tempRootLen; i++ {
		v.VisitRef(h.tempRoots[i])
	}
	for i := 0; i < h.tempRecordLen; i++ {
		rr := h.tempRecords[i]
		v.VisitRecord(rr.table, rr.id)
	}
	if h.TraceRoots != nil {
		h.TraceRoots(v)
	}
	h.traceNewTracedRefsMinor(v)
	drain := func() {
		for len(work) > 0 || len(h.verifyRecordWork) > 0 {
			for len(work) > 0 {
				n := len(work) - 1
				ref := work[n]
				work = work[:n]
				h.scan(ref, v)
			}
			for len(h.verifyRecordWork) > 0 {
				n := len(h.verifyRecordWork) - 1
				rr := h.verifyRecordWork[n]
				h.verifyRecordWork = h.verifyRecordWork[:n]
				s := &h.records[rr.table].slots[rr.id]
				if s.inUse && s.rec != nil {
					s.rec.TraceRecord(v)
				}
			}
		}
	}
	drain()

	// Independent ephemeron fixed point using `seen` as liveness.
	for len(ephs) > 0 {
		before := len(seen)
		for _, tbl := range ephs {
			va := h.ValueArrayHeader(tbl)
			pairs := va.InitLen / 2
			base := unsafe.Add(h.cage.ptrAt(tbl), ValueArrayHdrSize)
			for i := uint32(0); i < pairs; i++ {
				k := *(*Value)(unsafe.Add(base, uintptr(2*i)*ValueSize))
				if !k.IsHeapRef() {
					continue
				}
				if seen[k.Ref()] {
					val := *(*Value)(unsafe.Add(base, uintptr(2*i+1)*ValueSize))
					if val.IsHeapRef() {
						mark(val.Ref())
					}
				}
			}
		}
		drain()
		if len(seen) == before {
			break
		}
	}

	var missing []Ref
	for ref := range seen {
		if !h.IsLive(ref) {
			missing = append(missing, ref)
		}
	}
	if len(missing) > 0 {
		if h.OnMinorVerify != nil {
			h.OnMinorVerify(missing)
			return
		}
		panic(fmt.Sprintf("heap: VerifyMinor found %d strongly reachable unmarked object(s), first=%#x", len(missing), missing[0]))
	}
}

// VerifyHeap checks post-GC heap invariants across all strongly reachable objects:
// - Every reachable object lies within valid mapped storage (mappingDir on 32-bit).
// - Every non-LOS live object has all of its covered lines marked.
// - No unlogged old object holds a direct reference to a young object.
// - Every live FlagHasExtern object holds a live handle in externTable.
func (h *Heap) VerifyHeap() {
	seen := make(map[Ref]bool, 256)
	var work []Ref
	var ephs []Ref

	mark := func(ref Ref) {
		if ref == RefNull || seen[ref] {
			return
		}
		if !h.cage.validateRange(ref, HeaderSize) {
			panic(fmt.Sprintf("heap: VerifyHeap ref %#x outside mapped storage", ref))
		}
		sz := h.AllocSize(ref)
		if !h.cage.validateRange(ref, sz) {
			panic(fmt.Sprintf("heap: VerifyHeap ref %#x extent %d outside mapped storage", ref, sz))
		}
		hdr := h.Header(ref)
		if !h.isLiveHeader(hdr) {
			panic(fmt.Sprintf("heap: VerifyHeap reachable ref %#x (kind=%d) is not live (flags=%#x, liveColor=%d)", ref, hdr.Kind, hdr.Flags, h.liveColor))
		}
		if !hdr.IsLarge() && hdr.Color() != ColorImmortal {
			addr := h.cage.addrOf(ref)
			off := addr & BlockMask
			blkHdr := (*blockHeader)(unsafe.Add(h.cage.ptrAt(ref), -int(off)))
			first := int(off >> h.lineShift)
			last := int((off + uintptr(sz) - 1) >> h.lineShift)
			if h.cfg.PaperMarking && sz <= uint64(h.lineSize) {
				if blkHdr.lineMarks[first] == 0 {
					panic(fmt.Sprintf("heap: VerifyHeap live ref %#x line %d unmarked", ref, first))
				}
			} else {
				for l := first; l <= last; l++ {
					if blkHdr.lineMarks[l] == 0 {
						panic(fmt.Sprintf("heap: VerifyHeap live ref %#x line %d unmarked (range %d..%d)", ref, l, first, last))
					}
				}
			}
		}
		if hdr.HasExtern() {
			handle := h.externHandleOf(ref, hdr)
			if handle == 0 || int(handle) >= len(h.externs.slots) || !h.externs.slots[handle].InUse {
				panic(fmt.Sprintf("heap: VerifyHeap live ref %#x (kind=%d flags=%#x aux16=%#x) has dead extern handle %d (slots=%d)",
					ref, hdr.Kind, hdr.Flags, hdr.Aux16, handle, len(h.externs.slots)))
			}
		}
		seen[ref] = true
		if hdr.Kind == KindEphemeronTable {
			ephs = append(ephs, ref)
			return
		}
		work = append(work, ref)
	}

	v := &Visitor{
		h:          h,
		isMajor:    true,
		onVisitRef: mark,
	}
	h.verifyRecordSeen = make(map[recordRef]bool, 32)
	h.verifyRecordWork = h.verifyRecordWork[:0]
	defer func() {
		h.verifyRecordSeen = nil
		h.verifyRecordWork = h.verifyRecordWork[:0]
	}()
	for _, st := range h.stacks {
		st.prepareAndTrace(v, false)
	}
	h.prepareAndTraceHandles(v, false)
	h.traceHostRoots(v)
	for i := 0; i < h.tempRootLen; i++ {
		v.VisitRef(h.tempRoots[i])
	}
	for i := 0; i < h.tempRecordLen; i++ {
		rr := h.tempRecords[i]
		v.VisitRecord(rr.table, rr.id)
	}
	if h.TraceRoots != nil {
		h.TraceRoots(v)
	}
	h.traceNewTracedRefsMinor(v)
	drain := func() {
		for len(work) > 0 || len(h.verifyRecordWork) > 0 {
			for len(work) > 0 {
				n := len(work) - 1
				ref := work[n]
				work = work[:n]
				h.scan(ref, v)
			}
			for len(h.verifyRecordWork) > 0 {
				n := len(h.verifyRecordWork) - 1
				rr := h.verifyRecordWork[n]
				h.verifyRecordWork = h.verifyRecordWork[:n]
				s := &h.records[rr.table].slots[rr.id]
				if s.inUse && s.rec != nil {
					s.rec.TraceRecord(v)
				}
			}
		}
	}
	drain()

	for len(ephs) > 0 {
		before := len(seen)
		for _, tbl := range ephs {
			va := h.ValueArrayHeader(tbl)
			pairs := va.InitLen / 2
			base := unsafe.Add(h.cage.ptrAt(tbl), ValueArrayHdrSize)
			for i := uint32(0); i < pairs; i++ {
				k := *(*Value)(unsafe.Add(base, uintptr(2*i)*ValueSize))
				if k.IsHeapRef() && seen[k.Ref()] {
					val := *(*Value)(unsafe.Add(base, uintptr(2*i+1)*ValueSize))
					if val.IsHeapRef() {
						mark(val.Ref())
					}
				}
			}
		}
		drain()
		if len(seen) == before {
			break
		}
	}
}
