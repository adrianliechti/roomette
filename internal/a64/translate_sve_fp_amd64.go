package a64

// SVE's floating point of singles and doubles on x86-64 (0x64, 0x65). Half
// precision is the reference's.

// zfpLoad loads Z register n into XMM register x, with 1.0 in the elements
// that XMM0 has inactive. It needs rcx and uses XMM6.
func (t *translator) zfpLoad(x, n uint8, double bool) {
	t.sse(0x66, false, x, cx(cOne, double), 0x6f) // movdqa
	t.vload(6, n)
	t.blend(x, 6)
}

// fpArith are the packed operations of zFPOps and the unpredicated forms:
// add, subtract, multiply, divide.
var fpArith = [16]byte{0x58, 0x5c, 0x59, 0x5c, 12: 0x5e, 13: 0x5e}

func (t *translator) sveFP(i uint32) bool {
	esz := i >> 22 & 3
	if esz < 2 {
		return false
	}
	double := esz == 3
	rd, rn, rm := uint8(i&31), uint8(i>>5&31), uint8(i>>16&31)
	pg := i >> 10 & 7
	switch {
	case i&0xff20e000 == 0x65000000: // FADD, FSUB, FMUL
		opc := i >> 10 & 7
		if opc > 2 {
			return false
		}
		t.fpDefault()
		t.constants()
		t.vload(3, rn)
		t.vload(2, rm)
		t.pf(double, fpArith[opc], 3, xr(2))
		t.vguard(double, 3)
		t.zstore(3, rd)
		return true
	case i&0xff3ce000 == 0x65042000: // FMAXNMV, FMINNMV, FMAXV, FMINV
		// The inactive elements are the infinity that the others are
		// all on the right side of, which the guard of the result
		// leaves to the reference if it comes out.
		max := i>>16&1 == 0
		t.fpDefault()
		if i>>17&1 == 0 { // FMAXNMV and FMINNMV of none are the default NaN
			t.movzx16(rax, preg(pg))
			t.aluImm(xAnd, false, xr(rax), int32(predMask(8<<esz)))
			t.step(ccE)
		}
		inf, sign := uint64(0x7f800000), uint64(1)<<31
		if double {
			inf, sign = 0x7ff0000000000000, 1<<63
		}
		if max {
			inf |= sign
		}
		t.constants()
		t.pmask(0, preg(pg), esz)
		t.vload(1, rn)
		t.splatConst(2, pattern(inf, 8<<esz))
		t.blend(2, 1)
		t.noNaN(double, 2, 2)
		t.ins(0x66, false, 1, xr(2), 0x0f, 0x70)
		t.raw(0x4e) // pshufd: halves swapped
		t.maxMin(double, max, 2, 1)
		if !double {
			t.ins(0x66, false, 1, xr(2), 0x0f, 0x70)
			t.raw(0xb1) // neighbours swapped
			t.maxMin(false, max, 2, 1)
		}
		t.movaps(0, 2)
		t.commit(double, rd, true)
		return true
	case i&0xff38e000 == 0x65002000: // FADDV: the inactive elements +0, added pairwise
		if i>>16&7 != 0 {
			return false
		}
		t.fpDefault()
		t.constants()
		t.pmask(0, preg(pg), esz)
		t.vload(1, rn)
		t.p(0xdb, 1, 0)
		pre := byte(0xf2) // haddps; haddpd is 66
		if double {
			pre = 0x66
		}
		t.sse(pre, false, 1, xr(1), 0x7c)
		if !double {
			t.sse(pre, false, 1, xr(1), 0x7c)
		}
		t.movaps(0, 1)
		t.commit(double, rd, true)
		return true
	case i&0xff3efc00 == 0x650e3000:
		return false // FRECPE, FRSQRTE
	case i&0xff3ce000 == 0x65102000: // compares with zero
		cond := [8]int{zGE, zGT, zLT, zLE, zEQ, -1, zNE, -1}[i>>15&6|i>>4&1]
		if cond < 0 {
			return false
		}
		t.fpDefault()
		t.constants()
		t.pmask(0, preg(pg), esz)
		t.zfpLoad(1, rn, double)
		t.p(0xef, 2, 2)
		x, y, pred := uint8(1), uint8(2), byte(0)
		switch cond {
		case zGE:
			x, y, pred = 2, 1, 2 // 0 <= n
		case zGT:
			x, y, pred = 2, 1, 1
		case zLT:
			pred = 1
		case zLE:
			pred = 2
		case zNE:
			pred = 4
		}
		t.pf(double, 0xc2, x, xr(y)) // cmpps
		t.raw(pred)
		t.predResult(x, pg, i&15, esz, false)
		return true
	case i&0xff3fe000 == 0x65182000: // FADDA
		t.fpDefault()
		// A NaN in Vdn, which no element may touch, is the
		// reference's: an inactive element raises nothing.
		if double {
			t.mov(true, rax, vreg(rd, 0))
			t.shift(xShl, true, xr(rax), 1)
			t.movAbs(rdx, 0x7ff0000000000000<<1)
			t.alu(xCmp, true, rax, xr(rdx))
		} else {
			t.mov(false, rax, vreg(rd, 0))
			t.shift(xShl, false, xr(rax), 1)
			t.aluImm(xCmp, false, xr(rax), -0x1000000) // 0x7f800000<<1
		}
		t.step(ccA)
		t.constants()
		t.pmask(0, preg(pg), esz)
		t.sse(0x66, false, 3, cx(cSign, double), 0x6f) // -0 where inactive
		t.vload(4, rn)
		t.blend(3, 4)
		pre := byte(0xf3) // addss, movss; F2 of doubles
		if double {
			pre = 0xf2
		}
		t.sse(pre, false, 1, vreg(rd, 0), 0x10)
		t.sse(pre, false, 1, xr(3), 0x58)
		for _, e := range [][]byte{{0x55, 0xaa, 0xff}, {0xee}}[esz-2] {
			t.ins(0x66, false, 4, xr(3), 0x0f, 0x70) // pshufd
			t.raw(e)
			t.sse(pre, false, 1, xr(4), 0x58)
		}
		t.movaps(0, 1)
		t.commit(double, rd, true)
		return true
	case i&0xff204000 == 0x65004000: // compares of vectors
		cond := [8]int{zGE, zGT, zEQ, zNE, zUO, zACGE, -1, zACGT}[i>>13&4|i>>12&2|i>>4&1]
		if cond < 0 {
			return false
		}
		t.fpDefault()
		t.constants()
		t.pmask(0, preg(pg), esz)
		t.zfpLoad(1, rn, double)
		t.zfpLoad(2, rm, double)
		if cond == zACGE || cond == zACGT {
			t.pxm(0xdb, 1, cx(cAbs, double))
			t.pxm(0xdb, 2, cx(cAbs, double))
		}
		x, y, pred := uint8(1), uint8(2), byte(0)
		switch cond {
		case zGE, zACGE:
			x, y, pred = 2, 1, 2 // m <= n
		case zGT, zACGT:
			x, y, pred = 2, 1, 1
		case zNE:
			pred = 4
		case zUO:
			pred = 3
		}
		t.pf(double, 0xc2, x, xr(y))
		t.raw(pred)
		t.predResult(x, pg, i&15, esz, false)
		return true
	case i&0xff30e000 == 0x65008000: // FADD to FDIV, predicated
		opc := i >> 16 & 15
		if opc >= 9 && opc <= 11 || opc >= 14 {
			return false
		}
		t.fpDefault()
		t.constants()
		t.pmask(0, preg(pg), esz)
		t.vload(1, rd)
		t.zfpLoad(3, rd, double)
		t.zfpLoad(2, rn, double)
		switch {
		case opc >= 4 && opc <= 7: // FMAXNM, FMINNM, FMAX, FMIN: of numbers
			t.noNaN(double, 3, 2)
			t.maxMin(double, opc&1 == 0, 3, 2)
		case opc == 3 || opc == 12: // FSUBR, FDIVR
			t.movaps(4, 2)
			t.pf(double, fpArith[opc], 4, xr(3))
			t.movaps(3, 4)
			t.vguard(double, 3)
		case opc == 8: // FABD
			t.pf(double, 0x5c, 3, xr(2))
			t.vguard(double, 3)
			t.pxm(0xdb, 3, cx(cAbs, double))
		default:
			t.pf(double, fpArith[opc], 3, xr(2))
			t.vguard(double, 3)
		}
		t.blend(1, 3)
		t.zstore(1, rd)
		return true
	case i&0xff20e000 == 0x6500a000:
		return t.zFPUnaryT(i)
	case i&0xff200000 == 0x65200000: // FMLA, FMLS, FNMLA, FNMLS, FMAD, FMSB, FNMAD, FNMSB
		if !hostFMA {
			return false
		}
		opc := i >> 13 & 7
		negX, negA := opc&3 == 1 || opc&3 == 2, opc&2 != 0
		op := byte(0xb8) // vfmadd231: a + x*y
		switch {
		case negX && negA:
			op = 0xbe // vfnmsub231: -a - x*y
		case negX:
			op = 0xbc // vfnmadd231: a - x*y
		case negA:
			op = 0xba // vfmsub231: x*y - a
		}
		a, x, y := rd, rn, rm
		if opc&4 != 0 {
			a, x, y = rm, rd, rn
		}
		t.fpDefault()
		t.constants()
		t.pmask(0, preg(pg), esz)
		t.vload(1, rd)
		t.zfpLoad(3, a, double)
		t.zfpLoad(2, x, double)
		t.zfpLoad(4, y, double)
		t.fma(double, op, 3, 2, xr(4))
		t.vguard(double, 3)
		t.blend(1, 3)
		t.zstore(1, rd)
		return true
	}
	return false
}

