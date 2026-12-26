package heap

import (
	"errors"
	"math"
	"os"
	"runtime"
	"sort"
	"sync"
	"sync/atomic"
	"unsafe"
)

const (
	is64Bit  = math.MaxInt >> 62 & 1
	refShift = 3 * is64Bit // 3 on 64-bit (8-byte align -> 32 GiB), 0 on 32-bit

	BlockSize = 32 << 10 // 32 KiB Immix block
	BlockMask = BlockSize - 1
	ChunkSize = 2 << 20 // 2 MiB OS commit/decommit chunk (64 blocks)

	MaxCageBytes    = uint64(32) << 30 // 32 GiB max addressed by uint32 Ref << 3
	MinCageBytes    = uint64(64) << 20 // 64 MiB minimum fallback cage on 64-bit
	LimitMinCage    = uint64(256) << 20
	DefaultMaxLive  = 512               // >512 live runtimes scale reservation by 16 TiB / N
	Shared47BitPool = uint64(16) << 40  // 16 TiB budget across many runtimes
	ImmortalOffset  = uint64(64) << 10  // 64 KiB..128 KiB reserved for read-only immortal pages
	HeapStartOffset = uint64(128) << 10 // heap chunks start at 128 KiB (aligned to 64 KiB everywhere)
)

// ErrMemoryLimit reports that the runtime exceeded its memory limit or exhausted its cage.
var ErrMemoryLimit = errors.New("out of memory: the runtime's memory limit was exceeded")

// ErrNeedGC is returned by a bounded critical section (noGC > 0) when allocation
// requires a collection before proceeding.
var ErrNeedGC = errors.New("heap: collection required before allocation")

var (
	osPageSize   = uint64(os.Getpagesize())
	liveRuntimes atomic.Int64
)

// ReserveHooks allows tests to inject reservation sizes, simulated live runtime
// counts, or failures without mutating package-global state.
type ReserveHooks struct {
	Reserve          func(size uint64) ([]byte, error)
	MapChunk         func(size uint64) ([]byte, error)
	Commit           func(mem []byte) error
	Decommit         func(mem []byte) error
	ProtectReadOnly  func(mem []byte) error
	Release          func(mem []byte) error
	LiveRuntimeCount func() int64
	OnRelease        func(base uintptr, size uint64)
	// MaxCageBytes overrides the target 64-bit cage size (or 32-bit soft cap)
	// for fast deterministic exhaustion tests without changing package globals.
	MaxCageBytes uint64
}

func (h *ReserveHooks) reserve(size uint64) ([]byte, error) {
	if h != nil && h.Reserve != nil {
		return h.Reserve(size)
	}
	return osReserve(size)
}

func (h *ReserveHooks) mapChunk(size uint64) ([]byte, error) {
	if h != nil && h.MapChunk != nil {
		return h.MapChunk(size)
	}
	return osMapChunk(size)
}

func (h *ReserveHooks) commit(mem []byte) error {
	if h != nil && h.Commit != nil {
		return h.Commit(mem)
	}
	return osCommit(mem)
}

func (h *ReserveHooks) decommit(mem []byte) error {
	if h != nil && h.Decommit != nil {
		return h.Decommit(mem)
	}
	return osDecommit(mem)
}

func (h *ReserveHooks) protectReadOnly(mem []byte) error {
	if h != nil && h.ProtectReadOnly != nil {
		return h.ProtectReadOnly(mem)
	}
	return osProtectReadOnly(mem)
}

func (h *ReserveHooks) release(mem []byte) error {
	if h != nil && h.OnRelease != nil && len(mem) > 0 {
		h.OnRelease(sliceBase(mem), uint64(len(mem)))
	}
	if h != nil && h.Release != nil {
		return h.Release(mem)
	}
	return osRelease(mem)
}

func (h *ReserveHooks) liveCount() int64 {
	if h != nil && h.LiveRuntimeCount != nil {
		return h.LiveRuntimeCount()
	}
	return liveRuntimes.Load()
}

