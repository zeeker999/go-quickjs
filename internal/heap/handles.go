package heap

import (
	"math"
	"runtime"
	"sync"
	"sync/atomic"
	"weak"
)

// --- HandleScope (rooted Go code) ---

// Handle is an index into Heap's HandleScope value stack, valid until its
// enclosing HandleScope is closed.
type Handle struct {
	idx int
}

// Get reads the rooted Value stored in this Handle.
func (hdl Handle) Get(h *Heap) Value {
	return h.handleVals[hdl.idx]
}

// Ref reads the heap Ref stored in this Handle.
func (hdl Handle) Ref(h *Heap) Ref {
	return h.handleVals[hdl.idx].Ref()
}

// Set updates the rooted Value stored in this Handle.
func (hdl Handle) Set(h *Heap, v Value) {
	h.handleVals[hdl.idx] = v
}

// HandleScope records marks into the value and atom root stacks. Closing the
// scope restores both stacks; stale slots up to high water are cleared at GC.
type HandleScope struct {
	valMark  int
	atomMark int
}

// OpenHandleScope begins a new HandleScope on h.
func (h *Heap) OpenHandleScope() HandleScope {
	return HandleScope{
		valMark:  len(h.handleVals),
		atomMark: len(h.handleAtoms),
	}
}

// CloseHandleScope ends scope, restoring both handle stacks to their marks.
func (h *Heap) CloseHandleScope(scope HandleScope) {
	if scope.valMark < len(h.handleVals) {
		h.handleVals = h.handleVals[:scope.valMark]
	}
	if scope.atomMark < len(h.handleAtoms) {
		h.handleAtoms = h.handleAtoms[:scope.atomMark]
	}
}

// HandleMarks returns the current lengths of the value and atom handle stacks
// (saved/restored across panic recovery or abnormal exit).
func (h *Heap) HandleMarks() (valLen, atomLen int) {
	return len(h.handleVals), len(h.handleAtoms)
}

// RestoreHandleMarks truncates both handle stacks back to (valLen, atomLen).
func (h *Heap) RestoreHandleMarks(valLen, atomLen int) {
	if valLen < len(h.handleVals) {
		h.handleVals = h.handleVals[:valLen]
	}
	if atomLen < len(h.handleAtoms) {
		h.handleAtoms = h.handleAtoms[:atomLen]
	}
}

// PinValue roots v in the current HandleScope.
func (h *Heap) PinValue(v Value) Handle {
	idx := len(h.handleVals)
	h.handleVals = append(h.handleVals, v)
	if len(h.handleVals) > h.handleValHigh {
		h.handleValHigh = len(h.handleVals)
	}
	return Handle{idx: idx}
}

// PinRef roots a heap Ref (boxed as ObjectValue) in the current HandleScope.
func (h *Heap) PinRef(ref Ref) Handle {
	return h.PinValue(ObjectValue(ref))
}

// PinRecord roots a record number (table, id) across allocations/safepoints.
func (h *Heap) PinRecord(table RecordTable, id uint32) Handle {
	return h.PinValue(RecordValue(table, id))
}

// PinAtom roots a dynamic atom ID in the current HandleScope.
func (h *Heap) PinAtom(id uint32) {
	h.handleAtoms = append(h.handleAtoms, id)
	if len(h.handleAtoms) > h.handleAtomHigh {
		h.handleAtomHigh = len(h.handleAtoms)
	}
}

// PinAtoms roots a slice of dynamic atom IDs in the current HandleScope.
func (h *Heap) PinAtoms(ids []uint32) {
	if len(ids) == 0 {
		return
	}
	h.handleAtoms = append(h.handleAtoms, ids...)
	if len(h.handleAtoms) > h.handleAtomHigh {
		h.handleAtomHigh = len(h.handleAtoms)
	}
}

