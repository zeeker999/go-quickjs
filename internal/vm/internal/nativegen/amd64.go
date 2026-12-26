package nativegen

import (
	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	. "github.com/go-quickjs/go-quickjs/internal/jit/asm/amd64"
)

// nativeGen emits amd64 native handlers for the 8-byte engine heap.
type nativeGen struct {
	a         *Asm
	v         *variant
	op        bytecode.ROp
	exit      Label
	exitRet   Label
	exitAfter Label
	contB     Label
	contA     Label
	contSuper Label
	genRet    Label
	genObj    Label
	initL     Label
	initMade  bool
	megaMiss  Label
	megaRet   Label
	megaEntry [len(megaEntryOps)]Label
	late      []func()
	calls     []func()
	near      []func()
	after     []func()
	final     []func()
	mega      []func()
	megaIdx   []func()
	exits     []Label

	owned, jitting, bridging, inPlace, linking, entFast bool
	callCount                                           int32

	blCont         Label
	bridgeCheckL   Label
	bridgeInL      Label
	levelEndL      Label
	jitInL         Label
	jitInFastL     Label
	jitBackL       Label
	levelBackL     Label
	cmpL           Label
	linkInL        Label
	linkTailL      Label
	linkBackL      Label
	jitInlineL     Label
	jitInlineBackL Label
	jitInFailL     Label
}

const throwAt = 16

func (g *nativeGen) throwPrefix(cont Label) {
	a := g.a
	start := a.Len()
	a.LeaLabel(RCX, g.exit)
	a.JmpReg(RCX)
	a.Nop(throwAt - (a.Len() - start))
	a.Bind(cont)
}

func (g *nativeGen) dispatch() {
	a := g.a
	a.Load(RAX, RBX, 0)
	a.MovZX8(RCX, RAX)
	a.JmpIdx(R13, RCX, 8, 0)
}

func (g *nativeGen) next() {
	if g.owned {
		// On after the call in the caller's baseline code.
		g.a.JmpMem(RDI, off("nativeCtx.blNext"))
		return
	}
	g.a.OpImm(Add, RBX, 8, true)
	g.dispatch()
}

func (g *nativeGen) outOfLine(fn func()) {
	g.late = append(g.late, fn)
}

func (g *nativeGen) ptrTo() {
	g.ptrStore()
}

// goFrame turns a 0-based frame index in idx (with runtime in rt) into the
// address of &r.frames[idx>>frameBlockShift][idx&(frameBlockSize-1)] in idx.
// Clobbers tmp1, tmp2 (both distinct from idx and rt).
func (g *nativeGen) goFrame(idx, rt, tmp1, tmp2 Reg) {
	a := g.a
	a.MovRR(tmp1, idx)
	a.ShiftImm(Shr, tmp1, uint8(frameBlockShift), true)
	a.LeaIdx(tmp1, tmp1, tmp1, 2, 0) // *3; LoadIdx scales by 8 -> *24
	a.Load(tmp2, rt, offRtFrames)
	a.LoadIdx(tmp2, tmp2, tmp1, 8, 0)
	a.OpImm(And, idx, frameBlockSize-1, true)
	a.MovImm(tmp1, uint64(sizeFrame))
	a.Imul(idx, tmp1)
	a.Op(Add, idx, tmp2, true)
}

// valToFuncData validates that the 8-byte engine-heap Value in val is a
// ClassFunction Object with a valid *funcData extern slot, leaving *funcData
// in dst. Jumps to fail otherwise. Clobbers only dst and tmp (which must differ
// from each other and from RDI).
func (g *nativeGen) valToFuncData(dst, val, tmp Reg, fail Label) {
	g.valToFuncDataCtx(RDI, dst, val, tmp, fail)
}

// valToFuncDataCtx is valToFuncData with nativeCtx in ctx (e.g. R10 during
// jitCall/linkCall before jitSetUp switches RDI to nativeCtx).
func (g *nativeGen) valToFuncDataCtx(ctx, dst, val, tmp Reg, fail Label) {
	if dst == tmp || dst == ctx || tmp == ctx {
		panic("nativegen: amd64 valToFuncDataCtx: ctx, dst, tmp must be distinct")
	}
	a := g.a
	a.Load(tmp, ctx, ncObjBits)
	a.Op(Xor, tmp, val, true)
	a.MovRR32(dst, tmp)
	a.Op(Cmp, tmp, dst, true)
	a.Jcc(CondNE, fail)
	a.Op(Test, dst, dst, false)
	a.Jcc(CondE, fail)
	g.refToPtrCtx(ctx, dst, dst, tmp)
	a.LoadU8(tmp, dst, offHdrKind)
	a.OpImm(Cmp, tmp, int32(ClassFunction), false)
	a.Jcc(CondNE, fail)
	a.TestMem8(dst, offHdrFlags, uint8(heapFlagHasExtern))
	a.Jcc(CondE, fail)
	a.LoadU32(dst, dst, offFuncExtern)
	a.Op(Test, dst, dst, false)
	a.Jcc(CondE, fail)
	a.Load(tmp, ctx, ncExternSlots)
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
		a.ImulImm(dst, dst, int32(sizeExternSlot), true)
		a.Op(Add, dst, tmp, true)
	}
	a.LoadU8(tmp, dst, offESInUse)
	a.Op(Test, tmp, tmp, false)
	a.Jcc(CondE, fail)
	a.Load(tmp, dst, offESData)
	a.CmpMem(tmp, ctx, ncFuncType, true)
	a.Jcc(CondNE, fail)
	a.Load(dst, dst, offESData+8)
	a.Op(Test, dst, dst, true)
	a.Jcc(CondE, fail)
}

// valToClosure loads *closure from a known closure-function Value in val into
// dst, clobbering tmp (must differ from dst).
func (g *nativeGen) valToClosure(dst, val, tmp Reg) {
	g.valToClosureCtx(RDI, dst, val, tmp)
}

// valToClosureCtx is valToClosure with nativeCtx in ctx.
func (g *nativeGen) valToClosureCtx(ctx, dst, val, tmp Reg) {
	if dst == tmp || dst == ctx || tmp == ctx {
		panic("nativegen: amd64 valToClosureCtx: ctx, dst, tmp must be distinct")
	}
	a := g.a
	a.MovRR32(dst, val)
	g.refToPtrCtx(ctx, dst, dst, tmp)
	a.LoadU32(dst, dst, offFuncExtern)
	a.Load(tmp, ctx, ncExternSlots)
	a.Load(tmp, tmp, 0)
	if sizeExternSlot == 48 {
		a.LeaIdx(dst, dst, dst, 2, 0)
		a.ShiftImm(Shl, dst, 4, true)
		a.Op(Add, dst, tmp, true)
	} else {
		a.ImulImm(dst, dst, int32(sizeExternSlot), true)
		a.Op(Add, dst, tmp, true)
	}
	a.Load(dst, dst, offESData+8)
	a.Load(dst, dst, offFDClosure)
}

