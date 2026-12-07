package a64

import (
	"math"
	"math/bits"
)

// Floating point as the Arm ARM defines it (FPUnpack, FPRound and the
// operations built on them), computed exactly with integers: every result is
// the infinitely precise one, rounded once.

// An fpFormat is a binary interchange format.
type fpFormat struct {
	size int    // bytes
	exp  uint32 // exponent bits
	frac uint32 // fraction bits
	bias int
	sign uint64 // the sign bit
	inf  uint64 // +infinity: the exponent all ones
	half bool   // IEEE half precision, which FZ16 and AHP apply to
}

func newFormat(size int, exp, frac uint32, half bool) fpFormat {
	return fpFormat{
		size: size, exp: exp, frac: frac, bias: 1<<(exp-1) - 1,
		sign: 1 << (exp + frac), inf: (1<<exp - 1) << frac, half: half,
	}
}

var (
	FpHalf   = newFormat(2, 5, 10, true)
	FpSingle = newFormat(4, 8, 23, false)
	FpDouble = newFormat(8, 11, 52, false)
	fpBF16   = newFormat(2, 8, 7, false)
)

// format is the IEEE format of size bytes: 2, 4 or 8.
func format(size int) fpFormat {
	switch size {
	case 2:
		return FpHalf
	case 4:
		return FpSingle
	}
	return FpDouble
}

func (f fpFormat) bits() uint32         { return 8 * uint32(f.size) }
func (f fpFormat) fracMask() uint64     { return 1<<f.frac - 1 }
func (f fpFormat) quiet() uint64        { return 1 << (f.frac - 1) }
func (f fpFormat) zero(neg bool) uint64 { return f.sign * bit(neg) }
func (f fpFormat) infinity(neg bool) uint64 {
	return f.zero(neg) | f.inf
}
func (f fpFormat) maxNormal(neg bool) uint64 {
	return f.zero(neg) | (f.inf - 1<<f.frac) | f.fracMask()
}
func (f fpFormat) isNaN(x uint64) bool { return x&^f.sign > f.inf }

// Rounding modes: FPCR.RMode, and two that instructions choose.
const (
	roundNearest = iota // to nearest, ties to even
	roundPlus           // towards +infinity
	roundMinus          // towards -infinity
	roundZero
	roundAway // to nearest, ties away from zero
	roundOdd  // towards zero, and odd if inexact
)

// fpKind classifies an unpacked number.
type fpKind uint8

const (
	kZero fpKind = iota
	kDenormal
	kNormal
	kInf
	kQNaN
	kSNaN
)

func (k fpKind) nan() bool    { return k >= kQNaN }
func (k fpKind) finite() bool { return k <= kNormal }

// An unpacked number is mant * 2^exp, with mant normalized to bit 63 if it
// is not zero.
type unpacked struct {
	kind fpKind
	neg  bool
	exp  int
	mant uint64
}

// An fpEnv is the FPCR that an operation runs with and the exceptions that
// it raised (cumulative FPSR bits).
type fpEnv struct {
	fpcr  uint32
	flags uint32
}

func (e *fpEnv) raise(flags uint32) { e.flags |= flags }

func (e *fpEnv) ah() bool { return e.fpcr&FpcrAH != 0 }

func (e *fpEnv) mode() int { return int(e.fpcr >> 22 & 3) }

// quiet is the FPCR that BFloat16 arithmetic and the estimates run with
// while FPCR.AH is set: denormal numbers flushed, rounding to nearest and,
// for the caller to see to, no exceptions.
func (e *fpEnv) quiet() uint32 { return e.fpcr&^FpcrRMode | FpcrFIZ | FpcrFZ }

// bfMulAdd is BFMLALB and BFMLALT: acc plus the product of two BFloat16
// numbers made singles, fused, as FPCR says or, with AH set, quietly.
func (e *fpEnv) bfMulAdd(acc, x, y uint64) uint64 {
	if !e.ah() {
		return e.fma(FpSingle, acc, x<<16, y<<16)
	}
	o := fpEnv{fpcr: e.quiet()}
	return o.fma(FpSingle, acc, x<<16, y<<16)
}

// with runs f with another FPCR, and keeps the exceptions it raises.
func (e *fpEnv) with(fpcr uint32, f func(*fpEnv) uint64) uint64 {
	o := fpEnv{fpcr: fpcr}
	r := f(&o)
	e.flags |= o.flags
	return r
}

// defaultNaN is FPDefaultNaN: negative while FPCR.AH is set.
func (e *fpEnv) defaultNaN(f fpFormat) uint64 {
	return f.zero(e.ah()) | f.inf | f.quiet()
}

// unpack is FPUnpackBase with the FPCR it is given. fpexc says whether it
// may raise Input Denormal.
func unpackWith(f fpFormat, x uint64, fpcr uint32, e *fpEnv, fpexc bool) unpacked {
	u := unpacked{neg: x&f.sign != 0}
	expField := int(x >> f.frac & (1<<f.exp - 1))
	frac := x & f.fracMask()
	allOnes := expField == 1<<f.exp-1
	switch {
	case expField == 0:
		if frac == 0 {
			return u
		}
		if f.half {
			if fpcr&FpcrFZ16 != 0 {
				return u
			}
		} else {
			altfp := fpcr&FpcrAH != 0
			fz := fpcr&FpcrFZ != 0 && !altfp
			if fz || fpcr&FpcrFIZ != 0 {
				if fz && fpexc {
					e.raise(fpDenormal)
				}
				return u
			}
		}
		u.kind = kDenormal
		u.exp = 1 - f.bias - int(f.frac)
		u.mant = frac
	case allOnes && !(f.half && fpcr&FpcrAHP != 0):
		switch {
		case frac == 0:
			u.kind = kInf
		case frac&f.quiet() != 0:
			u.kind = kQNaN
		default:
			u.kind = kSNaN
		}
		return u
	default:
		u.kind = kNormal
		u.exp = expField - f.bias - int(f.frac)
		u.mant = frac | 1<<f.frac
	}
	n := bits.LeadingZeros64(u.mant)
	u.mant <<= n
	u.exp -= n
	return u
}

// unpack is FPUnpack: AHP does not apply.
func (e *fpEnv) unpack(f fpFormat, x uint64) unpacked {
	return unpackWith(f, x, e.fpcr&^FpcrAHP, e, true)
}

// unpackCV is FPUnpackCV, for conversions: FZ16 does not apply.
func (e *fpEnv) unpackCV(f fpFormat, x uint64) unpacked {
	return unpackWith(f, x, e.fpcr&^FpcrFZ16, e, true)
}

