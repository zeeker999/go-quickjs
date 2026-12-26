//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
)

// Engine-heap GC root tracing and weak sweeping for JIT structures
// (docs/engine-heap-design.md, "Maps of native frames", "Background
// compiles", "Compiled code").

// jitRememberObj and jitElemBarrier are non-collecting StickyImmix barrier
// trampolines jumped to by JIT-compiled code (jit_heap_{amd64,arm64}.s).
func jitRememberObj()
func jitRememberObjAddr() uintptr
func jitElemBarrier()
func jitElemBarrierAddr() uintptr

//go:nocheckptr
func jitRememberObjGo(ctx *abi.Context, owner uint64) {
	r := (*Runtime)(ctx.Host)
	r.heap.RememberOwner(heap.Ref(owner))
}

//go:nocheckptr
func jitElemBarrierGo(ctx *abi.Context, store, idx uint64) {
	r := (*Runtime)(ctx.Host)
	r.heap.ElementBarrierRef(heap.Ref(store), uint32(idx))
}

// traceJIT visits engine-heap values held in s's JIT global cells.
func (s *shape) traceJIT(v *heap.Visitor) {
	if s == nil || s.side == nil || s.side.globals == nil {
		return
	}
	for _, c := range s.side.globals.cells {
		if c != nil {
			v.VisitValue(c.value.HeapValue())
		}
	}
}

// traceJIT visits engine-heap values and objects held in re's JIT realm fields.
func (re *Realm) traceJIT(r *Runtime, v *heap.Visitor) {
	if re == nil {
		return
	}
	var s *jitState
	if r != nil {
		s = r.jit
	}
	v.VisitValue(re.jitCharCodeAt.HeapValue())
	v.VisitValue(re.jitFromCharCode.HeapValue())
	v.VisitValue(re.jitSubstring.HeapValue())
	v.VisitValue(re.jitSlice.HeapValue())
	v.VisitValue(re.jitSubstr.HeapValue())
	v.VisitValue(re.jitCharAt.HeapValue())
	for _, o := range re.jitLoops {
		visitObjRef(v, o)
	}
	for _, o := range re.jitTypedLoops {
		visitObjRef(v, o)
	}
	visitObjRef(v, re.jitTypedSpecies)
	visitObjRef(v, re.jitParseInt)
	visitObjRef(v, re.jitBigToString)
	for _, o := range re.jitSearches {
		visitObjRef(v, o)
	}
	for _, o := range re.jitMapNexts {
		visitObjRef(v, o)
	}
	visitObjRef(v, re.strSearchFn)
	if re.rx != nil {
		visitObjRef(v, re.rx.dummy)
		if re.rx.initShape != nil && re.rx.initShape.recordID != 0 {
			v.VisitRecord(heap.RecordShape, re.rx.initShape.recordID)
		}
		for i := range re.rx.matchPools {
			traceObjectPool(s, v, &re.rx.matchPools[i])
		}
		for i := range re.rx.arrPools {
			traceObjectPool(s, v, &re.rx.arrPools[i])
		}
		for i := range re.rx.groupsPools {
			traceObjectPool(s, v, &re.rx.groupsPools[i])
		}
	}
}

// traceJIT visits strong engine-heap roots owned by cc's installed, cached,
// parked, OSR, and learned JIT state.
func (cc *closureCode) traceJIT(r *Runtime, v *heap.Visitor) {
	if cc == nil {
		return
	}
	var s *jitState
	if r != nil {
		s = r.jit
	}
	if cc.jitReg != nil {
		traceJITRegEntryStrong(s, v, cc.jitReg)
	}
	if s == nil || cc.jitRegKey == (jitKey{}) {
		return
	}
	if e := s.regCache[cc.jitRegKey]; e != nil && e != cc.jitReg {
		traceJITRegEntryStrong(s, v, e)
	}
	if e := s.regParked[cc.jitRegKey]; e != nil && e != cc.jitReg {
		traceJITRegEntryStrong(s, v, e)
	}
	if l := s.regLearned[cc.jitRegKey]; l != nil {
		if v.IsMajor() {
			l.majorTraceGen = s.majorTraceGen
		}
		traceJITLearnedStrong(s, v, l.jitLearned)
		for _, osr := range l.osr {
			if osr != nil && osr != cc.jitReg {
				traceJITRegEntryStrong(s, v, osr)
			}
		}
	}
}

// sweepJITWeak sweeps weak engine-heap references in cc's JIT call feedback
// and learning.
func (cc *closureCode) sweepJITWeak(isMajor bool, isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) {
	if cc == nil {
		return
	}
	isLive32 := func(id uint32) bool { return isLive(heap.Ref(id)) }
	for i := range cc.jitCallFB {
		for j := range cc.jitCallFB[i].targets {
			t := &cc.jitCallFB[i].targets[j]
			if t.obj.sweep(isLive32) {
				t.cl.kill()
			} else {
				t.cl.sweep(isLive32)
			}
		}
	}
	if cc.jitReg == nil {
		return
	}
	sweepJITRegEntryWeak(cc.jitReg, isMajor, isLive, isRecordLive)
}

// traceObjectPool visits metadata roots of pool and drains idle pre-allocated
// objects so GC never promotes unused pooled objects into old gen (which would
// clear FlagLogged and force write-barrier traps on first field initialization).
// Active in-flight fills (pool == s.fillingPool) and recycled upvalue cell
// pools (pool.Cells > 0) keep their entries traced.
func traceObjectPool(s *jitState, v *heap.Visitor, pool *abi.ObjectPool) {
	if pool == nil {
		return
	}
	n := int(pool.Count)
	if n > abi.PoolCapacity {
		n = abi.PoolCapacity
	}
	if n > 0 {
		keep := (s != nil && pool == s.fillingPool) || pool.Cells > 0 ||
			(pool.Source != nil && (*jitPoolSource)(pool.Source).lit != nil)
		if keep {
			for i := 0; i < n; i++ {
				if ref := heap.Ref(pool.Refs[i]); ref != 0 {
					v.VisitRef(ref)
				}
				if pool.Cells > 0 && pool.Objects[i] != nil {
					cells := unsafe.Slice((*upvalue)(pool.Objects[i]), int(pool.Cells))
					for _, u := range cells {
						if u != 0 {
							v.VisitRef(heap.Ref(u))
						}
					}
				}
			}
		} else {
			clear(pool.Refs[:n])
			pool.Count = 0
		}
	}
	if pool.ProtoRef != 0 {
		v.VisitRef(heap.Ref(pool.ProtoRef))
	}
	if pool.Source != nil {
		src := (*jitPoolSource)(pool.Source)
		visitObjRef(v, src.ctor)
		v.VisitValue(src.tmpl.HeapValue())
		visitObjRef(v, src.env)
		visitObjRef(v, src.sample)
		for _, o := range src.samples {
			visitObjRef(v, o)
		}
		visitObjRef(v, src.gen)
		if src.sharedOf != nil {
			if src.sharedOf.recordID != 0 {
				v.VisitRecord(heap.RecordTemplate, src.sharedOf.recordID)
			}
			if int(src.sharedPC) < len(src.sharedOf.ic) {
				visitObjRef(v, src.sharedOf.ic[src.sharedPC].p1)
			}
		}
		if src.root != nil && src.root.recordID != 0 {
			v.VisitRecord(heap.RecordShape, src.root.recordID)
		}
		if src.realm != nil && src.realm.recordID != 0 {
			v.VisitRecord(heap.RecordRealm, src.realm.recordID)
		}
	}
}

// visitJITValue visits val unless it holds the absentHolder sentinel.
func visitJITValue(v *heap.Visitor, val Value) {
	hv := val.HeapValue()
	if hv.IsHeapRef() && hv.Ref() == heap.Ref(absentHolder) {
		return
	}
	v.VisitValue(hv)
}

// traceJITFeedbackStrong visits strong engine-heap roots pinned by fb.
func traceJITFeedbackStrong(s *jitState, v *heap.Visitor, fb *jitFeedback) {
	if fb == nil {
		return
	}
	for _, o := range fb.holders {
		visitObjRef(v, o)
	}
	for _, cell := range fb.cells {
		if cell != nil {
			visitJITValue(v, *cell)
		}
	}
	for i := range fb.cellSlab {
		visitJITValue(v, fb.cellSlab[i])
	}
	for _, pool := range fb.pools {
		traceObjectPool(s, v, pool)
	}
	for _, sh := range fb.shapes {
		if sh != nil && sh.recordID != 0 {
			v.VisitRecord(heap.RecordShape, sh.recordID)
		}
	}
	traceClosure(fb.cl, v)
	for _, cl := range fb.inlined {
		traceClosure(cl, v)
	}
	for _, cl := range fb.regSeen {
		traceClosure(cl, v)
	}
	for _, cl := range fb.made {
		traceClosure(cl, v)
	}
	for _, cl := range fb.linked {
		traceClosure(cl, v)
	}
	for _, rf := range fb.regCallees {
		if rf != nil {
			if rf.fb != nil {
				traceClosure(rf.fb.cl, v)
			}
			if rf.fwd != nil {
				visitObjRef(v, rf.fwd.ctor)
			}
		}
	}
	for i := range fb.virtualRoots {
		if sh := fb.virtualRoots[i].root; sh != nil && sh.recordID != 0 {
			v.VisitRecord(heap.RecordShape, sh.recordID)
		}
		visitObjRef(v, fb.virtualRoots[i].proto)
	}
}

// traceJITLearnedStrong visits strong engine-heap roots owned by l (pools,
// literals, generator steps/makes, and closures kept alive for compiled code).
func traceJITLearnedStrong(s *jitState, v *heap.Visitor, l *jitLearned) {
	if l == nil {
		return
	}
	traceObjectPool(s, v, l.cellsPool)
	for i := range l.literals {
		lit := &l.literals[i]
		traceObjectPool(s, v, lit.pool)
		v.VisitValue(lit.tmpl.HeapValue())
		visitObjRef(v, lit.env)
	}
	for i := range l.madePools {
		traceObjectPool(s, v, l.madePools[i].pool)
	}
	for i := range l.genSteps {
		for _, cl := range l.genSteps[i].cls {
			traceClosure(cl, v)
		}
	}
	for i := range l.genResults {
		traceObjectPool(s, v, l.genResults[i].pool)
	}
	for i := range l.genMakes {
		visitObjRef(v, l.genMakes[i].obj)
		traceObjectPool(s, v, l.genMakes[i].pool)
	}
	for i := range l.creates {
		traceObjectPool(s, v, l.creates[i].pool)
	}
	for i := range l.viaLeaves {
		visitObjRef(v, l.viaLeaves[i].obj)
	}
	for i := range l.nativeCalls {
		traceObjectPool(s, v, l.nativeCalls[i].pool)
	}
	for i := range l.inlines {
		traceObjectPool(s, v, l.inlines[i].pool)
	}
	for i := range l.settling {
		traceObjectPool(s, v, l.settling[i].pool)
	}
}

// traceJITRegEntryStrong visits strong engine-heap roots pinned by e and its
// OSR entries.
func traceJITRegEntryStrong(s *jitState, v *heap.Visitor, e *jitRegEntry) {
	if e == nil {
		return
	}
	if v.IsMajor() && s != nil {
		e.majorTraceGen = s.majorTraceGen
		if e.life != nil {
			e.life.majorTraceGen = s.majorTraceGen
		}
		if e.parked != nil {
			// Parked code holds its targets weakly on major GC so dead objects
			// can be reclaimed; sweepJITWeak marks e.parked.heapDead if any
			// target died.
			if e.life != nil {
				traceJITLearnedStrong(s, v, e.life.jitLearned)
			}
			return
		}
	}
	if e.parked != nil && e.parked.heapDead {
		return
	}
	traceJITFeedbackStrong(s, v, e.keep)
	if e.parked != nil {
		traceJITLearnedStrong(s, v, e.parked.learned)
		for _, sl := range e.parked.slots {
			if sl.kind == jitParkSlotClosure {
				if ptr := sl.w.Value(); ptr != nil {
					traceClosure((*closure)(unsafe.Pointer(ptr)), v)
				}
			}
		}
	}
	if e.life != nil {
		traceJITLearnedStrong(s, v, e.life.jitLearned)
		for _, osr := range e.life.osr {
			if osr != nil && osr != e {
				if v.IsMajor() && s != nil {
					osr.majorTraceGen = s.majorTraceGen
				}
				traceJITFeedbackStrong(s, v, osr.keep)
			}
		}
	}
}

