package heap

import (
	"fmt"
	"runtime"
	"unicode/utf8"
	"unsafe"
)

// AllocFlatASCIIBytes allocates a FlatASCIIString of n bytes in the heap and
// returns its Ref and a writable slice over its inline byte payload.
func (h *Heap) AllocFlatASCIIBytes(n int) (Ref, []byte, error) {
	if n == 0 {
		return h.ImmortalRefs().EmptyString, nil, nil
	}
	sz := alignUp64(uint64(StringHdrSize)+uint64(n), 8)
	ref, err := h.AllocDynamic(sz, KindFlatASCIIString)
	if err != nil {
		return RefNull, nil, err
	}
	ptr := h.cage.ptrAt(ref)
	sh := (*StringHeader)(ptr)
	sh.Aux16 = StrFlagASCII
	sh.Aux32 = 0
	sh.Length = uint32(n)
	sh.ByteLen = uint32(n)
	buf := unsafe.Slice((*byte)(unsafe.Add(ptr, StringHdrSize)), n)
	return ref, buf, nil
}

// FinishFlatUTF8 updates Length and flags on a FlatUTF8String allocated via
// AllocFlatUTF8Bytes after its byte payload has been populated.
func (h *Heap) FinishFlatUTF8(ref Ref, utf16Len uint32, flags uint16) {
	sh := (*StringHeader)(h.cage.ptrAt(ref))
	sh.Length = utf16Len
	sh.Aux16 = flags &^ StrFlagASCII
}

// AllocConsStringFlags allocates a KindConsString with explicit header flags.
func (h *Heap) AllocConsStringFlags(left, right Ref, utf16Len, byteLen uint32, flags uint16) (Ref, error) {
	mark := h.pushTempRoot(left)
	h.pushTempRoot(right)
	ref, err := h.AllocImmix(ConsStringSize, KindConsString)
	h.popTempRoots(mark)
	if err != nil {
		return RefNull, err
	}
	cs := (*ConsStringObj)(h.cage.ptrAt(ref))
	cs.Aux16 = flags
	cs.Length = utf16Len
	cs.ByteLen = byteLen
	cs.Left = left
	cs.Right = right
	return ref, nil
}

// AllocFlatUTF8Bytes allocates a FlatUTF8String of byteLen bytes in the heap
// and returns its Ref and a writable slice over its inline byte payload.
func (h *Heap) AllocFlatUTF8Bytes(byteLen int, utf16Len uint32, flags uint16) (Ref, []byte, error) {
	if byteLen == 0 {
		return h.ImmortalRefs().EmptyString, nil, nil
	}
	sz := alignUp64(uint64(FlatUTF8DataOffset)+uint64(byteLen), 8)
	ref, err := h.AllocDynamic(sz, KindFlatUTF8String)
	if err != nil {
		return RefNull, nil, err
	}
	ptr := h.cage.ptrAt(ref)
	sh := (*StringHeader)(ptr)
	sh.Aux16 = flags &^ StrFlagASCII
	sh.Aux32 = 0
	sh.Length = utf16Len
	sh.ByteLen = uint32(byteLen)
	*(*Ref)(unsafe.Add(ptr, StringHdrSize)) = RefNull // units16
	buf := unsafe.Slice((*byte)(unsafe.Add(ptr, FlatUTF8DataOffset)), byteLen)
	return ref, buf, nil
}

