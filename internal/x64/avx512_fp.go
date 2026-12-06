package x64

import (
	"cmp"
	"math"
	"math/big"
	"math/bits"

	x "golang.org/x/arch/x86/x86asm"
)

// The floating point of AVX-512. Each element that the opmask selects is
// computed as SSE computes one (float.go, fma.go and f16c.go), or as an
// instruction new to AVX-512 says; the others raise no exception. Those
// that the elements raise are raised together.

// evexConversion says what a conversion takes and makes: numbers of from
// and to bytes, of which one side may be integers, signed or not; and
// whether it truncates them.
type evexConversion struct {
	from, to       int
	fromInt, toInt bool
	unsigned       bool
	truncate       bool
}

var evexConversions = map[x.Op]evexConversion{
	x.VCVTPS2PD: {from: 4, to: 8}, x.VCVTPD2PS: {from: 8, to: 4},
	x.VCVTSS2SD: {from: 4, to: 8}, x.VCVTSD2SS: {from: 8, to: 4},
	x.VCVTPH2PS: {from: 2, to: 4}, x.VCVTPS2PH: {from: 4, to: 2},
	x.VCVTDQ2PS: {from: 4, to: 4, fromInt: true}, x.VCVTQQ2PS: {from: 8, to: 4, fromInt: true},
	x.VCVTDQ2PD: {from: 4, to: 8, fromInt: true}, x.VCVTQQ2PD: {from: 8, to: 8, fromInt: true},
	x.VCVTUDQ2PS: {from: 4, to: 4, fromInt: true, unsigned: true}, x.VCVTUQQ2PS: {from: 8, to: 4, fromInt: true, unsigned: true},
	x.VCVTUDQ2PD: {from: 4, to: 8, fromInt: true, unsigned: true}, x.VCVTUQQ2PD: {from: 8, to: 8, fromInt: true, unsigned: true},
	x.VCVTPS2DQ: {from: 4, to: 4, toInt: true}, x.VCVTTPS2DQ: {from: 4, to: 4, toInt: true, truncate: true},
	x.VCVTPD2DQ: {from: 8, to: 4, toInt: true}, x.VCVTTPD2DQ: {from: 8, to: 4, toInt: true, truncate: true},
	x.VCVTPS2QQ: {from: 4, to: 8, toInt: true}, x.VCVTTPS2QQ: {from: 4, to: 8, toInt: true, truncate: true},
	x.VCVTPD2QQ: {from: 8, to: 8, toInt: true}, x.VCVTTPD2QQ: {from: 8, to: 8, toInt: true, truncate: true},
	x.VCVTPS2UDQ: {from: 4, to: 4, toInt: true, unsigned: true}, x.VCVTTPS2UDQ: {from: 4, to: 4, toInt: true, unsigned: true, truncate: true},
	x.VCVTPD2UDQ: {from: 8, to: 4, toInt: true, unsigned: true}, x.VCVTTPD2UDQ: {from: 8, to: 4, toInt: true, unsigned: true, truncate: true},
	x.VCVTPS2UQQ: {from: 4, to: 8, toInt: true, unsigned: true}, x.VCVTTPS2UQQ: {from: 4, to: 8, toInt: true, unsigned: true, truncate: true},
	x.VCVTPD2UQQ: {from: 8, to: 8, toInt: true, unsigned: true}, x.VCVTTPD2UQQ: {from: 8, to: 8, toInt: true, unsigned: true, truncate: true},
}