// sweepJITLearnedWeak sweeps weak object references and stale pool samples in l.
func sweepJITLearnedWeak(l *jitLearned, isMajor bool, isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) {
	if l == nil {
		return
	}
	isLive32 := func(id uint32) bool { return isLive(heap.Ref(id)) }
	for i := range l.inlines {
		in := &l.inlines[i]
		if in.obj.sweep(isLive32) {
			in.cl.kill()
		} else {
			in.cl.sweep(isLive32)
		}
		if in.cbObj.sweep(isLive32) {
			in.cb.kill()
		} else {
			in.cb.sweep(isLive32)
		}
		in.proto.sweep(isLive32)
		in.parent.sweep(isLive32)
		in.active.sweep(isLive32)
	}
	for i := range l.nativeCalls {
		in := &l.nativeCalls[i]
		if in.obj.sweep(isLive32) {
			in.cl.kill()
		} else {
			in.cl.sweep(isLive32)
		}
		if in.cbObj.sweep(isLive32) {
			in.cb.kill()
		} else {
			in.cb.sweep(isLive32)
		}
		in.proto.sweep(isLive32)
		in.parent.sweep(isLive32)
		in.active.sweep(isLive32)
	}
	for i := range l.settling {
		in := &l.settling[i]
		if in.obj.sweep(isLive32) {
			in.cl.kill()
		} else {
			in.cl.sweep(isLive32)
		}
		if in.cbObj.sweep(isLive32) {
			in.cb.kill()
		} else {
			in.cb.sweep(isLive32)
		}
		in.proto.sweep(isLive32)
		in.parent.sweep(isLive32)
		in.active.sweep(isLive32)
	}
	for i := range l.literals {
		sweepPoolSourceWeak(l.literals[i].pool, isLive)
		if isMajor {
			sweepObjectPoolMajor(l.literals[i].pool, isLive, isRecordLive)
			if hv := l.literals[i].tmpl.HeapValue(); (hv.IsHeapRef() && !isLive(hv.Ref())) || (hv.IsRecordNumber() && !isRecordLive(hv.Record())) {
				l.literals[i].tmpl = Undefined
			}
			if l.literals[i].env != 0 && !isLive(heap.Ref(l.literals[i].env)) {
				l.literals[i].env = 0
			}
		}
	}
	for i := range l.creates {
		sweepPoolSourceWeak(l.creates[i].pool, isLive)
		if isMajor {
			sweepObjectPoolMajor(l.creates[i].pool, isLive, isRecordLive)
		}
	}
	if isMajor {
		sweepObjectPoolMajor(l.cellsPool, isLive, isRecordLive)
		for i := range l.madePools {
			sweepObjectPoolMajor(l.madePools[i].pool, isLive, isRecordLive)
		}
		for i := range l.genResults {
			sweepObjectPoolMajor(l.genResults[i].pool, isLive, isRecordLive)
		}
		for i := range l.genMakes {
			sweepObjectPoolMajor(l.genMakes[i].pool, isLive, isRecordLive)
			if l.genMakes[i].obj != 0 && !isLive(heap.Ref(l.genMakes[i].obj)) {
				l.genMakes[i].obj = 0
			}
		}
		for i := range l.nativeCalls {
			sweepObjectPoolMajor(l.nativeCalls[i].pool, isLive, isRecordLive)
		}
		for i := range l.inlines {
			sweepObjectPoolMajor(l.inlines[i].pool, isLive, isRecordLive)
		}
		for i := range l.settling {
			sweepObjectPoolMajor(l.settling[i].pool, isLive, isRecordLive)
		}
	}
	if len(l.viaLeaves) > 0 {
		kept := l.viaLeaves[:0]
		for _, vl := range l.viaLeaves {
			if vl.obj != 0 && isLive(heap.Ref(vl.obj)) {
				kept = append(kept, vl)
			}
		}
		clear(l.viaLeaves[len(kept):])
		l.viaLeaves = kept
	}
	sweepJITLearnedPropWeak(l, isMajor, isLive, isRecordLive)
}

func sweepJITDeadObj(o Object, isLive func(heap.Ref) bool) bool {
	return o != 0 && o != absentHolder && !isLive(heap.Ref(o))
}

func sweepJITDeadShape(sh *shape, isMajor bool, isRecordLive func(heap.RecordTable, uint32) bool) bool {
	return isMajor && sh != nil && (sh.recordDead || (sh.recordID != 0 && !isRecordLive(heap.RecordShape, sh.recordID)))
}

func sweepJITCacheDead(c *propCache, isMajor bool, isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) bool {
	if c == nil {
		return false
	}
	return sweepJITDeadShape(c.shape, isMajor, isRecordLive) ||
		sweepJITDeadShape(c.ownShape, isMajor, isRecordLive) ||
		sweepJITDeadShape(c.next, isMajor, isRecordLive) ||
		sweepJITDeadShape(c.s1, isMajor, isRecordLive) ||
		sweepJITDeadShape(c.s2, isMajor, isRecordLive) ||
		sweepJITDeadObj(c.p1, isLive) ||
		sweepJITDeadObj(c.p2, isLive)
}

func sweepJITDeepReadDead(d *jitDeepRead, isMajor bool, isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) bool {
	if sweepJITDeadShape(d.shape, isMajor, isRecordLive) {
		return true
	}
	for _, o := range d.up {
		if sweepJITDeadObj(o, isLive) {
			return true
		}
	}
	for _, sh := range d.shapes {
		if sweepJITDeadShape(sh, isMajor, isRecordLive) {
			return true
		}
	}
	return false
}

func sweepJITDeepAddDead(d *jitDeepAdd, isMajor bool, isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) bool {
	if sweepJITDeadShape(d.from, isMajor, isRecordLive) || sweepJITDeadShape(d.next, isMajor, isRecordLive) {
		return true
	}
	for i := 0; i < int(d.n); i++ {
		if sweepJITDeadObj(d.up[i], isLive) || sweepJITDeadShape(d.shapes[i], isMajor, isRecordLive) {
			return true
		}
	}
	return false
}

func sweepJITAccessorDead(a *jitAccessorCase, isMajor bool, isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) bool {
	if sweepJITDeadShape(a.shape, isMajor, isRecordLive) || sweepJITDeadObj(a.fn, isLive) {
		return true
	}
	for _, o := range a.up {
		if sweepJITDeadObj(o, isLive) {
			return true
		}
	}
	for _, sh := range a.shapes {
		if sweepJITDeadShape(sh, isMajor, isRecordLive) {
			return true
		}
	}
	return false
}

func (p *propPoly) sweepSeenWeak(isMajor bool, isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) bool {
	if p == nil || p.seen == nil {
		return false
	}
	changed := sweepPropSeenWeak(p.seen, isMajor, isLive, isRecordLive)
	if p.seen.n == 0 && !p.seen.prim && len(p.seen.deep) == 0 && len(p.seen.reads) == 0 && len(p.seen.getters) == 0 {
		p.seen = nil
	}
	return changed
}

func sweepPropSeenWeak(seen *propSeen, isMajor bool, isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) bool {
	if seen == nil {
		return false
	}
	changed := false
	n := 0
	for i := 0; i < int(seen.n); i++ {
		e := seen.entries[i]
		if sweepJITCacheDead(&e, isMajor, isLive, isRecordLive) {
			changed = true
			continue
		}
		seen.entries[n] = e
		n++
	}
	for i := n; i < int(seen.n); i++ {
		seen.entries[i] = propCache{}
	}
	seen.n = uint8(n)
	if len(seen.deep) > 0 {
		kept := seen.deep[:0]
		for _, d := range seen.deep {
			if sweepJITDeadShape(d.from, isMajor, isRecordLive) || sweepJITDeadShape(d.next, isMajor, isRecordLive) || sweepJITDeadObj(d.proto, isLive) {
				changed = true
				continue
			}
			kept = append(kept, d)
		}
		clear(seen.deep[len(kept):])
		seen.deep = kept
	}
	if len(seen.reads) > 0 {
		kept := seen.reads[:0]
		for i := range seen.reads {
			if sweepJITDeepReadDead(&seen.reads[i], isMajor, isLive, isRecordLive) {
				changed = true
				continue
			}
			kept = append(kept, seen.reads[i])
		}
		clear(seen.reads[len(kept):])
		seen.reads = kept
	}
	if len(seen.getters) > 0 {
		kept := seen.getters[:0]
		for i := range seen.getters {
			if sweepJITAccessorDead(&seen.getters[i], isMajor, isLive, isRecordLive) {
				changed = true
				continue
			}
			kept = append(kept, seen.getters[i])
		}
		clear(seen.getters[len(kept):])
		seen.getters = kept
	}
	return changed
}

// sweepJITLearnedPropWeak evicts dead shapes and engine-heap objects from l's
// learned property feedback (poly, regLitReads, and stepResults) so later
// compiles never read or revive a swept shapeRecord or dangling Object Ref.
func sweepJITLearnedPropWeak(l *jitLearned, isMajor bool, isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) {
	if len(l.poly) > 0 {
		cow := func(i int) *jitPolySite {
			if l.polyTaken {
				cloned := make([]jitPolySite, len(l.poly))
				copy(cloned, l.poly)
				l.poly, l.polyTaken = cloned, false
			}
			return &l.poly[i]
		}
		for i := range l.poly {
			p := &l.poly[i]
			if len(p.cases) > 0 {
				dead := false
				for j := range p.cases {
					if sweepJITCacheDead(&p.cases[j], isMajor, isLive, isRecordLive) {
						dead = true
						break
					}
				}
				if dead {
					p = cow(i)
					kept := make([]propCache, 0, len(p.cases))
					for j := range p.cases {
						if !sweepJITCacheDead(&p.cases[j], isMajor, isLive, isRecordLive) {
							kept = append(kept, p.cases[j])
						}
					}
					p.cases = kept
				}
			}
			if len(p.reads) > 0 {
				dead := false
				for j := range p.reads {
					if sweepJITDeepReadDead(&p.reads[j], isMajor, isLive, isRecordLive) {
						dead = true
						break
					}
				}
				if dead {
					p = cow(i)
					kept := make([]jitDeepRead, 0, len(p.reads))
					for j := range p.reads {
						if !sweepJITDeepReadDead(&p.reads[j], isMajor, isLive, isRecordLive) {
							kept = append(kept, p.reads[j])
						}
					}
					p.reads = kept
				}
			}
			if len(p.adds) > 0 {
				dead := false
				for j := range p.adds {
					if sweepJITDeepAddDead(&p.adds[j], isMajor, isLive, isRecordLive) {
						dead = true
						break
					}
				}
				if dead {
					p = cow(i)
					kept := make([]jitDeepAdd, 0, len(p.adds))
					for j := range p.adds {
						if !sweepJITDeepAddDead(&p.adds[j], isMajor, isLive, isRecordLive) {
							kept = append(kept, p.adds[j])
						}
					}
					p.adds = kept
				}
			}
			if len(p.accessors) > 0 {
				dead := false
				for j := range p.accessors {
					if sweepJITAccessorDead(&p.accessors[j], isMajor, isLive, isRecordLive) {
						dead = true
						break
					}
				}
				if dead {
					p = cow(i)
					kept := make([]jitAccessorCase, 0, len(p.accessors))
					for j := range p.accessors {
						if !sweepJITAccessorDead(&p.accessors[j], isMajor, isLive, isRecordLive) {
							kept = append(kept, p.accessors[j])
						}
					}
					p.accessors = kept
				}
			}
			if isMajor && len(p.missed) > 0 {
				dead := false
				for j := range p.missed {
					if sweepJITDeadShape(p.missed[j].shape, isMajor, isRecordLive) {
						dead = true
						break
					}
				}
				if dead {
					p = cow(i)
					kept := make([]jitMissed, 0, len(p.missed))
					for j := range p.missed {
						if !sweepJITDeadShape(p.missed[j].shape, isMajor, isRecordLive) {
							kept = append(kept, p.missed[j])
						}
					}
					p.missed = kept
				}
			}
		}
	}
	for pc, c := range l.regLitReads {
		if c == nil || sweepJITCacheDead(c, isMajor, isLive, isRecordLive) {
			delete(l.regLitReads, pc)
			continue
		}
		if c.poly != nil {
			n := 0
			for j := 0; j < int(c.poly.n); j++ {
				e := c.poly.entries[j]
				if sweepJITCacheDead(&e, isMajor, isLive, isRecordLive) {
					continue
				}
				c.poly.entries[n] = e
				n++
			}
			c.poly.n = uint8(n)
			if c.poly.seen != nil {
				sweepPropSeenWeak(c.poly.seen, isMajor, isLive, isRecordLive)
				if c.poly.seen.n == 0 && !c.poly.seen.prim && len(c.poly.seen.deep) == 0 && len(c.poly.seen.reads) == 0 && len(c.poly.seen.getters) == 0 {
					c.poly.seen = nil
				}
			}
			if n == 0 && !c.poly.hasSeen() {
				c.poly = nil
			}
		}
	}
	if isMajor && len(l.stepResults) > 0 {
		kept := l.stepResults[:0]
		for _, sr := range l.stepResults {
			if sweepJITDeadShape(sr.shape, isMajor, isRecordLive) {
				continue
			}
			kept = append(kept, sr)
		}
		clear(l.stepResults[len(kept):])
		l.stepResults = kept
	}
}

