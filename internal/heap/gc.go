package heap

import (
	"fmt"
	"time"
	"unsafe"
)

// Visitor visits strong GC roots and object edges during tracing.
type Visitor struct {
	h          *Heap
	isMajor    bool
	liveBytes  uint64
	liveCount  uint64
	traced     uint64
	onVisitRef func(Ref) // optional override used by VerifyMinor
}

// VisitRef marks ref if not yet live under the current collection.
func (v *Visitor) VisitRef(ref Ref) {
	if ref == RefNull {
		return
	}
	if v.onVisitRef != nil {
		v.onVisitRef(ref)
		return
	}
	v.h.visit(ref, v)
}

// VisitValue marks val if it holds a HeapRef or RecordNumber.
func (v *Visitor) VisitValue(val Value) {
	if val.IsHeapRef() {
		v.VisitRef(val.Ref())
	} else if val.IsRecordNumber() {
		table, id := val.Record()
		v.VisitRecord(table, id)
	}
}

// IsMajor reports whether this visitor belongs to an active Major GC mark
// phase (not minor GC or a verifier walk).
func (v *Visitor) IsMajor() bool { return v.isMajor && v.onVisitRef == nil }

// IsVerifying reports whether this visitor is a read-only verifier walk that
// must not mutate stack slots.
func (v *Visitor) IsVerifying() bool { return v.onVisitRef != nil }

// VisitAtom marks a dynamic atom ID during collections (Stage 10B).
func (v *Visitor) VisitAtom(id uint32) {
	if v.h.OnVisitAtom != nil {
		v.h.OnVisitAtom(v, id)
	}
}

// VisitRecord marks a record number (table, id) during collections (Stage 10B).
func (v *Visitor) VisitRecord(table RecordTable, id uint32) {
	v.h.visitRecord(table, id, v)
}

// RequestMajorGC schedules a major collection at the next safepoint.
func (h *Heap) RequestMajorGC() {
	if h != nil && !h.closed && !h.abnormalClosed {
		h.majorDue = true
	}
}

// Safepoint checks for deferred GC work, background Go GC completions, or GC
// stress mode. Calling Safepoint inside a noGC critical section panics (H-05).
// Returns immediately if the heap is closed or abnormally closed.
func (h *Heap) Safepoint() {
	if h.closed || h.abnormalClosed {
		return
	}
	if h.noGC > 0 {
		panic("heap: Safepoint called inside noGC critical section")
	}
	if h.bgGoGCDone.Swap(false) {
		h.SweepDroppedHostRoots()
	} else {
		h.DrainHostRootCleanups()
	}
	if h.majorDue {
		h.CollectMajor()
		return
	}
	if h.gcDue || h.cfg.Stress {
		h.CollectMinor()
	}
}

// AllocSize returns the exact 8-byte aligned allocation extent of object ref.
func (h *Heap) AllocSize(ref Ref) uint64 {
	hdr := h.Header(ref)
	switch hdr.Kind {
	case KindObject:
		oh := h.ObjectHeader(ref)
		if oh.Aux16&ObjFlagHasExt != 0 {
			return ExoticAllocSize(oh.InlineCap)
		}
		return ObjectAllocSize(oh.InlineCap)
	case KindArray:
		return ArrayAllocSize(h.ArrayHeader(ref).InlineCap)
	case KindExotic:
		return ExoticAllocSize(h.ExoticHeader(ref).InlineCap)
	case KindFunction:
		fn := h.FunctionHeader(ref)
		capBytes := FunctionCaptureBytes(fn.FuncFlags, fn.Extra16)
		return alignUp64(uint64(FunctionHdrSize)+capBytes+uint64(fn.InlineCap)*ValueSize, 8)
	case KindValueArray, KindPropStore, KindEphemeronTable:
		sz, _, _ := ValueArraySize(h.ValueArrayHeader(ref).AllocCap)
		return sz
	case KindRawArray:
		sz, _ := RawArraySize(h.RawArrayHeader(ref).ByteCap)
		return sz
	case KindCell:
		return CellSize
	case KindAccessor:
		return AccessorSize
	case KindSymbol:
		return SymbolSize
	case KindFuncExtra:
		return FuncExtraSize
	case KindFlatASCIIString:
		sh := (*StringHeader)(h.cage.ptrAt(ref))
		return alignUp64(uint64(StringHdrSize)+uint64(sh.ByteLen), 8)
	case KindFlatUTF8String:
		sh := (*StringHeader)(h.cage.ptrAt(ref))
		return alignUp64(uint64(FlatUTF8DataOffset)+uint64(sh.ByteLen), 8)
	case KindConsString, KindThinString:
		return ConsStringSize
	case KindExternString:
		return ExternStringSize
	case KindSliceString:
		return SliceStringSize
	case KindHeapBigInt:
		bi := (*HeapBigIntObj)(h.cage.ptrAt(ref))
		limbs := uint64(bi.Aux32)
		if bi.Pad > limbs {
			limbs = bi.Pad
		}
		return alignUp64(uint64(HeapBigIntHdrSize)+limbs*8, 8)
	case KindRecordWord:
		return alignUp64(uint64(RecordWordHdrSize)+uint64(hdr.Aux16)*8, 8)
	default:
		if hdr.Kind.IsExoticKind() {
			return ExoticAllocSize(h.ExoticHeader(ref).InlineCap)
		}
		if h.CustomSize != nil {
			sz := h.CustomSize(ref, hdr.Kind)
			if sz >= HeaderSize {
				return alignUp64(sz, 8)
			}
		}
		return HeaderSize
	}
}

// markLines marks the Immix block lines covered by a non-LOS object.
// LOS objects (FlagLargeObj) have no block header and never touch line maps (H-29).
func (h *Heap) markLines(ref Ref, hdr *Header, size uint64) {
	if hdr.IsLarge() {
		return
	}
	addr := h.cage.addrOf(ref)
	off := addr & BlockMask
	blkPtr := unsafe.Add(h.cage.ptrAt(ref), -int(off))
	blkHdr := (*blockHeader)(blkPtr)

	first := int(off >> h.lineShift)
	if h.cfg.PaperMarking && size <= uint64(h.lineSize) {
		blkHdr.lineMarks[first] = 1
		return
	}
	last := int((off + uintptr(size) - 1) >> h.lineShift)
	for l := first; l <= last; l++ {
		blkHdr.lineMarks[l] = 1
	}
}