// mappingEntry describes one OS mapping owned by a runtime.
type mappingEntry struct {
	base  uintptr
	raw   []byte // exact slice passed to osRelease
	view  []byte // aligned usable view within raw (may equal raw)
	isLOS bool
}

// mappingSet is the standalone descriptor attached to mappingOwner's cleanup
// (H-20). It holds no reference to *Heap or *Runtime so cleanup can run if a
// runtime is abandoned without Close().
type mappingSet struct {
	mu       sync.Mutex
	released bool
	counted  bool
	hooks    *ReserveHooks
	entries  []mappingEntry
}

func (s *mappingSet) add(e mappingEntry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.released {
		return
	}
	s.entries = append(s.entries, e)
}

func (s *mappingSet) remove(base uintptr) (mappingEntry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, e := range s.entries {
		if e.base == base {
			last := len(s.entries) - 1
			s.entries[i] = s.entries[last]
			s.entries[last] = mappingEntry{}
			s.entries = s.entries[:last]
			return e, true
		}
	}
	return mappingEntry{}, false
}

// releaseAll releases every mapping in s exactly once (idempotent).
func (s *mappingSet) releaseAll() {
	s.mu.Lock()
	if s.released {
		s.mu.Unlock()
		return
	}
	s.released = true
	entries := s.entries
	s.entries = nil
	counted := s.counted
	s.counted = false
	hooks := s.hooks
	s.mu.Unlock()

	if counted {
		liveRuntimes.Add(-1)
	}
	for _, e := range entries {
		_ = hooks.release(e.raw)
	}
}

// mappingOwner is the Go-heap object kept live via runtime.KeepAlive across
// accesses into mapped storage (H-20).
type mappingOwner struct {
	set     *mappingSet
	cleanup runtime.Cleanup
}

func newMappingOwner(hooks *ReserveHooks, countLive bool) *mappingOwner {
	if countLive {
		liveRuntimes.Add(1)
	}
	set := &mappingSet{
		hooks:   hooks,
		counted: countLive,
	}
	owner := &mappingOwner{set: set}
	owner.cleanup = runtime.AddCleanup(owner, func(ms *mappingSet) {
		ms.releaseAll()
	}, set)
	return owner
}

func (o *mappingOwner) close() {
	if o == nil {
		return
	}
	o.cleanup.Stop()
	o.set.releaseAll()
	runtime.KeepAlive(o)
}

// mappingDirEntry is a sorted address-range entry for 32-bit debug validation
// and unmapping (H-23, H-28).
type mappingDirEntry struct {
	base  uintptr
	slice []byte
}

// mappingDir stores noncontiguous OS mappings sorted by base address.
type mappingDir struct {
	entries []mappingDirEntry
}

func (d *mappingDir) insert(mem []byte) {
	if len(mem) == 0 {
		return
	}
	base := sliceBase(mem)
	i := sort.Search(len(d.entries), func(i int) bool {
		return d.entries[i].base >= base
	})
	d.entries = append(d.entries, mappingDirEntry{})
	copy(d.entries[i+1:], d.entries[i:])
	d.entries[i] = mappingDirEntry{base: base, slice: mem}
}

func (d *mappingDir) remove(base uintptr) {
	i := sort.Search(len(d.entries), func(i int) bool {
		return d.entries[i].base >= base
	})
	if i < len(d.entries) && d.entries[i].base == base {
		copy(d.entries[i:], d.entries[i+1:])
		d.entries[len(d.entries)-1] = mappingDirEntry{}
		d.entries = d.entries[:len(d.entries)-1]
	}
}

