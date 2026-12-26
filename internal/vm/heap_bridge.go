package vm

import (
	"math/bits"
	"os"
	"sync/atomic"
	"unsafe"
	"weak"

	"github.com/go-quickjs/go-quickjs/internal/bignum"
	"github.com/go-quickjs/go-quickjs/internal/heap"
)

var (
	nextRuntimeID    atomic.Uint64
	envGCStress      = os.Getenv("QJS_GC_STRESS") == "1"
	envGCVerifyMinor = os.Getenv("QJS_GC_VERIFY_MINOR") == "1"
	envHeapVerify    = os.Getenv("QJS_HEAP_VERIFY") == "1"
	envHeapPoison    = os.Getenv("QJS_HEAP_POISON") == "1"
)

// InitErr returns any fatal initialization error (such as cage reservation
// failure) encountered when creating r.
func (r *Runtime) InitErr() error {
	if r == nil {
		return nil
	}
	return r.initErr
}

// initHeap attaches a StickyImmix engine heap and ValueStack to the runtime
// (Stage 10B). On any failure, partial mappings are immediately released and
// the error is returned to be recorded as r.initErr.
func (r *Runtime) initHeap(memLimit int64, stackSize int, hooks *heap.ReserveHooks) error {
	r.runtimeID = nextRuntimeID.Add(1)
	cfg := heap.Config{
		Stress:      envGCStress,
		Poison:      envHeapPoison,
		VerifyMinor: envGCVerifyMinor,
		VerifyHeap:  envHeapVerify,
		Hooks:       hooks,
	}
	h, err := heap.New(cfg)
	if err != nil {
		r.heapClosed = true
		return err
	}
	if stackSize <= 0 {
		stackSize = 1024
	}
	st, err := h.NewValueStack(uint32(stackSize + 1))
	if err != nil {
		h.Close()
		r.heapClosed = true
		return err
	}
	if err := st.Ensure(uint32(stackSize)); err != nil {
		h.Close()
		r.heapClosed = true
		return err
	}
	r.heap = h
	r.armGoGCCanary()
	h.TraceRoots = r.traceHeapRoots
	h.OnMajorStart = r.atoms.beginMark
	h.OnVisitAtom = r.atoms.visitAtom
	h.RegisterWeakSweeper(r.sweepWeakCollections)
	st.SyncTop = func() (uint32, uint32) {
		return uint32(r.stackTop), uint32(r.stackHigh)
	}
	st.OnSweep = func(newHigh uint32) {
		if int(newHigh) < r.stackHigh {
			r.stackHigh = int(newHigh)
			if jitStackHighLowered != nil {
				jitStackHighLowered(r)
			}
		} else {
			r.stackHigh = int(newHigh)
		}
	}
	st.MaxWindowEnd = r.maxStackWindowEnd
	r.heapStack = st
	r.stack = unsafe.Slice((*Value)(st.BasePtr()), stackSize)
	return nil
}

func (r *Runtime) armGoGCCanary() {
	// Allocate 32 bytes (> Go's 16-byte maxTinySize) so the canary never shares
	// a tiny allocator block with an unrelated long-lived noscan object.
	canary := new([4]uint64)
	r.goGCCanary = weak.Make(canary)
}

// PollGoGC runs a major engine-heap collection if Go's collector has run since
// the last poll (reclaiming dropped HostRoots, Realms, WeakRefs, host-owned
// iterators, and FinalizationRegistry entries), and drains any deferred
// safepoint collection (such as a Runtime.GC call made inside a NoGC section).
// Safe to call at any turn boundary with noGC == 0.
func (r *Runtime) PollGoGC() {
	if r == nil || r.heap == nil || r.heapClosed || r.heap.NoGC() != 0 {
		return
	}
	if r.goGCCanary.Value() == nil {
		r.armGoGCCanary()
		r.heap.SweepDroppedHostRoots()
		r.heap.CollectMajor()
		return
	}
	r.heap.Safepoint()
}

// GC runs an immediate major collection on the runtime's engine heap,
// sweeping any dropped HostRoots first. If called inside a non-collecting
// (NoGC) section (such as a Go host callback invoked from JS), it schedules
// a major collection at the next safepoint instead. It is a no-op if the
// runtime is nil or closed.
func (r *Runtime) GC() {
	if r == nil || r.heap == nil || r.heapClosed {
		return
	}
	if r.heap.NoGC() != 0 {
		r.heap.RequestMajorGC()
		return
	}
	r.heap.SweepDroppedHostRoots()
	r.heap.CollectMajor()
}

