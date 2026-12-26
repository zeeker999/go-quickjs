package vm

import (
	"sync/atomic"
	"weak"

	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/regexp"
)

// Record tables for shapes, closure templates, realms, modules, and regCode
// units backed directly by Runtime.heap's five RecordTables (docs/engine-heap-design.md,
// "Records").
//
// Each table is a strong Go slice indexed by 1-based record ID. During major
// GC, unreachable records are killed (zeroed and cleared from the slice so
// their Go-side allocations are collected and their IDs are reused).

type shapeRecord struct {
	rt *Runtime
	id uint32
	s  *shape
}

func (rec *shapeRecord) TraceRecord(v *heap.Visitor) {
	s := rec.s
	if s == nil || s.recordDead {
		return
	}
	if s.proto != 0 {
		v.VisitRef(heap.Ref(s.proto))
	}
	for i := 0; i < int(s.n); i++ {
		v.VisitAtom(uint32(s.keys[i].key))
	}
	if s.key != 0 {
		v.VisitAtom(uint32(s.key))
	}
	for p := s.parent; p != nil; p = p.parent {
		if p.recordID != 0 {
			v.VisitRecord(heap.RecordShape, p.recordID)
			break
		}
		if p.proto != 0 {
			v.VisitRef(heap.Ref(p.proto))
		}
	}
	if s.side != nil {
		for _, pr := range s.side.roots {
			if pr != nil && pr.recordID != 0 {
				v.VisitRecord(heap.RecordShape, pr.recordID)
			}
		}
		if s.side.forIn != nil {
			for _, k := range s.side.forIn.keys {
				v.VisitValue(k.HeapValue())
			}
			for _, a := range s.side.forIn.atoms {
				v.VisitAtom(uint32(a))
			}
		}
		if s.side.recNames != nil {
			for _, k := range s.side.recNames.keys {
				v.VisitValue(k.HeapValue())
			}
			for _, a := range s.side.recNames.atoms {
				v.VisitAtom(uint32(a))
			}
		}
	}
	s.traceJIT(v)
}

func (rec *shapeRecord) SweepRecordWeak(isMajor bool, isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) {
	s := rec.s
	if s == nil || s.recordDead {
		return
	}
	if s.side != nil && s.side.info != nil && len(s.side.info.users) > 0 {
		users := s.side.info.users
		kept := users[:0]
		for _, u := range users {
			if u != 0 && isLive(heap.Ref(u)) {
				kept = append(kept, u)
			}
		}
		clear(users[len(kept):])
		s.side.info.users = kept
	}
	if !isMajor {
		return
	}
	if s.next != nil && s.next.recordID != 0 && !isRecordLive(heap.RecordShape, s.next.recordID) {
		s.next = nil
	}
	for k, child := range s.more {
		if child != nil && child.recordID != 0 && !isRecordLive(heap.RecordShape, child.recordID) {
			delete(s.more, k)
		}
	}
	if s.side != nil && s.side.rec != nil && s.side.rec.recordID != 0 && !isRecordLive(heap.RecordShape, s.side.rec.recordID) {
		s.side.rec = nil
	}
	if s.side != nil && s.side.spread != nil {
		sp := s.side.spread
		for i := range sp.from {
			f, to := sp.from[i], sp.to[i]
			if f == nil && to == nil {
				continue
			}
			fDead := f != nil && (f.recordDead || (f.recordID != 0 && !isRecordLive(heap.RecordShape, f.recordID)))
			tDead := to != nil && (to.recordDead || (to.recordID != 0 && !isRecordLive(heap.RecordShape, to.recordID)))
			if fDead || tDead {
				sp.from[i] = nil
				sp.to[i] = nil
			}
		}
	}
}

func (rec *shapeRecord) KillRecord() {
	id := rec.id
	if s := rec.s; s != nil {
		s.recordDead = true
		atomic.StoreUint32(&s.recordID, 0)
		s.proto = 0
		if !s.loose && !s.unique && s.parent != nil {
			s.marks |= shapeDropped
		}
		rec.s = nil
	}
	if rec.rt != nil && int(id) < len(rec.rt.shapeTable) {
		rec.rt.shapeTable[id] = nil
	}
}

type templateRecord struct {
	rt *Runtime
	id uint32
	cl *closure
	cc *closureCode
}