// processDenorm is FPProcessDenorm: with FPCR.AH set, an input that is
// denormal, and was not flushed, raises Input Denormal, but in half
// precision.
func (e *fpEnv) processDenorm(f fpFormat, kinds ...fpKind) {
	if !e.ah() || f.half {
		return
	}
	for _, k := range kinds {
		if k == kDenormal {
			e.raise(fpDenormal)
			return
		}
	}
}

// processNaN is FPProcessNaN.
func (e *fpEnv) processNaN(f fpFormat, k fpKind, x uint64, fpexc bool) uint64 {
	if k == kSNaN {
		x |= f.quiet()
		if fpexc {
			e.raise(fpInvalid)
		}
	}
	if e.fpcr&FpcrDN != 0 {
		return e.defaultNaN(f)
	}
	return x
}

// processNaNs is FPProcessNaNs: done says that one of x and y is a NaN and
// the result is the NaN that it gives.
func (e *fpEnv) processNaNs(f fpFormat, a, b unpacked, x, y uint64, fpexc bool) (uint64, bool) {
	switch {
	case e.ah() && a.kind.nan() && b.kind.nan():
		k := kQNaN
		if a.kind == kSNaN || b.kind == kSNaN {
			k = kSNaN
		}
		return e.processNaN(f, k, x, fpexc), true
	case a.kind == kSNaN:
		return e.processNaN(f, a.kind, x, fpexc), true
	case b.kind == kSNaN:
		return e.processNaN(f, b.kind, y, fpexc), true
	case a.kind == kQNaN:
		return e.processNaN(f, a.kind, x, fpexc), true
	case b.kind == kQNaN:
		return e.processNaN(f, b.kind, y, fpexc), true
	}
	return 0, false
}

// processNaNs3 is FPProcessNaNs3, for the addend a and the factors b and c
// of a fused multiply-add. conv turns the NaN of b or c into the result's
// format (FPProcessNaNs3H, where they are half and the result single).
func (e *fpEnv) processNaNs3(fa, fbc fpFormat, a, b, c unpacked, x, y, z uint64, conv func(uint64) uint64) (uint64, bool) {
	anyS := a.kind == kSNaN || b.kind == kSNaN || c.kind == kSNaN
	kn := kQNaN
	if anyS {
		kn = kSNaN
	}
	ah := e.ah()
	switch {
	case ah && a.kind.nan() && b.kind.nan() && c.kind.nan(),
		ah && b.kind.nan() && (a.kind.nan() || c.kind.nan()):
		return conv(e.processNaN(fbc, kn, y, true)), true
	case ah && c.kind.nan() && a.kind.nan():
		return conv(e.processNaN(fbc, kn, z, true)), true
	case a.kind == kSNaN:
		return e.processNaN(fa, a.kind, x, true), true
	case b.kind == kSNaN:
		return conv(e.processNaN(fbc, b.kind, y, true)), true
	case c.kind == kSNaN:
		return conv(e.processNaN(fbc, c.kind, z, true)), true
	case a.kind == kQNaN:
		return e.processNaN(fa, a.kind, x, true), true
	case b.kind == kQNaN:
		return conv(e.processNaN(fbc, b.kind, y, true)), true
	case c.kind == kQNaN:
		return conv(e.processNaN(fbc, c.kind, z, true)), true
	}
	return 0, false
}

// A u128 is an unsigned 128-bit integer.
type u128 struct{ hi, lo uint64 }

func (a u128) isZero() bool { return a.hi|a.lo == 0 }

func (a u128) less(b u128) bool { return a.hi < b.hi || a.hi == b.hi && a.lo < b.lo }

func (a u128) add(b u128) u128 {
	lo, c := bits.Add64(a.lo, b.lo, 0)
	return u128{a.hi + b.hi + c, lo}
}

func (a u128) sub(b u128) u128 {
	lo, c := bits.Sub64(a.lo, b.lo, 0)
	return u128{a.hi - b.hi - c, lo}
}

func (a u128) shl(n uint) u128 {
	switch {
	case n == 0:
		return a
	case n >= 128:
		return u128{}
	case n >= 64:
		return u128{a.lo << (n - 64), 0}
	}
	return u128{a.hi<<n | a.lo>>(64-n), a.lo << n}
}

// shr shifts right, and says whether a one bit went out.
func (a u128) shr(n uint) (u128, bool) {
	switch {
	case n == 0:
		return a, false
	case n >= 128:
		return u128{}, !a.isZero()
	case n >= 64:
		return u128{0, a.hi >> (n - 64)}, a.lo != 0 || a.hi<<(128-n) != 0
	}
	return u128{a.hi >> n, a.lo>>n | a.hi<<(64-n)}, a.lo<<(64-n) != 0
}

func (a u128) leadingZeros() int {
	if a.hi != 0 {
		return bits.LeadingZeros64(a.hi)
	}
	return 64 + bits.LeadingZeros64(a.lo)
}

// bitAt is bit n of a.
func (a u128) bitAt(n uint) bool {
	if n >= 64 {
		return a.hi>>(n-64)&1 != 0
	}
	return a.lo>>n&1 != 0
}

// An exact number is (mant + d) * 2^exp, where d is 0, or between 0 and 1
// if sticky.
type exact struct {
	neg    bool
	exp    int
	mant   u128
	sticky bool
}

func (x exact) isZero() bool { return x.mant.isZero() && !x.sticky }

func exactOf(u unpacked) exact { return exact{neg: u.neg, exp: u.exp, mant: u128{0, u.mant}} }

// align puts the top bit of x's mantissa at bit 125, which leaves room to
// add another, and says whether a one bit went out at the bottom.
func (x exact) align() exact {
	if x.mant.isZero() {
		return x
	}
	n := x.mant.leadingZeros() - 2
	if n >= 0 {
		x.mant = x.mant.shl(uint(n))
	} else {
		var out bool
		x.mant, out = x.mant.shr(uint(-n))
		x.sticky = x.sticky || out
	}
	x.exp -= n
	return x
}

// sum is x + y, exactly but for the sticky bit.
func sum(x, y exact) exact {
	if x.isZero() {
		return y
	}
	if y.isZero() {
		return x
	}
	x, y = x.align(), y.align()
	if x.exp < y.exp || x.exp == y.exp && x.mant.less(y.mant) {
		x, y = y, x
	}
	d := uint(x.exp - y.exp)
	ym, out := y.mant.shr(d)
	sticky := x.sticky || y.sticky || out
	r := exact{neg: x.neg, exp: x.exp, sticky: sticky}
	if x.neg == y.neg {
		r.mant = x.mant.add(ym)
		return r
	}
	r.mant = x.mant.sub(ym)
	if sticky && (y.sticky || out) && !x.sticky {
		// What y lost is subtracted: one less, and still inexact.
		r.mant = r.mant.sub(u128{0, 1})
	}
	return r
}

