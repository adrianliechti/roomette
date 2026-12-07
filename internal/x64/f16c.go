package x64

import (
	"math"

	x "golang.org/x/arch/x86/x86asm"
)

// The conversions of F16C between single and half precision. A half is
// exact as a single; a single becomes a half rounded as the constant says,
// or as MXCSR does where its bit 2 is set.

// vexHalf runs VCVTPH2PS (V Wx) and VCVTPS2PH (Wx V I).
func (c *CPU) vexHalf() bool {
	i := c.inst
	a := i.Args
	src, ok := c.vread(a[1])
	if !ok {
		return false
	}
	var out vec
	var status uint32
	if i.Op == x.VCVTPH2PS {
		_, size, _ := VectorReg(a[0])
		for j := 0; j < size/4; j++ {
			bits, s := c.fromHalf(lane(src[2*j:], 2))
			setLane(out[4*j:], 4, bits)
			status |= s
		}
	} else {
		_, size, _ := VectorReg(a[1])
		imm := uint32(c.read(a[2], 1))
		mode := imm & 3
		if imm&4 != 0 {
			mode = c.rounding()
		}
		for j := 0; j < size/4; j++ {
			bits, s := c.toHalf(lane(src[4*j:], 4), mode)
			setLane(out[2*j:], 2, bits)
			status |= s
		}
	}
	if c.raise(status) {
		return true
	}
	return c.vwrite(a[0], out)
}

// The IEEE exponent biases differ by 112, at bit 23 in a single.
const halfBiasOffset = (127 - 15) << 23

// fromHalf is a half as a single, and the exceptions that it raises: a
// NaN that signals is an invalid operation and becomes quiet.
func (c *CPU) fromHalf(h uint64) (uint64, uint32) {
	f := halfFormat
	sign := h & f.sign() << 16
	mag := h &^ f.sign()
	switch {
	case mag < 0x400:
		// Every half subnormal is an exact multiple of 2^-24.
		return sign | uint64(math.Float32bits(float32(mag)*0x1p-24)), 0
	case mag < f.exponent():
		return sign | (mag<<13 + halfBiasOffset), 0
	case mag == f.exponent():
		return sign | singleFormat.exponent(), 0
	default:
		status := uint32(0)
		if h&f.quiet() == 0 {
			status = invalidFlag
		}
		return sign | singleFormat.exponent() | singleFormat.quiet() | (h&(f.quiet()<<1-1))<<13, status
	}
}

// toHalf is a single as a half rounded as mode says, and the exceptions
// that it raises. A NaN keeps its sign and the high bits of its payload,
// made quiet.
func (c *CPU) toHalf(v uint64, mode uint32) (uint64, uint32) {
	f, h := singleFormat, halfFormat
	sign := v & f.sign() >> 16
	mag := v &^ f.sign()
	if mag >= 0x38800000 && mag <= 0x477fe000 { // 2^-14 through 65504, both normal in half precision
		result := (mag - halfBiasOffset) >> 13
		tail := mag & 0x1fff
		if tail == 0 {
			return sign | result, 0
		}
		increment := mode == 1 && sign != 0 || mode == 2 && sign == 0
		if mode == 0 { // nearest, ties to even
			increment = tail > 0x1000 || tail == 0x1000 && result&1 != 0
		}
		if increment {
			result++
		}
		return sign | result, precisionFlag
	}
	mx := c.r.mxcsr
	switch {
	case f.nan(v):
		status := uint32(0)
		if v&f.quiet() == 0 {
			status = invalidFlag
		}
		return sign | h.exponent() | h.quiet() | v>>13&(h.quiet()-1), status
	case f.inf(v):
		return sign | h.exponent(), 0
	case f.zero(v):
		return sign, 0
	case f.denormal(v) && mx&mxcsrDAZ != 0:
		return sign, 0
	}
	if f.denormal(v) {
		// A denormal single is far below the least denormal half, so the
		// result is tiny and inexact: the processor flags both even where
		// underflow is not masked.
		bits, _ := roundExact(f.value(v), h, mode, 0x3f, false)
		return bits, denormalFlag | underflowFlag | precisionFlag
	}
	return roundExact(f.value(v), h, mode, mx>>7&0x3f, false)
}
