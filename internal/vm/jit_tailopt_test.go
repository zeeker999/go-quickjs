//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// TestJITPolyViaNoHostExit checks that a polymorphic Function.prototype.call
// site (more than one target) compiles to GoCall rather than an unconditional
// ExitHost, keeping the caller native and not marked notNative.
func TestJITPolyViaNoHostExit(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const src = `
		"use strict";
		const fns = [
			function f0(a, b) { return this.k + a + b },
			function f1(a, b) { return this.k + a * 2 + b },
			function f2(a, b) { return this.k + a + b * 2 },
			function f3(a, b) { return this.k + a * 3 - b },
			function f4(a, b) { return this.k + a - b * 3 },
			function f5(a, b) { return this.k + (a ^ b) },
		];
		const box = {
			k: 7,
			_call(fn, a, b) { return fn.call(this, a, b) },
			call(fn, a, b) { return this._call(fn, a, b) },
		};
		function run(n) {
			let s = 0;
			for (let i = 0; i < n; i++) s += box.call(fns[i % fns.length], i & 7, (i >> 1) & 7);
			return s;
		}
	`
	ref := newTestRuntime(t, Config{})
	defer ref.Close()
	if _, err := ref.Run(compileForTest(t, src)); err != nil {
		t.Fatal(err)
	}
	want, err := ref.Run(compileForTest(t, `run(600)`))
	if err != nil {
		t.Fatal(err)
	}

	r := newTestRuntime(t, Config{JIT: true})
	defer r.Close()
	r.SetJITWarmUp(1, 1)
	if _, err := r.Run(compileForTest(t, src)); err != nil {
		t.Fatal(err)
	}
	for range 6 {
		got, err := r.Run(compileForTest(t, `run(600)`))
		if err != nil {
			t.Fatal(err)
		}
		if got.Number() != want.Number() {
			t.Fatalf("got %v, want %v", got.Number(), want.Number())
		}
	}
	st0 := r.RegNativeStats()
	got, err := r.Run(compileForTest(t, `run(600)`))
	if err != nil {
		t.Fatal(err)
	}
	if got.Number() != want.Number() {
		t.Fatalf("warm got %v, want %v", got.Number(), want.Number())
	}
	st1 := r.RegNativeStats()
	if n := st1.HostOps["call_method_w"] - st0.HostOps["call_method_w"]; n != 0 {
		t.Errorf("warm polymorphic Function.prototype.call made %d call_method_w host exits, want 0", n)
	}
}

