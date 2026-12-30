package heap

import (
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-quickjs/go-quickjs/internal/gopace"
)

// TestCatchUp: a host that has got ahead of Go's collector with what it may have dropped
// waits between turns for a cycle, and the heap is collected for what that found; for no
// longer than waitMost where the cycle takes its time, and not again before it has
// allocated more; and no more for what turned out to be kept.
func TestCatchUp(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	if goMemory {
		t.Skip("the heap lies on Go's, whose collector is paced by it")
	}
	if gopace.Goal(0, 0) > 1<<40 {
		t.Skip("Go's collector is off")
	}
	// gate, while it is held, keeps h's own cycles from beginning.
	var gate sync.Mutex
	var begun atomic.Int32
	h, err := New(Config{GoGC: func() { begun.Add(1); gate.Lock(); gate.Unlock(); runtime.GC() }})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	const size = 4 << 20
	text := strings.Repeat("x", size)
	give := func(n int) (cells []*RootCell) {
		for range n {
			s, err := h.AllocFlatASCIIString(text)
			if err != nil {
				t.Fatal(err)
			}
			cells = append(cells, h.NewHostRoot(StringValue(s)))
		}
		return cells
	}
	// The pace asks for cycles of its own, which are not h's, at a major collection.
	major := func() {
		h.CollectMajor()
		for !gopace.Await(waitMost) {
		}
	}
	// caught calls in, as a host does turn after turn, until the heap was collected for a
	// cycle or there is nothing to wait for. A call that goes on without has waited its
	// time.
	caught := func() bool {
		for h.hostRoots.behind {
			h.hostRoots.waitedAt, h.stats.WaitedMost = 0, 0
			if h.CatchUp() {
				return true
			}
			if waited := time.Duration(h.stats.WaitedMost); waited < waitMost {
				t.Errorf("went on after %v, want %v", waited, waitMost)
				return false
			}
		}
		return false
	}
	major()
	give(2)
	major()
	if h.CatchUp() || h.stats.CatchUps != 0 {
		t.Error("waited for 8 MB")
	}

	// A cycle that ends in time, or in the time of some turns.
	kept := give(40)
	major()
	if h.hostRoots.behind == false {
		t.Fatal("not behind with 160 MB")
	}
	kept = nil
	if !caught() {
		t.Error("no collection for 168 MB dropped")
	}
	if n := h.MemoryStats().LargeObjectBytes; n >= 8*size {
		t.Errorf("%d MB are left of what was dropped", n>>20)
	}

	// One that does not: the host goes on, waits again once it has allocated more, at an
	// allocation as well, and is caught up with in the end.
	gate.Lock()
	was := begun.Load()
	kept = give(40)
	h.CollectMajor()
	for begun.Load() == was { // one of the pace's may be under way
		h.hostRoots.waitedAt = 0
		h.CatchUp()
	}
	h.hostRoots.waitedAt = 0
	waits := h.stats.CatchUps
	for range 3 {
		if h.CatchUp() {
			t.Fatal("caught up with by a cycle that is not over")
		}
	}
	if n := h.stats.CatchUps - waits; n != 1 {
		t.Errorf("waited %d times with nothing allocated, want 1", n)
	}
	kept = append(kept, give(3)...)
	if n := h.stats.CatchUps - waits; n < 2 {
		t.Errorf("waited %d times by 12 MB later, want 2 at least", n)
	}
	runtime.KeepAlive(kept)
	kept = nil
	gate.Unlock()
	for range 1000 {
		if give(1); h.MemoryStats().LargeObjectBytes < 40*size {
			break
		}
		h.Safepoint()
	}
	if n := h.MemoryStats().LargeObjectBytes; n >= 40*size {
		t.Errorf("%d MB are left once the cycle is over", n>>20)
	}

	// Kept: a cycle finds them alive, and nothing waits for them again.
	kept = give(40)
	major()
	caught()
	waits = h.stats.CatchUps
	major()
	h.hostRoots.waitedAt = 0
	if h.CatchUp(); h.stats.CatchUps != waits {
		t.Error("waited for what was found alive")
	}

	// 40 MB more that may have been dropped: a short call into the runtime does not pay
	// for asking.
	kept = append(kept, give(10)...)
	major()
	asked := gopace.GoalsAsked()
	for range 1000 {
		h.CatchUp()
	}
	if n := gopace.GoalsAsked() - asked; asked == 0 || n != 0 {
		t.Errorf("Go's figures read %d times in 1,000 calls, %d before; want 0, and some", n, asked)
	}
	runtime.KeepAlive(kept)
}

