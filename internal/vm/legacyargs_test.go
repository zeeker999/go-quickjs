package vm

import (
	"strings"
	"testing"
)

// legacyArgsSetup declares the functions legacyArgsForms calls. Each leaves in
// last what its f.arguments was once it had written its parameters: the count
// and the values, an object's as {}.
const legacyArgsSetup = `
	var last
	function show(a) {
		if (!a) return String(a)
		var s = a.length + ':'
		for (var i = 0; i < a.length; i++) s += (i ? ',' : '') + (a[i] === undefined ? '' : typeof a[i] === 'object' || typeof a[i] === 'function' ? '{}' : String(a[i]))
		return s
	}
	function none() { last = show(none.arguments); return 1 }
	function two(a, b) { b = 'B'; last = show(two.arguments); return 1 }
	function first(a) { a = 'A'; last = show(first.arguments); return 1 }
	function captured(a, b) { var g = function () { return a }; b = 'B'; last = show(captured.arguments); return 1 }
	function both(a, b) { var g = function () { return a }; a = 'A'; b = 'B'; last = show(both.arguments); return 1 }
	function second(a, b, c) { var g = function () { return b }; a = 'A'; b = 'B'; c = 'C'; last = show(second.arguments); return 1 }
	function defaults(a, b = 2) { a = 'A'; last = show(defaults.arguments); return 1 }
	function rest(a, ...b) { a = 'A'; last = show(rest.arguments); return 1 }
	function uses(a, b) { a = 'A'; arguments[1] = 'Q'; last = show(uses.arguments); return 1 }
	function evals(a, b) { a = 'A'; if (!a) eval('1'); last = show(evals.arguments); return 1 }
	function named(a, a, b) { a = 'A'; b = 'B'; last = show(named.arguments); return 1 }
	function namedCaptured(a, a, b) { var g = function () { return a }; b = 'B'; last = show(namedCaptured.arguments); return 1 }
	function P(a, b) { this.a = a; b = 'B'; last = show(P.arguments); this.b = b }
	function P3(a, b, c) { this.a = a; b = 'B'; last = show(P3.arguments); this.c = c }
	function PCaptured(a, b) { var g = function () { return a }; b = 'B'; last = show(PCaptured.arguments); this.g = g }
	class Implicit extends P3 {}
	class Implicit2 extends Implicit {}
	class Fields extends P3 { x = 1 }
	class Same extends P { constructor(x) { super(x, 8); this.q = 1 } }
	class More extends P { constructor(x) { super(x, 8, 9); this.q = 1 } }
	class Fewer extends P3 { constructor(x) { super(x); this.q = 1 } }
	class Spread extends P3 { constructor(...r) { super(...r); this.q = 1 } }
	var arr = [1, 2, 3], bound = P3.bind(null, 'b0'), o = {}
	Object.defineProperty(o, 's', { set: first })
	Object.defineProperty(o, 's2', { set: two })
	Object.defineProperty(o, 'sc', { set: captured })
	Object.defineProperty(o, 'g', { get: none })
	Object.defineProperty(o, 'g2', { get: two })
	class Heir { static put(v) { this.s = v } up(v) { super.s = v } }
	Heir.__proto__ = o; Object.setPrototypeOf(Heir.prototype, o)
	function deep(n, k) { if (n) { k = 'K'; return deep(n - 1, k, n) } last = show(deep.arguments); return 0 }
	function outer(n, k) { if (n) { k = 'K' + n; outer(n - 1, 5); if (n === 2) last = show(outer.arguments) } return 0 }
	function longer(f) { new f('w', 'x', 'y', 'z'); return new f(1) }
`

