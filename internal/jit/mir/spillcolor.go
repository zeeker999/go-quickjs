package mir

import "math/bits"

// colorSpills packs the scan's slots before the call-save slots are
// assigned. Values already sharing a slot retain that sharing, so a phi
// edge without a move never gains one. A slot occupies its definitions'
// ranges within their blocks, through blocks they cross and up to their
// last use in each block where they die. Disjoint rows can share a slot.
func (c *core) colorSpills(slots int, rec []useRec, xuses []xuse, live blockSets, start, end []int, count int) int {
	if slots < 2 {
		return slots
	}
	// At most 2048 position bits per slot. A larger function combines
	// adjacent positions: overlap in a bucket keeps the slots apart.
	shift := max(0, bits.Len(uint(count-1))-11)
	words := 1 + ((count-1)>>shift)/64
	work := 8 * (len(rec) + len(c.order))
	if slots > work/words || slots > 1<<16/words {
		return slots
	}
	if int64(slots)*int64(slots-1)/2 >= int64(work) && c.spillPressure(slots, rec, end, count, work) {
		return slots
	}
	// Count the liveness and colour probes in the scan phase too.
	budget := work
	defer func() { c.steps += budget - work }()
	occupied := c.words(slots * words)
	// Edge moves name spill locations by register class (locKey).
	// Keep each physical slot in one class across the edge.
	floating := c.bools(slots)
	mark := func(slot, from, to int) {
		first, last := from>>shift, to>>shift
		a, b := first>>6, last>>6
		row := occupied[slot*words:]
		left, right := ^uint64(0)<<(first&63), ^uint64(0)>>(63-(last&63))
		if a == b {
			row[a] |= left & right
			return
		}
		row[a] |= left
		c.steps += b - a - 1
		for w := a + 1; w < b; w++ {
			row[w] = ^uint64(0)
		}
		row[b] |= right
	}
	// A dense live set numbers just the cross-block values. Only a
	// spill live at both ends of a block occupies the whole block.
	var across valueSet
	if live.words != 0 {
		across = c.words(live.words)
		for i, id := range live.ids {
			if c.hasLoc[id] && c.locs[id].spill >= 0 {
				across.add(i)
			}
		}
	}
	for _, b := range c.order {
		for _, v := range b.Values {
			if !c.hasLoc[v.ID] {
				continue
			}
			slot := c.locs[v.ID].spill
			if slot < 0 {
				continue
			}
			floating[slot] = isFloat(v)
			r := rec[v.ID]
			last := min(end[b.ID], int(r.end))
			if r.xhead != 0 && live.has(b.ID, v.ID, true) {
				last = end[b.ID]
			}
			mark(slot, int(r.start), last)
			for h := r.xhead; h != 0; {
				c.steps++
				u := xuses[h-1]
				mark(slot, start[u.bid], int(u.at))
				h = u.next
			}
		}
		if across != nil {
			row := live.rows[2*b.ID*live.words:]
			for i, mask := range across {
				w := row[i]
				// Keep the colouring budget independent of the set's
				// representation. A probe counted each live-in before.
				work -= bits.OnesCount64(w)
				if work <= 0 {
					work = 0
					return slots
				}
				for w &= row[live.words+i] & mask; w != 0; w &= w - 1 {
					id := live.ids[i*64+bits.TrailingZeros64(w)]
					mark(c.locs[id].spill, start[b.ID], end[b.ID])
				}
			}
		} else {
			live.eachIn(b.ID, func(id int) bool {
				if slot := c.locs[id].spill; c.hasLoc[id] && slot >= 0 && live.has(b.ID, id, true) {
					mark(slot, start[b.ID], end[b.ID])
				}
				work--
				return work > 0
			})
		}
		if work <= 0 {
			return slots
		}
	}
	colors := c.ints(slots)
	used := 0
	for slot := range slots {
		row := occupied[slot*words : (slot+1)*words]
		color := 0
		for ; color < used; color++ {
			work--
			if work <= 0 {
				return slots
			}
			if floating[color] != floating[slot] {
				continue
			}
			other := occupied[color*words:]
			overlap := false
			for i, w := range row {
				work--
				if other[i]&w != 0 {
					overlap = true
					break
				}
			}
			if work <= 0 {
				return slots
			}
			if !overlap {
				for i, w := range row {
					other[i] |= w
				}
				break
			}
		}
		if color == used {
			copy(occupied[color*words:], row)
			floating[color] = floating[slot]
			used++
		}
		colors[slot] = color
	}
	if used < slots {
		for i := range c.locs {
			if c.hasLoc[i] && c.locs[i].spill >= 0 {
				c.locs[i].spill = colors[c.locs[i].spill]
			}
		}
	}
	return used
}

// spillPressure tests the colouring work bound before allocating its
// rows. Count one local live range per scan slot at sampled positions.
// A position shared by k slots needs at least k colours and therefore
// k*(k-1)/2 failed colour probes. Sampling may miss a crowded position;
// it only rejects a colouring that would exhaust the existing budget.
func (c *core) spillPressure(slots int, rec []useRec, end []int, count, work int) bool {
	const stride = 16
	seen := c.bools(slots)
	delta := c.int32s(2 + count/stride)
	for _, b := range c.order {
		c.steps += len(b.Values)
		for _, v := range b.Values {
			s := c.locs[v.ID].spill
			if !c.hasLoc[v.ID] || s < 0 || seen[s] {
				continue
			}
			r := rec[v.ID]
			first, last := (int(r.start)+stride-1)/stride, min(int(r.end), end[b.ID])/stride
			if first <= last {
				delta[first]++
				delta[last+1]--
				seen[s] = true
			}
		}
	}
	var active int64
	for _, d := range delta {
		c.steps++
		active += int64(d)
		if active*(active-1)/2 >= int64(work) {
			return true
		}
	}
	return false
}
