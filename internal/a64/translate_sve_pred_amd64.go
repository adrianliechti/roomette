package a64

import (
	"math"
	"math/bits"
)

// SVE's permutes and immediates of vectors (0x05), its integer compares
// (0x24, 0x25) and its instructions of predicates (0x25) on x86-64.

func (t *translator) svePermute(i uint32) bool {
	esz, eb := i>>22&3, esize(i)
	rd, rn, rm := uint8(i&31), uint8(i>>5&31), uint8(i>>16&31)
	switch {
	case i&0xff3c0000 == 0x05000000: // ORR, EOR, AND of an immediate, DUPM
		imm, _, ok := DecodeBitMasks(i>>17&1, i>>5&63, i>>11&63, true, 64)
		if !ok {
			return false
		}
		if i>>22&3 == 3 {
			t.zconst(rd, imm)
			return true
		}
		t.vload(1, rd)
		t.splatConst(2, imm)
		t.p([3]byte{0xeb, 0xef, 0xdb}[i>>22&3], 1, 2)
		t.zstore(1, rd)
		return true
	case i&0xff300000 == 0x05100000: // CPY of an immediate, FCPY
		merge := true
		var imm uint64
		switch i >> 13 & 7 {
		case 6:
			if esz == 0 {
				return false
			}
			imm = ExpandFP(i>>5&0xff, format(int(eb/8)))
		case 0, 1, 2, 3:
			sh := i >> 13 & 1
			if esz == 0 && sh != 0 {
				return false
			}
			imm = Sextend(uint64(i>>5&0xff), 8) << (8 * sh)
			merge = i>>14&1 != 0
		default:
			return false
		}
		t.splatConst(2, pattern(imm, eb))
		t.constants()
		t.pmask(0, preg(i>>16&15), esz)
		if merge {
			t.vload(1, rd)
			t.blend(1, 2)
			t.zstore(1, rd)
		} else {
			t.p(0xdb, 2, 0)
			t.zstore(2, rd)
		}
		return true
	case i&0xffe0e000 == 0x05200000: // EXT
		pos := i>>16&31<<3 | i>>10&7
		if pos >= 16 || pos == 0 { // Zdn as it is
			return true
		}
		t.vload(1, rd)
		t.vload(2, rn)
		t.p3a(0x0f, 2, xr(1), byte(pos)) // palignr
		t.zstore(2, rd)
		return true
	case i&0xff20e000 == 0x05202000:
		return t.zPermuteT(i)
	case i&0xff20e000 == 0x05204000: // PUNPKLO, PUNPKHI
		op := i >> 16 & 31
		if i&0x210 != 0 || op&30 != 16 || i>>10&7 != 0 || esz != 0 {
			return false
		}
		t.movzx8(rax, xm(xRegs, RegP+2*int32(i>>5&15)+int32(op&1)))
		if hostBMI2 {
			t.movImm(false, xr(rcx), 0x5555)
			t.raw(0xc4, 0xe2, 0x7b, 0xf5, 0xc1) // pdep eax, eax, ecx
			t.mov16To(preg(i&15), rax)
			return true
		}
		for _, s := range [...]struct {
			n uint8
			m int32
		}{{4, 0x0f0f}, {2, 0x3333}, {1, 0x5555}} {
			t.mov(false, rcx, xr(rax))
			t.shift(xShl, false, xr(rcx), s.n)
			t.alu(xOr, false, rax, xr(rcx))
			t.aluImm(xAnd, false, xr(rax), s.m)
		}
		t.mov16To(preg(i&15), rax)
		return true
	case i&0xff20e000 == 0x05206000:
		return t.zInterleaveT(i)
	case i&0xff20c000 == 0x05208000:
		return t.zPermutePredicatedT(i)
	case i&0xff20c000 == 0x0520c000: // SEL
		t.vload(1, rm)
		t.vload(2, rn)
		t.constants()
		t.pmask(0, preg(i>>10&15), esz)
		t.blend(1, 2)
		t.zstore(1, rd)
		return true
	}
	return false
}