func (rec *templateRecord) TraceRecord(v *heap.Visitor) {
	cc := rec.cc
	if cc == nil || cc.recordDead {
		return
	}
	if rec.cl != nil && rec.cl.realm != nil && rec.cl.realm.recordID != 0 {
		v.VisitRecord(heap.RecordRealm, rec.cl.realm.recordID)
	}
	if cc.env != 0 {
		v.VisitRef(heap.Ref(cc.env))
	}
	for _, a := range cc.names {
		v.VisitAtom(uint32(a))
	}
	for _, c := range cc.consts {
		if tid := c.templateID(); tid != 0 {
			v.VisitRecord(heap.RecordTemplate, tid)
		} else {
			v.VisitValue(c.HeapValue())
		}
	}
	if cc.codeRecordID != 0 {
		v.VisitRecord(heap.RecordCode, cc.codeRecordID)
	}
	if cc.ctorInit != nil {
		if cc.ctorInit.from != nil && cc.ctorInit.from.recordID != 0 {
			v.VisitRecord(heap.RecordShape, cc.ctorInit.from.recordID)
		}
		if cc.ctorInit.to != nil && cc.ctorInit.to.recordID != 0 {
			v.VisitRecord(heap.RecordShape, cc.ctorInit.to.recordID)
		}
		if cc.ctorInit.p1 != 0 && cc.ctorInit.p1 != absentHolder {
			v.VisitRef(heap.Ref(cc.ctorInit.p1))
		}
		if cc.ctorInit.p2 != 0 && cc.ctorInit.p2 != absentHolder {
			v.VisitRef(heap.Ref(cc.ctorInit.p2))
		}
		if cc.ctorInit.s1 != nil && cc.ctorInit.s1.recordID != 0 {
			v.VisitRecord(heap.RecordShape, cc.ctorInit.s1.recordID)
		}
		if cc.ctorInit.s2 != nil && cc.ctorInit.s2.recordID != 0 {
			v.VisitRecord(heap.RecordShape, cc.ctorInit.s2.recordID)
		}
	}
	var re *Realm
	if rec.cl != nil {
		re = rec.cl.realm
	}
	isRealmProto := func(p Object) bool {
		if p == 0 {
			return true
		}
		if re == nil {
			return false
		}
		if p == re.proto.object || p == re.proto.array || p == re.proto.function {
			return true
		}
		for _, ep := range re.proto.nativeErrors {
			if p == ep {
				return true
			}
		}
		return false
	}
	for i := range cc.ic {
		if (cc.ic[i].shape == nil || cc.ic[i].shape == noShape) && cc.ic[i].p1 != 0 && cc.ic[i].p1 != absentHolder {
			v.VisitRef(heap.Ref(cc.ic[i].p1))
		}
		if sh := cc.ic[i].shape; sh != nil && sh != noShape && sh != dictShape && sh.recordID != 0 {
			if (sh.parent == nil && !sh.generic && (sh.rootClass == emptyRootClass || (sh.rootClass == ClassObject && re != nil && re.proto.object != 0 && sh.proto == re.proto.object))) ||
				isRealmProto(sh.proto) {
				v.VisitRecord(heap.RecordShape, sh.recordID)
			}
		}
		if nx := cc.ic[i].next; nx != nil && nx != noShape && nx != dictShape && nx.recordID != 0 &&
			isRealmProto(nx.proto) {
			v.VisitRecord(heap.RecordShape, nx.recordID)
		}
	}
	cc.traceJIT(rec.rt, v)
}

func (rec *templateRecord) SweepRecordWeak(isMajor bool, isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) {
	cc := rec.cc
	if cc == nil || cc.recordDead {
		return
	}
	deadObj := func(o Object) bool {
		return o != 0 && o != absentHolder && !isLive(heap.Ref(o))
	}
	deadShape := func(sh *shape) bool {
		return isMajor && sh != nil && (sh.recordDead || (sh.recordID != 0 && !isRecordLive(heap.RecordShape, sh.recordID)))
	}
	sweepCache := func(c *propCache) {
		if deadShape(c.shape) || deadShape(c.ownShape) || deadShape(c.next) || deadShape(c.s1) || deadShape(c.s2) ||
			deadObj(c.p1) || deadObj(c.p2) {
			*c = propCache{shape: noShape, ownShape: noShape}
			cc.noteICSwept()
			return
		}
		if c.poly != nil {
			n := 0
			for j := 0; j < int(c.poly.n); j++ {
				e := c.poly.entries[j]
				if deadShape(e.shape) || deadShape(e.next) || deadShape(e.s1) || deadShape(e.s2) ||
					deadObj(e.p1) || deadObj(e.p2) {
					continue
				}
				c.poly.entries[n] = e
				n++
			}
			if n != int(c.poly.n) {
				cc.noteICSwept()
			}
			c.poly.n = uint8(n)
			if c.poly.sweepSeenWeak(isMajor, isLive, isRecordLive) {
				cc.noteICSwept()
			}
			if n == 0 && !c.poly.hasSeen() {
				c.poly = nil
			}
		}
	}
	if cc.ctorInit != nil {
		ci := cc.ctorInit
		if deadShape(ci.from) || deadShape(ci.to) || deadShape(ci.s1) || deadShape(ci.s2) ||
			deadObj(ci.p1) || deadObj(ci.p2) {
			ci.from, ci.to = nil, nil
			ci.p1, ci.p2 = 0, 0
			ci.s1, ci.s2 = nil, nil
			ci.cell = nil
		}
	}
	for i := range cc.ic {
		sweepCache(&cc.ic[i])
	}
	if cc.fwd != nil {
		for i := range cc.fwd {
			sweepCache(&cc.fwd[i])
		}
	}
	for i := range cc.regCalls {
		rc := &cc.regCalls[i]
		if deadObj(rc.callee) || (rc.this.IsHeapRef() && !isLive(rc.this.HeapValue().Ref())) || deadShape(rc.protoShape) {
			*rc = regCallCache{}
			continue
		}
		if cf := rc.ctor; cf != nil && (deadObj(cf.proto) || deadShape(cf.root) || deadShape(cf.final) ||
			deadObj(cf.p1) || deadShape(cf.s1) || deadObj(cf.p2) || deadShape(cf.s2) ||
			deadObj(cf.initFn) || deadShape(cf.initFnShape) || deadObj(cf.fnProto) || deadShape(cf.fnProtoShape) ||
			deadObj(cf.applyFn)) {
			rc.ctor = nil
		}
	}
	if cc.arrays != nil {
		for _, ar := range *cc.arrays {
			if ar != nil && ar.shapeID != 0 && !isRecordLive(heap.RecordShape, ar.shapeID) {
				ar.shapeID = 0
			}
		}
	}
	for i := range cc.regSeen {
		if o := cc.regSeen[i].callee; o != 0 && !isLive(heap.Ref(o)) {
			cc.regSeen[i] = regCallSeen{kind: regSeenDied}
		}
	}
	cc.sweepJITWeak(isMajor, isLive, isRecordLive)
}

