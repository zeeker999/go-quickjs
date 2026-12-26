package vm

import (
	"errors"
	"reflect"
	"runtime"
	"runtime/metrics"
	"unsafe"

	"github.com/go-quickjs/go-intl/date"

	"github.com/go-quickjs/go-quickjs/internal/allocsize"
	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/regexp"
)

// Memory limits.
//
// A Go program has one heap for all of its runtimes, and the collector cannot
// say which of them the memory it holds belongs to. So a runtime with a limit
// measures its own, as QuickJS's JS_ComputeMemoryUsage does: it walks what is
// reachable from its roots -- its realms, its stack and frames, its job queue
// -- and adds up what each object, string and buffer takes. The walk costs as
// much as the heap is large, so it is made when the process has allocated a
// quarter of the limit since the last one, which the interrupt check reads
// from the Go runtime: the cost is proportional to what the script allocates,
// as a collector's is. An allocation large enough to cross the limit at once
// -- a buffer, a repeated string -- is checked before it is made.
//
// The measurement is an estimate. What a Go closure captured is invisible to
// it, and so is anything a host holds; the sizes are the engine's own layout.
// It is not what the process uses, but it grows as the script's heap grows,
// which is what a limit has to stop.

// ErrMemoryLimit is a script having used more memory than its runtime's
// limit. Like a cancelled context, it stops the script: a try/catch that
// swallowed it would leave the memory held and the limit exceeded.
var ErrMemoryLimit = errors.New("out of memory: the runtime's memory limit was exceeded")

// memoryMeter measures a runtime's heap against its limit.
type memoryMeter struct {
	limit int64
	// baseline is what the runtime's built-ins take, measured when it was
	// made, which is not the script's to pay for.
	baseline int64
	// live is the script's heap at the last measurement, and what has been
	// reserved since.
	live int64
	// allocsAt is the process's allocations at the last measurement.
	allocsAt uint64
	// fruitless counts consecutive limit collections leaving < 1/32 free
	// (Rule 4 of "Values a host has dropped"). Reset when >= 1/32 is free.
	fruitless int
	sample    []metrics.Sample

	// seenObj / seenStr / seenBig track visited engine-heap refs during a walk so
	// each object, string, or BigInt is counted once.
	rt      *Runtime
	epoch   uint16
	total   int64
	objects []Object
	strings []String
	seenObj map[Object]struct{}
	seenStr map[String]struct{}
	seenBig map[BigInt]struct{}
	values  []reflect.Value
	seen    map[unsafe.Pointer]struct{}
	// visit is what a walk made for other than the measure asks of each
	// object, nil for none (ApartHeap).
	visit func(Object)
}

// setMemoryLimit gives the runtime a limit, measuring what its built-ins take
// so that the limit is on what the script adds.
func (r *Runtime) setMemoryLimit(limit int64) {
	if limit <= 0 {
		return
	}
	m := &memoryMeter{
		limit:  limit,
		sample: []metrics.Sample{{Name: "/gc/heap/allocs:bytes"}},
		seen:   map[unsafe.Pointer]struct{}{},
	}
	r.meter = m
	m.baseline = m.walk(r)
	m.allocsAt = m.allocated(r)
}

// allocated is how much the process (Go heap + engine heap) has allocated
// since it began.
func (m *memoryMeter) allocated(r *Runtime) uint64 {
	var goBytes uint64
	metrics.Read(m.sample)
	if m.sample[0].Value.Kind() == metrics.KindUint64 {
		goBytes = m.sample[0].Value.Uint64()
	}
	if r != nil && r.heap != nil && !r.heapClosed {
		goBytes += r.heap.TotalAllocatedBytes()
	}
	return goBytes
}

// checkMemory measures the heap once enough has been allocated since it was
// last measured.
func (r *Runtime) checkMemory() error {
	m := r.meter
	if int64(m.allocated(r)-m.allocsAt) < max(m.limit/4, 1<<20) {
		return nil
	}
	return r.measureMemory(0)
}

