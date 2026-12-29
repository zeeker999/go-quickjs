package heap

import (
	"math"
	"time"
	"unsafe"
)

// ProfileConfig configures per-heap allocation sampling or full timeline
// tracking. Profiling is strictly opt-in: when not started, Heap.profiler is
// nil and bump-pointer allocations execute zero extra instructions.
type ProfileConfig struct {
	// Rate is the mean Poisson sampling interval in bytes. Ignored when
	// TrackAll is true. If Rate == 0 and !TrackAll, StartProfiling is a no-op.
	Rate uint64
	// IncludeMinorCollected keeps objects reclaimed by minor GC in live
	// totals and recorded samples.
	IncludeMinorCollected bool
	// IncludeMajorCollected keeps objects reclaimed by major GC in live
	// totals and recorded samples.
	IncludeMajorCollected bool
	// TrackAll forces every allocation through slowAlloc by setting
	// limit = cursor, assigning monotonic object IDs and recording per-bucket
	// timeline deltas for CDP HeapProfiler.startTrackingHeapObjects.
	TrackAll bool
	// OnSample is called on a sampled allocation (or every allocation when
	// TrackAll is true) with the newly allocated Ref (or RefNull for external
	// Go payload/record growth), byte size, Kind, and assigned tracking ID
	// (0 unless TrackAll is true). It returns an opaque tag (e.g., stack ID).
	//
	// OnSample MUST NOT allocate on the engine heap, invoke script, or collect.
	OnSample func(ref Ref, size uint64, kind Kind, id uint64) uint32
}

// SampleStats aggregates sampled allocation counts and bytes for one tag.
type SampleStats struct {
	Tag          uint32
	AllocObjects uint64
	AllocBytes   uint64
	InuseObjects uint64
	InuseBytes   uint64
}

// SampleRecord describes a single recorded sample for CDP SamplingHeapProfile.
type SampleRecord struct {
	Size    uint64
	Tag     uint32
	Ordinal uint64
}

// ProfileSnapshot captures the profiler's current state without stopping it.
type ProfileSnapshot struct {
	Rate    uint64
	Stats   []SampleStats
	Samples []SampleRecord
}

const (
	maxSampleRecords = 65536
	timelineFragSize = 1024 // objects per heapStatsUpdate bucket
)

type sampledObj struct {
	_       [0]func()
	ref     Ref
	tag     uint32
	size    uint64
	weight  float64
	ordinal uint64
	id      uint64
}

type tagAccum struct {
	_            [0]func()
	allocObjects float64
	allocBytes   float64
	inuseObjects float64
	inuseBytes   float64
}

type timelineBucket struct {
	_     [0]func()
	count uint64
	bytes uint64
}

type heapProfiler struct {
	cfg         ProfileConfig
	rng         uint64
	rem         int64
	nextOrdinal uint64
	nextObjID   uint64

	liveYoung []sampledObj
	liveOld   []sampledObj
	byTag     map[uint32]*tagAccum
	samples   []SampleRecord
	// deadOrdinals tracks ordinals removed by GC when live-only filtering is
	// active so ProfileSnapshot excludes collected samples cleanly.
	deadOrdinals map[uint64]struct{}

	// objIDs maps live Refs to monotonic tracking IDs when TrackAll is true.
	objIDs map[Ref]uint64
	// timelineDelta holds count/byte deltas per fragment index since last
	// TakeTimelineStats call.
	timelineDelta map[uint32]*timelineBucket
}

func newHeapProfiler(h *Heap, cfg ProfileConfig) *heapProfiler {
	seed := uint64(time.Now().UnixNano()) ^ uint64(uintptr(unsafe.Pointer(h)))*0x9e3779b97f4a7c15
	if seed == 0 {
		seed = 0xd1b54a32d192ed03
	}
	p := &heapProfiler{
		cfg:   cfg,
		rng:   seed,
		byTag: make(map[uint32]*tagAccum),
	}
	if cfg.TrackAll {
		p.objIDs = make(map[Ref]uint64)
		p.timelineDelta = make(map[uint32]*timelineBucket)
	} else {
		p.rem = int64(p.drawInterval())
	}
	if !cfg.IncludeMinorCollected || !cfg.IncludeMajorCollected {
		p.deadOrdinals = make(map[uint64]struct{})
	}
	return p
}

// nextUint64 generates a per-runtime SplitMix64 value.
func (p *heapProfiler) nextUint64() uint64 {
	p.rng += 0x9e3779b97f4a7c15
	z := p.rng
	z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
	z = (z ^ (z >> 27)) * 0x94d049bb133111eb
	return z ^ (z >> 31)
}

// drawInterval draws an exponential interval with mean p.cfg.Rate.
func (p *heapProfiler) drawInterval() uint64 {
	rate := p.cfg.Rate
	if rate == 0 {
		return 1 << 30
	}
	// Uniform in (0, 1].
	u := (float64(p.nextUint64()>>11) + 0.5) / float64(uint64(1)<<53)
	step := math.Ceil(-float64(rate) * math.Log(u))
	maxStep := float64(rate) * 20
	if step < 1 {
		step = 1
	} else if step > maxStep {
		step = maxStep
	}
	return uint64(step)
}