// AllocSliceString creates a substring of parent at [byteOff : byteOff+byteLen]
// (unitOff, unitLen). It creates a 32-byte KindSliceString only when
// byteLen >= 64 and the root parent is at most 4x byteLen
// (docs/engine-heap-design.md, TestHeapSliceRetentionRatio); otherwise it copies
// the bytes into a fresh flat string (or returns an immortal for <= 1 ASCII byte).
func (h *Heap) AllocSliceString(parent Ref, byteOff, byteLen, unitOff, unitLen uint32, flags uint16) (Ref, error) {
	if byteLen == 0 {
		return h.ImmortalRefs().EmptyString, nil
	}
	// Unwrap ThinString and SliceString so Parent is always flat or external.
	for {
		ptr := h.cage.ptrAt(parent)
		hdr := (*Header)(ptr)
		if hdr.Kind == KindThinString {
			parent = (*ConsStringObj)(ptr).Left
			continue
		}
		if hdr.Kind == KindSliceString {
			ss := (*SliceStringObj)(ptr)
			byteOff += ss.ByteOffset
			unitOff += ss.UnitOffset
			parent = ss.Parent
			continue
		}
		break
	}
	view, ok := h.StringFlatView(parent)
	if !ok {
		flat, err := h.FlattenString(parent)
		if err != nil {
			return RefNull, err
		}
		parent = flat
		view, _ = h.StringFlatView(parent)
	}
	sub := view[byteOff : byteOff+byteLen]
	if byteLen == 1 && sub[0] < 0x80 {
		return h.ImmortalRefs().Chars[sub[0]], nil
	}
	if flags&StrFlagASCII == 0 && unitLen == 1 {
		if r, sz := utf8.DecodeRuneInString(sub); sz == len(sub) && r >= 0x80 && r <= 0xFF {
			return h.ImmortalRefs().Chars[r], nil
		}
	}
	parentBytes := (*StringHeader)(h.cage.ptrAt(parent)).ByteLen
	if byteLen >= 64 && uint64(parentBytes) <= 4*uint64(byteLen) {
		mark := h.pushTempRoot(parent)
		ref, err := h.AllocImmix(SliceStringSize, KindSliceString)
		h.popTempRoots(mark)
		if err != nil {
			return RefNull, err
		}
		ss := (*SliceStringObj)(h.cage.ptrAt(ref))
		ss.Aux16 = flags
		ss.Aux32 = 0
		ss.Length = unitLen
		ss.ByteLen = byteLen
		ss.Parent = parent
		ss.Units16 = RefNull
		ss.ByteOffset = byteOff
		ss.UnitOffset = unitOff
		return ref, nil
	}
	// Short slice or oversized parent: copy into a fresh flat string.
	// Pin parent across the allocation so GC cannot reclaim parent before
	// sub (a zero-copy view into parent's storage) is copied.
	mark := h.pushTempRoot(parent)
	if flags&StrFlagASCII != 0 {
		ref, err := h.AllocFlatASCIIString(sub)
		h.popTempRoots(mark)
		return ref, err
	}
	ref, buf, err := h.AllocFlatUTF8Bytes(int(byteLen), unitLen, flags)
	h.popTempRoots(mark)
	if err != nil {
		return RefNull, err
	}
	copy(buf, sub)
	return ref, nil
}

// StringMeta returns a string's UTF-16 code-unit length, WTF-8 byte length,
// and header flags in one header read.
func (h *Heap) StringMeta(ref Ref) (utf16Len, byteLen uint32, flags uint16) {
	sh := (*StringHeader)(h.cage.ptrAt(ref))
	return sh.Length, sh.ByteLen, sh.Aux16
}

// StringKind returns the underlying string Kind (unwrapping KindThinString).
func (h *Heap) StringKind(ref Ref) Kind {
	for {
		ptr := h.cage.ptrAt(ref)
		k := (*Header)(ptr).Kind
		if k == KindThinString {
			ref = (*ConsStringObj)(ptr).Left
			continue
		}
		return k
	}
}

// StringConsParts returns (Left, Right) of a KindConsString (unwrapping ThinString).
func (h *Heap) StringConsParts(ref Ref) (left, right Ref) {
	for {
		ptr := h.cage.ptrAt(ref)
		k := (*Header)(ptr).Kind
		if k == KindThinString {
			ref = (*ConsStringObj)(ptr).Left
			continue
		}
		if k == KindConsString {
			cs := (*ConsStringObj)(ptr)
			return cs.Left, cs.Right
		}
		return RefNull, RefNull
	}
}

// StringRootRef unwraps ThinString and SliceString forwarding pointers to
// return the underlying flat or external string Ref.
func (h *Heap) StringRootRef(ref Ref) Ref {
	for ref != RefNull {
		ptr := h.cage.ptrAt(ref)
		switch (*Header)(ptr).Kind {
		case KindThinString:
			ref = (*ConsStringObj)(ptr).Left
		case KindSliceString:
			ref = (*SliceStringObj)(ptr).Parent
		default:
			return ref
		}
	}
	return RefNull
}

