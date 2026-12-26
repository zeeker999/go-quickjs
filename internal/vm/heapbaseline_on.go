//go:build quickjs_heapbaseline

package vm

import (
	"runtime"
	"unsafe"
)

// BaselineMemSnapshot captures main's post-GC HeapInuse and recorded-object
// live bytes without any recorder instrumentation linked into the binary.
type BaselineMemSnapshot struct {
	PostGCHeapInuse       uint64
	MainRecordedLiveBytes uint64
	NonRecordedGoBytes    uint64
}

// MeasureBaselineMem forces a full Go GC and runs main's memoryMeter walk to
// separate non-recorded Go state (AST, bytecode, shapes, JIT code) from the
// live JS objects that the 10A heap replay models (docs/engine-heap-design.md,
// "The first gate").
func (r *Runtime) MeasureBaselineMem() BaselineMemSnapshot {
	runtime.GC()
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)

	m := &memoryMeter{seen: map[unsafe.Pointer]struct{}{}}
	live := m.walk(r)
	if live < 0 {
		live = 0
	}
	var nonRec uint64
	if ms.HeapInuse > uint64(live) {
		nonRec = ms.HeapInuse - uint64(live)
	}
	return BaselineMemSnapshot{
		PostGCHeapInuse:       ms.HeapInuse,
		MainRecordedLiveBytes: uint64(live),
		NonRecordedGoBytes:    nonRec,
	}
}