// sweepObjectPoolMajor empties pool if any pre-allocated object, cell, proto,
// or source reference in pool died during major GC (e.g. a pool owned by a
// parked or untraced regLearned entry), preventing dangling Refs on the next
// minor GC while letting the pool refill cleanly when next used.
func sweepObjectPoolMajor(pool *abi.ObjectPool, isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) {
	if pool == nil {
		return
	}
	sweepPoolSourceWeak(pool, isLive)
	itemsDead := false
	sourceDead := false
	n := int(pool.Count)
	if n > abi.PoolCapacity {
		n = abi.PoolCapacity
	}
	for i := 0; i < n; i++ {
		if ref := heap.Ref(pool.Refs[i]); ref != 0 && !isLive(ref) {
			itemsDead = true
			break
		}
		if pool.Cells > 0 && pool.Objects[i] != nil {
			cells := unsafe.Slice((*upvalue)(pool.Objects[i]), int(pool.Cells))
			for _, u := range cells {
				if u != 0 && !isLive(heap.Ref(u)) {
					itemsDead = true
					break
				}
			}
			if itemsDead {
				break
			}
		}
	}
	if pool.ProtoRef != 0 && !isLive(heap.Ref(pool.ProtoRef)) {
		sourceDead = true
	}
	if pool.Source != nil {
		src := (*jitPoolSource)(pool.Source)
		if src.ctor != 0 && !isLive(heap.Ref(src.ctor)) {
			src.ctor = 0
			sourceDead = true
		}
		if hv := src.tmpl.HeapValue(); (hv.IsHeapRef() && !isLive(hv.Ref())) || (hv.IsRecordNumber() && !isRecordLive(hv.Record())) {
			src.tmpl = Undefined
			sourceDead = true
		}
		if src.env != 0 && !isLive(heap.Ref(src.env)) {
			src.env = 0
			sourceDead = true
		}
		if src.gen != 0 && !isLive(heap.Ref(src.gen)) {
			src.gen = 0
			sourceDead = true
		}
		if src.root != nil && (src.root.recordDead || (src.root.recordID != 0 && !isRecordLive(heap.RecordShape, src.root.recordID))) {
			src.root = nil
			sourceDead = true
		}
		if src.realm != nil && (src.realm.recordDead || (src.realm.recordID != 0 && !isRecordLive(heap.RecordRealm, src.realm.recordID))) {
			src.realm = nil
			sourceDead = true
		}
		if src.sharedOf != nil {
			if src.sharedOf.recordDead || (src.sharedOf.recordID != 0 && !isRecordLive(heap.RecordTemplate, src.sharedOf.recordID)) || int(src.sharedPC) >= len(src.sharedOf.ic) {
				src.sharedOf = nil
				sourceDead = true
			} else if p1 := src.sharedOf.ic[src.sharedPC].p1; p1 != 0 && !isLive(heap.Ref(p1)) {
				src.sharedOf.ic[src.sharedPC].p1 = 0
				src.sharedOf = nil
				sourceDead = true
			}
		}
	}
	if itemsDead || sourceDead {
		clear(pool.Refs[:])
		clear(pool.Objects[:])
		pool.Count = 0
	}
	if sourceDead {
		pool.Proto = nil
		pool.ProtoRef = 0
		pool.Source = nil
	}
}

func sweepPoolSourceWeak(pool *abi.ObjectPool, isLive func(heap.Ref) bool) {
	if pool == nil || pool.Source == nil {
		return
	}
	src := (*jitPoolSource)(pool.Source)
	if src.sample != 0 && !isLive(heap.Ref(src.sample)) {
		src.sample = 0
	}
	for i := range src.samples {
		if src.samples[i] != 0 && !isLive(heap.Ref(src.samples[i])) {
			src.samples[i] = 0
		}
	}
}

func sweepJITRegEntryWeak(e *jitRegEntry, isMajor bool, isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) {
	if e == nil {
		return
	}
	isLive32 := func(id uint32) bool { return isLive(heap.Ref(id)) }
	for i := range e.targets {
		if e.targets[i].obj.sweep(isLive32) {
			e.targets[i].cl.kill()
		} else {
			e.targets[i].cl.sweep(isLive32)
		}
	}
	if e.life == nil {
		return
	}
	sweepJITLearnedWeak(e.life.jitLearned, isMajor, isLive, isRecordLive)
}

// traceJITContext visits live engine-heap values, refs, and SafepointMap-described
// registers/spills on an active abi.Context.
func traceJITContext(r *Runtime, v *heap.Visitor, c *abi.Context) {
	if c == nil {
		return
	}
	// Shared realm refs (pinned by Realm, traced safely if nonzero).
	if c.Global != 0 {
		v.VisitRef(heap.Ref(c.Global))
	}
	if c.GlobalLex != 0 {
		v.VisitRef(heap.Ref(c.GlobalLex))
	}
	if c.StringMethods != 0 {
		v.VisitRef(heap.Ref(c.StringMethods))
	}
	if c.StringProto != 0 {
		v.VisitRef(heap.Ref(c.StringProto))
	}
	v.VisitValue(heap.Value(c.CharCodeAt.Num))
	if r.frameDepth == 0 || (jitLevelOf(c).Live() == 0 && c.GoState == 0 && c.FrameMap == 0 && c.CallState == 0) {
		return
	}
	if c.ExitKind == abi.ExitReturn {
		v.VisitValue(heap.Value(c.Ret))
	}
	v.VisitValue(heap.Value(c.RetValue.Num))
	v.VisitValue(heap.Value(c.This.Num))
	v.VisitValue(heap.Value(c.Instance.Num))
	v.VisitValue(heap.Value(c.GenSent.Num))
	if c.NewTarget != 0 {
		v.VisitRef(heap.Ref(c.NewTarget))
	}
	if c.Function != 0 {
		v.VisitRef(heap.Ref(c.Function))
	}
	if c.EnterCallee != 0 {
		v.VisitRef(heap.Ref(c.EnterCallee))
	}
	if n := int(c.Argc); n > 0 {
		if n > abi.MaxGoArgs {
			n = abi.MaxGoArgs
		}
		for i := 0; i < n; i++ {
			v.VisitValue(heap.Value(c.Args[i].Num))
		}
	}
	if c.GoState != 0 || c.FrameMap != 0 {
		for i := range c.GoArgs {
			v.VisitValue(heap.Value(c.GoArgs[i].Num))
		}
	}
	if c.In != 0 {
		in := c.Ins()
		if n := int(in.RootArgc); n > 0 {
			if n > abi.MaxGoArgs {
				n = abi.MaxGoArgs
			}
			for i := 0; i < n; i++ {
				v.VisitValue(heap.Value(in.RootArgs[i].Num))
			}
		}
		if in.Kept.Valid != 0 {
			traceJITKeptHeader(r, v, c, &in.Kept)
		}
	}
	// Precise SafepointMap scanning for active savingCall snapshots and raw-Ref spills.
	if base := jitLevelOf(c).Stack(); base != nil {
		if c.FrameMap != 0 {
			st := (*abi.GoCallState)(nativePtr(&c.FrameMap))
			m := &st.Safepoint
			if st.Saved && st.Frame != nil && m.RegMask != 0 {
				for mask := m.RegMask; mask != 0; mask &= mask - 1 {
					r := trailingZeros32(mask)
					word, ok := abi.SnapshotRead(base, st.Frame, r, false)
					if !ok {
						continue
					}
					if m.RawRefMask&(1<<uint(r)) != 0 {
						if ref := heap.Ref(uint32(word)); ref != 0 {
							v.VisitRef(ref)
						}
					} else {
						v.VisitValue(heap.Value(word))
					}
				}
			}
			traceRawSpills(v, base, m)
		}
		if c.CallState != 0 && c.FrameMap == 0 && c.GoState == 0 && c.ExitKind == abi.ExitEnter {
			cs := (*abi.CallState)(nativePtr(&c.CallState))
			traceRawSpills(v, base, &cs.Safepoint)
		}
	}
}

func visitRawRefWord(v *heap.Visitor, word uint64) {
	if word != 0 && word>>32 == 0 {
		v.VisitRef(heap.Ref(uint32(word)))
	}
}

func traceGenWord(v *heap.Visitor, w uint64) {
	if w > 1 {
		g := *(**generator)(unsafe.Pointer(&w))
		g.TracePayload(v)
	}
}

func traceGenCursorWord(v *heap.Visitor, w uint64) {
	if w != 0 {
		st := *(**iterState)(unsafe.Pointer(&w))
		st.trace(v)
	}
}

// jitPinCellsSlab pins a Go-heap []upvalue backing array on jitState so Go's
// GC cannot reclaim it while active native frames hold pointers into it in
// LevelCells on the off-heap mmap ValueStack. When the list grows past 128
// slabs during a long single turn, it compacts to slabs still referenced by
// active native frames.
func (r *Runtime) jitPinCellsSlab(slab []upvalue) {
	s := r.jit
	if s == nil || len(slab) == 0 {
		return
	}
	if len(s.cellsSlabs) >= 128 {
		var live []uintptr
		r.jitScanLevels(func(l jitScanLevel) bool {
			if l.e == nil || l.e.code == nil {
				return true
			}
			f := l.e.code.Frame()
			if f == nil {
				return true
			}
			if si, ok := r.jitStackIndex(l.region); ok {
				if p := jitStackHeaderAt(r, si, f, abi.LevelCells); p != nil {
					if addr := uintptr(*p); addr != 0 {
						live = append(live, addr)
					}
				}
			}
			return true
		})
		for _, c := range s.ssaCtxs {
			if c.LevelCellsKeep != nil {
				live = append(live, uintptr(c.LevelCellsKeep))
			}
			if c.In != 0 {
				if p := c.Ins().Kept.Refs[abi.LevelCells]; p != nil {
					live = append(live, uintptr(p))
				}
			}
		}
		kept := s.cellsSlabs[:0]
		for _, sl := range s.cellsSlabs {
			if len(sl) == 0 {
				continue
			}
			lo := uintptr(unsafe.Pointer(unsafe.SliceData(sl)))
			hi := lo + uintptr(len(sl))*unsafe.Sizeof(upvalue(0))
			keep := false
			for _, addr := range live {
				if addr >= lo && addr < hi {
					keep = true
					break
				}
			}
			if keep {
				kept = append(kept, sl)
			}
		}
		clear(s.cellsSlabs[len(kept):])
		s.cellsSlabs = kept
	}
	s.cellsSlabs = append(s.cellsSlabs, slab)
}

func jitEntryCellsCount(e *jitRegEntry, cl *closure) int {
	if e != nil && e.p != nil {
		n := 0
		for _, captured := range e.p.Captured {
			if captured {
				n++
			}
		}
		return n
	}
	if cl != nil && cl.fn != nil {
		return jitCaptured(cl.fn)
	}
	return 0
}

