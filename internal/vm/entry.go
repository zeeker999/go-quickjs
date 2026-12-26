package vm

// EntryGuard tracks an entry into the VM from outside (root package, Wasm
// bridge, or inspector) as specified in docs/engine-heap-design.md ("Go code
// and the collector" and "When a call ends abnormally").
//
// Usage:
//
//	g := rt.EnterEntry(audited, onAbnormal)
//	defer g.Exit()
//	...
//	g.Complete()
//	return result
//
// Exit detects both Go panics and runtime.Goexit without calling recover(),
// marks the runtime abnormally closed, restores depths and noGC, invokes
// onAbnormal, and defers ReleaseClosed until the outermost entry exits.
type EntryGuard struct {
	r                  *Runtime
	active             bool
	audited            bool
	prevNoGC           int
	prevFrameDepth     int
	prevStackTop       int
	prevRealm          *Realm
	prevRealmStackLen  int
	prevHandleValMark  int
	prevHandleAtomMark int
	onAbnormal         func()
}

// EnterEntry begins a guarded host entry. Unaudited entries raise noGC by 1;
// audited entries leave noGC unchanged.
func (r *Runtime) EnterEntry(audited bool, onAbnormal func()) EntryGuard {
	if r == nil {
		return EntryGuard{}
	}
	var valMark, atomMark int
	if r.heap != nil && !r.heapClosed {
		valMark, atomMark = r.heap.HandleMarks()
	}
	g := EntryGuard{
		r:                  r,
		active:             true,
		audited:            audited,
		prevNoGC:           r.noGC,
		prevFrameDepth:     r.frameDepth,
		prevStackTop:       r.stackTop,
		prevRealm:          r.Realm,
		prevRealmStackLen:  len(r.realmStack),
		prevHandleValMark:  valMark,
		prevHandleAtomMark: atomMark,
		onAbnormal:         onAbnormal,
	}
	r.entryDepth++
	if !audited {
		r.EnterNoGC()
	}
	return g
}

// Complete marks the guarded entry as returning normally. Must be called right
// before a normal return so Exit does not treat it as an abnormal unwind.
func (g *EntryGuard) Complete() {
	g.active = false
}

// Exit must be deferred immediately after EnterEntry.
func (g *EntryGuard) Exit() {
	r := g.r
	if r == nil {
		return
	}
	r.entryDepth--
	if !g.active {
		if !g.audited {
			r.LeaveNoGC()
		}
		if r.entryDepth == 0 && r.closePending {
			r.closePending = false
			r.ReleaseClosed()
		}
		return
	}
	// Abnormal end (panic or runtime.Goexit): never call recover().
	r.abnormalClosed = true
	for r.noGC > g.prevNoGC {
		r.LeaveNoGC()
	}
	r.noGC = g.prevNoGC
	r.frameDepth = g.prevFrameDepth
	r.stackTop = g.prevStackTop
	if g.prevRealm != nil {
		r.Realm = g.prevRealm
	}
	if g.prevRealmStackLen < len(r.realmStack) {
		clear(r.realmStack[g.prevRealmStackLen:])
		r.realmStack = r.realmStack[:g.prevRealmStackLen]
	}
	if r.heap != nil && !r.heapClosed {
		r.heap.RestoreHandleMarks(g.prevHandleValMark, g.prevHandleAtomMark)
	}
	if g.onAbnormal != nil {
		g.onAbnormal()
	}
	if r.entryDepth == 0 {
		r.closePending = false
		r.ReleaseClosed()
	} else {
		r.closePending = true
	}
}

// NoGC returns the current collection-deferral depth.
func (r *Runtime) NoGC() int { return r.noGC }

// EnterNoGC increments the runtime's collection-deferral depth.
func (r *Runtime) EnterNoGC() {
	r.noGC++
	if r.heap != nil {
		r.heap.EnterNoGC()
	}
}

// LeaveNoGC decrements the runtime's collection-deferral depth.
func (r *Runtime) LeaveNoGC() {
	if r.noGC > 0 {
		r.noGC--
		if r.heap != nil {
			r.heap.LeaveNoGC()
		}
	}
}

// EntryDepth returns the number of active nested host entries on r.
func (r *Runtime) EntryDepth() int { return r.entryDepth }

// AbnormalClosed reports whether a panic or runtime.Goexit unwound an entry.
func (r *Runtime) AbnormalClosed() bool { return r.abnormalClosed }