// evexFloats is the instructions that evexFloat runs.
var evexFloats = func() map[x.Op]bool {
	m := map[x.Op]bool{}
	for op := range evexConversions {
		m[op] = true
	}
	for _, op := range fmaOps {
		m[op] = true
	}
	for _, op := range []x.Op{
		x.VADDPS, x.VADDPD, x.VADDSS, x.VADDSD, x.VSUBPS, x.VSUBPD, x.VSUBSS, x.VSUBSD,
		x.VMULPS, x.VMULPD, x.VMULSS, x.VMULSD, x.VDIVPS, x.VDIVPD, x.VDIVSS, x.VDIVSD,
		x.VMINPS, x.VMINPD, x.VMINSS, x.VMINSD, x.VMAXPS, x.VMAXPD, x.VMAXSS, x.VMAXSD,
		x.VSQRTPS, x.VSQRTPD, x.VSQRTSS, x.VSQRTSD, x.VCMPPS, x.VCMPPD, x.VCMPSS, x.VCMPSD,
		x.VGETEXPPS, x.VGETEXPPD, x.VGETEXPSS, x.VGETEXPSD, x.VGETMANTPS, x.VGETMANTPD, x.VGETMANTSS, x.VGETMANTSD,
		x.VRNDSCALEPS, x.VRNDSCALEPD, x.VRNDSCALESS, x.VRNDSCALESD, x.VREDUCEPS, x.VREDUCEPD, x.VREDUCESS, x.VREDUCESD,
		x.VSCALEFPS, x.VSCALEFPD, x.VSCALEFSS, x.VSCALEFSD, x.VRANGEPS, x.VRANGEPD, x.VRANGESS, x.VRANGESD,
		x.VFIXUPIMMPS, x.VFIXUPIMMPD, x.VFIXUPIMMSS, x.VFIXUPIMMSD, x.VFPCLASSPS, x.VFPCLASSPD, x.VFPCLASSSS, x.VFPCLASSSD,
		x.VRCP14PS, x.VRCP14PD, x.VRCP14SS, x.VRCP14SD, x.VRSQRT14PS, x.VRSQRT14PD, x.VRSQRT14SS, x.VRSQRT14SD,
	} {
		m[op] = true
	}
	return m
}()

// evexFloat runs an instruction of floating point of AVX-512 on the
// elements that its opmask selects. Its operands are a destination, a
// vector register, memory or an opmask register, and one, two or three
// sources, the destination being one where the instruction reads it, and
// a constant after them. A scalar instruction takes the rest of its
// destination from its first source, or for FMA from the destination.
func (c *CPU) evexFloat() bool {
	i := c.inst
	f := evexOf(i)
	a := i.Args
	var in [4]vec
	var imm byte
	last := 0 // the last operand that is not the constant
	for k, arg := range a {
		if arg == nil {
			break
		}
		if t, constant := arg.(x.Imm); constant {
			imm = byte(t)
			continue
		}
		last = k
		if _, mem := arg.(x.Mem); mem && k == 0 {
			continue
		}
		if r, ok := arg.(x.Reg); ok && r >= x.K0 && r <= x.K7 {
			continue
		}
		v, ok := c.vread(arg)
		if !ok {
			return false
		}
		in[k] = v
	}
	n := int(f.elem)
	fm := formatOf(n)
	var out vec
	if f.flags&efScalar != 0 {
		out = in[1]
	}
	sh, fused := FMAShapes[i.Op]
	if fused && sh.Scalar {
		out = in[0]
	}
	cv, conversion := evexConversions[i.Op]
	var status uint32
	var mask uint64 // of an opmask register that is the destination
	for j := range c.elements {
		if c.active>>j&1 == 0 {
			continue
		}
		e := out[j*n : j*n+n]
		l, r := in[last-1][j*n:], in[last][j*n:]
		var z uint64
		var s uint32
		switch op := i.Op; {
		case conversion:
			s = c.evexConvert(cv, e, in[last][j*cv.from:], imm)
			status |= s
			continue
		case fused:
			subtract := sh.NegAdd
			switch sh.Alternate {
			case 1:
				subtract = j%2 == 0
			case 2:
				subtract = j%2 == 1
			}
			z, s = c.fused(sh, n, lane(in[0][j*n:], n), lane(in[1][j*n:], n), lane(in[2][j*n:], n), subtract)
		case op == x.VCMPPS || op == x.VCMPPD || op == x.VCMPSS || op == x.VCMPSD:
			holds, signaling := vexComparison(imm&31, c.input(l, n), c.input(r, n))
			status |= c.comparison(l, r, n, signaling)
			mask |= flag(holds, 1<<j)
			continue
		case op == x.VFPCLASSPS || op == x.VFPCLASSPD || op == x.VFPCLASSSS || op == x.VFPCLASSSD:
			mask |= flag(c.fpClass(lane(r, n), fm, imm), 1<<j)
			continue
		case op == x.VGETEXPPS || op == x.VGETEXPPD || op == x.VGETEXPSS || op == x.VGETEXPSD:
			z, s = c.getExponent(lane(r, n), fm)
		case op == x.VGETMANTPS || op == x.VGETMANTPD || op == x.VGETMANTSS || op == x.VGETMANTSD:
			z, s = c.getMantissa(lane(r, n), fm, imm)
		case op == x.VRNDSCALEPS || op == x.VRNDSCALEPD || op == x.VRNDSCALESS || op == x.VRNDSCALESD:
			z, s = c.roundScale(lane(r, n), fm, imm)
		case op == x.VREDUCEPS || op == x.VREDUCEPD || op == x.VREDUCESS || op == x.VREDUCESD:
			z, s = c.reduce(lane(r, n), fm, imm)
		case op == x.VSCALEFPS || op == x.VSCALEFPD || op == x.VSCALEFSS || op == x.VSCALEFSD:
			z, s = c.scaleBy(lane(l, n), lane(r, n), fm)
		case op == x.VRANGEPS || op == x.VRANGEPD || op == x.VRANGESS || op == x.VRANGESD:
			z, s = c.rangeOf(lane(l, n), lane(r, n), fm, imm)
		case op == x.VFIXUPIMMPS || op == x.VFIXUPIMMPD || op == x.VFIXUPIMMSS || op == x.VFIXUPIMMSD:
			z, s = c.fixUp(lane(in[0][j*n:], n), lane(l, n), lane(r, n), fm, imm)
		case op == x.VRCP14PS || op == x.VRCP14PD || op == x.VRCP14SS || op == x.VRCP14SD:
			z = c.reciprocal14(lane(r, n), fm, false)
		case op == x.VRSQRT14PS || op == x.VRSQRT14PD || op == x.VRSQRT14SS || op == x.VRSQRT14SD:
			z = c.reciprocal14(lane(r, n), fm, true)
		default: // as SSE computes it
			copy(e, l[:n])
			status |= c.arithmetic(VEXSSE[op].Op, e, r[:n], n)
			continue
		}
		setLane(e, n, z)
		status |= s
	}
	if c.raise(status) {
		return true
	}
	if k, ok := a[0].(x.Reg); ok && k >= x.K0 && k <= x.K7 {
		c.r.k[k-x.K0] = mask
		return true
	}
	return c.vwrite(a[0], out)
}

