package x64

import (
	"math"

	x "golang.org/x/arch/x86/x86asm"
)

// The floating point of AVX that is not an instruction of SSE on each lane
// (VEXSSE): the comparisons with all 32 predicates, the conversions that
// change the width of the elements, and those to and from general
// registers. Each reuses float.go's arithmetic of SSE, and the exceptions
// of all elements are raised together.

// vexComparison is the condition that predicate p (0 to 31) of VCMP says
// for l and r, and whether a NaN of either kind is an invalid operation for
// it: the signaling predicates, which are the ordered relations and their
// negations below 16 and the others from 16 on.
func vexComparison(p uint8, l, r float64) (bool, bool) {
	unordered := math.IsNaN(l) || math.IsNaN(r)
	var result bool
	switch p & 15 {
	case 0: // EQ_OQ
		result = l == r
	case 1: // LT_OS
		result = l < r
	case 2: // LE_OS
		result = l <= r
	case 3: // UNORD_Q
		result = unordered
	case 4: // NEQ_UQ
		result = !(l == r)
	case 5: // NLT_US
		result = !(l < r)
	case 6: // NLE_US
		result = !(l <= r)
	case 7: // ORD_Q
		result = !unordered
	case 8: // EQ_UQ
		result = l == r || unordered
	case 9: // NGE_US
		result = !(l >= r)
	case 10: // NGT_US
		result = !(l > r)
	case 11: // FALSE_OQ
	case 12: // NEQ_OQ
		result = l != r && !unordered
	case 13: // GE_OS
		result = l >= r
	case 14: // GT_OS
		result = l > r
	case 15: // TRUE_UQ
		result = true
	}
	signaling := false
	switch p & 15 {
	case 1, 2, 5, 6, 9, 10, 13, 14:
		signaling = true
	}
	return result, signaling != (p&16 != 0)
}

// vexCompare is VCMPPS, VCMPPD, VCMPSS and VCMPSD (V H W I): all ones in
// each element where the predicate holds, zeros elsewhere; the scalar
// forms take the rest of the destination from the first source.
func (c *CPU) vexCompare() bool {
	i := c.inst
	a := i.Args
	n, scalar := 4, false
	switch i.Op {
	case x.VCMPPD:
		n = 8
	case x.VCMPSS:
		scalar = true
	case x.VCMPSD:
		n, scalar = 8, true
	}
	d, ok := c.vread(a[1])
	s, ok2 := c.vread(a[2])
	if !ok || !ok2 {
		return false
	}
	p := uint8(c.read(a[3], 1)) & 31
	_, size, _ := VectorReg(a[0])
	if scalar {
		size = n
	}
	var status uint32
	for j := 0; j < size; j += n {
		l, r := c.input(d[j:], n), c.input(s[j:], n)
		holds, signaling := vexComparison(p, l, r)
		status |= c.comparison(d[j:], s[j:], n, signaling)
		setLane(d[j:], n, flag(holds, Mask(n)))
	}
	if c.raise(status) {
		return true
	}
	return c.vwrite(a[0], d)
}

// vexConvert is the conversions between packed numbers of four and eight
// bytes, whose source or destination is half as wide as the other: the
// elements of the destination's width, or of the source's for the ones
// that narrow.
func (c *CPU) vexConvert() bool {
	i := c.inst
	a := i.Args
	src, ok := c.vread(a[1])
	if !ok {
		return false
	}
	_, dsize, _ := VectorReg(a[0])
	ssize := c.vexSize(a[1])
	var out vec
	var status uint32
	switch i.Op {
	case x.VCVTPS2PD:
		for j := 0; j < dsize/8; j++ {
			status |= c.widened(out[8*j:], src[4*j:])
		}
	case x.VCVTDQ2PD:
		for j := 0; j < dsize/8; j++ {
			setFloat(out[8*j:], 8, float64(int32(lane(src[4*j:], 4))))
		}
	case x.VCVTPD2PS:
		for j := 0; j < ssize/8; j++ {
			status |= c.narrow(out[4*j:], src[8*j:])
		}
	case x.VCVTPD2DQ, x.VCVTTPD2DQ:
		for j := 0; j < ssize/8; j++ {
			v, s := c.integer(src[8*j:], 8, 4, i.Op == x.VCVTTPD2DQ)
			setLane(out[4*j:], 4, v)
			status |= s
		}
	default:
		return false
	}
	if c.raise(status) {
		return true
	}
	return c.vwrite(a[0], out)
}

// vexFromInteger is VCVTSI2SS and VCVTSI2SD (V H E): a signed integer of
// 32 or 64 bits as the lowest number, the rest from the first source.
func (c *CPU) vexFromInteger() bool {
	i := c.inst
	a := i.Args
	n := 4
	if i.Op == x.VCVTSI2SD {
		n = 8
	}
	h, ok := c.vread(a[1])
	if !ok {
		return false
	}
	w := c.width(a[2])
	v := c.read(a[2], w)
	if c.event != running {
		return true
	}
	f, status := fromInteger(signed(v, w), n, c.rounding())
	if c.raise(status) {
		return true
	}
	setFloat(h[:], n, f)
	return c.vwrite(a[0], h)
}

// vexToInteger is VCVTSS2SI, VCVTSD2SI and their truncating kin (G W): the
// lowest number as a signed integer of 32 or 64 bits.
func (c *CPU) vexToInteger() bool {
	i := c.inst
	a := i.Args
	n := 4
	if i.Op == x.VCVTSD2SI || i.Op == x.VCVTTSD2SI {
		n = 8
	}
	s, ok := c.vread(a[1])
	if !ok {
		return false
	}
	w := c.width(a[0])
	v, status := c.integer(s[:], n, w, i.Op == x.VCVTTSS2SI || i.Op == x.VCVTTSD2SI)
	if c.raise(status) {
		return true
	}
	return c.write(a[0], w, v)
}

// vexDot runs VDPPS and VDPPD (V H W I): DPPS and DPPD in each lane, the
// lanes step by step together.
func (c *CPU) vexDot() bool {
	a := c.inst.Args
	d, ok := c.vread(a[1])
	if !ok {
		return false
	}
	s, ok := c.vread(a[2])
	if !ok {
		return false
	}
	_, size, _ := VectorReg(a[0])
	n := 4
	if c.inst.Op == x.VDPPD {
		n = 8
	}
	if !c.dot(n, d[:size], s[:size], byte(a[3].(x.Imm)), true) {
		return true
	}
	return c.vwrite(a[0], d)
}