func (h *Heap) prepareAndTraceHandles(v *Visitor, mutateState bool) {
	if mutateState {
		// S1: clear stale handle slots between active len and high water.
		if h.handleValHigh > len(h.handleVals) {
			full := h.handleVals[:h.handleValHigh]
			for i := len(h.handleVals); i < h.handleValHigh; i++ {
				full[i] = Undefined
			}
			h.handleValHigh = len(h.handleVals)
		}
		if h.handleAtomHigh > len(h.handleAtoms) {
			full := h.handleAtoms[:h.handleAtomHigh]
			for i := len(h.handleAtoms); i < h.handleAtomHigh; i++ {
				full[i] = 0
			}
			h.handleAtomHigh = len(h.handleAtoms)
		}
	}
	for _, val := range h.handleVals {
		v.VisitValue(val)
	}
	for _, id := range h.handleAtoms {
		v.VisitAtom(id)
	}
}

// --- HostRoots, RootCell & CallbackArgBlock (docs/engine-heap-design.md, "Public values") ---

type rootCleanupEntry struct {
	slot uint32
	gen  uint32
}

// rootCleanupQueue is a standalone thread-safe queue referenced by RootCell and
// CallbackArgBlock cleanups. It holds NO pointer to *Heap or *Runtime so
// cleanups never keep an abandoned runtime alive.
type rootCleanupQueue struct {
	mu      sync.Mutex
	pending []rootCleanupEntry
}

func (q *rootCleanupQueue) push(slot, gen uint32) {
	q.mu.Lock()
	q.pending = append(q.pending, rootCleanupEntry{slot: slot, gen: gen})
	q.mu.Unlock()
}

func (q *rootCleanupQueue) pushBlock(entries []rootCleanupEntry) {
	q.mu.Lock()
	q.pending = append(q.pending, entries...)
	q.mu.Unlock()
}

func (q *rootCleanupQueue) drain(dst []rootCleanupEntry) []rootCleanupEntry {
	q.mu.Lock()
	dst = append(dst, q.pending...)
	q.pending = q.pending[:0]
	q.mu.Unlock()
	return dst
}

// Closed-value snapshot kinds recorded on a RootCell right before Close()
// unmaps the cage (docs/engine-heap-design.md, "Closing a runtime").
const (
	ClosedKindNone uint8 = iota
	ClosedKindString
	ClosedKindBigInt
	ClosedKindObject
	ClosedKindArray
	ClosedKindFunction
	ClosedKindSymbol
)

// RootCell is the Go-heap handle backing a public Value, vm.Root, or Realm.
// It names one slot of HostRoots by (slot, gen) and registers a Go cleanup
// (or shares its enclosing CallbackArgBlock's cleanup).
type RootCell struct {
	slot        uint32
	gen         uint32
	inBlock     bool
	released    atomic.Bool
	cleanup     runtime.Cleanup
	closedSnap  bool
	closedKind  uint8
	closedRTID  uint64
	closedRef   Ref
	closedText  string
	closedNeg   bool
	closedWords []uint64
}

// Slot returns the slot index held by this cell.
func (c *RootCell) Slot() uint32 { return c.slot }

// Gen returns the generation of this cell.
func (c *RootCell) Gen() uint32 { return c.gen }

// Released reports whether Release has already been called on this cell.
func (c *RootCell) Released() bool { return c.released.Load() }

// SetClosedString records the string's Go text on c before cage unmap.
func (c *RootCell) SetClosedString(text string) {
	c.closedKind = ClosedKindString
	c.closedText = text
	c.closedSnap = true
}

// SetClosedBigInt records a HeapBigInt's sign and 64-bit limbs before cage unmap.
func (c *RootCell) SetClosedBigInt(neg bool, words []uint64) {
	c.closedKind = ClosedKindBigInt
	c.closedNeg = neg
	c.closedWords = words
	c.closedSnap = true
}

// SetClosedIdentity records an object/array/function/symbol identity before cage unmap.
func (c *RootCell) SetClosedIdentity(kind uint8, rtID uint64, ref Ref) {
	c.closedKind = kind
	c.closedRTID = rtID
	c.closedRef = ref
	c.closedSnap = true
}

// ClosedKind returns the snapshot kind recorded on c before cage unmap, or
// ClosedKindNone if no snapshot was recorded.
func (c *RootCell) ClosedKind() uint8 {
	if c == nil || !c.closedSnap {
		return ClosedKindNone
	}
	return c.closedKind
}

