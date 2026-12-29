package vm

import (
	"strconv"
	"strings"
	"unicode/utf8"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/allocsize"
	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// V8 .heapsnapshot format constants.
// Node types match snapshot.meta.node_types[0].
const (
	hsNodeHidden       = 0
	hsNodeArray        = 1
	hsNodeString       = 2
	hsNodeObject       = 3
	hsNodeCode         = 4
	hsNodeClosure      = 5
	hsNodeRegexp       = 6
	hsNodeNumber       = 7
	hsNodeNative       = 8
	hsNodeSynthetic    = 9
	hsNodeConcatString = 10
	hsNodeSlicedString = 11
	hsNodeSymbol       = 12
	hsNodeBigInt       = 13
)

// Edge types match snapshot.meta.edge_types[0].
const (
	hsEdgeContext  = 0
	hsEdgeElement  = 1
	hsEdgeProperty = 2
	hsEdgeInternal = 3
	hsEdgeHidden   = 4
	hsEdgeShortcut = 5
	hsEdgeWeak     = 6
)

const (
	hsNodeFields    = 6 // type, name, id, self_size, edge_count, trace_node_id
	hsEdgeFields    = 3 // type, name_or_index, to_node
	hsChunkTarget   = 64 << 10
	hsMaxStrPreview = 128
	hsMaxFlatCopy   = 4096
)

type hsNode struct {
	_         [0]func()
	typ       int
	nameIdx   int
	id        uint64
	selfSize  uint64
	edgeStart int
	edgeCount int
}

type hsEdge struct {
	_         [0]func()
	typ       int
	nameOrIdx int
	toNodeIdx int
}

type heapSnapshotBuilder struct {
	rt              *Runtime
	h               *heap.Heap
	nodes           []hsNode
	edges           []hsEdge
	nodeEdges       [][]hsEdge
	strings         []string
	strIdx          map[string]int
	refToNode       map[heap.Ref]int
	work            []heap.Ref
	idToRef         map[uint64]heap.Ref
	refToID         map[heap.Ref]uint64
	nextSynthID     uint64
	globalIdx       int
	builtinsIdx     int
	hostN           int
	biN             int
	seenBuiltins    map[heap.Ref]bool
	constructorAtom Atom
	constructorOK   bool
}

func newHeapSnapshotBuilder(r *Runtime) *heapSnapshotBuilder {
	b := &heapSnapshotBuilder{
		rt:          r,
		h:           r.heap,
		strings:     []string{""},
		strIdx:      map[string]int{"": 0},
		refToNode:   make(map[heap.Ref]int),
		idToRef:     make(map[uint64]heap.Ref),
		refToID:     make(map[heap.Ref]uint64),
		nextSynthID: 2, // even IDs for synthetic nodes; odd IDs for heap Refs
	}
	return b
}

func (b *heapSnapshotBuilder) str(s string) int {
	if i, ok := b.strIdx[s]; ok {
		return i
	}
	i := len(b.strings)
	b.strings = append(b.strings, s)
	b.strIdx[s] = i
	return i
}

func (b *heapSnapshotBuilder) addSynthNode(typ int, name string) int {
	id := b.nextSynthID
	b.nextSynthID += 2
	idx := len(b.nodes)
	b.nodes = append(b.nodes, hsNode{
		typ:     typ,
		nameIdx: b.str(name),
		id:      id,
	})
	b.nodeEdges = append(b.nodeEdges, nil)
	return idx
}

func (b *heapSnapshotBuilder) idForRef(ref heap.Ref) uint64 {
	if id, ok := b.h.ProfileObjectID(ref); ok {
		return id
	}
	// Immix is non-moving, so (ref << 1) | 1 is stable and unique across snapshots.
	return (uint64(ref) << 1) | 1
}

func (b *heapSnapshotBuilder) ensureRefNode(ref heap.Ref) int {
	if ref == heap.RefNull {
		return -1
	}
	if idx, ok := b.refToNode[ref]; ok {
		return idx
	}
	id := b.idForRef(ref)
	idx := len(b.nodes)
	b.refToNode[ref] = idx
	b.idToRef[id] = ref
	b.refToID[ref] = id
	b.nodes = append(b.nodes, hsNode{
		typ: hsNodeObject,
		id:  id,
	})
	b.nodeEdges = append(b.nodeEdges, nil)
	b.work = append(b.work, ref)
	return idx
}

func (b *heapSnapshotBuilder) addEdge(fromIdx, edgeType, nameOrIdx, toIdx int) {
	if fromIdx < 0 || toIdx < 0 {
		return
	}
	b.nodeEdges[fromIdx] = append(b.nodeEdges[fromIdx], hsEdge{
		typ:       edgeType,
		nameOrIdx: nameOrIdx,
		toNodeIdx: toIdx,
	})
}

func (b *heapSnapshotBuilder) addRefEdge(fromIdx, edgeType int, name string, ref heap.Ref) {
	if ref == heap.RefNull {
		return
	}
	toIdx := b.ensureRefNode(ref)
	if toIdx < 0 {
		return
	}
	if edgeType == hsEdgeElement {
		idx, err := strconv.Atoi(name)
		if err == nil && idx >= 0 {
			b.addEdge(fromIdx, edgeType, idx, toIdx)
			return
		}
	}
	b.addEdge(fromIdx, edgeType, b.str(name), toIdx)
}

func (b *heapSnapshotBuilder) addElemEdge(fromIdx int, index int, ref heap.Ref) {
	if ref == heap.RefNull {
		return
	}
	toIdx := b.ensureRefNode(ref)
	if toIdx >= 0 {
		b.addEdge(fromIdx, hsEdgeElement, index, toIdx)
	}
}

func valRef(v Value) heap.Ref {
	return heap.Value(v).Ref()
}

func (b *heapSnapshotBuilder) addValEdge(fromIdx, edgeType int, name string, val Value) {
	if !val.IsHeapRef() {
		return
	}
	b.addRefEdge(fromIdx, edgeType, name, valRef(val))
}

func (b *heapSnapshotBuilder) addValElemEdge(fromIdx int, index int, val Value) {
	if !val.IsHeapRef() {
		return
	}
	b.addElemEdge(fromIdx, index, valRef(val))
}

func (b *heapSnapshotBuilder) visitRoots() {
	r := b.rt
	// Node 0 MUST be "(GC roots)" in V8's .heapsnapshot format.
	rootIdx := b.addSynthNode(hsNodeSynthetic, "(GC roots)")
	globalIdx := b.addSynthNode(hsNodeSynthetic, "(Global handles)")
	builtinsIdx := b.addSynthNode(hsNodeSynthetic, "(Builtins)")
	stackIdx := b.addSynthNode(hsNodeSynthetic, "(Stack)")
	symbolsIdx := b.addSynthNode(hsNodeSynthetic, "(Symbols)")
	jobsIdx := b.addSynthNode(hsNodeSynthetic, "(Jobs)")

	b.addEdge(rootIdx, hsEdgeInternal, b.str("(Global handles)"), globalIdx)
	b.addEdge(rootIdx, hsEdgeInternal, b.str("(Builtins)"), builtinsIdx)
	b.addEdge(rootIdx, hsEdgeInternal, b.str("(Stack)"), stackIdx)
	b.addEdge(rootIdx, hsEdgeInternal, b.str("(Symbols)"), symbolsIdx)
	b.addEdge(rootIdx, hsEdgeInternal, b.str("(Jobs)"), jobsIdx)

	// Globals and realm roots.
	if r.Realm != nil {
		if r.Realm.global != 0 {
			b.addRefEdge(globalIdx, hsEdgeProperty, "globalThis", heap.Ref(r.Realm.global))
		}
		if r.Realm.globalLex != 0 {
			b.addRefEdge(globalIdx, hsEdgeInternal, "globalLex", heap.Ref(r.Realm.globalLex))
		}
	}
	if r.mainRealm != nil && r.mainRealm != r.Realm {
		if r.mainRealm.global != 0 {
			b.addRefEdge(globalIdx, hsEdgeProperty, "mainGlobal", heap.Ref(r.mainRealm.global))
		}
	}
	// Host-held quickjs.Value roots.
	b.globalIdx = globalIdx
	b.builtinsIdx = builtinsIdx
	b.hostN = 0
	b.biN = 0
	b.seenBuiltins = make(map[heap.Ref]bool)
	b.constructorAtom, b.constructorOK = r.atoms.find("constructor")
	b.h.ForEachHostRoot(b.onHostRoot)

	// Realm prototypes/builtins and remaining strong VM roots via Probe.
	v := b.h.Probe(b.onBuiltinProbe)
	r.traceHeapRoots(v)

	// Active JS stack frames.
	for i := 0; i < r.frameDepth; i++ {
		f := r.frameAt(i)
		if f.callee != 0 {
			b.addRefEdge(stackIdx, hsEdgeInternal, "callee_"+strconv.Itoa(i), heap.Ref(f.callee))
		}
		if f.this.IsHeapRef() {
			b.addValEdge(stackIdx, hsEdgeInternal, "this_"+strconv.Itoa(i), f.this)
		}
	}

	// Well-known symbols.
	wk := &r.wellKnown
	symIdx := 0
	for _, sym := range [...]Symbol{
		wk.iterator, wk.asyncIterator, wk.hasInstance, wk.toPrimitive,
		wk.toStringTag, wk.species, wk.isConcatSpreadable, wk.unscopables,
		wk.match, wk.matchAll, wk.replace, wk.search, wk.split,
		wk.dispose, wk.asyncDispose,
	} {
		if sym != 0 {
			b.addElemEdge(symbolsIdx, symIdx, heap.Ref(sym))
			symIdx++
		}
	}
	for _, sym := range r.symbolRegistry {
		if sym != 0 {
			b.addElemEdge(symbolsIdx, symIdx, heap.Ref(sym))
			symIdx++
		}
	}

	// Active microtask jobs.
	jobN := 0
	for i := r.jobHead; i < len(r.microtasks); i++ {
		j := r.microtasks[i]
		if j.obj != 0 {
			b.addElemEdge(jobsIdx, jobN, heap.Ref(j.obj))
			jobN++
		}
		for _, val := range [...]Value{j.ctx, j.value, j.val1} {
			if val.IsHeapRef() {
				b.addElemEdge(jobsIdx, jobN, valRef(val))
				jobN++
			}
		}
	}
}

func (b *heapSnapshotBuilder) onHostRoot(val heap.Value) {
	if val.IsHeapRef() {
		b.addRefEdge(b.globalIdx, hsEdgeElement, strconv.Itoa(b.hostN), val.Ref())
		b.hostN++
	}
}

func (b *heapSnapshotBuilder) onBuiltinProbe(ref heap.Ref) {
	if ref == heap.RefNull || b.seenBuiltins[ref] {
		return
	}
	b.seenBuiltins[ref] = true
	if _, already := b.refToNode[ref]; already {
		return
	}
	b.addElemEdge(b.builtinsIdx, b.biN, ref)
	b.biN++
}

// snapshotClassName reads an object's prototype chain for a data property
// named "constructor" directly via shape slots without calling currentDescriptor
// (which has a module-namespace branch that rootcheck flags as calling JS).
func (b *heapSnapshotBuilder) snapshotClassName(o Object) string {
	r := b.rt
	if r.objClass(o) == ClassProxy {
		return "Proxy"
	}
	if !b.constructorOK {
		return "Object"
	}
	for p := o; p != 0; p = r.objProto(p) {
		if r.proxyOf(p) != nil {
			break
		}
		sh := r.objShape(p)
		if sh == nil {
			continue
		}
		idx := sh.find(len(sh.keys), b.constructorAtom)
		if idx < 0 {
			continue
		}
		prop := r.objPropAt(p, int32(idx))
		if prop.isAccessor() || !prop.value.IsObject() {
			continue
		}
		if fd := r.objFn(prop.value.Object()); fd != nil {
			if name := fd.nameOr(""); name != "" {
				return name
			}
		}
	}
	return "Object"
}

func (b *heapSnapshotBuilder) processQueue(onProgress func(done, total int, finished bool)) {
	for i := 0; i < len(b.work); i++ {
		ref := b.work[i]
		nodeIdx := b.refToNode[ref]
		b.inspectNode(nodeIdx, ref)
		if onProgress != nil && (i&1023 == 0 || i+1 == len(b.work)) {
			onProgress(i+1, len(b.work), false)
		}
	}
}

func (b *heapSnapshotBuilder) inspectNode(nodeIdx int, ref heap.Ref) {
	r := b.rt
	h := b.h
	hdr := h.Header(ref)
	node := &b.nodes[nodeIdx]
	node.selfSize = h.AllocSize(ref)

	switch hdr.Kind {
	case heap.KindFunction:
		o := Object(ref)
		node.typ = hsNodeClosure
		name := "(anonymous)"
		if fd := r.objFn(o); fd != nil {
			if n := fd.nameOr(""); n != "" {
				name = n
			}
		}
		node.nameIdx = b.str(name)
		b.inspectObjectEdges(nodeIdx, o, r.objClass(o))
		// Upvalue captures.
		for ci, uv := range r.captures(o) {
			if uv != 0 {
				b.addRefEdge(nodeIdx, hsEdgeContext, "capture_"+strconv.Itoa(ci), heap.Ref(uv))
			}
		}

	case heap.KindFlatASCIIString, heap.KindFlatUTF8String:
		node.typ = hsNodeString
		_, byteLen, _ := h.StringMeta(ref)
		if byteLen <= hsMaxFlatCopy {
			s := r.strGo(String(ref))
			node.nameIdx = b.str(truncateUTF8(s, hsMaxStrPreview))
		} else {
			node.nameIdx = b.str("(string len=" + strconv.FormatUint(uint64(byteLen), 10) + ")")
		}

	case heap.KindExternString:
		node.typ = hsNodeString
		_, byteLen, _ := h.StringMeta(ref)
		es := (*heap.ExternStringObj)(h.Ptr(ref))
		node.selfSize += uint64(byteLen)
		if byteLen <= hsMaxFlatCopy {
			s := r.strGo(String(ref))
			node.nameIdx = b.str(truncateUTF8(s, hsMaxStrPreview))
		} else {
			node.nameIdx = b.str("(extern string len=" + strconv.FormatUint(uint64(byteLen), 10) + ")")
		}
		if es.Units16 != heap.RefNull {
			b.addRefEdge(nodeIdx, hsEdgeInternal, "units16", es.Units16)
		}

	case heap.KindConsString, heap.KindThinString:
		node.typ = hsNodeConcatString
		_, byteLen, _ := h.StringMeta(ref)
		node.nameIdx = b.str("(concat len=" + strconv.FormatUint(uint64(byteLen), 10) + ")")
		cs := (*heap.ConsStringObj)(h.Ptr(ref))
		if cs.Left != heap.RefNull {
			b.addRefEdge(nodeIdx, hsEdgeInternal, "first", cs.Left)
		}
		if cs.Right != heap.RefNull {
			b.addRefEdge(nodeIdx, hsEdgeInternal, "second", cs.Right)
		}

	case heap.KindSliceString:
		node.typ = hsNodeSlicedString
		_, byteLen, _ := h.StringMeta(ref)
		node.nameIdx = b.str("(slice len=" + strconv.FormatUint(uint64(byteLen), 10) + ")")
		ss := (*heap.SliceStringObj)(h.Ptr(ref))
		if ss.Parent != heap.RefNull {
			b.addRefEdge(nodeIdx, hsEdgeInternal, "parent", ss.Parent)
		}
		if ss.Units16 != heap.RefNull {
			b.addRefEdge(nodeIdx, hsEdgeInternal, "units16", ss.Units16)
		}

	case heap.KindCell:
		node.typ = hsNodeHidden
		node.nameIdx = b.str("(cell)")
		ch := h.CellHeader(ref)
		if ch.Aux16&heap.CellOpen == 0 && ch.Value.IsHeapRef() {
			b.addRefEdge(nodeIdx, hsEdgeInternal, "value", ch.Value.Ref())
		}

	case heap.KindSymbol:
		node.typ = hsNodeSymbol
		node.nameIdx = b.str(r.symbolString(Symbol(ref)))

	case heap.KindHeapBigInt:
		node.typ = hsNodeBigInt
		node.nameIdx = b.str("(bigint)")

	case heap.KindValueArray, heap.KindPropStore:
		node.typ = hsNodeArray
		if hdr.Kind == heap.KindPropStore {
			node.nameIdx = b.str("(properties)")
		} else {
			node.nameIdx = b.str("(elements)")
		}
		va := h.ValueArrayHeader(ref)
		base := unsafe.Add(h.Ptr(ref), heap.ValueArrayHdrSize)
		for i := uint32(0); i < va.InitLen; i++ {
			v := Value(*(*heap.Value)(unsafe.Add(base, uintptr(i)*heap.ValueSize)))
			if v.IsHeapRef() {
				b.addElemEdge(nodeIdx, int(i), valRef(v))
			}
		}

	case heap.KindEphemeronTable:
		node.typ = hsNodeHidden
		node.nameIdx = b.str("(ephemeron table)")
		va := h.ValueArrayHeader(ref)
		pairs := va.InitLen / 2
		for i := uint32(0); i < pairs; i++ {
			k := Value(*h.ValueArraySlotPtr(ref, 2*i))
			if k.sameBits(Undefined) || k.sameBits(deletedKey) {
				continue
			}
			// Weak edges so DevTools does not treat WeakMap/WeakSet keys as strong retainers.
			if k.IsHeapRef() {
				b.addRefEdge(nodeIdx, hsEdgeWeak, "key_"+strconv.FormatUint(uint64(i), 10), valRef(k))
			}
			val := Value(*h.ValueArraySlotPtr(ref, 2*i+1))
			if val.IsHeapRef() {
				b.addRefEdge(nodeIdx, hsEdgeWeak, "val_"+strconv.FormatUint(uint64(i), 10), valRef(val))
			}
		}

	case heap.KindRawArray:
		node.typ = hsNodeArray
		node.nameIdx = b.str("(raw array)")

	case heap.KindAccessor:
		node.typ = hsNodeHidden
		node.nameIdx = b.str("(accessor)")
		acc := (*heap.AccessorObj)(h.Ptr(ref))
		if acc.Getter != heap.RefNull {
			b.addRefEdge(nodeIdx, hsEdgeInternal, "get", acc.Getter)
		}
		if acc.Setter != heap.RefNull {
			b.addRefEdge(nodeIdx, hsEdgeInternal, "set", acc.Setter)
		}

	default:
		if hdr.Kind < 64 {
			// Kinds 0..63 are JS objects (Kind holds the object's Class).
			o := Object(ref)
			cls := r.objClass(o)
			switch cls {
			case ClassArray:
				node.typ = hsNodeArray
				node.nameIdx = b.str("Array")
			case ClassRegExp:
				node.typ = hsNodeRegexp
				name := "RegExp"
				if rd, ok := r.objData(o).(*regexpData); ok && rd != nil && rd.re != nil {
					if p := rd.re.Source(); len(p) <= hsMaxStrPreview {
						name = "/" + p + "/"
					}
				}
				node.nameIdx = b.str(name)
			default:
				node.typ = hsNodeObject
				node.nameIdx = b.str(b.snapshotClassName(o))
			}
			b.inspectObjectEdges(nodeIdx, o, cls)
			return
		}
		node.typ = hsNodeHidden
		node.nameIdx = b.str("(internal)")
	}
}

func (b *heapSnapshotBuilder) inspectObjectEdges(nodeIdx int, o Object, cls Class) {
	r := b.rt
	// Prototype link.
	if proto := r.objProto(o); proto != 0 {
		b.addRefEdge(nodeIdx, hsEdgeInternal, "__proto__", heap.Ref(proto))
	}
	// Own named properties from shape.
	if sh := r.objShape(o); sh != nil {
		for i, pk := range sh.keys {
			p := r.objPropAt(o, int32(i))
			name := r.atoms.name(pk.key)
			if r.atoms.IsSymbol(pk.key) {
				name = r.symbolString(r.atoms.symbol(pk.key))
			}
			if p.isAccessor() {
				if g, s, ok := r.accessorOf(p.value); ok {
					if g != 0 {
						b.addRefEdge(nodeIdx, hsEdgeInternal, "get "+name, heap.Ref(g))
					}
					if s != 0 {
						b.addRefEdge(nodeIdx, hsEdgeInternal, "set "+name, heap.Ref(s))
					}
				}
			} else if p.value.IsHeapRef() {
				b.addValEdge(nodeIdx, hsEdgeProperty, name, p.value)
			}
		}
	}
	// Dense elements.
	if elems := r.objElems(o); len(elems) > 0 {
		for i, v := range elems {
			if v.IsHeapRef() {
				b.addValElemEdge(nodeIdx, i, v)
			}
		}
	}
	// External Go-heap payloads and internal edges.
	data := r.objData(o)
	if data == nil {
		return
	}
	node := &b.nodes[nodeIdx]
	switch d := data.(type) {
	case *arrayBufferData:
		if d != nil {
			node.selfSize += uint64(unsafe.Sizeof(*d)) + uint64(cap(d.bytes))
		}
	case *typedArrayData:
		if d != nil {
			node.selfSize += uint64(unsafe.Sizeof(*d))
			if d.buffer != 0 {
				b.addRefEdge(nodeIdx, hsEdgeInternal, "buffer", heap.Ref(d.buffer))
			}
		}
	case *dataViewData:
		if d != nil {
			node.selfSize += uint64(unsafe.Sizeof(*d))
			if d.buffer != 0 {
				b.addRefEdge(nodeIdx, hsEdgeInternal, "buffer", heap.Ref(d.buffer))
			}
		}
	case *jsMap:
		if d != nil {
			node.selfSize += uint64(unsafe.Sizeof(*d))
			if cap(d.index) > 0 {
				node.selfSize += uint64(allocsize.Of(cap(d.index) * int(unsafe.Sizeof(mapSlot{}))))
			}
			if cap(d.seqs) > 0 {
				node.selfSize += uint64(allocsize.Of(cap(d.seqs) * 8))
			}
			if d.entriesRef != heap.RefNull {
				b.addRefEdge(nodeIdx, hsEdgeInternal, "table", d.entriesRef)
			}
		}
	case *weakMap:
		if d != nil {
			node.selfSize += uint64(unsafe.Sizeof(*d))
			if d.tbl != heap.RefNull {
				b.addRefEdge(nodeIdx, hsEdgeInternal, "table", d.tbl)
			}
		}
	case *weakSet:
		if d != nil {
			node.selfSize += uint64(unsafe.Sizeof(*d))
			if d.m.tbl != heap.RefNull {
				b.addRefEdge(nodeIdx, hsEdgeInternal, "table", d.m.tbl)
			}
		}
	case *weakRefData:
		if d != nil {
			node.selfSize += uint64(unsafe.Sizeof(*d))
			if d.target.IsHeapRef() {
				b.addValEdge(nodeIdx, hsEdgeWeak, "target", d.target)
			}
		}
	case *finalizationData:
		if d != nil {
			node.selfSize += uint64(unsafe.Sizeof(*d)) + uint64(cap(d.cells))*uint64(unsafe.Sizeof((*finalizationCell)(nil)))
			b.addValEdge(nodeIdx, hsEdgeInternal, "cleanup", d.cleanup)
			for ci, c := range d.cells {
				if c == nil || c.unregistered {
					continue
				}
				b.addValEdge(nodeIdx, hsEdgeInternal, "held_"+strconv.Itoa(ci), c.held)
				if c.target.IsHeapRef() {
					b.addValEdge(nodeIdx, hsEdgeWeak, "target_"+strconv.Itoa(ci), c.target)
				}
			}
		}
	case *promiseData:
		if d != nil {
			node.selfSize += uint64(unsafe.Sizeof(*d))
			if d.value.IsHeapRef() {
				b.addValEdge(nodeIdx, hsEdgeInternal, "result", d.value)
			}
		}
	case *proxyData:
		if d != nil {
			node.selfSize += uint64(unsafe.Sizeof(*d))
			if d.target != 0 {
				b.addRefEdge(nodeIdx, hsEdgeInternal, "target", heap.Ref(d.target))
			}
			if d.handler != 0 {
				b.addRefEdge(nodeIdx, hsEdgeInternal, "handler", heap.Ref(d.handler))
			}
		}
	case *stringBox:
		if d != nil && d.s != 0 {
			b.addRefEdge(nodeIdx, hsEdgeInternal, "primitive_value", heap.Ref(d.s))
		}
	case *bigIntBox:
		if d != nil && d.v.isHeapBig() {
			b.addRefEdge(nodeIdx, hsEdgeInternal, "primitive_value", heap.Ref(d.v.heapBigInt()))
		}
	}
	_ = cls
}

func (b *heapSnapshotBuilder) flattenEdges() {
	total := 0
	for i := range b.nodeEdges {
		total += len(b.nodeEdges[i])
	}
	b.edges = make([]hsEdge, 0, total)
	for i := range b.nodes {
		b.nodes[i].edgeStart = len(b.edges)
		b.nodes[i].edgeCount = len(b.nodeEdges[i])
		b.edges = append(b.edges, b.nodeEdges[i]...)
		b.nodeEdges[i] = nil
	}
}

func writeHeapSnapshotJSON(nodes []hsNode, edges []hsEdge, strs []string, onChunk func(string)) {
	var sb strings.Builder
	flush := func(force bool) {
		if sb.Len() == 0 {
			return
		}
		if force || sb.Len() >= hsChunkTarget {
			onChunk(sb.String())
			sb.Reset()
		}
	}
	sb.WriteString(`{"snapshot":{"meta":{"node_fields":["type","name","id","self_size","edge_count","trace_node_id"],"node_types":[["hidden","array","string","object","code","closure","regexp","number","native","synthetic","concatenated string","sliced string","symbol","bigint"],"string","number","number","number","number"],"edge_fields":["type","name_or_index","to_node"],"edge_types":[["context","element","property","internal","hidden","shortcut","weak"],"string_or_number","node"],"trace_function_info_fields":["function_id","name","script_name","script_id","line","column"],"trace_node_fields":["id","function_info_index","count","size","children"],"sample_fields":["timestamp_us","last_assigned_id"],"location_fields":["object_index","script_id","line","column"]},"node_count":`)
	sb.WriteString(strconv.Itoa(len(nodes)))
	sb.WriteString(`,"edge_count":`)
	sb.WriteString(strconv.Itoa(len(edges)))
	sb.WriteString(`,"trace_function_count":0},"nodes":[`)
	for i, n := range nodes {
		if i > 0 {
			sb.WriteByte(',')
		}
		sb.WriteString(strconv.Itoa(n.typ))
		sb.WriteByte(',')
		sb.WriteString(strconv.Itoa(n.nameIdx))
		sb.WriteByte(',')
		sb.WriteString(strconv.FormatUint(n.id, 10))
		sb.WriteByte(',')
		sb.WriteString(strconv.FormatUint(n.selfSize, 10))
		sb.WriteByte(',')
		sb.WriteString(strconv.Itoa(n.edgeCount))
		sb.WriteString(",0")
		flush(false)
	}
	sb.WriteString(`],"edges":[`)
	for i, e := range edges {
		if i > 0 {
			sb.WriteByte(',')
		}
		sb.WriteString(strconv.Itoa(e.typ))
		sb.WriteByte(',')
		sb.WriteString(strconv.Itoa(e.nameOrIdx))
		sb.WriteByte(',')
		sb.WriteString(strconv.Itoa(e.toNodeIdx * hsNodeFields))
		flush(false)
	}
	sb.WriteString(`],"trace_function_infos":[],"trace_tree":[],"samples":[],"locations":[],"strings":[`)
	for i, s := range strs {
		if i > 0 {
			sb.WriteByte(',')
		}
		writeJSONString(&sb, s)
		flush(false)
	}
	sb.WriteString(`]}`)
	flush(true)
}

// writeJSONString writes s as a JSON-quoted string without importing encoding/json
// inside internal/vm.
func writeJSONString(sb *strings.Builder, s string) {
	const hex = "0123456789abcdef"
	sb.WriteByte('"')
	start := 0
	for i := 0; i < len(s); {
		b := s[i]
		if b < utf8.RuneSelf {
			if b >= 0x20 && b != '"' && b != '\\' {
				i++
				continue
			}
			if start < i {
				sb.WriteString(s[start:i])
			}
			switch b {
			case '"':
				sb.WriteString(`\"`)
			case '\\':
				sb.WriteString(`\\`)
			case '\b':
				sb.WriteString(`\b`)
			case '\f':
				sb.WriteString(`\f`)
			case '\n':
				sb.WriteString(`\n`)
			case '\r':
				sb.WriteString(`\r`)
			case '\t':
				sb.WriteString(`\t`)
			default:
				sb.WriteString(`\u00`)
				sb.WriteByte(hex[b>>4])
				sb.WriteByte(hex[b&0xf])
			}
			i++
			start = i
			continue
		}
		_, size := utf8.DecodeRuneInString(s[i:])
		if size == 1 {
			if start < i {
				sb.WriteString(s[start:i])
			}
			sb.WriteString(`\ufffd`)
			i++
			start = i
			continue
		}
		i += size
	}
	if start < len(s) {
		sb.WriteString(s[start:])
	}
	sb.WriteByte('"')
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	i := maxBytes
	for i > 0 && !utf8.RuneStart(s[i]) {
		i--
	}
	return s[:i]
}

// TakeHeapSnapshot performs a major GC and streams a V8-compatible
// .heapsnapshot JSON representation of the runtime's live engine heap to
// onChunk. It is zero-cost when not called.
func (r *Runtime) TakeHeapSnapshot(onChunk func(string), onProgress func(done, total int, finished bool)) {
	if r == nil || r.heap == nil || r.heapClosed || onChunk == nil {
		return
	}
	r.GC()
	r.heap.EnterNoGC()
	b := newHeapSnapshotBuilder(r)
	b.visitRoots()
	b.processQueue(onProgress)
	b.flattenEdges()

	ps := r.ensureHeapProfile()
	ps.snapshotRefs = b.idToRef
	ps.snapshotIDs = b.refToID
	if !ps.snapshotSweptReg {
		ps.snapshotSweptReg = true
		r.heap.RegisterWeakSweeper(r.sweepHeapSnapshotRefs)
	}
	// Copy pure-Go slices before releasing b and invoking external callbacks.
	nodes, edges, strs := b.nodes, b.edges, b.strings
	r.heap.LeaveNoGC()

	if onProgress != nil {
		onProgress(len(nodes), len(nodes), true)
	}
	writeHeapSnapshotJSON(nodes, edges, strs, onChunk)
}

// sweepHeapSnapshotRefs drops dead Refs from the last heap snapshot's ID map
// during minor and major collections so HeapObjectByID never returns a freed Ref.
func (r *Runtime) sweepHeapSnapshotRefs(_ bool, isLive func(heap.Ref) bool) {
	ps := r.heapProf
	if ps == nil || ps.snapshotRefs == nil {
		return
	}
	for id, ref := range ps.snapshotRefs {
		if !isLive(ref) {
			delete(ps.snapshotRefs, id)
			delete(ps.snapshotIDs, ref)
		}
	}
}

// HeapObjectByID resolves a CDP heapSnapshotObjectId from the last snapshot
// (or active tracking session) if the referenced object is still alive.
func (r *Runtime) HeapObjectByID(id uint64) (Object, bool) {
	if r == nil || r.heap == nil || r.heapClosed || r.heapProf == nil {
		return 0, false
	}
	ref, ok := r.heapProf.snapshotRefs[id]
	if !ok || ref == heap.RefNull {
		return 0, false
	}
	hdr := r.heap.Header(ref)
	if hdr.Kind < 64 {
		return Object(ref), true
	}
	return 0, false
}

// HeapObjectID returns the heapSnapshotObjectId for o if known from the active
// tracker or the last snapshot.
func (r *Runtime) HeapObjectID(o Object) (uint64, bool) {
	if r == nil || r.heap == nil || r.heapClosed || o == 0 {
		return 0, false
	}
	ref := heap.Ref(o)
	if id, ok := r.heap.ProfileObjectID(ref); ok {
		return id, true
	}
	if r.heapProf != nil && r.heapProf.snapshotIDs != nil {
		if id, ok := r.heapProf.snapshotIDs[ref]; ok {
			return id, true
		}
	}
	return 0, false
}
