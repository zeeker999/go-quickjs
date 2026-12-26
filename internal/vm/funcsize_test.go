package vm

import (
	"testing"
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// TestClosureSizes verifies the compact sizes of engine-heap function and
// closure metadata structs on 64-bit platforms.
func TestClosureSizes(t *testing.T) {
	t.Parallel()
	if unsafe.Sizeof(uintptr(0)) != 8 {
		t.Skip("the sizes are a 64-bit platform's")
	}
	for _, c := range []struct {
		name      string
		size, max uintptr
	}{
		{"FunctionHeader", unsafe.Sizeof(heap.FunctionHeader{}), heap.FunctionHdrSize},
		{"funcExtra", unsafe.Sizeof(funcExtra{}), 32},
		{"funcData", unsafe.Sizeof(funcData{}), 88},
		{"closure", unsafe.Sizeof(closure{}), 48},
	} {
		if c.size > c.max {
			t.Errorf("%s is %d bytes, past %d", c.name, c.size, c.max)
		}
	}
}

// An arrow made inside a method shares the method's class part, which
// says its super, rather than making one at each (funcData's classPart).
func TestArrowSharesClassPart(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	if _, err := r.Run(compileForTest(t, `class A { m() { return () => super.toString === Object.prototype.toString } }
		var m = A.prototype.m, f = new A().m()`)); err != nil {
		t.Fatal(err)
	}
	m := r.objFn(r.objGetOwn(r.global, r.atoms.intern("m")).value().Object())
	f := r.objFn(r.objGetOwn(r.global, r.atoms.intern("f")).value().Object())
	if m.cls == nil || f.cls != m.cls {
		t.Error("an arrow made in a method has a class part of its own")
	}
	if v, err := r.Run(compileForTest(t, `f()`)); err != nil || !r.Truthy(v) {
		t.Errorf("the arrow's super: %v, %v", v, err)
	}
}

// TestGeneratorSizes verifies the size of the generator state struct on
// 64-bit platforms.
func TestGeneratorSizes(t *testing.T) {
	t.Parallel()
	if unsafe.Sizeof(uintptr(0)) != 8 {
		t.Skip("the sizes are a 64-bit platform's")
	}
	if n := unsafe.Sizeof(generator{}); n > 160 {
		t.Errorf("generator is %d bytes, past 160", n)
	}
}