func (rec *templateRecord) KillRecord() {
	id := rec.id
	if cc := rec.cc; cc != nil {
		cc.recordDead = true
		cc.recordID = 0
		cc.codeRecordID = 0
		rec.cc = nil
	}
	rec.cl = nil
	if rec.rt != nil && int(id) < len(rec.rt.templateTable) {
		rec.rt.templateTable[id] = nil
	}
}

type realmRecord struct {
	rt *Runtime
	id uint32
	re *Realm
}

func (rec *realmRecord) TraceRecord(v *heap.Visitor) {
	re := rec.re
	if re == nil || re.recordDead {
		return
	}
	visitObj := func(o Object) {
		if o != 0 {
			v.VisitRef(heap.Ref(o))
		}
	}
	visitObj(re.scope)
	visitObj(re.sandbox)
	visitObj(re.global)
	for a, e := range re.lazyGlobals {
		v.VisitAtom(uint32(a))
		if e != nil {
			visitObj(e.getter)
		}
	}
	for _, o := range re.intlProtos {
		visitObj(o)
	}
	if re.intlFallback != 0 {
		v.VisitRef(heap.Ref(re.intlFallback))
	}
	visitObj(re.intlNamespace)
	visitObj(re.temporalNamespace)
	visitObj(re.temporalDurationProto)
	visitObj(re.temporalInstantProto)
	visitObj(re.temporalPlainDateProto)
	visitObj(re.temporalPlainDateTimeProto)
	visitObj(re.temporalPlainMonthDayProto)
	visitObj(re.temporalPlainTimeProto)
	visitObj(re.temporalPlainYearMonthProto)
	visitObj(re.temporalZonedDateTimeProto)
	visitObj(re.globalLex)
	v.VisitValue(re.stackAccessor.HeapValue())
	visitObj(re.stackGetter)
	visitObj(re.stackSetter)
	for _, o := range re.frameless {
		visitObj(o)
	}
	v.VisitValue(re.globalThis.HeapValue())
	visitObj(re.genFuncProto)
	visitObj(re.asyncFuncProto)
	visitObj(re.asyncGenFuncProto)
	visitObj(re.typedArrayCtor)
	for _, o := range re.typedArrayProtos {
		visitObj(o)
	}
	for _, o := range re.typedArrayCtors {
		visitObj(o)
	}
	visitObj(re.promiseCtor)
	visitObj(re.throwTypeErrorFn)
	visitObj(re.hasInstanceFn)
	visitObj(re.regexpExecFn)
	visitObj(re.applyFn)
	visitObj(re.callFn)
	visitObj(re.reflectConstructFn)
	visitObj(re.objectToStringFn)
	visitObj(re.arrayValuesFn)
	visitObj(re.arrayIterNextFn)
	visitObj(re.uint8Proto)
	visitObj(re.iteratorCtor)
	visitObj(re.helperProto)
	visitObj(re.wrapProto)
	visitObj(re.evalFn)
	visitObj(re.arrayBufferProto)
	visitObj(re.sharedArrayBufferCtor)
	visitObj(re.abstractModuleSource)
	visitObj(re.arrayBufferCtor)
	visitObj(re.typedArrayProto)
	visitObj(re.genIterFn)
	v.VisitValue(re.throwTypeErrorPair.HeapValue())
	visitObj(re.genReturnFn)
	visitObj(re.regexpTestFn)
	visitObj(re.strReplaceFn)
	visitObj(re.strSplitFn)
	visitObj(re.strMatchFn)
	visitObj(re.genNextFn)
	visitObj(re.powFn)
	visitObj(re.atan2Fn)
	visitObj(re.hypotFn)
	visitObj(re.randomFn)
	for _, o := range re.leafFns {
		visitObj(o)
	}
	for o := range re.finalizing {
		visitObj(o)
	}
	for _, o := range re.callerAccessors {
		visitObj(o)
	}
	visitObj(re.strReplaceAllFn)
	visitObj(re.arrJoinFn)
	for _, sp := range re.regexpSpares {
		visitObj(sp.obj)
	}
	for _, e := range re.names {
		visitObj(e.proto)
	}
	if re.legacyRegExp.input != 0 {
		v.VisitRef(heap.Ref(re.legacyRegExp.input))
	}
	// Trace intrinsics.
	p := &re.proto
	visitObj(p.object)
	visitObj(p.function)
	visitObj(p.array)
	visitObj(p.str)
	visitObj(p.number)
	visitObj(p.boolean)
	visitObj(p.symbol)
	visitObj(p.bigint)
	visitObj(p.err)
	visitObj(p.date)
	visitObj(p.regexp)
	visitObj(p.mapProto)
	visitObj(p.setProto)
	visitObj(p.promise)
	visitObj(p.generator)
	visitObj(p.asyncGenerator)
	visitObj(p.iterator)
	visitObj(p.asyncIterator)
	visitObj(p.arrayIter)
	visitObj(p.stringIter)
	visitObj(p.mapIter)
	visitObj(p.setIter)
	visitObj(p.regexpStringIter)
	visitObj(p.regexpCtor)
	visitObj(p.arrayCtor)
	visitObj(p.arraySpecies)
	for _, o := range p.nativeErrors {
		visitObj(o)
	}
	for _, o := range p.errorCtors {
		visitObj(o)
	}
	visitObj(p.sharedArrayBuffer)
	visitObj(p.callSite)
	visitObj(p.hostIter)
	for _, ts := range re.templateCache {
		if ts != nil && ts.fn.Value() != nil {
			for _, o := range ts.objects {
				visitObj(o)
			}
		}
	}
	for _, m := range re.modules {
		if m != nil && m.recordID != 0 {
			v.VisitRecord(heap.RecordModule, m.recordID)
		}
	}
	for _, sh := range re.argsLayouts {
		if sh != nil && sh.recordID != 0 {
			v.VisitRecord(heap.RecordShape, sh.recordID)
		}
	}
	if re.matchLayout != nil && re.matchLayout.recordID != 0 {
		v.VisitRecord(heap.RecordShape, re.matchLayout.recordID)
	}
	if re.iterResultShape != nil && re.iterResultShape.recordID != 0 {
		v.VisitRecord(heap.RecordShape, re.iterResultShape.recordID)
	}
	if re.regexpInitShape != nil && re.regexpInitShape.recordID != 0 {
		v.VisitRecord(heap.RecordShape, re.regexpInitShape.recordID)
	}
	if re.regexpProtoShape != nil && re.regexpProtoShape.recordID != 0 {
		v.VisitRecord(heap.RecordShape, re.regexpProtoShape.recordID)
	}
	if re.regexpExecDead != nil && traceRegexpExecLeafHook != nil {
		traceRegexpExecLeafHook(re.regexpExecDead, v)
	}
	re.traceJIT(rec.rt, v)
}