func traceJITKeptHeader(r *Runtime, v *heap.Visitor, c *abi.Context, k *abi.HeaderKept) {
	var cl *closure
	if p := k.Refs[abi.LevelClosure]; p != nil {
		cl = (*closure)(p)
		traceClosure(cl, v)
	}
	e := r.jitCodeOf(c)
	if p := k.Refs[abi.LevelCells]; p != nil {
		if n := jitEntryCellsCount(e, cl); n > 0 {
			for _, u := range unsafe.Slice((*upvalue)(p), n) {
				if u != 0 {
					v.VisitRef(heap.Ref(u))
				}
			}
		}
	}
	v.VisitValue(heap.Value(k.Nums[abi.LevelThisNum]))
	v.VisitValue(heap.Value(k.Nums[abi.LevelInstanceNum]))
	visitRawRefWord(v, k.Nums[abi.LevelNewTarget])
	visitRawRefWord(v, k.Nums[abi.LevelFunction])
	// LevelCallCallee is intentionally NOT traced here: traceJITActiveLevels
	// roots it only if its function object matches an active callee closure, so
	// a callee whose frame was given away by a tail call is not retained.
	if cl != nil && cl.fn != nil && cl.fn.Generator {
		traceGenWord(v, k.Nums[abi.LevelGenObject])
		traceGenCursorWord(v, k.Nums[abi.LevelGenCursor])
	}
}

func (r *Runtime) jitLevelExpanded(window uintptr, f *abi.ExitFrame) bool {
	s := r.jit
	for _, c := range s.ssaCtxs {
		if uintptr(jitLevelOf(c).Locals()) == window && jitLevelOf(c).Code()&abi.CodeKept != 0 && jitExpanded(c, f) {
			return true
		}
	}
	return false
}

// traceJITActiveLevels walks every active native JIT frame across all runs and
// bridged stretches via their frame records, tracing Go-pointer header slots
// (LevelClosure, LevelCells), raw-Ref header slots (LevelNewTarget,
// LevelFunction, LevelCallCallee, LevelGenObject, LevelGenCursor), running code
// entries, and intermediate callers' raw-Ref safepoint spills.
func (r *Runtime) traceJITActiveLevels(v *heap.Visitor) {
	s := r.jit
	var activeClsBuf [32]*closure
	activeCls := activeClsBuf[:0]
	var callCalleesBuf [32]uint64
	callCallees := callCalleesBuf[:0]
	for _, c := range s.ssaCtxs {
		if c != nil && c.In != 0 && c.Ins().Kept.Valid != 0 {
			k := &c.Ins().Kept
			if p := k.Refs[abi.LevelClosure]; p != nil {
				activeCls = append(activeCls, (*closure)(p))
			}
			if w := k.Nums[abi.LevelCallCallee]; w != 0 && w>>32 == 0 {
				callCallees = append(callCallees, w)
			}
		}
	}
	r.jitScanLevels(func(l jitScanLevel) bool {
		if l.e == nil || l.e.code == nil {
			return true
		}
		traceJITRegEntryStrong(s, v, l.e)
		f := l.e.code.Frame()
		if f != nil && !r.jitLevelExpanded(l.window, f) {
			if si, ok := r.jitStackIndex(l.region); ok {
				var cl *closure
				if p := jitStackHeaderAt(r, si, f, abi.LevelClosure); p != nil {
					if cp := *(**closure)(unsafe.Pointer(p)); cp != nil {
						cl = cp
						activeCls = append(activeCls, cl)
						traceClosure(cl, v)
					}
				}
				if p := jitStackHeaderAt(r, si, f, abi.LevelCells); p != nil {
					if cp := *(*unsafe.Pointer)(unsafe.Pointer(p)); cp != nil {
						if n := jitEntryCellsCount(l.e, cl); n > 0 {
							for _, u := range unsafe.Slice((*upvalue)(cp), n) {
								if u != 0 {
									v.VisitRef(heap.Ref(u))
								}
							}
						}
					}
				}
				for _, w := range [2]abi.LevelWord{
					abi.LevelNewTarget,
					abi.LevelFunction,
				} {
					if p := jitStackHeaderAt(r, si, f, w); p != nil {
						visitRawRefWord(v, *p)
					}
				}
				if p := jitStackHeaderAt(r, si, f, abi.LevelCallCallee); p != nil && *p != 0 && *p>>32 == 0 {
					callCallees = append(callCallees, *p)
				}
				if cl != nil && cl.fn != nil && cl.fn.Generator {
					if p := jitStackHeaderAt(r, si, f, abi.LevelGenObject); p != nil {
						traceGenWord(v, *p)
					}
					if p := jitStackHeaderAt(r, si, f, abi.LevelGenCursor); p != nil {
						traceGenCursorWord(v, *p)
					}
				}
			}
		}
		if !l.root {
			if wb, in := r.jitScanRecordAt(l); in {
				if w, ok := r.jitRegWalk(wb); ok && w.st != nil {
					if ri, ok := r.jitStackIndex(w.stack); ok {
						traceRawSpills(v, unsafe.Pointer(&r.stack[ri]), &w.st.Safepoint)
					}
				}
			}
		}
		return true
	})
	// Root LevelCallCallee only when its function object still matches an
	// actively running callee closure: a callee whose frame was given away by
	// a tail call is no longer in activeCls and must be collectable.
	for _, w := range callCallees {
		o := Object(uint32(w))
		for _, cl := range activeCls {
			if r.isCalleeOf(o, cl) {
				v.VisitRef(heap.Ref(o))
				break
			}
		}
	}
}

func traceRawSpills(v *heap.Visitor, base unsafe.Pointer, m *abi.SafepointMap) {
	if m.RawSpillMask != 0 {
		for mask := m.RawSpillMask; mask != 0; mask &= mask - 1 {
			slot := trailingZeros64(mask)
			word := *(*uint64)(unsafe.Add(base, uintptr(int(m.SpillBase)+slot)*8))
			visitRawRefWord(v, word)
		}
	}
	for wi, wordMask := range m.RawSpillWords {
		for mask := wordMask; mask != 0; mask &= mask - 1 {
			slot := 64 + wi*64 + trailingZeros64(mask)
			word := *(*uint64)(unsafe.Add(base, uintptr(int(m.SpillBase)+slot)*8))
			visitRawRefWord(v, word)
		}
	}
}

func trailingZeros32(x uint32) int {
	n := 0
	for x&1 == 0 {
		x >>= 1
		n++
	}
	return n
}

func trailingZeros64(x uint64) int {
	n := 0
	for x&1 == 0 {
		x >>= 1
		n++
	}
	return n
}

// jitStackRegion describes one active JIT level's pastStack region on r.stack
// for precise GC stack scanning in traceActiveStack.
type jitStackRegion struct {
	ri        int
	end       int
	snapEnd   int
	fr        *abi.ExitFrame
	sp        *abi.SafepointMap
	snapState *abi.GoCallState
	recRefs   int
}

// traceActiveStack replaces conservative [0, top) ValueStack scanning when the
// JIT is enabled. For every active JIT level suspended at a native call or Go
// call safepoint, it skips dead exit-materialization slots ([LiveValuesEnd,
// ValuesEnd) = HomesEnd / InlineCallsEnd), dead spill slots (via SafepointMap),
// unused call-record slots, number-only call records, level headers / frame
// records (traced precisely by traceJITActiveLevels), and active register
// snapshots (traced precisely via SafepointMap.RegMask / RawRefMask in
// traceJITContext). This prevents dead objects left in unwritten frame holes
// from pinning garbage across cycles and lets savingCall store full 64-bit
// register words directly without 32-bit half-slot splitting.
func (r *Runtime) traceActiveStack(st *heap.ValueStack, v *heap.Visitor) {
	r.walkActiveStack(int(st.Top()), st.BasePtr(), !v.IsVerifying(), false, v.VisitValue)
}

// meterActiveStack visits live Values on the active stack for the memory meter,
// skipping dead/raw JIT frame holes via the same region walk as traceActiveStack.
func (r *Runtime) meterActiveStack(m *memoryMeter) {
	top := r.stackTop
	m.total += int64(top) * valueSize
	if top == 0 || len(r.stack) == 0 {
		return
	}
	r.walkActiveStack(top, unsafe.Pointer(&r.stack[0]), false, true, func(hv heap.Value) {
		if v := Value(hv); v.meterVisit() {
			m.value(v)
		}
	})
}

func (r *Runtime) walkActiveStack(top int, base unsafe.Pointer, canClear, visitSnap bool, visit func(heap.Value)) {
	s := r.jit
	if s == nil || top == 0 || (s.ctxTop == 0 && s.bridged == 0 && len(r.nativeCtxs) == 0) {
		for i := 0; i < top; i++ {
			visit(*(*heap.Value)(unsafe.Add(base, uintptr(i)*8)))
		}
		return
	}

	var buf [32]jitStackRegion
	regions := buf[:0]
	addRegion := func(region uintptr, e *jitRegEntry, sp *abi.SafepointMap, recRefs int, snapSt *abi.GoCallState) {
		if e == nil || e.code == nil {
			return
		}
		fr := e.code.Frame()
		if fr == nil || fr.SnapAt <= 0 {
			return
		}
		ri, ok := r.jitStackIndex(region)
		if !ok || ri >= top {
			return
		}
		end := ri + int(fr.SnapAt)
		if end > top {
			end = top
		}
		snapEnd := end
		if snapSt != nil && snapSt.Saved && snapSt.Frame != nil && len(snapSt.Frame.Snapshot) > 0 {
			snapEnd = ri + int(fr.SnapAt) + len(snapSt.Frame.Snapshot) + 1
			if snapEnd > top {
				snapEnd = top
			}
		}
		if recRefs < 0 || recRefs > int(fr.RecRefs) {
			recRefs = int(fr.RecRefs)
		}
		regions = append(regions, jitStackRegion{
			ri:        ri,
			end:       end,
			snapEnd:   snapEnd,
			fr:        fr,
			sp:        sp,
			snapState: snapSt,
			recRefs:   recRefs,
		})
	}

	r.jitRegLevelTops(func(t jitRegTop) bool {
		l := jitScanLevel{region: t.region, window: t.window, e: t.e}
		if c := t.ctx; c != nil {
			if c.FrameMap != 0 || c.GoState != 0 {
				// Top level inside a Go call / builtin stub / poll (not ApplyExit):
				// HomesEnd, InlineCallsEnd, recNums, and Header/frameRecord are dead.
				var snapSt *abi.GoCallState
				if c.FrameMap != 0 {
					snapSt = (*abi.GoCallState)(nativePtr(&c.FrameMap))
				}
				addRegion(l.region, l.e, nil, -1, snapSt)
			} else if c.CallState != 0 && c.GoState == 0 && c.ExitKind == abi.ExitEnter {
				cs := (*abi.CallState)(nativePtr(&c.CallState))
				addRegion(l.region, l.e, &cs.Safepoint, int(cs.RecRefs), nil)
			}
		}
		for {
			wb, in := r.jitScanRecordAt(l)
			if !in || s.isRegRunWindow(wb) {
				return true
			}
			w, ok := r.jitRegWalk(wb)
			if !ok {
				return true
			}
			if w.st != nil {
				addRegion(w.stack, w.e, &w.st.Safepoint, int(w.st.RecRefs), nil)
			}
			l = jitScanLevel{region: w.stack, window: w.window, e: w.e}
		}
	})

	if len(regions) == 0 {
		for i := 0; i < top; i++ {
			visit(*(*heap.Value)(unsafe.Add(base, uintptr(i)*8)))
		}
		return
	}

	// Insertion sort by ri (typically 1..12 regions).
	for i := 1; i < len(regions); i++ {
		cur := regions[i]
		j := i - 1
		for j >= 0 && regions[j].ri > cur.ri {
			regions[j+1] = regions[j]
			j--
		}
		regions[j+1] = cur
	}

	visitRange := func(lo, hi int) {
		if lo < 0 {
			lo = 0
		}
		if hi > top {
			hi = top
		}
		for i := lo; i < hi; i++ {
			visit(*(*heap.Value)(unsafe.Add(base, uintptr(i)*8)))
		}
	}

	clearDeadRefs := func(lo, hi int) {
		if !canClear {
			return
		}
		if lo < 0 {
			lo = 0
		}
		if hi > top {
			hi = top
		}
		for i := lo; i < hi; i++ {
			p := (*heap.Value)(unsafe.Add(base, uintptr(i)*8))
			if p.IsHeapRef() {
				*p = heap.Undefined
			}
		}
	}

	pos := 0
	for i := range regions {
		reg := &regions[i]
		if reg.ri < pos {
			// Unexpected overlap: fall back conservatively past pos.
			if reg.end > pos {
				visitRange(pos, reg.end)
				pos = reg.end
			}
			continue
		}
		if pos < reg.ri {
			visitRange(pos, reg.ri)
		}
		ri, end, fr := reg.ri, reg.end, reg.fr
		// 1. Live operand/loop slots: [0, LiveValuesEnd).
		visitRange(ri, min(ri+int(fr.LiveValuesEnd), end))
		// 2. Skip and clear stale HeapRefs in dead exit-only slots
		//    [LiveValuesEnd, ValuesEnd) (HomesEnd / InlineCallsEnd).
		clearDeadRefs(ri+int(fr.LiveValuesEnd), min(ri+int(fr.ValuesEnd), end))
		// 3. RegHomes: [ValuesEnd, SpillBase).
		visitRange(ri+int(fr.ValuesEnd), min(ri+int(fr.SpillBase), end))
		// 4. Spills: [SpillBase, KeepBase), filtered by SafepointMap when present.
		spillLo := ri + int(fr.SpillBase)
		spillHi := min(ri+int(fr.KeepBase), end)
		if reg.sp != nil && reg.sp.SpillBase == fr.SpillBase {
			nSpills := spillHi - spillLo
			for k := 0; k < nSpills; k++ {
				p := (*heap.Value)(unsafe.Add(base, uintptr(spillLo+k)*8))
				if reg.sp.SpillLive(k) {
					if !reg.sp.SpillRaw(k) {
						visit(*p)
					}
				} else if canClear && p.IsHeapRef() {
					*p = heap.Undefined
				}
			}
		} else {
			visitRange(spillLo, spillHi)
		}
		// 5. Keeps + active ref call records: [KeepBase, RecordsBase + recRefs).
		keepLo := ri + int(fr.KeepBase)
		recHi := min(ri+int(fr.RecordsBase)+reg.recRefs, end)
		visitRange(keepLo, recHi)
		// 6. Skip and clear stale HeapRefs in unused recRefs and recNums:
		//    [RecordsBase + recRefs, HeaderBase).
		hdrLo := ri + int(fr.HeaderBase)
		clearDeadRefs(recHi, min(hdrLo, end))
		// 7. Trace level header and trailing frame-record slots [HeaderBase, SnapAt).
		//    Header words and native frame records hold tagged ints or Go pointers
		//    (ignored by VisitValue), while an interpreted caller's live registers
		//    may occupy untouched trailing slots when a leaf JIT callee runs inside
		//    the caller's stack extent (e.g. under QJS_NONATIVE=1).
		hdrHi := min(ri+int(fr.SnapAt), end)
		if hdrLo < hdrHi {
			visitRange(hdrLo, hdrHi)
		}
		// 8. Active register snapshot [SnapAt, snapEnd): traced precisely via
		//    SafepointMap in traceJITContext; skip raw 64-bit register words
		//    and the link word here, visiting tagged live registers only when
		//    called from meterActiveStack (visitSnap == true).
		if reg.snapEnd > end {
			if visitSnap && reg.snapState != nil {
				m := &reg.snapState.Safepoint
				for mask := m.RegMask &^ m.RawRefMask; mask != 0; mask &= mask - 1 {
					rn := trailingZeros32(mask)
					if word, ok := abi.SnapshotRead(unsafe.Add(base, uintptr(ri)*8), reg.snapState.Frame, rn, false); ok {
						visit(heap.Value(word))
					}
				}
			}
			pos = reg.snapEnd
		} else {
			pos = end
		}
	}
	if pos < top {
		visitRange(pos, top)
	}
}

