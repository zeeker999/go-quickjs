package abi

import "unsafe"

// FieldKind classifies every field of Context and InWords for the engine-heap
// root scanner and TestHeapContextFields (docs/engine-heap-design.md, "Maps of
// native frames").
type FieldKind uint8

// StrFlagBuilding matches heap.StrFlagBuilding (Header.Aux16 bit 3): set while
// a loop's string builder grows its buffer in place and cleared by OpFreeze.
const StrFlagBuilding = 1 << 3

const (
	FieldScalar FieldKind = iota // raw integer, count, flag, or bitmask (never traced)
	FieldAddr                    // non-heap address, code pointer, stack pointer, or Go table address
	FieldValue                   // tagged engine-heap Value or Slot (traced directly)
	FieldMapped                  // register/spill save area described by an active SafepointMap
	FieldGoPtr                   // Go-heap pointer owned by the VM (not an engine-heap Ref)
	FieldRef                     // raw engine-heap Ref / object handle (traced when live)
)

// ContextFieldKinds classifies every named field of Context. TestHeapContextFields
// verifies by reflection that every non-blank field of Context appears here and
// that no stale entries remain.
var ContextFieldKinds = map[string]FieldKind{
	"Locals":           FieldAddr,
	"Stack":            FieldAddr,
	"C2Turn":           FieldScalar,
	"ExitKind":         FieldScalar,
	"Ret":              FieldValue,
	"RetFrom":          FieldAddr,
	"ReturnTo":         FieldAddr,
	"Consts":           FieldScalar,
	"CallState":        FieldAddr,
	"ExitPC":           FieldScalar,
	"ExitDepth":        FieldScalar,
	"ExitSite":         FieldScalar,
	"RetValue":         FieldValue,
	"BackEdges":        FieldGoPtr,
	"Live":             FieldScalar,
	"Base":             FieldScalar,
	"Level":            FieldScalar,
	"Code":             FieldScalar,
	"Bounds":           FieldGoPtr,
	"StackBase":        FieldAddr,
	"StackEnd":         FieldScalar,
	"StackTop":         FieldGoPtr,
	"StackHigh":        FieldGoPtr,
	"TailReturn":       FieldAddr,
	"Next":             FieldGoPtr,
	"Prev":             FieldGoPtr,
	"Global":           FieldRef,
	"LexNames":         FieldGoPtr,
	"GlobalLex":        FieldRef,
	"StringMethods":    FieldRef,
	"CharCodeAt":       FieldValue,
	"CharStrings":      FieldAddr,
	"StringProto":      FieldRef,
	"StringShape":      FieldAddr,
	"CharCodeAtOffset": FieldScalar,
	"This":             FieldValue,
	"ExitInlines":      FieldScalar,
	"ExitInlineFirst":  FieldScalar,
	"ViewOf":           FieldScalar,
	"ResumeBase":       FieldScalar,
	"NewTarget":        FieldRef,
	"Instance":         FieldValue,
	"Function":         FieldRef,
	"EnterCallee":      FieldRef,
	"CallClosure":      FieldGoPtr,
	"CallUpvalues":     FieldAddr,
	"ExitBack":         FieldAddr,
	"CallLink":         FieldGoPtr,
	"CallThis":         FieldAddr,
	"Hints":            FieldGoPtr,
	"Mega":             FieldGoPtr,
	"ProbeKey":         FieldScalar,
	"ProbeHash":        FieldScalar,
	"ProbeBack":        FieldAddr,
	"C2Base":           FieldScalar,
	"C2Due":            FieldScalar,
	"ExitDesc":         FieldAddr,
	"Regs":             FieldMapped,
	"XRegs":            FieldScalar,
	"GoOp":             FieldScalar,
	"GoKeep":           FieldScalar,
	"GoStatus":         FieldScalar,
	"GoResume":         FieldAddr,
	"GoSite":           FieldAddr,
	"GoState":          FieldAddr,
	"GoArgs":           FieldValue,
	"Host":             FieldGoPtr,
	"Shade":            FieldGoPtr,
	"TailFrame":        FieldScalar,
	"FrameThis":        FieldAddr,
	"GoLast":           FieldAddr,
	"GenObject":        FieldRef,
	"GenCursor":        FieldRef,
	"GenEntry":         FieldAddr,
	"Native":           FieldGoPtr,
	"Argc":             FieldScalar,
	"Args":             FieldValue,
	"GenSent":          FieldValue,
	"RecordAt":         FieldScalar,
	"GlobalEpoch":      FieldGoPtr,
	"HighSeen":         FieldScalar,
	"TypedEpoch":       FieldGoPtr,
	"SpillTemp":        FieldScalar,
	"CallLast":         FieldAddr,
	"CallTable":        FieldAddr,
	"JobHead":          FieldGoPtr,
	"JobCount":         FieldGoPtr,
	"Region":           FieldGoPtr,
	"NumberSlots":      FieldScalar,
	"NumberBack":       FieldAddr,
	"NumberTemps":      FieldScalar,
	"Records":          FieldScalar,
	"Record":           FieldMapped,
	"RecordRef":        FieldGoPtr,
	"Given":            FieldScalar,
	"RecordHigh":       FieldScalar,
	"LevelAt":          FieldAddr,
	"In":               FieldAddr,
	"CageBase":         FieldAddr,
	"AllocCursor":      FieldAddr,
	"AllocLimit":       FieldAddr,
	"AllocSampling":    FieldScalar,
	"RememberObj":      FieldAddr,
	"ElemBarrier":      FieldAddr,
	"AllocSlow":        FieldAddr,
	"ExternSlots":      FieldAddr,
	"ShapeTable":       FieldAddr,
	"FrameMap":         FieldAddr,
	"LevelCellsKeep":   FieldGoPtr,
}