// measureMemory measures the heap, reporting ErrMemoryLimit if it and need
// more bytes would be over the limit. When the limit is approached and the host
// holds public Values (HostRoots), Rule 1 forces a Go GC, sweeps dropped host
// roots, and runs a major engine-heap collection before failing; Rule 4 stops
// after four consecutive fruitless collections leaving less than 1/32 free.
func (r *Runtime) measureMemory(need int64) error {
	m := r.meter
	m.allocsAt = m.allocated(r)
	if r.heap != nil && !r.heapClosed {
		r.heap.SweepDroppedHostRoots()
	}
	m.live = max(0, m.walk(r)-m.baseline)
	headroom := m.limit / 32
	if m.live+need > m.limit && r.heap != nil && !r.heapClosed {
		if r.heap.NoGC() == 0 {
			r.heap.CollectMajor()
			m.live = max(0, m.walk(r)-m.baseline)
		}
		freeBytes := max(int64(0), m.limit-m.live)
		if (freeBytes < headroom || m.live+need > m.limit) && r.heap.HostRootsLiveCount() > 0 {
			runtime.GC()
			r.heap.SweepDroppedHostRoots()
			if r.heap.NoGC() == 0 {
				r.heap.CollectMajor()
			}
			m.live = max(0, m.walk(r)-m.baseline)
			freeBytes = max(int64(0), m.limit-m.live)
		}
		if freeBytes < headroom {
			m.fruitless++
			if m.fruitless >= 4 {
				return r.stop(ErrMemoryLimit)
			}
		} else {
			m.fruitless = 0
		}
	} else if m.limit-m.live >= headroom {
		m.fruitless = 0
	}
	if m.live+need > m.limit {
		return r.stop(ErrMemoryLimit)
	}
	m.live += need
	return nil
}

// What is charged.
//
// The walk runs when the interrupt check finds enough allocated, once every
// thousand back edges or so, which is too seldom for an operation that
// writes out as much as its inputs hold: doubling a string or an array
// twenty times takes twenty turns of a loop. So what the engine itself makes
// at the script's bidding is charged as it is made, in three ways:
//
//   - An allocation whose size the script chose -- a buffer, a repeated
//     string, a join -- is reserved before it is made (reserveMemory), and
//     so are the elements of an array a built-in writes as many of as a
//     length the script gave says -- Array.from of an array-like, fill,
//     the change-by-copy methods (reserveElems).
//   - A builder, whose output can be far larger than the memory its inputs
//     hold -- a join or a template repeating one string, JSON of an array
//     holding one object many times -- reserves as it writes, in chunks,
//     everything it holds (heldMeter), since nothing the walk can reach
//     holds it yet; and an array a built-in fills from an iterator, whose
//     count it cannot know before, is charged as it grows (chargeElems).
//   - What a built-in returns is charged by its size once it is made
//     (chargeResult), and so is what a spread appends to an array
//     (chargeGrowth): an output no more than a few times its inputs cannot
//     run away in one call, only by repetition, which this stops.
//
// A charge that takes the estimate past the limit measures the heap, so
// that what the script has let go of is not held against it.

// builderChunk is how much a builder writes, and how large a result is,
// before it is charged: smaller ones are left to the walk.
const builderChunk = 64 << 10

// reserveMemory is called before allocating n bytes at once, the size of
// which the script chose: a buffer, a repeated string. One too large for
// what is left of the limit is refused before it is allocated, rather than
// noticed after.
func (r *Runtime) reserveMemory(n int) error {
	m := r.meter
	if m == nil || n <= 0 {
		return nil
	}
	if m.live+int64(n) <= m.limit {
		m.live += int64(n)
		return nil
	}
	// What was reserved may since have been let go of.
	return r.measureMemory(int64(n))
}

// reserveElems is reserveMemory for n elements of an array a built-in is
// about to write, n a count the script chose. Under a 16 MB limit,
// Array.from({length: 2e8}) had made its 3.2 GB of elements, and a
// 32-bit process run out of address space, before its result was charged.
// What they take is reckoned in 64 bits: a length runs to 2^53, past what
// an int holds on a 32-bit platform.
func (r *Runtime) reserveElems(n int64) error {
	m := r.meter
	if m == nil || n <= 0 {
		return nil
	}
	need := n * valueSize
	if m.live+need <= m.limit {
		m.live += need
		return nil
	}
	return r.measureMemory(need)
}

