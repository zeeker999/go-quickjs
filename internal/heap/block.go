package heap

import "unsafe"

const (
	// BlockHeaderSize is the fixed header reserved at offset 0 of every 32 KiB
	// Immix block (256-byte line-mark bytemap + metadata, padded to 512 bytes).
	BlockHeaderSize = 512

	// MaxBlockPayload is the maximum usable contiguous payload in a fresh 32 KiB
	// Immix block after the 512-byte header (252 lines of 128 B = 32,256 B).
	MaxBlockPayload = BlockSize - BlockHeaderSize

	DefaultLineSize  = 128
	DefaultLineShift = 7
	MaxLinesPerBlock = BlockSize / DefaultLineSize // 256
)

type blockState uint8

const (
	blockFree blockState = iota
	blockRecyclable
	blockFull
	blockPinned
)

// blockHeader sits at offset 0 of every 32 KiB-aligned Immix block (512 bytes,
// zero Go pointers). addr &^ BlockMask yields *blockHeader in one instruction.
type blockHeader struct {
	_         [0]func()
	lineMarks [MaxLinesPerBlock]byte // offset 0..255: 1 byte per line
	blockIdx  uint32                 // offset 256..259: index into Heap.blocks
	usedLines uint16                 // offset 260..261
	state     uint8                  // offset 262
	_pad      [BlockHeaderSize - MaxLinesPerBlock - 7]byte
}

var _ [BlockHeaderSize]byte = [unsafe.Sizeof(blockHeader{})]byte{}

// hole represents a contiguous run of unmarked lines inside a recyclable block.
type hole struct {
	start uintptr // absolute address
	end   uintptr // absolute exclusive end address
}

// blockMeta is the Go-side bookkeeping for one 32 KiB Immix block.
type blockMeta struct {
	chunk       *cageChunk
	idx         uint32
	baseAddr    uintptr
	basePtr     unsafe.Pointer
	hdr         *blockHeader
	state       blockState
	markedLines int
	usedSinceGC bool
	inOverflow  bool
	holes       []hole
	holeIdx     int
	holeBuf     [8]hole
}

func (b *blockMeta) clearLineMarks(numLines int) {
	clear(b.hdr.lineMarks[:numLines])
	b.hdr.usedLines = 0
}

// sweepLines scans the block's line-mark bytemap and rebuilds its free holes.
// Returns (markedLines, totalFreeBytes). If poison is true, overwrites every
// unmarked line with 0xDEADBEEF_DEADBEEF (QJS_GC_STRESS).
func (b *blockMeta) sweepLines(lineSize uintptr, firstUsableLine, totalLines int, paperSkip bool, poison bool) (markedLines int, freeBytes uint64) {
	if cap(b.holes) == 0 {
		b.holes = b.holeBuf[:0]
	} else {
		b.holes = b.holes[:0]
	}
	b.holeIdx = 0

	inHole := false
	holeStartLine := 0
	marks := &b.hdr.lineMarks

	// Word-at-a-time fast path for exact non-poisoned sweep (hot production path).
	if !paperSkip && !poison {
		const allOne uint64 = 0x0101010101010101
		l := firstUsableLine
		for l < totalLines {
			if l&7 == 0 && l+8 <= totalLines {
				w := *(*uint64)(unsafe.Pointer(&marks[l]))
				if w == 0 {
					if !inHole {
						inHole = true
						holeStartLine = l
					}
					l += 8
					continue
				}
				if w == allOne {
					markedLines += 8
					if inHole {
						start := b.baseAddr + uintptr(holeStartLine)*lineSize
						end := b.baseAddr + uintptr(l)*lineSize
						b.holes = append(b.holes, hole{start: start, end: end})
						freeBytes += uint64(end - start)
						inHole = false
					}
					l += 8
					continue
				}
			}
			if marks[l] != 0 {
				markedLines++
				if inHole {
					start := b.baseAddr + uintptr(holeStartLine)*lineSize
					end := b.baseAddr + uintptr(l)*lineSize
					b.holes = append(b.holes, hole{start: start, end: end})
					freeBytes += uint64(end - start)
					inHole = false
				}
			} else if !inHole {
				inHole = true
				holeStartLine = l
			}
			l++
		}
		if inHole {
			start := b.baseAddr + uintptr(holeStartLine)*lineSize
			end := b.baseAddr + uintptr(totalLines)*lineSize
			b.holes = append(b.holes, hole{start: start, end: end})
			freeBytes += uint64(end - start)
		}
		b.hdr.usedLines = uint16(markedLines)
		switch {
		case markedLines == 0:
			b.state = blockFree
		case len(b.holes) > 0:
			b.state = blockRecyclable
		default:
			b.state = blockFull
		}
		b.hdr.state = uint8(b.state)
		return markedLines, freeBytes
	}

	for l := firstUsableLine; l < totalLines; l++ {
		if marks[l] != 0 {
			markedLines++
			if inHole {
				// Close hole ending at line l.
				start := b.baseAddr + uintptr(holeStartLine)*lineSize
				end := b.baseAddr + uintptr(l)*lineSize
				b.holes = append(b.holes, hole{start: start, end: end})
				freeBytes += uint64(end - start)
				inHole = false
			}
			continue
		}
		// Unmarked line. In Immix-paper conservative mode, skip the first
		// unmarked line immediately after a marked line so a small object
		// straddling out of l-1 is not overwritten.
		if paperSkip && l > firstUsableLine && marks[l-1] != 0 {
			markedLines++ // conservatively occupied
			continue
		}
		if poison {
			poisonRegion(unsafe.Add(b.basePtr, uintptr(l)*lineSize), lineSize)
		}
		if !inHole {
			inHole = true
			holeStartLine = l
		}
	}
	if inHole {
		start := b.baseAddr + uintptr(holeStartLine)*lineSize
		end := b.baseAddr + uintptr(totalLines)*lineSize
		b.holes = append(b.holes, hole{start: start, end: end})
		freeBytes += uint64(end - start)
	}

	b.hdr.usedLines = uint16(markedLines)
	switch {
	case markedLines == 0:
		b.state = blockFree
	case len(b.holes) > 0:
		b.state = blockRecyclable
	default:
		b.state = blockFull
	}
	b.hdr.state = uint8(b.state)
	return markedLines, freeBytes
}

// poisonWord fills swept holes when Stress or Poison is enabled. Byte 1 (0xB0)
// has bits 0..1 == 0 (ColorYoung) so poisoned memory never forges an old or
// immortal mark color.
const poisonWord uint64 = 0xDEAD_B00F_DEAD_B00F

func poisonRegion(ptr unsafe.Pointer, n uintptr) {
	words := unsafe.Slice((*uint64)(ptr), n/8)
	for i := range words {
		words[i] = poisonWord
	}
}

func zeroRegion(ptr unsafe.Pointer, n uintptr) {
	clear(unsafe.Slice((*byte)(ptr), n))
}
