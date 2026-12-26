package heap

import (
	"errors"
	"math"
	"runtime"
	"testing"
)

// TestHeapStackHighWater verifies ValueStack invariant S1:
//  1. Before marking, slots in [top, highWater) are cleared to Undefined.
//  2. HighSeen (the native-code cached high-water copy) is reset to 0 on every GC.
//  3. When a running caller's frame window extends past a callee's top, highWater
//     is lowered only to max(top, MaxWindowEnd), so a later write by the caller
//     into its upper register range is still cleared at the next collection.
func TestHeapStackHighWater(t *testing.T) {
	t.Parallel()

	h, err := New(Config{MinorTrigger: 32 << 20, Poison: true, VerifyMinor: true, VerifyHeap: true})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer h.Close()

	st, err := h.NewValueStack(1024)
	if err != nil {
		t.Fatalf("NewValueStack: %v", err)
	}

	callerObj, err := h.AllocObject(1, 2)
	if err != nil {
		t.Fatalf("AllocObject callerObj: %v", err)
	}
	staleObj, err := h.AllocObject(1, 2)
	if err != nil {
		t.Fatalf("AllocObject staleObj: %v", err)
	}

	// Simulate caller window [0, 20), active top at 20, then calling a callee
	// with top = 12 while caller window still reaches 20.
	if err := st.SetSlot(2, ObjectValue(callerObj)); err != nil {
		t.Fatalf("SetSlot(2): %v", err)
	}
	if err := st.SetSlot(18, ObjectValue(staleObj)); err != nil {
		t.Fatalf("SetSlot(18): %v", err)
	}
	if err := st.SetTop(12); err != nil {
		t.Fatalf("SetTop(12): %v", err)
	}
	callerWinEnd := uint32(20)
	st.MaxWindowEnd = func() uint32 { return callerWinEnd }

	if st.HighSeen == 0 {
		t.Fatalf("expected HighSeen > 0 before GC, got 0")
	}

	h.CollectMinor()

	// Slot 18 was above top=12 and below highWater=19 -> cleared to Undefined.
	if got := st.Slot(18); got != Undefined {
		t.Fatalf("slot 18 not cleared by GC: got %#x, want Undefined", got)
	}
	if h.IsLive(staleObj) {
		t.Fatal("staleObj above top survived GC")
	}
	if !h.IsLive(callerObj) {
		t.Fatal("callerObj below top did not survive GC")
	}
	// HighSeen must be reset to 0 on every GC.
	if st.HighSeen != 0 {
		t.Fatalf("HighSeen = %d after GC, want 0", st.HighSeen)
	}
	// HighWater must stay at max(top=12, callerWinEnd=20) = 20.
	if st.HighWater() != 20 {
		t.Fatalf("HighWater = %d after GC, want 20", st.HighWater())
	}

	// Simulate caller writing slot 19 directly without bumping highWater, then
	// calling a smaller callee (top = 10) after caller finishes (callerWinEnd = 10).
	staleObj2, err := h.AllocObject(1, 2)
	if err != nil {
		t.Fatalf("AllocObject staleObj2: %v", err)
	}
	if err := st.SetSlot(19, ObjectValue(staleObj2)); err != nil {
		t.Fatalf("SetSlot(19): %v", err)
	}
	if err := st.SetTop(10); err != nil {
		t.Fatalf("SetTop(10): %v", err)
	}
	callerWinEnd = 10

	h.CollectMajor()

	if got := st.Slot(19); got != Undefined {
		t.Fatalf("slot 19 not cleared by Major GC: got %#x, want Undefined", got)
	}
	if h.IsLive(staleObj2) {
		t.Fatal("staleObj2 above top survived Major GC")
	}
	if st.HighWater() != 10 {
		t.Fatalf("HighWater = %d after caller finished, want 10", st.HighWater())
	}
}

