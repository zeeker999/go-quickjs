//go:build quickjs_jit && !android && !ios && ((linux && amd64) || (windows && amd64) || ((darwin || linux) && arm64))

package vm

import (
	"unsafe"

	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/jit"
	"github.com/go-quickjs/go-quickjs/internal/jit/abi"
	"github.com/go-quickjs/go-quickjs/internal/jit/ssa"
)

// Call feedback per call site on its template (closureCode's jitCallFB),
// shared across every copy of the site -- the interpreter's handlers,
// jitIn's calls, peeled loops, inlined copies in any caller, OSR compiles,
// and recompiles -- as V8's feedback vector holds a call site's targets
// across compiles and inlined copies.
//
// Each slot holds:
//   - seen: the bytecode.Function addresses Go has made the call of for
//     jitIn (abi.GoCallState.JITInSeen points directly to &slot.seen), up to
//     jitCallTargets (4), with the last word abi.JITInAny once more have
//     been met.
//   - targets: up to jitCallTargets script targets the handlers met at the
//     site, held weakly (jitWeakObj, jitWeakClosure) so closures from
//     finished runs are not retained, transitioning to byCode (with tmpl) on
//     a second closure of the same template.
//   - flags: whether the site met a non-native callee (jitFeedGeneric) or
//     more than jitCallTargets distinct script targets (jitFeedMega).
//
// Monomorphic sites that never leave the interpreter's single-entry cache
// allocate nothing: jitCallFB is allocated lazily only when a site meets a
// second target, a non-native uncached target, or is wired to a GoCallState.

const (
	jitFeedGeneric uint8 = 1 << iota
	jitFeedMega
)

// jitCallTarget is a script function a call site's handlers met, held
// weakly so closures from finished runs are not retained.
type jitCallTarget struct {
	_      [0]func()
	obj    jitWeakObj
	cl     jitWeakClosure
	tmpl   *jitTemplate
	byCode bool
	via    bool
}

// jitCallFeed is a call site's shared feedback slot on its template
// (closureCode.jitCallFB).
type jitCallFeed struct {
	_       [0]func()
	seen    abi.JITInSeen
	targets []jitCallTarget
	flags   uint8
}

// jitFeedEntry is a resolved target from a jitCallFeed, used by callTargets
// for both live feedback and background snapshots.
type jitFeedEntry struct {
	_      [0]func()
	o      *Object
	cl     *closure
	byCode bool
	via    bool
}

// jitCallFeedView is the resolved view of one call site's jitCallFeed,
// passed by value with no allocation.
type jitCallFeedView struct {
	_       [0]func()
	entries [jitCallTargets]jitFeedEntry
	n       uint8
	flags   uint8
}

// view resolves s's live targets into a value view.
func (s *jitCallFeed) view() jitCallFeedView {
	var v jitCallFeedView
	v.flags = s.flags
	for i := range s.targets {
		if int(v.n) >= len(v.entries) {
			break
		}
		t := &s.targets[i]
		cl := t.cl.get()
		if cl == nil && t.byCode && t.tmpl != nil {
			cl = (*closure)(t.tmpl)
		}
		if cl == nil {
			continue
		}
		o := t.obj.get()
		if o == nil && !t.byCode {
			continue
		}
		v.entries[v.n] = jitFeedEntry{o: o, cl: cl, byCode: t.byCode, via: t.via}
		v.n++
	}
	return v
}

// addTarget records (o, cl) in s's targets, promoting a second closure of
// the same template to byCode and marking jitFeedMega past jitCallTargets.
func (s *jitCallFeed) addTarget(caller *closure, o *Object, cl *closure, via bool) {
	if s.flags&jitFeedMega != 0 || o == nil || cl == nil {
		return
	}
	at := uintptr(unsafe.Pointer(o))
	for i := range s.targets {
		t := &s.targets[i]
		if t.via != via {
			continue
		}
		if t.byCode && t.cl.sameCode(cl) {
			if t.cl.dead() {
				t.cl = jitWeakClosureOf(cl)
			}
			return
		}
		if t.obj.at == at && t.obj.is(o) {
			return
		}
		if !via && !jitRegOwnTemplate(caller, cl) && t.cl.sameCode(cl) {
			t.byCode = true
			t.cl = jitWeakClosureOf(cl)
			t.obj = jitWeakObjOf(o)
			if t.tmpl == nil {
				t.tmpl = jitTemplateOf(cl)
			}
			return
		}
	}
	if len(s.targets) >= jitCallTargets {
		n := 0
		for i := range s.targets {
			t := &s.targets[i]
			if t.byCode && t.tmpl != nil || !t.obj.dead() && !t.cl.dead() {
				s.targets[n] = *t
				n++
			}
		}
		clear(s.targets[n:])
		s.targets = s.targets[:n]
		if len(s.targets) >= jitCallTargets {
			s.flags |= jitFeedMega
			return
		}
	}
	s.targets = append(s.targets, jitCallTarget{obj: jitWeakObjOf(o), cl: jitWeakClosureOf(cl), via: via})
}

