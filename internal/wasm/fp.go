package wasm

import (
	"math"
)

// Floating point for the translators to WebAssembly: WebAssembly's
// arithmetic is IEEE 754's, rounded to nearest, as the
// guests' is in their default modes, but the guests collect the exceptions
// that operations raise, and WebAssembly tells none. An Emitter works out
// the one that ordinary operations raise, Inexact: a sum with Knuth's
// TwoSum, a product with Dekker's (Veltkamp's splitting), a quotient or a
// root by multiplying back, a fused multiply-add with Boldo and Melquiond's
// rounding to odd. Whatever might raise another exception (a NaN, an
// infinity, a result that overflows or may be tiny, and on x86-64 a
// denormal operand) leaves the block for the interpreter, through Bail.

// K is a format: single or double precision.
type K struct{ Dbl bool }

var (
	Single = K{false}
	Double = K{true}
)

// Ty is the type of the format's values in WebAssembly.
func (k K) Ty() byte {
	if k.Dbl {
		return F64
	}
	return F32
}

// Op is the operation of the format whose f32 one is op.
func (k K) Op(op byte) byte {
	if k.Dbl {
		return op + F64Delta
	}
	return op
}

// Cmp is the comparison of the format whose f32 one is op.
func (k K) Cmp(op byte) byte {
	if k.Dbl {
		return op + F64CmpDelta
	}
	return op
}

// An Emitter emits floating point into C.
type Emitter struct {
	C *Code
	// Temp is a fresh local of a type: F32, F64 or I32.
	Temp func(ty byte) uint32
	// Bail pops an i32 and leaves the block for the interpreter to run the
	// instruction if it is not zero.
	Bail func()
	// Inexact pops an i32 that is 0 or 1 and raises Inexact (Precision)
	// if it is 1.
	Inexact func()
	// Denormal has a denormal operand of the arithmetic leave for the
	// interpreter: on x86-64 it raises an exception of its own.
	Denormal bool
	// Fused says that the host's relaxed multiply-adds round once
	// (Features.FusedMulAdd), and Sticky, if not nil, pushes an i32 of
	// whether the guest has Inexact raised already. While it has, FMA
	// takes the host's fused sum: whether this one is exact no longer
	// matters.
	Fused  bool
	Sticky func()
}

// Bounds of the doubles for which Dekker's product is exact: none of its
// parts overflows or loses bits below the smallest normal number.
const (
	dekkerBig  = 0x1p995
	dekkerTiny = 0x1p-960
)

// Rounding modes of Round and ToInt.
const (
	RoundNearest = iota
	RoundPlus
	RoundMinus
	RoundZero
	RoundAway
)

// Operands leaves for the interpreter, if Denormal, where a local of
// format k is a denormal.
func (m *Emitter) Operands(k K, ls ...uint32) {
	if !m.Denormal {
		return
	}
	c := m.C
	least := 0x1p-1022
	if !k.Dbl {
		least = 0x1p-126
	}
	for i, l := range ls {
		m.AbsLess(k, l, least)
		c.LocalGet(l)
		m.Const(k, 0)
		c.Op(k.Cmp(F32Ne), I32And)
		if i > 0 {
			c.Op(I32Or)
		}
	}
	m.Bail()
}

func (m *Emitter) Const(k K, v float64) {
	if k.Dbl {
		m.C.F64Const(v)
	} else {
		m.C.F32Const(float32(v))
	}
}

// absLess pushes whether |l| < v, false for a NaN.
func (m *Emitter) AbsLess(k K, l uint32, v float64) {
	m.C.LocalGet(l)
	m.C.Op(k.Op(F32Abs))
	m.Const(k, v)
	m.C.Op(k.Cmp(F32Lt))
}

// notFinite pushes whether l is an infinity or a NaN.
func (m *Emitter) NotFinite(k K, l uint32) {
	m.AbsLess(k, l, math.Inf(1))
	m.C.Op(I32Eqz)
}

