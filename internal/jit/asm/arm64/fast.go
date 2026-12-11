package arm64

// Fused cold-stub emitters for Unpooled arm64 code (with direct fallbacks
// when pooled, near buffer capacity, or past reach). They emit the exact
// same instruction words as the individual assembler calls while resolving
// already-bound labels eagerly in a single buffer/fixup room check.

// emitAdrOrFix writes ADR dst, l into buf[bi] when Unpooled and bound within
// nearReach, else appends a fixAdrJump fixup. Caller verified cap(buf) and
// cap(fixups) have room and a.Unpooled && a.narrow == 0.
func (a *Asm) emitAdrFast(dst Reg, l Label, bi int) uint32 {
	w := uint32(0x10000000) | uint32(dst)
	if to := int(a.labels[l]); to >= 0 {
		if d := to - bi; d >= -nearReach {
			return w | (uint32(d)&(1<<19-1))<<5
		}
	}
	fi := len(a.fixups)
	a.fixups = a.fixups[:fi+1]
	a.fixups[fi] = fixup{int32(bi), int32(l), fixAdrJump}
	return w
}

// emitBFast writes B l into buf[bi] when Unpooled and bound within nearReach,
// else appends a fixB fixup.
func (a *Asm) emitBFast(l Label, bi int) uint32 {
	if to := int(a.labels[l]); to >= 0 {
		if d := to - bi; d >= -nearReach {
			return 0x14000000 | uint32(d)&(1<<26-1)
		}
	}
	fi := len(a.fixups)
	a.fixups = a.fixups[:fi+1]
	a.fixups[fi] = fixup{int32(bi), int32(l), fixB}
	return 0x14000000
}

// EmitStubLink emits AdrJump(lnk, back) followed by B(to).
func (a *Asm) EmitStubLink(lnk Reg, back, to Label) {
	bi := len(a.buf)
	if a.Unpooled && a.narrow == 0 && cap(a.buf)-bi >= 2 && cap(a.fixups)-len(a.fixups) >= 2 {
		w0 := a.emitAdrFast(lnk, back, bi)
		w1 := a.emitBFast(to, bi+1)
		b := a.buf[:bi+2]
		b[bi], b[bi+1] = w0, w1
		a.buf = b
		return
	}
	a.AdrJump(lnk, back)
	a.B(to)
}

// EmitStubImm emits MOVZ dst, #imm, AdrJump(lnk, back), and B(to).
func (a *Asm) EmitStubImm(dst, lnk Reg, imm uint16, back, to Label) {
	bi := len(a.buf)
	if a.Unpooled && a.narrow == 0 && cap(a.buf)-bi >= 3 && cap(a.fixups)-len(a.fixups) >= 2 {
		w0 := 0xD2800000 | uint32(imm)<<5 | uint32(dst)
		w1 := a.emitAdrFast(lnk, back, bi+1)
		w2 := a.emitBFast(to, bi+2)
		b := a.buf[:bi+3]
		b[bi], b[bi+1], b[bi+2] = w0, w1, w2
		a.buf = b
		return
	}
	a.Word(0xD2800000 | uint32(imm)<<5 | uint32(dst))
	a.AdrJump(lnk, back)
	a.B(to)
}

// EmitStubMiss emits MOVZ dst, #imm followed by B(to).
func (a *Asm) EmitStubMiss(dst Reg, imm uint16, to Label) {
	bi := len(a.buf)
	if a.Unpooled && a.narrow == 0 && cap(a.buf)-bi >= 2 && cap(a.fixups)-len(a.fixups) >= 1 {
		w0 := 0xD2800000 | uint32(imm)<<5 | uint32(dst)
		w1 := a.emitBFast(to, bi+1)
		b := a.buf[:bi+2]
		b[bi], b[bi+1] = w0, w1
		a.buf = b
		return
	}
	a.Word(0xD2800000 | uint32(imm)<<5 | uint32(dst))
	a.B(to)
}