// zFPUnaryT translates FRINT* but FRINTA, FSQRT, SCVTF and FCVTZS of
// words, and FCVT between singles and doubles.
func (t *translator) zFPUnaryT(i uint32) bool {
	esz, op := i>>22&3, i>>16&31
	rd, rn := uint8(i&31), uint8(i>>5&31)
	double := esz == 3
	pg := i >> 10 & 7
	t.fpDefault()
	t.constants()
	t.pmask(0, preg(pg), esz)
	t.vload(1, rd)
	switch {
	case op == 13: // FSQRT
		t.zfpLoad(3, rn, double)
		t.pf(double, 0x51, 3, xr(3))
		t.vguard(double, 3)
	case op < 8 && op != 4 && op != 5: // FRINTN, FRINTP, FRINTM, FRINTZ, FRINTX, FRINTI
		t.zfpLoad(3, rn, double)
		round := byte(0x08) // roundps; roundpd is 09
		if double {
			round = 0x09
		}
		t.p3a(round, 3, xr(3), [8]byte{8, 10, 9, 11, 6: 4, 7: 12}[op])
		t.vguard(double, 3)
	case op == 0x14 && esz == 2: // SCVTF of words: zero where inactive
		t.vload(3, rn)
		t.p(0xdb, 3, 0)
		t.sse(0, false, 3, xr(3), 0x5b) // cvtdq2ps
	case op == 0x1c && esz == 2: // FCVTZS of words, in range
		t.zfpLoad(3, rn, false)
		t.sse(0x66, false, 5, cx(cIntMin, false), 0x6f)
		t.pf(false, 0xc2, 5, xr(3)) // cmpleps: -2^31 <= x
		t.raw(2)
		t.movaps(6, 3)
		t.pf(false, 0xc2, 6, cx(cIntEnd, false)) // cmpltps: x < 2^31
		t.raw(1)
		t.p(0xdb, 5, 6)
		t.pf(false, 0x50, rax, xr(5))
		t.aluImm(xCmp, false, xr(rax), 15)
		t.step(ccNE)
		t.sse(0xf3, false, 3, xr(3), 0x5b) // cvttps2dq
	case op == 0x0b && esz == 3: // FCVT of singles to doubles, from the low half of each
		t.zfpLoad(3, rn, false)
		t.ins(0x66, false, 3, xr(3), 0x0f, 0x70) // pshufd
		t.raw(0x88)
		t.sse(0, false, 3, xr(3), 0x5a) // cvtps2pd
		t.vguard(true, 3)
	case op == 0x0a && esz == 3: // FCVT of doubles to singles, in the low half of each
		t.zfpLoad(3, rn, true)
		t.sse(0x66, false, 3, xr(3), 0x5a) // cvtpd2ps
		t.vguard(false, 3)
		t.ins(0x66, false, 3, xr(3), 0x0f, 0x70)
		t.raw(0xd8)
	default:
		return false
	}
	t.blend(1, 3)
	t.zstore(1, rd)
	return true
}

