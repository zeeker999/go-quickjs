package main

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime/pprof"
	"sort"

	"github.com/go-quickjs/go-quickjs/internal/heap/replay"
)

func runReplayMode(benches []benchSpec, outDir, baselineFile string, v8Runs, splayRuns, havlakRuns int, verify bool, cpuProf string, iters int) error {
	if cpuProf != "" {
		pf, err := os.Create(cpuProf)
		if err != nil {
			return err
		}
		if err := pprof.StartCPUProfile(pf); err != nil {
			pf.Close()
			return err
		}
		defer func() {
			pprof.StopCPUProfile()
			pf.Close()
		}()
	}
	if iters < 1 {
		iters = 1
	}
	baselines := make(map[string]BaselineBench)
	if baselineFile != "" {
		data, err := os.ReadFile(baselineFile)
		if err != nil {
			return fmt.Errorf("read baseline: %w", err)
		}
		var list []BaselineBench
		if err := json.Unmarshal(data, &list); err != nil {
			return fmt.Errorf("parse baseline: %w", err)
		}
		for _, b := range list {
			baselines[b.Name] = b
		}
	}

	memcpyBps := replay.MeasureMemcpyBytesPerSec()
	fmt.Printf("Host memcpy bandwidth: %.2f GB/s\n\n", memcpyBps/1e9)

	triggers := []uint64{1 << 20, 4 << 20, 16 << 20}

	// Track First Gate 4 MiB summary across all four benchmarks.
	type gateRow struct {
		name            string
		rawSpeedRatio   float64 // main / projected using raw replay time
		netSpeedRatio   float64 // main / projected using net memory work (replay - harness null loop)
		occOverLive     float64
		peakCommitRatio float64
		maxMinorPauseMs float64
		hasBaseline     bool
	}
	var gateRows []gateRow

	for _, b := range benches {
		tracePath := filepath.Join(outDir, b.Name+".qjsheap")
		f, err := os.Open(tracePath)
		if err != nil {
			return fmt.Errorf("open trace %s: %w", tracePath, err)
		}
		tr, err := replay.ReadTrace(f)
		f.Close()
		if err != nil {
			return fmt.Errorf("read trace %s: %w", tracePath, err)
		}

		runs := v8Runs
		if b.Name == "Splay" {
			runs = splayRuns
		} else if b.Suite == "awfy" {
			runs = havlakRuns
		}
		base, hasBase := baselines[b.Name]

		// Measure pure harness dispatch loop overhead (median of 3) to report
		// both raw replay time and net internal/heap memory work.
		nullTimes := make([]uint64, 3)
		for iter := 0; iter < 3; iter++ {
			nullTimes[iter] = replay.MeasureNullLoopNs(tr)
		}
		sort.Slice(nullTimes, func(i, j int) bool { return nullTimes[i] < nullTimes[j] })
		nullMs := float64(nullTimes[1]) / 1e6

		fmt.Printf("=== %s (events=%d, recorded runs=%d, harnessNull=%.2fms) ===\n", b.Name, len(tr.Events), runs, nullMs)
		fmt.Printf("%-14s %9s %8s %8s %6s %6s %9s %9s %9s %9s %9s\n",
			"Config", "ReplayMs", "NetMemMs", "Net/run", "MinGC", "MajGC", "MaxMinMs", "Occ/Live", "PeakMiB", "RawGain", "NetGain")

		for _, trig := range triggers {
			// Run `iters` times and take median elapsed time to reduce jitter.
			var bestRep *replay.Report
			times := make([]uint64, 0, iters)
			for iter := 0; iter < iters; iter++ {
				rep, err := replay.Replay(tr, replay.Config{
					MinorTrigger:    trig,
					LineSize:        128,
					VerifyMinor:     verify,
					VerifyHeap:      verify,
					VerifyIntervals: verify,
				})
				if err != nil {
					return fmt.Errorf("%s replay (trig=%d): %w", b.Name, trig, err)
				}
				times = append(times, rep.ElapsedNs)
				if bestRep == nil || rep.ElapsedNs < bestRep.ElapsedNs {
					bestRep = rep
				}
			}
			sort.Slice(times, func(i, j int) bool { return times[i] < times[j] })
			medNs := times[len(times)/2]
			bestRep.ElapsedNs = medNs

			replayMs := float64(medNs) / 1e6
			netMs := replayMs - nullMs
			if netMs < 0 {
				netMs = 0
			}
			rawPerRun := replayMs / float64(runs)
			netPerRun := netMs / float64(runs)
			maxMinMs := float64(bestRep.Stats.MaxMinorPauseNs) / 1e6
			peakMiB := float64(bestRep.PeakCommittedBytes) / (1 << 20)
			occRatio := bestRep.MaxOccupiedOverLiveAfterMajor

			rawGainStr, netGainStr := "n/a", "n/a"
			var rawRatio, netRatio, commitRatio float64
			if hasBase && base.MsPerRun > 0 {
				projRaw := base.MsPerRun - base.MemWorkMsPerRun + rawPerRun
				if projRaw > 0 {
					rawRatio = base.MsPerRun / projRaw
					rawGainStr = fmt.Sprintf("%+6.1f%%", (rawRatio-1)*100)
				}
				projNet := base.MsPerRun - base.MemWorkMsPerRun + netPerRun
				if projNet > 0 {
					netRatio = base.MsPerRun / projNet
					netGainStr = fmt.Sprintf("%+6.1f%%", (netRatio-1)*100)
				}
				if base.AdjustedPeakHeapInuse > 0 {
					commitRatio = float64(bestRep.PeakCommittedBytes) / float64(base.AdjustedPeakHeapInuse)
				}
			}

			label := fmt.Sprintf("128B/%dMiB", trig>>20)
			fmt.Printf("%-14s %9.2f %8.2f %8.2f %6d %6d %9.3f %9.3f %9.2f %9s %9s\n",
				label, replayMs, netMs, netPerRun, bestRep.Stats.MinorGCs, bestRep.Stats.MajorGCs,
				maxMinMs, occRatio, peakMiB, rawGainStr, netGainStr)

			if trig == 4<<20 {
				gateRows = append(gateRows, gateRow{
					name:            b.Name,
					rawSpeedRatio:   rawRatio,
					netSpeedRatio:   netRatio,
					occOverLive:     occRatio,
					peakCommitRatio: commitRatio,
					maxMinorPauseMs: maxMinMs,
					hasBaseline:     hasBase,
				})
			}
		}

		// Secondary comparisons at 4 MiB: 256B lines, Immix-paper marking, and CopyingNursery bound.
		for _, alt := range []struct {
			label string
			cfg   replay.Config
		}{
			{"256B/4MiB", replay.Config{MinorTrigger: 4 << 20, LineSize: 256}},
			{"128B/Paper", replay.Config{MinorTrigger: 4 << 20, LineSize: 128, PaperMarking: true}},
			{"CopyNursery", replay.Config{MinorTrigger: 4 << 20, LineSize: 128, CopyingNurseryEmulation: true}},
		} {
			rep, err := replay.Replay(tr, alt.cfg)
			if err != nil {
				return fmt.Errorf("%s replay (%s): %w", b.Name, alt.label, err)
			}
			replayMs := float64(rep.ElapsedNs) / 1e6
			netMs := replayMs - nullMs
			if netMs < 0 {
				netMs = 0
			}
			extra := ""
			if alt.cfg.CopyingNurseryEmulation {
				copyMs := float64((float64(rep.Stats.MinorSurvivorBytes) / memcpyBps) * 1e3)
				totalMs := netMs + copyMs
				extra = fmt.Sprintf(" (+%.2fms copy of %.1fMiB survivors = %.2fms net)",
					copyMs, float64(rep.Stats.MinorSurvivorBytes)/(1<<20), totalMs)
			}
			fmt.Printf("%-14s %9.2f %8.2f %8.2f %6d %6d %9.3f %9.3f %9.2f%s\n",
				alt.label, replayMs, netMs, netMs/float64(runs), rep.Stats.MinorGCs, rep.Stats.MajorGCs,
				float64(rep.Stats.MaxMinorPauseNs)/1e6, rep.MaxOccupiedOverLiveAfterMajor,
				float64(rep.PeakCommittedBytes)/(1<<20), extra)
		}
		fmt.Println()
	}

	// Print First Gate Summary Table at 4 MiB minor trigger.
	if len(gateRows) > 0 {
		fmt.Println("==========================================================================")
		fmt.Println("FIRST GATE SUMMARY (4 MiB minor trigger, 128 B lines, exact line marking)")
		fmt.Println("==========================================================================")
		var logRaw, logNet float64
		var speedCount int
		var maxOcc, maxCommitRatio, maxPause float64
		for _, r := range gateRows {
			if r.hasBaseline && r.rawSpeedRatio > 0 && r.netSpeedRatio > 0 {
				logRaw += math.Log(r.rawSpeedRatio)
				logNet += math.Log(r.netSpeedRatio)
				speedCount++
			}
			if r.occOverLive > maxOcc {
				maxOcc = r.occOverLive
			}
			if r.peakCommitRatio > maxCommitRatio {
				maxCommitRatio = r.peakCommitRatio
			}
			if r.maxMinorPauseMs > maxPause {
				maxPause = r.maxMinorPauseMs
			}
			fmt.Printf("  %-12s  rawGain=%+6.1f%%  netGain=%+6.1f%%  occ/live=%.3f  peakCommit/adjMain=%.2fx  maxMinorPause=%.3f ms\n",
				r.name, (r.rawSpeedRatio-1)*100, (r.netSpeedRatio-1)*100, r.occOverLive, r.peakCommitRatio, r.maxMinorPauseMs)
		}
		if speedCount > 0 {
			geoRaw := math.Exp(logRaw / float64(speedCount))
			geoNet := math.Exp(logNet / float64(speedCount))
			fmt.Printf("\nGeomean projected speed (raw replay):   %+.1f%%   [Go on: >= +30%% | Stop: < +15%%]\n", (geoRaw-1)*100)
			fmt.Printf("Geomean projected speed (net mem work): %+.1f%%   [Go on: >= +30%% | Stop: < +15%%]\n", (geoNet-1)*100)
		}
		fmt.Printf("Worst occupied/live after major GC:     %.3f    [Go on: <= 1.25 | Stop: > 1.50]\n", maxOcc)
		if maxCommitRatio > 0 {
			fmt.Printf("Worst peak committed / adj main inuse:  %.2fx    [Go on: <= 1.00x | Stop: > 1.25x]\n", maxCommitRatio)
		}
		fmt.Printf("Longest minor pause:                    %.3f ms [Go on: <= 2.0 ms | Stop: > 10.0 ms]\n", maxPause)
	}
	return nil
}

func median3(a, b, c uint64) uint64 {
	if a > b {
		a, b = b, a
	}
	if b > c {
		b = c
	}
	if a > b {
		return a
	}
	return b
}