// decA, decB, decC, decX decode operand register index * 8 (8-byte Value).
func (g *nativeGen) decA(r Reg) {
	a := g.a
	a.MovRR32(r, RAX)
	a.ShiftImm(Shr, r, 13, false)
	a.OpImm(And, r, 0x7FFF8, false)
}

func (g *nativeGen) decB(r Reg) {
	a := g.a
	a.MovRR(r, RAX)
	a.ShiftImm(Shr, r, 29, true)
	a.OpImm(And, r, 0x7FFF8, false)
}

func (g *nativeGen) decC(r Reg) {
	a := g.a
	a.MovRR(r, RAX)
	a.ShiftImm(Shr, r, 45, true)
	a.OpImm(And, r, 0x7FFF8, false)
}

func (g *nativeGen) decX(r Reg) {
	a := g.a
	a.MovRR32(r, RAX)
	a.ShiftImm(Shr, r, 5, false)
	a.OpImm(And, r, 0x7F8, false)
}

func (g *nativeGen) immSB(r Reg) {
	a := g.a
	a.MovRR(r, RAX)
	a.ShiftImm(Shl, r, 16, true)
	a.ShiftImm(Sar, r, 48, true)
}

func (g *nativeGen) immSC(r Reg) {
	a := g.a
	a.MovRR(r, RAX)
	a.ShiftImm(Sar, r, 48, true)
}

func (g *nativeGen) immBC(r Reg) {
	a := g.a
	a.MovRR(r, RAX)
	a.ShiftImm(Sar, r, 32, true)
}

// taken branches by signed instruction offset in off, counting back-edge budget.
func (g *nativeGen) taken(off Reg) {
	a := g.a
	fwd := a.NewLabel()
	a.Op(Test, off, off, true)
	a.Jcc(CondNS, fwd)
	a.OpImm(Sub, R11, 1, true)
	a.Jcc(CondLE, g.exit)
	a.Bind(fwd)
	a.LeaIdx(RBX, RBX, off, 8, 8)
	g.dispatch()
}

// num loads the float64 at register offset off into x, or exits if tagged.
func (g *nativeGen) num(x XReg, off Reg) {
	g.numOr(x, off, g.exit)
}

func (g *nativeGen) numOr(x XReg, off Reg, miss Label) {
	a := g.a
	a.LoadIdx(R9, R12, off, 1, 0)
	a.Op(Cmp, R9, R10, true)
	a.Jcc(CondAE, miss)
	a.MovQToX(x, R9)
}

// numMem loads float64 at [R12+off] directly into XMM x via LoadSDIdx,
// avoiding GPR->XMM cross-domain bypass latency on store-forwarded values.
func (g *nativeGen) numMem(x XReg, off Reg) {
	a := g.a
	a.LoadIdx(R9, R12, off, 1, 0)
	a.Op(Cmp, R9, R10, true)
	a.Jcc(CondAE, g.exit)
	a.LoadSDIdx(x, R12, off, 0)
}

// canon canonicalizes NaN in x to CanonicalNaN so negative quiet NaNs cannot
// alias tag bits.
func (g *nativeGen) canon(x XReg) {
	a := g.a
	ok := a.NewLabel()
	a.SSEOp(UcomiSD, x, x)
	a.Jcc(CondNP, ok)
	a.LoadSD(x, RDI, ncNaN)
	a.Bind(ok)
}

// storeA stores float64 x into R[A] and dispatches next (no write barrier on ValueStack).
func (g *nativeGen) storeA(x XReg) {
	g.decA(RDX)
	g.a.StoreSDIdx(R12, RDX, 1, 0, x)
	g.next()
}

// storeRegA stores 8-byte Value in src into R[A] and dispatches next.
func (g *nativeGen) storeRegA(src Reg) {
	g.decA(RDX)
	g.a.StoreIdx(R12, RDX, 1, 0, src)
	g.next()
}

// toInt32 truncates float64 in x to int32 in dst; exits on NaN, Inf, or >= 2^63.
func (g *nativeGen) toInt32(dst Reg, x XReg) {
	a := g.a
	a.Cvttsd2si(dst, x)
	a.MovImm(RDX, 1<<63)
	a.Op(Cmp, dst, RDX, true)
	a.Jcc(CondE, g.exit)
}

// refToPtr converts a zero-extended uint32 heap.Ref in ref into a pointer in dst.
// tmp must differ from ref.
func (g *nativeGen) refToPtr(dst, ref, tmp Reg) {
	g.refToPtrCtx(RDI, dst, ref, tmp)
}

// refToPtrCtx is refToPtr with nativeCtx in ctx.
func (g *nativeGen) refToPtrCtx(ctx, dst, ref, tmp Reg) {
	a := g.a
	a.Load(tmp, ctx, ncCageBase)
	a.LeaIdx(dst, tmp, ref, 8, 0)
}

// checkTagRef verifies val has tag at tagOff (e.g. ncObjBits, ncStrBits),
// puts the uint32 Ref in refDst, and jumps to miss otherwise. tmp is scratch.
func (g *nativeGen) checkTagRef(refDst, val, tmp Reg, tagOff int32, miss Label) {
	a := g.a
	a.Load(tmp, RDI, tagOff)
	a.Op(Xor, tmp, val, true)
	a.MovRR32(refDst, tmp)
	a.Op(Cmp, tmp, refDst, true)
	a.Jcc(CondNE, miss)
}

// object loads R[off] as an Object: puts objPtr in ptrDst and objRef (uint32) in refDst.
// Exits if not TagObject. Uses tmp as scratch.
func (g *nativeGen) object(ptrDst, refDst, off, tmp Reg) {
	g.objectOr(ptrDst, refDst, off, tmp, g.exit)
}

func (g *nativeGen) objectOr(ptrDst, refDst, off, tmp Reg, miss Label) {
	a := g.a
	a.LoadIdx(tmp, R12, off, 1, 0)
	g.objectFromVal(ptrDst, refDst, tmp, miss)
}

// objectFromVal validates val is TagObject, puts ref in refDst and ptr in ptrDst.
// Clobbers val if val == tmp; refDst and ptrDst may alias each other only if refDst != ptrDst is not needed.
func (g *nativeGen) objectFromVal(ptrDst, refDst, val Reg, miss Label) {
	a := g.a
	a.Load(ptrDst, RDI, ncObjBits)
	a.Op(Xor, ptrDst, val, true)
	a.MovRR32(refDst, ptrDst)
	a.Op(Cmp, ptrDst, refDst, true)
	a.Jcc(CondNE, miss)
	a.Op(Test, refDst, refDst, false)
	a.Jcc(CondE, miss)
	a.Load(ptrDst, RDI, ncCageBase)
	a.LeaIdx(ptrDst, ptrDst, refDst, 8, 0)
}

