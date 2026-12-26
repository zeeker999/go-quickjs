package vm

import (
	"errors"
	"fmt"
	"runtime/debug"
)

// Unwound is the first panic that unwound frames of a runtime's: its
// value, and the stack it was raised on. The runtime restores nothing a
// panic unwinds -- its frame depth, its stack's top, the frames put off,
// the levels of native code and their contexts -- so it runs no more
// script once one has (ErrUnwound), whoever recovers the panic.
//
// The runtime records the panic (its host is told, by OnUnwound) as it
// leaves the call into the runtime that it unwinds, which each exported
// function that may run script guards (hostLeave), or a host's callback
// (hostCall), or a WebAssembly import's call of script (HostUnwound), and
// the panic goes on with its own value: a host that recovers it gets what
// was panicked. A goroutine's exit under such a call (runtime.Goexit, as
// testing's FailNow does), which no recover sees, is recorded there too:
// the call ends with its frames left and no panic.
//
// What calls Go code from below script asks, as that code returns,
// whether the runtime was unwound meanwhile or its frames are deeper than
// they were (HostUnwoundCheck): a call into the runtime under it ended
// abnormally, its panic recovered by the code, and the script would go on
// in the frames the call left. It panics in the script's place with the
// recorded value, or, where nothing was recorded, an error naming the
// frames left.
//
// An Unwound is itself panicked only across the WebAssembly engine's
// frames, whose calls make an error of a panic with one: an import's call
// of script panics with an Unwound, which is no error and which they let
// through, and the call of wasm the script made panics with its Value
// again.
type Unwound struct {
	Value any
	Stack []byte
}

// String is the panic's value as text.
func (u *Unwound) String() string { return fmt.Sprint(u.Value) }

// ErrUnwound is what a call into a runtime returns once a panic has
// unwound its frames.
var ErrUnwound = errors.New("vm: a panic unwound the runtime's frames; it runs no more script")

// unwoundBy records p, a panic leaving frames of r's, as the panic that
// unwound r, unless one is recorded already, and returns the record: p
// itself where it is an Unwound, else p with its stack -- a deferred
// function's, which the frames the panic is unwinding are still on.
func (r *Runtime) unwoundBy(p any) *Unwound {
	if u := r.unwound; u != nil {
		return u
	}
	u, ok := p.(*Unwound)
	if !ok {
		u = &Unwound{Value: p, Stack: debug.Stack()}
	}
	r.unwound = u
	if h := r.OnUnwound; h != nil {
		h()
	}
	return u
}

// hostLeave, deferred by each of the package's exported functions that may
// run script, ends the call of the host's it guards, which began at frame
// depth depth. A call that ends as it should leaves the depth as it was.
// One that a panic or its goroutine's exit unwinds left frames, which
// nothing takes down: it is recorded (Unwound), and a panic goes on with
// its own value. A function that can answer without running script does so
// before it defers this (TestEntriesGuardTheirFrames).
func (r *Runtime) hostLeave(depth int) {
	if r.frameDepth == depth {
		return
	}
	p := recover()
	if p == nil {
		r.unwoundBy("the goroutine exited under a call into the runtime")
		return
	}
	r.unwoundBy(p)
	panic(p)
}

// FrameDepth is r's frame depth, for LeftSince.
func (r *Runtime) FrameDepth() int { return r.frameDepth }

// LeftSince reports, as Go code that script called returns to it, whether
// HostUnwoundCheck has a panic to raise: r was unwound meanwhile, or its
// frames are not at depth, as they were when the code was called.
func (r *Runtime) LeftSince(depth int) bool { return r.unwound != nil || r.frameDepth != depth }

// hostBigInt is toBigIntOperand for a host, an object's conversion guarded.
func (r *Runtime) hostBigInt(v Value) (*BigInt, error) {
	if !v.IsObject() {
		return r.toBigIntOperand(v)
	}
	defer r.hostLeave(r.frameDepth)
	return r.toBigIntOperand(v)
}

// StoppedErrorText is the text of an error object v, as
// Error.prototype.toString has it, for a runtime that was stopped or
// unwound, which runs no function of a script's or of its own to make it:
// of v's name and message where they are data properties, v's or its
// chain's. It reports false where they are not, for any other value, and in
// a runtime that runs, whose script may say what the text is.
func (r *Runtime) StoppedErrorText(v Value) (string, bool) {
	if r.stopped == nil && r.unwound == nil || !v.IsObject() || v.Object().class != ClassError {
		return "", false
	}
	text := func(key Atom, missing string) (string, bool) {
		p, how := r.plainProp(v.Object(), key)
		if how != propPlain || p.IsObject() {
			return "", false
		}
		if p.IsUndefined() {
			return missing, true
		}
		s, err := r.ToString(p)
		if err != nil {
			return "", false
		}
		return s.Go(), true
	}
	name, ok := text(atomName, "Error")
	if !ok {
		return "", false
	}
	message, ok := text(atomMessage, "")
	switch {
	case !ok:
		return "", false
	case name == "":
		return message, true
	case message == "":
		return name, true
	}
	return name + ": " + message, true
}

// unwoundCheck panics, as Go code that script called returns, where r was
// unwound meanwhile or its frames are not as they were when it was called
// (depth): a call into r under the code ended abnormally, and the script
// would go on in its frames. It panics with the recorded value, else with
// an error naming the frames left, which it records.
func (r *Runtime) unwoundCheck(depth int) {
	if r.unwound == nil && r.frameDepth == depth {
		return
	}
	if r.unwound == nil {
		r.unwoundBy(fmt.Errorf("vm: a call into the runtime under a Go function ended abnormally, %d frames left (a panic the function recovered, or its goroutine's exit)", r.frameDepth-depth))
	}
	panic(r.unwound.Value)
}
