package x64

import (
	"math"
	"testing"
)

// MXCSR with all exceptions masked, with one of them not masked, and with
// the other controls.
const (
	masked     = 0x1f80
	noInvalid  = masked &^ (invalidFlag << 7)
	noDenormal = masked &^ (denormalFlag << 7)
	noDivide   = masked &^ (divideFlag << 7)
	noOverflow = masked &^ (overflowFlag << 7)
	noUnder    = masked &^ (underflowFlag << 7)
	noPrecise  = masked &^ (precisionFlag << 7)
	down       = masked | 1<<13
	up         = masked | 2<<13
	towardZero = masked | 3<<13
	daz        = masked | mxcsrDAZ
	ftz        = masked | mxcsrFTZ
)

// The codes of SIGFPE that Linux gives for #XM.
const (
	fltDiv = 3
	fltOvf = 4
	fltUnd = 5
	fltRes = 6
	fltInv = 7
)

// Numbers by their bits: float64s, and two float32s in eight bytes.
const (
	one     = 0x3ff0000000000000
	two     = 0x4000000000000000
	three   = 0x4008000000000000
	half    = 0x3fe0000000000000
	third   = 0x3fd5555555555555 // the float64 nearest 1/3
	most    = 0x7fefffffffffffff
	least   = 0x0010000000000000 // 2^-1022
	tiniest = 0x0000000000000001 // 2^-1074
	inf     = 0x7ff0000000000000
	qnan    = 0x7ff8000000000000
	snan    = 0x7ff0000000000001
	indef   = 0xfff8000000000000 // the NaN of an invalid operation
	one32   = 0x3f800000
	two32   = 0x40000000
	most32  = 0x7f7fffff
	least32 = 0x00800000 // 2^-126
	third32 = 0x3eaaaaab // 0xaaaaab·2^-25, the float32 nearest 1/3
)

func pair(lo, hi uint32) uint64 { return uint64(hi)<<32 | uint64(lo) }

// An exceptionCase is one instruction on xmm0 and xmm1, or on xmm0 and
// rax, from MXCSR as given. Afterwards MXCSR has the flags given, and the
// instruction raised #XM with the code given and changed nothing else, or
// left want in xmm0 (or, as out says, in rax, or the flags of a compare).
type exceptionCase struct {
	name  string
	code  []byte
	mxcsr uint32
	a, b  [2]uint64 // xmm0 and xmm1
	rax   uint64
	flags uint32
	fault uint64
	want  [2]uint64
	out   byte // 'r' for rax, 'f' for ZF, PF and CF
}

var (
	addsd     = []byte{0xf2, 0x0f, 0x58, 0xc1}
	subsd     = []byte{0xf2, 0x0f, 0x5c, 0xc1}
	mulsd     = []byte{0xf2, 0x0f, 0x59, 0xc1}
	divsd     = []byte{0xf2, 0x0f, 0x5e, 0xc1}
	sqrtsd    = []byte{0xf2, 0x0f, 0x51, 0xc1}
	minsd     = []byte{0xf2, 0x0f, 0x5d, 0xc1}
	maxsd     = []byte{0xf2, 0x0f, 0x5f, 0xc1}
	addss     = []byte{0xf3, 0x0f, 0x58, 0xc1}
	mulss     = []byte{0xf3, 0x0f, 0x59, 0xc1}
	divss     = []byte{0xf3, 0x0f, 0x5e, 0xc1}
	sqrtss    = []byte{0xf3, 0x0f, 0x51, 0xc1}
	addps     = []byte{0x0f, 0x58, 0xc1}
	mulpd     = []byte{0x66, 0x0f, 0x59, 0xc1}
	divpd     = []byte{0x66, 0x0f, 0x5e, 0xc1}
	sqrtpd    = []byte{0x66, 0x0f, 0x51, 0xc1}
	comisd    = []byte{0x66, 0x0f, 0x2f, 0xc1}
	ucomisd   = []byte{0x66, 0x0f, 0x2e, 0xc1}
	ucomiss   = []byte{0x0f, 0x2e, 0xc1}
	cvtsd2si  = []byte{0xf2, 0x0f, 0x2d, 0xc1}       // eax, xmm1
	cvttsd2si = []byte{0xf2, 0x0f, 0x2c, 0xc1}       // eax, xmm1
	cvtsd2siq = []byte{0xf2, 0x48, 0x0f, 0x2d, 0xc1} // rax, xmm1
	cvtsi2sdq = []byte{0xf2, 0x48, 0x0f, 0x2a, 0xc0} // xmm0, rax
	cvtsi2sd  = []byte{0xf2, 0x0f, 0x2a, 0xc0}       // xmm0, eax
	cvtsi2ss  = []byte{0xf3, 0x0f, 0x2a, 0xc0}       // xmm0, eax
	cvtdq2ps  = []byte{0x0f, 0x5b, 0xc1}
	cvtps2dq  = []byte{0x66, 0x0f, 0x5b, 0xc1}
	cvttpd2dq = []byte{0x66, 0x0f, 0xe6, 0xc1}
	cvtsd2ss  = []byte{0xf2, 0x0f, 0x5a, 0xc1}
	cvtss2sd  = []byte{0xf3, 0x0f, 0x5a, 0xc1}
	cvtpd2ps  = []byte{0x66, 0x0f, 0x5a, 0xc1}
	haddpd    = []byte{0x66, 0x0f, 0x7c, 0xc1}
	addsubpd  = []byte{0x66, 0x0f, 0xd0, 0xc1}
)