// zPermuteT translates DUP of an element or of a general register, TBL of
// all but doublewords, and the unpacks.
func (t *translator) zPermuteT(i uint32) bool {
	esz, rd, rn := i>>22&3, uint8(i&31), uint8(i>>5&31)
	switch i >> 10 & 7 {
	case 0: // DUP (indexed)
		tsz := i >> 16 & 31
		if tsz == 0 {
			return false
		}
		k := uint32(bits.TrailingZeros32(tsz))
		size, index := int32(1)<<k, int32((i>>22&3<<5|tsz)>>(k+1))
		switch {
		case (index+1)*size > 16:
			t.zconst(rd, 0)
		case size == 16:
			t.vload(1, rn)
			t.zstore(1, rd)
		default:
			t.loadSized(rax, vreg(rn, index*size), uint8(size))
			t.ins(0x66, true, 1, xr(rax), 0x0f, 0x6e) // movq
			t.splat(1, k)
			t.zstore(1, rd)
		}
		return true
	case 4: // TBL: PSHUFB, with the indexes of bytes of each element
		rm := uint8(i >> 16 & 31)
		t.vload(1, rn)
		t.vload(2, rm)
		switch esz {
		case 1: // 2k and 2k+1 of halfword k, k at most 8
			t.splatConst(3, pattern(8, 16))
			t.p38(0x3a, 2, 3) // pminuw
			t.splatConst(3, pattern(0x0202, 16))
			t.p(0xd5, 2, 3) // pmullw
			t.splatConst(3, pattern(0x0100, 16))
			t.p(0xfd, 2, 3) // paddw
		case 2: // 4k to 4k+3 of word k, k at most 4
			t.splatConst(3, pattern(4, 32))
			t.p38(0x3b, 2, 3) // pminud
			t.splatConst(3, pattern(0x04040404, 32))
			t.p38(0x40, 2, 3) // pmulld
			t.splatConst(3, pattern(0x03020100, 32))
			t.p(0xfe, 2, 3) // paddd
		case 3:
			return false
		}
		t.splatConst(3, pattern(0x70, 8))
		t.p(0xdc, 2, 3)   // paddusb: those past the vector to 0x80 and up, which PSHUFB clears
		t.p38(0x00, 1, 2) // pshufb
		t.zstore(1, rd)
		return true
	case 6:
		switch op := i >> 16 & 31; {
		case op == 0: // DUP (scalar)
			t.load(true, rax, rn, true)
			t.ins(0x66, true, 1, xr(rax), 0x0f, 0x6e)
			t.splat(1, esz)
			t.zstore(1, rd)
			return true
		case op&28 == 16 && esz != 0: // SUNPKLO, SUNPKHI, UUNPKLO, UUNPKHI
			t.vload(1, rn)
			if op&1 != 0 {
				t.ins(0x66, false, 1, xr(1), 0x0f, 0x70) // pshufd: the high half
				t.raw(0xee)
			}
			x := pmovx(esz-1, esz)
			if op&2 == 0 {
				x -= 0x10
			}
			t.p38(x, 1, 1)
			t.zstore(1, rd)
			return true
		}
	}
	return false
}

// zInterleaveT translates ZIP1, ZIP2, UZP1, UZP2, TRN1 and TRN2 where SSE
// has them at hand.
func (t *translator) zInterleaveT(i uint32) bool {
	esz, opc := i>>22&3, i>>10&7
	rd, rn, rm := uint8(i&31), uint8(i>>5&31), uint8(i>>16&31)
	t.vload(1, rn)
	t.vload(2, rm)
	switch {
	case opc == 0:
		t.px(punpkl[esz], 1, 2)
	case opc == 1:
		t.px(punpkh[esz], 1, 2)
	case esz == 3 && opc <= 5: // UZP and TRN of doublewords are ZIP's
		t.px(punpkl[3]+uint16(opc&1), 1, 2)
	case esz == 2 && opc <= 3: // UZP1, UZP2 of words
		t.sse(0, false, 1, xr(2), 0xc6) // shufps
		t.raw([2]byte{0x88, 0xdd}[opc&1])
	case (esz == 2 || esz == 1) && (opc == 4 || opc == 5): // TRN1, TRN2 of words and halfwords
		group, sh, sel := byte(0x73), uint8(32), byte(0xcc)
		if esz == 1 {
			group, sh, sel = 0x72, 16, 0xaa
		}
		if opc == 4 { // TRN1: the even elements of Zm up one
			t.pshift(group, 6, 2, sh)
		} else { // TRN2: the odd elements of Zn down one
			t.pshift(group, 2, 1, sh)
		}
		t.p3a(0x0e, 1, xr(2), sel) // pblendw
	default:
		return false
	}
	t.zstore(1, rd)
	return true
}

