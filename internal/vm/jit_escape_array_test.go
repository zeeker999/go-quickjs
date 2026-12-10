//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"testing"
)

// TestJITEscapeArrays exercises arrays as escape analysis candidates across
// all supported forms: literals ([], [a, b], shared constant [10, 20],
// string ['a', 'b']), new Array(), new Array(n <= 16) with holes, and
// new Array(a, b, ...); constant-index reads and writes; dynamic-index
// loads on 1- and 2-element arrays (including out-of-bounds and mixed types);
// partial escape on a rare branch; exit materialization preserving holes and
// nested objects; NoElements protector invalidation; constructor reassignment;
// and push/pop materialization.
func TestJITEscapeArrays(t *testing.T) {
	// Serial: the write-barrier flag (jitMarkingForTest).
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const src = `
function pairHelper(a, b) {
	return [a + b, a - b];
}
function tupleLit(n) {
	var s = 0;
	for (var i = 0; i < n; i++) {
		var p = pairHelper(i, 3);
		var q = [10, 20];
		var r = ["ab", "cd"];
		s += p[0] + p[1] + q[0] + q[1] + p.length + r[0].length;
	}
	return s;
}
function newArrayFixed(n) {
	var s = 0;
	for (var i = 0; i < n; i++) {
		var empty = new Array();
		var fixed = new Array(4);
		fixed[0] = i;
		fixed[2] = i + 5;
		var multi = new Array(i, i + 1, i + 2);
		var hole = fixed[1];
		s += empty.length + fixed[0] + fixed[2] + (hole === undefined ? 1 : 100) + multi[0] + multi[2] + multi.length;
	}
	return s;
}
function dynSelect(n, idx1, idx2) {
	var s = 0;
	for (var i = 0; i < n; i++) {
		var one = [i + 10];
		var two = [i, i * 2 + 1];
		var k1 = i === idx1 ? 1 : 0;
		var k2 = i === idx2 ? 2 : (i & 1);
		var v1 = one[k1];
		var v2 = two[k2];
		s += (v1 === undefined ? -1 : v1) + (v2 === undefined ? -2 : v2);
	}
	return s;
}
function dynSelectMixed(n) {
	var s = 0;
	for (var i = 0; i < n; i++) {
		var a = [i + 0.5, "ok"];
		var b = [{ v: i }, { v: i + 3 }];
		var v = a[0];
		var o = b[i & 1];
		s += v + o.v + (a[i & 1] === "ok" ? 1 : 0);
	}
	return s;
}
var partialBox = { kept: null };
function partialEscape(n) {
	var s = 0, box = partialBox;
	for (var i = 0; i < n; i++) {
		var a = [i, i + 10];
		a[0] = i * 2;
		s += a[0] + a[1];
		if (i === n - 5) box.kept = a;
	}
	var kept = box.kept;
	return s + ":" + Array.isArray(kept) + ":" + kept.length + ":" + kept[0] + ":" + kept[1];
}
function exitMaterialize(n, deoptAt) {
	var s = 0;
	for (var i = 0; i < n; i++) {
		var a = new Array(3);
		a[0] = i;
		a[2] = i + 7;
		var nested = [a, { x: i }];
		if (i === deoptAt) {
			// Force exit/materialization by reading out-of-bounds or stringifying via host.
			return Array.isArray(a) + ":" + a.length + ":" + (0 in a) + ":" + (1 in a) + ":" + (2 in a) + ":" + a[0] + ":" + a[2] + ":" + (nested[0] === a) + ":" + nested[1].x;
		}
		s += nested[0][0] + nested[0][2] + nested[1].x;
	}
	return "sum:" + s;
}
function pushPop(n) {
	var s = 0;
	for (var i = 0; i < n; i++) {
		var a = [];
		a.push(i);
		a.push(i + 1);
		s += a.pop() + a.length;
	}
	return s;
}
function nestedMerge(n) {
	var s = 0;
	for (var i = 0; i < n; i++) {
		var p = (i & 1) ? [i, 1] : [1, i];
		s += p[0] * 3 + p[1];
	}
	return s;
}
`
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			if marking {
				jitMarkingForTest(t)
			}
			rts := regNativeRuntimes(t, src)
			rts[0].jitStress = jitStressConfig{}
			calls := []struct {
				name string
				args []Value
			}{
				{"tupleLit", []Value{Float(800)}},
				{"newArrayFixed", []Value{Float(800)}},
				{"dynSelect", []Value{Float(800), Float(-1), Float(-1)}},
				{"dynSelect", []Value{Float(800), Float(750), Float(-1)}},
				{"dynSelect", []Value{Float(800), Float(-1), Float(750)}},
				{"dynSelectMixed", []Value{Float(800)}},
				{"partialEscape", []Value{Float(2000)}},
				{"exitMaterialize", []Value{Float(2000), Float(-1)}},
				{"exitMaterialize", []Value{Float(2000), Float(1700)}},
				{"pushPop", []Value{Float(2000)}},
				{"nestedMerge", []Value{Float(2000)}},
			}
			var got [2]string
			for i, r := range rts {
				for range 3 {
					for _, tc := range calls {
						fn, _ := r.GetProp(Obj(r.Global()), r.Intern(tc.name))
						v, err := r.Call(fn, Undefined, tc.args)
						got[i] += tc.name + "=" + regNativeShow(r, v, err) + ";"
					}
				}
			}
			if got[0] != got[1] {
				t.Fatalf("JIT != interp:\nJIT:    %s\ninterp: %s", got[0], got[1])
			}
			// Verify escape analysis actually eliminated allocations for the
			// non-escaping array functions.
			r := rts[0]
			for _, name := range []string{"tupleLit", "newArrayFixed", "dynSelect", "partialEscape", "nestedMerge"} {
				code, n := regRebuiltVirtualsForTest(t, r, name)
				if !code {
					t.Fatalf("%s: not compiled", name)
				}
				if n == 0 {
					t.Errorf("%s: expected Virtuals > 0, got 0", name)
				}
			}
		})
	}
}