// legacyArgsForms are the ways a function is called, with what its f.arguments
// is under WithNodeQuirks: as many as the call passed, a parameter read as it
// is now where the function's frame alone keeps it, and as passed where a
// closure captures it, past the parameters, and where the parameter list is
// not simple or the function has arguments or a direct eval.
var legacyArgsForms = []struct{ name, src, want string }{
	{"new0", "new P()", "0:"},
	{"new1", "new P(1)", "1:1"},
	{"new2", "new P(1, 2)", "2:1,B"},
	{"new3", "new P(1, 2, 3)", "3:1,B,3"},
	{"newAsMany", "new P3(1, 2, 3)", "3:1,B,3"},
	{"newCaptured", "new PCaptured(1, 2)", "2:1,B"},
	{"newCapturedMore", "new PCaptured(1, 2, 3)", "3:1,B,3"},
	{"newAfterLonger", "longer(P)", "1:1"},
	{"newOfNew", "new P(new P(1), 2, 3)", "3:{},B,3"},
	{"newSpread", "new P(...arr)", "3:1,B,3"},
	{"newBound", "new bound(1, 2)", "3:b0,B,2"},
	{"reflectConstruct", "Reflect.construct(P, arr)", "3:1,B,3"},
	{"reflectConstructNewTarget", "Reflect.construct(P, arr, P3)", "3:1,B,3"},
	{"classImplicit", "new Implicit(1, 2)", "2:1,B"},
	{"classImplicitMore", "new Implicit(1, 2, 3, 4)", "4:1,B,3,4"},
	{"classImplicitTwice", "new Implicit2(1, 2)", "2:1,B"},
	{"classFields", "new Fields(1, 2)", "2:1,B"},
	{"superAsMany", "new Same(1)", "2:1,B"},
	{"superMore", "new More(1)", "3:1,B,9"},
	{"superFewer", "new Fewer(1)", "1:1"},
	{"superSpread", "new Spread(1, 2, 3, 4)", "4:1,B,3,4"},

	{"setter", "o.s = 1", "1:A"},
	{"setterTwo", "o.s2 = 1", "1:1"},
	{"setterCaptured", "o.sc = 1", "1:1"},
	{"setterInherited", "Heir.put(3)", "1:A"},
	{"setterSuper", "new Heir().up(3)", "1:A"},
	{"getter", "o.g", "0:"},
	{"getterTwo", "o.g2", "0:"},

	{"call", "two(1, 2, 3)", "3:1,B,3"},
	{"callFewer", "two(1)", "1:1"},
	{"callCaptured", "captured(1, 2, 3)", "3:1,B,3"},
	{"callCapturedFewer", "captured(1)", "1:1"},
	{"callBoth", "both(1, 2, 3)", "3:1,B,3"},
	{"callSecond", "second(1, 2, 3, 4)", "4:A,2,C,4"},
	{"callDefaults", "defaults(1, 2, 3)", "3:1,2,3"},
	{"callRest", "rest(1, 2, 3)", "3:1,2,3"},
	{"callArguments", "uses(1, 2, 3)", "3:1,2,3"},
	{"callEval", "evals(1, 2, 3)", "3:1,2,3"},
	{"callNamedTwice", "named(1, 2, 3, 4)", "4:1,A,B,4"},
	{"callNamedTwiceCaptured", "namedCaptured(1, 2, 3, 4)", "4:1,2,B,4"},
	{"callSpread", "two(...arr)", "3:1,B,3"},
	{"callMethod", "({ m: two }).m(1, 2, 3)", "3:1,B,3"},
	{"callTag", "two`a${1}b${2}`", "3:{},B,2"},
	{"callDeep", "deep(3, 1)", "3:0,K,1"},
	{"callItself", "outer(3, 1, 2)", "2:2,K2"},
}

// legacyArgsForTest runs form src n times in r, each in a function of its own,
// and returns what its f.arguments was, every other answer it gave after the
// first.
func legacyArgsForTest(t *testing.T, r *Runtime, src string, n int) string {
	t.Helper()
	fn := "function form() { " + src + " }\nfunction loop(n) { for (var i = 0; i < n; i++) form() }\n"
	if _, err := r.Run(compileForTest(t, legacyArgsSetup+fn)); err != nil {
		t.Fatal(err)
	}
	var got []string
	seen := map[string]bool{}
	for range n {
		v, err := r.Run(compileForTest(t, "last = '-'; loop(2); last"))
		if err != nil {
			t.Fatal(err)
		}
		if s := r.strGo(v.String()); !seen[s] {
			seen[s] = true
			got = append(got, s)
		}
	}
	return strings.Join(got, " then ")
}

// TestLegacyArgumentsForms pins f.arguments of every form of call, on the
// native handlers and on the Go table.
func TestLegacyArgumentsForms(t *testing.T) {
	t.Parallel()
	for _, native := range []bool{true, false} {
		for _, c := range legacyArgsForms {
			r := newTestRuntime(t, Config{NodeQuirks: true, test: &testConfig{native: switchOf(native)}})
			if got := legacyArgsForTest(t, r, c.src, 4); got != c.want {
				t.Errorf("native %v, %s: %s\ngot  %s\nwant %s", native, c.name, c.src, got, c.want)
			}
			r.Close()
		}
	}
}
