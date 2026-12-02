//go:build amd64

package baseline

import "github.com/go-quickjs/go-quickjs/internal/bytecode"

// ownedCall is the call w at pc made by the owned variant's handler i
// (owned.go): the block written back, the context's continuation and code
// past the call, RBX and RAX the instruction, and a jump to the handler;
// the continuation, cold, finishes the return there.
func (c *Compiler) ownedCall(pc int, w bytecode.RInstr, i int) {
	a := &c.a
	l := c.l
	c.endBlock()
	c.leader[pc+1] = true
	if at := c.countAddr(w); at != 0 {
		a.MovAddr(RCX, at)
		a.IncMem(RCX, 0)
	}
	cont := a.NewLabel()
	a.LeaLabel(RCX, cont)
	a.Store(RDI, l.CtxBLRet, RCX)
	a.LeaLabel(RCX, c.labels[pc+1])
	a.Store(RDI, l.CtxBLNext, RCX)
	a.MovAddr(RBX, uint64(c.t.CodeAddr)+uint64(pc)*8)
	a.MovAddr(RAX, uint64(w))
	a.MovAddr(RDX, l.Owned[i])
	a.JmpReg(RDX)
	c.later(func() {
		// The return: the caller's state by blCont, back at R14; the
		// value from the scratch into R[B]; the baseline table R13 again.
		back := a.NewLabel()
		a.Bind(cont)
		a.LeaLabel(R14, back)
		a.MovAddr(RDX, l.OwnedCont)
		a.JmpReg(RDX)
		a.Bind(back)
		a.Load(R9, RDI, l.CtxV0)
		c.storeValue(w.B(), l.CtxV1, RDI)
		a.MovAddr(R13, l.BLTable)
		a.Store(RDI, l.CtxTable, R13)
		a.Jmp(c.labels[pc+1])
	})
	c.stats.Owned++
}