// StringSliceParent reports whether ref is a KindSliceString and returns its Parent.
func (h *Heap) StringSliceParent(ref Ref) (Ref, bool) {
	ptr := h.cage.ptrAt(ref)
	if (*Header)(ptr).Kind != KindSliceString {
		return RefNull, false
	}
	return (*SliceStringObj)(ptr).Parent, true
}

// StringFlatASCII returns a zero-copy Go string view of ref if ref is a
// KindFlatASCIIString (the common fast path when poison/stress checks are off).
func (h *Heap) StringFlatASCII(ref Ref) (string, bool) {
	if h.cfg.Poison || h.cfg.Stress {
		return "", false
	}
	ptr := h.cage.ptrAt(ref)
	if (*Header)(ptr).Kind != KindFlatASCIIString {
		return "", false
	}
	n := (*StringHeader)(ptr).ByteLen
	if n == 0 {
		return "", true
	}
	return unsafe.String((*byte)(unsafe.Add(ptr, StringHdrSize)), n), true
}

// StringFlatView returns a zero-copy Go string view of ref's bytes if ref is
// flat, a slice, external, or a ThinString pointing to one; returns ("", false)
// if ref is an unflattened ConsString.
func (h *Heap) StringFlatView(ref Ref) (string, bool) {
	if !h.cfg.Poison && !h.cfg.Stress {
		ptr := h.cage.ptrAt(ref)
		if (*Header)(ptr).Kind == KindFlatASCIIString {
			n := (*StringHeader)(ptr).ByteLen
			if n == 0 {
				return "", true
			}
			return unsafe.String((*byte)(unsafe.Add(ptr, StringHdrSize)), n), true
		}
	}
	return h.stringFlatViewSlow(ref)
}

//go:noinline
func (h *Heap) stringFlatViewSlow(ref Ref) (string, bool) {
	for {
		ptr := h.cage.ptrAt(ref)
		if (h.cfg.Poison || h.cfg.Stress) && *(*uint64)(ptr) == poisonWord {
			panic(fmt.Sprintf("heap: StringFlatView on poisoned ref %#x (dangling string reference)", ref))
		}
		hdr := (*Header)(ptr)
		switch hdr.Kind {
		case KindFlatASCIIString:
			sh := (*StringHeader)(ptr)
			if sh.ByteLen == 0 {
				return "", true
			}
			return unsafe.String((*byte)(unsafe.Add(ptr, StringHdrSize)), sh.ByteLen), true
		case KindFlatUTF8String:
			sh := (*StringHeader)(ptr)
			if sh.ByteLen == 0 {
				return "", true
			}
			return unsafe.String((*byte)(unsafe.Add(ptr, FlatUTF8DataOffset)), sh.ByteLen), true
		case KindExternString:
			es := (*ExternStringObj)(ptr)
			switch d := h.externs.get(es.Extern).(type) {
			case string:
				return d, true
			case []byte:
				if es.ByteLen == 0 {
					return "", true
				}
				return unsafe.String(unsafe.SliceData(d), es.ByteLen), true
			}
			return "", true
		case KindSliceString:
			ss := (*SliceStringObj)(ptr)
			pv, ok := h.StringFlatView(ss.Parent)
			if !ok {
				return "", false
			}
			return pv[ss.ByteOffset : ss.ByteOffset+ss.ByteLen], true
		case KindThinString:
			ref = (*ConsStringObj)(ptr).Left
		default:
			return "", false
		}
	}
}

// FlattenAndView flattens ref if needed and returns the flat Ref and its zero-copy view.
func (h *Heap) FlattenAndView(ref Ref) (Ref, string, error) {
	if s, ok := h.StringFlatView(ref); ok {
		return ref, s, nil
	}
	flat, err := h.FlattenString(ref)
	if err != nil {
		return RefNull, "", err
	}
	s, _ := h.StringFlatView(flat)
	return flat, s, nil
}