func (rec *realmRecord) SweepRecordWeak(isMajor bool, isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) {
	re := rec.re
	if re == nil || re.recordDead {
		return
	}
	deadObj := func(o Object) bool {
		return o != 0 && o != absentHolder && !isLive(heap.Ref(o))
	}
	deadShape := func(sh *shape) bool {
		return isMajor && sh != nil && (sh.recordDead || (sh.recordID != 0 && !isRecordLive(heap.RecordShape, sh.recordID)))
	}
	if isMajor {
		for k, ts := range re.templateCache {
			if ts == nil || ts.fn.Value() == nil {
				delete(re.templateCache, k)
			}
		}
		if re.jsonHints != nil {
			for i, sh := range re.jsonHints {
				if deadShape(sh) {
					re.jsonHints[i] = nil
				}
			}
		}
	}
	for i := range re.primProps {
		if deadShape(re.primProps[i].shape) || deadObj(re.primProps[i].proto) {
			re.primProps[i] = primEntry{}
		}
	}
	if re.shared != nil {
		for i := range re.shared {
			e := &re.shared[i]
			if deadShape(e.shape) || deadShape(e.s1) || deadShape(e.s2) || deadObj(e.p1) || deadObj(e.p2) {
				*e = sharedEntry{}
			}
		}
	}
	if re.deep != nil {
		for i := range re.deep {
			e := &re.deep[i]
			if deadShape(e.from) || deadShape(e.next) {
				*e = deepAdd{}
				continue
			}
			for j := int32(0); j < e.n && j < deepAddDepth; j++ {
				if deadObj(e.up[j]) || deadShape(e.shapes[j]) {
					*e = deepAdd{}
					break
				}
			}
		}
	}
	if re.has != nil && re.has != &hasNone {
		for i := range re.has {
			e := &re.has[i]
			if deadShape(e.shape) || deadObj(e.proto) || (e.key != 0 && !isLive(heap.Ref(e.key))) {
				*e = hasEntry{}
			}
		}
	}
	if re.regexpExecDead != nil && sweepRegexpExecLeafHook != nil {
		sweepRegexpExecLeafHook(re.regexpExecDead, isLive)
	}
}

func (rec *realmRecord) KillRecord() {
	id := rec.id
	if re := rec.re; re != nil {
		re.recordDead = true
		re.recordID = 0
		rec.re = nil
	}
	if rec.rt != nil && int(id) < len(rec.rt.realmTable) {
		rec.rt.realmTable[id] = nil
	}
}

type moduleRecord struct {
	rt *Runtime
	id uint32
	m  *Module
}

func (rec *moduleRecord) TraceRecord(v *heap.Visitor) {
	m := rec.m
	if m == nil || m.recordDead {
		return
	}
	if m.env != 0 {
		v.VisitRef(heap.Ref(m.env))
	}
	for _, a := range m.hostLocals {
		v.VisitAtom(uint32(a))
	}
	if m.ns != 0 {
		v.VisitRef(heap.Ref(m.ns))
	}
	if m.deferredNS != 0 {
		v.VisitRef(heap.Ref(m.deferredNS))
	}
	if m.topLevel != nil {
		if m.topLevel.promise != 0 {
			v.VisitRef(heap.Ref(m.topLevel.promise))
		}
		v.VisitValue(m.topLevel.resolve.HeapValue())
		v.VisitValue(m.topLevel.reject.HeapValue())
	}
	for _, p := range m.asyncParents {
		if p != nil && p.recordID != 0 {
			v.VisitRecord(heap.RecordModule, p.recordID)
		}
	}
	if m.cycleRoot != nil && m.cycleRoot.recordID != 0 {
		v.VisitRecord(heap.RecordModule, m.cycleRoot.recordID)
	}
}

func (rec *moduleRecord) SweepRecordWeak(isMajor bool, isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) {
}

func (rec *moduleRecord) KillRecord() {
	id := rec.id
	if m := rec.m; m != nil {
		m.recordDead = true
		m.recordID = 0
		rec.m = nil
	}
	if rec.rt != nil && int(id) < len(rec.rt.moduleTable) {
		rec.rt.moduleTable[id] = nil
	}
}

