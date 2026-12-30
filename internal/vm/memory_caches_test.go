package vm

import (
	"fmt"
	"testing"
)

// TestMemoryMeterCountsWhatIsKeptToFindAgain: what the runtime keeps only to
// find it again, and a script can make as large as it likes, is measured, and
// is what a script over its limit has let go of first: the patterns of
// RegExp literals, and the keys a for...in has listed, with the layout or the
// record they are of where its object is gone.
func TestMemoryMeterCountsWhatIsKeptToFindAgain(t *testing.T) {
	t.Parallel()
	const n = 20000
	for _, c := range []struct {
		name, src   string
		least, most int64 // of what is kept, by itself
		keys        bool
	}{
		{"nothing", `0`, 0, 0, false},
		{"patterns of literals", `for (let i = 0; i < 100; i++) new Function("s", "return /" + "ab".repeat(n / 10) + i + "/.test(s)")("abc"); dropCache()`, 16 * n, 80 * n, false},
		{"patterns of literals not matched", `for (let i = 0; i < 100; i++) new Function("return /" + "ab".repeat(n / 10) + i + "/")(); dropCache()`, 16 * n, 80 * n, false},
		// A key listed is 12 bytes, its string some 24 and its place among those 4, one of a layout 12
		// and as many in its index, and one of a record a value and a number.
		{"keys of an object", `return named()`, 41 * n, 48 * n, true},
		{"keys of an object that is gone", `named()`, 60 * n, 96 * n, true},
		{"keys of a record", `return indexed()`, 30 * n, 42 * n, true},
		{"keys of a record that is gone", `indexed()`, 46 * n, 84 * n, true},
	} {
		for _, native := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s native %v", c.name, native), func(t *testing.T) {
				t.Parallel()
				r := newTestRuntime(t, Config{MemoryLimit: 1 << 40, JIT: jitBuilt && native}.withNative(native))
				r.SetEvaluator(captureEvaluator)
				define := func(name string, f func() bool) {
					r.objSetOwnRaw(r.global, r.atoms.intern(name), Obj(r.newNativeFunc(name, 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
						return Bool(f()), nil
					})), propDefault)
				}
				var kept, again int64
				define("dropCache", func() bool { r.regexpCache = nil; return true })
				define("look", func() bool {
					if c.keys && r.dictKeys.keys == nil {
						return false // a collection has let go of them
					}
					with := r.meter.walk(r)
					r.cachesLetGo()
					without := r.meter.walk(r)
					kept, again = with-without, r.meter.walk(r)-without
					return true
				})
				if v, err := r.Run(compileForTest(t, fmt.Sprintf(`const n = %d; let looked = false
					function list(o) { for (const k in o) return o }
					function named() { const o = {}; for (let i = 0; i < n; i++) o["key" + i] = 1; delete o.key3; return list(o) }
					function indexed() { const o = {}; for (let i = 0; i < n; i++) o[i * 7 + 1e6] = 1; return list(o) }
					function work() { %s }
					for (let i = 0; i < 20 && !looked; i++) { const kept = work(); looked = look() }
					looked`, n, c.src))); err != nil || !v.BoolValue() {
					t.Fatalf("looked %v, %v", v.BoolValue(), err)
				}
				t.Logf("%d bytes kept", kept)
				if kept < c.least || kept > c.most {
					t.Errorf("%d bytes are let go of, want %d to %d", kept, c.least, c.most)
				}
				if again != 0 {
					t.Errorf("a second walk counts %d bytes more", again)
				}
			})
		}
	}
}

// TestMemoryLimitHoldsPatternsOfLiterals: a script that evaluates one long
// RegExp literal after another, and keeps none, goes on for as long as it likes,
// the runtime keeping no more of their patterns than the limit has room for.
func TestMemoryLimitHoldsPatternsOfLiterals(t *testing.T) {
	// Serial: measures Go's heap.
	const limit = 16 << 20
	r := newTestRuntime(t, Config{MemoryLimit: limit})
	r.SetEvaluator(captureEvaluator)
	at, held := liveBytes(r), int64(0)
	r.objSetOwnRaw(r.global, r.atoms.intern("look"), Obj(r.newNativeFunc("look", 0, func(r *Runtime, _ Value, _ []Value) (Value, error) {
		held = max(held, liveBytes(r)-at)
		return Undefined, nil
	})), propDefault)
	// The turns of the inner loop have the limit looked at.
	if _, err := r.Run(compileForTest(t, `for (let i = 0; i < 200; i++) {
		new Function("s", "return /" + "ab".repeat(5e4) + i + "/.test(s)")("abc");
		for (let k = 0; k < 2000; k++);
		if (i % 40 == 39) look()
	}`)); err != nil {
		t.Error(err)
	}
	t.Logf("%.1f MB held", float64(held)/(1<<20))
	if held > limit*5/4 {
		t.Errorf("%d bytes held under a limit of %d", held, limit)
	}
}
