package a64

import (
	"encoding/binary"

	"golang.org/x/sys/cpu"
)

// SVE on x86-64, with vectors of 128 bits. A Z register is its V register
// in struct kw_regs, and P0 to P15 and FFR are the 16 bits each after them,
// a bit for each byte of a vector. An instruction loads what it needs into
// XMM0 to XMM7 or general registers and writes its result back, as
// AdvSIMD's do.
//
// A predicate becomes a mask of the bytes of the active elements (pmask):
// its two bytes spread over the vector, and the bit of each element's
// lowest byte picked and compared, so that all bytes of an active element
// are ones. Merging is then PBLENDVB with the mask in XMM0, and zeroing is
// PAND. The other way, PMOVMSKB gives a bit for each byte, of which those
// of each element's lowest byte are kept. NZCV of PredTest come out of
// the bits in general registers (flagsOf), unless the instructions after
// set them before anything could see them (flagsDead).
//
// Floating point is that of AdvSIMD's vectors (translate_vfp_amd64.go):
// only while FPCR is 0, and kept only if each element of the result is
// zero or a normal number away from both ends of its range. The inactive
// elements of the operands are 1.0 while it computes, which raises nothing
// and passes that check.
//
// A contiguous load or store checks the table for all of the bytes that
// the vector has in memory, active or not. The engine makes one that
// reaches into the next page, if the table gets both (sveStraddle); one
// that it cannot is the reference's, which knows what faults (fillSVE). A
// load reads them all and clears the inactive elements; a store writes the
// active ones alone: with AVX-512 as one store of the bytes that a K
// register has, else the whole vector at once if all of them are, or as
// stores of their own size.

var (
	hostPOPCNT = cpu.X86.HasPOPCNT
	hostBMI2   = cpu.X86.HasBMI2                            // PDEP
	hostAVX512 = cpu.X86.HasAVX512BW && cpu.X86.HasAVX512VL // VMOVDQU8 of XMM registers, masked
)

// Constants of SVE in vconst, after AdvSIMD's: 16 bytes each, those that
// go by the size of the elements one for each from bytes to doublewords.
const (
	cShuf = cTotal + 16*iota // the predicate's low byte to the low 8 bytes, its high one to the others
	cBits                    // by size: in each byte, the bit of its element's lowest byte
	_
	_
	_
	cMSB // by size: the sign bit of each element
	_
	_
	_
	cPack // by pmovx's order: the low bytes of each element, together
	_
	_
	_
	_
	_
	cAll
)

// sveConstants fills SVE's part of vconst.
func sveConstants(b []byte) {
	for i := range 16 {
		b[cShuf+i] = byte(i / 8)
		for esz := range 4 {
			w := 1 << esz // bytes of an element
			b[cBits+16*esz+i] = 1 << ((i &^ (w - 1)) % 8)
			if i%w == w-1 {
				b[cMSB+16*esz+i] = 0x80
			}
		}
	}
	for msz := range 3 {
		for esz := msz + 1; esz < 4; esz++ {
			at := cPack + 16*int(pmovx(uint32(msz), uint32(esz))-0x30)
			mw, ew, n := 1<<msz, 1<<esz, 16>>(esz-msz)
			for j := range 16 {
				b[at+j] = 0x80
				if j < n {
					b[at+j] = byte(j/mw*ew + j%mw)
				}
			}
		}
	}
}

// pmovx is the opcode of PMOVZX from elements of 8<<msz bits to ones of
// 8<<esz, in the 0F 38 map; PMOVSX's is 0x10 below it.
func pmovx(msz, esz uint32) byte {
	return [3][4]byte{{0, 0x30, 0x31, 0x32}, {0, 0, 0x33, 0x34}, {0, 0, 0, 0x35}}[msz][esz]
}

// preg is predicate p in struct kw_regs, and ffr FFR.
func preg(p uint32) opnd { return xm(xRegs, RegP+2*int32(p)) }

var ffr = xm(xRegs, RegFFR)

// slotVec is 16 bytes of scratch: slotSpare2 and slotSpare, which only
// arm64's translations use otherwise.
var slotVec = slot(slotSpare2)