// elemsCharged is what chargeElems has charged of a result: its first n
// elements, as of the measurement of the heap numbered epoch.
type elemsCharged struct {
	n     int64
	epoch uint16
}

// chargeElems charges the elements a built-in has written to o, a result
// it is filling from an iterator, whose count it cannot know before: n
// written, c what was charged of them. Each builderChunk more is charged;
// a measurement made for it adds all n where the walk does not reach o,
// which only the built-in holds. A measurement made since, by the
// interrupt check, did not reach o either, and let go of what had been
// charged for it, which is charged again: forgotten so, Array.from of an
// array's keys had run to 5 million elements under a 16 MB limit.
func (r *Runtime) chargeElems(o Object, n int64, c *elemsCharged) error {
	m := r.meter
	if m == nil || (n-c.n)*valueSize < builderChunk {
		return nil
	}
	from := c.n
	if c.epoch != m.epoch && !m.reached(Obj(o)) {
		from = 0
	}
	err := r.chargeValue(Obj(o), (n-from)*valueSize, n*valueSize)
	c.n, c.epoch = n, m.epoch
	return err
}

// heldMeter is what a builder of the script's output keeps to charge what
// it writes: its runtime, and how much of what it holds it has reserved.
// A builder made without its runtime panics the first time it charges, so
// that one cannot be left out of the count unnoticed.
type heldMeter struct {
	r    *Runtime
	paid int
}

// charge is called as a builder writes, with n the bytes it holds. Each
// builderChunk more is reserved; a measurement made for it adds all n, which
// is in no value the walk can reach.
func (h *heldMeter) charge(n int) error {
	r := h.r
	if r == nil {
		panic("vm: a builder of script output made without its runtime")
	}
	m := r.meter
	if m == nil || n-h.paid < builderChunk {
		return nil
	}
	delta := n - h.paid
	h.paid = n
	if m.live+int64(delta) <= m.limit {
		m.live += int64(delta)
		return nil
	}
	return r.measureMemory(int64(n))
}

// chargeResult charges a string or an array a built-in returned, at its
// size, where that is at least builderChunk. One the script already held --
// the array sort returns, a string returned as it was -- is charged again,
// but a measurement finds it reachable and does not count it twice.
func (r *Runtime) chargeResult(v Value) error {
	var n int64
	switch {
	case v.IsString():
		s := v.String()
		if r.heap.StringKind(heap.Ref(s)) == heap.KindConsString {
			return nil
		}
		n = int64(r.strByteLen(s))
		if r.heap.CachedUnits16View(heap.Ref(s)) != nil {
			n += int64(r.strLen(s)) * 2
		}
	case v.IsObject():
		n = int64(cap(r.objElems(v.Object()))) * valueSize
	default:
		return nil
	}
	if n < builderChunk {
		return nil
	}
	return r.chargeValue(v, n, n)
}

// chargeGrowth charges n bytes an array has grown by in one step, as a
// spread appending another array's elements grows it.
func (r *Runtime) chargeGrowth(o Object, n int64) error {
	if n < builderChunk {
		return nil
	}
	return r.chargeValue(Obj(o), n, n)
}

// chargeValue adds n more bytes that v holds to the estimate, measuring the
// heap if that takes it over the limit. A v the walk reaches is counted by
// the walk; one it does not, a result not yet stored anywhere, is added to
// it at held, all that it holds.
func (r *Runtime) chargeValue(v Value, n, held int64) error {
	m := r.meter
	if m.live+n <= m.limit {
		m.live += n
		return nil
	}
	m.allocsAt = m.allocated(r)
	m.live = max(0, m.walk(r)-m.baseline)
	if !m.reached(v) {
		m.live += held
	}
	if m.live > m.limit {
		return r.stop(ErrMemoryLimit)
	}
	return nil
}

// reached reports whether the walk just made visited v's object or string.
func (m *memoryMeter) reached(v Value) bool {
	switch {
	case v.IsObject():
		_, ok := m.seenObj[v.Object()]
		return ok
	case v.IsString():
		_, ok := m.seenStr[v.String()]
		return ok
	}
	return false
}

