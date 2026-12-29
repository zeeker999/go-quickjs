package inspector

import (
	"strconv"

	"github.com/go-quickjs/go-quickjs/internal/vm"
)

func (c *session) handleHeapProfiler(method string, p params) (any, error, bool) {
	t := c.t
	v := t.vm
	switch method {
	case "HeapProfiler.enable":
		c.heapProfilerEnabled = true
		return map[string]any{}, nil, true
	case "HeapProfiler.disable":
		c.heapProfilerEnabled = false
		c.releaseHeapProfiler()
		return map[string]any{}, nil, true
	case "HeapProfiler.collectGarbage":
		v.GC()
		return map[string]any{}, nil, true
	case "HeapProfiler.startSampling":
		rate := uint64(32768)
		if p.SamplingInterval > 0 {
			rate = uint64(p.SamplingInterval)
		}
		v.StartHeapSampling(rate, p.IncludeObjectsCollectedByMinorGC, p.IncludeObjectsCollectedByMajorGC)
		t.samplingOwner = c
		c.samplingOwner = true
		if t.trackingOwner == c {
			t.trackingOwner = nil
			c.trackingOwner = false
		}
		return map[string]any{}, nil, true
	case "HeapProfiler.getSamplingProfile":
		prof := v.HeapSamplingProfile()
		return map[string]any{"profile": t.formatSamplingProfile(prof)}, nil, true
	case "HeapProfiler.stopSampling":
		prof := v.StopHeapSampling()
		if t.samplingOwner == c {
			t.samplingOwner = nil
		}
		c.samplingOwner = false
		return map[string]any{"profile": t.formatSamplingProfile(prof)}, nil, true
	case "HeapProfiler.takeHeapSnapshot":
		c.emitHeapSnapshot(p.ReportProgress)
		return map[string]any{}, nil, true
	case "HeapProfiler.getObjectByHeapObjectId":
		id, err := strconv.ParseUint(p.ObjectID, 10, 64)
		if err != nil {
			return nil, errorf("Object is not available"), true
		}
		o, ok := v.HeapObjectByID(id)
		if !ok {
			return nil, errorf("Object is not available"), true
		}
		return map[string]any{"result": c.remoteObject(o, p.ObjectGroup)}, nil, true
	case "HeapProfiler.getHeapObjectId":
		r := c.objects[p.ObjectID]
		if r == nil || !r.value.IsObject() {
			return nil, errorf("Object is not available"), true
		}
		id, ok := v.HeapObjectID(r.value.Object())
		if !ok {
			return nil, errorf("Object is not available"), true
		}
		return map[string]any{"heapSnapshotObjectId": strconv.FormatUint(id, 10)}, nil, true
	case "HeapProfiler.startTrackingHeapObjects":
		v.StartHeapTracking(p.TrackAllocations)
		t.trackingOwner = c
		c.trackingOwner = true
		if t.samplingOwner == c {
			t.samplingOwner = nil
			c.samplingOwner = false
		}
		return map[string]any{}, nil, true
	case "HeapProfiler.stopTrackingHeapObjects":
		lastID, stats := v.HeapTrackingUpdate()
		if len(stats) > 0 {
			c.event("HeapProfiler.heapStatsUpdate", map[string]any{"statsUpdate": stats})
		}
		c.event("HeapProfiler.lastSeenObjectId", map[string]any{
			"lastSeenObjectId": lastID,
			"timestamp":        0,
		})
		c.emitHeapSnapshot(p.ReportProgress)
		v.StopHeapTracking()
		if t.trackingOwner == c {
			t.trackingOwner = nil
		}
		c.trackingOwner = false
		return map[string]any{}, nil, true
	}
	return nil, nil, false
}

func (c *session) emitHeapSnapshot(reportProgress bool) {
	c.t.vm.TakeHeapSnapshot(
		func(chunk string) {
			c.event("HeapProfiler.addHeapSnapshotChunk", map[string]any{"chunk": chunk})
		},
		func(done, total int, finished bool) {
			if !reportProgress {
				return
			}
			c.event("HeapProfiler.reportHeapSnapshotProgress", map[string]any{
				"done":     done,
				"total":    total,
				"finished": finished,
			})
		},
	)
}

func (c *session) releaseHeapProfiler() {
	t := c.t
	if t.samplingOwner == c || c.samplingOwner {
		t.vm.StopHeapSampling()
		if t.samplingOwner == c {
			t.samplingOwner = nil
		}
		c.samplingOwner = false
	}
	if t.trackingOwner == c || c.trackingOwner {
		t.vm.StopHeapTracking()
		if t.trackingOwner == c {
			t.trackingOwner = nil
		}
		c.trackingOwner = false
	}
}

func (t *Target) formatSamplingProfile(prof vm.HeapSamplingProfile) map[string]any {
	head := prof.Head
	if head == nil {
		head = &vm.HeapProfileNode{
			ID:        1,
			CallFrame: vm.HeapProfileFrame{FunctionName: "(root)", ScriptID: "0"},
		}
	}
	samples := make([]map[string]any, 0, len(prof.Samples))
	for _, s := range prof.Samples {
		samples = append(samples, map[string]any{
			"size":    s.Size,
			"nodeId":  s.NodeID,
			"ordinal": s.Ordinal,
		})
	}
	return map[string]any{
		"head":    t.formatProfileNode(head),
		"samples": samples,
	}
}

func (t *Target) formatProfileNode(n *vm.HeapProfileNode) map[string]any {
	children := make([]map[string]any, 0, len(n.Children))
	for _, ch := range n.Children {
		children = append(children, t.formatProfileNode(ch))
	}
	url := n.CallFrame.URL
	if url != "" && t.opts.ScriptURL != nil {
		url = t.opts.ScriptURL(url)
	}
	return map[string]any{
		"id":       n.ID,
		"selfSize": n.SelfSize,
		"callFrame": map[string]any{
			"functionName": n.CallFrame.FunctionName,
			"scriptId":     n.CallFrame.ScriptID,
			"url":          url,
			"lineNumber":   n.CallFrame.LineNumber,
			"columnNumber": n.CallFrame.ColumnNumber,
		},
		"children": children,
	}
}
