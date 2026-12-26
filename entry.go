package quickjs

import "github.com/go-quickjs/go-quickjs/internal/vm"

// enterHost begins a guarded host entry on r, tracking nested entry depth,
// noGC deferral for unaudited entries, deferred ReleaseClosed, and abnormal
// end (panic or runtime.Goexit) teardown without calling recover().
func (r *Runtime) enterHost(audited bool) (vm.EntryGuard, bool) {
	if r == nil || r.closed || r.rt == nil || r.rt.InitErr() != nil {
		return vm.EntryGuard{}, false
	}
	return r.rt.EnterEntry(audited, r.handleAbnormalEnd), true
}

// enterHost begins a guarded host entry for a Value method on v's runtime.
func (v Value) enterHost(audited bool) (vm.EntryGuard, *Runtime, bool) {
	if v.rt == nil {
		return vm.EntryGuard{}, nil, false
	}
	host, _ := v.rt.Host.(*Runtime)
	if host != nil {
		if host.closed {
			return vm.EntryGuard{}, host, false
		}
		return v.rt.EnterEntry(audited, host.handleAbnormalEnd), host, true
	}
	return v.rt.EnterEntry(audited, nil), nil, true
}

// handleAbnormalEnd is invoked by vm.EntryGuard.Exit when a host entry unwinds
// via panic or runtime.Goexit. It closes the runtime and halts script
// immediately, while running OnClose hooks and releasing resources only at the
// outermost entry (EntryDepth() == 0).
func (r *Runtime) handleAbnormalEnd() {
	r.closed = true
	if r.unwatch != nil {
		r.unwatch()
		r.unwatch = nil
	}
	rt := r.rt
	if rt != nil {
		rt.Halt(ErrClosed)
		rt.Close()
		rt.CloseHostJobs()
	}
	if r.cancel != nil {
		r.cancel()
	}
	if rt == nil || rt.EntryDepth() == 0 {
		hooks := r.onClose
		r.onClose = nil
		for i := len(hooks) - 1; i >= 0; i-- {
			if hooks[i] != nil {
				(*hooks[i])()
			}
		}
		r.rt = nil
	}
}
