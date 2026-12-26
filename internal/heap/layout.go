package heap

import (
	"math"
	"unsafe"
)

// Kind identifies an engine-heap object's layout and class.
// Kinds 0..63 are JS objects (with their class); 64+ are internal heap objects.
type Kind uint8

const (
	KindObject Kind = iota
	KindArray
	KindFunction
	KindExotic // Map, Date, RegExp, Promise, generator, arguments, ordinary w/ objHasExt, etc.
)

const (
	KindValueArray Kind = 64 + iota
	KindPropStore
	KindEphemeronTable
	KindRawArray
	KindCell
	KindFuncExtra
	KindRecordWord
	KindHeapBigInt
	KindAccessor
	KindSymbol
	KindFlatASCIIString
	KindFlatUTF8String
	KindConsString
	KindThinString
	KindExternString
	KindSliceString
	KindBuilderString
	KindPrefixString
	KindWasmStruct
	KindWasmArray
)

// GCFlags is byte 1 of every object header.
const (
	ColorMask     uint8 = 0x03
	ColorYoung    uint8 = 0x00
	ColorOldA     uint8 = 0x01
	ColorOldB     uint8 = 0x02
	ColorImmortal uint8 = 0x03

	FlagLogged    uint8 = 1 << 2
	FlagPinned    uint8 = 1 << 3
	FlagHasExtern uint8 = 1 << 4
	FlagLargeObj  uint8 = 1 << 5
	FlagCarded    uint8 = 1 << 6
	FlagShared    uint8 = 1 << 7
)

// Object flags stored in ObjectHeader.ObjFlags (matching vm.objFlags subset).
const (
	ObjFlagHasExt      uint16 = 1 << 4
	ObjFlagSharedElems uint16 = 1 << 7
)

// Function flags stored in FunctionHeader.FuncFlags.
const (
	FuncFlagArrow   uint32 = 1 << 0
	FuncFlagBuiltin uint32 = 1 << 1
)

// Cell state flags stored in CellHeader.State.
const (
	CellOpen uint16 = 1 << 0
)

// Header is the 8-byte common header at offset 0 of every heap object.
type Header struct {
	_     [0]func()
	Kind  Kind
	Flags uint8
	Aux16 uint16
	Aux32 uint32
}

func (h *Header) Color() uint8    { return h.Flags & ColorMask }
func (h *Header) IsLogged() bool  { return h.Flags&FlagLogged != 0 }
func (h *Header) IsPinned() bool  { return h.Flags&FlagPinned != 0 }
func (h *Header) HasExtern() bool { return h.Flags&FlagHasExtern != 0 }
func (h *Header) IsLarge() bool   { return h.Flags&FlagLargeObj != 0 }
func (h *Header) IsCarded() bool  { return h.Flags&FlagCarded != 0 }
func (h *Header) IsShared() bool  { return h.Flags&FlagShared != 0 }

const (
	HeaderSize        = 8
	ValueArrayHdrSize = 16
	RawArrayHdrSize   = 16
	ObjectHdrSize     = 16
	ArrayHdrSize      = 32
	ExoticHdrSize     = 32
	FunctionHdrSize   = 48
	CellSize          = 16
	StringHdrSize     = 16

	CardShift          = 6   // 64 Value slots per card bit
	CardSlots          = 64  // 1 << CardShift
	CardThreshold      = 512 // allocCap > 512 => carded
	MaxImmixObjSize    = 8192
	MaxValueArrayCap32 = (1 << 28) - 4 // safe on 32-bit (< 2 GiB)
	MaxValueArrayCap64 = (1 << 29) - 4 // < 4.3 GiB
	MaxValueArrayCap   = is64Bit*MaxValueArrayCap64 + (1-is64Bit)*MaxValueArrayCap32
	RecordWordHdrSize  = 16 // 8 B Header + 8 B bitmask
	AccessorSize       = 16 // 8 B Header + 2 x Ref (getter, setter)
	SymbolSize         = 16 // 8 B Header + Atom uint32 + Pad uint32
	FuncExtraSize      = 56 // 8 B Header + home/super/field/newTarget/scopes/bound fields
	HeapBigIntHdrSize  = 16 // 8 B Header + sign/len + words
	FlatUTF8DataOffset = 24
	ConsStringSize     = 24
	ExternStringSize   = 32
	SliceStringSize    = 32
	StringCommonSize   = 16
	ValueSize          = 8
	CaptureRefSize     = 4
	PointerSize        = unsafe.Sizeof(uintptr(0))
	MaxAllocSize32     = (1 << 30)
	MaxAllocSize64     = uint64(30) << 30 // below 32 GiB cage
	MaxAllocSize       = is64Bit*MaxAllocSize64 + (1-is64Bit)*MaxAllocSize32
)