// reserveBigInt reserves the bytes a BigInt result of up to bits bits takes,
// before it is computed: a product or a power of large operands is made in
// one step, which can take far longer than the script's limit allows and
// would only be noticed after. The size limit bounds bits, so the bytes fit
// an int.
func (r *Runtime) reserveBigInt(bits int64) error {
	if r.meter == nil || bits < 1<<16 {
		return nil
	}
	return r.reserveMemory(int(bits / 8))
}

// concat joins two strings as the + operator does. The join itself is a rope
// node, but writing the rope out costs its whole length -- and a string
// joined to itself, again and again, is a rope far longer than the memory it
// holds. So the shorter side is reserved: over a string doubled n times,
// what is reserved adds up to what writing it out will take.
func (r *Runtime) concat(a, b String) (String, error) {
	al, ab, af := r.heap.StringMeta(heap.Ref(a))
	bl, bb, bf := r.heap.StringMeta(heap.Ref(b))
	if int(al)+int(bl) > maxStringLength {
		return 0, r.throwStringLength()
	}
	if r.meter != nil {
		short := a
		if bl < al {
			short = b
		}
		if err := r.reserveMemory(r.stringBytes(short)); err != nil {
			return 0, err
		}
	}
	if int(ab)+int(bb) < ropeThreshold && af&heap.StrFlagASCII != 0 && bf&heap.StrFlagASCII != 0 {
		return r.concatShort(a, b), nil
	}
	return r.strConcat(a, b), nil
}

// stringBytes is what a string takes written out: a byte per code unit of
// ASCII, and up to three of anything else.
func (r *Runtime) stringBytes(s String) int {
	ul, _, f := r.heap.StringMeta(heap.Ref(s))
	if f&heap.StrFlagASCII != 0 {
		return int(ul)
	}
	return 3 * int(ul)
}

// Sizes of the engine's own structures, as the walk counts them.
var (
	objectSize   = int64(heap.ObjectHdrSize)
	extSize      = int64(heap.ExoticHdrSize)
	arrayExtSize = int64(heap.ArrayHdrSize)
	propKeySize  = int64(unsafe.Sizeof(propKey{}))
	shapeSize    = int64(unsafe.Sizeof(shape{}))
	// propIndexSize is an index's own struct; its table's entries are
	// slotEntrySize each, of as many as the table has room for.
	propIndexSize = int64(unsafe.Sizeof(propIndex{}))
	slotEntrySize = int64(unsafe.Sizeof(slotEntry{}))
	valueSize     = int64(unsafe.Sizeof(Value(0)))
	stringSize    = int64(heap.StringHdrSize)
)

// Types the walk treats specially.
var (
	objectType     = reflect.TypeOf(Object(0))
	stringType     = reflect.TypeOf(String(0))
	valueType      = reflect.TypeOf(Value(0))
	atomTableType  = reflect.TypeOf(atomTable{})
	runtimePtrType = reflect.TypeOf((*Runtime)(nil))
	meterPtrType   = reflect.TypeOf((*memoryMeter)(nil))
	// The JIT's state, baseline code, and cache are not the script's memory:
	// see jitBudget. A function's register code's entry is reached from its
	// closure's code (closureCode's jitReg, jitBL), past which the walk had
	// counted the code's learned state, the script's measured memory then
	// depending on whether the JIT compiled it.
	jitStatePtrType     = reflect.TypeOf((*jitState)(nil))
	jitEntryPtrType     = reflect.TypeOf((*jitEntry)(nil))
	jitRegEntryPtrType  = reflect.TypeOf((*jitRegEntry)(nil))
	jitBaselinePtrType  = reflect.TypeOf((*jitBaseline)(nil))
	sharedMemoryPtrType = reflect.TypeOf((*SharedMemory)(nil))
	regexpPtrType       = reflect.TypeOf((*regexp.Regexp)(nil))
	datePtrType         = reflect.TypeOf((*date.Date)(nil))
	valueSliceType      = reflect.TypeOf([]Value(nil))
	vmPackage           = reflect.TypeOf(Runtime{}).PkgPath()
)

