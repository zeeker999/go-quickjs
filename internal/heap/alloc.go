package heap

import (
	"math/bits"
	"runtime"
	"sync/atomic"
	"unsafe"
)

// Config configures a Heap instance (per-runtime, never package globals).
type Config struct {
	// MemoryLimit bounds the runtime's heap + external bytes (0 = unlimited).
	MemoryLimit uint64
	// MinorTrigger is the allocation bytes between minor collections (default 4 MiB).
	MinorTrigger uint64
	// MajorMinBytes is the minimum bytes-in-use before a growth-triggered major GC (default 16 MiB).
	MajorMinBytes uint64
	// LineSize is 128 (default) or 256 (for 10A fragmentation comparison).
	LineSize uintptr
	// PaperMarking enables Immix-paper conservative line marking (1-line hole skip)
	// for 10A comparison against exact line marking.
	PaperMarking bool
	// CopyingNurseryEmulation uses fresh empty blocks for each minor cycle
	// (no hole reuse) to bound copying-nursery allocation speed in replay.
	CopyingNurseryEmulation bool
	// MaxRemSetEntries caps the remembered set (0 = uncapped growth; set small
	// to deterministically test H-31 overflow).
	MaxRemSetEntries int
	// Stress triggers GC at safepoints where noGC == 0 and poisons swept lines.
	Stress bool
	// Poison overwrites swept lines with 0xDEAD_BEEF_DEAD_BEEF even without Stress.
	Poison bool
	// VerifyMinor runs an independent full-trace inclusion check before weak clearing.
	VerifyMinor bool
	// VerifyHeap checks heap invariants after every collection.
	VerifyHeap bool
	// Hooks allows tests to inject OS reservation/release behavior.
	Hooks *ReserveHooks
	// GoGC overrides runtime.GC() for deterministic dropped-host-value tests.
	GoGC func()
}

// MemoryStats reports disjoint memory categories (H-09, H-17, H-31).
type MemoryStats struct {
	LastMajorLiveBytes     uint64
	OccupiedLineBytes      uint64
	SmallAllocatedSinceGC  uint64
	LargeObjectBytes       uint64
	CommittedHeapBytes     uint64
	ReservedAddressBytes   uint64
	GoExternalBytes        uint64
	NonGoExternalBytes     uint64
	ChargeableGoStateBytes uint64
	CollectorMetaBytes     uint64
	MinorGCs               uint64
	MajorGCs               uint64
	RemSetOverflowMajors   uint64
	HostRootGoGCs          uint64
	DeferredAllocBytes     uint64
	TotalPauseNs           uint64
	MaxMinorPauseNs        uint64
	MaxMajorPauseNs        uint64
	BytesTracedMinor       uint64
	BytesTracedMajor       uint64
	MinorSurvivorBytes     uint64
	LastMajorLiveCount     uint64
	RememberedOwnersScan   uint64
	CardsScanned           uint64
	BytesByKind            [256]uint64
}

// HoleStats summarizes free holes across recyclable blocks for fragmentation analysis.
type HoleStats struct {
	RecyclableBlocks int
	FullBlocks       int
	FreeBlocks       int
	HoleCount        int
	TotalHoleBytes   uint64
	MinHoleBytes     uint64
	MaxHoleBytes     uint64
}

type losEntry struct {
	ref      Ref
	mem      []byte // committed OS span
	raw      []byte // full OS mapping on 32-bit
	allocSz  uint64 // object's allocSize
	spanSize uint64 // OS page-aligned span size
}

// SampleEvent is delivered when allocation sampling trips (H-22).
type SampleEvent struct {
	Ref   Ref
	Kind  Kind
	Bytes uint64
}

// Heap is one runtime's StickyImmix engine heap and collector.
type Heap struct {
	cfg       Config
	cage      *cage
	lineSize  uintptr
	lineShift uint
	firstLine int // first usable line index in a block (after BlockHeaderSize)
	numLines  int // total lines per 32 KiB block

	// Fast-path bump allocator state (cursor <= limit <= blockEnd).
	cursor            uintptr
	limit             uintptr
	blockEnd          uintptr
	cursorAtReconcile uintptr
	curBlock          *blockMeta

	// Medium-object overflow bump state (256 B .. 8,192 B).
	ovCursor   uintptr
	ovBlockEnd uintptr
	ovBlock    *blockMeta

	// Block lists.
	freeBlocks        []*blockMeta
	recyclableBlocks  []*blockMeta
	fullBlocks        []*blockMeta
	usedSinceGCBlocks []*blockMeta
	nextBlockIdx      uint32

	// Large Object Space (young & old lists for H-07).
	youngLOS []*losEntry
	oldLOS   []*losEntry

	// External Go-owned payloads (H-01, H-07).
	externs      externTable
	youngExterns []Ref
	oldExterns   []Ref

	// Collector state (H-24, H-25, H-31).
	totalAllocated uint64
	minorTrigger   uint64
	liveColor      uint8 // ColorOldA or ColorOldB
	remSet         []Ref
	remSetOverflow bool
	worklist       []Ref
	ephemerons     []Ref
	tempRoots      [8]Ref // transient internal roots kept live across internal GC triggers
	tempRootLen    int
	tempRecords    [4]recordRef // transient internal record roots kept live across internal GC triggers
	tempRecordLen  int

	// Value stacks, HandleScope stacks, and HostRoots (Stage 10B).
	stacks                   []*ValueStack
	handleVals               []Value
	handleValHigh            int
	handleAtoms              []uint32
	handleAtomHigh           int
	hostRoots                hostRootTable
	hostRootGoGCs            atomic.Uint64
	bgGoGCDone               atomic.Bool
	allocSinceGoGC           uint64
	pendingNonGoReleaseBytes uint64
	fruitlessLimitGCs        int

	// Record tables (shapes, templates, realms, modules, compiled code).
	records           [numRecordTables]recordTableState
	touchedRecords    []recordRef
	recordWorklist    []recordRef
	recordMarkGen     uint32
	recordMajorActive bool
	verifyRecordSeen  map[recordRef]bool
	verifyRecordWork  []recordRef

	// Entry guards, abnormal end, and deferred-bytes tracking (Stage 10B).
	entryDepth      int
	abnormalClosed  bool
	deferOwner      string
	deferredByOwner map[string]uint64

	// TracedRefs (e.g. WebAssembly references) and registered weak sweepers.
	tracedRefs   tracedRefTable
	weakSweepers []func(isMajor bool, isLive func(Ref) bool)

	// Allocation, budget, and trigger tracking (H-09, H-17, H-22).
	baselineBytes      uint64
	lastMajorInUse     uint64
	lastMajorLiveBytes uint64
	occupiedLineBytes  uint64
	smallAllocSinceGC  uint64
	allocSinceMinor    uint64 // small + LOS + external bytes since last GC (trigger)
	largeObjectBytes   uint64
	chargeableGoBytes  uint64
	gcDue              bool
	majorDue           bool
	noGCReconcile      bool
	noGC               int
	busy               bool // true during allocator/GC mutations (panic safety)
	closed             bool

	// Sampling state (H-22).
	sampling         bool
	bytesUntilSample uint64
	nextSampleFn     func() uint64
	onSample         func(SampleEvent)
	samplePending    bool

	// Root & tracing callbacks provided by the VM/embedder (or replay harness).
	TraceRoots       func(v *Visitor)
	TraceWeak        func(isMajor bool, isLive func(Ref) bool)
	TraceCustom      func(ref Ref, kind Kind, v *Visitor)
	CustomSize       func(ref Ref, kind Kind) uint64
	OnMajorStart     func()
	OnVisitAtom      func(v *Visitor, id uint32)
	OnVisitRecord    func(table RecordTable, id uint32)
	OnMinorVerify    func(missing []Ref) // optional test hook
	OnRememberedScan func(owner Ref)     // optional test hook for scan counts
	OnAfterMinor     func(MemoryStats)   // optional observer right after a minor GC
	OnAfterMajor     func(MemoryStats)   // optional observer right after a major GC

	// Cumulative statistics.
	stats MemoryStats
}

// New creates a new StickyImmix Heap with its virtual-memory cage.
func New(cfg Config) (*Heap, error) {
	if cfg.MinorTrigger == 0 {
		cfg.MinorTrigger = 4 << 20
	}
	if cfg.MajorMinBytes == 0 {
		cfg.MajorMinBytes = 16 << 20
	}
	if cfg.LineSize == 0 {
		cfg.LineSize = DefaultLineSize
	}
	if cfg.LineSize != 128 && cfg.LineSize != 256 {
		cfg.LineSize = DefaultLineSize
	}
	lineShift := uint(7)
	if cfg.LineSize == 256 {
		lineShift = 8
	}

	c, err := newCage(cfg.MemoryLimit, cfg.Hooks)
	if err != nil {
		return nil, err
	}
	remCap := 1024
	if cfg.MaxRemSetEntries > 0 && cfg.MaxRemSetEntries < remCap {
		remCap = cfg.MaxRemSetEntries
	}
	h := &Heap{
		cfg:          cfg,
		cage:         c,
		lineSize:     cfg.LineSize,
		lineShift:    lineShift,
		firstLine:    int(BlockHeaderSize / cfg.LineSize),
		numLines:     int(BlockSize / cfg.LineSize),
		externs:      newExternTable(),
		hostRoots:    newHostRootTable(),
		tracedRefs:   newTracedRefTable(),
		minorTrigger: cfg.MinorTrigger,
		liveColor:    ColorOldA,
		remSet:       make([]Ref, 0, remCap),
	}
	for i := range h.records {
		h.records[i] = newRecordTableState()
	}
	return h, nil
}

// Close releases all OS mappings owned by the heap (idempotent).
func (h *Heap) Close() {
	if h == nil || h.closed {
		return
	}
	h.closed = true
	// Clear extern table handles so Go payloads become unreachable.
	for i := 1; i < len(h.externs.slots); i++ {
		if h.externs.slots[i].InUse {
			h.externs.release(uint32(i))
		}
	}
	h.cage.close()
}

// Owner returns the mappingOwner to pass to runtime.KeepAlive across mapped accesses.
func (h *Heap) Owner() any { return h.cage.owner }

// KeepAlive keeps the heap's mappingOwner alive through the caller's last mapped access.
func (h *Heap) KeepAlive() { runtime.KeepAlive(h.cage.owner) }

// Broken reports whether a panic or abnormal exit left the heap mid-mutation.
func (h *Heap) Broken() bool { return h.busy }

// Closed reports whether Close has released the heap's OS mappings.
func (h *Heap) Closed() bool { return h.closed }

func (h *Heap) pushTempRoot(ref Ref) int {
	mark := h.tempRootLen
	if ref != RefNull {
		h.tempRoots[h.tempRootLen] = ref
		h.tempRootLen++
	}
	return mark
}

func (h *Heap) popTempRoots(mark int) {
	for i := mark; i < h.tempRootLen; i++ {
		h.tempRoots[i] = RefNull
	}
	h.tempRootLen = mark
}

func (h *Heap) pushTempRecord(table RecordTable, id uint32) int {
	mark := h.tempRecordLen
	if id != 0 {
		h.tempRecords[h.tempRecordLen] = recordRef{table: table, id: id}
		h.tempRecordLen++
	}
	return mark
}

func (h *Heap) popTempRecords(mark int) {
	for i := mark; i < h.tempRecordLen; i++ {
		h.tempRecords[i] = recordRef{}
	}
	h.tempRecordLen = mark
}

// EnterNoGC enters a bounded critical section where collection is deferred.
func (h *Heap) EnterNoGC() { h.noGC++ }

// LeaveNoGC leaves a bounded critical section and reconciles the bump limit
// when a trigger or limit update was deferred while noGC > 0.
func (h *Heap) LeaveNoGC() {
	if h.noGC > 0 {
		h.noGC--
		if h.noGC == 0 && h.noGCReconcile {
			h.leaveNoGCReconcile()
		}
	}
}

