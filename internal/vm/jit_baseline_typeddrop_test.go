//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"math"
	"runtime"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit"
)

// blTypedDropSrc is an asm.js module whose f calls g, which calls the
// import h: made twice, the module's functions' templates are given the
// ordinary code's baseline code by the second instance, whose closures run
// that code, and the typed code's by the first, whose closures link.
const blTypedDropSrc = `function M(stdlib, foreign, heap) {
	"use asm";
	var I32 = new stdlib.Int32Array(heap);
	var imul = stdlib.Math.imul;
	var h = foreign.h;
	function g(x) { x = x | 0; I32[0] = x; h(x | 0); return ((imul(I32[0] | 0, 1) | 0) + 1) | 0 }
	function f(x) { x = x | 0; var y = 0; y = g(x) | 0; return (y * 2) | 0 }
	return {f: f, g: g};
}
var heap = new ArrayBuffer(0x10000);
function quiet(x) {}
`

// TestBaselineFlushKeepsTypedCode has a template of an asm.js module's
// function hold both baseline codes -- the ordinary code's, which one
// instance's closures run, and the typed code's, which the instance whose
// link took it runs -- and the flush let go of the ordinary code's, unused,
// while the typed code's frames are under way and right after: the typed
// code is not let go of with it, and every answer is the module's. Let go
// of with it, it was closed under frames returning into it.
func TestBaselineFlushKeepsTypedCode(t *testing.T) {
	// Serial: forces collections (runtime.GC), each of every running
	// test's heap: beside the parallel tests it took ten to twenty times
	// as long, and slowed the rest.
	if !blArch() || nativeBaselineTable == 0 || nativeTypedBaselineTable == 0 {
		t.Skip("no typed baseline code in this build")
	}
	paths := []struct{ name, setup string }{
		// The first instance links; the second's closures, of the same
		// templates, run the ordinary code.
		{"twice", `var A = M(this, {h: hook}, heap); A.f(1); var B = M(this, {h: quiet}, heap);`},
	}
	for _, p := range paths {
		t.Run(p.name, func(t *testing.T) {
			t.Parallel()
			regBothMarking(t, func(t *testing.T) {
				setTestSwitch(t, func(c *testConfig) { c.jit.baselineTier = true; c.jit.blBatch = -1 })
				r := newTestRuntime(t, Config{JIT: true}.withNative(true))
				t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
				// The JIT's own thresholds: under QJS_JIT_STRESS's, f is
				// compiled at its first call with g inlined, and g's
				// ordinary code never spends its baseline budget.
				jitDefaultsForTest(r)
				flushes, closedUnder := 0, false
				var gcc *closureCode
				hook := r.NewFunction("hook", 1, func(rt *Runtime, _ Value, args []Value) (Value, error) {
					if len(args) == 1 && args[0].Number() == 7 && rt.jit != nil {
						// The flush's looks, twice: the first sees the code's
						// use since the last, the second lets go of what was
						// not used since -- here, under f's and g's frames.
						s := rt.jit
						tick := s.flushNow()
						for range 2 {
							tick += s.flushAge() + 1
							s.blFlush(tick)
						}
						// The spare chunks the drops gave back unmapped, as the
						// flush's next look does with those still unused.
						jit.DropIdleSpares()
						jit.DropIdleSpares()
						flushes++
						if gcc != nil && gcc.jitBLTyped == nil {
							// g's frame is under way in it.
							closedUnder = true
						}
						runtime.GC()
					}
					return Undefined, nil
				})
				if err := r.SetProp(Obj(r.Global()), r.Intern("hook"), hook); err != nil {
					t.Fatal(err)
				}
				if _, err := r.Run(compileForTest(t, blTypedDropSrc+p.setup+`
for (var i = 0; i < 40; i++) B.f(i);
A.f(2);
for (var i = 0; i < 40; i++) B.f(i);`)); err != nil {
					t.Fatal(err)
				}
				cl := func(name string) *closure {
					v, err := r.Run(compileForTest(t, name))
					if err != nil {
						t.Fatal(err)
					}
					return v.Object().fn().closure
				}
				ag, bg := cl("A.g"), cl("B.g")
				if ag.closureCode != bg.closureCode {
					t.Fatal("the instances' closures have templates of their own")
				}
				gcc = ag.closureCode
				if gcc.jitBL == nil || gcc.jitBLTyped == nil {
					t.Fatalf("g's template's baseline codes: ordinary %v, typed %v", gcc.jitBL != nil, gcc.jitBLTyped != nil)
				}
				// The flush under f's and g's frames, then calls right after.
				for _, k := range []int{7, 8, 9} {
					want := float64(2 * (k + 1))
					v, err := r.Run(compileForTest(t, "A.f("+string(rune('0'+k))+")"))
					if err != nil || v.Number() != want {
						t.Fatalf("A.f(%d) = %v, %v, want %v", k, v, err, want)
					}
				}
				for i := 0; i < 50; i++ {
					v, err := r.Run(compileForTest(t, "A.f(3) + B.f(4)"))
					if err != nil || v.Number() != 8+10 {
						t.Fatalf("after the flush: %v, %v", v, err)
					}
				}
				runtime.GC()
				if flushes == 0 {
					t.Fatal("the flush never ran under the typed frames")
				}
				if closedUnder || gcc.jitBLTyped == nil {
					t.Fatalf("g's typed code let go of with its ordinary code's, under its frame: %v", closedUnder)
				}
				// Given back with the state, as a closed runtime's is.
				s := r.jit
				r.releaseJIT()
				if len(s.blTypedCodes) != 0 || gcc.jitBLTyped != nil {
					t.Fatalf("the typed codes' baseline code kept past the state's release: %d", len(s.blTypedCodes))
				}
			})
		})
	}
}

