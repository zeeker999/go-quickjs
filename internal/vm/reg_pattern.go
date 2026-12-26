package vm

import (
	"slices"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// Destructuring and parameter lists in the register form
// (docs/register-interpreter.md, "The operations"): the cold
// operations of a pattern and of a rest parameter, each what the stack
// form's instruction of the same name does.

// regIterStep is iter_step.
func (r *Runtime) regIterStep(f *frame, c *regCode, pc int, w bytecode.RInstr, regs *[1 << 16]Value) error {
	var v Value
	var err error
	v, err = r.iterStep(regs[w.B()])
	if err != nil {
		return err
	}
	regs[w.A()] = v
	return nil
}

// regIterRest is iter_rest. What is left of an array by the intrinsic
// iterator, all of it in its dense storage, is copied at once: each step
// would read an element there, running nothing, and the walk ends at its
// length, done, as iterRest's steps leave it. The handler makes the copy
// in place, as iterRestDense makes it for native code: a call more had
// iter_rest 3% slower.
func (r *Runtime) regIterRest(f *frame, c *regCode, pc int, w bytecode.RInstr, regs *[1 << 16]Value) error {
	if st := r.cursorOf(regs[w.B()]); st != nil && !st.done && st.arr != 0 && r.objFlags(st.arr)&objHasSparseElements == 0 {
		el := r.objElems(st.arr)
		if n := len(el); int64(n) == int64(r.objArrayLen(st.arr)) && st.idx <= n && !slices.ContainsFunc(el[st.idx:], isHole) {
			regs[w.A()] = Obj(r.newArrayFrom(el[st.idx:]))
			st.idx, st.done = n, true
			return nil
		}
	}
	var v Value
	var err error
	v, err = r.iterRest(regs[w.B()])
	if err != nil {
		return err
	}
	regs[w.A()] = v
	return nil
}

// regCheckCoercible is check_coercible.
func (r *Runtime) regCheckCoercible(f *frame, c *regCode, pc int, w bytecode.RInstr, regs *[1 << 16]Value) error {
	if x := regs[w.A()]; x.IsNullish() {
		return r.throwTypeError("cannot destructure %s", r.describe(x))
	}
	return nil
}

// regToPropertyKey is to_property_key.
func (r *Runtime) regToPropertyKey(f *frame, c *regCode, pc int, w bytecode.RInstr, regs *[1 << 16]Value) error {
	var v Value
	var err error
	// A string or a symbol is a key already.
	x := regs[w.A()]
	if x.IsString() || x.IsSymbol() {
		return nil
	}
	k, err := r.toPropertyKey(x)
	if err != nil {
		return err
	}
	v = r.keyToValue(k)
	if err != nil {
		return err
	}
	regs[w.A()] = v
	return nil
}

// regObjectRest is object_rest.
func (r *Runtime) regObjectRest(f *frame, c *regCode, pc int, w bytecode.RInstr, regs *[1 << 16]Value) error {
	var v Value
	var err error
	b := int(w.C())
	v, err = r.objectRest(regs[w.B()], regs[b:b+int(c.rc.Aux[pc])])
	if err != nil {
		return err
	}
	regs[w.A()] = v
	return nil
}

// regToString is to_string.
func (r *Runtime) regToString(f *frame, c *regCode, pc int, w bytecode.RInstr, regs *[1 << 16]Value) error {
	var v Value
	var err error
	var s String
	if s, err = r.toString(regs[w.A()]); err == nil {
		v = Str(s)
	}
	if err != nil {
		return err
	}
	regs[w.A()] = v
	return nil
}

// regTemplateObject is template_object.
func (r *Runtime) regTemplateObject(f *frame, c *regCode, pc int, w bytecode.RInstr, regs *[1 << 16]Value) error {
	var v Value
	var err error
	v = Obj(r.templateObject(f.cl.fn, int(w.BC())))
	if err != nil {
		return err
	}
	regs[w.A()] = v
	return nil
}

// regRestParam is rest_param.
func (r *Runtime) regRestParam(f *frame, c *regCode, pc int, w bytecode.RInstr, regs *[1 << 16]Value) error {
	var v Value
	var err error
	var rest []Value
	if i := int(w.B()); i < len(f.args) {
		rest = f.args[i:]
	}
	v = Obj(r.newArrayFrom(rest))
	if err != nil {
		return err
	}
	regs[w.A()] = v
	return nil
}

// regCopyDataProps is copy_data_props.
func (r *Runtime) regCopyDataProps(f *frame, rc *regCode, pc int, w bytecode.RInstr, regs *[1 << 16]Value) error {
	a := regs[w.A()]
	b := regs[w.B()]
	if a.IsObject() && !b.IsNullish() {
		return r.copyDataProps(a.Object(), b)
	}
	return nil
}

// regDefineAccessor is define_getter, define_setter.
func (r *Runtime) regDefineAccessor(f *frame, rc *regCode, pc int, w bytecode.RInstr, regs *[1 << 16]Value) error {
	a := regs[w.A()]
	b := regs[w.B()]
	op := w.Op()
	if a.IsObject() && b.IsObject() {
		r.defineHalfAccessor(a.Object(), regName(f.cl, rc, pc, w.C()), b.Object(), op == bytecode.RDefineGetter, memberFlags(0))
	}
	return nil
}

// regDefineAccessorIndex is define_getter_index, define_setter_index.
func (r *Runtime) regDefineAccessorIndex(f *frame, rc *regCode, pc int, w bytecode.RInstr, regs *[1 << 16]Value) error {
	a := regs[w.A()]
	b := regs[w.B()]
	c := regs[w.C()]
	op := w.Op()
	k, err := r.toPropertyKey(b)
	if err != nil {
		return err
	}
	if a.IsObject() && c.IsObject() {
		return r.defineHalfAccessorChecked(a.Object(), k, c.Object(), op == bytecode.RDefineGetterIndex, memberFlags(0))
	}
	return nil
}

// regDefineIndex is define_index.
func (r *Runtime) regDefineIndex(f *frame, rc *regCode, pc int, w bytecode.RInstr, regs *[1 << 16]Value) error {
	a := regs[w.A()]
	b := regs[w.B()]
	c := regs[w.C()]
	if a.IsObject() && (b.IsString() || b.IsSymbol()) {
		// By the site's cache (keyedDefine).
		if e := regKeyedSite(rc, f.cl, pc); e != nil && e.fills < maxCacheFills {
			if k := r.keyedAtom(b); !k.IsIndex() {
				learns := r.jitLearnsNow()
				err := r.keyedDefine(e, a.Object(), k, c)
				r.regFilled(f.cl, learns)
				return err
			}
		}
	}
	k, err := r.toPropertyKey(b)
	if err != nil {
		return err
	}
	if a.IsObject() {
		return r.createDataProperty(a.Object(), k, c, memberFlags(0))
	}
	return nil
}

// regSetFuncName is set_func_name.
func (r *Runtime) regSetFuncName(f *frame, rc *regCode, pc int, w bytecode.RInstr, regs *[1 << 16]Value) error {
	a := regs[w.A()]
	b := regs[w.B()]
	if a.IsObject() {
		if fd := r.objFn(a.Object()); fd != nil {
			fd.name = r.functionNameFromKey(b, uint32(w.C()))
		}
	}
	return nil
}

// regSetHomeObject is set_home_object.
func (r *Runtime) regSetHomeObject(f *frame, rc *regCode, pc int, w bytecode.RInstr, regs *[1 << 16]Value) error {
	a := regs[w.A()]
	b := regs[w.B()]
	if a.IsObject() && b.IsObject() {
		if fd := r.objFn(a.Object()); fd != nil {
			fd.setHomeObject(b.Object())
		}
	}
	return nil
}

// regArrayPush is array_push.
func (r *Runtime) regArrayPush(f *frame, rc *regCode, pc int, w bytecode.RInstr, regs *[1 << 16]Value) error {
	a := regs[w.A()]
	b := regs[w.B()]
	if b.IsUninitialized() {
		b = elemHole
	}
	if a.IsObject() {
		r.objAppendElem(a.Object(), b)
	}
	return nil
}

// regArraySpread is array_spread.
func (r *Runtime) regArraySpread(f *frame, rc *regCode, pc int, w bytecode.RInstr, regs *[1 << 16]Value) error {
	a := regs[w.A()]
	b := regs[w.B()]
	if a.IsObject() {
		return r.spreadInto(a.Object(), b)
	}
	return nil
}

// regCallSpread is call_spread.
func (r *Runtime) regCallSpread(f *frame, rc *regCode, pc int, w bytecode.RInstr, regs *[1 << 16]Value) error {
	base := int(w.A())
	callee, this, args := regs[base], regs[base+1], regs[base+2]
	var v Value
	var err error
	if w.X() == bytecode.RCallSpreadIterable {
		elems, dense := r.plainDenseElems(args)
		switch {
		case dense && r.meter == nil && w.C() == 0:
			v, err = r.callSpreadArgs(callee, this, args.Object(), elems)
		case dense && r.meter == nil:
			// The constructor may write the array while it reads its
			// arguments: it is given a copy.
			v, err = r.construct(callee, slices.Clone(elems))
		default:
			list := r.newArrayFrom(nil)
			sc := r.heap.OpenHandleScope()
			r.heap.PinValue(Obj(list).HeapValue())
			r.heap.PinValue(callee.HeapValue())
			r.heap.PinValue(this.HeapValue())
			err = r.spreadInto(list, args)
			if err == nil {
				if w.C() == 1 {
					v, err = r.construct(callee, r.objElems(list))
				} else {
					v, err = r.call(callee, this, r.objElems(list))
				}
			}
			r.heap.CloseHandleScope(sc)
			if err != nil {
				return err
			}
		}
	} else {
		var callArgs []Value
		if args.IsObject() {
			callArgs = r.objElems(args.Object())
		}
		if w.C() == 1 {
			v, err = r.construct(callee, callArgs)
		} else {
			v, err = r.call(callee, this, callArgs)
		}
	}
	if err != nil {
		return err
	}
	regs[w.B()] = v
	return nil
}

// regSetProtoOf is set_proto_of.
func (r *Runtime) regSetProtoOf(f *frame, rc *regCode, pc int, w bytecode.RInstr, regs *[1 << 16]Value) error {
	a := regs[w.A()]
	b := regs[w.B()]
	if a.IsObject() {
		switch {
		case b.IsObject():
			r.objSetProto(a.Object(), b.Object())
		case b.IsNull():
			r.objSetProto(a.Object(), 0)
		}
	}
	return nil
}
