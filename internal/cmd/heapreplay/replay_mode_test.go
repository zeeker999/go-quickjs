package main

import "testing"

// TestFirstGateBenchLookup verifies that all four First Gate benchmarks
// (Splay, EarleyBoyer, RayTrace, Havlak) are registered with their expected
// suite and lookup is case-insensitive.
func TestFirstGateBenchLookup(t *testing.T) {
	t.Parallel()

	cases := []struct {
		query     string
		wantName  string
		wantSuite string
	}{
		{"splay", "Splay", "v8"},
		{"EarleyBoyer", "EarleyBoyer", "v8"},
		{"RAYTRACE", "RayTrace", "v8"},
		{"havlak", "Havlak", "awfy"},
	}
	for _, tc := range cases {
		b, ok := findBench(tc.query)
		if !ok || b.Name != tc.wantName || b.Suite != tc.wantSuite {
			t.Fatalf("findBench(%q) = (%+v, %v), want (%s, %s, true)", tc.query, b, ok, tc.wantName, tc.wantSuite)
		}
	}
	if _, ok := findBench("nonexistent"); ok {
		t.Fatal("findBench accepted nonexistent benchmark")
	}
}

// TestMedian3 verifies that median3 returns the exact middle value across all
// six permutations of three distinct inputs and equal inputs.
func TestMedian3(t *testing.T) {
	t.Parallel()

	perms := [][3]uint64{
		{1, 2, 3}, {1, 3, 2}, {2, 1, 3},
		{2, 3, 1}, {3, 1, 2}, {3, 2, 1},
	}
	for _, p := range perms {
		if got := median3(p[0], p[1], p[2]); got != 2 {
			t.Fatalf("median3(%v) = %d, want 2", p, got)
		}
	}
	if got := median3(5, 5, 5); got != 5 {
		t.Fatalf("median3(5,5,5) = %d, want 5", got)
	}
}