// ValueArrayHeader is the 16-byte header of ValueArray, PropStore, and EphemeronTable (H-35).
type ValueArrayHeader struct {
	Header
	AllocCap uint32
	InitLen  uint32
}

// ValueArraySize is the single checked 64-bit size calculation for ValueArray,
// PropStore, and EphemeronTable used by allocation, LOS routing, line marking,
// and accounting (H-35).
func ValueArraySize(allocCap uint32) (allocSize uint64, carded bool, ok bool) {
	if uint64(allocCap) > uint64(MaxValueArrayCap) {
		return 0, false, false
	}
	carded = allocCap > CardThreshold
	var cardBytes uint64
	if carded {
		cardBytes = (uint64(allocCap) + 511) / 512
	}
	raw := uint64(ValueArrayHdrSize) + uint64(allocCap)*ValueSize + cardBytes
	allocSize = alignUp64(raw, 8)
	if allocSize > MaxAllocSize || allocSize > uint64(math.MaxInt) {
		return 0, false, false
	}
	return allocSize, carded, true
}

// RawArrayHeader is the 16-byte header of a noscan byte/uint16/int32 array.
type RawArrayHeader struct {
	Header
	ByteCap uint32
	ByteLen uint32
}

func RawArraySize(byteCap uint32) (uint64, bool) {
	allocSize := alignUp64(uint64(RawArrayHdrSize)+uint64(byteCap), 8)
	if allocSize > MaxAllocSize || allocSize > uint64(math.MaxInt) {
		return 0, false
	}
	return allocSize, true
}

// IsJSObjectKind reports whether k is a JS object kind (0..63).
func (k Kind) IsJSObjectKind() bool { return k < 64 }

// IsExoticKind reports whether k uses the 32-byte ExoticHeader layout (3..63).
func (k Kind) IsExoticKind() bool { return k >= KindExotic && k < 64 }

// ObjectHeader is the 16-byte header of an ordinary Object.
// Aux16 (+2) holds vm.objFlags across all JS object kinds (0..63), including
// KindFunction. Extra16 (+14) holds capture count on KindFunction and is free
// for VM metadata on other kinds.
type ObjectHeader struct {
	Header
	Vals      Ref
	InlineCap uint8
	Valn      uint8
	Extra16   uint16
}

// ArrayHeader is the 32-byte header of an Array.
type ArrayHeader struct {
	ObjectHeader
	Elems     Ref
	Length    uint32
	ArrayLen  uint32
	DensifyAt uint32
}

// ExoticHeader is the 32-byte header of an exotic object or ordinary object with ObjFlagHasExt.
type ExoticHeader struct {
	ObjectHeader
	Elems  Ref
	Length uint32
	Extern uint32
	Pad2   uint32
}

// FunctionHeader is the 48-byte header of a Function object.
type FunctionHeader struct {
	ObjectHeader
	Elems     Ref
	Length    uint32
	Template  uint32
	Extern    uint32
	CtorRoot  uint32
	FuncFlags uint32
	Extra     Ref
	Realm     uint32
}

// CellHeader is the 16-byte captured-variable cell.
type CellHeader struct {
	Header
	Value Value
}

// StringHeader is the 16-byte common header of all string kinds.
type StringHeader struct {
	Header
	Length  uint32
	ByteLen uint32
}

// ConsStringObj is the 24-byte rope / thin string.
type ConsStringObj struct {
	StringHeader
	Left  Ref
	Right Ref
}

// ExternStringObj is the 32-byte Go-backed external string.
type ExternStringObj struct {
	StringHeader
	DataPtr uint64
	Extern  uint32
	Units16 Ref
}

// SliceStringObj is the 32-byte slice over a flat or external string.
// Parent is never another SliceString; slicing a slice unwraps to its root.
type SliceStringObj struct {
	StringHeader
	Parent     Ref
	Units16    Ref
	ByteOffset uint32
	UnitOffset uint32
}

