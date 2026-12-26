package nativegen

import (
	"math/bits"

	. "github.com/go-quickjs/go-quickjs/internal/jit/asm/arm64"
)

// forInStep is iter_next's step of a for-in's cursor, the *iterState in
// rS, the instruction in rW, as amd64's.
func (g *armGen) forInStep() {
	a := g.a
	keys, same, store, end, have := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	// Keep *iterState in scr(sE) and move *forInState into rS.
	a.Store(rCtx, scr(sE), rS)
	a.Load(rC, rS, off("iterState.idx"))
	a.Load(rS, rS, off("iterState.in"))
	a.Cbz(rS, g.exit, true)
	g.cmpMem(rC, rS, off("forInState.indexKeys"))
	a.BCond(GE, keys)
	// An index key: the element there in the dense storage, no hole.
	a.LoadU32(r8, rS, off("forInState.obj"))
	a.Cbz(r8, g.exit, false)
	g.refToPtrFast(r8, r8)
	a.LoadU16(rD, r8, offHdrAux16)
	a.TstImm(rD, uint64(objHasExt), false)
	a.BCond(EQ, g.exit)
	a.LoadU32(rD, r8, offArrLen)
	a.Cmp(rC, rD, true)
	a.BCond(HS, g.exit)
	a.LoadU32(rD, r8, offArrElems)
	g.refToPtrFast(rD, rD)
	a.AddLsl(rD, rD, rC, 3)
	a.Load(r9, rD, 0)
	a.Load(rT, rCtx, ncHole)
	a.Cmp(r9, rT, true)
	a.BCond(EQ, g.exit)
	// Its string, made already (Runtime.intStrings is *[1024]String, 4-byte Refs).
	a.MovImm(rD, intStringsLen)
	a.Cmp(rC, rD, true)
	a.BCond(HS, g.exit)
	a.Load(r9, rCtx, ncRT)
	a.Load(r9, r9, rtRel(off("Runtime.intStrings")))
	a.Cbz(r9, g.exit, true)
	a.AddLsl(r9, r9, rC, 2)
	a.LoadU32(r9, r9, 0)
	a.Cbz(r9, g.exit, false)
	// keyAtoms' entry of s, {s, the index's atom}, where it is not, as
	// amd64's.
	g.keySet(r8, r9)
	a.MovImm(rD, uint64(uint32(atomIndexTag)))
	a.Op(Orr, rD, rD, rC, true)
	fix := a.NewLabel()
	g.keyFind(r8, r9, store)
	a.LoadU32(rC, r8, off("keyAtom.atom"))
	a.Cmp(rC, rD, false)
	a.BCond(NE, fix)
	a.LoadU8(rC, r8, off("keyAtom.none"))
	a.Cbz(rC, same, false)
	// Nothing is written before here.
	a.Bind(fix)
	a.Store32(r8, off("keyAtom.atom"), rD)
	a.Store8(r8, off("keyAtom.none"), ZR)
	a.B(same)
	a.Bind(store)
	sizeKA := size("keyAtom")
	a.LoadU8(rC, r8, off("keyAtom.next"))
	a.AddImm(rC, rC, 1, false)
	a.AndImm(rC, rC, 1<<keyWaysLog-1, false)
	a.Store8(r8, off("keyAtom.next"), rC)
	a.AddImm(rC, rC, 1<<keyWaysLog-1, false)
	a.AndImm(rC, rC, 1<<keyWaysLog-1, false)
	a.AddLsl(r8, r8, rC, uint8(bits.TrailingZeros(uint(sizeKA))))
	a.Store32(r8, off("keyAtom.atom"), rD)
	a.Store8(r8, off("keyAtom.none"), ZR)
	a.Store32(r8, off("keyAtom.s"), r9)
	a.Bind(same)
	// The cursor stepped; R[A] the string.
	a.Load(rS, rCtx, scr(sE))
	g.incMem(rS, off("iterState.idx"), 1)
	a.Load(r8, rCtx, ncStrBits)
	a.Op(Orr, r9, r8, r9, true)
	g.storeRegA(r9)

	// checkInShape verifies in.obj (Ref in r8) still has non-dropped in.shape,
	// leaving objPtr in r8, or jumps to fail. Clobbers r9, rT.
	checkInShape := func(fail Label) {
		a.Load(r9, rS, off("forInState.shape"))
		a.Cbz(r9, fail, true)
		a.LoadU8(rT, r9, offShapeMarks)
		a.TstImm(rT, uint64(shapeDropped), false)
		a.BCond(NE, fail)
		a.LoadU32(r9, r9, offShapeRecordID)
		a.Cbz(r9, fail, false)
		g.refToPtrFast(r8, r8)
		a.LoadU32(rT, r8, offHdrAux32)
		a.Cmp(r9, rT, false)
		a.BCond(NE, fail)
	}

	// The snapshot's next key: before layoutEnd a name of its object's
	// layout while the object keeps the shape the keys came from, as
	// amd64's.
	a.Bind(keys)
	other := a.NewLabel()
	g.cmpMem(rC, rS, off("forInState.layoutEnd"))
	a.BCond(GE, other)
	a.LoadU32(r8, rS, off("forInState.obj"))
	a.Cbz(r8, have, false)
	checkInShape(g.exit)
	a.Bind(have)
	a.Load(r8, rS, off("forInState.keys"))
	a.LoadIdx(r9, r8, rC, true)
	a.Load(rS, rCtx, scr(sE))
	g.incMem(rS, off("iterState.idx"), 1)
	g.storeRegA(r9)

	// Past the end: the cursor done and the loop left.
	a.Bind(end)
	a.Load(rS, rCtx, scr(sE))
	a.MovImm(rC, 1)
	a.Store8(rS, off("iterState.done"), rC)
	g.immSC(rC)
	g.taken(rC)

	// Past layoutEnd: the end, a name of an ordinary object's record's
	// keys, or one of its record's indices, as amd64's.
	a.Bind(other)
	// At layoutEnd, the flags still its compare's: the end, as amd64's.
	a.BCond(EQ, end)
	rec, ord := a.NewLabel(), a.NewLabel()
	g.cmpMem(rC, rS, off("forInState.recKeys"))
	a.BCond(LT, rec)
	g.cmpMem(rC, rS, off("forInState.keys")+8)
	a.BCond(GE, end)
	a.LoadU32(r8, rS, off("forInState.obj"))
	a.Cbz(r8, g.exit, false)
	checkInShape(g.exit)
	a.B(have)
	// A record's index, as amd64's: the word first, an ordElems record's
	// on to ord.
	a.Bind(rec)
	a.LoadU32(r8, rS, off("forInState.obj"))
	a.Cbz(r8, ord, false)
	checkInShape(ord)
	a.Load(rD, rS, off("forInState.recWord"))
	a.Cbz(rD, ord, true)
	a.LoadU32(r9, r8, offObjVals)
	a.Cbz(r9, ord, false)
	g.refToPtrFast(r8, r9)
	g.addMem(r8, rS, off("forInState.recAt"))
	a.Load(r8, r8, 0)
	a.ShiftImm(Lsr, r9, r8, 48, true)
	a.CmpImm(r9, int64(heapRefPrefix), true)
	a.BCond(NE, ord)
	a.MovRR32(r8, r8)
	a.Cbz(r8, ord, false)
	g.refToPtrFast(r8, r8)
	a.LoadU8(r9, r8, offHdrKind)
	a.CmpImm(r9, int64(lay.konst("heapKindRecordWord")), false)
	a.BCond(NE, ord)
	g.cmpMem(rD, r8, off("RecordWordObj.Mask"))
	a.BCond(NE, ord)
	a.B(have)
	// An index of an ordElems record, while the record has it among its
	// dense values.
	a.Bind(ord)
	a.Load(r8, rS, off("forInState.rec"))
	a.Cbz(r8, g.exit, true)
	// The step's only read of the keys' atoms: below recKeys, so the walk
	// has keys, and the atoms are theirs (none is read at no keys).
	a.Load(r9, rS, off("forInState.atoms"))
	a.AddLsl(r9, r9, rC, 2)
	a.LoadU32(r9, r9, 0)
	a.AndImm(r9, r9, 1<<31-1, false)
	g.cmpMem(r9, r8, off("ordElems.dense")+8)
	a.BCond(HS, g.exit)
	a.Load(r8, r8, off("ordElems.dense"))
	a.LoadIdx(rD, r8, r9, true)
	g.cmpMem(rD, rCtx, ncHole)
	a.BCond(EQ, g.exit)
	a.B(have)
}