// pxm emits an instruction of the 66 0F map, or for op 0x100 and up of the
// 66 0F 38 one, whose operand may be in memory.
func (t *translator) pxm(op uint16, d uint8, s opnd) {
	if op >= 0x100 {
		t.ins(0x66, false, d, s, 0x0f, 0x38, byte(op))
		return
	}
	t.ins(0x66, false, d, s, 0x0f, byte(op))
}

// p3a emits an instruction of the 66 0F 3A map, with its immediate.
func (t *translator) p3a(op byte, d uint8, s opnd, imm byte) {
	t.ins(0x66, false, d, s, 0x0f, 0x3a, op)
	t.raw(imm)
}

// zstore writes XMM register x to Z register n.
func (t *translator) zstore(x, n uint8) { t.sse(0xf3, false, x, vreg(n, 0), 0x7f) }

// blend copies to XMM register d the bytes of s where XMM0 is set.
func (t *translator) blend(d, s uint8) { t.p38(0x10, d, s) } // pblendvb

// pmask makes XMM register x the mask of the active elements of 8<<esz
// bits in the predicate at p: all ones in each of their bytes. It needs
// rcx from constants.
func (t *translator) pmask(x uint8, p opnd, esz uint32) {
	t.ins(0x66, false, x, p, 0x0f, 0xc4) // pinsrw x, p, 0
	t.raw(0)
	t.pxm(0x100, x, xm(rcx, cShuf)) // pshufb
	b := xm(rcx, cBits+16*int32(esz))
	t.pxm(0xdb, x, b) // pand
	t.pxm(0x74, x, b) // pcmpeqb
}

// splat copies the low element of 8<<esz bits of XMM register x to all of
// its elements. It uses XMM7.
func (t *translator) splat(x uint8, esz uint32) {
	switch esz {
	case 0:
		t.p(0xef, 7, 7)
		t.p38(0x00, x, 7) // pshufb with zeros
	case 1:
		t.ins(0xf2, false, x, xr(x), 0x0f, 0x70) // pshuflw
		t.raw(0)
		t.p(0x6c, x, x) // punpcklqdq
	case 2:
		t.ins(0x66, false, x, xr(x), 0x0f, 0x70) // pshufd
		t.raw(0)
	default:
		t.p(0x6c, x, x)
	}
}

// pattern is v, of eb bits, over all 64.
func pattern(v uint64, eb uint32) uint64 {
	v &= Ones(eb)
	for w := eb; w < 64; w *= 2 {
		v |= v << w
	}
	return v
}

// splatConst makes XMM register x the 64 bits of v twice. It uses rax.
func (t *translator) splatConst(x uint8, v uint64) {
	if v == 0 {
		t.p(0xef, x, x)
		return
	}
	t.movAbs(rax, v)
	t.ins(0x66, true, x, xr(rax), 0x0f, 0x6e) // movq
	t.p(0x6c, x, x)
}

// zconst makes Z register d the 64 bits of v twice.
func (t *translator) zconst(d uint8, v uint64) {
	if int64(v) == int64(int32(v)) {
		t.movImm(true, vreg(d, 0), int32(v))
		t.movImm(true, vreg(d, 8), int32(v))
		return
	}
	t.movAbs(rax, v)
	t.movTo(true, vreg(d, 0), rax)
	t.movTo(true, vreg(d, 8), rax)
}

// flagsOf sets NZCV as PredTest does, of the elements in edx among those in
// ecx: N says that the first of ecx's is in edx, Z that none is, and C
// that the last is not. It uses rax and rsi.
func (t *translator) flagsOf() {
	if t.flagsDead() {
		return
	}
	t.movImm(false, xr(rax), 0)
	t.ins(0, false, rsi, xr(rcx), 0x0f, 0xbc) // bsf esi, ecx: none leaves edx clear
	t.ins(0, false, rsi, xr(rdx), 0x0f, 0xa3) // bt edx, esi
	t.alu(xAdc, false, rax, xr(rax))
	t.aluImm(xCmp, false, xr(rdx), 1) // carry if there is none
	t.alu(xAdc, false, rax, xr(rax))
	t.shift(xShl, false, xr(rax), 5)
	t.aluImm(xOr, false, xr(rax), 1)
	t.ins(0, false, rsi, xr(rcx), 0x0f, 0xbd) // bsr esi, ecx
	t.ins(0, false, rsi, xr(rdx), 0x0f, 0xa3)
	t.alu(xAdc, false, rax, xr(rax))
	// N and Z as SF and ZF of LAHF, then the bit that is always set and
	// the host's carry, which is the guest's inverted.
	t.shift(xShl, false, xr(rax), 8)
	t.mov16To(slot(slotFlags), rax)
	t.flags = false
}