//go:noinline
func (h *Heap) leaveNoGCReconcile() {
	h.noGCReconcile = false
	h.reconcileLimit()
}

// NoGC returns the current collection-deferral depth.
func (h *Heap) NoGC() int { return h.noGC }

// LiveColor returns the current old-generation mark color.
func (h *Heap) LiveColor() uint8 { return h.liveColor }

// SetBaseline records the current charged bytes as the runtime's baseline.
func (h *Heap) SetBaseline() {
	h.reconcileConsumed()
	h.baselineBytes = h.rawChargedBytes()
	h.reconcileLimit()
}

// SetChargeableGoBytes updates ChargeableGoStateBytes and reconciles limits (H-17, H-22).
func (h *Heap) SetChargeableGoBytes(n uint64) {
	h.chargeableGoBytes = n
	h.reconcileLimit()
}

// SetDebugChecks updates per-heap GC stress, line poisoning, heap verification,
// and minor-GC barrier verification flags (used by parallel VM tests).
func (h *Heap) SetDebugChecks(stress, poison, verifyHeap, verifyMinor bool) {
	h.cfg.Stress = stress
	h.cfg.Poison = poison
	h.cfg.VerifyHeap = verifyHeap
	h.cfg.VerifyMinor = verifyMinor
	if stress {
		h.minorTrigger = 1
	} else if h.cfg.MinorTrigger > 0 {
		h.minorTrigger = h.cfg.MinorTrigger
	}
	h.reconcileLimit()
}

// EnableSampling configures allocation sampling via the unified limit (H-22).
func (h *Heap) EnableSampling(initialDistance uint64, nextFn func() uint64, onSample func(SampleEvent)) {
	h.reconcileConsumed()
	h.sampling = true
	h.bytesUntilSample = initialDistance
	h.nextSampleFn = nextFn
	h.onSample = onSample
	h.reconcileLimit()
}

// DisableSampling disables allocation sampling and restores bump limit.
func (h *Heap) DisableSampling() {
	h.reconcileConsumed()
	h.sampling = false
	h.bytesUntilSample = 0
	h.samplePending = false
	h.reconcileLimit()
}

// Header returns the 8-byte common header of object ref.
//
//go:nosplit
func (h *Heap) Header(ref Ref) *Header {
	return (*Header)(h.cage.ptrAt(ref))
}

// Ptr returns the unsafe.Pointer to ref inside mapped storage.
//
//go:nosplit
func (h *Heap) Ptr(ref Ref) unsafe.Pointer {
	return h.cage.ptrAt(ref)
}

// Addr returns the raw uintptr address of ref.
func (h *Heap) Addr(ref Ref) uintptr { return h.cage.addrOf(ref) }

// Base returns the cage base address (0 on 32-bit targets).
func (h *Heap) Base() uintptr { return h.cage.baseAddr }

// BumpPtrs returns pointers to the fast-path Immix bump cursor and limit.
func (h *Heap) BumpPtrs() (cursor, limit *uintptr) { return &h.cursor, &h.limit }

// RefOf converts a raw address inside mapped storage back to a Ref.
func (h *Heap) RefOf(addr uintptr) Ref { return h.cage.refOf(addr) }

// ValueArrayHeader returns the 16-byte header of a ValueArray / PropStore / EphemeronTable.
func (h *Heap) ValueArrayHeader(ref Ref) *ValueArrayHeader {
	return (*ValueArrayHeader)(h.cage.ptrAt(ref))
}

// ValueArraySlotPtr returns a pointer to slot idx of a ValueArray.
func (h *Heap) ValueArraySlotPtr(ref Ref, idx uint32) *Value {
	return (*Value)(unsafe.Add(h.cage.ptrAt(ref), uintptr(ValueArrayHdrSize)+uintptr(idx)*ValueSize))
}

// ObjectHeader returns the 16-byte ObjectHeader of ref.
func (h *Heap) ObjectHeader(ref Ref) *ObjectHeader {
	return (*ObjectHeader)(h.cage.ptrAt(ref))
}

// ArrayHeader returns the 32-byte ArrayHeader of ref.
func (h *Heap) ArrayHeader(ref Ref) *ArrayHeader {
	return (*ArrayHeader)(h.cage.ptrAt(ref))
}

// ExoticHeader returns the 32-byte ExoticHeader of ref.
func (h *Heap) ExoticHeader(ref Ref) *ExoticHeader {
	return (*ExoticHeader)(h.cage.ptrAt(ref))
}

// FunctionHeader returns the 48-byte FunctionHeader of ref.
func (h *Heap) FunctionHeader(ref Ref) *FunctionHeader {
	return (*FunctionHeader)(h.cage.ptrAt(ref))
}

// CellHeader returns the 16-byte CellHeader of ref.
func (h *Heap) CellHeader(ref Ref) *CellHeader {
	return (*CellHeader)(h.cage.ptrAt(ref))
}

// RawArrayHeader returns the 16-byte RawArrayHeader of ref.
func (h *Heap) RawArrayHeader(ref Ref) *RawArrayHeader {
	return (*RawArrayHeader)(h.cage.ptrAt(ref))
}

// RawArrayBytes returns the byte slice of a RawArray up to ByteCap.
func (h *Heap) RawArrayBytes(ref Ref) []byte {
	hdr := h.RawArrayHeader(ref)
	p := unsafe.Add(h.cage.ptrAt(ref), RawArrayHdrSize)
	return unsafe.Slice((*byte)(p), hdr.ByteCap)
}

// rawChargedBytes returns the exact non-overlapping charge before subtracting baseline (H-17).
func (h *Heap) rawChargedBytes() uint64 {
	return h.occupiedLineBytes +
		h.smallAllocSinceGC +
		h.largeObjectBytes +
		h.externs.goBytes +
		h.externs.nonGoBytes +
		h.chargeableGoBytes
}

func (h *Heap) chargedBytes() uint64 {
	raw := h.rawChargedBytes()
	if raw <= h.baselineBytes {
		return 0
	}
	return raw - h.baselineBytes
}

// reconcileConsumed accounts for bump bytes consumed since the last reconcile.
func (h *Heap) reconcileConsumed() {
	if h.cursor > h.cursorAtReconcile {
		delta := uint64(h.cursor - h.cursorAtReconcile)
		h.totalAllocated += delta
		h.smallAllocSinceGC += delta
		h.allocSinceMinor += delta
		h.allocSinceGoGC += delta
		h.recordDeferredBytes(delta)
		if h.sampling {
			if delta >= h.bytesUntilSample {
				h.bytesUntilSample = 0
				h.samplePending = true
			} else {
				h.bytesUntilSample -= delta
			}
		}
		h.cursorAtReconcile = h.cursor
	}
}

// reconcileLimit sets h.limit from all active bounds at once: physical block end,
// remaining MinorTrigger distance, remaining WithMemoryLimit budget, and
// sampling distance - 1 (H-22).
func (h *Heap) reconcileLimit() {
	h.reconcileConsumed()
	if h.curBlock == nil || h.cursor >= h.blockEnd {
		h.limit = h.cursor
		return
	}
	avail := uint64(h.blockEnd - h.cursor)
	if h.noGC > 0 {
		h.noGCReconcile = true
	}
	if h.noGC == 0 && !h.gcDue && h.minorTrigger > 0 {
		var remTrigger uint64
		if h.allocSinceMinor < h.minorTrigger {
			remTrigger = h.minorTrigger - h.allocSinceMinor
		}
		if remTrigger < avail {
			avail = remTrigger
		}
	}
	if h.cfg.MemoryLimit > 0 {
		charged := h.chargedBytes()
		var rem uint64
		if charged < h.cfg.MemoryLimit {
			rem = h.cfg.MemoryLimit - charged
		}
		if rem < avail {
			avail = rem
		}
	}
	if h.sampling {
		if h.samplePending || h.bytesUntilSample == 0 {
			avail = 0
		} else {
			allow := h.bytesUntilSample - 1
			if allow < avail {
				avail = allow
			}
		}
	}
	h.limit = h.cursor + uintptr(avail)
}

// AllocDynamic allocates alignedSize bytes in the appropriate space:
// sizes > MaxImmixObjSize (8,192 B) always go to LOS before any bump check (H-29).
func (h *Heap) AllocDynamic(size uint64, kind Kind) (Ref, error) {
	aligned := alignUp64(size, 8)
	if aligned < HeaderSize {
		aligned = HeaderSize
	}
	if aligned > MaxImmixObjSize {
		return h.allocLOS(aligned, kind)
	}
	return h.AllocImmix(aligned, kind)
}

// AllocImmix allocates an Immix-eligible object (size <= MaxImmixObjSize).
func (h *Heap) AllocImmix(size uint64, kind Kind) (Ref, error) {
	aligned := alignUp64(size, 8)
	if aligned > MaxImmixObjSize {
		return RefNull, ErrMemoryLimit
	}
	if uintptr(aligned) <= h.limit-h.cursor {
		ptr := h.cursor
		h.cursor += uintptr(aligned)
		ref := h.cage.refOf(ptr)
		h.initHeader(ref, kind, ColorYoung|FlagLogged)
		return ref, nil
	}
	return h.slowAlloc(aligned, kind)
}

// AllocFolded allocates a group of eligible individual Immix objects (each <= MaxImmixObjSize)
// in one contiguous bump when their checked sum <= MaxBlockPayload and fits a hole,
// falling back to smaller groups or ordinary per-object allocations otherwise (H-29, H-34).
func (h *Heap) AllocFolded(sizes []uint64, kinds []Kind) ([]Ref, error) {
	n := len(sizes)
	if n == 0 {
		return nil, nil
	}
	out := make([]Ref, n)
	if h.sampling {
		// Folding is disabled while sampling is active (H-22).
		for i := 0; i < n; i++ {
			ref, err := h.AllocDynamic(sizes[i], kinds[i])
			if err != nil {
				return nil, err
			}
			out[i] = ref
		}
		return out, nil
	}

	// Walk in maximal contiguous sub-groups whose checked sum <= MaxBlockPayload.
	i := 0
	for i < n {
		// Single oversize object goes straight to LOS.
		firstSz := alignUp64(sizes[i], 8)
		if firstSz > MaxImmixObjSize {
			ref, err := h.allocLOS(firstSz, kinds[i])
			if err != nil {
				return nil, err
			}
			out[i] = ref
			i++
			continue
		}
		var total uint64
		j := i
		for j < n {
			s := alignUp64(sizes[j], 8)
			if s > MaxImmixObjSize {
				break
			}
			if s > uint64(MaxBlockPayload)-total {
				break
			}
			total += s
			j++
		}
		// Try fast contiguous bump for [i, j).
		if uintptr(total) <= h.limit-h.cursor {
			ptr := h.cursor
			h.cursor += uintptr(total)
			for k := i; k < j; k++ {
				s := alignUp64(sizes[k], 8)
				ref := h.cage.refOf(ptr)
				h.initHeader(ref, kinds[k], ColorYoung|FlagLogged)
				out[k] = ref
				ptr += uintptr(s)
			}
			i = j
			continue
		}
		// Fallback: try acquiring a fresh/recyclable hole for the whole group if >1,
		// otherwise allocate individually (preserving forward progress on fragmented blocks, H-34).
		ref, err := h.slowAlloc(firstSz, kinds[i])
		if err != nil {
			return nil, err
		}
		out[i] = ref
		i++
	}
	return out, nil
}

func (h *Heap) initHeader(ref Ref, kind Kind, flags uint8) {
	hdr := h.Header(ref)
	hdr.Kind = kind
	hdr.Flags = flags
	hdr.Aux16 = 0
	hdr.Aux32 = 0
}