// zPermutePredicatedT translates CPY of a register, LASTA and LASTB.
func (t *translator) zPermutePredicatedT(i uint32) bool {
	esz, eb := i>>22&3, esize(i)
	rd, rn := uint8(i&31), uint8(i>>5&31)
	pg := i >> 10 & 7
	bytes := int32(eb / 8)
	switch op := i>>15&62 | i>>13&1; op {
	case 0x00, 0x11: // CPY of a SIMD&FP register, of a general register or SP
		if op == 0x11 {
			t.load(true, rax, rn, true)
			t.ins(0x66, true, 2, xr(rax), 0x0f, 0x6e)
		} else {
			t.vload(2, rn)
		}
		t.splat(2, esz)
		t.vload(1, rd)
		t.constants()
		t.pmask(0, preg(pg), esz)
		t.blend(1, 2)
		t.zstore(1, rd)
		return true
	case 0x04, 0x06, 0x01, 0x03: // LASTA, LASTB to a SIMD&FP or a general register
		// The byte of the last active element, or of the one before
		// the first if there is none.
		t.movzx16(rax, preg(pg))
		t.aluImm(xAnd, false, xr(rax), int32(predMask(eb)))
		t.bsr(false, rcx, xr(rax))
		t.movImm(false, xr(rdx), -bytes)
		t.cmov(ccE, false, rcx, xr(rdx))
		if op&2 == 0 { // LASTA: the one after it
			t.aluImm(xAdd, false, xr(rcx), bytes)
		}
		t.aluImm(xAnd, false, xr(rcx), 15)
		t.loadSized(rax, xmi(xRegs, rcx, 0, RegV+16*int32(rn)), uint8(bytes))
		if op&1 == 0 {
			t.setV(rd)
		} else {
			t.store(rd, false, rax)
		}
		return true
	}
	return false
}

// zCompareT translates CMP<cc> of vectors and of a vector and an
// immediate, but those with the doublewords of Zm.
func (t *translator) zCompareT(i uint32) bool {
	esz, ne := i>>22&3, i>>4&1
	var cond int
	var imm uint64
	vectors := false
	switch {
	case i>>24&1 == 0 && i>>21&1 == 0:
		op := i >> 13 & 7
		if op != 0 && op != 4 && op != 5 {
			return false
		}
		cond, vectors = zCompareVectors[op<<1|ne], true
	case i>>24&1 == 0:
		cond, imm = [4]int{zHS, zHI, zLO, zLS}[i>>13&1<<1|ne], uint64(i>>14&127)
	default:
		key := i>>15&1<<2 | i>>13&1<<1 | ne
		if key >= 6 {
			return false
		}
		cond, imm = [6]int{zGE, zGT, zLT, zLE, zEQ, zNE}[key], Sextend(uint64(i>>16&31), 5)
	}
	t.vload(1, uint8(i>>5&31))
	if vectors {
		t.vload(2, uint8(i>>16&31))
	} else {
		t.splatConst(2, pattern(imm, 8<<esz))
	}
	if cond >= zHS { // unsigned: compared with their sign bits flipped
		t.constants()
		t.pxm(0xef, 1, xm(rcx, cMSB+16*int32(esz)))
		t.pxm(0xef, 2, xm(rcx, cMSB+16*int32(esz)))
	}
	// XMM3 is where the condition holds, or (not) where it does not.
	not := false
	switch cond {
	case zEQ, zNE:
		t.movaps(3, 1)
		t.px(pcmpeq[esz], 3, 2)
		not = cond == zNE
	case zGT, zHI, zLE, zLS:
		t.movaps(3, 1)
		t.px(pcmpgt[esz], 3, 2)
		not = cond == zLE || cond == zLS
	default: // GE, HS, LT, LO: by Zm greater
		t.movaps(3, 2)
		t.px(pcmpgt[esz], 3, 1)
		not = cond == zGE || cond == zHS
	}
	if not {
		t.ones(4)
		t.p(0xef, 3, 4)
	}
	t.predResult(3, i>>10&7, i&15, esz, true)
	return true
}

func (t *translator) svePredicates(i uint32) bool {
	switch {
	case i&0xff204000 == 0x25000000:
		return t.zCompareT(i)
	case i&0xff30c000 == 0x25004000:
		return t.pLogicalT(i)
	case i&0xff30c000 == 0x25104000:
		return t.pBreakT(i)
	case i&0xff30c000 == 0x2510c000:
		return t.pMiscT(i)
	case i&0xff20e000 == 0x25200000:
		return t.pWhileT(i)
	case i&0xff20c000 == 0x25208000:
		return t.pCountT(i)
	case i&0xff20c000 == 0x2520c000:
		return t.zWideImmT(i)
	}
	return false
}

