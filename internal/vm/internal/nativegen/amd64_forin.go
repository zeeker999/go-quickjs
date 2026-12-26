package nativegen

import (
	"math/bits"

	. "github.com/go-quickjs/go-quickjs/internal/jit/asm/amd64"
)

// A for-in's step and the read of an element by the key it hands out,
// natively (docs/register-interpreter.md, "Exceptions": for-of and for-in
// loops), as iterNext steps a for-in's cursor and stringKeyRead reads.

// forInStep is iter_next's step of a for-in's cursor, the *iterState in
// RSI, the instruction in RAX: an array's index key, walked by index
// (forInState.indexKeys), whose element is still in its dense storage
// and whose string the runtime keeps (intStrings), handed out as keyString
// hands it out -- remembered in keyAtoms, where stringKeyRead finds it --
// or the snapshot's next key: one of an ordinary object's record's
// indices (forInState.rec) while the record has it among its dense
// values, or while a record of one word is still the word the keys were
// made of, a name while its object keeps the shape the keys came from;
// past both, the cursor done and the loop left. A cursor whose keys hold
// no record's index walks them all before layoutEnd (forInState); a
// record's keys are told apart past it, out of line. Anything else
// -- an element gone, a key to look up again, an index of no string yet
// -- exits before anything is written.
func (g *nativeGen) forInStep() {
	a := g.a
	keys, same, store, end := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	// Keep *iterState in scr(sE) and move *forInState into RSI.
	a.Store(RDI, scr(sE), RSI)
	a.Load(RCX, RSI, off("iterState.idx"))
	a.Load(RSI, RSI, off("iterState.in"))
	a.Op(Test, RSI, RSI, true)
	a.Jcc(CondE, g.exit)
	a.CmpMem(RCX, RSI, off("forInState.indexKeys"), true)
	a.Jcc(CondGE, keys)
	// An index key: the element there in the dense storage, no hole.
	a.LoadU32(R8, RSI, off("forInState.obj"))
	a.Op(Test, R8, R8, false)
	a.Jcc(CondE, g.exit)
	g.refToPtr(R8, R8, RDX)
	a.LoadU16(RDX, R8, offHdrAux16)
	a.OpImm(And, RDX, int32(objHasExt), false)
	a.Jcc(CondE, g.exit)
	a.LoadU32(RDX, R8, offArrLen)
	a.Op(Cmp, RCX, RDX, true)
	a.Jcc(CondAE, g.exit)
	a.LoadU32(RDX, R8, offArrElems)
	g.refToPtr(RDX, RDX, R9)
	a.LoadIdx(R9, RDX, RCX, 8, 0)
	a.CmpMem(R9, RDI, ncHole, true)
	a.Jcc(CondE, g.exit)
	// Its string, made already (Runtime.intStrings is *[1024]String, 4-byte Refs).
	a.MovImm(RDX, intStringsLen)
	a.Op(Cmp, RCX, RDX, true)
	a.Jcc(CondAE, g.exit)
	a.Load(R9, RDI, ncRT)
	a.Load(R9, R9, rtRel(off("Runtime.intStrings")))
	a.Op(Test, R9, R9, true)
	a.Jcc(CondE, g.exit)
	a.LeaIdx(R9, R9, RCX, 4, 0)
	a.LoadU32(R9, R9, 0)
	a.Op(Test, R9, R9, false)
	a.Jcc(CondE, g.exit)
	// keyAtoms' entry of s, {s, the index's atom}, where it is not: its
	// atom written where its set has it, else the way the set's next says,
	// which moves on (keyPut).
	g.keySet(R8, R9, RDX)
	a.MovImm(RDX, uint64(uint32(atomIndexTag)))
	a.Op(Or, RDX, RCX, true)
	fix := a.NewLabel()
	g.keyFind(R8, R9, store)
	a.LoadU32(RCX, R8, off("keyAtom.atom"))
	a.Op(Cmp, RCX, RDX, false)
	a.Jcc(CondNE, fix)
	a.LoadU8(RCX, R8, off("keyAtom.none"))
	a.Op(Test, RCX, RCX, false)
	a.Jcc(CondE, same)
	// Nothing is written before here.
	a.Bind(fix)
	a.Store32(R8, off("keyAtom.atom"), RDX)
	a.Op(Xor, RCX, RCX, false)
	a.Store8(R8, off("keyAtom.none"), RCX)
	a.Jmp(same)
	a.Bind(store)
	sizeKA := size("keyAtom")
	a.LoadU8(RCX, R8, off("keyAtom.next"))
	a.OpImm(Add, RCX, 1, false)
	a.OpImm(And, RCX, 1<<keyWaysLog-1, false)
	a.Store8(R8, off("keyAtom.next"), RCX)
	a.OpImm(Add, RCX, 1<<keyWaysLog-1, false)
	a.OpImm(And, RCX, 1<<keyWaysLog-1, false)
	a.ShiftImm(Shl, RCX, uint8(bits.TrailingZeros(uint(sizeKA))), true)
	a.Op(Add, R8, RCX, true)
	a.Store32(R8, off("keyAtom.atom"), RDX)
	a.Op(Xor, RCX, RCX, false)
	a.Store8(R8, off("keyAtom.none"), RCX)
	a.Store32(R8, off("keyAtom.s"), R9)
	a.Bind(same)
	// The cursor stepped; R[A] the string.
	a.Load(RSI, RDI, scr(sE))
	a.IncMem(RSI, off("iterState.idx"))
	a.Load(R8, RDI, ncStrBits)
	a.Op(Or, R9, R8, true)
	g.storeRegA(R9)

	// checkInShape verifies in.obj (Ref in R8) still has non-dropped in.shape,
	// leaving objPtr in R8, or jumps to fail. Clobbers R9, RDX.
	checkInShape := func(fail Label) {
		a.Load(R9, RSI, off("forInState.shape"))
		a.Op(Test, R9, R9, true)
		a.Jcc(CondE, fail)
		a.TestMem8(R9, offShapeMarks, shapeDropped)
		a.Jcc(CondNE, fail)
		a.LoadU32(R9, R9, offShapeRecordID)
		a.Op(Test, R9, R9, false)
		a.Jcc(CondE, fail)
		g.refToPtr(R8, R8, RDX)
		a.CmpMem(R9, R8, offHdrAux32, false)
		a.Jcc(CondNE, fail)
	}

	// The snapshot's next key. Before layoutEnd, where no key is a record's
	// index, a name of its object's layout, while the object keeps the
	// shape the keys came from, where they are its own: nothing deleted
	// from it.
	a.Bind(keys)
	other, have := a.NewLabel(), a.NewLabel()
	a.CmpMem(RCX, RSI, off("forInState.layoutEnd"), true)
	a.Jcc(CondGE, other)
	a.LoadU32(R8, RSI, off("forInState.obj"))
	a.Op(Test, R8, R8, false)
	a.Jcc(CondE, have)
	checkInShape(g.exit)
	a.Bind(have)
	a.Load(R8, RSI, off("forInState.keys"))
	a.LoadIdx(R9, R8, RCX, 8, 0)
	a.Load(RSI, RDI, scr(sE))
	a.IncMem(RSI, off("iterState.idx"))
	g.storeRegA(R9)

	// Past the end: the cursor done and the loop left.
	a.Bind(end)
	a.Load(RSI, RDI, scr(sE))
	a.MovImm(RCX, 1)
	a.Store8(RSI, off("iterState.done"), RCX)
	g.immSC(RCX)
	g.taken(RCX)

	// Past layoutEnd: the end, or a key of an ordinary object's record's
	// keys, whose shape is never nil -- one of its names, while it keeps
	// the shape, or one of its record's indices, walked before them.
	a.Bind(other)
	// At layoutEnd, the flags still its compare's: the end of a cursor of no
	// record's index (a record's cursor's layoutEnd, -1, is no index).
	a.Jcc(CondE, end)
	rec, ord := a.NewLabel(), a.NewLabel()
	a.CmpMem(RCX, RSI, off("forInState.recKeys"), true)
	a.Jcc(CondL, rec)
	a.CmpMem(RCX, RSI, off("forInState.keys")+8, true)
	a.Jcc(CondGE, end)
	a.LoadU32(R8, RSI, off("forInState.obj"))
	a.Op(Test, R8, R8, false)
	a.Jcc(CondE, g.exit)
	checkInShape(g.exit)
	a.Jmp(have)
	// A record's index: of a record of one word, its key while the object
	// keeps the shape and the KindRecordWord at recAt in its table holds
	// the mask the keys were made of (recWord); asked first, with no test
	// of which kind the record is. Of an ordElems record, whose recWord is
	// 0, on to ord; of one word, past its word, the cursor goes to Go.
	a.Bind(rec)
	a.LoadU32(R8, RSI, off("forInState.obj"))
	a.Op(Test, R8, R8, false)
	a.Jcc(CondE, ord)
	checkInShape(ord)
	a.Load(RDX, RSI, off("forInState.recWord"))
	a.Op(Test, RDX, RDX, true)
	a.Jcc(CondE, ord)
	a.LoadU32(R9, R8, offObjVals)
	a.Op(Test, R9, R9, false)
	a.Jcc(CondE, ord)
	g.refToPtr(R8, R9, R8)
	a.AddMem(R8, RSI, off("forInState.recAt"))
	a.Load(R8, R8, 0)
	a.MovRR(R9, R8)
	a.ShiftImm(Shr, R9, 48, true)
	a.OpImm(Cmp, R9, int32(heapRefPrefix), false)
	a.Jcc(CondNE, ord)
	a.MovRR32(R8, R8)
	a.Op(Test, R8, R8, false)
	a.Jcc(CondE, ord)
	g.refToPtr(R8, R8, R9)
	a.LoadU8(R9, R8, offHdrKind)
	a.OpImm(Cmp, R9, int32(lay.konst("heapKindRecordWord")), false)
	a.Jcc(CondNE, ord)
	a.CmpMem(RDX, R8, off("RecordWordObj.Mask"), true)
	a.Jcc(CondNE, ord)
	a.Jmp(have)
	// An index of an ordElems record: its key while the record has it
	// among its dense values, no hole, whatever the object's shape.
	a.Bind(ord)
	a.Load(R8, RSI, off("forInState.rec"))
	a.Op(Test, R8, R8, true)
	a.Jcc(CondE, g.exit)
	// The step's only read of the keys' atoms: below recKeys, so the walk
	// has keys, and the atoms are theirs (none is read at no keys).
	a.MovRR(R9, RCX)
	a.ShiftImm(Shl, R9, 2, true)
	a.AddMem(R9, RSI, off("forInState.atoms"))
	a.LoadU32(R9, R9, 0)
	a.OpImm(And, R9, 1<<31-1, false)
	a.CmpMem(R9, R8, off("ordElems.dense")+8, true)
	a.Jcc(CondAE, g.exit)
	a.Load(RDX, R8, off("ordElems.dense"))
	a.LoadIdx(RDX, RDX, R9, 8, 0)
	a.CmpMem(RDX, RDI, ncHole, true)
	a.Jcc(CondE, g.exit)
	a.Jmp(have)
}