// jitCallSeenSlot returns the stable address of site's shared JITInSeen
// array on cc, allocating cc.jitCallFB lazily if needed.
func (cc *closureCode) jitCallSeenSlot(sites, site int) *abi.JITInSeen {
	if len(cc.jitCallFB) != sites {
		cc.jitCallFB = make([]jitCallFeed, sites)
	}
	return &cc.jitCallFB[site].seen
}

// jitNoteCallFeed records a callee met by the interpreter handlers (or
// jitIn's Go fallback) at call site site of caller's register code c,
// before prev (if non-nil) is overwritten in regCalls[site].
func (r *Runtime) jitNoteCallFeed(caller *closure, c *regCode, site int, prev *regCallCache, o *Object, cl *closure, via, generic bool) {
	if !r.jitEnabled || caller == nil || c == nil || c.typed || site < 0 || site >= c.rc.CallSites {
		return
	}
	cc := caller.closureCode
	// Fast path: monomorphic first fill with nothing in jitCallFB.
	prevObj := (*Object)(nil)
	if prev != nil {
		prevObj = prev.callee
	}
	if cc.jitCallFB == nil {
		if prevObj == nil || prevObj == o {
			if !generic || prev != nil {
				return
			}
		}
		cc.jitCallFB = make([]jitCallFeed, c.rc.CallSites)
	}
	slot := &cc.jitCallFB[site]
	// Seed from the cache entry about to be overwritten when the slot has
	// recorded nothing yet.
	if len(slot.targets) == 0 && slot.flags == 0 && prev != nil && prev.callee != nil && prev.callee != o {
		switch {
		case jitRegCallKind(prev):
			slot.addTarget(caller, prev.callee, prev.cl, false)
		case prev.kind&regCallThrough != 0 && prev.cl != nil:
			slot.addTarget(caller, prev.callee, prev.cl, true)
		default:
			slot.flags |= jitFeedGeneric
		}
	}
	if generic {
		slot.flags |= jitFeedGeneric
		return
	}
	slot.addTarget(caller, o, cl, via)
}

// jitCallFBCopy resolves cl's call feedback slots on the runtime's
// goroutine for a background compile's closure copy (jitClosureCopy).
func jitCallFBCopy(cl *closure) []jitCallFeedView {
	if cl == nil || len(cl.jitCallFB) == 0 {
		return nil
	}
	out := make([]jitCallFeedView, len(cl.jitCallFB))
	for i := range cl.jitCallFB {
		out[i] = cl.jitCallFB[i].view()
	}
	return out
}

// jitCallFeedOf returns site's resolved call feedback view on cl, or zero
// if none was recorded.
func jitCallFeedOf(cl *closure, site int) jitCallFeedView {
	if cl == nil || site < 0 || site >= len(cl.jitCallFB) {
		return jitCallFeedView{}
	}
	return cl.jitCallFB[site].view()
}

// jitWireInSeen wires each function-call GoCallState in code to its call
// site's shared JITInSeen slot on the owning function template (the root's
// for a call of the code's own, or the innermost inlined callee's for a
// call inside an inlined frame), so that targets learned by jitIn are
// shared across peeled copies, inlined copies, OSR, and recompiles.
func (r *Runtime) jitWireInSeen(cl *closure, c *regCode, code *jit.SSACode) {
	if code == nil {
		return
	}
	for _, st := range code.GoCallStates() {
		if ssa.GoOp(st.Op&0xff) != ssa.GoCall {
			continue
		}
		kind := st.Op >> abi.GoOpKindShift & 0xff
		if kind != 0 && kind != abi.GoCallMethod {
			continue
		}
		var cc *closureCode
		var rc *bytecode.RegCode
		var rpc int
		if st.Inline != 0 {
			in := (*closure)(nativePtr(&st.Inline))
			if in == nil || in.closureCode == nil || in.reg == nil {
				continue
			}
			cc, rc, rpc = in.closureCode, in.reg.rc, int(st.InlinePC)
		} else {
			if cl == nil || cl.closureCode == nil || c == nil {
				continue
			}
			cc, rc, rpc = cl.closureCode, c.rc, int(st.PC)
		}
		if rpc < 0 || rpc >= len(rc.Code) {
			continue
		}
		w := rc.Code[rpc]
		switch w.Op() {
		case bytecode.RCallW, bytecode.RCallMW, bytecode.RCallWT, bytecode.RCallMWT:
			if site := int(w.C()); site < rc.CallSites {
				st.JITInSeen = cc.jitCallSeenSlot(rc.CallSites, site)
			}
		}
	}
}