// ValidateAndSlice validates [addr, addr+extent) in overflow-safe uint64
// arithmetic (H-23, H-28). It rejects Ref(0), addresses below base before
// subtraction, wraparound sums, and out-of-range offsets. For extent == 0,
// it requires off <= len(slice) and returns an empty slice without forming
// &slice[len(slice)].
func (d *mappingDir) ValidateAndSlice(addr uintptr, extent uint64) ([]byte, bool) {
	if addr == 0 {
		return nil, false
	}
	// Find the last entry with base <= addr.
	i := sort.Search(len(d.entries), func(i int) bool {
		return d.entries[i].base > addr
	})
	if i == 0 {
		return nil, false
	}
	e := d.entries[i-1]
	if addr < e.base {
		return nil, false
	}
	off := uint64(addr) - uint64(e.base)
	n := uint64(len(e.slice))
	if extent == 0 {
		if off > n {
			return nil, false
		}
		return e.slice[:0], true
	}
	if off >= n || extent > n-off {
		return nil, false
	}
	start := int(off)
	end := start + int(extent)
	return e.slice[start:end], true
}

// cageSpan is a free virtual range inside the 64-bit cage's LOS region.
type cageSpan struct {
	off  uint64
	size uint64
}

// cageChunk tracks one 2 MiB chunk of 64 Immix blocks.
type cageChunk struct {
	off       uint64 // offset in 64-bit cage (0 on 32-bit)
	base      uintptr
	mem       []byte // 2 MiB aligned usable view
	raw       []byte // full OS mapping on 32-bit (for osRelease)
	committed bool
	usedBlks  int          // number of blocks currently allocated/live in this chunk
	blocks    []*blockMeta // 64 Immix blocks belonging to this chunk
}

// cage manages virtual address space and OS chunks/spans for one Heap.
type cage struct {
	owner *mappingOwner
	hooks *ReserveHooks

	// 64-bit cage state.
	raw          []byte
	mem          []byte // aligned [0 : reservedSize]
	basePtr      unsafe.Pointer
	baseAddr     uintptr
	reservedSize uint64
	chunkNext    uint64       // next uncommitted chunk offset (grows up from HeapStartOffset)
	losFloor     uint64       // lowest LOS offset (grows down from reservedSize)
	freeLOSSpans []cageSpan   // coalesced decommitted LOS spans in [losFloor, reservedSize)
	warmLOSSpans []cageSpan   // committed LOS spans cached across minor cycles (64-bit, MemoryLimit==0)
	warmLOSBytes uint64       // total bytes currently held in warmLOSSpans
	chunks       []*cageChunk // all created chunks (64-bit and 32-bit)
	freeChunks   []*cageChunk // committed spare chunks ready for reuse
	decommChunks []*cageChunk // decommitted chunks (64-bit only) available to recommit

	// 32-bit single-base state (H-23, H-53) and mapping directory (H-28).
	firstChunkPtr  unsafe.Pointer
	firstChunkAddr uintptr
	dir            mappingDir

	// Accounting.
	committedBytes uint64
	maxBytes32     uint64 // soft cap on 32-bit when MemoryLimit is set
}

func targetCageSize(memoryLimit uint64, hooks *ReserveHooks) uint64 {
	if is64Bit == 0 {
		return 0
	}
	if hooks != nil && hooks.MaxCageBytes > 0 {
		return alignUp64(hooks.MaxCageBytes, ChunkSize)
	}
	maxCage := MaxCageBytes
	if raceMaxCageBytes > 0 && raceMaxCageBytes < maxCage {
		maxCage = raceMaxCageBytes
	}
	if memoryLimit > 0 {
		want := memoryLimit * 2
		if want < memoryLimit { // overflow guard
			want = maxCage
		}
		if want < LimitMinCage {
			want = LimitMinCage
		}
		if want > maxCage {
			want = maxCage
		}
		return alignUp64(want, ChunkSize)
	}
	n := hooks.liveCount()
	if n > DefaultMaxLive {
		per := Shared47BitPool / uint64(n)
		per = alignDown64(per, ChunkSize)
		if per > maxCage {
			per = maxCage
		}
		if per < MinCageBytes {
			per = MinCageBytes
		}
		return per
	}
	return maxCage
}