// InWordsFieldKinds classifies every named field of InWords.
var InWordsFieldKinds = map[string]FieldKind{
	"LevelArg":   FieldAddr,
	"InNC":       FieldGoPtr,
	"InPrevNL":   FieldScalar,
	"InPrevL":    FieldScalar,
	"InDepth0":   FieldScalar,
	"InDepth":    FieldScalar,
	"InLazy0":    FieldScalar,
	"InTop0":     FieldScalar,
	"InBaseTop":  FieldScalar,
	"InJitCtx":   FieldScalar,
	"InShared":   FieldScalar,
	"InRunAt":    FieldScalar,
	"InLive":     FieldScalar,
	"InCmpSt":    FieldAddr,
	"InCmpStage": FieldScalar,
	"InFramed":   FieldScalar,
	"InSnap":     FieldScalar,
	"InLinkRet":  FieldAddr,
	"InLinkFail": FieldAddr,
	"InLevel":    FieldAddr,
	"Kept":       FieldMapped,
	"RootArgc":   FieldScalar,
	"RootArgs":   FieldValue,
	"InSave":     FieldMapped,
	"InSaveF":    FieldScalar,
}

// Offsets of the engine-heap Context fields for mir/baseline emitters.
const (
	OffCageBase       = int32(unsafe.Offsetof(Context{}.CageBase))
	OffAllocCursor    = int32(unsafe.Offsetof(Context{}.AllocCursor))
	OffAllocLimit     = int32(unsafe.Offsetof(Context{}.AllocLimit))
	OffAllocSampling  = int32(unsafe.Offsetof(Context{}.AllocSampling))
	OffRememberObj    = int32(unsafe.Offsetof(Context{}.RememberObj))
	OffElemBarrier    = int32(unsafe.Offsetof(Context{}.ElemBarrier))
	OffAllocSlow      = int32(unsafe.Offsetof(Context{}.AllocSlow))
	OffExternSlots    = int32(unsafe.Offsetof(Context{}.ExternSlots))
	OffShapeTable     = int32(unsafe.Offsetof(Context{}.ShapeTable))
	OffFrameMap       = int32(unsafe.Offsetof(Context{}.FrameMap))
	OffLevelCellsKeep = int32(unsafe.Offsetof(Context{}.LevelCellsKeep))
	OffPoolRefs       = int32(unsafe.Offsetof(ObjectPool{}.Refs))
	OffPoolProtoRef   = int32(unsafe.Offsetof(ObjectPool{}.ProtoRef))
)

// GoRef reports whether header word w holds a Go-heap pointer (stored in
// HeaderKept.Refs so Go's GC traces it) rather than a raw word or engine-heap
// Value/Ref (stored in HeaderKept.Nums). Only Go-owned runtime pointers
// (LevelClosure, LevelUpvalues, LevelCells) belong in HeaderKept.Refs.
func (w LevelWord) GoRef() bool {
	switch w {
	case LevelClosure, LevelUpvalues, LevelCells, LevelArgcRef:
		return true
	}
	return false
}

// KeepWordAt returns the address of keep slot slot in c.Stack using enc's
// ValueSize (8 bytes).
func (c *Context) KeepWordAt(slot int, enc *Encoding) *uint64 {
	return (*uint64)(unsafe.Add(c.Stack, slot*int(enc.ValueSize)+int(enc.NumOffset)))
}

// CallRecordWordAt returns the address of the word for CallRecord rec in stack
// using enc's ValueSize (8 bytes).
func CallRecordWordAt(stack unsafe.Pointer, rec *CallRecord, enc *Encoding) *uint64 {
	return (*uint64)(unsafe.Add(stack, int(rec.At)*int(enc.ValueSize)+int(enc.NumOffset)))
}

// ShortBigIntValue boxes bits (signed or unsigned 64-bit integer) into an
// 8-byte engine-heap ShortBigInt Value if it fits in [-2^49, 2^49-1].
func (enc *Encoding) ShortBigIntValue(bits uint64, unsigned bool) (uint64, bool) {
	const (
		shortBigMask = (uint64(1) << 50) - 1
		shortBigMin  = -(int64(1) << 49)
		shortBigMax  = (int64(1) << 49) - 1
	)
	if unsigned {
		if bits > uint64(shortBigMax) {
			return 0, false
		}
		return enc.ShortBigBase | (bits & shortBigMask), true
	}
	s := int64(bits)
	if s < shortBigMin || s > shortBigMax {
		return 0, false
	}
	return enc.ShortBigBase | (bits & shortBigMask), true
}