// TestHeapStaleStackSlot verifies that a returned frame leaving an object Ref
// above the stack top does not retain that object or expose a dangling Ref to
// a subsequent frame that re-enters the same stack slot indices.
func TestHeapStaleStackSlot(t *testing.T) {
	t.Parallel()

	h, err := New(Config{MinorTrigger: 32 << 20, Poison: true, VerifyMinor: true, VerifyHeap: true})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer h.Close()

	st, err := h.NewValueStack(512)
	if err != nil {
		t.Fatalf("NewValueStack: %v", err)
	}

	// Callee frame uses slots [8, 16) and stores a young object at slot 12.
	if err := st.SetTop(16); err != nil {
		t.Fatalf("SetTop(16): %v", err)
	}
	temp, err := h.AllocObject(1, 4)
	if err != nil {
		t.Fatalf("AllocObject: %v", err)
	}
	if err := st.SetSlot(12, ObjectValue(temp)); err != nil {
		t.Fatalf("SetSlot(12): %v", err)
	}

	// Callee returns (top drops back to 8 without clearing slots 8..15).
	if err := st.SetTop(8); err != nil {
		t.Fatalf("SetTop(8): %v", err)
	}

	// Minor GC clears [8, 16) and reclaims temp (poisoning its swept lines).
	h.CollectMinor()

	// Allocate garbage to reuse temp's hole, then enter a new frame covering [8, 16).
	for i := 0; i < 64; i++ {
		_, _ = h.AllocObject(2, 4)
	}
	if err := st.SetTop(16); err != nil {
		t.Fatalf("SetTop(16) second frame: %v", err)
	}
	if got := st.Slot(12); got != Undefined {
		t.Fatalf("reused stack slot 12 = %#x, want Undefined", got)
	}

	// Subsequent Major GC with VerifyHeap must succeed cleanly without touching
	// any dangling Ref from the first frame.
	h.CollectMajor()
}

// TestHeapClosedCell verifies the full lifecycle of an open-to-closed Cell:
//  1. An open Cell points to a ValueStack slot via its compressed Ref.
//  2. While the Cell is promoted to old, a young object is written through the
//     Cell into the stack slot.
//  3. CloseCell copies the young object into Cell.Value, redirects Aux32 to
//     cell+8, clears CellOpen, and fires the object write barrier on the old Cell.
//  4. Popping the stack frame leaves ONLY the old closed Cell referencing the
//     young object; minor and major collections keep the object alive and intact.
func TestHeapClosedCell(t *testing.T) {
	t.Parallel()

	h, err := New(Config{MinorTrigger: 32 << 20, Poison: true, VerifyMinor: true, VerifyHeap: true})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer h.Close()

	st, err := h.NewValueStack(256)
	if err != nil {
		t.Fatalf("NewValueStack: %v", err)
	}
	if err := st.SetTop(8); err != nil {
		t.Fatalf("SetTop(8): %v", err)
	}
	if err := st.SetSlot(3, Int32Value(42)); err != nil {
		t.Fatalf("SetSlot(3): %v", err)
	}

	// Create an open Cell on slot 3 and root it in a HandleScope (simulating a closure).
	scope := h.OpenHandleScope()
	defer h.CloseHandleScope(scope)

	cell, err := h.AllocOpenCell(st.SlotRef(3))
	if err != nil {
		t.Fatalf("AllocOpenCell: %v", err)
	}
	cellHdl := h.PinValue(CellValue(cell))

	if got := h.ReadCell(cell); got != Int32Value(42) {
		t.Fatalf("ReadCell(open) = %#x, want Int32(42)", got)
	}

	// Promote the open Cell to old generation (FlagLogged becomes 0).
	h.CollectMinor()
	if h.Header(cell).IsLogged() {
		t.Fatal("promoted open Cell still has FlagLogged set")
	}

	// Allocate a fresh young object and store it directly into the stack slot
	// (simulating interpreter writing to the frame register without touching cell).
	youngObj, err := h.AllocObject(7, 2)
	if err != nil {
		t.Fatalf("AllocObject youngObj: %v", err)
	}
	h.SetInlineProp(youngObj, 0, Int32Value(999))
	if err := st.SetSlot(3, ObjectValue(youngObj)); err != nil {
		t.Fatalf("SetSlot(3, youngObj): %v", err)
	}
	if got := h.ReadCell(cell); got != ObjectValue(youngObj) {
		t.Fatalf("ReadCell(open after stack write) = %#x, want %#x", got, ObjectValue(youngObj))
	}

	// Close the Cell (barrier must log the old Cell), then pop the frame so
	// the stack no longer roots youngObj.
	h.CloseCell(cell)
	if h.CellHeader(cell).Aux16&CellOpen != 0 {
		t.Fatal("CellOpen flag still set after CloseCell")
	}
	if err := st.SetTop(0); err != nil {
		t.Fatalf("SetTop(0): %v", err)
	}

	// Minor GC must mark youngObj via the remembered old closed Cell.
	h.CollectMinor()
	if !h.IsLive(youngObj) {
		t.Fatal("youngObj lost after CloseCell + stack pop + Minor GC")
	}

	// Overwrite with garbage and run Major GC; value through closed Cell stays intact.
	for i := 0; i < 64; i++ {
		_, _ = h.AllocObject(1, 2)
	}
	h.CollectMajor()

	gotVal := h.ReadCell(cellHdl.Ref(h))
	if gotVal != ObjectValue(youngObj) {
		t.Fatalf("ReadCell(closed after Major GC) = %#x, want %#x", gotVal, ObjectValue(youngObj))
	}
	inline0 := *(*Value)(h.Ptr(h.ObjectHeader(youngObj).Vals))
	if inline0 != Int32Value(999) {
		t.Fatalf("youngObj inline slot 0 = %#x, want Int32(999)", inline0)
	}
}

