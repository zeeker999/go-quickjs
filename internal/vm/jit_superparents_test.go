//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
)

// superParentsSetup makes classes whose constructors are closures of one
// code, Der's, over the parents each round names, and run(kind, n, count),
// which constructs count objects with n of them by turns and gives what
// they were.
var superParentsSetup = superParentsMake() + `
	class A { constructor(x) { this.a = x } }
	class Z extends A { constructor(x) { super(x); this.z = 9 } }
	class N extends A { }
	class NN extends N { }
	function Plain(x) { this.a = x; this.q = 4 }
	class R { constructor(x) { this.a = x; if (x % 3 === 0) return { r: x } } }
	class T { constructor(x) { this.t = new.target.name + new.target.k } }
	class F { f = 3; g = 4 }
	class Rest { constructor(...r) { this.a = r.length * 10 + r[1] } }
	class Args { constructor() { this.a = arguments.length * 10 + arguments[1] } }
	class More { constructor(a, b, c) { this.a = c === undefined ? b : 0 } }
	const over = (B, k) => { class Der extends B { constructor(x) { super(x, 5); this.b = k + x } }; Der.k = k; return Der };
	const captures = k => class { constructor(x) { this.a = x + k } };
	const show = o => Object.keys(o).map(k => k + o[k]).join();
	const kinds = {
		one: k => over(A, k),
		captured: k => over(captures(k), k),
		coded: k => over(coded[k], k),
		mixed: k => over([A, Z, N, Plain, R, NN, Object, T, F, Array, Rest, Args, More][k % 13], k),
		back: k => over([Args, Rest, Array, NN, R, Z, Plain, N, T, A][k % 10], k),
		byDefault: k => { const P = captures(k); return over(class extends P { }, k) },
	};
	const live = {};
	function run(kind, n, count) {
		const id = kind + n;
		return sites[id](live[id] ||= Array.from({ length: n }, (_, k) => kinds[kind](k)), count);
	}
	// Four classes, each constructed at a site of its own.
	function apart(kind, count) {
		const id = kind + 'apart', [P, Q, R, S] = live[id] ||= Array.from({ length: 4 }, (_, k) => kinds[kind](k));
		let h = 0;
		for (let i = 0; i < count; i += 4) {
			for (const o of [new P(i), new Q(i + 1), new R(i + 2), new S(i + 3)]) h = (h * 31 + (o.a | 0) + (o.b | 0)) | 0;
		}
		return h;
	}
	// A parent made anew every per constructions.
	function fresh(kind, count, per) {
		let h = 0, F;
		for (let i = 0; i < count; i++) {
			if (i % per === 0) F = kinds[kind](i);
			const o = new F(i);
			h = (h * 31 + o.a + o.b) | 0;
		}
		return h;
	}
	// The parent replaced: by ones that construct, by none and by what is no
	// constructor.
	const parents = [A, Z, null, () => 1, N, Math.max, A, {}, Object, new Proxy(Z, {}), Z.bind(null), captures(3), captures(4)];
	class Moved extends A { constructor(x) { super(x); this.m = 1 } }
	function moved(count, per) {
		let h = 0;
		for (let i = 0; i < count; i++) {
			if (i % per === 0) Object.setPrototypeOf(Moved, parents[i / per % parents.length]);
			let s;
			try { s = show(new Moved(i)) } catch (e) { s = e.name + e.message }
			for (let j = 0; j < s.length; j++) h = (h * 31 + s.charCodeAt(j)) | 0;
		}
		return h;
	}
	// The class a skipped parent extends replaced.
	class Skipped extends A { }
	class OverSkipped extends Skipped { constructor(x) { super(x); this.o = 1 } }
	function skipped(count, per) {
		let s = '', n = 0;
		for (let i = 0; i < count; i++) {
			if (i % per === 0) Object.setPrototypeOf(Skipped, n++ & 1 ? Plain : A);
			const t = Object.keys(new OverSkipped(i)).join('');
			if (!s.endsWith(t)) s += ' ' + t;
		}
		return s;
	}
	// A parent that replaces itself while it runs.
	class Changes { constructor(x) { this.c = x; if (x % 2 === 0) Object.setPrototypeOf(Changed, Z) } }
	class Changed extends Changes { constructor(x) { super(x); if (x % 3 === 0) Object.setPrototypeOf(Changed, Changes) } }
	function changed(count) {
		let h = 0;
		for (let i = 0; i < count; i++) { const o = new Changed(i); h = (h * 31 + (o.c | 0) + (o.z | 0)) | 0 }
		return h;
	}
	// A second super(), after one that returned, by classes of one code over
	// parents of two.
	const twice = B => class extends B { constructor(x) { super(x); if (x % 7 === 0) super(x + 1); this.b = 1 } };
	const Twices = [twice(A), twice(Z), twice(A)];
	function second(count) {
		let errors = '', n = 0;
		for (let i = 0; i < count; i++) try { new Twices[i % 3](i); n++ } catch (e) { if (!errors.includes(e.name)) errors += e.name }
		return errors + n;
	}
`

var (
	superParentsKinds = []string{"one", "captured", "coded", "mixed", "back", "byDefault"}
	superParentsLive  = []int{1, 2, 4, 5, 13}
)