// ptrStore stores Go pointer in RCX into Go-heap slot at RAX with Go's write barrier.
// Saves/restores R11 (budget) across nativeStoreRef if barrier is active.
func (g *nativeGen) ptrStore() {
	a := g.a
	slow, done := a.NewLabel(), a.NewLabel()
	a.MovRR32(R8, R10)
	a.OpImm(And, R8, 1, false)
	a.Jcc(CondNE, slow)
	a.Store(RAX, 0, RCX)
	a.Bind(done)
	g.late = append(g.late, func() {
		a.Bind(slow)
		a.Store(RDI, ncBudget, R11)
		after := a.NewLabel()
		a.LeaLabel(R11, after)
		a.JmpMem(RDI, ncStore)
		a.Bind(after)
		a.Load(R11, RDI, ncBudget)
		a.Jmp(done)
	})
}

// storeStackTop writes top to rt.stackTop and raises rt.stackHigh if top
// exceeds it, keeping stackHigh >= stackTop so GC always clears stale upper
// slots when a smaller callee lowers stackTop again.
func (g *nativeGen) storeStackTop(rt, top Reg) {
	a := g.a
	a.Store(rt, offRtStackTop, top)
	a.CmpMem(top, rt, offRtStackHigh, true)
	ok := a.NewLabel()
	a.Jcc(CondLE, ok)
	a.Store(rt, offRtStackHigh, top)
	a.Bind(ok)
}

// callRememberObj calls nativeRememberObj(owner in CX). Clobbers all scratch
// registers except RDI; preserves R11 via ncBudget.
func (g *nativeGen) callRememberObj(owner Reg, done Label) {
	a := g.a
	after := a.NewLabel()
	if owner != RCX {
		a.MovRR32(RCX, owner)
	}
	a.Store(RDI, ncBudget, R11)
	a.LeaLabel(R11, after)
	a.JmpMem(RDI, ncRememberObj)
	a.Bind(after)
	a.Load(R11, RDI, ncBudget)
	a.Jmp(done)
}

// callElemBarrier calls nativeElemBarrier(store in AX, idx in CX).
func (g *nativeGen) callElemBarrier(store, idx Reg, done Label) {
	a := g.a
	after := a.NewLabel()
	if store != RAX {
		a.MovRR32(RAX, store)
	}
	if idx != RCX {
		a.MovRR32(RCX, idx)
	}
	a.Store(RDI, ncBudget, R11)
	a.LeaLabel(R11, after)
	a.JmpMem(RDI, ncElemBarrier)
	a.Bind(after)
	a.Load(R11, RDI, ncBudget)
	a.Jmp(done)
}

// objBarrier runs the StickyImmix object write barrier on (objPtr, objRef)
// after storing val. Clobbers tmp; if slow path runs, clobbers all scratch regs.
func (g *nativeGen) objBarrier(objPtr, objRef, val, tmp Reg, done Label) {
	a := g.a
	slow := a.NewLabel()
	a.TestMem8(objPtr, offHdrFlags, heapFlagLogged)
	a.Jcc(CondNE, done)
	a.Jmp(slow)
	g.late = append(g.late, func() {
		a.Bind(slow)
		a.Op(Cmp, val, R10, true)
		a.Jcc(CondB, done)
		a.MovRR(tmp, val)
		a.ShiftImm(Shr, tmp, 48, true)
		a.OpImm(Cmp, tmp, int32(heapRefPrefix), false)
		a.Jcc(CondNE, done)
		g.callRememberObj(objRef, done)
	})
}

// propBarrier runs the StickyImmix property write barrier on objPtr after
// storing val into property slot idx (uint32). Handles both inline/uncarded
// objects and >512-slot carded PropStores (Valn == 255). Computes objRef
// lazily in the cold paths so the hot path avoids cage-base arithmetic.
func (g *nativeGen) propBarrier(objPtr, idx, val, tmp Reg, done Label) {
	a := g.a
	slow, ool := a.NewLabel(), a.NewLabel()
	a.Op(Cmp, val, R10, true)
	a.Jcc(CondB, done)
	a.LoadU8(tmp, objPtr, offObjValn)
	a.OpImm(Cmp, tmp, 255, false)
	a.Jcc(CondE, ool)
	a.TestMem8(objPtr, offHdrFlags, heapFlagLogged)
	a.Jcc(CondNE, done)
	a.Jmp(slow)
	g.late = append(g.late, func() {
		a.Bind(slow)
		a.MovRR(tmp, val)
		a.ShiftImm(Shr, tmp, 48, true)
		a.OpImm(Cmp, tmp, int32(heapRefPrefix), false)
		a.Jcc(CondNE, done)
		a.MovRR(tmp, objPtr)
		a.OpMem(Sub, tmp, RDI, ncCageBase, true)
		a.ShiftImm(Shr, tmp, 3, true)
		g.callRememberObj(tmp, done)
		a.Bind(ool)
		a.MovRR(tmp, val)
		a.ShiftImm(Shr, tmp, 48, true)
		a.OpImm(Cmp, tmp, int32(heapRefPrefix), false)
		a.Jcc(CondNE, done)
		carded := a.NewLabel()
		// Valn == 255: check if PropStore at Vals - 16 is carded.
		// storeRef = oh.Vals - 2 (ValueArrayHdrSize == 16 == 2 << 3).
		a.LoadU32(tmp, objPtr, offObjVals)
		a.OpImm(Sub, tmp, heapValueArrayHdrSize>>3, false)
		a.Store(RDI, scr(sV0), tmp)
		g.refToPtr(tmp, tmp, RAX)
		a.TestMem8(tmp, offHdrFlags, heapFlagCarded)
		a.Jcc(CondNE, carded)
		a.TestMem8(objPtr, offHdrFlags, heapFlagLogged)
		a.Jcc(CondNE, done)
		a.MovRR(tmp, objPtr)
		a.OpMem(Sub, tmp, RDI, ncCageBase, true)
		a.ShiftImm(Shr, tmp, 3, true)
		g.callRememberObj(tmp, done)
		a.Bind(carded)
		a.Load(RAX, RDI, scr(sV0))
		g.callElemBarrier(RAX, idx, done)
	})
}

// elemBarrier runs the StickyImmix element write barrier on ValueArray
// (storePtr, storeRef) for slot idx after storing val.
func (g *nativeGen) elemBarrier(storePtr, storeRef, idx, val, tmp Reg, done Label) {
	a := g.a
	carded, slow := a.NewLabel(), a.NewLabel()
	a.Op(Cmp, val, R10, true)
	a.Jcc(CondB, done)
	a.MovRR(tmp, val)
	a.ShiftImm(Shr, tmp, 48, true)
	a.OpImm(Cmp, tmp, int32(heapRefPrefix), false)
	a.Jcc(CondNE, done)
	a.TestMem8(storePtr, offHdrFlags, heapFlagCarded)
	a.Jcc(CondNE, carded)
	a.TestMem8(storePtr, offHdrFlags, heapFlagLogged)
	a.Jcc(CondNE, done)
	a.Jmp(slow)
	g.late = append(g.late, func() {
		a.Bind(slow)
		g.callRememberObj(storeRef, done)
		a.Bind(carded)
		// Young carded store: first scan covers every slot.
		a.TestMem8(storePtr, offHdrFlags, heapColorMask)
		a.Jcc(CondE, done)
		g.callElemBarrier(storeRef, idx, done)
	})
}