// codeRecord wraps a regCode in the heap's RecordCode table without changing
// unsafe.Sizeof(regCode{}).
type codeRecord struct {
	rt         *Runtime
	w          weak.Pointer[regCode]
	recordID   uint32
	recordDead bool
}

func (c *codeRecord) TraceRecord(v *heap.Visitor) {}

func (c *codeRecord) SweepRecordWeak(isMajor bool, isLive func(heap.Ref) bool, isRecordLive func(heap.RecordTable, uint32) bool) {
}

func (c *codeRecord) KillRecord() {
	if c == nil {
		return
	}
	id := c.recordID
	c.recordDead = true
	c.recordID = 0
	if c.rt != nil && int(id) < len(c.rt.codeTable) && c.rt.codeTable[id] == c {
		c.rt.codeTable[id] = nil
	}
}

func traceClosure(cl *closure, v *heap.Visitor) {
	if cl == nil {
		return
	}
	if cl.realm != nil && cl.realm.recordID != 0 {
		v.VisitRecord(heap.RecordRealm, cl.realm.recordID)
	}
	if cl.closureCode != nil {
		if cl.closureCode.recordID != 0 {
			v.VisitRecord(heap.RecordTemplate, cl.closureCode.recordID)
		}
		if cl.closureCode.env != 0 {
			v.VisitRef(heap.Ref(cl.closureCode.env))
		}
		for _, a := range cl.closureCode.names {
			v.VisitAtom(uint32(a))
		}
		for _, c := range cl.closureCode.consts {
			if tid := c.templateID(); tid != 0 {
				v.VisitRecord(heap.RecordTemplate, tid)
			} else {
				v.VisitValue(c.HeapValue())
			}
		}
	}
	for _, u := range cl.upvalues {
		if u != 0 {
			v.VisitRef(heap.Ref(u))
		}
	}
}