// flagsDead says whether the instructions that follow this one in its page
// set NZCV before anything could see it, so that an instruction of SVE
// need not: up to one that sets it and reads nothing of it, there are only
// those of SVE that neither read it nor access memory, and general ones
// of data processing that do neither either. In a loop of SVE that a
// compare predicates and WHILE* ends, the compare's go unseen.
func (t *translator) flagsDead() bool {
	if t.page == nil {
		return false
	}
	at := int(t.pc & 0xfff)
	for k := at + 4; k < len(t.page.was) && k <= at+4*16; k += 4 {
		w := binary.LittleEndian.Uint32(t.page.was[k:])
		switch {
		case w>>24 == 0x24, // CMP<cc> of vectors and of unsigned immediates
			w&0xff204000 == 0x25000000, // of signed immediates
			w&0xff20e000 == 0x25200000, // WHILE*
			w&0xffffc21f == 0x2550c000, // PTEST
			w&0xff60c000 == 0x25404000, // ANDS and the others of predicates
			w&0x3f000000 == 0x31000000, // ADDS, SUBS of an immediate
			w&0x3f000000 == 0x2b000000, // of registers
			w&0x7f800000 == 0x72000000, // ANDS of an immediate
			w&0x7f000000 == 0x6a000000: // of a register, BICS
			return true
		case w&0xffa0fc0f == 0x25a02000: // CTERMEQ, CTERMNE, which read C
			return false
		case w>>25&0xf == 2 && w>>31 == 0, // of SVE but its loads and stores
			w&0x3f000000 == 0x11000000,                 // ADD, SUB of an immediate
			w&0x3f000000 == 0x0b000000,                 // of registers
			w&0x1f800000 == 0x12000000,                 // AND, ORR, EOR of an immediate
			w&0x1f000000 == 0x0a000000,                 // of registers
			w&0x1f800000 == 0x12800000 && w>>29&3 != 1: // MOVN, MOVZ, MOVK
			continue
		}
		return false
	}
	return false
}

// flagsConst sets NZCV to f, as the interpreter keeps them.
func (t *translator) flagsConst(f uint32) {
	ax := uint16(0x0200)
	if f&flagN != 0 {
		ax |= 0x8000
	}
	if f&flagZ != 0 {
		ax |= 0x4000
	}
	if f&flagC == 0 {
		ax |= 0x0100
	}
	if f&flagV != 0 {
		ax |= 1
	}
	t.mov16Imm(slot(slotFlags), ax)
	t.flags = false
}

// predResult writes predicate d from the mask in XMM register x, of
// elements of 8<<esz bits: those that predicate g has active. With flags,
// NZCV is PredTest of it.
func (t *translator) predResult(x uint8, g, d, esz uint32, flags bool) {
	t.ins(0x66, false, rdx, xr(x), 0x0f, 0xd7) // pmovmskb edx, x
	t.movzx16(rcx, preg(g))
	t.aluImm(xAnd, false, xr(rcx), int32(predMask(8<<esz)))
	t.alu(xAnd, false, rdx, xr(rcx))
	t.mov16To(preg(d), rdx)
	if flags {
		t.flagsOf()
	}
}

// sve translates an instruction of SVE.
func (t *translator) sve(inst uint32) bool {
	t.flags = false // bsf, popcnt and the like, which are not alu
	switch inst >> 29 {
	case 0: // 0x04, 0x05
		if inst>>24&1 == 0 {
			return t.sveInt(inst)
		}
		return t.svePermute(inst)
	case 1: // 0x24, 0x25
		if inst>>24&1 == 0 {
			return t.zCompareT(inst)
		}
		return t.svePredicates(inst)
	case 3: // 0x64, 0x65
		if inst>>24&1 == 0 {
			return t.sveFPIndexed(inst)
		}
		return t.sveFP(inst)
	case 4, 5:
		return t.sveLoad(inst)
	case 7:
		return t.sveStore(inst)
	}
	return false
}