// evexConvert leaves at d the number at s converted as cv says, and
// returns the exceptions that it raises. A conversion to halves rounds as
// imm says, or as MXCSR does where its bit 2 is set.
func (c *CPU) evexConvert(cv evexConversion, d, s []byte, imm byte) uint32 {
	var z uint64
	var status uint32
	switch {
	case cv.fromInt:
		var v float64
		if cv.unsigned {
			v, status = fromUnsigned(lane(s, cv.from), cv.to, c.rounding())
		} else {
			v, status = fromInteger(signed(lane(s, cv.from), cv.from), cv.to, c.rounding())
		}
		setFloat(d, cv.to, v)
		return status
	case cv.toInt && cv.unsigned:
		z, status = c.unsignedInteger(s, cv.from, cv.to, cv.truncate)
	case cv.toInt:
		z, status = c.integer(s, cv.from, cv.to, cv.truncate)
	case cv.from == 2:
		z, status = c.fromHalf(lane(s, 2))
	case cv.to == 2:
		mode := uint32(imm & 3)
		if imm&4 != 0 {
			mode = c.rounding()
		}
		z, status = c.toHalf(lane(s, 4), mode)
	case cv.from == 4:
		return c.widened(d, s)
	default:
		return c.narrow(d, s)
	}
	setLane(d, cv.to, z)
	return status
}

// fromUnsigned is u as a number of n bytes rounded as mode says, and the
// exceptions that it raises.
func fromUnsigned(u uint64, n int, mode uint32) (float64, uint32) {
	v := float64(u)
	if n == 4 {
		v = float64(float32(u))
	}
	// v may be 2^64, more than any u.
	err := -1
	if v < 0x1p64 {
		err = cmp.Compare(u, uint64(v))
	}
	if err == 0 {
		return v, 0
	}
	return directed(v, err, n, mode), precisionFlag
}

