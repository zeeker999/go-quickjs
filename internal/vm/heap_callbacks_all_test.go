package vm

import (
	"fmt"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// TestEveryBuiltinAsCallbackCollects: whichever built-in, getter or setter of
// the globals' is a built-in's callback, whatever it is called on, no more is
// allocated from one collection to the next than what brings one. Some are
// applied without a call counted or a frame pushed (mathCall, pureElemOp, the
// native leaves), and nothing of them came to a safepoint: a map by String let go
// of nothing until its end.
func TestEveryBuiltinAsCallbackCollects(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("some minutes of a CPU")
	}
	const setup = `
		// Those wait, format a text of a locale's, slowly, or move all of a list
		// that grows.
		const skip = /^(Atomics\.(wait|waitAsync|pause)$|Intl|Temporal|Array\.prototype\.unshift)|Locale/
		const list = [], seen = new Set([globalThis])
		;(function walk(o, path) {
			for (const k of Reflect.ownKeys(o)) {
				const d = Reflect.getOwnPropertyDescriptor(o, k), at = path + "." + String(k)
				for (const [what, v] of [["", d.value], ["get ", d.get], ["set ", d.set]]) {
					if (v === null || typeof v !== "object" && typeof v !== "function" || seen.has(v)) continue
					seen.add(v)
					if (typeof v === "function" && !skip.test(at.slice(1))) list.push([what + at.slice(1), v])
					walk(v, at)
				}
			}
			const p = Object.getPrototypeOf(o)
			if (p && !seen.has(p)) { seen.add(p); walk(p, path + ".__proto__") }
		})(globalThis, "")
		const n = 200000
		const values = {
			numbers: Array.from({length: 5 * n}, (_, i) => i % 50 + (i + 1) / 2 ** 20), // of a small size, each of a text of its own
			texts: Array.from({length: n}, (_, i) => "text " + i),
			bigints: Array.from({length: n}, (_, i) => 2n ** 70n + BigInt(i)),
			objects: Array.from({length: n}, (_, i) => ({i})),
		}
		const selves = {
			undefined: () => undefined, text: () => "a text, of some length, with commas", number: () => 12345.678,
			array: () => [3, 1, 2, "x", 5], object: () => ({a: 1, b: 2, c: {}}), regexp: () => /t(e)x/g,
			map: () => new Map([[1, 2], [3, 4]]), set: () => new Set([1, 2, 3]), date: () => new Date(1e12),
			bytes: () => new Uint8Array(64), bigint: () => 2n ** 80n, func: () => function f(a, b) { return a },
			buffer: () => new ArrayBuffer(64), error: () => new Error("x"), symbol: () => Symbol("s"),
		}
		// Array.from gives its callback a value and its index, not the list.
		const from = Array.from, slice = Array.prototype.slice, call = Function.prototype.call.bind(Function.prototype.call)
		function probe(i, self, vals, m) {
			try { from(call(slice, values[vals], 0, m), list[i][1], selves[self]()); return true } catch (e) { return false }
		}
		list.length`
	const (
		first = 64
		whole = 50 << 20
	)
	const shards = 8
	for shard := range shards {
		t.Run(fmt.Sprint(shard), func(t *testing.T) {
			t.Parallel()
			r := newTestRuntime(t, Config{}.withNative(true))
			r.heap.SetChecks(heap.Checks{Poison: true})
			if !r.heap.ScansStack() {
				t.Skip("callbacks let go of nothing where the goroutine's stack is not read (KI-118)")
			}
			run := func(src string) (Value, error) {
				v, err := r.Run(compileForTest(t, src))
				if err == nil {
					err = r.runMicrotasks()
				}
				return v, err
			}
			n, err := run(setup)
			if err != nil {
				t.Fatal(err)
			}
			last, most := uint64(0), uint64(0)
			see := func() {
				now := r.heap.TotalAllocatedBytes()
				most, last = max(most, now-last), now
			}
			major, minor := r.heap.OnMajorStart, r.heap.OnBeforeMinor
			r.heap.OnMajorStart = func() { see(); major() }
			r.heap.OnBeforeMinor = func() {
				see()
				if minor != nil {
					minor()
				}
			}
			asked := 0
			for i := shard; i < int(n.Number()); i += shards {
				numbers, others := 0, 0
				for _, self := range []string{"undefined", "text", "number", "array", "object", "regexp", "map", "set", "date", "bytes", "bigint", "func", "buffer", "error", "symbol"} {
					for _, vals := range []string{"numbers", "texts", "bigints", "objects"} {
						before := r.heap.TotalAllocatedBytes()
						if numbers == 2 && vals == "numbers" || others == 1 && vals != "numbers" {
							continue // enough
						}
						if ok, err := run(fmt.Sprintf("probe(%d, %q, %q, %d)", i, self, vals, first)); err != nil || ok != True {
							continue // it throws
						}
						each := (r.heap.TotalAllocatedBytes() - before) / first
						n := uint64(200000)
						if vals == "numbers" {
							n *= 5
						}
						if n = min(n, whole/max(each, 1)); n*each < whole/2 {
							continue
						}
						if vals == "numbers" {
							numbers++
						} else {
							others++
						}
						r.heap.CollectMajor()
						last, most = r.heap.TotalAllocatedBytes(), 0
						if _, err := run(fmt.Sprintf("probe(%d, %q, %q, %d)", i, self, vals, n)); err != nil {
							t.Errorf("list[%d] on %s, of %s: %v", i, self, vals, err)
							continue
						}
						see()
						asked++
						// The list of a million results doubles at once.
						if most > callbacksMost+2*each+12<<20 {
							name, _ := run(fmt.Sprintf("list[%d][0]", i))
							t.Errorf("%s on %s, of %s: %d KB allocated from one collection to the next, of %d, %d bytes a call", r.describe(name), self, vals, most>>10, n*each>>10, each)
						}
					}
				}
			}
			t.Logf("%d functions, %d of their callbacks let go of much", int(n.Number())/shards, asked)
			if asked < 20 {
				t.Errorf("%d callbacks let go of anything much: the test tests little", asked)
			}
		})
	}
}