// checkBudgetAndTrigger runs GC if needed and checks WithMemoryLimit BEFORE granting
// an allocation of `need` bytes. A rejected allocation never consumes a sample (H-22).
func (h *Heap) checkBudgetAndTrigger(need uint64) error {
	h.reconcileConsumed()

	// Check minor trigger (defer via gcDue when noGC > 0).
	if h.gcDue || (h.minorTrigger > 0 && h.allocSinceMinor+need >= h.minorTrigger) {
		if h.noGC == 0 {
			h.CollectMinor()
		} else {
			h.gcDue = true
			h.noGCReconcile = true
		}
	}

	if h.cfg.MemoryLimit > 0 && h.chargedBytes()+need > h.cfg.MemoryLimit {
		if h.noGC > 0 {
			// Bounded critical section: cannot collect with unrooted locals (H-05).
			return ErrNeedGC
		}
		return h.reclaimForLimit(need)
	}
	return nil
}

// reclaimForLimit enforces Rules 1, 3, and 4 of "Values a host has dropped":
// runs Major GC; if < 1/32 of the limit remains free or need does not fit and
// host roots or pending non-Go releases exist, calls Go GC, sweeps cleared weak
// pointers, and runs a second Major GC; bounds fruitless limit collections to 4
// in a row.
func (h *Heap) reclaimForLimit(need uint64) error {
	h.CollectMajor()
	headroom := h.cfg.MemoryLimit / 32
	if headroom == 0 {
		headroom = 1
	}
	freeBytes := uint64(0)
	if charged := h.chargedBytes(); charged < h.cfg.MemoryLimit {
		freeBytes = h.cfg.MemoryLimit - charged
	}
	if (freeBytes < headroom || h.chargedBytes()+need > h.cfg.MemoryLimit) &&
		(h.hostRoots.liveCount > 0 || h.pendingNonGoReleaseBytes > 0) {
		h.goGC()
		h.SweepDroppedHostRoots()
		h.CollectMajor()
		freeBytes = 0
		if charged := h.chargedBytes(); charged < h.cfg.MemoryLimit {
			freeBytes = h.cfg.MemoryLimit - charged
		}
	}
	if freeBytes < headroom {
		h.fruitlessLimitGCs++
		if h.fruitlessLimitGCs >= 4 {
			return ErrMemoryLimit
		}
	} else {
		h.fruitlessLimitGCs = 0
	}
	if h.chargedBytes()+need > h.cfg.MemoryLimit {
		return ErrMemoryLimit
	}
	return nil
}

// reclaimForCage runs Major GC (and Rule 1 Go GC + dropped host-root sweep if
// host roots exist) when physical cage/chunk space is exhausted.
func (h *Heap) reclaimForCage() {
	h.CollectMajor()
	if h.hostRoots.liveCount > 0 || h.pendingNonGoReleaseBytes > 0 {
		h.goGC()
		h.SweepDroppedHostRoots()
		h.CollectMajor()
	}
}

func (h *Heap) recordSampleIfDue(ref Ref, kind Kind, size uint64) {
	if !h.sampling {
		return
	}
	// If sample was already due or crossed by this allocation, fire it and draw next distance.
	if h.samplePending || size >= h.bytesUntilSample {
		h.samplePending = false
		if h.onSample != nil {
			h.onSample(SampleEvent{Ref: ref, Kind: kind, Bytes: size})
		}
		if h.nextSampleFn != nil {
			h.bytesUntilSample = h.nextSampleFn()
		} else {
			h.bytesUntilSample = 512 << 10
		}
	} else {
		h.bytesUntilSample -= size
	}
}

func (h *Heap) slowAlloc(size uint64, kind Kind) (Ref, error) {
	if err := h.checkBudgetAndTrigger(size); err != nil {
		return RefNull, err
	}

	// If sampling or budget clamped limit inside an existing hole that still has physical room:
	if h.curBlock != nil && uintptr(size) <= h.blockEnd-h.cursor {
		ptr := h.cursor
		h.cursor += uintptr(size)
		h.cursorAtReconcile = h.cursor
		h.totalAllocated += size
		h.smallAllocSinceGC += size
		h.allocSinceMinor += size
		h.allocSinceGoGC += size
		h.recordDeferredBytes(size)
		ref := h.cage.refOf(ptr)
		h.initHeader(ref, kind, ColorYoung|FlagLogged)
		h.recordSampleIfDue(ref, kind, size)
		h.reconcileLimit()
		return ref, nil
	}

	// Medium objects (256 B .. 8,192 B) that don't fit the current small hole go
	// into the dedicated overflow block so they don't waste small holes.
	if size >= 256 && h.curBlock != nil && h.curBlock.state == blockRecyclable {
		if ref, ok, err := h.allocFromOverflow(size, kind); ok || err != nil {
			return ref, err
		}
	}

	// Refill bump cursor from next hole in current block, recyclable blocks, or a new block.
	if err := h.refillBump(size); err != nil {
		if h.noGC == 0 {
			h.reclaimForCage()
			if h.cfg.MemoryLimit > 0 && h.chargedBytes()+size > h.cfg.MemoryLimit {
				return RefNull, ErrMemoryLimit
			}
			if err2 := h.refillBump(size); err2 != nil {
				return RefNull, ErrMemoryLimit
			}
		} else {
			return RefNull, ErrMemoryLimit
		}
	}

	ptr := h.cursor
	h.cursor += uintptr(size)
	h.cursorAtReconcile = h.cursor
	h.totalAllocated += size
	h.smallAllocSinceGC += size
	h.allocSinceMinor += size
	h.allocSinceGoGC += size
	h.recordDeferredBytes(size)
	ref := h.cage.refOf(ptr)
	h.initHeader(ref, kind, ColorYoung|FlagLogged)
	h.recordSampleIfDue(ref, kind, size)
	h.reconcileLimit()
	return ref, nil
}

func (h *Heap) allocFromOverflow(size uint64, kind Kind) (Ref, bool, error) {
	if h.ovBlock == nil || uintptr(size) > h.ovBlockEnd-h.ovCursor {
		blk, err := h.acquireFreeBlock()
		if err != nil {
			return RefNull, false, nil // fall back to normal refill / GC path
		}
		if h.ovBlock != nil {
			h.ovBlock.inOverflow = false
			// h.ovBlock is already in usedSinceGCBlocks; it will be classified on sweep.
		}
		blk.inOverflow = true
		blk.usedSinceGC = true
		h.usedSinceGCBlocks = append(h.usedSinceGCBlocks, blk)
		h.ovBlock = blk
		h.ovCursor = blk.baseAddr + BlockHeaderSize
		h.ovBlockEnd = blk.baseAddr + BlockSize
	}
	ptr := h.ovCursor
	h.ovCursor += uintptr(size)
	h.totalAllocated += size
	h.smallAllocSinceGC += size
	h.allocSinceMinor += size
	h.allocSinceGoGC += size
	h.recordDeferredBytes(size)
	ref := h.cage.refOf(ptr)
	h.initHeader(ref, kind, ColorYoung|FlagLogged)
	h.recordSampleIfDue(ref, kind, size)
	h.reconcileLimit()
	return ref, true, nil
}

func (h *Heap) refillBump(need uint64) error {
	// 1. Try next hole in curBlock.
	if h.curBlock != nil {
		for h.curBlock.holeIdx < len(h.curBlock.holes) {
			hl := h.curBlock.holes[h.curBlock.holeIdx]
			h.curBlock.holeIdx++
			if uint64(hl.end-hl.start) >= need {
				h.cursor = hl.start
				h.blockEnd = hl.end
				h.cursorAtReconcile = h.cursor
				return nil
			}
		}
		// Exhausted curBlock (already tracked in usedSinceGCBlocks; classified on sweep).
		h.curBlock = nil
		h.cursor = 0
		h.limit = 0
		h.blockEnd = 0
		h.cursorAtReconcile = 0
	}

	// 2. Try recyclable blocks (skipped in CopyingNurseryEmulation mode).
	if !h.cfg.CopyingNurseryEmulation {
		for len(h.recyclableBlocks) > 0 {
			n := len(h.recyclableBlocks) - 1
			blk := h.recyclableBlocks[n]
			h.recyclableBlocks[n] = nil
			h.recyclableBlocks = h.recyclableBlocks[:n]
			for blk.holeIdx < len(blk.holes) {
				hl := blk.holes[blk.holeIdx]
				blk.holeIdx++
				if uint64(hl.end-hl.start) >= need {
					if !blk.usedSinceGC {
						blk.usedSinceGC = true
						h.usedSinceGCBlocks = append(h.usedSinceGCBlocks, blk)
					}
					h.curBlock = blk
					h.cursor = hl.start
					h.blockEnd = hl.end
					h.cursorAtReconcile = h.cursor
					return nil
				}
			}
			// No hole large enough for `need`, untouched since last GC.
			blk.state = blockFull
			h.fullBlocks = append(h.fullBlocks, blk)
		}
	}

	// 3. Acquire a fresh free block.
	blk, err := h.acquireFreeBlock()
	if err != nil {
		return err
	}
	blk.usedSinceGC = true
	h.usedSinceGCBlocks = append(h.usedSinceGCBlocks, blk)
	h.curBlock = blk
	h.cursor = blk.baseAddr + BlockHeaderSize
	h.blockEnd = blk.baseAddr + BlockSize
	h.cursorAtReconcile = h.cursor
	return nil
}

func (h *Heap) acquireFreeBlock() (*blockMeta, error) {
	if n := len(h.freeBlocks); n > 0 {
		blk := h.freeBlocks[n-1]
		h.freeBlocks[n-1] = nil
		h.freeBlocks = h.freeBlocks[:n-1]
		blk.clearLineMarks(h.numLines)
		blk.markedLines = 0
		blk.holes = blk.holes[:0]
		blk.holeIdx = 0
		blk.state = blockRecyclable
		blk.chunk.usedBlks++
		return blk, nil
	}
	ch, err := h.cage.acquireChunk()
	if err != nil {
		return nil, err
	}
	const blocksPerChunk = ChunkSize / BlockSize
	if len(ch.blocks) == 0 {
		ch.blocks = make([]*blockMeta, blocksPerChunk)
		for i := 0; i < blocksPerChunk; i++ {
			off := uintptr(i) * BlockSize
			baseAddr := ch.base + off
			basePtr := unsafe.Add(unsafe.Pointer(unsafe.SliceData(ch.mem)), off)
			hdr := (*blockHeader)(basePtr)
			idx := h.nextBlockIdx
			h.nextBlockIdx++
			hdr.blockIdx = idx
			blk := &blockMeta{
				chunk:    ch,
				idx:      idx,
				baseAddr: baseAddr,
				basePtr:  basePtr,
				hdr:      hdr,
				state:    blockFree,
			}
			blk.clearLineMarks(h.numLines)
			ch.blocks[i] = blk
			h.freeBlocks = append(h.freeBlocks, blk)
		}
	} else {
		// Recommitted 64-bit chunk: re-initialize block headers and return blocks to freeBlocks.
		for _, blk := range ch.blocks {
			blk.hdr.blockIdx = blk.idx
			blk.clearLineMarks(h.numLines)
			blk.markedLines = 0
			blk.holes = blk.holes[:0]
			blk.holeIdx = 0
			blk.state = blockFree
			blk.usedSinceGC = false
			blk.inOverflow = false
			h.freeBlocks = append(h.freeBlocks, blk)
		}
	}
	return h.acquireFreeBlock()
}

func (h *Heap) allocLOS(size uint64, kind Kind) (Ref, error) {
	if err := h.checkBudgetAndTrigger(size); err != nil {
		return RefNull, err
	}
	ref, mem, raw, err := h.cage.allocLOSSpan(size)
	if err != nil {
		if h.noGC == 0 {
			h.reclaimForCage()
			if h.cfg.MemoryLimit > 0 && h.chargedBytes()+size > h.cfg.MemoryLimit {
				return RefNull, ErrMemoryLimit
			}
			ref, mem, raw, err = h.cage.allocLOSSpan(size)
		}
		if err != nil {
			return RefNull, ErrMemoryLimit
		}
	}
	h.initHeader(ref, kind, ColorYoung|FlagLogged|FlagLargeObj)
	entry := &losEntry{
		ref:      ref,
		mem:      mem,
		raw:      raw,
		allocSz:  size,
		spanSize: uint64(len(mem)),
	}
	h.youngLOS = append(h.youngLOS, entry)
	// H-17: LOS increments LargeObjectBytes (and allocSinceMinor for trigger),
	// NEVER SmallAllocatedSinceGC!
	h.totalAllocated += size
	h.largeObjectBytes += size
	h.allocSinceMinor += size
	h.allocSinceGoGC += size
	h.recordDeferredBytes(size)
	h.recordSampleIfDue(ref, kind, size)
	h.reconcileLimit()
	return ref, nil
}