// safepointGC runs an engine-heap collection if due. Must ONLY be called at
// audited safepoints where every live JS value is on r.stack[0:r.stackTop],
// an active frame, or a HandleScope.
func (r *Runtime) safepointGC() {
	if r == nil || r.heap == nil || r.heapClosed || r.heap.NoGC() != 0 {
		return
	}
	r.heap.Safepoint()
}

// NewRealmRoot allocates a HostRoot pinning re's RecordRealm while the host
// holds *quickjs.Realm.
func (r *Runtime) NewRealmRoot(re *Realm) *heap.RootCell {
	if r == nil || r.heap == nil || r.heapClosed || re == nil || re.recordID == 0 {
		return nil
	}
	return r.heap.NewHostRoot(heap.RecordValue(heap.RecordRealm, re.recordID))
}

// maxStackWindowEnd returns the highest live register window end across active
// frames for ValueStack S1 high-water tracking.
func (r *Runtime) maxStackWindowEnd() uint32 {
	top := r.stackTop
	for i := 0; i < r.frameDepth; i++ {
		if i/frameBlockSize >= len(r.frames) {
			break
		}
		f := r.frameAt(i)
		if f != nil && f.base+len(f.locals) > top {
			top = f.base + len(f.locals)
		}
	}
	return uint32(top)
}

// closeHeap idempotently closes and unmaps the runtime's engine heap.
// It is called from ReleaseClosed once no frames, host calls, or entries
// remain active on the runtime. Before unmapping, every live RootCell
// snapshots its post-close equality and conversion data unless the heap is
// broken (TestHeapClosePrimitiveEquality, TestHeapBrokenHeapClose).
func (r *Runtime) closeHeap() {
	if r == nil || r.heapClosed {
		return
	}
	if r.heap != nil && !r.heap.Broken() {
		r.heap.SnapshotHostRoots(r.snapshotHostRoot)
	}
	r.heapClosed = true
	r.stack = nil
	r.heapStack = nil
	if r.heap != nil {
		r.heap.Close()
		r.heapUnmapCount++
	}
}

// snapshotHostRoot records post-close identity or value data onto cell before
// the cage is unmapped.
func (r *Runtime) snapshotHostRoot(cell *heap.RootCell, val heap.Value) {
	switch {
	case val.IsHeapBigInt():
		neg, src := r.heap.HeapBigIntParts(val.Ref())
		words := make([]uint64, len(src))
		copy(words, src)
		cell.SetClosedBigInt(neg, words)
	case val.IsString():
		cell.SetClosedString(r.heap.CopyGo(val.Ref()))
	case val.IsSymbol():
		cell.SetClosedIdentity(heap.ClosedKindSymbol, r.runtimeID, val.Ref())
	case val.IsObject():
		kind := heap.ClosedKindObject
		if r.objIsCallable(Object(val.Ref())) {
			kind = heap.ClosedKindFunction
		} else if r.objIsArray(Object(val.Ref())) {
			kind = heap.ClosedKindArray
		}
		cell.SetClosedIdentity(kind, r.runtimeID, val.Ref())
	}
}

// NewHostRoot allocates a host-root cell in r's engine heap for v.
func (r *Runtime) NewHostRoot(v Value) *heap.RootCell {
	if r == nil || r.heap == nil || r.heapClosed {
		return nil
	}
	return r.heap.NewHostRoot(v.HeapValue())
}

// ReleaseHostRoot frees cell's host-root slot idempotently.
func (r *Runtime) ReleaseHostRoot(cell *heap.RootCell) {
	if r == nil || r.heap == nil || cell == nil {
		return
	}
	r.heap.ReleaseHostRoot(cell)
}

// HeapBigIntParts returns the sign and 64-bit limbs of a HeapBigInt Value
// owned by r (returns nil if r is closed or v is not a HeapBigInt).
func (r *Runtime) HeapBigIntParts(v Value) (neg bool, words []uint64, ok bool) {
	if r == nil || r.heap == nil || r.heapClosed || !v.isHeapBig() {
		return false, nil, false
	}
	neg, words = r.heap.HeapBigIntParts(heap.Ref(v.heapBigInt()))
	return neg, words, true
}

