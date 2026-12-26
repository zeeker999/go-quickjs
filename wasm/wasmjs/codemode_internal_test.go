//go:build quickjs_wasm

package wasmjs

import (
	"math"
	"testing"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/hostaccess"
	"github.com/go-quickjs/go-quickjs/internal/vm"
	"github.com/go-quickjs/go-quickjs/wasm/internal/engine"
)

// EachCodeMode runs f as a subtest for the interpreter and, where native
// code runs, for the JIT. Where f gives mode a WebAssembly.Module, before a
// call runs any of its code, that code runs in the subtest's mode, whatever
// WASM_JIT says: every call in the interpreter, or every function compiled
// at its first call. As the subtest ends its Modules are asked whether they
// ran so.
func EachCodeMode(t *testing.T, f func(t *testing.T, native bool, mode func(quickjs.Value))) {
	for _, native := range []bool{false, true} {
		t.Run(map[bool]string{false: "interpreter", true: "native"}[native], func(t *testing.T) {
			t.Parallel()
			if native && !engine.JITAvailable() {
				t.Skip("no native code in this build")
			}
			var codes []*engine.Code
			f(t, native, func(mod quickjs.Value) {
				code := vm.HostData(hostaccess.Unwrap(mod)).(*moduleData).code
				threshold := math.MaxInt32
				if native {
					threshold = 0
				}
				code.EnableJIT(threshold)
				codes = append(codes, code)
			})
			if len(codes) == 0 {
				t.Fatal("no Module was given the subtest's mode")
			}
			for _, code := range codes {
				if n := code.JITMemory().Code; (n != 0) != native {
					t.Fatalf("a module holds %d bytes of native code", n)
				}
			}
		})
	}
}
