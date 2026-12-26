//go:build quickjs_heaprecord

package vm

import (
	"runtime"
	"unsafe"
	"weak"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/heap/replay"
)

const heapRecordEnabled = true

// activeHeapRecorder is set only while recording a benchmark trace in a
// dedicated -tags quickjs_heaprecord binary.
var (
	activeHeapRuntime  *Runtime
	activeHeapRecorder *HeapRecorder
)

type recObj struct {
	weak       weak.Pointer[Object]
	id         uint32
	inlineCap  uint8
	propStore  uint32
	propCap    uint32
	elemsStore uint32
	elemsCap   uint32
	elemsLen   uint32
	valsSnap   []uint32
	elemsSnap  []uint32
}

type recStr struct {
	weak   weak.Pointer[String]
	id     uint32
	isRope bool
}

type recUpv struct {
	weak weak.Pointer[upvalue]
	id   uint32
	snap uint32
}

// HeapRecorder records allocations, reference stores, safepoint roots, and
// periodic live-object cross-checks from main's execution into a replay.Trace.
type HeapRecorder struct {
	r              *Runtime
	tr             *replay.Trace
	nextID         uint32
	intervalAllocs uint64
	allocsSinceChk uint64
	stepsSinceSafe uint64
	allocsSinceSaf uint64
	missedEdges    uint64

	objs       map[uintptr]*recObj
	strs       map[uintptr]*recStr
	upvals     map[uintptr]*recUpv
	openUpvs   []*upvalue // upvalues currently open (u.slot != &u.closed)
	constRoots []uint32   // immortal/template constant IDs
	constVals  []Value    // corresponding VM Values for SnapshotLive parity
	constSeen  map[uint32]struct{}

	// Reusable scratch slices for root snapshots.
	rootBuf  []uint32
	rootSeen map[uint32]struct{}
}

// StartHeapRecord attaches a HeapRecorder to r, forcing the Go register
// interpreter (r.runNative = false) so every instruction passes through runReg.
func StartHeapRecord(r *Runtime, name string, intervalAllocs uint64) *HeapRecorder {
	r.runNative = false
	rec := &HeapRecorder{
		r:              r,
		tr:             &replay.Trace{Name: name},
		nextID:         1,
		intervalAllocs: intervalAllocs,
		objs:           make(map[uintptr]*recObj, 65536),
		strs:           make(map[uintptr]*recStr, 65536),
		upvals:         make(map[uintptr]*recUpv, 8192),
		constSeen:      make(map[uint32]struct{}, 1024),
		rootSeen:       make(map[uint32]struct{}, 1024),
	}
	activeHeapRuntime = r
	activeHeapRecorder = rec
	// Seed existing reachable realm/global objects so mutations to globals
	// during the benchmark have known owners, then mark the start of timed Run.
	rec.seedLiveGraph()
	rec.emitRootsAndSafepoint()
	rec.tr.AddEvent(replay.Event{Op: replay.OpStartTiming})
	return rec
}

// Finish detaches the recorder and returns the completed Trace.
func (rec *HeapRecorder) Finish() *replay.Trace {
	if activeHeapRecorder == rec {
		activeHeapRecorder = nil
		activeHeapRuntime = nil
	}
	return rec.tr
}

// MissedEdges returns the number of edges discovered during interval walks
// that were not already observed at store sites (should be 0).
func (rec *HeapRecorder) MissedEdges() uint64 { return rec.missedEdges }

func (rec *HeapRecorder) allocID() uint32 {
	id := rec.nextID
	rec.nextID++
	rec.allocsSinceChk++
	rec.allocsSinceSaf++
	return id
}

func (rec *HeapRecorder) valueTargetID(v Value) uint32 {
	if v.ref == nil {
		return 0
	}
	if v.IsObject() {
		return rec.ensureObject(v.Object())
	}
	if v.isTag(KindString) {
		return rec.ensureString(v.String())
	}
	return 0
}