// isNaN pushes whether l is a NaN.
func (m *Emitter) IsNaN(k K, l uint32) {
	m.C.LocalGet(l)
	m.C.LocalGet(l)
	m.C.Op(k.Cmp(F32Ne))
}

// twoProduct leaves in e the error of the product p of the doubles in a
// and b, p = a*b rounded: a*b = p + e exactly, if a, b and p are within
// Dekker's bounds.
func (m *Emitter) TwoProduct(a, b, p, e uint32) {
	c := m.C
	split := func(x uint32) (hi, lo uint32) {
		big := m.Temp(F64)
		hi, lo = m.Temp(F64), m.Temp(F64)
		c.F64Const(0x1p27 + 1)
		c.LocalGet(x)
		c.Op(F32Mul + F64Delta)
		c.LocalTee(big)
		c.LocalGet(big)
		c.LocalGet(x)
		c.Op(F32Sub+F64Delta, F32Sub+F64Delta)
		c.LocalTee(hi)
		c.LocalGet(x)
		c.Op(F32Sub + F64Delta)
		c.F64Const(-1)
		c.Op(F32Mul + F64Delta)
		c.LocalSet(lo)
		return hi, lo
	}
	ah, al := split(a)
	bh, bl := ah, al
	if b != a {
		bh, bl = split(b)
	}
	mul, add, sub := byte(F32Mul+F64Delta), byte(F32Add+F64Delta), byte(F32Sub+F64Delta)
	c.LocalGet(ah)
	c.LocalGet(bh)
	c.Op(mul)
	c.LocalGet(p)
	c.Op(sub)
	c.LocalGet(ah)
	c.LocalGet(bl)
	c.Op(mul, add)
	c.LocalGet(al)
	c.LocalGet(bh)
	c.Op(mul, add)
	c.LocalGet(al)
	c.LocalGet(bl)
	c.Op(mul, add)
	c.LocalSet(e)
}

// fadd leaves a + b in r.
func (m *Emitter) Add(k K, a, b, r uint32) {
	c := m.C
	m.Operands(k, a, b)
	c.LocalGet(a)
	c.LocalGet(b)
	c.Op(k.Op(F32Add))
	c.LocalSet(r)
	// TwoSum: e = (a - (r - bb)) + (b - bb), bb = r - a.
	bb, e := m.Temp(k.Ty()), m.Temp(k.Ty())
	sub := k.Op(F32Sub)
	c.LocalGet(r)
	c.LocalGet(a)
	c.Op(sub)
	c.LocalSet(bb)
	c.LocalGet(a)
	c.LocalGet(r)
	c.LocalGet(bb)
	c.Op(sub, sub)
	c.LocalGet(b)
	c.LocalGet(bb)
	c.Op(sub, k.Op(F32Add))
	c.LocalSet(e)
	m.NotFinite(k, r)
	m.NotFinite(k, e)
	c.Op(I32Or)
	m.Bail()
	c.LocalGet(e)
	m.Const(k, 0)
	c.Op(k.Cmp(F32Ne))
	m.Inexact()
}