// unsignedInteger is the number of n bytes at b as an unsigned integer of
// w bytes, rounded as MXCSR says or, if truncate, toward zero, and the
// exceptions that it raises: for a NaN or a number out of range, all ones
// and an invalid operation.
func (c *CPU) unsignedInteger(b []byte, n, w int, truncate bool) (uint64, uint32) {
	v := c.input(b, n)
	i := math.Trunc(v)
	if !truncate {
		i = c.round(v)
	}
	if math.IsNaN(i) || i < 0 || i >= math.Ldexp(1, w*8) {
		return Mask(w), invalidFlag
	}
	if i != v {
		return uint64(i), precisionFlag
	}
	return uint64(i), 0
}

// evexUnsigned is the scalar conversions of AVX-512 between floating
// point and unsigned integers of 32 or 64 bits: VCVTUSI2SS and VCVTUSI2SD
// (V H E), and VCVTSS2USI, VCVTSD2USI and their truncating kin (G W).
func (c *CPU) evexUnsigned() bool {
	i := c.inst
	a := i.Args
	n := 4
	switch i.Op {
	case x.VCVTUSI2SD, x.VCVTSD2USI, x.VCVTTSD2USI:
		n = 8
	}
	if i.Op == x.VCVTUSI2SS || i.Op == x.VCVTUSI2SD {
		h, ok := c.vread(a[1])
		if !ok {
			return false
		}
		w := c.width(a[2])
		u := c.read(a[2], w)
		if c.event != running {
			return true
		}
		v, status := fromUnsigned(u, n, c.rounding())
		if c.raise(status) {
			return true
		}
		setFloat(h[:], n, v)
		return c.vwrite(a[0], h)
	}
	s, ok := c.vread(a[1])
	if !ok {
		return false
	}
	w := c.width(a[0])
	v, status := c.unsignedInteger(s[:], n, w, i.Op == x.VCVTTSS2USI || i.Op == x.VCVTTSD2USI)
	if c.raise(status) {
		return true
	}
	return c.write(a[0], w, v)
}

// floatOf is the number that the bits u of format f stand for, and
// floatBits the bits of v in it, which has v exactly.
func floatOf(u uint64, f fpFormat) float64 {
	if f.bits == 32 {
		return float64(math.Float32frombits(uint32(u)))
	}
	return math.Float64frombits(u)
}

func floatBits(v float64, f fpFormat) uint64 {
	if f.bits == 32 {
		return uint64(math.Float32bits(float32(v)))
	}
	return math.Float64bits(v)
}

// quieted is the NaN u made quiet, and an invalid operation if it was not.
func quieted(u uint64, f fpFormat) (uint64, uint32) {
	if u&f.quiet() == 0 {
		return u | f.quiet(), invalidFlag
	}
	return u, 0
}

// biased is the exponent field of u.
func (f fpFormat) biased(u uint64) int { return int(u & f.exponent() >> (f.prec - 1)) }

// fraction is the bits of u below its exponent.
func (f fpFormat) fraction(u uint64) uint64 { return u & (f.quiet()<<1 - 1) }

// one is the bits of 1.
func (f fpFormat) one() uint64 { return uint64(f.emax) << (f.prec - 1) }

// getExponent is VGETEXP of u: the exponent of the number, as a number.
// That of an infinity is +∞, of a zero -∞; a denormal operand is the
// exponent that it has normalized, unless MXCSR takes it for a zero.
func (c *CPU) getExponent(u uint64, f fpFormat) (uint64, uint32) {
	daz := c.r.mxcsr&mxcsrDAZ != 0
	switch {
	case f.nan(u):
		return quieted(u, f)
	case f.inf(u):
		return f.exponent(), 0
	case f.zero(u), f.denormal(u) && daz:
		return f.sign() | f.exponent(), 0
	case f.denormal(u):
		e := f.emin - f.prec + bits.Len64(f.fraction(u))
		return floatBits(float64(e), f), denormalFlag
	}
	return floatBits(float64(f.biased(u)-f.emax), f), 0
}