// sveFPIndexed translates FMLA, FMLS and FMUL of singles and doubles by an
// element.
func (t *translator) sveFPIndexed(i uint32) bool {
	fmla := i&0xff20f800 == 0x64200000
	if !fmla && i&0xff20fc00 != 0x64202000 || i>>23&1 == 0 || fmla && !hostFMA {
		return false
	}
	_, mreg, index := zIndexed(i)
	double := i>>22&1 != 0
	rd, rn := uint8(i&31), uint8(i>>5&31)
	imm := byte(index) * 0x55
	if double {
		imm = [2]byte{0x44, 0xee}[index]
	}
	t.fpDefault()
	t.constants()
	t.vload(2, uint8(mreg))
	t.ins(0x66, false, 2, xr(2), 0x0f, 0x70) // pshufd
	t.raw(imm)
	t.vload(3, rn)
	if !fmla {
		t.pf(double, 0x59, 3, xr(2))
		t.vguard(double, 3)
		t.zstore(3, rd)
		return true
	}
	t.vload(1, rd)
	op := byte(0xb8)
	if i>>10&1 != 0 {
		op = 0xbc // FMLS: a - x*y
	}
	t.fma(double, op, 1, 3, xr(2))
	t.vguard(double, 1)
	t.zstore(1, rd)
	return true
}