// TestJITInlinedNonInlinedTailCall checks that a non-inlined tail call inside
// an inlined callee (e.g. a small wrapper called at a non-tail site that
// tail-calls a large function) runs natively at both shallow and deep stack
// depths without OpTailRoom host exits, while preserving exact stack traces
// (leaving the inlined wrapper out past tailCallDepth).
func TestJITInlinedNonInlinedTailCall(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const src = `
		"use strict";
		function bigTarget(x, fail) {
			if (fail) return new Error("trace").stack.indexOf("wrapper") >= 0 ? "has" : "omitted";
			// Large enough not to be inlined into wrapper.
			let a = x + 1, b = a * 2, c = b - 3, d = c + 4, e = d ^ 5;
			let f = e + a, g = f - b, h = g + c, i = h ^ d, j = i + e;
			let k = j + f, l = k - g, m = l + h, n = m ^ i, o = n + j;
			let p = o + k, q = p - l, r = q + m, s = r ^ n, u = s + o;
			let v = u + p, w = v - q, y = w + r, z = y ^ s;
			for (let t = 0; t < 3; t++) z = (z + t * 3 + x) | 0;
			return (z & 255) + a + b + c + d + e + f + g + h + i + j + k + l + m + n + o + p + q + r + s + u + v + w + y;
		}
		function wrapper(obj, fail) {
			return bigTarget(obj.x + 1, fail);
		}
		const oA = { x: 1, a: 1 };
		const oB = { b: 2, x: 2 };
		const oC = { c: 3, d: 4, x: 3 };
		const objs = [oA, oB, oC];
		function driver(n, fail) {
			let s = 0;
			for (let i = 0; i < n; i++) {
				const r = wrapper(objs[i % 3], fail);
				if (fail) return r;
				s += r;
			}
			return s;
		}
		function atDepth(d, n, fail) {
			if (d > 0) {
				const r = atDepth(d - 1, n, fail);
				return r;
			}
			return driver(n, fail);
		}
	`
	ref := newTestRuntime(t, Config{})
	defer ref.Close()
	if _, err := ref.Run(compileForTest(t, src)); err != nil {
		t.Fatal(err)
	}
	r := newTestRuntime(t, Config{JIT: true})
	defer r.Close()
	r.SetJITWarmUp(1, 1)
	if _, err := r.Run(compileForTest(t, src)); err != nil {
		t.Fatal(err)
	}
	check := func(expr string) {
		t.Helper()
		want, err := ref.Run(compileForTest(t, "String("+expr+")"))
		if err != nil {
			t.Fatalf("ref %s: %v", expr, err)
		}
		got, err := r.Run(compileForTest(t, "String("+expr+")"))
		if err != nil {
			t.Fatalf("jit %s: %v", expr, err)
		}
		if got.String().Go() != want.String().Go() {
			t.Fatalf("%s: got %q, want %q", expr, got.String().Go(), want.String().Go())
		}
	}
	for range 6 {
		check(`atDepth(0, 400, false)`)
		check(`atDepth(40, 400, false)`)
	}
	st0 := r.RegNativeStats()
	check(`atDepth(0, 500, false)`)
	check(`atDepth(40, 500, false)`)
	st1 := r.RegNativeStats()
	if n := st1.HostOps["tail_call_w"] - st0.HostOps["tail_call_w"]; n != 0 {
		t.Errorf("warm inlined non-inlined tail call made %d tail_call_w host exits, want 0", n)
	}
	// Stack trace parity: wrapper present when shallow, omitted when deep.
	check(`atDepth(0, 1, true)`)
	check(`atDepth(40, 1, true)`)
}

// TestJITBridgeHasTailCall checks that functions with tail calls enter
// optimized code via the bridge at both shallow and deep depths, handle
// self-tail-calls and cross-function windowTailJump (including to a callee
// that keeps arguments and exits to Go), and make shallow jitIn calls
// without refusing for HasTailCall.
func TestJITBridgeHasTailCall(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const src = `
		"use strict";
		function interpLeaf(x) { return x + 1 }
		function withArgs(n, a, b) {
			if (n === 0) return arguments.length * 100 + a + b;
			return tailA(n - 1, a + 1);
		}
		function tailB(n, acc) {
			if (n === 0) return acc;
			if (n === 1) return withArgs(0, acc, 7);
			return tailA(n - 1, acc + 2);
		}
		function tailA(n, acc) {
			if (n === 0) return acc;
			const v = interpLeaf(acc);
			return tailB(n - 1, v);
		}
		function selfTail(n, acc) {
			if (n === 0) return acc;
			return selfTail(n - 1, acc + 1);
		}
		function callerInterp(d, n) {
			if (d > 0) {
				const r = callerInterp(d - 1, n);
				return r;
			}
			let s = 0;
			for (let i = 0; i < 40; i++) {
				s += tailA(n, i) + selfTail(n, i);
			}
			return s;
		}
	`
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
			}
			ref := newTestRuntime(t, Config{})
			defer ref.Close()
			if _, err := ref.Run(compileForTest(t, src)); err != nil {
				t.Fatal(err)
			}
			r := newTestRuntime(t, Config{JIT: true})
			defer r.Close()
			r.SetJITWarmUp(1, 1)
			if _, err := r.Run(compileForTest(t, src)); err != nil {
				t.Fatal(err)
			}
			// Keep callerInterp and interpLeaf out of the optimizing tier so
			// callerInterp calls tailA/selfTail via the bridge and tailA calls
			// interpLeaf via jitIn.
			jitClosureOfForTest(t, r, "callerInterp").closureCode.jitRegRefused = true
			jitClosureOfForTest(t, r, "interpLeaf").closureCode.jitRegRefused = true

			check := func(expr string) {
				t.Helper()
				want, err := ref.Run(compileForTest(t, expr))
				if err != nil {
					t.Fatalf("ref %s: %v", expr, err)
				}
				got, err := r.Run(compileForTest(t, expr))
				if err != nil {
					t.Fatalf("jit %s: %v", expr, err)
				}
				if got.Number() != want.Number() {
					t.Fatalf("%s: got %v, want %v", expr, got.Number(), want.Number())
				}
			}
			for range 6 {
				check(`callerInterp(0, 12)`)
				check(`callerInterp(40, 12)`)
			}
			ins0, _, _ := r.JITBridgeCounts()
			check(`callerInterp(0, 10)`)
			check(`callerInterp(40, 200)`)
			ins1, _, _ := r.JITBridgeCounts()
			if ins1 <= ins0 {
				t.Errorf("HasTailCall functions were not entered via the bridge: bridgeIns stayed %d", ins1)
			}
		})
	}
}