// getMantissa is VGETMANT of u: the number's mantissa, in the interval that
// imm's bits 0 and 1 say, [1, 2), [1/2, 2), [1/2, 1) or [3/4, 3/2), with
// the number's sign, unless imm's bit 2 says positive; and where imm's bit
// 3 is set, a negative number is an invalid operation.
func (c *CPU) getMantissa(u uint64, f fpFormat, imm byte) (uint64, uint32) {
	sign := u & f.sign()
	if imm&4 != 0 {
		sign = 0
	}
	switch {
	case f.nan(u):
		return quieted(u, f)
	case f.zero(u), f.denormal(u) && c.r.mxcsr&mxcsrDAZ != 0:
		return sign | f.one(), 0
	case u&f.sign() != 0 && imm&8 != 0:
		return f.indefinite(), invalidFlag
	case f.inf(u):
		return sign | f.one(), 0
	}
	frac, e, status := f.fraction(u), f.biased(u)-f.emax, uint32(0)
	if f.denormal(u) {
		shift := f.prec - bits.Len64(frac)
		frac, e, status = frac<<shift&(f.quiet()<<1-1), f.emin-shift, denormalFlag
	}
	exp := 0
	switch imm & 3 {
	case 1:
		exp = -(e & 1)
	case 2:
		exp = -1
	case 3:
		if frac&f.quiet() != 0 {
			exp = -1
		}
	}
	return sign | uint64(f.emax+exp)<<(f.prec-1) | frac, status
}

// immRounding is the rounding that a constant's low bits say, or MXCSR's
// where its bit 2 is set.
func (c *CPU) immRounding(imm byte) uint32 {
	if imm&4 != 0 {
		return c.rounding()
	}
	return uint32(imm & 3)
}

// scaled is the finite u rounded to a multiple of 2^-M, M being imm's high
// nibble, as immRounding says.
func (c *CPU) scaled(u uint64, f fpFormat, imm byte) uint64 {
	m := int(imm >> 4)
	if f.biased(u)-f.emax >= f.prec-1-m {
		return u
	}
	return floatBits(math.Ldexp(roundMode(math.Ldexp(floatOf(u, f), m), c.immRounding(imm)), -m), f)
}

// roundScale is VRNDSCALE of u: rounded to a multiple of 2^-M, and inexact
// unless imm's bit 3 says not to tell. A denormal operand raises nothing.
func (c *CPU) roundScale(u uint64, f fpFormat, imm byte) (uint64, uint32) {
	switch {
	case f.nan(u):
		return quieted(u, f)
	case f.inf(u), f.zero(u):
		return u, 0
	case f.denormal(u) && c.r.mxcsr&mxcsrDAZ != 0:
		return u & f.sign(), 0
	}
	r := c.scaled(u, f, imm)
	if r != u && imm&8 == 0 {
		return r, precisionFlag
	}
	return r, 0
}

// reduce is VREDUCE of u: what is left of the number once rounded as
// VRNDSCALE rounds it, itself rounded the same way and flushed to zero as
// MXCSR says. A zero is positive unless rounded down. It is inexact, unless
// imm's bit 3 says not to tell, where that rounding is; a denormal operand
// and a tiny result raise nothing.
func (c *CPU) reduce(u uint64, f fpFormat, imm byte) (uint64, uint32) {
	switch {
	case f.nan(u):
		return quieted(u, f)
	case f.inf(u):
		return 0, 0
	case f.denormal(u) && c.r.mxcsr&mxcsrDAZ != 0:
		u &= f.sign()
	}
	mode := c.immRounding(imm)
	d := new(big.Float).SetPrec(2400).Sub(f.value(u), f.value(c.scaled(u, f, imm)))
	if d.Sign() == 0 && mode == 1 {
		return f.sign(), 0
	}
	z, status := roundExact(d, f, mode, 0x3f, c.r.mxcsr&mxcsrFTZ != 0)
	if imm&8 != 0 {
		return z, 0
	}
	return z, status & precisionFlag
}

