//go:build quickjs_wasm

package wasmjs_test

import (
	"errors"
	"strings"
	"testing"

	quickjs "github.com/go-quickjs/go-quickjs"
)

// unwoundWat is a module whose export run calls its import f.
const unwoundWat = `(module (import "m" "f" (func $f)) (func (export "run") call $f))`

// unwoundSrc has run call the import f, whose script calls boom, a Go
// function that panics; the script catches what run throws and goes on.
func unwoundSrc(t *testing.T) string {
	return `const i = new WebAssembly.Instance(new WebAssembly.Module(` + watBytes(t, unwoundWat) + `), {m: {f() { boom() }}});
		let caught = "none";
		try { i.exports.run() } catch (e) { caught = String(e) }
		globalThis.out = "ran on, caught " + caught`
}

// checkInternal fails t unless err is the guard's ErrInternal naming the
// panic's value and the Go function that panicked, which the stack says.
func checkInternal(t *testing.T, what string, err error, value string) {
	t.Helper()
	if !errors.Is(err, quickjs.ErrInternal) || !strings.Contains(err.Error(), value) || !strings.Contains(err.Error(), "unwound_test.go") {
		t.Errorf("%s: got %v; want ErrInternal naming %q and its stack", what, err, value)
	}
}

// TestImportPanicClosesTheRuntime checks that a panic of a Go function the
// script of a WebAssembly import called, which unwound that script's
// frames, ends the runtime as with no wasm between: the engine's call of
// the import makes no error of it (an error of the import's had been a
// RuntimeError the script caught, going on in frames the panic had
// unwound), the outermost call's error is ErrInternal with the panic's
// value and stack, and the runtime is closed -- for a panic of an error
// and of a string, and against the same panic with no wasm between.
func TestImportPanicClosesTheRuntime(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		p    any
	}{{"error", errors.New("boom from Go")}, {"string", "boom from Go"}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			rt := newRuntime(t)
			rt.Set("boom", func() { panic(tc.p) })
			_, err := rt.Eval(unwoundSrc(t))
			checkInternal(t, "through wasm", err, "boom from Go")
			if _, err := rt.Eval("1"); !errors.Is(err, quickjs.ErrClosed) {
				t.Errorf("through wasm, the runtime after: %v; want ErrClosed", err)
			}
			direct := newRuntime(t)
			direct.Set("boom", func() { panic(tc.p) })
			_, err = direct.Eval(`try { boom() } catch (e) {} globalThis.out = "ran on"`)
			checkInternal(t, "directly", err, "boom from Go")
		})
	}
}

// TestImportPanicOfAnotherRuntime checks a panic in runtime B's script,
// which a Go function called from the script of runtime A's WebAssembly
// import called: B, whose frames it unwound all of, is closed, and the
// panic goes on as it came into A's import, whose script's frames it
// unwinds too, so that A ends as with no wasm between, ErrInternal naming
// B's panic, and is closed.
func TestImportPanicOfAnotherRuntime(t *testing.T) {
	t.Parallel()
	b := quickjs.New()
	t.Cleanup(func() { b.Close() })
	b.Set("boomB", func() { panic(errors.New("boom in B")) })
	fb, err := b.Eval(`(function () { boomB() })`)
	if err != nil {
		t.Fatal(err)
	}
	a := newRuntime(t)
	a.Set("boom", func() { fb.Call() })
	_, err = a.Eval(unwoundSrc(t))
	checkInternal(t, "A", err, "boom in B")
	if _, err := a.Eval("1"); !errors.Is(err, quickjs.ErrClosed) {
		t.Errorf("A after: %v; want ErrClosed", err)
	}
	if _, err := b.Eval("1"); !errors.Is(err, quickjs.ErrClosed) {
		t.Errorf("B after: %v; want ErrClosed", err)
	}
}

// TestPromisingImportPanicClosesTheRuntime checks the same of an import a
// promising call's stack calls, whose script the runtime's goroutine runs:
// the panic unwinds the script that made the promising call, and the
// runtime ends as with no wasm between.
func TestPromisingImportPanicClosesTheRuntime(t *testing.T) {
	t.Parallel()
	rt := newRuntime(t)
	rt.Set("boom", func() { panic(errors.New("boom from Go")) })
	_, err := rt.Eval(`const i = new WebAssembly.Instance(new WebAssembly.Module(` + watBytes(t, unwoundWat) + `), {m: {f() { boom() }}});
		let caught = "none";
		try { WebAssembly.promising(i.exports.run)().catch(e => { caught = String(e) }) } catch (e) { caught = String(e) }
		globalThis.out = "ran on, caught " + caught`)
	if err == nil {
		err = rt.RunJobs()
	}
	checkInternal(t, "promising", err, "boom from Go")
	if _, err := rt.Eval("1"); !errors.Is(err, quickjs.ErrClosed) {
		t.Errorf("the runtime after: %v; want ErrClosed", err)
	}
}

// TestImportPanicGoesOnWithItsValue checks that a Go function's panic in
// the script of a WebAssembly import, under a call with no boundary
// (Value.Call), reaches the host's recover as it was panicked, the same
// value (==) across the engine's frames, and closes the runtime.
func TestImportPanicGoesOnWithItsValue(t *testing.T) {
	t.Parallel()
	sentinel := errors.New("the host's own panic")
	rt := newRuntime(t)
	rt.Set("boom", func() { panic(sentinel) })
	fn, err := rt.Eval(`const i = new WebAssembly.Instance(new WebAssembly.Module(` + watBytes(t, unwoundWat) + `), {m: {f() { boom() }}});
		(function () { i.exports.run() })`)
	if err != nil {
		t.Fatal(err)
	}
	p := func() (p any) {
		defer func() { p = recover() }()
		fn.Call()
		return nil
	}()
	if p != sentinel {
		t.Errorf("recovered %#v; want the sentinel itself", p)
	}
	if _, err := rt.Eval("1"); !errors.Is(err, quickjs.ErrClosed) {
		t.Errorf("the runtime after: %v; want ErrClosed", err)
	}
}
