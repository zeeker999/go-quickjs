//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"bytes"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/jit/baseline"
	"github.com/go-quickjs/go-quickjs/internal/vm/baselineroutines"
	"github.com/go-quickjs/go-quickjs/internal/vm/internal/baselinegen"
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

// TestBaselineRoutinesLinked checks that the routines the binary holds
// (baselineroutines) are what baseline.BuildRoutines lays from this
// build's layout, byte for byte, and that the layout gives their addresses: the
// build's own variant of the generated files.
func TestBaselineRoutinesLinked(t *testing.T) {
	if !blArch() {
		t.Skip("no baseline code on this architecture")
	}
	addr, n, off := baselineroutines.Code()
	if addr == 0 {
		t.Fatal("the binary holds no routines: go generate ./internal/vm")
	}
	l := *blLayout
	l.Routines = [baseline.NumRoutines]uint64{}
	r, err := baseline.BuildRoutines(&l)
	if err != nil {
		t.Fatal(err)
	}
	if got := unsafe.Slice((*byte)(nativePtr(&addr)), n); !bytes.Equal(got, r.Code) {
		t.Fatalf("the binary's routines (%d bytes) are not what BuildRoutines lays (%d bytes): go generate ./internal/vm", n, len(r.Code))
	}
	for i, o := range off {
		if o != r.Off[i] || blLayout.Routines[i] != uint64(addr)+uint64(o) {
			t.Fatalf("routine %d at %d (layout %#x), laid at %d", i, o, blLayout.Routines[i], r.Off[i])
		}
	}
}

// TestBaselineRoutinesGenerated fails while internal/vm/baselineroutines'
// files for the host's architecture are not what baselinegen makes from
// package vm's layout in each of the JIT's tag sets (go generate
// ./internal/vm), as TestRegNativeGenerated fails for nativegen's. A host
// checks its own architecture's: the routines are the compiler's code,
// which only a build for the architecture has.
func TestBaselineRoutinesGenerated(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the package to read its routines")
	}
	files, err := baselinegen.Generate()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		old, err := os.ReadFile(f.Name)
		if err != nil {
			t.Fatalf("%v: go generate ./internal/vm", err)
		}
		if !bytes.Equal(bytes.ReplaceAll(old, []byte("\r\n"), []byte("\n")), f.Data) {
			t.Errorf("%s is not what baselinegen makes: go generate ./internal/vm", f.Name)
		}
	}
}

// TestBaselineCompilersHoldNoRuntime checks that the compilers the process
// keeps between compiles (blCompilers) hold nothing of the templates they
// compiled -- whose functions and addresses are a runtime's -- once their
// compiles are done, so that a runtime made and closed for each request
// is collected while the process keeps its compilers.
func TestBaselineCompilersHoldNoRuntime(t *testing.T) {
	if !blArch() {
		t.Skip("no baseline code on this architecture")
	}
	baselineForTest(t, false)
	_, r := baselineRunSrc(t, blRoutinesSrc)
	if n, _, _, _, _ := r.jitBLStats(); n == 0 {
		t.Fatal("no baseline code made")
	}
	r.Close()
	var kept []*baseline.Compiler
	for {
		select {
		case c := <-blCompilers:
			kept = append(kept, c)
			continue
		default:
		}
		break
	}
	if len(kept) == 0 {
		t.Fatal("the process kept no compiler")
	}
	for i, c := range kept {
		if c.Holds() {
			t.Errorf("compiler %d holds its last compile's template", i)
		}
		blCompilers <- c
	}
}