// sampleWeight returns the unbiased Poisson scaling factor for an allocation
// of size bytes at mean interval rate.
func (p *heapProfiler) sampleWeight(size uint64) float64 {
	if p.cfg.TrackAll || p.cfg.Rate == 0 || size == 0 {
		return 1.0
	}
	ratio := float64(size) / float64(p.cfg.Rate)
	if ratio > 40 {
		return 1.0
	}
	denom := -math.Expm1(-ratio)
	if denom <= 0 {
		return 1.0
	}
	return 1.0 / denom
}

// consume subtracts fast-path bump bytes consumed since the last reconcile.
func (p *heapProfiler) consume(delta uint64) {
	if p.cfg.TrackAll || delta == 0 {
		return
	}
	if delta > uint64(1)<<62 {
		p.rem = 0
		return
	}
	p.rem -= int64(delta)
}

// onAlloc records an allocation made on the heap (Immix, overflow, or LOS).
// Called after initHeader and before reconcileLimit.
func (p *heapProfiler) onAlloc(h *Heap, ref Ref, size uint64, kind Kind) {
	if p.cfg.TrackAll {
		p.nextObjID++
		id := p.nextObjID
		if ref != RefNull {
			p.objIDs[ref] = id
		}
		frag := uint32((id - 1) / timelineFragSize)
		b := p.timelineDelta[frag]
		if b == nil {
			b = &timelineBucket{}
			p.timelineDelta[frag] = b
		}
		b.count++
		b.bytes += size
		if p.cfg.OnSample != nil {
			p.recordSample(ref, size, kind, id, 1.0, false)
		}
		return
	}

	// Fast-path bytes were already subtracted by reconcileConsumed; subtract
	// this allocation's size only if it wasn't part of cursor movement.
	if p.rem > 0 {
		return
	}
	for p.rem <= 0 {
		p.rem += int64(p.drawInterval())
	}
	w := p.sampleWeight(size)
	p.recordSample(ref, size, kind, 0, w, false)
}

// onAllocSize accounts for an allocation whose size was NOT yet subtracted via
// reconcileConsumed (allocFromOverflow, allocLOS).
func (p *heapProfiler) onAllocSize(h *Heap, ref Ref, size uint64, kind Kind) {
	if !p.cfg.TrackAll {
		p.consume(size)
	}
	p.onAlloc(h, ref, size, kind)
}

// onExternal accounts for Go-heap external payload or record growth.
func (p *heapProfiler) onExternal(h *Heap, size uint64) {
	if p.cfg.TrackAll || size == 0 {
		return
	}
	p.consume(size)
	if p.rem > 0 {
		return
	}
	for p.rem <= 0 {
		p.rem += int64(p.drawInterval())
	}
	w := p.sampleWeight(size)
	p.recordSample(RefNull, size, KindRawArray, 0, w, true)
}

func (p *heapProfiler) recordSample(ref Ref, size uint64, kind Kind, id uint64, weight float64, external bool) {
	var tag uint32
	if p.cfg.OnSample != nil {
		tag = p.cfg.OnSample(ref, size, kind, id)
	}
	acc := p.byTag[tag]
	if acc == nil {
		acc = &tagAccum{}
		p.byTag[tag] = acc
	}
	scaledBytes := float64(size) * weight
	acc.allocObjects += weight
	acc.allocBytes += scaledBytes
	acc.inuseObjects += weight
	acc.inuseBytes += scaledBytes

	p.nextOrdinal++
	ord := p.nextOrdinal
	if len(p.samples) < maxSampleRecords {
		p.samples = append(p.samples, SampleRecord{
			Size:    uint64(math.Round(scaledBytes)),
			Tag:     tag,
			Ordinal: ord,
		})
	}
	if ref != RefNull {
		p.liveYoung = append(p.liveYoung, sampledObj{
			ref:     ref,
			tag:     tag,
			size:    size,
			weight:  weight,
			ordinal: ord,
			id:      id,
		})
	}
	_ = external
}

func (p *heapProfiler) dropEntry(e sampledObj) {
	if acc := p.byTag[e.tag]; acc != nil {
		acc.inuseObjects -= e.weight
		acc.inuseBytes -= float64(e.size) * e.weight
		if acc.inuseObjects < 0 {
			acc.inuseObjects = 0
		}
		if acc.inuseBytes < 0 {
			acc.inuseBytes = 0
		}
	}
	if p.deadOrdinals != nil {
		p.deadOrdinals[e.ordinal] = struct{}{}
	}
}

// sweepMinor prunes dead young samples and promotes survivors to liveOld.
// Called before young blocks/LOS spans are recycled.
func (p *heapProfiler) sweepMinor(h *Heap) {
	keep := p.liveYoung[:0]
	for _, e := range p.liveYoung {
		if h.isLiveMinor(e.ref) {
			p.liveOld = append(p.liveOld, e)
		} else if p.cfg.IncludeMinorCollected {
			// Retain in totals; no longer tracked by ref since the block will be reused.
			continue
		} else {
			p.dropEntry(e)
		}
	}
	p.liveYoung = keep[:0]
	if p.objIDs != nil {
		for ref := range p.objIDs {
			if !h.isLiveMinor(ref) {
				delete(p.objIDs, ref)
			}
		}
	}
}