// AllocFlatUTF8String allocates a canonical WTF-8 FlatUTF8String in the heap
// (24-byte header with units16 Ref at +16 + byte payload at +24).
func (h *Heap) AllocFlatUTF8String(utf8Bytes []byte, utf16Len uint32, flags uint16) (Ref, error) {
	sz := alignUp64(uint64(FlatUTF8DataOffset)+uint64(len(utf8Bytes)), 8)
	ref, err := h.AllocDynamic(sz, KindFlatUTF8String)
	if err != nil {
		return RefNull, err
	}
	ptr := h.cage.ptrAt(ref)
	sh := (*StringHeader)(ptr)
	sh.Aux16 = flags &^ StrFlagASCII
	sh.Aux32 = 0
	sh.Length = utf16Len
	sh.ByteLen = uint32(len(utf8Bytes))
	*(*Ref)(unsafe.Add(ptr, StringHdrSize)) = RefNull // units16
	if len(utf8Bytes) > 0 {
		copy(unsafe.Slice((*byte)(unsafe.Add(ptr, FlatUTF8DataOffset)), len(utf8Bytes)), utf8Bytes)
	}
	return ref, nil
}

// AllocString allocates the spike's appropriate string representation for s:
// returns an immortal constant for "" and 1-char Latin-1 strings, a
// FlatASCIIString for ASCII strings, or a canonical FlatUTF8String for non-ASCII.
func (h *Heap) AllocString(s string) (Ref, error) {
	if len(s) == 0 {
		return h.ImmortalRefs().EmptyString, nil
	}
	if len(s) == 1 && s[0] < 0x80 {
		return h.ImmortalRefs().Chars[s[0]], nil
	}
	ascii := true
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			ascii = false
			break
		}
	}
	if ascii {
		return h.AllocFlatASCIIString(s)
	}
	// Check 1-character Latin-1 immortal (U+0080..U+00FF).
	if r, size := utf8.DecodeRuneInString(s); size == len(s) && r >= 0x80 && r <= 0xFF {
		return h.ImmortalRefs().Chars[r], nil
	}
	utf16Len, flags := scanWTF8Metrics(s)
	return h.AllocFlatUTF8String([]byte(s), utf16Len, flags)
}

// scanWTF8Metrics computes UTF-16 code-unit length and surrogate boundary flags
// (StrFlagEndsHigh, StrFlagStartsLow) for a WTF-8 string.
func scanWTF8Metrics(s string) (utf16Len uint32, flags uint16) {
	i := 0
	n := len(s)
	first := true
	var lastCP rune
	for i < n {
		cp, sz := decodeWTF8Rune(s[i:])
		if first {
			first = false
			if cp >= 0xDC00 && cp <= 0xDFFF {
				flags |= StrFlagStartsLow
			}
		}
		if cp > 0xFFFF {
			utf16Len += 2
		} else {
			utf16Len++
		}
		lastCP = cp
		i += sz
	}
	if !first && lastCP >= 0xD800 && lastCP <= 0xDBFF {
		flags |= StrFlagEndsHigh
	}
	return utf16Len, flags
}

// decodeWTF8Rune decodes one WTF-8 code point (including 3-byte encoded lone
// surrogates 0xD800..0xDFFF) from s.
func decodeWTF8Rune(s string) (rune, int) {
	b0 := s[0]
	if b0 < 0x80 {
		return rune(b0), 1
	}
	if b0&0xE0 == 0xC0 && len(s) >= 2 {
		return rune(b0&0x1F)<<6 | rune(s[1]&0x3F), 2
	}
	if b0&0xF0 == 0xE0 && len(s) >= 3 {
		return rune(b0&0x0F)<<12 | rune(s[1]&0x3F)<<6 | rune(s[2]&0x3F), 3
	}
	if b0&0xF8 == 0xF0 && len(s) >= 4 {
		return rune(b0&0x07)<<18 | rune(s[1]&0x3F)<<12 | rune(s[2]&0x3F)<<6 | rune(s[3]&0x3F), 4
	}
	return utf8.RuneError, 1
}