func newCage(memoryLimit uint64, hooks *ReserveHooks) (*cage, error) {
	owner := newMappingOwner(hooks, hooks == nil || hooks.LiveRuntimeCount == nil)
	c := &cage{
		owner: owner,
		hooks: hooks,
	}
	if is64Bit == 0 {
		if hooks != nil && hooks.MaxCageBytes > 0 {
			c.maxBytes32 = hooks.MaxCageBytes
		} else if memoryLimit > 0 {
			cap32 := memoryLimit * 2
			if cap32 < LimitMinCage {
				cap32 = LimitMinCage
			}
			c.maxBytes32 = cap32
		}
		// Map a 1-page anchor kept until close() so firstChunkPtr stays valid
		// even when every 2 MiB chunk and LOS span is released back to the OS.
		anchorSz := osPageSize
		if anchorSz < 4096 {
			anchorSz = 4096
		}
		anchor, err := hooks.mapChunk(anchorSz)
		if err != nil {
			owner.close()
			return nil, err
		}
		anchorBase := sliceBase(anchor)
		c.firstChunkPtr = unsafe.Pointer(unsafe.SliceData(anchor))
		c.firstChunkAddr = anchorBase
		owner.set.add(mappingEntry{base: anchorBase, raw: anchor, view: anchor})
		if err := initImmortal32(); err != nil {
			owner.close()
			return nil, err
		}
		c.dir.insert(immortalState.mem32)
		return c, nil
	}

	want := targetCageSize(memoryLimit, hooks)
	minCage := MinCageBytes
	if hooks != nil && hooks.MaxCageBytes > 0 && want < minCage {
		minCage = want
	}
	var (
		raw     []byte
		resSize uint64
		lastErr error
	)
	for sz := want; sz >= minCage; {
		r, err := hooks.reserve(sz + osReserveAlign)
		if err == nil {
			raw = r
			resSize = sz
			break
		}
		lastErr = err
		if sz == minCage {
			break
		}
		next := alignDown64(sz/2, ChunkSize)
		if next < minCage {
			next = minCage
		}
		sz = next
	}
	if raw == nil {
		owner.close()
		if lastErr == nil {
			lastErr = ErrMemoryLimit
		}
		return nil, lastErr
	}

	rawBase := sliceBase(raw)
	alignedBase := uintptr(alignUp64(uint64(rawBase), osReserveAlign))
	pad := uint64(alignedBase - rawBase)
	view := raw[pad : pad+resSize]

	c.raw = raw
	c.mem = view
	c.baseAddr = alignedBase
	c.basePtr = unsafe.Pointer(unsafe.SliceData(view))
	c.reservedSize = resSize
	c.chunkNext = HeapStartOffset
	c.losFloor = resSize

	owner.set.add(mappingEntry{
		base: rawBase,
		raw:  raw,
		view: view,
	})
	if err := c.installImmortal64(); err != nil {
		owner.close()
		return nil, err
	}
	return c, nil
}

func (c *cage) close() {
	if c == nil {
		return
	}
	// Clear directory entries before unmapping (H-23).
	c.dir.entries = nil
	c.owner.close()
}

// ptrAt returns an unsafe.Pointer to offset/address ref inside the cage or
// 32-bit chunks. On 32-bit, uses single-base unsafe.Add from the first chunk
// (H-53; docs/engine-heap-design.md "How Go code reaches the heap").
//
//go:nosplit
func (c *cage) ptrAt(ref Ref) unsafe.Pointer {
	if is64Bit == 1 {
		return unsafe.Add(c.basePtr, uintptr(ref)<<refShift)
	}
	// 32-bit: ref is the raw address. Computing a signed 32-bit delta from
	// firstChunkAddr reaches chunks both above and below the first chunk with
	// one addition and passes checkptr=2 because the result lies outside Go's
	// heap, stacks and data.
	delta := int(int32(uintptr(ref) - c.firstChunkAddr))
	return unsafe.Add(c.firstChunkPtr, delta)
}