func uintsFromUint64(words []uint64) []uint {
	if bits.UintSize == 64 {
		ws := make([]uint, len(words))
		for i, w := range words {
			ws[i] = uint(w)
		}
		return ws
	}
	ws := make([]uint, 0, len(words)*2)
	for _, w := range words {
		ws = append(ws, uint(uint32(w)), uint(uint32(w>>32)))
	}
	for len(ws) > 0 && ws[len(ws)-1] == 0 {
		ws = ws[:len(ws)-1]
	}
	return ws
}

// FormatBigIntParts formats a BigInt given by sign and 64-bit little-endian
// limbs in base 10.
func FormatBigIntParts(neg bool, words []uint64) string {
	if len(words) == 0 {
		return "0"
	}
	return string(bignum.Append(nil, neg, uintsFromUint64(words), 10))
}

// BigIntFloatFromParts converts a BigInt given by sign and 64-bit little-endian
// limbs to float64 with IEEE-754 round-to-nearest-even.
func BigIntFloatFromParts(neg bool, words []uint64) float64 {
	if len(words) == 0 {
		return 0
	}
	f := bignum.Float64(uintsFromUint64(words))
	if neg {
		return -f
	}
	return f
}

// EqualBigIntParts reports whether two BigInts given by sign and 64-bit
// little-endian limbs represent the same integer.
func EqualBigIntParts(negA bool, wordsA []uint64, negB bool, wordsB []uint64) bool {
	if len(wordsA) == 0 && len(wordsB) == 0 {
		return true
	}
	if negA != negB || len(wordsA) != len(wordsB) {
		return false
	}
	for i := range wordsA {
		if wordsA[i] != wordsB[i] {
			return false
		}
	}
	return true
}

// Heap returns the runtime's engine heap.
func (r *Runtime) Heap() *heap.Heap {
	if r == nil {
		return nil
	}
	return r.heap
}

// HeapClosed reports whether the runtime's engine heap has been unmapped.
func (r *Runtime) HeapClosed() bool {
	if r == nil {
		return true
	}
	return r.heapClosed || (r.heap != nil && r.heap.Closed())
}

// HeapUnmapCount returns how many times the runtime's engine heap was unmapped
// (expected to be 0 while open and 1 after close, even if Close is called twice).
func (r *Runtime) HeapUnmapCount() int {
	if r == nil {
		return 0
	}
	return r.heapUnmapCount
}

// RuntimeID returns this runtime's unique non-zero identifier.
func (r *Runtime) RuntimeID() uint64 {
	if r == nil {
		return 0
	}
	return r.runtimeID
}

// HeapStats returns the current engine heap memory statistics.
func (r *Runtime) HeapStats() heap.MemoryStats {
	if r == nil || r.heap == nil {
		return heap.MemoryStats{}
	}
	return r.heap.MemoryStats()
}

// NewString constructs a JavaScript string owned by r.
func (r *Runtime) NewString(s string) String { return r.newString(s) }

// StrCopyGo returns a Go-heap-owned copy of s's canonical WTF-8 text.
func (r *Runtime) StrCopyGo(s String) string { return r.strCopyGo(s) }

// StrLen returns the UTF-16 code-unit length of s.
func (r *Runtime) StrLen(s String) int { return r.strLen(s) }

// StrConcat concatenates two strings in r.
func (r *Runtime) StrConcat(a, b String) String { return r.strConcat(a, b) }

// StrEquals reports whether two strings in r have identical code units.
func (r *Runtime) StrEquals(a, b String) bool { return r.strEquals(a, b) }

// StrCompare compares two strings in UTF-16 code-unit order.
func (r *Runtime) StrCompare(a, b String) int { return r.strCompare(a, b) }

// StrCharCodeAt returns the UTF-16 code unit of s at index i, or -1 if out of bounds.
func (r *Runtime) StrCharCodeAt(s String, i int) int { return r.strCharCodeAt(s, i) }

// StrCodePointAt returns the Unicode code point of s starting at UTF-16 index i.
func (r *Runtime) StrCodePointAt(s String, i int) rune { return r.strCodePointAt(s, i) }

// StrSubstring returns s[start:end] in UTF-16 code units.
func (r *Runtime) StrSubstring(s String, start, end int) String { return r.strSubstring(s, start, end) }

// StrFromUnits constructs a String in r from UTF-16 code units.
func (r *Runtime) StrFromUnits(u []uint16) String { return r.fromUnits(u) }

// StrCopyUnits16 returns a Go-heap-owned copy of s's UTF-16 code units.
func (r *Runtime) StrCopyUnits16(s String) []uint16 { return r.strCopyUnits16(s) }