// product is x * y.
func product(x, y unpacked) exact {
	hi, lo := bits.Mul64(x.mant, y.mant)
	return exact{neg: x.neg != y.neg, exp: x.exp + y.exp, mant: u128{hi, lo}}
}

// quotient is x / y for y that is not zero.
func quotient(x, y unpacked) exact {
	hi, lo, exp := x.mant, uint64(0), x.exp-y.exp-64
	if hi >= y.mant {
		hi, lo, exp = hi>>1, hi<<63, exp+1
	}
	q, rem := bits.Div64(hi, lo, y.mant)
	return exact{neg: x.neg != y.neg, exp: exp, mant: u128{0, q}, sticky: rem != 0}
}

// root is the square root of x, which is not negative.
func root(x unpacked) exact {
	r := u128{x.mant, 0}
	exp := x.exp - 64
	if exp&1 != 0 {
		r, _ = r.shr(1)
		exp++
	}
	q, ok := isqrt128(r)
	return exact{exp: exp / 2, mant: u128{0, q}, sticky: !ok}
}

// isqrt128 is the integer square root of a, and whether it is exact: the
// digit by digit method, two bits of a for each bit of the root.
func isqrt128(a u128) (uint64, bool) {
	var q uint64
	var rem u128
	for k := 63; k >= 0; k-- {
		var pair uint64
		if k >= 32 {
			pair = a.hi >> (2 * (k - 32)) & 3
		} else {
			pair = a.lo >> (2 * k) & 3
		}
		rem = rem.shl(2)
		rem.lo |= pair
		trial := u128{0, q}.shl(2)
		trial.lo |= 1
		q <<= 1
		if !rem.less(trial) {
			rem = rem.sub(trial)
			q |= 1
		}
	}
	return q, rem.isZero()
}

// round is FPRoundBase for x in format f with FPCR fpcr: the number
// rounded, with the exceptions that it raises if fpexc.
func (e *fpEnv) round(f fpFormat, x exact, mode int, fpcr uint32, fpexc bool) uint64 {
	raise := func(flags uint32) {
		if fpexc {
			e.raise(flags)
		}
	}
	n := x.mant.leadingZeros()
	m := x.mant.shl(uint(n))
	exponent := x.exp - n + 127 // x is in [2^exponent, 2^(exponent+1))
	F := int(f.frac)
	E := int(f.exp)
	minExp := 1 - f.bias
	altfp := fpcr&FpcrAH != 0
	fz := fpcr&FpcrFZ != 0
	if f.half {
		fz = fpcr&FpcrFZ16 != 0
	}
	if !altfp && fz && exponent < minExp {
		raise(fpUnderflow)
		return f.zero(x.neg)
	}

	// extract gives the integer part of m >> s, and the error: whether it
	// is above, at or below one half.
	extract := func(s int) (mant uint64, half, rest bool) {
		switch {
		case s > 128:
			return 0, false, true
		case s == 128:
			_, below := u128{m.hi &^ (1 << 63), m.lo}.shr(0)
			return 0, true, below || !u128{m.hi &^ (1 << 63), m.lo}.isZero() || x.sticky
		}
		q, _ := m.shr(uint(s))
		half = m.bitAt(uint(s - 1))
		_, rest = m.shr(uint(s - 1))
		return q.lo, half, rest || x.sticky
	}
	roundUp := func(mant uint64, half, rest bool) bool {
		switch mode {
		case roundNearest:
			return half && (rest || mant&1 != 0)
		case roundPlus:
			return (half || rest) && !x.neg
		case roundMinus:
			return (half || rest) && x.neg
		case roundAway:
			return half
		}
		return false
	}

	biasedUnc := exponent - minExp + 1
	biased := max(biasedUnc, 0)
	shift := 127 - F
	if biased == 0 {
		shift += minExp - exponent
	}
	mant, half, rest := extract(shift)
	inexact := half || rest

	if !altfp && biased == 0 && inexact {
		raise(fpUnderflow)
	}
	if altfp {
		// Underflow is decided after rounding, as if the exponent had no
		// lower bound.
		mu, hu, ru := extract(127 - F)
		if roundUp(mu, hu, ru) {
			mu++
			if mu == 1<<(F+1) {
				biasedUnc++
			}
		}
		if biasedUnc < 1 {
			if fz {
				raise(fpUnderflow | fpInexact)
				return f.zero(x.neg)
			}
			if inexact {
				raise(fpUnderflow)
			}
		}
	}
	overflowToInf := mode == roundNearest || mode == roundAway || mode == roundPlus && !x.neg || mode == roundMinus && x.neg
	if roundUp(mant, half, rest) {
		mant++
		if mant == 1<<F {
			biased = 1
		}
		if mant == 1<<(F+1) {
			biased++
			mant >>= 1
		}
	}
	if inexact && mode == roundOdd {
		mant |= 1
	}
	var r uint64
	if !f.half || fpcr&FpcrAHP == 0 {
		if biased >= 1<<E-1 {
			if overflowToInf {
				r = f.infinity(x.neg)
			} else {
				r = f.maxNormal(x.neg)
			}
			raise(fpOverflow)
			inexact = true
		} else {
			r = f.zero(x.neg) | uint64(biased)<<F | mant&f.fracMask()
		}
	} else {
		if biased >= 1<<E {
			r = f.zero(x.neg) | (f.sign - 1)
			raise(fpInvalid)
			inexact = false
		} else {
			r = f.zero(x.neg) | uint64(biased)<<F | mant&f.fracMask()
		}
	}
	if inexact {
		raise(fpInexact)
	}
	return r
}

// roundArith is FPRound: AHP does not apply.
func (e *fpEnv) roundArith(f fpFormat, x exact, mode int) uint64 {
	return e.round(f, x, mode, e.fpcr&^FpcrAHP, true)
}

// roundOrZero rounds x, and gives the zero that the rounding mode says if
// it is exactly zero.
func (e *fpEnv) roundOrZero(f fpFormat, x exact, mode int) uint64 {
	if x.isZero() {
		return f.zero(mode == roundMinus)
	}
	return e.roundArith(f, x, mode)
}

// Operations of two operands.

func (e *fpEnv) add(f fpFormat, x, y uint64) uint64 { return e.addSub(f, x, y, false) }
func (e *fpEnv) sub(f fpFormat, x, y uint64) uint64 { return e.addSub(f, x, y, true) }

