package a64

import (
	"encoding/binary"
	"math/bits"
	"unsafe"
)

// AdvSIMD's floating point on x86-64: vectors of singles and doubles, their
// elements as scalars, and the moves of an element to a scalar. A vector is
// worked on with SSE's packed instructions in XMM0 to XMM7, as
// translate_fp_amd64.go works on a scalar: only while the guest's FPCR is
// 0, and with a result kept only if each of its elements is zero or a
// normal number away from both ends of its range (vguard). The host's
// exception flags of an attempt are ones the guest raises too.
//
// The elements of a vector of 64 bits are the low two of XMM's four; its
// high two are 1.0 while they compute (fillHigh), which raises nothing.
// Maximum and minimum leave NaNs to the reference, which for SSE's are
// invalid operations, and keep +0 from the larger of two zeros.

// vconst is where translated code finds its constants, 16-byte aligned for
// SSE's operands in memory. The heap does not move it.
var vconst = func() []byte {
	b := make([]byte, cAll+15)
	off := int(-uintptr(unsafe.Pointer(&b[0])) & 15)
	b = b[off : off+cAll]
	fill := func(at int, v uint64, bytes int) {
		for i := 0; i < 16; i += bytes {
			if bytes == 4 {
				binary.LittleEndian.PutUint32(b[at+i:], uint32(v))
			} else {
				binary.LittleEndian.PutUint64(b[at+i:], v)
			}
		}
	}
	for _, c := range [...]struct {
		at    int
		s, d  uint64
		bytes int
	}{
		{cAbs, 0x7fffffff, 0x7fffffffffffffff, 0},
		{cSign, 0x80000000, 0x8000000000000000, 0},
		{cLow, 0x00ffffff, 0x001fffffffffffff, 0},  // below exponent 2
		{cHigh, 0x7e800000, 0x7fe0000000000000, 0}, // above exponent 253, 0x7fd
		{cOne, 0x3f800000, 0x3ff0000000000000, 0},
		{cIntMin, 0xcf000000, 0xc1e0000000000000, 0}, // -2^31
		{cIntEnd, 0x4f000000, 0x41e0000000000000, 0}, // 2^31
		{cHalfAbs, 0x7fff7fff, 0, 0},                 // halves without the sign
		{cHalfLow, 0x07ff07ff, 0, 0},                 // halves below exponent 2
		{cHalfHigh, 0x78007800, 0, 0},                // halves of exponent 30
	} {
		fill(c.at, c.s, 4)
		fill(c.at+16, c.d, 8)
	}
	sveConstants(b)
	return b
}()

// Offsets in vconst of each constant for singles; the one for doubles is
// 16 bytes after it.
const (
	cAbs = 32 * iota
	cSign
	cLow
	cHigh
	cOne
	cIntMin
	cIntEnd
	cHalfAbs
	cHalfLow
	cHalfHigh
	cTotal
)

// constants puts the address of vconst in rcx, and returns the operand of
// the constant at c for elements of singles or doubles.
func (t *translator) constants() {
	t.movAbs(rcx, uint64(uintptr(unsafe.Pointer(&vconst[0]))))
}

func cx(c int, double bool) opnd {
	if double {
		c += 16
	}
	return xm(rcx, int32(c))
}

// pf emits a packed floating-point instruction of the 0F map: of singles,
// or with 66 of doubles.
func (t *translator) pf(double bool, op byte, d uint8, s opnd) {
	pre := byte(0)
	if double {
		pre = 0x66
	}
	t.sse(pre, false, d, s, op)
}

// movaps copies XMM register s to d.
func (t *translator) movaps(d, s uint8) { t.sse(0, false, d, xr(s), 0x28) }

// fillHigh sets the high two singles of XMM register x to 1.0. It needs
// rcx from constants.
func (t *translator) fillHigh(x uint8) {
	t.sse(0, false, x, cx(cOne, false), 0x16) // movhps
}

// vfload loads V register n into XMM register x, as elements of a vector
// of 128 bits, or of 64 with the high ones 1.0. It needs rcx.
func (t *translator) vfload(q bool, x, n uint8) {
	if q {
		t.vload(x, n)
		return
	}
	t.sse(0xf3, false, x, vreg(n, 0), 0x7e) // movq
	t.fillHigh(x)
}