func cmpsd(predicate byte) []byte   { return []byte{0xf2, 0x0f, 0xc2, 0xc1, predicate} }
func cmppd(predicate byte) []byte   { return []byte{0x66, 0x0f, 0xc2, 0xc1, predicate} }
func roundsd(imm byte) []byte       { return []byte{0x66, 0x0f, 0x3a, 0x0b, 0xc1, imm} }
func roundpd(imm byte) []byte       { return []byte{0x66, 0x0f, 0x3a, 0x09, 0xc1, imm} }
func dppd(imm byte) []byte          { return []byte{0x66, 0x0f, 0x3a, 0x41, 0xc1, imm} }
func dpps(imm byte) []byte          { return []byte{0x66, 0x0f, 0x3a, 0x40, 0xc1, imm} }
func lanes(lo, hi uint64) [2]uint64 { return [2]uint64{lo, hi} }
func scalar(v uint64) [2]uint64     { return [2]uint64{v} }

// The expected results are worked out by hand: see the comments.
var exceptionCases = []exceptionCase{
	// 1 + 2^-60 rounds to 1.
	{name: "addsd inexact", code: addsd, mxcsr: masked, a: scalar(one), b: scalar(0x3c30000000000000), flags: precisionFlag, want: scalar(one)},
	{name: "addsd inexact, unmasked", code: addsd, mxcsr: noPrecise, a: scalar(one), b: scalar(0x3c30000000000000), flags: precisionFlag, fault: fltRes},
	{name: "addsd exact", code: addsd, mxcsr: masked, a: scalar(one), b: scalar(one), want: scalar(two)},
	{name: "addsd inf-inf", code: addsd, mxcsr: masked, a: scalar(inf), b: scalar(1<<63 | inf), flags: invalidFlag, want: scalar(indef)},
	{name: "addsd inf-inf, unmasked", code: addsd, mxcsr: noInvalid, a: scalar(inf), b: scalar(1<<63 | inf), flags: invalidFlag, fault: fltInv},
	{name: "addsd snan", code: addsd, mxcsr: masked, a: scalar(snan), b: scalar(one), flags: invalidFlag, want: scalar(snan | 1<<51)},
	// A NaN operand leaves no room for a denormal one.
	{name: "addsd qnan+denormal", code: addsd, mxcsr: masked, a: scalar(qnan), b: scalar(tiniest), want: scalar(qnan)},
	{name: "addsd denormal+1", code: addsd, mxcsr: masked, a: scalar(tiniest), b: scalar(one), flags: denormalFlag | precisionFlag, want: scalar(one)},
	// Not masked, the denormal operand stops the operation before it is
	// found inexact.
	{name: "addsd denormal+1, unmasked", code: addsd, mxcsr: noDenormal, a: scalar(tiniest), b: scalar(one), flags: denormalFlag, fault: fltUnd},
	// 2^-1074 + 2^-1074 = 2^-1073 is tiny but exact: no underflow while
	// that is masked, but underflow where it is not.
	{name: "addsd denormals", code: addsd, mxcsr: masked, a: scalar(tiniest), b: scalar(tiniest), flags: denormalFlag, want: scalar(2)},
	{name: "addsd denormals, unmasked", code: addsd, mxcsr: noUnder, a: scalar(tiniest), b: scalar(tiniest), flags: denormalFlag | underflowFlag, fault: fltUnd},
	{name: "addsd denormal with DAZ", code: addsd, mxcsr: daz, a: scalar(tiniest), b: scalar(one), want: scalar(one)},
	// With FTZ the exact denormal 2^-1074 + 0 is flushed, and inexact.
	{name: "addsd denormal with FTZ", code: addsd, mxcsr: ftz, a: scalar(tiniest), b: scalar(0), flags: denormalFlag | underflowFlag | precisionFlag, want: scalar(0)},
	{name: "addsd denormal with FTZ and DAZ", code: addsd, mxcsr: ftz | mxcsrDAZ, a: scalar(tiniest), b: scalar(0), want: scalar(0)},
	// MAX + 2^970 = 2^1024 - 2^970 is halfway from MAX to 2^1024: it
	// overflows rounded to nearest or up, not down or toward zero. Its
	// significand has 54 bits.
	{name: "addsd overflow", code: addsd, mxcsr: masked, a: scalar(most), b: scalar(0x7c90000000000000), flags: overflowFlag | precisionFlag, want: scalar(inf)},
	{name: "addsd overflow up", code: addsd, mxcsr: up, a: scalar(most), b: scalar(0x7c90000000000000), flags: overflowFlag | precisionFlag, want: scalar(inf)},
	{name: "addsd no overflow toward zero", code: addsd, mxcsr: towardZero, a: scalar(most), b: scalar(0x7c90000000000000), flags: precisionFlag, want: scalar(most)},
	{name: "addsd no overflow down", code: addsd, mxcsr: down, a: scalar(most), b: scalar(0x7c90000000000000), flags: precisionFlag, want: scalar(most)},
	{name: "addsd overflow, unmasked", code: addsd, mxcsr: noOverflow, a: scalar(most), b: scalar(0x7c90000000000000), flags: overflowFlag | precisionFlag, fault: fltOvf},
	// MAX + MAX = 2·MAX has MAX's significand: exact but for its exponent.
	{name: "addsd overflow of an exact significand, unmasked", code: addsd, mxcsr: noOverflow, a: scalar(most), b: scalar(most), flags: overflowFlag, fault: fltOvf},
	{name: "subsd inf-inf", code: subsd, mxcsr: masked, a: scalar(inf), b: scalar(inf), flags: invalidFlag, want: scalar(indef)},
	{name: "subsd 1-1 down", code: subsd, mxcsr: down, a: scalar(one), b: scalar(one), want: scalar(1 << 63)},

	{name: "mulsd overflow", code: mulsd, mxcsr: masked, a: scalar(most), b: scalar(two), flags: overflowFlag | precisionFlag, want: scalar(inf)},
	{name: "mulsd overflow, unmasked", code: mulsd, mxcsr: noOverflow, a: scalar(most), b: scalar(two), flags: overflowFlag, fault: fltOvf},
	{name: "mulsd overflow toward zero", code: mulsd, mxcsr: towardZero, a: scalar(most), b: scalar(two), flags: overflowFlag | precisionFlag, want: scalar(most)},
	{name: "mulsd negative overflow up", code: mulsd, mxcsr: up, a: scalar(1<<63 | most), b: scalar(two), flags: overflowFlag | precisionFlag, want: scalar(1<<63 | most)},
	// 2^-1022 · 0.5 = 2^-1023, a denormal and exact.
	{name: "mulsd exact denormal", code: mulsd, mxcsr: masked, a: scalar(least), b: scalar(half), want: scalar(0x0008000000000000)},
	{name: "mulsd exact denormal, unmasked", code: mulsd, mxcsr: noUnder, a: scalar(least), b: scalar(half), flags: underflowFlag, fault: fltUnd},
	{name: "mulsd exact denormal with FTZ", code: mulsd, mxcsr: ftz, a: scalar(least), b: scalar(half), flags: underflowFlag | precisionFlag, want: scalar(0)},
	{name: "mulsd exact denormal with FTZ, unmasked", code: mulsd, mxcsr: ftz &^ (underflowFlag << 7), a: scalar(least), b: scalar(half), flags: underflowFlag, fault: fltUnd},
	// 2^-1022 · 0x1.5555555555555p-2 = 0x1.5555555555555p-1024, which as
	// a denormal is 0x15555555555555/4 units of 2^-1074: 0x5555555555555
	// and a quarter. Its significand fits.
	{name: "mulsd inexact denormal", code: mulsd, mxcsr: masked, a: scalar(least), b: scalar(third), flags: underflowFlag | precisionFlag, want: scalar(0x0005555555555555)},
	{name: "mulsd inexact denormal, unmasked", code: mulsd, mxcsr: noUnder, a: scalar(least), b: scalar(third), flags: underflowFlag, fault: fltUnd},
	// (1 + 2^-52)² = 1 + 2^-51 + 2^-104 has more bits than fit.
	{name: "mulsd denormal of an inexact significand, unmasked", code: mulsd, mxcsr: noUnder, a: scalar(0x0010000000000001), b: scalar(0x3fe0000000000001), flags: underflowFlag | precisionFlag, fault: fltUnd},
	// (1 - 2^-53)·2^-1022 rounds up to 2^-1022, but is less with more
	// exponent: tiny. (1 - 2^-53)(1 + 2^-52)·2^-1022 = (1 + 2^-53 -
	// 2^-105)·2^-1022 rounds to 2^-1022 also with more exponent.
	{name: "mulsd up to the least normal", code: mulsd, mxcsr: masked, a: scalar(0x3fefffffffffffff), b: scalar(least), flags: underflowFlag | precisionFlag, want: scalar(least)},
	{name: "mulsd to the least normal", code: mulsd, mxcsr: masked, a: scalar(0x3fefffffffffffff), b: scalar(0x0010000000000001), flags: precisionFlag, want: scalar(least)},
	// 2^-600 · 2^-600 = 2^-1200: zero, or 2^-1074 rounding up.
	{name: "mulsd to zero", code: mulsd, mxcsr: masked, a: scalar(0x1a70000000000000), b: scalar(0x1a70000000000000), flags: underflowFlag | precisionFlag, want: scalar(0)},
	{name: "mulsd to zero up", code: mulsd, mxcsr: up, a: scalar(0x1a70000000000000), b: scalar(0x1a70000000000000), flags: underflowFlag | precisionFlag, want: scalar(tiniest)},
	{name: "mulsd inf·denormal", code: mulsd, mxcsr: masked, a: scalar(inf), b: scalar(tiniest), flags: denormalFlag, want: scalar(inf)},
	{name: "mulsd 0·inf", code: mulsd, mxcsr: masked, a: scalar(0), b: scalar(inf), flags: invalidFlag, want: scalar(indef)},
	{name: "mulsd 0·denormal", code: mulsd, mxcsr: masked, a: scalar(0), b: scalar(tiniest), flags: denormalFlag, want: scalar(0)},

	{name: "divsd 1/0", code: divsd, mxcsr: masked, a: scalar(one), b: scalar(0), flags: divideFlag, want: scalar(inf)},
	{name: "divsd -1/0", code: divsd, mxcsr: masked, a: scalar(1<<63 | one), b: scalar(0), flags: divideFlag, want: scalar(1<<63 | inf)},
	{name: "divsd 1/0, unmasked", code: divsd, mxcsr: noDivide, a: scalar(one), b: scalar(0), flags: divideFlag, fault: fltDiv},
	{name: "divsd 0/0", code: divsd, mxcsr: masked, a: scalar(0), b: scalar(0), flags: invalidFlag, want: scalar(indef)},
	{name: "divsd inf/inf", code: divsd, mxcsr: masked, a: scalar(inf), b: scalar(inf), flags: invalidFlag, want: scalar(indef)},
	// Division by zero leaves no room for a denormal operand.
	{name: "divsd denormal/0", code: divsd, mxcsr: masked, a: scalar(tiniest), b: scalar(0), flags: divideFlag, want: scalar(inf)},
	{name: "divsd inf/0", code: divsd, mxcsr: masked, a: scalar(inf), b: scalar(0), want: scalar(inf)},
	{name: "divsd 1/3", code: divsd, mxcsr: masked, a: scalar(one), b: scalar(three), flags: precisionFlag, want: scalar(third)},
	// 1/2^-1073 = 2^1073.
	{name: "divsd 1/denormal", code: divsd, mxcsr: masked, a: scalar(one), b: scalar(2), flags: denormalFlag | overflowFlag | precisionFlag, want: scalar(inf)},
	{name: "divsd 1/denormal with DAZ", code: divsd, mxcsr: daz, a: scalar(one), b: scalar(2), flags: divideFlag, want: scalar(inf)},

	{name: "sqrtsd -1", code: sqrtsd, mxcsr: masked, b: scalar(1<<63 | one), flags: invalidFlag, want: scalar(indef)},
	{name: "sqrtsd -1, unmasked", code: sqrtsd, mxcsr: noInvalid, a: scalar(one), b: scalar(1<<63 | one), flags: invalidFlag, fault: fltInv},
	{name: "sqrtsd 2", code: sqrtsd, mxcsr: masked, b: scalar(two), flags: precisionFlag, want: scalar(0x3ff6a09e667f3bcd)},
	{name: "sqrtsd 4", code: sqrtsd, mxcsr: masked, b: scalar(0x4010000000000000), want: scalar(two)},
	{name: "sqrtsd -0", code: sqrtsd, mxcsr: masked, b: scalar(1 << 63), want: scalar(1 << 63)},
	{name: "sqrtsd -denormal", code: sqrtsd, mxcsr: masked, b: scalar(1<<63 | tiniest), flags: invalidFlag, want: scalar(indef)},
	// √2^-1074 = 2^-537.
	{name: "sqrtsd denormal", code: sqrtsd, mxcsr: masked, b: scalar(tiniest), flags: denormalFlag, want: scalar(0x1e60000000000000)},
	{name: "sqrtsd of 4 into a snan", code: sqrtsd, mxcsr: masked, a: scalar(snan), b: scalar(0x4010000000000000), want: scalar(two)},

	{name: "minsd qnan,1", code: minsd, mxcsr: masked, a: scalar(qnan), b: scalar(one), flags: invalidFlag, want: scalar(one)},
	{name: "minsd 1,qnan", code: minsd, mxcsr: masked, a: scalar(one), b: scalar(qnan), flags: invalidFlag, want: scalar(qnan)},
	{name: "minsd qnan,denormal", code: minsd, mxcsr: masked, a: scalar(qnan), b: scalar(tiniest), flags: invalidFlag, want: scalar(tiniest)},
	{name: "minsd qnan,1, unmasked", code: minsd, mxcsr: noInvalid, a: scalar(qnan), b: scalar(one), flags: invalidFlag, fault: fltInv},
	{name: "maxsd denormal,1", code: maxsd, mxcsr: masked, a: scalar(tiniest), b: scalar(one), flags: denormalFlag, want: scalar(one)},
	{name: "maxsd denormal,1 with DAZ", code: maxsd, mxcsr: daz, a: scalar(tiniest), b: scalar(one), want: scalar(one)},

	// 1 + 2^-30 rounds to 1 as a float32.
	{name: "addss inexact", code: addss, mxcsr: masked, a: scalar(one32), b: scalar(0x30800000), flags: precisionFlag, want: scalar(one32)},
	{name: "addss snan", code: addss, mxcsr: masked, a: scalar(0x7f800001), b: scalar(one32), flags: invalidFlag, want: scalar(0x7fc00001)},
	// MAX + 2^103 = 2^128 - 2^103 is halfway from MAX to 2^128.
	{name: "addss overflow", code: addss, mxcsr: masked, a: scalar(most32), b: scalar(0x73000000), flags: overflowFlag | precisionFlag, want: scalar(0x7f800000)},
	{name: "addss no overflow toward zero", code: addss, mxcsr: towardZero, a: scalar(most32), b: scalar(0x73000000), flags: precisionFlag, want: scalar(most32)},
	{name: "mulss overflow", code: mulss, mxcsr: masked, a: scalar(most32), b: scalar(two32), flags: overflowFlag | precisionFlag, want: scalar(0x7f800000)},
	{name: "mulss exact denormal", code: mulss, mxcsr: masked, a: scalar(least32), b: scalar(0x3f000000), want: scalar(0x00400000)},
	// 2^-126 · 0xaaaaab·2^-25 = 0xaaaaab/4 units of 2^-149: 0x2aaaaa and
	// three quarters.
	{name: "mulss inexact denormal", code: mulss, mxcsr: masked, a: scalar(least32), b: scalar(third32), flags: underflowFlag | precisionFlag, want: scalar(0x002aaaab)},
	{name: "divss 1/0", code: divss, mxcsr: masked, a: scalar(one32), b: scalar(0), flags: divideFlag, want: scalar(0x7f800000)},
	{name: "sqrtss -1", code: sqrtss, mxcsr: masked, b: scalar(0xbf800000), flags: invalidFlag, want: scalar(0xffc00000)},

	// Packed: the flags of the lanes together. One lane's denormal
	// operand, not masked, stops the other's overflow.
	{name: "mulpd denormal and overflow", code: mulpd, mxcsr: masked, a: lanes(0x0008000000000000, most), b: lanes(one, two), flags: denormalFlag | overflowFlag | precisionFlag, want: lanes(0x0008000000000000, inf)},
	{name: "mulpd denormal and overflow, unmasked", code: mulpd, mxcsr: noDenormal, a: lanes(0x0008000000000000, most), b: lanes(one, two), flags: denormalFlag, fault: fltUnd},
	// 2^-1023·3 is normal and exact; 0x1.5555555555555p-2·3 = 1 - 2^-54.
	{name: "mulpd denormal and inexact, unmasked", code: mulpd, mxcsr: noPrecise, a: lanes(0x0008000000000000, third), b: lanes(three, three), flags: denormalFlag | precisionFlag, fault: fltRes},
	{name: "addps snan and inexact", code: addps, mxcsr: masked, a: lanes(pair(one32, 0x7f800001), pair(one32, one32)), b: lanes(pair(0x30800000, one32), pair(one32, one32)),
		flags: invalidFlag | precisionFlag, want: lanes(pair(one32, 0x7fc00001), pair(two32, two32))},
	{name: "addps snan and inexact, unmasked", code: addps, mxcsr: noInvalid, a: lanes(pair(one32, 0x7f800001), pair(one32, one32)), b: lanes(pair(0x30800000, one32), pair(one32, one32)),
		flags: invalidFlag, fault: fltInv},
	{name: "divpd 1/0 and 1/3", code: divpd, mxcsr: masked, a: lanes(one, one), b: lanes(0, three), flags: divideFlag | precisionFlag, want: lanes(inf, third)},
	{name: "divpd 1/0 and 1/3, unmasked", code: divpd, mxcsr: noDivide, a: lanes(one, one), b: lanes(0, three), flags: divideFlag, fault: fltDiv},
	{name: "sqrtpd -1 and 2", code: sqrtpd, mxcsr: masked, b: lanes(1<<63|one, two), flags: invalidFlag | precisionFlag, want: lanes(indef, 0x3ff6a09e667f3bcd)},

	// Equal and unordered are quiet predicates, less and not less or
	// equal signal for any NaN.
	{name: "cmpeqsd qnan", code: cmpsd(0), mxcsr: masked, a: scalar(qnan), b: scalar(one), want: scalar(0)},
	{name: "cmpltsd qnan", code: cmpsd(1), mxcsr: masked, a: scalar(qnan), b: scalar(one), flags: invalidFlag, want: scalar(0)},
	{name: "cmpeqsd snan", code: cmpsd(0), mxcsr: masked, a: scalar(snan), b: scalar(one), flags: invalidFlag, want: scalar(0)},
	{name: "cmpltsd denormal", code: cmpsd(1), mxcsr: masked, a: scalar(tiniest), b: scalar(one), flags: denormalFlag, want: scalar(^uint64(0))},
	{name: "cmpltsd denormal with DAZ", code: cmpsd(1), mxcsr: daz, a: scalar(tiniest), b: scalar(one), want: scalar(^uint64(0))},
	{name: "cmpunordsd qnan", code: cmpsd(3), mxcsr: masked, a: scalar(qnan), b: scalar(one), want: scalar(^uint64(0))},
	{name: "cmpneqsd qnan,denormal", code: cmpsd(4), mxcsr: masked, a: scalar(qnan), b: scalar(tiniest), want: scalar(^uint64(0))},
	{name: "cmpnlesd qnan", code: cmpsd(6), mxcsr: masked, a: scalar(qnan), b: scalar(one), flags: invalidFlag, want: scalar(^uint64(0))},
	{name: "cmpltpd snan, unmasked", code: cmppd(1), mxcsr: noInvalid, a: lanes(one, snan), b: lanes(two, one), flags: invalidFlag, fault: fltInv},

	{name: "comisd qnan", code: comisd, mxcsr: masked, a: scalar(qnan), b: scalar(one), flags: invalidFlag, want: scalar(ZF | PF | CF), out: 'f'},
	{name: "ucomisd qnan", code: ucomisd, mxcsr: masked, a: scalar(qnan), b: scalar(one), want: scalar(ZF | PF | CF), out: 'f'},
	{name: "ucomisd snan", code: ucomisd, mxcsr: masked, a: scalar(snan), b: scalar(one), flags: invalidFlag, want: scalar(ZF | PF | CF), out: 'f'},
	{name: "comisd denormal", code: comisd, mxcsr: masked, a: scalar(tiniest), b: scalar(one), flags: denormalFlag, want: scalar(CF), out: 'f'},
	{name: "comisd qnan, unmasked", code: comisd, mxcsr: noInvalid, a: scalar(qnan), b: scalar(one), flags: invalidFlag, fault: fltInv},
	{name: "ucomiss denormal", code: ucomiss, mxcsr: masked, a: scalar(1), b: scalar(0), flags: denormalFlag, want: scalar(0), out: 'f'},

	{name: "cvtsd2si 1.5", code: cvtsd2si, mxcsr: masked, b: scalar(0x3ff8000000000000), flags: precisionFlag, want: scalar(2), out: 'r'},
	{name: "cvtsd2si 1.5, unmasked", code: cvtsd2si, mxcsr: noPrecise, b: scalar(0x3ff8000000000000), rax: 7, flags: precisionFlag, fault: fltRes},
	// 3·10^9 does not fit: no precision with the invalid operation.
	{name: "cvtsd2si 3e9", code: cvtsd2si, mxcsr: masked, b: scalar(0x41e65a0bc0000000), flags: invalidFlag, want: scalar(0x80000000), out: 'r'},
	{name: "cvtsd2si qnan", code: cvtsd2si, mxcsr: masked, b: scalar(qnan), flags: invalidFlag, want: scalar(0x80000000), out: 'r'},
	{name: "cvttsd2si -1.5", code: cvttsd2si, mxcsr: masked, b: scalar(0xbff8000000000000), flags: precisionFlag, want: scalar(0xffffffff), out: 'r'},
	{name: "cvtsd2si 2^62", code: cvtsd2siq, mxcsr: masked, b: scalar(0x43d0000000000000), want: scalar(1 << 62), out: 'r'},
	// A denormal is no exception to a conversion to an integer.
	{name: "cvtsd2si denormal", code: cvtsd2si, mxcsr: masked, b: scalar(tiniest), flags: precisionFlag, want: scalar(0), out: 'r'},
	{name: "cvtsi2sd 2^53+1", code: cvtsi2sdq, mxcsr: masked, rax: 1<<53 + 1, flags: precisionFlag, want: scalar(0x4340000000000000)},
	{name: "cvtsi2sd 3", code: cvtsi2sd, mxcsr: masked, rax: 3, want: scalar(three)},
	{name: "cvtsi2ss 2^24+1", code: cvtsi2ss, mxcsr: masked, rax: 1<<24 + 1, flags: precisionFlag, want: scalar(0x4b800000)},
	{name: "cvtsi2ss 2^24+1, unmasked", code: cvtsi2ss, mxcsr: noPrecise, a: scalar(one), rax: 1<<24 + 1, flags: precisionFlag, fault: fltRes},
	{name: "cvtdq2ps 2^24+1", code: cvtdq2ps, mxcsr: masked, b: lanes(pair(1<<24+1, 1), pair(2, 3)), flags: precisionFlag,
		want: lanes(pair(0x4b800000, one32), pair(two32, 0x40400000))},
	// 3·10^9 is 0x4f32d05e as a float32.
	{name: "cvtps2dq 1.5 and 3e9", code: cvtps2dq, mxcsr: masked, b: lanes(pair(0x3fc00000, 0x4f32d05e), pair(one32, two32)), flags: invalidFlag | precisionFlag,
		want: lanes(pair(2, 0x80000000), pair(1, 2))},
	{name: "cvttpd2dq 2.5 and -3e9", code: cvttpd2dq, mxcsr: masked, b: lanes(0x4004000000000000, 0xc1e65a0bc0000000), flags: invalidFlag | precisionFlag,
		want: lanes(pair(2, 0x80000000), 0)},

	{name: "cvtsd2ss 1/3", code: cvtsd2ss, mxcsr: masked, b: scalar(third), flags: precisionFlag, want: scalar(third32)},
	{name: "cvtsd2ss 2^130", code: cvtsd2ss, mxcsr: masked, b: scalar(0x4810000000000000), flags: overflowFlag | precisionFlag, want: scalar(0x7f800000)},
	{name: "cvtsd2ss 2^128, unmasked", code: cvtsd2ss, mxcsr: noOverflow, b: scalar(0x47f0000000000000), flags: overflowFlag, fault: fltOvf},
	// 2^-130 is a float32 denormal: exact.
	{name: "cvtsd2ss 2^-130", code: cvtsd2ss, mxcsr: masked, b: scalar(0x37d0000000000000), want: scalar(0x00080000)},
	{name: "cvtsd2ss 2^-130, unmasked", code: cvtsd2ss, mxcsr: noUnder, b: scalar(0x37d0000000000000), flags: underflowFlag, fault: fltUnd},
	{name: "cvtsd2ss 2^-160", code: cvtsd2ss, mxcsr: masked, b: scalar(0x35f0000000000000), flags: underflowFlag | precisionFlag, want: scalar(0)},
	{name: "cvtsd2ss denormal", code: cvtsd2ss, mxcsr: masked, b: scalar(tiniest), flags: denormalFlag | underflowFlag | precisionFlag, want: scalar(0)},
	// A NaN keeps the high bits of its payload.
	{name: "cvtsd2ss snan", code: cvtsd2ss, mxcsr: masked, b: scalar(0x7ff4000000000000), flags: invalidFlag, want: scalar(0x7fe00000)},
	{name: "cvtss2sd snan", code: cvtss2sd, mxcsr: masked, b: scalar(0x7fa00000), flags: invalidFlag, want: scalar(0x7ffc000000000000)},
	// 2^-149 is a float32 denormal, and a float64 like any other.
	{name: "cvtss2sd denormal", code: cvtss2sd, mxcsr: masked, b: scalar(1), flags: denormalFlag, want: scalar(0x36a0000000000000)},
	{name: "cvtss2sd denormal with DAZ", code: cvtss2sd, mxcsr: daz, b: scalar(1), want: scalar(0)},
	{name: "cvtpd2ps 2^130 and 1/3", code: cvtpd2ps, mxcsr: masked, b: lanes(0x4810000000000000, third), flags: overflowFlag | precisionFlag,
		want: lanes(pair(0x7f800000, third32), 0)},

	// Bit 3 of the immediate of ROUND says that inexact is no exception.
	{name: "roundsd 1.5", code: roundsd(0), mxcsr: masked, b: scalar(0x3ff8000000000000), flags: precisionFlag, want: scalar(two)},
	{name: "roundsd 1.5 quietly", code: roundsd(8), mxcsr: masked, b: scalar(0x3ff8000000000000), want: scalar(two)},
	{name: "roundsd snan", code: roundsd(0), mxcsr: masked, b: scalar(snan), flags: invalidFlag, want: scalar(snan | 1<<51)},
	{name: "roundsd denormal", code: roundsd(0), mxcsr: masked, b: scalar(tiniest), flags: precisionFlag, want: scalar(0)},
	{name: "roundsd 1.5, unmasked", code: roundsd(0), mxcsr: noPrecise, b: scalar(0x3ff8000000000000), flags: precisionFlag, fault: fltRes},
	{name: "roundpd snan and 1.5, unmasked", code: roundpd(0), mxcsr: noInvalid, b: lanes(snan, 0x3ff8000000000000), flags: invalidFlag, fault: fltInv},

	{name: "haddpd", code: haddpd, mxcsr: masked, a: lanes(one, 0x3c30000000000000), b: lanes(one, one), flags: precisionFlag, want: lanes(one, two)},
	{name: "haddpd inf-inf", code: haddpd, mxcsr: masked, a: lanes(inf, 1<<63|inf), b: lanes(one, one), flags: invalidFlag, want: lanes(indef, two)},
	{name: "addsubpd", code: addsubpd, mxcsr: masked, a: lanes(inf, one), b: lanes(inf, 0x3c30000000000000), flags: invalidFlag | precisionFlag, want: lanes(indef, one)},

	// 2^-1000 · 2^-30 = 2^-1030, a denormal and exact, and the operand of
	// a sum: 2^44 units of 2^-1074.
	{name: "dppd denormal product", code: dppd(0x31), mxcsr: masked, a: lanes(0x0170000000000000, 0), b: lanes(0x3e10000000000000, 0), flags: denormalFlag, want: lanes(0x0000100000000000, 0)},
	{name: "dppd overflow", code: dppd(0x31), mxcsr: masked, a: lanes(most, one), b: lanes(two, one), flags: overflowFlag | precisionFlag, want: lanes(inf, 0)},
	{name: "dppd inf-inf", code: dppd(0x33), mxcsr: masked, a: lanes(inf, inf), b: lanes(one, 1<<63|one), flags: invalidFlag, want: lanes(indef, indef)},
	{name: "dpps denormal", code: dpps(0xf1), mxcsr: masked, a: lanes(pair(one32, 0), 0), b: lanes(pair(1, 0), 0), flags: denormalFlag, want: lanes(1, 0)},

	// Linux says which exception it was from every flag that is not
	// masked, also from before: here invalid, for an inexact result.
	{name: "addsd inexact after invalid", code: addsd, mxcsr: noInvalid&noPrecise | invalidFlag, a: scalar(one), b: scalar(0x3c30000000000000), flags: invalidFlag | precisionFlag, fault: fltInv},
}

