package vm

import (
	"bytes"
	"encoding/binary"
	"sort"
	"strconv"
	"time"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// HeapProfileFrame describes one JS or native call frame in a sampling profile.
type HeapProfileFrame struct {
	FunctionName string
	ScriptID     string
	URL          string
	LineNumber   int // 0-indexed (CDP convention)
	ColumnNumber int // 0-indexed (CDP convention)
}

// HeapProfileNode is one node of a sampling heap profile call tree.
type HeapProfileNode struct {
	ID        int
	CallFrame HeapProfileFrame
	SelfSize  uint64
	Children  []*HeapProfileNode
}

// HeapProfileSample records one sample mapped to a HeapProfileNode ID.
type HeapProfileSample struct {
	Size    uint64
	NodeID  int
	Ordinal uint64
}

// HeapSamplingProfile holds both a tree view (for CDP SamplingHeapProfile) and
// flat per-stack stats (for pprof export).
type HeapSamplingProfile struct {
	Rate    uint64
	Head    *HeapProfileNode
	Samples []HeapProfileSample
	Stats   []HeapStackStats
}

// HeapStackStats aggregates allocation and live bytes for one interned call stack.
type HeapStackStats struct {
	Frames       []HeapProfileFrame
	AllocObjects uint64
	AllocBytes   uint64
	InuseObjects uint64
	InuseBytes   uint64
}

type heapRawFrame struct {
	_      [0]func()
	fn     *bytecode.Function
	native string
	pc     uint32
	pad    uint32
}

type heapProfileState struct {
	_ [0]func()
	// stacks[0] is reserved for the root (empty stack).
	stacks   [][]heapRawFrame
	stackMap map[uint64][]uint32
	scratch  []heapRawFrame

	active   bool
	tracking bool
	rate     uint64

	// snapshotRefs maps CDP heapSnapshotObjectId <-> live heap.Ref, swept on
	// every minor and major collection so HeapObjectByID never returns a freed Ref.
	snapshotRefs     map[uint64]heap.Ref
	snapshotIDs      map[heap.Ref]uint64
	snapshotSweptReg bool
}

func (r *Runtime) ensureHeapProfile() *heapProfileState {
	if r.heapProf == nil {
		r.heapProf = &heapProfileState{
			stacks:   [][]heapRawFrame{nil}, // index 0 = empty/root stack
			stackMap: make(map[uint64][]uint32),
		}
	}
	return r.heapProf
}

// HeapUsage returns the engine heap's estimated used bytes and total committed
// bytes (including Go-owned external payloads), matching CDP Runtime.getHeapUsage.
func (r *Runtime) HeapUsage() (usedBytes, totalBytes uint64) {
	if r == nil || r.heap == nil || r.heapClosed {
		return 0, 0
	}
	st := r.heap.MemoryStats()
	usedBytes = st.LastMajorLiveBytes + st.SmallAllocatedSinceGC + st.LargeObjectBytes + st.GoExternalBytes
	totalBytes = st.CommittedHeapBytes + st.GoExternalBytes
	if usedBytes > totalBytes {
		totalBytes = usedBytes
	}
	return usedBytes, totalBytes
}

// StartHeapSampling enables Poisson allocation sampling on the runtime's
// engine heap with mean interval rate bytes.
func (r *Runtime) StartHeapSampling(rate uint64, includeMinor, includeMajor bool) {
	if r == nil || r.heap == nil || r.heapClosed {
		return
	}
	if rate == 0 {
		rate = 32768
	}
	ps := r.ensureHeapProfile()
	ps.stacks = ps.stacks[:1]
	clear(ps.stackMap)
	ps.active = true
	ps.tracking = false
	ps.rate = rate
	r.heap.StartProfiling(heap.ProfileConfig{
		Rate:                  rate,
		IncludeMinorCollected: includeMinor,
		IncludeMajorCollected: includeMajor,
		OnSample:              r.onHeapSample,
	})
}

// StopHeapSampling stops allocation sampling and returns the final profile.
func (r *Runtime) StopHeapSampling() HeapSamplingProfile {
	if r == nil || r.heap == nil || r.heapClosed {
		return HeapSamplingProfile{}
	}
	snap := r.heap.StopProfiling()
	prof := r.buildSamplingProfile(snap)
	if r.heapProf != nil {
		r.heapProf.active = false
		r.heapProf.tracking = false
	}
	return prof
}

// HeapSamplingProfile returns the current sampling profile without stopping
// sampling.
func (r *Runtime) HeapSamplingProfile() HeapSamplingProfile {
	if r == nil || r.heap == nil || r.heapClosed {
		return HeapSamplingProfile{}
	}
	snap := r.heap.ProfileSnapshot()
	return r.buildSamplingProfile(snap)
}

// StartHeapTracking enables TrackAll heap allocation tracking for CDP's
// allocation timeline. When trackAllocations is true, call stacks are captured
// on each allocation as well.
func (r *Runtime) StartHeapTracking(trackAllocations bool) {
	if r == nil || r.heap == nil || r.heapClosed {
		return
	}
	ps := r.ensureHeapProfile()
	ps.stacks = ps.stacks[:1]
	clear(ps.stackMap)
	ps.active = true
	ps.tracking = true
	ps.rate = 0
	var cb func(heap.Ref, uint64, heap.Kind, uint64) uint32
	if trackAllocations {
		cb = r.onHeapSample
	}
	r.heap.StartProfiling(heap.ProfileConfig{
		TrackAll: true,
		OnSample: cb,
	})
}

// StopHeapTracking disables TrackAll allocation tracking.
func (r *Runtime) StopHeapTracking() {
	if r == nil || r.heap == nil || r.heapClosed {
		return
	}
	r.heap.StopProfiling()
	if r.heapProf != nil {
		r.heapProf.active = false
		r.heapProf.tracking = false
	}
}

// HeapTrackingUpdate returns the last seen tracking object ID and flattened
// [fragmentIndex, count, bytes, ...] deltas since the previous call.
func (r *Runtime) HeapTrackingUpdate() (lastID uint64, stats []uint64) {
	if r == nil || r.heap == nil || r.heapClosed {
		return 0, nil
	}
	return r.heap.TakeTimelineStats()
}

// HeapProfilingActive reports whether sampling or timeline tracking is active.
func (r *Runtime) HeapProfilingActive() bool {
	return r != nil && r.heap != nil && r.heap.Profiling()
}

// onHeapSample captures the current JS call stack without allocating on the
// engine heap or invoking script, interns it, and returns its stack ID.
func (r *Runtime) onHeapSample(_ heap.Ref, _ uint64, _ heap.Kind, _ uint64) uint32 {
	ps := r.heapProf
	if ps == nil {
		return 0
	}
	frames := ps.scratch[:0]
	for i := r.frameDepth - 1; i >= 0; i-- {
		f := r.frameAt(i)
		if f.native != "" {
			frames = append(frames, heapRawFrame{native: f.native})
			continue
		}
		if f.cl == nil {
			continue
		}
		frames = append(frames, heapRawFrame{fn: f.cl.fn, pc: r.framePC(f, i)})
	}
	ps.scratch = frames
	if len(frames) == 0 {
		return 0
	}
	return ps.internStack(frames)
}

func (ps *heapProfileState) internStack(frames []heapRawFrame) uint32 {
	var h uint64 = 14695981039346656037
	for _, fr := range frames {
		// Mix function name/pointer, native name, and pc via FNV-1a.
		if fr.fn != nil {
			h ^= uint64(fr.fn.Start) * 0x9e3779b97f4a7c15
			h *= 1099511628211
			for i := 0; i < len(fr.fn.Name); i++ {
				h ^= uint64(fr.fn.Name[i])
				h *= 1099511628211
			}
			if fr.fn.Script != nil {
				for i := 0; i < len(fr.fn.Script.Name); i++ {
					h ^= uint64(fr.fn.Script.Name[i])
					h *= 1099511628211
				}
			}
		}
		for i := 0; i < len(fr.native); i++ {
			h ^= uint64(fr.native[i])
			h *= 1099511628211
		}
		h ^= uint64(fr.pc)
		h *= 1099511628211
	}
	if bucket := ps.stackMap[h]; len(bucket) > 0 {
		for _, id := range bucket {
			if rawFramesEqual(ps.stacks[id], frames) {
				return id
			}
		}
	}
	cp := make([]heapRawFrame, len(frames))
	copy(cp, frames)
	id := uint32(len(ps.stacks))
	ps.stacks = append(ps.stacks, cp)
	ps.stackMap[h] = append(ps.stackMap[h], id)
	return id
}

func rawFramesEqual(a, b []heapRawFrame) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].fn != b[i].fn || a[i].pc != b[i].pc || a[i].native != b[i].native {
			return false
		}
	}
	return true
}

