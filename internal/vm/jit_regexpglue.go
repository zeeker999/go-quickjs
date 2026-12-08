//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"context"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/regexp"
	"github.com/go-quickjs/go-quickjs/internal/vm/regexproutines"
)

// jitRegExpCapMax is the maximum number of capture slots (2*(GroupCount+1))
// handled by the native RegExp glue routines (up to 31 groups).
const jitRegExpCapMax = 64

// jitRegExpPoolMax is the maximum match array element count (1..4) served
// from per-realm matchBlock pools.
const jitRegExpPoolMax = 4

// jitRegExpPoolCap bounds each matchBlock pool's size so pooled match
// objects keep peak memory small.
const jitRegExpPoolCap = 64

// jitRegExpStackLen is the backtracking stack depth (in 8-byte words) kept
// in jitRegExpScratch for direct compiled pattern code invocation.
const jitRegExpStackLen = 256

// jitRxSpansMax is the maximum number of int64 capture slots buffered in
// jitRegExpScratch.spans for a native global replace before falling back to Go.
const jitRxSpansMax = 512

// jitRxPiecesMax is the maximum number of parsed $-template pieces buffered
// in jitRegExpScratch.pieces for a native replace.
const jitRxPiecesMax = 32

// Pooled ASCII string block classes for native replace output strings.
const (
	jitRxStrClasses   = 4
	jitRxStrRoom0     = 32
	jitRxStrRoom1     = 80
	jitRxStrRoom2     = 256
	jitRxStrRoom3     = 1024
	jitRxRefillStr0   = 10 // jitRegExpRefillStub code for strPools[0..3] (10..13)
	jitRxRefillAlloc0 = jitRxStrRoom3 + 1
)

// jitRxPiece is one parsed piece of an ASCII replacement template, stored
// in jitRegExpScratch.pieces with no GC pointers.
type jitRxPiece struct {
	kind uint8 // 0=Text, 1=Group, 2=Before, 3=After
	_    [7]byte
	lo   int64
	hi   int64
	_    [0]func()
}

// Pooled ASCII string blocks whose String.s data pointer is pre-wired to &b[0]
// with ascii=true so native code populates bytes and lengths without any
// pointer writes on the string itself.
type jitRxStr32 struct {
	String
	b [jitRxStrRoom0]byte
	_ [0]func()
}
type jitRxStr80 struct {
	String
	b [jitRxStrRoom1]byte
	_ [0]func()
}
type jitRxStr256 struct {
	String
	b [jitRxStrRoom2]byte
	_ [0]func()
}
type jitRxStr1024 struct {
	String
	b [jitRxStrRoom3]byte
	_ [0]func()
}

// jitRegExpScratch is a runtime's scratch workspace for native RegExp glue
// routines (internal/vm/regexproutines). Native code keeps *jitRegExpScratch
// in DI (amd64) / R0 (arm64) so ctx at offset 0 is passed straight to
// compiled pattern code and preserved across storeRef calls.
type jitRegExpScratch struct {
	// ctx MUST be at offset 0 so DI/R0 is already &ctx for pattern code entry.
	ctx regexp.NativeCtx

	// rt is the owning Runtime (same lifetime as jitState).
	rt *Runtime

	// Process-constant addresses populated once at allocation.
	leafFast    uintptr
	emptyStr    uintptr
	refillMatch uintptr
	bgCtxItab   uintptr // itab word of context.Background() (Done() == nil)
	todoCtxItab uintptr // itab word of context.TODO() (Done() == nil)

	// Saved caller and in-flight state across pattern code / storeRef / refill
	// calls. Kept near offset 0 for compact addressing and L1 cache locality.
	// All live heap objects referenced here are rooted in GoArgs, ctx.Keep,
	// or the realm's tables before any safepoint, except saveOut and
	// fnRx/fnSubj which are typed pointers cleared promptly after use.
	saveCtx    uintptr
	saveSt     uintptr
	saveBack   uintptr
	saveRec    uintptr
	saveSubj   uintptr
	saveFast   uintptr
	saveArr    uintptr
	saveCaps   uintptr
	saveN      int64
	saveFlag   uint64 // bit 0: test, bit 1: unused(dead), bit 2: wide, bit 3: reuse, bit 4: stateful, bit 5: replFn
	saveStart  int64
	saveIdx    int64
	saveStrs   uintptr
	saveWhich  uint64 // target legacyRegExp.bufs index (which ^ 1)
	saveTv     uintptr
	saveOut    *String
	saveCount  int64
	saveWidth  int64
	savePieces int64
	saveOutLen int64
	saveRunAt  int64
	savePos    int64

	// Handoff cache for function replacements: RoutineReplace collects all
	// match spans natively and hands them to regExpReplace on the immediate
	// fallback so Go skips execMatchAll. Cleared on read.
	fnRx      *Object
	fnSubj    *String
	fnLastIdx float64
	fnSpansN  int64
	fnWidth   int64

	// Large scratch arrays and pooled ASCII string blocks at the end.
	counters [32]int64
	marks    [32]int64
	stack    [jitRegExpStackLen]uint64
	spans    [jitRxSpansMax]int64
	pieces   [jitRxPiecesMax]jitRxPiece
	strPools [jitRxStrClasses]abi.ObjectPool

	_ [0]func()
}