// Each instruction raises the exceptions of SSE that the processor does,
// as the rules of the Intel SDM say and an AMD EPYC does.
func TestSSEExceptions(t *testing.T) {
	for _, tc := range exceptionCases {
		c, m, r := bareCPU()
		copy(m.page[0][:], tc.code)
		r.rip, r.mxcsr, r.gpr[0], r.flags = 0, tc.mxcsr, tc.rax, 0x202
		le.PutUint64(r.zmm[0][:], tc.a[0])
		le.PutUint64(r.zmm[0][8:], tc.a[1])
		le.PutUint64(r.zmm[1][:], tc.b[0])
		le.PutUint64(r.zmm[1][8:], tc.b[1])
		before := *r
		ev := run(c, 1)
		c.Close()
		if got := r.mxcsr & 0x3f; got != tc.flags || r.mxcsr&^0x3f != tc.mxcsr&^0x3f {
			t.Errorf("%s: MXCSR %#x, want flags %#x", tc.name, r.mxcsr, tc.flags)
		}
		if tc.fault != 0 {
			r.mxcsr = before.mxcsr
			if ev != fpe || c.detail != 19<<32|tc.fault || *r != before {
				t.Errorf("%s: event %d, detail %#x, rip %#x, xmm0 %x, rax %#x: want #XM with code %d and nothing changed",
					tc.name, ev, c.detail, r.rip, r.zmm[0][:16], r.gpr[0], tc.fault)
			}
			continue
		}
		if ev != EvBudget {
			t.Errorf("%s: event %d at %#x", tc.name, ev, r.rip)
			continue
		}
		got := [2]uint64{le.Uint64(r.zmm[0][:]), le.Uint64(r.zmm[0][8:])}
		switch tc.out {
		case 'r':
			got = [2]uint64{r.gpr[0]}
		case 'f':
			got = [2]uint64{r.flags & (ZF | PF | CF)}
		}
		if got != tc.want {
			t.Errorf("%s: %#x, want %#x", tc.name, got, tc.want)
		}
	}
}

