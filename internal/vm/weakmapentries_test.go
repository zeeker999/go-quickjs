package vm

import (
	"math/rand/v2"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// TestWeakMapKeyEntriesInOrder verifies that a single key inserted across 64
// WeakMaps in randomized order, with interleaved deletes, GC cycles, and
// re-sets, always agrees with a reference Go map across every WeakMap.
func TestWeakMapKeyEntriesInOrder(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()

	sc := r.heap.OpenHandleScope()
	defer r.heap.CloseHandleScope(sc)

	key := Obj(r.newObj(0, ClassObject))
	r.heap.PinValue(key.HeapValue())

	maps := make([]*weakMap, 64)
	for i := range maps {
		mo, m := newTestWeakMap(r)
		r.heap.PinRef(heap.Ref(mo))
		maps[i] = m
		// Give each map an unrelated transient entry first.
		maps[i].set(r, Obj(r.newObj(0, ClassObject)), Int(-1))
	}
	want := map[int]float64{}
	check := func(when string) {
		t.Helper()
		for i, m := range maps {
			v, ok := m.get(r, key)
			w, has := want[i]
			if ok != has || (ok && v.Number() != w) {
				t.Fatalf("%s: map %d: get = %v %v, want %v %v", when, i, v, ok, w, has)
			}
		}
	}

	rng := rand.New(rand.NewPCG(1, 2))
	for _, i := range rng.Perm(len(maps)) {
		maps[i].set(r, key, Int(i))
		want[i] = float64(i)
	}
	check("set")

	// Collect the unrelated transient keys and verify live entries remain intact.
	r.heap.CollectMajor()
	check("after-gc")

	for i := 0; i < len(maps); i += 3 {
		if !maps[i].delete(r, key) {
			t.Fatalf("delete from map %d found nothing", i)
		}
		delete(want, i)
	}
	if maps[0].delete(r, key) {
		t.Fatal("a second delete from map 0 found an entry")
	}
	check("delete")

	// Delete most remaining entries and re-set a subset.
	for i := 0; i < len(maps); i++ {
		if i%4 != 1 {
			maps[i].delete(r, key)
			delete(want, i)
		}
	}
	if maps[2].delete(r, key) {
		t.Fatal("delete from an already-deleted map found an entry")
	}
	check("bulk-delete")

	for _, i := range []int{2, 40, 1, 63} {
		maps[i].set(r, key, Int(100+i))
		want[i] = float64(100 + i)
	}
	check("set-again")

	// Add two new maps and verify all entries survive another major GC.
	for i := 64; i < 66; i++ {
		mo, m := newTestWeakMap(r)
		r.heap.PinRef(heap.Ref(mo))
		maps = append(maps, m)
		m.set(r, key, Int(100+i))
		want[i] = float64(100 + i)
	}
	r.heap.CollectMajor()
	check("new-maps")

	for i := range maps {
		maps[i].delete(r, key)
		delete(want, i)
	}
	check("cleared")
}