// walk measures the heap reachable from the runtime's roots.
func (m *memoryMeter) walk(r *Runtime) int64 {
	m.rt = r
	m.epoch++
	if m.epoch == 0 || m.epoch == processMark {
		m.epoch = 1
	}
	m.total = 0

	// The live part of the stack and of the call stack. What lies past them
	// is stale, and is not the script's. Active JIT frames skip dead/raw
	// frame holes just as traceActiveStack does.
	r.meterActiveStack(m)
	for d := 0; d < r.frameDepth; d++ {
		m.values = append(m.values, reflect.ValueOf(r.frameAt(d)).Elem())
	}
	// What native code holds outside the frames while it is suspended,
	// the frames' registers it keeps elsewhere (jitMeterValues).
	r.jitMeterValues(m.value)
	// Everything else the runtime holds: its realms, jobs, modules, atoms.
	// Engine-heap bookkeeping tables on runtimeTail are excluded so shapes,
	// templates, and weak caches are not double-counted.
	walkStruct := func(sv reflect.Value) {
		st := sv.Type()
		for i := 0; i < sv.NumField(); i++ {
			switch st.Field(i).Name {
			case "stack", "frames", "cur", "meter", "hostJobs", "weakMaps",
				"regFree", "regFreeTyped", "cbFree", "nativeCtxs",
				"heap", "heapStack", "shapeTable", "templateTable", "realmTable", "moduleTable", "codeTable",
				"mainRealm", "realmStack", "strConsts", "weakRefs", "finalizers", "pendingCleanups", "objFinalizers",
				"runtimeTail":
				continue
			}
			m.values = append(m.values, sv.Field(i))
		}
	}
	walkStruct(reflect.ValueOf(r).Elem())
	walkStruct(reflect.ValueOf(&r.runtimeTail).Elem())
	// What the host still holds through public Values (HostRoots) counts
	// against WithMemoryLimit (TestHeapDroppedHostValues).
	if r.heap != nil && !r.heapClosed {
		r.heap.ForEachHostRoot(func(hv heap.Value) {
			if hv.IsObject() || hv.IsString() || hv.IsHeapBigInt() || hv.IsSymbol() {
				m.value(Value(hv))
			}
		})
	}

	for len(m.values) > 0 || len(m.objects) > 0 || len(m.strings) > 0 {
		switch {
		case len(m.objects) > 0:
			o := m.objects[len(m.objects)-1]
			m.objects = m.objects[:len(m.objects)-1]
			m.object(r, o)
		case len(m.strings) > 0:
			s := m.strings[len(m.strings)-1]
			m.strings = m.strings[:len(m.strings)-1]
			m.string(r, s)
		default:
			v := m.values[len(m.values)-1]
			m.values = m.values[:len(m.values)-1]
			m.generic(v)
		}
	}
	// What the walk saw and its lists, empty and kept, last held must not
	// stay alive by it, uncounted.
	clear(m.seen)
	clear(m.seenObj)
	clear(m.seenStr)
	clear(m.seenBig)
	clear(m.objects[:cap(m.objects)])
	clear(m.strings[:cap(m.strings)])
	clear(m.values[:cap(m.values)])
	return m.total
}

// value visits one value.
func (m *memoryMeter) value(v Value) {
	switch {
	case v.IsString():
		m.addString(v.String())
	case v.IsObject():
		m.addObject(v.Object())
	case v.isHeapBig():
		b := v.heapBigInt()
		if b != 0 {
			if m.seenBig == nil {
				m.seenBig = map[BigInt]struct{}{}
			}
			if _, ok := m.seenBig[b]; !ok {
				m.seenBig[b] = struct{}{}
				m.total += int64(m.rt.heap.AllocSize(heap.Ref(b)))
			}
		}
	}
}

func (v Value) meterVisit() bool { return v.IsHeapRef() }

// valueSlice visits values in a slice, counting its capacity when it owns
// its array: a frame's locals are a window on the stack, whose capacity runs
// to the stack's end.
func (m *memoryMeter) valueSlice(vs []Value, owned bool) {
	n := len(vs)
	if owned {
		n = cap(vs)
	}
	m.total += int64(n) * valueSize
	for _, v := range vs {
		if v.meterVisit() {
			m.value(v)
		}
	}
}

const processMark = ^uint16(0)