// keySet puts in dst the address of the first entry of the set of the
// runtime's keyAtoms where the String Ref s is, if anywhere (keySet).
// rD is its scratch.
func (g *armGen) keySet(dst, s Reg) {
	a := g.a
	sizeKA := size("keyAtom")
	if keyAddrShift >= 3 {
		a.ShiftImm(Lsr, dst, s, keyAddrShift-3, true)
	} else {
		a.ShiftImm(Lsl, dst, s, 3-keyAddrShift, true)
	}
	a.MovImm(rD, keySlotMul)
	a.Mul(dst, dst, rD)
	a.ShiftImm(Lsr, dst, dst, keySetShift, true)
	a.ShiftImm(Lsl, dst, dst, keyWaysLog+uint8(bits.TrailingZeros(uint(sizeKA))), true)
	a.Load(rD, rCtx, ncRT)
	a.Op(Add, dst, dst, rD, true)
	a.AddImm(dst, dst, int64(rtRel(off("Runtime.keyAtoms"))), true)
}

// keyFind is amd64's: set moved to the entry of the String Ref s, or miss,
// set as it was, where the set has none. rC is its scratch.
func (g *armGen) keyFind(set, s Reg, miss Label) {
	a := g.a
	sizeKA := size("keyAtom")
	offKAS := off("keyAtom.s")
	ways := 1 << keyWaysLog
	hit := make([]Label, ways)
	found := a.NewLabel()
	for w := range ways {
		hit[w] = a.NewLabel()
		a.LoadU32(rC, set, int32(w)*sizeKA+offKAS)
		a.Cmp(rC, s, false)
		a.BCond(EQ, hit[w])
	}
	a.B(miss)
	for w := range ways {
		a.Bind(hit[w])
		if w > 0 {
			a.AddImm(set, set, int64(w)*int64(sizeKA), true)
		}
		if w < ways-1 {
			a.B(found)
		}
	}
	a.Bind(found)
}