func (e *fpEnv) addSub(f fpFormat, x, y uint64, subtract bool) uint64 {
	a, b := e.unpack(f, x), e.unpack(f, y)
	if r, done := e.processNaNs(f, a, b, x, y, true); done {
		return r
	}
	bneg := b.neg != subtract
	var r uint64
	switch {
	case a.kind == kInf && b.kind == kInf && a.neg != bneg:
		r = e.defaultNaN(f)
		e.raise(fpInvalid)
	case a.kind == kInf:
		r = f.infinity(a.neg)
	case b.kind == kInf:
		r = f.infinity(bneg)
	case a.kind == kZero && b.kind == kZero && a.neg == bneg:
		r = f.zero(a.neg)
	default:
		b.neg = bneg
		r = e.roundOrZero(f, sum(exactOf(a), exactOf(b)), e.mode())
	}
	e.processDenorm(f, a.kind, b.kind)
	return r
}

func (e *fpEnv) mul(f fpFormat, x, y uint64) uint64 { return e.mulx(f, x, y, false) }

// mulx is FPMul, or FPMulX, whose zero times infinity is two.
func (e *fpEnv) mulx(f fpFormat, x, y uint64, extended bool) uint64 {
	a, b := e.unpack(f, x), e.unpack(f, y)
	if r, done := e.processNaNs(f, a, b, x, y, true); done {
		return r
	}
	neg := a.neg != b.neg
	var r uint64
	switch {
	case a.kind == kInf && b.kind == kZero || a.kind == kZero && b.kind == kInf:
		if extended {
			r = f.zero(neg) | e.constant(f, 2)
		} else {
			r = e.defaultNaN(f)
			e.raise(fpInvalid)
		}
	case a.kind == kInf || b.kind == kInf:
		r = f.infinity(neg)
	case a.kind == kZero || b.kind == kZero:
		r = f.zero(neg)
	default:
		r = e.roundArith(f, product(a, b), e.mode())
	}
	e.processDenorm(f, a.kind, b.kind)
	return r
}

// constant is the encoding of a small positive power of two, or 1.5.
func (e *fpEnv) constant(f fpFormat, v float64) uint64 {
	switch v {
	case 2:
		return uint64(f.bias+1) << f.frac
	case 1.5:
		return uint64(f.bias)<<f.frac | f.quiet()
	}
	panic("constant")
}

func (e *fpEnv) div(f fpFormat, x, y uint64) uint64 {
	a, b := e.unpack(f, x), e.unpack(f, y)
	if r, done := e.processNaNs(f, a, b, x, y, true); done {
		return r
	}
	neg := a.neg != b.neg
	var r uint64
	switch {
	case a.kind == kInf && b.kind == kInf, a.kind == kZero && b.kind == kZero:
		r = e.defaultNaN(f)
		e.raise(fpInvalid)
	case a.kind == kInf || b.kind == kZero:
		r = f.infinity(neg)
		if a.kind != kInf {
			e.raise(fpDivZero)
		}
	case a.kind == kZero || b.kind == kInf:
		r = f.zero(neg)
	default:
		r = e.roundArith(f, quotient(a, b), e.mode())
	}
	e.processDenorm(f, a.kind, b.kind)
	return r
}

func (e *fpEnv) sqrt(f fpFormat, x uint64) uint64 {
	a := e.unpack(f, x)
	switch {
	case a.kind.nan():
		return e.processNaN(f, a.kind, x, true)
	case a.kind == kZero:
		return f.zero(a.neg)
	case a.kind == kInf && !a.neg:
		return f.infinity(false)
	case a.neg:
		e.raise(fpInvalid)
		return e.defaultNaN(f)
	}
	r := e.roundArith(f, root(a), e.mode())
	e.processDenorm(f, a.kind)
	return r
}

// fma is FPMulAdd: a + x*y with one rounding.
func (e *fpEnv) fma(f fpFormat, a, x, y uint64) uint64 {
	return e.fmaMixed(f, f, a, x, y, nil)
}

// fmaMixed is FPMulAdd of an addend a of format fa and factors x and y of
// format fxy, which conv widens (FPMulAddH), or of the same format.
func (e *fpEnv) fmaMixed(fa, fxy fpFormat, a, x, y uint64, conv func(uint64) uint64) uint64 {
	ua, ux, uy := e.unpack(fa, a), e.unpack(fxy, x), e.unpack(fxy, y)
	if conv == nil {
		conv = func(v uint64) uint64 { return v }
	}
	inf1, zero1 := ux.kind == kInf, ux.kind == kZero
	inf2, zero2 := uy.kind == kInf, uy.kind == kZero
	r, done := e.processNaNs3(fa, fxy, ua, ux, uy, a, x, y, conv)
	if !e.ah() && ua.kind == kQNaN && (inf1 && zero2 || zero1 && inf2) {
		r = e.defaultNaN(fa)
		e.raise(fpInvalid)
	}
	if done {
		return r
	}
	signP := ux.neg != uy.neg
	infP, zeroP := inf1 || inf2, zero1 || zero2
	infA, zeroA := ua.kind == kInf, ua.kind == kZero
	invalid := inf1 && zero2 || zero1 && inf2 || infA && infP && ua.neg != signP
	switch {
	case invalid:
		r = e.defaultNaN(fa)
		e.raise(fpInvalid)
	case infA && !ua.neg || infP && !signP:
		r = fa.infinity(false)
	case infA || infP:
		r = fa.infinity(true)
	case zeroA && zeroP && ua.neg == signP:
		r = fa.zero(ua.neg)
	default:
		p := exact{neg: signP}
		if !zeroP {
			p = product(ux, uy)
		}
		r = e.roundOrZero(fa, sum(exactOf(ua), p), e.mode())
	}
	if !invalid {
		if fa == fxy {
			e.processDenorm(fa, ua.kind, ux.kind, uy.kind)
		} else {
			e.processDenorm(fa, ua.kind) // factors of half precision raise nothing
		}
	}
	return r
}

// neg is FPNeg: with FPCR.AH set a NaN stays as it is.
func (e *fpEnv) neg(f fpFormat, x uint64) uint64 {
	if e.ah() && f.isNaN(x) {
		return x
	}
	return x ^ f.sign
}

// abs is FPAbs, likewise.
func (e *fpEnv) abs(f fpFormat, x uint64) uint64 {
	if e.ah() && f.isNaN(x) {
		return x
	}
	return x &^ f.sign
}