// traceHeapRoots visits all strong VM roots on every heap collection.
func (r *Runtime) traceHeapRoots(v *heap.Visitor) {
	if r == nil {
		return
	}
	if r.bigFree != nil {
		r.bigFree.clear()
	}
	if r.shapes != nil {
		r.shapes.flushPendingShapes()
	}
	if r.Realm != nil {
		if r.Realm.recordID != 0 {
			v.VisitRecord(heap.RecordRealm, r.Realm.recordID)
		}
		// Always trace the active realm's objects during minor GC as well
		// (since RecordTable only traces records touched since last GC).
		(&realmRecord{rt: r, re: r.Realm}).TraceRecord(v)
	}
	if r.mainRealm != nil && r.mainRealm != r.Realm {
		if r.mainRealm.recordID != 0 {
			v.VisitRecord(heap.RecordRealm, r.mainRealm.recordID)
		}
		(&realmRecord{rt: r, re: r.mainRealm}).TraceRecord(v)
	}
	for _, re := range r.realmStack {
		if re != nil && re != r.Realm && re != r.mainRealm {
			if re.recordID != 0 {
				v.VisitRecord(heap.RecordRealm, re.recordID)
			}
			(&realmRecord{rt: r, re: re}).TraceRecord(v)
		}
	}
	if r.shapes != nil {
		for _, sh := range r.shapes.roots {
			if sh != nil && sh.recordID != 0 {
				v.VisitRecord(heap.RecordShape, sh.recordID)
			}
		}
		if r.shapes.poly != nil && r.shapes.poly.recordID != 0 {
			v.VisitRecord(heap.RecordShape, r.shapes.poly.recordID)
		}
	}
	// Well-known and registered symbols.
	wk := &r.wellKnown
	for _, sym := range [...]Symbol{
		wk.iterator, wk.asyncIterator, wk.hasInstance, wk.toPrimitive,
		wk.toStringTag, wk.species, wk.isConcatSpreadable, wk.unscopables,
		wk.match, wk.matchAll, wk.replace, wk.search, wk.split,
		wk.dispose, wk.asyncDispose,
	} {
		if sym != 0 {
			v.VisitRef(heap.Ref(sym))
		}
	}
	for _, sym := range r.symbolRegistry {
		if sym != 0 {
			v.VisitRef(heap.Ref(sym))
		}
	}
	if r.atoms != nil && !v.IsMajor() {
		for sym := range r.atoms.bySymbol {
			if sym != 0 {
				v.VisitRef(heap.Ref(sym))
			}
		}
	}
	v.VisitAtom(uint32(r.stackSlot))
	v.VisitAtom(uint32(r.hasInstanceAtom))
	for _, a := range r.regexpFlagAtoms {
		v.VisitAtom(uint32(a))
	}
	traceRegExp := func(re *regexp.Regexp) {
		if re == nil {
			return
		}
		if annex, ok := re.Annex().(*regexpAnnex); ok && annex != nil && annex.r == r {
			v.VisitTracedRef(annex.source)
			if annex.groups != nil {
				for _, a := range annex.groups.names {
					v.VisitAtom(uint32(a))
				}
				if annex.groups.shape != nil && annex.groups.shape.recordID != 0 {
					v.VisitRecord(heap.RecordShape, annex.groups.shape.recordID)
				}
			}
		}
	}
	for _, re := range r.regexpCache {
		traceRegExp(re)
	}
	for i := range r.regexpLits {
		traceRegExp(r.regexpLits[i].re)
	}
	// Cached runtime strings.
	if r.comma != 0 {
		v.VisitRef(heap.Ref(r.comma))
	}
	for _, s := range r.wordStrings {
		if s != 0 {
			v.VisitRef(heap.Ref(s))
		}
	}
	for _, s := range r.typeofStrs {
		if s != 0 {
			v.VisitRef(heap.Ref(s))
		}
	}
	if r.intStrings != nil {
		for _, s := range r.intStrings {
			if s != 0 {
				v.VisitRef(heap.Ref(s))
			}
		}
	}
	if r.charStrings != nil {
		for _, s := range r.charStrings {
			if s != 0 {
				v.VisitRef(heap.Ref(s))
			}
		}
	}
	if r.latin1Strings != nil {
		for _, s := range r.latin1Strings {
			if s != 0 {
				v.VisitRef(heap.Ref(s))
			}
		}
	}
	if !v.IsMajor() {
		for _, s := range r.keyStrings {
			if s != 0 {
				v.VisitRef(heap.Ref(s))
			}
		}
	}
	for _, e := range r.numberStrings {
		if e.text != 0 {
			v.VisitRef(heap.Ref(e.text))
		}
	}
	if !v.IsMajor() {
		for _, ka := range r.keyAtoms {
			if ka.s != 0 {
				v.VisitRef(heap.Ref(ka.s))
			}
		}
	}
	// Runtime queues, buffers, and transient state.
	for _, val := range r.keptAlive {
		v.VisitValue(val.HeapValue())
	}
	for _, o := range r.maybeUnhandled {
		if o != 0 {
			v.VisitRef(heap.Ref(o))
		}
	}
	traceJob := func(j *job) {
		v.VisitValue(j.ctx.HeapValue())
		v.VisitValue(j.value.HeapValue())
		v.VisitValue(j.val1.HeapValue())
		if j.obj != 0 {
			v.VisitRef(heap.Ref(j.obj))
		}
		if j.cap != nil {
			if j.cap.promise != 0 {
				v.VisitRef(heap.Ref(j.cap.promise))
			}
			v.VisitValue(j.cap.resolve.HeapValue())
			v.VisitValue(j.cap.reject.HeapValue())
		}
		if j.gen != nil {
			j.gen.TracePayload(v)
			if j.gen.self != 0 {
				v.VisitRef(heap.Ref(j.gen.self))
			}
		}
		if j.realm != nil && j.realm.recordID != 0 {
			v.VisitRecord(heap.RecordRealm, j.realm.recordID)
		}
	}
	for i := r.jobHead; i < len(r.microtasks); i++ {
		traceJob(&r.microtasks[i])
	}
	for _, j := range r.activeJobs {
		if j != nil {
			traceJob(j)
		}
	}
	for _, g := range r.activeGens {
		if g != nil {
			g.TracePayload(v)
		}
	}
	v.VisitValue(r.asyncCtx.HeapValue())
	for _, o := range r.joining {
		if o != 0 {
			v.VisitRef(heap.Ref(o))
		}
	}
	for _, o := range r.waitAsyncPromises {
		if o != 0 {
			v.VisitRef(heap.Ref(o))
		}
	}
	for _, val := range r.argStack {
		v.VisitValue(val.HeapValue())
	}
	for _, val := range r.splitBuf {
		v.VisitValue(val.HeapValue())
	}
	for _, val := range r.tailArgs {
		v.VisitValue(val.HeapValue())
	}
	if r.caught != nil {
		v.VisitValue(r.caught.Value.HeapValue())
	}
	v.VisitValue(r.pendingTail.callee.HeapValue())
	v.VisitValue(r.pendingTail.this.HeapValue())
	for _, a := range r.pendingTail.args {
		v.VisitValue(a.HeapValue())
	}
	for _, tc := range r.thisCells {
		v.VisitValue(tc.value.HeapValue())
	}
	for _, re := range r.regExtras {
		for _, val := range re.vals {
			v.VisitValue(val.HeapValue())
		}
	}
	for _, entry := range r.ctorsKnown {
		if entry.ctor != 0 {
			v.VisitRef(heap.Ref(entry.ctor))
		}
		if entry.shape != nil && entry.shape.recordID != 0 {
			v.VisitRecord(heap.RecordShape, entry.shape.recordID)
		}
	}
	// Cached cursors, scopes, string memos, and literal samples.
	if r.forInLast != nil {
		visitObjRef(v, r.forInLast.obj)
		r.forInLast.TracePayload(v)
	}
	if r.ofLast != nil {
		visitObjRef(v, r.ofLast.obj)
		r.ofLast.TracePayload(v)
	}
	if r.usingFree != nil {
		r.usingFree.TracePayload(v)
	}
	if r.dictKeys.shape != nil && r.dictKeys.shape.recordID != 0 {
		v.VisitRecord(heap.RecordShape, r.dictKeys.shape.recordID)
	}
	if r.dictKeys.keys != nil {
		for _, k := range r.dictKeys.keys.keys {
			v.VisitValue(k.HeapValue())
		}
		for _, a := range r.dictKeys.keys.atoms {
			v.VisitAtom(uint32(a))
		}
	}
	if r.dictKeys.rec != nil && r.dictKeys.rec.owner != heap.RefNull {
		v.VisitRef(r.dictKeys.rec.owner)
	}
	if r.caseMemo != nil {
		for i := range r.caseMemo.sets {
			for j := range r.caseMemo.sets[i] {
				visitStrRef(v, r.caseMemo.sets[i][j])
			}
		}
	}
	if r.concats != nil {
		for i := range r.concats.strs {
			for j := range r.concats.strs[i] {
				visitStrRef(v, r.concats.strs[i][j])
			}
		}
		for i := range r.concats.recent {
			visitStrRef(v, r.concats.recent[i].a)
			visitStrRef(v, r.concats.recent[i].b)
			visitStrRef(v, r.concats.recent[i].s)
		}
		for i := range r.concats.repeats {
			visitStrRef(v, r.concats.repeats[i])
		}
	}
	if r.concatMemo != nil {
		for i := range r.concatMemo.slots {
			visitStrRef(v, r.concatMemo.slots[i])
		}
		visitStrRef(v, r.concatMemo.recent.s)
		for i := range r.concatMemo.recent.refs {
			visitStrRef(v, r.concatMemo.recent.refs[i])
		}
	}
	for _, s := range r.arraySamples {
		visitObjRef(v, s.sample)
	}
	for _, s := range r.siteSamples {
		visitObjRef(v, s.o)
		for _, o := range s.pool {
			visitObjRef(v, o)
		}
	}
	v.VisitValue(r.treeSig.value.HeapValue())
	if r.modfetch != nil {
		for _, gf := range r.modfetch.fetches {
			if gf == nil {
				continue
			}
			visitObjRef(v, gf.cont.result)
			if gf.realm != nil && gf.realm.recordID != 0 {
				v.VisitRecord(heap.RecordRealm, gf.realm.recordID)
			}
			for m := range gf.seen {
				if m != nil && m.recordID != 0 {
					v.VisitRecord(heap.RecordModule, m.recordID)
				}
			}
		}
	}
	// Active call frames.
	for i := 0; i < r.frameDepth; i++ {
		f := r.frameAt(i)
		traceClosure(f.cl, v)
		v.VisitValue(f.this.HeapValue())
		v.VisitValue(f.newTarget.HeapValue())
		if f.callee != 0 {
			v.VisitRef(heap.Ref(f.callee))
		}
		for _, a := range f.args {
			v.VisitValue(a.HeapValue())
		}
		for _, u := range f.openUpvalues {
			if u != 0 {
				v.VisitRef(heap.Ref(u))
			}
		}
		for _, w := range f.withScopes {
			if w != 0 {
				v.VisitRef(heap.Ref(w))
			}
		}
		if f.evalVars != 0 {
			v.VisitRef(heap.Ref(f.evalVars))
		}
		if f.thisRef != nil {
			v.VisitValue(f.thisRef.value.HeapValue())
		}
	}
	r.traceJITRoots(v)
}

