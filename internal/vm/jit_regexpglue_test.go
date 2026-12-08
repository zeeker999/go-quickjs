//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"bytes"
	"fmt"
	"os"
	"runtime"
	"sync"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/vm/internal/regexpgen"
	"github.com/go-quickjs/go-quickjs/internal/vm/regexproutines"
)

// TestRegExpRoutinesLinked checks that the binary carries the generated
// RegExp glue routines on amd64 and arm64 and that every routine offset lies
// within the linked code block.
func TestRegExpRoutinesLinked(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	addr, n, off := regexproutines.Code()
	if addr == 0 || n == 0 {
		t.Fatal("binary holds no RegExp glue routines: run go generate ./internal/vm")
	}
	for i, o := range off {
		if int(o) >= n {
			t.Fatalf("routine %d offset %d >= code size %d", i, o, n)
		}
	}
}

// TestRegExpRoutinesGenerated fails while internal/vm/regexproutines' files
// are out of date with regexpgen (go generate ./internal/vm).
func TestRegExpRoutinesGenerated(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("builds the package to read its layout")
	}
	files, err := regexpgen.Generate()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		old, err := os.ReadFile(f.Name)
		if err != nil {
			t.Fatalf("%v: go generate ./internal/vm", err)
		}
		if !bytes.Equal(bytes.ReplaceAll(old, []byte("\r\n"), []byte("\n")), f.Data) {
			t.Errorf("%s is not what regexpgen makes: go generate ./internal/vm", f.Name)
		}
	}
}