// Integer arithmetic: the forms of 0x04 by sveForms.

func (t *translator) sveInt(i uint32) bool {
	esz := i >> 22 & 3
	rd, rn, rm := uint8(i&31), uint8(i>>5&31), uint8(i>>16&31)
	switch {
	case i&0xff20e000 == 0x04000000: // the operations of two vectors, predicated
		t.vload(1, rd)
		t.vload(2, rn)
		t.movaps(3, 1)
		if !t.intOp(i>>16&31, esz, 3, 2) {
			return false
		}
		t.merge(i>>10&7, esz, rd)
		return true
	case i&0xff20e000 == 0x04002000:
		return t.zReduceT(i)
	case i&0xff20e000 == 0x04008000: // shifts by an immediate, predicated
		opc := i >> 16 & 7
		if i>>19&3 != 0 || opc >= 4 {
			return false
		}
		eb, n, ok := shiftImm(i>>22&3<<2|i>>8&3, i>>5&7, opc == 3)
		if !ok {
			return false
		}
		t.vload(1, rd)
		t.movaps(3, 1)
		if !t.shiftBy(opc, eb, 3, n) {
			return false
		}
		t.merge(i>>10&7, uint32(bitsLen(eb)), rd)
		return true
	case i&0xff20e000 == 0x0400a000:
		return t.zUnaryT(i)
	case i&0xff204000 == 0x04004000: // MLA, MLS, MAD, MSB
		mul := [4]uint16{0, 0xd5, 0x140, 0}[esz] // pmullw, pmulld
		if esz == 0 {
			return false
		}
		t.vload(1, rd)
		t.vload(2, rn)
		t.vload(3, rm)
		x, acc := uint8(2), uint8(1)
		if i>>15&1 != 0 { // MAD, MSB: Zdn is multiplied, and Zn added
			x, acc = 1, 2
		}
		t.movaps(4, x)
		if esz == 3 {
			t.mul64(0x10, 4, 3)
		} else {
			t.px(mul, 4, 3)
		}
		t.movaps(5, acc)
		if i>>13&1 != 0 {
			t.px(psub[esz], 5, 4)
		} else {
			t.px(padd[esz], 5, 4)
		}
		t.movaps(3, 5)
		t.merge(i>>10&7, esz, rd)
		return true
	case i&0xff20e000 == 0x04200000: // ADD, SUB and their saturating forms, of two vectors
		op := [8]uint16{padd[esz], psub[esz], 0, 0, 0xec, 0xdc, 0xe8, 0xd8}[i>>10&7]
		if i>>10&7 >= 4 {
			if esz > 1 {
				return false
			}
			op += uint16(esz)
		}
		t.vload(1, rn)
		t.vload(2, rm)
		if !t.px(op, 1, 2) {
			return false
		}
		t.zstore(1, rd)
		return true
	case i&0xff20fc00 == 0x04203000: // AND, ORR, EOR, BIC of two vectors
		if i>>22&3 == 3 {
			t.vload(1, rm)
			t.vload(2, rn)
			t.p(0xdf, 1, 2) // pandn
		} else {
			t.vload(1, rn)
			t.vload(2, rm)
			t.p([3]byte{0xdb, 0xeb, 0xef}[i>>22&3], 1, 2)
		}
		t.zstore(1, rd)
		return true
	case i&0xff20f000 == 0x04204000:
		return t.zIndexT(i)
	case i&0xffa0f800 == 0x04205000: // ADDVL, ADDPL
		unit := int32(16)
		if i>>22&1 != 0 {
			unit = 2
		}
		t.load(true, rax, rm, true)
		t.lea(true, rax, xm(rax, int32(Sextend(uint64(i>>5&63), 6))*unit))
		t.store(rd, true, rax)
		return true
	case i&0xfffff800 == 0x04bf5000: // RDVL
		t.setConst(rd, Sextend(uint64(i>>5&63), 6)*16)
		return true
	case i&0xff20e000 == 0x04208000: // shifts without a predicate
		if i>>12&1 == 0 {
			return false
		}
		opc := i >> 10 & 3 // ASR, LSR, -, LSL, as zShift numbers them
		eb, n, ok := shiftImm(i>>22&3<<2|i>>19&3, i>>16&7, opc == 3)
		if !ok {
			return false
		}
		t.vload(1, rn)
		if !t.shiftBy(opc, eb, 1, n) {
			return false
		}
		t.zstore(1, rd)
		return true
	case i&0xff20f000 == 0x0420a000, i&0xff20fc00 == 0x0420b000, i&0xff3ffc00 == 0x0420b800:
		return false // ADR, FTSSEL, FEXPA
	case i&0xfffffc00 == 0x0420bc00: // MOVPRFX
		t.vload(1, rn)
		t.zstore(1, rd)
		return true
	case i&0xff20c000 == 0x0420c000:
		return t.zCountT(i)
	}
	return false
}

