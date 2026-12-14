package mir

import (
	"math/bits"

	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// A registerEdge is one phi input in a register, its weight and, during
// exchange, the next edge of each of its ends' components (1 plus the
// index of the end in the list of edges' ends).
type registerEdge struct {
	phi, input, weight int32
	next               [2]int32
}

// coalesceRegs removes phi moves the scan's hints left between registers.
// The spans of the values in two registers fall into components: a span
// overlapping one in a component belongs to it. Within a component the
// two register names may be exchanged without changing any interference,
// including a split, a loop budget or a dying two-address operand.
// Between components a phi move can disappear. Try the register pairs
// with the most to gain, at most six of each class.
func (c *core) coalesceRegs(all []*interval, inOrder []bool, most int) {
	if most == 0 || most > 1<<18 {
		// most bounds the edges and their total weight fits in an int32.
		return
	}
	var costs [2][]int32
	var pairs [2][]int
	var smallPairs [2][16]int
	for k := range pairs {
		pairs[k] = smallPairs[k][:0]
	}
	masks := c.loopMasks()
	n := 0
	walk := func(visit func(phi, input, weight, class int)) {
		for _, b := range c.order {
			for _, p := range b.Values {
				if p.Op != ssa.OpPhi {
					break
				}
				if !c.hasLoc[p.ID] || c.locs[p.ID].reg < 0 {
					continue
				}
				for i, a := range p.Args {
					if a == p || !inOrder[b.Preds[i].ID] || !c.hasLoc[a.ID] || c.locs[a.ID].reg < 0 || isFloat(a) != isFloat(p) {
						continue
					}
					w := edgeWeights[min(3, bits.OnesCount64(masks[b.ID]&masks[b.Preds[i].ID]))]
					visit(p.ID, a.ID, w, b2i(isFloat(p)))
				}
			}
		}
	}
	walk(func(p, a, w, k int) {
		n++
		x, y := c.locs[p].reg, c.locs[a].reg
		if x == y {
			return
		}
		// Both architectures have at most 32 registers of either class.
		key := min(x, y)*32 + max(x, y)
		if costs[k] == nil {
			costs[k] = c.int32s(32 * 32)
		}
		if costs[k][key] == 0 {
			pairs[k] = append(pairs[k], key)
		}
		costs[k][key] += int32(w)
	})
	if n == 0 || len(pairs[0])+len(pairs[1]) == 0 {
		return
	}
	var edges []registerEdge
	if c.ws != nil {
		edges = c.ws.regEdges.Make(n)
	} else {
		edges = make([]registerEdge, n)
	}
	i := 0
	walk(func(p, a, w, _ int) {
		edges[i] = registerEdge{phi: int32(p), input: int32(a), weight: int32(w)}
		i++
	})
	spans := c.registerSpans(all)
	groups := c.int32s(len(c.locs))
	heads, gains := c.int32s(len(all)+1), c.int32s(len(all)+1)
	for k, pool := range pairs {
		for range min(len(pool), 6) {
			best := 0
			for i, pair := range pool {
				if costs[k][pair] > costs[k][pool[best]] {
					best = i
				}
			}
			pair := pool[best]
			pool[best] = pool[len(pool)-1]
			pool = pool[:len(pool)-1]
			c.exchangeRegs(all, &spans, edges, groups, heads, gains, k, pair/32, pair%32)
		}
	}
}

// registerSpans indexes intervals by class and physical register. Each
// chain follows the scan's order, including its order at equal starts.
// An exchange rebuilds just the two chains whose names can have changed.
type registerSpans struct {
	head [2][32]int32
	next []int32
}

func (c *core) registerSpans(all []*interval) registerSpans {
	s := registerSpans{next: c.int32s(len(all))}
	for i := len(all) - 1; i >= 0; i-- {
		v := all[i].v
		if r := c.locs[v.ID].reg; r >= 0 {
			h := &s.head[b2i(isFloat(v))][r]
			s.next[i], *h = *h, int32(i+1)
		}
	}
	return s
}

// takeRange returns the next interval of the two registers in scan order.
func (s *registerSpans) takeRange(a, b *int32) int32 {
	first := a
	if *a == 0 || *b != 0 && *b < *a {
		first = b
	}
	i := *first - 1
	*first = s.next[i]
	return i
}

func (c *core) exchangeRegs(all []*interval, spans *registerSpans, edges []registerEdge, groups, heads, gains []int32, class, x, y int) {
	from, to := spans.head[class][x], spans.head[class][y]
	if from == 0 || to == 0 {
		return
	}
	n, last := int32(0), -1
	for a, b := from, to; a != 0 || b != 0; {
		it := all[spans.takeRange(&a, &b)]
		c.steps++
		id := it.v.ID
		if it.start > last {
			n++
			heads[n], gains[n] = 0, 0
		}
		last = max(last, it.end)
		groups[id] = n
	}
	if n < 2 {
		for a, b := from, to; a != 0 || b != 0; {
			groups[all[spans.takeRange(&a, &b)].v.ID] = 0
		}
		return
	}
	c.steps += len(edges) + int(n)
	// Each group's gain counts the moves it would remove less those it
	// would introduce. Keep the edges at both ends so that accepting an
	// exchange can update the gains of its neighbours.
	for i := range edges {
		e := &edges[i]
		a, b := groups[e.phi], groups[e.input]
		if a == 0 || b == 0 || a == b {
			continue
		}
		w := e.weight
		if c.locs[e.phi].reg == c.locs[e.input].reg {
			w = -w
		}
		gains[a] += w
		gains[b] += w
		e.next[0], heads[a] = heads[a], int32(2*i+1)
		e.next[1], heads[b] = heads[b], int32(2*i+2)
	}
	for g := int32(1); g <= n; g++ {
		if gains[g] <= 0 {
			continue
		}
		for h := heads[g]; h != 0; {
			c.steps++
			end := h - 1
			e := &edges[end/2]
			h = e.next[end%2]
			other := groups[e.input]
			if end%2 != 0 {
				other = groups[e.phi]
			}
			if other <= g {
				continue
			}
			w := 2 * e.weight
			if c.locs[e.phi].reg == c.locs[e.input].reg {
				w = -w
			}
			gains[other] -= w
		}
	}
	tailX, tailY := &spans.head[class][x], &spans.head[class][y]
	for a, b := from, to; a != 0 || b != 0; {
		i := spans.takeRange(&a, &b)
		id := all[i].v.ID
		c.steps++
		r := c.locs[id].reg
		if gains[groups[id]] > 0 {
			r = x + y - r
			c.locs[id].reg = r
		}
		groups[id] = 0
		if r == x {
			*tailX, tailX = i+1, &spans.next[i]
		} else {
			*tailY, tailY = i+1, &spans.next[i]
		}
	}
	*tailX, *tailY = 0, 0
}