// TestBaselineTypedFlushAndRun checks that idle typed baseline code is
// marked used when it runs, kept across one flush look, dropped after a
// flush age with no use once no frame is on the stack (clearing both the
// template and its twin and returning its bytes), and runs accurately in
// the typed interpreter afterwards.
func TestBaselineTypedFlushAndRun(t *testing.T) {
	// Serial: calls jit.DropIdleSpares and runtime.GC to unmap released pages.
	if !blArch() || nativeBaselineTable == 0 || nativeTypedBaselineTable == 0 {
		t.Skip("no typed baseline code in this build")
	}
	for _, alone := range []bool{true, false} {
		name := "both"
		if alone {
			name = "alone"
		}
		t.Run(name, func(t *testing.T) {
			regBothMarking(t, func(t *testing.T) {
				setTestSwitch(t, func(c *testConfig) {
					c.jit.baselineTier = true
					c.jit.baselineOnly = alone
					c.jit.blBatch = -1
				})
				r := newTestRuntime(t, Config{JIT: true}.withNative(true))
				t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
				jitDefaultsForTest(r)
				if err := r.SetProp(Obj(r.Global()), r.Intern("hook"), r.NewFunction("hook", 1, func(*Runtime, Value, []Value) (Value, error) {
					return Undefined, nil
				})); err != nil {
					t.Fatal(err)
				}
				if _, err := r.Run(compileForTest(t, blTypedDropSrc+`var A = M(this, {h: hook}, heap); A.f(2);`)); err != nil {
					t.Fatal(err)
				}
				cl := func(expr string) *closure {
					v, err := r.Run(compileForTest(t, expr))
					if err != nil {
						t.Fatal(err)
					}
					return v.Object().fn().closure
				}
				af, ag := cl("A.f"), cl("A.g")
				tf, tg := af.regTyped, ag.regTyped
				if tf == nil || tg == nil {
					t.Fatalf("typed codes: f=%v g=%v", tf != nil, tg != nil)
				}
				if af.closureCode.jitBLTyped == nil || ag.closureCode.jitBLTyped == nil {
					t.Fatalf("typed baseline codes missing before flush: f=%v g=%v", af.closureCode.jitBLTyped != nil, ag.closureCode.jitBLTyped != nil)
				}
				s := r.jit
				if len(s.blTypedCodes) < 2 || s.blBytes == 0 {
					t.Fatalf("blTypedCodes=%d blBytes=%d before flush", len(s.blTypedCodes), s.blBytes)
				}
				// In baseline-only mode, running A.f(3) enters typed baseline
				// code and marks jitBLUsed, so the first flush look keeps it.
				if alone {
					blClearUsed(s)
					if v, err := r.Run(compileForTest(t, `A.f(3)`)); err != nil || v.Number() != 8 {
						t.Fatalf("A.f(3) = %v, %v, want 8", v, err)
					}
					tick := s.flushNow() + s.flushAge() + 1
					s.blFlush(tick)
					if af.closureCode.jitBLTyped == nil || ag.closureCode.jitBLTyped == nil {
						t.Fatal("first flush look dropped recently used typed baseline code")
					}
					tick += s.flushAge() + 1
					s.blFlush(tick)
				} else {
					tick := s.flushNow()
					for range 2 {
						tick += s.flushAge() + 1
						s.blFlush(tick)
					}
				}
				if len(s.blTypedCodes) != 0 {
					t.Fatalf("blTypedCodes = %d after idle flush, want 0", len(s.blTypedCodes))
				}
				if s.blBytes != 0 {
					t.Fatalf("blBytes = %d after idle flush, want 0", s.blBytes)
				}
				for _, cc := range []*closureCode{af.closureCode, ag.closureCode} {
					if cc.jitBLTyped != nil || cc.jitBLTypedMap != 0 {
						t.Fatalf("template still holds typed baseline code after flush: %v %#x", cc.jitBLTyped != nil, cc.jitBLTypedMap)
					}
				}
				for _, rc := range []*regCode{tf, tg} {
					if tw := rc.typedExt().twin; tw != nil {
						if tw.closureCode.jitBLTyped != nil || tw.closureCode.jitBLTypedMap != 0 {
							t.Fatalf("twin still holds typed baseline code after flush: %v %#x", tw.closureCode.jitBLTyped != nil, tw.closureCode.jitBLTypedMap)
						}
					}
				}
				// Unmap released pages and verify execution continues cleanly
				// via the typed interpreter (or optimized code).
				jit.DropIdleSpares()
				jit.DropIdleSpares()
				runtime.GC()
				for _, tc := range []struct {
					arg  int
					want float64
				}{{5, 12}, {9, 20}, {-3, -4}} {
					v, err := r.Run(compileForTest(t, fmt.Sprintf("A.f(%d)", tc.arg)))
					if err != nil || v.Number() != tc.want {
						t.Fatalf("after flush A.f(%d) = %v, %v, want %v", tc.arg, v, err, tc.want)
					}
				}
			})
		})
	}
}

