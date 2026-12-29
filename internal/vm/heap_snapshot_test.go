package vm

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestHeapSnapshotFormatAndWeakEdges(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})

	src := `
var wm = new WeakMap();
var wk = { tag: "weak-key" };
var wv = { tag: "weak-val" };
wm.set(wk, wv);
globalThis.myHolder = { name: "hello", arr: [1, 2, { nested: true }], wm: wm };
`
	if _, err := r.Run(compileForTest(t, src)); err != nil {
		t.Fatal(err)
	}

	var sb strings.Builder
	var progressCount int
	var finished bool
	r.TakeHeapSnapshot(
		func(chunk string) { sb.WriteString(chunk) },
		func(done, total int, fin bool) {
			progressCount++
			if fin {
				finished = true
			}
		},
	)
	if !finished || progressCount == 0 {
		t.Fatalf("expected progress callback with finished=true, got count=%d finished=%v", progressCount, finished)
	}

	var snap struct {
		Snapshot struct {
			NodeCount int `json:"node_count"`
			EdgeCount int `json:"edge_count"`
		} `json:"snapshot"`
		Nodes   []int64  `json:"nodes"`
		Edges   []int64  `json:"edges"`
		Strings []string `json:"strings"`
	}
	if err := json.Unmarshal([]byte(sb.String()), &snap); err != nil {
		t.Fatalf("invalid heapsnapshot JSON: %v", err)
	}
	if snap.Snapshot.NodeCount == 0 || snap.Snapshot.EdgeCount == 0 {
		t.Fatalf("empty snapshot: nodes=%d edges=%d", snap.Snapshot.NodeCount, snap.Snapshot.EdgeCount)
	}
	if len(snap.Nodes) != snap.Snapshot.NodeCount*hsNodeFields {
		t.Fatalf("nodes length mismatch: got %d want %d", len(snap.Nodes), snap.Snapshot.NodeCount*hsNodeFields)
	}
	if len(snap.Edges) != snap.Snapshot.EdgeCount*hsEdgeFields {
		t.Fatalf("edges length mismatch: got %d want %d", len(snap.Edges), snap.Snapshot.EdgeCount*hsEdgeFields)
	}
	var sumEdges int64
	for i := 0; i < snap.Snapshot.NodeCount; i++ {
		sumEdges += snap.Nodes[i*hsNodeFields+4]
	}
	if sumEdges != int64(snap.Snapshot.EdgeCount) {
		t.Fatalf("sum of node edge_count=%d != edge_count=%d", sumEdges, snap.Snapshot.EdgeCount)
	}
	var hasWeak bool
	for i := 0; i < snap.Snapshot.EdgeCount; i++ {
		if snap.Edges[i*hsEdgeFields] == hsEdgeWeak {
			hasWeak = true
			break
		}
	}
	if !hasWeak {
		t.Fatal("expected at least one weak edge from WeakMap ephemeron table")
	}

	// Verify HeapObjectID / HeapObjectByID round-trip and pruning after GC.
	holderVal, err := r.Run(compileForTest(t, "globalThis.myHolder"))
	if err != nil {
		t.Fatal(err)
	}
	id, ok := r.HeapObjectID(holderVal.Object())
	if !ok || id == 0 {
		t.Fatalf("expected HeapObjectID for live myHolder, got (%d, %v)", id, ok)
	}
	got, ok := r.HeapObjectByID(id)
	if !ok || got != holderVal.Object() {
		t.Fatalf("HeapObjectByID(%d) mismatch: got (%v, %v)", id, got, ok)
	}
	if _, err := r.Run(compileForTest(t, "globalThis.myHolder = null;")); err != nil {
		t.Fatal(err)
	}
	holderVal = Undefined
	r.GC()
	if _, ok := r.HeapObjectByID(id); ok {
		t.Fatal("expected HeapObjectByID to return false after object is collected")
	}
}
