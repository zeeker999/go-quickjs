package vm

import (
	"runtime"
	"testing"
)

// TestHeapBridgeLifecycle verifies that every vm.Runtime initializes a live
// engine heap with a unique non-zero runtimeID, keeps EntryGuard's noGC depth
// synchronized with heap.NoGC(), defers heap unmapping while inside nested
// entries until the outermost Exit, and unmaps the heap exactly once even if
// ReleaseClosed is invoked multiple times.
func TestHeapBridgeLifecycle(t *testing.T) {
	t.Parallel()

	r1 := newTestRuntime(t, Config{})
	r2 := newTestRuntime(t, Config{})
	if r1.Heap() == nil || r2.Heap() == nil {
		t.Fatal("expected non-nil engine heap on new Runtime")
	}
	if r1.RuntimeID() == 0 || r2.RuntimeID() == 0 || r1.RuntimeID() == r2.RuntimeID() {
		t.Fatalf("expected distinct non-zero runtime IDs, got %d and %d", r1.RuntimeID(), r2.RuntimeID())
	}
	if r1.HeapClosed() || r1.HeapUnmapCount() != 0 {
		t.Fatalf("new runtime heap closed=%v unmaps=%d, want false/0", r1.HeapClosed(), r1.HeapUnmapCount())
	}

	// Unaudited entry increments both Runtime.NoGC and Heap.NoGC; audited leaves them unchanged.
	gOuter := r1.EnterEntry(false, nil)
	if r1.NoGC() != 1 || r1.Heap().NoGC() != 1 {
		t.Fatalf("after unaudited entry: rt.NoGC=%d heap.NoGC=%d, want 1/1", r1.NoGC(), r1.Heap().NoGC())
	}
	gInner := r1.EnterEntry(true, nil)
	if r1.NoGC() != 1 || r1.Heap().NoGC() != 1 {
		t.Fatalf("after audited entry: rt.NoGC=%d heap.NoGC=%d, want 1/1", r1.NoGC(), r1.Heap().NoGC())
	}

	// Closing inside an active entry defers unmapping until the outermost Exit.
	r1.Close()
	r1.ReleaseClosed()
	if r1.HeapClosed() || r1.HeapUnmapCount() != 0 {
		t.Fatalf("heap unmapped prematurely while inside entry: closed=%v unmaps=%d", r1.HeapClosed(), r1.HeapUnmapCount())
	}
	gInner.Complete()
	gInner.Exit()
	if r1.HeapClosed() || r1.HeapUnmapCount() != 0 {
		t.Fatalf("heap unmapped prematurely after inner exit: closed=%v unmaps=%d", r1.HeapClosed(), r1.HeapUnmapCount())
	}
	gOuter.Complete()
	gOuter.Exit()

	if !r1.HeapClosed() || r1.HeapUnmapCount() != 1 {
		t.Fatalf("after outermost exit: closed=%v unmaps=%d, want true/1", r1.HeapClosed(), r1.HeapUnmapCount())
	}
	if r1.NoGC() != 0 || r1.Heap().NoGC() != 0 {
		t.Fatalf("after outermost exit: rt.NoGC=%d heap.NoGC=%d, want 0/0", r1.NoGC(), r1.Heap().NoGC())
	}

	// Second ReleaseClosed must be a no-op (still exactly 1 unmap).
	r1.ReleaseClosed()
	if r1.HeapUnmapCount() != 1 {
		t.Fatalf("second ReleaseClosed unmap count = %d, want 1", r1.HeapUnmapCount())
	}

	r2.Close()
	r2.ReleaseClosed()
	if !r2.HeapClosed() || r2.HeapUnmapCount() != 1 {
		t.Fatalf("r2 after close: closed=%v unmaps=%d, want true/1", r2.HeapClosed(), r2.HeapUnmapCount())
	}
}