// --- Typed allocators (initializing recycled holes safely per H-16) ---

// AllocValueArray allocates a ValueArray, PropStore, or EphemeronTable using
// the single checked 64-bit size calculation (H-35). Card table bytes are
// zeroed and initLen starts at 0.
func (h *Heap) AllocValueArray(kind Kind, allocCap uint32) (Ref, error) {
	// Fast path for small uncarded ValueArrays (allocCap <= CardThreshold => <= 4,112 B).
	if allocCap <= CardThreshold {
		sz := uintptr(ValueArrayHdrSize) + uintptr(allocCap)*ValueSize
		if sz <= h.limit-h.cursor {
			addr := h.cursor
			h.cursor = addr + sz
			ref := h.cage.refOf(addr)
			hdr := (*ValueArrayHeader)(h.cage.ptrAt(ref))
			hdr.Kind = kind
			hdr.Flags = ColorYoung | FlagLogged
			hdr.Aux16 = 0
			hdr.Aux32 = 0
			hdr.AllocCap = allocCap
			hdr.InitLen = 0
			return ref, nil
		}
		ref, err := h.slowAlloc(uint64(sz), kind)
		if err != nil {
			return RefNull, err
		}
		hdr := h.ValueArrayHeader(ref)
		hdr.AllocCap = allocCap
		hdr.InitLen = 0
		return ref, nil
	}
	allocSize, carded, ok := ValueArraySize(allocCap)
	if !ok {
		return RefNull, ErrMemoryLimit
	}
	ref, err := h.AllocDynamic(allocSize, kind)
	if err != nil {
		return RefNull, err
	}
	hdr := h.ValueArrayHeader(ref)
	if carded {
		hdr.Flags |= FlagCarded
	}
	hdr.AllocCap = allocCap
	hdr.InitLen = 0
	if carded {
		h.clearCards(ref, allocCap)
	}
	return ref, nil
}

// AllocRawArray allocates a zeroed noscan byte array of byteCap bytes (H-16).
func (h *Heap) AllocRawArray(byteCap uint32) (Ref, error) {
	allocSize, ok := RawArraySize(byteCap)
	if !ok {
		return RefNull, ErrMemoryLimit
	}
	ref, err := h.AllocDynamic(allocSize, KindRawArray)
	if err != nil {
		return RefNull, err
	}
	hdr := h.RawArrayHeader(ref)
	hdr.ByteCap = byteCap
	hdr.ByteLen = byteCap
	if byteCap > 0 {
		zeroRegion(unsafe.Add(h.cage.ptrAt(ref), RawArrayHdrSize), uintptr(byteCap))
	}
	return ref, nil
}

// AllocObject allocates an ordinary Object with inlineCap inline property slots.
func (h *Heap) AllocObject(shapeID uint32, inlineCap uint8) (Ref, error) {
	sz := uintptr(ObjectHdrSize) + uintptr(inlineCap)*ValueSize
	var ref Ref
	var ptr unsafe.Pointer
	if sz <= h.limit-h.cursor {
		addr := h.cursor
		h.cursor = addr + sz
		ref = h.cage.refOf(addr)
		ptr = h.cage.ptrAt(ref)
		obj := (*ObjectHeader)(ptr)
		obj.Kind = KindObject
		obj.Flags = ColorYoung | FlagLogged
		obj.Aux16 = 0
		obj.Aux32 = shapeID
		obj.InlineCap = inlineCap
		obj.Valn = 0
		obj.Extra16 = 0
		if inlineCap > 0 {
			obj.Vals = h.cage.refOf(addr + ObjectHdrSize)
		} else {
			obj.Vals = RefNull
		}
		return ref, nil
	}
	var err error
	mark := h.pushTempRecord(RecordShape, shapeID)
	ref, err = h.slowAlloc(uint64(sz), KindObject)
	h.popTempRecords(mark)
	if err != nil {
		return RefNull, err
	}
	obj := h.ObjectHeader(ref)
	obj.Aux32 = shapeID
	obj.InlineCap = inlineCap
	obj.Valn = 0
	obj.Extra16 = 0
	if inlineCap > 0 {
		obj.Vals = h.cage.refOf(h.cage.addrOf(ref) + ObjectHdrSize)
	} else {
		obj.Vals = RefNull
	}
	return ref, nil
}

// AllocObjectBatch allocates len(dst) ordinary KindObjects sharing shapeID,
// inlineCap, and objFlags into dst, advancing *count after each burst so
// any mid-batch collection traces already-populated entries via the pool root.
func (h *Heap) AllocObjectBatch(shapeID uint32, inlineCap uint8, flags uint16, dst []uint32, count *uint64) error {
	sz := uintptr(ObjectHdrSize) + uintptr(inlineCap)*ValueSize
	i := 0
	nDst := len(dst)
	if is64Bit == 1 {
		basePtr := h.cage.basePtr
		baseAddr := h.cage.baseAddr
		hdr0 := uint64(KindObject) | uint64(ColorYoung|FlagLogged)<<8 | uint64(flags)<<16 | uint64(shapeID)<<32
		hdr1Hi := uint64(inlineCap) << 32
		refStep := Ref(sz >> refShift)
		valsDelta := Ref(ObjectHdrSize >> refShift)
		for i < nDst {
			avail := h.limit - h.cursor
			if avail >= sz {
				burst := int(avail / sz)
				if rem := nDst - i; burst > rem {
					burst = rem
				}
				off := h.cursor - baseAddr
				p := unsafe.Add(basePtr, off)
				ref := Ref(off >> refShift)
				sub := dst[i : i+burst]
				if inlineCap > 0 {
					for j := range sub {
						*(*uint64)(p) = hdr0
						*(*uint64)(unsafe.Add(p, 8)) = uint64(ref+valsDelta) | hdr1Hi
						sub[j] = uint32(ref)
						p = unsafe.Add(p, sz)
						ref += refStep
					}
				} else {
					for j := range sub {
						*(*uint64)(p) = hdr0
						*(*uint64)(unsafe.Add(p, 8)) = hdr1Hi
						sub[j] = uint32(ref)
						p = unsafe.Add(p, sz)
						ref += refStep
					}
				}
				h.cursor += uintptr(burst) * sz
				i += burst
				*count = uint64(i)
				continue
			}
			mark := h.pushTempRecord(RecordShape, shapeID)
			ref, err := h.slowAlloc(uint64(sz), KindObject)
			h.popTempRecords(mark)
			if err != nil {
				return err
			}
			obj := h.ObjectHeader(ref)
			obj.Aux16 = flags
			obj.Aux32 = shapeID
			obj.InlineCap = inlineCap
			obj.Valn = 0
			obj.Extra16 = 0
			if inlineCap > 0 {
				obj.Vals = h.cage.refOf(h.cage.addrOf(ref) + ObjectHdrSize)
			} else {
				obj.Vals = RefNull
			}
			dst[i] = uint32(ref)
			i++
			*count = uint64(i)
		}
		return nil
	}
	for i < nDst {
		var ref Ref
		if sz <= h.limit-h.cursor {
			addr := h.cursor
			h.cursor = addr + sz
			ref = h.cage.refOf(addr)
			obj := (*ObjectHeader)(h.cage.ptrAt(ref))
			obj.Kind = KindObject
			obj.Flags = ColorYoung | FlagLogged
			obj.Aux16 = flags
			obj.Aux32 = shapeID
			obj.InlineCap = inlineCap
			obj.Valn = 0
			obj.Extra16 = 0
			if inlineCap > 0 {
				obj.Vals = h.cage.refOf(addr + ObjectHdrSize)
			} else {
				obj.Vals = RefNull
			}
		} else {
			mark := h.pushTempRecord(RecordShape, shapeID)
			var err error
			ref, err = h.slowAlloc(uint64(sz), KindObject)
			h.popTempRecords(mark)
			if err != nil {
				return err
			}
			obj := h.ObjectHeader(ref)
			obj.Aux16 = flags
			obj.Aux32 = shapeID
			obj.InlineCap = inlineCap
			obj.Valn = 0
			obj.Extra16 = 0
			if inlineCap > 0 {
				obj.Vals = h.cage.refOf(h.cage.addrOf(ref) + ObjectHdrSize)
			} else {
				obj.Vals = RefNull
			}
		}
		dst[i] = uint32(ref)
		i++
		*count = uint64(i)
	}
	return nil
}

// AllocSharedArrayBatch allocates len(dst) 32-byte KindArray headers sharing
// an existing ValueArray elements store (elemsRef, length) with shapeID and
// flags (including ObjFlagSharedElems), advancing *count after each burst.
func (h *Heap) AllocSharedArrayBatch(shapeID uint32, elemsRef Ref, length uint32, flags uint16, dst []uint32, count *uint64) error {
	i := 0
	nDst := len(dst)
	storeRef := RefNull
	if elemsRef != RefNull {
		storeRef = h.cage.refOf(h.cage.addrOf(elemsRef) - ValueArrayHdrSize)
	}
	if is64Bit == 1 {
		basePtr := h.cage.basePtr
		baseAddr := h.cage.baseAddr
		arrHdr0 := uint64(KindArray) | uint64(ColorYoung|FlagLogged)<<8 | uint64(flags)<<16 | uint64(shapeID)<<32
		word2 := uint64(elemsRef) | uint64(length)<<32
		const sz = uintptr(ArrayHdrSize)
		const refStep = Ref(ArrayHdrSize >> refShift)
		for i < nDst {
			avail := h.limit - h.cursor
			if avail >= sz {
				burst := int(avail / sz)
				if rem := nDst - i; burst > rem {
					burst = rem
				}
				off := h.cursor - baseAddr
				p := unsafe.Add(basePtr, off)
				ref := Ref(off >> refShift)
				sub := dst[i : i+burst]
				for j := range sub {
					*(*uint64)(p) = arrHdr0
					*(*uint64)(unsafe.Add(p, 8)) = 0
					*(*uint64)(unsafe.Add(p, 16)) = word2
					*(*uint64)(unsafe.Add(p, 24)) = 0
					sub[j] = uint32(ref)
					p = unsafe.Add(p, sz)
					ref += refStep
				}
				h.cursor += uintptr(burst) * sz
				i += burst
				*count = uint64(i)
				continue
			}
			markRoot := h.pushTempRoot(storeRef)
			markRec := h.pushTempRecord(RecordShape, shapeID)
			ref, err := h.slowAlloc(uint64(sz), KindArray)
			h.popTempRecords(markRec)
			h.popTempRoots(markRoot)
			if err != nil {
				return err
			}
			arr := h.ArrayHeader(ref)
			arr.Aux16 = flags
			arr.Aux32 = shapeID
			arr.Vals = RefNull
			arr.InlineCap = 0
			arr.Valn = 0
			arr.Extra16 = 0
			arr.Elems = elemsRef
			arr.Length = length
			arr.ArrayLen = 0
			arr.DensifyAt = 0
			dst[i] = uint32(ref)
			i++
			*count = uint64(i)
		}
		return nil
	}
	for i < nDst {
		markRoot := h.pushTempRoot(storeRef)
		ref, err := h.AllocArrayWithFlags(shapeID, 0, flags)
		h.popTempRoots(markRoot)
		if err != nil {
			return err
		}
		arr := h.ArrayHeader(ref)
		arr.Elems = elemsRef
		arr.Length = length
		arr.ArrayLen = 0
		dst[i] = uint32(ref)
		i++
		*count = uint64(i)
	}
	return nil
}