func (h *Heap) visit(ref Ref, v *Visitor) {
	var ptr unsafe.Pointer
	if is64Bit == 1 {
		ptr = unsafe.Add(h.cage.basePtr, uintptr(ref)<<refShift)
	} else {
		ptr = h.cage.ptrAt(ref)
	}
	if (h.cfg.Poison || h.cfg.Stress) && *(*uint64)(ptr) == poisonWord {
		panic(fmt.Sprintf("heap: visited poisoned ref %#x (dangling reference)", ref))
	}
	hdr := (*Header)(ptr)
	c := hdr.Flags & ColorMask
	if c == h.liveColor || c == ColorImmortal {
		return
	}
	// Mark with current liveColor and clear FlagLogged so future old->young writes
	// fire the barrier cleanly.
	hdr.Flags = (hdr.Flags &^ (ColorMask | FlagLogged)) | h.liveColor

	// Inline size calculation for the hottest kinds to avoid extra ptrAt calls.
	var sz uint64
	switch hdr.Kind {
	case KindObject:
		oh := (*ObjectHeader)(ptr)
		if oh.Aux16&ObjFlagHasExt != 0 {
			sz = uint64(ExoticHdrSize) + uint64(oh.InlineCap)*ValueSize
		} else {
			sz = uint64(ObjectHdrSize) + uint64(oh.InlineCap)*ValueSize
		}
	case KindArray:
		sz = uint64(ArrayHdrSize) + uint64((*ArrayHeader)(ptr).InlineCap)*ValueSize
	case KindValueArray, KindPropStore:
		if !hdr.IsCarded() {
			sz = uint64(ValueArrayHdrSize) + uint64((*ValueArrayHeader)(ptr).AllocCap)*ValueSize
		} else {
			sz = h.AllocSize(ref)
		}
	case KindFlatASCIIString:
		sz = alignUp64(uint64(StringHdrSize)+uint64((*StringHeader)(ptr).ByteLen), 8)
	case KindConsString, KindThinString:
		sz = ConsStringSize
	case KindCell:
		sz = CellSize
	default:
		sz = h.AllocSize(ref)
	}

	if !hdr.IsLarge() {
		var off uintptr
		if is64Bit == 1 {
			off = (uintptr(ref) << refShift) & BlockMask
		} else {
			off = h.cage.addrOf(ref) & BlockMask
		}
		blkHdr := (*blockHeader)(unsafe.Add(ptr, -int(off)))
		if !h.cfg.PaperMarking && h.lineSize == 128 && (off&127)+uintptr(sz) <= 128 {
			blkHdr.lineMarks[off>>7] = 1
		} else {
			first := int(off >> h.lineShift)
			if h.cfg.PaperMarking && sz <= uint64(h.lineSize) {
				blkHdr.lineMarks[first] = 1
			} else {
				last := int((off + uintptr(sz) - 1) >> h.lineShift)
				for l := first; l <= last; l++ {
					blkHdr.lineMarks[l] = 1
				}
			}
		}
	}

	v.liveBytes += sz
	v.traced += sz
	v.liveCount++
	if v.isMajor {
		h.stats.BytesByKind[hdr.Kind] += sz
	}

	switch hdr.Kind {
	case KindFlatASCIIString, KindRawArray, KindHeapBigInt:
		// Pure leaves: no outgoing JS references, never pushed to worklist.
		return
	case KindEphemeronTable:
		if v.isMajor && hdr.IsCarded() {
			h.clearCards(ref, (*ValueArrayHeader)(ptr).AllocCap)
		}
		h.ephemerons = append(h.ephemerons, ref)
		return
	default:
		h.worklist = append(h.worklist, ref)
	}
}

func (h *Heap) drainWorklist(v *Visitor) {
	// Fast path for ordinary Minor/Major GC (v.onVisitRef == nil):
	// avoids Visitor.VisitRef indirection and repeated ptrAt/AllocSize calls.
	if v.onVisitRef == nil {
		for len(h.worklist) > 0 || len(h.recordWorklist) > 0 {
			h.drainWorklistFast(v)
			if len(h.recordWorklist) > 0 {
				h.drainRecordWorklist(v)
			}
		}
		return
	}
	for len(h.worklist) > 0 {
		n := len(h.worklist) - 1
		ref := h.worklist[n]
		h.worklist = h.worklist[:n]
		h.scan(ref, v)
	}
}