func (rec *HeapRecorder) ensureString(s *String) uint32 {
	if s == nil || s == emptyString {
		return 0
	}
	p := uintptr(unsafe.Pointer(s))
	if rs, ok := rec.strs[p]; ok && rs.weak.Value() == s {
		if rs.isRope && s.left == nil {
			rs.isRope = false
			rec.tr.AddEvent(replay.Event{Op: replay.OpFlattenCons, A: rs.id})
		}
		return rs.id
	}
	if s.left != nil {
		leftID := rec.ensureString(s.left)
		rightID := rec.ensureString(s.rightSide())
		id := rec.allocID()
		rec.strs[p] = &recStr{weak: weak.Make(s), id: id, isRope: true}
		rec.tr.AddEvent(replay.Event{
			Op: replay.OpAllocConsString,
			A:  id,
			B:  leftID,
			C:  rightID,
			D:  uint32(s.length),
		})
		return id
	}
	id := rec.allocID()
	rec.strs[p] = &recStr{weak: weak.Make(s), id: id}
	n := uint32(len(s.s))
	if n > 1<<24 {
		n = 1 << 24
	}
	rec.tr.AddEvent(replay.Event{
		Op: replay.OpAllocString,
		A:  id,
		B:  n,
	})
	return id
}

func (rec *HeapRecorder) ensureUpval(u *upvalue) uint32 {
	if u == nil {
		return 0
	}
	p := uintptr(unsafe.Pointer(u))
	if ru, ok := rec.upvals[p]; ok && ru.weak.Value() == u {
		return ru.id
	}
	id := rec.allocID()
	ru := &recUpv{weak: weak.Make(u), id: id}
	rec.upvals[p] = ru
	if u.slot != nil && u.slot != &u.closed {
		rec.openUpvs = append(rec.openUpvs, u)
	}
	var tid uint32
	if u.slot != nil {
		tid = rec.valueTargetID(*u.slot)
	}
	ru.snap = tid
	rec.tr.AddEvent(replay.Event{
		Op: replay.OpAllocCell,
		A:  id,
		B:  tid,
	})
	return id
}

// syncOpenUpvals flushes any writes made to captured local variables in their
// owning frames (which mutate *u.slot without executing RSetUpval) and retires
// upvalues once closed.
func (rec *HeapRecorder) syncOpenUpvals() {
	if len(rec.openUpvs) == 0 {
		return
	}
	w := 0
	for _, u := range rec.openUpvs {
		rec.syncUpval(u)
		if u.slot != nil && u.slot != &u.closed {
			rec.openUpvs[w] = u
			w++
		}
	}
	clear(rec.openUpvs[w:])
	rec.openUpvs = rec.openUpvs[:w]
}

func (rec *HeapRecorder) syncUpval(u *upvalue) {
	if u == nil {
		return
	}
	p := uintptr(unsafe.Pointer(u))
	ru, ok := rec.upvals[p]
	if !ok || ru.weak.Value() != u {
		rec.ensureUpval(u)
		return
	}
	var tid uint32
	if u.slot != nil {
		tid = rec.valueTargetID(*u.slot)
	}
	if ru.snap != tid {
		ru.snap = tid
		rec.tr.AddEvent(replay.Event{
			Op: replay.OpStoreCell,
			A:  ru.id,
			B:  tid,
		})
	}
}