// scaleBy is VSCALEF: l times two to the power of r rounded down to an
// integer, rounded as MXCSR says. Only l may be a denormal operand.
func (c *CPU) scaleBy(l, r uint64, f fpFormat) (uint64, uint32) {
	mx := c.r.mxcsr
	if mx&mxcsrDAZ != 0 {
		if f.denormal(l) {
			l &= f.sign()
		}
		if f.denormal(r) {
			r &= f.sign()
		}
	}
	if f.nan(l) || f.nan(r) {
		status := uint32(0)
		if f.nan(l) && l&f.quiet() == 0 || f.nan(r) && r&f.quiet() == 0 {
			status = invalidFlag
		}
		switch {
		case status == 0 && f.inf(r) && r&f.sign() == 0:
			return f.exponent(), 0 // a quiet NaN times two to the power of +∞
		case status == 0 && f.inf(r):
			return 0, 0 // and of -∞
		case f.nan(l):
			return l | f.quiet(), status
		}
		return r | f.quiet(), status
	}
	status := uint32(0)
	if f.denormal(l) {
		status = denormalFlag // not for r
	}
	sign := l & f.sign()
	switch {
	case f.inf(r) && r&f.sign() == 0:
		if f.zero(l) {
			return f.indefinite(), invalidFlag
		}
		return sign | f.exponent(), status
	case f.inf(r):
		if f.inf(l) {
			return f.indefinite(), invalidFlag
		}
		return sign, status
	case f.inf(l), f.zero(l):
		return l, status
	}
	limit := float64(2 * (f.emax + f.prec))
	k := min(max(math.Floor(floatOf(r, f)), -limit), limit)
	z := f.value(l)
	z.SetMantExp(z, int(k))
	bits, s := roundExact(z, f, c.rounding(), mx>>7&0x3f, mx&mxcsrFTZ != 0)
	return bits, status | s
}

// rangeOf is VRANGE of l and r: of the two the less or the greater, of
// their numbers (imm 0 and 1) or their magnitudes (2 and 3), with the
// sign that imm's bits 2 and 3 say: l's, its own, positive or negative.
// A quiet NaN gives the other operand.
func (c *CPU) rangeOf(l, r uint64, f fpFormat, imm byte) (uint64, uint32) {
	switch {
	case f.nan(l) && l&f.quiet() == 0:
		return l | f.quiet(), invalidFlag
	case f.nan(r) && r&f.quiet() == 0:
		return r | f.quiet(), invalidFlag
	}
	status := uint32(0)
	if c.r.mxcsr&mxcsrDAZ != 0 {
		if f.denormal(l) {
			l &= f.sign()
		}
		if f.denormal(r) {
			r &= f.sign()
		}
	} else if (f.denormal(l) || f.denormal(r)) && !f.nan(l) && !f.nan(r) {
		status = denormalFlag
	}
	var t uint64
	switch {
	case f.nan(r):
		t = l
	case f.nan(l):
		t = r
	default:
		lv, rv := floatOf(l, f), floatOf(r, f)
		if imm&2 != 0 {
			lv, rv = math.Abs(lv), math.Abs(rv)
		}
		less := lv < rv || lv == rv && l&f.sign() != 0
		if lv == rv && l&f.sign() == r&f.sign() {
			less = true
		}
		if less == (imm&1 == 0) {
			t = l
		} else {
			t = r
		}
	}
	switch imm >> 2 & 3 {
	case 0:
		t = t&^f.sign() | l&f.sign()
	case 2:
		t &^= f.sign()
	case 3:
		t |= f.sign()
	}
	return t, status
}