// ClosedSnapshot reports whether a post-close snapshot was recorded on c and
// returns its fields.
func (c *RootCell) ClosedSnapshot() (ok bool, kind uint8, rtID uint64, ref Ref, text string, neg bool, words []uint64) {
	if c == nil || !c.closedSnap {
		return false, ClosedKindNone, 0, RefNull, "", false, nil
	}
	return true, c.closedKind, c.closedRTID, c.closedRef, c.closedText, c.closedNeg, c.closedWords
}

// CallbackArgBlock holds up to 8 RootCells (this + up to 7 arguments) in one
// Go allocation with a single Go cleanup and a single weak.Pointer.
type CallbackArgBlock struct {
	count   uint8
	cells   [8]RootCell
	cleanup runtime.Cleanup
}

// Cell returns a pointer to the i-th RootCell inside the callback block.
func (b *CallbackArgBlock) Cell(i int) *RootCell {
	return &b.cells[i]
}

// Count returns how many cells are populated in this block (0..8).
func (b *CallbackArgBlock) Count() int { return int(b.count) }

type hostRootSlot struct {
	val       Value
	gen       uint32
	inUse     bool
	isBlock   bool
	weakCell  weak.Pointer[RootCell]
	weakBlock weak.Pointer[CallbackArgBlock]
	nextFree  uint32
}

type hostRootTable struct {
	slots            []hostRootSlot // slot 0 reserved/unused
	freeHead         uint32
	liveCount        int
	retiredCount     int
	madeSinceGoGC    int
	queue            *rootCleanupQueue
	drainScratch     []rootCleanupEntry
	initialGenForSet uint32 // 0 normally; tests may set near MaxUint32 for saturation tests
}

func newHostRootTable() hostRootTable {
	return hostRootTable{
		slots: make([]hostRootSlot, 1, 64),
		queue: &rootCleanupQueue{},
	}
}

func (t *hostRootTable) allocSlot(val Value) (uint32, uint32) {
	var idx uint32
	if t.freeHead != 0 {
		idx = t.freeHead
		t.freeHead = t.slots[idx].nextFree
		t.slots[idx].nextFree = 0
	} else {
		idx = uint32(len(t.slots))
		gen := t.initialGenForSet
		if gen == 0 {
			gen = 1
		}
		t.slots = append(t.slots, hostRootSlot{gen: gen})
	}
	s := &t.slots[idx]
	s.val = val
	s.inUse = true
	s.isBlock = false
	s.weakCell = weak.Pointer[RootCell]{}
	s.weakBlock = weak.Pointer[CallbackArgBlock]{}
	t.liveCount++
	t.madeSinceGoGC++
	return idx, s.gen
}

func (t *hostRootTable) freeSlot(idx, gen uint32) bool {
	if idx == 0 || int(idx) >= len(t.slots) {
		return false
	}
	s := &t.slots[idx]
	if !s.inUse || s.gen != gen {
		return false
	}
	s.inUse = false
	s.val = Undefined
	s.isBlock = false
	s.weakCell = weak.Pointer[RootCell]{}
	s.weakBlock = weak.Pointer[CallbackArgBlock]{}
	t.liveCount--
	if s.gen == math.MaxUint32 {
		// Saturated generation: never reuse this slot again (TestHeapRootSlotGeneration).
		t.retiredCount++
		return true
	}
	s.gen++
	s.nextFree = t.freeHead
	t.freeHead = idx
	return true
}

// NewHostRoot allocates a host-root slot for val and returns its RootCell.
func (h *Heap) NewHostRoot(val Value) *RootCell {
	h.DrainHostRootCleanups()
	idx, gen := h.hostRoots.allocSlot(val)
	cell := &RootCell{slot: idx, gen: gen}
	h.hostRoots.slots[idx].weakCell = weak.Make(cell)
	q := h.hostRoots.queue
	cell.cleanup = runtime.AddCleanup(cell, func(arg struct {
		q    *rootCleanupQueue
		slot uint32
		gen  uint32
	}) {
		arg.q.push(arg.slot, arg.gen)
	}, struct {
		q    *rootCleanupQueue
		slot uint32
		gen  uint32
	}{q: q, slot: idx, gen: gen})
	return cell
}