func (h *Heap) drainWorklistFast(v *Visitor) {
	isMajor := v.isMajor
	liveColor := h.liveColor
	basePtr := h.cage.basePtr
	shapeSlots := h.records[RecordShape].slots
	markGen := h.recordMarkGen
	fastMark := is64Bit == 1 && !h.cfg.Poison && !h.cfg.Stress && !h.cfg.PaperMarking && h.lineSize == 128
	var addLiveBytes, addLiveCount uint64
	var addObjBytes, addArrBytes, addStrBytes uint64

	// markSlow handles unmarked refs for less common kinds or non-fastMark modes.
	markSlow := func(r Ref) {
		ptr := unsafe.Add(basePtr, uintptr(r)<<refShift)
		hdr := (*Header)(ptr)
		if !fastMark || hdr.Flags&FlagLargeObj != 0 {
			h.visit(r, v)
			return
		}
		switch hdr.Kind {
		case KindObject:
			oh := (*ObjectHeader)(ptr)
			if oh.Aux16&ObjFlagHasExt != 0 {
				h.visit(r, v)
				return
			}
			sz := uint64(ObjectHdrSize) + uint64(oh.InlineCap)*ValueSize
			hdr.Flags = (hdr.Flags &^ (ColorMask | FlagLogged)) | liveColor
			off := (uintptr(r) << refShift) & BlockMask
			blkHdr := (*blockHeader)(unsafe.Add(ptr, -int(off)))
			if (off&127)+uintptr(sz) <= 128 {
				blkHdr.lineMarks[off>>7] = 1
			} else {
				first := int(off >> 7)
				last := int((off + uintptr(sz) - 1) >> 7)
				for l := first; l <= last; l++ {
					blkHdr.lineMarks[l] = 1
				}
			}
			addLiveBytes += sz
			addLiveCount++
			addObjBytes += sz
			h.worklist = append(h.worklist, r)
		case KindArray:
			ah := (*ArrayHeader)(ptr)
			sz := uint64(ArrayHdrSize) + uint64(ah.InlineCap)*ValueSize
			hdr.Flags = (hdr.Flags &^ (ColorMask | FlagLogged)) | liveColor
			off := (uintptr(r) << refShift) & BlockMask
			blkHdr := (*blockHeader)(unsafe.Add(ptr, -int(off)))
			if (off&127)+uintptr(sz) <= 128 {
				blkHdr.lineMarks[off>>7] = 1
			} else {
				first := int(off >> 7)
				last := int((off + uintptr(sz) - 1) >> 7)
				for l := first; l <= last; l++ {
					blkHdr.lineMarks[l] = 1
				}
			}
			addLiveBytes += sz
			addLiveCount++
			addArrBytes += sz
			if ah.Flags&FlagHasExtern == 0 && ah.Vals == RefNull &&
				(!isMajor || ah.Aux32 == 0 || (ah.Aux32 < uint32(len(shapeSlots)) && shapeSlots[ah.Aux32].mark == markGen)) {
				if ah.Elems == RefNull {
					return
				}
				storeRef := ah.Elems - (ValueArrayHdrSize >> refShift)
				sc := (*Header)(unsafe.Add(basePtr, uintptr(storeRef)<<refShift)).Flags & ColorMask
				if sc == liveColor || sc == ColorImmortal {
					return
				}
			}
			h.worklist = append(h.worklist, r)
		case KindFlatASCIIString:
			sz := alignUp64(uint64(StringHdrSize)+uint64((*StringHeader)(ptr).ByteLen), 8)
			hdr.Flags = (hdr.Flags &^ (ColorMask | FlagLogged)) | liveColor
			off := (uintptr(r) << refShift) & BlockMask
			blkHdr := (*blockHeader)(unsafe.Add(ptr, -int(off)))
			if (off&127)+uintptr(sz) <= 128 {
				blkHdr.lineMarks[off>>7] = 1
			} else {
				first := int(off >> 7)
				last := int((off + uintptr(sz) - 1) >> 7)
				for l := first; l <= last; l++ {
					blkHdr.lineMarks[l] = 1
				}
			}
			addLiveBytes += sz
			addLiveCount++
			addStrBytes += sz
		default:
			h.visit(r, v)
		}
	}

	for len(h.worklist) > 0 {
		n := len(h.worklist) - 1
		ref := h.worklist[n]
		h.worklist = h.worklist[:n]

		var ptr unsafe.Pointer
		if is64Bit == 1 {
			ptr = unsafe.Add(basePtr, uintptr(ref)<<refShift)
		} else {
			ptr = h.cage.ptrAt(ref)
		}
		hdr := (*Header)(ptr)
		if hdr.Flags&FlagHasExtern != 0 {
			if handle := h.externHandleOf(ref, hdr); handle != 0 {
				if data := h.externs.get(handle); data != nil {
					if p, ok := data.(Payload); ok {
						p.TracePayload(v)
					}
				}
			}
		}

		switch hdr.Kind {
		case KindObject:
			oh := (*ObjectHeader)(ptr)
			if oh.Aux16&ObjFlagHasExt != 0 {
				h.scan(ref, v)
				continue
			}
			if isMajor && oh.Aux32 != 0 && (oh.Aux32 >= uint32(len(shapeSlots)) || shapeSlots[oh.Aux32].mark != markGen) {
				h.visitRecord(RecordShape, oh.Aux32, v)
				shapeSlots = h.records[RecordShape].slots
			}
			if oh.Vals != RefNull {
				inline := false
				if is64Bit == 1 {
					inline = oh.Vals == ref+(ObjectHdrSize>>refShift)
				} else {
					inline = h.cage.addrOf(oh.Vals) == h.cage.addrOf(ref)+ObjectHdrSize
				}
				if inline {
					p := unsafe.Add(ptr, ObjectHdrSize)
					cnt := int(oh.Valn)
					for i := 0; i < cnt; i++ {
						val := *(*Value)(unsafe.Add(p, uintptr(i)*ValueSize))
						if val.IsHeapRef() {
							r := val.Ref()
							if r != RefNull {
								if is64Bit == 1 {
									cp := unsafe.Add(basePtr, uintptr(r)<<refShift)
									ch := (*Header)(cp)
									if cc := ch.Flags & ColorMask; cc != liveColor && cc != ColorImmortal {
										if fastMark && ch.Flags&FlagLargeObj == 0 {
											switch ch.Kind {
											case KindObject:
												coh := (*ObjectHeader)(cp)
												if coh.Aux16&ObjFlagHasExt == 0 {
													sz := uint64(ObjectHdrSize) + uint64(coh.InlineCap)*ValueSize
													ch.Flags = (ch.Flags &^ (ColorMask | FlagLogged)) | liveColor
													off := (uintptr(r) << refShift) & BlockMask
													bh := (*blockHeader)(unsafe.Add(cp, -int(off)))
													if (off&127)+uintptr(sz) <= 128 {
														bh.lineMarks[off>>7] = 1
													} else {
														for l, last := int(off>>7), int((off+uintptr(sz)-1)>>7); l <= last; l++ {
															bh.lineMarks[l] = 1
														}
													}
													addLiveBytes += sz
													addLiveCount++
													addObjBytes += sz
													h.worklist = append(h.worklist, r)
													continue
												}
											case KindArray:
												cah := (*ArrayHeader)(cp)
												sz := uint64(ArrayHdrSize) + uint64(cah.InlineCap)*ValueSize
												ch.Flags = (ch.Flags &^ (ColorMask | FlagLogged)) | liveColor
												off := (uintptr(r) << refShift) & BlockMask
												bh := (*blockHeader)(unsafe.Add(cp, -int(off)))
												if (off&127)+uintptr(sz) <= 128 {
													bh.lineMarks[off>>7] = 1
												} else {
													for l, last := int(off>>7), int((off+uintptr(sz)-1)>>7); l <= last; l++ {
														bh.lineMarks[l] = 1
													}
												}
												addLiveBytes += sz
												addLiveCount++
												addArrBytes += sz
												if cah.Flags&FlagHasExtern == 0 && cah.Vals == RefNull &&
													(!isMajor || cah.Aux32 == 0 || (cah.Aux32 < uint32(len(shapeSlots)) && shapeSlots[cah.Aux32].mark == markGen)) {
													if cah.Elems == RefNull {
														continue
													}
													sr := cah.Elems - (ValueArrayHdrSize >> refShift)
													if sc := (*Header)(unsafe.Add(basePtr, uintptr(sr)<<refShift)).Flags & ColorMask; sc == liveColor || sc == ColorImmortal {
														continue
													}
												}
												h.worklist = append(h.worklist, r)
												continue
											case KindFlatASCIIString:
												sz := alignUp64(uint64(StringHdrSize)+uint64((*StringHeader)(cp).ByteLen), 8)
												ch.Flags = (ch.Flags &^ (ColorMask | FlagLogged)) | liveColor
												off := (uintptr(r) << refShift) & BlockMask
												bh := (*blockHeader)(unsafe.Add(cp, -int(off)))
												if (off&127)+uintptr(sz) <= 128 {
													bh.lineMarks[off>>7] = 1
												} else {
													for l, last := int(off>>7), int((off+uintptr(sz)-1)>>7); l <= last; l++ {
														bh.lineMarks[l] = 1
													}
												}
												addLiveBytes += sz
												addLiveCount++
												addStrBytes += sz
												continue
											}
										}
										h.visit(r, v)
									}
								} else {
									c := h.Header(r).Flags & ColorMask
									if c != liveColor && c != ColorImmortal {
										h.visit(r, v)
									}
								}
							}
						} else if val.IsRecordNumber() && isMajor {
							tbl, id := val.Record()
							h.visitRecord(tbl, id, v)
						}
					}
				} else {
					h.scanObjectVals(ref, oh, ObjectHdrSize, v)
				}
			}

		case KindArray:
			ah := (*ArrayHeader)(ptr)
			if isMajor && ah.Aux32 != 0 && (ah.Aux32 >= uint32(len(shapeSlots)) || shapeSlots[ah.Aux32].mark != markGen) {
				h.visitRecord(RecordShape, ah.Aux32, v)
				shapeSlots = h.records[RecordShape].slots
			}
			if ah.Vals != RefNull {
				h.scanObjectVals(ref, &ah.ObjectHeader, ArrayHdrSize, v)
			}
			if ah.Elems != RefNull {
				var storeRef Ref
				if is64Bit == 1 {
					storeRef = ah.Elems - (ValueArrayHdrSize >> refShift)
					if cc := (*Header)(unsafe.Add(basePtr, uintptr(storeRef)<<refShift)).Flags & ColorMask; cc != liveColor && cc != ColorImmortal {
						markSlow(storeRef)
					}
				} else {
					storeRef = h.cage.refOf(h.cage.addrOf(ah.Elems) - ValueArrayHdrSize)
					c := h.Header(storeRef).Flags & ColorMask
					if c != liveColor && c != ColorImmortal {
						h.visit(storeRef, v)
					}
				}
			}

		case KindValueArray, KindPropStore:
			va := (*ValueArrayHeader)(ptr)
			if isMajor && va.IsCarded() {
				h.clearCards(ref, va.AllocCap)
			}
			base := unsafe.Add(ptr, ValueArrayHdrSize)
			cnt := va.InitLen
			for i := uint32(0); i < cnt; i++ {
				val := *(*Value)(unsafe.Add(base, uintptr(i)*ValueSize))
				if val.IsHeapRef() {
					r := val.Ref()
					if r != RefNull {
						if is64Bit == 1 {
							if cc := (*Header)(unsafe.Add(basePtr, uintptr(r)<<refShift)).Flags & ColorMask; cc != liveColor && cc != ColorImmortal {
								markSlow(r)
							}
						} else {
							c := h.Header(r).Flags & ColorMask
							if c != liveColor && c != ColorImmortal {
								h.visit(r, v)
							}
						}
					}
				}
			}

		case KindFunction:
			fn := (*FunctionHeader)(ptr)
			if isMajor {
				if fn.Aux32 != 0 {
					h.visitRecord(RecordShape, fn.Aux32, v)
				}
				if fn.Template != 0 {
					h.visitRecord(RecordTemplate, fn.Template, v)
				}
				if fn.CtorRoot != 0 {
					h.visitRecord(RecordShape, fn.CtorRoot, v)
				}
				if fn.Realm != 0 {
					h.visitRecord(RecordRealm, fn.Realm, v)
				}
			}
			capCount := int(fn.Extra16)
			capBytes := uintptr(FunctionCaptureBytes(fn.FuncFlags, fn.Extra16))
			if fn.Vals != RefNull {
				h.scanObjectVals(ref, &fn.ObjectHeader, FunctionHdrSize+capBytes, v)
			}
			if fn.Elems != RefNull {
				storeRef := h.cage.refOf(h.cage.addrOf(fn.Elems) - ValueArrayHdrSize)
				c := h.Header(storeRef).Flags & ColorMask
				if c != liveColor && c != ColorImmortal {
					h.visit(storeRef, v)
				}
			}
			if fn.Extra != RefNull {
				c := h.Header(fn.Extra).Flags & ColorMask
				if c != liveColor && c != ColorImmortal {
					h.visit(fn.Extra, v)
				}
			}
			base := unsafe.Add(ptr, FunctionHdrSize)
			if fn.FuncFlags&FuncFlagBuiltin != 0 {
				for i := 0; i < capCount; i++ {
					val := *(*Value)(unsafe.Add(base, uintptr(i)*ValueSize))
					v.VisitValue(val)
				}
			} else {
				if fn.FuncFlags&FuncFlagArrow != 0 {
					lexThis := *(*Value)(base)
					v.VisitValue(lexThis)
					base = unsafe.Add(base, ValueSize)
				}
				for i := 0; i < capCount; i++ {
					capRef := *(*Ref)(unsafe.Add(base, uintptr(i)*CaptureRefSize))
					if capRef != RefNull {
						c := h.Header(capRef).Flags & ColorMask
						if c != liveColor && c != ColorImmortal {
							h.visit(capRef, v)
						}
					}
				}
			}

		case KindCell:
			c := (*CellHeader)(ptr)
			if c.Aux16&CellOpen == 0 && c.Value.IsHeapRef() {
				r := c.Value.Ref()
				if r != RefNull {
					col := h.Header(r).Flags & ColorMask
					if col != liveColor && col != ColorImmortal {
						h.visit(r, v)
					}
				}
			}

		case KindConsString, KindThinString:
			cs := (*ConsStringObj)(ptr)
			if cs.Left != RefNull {
				col := h.Header(cs.Left).Flags & ColorMask
				if col != liveColor && col != ColorImmortal {
					h.visit(cs.Left, v)
				}
			}
			if cs.Right != RefNull {
				col := h.Header(cs.Right).Flags & ColorMask
				if col != liveColor && col != ColorImmortal {
					h.visit(cs.Right, v)
				}
			}

		default:
			h.scan(ref, v)
		}
	}
	v.liveBytes += addLiveBytes
	v.traced += addLiveBytes
	v.liveCount += addLiveCount
	if isMajor {
		h.stats.BytesByKind[KindObject] += addObjBytes
		h.stats.BytesByKind[KindArray] += addArrBytes
		h.stats.BytesByKind[KindFlatASCIIString] += addStrBytes
	}
}