// bitsLen is the size of elements of eb bits as bits 23:22 give it.
func bitsLen(eb uint32) int {
	return [9]int{1: 0, 2: 1, 4: 2, 8: 3}[eb/8]
}

// merge writes to Z register rd the elements of XMM3 that predicate pg
// has active, and keeps the others, whose old value is in XMM1.
func (t *translator) merge(pg, esz uint32, rd uint8) {
	t.constants()
	t.pmask(0, preg(pg), esz)
	t.blend(1, 3)
	t.zstore(1, rd)
}

// intOp computes x op y in XMM register x for the operations of
// zBinaryOps. It uses XMM4 and XMM5, and for doublewords rax, rcx, rdx and
// XMM0 too.
func (t *translator) intOp(opc, esz uint32, x, y uint8) bool {
	switch opc {
	case 0x00:
		return t.px(padd[esz], x, y)
	case 0x01:
		return t.px(psub[esz], x, y)
	case 0x03: // SUBR
		t.movaps(4, y)
		t.px(psub[esz], 4, x)
		t.movaps(x, 4)
		return true
	case 0x08, 0x09, 0x0a, 0x0b:
		if esz == 3 {
			t.maxMin64(opc&1 == 0, opc&2 == 0, x, y)
			return true
		}
		return t.px([4][4]uint16{pmaxs, pmaxu, pmins, pminu}[opc&3][esz], x, y)
	case 0x0c, 0x0d: // SABD, UABD: the larger less the smaller
		hi, lo := pmaxs[esz], pmins[esz]
		if opc == 0x0d {
			hi, lo = pmaxu[esz], pminu[esz]
		}
		if hi == 0 {
			return false
		}
		t.movaps(4, x)
		t.px(hi, 4, y)
		t.px(lo, x, y)
		t.px(psub[esz], 4, x)
		t.movaps(x, 4)
		return true
	case 0x10:
		if esz == 3 {
			t.mul64(opc, x, y)
			return true
		}
		return t.px([4]uint16{0, 0xd5, 0x140, 0}[esz], x, y) // pmullw, pmulld
	case 0x12, 0x13: // SMULH, UMULH
		switch esz {
		case 3:
			t.mul64(opc, x, y)
			return true
		case 1:
			t.p([2]byte{0xe5, 0xe4}[opc&1], x, y) // pmulhw, pmulhuw
			return true
		case 2:
			t.mulHigh(opc == 0x12, x, y)
			return true
		}
		return false
	case 0x18:
		t.p(0xeb, x, y)
		return true
	case 0x19:
		t.p(0xef, x, y)
		return true
	case 0x1a:
		t.p(0xdb, x, y)
		return true
	case 0x1b: // BIC
		t.movaps(4, y)
		t.p(0xdf, 4, x) // pandn
		t.movaps(x, 4)
		return true
	}
	return false
}

// maxMin64 leaves in XMM register x the larger (max) or the smaller of each
// pair of doublewords of x and y, signed or not, which SSE has no
// instruction for: by PCMPGTQ, of them with their sign bits flipped if
// unsigned. It uses rcx, XMM0, XMM4 and XMM5.
func (t *translator) maxMin64(signed, max bool, x, y uint8) {
	t.movaps(4, x)
	t.movaps(5, y)
	if !signed {
		t.constants()
		t.pxm(0xef, 4, xm(rcx, cMSB+48))
		t.pxm(0xef, 5, xm(rcx, cMSB+48))
	}
	t.p38(0x37, 4, 5) // pcmpgtq: where x is the larger
	t.movaps(0, 4)
	if max {
		t.movaps(5, y)
		t.blend(5, x)
		t.movaps(x, 5)
	} else {
		t.blend(x, y)
	}
}

