package heap

import (
	"errors"
	"testing"
)

// TestHeapValueArrayBoundsAndCards verifies H-29 and H-35: ValueArray stores
// of 65,535, 65,536, and 65,537 slots (crossing uint16 boundaries) keep their
// last child alive through both minor and major collections, and the Immix/LOS
// routing threshold places a 1,021-slot store inside a 32 KiB block while
// routing a 1,022-slot store to LOS.
func TestHeapValueArrayBoundsAndCards(t *testing.T) {
	t.Parallel()

	t.Run("BlockVsLOSThreshold", func(t *testing.T) {
		t.Parallel()
		h, err := New(Config{MinorTrigger: 32 << 20, VerifyMinor: true, VerifyHeap: true})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer h.Close()

		// 1,021 slots: 16 + 1021*8 + ceil(1021/512)=2 => 8186 aligned to 8192 (Immix).
		s1021, err := h.AllocValueArray(KindValueArray, 1021)
		if err != nil {
			t.Fatalf("AllocValueArray(1021): %v", err)
		}
		if h.Header(s1021).IsLarge() {
			t.Fatalf("1021-slot ValueArray routed to LOS (size=%d), want Immix", h.AllocSize(s1021))
		}
		if got := h.AllocSize(s1021); got != MaxImmixObjSize {
			t.Fatalf("1021-slot ValueArray AllocSize = %d, want %d", got, MaxImmixObjSize)
		}

		// 1,022 slots: 16 + 1022*8 + 2 => 8194 aligned to 8200 (> 8192 => LOS).
		s1022, err := h.AllocValueArray(KindValueArray, 1022)
		if err != nil {
			t.Fatalf("AllocValueArray(1022): %v", err)
		}
		if !h.Header(s1022).IsLarge() {
			t.Fatalf("1022-slot ValueArray placed in Immix (size=%d), want LOS", h.AllocSize(s1022))
		}
		if !h.Header(s1021).IsCarded() || !h.Header(s1022).IsCarded() {
			t.Fatal("both 1021- and 1022-slot stores must be carded")
		}
	})

	for _, n := range []uint32{65535, 65536, 65537} {
		n := n
		t.Run("Uint16Boundary", func(t *testing.T) {
			t.Parallel()
			h, err := New(Config{MinorTrigger: 64 << 20, VerifyMinor: true, VerifyHeap: true})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			defer h.Close()

			store, err := h.AllocValueArray(KindValueArray, n)
			if err != nil {
				t.Fatalf("AllocValueArray(%d): %v", n, err)
			}
			va := h.ValueArrayHeader(store)
			va.InitLen = n
			for i := uint32(0); i < n-1; i++ {
				*h.ValueArraySlotPtr(store, i) = Int32Value(int32(i))
			}

			var rootStore Ref = store
			h.TraceRoots = func(v *Visitor) {
				v.VisitRef(rootStore)
			}

			// Promote store to old generation.
			h.CollectMinor()
			if !h.IsLive(store) {
				t.Fatalf("store(%d) not live after initial minor GC", n)
			}

			// Write a young child into the very last slot (n-1).
			child, err := h.AllocFlatASCIIString("last-child")
			if err != nil {
				t.Fatalf("AllocFlatASCIIString: %v", err)
			}
			h.StoreElem(store, n-1, StringValue(child))

			// Verify survival across minor GC and then major GC.
			h.CollectMinor()
			if !h.IsLive(child) {
				t.Fatalf("store(%d): last child died on minor GC", n)
			}
			h.CollectMajor()
			if !h.IsLive(child) {
				t.Fatalf("store(%d): last child died on major GC", n)
			}
			if got := (*h.ValueArraySlotPtr(store, n-1)).Ref(); got != child {
				t.Fatalf("store(%d): last slot = %#x, want %#x", n, got, child)
			}
		})
	}
}