func (h *Heap) scanObjectVals(objRef Ref, oh *ObjectHeader, hdrSize uintptr, v *Visitor) {
	if oh.Vals == RefNull {
		return
	}
	valsAddr := h.cage.addrOf(oh.Vals)
	objAddr := h.cage.addrOf(objRef)
	if valsAddr == objAddr+hdrSize {
		// Inline property slots.
		p := h.cage.ptrAt(oh.Vals)
		n := int(oh.Valn)
		for i := 0; i < n; i++ {
			val := *(*Value)(unsafe.Add(p, uintptr(i)*ValueSize))
			v.VisitValue(val)
		}
		return
	}
	// Out-of-line PropStore: owner marks the PropStore directly (not pushed to
	// worklist) and scans its initialized slots.
	storeRef := h.cage.refOf(valsAddr - ValueArrayHdrSize)
	storeHdr := h.ValueArrayHeader(storeRef)
	if v.onVisitRef != nil {
		// Verifier mode: record storeRef as reachable and scan its slots.
		v.onVisitRef(storeRef)
	} else {
		sc := storeHdr.Flags & ColorMask
		if sc != h.liveColor && sc != ColorImmortal {
			storeHdr.Flags = (storeHdr.Flags &^ (ColorMask | FlagLogged)) | h.liveColor
			sz := h.AllocSize(storeRef)
			h.markLines(storeRef, &storeHdr.Header, sz)
			v.liveBytes += sz
			v.traced += sz
			v.liveCount++
			if v.isMajor {
				h.stats.BytesByKind[storeHdr.Kind] += sz
			}
		}
		if v.isMajor && storeHdr.IsCarded() {
			h.clearCards(storeRef, storeHdr.AllocCap)
		}
	}
	n := storeHdr.InitLen
	base := h.cage.ptrAt(oh.Vals)
	for i := uint32(0); i < n; i++ {
		val := *(*Value)(unsafe.Add(base, uintptr(i)*ValueSize))
		v.VisitValue(val)
	}
}

func externHandleAt(ptr unsafe.Pointer, hdr *Header) uint32 {
	switch {
	case hdr.Kind.IsExoticKind():
		return (*ExoticHeader)(ptr).Extern
	case hdr.Kind == KindFunction:
		return (*FunctionHeader)(ptr).Extern
	case hdr.Kind == KindExternString:
		return (*ExternStringObj)(ptr).Extern
	case hdr.Kind == KindObject && hdr.Aux16&ObjFlagHasExt != 0:
		return (*ExoticHeader)(ptr).Extern
	default:
		return 0
	}
}

func (h *Heap) externHandleOf(ref Ref, hdr *Header) uint32 {
	return externHandleAt(h.cage.ptrAt(ref), hdr)
}

