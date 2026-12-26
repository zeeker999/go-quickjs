package quickjs_test

import (
	"math"
	"testing"

	"github.com/go-quickjs/go-quickjs"
)

// TestHeapClosePrimitiveEquality verifies docs/engine-heap-design.md's
// TestHeapClosePrimitiveEquality requirement: equal strings and large BigInts
// constructed independently remain equal and convertible after Runtime.Close(),
// copies preserve equality and conversions, and object/symbol identities remain
// distinct across runtimes and consistent within their runtime.
func TestHeapClosePrimitiveEquality(t *testing.T) {
	t.Parallel()

	rt1 := quickjs.New()
	rt2 := quickjs.New()

	s1a, err := rt1.Eval(`"hel" + "lo" + "_" + "world_1234567890"`)
	if err != nil {
		t.Fatal(err)
	}
	s1b, err := rt1.Eval(`"hello_world_" + "1234567890"`)
	if err != nil {
		t.Fatal(err)
	}
	s2, err := rt2.Eval(`"hello_world_1234567890"`)
	if err != nil {
		t.Fatal(err)
	}

	b1a, err := rt1.Eval(`(1n << 120n) + 123456789n`)
	if err != nil {
		t.Fatal(err)
	}
	b1b, err := rt1.Eval(`((1n << 119n) * 2n) + 123456789n`)
	if err != nil {
		t.Fatal(err)
	}
	b2, err := rt2.Eval(`(1n << 120n) + 123456789n`)
	if err != nil {
		t.Fatal(err)
	}

	negZero, _ := rt1.Eval(`-0`)
	posZero, _ := rt2.Eval(`+0`)
	nanVal, _ := rt1.Eval(`NaN`)

	obj1, _ := rt1.Eval(`({ a: 1 })`)
	obj1Copy := obj1
	obj2, _ := rt2.Eval(`({ a: 1 })`)

	sym1, _ := rt1.Eval(`Symbol.for("shared.key")`)
	sym1Same, _ := rt1.Eval(`Symbol.for("shared.key")`)
	sym2, _ := rt2.Eval(`Symbol.for("shared.key")`)

	rt1.Close()
	rt2.Close()

	// Equal strings made apart stay equal, convertible, and equal across runtimes.
	if !s1a.StrictEqual(s1b) || !s1a.StrictEqual(s2) {
		t.Fatalf("closed strings not StrictEqual: %q vs %q vs %q", s1a.String(), s1b.String(), s2.String())
	}
	if s1a.String() != "hello_world_1234567890" || s1b.String() != "hello_world_1234567890" {
		t.Fatalf("closed string conversions = %q, %q", s1a.String(), s1b.String())
	}
	if !s1a.Bool() || s1a.Kind() != quickjs.KindString {
		t.Fatalf("closed string Bool/Kind = %v/%v", s1a.Bool(), s1a.Kind())
	}

	// Equal large BigInts made apart stay equal, convertible, and equal across runtimes.
	if !b1a.StrictEqual(b1b) || !b1a.StrictEqual(b2) {
		t.Fatalf("closed BigInts not StrictEqual: %s vs %s vs %s", b1a.String(), b1b.String(), b2.String())
	}
	b1aCopy := b1a
	if !b1aCopy.StrictEqual(b1b) || b1aCopy.String() != b2.String() {
		t.Fatalf("closed BigInt copy mismatch: %s vs %s", b1aCopy.String(), b2.String())
	}
	if b1a.Kind() != quickjs.KindBigInt || !b1a.Bool() {
		t.Fatalf("closed BigInt Kind/Bool = %v/%v", b1a.Kind(), b1a.Bool())
	}

	// Numbers: -0 === +0, NaN !== NaN after Close.
	if !negZero.StrictEqual(posZero) {
		t.Error("closed -0 !== +0")
	}
	if nanVal.StrictEqual(nanVal) || !math.IsNaN(nanVal.Float()) {
		t.Error("closed NaN failed identity or Float check")
	}

	// Object and symbol identities stay consistent within a runtime and distinct across runtimes.
	if !obj1.StrictEqual(obj1Copy) || obj1.StrictEqual(obj2) {
		t.Error("closed object identity check failed")
	}
	if !sym1.StrictEqual(sym1Same) || sym1.StrictEqual(sym2) {
		t.Error("closed Symbol.for identity check failed")
	}

	// Release is idempotent on open, closed, primitive, and zero values.
	var zero quickjs.Value
	zero.Release()
	s1a.Release()
	s1a.Release()
	obj1.Release()
	obj1Copy.Release()
}