// addrOf converts a Ref to its raw uintptr address.
func (c *cage) addrOf(ref Ref) uintptr {
	if is64Bit == 1 {
		return c.baseAddr + (uintptr(ref) << refShift)
	}
	return uintptr(ref)
}

// refOf converts a raw uintptr address inside the cage/chunks back to a Ref.
func (c *cage) refOf(addr uintptr) Ref {
	if is64Bit == 1 {
		return Ref((addr - c.baseAddr) >> refShift)
	}
	return Ref(addr)
}

// acquireChunk obtains a committed 2 MiB chunk of 64 32-KiB blocks.
func (c *cage) acquireChunk() (*cageChunk, error) {
	if n := len(c.freeChunks); n > 0 {
		ch := c.freeChunks[n-1]
		c.freeChunks[n-1] = nil
		c.freeChunks = c.freeChunks[:n-1]
		return ch, nil
	}
	if is64Bit == 1 {
		if n := len(c.decommChunks); n > 0 {
			ch := c.decommChunks[n-1]
			c.decommChunks[n-1] = nil
			c.decommChunks = c.decommChunks[:n-1]
			if err := c.hooks.commit(ch.mem); err != nil {
				c.decommChunks = append(c.decommChunks, ch)
				return nil, err
			}
			ch.committed = true
			c.committedBytes += ChunkSize
			return ch, nil
		}
		if c.chunkNext+ChunkSize > c.losFloor {
			return nil, ErrMemoryLimit
		}
		off := c.chunkNext
		mem := c.mem[off : off+ChunkSize]
		if err := c.hooks.commit(mem); err != nil {
			return nil, err
		}
		c.chunkNext += ChunkSize
		ch := &cageChunk{
			off:       off,
			base:      sliceBase(mem),
			mem:       mem,
			committed: true,
		}
		c.chunks = append(c.chunks, ch)
		c.committedBytes += ChunkSize
		return ch, nil
	}

	// 32-bit: map a new chunk aligned to BlockSize (32 KiB) by mapping
	// ChunkSize + BlockSize and slicing the aligned 2 MiB window.
	if c.maxBytes32 > 0 && c.committedBytes+ChunkSize > c.maxBytes32 {
		return nil, ErrMemoryLimit
	}
	raw, err := c.hooks.mapChunk(ChunkSize + BlockSize)
	if err != nil {
		return nil, err
	}
	rawBase := sliceBase(raw)
	alignedBase := uintptr(alignUp64(uint64(rawBase), BlockSize))
	pad := uint64(alignedBase - rawBase)
	view := raw[pad : pad+ChunkSize]
	if c.firstChunkPtr == nil {
		c.firstChunkPtr = unsafe.Pointer(unsafe.SliceData(view))
		c.firstChunkAddr = alignedBase
	}
	c.owner.set.add(mappingEntry{base: rawBase, raw: raw, view: view})
	c.dir.insert(view)
	ch := &cageChunk{
		base:      alignedBase,
		mem:       view,
		raw:       raw,
		committed: true,
	}
	c.chunks = append(c.chunks, ch)
	c.committedBytes += ChunkSize
	return ch, nil
}