func (h *Heap) scan(ref Ref, v *Visitor) {
	hdr := h.Header(ref)

	if hdr.HasExtern() {
		if handle := h.externHandleOf(ref, hdr); handle != 0 {
			if data := h.externs.get(handle); data != nil {
				if p, ok := data.(Payload); ok {
					p.TracePayload(v)
				}
			}
		}
	}

	switch hdr.Kind {
	case KindObject:
		oh := h.ObjectHeader(ref)
		if v.isMajor && oh.Aux32 != 0 {
			v.VisitRecord(RecordShape, oh.Aux32)
		}
		if oh.Aux16&ObjFlagHasExt != 0 {
			ex := h.ExoticHeader(ref)
			h.scanObjectVals(ref, &ex.ObjectHeader, ExoticHdrSize, v)
			if ex.Elems != RefNull {
				storeRef := h.cage.refOf(h.cage.addrOf(ex.Elems) - ValueArrayHdrSize)
				v.VisitRef(storeRef)
			}
		} else {
			h.scanObjectVals(ref, oh, ObjectHdrSize, v)
		}

	case KindArray:
		ah := h.ArrayHeader(ref)
		if v.isMajor && ah.Aux32 != 0 {
			v.VisitRecord(RecordShape, ah.Aux32)
		}
		h.scanObjectVals(ref, &ah.ObjectHeader, ArrayHdrSize, v)
		if ah.Elems != RefNull {
			storeRef := h.cage.refOf(h.cage.addrOf(ah.Elems) - ValueArrayHdrSize)
			v.VisitRef(storeRef)
		}

	case KindExotic:
		ex := h.ExoticHeader(ref)
		if v.isMajor && ex.Aux32 != 0 {
			v.VisitRecord(RecordShape, ex.Aux32)
		}
		h.scanObjectVals(ref, &ex.ObjectHeader, ExoticHdrSize, v)
		if ex.Elems != RefNull {
			storeRef := h.cage.refOf(h.cage.addrOf(ex.Elems) - ValueArrayHdrSize)
			v.VisitRef(storeRef)
		}

	case KindFunction:
		fn := h.FunctionHeader(ref)
		if v.isMajor {
			if fn.Aux32 != 0 {
				v.VisitRecord(RecordShape, fn.Aux32)
			}
			if fn.Template != 0 {
				v.VisitRecord(RecordTemplate, fn.Template)
			}
			if fn.CtorRoot != 0 {
				v.VisitRecord(RecordShape, fn.CtorRoot)
			}
			if fn.Realm != 0 {
				v.VisitRecord(RecordRealm, fn.Realm)
			}
		}
		capBytes := FunctionCaptureBytes(fn.FuncFlags, fn.Extra16)
		h.scanObjectVals(ref, &fn.ObjectHeader, FunctionHdrSize+uintptr(capBytes), v)
		if fn.Elems != RefNull {
			storeRef := h.cage.refOf(h.cage.addrOf(fn.Elems) - ValueArrayHdrSize)
			v.VisitRef(storeRef)
		}
		if fn.Extra != RefNull {
			v.VisitRef(fn.Extra)
		}
		capCount := int(fn.Extra16)
		base := unsafe.Add(h.cage.ptrAt(ref), FunctionHdrSize)
		if fn.FuncFlags&FuncFlagBuiltin != 0 {
			for i := 0; i < capCount; i++ {
				val := *(*Value)(unsafe.Add(base, uintptr(i)*ValueSize))
				v.VisitValue(val)
			}
		} else {
			if fn.FuncFlags&FuncFlagArrow != 0 {
				lexThis := *(*Value)(base)
				v.VisitValue(lexThis)
				base = unsafe.Add(base, ValueSize)
			}
			for i := 0; i < capCount; i++ {
				capRef := *(*Ref)(unsafe.Add(base, uintptr(i)*CaptureRefSize))
				v.VisitRef(capRef)
			}
		}

	case KindValueArray, KindPropStore:
		va := h.ValueArrayHeader(ref)
		if v.isMajor && va.IsCarded() && v.onVisitRef == nil {
			h.clearCards(ref, va.AllocCap)
		}
		base := unsafe.Add(h.cage.ptrAt(ref), ValueArrayHdrSize)
		n := va.InitLen
		for i := uint32(0); i < n; i++ {
			val := *(*Value)(unsafe.Add(base, uintptr(i)*ValueSize))
			v.VisitValue(val)
		}

	case KindCell:
		c := h.CellHeader(ref)
		if c.Aux16&CellOpen == 0 {
			v.VisitValue(c.Value)
		}

	case KindAccessor:
		acc := (*AccessorObj)(h.cage.ptrAt(ref))
		v.VisitRef(acc.Getter)
		v.VisitRef(acc.Setter)

	case KindSymbol:
		sym := (*SymbolObj)(h.cage.ptrAt(ref))
		if sym.Atom != 0 {
			v.VisitAtom(sym.Atom)
		}
		if sym.Desc != RefNull {
			v.VisitRef(sym.Desc)
		}

	case KindRecordWord:
		rw := (*RecordWordObj)(h.cage.ptrAt(ref))
		base := unsafe.Add(h.cage.ptrAt(ref), RecordWordHdrSize)
		for i := uint16(0); i < rw.Aux16; i++ {
			v.VisitValue(*(*Value)(unsafe.Add(base, uintptr(i)*ValueSize)))
		}

	case KindFuncExtra:
		fe := (*FuncExtraObj)(h.cage.ptrAt(ref))
		v.VisitRef(fe.HomeObj)
		v.VisitRef(fe.SuperCtor)
		v.VisitRef(fe.FieldInit)
		v.VisitRef(fe.WithScope)
		v.VisitRef(fe.EvalScope)
		v.VisitRef(fe.BoundTarget)
		v.VisitRef(fe.BoundArgs)
		v.VisitValue(fe.NewTarget)
		v.VisitValue(fe.BoundThis)

	case KindFlatUTF8String:
		units16 := *(*Ref)(unsafe.Add(h.cage.ptrAt(ref), StringHdrSize))
		v.VisitRef(units16)

	case KindConsString, KindThinString:
		cs := (*ConsStringObj)(h.cage.ptrAt(ref))
		v.VisitRef(cs.Left)
		v.VisitRef(cs.Right)

	case KindExternString:
		es := (*ExternStringObj)(h.cage.ptrAt(ref))
		v.VisitRef(es.Units16)

	case KindSliceString:
		ss := (*SliceStringObj)(h.cage.ptrAt(ref))
		v.VisitRef(ss.Parent)
		v.VisitRef(ss.Units16)

	case KindFlatASCIIString, KindRawArray, KindHeapBigInt, KindEphemeronTable:
		// Leaves or handled by ephemeron loop.

	default:
		if hdr.Kind.IsExoticKind() {
			ex := h.ExoticHeader(ref)
			if v.isMajor && ex.Aux32 != 0 {
				v.VisitRecord(RecordShape, ex.Aux32)
			}
			h.scanObjectVals(ref, &ex.ObjectHeader, ExoticHdrSize, v)
			if ex.Elems != RefNull {
				storeRef := h.cage.refOf(h.cage.addrOf(ex.Elems) - ValueArrayHdrSize)
				v.VisitRef(storeRef)
			}
			return
		}
		if h.TraceCustom != nil {
			h.TraceCustom(ref, hdr.Kind, v)
		}
	}
}

func (h *Heap) scanCardedValueArray(store Ref, v *Visitor) {
	va := h.ValueArrayHeader(store)
	initLen := va.InitLen
	if initLen == 0 {
		return
	}
	cards := h.cardBytes(store, va.AllocCap)
	base := unsafe.Add(h.cage.ptrAt(store), ValueArrayHdrSize)
	for byteIdx, b := range cards {
		if b == 0 {
			continue
		}
		for bit := uint32(0); bit < 8; bit++ {
			if b&(1<<bit) == 0 {
				continue
			}
			cardIdx := uint32(byteIdx)*8 + bit
			start := cardIdx << CardShift
			if start >= initLen {
				return
			}
			h.stats.CardsScanned++
			end := start + CardSlots
			if end > initLen {
				end = initLen
			}
			for i := start; i < end; i++ {
				val := *(*Value)(unsafe.Add(base, uintptr(i)*ValueSize))
				v.VisitValue(val)
			}
		}
	}
}

func (h *Heap) processEphemerons(v *Visitor, remEphemerons []Ref) {
	// Loop to fixed point: whenever a live key reveals a newly marked value,
	// drain the worklist and re-check ephemeron tables until no new edges fire.
	for {
		beforeWork := len(h.worklist)
		beforeEph := len(h.ephemerons)
		discovered := false

		// 1. Newly marked tables (all pairs [0, InitLen/2)).
		for _, tbl := range h.ephemerons {
			if h.scanEphemeronAllPairs(tbl, v) {
				discovered = true
			}
		}
		// 2. Old tables from remSet during minor GC (dirty cards if carded, else all pairs).
		for _, tbl := range remEphemerons {
			if h.Header(tbl).IsCarded() {
				if h.scanEphemeronDirtyCards(tbl, v) {
					discovered = true
				}
			} else {
				if h.scanEphemeronAllPairs(tbl, v) {
					discovered = true
				}
			}
		}

		if !discovered && len(h.worklist) == beforeWork && len(h.ephemerons) == beforeEph {
			break
		}
		h.drainWorklist(v)
	}
}