// fmul leaves a * b in r.
func (m *Emitter) Mul(k K, a, b, r uint32) {
	c := m.C
	m.Operands(k, a, b)
	if !k.Dbl {
		// The product of singles is exact as a double.
		p := m.Temp(F64)
		c.LocalGet(a)
		c.Op(F64PromoteF32)
		c.LocalGet(b)
		c.Op(F64PromoteF32, F32Mul+F64Delta)
		c.LocalTee(p)
		c.Op(F32DemoteF64)
		c.LocalSet(r)
		m.NotFinite(k, r)
		m.AbsLess(Double, p, 0x1p-126)
		c.LocalGet(p)
		c.F64Const(0)
		c.Op(F32Ne+F64CmpDelta, I32And, I32Or)
		m.Bail()
		c.LocalGet(r)
		c.Op(F64PromoteF32)
		c.LocalGet(p)
		c.Op(F32Ne + F64CmpDelta)
		m.Inexact()
		return
	}
	z := m.Temp(I32)
	c.LocalGet(a)
	c.LocalGet(b)
	c.Op(F32Mul + F64Delta)
	c.LocalSet(r)
	// z: a factor is zero, and so is the product, exactly.
	c.LocalGet(a)
	c.F64Const(0)
	c.Op(F32Eq + F64CmpDelta)
	c.LocalGet(b)
	c.F64Const(0)
	c.Op(F32Eq+F64CmpDelta, I32Or)
	c.LocalSet(z)
	m.NotFinite(k, r)
	m.AbsLess(k, r, dekkerTiny)
	m.AbsLess(k, a, dekkerBig)
	m.AbsLess(k, b, dekkerBig)
	c.Op(I32And, I32Eqz, I32Or)
	c.LocalGet(z)
	c.Op(I32Eqz, I32And, I32Or)
	m.Bail()
	e := m.Temp(k.Ty())
	m.TwoProduct(a, b, r, e)
	c.LocalGet(e)
	c.F64Const(0)
	c.Op(F32Ne + F64CmpDelta)
	c.LocalGet(z)
	c.Op(I32Eqz, I32And)
	m.Inexact()
}

// fdiv leaves a / b in r.
func (m *Emitter) Div(k K, a, b, r uint32) {
	c := m.C
	m.Operands(k, a, b)
	nz := m.Temp(I32)
	if !k.Dbl {
		// Rounded twice, to double and to single, the quotient is rounded
		// right; and the product of two singles is exact as a double.
		c.LocalGet(a)
		c.Op(F64PromoteF32)
		c.LocalGet(b)
		c.Op(F64PromoteF32, F32Div+F64Delta, F32DemoteF64)
		c.LocalSet(r)
		m.NotFinite(k, r)
		m.NotFinite(k, b)
		c.Op(I32Or)
		c.LocalGet(a)
		m.Const(k, 0)
		c.Op(k.Cmp(F32Ne))
		c.LocalTee(nz)
		m.AbsLess(k, r, 0x1p-126)
		c.Op(I32And, I32Or)
		m.Bail()
		c.LocalGet(r)
		c.Op(F64PromoteF32)
		c.LocalGet(b)
		c.Op(F64PromoteF32, F32Mul+F64Delta)
		c.LocalGet(a)
		c.Op(F64PromoteF32, F32Ne+F64CmpDelta)
		c.LocalGet(nz)
		c.Op(I32And)
		m.Inexact()
		return
	}
	c.LocalGet(a)
	c.LocalGet(b)
	c.Op(F32Div + F64Delta)
	c.LocalSet(r)
	m.NotFinite(k, r)
	m.AbsLess(k, b, dekkerBig)
	c.Op(I32Eqz, I32Or)
	c.LocalGet(a)
	c.F64Const(0)
	c.Op(F32Ne + F64CmpDelta)
	c.LocalTee(nz)
	m.AbsLess(k, r, dekkerTiny)
	m.AbsLess(k, r, dekkerBig)
	c.Op(I32Eqz, I32Or)
	m.AbsLess(k, a, dekkerTiny)
	c.Op(I32Or, I32And, I32Or)
	m.Bail()
	// Exact if r*b is a.
	p, e := m.Temp(k.Ty()), m.Temp(k.Ty())
	c.LocalGet(r)
	c.LocalGet(b)
	c.Op(F32Mul + F64Delta)
	c.LocalSet(p)
	m.TwoProduct(r, b, p, e)
	c.LocalGet(p)
	c.LocalGet(a)
	c.Op(F32Ne + F64CmpDelta)
	c.LocalGet(e)
	c.F64Const(0)
	c.Op(F32Ne+F64CmpDelta, I32Or)
	c.LocalGet(nz)
	c.Op(I32And)
	m.Inexact()
}

