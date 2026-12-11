package a64

import (
	"math/bits"

	"golang.org/x/sys/cpu"
)

// Floating point and AdvSIMD on x86-64. The V registers stay in struct
// kw_regs; an instruction loads what it needs into XMM0 to XMM2 or into
// general registers.
//
// Arithmetic is SSE2's, which rounds as the guest does while the guest's
// FPCR is 0, and so a block checks that once before its first such
// instruction (fpDefault). Where the two differ is at the edges: which NaN
// comes out, when a tiny result counts as an underflow, what a conversion
// does out of range. A result is therefore only kept if it is zero or a
// normal number away from both ends of its range (commit); any other makes
// the instruction the reference's, which computes it again. The host's
// exception flags of the attempt are ones the guest raises too.

var hostFMA = cpu.X86.HasFMA

// hostF16C says whether the host converts halves to singles and back
// (VCVTPH2PS, VCVTPS2PH), which are VEX instructions: the system has to
// keep the state of AVX too. A conversion from a half is exact, and one to
// a half rounds as MXCSR says, which is the guest's rounding while its FPCR
// is 0; a double goes to a half through the reference, since through a
// single it would be rounded twice.
var hostF16C = cpu.X86.HasF16C && cpu.X86.HasAVX

// vreg is half of a V register: 0 the low 64 bits, 8 the high.
func vreg(n uint8, half int32) opnd { return xm(xRegs, RegV+16*int32(n)+half) }

// setV writes rax to the low half of V register rd and clears the high one,
// as writing a scalar does.
func (t *translator) setV(rd uint8) {
	t.movTo(true, vreg(rd, 0), rax)
	t.movImm(true, vreg(rd, 8), 0)
}

// fpDefault makes the instruction the reference's unless the guest rounds
// to nearest without any of FPCR's modes.
func (t *translator) fpDefault() {
	if !t.fpChecked {
		t.aluImm(xCmp, false, xm(xRegs, RegFPCR), 0)
		t.late = append(t.late, late{kind: lateStep, at: t.jcc(ccNE), k: t.n, pc: t.pc})
		t.fpChecked = true
	}
}

// step makes the instruction the reference's if the host's flags say cc.
func (t *translator) step(cc uint8) {
	t.late = append(t.late, late{kind: lateStep, at: t.jcc(cc), k: t.n, pc: t.pc})
}

// commit writes the scalar in XMM0 to V register rd. With guard, a result
// that is not zero or plainly normal makes the instruction the reference's.
func (t *translator) commit(double bool, rd uint8, guard bool) {
	t.sse(0x66, double, 0, xr(rax), 0x7e) // movq rax, xmm0 or movd eax, xmm0
	if guard {
		shift, span := uint8(24), int32(0xfc)
		if double {
			shift, span = 53, 0x7fc
		}
		t.mov(double, rcx, xr(rax))
		t.shift(xShl, double, xr(rcx), 1) // without the sign
		zero := t.jcc(ccE)
		t.shift(xShr, double, xr(rcx), shift) // the exponent
		t.aluImm(xSub, false, xr(rcx), 2)
		t.aluImm(xCmp, false, xr(rcx), span)
		t.step(ccAE)
		t.bind(zero)
	}
	t.setV(rd)
}

// halfGuard makes the instruction the reference's unless the half in the
// low 16 bits of eax is zero or a normal number with an exponent from 2 to
// the largest but one, as commit has a single. It uses rcx.
func (t *translator) halfGuard() {
	t.mov(false, rcx, xr(rax))
	t.aluImm(xAnd, false, xr(rcx), 0x7fff) // without the sign
	zero := t.jcc(ccE)
	t.aluImm(xSub, false, xr(rcx), 0x0800) // exponent 2
	t.aluImm(xCmp, false, xr(rcx), 0x7000) // up to exponent 29
	t.step(ccAE)
	t.bind(zero)
}

// fpImm expands the 8-bit immediate of a floating-point constant.
func fpImm(imm8 uint32, double bool) uint64 {
	sign, b6, low := uint64(imm8>>7), uint64(imm8>>6&1), uint64(imm8&0x3f)
	if double {
		return sign<<63 | (b6^1)<<62 | (b6*0xff)<<54 | low<<48
	}
	return sign<<31 | (b6^1)<<30 | (b6*0x1f)<<25 | low<<19
}