func (h *Heap) scanEphemeronAllPairs(tbl Ref, v *Visitor) bool {
	va := h.ValueArrayHeader(tbl)
	pairs := va.InitLen / 2
	base := unsafe.Add(h.cage.ptrAt(tbl), ValueArrayHdrSize)
	progressed := false
	isLive := h.IsLive
	if v.isMajor {
		isLive = h.isLiveMajor
	}
	for i := uint32(0); i < pairs; i++ {
		k := *(*Value)(unsafe.Add(base, uintptr(2*i)*ValueSize))
		if !k.IsHeapRef() {
			continue
		}
		if isLive(k.Ref()) {
			val := *(*Value)(unsafe.Add(base, uintptr(2*i+1)*ValueSize))
			if val.IsHeapRef() && !isLive(val.Ref()) {
				v.VisitRef(val.Ref())
				progressed = true
			}
		}
	}
	return progressed
}

func (h *Heap) scanEphemeronDirtyCards(tbl Ref, v *Visitor) bool {
	va := h.ValueArrayHeader(tbl)
	initLen := va.InitLen &^ 1
	if initLen == 0 {
		return false
	}
	cards := h.cardBytes(tbl, va.AllocCap)
	base := unsafe.Add(h.cage.ptrAt(tbl), ValueArrayHdrSize)
	progressed := false
	for byteIdx, b := range cards {
		if b == 0 {
			continue
		}
		for bit := uint32(0); bit < 8; bit++ {
			if b&(1<<bit) == 0 {
				continue
			}
			cardIdx := uint32(byteIdx)*8 + bit
			start := cardIdx << CardShift
			if start >= initLen {
				return progressed
			}
			h.stats.CardsScanned++
			end := start + CardSlots
			if end > initLen {
				end = initLen
			}
			// CardSlots (64) is even, so every (2*i, 2*i+1) pair stays within one card.
			for slot := start; slot+1 < end; slot += 2 {
				k := *(*Value)(unsafe.Add(base, uintptr(slot)*ValueSize))
				if !k.IsHeapRef() {
					continue
				}
				if h.IsLive(k.Ref()) {
					val := *(*Value)(unsafe.Add(base, uintptr(slot+1)*ValueSize))
					if val.IsHeapRef() && !h.IsLive(val.Ref()) {
						v.VisitRef(val.Ref())
						progressed = true
					}
				}
			}
		}
	}
	return progressed
}

func (h *Heap) clearDeadEphemerons(tables []Ref, dirtyOnly bool, isLive func(Ref) bool) {
	for _, tbl := range tables {
		va := h.ValueArrayHeader(tbl)
		initLen := va.InitLen &^ 1
		if initLen == 0 {
			continue
		}
		base := unsafe.Add(h.cage.ptrAt(tbl), ValueArrayHdrSize)
		if dirtyOnly && va.IsCarded() {
			cards := h.cardBytes(tbl, va.AllocCap)
			for byteIdx, b := range cards {
				if b == 0 {
					continue
				}
				for bit := uint32(0); bit < 8; bit++ {
					if b&(1<<bit) == 0 {
						continue
					}
					cardIdx := uint32(byteIdx)*8 + bit
					start := cardIdx << CardShift
					if start >= initLen {
						break
					}
					end := start + CardSlots
					if end > initLen {
						end = initLen
					}
					for slot := start; slot+1 < end; slot += 2 {
						kp := (*Value)(unsafe.Add(base, uintptr(slot)*ValueSize))
						if kp.IsHeapRef() && !isLive(kp.Ref()) {
							*kp = DeletedKey
							*(*Value)(unsafe.Add(base, uintptr(slot+1)*ValueSize)) = DeletedKey
						}
					}
				}
			}
			continue
		}
		for slot := uint32(0); slot+1 < initLen; slot += 2 {
			kp := (*Value)(unsafe.Add(base, uintptr(slot)*ValueSize))
			if kp.IsHeapRef() && !isLive(kp.Ref()) {
				*kp = DeletedKey
				*(*Value)(unsafe.Add(base, uintptr(slot+1)*ValueSize)) = DeletedKey
			}
		}
	}
}

