//go:build quickjs_heaprecord

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	quickjs "github.com/go-quickjs/go-quickjs"
	"github.com/go-quickjs/go-quickjs/internal/heap/replay"
	"github.com/go-quickjs/go-quickjs/internal/hostaccess"
	"github.com/go-quickjs/go-quickjs/internal/vm"
)

func runRecordMode(benches []benchSpec, v8Dir, awfyDir, outDir string, v8Runs, splayRuns, havlakRuns int, interval uint64) error {
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return err
	}
	for _, b := range benches {
		runs := v8Runs
		if b.Name == "Splay" {
			runs = splayRuns
		} else if b.Suite == "awfy" {
			runs = havlakRuns
		}
		setupSrc, runSrc, _, err := loadSetupAndRun(b, v8Dir, awfyDir, runs)
		if err != nil {
			return err
		}
		rt := quickjs.New()
		if _, err := rt.Eval(setupSrc); err != nil {
			rt.Close()
			return fmt.Errorf("%s setup: %w", b.Name, err)
		}

		vmRT := hostaccess.VM(rt)
		t0 := time.Now()
		rec := vm.StartHeapRecord(vmRT, b.Name, interval)
		if _, err := rt.Eval(runSrc); err != nil {
			rec.Finish()
			rt.Close()
			return fmt.Errorf("%s run: %w", b.Name, err)
		}
		liveCount, missedEnd := rec.SnapshotLive()
		missedTotal := rec.MissedEdges()
		tr := rec.Finish()
		rt.Close()
		fmt.Printf("%-12s recorded: runs=%d events=%d maxID=%d roots=%d liveEnd=%d missedEdges=%d (end=%d) (%.1fs) — verifying...\n",
			b.Name, runs, len(tr.Events), tr.MaxID, len(tr.RootPool),
			liveCount, missedTotal, missedEnd, time.Since(t0).Seconds())

		// Cross-check the recorded trace immediately with VerifyIntervals!
		vRep, err := replay.Replay(tr, replay.Config{
			MinorTrigger:          4 << 20,
			LineSize:              128,
			VerifyMinor:           true,
			VerifyHeap:            true,
			VerifyIntervals:       true,
			MaxIntervalDriftRatio: 0.01,
		})
		if err != nil {
			return fmt.Errorf("%s interval verification failed: %w", b.Name, err)
		}

		outPath := filepath.Join(outDir, b.Name+".qjsheap")
		f, err := os.Create(outPath)
		if err != nil {
			return err
		}
		if err := replay.WriteTrace(f, tr); err != nil {
			f.Close()
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
		fi, _ := os.Stat(outPath)
		fmt.Printf("%-12s runs=%d events=%d maxID=%d roots=%d liveEnd=%d missedEdges=%d (end=%d) checks=%d file=%.1f MB (%.1fs)\n",
			b.Name, runs, len(tr.Events), tr.MaxID, len(tr.RootPool),
			liveCount, missedTotal, missedEnd, len(vRep.Intervals),
			float64(fi.Size())/(1<<20), time.Since(t0).Seconds())
	}
	return nil
}