// upvalSlot puts the value slot address of upvalue idx in slotDst, cellPtr in
// cellPtrDst, and cellRef (uint32) in cellRefDst. Exits if idx >= len(upvalues).
func (g *nativeGen) upvalSlot(slotDst, cellPtrDst, cellRefDst, idx Reg) {
	a := g.a
	a.Load(cellPtrDst, RDI, ncCl)
	a.CmpMem(idx, cellPtrDst, offClUpvals+8, true)
	a.Jcc(CondAE, g.exit)
	a.Load(cellPtrDst, cellPtrDst, offClUpvals)
	a.LeaIdx(cellPtrDst, cellPtrDst, idx, 4, 0)
	a.LoadU32(cellRefDst, cellPtrDst, 0)
	a.Op(Test, cellRefDst, cellRefDst, false)
	a.Jcc(CondE, g.exit)
	a.Load(slotDst, RDI, ncCageBase)
	a.LeaIdx(cellPtrDst, slotDst, cellRefDst, 8, 0)
	a.LoadU32(slotDst, cellPtrDst, offHdrAux32)
	a.Load(cellPtrDst, RDI, ncCageBase)
	a.LeaIdx(slotDst, cellPtrDst, slotDst, 8, 0)
	a.LeaIdx(cellPtrDst, cellPtrDst, cellRefDst, 8, 0)
}

// site puts &ic[C] in dst, exiting if R15 == 0.
func (g *nativeGen) site(dst Reg) {
	a := g.a
	a.Op(Test, R15, R15, true)
	a.Jcc(CondE, g.exit)
	a.MovRR(dst, RAX)
	a.ShiftImm(Shr, dst, 48, true)
	a.MovImm(R8, uint64(sizePropCache))
	a.Imul(dst, R8)
	a.Op(Add, dst, R15, true)
}

// ownSlot checks objPtr's shape recordID against site RCX's ownShape.recordID
// and puts the property slot address in slotDst, or jumps to miss.
// Uses R8, R9 as scratch.
func (g *nativeGen) ownSlot(slotDst, objPtr Reg, miss Label) {
	a := g.a
	a.LoadU32(R8, RCX, offPCOwnShapeID)
	a.Op(Test, R8, R8, false)
	a.Jcc(CondE, miss)
	a.LoadU32(R9, objPtr, offHdrAux32)
	a.Op(Cmp, R8, R9, false)
	a.Jcc(CondNE, miss)
	a.LoadU32(R8, objPtr, offObjVals)
	a.LoadS32(R9, RCX, offPCIdx)
	a.Load(slotDst, RDI, ncCageBase)
	a.LeaIdx(slotDst, slotDst, R8, 8, 0)
	a.LeaIdx(slotDst, slotDst, R9, 8, 0)
}

// readSlot resolves a property read at site RCX on objPtr (RSI), putting the
// slot address in RCX (or exiting). Handles ownShape, prototype holders (p1/p2/cell),
// polymorphic entries (propPoly), megamorphic Realm.shared, and small-table own scan.
func (g *nativeGen) readSlot(objPtr Reg) {
	g.readSlotOr(objPtr, g.exit)
}

func (g *nativeGen) readSlotOr(objPtr Reg, onMiss Label) {
	a := g.a
	miss, poly, checkEntry, hit, holder, checkCell, p2check, loadSlot :=
		a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(),
		a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	mega := onMiss
	if g.megaMiss != 0 {
		mega = g.megaMiss
		g.megaRet = hit
	}

	// Fast path: ownShape hit.
	a.LoadU32(R9, objPtr, offHdrAux32)
	a.LoadU32(R8, RCX, offPCOwnShapeID)
	a.Op(Cmp, R8, R9, false)
	a.Jcc(CondNE, miss)
	a.Op(Test, R8, R8, false)
	a.Jcc(CondE, mega)
	a.LoadU32(R8, objPtr, offObjVals)
	a.LoadS32(R9, RCX, offPCIdx)
	a.Load(RCX, RDI, ncCageBase)
	a.Op(Add, R8, R9, true)
	a.LeaIdx(RCX, RCX, R8, 8, 0)

	g.late = append(g.late, func() {
		// Check primary entry (may be prototype read) or poly entries.
		a.Bind(miss)
		a.Op(Test, R9, R9, false)
		a.Jcc(CondE, mega)
		a.LoadU32(R8, RCX, offPCShapeID)
		a.Op(Cmp, R8, R9, false)
		a.Jcc(CondE, checkEntry)

		a.Bind(poly)
		a.Load(R8, RCX, offPCPoly)
		a.Op(Test, R8, R8, true)
		a.Jcc(CondE, mega)
		a.LoadU8(RDX, R8, offPolyN)
		a.Op(Test, RDX, RDX, false)
		a.Jcc(CondE, mega)
		a.AddMem(R8, RDI, ncPolyEnt)
		loop := a.NewLabel()
		foundPoly := a.NewLabel()
		a.Bind(loop)
		a.LoadU32(RCX, R8, offPCShapeID)
		a.Op(Cmp, RCX, R9, false)
		a.Jcc(CondE, foundPoly)
		a.OpImm(Add, R8, sizePropCache, true)
		a.OpImm(Sub, RDX, 1, false)
		a.Jcc(CondNE, loop)
		a.Jmp(mega)

		a.Bind(foundPoly)
		a.MovRR(RCX, R8)

		// Entry in RCX matches shape; reject getters and additions (next != nil).
		a.Bind(checkEntry)
		a.LoadU8(R8, RCX, offPCGetter)
		a.Op(Test, R8, R8, false)
		a.Jcc(CondNE, onMiss)
		a.Load(R8, RCX, offPCNext)
		a.Op(Test, R8, R8, true)
		a.Jcc(CondNE, onMiss)
		// Check cell before p1 (null-proto absent entries have p1 == 0, cell != nil).
		a.Load(R8, RCX, offPCCell)
		a.Op(Test, R8, R8, true)
		a.Jcc(CondNE, checkCell)
		// Check p1: 0 => own property on objPtr.
		a.LoadU32(R8, RCX, offPCP1)
		a.Op(Test, R8, R8, false)
		a.Jcc(CondNE, holder)
		a.MovRR(RDX, objPtr)
		a.Jmp(loadSlot)

		a.Bind(holder)
		// Convert p1 Ref to ptr in RDX; check s1.
		g.refToPtr(RDX, R8, R9)
		a.Load(R8, RCX, offPCS1)
		a.Op(Test, R8, R8, true)
		a.Jcc(CondE, onMiss)
		a.LoadU32(R8, R8, offShapeRecordID)
		a.LoadU32(R9, RDX, offHdrAux32)
		a.Op(Cmp, R8, R9, false)
		a.Jcc(CondNE, onMiss)
		// Check p2 if present.
		a.LoadU32(R8, RCX, offPCP2)
		a.Op(Test, R8, R8, false)
		a.Jcc(CondE, loadSlot)
		a.Bind(p2check)
		g.refToPtr(RDX, R8, R9)
		a.Load(R8, RCX, offPCS2)
		a.Op(Test, R8, R8, true)
		a.Jcc(CondE, onMiss)
		a.LoadU32(R8, R8, offShapeRecordID)
		a.LoadU32(R9, RDX, offHdrAux32)
		a.Op(Cmp, R8, R9, false)
		a.Jcc(CondNE, onMiss)
		a.Jmp(loadSlot)

		a.Bind(checkCell)
		a.LoadU8(R8, R8, offCellValid)
		a.Op(Test, R8, R8, false)
		a.Jcc(CondE, onMiss)
		// Holder is p2 when cell is set (absentHolder = ^uint32(0) -> Undefined).
		a.LoadU32(R8, RCX, offPCP2)
		a.Op(Test, R8, R8, false)
		a.Jcc(CondE, onMiss)
		a.OpImm(Cmp, R8, -1, false)
		notAbsent := a.NewLabel()
		a.Jcc(CondNE, notAbsent)
		a.Lea(RCX, RDI, ncUndef)
		a.Jmp(hit)
		a.Bind(notAbsent)
		g.refToPtr(RDX, R8, R9)

		a.Bind(loadSlot)
		a.LoadS32(R9, RCX, offPCIdx)
		a.Op(Test, R9, R9, false)
		a.Jcc(CondS, onMiss)
		a.LoadU32(R8, RDX, offObjVals)
		a.Load(RCX, RDI, ncCageBase)
		a.LeaIdx(RCX, RCX, R8, 8, 0)
		a.LeaIdx(RCX, RCX, R9, 8, 0)
		a.Jmp(hit)
	})
	a.Bind(hit)
}