// TestJITEscapeArrayProtectorAndCtor verifies that a virtual array reading or
// writing holes invalidates when Array.prototype gets an indexed property
// (NoElements protector), and that new Array(...) respects Array reassignment.
func TestJITEscapeArrayProtectorAndCtor(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const src = `
function readHole(n) {
	var s = 0;
	for (var i = 0; i < n; i++) {
		var a = new Array(3);
		a[0] = i;
		var h = a[1];
		s += a[0] + (h === undefined ? 0 : h);
	}
	return s;
}
function makePair(n) {
	var s = 0;
	for (var i = 0; i < n; i++) {
		var a = new Array(i, 2);
		s += a[0] + a[1];
	}
	return s;
}
`
	rts := regNativeRuntimes(t, src)
	rts[0].jitStress = jitStressConfig{}
	var got [2]string
	for i, r := range rts {
		rh, _ := r.GetProp(Obj(r.Global()), r.Intern("readHole"))
		mp, _ := r.GetProp(Obj(r.Global()), r.Intern("makePair"))
		for range 3 {
			v, err := r.Call(rh, Undefined, []Value{Float(600)})
			got[i] += regNativeShow(r, v, err) + ";"
			v, err = r.Call(mp, Undefined, []Value{Float(600)})
			got[i] += regNativeShow(r, v, err) + ";"
		}
		// Break NoElements protector by putting an element on Array.prototype[1].
		if _, err := r.Run(compileForTest(t, `Array.prototype[1] = 10;`)); err != nil {
			t.Fatal(err)
		}
		v, err := r.Call(rh, Undefined, []Value{Float(600)})
		got[i] += "afterProto=" + regNativeShow(r, v, err) + ";"
		// Reassign global Array constructor.
		if _, err := r.Run(compileForTest(t, `Array = function(a, b) { return { 0: a * 10, 1: b * 10 }; };`)); err != nil {
			t.Fatal(err)
		}
		v, err = r.Call(mp, Undefined, []Value{Float(600)})
		got[i] += "afterCtor=" + regNativeShow(r, v, err) + ";"
	}
	if got[0] != got[1] {
		t.Fatalf("JIT %q != interp %q", got[0], got[1])
	}
}