func (rec *HeapRecorder) ensureObject(o *Object) uint32 {
	if o == nil || o == absentHolder {
		return 0
	}
	p := uintptr(unsafe.Pointer(o))
	if ro, ok := rec.objs[p]; ok && ro.weak.Value() == o {
		return ro.id
	}

	id := rec.allocID()
	vals := o.vals()
	var inlineCap uint8
	if len(vals) <= 12 {
		inlineCap = uint8(len(vals))
		if int(o.valc) > int(inlineCap) && o.valc <= 12 {
			inlineCap = uint8(o.valc)
		}
	} else {
		inlineCap = 4
	}
	ro := &recObj{
		weak:      weak.Make(o),
		id:        id,
		inlineCap: inlineCap,
	}
	// Insert into map BEFORE recursing into children to break cycles.
	rec.objs[p] = ro

	switch {
	case o.class == ClassArray:
		if ro.inlineCap > 4 {
			ro.inlineCap = 2
		}
		rec.tr.AddEvent(replay.Event{Op: replay.OpAllocArray, A: id, Aux8: ro.inlineCap})
	case o.class == ClassFunction:
		var caps uint16
		var upvs []*upvalue
		if fd, ok := o.dataOf().(*funcData); ok && fd != nil && fd.closure != nil {
			upvs = fd.closure.upvalues
			if len(upvs) > 0xffff {
				caps = 0xffff
			} else {
				caps = uint16(len(upvs))
			}
		}
		if ro.inlineCap > 4 {
			ro.inlineCap = 2
		}
		rec.tr.AddEvent(replay.Event{Op: replay.OpAllocFunction, A: id, Aux8: ro.inlineCap, B: uint32(caps)})
		for i := 0; i < int(caps); i++ {
			cid := rec.ensureUpval(upvs[i])
			if cid != 0 {
				rec.tr.AddEvent(replay.Event{Op: replay.OpStoreCapture, A: id, B: uint32(i), C: cid})
			}
		}
	case o.flags&objHasData != 0 || o.flags&objHasExt != 0:
		if ro.inlineCap > 4 {
			ro.inlineCap = 2
		}
		var extBytes uint64
		if ab, ok := o.dataOf().(*arrayBufferData); ok && ab != nil {
			extBytes = uint64(len(ab.bytes))
		}
		rec.tr.AddEvent(replay.Event{
			Op:      replay.OpAllocExtern,
			A:       id,
			Aux8:    ro.inlineCap,
			B:       uint32(heap.ExternGoHeap),
			Extra64: extBytes,
		})
	default:
		if ro.inlineCap < 2 && len(vals) <= 2 {
			ro.inlineCap = 2
		}
		rec.tr.AddEvent(replay.Event{Op: replay.OpAllocObject, A: id, Aux8: ro.inlineCap})
	}

	rec.syncObjectFull(o, ro)
	return id
}