// AccessorObj is the 16-byte getter/setter pair.
type AccessorObj struct {
	Header
	Getter Ref
	Setter Ref
}

// SymbolObj is the 16-byte Symbol object.
// Aux16 holds symbol flags (SymFlagHasDesc, SymFlagRegistered).
type SymbolObj struct {
	Header
	Atom uint32
	Desc Ref
}

const (
	SymFlagHasDesc    uint16 = 1 << 0
	SymFlagRegistered uint16 = 1 << 1
)

// RecordWordObj is the 16-byte header of an ordinary object's indexed-key record,
// followed by Aux16 8-byte Value slots.
type RecordWordObj struct {
	Header
	Mask uint64
}

// HeapBigIntObj is the 16-byte header of a heap-allocated BigInt (outside the
// 50-bit ShortBigInt range), followed by Aux32 64-bit magnitude limbs.
// Aux16 bit 0 is 1 for negative.
type HeapBigIntObj struct {
	Header
	Pad uint64
}

// FuncExtraObj holds rare fields of a Function (home object, super constructor,
// class field initializer, captured new.target, with/eval scopes, bound target/this/args).
type FuncExtraObj struct {
	Header
	HomeObj     Ref
	SuperCtor   Ref
	FieldInit   Ref
	WithScope   Ref
	EvalScope   Ref
	BoundTarget Ref
	BoundArgs   Ref
	Pad         uint32
	NewTarget   Value
	BoundThis   Value
}

// FunctionCaptureBytes returns the 8-byte-aligned size of the captures region
// immediately following FunctionHeader for the given funcFlags and capture count.
func FunctionCaptureBytes(funcFlags uint32, captures uint16) uint64 {
	if funcFlags&FuncFlagBuiltin != 0 {
		return uint64(captures) * ValueSize
	}
	n := alignUp64(uint64(captures)*CaptureRefSize, 8)
	if funcFlags&FuncFlagArrow != 0 {
		n += ValueSize
	}
	return n
}

func ObjectAllocSize(inlineCap uint8) uint64 {
	return alignUp64(uint64(ObjectHdrSize)+uint64(inlineCap)*ValueSize, 8)
}

func ArrayAllocSize(inlineCap uint8) uint64 {
	return alignUp64(uint64(ArrayHdrSize)+uint64(inlineCap)*ValueSize, 8)
}

func ExoticAllocSize(inlineCap uint8) uint64 {
	return alignUp64(uint64(ExoticHdrSize)+uint64(inlineCap)*ValueSize, 8)
}

// Verify struct sizes at compile time.
var (
	_ [HeaderSize]byte        = [unsafe.Sizeof(Header{})]byte{}
	_ [ValueArrayHdrSize]byte = [unsafe.Sizeof(ValueArrayHeader{})]byte{}
	_ [RawArrayHdrSize]byte   = [unsafe.Sizeof(RawArrayHeader{})]byte{}
	_ [ObjectHdrSize]byte     = [unsafe.Sizeof(ObjectHeader{})]byte{}
	_ [ArrayHdrSize]byte      = [unsafe.Sizeof(ArrayHeader{})]byte{}
	_ [ExoticHdrSize]byte     = [unsafe.Sizeof(ExoticHeader{})]byte{}
	_ [FunctionHdrSize]byte   = [unsafe.Sizeof(FunctionHeader{})]byte{}
	_ [CellSize]byte          = [unsafe.Sizeof(CellHeader{})]byte{}
	_ [StringHdrSize]byte     = [unsafe.Sizeof(StringHeader{})]byte{}
	_ [ConsStringSize]byte    = [unsafe.Sizeof(ConsStringObj{})]byte{}
	_ [ExternStringSize]byte  = [unsafe.Sizeof(ExternStringObj{})]byte{}
	_ [SliceStringSize]byte   = [unsafe.Sizeof(SliceStringObj{})]byte{}
	_ [AccessorSize]byte      = [unsafe.Sizeof(AccessorObj{})]byte{}
	_ [SymbolSize]byte        = [unsafe.Sizeof(SymbolObj{})]byte{}
	_ [RecordWordHdrSize]byte = [unsafe.Sizeof(RecordWordObj{})]byte{}
	_ [HeapBigIntHdrSize]byte = [unsafe.Sizeof(HeapBigIntObj{})]byte{}
	_ [FuncExtraSize]byte     = [unsafe.Sizeof(FuncExtraObj{})]byte{}
)
