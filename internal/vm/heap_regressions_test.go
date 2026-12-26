package vm

import (
	"strings"
	"testing"
)

// TestHeapRegExpBorrowZeroCopy verifies that zero-copy engine-heap string
// borrowing in RegExp replace and split produces exact results across ASCII
// and non-ASCII subjects, plain/literal/class/capture/named-group templates,
// capturing and limiting splits, empty-match advancement, and tight memory
// limits (ensuring groupsLayoutOf runs before EnterNoGC).
func TestHeapRegExpBorrowZeroCopy(t *testing.T) {
	t.Parallel()

	t.Run("ReplaceVariants", func(t *testing.T) {
		t.Parallel()
		r := newTestRuntime(t, Config{})
		defer r.Close()

		v, err := r.Run(compileForTest(t, `
			var big = "alpha-123 beta-456 gamma-789 ".repeat(200);
			var r1 = big.replace(/beta/g, "BETA");
			var r2 = big.replace(/[0-9]/g, "#");
			var r3 = big.replace(/([a-z]+)-([0-9]+)/g, "$2:$1");
			var r4 = big.replace(/(?<w>[a-z]+)-(?<n>[0-9]+)/g, "$<n>/$<w>");
			var wide = "café-12 naïve-34 ".repeat(40);
			var r5 = wide.replace(/café/g, "CAFÉ");
			var r6 = wide.replace(/(?<w>café|naïve)-(?<n>[0-9]+)/g, "$<n>:$<w>");
			[
				r1.startsWith("alpha-123 BETA-456 gamma-789 "),
				r1.length === big.length,
				r2.startsWith("alpha-### beta-### gamma-### "),
				r3.startsWith("123:alpha 456:beta 789:gamma "),
				r4.startsWith("123/alpha 456/beta 789/gamma "),
				r5.startsWith("CAFÉ-12 naïve-34 "),
				r6.startsWith("12:café 34:naïve "),
			].every(Boolean);
		`))
		if err != nil {
			t.Fatalf("replace variants: %v", err)
		}
		if v != True {
			t.Fatalf("replace variants returned %v, want true", v)
		}
	})

	t.Run("NamedGroupReplaceUnderMemoryLimit", func(t *testing.T) {
		t.Parallel()
		r := newTestRuntime(t, Config{MemoryLimit: 16 << 20})
		defer r.Close()

		v, err := r.Run(compileForTest(t, `
			var s = "a=1,b=2,c=3,".repeat(1200);
			var out = s.replace(/(?<k>[a-z])=(?<v>[0-9])/g, "$<v>:$<k>");
			out.length === s.length && out.startsWith("1:a,2:b,3:c,") && out.endsWith("3:c,");
		`))
		if err != nil {
			t.Fatalf("named-group replace under memory limit: %v", err)
		}
		if v != True {
			t.Fatalf("named-group replace returned %v, want true", v)
		}
	})

	t.Run("SplitZeroCopy", func(t *testing.T) {
		t.Parallel()
		r := newTestRuntime(t, Config{})
		defer r.Close()

		v, err := r.Run(compileForTest(t, `
			var s = "one,two,,three;four";
			var a1 = s.split(/[,;]/);
			var a2 = s.split(/([,;])/, 4);
			var a3 = s.split(/[,;]/, 0);
			var a4 = "a😀b😀c".split(/😀/u);
			var a5 = "ab".split(/(?:)/);
			[
				a1.join("|") === "one|two||three|four",
				a2.join("|") === "one|,|two|,",
				a3.length === 0,
				a4.join("|") === "a|b|c",
				a5.join("|") === "a|b",
			].every(Boolean);
		`))
		if err != nil {
			t.Fatalf("split zero-copy: %v", err)
		}
		if v != True {
			t.Fatalf("split zero-copy returned %v, want true", v)
		}
	})

	t.Run("SplitComplexityErrorLeavesNoGC", func(t *testing.T) {
		t.Parallel()
		r := newTestRuntime(t, Config{})
		defer r.Close()

		_, err := r.Run(compileForTest(t, `
			("a".repeat(40) + "b").split(/(a+)+c/);
		`))
		if err == nil || !strings.Contains(err.Error(), "SyntaxError") {
			t.Fatalf("expected SyntaxError on catastrophic split, got %v", err)
		}
		if r.NoGC() != 0 || r.Heap().NoGC() != 0 {
			t.Fatalf("noGC leaked after complexity error: rt=%d heap=%d", r.NoGC(), r.Heap().NoGC())
		}
	})
}