// TestBaselineTypedDeadModuleReclaimed checks that once a linked asm.js
// module is dropped and collected, its typed baseline code is reclaimed on
// the next blVictims or blFlush look without waiting for flushAge or
// jitCodeAge.
func TestBaselineTypedDeadModuleReclaimed(t *testing.T) {
	// Serial: forces runtime.GC to collect dropped asm.js modules.
	if !blArch() || nativeBaselineTable == 0 || nativeTypedBaselineTable == 0 {
		t.Skip("no typed baseline code in this build")
	}
	for _, how := range []string{"victims", "flush"} {
		t.Run(how, func(t *testing.T) {
			setTestSwitch(t, func(c *testConfig) {
				c.jit.baselineTier = true
				c.jit.baselineOnly = true
				c.jit.blBatch = -1
			})
			r := newTestRuntime(t, Config{JIT: true}.withNative(true))
			t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
			jitDefaultsForTest(r)
			if err := r.SetProp(Obj(r.Global()), r.Intern("hook"), r.NewFunction("hook", 1, func(*Runtime, Value, []Value) (Value, error) {
				return Undefined, nil
			})); err != nil {
				t.Fatal(err)
			}
			prog := compileForTest(t, blTypedDropSrc+`var A = M(this, {h: hook}, heap); A.f(4);`)
			if v, err := r.Run(prog); err != nil || v.Number() != 10 {
				t.Fatalf("A.f(4) = %v, %v, want 10", v, err)
			}
			s := r.jit
			if len(s.blTypedCodes) == 0 || s.blBytes == 0 {
				t.Fatalf("before drop: blTypedCodes=%d blBytes=%d", len(s.blTypedCodes), s.blBytes)
			}
			// Drop the compiled program and every JS reference to the module.
			prog = nil
			if _, err := r.Run(compileForTest(t, `A = null; M = null; heap = null;`)); err != nil {
				t.Fatal(err)
			}
			for range 6 {
				runtime.GC()
			}
			switch how {
			case "victims":
				s.blVictims(nil, s.epoch())
			case "flush":
				s.blFlush(s.flushNow())
			}
			if len(s.blTypedCodes) != 0 || s.blBytes != 0 {
				t.Fatalf("after %s on collected module: blTypedCodes=%d blBytes=%d, want 0, 0", how, len(s.blTypedCodes), s.blBytes)
			}
		})
	}
}

