// Command heapreplay records benchmark memory traces from main, measures
// main's GOMAXPROCS=1 baseline (CPU profile memory work + adjusted peak
// HeapInuse), and replays traces against Stage 10A (internal/heap) to evaluate
// the First Gate in docs/engine-heap-design.md.
//
// Modes:
//
//	go run -tags quickjs_heaprecord ./internal/cmd/heapreplay -mode record -v8dir /tmp/v8-v7 -awfydir /tmp/awfy -outdir /tmp/heaptraces
//	GOMAXPROCS=1 go run -tags "quickjs_jit quickjs_heapbaseline" ./internal/cmd/heapreplay -mode baseline -v8dir /tmp/v8-v7 -awfydir /tmp/awfy -out /tmp/heaptraces/baseline.json
//	GOMAXPROCS=1 go run ./internal/cmd/heapreplay -mode replay -outdir /tmp/heaptraces -baseline /tmp/heaptraces/baseline.json
package main

import (
	"flag"
	"fmt"
	"os"
	"strings"
)

func main() {
	mode := flag.String("mode", "replay", "record, baseline, or replay")
	v8Dir := flag.String("v8dir", "/tmp/v8-v7", "directory containing V8 v7 benchmark JS files")
	awfyDir := flag.String("awfydir", "/tmp/awfy", "directory containing AWFY JavaScript files")
	outDir := flag.String("outdir", "/tmp/heaptraces", "directory for recorded .qjsheap trace files")
	outFile := flag.String("out", "", "output JSON file for baseline mode")
	baselineFile := flag.String("baseline", "", "baseline JSON file for First Gate comparison in replay mode")
	suite := flag.String("suite", "Splay,EarleyBoyer,RayTrace,Havlak", "comma-separated subset of benchmarks")
	v8Runs := flag.Int("v8runs", 5, "recorded runs per V8 benchmark (EarleyBoyer, RayTrace)")
	splayRuns := flag.Int("splayruns", 40, "recorded steady-state runs for Splay after Setup")
	havlakRuns := flag.Int("havlakruns", 1, "recorded runs for Havlak (inner=1500)")
	interval := flag.Uint64("interval", 100000, "allocations between live-object interval checks during recording")
	verify := flag.Bool("verify", false, "run VerifyIntervals and VerifyMinor/VerifyHeap during replay")
	cpuProf := flag.String("cpuprofile", "", "write CPU profile during replay mode")
	replayIters := flag.Int("iters", 3, "timed replay iterations per configuration (takes median)")
	flag.Parse()

	var benches []benchSpec
	for _, name := range strings.Split(*suite, ",") {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		b, ok := findBench(name)
		if !ok {
			fmt.Fprintf(os.Stderr, "unknown benchmark %q\n", name)
			os.Exit(2)
		}
		benches = append(benches, b)
	}

	var err error
	switch *mode {
	case "record":
		err = runRecordMode(benches, *v8Dir, *awfyDir, *outDir, *v8Runs, *splayRuns, *havlakRuns, *interval)
	case "baseline":
		err = runBaselineMode(benches, *v8Dir, *awfyDir, *outFile)
	case "replay":
		err = runReplayMode(benches, *outDir, *baselineFile, *v8Runs, *splayRuns, *havlakRuns, *verify, *cpuProf, *replayIters)
	default:
		err = fmt.Errorf("unknown mode %q (want record, baseline, or replay)", *mode)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "heapreplay %s: %v\n", *mode, err)
		os.Exit(1)
	}
}