// simdImm expands the immediate of MOVI, MVNI and the vector FMOV to 64
// bits, or reports false for the forms that change part of a register.
func simdImm(op, cmode, imm8 uint32) (v uint64, ok bool) {
	imm := uint64(imm8)
	rep := func(v uint64, bits uint) uint64 {
		for ; bits < 64; bits *= 2 {
			v |= v << bits
		}
		return v
	}
	switch {
	case cmode&9 == 0: // 32 bits, shifted
		v = rep(imm<<(8*(cmode>>1&3)), 32)
	case cmode&0xd == 8: // 16 bits, shifted
		v = rep(imm<<(8*(cmode>>1&1)), 16)
	case cmode&0xe == 0xc: // 32 bits, ones shifted in
		v = rep(imm<<8|0xff, 32)
		if cmode&1 != 0 {
			v = rep(imm<<16|0xffff, 32)
		}
	case cmode == 0xe && op == 0:
		return rep(imm, 8), true
	case cmode == 0xe: // a byte for each bit
		for i := range uint(8) {
			if imm>>i&1 != 0 {
				v |= 0xff << (8 * i)
			}
		}
		return v, true
	case cmode == 0xf && op == 0:
		return rep(fpImm(imm8, false), 32), true
	case cmode == 0xf:
		return fpImm(imm8, true), true
	default:
		return 0, false // orr, bic
	}
	if op != 0 {
		v = ^v
	}
	return v, true
}

