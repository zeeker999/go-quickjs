//go:build linux && arm64

// Command isbprobe prints what synchronizing the instruction fetch of a
// process's threads costs on this machine: an ISB before each entry, a
// per-thread mark checked instead, and membarrier's
// PRIVATE_EXPEDITED_SYNC_CORE with threads asleep and running, beside the
// system calls a placement of code makes already.
package main

import (
	"fmt"
	"os"
	"runtime"
	"slices"
	"strconv"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

func loopPlain(n int, mark, count *uint64)
func loopISB(n int, mark, count *uint64)
func loopMark(n int, mark, count *uint64)
func ctr() uint64
func flush(p unsafe.Pointer, n int)

const (
	sysMembarrier = 283
	query         = 0
	syncCore      = 32
	registerCore  = 64
)

func membarrier(cmd uintptr) (uintptr, syscall.Errno) {
	r, _, e := syscall.RawSyscall(sysMembarrier, cmd, 0, 0)
	return r, e
}

func best(f func(int, *uint64, *uint64)) float64 {
	mark, count := new([32]uint64), new([32]uint64)
	b := 1e18
	for range 25 {
		t := time.Now()
		f(1_000_000, &mark[0], &count[0])
		b = min(b, float64(time.Since(t).Nanoseconds())/1e6)
	}
	return b
}

func times(name, state string, n int, f func()) {
	const reps = 501
	ds := make([]int64, reps)
	for i := range ds {
		t := time.Now()
		f()
		ds[i] = time.Since(t).Nanoseconds()
	}
	slices.Sort(ds)
	fmt.Printf("%-34s %2d threads %-8s min %8d  median %8d  p95 %8d ns\n", name, n, state, ds[0], ds[reps/2], ds[reps*95/100])
}

// withThreads runs f while n more threads sleep in the kernel or spin.
func withThreads(n int, spin bool, f func()) {
	var stop atomic.Bool
	var up atomic.Int32
	done := make(chan struct{})
	for range n {
		go func() {
			runtime.LockOSThread()
			up.Add(1)
			for !stop.Load() {
				if !spin {
					ts := syscall.Timespec{Nsec: 50e6}
					syscall.Syscall(syscall.SYS_NANOSLEEP, uintptr(unsafe.Pointer(&ts)), 0, 0)
				}
			}
			done <- struct{}{}
		}()
	}
	for up.Load() < int32(n) {
		runtime.Gosched()
	}
	time.Sleep(20 * time.Millisecond)
	f()
	stop.Store(true)
	for range n {
		<-done
	}
}

func main() {
	runtime.LockOSThread()
	if len(os.Args) > 1 {
		// Registration alone, once a process: with n other threads.
		n, _ := strconv.Atoi(os.Args[1])
		withThreads(n, false, func() {
			t := time.Now()
			_, e := membarrier(registerCore)
			d := time.Since(t)
			t = time.Now()
			_, e2 := membarrier(syncCore)
			fmt.Printf("register, %2d other threads: %8d ns (%v); the first sync %d ns (%v)\n", n, d.Nanoseconds(), e, time.Since(t).Nanoseconds(), e2)
		})
		return
	}
	q, e := membarrier(query)
	c := ctr()
	fmt.Printf("CPUs %d, page %d, membarrier commands %#x (%v), CTR_EL0 %#x: IDC %d DIC %d\n", runtime.NumCPU(), os.Getpagesize(), q, e, c, c>>28&1, c>>29&1)
	for range 2 {
		fmt.Printf("entry: plain %.2f, isb %.2f, mark %.2f ns\n", best(loopPlain), best(loopISB), best(loopMark))
	}
	if _, e := membarrier(registerCore); e != 0 {
		fmt.Println("register refused:", e)
		os.Exit(1)
	}
	sync := func() {
		if _, e := membarrier(syncCore); e != 0 {
			fmt.Println("membarrier:", e)
			os.Exit(1)
		}
	}
	cpus := runtime.NumCPU()
	for _, n := range []int{0, 4, 16, 64} {
		withThreads(n, false, func() { times("membarrier SYNC_CORE", "asleep", n, sync) })
	}
	for _, n := range []int{1, cpus / 2, cpus - 1} {
		// A P for each spinning thread and one for this.
		runtime.GOMAXPROCS(n + 1)
		withThreads(n, true, func() {
			times("membarrier SYNC_CORE", "running", n, sync)
			page := mapPage()
			times("a page made RW, written, made RX", "running", n, func() { place(page) })
		})
	}
	runtime.GOMAXPROCS(cpus)
	page := mapPage()
	times("a page made RW, written, made RX", "", 0, func() { place(page) })
	times("getppid", "", 0, func() { syscall.RawSyscall(syscall.SYS_GETPPID, 0, 0, 0) })
	syscall.Mprotect(page, syscall.PROT_READ|syscall.PROT_WRITE)
	times("flush of 2 KB", "", 0, func() { flush(unsafe.Pointer(&page[0]), 2048) })
}

func mapPage() []byte {
	m, err := syscall.Mmap(-1, 0, os.Getpagesize(), syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_PRIVATE|syscall.MAP_ANON)
	if err != nil {
		panic(err)
	}
	return m
}

func place(m []byte) {
	if err := syscall.Mprotect(m, syscall.PROT_READ|syscall.PROT_WRITE); err != nil {
		panic(err)
	}
	m[0]++
	if err := syscall.Mprotect(m, syscall.PROT_READ|syscall.PROT_EXEC); err != nil {
		panic(err)
	}
}