// NewCallbackArgBlock allocates up to 8 host-root slots sharing one
// CallbackArgBlock allocation, one weak.Pointer, and one runtime.Cleanup
// (TestHeapCallbackArgumentBlock).
func (h *Heap) NewCallbackArgBlock(vals []Value) *CallbackArgBlock {
	if len(vals) > 8 {
		panic("heap: NewCallbackArgBlock supports at most 8 values")
	}
	h.DrainHostRootCleanups()
	blk := &CallbackArgBlock{count: uint8(len(vals))}
	wb := weak.Make(blk)
	var entries [8]rootCleanupEntry
	for i, val := range vals {
		idx, gen := h.hostRoots.allocSlot(val)
		blk.cells[i] = RootCell{slot: idx, gen: gen, inBlock: true}
		s := &h.hostRoots.slots[idx]
		s.isBlock = true
		s.weakBlock = wb
		entries[i] = rootCleanupEntry{slot: idx, gen: gen}
	}
	q := h.hostRoots.queue
	n := len(vals)
	blk.cleanup = runtime.AddCleanup(blk, func(arg struct {
		q       *rootCleanupQueue
		n       int
		entries [8]rootCleanupEntry
	}) {
		arg.q.pushBlock(arg.entries[:arg.n])
	}, struct {
		q       *rootCleanupQueue
		n       int
		entries [8]rootCleanupEntry
	}{q: q, n: n, entries: entries})
	return blk
}

// ReadHostRoot reads the Value stored in cell if still live and unreleased.
// Caller must pin the result or use it inside a critical section before
// runtime.KeepAlive(cell).
func (h *Heap) ReadHostRoot(cell *RootCell) (Value, bool) {
	if cell == nil || cell.released.Load() {
		return Undefined, false
	}
	idx := cell.slot
	if idx == 0 || int(idx) >= len(h.hostRoots.slots) {
		return Undefined, false
	}
	s := &h.hostRoots.slots[idx]
	if !s.inUse || s.gen != cell.gen {
		return Undefined, false
	}
	return s.val, true
}

// PinHostRoot unwraps cell into the active HandleScope and keeps cell alive
// across the unwrap (safe even if a later callback releases cell).
func (h *Heap) PinHostRoot(cell *RootCell) (Handle, bool) {
	val, ok := h.ReadHostRoot(cell)
	if !ok {
		return Handle{}, false
	}
	hdl := h.PinValue(val)
	runtime.KeepAlive(cell)
	return hdl, true
}

// ReleaseHostRoot explicitly frees cell's slot (idempotent across copies).
func (h *Heap) ReleaseHostRoot(cell *RootCell) {
	if cell == nil {
		return
	}
	if !cell.released.CompareAndSwap(false, true) {
		return
	}
	if !cell.inBlock {
		cell.cleanup.Stop()
	}
	h.hostRoots.freeSlot(cell.slot, cell.gen)
	runtime.KeepAlive(cell)
}

// DrainHostRootCleanups frees any slots whose Go cleanups have queued.
func (h *Heap) DrainHostRootCleanups() int {
	h.hostRoots.drainScratch = h.hostRoots.queue.drain(h.hostRoots.drainScratch[:0])
	freed := 0
	for _, e := range h.hostRoots.drainScratch {
		if h.hostRoots.freeSlot(e.slot, e.gen) {
			freed++
		}
	}
	h.hostRoots.drainScratch = h.hostRoots.drainScratch[:0]
	return freed
}

// SweepDroppedHostRoots drains queued cleanups AND sweeps every active slot
// whose weak.Pointer has cleared (Rule 3: does not wait for cleanup goroutines).
func (h *Heap) SweepDroppedHostRoots() int {
	freed := h.DrainHostRootCleanups()
	for i := 1; i < len(h.hostRoots.slots); i++ {
		s := &h.hostRoots.slots[i]
		if !s.inUse {
			continue
		}
		if s.isBlock {
			if s.weakBlock.Value() == nil {
				if h.hostRoots.freeSlot(uint32(i), s.gen) {
					freed++
				}
			}
		} else {
			if s.weakCell.Value() == nil {
				if h.hostRoots.freeSlot(uint32(i), s.gen) {
					freed++
				}
			}
		}
	}
	return freed
}

