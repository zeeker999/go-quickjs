package vm

import (
	"math"
	"math/bits"
	"strconv"

	"github.com/go-quickjs/go-quickjs/internal/bignum"
	"github.com/go-quickjs/go-quickjs/internal/bytecode"
	"github.com/go-quickjs/go-quickjs/internal/heap"
)

// BigInt arithmetic on the VM's values backed by Runtime.heap (Stage 10B-12b).
// Values in [-2^49, 2^49-1] are held inline as 50-bit ShortBigInts in Value.bits
// with zero allocation; larger values are KindHeapBigInt objects in r.heap.

type bigScratch [64 / bits.UintSize]uint

func (r *Runtime) shortBig(i int64) Value {
	if v, ok := tryShortBig(i); ok {
		return v
	}
	return heapBig(r.newBigInt(i))
}

func (r *Runtime) shortBigMag(neg bool, mag uint64) Value {
	if v, ok := tryShortBigMag(neg, mag); ok {
		return v
	}
	var buf bigScratch
	w := wordsOfUint64(mag, &buf)
	ref, err := r.heap.AllocHeapBigIntUint(neg, w)
	if err != nil {
		panic(err)
	}
	return heapBig(BigInt(ref))
}

func (r *Runtime) bigParts(v Value, buf *bigScratch) (bool, []uint) {
	if !v.isShortBig() {
		return r.heapParts(v)
	}
	return shortParts(v, buf)
}

func (r *Runtime) heapParts(v Value) (bool, []uint) {
	return r.bigIntParts(v.heapBigInt())
}

// bigInt64Val reports whether v is a BigInt in the signed int64 range
// (either an inline 50-bit ShortBigInt or a single-limb HeapBigInt) and
// returns its signed 64-bit value.
func (r *Runtime) bigInt64Val(v Value) (int64, bool) {
	if v.isShortBig() {
		return v.int64Big(), true
	}
	if !v.isHeapBig() {
		return 0, false
	}
	neg, mag := r.heapParts(v)
	if len(mag) == 0 {
		return 0, true
	}
	if len(mag) > 64/bits.UintSize {
		return 0, false
	}
	var u uint64
	for i, w := range mag {
		u |= uint64(w) << (i * bits.UintSize)
	}
	if !neg {
		if u <= math.MaxInt64 {
			return int64(u), true
		}
		return 0, false
	}
	if u <= 1<<63 {
		return int64(-u), true
	}
	return 0, false
}

// bigUint64Val reports whether v is a BigInt in [0, 2^64-1] (either a
// non-negative inline 50-bit ShortBigInt or a non-negative single-limb
// HeapBigInt) and returns its unsigned 64-bit magnitude.
func (r *Runtime) bigUint64Val(v Value) (uint64, bool) {
	if v.isShortBig() {
		neg, mag := v.shortBigParts()
		if neg && mag != 0 {
			return 0, false
		}
		return mag, true
	}
	if !v.isHeapBig() {
		return 0, false
	}
	neg, mag := r.heapParts(v)
	if len(mag) == 0 {
		return 0, true
	}
	if neg || len(mag) > 64/bits.UintSize {
		return 0, false
	}
	var u uint64
	for i, w := range mag {
		u |= uint64(w) << (i * bits.UintSize)
	}
	return u, true
}

func shortParts(v Value, buf *bigScratch) (bool, []uint) {
	neg, u := v.shortBigParts()
	return neg, wordsOfUint64(u, buf)
}

func wordsOfUint64(u uint64, buf *bigScratch) []uint {
	if bits.UintSize == 64 {
		buf[0] = uint(u)
	} else {
		buf[0], buf[len(buf)-1] = uint(u), uint(u>>32)
	}
	return bignum.Norm(buf[:])
}

func (r *Runtime) bigOf(neg bool, mag []uint) Value {
	if len(mag) <= 64/bits.UintSize {
		var u uint64
		for i, w := range mag {
			u |= uint64(w) << (i * bits.UintSize)
		}
		return r.shortBigMag(neg, u)
	}
	ref, err := r.heap.AllocHeapBigIntUint(neg, mag)
	if err != nil {
		panic(err)
	}
	return heapBig(BigInt(ref))
}

const (
	bigBlockFrom   = 64/bits.UintSize + 2
	bigFreeClasses = 64
	bigFreeDepth   = 4
)

// bigFreeList holds recycled engine-heap HeapBigInt Refs by uint-word capacity
// for in-place reuse by bigInPlace and jitBigLeaf. Cleared at every GC root
// trace so dead blocks are never retained or left dangling across collections.
type bigFreeList struct {
	count [bigFreeClasses]uint8
	refs  [bigFreeClasses][bigFreeDepth]heap.Ref
}