// fixUp is VFIXUPIMM: d, the destination's element, replaced as the token
// for the class of s says, which t, the table, has four bits of for each
// class; imm says for which classes s is an exception.
func (c *CPU) fixUp(d, s, t uint64, f fpFormat, imm byte) (uint64, uint32) {
	if c.r.mxcsr&mxcsrDAZ != 0 && f.denormal(s) {
		s &= f.sign()
	}
	negative := s&f.sign() != 0
	var class int // QNaN, SNaN, zero, one, -∞, +∞, negative, positive
	switch {
	case f.nan(s) && s&f.quiet() != 0:
		class = 0
	case f.nan(s):
		class = 1
	case f.zero(s):
		class = 2
	case s == f.one():
		class = 3
	case f.inf(s) && negative:
		class = 4
	case f.inf(s):
		class = 5
	case negative:
		class = 6
	default:
		class = 7
	}
	var status uint32
	switch {
	case class == 2:
		status = uint32(imm&1)<<2 | uint32(imm>>1&1)
	case class == 3:
		status = uint32(imm>>2&1)<<2 | uint32(imm>>3&1)
	case class == 1 && imm&0x10 != 0, class == 4 && imm&0x20 != 0,
		class == 6 && imm&0x40 != 0, class == 5 && imm&0x80 != 0:
		status = invalidFlag
	}
	single := f.bits == 32
	pick := func(sp, dp uint64) uint64 {
		if single {
			return sp
		}
		return dp
	}
	var z uint64
	switch t >> (4 * class) & 15 {
	case 0:
		z = d
	case 1:
		z = s
	case 2:
		z = s | f.exponent() | f.quiet() // a NaN, whatever s is
	case 3:
		z = f.indefinite()
	case 4:
		z = f.sign() | f.exponent()
	case 5:
		z = f.exponent()
	case 6:
		z = s&f.sign() | f.exponent()
	case 7:
		z = f.sign()
	case 8:
		z = 0
	case 9:
		z = f.sign() | f.one()
	case 10:
		z = f.one()
	case 11:
		z = floatBits(0.5, f)
	case 12:
		z = floatBits(90, f)
	case 13:
		z = pick(0x3fc90fdb, 0x3ff921fb54442d18) // π/2
	case 14:
		z = f.largest(false)
	case 15:
		z = f.largest(true)
	}
	return z, status
}

// fpClass is VFPCLASS of u: whether it is of one of the classes that imm
// has a bit set for: quiet NaN, +0, -0, +∞, -∞, denormal, negative finite
// and NaN that signals. A denormal is a zero where MXCSR takes it for one.
func (c *CPU) fpClass(u uint64, f fpFormat, imm byte) bool {
	if f.denormal(u) && c.r.mxcsr&mxcsrDAZ != 0 {
		u &= f.sign()
	}
	negative := u&f.sign() != 0
	for k, is := range [8]bool{
		f.nan(u) && u&f.quiet() != 0,
		u == 0,
		u == f.sign(),
		u == f.exponent(),
		u == f.sign()|f.exponent(),
		f.denormal(u),
		negative && !f.nan(u) && !f.inf(u) && !f.zero(u),
		f.nan(u) && u&f.quiet() == 0,
	} {
		if is && imm>>k&1 != 0 {
			return true
		}
	}
	return false
}

