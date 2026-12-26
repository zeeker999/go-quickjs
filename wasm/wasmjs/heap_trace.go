//go:build quickjs_wasm

package wasmjs

import (
	"github.com/go-quickjs/go-quickjs/internal/heap"
	"github.com/go-quickjs/go-quickjs/internal/vm"
)

// wasmJSRoot holds a JS engine-heap value stored inside a WebAssembly
// externref / hostref together with its HostRoot cell so StickyImmix GC
// keeps the JS value alive for as long as Wasm holds the reference.
type wasmJSRoot struct {
	val  vm.Value
	cell *heap.RootCell
}

// TracePayload traces the cached buffer on a WebAssembly.Memory payload.
func (d *memoryData) TracePayload(v *heap.Visitor) {
	if d != nil {
		v.VisitValue(d.buf.HeapValue())
	}
}

// TracePayload traces the exports object on a WebAssembly.Instance payload.
func (d *instanceData) TracePayload(v *heap.Visitor) {
	if d != nil && d.exports != 0 {
		v.VisitRef(heap.Ref(d.exports))
	}
}

// TracePayload traces the wrapped JS function on a WebAssembly.Suspending payload.
func (d *suspendingData) TracePayload(v *heap.Visitor) {
	if d != nil {
		v.VisitValue(d.fn.HeapValue())
	}
}

// TracePayload traces the runtime's WebAssembly namespace, prototypes, cached
// helper functions, and ESM instance map from the slot attached to r.Global().
func (inst *installation) TracePayload(v *heap.Visitor) {
	if inst == nil {
		return
	}
	a := inst.built
	if a == nil {
		return
	}
	visitObj := func(o vm.Object) {
		if o != 0 {
			v.VisitRef(heap.Ref(o))
		}
	}
	visitObj(a.ns)
	visitObj(a.moduleProto)
	visitObj(a.instanceProto)
	visitObj(a.memoryProto)
	visitObj(a.tableProto)
	visitObj(a.globalProto)
	visitObj(a.tagProto)
	visitObj(a.exceptionProto)
	visitObj(a.suspendingProto)
	visitObj(a.compileErrorProto)
	visitObj(a.linkErrorProto)
	visitObj(a.runtimeErrorProto)
	visitObj(a.suspendErrorProto)
	visitObj(a.jsTagObj)
	v.VisitValue(a.proxy.HeapValue())
	visitObj(a.objectProto)
	v.VisitValue(a.objectAssign.HeapValue())
	visitObj(a.opaque)
	v.VisitValue(a.streamFn.HeapValue())
	v.VisitValue(a.streamThen.HeapValue())
	for k, val := range a.esmInstances {
		visitObj(k)
		visitObj(val)
	}
}