func (rec *HeapRecorder) syncObjectFull(o *Object, ro *recObj) {
	// 1. Property values (inline or out-of-line PropStore).
	vals := o.vals()
	if len(vals) > 0 {
		if len(vals) > int(ro.inlineCap) {
			needCap := uint32(cap(vals))
			if needCap < uint32(len(vals)) {
				needCap = uint32(len(vals))
			}
			if ro.propStore == 0 || needCap > ro.propCap {
				storeID := rec.allocID()
				ro.propStore = storeID
				ro.propCap = needCap
				rec.tr.AddEvent(replay.Event{
					Op:   replay.OpAllocValueArray,
					A:    storeID,
					B:    needCap,
					Aux8: uint8(heap.KindPropStore),
				})
				rec.tr.AddEvent(replay.Event{
					Op: replay.OpSetPropStore,
					A:  ro.id,
					B:  storeID,
				})
				// Force re-emitting all slots into the fresh PropStore.
				ro.valsSnap = ro.valsSnap[:0]
			}
		}
		if len(ro.valsSnap) < len(vals) {
			grow := make([]uint32, len(vals))
			copy(grow, ro.valsSnap)
			ro.valsSnap = grow
		}
		for i, v := range vals {
			tid := rec.valueTargetID(v)
			if ro.valsSnap[i] != tid {
				ro.valsSnap[i] = tid
				if ro.propStore != 0 {
					rec.tr.AddEvent(replay.Event{
						Op: replay.OpStoreProp,
						A:  ro.id,
						B:  ro.propStore,
						C:  uint32(i),
						D:  tid,
					})
				} else {
					rec.tr.AddEvent(replay.Event{
						Op: replay.OpStoreInline,
						A:  ro.id,
						B:  uint32(i),
						C:  tid,
					})
				}
			}
		}
		if len(ro.valsSnap) > len(vals) {
			for i := len(vals); i < len(ro.valsSnap); i++ {
				if ro.valsSnap[i] != 0 {
					ro.valsSnap[i] = 0
					if ro.propStore != 0 {
						rec.tr.AddEvent(replay.Event{Op: replay.OpStoreProp, A: ro.id, B: ro.propStore, C: uint32(i), D: 0})
					} else {
						rec.tr.AddEvent(replay.Event{Op: replay.OpStoreInline, A: ro.id, B: uint32(i), C: 0})
					}
				}
			}
			ro.valsSnap = ro.valsSnap[:len(vals)]
		}
	} else if len(ro.valsSnap) > 0 {
		for i := range ro.valsSnap {
			if ro.valsSnap[i] != 0 {
				ro.valsSnap[i] = 0
				if ro.propStore != 0 {
					rec.tr.AddEvent(replay.Event{Op: replay.OpStoreProp, A: ro.id, B: ro.propStore, C: uint32(i), D: 0})
				} else {
					rec.tr.AddEvent(replay.Event{Op: replay.OpStoreInline, A: ro.id, B: uint32(i), C: 0})
				}
			}
		}
		ro.valsSnap = ro.valsSnap[:0]
	}

	// 2. Dense elements backing store (ValueArray).
	elems := o.elemsOf()
	if len(elems) > 0 || ro.elemsStore != 0 {
		curCap := uint32(cap(elems))
		curLen := uint32(len(elems))
		if curCap > ro.elemsCap {
			storeID := rec.allocID()
			ro.elemsStore = storeID
			ro.elemsCap = curCap
			ro.elemsLen = curLen
			rec.tr.AddEvent(replay.Event{
				Op:   replay.OpAllocValueArray,
				A:    storeID,
				B:    curCap,
				Aux8: uint8(heap.KindValueArray),
			})
			rec.tr.AddEvent(replay.Event{
				Op: replay.OpSetElems,
				A:  ro.id,
				B:  storeID,
				C:  curLen,
			})
			ro.elemsSnap = make([]uint32, curLen)
			for i, v := range elems {
				tid := rec.valueTargetID(v)
				ro.elemsSnap[i] = tid
				if tid != 0 {
					rec.tr.AddEvent(replay.Event{
						Op: replay.OpStoreElem,
						A:  storeID,
						B:  uint32(i),
						C:  tid,
					})
				}
			}
		} else if ro.elemsStore != 0 {
			if curLen < ro.elemsLen {
				rec.tr.AddEvent(replay.Event{
					Op: replay.OpTruncate,
					A:  ro.elemsStore,
					B:  curLen,
				})
				ro.elemsSnap = ro.elemsSnap[:curLen]
				ro.elemsLen = curLen
			} else if curLen > uint32(len(ro.elemsSnap)) {
				grow := make([]uint32, curLen)
				copy(grow, ro.elemsSnap)
				ro.elemsSnap = grow
				ro.elemsLen = curLen
			}
			for i, v := range elems {
				tid := rec.valueTargetID(v)
				if ro.elemsSnap[i] != tid {
					ro.elemsSnap[i] = tid
					rec.tr.AddEvent(replay.Event{
						Op: replay.OpStoreElem,
						A:  ro.elemsStore,
						B:  uint32(i),
						C:  tid,
					})
				}
			}
		}
	}
}

func (rec *HeapRecorder) syncObject(o *Object) {
	if o == nil || o == absentHolder {
		return
	}
	p := uintptr(unsafe.Pointer(o))
	ro, ok := rec.objs[p]
	if !ok || ro.weak.Value() != o {
		rec.ensureObject(o)
		return
	}
	rec.syncObjectFull(o, ro)
}

func (rec *HeapRecorder) syncElemIndex(o *Object, idx int) {
	if o == nil || o == absentHolder {
		return
	}
	p := uintptr(unsafe.Pointer(o))
	ro, ok := rec.objs[p]
	if !ok || ro.weak.Value() != o {
		rec.ensureObject(o)
		return
	}
	elems := o.elemsOf()
	if uint32(cap(elems)) > ro.elemsCap || idx < 0 || idx >= len(elems) || ro.elemsStore == 0 {
		rec.syncObjectFull(o, ro)
		return
	}
	if uint32(len(elems)) > uint32(len(ro.elemsSnap)) {
		grow := make([]uint32, len(elems))
		copy(grow, ro.elemsSnap)
		ro.elemsSnap = grow
		ro.elemsLen = uint32(len(elems))
	}
	tid := rec.valueTargetID(elems[idx])
	if ro.elemsSnap[idx] != tid {
		ro.elemsSnap[idx] = tid
		rec.tr.AddEvent(replay.Event{
			Op: replay.OpStoreElem,
			A:  ro.elemsStore,
			B:  uint32(idx),
			C:  tid,
		})
	}
}