// keySet puts in dst the address of the first entry of the set of the
// runtime's keyAtoms where the String Ref s is, if anywhere (keySet).
// tmp is its scratch; s is kept.
func (g *nativeGen) keySet(dst, s, tmp Reg) {
	a := g.a
	sizeKA := size("keyAtom")
	a.MovRR(dst, s)
	if keyAddrShift >= 3 {
		a.ShiftImm(Shr, dst, keyAddrShift-3, true)
	} else {
		a.ShiftImm(Shl, dst, 3-keyAddrShift, true)
	}
	a.MovImm(tmp, keySlotMul)
	a.Imul(dst, tmp)
	a.ShiftImm(Shr, dst, keySetShift, true)
	a.ShiftImm(Shl, dst, keyWaysLog+uint8(bits.TrailingZeros(uint(sizeKA))), true)
	a.Load(tmp, RDI, ncRT)
	a.LeaIdx(dst, tmp, dst, 1, rtRel(off("Runtime.keyAtoms")))
}

// keyFind moves set, the first entry of a set of keyAtoms (keySet), to
// the entry of the String Ref s, or goes to miss, set as it was, where
// none of the set's is (keyFind).
func (g *nativeGen) keyFind(set, s Reg, miss Label) {
	a := g.a
	sizeKA := size("keyAtom")
	offKAS := off("keyAtom.s")
	ways := 1 << keyWaysLog
	hit := make([]Label, ways)
	found := a.NewLabel()
	for w := range ways {
		hit[w] = a.NewLabel()
		a.CmpMem(s, set, int32(w)*sizeKA+offKAS, false)
		a.Jcc(CondE, hit[w])
	}
	a.Jmp(miss)
	for w := range ways {
		a.Bind(hit[w])
		if w > 0 {
			a.OpImm(Add, set, int32(w)*sizeKA, true)
		}
		if w < ways-1 {
			a.Jmp(found)
		}
	}
	a.Bind(found)
}