// fsqrt leaves the square root of a in r.
func (m *Emitter) Sqrt(k K, a, r uint32) {
	c := m.C
	m.Operands(k, a)
	// Not a negative number, a NaN or an infinity.
	c.LocalGet(a)
	m.Const(k, 0)
	c.Op(k.Cmp(F32Ge), I32Eqz)
	m.NotFinite(k, a)
	c.Op(I32Or)
	if !k.Dbl {
		m.Bail()
		c.LocalGet(a)
		c.Op(F64PromoteF32, F32Sqrt+F64Delta, F32DemoteF64)
		c.LocalTee(r)
		c.Op(F64PromoteF32)
		c.LocalGet(r)
		c.Op(F64PromoteF32, F32Mul+F64Delta)
		c.LocalGet(a)
		c.Op(F64PromoteF32, F32Ne+F64CmpDelta)
		m.Inexact()
		return
	}
	nz := m.Temp(I32)
	c.LocalGet(a)
	c.F64Const(0)
	c.Op(F32Ne + F64CmpDelta)
	c.LocalTee(nz)
	m.AbsLess(k, a, dekkerTiny)
	c.Op(I32And, I32Or)
	m.Bail()
	c.LocalGet(a)
	c.Op(F32Sqrt + F64Delta)
	c.LocalTee(r)
	c.LocalGet(r)
	c.Op(F32Mul + F64Delta)
	p, e := m.Temp(k.Ty()), m.Temp(k.Ty())
	c.LocalSet(p)
	m.TwoProduct(r, r, p, e)
	c.LocalGet(p)
	c.LocalGet(a)
	c.Op(F32Ne + F64CmpDelta)
	c.LocalGet(e)
	c.F64Const(0)
	c.Op(F32Ne+F64CmpDelta, I32Or)
	c.LocalGet(nz)
	c.Op(I32And)
	m.Inexact()
}

// twoSum leaves a + b in s and its error in e, exactly: Knuth's TwoSum.
func (m *Emitter) TwoSum(k K, a, b uint32) (s, e uint32) {
	c := m.C
	s, e = m.Temp(k.Ty()), m.Temp(k.Ty())
	bb := m.Temp(k.Ty())
	add, sub := k.Op(F32Add), k.Op(F32Sub)
	c.LocalGet(a)
	c.LocalGet(b)
	c.Op(add)
	c.LocalTee(s)
	c.LocalGet(a)
	c.Op(sub)
	c.LocalSet(bb)
	c.LocalGet(a)
	c.LocalGet(s)
	c.LocalGet(bb)
	c.Op(sub, sub)
	c.LocalGet(b)
	c.LocalGet(bb)
	c.Op(sub, add)
	c.LocalSet(e)
	return s, e
}

// roundOdd pushes the double in s rounded to odd with the error e that
// rounding it to nearest had: s itself if e is zero or s is odd, else the
// next double toward s + e.
func (m *Emitter) RoundOdd(s, e uint32) {
	c := m.C
	c.LocalGet(s)
	c.Op(I64ReinterpretF64)
	// +1 if e has the sign of s, -1 if not, where it is to be moved.
	c.I64Const(1)
	c.I64Const(-1)
	c.LocalGet(s)
	c.Op(I64ReinterpretF64)
	c.LocalGet(e)
	c.Op(I64ReinterpretF64, I64Xor)
	c.I64Const(0)
	c.Op(I64GeS)
	c.Select()
	c.LocalGet(e)
	c.F64Const(0)
	c.Op(F32Ne + F64CmpDelta)
	c.LocalGet(s)
	c.Op(I64ReinterpretF64)
	c.Op(I32WrapI64)
	c.I32Const(1)
	c.Op(I32And, I32Eqz, I32And, I64ExtendI32U, I64Mul, I64Add, F64ReinterpretI64)
}