const regexpGlueExecTestSrc = `
function lastIndexEdges(re, s, li) {
	re.lastIndex = li;
	var m = re.exec(s);
	return (m ? m[0] + '@' + m.index : 'null') + '|li=' + re.lastIndex + '|lm=' + RegExp.lastMatch;
}
function lastIndexTestEdges(re, s, li) {
	re.lastIndex = li;
	var ok = re.test(s);
	return ok + '|li=' + re.lastIndex + '|lm=' + RegExp.lastMatch;
}
function unicodeEmpty(s) {
	var re = /(?:)/gu, out = [];
	for (var i = 0; i < 12; i++) {
		var m = re.exec(s);
		if (!m) break;
		out.push(m.index + ':' + re.lastIndex);
		if (m[0] === '') {
			var li = re.lastIndex;
			if (li >= s.length) break;
			var cp = s.codePointAt(li);
			re.lastIndex = li + (cp > 0xFFFF ? 2 : 1);
		}
	}
	return out.join(',');
}
function unicodePairBackup(s, li) {
	var re = /[\u{1F600}-\u{1F64F}]/gu;
	re.lastIndex = li;
	var m = re.exec(s);
	return (m ? m[0].codePointAt(0).toString(16) + '@' + m.index + ':' + re.lastIndex : 'null:' + re.lastIndex);
}
function unicodeSetsPairBackup(s, li) {
	var re = /[\u{1F600}-\u{1F64F}]/gv;
	re.lastIndex = li;
	var m = re.exec(s);
	return (m ? m[0].codePointAt(0).toString(16) + '@' + m.index + ':' + re.lastIndex : 'null:' + re.lastIndex);
}
function nonParticipating(s) {
	var re = /(a)?(b)(c)?(d)?/;
	var m = re.exec(s);
	if (!m) return 'null';
	return m.length + '|' + m[0] + '|' + typeof m[1] + '|' + m[2] + '|' + typeof m[3] + '|' + typeof m[4] +
		'|s1=' + RegExp.$1 + '|s2=' + RegExp.$2 + '|s3=' + RegExp.$3;
}
function manyGroups(s) {
	var re = /(a)(b)(c)(d)(e)(f)(g)(h)(i)(j)(k)(l)(m)(n)(o)(p)(q)/;
	var m = re.exec(s);
	return m ? m.length + ':' + m[1] + m[9] + m[17] + ':' + RegExp.$9 : 'null';
}
function namedGroups(s) {
	var re = /(?<first>[a-z]+)-(?:(?<opt>\d+)-)?(?<last>[a-z]+)/;
	var m = re.exec(s);
	if (!m) return 'null';
	return m[0] + '|' + m.groups.first + '|' + typeof m.groups.opt + '|' + m.groups.last + '|' + RegExp.$1 + ':' + RegExp.$3;
}
function legacyStatics(re, s) {
	var ok = re.test(s);
	return ok + '|' + RegExp.input + '|' + RegExp.lastMatch + '|' + RegExp.lastParen + '|' +
		RegExp.leftContext + '|' + RegExp.rightContext + '|' +
		RegExp.$1 + ',' + RegExp.$2 + ',' + RegExp.$3;
}
function frozenLastIndex() {
	var f = Object.freeze(/a/g);
	var r1, r2, r3;
	try { f.exec('aa'); r1 = 'ok'; } catch (e) { r1 = e.name; }
	try { f.test('ba'); r2 = 'ok'; } catch (e) { r2 = e.name; }
	var ng = Object.freeze(/a/);
	r3 = ng.exec('aa')[0] + ':' + ng.test('aa');
	return r1 + '|' + r2 + '|' + r3;
}
function nonWritableLastIndex() {
	var re = /a/y;
	Object.defineProperty(re, 'lastIndex', { value: 0, writable: false });
	var r1, r2;
	try { re.exec('aa'); r1 = 'ok'; } catch (e) { r1 = e.name; }
	try { re.test('aa'); r2 = 'ok'; } catch (e) { r2 = e.name; }
	return r1 + '|' + r2;
}
class SubRE extends RegExp {}
class CustomExecRE extends RegExp {
	exec(s) {
		this.called = (this.called || 0) + 1;
		return super.exec(s);
	}
}
function subclassCheck(s) {
	/(seed)/.exec('seed');
	var sub = new SubRE('(x)(y)');
	var m = sub.exec(s);
	var legAfterSub = RegExp.$1;
	var custom = new CustomExecRE('xy');
	var t = custom.test(s);
	var rc = Reflect.construct(RegExp, ['(z)'], SubRE);
	var m2 = rc.exec('z');
	return (m ? m[0] : 'null') + '|leg=' + legAfterSub + '|t=' + t + '|called=' + custom.called + '|rc=' + (m2 ? m2[1] : 'null') + '|leg2=' + RegExp.$1;
}
function valueOfLastIndex(s) {
	var re = /ab/g, log = 0;
	re.lastIndex = { valueOf() { log++; return 2; } };
	var m = re.exec(s);
	return (m ? m.index : -1) + '|li=' + re.lastIndex + '|log=' + log;
}
function wideLitScan(s) {
	var r1 = /needle/.test(s);
	var r2 = /missing/.test(s);
	var r3 = /needle/.exec(s);
	var r4 = /x/.test(s);
	return r1 + '|' + r2 + '|' + (r3 ? r3.index + ':' + r3[0] : 'null') + '|' + r4 + '|' + RegExp.leftContext.length;
}
function foldLitScan(s) {
	var r1 = /needle/i.test(s);
	var r2 = /missing/i.test(s);
	var r3 = /needle/i.exec(s);
	return r1 + '|' + r2 + '|' + (r3 ? r3.index + ':' + r3[0] : 'null');
}
function budgetExhausted(s) {
	var re = /(a+)+b/;
	try {
		var m = re.exec(s);
		return m ? m[0] : 'null';
	} catch (e) {
		return e.name + ':' + e.message;
	}
}
function literalGive(s) {
	var c = 0;
	for (var i = 0; i < 40; i++) {
		if (/ab/.test(s)) c++;
		var m = /(a)(b)/.exec(s);
		if (m) c += m[1].length + m[2].length;
	}
	return c;
}
function deadExecUpdates(s) {
	var re = /(x)(y)/g;
	re.lastIndex = 0;
	var hits = 0;
	while (re.exec(s)) hits++;
	return hits + '|' + re.lastIndex + '|' + RegExp.$1 + RegExp.$2 + '|' + RegExp.leftContext;
}
function protoOverrideCheck(s) {
	var orig = RegExp.prototype.exec;
	var calls = 0;
	var re = /abc/;
	var before = re.test(s);
	RegExp.prototype.exec = function(str) {
		calls++;
		return orig.call(this, str);
	};
	try {
		var after = re.test(s);
		return before + '|' + after + '|' + calls;
	} finally {
		RegExp.prototype.exec = orig;
	}
}
`

