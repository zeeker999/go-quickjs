package vm

import (
	"runtime"
	"sync"
	"sync/atomic"
	"time"
	"weak"

	"github.com/go-quickjs/go-quickjs/internal/gopace"
)

// A runtime that its host leaves alone is collected all the same (heap.Heap's
// CollectIdle), on a goroutine of a timer's: one that waits in an event loop or in
// a pool would else keep what its script let go of, and the memory for what it was
// to allocate next, until it is called again.
//
// Such a collection and the host exclude each other by a word, idleState's use: the
// host has it from its outermost call into the runtime (EnterEntry, BeginUse) to
// that call's end, and a collection takes it only where nobody has it. So no
// frame of the runtime's is under way, all that the host can name has a root, and
// what either writes the other sees. A call that comes during a collection waits
// for the end of the step it is in.
//
// The runtime asks to be looked at once it has allocated enough for that to be
// worth it, as the call ends (askIdle). It is looked at every idleAfter from then
// on, until it has been collected; one that nobody asks for has no timer.
// The timer's function has the runtime by a weak pointer.
const (
	// idleAfter is how long a runtime is to be left alone, or to have next to
	// nothing to do, before it is collected. V8's memory reducer waits as long
	// (--memory_reducer_delay_ms).
	idleAfter = 8 * time.Second
	// idleMakes is less than a runtime allocates in idleAfter where it is not
	// idle: a timer that comes each second and does little is no reason to keep
	// what the script let go of before.
	idleMakes = 1 << 20
	// idleStep is about how long a call waits that comes in while the runtime is
	// being collected.
	idleStep = 2 * time.Millisecond
	// idleAgain is how long after it gave way to a call a collection goes on.
	idleAgain = 5 * time.Millisecond
	// idleDrop is how long after Go's collector has found the first of the values dead
	// that the host dropped the runtime is looked at, for the others to be found too.
	idleDrop = time.Second
)

// Who has idleState's use.
const (
	useNone = iota
	useHost
	useIdle
)

// idleState is what a runtime is collected by where its host leaves it alone.
type idleState struct {
	// use is who may touch the runtime now.
	use atomic.Uint32
	// wanted is set while a call waits for a step to end.
	wanted atomic.Bool
	// mu is held by a collection, for the call that waits.
	mu sync.Mutex
	// made is what the runtime had allocated as it was last looked at, going says
	// that it is being collected, and again that this found much allocated meanwhile
	// and is to begin once more. They are of who has use.
	made         uint64
	going, again bool
	// rest is set while the runtime has no timer: it has the runtime looked at once
	// more, where values are found dropped (OnDropped).
	rest atomic.Pointer[func()]
	// after, where a test sets it, calls f once d has gone by, in place of
	// time.AfterFunc. clock counts the times it was set, so that what was to look
	// by an earlier one does nothing.
	after func(d time.Duration, f func())
	clock uint32
	// eager, for a test, has each look collect, whatever was allocated, and
	// another look follow at once.
	eager bool
}

// idleSlots bounds how many runtimes of the process are collected at once.
var idleSlots = make(chan struct{}, max(1, runtime.GOMAXPROCS(0)/4))

// take has the host have the runtime.
func (r *Runtime) take() {
	if !r.idle.use.CompareAndSwap(useNone, useHost) {
		r.awaitUse()
	}
}

// awaitUse is take where another has the runtime. That is a collection, which gives
// way; or it is a host that calls from two goroutines at once, which it may not:
// that one goes on as ever.
//
//go:noinline
func (r *Runtime) awaitUse() {
	d := &r.idle
	d.wanted.Store(true)
	for !d.use.CompareAndSwap(useNone, useHost) && d.use.Load() != useHost {
		d.mu.Lock()
		d.mu.Unlock() //nolint:staticcheck // it waits for the collection's step
	}
	d.wanted.Store(false)
}

// giveUp is the end of what take began.
func (r *Runtime) giveUp() { r.idle.use.Store(useNone) }

// BeginUse is for a call of the host's that only reads the runtime, or writes what
// a collection reads, and runs no script: less than EnterEntry, which it may be
// under or over. EndUse is to follow it. What the caller has read of a public value
// before has to have its root until this has returned.
func (r *Runtime) BeginUse() {
	if r.entryDepth == 0 {
		r.take()
	}
	r.entryDepth++
}

// EndUse is the end of what BeginUse began.
func (r *Runtime) EndUse() {
	if r.entryDepth--; r.entryDepth == 0 {
		if r.releaseDue {
			r.releaseClosed()
		}
		r.giveUp()
	}
}