func (f *bigFreeList) clear() {
	clear(f.count[:])
	clear(f.refs[:])
}

func (r *Runtime) bigGive(ref heap.Ref) {
	if bits.UintSize != 64 || ref == heap.RefNull {
		return
	}
	n := r.heap.HeapBigIntCapUint(ref)
	if n < 1 || n > bigFreeClasses {
		return
	}
	f := r.bigFree
	if f == nil {
		f = new(bigFreeList)
		r.bigFree = f
	}
	if c := f.count[n-1]; c < bigFreeDepth {
		r.heap.SetHeapBigIntSole(ref, false)
		f.refs[n-1][c] = ref
		f.count[n-1] = c + 1
	}
}

func (r *Runtime) bigTake(n int) (heap.Ref, []uint, bool) {
	f := r.bigFree
	if f == nil || n < 1 || n > bigFreeClasses {
		return heap.RefNull, nil, false
	}
	c := f.count[n-1]
	if c == 0 {
		return heap.RefNull, nil, false
	}
	c--
	ref := f.refs[n-1][c]
	f.refs[n-1][c] = heap.RefNull
	f.count[n-1] = c
	return ref, r.heap.HeapBigIntLimbsBuf(ref, n), true
}

func (r *Runtime) bigInPlace(n int) (BigInt, []uint) {
	if n < bigBlockFrom {
		return 0, r.bigRoom(n)
	}
	if ref, dst, ok := r.bigTake(n); ok {
		return BigInt(ref), dst
	}
	ref, dst, err := r.heap.AllocHeapBigIntCap(n)
	if err != nil {
		panic(err)
	}
	return BigInt(ref), dst
}

func (r *Runtime) bigOfKept(neg bool, mag []uint) Value {
	return r.bigOf(neg, mag)
}

// treeFreshA..treeOwnRes are kept for JIT/bytecode flag compatibility.
const (
	treePCMask   = 1<<20 - 1
	treeOwnShift = 20
	treeFreshA   = 1 << 26
	treeFreshB   = 1 << 27
	treeOwnRes   = 1 << 28
)

func (r *Runtime) bigDone(b BigInt, neg bool, mag []uint) Value {
	if b == 0 || len(mag) <= 64/bits.UintSize {
		return r.bigOf(neg, mag)
	}
	return r.bigFinish(b, neg, mag)
}

func (r *Runtime) bigFinish(b BigInt, neg bool, mag []uint) Value {
	r.heap.FinishHeapBigIntUint(heap.Ref(b), neg, len(mag))
	return heapBig(b)
}

func (r *Runtime) bigRoom(n int) []uint {
	if cap(r.bigTmp) < n {
		if n > bigRoomKept {
			return make([]uint, n)
		}
		r.bigTmp = make([]uint, max(n, 2*cap(r.bigTmp), 16))
	}
	return r.bigTmp[:n]
}

const bigRoomKept = 1 << 12
const bigWordsNear = maxBigIntBits/bits.UintSize - 1