// arith emits float64 arithmetic: kind 0 = R[A]=R[B] op R[C], kind 1 = R[A]=R[B] op SC,
// kind 2 = R[A] = R[A] op 1.
func (g *nativeGen) arith(op SSE, kind int) {
	a := g.a
	switch kind {
	case 0:
		g.decB(RDX)
		g.numMem(0, RDX)
		g.decC(RSI)
		g.numMem(1, RSI)
		a.SSEOp(op, 0, 1)
	case 1:
		g.decB(RDX)
		g.numMem(0, RDX)
		g.immSC(RCX)
		a.Cvtsi2sd(1, RCX, true)
		a.SSEOp(op, 0, 1)
	case 2:
		g.decA(RDX)
		g.numMem(0, RDX)
		a.LoadSD(1, RDI, ncOne)
		a.SSEOp(op, 0, 1)
	}
	g.canon(0)
	g.storeA(0)
}

func (g *nativeGen) postStep(op SSE) {
	a := g.a
	g.decB(RSI)
	g.numMem(0, RSI)
	a.MovQX(1, 0)
	a.LoadSD(2, RDI, ncOne)
	a.SSEOp(op, 1, 2)
	g.canon(1)
	a.StoreSDIdx(R12, RSI, 1, 0, 1)
	g.storeA(0)
}

func (g *nativeGen) bitImm(body func(), unsigned ...bool) {
	a := g.a
	g.decB(RSI)
	g.num(0, RSI)
	g.toInt32(R9, 0)
	g.immSC(RCX)
	body()
	if len(unsigned) > 0 && unsigned[0] {
		a.MovRR32(R9, R9)
		a.Cvtsi2sd(0, R9, true)
	} else {
		a.Cvtsi2sd(0, R9, false)
	}
	g.storeA(0)
}

func (g *nativeGen) bitReg(body func(), unsigned ...bool) {
	a := g.a
	g.decB(RSI)
	g.num(0, RSI)
	g.decC(RDX)
	g.num(1, RDX)
	g.toInt32(R9, 0)
	g.toInt32(RCX, 1)
	body()
	if len(unsigned) > 0 && unsigned[0] {
		a.MovRR32(R9, R9)
		a.Cvtsi2sd(0, R9, true)
	} else {
		a.Cvtsi2sd(0, R9, false)
	}
	g.storeA(0)
}

func (g *nativeGen) mulImm() {
	a := g.a
	g.decB(RDX)
	g.num(0, RDX)
	g.immSC(RCX)
	a.Cvtsi2sd(1, RCX, true)
	a.SSEOp(MulSD, 0, 1)
	g.canon(0)
	g.storeA(0)
}

func (g *nativeGen) arithI32(op SSE, imm bool) {
	a := g.a
	g.decB(RDX)
	g.num(0, RDX)
	if imm {
		g.immSC(RCX)
		a.Cvtsi2sd(1, RCX, true)
	} else {
		g.decC(RSI)
		g.num(1, RSI)
	}
	a.SSEOp(op, 0, 1)
	g.toInt32(R9, 0)
	a.Cvtsi2sd(0, R9, false)
	g.storeA(0)
}

func (g *nativeGen) binOp() {
	a := g.a
	div, rem := a.NewLabel(), a.NewLabel()
	g.decB(RDX)
	g.num(0, RDX)
	g.decC(RSI)
	g.num(1, RSI)
	a.MovRR32(R8, RAX)
	a.ShiftImm(Shr, R8, 8, false)
	a.OpImm(And, R8, 0xFF, false)
	a.OpImm(Cmp, R8, int32(bytecode.OpDiv), false)
	a.Jcc(CondE, div)
	a.OpImm(Cmp, R8, int32(bytecode.OpMod), false)
	a.Jcc(CondNE, g.exit)
	// Fast int32 remainder where both operands are exact non-zero int32s and result != -0.
	a.Bind(rem)
	a.Cvttsd2si(R8, 0)
	a.MovRR32(RCX, R8)
	a.Movsxd(RCX, RCX)
	a.Op(Cmp, R8, RCX, true)
	a.Jcc(CondNE, g.exit)
	a.Cvtsi2sd(2, R8, false)
	a.SSEOp(UcomiSD, 0, 2)
	a.Jcc(CondP, g.exit)
	a.Jcc(CondNE, g.exit)
	// Avoid -0 dividend.
	a.MovQFromX(RCX, 0)
	a.MovImm(RDX, 1<<63)
	a.Op(Cmp, RCX, RDX, true)
	a.Jcc(CondE, g.exit)

	a.Cvttsd2si(R9, 1)
	a.MovRR32(RCX, R9)
	a.Movsxd(RCX, RCX)
	a.Op(Cmp, R9, RCX, true)
	a.Jcc(CondNE, g.exit)
	a.Op(Test, R9, R9, false)
	a.Jcc(CondE, g.exit)
	a.Cvtsi2sd(2, R9, false)
	a.SSEOp(UcomiSD, 1, 2)
	a.Jcc(CondP, g.exit)
	a.Jcc(CondNE, g.exit)
	// Guard INT32_MIN % -1.
	a.OpImm(Cmp, R8, -1<<31, false)
	safe := a.NewLabel()
	a.Jcc(CondNE, safe)
	a.OpImm(Cmp, R9, -1, false)
	a.Jcc(CondE, g.exit)
	a.Bind(safe)
	a.MovRR(RAX, R8)
	a.Cqo()
	a.Idiv(R9)
	// If remainder == 0 and dividend < 0, result must be -0.0 -> exit.
	a.Op(Test, RDX, RDX, true)
	nonzero := a.NewLabel()
	a.Jcc(CondNE, nonzero)
	a.Op(Test, R8, R8, true)
	a.Jcc(CondS, g.exit)
	a.Bind(nonzero)
	a.Cvtsi2sd(0, RDX, true)
	a.Load(RAX, RBX, 0)
	g.storeA(0)

	a.Bind(div)
	a.SSEOp(DivSD, 0, 1)
	g.canon(0)
	g.storeA(0)
}

