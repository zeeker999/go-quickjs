package vm

import (
	"errors"
	"weak"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// Weak references and FinalizationRegistry backed directly by Runtime.heap's
// weak-sweeper phase (docs/engine-heap-design.md, "WeakRef and FinalizationRegistry").
//
// No Go weak.Pointer, runtime.AddCleanup, background goroutines, or mutexes
// are used. During Step 4 of every minor and major collection on Runtime.heap,
// sweepWeakCollections inspects registered WeakRef and FinalizationRegistry
// objects, clears dead targets, and queues finalization callbacks for targets
// that died, to be drained between jobs by runCleanups.

// keepDuringJob holds a value strongly until the next time the job queue
// drains (ClearKeptObjects in the specification).
func (r *Runtime) keepDuringJob(v Value) {
	r.keptAlive = append(r.keptAlive, v)
}

// releaseKeptValues drops the values held for the current job so targets can
// be collected once nothing else refers to them.
func (r *Runtime) releaseKeptValues() {
	if len(r.keptAlive) > 0 {
		clear(r.keptAlive)
		r.keptAlive = r.keptAlive[:0]
	}
}

// objFinalizer invokes fn when engine-heap object o is collected.
type objFinalizer struct {
	o  Object
	fn func()
}

// OnObjectCollected registers fn to run if engine-heap object o is reclaimed
// by the runtime's collector.
func (r *Runtime) OnObjectCollected(o Object, fn func()) {
	if o == 0 || fn == nil {
		return
	}
	r.objFinalizers = append(r.objFinalizers, objFinalizer{o: o, fn: fn})
}

// pendingCleanup is a finalization registration whose target has been
// collected, waiting to be delivered between jobs.
type pendingCleanup struct {
	registry Object
	cell     *finalizationCell
}

// sweepWeakCollections runs during Step 4 of every minor and major collection
// on Runtime.heap (after ephemeron fixed-point, before sweeping).
func (r *Runtime) sweepWeakCollections(isMajor bool, isLive func(heap.Ref) bool) {
	// 1. Sweep WeakRef objects.
	if r.shapes != nil && r.shapes.keyed != 0 && !isLive(heap.Ref(r.shapes.keyed)) {
		r.shapes.keyed = 0
	}
	r.sweepJITWeak(isMajor, isLive)
	if !isMajor {
		alwaysLive := func(heap.RecordTable, uint32) bool { return true }
		if r.Realm != nil {
			(&realmRecord{rt: r, re: r.Realm}).SweepRecordWeak(false, isLive, alwaysLive)
		}
		if r.mainRealm != nil && r.mainRealm != r.Realm {
			(&realmRecord{rt: r, re: r.mainRealm}).SweepRecordWeak(false, isLive, alwaysLive)
		}
		for _, re := range r.realmStack {
			if re != nil && re != r.Realm && re != r.mainRealm {
				(&realmRecord{rt: r, re: re}).SweepRecordWeak(false, isLive, alwaysLive)
			}
		}
		for _, cl := range r.templateTable {
			if cl != nil && cl.closureCode != nil && !cl.closureCode.recordDead {
				(&templateRecord{rt: r, cl: cl, cc: cl.closureCode}).SweepRecordWeak(false, isLive, alwaysLive)
			}
		}
	}
	if len(r.weakRefs) > 0 {
		kept := r.weakRefs[:0]
		for _, o := range r.weakRefs {
			if o == 0 || !isLive(heap.Ref(o)) {
				continue
			}
			if d, ok := r.objData(o).(*weakRefData); ok {
				if d.target.IsHeapRef() && !isLive(d.target.HeapValue().Ref()) {
					d.target = Undefined
				}
				if !d.target.IsUndefined() {
					kept = append(kept, o)
				}
			}
		}
		clear(r.weakRefs[len(kept):])
		r.weakRefs = kept
	}

	// 2. Sweep FinalizationRegistry objects.
	if len(r.finalizers) > 0 {
		kept := r.finalizers[:0]
		for _, o := range r.finalizers {
			if o == 0 || !isLive(heap.Ref(o)) {
				continue
			}
			kept = append(kept, o)
			d, ok := r.objData(o).(*finalizationData)
			if !ok {
				continue
			}
			for _, c := range d.cells {
				if c.unregistered || c.done {
					continue
				}
				if c.target.IsHeapRef() && !isLive(c.target.HeapValue().Ref()) {
					c.done = true
					c.target = Undefined
					c.token = Undefined
					c.hasTok = false
					r.pendingCleanups = append(r.pendingCleanups, pendingCleanup{
						registry: o,
						cell:     c,
					})
					continue
				}
				if c.hasTok && c.token.IsHeapRef() && !isLive(c.token.HeapValue().Ref()) {
					c.token = Undefined
					c.hasTok = false
				}
			}
		}
		clear(r.finalizers[len(kept):])
		r.finalizers = kept
	}

	// 2b. Drop queued cleanups whose registry died so a dead FinalizationRegistry
	// never keeps a dropped realm alive before runCleanups drains.
	if len(r.pendingCleanups) > 0 {
		kept := r.pendingCleanups[:0]
		for _, p := range r.pendingCleanups {
			if p.registry == 0 || !isLive(heap.Ref(p.registry)) {
				continue
			}
			kept = append(kept, p)
		}
		clear(r.pendingCleanups[len(kept):])
		r.pendingCleanups = kept
	}

	// 3. Sweep host object finalizers (e.g. Go iterator sequence stops).
	if len(r.objFinalizers) > 0 {
		kept := r.objFinalizers[:0]
		for _, f := range r.objFinalizers {
			if f.o == 0 || !isLive(heap.Ref(f.o)) {
				if f.fn != nil {
					f.fn()
				}
				continue
			}
			kept = append(kept, f)
		}
		clear(r.objFinalizers[len(kept):])
		r.objFinalizers = kept
	}

	// 4. Sweep weak array literal samples, template inline/call caches, and realm primProps.
	for _, s := range r.arraySamples {
		if s.weak != 0 && !isLive(heap.Ref(s.weak)) {
			s.weak = 0
		}
	}
	deadObj := func(o Object) bool {
		return o != 0 && o != absentHolder && !isLive(heap.Ref(o))
	}
	alwaysLiveRec := func(heap.RecordTable, uint32) bool { return true }
	sweepPropCache := func(cc *closureCode, c *propCache) {
		if deadObj(c.p1) || deadObj(c.p2) {
			*c = propCache{shape: noShape, ownShape: noShape}
			cc.noteICSwept()
			return
		}
		if c.poly != nil {
			n := 0
			for j := 0; j < int(c.poly.n); j++ {
				e := c.poly.entries[j]
				if deadObj(e.p1) || deadObj(e.p2) {
					continue
				}
				c.poly.entries[n] = e
				n++
			}
			if n != int(c.poly.n) {
				cc.noteICSwept()
			}
			c.poly.n = uint8(n)
			if !isMajor && c.poly.sweepSeenWeak(false, isLive, alwaysLiveRec) {
				cc.noteICSwept()
			}
			if n == 0 && !c.poly.hasSeen() {
				c.poly = nil
			}
		}
	}
	if !isMajor {
		for _, cl := range r.templateTable {
			if cl == nil || cl.closureCode == nil || cl.recordDead {
				continue
			}
			for i := range cl.ic {
				sweepPropCache(cl.closureCode, &cl.ic[i])
			}
			if cl.fwd != nil {
				for i := range cl.fwd {
					sweepPropCache(cl.closureCode, &cl.fwd[i])
				}
			}
			for i := range cl.regCalls {
				rc := &cl.regCalls[i]
				if deadObj(rc.callee) || (rc.this.IsHeapRef() && !isLive(rc.this.HeapValue().Ref())) {
					*rc = regCallCache{}
				}
			}
			for i := range cl.regSeen {
				if o := cl.regSeen[i].callee; o != 0 && !isLive(heap.Ref(o)) {
					cl.regSeen[i] = regCallSeen{kind: regSeenDied}
				}
			}
			cl.closureCode.sweepJITWeak(false, isLive, alwaysLiveRec)
		}
	}
	deadAtom := func(a Atom) bool {
		return isMajor && r.atoms != nil && !r.atoms.isLiveAtom(a, isLive)
	}
	for i := range r.keyAtoms {
		ka := &r.keyAtoms[i]
		if (ka.s != 0 && !isLive(heap.Ref(ka.s))) || (!ka.none && deadAtom(ka.atom)) {
			*ka = keyAtom{}
		}
	}
	for i := range r.keyStrings {
		if r.keyStrings[i] != 0 && (!isLive(heap.Ref(r.keyStrings[i])) || deadAtom(Atom(i))) {
			r.keyStrings[i] = 0
		}
	}
	if r.json != nil && isMajor {
		for i := range r.json.keys {
			if r.json.keys[i] != 0 && deadAtom(r.json.keys[i]) {
				r.json.keys[i] = 0
			}
		}
	}
	for _, re := range r.realmTable {
		if re == nil || re.recordDead {
			continue
		}
		for i := range re.primProps {
			if deadObj(re.primProps[i].proto) || deadAtom(re.primProps[i].key) {
				re.primProps[i] = primEntry{}
			}
		}
		if re.primAbsent != nil {
			for i := range re.primAbsent {
				if deadObj(re.primAbsent[i].proto) || deadAtom(re.primAbsent[i].key) {
					re.primAbsent[i] = primAbsentEntry{}
				}
			}
		}
		for i := range re.forInChains {
			if deadObj(re.forInChains[i].proto) {
				re.forInChains[i] = forInChain{}
			}
		}
		if re.usingFree != nil && deadObj(re.usingFree.self) {
			re.usingFree = nil
		}
		re.sweepExecReuse(isLive)
		if re.shared != nil {
			for i := range re.shared {
				e := &re.shared[i]
				if deadObj(e.p1) || deadObj(e.p2) || deadAtom(e.key) {
					*e = sharedEntry{}
				}
			}
		}
		if re.deep != nil {
			for i := range re.deep {
				e := &re.deep[i]
				if deadAtom(e.key) {
					*e = deepAdd{}
					continue
				}
				for j := int32(0); j < e.n && j < deepAddDepth; j++ {
					if deadObj(e.up[j]) {
						*e = deepAdd{}
						break
					}
				}
			}
		}
		if re.has != nil && re.has != &hasNone {
			for i := range re.has {
				e := &re.has[i]
				if deadObj(e.proto) || (e.key != 0 && !isLive(heap.Ref(e.key))) {
					*e = hasEntry{}
				}
			}
		}
	}
	if m := r.weakMaps; m != nil {
		// Drop any detached turnCaches held weakly across a GC so stale Object,
		// String, or shape refs from before the collection cannot be restored.
		if m.turn.held == nil {
			m.turn.away = weak.Pointer[turnCaches]{}
		} else if isMajor {
			if len(m.turn.held.owns) != 0 {
				m.turn.gens++
				m.turn.held.gen = m.turn.gens
				clear(m.turn.held.owns)
				m.turn.held.owns = m.turn.held.owns[:0]
			}
			if len(m.calls.megas) != 0 {
				r.megaOwnsAway()
			}
		}
	}
	if len(r.strConsts) > 0 {
		for k, s := range r.strConsts {
			if s == 0 || !isLive(heap.Ref(s)) {
				delete(r.strConsts, k)
			}
		}
	}
	if isMajor && r.shapes != nil {
		for k, w := range r.shapes.weakEdges {
			s := w.Value()
			if s == nil || s.recordDead {
				delete(r.shapes.weakEdges, k)
			}
		}
		if r.shapes.swept != nil && r.shapes.stats.Sweeps > 0 {
			r.shapes.swept.Store(true)
		}
	}
	if isMajor && r.atoms != nil {
		r.atoms.sweepDead(isLive)
	}
}

// runCleanups invokes queued finalization callbacks between jobs.
func (r *Runtime) runCleanups() {
	if len(r.pendingCleanups) == 0 {
		return
	}
	pending := r.pendingCleanups
	r.pendingCleanups = nil
	for _, p := range pending {
		c := p.cell
		if c == nil || c.unregistered {
			continue
		}
		held := c.held
		c.held = Undefined
		c.unregistered = true
		d, ok := r.objData(p.registry).(*finalizationData)
		if !ok || !r.isCallable(d.cleanup) {
			continue
		}
		prev := r.asyncCtx
		r.asyncCtx = d.ctx
		_, err := r.call(d.cleanup, Undefined, []Value{held})
		r.asyncCtx = prev
		if err != nil {
			r.reportUncaught(err)
		}
	}
	r.pruneRegistries()
}

// reportUncaught hands the host an exception a job threw that nothing can
// catch.
func (r *Runtime) reportUncaught(err error) {
	var thrown *Thrown
	if r.onUncaughtException != nil && errors.As(err, &thrown) {
		r.onUncaughtException(err)
	}
}

// watchForCollection registers a FinalizationRegistry cell for engine-heap
// weak sweeping and keeps the registry alive while its callback's realm is live.
func (r *Runtime) watchForCollection(reg Object, cell *finalizationCell, _ Value) {
	cell.registry = reg
	keepRegistry[struct{}](r, reg)
	r.heap.ObjectBarrier(heap.Ref(reg))
}