// TestBaselineTypedBudgetReclaimed checks that aged typed baseline code is
// evicted LRU by blMakeRoom to stay within blBudget and make room for new
// typed and ordinary baseline compiles.
func TestBaselineTypedBudgetReclaimed(t *testing.T) {
	t.Parallel()
	if !blArch() || nativeBaselineTable == 0 || nativeTypedBaselineTable == 0 {
		t.Skip("no typed baseline code in this build")
	}
	var epoch uint64 = 10
	setTestSwitch(t, func(c *testConfig) {
		c.jit.baselineTier = true
		c.jit.baselineOnly = true
		c.jit.blBatch = -1
		c.jit.epochNow = func() uint64 { return epoch }
		c.jit.flushAge = math.MaxUint64 / 4
	})
	// JITMemoryLimit = 96 KiB -> blBudget = 24 KiB.
	r := newTestRuntime(t, Config{JIT: true, JITMemoryLimit: 96 << 10}.withNative(true))
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	jitDefaultsForTest(r)

	makeModule := func(idx int) string {
		var sb strings.Builder
		fmt.Fprintf(&sb, "function M%d(stdlib, foreign, heap) {\n\t\"use asm\";\n\tvar I32 = new stdlib.Int32Array(heap);\n", idx)
		for j := range 12 {
			fmt.Fprintf(&sb, "\tfunction f%d(x) { x = x | 0; var i = 0, s = 0; for (i = 0; (i | 0) < 4; i = (i + 1) | 0) { s = (s + ((x + i + %d) | 0)) | 0; I32[0] = s; } return s | 0; }\n", j, idx*100+j)
		}
		sb.WriteString("\tfunction run(x) { x = x | 0; var r = 0;\n")
		for j := range 12 {
			fmt.Fprintf(&sb, "\t\tr = (r + (f%d(x) | 0)) | 0;\n", j)
		}
		sb.WriteString("\t\treturn r | 0;\n\t}\n\treturn {run: run};\n}\n")
		fmt.Fprintf(&sb, "mods[%d] = M%d(this, {}, sharedHeap); mods[%d].run(1);\n", idx, idx, idx)
		return sb.String()
	}

	if _, err := r.Run(compileForTest(t, `var sharedHeap = new ArrayBuffer(0x10000); var mods = [];`)); err != nil {
		t.Fatal(err)
	}
	s := r.jit
	bound := s.blBudget()
	firstRun := make([]float64, 6)
	for i := range 6 {
		// Advance epoch past jitCodeAge so earlier modules' typed baseline code
		// becomes eligible for LRU eviction when blMakeRoom needs room.
		epoch += jitCodeAge + 2
		v, err := r.Run(compileForTest(t, makeModule(i)))
		if err != nil {
			t.Fatalf("module %d: %v", i, err)
		}
		firstRun[i] = v.Number()
		if s.blBytes > bound {
			t.Fatalf("after module %d: blBytes=%d exceeds blBudget=%d", i, s.blBytes, bound)
		}
	}
	if s.blTyped < 20 {
		t.Fatalf("expected many typed baseline compiles, got %d", s.blTyped)
	}
	// Earlier modules must have been evicted to stay within the 24 KiB budget.
	if len(s.blTypedCodes) >= s.blTyped {
		t.Fatalf("no typed baseline code was reclaimed: live=%d totalCompiled=%d blBytes=%d bound=%d",
			len(s.blTypedCodes), s.blTyped, s.blBytes, bound)
	}
	// Both evicted early modules and retained late modules must still return
	// exact results.
	for i, want := range firstRun {
		v, err := r.Run(compileForTest(t, fmt.Sprintf("mods[%d].run(1)", i)))
		if err != nil || v.Number() != want {
			t.Fatalf("mods[%d].run(1) = %v, %v, want %v", i, v, err, want)
		}
	}
}