// pLogicalT translates AND, BIC, EOR, SEL, ORR, ORN, NOR and NAND of
// predicates, and their forms that set NZCV.
func (t *translator) pLogicalT(i uint32) bool {
	flags := i>>22&1 != 0
	op := i>>23&1<<2 | i>>9&1<<1 | i>>4&1
	if op == 3 && flags {
		return false
	}
	t.movzx16(rax, preg(i>>5&15))
	t.movzx16(rdx, preg(i>>16&15))
	t.movzx16(rcx, preg(i>>10&15))
	switch op {
	case 0: // AND
		t.alu(xAnd, false, rax, xr(rdx))
	case 1: // BIC
		t.not(false, xr(rdx))
		t.alu(xAnd, false, rax, xr(rdx))
	case 2: // EOR
		t.alu(xXor, false, rax, xr(rdx))
	case 3: // SEL
		t.alu(xAnd, false, rax, xr(rcx))
		t.not(false, xr(rcx))
		t.alu(xAnd, false, rdx, xr(rcx))
		t.alu(xOr, false, rax, xr(rdx))
		t.mov16To(preg(i&15), rax)
		return true
	case 4: // ORR
		t.alu(xOr, false, rax, xr(rdx))
	case 5: // ORN
		t.not(false, xr(rdx))
		t.alu(xOr, false, rax, xr(rdx))
	case 6: // NOR
		t.alu(xOr, false, rax, xr(rdx))
		t.not(false, xr(rax))
	default: // NAND
		t.alu(xAnd, false, rax, xr(rdx))
		t.not(false, xr(rax))
	}
	t.alu(xAnd, false, rax, xr(rcx))
	t.mov16To(preg(i&15), rax)
	if flags {
		t.mov(false, rdx, xr(rax))
		t.flagsOf()
	}
	return true
}

// pBreakT translates BRKA and BRKB, and BRKAS and BRKBS.
func (t *translator) pBreakT(i uint32) bool {
	b, flags, merge := i>>23&1 != 0, i>>22&1 != 0, i>>4&1 != 0
	if i>>9&1 != 0 || i>>16&15 != 0 || flags && merge {
		return false
	}
	d := i & 15
	t.movzx16(rcx, preg(i>>10&15))
	t.movzx16(rax, preg(i>>5&15))
	t.alu(xAnd, false, rax, xr(rcx))
	t.mov(false, rdx, xr(rax))
	t.unary(3, false, xr(rdx))       // neg
	t.alu(xAnd, false, rax, xr(rdx)) // the first active element that is set, if any
	t.lea(false, rdx, xm(rax, -1))   // and those before it, or all
	if !b {
		t.alu(xOr, false, rdx, xr(rax))
	}
	t.alu(xAnd, false, rdx, xr(rcx))
	if merge {
		t.movzx16(rax, preg(d))
		t.mov(false, rsi, xr(rcx))
		t.not(false, xr(rsi))
		t.alu(xAnd, false, rax, xr(rsi))
		t.alu(xOr, false, rdx, xr(rax))
	}
	t.mov16To(preg(d), rdx)
	if flags {
		t.flagsOf()
	}
	return true
}

