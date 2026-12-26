package vm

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