func (r *Runtime) bigOp(op bytecode.Op, a, b Value) (Value, error) {
	if bits.UintSize == 64 && a.isShortBig() && b.isShortBig() {
		if v, ok := r.shortOp(op, a, b); ok {
			return v, nil
		}
	}
	var ba, bb bigScratch
	var an, bn bool
	var x, y []uint
	if a.isShortBig() {
		an, x = shortParts(a, &ba)
	} else {
		an, x = r.heapParts(a)
	}
	if b.isShortBig() {
		bn, y = shortParts(b, &bb)
	} else {
		bn, y = r.heapParts(b)
	}
	switch op {
	case bytecode.OpAdd, bytecode.OpSub:
		if op == bytecode.OpSub {
			bn = !bn
		}
		if bits.UintSize == 64 && len(x) == 2 && len(y) == 1 && an == bn {
			blk, z := r.bigInPlace(3)
			return r.bigFinish(blk, an, bignum.AddTwoWord(z, x, y[0])), nil
		}
		if max(len(x), len(y)) >= bigWordsNear && max(bignum.BitLen(x), bignum.BitLen(y))+1 > maxBigIntBits {
			neg, z := bigSum(r.bigRoom(max(len(x), len(y))+1), an, x, bn, y)
			if bignum.BitLen(z) > maxBigIntBits {
				return Undefined, r.throwBigIntSize()
			}
			return r.bigOf(neg, z), nil
		}
		blk, z := r.bigInPlace(max(len(x), len(y)) + 1)
		if an == bn && blk != 0 {
			return r.bigFinish(blk, an, bignum.Add(z, x, y)), nil
		}
		neg, s := bigSum(z, an, x, bn, y)
		return r.bigDone(blk, neg, s), nil
	case bytecode.OpMul:
		if len(x) == 0 || len(y) == 0 {
			return shortBigConst(0), nil
		}
		if len(x)+len(y) >= bigWordsNear && bignum.BitLen(x)+bignum.BitLen(y)-1 > maxBigIntBits {
			return Undefined, r.throwBigIntSize()
		}
		if err := r.reserveBigInt(int64(len(x)+len(y)) * bits.UintSize); err != nil {
			return Undefined, err
		}
		square := len(x) == len(y) && &x[0] == &y[0]
		blk, z := r.bigInPlace(bignum.MulRoom(len(x), len(y)))
		if len(x)+len(y) >= bignum.Long {
			return r.bigMulLong(blk, z, an != bn, x, y, square)
		}
		switch {
		case len(x) == 2 && len(y) == 2:
			z = bigProduct[struct{}](z, x, y)
		case square:
			z = bignum.Sqr(z, x)
		default:
			z = bignum.Mul(z, x, y)
		}
		if blk != 0 {
			return r.bigFinish(blk, an != bn, z), nil
		}
		return r.bigOf(an != bn, z), nil
	case bytecode.OpDiv, bytecode.OpMod:
		if len(y) == 0 {
			return Undefined, r.throwRangeError("division by zero")
		}
		if len(x) >= bignum.Long {
			return r.bigDivLong(op, an, x, bn, y)
		}
		if op == bytecode.OpDiv {
			q, _ := bignum.DivMod(r.bigRoom(bignum.QuoRoom(len(x), len(y))), nil, x, y)
			return r.bigOfKept(an != bn, q), nil
		}
		_, rem := bignum.DivMod(nil, r.bigRoom(len(y)), x, y)
		return r.bigOfKept(an, rem), nil
	case bytecode.OpPow:
		return r.bigPow(an, x, b, bn, y)
	}
	return Undefined, r.throwTypeError("unsupported BigInt operation")
}

func bigSum(z []uint, an bool, x []uint, bn bool, y []uint) (bool, []uint) {
	if an == bn {
		return an, bignum.Add(z, x, y)
	}
	if bignum.Cmp(x, y) < 0 {
		x, y, an = y, x, bn
	}
	d := bignum.Sub(z, x, y)
	return an && len(d) != 0, d
}

func (r *Runtime) bigPow(xn bool, x []uint, b Value, yn bool, y []uint) (Value, error) {
	if yn {
		return Undefined, r.throwRangeError("a BigInt cannot be raised to a negative power")
	}
	if len(y) == 0 {
		return shortBigConst(1), nil
	}
	if len(x) == 0 {
		return shortBigConst(0), nil
	}
	if len(x) == 1 && x[0] == 1 {
		return r.bigOf(xn && y[0]&1 != 0, x), nil
	}
	if !b.isInt64Big() || b.int64Big() > maxBigIntBits || int64(bignum.BitLen(x)-1)*b.int64Big() > maxBigIntBits {
		return Undefined, r.throwBigIntSize()
	}
	e := uint64(b.int64Big())
	if err := r.reserveBigInt(int64(bignum.BitLen(x)) * int64(e)); err != nil {
		return Undefined, err
	}
	words := (bignum.BitLen(x)*int(e))/bits.UintSize + 2
	acc, sq := make([]uint, 1, words), make([]uint, len(x), words)
	acc[0] = 1
	copy(sq, x)
	t := make([]uint, 2*words)
	neg := xn && b.int64Big()&1 != 0
	if words >= bignum.Long {
		return r.bigPowLong(neg, acc, sq, t, e)
	}
	for {
		if e&1 != 0 {
			p := bignum.Mul(t[:len(acc)+len(sq)], acc, sq)
			acc = append(acc[:0], p...)
		}
		if e >>= 1; e == 0 {
			break
		}
		p := bignum.Sqr(t[:2*len(sq)], sq)
		sq = append(sq[:0], p...)
	}
	return r.bigOf(neg, acc), nil
}

