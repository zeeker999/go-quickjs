package inspector

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestHeapProfilerCDP(t *testing.T) {
	t.Parallel()
	_, _, tg := newTarget(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		defer close(done)
		c := dial(t, tg.WebSocketURL())
		c.call("Runtime.enable", nil)
		c.call("HeapProfiler.enable", nil)

		domains := c.call("Schema.getDomains", nil)
		domJSON, _ := json.Marshal(domains)
		if !strings.Contains(string(domJSON), `"HeapProfiler"`) {
			t.Errorf("Schema.getDomains missing HeapProfiler: %s", domJSON)
			cancel()
			return
		}

		// Runtime.getHeapUsage reports real non-zero engine heap usage.
		usage := c.call("Runtime.getHeapUsage", nil)
		used, _ := usage["usedSize"].(float64)
		total, _ := usage["totalSize"].(float64)
		if used <= 0 || total < used {
			t.Errorf("unexpected heap usage: used=%v total=%v", used, total)
			cancel()
			return
		}

		// Allocation sampling via Runtime.evaluate on the runtime goroutine.
		c.call("HeapProfiler.startSampling", map[string]any{"samplingInterval": 512})
		c.call("Runtime.evaluate", map[string]any{"expression": `
(function allocWork() {
  var list = [];
  for (var i = 0; i < 1500; i++) list.push({ i: i, name: "item-" + i });
  globalThis.held = list;
  return list.length;
})()`})

		profRes := c.call("HeapProfiler.getSamplingProfile", nil)
		if profRes["profile"] == nil {
			t.Errorf("missing profile in getSamplingProfile: %v", profRes)
			cancel()
			return
		}
		stopRes := c.call("HeapProfiler.stopSampling", nil)
		if stopRes["profile"] == nil {
			t.Errorf("missing profile in stopSampling: %v", stopRes)
			cancel()
			return
		}

		// Heap snapshot streaming + progress events.
		c.call("HeapProfiler.takeHeapSnapshot", map[string]any{"reportProgress": true})
		var sb strings.Builder
		var sawFinished bool
		for !sawFinished {
			m, ok := <-c.events
			if !ok {
				t.Errorf("connection closed waiting for snapshot")
				cancel()
				return
			}
			method, _ := m["method"].(string)
			p, _ := m["params"].(map[string]any)
			switch method {
			case "HeapProfiler.addHeapSnapshotChunk":
				ch, _ := p["chunk"].(string)
				sb.WriteString(ch)
			case "HeapProfiler.reportHeapSnapshotProgress":
				if fin, _ := p["finished"].(bool); fin {
					sawFinished = true
				}
			}
		}
		// Drain any chunks queued after progress(finished).
	drain:
		for {
			select {
			case m := <-c.events:
				if m["method"] == "HeapProfiler.addHeapSnapshotChunk" {
					p, _ := m["params"].(map[string]any)
					ch, _ := p["chunk"].(string)
					sb.WriteString(ch)
				}
			default:
				break drain
			}
		}

		var parsed map[string]any
		if err := json.Unmarshal([]byte(sb.String()), &parsed); err != nil {
			t.Errorf("invalid heapsnapshot JSON from CDP: %v", err)
			cancel()
			return
		}
		for _, k := range []string{"snapshot", "nodes", "edges", "strings"} {
			if parsed[k] == nil {
				t.Errorf("heapsnapshot missing %q", k)
			}
		}

		// getHeapObjectId <-> getObjectByHeapObjectId round-trip.
		evalRes := c.call("Runtime.evaluate", map[string]any{"expression": "globalThis.held"})
		objID, _ := get(evalRes, "result", "objectId").(string)
		if objID == "" {
			t.Errorf("missing objectId for globalThis.held: %v", evalRes)
			cancel()
			return
		}
		hidRes := c.call("HeapProfiler.getHeapObjectId", map[string]any{"objectId": objID})
		hid, _ := hidRes["heapSnapshotObjectId"].(string)
		if hid == "" {
			t.Errorf("missing heapSnapshotObjectId: %v", hidRes)
			cancel()
			return
		}
		byID := c.call("HeapProfiler.getObjectByHeapObjectId", map[string]any{"objectId": hid})
		if get(byID, "result", "type") != "object" {
			t.Errorf("unexpected getObjectByHeapObjectId result: %v", byID)
		}

		// collectGarbage.
		c.call("HeapProfiler.collectGarbage", nil)

		// Tracking timeline start & stop.
		c.call("HeapProfiler.startTrackingHeapObjects", map[string]any{"trackAllocations": true})
		c.call("Runtime.evaluate", map[string]any{"expression": `var tmp = { a: 1, b: [1, 2, 3] }; tmp.a;`})
		c.call("HeapProfiler.stopTrackingHeapObjects", map[string]any{"reportProgress": false})
		c.await("HeapProfiler.lastSeenObjectId")
		c.await("HeapProfiler.addHeapSnapshotChunk")

		// Release WaitForDebugger.
		c.call("Runtime.runIfWaitingForDebugger", nil)
	}()

	if err := tg.WaitForDebugger(ctx, false); err != nil {
		t.Fatalf("WaitForDebugger: %v", err)
	}
	<-done
}

func TestHeapProfilerDisconnectStopsSampling(t *testing.T) {
	t.Parallel()
	_, _, tg := newTarget(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	clientDone := make(chan struct{})
	go func() {
		defer close(clientDone)
		c := dial(t, tg.WebSocketURL())
		c.call("HeapProfiler.enable", nil)
		c.call("HeapProfiler.startSampling", map[string]any{"samplingInterval": 1024})
		c.conn.Close()
	}()

	go func() {
		<-clientDone
		c2 := dial(t, tg.WebSocketURL())
		c2.call("HeapProfiler.enable", nil)
		c2.call("Runtime.getHeapUsage", nil)
		c2.call("Runtime.runIfWaitingForDebugger", nil)
	}()

	if err := tg.WaitForDebugger(ctx, false); err != nil {
		t.Fatalf("WaitForDebugger: %v", err)
	}
	if tg.vm.HeapProfilingActive() {
		t.Fatalf("expected profiling stopped after owner client disconnected")
	}
}