// cmp compares R[A] with R[B] (or signed imm SB) as float64 and branches by SC.
func (g *nativeGen) cmp(imm, swap bool, cond Cond, unorderedTaken bool) {
	a := g.a
	tk := a.NewLabel()
	g.decA(RDX)
	g.num(0, RDX)
	if imm {
		g.immSB(RCX)
		a.Cvtsi2sd(1, RCX, true)
	} else {
		g.decB(RSI)
		g.num(1, RSI)
	}
	if swap {
		a.SSEOp(UcomiSD, 1, 0)
	} else {
		a.SSEOp(UcomiSD, 0, 1)
	}
	if unorderedTaken {
		a.Jcc(CondP, tk)
	}
	a.Jcc(cond, tk)
	g.next()
	a.Bind(tk)
	g.immSC(RCX)
	g.taken(RCX)
}

func (g *nativeGen) cmpU(cond Cond) {
	a := g.a
	tk := a.NewLabel()
	g.decA(RDX)
	g.num(0, RDX)
	g.decB(RCX)
	a.ShiftImm(Shr, RCX, 3, true)
	g.upvalSlot(RSI, R8, R9, RCX)
	a.Load(R9, RSI, 0)
	a.Op(Cmp, R9, R10, true)
	a.Jcc(CondAE, g.exit)
	a.MovQToX(1, R9)
	a.SSEOp(UcomiSD, 1, 0)
	a.Jcc(cond, tk)
	g.next()
	a.Bind(tk)
	g.immSC(RCX)
	g.taken(RCX)
}

// stepCmp emits step-and-branch (reg_table_step.go):
// R[A] += StepK(X); if R[A] is not a number -> exit (unmodified).
// After storing R[A]: if bound is not a number -> pc+1 (partner);
// if cmp holds -> if off<0 && bud<=1 -> pc+1 else taken; else -> pc+2.
func (g *nativeGen) stepCmp(kind int, cond Cond, dec bool) {
	a := g.a
	tk, partner := a.NewLabel(), a.NewLabel()
	g.decA(RDX)
	g.num(0, RDX)
	// StepK(x) = int8(x<<1) >> 1 (signed 7-bit step in low 7 bits of X).
	a.LoadU8(RCX, RBX, 1)
	a.ShiftImm(Shl, RCX, 57, true)
	a.ShiftImm(Sar, RCX, 57, true)
	a.Cvtsi2sd(2, RCX, true)
	a.SSEOp(AddSD, 0, 2)
	g.canon(0)
	a.StoreSDIdx(R12, RDX, 1, 0, 0)
	switch kind {
	case 0: // reg B
		g.decB(RSI)
		g.numOr(1, RSI, partner)
	case 1: // imm SB
		g.immSB(RCX)
		a.Cvtsi2sd(1, RCX, true)
	case 2: // upval B
		g.decB(RCX)
		a.ShiftImm(Shr, RCX, 3, true)
		a.Load(R8, RDI, ncCl)
		a.CmpMem(RCX, R8, offClUpvals+8, true)
		a.Jcc(CondAE, partner)
		a.Load(R8, R8, offClUpvals)
		a.LeaIdx(R8, R8, RCX, 4, 0)
		a.LoadU32(R9, R8, 0)
		a.Op(Test, R9, R9, false)
		a.Jcc(CondE, partner)
		a.Load(RSI, RDI, ncCageBase)
		a.LeaIdx(R8, RSI, R9, 8, 0)
		a.LoadU32(R9, R8, offHdrAux32)
		a.LeaIdx(RSI, RSI, R9, 8, 0)
		a.Load(R9, RSI, 0)
		a.Op(Cmp, R9, R10, true)
		a.Jcc(CondAE, partner)
		a.MovQToX(1, R9)
	}
	if dec {
		// jgt_imm / jge_imm: compare A vs B
		a.SSEOp(UcomiSD, 0, 1)
	} else {
		// jlt / jle: compare B vs A
		a.SSEOp(UcomiSD, 1, 0)
	}
	a.Jcc(cond, tk)
	// Comparison false: skip partner at pc+1 -> advance by 16 bytes (pc+2).
	a.OpImm(Add, RBX, 16, true)
	g.dispatch()

	a.Bind(tk)
	g.immSC(RCX)
	fwd := a.NewLabel()
	a.Op(Test, RCX, RCX, true)
	a.Jcc(CondGE, fwd)
	a.OpImm(Cmp, R11, 1, true)
	a.Jcc(CondLE, partner)
	a.OpImm(Sub, R11, 1, true)
	a.Bind(fwd)
	a.LeaIdx(RBX, RBX, RCX, 8, 8)
	g.dispatch()

	a.Bind(partner)
	g.next()
}