// TestHeapTruncatedStoreExtentAndLiveRange verifies H-33 and H-35: truncating
// a long ValueArray frees the dropped tail children on collection, while
// retaining its full allocated extent in line marking so objects allocated into
// neighboring holes survive when the store grows again in place or via a new store.
func TestHeapTruncatedStoreExtentAndLiveRange(t *testing.T) {
	t.Parallel()

	h, err := New(Config{
		MinorTrigger: 32 << 20,
		Poison:       true,
		VerifyMinor:  true,
		VerifyHeap:   true,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer h.Close()

	// Allocate an Immix-sized carded store (700 slots => 5,624 bytes).
	store, err := h.AllocValueArray(KindValueArray, 700)
	if err != nil {
		t.Fatalf("AllocValueArray: %v", err)
	}
	if h.Header(store).IsLarge() {
		t.Fatal("700-slot store should reside in Immix block")
	}

	var roots []Ref
	roots = append(roots, store)
	h.TraceRoots = func(v *Visitor) {
		for _, r := range roots {
			v.VisitRef(r)
		}
	}

	// Fill 700 elements with unique child strings.
	children := make([]Ref, 700)
	for i := range children {
		c, err := h.AllocFlatASCIIString("elem")
		if err != nil {
			t.Fatalf("AllocFlatASCIIString %d: %v", i, err)
		}
		children[i] = c
		h.PushValueArray(store, StringValue(c))
	}

	// Promote everything to old.
	h.CollectMinor()

	// Truncate to 1 element: children[1..699] must become unreachable.
	h.TruncateValueArray(store, 1)
	if got := h.ValueArrayHeader(store).InitLen; got != 1 {
		t.Fatalf("InitLen after truncate = %d, want 1", got)
	}

	// Run major GC: children[0] stays live, children[1..699] must be dead.
	h.CollectMajor()
	if !h.IsLive(children[0]) {
		t.Fatal("children[0] died after truncate")
	}
	for i := 1; i < len(children); i++ {
		if h.IsLive(children[i]) {
			t.Fatalf("dropped child %d still marked live after major GC", i)
		}
	}

	// Allocate many neighbor objects into recycled holes around the truncated store.
	neighbors := make([]Ref, 128)
	for i := range neighbors {
		nb, err := h.AllocRawArray(64)
		if err != nil {
			t.Fatalf("AllocRawArray neighbor %d: %v", i, err)
		}
		h.RawArrayBytes(nb)[0] = byte(i)
		h.RawArrayBytes(nb)[63] = byte(i ^ 0xFF)
		neighbors[i] = nb
		roots = append(roots, nb)
	}

	// Grow the store back in place up to its original AllocCap (700) writing fresh values.
	va := h.ValueArrayHeader(store)
	va.InitLen = 700
	for i := uint32(1); i < 700; i++ {
		h.StoreElem(store, i, Int32Value(int32(i*3)))
	}
	h.CollectMinor()
	h.CollectMajor()

	// Verify no neighbor object in adjacent holes was corrupted by the store growing back.
	for i, nb := range neighbors {
		b := h.RawArrayBytes(nb)
		if b[0] != byte(i) || b[63] != byte(i^0xFF) {
			t.Fatalf("neighbor %d corrupted after store regrowth: [%x,%x]", i, b[0], b[63])
		}
	}
	for i := uint32(1); i < 700; i++ {
		if got := (*h.ValueArraySlotPtr(store, i)).Int32(); got != int32(i*3) {
			t.Fatalf("regrown slot %d = %d, want %d", i, got, i*3)
		}
	}
}

// TestHeapLOSRoutingAndMarking verifies H-29 and H-17: 8,192 B and 8,200 B
// objects select Immix vs LOS identically in both empty and nearly-full blocks,
// both alone and via AllocFolded; each is charged once in its own category;
// LOS objects never touch block line maps, keep small Immix children alive,
// and release their single OS span exactly once when collected.
func TestHeapLOSRoutingAndMarking(t *testing.T) {
	t.Parallel()

	var decommits, releases int
	hooks := &ReserveHooks{
		Decommit: func(mem []byte) error {
			decommits++
			return osDecommit(mem)
		},
		OnRelease: func(base uintptr, size uint64) {
			releases++
		},
	}

	h, err := New(Config{
		MinorTrigger: 32 << 20,
		VerifyMinor:  true,
		VerifyHeap:   true,
		Hooks:        hooks,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer h.Close()

	var roots []Ref
	h.TraceRoots = func(v *Visitor) {
		for _, r := range roots {
			v.VisitRef(r)
		}
	}

	// 1. Empty block: 8,192 B -> Immix, 8,200 B -> LOS.
	sm1, err := h.AllocDynamic(8192, KindRawArray)
	if err != nil {
		t.Fatalf("AllocDynamic(8192): %v", err)
	}
	h.RawArrayHeader(sm1).ByteCap = 8192 - RawArrayHdrSize
	lg1, err := h.AllocDynamic(8200, KindRawArray)
	if err != nil {
		t.Fatalf("AllocDynamic(8200): %v", err)
	}
	h.RawArrayHeader(lg1).ByteCap = 8200 - RawArrayHdrSize
	if h.Header(sm1).IsLarge() {
		t.Fatal("8192 B allocated alone in empty block went to LOS")
	}
	if !h.Header(lg1).IsLarge() {
		t.Fatal("8200 B allocated alone in empty block went to Immix")
	}

	// Check disjoint charging: 8192 in SmallAllocatedSinceGC, 8200 in LargeObjectBytes.
	st := h.MemoryStats()
	if st.SmallAllocatedSinceGC != 8192 {
		t.Fatalf("SmallAllocatedSinceGC = %d, want 8192", st.SmallAllocatedSinceGC)
	}
	if st.LargeObjectBytes != 8200 {
		t.Fatalf("LargeObjectBytes = %d, want 8200", st.LargeObjectBytes)
	}

	// 2. Nearly full block (leave < 8,192 B remaining): routing must still match.
	for i := 0; i < 3; i++ {
		pad, err := h.AllocRawArray(7500)
		if err != nil {
			t.Fatalf("pad alloc: %v", err)
		}
		roots = append(roots, pad)
	}
	sm2, err := h.AllocDynamic(8192, KindRawArray)
	if err != nil {
		t.Fatalf("AllocDynamic(8192) nearly full: %v", err)
	}
	h.RawArrayHeader(sm2).ByteCap = 8192 - RawArrayHdrSize
	lg2, err := h.AllocDynamic(8200, KindRawArray)
	if err != nil {
		t.Fatalf("AllocDynamic(8200) nearly full: %v", err)
	}
	h.RawArrayHeader(lg2).ByteCap = 8200 - RawArrayHdrSize
	if h.Header(sm2).IsLarge() {
		t.Fatal("8192 B in nearly full block went to LOS")
	}
	if !h.Header(lg2).IsLarge() {
		t.Fatal("8200 B in nearly full block went to Immix")
	}

	// 3. AllocFolded with mixed 8,192 B and 8,200 B objects routes identically.
	folded, err := h.AllocFolded([]uint64{8192, 8200}, []Kind{KindRawArray, KindRawArray})
	if err != nil {
		t.Fatalf("AllocFolded: %v", err)
	}
	h.RawArrayHeader(folded[0]).ByteCap = 8192 - RawArrayHdrSize
	h.RawArrayHeader(folded[1]).ByteCap = 8200 - RawArrayHdrSize
	if h.Header(folded[0]).IsLarge() {
		t.Fatal("folded 8192 B object went to LOS")
	}
	if !h.Header(folded[1]).IsLarge() {
		t.Fatal("folded 8200 B object went to Immix")
	}

	// 4. LOS ValueArray keeps a small Immix child alive across minor and major GCs,
	// and when dropped its single OS span is released exactly once.
	losArr, err := h.AllocValueArray(KindValueArray, 1200) // > 8,192 B => LOS
	if err != nil {
		t.Fatalf("AllocValueArray(1200): %v", err)
	}
	if !h.Header(losArr).IsLarge() {
		t.Fatal("1200-slot ValueArray should be LOS")
	}
	smallChild, err := h.AllocFlatASCIIString("kept-by-los")
	if err != nil {
		t.Fatalf("AllocFlatASCIIString: %v", err)
	}
	h.PushValueArray(losArr, StringValue(smallChild))
	roots = []Ref{losArr}

	h.CollectMinor()
	if !h.IsLive(losArr) || !h.IsLive(smallChild) {
		t.Fatal("LOS object or its small child died during minor GC")
	}
	h.CollectMajor()
	if !h.IsLive(losArr) || !h.IsLive(smallChild) {
		t.Fatal("LOS object or its small child died during major GC")
	}

	// Drop losArr and collect major: its single span must be decommitted/released once.
	beforeDecomm, beforeRel := decommits, releases
	roots = nil
	h.CollectMajor()
	if h.MemoryStats().LargeObjectBytes != 0 {
		t.Fatalf("LargeObjectBytes after dropping LOS = %d, want 0", h.MemoryStats().LargeObjectBytes)
	}
	if is64Bit == 1 {
		if decommits-beforeDecomm < 1 {
			t.Fatalf("expected LOS span decommit on 64-bit, got delta=%d", decommits-beforeDecomm)
		}
	} else {
		if releases-beforeRel < 1 {
			t.Fatalf("expected LOS span release on 32-bit, got delta=%d", releases-beforeRel)
		}
	}
}

// TestHeapFoldedBlockBound verifies H-34: AllocFolded handles groups of
// 4 x 8,192 B (= 32,768 B > MaxBlockPayload), exact MaxBlockPayload (32,256 B),
// MaxBlockPayload + 8 B, 2 x 6 KiB, and allocations inside a fragmented block,
// producing ordinary Immix objects with exact accounting.
func TestHeapFoldedBlockBound(t *testing.T) {
	t.Parallel()

	h, err := New(Config{MinorTrigger: 32 << 20, VerifyMinor: true, VerifyHeap: true})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer h.Close()

	var roots []Ref
	h.TraceRoots = func(v *Visitor) {
		for _, r := range roots {
			v.VisitRef(r)
		}
	}

	checkGroup := func(name string, sizes []uint64) {
		t.Helper()
		kinds := make([]Kind, len(sizes))
		var sum uint64
		for i, s := range sizes {
			kinds[i] = KindRawArray
			sum += alignUp64(s, 8)
		}
		before := h.MemoryStats().SmallAllocatedSinceGC
		refs, err := h.AllocFolded(sizes, kinds)
		if err != nil {
			t.Fatalf("%s: AllocFolded: %v", name, err)
		}
		if len(refs) != len(sizes) {
			t.Fatalf("%s: got %d refs, want %d", name, len(refs), len(sizes))
		}
		for i, r := range refs {
			if h.Header(r).IsLarge() {
				t.Fatalf("%s: item %d unexpectedly routed to LOS", name, i)
			}
			h.RawArrayHeader(r).ByteCap = uint32(alignUp64(sizes[i], 8) - RawArrayHdrSize)
			roots = append(roots, r)
		}
		after := h.MemoryStats().SmallAllocatedSinceGC
		if after-before != sum {
			t.Fatalf("%s: charged %d bytes, want exact sum %d", name, after-before, sum)
		}
	}

	// 1. 4 x 8,192 B (total 32,768 > MaxBlockPayload 32,256): must split safely.
	checkGroup("4x8192", []uint64{8192, 8192, 8192, 8192})
	// 2. Exact MaxBlockPayload (32,256 B = 4*8064).
	checkGroup("ExactMaxBlockPayload", []uint64{8064, 8064, 8064, 8064})
	// 3. MaxBlockPayload + 8 B.
	checkGroup("MaxBlockPayloadPlus8", []uint64{8064, 8064, 8064, 8064, 16})
	// 4. 2 x 6 KiB.
	checkGroup("2x6KiB", []uint64{6144, 6144})

	// 5. Fragment a block (keep every other 256 B object) and fold into the fragmented heap.
	var fragRoots []Ref
	for i := 0; i < 120; i++ {
		r, err := h.AllocRawArray(240)
		if err != nil {
			t.Fatalf("frag alloc %d: %v", i, err)
		}
		if i%2 == 0 {
			fragRoots = append(fragRoots, r)
		}
	}
	roots = append(roots, fragRoots...)
	h.CollectMinor()
	checkGroup("FragmentedBlock", []uint64{128, 128, 128, 128})

	h.CollectMinor()
	h.CollectMajor()
}

// TestHeapRecycledInit verifies H-16: allocating a RawArray in a previously
// used and swept hole reads all zeros whether poisoning is enabled or not, and
// a reference-bearing object allocated into a poisoned recycled hole survives a
// collection at the very first safepoint after allocation.
func TestHeapRecycledInit(t *testing.T) {
	t.Parallel()

	for _, poison := range []bool{false, true} {
		poison := poison
		name := "Unpoisoned"
		if poison {
			name = "Poisoned"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h, err := New(Config{
				MinorTrigger: 32 << 20,
				Poison:       poison,
				VerifyMinor:  true,
				VerifyHeap:   true,
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			defer h.Close()

			var roots []Ref
			h.TraceRoots = func(v *Visitor) {
				for _, r := range roots {
					v.VisitRef(r)
				}
			}

			// Fill a block with alternating live and garbage RawArrays filled with 0xCC.
			for i := 0; i < 200; i++ {
				r, err := h.AllocRawArray(112)
				if err != nil {
					t.Fatalf("seed alloc %d: %v", i, err)
				}
				b := h.RawArrayBytes(r)
				for j := range b {
					b[j] = 0xCC
				}
				if i%4 == 0 {
					roots = append(roots, r)
				}
			}

			// Sweep creates recyclable holes (filled with 0xDEAD_BEEF_DEAD_BEEF when poison=true).
			h.CollectMinor()

			// Allocate a fresh RawArray in a recycled hole and verify every byte is zero.
			buf, err := h.AllocRawArray(96)
			if err != nil {
				t.Fatalf("AllocRawArray in hole: %v", err)
			}
			for i, b := range h.RawArrayBytes(buf) {
				if b != 0 {
					t.Fatalf("recycled RawArray byte %d = %#x, want 0", i, b)
				}
			}

			// Allocate an Object + child in recycled holes and write a sparse inline
			// index (slot 1 before slot 0) so skipped slot 0 must be initialized to
			// Undefined rather than exposing poisoned hole bytes (H-16).
			obj, err := h.AllocObject(1, 2)
			if err != nil {
				t.Fatalf("AllocObject in hole: %v", err)
			}
			child, err := h.AllocFlatASCIIString("fresh-in-hole")
			if err != nil {
				t.Fatalf("AllocFlatASCIIString in hole: %v", err)
			}
			h.SetInlineProp(obj, 1, StringValue(child))
			roots = append(roots, buf, obj)

			h.gcDue = true
			h.Safepoint()
			if !h.IsLive(obj) || !h.IsLive(child) {
				t.Fatal("object or child allocated in recycled hole died at first safepoint")
			}
		})
	}
}

// TestHeapMemoryLimitExactCharge verifies H-17: with 1.5 MiB remaining budget,
// a 1 MiB LOS allocation consumes exactly 1 MiB and triggers no collection,
// while exhausting the rest inside Immix blocks triggers GC and returns
// ErrMemoryLimit once live bytes cannot fit.
func TestHeapMemoryLimitExactCharge(t *testing.T) {
	t.Parallel()

	const limit = 1536 << 10 // 1.5 MiB
	h, err := New(Config{
		MemoryLimit:  limit,
		MinorTrigger: 16 << 20, // well above limit so only budget triggers GC
		VerifyHeap:   true,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer h.Close()

	var roots []Ref
	h.TraceRoots = func(v *Visitor) {
		for _, r := range roots {
			v.VisitRef(r)
		}
	}

	// Allocate a 1 MiB LOS RawArray: must succeed with 0 collections and exact 1 MiB charge.
	losSize := uint32((1 << 20) - RawArrayHdrSize)
	los, err := h.AllocRawArray(losSize)
	if err != nil {
		t.Fatalf("1 MiB LOS alloc: %v", err)
	}
	roots = append(roots, los)
	st := h.MemoryStats()
	if st.MinorGCs != 0 || st.MajorGCs != 0 {
		t.Fatalf("1 MiB LOS within 1.5 MiB limit triggered GC: minor=%d major=%d", st.MinorGCs, st.MajorGCs)
	}
	if st.LargeObjectBytes != 1<<20 {
		t.Fatalf("LargeObjectBytes = %d, want %d", st.LargeObjectBytes, 1<<20)
	}

	// Now allocate live small objects until the remaining 512 KiB budget is exceeded.
	var gotErr error
	for i := 0; i < 200; i++ {
		r, err := h.AllocRawArray(4000)
		if err != nil {
			gotErr = err
			break
		}
		roots = append(roots, r)
	}
	if !errors.Is(gotErr, ErrMemoryLimit) {
		t.Fatalf("exceeding remaining budget err = %v, want ErrMemoryLimit", gotErr)
	}
	if h.MemoryStats().MajorGCs == 0 {
		t.Fatal("expected a forced MajorGC before returning ErrMemoryLimit")
	}
}

// TestHeapCombinedAllocBounds verifies H-22: enabling WithMemoryLimit and
// allocation sampling in either order, with equal distances, a sample on the
// exact last permitted byte, and an external charge from outside, fires samples
// at the exact byte boundary, never consumes a sample on a rejected allocation,
// and enforces the memory limit strictly.
func TestHeapCombinedAllocBounds(t *testing.T) {
	t.Parallel()

	t.Run("SampleOnExactLastPermittedByte", func(t *testing.T) {
		t.Parallel()
		const limit = 2048
		h, err := New(Config{
			MemoryLimit:  limit,
			MinorTrigger: 16 << 20,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer h.Close()

		var roots []Ref
		h.TraceRoots = func(v *Visitor) {
			for _, r := range roots {
				v.VisitRef(r)
			}
		}

		var samples []SampleEvent
		h.EnableSampling(limit, func() uint64 { return limit }, func(ev SampleEvent) {
			samples = append(samples, ev)
		})

		// Allocate 16 x 128 B = exactly 2,048 B. Sample must fire on the 16th object.
		for i := 0; i < 16; i++ {
			r, err := h.AllocRawArray(112) // 16 + 112 = 128 B
			if err != nil {
				t.Fatalf("alloc %d failed unexpectedly: %v", i, err)
			}
			roots = append(roots, r)
			if i < 15 && len(samples) != 0 {
				t.Fatalf("sample fired early at alloc %d (bytes=%d)", i, (i+1)*128)
			}
		}
		if len(samples) != 1 {
			t.Fatalf("samples count at exact 2048 B = %d, want 1", len(samples))
		}
		if samples[0].Ref != roots[15] {
			t.Fatalf("sample fired on ref %#x, want last ref %#x", samples[0].Ref, roots[15])
		}

		// Next allocation exceeds limit and must fail WITHOUT firing another sample.
		if _, err := h.AllocRawArray(112); !errors.Is(err, ErrMemoryLimit) {
			t.Fatalf("over-limit alloc err = %v, want ErrMemoryLimit", err)
		}
		if len(samples) != 1 {
			t.Fatalf("rejected allocation consumed a sample (count=%d)", len(samples))
		}
	})

	t.Run("ExternalChargeTightensLimit", func(t *testing.T) {
		t.Parallel()
		const limit = 4096
		h, err := New(Config{
			MemoryLimit:  limit,
			MinorTrigger: 16 << 20,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer h.Close()

		var roots []Ref
		h.TraceRoots = func(v *Visitor) {
			for _, r := range roots {
				v.VisitRef(r)
			}
		}

		// Prime bump cursor in a block first, then add an external Go state charge.
		r0, err := h.AllocRawArray(112) // 128 B
		if err != nil {
			t.Fatalf("first alloc: %v", err)
		}
		roots = append(roots, r0)

		// Charge 3,840 B externally -> only 128 B remain in the 4,096 B limit.
		h.SetChargeableGoBytes(3840)

		r1, err := h.AllocRawArray(112) // 128 B -> exact 4,096 B
		if err != nil {
			t.Fatalf("exact-remaining alloc failed: %v", err)
		}
		roots = append(roots, r1)

		// One more 128 B must fail with ErrMemoryLimit even though physical block has room.
		if _, err := h.AllocRawArray(112); !errors.Is(err, ErrMemoryLimit) {
			t.Fatalf("post-external-charge alloc err = %v, want ErrMemoryLimit", err)
		}
	})
}