// TestHeapHandleScopeAndAtoms verifies that HandleScope roots Values, Refs,
// RecordNumbers, and dynamic Atom IDs across collections, clears stale slots
// above scope marks (S1) on GC, and stops rooting once the scope closes.
func TestHeapHandleScopeAndAtoms(t *testing.T) {
	t.Parallel()

	h, err := New(Config{MinorTrigger: 32 << 20, Poison: true, VerifyMinor: true, VerifyHeap: true})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer h.Close()

	seenAtoms := make(map[uint32]int)
	seenRecords := make(map[uint32]RecordTable)
	h.OnVisitAtom = func(_ *Visitor, id uint32) { seenAtoms[id]++ }
	h.OnVisitRecord = func(tbl RecordTable, id uint32) { seenRecords[id] = tbl }

	outer := h.OpenHandleScope()
	anchor, err := h.AllocObject(0, 0)
	if err != nil {
		t.Fatalf("AllocObject anchor: %v", err)
	}
	h.PinRef(anchor)
	inner := h.OpenHandleScope()

	obj, err := h.AllocObject(0, 1)
	if err != nil {
		t.Fatalf("AllocObject: %v", err)
	}
	h.PinRef(obj)
	h.PinRecord(RecordShape, 77)
	h.PinAtom(401)
	h.PinAtoms([]uint32{402, 403})

	h.CollectMajor()
	if !h.IsLive(obj) {
		t.Fatal("pinned obj did not survive Major GC")
	}
	if seenRecords[77] != RecordShape {
		t.Fatalf("pinned record (Shape, 77) not visited: %v", seenRecords)
	}
	for _, id := range []uint32{401, 402, 403} {
		if seenAtoms[id] == 0 {
			t.Fatalf("pinned atom %d not visited", id)
		}
	}

	// Close inner scope: next Major GC clears stale handle slots and drops obj/atoms/record.
	h.CloseHandleScope(inner)
	clear(seenAtoms)
	clear(seenRecords)
	h.CollectMajor()

	if !h.IsLive(anchor) {
		t.Fatal("outer-scope anchor died when inner HandleScope closed")
	}
	if h.IsLive(obj) {
		t.Fatal("obj survived Major GC after HandleScope closed")
	}
	if len(seenAtoms) != 0 || len(seenRecords) != 0 {
		t.Fatalf("stale atoms/records visited after HandleScope closed: atoms=%v records=%v", seenAtoms, seenRecords)
	}
	h.CloseHandleScope(outer)
}