// keyIndex puts in RCX the index that the 8-byte string Value in R9 names:
// a flat or external ASCII string of up to nine digits, the first not 0
// but in "0" itself -- the canonical form of an array index, whose
// property key is that index, as a for-in's key is -- read digit by digit,
// so that the answer depends on the string's text alone, never on where it
// lies (keyAtoms is by address). Anything else exits. RDX, R8 and R9 are
// its scratch; RSI and RAX are kept.
func (g *nativeGen) keyIndex() {
	a := g.a
	extStr, havePtr, digits, loop := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	g.checkTagRef(R8, R9, RCX, ncStrBits, g.exit)
	a.Op(Test, R8, R8, false)
	a.Jcc(CondE, g.exit)
	g.refToPtr(R9, R8, RCX)
	a.LoadU32(RCX, R9, offStrLength)
	a.Op(Test, RCX, RCX, false)
	a.Jcc(CondE, g.exit)
	a.OpImm(Cmp, RCX, 9, false)
	a.Jcc(CondA, g.exit)
	a.LoadU8(RDX, R9, offHdrKind)
	a.OpImm(Cmp, RDX, int32(heapKindFlatASCII), false)
	a.Jcc(CondNE, extStr)
	a.Lea(R8, R9, heapStringHdrSize)
	a.Jmp(havePtr)
	a.Bind(extStr)
	a.OpImm(Cmp, RDX, int32(heapKindExternString), false)
	a.Jcc(CondNE, g.exit)
	a.LoadU16(RDX, R9, offHdrAux16)
	a.OpImm(And, RDX, int32(strFlagASCII), false)
	a.Jcc(CondE, g.exit)
	a.Load(R8, R9, offExternDataPtr)
	a.Bind(havePtr)
	// No leading zero but "0" itself.
	a.LoadU8(R9, R8, 0)
	a.OpImm(Cmp, R9, '0', false)
	a.Jcc(CondNE, digits)
	a.OpImm(Cmp, RCX, 1, false)
	a.Jcc(CondNE, g.exit)
	a.Bind(digits)
	a.Op(Xor, RDX, RDX, false)
	a.Bind(loop)
	a.LoadU8(R9, R8, 0)
	a.OpImm(Sub, R9, '0', true)
	a.OpImm(Cmp, R9, 9, true)
	a.Jcc(CondA, g.exit)
	a.LeaIdx(RDX, RDX, RDX, 4, 0)
	a.LeaIdx(RDX, R9, RDX, 2, 0)
	a.Lea(R8, R8, 1)
	a.OpImm(Sub, RCX, 1, true)
	a.Jcc(CondNE, loop)
	a.MovRR(RCX, RDX)
}