// mulHigh leaves in XMM register x the high halves of the products of the
// words of x and y. It uses XMM4 and XMM5.
func (t *translator) mulHigh(signed bool, x, y uint8) {
	mul := func(d, s uint8) {
		if signed {
			t.p38(0x28, d, s) // pmuldq
		} else {
			t.p(0xf4, d, s) // pmuludq
		}
	}
	t.movaps(4, x)
	t.movaps(5, y)
	mul(x, y) // of words 0 and 2
	t.pshift(0x73, 2, 4, 32)
	t.pshift(0x73, 2, 5, 32)
	mul(4, 5) // of words 1 and 3
	t.pshift(0x73, 2, x, 32)
	t.p3a(0x0e, x, xr(4), 0xcc) // pblendw: words 1 and 3 from the second
}

// shiftGroup is the group of SSE's shifts of elements by bytes: of words,
// of doublewords and of quadwords.
var shiftGroup = [9]byte{2: 0x71, 4: 0x72, 8: 0x73}

// shiftBy shifts the elements of eb bits of XMM register x by n: opc 0
// ASR, 1 LSR, 3 LSL. It uses rax, XMM4 and XMM5.
func (t *translator) shiftBy(opc, eb uint32, x uint8, n uint32) bool {
	ext := [4]uint8{4, 2, 0, 6}[opc]
	n = min(n, eb)
	switch {
	case ext == 0:
		return false
	case eb == 8: // as words, less the bits from the other byte
		if opc == 0 {
			n = min(n, 7)
		}
		t.pshift(0x71, [4]uint8{2, 2, 0, 6}[opc], x, uint8(n))
		keep := uint64(0xff) >> n
		if opc == 3 {
			keep = 0xff << n & 0xff
		}
		t.splatConst(4, pattern(keep, 8))
		t.p(0xdb, x, 4)
		if opc == 0 { // the sign, where it is now, made the high bits
			t.splatConst(5, pattern(0x80>>n, 8))
			t.p(0xef, x, 5)
			t.p(0xf8, x, 5) // psubb
		}
	case eb == 64 && opc == 0: // ASR, as LSR of what is not the sign
		t.p(0xef, 4, 4)
		t.p38(0x37, 4, x) // pcmpgtq: the signs
		t.p(0xef, x, 4)
		t.pshift(0x73, 2, x, uint8(n))
		t.p(0xef, x, 4)
	default:
		t.pshift(shiftGroup[eb/8], ext, x, uint8(n))
	}
	return true
}

// mul64 computes in XMM register x the products of the doublewords of x
// and y (opc 0x10), or their high halves (0x12 SMULH, 0x13 UMULH), one at a
// time in rax, rcx and rdx.
func (t *translator) mul64(opc uint32, x, y uint8) {
	for k := byte(0); k < 2; k++ {
		t.ins(0x66, true, x, xr(rax), 0x0f, 0x3a, 0x16) // pextrq rax, x, k
		t.raw(k)
		t.ins(0x66, true, y, xr(rcx), 0x0f, 0x3a, 0x16)
		t.raw(k)
		if opc == 0x10 {
			t.imul(true, rax, xr(rcx))
		} else {
			t.unary([2]uint8{5, 4}[opc&1], true, xr(rcx)) // imul, mul: rdx:rax
			t.mov(true, rax, xr(rdx))
		}
		t.ins(0x66, true, x, xr(rax), 0x0f, 0x3a, 0x22) // pinsrq x, rax, k
		t.raw(k)
	}
}