// TestJITBridgeTailGiveCapturesAndFramed covers two edge cases of bridged
// HasTailCall levels:
//  1. A bridged non-capturing function taken over by Go (e.g. at a GoCall)
//     that then gives its frame via jitRegTailTo to a capturing callee which
//     ends with a tail call to a built-in (Array.prototype.map) invoking a
//     closure over its captured registers: nativeJITExitEnd must close the
//     callee's open upvalues before nativeEndFrame runs the tail call even
//     though top.c still names the original non-capturing caller.
//  2. A bridged HasTailCall function that calls an interpreted function via
//     jitIn (setting LevelFramed = 1) and then gives its frame in place via
//     windowTailJump to another callee (including one that keeps arguments),
//     which then makes another jitIn call or exits to Go.
func TestJITBridgeTailGiveCapturesAndFramed(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const src = `
		"use strict";
		function interpBump(x) { return x + 1 }
		function wrapGet(obj) { return obj.container[obj.key] + obj.tag }
		function capCallee(key, ctx) {
			const self = this;
			const node = this.node;
			const container = node[key];
			if (Array.isArray(container)) {
				return container.map(function (_, i) {
					return wrapGet({ container: container, key: i, tag: self.tag + ctx });
				});
			}
			return [container + ctx];
		}
		function entryGet(key, ctx) {
			const parts = key.split(".");
			if (parts.length === 1) {
				return this.cap(key, ctx);
			}
			return [parts.length];
		}
		function argsCallee(a, b) {
			const v = interpBump(a);
			return arguments.length * 100 + v + b;
		}
		function framedEntry(flag, a, b) {
			const v = interpBump(a);
			if (flag) {
				return argsCallee(v, b);
			}
			return v + b;
		}
		function driver(d, obj, key, ctx, flag) {
			if (d > 0) {
				const r = driver(d - 1, obj, key, ctx, flag);
				return r;
			}
			let sum = 0;
			for (let i = 0; i < 30; i++) {
				const arr = obj.get(key, ctx + (i & 3));
				for (let j = 0; j < arr.length; j++) sum += arr[j];
				sum += framedEntry(flag, i, 5);
			}
			return sum;
		}
		const holder = {
			tag: 10,
			node: { body: [1, 2, 3, 4], alt: 99 },
			get: entryGet,
			cap: capCallee,
		};
	`
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
			}
			ref := newTestRuntime(t, Config{})
			defer ref.Close()
			if _, err := ref.Run(compileForTest(t, src)); err != nil {
				t.Fatal(err)
			}
			r := newTestRuntime(t, Config{JIT: true})
			defer r.Close()
			r.SetJITWarmUp(1, 1)
			if _, err := r.Run(compileForTest(t, src)); err != nil {
				t.Fatal(err)
			}
			jitClosureOfForTest(t, r, "driver").closureCode.jitRegRefused = true
			jitClosureOfForTest(t, r, "interpBump").closureCode.jitRegRefused = true

			check := func(expr string) {
				t.Helper()
				want, err := ref.Run(compileForTest(t, expr))
				if err != nil {
					t.Fatalf("ref %s: %v", expr, err)
				}
				got, err := r.Run(compileForTest(t, expr))
				if err != nil {
					t.Fatalf("jit %s: %v", expr, err)
				}
				if got.Number() != want.Number() {
					t.Fatalf("%s: got %v, want %v", expr, got.Number(), want.Number())
				}
			}
			for range 6 {
				check(`driver(0, holder, "body", 3, true)`)
				check(`driver(40, holder, "body", 3, true)`)
				check(`driver(40, holder, "alt", 3, false)`)
			}
		})
	}
}