// encodeWTF8Rune appends cp (including lone surrogates) in WTF-8 to dst.
func encodeWTF8Rune(dst []byte, cp rune) []byte {
	switch {
	case cp < 0x80:
		return append(dst, byte(cp))
	case cp < 0x800:
		return append(dst, byte(0xC0|(cp>>6)), byte(0x80|(cp&0x3F)))
	case cp <= 0xFFFF:
		return append(dst, byte(0xE0|(cp>>12)), byte(0x80|((cp>>6)&0x3F)), byte(0x80|(cp&0x3F)))
	default:
		return append(dst,
			byte(0xF0|(cp>>18)),
			byte(0x80|((cp>>12)&0x3F)),
			byte(0x80|((cp>>6)&0x3F)),
			byte(0x80|(cp&0x3F)),
		)
	}
}

// ConcatStrings joins two heap strings into a ConsString (or returns either
// operand if the other is empty). When left ends with a high surrogate and
// right starts with a low surrogate, the surrogate pair joins canonically so
// byteLen = left.ByteLen + right.ByteLen - 2 while utf16Len is the exact sum
// (TestHeapRopeSurrogateBoundary).
func (h *Heap) ConcatStrings(left, right Ref) (Ref, error) {
	lh := (*StringHeader)(h.cage.ptrAt(left))
	rh := (*StringHeader)(h.cage.ptrAt(right))
	if lh.Length == 0 {
		return right, nil
	}
	if rh.Length == 0 {
		return left, nil
	}

	totalUnits := lh.Length + rh.Length
	totalBytes := lh.ByteLen + rh.ByteLen
	flags := (lh.Aux16 & StrFlagStartsLow) | (rh.Aux16 & StrFlagEndsHigh)
	if lh.Aux16&StrFlagASCII != 0 && rh.Aux16&StrFlagASCII != 0 {
		flags |= StrFlagASCII
	}

	// Surrogate-pair boundary join: two 3-byte surrogates become one 4-byte code point.
	if lh.Aux16&StrFlagEndsHigh != 0 && rh.Aux16&StrFlagStartsLow != 0 {
		totalBytes -= 2
		// Flatten across the surrogate boundary so every leaf stays canonical WTF-8.
		lb := h.CopyStringBytes(left)
		rb := h.CopyStringBytes(right)
		hi, _ := decodeWTF8Rune(string(lb[len(lb)-3:]))
		lo, _ := decodeWTF8Rune(string(rb[:3]))
		combined := 0x10000 + ((hi - 0xD800) << 10) + (lo - 0xDC00)
		out := make([]byte, 0, totalBytes)
		out = append(out, lb[:len(lb)-3]...)
		out = encodeWTF8Rune(out, combined)
		out = append(out, rb[3:]...)
		// Recompute boundary flags if the merged pair was at start/end.
		_, mergedFlags := scanWTF8Metrics(string(out))
		return h.AllocFlatUTF8String(out, totalUnits, mergedFlags)
	}

	mark := h.pushTempRoot(left)
	h.pushTempRoot(right)
	ref, err := h.AllocImmix(ConsStringSize, KindConsString)
	h.popTempRoots(mark)
	if err != nil {
		return RefNull, err
	}
	cs := (*ConsStringObj)(h.cage.ptrAt(ref))
	cs.Aux16 = flags
	cs.Length = totalUnits
	cs.ByteLen = totalBytes
	cs.Left = left
	cs.Right = right
	return ref, nil
}