// zReduceT translates MOVPRFX of a predicate, UADDV and SADDV.
func (t *translator) zReduceT(i uint32) bool {
	esz, opc := i>>22&3, i>>16&31
	rd, rn := uint8(i&31), uint8(i>>5&31)
	t.vload(2, rn)
	t.constants()
	t.pmask(0, preg(i>>10&7), esz)
	switch {
	case opc == 0x10: // MOVPRFX, zeroing
		t.p(0xdb, 2, 0)
		t.zstore(2, rd)
		return true
	case opc == 0x11: // merging
		t.vload(1, rd)
		t.blend(1, 2)
		t.zstore(1, rd)
		return true
	case opc >= 0x08 && opc <= 0x0b, opc >= 0x18 && opc <= 0x1a:
		return t.zReduceOp(opc, esz, rd)
	case opc > 1 || opc == 0 && esz == 3:
		return false
	}
	// The sum of the active elements, the others zero, in 64 bits: of
	// signed ones less what their sign bits added.
	signed := opc == 0
	t.p(0xdb, 2, 0)
	t.p(0xef, 3, 3)
	var bias int32
	switch esz {
	case 0:
		if signed {
			t.pxm(0xef, 2, xm(rcx, cMSB))
			bias = 16 * 128
		}
		t.p(0xf6, 2, 3) // psadbw
	case 1:
		if signed {
			t.pxm(0xef, 2, xm(rcx, cMSB+16))
			bias = 8 * 32768
		}
		t.movaps(4, 2)
		t.pshift(0x71, 6, 4, 8)
		t.pshift(0x71, 2, 4, 8) // the low bytes
		t.pshift(0x71, 2, 2, 8) // the high ones
		t.p(0xf6, 4, 3)
		t.p(0xf6, 2, 3)
		t.pshift(0x73, 6, 2, 8)
		t.p(0xd4, 2, 4)
	case 2:
		if signed {
			t.p38(0x25, 4, 2) // pmovsxdq of words 0 and 1
			t.ins(0x66, false, 2, xr(2), 0x0f, 0x70)
			t.raw(0xee)
			t.p38(0x25, 2, 2)
		} else {
			t.movaps(4, 2)
			t.p(0x62, 4, 3) // punpckldq
			t.p(0x6a, 2, 3) // punpckhdq
		}
		t.p(0xd4, 2, 4)
	}
	t.ins(0x66, false, 4, xr(2), 0x0f, 0x70)
	t.raw(0xee)
	t.p(0xd4, 2, 4)
	t.ins(0x66, true, 2, xr(rax), 0x0f, 0x7e) // movq rax, xmm2
	if bias != 0 {
		t.aluImm(xSub, true, xr(rax), bias)
	}
	t.setV(rd)
	return true
}

// zReduceOp leaves in V register rd SMAXV, UMAXV, SMINV, UMINV, ORV, EORV
// or ANDV (opc) of the elements of XMM2 that XMM0 has the mask of, the
// others the identity of the operation: halves of the vector put together
// until one element is left. It uses rax, XMM1 and XMM3.
func (t *translator) zReduceOp(opc, esz uint32, rd uint8) bool {
	eb := uint32(8) << esz
	var op uint16
	id := uint64(0)
	switch opc {
	case 0x08: // SMAXV: from the least number
		op, id = pmaxs[esz], 1<<(eb-1)
	case 0x09:
		op = pmaxu[esz]
	case 0x0a:
		op, id = pmins[esz], Ones(eb)>>1
	case 0x0b:
		op, id = pminu[esz], Ones(eb)
	case 0x18:
		op = 0xeb // por
	case 0x19:
		op = 0xef // pxor
	case 0x1a:
		op, id = 0xdb, Ones(eb) // pand
	}
	if op == 0 {
		return false
	}
	t.splatConst(1, pattern(id, eb))
	t.blend(1, 2)
	for w := uint32(8); w >= eb/8; w /= 2 {
		t.movaps(3, 1)
		t.pshift(0x73, 3, 3, uint8(w)) // psrldq
		t.px(op, 1, 3)
	}
	t.ins(0x66, true, 1, xr(rax), 0x0f, 0x7e) // movq rax, xmm1
	switch eb {
	case 8:
		t.movzx8(rax, xr(rax))
	case 16:
		t.movzx16(rax, xr(rax))
	case 32:
		t.mov(false, rax, xr(rax))
	}
	t.setV(rd)
	return true
}

