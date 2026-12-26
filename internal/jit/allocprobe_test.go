package jit

import (
	"testing"
	"unsafe"
)

// allocsOrdinary reports whether the build allocates as an ordinary one
// does, which TestWorkspaceCompileAllocations pins. -d=checkptr=2 moves to
// the heap every variable whose address becomes an unsafe.Pointer, so that
// its checks can find the variable's bounds, and ssa and mir make such
// pointers: the count, there, is the instrumentation's, not the compile's.
// escapeProbe allocates nothing but there.
var allocsOrdinary = testing.AllocsPerRun(10, escapeProbe) == 0

var escapeProbeSink uint64

//go:noinline
func escapeProbe() {
	var x [2]uint64
	escapeProbeSink = *(*uint64)(unsafe.Pointer(&x))
}