// vguard makes the instruction the reference's unless each element of XMM
// register x is zero or a normal number with an exponent from 2 to the
// largest but one, as commit has a scalar. It needs rcx and uses XMM5 to
// XMM7 and rax.
func (t *translator) vguard(double bool, x uint8) {
	gt, eq := byte(0x37), byte(0x29) // pcmpgtq, pcmpeqq
	if !double {
		gt, eq = 0x66, 0x76
	}
	cmp := func(op byte, d, s uint8) {
		if double {
			t.p38(op, d, s)
		} else {
			t.p(op, d, s)
		}
	}
	t.movaps(5, x)
	t.pf(false, 0x54, 5, cx(cAbs, double)) // andps: without the sign
	t.movaps(6, 5)
	t.sse(0x66, false, 7, cx(cLow, double), 0x6f) // movdqa
	cmp(gt, 6, 7)                                 // above the low end
	t.sse(0x66, false, 7, cx(cHigh, double), 0x6f)
	cmp(gt, 7, 5) // below the high end
	t.p(0xdb, 6, 7)
	t.p(0xef, 7, 7)
	cmp(eq, 7, 5) // zero
	t.p(0xeb, 6, 7)
	t.pf(double, 0x50, rax, xr(6)) // movmskps, movmskpd
	all := int32(15)
	if double {
		all = 3
	}
	t.aluImm(xCmp, false, xr(rax), all)
	t.step(ccNE)
}

// halvesGuard is vguard for the eight halves of XMM register x, as halfGuard
// has one. It needs rcx and uses XMM5 to XMM7 and rax.
func (t *translator) halvesGuard(x uint8) {
	t.movaps(5, x)
	t.sse(0x66, false, 5, cx(cHalfAbs, false), 0xdb) // pand: without the sign
	t.movaps(6, 5)
	t.sse(0x66, false, 7, cx(cHalfLow, false), 0x6f) // movdqa
	t.p(0x65, 6, 7)                                  // pcmpgtw: above the low end
	t.sse(0x66, false, 7, cx(cHalfHigh, false), 0x6f)
	t.p(0x65, 7, 5) // below the high end
	t.p(0xdb, 6, 7)
	t.p(0xef, 7, 7)
	t.p(0x75, 7, 5) // pcmpeqw: zero
	t.p(0xeb, 6, 7)
	t.sse(0x66, false, rax, xr(6), 0xd7) // pmovmskb
	t.aluImm(xCmp, false, xr(rax), 0xffff)
	t.step(ccNE)
}

// noNaN makes the instruction the reference's if an element of XMM
// register x or y is a NaN. It uses XMM7 and rax.
func (t *translator) noNaN(double bool, x, y uint8) {
	t.movaps(7, x)
	t.pf(double, 0xc2, 7, xr(y)) // cmpunordps
	t.raw(3)
	t.pf(double, 0x50, rax, xr(7))
	t.test(false, xr(rax), rax)
	t.step(ccNE)
}

// maxMin leaves in XMM register x the larger (max) or the smaller of each
// pair of elements of x and y, which are numbers: of equal ones the AND of
// the two for the larger and the OR for the smaller, which is +0 and -0 for
// two zeros. It uses XMM7.
func (t *translator) maxMin(double, max bool, x, y uint8) {
	op, pick := byte(0x5d), byte(0x56) // minps, orps
	if max {
		op, pick = 0x5f, 0x54 // maxps, andps
	}
	t.movaps(7, x)
	t.pf(double, 0xc2, 7, xr(y)) // cmpeqps: where equal
	t.raw(0)
	t.movaps(6, x)
	t.pf(double, pick, 6, xr(y)) // x and y, or x or y
	t.pf(double, op, x, xr(y))
	t.pf(double, 0x54, 6, xr(7)) // andps: that where equal
	t.pf(double, 0x55, 7, xr(x)) // andnps: max or min elsewhere
	t.pf(double, 0x56, 7, xr(6))
	t.movaps(x, 7)
}

