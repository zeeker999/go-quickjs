package replay

import (
	"fmt"
	"time"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// Config controls how a Trace is replayed against internal/heap (Stage 10A).
type Config struct {
	MinorTrigger            uint64
	MajorMinBytes           uint64
	LineSize                uintptr
	PaperMarking            bool
	CopyingNurseryEmulation bool
	VerifyMinor             bool
	VerifyHeap              bool
	// VerifyIntervals triggers CollectMajor at every OpLiveCheck event and
	// verifies that the replay's live object count matches main's walk.
	// Disable when timing pure First Gate replay speed.
	VerifyIntervals bool
	// MaxIntervalDriftRatio is the allowed relative count mismatch when
	// VerifyIntervals is true (0 requires exact match).
	MaxIntervalDriftRatio float64
	Stress                bool
	Poison                bool
}

// IntervalResult records one OpLiveCheck comparison between main's walk and 10A.
type IntervalResult struct {
	CheckIdx             int
	WantLiveCount        uint64
	GotLiveCount         uint64
	WantMainLiveBytes    uint64
	GotHeapLiveBytes     uint64
	GotOccupiedLineBytes uint64
	GotCommittedBytes    uint64
	MainHeapInuse        uint64
}

// Report holds the complete First Gate measurement output for one replay run.
type Report struct {
	Benchmark                      string
	MinorTrigger                   uint64
	LineSize                       uintptr
	PaperMarking                   bool
	CopyingNursery                 bool
	ElapsedNs                      uint64
	AllocOps                       uint64
	StoreOps                       uint64
	SafepointOps                   uint64
	Stats                          heap.MemoryStats
	PeakCommittedBytes             uint64
	PeakOccupiedLineBytes          uint64
	MaxOccupiedOverLiveAfterMajor  float64
	LastOccupiedOverLiveAfterMajor float64
	FinalHoles                     heap.HoleStats
	Intervals                      []IntervalResult
}

// Replay executes tr against a fresh Stage 10A heap and returns timing,
// retention, pause, fragmentation, and interval-verification metrics.
func Replay(tr *Trace, cfg Config) (*Report, error) {
	h, err := heap.New(heap.Config{
		MinorTrigger:            cfg.MinorTrigger,
		MajorMinBytes:           cfg.MajorMinBytes,
		LineSize:                cfg.LineSize,
		PaperMarking:            cfg.PaperMarking,
		CopyingNurseryEmulation: cfg.CopyingNurseryEmulation,
		VerifyMinor:             cfg.VerifyMinor,
		VerifyHeap:              cfg.VerifyHeap,
		Stress:                  cfg.Stress,
		Poison:                  cfg.Poison,
	})
	if err != nil {
		return nil, err
	}
	defer h.Close()

	// Pre-allocate the trace-ID -> Ref mapping outside the timed loop so
	// timing measures only internal/heap allocation, barriers, and collection.
	idToRef := make([]heap.Ref, uint64(tr.MaxID)+1)
	var curRoots []uint32
	// Track [recentStartID, recentEndID] in idToRef (IDs are allocated in
	// monotonic order) to root mid-window allocations without per-alloc appends.
	var recentStartID, recentEndID uint32

	h.TraceRoots = func(v *heap.Visitor) {
		for _, id := range curRoots {
			if int(id) < len(idToRef) {
				if ref := idToRef[id]; ref != heap.RefNull {
					v.VisitRef(ref)
				}
			}
		}
		for id := recentStartID; id < recentEndID; id++ {
			if ref := idToRef[id]; ref != heap.RefNull {
				v.VisitRef(ref)
			}
		}
	}

	rep := &Report{
		Benchmark:      tr.Name,
		MinorTrigger:   cfg.MinorTrigger,
		LineSize:       cfg.LineSize,
		PaperMarking:   cfg.PaperMarking,
		CopyingNursery: cfg.CopyingNurseryEmulation,
	}
	if rep.MinorTrigger == 0 {
		rep.MinorTrigger = 4 << 20
	}
	if rep.LineSize == 0 {
		rep.LineSize = heap.DefaultLineSize
	}

	recordPeaks := func(st heap.MemoryStats) {
		if st.CommittedHeapBytes > rep.PeakCommittedBytes {
			rep.PeakCommittedBytes = st.CommittedHeapBytes
		}
		if st.OccupiedLineBytes > rep.PeakOccupiedLineBytes {
			rep.PeakOccupiedLineBytes = st.OccupiedLineBytes
		}
	}
	h.OnAfterMinor = recordPeaks
	h.OnAfterMajor = func(st heap.MemoryStats) {
		recordPeaks(st)
		// Occupied line bytes over live bytes in lines (LastMajorLiveBytes - LargeObjectBytes).
		liveInLines := st.LastMajorLiveBytes
		if liveInLines > st.LargeObjectBytes {
			liveInLines -= st.LargeObjectBytes
		} else {
			liveInLines = 0
		}
		if liveInLines > 0 {
			ratio := float64(st.OccupiedLineBytes) / float64(liveInLines)
			rep.LastOccupiedOverLiveAfterMajor = ratio
			if ratio > rep.MaxOccupiedOverLiveAfterMajor {
				rep.MaxOccupiedOverLiveAfterMajor = ratio
			}
		}
	}

	// Pre-size reusable ASCII filler for OpAllocString so string allocation
	// does not allocate Go strings during the timed replay loop.
	var asciiFill string
	var maxStrLen uint32
	for _, ev := range tr.Events {
		if ev.Op == OpAllocString && ev.B > maxStrLen {
			maxStrLen = ev.B
		}
	}
	if maxStrLen > 0 {
		buf := make([]byte, maxStrLen)
		for i := range buf {
			buf[i] = 'a'
		}
		asciiFill = string(buf)
	}

	start := time.Now()
	events := tr.Events
	rootPool := tr.RootPool
	checkIdx := 0

	for i := 0; i < len(events); i++ {
		ev := events[i]
		switch ev.Op {
		case OpAllocObject:
			ref, err := h.AllocObject(1, ev.Aux8)
			if err != nil {
				return nil, fmt.Errorf("replay event %d (AllocObject %d): %w", i, ev.A, err)
			}
			idToRef[ev.A] = ref
			if ev.A+1 > recentEndID {
				recentEndID = ev.A + 1
			}
			rep.AllocOps++

		case OpAllocArray:
			ref, err := h.AllocArray(2, ev.Aux8)
			if err != nil {
				return nil, fmt.Errorf("replay event %d (AllocArray %d): %w", i, ev.A, err)
			}
			idToRef[ev.A] = ref
			if ev.A+1 > recentEndID {
				recentEndID = ev.A + 1
			}
			rep.AllocOps++

		case OpAllocValueArray:
			kind := heap.Kind(ev.Aux8)
			if kind == 0 {
				kind = heap.KindValueArray
			}
			ref, err := h.AllocValueArray(kind, ev.B)
			if err != nil {
				return nil, fmt.Errorf("replay event %d (AllocValueArray %d cap=%d): %w", i, ev.A, ev.B, err)
			}
			idToRef[ev.A] = ref
			if ev.A+1 > recentEndID {
				recentEndID = ev.A + 1
			}
			rep.AllocOps++

		case OpAllocRawArray:
			ref, err := h.AllocRawArray(ev.B)
			if err != nil {
				return nil, fmt.Errorf("replay event %d (AllocRawArray %d): %w", i, ev.A, err)
			}
			idToRef[ev.A] = ref
			if ev.A+1 > recentEndID {
				recentEndID = ev.A + 1
			}
			rep.AllocOps++

		case OpAllocString:
			ref, err := h.AllocFlatASCIIString(asciiFill[:ev.B])
			if err != nil {
				return nil, fmt.Errorf("replay event %d (AllocString %d): %w", i, ev.A, err)
			}
			idToRef[ev.A] = ref
			if ev.A+1 > recentEndID {
				recentEndID = ev.A + 1
			}
			rep.AllocOps++

		case OpAllocConsString:
			left := idToRef[ev.B]
			right := idToRef[ev.C]
			ref, err := h.AllocConsString(left, right, ev.D, ev.D)
			if err != nil {
				return nil, fmt.Errorf("replay event %d (AllocConsString %d): %w", i, ev.A, err)
			}
			idToRef[ev.A] = ref
			if ev.A+1 > recentEndID {
				recentEndID = ev.A + 1
			}
			rep.AllocOps++

		case OpAllocExtern:
			ref, err := h.AllocExotic(heap.KindExotic, 3, ev.Aux8, heap.ObjFlagHasExt)
			if err != nil {
				return nil, fmt.Errorf("replay event %d (AllocExtern %d): %w", i, ev.A, err)
			}
			if ev.Extra64 > 0 {
				if _, err := h.AttachExtern(ref, nil, ev.Extra64, heap.ExternKind(ev.B), 0, nil); err != nil {
					return nil, fmt.Errorf("replay event %d (AttachExtern %d): %w", i, ev.A, err)
				}
			}
			idToRef[ev.A] = ref
			if ev.A+1 > recentEndID {
				recentEndID = ev.A + 1
			}
			rep.AllocOps++

		case OpAllocCell:
			val := heap.Undefined
			if ev.B != 0 {
				if target := idToRef[ev.B]; target != heap.RefNull {
					val = heap.ObjectValue(target)
				}
			}
			ref, err := h.AllocCell(val)
			if err != nil {
				return nil, fmt.Errorf("replay event %d (AllocCell %d): %w", i, ev.A, err)
			}
			idToRef[ev.A] = ref
			if ev.A+1 > recentEndID {
				recentEndID = ev.A + 1
			}
			rep.AllocOps++

		case OpAllocFunction:
			ref, err := h.AllocFunction(4, ev.Aux8, uint16(ev.B))
			if err != nil {
				return nil, fmt.Errorf("replay event %d (AllocFunction %d): %w", i, ev.A, err)
			}
			idToRef[ev.A] = ref
			if ev.A+1 > recentEndID {
				recentEndID = ev.A + 1
			}
			rep.AllocOps++

		case OpStoreInline:
			owner := idToRef[ev.A]
			if owner != heap.RefNull {
				val := heap.Undefined
				if ev.C != 0 {
					if target := idToRef[ev.C]; target != heap.RefNull {
						val = heap.ObjectValue(target)
					}
				}
				h.SetInlineProp(owner, uint8(ev.B), val)
				rep.StoreOps++
			}

		case OpSetPropStore:
			owner := idToRef[ev.A]
			store := idToRef[ev.B]
			if owner != heap.RefNull && store != heap.RefNull {
				h.SetObjectPropStore(owner, store)
				rep.StoreOps++
			}

		case OpStoreProp:
			owner := idToRef[ev.A]
			store := idToRef[ev.B]
			if owner != heap.RefNull && store != heap.RefNull {
				va := h.ValueArrayHeader(store)
				if ev.C < va.AllocCap {
					if ev.C >= va.InitLen {
						for s := va.InitLen; s < ev.C; s++ {
							*h.ValueArraySlotPtr(store, s) = heap.Undefined
						}
						va.InitLen = ev.C + 1
					}
					val := heap.Undefined
					if ev.D != 0 {
						if target := idToRef[ev.D]; target != heap.RefNull {
							val = heap.ObjectValue(target)
						}
					}
					h.StoreSlot(owner, h.ValueArraySlotPtr(store, ev.C), val)
					rep.StoreOps++
				}
			}

		case OpSetElems:
			owner := idToRef[ev.A]
			if owner != heap.RefNull {
				store := heap.RefNull
				if ev.B != 0 {
					store = idToRef[ev.B]
					if store != heap.RefNull {
						va := h.ValueArrayHeader(store)
						if ev.C <= va.AllocCap && ev.C > va.InitLen {
							for s := va.InitLen; s < ev.C; s++ {
								*h.ValueArraySlotPtr(store, s) = heap.Undefined
							}
							va.InitLen = ev.C
						}
					}
				}
				h.SetArrayElems(owner, store)
				rep.StoreOps++
			}

		case OpStoreElem:
			store := idToRef[ev.A]
			if store != heap.RefNull {
				va := h.ValueArrayHeader(store)
				if ev.B < va.AllocCap {
					if ev.B >= va.InitLen {
						for s := va.InitLen; s < ev.B; s++ {
							*h.ValueArraySlotPtr(store, s) = heap.Undefined
						}
						va.InitLen = ev.B + 1
					}
					val := heap.Undefined
					if ev.C != 0 {
						if target := idToRef[ev.C]; target != heap.RefNull {
							val = heap.ObjectValue(target)
						}
					}
					h.StoreElem(store, ev.B, val)
					rep.StoreOps++
				}
			}

		case OpTruncate:
			store := idToRef[ev.A]
			if store != heap.RefNull {
				h.TruncateValueArray(store, ev.B)
				rep.StoreOps++
			}

		case OpStoreCell:
			cell := idToRef[ev.A]
			if cell != heap.RefNull {
				val := heap.Undefined
				if ev.B != 0 {
					if target := idToRef[ev.B]; target != heap.RefNull {
						val = heap.ObjectValue(target)
					}
				}
				ch := h.CellHeader(cell)
				h.StoreSlot(cell, &ch.Value, val)
				rep.StoreOps++
			}

		case OpStoreCapture:
			fn := idToRef[ev.A]
			if fn != heap.RefNull {
				target := heap.RefNull
				if ev.C != 0 {
					target = idToRef[ev.C]
				}
				h.SetFuncCapture(fn, uint16(ev.B), target)
				rep.StoreOps++
			}

		case OpSetRoots:
			curRoots = rootPool[ev.A : ev.A+ev.B]
			recentStartID = recentEndID

		case OpFlattenCons:
			cons := idToRef[ev.A]
			if cons != heap.RefNull {
				cs := (*heap.ConsStringObj)(h.Ptr(cons))
				cs.Left = heap.RefNull
				cs.Right = heap.RefNull
				rep.StoreOps++
			}

		case OpStartTiming:
			// End of Setup/seed phase: start timing and reset per-run counters,
			// while retaining PeakCommittedBytes and live heap state from Setup.
			h.ResetStats()
			rep.AllocOps = 0
			rep.StoreOps = 0
			rep.SafepointOps = 0
			start = time.Now()

		case OpSafepoint:
			recentStartID = recentEndID
			h.Safepoint()
			rep.SafepointOps++

		case OpLiveCheck:
			recentStartID = recentEndID
			if cfg.VerifyIntervals {
				h.CollectMajor()
				st := h.MemoryStats()
				wantCnt, wantBytes, mainInuse := ev.LiveCheckFields()
				ir := IntervalResult{
					CheckIdx:             checkIdx,
					WantLiveCount:        wantCnt,
					GotLiveCount:         st.LastMajorLiveCount,
					WantMainLiveBytes:    wantBytes,
					GotHeapLiveBytes:     st.LastMajorLiveBytes,
					GotOccupiedLineBytes: st.OccupiedLineBytes,
					GotCommittedBytes:    st.CommittedHeapBytes,
					MainHeapInuse:        mainInuse,
				}
				rep.Intervals = append(rep.Intervals, ir)
				if wantCnt > 0 {
					var diff uint64
					if ir.GotLiveCount > wantCnt {
						diff = ir.GotLiveCount - wantCnt
					} else {
						diff = wantCnt - ir.GotLiveCount
					}
					drift := float64(diff) / float64(wantCnt)
					if drift > cfg.MaxIntervalDriftRatio {
						return rep, fmt.Errorf("replay interval check %d: live count = %d, want %d (drift %.2f%% > %.2f%%)",
							checkIdx, ir.GotLiveCount, wantCnt, drift*100, cfg.MaxIntervalDriftRatio*100)
					}
				}
			}
			checkIdx++
		}
	}

	rep.ElapsedNs = uint64(time.Since(start).Nanoseconds())
	// Run a final major GC outside the timed loop if none ran yet so
	// OccupiedOverLiveAfterMajor is always populated for the report.
	st := h.MemoryStats()
	recordPeaks(st)
	if st.MajorGCs == 0 && len(curRoots) > 0 {
		h.CollectMajor()
		st = h.MemoryStats()
	}
	rep.Stats = st
	rep.FinalHoles = h.HoleSummary()
	return rep, nil
}

// MeasureNullLoopNs measures the pure event-decoding and idToRef-lookup
// overhead of the replay harness itself (with no internal/heap operations) so
// First Gate reporting can display both raw replay time and net memory work.
func MeasureNullLoopNs(tr *Trace) uint64 {
	idToRef := make([]heap.Ref, uint64(tr.MaxID)+1)
	events := tr.Events
	rootPool := tr.RootPool
	var curRoots []uint32
	var sink uint64
	start := time.Now()
	for i := 0; i < len(events); i++ {
		ev := events[i]
		switch ev.Op {
		case OpAllocObject, OpAllocArray, OpAllocValueArray, OpAllocRawArray,
			OpAllocString, OpAllocConsString, OpAllocExtern, OpAllocCell, OpAllocFunction:
			idToRef[ev.A] = heap.Ref(ev.A)
			sink++
		case OpStoreInline, OpSetPropStore, OpSetElems, OpStoreElem, OpStoreCapture:
			sink += uint64(idToRef[ev.A]) + uint64(idToRef[ev.C])
		case OpStoreProp:
			sink += uint64(idToRef[ev.A]) + uint64(idToRef[ev.B]) + uint64(idToRef[ev.D])
		case OpTruncate, OpStoreCell, OpFlattenCons:
			sink += uint64(idToRef[ev.A])
		case OpSetRoots:
			curRoots = rootPool[ev.A : ev.A+ev.B]
			sink += uint64(len(curRoots))
		case OpStartTiming:
			start = time.Now()
		case OpSafepoint, OpLiveCheck:
			sink++
		}
	}
	if sink == ^uint64(0) {
		return 0
	}
	return uint64(time.Since(start).Nanoseconds())
}

// MeasureMemcpyBytesPerSec measures sequential copy bandwidth on the current
// host (used to compute the copying-nursery survivor-copy bound in First Gate).
func MeasureMemcpyBytesPerSec() float64 {
	const sz = 16 << 20
	src := make([]byte, sz)
	dst := make([]byte, sz)
	for i := 0; i < sz; i += 4096 {
		src[i] = byte(i)
	}
	// Warm up cache/pages once.
	copy(dst, src)
	const iters = 8
	start := time.Now()
	for i := 0; i < iters; i++ {
		copy(dst, src)
	}
	dt := time.Since(start).Seconds()
	if dt <= 0 {
		return 1e10
	}
	return float64(sz*iters) / dt
}
