package heap

import "unsafe"

// RememberOwner records an old engine-heap object in the remembered set.
// It is strictly non-collecting so it is safe to call from native stubs and
// bounded critical sections (H-31). If the remembered buffer is full and
// cannot grow, it sets sticky remSetOverflow = true so the next minor GC
// upgrades to a full major collection without losing any edge.
func (h *Heap) RememberOwner(owner Ref) {
	if owner == RefNull {
		return
	}
	hdr := h.Header(owner)
	if hdr.Flags&FlagLogged != 0 {
		return
	}
	hdr.Flags |= FlagLogged
	if len(h.remSet) < cap(h.remSet) {
		h.remSet = append(h.remSet, owner)
		return
	}
	if h.cfg.MaxRemSetEntries > 0 && len(h.remSet) >= h.cfg.MaxRemSetEntries {
		h.remSetOverflow = true
		return
	}
	newCap := cap(h.remSet) * 2
	if newCap < 256 {
		newCap = 256
	}
	if h.cfg.MaxRemSetEntries > 0 && newCap > h.cfg.MaxRemSetEntries {
		newCap = h.cfg.MaxRemSetEntries
	}
	if newCap <= len(h.remSet) {
		h.remSetOverflow = true
		return
	}
	next := make([]Ref, len(h.remSet), newCap)
	copy(next, h.remSet)
	h.remSet = append(next, owner)
}

// ObjectBarrier runs the generational write barrier on owner after storing a
// reference into one of owner's fixed slots, PropStore slots, or Go payload.
func (h *Heap) ObjectBarrier(owner Ref) {
	if owner == RefNull {
		return
	}
	if h.Header(owner).Flags&FlagLogged == 0 {
		h.RememberOwner(owner)
	}
}

// StoreSlot writes val into slotPtr belonging to owner and runs the object barrier.
func (h *Heap) StoreSlot(owner Ref, slotPtr *Value, val Value) {
	*slotPtr = val
	if val.IsHeapRef() {
		h.ObjectBarrier(owner)
	}
}

// StoreRef writes ref into refPtr belonging to owner and runs the object barrier.
func (h *Heap) StoreRef(owner Ref, refPtr *Ref, ref Ref) {
	*refPtr = ref
	if ref != RefNull {
		h.ObjectBarrier(owner)
	}
}

// StoreElem writes val into slot idx of a ValueArray or EphemeronTable and runs
// the element barrier (H-02, H-30, H-32, H-43). For a carded old store, it
// always marks the card for idx even when FlagLogged is already set.
func (h *Heap) StoreElem(store Ref, idx uint32, val Value) {
	hdr := h.ValueArrayHeader(store)
	slotPtr := h.ValueArraySlotPtr(store, idx)
	*slotPtr = val
	h.ElementBarrier(store, hdr, idx)
}

// ElementBarrierRef runs the carded/uncarded element barrier for slot idx of store.
func (h *Heap) ElementBarrierRef(store Ref, idx uint32) {
	if store == RefNull {
		return
	}
	h.ElementBarrier(store, h.ValueArrayHeader(store), idx)
}

// ElementBarrier runs the carded/uncarded element barrier for slot idx of store.
func (h *Heap) ElementBarrier(store Ref, hdr *ValueArrayHeader, idx uint32) {
	f := hdr.Flags
	if f&FlagCarded != 0 {
		if f&ColorMask == ColorYoung {
			return
		}
		h.markCard(store, hdr.AllocCap, idx)
		if f&FlagLogged == 0 {
			h.RememberOwner(store)
		}
		return
	}
	if f&FlagLogged == 0 {
		h.RememberOwner(store)
	}
}

// StoreElemRange runs the range element barrier for a bulk write to slots
// [startIdx, endIdx) of a ValueArray or EphemeronTable (H-30, H-32).
func (h *Heap) StoreElemRange(store Ref, startIdx, endIdx uint32) {
	if endIdx <= startIdx {
		return
	}
	hdr := h.ValueArrayHeader(store)
	f := hdr.Flags
	if f&FlagCarded != 0 {
		if f&ColorMask == ColorYoung {
			return
		}
		firstCard := startIdx >> CardShift
		lastCard := (endIdx - 1) >> CardShift
		cards := h.cardBytes(store, hdr.AllocCap)
		for k := firstCard; k <= lastCard; k++ {
			cards[k>>3] |= 1 << (k & 7)
		}
		if f&FlagLogged == 0 {
			h.RememberOwner(store)
		}
		return
	}
	if f&FlagLogged == 0 {
		h.RememberOwner(store)
	}
}

func (h *Heap) markCard(store Ref, allocCap, idx uint32) {
	k := idx >> CardShift
	cards := h.cardBytes(store, allocCap)
	cards[k>>3] |= 1 << (k & 7)
}

func (h *Heap) cardBytes(store Ref, allocCap uint32) []byte {
	n := (uint64(allocCap) + 511) / 512
	p := unsafe.Add(h.cage.ptrAt(store), uintptr(ValueArrayHdrSize)+uintptr(allocCap)*ValueSize)
	return unsafe.Slice((*byte)(p), n)
}

func (h *Heap) clearCards(store Ref, allocCap uint32) {
	clear(h.cardBytes(store, allocCap))
}