// AllocFlatASCIIBatch allocates len(dst) uninitialized KindFlatASCIIString
// objects each with room bytes of inline payload capacity (room <= MaxImmixObjSize-StringHdrSize),
// advancing *count after each burst so any mid-batch collection traces
// already-populated entries via the pool root. Callers overwrite Length,
// ByteLen, and payload bytes before publishing a string to JS.
func (h *Heap) AllocFlatASCIIBatch(room int, dst []uint32, count *uint64) error {
	sz := uintptr(alignUp64(uint64(StringHdrSize)+uint64(room), 8))
	i := 0
	nDst := len(dst)
	if is64Bit == 1 {
		basePtr := h.cage.basePtr
		baseAddr := h.cage.baseAddr
		hdr0 := uint64(KindFlatASCIIString) | uint64(ColorYoung|FlagLogged)<<8 | uint64(StrFlagASCII)<<16
		hdr1 := uint64(uint32(room)) | uint64(uint32(room))<<32
		refStep := Ref(sz >> refShift)
		for i < nDst {
			avail := h.limit - h.cursor
			if avail >= sz {
				burst := int(avail / sz)
				if rem := nDst - i; burst > rem {
					burst = rem
				}
				off := h.cursor - baseAddr
				p := unsafe.Add(basePtr, off)
				ref := Ref(off >> refShift)
				sub := dst[i : i+burst]
				for j := range sub {
					*(*uint64)(p) = hdr0
					*(*uint64)(unsafe.Add(p, 8)) = hdr1
					sub[j] = uint32(ref)
					p = unsafe.Add(p, sz)
					ref += refStep
				}
				h.cursor += uintptr(burst) * sz
				i += burst
				*count = uint64(i)
				continue
			}
			ref, err := h.slowAlloc(uint64(sz), KindFlatASCIIString)
			if err != nil {
				return err
			}
			sh := (*StringHeader)(h.cage.ptrAt(ref))
			sh.Aux16 = StrFlagASCII
			sh.Aux32 = 0
			sh.Length = uint32(room)
			sh.ByteLen = uint32(room)
			dst[i] = uint32(ref)
			i++
			*count = uint64(i)
		}
		return nil
	}
	for i < nDst {
		ref, _, err := h.AllocFlatASCIIBytes(room)
		if err != nil {
			return err
		}
		dst[i] = uint32(ref)
		i++
		*count = uint64(i)
	}
	return nil
}

// AllocArrayBatch allocates len(dst) dense KindArray objects (inlineCap=0,
// InitLen=0, Length=0, ArrayLen=0) sharing shapeID, elemCap, and flags,
// advancing *count after each burst so any mid-batch collection traces
// already-populated entries via the pool root.
func (h *Heap) AllocArrayBatch(shapeID uint32, elemCap uint32, flags uint16, dst []uint32, count *uint64) error {
	i := 0
	nDst := len(dst)
	if is64Bit == 1 && elemCap <= CardThreshold {
		vaSz := uintptr(0)
		if elemCap > 0 {
			vaSz = uintptr(ValueArrayHdrSize) + uintptr(elemCap)*ValueSize
		}
		pairSz := uintptr(ArrayHdrSize) + vaSz
		if pairSz <= MaxImmixObjSize {
			basePtr := h.cage.basePtr
			baseAddr := h.cage.baseAddr
			arrHdr0 := uint64(KindArray) | uint64(ColorYoung|FlagLogged)<<8 | uint64(flags)<<16 | uint64(shapeID)<<32
			vaHdr0 := uint64(KindValueArray) | uint64(ColorYoung|FlagLogged)<<8
			vaHdr1 := uint64(elemCap) // AllocCap=elemCap, InitLen=0
			refStep := Ref(pairSz >> refShift)
			elemsDelta := Ref((ArrayHdrSize + ValueArrayHdrSize) >> refShift)
			for i < nDst {
				avail := h.limit - h.cursor
				if avail >= pairSz {
					burst := int(avail / pairSz)
					if rem := nDst - i; burst > rem {
						burst = rem
					}
					off := h.cursor - baseAddr
					p := unsafe.Add(basePtr, off)
					ref := Ref(off >> refShift)
					sub := dst[i : i+burst]
					if elemCap > 0 {
						for j := range sub {
							*(*uint64)(p) = arrHdr0
							*(*uint64)(unsafe.Add(p, 8)) = 0
							*(*uint64)(unsafe.Add(p, 16)) = uint64(ref + elemsDelta)
							*(*uint64)(unsafe.Add(p, 24)) = 0
							*(*uint64)(unsafe.Add(p, ArrayHdrSize)) = vaHdr0
							*(*uint64)(unsafe.Add(p, ArrayHdrSize+8)) = vaHdr1
							sub[j] = uint32(ref)
							p = unsafe.Add(p, pairSz)
							ref += refStep
						}
					} else {
						for j := range sub {
							*(*uint64)(p) = arrHdr0
							*(*uint64)(unsafe.Add(p, 8)) = 0
							*(*uint64)(unsafe.Add(p, 16)) = 0
							*(*uint64)(unsafe.Add(p, 24)) = 0
							sub[j] = uint32(ref)
							p = unsafe.Add(p, pairSz)
							ref += refStep
						}
					}
					h.cursor += uintptr(burst) * pairSz
					i += burst
					*count = uint64(i)
					continue
				}
				ref, err := h.AllocArrayWithFlags(shapeID, 0, flags)
				if err != nil {
					return err
				}
				if elemCap > 0 {
					mark := h.pushTempRoot(ref)
					store, err := h.AllocValueArray(KindValueArray, elemCap)
					h.popTempRoots(mark)
					if err != nil {
						return err
					}
					h.ObjSetElems(ref, store)
				}
				dst[i] = uint32(ref)
				i++
				*count = uint64(i)
			}
			return nil
		}
	}
	for i < nDst {
		ref, err := h.AllocArrayWithFlags(shapeID, 0, flags)
		if err != nil {
			return err
		}
		if elemCap > 0 {
			mark := h.pushTempRoot(ref)
			store, err := h.AllocValueArray(KindValueArray, elemCap)
			h.popTempRoots(mark)
			if err != nil {
				return err
			}
			h.ObjSetElems(ref, store)
		}
		dst[i] = uint32(ref)
		i++
		*count = uint64(i)
	}
	return nil
}

// AllocArray allocates an Array with inlineCap inline property slots.
func (h *Heap) AllocArray(shapeID uint32, inlineCap uint8) (Ref, error) {
	return h.AllocArrayWithFlags(shapeID, inlineCap, 0)
}

// AllocArrayWithFlags allocates a KindArray with inlineCap inline slots and
// initial objFlags in Aux16.
func (h *Heap) AllocArrayWithFlags(shapeID uint32, inlineCap uint8, objFlags uint16) (Ref, error) {
	sz := uintptr(ArrayHdrSize) + uintptr(inlineCap)*ValueSize
	if sz <= h.limit-h.cursor {
		addr := h.cursor
		h.cursor = addr + sz
		ref := h.cage.refOf(addr)
		p := h.cage.ptrAt(ref)
		*(*uint64)(p) = uint64(KindArray) | uint64(ColorYoung|FlagLogged)<<8 | uint64(objFlags)<<16 | uint64(shapeID)<<32
		var word1 uint64
		if inlineCap > 0 {
			word1 = uint64(h.cage.refOf(addr+ArrayHdrSize)) | uint64(inlineCap)<<32
		}
		*(*uint64)(unsafe.Add(p, 8)) = word1
		*(*uint64)(unsafe.Add(p, 16)) = 0
		*(*uint64)(unsafe.Add(p, 24)) = 0
		return ref, nil
	}
	return h.allocArraySlow(shapeID, inlineCap, objFlags, sz)
}

//go:noinline
func (h *Heap) allocArraySlow(shapeID uint32, inlineCap uint8, objFlags uint16, sz uintptr) (Ref, error) {
	mark := h.pushTempRecord(RecordShape, shapeID)
	ref, err := h.slowAlloc(uint64(sz), KindArray)
	h.popTempRecords(mark)
	if err != nil {
		return RefNull, err
	}
	arr := h.ArrayHeader(ref)
	arr.Aux16 = objFlags
	arr.Aux32 = shapeID
	arr.InlineCap = inlineCap
	arr.Valn = 0
	arr.Extra16 = 0
	arr.Elems = RefNull
	arr.Length = 0
	arr.ArrayLen = 0
	arr.DensifyAt = 0
	if inlineCap > 0 {
		arr.Vals = h.cage.refOf(h.cage.addrOf(ref) + ArrayHdrSize)
	} else {
		arr.Vals = RefNull
	}
	return ref, nil
}

// AllocExotic allocates an Exotic object (or ordinary object with ObjFlagHasExt).
func (h *Heap) AllocExotic(kind Kind, shapeID uint32, inlineCap uint8, objFlags uint16) (Ref, error) {
	sz := uintptr(ExoticHdrSize) + uintptr(inlineCap)*ValueSize
	if sz <= h.limit-h.cursor {
		addr := h.cursor
		h.cursor = addr + sz
		ref := h.cage.refOf(addr)
		p := h.cage.ptrAt(ref)
		*(*uint64)(p) = uint64(kind) | uint64(ColorYoung|FlagLogged)<<8 | uint64(objFlags)<<16 | uint64(shapeID)<<32
		var word1 uint64
		if inlineCap > 0 {
			word1 = uint64(h.cage.refOf(addr+ExoticHdrSize)) | uint64(inlineCap)<<32
		}
		*(*uint64)(unsafe.Add(p, 8)) = word1
		*(*uint64)(unsafe.Add(p, 16)) = 0
		*(*uint64)(unsafe.Add(p, 24)) = 0
		return ref, nil
	}
	return h.allocExoticSlow(kind, shapeID, inlineCap, objFlags, sz)
}

//go:noinline
func (h *Heap) allocExoticSlow(kind Kind, shapeID uint32, inlineCap uint8, objFlags uint16, sz uintptr) (Ref, error) {
	mark := h.pushTempRecord(RecordShape, shapeID)
	ref, err := h.slowAlloc(uint64(sz), kind)
	h.popTempRecords(mark)
	if err != nil {
		return RefNull, err
	}
	ex := h.ExoticHeader(ref)
	ex.Aux16 = objFlags
	ex.Aux32 = shapeID
	ex.InlineCap = inlineCap
	ex.Valn = 0
	ex.Extra16 = 0
	ex.Elems = RefNull
	ex.Length = 0
	ex.Extern = 0
	ex.Pad2 = 0
	if inlineCap > 0 {
		ex.Vals = h.cage.refOf(h.cage.addrOf(ref) + ExoticHdrSize)
	} else {
		ex.Vals = RefNull
	}
	return ref, nil
}

