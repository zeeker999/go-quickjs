//go:build quickjs_jit && (darwin || linux) && (amd64 || arm64)

package vm

// A probe's sampler, not for main: with ZZ_SAMPLE_DIR set, the process
// writes there every 5 s a line of its memory and collector figures, and
// every minute a goroutine dump and the minute's CPU profile.

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"runtime/pprof"
	"syscall"
	"time"
)

func init() {
	dir := os.Getenv("ZZ_SAMPLE_DIR")
	if dir == "" {
		return
	}
	os.MkdirAll(dir, 0o755)
	start := time.Now()
	go zzSampleLines(filepath.Join(dir, "samples.log"), start)
	go zzSampleMinutes(dir)
}

func zzSampleLines(path string, start time.Time) {
	names := []string{
		"/gc/heap/live:bytes",
		"/memory/classes/heap/objects:bytes",
		"/memory/classes/total:bytes",
		"/gc/gomemlimit:bytes",
		"/gc/cycles/total:gc-cycles",
		"/cpu/classes/gc/total:cpu-seconds",
		"/cpu/classes/total:cpu-seconds",
		"/cpu/classes/user:cpu-seconds",
		"/sched/goroutines:goroutines",
	}
	s := make([]metrics.Sample, len(names))
	for i, n := range names {
		s[i].Name = n
	}
	val := func(x metrics.Sample) float64 {
		switch x.Value.Kind() {
		case metrics.KindUint64:
			return float64(x.Value.Uint64())
		case metrics.KindFloat64:
			return x.Value.Float64()
		}
		return -1
	}
	var lastGC, lastTotal float64
	for {
		metrics.Read(s)
		var ru syscall.Rusage
		syscall.Getrusage(syscall.RUSAGE_SELF, &ru)
		gc, total := val(s[5]), val(s[6])
		share := 0.0
		if d := total - lastTotal; d > 0 {
			share = (gc - lastGC) / d
		}
		lastGC, lastTotal = gc, total
		line := fmt.Sprintf("%s t=%.0fs live=%dMB heapobj=%dMB gomem=%dMB limit=%dMB numgc=%.0f gcshare5s=%.3f gccpu=%.1fs cpu=%.1fs user=%.1fs goroutines=%.0f majflt=%d minflt=%d maxrss=%d nvcsw=%d nivcsw=%d\n",
			time.Now().Format("15:04:05"), time.Since(start).Seconds(),
			int64(val(s[0]))>>20, int64(val(s[1]))>>20, int64(val(s[2]))>>20, debug.SetMemoryLimit(-1)>>20,
			val(s[4]), share, gc, total, val(s[7]), val(s[8]),
			ru.Majflt, ru.Minflt, ru.Maxrss, ru.Nvcsw, ru.Nivcsw)
		if f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
			f.WriteString(line)
			f.Close()
		}
		time.Sleep(5 * time.Second)
	}
}

func zzSampleMinutes(dir string) {
	for i := 0; ; i++ {
		if f, err := os.Create(filepath.Join(dir, fmt.Sprintf("goroutines-%03d.txt", i))); err == nil {
			fmt.Fprintf(f, "goroutines %d\n", runtime.NumGoroutine())
			pprof.Lookup("goroutine").WriteTo(f, 1)
			f.Close()
		}
		f, err := os.Create(filepath.Join(dir, fmt.Sprintf("cpu-%03d.prof", i)))
		if err != nil {
			time.Sleep(time.Minute)
			continue
		}
		if pprof.StartCPUProfile(f) != nil {
			f.Close()
			time.Sleep(time.Minute)
			continue
		}
		time.Sleep(time.Minute)
		pprof.StopCPUProfile()
		f.Close()
	}
}