// TestHeapNativeAllocFastPaths verifies native engine-heap bump-allocation and
// call/index fast paths along with their guard invalidations: RNewW with
// LeafSetThis inline initialization and prototype invalidation, RApplyArgs
// inside a Class.create()-style constructor, RNewArrayE/RNewArrayK with
// Array.prototype.push/pop, and RSetIndex fillHole/arrayAppend with a
// small-shape prototype setter guard.
func TestHeapNativeAllocFastPaths(t *testing.T) {
	t.Parallel()

	t.Run("NewWLeafSetThisAndProtoGuards", func(t *testing.T) {
		t.Parallel()
		r := newTestRuntime(t, Config{})
		defer r.Close()

		v, err := r.Run(compileForTest(t, `
			function Pair(a, b, c) {
				this.z = c;
				this.x = a;
				this.y = b;
			}
			var sum = 0;
			for (var i = 0; i < 40; i++) {
				var p = new Pair(i, i + 1);
				if (p.z !== undefined) throw new Error("missing arg should be undefined");
				sum += p.x + p.y;
			}
			// Installing a setter on Pair.prototype must invalidate the fast path.
			var setCalls = 0;
			Object.defineProperty(Pair.prototype, "x", {
				set: function(v) { setCalls += v; },
				configurable: true,
			});
			var p2 = new Pair(7, 8, 9);
			if (setCalls !== 7 || p2.y !== 8 || p2.z !== 9) {
				throw new Error("setter guard missed: " + setCalls);
			}
			// Reassigning Pair.prototype must also be respected.
			Pair.prototype = { tag: "newProto" };
			var p3 = new Pair(1, 2, 3);
			sum === (39 * 40) + 40 && p3.tag === "newProto" && p3.x === 1 && p3.y === 2 && p3.z === 3;
		`))
		if err != nil {
			t.Fatalf("newW leafSetThis: %v", err)
		}
		if v != True {
			t.Fatalf("newW leafSetThis returned %v, want true", v)
		}
	})

	t.Run("ApplyArgsInConstructorForwarder", func(t *testing.T) {
		t.Parallel()
		r := newTestRuntime(t, Config{})
		defer r.Close()

		v, err := r.Run(compileForTest(t, `
			function createClass() {
				return function() {
					this.initialize.apply(this, arguments);
				};
			}
			var Vec = createClass();
			Vec.prototype = {
				initialize: function(x, y, z) {
					this.x = x;
					this.y = y;
					this.z = z;
				},
			};
			var total = 0;
			for (var i = 0; i < 50; i++) {
				var v = new Vec(i, i * 2, i * 3);
				total += v.x + v.y + v.z;
			}
			// Replacing Function.prototype.apply must invalidate the fast path.
			var origApply = Function.prototype.apply;
			var customCalls = 0;
			Function.prototype.apply = function(t, a) {
				customCalls++;
				return origApply.call(this, t, a);
			};
			var v2 = new Vec(1, 2, 3);
			Function.prototype.apply = origApply;
			total === 6 * (49 * 50 / 2) && customCalls === 1 && v2.x === 1 && v2.y === 2 && v2.z === 3;
		`))
		if err != nil {
			t.Fatalf("applyArgs in constructor: %v", err)
		}
		if v != True {
			t.Fatalf("applyArgs returned %v, want true", v)
		}
	})

	t.Run("ArrayPushPopAndSetIndexProtoGuard", func(t *testing.T) {
		t.Parallel()
		r := newTestRuntime(t, Config{})
		defer r.Close()

		v, err := r.Run(compileForTest(t, `
			var ok = true;
			for (var i = 0; i < 40; i++) {
				var a = [];
				if (a.pop() !== undefined) ok = false;
				if (a.push(i) !== 1) ok = false;
				if (a.push(i + 1) !== 2) ok = false;
				if (a.pop() !== i + 1) ok = false;
				if (a.length !== 1 || a[0] !== i) ok = false;
				// Hole fill + append.
				var b = [1, , 3];
				b[1] = 2;
				b[3] = 4;
				if (b.length !== 4 || b[1] !== 2 || b[3] !== 4) ok = false;
			}
			// Small-shape Array.prototype setter at index 1 must be honored by
			// both fillHole (b[1] = ...) and arrayAppend (c[1] = ...).
			var setterHits = 0;
			Object.defineProperty(Array.prototype, 1, {
				set: function(v) { setterHits += v; },
				configurable: true,
			});
			var h = [10, , 30];
			h[1] = 20;
			var c = [10];
			c[1] = 5;
			delete Array.prototype[1];
			ok && setterHits === 25;
		`))
		if err != nil {
			t.Fatalf("array push/pop/setIndex: %v", err)
		}
		if v != True {
			t.Fatalf("array push/pop/setIndex returned %v, want true", v)
		}
	})
}