// decommitChunk releases an empty chunk's physical pages back to the OS.
// Returns true if the chunk is no longer committed.
func (c *cage) decommitChunk(ch *cageChunk) bool {
	if !ch.committed || ch.usedBlks != 0 {
		return false
	}
	if is64Bit == 1 {
		if err := c.hooks.decommit(ch.mem); err == nil {
			ch.committed = false
			c.committedBytes -= ChunkSize
			c.decommChunks = append(c.decommChunks, ch)
			return true
		}
		c.freeChunks = append(c.freeChunks, ch)
		return false
	}
	// 32-bit: unmap idle chunk completely (firstChunkPtr is anchored separately).
	c.dir.remove(ch.base)
	rawBase := sliceBase(ch.raw)
	if e, ok := c.owner.set.remove(rawBase); ok {
		_ = c.hooks.release(e.raw)
	}
	ch.committed = false
	ch.blocks = nil
	c.committedBytes -= ChunkSize
	// Remove ch from c.chunks so unmapped descriptors do not accumulate.
	for i, existing := range c.chunks {
		if existing == ch {
			last := len(c.chunks) - 1
			c.chunks[i] = c.chunks[last]
			c.chunks[last] = nil
			c.chunks = c.chunks[:last]
			break
		}
	}
	return true
}

// validateRange checks whether [ref, ref+extent) lies within mapped heap storage
// (including the read-only immortal pages and reserved value stacks).
func (c *cage) validateRange(ref Ref, extent uint64) bool {
	if ref == RefNull {
		return false
	}
	if is64Bit == 1 {
		off := uint64(ref) << refShift
		if off >= ImmortalOffset && off < ImmortalOffset+immortalState.commitSize {
			return extent <= (ImmortalOffset+immortalState.commitSize)-off
		}
		if off < HeapStartOffset || off >= c.reservedSize {
			return false
		}
		return extent <= c.reservedSize-off
	}
	_, ok := c.dir.ValidateAndSlice(uintptr(ref), extent)
	return ok
}

// reserveStackRegion reserves a non-swept virtual region for a ValueStack or
// ArgStack. On 64-bit it carves from the top of the cage so stack slots have
// standard 32-bit Refs (enabling open Cells). On 32-bit it reserves a dedicated
// OS mapping tracked in owner and mappingDir.
func (c *cage) reserveStackRegion(maxBytes uint64) (Ref, []byte, error) {
	page := osPageSize
	if page < 4096 {
		page = 4096
	}
	spanSize := alignUp64(maxBytes, page)
	if spanSize == 0 {
		spanSize = page
	}
	if is64Bit == 1 {
		if spanSize > c.losFloor || c.losFloor-spanSize < c.chunkNext {
			return RefNull, nil, ErrMemoryLimit
		}
		off := c.losFloor - spanSize
		c.losFloor = off
		mem := c.mem[off : off+spanSize]
		return Ref(off >> refShift), mem, nil
	}

	raw, err := c.hooks.reserve(spanSize)
	if err != nil {
		return RefNull, nil, err
	}
	base := sliceBase(raw)
	c.owner.set.add(mappingEntry{base: base, raw: raw, view: raw})
	c.dir.insert(raw)
	return Ref(base), raw, nil
}

// commitStackPages commits [oldBytes, newBytes) of a reserved stack region.
func (c *cage) commitStackPages(mem []byte, oldBytes, newBytes uint64) error {
	if newBytes <= oldBytes {
		return nil
	}
	if err := c.hooks.commit(mem[oldBytes:newBytes]); err != nil {
		return err
	}
	c.committedBytes += newBytes - oldBytes
	return nil
}