// traceJITRoots visits all strong JIT roots owned by r on every collection.
// During minor GC, installed code caches are also traced so young objects
// placed in pools without a template dirty-bit touch are preserved; during
// major GC, only live template records and active running/in-flight code are
// traced so unreachable code <-> heap cycles are reclaimed.
func (r *Runtime) traceJITRoots(v *heap.Visitor) {
	if r == nil {
		return
	}
	s := r.jit
	traceObjectPool(s, v, r.jitNumbers)
	if s == nil {
		return
	}
	if v.IsMajor() {
		s.majorTraceGen++
	}
	if s.fillingPool != nil {
		traceObjectPool(s, v, s.fillingPool)
	}
	if s.charStrings != nil {
		for i := range s.charStrings {
			v.VisitValue(s.charStrings[i].HeapValue())
		}
	}
	if s.typeofCells != nil {
		for i := range s.typeofCells {
			v.VisitValue(s.typeofCells[i].HeapValue())
		}
	}
	for _, b := range s.builders {
		visitStrRef(v, b)
	}
	for i := range s.searchArgs {
		v.VisitValue(s.searchArgs[i].HeapValue())
	}
	v.VisitValue(s.lazyRecv.HeapValue())
	for _, ops := range s.calleeOpen {
		for _, u := range ops {
			if u != 0 {
				v.VisitRef(heap.Ref(u))
			}
		}
	}
	v.VisitValue(s.regPending.v.HeapValue())
	v.VisitValue(s.cmpResume.v.HeapValue())
	for i := range s.inLeft {
		v.VisitValue(s.inLeft[i].v.HeapValue())
		if s.inLeft[i].cell != nil {
			v.VisitValue(s.inLeft[i].cell.HeapValue())
		}
	}
	visitObjRef(v, s.ssaShared.charCodeAt)
	visitObjRef(v, s.ssaShared.strProto)
	if s.copies != nil {
		for i := range s.copies {
			traceObjectPool(s, v, s.copies[i].pool)
		}
	}
	if s.rx != nil && s.rx.inRefill {
		visitStrRef(v, s.rx.saveOut)
		visitObjRef(v, s.rx.saveArrObj)
		visitObjRef(v, s.rx.saveGrpObj)
		visitRawRefWord(v, uint64(s.rx.saveRec))
		visitRawRefWord(v, uint64(s.rx.saveSubj))
		visitRawRefWord(v, uint64(s.rx.saveArr))
		visitRawRefWord(v, uint64(s.rx.saveGrp))
	}
	if s.str != nil {
		visitStrRef(v, s.str.commaStr)
		visitStrRef(v, s.str.joinOut)
		for _, pool := range s.str.strPools {
			traceObjectPool(s, v, pool)
		}
		traceObjectPool(s, v, s.str.ropePool)
		traceObjectPool(s, v, s.str.slicePool)
	}
	traceClosure(s.entryFromCl, v)
	traceClosure(s.regGoCallee, v)
	traceClosure(s.regGoEntered, v)
	for i := range s.regNestLevels {
		lv := &s.regNestLevels[i]
		v.VisitValue(lv.this.HeapValue())
		for _, a := range lv.args {
			v.VisitValue(a.HeapValue())
		}
		visitObjRef(v, lv.called)
		visitObjRef(v, lv.class)
	}
	for i := range s.regLazyLevels {
		lv := &s.regLazyLevels[i]
		v.VisitValue(lv.this.HeapValue())
		for _, a := range lv.args {
			v.VisitValue(a.HeapValue())
		}
		visitObjRef(v, lv.called)
		visitObjRef(v, lv.class)
	}
	for _, u := range s.unwinds {
		if u == nil {
			continue
		}
		for i := range u.under {
			v.VisitValue(u.under[i][0].HeapValue())
			v.VisitValue(u.under[i][1].HeapValue())
		}
	}
	// Active native execution contexts (including bridged contexts) and runtime context.
	traceJITContext(r, v, s.rtCtx)
	for _, c := range s.ssaCtxs {
		traceJITContext(r, v, c)
	}
	r.traceJITActiveLevels(v)
	// Active bridge entries pin their running jitRegEntry.
	for i := range s.bridges {
		if s.bridges[i].e != 0 {
			e := (*jitRegEntry)(nativePtr(&s.bridges[i].e))
			traceJITRegEntryStrong(s, v, e)
		}
	}
	// Retired entries still running on the stack or in regGiveHeld.
	for _, e := range s.regRetired {
		traceJITRegEntryStrong(s, v, e)
	}
	for _, e := range s.regGiveHeld {
		traceJITRegEntryStrong(s, v, e)
	}
	// In-flight background compile jobs: ONLY read the immutable j.refs list
	// captured on the runtime goroutine before handover (zero data race with
	// background compile workers; TestHeapCompileJobRoots).
	for _, j := range s.regJobs {
		if j == nil {
			continue
		}
		traceClosure(j.cl, v)
		if j.realm != nil && j.realm.recordID != 0 {
			v.VisitRecord(heap.RecordRealm, j.realm.recordID)
		}
		for _, val := range j.refs {
			v.VisitValue(val.HeapValue())
		}
	}
	// Synchronous builds in progress on the runtime's goroutine.
	for _, fbp := range s.regBuilds {
		if fbp != nil && *fbp != nil {
			traceJITFeedbackStrong(s, v, (*fbp).fb)
		}
	}
	// Entries currently held by an in-progress replacement compile (e.busy != 0)
	// must stay alive and keep their targets pinned until the compile finishes.
	if v.IsMajor() {
		for _, e := range s.regCache {
			if e != nil && e.busy != 0 {
				traceJITRegEntryStrong(s, v, e)
			}
		}
	}
	// On minor GC, also trace cached/parked/learned pools and strong holders so
	// young objects allocated into them without touching RecordTemplate survive.
	// On major GC, only live templateRecords and active running code keep their
	// jitRegEntries alive so unreachable code cycles are reclaimed.
	if !v.IsMajor() {
		for _, e := range s.regCache {
			traceJITRegEntryStrong(s, v, e)
		}
		for _, e := range s.regParked {
			traceJITRegEntryStrong(s, v, e)
		}
		for pool, rp := range s.parkedPools {
			if rp == nil || !rp.heapDead {
				traceObjectPool(s, v, pool)
			}
		}
		for _, l := range s.regLearned {
			if l != nil {
				traceJITLearnedStrong(s, v, l.jitLearned)
				for _, osr := range l.osr {
					if osr != nil {
						traceJITRegEntryStrong(s, v, osr)
					}
				}
			}
		}
	}
}