// minMax is FPMax (max) or FPMin. alt is FEAT_AFP's handling of zeros of
// both signs and of NaNs, which FMAX and FMIN have while FPCR.AH is set.
func (e *fpEnv) minMax(f fpFormat, x, y uint64, max, alt bool) uint64 {
	a, b := e.unpack(f, x), e.unpack(f, y)
	if alt && a.kind == kZero && b.kind == kZero && a.neg != b.neg {
		return f.zero(b.neg)
	}
	if alt && (a.kind.nan() || b.kind.nan()) {
		e.raise(fpInvalid)
		if b.kind == kZero {
			return f.zero(b.neg)
		}
		return y
	}
	if r, done := e.processNaNs(f, a, b, x, y, true); done {
		return r
	}
	pick, pickX := b, false
	if c := compareUnpacked(a, b); c > 0 == max && c != 0 {
		pick, pickX = a, true
	}
	var r uint64
	switch pick.kind {
	case kInf:
		r = f.infinity(pick.neg)
	case kZero:
		if max {
			r = f.zero(a.neg && b.neg)
		} else {
			r = f.zero(a.neg || b.neg)
		}
	default:
		// FMAX and FMIN with FPCR.AH set give a denormal number as it
		// is; the others round it, which may flush it.
		fpcr := e.fpcr
		if alt {
			fpcr &^= FpcrFZ | FpcrFZ16
		}
		r = e.with(fpcr, func(o *fpEnv) uint64 { return o.roundArith(f, exactOf(pick), o.mode()) })
	}
	_ = pickX
	e.processDenorm(f, a.kind, b.kind)
	return r
}

// minMaxNum is FPMaxNum or FPMinNum: a quiet NaN against a number gives the
// number.
func (e *fpEnv) minMaxNum(f fpFormat, x, y uint64, max bool) uint64 {
	a, b := e.unpack(f, x), e.unpack(f, y)
	if !(e.ah() && a.kind.nan() && b.kind.nan()) {
		switch {
		case a.kind == kQNaN && b.kind != kQNaN:
			x = f.infinity(max)
		case a.kind != kQNaN && b.kind == kQNaN:
			y = f.infinity(max)
		}
	}
	return e.minMax(f, x, y, max, false)
}

// compareUnpacked orders two numbers that are not NaNs: -1, 0 or 1.
func compareUnpacked(a, b unpacked) int {
	if a.kind == kZero && b.kind == kZero {
		return 0
	}
	mag := func(u unpacked) (int, int, uint64) { // kind rank, exponent, mantissa
		switch u.kind {
		case kZero:
			return 0, 0, 0
		case kInf:
			return 2, 0, 0
		}
		return 1, u.exp, u.mant
	}
	sign := func(u unpacked) int {
		if u.kind == kZero {
			return 0
		}
		if u.neg {
			return -1
		}
		return 1
	}
	sa, sb := sign(a), sign(b)
	if sa != sb {
		if sa < sb {
			return -1
		}
		return 1
	}
	ka, ea, ma := mag(a)
	kb, eb, mb := mag(b)
	c := 0
	switch {
	case ka != kb:
		c = cmpInt(ka, kb)
	case ea != eb:
		c = cmpInt(ea, eb)
	case ma != mb:
		if ma < mb {
			c = -1
		} else {
			c = 1
		}
	}
	return c * sa
}

func cmpInt(a, b int) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// compare is FPCompare: NZCV of FCMP and FCMPE (signal).
func (e *fpEnv) compare(f fpFormat, x, y uint64, signal bool) uint32 {
	a, b := e.unpack(f, x), e.unpack(f, y)
	if a.kind.nan() || b.kind.nan() {
		if a.kind == kSNaN || b.kind == kSNaN || signal {
			e.raise(fpInvalid)
		}
		return flagC | flagV
	}
	e.processDenorm(f, a.kind, b.kind)
	switch compareUnpacked(a, b) {
	case 0:
		return flagZ | flagC
	case -1:
		return flagN
	}
	return flagC
}

// Comparisons of AdvSIMD: FPCompareEQ, GE and GT.
const (
	cmpEQ = iota
	cmpGE
	cmpGT
)

func (e *fpEnv) compareMask(f fpFormat, x, y uint64, cond int) bool {
	a, b := e.unpack(f, x), e.unpack(f, y)
	if a.kind.nan() || b.kind.nan() {
		if cond != cmpEQ || a.kind == kSNaN || b.kind == kSNaN {
			e.raise(fpInvalid)
		}
		return false
	}
	e.processDenorm(f, a.kind, b.kind)
	c := compareUnpacked(a, b)
	switch cond {
	case cmpEQ:
		return c == 0
	case cmpGE:
		return c >= 0
	}
	return c > 0
}

// unordered is FPCompareUN: whether x or y is a NaN.
func (e *fpEnv) unordered(f fpFormat, x, y uint64) bool {
	a, b := e.unpack(f, x), e.unpack(f, y)
	if a.kind == kSNaN || b.kind == kSNaN {
		e.raise(fpInvalid)
	}
	if a.kind.nan() || b.kind.nan() {
		return true
	}
	e.processDenorm(f, a.kind, b.kind)
	return false
}

// scale is FPScale: x times 2^n.
func (e *fpEnv) scale(f fpFormat, x uint64, n int64) uint64 {
	a := e.unpack(f, x)
	switch {
	case a.kind.nan():
		return e.processNaN(f, a.kind, x, true)
	case a.kind == kZero:
		return f.zero(a.neg)
	case a.kind == kInf:
		return f.infinity(a.neg)
	}
	// Past these bounds every number overflows, or underflows, all the same.
	v := exactOf(a)
	v.exp += int(max(min(n, 1<<16), -1<<16))
	r := e.roundArith(f, v, e.mode())
	e.processDenorm(f, a.kind)
	return r
}

// Rounding to an integer.

// integral splits u (finite, not zero) into an integer, rounded as mode
// says, and whether it was inexact. ok is false if the integer has more
// than 64 bits.
func integral(u unpacked, mode int) (mag uint64, inexact, ok bool) {
	if u.exp >= 0 {
		if u.exp > bits.LeadingZeros64(u.mant) {
			return 0, false, false
		}
		return u.mant << u.exp, false, true
	}
	s := uint(-u.exp)
	var half, rest bool
	switch {
	case s > 64:
		mag, half, rest = 0, false, true
	case s == 64:
		mag, half, rest = 0, u.mant>>63 != 0, u.mant<<1 != 0
	default:
		mag = u.mant >> s
		half = u.mant>>(s-1)&1 != 0
		rest = u.mant<<(65-s) != 0
	}
	inexact = half || rest
	up := false
	switch mode {
	case roundNearest:
		up = half && (rest || mag&1 != 0)
	case roundPlus:
		up = inexact && !u.neg
	case roundMinus:
		up = inexact && u.neg
	case roundAway:
		up = half
	}
	if up {
		mag++
		if mag == 0 {
			return 0, inexact, false
		}
	}
	return mag, inexact, true
}

