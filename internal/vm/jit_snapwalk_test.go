//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"os"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/jit"
)

func init() {
	// The inline sites of a snapshot whose answers were asked on the
	// runtime's goroutine (jitWalkEager): the snapshot holds their effects,
	// which the feedback asked again gives no more (askedOf).
	jitSnapGatheredAt = append(jitSnapGatheredAt, func(s *jitSnapshot, m jitSnapMethod, _ int64) bool {
		return jitInlineMethods&(1<<m) != 0 && !s.d.inline.derives
	})
}

// TestJITSnapshotOfNoProgram holds a snapshot gathered of the register code
// alone (jitRegSnapshotOf of no program), its program bound after it, as
// the worker binds the one it lowers (program), to the snapshot gathered of
// the program: both build the same function. A function whose asking asks
// of the program on the runtime's goroutine all the same has none (nil),
// counted. The functions are jitSnapAskedSrc's, and with
// QUICKJS_JIT_CORPUS, Octane's.
func TestJITSnapshotOfNoProgram(t *testing.T) {
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	var r *Runtime
	var cls []*closure
	if dir := os.Getenv("QUICKJS_JIT_CORPUS"); dir != "" {
		r, cls = jitOctaneCorpusForTest(t, dir)
	} else {
		r = jitRuntimeForTest(t, Config{JIT: true})
		r.jitState().unavailable = true
		if _, err := r.Run(compileForTest(t, jitSnapAskedSrc)); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"work", "make", "add", "Point"} {
			cls = append(cls, jitGlobalClosureForTest(r, name))
		}
	}
	r.jitState().unavailable = false
	built, none, differ := 0, 0, 0
	for _, cl := range cls {
		c := r.regOf(cl)
		if c == nil {
			continue
		}
		if _, err := r.jitRegLower(cl, c.rc, jitLowerSSA); err != nil {
			continue
		}
		j := jitRegJobForTest(t, r, cl)
		want := jitSnapBuildForTest(t, j, j.snap)
		free := jitRegSnapshotOf(r.jitRegFeedbackFor(cl, j.p), nil)
		if free == nil {
			none++
			jit.PutWorkspace(j.w)
			continue
		}
		free.s.program(j.p)
		got := jitSnapBuildForTest(t, j, free)
		jit.PutWorkspace(j.w)
		built++
		if got != want {
			differ++
			if differ <= 3 {
				t.Errorf("%s: built of no program:\n%s\nof the program:\n%s", cl.fn.Name, got, want)
			}
		}
	}
	if built == 0 {
		t.Fatal("nothing built of no program")
	}
	t.Logf("%d functions built of no program, %d asked of it, %d differed", built, none, differ)
}

// TestJITSnapshotBoundedGather verifies that background snapshot gathering
// bounds its callee walk by the inliner's own budget in priority order rather
// than gathering the entire transitive callee graph, while keeping zero
// callee misses and matching live-feedback semantics.
func TestJITSnapshotBoundedGather(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	// Build a chain of medium-sized functions (~140 V8-bytes each, well below
	// MaxInline=460, well above MaxInlineSmall=30) 26 levels deep. The full
	// transitive call graph has 27 callees (~3,600 bytes), far past the walk's
	// 2*MaxInlineTotal=1840 budget, so bounded gathering stops well short of
	// the full chain.
	var src string
	src += "function leaf(x) { let a = x + 1, b = x + 2, c = x + 3, d = x + 4; return a + b + c + d }\n"
	for i := 1; i <= 26; i++ {
		next := "leaf"
		if i > 1 {
			next = "f" + string(rune('a'+i-2))
		}
		name := "f" + string(rune('a'+i-1))
		src += "function " + name + "(x) {\n" +
			"  let a = x + 1, b = a * 2, c = b - 3, d = c + 4, e = d ^ 5;\n" +
			"  let g = e + a, h = g - b, k = h + c, m = k ^ d, n = m + e;\n" +
			"  let p = n + g, q = p - h, r = q + k, s = r ^ m, t = s + n;\n" +
			"  return " + next + "(x + 1) + (t & 7);\n" +
			"}\n"
	}
	src += "function entry(n) { let s = 0; for (let i = 0; i < n; i++) s += fz(i); return s }\n"

	ref := newTestRuntime(t, Config{})
	defer ref.Close()
	if _, err := ref.Run(compileForTest(t, src)); err != nil {
		t.Fatal(err)
	}
	want, err := ref.Run(compileForTest(t, `entry(400)`))
	if err != nil {
		t.Fatal(err)
	}

	r := newTestRuntime(t, Config{JIT: true})
	defer r.Close()
	r.SetJITBackground(true)
	r.jitState().unavailable = true
	if _, err := r.Run(compileForTest(t, src)); err != nil {
		t.Fatal(err)
	}
	// Warm the callees in the interpreter so every call site has learned its
	// target without pre-inlining the chain into each callee's own code.
	for range 4 {
		got, err := r.Run(compileForTest(t, `entry(400)`))
		if err != nil {
			t.Fatal(err)
		}
		if got.Number() != want.Number() {
			t.Fatalf("got %v, want %v", got.Number(), want.Number())
		}
	}
	r.jitState().unavailable = false
	// Now build a program-free snapshot of entry and verify bounded gathering.
	cl := jitGlobalClosureForTest(r, "entry")
	j := jitRegJobForTest(t, r, cl)
	defer jit.PutWorkspace(j.w)
	free := jitRegSnapshotOf(r.jitRegFeedbackFor(cl, j.p), nil)
	if free == nil {
		t.Fatal("expected program-free snapshot for entry")
	}
	gathered := 0
	for _, n := range free.s.walk.order {
		if n.s != nil {
			gathered++
		}
	}
	if gathered == 0 || gathered >= 22 {
		t.Errorf("gathered %d callees out of 27 reachable; want bounded (< 22) and > 0", gathered)
	}
	// Verify building from free produces identical SSA and zero callee misses.
	wantSSA := jitSnapBuildForTest(t, j, j.snap)
	free.s.program(j.p)
	gotSSA := jitSnapBuildForTest(t, j, free)
	if free.s.walk.missed {
		t.Errorf("bounded gather had a callee miss")
	}
	if gotSSA != wantSSA {
		t.Errorf("bounded snapshot SSA differs from live snapshot:\ngot:\n%s\nwant:\n%s", gotSSA, wantSSA)
	}
	t.Logf("entry gathered %d of 27 reachable callees with 0 misses", gathered)
}