// AllocFunction allocates a Function object with inlineCap inline property slots
// and captures capture Ref slots (initialized to RefNull).
func (h *Heap) AllocFunction(shapeID uint32, inlineCap uint8, captures uint16) (Ref, error) {
	// Captures live at FunctionHdrSize, inline props (if any) after captures.
	capBytes := uintptr((uint64(captures)*CaptureRefSize + 7) &^ 7)
	sz := uintptr(FunctionHdrSize) + capBytes + uintptr(inlineCap)*ValueSize
	if sz <= MaxImmixObjSize && sz <= h.limit-h.cursor {
		addr := h.cursor
		h.cursor = addr + sz
		ref := h.cage.refOf(addr)
		ptr := h.cage.ptrAt(ref)
		fn := (*FunctionHeader)(ptr)
		*fn = FunctionHeader{
			ObjectHeader: ObjectHeader{
				Header: Header{
					Kind:  KindFunction,
					Flags: ColorYoung | FlagLogged,
					Aux16: 0,
					Aux32: shapeID,
				},
				InlineCap: inlineCap,
				Extra16:   captures,
			},
		}
		if capBytes > 0 {
			for off := uintptr(0); off < capBytes; off += 8 {
				*(*uint64)(unsafe.Add(ptr, FunctionHdrSize+off)) = 0
			}
		}
		if inlineCap > 0 {
			fn.Vals = h.cage.refOf(addr + FunctionHdrSize + capBytes)
		}
		return ref, nil
	}
	mark := h.pushTempRecord(RecordShape, shapeID)
	ref, err := h.AllocDynamic(uint64(sz), KindFunction)
	h.popTempRecords(mark)
	if err != nil {
		return RefNull, err
	}
	ptr := h.cage.ptrAt(ref)
	fn := (*FunctionHeader)(ptr)
	fn.Aux16 = 0
	fn.Aux32 = shapeID
	fn.InlineCap = inlineCap
	fn.Valn = 0
	fn.Extra16 = captures
	fn.Elems = RefNull
	fn.Length = 0
	fn.Template = 0
	fn.Extern = 0
	fn.CtorRoot = 0
	fn.FuncFlags = 0
	fn.Extra = RefNull
	fn.Realm = 0
	if capBytes > 0 {
		zeroRegion(unsafe.Add(ptr, FunctionHdrSize), capBytes)
	}
	if inlineCap > 0 {
		fn.Vals = h.cage.refOf(h.cage.addrOf(ref) + FunctionHdrSize + capBytes)
	} else {
		fn.Vals = RefNull
	}
	return ref, nil
}

// AllocFunctionWithFlags allocates a Function object with the specified
// FuncFlags (plain script function, FuncFlagArrow with a leading lexThis Value,
// or FuncFlagBuiltin with Value capture words).
func (h *Heap) AllocFunctionWithFlags(shapeID uint32, inlineCap uint8, captures uint16, funcFlags uint32) (Ref, error) {
	if funcFlags&(FuncFlagArrow|FuncFlagBuiltin) == 0 {
		return h.AllocFunction(shapeID, inlineCap, captures)
	}
	capBytes := uintptr(FunctionCaptureBytes(funcFlags, captures))
	sz := uintptr(FunctionHdrSize) + capBytes + uintptr(inlineCap)*ValueSize
	mark := h.pushTempRecord(RecordShape, shapeID)
	ref, err := h.AllocDynamic(uint64(sz), KindFunction)
	h.popTempRecords(mark)
	if err != nil {
		return RefNull, err
	}
	ptr := h.cage.ptrAt(ref)
	fn := (*FunctionHeader)(ptr)
	fn.Aux16 = 0
	fn.Aux32 = shapeID
	fn.InlineCap = inlineCap
	fn.Valn = 0
	fn.Extra16 = captures
	fn.Elems = RefNull
	fn.Length = 0
	fn.Template = 0
	fn.Extern = 0
	fn.CtorRoot = 0
	fn.FuncFlags = funcFlags
	fn.Extra = RefNull
	fn.Realm = 0
	if funcFlags&FuncFlagBuiltin != 0 {
		for i := uint16(0); i < captures; i++ {
			*(*Value)(unsafe.Add(ptr, FunctionHdrSize+uintptr(i)*ValueSize)) = Undefined
		}
	} else {
		// FuncFlagArrow: leading 8-byte Value word (lexThis) followed by Ref captures.
		*(*Value)(unsafe.Add(ptr, FunctionHdrSize)) = Undefined
		if capBytes > ValueSize {
			zeroRegion(unsafe.Add(ptr, FunctionHdrSize+ValueSize), capBytes-ValueSize)
		}
	}
	if inlineCap > 0 {
		fn.Vals = h.cage.refOf(h.cage.addrOf(ref) + FunctionHdrSize + capBytes)
	} else {
		fn.Vals = RefNull
	}
	return ref, nil
}

// SetFuncCapture stores target into capture Ref slot idx of a script or arrow
// function and runs the object barrier.
func (h *Heap) SetFuncCapture(fn Ref, idx uint16, target Ref) {
	hdr := h.FunctionHeader(fn)
	off := uintptr(FunctionHdrSize)
	if hdr.FuncFlags&FuncFlagArrow != 0 {
		off += ValueSize
	}
	slotPtr := (*Ref)(unsafe.Add(h.cage.ptrAt(fn), off+uintptr(idx)*CaptureRefSize))
	h.StoreRef(fn, slotPtr, target)
}

// GetFuncCapture reads capture Ref slot idx of a script or arrow function.
func (h *Heap) GetFuncCapture(fn Ref, idx uint16) Ref {
	hdr := h.FunctionHeader(fn)
	off := uintptr(FunctionHdrSize)
	if hdr.FuncFlags&FuncFlagArrow != 0 {
		off += ValueSize
	}
	return *(*Ref)(unsafe.Add(h.cage.ptrAt(fn), off+uintptr(idx)*CaptureRefSize))
}

// SetFuncArrowThis writes the leading lexThis/cell Value word of an arrow function
// and runs the object barrier.
func (h *Heap) SetFuncArrowThis(fn Ref, val Value) {
	slotPtr := (*Value)(unsafe.Add(h.cage.ptrAt(fn), FunctionHdrSize))
	*slotPtr = val
	if val.IsHeapRef() {
		h.ObjectBarrier(fn)
	}
}

// GetFuncArrowThis reads the leading lexThis/cell Value word of an arrow function.
func (h *Heap) GetFuncArrowThis(fn Ref) Value {
	return *(*Value)(unsafe.Add(h.cage.ptrAt(fn), FunctionHdrSize))
}

// SetFuncCaptureWord writes tagged Value capture slot idx of a built-in function
// (FuncFlagBuiltin) and runs the object barrier.
func (h *Heap) SetFuncCaptureWord(fn Ref, idx uint16, val Value) {
	slotPtr := (*Value)(unsafe.Add(h.cage.ptrAt(fn), FunctionHdrSize+uintptr(idx)*ValueSize))
	*slotPtr = val
	if val.IsHeapRef() {
		h.ObjectBarrier(fn)
	}
}

// GetFuncCaptureWord reads tagged Value capture slot idx of a built-in function.
func (h *Heap) GetFuncCaptureWord(fn Ref, idx uint16) Value {
	return *(*Value)(unsafe.Add(h.cage.ptrAt(fn), FunctionHdrSize+uintptr(idx)*ValueSize))
}

// AllocSymbol allocates a 16-byte Symbol object referencing atom.
func (h *Heap) AllocSymbol(atom uint32) (Ref, error) {
	ref, err := h.AllocImmix(SymbolSize, KindSymbol)
	if err != nil {
		return RefNull, err
	}
	sym := (*SymbolObj)(h.cage.ptrAt(ref))
	sym.Atom = atom
	sym.Desc = RefNull
	return ref, nil
}

// SymbolHeader returns the SymbolObj header at ref.
func (h *Heap) SymbolHeader(ref Ref) *SymbolObj {
	return (*SymbolObj)(h.cage.ptrAt(ref))
}

// AllocAccessor allocates a 16-byte getter/setter pair.
func (h *Heap) AllocAccessor(getter, setter Ref) (Ref, error) {
	ref, err := h.AllocImmix(AccessorSize, KindAccessor)
	if err != nil {
		return RefNull, err
	}
	acc := (*AccessorObj)(h.cage.ptrAt(ref))
	acc.Getter = getter
	acc.Setter = setter
	return ref, nil
}

// AccessorHeader returns the AccessorObj header at ref.
func (h *Heap) AccessorHeader(ref Ref) *AccessorObj {
	return (*AccessorObj)(h.cage.ptrAt(ref))
}

// AllocHeapBigInt allocates a HeapBigInt with sign neg and 64-bit magnitude words.
func (h *Heap) AllocHeapBigInt(neg bool, words []uint64) (Ref, error) {
	sz := alignUp64(uint64(HeapBigIntHdrSize)+uint64(len(words))*8, 8)
	ref, err := h.AllocDynamic(sz, KindHeapBigInt)
	if err != nil {
		return RefNull, err
	}
	ptr := h.cage.ptrAt(ref)
	bi := (*HeapBigIntObj)(ptr)
	if neg {
		bi.Aux16 = 1
	} else {
		bi.Aux16 = 0
	}
	bi.Aux32 = uint32(len(words))
	bi.Pad = 0
	if len(words) > 0 {
		dst := unsafe.Slice((*uint64)(unsafe.Add(ptr, HeapBigIntHdrSize)), len(words))
		copy(dst, words)
	}
	return ref, nil
}

// HeapBigIntParts returns the sign and 64-bit magnitude limbs of a HeapBigInt.
func (h *Heap) HeapBigIntParts(ref Ref) (neg bool, words []uint64) {
	ptr := h.cage.ptrAt(ref)
	bi := (*HeapBigIntObj)(ptr)
	neg = bi.Aux16&1 != 0
	if bi.Aux32 > 0 {
		words = unsafe.Slice((*uint64)(unsafe.Add(ptr, HeapBigIntHdrSize)), bi.Aux32)
	}
	return neg, words
}

// AllocHeapBigIntUint allocates a HeapBigInt from bignum's []uint magnitude
// words (64-bit limbs on 64-bit, little-endian 32-bit limbs packed into 64-bit
// slots on 32-bit) and returns its Ref.
func (h *Heap) AllocHeapBigIntUint(neg bool, words []uint) (Ref, error) {
	ref, dst, err := h.AllocHeapBigIntCap(len(words))
	if err != nil {
		return RefNull, err
	}
	copy(dst, words)
	h.FinishHeapBigIntUint(ref, neg, len(words))
	return ref, nil
}

// AllocHeapBigIntCap allocates a HeapBigInt with room for at least nUintWords
// uint limbs and returns its Ref and writable limb slice. The caller must call
// FinishHeapBigIntUint with the final normalized length and sign.
func (h *Heap) AllocHeapBigIntCap(nUintWords int) (Ref, []uint, error) {
	var n64 int
	if bits.UintSize == 64 {
		n64 = nUintWords
	} else {
		n64 = (nUintWords + 1) / 2
	}
	sz := alignUp64(uint64(HeapBigIntHdrSize)+uint64(n64)*8, 8)
	ref, err := h.AllocDynamic(sz, KindHeapBigInt)
	if err != nil {
		return RefNull, nil, err
	}
	ptr := h.cage.ptrAt(ref)
	bi := (*HeapBigIntObj)(ptr)
	bi.Aux16 = 0
	bi.Aux32 = uint32(n64)
	bi.Pad = uint64(n64) // record allocated 64-bit limb capacity so AllocSize stays exact after shrink
	if nUintWords == 0 {
		return ref, nil, nil
	}
	// Clear the last 64-bit slot in case 32-bit odd nUintWords leaves the upper half unused.
	if bits.UintSize == 32 && n64 > 0 {
		*(*uint64)(unsafe.Add(ptr, HeapBigIntHdrSize+uintptr(n64-1)*8)) = 0
	}
	dst := unsafe.Slice((*uint)(unsafe.Add(ptr, HeapBigIntHdrSize)), nUintWords)
	return ref, dst, nil
}

// FinishHeapBigIntUint sets the final sign and normalized []uint limb length
// of a HeapBigInt allocated with AllocHeapBigIntCap.
func (h *Heap) FinishHeapBigIntUint(ref Ref, neg bool, nUintWords int) {
	ptr := h.cage.ptrAt(ref)
	bi := (*HeapBigIntObj)(ptr)
	if neg && nUintWords > 0 {
		bi.Aux16 = 1
	} else {
		bi.Aux16 = 0
	}
	if bits.UintSize == 64 {
		bi.Aux32 = uint32(nUintWords)
	} else {
		n64 := (nUintWords + 1) / 2
		if nUintWords&1 == 1 && n64 > 0 {
			// Zero the unused upper 32 bits of the final 64-bit limb.
			limbs := unsafe.Slice((*uint)(unsafe.Add(ptr, HeapBigIntHdrSize)), n64*2)
			limbs[nUintWords] = 0
		}
		bi.Aux32 = uint32(n64)
	}
}