// ffma leaves c0 + a*b in r, rounded once: for doubles, Dekker's product
// ph + pl, ph + c0 = sh + sl and sl + pl = vh + vl, both TwoSum, and then
// RN(sh + RO(vh + vl)), which Boldo and Melquiond prove the fused sum;
// it is exact if vl and the error of the last sum are zero. For singles,
// the product is exact as a double, and the sum rounded to odd as a double
// rounds to nearest as a single as the sum would.
func (m *Emitter) FMA(k K, c0, a, b, r uint32) {
	m.Operands(k, c0, a, b)
	if !m.Fused || m.Sticky == nil {
		m.exactFMA(k, c0, a, b, r)
		return
	}
	c := m.C
	m.Sticky()
	c.If(Void)
	m.FusedFMA(k, c0, a, b, r)
	c.Else()
	m.exactFMA(k, c0, a, b, r)
	c.End()
}

// FusedFMA leaves c0 + a*b in r by the host's fused multiply-add, for a
// guest that has Inexact raised already, and leaves for the interpreter
// unless the sum raises nothing but Inexact (FusedOK).
func (m *Emitter) FusedFMA(k K, c0, a, b, r uint32) {
	c := m.C
	splat, madd, extract := uint32(F32x4Splat), uint32(F32x4RelaxedMadd), uint32(F32x4Extract)
	if k.Dbl {
		splat, madd, extract = F64x2Splat, F64x2RelaxedMadd, F64x2Extract
	}
	for _, l := range []uint32{a, b, c0} {
		c.LocalGet(l)
		c.SIMD(splat)
	}
	c.SIMD(madd)
	c.SIMDLane(extract, 0)
	c.LocalSet(r)
	// A finite sum of at least the bound, or an exact zero.
	c.LocalGet(r)
	c.Op(k.Op(F32Abs))
	m.Const(k, FusedLeast(k))
	c.Op(k.Cmp(F32Ge))
	m.AbsLess(k, r, math.Inf(1))
	c.Op(I32And)
	zero := func(l uint32) {
		c.LocalGet(l)
		m.Const(k, 0)
		c.Op(k.Cmp(F32Eq))
	}
	zero(r)
	zero(c0)
	zero(a)
	zero(b)
	c.Op(I32Or, I32And)
	c.LocalGet(c0)
	c.Op(k.Op(F32Abs))
	m.Const(k, fusedCancels(k))
	c.Op(k.Cmp(F32Ge), I32Or, I32And, I32Or, I32Eqz)
	m.Bail()
}

// fusedCancels is the least magnitude of an addend of format k that a
// product cancels exactly wherever their fused sum is zero: the product is
// as large then, and its last bit, 105 or 47 places below its first, is one
// that the format still has. A sum other than zero is no less than that
// bit, and does not round to zero.
func fusedCancels(k K) float64 {
	if k.Dbl {
		return 0x1p-900
	}
	return 0x1p-75
}

// FusedLeast is the least magnitude of a fused sum of format k that
// FusedFMA keeps: twice the least normal number, which a tiny sum does not
// round to, whether the guest tells tininess before rounding (AArch64) or
// after (x86-64). Besides, a sum that raises nothing but Inexact is a
// finite one, which no NaN or infinite operand and no overflow gives, or an
// exact zero: from a zero addend and a zero factor, or from a product that
// cancels the addend (fusedCancels). Anything else is the interpreter's.
func FusedLeast(k K) float64 {
	if k.Dbl {
		return 0x1p-1021
	}
	return 0x1p-125
}