//go:noinline
func (t *shapeTree) flushPendingShapes() {
	if t == nil || len(t.pendingShapes) == 0 {
		return
	}
	pending := t.pendingShapes
	t.pendingShapes = t.pendingShapes[:0]
	for i, s := range pending {
		pending[i] = nil
		t.registerShapeOne(s)
	}
}

//go:noinline
func (t *shapeTree) registerShape(s *shape) {
	if t == nil {
		return
	}
	if len(t.pendingShapes) > 0 {
		t.flushPendingShapes()
	}
	t.registerShapeOne(s)
}

func (t *shapeTree) registerShapeOne(s *shape) {
	if t == nil || t.rt == nil || s == nil || s.recordID != 0 {
		return
	}
	if s.parent != nil && s.parent.recordID == 0 && s.parent.tree == t {
		t.registerShapeOne(s.parent)
	}
	r := t.rt
	if r.heap == nil || r.heapClosed {
		return
	}
	rec := &shapeRecord{rt: r, s: s}
	id := r.heap.RegisterRecord(heap.RecordShape, rec)
	rec.id = id
	atomic.StoreUint32(&s.recordID, id)
	s.recordDead = false
	if int(id) >= len(r.shapeTable) {
		grown := make([]*shape, max(int(id)+1, len(r.shapeTable)*2))
		copy(grown, r.shapeTable)
		r.shapeTable = grown
	}
	r.shapeTable[id] = s
}

// registerShapeDirect registers a standalone shape (such as a loose shape with
// s.tree == nil) in r's RecordShape table.
//
//go:noinline
func (r *Runtime) registerShapeDirect(s *shape) {
	if r == nil || r.heap == nil || r.heapClosed || s == nil || s.recordID != 0 {
		return
	}
	rec := &shapeRecord{rt: r, s: s}
	id := r.heap.RegisterRecord(heap.RecordShape, rec)
	rec.id = id
	atomic.StoreUint32(&s.recordID, id)
	s.recordDead = false
	if int(id) >= len(r.shapeTable) {
		grown := make([]*shape, max(int(id)+1, len(r.shapeTable)*2))
		copy(grown, r.shapeTable)
		r.shapeTable = grown
	}
	r.shapeTable[id] = s
}

// ensureShapeRecord returns s's RecordShape ID, registering s lazily if it was
// created on an inline hot path or without a shapeTree.
func (r *Runtime) ensureShapeRecord(s *shape) uint32 {
	if s == nil || s == noShape || s == dictShape {
		return 0
	}
	if s.recordID == 0 {
		if s.tree != nil {
			s.tree.registerShape(s)
		} else {
			r.registerShapeDirect(s)
		}
	}
	return s.recordID
}

// shapeByID looks up a shape by its RecordShape ID.
func (r *Runtime) shapeByID(id uint32) *shape {
	if int(id) >= len(r.shapeTable) {
		return nil
	}
	return r.shapeTable[id]
}