// CollectMinor runs the sticky-mark minor collection in the exact 5-step order
// specified by docs/engine-heap-design.md ("Collector").
func (h *Heap) CollectMinor() {
	if h.busy {
		panic("heap: recursive collection")
	}
	h.reconcileConsumed()

	// Step 0: remembered-set overflow upgrades cleanly to a full major GC (H-31).
	if h.remSetOverflow {
		h.stats.RemSetOverflowMajors++
		h.CollectMajor()
		return
	}
	// On high-survival workloads where adaptive minorTrigger has grown above
	// MinorTrigger (and no explicit MemoryLimit/VerifyMinor/Stress/observer is
	// active), upgrade straight to CollectMajor when bytesInUse is already
	// expected to trip the major threshold, avoiding a wasted minor trace.
	if h.cfg.MemoryLimit == 0 && !h.cfg.VerifyMinor && !h.cfg.Stress && h.OnAfterMinor == nil && h.minorTrigger > h.cfg.MinorTrigger {
		threshold := h.lastMajorInUse * 2
		if threshold < h.cfg.MajorMinBytes {
			threshold = h.cfg.MajorMinBytes
		}
		estInUse := h.occupiedLineBytes + h.smallAllocSinceGC + h.largeObjectBytes + h.externs.goBytes + h.externs.nonGoBytes
		if estInUse >= threshold {
			h.CollectMajor()
			return
		}
	}

	h.busy = true
	startTime := time.Now()

	h.worklist = h.worklist[:0]
	h.ephemerons = h.ephemerons[:0]
	var remEphemerons []Ref

	v := &Visitor{h: h, isMajor: false}

	// Step 1: clear stale stack/handle slots (S1), drain queued host-root
	// cleanups, trace strong roots and remembered old owners; drain worklist.
	h.DrainHostRootCleanups()
	for _, st := range h.stacks {
		st.prepareAndTrace(v, true)
	}
	h.prepareAndTraceHandles(v, true)
	h.traceHostRoots(v)
	for i := 0; i < h.tempRootLen; i++ {
		v.VisitRef(h.tempRoots[i])
	}
	if h.TraceRoots != nil {
		h.TraceRoots(v)
	}
	h.traceNewTracedRefsMinor(v)
	h.traceTouchedRecordsMinor(v)
	for _, owner := range h.remSet {
		h.stats.RememberedOwnersScan++
		if h.OnRememberedScan != nil {
			h.OnRememberedScan(owner)
		}
		hdr := h.Header(owner)
		switch {
		case hdr.Kind == KindEphemeronTable:
			remEphemerons = append(remEphemerons, owner)
		case (hdr.Kind == KindValueArray || hdr.Kind == KindPropStore) && hdr.IsCarded():
			h.scanCardedValueArray(owner, v)
		default:
			h.scan(owner, v)
		}
	}
	h.drainWorklist(v)

	// Step 2 & 3: ephemeron fixed-point loop.
	if len(h.ephemerons) > 0 || len(remEphemerons) > 0 {
		h.processEphemerons(v, remEphemerons)
	}

	// Step 4: run minor-GC verifier BEFORE clearing weak entries (H-25),
	// then clear dead weak entries.
	if h.cfg.VerifyMinor {
		h.VerifyMinor()
	}
	h.clearDeadEphemerons(h.ephemerons, false, h.IsLive)
	h.clearDeadEphemerons(remEphemerons, true, h.IsLive)
	h.sweepTouchedRecordsMinor()
	h.clearNewTracedRefs()
	for _, fn := range h.weakSweepers {
		fn(false, h.IsLive)
	}
	if h.TraceWeak != nil {
		h.TraceWeak(false, h.IsLive)
	}

	// Step 5a: release dead young externs & young LOS; promote live to old lists.
	for _, ref := range h.youngExterns {
		if h.IsLive(ref) {
			h.oldExterns = append(h.oldExterns, ref)
		} else {
			if handle := h.externHandleOf(ref, h.Header(ref)); handle != 0 {
				h.externs.release(handle)
			}
		}
	}
	h.youngExterns = h.youngExterns[:0]

	keepWarmLOS := h.cfg.MemoryLimit == 0 && !h.cfg.Stress && !h.cfg.Poison
	for _, e := range h.youngLOS {
		if h.IsLive(e.ref) {
			h.oldLOS = append(h.oldLOS, e)
		} else {
			h.largeObjectBytes -= e.allocSz
			h.cage.freeLOSSpan(e.ref, e.mem, e.raw, keepWarmLOS)
		}
	}
	h.youngLOS = h.youngLOS[:0]

	// Step 5b: drain remembered set, clear scanned cards, and rearm FlagLogged = 0.
	for _, owner := range h.remSet {
		hdr := h.Header(owner)
		hdr.Flags &^= FlagLogged
		if hdr.IsCarded() {
			h.clearCards(owner, h.ValueArrayHeader(owner).AllocCap)
		}
	}
	h.remSet = h.remSet[:0]

	// Step 5c: detach bump/overflow cursors and sweep ONLY usedSinceGCBlocks.
	h.curBlock = nil
	h.cursor = 0
	h.limit = 0
	h.blockEnd = 0
	h.cursorAtReconcile = 0
	if h.ovBlock != nil {
		h.ovBlock.inOverflow = false
		h.ovBlock = nil
		h.ovCursor = 0
		h.ovBlockEnd = 0
	}

	poison := h.cfg.Stress || h.cfg.Poison
	decommittedAny := false
	// Keep one minor-trigger's worth of empty blocks committed across minor
	// cycles to avoid mprotect/MADV_DONTNEED + kernel page-fault thrashing.
	warmFreeLimit := int(h.minorTrigger / BlockSize)
	if warmFreeLimit < ChunkSize/BlockSize {
		warmFreeLimit = ChunkSize / BlockSize
	}
	for _, blk := range h.usedSinceGCBlocks {
		blk.usedSinceGC = false
		blk.inOverflow = false
		oldMarked := blk.markedLines
		marked, _ := blk.sweepLines(h.lineSize, h.firstLine, h.numLines, h.cfg.PaperMarking, poison)
		blk.markedLines = marked
		h.occupiedLineBytes -= uint64(oldMarked) * uint64(h.lineSize)
		h.occupiedLineBytes += uint64(marked) * uint64(h.lineSize)

		switch blk.state {
		case blockFree:
			blk.chunk.usedBlks--
			if blk.chunk.usedBlks == 0 && len(h.freeBlocks) >= warmFreeLimit {
				if h.cage.decommitChunk(blk.chunk) {
					decommittedAny = true
				} else {
					h.freeBlocks = append(h.freeBlocks, blk)
				}
			} else {
				h.freeBlocks = append(h.freeBlocks, blk)
			}
		case blockRecyclable:
			h.recyclableBlocks = append(h.recyclableBlocks, blk)
		default:
			h.fullBlocks = append(h.fullBlocks, blk)
		}
	}
	h.usedSinceGCBlocks = h.usedSinceGCBlocks[:0]

	if decommittedAny {
		h.pruneFreeBlocksFromDecommitted()
	}

	// Step 5d: reset cycle accounting, adapt minorTrigger on high-survival
	// workloads (when no explicit MemoryLimit is set), update stats, reconcile limits.
	allocThisMinor := h.allocSinceMinor
	if h.cfg.MemoryLimit == 0 && h.cfg.MinorTrigger > 0 && allocThisMinor > 0 {
		if v.liveBytes*2 >= allocThisMinor {
			// High survival (>=50%, e.g. anti-generational Splay): grow minor
			// trigger up to the live working set (capped at 128 MiB) so we
			// upgrade straight to major GC instead of running wasted high-
			// survival minor cycles before every major collection.
			next := h.minorTrigger * 2
			capBytes := h.lastMajorInUse
			if capBytes < h.cfg.MinorTrigger {
				capBytes = h.cfg.MinorTrigger
			}
			const maxAdaptiveMinor = 128 << 20
			if capBytes > maxAdaptiveMinor {
				capBytes = maxAdaptiveMinor
			}
			if next > capBytes {
				next = capBytes
			}
			if next > h.minorTrigger {
				h.minorTrigger = next
			}
		} else if v.liveBytes*4 < allocThisMinor {
			// Generational workload (<25% survival): keep nursery small for L2 cache.
			h.minorTrigger = h.cfg.MinorTrigger
		}
	}
	h.smallAllocSinceGC = 0
	h.allocSinceMinor = 0
	h.gcDue = false
	h.stats.MinorGCs++
	h.stats.BytesTracedMinor += v.traced
	h.stats.MinorSurvivorBytes += v.liveBytes
	pause := uint64(time.Since(startTime).Nanoseconds())
	h.stats.TotalPauseNs += pause
	if pause > h.stats.MaxMinorPauseNs {
		h.stats.MaxMinorPauseNs = pause
	}
	h.busy = false
	h.reconcileLimit()

	// Reset the fruitless limit-GC counter whenever ANY major collection leaves
	// at least 1/32 of the limit free (Rule 4 of "Values a host has dropped").
	if h.cfg.MemoryLimit > 0 {
		headroom := h.cfg.MemoryLimit / 32
		if headroom == 0 {
			headroom = 1
		}
		if charged := h.chargedBytes(); charged < h.cfg.MemoryLimit && h.cfg.MemoryLimit-charged >= headroom {
			h.fruitlessLimitGCs = 0
		}
	}
	h.maybeScheduleBackgroundGoGC()

	if h.cfg.VerifyHeap {
		h.VerifyHeap()
	}
	if h.OnAfterMinor != nil {
		h.OnAfterMinor(h.MemoryStats())
	}

	// Check major growth trigger: bytesInUse >= max(2*lastMajorInUse, MajorMinBytes) (H-46).
	bytesInUse := h.occupiedLineBytes + h.largeObjectBytes + h.externs.goBytes + h.externs.nonGoBytes
	threshold := h.lastMajorInUse * 2
	if threshold < h.cfg.MajorMinBytes {
		threshold = h.cfg.MajorMinBytes
	}
	if bytesInUse >= threshold {
		h.CollectMajor()
	}
}

