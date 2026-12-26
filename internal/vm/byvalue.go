package vm

import "github.com/go-quickjs/go-quickjs/internal/bytecode"

// A closure may take by value what its maker never assigns once the
// closure is made (bytecode.UpvalueDesc's ByValue): a const initialized
// by then, a parameter nothing stores to or aliases through arguments. It
// copies the value into a closed cell of its own, which no frame keeps open
// and closes as it returns.

// newClosureByValue is newClosureIn for the template tmpl, some of whose
// captures are by value, made in f, whose captured locals are on its slots.
//
// Register code's captured locals are its window's registers, caps the
// register of each of tmpl's upvalues (bytecode.RegCode's Caps) and wb the
// window's base; caps is nil where newClosureIn makes it.
func newClosureByValue[_ any](r *Runtime, f *frame, tmpl *closure, caps []uint16, wb int) Object {
	r.EnterNoGC()
	defer r.LeaveNoGC()
	descs := tmpl.fn.Upvalues
	arrow := tmpl.fn.Kind == bytecode.KindArrow
	proto := r.funcProtoFor(tmpl.fn)
	o, fd, child, upvalues, extra := r.newScriptFuncObject(proto, ClassFunction, len(descs), arrow)
	*child = closure{
		fn: tmpl.fn, closureCode: tmpl.closureCode,
		realm: r.Realm, upvalues: upvalues,
	}
	r.registerTemplateClosure(child)
	for i, desc := range descs {
		if !desc.FromParent {
			upvalues[i] = f.cl.upvalues[desc.Index]
			continue
		}
		if desc.ByValue {
			upvalues[i] = r.newClosedUpval(*capturedSlot(r, f, desc, i, caps, wb))
			continue
		}
		slot := capturedSlot(r, f, desc, i, caps, wb)
		u := r.openOn(f, slot)
		if u == 0 {
			u = r.newOpenUpvalPtr(slot)
			f.openUpvalues = append(f.openUpvalues, u)
		}
		upvalues[i] = u
	}

	kind := ctorKindOf(tmpl.fn)
	fd.closure, fd.name, fd.length, fd.ctorKind = child, tmpl.fn.Name, int32(tmpl.fn.Length), kind
	if f.withScopes != nil || f.evalVars != 0 {
		if extra == nil {
			extra = &funcExtra{}
		}
		extra.rare = f.captureScopes()
	}
	fd.extra = extra
	if verifyShapes {
		checkScopes(tmpl.fn, extra)
	}
	if arrow {
		fd.arrow = true
		fd.extra.lexThis = f.this
		fd.extra.lexThisRef = f.thisRef
		if fd.closure != nil && fd.closure.fn.UsesNewTarget {
			fd.extra.setNewTarget(f.newTarget)
		}
		if f.callee != 0 {
			if outer := r.objFn(f.callee); outer != nil {
				fd.cls = outer.cls
			}
		}
	}

	if instance := r.instanceProtoFor(tmpl.fn); instance != 0 {
		proto := r.newObj(instance, ClassObject)
		r.objSetOwnRaw(o, atomPrototype, Obj(proto), propWritable)
		return o
	}
	if kind != ctorNone {
		if tmpl.fn.Kind == bytecode.KindNormal {
			fd.protoPending = true
			return o
		}
		proto := r.newObj(r.proto.object, ClassObject)
		r.objSetOwnRaw(proto, atomConstructor, Obj(o), propWritable|propConfigurable)
		flags := propWritable
		switch tmpl.fn.Kind {
		case bytecode.KindConstructor, bytecode.KindDerivedConstructor:
			flags = 0
		}
		r.objSetOwnRaw(o, atomPrototype, Obj(proto), flags)
		fd.setHomeObject(proto)
	}
	return o
}

// byValueCount is how many of descs are taken by value.
//
//go:noinline
func byValueCount[_ any](descs []bytecode.UpvalueDesc) int {
	n := 0
	for _, desc := range descs {
		if desc.ByValue {
			n++
		}
	}
	return n
}

// capturedSlot is where f keeps the local upvalue i of a closure it makes
// captures, desc: its slot, or for register code (caps not nil) its
// register.
func capturedSlot(r *Runtime, f *frame, desc bytecode.UpvalueDesc, i int, caps []uint16, wb int) *Value {
	if caps != nil {
		return &r.stack[wb+int(caps[i])]
	}
	return &f.locals[desc.Index]
}

// openOn is the upvalue f keeps open on slot, or 0.
func (r *Runtime) openOn(f *frame, slot *Value) upvalue {
	for _, u := range f.openUpvalues {
		if r.upvalSlotPtr(u) == slot {
			return u
		}
	}
	return 0
}
