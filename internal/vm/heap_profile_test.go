package vm

import (
	"bytes"
	"testing"
)

func TestHeapProfileSamplingAndPprof(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{HeapProfileRate: 1024})

	if !r.HeapProfilingActive() {
		t.Fatal("expected profiling active with HeapProfileRate > 0")
	}
	src := `
function makeGarbage() {
  var arr = [];
  for (var i = 0; i < 2000; i++) arr.push({ idx: i, text: "item-" + i });
  return arr.length;
}
function keepAlive() {
  var out = [];
  for (var i = 0; i < 500; i++) out.push({ id: i, data: "keep-" + i });
  return out;
}
var kept = keepAlive();
makeGarbage();
kept.length;
`
	if _, err := r.Run(compileForTest(t, src)); err != nil {
		t.Fatal(err)
	}
	prof := r.HeapSamplingProfile()
	if prof.Head == nil || len(prof.Stats) == 0 {
		t.Fatalf("expected non-empty profile, got head=%v stats=%d", prof.Head, len(prof.Stats))
	}

	var foundKeep, foundGarbage bool
	var checkNode func(n *HeapProfileNode)
	checkNode = func(n *HeapProfileNode) {
		if n.CallFrame.FunctionName == "keepAlive" {
			foundKeep = true
		}
		if n.CallFrame.FunctionName == "makeGarbage" {
			foundGarbage = true
		}
		for _, ch := range n.Children {
			checkNode(ch)
		}
	}
	checkNode(prof.Head)
	if !foundKeep && !foundGarbage {
		t.Fatalf("expected profile tree to include keepAlive or makeGarbage, got stats=%+v", prof.Stats)
	}

	raw := r.EncodeHeapProfile()
	if !bytes.Contains(raw, []byte("alloc_space")) || !bytes.Contains(raw, []byte("inuse_space")) {
		t.Fatalf("pprof protobuf missing expected sample_type strings")
	}
	if !bytes.Contains(raw, []byte("keepAlive")) && !bytes.Contains(raw, []byte("makeGarbage")) {
		t.Fatalf("pprof protobuf missing expected JS function names")
	}

	// Dropping kept and running GC should reduce inuse bytes.
	r.GC()
	beforeDrop := totalInuse(r.HeapSamplingProfile())
	if _, err := r.Run(compileForTest(t, "kept = null;")); err != nil {
		t.Fatal(err)
	}
	r.GC()
	afterDrop := totalInuse(r.StopHeapSampling())
	if r.HeapProfilingActive() {
		t.Fatal("expected profiling inactive after StopHeapSampling")
	}
	if beforeDrop > 0 && afterDrop > beforeDrop {
		t.Fatalf("expected inuse bytes not to grow after dropping kept + GC: before=%d after=%d", beforeDrop, afterDrop)
	}
}

func totalInuse(p HeapSamplingProfile) uint64 {
	var sum uint64
	for _, st := range p.Stats {
		sum += st.InuseBytes
	}
	return sum
}
