package arm64

import (
	"bytes"
	"testing"
)

func TestFastStubs(t *testing.T) {
	t.Parallel()
	const (
		x1  = Reg(1)
		x4  = Reg(4)
		x6  = Reg(6)
		x30 = Reg(30)
	)
	for _, unpooled := range []bool{true, false} {
		var x, y Asm
		x.Unpooled, y.Unpooled = unpooled, unpooled
		x.Reserve(256, 8, 16)
		y.Reserve(256, 8, 16)
		xl1, xl2, xl3 := x.NewLabel(), x.NewLabel(), x.NewLabel()
		yl1, yl2, yl3 := y.NewLabel(), y.NewLabel(), y.NewLabel()

		// Bind l1 behind, keep l2/l3 forward.
		x.Bind(xl1)
		x.Word(nop)
		y.Bind(yl1)
		y.Word(nop)

		// EmitStubLink (bound back, unbound to)
		x.AdrJump(x30, xl1)
		x.B(xl2)
		y.EmitStubLink(x30, yl1, yl2)

		// EmitStubImm (bound back, bound to)
		x.Word(0xD2800000 | uint32(0x123)<<5 | uint32(X0))
		x.AdrJump(x30, xl1)
		x.B(xl1)
		y.EmitStubImm(X0, x30, 0x123, yl1, yl1)

		// EmitStubMiss (unbound to)
		x.Word(0xD2800000 | uint32(0x456)<<5 | uint32(x1))
		x.B(xl3)
		y.EmitStubMiss(x1, 0x456, yl3)

		// EmitRoutine2 (bound l1, unbound l2, unbound to)
		x.AdrJump(x30, xl1)
		x.AdrJump(X0, xl2)
		x.B(xl3)
		y.EmitRoutine2(x30, X0, yl1, yl2, yl3)

		// EmitStubStoreAt (bound back, unbound to) and (unbound back, bound to)
		for _, pair := range [][2]Label{{xl1, xl2}, {xl2, xl1}} {
			x.AddImm(X0, X0, 8, true)
			x.Load(x6, X0, 0)
			x.Cmp(x4, x6, true)
			x.BCond(EQ, pair[0])
			x.MovRR(x1, x4)
			x.AdrJump(x30, pair[0])
			x.B(pair[1])
		}
		y.EmitStubStoreAt(X0, x1, x4, x6, x30, yl1, yl2)
		y.EmitStubStoreAt(X0, x1, x4, x6, x30, yl2, yl1)

		// EmitStoreNumPtr (unbound marking)
		xd, yd := x.NewLabel(), y.NewLabel()
		x.Store(X0, 48, x4)
		x.Cbnz(x6, xl3, false)
		x.Store(X0, 56, x1)
		x.Bind(xd)
		y.EmitStoreNumPtr(X0, x4, x1, x6, 48, yl3, yd)

		// EmitEntry across word < 65536, hi-only, 32-bit, and >32-bit, bound/unbound.
		const ip = Reg(19)
		for _, w := range []uint64{0, 1, 0x1234, 0x12340000, 0x12345678, 0x123456789ABC} {
			for _, pair := range [][2]Label{{xl1, xl1}, {xl1, xl2}, {xl2, xl3}} {
				x.MovImm(ip, w)
				x.AdrJump(x1, pair[0])
				x.B(pair[1])
			}
			for _, pair := range [][2]Label{{yl1, yl1}, {yl1, yl2}, {yl2, yl3}} {
				y.EmitEntry(ip, x1, w, pair[0], pair[1])
			}
		}

		// EmitCCElem across at=0, <4096, shifted 12-bit, <65536, >=65536.
		const ctx = Reg(25)
		for _, at := range []uint64{0, 8, 4088, 4096, 8192, 4104, 65528, 65536, 100000} {
			x.Load(x4, ctx, 48)
			x.Load(x4, x4, 16)
			if at != 0 {
				x.AddImm(x4, x4, int64(at), true)
			}
			y.EmitCCElem(x4, ctx, 48, 16, at)
		}

		x.Bind(xl2)
		x.Word(nop)
		x.Bind(xl3)
		x.Word(nop)
		y.Bind(yl2)
		y.Word(nop)
		y.Bind(yl3)
		y.Word(nop)

		xb, err := x.Finish()
		if err != nil {
			t.Fatalf("unpooled=%v x.Finish: %v", unpooled, err)
		}
		yb, err := y.Finish()
		if err != nil {
			t.Fatalf("unpooled=%v y.Finish: %v", unpooled, err)
		}
		if !bytes.Equal(xb, yb) {
			t.Fatalf("unpooled=%v mismatch:\ngot  %x\nwant %x", unpooled, yb, xb)
		}
	}
}
