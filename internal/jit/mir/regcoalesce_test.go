package mir

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// Changing the first component removes its heavy edge to the second
// and adds a light edge to the third. Then the second must retain its
// name. Both occupants of the first component must exchange together.
func TestExchangeRegisterComponents(t *testing.T) {
	t.Parallel()
	values := []ssa.Value{{ID: 0}, {ID: 1}, {ID: 2}, {ID: 3}, {ID: 4}}
	all := []*interval{
		{v: &values[0], start: 0, end: 3},
		{v: &values[1], start: 2, end: 4},
		{v: &values[2], start: 5, end: 6},
		{v: &values[3], start: 8, end: 9},
		{v: &values[4], start: 0, end: 9},
	}
	c := &core{locs: []loc{{reg: 1}, {reg: 2}, {reg: 2}, {reg: 1}, {reg: 3}}}
	edges := []registerEdge{{phi: 2, input: 0, weight: 16}, {phi: 3, input: 0, weight: 1}}
	spans := c.registerSpans(all)
	c.exchangeRegs(all, &spans, edges, make([]int32, 5), make([]int32, 6), make([]int32, 6), 0, 1, 2)
	for id, want := range []int{2, 1, 2, 2, 3} {
		if got := c.locs[id].reg; got != want {
			t.Errorf("v%d in register %d, want %d", id, got, want)
		}
	}
}