// TestHeapRootSlotGeneration verifies RootCell slot generation discipline:
//  1. Releasing a RootCell increments the slot's generation before reuse.
//  2. A second ReleaseHostRoot or stale cleanup entry carrying the old generation
//     does not affect the new owner occupying that recycled slot.
//  3. A slot whose generation reaches math.MaxUint32 is permanently retired and
//     never reallocated.
func TestHeapRootSlotGeneration(t *testing.T) {
	t.Parallel()

	h, err := New(Config{MinorTrigger: 32 << 20, VerifyMinor: true, VerifyHeap: true})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer h.Close()

	obj1, err := h.AllocObject(1, 0)
	if err != nil {
		t.Fatalf("AllocObject 1: %v", err)
	}
	obj2, err := h.AllocObject(1, 0)
	if err != nil {
		t.Fatalf("AllocObject 2: %v", err)
	}

	c1 := h.NewHostRoot(ObjectValue(obj1))
	slot1, gen1 := c1.Slot(), c1.Gen()
	h.ReleaseHostRoot(c1)

	// New allocation reuses slot1 with gen1+1.
	c2 := h.NewHostRoot(ObjectValue(obj2))
	if c2.Slot() != slot1 || c2.Gen() != gen1+1 {
		t.Fatalf("reused slot = (%d, %d), want (%d, %d)", c2.Slot(), c2.Gen(), slot1, gen1+1)
	}

	// Duplicate release on c1 and simulated late cleanup with old (slot1, gen1)
	// must NOT release c2.
	h.ReleaseHostRoot(c1)
	h.hostRoots.queue.push(slot1, gen1)
	h.DrainHostRootCleanups()

	got, ok := h.ReadHostRoot(c2)
	if !ok || got != ObjectValue(obj2) {
		t.Fatalf("c2 corrupted by stale release/cleanup: got=(%#x, %v)", got, ok)
	}
	// Verify generation saturation at math.MaxUint32 permanently retires a slot
	// (hold c2 across this block so cMax takes a fresh slot from the table).
	defer h.ReleaseHostRoot(c2)
	h.hostRoots.initialGenForSet = math.MaxUint32
	cMax := h.NewHostRoot(ObjectValue(obj1))
	maxSlot := cMax.Slot()
	if cMax.Gen() != math.MaxUint32 {
		t.Fatalf("expected gen=MaxUint32, got %d", cMax.Gen())
	}
	h.ReleaseHostRoot(cMax)
	if h.HostRootsRetiredCount() != 1 {
		t.Fatalf("HostRootsRetiredCount = %d, want 1", h.HostRootsRetiredCount())
	}
	// Next allocation must get a fresh slot index, NOT maxSlot.
	h.hostRoots.initialGenForSet = 0
	cNext := h.NewHostRoot(ObjectValue(obj2))
	if cNext.Slot() == maxSlot {
		t.Fatalf("retired saturated slot %d was reused", maxSlot)
	}
	h.ReleaseHostRoot(cNext)
}

// TestHeapHostRootCycle verifies that a host root keeps a heap object (and its
// Go external payload) alive across major collections even when no other root
// reaches it, and releasing the host root allows the next major collection to
// reclaim both the heap object and its external payload.
func TestHeapHostRootCycle(t *testing.T) {
	t.Parallel()

	h, err := New(Config{MinorTrigger: 32 << 20, VerifyMinor: true, VerifyHeap: true})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer h.Close()

	ex, err := h.AllocExotic(KindExotic, 1, 0, ObjFlagHasExt)
	if err != nil {
		t.Fatalf("AllocExotic: %v", err)
	}
	freed := false
	if _, err := h.AttachExtern(ex, make([]byte, 4096), 4096, ExternGoHeap, 0, func(any) {
		freed = true
	}); err != nil {
		t.Fatalf("AttachExtern: %v", err)
	}

	cell := h.NewHostRoot(ObjectValue(ex))
	h.CollectMajor()
	if !h.IsLive(ex) || freed {
		t.Fatal("host-rooted exotic object was collected while RootCell remained live")
	}

	h.ReleaseHostRoot(cell)
	h.CollectMajor()
	if !freed || h.MemoryStats().LastMajorLiveCount != 0 {
		t.Fatalf("released host-rooted exotic object was not collected (freed=%v liveCount=%d)", freed, h.MemoryStats().LastMajorLiveCount)
	}
}

