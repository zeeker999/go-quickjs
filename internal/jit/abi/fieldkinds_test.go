package abi

import (
	"reflect"
	"testing"
)

// TestHeapContextFields verifies the Stage 10C Context/InWords field-kind
// inventory invariant (docs/engine-heap-design.md, "Maps of native frames"):
// every non-blank field of Context and InWords has an explicit FieldKind entry,
// and no stale entries remain for removed fields.
func TestHeapContextFields(t *testing.T) {
	t.Parallel()
	check := func(name string, typ reflect.Type, kinds map[string]FieldKind) {
		seen := make(map[string]bool, typ.NumField())
		for i := 0; i < typ.NumField(); i++ {
			f := typ.Field(i)
			if f.Name == "_" {
				continue
			}
			seen[f.Name] = true
			if _, ok := kinds[f.Name]; !ok {
				t.Errorf("%s.%s has no FieldKind entry in %sFieldKinds", name, f.Name, name)
			}
		}
		for k := range kinds {
			if !seen[k] {
				t.Errorf("%sFieldKinds has stale entry %q not present on %s", name, k, name)
			}
		}
	}
	check("Context", reflect.TypeFor[Context](), ContextFieldKinds)
	check("InWords", reflect.TypeFor[InWords](), InWordsFieldKinds)
}

// TestFoldedGroupSizes verifies the folded Immix allocation grouping bounds
// (maxObjSize, maxBlockPayload, and sampling disable) used by the JIT and
// TestHeapFoldedBlockBound.
func TestFoldedGroupSizes(t *testing.T) {
	t.Parallel()
	const maxObj = 8192
	const maxBlock = 32640

	// Four 8,192-byte objects sum to 32,768 > 32,640 -> split into 3 + 1.
	g := FoldedGroupSizes([]uint32{8192, 8192, 8192, 8192}, maxObj, maxBlock, false)
	if len(g) != 2 || len(g[0]) != 3 || len(g[1]) != 1 {
		t.Fatalf("4x8192 groups = %v, want [[8192 8192 8192] [8192]]", g)
	}
	// Sampling disables folding: every object is its own group.
	gs := FoldedGroupSizes([]uint32{64, 64, 64}, maxObj, maxBlock, true)
	if len(gs) != 3 {
		t.Fatalf("sampling groups = %v, want 3 singletons", gs)
	}
	// Exact maxBlockPayload stays in one group; +8 bytes splits.
	ge := FoldedGroupSizes([]uint32{8160, 8160, 8160, 8160}, maxObj, maxBlock, false)
	if len(ge) != 1 || len(ge[0]) != 4 {
		t.Fatalf("exact maxBlockPayload groups = %v, want 1 group of 4", ge)
	}
	go8 := FoldedGroupSizes([]uint32{8160, 8160, 8160, 8160, 8}, maxObj, maxBlock, false)
	if len(go8) != 2 || len(go8[0]) != 4 || len(go8[1]) != 1 {
		t.Fatalf("maxBlockPayload+8 groups = %v, want 4+1", go8)
	}
}