// sweepJITWeak sweeps weak JIT caches (MegaCache, weak object guards, array
// room samples, and unreachable learned/cached entries on major GC).
func (r *Runtime) sweepJITWeak(isMajor bool, isLive func(heap.Ref) bool) {
	s := r.jit
	if s == nil {
		return
	}
	isRecordLive := func(heap.RecordTable, uint32) bool { return true }
	if isMajor && r.heap != nil {
		isRecordLive = r.heap.IsRecordLive
	}
	// Sweep megamorphic cache entries whose shape or prototype holder died.
	if s.mega != nil {
		for i := range s.mega {
			e := &s.mega[i]
			if e.Shape == nil {
				continue
			}
			sh := (*shape)(e.Shape)
			if sh.recordDead || (isMajor && sh.recordID != 0 && !isRecordLive(heap.RecordShape, sh.recordID)) {
				*e = abi.MegaEntry{}
				continue
			}
			if e.Index&abi.MegaCell != 0 && e.Index&abi.MegaAbsent == 0 && e.Next != 0 {
				if !isLive(heap.Ref(e.Next)) {
					*e = abi.MegaEntry{}
					continue
				}
			}
		}
	}
	for _, wp := range s.arrayRooms {
		sweepPoolSourceWeak(wp.Value(), isLive)
	}
	for _, wp := range s.arraySampled {
		sweepPoolSourceWeak(wp.Value(), isLive)
	}
	if isMajor {
		gen := s.majorTraceGen
		seesGC := s.seesCollections()
		keyDead := func(key jitKey) bool {
			if seesGC && key.gone() {
				return true
			}
			if re := key.realm.Value(); re == nil || re.recordDead || (re.recordID != 0 && !isRecordLive(heap.RecordRealm, re.recordID)) {
				return true
			}
			return false
		}
		for key, e := range s.regCache {
			if e != nil && e.busy != 0 {
				continue
			}
			if e == nil || keyDead(key) || (e.majorTraceGen != gen && jitRegKeepHasDead(e, isLive, isRecordLive)) {
				s.dropReg(key, e)
				continue
			}
			if e.majorTraceGen != gen {
				if e.keep != nil {
					// Empty any dead pre-allocated scratch Refs in untraced pools
					// while preserving the pool's live source for future refills.
					for _, pool := range e.keep.pools {
						sweepObjectPoolMajor(pool, isLive, isRecordLive)
					}
				}
				if e.life != nil {
					if e.life.majorTraceGen != gen {
						sweepJITLearnedMajor(e.life.jitLearned, isLive, isRecordLive)
					}
					e.life.osr = sweepJITOSRMajor(s, e.life.osr, gen, isLive, isRecordLive)
				}
			}
		}
		for key, e := range s.regParked {
			if e == nil || keyDead(key) {
				s.regUnparkFailed(key, e)
				continue
			}
			if e.life != nil {
				if e.life.majorTraceGen != gen {
					sweepJITLearnedMajor(e.life.jitLearned, isLive, isRecordLive)
				}
				e.life.osr = sweepJITOSRMajor(s, e.life.osr, gen, isLive, isRecordLive)
			}
		}
		for key, l := range s.regLearned {
			if l == nil || keyDead(key) {
				s.regDropLife(key, l)
				continue
			}
			if l.majorTraceGen != gen {
				sweepJITLearnedMajor(l.jitLearned, isLive, isRecordLive)
			}
			l.osr = sweepJITOSRMajor(s, l.osr, gen, isLive, isRecordLive)
		}
	}
	scrubJITContext(s.rtCtx, isLive)
	for _, c := range s.ssaCtxs {
		scrubJITContext(c, isLive)
	}
	if s.rx != nil && !s.rx.inRefill {
		s.rx.saveOut = 0
		s.rx.saveArrObj = 0
		s.rx.saveGrpObj = 0
		s.rx.saveRec = 0
		s.rx.saveSubj = 0
		s.rx.saveArr = 0
		s.rx.saveGrp = 0
	}
	for _, l := range s.regLearned {
		if l != nil {
			sweepJITLearnedWeak(l.jitLearned, isMajor, isLive, isRecordLive)
		}
	}
	for _, e := range s.regCache {
		sweepJITRegEntryWeak(e, isMajor, isLive, isRecordLive)
	}
	if isMajor {
		for pool, rp := range s.parkedPools {
			if rp != nil && !rp.heapDead {
				if jitParkedSlotsDead(rp, isLive, isRecordLive) || jitPoolSourceHasDead(pool, isLive, isRecordLive) {
					rp.heapDead = true
				}
			}
			sweepObjectPoolMajor(pool, isLive, isRecordLive)
		}
	}
	for _, e := range s.regParked {
		if e != nil && e.parked != nil && !e.parked.heapDead {
			if isMajor {
				sweepJITParkedMajor(s, e, isLive, isRecordLive)
			} else if e.parked.learned != nil && jitLearnedHasDead(e.parked.learned, false, isLive, isRecordLive) {
				e.parked.heapDead = true
				if fb := e.keep; fb != nil {
					clear(fb.holders)
					clear(fb.cells)
					clear(fb.cellSlab)
				}
			}
			if !e.parked.heapDead && e.parked.learned != nil {
				sweepJITLearnedWeakTargets(e.parked.learned, isLive)
			}
		}
		sweepJITRegEntryWeak(e, isMajor, isLive, isRecordLive)
	}
}

// jitRegKeepHasDead reports whether any engine-heap reference pinned in e.keep
// (or its pools' sources/objects) died during major GC. Used when an unparked
// entry in regCache was not reached via a live templateRecord during major GC
// (e.g. a kept host *bytecode.Function between runs): if all pinned targets
// survived, the entry remains valid; if any died, it must be dropped.
func jitRegKeepHasDead(e *jitRegEntry, isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) bool {
	if e == nil || e.keep == nil {
		return false
	}
	fb := e.keep
	refAlive := func(o Object) bool {
		return o == 0 || o == absentHolder || isLive(heap.Ref(o))
	}
	valAlive := func(v Value) bool {
		hv := v.HeapValue()
		if hv.IsRecordNumber() {
			tbl, id := hv.Record()
			return isRecordLive(tbl, id)
		}
		if !hv.IsHeapRef() {
			return true
		}
		ref := hv.Ref()
		return ref == heap.Ref(absentHolder) || isLive(ref)
	}
	shapeAlive := func(sh *shape) bool {
		return sh == nil || (!sh.recordDead && (sh.recordID == 0 || isRecordLive(heap.RecordShape, sh.recordID)))
	}
	for _, o := range fb.holders {
		if !refAlive(o) {
			return true
		}
	}
	for _, cell := range fb.cells {
		if cell != nil && !valAlive(*cell) {
			return true
		}
	}
	for i := range fb.cellSlab {
		if !valAlive(fb.cellSlab[i]) {
			return true
		}
	}
	for _, sh := range fb.shapes {
		if !shapeAlive(sh) {
			return true
		}
	}
	if jitClosureDead(fb.cl, isLive, isRecordLive) {
		return true
	}
	for _, cl := range fb.inlined {
		if jitClosureDead(cl, isLive, isRecordLive) {
			return true
		}
	}
	for _, cl := range fb.regSeen {
		if jitClosureDead(cl, isLive, isRecordLive) {
			return true
		}
	}
	for _, cl := range fb.made {
		if jitClosureDead(cl, isLive, isRecordLive) {
			return true
		}
	}
	for _, cl := range fb.linked {
		if jitClosureDead(cl, isLive, isRecordLive) {
			return true
		}
	}
	for i := range fb.virtualRoots {
		if !shapeAlive(fb.virtualRoots[i].root) || !refAlive(fb.virtualRoots[i].proto) {
			return true
		}
	}
	for _, pool := range fb.pools {
		if pool == nil {
			continue
		}
		if pool.ProtoRef != 0 && !refAlive(Object(pool.ProtoRef)) {
			return true
		}
		if pool.Source != nil {
			src := (*jitPoolSource)(pool.Source)
			if !refAlive(src.ctor) || !valAlive(src.tmpl) || !refAlive(src.env) || !refAlive(src.gen) ||
				(src.sharedOf != nil && (src.sharedOf.recordDead || (src.sharedOf.recordID != 0 && !isRecordLive(heap.RecordTemplate, src.sharedOf.recordID)) || int(src.sharedPC) >= len(src.sharedOf.ic) || !refAlive(src.sharedOf.ic[src.sharedPC].p1))) ||
				!shapeAlive(src.root) ||
				(src.realm != nil && (src.realm.recordDead || (src.realm.recordID != 0 && !isRecordLive(heap.RecordRealm, src.realm.recordID)))) {
				return true
			}
		}
	}
	return false
}

// jitClosureDead reports whether any engine-heap reference or tracked record
// reachable through cl (matching traceClosure) died during major GC.
func jitClosureDead(cl *closure, isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) bool {
	if cl == nil {
		return false
	}
	if cl.realm != nil && (cl.realm.recordDead || (cl.realm.recordID != 0 && !isRecordLive(heap.RecordRealm, cl.realm.recordID))) {
		return true
	}
	if cl.closureCode != nil {
		if cl.closureCode.recordDead || (cl.closureCode.recordID != 0 && !isRecordLive(heap.RecordTemplate, cl.closureCode.recordID)) {
			return true
		}
		if cl.closureCode.env != 0 && !isLive(heap.Ref(cl.closureCode.env)) {
			return true
		}
		for _, c := range cl.closureCode.consts {
			if tid := c.templateID(); tid != 0 {
				if !isRecordLive(heap.RecordTemplate, tid) {
					return true
				}
			} else if hv := c.HeapValue(); (hv.IsHeapRef() && !isLive(hv.Ref())) || (hv.IsRecordNumber() && !isRecordLive(hv.Record())) {
				return true
			}
		}
	}
	for _, u := range cl.upvalues {
		if u != 0 && !isLive(heap.Ref(u)) {
			return true
		}
	}
	return false
}

// jitParkedSlotsDead reports whether any Go pointer held weakly in p.slots
// (*shape, *closure, or collected Go object) died on the engine heap or Go heap.
func jitParkedSlotsDead(p *jitParked, isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) bool {
	if p == nil {
		return false
	}
	for _, sl := range p.slots {
		ptr := sl.w.Value()
		if ptr == nil {
			return true
		}
		switch sl.kind {
		case jitParkSlotShape:
			sh := (*shape)(unsafe.Pointer(ptr))
			if sh.recordDead || (sh.recordID != 0 && !isRecordLive(heap.RecordShape, sh.recordID)) {
				return true
			}
		case jitParkSlotClosure:
			if jitClosureDead((*closure)(unsafe.Pointer(ptr)), isLive, isRecordLive) {
				return true
			}
		}
	}
	return false
}

// jitPoolSourceHasDead reports whether pool's proto or source references any
// dead engine-heap object, shape, or template.
func jitPoolSourceHasDead(pool *abi.ObjectPool, isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) bool {
	if pool == nil {
		return false
	}
	refAlive := func(o Object) bool {
		return o == 0 || o == absentHolder || isLive(heap.Ref(o))
	}
	valAlive := func(v Value) bool {
		hv := v.HeapValue()
		if hv.IsRecordNumber() {
			tbl, id := hv.Record()
			return isRecordLive(tbl, id)
		}
		if !hv.IsHeapRef() {
			return true
		}
		ref := hv.Ref()
		return ref == heap.Ref(absentHolder) || isLive(ref)
	}
	shapeAlive := func(sh *shape) bool {
		return sh == nil || (!sh.recordDead && (sh.recordID == 0 || isRecordLive(heap.RecordShape, sh.recordID)))
	}
	if pool.ProtoRef != 0 && !refAlive(Object(pool.ProtoRef)) {
		return true
	}
	if pool.Source != nil {
		src := (*jitPoolSource)(pool.Source)
		if !refAlive(src.ctor) || !valAlive(src.tmpl) || !refAlive(src.env) || !refAlive(src.gen) ||
			(src.sharedOf != nil && (src.sharedOf.recordDead || (src.sharedOf.recordID != 0 && !isRecordLive(heap.RecordTemplate, src.sharedOf.recordID)) || int(src.sharedPC) >= len(src.sharedOf.ic) || !refAlive(src.sharedOf.ic[src.sharedPC].p1))) ||
			!shapeAlive(src.root) ||
			(src.realm != nil && (src.realm.recordDead || (src.realm.recordID != 0 && !isRecordLive(heap.RecordRealm, src.realm.recordID)))) {
			return true
		}
	}
	return false
}

// jitLearnedHasDead reports whether a parked jitLearned holds any dead
// engine-heap object, value, or record without mutating any slice backing
// pointers referenced by jitParked.slots.
func jitLearnedHasDead(l *jitLearned, isMajor bool, isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) bool {
	if l == nil {
		return false
	}
	if isMajor {
		for i := range l.literals {
			lit := &l.literals[i]
			if hv := lit.tmpl.HeapValue(); (hv.IsHeapRef() && !isLive(hv.Ref())) || (hv.IsRecordNumber() && !isRecordLive(hv.Record())) {
				return true
			}
			if lit.env != 0 && !isLive(heap.Ref(lit.env)) {
				return true
			}
		}
		for i := range l.genMakes {
			if l.genMakes[i].obj != 0 && !isLive(heap.Ref(l.genMakes[i].obj)) {
				return true
			}
		}
	}
	for i := range l.viaLeaves {
		if l.viaLeaves[i].obj != 0 && !isLive(heap.Ref(l.viaLeaves[i].obj)) {
			return true
		}
	}
	for i := range l.poly {
		p := &l.poly[i]
		for j := range p.cases {
			if sweepJITCacheDead(&p.cases[j], isMajor, isLive, isRecordLive) {
				return true
			}
		}
		for j := range p.reads {
			if sweepJITDeepReadDead(&p.reads[j], isMajor, isLive, isRecordLive) {
				return true
			}
		}
		for j := range p.adds {
			if sweepJITDeepAddDead(&p.adds[j], isMajor, isLive, isRecordLive) {
				return true
			}
		}
		for j := range p.accessors {
			if sweepJITAccessorDead(&p.accessors[j], isMajor, isLive, isRecordLive) {
				return true
			}
		}
		if isMajor {
			for j := range p.missed {
				if sweepJITDeadShape(p.missed[j].shape, true, isRecordLive) {
					return true
				}
			}
		}
	}
	for _, c := range l.regLitReads {
		if c == nil {
			continue
		}
		if sweepJITCacheDead(c, isMajor, isLive, isRecordLive) {
			return true
		}
		if c.poly != nil {
			for j := 0; j < int(c.poly.n); j++ {
				if sweepJITCacheDead(&c.poly.entries[j], isMajor, isLive, isRecordLive) {
					return true
				}
			}
		}
	}
	if isMajor {
		for _, sr := range l.stepResults {
			if sweepJITDeadShape(sr.shape, true, isRecordLive) {
				return true
			}
		}
	}
	return false
}