// pMiscT translates PTEST, PTRUE, PTRUES, PFALSE, RDFFR, RDFFRS and
// PFIRST.
func (t *translator) pMiscT(i uint32) bool {
	d := i & 15
	switch {
	case i&0xffffc21f == 0x2550c000: // PTEST
		t.movzx16(rcx, preg(i>>10&15))
		t.movzx16(rdx, preg(i>>5&15))
		t.alu(xAnd, false, rdx, xr(rcx))
		t.flagsOf()
	case i&0xff3efc10 == 0x2518e000: // PTRUE, PTRUES
		eb := esize(i)
		var r uint16
		for e := range int(predCount(i>>5&31, eb)) {
			r |= predBit(e, eb)
		}
		t.mov16Imm(preg(d), r)
		if i>>16&1 != 0 {
			t.flagsConst(predTest(r, r, eb))
		}
	case i&0xfffffff0 == 0x2518e400: // PFALSE
		t.mov16Imm(preg(d), 0)
	case i&0xffbffe10 == 0x2518f000: // RDFFR, RDFFRS of a predicate
		t.movzx16(rcx, preg(i>>5&15))
		t.movzx16(rdx, ffr)
		t.alu(xAnd, false, rdx, xr(rcx))
		t.mov16To(preg(d), rdx)
		if i>>22&1 != 0 {
			t.flagsOf()
		}
	case i&0xfffffff0 == 0x2519f000: // RDFFR
		t.movzx16(rax, ffr)
		t.mov16To(preg(d), rax)
	case i&0xfffffe10 == 0x2558c000: // PFIRST
		t.movzx16(rcx, preg(i>>5&15))
		t.mov(false, rax, xr(rcx))
		t.unary(3, false, xr(rax))
		t.alu(xAnd, false, rax, xr(rcx))
		t.movzx16(rdx, preg(d))
		t.alu(xOr, false, rdx, xr(rax))
		t.mov16To(preg(d), rdx)
		t.alu(xAnd, false, rdx, xr(rcx))
		t.flagsOf()
	default:
		return false
	}
	return true
}

// pWhileT translates WHILELT, WHILELE, WHILELO and WHILELS: the number of
// elements is how far Xm is from Xn, up to all of them.
func (t *translator) pWhileT(i uint32) bool {
	if i>>10&1 == 0 {
		return false
	}
	esz, eb := i>>22&3, esize(i)
	wide, unsigned, eq := i>>12&1 != 0, i>>11&1 != 0, i>>4&1 != 0
	rn, rm := uint8(i>>5&31), uint8(i>>16&31)
	operand := func(r, g uint8) {
		switch {
		case wide:
			t.load(true, r, g, false)
		case unsigned:
			t.load(false, r, g, false)
		case g == 31:
			t.movAbs(r, 0)
		default:
			t.movsxd(r, gx(g))
		}
	}
	// rsi is the count where the condition holds of Xn, and 0 where not.
	l := int32(lanes(eb))
	most := l
	if eq {
		most = l - 1
	}
	from0 := rn == 31 && unsigned // as memcpy has it: Xm itself, or one more
	if from0 {
		operand(rsi, rm)
	} else {
		operand(rax, rn)
		operand(rcx, rm)
		t.mov(true, rsi, xr(rcx))
		t.alu(xSub, true, rsi, xr(rax))
	}
	t.movImm(false, xr(rdx), most)
	t.alu(xCmp, true, rsi, xr(rdx))
	t.cmov(ccA, false, rsi, xr(rdx))
	if eq {
		t.aluImm(xAdd, false, xr(rsi), 1)
	}
	if !from0 {
		t.movImm(false, xr(rdx), 0)
		t.alu(xCmp, true, rax, xr(rcx))
		never := [2][2]uint8{{ccGE, ccG}, {ccAE, ccA}}[bit(unsigned)][bit(eq)]
		t.cmov(never, false, rsi, xr(rdx))
	}
	if eq && !from0 { // Xn counts round past the largest Xm, which it is never above
		most := uint64(math.MaxInt32)
		switch {
		case wide && unsigned:
			most = math.MaxUint64
		case wide:
			most = math.MaxInt64
		case unsigned:
			most = math.MaxUint32
		}
		t.movAbs(rdx, most)
		t.alu(xCmp, true, rcx, xr(rdx))
		t.movImm(false, xr(rdx), l)
		t.cmov(ccE, false, rsi, xr(rdx))
	}
	// The elements: the bits below 1 << count << esz, those of their
	// lowest bytes.
	t.mov(false, rcx, xr(rsi))
	t.shift(xShl, false, xr(rcx), uint8(esz))
	if hostBMI2 {
		t.movImm(false, xr(rdx), int32(predMask(eb)))
		t.raw(0xc4, 0xe2, 0x70, 0xf5, 0xd2) // bzhi edx, edx, ecx
	} else {
		t.movImm(false, xr(rdx), 1)
		t.shiftCL(xShl, false, xr(rdx))
		t.aluImm(xSub, false, xr(rdx), 1)
		t.aluImm(xAnd, false, xr(rdx), int32(predMask(eb)))
	}
	t.mov16To(preg(i&15), rdx)
	if t.flagsDead() {
		return true
	}
	// NZCV of the first rsi of l elements: N if there is one, Z if there
	// is none, and C clear (the host's carry set) if all are.
	t.movImm(false, xr(rax), 0x4200)
	t.movImm(false, xr(rdx), 0x8200)
	t.test(false, xr(rsi), rsi)
	t.cmov(ccNE, false, rax, xr(rdx))
	t.lea(false, rdx, xm(rax, 0x100))
	t.aluImm(xCmp, false, xr(rsi), l)
	t.cmov(ccE, false, rax, xr(rdx))
	t.mov16To(slot(slotFlags), rax)
	return true
}

