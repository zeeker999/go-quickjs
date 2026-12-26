//go:build quickjs_heapbaseline

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"strconv"
	"strings"
	"time"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/hostaccess"
)

// BaselineBench holds main's measured First Gate baseline for one benchmark
// at GOMAXPROCS=1 with the JIT enabled and no recorder overhead.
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
	results := make([]BaselineBench, 0, len(benches))
	tmpDir, err := os.MkdirTemp("", "heapbaseline-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	for _, b := range benches {
		// Choose run counts long enough (~2-4s) for accurate 100 Hz CPU profiles.
		runs := 40
		switch b.Name {
		case "Splay":
			runs = 2000
		case "EarleyBoyer":
			runs = 120
		case "RayTrace":
			runs = 600
		case "Havlak":
			runs = 4
		}
		setupSrc, runSrc, _, err := loadSetupAndRun(b, v8Dir, awfyDir, runs)
		if err != nil {
			return err
		}

		// Warm up JIT in a fresh runtime first, then run profiled steady-state loop.
		rt := quickjs.New(quickjs.WithJIT())
		if _, err := rt.Eval(setupSrc); err != nil {
			rt.Close()
			return fmt.Errorf("%s setup: %w", b.Name, err)
		}
		// Warmup iterations so JIT compilation is excluded from steady-state run.
		_, warmSrc, _, _ := loadSetupAndRun(b, v8Dir, awfyDir, 1)
		if _, err := rt.Eval(warmSrc); err != nil {
			rt.Close()
			return fmt.Errorf("%s warmup: %w", b.Name, err)
		}

		runtime.GC()
		runtime.GC()
		var msBefore runtime.MemStats
		runtime.ReadMemStats(&msBefore)

		profPath := filepath.Join(tmpDir, b.Name+".cpu.prof")
		pf, err := os.Create(profPath)
		if err != nil {
			rt.Close()
			return err
		}
		if err := pprof.StartCPUProfile(pf); err != nil {
			pf.Close()
			rt.Close()
			return err
		}

		// Track peak HeapInuse in a tiny sampler while running single-threaded benchmark.
		peakInuse := msBefore.HeapInuse
		done := make(chan struct{})
		go func() {
			ticker := time.NewTicker(5 * time.Millisecond)
			defer ticker.Stop()
			var m runtime.MemStats
			for {
				select {
				case <-done:
					return
				case <-ticker.C:
					runtime.ReadMemStats(&m)
					if m.HeapInuse > peakInuse {
						peakInuse = m.HeapInuse
					}
				}
			}
		}()

		start := time.Now()
		_, runErr := rt.Eval(runSrc)
		elapsed := time.Since(start)

		close(done)
		pprof.StopCPUProfile()
		pf.Close()
		if runErr != nil {
			rt.Close()
			return fmt.Errorf("%s run: %w", b.Name, runErr)
		}

		var msAfter runtime.MemStats
		runtime.ReadMemStats(&msAfter)
		if msAfter.HeapInuse > peakInuse {
			peakInuse = msAfter.HeapInuse
		}

		// Measure post-GC HeapInuse minus main's live recorded objects.
		snap := hostaccess.VM(rt).MeasureBaselineMem()
		rt.Close()

		memFrac, err := parseMemWorkFraction(profPath)
		if err != nil {
			return fmt.Errorf("%s parse pprof: %w", b.Name, err)
		}

		totalMs := float64(elapsed.Nanoseconds()) / 1e6
		msPerRun := totalMs / float64(runs)
		var adjPeak uint64
		if peakInuse > snap.NonRecordedGoBytes {
			adjPeak = peakInuse - snap.NonRecordedGoBytes
		}
		res := BaselineBench{
			Name:                  b.Name,
			Runs:                  runs,
			TotalMs:               totalMs,
			MsPerRun:              msPerRun,
			MemWorkFrac:           memFrac,
			MemWorkMsPerRun:       msPerRun * memFrac,
			PeakHeapInuse:         peakInuse,
			PostGCHeapInuse:       snap.PostGCHeapInuse,
			MainRecordedLiveBytes: snap.MainRecordedLiveBytes,
			NonRecordedGoBytes:    snap.NonRecordedGoBytes,
			AdjustedPeakHeapInuse: adjPeak,
			AllocsPerRun:          (msAfter.Mallocs - msBefore.Mallocs) / uint64(runs),
			AllocBytesPerRun:      (msAfter.TotalAlloc - msBefore.TotalAlloc) / uint64(runs),
		}
		results = append(results, res)
		fmt.Printf("%-12s runs=%3d  %7.2f ms/run  memWork=%5.1f%% (%6.2f ms/run)  peakInuse=%5.1f MiB  nonRec=%4.1f MiB  adjPeak=%5.1f MiB  allocs/run=%d\n",
			res.Name, res.Runs, res.MsPerRun, res.MemWorkFrac*100, res.MemWorkMsPerRun,
			float64(res.PeakHeapInuse)/(1<<20), float64(res.NonRecordedGoBytes)/(1<<20),
			float64(res.AdjustedPeakHeapInuse)/(1<<20), res.AllocsPerRun)
	}

	if outFile != "" {
		if err := os.MkdirAll(filepath.Dir(outFile), 0o755); err != nil {
			return err
		}
		data, err := json.MarshalIndent(results, "", "  ")
		if err != nil {
			return err
		}
		if err := os.WriteFile(outFile, data, 0o644); err != nil {
			return err
		}
		fmt.Printf("wrote baseline to %s\n", outFile)
	}
	return nil
}