// TestJITRegExpGlueExecTestSemantics checks every exec/test edge case where
// the native RegExp glue routines and the Go path could diverge, comparing
// the JIT against the plain interpreter with the collector idle and while
// it marks (with StoreRefClobber enabled).
func TestJITRegExpGlueExecTestSemantics(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	calls := []string{
		`lastIndexEdges(/ab/g, "xxabxxab", -1)`,
		`lastIndexEdges(/ab/g, "xxabxxab", -0)`,
		`lastIndexEdges(/ab/g, "xxabxxab", NaN)`,
		`lastIndexEdges(/ab/g, "xxabxxab", Infinity)`,
		`lastIndexEdges(/ab/g, "xxabxxab", -Infinity)`,
		`lastIndexEdges(/ab/g, "xxabxxab", 1.9)`,
		`lastIndexEdges(/ab/g, "xxabxxab", 8)`,
		`lastIndexEdges(/ab/g, "xxabxxab", 99)`,
		`lastIndexEdges(/ab/y, "xxabxxab", 2)`,
		`lastIndexEdges(/ab/y, "xxabxxab", 1)`,
		`lastIndexTestEdges(/ab/g, "xxabxxab", 3)`,
		`lastIndexTestEdges(/ab/g, "xxabxxab", Infinity)`,
		`lastIndexTestEdges(/ab/y, "xxabxxab", 2)`,
		`lastIndexTestEdges(/ab/y, "xxabxxab", 0)`,
		`unicodeEmpty("a\u{1F600}b")`,
		`unicodePairBackup("a\u{1F600}b", 2)`,
		`unicodePairBackup("a\u{1F600}b", 1)`,
		`unicodePairBackup("a\u{1F600}b", 3)`,
		`unicodeSetsPairBackup("a\u{1F600}b", 2)`,
		`nonParticipating("ab")`,
		`nonParticipating("bc")`,
		`nonParticipating("z")`,
		`manyGroups("abcdefghijklmnopq")`,
		`namedGroups("foo-bar")`,
		`namedGroups("foo-42-bar")`,
		`namedGroups("nope")`,
		`legacyStatics(/(foo)(bar)?(baz)/, "pre-foobaz-post")`,
		`legacyStatics(/nomatch/, "pre-foobaz-post")`,
		`frozenLastIndex()`,
		`nonWritableLastIndex()`,
		`subclassCheck("abxycd")`,
		`valueOfLastIndex("ababab")`,
		`wideLitScan("Die Größe der Straße überrascht. ".repeat(40) + "needle")`,
		`wideLitScan("\u4E2D\u6587\u{1F600}needle\u9999")`,
		`wideLitScan("\u4E2D\u6587\u{1F600}none\u9999")`,
		`foldLitScan("The quick brown fox jumps over the lazy dog. ".repeat(40) + "Needle")`,
		`foldLitScan("short nEeDlE end")`,
		`budgetExhausted("a".repeat(30) + "c")`,
		`budgetExhausted("aab")`,
		`literalGive("xxabxx")`,
		`deadExecUpdates("1xy2xy3")`,
		`protoOverrideCheck("zzabczz")`,
	}

	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			t.Parallel()
			if marking {
				jitMarkingForTest(t)
				jitClobberStoresForTest(t)
			}
			rts := regNativeRuntimes(t, regexpGlueExecTestSrc)
			rJIT, rPlain := rts[0], rts[1]
			rJIT.SetJITWarmUp(1, 1)
			// Run several rounds so functions compile to optimized code and
			// exercise the native RegExp glue routines repeatedly.
			for round := range 8 {
				for _, call := range calls {
					// Run budgetExhausted only twice to keep the test fast.
					if round > 2 && len(call) >= 15 && call[:15] == "budgetExhausted" {
						continue
					}
					// Only test prototype override in the last round so it doesn't
					// permanently invalidate RegExp.prototype's pristine flag for
					// earlier rounds.
					if round < 7 && len(call) >= 18 && call[:18] == "protoOverrideCheck" {
						continue
					}
					fn := compileForTest(t, "''+("+call+")")
					vJIT, errJIT := rJIT.Run(fn)
					vPlain, errPlain := rPlain.Run(fn)
					got := regNativeShow(rJIT, vJIT, errJIT)
					want := regNativeShow(rPlain, vPlain, errPlain)
					if got != want {
						t.Fatalf("marking=%v round=%d %s:\n  JIT:   %q\n  plain: %q", marking, round, call, got, want)
					}
				}
			}
			if rJIT.jit.rxNative == 0 {
				t.Errorf("marking=%v: native RegExp glue routines never ran (rxNative=0)", marking)
			}
		})
	}
}

// TestJITRegExpGlueConcurrent runs independent runtimes in parallel goroutines
// through the shared generated RegExp glue routines, verifying no shared
// mutable state or data races.
func TestJITRegExpGlueConcurrent(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	const workers = 4
	src := `
	var re1 = /(\w+)@(\w+)\.com/;
	var re2 = /ab/g;
	var re3 = /needle/;
	var wide = "Die Größe der Straße überrascht. ".repeat(10) + "needle";
	function work(n) {
		var sum = 0;
		for (var i = 0; i < n; i++) {
			var m = re1.exec("user" + (i & 7) + "@host.com");
			if (m) sum += m[1].length + m[2].length;
			re2.lastIndex = 0;
			while (re2.test("abxxabxxab")) sum += re2.lastIndex;
			if (re3.test(wide)) sum++;
		}
		return sum;
	}`
	srcFn := compileForTest(t, src)
	callFn := compileForTest(t, "''+work(100)")
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for w := range workers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			r := newTestRuntime(t, Config{JIT: true})
			defer r.Close()
			r.SetJITWarmUp(1, 1)
			if id&1 == 1 {
				m := uint8(1)
				r.jitTest.marking = &m
			}
			if _, err := r.Run(srcFn); err != nil {
				errs <- err
				return
			}
			var want string
			for round := range 6 {
				v, err := r.Run(callFn)
				if err != nil {
					errs <- err
					return
				}
				got := v.String().Go()
				if round == 0 {
					want = got
				} else if got != want {
					errs <- fmt.Errorf("worker %d round %d: got %s want %s", id, round, got, want)
					return
				}
			}
			if runtime.GOARCH == "amd64" || runtime.GOARCH == "arm64" {
				if r.jit.rxNative == 0 {
					errs <- fmt.Errorf("worker %d: rxNative == 0", id)
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}