// benchmarkSSE interprets a loop of arithmetic of SSE from MXCSR 0x1f80, of
// float64s or of float32s, with xmm(i) set to values[i] in every lane: b.N
// instructions in all. The loop adds, multiplies, divides and takes a root
// of one number, and adds, multiplies and divides all of them.
func benchmarkSSE(b *testing.B, single bool, values [16]float64) {
	scalar, packed := []byte{0xf2}, []byte{0x66}
	if single {
		scalar, packed = []byte{0xf3}, nil
	}
	var code []byte
	for _, i := range []struct {
		prefix         []byte
		rex, op, modrm byte
	}{
		{scalar, 0, 0x58, 0xc1},    // add xmm0,xmm1
		{scalar, 0, 0x59, 0xd3},    // mul xmm2,xmm3
		{scalar, 0, 0x5e, 0xe5},    // div xmm4,xmm5
		{scalar, 0, 0x51, 0xf7},    // sqrt xmm6,xmm7
		{packed, 0x45, 0x58, 0xc1}, // add xmm8,xmm9
		{packed, 0x45, 0x59, 0xd3}, // mul xmm10,xmm11
		{packed, 0x45, 0x5e, 0xe5}, // div xmm12,xmm13
		{scalar, 0x45, 0x5c, 0xf7}, // sub xmm14,xmm15
	} {
		code = append(code, i.prefix...)
		if i.rex != 0 {
			code = append(code, i.rex)
		}
		code = append(code, 0x0f, i.op, i.modrm)
	}
	code = append(code, 0xeb, byte(-len(code)-2)) // jmp to the start
	c, m, r := bareCPU()
	defer c.Close()
	copy(m.page[0][:], code)
	r.rip, r.mxcsr = 0, masked
	for i := range values {
		for j := 0; j < 16; j += 8 {
			if single {
				f := math.Float32bits(float32(values[i]))
				le.PutUint64(r.zmm[i][j:], pair(f, f))
			} else {
				le.PutUint64(r.zmm[i][j:], math.Float64bits(values[i]))
			}
		}
	}
	b.ResetTimer()
	for left := uint64(b.N); left > 0; {
		n := min(left, 1<<20)
		if ev := run(c, n); ev != EvBudget {
			b.Fatalf("event %d at %#x", ev, r.rip)
		}
		left -= n
	}
}