// FlattenString flattens a ConsString (or ThinString) into a flat string,
// turning the ConsString in place into a ThinString through the object barrier.
func (h *Heap) FlattenString(ref Ref) (Ref, error) {
	for {
		hdr := h.Header(ref)
		switch hdr.Kind {
		case KindFlatASCIIString, KindFlatUTF8String, KindExternString, KindSliceString:
			return ref, nil
		case KindThinString:
			ref = (*ConsStringObj)(h.cage.ptrAt(ref)).Left
		case KindConsString:
			cs := (*ConsStringObj)(h.cage.ptrAt(ref))
			isASCII := cs.Aux16&StrFlagASCII != 0
			origLen := cs.Length
			byteLen := cs.ByteLen
			origFlags := cs.Aux16
			mark := h.pushTempRoot(ref)
			var flat Ref
			var dst []byte
			var err error
			if isASCII {
				sz := alignUp64(uint64(StringHdrSize)+uint64(byteLen), 8)
				flat, err = h.AllocDynamic(sz, KindFlatASCIIString)
				if err == nil {
					ptr := h.cage.ptrAt(flat)
					sh := (*StringHeader)(ptr)
					sh.Aux16 = StrFlagASCII
					sh.Aux32 = 0
					sh.Length = origLen
					sh.ByteLen = byteLen
					if byteLen > 0 {
						dst = unsafe.Slice((*byte)(unsafe.Add(ptr, StringHdrSize)), byteLen)
					}
				}
			} else {
				sz := alignUp64(uint64(FlatUTF8DataOffset)+uint64(byteLen), 8)
				flat, err = h.AllocDynamic(sz, KindFlatUTF8String)
				if err == nil {
					ptr := h.cage.ptrAt(flat)
					sh := (*StringHeader)(ptr)
					sh.Aux16 = origFlags &^ StrFlagASCII
					sh.Aux32 = 0
					sh.Length = origLen
					sh.ByteLen = byteLen
					*(*Ref)(unsafe.Add(ptr, StringHdrSize)) = RefNull // units16
					if byteLen > 0 {
						dst = unsafe.Slice((*byte)(unsafe.Add(ptr, FlatUTF8DataOffset)), byteLen)
					}
				}
			}
			if err != nil {
				h.popTempRoots(mark)
				return RefNull, err
			}
			if len(dst) > 0 {
				h.writeStringBytesEnd(dst, ref)
			}
			h.popTempRoots(mark)
			// Re-fetch pointer after allocation (non-moving, safe) and rewrite to ThinString.
			cs = (*ConsStringObj)(h.cage.ptrAt(ref))
			cs.Kind = KindThinString
			cs.Left = flat
			cs.Right = RefNull
			h.ObjectBarrier(ref)
			return flat, nil
		default:
			return ref, nil
		}
	}
}

// CopyStringBytes copies the canonical WTF-8 bytes of any spike string into a
// fresh Go byte slice iteratively (safe for arbitrarily deep left-leaning ropes).
func (h *Heap) CopyStringBytes(ref Ref) []byte {
	sh := (*StringHeader)(h.cage.ptrAt(ref))
	if sh.ByteLen == 0 {
		return nil
	}
	out := make([]byte, sh.ByteLen)
	h.writeStringBytesEnd(out, ref)
	return out
}

// writeStringBytesEnd writes ref's bytes at the end of dst (which has room for
// them) and returns how many bytes were written. Walks left spines iteratively
// without recursion so deep s += x ropes never overflow the Go stack.
func (h *Heap) writeStringBytesEnd(dst []byte, ref Ref) int {
	end := len(dst)
	for {
		ptr := h.cage.ptrAt(ref)
		hdr := (*Header)(ptr)
		switch hdr.Kind {
		case KindThinString:
			ref = (*ConsStringObj)(ptr).Left
		case KindConsString:
			cs := (*ConsStringObj)(ptr)
			right := cs.Right
			left := cs.Left
			if s, ok := h.StringFlatView(right); ok {
				end -= copy(dst[end-len(s):end], s)
			} else {
				// Iterative stack walk for a non-flat right subtree.
				var stack [16]Ref
				sp := stack[:0]
				sp = append(sp, right)
				for len(sp) > 0 {
					n := sp[len(sp)-1]
					sp = sp[:len(sp)-1]
					for {
						np := h.cage.ptrAt(n)
						nk := (*Header)(np).Kind
						if nk == KindThinString {
							n = (*ConsStringObj)(np).Left
							continue
						}
						if nk == KindConsString {
							ncs := (*ConsStringObj)(np)
							sp = append(sp, ncs.Left, ncs.Right)
							break
						}
						if s, ok := h.StringFlatView(n); ok {
							end -= copy(dst[end-len(s):end], s)
						}
						break
					}
				}
			}
			ref = left
		default:
			if s, ok := h.StringFlatView(ref); ok {
				end -= copy(dst[end-len(s):end], s)
			}
			return len(dst) - end
		}
	}
}

