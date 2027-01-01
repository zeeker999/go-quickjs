package mir

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

func TestReceiverAddressUse(t *testing.T) {
	t.Parallel()
	obj := &ssa.Value{Op: ssa.OpObjectOf}
	v := &ssa.Value{Op: ssa.OpPropWrite, Args: []*ssa.Value{obj, {Op: ssa.OpConst}}}
	v.Const.Bits = 0x1000
	if !addressUse(v, obj) {
		t.Fatal("fixed store lost its receiver address")
	}
	// A store with a fixed slot can also add the property on a miss.
	add := &ssa.PropertyAdd{From: 0x2000, Next: 0x1000}
	v.IC = &ssa.InlineCache{Add: add}
	if addressUse(v, obj) {
		t.Fatal("store with a transition needs the Ref")
	}
	v.IC = &ssa.InlineCache{Adds: []*ssa.PropertyAdd{add}}
	if addressUse(v, obj) {
		t.Fatal("store with alternative transitions needs the Ref")
	}
	v.Op, v.IC = ssa.OpPropCell, &ssa.InlineCache{Try: true}
	if addressUse(v, obj) {
		t.Fatal("property fallback needs the Ref")
	}
}

// A virtual receiver has no address or shape operand. Its holder
// still needs a single adjacent load before it can supply the word.
func TestPairedHolderLoad(t *testing.T) {
	t.Parallel()
	cell := &ssa.Value{Op: ssa.OpHolderCell}
	load := &ssa.Value{Op: ssa.OpLoadCell, Args: []*ssa.Value{cell}, Shadow: cell}
	values := []*ssa.Value{cell, load}
	if !pairedPropertyLoad(values, []int32{1}) {
		t.Fatal("the holder's own load did not pair")
	}
	if pairedPropertyLoad(values, []int32{2}) {
		t.Fatal("another use needs the address")
	}
	load.Shadow = nil
	if pairedPropertyLoad(values, []int32{1}) {
		t.Fatal("paired a load without its source")
	}
}