// pCountT translates CNTP, INCP and DECP of a register, SETFFR and WRFFR.
func (t *translator) pCountT(i uint32) bool {
	eb := esize(i)
	op, form, d := i>>16&63, i>>9&127, uint8(i&31)
	switch {
	case i == 0x252c9000: // SETFFR
		t.mov16Imm(ffr, 0xffff)
	case i&0xfffffe1f == 0x25289000: // WRFFR
		t.movzx16(rax, preg(i>>5&15))
		t.mov16To(ffr, rax)
	case !hostPOPCNT:
		return false
	case op == 0x20 && form&0x61 == 0x40: // CNTP
		t.movzx16(rax, preg(i>>10&15))
		t.alu(xAnd, false, rax, xm(xRegs, RegP+2*int32(i>>5&15)))
		t.aluImm(xAnd, false, xr(rax), int32(predMask(eb)))
		t.ins(0xf3, false, rax, xr(rax), 0x0f, 0xb8) // popcnt
		t.store(d, false, rax)
	case op&0x3e == 0x2c && form == 0x44: // INCP, DECP of a register
		t.movzx16(rax, preg(i>>5&15))
		t.aluImm(xAnd, false, xr(rax), int32(predMask(eb)))
		t.ins(0xf3, false, rax, xr(rax), 0x0f, 0xb8)
		if d != 31 {
			if op&1 != 0 {
				t.aluTo(xSub, true, gx(d), rax)
			} else {
				t.aluTo(xAdd, true, gx(d), rax)
			}
		}
	default:
		return false
	}
	return true
}

// zWideImmT translates the arithmetic of a vector and an immediate but
// the saturating ones of words and doublewords, DUP and FDUP.
func (t *translator) zWideImmT(i uint32) bool {
	esz, eb := i>>22&3, esize(i)
	rd := uint8(i & 31)
	op, sh, imm8 := i>>16&63, i>>13&1, uint64(i>>5&0xff)
	imm := Sextend(imm8, 8)
	var x uint16
	reverse := false
	switch {
	case op&0x38 == 0x20: // ADD, SUB, -, SUBR, SQADD, UQADD, SQSUB, UQSUB
		if esz == 0 && sh != 0 {
			return false
		}
		imm = imm8 << (8 * sh)
		switch op & 7 {
		case 0:
			x = padd[esz]
		case 1:
			x = psub[esz]
		case 3:
			x, reverse = psub[esz], true
		case 4, 5, 6, 7:
			if esz > 1 {
				return false
			}
			x = [4]uint16{0xec, 0xdc, 0xe8, 0xd8}[op&3] + uint16(esz)
		}
	case op&0x3c == 0x28 && sh == 0: // SMAX, UMAX, SMIN, UMIN
		x = [4][4]uint16{pmaxs, pmaxu, pmins, pminu}[op&3][esz]
		if op&1 != 0 {
			imm = imm8
		}
	case op == 0x30 && sh == 0: // MUL
		x = [4]uint16{0, 0xd5, 0x140, 0}[esz]
	case op == 0x38 && (esz != 0 || sh == 0): // DUP
		t.zconst(rd, pattern(imm<<(8*sh), eb))
		return true
	case op == 0x39 && sh == 0 && esz != 0: // FDUP
		t.zconst(rd, pattern(ExpandFP(uint32(imm8), format(int(eb/8))), eb))
		return true
	}
	if x == 0 {
		return false
	}
	t.vload(1, rd)
	if op&0x38 == 0x20 && op&5 == 4 {
		// SQADD, SQSUB of an immediate that is no signed element: in
		// steps of the largest, which saturate as the whole would.
		for most := uint64(1)<<(eb-1) - 1; imm > most; imm -= most {
			t.splatConst(2, pattern(most, eb))
			t.px(x, 1, 2)
		}
	}
	t.splatConst(2, pattern(imm, eb))
	if reverse {
		t.px(x, 2, 1)
		t.zstore(2, rd)
		return true
	}
	t.px(x, 1, 2)
	t.zstore(1, rd)
	return true
}