// CopyGo returns a Go string safe to escape the runtime (copies heap bytes;
// zero-copy for ExternString).
func (h *Heap) CopyGo(ref Ref) string {
	ptr := h.cage.ptrAt(ref)
	if (*Header)(ptr).Kind == KindExternString {
		es := (*ExternStringObj)(ptr)
		switch d := h.externs.get(es.Extern).(type) {
		case string:
			return d
		case []byte:
			return string(d[:es.ByteLen])
		}
		return ""
	}
	s := string(h.CopyStringBytes(ref))
	runtime.KeepAlive(h.cage.owner)
	return s
}

// BorrowGo returns a zero-copy Go string view over a flat or external string
// inside a critical section. Panics if noGC == 0 (enforcing the borrow rule).
// Caller must keep h.Owner() alive through the last read of the returned string.
func (h *Heap) BorrowGo(ref Ref) (string, error) {
	if h.noGC == 0 {
		panic("heap: BorrowGo called with noGC == 0")
	}
	flat, err := h.FlattenString(ref)
	if err != nil {
		return "", err
	}
	ptr := h.cage.ptrAt(flat)
	hdr := (*Header)(ptr)
	switch hdr.Kind {
	case KindExternString:
		es := (*ExternStringObj)(ptr)
		switch d := h.externs.get(es.Extern).(type) {
		case string:
			return d, nil
		case []byte:
			if es.ByteLen == 0 {
				return "", nil
			}
			return unsafe.String(unsafe.SliceData(d), es.ByteLen), nil
		}
		return "", nil
	case KindFlatASCIIString:
		sh := (*StringHeader)(ptr)
		if sh.ByteLen == 0 {
			return "", nil
		}
		return unsafe.String((*byte)(unsafe.Add(ptr, StringHdrSize)), sh.ByteLen), nil
	case KindFlatUTF8String:
		sh := (*StringHeader)(ptr)
		if sh.ByteLen == 0 {
			return "", nil
		}
		return unsafe.String((*byte)(unsafe.Add(ptr, FlatUTF8DataOffset)), sh.ByteLen), nil
	case KindSliceString:
		if s, ok := h.StringFlatView(flat); ok {
			return s, nil
		}
		return h.CopyGo(flat), nil
	default:
		return h.CopyGo(flat), nil
	}
}

// EnsureUnits16 builds (if absent) and caches the UTF-16 RawArray on a
// FlatUTF8String, SliceString, or ExternString, writing the Ref through the
// object barrier so an old string keeps its newly allocated young units alive
// (TestHeapUnitsKept).
func (h *Heap) EnsureUnits16(ref Ref) (Ref, error) {
	flat, err := h.FlattenString(ref)
	if err != nil {
		return RefNull, err
	}
	ptr := h.cage.ptrAt(flat)
	hdr := (*Header)(ptr)

	var unitsSlotOff uintptr
	switch hdr.Kind {
	case KindFlatUTF8String:
		unitsSlotOff = StringHdrSize
	case KindExternString:
		unitsSlotOff = 28 // offset of ExternStringObj.Units16
	case KindSliceString:
		unitsSlotOff = 20 // offset of SliceStringObj.Units16
	default:
		return RefNull, nil
	}

	if existing := *(*Ref)(unsafe.Add(ptr, unitsSlotOff)); existing != RefNull {
		return existing, nil
	}

	sh := (*StringHeader)(ptr)
	// Keep flat rooted while allocating the RawArray in case a collection runs.
	mark := h.pushTempRoot(flat)
	unitsRef, err := h.AllocRawArray(sh.Length * 2)
	h.popTempRoots(mark)
	if err != nil {
		return RefNull, err
	}

	s, ok := h.StringFlatView(flat)
	if !ok {
		s = string(h.CopyStringBytes(flat))
	}
	dst := unsafe.Slice((*uint16)(unsafe.Add(h.cage.ptrAt(unitsRef), RawArrayHdrSize)), sh.Length)
	i := 0
	outIdx := 0
	for i < len(s) {
		cp, sz := decodeWTF8Rune(s[i:])
		if cp > 0xFFFF {
			cp -= 0x10000
			dst[outIdx] = uint16(0xD800 + (cp >> 10))
			dst[outIdx+1] = uint16(0xDC00 + (cp & 0x3FF))
			outIdx += 2
		} else {
			dst[outIdx] = uint16(cp)
			outIdx++
		}
		i += sz
	}

	// Publish unitsRef into flat through the object write barrier (old string -> young units).
	slotPtr := (*Ref)(unsafe.Add(h.cage.ptrAt(flat), unitsSlotOff))
	h.StoreRef(flat, slotPtr, unitsRef)
	return unitsRef, nil
}

