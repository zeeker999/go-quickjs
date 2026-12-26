package mir

import (
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/asm/amd64"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// Engine-heap (8-byte NaN-boxed Value, 32-bit compressed Ref, StickyImmix
// barriers) code generation helpers for amd64.

// refToPtr turns a 32-bit compressed engine-heap Ref in ref (ignoring any
// upper tag bits) into its 64-bit cage address in dst. Touches dst only.
func (c *compiler) refToPtr(dst, ref amd64.Reg) {
	c.a.MovRR32(dst, ref)
	c.a.ShiftImm(amd64.Shl, dst, 3, true)
	c.a.AddMem(dst, regCtx, abi.OffCageBase)
}

// ptrToRef turns a 64-bit cage address in ptr into its zero-extended 32-bit
// compressed Ref in dst. Touches dst only.
func (c *compiler) ptrToRef(dst, ptr amd64.Reg) {
	if dst != ptr {
		c.a.MovRR(dst, ptr)
	}
	c.a.OpMem(amd64.Sub, dst, regCtx, abi.OffCageBase, true)
	c.a.ShiftImm(amd64.Shr, dst, 3, true)
}

// storeGoArgPtr stores a Go pointer r into ctx.GoArgs[idx].Ref.
func (c *compiler) storeGoArgPtr(idx int32, r amd64.Reg) {
	c.a.Store(regCtx, abi.OffGoArgs+idx*goArgSize+goArgRef, r)
}

// storeGoArgObj stores an engine-heap Object Ref boxed as a TagObject Value
// in GoArgs[idx].Num so it is traced as a GC root.
func (c *compiler) storeGoArgObj(idx int32, objRef, tmp amd64.Reg) {
	c.a.MovRR32(tmp, objRef)
	c.a.OpMem(amd64.Or, tmp, regCtx, abi.OffConsts, true) // Consts[0] == TagObject
	c.a.Store(regCtx, abi.OffGoArgs+idx*goArgSize+goArgNum, tmp)
	c.a.StoreImm(regCtx, abi.OffGoArgs+idx*goArgSize+goArgRef, 0)
}

// storeGoArgStr stores an engine-heap String Ref boxed as a TagString Value
// in GoArgs[idx].Num so it is traced as a GC root.
func (c *compiler) storeGoArgStr(idx int32, strRef, tmp amd64.Reg) {
	c.a.MovRR32(tmp, strRef)
	c.a.OpMem(amd64.Or, tmp, regCtx, abi.OffConsts+8, true) // Consts[1] == TagString
	c.a.Store(regCtx, abi.OffGoArgs+idx*goArgSize+goArgNum, tmp)
	c.a.StoreImm(regCtx, abi.OffGoArgs+idx*goArgSize+goArgRef, 0)
}

// loadGoArgObj loads the engine-heap Object Ref from ctx.GoArgs[idx].Num into
// dst.
func (c *compiler) loadGoArgObj(dst amd64.Reg, idx int32) {
	c.a.LoadU32(dst, regCtx, abi.OffGoArgs+idx*goArgSize+goArgNum)
}

// heapCmpTag compares the upper 32 bits of val against tag>>32, setting flags.
func (c *compiler) heapCmpTag(val, tmp amd64.Reg, tag uint64) {
	if tmp != val {
		c.a.MovRR(tmp, val)
	}
	c.a.ShiftImm(amd64.Shr, tmp, 32, true)
	c.a.OpImm(amd64.Cmp, tmp, int32(uint32(tag>>32)), false)
}

// heapExtractRef verifies val carries the 32-bit tag and a nonzero Ref,
// leaving the zero-extended 32-bit Ref in dst, or jumps to fail.
// tmp must differ from val (unless dst == val and val is not needed after,
// in which case dst != tmp).
func (c *compiler) heapExtractRef(dst, val, tmp amd64.Reg, tag uint64, fail amd64.Label) {
	c.heapCmpTag(val, tmp, tag)
	c.a.Jcc(amd64.CondNE, fail)
	c.a.MovRR32(dst, val)
	c.a.Op(amd64.Test, dst, dst, false)
	c.a.Jcc(amd64.CondE, fail)
}

// heapShapeCmp compares objPtr's shape recordID against shapePtr.recordID,
// jumping to miss if they differ or if the shape has been swept (recordID==0).
// Clobbers tmp only (must differ from objPtr).
func (c *compiler) heapShapeCmp(objPtr amd64.Reg, shapePtr uintptr, tmp amd64.Reg, miss amd64.Label) {
	if id := c.constShapeID(shapePtr); id != 0 {
		c.a.LoadU32(tmp, objPtr, c.enc.HeaderAux32)
		c.a.OpImm(amd64.Cmp, tmp, int32(id), false)
		c.a.Jcc(amd64.CondNE, miss)
		return
	}
	c.movImm(tmp, uint64(shapePtr))
	c.a.LoadU32(tmp, tmp, c.enc.ShapeRecordID)
	c.a.Op(amd64.Test, tmp, tmp, false)
	c.a.Jcc(amd64.CondE, miss)
	c.a.CmpMem(tmp, objPtr, c.enc.HeaderAux32, false)
	c.a.Jcc(amd64.CondNE, miss)
}

// heapShapePtr resolves a uint32 shape recordID in idReg into its *shape Go
// pointer in dst via ctx.ShapeTable, jumping to nilLbl if idReg==0 or entry==nil.
// tmp must differ from dst and idReg.
func (c *compiler) heapShapePtr(dst, idReg, tmp amd64.Reg, nilLbl amd64.Label) {
	c.a.Op(amd64.Test, idReg, idReg, false)
	c.a.Jcc(amd64.CondE, nilLbl)
	c.a.MovRR32(dst, idReg)
	c.a.Load(tmp, regCtx, abi.OffShapeTable)
	c.a.Load(tmp, tmp, 0)
	c.a.LoadIdx(dst, tmp, dst, 8, 0)
	c.a.Op(amd64.Test, dst, dst, true)
	c.a.Jcc(amd64.CondE, nilLbl)
}

// heapObjPropsPtr loads the address of slot 0 of objPtr's properties into dst.
// Caller must ensure oh.Vals != 0.
func (c *compiler) heapObjPropsPtr(dst, objPtr amd64.Reg) {
	c.a.LoadU32(dst, objPtr, c.enc.ObjVals)
	c.refToPtr(dst, dst)
}

// heapObjPropsLen loads objPtr's property count into dst (handling both inline
// Valn != 255 and out-of-line PropStore Valn == 255). tmp must differ from dst
// and objPtr.
func (c *compiler) heapObjPropsLen(dst, objPtr, tmp amd64.Reg) {
	if tmp == dst || tmp == objPtr {
		panic("mir: heapObjPropsLen register alias")
	}
	zero, inline, done := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	c.a.LoadU32(tmp, objPtr, c.enc.ObjVals)
	c.a.Op(amd64.Test, tmp, tmp, false)
	c.a.Jcc(amd64.CondE, zero)
	c.a.LoadU8(dst, objPtr, c.enc.ObjValn)
	c.a.OpImm(amd64.Cmp, dst, 255, false)
	c.a.Jcc(amd64.CondNE, inline)
	c.refToPtr(tmp, tmp)
	c.a.LoadU32(dst, tmp, -c.enc.ValueArrayHdrSize+c.enc.VAInitLen)
	c.a.Jmp(done)
	c.a.Bind(zero)
	c.a.Op(amd64.Xor, dst, dst, false)
	c.a.Bind(inline)
	c.a.Bind(done)
}

// heapObjPropsCap loads objPtr's property capacity into dst. tmp must differ
// from dst and objPtr.
func (c *compiler) heapObjPropsCap(dst, objPtr, tmp amd64.Reg) {
	if tmp == dst || tmp == objPtr {
		panic("mir: heapObjPropsCap register alias")
	}
	zero, inline, done := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	c.a.LoadU32(tmp, objPtr, c.enc.ObjVals)
	c.a.Op(amd64.Test, tmp, tmp, false)
	c.a.Jcc(amd64.CondE, zero)
	c.a.LoadU8(dst, objPtr, c.enc.ObjValn)
	c.a.OpImm(amd64.Cmp, dst, 255, false)
	c.a.Jcc(amd64.CondNE, inline)
	c.refToPtr(tmp, tmp)
	c.a.LoadU32(dst, tmp, -c.enc.ValueArrayHdrSize+c.enc.VAAllocCap)
	c.a.Jmp(done)
	c.a.Bind(inline)
	c.a.LoadU8(dst, objPtr, c.enc.ObjInlineCap)
	c.a.Jmp(done)
	c.a.Bind(zero)
	c.a.Op(amd64.Xor, dst, dst, false)
	c.a.Bind(done)
}

// holeWord returns the array-hole sentinel word (TagHole).
func (c *compiler) holeWord() uint64 { return c.enc.Hole }

// heapFuncData loads the *funcData pointer of a KindFunction object Ref in
// objRef into dst, or jumps to fail if objRef is not a Function with FuncData.
// Clobbers t (must differ from dst; may equal objRef).
func (c *compiler) heapFuncData(dst, objRef, t amd64.Reg, fail guardTo) {
	c.refToPtr(dst, objRef)
	c.a.LoadU8(t, dst, c.enc.ObjectClass)
	c.a.OpImm(amd64.Cmp, t, int32(c.enc.ClassFunction), false)
	fail.jump(amd64.CondNE)
	c.a.TestMem8(dst, c.enc.ObjectFlags, c.enc.FlagData)
	fail.jump(amd64.CondE)
	c.a.LoadU32(t, dst, c.enc.FuncExtern)
	zero := c.a.NewLabel()
	c.heapExternSlot(t, dst, t, t, zero)
	c.cmpWord(t, c.enc.FuncData)
	fail.jump(amd64.CondNE)
	done := c.a.NewLabel()
	c.a.Jmp(done)
	c.a.Bind(zero)
	if to, ok := fail.label(); ok {
		c.a.Jmp(to)
	} else {
		c.a.Op(amd64.Xor, t, t, false)
		fail.jump(amd64.CondE)
	}
	c.a.Bind(done)
}

// heapExoticData loads the Go payload pointer of an ExoticHeader object Ref in
// objRef into dst (no type check — caller already checked ObjectClass), using
// tmp (must differ from dst).
func (c *compiler) heapExoticData(dst, objRef, tmp amd64.Reg) {
	c.refToPtr(dst, objRef)
	c.a.LoadU32(tmp, dst, c.enc.ObjectData)
	c.a.ImulImm(tmp, tmp, c.enc.ExternSlotSize, true)
	c.a.Load(dst, regCtx, abi.OffExternSlots)
	c.a.Load(dst, dst, 0)
	c.a.Op(amd64.Add, tmp, dst, true)
	c.a.Load(dst, tmp, c.enc.ExternSlotData+8)
}

// heapFuncDataUnchecked loads *funcData from a known Function Ref in objRef
// into dst, clobbering tmp (must differ from dst).
func (c *compiler) heapFuncDataUnchecked(dst, objRef, tmp amd64.Reg) {
	c.refToPtr(dst, objRef)
	c.a.LoadU32(tmp, dst, c.enc.FuncExtern)
	c.a.ImulImm(tmp, tmp, c.enc.ExternSlotSize, true)
	c.a.Load(dst, regCtx, abi.OffExternSlots)
	c.a.Load(dst, dst, 0)
	c.a.Op(amd64.Add, tmp, dst, true)
	c.a.Load(dst, tmp, c.enc.ExternSlotData+8)
}

// heapExternSlot resolves externID (uint32, > 0) in ctx.ExternSlots, loading
// its interface {typeWord, dataPtr} into dstType and dstData, or jumping to
// nilLbl if externID == 0. tmp must differ from dstData (may equal externID
// and/or dstType).
func (c *compiler) heapExternSlot(dstType, dstData, externID, tmp amd64.Reg, nilLbl amd64.Label) {
	c.a.Op(amd64.Test, externID, externID, false)
	c.a.Jcc(amd64.CondE, nilLbl)
	c.a.MovRR32(tmp, externID)
	c.a.ImulImm(tmp, tmp, c.enc.ExternSlotSize, true)
	c.a.Load(dstData, regCtx, abi.OffExternSlots)
	c.a.Load(dstData, dstData, 0)
	c.a.Op(amd64.Add, tmp, dstData, true)
	if dstType == tmp {
		c.a.Load(dstData, tmp, c.enc.ExternSlotData+8)
		c.a.Load(dstType, tmp, c.enc.ExternSlotData)
	} else {
		c.a.Load(dstType, tmp, c.enc.ExternSlotData)
		c.a.Load(dstData, tmp, c.enc.ExternSlotData+8)
	}
}

// heapRememberObj invokes the shared rememberObjRoutine with owner Ref in
// scratchC (RCX). Clobbers scratchA and scratchB.
func (c *compiler) heapRememberObj() {
	if !c.rememberObjUsed {
		c.rememberObj, c.rememberObjUsed = c.a.NewLabel(), true
	}
	back := c.a.NewLabel()
	c.a.LeaLabel(scratchB, back)
	c.a.Store(regCtx, abi.OffGoSite, scratchB)
	c.a.Jmp(c.rememberObj)
	c.a.Bind(back)
}

// heapElemBarrierCall invokes the shared elemBarrierRoutine with store Ref in
// scratchA (RAX) and element index in scratchC (RCX). Clobbers scratchB.
func (c *compiler) heapElemBarrierCall() {
	if !c.elemBarrierUsed {
		c.elemBarrier, c.elemBarrierUsed = c.a.NewLabel(), true
	}
	back := c.a.NewLabel()
	c.a.LeaLabel(scratchB, back)
	c.a.Store(regCtx, abi.OffGoSite, scratchB)
	c.a.Jmp(c.elemBarrier)
	c.a.Bind(back)
}

// rememberObjRoutine saves live allocatable registers, calls ctx.RememberObj
// (non-collecting StickyImmix object barrier: ctx in DI, owner Ref in CX,
// return address in R11), restores registers, and returns to ctx.GoSite. Does
// identical work whether Go's GC marks or not.
func (c *compiler) rememberObjRoutine() {
	c.a.Store(regCtx, abi.OffRegs+int32(regLocals)*8, regLocals)
	c.a.Store(regCtx, abi.OffRegs+int32(regStack)*8, regStack)
	for _, r := range c.usedRegs(c.gprs, false) {
		c.a.Store(c.lvr(), c.lvo(abi.OffRegs+int32(r)*8), amd64.Reg(r))
	}
	for _, r := range c.usedRegs(c.fprs, true) {
		c.a.StoreSD(c.lvr(), c.lvo(abi.OffXRegs+int32(r)*8), amd64.XReg(r))
	}
	// Preserve scratch XMM registers (callers may stash Refs in xScratch0..xScratch2 across barriers).
	for _, r := range []amd64.XReg{xScratch0, xScratch1, xScratch2} {
		c.a.StoreSD(regCtx, abi.OffXRegs+int32(r)*8, r)
	}
	back := c.a.NewLabel()
	c.a.LeaLabel(scratchB, back)
	c.a.Load(regLocals, regCtx, abi.OffRememberObj)
	c.a.JmpReg(regLocals)
	c.a.Bind(back)
	c.a.Load(regLocals, regCtx, abi.OffRegs+int32(regLocals)*8)
	c.a.Load(regStack, regCtx, abi.OffRegs+int32(regStack)*8)
	for _, r := range c.usedRegs(c.gprs, false) {
		c.a.Load(amd64.Reg(r), c.lvr(), c.lvo(abi.OffRegs+int32(r)*8))
	}
	for _, r := range c.usedRegs(c.fprs, true) {
		c.a.LoadSD(amd64.XReg(r), c.lvr(), c.lvo(abi.OffXRegs+int32(r)*8))
	}
	for _, r := range []amd64.XReg{xScratch0, xScratch1, xScratch2} {
		c.a.LoadSD(r, regCtx, abi.OffXRegs+int32(r)*8)
	}
	c.a.JmpMem(regCtx, abi.OffGoSite)
}

// elemBarrierRoutine saves live allocatable registers, calls ctx.ElemBarrier
// (non-collecting StickyImmix element/card barrier: ctx in DI, store Ref in
// AX, element index in CX, return address in R11), restores registers, and
// returns to ctx.GoSite.
func (c *compiler) elemBarrierRoutine() {
	c.a.Store(regCtx, abi.OffRegs+int32(regLocals)*8, regLocals)
	c.a.Store(regCtx, abi.OffRegs+int32(regStack)*8, regStack)
	for _, r := range c.usedRegs(c.gprs, false) {
		c.a.Store(c.lvr(), c.lvo(abi.OffRegs+int32(r)*8), amd64.Reg(r))
	}
	for _, r := range c.usedRegs(c.fprs, true) {
		c.a.StoreSD(c.lvr(), c.lvo(abi.OffXRegs+int32(r)*8), amd64.XReg(r))
	}
	// Preserve scratch XMM registers (callers may stash Refs in xScratch0..xScratch2 across barriers).
	for _, r := range []amd64.XReg{xScratch0, xScratch1, xScratch2} {
		c.a.StoreSD(regCtx, abi.OffXRegs+int32(r)*8, r)
	}
	back := c.a.NewLabel()
	c.a.LeaLabel(scratchB, back)
	c.a.Load(regLocals, regCtx, abi.OffElemBarrier)
	c.a.JmpReg(regLocals)
	c.a.Bind(back)
	c.a.Load(regLocals, regCtx, abi.OffRegs+int32(regLocals)*8)
	c.a.Load(regStack, regCtx, abi.OffRegs+int32(regStack)*8)
	for _, r := range c.usedRegs(c.gprs, false) {
		c.a.Load(amd64.Reg(r), c.lvr(), c.lvo(abi.OffRegs+int32(r)*8))
	}
	for _, r := range c.usedRegs(c.fprs, true) {
		c.a.LoadSD(amd64.XReg(r), c.lvr(), c.lvo(abi.OffXRegs+int32(r)*8))
	}
	for _, r := range []amd64.XReg{xScratch0, xScratch1, xScratch2} {
		c.a.LoadSD(r, regCtx, abi.OffXRegs+int32(r)*8)
	}
	c.a.JmpMem(regCtx, abi.OffGoSite)
}

// heapObjBarrier runs the StickyImmix object barrier after storing valReg into
// ownerRef (an engine-heap object Ref). Clobbers scratchA, scratchB, scratchC.
func (c *compiler) heapObjBarrier(ownerRef, valReg amd64.Reg) {
	done := c.a.NewLabel()
	tmp := scratchB
	if ownerRef == scratchB {
		tmp = scratchA
	}
	if tmp != valReg {
		c.a.MovRR(tmp, valReg)
	}
	c.a.ShiftImm(amd64.Shr, tmp, 48, true)
	c.a.OpImm(amd64.Cmp, tmp, int32(c.enc.HeapRefPrefix), false)
	c.a.Jcc(amd64.CondNE, done)
	if ownerRef != scratchC {
		c.a.MovRR(scratchC, ownerRef)
	}
	c.refToPtr(scratchA, scratchC)
	c.a.TestMem8(scratchA, c.enc.HeaderFlags, c.enc.FlagLogged)
	c.a.Jcc(amd64.CondNE, done)
	c.heapRememberObj()
	c.a.Bind(done)
}

// heapPropBarrierNoTag runs the StickyImmix property barrier after storing a
// value already known to carry HeapRefPrefix into property slot slotIdx (or
// idxReg if slotIdx < 0) of ownerRef. Clobbers scratchA, scratchB, scratchC,
// xScratch0, and (when slotIdx < 0) xScratch1.
func (c *compiler) heapPropBarrierNoTag(ownerRef amd64.Reg, slotIdx int32, idxReg amd64.Reg) {
	done, objCheck := c.a.NewLabel(), c.a.NewLabel()
	c.a.MovQToX(xScratch0, ownerRef)
	if slotIdx < 0 {
		c.a.MovQToX(xScratch1, idxReg)
	}
	c.refToPtr(scratchA, ownerRef)
	c.a.LoadU8(scratchB, scratchA, c.enc.ObjValn)
	c.a.OpImm(amd64.Cmp, scratchB, 255, false)
	c.a.Jcc(amd64.CondNE, objCheck)
	c.a.LoadU32(scratchB, scratchA, c.enc.ObjVals)
	c.a.Op(amd64.Test, scratchB, scratchB, false)
	c.a.Jcc(amd64.CondE, objCheck)
	// Out-of-line PropStore: storeRef = oh.Vals - ValueArrayHdrSize/8.
	c.a.OpImm(amd64.Sub, scratchB, c.enc.ValueArrayHdrSize/8, true)
	c.refToPtr(scratchC, scratchB)
	c.a.LoadU8(scratchC, scratchC, c.enc.HeaderFlags)
	c.a.TestImm(scratchC, int32(c.enc.FlagCarded), false)
	c.a.Jcc(amd64.CondE, objCheck)
	// Carded PropStore: skip only if ColorYoung (ColorMask == 0).
	c.a.TestImm(scratchC, 3, false)
	c.a.Jcc(amd64.CondE, done)
	c.a.MovRR(scratchA, scratchB)
	if slotIdx >= 0 {
		c.movImm(scratchC, uint64(slotIdx))
	} else {
		c.a.MovQFromX(scratchC, xScratch1)
	}
	c.heapElemBarrierCall()
	c.a.Jmp(done)
	c.a.Bind(objCheck)
	c.a.TestMem8(scratchA, c.enc.HeaderFlags, c.enc.FlagLogged)
	c.a.Jcc(amd64.CondNE, done)
	c.a.MovQFromX(scratchC, xScratch0)
	c.heapRememberObj()
	c.a.Bind(done)
}

// heapPropBarrier runs the StickyImmix property barrier after storing valReg
// into property slot slotIdx (or idxReg if slotIdx < 0) of ownerRef. Matches
// heap.Heap.ObjPropBarrier (carded PropStore -> ElementBarrier; inline or
// uncarded PropStore -> RememberOwner). Clobbers scratchA, scratchB, scratchC,
// xScratch0, xScratch1.
func (c *compiler) heapPropBarrier(ownerRef, valReg amd64.Reg, slotIdx int32, idxReg amd64.Reg) {
	done := c.a.NewLabel()
	inUse := func(r amd64.Reg) bool {
		return r == ownerRef || (slotIdx < 0 && r == idxReg)
	}
	var tmp amd64.Reg
	switch {
	case !inUse(scratchB):
		tmp = scratchB
	case !inUse(scratchC):
		tmp = scratchC
	case !inUse(scratchA):
		tmp = scratchA
	default:
		panic("mir: heapPropBarrier scratch conflict")
	}
	if tmp != valReg {
		c.a.MovRR(tmp, valReg)
	}
	c.a.ShiftImm(amd64.Shr, tmp, 48, true)
	c.a.OpImm(amd64.Cmp, tmp, int32(c.enc.HeapRefPrefix), false)
	c.a.Jcc(amd64.CondNE, done)
	c.heapPropBarrierNoTag(ownerRef, slotIdx, idxReg)
	c.a.Bind(done)
}

// heapElemBarrierNoTag runs the StickyImmix element barrier after storing a
// value already known to carry HeapRefPrefix into slot idxReg of storeRef.
// Clobbers scratchA, scratchB, scratchC.
func (c *compiler) heapElemBarrierNoTag(storeRef, idxReg amd64.Reg) {
	done, uncarded := c.a.NewLabel(), c.a.NewLabel()
	if storeRef == scratchC && idxReg == scratchA {
		c.a.MovRR(scratchB, scratchA)
		c.a.MovRR(scratchA, scratchC)
		c.a.MovRR(scratchC, scratchB)
	} else if storeRef == scratchC {
		c.a.MovRR(scratchA, scratchC)
		if idxReg != scratchC {
			c.a.MovRR(scratchC, idxReg)
		}
	} else {
		if idxReg != scratchC {
			c.a.MovRR(scratchC, idxReg)
		}
		if storeRef != scratchA {
			c.a.MovRR(scratchA, storeRef)
		}
	}
	c.refToPtr(scratchB, scratchA)
	c.a.LoadU8(scratchB, scratchB, c.enc.HeaderFlags)
	c.a.TestImm(scratchB, int32(c.enc.FlagCarded), false)
	c.a.Jcc(amd64.CondE, uncarded)
	// Carded: skip only if young (ColorMask == 0).
	c.a.TestImm(scratchB, 3, false)
	c.a.Jcc(amd64.CondE, done)
	c.heapElemBarrierCall()
	c.a.Jmp(done)
	c.a.Bind(uncarded)
	c.a.TestImm(scratchB, int32(c.enc.FlagLogged), false)
	c.a.Jcc(amd64.CondNE, done)
	c.a.MovRR(scratchC, scratchA)
	c.heapRememberObj()
	c.a.Bind(done)
}

// heapElemBarrier runs the StickyImmix element barrier after storing valReg
// into slot idxReg of ValueArray storeRef. Matches heap.Heap.ElementBarrier:
// checks FlagCarded BEFORE FlagLogged so a second write to another card of an
// old carded store always marks its card. Clobbers scratchA, scratchB, scratchC.
func (c *compiler) heapElemBarrier(storeRef, idxReg, valReg amd64.Reg) {
	done := c.a.NewLabel()
	var tmp amd64.Reg
	switch {
	case storeRef != scratchB && idxReg != scratchB:
		tmp = scratchB
	case storeRef != scratchA && idxReg != scratchA:
		tmp = scratchA
	default:
		tmp = scratchC
	}
	if tmp != valReg {
		c.a.MovRR(tmp, valReg)
	}
	c.a.ShiftImm(amd64.Shr, tmp, 48, true)
	c.a.OpImm(amd64.Cmp, tmp, int32(c.enc.HeapRefPrefix), false)
	c.a.Jcc(amd64.CondNE, done)
	c.heapElemBarrierNoTag(storeRef, idxReg)
	c.a.Bind(done)
}

// heapElemRangeBarrierConst runs the StickyImmix range element barrier for a
// bulk write to slots [0, n) of ValueArray storeRef. Matches
// heap.Heap.StoreElemRange. Clobbers scratchA, scratchB, scratchC, and
// (when carded and n > CardSlots) xScratch0.
func (c *compiler) heapElemRangeBarrierConst(storeRef amd64.Reg, n int) {
	if n <= 0 {
		return
	}
	if storeRef != scratchA {
		c.a.MovRR(scratchA, storeRef)
	}
	done, uncarded := c.a.NewLabel(), c.a.NewLabel()
	c.refToPtr(scratchB, scratchA)
	c.a.LoadU8(scratchB, scratchB, c.enc.HeaderFlags)
	c.a.TestImm(scratchB, int32(c.enc.FlagCarded), false)
	c.a.Jcc(amd64.CondE, uncarded)
	// Carded: skip only if young (ColorMask == 0).
	c.a.TestImm(scratchB, 3, false)
	c.a.Jcc(amd64.CondE, done)
	cardSlots := 1 << c.enc.CardShift
	if n <= cardSlots {
		c.a.Op(amd64.Xor, scratchC, scratchC, false)
		c.heapElemBarrierCall()
	} else {
		c.a.MovQToX(xScratch0, scratchA)
		for i := 0; i < n; i += cardSlots {
			if i > 0 {
				c.a.MovQFromX(scratchA, xScratch0)
			}
			c.movImm(scratchC, uint64(i))
			c.heapElemBarrierCall()
		}
	}
	c.a.Jmp(done)
	c.a.Bind(uncarded)
	c.a.TestImm(scratchB, int32(c.enc.FlagLogged), false)
	c.a.Jcc(amd64.CondNE, done)
	c.a.MovRR(scratchC, scratchA)
	c.heapRememberObj()
	c.a.Bind(done)
}

// heapElemRangeBarrier runs the StickyImmix range element barrier for a bulk
// write to slots [start, end) (end > start) of ValueArray storeRef, reading
// start from regCtx+startOff (or 0 if startOff < 0) and end from regCtx+endOff
// only on the rare old-carded path. Clobbers scratchA, scratchB, scratchC, and
// (on the old-carded path) xScratch0..xScratch2.
func (c *compiler) heapElemRangeBarrier(storeRef amd64.Reg, startOff, endOff int32) {
	if storeRef != scratchA {
		c.a.MovRR(scratchA, storeRef)
	}
	done, uncarded := c.a.NewLabel(), c.a.NewLabel()
	c.refToPtr(scratchB, scratchA)
	c.a.LoadU8(scratchB, scratchB, c.enc.HeaderFlags)
	c.a.TestImm(scratchB, int32(c.enc.FlagCarded), false)
	c.a.Jcc(amd64.CondE, uncarded)
	// Carded: skip only if young (ColorMask == 0).
	c.a.TestImm(scratchB, 3, false)
	c.a.Jcc(amd64.CondE, done)
	cardSlots := int32(1) << c.enc.CardShift
	c.a.MovQToX(xScratch0, scratchA)
	if startOff < 0 {
		c.a.Op(amd64.Xor, scratchC, scratchC, false)
	} else {
		c.a.Load(scratchC, regCtx, startOff)
		c.a.OpImm(amd64.And, scratchC, ^(cardSlots - 1), true)
	}
	c.a.Load(scratchB, regCtx, endOff)
	c.a.MovQToX(xScratch2, scratchB)
	cardLoop := c.a.NewLabel()
	c.a.Bind(cardLoop)
	c.a.MovQToX(xScratch1, scratchC)
	c.heapElemBarrierCall()
	c.a.MovQFromX(scratchC, xScratch1)
	c.a.OpImm(amd64.Add, scratchC, cardSlots, true)
	c.a.MovQFromX(scratchB, xScratch2)
	c.a.Op(amd64.Cmp, scratchC, scratchB, true)
	c.a.Jcc(amd64.CondAE, done)
	c.a.MovQFromX(scratchA, xScratch0)
	c.a.Jmp(cardLoop)
	c.a.Bind(uncarded)
	c.a.TestImm(scratchB, int32(c.enc.FlagLogged), false)
	c.a.Jcc(amd64.CondNE, done)
	c.a.MovRR(scratchC, scratchA)
	c.heapRememberObj()
	c.a.Bind(done)
}

// heapBigUnbox unboxes a tagged EngineHeap BigInt in int64 range into v:
// fast path for 50-bit signed ShortBigInt, cold path for 1-limb HeapBigInt
// in [-2^63, 2^63-1].
func (c *compiler) heapBigUnbox(v *ssa.Value, guard guardTo) {
	x := v.Args[0]
	heapLbl, done := c.a.NewLabel(), c.a.NewLabel()
	w := c.gpr(x, scratchA)
	c.cmpWord(w, c.enc.ShortBigBase)
	c.a.Jcc(amd64.CondB, heapLbl)
	// 50-bit signed two's complement: sign-extend bit 49.
	if w != scratchA {
		c.a.MovRR(scratchA, w)
	}
	c.a.ShiftImm(amd64.Shl, scratchA, 14, true)
	c.a.ShiftImm(amd64.Sar, scratchA, 14, true)
	c.a.Bind(done)
	c.setG(v, scratchA)
	c.cold = append(c.cold, func() {
		c.a.Bind(heapLbl)
		w := c.gpr(x, scratchA)
		c.heapCmpTag(w, scratchB, c.enc.TagHeapBigInt)
		guard.jump(amd64.CondNE)
		c.refToPtr(scratchB, w)
		// Must have exactly 1 limb to fit in int64.
		c.a.LoadU32(scratchC, scratchB, c.enc.HeaderAux32)
		c.a.OpImm(amd64.Cmp, scratchC, 1, false)
		guard.jump(amd64.CondNE)
		c.a.Load(scratchA, scratchB, c.enc.BigDigits)
		neg := c.a.NewLabel()
		c.a.TestMem8(scratchB, c.enc.HeaderAux16, 1)
		c.a.Jcc(amd64.CondNE, neg)
		// Positive: magnitude must be <= MaxInt64 (top bit clear).
		c.a.Op(amd64.Test, scratchA, scratchA, true)
		guard.jump(amd64.CondS)
		c.a.Jmp(done)
		c.a.Bind(neg)
		// Negative: magnitude must be <= 2^63 (so -mag fits in int64).
		c.cmpWord(scratchA, 1<<63)
		guard.jump(amd64.CondA)
		c.a.Op(amd64.Xor, scratchC, scratchC, false)
		c.a.Op(amd64.Sub, scratchC, scratchA, true)
		c.a.MovRR(scratchA, scratchC)
		c.a.Jmp(done)
	})
}

// heapBigUnboxU64 unboxes a tagged EngineHeap BigInt in [0, 2^64-1] into v.
func (c *compiler) heapBigUnboxU64(v *ssa.Value, guard guardTo) {
	x := v.Args[0]
	heapLbl, done := c.a.NewLabel(), c.a.NewLabel()
	w := c.gpr(x, scratchA)
	c.cmpWord(w, c.enc.ShortBigBase)
	c.a.Jcc(amd64.CondB, heapLbl)
	if w != scratchA {
		c.a.MovRR(scratchA, w)
	}
	c.a.ShiftImm(amd64.Shl, scratchA, 14, true)
	c.a.ShiftImm(amd64.Sar, scratchA, 14, true)
	c.a.Op(amd64.Test, scratchA, scratchA, true)
	guard.jump(amd64.CondS)
	c.a.Bind(done)
	c.setG(v, scratchA)
	c.cold = append(c.cold, func() {
		c.a.Bind(heapLbl)
		w := c.gpr(x, scratchA)
		c.heapCmpTag(w, scratchB, c.enc.TagHeapBigInt)
		guard.jump(amd64.CondNE)
		c.refToPtr(scratchB, w)
		c.a.TestMem8(scratchB, c.enc.HeaderAux16, 1)
		guard.jump(amd64.CondNE)
		c.a.LoadU32(scratchC, scratchB, c.enc.HeaderAux32)
		c.a.OpImm(amd64.Cmp, scratchC, 1, false)
		guard.jump(amd64.CondNE)
		c.a.Load(scratchA, scratchB, c.enc.BigDigits)
		c.a.Jmp(done)
	})
}

// heapBigLow extracts the low 64 bits of any EngineHeap BigInt's two's
// complement into v, guarding that x is a BigInt.
func (c *compiler) heapBigLow(v *ssa.Value, guard guardTo) {
	x := v.Args[0]
	heapLbl, done := c.a.NewLabel(), c.a.NewLabel()
	w := c.gpr(x, scratchA)
	c.cmpWord(w, c.enc.ShortBigBase)
	c.a.Jcc(amd64.CondB, heapLbl)
	if w != scratchA {
		c.a.MovRR(scratchA, w)
	}
	c.a.ShiftImm(amd64.Shl, scratchA, 14, true)
	c.a.ShiftImm(amd64.Sar, scratchA, 14, true)
	c.a.Bind(done)
	c.setG(v, scratchA)
	c.cold = append(c.cold, func() {
		c.a.Bind(heapLbl)
		w := c.gpr(x, scratchA)
		c.heapCmpTag(w, scratchB, c.enc.TagHeapBigInt)
		guard.jump(amd64.CondNE)
		c.refToPtr(scratchB, w)
		c.a.Load(scratchA, scratchB, c.enc.BigDigits)
		c.a.TestMem8(scratchB, c.enc.HeaderAux16, 1)
		c.a.Jcc(amd64.CondE, done)
		c.a.Op(amd64.Xor, scratchC, scratchC, false)
		c.a.Op(amd64.Sub, scratchC, scratchA, true)
		c.a.MovRR(scratchA, scratchC)
		c.a.Jmp(done)
	})
}

// heapBigBox boxes an unboxed Int64 or Uint64 BigInt into its EngineHeap Value,
// writing it to keep cell v.Index and setting v's register. Fits 50-bit signed
// values inline with zero allocation; overflows into a 1-limb HeapBigInt via
// GoBigBox.
func (c *compiler) heapBigBox(v *ssa.Value) {
	c.heapBigBoxAt(v, false, true)
}

// heapBigBoxAt is heapBigBox; when inline is true, emits the overflow slow path
// inline (used by bigRebox during exits laid out after cold code). When setLoc
// is true, stores the boxed value into v's allocated location.
func (c *compiler) heapBigBoxAt(v *ssa.Value, inline, setLoc bool) {
	x := v.Args[0]
	at := c.keepDisp(v.Index)
	slow, done := c.a.NewLabel(), c.a.NewLabel()
	r := c.gpr(x, scratchA)
	if x.Type == ssa.Uint64 {
		c.a.MovRR(scratchB, r)
		c.a.ShiftImm(amd64.Shr, scratchB, 49, true)
		c.a.Op(amd64.Test, scratchB, scratchB, true)
		c.a.Jcc(amd64.CondNE, slow)
		if r != scratchA {
			c.a.MovRR(scratchA, r)
		}
		c.movImm(scratchB, c.enc.ShortBigBase)
		c.a.Op(amd64.Or, scratchA, scratchB, true)
	} else {
		c.a.MovRR(scratchB, r)
		c.a.ShiftImm(amd64.Shl, scratchB, 14, true)
		c.a.ShiftImm(amd64.Sar, scratchB, 14, true)
		c.a.Op(amd64.Cmp, scratchB, r, true)
		c.a.Jcc(amd64.CondNE, slow)
		if r != scratchA {
			c.a.MovRR(scratchA, r)
		}
		c.a.ShiftImm(amd64.Shl, scratchA, 14, true)
		c.a.ShiftImm(amd64.Shr, scratchA, 14, true)
		c.movImm(scratchB, c.enc.ShortBigBase)
		c.a.Op(amd64.Or, scratchA, scratchB, true)
	}
	c.a.Store(c.kvr(), at, scratchA)
	emitSlow := func() {
		c.a.Bind(slow)
		c.a.Store(regCtx, abi.OffGoArgs+goArgNum, c.gpr(x, scratchA))
		c.a.StoreImm(regCtx, abi.OffGoArgs+goArgRef, 0)
		op := uint64(ssa.GoBigBox)
		if x.Type == ssa.Uint64 {
			op |= 1 << abi.GoOpIndexShift
		}
		c.goSavingKeep(op, v.Index, nil)
		c.a.Load(scratchA, c.kvr(), at)
	}
	if inline {
		c.a.Jmp(done)
		emitSlow()
		c.a.Bind(done)
	} else {
		c.a.Bind(done)
		c.cold = append(c.cold, func() {
			emitSlow()
			c.a.Jmp(done)
		})
	}
	if setLoc {
		c.setG(v, scratchA)
	}
}

// heapAddAlong adds a property along shape transition add under EngineHeap,
// jumping to miss if the object's shape, extensibility, or prototype chain do
// not match. Where every other check passes and only property capacity is
// short, it calls Go (addRoom / ssa.GoAddProp) when the write allows it, or
// jumps to miss otherwise. Does identical work whether Go's GC marks or not
// (StickyImmix barrier only).
func (c *compiler) heapAddAlong(v *ssa.Value, add *ssa.PropertyAdd, miss amd64.Label) {
	x := v.Args[1]
	oRef := c.gpr(v.Args[0], scratchA)
	c.refToPtr(scratchA, oRef)
	c.heapShapeCmp(scratchA, add.From, scratchB, miss)
	c.a.TestMem8(scratchA, c.enc.ObjectFlags, c.enc.FlagExtensible)
	c.a.Jcc(amd64.CondE, miss)
	if !add.Define {
		var chainBuf [8]ssa.Holder
		if chain := add.ChainInto(chainBuf[:0]); len(chain) == 0 || !c.chainDep(chain[0]) {
			for _, h := range chain {
				c.movImm(scratchB, uint64(h.Object))
				c.refToPtr(scratchB, scratchB)
				c.heapShapeCmp(scratchB, h.Shape, scratchC, miss)
			}
		}
	}
	// Verify target shape has a live recordID before mutating the object.
	nextID := c.constShapeID(add.Next)
	if nextID == 0 {
		c.movImm(scratchC, uint64(add.Next))
		c.a.LoadU32(scratchC, scratchC, c.enc.ShapeRecordID)
		c.a.Op(amd64.Test, scratchC, scratchC, false)
		c.a.Jcc(amd64.CondE, miss)
		c.a.MovQToX(xScratch0, scratchC) // keep nextRecordID in xScratch0
	}
	roomCall := v.RoomCall() && v.RoomAdd(add) && c.enc.CallGo != 0
	var full, done amd64.Label
	if roomCall {
		full, done = c.a.NewLabel(), c.a.NewLabel()
		c.addCold(amd64Cold{kind: amd64ColdAddRoom, l0: full, l1: done, l2: c.stubLabel(v.State, exitKind(v.Aux)), v: v, add: add})
	} else {
		full = miss
	}
	noRef := c.heapNoRef(x)
	inside := c.insideAdd(add) && add.Slot < 255
	if inside {
		// Every object of add.From holds its properties inline (never out-of-line
		// PropStore): check InlineCap >= add.Slot (which also guarantees Vals != 0).
		c.a.LoadU8(scratchB, scratchA, c.enc.ObjInlineCap)
		c.a.OpImm(amd64.Cmp, scratchB, int32(add.Slot), false)
		c.a.Jcc(amd64.CondB, full)
		c.movImm(scratchC, uint64(add.Slot))
		c.a.Store8(scratchA, c.enc.ObjValn, scratchC)
		if nextID != 0 {
			c.movImm(scratchC, uint64(nextID))
		} else {
			c.a.MovQFromX(scratchC, xScratch0)
		}
		c.a.Store32(scratchA, c.enc.HeaderAux32, scratchC)
		var w amd64.Reg
		if remat(x) {
			c.materialize(x, scratchC)
			w = scratchC
		} else {
			w = c.gpr(x, scratchC)
		}
		c.a.Store(scratchA, c.enc.ObjectRoom+(add.Slot-1)*c.enc.ValueSize, w)
		if !noRef {
			barDone := c.a.NewLabel()
			c.a.MovRR(scratchB, w)
			c.a.ShiftImm(amd64.Shr, scratchB, 48, true)
			c.a.OpImm(amd64.Cmp, scratchB, int32(c.enc.HeapRefPrefix), false)
			c.a.Jcc(amd64.CondNE, barDone)
			c.a.TestMem8(scratchA, c.enc.HeaderFlags, c.enc.FlagLogged)
			c.a.Jcc(amd64.CondNE, barDone)
			c.ptrToRef(scratchC, scratchA)
			c.heapRememberObj()
			c.a.Bind(barDone)
		}
	} else {
		// Must have an existing backing buffer (Vals != 0); otherwise no room.
		c.a.LoadU32(scratchB, scratchA, c.enc.ObjVals)
		c.a.Op(amd64.Test, scratchB, scratchB, false)
		c.a.Jcc(amd64.CondE, full)
		// Check inline (Valn != 255) vs out-of-line PropStore (Valn == 255).
		ool, haveSlot := c.a.NewLabel(), c.a.NewLabel()
		c.a.LoadU8(scratchB, scratchA, c.enc.ObjValn)
		c.a.OpImm(amd64.Cmp, scratchB, 255, false)
		c.a.Jcc(amd64.CondE, ool)
		// Inline: Valn < InlineCap (and Valn < 254 so Valn+1 != 255).
		c.a.LoadU8(scratchC, scratchA, c.enc.ObjInlineCap)
		c.a.Op(amd64.Cmp, scratchB, scratchC, false)
		c.a.Jcc(amd64.CondAE, full)
		c.a.Lea32(scratchC, scratchB, 1)
		c.a.Store8(scratchA, c.enc.ObjValn, scratchC)
		c.a.Jmp(haveSlot)
		c.a.Bind(ool)
		c.heapObjPropsPtr(scratchB, scratchA)
		c.a.LoadU32(scratchC, scratchB, -c.enc.ValueArrayHdrSize+c.enc.VAInitLen)
		c.a.CmpMem(scratchC, scratchB, -c.enc.ValueArrayHdrSize+c.enc.VAAllocCap, false)
		c.a.Jcc(amd64.CondAE, full)
		c.a.Lea32(scratchC, scratchC, 1)
		c.a.Store32(scratchB, -c.enc.ValueArrayHdrSize+c.enc.VAInitLen, scratchC)
		c.a.Lea32(scratchB, scratchC, -1) // scratchB = oldLen (slot index)
		c.a.Bind(haveSlot)
		// Commit new shape recordID and store the new property value.
		if nextID != 0 {
			c.movImm(scratchC, uint64(nextID))
		} else {
			c.a.MovQFromX(scratchC, xScratch0)
		}
		c.a.Store32(scratchA, c.enc.HeaderAux32, scratchC)
		if !noRef {
			c.a.MovQToX(xScratch1, scratchB) // keep oldLen (slot index) in xScratch1
		}
		c.heapObjPropsPtr(scratchC, scratchA)
		c.a.LeaIdx(scratchA, scratchC, scratchB, 8, 0)
		var w amd64.Reg
		if remat(x) {
			c.materialize(x, scratchC)
			w = scratchC
		} else {
			w = c.gpr(x, scratchC)
		}
		c.a.Store(scratchA, 0, w)
		if !noRef {
			c.a.MovQFromX(scratchB, xScratch1)
			oRef = c.gpr(v.Args[0], scratchA)
			c.heapPropBarrier(oRef, w, -1, scratchB)
		}
	}
	if roomCall {
		c.a.Bind(done)
	}
}

// addRoom is the cold path of heapAddAlong where the object has no room left
// for the addition: it calls Go (ssa.GoAddProp) to grow the property storage
// and add along add.Next, or leaves at stub if Go refuses.
func (c *compiler) addRoom(v *ssa.Value, add *ssa.PropertyAdd, stub amd64.Label) {
	recv := v.Args[0]
	if recv.Op == ssa.OpObjectOf {
		recv = recv.Args[0]
	}
	st, written := c.goState(uint64(ssa.GoAddProp)|uint64(v.Key)<<abi.GoOpIndexShift, 0, v, []*ssa.Value{recv, v.Args[1], v.Args[1]})
	st.Args[2], written[2] = abi.GoCallArg{Kind: abi.GoArgConst, Word: uint64(add.Next)}, false
	if recv.Type == ssa.Ptr {
		// Raw 32-bit Ref in v.Args[0]: write directly into GoArgs[0].Ref so
		// ExpandGoCall does not write an untagged Ref into GoArgs[0].Num.
		st.Args[0], written[0] = abi.GoCallArg{}, true
	}
	if written[1] {
		x := v.Args[1]
		var w amd64.Reg
		if remat(x) {
			c.materialize(x, scratchA)
			w = scratchA
		} else {
			w = c.gpr(x, scratchA)
		}
		c.a.Store(regCtx, abi.OffGoArgs+goArgSize+goArgNum, w)
		c.a.StoreImm(regCtx, abi.OffGoArgs+goArgSize+goArgRef, 0)
	}
	if written[0] {
		c.a.StoreImm(regCtx, abi.OffGoArgs+goArgNum, 0)
		c.a.Store(regCtx, abi.OffGoArgs+goArgRef, c.gpr(v.Args[0], scratchC))
	}
	c.goCalling(st, &stub)
}

// heapPropStore stores a single 8-byte Value into a property, global binding,
// or upvalue cell under EngineHeap and runs the StickyImmix write barrier.
func (c *compiler) heapPropStore(v *ssa.Value, guard guardTo) {
	var miss amd64.Label
	if v.Type == ssa.Bool {
		miss = c.a.NewLabel()
		if o := v.Args[0]; o.Op == ssa.OpObjectOf && o.Index == ssa.ObjectOfTry {
			r := c.gpr(o, scratchB)
			c.a.Op(amd64.Test, r, r, true)
			c.a.Jcc(amd64.CondE, miss)
		}
	}
	x := v.Args[1]
	hasAdd := v.Add() != nil || len(v.Adds()) != 0
	added := c.a.NewLabel()
	if hasAdd {
		if add := v.Add(); add != nil {
			next := c.a.NewLabel()
			c.heapAddAlong(v, add, next)
			c.a.Jmp(added)
			c.a.Bind(next)
		}
		for _, add := range v.Adds() {
			next := c.a.NewLabel()
			c.heapAddAlong(v, add, next)
			c.a.Jmp(added)
			c.a.Bind(next)
		}
		if v.Add() != nil && v.Add().Define {
			c.a.Jmp(c.stubLabel(v.State, exitKind(v.Aux)))
			c.a.Bind(added)
			return
		}
	}
	loadVal := func() amd64.Reg {
		if remat(x) {
			c.materialize(x, scratchC)
			return scratchC
		}
		return c.gpr(x, scratchC)
	}
	noRef := c.heapNoRef(x)
	switch {
	case v.Upvalue:
		if r := c.gpr(v.Args[0], scratchA); r != scratchA {
			c.a.MovRR(scratchA, r)
		}
		w := loadVal()
		c.a.Store(scratchA, 0, w)
		if !noRef {
			// If writing a heap Ref to a closed upvalue cell (slot outside heapStack),
			// run the StickyImmix object barrier on the enclosing CellHeader.
			done, barrier := c.a.NewLabel(), c.a.NewLabel()
			c.a.MovRR(scratchB, w)
			c.a.ShiftImm(amd64.Shr, scratchB, 48, true)
			c.a.OpImm(amd64.Cmp, scratchB, int32(c.enc.HeapRefPrefix), false)
			c.a.Jcc(amd64.CondNE, done)
			c.a.Load(scratchB, regCtx, abi.OffStackBase)
			c.a.Op(amd64.Cmp, scratchA, scratchB, true)
			c.a.Jcc(amd64.CondB, barrier)
			c.a.Load(scratchC, regCtx, abi.OffStackEnd)
			c.a.LeaIdx(scratchB, scratchB, scratchC, 8, 0)
			c.a.Op(amd64.Cmp, scratchA, scratchB, true)
			c.a.Jcc(amd64.CondB, done)
			c.a.Bind(barrier)
			c.a.OpImm(amd64.Sub, scratchA, c.enc.CellValue, true)
			c.a.TestMem8(scratchA, c.enc.HeaderFlags, c.enc.FlagLogged)
			c.a.Jcc(amd64.CondNE, done)
			c.ptrToRef(scratchC, scratchA)
			c.heapRememberObj()
			c.a.Bind(done)
		}
	case v.Global:
		if r := c.gpr(v.Args[0], scratchA); r != scratchA {
			c.a.MovRR(scratchA, r)
		}
		cell := v.Args[0]
		switch cell.Op {
		case ssa.OpGlobalCell:
			c.a.Load(scratchB, regCtx, abi.OffGlobal)
		case ssa.OpLexCell:
			c.a.Load(scratchB, regCtx, abi.OffGlobalLex)
		case ssa.OpBindingCell:
			c.movImm(scratchB, cell.Const.Bits)
		default:
			panic("mir: a global binding's write of no binding's cell")
		}
		if !noRef {
			c.a.MovQToX(xScratch2, scratchB) // save ownerRef across shape/flag check
		}
		c.refToPtr(scratchB, scratchB)
		c.a.LoadU32(scratchB, scratchB, c.enc.HeaderAux32)
		noSh := c.a.NewLabel()
		c.heapShapePtr(scratchB, scratchB, scratchC, noSh)
		c.a.Load(scratchB, scratchB, c.enc.ShapeKeys)
		c.a.LoadU8(scratchB, scratchB, int32(cell.Index)*c.enc.KeySize+c.enc.PropertyFlags)
		c.a.OpImm(amd64.And, scratchB, int32(c.enc.PropNotWritable), false)
		c.a.OpImm(amd64.Cmp, scratchB, int32(c.enc.PropWritable), false)
		guard.jump(amd64.CondNE)
		w := loadVal()
		c.a.Store(scratchA, 0, w)
		if !noRef {
			c.a.MovQFromX(scratchA, xScratch2)
			c.heapPropBarrier(scratchA, w, int32(cell.Index), 0)
		}
		done := c.a.NewLabel()
		c.a.Jmp(done)
		c.a.Bind(noSh)
		c.a.Op(amd64.Xor, scratchB, scratchB, false)
		guard.jump(amd64.CondE)
		c.a.Bind(done)
	default:
		mono := v.Holders() == nil && len(v.Cases()) == 0 && v.Const.Bits != 0 && !v.Megamorphic() &&
			len(v.Args) == 2 && !c.pairedCell(v) && !c.tableCell(v)
		inside := mono && c.insideDep(uintptr(v.Const.Bits))
		var disp int32
		if v.Type == ssa.Bool {
			disp = c.property(v, guardLabel(c, miss))
		} else {
			disp = c.property(v, guard)
		}
		w := loadVal()
		if noRef {
			c.a.Store(scratchA, disp, w)
			break
		}
		if inside {
			// property() left ownerPtr in scratchA and disp = ObjectRoom + slot*8.
			c.a.Store(scratchA, disp, w)
			done := c.a.NewLabel()
			c.a.MovRR(scratchB, w)
			c.a.ShiftImm(amd64.Shr, scratchB, 48, true)
			c.a.OpImm(amd64.Cmp, scratchB, int32(c.enc.HeapRefPrefix), false)
			c.a.Jcc(amd64.CondNE, done)
			c.a.TestMem8(scratchA, c.enc.HeaderFlags, c.enc.FlagLogged)
			c.a.Jcc(amd64.CondNE, done)
			c.ptrToRef(scratchC, scratchA)
			c.heapRememberObj()
			c.a.Bind(done)
			break
		}
		if mono {
			// Known fixed slot index v.Index: no need to compute slotAddr - valsPtr.
			c.a.Store(scratchA, disp, w)
			done := c.a.NewLabel()
			c.a.MovRR(scratchB, w)
			c.a.ShiftImm(amd64.Shr, scratchB, 48, true)
			c.a.OpImm(amd64.Cmp, scratchB, int32(c.enc.HeapRefPrefix), false)
			c.a.Jcc(amd64.CondNE, done)
			oRef := c.gpr(v.Args[0], scratchA)
			c.heapPropBarrierNoTag(oRef, int32(v.Index), 0)
			c.a.Bind(done)
			break
		}
		if disp != 0 {
			c.a.Lea(scratchA, scratchA, disp)
		}
		c.a.Store(scratchA, 0, w)
		// Fast check before computing slot index: skip barrier unless HeapRef.
		done := c.a.NewLabel()
		c.a.MovRR(scratchB, w)
		c.a.ShiftImm(amd64.Shr, scratchB, 48, true)
		c.a.OpImm(amd64.Cmp, scratchB, int32(c.enc.HeapRefPrefix), false)
		c.a.Jcc(amd64.CondNE, done)
		// Compute slot index = (slotAddr - valsPtr) >> 3 for carded PropStore.
		c.a.MovQToX(xScratch0, scratchA) // save slotAddr
		oRef := c.gpr(v.Args[0], scratchA)
		if oRef != scratchA {
			c.a.MovRR(scratchA, oRef)
		}
		c.refToPtr(scratchB, scratchA)
		c.heapObjPropsPtr(scratchB, scratchB)
		c.a.MovQFromX(scratchC, xScratch0)
		c.a.Op(amd64.Sub, scratchC, scratchB, true)
		c.a.ShiftImm(amd64.Shr, scratchC, 3, true)
		c.heapPropBarrierNoTag(scratchA, -1, scratchC)
		c.a.Bind(done)
	}
	c.a.Bind(added)
	if v.Type == ssa.Bool {
		stored := c.a.NewLabel()
		c.a.Op(amd64.Xor, scratchA, scratchA, false)
		c.setG(v, scratchA)
		c.a.Bind(stored)
		c.addCold(amd64Cold{kind: amd64ColdPropMissBool, l0: miss, l1: stored, v: v})
	}
}
