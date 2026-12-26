package nativegen

import (
	. "github.com/go-quickjs/go-quickjs/internal/jit/asm/amd64"
)

// A cursor's close (iter_close), a destructuring's step (iter_step), and a
// for-of's step (iter_next), natively, as rhIterClose, regIterStep and
// regIterNext make them (docs/register-interpreter.md, "Native handlers").

// exoticData loads the Go payload pointer from an ExoticHeader object at
// objPtr into dst, jumping to fail if no extern slot is attached or in use.
// dst may alias objPtr; tmp must differ from dst, objPtr and RDI. Preserves RAX.
func (g *nativeGen) exoticData(dst, objPtr, tmp Reg, fail Label) {
	a := g.a
	a.TestMem8(objPtr, offHdrFlags, heapFlagHasExtern)
	a.Jcc(CondE, fail)
	a.LoadU32(dst, objPtr, offExoticExtern)
	a.Op(Test, dst, dst, false)
	a.Jcc(CondE, fail)
	a.Load(tmp, RDI, ncExternSlots)
	a.Op(Test, tmp, tmp, true)
	a.Jcc(CondE, fail)
	a.CmpMem(dst, tmp, 8, true)
	a.Jcc(CondAE, fail)
	a.Load(tmp, tmp, 0)
	if sizeExternSlot == 48 {
		a.LeaIdx(dst, dst, dst, 2, 0)
		a.ShiftImm(Shl, dst, 4, true)
		a.Op(Add, dst, tmp, true)
	} else {
		a.ImulImm(dst, dst, sizeExternSlot, true)
		a.Op(Add, dst, tmp, true)
	}
	a.LoadU8(tmp, dst, offESInUse)
	a.Op(Test, tmp, tmp, false)
	a.Jcc(CondE, fail)
	a.Load(dst, dst, offESData+8)
	a.Op(Test, dst, dst, true)
	a.Jcc(CondE, fail)
}

// cursorState validates that R[off] is a ClassCursor Object and loads its
// *iterState into dst, exiting otherwise. Clobbers RCX, R8, R9; preserves RAX.
func (g *nativeGen) cursorState(dst, offReg Reg) {
	a := g.a
	g.object(dst, R8, offReg, R9)
	a.LoadU8(RCX, dst, offHdrKind)
	a.OpImm(Cmp, RCX, int32(ClassCursor), false)
	a.Jcc(CondNE, g.exit)
	g.exoticData(RCX, dst, R9, g.exit)
	a.Lea(dst, RCX, off("iterObject.st"))
}

// iterNext is iter_next: a for-of's step over a dense array by the intrinsic
// iterator (iterState.arr), its next element but a hole, the cursor's index
// stepped; over a generator or for-in, genStep's (amd64_gen.go,
// amd64_forin.go); a Map or Set iterator's keys and values are mapStep's.
func (g *nativeGen) iterNext(genStep Label) {
	a := g.a
	end := a.NewLabel()
	g.decB(RSI)
	g.cursorState(RSI, RSI)
	a.LoadU8(RCX, RSI, off("iterState.done"))
	a.Op(Test, RCX, RCX, false)
	a.Jcc(CondNE, g.exit)
	a.LoadU32(R8, RSI, off("iterState.arr"))
	a.Op(Test, R8, R8, false)
	a.Jcc(CondE, genStep)
	g.refToPtr(R8, R8, RDX)
	a.Load(RCX, RSI, off("iterState.idx"))
	// Past the end of an array of no sparse elements, its length:
	// the cursor done and the loop left, as iterNext leaves it.
	a.LoadU16(RDX, R8, offHdrAux16)
	a.OpImm(And, RDX, int32(objHasExt|objHasSparseElements), false)
	a.OpImm(Cmp, RDX, int32(objHasExt), false)
	a.Jcc(CondNE, g.exit)
	a.LoadU32(RDX, R8, offArrLen)
	a.Op(Cmp, RCX, RDX, true)
	a.Jcc(CondAE, end)
	a.LoadU32(RDX, R8, offArrElems)
	g.refToPtr(RDX, RDX, R9)
	a.LoadIdx(R9, RDX, RCX, 8, 0)
	a.CmpMem(R9, RDI, ncHole, true)
	a.Jcc(CondE, g.exit)
	a.IncMem(RSI, off("iterState.idx"))
	g.storeRegA(R9)
	a.Bind(end)
	a.MovImm(RCX, 1)
	a.Store8(RSI, off("iterState.done"), RCX)
	g.immSC(RCX)
	g.taken(RCX)
}