// ReadUnits16 returns a copy of the UTF-16 code units of a non-ASCII string.
func (h *Heap) ReadUnits16(ref Ref) ([]uint16, error) {
	unitsRef, err := h.EnsureUnits16(ref)
	if err != nil || unitsRef == RefNull {
		return nil, err
	}
	uh := h.RawArrayHeader(unitsRef)
	n := uh.ByteLen / 2
	src := unsafe.Slice((*uint16)(unsafe.Add(h.cage.ptrAt(unitsRef), RawArrayHdrSize)), n)
	out := make([]uint16, n)
	copy(out, src)
	runtime.KeepAlive(h.cage.owner)
	return out, nil
}

// Units16View returns a direct slice view of the cached UTF-16 RawArray of a
// non-ASCII string in the heap (no Go copy). A KindSliceString shares its
// parent's cached UTF-16 RawArray at UnitOffset without per-slice copies.
// Caller must not let the slice escape past GC or Runtime.Close().
func (h *Heap) Units16View(ref Ref) ([]uint16, error) {
	flat, err := h.FlattenString(ref)
	if err != nil {
		return nil, err
	}
	ptr := h.cage.ptrAt(flat)
	if (*Header)(ptr).Kind == KindSliceString {
		sl := (*SliceStringObj)(ptr)
		if sl.Units16 == RefNull && sl.Parent != RefNull {
			parent := sl.Parent
			unitOff := sl.UnitOffset
			unitLen := sl.Length
			if unitLen == 0 {
				return nil, nil
			}
			pu, err := h.Units16View(parent)
			if err != nil || pu == nil {
				return nil, err
			}
			end := uint64(unitOff) + uint64(unitLen)
			if end <= uint64(len(pu)) {
				return pu[unitOff:end], nil
			}
		}
	}
	unitsRef, err := h.EnsureUnits16(flat)
	if err != nil || unitsRef == RefNull {
		return nil, err
	}
	uh := h.RawArrayHeader(unitsRef)
	n := uh.ByteLen / 2
	if n == 0 {
		return nil, nil
	}
	return unsafe.Slice((*uint16)(unsafe.Add(h.cage.ptrAt(unitsRef), RawArrayHdrSize)), n), nil
}

// CachedUnits16View returns the already-cached UTF-16 RawArray view without
// building one if absent.
func (h *Heap) CachedUnits16View(ref Ref) []uint16 {
	for {
		ptr := h.cage.ptrAt(ref)
		hdr := (*Header)(ptr)
		var unitsRef Ref
		switch hdr.Kind {
		case KindThinString:
			ref = (*ConsStringObj)(ptr).Left
			continue
		case KindFlatUTF8String:
			unitsRef = *(*Ref)(unsafe.Add(ptr, StringHdrSize))
		case KindExternString:
			unitsRef = (*ExternStringObj)(ptr).Units16
		case KindSliceString:
			sl := (*SliceStringObj)(ptr)
			unitsRef = sl.Units16
			if unitsRef == RefNull && sl.Parent != RefNull {
				if pu := h.CachedUnits16View(sl.Parent); pu != nil {
					end := uint64(sl.UnitOffset) + uint64(sl.Length)
					if end <= uint64(len(pu)) {
						return pu[sl.UnitOffset:end]
					}
				}
				return nil
			}
		default:
			return nil
		}
		if unitsRef == RefNull {
			return nil
		}
		uh := h.RawArrayHeader(unitsRef)
		n := uh.ByteLen / 2
		if n == 0 {
			return nil
		}
		return unsafe.Slice((*uint16)(unsafe.Add(h.cage.ptrAt(unitsRef), RawArrayHdrSize)), n)
	}
}