// fp translates the floating-point and AdvSIMD instructions that have a
// translation.
func (t *translator) fp(inst uint32) bool {
	rd, rn, rm := uint8(inst&31), uint8(inst>>5&31), uint8(inst>>16&31)
	double := inst>>22&1 != 0
	pre := byte(0xf3) // the scalar single prefix; double is F2
	if double {
		pre = 0xf2
	}
	sized := func(dst uint8, src opnd) { t.mov(double, dst, src) }

	switch {
	case inst&0x7f36fc00 == 0x1e260000 || inst&0xfffefc00 == 0x9eae0000:
		// fmov between a general register and a V register's low or high half
		toV, sf, top := inst>>16&1 != 0, inst>>31 != 0, inst>>19&3 == 1
		switch {
		case top && inst>>22&3 == 2 && sf:
			if toV {
				t.load(true, rax, rn, false)
				t.movTo(true, vreg(rd, 8), rax)
			} else {
				t.mov(true, rax, vreg(rn, 8))
				t.store(rd, false, rax)
			}
		case top || inst>>19&3 != 0 || inst>>23&1 != 0 || sf != double:
			return false
		case toV:
			t.load(sf, rax, rn, false)
			t.setV(rd)
		default:
			t.mov(sf, rax, vreg(rn, 0))
			t.store(rd, false, rax)
		}
	case inst&0xffa07c00 == 0x1e204000 && inst>>23&1 == 0 && inst>>17&0xf == 0:
		// One source: fmov, fabs, fneg, fsqrt (bits 16:15)
		switch inst >> 15 & 3 {
		case 0:
			sized(rax, vreg(rn, 0))
		case 1, 2:
			t.fpDefault() // AH keeps the sign of a NaN, NEP the rest of the register
			sized(rax, vreg(rn, 0))
			top := uint8(31)
			if double {
				top = 63
			}
			t.bit(uint8(5+inst>>15&3), double, xr(rax), top) // btr or btc of the sign
		default:
			t.fpDefault()
			t.sse(pre, false, 0, vreg(rn, 0), 0x51) // sqrt
			t.commit(double, rd, true)
			return true
		}
		t.setV(rd)
	case inst&0xffbe7c00 == 0x1e244000: // frintn, frintp, frintm, frintz: no result is inexact
		t.fpDefault()
		t.sse(pre, false, 0, vreg(rn, 0), 0x10)
		round := byte(0x0a) // roundss; roundsd follows it
		if double {
			round = 0x0b
		}
		t.ins(0x66, false, 0, xr(0), 0x0f, 0x3a, round)
		t.raw([...]byte{0, 2, 1, 3}[inst>>15&3] | 8)
		t.commit(double, rd, true)
	case inst&0xfffffc00 == 0x1e22c000, inst&0xfffffc00 == 0x1e624000: // fcvt to double, to single
		t.fpDefault()
		t.sse(pre, false, 0, vreg(rn, 0), 0x5a)
		t.commit(!double, rd, true)
	case hostF16C && (inst&0xfffffc00 == 0x1ee24000 || inst&0xfffffc00 == 0x1ee2c000): // fcvt from half, to single or double
		// The half alone, so that what follows it in the register
		// raises nothing. A NaN or an infinity is commit's to leave to
		// the reference, which says what a NaN becomes.
		toDouble := inst>>15&1 != 0
		t.fpDefault()
		t.movzx16(rax, vreg(rn, 0))
		t.sse(0x66, false, 0, xr(rax), 0x6e) // movd xmm0, eax
		t.vex66(2, 0x13, 0, xr(0))           // vcvtph2ps xmm0, xmm0
		if toDouble {
			t.sse(0xf3, false, 0, xr(0), 0x5a) // cvtss2sd: exact
		}
		t.commit(toDouble, rd, true)
	case hostF16C && inst&0xfffffc00 == 0x1e23c000: // fcvt to half, from single
		t.fpDefault()
		t.sse(0x66, false, 0, vreg(rn, 0), 0x6e) // movd xmm0, the single alone
		t.vex66(3, 0x1d, 0, xr(0))               // vcvtps2ph xmm0, xmm0: rounded as MXCSR says
		t.raw(4)
		t.sse(0x66, false, 0, xr(rax), 0x7e) // movd eax, xmm0: the half, and zeros above
		t.halfGuard()
		t.setV(rd)
	case inst&0xff20fc07 == 0x1e202000 && inst>>23&1 == 0: // fcmp, fcmpe
		t.fpDefault()
		t.sse(pre, false, 0, vreg(rn, 0), 0x10)
		cmp := byte(0x66) // ucomisd; ucomiss has no prefix
		if !double {
			cmp = 0
		}
		t.flags = false
		if inst>>3&1 != 0 {
			t.sse(0x66, false, 1, xr(1), 0x57) // xorpd xmm1, xmm1
			t.sse(cmp, false, 0, xr(1), 0x2e)
		} else {
			t.sse(cmp, false, 0, vreg(rm, 0), 0x2e)
		}
		t.step(ccP) // unordered: the reference says what a NaN raises
		// The guest's flags for greater, equal and less, as slotFlags
		// keeps them.
		t.movAbs(rax, 0x0200)
		t.movAbs(rcx, 0x4200)
		t.cmov(ccE, false, rax, xr(rcx))
		t.movAbs(rcx, 0x8300)
		t.cmov(ccB, false, rax, xr(rcx))
		t.mov16To(slot(slotFlags), rax)
	case inst&0xffa01fe0 == 0x1e201000 && inst>>23&1 == 0: // fmov with a constant
		t.movAbs(rax, fpImm(inst>>13&0xff, double))
		t.setV(rd)
	case inst&0xffa00c00 == 0x1e200c00 && inst>>23&1 == 0: // fcsel
		cond := uint8(inst >> 12 & 0xf)
		if cond < 14 {
			t.needFlags()
			sized(rax, vreg(rm, 0))
			t.cmov(xcc[cond], double, rax, vreg(rn, 0))
		} else {
			sized(rax, vreg(rn, 0))
		}
		t.setV(rd)
	case inst&0xffa0cc00 == 0x1e200800 && inst>>23&1 == 0: // fmul, fdiv, fadd, fsub
		t.fpDefault()
		t.sse(pre, false, 0, vreg(rn, 0), 0x10)
		t.sse(pre, false, 0, vreg(rm, 0), [...]byte{0x59, 0x5e, 0x58, 0x5c}[inst>>12&3])
		t.commit(double, rd, true)
	case inst&0xff800000 == 0x1f000000 && hostFMA: // fmadd, fmsub, fnmadd, fnmsub
		ra := uint8(inst >> 10 & 31)
		t.fpDefault()
		t.sse(pre, false, 0, vreg(ra, 0), 0x10)
		t.sse(pre, false, 1, vreg(rn, 0), 0x10)
		// a + n*m, a - n*m, -a - n*m, -a + n*m
		t.fma(double, [...]byte{0xb9, 0xbd, 0xbf, 0xbb}[inst>>20&2|inst>>15&1], 0, 1, vreg(rm, 0))
		t.commit(double, rd, true)

	case inst&0x7fbefc00 == 0x1e220000 && inst>>23&1 == 0, inst&0xdfbffc00 == 0x5e21d800:
		// scvtf, ucvtf: from a general register, or within a V register
		// (then the integer has the size of the result)
		t.fpDefault()
		scalar := inst>>30&1 != 0
		unsigned, wide := inst>>16&1 != 0, inst>>31 != 0
		if scalar {
			unsigned, wide = inst>>29&1 != 0, double
			t.mov(wide, rax, vreg(rn, 0))
		} else {
			t.load(wide, rax, rn, false)
		}
		if !wide && !unsigned {
			t.movsxd(rax, xr(rax))
		}
		big := -1
		if wide && unsigned {
			// Above the signed range: half of it, keeping the bit
			// that falls off for the rounding, then doubled.
			t.test(true, xr(rax), rax)
			small := t.jcc(ccNS)
			t.mov(true, rcx, xr(rax))
			t.shift(xShr, true, xr(rax), 1)
			t.aluImm(xAnd, false, xr(rcx), 1)
			t.alu(xOr, true, rax, xr(rcx))
			t.sse(pre, true, 0, xr(rax), 0x2a) // cvtsi2sd xmm0, rax
			t.sse(pre, false, 0, xr(0), 0x58)  // add xmm0, xmm0
			big = t.jmp()
			t.bind(small)
		}
		t.sse(pre, true, 0, xr(rax), 0x2a)
		if big >= 0 {
			t.bind(big)
		}
		t.commit(double, rd, false)
	case inst&0x7fbefc00 == 0x1e380000 && inst>>23&1 == 0, inst&0xdfbffc00 == 0x5ea1b800:
		// fcvtzs, fcvtzu: to a general register, or within a V register
		t.fpDefault()
		scalar := inst>>30&1 != 0
		unsigned, wide := inst>>16&1 != 0, inst>>31 != 0
		if scalar {
			unsigned, wide = inst>>29&1 != 0, double
		}
		t.sse(pre, false, 0, vreg(rn, 0), 0x10)
		// Out of the result's range the guest's conversion saturates
		// and is invalid, while the host's may succeed and call itself
		// inexact. So the range is checked first, and whatever is
		// outside, or no number, is the reference's. From 2^63 on the
		// host cannot convert at all.
		low, high, closed := uint64(0xbff0000000000000), uint64(0x41f0000000000000), false // above -1, below 2^32
		switch {
		case unsigned && wide:
			high = 0x43e0000000000000
		case unsigned:
		case wide:
			low, high, closed = 0xc3e0000000000000, 0x43e0000000000000, true // from -2^63, below 2^63
		default:
			low, high = 0xc1e0000000200000, 0x41e0000000000000 // above -2^31-1, below 2^31
		}
		if !double {
			low, high = 0xbf800000, 0x4f800000
			switch {
			case unsigned && wide:
				high = 0x5f000000
			case unsigned:
			case wide:
				low, high, closed = 0xdf000000, 0x5f000000, true
			default:
				low, high, closed = 0xcf000000, 0x4f000000, true // from -2^31: no single lies between it and -2^31-1
			}
		}
		for i, limit := range [...]uint64{low, high} {
			t.movAbs(rax, limit)
			t.sse(0x66, true, 1, xr(rax), 0x6e) // movq xmm1, rax
			t.flags = false
			if double {
				t.sse(0x66, false, 0, xr(1), 0x2e) // ucomisd
			} else {
				t.sse(0, false, 0, xr(1), 0x2e) // ucomiss
			}
			switch {
			case i == 1:
				t.step(ccAE)
			case closed:
				t.step(ccB) // below, or unordered
			default:
				t.step(ccBE)
			}
		}
		t.sse(pre, true, rax, xr(0), 0x2c) // cvttsd2si rax, xmm0
		if !wide {
			t.mov(false, rax, xr(rax))
		}
		if scalar {
			t.setV(rd)
		} else {
			t.store(rd, false, rax)
		}

	case inst&0xff20fc00 == 0x7e202c00: // uqsub of two scalars
		bytes := uint8(1) << (inst >> 22 & 3)
		t.loadSized(rax, vreg(rn, 0), bytes)
		t.loadSized(rcx, vreg(rm, 0), bytes)
		t.alu(xSub, true, rax, xr(rcx))
		fits := t.jcc(ccAE)
		t.movAbs(rax, 0)
		t.aluImm(xOr, false, xm(xRegs, RegFPSR), 1<<27) // QC: it saturated
		t.bind(fits)
		t.setV(rd)

	case inst&0xbfe0fc00 == 0x0e000c00: // dup from a general register
		p := uint32(bits.TrailingZeros32(inst >> 16 & 31))
		if p > 3 || p == 3 && inst>>30&1 == 0 {
			return false
		}
		t.load(true, rax, rn, false)
		t.spread(1 << p)
		t.vector(inst, rd)
	case inst&0x9ff80c00 == 0x0f000400: // movi, mvni, fmov of a vector
		op, cmode := inst>>29&1, inst>>12&0xf
		v, ok := simdImm(op, cmode, inst>>16&7<<5|inst>>5&31)
		if !ok && cmode < 12 && cmode&1 != 0 {
			// orr, bic with a constant: what movi would make of it
			v, _ = simdImm(0, cmode&^1, inst>>16&7<<5|inst>>5&31)
			how := uint8(xOr)
			if op != 0 {
				v, how = ^v, xAnd
			}
			t.movAbs(rax, v)
			t.aluTo(how, true, vreg(rd, 0), rax)
			if inst>>30&1 != 0 {
				t.aluTo(how, true, vreg(rd, 8), rax)
			} else {
				t.movImm(true, vreg(rd, 8), 0)
			}
			return true
		}
		if !ok || cmode == 0xf && op != 0 && inst>>30&1 == 0 {
			return false
		}
		t.movAbs(rax, v)
		t.vector(inst, rd)
	case inst&0x9f20fc00 == 0x0e201c00: // and, bic, orr, orn, eor, bsl, bit, bif
		kind := inst>>29&1<<2 | inst>>22&3
		for half := int32(0); half < 16; half += 8 {
			if half != 0 && inst>>30&1 == 0 {
				t.movImm(true, vreg(rd, 8), 0)
				break
			}
			t.mov(true, rax, vreg(rn, half))
			t.mov(true, rcx, vreg(rm, half))
			switch kind {
			case 0:
				t.alu(xAnd, true, rax, xr(rcx))
			case 1:
				t.not(true, xr(rcx))
				t.alu(xAnd, true, rax, xr(rcx))
			case 2:
				t.alu(xOr, true, rax, xr(rcx))
			case 3:
				t.not(true, xr(rcx))
				t.alu(xOr, true, rax, xr(rcx))
			case 4:
				t.alu(xXor, true, rax, xr(rcx))
			default:
				// Bits of n where the selector is set, of the other
				// where it is clear: (n ^ other) & selector ^ other.
				t.mov(true, rdx, vreg(rd, half))
				sel, other := uint8(rdx), uint8(rcx) // bsl: d selects between n and m
				switch kind {
				case 6: // bit: m selects between n and d
					sel, other = rcx, rdx
				case 7: // bif: m selects between d and n
					t.not(true, xr(rcx))
					sel, other = rcx, rdx
				}
				t.alu(xXor, true, rax, xr(other))
				t.alu(xAnd, true, rax, xr(sel))
				t.alu(xXor, true, rax, xr(other))
			}
			t.movTo(true, vreg(rd, half), rax)
		}
	default:
		return t.vfp(inst) || t.simd(inst)
	}
	return true
}

// vector writes rax to both halves of V register rd, or to the low half
// alone, with the high one clear, if the instruction is for 64 bits.
func (t *translator) vector(inst uint32, rd uint8) {
	t.movTo(true, vreg(rd, 0), rax)
	if inst>>30&1 != 0 {
		t.movTo(true, vreg(rd, 8), rax)
	} else {
		t.movImm(true, vreg(rd, 8), 0)
	}
}