func (r *Runtime) resolveProfileFrame(fr heapRawFrame) HeapProfileFrame {
	if fr.native != "" {
		return HeapProfileFrame{FunctionName: fr.native}
	}
	if fr.fn == nil {
		return HeapProfileFrame{FunctionName: "(program)"}
	}
	name := fr.fn.Name
	if name == "" {
		name = "(anonymous)"
	}
	out := HeapProfileFrame{FunctionName: name}
	if fr.fn.Script != nil {
		out.URL = fr.fn.Script.Name
		if r.debug != nil {
			if ds := r.debug.byScript[fr.fn.Script]; ds != nil {
				out.ScriptID = strconv.Itoa(ds.ID)
			}
		}
	}
	line, col := fr.fn.PositionAt(fr.pc)
	if line > 0 {
		out.LineNumber = int(line - 1)
	}
	if col > 0 {
		out.ColumnNumber = int(col - 1)
	}
	return out
}

func (r *Runtime) buildSamplingProfile(snap heap.ProfileSnapshot) HeapSamplingProfile {
	nextID := 1
	root := &HeapProfileNode{
		ID:        nextID,
		CallFrame: HeapProfileFrame{FunctionName: "(root)", ScriptID: "0"},
	}
	nextID++

	ps := r.heapProf
	tagToNodeID := make(map[uint32]int, len(snap.Stats))
	var stats []HeapStackStats

	// Sort stats by tag for deterministic output.
	sorted := make([]heap.SampleStats, len(snap.Stats))
	copy(sorted, snap.Stats)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Tag < sorted[j].Tag })

	for _, st := range sorted {
		var raw []heapRawFrame
		if ps != nil && int(st.Tag) < len(ps.stacks) {
			raw = ps.stacks[st.Tag]
		}
		resolved := make([]HeapProfileFrame, len(raw))
		for i, rf := range raw {
			resolved[i] = r.resolveProfileFrame(rf)
		}
		// Walk from outermost frame to innermost frame to build the call tree.
		cur := root
		for i := len(resolved) - 1; i >= 0; i-- {
			fr := resolved[i]
			var child *HeapProfileNode
			for _, c := range cur.Children {
				if c.CallFrame == fr {
					child = c
					break
				}
			}
			if child == nil {
				child = &HeapProfileNode{
					ID:        nextID,
					CallFrame: fr,
				}
				nextID++
				cur.Children = append(cur.Children, child)
			}
			cur = child
		}
		cur.SelfSize += st.InuseBytes
		tagToNodeID[st.Tag] = cur.ID
		stats = append(stats, HeapStackStats{
			Frames:       resolved,
			AllocObjects: st.AllocObjects,
			AllocBytes:   st.AllocBytes,
			InuseObjects: st.InuseObjects,
			InuseBytes:   st.InuseBytes,
		})
	}

	var samples []HeapProfileSample
	if len(snap.Samples) > 0 {
		samples = make([]HeapProfileSample, 0, len(snap.Samples))
		for _, s := range snap.Samples {
			nid := tagToNodeID[s.Tag]
			if nid == 0 {
				nid = root.ID
			}
			samples = append(samples, HeapProfileSample{
				Size:    s.Size,
				NodeID:  nid,
				Ordinal: s.Ordinal,
			})
		}
	}

	return HeapSamplingProfile{
		Rate:    snap.Rate,
		Head:    root,
		Samples: samples,
		Stats:   stats,
	}
}