func (m *memoryMeter) addObject(o Object) {
	if o == 0 || o == absentHolder {
		return
	}
	if m.seenObj == nil {
		m.seenObj = map[Object]struct{}{}
	}
	if _, ok := m.seenObj[o]; !ok {
		m.seenObj[o] = struct{}{}
		m.objects = append(m.objects, o)
	}
}

func (m *memoryMeter) addString(s String) {
	if s != 0 && s != emptyString {
		if m.seenStr == nil {
			m.seenStr = map[String]struct{}{}
		}
		if _, ok := m.seenStr[s]; !ok {
			m.seenStr[s] = struct{}{}
			m.strings = append(m.strings, s)
		}
	}
}

// object counts an object and what it refers to.
func (m *memoryMeter) object(r *Runtime, o Object) {
	if m.visit != nil {
		m.visit(o)
	}
	m.total += int64(r.heap.AllocSize(heap.Ref(o)))
	if r.heap.Header(heap.Ref(o)).HasExtern() {
		// Each Extern-bearing object also occupies one slot in Heap.externs
		// (~48 bytes) plus one 4-byte entry in youngExterns/oldExterns.
		m.total += 52
	}
	if ps := r.heap.ObjPropStoreRef(heap.Ref(o)); ps != heap.RefNull {
		m.total += int64(r.heap.AllocSize(ps))
	}
	if s := r.objShape(o); s != nil && s.unique && s.index != nil && !s.borrowed {
		m.total += propIndexSize + int64(cap(s.index.slots.e))*slotEntrySize
	}
	if s := r.objShape(o); s != nil && s.unique {
		m.total += shapeSize + int64(cap(s.keys))*propKeySize
	}
	m.addObject(r.objProto(o))
	for _, v := range r.objVals(o) {
		if v.meterVisit() {
			m.value(v)
		}
	}
	if e := r.objElems(o); len(e) > 0 || cap(e) > 0 {
		if r.objFlags(o)&objSharedElems == 0 {
			m.total += int64(heap.ValueArrayHdrSize)
			m.valueSlice(e, true)
		} else if !m.has(unsafe.Pointer(unsafe.SliceData(e))) {
			m.total += int64(heap.ValueArrayHdrSize)
			m.valueSlice(e, true)
		}
	}
	if r.objHasRecord(o) {
		if _, vals, ok := r.objRecWord(o); ok {
			m.valueSlice(vals, true)
		} else if e := r.objOrdElems(o); e != nil {
			m.elemRecord(e)
		}
	}
	m.data(r, o)
}

// elemRecord visits an ordinary object's record of its index keys.
//
//go:noinline
func (m *memoryMeter) elemRecord(e *ordElems) {
	m.total += int64(unsafe.Sizeof(ordElems{})) + int64(e.room)*valueSize
	inline := false
	if e.room != 0 {
		inline = unsafe.Pointer(unsafe.SliceData(e.dense)) == unsafe.Add(unsafe.Pointer(e), unsafe.Sizeof(ordElems{}))
	}
	if !inline {
		m.valueSlice(e.dense, true)
	} else {
		for _, v := range e.dense {
			if v.meterVisit() {
				m.value(v)
			}
		}
	}
	m.total += int64(len(e.dict)) * (valueSize + 8)
	for _, v := range e.dict {
		if v.meterVisit() {
			m.value(v)
		}
	}
}

