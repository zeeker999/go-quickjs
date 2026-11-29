package ssa

import (
	"testing"

	jitcompile "github.com/go-quickjs/go-quickjs/internal/jit/compile"
)

func TestCompactValues(t *testing.T) {
	a := &Value{ID: 7, Type: Tagged}
	b := &Value{ID: 2, Type: Tagged}
	c := &Value{ID: 11, Type: Source, Args: []*Value{a, b}}
	f := &Func{nextID: 12, Blocks: []*Block{{Values: []*Value{a, b, c}}}}
	f.origins.of = make([]int, 8)
	f.origins.of[2], f.origins.of[7] = 5, OriginScalar
	compactValues(f)
	if b.ID != 0 || a.ID != 1 || c.ID != 2 || f.NumValues() != 3 {
		t.Fatalf("IDs %d, %d, %d, bound %d", b.ID, a.ID, c.ID, f.NumValues())
	}
	if f.Blocks[0].Values[0] != a || c.Args[0] != a || c.Args[1] != b {
		t.Fatal("compaction reordered values or changed operands")
	}
	if o, ok := f.origins.Of(b); !ok || o != 5 {
		t.Fatal("slot origin lost")
	}
	if o, ok := f.origins.Of(a); !ok || o != OriginScalar {
		t.Fatal("scalar origin lost")
	}
	if _, ok := f.origins.Of(c); ok {
		t.Fatal("a value newer than the origin map gained an origin")
	}
	compactValues(f)
	if b.ID != 0 || a.ID != 1 || c.ID != 2 || f.NumValues() != 3 {
		t.Fatal("compacting dense IDs changed them")
	}
}

func TestOptimizeAfterCompaction(t *testing.T) {
	for _, src := range []string{
		`function f(n) { let s=0; for(let i=0;i<n;i++) s+=i; return s }`,
		`function f(a,b,n) { let x=a; for(let i=0;i<n;i++) { if(i&1) x=b; else x=a; } return x }`,
		`function f(o,n) { let s=0; for(let i=0;i<n;i++) { s+=o.x; o.x=i; } return s }`,
	} {
		fn := compiledFunctionForTest(t, src)
		p, err := jitcompile.LowerReg(fn.RegCode(), fn)
		if err != nil {
			t.Fatal(err)
		}
		f, err := BuildWith(p, siteFeedback{PropertySite{Shape: 0x10000}})
		if err != nil {
			t.Fatal(err)
		}
		for range 2 {
			Optimize(f)
			if err := Check(f); err != nil {
				t.Fatalf("%s: %v", src, err)
			}
			if n := count(f, func(*Value) bool { return true }); n != f.NumValues() {
				t.Fatalf("%s: %d values, ID bound %d", src, n, f.NumValues())
			}
		}
	}
}