// exactFMA is FMA by arithmetic that rounds as the guest does.
func (m *Emitter) exactFMA(k K, c0, a, b, r uint32) {
	c := m.C
	D := Double
	if !k.Dbl {
		a64, b64, c64 := m.Temp(F64), m.Temp(F64), m.Temp(F64)
		for i, l := range [3]uint32{a, b, c0} {
			c.LocalGet(l)
			c.Op(F64PromoteF32)
			c.LocalSet([3]uint32{a64, b64, c64}[i])
		}
		m.NotFinite(k, a)
		m.NotFinite(k, b)
		m.NotFinite(k, c0)
		c.Op(I32Or, I32Or)
		m.Bail()
		p := m.Temp(F64)
		c.LocalGet(a64)
		c.LocalGet(b64)
		c.Op(F32Mul + F64Delta)
		c.LocalSet(p)
		s, e := m.TwoSum(D, p, c64)
		so := m.Temp(F64)
		m.RoundOdd(s, e)
		c.LocalTee(so)
		c.Op(F32DemoteF64)
		c.LocalSet(r)
		m.NotFinite(k, r)
		m.AbsLess(D, so, 0x1p-126)
		c.LocalGet(so)
		c.F64Const(0)
		c.Op(F32Ne+F64CmpDelta, I32And, I32Or)
		m.Bail()
		c.LocalGet(e)
		c.F64Const(0)
		c.Op(F32Ne + F64CmpDelta)
		c.LocalGet(r)
		c.Op(F64PromoteF32)
		c.LocalGet(so)
		c.Op(F32Ne+F64CmpDelta, I32Or)
		m.Inexact()
		return
	}
	ne, eq := byte(F32Ne+F64CmpDelta), byte(F32Eq+F64CmpDelta)
	// zp: a factor is zero, and so the product, exactly; one that
	// underflows to zero is not.
	ph, zp := m.Temp(F64), m.Temp(I32)
	c.LocalGet(a)
	c.LocalGet(b)
	c.Op(F32Mul + F64Delta)
	c.LocalSet(ph)
	c.LocalGet(a)
	c.F64Const(0)
	c.Op(eq)
	c.LocalGet(b)
	c.F64Const(0)
	c.Op(eq, I32Or)
	c.LocalSet(zp)
	// Within Dekker's bounds and far from overflow and underflow.
	m.AbsLess(D, a, dekkerBig)
	m.AbsLess(D, b, dekkerBig)
	m.AbsLess(D, c0, 0x1p1000)
	c.Op(I32And, I32And, I32Eqz)
	m.AbsLess(D, ph, dekkerTiny)
	m.AbsLess(D, ph, 0x1p1000)
	c.Op(I32Eqz, I32Or)
	c.LocalGet(zp)
	c.Op(I32Eqz, I32And, I32Or)
	m.AbsLess(D, c0, 0x1p-900)
	c.LocalGet(c0)
	c.F64Const(0)
	c.Op(ne, I32And, I32Or)
	m.Bail()
	pl := m.Temp(F64)
	m.TwoProduct(a, b, ph, pl)
	sh, sl := m.TwoSum(D, ph, c0)
	vh, vl := m.TwoSum(D, sl, pl)
	v := m.Temp(F64)
	m.RoundOdd(vh, vl)
	c.LocalSet(v)
	z, e2 := m.TwoSum(D, sh, v)
	// A product of zero: the sum, which is exact.
	c.LocalGet(ph)
	c.LocalGet(c0)
	c.Op(F32Add + F64Delta)
	c.LocalGet(z)
	c.LocalGet(zp)
	c.Select()
	c.LocalSet(r)
	m.NotFinite(D, r)
	m.AbsLess(D, r, 0x1p-900)
	c.LocalGet(r)
	c.F64Const(0)
	c.Op(ne, I32And, I32Or)
	m.Bail()
	c.LocalGet(vl)
	c.F64Const(0)
	c.Op(ne)
	c.LocalGet(e2)
	c.F64Const(0)
	c.Op(ne, I32Or)
	c.LocalGet(zp)
	c.Op(I32Eqz, I32And)
	m.Inexact()
}