// EmitRoutine2 emits AdrJump(lnk, l1), AdrJump(r2, l2), and B(to).
func (a *Asm) EmitRoutine2(lnk, r2 Reg, l1, l2, to Label) {
	bi := len(a.buf)
	if a.Unpooled && a.narrow == 0 && cap(a.buf)-bi >= 3 && cap(a.fixups)-len(a.fixups) >= 3 {
		w0 := a.emitAdrFast(lnk, l1, bi)
		w1 := a.emitAdrFast(r2, l2, bi+1)
		w2 := a.emitBFast(to, bi+2)
		b := a.buf[:bi+3]
		b[bi], b[bi+1], b[bi+2] = w0, w1, w2
		a.buf = b
		return
	}
	a.AdrJump(lnk, l1)
	a.AdrJump(r2, l2)
	a.B(to)
}

// EmitStubStoreAt emits AddImm(r0, r0, 8, true), Load(r6, r0, 0),
// Cmp(r4, r6, true), BCond(EQ, back), MovRR(r1, r4), AdrJump(lnk, back),
// and B(to).
func (a *Asm) EmitStubStoreAt(r0, r1, r4, r6, lnk Reg, back, to Label) {
	bi := len(a.buf)
	if a.Unpooled && a.narrow == 0 && cap(a.buf)-bi >= 7 && cap(a.fixups)-len(a.fixups) >= 3 {
		w0 := uint32(0x91000000) | 8<<10 | uint32(r0)<<5 | uint32(r0)
		w1 := uint32(0xF9400000) | uint32(r0)<<5 | uint32(r6)
		w2 := uint32(0xEB00001F) | uint32(r6)<<16 | uint32(r4)<<5
		w3 := uint32(0x54000000) | uint32(EQ)
		if bto := int(a.labels[back]); bto >= 0 && bto-(bi+3) >= -nearReach {
			w3 |= (uint32(bto-(bi+3)) & (1<<19 - 1)) << 5
		} else {
			fi := len(a.fixups)
			a.fixups = a.fixups[:fi+1]
			a.fixups[fi] = fixup{int32(bi + 3), int32(back), fixCond}
		}
		w4 := uint32(0xAA0003E0) | uint32(r4)<<16 | uint32(r1)
		w5 := a.emitAdrFast(lnk, back, bi+5)
		w6 := a.emitBFast(to, bi+6)
		b := a.buf[:bi+7]
		b[bi], b[bi+1], b[bi+2], b[bi+3], b[bi+4], b[bi+5], b[bi+6] = w0, w1, w2, w3, w4, w5, w6
		a.buf = b
		return
	}
	a.AddImm(r0, r0, 8, true)
	a.Load(r6, r0, 0)
	a.Cmp(r4, r6, true)
	a.BCond(EQ, back)
	a.MovRR(r1, r4)
	a.AdrJump(lnk, back)
	a.B(to)
}

// EmitStoreNumPtr emits Store(base, off, num), Cbnz(wbf, marking, false),
// Store(base, off+8, ptr), and Bind(done) in a single capacity check for
// Unpooled code with a scaled 12-bit offset.
func (a *Asm) EmitStoreNumPtr(base, num, ptr, wbf Reg, off int32, marking, done Label) {
	bi := len(a.buf)
	if a.Unpooled && a.narrow == 0 && off >= 0 && off+8 < 8*4096 && off&7 == 0 &&
		cap(a.buf)-bi >= 3 && cap(a.fixups)-len(a.fixups) >= 1 {
		uoff := uint32(off) >> 3
		w0 := uint32(0xF9000000) | uoff<<10 | uint32(base)<<5 | uint32(num)
		w1 := uint32(0x35000000) | uint32(wbf)
		if mto := int(a.labels[marking]); mto >= 0 && mto-(bi+1) >= -nearReach {
			w1 |= (uint32(mto-(bi+1)) & (1<<19 - 1)) << 5
		} else {
			fi := len(a.fixups)
			a.fixups = a.fixups[:fi+1]
			a.fixups[fi] = fixup{int32(bi + 1), int32(marking), fixCond}
		}
		w2 := uint32(0xF9000000) | (uoff+1)<<10 | uint32(base)<<5 | uint32(ptr)
		b := a.buf[:bi+3]
		b[bi], b[bi+1], b[bi+2] = w0, w1, w2
		a.buf = b
		if a.labels[done] >= 0 {
			panic("arm64: label bound twice")
		}
		a.labels[done] = int32(bi + 3)
		return
	}
	a.Store(base, off, num)
	a.Cbnz(wbf, marking, false)
	a.Store(base, off+8, ptr)
	a.Bind(done)
}
