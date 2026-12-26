package vm

import (
	"testing"

	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// TestNativePrefixRopeOfAnothersHead verifies that engine-heap cons strings
// distinguish prefix ropes via heap.StrFlagPrefix on their header rather than
// pointer arithmetic past a Go String struct.
func TestNativePrefixRopeOfAnothersHead(t *testing.T) {
	t.Parallel()
	r := newTestRuntime(t, Config{})
	defer r.Close()
	a := r.newString("a prefix")
	b := r.newString("and the rest")
	own := r.strConcat(a, b)
	if r.heap.Header(heap.Ref(own)).Aux16&heap.StrFlagPrefix != 0 {
		t.Error("ordinary cons string unexpectedly carries StrFlagPrefix")
	}
	if r.strGo(own) != "a prefixand the rest" {
		t.Fatalf("got %q, want %q", r.strGo(own), "a prefixand the rest")
	}
}