// superParentsMake is what superParentsSetup's run constructs at, a site of
// its own for each kind and number of classes, and coded, parents of codes
// of their own.
func superParentsMake() string {
	var b strings.Builder
	b.WriteString("const coded = [")
	for k := range 13 {
		fmt.Fprintf(&b, "class { constructor(x) { this.a = x; this.p%[1]d = %[1]d } },", k)
	}
	b.WriteString("], sites = {")
	for _, kind := range superParentsKinds {
		for _, n := range superParentsLive {
			fmt.Fprintf(&b, `%s%d(Fs, count) {
				let h = 0, last;
				for (let i = 0; i < count; i++) {
					const F = Fs[i %% Fs.length];
					last = new F(i);
					if (!(last instanceof F) && last.r === undefined) return "not of F";
					if (i %% 7 === 0) { const s = show(last); for (let j = 0; j < s.length; j++) h = (h * 31 + s.charCodeAt(j)) | 0 }
				}
				return h + show(last);
			},`, kind, n)
		}
	}
	b.WriteString("};")
	return b.String()
}

func superParentsRounds() []string {
	var rounds []string
	for range 2 {
		for _, kind := range superParentsKinds {
			for _, n := range superParentsLive {
				rounds = append(rounds, fmt.Sprintf(`run('%s', %d, 300)`, kind, n))
			}
			rounds = append(rounds, fmt.Sprintf(`apart('%s', 300)`, kind))
		}
		rounds = append(rounds, `fresh('one', 600, 20)`, `fresh('captured', 600, 20)`, `fresh('captured', 100, 1)`, `fresh('byDefault', 600, 20)`,
			`moved(1300, 50)`, `moved(300, 1)`, `skipped(600, 100)`, `changed(300)`, `second(300)`)
	}
	return rounds
}

// superParentsExact are a few of superParentsRounds' answers, Node's.
var superParentsExact = []struct{ round, want string }{
	{`skipped(600, 100)`, " ao aqo ao aqo ao aqo"},
	{`second(300)`, "ReferenceError257"},
	{`run('mixed', 13, 13).slice(-11)`, "a5,b24"},
	{`run('coded', 4, 4).slice(-12)`, "a3,p33,b6"},
}

// A super() native code makes constructs with the prototype of the class
// whose constructor runs, whichever closure of its code that is, checked by
// the object or by the code it runs: classes of one code over parents of
// one code, of codes of their own, of every kind of constructor, made anew
// and by turns; the parent replaced between constructions and by the parent
// itself; and a second super(). Every answer is the interpreter's.
func TestJITSuperParents(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range []bool{false, true} {
		for _, stress := range []jitStressConfig{{}, {threshold: true, budget: 3, deopt: 7}} {
			t.Run(fmt.Sprintf("marking=%v/deopt=%d", marking, stress.deopt), func(t *testing.T) {
				t.Parallel()
				if marking {
					jitMarkingForTest(t)
				}
				r := jitAgreesForTestWith(t, stress, superParentsSetup, superParentsRounds()...)
				for _, c := range superParentsExact {
					v, err := r.Run(compileForTest(t, c.round))
					if err != nil {
						t.Fatal(err)
					}
					if got := r.strGo(v.String()); !strings.HasSuffix(got, c.want) {
						t.Errorf("%s: %q, want %q at its end", c.round, got, c.want)
					}
				}
			})
		}
	}
}

// jitSuperParentCalls is how many native calls the parents of
// superParentsSetup's Der have had.
func jitSuperParentCalls(r *Runtime) (n uint64) {
	for k, x := range r.jit.regLearned {
		if fn := k.Value(); fn != nil && fn.Name != "Der" && (fn.Kind == bytecode.KindConstructor || fn.Name == "Plain") {
			n += jitDerivedCalls(x)
		}
	}
	return n
}

// jitSuperLeft is how often the code of Der, superParentsSetup's class, was
// left for Go: its calls of Go, those it made as a native callee, and its
// exits; 0 before it has any.
func jitSuperLeft(r *Runtime) uint64 {
	for k, x := range r.jit.regLearned {
		if fn := k.Value(); fn != nil && fn.Name == "Der" {
			s := &x.ssaStats
			return s.goCalls + s.nestedGoCalls + s.calleeGoCalls + s.hosts + s.guards
		}
	}
	return 0
}

// The super() of classes of one code, each constructed at a site of its own,
// is a native call of each one's parent: up to jitCallTargets parents of
// codes of their own, or of one code. Compiled for one class, the code had
// left at every other's super(), and was judged slow for it.
func TestJITSuperOfLiveClasses(t *testing.T) {
	// Serial: counts exits and calls of Go.
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range []bool{false, true} {
		for _, c := range []struct {
			round  string
			native uint64 // native calls of the parents, at the least
		}{
			{`apart('one', 2000)`, 15900}, {`apart('coded', 2000)`, 15900}, {`apart('captured', 2000)`, 15900}, {`apart('mixed', 2000)`, 15900},
			{`apart('byDefault', 2000)`, 0}, {`run('one', 13, 2000)`, 0}, {`run('captured', 13, 2000)`, 0}, {`fresh('captured', 2000, 100)`, 0},
		} {
			if marking {
				jitMarkingForTest(t)
			}
			r := jitRuntimeForTest(t, Config{JIT: true})
			r.jitStress = jitStressConfig{}
			if _, err := r.Run(compileForTest(t, superParentsSetup)); err != nil {
				t.Fatal(err)
			}
			var left uint64
			for range 8 {
				before := jitSuperLeft(r)
				if _, err := r.Run(compileForTest(t, c.round)); err != nil {
					t.Fatal(err)
				}
				// A compile meanwhile counts afresh.
				if left = jitSuperLeft(r); left >= before {
					left -= before
				}
			}
			if left != 0 {
				t.Errorf("marking=%v, %s: the last 2000 constructions left the class's code %d times", marking, c.round, left)
			}
			if n := jitSuperParentCalls(r); n < c.native {
				t.Errorf("marking=%v, %s: %d of 16000 parents were native calls, want %d at least", marking, c.round, n, c.native)
			}
		}
	}
}