// data visits o's internal slots.
//
//go:noinline
func (m *memoryMeter) data(r *Runtime, o Object) {
	switch r.objClass(o) {
	case ClassGenerator:
		if g := r.genOf(o); g != nil {
			if g.room {
				m.total += int64(unsafe.Sizeof(iterObject{}))
			}
			// genPlainBlock / genLoopBlock allocate [8]Value inline even when
			// g.vals is capped to fewer slots.
			if n := len(g.vals); n < 8 {
				m.total += int64(8-n) * valueSize
			}
			m.values = append(m.values, reflect.ValueOf(g))
		}
	case ClassCursor:
		st := r.cursorOf(Obj(o))
		if st == nil {
			return
		}
		m.total += int64(unsafe.Sizeof(iterObject{})) - int64(unsafe.Sizeof(iterState{}))
		m.values = append(m.values, reflect.ValueOf(st))
		if st.forIn {
			in := st.forInOf()
			m.total += int64(unsafe.Sizeof(*in))
			m.values = append(m.values, reflect.ValueOf(&in.keys).Elem(), reflect.ValueOf(in.keyAtoms()),
				reflect.ValueOf(in.obj), reflect.ValueOf(in.shape), reflect.ValueOf(in.rec))
		}
	case ClassArray:
	case ClassMap, ClassSet:
		if jm, ok := r.objData(o).(*jsMap); ok && jm != nil {
			m.total += int64(unsafe.Sizeof(*jm))
			if cap(jm.index) > 0 {
				m.total += int64(allocsize.Of(cap(jm.index) * int(unsafe.Sizeof(mapSlot{}))))
			}
			if cap(jm.seqs) > 0 {
				m.total += int64(allocsize.Of(cap(jm.seqs) * 8))
			}
			if jm.entriesRef != heap.RefNull {
				m.total += int64(r.heap.AllocSize(jm.entriesRef))
				for i := 0; i < jm.entriesLen; i++ {
					k := jm.entryKey(i)
					if k.sameBits(deletedKey) {
						continue
					}
					if k.meterVisit() {
						m.value(k)
					}
					if v := jm.entryVal(i); v.meterVisit() {
						m.value(v)
					}
				}
			}
		}
	case ClassWeakMap:
		if wm, ok := r.objData(o).(*weakMap); ok && wm != nil {
			m.total += int64(unsafe.Sizeof(*wm))
			if wm.tbl != heap.RefNull {
				m.total += int64(r.heap.AllocSize(wm.tbl))
				va := r.heap.ValueArrayHeader(wm.tbl)
				pairs := va.InitLen / 2
				for i := uint32(0); i < pairs; i++ {
					k := Value(*r.heap.ValueArraySlotPtr(wm.tbl, 2*i))
					if k.IsHeapRef() {
						v := Value(*r.heap.ValueArraySlotPtr(wm.tbl, 2*i+1))
						if v.meterVisit() {
							m.value(v)
						}
					}
				}
			}
		}
	default:
		d := r.objData(o)
		if b, ok := d.(*arrayBufferData); ok && b.block != nil && b.block.host != nil {
			m.total += int64(unsafe.Sizeof(*b))
			m.values = append(m.values, reflect.ValueOf(b.block))
			return
		}
		if d != nil {
			meterData(m, d)
		}
	}
}

// string counts a string in r.heap: a flat one's bytes, a slice's parent, or a rope's nodes.
func (m *memoryMeter) string(r *Runtime, s String) {
	m.total += int64(r.heap.AllocSize(heap.Ref(s)))
	if r.heap.CachedUnits16View(heap.Ref(s)) != nil {
		m.total += int64(allocsize.Of(r.strLen(s) * 2))
	}
	if parent, ok := r.heap.StringSliceParent(heap.Ref(s)); ok {
		m.addString(String(parent))
	}
	if left, right := r.heap.StringConsParts(heap.Ref(s)); right != heap.RefNull {
		m.addString(String(left))
		m.addString(String(right))
	}
}

