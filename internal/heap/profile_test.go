package heap

import (
	"testing"
)

func TestProfileDisabledZeroState(t *testing.T) {
	t.Parallel()
	h, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	if h.Profiling() {
		t.Fatal("new heap should not be profiling")
	}
	if h.profiler != nil {
		t.Fatal("new heap should have nil profiler")
	}
	if _, err := h.AllocRawArray(256); err != nil {
		t.Fatal(err)
	}
	snap := h.ProfileSnapshot()
	if len(snap.Stats) != 0 || len(snap.Samples) != 0 {
		t.Fatalf("expected empty snapshot when disabled, got %+v", snap)
	}
}

func TestProfileSamplingAndGCPruning(t *testing.T) {
	t.Parallel()
	h, err := New(Config{MinorTrigger: 4 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	var roots []Ref
	h.TraceRoots = func(v *Visitor) {
		for _, r := range roots {
			v.VisitRef(r)
		}
	}

	var calls int
	h.StartProfiling(ProfileConfig{
		Rate: 512,
		OnSample: func(ref Ref, size uint64, kind Kind, id uint64) uint32 {
			calls++
			if kind == KindRawArray && size > 16<<10 {
				return 2
			}
			return 1
		},
	})
	if !h.Profiling() {
		t.Fatal("expected Profiling() true after StartProfiling")
	}

	// Keep one large object alive; let many small objects die in minor GC.
	live, err := h.AllocRawArray(32 << 10)
	if err != nil {
		t.Fatal(err)
	}
	roots = append(roots, live)
	for i := 0; i < 400; i++ {
		if _, err := h.AllocRawArray(256); err != nil {
			t.Fatal(err)
		}
	}

	if calls == 0 {
		t.Fatal("expected at least one sample")
	}
	before := h.ProfileSnapshot()
	if len(before.Stats) == 0 {
		t.Fatalf("expected non-empty stats before GC, got %+v", before)
	}
	var allocTag1, inuseTag1Before uint64
	for _, st := range before.Stats {
		if st.Tag == 1 {
			allocTag1 = st.AllocBytes
			inuseTag1Before = st.InuseBytes
		}
	}
	if allocTag1 == 0 || inuseTag1Before == 0 {
		t.Fatalf("expected tag 1 bytes > 0 before GC, got %+v", before.Stats)
	}

	h.CollectMinor()
	afterMinor := h.ProfileSnapshot()
	var inuseTag1After, inuseTag2After uint64
	for _, st := range afterMinor.Stats {
		switch st.Tag {
		case 1:
			inuseTag1After = st.InuseBytes
		case 2:
			inuseTag2After = st.InuseBytes
		}
	}
	if inuseTag1After >= inuseTag1Before {
		t.Fatalf("expected dead tag 1 inuse bytes to drop after minor GC: before=%d after=%d", inuseTag1Before, inuseTag1After)
	}
	if inuseTag2After == 0 {
		t.Fatalf("expected live LOS tag 2 inuse bytes > 0 after minor GC, got %+v", afterMinor.Stats)
	}

	// Drop the live LOS object and run major GC; tag 2 inuse must drop to 0.
	roots = nil
	h.CollectMajor()
	afterMajor := h.ProfileSnapshot()
	for _, st := range afterMajor.Stats {
		if st.Tag == 2 && st.InuseBytes != 0 {
			t.Fatalf("expected tag 2 inuse bytes == 0 after major GC, got %d", st.InuseBytes)
		}
	}

	final := h.StopProfiling()
	if h.Profiling() || h.profiler != nil {
		t.Fatal("expected profiler nil after StopProfiling")
	}
	if len(final.Stats) == 0 {
		t.Fatal("expected StopProfiling to return final snapshot")
	}
}

func TestProfileIncludeCollected(t *testing.T) {
	t.Parallel()
	h, err := New(Config{MinorTrigger: 4 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	h.StartProfiling(ProfileConfig{
		Rate:                  256,
		IncludeMinorCollected: true,
		IncludeMajorCollected: true,
	})
	for i := 0; i < 200; i++ {
		if _, err := h.AllocRawArray(256); err != nil {
			t.Fatal(err)
		}
	}
	before := h.ProfileSnapshot()
	h.CollectMinor()
	afterMinor := h.ProfileSnapshot()
	h.CollectMajor()
	afterMajor := h.ProfileSnapshot()

	if len(before.Stats) == 0 {
		t.Fatal("expected samples before GC")
	}
	if before.Stats[0].InuseBytes != afterMinor.Stats[0].InuseBytes {
		t.Fatalf("IncludeMinorCollected changed inuse bytes: %d -> %d", before.Stats[0].InuseBytes, afterMinor.Stats[0].InuseBytes)
	}
	if before.Stats[0].InuseBytes != afterMajor.Stats[0].InuseBytes {
		t.Fatalf("IncludeMajorCollected changed inuse bytes: %d -> %d", before.Stats[0].InuseBytes, afterMajor.Stats[0].InuseBytes)
	}
}

func TestProfileTrackAllAndTimeline(t *testing.T) {
	t.Parallel()
	h, err := New(Config{MinorTrigger: 4 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	var keep Ref
	h.TraceRoots = func(v *Visitor) {
		v.VisitRef(keep)
	}

	h.StartProfiling(ProfileConfig{TrackAll: true})
	r1, err := h.AllocRawArray(128)
	if err != nil {
		t.Fatal(err)
	}
	r2, err := h.AllocRawArray(128)
	if err != nil {
		t.Fatal(err)
	}
	keep = r1

	id1, ok1 := h.ProfileObjectID(r1)
	id2, ok2 := h.ProfileObjectID(r2)
	if !ok1 || !ok2 || id1 >= id2 {
		t.Fatalf("expected monotonic object IDs: id1=(%d,%v) id2=(%d,%v)", id1, ok1, id2, ok2)
	}
	lastID, stats := h.TakeTimelineStats()
	if lastID < id2 || len(stats) < 3 {
		t.Fatalf("expected timeline stats for allocations: lastID=%d stats=%v", lastID, stats)
	}
	// Delta should be cleared after TakeTimelineStats.
	_, stats2 := h.TakeTimelineStats()
	if len(stats2) != 0 {
		t.Fatalf("expected empty delta after clear, got %v", stats2)
	}

	h.CollectMinor()
	if _, ok := h.ProfileObjectID(r1); !ok {
		t.Fatal("expected live object ID to survive minor GC")
	}
	if _, ok := h.ProfileObjectID(r2); ok {
		t.Fatal("expected dead object ID to be pruned by minor GC")
	}
	h.StopProfiling()
}

func TestProfileStepMode(t *testing.T) {
	t.Parallel()
	h, err := New(Config{
		MinorTrigger: 64 << 10,
		Steps:        StepMode{On: true, Small: true, Every: 1, Objects: 16, Hold: 2},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	var roots []Ref
	h.TraceRoots = func(v *Visitor) {
		for _, r := range roots {
			v.VisitRef(r)
		}
	}
	h.StartProfiling(ProfileConfig{Rate: 256})
	live, err := h.AllocRawArray(16 << 10)
	if err != nil {
		t.Fatal(err)
	}
	roots = append(roots, live)
	for i := 0; i < 600; i++ {
		if _, err := h.AllocRawArray(256); err != nil {
			t.Fatal(err)
		}
		if i%50 == 0 {
			h.Safepoint()
		}
	}
	roots = nil
	h.CollectMajor()
	snap := h.StopProfiling()
	if len(snap.Stats) == 0 {
		t.Fatal("expected stats after StepMode GC")
	}
	if snap.Stats[0].InuseBytes != 0 {
		t.Fatalf("expected 0 inuse bytes after dropping all roots + major GC, got %d", snap.Stats[0].InuseBytes)
	}
}
