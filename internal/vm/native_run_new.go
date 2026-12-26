//go:build amd64 || arm64

package vm

import (
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// native_run.go's, from the native dispatcher's constructions on, in a file
// of its own after the layout lock's pad CN (native_run_n_layoutpad.go), so
// that what the JIT's hooks add before it in native_run_builtin.go moves
// none of it (docs/optimizing.md, "The layout lock").

// nativeNew is new_w's object, made for the native handler through callH
// with no exit, as closure_w's calls nativeClosure: the construction's
// with the constructor its site's cache holds (regCallConstruct), which
// the handler has checked is R[A], made as regCtorThis makes it and put
// in R[A+1], the frame's this. It reports 1 for the handler to enter the
// constructor with it; 3 where the handler may first make the stores of
// the constructor's initializer plan, or of its forwarder's method's
// (regCode's initPlan, fwdKind), itself, without a frame -- the JIT not
// running, whose frames have feedback to give, an interrupt not due, and
// the frames the body would have had within the limit, so that its
// RangeError is the frame's -- and enter it where they do not all
// validate; 2 where the constructor is a body that only stores its
// parameters in this, which leafCall has done, R[B] the object; and 0
// where the construction is Go's (rsNewW): a prototype that is no data
// property holding an object, a root whose room is not settled, a leaf
// body leafCall does not answer. It throws nothing and runs no code, and
// reads of the top frame its closure alone, the context's: a frame Go has
// not made stays Go's to make (nativeMake), the constructor's frame,
// written whole, above it.
//
//go:nocheckptr
func nativeNew(regs *[1 << 16]Value, w bytecode.RInstr, pc int, ctx *nativeCtx) int {
	r := ctx.st.r
	e := &(*closure)(nativePtr(&ctx.cl)).regCalls[w.C()]
	o := e.callee
	fd := r.objFn(o)
	obj := r.regCtorThis(e, fd)
	if obj == 0 {
		return 0
	}
	a := int(w.A())
	regs[a+1] = Obj(obj)
	ctx.scratch[sThisRef] = 0
	if fd.ctorKind == ctorDerived {
		// A derived class's frame, with its this binding, which the
		// handler gives the frame, holding the object until super()
		// binds it, as regRunFD makes one.
		ctx.thisRef = r.regThisBinding(e.rc, Obj(obj))
		ctx.scratch[sThisRef] = uint64(uintptr(unsafe.Pointer(ctx.thisRef)))
		return 1
	}
	if c := e.rc; (len(c.initPlan) > 0 && r.frameDepth < r.maxFrames || c.fwdKind != 0 && r.frameDepth+1 < r.maxFrames) &&
		r.interruptCounter > 1 && !r.jitOn() {
		if cf := e.ctor; cf != nil && cf.initN == 0 && cf.enterDirect == 0 {
			if cf.initTries == 0 {
				cf.initTries = 1
			} else {
				cf.initTries = 2
				if len(c.initPlan) > 0 {
					r.cacheNativeCtorInit(e)
				} else if c.fwdKind == fwdApply {
					r.cacheNativeForwardInit(e)
				}
				if cf.initN == 0 {
					cf.enterDirect = 1
				}
			}
		}
		if c.fwdKind != 0 {
			// The handler reads the method of obj's shape at the
			// forwarder's site, or in its table where the site has given
			// up, which leafForward would have filled (fwdCache).
			site := int(c.fwdSites & 0xffff)
			r.fwdCache(e.cl, site, obj, e.cl.names[c.siteName[site]])
		}
		return 3
	}
	if leaf := leafKind(e.cl); leaf != bytecode.LeafNone && leaf != bytecode.LeafPure && leaf != bytecode.LeafForward {
		if _, done := r.leafCall(e.cl, obj, regs[a+2:a+2+int(w.X())]); !done {
			return 0
		}
		if leaf == bytecode.LeafSetThis && e.ctor != nil && e.ctor.initN == 0 {
			r.cacheNativeCtorInit(e)
		}
		regs[w.B()] = Obj(obj)
		return 2
	}
	if cf := e.ctor; cf != nil && cf.initN == 0 && cf.enterDirect == 0 && e.rc != nil {
		if cf.initTries == 0 {
			cf.initTries = 1
		} else {
			cf.initTries = 2
			if len(e.rc.initPlan) > 0 {
				r.cacheNativeCtorInit(e)
			} else if e.rc.fwdKind == fwdApply {
				r.cacheNativeForwardInit(e)
			}
			if cf.initN == 0 {
				cf.enterDirect = 1
			}
		}
	}
	return 1
}

// cacheNativeCtorPlan populates cf's final shape, arg mapping, zeroMask, and
// prototype-chain guard from an initializer closure cl whose regCode.initPlan
// stores <= 8 inline properties from cf.root.
func (r *Runtime) cacheNativeCtorPlan(cf *ctorFast, cl *closure) bool {
	if cf == nil || cf.root == nil || cl == nil || cl.reg == nil || cl.ic == nil {
		return false
	}
	plan := cl.reg.initPlan
	if len(plan) == 0 || len(plan) > 8 || len(plan) > int(cf.room) {
		return false
	}
	s := cf.root
	var p1, p2 Object
	var s1, s2 *shape
	var argIdx uint64
	var zeroMask uint8
	for i, w := range plan {
		site := int(w >> 16)
		p := int((w >> 1) & 0x7fff)
		if site >= len(cl.ic) || p > 255 {
			return false
		}
		ic := &cl.ic[site]
		if ic.shape != s || ic.next == nil || ic.getter || ic.cell != nil || ic.next.recordID == 0 || int(ic.next.n) != i+1 {
			return false
		}
		if i == 0 {
			p1, s1, p2, s2 = ic.p1, ic.s1, ic.p2, ic.s2
		} else if ic.p1 != p1 || ic.s1 != s1 || ic.p2 != p2 || ic.s2 != s2 {
			return false
		}
		argIdx |= uint64(p) << (8 * uint(i))
		if w&1 != 0 {
			zeroMask |= 1 << uint(i)
		}
		s = ic.next
	}
	if s.recordID == 0 || int(s.n) != len(plan) {
		return false
	}
	if (p1 != 0 && (s1 == nil || s1.recordID == 0)) || (p2 != 0 && (s2 == nil || s2.recordID == 0)) {
		return false
	}
	cf.final = remember(s)
	cf.p1 = p1
	if s1 != nil {
		cf.s1 = remember(s1)
	}
	cf.p2 = p2
	if s2 != nil {
		cf.s2 = remember(s2)
	}
	cf.argIdx = argIdx
	cf.zeroMask = zeroMask
	cf.initN = uint8(len(plan))
	return true
}

// cacheNativeCtorInit caches a direct constructor's initPlan (or pure RSetProp
// LeafSetThis body) on e.ctor so RNewW can bump-allocate and populate the
// instance in native code.
func (r *Runtime) cacheNativeCtorInit(e *regCallCache) {
	cf := e.ctor
	if cf == nil || cf.root == nil {
		return
	}
	if e.cl.reg != nil && len(e.cl.reg.initPlan) > 0 {
		r.cacheNativeCtorPlan(cf, e.cl)
		return
	}
	c := e.cl.reg
	if c == nil {
		return
	}
	code := c.rc.Code
	s := cf.root
	var p1, p2 Object
	var s1, s2 *shape
	var argIdx uint64
	n := 0
	for i := 0; i < len(code) && code[i].Op() == bytecode.RSetProp; i++ {
		if i >= 8 {
			return
		}
		w := code[i]
		p := int(w.B()) - 2
		if p < 0 || p > 255 {
			return
		}
		ic := &e.cl.ic[w.C()]
		if ic.shape != s || ic.next == nil || ic.getter || ic.cell != nil || ic.next.recordID == 0 || int(ic.next.n) != i+1 {
			return
		}
		if i == 0 {
			p1, s1, p2, s2 = ic.p1, ic.s1, ic.p2, ic.s2
		} else if ic.p1 != p1 || ic.s1 != s1 || ic.p2 != p2 || ic.s2 != s2 {
			return
		}
		argIdx |= uint64(p) << (8 * uint(i))
		s = ic.next
		n++
	}
	if n == 0 || n > int(cf.room) || s.recordID == 0 || int(s.n) != n {
		return
	}
	if (p1 != 0 && (s1 == nil || s1.recordID == 0)) || (p2 != 0 && (s2 == nil || s2.recordID == 0)) {
		return
	}
	cf.final = remember(s)
	cf.p1 = p1
	if s1 != nil {
		cf.s1 = remember(s1)
	}
	cf.p2 = p2
	if s2 != nil {
		cf.s2 = remember(s2)
	}
	cf.argIdx = argIdx
	cf.zeroMask = 0
	cf.initN = uint8(n)
}

// cacheNativeForwardInit inspects a fwdApply constructor (such as Class.create's
// `this.initialize.apply(this, arguments)`) and, when proto's method is a plain
// closure of this realm with a warmed initPlan and Function.prototype.apply is
// intact, caches the forwarded initializer plan on e.ctor so RNewW can
// bump-allocate and populate the instance without entering either frame.
func (r *Runtime) cacheNativeForwardInit(e *regCallCache) {
	cf := e.ctor
	if cf == nil || cf.root == nil || cf.proto == 0 || e.rc == nil || e.rc.fwdKind != fwdApply {
		return
	}
	methodSite := int(e.rc.fwdSites & 0xffff)
	fnSite := int(e.rc.fwdSites >> 16)
	if methodSite >= len(e.rc.siteName) || fnSite >= len(e.rc.siteName) {
		return
	}
	methodAtom := e.cl.names[e.rc.siteName[methodSite]]
	fnAtom := e.cl.names[e.rc.siteName[fnSite]]
	// Look up methodAtom as an own plain data property on cf.proto.
	protoSh := r.objShape(cf.proto)
	if protoSh == nil || protoSh.loose || protoSh.recordID == 0 {
		return
	}
	mIdx := r.objFindOwn(cf.proto, methodAtom)
	if mIdx < 0 || protoSh.keys[mIdx].flags&(propAccessor|propPrivate|propDeleted|propUninit) != 0 {
		return
	}
	mVal := r.objValAt(cf.proto, int(mIdx))
	if !mVal.IsObject() {
		return
	}
	initFn := mVal.Object()
	fd := r.objFn(initFn)
	if fd == nil || fd.closure == nil || fd.bound || fd.arrow || fd.extra != nil || fd.closure.realm != r.Realm {
		return
	}
	initCl := fd.closure
	if initCl.reg == nil || len(initCl.reg.initPlan) == 0 || initCl.reg.args || initCl.reg.newTarget {
		return
	}
	// Verify initFn has no own fnAtom and inherits intrinsic apply from Function.prototype.
	initFnSh := r.objShape(initFn)
	if initFnSh == nil || initFnSh.loose || initFnSh.recordID == 0 || initFnSh.proto != r.proto.function ||
		r.objFindOwn(initFn, fnAtom) >= 0 {
		return
	}
	fnProto := r.proto.function
	fnProtoSh := r.objShape(fnProto)
	if fnProtoSh == nil || fnProtoSh.loose || fnProtoSh.recordID == 0 {
		return
	}
	aIdx := r.objFindOwn(fnProto, fnAtom)
	if aIdx < 0 || fnProtoSh.keys[aIdx].flags&(propAccessor|propPrivate|propDeleted|propUninit) != 0 {
		return
	}
	aVal := r.objValAt(fnProto, int(aIdx))
	if !aVal.IsObject() || aVal.Object() != r.applyFn {
		return
	}
	if !r.cacheNativeCtorPlan(cf, initCl) {
		return
	}
	// Ensure cf.p1 covers cf.proto so leafInit validates cf.proto's shape!
	if cf.p1 == 0 {
		cf.p1 = cf.proto
		cf.s1 = remember(protoSh)
	} else if cf.p1 != cf.proto {
		cf.initN = 0
		return
	}
	cf.initFn = initFn
	cf.initFnShape = remember(initFnSh)
	cf.initCC = initCl.closureCode
	cf.fnProto = fnProto
	cf.fnProtoShape = remember(fnProtoSh)
	cf.applyFn = r.applyFn
	cf.initMethodIdx = int32(mIdx)
	cf.applyIdx = int32(aIdx)
}

// nativeSuper is super_call's and super_forward's entry of the parent
// constructor, made for the native handler through callH with no exit:
// in a derived class's constructor's own frame whose this super() has
// not bound yet, of a class with no fields of its own, the parent its
// constructor's prototype, a constructor the handler enters as a register
// frame (regCtorEntered), its window made at the stack's top -- the
// parent, the frame's this and the arguments, the registers' from C or
// the frame's own -- with its this binding where it is a derived class's,
// and its new.target the frame's, as superCall makes the call. It reports
// 1 for the handler to enter it, the context's super the entry, and 0
// where super() is Go's (rhSuperCall). It throws nothing and runs no
// code.
//
//go:nocheckptr
func nativeSuper(regs *[1 << 16]Value, w bytecode.RInstr, pc int, ctx *nativeCtx) int {
	if ctx.framed < ctx.depth {
		ctx.st.r.nativeMakeTop(ctx)
	}
	f := (*frame)(nativePtr(&ctx.nf))
	r := ctx.st.r
	if f.cl.fn.Kind != bytecode.KindDerivedConstructor || f.thisRef == nil || f.thisRef.init || !f.this.IsObject() ||
		f.callee == 0 || !f.newTarget.IsObject() {
		return 0
	}
	fd := r.objFn(f.callee)
	if fd == nil || fd.fieldInit() != 0 {
		return 0
	}
	if c := fd.superCtor(); c != 0 && c != f.callee {
		if cfd := r.objFn(c); cfd == nil || cfd.fieldInit() != 0 {
			return 0
		}
	}
	parent := r.parentConstructorOf(f)
	if parent == 0 {
		return 0
	}
	pfd := r.objFn(parent)
	if pfd == nil {
		return 0
	}
	cl, rc, ok := r.regCtorEntered(parent, pfd)
	if !ok {
		return 0
	}
	var args []Value
	if w.Op() == bytecode.RSuperForward {
		args = f.args
	} else {
		lo := int(w.C())
		args = regs[lo : lo+int(w.B()) : lo+int(w.B())]
	}
	// Past the frame record's two registers (nativeRecord).
	wb := r.stackTop + bytecode.RFrameRecRegs
	if wb+2+len(args) > len(r.stack) {
		return 0
	}
	regNextFrameClear(r)
	win := r.nativeWindow(wb, len(args))
	win[0], win[1] = Obj(parent), f.this
	copy(win[2:], args)
	ctx.scratch[sThisRef] = 0
	if pfd.ctorKind == ctorDerived {
		ctx.thisRef = r.regThisBinding(rc, f.this)
		ctx.scratch[sThisRef] = uint64(uintptr(unsafe.Pointer(ctx.thisRef)))
	}
	ctx.super = regCallCache{callee: parent, cl: cl, rc: rc, kind: regCallEnter}
	ctx.scratch[sE] = uint64(uintptr(unsafe.Pointer(&ctx.super)))
	ctx.scratch[sWin] = uint64(uintptr(unsafe.Pointer(&win[0])))
	ctx.scratch[sArgc] = uint64(len(args))
	ctx.scratch[sNewTgt] = uint64(f.newTarget)
	return 1
}

// nativeApply is apply_args's entry of its target, f.apply(this,
// arguments) by the realm's Function.prototype.apply, made for the native
// handler through callH with no exit: f a function the handler enters as
// call_w enters the callee its cache holds (regCallKind), its window made
// at the stack's top -- f, the this, as its kind takes it, and the frame's
// arguments as regApplyArgs hands them on -- without apply's frame, which
// a stack trace and a caller pass over. It reports 1 for the handler to
// enter it, the context's super the entry, and 0 where the call is Go's
// (rsApplyArgs); 3 where the handler may first make the stores of f's
// initializer plan (regCode's initPlan) itself, on the this, an object,
// without f's frame, as nativeNew's 3 says, and enter f where they do not
// all validate. It throws nothing and runs no code.
//
//go:nocheckptr
func nativeApply(regs *[1 << 16]Value, w bytecode.RInstr, pc int, ctx *nativeCtx) int {
	if ctx.framed < ctx.depth {
		ctx.st.r.nativeMakeTop(ctx)
	}
	f := (*frame)(nativePtr(&ctx.nf))
	r := ctx.st.r
	b := int(w.B())
	target, apply, this := regs[b], regs[b+1], regs[b+2]
	if !apply.IsObject() || apply.Object() != r.applyFn || !target.IsObject() {
		return 0
	}
	o := target.Object()
	if jitBuilt && r.jitOn() {
		// The call's feedback: the function apply calls (jitRegApplyMet).
		r.jitRegApplyMet(f, ctx.st.c, pc, o)
	}
	fd := r.objFn(o)
	if fd == nil || fd.closure == nil || fd.bound || r.nodeQuirks {
		// With Node's quirks, f.arguments reads the arguments as apply
		// passed them (regDirectLegacy): Go's.
		return 0
	}
	cl, rc, kind, ethis, enter := r.regCallKind(fd, true, ctx.st.c)
	switch {
	case !enter || regTypedCross(rc, ctx.st.c):
		return 0
	case kind == regCallThis:
		this = ethis
	case kind == regCallObjThis:
		if !this.IsObject() {
			return 0
		}
	case kind != regCallEnter:
		return 0
	}
	args := f.args
	if f.cl.fn.MappedArguments {
		n := min(f.cl.fn.ParamCount, len(args), len(f.locals))
		for i := 0; i < n; i++ {
			if !f.locals[i].sameBits(args[i]) {
				// A parameter has been assigned, which a mapped object
				// would show: regApplyArgs's.
				return 0
			}
		}
	}
	// Past the frame record's two registers (nativeRecord).
	wb := r.stackTop + bytecode.RFrameRecRegs
	if wb+2+len(args) > len(r.stack) {
		return 0
	}
	regNextFrameClear(r)
	win := r.nativeWindow(wb, len(args))
	win[0], win[1] = target, this
	copy(win[2:], args)
	ctx.super = regCallCache{callee: o, cl: cl, rc: rc, kind: regCallEnter}
	ctx.scratch[sE] = uint64(uintptr(unsafe.Pointer(&ctx.super)))
	ctx.scratch[sWin] = uint64(uintptr(unsafe.Pointer(&win[0])))
	ctx.scratch[sArgc] = uint64(len(args))
	if len(rc.initPlan) > 0 && rc.initNew == 0 && this.IsObject() && r.frameDepth < r.maxFrames && r.interruptCounter > 1 && !r.jitOn() {
		return 3
	}
	return 1
}

// nativeWindow is the window nativeSuper, nativeApply and nativeReflect
// write at wb, past the stack's top, for the handler to enter the callee
// in: its function, its this and argc arguments, the stack's high water
// raised past them first. The handler's entry raises it past the callee's
// registers, but it may leave the call to Go before then -- a callee whose
// calls go to the JIT, a depth or an interrupt its entry checks -- or enter
// a callee whose registers end before the arguments do: the window's slots
// had been left past the high water, which endTurn does not clear and a
// closed runtime's stack went back to the pool with (ReleaseClosed).
func (r *Runtime) nativeWindow(wb, argc int) []Value {
	end := wb + 2 + argc
	r.stackWritten(end)
	return r.stack[wb:end:end]
}

// regNextFrameClear clears what the last user of the frame record a call
// at the runtime's depth now takes left that a register frame has none of
// (regClearFrame): Go's call of the same callee, apply's or super()'s,
// leaves it the built-in's native frame, and the handler, which leaves a
// record so left to Go, would have left every call after it to Go.
func regNextFrameClear(r *Runtime) {
	if off := r.frameDepth - r.frameBase; uint(off) < uint(len(r.cur)) {
		if nf := &r.cur[off]; nf.thisRef != nil || nf.withScopes != nil || nf.evalVars != 0 || nf.native != "" {
			regClearFrame(nf)
		}
	}
}

// nativeReflect is a call of the realm's Reflect.construct, its site's
// cached built-in, Reflect.construct(F, args, newTarget), made for the
// call handler through callH with no exit: a construction with F, a
// constructor new_w's handler enters (regCtorEntered), of a plain array
// of arguments with no holes, and a new.target, F where none is given, a
// function whose own prototype is a data property holding an object --
// its object made as constructWithTarget makes it, of new.target's
// prototype and of the root that prototype keeps or F's own,
// its window made at the stack's top, a derived class's frame given its this
// binding. It reports 1 for the handler to enter F, the context's super
// the entry, its new.target the scratch's sNewTgt; 2 where F is a body
// that only stores its parameters in this, which leafCall has done, R[B]
// the object; and 0 where the call is Go's (the built-in's). It throws
// nothing and runs no code.
//
//go:nocheckptr
func nativeReflect(regs *[1 << 16]Value, w bytecode.RInstr, pc int, ctx *nativeCtx) int {
	if ctx.framed < ctx.depth {
		ctx.st.r.nativeMakeTop(ctx)
	}
	r := ctx.st.r
	a, argc := int(w.A()), int(w.X())
	if argc < 2 || !regs[a+2].IsObject() || !regs[a+3].IsObject() {
		return 0
	}
	o := regs[a+2].Object()
	fd := r.objFn(o)
	if fd == nil {
		return 0
	}
	cl, rc, ok := r.regCtorEntered(o, fd)
	if !ok || r.nodeQuirks && !cl.fn.Strict && !rc.args {
		// With Node's quirks, a sloppy f.arguments reads the arguments as
		// passed (regScopedLegacy): Go's.
		return 0
	}
	nt := o
	if argc > 2 {
		if !regs[a+4].IsObject() {
			return 0
		}
		nt = regs[a+4].Object()
	}
	if nfd := r.objFn(nt); nfd == nil || nfd.ctorKind == ctorNone || r.objClass(nt) != ClassFunction {
		return 0
	}
	arr := regs[a+3].Object()
	if r.objClass(arr) != ClassArray || r.objFlags(arr)&objHasSparseElements != 0 {
		return 0
	}
	args := r.objElems(arr)
	for _, v := range args {
		if isHole(v) {
			return 0
		}
	}
	p := r.objGetOwnVisible(nt, atomPrototype)
	if !p.ok() || p.flags()&propAccessor != 0 || !p.value().IsObject() {
		return 0
	}
	proto := p.value().Object()
	// A distinct new.target can alternate with others at the same
	// constructor. Start at the root its prototype already keeps
	// (keptCtorRoot), without replacing the constructor's own root.
	// Its slack may be another constructor's: size by this body.
	var root *shape
	room := int(cl.fn.ThisProps)
	if ps := r.objShape(proto); nt != o && ps != nil && ps.unique {
		if k := ps.protoRoot(); k != nil && k.rootClass == ctorRootClass && k.tree == r.shapes && k.proto == proto {
			root = k
		}
	}
	if root == nil {
		root = r.shapes.ctorRoot(fd, proto)
		if fd.ctorKind == ctorDerived {
			root.noteBuilt(fd, 0)
		}
		room = root.roomFor(fd)
	}
	// Past the frame record's four registers (nativeRecord).
	wb := r.stackTop + bytecode.RFrameRecRegs
	if wb+2+len(args) > len(r.stack) {
		return 0
	}
	obj := r.newOrdinary(fd, root, proto, room)
	if obj == 0 {
		return 0
	}
	if leaf := leafKind(cl); fd.ctorKind != ctorDerived && leaf != bytecode.LeafNone && leaf != bytecode.LeafPure && leaf != bytecode.LeafForward {
		if _, done := r.leafCall(cl, obj, args); done {
			regs[w.B()] = Obj(obj)
			return 2
		}
		return 0
	}
	regNextFrameClear(r)
	win := r.nativeWindow(wb, len(args))
	win[0], win[1] = Obj(o), Obj(obj)
	copy(win[2:], args)
	ctx.scratch[sThisRef] = 0
	if fd.ctorKind == ctorDerived {
		ctx.thisRef = r.regThisBinding(rc, Obj(obj))
		ctx.scratch[sThisRef] = uint64(uintptr(unsafe.Pointer(ctx.thisRef)))
	}
	ctx.super = regCallCache{callee: o, cl: cl, rc: rc, kind: regCallEnter}
	ctx.scratch[sE] = uint64(uintptr(unsafe.Pointer(&ctx.super)))
	ctx.scratch[sWin] = uint64(uintptr(unsafe.Pointer(&win[0])))
	ctx.scratch[sArgc] = uint64(len(args))
	ctx.scratch[sNewTgt] = uint64(Obj(nt))
	return 1
}

// nativeReflectFn is nativeReflect's func value, set by init.
var nativeReflectFn func(*[1 << 16]Value, bytecode.RInstr, int, *nativeCtx) int

// nativeApplyFn is nativeApply's func value, set by init.
var nativeApplyFn func(*[1 << 16]Value, bytecode.RInstr, int, *nativeCtx) int

// nativeSuperFn is nativeSuper's func value, set by init.
var nativeSuperFn func(*[1 << 16]Value, bytecode.RInstr, int, *nativeCtx) int

// nativeNewFn is nativeNew's func value, set by init.
var nativeNewFn func(*[1 << 16]Value, bytecode.RInstr, int, *nativeCtx) int

// nativeIterResFn is nativeIterRes's func value, set by init.
var nativeIterResFn func(*[1 << 16]Value, bytecode.RInstr, int, *nativeCtx)

// nativePtr is the pointer the address at p holds: an object that is
// kept alive elsewhere, which the context holds as addresses.
func nativePtr(p *uintptr) unsafe.Pointer { return *(*unsafe.Pointer)(unsafe.Pointer(p)) }

// nativeRecordCheck, which the package's tests set with the JIT
// (jit_recordcheck_test.go), checks that a frame record Go reads the
// caller's closure and call of (nativeRecord, then nativePop's and
// nativeMake's closure) is one the handlers wrote: an optimized level's
// call entry writes its continuation and its caller's window alone (mir's
// frameRecord), its level's closure and call being its context's.
var nativeRecordCheck func(r *Runtime, wb int)

// nativeRecord is the frame record of the native frame whose window is at
// wb (recRet): its caller's call instruction's address and window.
func (r *Runtime) nativeRecord(wb int) (pc uintptr, callerWb int) {
	if nativeRecordCheck != nil {
		nativeRecordCheck(r, wb)
	}
	pc = uintptr(r.stack[wb-2])
	callerWb = int((uintptr(r.stack[wb-1]) - uintptr(unsafe.Pointer(&r.stack[0]))) / unsafe.Sizeof(Value(0)))
	return pc, callerWb
}

// nativeRecordClos returns the caller *closure stored in the frame record
// below wb (recClos).
//
//go:nocheckptr
func (r *Runtime) nativeRecordClos(wb int) *closure {
	p := uintptr(r.stack[wb-3])
	return (*closure)(nativePtr(&p))
}

// nativeRegOf is the register code a frame of closure cl runs in ctx's
// code entry: its reg, or a typed entry's regTyped (rcOff), as a return's
// continuation finds it.
func nativeRegOf(ctx *nativeCtx, cl *closure) *regCode {
	cc := cl.closureCode
	if rc := *(**regCode)(unsafe.Add(unsafe.Pointer(cc), ccBase+ctx.rcOff)); rc != nil {
		return rc
	}
	return cc.reg
}

// nativePop makes the caller of the top frame, whose window is at wb, the
// top frame again, as a return's continuation does, once Go has popped
// the top frame's Go frames: the depth one less, the caller's window,
// closure and code from its frame record -- the base frame's from its
// state -- and the stack top the caller's, the base frame's as its run
// was entered. It gives the pc of the caller's call and that stack top.
//
//go:nocheckptr
func (r *Runtime) nativePop(ctx *nativeCtx, wb int) (retPC, saved int) {
	pc, cwb := r.nativeRecord(wb)
	ctx.depth--
	ctx.framed = min(ctx.framed, ctx.depth)
	ctx.topOK = 0
	if ctx.depth == 0 {
		st := ctx.st
		nativeSetState(ctx, uintptr(unsafe.Pointer(st.regs)), st.f, st.f.cl, st.c)
		saved = int(ctx.baseTop)
	} else {
		cl := r.nativeRecordClos(wb)
		rc := nativeRegOf(ctx, cl)
		nativeSetState(ctx, uintptr(unsafe.Pointer(&r.stack[cwb])), r.frameAt(r.frameDepth-1), cl, rc)
		saved = cwb + int(rc.numRegs)
	}
	r.stackTop = saved
	if saved > r.stackHigh {
		r.stackHigh = saved
	}
	return int((pc - ctx.codeBase) / 8), saved
}

// nativeJITInEnd ends, as nativeEndFrame ends a frame, s, the frame nf,
// of kind kind, that jitIn made for a level of the optimizing tier's code,
// popped, the stack's top saved: its value v, or s's error, the call's,
// which the level goes on after (jit_native_in.go's jitInEnd).
func (r *Runtime) nativeJITInEnd(s *regState, ctx *nativeCtx, nf *frame, kind uint8, saved int, v Value) (Value, bool) {
	return r.jitInEnd(s, ctx, nf, kind, saved, v)
}

// nativeMake makes the Go frames of the frames the code entered above
// ctx.framed, from the top down, from the context and their records: a
// call's frame its closure (the top frame's the context's, every other's
// in the record of the frame above it), function (register 0) and window,
// what its last user left cleared, as rhCallW makes it. A frame of another
// kind the code made itself, and each frame's caller's pc the call wrote.
//
//go:nocheckptr
func (r *Runtime) nativeMake(ctx *nativeCtx) {
	wb := int((ctx.regs - uintptr(unsafe.Pointer(&r.stack[0]))) / unsafe.Sizeof(Value(0)))
	cl := (*closure)(nativePtr(&ctx.cl))
	i := r.frameDepth - 1
	for d := ctx.depth; d > ctx.framed; d-- {
		f := r.frameAt(i)
		if f.regKind == regFrameCall {
			r.nativeMakeCall(f, cl, wb)
		} else if f.regKind == regFrameGenStep {
			// next's frame and the generator's are a step's.
			i--
		}
		i--
		_, cwb := r.nativeRecord(wb)
		cl = r.nativeRecordClos(wb)
		wb = cwb
	}
	ctx.framed = ctx.depth
}

// nativeMakeTop makes the top frame's Go frame where it is a call's Go has
// not made, as nativeMake makes it, for a Go function the handlers call
// with no exit that reads the top frame alone, throws nothing and runs no
// code (nativeClosure, nativeSuper, nativeApply, nativeReflect): the
// frames below it Go's to make when it needs them.
//
//go:nocheckptr
func (r *Runtime) nativeMakeTop(ctx *nativeCtx) {
	if f := (*frame)(nativePtr(&ctx.nf)); f.regKind == regFrameCall {
		r.nativeMakeCall(f, (*closure)(nativePtr(&ctx.cl)), int((ctx.regs-uintptr(unsafe.Pointer(&r.stack[0])))/unsafe.Sizeof(Value(0))))
	}
	if ctx.framed == ctx.depth-1 {
		// Every frame below it made: the frames Go has made are all.
		ctx.framed = ctx.depth
	}
}

// nativeMakeCall makes f the Go frame of a call's frame of closure cl
// whose window is at wb, as rhCallW makes it.
func (r *Runtime) nativeMakeCall(f *frame, cl *closure, wb int) {
	f.cl = cl
	f.callee = r.stack[wb].Object()
	f.base = wb
	if f.thisRef != nil || f.withScopes != nil || f.evalVars != 0 || f.native != "" || f.args != nil {
		regClearFrame(f)
	}
}

// nativeDst is where in its window the value of the call ins goes, which
// a frame the code entered returns to: R[A] of apply_args and super(),
// R[B] of every other call.
func nativeDst(ins bytecode.RInstr) int {
	switch ins.Op() {
	case bytecode.RApplyArgs, bytecode.RSuperCall, bytecode.RSuperForward:
		return int(ins.A())
	}
	return int(ins.B())
}

// nativeBase is the handlers' block's address, where the code is entered.
var nativeBase = nativeHandlersAddr()

// nativeBridgeNo is the bridge's check of the contexts of runtimes that do
// not run the JIT (nativeBridgeFor): every call Go's (native_<arch>.s).
var nativeBridgeNo = nativeBridgeNoAddr()

// nativeBridgeNoAddr is nativeBridgeNo's address.
func nativeBridgeNoAddr() uintptr

// newNativeTable is the dispatcher whose table is at addr.
func newNativeTable(addr uintptr) *nativeTable {
	d := &nativeTable{addr: addr}
	t := (*[256]uintptr)(nativePtr(&addr))
	for op := range t {
		d.has[op] = t[op] != nativeExitAddr
	}
	return d
}

// nativeExitAddr is the exit stub's address: plain's table's entry of the
// last operation, which has no handler.
var nativeExitAddr = func() uintptr {
	at := nativeTableAddr()
	return (*[256]uintptr)(nativePtr(&at))[255]
}()

// nativePlain is the plain dispatcher, the only one in builds without
// the JIT; nativeFeedback, in builds with it, a runtime's that runs the
// JIT, whose handlers record the JIT's feedback
// (native_feedback.go), and plain in builds without.
var nativePlain = newNativeTable(nativeTableAddr())

// nativeDispatch is the dispatcher r's contexts give the code.
func (r *Runtime) nativeDispatch() *nativeTable {
	if r.jitCounting() {
		return nativeFeedback
	}
	return nativePlain
}

// nativeStoreRef is jumped to by native code to store a pointer while the
// collector marks: on amd64 the slot in AX, the pointer in CX, where to go
// on in R11, the context in DI, which alone it keeps; on arm64 the slot in
// R0, the pointer in R1, where to go on in R16, the context in R25, which
// it keeps with the link register.
func nativeStoreRef()

func nativeStoreRefAddr() uintptr

// nativeStoreRefGo is the store, with the write barrier.
//
//go:nosplit
//go:norace
//go:nocheckptr
func nativeStoreRefGo(slot *unsafe.Pointer, p unsafe.Pointer) { *slot = p }

// nativeRememberObj and nativeElemBarrier are jumped to by native code for
// StickyImmix generational write barriers.
func nativeRememberObj()
func nativeRememberObjAddr() uintptr

func nativeElemBarrier()
func nativeElemBarrierAddr() uintptr

//go:nocheckptr
func nativeRememberObjGo(ctx *nativeCtx, owner uint64) {
	ctx.st.r.heap.RememberOwner(heap.Ref(owner))
}

//go:nocheckptr
func nativeElemBarrierGo(ctx *nativeCtx, store, idx uint64) {
	ctx.st.r.heap.ElementBarrierRef(heap.Ref(store), uint32(idx))
}

// nativeCallH is where an exit calls the Go handler of its instruction:
// on amd64 its func value in DX, its arguments in AX, BX, CX and SI (the
// state), the context in DI; on arm64 its func value in R26, its arguments
// in R0 to R3, the context in R25. It is a function the Go function that
// entered the code called, as the JIT's callGo is, and goes on at the
// context's after with the handler's result in AX (R0) and the context
// in DI (R25). Its calls do not wait while the collector marks
// (Config.GCYield): the code's polls do (checkInterruptNow says why).
func nativeCallH()

func nativeCallHAddr() uintptr

// nativeEnter jumps to code with the context in DI (R25 on arm64); the
// code returns to nativeEnter's caller.
//
//go:noescape
func nativeEnter(code uintptr, ctx unsafe.Pointer)

// regNativeHandlers is the assembled block of the handlers
// (native_handlers_<arch>.s); nativeHandlersAddr is its address and
// nativeTableAddr its table's, each operation's handler's address, the
// exit stub's where it has none.
func regNativeHandlers()

func nativeHandlersAddr() uintptr

func nativeTableAddr() uintptr