// sweepMajor prunes dead samples across both young and old lists.
// Called after marking completes and before dead blocks/LOS spans are freed.
func (p *heapProfiler) sweepMajor(h *Heap) {
	keep := p.liveOld[:0]
	for _, e := range p.liveOld {
		if h.isLiveMajor(e.ref) {
			keep = append(keep, e)
		} else if p.cfg.IncludeMajorCollected {
			continue
		} else {
			p.dropEntry(e)
		}
	}
	for _, e := range p.liveYoung {
		if h.isLiveMajor(e.ref) {
			keep = append(keep, e)
		} else if p.cfg.IncludeMajorCollected {
			continue
		} else {
			p.dropEntry(e)
		}
	}
	p.liveOld = keep
	p.liveYoung = p.liveYoung[:0]
	if p.objIDs != nil {
		for ref := range p.objIDs {
			if !h.isLiveMajor(ref) {
				delete(p.objIDs, ref)
			}
		}
	}
}

func (p *heapProfiler) snapshot() ProfileSnapshot {
	stats := make([]SampleStats, 0, len(p.byTag))
	for tag, acc := range p.byTag {
		stats = append(stats, SampleStats{
			Tag:          tag,
			AllocObjects: uint64(math.Round(acc.allocObjects)),
			AllocBytes:   uint64(math.Round(acc.allocBytes)),
			InuseObjects: uint64(math.Round(acc.inuseObjects)),
			InuseBytes:   uint64(math.Round(acc.inuseBytes)),
		})
	}
	var samples []SampleRecord
	if len(p.samples) > 0 {
		samples = make([]SampleRecord, 0, len(p.samples))
		for _, s := range p.samples {
			if p.deadOrdinals != nil {
				if _, dead := p.deadOrdinals[s.Ordinal]; dead {
					continue
				}
			}
			samples = append(samples, s)
		}
	}
	return ProfileSnapshot{
		Rate:    p.cfg.Rate,
		Stats:   stats,
		Samples: samples,
	}
}

// StartProfiling enables allocation sampling or timeline tracking on h.
// Re-calling replaces any active profiler configuration.
func (h *Heap) StartProfiling(cfg ProfileConfig) {
	if h == nil || h.closed {
		return
	}
	if !cfg.TrackAll && cfg.Rate == 0 {
		return
	}
	h.reconcileConsumed()
	h.profiler = newHeapProfiler(h, cfg)
	h.reconcileLimit()
}

// StopProfiling disables profiling on h, restores the normal bump limit, and
// returns the final snapshot.
func (h *Heap) StopProfiling() ProfileSnapshot {
	if h == nil || h.profiler == nil {
		return ProfileSnapshot{}
	}
	h.reconcileConsumed()
	snap := h.profiler.snapshot()
	h.profiler = nil
	if !h.closed {
		h.reconcileLimit()
	}
	return snap
}

// ProfileSnapshot returns the active profiler's current snapshot without
// stopping it.
func (h *Heap) ProfileSnapshot() ProfileSnapshot {
	if h == nil || h.profiler == nil {
		return ProfileSnapshot{}
	}
	h.reconcileConsumed()
	return h.profiler.snapshot()
}

// Profiling reports whether allocation sampling or timeline tracking is active.
func (h *Heap) Profiling() bool {
	return h != nil && h.profiler != nil
}

// ProfileObjectID returns the monotonic tracking ID assigned to ref while
// TrackAll profiling is active.
func (h *Heap) ProfileObjectID(ref Ref) (uint64, bool) {
	if h == nil || h.profiler == nil || h.profiler.objIDs == nil {
		return 0, false
	}
	id, ok := h.profiler.objIDs[ref]
	return id, ok
}

// LastProfileObjectID returns the last monotonic object ID assigned by
// TrackAll profiling.
func (h *Heap) LastProfileObjectID() uint64 {
	if h == nil || h.profiler == nil {
		return 0
	}
	return h.profiler.nextObjID
}

// TakeTimelineStats returns the last seen object ID and flattened
// [fragmentIndex, count, bytes, ...] deltas since the previous call, clearing
// the delta map.
func (h *Heap) TakeTimelineStats() (lastID uint64, stats []uint64) {
	if h == nil || h.profiler == nil || h.profiler.timelineDelta == nil {
		return 0, nil
	}
	p := h.profiler
	lastID = p.nextObjID
	if len(p.timelineDelta) == 0 {
		return lastID, nil
	}
	stats = make([]uint64, 0, len(p.timelineDelta)*3)
	for frag, b := range p.timelineDelta {
		stats = append(stats, uint64(frag), b.count, b.bytes)
	}
	clear(p.timelineDelta)
	return lastID, stats
}