// askIdle is as a call into the runtime ends that has allocated enough, with those
// before it, for a collection to be worth it once the runtime is left alone.
//
//go:noinline
func (r *Runtime) askIdle() {
	r.idle.rest.Store(nil)
	r.idle.made = r.heap.TotalAllocatedBytes()
	r.lookIn(idleAfter)
}

// lookIn has the runtime looked at once d has gone by, if it is there still, and
// again for as long as lookIdle says so.
func (r *Runtime) lookIn(d time.Duration) {
	w, clock, after := weak.Make(r), r.idle.clock, r.idle.after
	if after == nil {
		after = func(d time.Duration, f func()) { time.AfterFunc(d, f) }
	}
	var look func()
	dropped := func() { after(idleDrop, look) }
	look = func() {
		if r := w.Value(); r != nil {
			if next := r.lookIdle(clock, &dropped); next != 0 {
				after(next, look)
			}
		}
	}
	after(d, look)
}

// droppedAtRest is called on the goroutine of Go's cleanups as one finds that the host
// has dropped values, whose graphs an idle collection found alive if it came before.
func (r *Runtime) droppedAtRest() {
	if look := r.idle.rest.Swap(nil); look != nil {
		(*look)()
	}
}

// lookIdle looks whether the runtime is idle, and collects it if so. It returns
// when to look again, or 0 where the runtime is to ask first, or dropped to be called.
func (r *Runtime) lookIdle(clock uint32, dropped *func()) time.Duration {
	idleSlots <- struct{}{}
	defer func() { <-idleSlots }()
	d := &r.idle
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.use.CompareAndSwap(useNone, useIdle) {
		return idleAfter // the host is in it: it is not idle
	}
	defer d.use.Store(useNone)
	if d.clock != clock {
		return 0
	}
	next := r.collectIdle()
	if next == 0 && !r.heapClosed {
		if d.rest.Store(dropped); r.heap.DroppedWaits() {
			r.droppedAtRest() // which came just now, and found nothing to call
		}
	}
	return next
}

// collectIdle is lookIdle's with the runtime taken. No function of the engine is
// under way that may hold a reference (mayCollect), here or on another goroutine:
// each has an entry of the host's below it.
func (r *Runtime) collectIdle() time.Duration {
	h, d := r.heap, &r.idle
	if h == nil || r.heapClosed || r.left || r.frameDepth != 0 || r.hostCalls != 0 || r.entryDepth != 0 {
		return 0
	}
	if d.eager {
		for h.CollectIdle(idleStep) && !d.wanted.Load() {
		}
		if !h.MarkOpen() {
			h.GiveFree()
		}
		r.idleOver()
		return idleAgain
	}
	made := h.TotalAllocatedBytes()
	busy := made-d.made >= idleMakes
	d.made = made
	switch {
	case busy:
		d.going, d.again = false, false
		return idleAfter
	case !h.MarkOpen() && !d.again && !h.IdleWorth():
		// Or a call came to the end of the mark before this look did.
		return r.idleEnd()
	}
	d.going = true
	for h.CollectIdle(idleStep) {
		d.again = !h.MarkOpen()
		if d.wanted.Load() {
			return idleAgain
		}
	}
	d.again = false
	return r.idleEnd()
}

// idleEnd is where a spell of rest has nothing more to collect.
func (r *Runtime) idleEnd() time.Duration {
	h, d := r.heap, &r.idle
	h.IdleOver()
	if !d.going {
		h.DrainHostRootCleanups() // too little to collect for
		return 0
	}
	d.going = false
	h.GiveFree()
	r.idleOver()
	gopace.Idle(h.DroppedAtRest())
	return 0
}

// idleOver is after a collection on another goroutine than the host's. The
// callbacks of a FinalizationRegistry that it queued run as the host has the
// runtime run its jobs, which who waits for some (HostJobsReady) is told.
func (r *Runtime) idleOver() {
	if len(r.pendingCleanups) != 0 {
		r.hostJobs.wake()
	}
}

// IdleClock is for a test: after is called with the function that looks at the
// runtime once a time has gone by, in place of a timer, and may call it when it
// likes, on a goroutine of its own, or never. eager has the looks begin now, each
// collect, whatever was allocated, and another follow it. With neither the runtime
// is never looked at: one that a test collects by its heap, with no call into it,
// is to have that.
func (r *Runtime) IdleClock(after func(d time.Duration, f func()), eager bool) {
	r.BeginUse()
	defer r.EndUse()
	if after == nil {
		after = func(time.Duration, func()) {}
	}
	r.idle.after, r.idle.eager = after, eager
	r.idle.clock++
	if eager {
		r.lookIn(idleAgain)
	}
}
