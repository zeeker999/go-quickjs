package quickjs_test

import (
	"fmt"
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/apitest"
)

func evalIn(tb testing.TB, rt *quickjs.Runtime, src string) quickjs.Value {
	tb.Helper()
	v, err := rt.Eval(src)
	if err != nil {
		tb.Fatalf("%.200s: %v", src, err)
	}
	return v
}

// TestCallArgumentsStayInPlace: a call's arguments are read where the host's values are
// pinned, which other calls made meanwhile pin more on.
func TestCallArgumentsStayInPlace(t *testing.T) {
	t.Parallel()
	rt := quickjs.New()
	defer rt.Close()
	sum := evalIn(t, rt, `(...a)=>a.reduce((x,y)=>x+y,0)`)
	depth := 0
	if err := rt.Set("again", func() (int, error) {
		if depth++; depth > 6 {
			return 0, nil
		}
		args := make([]any, 200*depth)
		for i := range args {
			args[i] = 1
		}
		v, err := sum.Call(args...)
		if err != nil || v.Int() != len(args) {
			return 0, fmt.Errorf("the sum of %d ones is %v, %w", len(args), v, err)
		}
		most, err := rt.Eval(`Math.max`)
		if err != nil {
			return 0, err
		}
		obj, err := rt.Eval(`({valueOf(){again(); return 3}})`)
		if err != nil {
			return 0, err
		}
		if v, err = most.Call(1, obj, obj, "4", 2); err != nil || v.Int() != 4 {
			return 0, fmt.Errorf("the most of five is %v, %w", v, err)
		}
		return depth, nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ fn, want string }{
		{`(function(a,b,c){ again(); return [a, b.k, c, arguments.length, arguments[3], arguments[1]===b].join() })`, "1,2,three,4,4.5,true"},
		{`Array.of`, "1,[object Object],three,4.5"},
		{`(a,b,c,...r)=>{ again(); return [a,b.k,c,...r].join() }`, "1,2,three,4.5"},
		{`((a,b,c,d)=>{ again(); return [a,b.k,c,d].join() }).bind(null)`, "1,2,three,4.5"},
		{`new Proxy((a,b,c,d)=>{ again(); return [a,b.k,c,d].join() }, {})`, "1,2,three,4.5"},
	} {
		depth = 0
		if v, err := evalIn(t, rt, c.fn).Call(1, evalIn(t, rt, `({k:2})`), "three", 4.5); err != nil || v.String() != c.want {
			t.Errorf("%s: %v, %v, want %s", c.fn, v, err, c.want)
		}
	}
	depth = 0
	v, err := evalIn(t, rt, `(class { constructor(a, b) { again(); this.s = a + b } })`).New(20, 3)
	if err != nil {
		t.Fatal(err)
	}
	if s, err := v.Get("s"); err != nil || s.Int() != 23 {
		t.Errorf("the object made has %v, %v, want 23", s, err)
	}
}

// hostOp is a call of the host's that hands out no object, with how many objects it may
// make on Go's heap.
type hostOp struct {
	name   string
	allocs float64
	run    func(i int)
}

func hostOps(tb testing.TB, rt *quickjs.Runtime) []hostOp {
	no := func(err error) {
		if err != nil {
			tb.Fatal(err)
		}
	}
	ok := func(_ quickjs.Value, err error) { no(err) }
	evalIn(tb, rt, `var n = 1`)
	obj, arr, buf := evalIn(tb, rt, `({n:1, m:2})`), evalIn(tb, rt, `[1,2,3,4]`), evalIn(tb, rt, `new Uint8Array(100)`)
	none, id, add := evalIn(tb, rt, `(()=>1)`), evalIn(tb, rt, `(x=>x)`), evalIn(tb, rt, `((o,n)=>o.n+n)`)
	return []hostOp{
		{"GetNumber", 0, func(int) { ok(obj.Get("n")) }},
		{"SetNumber", 0, func(int) { no(obj.Set("m", 3)) }},
		{"IndexNumber", 0, func(i int) { ok(arr.Index(i & 3)) }},
		{"Len", 0, func(int) { arr.Len() }},
		{"Kind", 0, func(int) { arr.Kind() }},
		{"Bytes", 0, func(int) { buf.Bytes() }},
		{"GlobalGetNumber", 0, func(int) { ok(rt.Get("n")) }},
		{"GlobalSetNumber", 0, func(int) { no(rt.Set("n", 2)) }},
		{"CallNoArguments", 0, func(int) { ok(none.Call()) }},
		{"CallNumber", 0, func(int) { ok(id.Call(1)) }},
		{"CallObjectAndNumber", 1, func(int) { ok(add.Call(obj, 2)) }}, // the object, as an any
		{"RunJobs", 0, func(int) { no(rt.RunJobs()) }},
	}
}

var hostSink uint64

// TestHostCallsAllocateNothing: the host's calls that hand out no object make nothing on
// Go's heap, nor on the engine's.
func TestHostCallsAllocateNothing(t *testing.T) {
	// Serial: counts the process's allocations (testing.AllocsPerRun).
	if testing.AllocsPerRun(10, func() {
		var x [2]uint64
		hostSink = *(*uint64)(unsafe.Pointer(&x))
	}) != 0 {
		t.Skip("checkptr's instrumentation has variables on the heap")
	}
	rt := quickjs.New()
	defer rt.Close()
	for _, op := range hostOps(t, rt) {
		i := 0
		at := apitest.Heap(rt).TotalAllocatedBytes()
		n := testing.AllocsPerRun(500, func() { op.run(i); i++ })
		engine := (apitest.Heap(rt).TotalAllocatedBytes() - at) / 501
		if n > op.allocs || engine != 0 {
			t.Errorf("%s makes %v objects on Go's heap, want %v, and %d bytes on the engine's, want none", op.name, n, op.allocs, engine)
		}
	}
}

// BenchmarkHost is what each of the host's calls costs by itself.
func BenchmarkHost(b *testing.B) {
	for _, jit := range []bool{false, true} {
		var opts []quickjs.Option
		mode := "interpreted"
		if jit {
			mode, opts = "jit", append(opts, quickjs.WithJIT())
		}
		rt := quickjs.New(opts...)
		defer rt.Close()
		for _, op := range hostOps(b, rt) {
			b.Run(mode+"/"+op.name, func(b *testing.B) {
				b.ReportAllocs()
				for i := 0; b.Loop(); i++ {
					op.run(i)
				}
			})
		}
	}
}