// keyIndex puts in rC the index the 8-byte string Value in r9 names, as
// amd64's: a flat or external ASCII string of up to nine digits in
// canonical form, read digit by digit; anything else exits. rS and rW are
// kept.
func (g *armGen) keyIndex() {
	a := g.a
	extStr, havePtr, digits, loop := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	a.Load(rT, rCtx, ncStrBits)
	a.Op(Eor, rT, r9, rT, true)
	a.ShiftImm(Lsr, rC, rT, 32, true)
	a.Cbnz(rC, g.exit, true)
	a.Cbz(rT, g.exit, false)
	a.AddUxtw(r9, rCage, rT, 3)
	a.LoadU32(rC, r9, offStrLength)
	a.Cbz(rC, g.exit, false)
	a.CmpImm(rC, 9, false)
	a.BCond(HI, g.exit)
	a.LoadU8(rD, r9, offHdrKind)
	a.CmpImm(rD, int64(heapKindFlatASCII), false)
	a.BCond(NE, extStr)
	a.AddImm(r8, r9, int64(heapStringHdrSize), true)
	a.B(havePtr)
	a.Bind(extStr)
	a.CmpImm(rD, int64(heapKindExternString), false)
	a.BCond(NE, g.exit)
	a.LoadU16(rD, r9, offHdrAux16)
	a.TstImm(rD, uint64(strFlagASCII), false)
	a.BCond(EQ, g.exit)
	a.Load(r8, r9, offExternDataPtr)
	a.Bind(havePtr)
	// No leading zero but "0" itself.
	a.LoadU8(r9, r8, 0)
	a.CmpImm(r9, '0', false)
	a.BCond(NE, digits)
	a.CmpImm(rC, 1, false)
	a.BCond(NE, g.exit)
	a.Bind(digits)
	a.MovImm(rD, 0)
	a.Bind(loop)
	a.LoadU8(r9, r8, 0)
	a.SubsImm(r9, r9, '0', true)
	a.CmpImm(r9, 9, true)
	a.BCond(HI, g.exit)
	a.AddLsl(rD, rD, rD, 2)
	a.AddLsl(rD, r9, rD, 1)
	a.AddImm(r8, r8, 1, true)
	a.SubsImm(rC, rC, 1, true)
	a.BCond(NE, loop)
	a.MovRR(rC, rD)
}
