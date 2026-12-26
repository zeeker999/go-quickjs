package vm

import "testing"

// heapWeakObj tracks whether an engine-heap Object or String has been
// reclaimed by Runtime.heap's collector, replacing Go weak.Pointer[Object]
// in engine-heap tests.
type heapWeakObj struct {
	collected bool
}

// watchObject registers an engine-heap finalizer on o so tests can observe
// whether o is reclaimed by CollectMajor.
func watchObject(r *Runtime, o Object) *heapWeakObj {
	w := &heapWeakObj{}
	r.OnObjectCollected(o, func() { w.collected = true })
	return w
}

// alive reports whether the watched object has not yet been reclaimed.
func (w *heapWeakObj) alive() bool { return !w.collected }

// installHeapGC installs minorGC() and majorGC() globals on r for tests that
// exercise engine-heap collections directly.
func installHeapGC(t *testing.T, r *Runtime) {
	t.Helper()
	minorFn := r.NewFunction("minorGC", 0, func(rt *Runtime, _ Value, _ []Value) (Value, error) {
		rt.heap.CollectMinor()
		return Undefined, nil
	})
	majorFn := r.NewFunction("majorGC", 0, func(rt *Runtime, _ Value, _ []Value) (Value, error) {
		rt.heap.CollectMajor()
		return Undefined, nil
	})
	if err := r.SetProp(Obj(r.Global()), r.Intern("minorGC"), minorFn); err != nil {
		t.Fatalf("install minorGC: %v", err)
	}
	if err := r.SetProp(Obj(r.Global()), r.Intern("majorGC"), majorFn); err != nil {
		t.Fatalf("install majorGC: %v", err)
	}
}
