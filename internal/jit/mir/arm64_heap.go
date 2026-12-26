package mir

import (
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/asm/arm64"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// Engine-heap (8-byte NaN-boxed Value, 32-bit compressed Ref, StickyImmix
// barriers) code generation helpers for arm64.

const (
	goArgSize = int32(unsafe.Sizeof(abi.GoArg{}))
	goArgNum  = int32(unsafe.Offsetof(abi.GoArg{}.Num))
	goArgRef  = int32(unsafe.Offsetof(abi.GoArg{}.Ref))
)

// refToPtr turns a 32-bit compressed engine-heap Ref in ref (ignoring any
// upper tag bits) into its 64-bit cage address in dst using the pinned
// a64Cage register in a single ADD (extended register, UXTW #3) instruction.
func (c *a64Compiler) refToPtr(dst, ref arm64.Reg) {
	c.a.AddUxtw(dst, a64Cage, ref, 3)
}

// ptrToRef turns a 64-bit cage address in ptr into its zero-extended 32-bit
// compressed Ref in dst using the pinned a64Cage register.
func (c *a64Compiler) ptrToRef(dst, ptr arm64.Reg) {
	c.a.Op(arm64.Sub, dst, ptr, a64Cage, true)
	c.a.ShiftImm(arm64.Lsr, dst, dst, 3, true)
}

// storeGoArgPtr stores a Go pointer r into ctx.GoArgs[idx].Ref.
func (c *a64Compiler) storeGoArgPtr(idx int32, r arm64.Reg) {
	c.a.Store(a64Ctx, abi.OffGoArgs+idx*goArgSize+goArgRef, r)
}

// storeGoArgObj stores an engine-heap Object Ref boxed as a TagObject Value
// in GoArgs[idx].Num so it is traced as a GC root.
func (c *a64Compiler) storeGoArgObj(idx int32, objRef, tmp arm64.Reg) {
	c.a.AndImm(tmp, objRef, 0xFFFFFFFF, true)
	c.movImm(arm64.X27, c.enc.TagObject)
	c.a.Op(arm64.Orr, tmp, tmp, arm64.X27, true)
	c.a.Store(a64Ctx, abi.OffGoArgs+idx*goArgSize+goArgNum, tmp)
	c.a.Store(a64Ctx, abi.OffGoArgs+idx*goArgSize+goArgRef, arm64.ZR)
}

// storeGoArgStr stores an engine-heap String Ref boxed as a TagString Value
// in GoArgs[idx].Num so it is traced as a GC root.
func (c *a64Compiler) storeGoArgStr(idx int32, strRef, tmp arm64.Reg) {
	c.a.AndImm(tmp, strRef, 0xFFFFFFFF, true)
	c.movImm(arm64.X27, c.enc.TagString)
	c.a.Op(arm64.Orr, tmp, tmp, arm64.X27, true)
	c.a.Store(a64Ctx, abi.OffGoArgs+idx*goArgSize+goArgNum, tmp)
	c.a.Store(a64Ctx, abi.OffGoArgs+idx*goArgSize+goArgRef, arm64.ZR)
}

// loadGoArgObj loads the engine-heap Object Ref from ctx.GoArgs[idx].Num into
// dst.
func (c *a64Compiler) loadGoArgObj(dst arm64.Reg, idx int32) {
	c.a.Load(dst, a64Ctx, abi.OffGoArgs+idx*goArgSize+goArgNum)
	c.a.AndImm(dst, dst, 0xFFFFFFFF, true)
}

// heapCmpTag compares the upper 32 bits of val against tag>>32, setting NZCV.
func (c *a64Compiler) heapCmpTag(val, tmp arm64.Reg, tag uint64) {
	c.a.ShiftImm(arm64.Lsr, tmp, val, 32, true)
	c.a.MovImm(arm64.X27, tag>>32)
	c.a.Cmp(tmp, arm64.X27, true)
}

// heapExtractRef verifies val carries the 32-bit tag and a nonzero Ref,
// leaving the zero-extended 32-bit Ref in dst, or jumps to fail.
func (c *a64Compiler) heapExtractRef(dst, val, tmp arm64.Reg, tag uint64, fail arm64.Label) {
	c.heapCmpTag(val, tmp, tag)
	c.a.BCond(arm64.NE, fail)
	c.a.AndImm(dst, val, 0xFFFFFFFF, true)
	c.a.Cbz(dst, fail, true)
}

// heapShapeCmp compares objPtr's shape recordID against shapePtr.recordID,
// jumping to miss if they differ or if the shape has been swept (recordID==0).
func (c *a64Compiler) heapShapeCmp(objPtr arm64.Reg, shapePtr uintptr, tmp1, tmp2 arm64.Reg, miss arm64.Label) {
	c.a.LoadU32(tmp1, objPtr, c.enc.HeaderAux32)
	if id := c.constShapeID(shapePtr); id != 0 {
		c.a.CmpImm(tmp1, int64(id), false)
		c.a.BCond(arm64.NE, miss)
		return
	}
	c.movImm(tmp2, uint64(shapePtr))
	c.a.LoadU32(tmp2, tmp2, c.enc.ShapeRecordID)
	c.a.Cbz(tmp2, miss, false)
	c.a.Cmp(tmp1, tmp2, false)
	c.a.BCond(arm64.NE, miss)
}

// heapShapePtr resolves a uint32 shape recordID in idReg into its *shape Go
// pointer in dst via ctx.ShapeTable, jumping to nilLbl if idReg==0 or entry==nil.
func (c *a64Compiler) heapShapePtr(dst, idReg, tmp arm64.Reg, nilLbl arm64.Label) {
	c.a.Cbz(idReg, nilLbl, false)
	c.a.Load(tmp, a64Ctx, abi.OffShapeTable)
	c.a.Load(tmp, tmp, 0)
	c.a.AndImm(arm64.X27, idReg, 0xFFFFFFFF, true)
	c.a.AddLsl(tmp, tmp, arm64.X27, 3)
	c.a.Load(dst, tmp, 0)
	c.a.Cbz(dst, nilLbl, true)
}

// heapObjPropsPtr loads the address of slot 0 of objPtr's properties into dst.
// Caller must ensure oh.Vals != 0.
func (c *a64Compiler) heapObjPropsPtr(dst, objPtr arm64.Reg) {
	c.a.LoadU32(dst, objPtr, c.enc.ObjVals)
	c.refToPtr(dst, dst)
}

// heapObjPropsLen loads objPtr's property count into dst (handling both inline
// Valn != 255 and out-of-line PropStore Valn == 255).
func (c *a64Compiler) heapObjPropsLen(dst, objPtr, tmp arm64.Reg) {
	zero, inline, done := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	c.a.LoadU32(tmp, objPtr, c.enc.ObjVals)
	c.a.Cbz(tmp, zero, false)
	c.a.LoadU8(dst, objPtr, c.enc.ObjValn)
	c.a.CmpImm(dst, 255, false)
	c.a.BCond(arm64.NE, inline)
	c.refToPtr(tmp, tmp)
	c.a.LoadU32(dst, tmp, -c.enc.ValueArrayHdrSize+c.enc.VAInitLen)
	c.a.B(done)
	c.a.Bind(zero)
	c.a.MovRR(dst, arm64.ZR)
	c.a.Bind(inline)
	c.a.Bind(done)
}

// heapObjPropsCap loads objPtr's property capacity into dst.
func (c *a64Compiler) heapObjPropsCap(dst, objPtr, tmp arm64.Reg) {
	zero, inline, done := c.a.NewLabel(), c.a.NewLabel(), c.a.NewLabel()
	c.a.LoadU32(tmp, objPtr, c.enc.ObjVals)
	c.a.Cbz(tmp, zero, false)
	c.a.LoadU8(dst, objPtr, c.enc.ObjValn)
	c.a.CmpImm(dst, 255, false)
	c.a.BCond(arm64.NE, inline)
	c.refToPtr(tmp, tmp)
	c.a.LoadU32(dst, tmp, -c.enc.ValueArrayHdrSize+c.enc.VAAllocCap)
	c.a.B(done)
	c.a.Bind(inline)
	c.a.LoadU8(dst, objPtr, c.enc.ObjInlineCap)
	c.a.B(done)
	c.a.Bind(zero)
	c.a.MovRR(dst, arm64.ZR)
	c.a.Bind(done)
}

// holeWord returns the array-hole sentinel word (TagHole).
func (c *a64Compiler) holeWord() uint64 { return c.enc.Hole }

// heapFuncData loads the *funcData pointer of a KindFunction object Ref in
// objRef into dst, or jumps to fail if objRef is not a Function with FuncData.
// Clobbers t and a64A (dst must be neither t nor a64A).
func (c *a64Compiler) heapFuncData(dst, objRef, t arm64.Reg, fail a64Guard) {
	c.refToPtr(dst, objRef)
	c.a.LoadU8(t, dst, c.enc.ObjectClass)
	c.a.CmpImm(t, int64(c.enc.ClassFunction), false)
	fail.jump(arm64.NE)
	c.a.LoadU8(t, dst, c.enc.ObjectFlags)
	c.a.TstImm(t, uint64(c.enc.FlagData), false)
	fail.jump(arm64.EQ)
	c.a.LoadU32(t, dst, c.enc.FuncExtern)
	zero := c.a.NewLabel()
	c.heapExternSlot(t, dst, t, a64A, zero)
	c.movImm(a64A, c.enc.FuncData)
	c.a.Cmp(t, a64A, true)
	fail.jump(arm64.NE)
	done := c.a.NewLabel()
	c.a.B(done)
	c.a.Bind(zero)
	if to, ok := fail.label(); ok {
		c.a.B(to)
	} else {
		c.a.Cmp(a64A, a64A, true)
		fail.jump(arm64.EQ)
	}
	c.a.Bind(done)
}

// heapExoticData loads the Go payload pointer of an ExoticHeader object Ref in
// objRef into dst (no type check — caller already checked ObjectClass), using
// tmp.
func (c *a64Compiler) heapExoticData(dst, objRef, tmp arm64.Reg) {
	c.refToPtr(dst, objRef)
	c.a.LoadU32(tmp, dst, c.enc.ObjectData)
	c.a.Load(dst, a64Ctx, abi.OffExternSlots)
	c.a.Load(dst, dst, 0)
	c.addExternSlotOffset(dst, tmp)
	c.a.Load(dst, dst, c.enc.ExternSlotData+8)
}

// heapFuncDataUnchecked loads *funcData from a known Function Ref in objRef
// into dst, clobbering tmp.
func (c *a64Compiler) heapFuncDataUnchecked(dst, objRef, tmp arm64.Reg) {
	c.refToPtr(dst, objRef)
	c.a.LoadU32(tmp, dst, c.enc.FuncExtern)
	c.a.Load(dst, a64Ctx, abi.OffExternSlots)
	c.a.Load(dst, dst, 0)
	c.addExternSlotOffset(dst, tmp)
	c.a.Load(dst, dst, c.enc.ExternSlotData+8)
}

// addExternSlotOffset adds externID * c.enc.ExternSlotSize (uint32 zero-extended)
// to base, clobbering X27.
func (c *a64Compiler) addExternSlotOffset(base, externID arm64.Reg) {
	c.a.AndImm(arm64.X27, externID, 0xFFFFFFFF, true)
	switch c.enc.ExternSlotSize {
	case 48:
		c.a.AddLsl(arm64.X27, arm64.X27, arm64.X27, 1)
		c.a.AddLsl(base, base, arm64.X27, 4)
	case 24:
		c.a.AddLsl(arm64.X27, arm64.X27, arm64.X27, 1)
		c.a.AddLsl(base, base, arm64.X27, 3)
	default:
		// General multiply when ExternSlotSize is not 24 or 48.
		c.a.MovImm(arm64.X27, uint64(c.enc.ExternSlotSize))
		c.a.Mul(arm64.X27, externID, arm64.X27)
		c.a.Op(arm64.Add, base, base, arm64.X27, true)
	}
}

// heapExternSlot resolves externID (uint32, > 0) in ctx.ExternSlots, loading
// its interface {typeWord, dataPtr} into dstType and dstData, or jumping to
// nilLbl if externID == 0.
func (c *a64Compiler) heapExternSlot(dstType, dstData, externID, tmp arm64.Reg, nilLbl arm64.Label) {
	c.a.Cbz(externID, nilLbl, false)
	c.a.Load(tmp, a64Ctx, abi.OffExternSlots)
	c.a.Load(tmp, tmp, 0)
	c.addExternSlotOffset(tmp, externID)
	c.a.Load(dstType, tmp, c.enc.ExternSlotData)
	c.a.Load(dstData, tmp, c.enc.ExternSlotData+8)
}

// heapLoadProtoPlain loads objRef's shape prototype Object Ref into dst (0 if
// objRef has no shape or null prototype). Clobbers tmp1, tmp2.
func (c *a64Compiler) heapLoadProtoPlain(dst, objRef, tmp1, tmp2 arm64.Reg) {
	zero, done := c.a.NewLabel(), c.a.NewLabel()
	c.refToPtr(tmp1, objRef)
	c.a.LoadU32(tmp1, tmp1, c.enc.HeaderAux32)
	c.heapShapePtr(tmp1, tmp1, tmp2, zero)
	c.a.LoadU32(dst, tmp1, c.enc.ShapeProto)
	c.a.B(done)
	c.a.Bind(zero)
	c.a.MovRR(dst, arm64.ZR)
	c.a.Bind(done)
}

// heapRememberObj invokes the shared rememberObjRoutine with owner Ref in a64C.
func (c *a64Compiler) heapRememberObj() {
	if !c.rememberObjUsed {
		c.rememberObj, c.rememberObjUsed = c.a.NewLabel(), true
	}
	back := c.a.NewLabel()
	c.a.Adr(a64B, back)
	c.a.Store(a64Ctx, abi.OffGoSite, a64B)
	c.a.B(c.rememberObj)
	c.a.Bind(back)
}

// heapElemBarrierCall invokes the shared elemBarrierRoutine with store Ref in
// a64A and element index in a64C.
func (c *a64Compiler) heapElemBarrierCall() {
	if !c.elemBarrierUsed {
		c.elemBarrier, c.elemBarrierUsed = c.a.NewLabel(), true
	}
	back := c.a.NewLabel()
	c.a.Adr(a64B, back)
	c.a.Store(a64Ctx, abi.OffGoSite, a64B)
	c.a.B(c.elemBarrier)
	c.a.Bind(back)
}

// rememberObjRoutine saves live allocatable registers, calls ctx.RememberObj
// (non-collecting StickyImmix object barrier), restores registers, and returns
// to ctx.GoSite. Does identical work whether Go's GC marks or not.
func (c *a64Compiler) rememberObjRoutine() {
	c.a.Store(a64Ctx, abi.OffRegs+int32(a64Locals)*8, a64Locals)
	c.a.Store(a64Ctx, abi.OffRegs+int32(a64Stack)*8, a64Stack)
	for _, r := range c.usedRegs(c.gprs, false) {
		c.a.Store(c.lvr(), c.lvo(abi.OffRegs+int32(r)*8), arm64.Reg(r))
	}
	for _, r := range c.usedRegs(c.fprs, true) {
		c.a.StoreF(c.lvr(), c.lvo(abi.OffXRegs+int32(r)*8), arm64.FReg(r))
	}
	// Preserve scratch FP registers (callers may stash Refs in a64F0..a64F2 across barriers).
	for _, r := range []arm64.FReg{a64F0, a64F1, a64F2} {
		c.a.StoreF(a64Ctx, abi.OffXRegs+int32(r)*8, r)
	}
	back := c.a.NewLabel()
	c.a.Adr(a64B, back)
	c.a.Load(a64Locals, a64Ctx, abi.OffRememberObj)
	c.a.Br(a64Locals)
	c.a.Bind(back)
	c.a.Load(a64Locals, a64Ctx, abi.OffRegs+int32(a64Locals)*8)
	c.a.Load(a64Stack, a64Ctx, abi.OffRegs+int32(a64Stack)*8)
	c.a.Load(a64Cage, a64Ctx, abi.OffCageBase)
	for _, r := range c.usedRegs(c.gprs, false) {
		c.a.Load(arm64.Reg(r), c.lvr(), c.lvo(abi.OffRegs+int32(r)*8))
	}
	for _, r := range c.usedRegs(c.fprs, true) {
		c.a.LoadF(arm64.FReg(r), c.lvr(), c.lvo(abi.OffXRegs+int32(r)*8))
	}
	for _, r := range []arm64.FReg{a64F0, a64F1, a64F2} {
		c.a.LoadF(r, a64Ctx, abi.OffXRegs+int32(r)*8)
	}
	c.a.Load(a64A, a64Ctx, abi.OffGoSite)
	c.a.Br(a64A)
}

// elemBarrierRoutine saves live allocatable registers, calls ctx.ElemBarrier
// (non-collecting StickyImmix element/card barrier, store Ref in a64A, idx in
// a64C), restores registers, and returns to ctx.GoSite.
func (c *a64Compiler) elemBarrierRoutine() {
	c.a.Store(a64Ctx, abi.OffRegs+int32(a64Locals)*8, a64Locals)
	c.a.Store(a64Ctx, abi.OffRegs+int32(a64Stack)*8, a64Stack)
	for _, r := range c.usedRegs(c.gprs, false) {
		c.a.Store(c.lvr(), c.lvo(abi.OffRegs+int32(r)*8), arm64.Reg(r))
	}
	for _, r := range c.usedRegs(c.fprs, true) {
		c.a.StoreF(c.lvr(), c.lvo(abi.OffXRegs+int32(r)*8), arm64.FReg(r))
	}
	// Preserve scratch FP registers (callers may stash Refs in a64F0..a64F2 across barriers).
	for _, r := range []arm64.FReg{a64F0, a64F1, a64F2} {
		c.a.StoreF(a64Ctx, abi.OffXRegs+int32(r)*8, r)
	}
	back := c.a.NewLabel()
	c.a.Adr(a64B, back)
	c.a.Load(a64Locals, a64Ctx, abi.OffElemBarrier)
	c.a.Br(a64Locals)
	c.a.Bind(back)
	c.a.Load(a64Locals, a64Ctx, abi.OffRegs+int32(a64Locals)*8)
	c.a.Load(a64Stack, a64Ctx, abi.OffRegs+int32(a64Stack)*8)
	c.a.Load(a64Cage, a64Ctx, abi.OffCageBase)
	for _, r := range c.usedRegs(c.gprs, false) {
		c.a.Load(arm64.Reg(r), c.lvr(), c.lvo(abi.OffRegs+int32(r)*8))
	}
	for _, r := range c.usedRegs(c.fprs, true) {
		c.a.LoadF(arm64.FReg(r), c.lvr(), c.lvo(abi.OffXRegs+int32(r)*8))
	}
	for _, r := range []arm64.FReg{a64F0, a64F1, a64F2} {
		c.a.LoadF(r, a64Ctx, abi.OffXRegs+int32(r)*8)
	}
	c.a.Load(a64A, a64Ctx, abi.OffGoSite)
	c.a.Br(a64A)
}

// heapObjBarrier runs the StickyImmix object barrier after storing valReg into
// ownerRef (an engine-heap object Ref). Clobbers a64A, a64B, a64C.
func (c *a64Compiler) heapObjBarrier(ownerRef, valReg arm64.Reg) {
	done := c.a.NewLabel()
	c.a.ShiftImm(arm64.Lsr, a64B, valReg, 48, true)
	c.a.CmpImm(a64B, int64(c.enc.HeapRefPrefix), true)
	c.a.BCond(arm64.NE, done)
	if ownerRef != a64C {
		c.a.MovRR(a64C, ownerRef)
	}
	c.refToPtr(a64A, a64C)
	c.a.LoadU8(a64B, a64A, c.enc.HeaderFlags)
	c.a.TstImm(a64B, uint64(c.enc.FlagLogged), false)
	c.a.BCond(arm64.NE, done)
	c.heapRememberObj()
	c.a.Bind(done)
}

// heapPropBarrierNoTag runs the StickyImmix property barrier after storing a
// value already known to carry HeapRefPrefix into property slot slotIdx (or
// idxReg if slotIdx < 0) of ownerRef. Clobbers a64A, a64B, a64C, a64D.
func (c *a64Compiler) heapPropBarrierNoTag(ownerRef arm64.Reg, slotIdx int32, idxReg arm64.Reg) {
	done, objCheck := c.a.NewLabel(), c.a.NewLabel()
	if ownerRef != a64D {
		c.a.MovRR(a64D, ownerRef)
	}
	c.refToPtr(a64A, a64D)
	c.a.LoadU8(a64B, a64A, c.enc.ObjValn)
	c.a.CmpImm(a64B, 255, false)
	c.a.BCond(arm64.NE, objCheck)
	c.a.LoadU32(a64B, a64A, c.enc.ObjVals)
	c.a.Cbz(a64B, objCheck, false)
	// Out-of-line PropStore: storeRef = oh.Vals - ValueArrayHdrSize/8.
	c.a.AddImm(a64B, a64B, -int64(c.enc.ValueArrayHdrSize/8), true)
	c.refToPtr(a64C, a64B)
	c.a.LoadU8(a64C, a64C, c.enc.HeaderFlags)
	c.a.TstImm(a64C, uint64(c.enc.FlagCarded), false)
	c.a.BCond(arm64.EQ, objCheck)
	// Carded PropStore: skip only if ColorYoung (ColorMask == 0).
	c.a.TstImm(a64C, 3, false)
	c.a.BCond(arm64.EQ, done)
	c.a.MovRR(a64A, a64B)
	if slotIdx >= 0 {
		c.movImm(a64C, uint64(slotIdx))
	} else if idxReg != a64C {
		c.a.MovRR(a64C, idxReg)
	}
	c.heapElemBarrierCall()
	c.a.B(done)
	c.a.Bind(objCheck)
	c.a.LoadU8(a64B, a64A, c.enc.HeaderFlags)
	c.a.TstImm(a64B, uint64(c.enc.FlagLogged), false)
	c.a.BCond(arm64.NE, done)
	c.a.MovRR(a64C, a64D)
	c.heapRememberObj()
	c.a.Bind(done)
}

// heapPropBarrier runs the StickyImmix property barrier after storing valReg
// into property slot slotIdx (or idxReg if slotIdx < 0) of ownerRef. Matches
// heap.Heap.ObjPropBarrier (carded PropStore -> ElementBarrier; inline or
// uncarded PropStore -> RememberOwner). Clobbers a64A, a64B, a64C, a64D.
func (c *a64Compiler) heapPropBarrier(ownerRef, valReg arm64.Reg, slotIdx int32, idxReg arm64.Reg) {
	done := c.a.NewLabel()
	c.a.ShiftImm(arm64.Lsr, a64B, valReg, 48, true)
	c.a.CmpImm(a64B, int64(c.enc.HeapRefPrefix), true)
	c.a.BCond(arm64.NE, done)
	c.heapPropBarrierNoTag(ownerRef, slotIdx, idxReg)
	c.a.Bind(done)
}

// heapElemBarrierNoTag runs the StickyImmix element barrier after storing a
// value already known to carry HeapRefPrefix into slot idxReg of storeRef.
// Clobbers a64A, a64B, a64C.
func (c *a64Compiler) heapElemBarrierNoTag(storeRef, idxReg arm64.Reg) {
	done, uncarded := c.a.NewLabel(), c.a.NewLabel()
	if storeRef != a64A {
		c.a.MovRR(a64A, storeRef)
	}
	if idxReg != a64C {
		c.a.MovRR(a64C, idxReg)
	}
	c.refToPtr(a64B, a64A)
	c.a.LoadU8(a64B, a64B, c.enc.HeaderFlags)
	c.a.TstImm(a64B, uint64(c.enc.FlagCarded), false)
	c.a.BCond(arm64.EQ, uncarded)
	// Carded: skip only if young (ColorMask == 0).
	c.a.TstImm(a64B, 3, false)
	c.a.BCond(arm64.EQ, done)
	c.heapElemBarrierCall()
	c.a.B(done)
	c.a.Bind(uncarded)
	c.a.TstImm(a64B, uint64(c.enc.FlagLogged), false)
	c.a.BCond(arm64.NE, done)
	c.a.MovRR(a64C, a64A)
	c.heapRememberObj()
	c.a.Bind(done)
}

// heapElemBarrier runs the StickyImmix element barrier after storing valReg
// into slot idxReg of ValueArray storeRef. Matches heap.Heap.ElementBarrier:
// checks FlagCarded BEFORE FlagLogged so a second write to another card of an
// old carded store always marks its card. Clobbers a64A, a64B, a64C.
func (c *a64Compiler) heapElemBarrier(storeRef, idxReg, valReg arm64.Reg) {
	done := c.a.NewLabel()
	c.a.ShiftImm(arm64.Lsr, a64B, valReg, 48, true)
	c.a.CmpImm(a64B, int64(c.enc.HeapRefPrefix), true)
	c.a.BCond(arm64.NE, done)
	c.heapElemBarrierNoTag(storeRef, idxReg)
	c.a.Bind(done)
}

// heapElemRangeBarrierConst runs the StickyImmix range element barrier for a
// bulk write to slots [0, n) of ValueArray storeRef. Matches
// heap.Heap.StoreElemRange. Clobbers a64A, a64B, a64C, and (when carded and
// n > CardSlots) a64F0.
func (c *a64Compiler) heapElemRangeBarrierConst(storeRef arm64.Reg, n int) {
	if n <= 0 {
		return
	}
	if storeRef != a64A {
		c.a.MovRR(a64A, storeRef)
	}
	done, uncarded := c.a.NewLabel(), c.a.NewLabel()
	c.refToPtr(a64B, a64A)
	c.a.LoadU8(a64B, a64B, c.enc.HeaderFlags)
	c.a.TstImm(a64B, uint64(c.enc.FlagCarded), false)
	c.a.BCond(arm64.EQ, uncarded)
	// Carded: skip only if young (ColorMask == 0).
	c.a.TstImm(a64B, 3, false)
	c.a.BCond(arm64.EQ, done)
	cardSlots := 1 << c.enc.CardShift
	if n <= cardSlots {
		c.a.MovRR(a64C, arm64.ZR)
		c.heapElemBarrierCall()
	} else {
		c.a.FMovToF(a64F0, a64A)
		for i := 0; i < n; i += cardSlots {
			if i > 0 {
				c.a.FMovFromF(a64A, a64F0)
			}
			c.movImm(a64C, uint64(i))
			c.heapElemBarrierCall()
		}
	}
	c.a.B(done)
	c.a.Bind(uncarded)
	c.a.TstImm(a64B, uint64(c.enc.FlagLogged), false)
	c.a.BCond(arm64.NE, done)
	c.a.MovRR(a64C, a64A)
	c.heapRememberObj()
	c.a.Bind(done)
}

// heapElemRangeBarrier runs the StickyImmix range element barrier for a bulk
// write to slots [start, end) (end > start) of ValueArray storeRef, reading
// start from a64Ctx+startOff (or 0 if startOff < 0) and end from a64Ctx+endOff
// only on the rare old-carded path. Clobbers a64A, a64B, a64C, and (on the
// old-carded path) a64F0..a64F2.
func (c *a64Compiler) heapElemRangeBarrier(storeRef arm64.Reg, startOff, endOff int32) {
	if storeRef != a64A {
		c.a.MovRR(a64A, storeRef)
	}
	done, uncarded := c.a.NewLabel(), c.a.NewLabel()
	c.refToPtr(a64B, a64A)
	c.a.LoadU8(a64B, a64B, c.enc.HeaderFlags)
	c.a.TstImm(a64B, uint64(c.enc.FlagCarded), false)
	c.a.BCond(arm64.EQ, uncarded)
	// Carded: skip only if young (ColorMask == 0).
	c.a.TstImm(a64B, 3, false)
	c.a.BCond(arm64.EQ, done)
	cardSlots := int64(1) << c.enc.CardShift
	c.a.FMovToF(a64F0, a64A)
	if startOff < 0 {
		c.a.MovRR(a64C, arm64.ZR)
	} else {
		c.a.Load(a64C, a64Ctx, startOff)
		c.a.AndImm(a64C, a64C, ^uint64(cardSlots-1), true)
	}
	c.a.Load(a64B, a64Ctx, endOff)
	c.a.FMovToF(a64F2, a64B)
	cardLoop := c.a.NewLabel()
	c.a.Bind(cardLoop)
	c.a.FMovToF(a64F1, a64C)
	c.heapElemBarrierCall()
	c.a.FMovFromF(a64C, a64F1)
	c.a.AddImm(a64C, a64C, cardSlots, true)
	c.a.FMovFromF(a64B, a64F2)
	c.a.Cmp(a64C, a64B, true)
	c.a.BCond(arm64.HS, done)
	c.a.FMovFromF(a64A, a64F0)
	c.a.B(cardLoop)
	c.a.Bind(uncarded)
	c.a.TstImm(a64B, uint64(c.enc.FlagLogged), false)
	c.a.BCond(arm64.NE, done)
	c.a.MovRR(a64C, a64A)
	c.heapRememberObj()
	c.a.Bind(done)
}

// heapBigUnbox unboxes a tagged EngineHeap BigInt in int64 range into v:
// fast path for 50-bit signed ShortBigInt, cold path for 1-limb HeapBigInt
// in [-2^63, 2^63-1].
func (c *a64Compiler) heapBigUnbox(v *ssa.Value, guard a64Guard) {
	x := v.Args[0]
	heapLbl, done := c.a.NewLabel(), c.a.NewLabel()
	w := c.gpr(x, a64A)
	c.movImm(a64B, c.enc.ShortBigBase)
	c.a.Cmp(w, a64B, true)
	c.a.BCond(arm64.LO, heapLbl)
	// 50-bit signed two's complement: sign-extend bit 49.
	c.a.ShiftImm(arm64.Lsl, a64A, w, 14, true)
	c.a.ShiftImm(arm64.Asr, a64A, a64A, 14, true)
	c.a.Bind(done)
	c.setG(v, a64A)
	c.cold = append(c.cold, func() {
		c.a.Bind(heapLbl)
		w := c.gpr(x, a64A)
		c.heapCmpTag(w, a64B, c.enc.TagHeapBigInt)
		guard.jump(arm64.NE)
		c.refToPtr(a64B, w)
		// Must have exactly 1 limb to fit in int64.
		c.a.LoadU32(a64C, a64B, c.enc.HeaderAux32)
		c.a.CmpImm(a64C, 1, false)
		guard.jump(arm64.NE)
		c.a.Load(a64A, a64B, c.enc.BigDigits)
		c.a.LoadU16(a64C, a64B, c.enc.HeaderAux16)
		neg := c.a.NewLabel()
		c.a.TstImm(a64C, 1, false)
		c.a.BCond(arm64.NE, neg)
		// Positive: magnitude must be <= MaxInt64 (top bit clear).
		c.a.CmpImm(a64A, 0, true)
		guard.jump(arm64.MI)
		c.a.B(done)
		c.a.Bind(neg)
		// Negative: magnitude must be <= 2^63 (so -mag fits in int64).
		c.movImm(a64C, 1<<63)
		c.a.Cmp(a64A, a64C, true)
		guard.jump(arm64.HI)
		c.a.Neg(a64A, a64A, true)
		c.a.B(done)
	})
}

// heapBigUnboxU64 unboxes a tagged EngineHeap BigInt in [0, 2^64-1] into v.
func (c *a64Compiler) heapBigUnboxU64(v *ssa.Value, guard a64Guard) {
	x := v.Args[0]
	heapLbl, done := c.a.NewLabel(), c.a.NewLabel()
	w := c.gpr(x, a64A)
	c.movImm(a64B, c.enc.ShortBigBase)
	c.a.Cmp(w, a64B, true)
	c.a.BCond(arm64.LO, heapLbl)
	c.a.ShiftImm(arm64.Lsl, a64A, w, 14, true)
	c.a.ShiftImm(arm64.Asr, a64A, a64A, 14, true)
	c.a.CmpImm(a64A, 0, true)
	guard.jump(arm64.MI)
	c.a.Bind(done)
	c.setG(v, a64A)
	c.cold = append(c.cold, func() {
		c.a.Bind(heapLbl)
		w := c.gpr(x, a64A)
		c.heapCmpTag(w, a64B, c.enc.TagHeapBigInt)
		guard.jump(arm64.NE)
		c.refToPtr(a64B, w)
		c.a.LoadU16(a64C, a64B, c.enc.HeaderAux16)
		c.a.TstImm(a64C, 1, false)
		guard.jump(arm64.NE)
		c.a.LoadU32(a64C, a64B, c.enc.HeaderAux32)
		c.a.CmpImm(a64C, 1, false)
		guard.jump(arm64.NE)
		c.a.Load(a64A, a64B, c.enc.BigDigits)
		c.a.B(done)
	})
}

// heapBigLow extracts the low 64 bits of any EngineHeap BigInt's two's
// complement into v, guarding that x is a BigInt.
func (c *a64Compiler) heapBigLow(v *ssa.Value, guard a64Guard) {
	x := v.Args[0]
	heapLbl, done := c.a.NewLabel(), c.a.NewLabel()
	w := c.gpr(x, a64A)
	c.movImm(a64B, c.enc.ShortBigBase)
	c.a.Cmp(w, a64B, true)
	c.a.BCond(arm64.LO, heapLbl)
	c.a.ShiftImm(arm64.Lsl, a64A, w, 14, true)
	c.a.ShiftImm(arm64.Asr, a64A, a64A, 14, true)
	c.a.Bind(done)
	c.setG(v, a64A)
	c.cold = append(c.cold, func() {
		c.a.Bind(heapLbl)
		w := c.gpr(x, a64A)
		c.heapCmpTag(w, a64B, c.enc.TagHeapBigInt)
		guard.jump(arm64.NE)
		c.refToPtr(a64B, w)
		c.a.Load(a64A, a64B, c.enc.BigDigits)
		c.a.LoadU16(a64C, a64B, c.enc.HeaderAux16)
		c.a.TstImm(a64C, 1, false)
		c.a.BCond(arm64.EQ, done)
		c.a.Neg(a64A, a64A, true)
		c.a.B(done)
	})
}

// heapBigBox boxes an unboxed Int64 or Uint64 BigInt into its EngineHeap Value,
// writing it to keep cell v.Index and setting v's register. Fits 50-bit signed
// values inline with zero allocation; overflows into a 1-limb HeapBigInt via
// GoBigBox.
func (c *a64Compiler) heapBigBox(v *ssa.Value) {
	c.heapBigBoxAt(v, false, true)
}

// heapBigBoxAt is heapBigBox; when inline is true, emits the overflow slow path
// inline (used by bigRebox during exits laid out after cold code). When setLoc
// is true, stores the boxed value into v's allocated location.
func (c *a64Compiler) heapBigBoxAt(v *ssa.Value, inline, setLoc bool) {
	x := v.Args[0]
	at := c.keepDisp(v.Index)
	slow, done := c.a.NewLabel(), c.a.NewLabel()
	r := c.gpr(x, a64A)
	if x.Type == ssa.Uint64 {
		c.a.ShiftImm(arm64.Lsr, a64B, r, 49, true)
		c.a.Cbnz(a64B, slow, true)
		c.movImm(a64B, c.enc.ShortBigBase)
		c.a.Op(arm64.Orr, a64A, r, a64B, true)
	} else {
		c.a.ShiftImm(arm64.Lsl, a64B, r, 14, true)
		c.a.ShiftImm(arm64.Asr, a64B, a64B, 14, true)
		c.a.Cmp(a64B, r, true)
		c.a.BCond(arm64.NE, slow)
		c.a.ShiftImm(arm64.Lsl, a64A, r, 14, true)
		c.a.ShiftImm(arm64.Lsr, a64A, a64A, 14, true)
		c.movImm(a64B, c.enc.ShortBigBase)
		c.a.Op(arm64.Orr, a64A, a64A, a64B, true)
	}
	c.a.Store(c.kvr(), at, a64A)
	emitSlow := func() {
		c.a.Bind(slow)
		c.a.Store(a64Ctx, abi.OffGoArgs+goArgNum, c.gpr(x, a64A))
		op := uint64(ssa.GoBigBox)
		if x.Type == ssa.Uint64 {
			op |= 1 << abi.GoOpIndexShift
		}
		c.goSavingKeep(op, v.Index, nil)
		c.a.Load(a64A, c.kvr(), at)
		if !inline {
			c.a.B(done)
		}
	}
	if inline {
		c.a.B(done)
		emitSlow()
		c.a.Bind(done)
	} else {
		c.a.Bind(done)
		c.cold = append(c.cold, emitSlow)
	}
	if setLoc {
		c.setG(v, a64A)
	}
}

// heapAddAlong adds a property along shape transition add under EngineHeap,
// jumping to miss if the object's shape, extensibility, or prototype chain do
// not match. Where every other check passes and only property capacity is
// short, it calls Go (addRoom / ssa.GoAddProp) when the write allows it, or
// jumps to miss otherwise. Does identical work whether Go's GC marks or not
// (StickyImmix barrier only).
func (c *a64Compiler) heapAddAlong(v *ssa.Value, add *ssa.PropertyAdd, miss arm64.Label) {
	x := v.Args[1]
	oRef := c.gpr(v.Args[0], a64D)
	c.refToPtr(a64A, oRef)
	c.heapShapeCmp(a64A, add.From, a64B, a64C, miss)
	c.a.LoadU8(a64B, a64A, c.enc.ObjectFlags)
	c.a.TstImm(a64B, uint64(c.enc.FlagExtensible), false)
	c.a.BCond(arm64.EQ, miss)
	if !add.Define {
		var chainBuf [8]ssa.Holder
		if chain := add.ChainInto(chainBuf[:0]); len(chain) == 0 || !c.chainDep(chain[0]) {
			for _, h := range chain {
				c.movImm(a64B, uint64(h.Object))
				c.refToPtr(a64B, a64B)
				c.heapShapeCmp(a64B, h.Shape, a64C, a64A, miss)
			}
			// Reload object pointer into a64A (clobbered by chain check).
			c.refToPtr(a64A, c.gpr(v.Args[0], a64D))
		}
	}
	// Verify target shape has a live recordID before mutating the object.
	nextID := c.constShapeID(add.Next)
	if nextID == 0 {
		c.movImm(a64C, uint64(add.Next))
		c.a.LoadU32(a64C, a64C, c.enc.ShapeRecordID)
		c.a.Cbz(a64C, miss, false)
	}
	roomCall := v.RoomCall() && v.RoomAdd(add) && c.enc.CallGo != 0
	var full, done arm64.Label
	if roomCall {
		full, done = c.a.NewLabel(), c.a.NewLabel()
		c.addCold(a64Cold{kind: a64ColdAddRoom, l0: full, l1: done, l2: c.stubLabel(v.State, exitKind(v.Aux)), v: v, add: add})
	} else {
		full = miss
	}
	noRef := c.heapNoRef(x)
	inside := c.insideAdd(add) && add.Slot < 255
	if inside {
		// Every object of add.From holds its properties inline (never out-of-line
		// PropStore): check InlineCap >= add.Slot (which also guarantees Vals != 0).
		c.a.LoadU8(a64B, a64A, c.enc.ObjInlineCap)
		c.a.CmpImm(a64B, int64(add.Slot), false)
		c.a.BCond(arm64.LO, full)
		c.movImm(arm64.X27, uint64(add.Slot))
		c.a.Store8(a64A, c.enc.ObjValn, arm64.X27)
		if nextID != 0 {
			c.movImm(a64C, uint64(nextID))
		}
		c.a.Store32(a64A, c.enc.HeaderAux32, a64C)
		var w arm64.Reg
		if remat(x) {
			c.materialize(x, a64C)
			w = a64C
		} else {
			w = c.gpr(x, a64C)
		}
		disp := c.enc.ObjectRoom + (add.Slot-1)*c.enc.ValueSize
		if disp >= 0 && disp <= 32760 && disp%8 == 0 {
			c.a.Store(a64A, disp, w)
		} else {
			c.a.AddImm(a64B, a64A, int64(disp), true)
			c.a.Store(a64B, 0, w)
		}
		if !noRef {
			barDone := c.a.NewLabel()
			c.a.ShiftImm(arm64.Lsr, a64B, w, 48, true)
			c.a.CmpImm(a64B, int64(c.enc.HeapRefPrefix), true)
			c.a.BCond(arm64.NE, barDone)
			c.a.LoadU8(a64B, a64A, c.enc.HeaderFlags)
			c.a.TstImm(a64B, uint64(c.enc.FlagLogged), false)
			c.a.BCond(arm64.NE, barDone)
			c.ptrToRef(a64C, a64A)
			c.heapRememberObj()
			c.a.Bind(barDone)
		}
	} else {
		// Must have an existing backing buffer (Vals != 0); otherwise no room.
		c.a.LoadU32(a64B, a64A, c.enc.ObjVals)
		c.a.Cbz(a64B, full, false)
		// Check inline (Valn != 255) vs out-of-line PropStore (Valn == 255).
		ool, haveSlot := c.a.NewLabel(), c.a.NewLabel()
		c.a.LoadU8(a64B, a64A, c.enc.ObjValn)
		c.a.CmpImm(a64B, 255, false)
		c.a.BCond(arm64.EQ, ool)
		// Inline: Valn < InlineCap (and Valn < 254 so Valn+1 != 255).
		c.a.LoadU8(arm64.X27, a64A, c.enc.ObjInlineCap)
		c.a.Cmp(a64B, arm64.X27, false)
		c.a.BCond(arm64.HS, full)
		c.a.AddImm(arm64.X27, a64B, 1, false)
		c.a.Store8(a64A, c.enc.ObjValn, arm64.X27)
		c.a.B(haveSlot)
		c.a.Bind(ool)
		c.heapObjPropsPtr(a64D, a64A)
		c.a.LoadU32(arm64.X27, a64D, -c.enc.ValueArrayHdrSize+c.enc.VAAllocCap)
		c.a.LoadU32(a64B, a64D, -c.enc.ValueArrayHdrSize+c.enc.VAInitLen)
		c.a.Cmp(a64B, arm64.X27, false)
		c.a.BCond(arm64.HS, full)
		c.a.AddImm(arm64.X27, a64B, 1, false)
		c.a.Store32(a64D, -c.enc.ValueArrayHdrSize+c.enc.VAInitLen, arm64.X27)
		c.a.Bind(haveSlot)
		// Commit new shape recordID and store the new property value.
		if nextID != 0 {
			c.movImm(a64C, uint64(nextID))
		}
		c.a.Store32(a64A, c.enc.HeaderAux32, a64C)
		if !noRef {
			c.a.FMovToF(a64F1, a64B) // keep oldLen (slot index) in F1 for barrier
		}
		c.heapObjPropsPtr(a64C, a64A)
		c.a.AddLsl(a64A, a64C, a64B, 3)
		var w arm64.Reg
		if remat(x) {
			c.materialize(x, a64C)
			w = a64C
		} else {
			w = c.gpr(x, a64C)
		}
		c.a.Store(a64A, 0, w)
		if !noRef {
			barDone := c.a.NewLabel()
			c.a.ShiftImm(arm64.Lsr, a64B, w, 48, true)
			c.a.CmpImm(a64B, int64(c.enc.HeapRefPrefix), true)
			c.a.BCond(arm64.NE, barDone)
			c.a.FMovFromF(a64C, a64F1)
			c.heapPropBarrierNoTag(c.gpr(v.Args[0], a64D), -1, a64C)
			c.a.Bind(barDone)
		}
	}
	if roomCall {
		c.a.Bind(done)
	}
}

// addRoom is amd64's: the cold path of heapAddAlong where the object has no
// room left for the addition, calling Go (ssa.GoAddProp) or leaving at stub.
func (c *a64Compiler) addRoom(v *ssa.Value, add *ssa.PropertyAdd, stub arm64.Label) {
	recv := v.Args[0]
	if recv.Op == ssa.OpObjectOf {
		recv = recv.Args[0]
	}
	st, written := c.goState(uint64(ssa.GoAddProp)|uint64(v.Key)<<abi.GoOpIndexShift, 0, v, []*ssa.Value{recv, v.Args[1], v.Args[1]})
	st.Args[2], written[2] = abi.GoCallArg{Kind: abi.GoArgConst, Word: uint64(add.Next)}, false
	if recv.Type == ssa.Ptr {
		st.Args[0], written[0] = abi.GoCallArg{}, true
	}
	if written[1] {
		x := v.Args[1]
		var w arm64.Reg
		if remat(x) {
			c.materialize(x, a64A)
			w = a64A
		} else {
			w = c.gpr(x, a64A)
		}
		c.a.Store(a64Ctx, abi.OffGoArgs+goArgSize+goArgNum, w)
		c.a.Store(a64Ctx, abi.OffGoArgs+goArgSize+goArgRef, arm64.ZR)
	}
	if written[0] {
		c.a.Store(a64Ctx, abi.OffGoArgs+goArgNum, arm64.ZR)
		c.a.Store(a64Ctx, abi.OffGoArgs+goArgRef, c.gpr(v.Args[0], a64C))
	}
	c.goCalling(st, &stub)
}

// heapPropStore stores a single 8-byte Value into a property, global binding,
// or upvalue cell under EngineHeap and runs the StickyImmix write barrier.
func (c *a64Compiler) heapPropStore(v *ssa.Value, guard a64Guard) {
	var miss arm64.Label
	if v.Type == ssa.Bool {
		miss = c.a.NewLabel()
		if o := v.Args[0]; o.Op == ssa.OpObjectOf && o.Index == ssa.ObjectOfTry {
			c.a.Cbz(c.gpr(o, a64B), miss, true)
		}
	}
	x := v.Args[1]
	hasAdd := v.Add() != nil || len(v.Adds()) != 0
	added := c.a.NewLabel()
	if hasAdd {
		if add := v.Add(); add != nil {
			next := c.a.NewLabel()
			c.heapAddAlong(v, add, next)
			c.a.B(added)
			c.a.Bind(next)
		}
		for _, add := range v.Adds() {
			next := c.a.NewLabel()
			c.heapAddAlong(v, add, next)
			c.a.B(added)
			c.a.Bind(next)
		}
		if v.Add() != nil && v.Add().Define {
			c.a.B(c.stubLabel(v.State, exitKind(v.Aux)))
			c.a.Bind(added)
			return
		}
	}
	loadVal := func() arm64.Reg {
		if remat(x) {
			c.materialize(x, a64C)
			return a64C
		}
		return c.gpr(x, a64C)
	}
	noRef := c.heapNoRef(x)
	switch {
	case v.Upvalue:
		if r := c.gpr(v.Args[0], a64A); r != a64A {
			c.a.MovRR(a64A, r)
		}
		w := loadVal()
		c.a.Store(a64A, 0, w)
		if !noRef {
			// If writing a heap Ref to a closed upvalue cell (slot outside heapStack),
			// run the StickyImmix object barrier on the enclosing CellHeader.
			done, barrier := c.a.NewLabel(), c.a.NewLabel()
			c.a.ShiftImm(arm64.Lsr, a64B, w, 48, true)
			c.a.CmpImm(a64B, int64(c.enc.HeapRefPrefix), true)
			c.a.BCond(arm64.NE, done)
			c.a.Load(a64B, a64Ctx, abi.OffStackBase)
			c.a.Cmp(a64A, a64B, true)
			c.a.BCond(arm64.LO, barrier)
			c.a.Load(a64D, a64Ctx, abi.OffStackEnd)
			c.a.AddLsl(a64B, a64B, a64D, 3)
			c.a.Cmp(a64A, a64B, true)
			c.a.BCond(arm64.LO, done)
			c.a.Bind(barrier)
			c.a.AddImm(a64A, a64A, -int64(c.enc.CellValue), true)
			c.a.LoadU8(a64B, a64A, c.enc.HeaderFlags)
			c.a.TstImm(a64B, uint64(c.enc.FlagLogged), false)
			c.a.BCond(arm64.NE, done)
			c.ptrToRef(a64C, a64A)
			c.heapRememberObj()
			c.a.Bind(done)
		}
	case v.Global:
		if r := c.gpr(v.Args[0], a64A); r != a64A {
			c.a.MovRR(a64A, r)
		}
		cell := v.Args[0]
		switch cell.Op {
		case ssa.OpGlobalCell:
			c.a.Load(a64D, a64Ctx, abi.OffGlobal)
		case ssa.OpLexCell:
			c.a.Load(a64D, a64Ctx, abi.OffGlobalLex)
		case ssa.OpBindingCell:
			c.movImm(a64D, cell.Const.Bits)
		default:
			panic("mir: a global binding's write of no binding's cell")
		}
		c.refToPtr(a64B, a64D)
		c.a.LoadU32(a64B, a64B, c.enc.HeaderAux32)
		noSh := c.a.NewLabel()
		c.heapShapePtr(a64B, a64B, a64C, noSh)
		c.a.Load(a64B, a64B, c.enc.ShapeKeys)
		c.a.LoadU8(a64B, a64B, int32(cell.Index)*c.enc.KeySize+c.enc.PropertyFlags)
		c.movImm(a64C, uint64(c.enc.PropNotWritable))
		c.a.Op(arm64.And, a64B, a64B, a64C, false)
		c.a.CmpImm(a64B, int64(c.enc.PropWritable), false)
		guard.jump(arm64.NE)
		w := loadVal()
		c.a.Store(a64A, 0, w)
		if !noRef {
			c.heapPropBarrier(a64D, w, int32(cell.Index), arm64.ZR)
		}
		done := c.a.NewLabel()
		c.a.B(done)
		c.a.Bind(noSh)
		c.a.Cmp(a64B, a64B, true)
		guard.jump(arm64.EQ)
		c.a.Bind(done)
	default:
		mono := v.Holders() == nil && len(v.Cases()) == 0 && v.Const.Bits != 0 && !v.Megamorphic() &&
			len(v.Args) == 2 && !c.pairedCell(v) && !c.tableCell(v)
		inside := mono && c.insideDep(uintptr(v.Const.Bits))
		var disp int32
		if v.Type == ssa.Bool {
			disp = c.property(v, a64GuardLabel(c, miss))
		} else {
			disp = c.property(v, guard)
		}
		storeAt := func(w arm64.Reg) {
			if disp == 0 || (disp > 0 && disp <= 32760 && disp%8 == 0) {
				c.a.Store(a64A, disp, w)
				return
			}
			c.a.AddImm(a64B, a64A, int64(disp), true)
			c.a.Store(a64B, 0, w)
		}
		w := loadVal()
		if noRef {
			storeAt(w)
			break
		}
		if inside {
			// property() left ownerPtr in a64A and disp = ObjectRoom + slot*8.
			storeAt(w)
			done := c.a.NewLabel()
			c.a.ShiftImm(arm64.Lsr, a64B, w, 48, true)
			c.a.CmpImm(a64B, int64(c.enc.HeapRefPrefix), true)
			c.a.BCond(arm64.NE, done)
			c.a.LoadU8(a64B, a64A, c.enc.HeaderFlags)
			c.a.TstImm(a64B, uint64(c.enc.FlagLogged), false)
			c.a.BCond(arm64.NE, done)
			c.ptrToRef(a64C, a64A)
			c.heapRememberObj()
			c.a.Bind(done)
			break
		}
		if mono {
			// Known fixed slot index v.Index: no need to compute slotAddr - valsPtr.
			storeAt(w)
			done := c.a.NewLabel()
			c.a.ShiftImm(arm64.Lsr, a64B, w, 48, true)
			c.a.CmpImm(a64B, int64(c.enc.HeapRefPrefix), true)
			c.a.BCond(arm64.NE, done)
			c.heapPropBarrierNoTag(c.gpr(v.Args[0], a64D), int32(v.Index), arm64.ZR)
			c.a.Bind(done)
			break
		}
		if disp != 0 {
			c.a.AddImm(a64A, a64A, int64(disp), true)
		}
		c.a.Store(a64A, 0, w)
		// Fast check before computing slot index: skip barrier unless HeapRef.
		done := c.a.NewLabel()
		c.a.ShiftImm(arm64.Lsr, a64B, w, 48, true)
		c.a.CmpImm(a64B, int64(c.enc.HeapRefPrefix), true)
		c.a.BCond(arm64.NE, done)
		// Compute slot index = (slotAddr - valsPtr) >> 3 for carded PropStore.
		c.a.FMovToF(a64F0, a64A) // save slotAddr
		oRef := c.gpr(v.Args[0], a64D)
		if oRef != a64D {
			c.a.MovRR(a64D, oRef)
		}
		c.refToPtr(a64B, a64D)
		c.heapObjPropsPtr(a64B, a64B)
		c.a.FMovFromF(a64C, a64F0)
		c.a.Op(arm64.Sub, a64C, a64C, a64B, true)
		c.a.ShiftImm(arm64.Lsr, a64C, a64C, 3, true)
		c.heapPropBarrierNoTag(a64D, -1, a64C)
		c.a.Bind(done)
	}
	c.a.Bind(added)
	if v.Type == ssa.Bool {
		stored := c.a.NewLabel()
		c.movImm(a64A, 0)
		c.setG(v, a64A)
		c.a.Bind(stored)
		c.addCold(a64Cold{kind: a64ColdPropMissBool, l0: miss, l1: stored, v: v})
	}
}