// strictEq emits === and !== on 8-byte NaN-boxed Values.
func (g *nativeGen) strictEq(jumpIfEq bool) {
	a := g.a
	eq, ne, nonNum := a.NewLabel(), a.NewLabel(), a.NewLabel()
	g.decA(RDX)
	g.decB(RSI)
	a.LoadIdx(R9, R12, RDX, 1, 0)
	a.LoadIdx(R8, R12, RSI, 1, 0)
	a.Op(Cmp, R9, R10, true)
	a.Jcc(CondAE, nonNum)
	a.Op(Cmp, R8, R10, true)
	a.Jcc(CondAE, nonNum)
	a.MovQToX(0, R9)
	a.MovQToX(1, R8)
	a.SSEOp(UcomiSD, 0, 1)
	a.Jcc(CondP, ne)
	a.Jcc(CondNE, ne)
	a.Jmp(eq)

	a.Bind(nonNum)
	// Fast check: if either is float, or one is undef/null/bool/obj/sym/shortBig:
	// identical bits => equal (except NaN which already went above; HeapBigInt/String equal bits => equal!).
	// Different bits: only String/String or HeapBigInt/HeapBigInt or Int32 need Go.
	a.Op(Cmp, R9, R8, true)
	a.Jcc(CondE, eq)
	// Different bits: check if both are String or both are HeapBigInt, or either is TagInt32.
	a.MovRR(RCX, R9)
	a.ShiftImm(Shr, RCX, 32, true)
	a.MovImm(RDX, tagInt32>>32)
	a.Op(Cmp, RCX, RDX, true)
	a.Jcc(CondE, g.exit)
	a.MovRR(RSI, R8)
	a.ShiftImm(Shr, RSI, 32, true)
	a.Op(Cmp, RSI, RDX, true)
	a.Jcc(CondE, g.exit)
	a.Op(Cmp, RCX, RSI, true)
	a.Jcc(CondNE, ne)
	// Same high 32-bit tag, different low 32 bits: Strings or HeapBigInts need deep compare.
	a.MovImm(RDX, stringBits>>32)
	a.Op(Cmp, RCX, RDX, true)
	strCmp := a.NewLabel()
	a.Jcc(CondE, strCmp)
	a.MovImm(RDX, heapBigBits>>32)
	a.Op(Cmp, RCX, RDX, true)
	a.Jcc(CondE, g.exit)
	// Otherwise (bool, object, symbol, shortBig): different bits means !==.
	a.Jmp(ne)
	a.Bind(strCmp)
	a.Load(RCX, RDI, ncCageBase)
	a.MovRR32(RDX, R9)
	a.LeaIdx(RDX, RCX, RDX, 8, 0)
	a.MovRR32(RSI, R8)
	a.LeaIdx(RSI, RCX, RSI, 8, 0)
	a.LoadU32(RCX, RDX, offStrLength)
	a.LoadU32(R8, RSI, offStrLength)
	a.Op(Cmp, RCX, R8, false)
	a.Jcc(CondNE, ne)
	a.LoadU8(R9, RDX, offHdrKind)
	a.OpImm(Cmp, R9, int32(heapKindFlatASCII), false)
	a.Jcc(CondNE, g.exit)
	a.LoadU8(R9, RSI, offHdrKind)
	a.OpImm(Cmp, R9, int32(heapKindFlatASCII), false)
	a.Jcc(CondNE, g.exit)
	a.Op(Test, RCX, RCX, false)
	a.Jcc(CondE, eq)
	a.LoadU8(R9, RDX, heapStringHdrSize)
	a.LoadU8(R8, RSI, heapStringHdrSize)
	a.Op(Cmp, R9, R8, false)
	a.Jcc(CondNE, ne)
	a.OpImm(Cmp, RCX, 1, false)
	a.Jcc(CondE, eq)
	a.Jmp(g.exit)

	if jumpIfEq {
		a.Bind(eq)
		g.immSC(RCX)
		g.taken(RCX)
		a.Bind(ne)
		g.next()
	} else {
		a.Bind(ne)
		g.immSC(RCX)
		g.taken(RCX)
		a.Bind(eq)
		g.next()
	}
}

// looseEq emits == and != for numbers, same-tag non-string/non-bigint values,
// and undefined/null pairs (HTMLDDA exits to Go).
func (g *nativeGen) looseEq(jumpIfEq bool) {
	a := g.a
	eq, ne, nonNum := a.NewLabel(), a.NewLabel(), a.NewLabel()
	g.decA(RDX)
	g.decB(RSI)
	a.LoadIdx(R9, R12, RDX, 1, 0)
	a.LoadIdx(R8, R12, RSI, 1, 0)
	a.Op(Cmp, R9, R10, true)
	a.Jcc(CondAE, nonNum)
	a.Op(Cmp, R8, R10, true)
	a.Jcc(CondAE, nonNum)
	a.MovQToX(0, R9)
	a.MovQToX(1, R8)
	a.SSEOp(UcomiSD, 0, 1)
	a.Jcc(CondP, ne)
	a.Jcc(CondNE, ne)
	a.Jmp(eq)

	a.Bind(nonNum)
	// Check undefined/null pairs first.
	checkNull := func(v, other Reg, next Label) {
		a.CmpMem(v, RDI, ncUndef, true)
		isNU := a.NewLabel()
		a.Jcc(CondE, isNU)
		a.CmpMem(v, RDI, ncNull, true)
		a.Jcc(CondNE, next)
		a.Bind(isNU)
		a.CmpMem(other, RDI, ncUndef, true)
		a.Jcc(CondE, eq)
		a.CmpMem(other, RDI, ncNull, true)
		a.Jcc(CondE, eq)
		// If other is an object, check HTMLDDA; otherwise not equal.
		a.Load(RCX, RDI, ncObjBits)
		a.Op(Xor, RCX, other, true)
		a.MovRR32(RDX, RCX)
		a.Op(Cmp, RCX, RDX, true)
		a.Jcc(CondNE, ne)
		g.refToPtr(RCX, RDX, RSI)
		a.LoadU16(RCX, RCX, offHdrAux16)
		a.OpImm(And, RCX, int32(objHTMLDDA), false)
		a.Jcc(CondNE, g.exit)
		a.Jmp(ne)
	}
	notANull, notBNull := a.NewLabel(), a.NewLabel()
	checkNull(R9, R8, notANull)
	a.Bind(notANull)
	checkNull(R8, R9, notBNull)
	a.Bind(notBNull)

	// Same high 32-bit tag for bool, symbol, object: equal iff bits equal.
	a.MovRR(RCX, R9)
	a.ShiftImm(Shr, RCX, 32, true)
	a.MovRR(RDX, R8)
	a.ShiftImm(Shr, RDX, 32, true)
	a.Op(Cmp, RCX, RDX, true)
	a.Jcc(CondNE, g.exit)
	a.MovImm(RSI, objectBits>>32)
	a.Op(Cmp, RCX, RSI, true)
	sameKind := a.NewLabel()
	a.Jcc(CondE, sameKind)
	a.MovImm(RSI, symbolBits>>32)
	a.Op(Cmp, RCX, RSI, true)
	a.Jcc(CondE, sameKind)
	a.MovImm(RSI, tagBool>>32)
	a.Op(Cmp, RCX, RSI, true)
	a.Jcc(CondNE, g.exit)
	a.Bind(sameKind)
	a.Op(Cmp, R9, R8, true)
	a.Jcc(CondE, eq)
	a.Jmp(ne)

	if jumpIfEq {
		a.Bind(eq)
		g.immSC(RCX)
		g.taken(RCX)
		a.Bind(ne)
		g.next()
	} else {
		a.Bind(ne)
		g.immSC(RCX)
		g.taken(RCX)
		a.Bind(eq)
		g.next()
	}
}

// light calls a Go helper func value at fnOff (e.g. ncClosureFn, ncLitFn) with
// (regs, w, pc, ctx) via nativeCallH, returning to after.
func (g *nativeGen) light(fnOff int32, after Label) {
	a := g.a
	a.Store(RDI, ncIP, RBX)
	a.Store(RDI, ncBudget, R11)
	a.Load(RDX, RDI, ncRT)
	a.Store(RDX, offRtBackEdges, R11)
	a.LeaLabel(R8, after)
	a.Store(RDI, ncAfter, R8)
	a.MovRR(RCX, RBX)
	a.Load(RDX, RDI, ncCodeBase)
	a.Op(Sub, RCX, RDX, true)
	a.ShiftImm(Shr, RCX, 3, true)
	a.MovRR(RBX, RAX)
	a.MovRR(RAX, R12)
	a.MovRR(RSI, RDI)
	a.Load(RDX, RDI, fnOff)
	a.JmpMem(RDI, ncCallH)
}