// vfp translates AdvSIMD's floating point on singles and doubles, and the
// moves of an element to a scalar. If it cannot, it leaves nothing.
func (t *translator) vfp(inst uint32) bool {
	mark, lates, flags, checked := len(t.b), len(t.late), t.flags, t.fpChecked
	if t.vfpOne(inst) {
		return true
	}
	t.b, t.late, t.flags, t.fpChecked = t.b[:mark], t.late[:lates], flags, checked
	return false
}

func (t *translator) vfpOne(inst uint32) bool {
	rd, rn, rm := uint8(inst&31), uint8(inst>>5&31), uint8(inst>>16&31)
	q, u, a, double := inst>>30&1 != 0, inst>>29&1, inst>>23&1, inst>>22&1 != 0
	switch {
	case inst&0xffe0fc00 == 0x5e000400: // dup (mov) of an element to a scalar
		imm5 := inst >> 16 & 31
		p := uint32(bits.TrailingZeros32(imm5))
		if p > 3 {
			return false
		}
		t.loadSized(rax, vreg(rn, int32(imm5>>(p+1))<<p), 1<<p)
		t.setV(rd)
		return true

	case inst&0x9f20c400 == 0x0e20c400: // three registers
		if double && !q {
			return false
		}
		op := u<<4 | a<<3 | inst>>11&7
		t.fpDefault()
		t.constants()
		t.vfload(q, 0, rn)
		t.vfload(q, 1, rm)
		guard := true
		switch op {
		case 0x02, 0x0a, 0x13, 0x17, 0x1a: // fadd, fsub, fmul, fdiv, fabd
			arith := map[uint32]byte{0x02: 0x58, 0x0a: 0x5c, 0x13: 0x59, 0x17: 0x5e, 0x1a: 0x5c}[op]
			t.pf(double, arith, 0, xr(1))
			if op == 0x1a {
				t.pf(double, 0x54, 0, cx(cAbs, double))
			}
		case 0x01, 0x09: // fmla, fmls: fused
			if !hostFMA {
				return false
			}
			t.vfload(q, 2, rd)
			t.fma(double, [...]byte{0xb8, 0xbc}[a], 2, 0, xr(1))
			t.movaps(0, 2)
		case 0x12: // faddp: sums of neighbours, n's and then m's
			if !q {
				t.p(0x6c, 0, 1)                           // punpcklqdq: n's two and m's two
				t.sse(0, false, 1, cx(cOne, false), 0x28) // movaps: 1.0
			}
			t.sse([...]byte{0xf2, 0x66}[inst>>22&1], false, 0, xr(1), 0x7c) // haddps, haddpd
		case 0x06, 0x0e, 0x00, 0x08: // fmax, fmin, fmaxnm, fminnm
			t.noNaN(double, 0, 1)
			t.maxMin(double, a == 0, 0, 1)
			guard = false
		case 0x04, 0x14, 0x1c, 0x15, 0x1d: // fcmeq, fcmge, fcmgt, facge, facgt
			if op&1 != 0 {
				t.pf(double, 0x54, 0, cx(cAbs, double))
				t.pf(double, 0x54, 1, cx(cAbs, double))
			}
			pred := byte(0) // equal, quietly
			if op != 0x04 {
				// m <= n or m < n, signalling, as the guest's are.
				pred = 2 - byte(op>>3&1)
				t.movaps(2, 0)
				t.movaps(0, 1)
				t.movaps(1, 2)
			}
			t.pf(double, 0xc2, 0, xr(1))
			t.raw(pred)
			guard = false
		default:
			return false
		}
		if guard {
			t.vguard(double, 0)
		}
		t.vstore(q, rd)
		return true

	case inst&0x9f3e0c00 == 0x0e200800 && inst>>12&0x1f >= 0x0c: // one register
		op := u<<6 | a<<5 | inst>>12&0x1f
		if double && !q && op != 0x16 && op != 0x17 {
			return false
		}
		t.fpDefault()
		t.constants()
		guard := true
		switch op {
		case 0x2f, 0x6f: // fabs, fneg
			t.vfload(q, 0, rn)
			t.pf(double, [...]byte{0x54, 0x57}[u], 0, cx([...]int{cAbs, cSign}[u], double))
			guard = false
		case 0x7f: // fsqrt
			t.vfload(q, 0, rn)
			t.pf(double, 0x51, 0, xr(0))
		case 0x18, 0x19, 0x38, 0x39, 0x59, 0x79: // frintn, frintm, frintp, frintz, frintx, frinti
			t.vfload(q, 0, rn)
			mode := map[uint32]byte{0x18: 8, 0x19: 9, 0x38: 10, 0x39: 11, 0x59: 4, 0x79: 12}[op]
			t.ins(0x66, false, 0, xr(0), 0x0f, 0x3a, 0x08+byte(inst>>22&1)) // roundps, roundpd
			t.raw(mode)
		case 0x1d: // scvtf of integers of the elements' size
			if double {
				return false
			}
			t.vfload(q, 0, rn)
			t.sse(0, false, 0, xr(0), 0x5b) // cvtdq2ps: exact for 1.0's bits too
			guard = false
		case 0x3b: // fcvtzs to integers of the elements' size
			if double {
				return false
			}
			t.vfload(q, 0, rn)
			// From -2^31 and below 2^31, or the reference's: it
			// saturates. A NaN compares as neither, and the guest's
			// conversion of one is invalid too.
			t.sse(0, false, 1, cx(cIntMin, false), 0x28)
			t.pf(false, 0xc2, 1, xr(0))
			t.raw(2) // cmpleps: -2^31 <= x
			t.movaps(2, 0)
			t.pf(false, 0xc2, 2, cx(cIntEnd, false))
			t.raw(1) // cmpltps: x < 2^31
			t.pf(false, 0x54, 1, xr(2))
			t.pf(false, 0x50, rax, xr(1))
			t.aluImm(xCmp, false, xr(rax), 15)
			t.step(ccNE)
			t.sse(0xf3, false, 0, xr(0), 0x5b) // cvttps2dq
			guard = false
		case 0x2c, 0x2d, 0x2e, 0x6c, 0x6d: // fcmgt, fcmeq, fcmlt, fcmge, fcmle with zero
			// x > 0 and x >= 0 are 0 < x and 0 <= x; the others
			// compare x with 0. The ones that order signal a NaN.
			t.vfload(q, 1, rn)
			t.p(0xef, 0, 0)
			pred := map[uint32]byte{0x2c: 1, 0x6c: 2, 0x2d: 0, 0x2e: 1, 0x6d: 2}[op]
			if op == 0x2c || op == 0x6c {
				t.pf(double, 0xc2, 0, xr(1))
				t.raw(pred)
			} else {
				t.pf(double, 0xc2, 1, xr(0))
				t.raw(pred)
				t.movaps(0, 1)
			}
			guard = false
		case 0x17: // fcvtl, fcvtl2: halves to singles, singles to doubles
			at := int32(0)
			if q {
				at = 8
			}
			if !double {
				if !hostF16C {
					return false
				}
				// Exact: only a NaN or an infinity is the reference's.
				t.vex66(2, 0x13, 0, vreg(rn, at)) // vcvtph2ps xmm0, the four halves
				t.vguard(false, 0)
				t.vstore(true, rd)
				return true
			}
			t.sse(0xf3, false, 0, vreg(rn, at), 0x7e)
			t.sse(0, false, 0, xr(0), 0x5a) // cvtps2pd
			t.vguard(true, 0)
			t.vstore(true, rd)
			return true
		case 0x16: // fcvtn, fcvtn2: singles to halves, doubles to singles
			if !double {
				if !hostF16C {
					return false
				}
				t.vload(0, rn)
				t.vex66(3, 0x1d, 0, xr(0)) // vcvtps2ph xmm0, xmm0: in the low half, zeros above
				t.raw(4)                   // rounded as MXCSR says
				t.halvesGuard(0)
				if q { // into the high half, and the low one stays
					t.sse(0x66, false, 0, vreg(rd, 8), 0xd6) // movq
					return true
				}
				t.vstore(false, rd)
				return true
			}
			t.vload(0, rn)
			t.sse(0x66, false, 0, xr(0), 0x5a) // cvtpd2ps: in the low half
			t.fillHigh(0)
			t.vguard(false, 0)
			if q { // into the high half, and the low one stays
				t.sse(0x66, false, 0, vreg(rd, 8), 0xd6) // movq
				return true
			}
			t.vstore(false, rd)
			return true
		default:
			return false
		}
		if guard {
			t.vguard(double, 0)
		}
		t.vstore(q, rd)
		return true

	case inst&0xbf800400 == 0x0f800000, inst&0xff800400 == 0x5f800000: // fmla, fmls, fmul by element
		op := inst >> 12 & 0xf
		scalar := inst>>28&1 != 0
		if u != 0 || op != 1 && op != 5 && op != 9 || double && (inst>>21&1 != 0 || !q) {
			return false
		}
		// The element of m, four times or twice. A scalar is the low
		// element alone, with SSE's scalar instructions.
		imm := byte(inst>>11&1<<1|inst>>21&1) * 0x55
		if double {
			imm = [...]byte{0x44, 0xee}[inst>>11&1]
		}
		pre := byte(0xf3) // movss; movsd is F2
		if double {
			pre = 0xf2
		}
		wide := q && !scalar
		t.fpDefault()
		t.constants()
		t.vload(1, rm)
		t.ins(0x66, false, 1, xr(1), 0x0f, 0x70) // pshufd
		t.raw(imm)
		if scalar {
			t.sse(pre, false, 0, vreg(rn, 0), 0x10)
		} else {
			t.vfload(wide, 0, rn)
		}
		switch {
		case op == 9 && scalar: // fmul
			t.sse(pre, false, 0, xr(1), 0x59)
		case op == 9:
			t.pf(double, 0x59, 0, xr(1))
		case !hostFMA:
			return false
		default: // fmla, fmls; the addend's high elements of a vector of 64 bits are 0
			if scalar {
				t.sse(pre, false, 2, vreg(rd, 0), 0x10)
			} else if wide {
				t.vload(2, rd)
			} else {
				t.sse(0xf3, false, 2, vreg(rd, 0), 0x7e) // movq
			}
			fop := [...]byte{0xb8, 0xbc}[op>>2&1]
			if scalar {
				fop++ // vfmadd231ss, vfnmadd231ss
			}
			t.fma(double, fop, 2, 0, xr(1))
			t.movaps(0, 2)
		}
		if scalar {
			t.commit(double, rd, true)
			return true
		}
		t.vguard(double, 0)
		t.vstore(wide, rd)
		return true

	case inst&0xbf3ffc00 == 0x2e30c800, inst&0xbf3ffc00 == 0x2e30f800: // fmaxnmv, fminnmv, fmaxv, fminv
		if !q || double {
			return false
		}
		t.fpDefault()
		t.vload(0, rn)
		t.noNaN(false, 0, 0)
		t.ins(0x66, false, 1, xr(0), 0x0f, 0x70)
		t.raw(0xb1) // pshufd: neighbours swapped
		t.maxMin(false, a == 0, 0, 1)
		t.ins(0x66, false, 1, xr(0), 0x0f, 0x70)
		t.raw(0x4e) // halves swapped
		t.maxMin(false, a == 0, 0, 1)
		t.commit(false, rd, false)
		return true

	case inst&0xffbffc00 == 0x7e30d800: // faddp of a pair to a scalar
		t.fpDefault()
		t.constants()
		t.vfload(double, 0, rn)
		t.sse([...]byte{0xf2, 0x66}[inst>>22&1], false, 0, xr(0), 0x7c) // haddps, haddpd
		t.vguard(double, 0)
		t.commit(double, rd, false)
		return true

	case inst&0xff20cc00 == 0x1e204800: // fmax, fmin, fmaxnm, fminnm of scalars
		if inst>>23&1 != 0 {
			return false
		}
		// The other elements are zero, which raise nothing.
		pre := byte(0xf3) // movss; movsd is F2
		if double {
			pre = 0xf2
		}
		t.fpDefault()
		t.sse(pre, false, 0, vreg(rn, 0), 0x10)
		t.sse(pre, false, 1, vreg(rm, 0), 0x10)
		t.noNaN(double, 0, 1)
		t.maxMin(double, inst>>12&1 == 0, 0, 1)
		t.commit(double, rd, false)
		return true
	}
	return false
}
