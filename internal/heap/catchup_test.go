package heap

import (
	"runtime"
	"strings"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/gopace"
)

// TestCatchUp: a heap whose last major collection found much alive that a host may have
// dropped waits for a cycle of Go's between turns, and collects; and does neither again
// for what turned out to be kept.
func TestCatchUp(t *testing.T) {
	// Serial: forces collections (runtime.GC).
	if goMemory {
		t.Skip("the heap lies on Go's, whose collector is paced by it")
	}
	cycles := 0
	h, err := New(Config{GoGC: func() { cycles++; runtime.GC() }})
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
	h.CollectMajor()
	give(2)
	h.CollectMajor()
	if h.CatchUp() {
		t.Error("waited for 8 MB")
	}
	give(40)
	h.CollectMajor()
	if !h.CatchUp() || cycles != 1 {
		t.Errorf("%d cycles for 168 MB dropped, want 1", cycles)
	}
	if n := h.MemoryStats().LargeObjectBytes; n >= 8*size {
		t.Errorf("%d MB are left of what was dropped", n>>20)
	}
	kept := give(40)
	h.CollectMajor()
	for range 3 {
		h.CatchUp()
		h.CollectMajor()
	}
	if cycles != 2 {
		t.Errorf("%d cycles by the time 160 MB kept were looked at three times, want 2", cycles)
	}
	runtime.KeepAlive(kept)

	// 40 MB more that may have been dropped, short of what a host waits for: a short
	// call into the runtime does not pay for asking.
	kept = append(kept, give(10)...)
	h.CollectMajor()
	asked := gopace.BehindAsked()
	for range 1000 {
		h.CatchUp()
	}
	if n := gopace.BehindAsked() - asked; asked == 0 || n != 0 || cycles != 2 {
		t.Errorf("Go's figures read %d times in 1,000 calls, %d before, %d cycles; want 0, some and 2", n, asked, cycles)
	}
	runtime.KeepAlive(kept)
}