// allocLOSSpan allocates a page-aligned span for a large object (> 8,192 bytes).
// On 64-bit, spans live inside the compressed cage (H-29) so LOS objects use
// standard 32-bit Refs. On 32-bit, each LOS object is its own OS mapping.
func (c *cage) allocLOSSpan(size uint64) (Ref, []byte, []byte, error) {
	page := osPageSize
	if page < 4096 {
		page = 4096
	}
	spanSize := alignUp64(size, page)
	if is64Bit == 1 {
		// Try warm committed LOS spans first (zero mprotect/page-fault cost).
		for i, sp := range c.warmLOSSpans {
			if sp.size >= spanSize {
				off := sp.off
				mem := c.mem[off : off+spanSize]
				if sp.size == spanSize {
					copy(c.warmLOSSpans[i:], c.warmLOSSpans[i+1:])
					c.warmLOSSpans = c.warmLOSSpans[:len(c.warmLOSSpans)-1]
				} else {
					c.warmLOSSpans[i].off += spanSize
					c.warmLOSSpans[i].size -= spanSize
				}
				c.warmLOSBytes -= spanSize
				clear(mem)
				return Ref(off >> refShift), mem, nil, nil
			}
		}
		// Try free list first (first-fit).
		for i, sp := range c.freeLOSSpans {
			if sp.size >= spanSize {
				off := sp.off
				mem := c.mem[off : off+spanSize]
				if err := c.hooks.commit(mem); err != nil {
					return 0, nil, nil, err
				}
				if sp.size == spanSize {
					copy(c.freeLOSSpans[i:], c.freeLOSSpans[i+1:])
					c.freeLOSSpans = c.freeLOSSpans[:len(c.freeLOSSpans)-1]
				} else {
					c.freeLOSSpans[i].off += spanSize
					c.freeLOSSpans[i].size -= spanSize
				}
				c.committedBytes += spanSize
				return Ref(off >> refShift), mem, nil, nil
			}
		}
		if spanSize > c.losFloor || c.losFloor-spanSize < c.chunkNext {
			return 0, nil, nil, ErrMemoryLimit
		}
		off := c.losFloor - spanSize
		mem := c.mem[off : off+spanSize]
		if err := c.hooks.commit(mem); err != nil {
			return 0, nil, nil, err
		}
		c.losFloor = off
		c.committedBytes += spanSize
		return Ref(off >> refShift), mem, nil, nil
	}

	// 32-bit: map dedicated OS span.
	if c.maxBytes32 > 0 && c.committedBytes+spanSize > c.maxBytes32 {
		return 0, nil, nil, ErrMemoryLimit
	}
	raw, err := c.hooks.mapChunk(spanSize)
	if err != nil {
		return 0, nil, nil, err
	}
	base := sliceBase(raw)
	if c.firstChunkPtr == nil {
		c.firstChunkPtr = unsafe.Pointer(unsafe.SliceData(raw))
		c.firstChunkAddr = base
	}
	c.owner.set.add(mappingEntry{base: base, raw: raw, view: raw, isLOS: true})
	c.dir.insert(raw)
	c.committedBytes += spanSize
	return Ref(base), raw, raw, nil
}

// freeLOSSpan returns a large-object span's pages to the OS and recycles its VA.
// When keepWarm is true (64-bit minor GC without an explicit MemoryLimit) and
// the warm budget allows, the span stays committed in warmLOSSpans to avoid
// mprotect/madvise + page-fault thrashing on workloads that allocate short-lived
// large strings or arrays (e.g. coffeescript).
func (c *cage) freeLOSSpan(ref Ref, mem, raw []byte, keepWarm bool) {
	spanSize := uint64(len(mem))
	if spanSize == 0 {
		return
	}
	if is64Bit == 1 {
		const maxWarmLOSBytes = 16 << 20
		if keepWarm && c.warmLOSBytes+spanSize <= maxWarmLOSBytes {
			off := uint64(ref) << refShift
			i := sort.Search(len(c.warmLOSSpans), func(i int) bool {
				return c.warmLOSSpans[i].off >= off
			})
			c.warmLOSSpans = append(c.warmLOSSpans, cageSpan{})
			copy(c.warmLOSSpans[i+1:], c.warmLOSSpans[i:])
			c.warmLOSSpans[i] = cageSpan{off: off, size: spanSize}
			if i+1 < len(c.warmLOSSpans) && c.warmLOSSpans[i].off+c.warmLOSSpans[i].size == c.warmLOSSpans[i+1].off {
				c.warmLOSSpans[i].size += c.warmLOSSpans[i+1].size
				copy(c.warmLOSSpans[i+1:], c.warmLOSSpans[i+2:])
				c.warmLOSSpans = c.warmLOSSpans[:len(c.warmLOSSpans)-1]
			}
			if i > 0 && c.warmLOSSpans[i-1].off+c.warmLOSSpans[i-1].size == c.warmLOSSpans[i].off {
				c.warmLOSSpans[i-1].size += c.warmLOSSpans[i].size
				copy(c.warmLOSSpans[i:], c.warmLOSSpans[i+1:])
				c.warmLOSSpans = c.warmLOSSpans[:len(c.warmLOSSpans)-1]
			}
			c.warmLOSBytes += spanSize
			return
		}
		_ = c.hooks.decommit(mem)
		c.committedBytes -= spanSize
		c.insertFreeLOSSpan(uint64(ref)<<refShift, spanSize)
		return
	}

	// 32-bit: remove from mappingDir before unmapping (H-23).
	base := sliceBase(raw)
	c.dir.remove(base)
	if e, ok := c.owner.set.remove(base); ok {
		_ = c.hooks.release(e.raw)
	}
	c.committedBytes -= spanSize
}