func (rec *HeapRecorder) observeVal(v Value) {
	if v.ref == nil {
		return
	}
	if v.IsObject() {
		rec.ensureObject(v.Object())
	} else if v.isTag(KindString) {
		rec.ensureString(v.String())
	}
}

func (rec *HeapRecorder) addConstVal(v Value) {
	id := rec.valueTargetID(v)
	if id == 0 {
		return
	}
	if _, ok := rec.constSeen[id]; !ok {
		rec.constSeen[id] = struct{}{}
		rec.constRoots = append(rec.constRoots, id)
		rec.constVals = append(rec.constVals, v)
	}
}

func (rec *HeapRecorder) addConstStr(s *String) {
	if s == nil || s == emptyString {
		return
	}
	id := rec.ensureString(s)
	if id == 0 {
		return
	}
	if _, ok := rec.constSeen[id]; !ok {
		rec.constSeen[id] = struct{}{}
		rec.constRoots = append(rec.constRoots, id)
		rec.constVals = append(rec.constVals, Str(s))
	}
}

func (rec *HeapRecorder) seedLiveGraph() {
	r := rec.r
	if r.Realm != nil {
		rec.ensureObject(r.Realm.global)
		rec.observeVal(r.Realm.globalThis)
		rec.ensureObject(r.Realm.globalLex)
	}
	// Seed cached/immortal runtime strings (matching 10B immortal/template roots)
	// so reusing a cached *String pointer across major collections never resurrects a dead Ref.
	if r.charStrings != nil {
		for _, s := range r.charStrings {
			rec.addConstStr(s)
		}
	}
	if r.intStrings != nil {
		for _, s := range r.intStrings {
			rec.addConstStr(s)
		}
	}
	if r.latin1Strings != nil {
		for _, s := range r.latin1Strings {
			rec.addConstStr(s)
		}
	}
	for _, s := range r.typeofStrs {
		rec.addConstStr(s)
	}
	for _, s := range r.strConsts {
		rec.addConstStr(s.Value())
	}
	for i := 0; i < r.stackTop && i < len(r.stack); i++ {
		rec.observeVal(r.stack[i])
	}
}

func (rec *HeapRecorder) collectRoots() []uint32 {
	r := rec.r
	rec.rootBuf = rec.rootBuf[:0]
	clear(rec.rootSeen)
	add := func(id uint32) {
		if id == 0 {
			return
		}
		if _, dup := rec.rootSeen[id]; !dup {
			rec.rootSeen[id] = struct{}{}
			rec.rootBuf = append(rec.rootBuf, id)
		}
	}
	if r.Realm != nil {
		add(rec.ensureObject(r.Realm.global))
		add(rec.valueTargetID(r.Realm.globalThis))
		add(rec.ensureObject(r.Realm.globalLex))
	}
	for _, id := range rec.constRoots {
		add(id)
	}
	for i := 0; i < r.stackTop && i < len(r.stack); i++ {
		add(rec.valueTargetID(r.stack[i]))
	}
	for d := 0; d < r.frameDepth; d++ {
		f := r.frameAt(d)
		if f.cl != nil {
			for _, u := range f.cl.upvalues {
				add(rec.ensureUpval(u))
			}
		}
	}
	return rec.rootBuf
}

func (rec *HeapRecorder) emitRootsAndSafepoint() {
	rec.syncOpenUpvals()
	roots := rec.collectRoots()
	rec.tr.AddSetRoots(roots)
	rec.tr.AddEvent(replay.Event{Op: replay.OpSafepoint})
	rec.stepsSinceSafe = 0
	rec.allocsSinceSaf = 0
}