// iterClose is iter_close of the cursor in register B: a for-in's marked
// done, so that the next loop takes it (newForInObject); an array's, done
// or with nothing up %ArrayIteratorPrototype%'s chain to call -- the
// realm's cell of that answer valid (arrayIterNoReturn) -- released, so
// that the next cursor over an array takes it (arrCursor); any other done
// cursor left as it is. Anything else is Go's.
func (g *nativeGen) iterClose() {
	a := g.a
	forIn, done, release, out := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	g.decB(RSI)
	g.cursorState(RSI, RSI)
	a.LoadU8(RCX, RSI, off("iterState.forIn"))
	a.Op(Test, RCX, RCX, false)
	a.Jcc(CondNE, forIn)
	a.LoadU32(R8, RSI, off("iterState.arr"))
	a.LoadU8(RCX, RSI, off("iterState.done"))
	a.Op(Test, RCX, RCX, false)
	a.Jcc(CondNE, done)
	// An array's cursor not done: nothing to call.
	a.Op(Test, R8, R8, false)
	a.Jcc(CondE, g.exit)
	a.Load(RCX, RDI, ncRT)
	a.Load(RCX, RCX, offRtRealm)
	a.Load(RCX, RCX, off("Realm.arrayIterCell"))
	a.Op(Test, RCX, RCX, true)
	a.Jcc(CondE, g.exit)
	a.LoadU8(RCX, RCX, offCellValid)
	a.Op(Test, RCX, RCX, false)
	a.Jcc(CondE, g.exit)
	a.Jmp(release)
	a.Bind(done)
	a.Op(Test, R8, R8, false)
	a.Jcc(CondE, out)
	a.Bind(release)
	a.MovImm(RCX, 1)
	a.Store8(RSI, off("iterState.released"), RCX)
	a.Bind(out)
	g.next()
	a.Bind(forIn)
	a.MovImm(RCX, 1)
	a.Store8(RSI, off("iterState.done"), RCX)
	g.next()
}

// iterStep is iter_step, R[A] the next value of the cursor in register
// B, undefined once it is done: an array's by the intrinsic iterator
// (iterState.arr), its next element but a hole, the cursor's index
// stepped, or past the end of an array of no sparse elements, its length,
// the cursor done, as iterNext steps it. Anything else is Go's.
func (g *nativeGen) iterStep() {
	a := g.a
	end, undef := a.NewLabel(), a.NewLabel()
	g.decB(RSI)
	g.cursorState(RSI, RSI)
	a.LoadU8(RCX, RSI, off("iterState.done"))
	a.Op(Test, RCX, RCX, false)
	a.Jcc(CondNE, undef)
	a.LoadU32(R8, RSI, off("iterState.arr"))
	a.Op(Test, R8, R8, false)
	a.Jcc(CondE, g.exit)
	g.refToPtr(R8, R8, RDX)
	a.Load(RCX, RSI, off("iterState.idx"))
	a.LoadU16(RDX, R8, offHdrAux16)
	a.OpImm(And, RDX, int32(objHasExt|objHasSparseElements), false)
	a.OpImm(Cmp, RDX, int32(objHasExt), false)
	a.Jcc(CondNE, g.exit)
	a.LoadU32(RDX, R8, offArrLen)
	a.Op(Cmp, RCX, RDX, true)
	a.Jcc(CondAE, end)
	a.LoadU32(RDX, R8, offArrElems)
	g.refToPtr(RDX, RDX, R9)
	a.LoadIdx(R9, RDX, RCX, 8, 0)
	a.CmpMem(R9, RDI, ncHole, true)
	a.Jcc(CondE, g.exit)
	a.IncMem(RSI, off("iterState.idx"))
	g.storeRegA(R9)
	a.Bind(end)
	a.MovImm(RCX, 1)
	a.Store8(RSI, off("iterState.done"), RCX)
	a.Bind(undef)
	a.Load(R9, RDI, ncUndef)
	g.storeRegA(R9)
}
