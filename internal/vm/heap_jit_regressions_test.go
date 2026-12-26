//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import "testing"

// TestHeapJITPollSweepByHeapEpoch verifies that jitPollSweep sweeps stale
// stack slots and advances s.pollHeapEpoch when StickyImmix engine-heap
// collections advance r.heap.GCCycles() inside a native JIT loop even when
// no Go runtime GC occurs.
func TestHeapJITPollSweepByHeapEpoch(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{JIT: true})
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	r.SetJITWarmUp(1, 1)
	installHeapGC(t, r)

	v, err := r.Run(compileForTest(t, `
		function pollLoop(n, doGC) {
			var acc = 0;
			for (var i = 0; i < n; i++) {
				acc += i & 7;
				if (doGC && i === 1000) {
					majorGC();
				}
			}
			return acc;
		}
		// Warm up and compile pollLoop.
		for (var k = 0; k < 20; k++) pollLoop(200, false);
		pollLoop(20000, true);
	`))
	if err != nil {
		t.Fatalf("pollLoop: %v", err)
	}
	if v.Number() <= 0 {
		t.Fatalf("pollLoop returned %v, want > 0", v)
	}
	if !jitHasCompiled(r, "pollLoop") {
		t.Fatal("pollLoop was not compiled by the JIT")
	}
	if r.jit.pollSweeps == 0 {
		t.Fatal("expected jitPollSweep to run after engine-heap majorGC inside native loop")
	}
	if r.jit.pollHeapEpoch != r.heap.GCCycles() {
		t.Fatalf("jit.pollHeapEpoch = %d, want %d", r.jit.pollHeapEpoch, r.heap.GCCycles())
	}
}

// TestHeapJITActiveStackExactTrace verifies that traceActiveStack keeps live
// objects in active JIT frames alive across minor and major collections while
// allowing overwritten unreachable temporaries in the same frame to be
// reclaimed rather than pinned by stale stack words.
func TestHeapJITActiveStackExactTrace(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{JIT: true})
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	r.SetJITWarmUp(1, 1)
	installHeapGC(t, r)

	v, err := r.Run(compileForTest(t, `
		function makeBox(x) {
			return { v: x, pad: [x, x + 1, x + 2, x + 3] };
		}
		function work(n) {
			var keep = makeBox(100);
			var sum = 0;
			for (var i = 0; i < n; i++) {
				var tmp = makeBox(i);
				sum += tmp.v + tmp.pad[1];
				if (i % 15 === 0) {
					minorGC();
				}
				if (i === 40) {
					majorGC();
				}
			}
			return keep.v + keep.pad[3] + sum;
		}
		// Warm up and trigger JIT compilation, then run with collections active.
		var r1 = work(60);
		var r2 = work(60);
		r1 === r2 && r1 === (100 + 103 + 60 * 59 + 60);
	`))
	if err != nil {
		t.Fatalf("active stack trace: %v", err)
	}
	if v != True {
		t.Fatalf("active stack trace returned %v, want true", v)
	}
	if !jitHasCompiled(r, "work") {
		t.Fatal("work was not compiled by the JIT")
	}

	// Allocate a watched object inside a JIT frame, overwrite it before
	// calling a JS callee that triggers majorGC(), and verify that
	// traceActiveStack's SafepointMap does not pin the overwritten dead
	// temporary while deadTemp is still active on the stack.
	var watched *heapWeakObj
	armed := false
	watchFn := r.NewFunction("watchObj", 1, func(rt *Runtime, _ Value, args []Value) (Value, error) {
		if armed && len(args) > 0 && args[0].IsObject() {
			watched = watchObject(rt, args[0].Object())
		}
		return Undefined, nil
	})
	if err := r.SetProp(Obj(r.Global()), r.Intern("watchObj"), watchFn); err != nil {
		t.Fatalf("install watchObj: %v", err)
	}
	maybeGCFn := r.NewFunction("maybeGC", 0, func(rt *Runtime, _ Value, _ []Value) (Value, error) {
		if armed {
			rt.heap.CollectMajor()
			rt.heap.CollectMajor()
		}
		return Undefined, nil
	})
	if err := r.SetProp(Obj(r.Global()), r.Intern("maybeGC"), maybeGCFn); err != nil {
		t.Fatalf("install maybeGC: %v", err)
	}
	if _, err := r.Run(compileForTest(t, `
		function triggerGC(d) {
			if (d > 0) return triggerGC(d - 1);
			maybeGC();
			return 1;
		}
		function deadTemp() {
			var a = { tag: 1 };
			watchObj(a);
			a = { tag: 2 };
			// Overwrite watchObj's call-window argument slot before triggering GC.
			watchObj(null);
			triggerGC(2);
			return a.tag;
		}
		for (var i = 0; i < 40; i++) deadTemp();
	`)); err != nil {
		t.Fatalf("warmup deadTemp: %v", err)
	}
	if !jitHasCompiled(r, "deadTemp") {
		t.Fatal("deadTemp was not compiled by the JIT")
	}
	armed = true
	v2, err := r.Run(compileForTest(t, `deadTemp()`))
	if err != nil {
		t.Fatalf("deadTemp: %v", err)
	}
	if v2.Number() != 2 {
		t.Fatalf("deadTemp returned %v, want 2", v2)
	}
	if watched == nil || watched.alive() {
		t.Fatal("overwritten dead object in JIT frame survived major GC")
	}
}
