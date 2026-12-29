package vm

import (
	"testing"
	"time"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// turnGarbage is a runtime whose collections are each found to take what the test
// says, whatever the machine does besides.
type turnGarbage struct {
	*Runtime
	t     *testing.T
	takes time.Duration // what goes by between two looks at the clock
}

func newTurnGarbage(t *testing.T, takes time.Duration, steps bool) *turnGarbage {
	now, g := time.Duration(0), &turnGarbage{t: t, takes: takes}
	g.Runtime = newTestRuntime(t, Config{
		HeapHooks: &heap.ReserveHooks{Clock: func() time.Duration { now += g.takes; return now }},
		test:      &testConfig{heapSteps: &heap.StepMode{On: steps}},
	})
	return g
}

// call is a call of the host's, at whose end the turn ends.
func (r *turnGarbage) call(src string) {
	r.t.Helper()
	if _, err := entryRun(r.t, r.Runtime, src); err != nil {
		r.t.Fatal(err)
	}
	r.DrainJobs()
}

func (r *turnGarbage) inUse() uint64 {
	s := r.heap.MemoryStats()
	return s.LargeObjectBytes + s.OccupiedLineBytes + s.GoExternalBytes + s.RecordBytes
}

// eachTurnGarbage calls f for a script's collections at a stroke and in steps.
func eachTurnGarbage(t *testing.T, f func(t *testing.T, steps bool)) {
	for name, steps := range map[string]bool{"stroke": false, "steps": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f(t, steps)
		})
	}
}

// TestRefusedGarbageIsBounded: a script that leaves large garbage in each turn, on a
// machine so slow that no turn's end collects and that marks in steps are outrun, is
// collected by its heap's growth: what is in use settles. It grew without end where
// what died behind a mark was taken for alive (diedBehind).
func TestRefusedGarbageIsBounded(t *testing.T) {
	t.Parallel()
	eachTurnGarbage(t, func(t *testing.T, steps bool) {
		r := newTurnGarbage(t, 15*time.Millisecond, steps)
		r.call(`var last, live = []; for (let i = 0; i < 200000; i++) live.push({ i, a: [i, i] })`)
		r.heap.CollectMajor()
		live, most := r.inUse(), uint64(0)
		for range 200 {
			r.call(`last = new Array(1500000).fill(1); 0`)
			most = max(most, r.inUse())
		}
		// 54 and 89 MB. A mark that a cycle of Go's opens may find that nothing died
		// yet, and puts the next one off once: 215. It was 489, and grew.
		if want := uint64(320 << 20); most > want {
			countErrorf(t, "%d MB in use with %d MB alive, want %d at most", most>>20, live>>20, want>>20)
		}
	})
}