// TestBaselineTypedOnStackKeptByVictimsAndSibling checks that:
//  1. While a linked typed function is on the stack (baseline-only mode),
//     neither blFlush nor blVictims/reclaim drops its typed baseline code.
//  2. While an unlinked sibling sharing the same closureCode runs ordinary
//     code on the stack, the linked instance's idle typed baseline code is
//     not falsely pinned and can be flushed.
//  3. Once the linked function returns, blFlush drops its typed baseline code.
func TestBaselineTypedOnStackKeptByVictimsAndSibling(t *testing.T) {
	t.Parallel()
	if !blArch() || nativeBaselineTable == 0 || nativeTypedBaselineTable == 0 {
		t.Skip("no typed baseline code in this build")
	}
	setTestSwitch(t, func(c *testConfig) {
		c.jit.baselineTier = true
		c.jit.baselineOnly = true
		c.jit.blBatch = -1
	})
	r := newTestRuntime(t, Config{JIT: true}.withNative(true))
	t.Cleanup(func() { r.Close(); r.ReleaseClosed() })
	jitDefaultsForTest(r)

	var agcc *closureCode
	var typedKeptOnFlush, typedKeptOnVictims, siblingAllowedFlush bool
	var probeMode string
	hook := r.NewFunction("hook", 1, func(rt *Runtime, _ Value, _ []Value) (Value, error) {
		s := rt.jit
		if s == nil || agcc == nil {
			return Undefined, nil
		}
		switch probeMode {
		case "typed-flush":
			blClearUsed(s)
			s.blFlush(math.MaxUint64 / 2)
			typedKeptOnFlush = agcc.jitBLTyped != nil
		case "typed-victims":
			blClearUsed(s)
			now := s.epoch() + 1<<20
			for _, v := range s.blVictims(nil, now) {
				s.reclaim(&v, now)
			}
			typedKeptOnVictims = agcc.jitBLTyped != nil
		case "sibling-flush":
			blClearUsed(s)
			s.blFlush(math.MaxUint64 / 2)
			siblingAllowedFlush = agcc.jitBLTyped == nil
		}
		return Undefined, nil
	})
	if err := r.SetProp(Obj(r.Global()), r.Intern("hook"), hook); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Run(compileForTest(t, blTypedDropSrc+`
var A = M(this, {h: hook}, heap);
A.f(1);
var B = M(this, {h: hook}, heap);
B.f(1);`)); err != nil {
		t.Fatal(err)
	}
	v, err := r.Run(compileForTest(t, `A.g`))
	if err != nil {
		t.Fatal(err)
	}
	agcc = v.Object().fn().closure.closureCode
	if agcc.jitBLTyped == nil {
		t.Fatal("A.g has no typed baseline code")
	}

	probeMode = "typed-flush"
	if v, err := r.Run(compileForTest(t, `A.f(4)`)); err != nil || v.Number() != 10 {
		t.Fatalf("typed-flush A.f(4) = %v, %v, want 10", v, err)
	}
	if !typedKeptOnFlush {
		t.Fatal("blFlush dropped A.g's typed baseline code while A.g was on the stack")
	}

	probeMode = "typed-victims"
	if v, err := r.Run(compileForTest(t, `A.f(5)`)); err != nil || v.Number() != 12 {
		t.Fatalf("typed-victims A.f(5) = %v, %v, want 12", v, err)
	}
	if !typedKeptOnVictims {
		t.Fatal("blVictims/reclaim dropped A.g's typed baseline code while A.g was on the stack")
	}

	// Unlinked sibling B.g shares agcc (closureCode) but runs ordinary code,
	// so it must not pin A.g's idle typed baseline code.
	probeMode = "sibling-flush"
	if v, err := r.Run(compileForTest(t, `B.f(6)`)); err != nil || v.Number() != 14 {
		t.Fatalf("sibling-flush B.f(6) = %v, %v, want 14", v, err)
	}
	if !siblingAllowedFlush {
		t.Fatal("unlinked sibling B.g falsely pinned A.g's idle typed baseline code")
	}
	if len(r.jit.blTypedCodes) != 0 || r.jit.blBytes != 0 {
		t.Fatalf("after flushing idle typed code: blTypedCodes=%d blBytes=%d", len(r.jit.blTypedCodes), r.jit.blBytes)
	}
	probeMode = ""
	if v, err := r.Run(compileForTest(t, `A.f(7)`)); err != nil || v.Number() != 16 {
		t.Fatalf("after flush A.f(7) = %v, %v, want 16", v, err)
	}
}