// sweepJITLearnedWeakTargets sweeps jitWeakObj entries in-place inside a
// surviving parked jitLearned without reallocating any slice.
func sweepJITLearnedWeakTargets(l *jitLearned, isLive func(heap.Ref) bool) {
	isLive32 := func(id uint32) bool { return isLive(heap.Ref(id)) }
	sweepList := func(list []jitInline) {
		for i := range list {
			in := &list[i]
			if in.obj.sweep(isLive32) {
				in.cl.kill()
			} else {
				in.cl.sweep(isLive32)
			}
			if in.cbObj.sweep(isLive32) {
				in.cb.kill()
			} else {
				in.cb.sweep(isLive32)
			}
			in.proto.sweep(isLive32)
			in.parent.sweep(isLive32)
			in.active.sweep(isLive32)
		}
	}
	sweepList(l.inlines)
	sweepList(l.nativeCalls)
	sweepList(l.settling)
}

// sweepJITParkedMajor checks whether any engine-heap object, shape, closure,
// cell, learned target, or parked pool pinned by parked entry e died during
// major GC. If any died, e.parked.heapDead is set so regUnpark will drop and
// recompile e.
func sweepJITParkedMajor(s *jitState, e *jitRegEntry, isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) {
	refAlive := func(o Object) bool {
		return o == 0 || o == absentHolder || isLive(heap.Ref(o))
	}
	valAlive := func(v Value) bool {
		hv := v.HeapValue()
		if hv.IsRecordNumber() {
			tbl, id := hv.Record()
			return isRecordLive(tbl, id)
		}
		if !hv.IsHeapRef() {
			return true
		}
		ref := hv.Ref()
		return ref == heap.Ref(absentHolder) || isLive(ref)
	}
	shapeAlive := func(sh *shape) bool {
		return sh == nil || (!sh.recordDead && (sh.recordID == 0 || isRecordLive(heap.RecordShape, sh.recordID)))
	}
	dead := jitParkedSlotsDead(e.parked, isLive, isRecordLive)
	if !dead {
		for _, pool := range e.parked.pools {
			if rp := s.parkedPools[pool]; rp != nil && rp.heapDead {
				dead = true
				break
			}
		}
	}
	if !dead && e.parked.learned != nil && jitLearnedHasDead(e.parked.learned, true, isLive, isRecordLive) {
		dead = true
	}
	if fb := e.keep; fb != nil {
		if !dead {
			for _, o := range fb.holders {
				if !refAlive(o) {
					dead = true
					break
				}
			}
		}
		if !dead {
			for _, cell := range fb.cells {
				if cell != nil && !valAlive(*cell) {
					dead = true
					break
				}
			}
		}
		if !dead {
			for i := range fb.cellSlab {
				if !valAlive(fb.cellSlab[i]) {
					dead = true
					break
				}
			}
		}
		if !dead {
			for _, sh := range fb.shapes {
				if !shapeAlive(sh) {
					dead = true
					break
				}
			}
		}
		for _, pool := range fb.pools {
			if !dead {
				if rp := s.parkedPools[pool]; rp != nil && rp.heapDead {
					dead = true
				} else if jitPoolSourceHasDead(pool, isLive, isRecordLive) {
					dead = true
				}
			}
			sweepObjectPoolMajor(pool, isLive, isRecordLive)
		}
	}
	if dead {
		e.parked.heapDead = true
		if fb := e.keep; fb != nil {
			clear(fb.holders)
			clear(fb.cells)
			clear(fb.cellSlab)
		}
	}
}

// sweepJITLearnedMajor sweeps dead engine-heap Refs from an untraced
// jitLearned structure after major GC so the next minor GC never visits a
// swept object.
func sweepJITLearnedMajor(l *jitLearned, isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) {
	if l == nil {
		return
	}
	sweepObjectPoolMajor(l.cellsPool, isLive, isRecordLive)
	for i := range l.literals {
		lit := &l.literals[i]
		sweepObjectPoolMajor(lit.pool, isLive, isRecordLive)
		if hv := lit.tmpl.HeapValue(); (hv.IsHeapRef() && !isLive(hv.Ref())) || (hv.IsRecordNumber() && !isRecordLive(hv.Record())) {
			lit.tmpl = Undefined
		}
		if lit.env != 0 && !isLive(heap.Ref(lit.env)) {
			lit.env = 0
		}
	}
	for i := range l.madePools {
		sweepObjectPoolMajor(l.madePools[i].pool, isLive, isRecordLive)
	}
	for i := range l.genSteps {
		cls := l.genSteps[i].cls
		kept := cls[:0]
		for _, cl := range cls {
			if cl == nil || jitClosureDead(cl, isLive, isRecordLive) {
				continue
			}
			kept = append(kept, cl)
		}
		clear(cls[len(kept):])
		l.genSteps[i].cls = kept
	}
	for i := range l.genResults {
		sweepObjectPoolMajor(l.genResults[i].pool, isLive, isRecordLive)
	}
	for i := range l.genMakes {
		sweepObjectPoolMajor(l.genMakes[i].pool, isLive, isRecordLive)
		if l.genMakes[i].obj != 0 && !isLive(heap.Ref(l.genMakes[i].obj)) {
			l.genMakes[i].obj = 0
		}
	}
	for i := range l.creates {
		sweepObjectPoolMajor(l.creates[i].pool, isLive, isRecordLive)
	}
	for i := range l.viaLeaves {
		if l.viaLeaves[i].obj != 0 && !isLive(heap.Ref(l.viaLeaves[i].obj)) {
			l.viaLeaves[i].obj = 0
		}
	}
	for i := range l.nativeCalls {
		sweepObjectPoolMajor(l.nativeCalls[i].pool, isLive, isRecordLive)
	}
	for i := range l.inlines {
		sweepObjectPoolMajor(l.inlines[i].pool, isLive, isRecordLive)
	}
	for i := range l.settling {
		sweepObjectPoolMajor(l.settling[i].pool, isLive, isRecordLive)
	}
}

// sweepJITOSRMajor drops untraced OSR entries whose pinned targets died during
// major GC and sweeps pre-allocated scratch Refs from surviving untraced OSR
// pools.
func sweepJITOSRMajor(s *jitState, osr []*jitRegEntry, gen uint64, isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) []*jitRegEntry {
	kept := osr[:0]
	for _, e := range osr {
		if e == nil {
			continue
		}
		if e.majorTraceGen == gen || e.busy != 0 {
			kept = append(kept, e)
			continue
		}
		if jitRegKeepHasDead(e, isLive, isRecordLive) {
			s.regClose(e)
			continue
		}
		if e.keep != nil {
			for _, pool := range e.keep.pools {
				sweepObjectPoolMajor(pool, isLive, isRecordLive)
			}
		}
		kept = append(kept, e)
	}
	clear(osr[len(kept):])
	return kept
}

// scrubJITContext clears any dead engine-heap references left in transient
// fields of c (from finished calls or idle contexts) before the sweep phase
// poisons or reuses their memory, ensuring a future reuse of c never exposes
// stale dangling Refs to the collector.
func scrubJITContext(c *abi.Context, isLive func(heap.Ref) bool) {
	if c == nil {
		return
	}
	scrubVal := func(p *uint64) {
		hv := heap.Value(*p)
		if hv.IsHeapRef() && hv.Ref() != heap.Ref(absentHolder) && !isLive(hv.Ref()) {
			*p = 0
		}
	}
	scrubRef := func(p *uint64) {
		if w := *p; w != 0 && w>>32 == 0 && w != uint64(absentHolder) && !isLive(heap.Ref(uint32(w))) {
			*p = 0
		}
	}
	scrubVal(&c.Ret)
	scrubVal(&c.RetValue.Num)
	scrubVal(&c.This.Num)
	scrubVal(&c.Instance.Num)
	scrubVal(&c.GenSent.Num)
	scrubRef(&c.NewTarget)
	scrubRef(&c.Function)
	if w := uint64(c.EnterCallee); w != 0 && w>>32 == 0 && !isLive(heap.Ref(uint32(w))) {
		c.EnterCallee = 0
	}
	for i := range c.Args {
		scrubVal(&c.Args[i].Num)
	}
	for i := range c.GoArgs {
		scrubVal(&c.GoArgs[i].Num)
	}
	if c.In != 0 {
		in := c.Ins()
		for i := range in.RootArgs {
			scrubVal(&in.RootArgs[i].Num)
		}
	}
}

