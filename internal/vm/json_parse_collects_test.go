package vm

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// TestJSONParseCollectsNothing holds what the parser relies on: it keeps values and
// layouts in Go's variables with no root (jsonParser), and a heap that collects at
// every safepoint makes no collection between a text's start and its end.
func TestJSONParseCollectsNothing(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &heap.Checks{Poison: true, Stress: heap.StressMinor}}})
	var text strings.Builder
	text.WriteString(`[`)
	for i := range 3000 {
		text.WriteString(`{"a":"` + strings.Repeat("x", i%300) + `","b":[1,2,{"c":"\u00e9"}],"a":3,"7":{"k` + strings.Repeat("y", i%50) + `":[]}},`)
	}
	text.WriteString(`0]`)
	s := r.newString(text.String())
	for _, records := range []bool{false, true} {
		before := r.heap.MemoryStats()
		if _, _, err := parseJSONOf[struct{}](r, s, records); err != nil {
			t.Fatal(err)
		}
		after := r.heap.MemoryStats()
		if after.MinorGCs != before.MinorGCs || after.MajorGCs != before.MajorGCs {
			t.Errorf("records %v: %d minor and %d major collections during a parse", records, after.MinorGCs-before.MinorGCs, after.MajorGCs-before.MajorGCs)
		}
	}
}

// TestJSONParseStopped stops a parse where the engine's heap has no memory left, by a
// memory limit and by the host's deadline. A parse asks for neither of the last two on
// its way, so that they come after it; the first ends it in the middle of a text, with
// values that only the parser's variables name. The next scripts parse as if nothing
// had been, and a collection finds the heap in order.
func TestJSONParseStopped(t *testing.T) {
	t.Parallel()
	texts := map[string]string{
		"objects": `"[" + '{"a":1,"b":"xy","a":[2]},'.repeat(N) + "0]"`,
		"nested":  `'{"k":[1,{"a":'.repeat(300) + "[" + '{"7":"xyz","b":{}},'.repeat(N) + "0]" + "}]}".repeat(300)`,
	}
	after := func(t *testing.T, r *Runtime) {
		for range 2 {
			r.ClearStop()
			r.heap.CollectMajor()
			v, err := entryRun(t, r, `(() => { const s = '[{"a":1,"b":"xy","a":[2]},{"7":"xyz","b":{}}]'; let n = 0;
				for (let i = 0; i < 300; i++) if (JSON.stringify(JSON.parse(s)) + JSON.stringify(JSON.parse(s, (k, v) => v)) === '[{"a":[2],"b":"xy"},{"7":"xyz","b":{}}]'.repeat(2)) n++;
				return "" + n })()`)
			if err != nil || r.strGo(v.String()) != "300" {
				t.Fatalf("the next script: %v, %v", v, err)
			}
		}
	}
	checks := &heap.Checks{Poison: true, VerifyHeap: true}
	for name, text := range texts {
		for _, reviver := range []string{"", ", (k, v, c) => v"} {
			t.Run(name+reviver, func(t *testing.T) {
				t.Parallel()
				heavy(t)
				within := 0
				for _, n := range []string{"1e5", "2e5", "3e5", "4e5"} {
					r := newTestRuntime(t, Config{HeapHooks: &heap.ReserveHooks{MaxCageBytes: 32 << 20}, test: &testConfig{heapChecks: checks}})
					var parsing, parsed bool
					for name, f := range map[string]func(){"parsing": func() { parsing = true }, "parsed": func() { parsed = true }} {
						r.objSetOwnRaw(r.global, r.atoms.intern(name), r.NewFunction(name, 0, func(*Runtime, Value, []Value) (Value, error) { f(); return Undefined, nil }), propDefault)
					}
					_, err := entryRun(t, r, "{ const s = "+strings.ReplaceAll(text, "N", n)+"; parsing(); JSON.parse(s"+reviver+"); parsed() }")
					if err != nil && !errors.Is(err, ErrMemoryLimit) {
						t.Fatalf("%s: %v", n, err)
					}
					if err != nil && parsing && !parsed {
						within++
					}
					if !r.AbnormalClosed() {
						after(t, r)
					}
				}
				if within == 0 {
					t.Error("no parse was stopped")
				}
			})
		}
	}
	t.Run("a limit", func(t *testing.T) {
		t.Parallel()
		heavy(t)
		r := newTestRuntime(t, Config{MemoryLimit: 8 << 20, test: &testConfig{heapChecks: checks}})
		if _, err := entryRun(t, r, "{ const s = "+strings.ReplaceAll(texts["objects"], "N", "1e5")+"; const kept = []; for (;;) kept.push(JSON.parse(s)) }"); !errors.Is(err, ErrMemoryLimit) {
			t.Fatalf("got %v, want %v", err, ErrMemoryLimit)
		}
		after(t, r)
	})
	t.Run("a deadline", func(t *testing.T) {
		t.Parallel()
		r := newTestRuntime(t, Config{test: &testConfig{heapChecks: checks}})
		ctx, cancel := context.WithCancel(context.Background())
		r.SetContext(ctx)
		time.AfterFunc(20*time.Millisecond, cancel)
		if _, err := entryRun(t, r, "{ const s = "+strings.ReplaceAll(texts["objects"], "N", "1e4")+"; for (;;) JSON.parse(s) }"); !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v, want %v", err, context.Canceled)
		}
		r.SetContext(context.Background())
		after(t, r)
	})
}

// TestReviverParses has a reviver parse again, with a reviver and without, in a heap
// that collects at every safepoint: the texts have the same places and keys, by which
// a parse guesses at layouts, and what the outer one made lives through it.
func TestReviverParses(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{test: &testConfig{heapChecks: &heap.Checks{Poison: true, Stress: heap.StressMinor}}})
	v, err := r.Run(compileForTest(t, `
		const text = '{"a":{"b":"x","c":[1,"y"]},"d":"z","a":{"b":"w","c":[2,{"3":"v"}]}}';
		const plain = JSON.stringify(JSON.parse(text));
		let wrong = 0, inner = 0;
		const again = (depth) => function (k, v, context) {
			if (depth === 0) return v;
			const p = JSON.parse(text), q = JSON.parse(text, again(depth - 1)), o = JSON.parse(text, (k, v) => v);
			inner++;
			if (JSON.stringify(p) !== plain || JSON.stringify(q) !== plain || JSON.stringify(o) !== plain) wrong++;
			if (typeof v === "string" && context.source !== JSON.stringify(v)) wrong++;
			return typeof v === "string" ? v + "" : v;
		};
		const out = JSON.stringify(JSON.parse(text, again(2)));
		[out === plain, wrong, inner, plain].join(" ")`))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := r.strGo(v.String()), `true 0 72 {"a":{"b":"w","c":[2,{"3":"v"}]},"d":"z"}`; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}