// SnapshotLive walks the live JS graph reachable from the same roots as the
// replay, verifies no edges were missed, and emits an OpLiveCheck event.
func (rec *HeapRecorder) SnapshotLive() (liveCount uint64, missed uint64) {
	rec.syncOpenUpvals()
	r := rec.r
	roots := rec.collectRoots()
	rec.tr.AddSetRoots(roots)

	// Walk live objects/strings/upvalues reachable from r's roots using exact
	// heap object semantics (counting each Object, PropStore, ValueArray,
	// String, and Upvalue Cell once).
	seenObj := make(map[uintptr]struct{}, 4096)
	seenStr := make(map[uintptr]struct{}, 4096)
	seenUpv := make(map[uintptr]struct{}, 1024)
	var objWork []*Object
	var strWork []*String

	addObj := func(o *Object) {
		if o == nil || o == absentHolder {
			return
		}
		p := uintptr(unsafe.Pointer(o))
		if _, ok := seenObj[p]; !ok {
			seenObj[p] = struct{}{}
			objWork = append(objWork, o)
		}
	}
	addStr := func(s *String) {
		if s == nil || s == emptyString {
			return
		}
		p := uintptr(unsafe.Pointer(s))
		if _, ok := seenStr[p]; !ok {
			seenStr[p] = struct{}{}
			strWork = append(strWork, s)
		}
	}
	addVal := func(v Value) {
		if v.ref == nil {
			return
		}
		if v.IsObject() {
			addObj(v.Object())
		} else if v.isTag(KindString) {
			addStr(v.String())
		}
	}

	if r.Realm != nil {
		addObj(r.Realm.global)
		addVal(r.Realm.globalThis)
		addObj(r.Realm.globalLex)
	}
	for _, v := range rec.constVals {
		addVal(v)
	}
	for i := 0; i < r.stackTop && i < len(r.stack); i++ {
		addVal(r.stack[i])
	}
	for d := 0; d < r.frameDepth; d++ {
		f := r.frameAt(d)
		if f.cl != nil {
			for _, u := range f.cl.upvalues {
				if u != nil {
					p := uintptr(unsafe.Pointer(u))
					if _, ok := seenUpv[p]; !ok {
						seenUpv[p] = struct{}{}
						if u.slot != nil {
							addVal(*u.slot)
						}
					}
				}
			}
		}
	}

	var count uint64
	for len(objWork) > 0 || len(strWork) > 0 {
		if len(objWork) > 0 {
			o := objWork[len(objWork)-1]
			objWork = objWork[:len(objWork)-1]
			p := uintptr(unsafe.Pointer(o))
			ro, known := rec.objs[p]
			if !known || ro.weak.Value() != o {
				rec.missedEdges++
				missed++
				rec.ensureObject(o)
				ro = rec.objs[p]
			} else {
				// Check whether any edge on o changed without being recorded.
				beforeEvents := len(rec.tr.Events)
				rec.syncObjectFull(o, ro)
				if len(rec.tr.Events) > beforeEvents {
					delta := uint64(len(rec.tr.Events) - beforeEvents)
					rec.missedEdges += delta
					missed += delta
				}
			}
			count++ // the Object itself
			if ro.propStore != 0 {
				count++ // its out-of-line PropStore
			}
			if ro.elemsStore != 0 {
				count++ // its dense ValueArray
			}
			for _, v := range o.vals() {
				addVal(v)
			}
			for _, v := range o.elemsOf() {
				addVal(v)
			}
			if o.class == ClassFunction {
				if fd, ok := o.dataOf().(*funcData); ok && fd != nil && fd.closure != nil {
					for _, u := range fd.closure.upvalues {
						if u != nil {
							up := uintptr(unsafe.Pointer(u))
							if _, ok := seenUpv[up]; !ok {
								seenUpv[up] = struct{}{}
								rec.syncUpval(u)
								if u.slot != nil {
									addVal(*u.slot)
								}
							}
						}
					}
				}
			}
		} else {
			s := strWork[len(strWork)-1]
			strWork = strWork[:len(strWork)-1]
			rec.ensureString(s)
			count++
			if s.left != nil {
				addStr(s.left)
				addStr(s.rightSide())
			}
		}
	}
	count += uint64(len(seenUpv))

	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	rec.tr.AddLiveCheck(count, 0, ms.HeapInuse)
	rec.allocsSinceChk = 0
	return count, missed
}