// Results that are inexact: precision is flagged after the first.
func BenchmarkSSEInexact(b *testing.B) {
	values := [16]float64{1, 1e-3, 1, 1.0000001, 1, 1.0000001, 0, 2, 1, 1e-3, 1, 1.0000001, 1, 1.0000001, 1, 1e-3}
	b.Run("double", func(b *testing.B) { benchmarkSSE(b, false, values) })
	b.Run("single", func(b *testing.B) { benchmarkSSE(b, true, values) })
}

// Results that are exact: each is looked at for whether it is.
func BenchmarkSSEExact(b *testing.B) {
	values := [16]float64{0, 0, 1, 1, 1, 1, 0, 4, 0, 0, 1, 1, 1, 1, 1, 0}
	b.Run("double", func(b *testing.B) { benchmarkSSE(b, false, values) })
	b.Run("single", func(b *testing.B) { benchmarkSSE(b, true, values) })
}

// The values of the table above are as math/big has them, where it has.
func TestSSEExceptionValues(t *testing.T) {
	for _, tc := range []struct {
		op   string
		a, b uint64
	}{
		{"add", one, 0x3c30000000000000}, {"add", most, 0x7c90000000000000}, {"mul", least, third},
		{"mul", 0x3fefffffffffffff, least}, {"mul", 0x3fefffffffffffff, 0x0010000000000001},
		{"mul", 0x1a70000000000000, 0x1a70000000000000}, {"div", one, three}, {"div", one, 2},
		{"sqrt", 0, two}, {"sqrt", 0, tiniest}, {"cvtsd2ss", 0, third}, {"cvtsd2ss", 0, 0x35f0000000000000},
	} {
		a, b := math.Float64frombits(tc.a), math.Float64frombits(tc.b)
		exact := exactly(tc.op, a, b, 0, bigModes[0])
		n := 8
		if tc.op == "cvtsd2ss" {
			n = 4
		}
		want := ieee(exact, n, bigModes[0])
		code := map[string][]byte{"add": addsd, "mul": mulsd, "div": divsd, "sqrt": sqrtsd, "cvtsd2ss": cvtsd2ss}[tc.op]
		found := false
		for _, ec := range exceptionCases {
			if string(ec.code) != string(code) || ec.mxcsr != masked || ec.a[0] != tc.a || ec.b[0] != tc.b {
				continue
			}
			found = true
			wantBits := math.Float64bits(want)
			if n == 4 {
				wantBits = uint64(math.Float32bits(float32(want)))
			}
			if ec.want[0] != wantBits {
				t.Errorf("%s: the table has %#x, math/big %#x", ec.name, ec.want[0], wantBits)
			}
		}
		if !found {
			t.Errorf("%s %#x %#x: not in the table", tc.op, tc.a, tc.b)
		}
	}
}
