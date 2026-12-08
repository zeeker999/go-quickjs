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

// jitRegExpScratch is a runtime's scratch workspace for native RegExp glue
// routines (internal/vm/regexproutines). Native code keeps *jitRegExpScratch
// in DI (amd64) / R0 (arm64) so ctx at offset 0 is passed straight to
// compiled pattern code and preserved across storeRef calls.
type jitRegExpScratch struct {
	// ctx MUST be at offset 0 so DI/R0 is already &ctx for pattern code entry.
	ctx      regexp.NativeCtx
	counters [32]int64
	marks    [32]int64
	stack    [jitRegExpStackLen]uint64

	// rt is the owning Runtime (same lifetime as jitState).
	rt *Runtime

	// Process-constant addresses populated once at allocation.
	leafFast    uintptr
	emptyStr    uintptr
	refillMatch uintptr
	bgCtxItab   uintptr // itab word of context.Background() (Done() == nil)
	todoCtxItab uintptr // itab word of context.TODO() (Done() == nil)

	// Saved caller and in-flight state across pattern code / storeRef / refill
	// calls. All live heap objects referenced here are rooted in GoArgs,
	// ctx.Keep, or the realm's tables before any safepoint.
	saveCtx   uintptr
	saveSt    uintptr
	saveBack  uintptr
	saveRec   uintptr
	saveSubj  uintptr
	saveFast  uintptr
	saveArr   uintptr
	saveCaps  uintptr
	saveN     int64
	saveFlag  uint64 // bit 0: test, bit 1: unused(dead), bit 2: wide, bit 3: reuse, bit 4: stateful
	saveStart int64
	saveIdx   int64
	saveStrs  uintptr
	saveWhich uint64 // target legacyRegExp.bufs index (which ^ 1)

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

// jitRegExpRefillGo refills the active realm's matchBlock pool for n
// captures (1..4), called through jitRegExpRefillStub when native code
// finds the pool empty.
func jitRegExpRefillGo(rx *jitRegExpScratch, n int64) {
	if rx == nil || rx.rt == nil || n < 1 || n > jitRegExpPoolMax {
		return
	}
	r := rx.rt
	if r.gcYield.on && r.gcMarking() {
		r.gcYieldNow()
	}
	if r.meter != nil || r.Realm.rx == nil {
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