// roundInt is FPRoundInt: FRINTN, FRINTA, FRINTP, FRINTM, FRINTZ, FRINTX
// (exact) and FRINTI.
func (e *fpEnv) roundInt(f fpFormat, x uint64, mode int, exactFlag bool) uint64 {
	a := e.unpack(f, x)
	switch {
	case a.kind.nan():
		return e.processNaN(f, a.kind, x, true)
	case a.kind == kInf:
		return f.infinity(a.neg)
	case a.kind == kZero:
		return f.zero(a.neg)
	}
	mag, inexact, ok := integral(a, mode)
	var r uint64
	switch {
	case !ok: // too large to have a fraction: x itself
		r = e.roundArith(f, exactOf(a), roundZero)
	case mag == 0:
		r = f.zero(a.neg)
	default:
		r = e.roundArith(f, exact{neg: a.neg, mant: u128{0, mag}}, roundZero)
	}
	if inexact && exactFlag {
		e.raise(fpInexact)
	}
	return r
}

// roundIntN is FPRoundIntN: FRINT32Z, FRINT32X, FRINT64Z and FRINT64X.
func (e *fpEnv) roundIntN(f fpFormat, x uint64, mode int, intsize uint32) uint64 {
	a := e.unpack(f, x)
	limit := f.sign | uint64(f.bias+int(intsize)-1)<<f.frac // -2^(intsize-1)
	switch {
	case !a.kind.finite():
		e.raise(fpInvalid)
		return limit
	case a.kind == kZero:
		return f.zero(a.neg)
	}
	mag, inexact, ok := integral(a, mode)
	top := uint64(1) << (intsize - 1)
	if !ok || mag > top || mag == top && !a.neg {
		e.raise(fpInvalid)
		return limit
	}
	var r uint64
	if mag == 0 {
		r = f.zero(a.neg)
	} else {
		r = e.roundArith(f, exact{neg: a.neg, mant: u128{0, mag}}, roundZero)
	}
	if inexact {
		e.raise(fpInexact)
	}
	return r
}

// toFixed is FPToFixed: x times 2^fbits as an integer of m bits, signed or
// not, rounded as mode says and saturated.
func (e *fpEnv) toFixed(f fpFormat, x uint64, fbits int, unsigned bool, mode int, m uint32) uint64 {
	a := unpackWith(f, x, e.fpcr&^FpcrAHP, e, !e.ah())
	if a.kind.nan() {
		e.raise(fpInvalid)
		return 0
	}
	if a.kind == kZero {
		return 0
	}
	var mag uint64
	var inexact, ok bool
	if a.kind == kInf {
		ok = false
	} else {
		a.exp += fbits
		mag, inexact, ok = integral(a, mode)
	}
	maxPos := uint64(1)<<(m-1) - 1
	if unsigned {
		maxPos = Ones(m)
	}
	switch {
	case !ok || !a.neg && mag > maxPos:
		e.raise(fpInvalid)
		if a.neg {
			if unsigned {
				return 0
			}
			return 1 << (m - 1)
		}
		return maxPos
	case a.neg && unsigned && mag != 0:
		e.raise(fpInvalid)
		return 0
	case a.neg && !unsigned && mag > maxPos+1:
		e.raise(fpInvalid)
		return 1 << (m - 1)
	}
	if inexact {
		e.raise(fpInexact)
	}
	if a.neg {
		return -mag & Ones(m)
	}
	return mag
}

// fromFixed is FixedToFP: the integer v of m bits, signed or not, divided by
// 2^fbits.
func (e *fpEnv) fromFixed(f fpFormat, v uint64, fbits int, unsigned bool, mode int, m uint32) uint64 {
	v &= Ones(m)
	neg := !unsigned && v>>(m-1)&1 != 0
	if neg {
		v = -Sextend(v, uint(m))
	}
	if v == 0 {
		return 0
	}
	return e.roundArith(f, exact{neg: neg, exp: -fbits, mant: u128{0, v}}, mode)
}

// convertNaN is FPConvertNaN: a NaN of another format, quiet, with as much
// of its payload as fits.
func convertNaN(from, to fpFormat, x uint64) uint64 {
	payload := x & (from.quiet() - 1) // the fraction without the quiet bit
	if from.frac > to.frac {
		payload >>= from.frac - to.frac
	} else {
		payload <<= to.frac - from.frac
	}
	return to.zero(x&from.sign != 0) | to.inf | to.quiet() | payload
}

// convert is FPConvert: FCVT from one format to another.
func (e *fpEnv) convert(from, to fpFormat, x uint64, mode int) uint64 {
	a := e.unpackCV(from, x)
	altHP := to.half && e.fpcr&FpcrAHP != 0
	switch {
	case a.kind.nan():
		var r uint64
		switch {
		case altHP:
			r = to.zero(a.neg)
		case e.fpcr&FpcrDN != 0:
			r = e.defaultNaN(to)
		default:
			r = convertNaN(from, to, x)
		}
		if a.kind == kSNaN || altHP {
			e.raise(fpInvalid)
		}
		return r
	case a.kind == kInf:
		if altHP {
			e.raise(fpInvalid)
			return to.zero(a.neg) | (to.sign - 1)
		}
		return to.infinity(a.neg)
	case a.kind == kZero:
		return to.zero(a.neg)
	}
	r := e.round(to, exactOf(a), mode, e.fpcr&^FpcrFZ16, true)
	e.processDenorm(from, a.kind)
	return r
}

// Reciprocal and reciprocal square root estimates (FRECPE, FRSQRTE, URECPE
// and URSQRTE), with the 8-bit estimates of the Arm ARM's tables.

// recipEstimate is RecipEstimate: a in [256, 512) is a number in [0.5, 1)
// in steps of 1/512; the result in [256, 512) is its reciprocal in [1, 2).
func recipEstimate(a uint64) uint64 {
	a = a*2 + 1
	b := (1 << 19) / a
	return (b + 1) / 2
}

// rsqrtEstimate is RecipSqrtEstimate: a in [128, 512) is a number in
// [0.25, 1); the result in [256, 512) is its reciprocal square root.
func rsqrtEstimate(a uint64) uint64 {
	if a < 256 {
		a = a*2 + 1
	} else {
		a = (a>>1<<1 + 1) * 2
	}
	b := uint64(512)
	for a*(b+1)*(b+1) < 1<<28 {
		b++
	}
	return (b + 1) / 2
}

// fracBits52 is the fraction of x as 52 bits, and its exponent field.
func fracBits52(f fpFormat, x uint64) (frac uint64, exp int) {
	return (x & f.fracMask()) << (52 - f.frac), int(x >> f.frac & (1<<f.exp - 1))
}