// HostRootsLiveCount returns the number of currently active host-root slots.
func (h *Heap) HostRootsLiveCount() int { return h.hostRoots.liveCount }

// HostRootsRetiredCount returns how many host-root slots saturated their
// uint32 generation and were permanently retired.
func (h *Heap) HostRootsRetiredCount() int { return h.hostRoots.retiredCount }

// SnapshotHostRoots visits every currently live RootCell (both standalone and
// inside CallbackArgBlocks) just before the cage is unmapped so each cell can
// record its post-close equality and conversion data. If the heap is broken
// (h.Broken()), snapshotting is skipped safely (TestHeapBrokenHeapClose).
func (h *Heap) SnapshotHostRoots(fn func(cell *RootCell, val Value)) {
	if h == nil || h.closed || h.Broken() || fn == nil {
		return
	}
	for i := 1; i < len(h.hostRoots.slots); i++ {
		s := &h.hostRoots.slots[i]
		if !s.inUse {
			continue
		}
		if s.isBlock {
			if blk := s.weakBlock.Value(); blk != nil {
				for j := 0; j < int(blk.count); j++ {
					c := &blk.cells[j]
					if c.slot == uint32(i) && c.gen == s.gen && !c.released.Load() {
						fn(c, s.val)
						break
					}
				}
			}
		} else {
			if c := s.weakCell.Value(); c != nil && !c.released.Load() {
				fn(c, s.val)
			}
		}
	}
}

// AddPendingNonGoRelease records bytes of non-Go external memory (e.g. a
// WebAssembly memory) released by a major collection whose OS unmap waits on
// Go GC finding it unreachable.
func (h *Heap) AddPendingNonGoRelease(bytes uint64) {
	h.pendingNonGoReleaseBytes += bytes
}

// ClearPendingNonGoRelease resets pending non-Go external release bytes.
func (h *Heap) ClearPendingNonGoRelease() {
	h.pendingNonGoReleaseBytes = 0
}

// Global guard ensuring at most one background Go GC goroutine runs in the
// process at a time (Rule 2 of "Values a host has dropped").
var bgGoGCRunning atomic.Bool

func (h *Heap) triggerBackgroundGoGC() {
	if !bgGoGCRunning.CompareAndSwap(false, true) {
		return
	}
	h.hostRoots.madeSinceGoGC = 0
	h.allocSinceGoGC = 0
	goFn := h.goGC
	go func() {
		defer bgGoGCRunning.Store(false)
		goFn()
		h.bgGoGCDone.Store(true)
	}()
}

func (h *Heap) goGC() {
	h.hostRootGoGCs.Add(1)
	if h.cfg.GoGC != nil {
		h.cfg.GoGC()
		return
	}
	runtime.GC()
}

func (h *Heap) maybeScheduleBackgroundGoGC() {
	bgThreshold := uint64(16 << 20)
	if h.cfg.MemoryLimit > 0 {
		bgThreshold = h.cfg.MemoryLimit / 8
		if bgThreshold == 0 {
			bgThreshold = 1
		}
	}
	if h.allocSinceGoGC < bgThreshold {
		return
	}
	if h.hostRoots.madeSinceGoGC >= 4096 || h.pendingNonGoReleaseBytes >= bgThreshold {
		h.triggerBackgroundGoGC()
	}
}

func (h *Heap) traceHostRoots(v *Visitor) {
	for i := 1; i < len(h.hostRoots.slots); i++ {
		s := &h.hostRoots.slots[i]
		if s.inUse {
			v.VisitValue(s.val)
		}
	}
}

// ForEachHostRoot invokes fn for every active host-root value currently held
// by the host. Used by memory metering so live public Values count against
// WithMemoryLimit.
func (h *Heap) ForEachHostRoot(fn func(Value)) {
	if h == nil || h.closed || fn == nil {
		return
	}
	for i := 1; i < len(h.hostRoots.slots); i++ {
		s := &h.hostRoots.slots[i]
		if s.inUse {
			fn(s.val)
		}
	}
}