// TestHeapBridgeAbnormalUnwind verifies that both a Go panic and
// runtime.Goexit inside an active EntryGuard unwind noGC on both Runtime and
// Heap, mark the runtime abnormally closed, and unmap the engine heap exactly
// once when the outermost entry exits.
func TestHeapBridgeAbnormalUnwind(t *testing.T) {
	t.Parallel()

	t.Run("Panic", func(t *testing.T) {
		t.Parallel()
		r := newTestRuntime(t, Config{})
		var recovered any
		func() {
			defer func() { recovered = recover() }()
			g := r.EnterEntry(false, nil)
			defer g.Exit()
			if r.Heap().NoGC() != 1 {
				t.Fatalf("heap.NoGC inside entry = %d, want 1", r.Heap().NoGC())
			}
			panic("boom")
		}()
		if recovered != "boom" {
			t.Fatalf("recovered = %v, want boom", recovered)
		}
		if !r.AbnormalClosed() || !r.HeapClosed() || r.HeapUnmapCount() != 1 {
			t.Fatalf("after panic: abnormal=%v closed=%v unmaps=%d", r.AbnormalClosed(), r.HeapClosed(), r.HeapUnmapCount())
		}
		if r.NoGC() != 0 || r.Heap().NoGC() != 0 {
			t.Fatalf("after panic: rt.NoGC=%d heap.NoGC=%d, want 0/0", r.NoGC(), r.Heap().NoGC())
		}
	})

	t.Run("Goexit", func(t *testing.T) {
		t.Parallel()
		r := newTestRuntime(t, Config{})
		done := make(chan struct{})
		go func() {
			defer close(done)
			g := r.EnterEntry(false, nil)
			defer g.Exit()
			runtime.Goexit()
		}()
		<-done
		if !r.AbnormalClosed() || !r.HeapClosed() || r.HeapUnmapCount() != 1 {
			t.Fatalf("after Goexit: abnormal=%v closed=%v unmaps=%d", r.AbnormalClosed(), r.HeapClosed(), r.HeapUnmapCount())
		}
		if r.NoGC() != 0 || r.Heap().NoGC() != 0 {
			t.Fatalf("after Goexit: rt.NoGC=%d heap.NoGC=%d, want 0/0", r.NoGC(), r.Heap().NoGC())
		}
	})
}

// TestHeapBridgeHundredRuntimes verifies that 100 runtimes can be created
// concurrently, hold live engine heaps simultaneously, and each close and
// unmap cleanly without error.
func TestHeapBridgeHundredRuntimes(t *testing.T) {
	t.Parallel()

	const n = 100
	rts := make([]*Runtime, n)
	for i := range rts {
		rts[i] = newTestRuntime(t, Config{})
		if rts[i].Heap() == nil || rts[i].HeapClosed() {
			t.Fatalf("runtime %d failed to initialize live engine heap", i)
		}
	}
	for i, r := range rts {
		r.Close()
		r.ReleaseClosed()
		if !r.HeapClosed() || r.HeapUnmapCount() != 1 {
			t.Fatalf("runtime %d close failed: closed=%v unmaps=%d", i, r.HeapClosed(), r.HeapUnmapCount())
		}
	}
}

// TestHeapNativeReturnRaisesStackHigh verifies that returning from a native
// callee with a smaller register window back to a caller with a larger
// register window raises Runtime.stackHigh alongside Runtime.stackTop.
// Without raising stackHigh on return, a minor GC in the smaller callee
// lowers stackHigh below the caller's upper temporary slots; after the caller
// writes young objects into those upper slots and calls the smaller callee
// again, the next minor GC neither clears nor traces those upper slots,
// leaving dangling Refs that fault or trip heap poisoning on the next GC.
func TestHeapNativeReturnRaisesStackHigh(t *testing.T) {
	t.Parallel()

	r := newTestRuntime(t, Config{})
	// Expose a JS-callable minor GC helper on globalThis.
	gcFn := r.NewFunction("minorGC", 0, func(rt *Runtime, _ Value, _ []Value) (Value, error) {
		if rt.stackHigh < rt.stackTop {
			t.Errorf("stackHigh (%d) < stackTop (%d) before minorGC", rt.stackHigh, rt.stackTop)
		}
		rt.Heap().CollectMinor()
		return Undefined, nil
	})
	if err := r.SetProp(Obj(r.Global()), r.Intern("minorGC"), gcFn); err != nil {
		t.Fatal(err)
	}
	src := `
		var side = 0;
		function leaf() {
			side++;
			return 1;
		}
		function mid() {
			var x = leaf();
			minorGC();
			return x;
		}
		function outer() {
			var s = mid();
			// Populate outer's upper temporary register slots with young objects
			// WITHOUT calling a deeper function (so enter() does not raise stackHigh).
			var o = [
				{v:1}, {v:2}, {v:3}, {v:4}, {v:5}, {v:6},
				{v:7}, {v:8}, {v:9}, {v:10}, {v:11}, {v:12},
				{v:13}, {v:14}, {v:15}, {v:16}, {v:17}, {v:18},
				{v:19}, {v:20}, {v:21}, {v:22}, {v:23}, {v:24}
			];
			s += o[0].v + o[23].v;
			o = null;
			// Call mid() again: leaf()'s return lowers stackTop to mid's smaller
			// window; minorGC must clear outer's upper slots before reclaiming them.
			s += mid();
			// Trigger GC back in outer while outer's full window [0..stackTop) is traced.
			minorGC();
			return s;
		}
		function driver() {
			var total = 0;
			for (var i = 0; i < 40; i++) {
				total += outer();
			}
			return total;
		}
		driver();
	`
	v, err := r.Run(compileForTest(t, src))
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if got := int(v.Number()); got != 40*27 {
		t.Fatalf("total = %d, want %d", got, 40*27)
	}
}
