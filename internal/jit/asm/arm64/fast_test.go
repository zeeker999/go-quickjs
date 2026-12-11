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