// jitRegExpRealm holds per-realm state read by native RegExp glue routines:
// matchBlock pools for 1..4 captures, the initial shape of an intrinsic
// RegExp object, the frozen dummy array for unused exec results, and the
// realm's exec reuse table. Stored on Realm so nothing on Runtime retains a
// realm.
type jitRegExpRealm struct {
	matchPools [jitRegExpPoolMax]abi.ObjectPool
	initShape  *shape
	dummy      *Object
	reuseTable *execReuseTable
	_          [0]func()
}

// jitRegExpRefillStub is the assembly thunk (jit_leaffast_*.s) that calls
// jitRegExpRefillGo from native RegExp glue code when a match pool is empty.
func jitRegExpRefillStub()
func jitRegExpRefillStubAddr() uintptr

// jitRegExpStubAddr returns the entry address of routine id from
// regexproutines, or 0 if routines are not linked in this build.
func jitRegExpStubAddr(id int) uint64 {
	addr, _, offs := regexproutines.Code()
	if addr == 0 || id >= len(offs) {
		return 0
	}
	return uint64(addr) + uint64(offs[id])
}

// jitRegExpEnsure lazily initializes the runtime's jitRegExpScratch and the
// active realm's jitRegExpRealm on the first JIT RegExp use.
func (r *Runtime) jitRegExpEnsure() {
	s := r.jit
	if s == nil {
		return
	}
	if s.rx == nil {
		bgCtx, todoCtx := context.Background(), context.TODO()
		s.rx = &jitRegExpScratch{
			rt:          r,
			leafFast:    jitLeafFastAddr(),
			emptyStr:    uintptr(unsafe.Pointer(emptyString)),
			refillMatch: jitRegExpRefillStubAddr(),
			bgCtxItab:   *(*uintptr)(unsafe.Pointer(&bgCtx)),
			todoCtxItab: *(*uintptr)(unsafe.Pointer(&todoCtx)),
		}
	}
	if r.Realm.rx == nil {
		rx := &jitRegExpRealm{}
		// Capture the canonical initial shape of an intrinsic RegExp object
		// ({lastIndex: writable}, proto == r.proto.regexp, class == ClassRegExp).
		root := rootFor(ClassRegExp, r.proto.regexp)
		var tmp Object
		tmp.shape, tmp.class, tmp.flags = root, ClassRegExp, objExtensible|objInlineProps
		var slot [1]Value
		tmp.setRoom(&slot[0], 1)
		tmp.setOwnRaw(atomLastIndex, Int(0), propWritable)
		rx.initShape = tmp.shape

		if r.regexpExecDead != nil {
			l := execReuseLeaf[struct{}](r)
			rx.dummy = l.dummyOf(r)
			if l.reuseTable == nil {
				l.reuseTable = new(execReuseTable)
			}
			rx.reuseTable = l.reuseTable
		}
		// Pre-size the legacy statics capture buffers so native code can
		// write captures straight into bufs[which^1] without copying.
		for i := range r.legacyRegExp.bufs {
			if cap(r.legacyRegExp.bufs[i]) < jitRegExpCapMax {
				b := make([]int, jitRegExpCapMax)
				copy(b, r.legacyRegExp.bufs[i])
				r.legacyRegExp.bufs[i] = b
			} else if len(r.legacyRegExp.bufs[i]) < jitRegExpCapMax {
				r.legacyRegExp.bufs[i] = r.legacyRegExp.bufs[i][:jitRegExpCapMax]
			}
		}
		r.Realm.rx = rx
	}
}

// jitRegExpEnsureMatchLayout initializes r.matchLayout for the active realm
// if no match result has populated it yet.
func (r *Runtime) jitRegExpEnsureMatchLayout() *argsLayout {
	if t := r.matchLayout; t != nil && t.shape.proto == r.proto.array {
		return t
	}
	arr := r.newArrayFrom(nil)
	arr.setOwnRaw(atomIndex, Int(0), propDefault)
	arr.setOwnRaw(atomInput, Str(emptyString), propDefault)
	arr.setOwnRaw(atomGroups, Undefined, propDefault)
	t := layoutOf(arr)
	r.matchLayout = t
	return t
}

// jitRegExpRefillGo services pool refills and large flat ASCII string
// allocations from native RegExp glue routines via jitRegExpRefillStub.
// Its body lives in generic jitRegExpRefill so it sorts past package vm's
// layout-locked anchors.
func jitRegExpRefillGo(rx *jitRegExpScratch, n int64) {
	jitRegExpRefill[struct{}](rx, n)
}

