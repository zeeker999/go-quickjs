package wasm_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/wasm"
)

// TestHostPanicOfScript checks a host function's panic by what it
// unwound: one that entered no JavaScript runtime fails the call with its
// value, as before; one raised in the script of a runtime the host
// function called (Value.Call) closes that runtime, whose frames it
// unwound, and fails the call as its own would, the wasm runtime going on;
// and one the host function recovered for itself before it left closes
// the runtime too, the call returning as the host function did.
func TestHostPanicOfScript(t *testing.T) {
	t.Parallel()
	const src = `(module (import "env" "h" (func $h)) (func (export "f") call $h))`
	for _, tc := range []struct {
		name    string
		script  bool
		recover bool
		want    string
	}{
		{"no script", false, false, "plain panic"},
		{"script", true, false, "boom in script"},
		{"recovered", true, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, r := newRuntime(t, wasm.NewRuntimeConfigInterpreter())
			js := quickjs.New()
			t.Cleanup(func() { js.Close() })
			js.Set("boom", func() { panic(errors.New("boom in script")) })
			fn, err := js.Eval(`(function () { boom() })`)
			if err != nil {
				t.Fatal(err)
			}
			_, err = r.NewHostModuleBuilder("env").NewFunctionBuilder().
				WithFunc(func(ctx context.Context) {
					if !tc.script {
						panic(errors.New("plain panic"))
					}
					if tc.recover {
						defer func() { recover() }()
					}
					fn.Call()
				}).Export("h").Instantiate(ctx)
			if err != nil {
				t.Fatal(err)
			}
			mod := instantiate(t, ctx, r, src)
			_, err = mod.ExportedFunction("f").Call(ctx)
			switch {
			case tc.want == "" && err != nil:
				t.Errorf("the call: %v; want none", err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Errorf("the call: %v; want an error of %q", err, tc.want)
			}
			_, err = js.Eval("1")
			if closed := errors.Is(err, quickjs.ErrClosed); closed != tc.script {
				t.Errorf("the JavaScript runtime after: %v; closed %v, want %v", err, closed, tc.script)
			}
			// The wasm runtime goes on: the host function's next panic
			// fails its call again, and one whose runtime is closed gets
			// ErrClosed from Value.Call and returns.
			_, err = mod.ExportedFunction("f").Call(ctx)
			if again := err != nil; again != !tc.script {
				t.Errorf("a second call: %v; an error %v, want %v", err, again, !tc.script)
			}
		})
	}
}

// TestHostRecoversUnderScript checks a host function that recovers for
// itself a panic of its call into a runtime whose script is below it:
// script calls a Go function, which calls wasm, whose host function calls
// back into the runtime. The script does not go on in the frames the
// panic left: the Go function's return panics in their place, and the
// runtime ends with ErrInternal and is closed.
func TestHostRecoversUnderScript(t *testing.T) {
	t.Parallel()
	const src = `(module (import "env" "h" (func $h)) (func (export "f") call $h))`
	ctx, r := newRuntime(t, wasm.NewRuntimeConfigInterpreter())
	js := quickjs.New()
	t.Cleanup(func() { js.Close() })
	js.Set("boom", func() { panic(errors.New("boom in script")) })
	fn, err := js.Eval(`(function () { boom() })`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = r.NewHostModuleBuilder("env").NewFunctionBuilder().
		WithFunc(func(ctx context.Context) {
			defer func() { recover() }()
			fn.Call()
		}).Export("h").Instantiate(ctx)
	if err != nil {
		t.Fatal(err)
	}
	mod := instantiate(t, ctx, r, src)
	js.Set("callWasm", func() { mod.ExportedFunction("f").Call(ctx) })
	_, err = js.Eval(`callWasm(); globalThis.out = "ran on"`)
	if !errors.Is(err, quickjs.ErrInternal) {
		t.Errorf("got %v; want ErrInternal", err)
	}
	if _, err := js.Eval("1"); !errors.Is(err, quickjs.ErrClosed) {
		t.Errorf("the runtime after: %v; want ErrClosed", err)
	}
}
