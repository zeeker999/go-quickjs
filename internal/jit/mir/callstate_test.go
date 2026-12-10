package mir

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// TestCallStateMetadata verifies that callState, exitSource, and goArgOf
// describe stable frame slots, keep cells, and stable shadow phis via
// metadata (ExitSlotWord, ExitKeepAddr, ExitKeepWord, CallRecord.Shadow,
// GoRefKeep) rather than forcing hot-path stores or register allocations
// for OpCallCell / OpKeep.
func TestCallStateMetadata(t *testing.T) {
	t.Parallel()
	f := &ssa.Func{FrameLocals: 6, ThisSlot: -1, Locals: 6, StackSize: 4, Keeps: 3}
	var all []*ssa.Value
	val := func(op ssa.Op, typ ssa.Type, aux int, args ...*ssa.Value) *ssa.Value {
		v := &ssa.Value{ID: len(all), Op: op, Type: typ, Aux: aux, Args: args, Index: -1}
		all = append(all, v)
		return v
	}

	// Stable slot load (slot 1).
	ld := val(ssa.OpLoadSlot, ssa.Tagged, 1)
	// Earlier call writing keep cell 0 and its OpCallCell / OpKept.
	c1 := val(ssa.OpCall, ssa.Tagged, 0)
	c1.Index = 0
	c1.IC = &ssa.InlineCache{Calls: []*ssa.CallSite{{}}}
	cc1 := val(ssa.OpCallCell, ssa.Source, 0, c1)
	k1 := val(ssa.OpKept, ssa.Tagged, 0, cc1, c1)
	k1.Shadow = cc1
	// Keep writing keep cell 1 and its OpKept.
	kp := val(ssa.OpKeep, ssa.Source, 0, ld)
	kp.Index = 1
	k2 := val(ssa.OpKept, ssa.Tagged, 0, kp, ld)
	k2.Shadow = kp
	// Current native call writing keep cell 2.
	c2 := val(ssa.OpCall, ssa.Tagged, 0)
	c2.Index = 2
	c2.IC = &ssa.InlineCache{Calls: []*ssa.CallSite{{}}}

	c := &core{
		f:      f,
		hasLoc: make([]bool, len(all)),
		locs:   make([]loc, len(all)),
		lazy:   make([]bool, len(all)),
	}

	// exitSource describes both OpKeep and OpCallCell via ExitKeepAddr.
	if loc, ok := c.exitSource(kp); !ok || loc != (abi.ExitLoc{Kind: abi.ExitKeepAddr, N: 1}) {
		t.Fatalf("exitSource(OpKeep) = %+v, %v; want ExitKeepAddr(1)", loc, ok)
	}
	if loc, ok := c.exitSource(cc1); !ok || loc != (abi.ExitLoc{Kind: abi.ExitKeepAddr, N: 0}) {
		t.Fatalf("exitSource(OpCallCell) = %+v, %v; want ExitKeepAddr(0)", loc, ok)
	}

	// callWord describes stable OpLoadSlot via ExitSlotWord and kept values
	// via ExitKeepWord (while refusing the call's own keep cell).
	if loc, ok := c.callWord(ld, nil, c2.Index); !ok || loc != (abi.ExitLoc{Kind: abi.ExitSlotWord, N: 1}) {
		t.Fatalf("callWord(OpLoadSlot) = %+v, %v; want ExitSlotWord(1)", loc, ok)
	}
	if loc, ok := c.callWord(k1, nil, c2.Index); !ok || loc != (abi.ExitLoc{Kind: abi.ExitKeepWord, N: 0}) {
		t.Fatalf("callWord(OpKept/OpCallCell) = %+v, %v; want ExitKeepWord(0)", loc, ok)
	}
	if loc, ok := c.callWord(k2, nil, c2.Index); !ok || loc != (abi.ExitLoc{Kind: abi.ExitKeepWord, N: 1}) {
		t.Fatalf("callWord(OpKept/OpKeep) = %+v, %v; want ExitKeepWord(1)", loc, ok)
	}
	if loc, ok := c.callWord(k1, nil, 0); ok {
		t.Fatalf("callWord allowed call's own keep cell: %+v", loc)
	}

	// callShadow describes OpCallCell, OpKeep, OpConstSource, and OpPhi of
	// stable shadows without forcing Context.RecordRef writes.
	if sh, ok := c.callShadow(cc1, c2.Index, nil); !ok || sh != (abi.ExitLoc{Kind: abi.ExitKeepAddr, N: 0}) {
		t.Fatalf("callShadow(OpCallCell) = %+v, %v; want ExitKeepAddr(0)", sh, ok)
	}
	if sh, ok := c.callShadow(kp, c2.Index, nil); !ok || sh != (abi.ExitLoc{Kind: abi.ExitKeepAddr, N: 1}) {
		t.Fatalf("callShadow(OpKeep) = %+v, %v; want ExitKeepAddr(1)", sh, ok)
	}
	if sh, ok := c.callShadow(kp, 1, nil); ok {
		t.Fatalf("callShadow allowed call's own keep cell: %+v", sh)
	}
	csNone := val(ssa.OpConstSource, ssa.Source, -1)
	if sh, ok := c.callShadow(csNone, c2.Index, nil); !ok || sh != (abi.ExitLoc{Kind: abi.ExitConst, N: -1}) {
		t.Fatalf("callShadow(ConstSource(-1)) = %+v, %v; want ExitConst(-1)", sh, ok)
	}
	csSlot := val(ssa.OpConstSource, ssa.Source, 2)
	if sh, ok := c.callShadow(csSlot, c2.Index, nil); !ok || sh != (abi.ExitLoc{Kind: abi.ExitSlotAddr, N: 2}) {
		t.Fatalf("callShadow(ConstSource(2)) = %+v, %v; want ExitSlotAddr(2)", sh, ok)
	}
	shPhi := val(ssa.OpPhi, ssa.Source, 0, csSlot, kp)
	c.hasLoc = append(c.hasLoc, false, false, true)
	c.locs = append(c.locs, loc{}, loc{}, loc{reg: -1, spill: 7})
	c.lazy = append(c.lazy, false, false, false)
	if sh, ok := c.callShadow(shPhi, c2.Index, nil); !ok || sh != (abi.ExitLoc{Kind: abi.ExitSpill, N: 7}) {
		t.Fatalf("callShadow(stable shadow phi) = %+v, %v; want ExitSpill(7)", sh, ok)
	}
	// A shadow phi that can point to a mutable property cell is not stable.
	propCell := val(ssa.OpPropCell, ssa.Source, 0)
	badPhi := val(ssa.OpPhi, ssa.Source, 0, csSlot, propCell)
	c.hasLoc = append(c.hasLoc, false, true)
	c.locs = append(c.locs, loc{}, loc{reg: -1, spill: 8})
	c.lazy = append(c.lazy, false, false)
	if sh, ok := c.callShadow(badPhi, c2.Index, nil); ok {
		t.Fatalf("callShadow accepted mutable OpPropCell phi: %+v", sh)
	}

	// goArgOf maps ExitKeepAddr to GoRefKeep.
	c.hasLoc[k2.ID] = true
	c.locs[k2.ID] = loc{reg: 3, spill: -1}
	arg, ok := c.goArgOf(k2)
	if !ok || arg.Ref != abi.GoRefKeep || arg.From != 1 {
		t.Fatalf("goArgOf(OpKept/OpKeep) = %+v, %v; want GoRefKeep(1)", arg, ok)
	}
}