// parseMemWorkFraction inspects a Go CPU profile using `go tool pprof -top`
// and sums the flat% of Go runtime allocation, write-barrier, and GC symbols.
func parseMemWorkFraction(profPath string) (float64, error) {
	cmd := exec.Command("go", "tool", "pprof", "-top", "-nodecount=0", profPath)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return 0, fmt.Errorf("go tool pprof: %w\n%s", err, string(out))
	}
	var frac float64
	for _, line := range strings.Split(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 6 {
			continue
		}
		if !strings.HasSuffix(fields[1], "%") {
			continue
		}
		sym := fields[len(fields)-1]
		if sym == "(inline)" && len(fields) >= 7 {
			sym = fields[len(fields)-2]
		}
		if isGoMemWorkSymbol(sym) {
			pctStr := strings.TrimSuffix(fields[1], "%")
			if pct, err := strconv.ParseFloat(pctStr, 64); err == nil {
				frac += pct / 100.0
			}
		}
	}
	return frac, nil
}

// isGoMemWorkSymbol classifies flat CPU samples belonging to Go heap
// allocation, write barriers, and garbage collection (including Go 1.27's
// Green Tea span scanner).
func isGoMemWorkSymbol(sym string) bool {
	prefixes := []string{
		"internal/runtime/gc/",
		"runtime.malloc",
		"runtime.newobject",
		"runtime.makeslice",
		"runtime.growslice",
		"runtime.rawstring",
		"runtime.slicebytetostring",
		"runtime.stringtoslicebyte",
		"runtime.concatstring",
		"runtime.gc",
		"runtime.wbBuf",
		"runtime.(*wbBuf).",
		"runtime.bulkBarrier",
		"runtime.scan",
		"runtime.tryDeferToSpanScan",
		"runtime.spanClass",
		"runtime.spanOf",
		"runtime.typePointers",
		"runtime.heapArena",
		"runtime.heapBits",
		"runtime.heapSetType",
		"runtime.greyobject",
		"runtime.shade",
		"runtime.markroot",
		"runtime.findObject",
		"runtime.mcache",
		"runtime.(*mcache).",
		"runtime.mcentral",
		"runtime.(*mcentral).",
		"runtime.mheap",
		"runtime.(*mheap).",
		"runtime.mspan",
		"runtime.(*mspan).",
		"runtime.sweep",
		"runtime.(*sweep",
		"runtime.(*gcWork).",
		"runtime.(*pageAlloc).",
		"runtime.deductAssist",
		"runtime.deductSweep",
		"runtime.memclr",
		"runtime.nextFreeFast",
		"runtime.alignDown",
		"runtime.alignUp",
		"runtime.sysAlloc",
		"runtime.sysMap",
		"runtime.sysUnused",
		"runtime.sysUsed",
	}
	for _, p := range prefixes {
		if strings.HasPrefix(sym, p) {
			return true
		}
	}
	return false
}