//go:noinline
func (r *Runtime) registerTemplateClosure(cl *closure) uint32 {
	if r == nil || r.heap == nil || r.heapClosed || cl == nil || cl.closureCode == nil {
		return 0
	}
	cc := cl.closureCode
	if cc.recordID != 0 {
		if int(cc.recordID) < len(r.templateTable) && r.templateTable[cc.recordID] == nil {
			r.templateTable[cc.recordID] = cl
		}
		return cc.recordID
	}
	rec := &templateRecord{rt: r, cl: cl, cc: cc}
	id := r.heap.RegisterRecord(heap.RecordTemplate, rec)
	rec.id = id
	cc.recordID = id
	cc.recordRT = r
	cc.recordDead = false
	if int(id) >= len(r.templateTable) {
		grown := make([]*closure, max(int(id)+1, len(r.templateTable)*2))
		copy(grown, r.templateTable)
		r.templateTable = grown
	}
	r.templateTable[id] = cl
	return id
}

//go:noinline
func (r *Runtime) registerTemplateRecord(cc *closureCode) uint32 {
	if r == nil || r.heap == nil || r.heapClosed || cc == nil {
		return 0
	}
	if cc.recordID != 0 {
		return cc.recordID
	}
	rec := &templateRecord{rt: r, cc: cc}
	id := r.heap.RegisterRecord(heap.RecordTemplate, rec)
	rec.id = id
	cc.recordID = id
	cc.recordRT = r
	cc.recordDead = false
	if int(id) >= len(r.templateTable) {
		grown := make([]*closure, max(int(id)+1, len(r.templateTable)*2))
		copy(grown, r.templateTable)
		r.templateTable = grown
	}
	return id
}

// templateClosureByID looks up a *closure template by its RecordTemplate ID.
func (r *Runtime) templateClosureByID(id uint32) *closure {
	if int(id) >= len(r.templateTable) {
		return nil
	}
	return r.templateTable[id]
}

// templateByID looks up a closureCode template by its RecordTemplate ID.
func (r *Runtime) templateByID(id uint32) *closureCode {
	if int(id) >= len(r.templateTable) || r.templateTable[id] == nil {
		return nil
	}
	return r.templateTable[id].closureCode
}

//go:noinline
func (r *Runtime) attachCodeRecord(cc *closureCode, rc *regCode) uint32 {
	if r == nil || r.heap == nil || r.heapClosed || cc == nil || rc == nil {
		return 0
	}
	if cc.codeRecordID != 0 {
		return cc.codeRecordID
	}
	rec := &codeRecord{rt: r, w: weak.Make(rc)}
	id := r.heap.RegisterRecord(heap.RecordCode, rec)
	rec.recordID = id
	cc.codeRecordID = id
	if cc.recordID != 0 {
		r.heap.TouchRecord(heap.RecordTemplate, cc.recordID)
	}
	if int(id) >= len(r.codeTable) {
		grown := make([]*codeRecord, max(int(id)+1, len(r.codeTable)*2))
		copy(grown, r.codeTable)
		r.codeTable = grown
	}
	r.codeTable[id] = rec
	return id
}

// codeByID looks up a regCode by its RecordCode ID.
func (r *Runtime) codeByID(id uint32) *regCode {
	if int(id) >= len(r.codeTable) || r.codeTable[id] == nil {
		return nil
	}
	return r.codeTable[id].w.Value()
}

//go:noinline
func (r *Runtime) registerRealmRecord(re *Realm) uint32 {
	if r == nil || r.heap == nil || r.heapClosed || re == nil {
		return 0
	}
	if re.recordID != 0 {
		return re.recordID
	}
	rec := &realmRecord{rt: r, re: re}
	id := r.heap.RegisterRecord(heap.RecordRealm, rec)
	rec.id = id
	re.recordID = id
	re.recordDead = false
	if int(id) >= len(r.realmTable) {
		grown := make([]*Realm, max(int(id)+1, len(r.realmTable)*2))
		copy(grown, r.realmTable)
		r.realmTable = grown
	}
	r.realmTable[id] = re
	return id
}

// realmByID looks up a Realm by its RecordRealm ID.
func (r *Runtime) realmByID(id uint32) *Realm {
	if int(id) >= len(r.realmTable) {
		return nil
	}
	return r.realmTable[id]
}

// touchModule marks m's RecordModule dirty for the next minor GC after a Go
// field of m receives a new heap reference (m.ns, m.deferredNS, m.topLevel).
func (r *Runtime) touchModule(m *Module) {
	if r != nil && r.heap != nil && m != nil && m.recordID != 0 {
		r.heap.TouchRecord(heap.RecordModule, m.recordID)
	}
}

// touchRealm marks re's RecordRealm dirty for the next minor GC so any young
// references written into re while it was active are traced after switching
// back to another realm (TestHeapRealmSwitch).
func (r *Runtime) touchRealm(re *Realm) {
	if r != nil && r.heap != nil && re != nil && re.recordID != 0 {
		r.heap.TouchRecord(heap.RecordRealm, re.recordID)
	}
}

//go:noinline
func (r *Runtime) registerModuleRecord(m *Module) uint32 {
	if r == nil || r.heap == nil || r.heapClosed || m == nil {
		return 0
	}
	if m.recordID != 0 {
		return m.recordID
	}
	rec := &moduleRecord{rt: r, m: m}
	id := r.heap.RegisterRecord(heap.RecordModule, rec)
	rec.id = id
	m.recordID = id
	m.recordRT = r
	m.recordDead = false
	if int(id) >= len(r.moduleTable) {
		grown := make([]*Module, max(int(id)+1, len(r.moduleTable)*2))
		copy(grown, r.moduleTable)
		r.moduleTable = grown
	}
	r.moduleTable[id] = m
	return id
}

// moduleByID looks up a Module by its RecordModule ID.
func (r *Runtime) moduleByID(id uint32) *Module {
	if int(id) >= len(r.moduleTable) {
		return nil
	}
	return r.moduleTable[id]
}
