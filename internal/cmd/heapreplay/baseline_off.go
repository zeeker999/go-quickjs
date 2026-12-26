//go:build !quickjs_heapbaseline

package main

import "errors"

// BaselineBench holds main's measured First Gate baseline for one benchmark.
type BaselineBench struct {
	Name                  string  `json:"name"`
	Runs                  int     `json:"runs"`
	TotalMs               float64 `json:"total_ms"`
	MsPerRun              float64 `json:"ms_per_run"`
	MemWorkFrac           float64 `json:"mem_work_frac"`
	MemWorkMsPerRun       float64 `json:"mem_work_ms_per_run"`
	PeakHeapInuse         uint64  `json:"peak_heap_inuse"`
	PostGCHeapInuse       uint64  `json:"post_gc_heap_inuse"`
	MainRecordedLiveBytes uint64  `json:"main_recorded_live_bytes"`
	NonRecordedGoBytes    uint64  `json:"non_recorded_go_bytes"`
	AdjustedPeakHeapInuse uint64  `json:"adjusted_peak_heap_inuse"`
	AllocsPerRun          uint64  `json:"allocs_per_run"`
	AllocBytesPerRun      uint64  `json:"alloc_bytes_per_run"`
}

func runBaselineMode(benches []benchSpec, v8Dir, awfyDir, outFile string) error {
	return errors.New("baseline mode requires building with -tags \"quickjs_jit quickjs_heapbaseline\"")
}