// recipEstimateFP is FPRecipEstimate.
func (e *fpEnv) recipEstimateFP(f fpFormat, x uint64) uint64 {
	fpcr := e.fpcr
	fpexc := !e.ah()
	if e.ah() {
		fpcr = fpcr&^FpcrRMode | FpcrFIZ | FpcrFZ
	}
	o := fpEnv{fpcr: fpcr}
	a := unpackWith(f, x, fpcr&^FpcrAHP, &o, fpexc)
	defer func() { e.flags |= o.flags }()
	mode := int(fpcr >> 22 & 3)
	raise := func(flags uint32) {
		if fpexc {
			o.raise(flags)
		}
	}
	var tiny, flushBig bool
	if a.kind.finite() && a.kind != kZero {
		// |value| = mant * 2^exp with mant in [2^63, 2^64)
		e2 := a.exp + 63
		switch f.size {
		case 2:
			tiny, flushBig = e2 < -16, e2 >= 14
		case 4:
			tiny, flushBig = e2 < -128, e2 >= 126
		default:
			tiny, flushBig = e2 < -1024, e2 >= 1022
		}
	}
	fz := fpcr&FpcrFZ != 0
	if f.half {
		fz = fpcr&FpcrFZ16 != 0
	}
	switch {
	case a.kind.nan():
		return o.processNaN(f, a.kind, x, fpexc)
	case a.kind == kInf:
		return f.zero(a.neg)
	case a.kind == kZero:
		raise(fpDivZero)
		return f.infinity(a.neg)
	case tiny:
		toInf := mode == roundNearest || mode == roundPlus && !a.neg || mode == roundMinus && a.neg
		raise(fpOverflow | fpInexact)
		if toInf {
			return f.infinity(a.neg)
		}
		return f.maxNormal(a.neg)
	case fz && flushBig:
		raise(fpUnderflow)
		return f.zero(a.neg)
	}
	frac, exp := fracBits52(f, x)
	if exp == 0 {
		if frac>>51 == 0 {
			exp = -1
			frac = frac << 2 & (1<<52 - 1)
		} else {
			frac = frac << 1 & (1<<52 - 1)
		}
	}
	scaled := 1<<8 | frac>>44
	var resultExp int
	switch f.size {
	case 2:
		resultExp = 29 - exp
	case 4:
		resultExp = 253 - exp
	default:
		resultExp = 2045 - exp
	}
	est := recipEstimate(scaled)
	frac = (est & 0xff) << 44
	switch resultExp {
	case 0:
		frac = 1<<51 | frac>>1
	case -1:
		frac = 1<<50 | frac>>2
		resultExp = 0
	}
	return f.zero(a.neg) | uint64(resultExp)<<f.frac | frac>>(52-f.frac)
}

// rsqrtEstimateFP is FPRSqrtEstimate.
func (e *fpEnv) rsqrtEstimateFP(f fpFormat, x uint64) uint64 {
	fpcr := e.fpcr
	fpexc := !e.ah()
	if e.ah() {
		fpcr |= FpcrFIZ | FpcrFZ
	}
	o := fpEnv{fpcr: fpcr}
	a := unpackWith(f, x, fpcr&^FpcrAHP, &o, fpexc)
	defer func() { e.flags |= o.flags }()
	switch {
	case a.kind.nan():
		return o.processNaN(f, a.kind, x, fpexc)
	case a.kind == kZero:
		if fpexc {
			o.raise(fpDivZero)
		}
		return f.infinity(a.neg)
	case a.neg:
		if fpexc {
			o.raise(fpInvalid)
		}
		return o.defaultNaN(f)
	case a.kind == kInf:
		return f.zero(false)
	}
	frac, exp := fracBits52(f, x)
	if exp == 0 {
		for frac>>51 == 0 {
			frac <<= 1
			exp--
		}
		frac = frac << 1 & (1<<52 - 1)
	}
	// An odd exponent, of a number in [1, 2) times an even power of two
	// since the biases are odd, makes it a number in [0.25, 0.5).
	var scaled uint64
	if exp&1 != 0 {
		scaled = 1<<7 | frac>>45
	} else {
		scaled = 1<<8 | frac>>44
	}
	var resultExp int
	switch f.size {
	case 2:
		resultExp = floorDiv(44-exp, 2)
	case 4:
		resultExp = floorDiv(380-exp, 2)
	default:
		resultExp = floorDiv(3068-exp, 2)
	}
	est := rsqrtEstimate(scaled)
	return uint64(resultExp)<<f.frac | (est&0xff)<<(f.frac-8)
}

func floorDiv(a, b int) int {
	q := a / b
	if a%b != 0 && (a < 0) != (b < 0) {
		q--
	}
	return q
}

// recpX is FPRecpX: FRECPX.
func (e *fpEnv) recpX(f fpFormat, x uint64) uint64 {
	fpcr := e.fpcr
	fpexc := !e.ah()
	if e.ah() {
		fpcr |= FpcrFIZ | FpcrFZ
	}
	o := fpEnv{fpcr: fpcr}
	a := unpackWith(f, x, fpcr&^FpcrAHP, &o, fpexc)
	defer func() { e.flags |= o.flags }()
	if a.kind.nan() {
		return o.processNaN(f, a.kind, x, fpexc)
	}
	expMask := uint64(1)<<f.exp - 1
	exp := x >> f.frac & expMask
	if exp == 0 {
		exp = expMask - 1
	} else {
		exp = ^exp & expMask
	}
	return f.zero(a.neg) | exp<<f.frac
}

// recipStep is FPRecipStepFused (FRECPS: 2 - x*y) or FPRSqrtStepFused
// (FRSQRTS: (3 - x*y) / 2).
func (e *fpEnv) recipStep(f fpFormat, x, y uint64, sqrt bool) uint64 {
	fpcr := e.fpcr
	fpexc := !e.ah()
	if e.ah() {
		fpcr = fpcr&^FpcrRMode | FpcrFIZ | FpcrFZ
	}
	o := fpEnv{fpcr: fpcr}
	defer func() { e.flags |= o.flags }()
	x = o.neg(f, x)
	a := unpackWith(f, x, fpcr&^FpcrAHP, &o, fpexc)
	b := unpackWith(f, y, fpcr&^FpcrAHP, &o, fpexc)
	if r, done := o.processNaNs(f, a, b, x, y, fpexc); done {
		return r
	}
	switch {
	case a.kind == kInf && b.kind == kZero || a.kind == kZero && b.kind == kInf:
		if sqrt {
			return o.constant(f, 1.5)
		}
		return o.constant(f, 2)
	case a.kind == kInf || b.kind == kInf:
		return f.infinity(a.neg != b.neg)
	}
	p := exact{neg: a.neg != b.neg}
	if a.kind != kZero && b.kind != kZero {
		p = product(a, b)
	}
	c := exact{mant: u128{0, 2}}
	if sqrt {
		c.mant.lo = 3
	}
	r := sum(c, p)
	if sqrt {
		r.exp--
	}
	if r.isZero() {
		return f.zero(o.mode() == roundMinus)
	}
	return o.round(f, r, o.mode(), fpcr&^FpcrAHP, fpexc)
}