// TestHeapDroppedHostValues verifies Rules 1 and 3 of "Values a host has
// dropped": when a host allocates engine-heap objects wrapped in RootCells and
// drops them without calling ReleaseHostRoot, hitting MemoryLimit triggers a
// Go GC + weak-pointer sweep + second Major GC so the dropped values are
// reclaimed and allocation continues past MemoryLimit. Conversely, holding live
// RootCells up to MemoryLimit properly fails with ErrMemoryLimit.
func TestHeapDroppedHostValues(t *testing.T) {
	// Serial: triggers real runtime.GC via Rule 1 to verify weak-pointer
	// reclamation of dropped host RootCells.
	const limit = 4 << 20 // 4 MiB
	h, err := New(Config{
		MemoryLimit:  limit,
		MinorTrigger: 1 << 20,
		VerifyHeap:   true,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer h.Close()

	// Allocate 12 MiB total (3x MemoryLimit) of 16 KiB LOS RawArrays wrapped in
	// RootCells that are immediately dropped (never Released).
	allocDropped := func() error {
		ref, err := h.AllocRawArray(16 << 10)
		if err != nil {
			return err
		}
		_ = h.NewHostRoot(ObjectValue(ref))
		return nil
	}
	for i := 0; i < 768; i++ {
		if err := allocDropped(); err != nil {
			t.Fatalf("dropped host allocation %d failed under %d MiB limit: %v (stats=%+v)", i, limit>>20, err, h.MemoryStats())
		}
	}
	if h.MemoryStats().HostRootGoGCs == 0 {
		t.Fatal("expected Rule 1 to invoke Go GC to reclaim dropped host roots")
	}

	// Now retain live RootCells up to the limit: must eventually fail with ErrMemoryLimit.
	var held []*RootCell
	var hitErr error
	for i := 0; i < 512; i++ {
		ref, err := h.AllocRawArray(16 << 10)
		if err != nil {
			hitErr = err
			break
		}
		held = append(held, h.NewHostRoot(ObjectValue(ref)))
	}
	if !errors.Is(hitErr, ErrMemoryLimit) {
		t.Fatalf("holding live RootCells past limit: got err=%v, want ErrMemoryLimit", hitErr)
	}
	runtime.KeepAlive(held)
	for _, c := range held {
		h.ReleaseHostRoot(c)
	}
}

// TestHeapLimitWorkBound verifies Rule 4 of "Values a host has dropped":
// holding more than 31/32 of MemoryLimit live causes each limit-triggered
// collection to be fruitless (< 1/32 free). The 4th fruitless collection in a
// row returns ErrMemoryLimit even for a small allocation that would fit.
// Any subsequent major collection that restores >= 1/32 free resets the counter.
func TestHeapLimitWorkBound(t *testing.T) {
	t.Parallel()

	const limit = 2 << 20 // 2 MiB (1/32 headroom = 64 KiB)
	var goGCCalls int
	h, err := New(Config{
		MemoryLimit:  limit,
		MinorTrigger: 4 << 20, // disable minor trigger so only limit triggers fire
		GoGC:         func() { goGCCalls++ },
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer h.Close()

	// Fill > 31/32 of the limit with pinned LOS objects (leaving ~32 KiB < 64 KiB headroom).
	var pinned []Ref
	h.TraceRoots = func(v *Visitor) {
		for _, r := range pinned {
			v.VisitRef(r)
		}
	}
	const chunkSz = 32 << 10
	for h.chargedBytes()+chunkSz <= limit-(32<<10) {
		r, err := h.AllocRawArray(chunkSz - RawArrayHdrSize)
		if err != nil {
			t.Fatalf("setup AllocRawArray: %v", err)
		}
		pinned = append(pinned, r)
	}
	// Hold one dummy host root so Rule 1 also runs GoGC during limit collections.
	dummy := h.NewHostRoot(Undefined)
	defer h.ReleaseHostRoot(dummy)

	// Drive 4 consecutive fruitless limit checks: the first 3 fit a tiny 16-byte
	// check (after fruitless major GC leaves < 1/32 free), and the 4th MUST
	// return ErrMemoryLimit even though 16 bytes would physically fit!
	var gotErr error
	for attempt := 1; attempt <= 4; attempt++ {
		err := h.reclaimForLimit(16)
		if attempt < 4 && err != nil {
			t.Fatalf("attempt %d: unexpected error %v (want nil until 4th fruitless GC)", attempt, err)
		}
		if attempt == 4 {
			gotErr = err
		}
	}
	if !errors.Is(gotErr, ErrMemoryLimit) {
		t.Fatalf("4th fruitless limit GC returned %v, want ErrMemoryLimit", gotErr)
	}
	if goGCCalls != 4 {
		t.Fatalf("GoGC calls = %d, want 4", goGCCalls)
	}

	// Free half the pinned objects and run a Major GC: restoring >= 1/32 free
	// must reset fruitlessLimitGCs to 0 so further allocations succeed.
	pinned = pinned[:len(pinned)/2]
	h.CollectMajor()
	if h.fruitlessLimitGCs != 0 {
		t.Fatalf("fruitlessLimitGCs = %d after freeing headroom, want 0", h.fruitlessLimitGCs)
	}
	if _, err := h.AllocObject(1, 2); err != nil {
		t.Fatalf("AllocObject after freeing headroom failed: %v", err)
	}
}

// TestHeapCallbackArgumentBlock verifies that NewCallbackArgBlock packs up to
// 8 values (this + 7 arguments) into one Go allocation with one weak.Pointer
// and one cleanup:
//  1. Holding a pointer to a single cell in the block keeps all sibling slots alive.
//  2. Explicitly releasing one cell frees only that slot while siblings stay live.
//  3. Dropping all pointers to the block allows SweepDroppedHostRoots after Go GC
//     to free every remaining slot in the block at once.
func TestHeapCallbackArgumentBlock(t *testing.T) {
	// Serial: triggers runtime.GC to verify weak.Pointer reclamation of CallbackArgBlock.
	h, err := New(Config{MinorTrigger: 32 << 20, VerifyMinor: true, VerifyHeap: true})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer h.Close()

	objs := make([]Ref, 8)
	vals := make([]Value, 8)
	for i := range objs {
		r, err := h.AllocObject(uint32(i+1), 1)
		if err != nil {
			t.Fatalf("AllocObject %d: %v", i, err)
		}
		objs[i] = r
		vals[i] = ObjectValue(r)
	}

	// Keep ONLY cell 5 (simulating a host callback saving one argument).
	var savedCell *RootCell
	func() {
		blk := h.NewCallbackArgBlock(vals)
		if blk.Count() != 8 {
			t.Fatalf("blk.Count() = %d, want 8", blk.Count())
		}
		// Explicitly release cell 0; cells 1..7 remain live.
		h.ReleaseHostRoot(blk.Cell(0))
		savedCell = blk.Cell(5)
	}()

	runtime.GC()
	h.SweepDroppedHostRoots()
	h.CollectMajor()

	if h.IsLive(objs[0]) {
		t.Fatal("explicitly released cell 0 object remained live")
	}
	for i := 1; i < 8; i++ {
		if !h.IsLive(objs[i]) {
			t.Fatalf("sibling cell %d object died while savedCell was live", i)
		}
	}
	if h.HostRootsLiveCount() != 7 {
		t.Fatalf("HostRootsLiveCount = %d, want 7", h.HostRootsLiveCount())
	}
	runtime.KeepAlive(savedCell)

	// Drop savedCell: the entire CallbackArgBlock becomes unreachable and all
	// 7 remaining slots are swept.
	savedCell = nil
	for i := 0; i < 10 && h.HostRootsLiveCount() > 0; i++ {
		runtime.GC()
		h.SweepDroppedHostRoots()
	}
	if h.HostRootsLiveCount() != 0 {
		t.Fatalf("HostRootsLiveCount = %d after dropping block, want 0", h.HostRootsLiveCount())
	}
	h.CollectMajor()
	st := h.MemoryStats()
	if st.LastMajorLiveCount != 0 || st.OccupiedLineBytes != 0 {
		t.Fatalf("objects survived after CallbackArgBlock became unreachable: liveCount=%d occupied=%d", st.LastMajorLiveCount, st.OccupiedLineBytes)
	}
}