func (g *nativeGen) reload(entry bool) {
	a := g.a
	if !entry {
		a.Load(RDX, RDI, ncRT)
		a.Load(R11, RDX, offRtBackEdges)
	} else {
		a.Load(R11, RDI, ncBudget)
	}
	a.Load(RBX, RDI, ncIP)
	a.Load(R12, RDI, ncRegs)
	a.Load(R13, RDI, ncTable)
	a.Load(R15, RDI, ncIC)
	a.Load(R10, RDI, ncTagBase)
}

// exitState saves IP, budget, instruction word, and PC into nativeCtx,
// leaving instruction word in RAX and PC in RCX.
func (g *nativeGen) exitState() {
	a := g.a
	a.Store(RDI, ncIP, RBX)
	a.Store(RDI, ncBudget, R11)
	a.Load(RAX, RBX, 0)
	a.Store(RDI, ncW, RAX)
	a.MovRR(RCX, RBX)
	a.Load(RDX, RDI, ncCodeBase)
	a.Op(Sub, RCX, RDX, true)
	a.ShiftImm(Shr, RCX, 3, true)
	a.Store(RDI, ncPC, RCX)
}

func (g *nativeGen) exitStub() {
	a := g.a
	slow, afterSlow, back, end, noCount := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Align(16)
	a.Bind(g.exit)
	g.exitState()
	a.CmpMemImm8(RDI, ncTopOK, 0)
	a.Jcc(CondE, slow)

	count := a.NewLabel()
	a.CmpMemImm8(RDI, ncCntExits, 0)
	a.Jcc(CondNE, count)
	a.Bind(noCount)
	g.calls = append(g.calls, func() {
		a.Bind(count)
		a.Load(RDX, RDI, ncCntExits)
		a.MovZX8(R8, RAX)
		a.LeaIdx(RDX, RDX, R8, 8, 0)
		a.LockIncMem(RDX, 0)
		a.Jmp(noCount)
	})
	a.Load(RDX, RDI, ncRT)
	a.Store(RDX, offRtBackEdges, R11)
	a.LeaLabel(R8, g.exitAfter)
	a.Store(RDI, ncAfter, R8)
	a.MovRR(RBX, RAX)
	a.MovZX8(RDX, RAX)
	a.Load(R8, RDI, ncGoTable)
	a.LoadIdx(RDX, R8, RDX, 8, 0)
	have := a.NewLabel()
	a.CmpMemImm8(RDI, ncMiss, 0)
	a.Jcc(CondE, have)
	a.StoreImm(RDI, ncMiss, 0)
	a.Load(RDX, RDI, ncCallMissFn)
	a.Bind(have)
	a.Load(RSI, RDI, ncTop)
	a.Load(RAX, RSI, offStRegs)
	a.JmpMem(RDI, ncCallH)

	a.Bind(g.exitAfter)
	a.Op(Test, RAX, RAX, true)
	a.Jcc(CondNS, back)
	a.MovImm(RCX, uint64(1)<<63)
	a.Op(Cmp, RAX, RCX, true)
	a.Jcc(CondE, end)
	// ^pc: run slow handler.
	a.LeaLabel(R8, afterSlow)
	a.Store(RDI, ncAfter, R8)
	a.Op(Xor, RCX, RCX, true)
	a.Op(Sub, RCX, RAX, true)
	a.OpImm(Sub, RCX, 1, true)
	a.Load(R8, RDI, ncCodeBase)
	a.LoadIdx(RBX, R8, RCX, 8, 0)
	a.MovZX8(RDX, RBX)
	a.Load(R8, RDI, ncSlowTable)
	a.LoadIdx(RDX, R8, RDX, 8, 0)
	a.Load(RSI, RDI, ncTop)
	a.Load(RAX, RSI, offStRegs)
	a.JmpMem(RDI, ncCallH)

	a.Bind(afterSlow)
	a.Op(Test, RAX, RAX, true)
	a.Jcc(CondS, end)

	a.Bind(back)
	a.Load(RDX, RDI, ncRT)
	a.Load(R11, RDX, offRtBackEdges)
	a.Load(RBX, RDI, ncCodeBase)
	a.LeaIdx(RBX, RBX, RAX, 8, 0)
	a.Load(R12, RDI, ncRegs)
	a.Load(R13, RDI, ncTable)
	a.Load(R15, RDI, ncIC)
	a.Load(R10, RDI, ncTagBase)
	g.dispatch()

	a.Bind(end)
	a.StoreImm(RDI, ncEnded, 1)
	a.Load(RDX, RDI, ncRT)
	a.Load(R11, RDX, offRtBackEdges)
	a.Store(RDI, ncBudget, R11)
	a.Bind(slow)
	a.Ret()

	a.Bind(g.exitRet)
	g.exitState()
	a.Ret()
}

// afterTail binds exitAfter for the owned variant's lightCall paths.
func (g *nativeGen) afterTail() {
	a := g.a
	back, end, afterSlow := a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Bind(g.exitAfter)
	a.Op(Test, RAX, RAX, true)
	a.Jcc(CondNS, back)
	a.MovImm(RCX, uint64(1)<<63)
	a.Op(Cmp, RAX, RCX, true)
	a.Jcc(CondE, end)
	a.LeaLabel(R8, afterSlow)
	a.Store(RDI, ncAfter, R8)
	a.Op(Xor, RCX, RCX, true)
	a.Op(Sub, RCX, RAX, true)
	a.OpImm(Sub, RCX, 1, true)
	a.Load(R8, RDI, ncCodeBase)
	a.LoadIdx(RBX, R8, RCX, 8, 0)
	a.MovZX8(RDX, RBX)
	a.Load(R8, RDI, ncSlowTable)
	a.LoadIdx(RDX, R8, RDX, 8, 0)
	a.Load(RSI, RDI, ncTop)
	a.Load(RAX, RSI, offStRegs)
	a.JmpMem(RDI, ncCallH)

	a.Bind(afterSlow)
	a.Op(Test, RAX, RAX, true)
	a.Jcc(CondS, end)

	a.Bind(back)
	a.Load(RDX, RDI, ncRT)
	a.Load(R11, RDX, offRtBackEdges)
	a.Load(RBX, RDI, ncCodeBase)
	a.LeaIdx(RBX, RBX, RAX, 8, 0)
	a.Load(R12, RDI, ncRegs)
	a.Load(R13, RDI, ncTable)
	a.Load(R15, RDI, ncIC)
	a.Load(R10, RDI, ncTagBase)
	g.dispatch()

	a.Bind(end)
	a.StoreImm(RDI, ncEnded, 1)
	a.Load(RDX, RDI, ncRT)
	a.Load(R11, RDX, offRtBackEdges)
	a.Store(RDI, ncBudget, R11)
	a.Ret()
}
