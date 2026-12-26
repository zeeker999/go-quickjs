package nativegen

import . "github.com/go-quickjs/go-quickjs/internal/jit/asm/arm64"

// keyedStore is amd64's: set_index's and define_index's store of a key
// string by the site's keyed store cache. The object pointer is in rS and
// the 8-byte key Value is in r9; the key's atom is kept in rK and the
// poly's count in rJ.
func (g *armGen) keyedStore() {
	a := g.a
	poly, loop, next, own, trans, done := a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel(), a.NewLabel()
	// The key (TagString Ref in r9), its atom in rK.
	a.Load(rT, rCtx, ncStrBits)
	a.Op(Eor, rT, r9, rT, true)
	a.ShiftImm(Lsr, rC, rT, 32, true)
	a.Cbnz(rC, g.exit, true)
	a.Cbz(rT, g.exit, false)
	a.MovRR32(r9, rT)
	g.keySet(r8, r9)
	g.keyFind(r8, r9, g.exit)
	a.LoadU8(rC, r8, off("keyAtom.none"))
	a.Cbnz(rC, g.exit, false)
	a.LoadU32(rK, r8, off("keyAtom.atom"))
	a.ShiftImm(Lsr, rC, rK, 31, false)
	a.Cbnz(rC, g.exit, false)
	// The site, Aux[pc]: &ic[Aux[pc]], in rC.
	a.Cbz(rIC, g.exit, true)
	a.Load(r8, rCtx, ncRC)
	a.Load(r8, r8, offRCAux)
	a.Cbz(r8, g.exit, true)
	a.Load(r9, rCtx, ncCodeBase)
	a.Op(Sub, rC, rIP, r9, true)
	a.ShiftImm(Lsr, rC, rC, 1, true)
	a.Op(Add, r8, r8, rC, true)
	a.LoadU32(rC, r8, 0)
	a.Cbz(rC, g.exit, false)
	a.MovImm(rT, uint64(sizePropCache))
	a.Mul(rC, rC, rT)
	a.Op(Add, rC, rC, rIC, true)
	// The object's shape recordID, in rD.
	a.LoadU32(rD, rS, offHdrAux32)
	a.Cbz(rD, g.exit, false)
	g.keyedEntry(own, trans, poly)
	// The poly's entries, their count left in rJ.
	a.Bind(poly)
	a.Load(r8, rC, offPCPoly)
	a.Cbz(r8, g.exit, true)
	a.LoadU8(rJ, r8, offPolyN)
	a.Cbz(rJ, g.exit, false)
	g.addMem(r8, rCtx, ncPolyEnt)
	a.MovRR(rC, r8)
	a.Bind(loop)
	g.keyedEntry(own, trans, next)
	a.Bind(next)
	a.AddImm(rC, rC, int64(sizePropCache), true)
	a.SubsImm(rJ, rJ, 1, true)
	a.BCond(NE, loop)
	a.B(g.exit)
	// An own slot: the value at idx, with StickyImmix propBarrier.
	a.Bind(own)
	g.regC(r8)
	a.Load(r9, r8, 0)           // val in r9
	a.LoadS32(r8, rC, offPCIdx) // idx in r8
	a.LoadU32(rT, rS, offObjVals)
	a.AddUxtw(rC, rCage, rT, 3)
	a.AddLsl(rC, rC, r8, 3)
	a.Store(rC, 0, r9)
	g.propBarrier(rS, r8, r9, done)
	a.Bind(done)
	g.next()
	// A transition: the value at the address in rD added.
	a.Bind(trans)
	g.regC(rD)
	g.addTransition()
}

// keyedEntry is amd64's: to own or trans where the entry at rC is of the
// object's shape recordID, in rD, and of the key whose atom is in rK, to
// miss otherwise. r8, r9 and rT are its scratch.
func (g *armGen) keyedEntry(own, trans, miss Label) {
	a := g.a
	ownKey := a.NewLabel()
	a.LoadU32(rT, rC, offPCShapeID)
	a.Cmp(rT, rD, false)
	a.BCond(NE, miss)
	a.Load(r8, rC, offPCNext)
	a.Cbz(r8, ownKey, true)
	g.cmpMem(r8, rCtx, ncSetterNx)
	a.BCond(EQ, miss)
	a.LoadU32(r9, r8, off("shape.key"))
	a.Cmp(r9, rK, false)
	a.BCond(EQ, trans)
	a.B(miss)
	a.Bind(ownKey)
	a.Load(r8, rC, offPCShape)
	a.Cbz(r8, miss, true)
	a.LoadS32(r9, rC, offPCIdx)
	a.Load(r8, r8, offShapeKeys)
	a.MovImm(rT, uint64(sizePropKey))
	a.Mul(r9, r9, rT)
	a.Op(Add, r8, r8, r9, true)
	a.LoadU32(r9, r8, offPKKey)
	a.Cmp(r9, rK, false)
	a.BCond(EQ, own)
	a.B(miss)
}