// zUnaryT translates the predicated operations of one vector: ABS, NEG,
// NOT, the extensions, FABS and FNEG.
func (t *translator) zUnaryT(i uint32) bool {
	esz, opc := i>>22&3, i>>16&31
	rd, rn := uint8(i&31), uint8(i>>5&31)
	eb := uint32(8) << esz
	t.vload(1, rd)
	t.vload(2, rn)
	t.constants()
	switch opc {
	case 0x10, 0x11, 0x12, 0x13, 0x14, 0x15: // SXTB, UXTB, SXTH, UXTH, SXTW, UXTW
		from := uint32(8) << (opc >> 1 & 3)
		if from >= eb {
			return false
		}
		t.movaps(3, 2)
		t.pshift(shiftGroup[eb/8], 6, 3, uint8(eb-from))
		t.shiftBy(opc&1, eb, 3, eb-from) // ASR, LSR
	case 0x16: // ABS
		if esz == 3 { // the bits flipped where negative, and one added
			t.p(0xef, 4, 4)
			t.p38(0x37, 4, 2) // pcmpgtq: the signs
			t.movaps(3, 2)
			t.p(0xef, 3, 4)
			t.p(0xfb, 3, 4) // psubq
			break
		}
		t.p38(0x1c+byte(esz), 3, 2) // pabsb, pabsw, pabsd
	case 0x17: // NEG
		t.p(0xef, 3, 3)
		t.px(psub[esz], 3, 2)
	case 0x1e: // NOT
		t.ones(3)
		t.p(0xef, 3, 2)
	case 0x1c, 0x1d: // FABS, FNEG: of the sign alone, which raises nothing
		if esz < 2 {
			return false
		}
		t.fpDefault() // AH keeps the sign of a NaN
		t.movaps(3, 2)
		if opc == 0x1c {
			t.pxm(0xdb, 3, cx(cAbs, esz == 3))
		} else {
			t.pxm(0xef, 3, cx(cSign, esz == 3))
		}
	default:
		return false
	}
	t.pmask(0, preg(i>>10&7), esz)
	t.blend(1, 3)
	t.zstore(1, rd)
	return true
}

// zIndexT translates INDEX.
func (t *translator) zIndexT(i uint32) bool {
	eb, rd := esize(i), uint8(i&31)
	start, step := Sextend(uint64(i>>5&31), 5), Sextend(uint64(i>>16&31), 5)
	if i>>10&3 == 0 {
		var b [16]byte
		for e := range lanes(eb) {
			x := start + uint64(e)*step
			for k := range int(eb / 8) {
				b[e*int(eb/8)+k] = byte(x >> (8 * k))
			}
		}
		lo, hi := binary.LittleEndian.Uint64(b[:]), binary.LittleEndian.Uint64(b[8:])
		t.movAbs(rax, lo)
		t.movTo(true, vreg(rd, 0), rax)
		t.movAbs(rax, hi)
		t.movTo(true, vreg(rd, 8), rax)
		return true
	}
	if i>>10&1 != 0 {
		t.load(true, rax, uint8(i>>5&31), false)
	} else {
		t.movAbs(rax, start)
	}
	if i>>11&1 != 0 {
		t.load(true, rdx, uint8(i>>16&31), false)
	} else {
		t.movAbs(rdx, step)
	}
	bytes := uint8(eb / 8)
	for e := range lanes(eb) {
		if e > 0 {
			t.alu(xAdd, true, rax, xr(rdx))
		}
		t.storeSized(vreg(rd, int32(e)*int32(bytes)), rax, bytes)
	}
	return true
}

// zCountT translates CNTB to CNTD, INCB to DECD of a register, and INCH to
// DECD of a vector.
func (t *translator) zCountT(i uint32) bool {
	eb := esize(i)
	n := predCount(i>>5&31, eb) * uint64(i>>16&15+1)
	d, wide := uint8(i&31), i>>20&1 != 0
	dec, unsigned := i>>11&1 != 0, i>>10&1 != 0
	switch i >> 12 & 15 {
	case 14:
		switch {
		case dec, !wide && unsigned:
			return false
		case !wide: // CNT
			t.setConst(d, n)
		case d == 31:
		case unsigned: // DEC
			t.aluImm(xSub, true, gx(d), int32(n))
		default:
			t.aluImm(xAdd, true, gx(d), int32(n))
		}
		return true
	case 12:
		if eb == 8 || !wide || dec {
			return false
		}
		esz := uint32(bitsLen(eb))
		t.vload(1, d)
		t.splatConst(2, pattern(n, eb))
		if unsigned {
			t.px(psub[esz], 1, 2)
		} else {
			t.px(padd[esz], 1, 2)
		}
		t.zstore(1, d)
		return true
	}
	return false
}