// fround pushes x, a double, rounded to an integral value in mode.
func (m *Emitter) Round(x uint32, mode int) {
	c := m.C
	if mode != RoundAway {
		c.LocalGet(x)
		c.Op([4]byte{F32Nearest, F32Ceil, F32Floor, F32Trunc}[mode] + F64Delta)
		return
	}
	// trunc(x), and one away from zero if what it cut is a half or more:
	// x - trunc(x) is exact.
	tr := m.Temp(F64)
	c.LocalGet(x)
	c.Op(F32Trunc + F64Delta)
	c.LocalTee(tr)
	c.F64Const(1)
	c.LocalGet(x)
	c.Op(F32Copysign+F64Delta, F32Add+F64Delta)
	c.LocalGet(tr) // which keeps the sign of a zero
	c.LocalGet(x)
	c.LocalGet(tr)
	c.Op(F32Sub+F64Delta, F32Abs+F64Delta)
	c.F64Const(0.5)
	c.Op(F32Ge + F64CmpDelta)
	c.Select()
}

// ftoInt pushes x, of format k, converted to an integer of bits bits,
// unsigned or not, rounded in mode: the interpreter's toFixed, of what is
// in range; what is not, or a NaN, is the interpreter's.
func (m *Emitter) ToInt(k K, x uint32, bits int, unsigned bool, mode int) {
	c := m.C
	if !k.Dbl {
		xd := m.Temp(F64)
		c.LocalGet(x)
		c.Op(F64PromoteF32)
		c.LocalSet(xd)
		x = xd
	}
	r := m.Temp(F64)
	m.Round(x, mode)
	c.LocalSet(r)
	lo, hi := -math.Ldexp(1, bits-1), math.Ldexp(1, bits-1)
	if unsigned {
		lo, hi = 0, math.Ldexp(1, bits)
	}
	c.LocalGet(r)
	c.F64Const(lo)
	c.Op(F32Ge + F64CmpDelta)
	c.LocalGet(r)
	c.F64Const(hi)
	c.Op(F32Lt+F64CmpDelta, I32And, I32Eqz)
	m.Bail()
	c.LocalGet(r)
	c.LocalGet(x)
	c.Op(F32Ne + F64CmpDelta)
	m.Inexact()
	c.LocalGet(r)
	u := uint32(0)
	if unsigned {
		u = 1
	}
	c.TruncSat(I64TruncSatF32S + 2 + u)
	if bits == 32 {
		c.Op(I32WrapI64, I64ExtendI32U)
	}
}

// fromInt leaves in r, of format k, the integer of bits bits that push
// pushes (an i64, or an i32 if bits is 32), unsigned or not, rounded to
// nearest; and raises Inexact if it is not exact.
func (m *Emitter) FromInt(k K, push func(), bits int, unsigned bool, r uint32) {
	c := m.C
	u := byte(0)
	if unsigned {
		u = 1
	}
	convert := func(to K) {
		switch {
		case to.Dbl && bits == 32:
			c.Op(F64ConvertI32S + u)
		case to.Dbl:
			c.Op(F64ConvertI64S + u)
		case bits == 32:
			c.Op(F32ConvertI32S + u)
		default:
			c.Op(F32ConvertI64S + u)
		}
	}
	push()
	convert(k)
	c.LocalSet(r)
	switch {
	case k.Dbl && bits == 32: // exact
	case bits == 32:
		c.LocalGet(r)
		c.Op(F64PromoteF32)
		push()
		convert(Double)
		c.Op(F32Ne + F64CmpDelta)
		m.Inexact()
	default:
		c.LocalGet(r)
		if k.Dbl {
			c.TruncSat(I64TruncSatF32S + 2 + uint32(u))
		} else {
			c.TruncSat(I64TruncSatF32S + uint32(u))
		}
		push()
		c.Op(I64Ne)
		c.LocalGet(r)
		m.Const(k, math.Ldexp(1, 63+int(u)))
		c.Op(k.Cmp(F32Ge), I32Or)
		m.Inexact()
	}
}