// TestDroppedInACycleIsNotKept: what a host was given while a cycle of Go's ran is alive
// after it whether the host still has it or not. The collection for that cycle does not
// take it for what is kept, by which the next cycle would be due later: one that began
// after says what is.
func TestDroppedInACycleIsNotKept(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	if goMemory {
		t.Skip("the heap lies on Go's, whose collector is paced by it")
	}
	if gopace.Goal(0, 0) > 1<<40 {
		t.Skip("Go's collector is off")
	}
	var gate sync.Mutex
	h, err := New(Config{GoGC: func() { gate.Lock(); gate.Unlock(); runtime.GC() }})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	const size = 4 << 20
	text := strings.Repeat("x", size)
	give := func(n int) (cells []*RootCell) {
		for range n {
			s, err := h.AllocFlatASCIIString(text)
			if err != nil {
				t.Fatal(err)
			}
			cells = append(cells, h.NewHostRoot(StringValue(s)))
		}
		return cells
	}
	over := func() {
		for !gopace.Await(waitMost) {
		}
	}
	// cycle has one run that begins now, while during is called.
	cycle := func(during func()) {
		runtime.GC() // what the pace has asked for, or Go by itself, is over
		over()
		gate.Lock()
		was := gopace.Begun()
		if !gopace.Collect(h.goGC, nil) {
			t.Fatal("a cycle is under way")
		}
		for gopace.Begun() == was {
			runtime.Gosched()
		}
		during()
		gate.Unlock()
		over()
		h.collectDropped()
	}
	dropped := give(20)
	h.CollectMajor()
	runtime.KeepAlive(dropped)
	dropped = nil
	var later []*RootCell
	cycle(func() { later = give(10) })
	if n := h.MemoryStats().LargeObjectBytes; n >= 20*size {
		t.Errorf("%d MB in use, want the 40 given while the cycle ran", n>>20)
	}
	if n := h.hostRoots.own; n >= size {
		t.Errorf("%d MB are taken for kept that the cycle said nothing of", n>>20)
	}
	cycle(func() {})
	if n := h.hostRoots.own; n < 10*size {
		t.Errorf("%d MB are known to be kept, want 40", n>>20)
	}
	runtime.KeepAlive(later)
}

// TestLookDueByAllThatHasGrown: a major collection that comes meanwhile, by the heap's own
// goal, does not put off the one that tells the pace: that goes by all that may have been
// dropped, and not by what has come since.
func TestLookDueByAllThatHasGrown(t *testing.T) {
	// Serial: asks for collections, which the process's pace answers one at a time.
	if goMemory {
		t.Skip("the heap lies on Go's, whose collector is paced by it")
	}
	h, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	const size = 4 << 20
	text := strings.Repeat("x", size)
	var cells []*RootCell
	give := func(n int) {
		for range n {
			s, err := h.AllocFlatASCIIString(text)
			if err != nil {
				t.Fatal(err)
			}
			cells = append(cells, h.NewHostRoot(StringValue(s)))
		}
	}
	set := func() { h.hostRoots.goal, h.hostRoots.behind = 128<<20, false }
	give(15)
	h.CollectMajor()
	set()
	for !gopace.Await(waitMost) {
	}
	if h.lookDue() {
		t.Error("due with nothing allocated since the last")
	}
	n := 0
	for ; !h.lookDue(); n++ {
		if n == 40 {
			t.Fatal("not due with 160 MB more")
		}
		give(1)
		set()
	}
	if n != 9 {
		t.Errorf("due once %d MB may have been dropped, want 96 of a goal of 128", 60+4*n)
	}
	runtime.KeepAlive(cells)
}