// generic visits anything else the engine holds, by reflection: its own
// types, and the slices, maps and pointers that hold them. A type of another
// package -- Intl's formatters, the compiled bytecode -- is shared or the
// program's rather than the script's heap, and is not counted.
func (m *memoryMeter) generic(v reflect.Value) {
	switch v.Kind() {
	case reflect.Uint32:
		switch v.Type() {
		case objectType:
			m.addObject(Object(v.Uint()))
		case stringType:
			m.addString(String(v.Uint()))
		}
		return
	case reflect.Uint64:
		if v.Type() == valueType {
			m.value(Value(v.Uint()))
		}
		return
	case reflect.Pointer:
		if v.IsNil() {
			return
		}
		switch v.Type() {
		case runtimePtrType, meterPtrType, jitStatePtrType, jitEntryPtrType, jitRegEntryPtrType, jitBaselinePtrType:
			return
		case sharedMemoryPtrType:
			// Other agents change it as it is read, so only its size is
			// counted, which does not move: what is reserved -- or, of
			// memory a host owns, which reserves address space that is not
			// memory, what is in use.
			sm := (*SharedMemory)(v.UnsafePointer())
			if sm.host != nil {
				m.total += sm.length.Load()
			} else {
				m.total += int64(cap(sm.mem))
			}
			return
		case regexpPtrType:
			// A pattern is the regexp package's, which says what it takes:
			// the compiled program, shared by the RegExps made from one
			// pattern and counted once, what each holds of its own, and the
			// pattern a RegExp was cloned from, which it keeps.
			for re := (*regexp.Regexp)(v.UnsafePointer()); re != nil && !m.has(unsafe.Pointer(re)); {
				prog, progBytes, own, lender := re.Footprint()
				m.total += int64(own)
				if prog != nil && !m.has(prog) {
					m.total += int64(progBytes)
				}
				re = lender
			}
			return
		case datePtrType:
			// A Date's state is go-intl's, a fixed size; what it refers to
			// is the time zone's, which every Date shares.
			if p := v.UnsafePointer(); !m.has(p) {
				m.total += int64(unsafe.Sizeof(date.Date{}))
			}
			return
		}
		elem := v.Type().Elem()
		if elem.PkgPath() != vmPackage {
			return
		}
		p := v.UnsafePointer()
		if _, ok := m.seen[p]; ok {
			return
		}
		m.seen[p] = struct{}{}
		m.total += int64(elem.Size())
		m.values = append(m.values, v.Elem())
	case reflect.Interface:
		if !v.IsNil() {
			m.generic(v.Elem())
		}
	case reflect.Struct:
		if v.Type().PkgPath() != vmPackage {
			return
		}
		// atomTable.free and atomTable.marks are major-GC bookkeeping slices
		// grown on collection rather than script data.
		skipAtomGC := v.Type() == atomTableType
		for i := 0; i < v.NumField(); i++ {
			if skipAtomGC {
				switch v.Type().Field(i).Name {
				case "free", "marks":
					continue
				}
			}
			if f := v.Field(i); mayHoldHeap(f.Kind()) {
				m.values = append(m.values, f)
			}
		}
	case reflect.Slice:
		if v.IsNil() {
			return
		}
		if v.Type() == valueSliceType && v.CanAddr() {
			m.valueSlice(*(*[]Value)(unsafe.Pointer(v.UnsafeAddr())), false)
			return
		}
		elem := v.Type().Elem()
		// A backing array is counted once, as a pointer's target is: the
		// closures of one function share its names, constants and caches
		// (closure.ic), which had been counted for each.
		if p := v.UnsafePointer(); v.Cap() > 0 {
			if _, ok := m.seen[p]; ok {
				return
			}
			m.seen[p] = struct{}{}
		}
		m.total += int64(v.Cap()) * int64(elem.Size())
		if mayHoldHeap(elem.Kind()) {
			for i := 0; i < v.Len(); i++ {
				m.values = append(m.values, v.Index(i))
			}
		}
	case reflect.Array:
		if mayHoldHeap(v.Type().Elem().Kind()) {
			for i := 0; i < v.Len(); i++ {
				m.values = append(m.values, v.Index(i))
			}
		}
	case reflect.Map:
		if v.IsNil() {
			return
		}
		t := v.Type()
		m.total += int64(v.Len()) * int64(t.Key().Size()+t.Elem().Size()) * 3 / 2
		keys, elems := mayHoldHeap(t.Key().Kind()), mayHoldHeap(t.Elem().Kind())
		if !keys && !elems {
			return
		}
		for it := v.MapRange(); it.Next(); {
			if keys {
				m.values = append(m.values, it.Key())
			}
			if elems {
				m.values = append(m.values, it.Value())
			}
		}
	case reflect.String:
		m.total += int64(v.Len())
	}
}

// has reports whether the walk has visited p, marking it visited.
func (m *memoryMeter) has(p unsafe.Pointer) bool {
	if _, ok := m.seen[p]; ok {
		return true
	}
	m.seen[p] = struct{}{}
	return false
}

// mayHoldHeap reports whether a value of a kind can refer to more of the
// heap, and so is worth visiting.
func mayHoldHeap(k reflect.Kind) bool {
	switch k {
	case reflect.Pointer, reflect.Interface, reflect.Struct, reflect.Slice,
		reflect.Array, reflect.Map, reflect.String, reflect.Uint32, reflect.Uint64:
		return true
	}
	return false
}