func (r *Runtime) heapRecStep(st *regState, regs *[1 << 16]Value, w bytecode.RInstr, prevPC, nextPC int) {
	if r != activeHeapRuntime || activeHeapRecorder == nil {
		return
	}
	rec := activeHeapRecorder
	op := w.Op()

	switch op {
	case bytecode.RLoadConst:
		rec.addConstVal(regs[w.A()])

	case bytecode.RNewObject, bytecode.RNewObjectLit,
		bytecode.RNewArray, bytecode.RNewArrayK, bytecode.RNewArrayE,
		bytecode.RClosureW, bytecode.RNewRegExp, bytecode.RArguments,
		bytecode.RRestParam, bytecode.RObjectRest, bytecode.RIterRest,
		bytecode.RTemplateObject, bytecode.RNewClass,
		bytecode.RAdd, bytecode.RConcat, bytecode.RStrPart,
		bytecode.RStrFreeze, bytecode.RAppend, bytecode.RToString,
		bytecode.RApplyArgs, bytecode.RCallSpread, bytecode.RSuperCall,
		bytecode.RSuperForward, bytecode.RSuperSpread:
		rec.observeVal(regs[w.A()])
		rec.syncOpenUpvals()

	case bytecode.RCallW, bytecode.RCallWT, bytecode.RCallMW, bytecode.RCallMWT, bytecode.RNewW:
		rec.observeVal(regs[w.B()])
		if callee := regs[w.A()]; callee.IsObject() {
			rec.syncObject(callee.Object())
		}
		if recv := regs[w.A()+1]; recv.IsObject() {
			rec.syncObject(recv.Object())
		}
		argc := int(w.X())
		baseArg := int(w.A()) + 2
		for i := 0; i < argc && baseArg+i < 65536; i++ {
			if arg := regs[baseArg+i]; arg.IsObject() {
				rec.syncObject(arg.Object())
			}
		}
		rec.syncOpenUpvals()

	case bytecode.RSetProp, bytecode.RDefineField, bytecode.RSetPrivate,
		bytecode.RAddProp, bytecode.RAddPropI,
		bytecode.RArrayPush, bytecode.RArraySpread,
		bytecode.RCopyDataProps, bytecode.RDefineIndex,
		bytecode.RDefineMethod, bytecode.RSetFieldInit,
		bytecode.RSuperSet, bytecode.RSuperSetIndex:
		if obj := regs[w.A()]; obj.IsObject() {
			rec.syncObject(obj.Object())
		}

	case bytecode.RSetIndex:
		if obj := regs[w.A()]; obj.IsObject() {
			key := regs[w.B()]
			if key.IsNumber() {
				f := key.Number()
				idx := int(f)
				if float64(idx) == f && idx >= 0 {
					rec.syncElemIndex(obj.Object(), idx)
					break
				}
			}
			rec.syncObject(obj.Object())
		}

	case bytecode.RSetIndexI:
		if obj := regs[w.A()]; obj.IsObject() {
			rec.syncElemIndex(obj.Object(), int(w.B()))
		}

	case bytecode.RAddIndex, bytecode.RAddIndexK, bytecode.RAddIndexI:
		if obj := regs[w.A()]; obj.IsObject() {
			rec.syncObject(obj.Object())
		}

	case bytecode.RDelete:
		if obj := regs[w.B()]; obj.IsObject() {
			rec.syncObject(obj.Object())
		}

	case bytecode.RSetUpval, bytecode.RSetUpvalCheck:
		if st.cl != nil && int(w.BC()) < len(st.cl.upvalues) {
			rec.syncUpval(st.cl.upvalues[w.BC()])
		}

	case bytecode.RSetGlobal, bytecode.RDefineGlobalVar, bytecode.RDefineGlobalFunc, bytecode.RInitGlobalLex:
		if r.Realm != nil {
			rec.syncObject(r.Realm.global)
			rec.syncObject(r.Realm.globalLex)
		}

	case bytecode.RCloseRegs, bytecode.RRet, bytecode.RRetUndef:
		rec.syncOpenUpvals()
	}

	rec.stepsSinceSafe++
	if rec.allocsSinceSaf >= 512 || (nextPC <= prevPC && rec.stepsSinceSafe >= 2048) {
		rec.emitRootsAndSafepoint()
	}
	if rec.intervalAllocs > 0 && rec.allocsSinceChk >= rec.intervalAllocs {
		rec.SnapshotLive()
	}
}
