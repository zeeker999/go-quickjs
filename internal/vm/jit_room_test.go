//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"strings"
	"testing"
)

// regRoomSrc's big has 50 registers and an array of them all, whose
// elements its code copies to scratch slots past its window: recursion of
// it reaches the VM's stack's end long before the frames' limit. tailA
// and tailB call each other in tail position.
func regRoomSrc() string {
	var b strings.Builder
	b.WriteString("function big(n) {\n")
	var parts []string
	for i := range 48 {
		fmt.Fprintf(&b, "\tvar v%d = n + %d\n", i, i)
		parts = append(parts, fmt.Sprintf("v%d", i))
	}
	b.WriteString("\tvar a = [v0, v1, v2, v3], s = `${v4}:${v5}:${v6}:${v7}`\n")
	b.WriteString("\tif (n === 0) return a.length + s.length + v47\n")
	b.WriteString("\treturn (big(n - 1) + a[3] - a[2] + s.length) | 0\n}\n")
	b.WriteString(`
function deep(n) { try { return big(n) } catch (e) { return e.name + ": " + e.message } }
function tailA(n, s) { "use strict"; return n === 0 ? s : tailB(n - 1, (s + n) | 0) }
function tailB(n, s) { "use strict"; return n === 0 ? -s : tailA(n - 1, (s ^ n) | 0) }
function tails(n) { var s = 0; for (var i = 0; i < 20; i++) s = (s + tailA(n + (i & 1), i)) | 0; return s }
`)
	return b.String()
}

// TestJITRegCallRoom: register code's native call checks the room for its
// callee's window alone, a constant, and a call in tail position of another
// function's code the room for its window, the callee's tail entry making
// what its frame takes past the window: the contexts' StackEnd is the
// VM's stack's length less the most any register code compiled takes past
// its window (jitState's regRoom), so that a callee's frame fits past any
// window a call found room for. The checks had read the room each
// callee's link keeps, and a call in tail position its code's frame and
// operands' address too, at every call (call_fib and tail_mutual 1.06 and
// 1.25 times the stack form's code). A recursion to the stack's end of a
// function whose scratch slots its window is followed by answers as the
// interpreter does, its last call a RangeError, and calls in tail position
// of two functions as many as they like, with the collector idle and
// marking.
func TestJITRegCallRoom(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	for _, marking := range []bool{false, true} {
		t.Run(fmt.Sprintf("marking=%v", marking), func(t *testing.T) {
			if marking {
				jitMarkingForTest(t)
			}
			rts := regNativeRuntimes(t, regRoomSrc())
			rts[0].SetJITReport(true)
			var got [2]string
			for k, r := range rts {
				for _, c := range []struct {
					fn string
					n  float64
				}{{"deep", 50}, {"deep", 1e6}, {"tails", 3000}} {
					fn, _ := r.GetProp(Obj(r.Global()), r.Intern(c.fn))
					for range 40 {
						v, err := r.Call(fn, Undefined, []Value{Float(c.n)})
						got[k] += regNativeShow(r, v, err) + ";"
					}
				}
			}
			// Node's answers; its message is capitalized.
			want := strings.Repeat("644;", 40) + strings.Repeat("RangeError: maximum call stack size exceeded;", 40) +
				strings.Repeat("-1074700;", 40)
			if got[0] != got[1] || got[0] != want {
				t.Errorf("with the JIT\n%s\nwithout\n%s\nwant\n%s", got[0], got[1], want)
			}
			r := rts[0]
			if r.RegNativeStats().Entries == 0 {
				countFatalf(t, "no native code entered")
			}
			s := r.jit
			if s.regRoom == 0 {
				countErrorf(t, "no register code's frame past its window counted: %+v", r.RegNativeStats())
				for _, f := range r.JITReport() {
					t.Logf("%+v", f)
				}
			}
			end := uint64(len(r.stack)) - s.regRoom
			for i, c := range s.ssaCtxs {
				if c.StackEnd != end && c.StackBase != nil {
					t.Errorf("context %d: StackEnd %d, want %d, the stack's %d less %d", i, c.StackEnd, end, len(r.stack), s.regRoom)
				}
			}
		})
	}
}

// A frame near the end of what the runtime has of its stack leaves native code once,
// for more of it: a call of Go puts its window past the frame, for which native code
// found no room, and Go, which needs none of it, made the call and asked for nothing,
// so that f left at every call.
func TestJITStackNearItsEnd(t *testing.T) {
	t.Parallel()
	if !jitSSABackend {
		t.Skip("no SSA backend on this architecture")
	}
	// The arrays alive over the call have f's optimized frame end far past the one Go
	// asks room for.
	const n, runs = 1200, 60
	var b strings.Builder
	b.WriteString("function f(x) {\n")
	for i := range n {
		fmt.Fprintf(&b, "const a%d = [x, %d];\n", i, i)
	}
	b.WriteString("let t = Array.of(x)[0];\n")
	for i := range n {
		fmt.Fprintf(&b, "t += a%d[0] + a%d[1];\n", i, i)
	}
	fmt.Fprintf(&b, "return t }\nfunction drive() { let q = 0; for (let i = 0; i < %d; i++) q += f(i); return q }\ndrive(); drive()", runs)
	r := jitRuntimeForTest(t, Config{JIT: true})
	r.jitCallThreshold, r.jitICThreshold = jitInvocationsForFeedback, jitInvocationsForFeedback
	jitTestSwitch(t, func(jc *jitTestConfig) { jc.ssaChecked = false })
	// drive's frame begins room slots before the end native code checks.
	var drive Value
	r.defMethod(r.global, "near", 1, func(rt *Runtime, _ Value, args []Value) (Value, error) {
		top := rt.stackTop
		rt.stackTop = int(rt.jitStackEnd()) - int(args[0].Number())
		defer func() { rt.stackTop = top }()
		return rt.Call(drive, Undefined, nil)
	})
	if _, err := r.Run(compileForTest(t, b.String())); err != nil {
		t.Fatal(err)
	}
	var err error
	drive, err = r.GetProp(Obj(r.Global()), r.Intern("drive"))
	if err != nil {
		t.Fatal(err)
	}
	left := func() uint64 {
		e := jitRegOfForTest(r, jitGlobalClosureForTest(r, "f"))
		if e == nil || e.code == nil {
			t.Fatal("f has no code")
		}
		return uint64(e.life.ssaStats.hosts + e.life.ssaStats.guards)
	}
	grew := 0
	for room := 1600; room < 4000; room += 200 {
		before := left()
		v, err := r.Run(compileForTest(t, fmt.Sprintf("near(%d)", room)))
		if err != nil {
			t.Fatal(err)
		}
		if want := float64((n+1)*runs*(runs-1)/2 + runs*n*(n-1)/2); v.Number() != want {
			t.Errorf("%d slots before the end: %v, want %v", room, v.Number(), want)
		}
		if n := left() - before; n > 3 {
			t.Errorf("%d slots before the end f left native code %d times", room, n)
		}
		if len(r.stack) > stackFirst {
			grew++
		}
		r.setStack(stackFirst)
	}
	if grew == 0 {
		t.Error("the stack never grew: the test tests nothing")
	}
}
