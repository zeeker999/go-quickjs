package heap

// EntryGuard tracks entry into the engine from outside (public API, Wasm
// bridge, or inspector) as specified in docs/engine-heap-design.md ("Go code
// and the collector" and "When a call ends abnormally").
//
// Usage:
//
//	g := h.EnterEntry(audited, onAbnormal)
//	defer g.Exit()
//	...
//	g.Complete()
//	return result
//
// If the call unwinds via panic or runtime.Goexit without calling Complete(),
// Exit() detects the abnormal end WITHOUT calling recover(), marks the heap
// abnormally closed, restores noGC and handle marks, invokes onAbnormal, and
// releases OS mappings only at the outermost entry (entryDepth == 0).
type EntryGuard struct {
	h            *Heap
	active       bool
	audited      bool
	prevNoGC     int
	prevValMark  int
	prevAtomMark int
	onAbnormal   func()
}

// EnterEntry begins a guarded engine entry. Unaudited entries raise noGC by 1;
// audited entries leave noGC unchanged.
func (h *Heap) EnterEntry(audited bool, onAbnormal func()) EntryGuard {
	valMark, atomMark := h.HandleMarks()
	g := EntryGuard{
		h:            h,
		active:       true,
		audited:      audited,
		prevNoGC:     h.noGC,
		prevValMark:  valMark,
		prevAtomMark: atomMark,
		onAbnormal:   onAbnormal,
	}
	h.entryDepth++
	if !audited {
		h.EnterNoGC()
	}
	return g
}

// Complete marks the guarded entry as returning normally. Must be called as
// the last step before returning so Exit() does not treat it as abnormal.
func (g *EntryGuard) Complete() {
	g.active = false
}

// Exit must be deferred immediately after EnterEntry.
func (g *EntryGuard) Exit() {
	h := g.h
	if h == nil {
		return
	}
	h.entryDepth--
	if !g.active {
		if !g.audited {
			h.LeaveNoGC()
		}
		return
	}
	// Abnormal end (panic or runtime.Goexit): never call recover().
	h.abnormalClosed = true
	h.noGC = g.prevNoGC
	h.RestoreHandleMarks(g.prevValMark, g.prevAtomMark)
	if g.onAbnormal != nil {
		g.onAbnormal()
	}
	// Only the outermost entry releases OS memory; nested entries leave
	// mappings intact until outer frames finish unwinding.
	if h.entryDepth == 0 {
		h.Close()
	}
}

// AbnormalClosed reports whether a panic or runtime.Goexit unwound an entry on
// this heap. Even before the outermost entry calls Close(), script checks this
// on return from Go and aborts with ErrClosed.
func (h *Heap) AbnormalClosed() bool { return h.abnormalClosed }

// EntryDepth returns the current nested entry count.
func (h *Heap) EntryDepth() int { return h.entryDepth }

// ReserveBytes checks inside a critical section (noGC > 0) whether allocating
// need bytes would exceed MemoryLimit. It returns ErrNeedGC without mutating
// heap state so the caller can exit the critical section, collect, and retry
// (TestHeapNoGCAtMemoryLimit).
func (h *Heap) ReserveBytes(need uint64) error {
	h.reconcileConsumed()
	if h.cfg.MemoryLimit > 0 && h.chargedBytes()+need > h.cfg.MemoryLimit {
		if h.noGC > 0 {
			return ErrNeedGC
		}
		return h.reclaimForLimit(need)
	}
	return nil
}

// PushDeferOwner labels the current unaudited frame (e.g. a built-in name) so
// bytes allocated while gcDue is set are attributed to the frame that deferred
// collection (TestHeapUnauditedReentry). Returns the previous label.
func (h *Heap) PushDeferOwner(name string) string {
	prev := h.deferOwner
	h.deferOwner = name
	return prev
}

// PopDeferOwner restores the previous deferral label.
func (h *Heap) PopDeferOwner(prev string) {
	h.deferOwner = prev
}

// DeferredBytesByOwner returns a copy of bytes allocated while a collection
// was due and deferred, keyed by deferral owner name.
func (h *Heap) DeferredBytesByOwner() map[string]uint64 {
	out := make(map[string]uint64, len(h.deferredByOwner))
	for k, v := range h.deferredByOwner {
		out[k] = v
	}
	return out
}

func (h *Heap) recordDeferredBytes(n uint64) {
	if !h.gcDue || h.noGC == 0 || n == 0 {
		return
	}
	h.stats.DeferredAllocBytes += n
	owner := h.deferOwner
	if owner == "" {
		owner = "<unlabeled>"
	}
	if h.deferredByOwner == nil {
		h.deferredByOwner = make(map[string]uint64)
	}
	h.deferredByOwner[owner] += n
}
