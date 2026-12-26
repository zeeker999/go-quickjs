# Writing VM code with the engine heap

This guide states the rules every change to `internal/vm`, `internal/heap`,
and the JIT / native code generators (`nativegen`, `baseline`, `mir`,
`regexpgen`, `stringgen`) must follow when working with the StickyImmix
engine heap ([engine-heap-design.md](engine-heap-design.md)).

Because Go's garbage collector cannot see engine-heap values (`Value`,
`Object`, `String`, `Symbol`, `BigInt`, `upvalue`, `heap.Ref`) held in Go
local variables, Go slices, or Go structs, a single missed root or write
barrier silently corrupts live memory rather than producing a compile error.
Most crashes show up only when a minor or major collection happens to fire at
the exact allocation between a creation and a store.

## Contents

- [1. The golden rule: every allocation can collect](#1-the-golden-rule-every-allocation-can-collect)
- [2. Pinning Go locals with `HandleScope`](#2-pinning-go-locals-with-handlescope)
- [3. Write barriers when mutating engine-heap objects](#3-write-barriers-when-mutating-engine-heap-objects)
- [4. Storing heap references in Go structs](#4-storing-heap-references-in-go-structs)
- [5. Weak references, caches, and 2-color zombies](#5-weak-references-caches-and-2-color-zombies)
- [6. Slices, views, and raw pointers into the cage](#6-slices-views-and-raw-pointers-into-the-cage)
- [7. Strings (flat, cons, thin, slice, extern)](#7-strings-flat-cons-thin-slice-extern)
- [8. Native handlers, baseline, and JIT code](#8-native-handlers-baseline-and-jit-code)
- [9. Catching bugs early with heap stress and verification](#9-catching-bugs-early-with-heap-stress-and-verification)
- [10. Pre-commit checklist](#10-pre-commit-checklist)

---

## 1. The golden rule: every allocation can collect

Treat **every** engine-heap allocation as a potential GC safepoint:

- `newObj`, `newArrObj`, `newArrayFrom`, `newShapedLiteral`, `newLiteralObject`,
  `newLiteralPair`, `newFunction`, `newString`, `newFlatASCII`, `concat`,
  `iterResult`, `newErrorObject`, `newBigInt`, `newSymbol`, `newOpenUpval`
- Any property or element mutation that may allocate or grow backing storage:
  `setProp`, `createDataProperty`, `objSetOwnRaw`, `objAppendProp`,
  `objAppendVal`, `objSetElems`, `ObjEnsureElemsCap`, `ObjGrowProps`
- Any call into JavaScript (`r.call`, `r.getProp`, `r.toString`,
  `r.toPrimitive`, `r.stepIterator`, etc.)
- Any helper in `internal/heap` (`Alloc*`, `FlattenString`, `AllocSliceString`,
  `ConcatStrings`, `AllocTracedRef`)

The engine's collector does **not** scan Go goroutine stacks. A `Value`,
`Object`, `String`, `Symbol`, `BigInt`, `upvalue`, or `heap.Ref` living only
in a Go local variable, function parameter, or Go slice (`[]Value`) is
**invisible** to the collector. If an allocation triggers `CollectMinor` or
`CollectMajor` while that local is live:

1. If the object is young and nothing else roots it, it is not marked.
2. Any line containing no other live object is recycled and immediately
   overwritten by subsequent allocations (for example, a young `ValueArray`
   whose header sits at the end of a live line while its elements cross into
   the next line gets its elements overwritten in place).
3. Even if the object's line is retained because a neighbor survived, its
   `Flags` stay `ColorYoung` and its children become dangling references.

**Rule:** Before calling anything that may allocate, every live engine-heap
reference held only in Go locals must be reachable from an active root (the JS
value stack `r.stack[0:r.stackTop]`, an active JS frame, a traced runtime
field, or an open `HandleScope`).

---

## 2. Pinning Go locals with `HandleScope`

Use `r.heap.OpenHandleScope()` / `r.heap.CloseHandleScope(sc)` whenever a Go
function holds engine-heap references across an allocation or JS call:

```go
func (r *Runtime) iterResult(v Value, done bool) Object {
	var sc heap.HandleScope
	pinned := v.IsHeapRef()
	if pinned {
		sc = r.heap.OpenHandleScope()
		r.heap.PinValue(v.HeapValue())
	}
	o := r.newShapedLiteral(s, ClassObject, 2)
	if pinned {
		r.heap.CloseHandleScope(sc)
	}
	r.heap.ObjSetValn(heap.Ref(o), 2)
	r.storeProp(o, 0, v)
	r.storeProp(o, 1, Bool(done))
	return o
}
```

### Rules for `HandleScope`

- **Pin parameters before the first allocation.** Helpers that accept a
  `Value`, `Object`, `String`, or `[]Value` and allocate a wrapper object
  (`iterResult`, `newArrayFrom`, `newLiteralPair`, `groupsObject`,
  `restShaped`, `AllocSliceString`) must pin their inputs themselves — never
  assume every caller already pinned them.
- **Pin newly allocated outputs before a second allocation.** If a function
  allocates `o`, then allocates `elems`, another object, or calls
  `objAppendProp` / `createDataProperty` / `ObjEnsureElemsCap` / `copyRecord`:
  pin `o` immediately after creating it and before the next allocation.
- **Pin every element of a Go `[]Value` slice built in a loop.** A Go slice
  like `results := make([]Value, n)` is invisible to the collector. Either pin
  each `v.IsHeapRef()` into a `HandleScope` as it is produced, or store into a
  rooted JS array / `ValueArray` directly.
- **Keep `HandleScope` balanced.** Use `defer r.heap.CloseHandleScope(sc)` in
  non-hot functions with multiple return paths. In hot leaf helpers with no
  early returns (like `iterResult` and `newLiteralPair`), closing `sc`
  explicitly avoids `defer` overhead. Never return with an unclosed scope.
- **Do not grow `HandleScope` unboundedly in a loop.** If a loop calls JS or
  allocates per iteration and only needs to keep the current iteration's
  temporaries alive, either reuse a handle slot with `h.Set(r.heap, val)` or
  open/close an inner `HandleScope` per iteration.
- **Do not use `NoGC` to dodge rooting.** `EnterNoGC` / `LeaveNoGC` is only
  for tiny, bounded internal sequences (such as initializing a freshly
  allocated object header) and panics or breaks memory limits if misused around
  arbitrary allocations or JS execution.

---

## 3. Write barriers when mutating engine-heap objects

The collector is generational (StickyImmix). Minor GC only scans young objects
and the remembered set (`remSet`). An old object (`FlagLogged == 0`) that gains
a reference to a young object **without** notifying the collector will have
that young child reclaimed on the very next minor GC.

### Required barriers by write target

| Target being mutated | Required helper / barrier |
|---|---|
| Object property slot (`inline` or `PropStore`) | `r.storeProp(o, idx, val)` or `r.heap.StoreProp` |
| Object / array backing store replacement (`Vals`, `Elems`) | `r.heap.ObjSetVals`, `r.heap.ObjSetElems`, `r.heap.ObjEnsureElemsCap` |
| Dense array element write (single) | `r.storeElem(o, idx, val)` or `r.heap.StoreElem(storeRef, idx, val)` |
| Dense array bulk copy (`copy(dst, src)`) | `r.heap.StoreElemRange(storeRef, startIdx, endIdx)` (marks card range for carded stores or calls `ObjectBarrier` for uncarded stores) |
| Upvalue cell write (`CellHeader.Value`) | `r.setUpval` / `r.heap.CloseCell` (runs `ObjectBarrier`) |
| `ValueArray` backing a `Map` / `Set` | `r.heap.StoreElem` / `r.heap.StoreElemRange` |
| Go extern struct attached via `objSetData` (`PayloadTracer`) | Call `r.heap.ObjectBarrier(heap.Ref(owner))` after writing any engine-heap ref into the Go struct |
| Go struct shared across multiple JS objects or not owned by a single object | Store as `heap.TracedRef` (`AllocTracedRef` / `WriteTracedRef` / `ReadTracedRef`) or trace from `traceHeapRoots` |

### Common barrier traps

1. **Direct `copy(r.objElems(o), ...)` into an existing array.**
   Safe *only* when `o` and its `ValueArray` were just allocated with no
   intervening allocation (both are guaranteed `ColorYoung | FlagLogged`). For
   any existing array (`spliceDense`, `shiftDense`, `unshiftDense`, `fill`,
   `reverse`, `sort`, `copyWithin`), `o`'s `ValueArray` may be old, and
   `copy(...)` bypasses barriers. Always follow an in-place `copy` with
   `r.heap.StoreElemRange(storeRef, start, count)` (remembering that
   `storeRef = hdr.Elems - heap.Ref(heap.ValueArrayHdrSize>>3)`).
2. **Writing into an extern Go struct without `ObjectBarrier(owner)`.**
   An extern payload (`iterHelperData`, `zipState`, `promiseData`,
   `generator`, etc.) attached to an old JS object is **only** traced during
   minor GC if the owning JS object is in `remSet`. Whenever Go code stores a
   new `Value`, `Object`, `String`, `upvalue`, or slice element into an extern
   payload, it **must** call `r.heap.ObjectBarrier(heap.Ref(owner))` (or hold
   the owner reference on the payload so every mutating method can call it).
3. **Writing a young ref into a shared cache or annex object.**
   If a Go struct (such as `regexpAnnex`) is shared by multiple JS objects and
   can outlive a cache eviction (e.g., `r.regexpCache` resetting at 256
   entries), calling `ObjectBarrier` on just one JS object is not enough —
   other old JS objects sharing the struct remain unlogged. Store the field as
   a `heap.TracedRef` (`AllocTracedRef` / `WriteTracedRef` / `ReadTracedRef`)
   and visit it in `TracePayload` via `v.VisitTracedRef(...)`: `TracedRef`
   participates in the minor-GC young-ref list automatically and still allows
   major GC to reclaim the value once all referencing owners die.

---

## 4. Storing heap references in Go structs

Every Go struct reachable from `Runtime` or attached as an extern payload that
holds any engine-heap reference (`Value`, `Object`, `String`, `Symbol`,
`BigInt`, `upvalue`, `heap.Ref`, `heap.TracedRef`, `*Realm`, `*shape`,
`*closure`) must account for **both** minor and major GC:

1. **Extern payloads attached via `objSetData` / `AttachExtern`:**
   - Implement `TracePayload(v *heap.Visitor)` in `internal/vm/heap_trace.go`.
   - Visit every `Value` (`v.VisitValue(x.HeapValue())`), `Object`
     (`visitObjRef`), `String` (`visitStrRef`), `upvalue` (`v.VisitRef`),
     `TracedRef` (`v.VisitTracedRef`), `Atom` (`v.VisitAtom`), `*Realm` /
     `*shape` / `*Module` record (`v.VisitRecord`), and `*closure`
     (`traceClosure`).
   - Call `r.heap.ObjectBarrier(heap.Ref(owner))` on every mutation after
     construction.
2. **Fields on `Runtime`, `Realm`, `frame`, `jitState`, `jitFeedback`,
   `abi.Context`, `abi.ObjectPool`:**
   - Must be traced in `traceHeapRoots` (`internal/vm/heap_records.go`) or
     `traceJITRoots` (`internal/vm/jit_heap.go`).
   - **Check minor vs. major symmetry.** A root kept in a Go struct that is
     only traced via a `RecordTable` entry will NOT be traced on minor GC
     unless that record was marked dirty since the last GC. If a field can
     receive young refs without dirtying a record, either trace it
     unconditionally in `traceHeapRoots` / `traceJITRoots`, dirty the record on
     write, or use `TracedRef`.
   - **Keep `heap_inventory_test.go` up to date.** `TestHeapPointerInventory`
     reflects over core VM structs to catch untraced heap-ref fields; never
     suppress an entry without ensuring the field is actually traced or
     non-owning.
3. **Never keep an unrooted `heap.Ref` across `Runtime.Close()`.**
   Public handles use `*heap.RootCell` (`NewHostRoot`), which snapshots
   post-close identity/value data before the cage is unmapped.

---

## 5. Weak references, caches, and 2-color zombies

When writing a weak cache, feedback table, parked JIT entry, or weak sweeper:

- **Use `isLive` from the sweeper callback (`RegisterWeakSweeper`), never a
  raw header color check.** Major GC uses 2 alternating mark colors
  (`ColorOldA` / `ColorOldB`). An unmarked dead object sitting on a retained
  Immix line (kept alive by a live neighbor on the same 128-byte line) keeps
  its old color from the previous major GC. Two major cycles later, that stale
  color equals the new `liveColor`! `Heap.isLiveMajor` checks **both** the
  color **and** the line mark (`blkHdr.lineMarks[off>>lineShift] != 0`), so
  always ask the sweeper's `isLive(ref)` rather than inspecting `hdr.Color()`.
- **Check every reachable field of a Go-side cached struct during weak
  sweeping.** For example, a `*closure` held weakly in JIT feedback
  (`fb.cl`, `fb.inlined`, `fb.made`, `fb.linked`, `fb.regSeen`,
  `fb.regCallees`) owns `cl.realm`, `cl.closureCode.env`,
  `cl.closureCode.consts`, and `cl.upvalues`: if *any* of those is dead on a
  major GC, the entry must be invalidated or dropped (use `jitClosureDead`).
- **Invalidate caches keyed on recycled IDs.** `Atom` IDs and `shape` record
  IDs are reclaimed and reused across major GCs. Any negative or positive cache
  (such as `keyAtoms`) must validate against the table's monotonic version
  (`r.atoms.version()`) or be swept on major GC.
- **Minor GC must not let weak caches hold dead young refs.** Either trace
  caches strongly on minor GC (only sweeping weakly on major GC) or sweep dead
  young entries in the minor-GC weak pass so no dangling young `Ref` survives.

---

## 6. Slices, views, and raw pointers into the cage

- **Never keep a Go slice or `unsafe.Pointer` into the cage across an
  allocation.** A slice returned by `r.objElems(o)`, `r.objVals(o)`,
  `r.heap.FlatBytesView(s)`, or `r.heap.CachedUnits16View(s)` points directly
  into the engine-heap cage:
  - A backing store growth (`ObjEnsureElemsCap`, `ObjGrowProps`) replaces
    `Elems`/`Vals` with a new `ValueArray`.
  - A GC can collect and poison/reuse the backing store if the owner wasn't
    rooted or was detached.
  - Re-fetch `r.objElems(o)` / `r.heap.Ptr(ref)` after any operation that may
    allocate or grow.
- **Avoid Go 1.27 `unsafe.Add` hoisting hazards.** Never write `unsafe.Add`
  pointer arithmetic inside a loop guarded by a nil check where the compiler
  could hoist `nil + offset` into the loop preheader (`AGENTS.md`,
  `go run ./internal/cmd/hoistcheck`).
- **32-bit portability (`GOARCH=386`).** Never convert a `uint32` or `int64`
  length/offset directly to `int` without bounds checking first.

---

## 7. Strings (flat, cons, thin, slice, extern)

Engine-heap strings have 6 concrete kinds: `KindFlatASCIIString`,
`KindFlatUTF8String`, `KindConsString`, `KindThinString`, `KindSliceString`,
and `KindExternString`.

- **Always unwrap `KindThinString` in a loop** (or use `heap`'s helpers) when
  inspecting string kinds directly.
- **`KindSliceString` shares its parent's backing bytes and `Units16`.**
  - Always apply `ByteOffset` / `UnitOffset` when reading a slice string's
    bytes or UTF-16 code units.
  - `EnsureUnits16` / `Units16View` share the parent's `Units16` store at
    `UnitOffset` rather than re-decoding the parent; native `regexpgen`
    (`strUnits16PtrSub`) follows the same contract.
  - `AllocSliceString` flattens non-flat parents first and must pin `parent`
    across the subsequent copy allocation when copying short substrings.
- **`KindExternString` can be ASCII or UTF-8.** Never assume every flat ASCII
  string is `KindFlatASCIIString` (`hdr + 16`): `KindExternString` stores its
  bytes via a `KindRawArray` / Go-backed pointer, and `KindSliceString` points
  into its `Parent`.
- **Use `r.strGo` / `r.strFlatView` / `r.heap.CopyGo` appropriately.** Do not
  retain a zero-copy `unsafe.String` view over cage memory across a GC or
  beyond the lifetime of the pinned string.

---

## 8. Native handlers, baseline, and JIT code

Assembly and generated code (`nativegen`, `baseline`, `mir`, `regexpgen`,
`stringgen`) bypass Go's type system completely. Follow these extra rules:

- **Check register aliasing on every `emitDerefRef` / `refToPtr` / string
  helper.** Passing the same register as both destination and temporary (for
  example, `emitDerefRef(r2, r6, r2)` or clobbering `src` while reading
  `Parent`/`ByteOffset` of a `KindSliceString` or `KindExternString`) silently
  corrupts the dereferenced pointer on non-flat string paths that simple ASCII
  tests never hit. Always test native string/regexp paths with all 4 string
  representations: flat ASCII, slice of flat ASCII, extern ASCII, and UTF-8 /
  cons rope.
- **Every native write into a heap object needs the StickyImmix barrier.**
  - Property / upvalue / cell / object-field store: check `heapFlagLogged` on
    the owner; if 0, call `nativeRememberObj` (`callRememberObj`).
  - Dense `ValueArray` store: use `elemBarrier` (checks `FlagCarded` vs.
    `FlagLogged` and marks the card or logs the store).
  - Never skip barriers on `ColorYoung` assumptions unless the object was
    bump-allocated in the same uninterrupted native sequence with no
    intervening Go call or allocation.
- **Native bump allocation must respect `h.limit`, `h.cursor`, and header
  initialization.** Always initialize `Kind`, `Flags = ColorYoung | FlagLogged`,
  `Aux16`, `Aux32`, and all Ref fields before any point that can trigger GC or
  exit to Go.
- **Update `r.stackTop` and `SafepointMap` at every call that can allocate.**
  Every live tagged `Value` or raw `heap.Ref` in a JIT frame across a Go call
  or pool refill must be covered by either the active `ValueStack` range
  `[0, top)`, the frame's `SafepointMap` (`RegMask`, `RawRefMask`,
  `SpillLive`), or `abi.Context` / `jitState` root tracing.
- **Pool refills must pin the partially filled pool.** Any loop filling an
  `abi.ObjectPool` must set `r.jit.fillingPool = pool` and update `pool.Count`
  after each allocation so a GC triggered mid-refill traces the entries already
  placed in `pool.Refs[0:pool.Count]`.
- **Marking invariance still applies (`AGENTS.md`).** Native code must perform
  the same work whether Go's collector is marking or not
  (`TestJITSameWorkWhileMarking`).

---

## 9. Catching bugs early with heap stress and verification

The engine heap includes four environment flags designed specifically to turn
rare GC races into immediate, deterministic failures:

```sh
# 1. Collect on almost every allocation + poison swept lines (0xDEAD_B00F) + verify entire heap
QJS_GC_STRESS=1 QJS_HEAP_VERIFY=1 QJS_HEAP_POISON=1 go test -count=1 ./internal/vm -run TestYourFeature

# 2. Verify every minor GC against a full reachability check (catches missed write barriers immediately)
QJS_GC_VERIFY_MINOR=1 QJS_HEAP_POISON=1 go test -count=1 ./internal/vm -run TestYourFeature

# 3. Same checks with the JIT enabled (baseline + optimizing + string/regexp routines)
QJS_HEAP_VERIFY=1 QJS_HEAP_POISON=1 go test -tags quickjs_jit -count=1 ./internal/vm -run TestYourFeature

# 4. Run with QJS_NONATIVE=1 to exercise the Go handler table path too
QJS_NONATIVE=1 QJS_HEAP_VERIFY=1 QJS_HEAP_POISON=1 go test -count=1 ./internal/vm -run TestYourFeature
```

### What each flag catches

- **`QJS_GC_STRESS=1`**: forces frequent minor/major collections so missing
  `HandleScope` pins fail immediately instead of once in 100,000 tests.
- **`QJS_HEAP_POISON=1`**: fills swept Immix lines with `0xDEAD_B00F`
  (`kind=15, flags=0xb0`), turning use-after-free reads into instant
  `VerifyHeap` panics instead of silent corruption.
- **`QJS_HEAP_VERIFY=1`**: walks every root and live object after every GC to
  verify every `Ref` points to a valid, live, marked object on a marked line.
- **`QJS_GC_VERIFY_MINOR=1`**: cross-checks minor GC's remembered set against
  full-heap reachability to pinpoint missing `ObjectBarrier` / `StoreElem` /
  `StoreElemRange` calls.

When writing a regression test for a heap bug, enable per-runtime checks with
`r.heap.SetDebugChecks(stress, poison, verifyHeap, verifyMinor)` (or construct
a `heap.Heap` with `heap.Config{Stress: true, Poison: true, VerifyHeap: true}`,
or trigger `r.heap.CollectMinor()` / `r.heap.CollectMajor()` directly between
allocation and use) so the test fails reliably in parallel without touching
process-wide environment variables.

---

## 10. Pre-commit checklist

Before landing any change in `internal/vm` or the JIT:

1. **Locals:** Is every `Value`/`Object`/`String`/`[]Value` held across any
   allocation or JS call pinned in a `HandleScope`?
2. **Outputs:** If a function makes 2+ allocations, is the first object pinned
   across the second?
3. **Barriers:** Does every write to an existing object, `ValueArray`,
   `PropStore`, `Cell`, or extern Go struct go through a barrier helper
   (`storeProp`, `storeElem`, `StoreElemRange`, `ObjectBarrier`, `TracedRef`)?
4. **Go structs:** Does every new or modified Go struct holding heap refs
   implement `TracePayload` (or get traced in `traceHeapRoots` /
   `traceJITRoots`)?
5. **Weak caches:** Does every weak sweep use the sweeper's `isLive(ref)`
   (never raw header color) and check all transitive heap refs?
6. **Views:** Is any slice/pointer into the cage (`objElems`, `objVals`,
   `FlatBytesView`) discarded before the next allocation or growth?
7. **Strings:** Do native/JIT string paths handle `KindFlatASCIIString`,
   `KindFlatUTF8String`, `KindSliceString`, `KindExternString`,
   `KindConsString`, and `KindThinString` without register aliasing?
8. **Verification:** Did the targeted tests pass under
   `QJS_GC_STRESS=1 QJS_HEAP_VERIFY=1 QJS_HEAP_POISON=1` and
   `QJS_GC_VERIFY_MINOR=1`, both plain and with `-tags quickjs_jit`?
