package vm

import (
	"context"
	"errors"
	"slices"
	"testing"
)

// TestHeapMatcherPoll verifies docs/engine-heap-design.md's TestHeapMatcherPoll:
// Runtime.borrowPoll checks stopped, abort, and context cancellation without
// invoking debugger turns, memory-limit checks, or collections while noGC > 0.
func TestHeapMatcherPoll(t *testing.T) {
	t.Parallel()

	r := newTestRuntime(t, Config{Debug: true, MemoryLimit: 1 << 20})
	defer func() { r.Close(); r.ReleaseClosed() }()

	// Enter a noGC critical section with both debugger and memory meter active.
	r.EnterNoGC()
	defer r.LeaveNoGC()

	// Must not panic or collect even when a pending debug stop or meter is present.
	if err := r.borrowPoll(); err != nil {
		t.Fatalf("borrowPoll on healthy runtime = %v, want nil", err)
	}
	if r.borrowPollCheck() != nil {
		t.Fatalf("borrowPollCheck with no abort/ctx should be nil")
	}

	// Context cancellation stops borrowPoll cleanly.
	ctx, cancel := context.WithCancel(context.Background())
	r.SetContext(ctx)
	if r.borrowPollCheck() == nil {
		t.Fatalf("borrowPollCheck with cancellable ctx should be non-nil")
	}
	cancel()
	if err := r.borrowPoll(); !errors.Is(err, context.Canceled) {
		t.Fatalf("borrowPoll after ctx cancel = %v, want context.Canceled", err)
	}
	r.ClearStop()
	r.SetContext(nil)

	// Explicit abort channel stops borrowPoll cleanly.
	ab := make(chan struct{})
	r.SetAbort(ab)
	if err := r.borrowPoll(); err != nil {
		t.Fatalf("borrowPoll before abort = %v, want nil", err)
	}
	close(ab)
	if err := r.borrowPoll(); !errors.Is(err, context.Canceled) {
		t.Fatalf("borrowPoll after abort = %v, want context.Canceled", err)
	}
}

// TestHeapBorrowGoRequiresNoGC verifies that String.BorrowGo and
// String.BorrowUnits16 succeed inside a noGC critical section and panic when
// called with noGC == 0.
func TestHeapBorrowGoRequiresNoGC(t *testing.T) {
	t.Parallel()

	r := newTestRuntime(t, Config{})
	defer func() { r.Close(); r.ReleaseClosed() }()

	ascii := r.newString("hello_world")
	utf := r.newString("héllo😀")

	// Calling outside noGC must panic.
	for _, tc := range []struct {
		name string
		fn   func()
	}{
		{"BorrowGo", func() { _ = r.strBorrowGo(ascii) }},
		{"BorrowUnits16", func() { _ = r.strBorrowUnits16(utf) }},
	} {
		var recovered any
		func() {
			defer func() { recovered = recover() }()
			tc.fn()
		}()
		if recovered == nil {
			t.Fatalf("%s with noGC==0 did not panic", tc.name)
		}
	}

	// Inside noGC, both return exact views.
	r.EnterNoGC()
	if got := r.strBorrowGo(ascii); got != "hello_world" {
		t.Fatalf("BorrowGo = %q, want hello_world", got)
	}
	if got := r.strBorrowUnits16(utf); len(got) != r.strLen(utf) {
		t.Fatalf("BorrowUnits16 len = %d, want %d", len(got), r.strLen(utf))
	}
	r.LeaveNoGC()
}

// TestHeapCopyGoSafeAcrossClose verifies that String.CopyGo and
// String.CopyUnits16 produce independent Go-owned copies for ASCII, UTF-8, and
// rope strings that remain readable after Runtime.Close().
func TestHeapCopyGoSafeAcrossClose(t *testing.T) {
	t.Parallel()

	r := newTestRuntime(t, Config{})
	v, err := r.Run(compileForTest(t, `("abc_" + "def_" + "ghi") + "😀"`))
	if err != nil {
		t.Fatal(err)
	}
	s := v.String()
	goCopy := r.strCopyGo(s)
	u16Copy := r.strCopyUnits16(s)
	wantU16 := slices.Clone(r.strCodeUnits(s))

	r.Close()
	r.ReleaseClosed()

	if goCopy != "abc_def_ghi😀" {
		t.Fatalf("CopyGo after Close = %q", goCopy)
	}
	if !slices.Equal(u16Copy, wantU16) {
		t.Fatalf("CopyUnits16 after Close = %v, want %v", u16Copy, wantU16)
	}
}