// The tables of VRCP14 and VRSQRT14 as the processor has them. For each
// of 64 intervals of the operand's mantissa they have the result at the
// interval's start, in units of 2^-26, and its slope, less in those units
// for each 2^-16 that the mantissa goes on. The intervals of VRCP14 are
// those of the mantissa's 6 high bits. Those of VRSQRT14 are of its 5 high
// bits for an even exponent, then for an odd one, for which the root is
// of twice the mantissa; its slopes are for each 2^-15.
var (
	rcp14Table = [64][2]uint64{
		{67107072, 1009}, {66074112, 977}, {65073664, 949}, {64102400, 921},
		{63159040, 893}, {62244608, 869}, {61354752, 843}, {60491264, 821},
		{59650560, 797}, {58833920, 777}, {58038272, 755}, {57264640, 735},
		{56511488, 717}, {55778048, 699}, {55062784, 681}, {54365184, 663},
		{53686016, 647}, {53022976, 631}, {52377088, 617}, {51745536, 601},
		{51129600, 587}, {50528000, 573}, {49940992, 561}, {49366272, 547},
		{48805376, 535}, {48257024, 523}, {47721728, 513}, {47196672, 501},
		{46683904, 491}, {46181632, 479}, {45690368, 469}, {45209344, 459},
		{44739072, 451}, {44277504, 441}, {43826176, 433}, {43382784, 423},
		{42949120, 415}, {42523904, 407}, {42106880, 399}, {41698048, 391},
		{41297920, 385}, {40903936, 377}, {40517888, 369}, {40139520, 363},
		{39768320, 357}, {39402752, 349}, {39044608, 343}, {38692864, 337},
		{38347520, 331}, {38008064, 325}, {37674496, 319}, {37347840, 315},
		{37025280, 309}, {36708608, 303}, {36398080, 299}, {36091648, 293},
		{35791360, 289}, {35495680, 285}, {35204352, 279}, {34919168, 275},
		{34638080, 271}, {34361088, 267}, {34088192, 263}, {33819392, 259},
	}
	rsqrt14Table = [64][2]uint64{
		{67105920, 1001}, {66080896, 955}, {65102464, 915}, {64166144, 877},
		{63268608, 841}, {62407552, 807}, {61580928, 775}, {60786816, 747},
		{60022016, 719}, {59285632, 693}, {58575744, 669}, {57891328, 647},
		{57229568, 625}, {56589568, 603}, {55971712, 585}, {55373184, 567},
		{54793088, 549}, {54231424, 533}, {53686144, 517}, {53156864, 501},
		{52643456, 487}, {52144512, 473}, {51659776, 461}, {51188096, 449},
		{50728832, 437}, {50281856, 425}, {49847040, 415}, {49422080, 403},
		{49008512, 393}, {48605952, 385}, {48211840, 375}, {47828224, 367},
		{47450752, 707}, {46726272, 675}, {46034432, 647}, {45371904, 619},
		{44738048, 595}, {44129152, 571}, {43544704, 549}, {42982528, 527},
		{42442368, 509}, {41921920, 491}, {41419392, 473}, {40935040, 457},
		{40467072, 441}, {40015104, 427}, {39577728, 413}, {39155072, 401},
		{38744960, 389}, {38347136, 377}, {37961600, 365}, {37588096, 355},
		{37224832, 345}, {36871936, 335}, {36528640, 325}, {36195328, 317},
		{35870976, 309}, {35554944, 301}, {35246976, 293}, {34946816, 285},
		{34654848, 279}, {34369152, 271}, {34091008, 265}, {33819392, 259},
	}
)

// reciprocal14 is VRCP14 of u, or VRSQRT14 if root: the reciprocal or the
// reciprocal of the square root, with a relative error of less than 2^-14,
// as the processor computes it. From the table it takes the result at the
// start of the mantissa's interval less the slope times the next ten bits,
// to 17 significant bits; a power of two, or of four, has the exact one. A
// denormal operand is a zero where MXCSR takes it for one, and a denormal
// result one where MXCSR flushes those. They raise no exception.
func (c *CPU) reciprocal14(u uint64, f fpFormat, root bool) uint64 {
	mx := c.r.mxcsr
	sign := u & f.sign()
	if f.denormal(u) && mx&mxcsrDAZ != 0 {
		u = sign
	}
	switch {
	case f.nan(u):
		return u | f.quiet()
	case f.zero(u):
		return sign | f.exponent()
	case root && sign != 0:
		return f.indefinite()
	case f.inf(u):
		return sign
	}
	mbits := f.prec - 1
	e, m := f.biased(u), f.fraction(u)
	if e == 0 {
		shift := f.prec - bits.Len64(m)
		m, e = m<<shift&(f.quiet()<<1-1), 1-shift
	}
	e -= f.emax
	y, scale := uint64(1)<<17, -e // the result is y·2^-17·2^scale
	if root {
		odd := e & 1
		scale = (odd - e) / 2
		if m != 0 || odd != 0 {
			t := &rsqrt14Table[odd*32+int(m>>(mbits-5))]
			y = (t[0] - t[1]*(m>>(mbits-15)&1023)) >> 9
		}
	} else if m != 0 {
		t := &rcp14Table[m>>(mbits-6)]
		y = (t[0] - t[1]*(m>>(mbits-16)&1023)) >> 9
	}
	biased, frac := scale+f.emax, uint64(0)
	if y < 1<<17 {
		biased, frac = biased-1, (y-1<<16)<<(mbits-16)
	}
	switch {
	case biased > 2*f.emax:
		return sign | f.exponent()
	case biased <= 0 && mx&mxcsrFTZ != 0:
		return sign
	case biased <= 0:
		return sign | (f.quiet()<<1|frac)>>(1-biased)
	}
	return sign | uint64(biased)<<mbits | frac
}