// CollectMajor runs a full alternating-color major collection across all blocks,
// LOS spans, and external payloads (H-24).
func (h *Heap) CollectMajor() {
	if h.busy {
		panic("heap: recursive collection")
	}
	h.reconcileConsumed()
	h.busy = true
	startTime := time.Now()

	// Detach active bump/overflow cursors.
	h.curBlock = nil
	h.cursor = 0
	h.limit = 0
	h.blockEnd = 0
	h.cursorAtReconcile = 0
	if h.ovBlock != nil {
		h.ovBlock.inOverflow = false
		h.ovBlock = nil
		h.ovCursor = 0
		h.ovBlockEnd = 0
	}

	// Clear line maps across every committed chunk.
	for _, ch := range h.cage.chunks {
		if !ch.committed {
			continue
		}
		for _, blk := range ch.blocks {
			blk.clearLineMarks(h.numLines)
			blk.markedLines = 0
			blk.usedSinceGC = false
			blk.inOverflow = false
		}
	}

	// Clear remembered set and any dirty cards recorded on remembered owners.
	for _, owner := range h.remSet {
		hdr := h.Header(owner)
		hdr.Flags &^= FlagLogged
		if hdr.IsCarded() {
			h.clearCards(owner, h.ValueArrayHeader(owner).AllocCap)
		}
	}
	h.remSet = h.remSet[:0]

	// Flip liveColor so every non-immortal object starts unmarked in O(1) (H-24).
	if h.liveColor == ColorOldA {
		h.liveColor = ColorOldB
	} else {
		h.liveColor = ColorOldA
	}

	h.worklist = h.worklist[:0]
	h.recordWorklist = h.recordWorklist[:0]
	h.ephemerons = h.ephemerons[:0]
	h.recordMarkGen++
	if h.recordMarkGen == 0 {
		h.recordMarkGen = 1
	}
	h.recordMajorActive = true
	h.beginTracedRefsMajor()
	h.stats.BytesByKind = [256]uint64{}
	if h.OnMajorStart != nil {
		h.OnMajorStart()
	}

	v := &Visitor{h: h, isMajor: true}
	h.DrainHostRootCleanups()
	for _, st := range h.stacks {
		st.prepareAndTrace(v, true)
	}
	h.prepareAndTraceHandles(v, true)
	h.traceHostRoots(v)
	for i := 0; i < h.tempRootLen; i++ {
		v.VisitRef(h.tempRoots[i])
	}
	for i := 0; i < h.tempRecordLen; i++ {
		rr := h.tempRecords[i]
		v.VisitRecord(rr.table, rr.id)
	}
	if h.TraceRoots != nil {
		h.TraceRoots(v)
	}
	h.drainWorklist(v)

	if len(h.ephemerons) > 0 {
		h.processEphemerons(v, nil)
	}

	// Weak clearing after fixed point.
	h.clearDeadEphemerons(h.ephemerons, false, h.isLiveMajor)
	h.sweepRecordsMajor()
	h.sweepTracedRefsMajor()
	for _, fn := range h.weakSweepers {
		fn(true, h.isLiveMajor)
	}
	if h.TraceWeak != nil {
		h.TraceWeak(true, h.isLiveMajor)
	}
	h.recordMajorActive = false

	// Release dead externs across both young and old lists.
	liveExterns := h.oldExterns[:0]
	for _, ref := range h.oldExterns {
		if h.isLiveMajor(ref) {
			liveExterns = append(liveExterns, ref)
		} else if handle := h.externHandleOf(ref, h.Header(ref)); handle != 0 {
			h.externs.release(handle)
		}
	}
	for _, ref := range h.youngExterns {
		if h.isLiveMajor(ref) {
			liveExterns = append(liveExterns, ref)
		} else if handle := h.externHandleOf(ref, h.Header(ref)); handle != 0 {
			h.externs.release(handle)
		}
	}
	h.oldExterns = liveExterns
	h.youngExterns = h.youngExterns[:0]

	// Release dead LOS spans across both young and old lists and flush warm LOS cache.
	liveLOS := h.oldLOS[:0]
	for _, e := range h.oldLOS {
		if h.isLiveMajor(e.ref) {
			liveLOS = append(liveLOS, e)
		} else {
			h.largeObjectBytes -= e.allocSz
			h.cage.freeLOSSpan(e.ref, e.mem, e.raw, false)
		}
	}
	for _, e := range h.youngLOS {
		if h.isLiveMajor(e.ref) {
			liveLOS = append(liveLOS, e)
		} else {
			h.largeObjectBytes -= e.allocSz
			h.cage.freeLOSSpan(e.ref, e.mem, e.raw, false)
		}
	}
	h.cage.flushWarmLOSSpans()
	h.oldLOS = liveLOS
	h.youngLOS = h.youngLOS[:0]

	// Sweep all blocks across all committed chunks and decommit empty chunks.
	h.freeBlocks = h.freeBlocks[:0]
	h.recyclableBlocks = h.recyclableBlocks[:0]
	h.fullBlocks = h.fullBlocks[:0]
	h.usedSinceGCBlocks = h.usedSinceGCBlocks[:0]
	h.occupiedLineBytes = 0

	poison := h.cfg.Stress || h.cfg.Poison
	// Keep a warm reserve of empty blocks committed across major cycles when
	// no explicit MemoryLimit is set, sized to the next cycle's headroom
	// (2*liveBytes, capped at 128 MiB) so steady-state allocation workloads
	// (e.g. Splay) do not thrash mprotect/madvise and kernel page faults.
	warmFreeLimit := 0
	if h.cfg.MemoryLimit == 0 {
		warmFreeLimit = int(h.minorTrigger / BlockSize)
		if liveBlks := int((v.liveBytes * 2) / BlockSize); liveBlks > warmFreeLimit {
			warmFreeLimit = liveBlks
		}
		const maxWarmBlks = (128 << 20) / BlockSize
		if warmFreeLimit > maxWarmBlks {
			warmFreeLimit = maxWarmBlks
		}
		if warmFreeLimit < ChunkSize/BlockSize {
			warmFreeLimit = ChunkSize / BlockSize
		}
	}
	// Snapshot chunk slice because 32-bit decommitChunk removes unmapped chunks.
	chunks := make([]*cageChunk, len(h.cage.chunks))
	copy(chunks, h.cage.chunks)

	for _, ch := range chunks {
		if !ch.committed {
			continue
		}
		ch.usedBlks = 0
		for _, blk := range ch.blocks {
			marked, _ := blk.sweepLines(h.lineSize, h.firstLine, h.numLines, h.cfg.PaperMarking, poison)
			blk.markedLines = marked
			if marked == 0 {
				blk.state = blockFree
				continue
			}
			ch.usedBlks++
			h.occupiedLineBytes += uint64(marked) * uint64(h.lineSize)
			if blk.state == blockRecyclable {
				h.recyclableBlocks = append(h.recyclableBlocks, blk)
			} else {
				h.fullBlocks = append(h.fullBlocks, blk)
			}
		}
		if ch.usedBlks == 0 {
			if len(h.freeBlocks) < warmFreeLimit || !h.cage.decommitChunk(ch) {
				h.freeBlocks = append(h.freeBlocks, ch.blocks...)
			}
		} else {
			for _, blk := range ch.blocks {
				if blk.state == blockFree {
					h.freeBlocks = append(h.freeBlocks, blk)
				}
			}
		}
	}

	h.lastMajorLiveBytes = v.liveBytes
	h.stats.LastMajorLiveCount = v.liveCount
	h.lastMajorInUse = h.occupiedLineBytes + h.largeObjectBytes + h.externs.goBytes + h.externs.nonGoBytes
	h.smallAllocSinceGC = 0
	h.allocSinceMinor = 0
	h.remSetOverflow = false
	h.gcDue = false
	h.majorDue = false
	h.stats.MajorGCs++
	h.stats.BytesTracedMajor += v.traced
	pause := uint64(time.Since(startTime).Nanoseconds())
	h.stats.TotalPauseNs += pause
	if pause > h.stats.MaxMajorPauseNs {
		h.stats.MaxMajorPauseNs = pause
	}
	h.busy = false
	h.reconcileLimit()

	// Reset the fruitless limit-GC counter whenever ANY major collection leaves
	// at least 1/32 of the limit free (Rule 4 of "Values a host has dropped").
	if h.cfg.MemoryLimit > 0 {
		headroom := h.cfg.MemoryLimit / 32
		if headroom == 0 {
			headroom = 1
		}
		if charged := h.chargedBytes(); charged < h.cfg.MemoryLimit && h.cfg.MemoryLimit-charged >= headroom {
			h.fruitlessLimitGCs = 0
		}
	}
	h.maybeScheduleBackgroundGoGC()

	if h.cfg.VerifyHeap {
		h.VerifyHeap()
	}
	if h.OnAfterMajor != nil {
		h.OnAfterMajor(h.MemoryStats())
	}
}

func (h *Heap) pruneFreeBlocksFromDecommitted() {
	w := 0
	for _, blk := range h.freeBlocks {
		if blk.chunk.committed {
			h.freeBlocks[w] = blk
			w++
		}
	}
	clear(h.freeBlocks[w:])
	h.freeBlocks = h.freeBlocks[:w]
}
