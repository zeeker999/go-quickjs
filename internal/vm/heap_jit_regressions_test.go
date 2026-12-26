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

// TestHeapJITSliceStringSubstring verifies that stringgen's RoutineSubstring
// preserves the dereferenced parent pointer and ByteOffset when slicing a
// KindSliceString (regression for emitDerefRef destination/temp register
// aliasing).
func TestHeapJITSliceStringSubstring(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{JIT: true})
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	r.SetJITWarmUp(1, 1)

	v, err := r.Run(compileForTest(t, `
		function cut(s, a, b) {
			return s.substring(a, b);
		}
		var base = "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789";
		// Slice >= 32 bytes produces a KindSliceString in the engine heap.
		var sliced = base.slice(10, 62);
		var ok = true;
		for (var i = 0; i < 40; i++) {
			if (cut(sliced, 0, 5) !== "abcde") ok = false;
			if (cut(sliced, 26, 32) !== "ABCDEF") ok = false;
			if (cut(sliced, 5, 45) !== "fghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRS") ok = false;
		}
		ok;
	`))
	if err != nil {
		t.Fatalf("slice substring: %v", err)
	}
	if v != True {
		t.Fatalf("slice substring returned %v, want true", v)
	}
	if !jitHasCompiled(r, "cut") {
		t.Fatal("cut was not compiled by the JIT")
	}
}

// TestHeapJITInlinedClosureUpvalueSurvivesMajorGCAndPark verifies that
// closures and their upvalue cells referenced by JIT feedback (fb.cl,
// fb.inlined, fb.made, fb.linked) stay properly traced and swept across
// repeated major GCs with line poisoning and heap verification enabled.
func TestHeapJITInlinedClosureUpvalueSurvivesMajorGCAndPark(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{JIT: true})
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	r.SetJITWarmUp(1, 1)
	r.heap.SetDebugChecks(false, true, true, false)
	installHeapGC(t, r)

	v, err := r.Run(compileForTest(t, `
		function makeAdder(seed) {
			var k = seed;
			return function add(x) { return x + k; };
		}
		function runWith(fn, n) {
			var s = 0;
			for (var i = 0; i < n; i++) s += fn(i);
			return s;
		}
		// Warm up and inline a closure capturing upvalue k, then replace it
		// across 3 major GCs so any dead upvalue cell on a retained line is
		// swept cleanly rather than left as a 2-color zombie in feedback.
		var f1 = makeAdder(7);
		var a1 = 0;
		for (var i = 0; i < 20; i++) a1 = runWith(f1, 10);
		f1 = null;
		majorGC();
		majorGC();
		majorGC();
		var f2 = makeAdder(11);
		var a2 = runWith(f2, 10);
		majorGC();
		majorGC();
		a1 === (45 + 70) && a2 === (45 + 110);
	`))
	if err != nil {
		t.Fatalf("inlined closure major GC: %v", err)
	}
	if v != True {
		t.Fatalf("inlined closure major GC returned %v, want true", v)
	}
}

// TestHeapJITRegExpNamedGroupsPoolGC verifies that the native JIT RegExp exec
// glue pops pooled match and groups objects into GC-rooted scratch slots
// (saveArrObj/saveGrpObj) before fillLoop allocates capture substrings. If a
// GC fires during fillLoop, traceObjectPool drains groupsPools, so deferring
// the pop until after fillLoop underflows pool.Count and faults on RefNull.
func TestHeapJITRegExpNamedGroupsPoolGC(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{JIT: true})
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	r.SetJITWarmUp(1, 1)
	r.heap.SetDebugChecks(false, true, true, false)

	v, err := r.Run(compileForTest(t, `
		function runSmall() {
			var re = /(?<prefix>[a-z]{16})-(?<mid>[0-9]{16})-(?<tail>[a-z]{16})/;
			var s = "abcdefghijklmnop-0123456789012345-qrstuvwxyzabcdef";
			var ok = 0;
			for (var i = 0; i < 4000; i++) {
				var m = re.exec(s);
				if (m && m.groups &&
					m.groups.prefix === "abcdefghijklmnop" &&
					m.groups.mid === "0123456789012345" &&
					m.groups.tail === "qrstuvwxyzabcdef") {
					ok++;
				}
			}
			return ok;
		}
		function runLarge() {
			var re = /(?<a1>\w+)-(?<a2>\w+)-(?<a3>\w+)-(?<a4>\w+)-(?<a5>\w+)-(?<a6>\w+)-(?<a7>\w+)-(?<a8>\w+)-(?<a9>\w+)-(?<a10>\w+)/;
			var s = "one11111111-two22222222-three333333-four4444444-five5555555-six66666666-seven777777-eight888888-nine9999999-ten00000000";
			var ok = 0;
			for (var i = 0; i < 600; i++) {
				var m = re.exec(s);
				if (m && m.groups && m.groups.a1 === "one11111111" && m.groups.a10 === "ten00000000") {
					ok++;
				}
			}
			return ok;
		}
		runSmall() === 4000 && runLarge() === 600;
	`))
	if err != nil {
		t.Fatalf("JIT named groups exec under GC: %v", err)
	}
	if v != True {
		t.Fatalf("JIT named groups exec under GC returned %v, want true", v)
	}
}