// jsConvert is FPToFixedJS: FJCVTZS, and the Z flag it sets.
func (e *fpEnv) jsConvert(x uint64) (uint32, bool) {
	f := FpDouble
	a := unpackWith(f, x, e.fpcr&^FpcrAHP, e, !e.ah())
	z := true
	if a.kind.nan() {
		e.raise(fpInvalid)
		z = false
	}
	if !a.kind.finite() || a.kind == kZero {
		if a.kind == kZero && (a.neg || x&f.fracMask() != 0) {
			z = false // -0, or a denormal flushed to zero
		}
		if a.kind == kInf {
			e.raise(fpInvalid)
			z = false
		}
		return 0, z
	}
	// Truncated, then reduced modulo 2^32.
	var mag uint64
	inexact := false
	big := false
	if a.exp >= 0 {
		if a.exp < 64 {
			mag = a.mant << a.exp
		}
		big = a.exp > 0 || a.mant>>31 != 0
	} else {
		s := uint(-a.exp)
		if s < 64 {
			mag = a.mant >> s
			inexact = a.mant<<(64-s) != 0
		} else {
			inexact = true
		}
	}
	r := uint32(mag)
	if a.neg {
		r = -r
	}
	switch {
	case big || !a.neg && mag > 1<<31-1 || a.neg && mag > 1<<31:
		e.raise(fpInvalid)
		z = false
	case inexact:
		e.raise(fpInexact)
		z = false
	}
	return r, z
}

// BFloat16, as BFDOT and BFMMLA compute it: BFMul and BFAdd of the Arm ARM,
// which flush denormal numbers, treat every NaN as quiet, raise nothing and
// round to odd.

// bfUnpack is BFUnpack of a single.
func bfUnpack(x uint32) unpacked {
	u := unpacked{neg: x>>31 != 0}
	exp := int(x >> 23 & 0xff)
	frac := uint64(x & (1<<23 - 1))
	switch exp {
	case 0:
		return u
	case 0xff:
		if frac == 0 {
			u.kind = kInf
		} else {
			u.kind = kQNaN
		}
		return u
	}
	u.kind = kNormal
	u.mant = (frac | 1<<23) << 40
	u.exp = exp - 127 - 23 - 40
	return u
}

// bfRound is BFRound: round to odd, flush what is not normal, overflow to
// infinity.
func bfRound(x exact) uint32 {
	n := x.mant.leadingZeros()
	m := x.mant.shl(uint(n))
	exponent := x.exp - n + 127
	sign := uint32(bit(x.neg)) << 31
	if exponent < -126 {
		return sign
	}
	biased := exponent + 127
	q, out := m.shr(127 - 23)
	mant := q.lo
	if out || x.sticky {
		mant |= 1
	}
	if biased >= 255 {
		return sign | 0x7f800000
	}
	return sign | uint32(biased)<<23 | uint32(mant)&(1<<23-1)
}

func (e *fpEnv) bfDefaultNaN() uint32 { return uint32(e.defaultNaN(FpSingle)) }

// bfMul is BFMul of two BFloat16 numbers, a single.
func (e *fpEnv) bfMul(x, y uint16) uint32 {
	a, b := bfUnpack(uint32(x)<<16), bfUnpack(uint32(y)<<16)
	neg := a.neg != b.neg
	switch {
	case a.kind == kQNaN || b.kind == kQNaN:
		return e.bfDefaultNaN()
	case a.kind == kInf && b.kind == kZero || a.kind == kZero && b.kind == kInf:
		return e.bfDefaultNaN()
	case a.kind == kInf || b.kind == kInf:
		return uint32(FpSingle.infinity(neg))
	case a.kind == kZero || b.kind == kZero:
		return uint32(FpSingle.zero(neg))
	}
	return bfRound(product(a, b))
}

// bfAdd is BFAdd of two singles.
func (e *fpEnv) bfAdd(x, y uint32) uint32 {
	a, b := bfUnpack(x), bfUnpack(y)
	switch {
	case a.kind == kQNaN || b.kind == kQNaN:
		return e.bfDefaultNaN()
	case a.kind == kInf && b.kind == kInf && a.neg != b.neg:
		return e.bfDefaultNaN()
	case a.kind == kInf && !a.neg || b.kind == kInf && !b.neg:
		return 0x7f800000
	case a.kind == kInf || b.kind == kInf:
		return 0xff800000
	case a.kind == kZero && b.kind == kZero && a.neg == b.neg:
		return uint32(bit(a.neg)) << 31
	}
	r := sum(exactOf(a), exactOf(b))
	if r.isZero() {
		return 0
	}
	return bfRound(r)
}

// bfDot is BFDotAdd: acc + (a1*b1 + a2*b2).
func (e *fpEnv) bfDot(acc uint32, a1, a2, b1, b2 uint16) uint32 {
	return e.bfAdd(acc, e.bfAdd(e.bfMul(a1, b1), e.bfMul(a2, b2)))
}

// bfConvert is FPConvertBF: BFCVT of a single.
func (e *fpEnv) bfConvert(x uint64) uint64 {
	fpcr := e.fpcr
	mode := e.mode()
	fpexc := !e.ah()
	if e.ah() {
		fpcr |= FpcrFIZ | FpcrFZ
		mode = roundNearest
	}
	o := fpEnv{fpcr: fpcr}
	defer func() { e.flags |= o.flags }()
	a := unpackWith(FpSingle, x, fpcr&^FpcrAHP, &o, fpexc)
	switch {
	case a.kind.nan():
		var r uint64
		if fpcr&FpcrDN != 0 {
			r = o.defaultNaN(FpSingle)
		} else {
			r = convertNaN(FpSingle, FpSingle, x)
		}
		if a.kind == kSNaN && fpexc {
			o.raise(fpInvalid)
		}
		return r >> 16
	case a.kind == kInf:
		return FpSingle.infinity(a.neg) >> 16
	case a.kind == kZero:
		return FpSingle.zero(a.neg) >> 16
	}
	return o.round(fpBF16, exactOf(a), mode, fpcr&^FpcrAHP, fpexc)
}

// float64 of a double's bits, for the few places that need no rounding.
func f64(x uint64) float64 { return math.Float64frombits(x) }
