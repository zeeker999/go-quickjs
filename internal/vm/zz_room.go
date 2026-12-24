//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"fmt"
	"os"
	"runtime"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"
)

var zzBallast [][]byte

var zzG struct{ compiles, scans, victims, walked, reclaimed, uncounted, uncountedBytes, ns, looks atomic.Int64 }

var zzRoomWalked, zzRoomAll, zzRoomUncounted, zzRoomReclaimed uint64

func init() {
	if mb := os.Getenv("ZZ_BALLAST"); mb != "" {
		var n int
		fmt.Sscan(mb, &n)
		for i := 0; i < n; i++ {
			b := make([]byte, 1<<20)
			b[0] = 1
			zzBallast = append(zzBallast, b)
		}
	}
	if g := os.Getenv("ZZ_ROOMG"); g != "" {
		go func() {
			for {
				time.Sleep(20 * time.Millisecond)
				var ms runtime.MemStats
				runtime.ReadMemStats(&ms)
				os.WriteFile(g, []byte(fmt.Sprintf("compiles %d scans %d walked %d victims %d reclaimed %d uncounted-most %d (%d bytes) looks %d makeRoom %v numgc %d\n", zzG.compiles.Load(), zzG.scans.Load(), zzG.walked.Load(), zzG.victims.Load(), zzG.reclaimed.Load(), zzG.uncounted.Load(), zzG.uncountedBytes.Load(), zzG.looks.Load(), time.Duration(zzG.ns.Load()), ms.NumGC)), 0o644)
			}
		}()
	}
	p := os.Getenv("ZZ_ROOMLOG")
	if p == "" {
		return
	}
	zzRoomClose = func(r *Runtime) {
		s := r.jit
		if s == nil {
			return
		}
		f, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			return
		}
		var ms runtime.MemStats
		runtime.ReadMemStats(&ms)
		pp := zzRoomTake(s)
		fmt.Fprintf(f, "MEM limit %d numgc %d heap %d MB sys %d MB\n", debug.SetMemoryLimit(-1), ms.NumGC, ms.HeapAlloc>>20, ms.Sys>>20)
		fmt.Fprintf(f, "PER compiled %d looks %d scans %d walked %d refusedRoom %d makeRoom %v cache %d learned %d\n", s.compiled, pp.looks, pp.scans, pp.walked, s.refusedRoom, pp.ns, len(s.regCache), len(s.regLearned))
		fmt.Fprintf(f, "ROOM all %d uncounted %d reclaimed %d compiled %d scans %d victims %d refusedRoom %d evicted %d budget %d held %d cache %d lowered %d learned %d numgc %d heap %d MB\n", zzRoomAll, zzRoomUncounted, zzRoomReclaimed, s.compiled, s.scans, zzRoomWalked, s.refusedRoom, s.evicted, s.budget, s.held(), len(s.regCache), len(s.regLowered), len(s.regLearned), ms.NumGC, ms.HeapAlloc>>20)
		zzRoomWalked, zzRoomAll, zzRoomUncounted, zzRoomReclaimed = 0, 0, 0, 0
		f.Close()
	}
}

type zzPer struct {
	looks, scans, walked int64
	ns                   time.Duration
}

var zzPerMu sync.Mutex
var zzPerMap = map[*jitState]*zzPer{}

func zzPerOf(s *jitState) *zzPer {
	p := zzPerMap[s]
	if p == nil {
		p = &zzPer{}
		zzPerMap[s] = p
	}
	return p
}

func zzRoomTime(s *jitState, t time.Time) {
	d := time.Since(t)
	zzPerMu.Lock()
	p := zzPerOf(s)
	p.looks++
	p.ns += d
	zzPerMu.Unlock()
	zzG.ns.Add(int64(d))
	zzG.looks.Add(1)
}

func zzRoomScan(s *jitState, n int) {
	zzPerMu.Lock()
	p := zzPerOf(s)
	p.scans++
	p.walked += int64(n)
	zzPerMu.Unlock()
}

func zzRoomTake(s *jitState) (p zzPer) {
	zzPerMu.Lock()
	if q := zzPerMap[s]; q != nil {
		p = *q
		delete(zzPerMap, s)
	}
	zzPerMu.Unlock()
	return
}