// HeapBigIntCapUint returns the allocated limb capacity of ref in uint words.
func (h *Heap) HeapBigIntCapUint(ref Ref) int {
	bi := (*HeapBigIntObj)(h.cage.ptrAt(ref))
	if bits.UintSize == 64 {
		return int(bi.Pad)
	}
	return int(bi.Pad) * 2
}

// HeapBigIntSole reports whether ref is marked as solely owned by its local
// (bit 1 of Aux16, clear on newly finished BigInts).
func (h *Heap) HeapBigIntSole(ref Ref) bool {
	return (*HeapBigIntObj)(h.cage.ptrAt(ref)).Aux16&2 != 0
}

// SetHeapBigIntSole sets or clears the sole-ownership mark on ref.
func (h *Heap) SetHeapBigIntSole(ref Ref, sole bool) {
	bi := (*HeapBigIntObj)(h.cage.ptrAt(ref))
	if sole {
		bi.Aux16 |= 2
	} else {
		bi.Aux16 &^= 2
	}
}

// HeapBigIntLimbsBuf returns a writable []uint slice of length nUintWords over
// ref's limb storage for in-place reuse of a recycled HeapBigInt.
func (h *Heap) HeapBigIntLimbsBuf(ref Ref, nUintWords int) []uint {
	if nUintWords == 0 {
		return nil
	}
	ptr := h.cage.ptrAt(ref)
	if bits.UintSize == 32 {
		n64 := (nUintWords + 1) / 2
		if n64 > 0 {
			*(*uint64)(unsafe.Add(ptr, HeapBigIntHdrSize+uintptr(n64-1)*8)) = 0
		}
	}
	return unsafe.Slice((*uint)(unsafe.Add(ptr, HeapBigIntHdrSize)), nUintWords)
}

// HeapBigIntUintParts returns the sign and normalized []uint magnitude words
// of a HeapBigInt (zero-copy on both 64-bit and little-endian 32-bit).
func (h *Heap) HeapBigIntUintParts(ref Ref) (neg bool, words []uint) {
	if ref == RefNull {
		return false, nil
	}
	ptr := h.cage.ptrAt(ref)
	bi := (*HeapBigIntObj)(ptr)
	neg = bi.Aux16&1 != 0
	n64 := int(bi.Aux32)
	if n64 == 0 {
		return neg, nil
	}
	if bits.UintSize == 64 {
		return neg, unsafe.Slice((*uint)(unsafe.Add(ptr, HeapBigIntHdrSize)), n64)
	}
	w := unsafe.Slice((*uint)(unsafe.Add(ptr, HeapBigIntHdrSize)), n64*2)
	if w[len(w)-1] == 0 {
		w = w[:len(w)-1]
	}
	return neg, w
}

// AllocRecordWord allocates an indexed-key RecordWord object with mask and vals.
func (h *Heap) AllocRecordWord(mask uint64, vals []Value) (Ref, error) {
	sz := alignUp64(uint64(RecordWordHdrSize)+uint64(len(vals))*ValueSize, 8)
	ref, err := h.AllocDynamic(sz, KindRecordWord)
	if err != nil {
		return RefNull, err
	}
	ptr := h.cage.ptrAt(ref)
	rw := (*RecordWordObj)(ptr)
	rw.Aux16 = uint16(len(vals))
	rw.Mask = mask
	if len(vals) > 0 {
		dst := unsafe.Slice((*Value)(unsafe.Add(ptr, RecordWordHdrSize)), len(vals))
		copy(dst, vals)
	}
	return ref, nil
}

// RecordWordHeader returns the RecordWordObj header at ref.
func (h *Heap) RecordWordHeader(ref Ref) *RecordWordObj {
	return (*RecordWordObj)(h.cage.ptrAt(ref))
}

// RecordWordVals returns the Value slice stored inside a RecordWord object.
func (h *Heap) RecordWordVals(ref Ref) []Value {
	ptr := h.cage.ptrAt(ref)
	rw := (*RecordWordObj)(ptr)
	if rw.Aux16 == 0 {
		return nil
	}
	return unsafe.Slice((*Value)(unsafe.Add(ptr, RecordWordHdrSize)), rw.Aux16)
}

// AllocFuncExtra allocates a FuncExtraObj initialized with Undefined values.
func (h *Heap) AllocFuncExtra() (Ref, error) {
	ref, err := h.AllocImmix(FuncExtraSize, KindFuncExtra)
	if err != nil {
		return RefNull, err
	}
	fe := (*FuncExtraObj)(h.cage.ptrAt(ref))
	*fe = FuncExtraObj{
		Header:    fe.Header,
		NewTarget: Undefined,
		BoundThis: Undefined,
	}
	return ref, nil
}

// FuncExtraHeader returns the FuncExtraObj at ref.
func (h *Heap) FuncExtraHeader(ref Ref) *FuncExtraObj {
	return (*FuncExtraObj)(h.cage.ptrAt(ref))
}

// HoleSummary computes current block counts and hole size bounds for fragmentation analysis.
func (h *Heap) HoleSummary() HoleStats {
	hs := HoleStats{
		RecyclableBlocks: len(h.recyclableBlocks),
		FullBlocks:       len(h.fullBlocks),
		FreeBlocks:       len(h.freeBlocks),
	}
	for _, blk := range h.recyclableBlocks {
		for _, hl := range blk.holes {
			sz := uint64(hl.end - hl.start)
			hs.HoleCount++
			hs.TotalHoleBytes += sz
			if hs.MinHoleBytes == 0 || sz < hs.MinHoleBytes {
				hs.MinHoleBytes = sz
			}
			if sz > hs.MaxHoleBytes {
				hs.MaxHoleBytes = sz
			}
		}
	}
	return hs
}

// AllocCell allocates a 16-byte captured-variable Cell initialized to val.
func (h *Heap) AllocCell(val Value) (Ref, error) {
	if CellSize <= h.limit-h.cursor {
		addr := h.cursor
		h.cursor = addr + CellSize
		ref := h.cage.refOf(addr)
		c := (*CellHeader)(h.cage.ptrAt(ref))
		c.Kind = KindCell
		c.Flags = ColorYoung | FlagLogged
		c.Aux16 = 0
		c.Aux32 = uint32(h.cage.refOf(addr + 8))
		c.Value = val
		return ref, nil
	}
	ref, err := h.slowAlloc(CellSize, KindCell)
	if err != nil {
		return RefNull, err
	}
	c := h.CellHeader(ref)
	c.Aux16 = 0 // closed by default
	c.Aux32 = uint32(h.cage.refOf(h.cage.addrOf(ref) + 8))
	c.Value = val
	return ref, nil
}

// AllocFlatASCIIString allocates an ASCII flat string containing s.
func (h *Heap) AllocFlatASCIIString(s string) (Ref, error) {
	sz := alignUp64(uint64(StringHdrSize)+uint64(len(s)), 8)
	if sz <= MaxImmixObjSize && uintptr(sz) <= h.limit-h.cursor {
		addr := h.cursor
		h.cursor = addr + uintptr(sz)
		ref := h.cage.refOf(addr)
		ptr := h.cage.ptrAt(ref)
		sh := (*StringHeader)(ptr)
		sh.Kind = KindFlatASCIIString
		sh.Flags = ColorYoung | FlagLogged
		sh.Aux16 = StrFlagASCII
		sh.Aux32 = 0
		sh.Length = uint32(len(s))
		sh.ByteLen = uint32(len(s))
		if len(s) > 0 {
			copy(unsafe.Slice((*byte)(unsafe.Add(ptr, StringHdrSize)), len(s)), s)
		}
		return ref, nil
	}
	ref, err := h.AllocDynamic(sz, KindFlatASCIIString)
	if err != nil {
		return RefNull, err
	}
	sh := (*StringHeader)(h.cage.ptrAt(ref))
	sh.Aux16 = StrFlagASCII
	sh.Length = uint32(len(s))
	sh.ByteLen = uint32(len(s))
	if len(s) > 0 {
		dst := unsafe.Slice((*byte)(unsafe.Add(h.cage.ptrAt(ref), StringHdrSize)), len(s))
		copy(dst, s)
	}
	return ref, nil
}

// AllocConsString allocates a 24-byte rope string referencing left and right.
func (h *Heap) AllocConsString(left, right Ref, utf16Len, byteLen uint32) (Ref, error) {
	ref, err := h.AllocImmix(ConsStringSize, KindConsString)
	if err != nil {
		return RefNull, err
	}
	cs := (*ConsStringObj)(h.cage.ptrAt(ref))
	cs.Length = utf16Len
	cs.ByteLen = byteLen
	cs.Left = left
	cs.Right = right
	return ref, nil
}

// AllocExternString allocates a 32-byte Go-backed external string and attaches
// its Go string backing to externTable (H-01, H-07).
func (h *Heap) AllocExternString(s string, utf16Len uint32, onFree func(any)) (Ref, error) {
	ref, err := h.AllocImmix(ExternStringSize, KindExternString)
	if err != nil {
		return RefNull, err
	}
	es := (*ExternStringObj)(h.cage.ptrAt(ref))
	es.Length = utf16Len
	es.ByteLen = uint32(len(s))
	es.Units16 = RefNull
	if len(s) > 0 {
		es.DataPtr = uint64(uintptr(unsafe.Pointer(unsafe.StringData(s))))
	} else {
		es.DataPtr = 0
	}
	if _, err := h.AttachExtern(ref, s, uint64(len(s)), ExternGoHeap, 0, onFree); err != nil {
		return RefNull, err
	}
	return ref, nil
}

// AllocExternBuilder allocates a 32-byte KindExternString backed by a mutable
// Go []byte slice for a JIT loop string builder. While StrFlagBuilding is set,
// Header.Aux32 holds uint32(cap(buf)), Length holds the UTF-16 length, and
// ByteLen holds the live byte length (which native code may advance in place up
// to Aux32). The backing slice is pinned in externTable for the lifetime of ref.
func (h *Heap) AllocExternBuilder(buf []byte, utf16Len uint32, flags uint16) (Ref, error) {
	ref, err := h.AllocImmix(ExternStringSize, KindExternString)
	if err != nil {
		return RefNull, err
	}
	es := (*ExternStringObj)(h.cage.ptrAt(ref))
	es.Aux16 = flags | StrFlagBuilding | StrFlagTailed
	es.Aux32 = uint32(cap(buf))
	es.Length = utf16Len
	es.ByteLen = uint32(len(buf))
	es.Units16 = RefNull
	if cap(buf) > 0 {
		es.DataPtr = uint64(uintptr(unsafe.Pointer(unsafe.SliceData(buf))))
	} else {
		es.DataPtr = 0
	}
	if _, err := h.AttachExtern(ref, buf, uint64(cap(buf)), ExternGoHeap, 0, nil); err != nil {
		return RefNull, err
	}
	return ref, nil
}

// ExternBuilderBuf returns the backing []byte slice of a KindExternString
// builder sliced to its current ByteLen (with its full capacity preserved).
func (h *Heap) ExternBuilderBuf(ref Ref) ([]byte, bool) {
	ptr := h.cage.ptrAt(ref)
	if (*Header)(ptr).Kind != KindExternString {
		return nil, false
	}
	es := (*ExternStringObj)(ptr)
	b, ok := h.externs.get(es.Extern).([]byte)
	if !ok {
		return nil, false
	}
	return b[:es.ByteLen], true
}

// StringHdr returns a pointer to ref's StringHeader inside the cage.
func (h *Heap) StringHdr(ref Ref) *StringHeader {
	return (*StringHeader)(h.cage.ptrAt(ref))
}