// collectRefs captures every engine-heap reference and record number named by
// j's closure, realm, entry, and snapshot into j.refs on the runtime goroutine
// before handing j to a background worker (TestHeapCompileJobRoots).
func (j *jitRegJob) collectRefs(r *Runtime) {
	if j == nil {
		return
	}
	var refs []Value
	addVal := func(v Value) {
		hv := v.HeapValue()
		if (hv.IsHeapRef() && hv.Ref() != heap.Ref(absentHolder)) || hv.IsRecordNumber() {
			refs = append(refs, v)
		}
	}
	addObj := func(o Object) {
		if o != 0 && o != absentHolder {
			refs = append(refs, Obj(o))
		}
	}
	addStr := func(s String) {
		if s != 0 {
			refs = append(refs, Str(s))
		}
	}
	addSym := func(sym Symbol) {
		if sym != 0 {
			refs = append(refs, Sym(sym))
		}
	}
	addBig := func(b BigInt) {
		if b != 0 {
			refs = append(refs, Value(heapBigBits|uint64(b)))
		}
	}
	addRealm := func(re *Realm) {
		if re != nil && re.recordID != 0 {
			refs = append(refs, Value(heap.RecordValue(heap.RecordRealm, re.recordID)))
		}
	}
	addShape := func(sh *shape) {
		if sh != nil && sh.recordID != 0 {
			refs = append(refs, Value(heap.RecordValue(heap.RecordShape, sh.recordID)))
		}
	}
	var seenCl map[*closure]struct{}
	addClosure := func(cl *closure) {
		if cl == nil {
			return
		}
		if seenCl == nil {
			seenCl = make(map[*closure]struct{}, 8)
		}
		if _, dup := seenCl[cl]; dup {
			return
		}
		seenCl[cl] = struct{}{}
		addRealm(cl.realm)
		if cl.closureCode != nil {
			if id := cl.closureCode.recordID; id != 0 {
				refs = append(refs, templateValueID(id))
			}
			addObj(cl.closureCode.env)
			for _, c := range cl.closureCode.consts {
				addVal(c)
			}
		}
		for _, u := range cl.upvalues {
			if u != 0 {
				refs = append(refs, Value(heap.ObjectValue(heap.Ref(u))))
			}
		}
	}
	addPool := func(pool *abi.ObjectPool) {
		if pool == nil {
			return
		}
		n := int(pool.Count)
		if n > abi.PoolCapacity {
			n = abi.PoolCapacity
		}
		for i := 0; i < n; i++ {
			if ref := pool.Refs[i]; ref != 0 {
				refs = append(refs, Value(heap.ObjectValue(heap.Ref(ref))))
			}
			if pool.Cells > 0 && pool.Objects[i] != nil {
				cells := unsafe.Slice((*upvalue)(pool.Objects[i]), int(pool.Cells))
				for _, u := range cells {
					if u != 0 {
						refs = append(refs, Value(heap.ObjectValue(heap.Ref(u))))
					}
				}
			}
		}
		if pool.ProtoRef != 0 {
			addObj(Object(pool.ProtoRef))
		}
		if pool.Source != nil {
			src := (*jitPoolSource)(pool.Source)
			addObj(src.ctor)
			addVal(src.tmpl)
			addObj(src.env)
			addObj(src.gen)
			addShape(src.root)
			if src.sharedOf != nil && int(src.sharedPC) < len(src.sharedOf.ic) {
				addObj(src.sharedOf.ic[src.sharedPC].p1)
			}
		}
	}
	addLists := func(l *jitSnapLists) {
		if l == nil {
			return
		}
		for _, o := range l.holders {
			addObj(o)
		}
		for _, c := range l.cells {
			if c != nil {
				addVal(*c)
			}
		}
		for _, pool := range l.pools {
			addPool(pool)
		}
		for _, sh := range l.shapes {
			addShape(sh)
		}
		for _, cl := range l.inlined {
			addClosure(cl)
		}
		for _, cl := range l.made {
			addClosure(cl)
		}
		for _, cl := range l.linked {
			addClosure(cl)
		}
	}
	addFeedback := func(fb *jitFeedback) {
		if fb == nil {
			return
		}
		for _, o := range fb.holders {
			addObj(o)
		}
		for _, c := range fb.cells {
			if c != nil {
				addVal(*c)
			}
		}
		for _, pool := range fb.pools {
			addPool(pool)
		}
		for _, sh := range fb.shapes {
			addShape(sh)
		}
		for _, cl := range fb.inlined {
			addClosure(cl)
		}
		for _, cl := range fb.made {
			addClosure(cl)
		}
		for _, cl := range fb.linked {
			addClosure(cl)
		}
	}
	addInlineEntry := func(x *jitInline) {
		addObj(x.object())
		addObj(x.callbackObject())
		addObj(x.typedProto())
		addObj(x.parentClass())
		addObj(x.activeClass())
		addClosure(x.closure())
		addClosure(x.callback())
		addClosure((*closure)(x.tmpl))
		addPool(x.pool)
	}
	addCache := func(c *propCache) {
		if c == nil {
			return
		}
		addShape(c.shape)
		addShape(c.ownShape)
		addShape(c.next)
		addShape(c.s1)
		addShape(c.s2)
		addObj(c.p1)
		addObj(c.p2)
		if c.poly != nil {
			for i := 0; i < int(c.poly.n); i++ {
				e := &c.poly.entries[i]
				addShape(e.shape)
				addShape(e.next)
				addShape(e.s1)
				addShape(e.s2)
				addObj(e.p1)
				addObj(e.p2)
			}
			if seen := c.poly.seen; seen != nil {
				for i := 0; i < int(seen.n); i++ {
					e := &seen.entries[i]
					addShape(e.shape)
					addShape(e.next)
					addShape(e.s1)
					addShape(e.s2)
					addObj(e.p1)
					addObj(e.p2)
				}
				for _, d := range seen.deep {
					addShape(d.from)
					addShape(d.next)
					addObj(d.proto)
				}
				for _, rd := range seen.reads {
					addShape(rd.shape)
					for _, o := range rd.up {
						addObj(o)
					}
					for _, sh := range rd.shapes {
						addShape(sh)
					}
				}
				for _, a := range seen.getters {
					addShape(a.shape)
					addObj(a.fn)
					for _, o := range a.up {
						addObj(o)
					}
					for _, sh := range a.shapes {
						addShape(sh)
					}
				}
			}
		}
	}
	addCellAdd := func(ca *jitPropCellAdd) {
		addShape(ca.from)
		addShape(ca.next)
		addObj(ca.p1)
		addShape(ca.add.from)
		addShape(ca.add.next)
		for m := 0; m < int(ca.add.n); m++ {
			addObj(ca.add.up[m])
			addShape(ca.add.shapes[m])
		}
	}
	var seenCC map[*jitClosureCopy]struct{}
	addClosureCopy := func(cc *jitClosureCopy) {
		if cc == nil {
			return
		}
		if seenCC == nil {
			seenCC = make(map[*jitClosureCopy]struct{}, 4)
		}
		if _, dup := seenCC[cc]; dup {
			return
		}
		seenCC[cc] = struct{}{}
		for i := range cc.ic {
			addCache(&cc.ic[i])
		}
		for i := range cc.calls {
			rc := &cc.calls[i]
			addObj(rc.callee)
			addVal(rc.this)
			addShape(rc.protoShape)
			addClosure(rc.cl)
		}
		for i := range cc.callFB {
			fb := &cc.callFB[i]
			for k := 0; k < int(fb.n); k++ {
				fe := &fb.entries[k]
				addObj(fe.o)
				addClosure(fe.cl)
			}
		}
		for i := range cc.sites {
			st := &cc.sites[i]
			addObj(st.now)
			addClosure(st.cl)
			for _, sc := range st.seen {
				addObj(sc.o)
				addClosure(sc.cl)
			}
		}
	}
	addRealmCallees := func(rc *jitRealmCallees) {
		if rc == nil {
			return
		}
		addObj(rc.callFn)
		addObj(rc.parseInt)
		addObj(rc.bigToString)
		addObj(rc.randomFn)
		addObj(rc.powFn)
		addObj(rc.atan2Fn)
		addObj(rc.hypotFn)
		addVal(rc.charCodeAt)
		addVal(rc.fromCharCode)
		addVal(rc.substring)
		addVal(rc.slice)
		addVal(rc.substr)
		addVal(rc.charAt)
		for _, o := range rc.searches {
			addObj(o)
		}
	}
	addCallRealm := func(cr *jitCallRealm) {
		if cr == nil {
			return
		}
		addObj(cr.callFn)
		addObj(cr.applyFn)
		addObj(cr.arrayCtor)
		addObj(cr.global)
		addObj(cr.array)
		addObj(cr.genNextFn)
		addObj(cr.genIterFn)
		addRealm(cr.realm)
	}
	var seenNode map[*jitSnapshot]struct{}
	addSnapNode := func(node *jitSnapshot) {
		if node == nil {
			return
		}
		if seenNode == nil {
			seenNode = make(map[*jitSnapshot]struct{}, 4)
		}
		if _, dup := seenNode[node]; dup {
			return
		}
		seenNode[node] = struct{}{}
		addFeedback(node.fb)
		for _, c := range node.d.consts.consts {
			addVal(c)
		}
		for s := range node.d.consts.strs {
			addStr(s)
		}
		for b := range node.d.consts.bigs {
			addBig(b)
		}
		for _, c := range node.d.closure.consts {
			addVal(c)
		}
		for _, l := range node.d.closure.lits {
			addClosure(l.tpl)
			addPool(l.pool)
		}
		addPool(node.d.cells.pool)
		addPool(node.d.cells.made)
		addRealm(node.d.leaf.realm)
		addObj(node.d.leaf.strReplace)
		addObj(node.d.leaf.execFn)
		addObj(node.d.leaf.lit[0])
		addObj(node.d.leaf.lit[1])
		for _, cr := range node.d.leaf.creates {
			addObj(cr.fn)
		}
		for i := range node.d.prop.ic {
			addCache(&node.d.prop.ic[i])
		}
		for _, cp := range node.d.prop.lit {
			addCache(cp.c)
		}
		for _, cp := range node.d.prop.known {
			addCache(cp.c)
		}
		for i := range node.d.prop.poly {
			p := &node.d.prop.poly[i]
			for k := range p.cases {
				addCache(&p.cases[k])
			}
			for k := range p.reads {
				addShape(p.reads[k].shape)
				for _, o := range p.reads[k].up {
					addObj(o)
				}
				for _, sh := range p.reads[k].shapes {
					addShape(sh)
				}
			}
			for k := range p.adds {
				a := &p.adds[k]
				addShape(a.from)
				addShape(a.next)
				for m := 0; m < int(a.n); m++ {
					addObj(a.up[m])
					addShape(a.shapes[m])
				}
			}
			for k := range p.accessors {
				a := &p.accessors[k]
				addShape(a.shape)
				addObj(a.fn)
				for _, o := range a.up {
					addObj(o)
				}
				for _, sh := range a.shapes {
					addShape(sh)
				}
			}
			for k := range p.missed {
				addShape(p.missed[k].shape)
			}
		}
		for _, sym := range node.d.prop.syms {
			addSym(sym)
		}
		for i := range node.d.prop.cells {
			addCellAdd(&node.d.prop.cells[i])
		}
		for sh := range node.d.prop.unindex {
			addShape(sh)
		}
		for i := range node.d.kstore.ic {
			addCache(&node.d.kstore.ic[i])
		}
		for sh := range node.d.kstore.unindex {
			addShape(sh)
		}
		for i := range node.d.kstore.cells {
			addCellAdd(&node.d.kstore.cells[i])
		}
		addClosure(node.d.native.cl)
		addClosure(node.d.calls.cl)
		addClosureCopy(node.d.calls.cc)
		addRealmCallees(node.d.calls.realm)
		for o := range node.d.calls.fns {
			addObj(o)
		}
		tg := &node.d.calls.tg
		if tg.learned != nil && tg.learned.jitLearned != nil {
			for i := range tg.learned.nativeCalls {
				addInlineEntry(&tg.learned.nativeCalls[i])
			}
			for i := range tg.learned.inlines {
				addInlineEntry(&tg.learned.inlines[i])
			}
		}
		for i := range tg.lateNative {
			addInlineEntry(&tg.lateNative[i])
		}
		for i := range tg.lateInline {
			addInlineEntry(&tg.lateInline[i])
		}
		for i := range tg.lits {
			addPool(tg.lits[i].pool)
		}
		for i := range tg.gens {
			for _, cl := range tg.gens[i].cls {
				addClosure(cl)
			}
			addPool(tg.gens[i].pool)
		}
		for i := range tg.genMakes {
			addObj(tg.genMakes[i].o)
			addPool(tg.genMakes[i].m.pool)
		}
		for i := range tg.supers {
			su := &tg.supers[i]
			addObj(su.active)
			addObj(su.p)
			addObj(su.skip)
			addClosure(su.cl)
		}
		addObj(tg.protos.ap)
		addObj(tg.protos.op)
		addShape(tg.protos.apShape)
		addShape(tg.protos.opShape)
		for i := range tg.facts {
			addObj(tg.facts[i].k.o)
			addClosure(tg.facts[i].k.cl)
		}
		for i := range tg.regs {
			addClosure(tg.regs[i].cl)
			addObj(tg.regs[i].o)
		}
		for i := range tg.sites {
			st := &tg.sites[i]
			addObj(st.now)
			addClosure(st.cl)
			for _, sc := range st.seen {
				addObj(sc.o)
				addClosure(sc.cl)
			}
		}
		addCallRealm(tg.realm)
		for i := range tg.constructs {
			ct := &tg.constructs[i]
			addObj(ct.o)
			addClosure(ct.c.cl)
			addObj(ct.c.parent)
		}
		for i := range tg.rooms {
			addPool(tg.rooms[i].pool)
		}
		for i := range node.d.inline.loops {
			lf := &node.d.inline.loops[i]
			addObj(lf.obj)
			addObj(lf.proto)
		}
		for i := range node.d.inline.keptTargets {
			kt := &node.d.inline.keptTargets[i]
			addObj(kt.obj)
			addClosure(kt.cl)
		}
		addLists(node.d.inline.keptLists)
		for v, cl := range node.d.inline.templates {
			addVal(v)
			addClosure(cl)
		}
	}
	addClosure(j.cl)
	addRealm(j.realm)
	if j.e != nil {
		addFeedback(j.e.keep)
	}
	if j.rf != nil && j.rf.fb != nil && (j.e == nil || j.rf.fb != j.e.keep) {
		addFeedback(j.rf.fb)
	}
	if j.snap != nil && j.snap.s != nil {
		sn := j.snap.s
		if sn.jitSnapRoot != nil {
			for o := range sn.chains {
				addObj(o)
			}
			for o, sh := range sn.protoNow {
				addObj(o)
				addShape(sh)
			}
			for sh := range sn.inside {
				addShape(sh)
			}
			addLists(&sn.gained)
			for _, pool := range sn.pools {
				addPool(pool)
			}
			addRealmCallees(&sn.realmFns)
			addCallRealm(&sn.callRealm)
			addObj(sn.strMatch)
			addObj(sn.strSplit)
			addObj(sn.strSearch)
			addObj(sn.strReplaceAll)
			addObj(sn.arrJoin)
			for i := range sn.copied {
				addClosure(sn.copied[i].cl)
				addClosureCopy(sn.copied[i].c)
			}
			for cl, cc := range sn.copies {
				addClosure(cl)
				addClosureCopy(cc)
			}
			if sn.walk != nil {
				addVal(sn.walk.global)
				for i := range sn.walk.found {
					addObj(sn.walk.found[i].obj)
					addClosure(sn.walk.found[i].cl)
				}
				for _, n := range sn.walk.nodes {
					if n == nil {
						continue
					}
					addClosure(n.cl)
					for _, fa := range n.notForwarded {
						addObj(fa.ctor)
					}
					addSnapNode(n.s)
				}
				for _, n := range sn.walk.order {
					if n == nil {
						continue
					}
					addClosure(n.cl)
					addSnapNode(n.s)
				}
				for cl := range sn.walk.counts {
					addClosure(cl)
				}
			}
			addSnapNode(sn)
			for _, node := range sn.nodes {
				addSnapNode(node)
			}
			for k, c := range sn.callees {
				addClosure(k.cl)
				addSnapNode(c)
			}
		}
	}
	j.refs = refs
}