func (c *cage) insertFreeLOSSpan(off, spanSize uint64) {
	// Insert into sorted freeLOSSpans and coalesce adjacent spans.
	i := sort.Search(len(c.freeLOSSpans), func(i int) bool {
		return c.freeLOSSpans[i].off >= off
	})
	c.freeLOSSpans = append(c.freeLOSSpans, cageSpan{})
	copy(c.freeLOSSpans[i+1:], c.freeLOSSpans[i:])
	c.freeLOSSpans[i] = cageSpan{off: off, size: spanSize}
	// Coalesce with next.
	if i+1 < len(c.freeLOSSpans) && c.freeLOSSpans[i].off+c.freeLOSSpans[i].size == c.freeLOSSpans[i+1].off {
		c.freeLOSSpans[i].size += c.freeLOSSpans[i+1].size
		copy(c.freeLOSSpans[i+1:], c.freeLOSSpans[i+2:])
		c.freeLOSSpans = c.freeLOSSpans[:len(c.freeLOSSpans)-1]
	}
	// Coalesce with prev.
	if i > 0 && c.freeLOSSpans[i-1].off+c.freeLOSSpans[i-1].size == c.freeLOSSpans[i].off {
		c.freeLOSSpans[i-1].size += c.freeLOSSpans[i].size
		copy(c.freeLOSSpans[i:], c.freeLOSSpans[i+1:])
		c.freeLOSSpans = c.freeLOSSpans[:len(c.freeLOSSpans)-1]
	}
	// Raise losFloor if the lowest free span abuts it.
	if len(c.freeLOSSpans) > 0 && c.freeLOSSpans[0].off == c.losFloor {
		c.losFloor += c.freeLOSSpans[0].size
		copy(c.freeLOSSpans, c.freeLOSSpans[1:])
		c.freeLOSSpans = c.freeLOSSpans[:len(c.freeLOSSpans)-1]
	}
}

// flushWarmLOSSpans decommits all cached warm LOS spans back to the OS.
func (c *cage) flushWarmLOSSpans() {
	if len(c.warmLOSSpans) == 0 {
		return
	}
	for _, sp := range c.warmLOSSpans {
		_ = c.hooks.decommit(c.mem[sp.off : sp.off+sp.size])
		c.committedBytes -= sp.size
		c.insertFreeLOSSpan(sp.off, sp.size)
	}
	c.warmLOSSpans = c.warmLOSSpans[:0]
	c.warmLOSBytes = 0
}

func sliceBase(b []byte) uintptr {
	if len(b) == 0 {
		return 0
	}
	return uintptr(unsafe.Pointer(unsafe.SliceData(b)))
}

func alignUp64(v, align uint64) uint64 {
	return (v + align - 1) &^ (align - 1)
}

func alignDown64(v, align uint64) uint64 {
	return v &^ (align - 1)
}
