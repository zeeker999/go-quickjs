package mir

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

func TestSpillColorHoles(t *testing.T) {
	t.Parallel()
	var blocks [3]ssa.Block
	var c core
	for i := range blocks {
		blocks[i].ID = i
		c.order = append(c.order, &blocks[i])
	}
	blocks[0].Succs = []*ssa.Block{&blocks[1], &blocks[2]}
	blocks[1].Preds = []*ssa.Block{&blocks[0]}
	blocks[2].Preds = []*ssa.Block{&blocks[0]}
	// v0 is used on the edge to b2 and again in b2. v1 lives only
	// in b1 and fits v0's hole. v2 has a different register class,
	// which has its own move schedule on an edge. v3 overlaps v0.
	// v4 starts after their last uses in b2 and can share v0's slot.
	types := []ssa.Type{ssa.Int32, ssa.Int32, ssa.Float64, ssa.Int32, ssa.Int32}
	defs := []int{0, 1, 1, 2, 2}
	rec := make([]useRec, len(types))
	for i, typ := range types {
		b := &blocks[defs[i]]
		v := &ssa.Value{ID: i, Type: typ, Block: b}
		b.Values = append(b.Values, v)
		c.locs = append(c.locs, loc{reg: -1, spill: i})
		c.hasLoc = append(c.hasLoc, true)
		rec[i] = useRec{def: int32(b.ID + 1), start: int32(10*b.ID + 1), end: int32(10*b.ID + 3)}
	}
	rec[0].xhead, rec[0].end = 1, 24
	rec[4].start, rec[4].end = 25, 28
	xuses := []xuse{{bid: 2, at: 24}}
	start, end := []int{0, 10, 20}, []int{9, 19, 29}
	_, _, live := c.blockLiveness(rec, xuses, []bool{true, true, true}, start, end, 3)
	n := c.colorSpills(5, rec, xuses, live, start, end, 30)
	if n != 3 || c.locs[4] != c.locs[0] || c.locs[0] != c.locs[1] || c.locs[0] == c.locs[2] || c.locs[0] == c.locs[3] || c.locs[2] == c.locs[3] {
		t.Fatalf("got %d slots, locations %v", n, c.locs)
	}
}
