//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
)

// blRoutinesSrc stores pointers by every routine of the process's that
// stores one (baseline.BuildRoutines): the barrier's store of a global's
// and an upvalue's value, a frame slot's pointer word, the clearing of
// one where a number replaces an object, the write-back's clearing at a
// miss, a property's addition and a polymorphic entry's write, the
// realm's additions and a megamorphic write, appends and a hole's fill,
// and a typed array's stores, which store no pointer.
const blRoutinesSrc = `"use strict";
var g = null;
function run(n) {
	var keep = [], up = null, sum = 0;
	function setUp(v) { up = v }
	var shapes = [{}, {a: 1}, {b: 2, c: 3}, Object.create({p: 1}), {d: 4, e: 5, f: 6}];
	var ta = new Float64Array(8), ia = new Int32Array(8);
	for (var i = 0; i < n; i++) {
		var o = {k: i};
		g = o;
		setUp(o);
		var moved = o;
		var x = moved;
		x = i * 1.5;
		sum += x;
		var p = {};
		p.first = o;
		p.second = [o];
		var s = shapes[i % shapes.length];
		var q = Object.create(s);
		q.tag = o;
		q["m" + (i % 7)] = moved;
		var arr = [];
		for (var j = 0; j < 5; j++) arr[arr.length] = {j: j};
		var holes = [1, , 3, , 5];
		holes[1] = o;
		holes[3] = p;
		ta[i & 7] = x;
		ia[i & 7] = i;
		var y = i % 3 == 0 ? o : i;
		sum += typeof y == "number" ? y : y.k;
		keep.push(p, q, arr, holes);
		if (keep.length > 64) keep.length = 0;
	}
	return sum + " " + keep.length + " " + g.k + " " + up.k + " " + ta[3] + " " + ia[5];
}
run(400)`

// TestBaselineRoutinesMarking runs code whose pointer stores are the
// process's routines' (baseline.BuildRoutines, laid once and shared by
// every compile), with the collector idle and as while it marks, and
// with every owned instruction a miss at every run and every third (the
// misses' ways, the write-back's clearing): the interpreter's answers,
// and the same exits marking or not (the marking rule:
// internal/jit/README.md).
func TestBaselineRoutinesMarking(t *testing.T) {
	if !blArch() {
		t.Skip("no baseline code on this architecture")
	}
	if blLayout.Routines[0] == 0 {
		t.Fatal("the routines were not placed: every compile lays its own")
	}
	want := nativeRunSrc(t, blRoutinesSrc, false)
	nativeCounting(t)
	baselineForTest(t, false)
	for _, stress := range []int32{0, 1, 3} {
		t.Run(fmt.Sprint(stress), func(t *testing.T) {
			setTestSwitch(t, func(c *testConfig) { c.jit.blStress = stress })
			var exits [2]int64
			for i, on := range []bool{false, true} {
				nativeMarking(t, on)
				before := atomic.LoadInt64(&nativeCountsOf(t).enters)
				got, r := baselineRunSrc(t, blRoutinesSrc)
				exits[i] = atomic.LoadInt64(&nativeCountsOf(t).enters) - before
				if got != want {
					t.Errorf("marking %v: %s, want %s", on, got, want)
				}
				if n, _, _, _, _ := r.jitBLStats(); n == 0 {
					t.Error("no baseline code made")
				}
				r.Close()
			}
			nativeMarking(t, false)
			if exits[0] != exits[1] {
				t.Errorf("%d exits, %d while marking", exits[0], exits[1])
			}
		})
	}
}

// TestBaselineRoutinesConcurrent has several runtimes, each on a goroutine
// of its own, see their first templates at once -- the process's routines
// laid by whichever asks first (blRoutinesStart, blArch), the others
// waiting -- each giving its templates baseline code at their first run:
// the interpreter's answers. Run with the race detector, it checks the
// routines' laying against the compiles that read their addresses.
func TestBaselineRoutinesConcurrent(t *testing.T) {
	// Not blArch, which would lay the routines before the runtimes ask.
	if nativeBaselineTable == 0 {
		t.Skip("no baseline code on this architecture")
	}
	want := nativeRunSrc(t, blRoutinesSrc, false)
	baselineForTest(t, false)
	const n = 4
	got := make([]string, n)
	fns := make([]*Runtime, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got[i], fns[i] = baselineRunSrc(t, blRoutinesSrc)
		}()
	}
	wg.Wait()
	for i := range n {
		if got[i] != want {
			t.Errorf("runtime %d: %s, want %s", i, got[i], want)
		}
		if c, _, _, _, _ := fns[i].jitBLStats(); c == 0 {
			t.Errorf("runtime %d: no baseline code made", i)
		}
		fns[i].Close()
	}
}