func jitRegExpRefill[_ any](rx *jitRegExpScratch, n int64) {
	if rx == nil || rx.rt == nil {
		return
	}
	r := rx.rt
	if r.gcYield.on && r.gcMarking() {
		r.gcYieldNow()
	}
	if r.meter != nil {
		return
	}
	if n >= jitRxRefillAlloc0 {
		if n > maxStringLength {
			rx.saveOut = nil
			return
		}
		out, b := newFlatBytes(int(n))
		out.setBytes(b)
		out.length, out.ascii = int(n), true
		rx.saveOut = out
		return
	}
	if n >= jitRxRefillStr0 && n < jitRxRefillStr0+jitRxStrClasses {
		cls := int(n - jitRxRefillStr0)
		pool := &rx.strPools[cls]
		if pool.Count != 0 {
			return
		}
		var maxCap uint64
		switch cls {
		case 0, 1:
			maxCap = 16
		case 2:
			maxCap = 8
		default:
			maxCap = 4
		}
		sz := min(2*max(pool.Size, 4), maxCap)
		pool.Size = sz
		for i := range int(sz) {
			var s *String
			switch cls {
			case 0:
				x := new(jitRxStr32)
				x.s = unsafe.String(&x.b[0], len(x.b))
				x.ascii = true
				s = &x.String
			case 1:
				x := new(jitRxStr80)
				x.s = unsafe.String(&x.b[0], len(x.b))
				x.ascii = true
				s = &x.String
			case 2:
				x := new(jitRxStr256)
				x.s = unsafe.String(&x.b[0], len(x.b))
				x.ascii = true
				s = &x.String
			default:
				x := new(jitRxStr1024)
				x.s = unsafe.String(&x.b[0], len(x.b))
				x.ascii = true
				s = &x.String
			}
			pool.Objects[i] = unsafe.Pointer(s)
		}
		pool.Count = sz
		return
	}
	if n < 1 || n > jitRegExpPoolMax || r.Realm.rx == nil {
		return
	}
	pool := &r.Realm.rx.matchPools[n-1]
	if pool.Count != 0 {
		return
	}
	t := r.jitRegExpEnsureMatchLayout()
	if t == nil || t.shape == nil || t.shape.proto != r.proto.array {
		return
	}
	sz := min(2*max(pool.Size, abi.PoolSize), jitRegExpPoolCap)
	pool.Size = sz
	sh := t.shape
	proto := r.proto.array
	for i := range int(sz) {
		var arr *Object
		var strs []String
		switch n {
		case 1:
			arr, strs = newMatchBlock[[1]Value, [1]String](proto, 1, 1)
		case 2:
			arr, strs = newMatchBlock[[2]Value, [2]String](proto, 2, 2)
		case 3:
			arr, strs = newMatchBlock[[3]Value, [3]String](proto, 3, 3)
		case 4:
			arr, strs = newMatchBlock[[4]Value, [4]String](proto, 4, 4)
		}
		arr.setVals(arr.vals()[:3])
		arr.shape = sh
		arr.vals()[2] = Undefined
		for k := range strs {
			strs[k].ascii = true
		}
		pool.Objects[i] = unsafe.Pointer(arr)
	}
	pool.Count = sz
}

// jitTakeFnSpans consumes match spans pre-collected by RoutineReplace for a
// function replacement on (o, s), updating lastIndex and legacyRegExp so
// regExpReplace can enter its callback loop without re-running execMatchAll.
func (r *Runtime) jitTakeFnSpans(o *Object, s *String, global bool, spans []int) ([]int, bool) {
	if r.jit == nil || r.jit.rx == nil || r.jit.rx.fnRx == nil {
		return nil, false
	}
	return jitTakeFnSpansImpl[struct{}](r, o, s, global, spans)
}

func jitTakeFnSpansImpl[_ any](r *Runtime, o *Object, s *String, global bool, spans []int) ([]int, bool) {
	rx := r.jit.rx
	hit := rx.fnRx == o && rx.fnSubj == s && rx.fnSpansN > 0 &&
		(global || o.valn > 0 && o.vals()[0].IsNumber() && o.vals()[0].num == rx.fnLastIdx)
	n, width := int(rx.fnSpansN), int(rx.fnWidth)
	rx.fnRx = nil
	rx.fnSubj = nil
	rx.fnSpansN = 0
	if !hit {
		return nil, false
	}
	d := o.dataOf().(*regexpData)
	if global {
		if err := r.setLastIndex(o, Int(0)); err != nil {
			return nil, false
		}
	} else if d.re.Flags()&regexp.FlagSticky != 0 {
		if err := r.setLastIndex(o, Int(int(rx.spans[1]))); err != nil {
			return nil, false
		}
	}
	base := len(spans)
	if cap(spans)-base < n {
		next := make([]int, base+n)
		copy(next, spans)
		spans = next
	} else {
		spans = spans[:base+n]
	}
	for i := range n {
		spans[base+i] = int(rx.spans[i])
	}
	r.recordLegacyMatch(d.legacy(), s, spans[len(spans)-width:])
	return spans, true
}