func (r *Runtime) bigBits(op bytecode.Op, a, b Value) (Value, error) {
	if bits.UintSize == 64 && a.isShortBig() && b.isShortBig() {
		if v, ok := r.shortBits(op, a, b); ok {
			return v, nil
		}
	}
	var ba, bb bigScratch
	var an, bn bool
	var x, y []uint
	if a.isShortBig() {
		an, x = shortParts(a, &ba)
	} else {
		an, x = r.heapParts(a)
	}
	if b.isShortBig() {
		bn, y = shortParts(b, &bb)
	} else {
		bn, y = r.heapParts(b)
	}
	switch op {
	case bytecode.OpBitAnd:
		return r.bigOfKept(bignum.And(r.bigRoom(max(len(x), len(y))+1), an, x, bn, y)), nil
	case bytecode.OpBitOr:
		return r.bigOfKept(bignum.Or(r.bigRoom(max(len(x), len(y))+1), an, x, bn, y)), nil
	case bytecode.OpBitXor:
		return r.bigOfKept(bignum.Xor(r.bigRoom(max(len(x), len(y))+1), an, x, bn, y)), nil
	case bytecode.OpShl, bytecode.OpShr:
		left := op == bytecode.OpShl
		if bn {
			left = !left
		}
		if !b.isInt64Big() || b.int64Big() > maxBigIntBits || b.int64Big() < -maxBigIntBits {
			if left {
				if len(x) == 0 {
					return shortBigConst(0), nil
				}
				return Undefined, r.throwBigIntSize()
			}
			if an {
				return shortBigConst(-1), nil
			}
			return shortBigConst(0), nil
		}
		s := uint(b.int64Big())
		if bn {
			s = uint(-b.int64Big())
		}
		if left {
			if len(x) == 0 {
				return shortBigConst(0), nil
			}
			if int64(bignum.BitLen(x))+int64(s) > maxBigIntBits {
				return Undefined, r.throwBigIntSize()
			}
			if err := r.reserveBigInt(int64(bignum.BitLen(x)) + int64(s)); err != nil {
				return Undefined, err
			}
			return r.bigOfKept(an, bignum.Shl(r.bigRoom(bignum.ShlRoom(len(x), s)), x, s)), nil
		}
		return r.bigOfKept(bignum.Sar(r.bigRoom(bignum.SarRoom(len(x))), an, x, s)), nil
	}
	return Undefined, r.throwTypeError("unsupported BigInt operation")
}

func (r *Runtime) shortOp(op bytecode.Op, a, b Value) (Value, bool) {
	an, x := a.shortBigParts()
	bn, y := b.shortBigParts()
	switch op {
	case bytecode.OpSub:
		bn = !bn
		fallthrough
	case bytecode.OpAdd:
		if an == bn {
			s, c := bits.Add64(x, y, 0)
			if c != 0 {
				return r.bigTwoWords(an, s, 1), true
			}
			return r.shortBigMag(an, s), true
		}
		if x >= y {
			return r.shortBigMag(an, x-y), true
		}
		return r.shortBigMag(bn, y-x), true
	case bytecode.OpMul:
		hi, lo := bits.Mul64(x, y)
		if hi != 0 {
			return r.bigTwoWords(an != bn, lo, hi), true
		}
		return r.shortBigMag(an != bn, lo), true
	case bytecode.OpDiv:
		if y == 0 {
			return Undefined, false
		}
		return r.shortBigMag(an != bn, x/y), true
	case bytecode.OpMod:
		if y == 0 {
			return Undefined, false
		}
		return r.shortBigMag(an, x%y), true
	}
	return Undefined, false
}

func (r *Runtime) shortBits(op bytecode.Op, a, b Value) (Value, bool) {
	switch op {
	case bytecode.OpBitAnd, bytecode.OpBitOr, bytecode.OpBitXor:
		xh, xl := shortTwos(a)
		yh, yl := shortTwos(b)
		var h, l uint64
		switch op {
		case bytecode.OpBitAnd:
			h, l = xh&yh, xl&yl
		case bytecode.OpBitOr:
			h, l = xh|yh, xl|yl
		default:
			h, l = xh^yh, xl^yl
		}
		return r.shortOfTwos(h, l), true
	case bytecode.OpShl, bytecode.OpShr:
		if !b.isInt64Big() {
			return Undefined, false
		}
		left, n := op == bytecode.OpShl, b.int64Big()
		s := uint64(n)
		if n < 0 {
			left, s = !left, -s
		}
		neg, x := a.shortBigParts()
		if left {
			if s >= 64 {
				return Undefined, false
			}
			hi, lo := x>>(64-s), x<<s
			if s == 0 {
				hi = 0
			}
			if hi != 0 {
				return r.bigTwoWords(neg, lo, hi), true
			}
			return r.shortBigMag(neg, lo), true
		}
		if !neg {
			if s >= 64 {
				return shortBigConst(0), true
			}
			return r.shortBigMag(false, x>>s), true
		}
		if s >= 64 {
			return shortBigConst(-1), true
		}
		return r.shortBigMag(true, (x-1)>>s+1), true
	}
	return Undefined, false
}

