package vm

import (
	"math/rand/v2"
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// A WeakMap answers for its keys through sets and deletes in any order, and a
// mark of a deleted key stays only where a probe must go on past it: none before
// a free slot, and none at all once every key is deleted.
func TestWeakMapProbes(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	sc := r.heap.OpenHandleScope()
	defer r.heap.CloseHandleScope(sc)
	owner := r.newObjExt(0, ClassWeakMap, 0)
	r.heap.PinRef(heap.Ref(owner))
	m := newWeakMap(owner)
	r.objSetData(owner, m)
	keys := make([]Value, 200)
	for i := range keys {
		keys[i] = Obj(r.newObj(0, ClassObject))
		r.heap.PinValue(keys[i].HeapValue())
	}
	check := func(want map[int]int) {
		t.Helper()
		for i, k := range keys {
			v, ok := m.get(r, k)
			if n, has := want[i]; ok != has || has && v != Int(n) {
				t.Fatalf("key %d has %v, %v, want %d, %v", i, v, ok, n, has)
			}
		}
		if m.size != len(want) {
			t.Fatalf("the map says it has %d keys, want %d", m.size, len(want))
		}
		_, s := m.slots(r)
		used := 0
		for i := range s {
			if s[i].key == Value(heap.Undefined) {
				continue
			}
			used++
			if s[i].key == Value(heap.DeletedKey) && s[(i+1)&(len(s)-1)].key == Value(heap.Undefined) {
				t.Fatalf("slot %d is marked deleted before a free one", i)
			}
		}
		if used != m.used {
			t.Fatalf("the map counts %d slots in use, %d are", m.used, used)
		}
	}
	rnd := rand.New(rand.NewPCG(1, 2))
	want := map[int]int{}
	for n := range 20000 {
		i := rnd.IntN(len(keys))
		if rnd.IntN(2) == 0 {
			m.set(r, keys[i], Int(n))
			want[i] = n
		} else {
			_, has := want[i]
			if m.delete(r, keys[i]) != has {
				t.Fatalf("step %d: the delete of key %d answered %v", n, i, !has)
			}
			delete(want, i)
		}
		if n%97 == 0 {
			check(want)
		}
	}
	for _, i := range rnd.Perm(len(keys)) {
		m.delete(r, keys[i])
		delete(want, i)
	}
	check(want)
	if m.used != 0 {
		t.Errorf("%d slots are in use of a map with every key deleted", m.used)
	}
}

// TestWeakMapOldEntryDuringOpenMark verifies that writing old keys/values into
// an old WeakMap table (and backward-shift deleting them) while a stepped
// major mark is open still triggers ElementBarrier so settled cards are
// rescanned and no dangling reference is visited.
func TestWeakMapOldEntryDuringOpenMark(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{test: &testConfig{
		heapSteps:  &heap.StepMode{On: true, Small: true, Every: 1, Objects: 1, Hold: 4},
		heapChecks: &heap.Checks{Poison: true, VerifyMinor: true, VerifyHeap: true},
	}})
	defer r.Close()
	sc := r.heap.OpenHandleScope()
	defer r.heap.CloseHandleScope(sc)

	owner := r.newObjExt(0, ClassWeakMap, 0)
	r.heap.PinRef(heap.Ref(owner))
	m := newWeakMap(owner)
	r.objSetData(owner, m)

	const n = 256
	keys := make([]Value, n)
	vals := make([]Value, n)
	for i := range n {
		keys[i] = Obj(r.newObj(0, ClassObject))
		vals[i] = Obj(r.newObj(0, ClassObject))
		r.heap.PinValue(keys[i].HeapValue())
		r.heap.PinValue(vals[i].HeapValue())
		if i < n/2 {
			m.set(r, keys[i], vals[i])
		}
	}
	// Promote the WeakMap, its table, and all keys/values to old.
	r.heap.CollectMajor()

	// Trigger minor collections until a stepped major mark is open.
	for range 16 {
		if r.heap.MarkOpen() {
			break
		}
		for range 32 {
			r.newObj(0, ClassObject)
		}
		r.heap.CollectMinor()
	}
	if !r.heap.MarkOpen() {
		t.Fatal("failed to open stepped major mark")
	}

	// Insert old (key, value) pairs and delete entries (exercising both set
	// and backward-shift delete barriers) while the stepped mark is open.
	for i := n / 2; i < n; i++ {
		m.set(r, keys[i], vals[i])
	}
	for i := 0; i < n; i += 3 {
		m.delete(r, keys[i])
	}
	// Exercise updating an existing entry with an old heap object value.
	for i := 1; i < n; i += 3 {
		m.set(r, keys[i], vals[(i+1)%n])
	}

	r.heap.CollectMinor()
	r.heap.CollectMajor()

	for i := range n {
		got, ok := m.get(r, keys[i])
		switch {
		case i%3 == 0:
			if ok {
				t.Fatalf("key %d unexpectedly present after delete", i)
			}
		case i%3 == 1:
			if !ok || got != vals[(i+1)%n] {
				t.Fatalf("key %d = (%v, %v), want (%v, true)", i, got, ok, vals[(i+1)%n])
			}
		default:
			if !ok || got != vals[i] {
				t.Fatalf("key %d = (%v, %v), want (%v, true)", i, got, ok, vals[i])
			}
		}
	}
}