// AllocConsBuilder allocates a KindConsString loop builder whose Left is left
// and whose Right is a fresh KindExternString tail backed by buf, rooting left
// across both allocations.
func (h *Heap) AllocConsBuilder(left Ref, buf []byte, xLen uint32, xFlags uint16, sLen, sBytes uint32, sFlags uint16) (Ref, error) {
	mark := h.pushTempRoot(left)
	tRef, err := h.AllocExternBuilder(buf, xLen, xFlags)
	if err != nil {
		h.popTempRoots(mark)
		return RefNull, err
	}
	flags := (sFlags & StrFlagStartsLow) | (xFlags & StrFlagEndsHigh) |
		(sFlags & xFlags & StrFlagASCII) | StrFlagBuilding | StrFlagTailed
	bRef, err := h.AllocConsStringFlags(left, tRef, sLen+xLen, sBytes+uint32(len(buf)), flags)
	h.popTempRoots(mark)
	return bRef, err
}

// ReplaceExternBuilderBuf swaps the backing []byte slice of a KindExternString
// builder after growth, updating externTable's accounting, DataPtr, Aux32
// (capacity), and ByteLen.
func (h *Heap) ReplaceExternBuilderBuf(ref Ref, newBuf []byte) {
	es := (*ExternStringObj)(h.cage.ptrAt(ref))
	if es.Extern != 0 && int(es.Extern) < len(h.externs.slots) && h.externs.slots[es.Extern].InUse {
		h.externs.slots[es.Extern].Data = newBuf
		h.externs.updateBytes(es.Extern, uint64(cap(newBuf)))
	}
	es.DataPtr = uint64(uintptr(unsafe.Pointer(unsafe.SliceData(newBuf))))
	es.Aux32 = uint32(cap(newBuf))
	es.ByteLen = uint32(len(newBuf))
}

// SetInlineProp stores val into inline slot idx of an Object/Array/Exotic,
// initializing any skipped slots in [Valn, idx) to Undefined so recycled-hole
// bytes are never exposed to the collector (H-16), advancing Valn when needed,
// and firing the object write barrier.
func (h *Heap) SetInlineProp(obj Ref, idx uint8, val Value) {
	oh := (*ObjectHeader)(h.cage.ptrAt(obj))
	base := h.cage.ptrAt(oh.Vals)
	if idx > oh.Valn {
		for i := oh.Valn; i < idx; i++ {
			*(*Value)(unsafe.Add(base, uintptr(i)*ValueSize)) = Undefined
		}
	}
	*(*Value)(unsafe.Add(base, uintptr(idx)*ValueSize)) = val
	if idx >= oh.Valn {
		oh.Valn = idx + 1
	}
	if val.IsHeapRef() && oh.Flags&FlagLogged == 0 {
		h.RememberOwner(obj)
	}
}

// SetObjectPropStore switches an Object/Array/Exotic to an out-of-line PropStore,
// storing slot 0's Ref in Vals, setting Valn = 255, and firing the object barrier.
func (h *Heap) SetObjectPropStore(obj Ref, propStore Ref) {
	oh := h.ObjectHeader(obj)
	oh.Vals = h.cage.refOf(h.cage.addrOf(propStore) + ValueArrayHdrSize)
	oh.Valn = 255
	h.ObjectBarrier(obj)
}

// SetArrayElems attaches a ValueArray backing store to an Array (storing slot 0
// in Elems, updating Length, and firing the object barrier on arr).
func (h *Heap) SetArrayElems(arr Ref, store Ref) {
	ah := h.ArrayHeader(arr)
	if store == RefNull {
		ah.Elems = RefNull
		ah.Length = 0
		return
	}
	va := h.ValueArrayHeader(store)
	ah.Elems = h.cage.refOf(h.cage.addrOf(store) + ValueArrayHdrSize)
	ah.Length = va.InitLen
	h.ObjectBarrier(arr)
}

// PushValueArray appends val to a ValueArray / PropStore / EphemeronTable
// (incrementing InitLen) and fires the element barrier on the store (or owner
// when store is a PropStore and owner != RefNull).
func (h *Heap) PushValueArray(store Ref, val Value) uint32 {
	va := h.ValueArrayHeader(store)
	idx := va.InitLen
	va.InitLen = idx + 1
	h.StoreElem(store, idx, val)
	return idx
}

// TruncateValueArray shrinks a non-shared ValueArray's InitLen to newLen,
// clearing [newLen, oldLen) so no dead references remain past InitLen (H-35).
func (h *Heap) TruncateValueArray(store Ref, newLen uint32) {
	va := h.ValueArrayHeader(store)
	if va.IsShared() {
		panic("heap: TruncateValueArray called on shared ValueArray")
	}
	if newLen >= va.InitLen {
		return
	}
	for i := newLen; i < va.InitLen; i++ {
		*h.ValueArraySlotPtr(store, i) = Undefined
	}
	va.InitLen = newLen
}

// AttachExtern binds Go payload data to an Exotic/ExternString owner object,
// charging extBytes to GoExternalBytes or NonGoExternalBytes and listing the
// owner in oldExterns or youngExterns by its current markColor (H-01, H-07).
func (h *Heap) AttachExtern(owner Ref, data any, extBytes uint64, kind ExternKind, dedupKey uintptr, onFree func(any)) (uint32, error) {
	if extBytes > 0 {
		mark := h.pushTempRoot(owner)
		err := h.checkBudgetAndTrigger(extBytes)
		h.popTempRoots(mark)
		if err != nil {
			return 0, err
		}
	}
	handle, added := h.externs.alloc(owner, data, extBytes, kind, dedupKey, onFree)
	hdr := h.Header(owner)
	hdr.Flags |= FlagHasExtern
	switch {
	case hdr.Kind.IsExoticKind():
		h.ExoticHeader(owner).Extern = handle
	case hdr.Kind == KindExternString:
		(*ExternStringObj)(h.cage.ptrAt(owner)).Extern = handle
	case hdr.Kind == KindFunction:
		h.FunctionHeader(owner).Extern = handle
	case hdr.Kind == KindObject && hdr.Aux16&ObjFlagHasExt != 0:
		h.ExoticHeader(owner).Extern = handle
	}
	if h.isLiveHeader(hdr) {
		h.oldExterns = append(h.oldExterns, owner)
	} else {
		h.youngExterns = append(h.youngExterns, owner)
	}
	if added > 0 {
		h.allocSinceMinor += added
		h.allocSinceGoGC += added
		h.recordDeferredBytes(added)
		if h.sampling {
			h.recordSampleIfDue(owner, hdr.Kind, added)
		}
		h.reconcileLimit()
	}
	return handle, nil
}

// GetExtern returns the Go payload stored at handle.
func (h *Heap) GetExtern(handle uint32) any {
	return h.externs.get(handle)
}

// UpdateExternBytes updates the external byte charge of handle and reconciles limits.
func (h *Heap) UpdateExternBytes(handle uint32, newBytes uint64) error {
	delta := h.externs.updateBytes(handle, newBytes)
	if delta > 0 {
		h.allocSinceMinor += uint64(delta)
		h.allocSinceGoGC += uint64(delta)
		if h.sampling {
			h.recordSampleIfDue(RefNull, KindExotic, uint64(delta))
		}
		h.reconcileLimit()
		if h.cfg.MemoryLimit > 0 && h.chargedBytes() > h.cfg.MemoryLimit {
			if h.noGC > 0 {
				return ErrNeedGC
			}
			return h.reclaimForLimit(0)
		}
	} else if delta < 0 {
		h.reconcileLimit()
	}
	return nil
}

// TotalAllocatedBytes returns cumulative bytes allocated on h (bump + LOS)
// since creation, including un-reconciled bump cursor progress.
func (h *Heap) TotalAllocatedBytes() uint64 {
	total := h.totalAllocated
	if h.cursor > h.cursorAtReconcile {
		total += uint64(h.cursor - h.cursorAtReconcile)
	}
	return total
}

// GCCycles returns the cumulative count of minor and major engine-heap
// collections completed on h.
func (h *Heap) GCCycles() uint64 {
	return h.stats.MinorGCs + h.stats.MajorGCs
}

// MemoryStats returns a snapshot of the heap's disjoint memory statistics (H-09).
func (h *Heap) MemoryStats() MemoryStats {
	h.reconcileConsumed()
	s := h.stats
	s.LastMajorLiveBytes = h.lastMajorLiveBytes
	s.OccupiedLineBytes = h.occupiedLineBytes
	s.SmallAllocatedSinceGC = h.smallAllocSinceGC
	s.LargeObjectBytes = h.largeObjectBytes
	s.CommittedHeapBytes = h.cage.committedBytes
	s.ReservedAddressBytes = h.cage.reservedSize
	s.GoExternalBytes = h.externs.goBytes
	s.NonGoExternalBytes = h.externs.nonGoBytes
	s.ChargeableGoStateBytes = h.chargeableGoBytes
	s.CollectorMetaBytes = uint64(cap(h.remSet)*4 + cap(h.worklist)*4 + len(h.externs.slots)*int(unsafe.Sizeof(ExternSlot{})))
	s.HostRootGoGCs = h.hostRootGoGCs.Load()
	return s
}

// ResetStats zeroes cumulative GC counts, pause maxima, and traced-byte totals
// (used after replaying benchmark Setup so timed metrics measure only Run).
func (h *Heap) ResetStats() {
	h.reconcileConsumed()
	h.stats.MinorGCs = 0
	h.stats.MajorGCs = 0
	h.stats.RemSetOverflowMajors = 0
	h.stats.TotalPauseNs = 0
	h.stats.MaxMinorPauseNs = 0
	h.stats.MaxMajorPauseNs = 0
	h.stats.BytesTracedMinor = 0
	h.stats.BytesTracedMajor = 0
	h.stats.MinorSurvivorBytes = 0
	h.stats.RememberedOwnersScan = 0
	h.stats.CardsScanned = 0
}

func (h *Heap) isLiveHeader(hdr *Header) bool {
	c := hdr.Flags & ColorMask
	return c == h.liveColor || c == ColorImmortal
}

// IsLive reports whether ref is alive under the current live color.
func (h *Heap) IsLive(ref Ref) bool {
	if ref == RefNull {
		return false
	}
	return h.isLiveHeader(h.Header(ref))
}

// isLiveMajor reports whether ref was marked live during the current major
// collection. In addition to matching h.liveColor, non-LOS non-immortal
// objects must lie on a marked Immix line so a stale header left on a retained
// line from two major cycles ago can never appear live before sweepLines
// reclaims or poisons its unmarked line.
func (h *Heap) isLiveMajor(ref Ref) bool {
	if ref == RefNull {
		return false
	}
	hdr := h.Header(ref)
	c := hdr.Flags & ColorMask
	if c == ColorImmortal {
		return true
	}
	if c != h.liveColor {
		return false
	}
	if hdr.IsLarge() {
		return true
	}
	addr := h.cage.addrOf(ref)
	off := addr & BlockMask
	blkHdr := (*blockHeader)(unsafe.Add(h.cage.ptrAt(ref), -int(off)))
	return blkHdr.lineMarks[off>>h.lineShift] != 0
}

// IsCommittedImmix reports whether ref points into a committed Immix chunk of h,
// making it safe to inspect Header(ref) even when ref comes from a weak slot
// whose backing block or chunk may have been decommitted after collection.
func (h *Heap) IsCommittedImmix(ref Ref) bool {
	if ref == RefNull || h == nil || h.closed {
		return false
	}
	if is64Bit == 1 {
		off := uint64(ref) << refShift
		if off < HeapStartOffset || off >= h.cage.chunkNext {
			return false
		}
		for _, ch := range h.cage.chunks {
			if ch.committed && off >= ch.off && off < ch.off+ChunkSize {
				return true
			}
		}
		return false
	}
	addr := h.cage.addrOf(ref)
	for _, ch := range h.cage.chunks {
		if ch.committed && addr >= ch.base && addr < ch.base+ChunkSize {
			return true
		}
	}
	return false
}