func shortTwos(v Value) (uint64, uint64) {
	x := v.int64Big()
	return uint64(x >> 63), uint64(x)
}

func (r *Runtime) shortOfTwos(h, l uint64) Value {
	if uint64(int64(l)>>63) == h {
		return r.shortBig(int64(l))
	}
	if h != 0 && l == 0 {
		return r.bigTwoWords(true, 0, 1)
	}
	if h != 0 {
		return r.shortBigMag(true, -l)
	}
	return r.shortBigMag(false, l)
}

func (r *Runtime) bigTwoWords(neg bool, lo, hi uint64) Value {
	b, w := r.newBigWords(2, neg)
	w[0], w[1] = uint(lo), uint(hi)
	return heapBig(b)
}

func (r *Runtime) bigNeg(v Value) Value {
	var buf bigScratch
	n, x := r.bigParts(v, &buf)
	return r.bigOf(!n && len(x) != 0, x)
}

func (r *Runtime) bigString(v Value, base int) String {
	var b [128]byte
	if v.isInt64Big() {
		return r.asciiString(strconv.AppendInt(b[:0], v.int64Big(), base))
	}
	var buf bigScratch
	n, x := r.bigParts(v, &buf)
	if len(x) == 0 {
		return r.asciiString(b[:0])
	}
	return r.asciiString(bignum.Append(b[:0], n, x, base))
}

func (r *Runtime) wrapShort(signed bool, w Value, op bytecode.Op, a, b Value) (Value, bool) {
	if !w.IsNumber() || !a.isShortBig() || !b.isShortBig() {
		return Undefined, false
	}
	n := w.Number()
	if !(n >= 0 && n <= 64) || n != float64(uint(n)) {
		return Undefined, false
	}
	u, ok := wrapLow(op, a, b)
	if !ok {
		return Undefined, false
	}
	if n == 0 {
		return shortBigConst(0), true
	}
	return r.asN64(u, uint(n), signed), true
}

func wrapLow(op bytecode.Op, a, b Value) (uint64, bool) {
	x, y := a.shortBigLow(), b.shortBigLow()
	switch op {
	case bytecode.OpAdd:
		return x + y, true
	case bytecode.OpSub:
		return x - y, true
	case bytecode.OpMul:
		return x * y, true
	case bytecode.OpBitAnd:
		return x & y, true
	case bytecode.OpBitOr:
		return x | y, true
	case bytecode.OpBitXor:
		return x ^ y, true
	case bytecode.OpShl, bytecode.OpShr:
		if !b.isInt64Big() {
			return 0, false
		}
		left, s := op == bytecode.OpShl, b.int64Big()
		if s < 0 {
			left, s = !left, -s
		}
		if s < 0 || s >= 64 {
			return 0, false
		}
		if left {
			return x << uint(s), true
		}
		if s == 0 {
			return x, true
		}
		h, _ := shortTwos(a)
		return x>>uint(s) | h<<(64-uint(s)), true
	}
	return 0, false
}

func (r *Runtime) asN64(u uint64, bits uint, signed bool) Value {
	if bits < 64 {
		u &= 1<<bits - 1
	}
	if signed {
		return r.shortBig(int64(u<<(64-bits)) >> (64 - bits))
	}
	return r.shortBigMag(false, u)
}

func bigMulPair(z *[4]uint, x, y *[2]uint) {
	a0, a1 := uint64(x[0]), uint64(x[1])
	b0, b1 := uint64(y[0]), uint64(y[1])
	h0, l0 := bits.Mul64(a0, b0)
	h1, l1 := bits.Mul64(a0, b1)
	h2, l2 := bits.Mul64(a1, b0)
	h3, l3 := bits.Mul64(a1, b1)
	s1, c1 := bits.Add64(l1, h0, 0)
	s1, c2 := bits.Add64(s1, l2, 0)
	s2, c3 := bits.Add64(l3, h1, c1)
	s2, c4 := bits.Add64(s2, h2, c2)
	s3 := h3 + c3 + c4
	z[0], z[1], z[2], z[3] = uint(l0), uint(s1), uint(s2), uint(s3)
}

//go:noinline
func bigProduct[_ any](z, x, y []uint) []uint {
	if bits.UintSize == 64 {
		bigMulPair((*[4]uint)(z), (*[2]uint)(x), (*[2]uint)(y))
		return bignum.Norm(z[:4])
	}
	return bignum.Mul(z, x, y)
}