// SafepointMap describes which general-purpose registers (saved in Context.Regs
// or InWords.InSave) and which frame spill/open-cell slots hold traceable
// engine-heap references at a specific native safepoint PC.
//
// Each bit i in RegMask means saved register i holds a tagged Value (when the
// corresponding bit in RawRefMask is 0) or a raw 32-bit heap.Ref (when 1).
// Each bit j in SpillMask (extended by SpillWords for frames > 64 spill slots)
// means spill slot j (at SpillBase + j) holds a tagged Value (or raw Ref when
// RawSpillMask bit j is set). Any slot with an open captured cell is always
// marked live in SpillMask (docs/engine-heap-design.md, "Maps of native frames").
type SafepointMap struct {
	PC            uint32   // byte offset from code entry
	RegMask       uint32   // bit i = saved GPR i is a live reference
	RawRefMask    uint32   // bit i = saved GPR i is a raw 32-bit Ref (subset of RegMask)
	SpillBase     int32    // frame slot index of spill slot 0
	SpillCount    uint16   // number of spill slots covered
	SpillMask     uint64   // bits 0..63 of live-reference spill slots
	RawSpillMask  uint64   // bits 0..63 of raw-Ref spill slots (subset of SpillMask)
	SpillWords    []uint64 // additional live-reference spill words for SpillCount > 64
	RawSpillWords []uint64 // additional raw-Ref spill words for SpillCount > 64
	OpenCells     []int32  // frame slot indices with open captured cells (always traced)
}

// SpillLive reports whether spill slot i holds a traceable reference at m.
func (m *SafepointMap) SpillLive(i int) bool {
	if i < 0 || i >= int(m.SpillCount) {
		return false
	}
	if i < 64 {
		return m.SpillMask&(1<<uint(i)) != 0
	}
	w := (i - 64) / 64
	if w >= len(m.SpillWords) {
		return false
	}
	return m.SpillWords[w]&(1<<uint((i-64)%64)) != 0
}

// SpillRaw reports whether spill slot i holds a raw 32-bit Ref at m.
func (m *SafepointMap) SpillRaw(i int) bool {
	if i < 0 || i >= int(m.SpillCount) {
		return false
	}
	if i < 64 {
		return m.RawSpillMask&(1<<uint(i)) != 0
	}
	w := (i - 64) / 64
	if w >= len(m.RawSpillWords) {
		return false
	}
	return m.RawSpillWords[w]&(1<<uint((i-64)%64)) != 0
}

// SetSpillLive marks spill slot i as holding a traceable reference in m.
func (m *SafepointMap) SetSpillLive(i int) {
	if i < 0 {
		return
	}
	if uint16(i+1) > m.SpillCount {
		m.SpillCount = uint16(i + 1)
	}
	if i < 64 {
		m.SpillMask |= 1 << uint(i)
		return
	}
	w := (i - 64) / 64
	if w >= len(m.SpillWords) {
		nw := make([]uint64, w+1)
		copy(nw, m.SpillWords)
		m.SpillWords = nw
	}
	m.SpillWords[w] |= 1 << uint((i-64)%64)
}

// SetRawSpill marks spill slot i as holding a live raw 32-bit Ref in m.
func (m *SafepointMap) SetRawSpill(i int) {
	if i < 0 {
		return
	}
	m.SetSpillLive(i)
	if i < 64 {
		m.RawSpillMask |= 1 << uint(i)
		return
	}
	w := (i - 64) / 64
	if w >= len(m.RawSpillWords) {
		nw := make([]uint64, w+1)
		copy(nw, m.RawSpillWords)
		m.RawSpillWords = nw
	}
	m.RawSpillWords[w] |= 1 << uint((i-64)%64)
}

// FoldedGroupSizes splits a requested sequence of object sizes into folded
// Immix bump-allocation groups that each respect maxObjSize (8,192 bytes) and
// maxBlockPayload (32,640 bytes), disabling folding completely (groups of 1)
// when sampling is active (docs/engine-heap-design.md, "Allocation" -> Folding).
func FoldedGroupSizes(sizes []uint32, maxObjSize, maxBlockPayload uint32, sampling bool) [][]uint32 {
	if len(sizes) == 0 {
		return nil
	}
	if sampling {
		out := make([][]uint32, len(sizes))
		for i, sz := range sizes {
			out[i] = []uint32{sz}
		}
		return out
	}
	var groups [][]uint32
	var cur []uint32
	var sum uint64
	for _, sz := range sizes {
		if sz > maxObjSize {
			if len(cur) > 0 {
				groups = append(groups, cur)
				cur = nil
				sum = 0
			}
			groups = append(groups, []uint32{sz})
			continue
		}
		if len(cur) > 0 && sum+uint64(sz) > uint64(maxBlockPayload) {
			groups = append(groups, cur)
			cur = nil
			sum = 0
		}
		cur = append(cur, sz)
		sum += uint64(sz)
	}
	if len(cur) > 0 {
		groups = append(groups, cur)
	}
	return groups
}
