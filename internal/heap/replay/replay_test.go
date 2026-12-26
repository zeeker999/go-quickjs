package replay

import (
	"bytes"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// buildSyntheticTrace creates a realistic workload mixing long-lived tree nodes,
// carded element arrays, out-of-line PropStores, strings, ropes, LOS buffers,
// closures, external payloads, mutations, safepoints, and interval checks.
func buildSyntheticTrace(omitStore bool) *Trace {
	tr := &Trace{Name: "synthetic"}
	nextID := uint32(1)
	allocID := func() uint32 {
		id := nextID
		nextID++
		return id
	}

	// Root array holding a carded backing store of 600 slots.
	rootArr := allocID()
	tr.AddEvent(Event{Op: OpAllocArray, A: rootArr, Aux8: 2})
	elemStore := allocID()
	tr.AddEvent(Event{Op: OpAllocValueArray, A: elemStore, B: 600, Aux8: uint8(heap.KindValueArray)})
	tr.AddEvent(Event{Op: OpSetElems, A: rootArr, B: elemStore, C: 600})

	// Long-lived object with an out-of-line PropStore.
	holder := allocID()
	tr.AddEvent(Event{Op: OpAllocObject, A: holder, Aux8: 2})
	pStore := allocID()
	tr.AddEvent(Event{Op: OpAllocValueArray, A: pStore, B: 16, Aux8: uint8(heap.KindPropStore)})
	tr.AddEvent(Event{Op: OpSetPropStore, A: holder, B: pStore})

	// Long-lived closure capturing a cell.
	cell := allocID()
	tr.AddEvent(Event{Op: OpAllocCell, A: cell})
	fn := allocID()
	tr.AddEvent(Event{Op: OpAllocFunction, A: fn, Aux8: 1, B: 1})
	tr.AddEvent(Event{Op: OpStoreCapture, A: fn, B: 0, C: cell})

	roots := []uint32{rootArr, holder, fn}
	tr.AddSetRoots(roots)

	// Run 80 rounds of mixed surviving and short-lived allocations.
	keptCount := uint64(6) // rootArr, elemStore, holder, pStore, fn, cell
	for round := 0; round < 80; round++ {
		// Short-lived garbage objects and strings.
		for g := 0; g < 40; g++ {
			gObj := allocID()
			tr.AddEvent(Event{Op: OpAllocObject, A: gObj, Aux8: 4})
			gStr := allocID()
			tr.AddEvent(Event{Op: OpAllocString, A: gStr, B: 48})
			tr.AddEvent(Event{Op: OpStoreInline, A: gObj, B: 0, C: gStr})
		}

		// Allocate a surviving leaf pair (node + rope) and store into carded elemStore.
		node := allocID()
		tr.AddEvent(Event{Op: OpAllocObject, A: node, Aux8: 2})
		s1 := allocID()
		tr.AddEvent(Event{Op: OpAllocString, A: s1, B: 24})
		s2 := allocID()
		tr.AddEvent(Event{Op: OpAllocString, A: s2, B: 24})
		rope := allocID()
		tr.AddEvent(Event{Op: OpAllocConsString, A: rope, B: s1, C: s2, D: 48})
		tr.AddEvent(Event{Op: OpStoreInline, A: node, B: 0, C: rope})

		slot := uint32((round * 7) % 600)
		// Only record first write into a unique slot for exact live-count tracking.
		if round < 40 {
			slot = uint32(round * 15) // 40 distinct slots spread across cards
			if !(omitStore && round == 20) {
				tr.AddEvent(Event{Op: OpStoreElem, A: elemStore, B: slot, C: node})
			}
			keptCount += 4 // node, rope, s1, s2
		}

		// Periodically attach a temporary LOS buffer + external object that dies.
		if round%20 == 0 {
			los := allocID()
			tr.AddEvent(Event{Op: OpAllocRawArray, A: los, B: 12000})
			ex := allocID()
			tr.AddEvent(Event{Op: OpAllocExtern, A: ex, Aux8: 0, B: uint32(heap.ExternGoHeap), Extra64: 2048})
		}

		tr.AddEvent(Event{Op: OpSafepoint})

		if round == 39 {
			// Live count check: exact expected count of strongly reachable heap objects.
			tr.AddLiveCheck(keptCount, 0, 0)
		}
	}

	return tr
}

// TestHeapReplayDeterministic is the Stage 10A acceptance test verifying that
// encoding, decoding, and replaying the same memory recording twice against
// internal/heap produces identical collection counts, live bytes, occupied line
// bytes, peak committed bytes, traced bytes, and interval check counts.
func TestHeapReplayDeterministic(t *testing.T) {
	t.Parallel()

	orig := buildSyntheticTrace(false)

	var buf bytes.Buffer
	if err := WriteTrace(&buf, orig); err != nil {
		t.Fatalf("WriteTrace: %v", err)
	}
	decoded, err := ReadTrace(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("ReadTrace: %v", err)
	}
	if decoded.Name != orig.Name || decoded.MaxID != orig.MaxID || len(decoded.Events) != len(orig.Events) {
		t.Fatalf("decoded trace metadata mismatch: got (%q, %d, %d), want (%q, %d, %d)",
			decoded.Name, decoded.MaxID, len(decoded.Events), orig.Name, orig.MaxID, len(orig.Events))
	}

	cfg := Config{
		MinorTrigger:    64 << 10,
		MajorMinBytes:   256 << 10,
		LineSize:        128,
		VerifyMinor:     true,
		VerifyHeap:      true,
		VerifyIntervals: true,
	}

	r1, err := Replay(decoded, cfg)
	if err != nil {
		t.Fatalf("Replay #1: %v", err)
	}
	r2, err := Replay(decoded, cfg)
	if err != nil {
		t.Fatalf("Replay #2: %v", err)
	}

	if r1.Stats.MinorGCs == 0 {
		t.Fatal("expected at least one minor GC during synthetic replay")
	}
	if r1.Stats.MinorGCs != r2.Stats.MinorGCs ||
		r1.Stats.MajorGCs != r2.Stats.MajorGCs ||
		r1.Stats.LastMajorLiveBytes != r2.Stats.LastMajorLiveBytes ||
		r1.Stats.OccupiedLineBytes != r2.Stats.OccupiedLineBytes ||
		r1.PeakCommittedBytes != r2.PeakCommittedBytes ||
		r1.Stats.BytesTracedMinor != r2.Stats.BytesTracedMinor ||
		r1.Stats.BytesTracedMajor != r2.Stats.BytesTracedMajor ||
		len(r1.Intervals) != len(r2.Intervals) {
		t.Fatalf("non-deterministic replay:\nrun1=%+v\nrun2=%+v", r1.Stats, r2.Stats)
	}
	if len(r1.Intervals) != 1 || r1.Intervals[0].GotLiveCount != r1.Intervals[0].WantLiveCount {
		t.Fatalf("interval check mismatch: %+v", r1.Intervals)
	}
}

// TestHeapReplayIntervalVerification verifies that VerifyIntervals detects a
// missed reference store in a recording (catching recorder bugs that would
// prematurely free live objects and flatter replay metrics).
func TestHeapReplayIntervalVerification(t *testing.T) {
	t.Parallel()

	bad := buildSyntheticTrace(true) // omits round 20's OpStoreElem
	_, err := Replay(bad, Config{
		MinorTrigger:    64 << 10,
		VerifyIntervals: true,
	})
	if err == nil {
		t.Fatal("VerifyIntervals succeeded despite an omitted reference store")
	}
}

// TestHeapReplaySweepConfigurations verifies that the replay harness runs all
// First Gate configuration axes cleanly on the same recording: 128 B vs 256 B
// lines, exact vs Immix-paper conservative line marking, and StickyImmix vs
// CopyingNurseryEmulation.
func TestHeapReplaySweepConfigurations(t *testing.T) {
	t.Parallel()

	tr := buildSyntheticTrace(false)
	cases := []struct {
		name string
		cfg  Config
	}{
		{"128B_Exact", Config{MinorTrigger: 64 << 10, LineSize: 128, PaperMarking: false, VerifyHeap: true}},
		{"256B_Exact", Config{MinorTrigger: 64 << 10, LineSize: 256, PaperMarking: false, VerifyHeap: true}},
		{"128B_Paper", Config{MinorTrigger: 64 << 10, LineSize: 128, PaperMarking: true, VerifyHeap: true}},
		{"CopyingNursery", Config{MinorTrigger: 64 << 10, LineSize: 128, CopyingNurseryEmulation: true, VerifyHeap: true}},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rep, err := Replay(tr, tc.cfg)
			if err != nil {
				t.Fatalf("Replay(%s): %v", tc.name, err)
			}
			if rep.Stats.LastMajorLiveBytes == 0 {
				t.Fatalf("Replay(%s) reported 0 live bytes", tc.name)
			}
		})
	}
}