// EncodeHeapProfile returns the runtime's current engine-heap sampling profile
// encoded in uncompressed pprof protobuf format (readable by `go tool pprof`
// once gzip-compressed).
func (r *Runtime) EncodeHeapProfile() []byte {
	prof := r.HeapSamplingProfile()
	var buf bytes.Buffer
	encodePprofHeap(&buf, prof)
	return buf.Bytes()
}

// --- Minimal pure-Go pprof protobuf encoder (google.perftools.profiles.Profile) ---

type pprofStrings struct {
	list []string
	idx  map[string]int64
}

func newPprofStrings() *pprofStrings {
	return &pprofStrings{
		list: []string{""},
		idx:  map[string]int64{"": 0},
	}
}

func (s *pprofStrings) add(str string) int64 {
	if i, ok := s.idx[str]; ok {
		return i
	}
	i := int64(len(s.list))
	s.list = append(s.list, str)
	s.idx[str] = i
	return i
}

func encodePprofHeap(dst *bytes.Buffer, prof HeapSamplingProfile) {
	strs := newPprofStrings()
	typeID := func(typ, unit string) []byte {
		var b []byte
		b = pbVarint(b, 1, uint64(strs.add(typ)))
		b = pbVarint(b, 2, uint64(strs.add(unit)))
		return b
	}

	// Intern functions and locations.
	type fnKey struct {
		name string
		file string
	}
	fnIDs := make(map[fnKey]uint64)
	type locKey struct {
		fnID uint64
		line int64
	}
	locIDs := make(map[locKey]uint64)

	var fnMsgs [][]byte
	var locMsgs [][]byte
	var sampleMsgs [][]byte

	for _, st := range prof.Stats {
		if st.AllocObjects == 0 && st.AllocBytes == 0 && st.InuseObjects == 0 && st.InuseBytes == 0 {
			continue
		}
		var s []byte
		for _, fr := range st.Frames {
			fk := fnKey{name: fr.FunctionName, file: fr.URL}
			fid, ok := fnIDs[fk]
			if !ok {
				fid = uint64(len(fnMsgs) + 1)
				fnIDs[fk] = fid
				var fb []byte
				fb = pbVarint(fb, 1, fid)
				fb = pbVarint(fb, 2, uint64(strs.add(fk.name)))
				fb = pbVarint(fb, 3, uint64(strs.add(fk.name)))
				if fk.file != "" {
					fb = pbVarint(fb, 4, uint64(strs.add(fk.file)))
				}
				fnMsgs = append(fnMsgs, fb)
			}
			line := int64(fr.LineNumber + 1)
			if line < 1 {
				line = 0
			}
			lk := locKey{fnID: fid, line: line}
			lid, ok := locIDs[lk]
			if !ok {
				lid = uint64(len(locMsgs) + 1)
				locIDs[lk] = lid
				var lnb []byte
				lnb = pbVarint(lnb, 1, fid)
				if line > 0 {
					lnb = pbVarint(lnb, 2, uint64(line))
				}
				var lb []byte
				lb = pbVarint(lb, 1, lid)
				lb = pbBytes(lb, 4, lnb)
				locMsgs = append(locMsgs, lb)
			}
			s = pbVarint(s, 1, lid)
		}
		// Values: alloc_objects, alloc_space, inuse_objects, inuse_space.
		s = pbVarint(s, 2, st.AllocObjects)
		s = pbVarint(s, 2, st.AllocBytes)
		s = pbVarint(s, 2, st.InuseObjects)
		s = pbVarint(s, 2, st.InuseBytes)
		sampleMsgs = append(sampleMsgs, s)
	}

	var out []byte
	// Field 1: repeated ValueType sample_type
	out = pbBytes(out, 1, typeID("alloc_objects", "count"))
	out = pbBytes(out, 1, typeID("alloc_space", "bytes"))
	out = pbBytes(out, 1, typeID("inuse_objects", "count"))
	out = pbBytes(out, 1, typeID("inuse_space", "bytes"))
	// Field 2: repeated Sample sample
	for _, sm := range sampleMsgs {
		out = pbBytes(out, 2, sm)
	}
	// Field 4: repeated Location location
	for _, lm := range locMsgs {
		out = pbBytes(out, 4, lm)
	}
	// Field 5: repeated Function function
	for _, fm := range fnMsgs {
		out = pbBytes(out, 5, fm)
	}
	// Field 6: repeated string string_table (emitted last after all strings added)
	periodType := typeID("space", "bytes")
	// Field 9: time_nanos
	out = pbVarint(out, 9, uint64(time.Now().UnixNano()))
	// Field 11: ValueType period_type
	out = pbBytes(out, 11, periodType)
	// Field 12: int64 period
	period := prof.Rate
	if period == 0 {
		period = 1
	}
	out = pbVarint(out, 12, period)
	// Field 14: int64 default_sample_type (inuse_space = 3)
	out = pbVarint(out, 14, 3)
	for _, str := range strs.list {
		out = pbBytes(out, 6, []byte(str))
	}
	dst.Write(out)
}

func pbVarint(b []byte, field uint64, v uint64) []byte {
	b = binary.AppendUvarint(b, field<<3)
	return binary.AppendUvarint(b, v)
}

func pbBytes(b []byte, field uint64, v []byte) []byte {
	b = binary.AppendUvarint(b, (field<<3)|2)
	b = binary.AppendUvarint(b, uint64(len(v)))
	return append(b, v...)
}
