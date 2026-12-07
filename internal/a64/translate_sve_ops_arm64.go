package a64

import "math/bits"

// SVE's operations on vectors, as AdvSIMD. A predicated one computes all
// elements into a scratch register and inserts the active ones with BIT;
// one of floating point first puts 1.0 in the inactive elements of its
// operands, which raises no exception whatever it does with them.

// vmov copies V register n to d.
func (t *translator) vmov(d, n uint32) {
	if d != n {
		t.emit(0x4ea01c00 | n<<16 | n<<5 | d) // orr vd.16b, vn.16b, vn.16b
	}
}

// merge puts the elements of x that are active in pg into Zd.
func (t *translator) merge(d, x, pg, esz uint32) {
	switch {
	case t.allTrue(pg, esz):
		t.vmov(d, x)
	case t.noneTrue(pg, esz):
	default:
		m := t.pmaskR(pg, esz)
		t.emit(0x6ea01c00 | m<<16 | x<<5 | d) // bit vd, vx, vm
	}
}

// predicated runs op, which computes into a register from Zd and others,
// in the elements of Zd that are active in pg.
func (t *translator) predicated(d, pg, esz uint32, op func(to uint32) bool) bool {
	if t.allTrue(pg, esz) {
		return op(d)
	}
	x := t.vtmp()
	if !op(x) {
		return false
	}
	t.merge(d, x, pg, esz)
	return true
}

// fpOK says whether the host computes elements of 8<<esz bits of floating
// point.
func fpOK(esz uint32) bool { return esz >= 2 || esz == 1 && hostHas.fp&IsaFP16 != 0 }

// fmovImm sets each element of 8<<esz bits of v to the floating-point
// immediate imm8 of FMOV.
func (t *translator) fmovImm(v, esz, imm8 uint32) {
	op := [4]uint32{0, 0x4f00fc00, 0x4f00f400, 0x6f00f400}[esz]
	t.emit(op | imm8>>5<<16 | imm8&31<<5 | v)
}

// fpOperand is x with 1.0 in the elements that are not active, where the
// mask m has them: x itself if all are active.
func (t *translator) fpOperand(x, m, esz uint32, all bool) uint32 {
	if all {
		return x
	}
	a := t.vtmp()
	t.fmovImm(a, esz, 0x70)
	t.emit(0x6ea01c00 | m<<16 | x<<5 | a) // bit va, vx, vm
	return a
}

// An fpOp is an AdvSIMD operation of floating point: of singles, which
// with bit 22 is of doubles, and of halves.
type fpOp struct{ s, h uint32 }

func (o fpOp) of(esz uint32) uint32 {
	if esz == 1 {
		return o.h
	}
	return o.s | (esz&1)<<22
}

var (
	fADD    = fpOp{0x4e20d400, 0x4e401400}
	fSUB    = fpOp{0x4ea0d400, 0x4ec01400}
	fMUL    = fpOp{0x6e20dc00, 0x6e401c00}
	fDIV    = fpOp{0x6e20fc00, 0x6e403c00}
	fMAXNM  = fpOp{0x4e20c400, 0x4e400400}
	fMINNM  = fpOp{0x4ea0c400, 0x4ec00400}
	fMAX    = fpOp{0x4e20f400, 0x4e403400}
	fMIN    = fpOp{0x4ea0f400, 0x4ec03400}
	fABD    = fpOp{0x6ea0d400, 0x6ec01400}
	fMULX   = fpOp{0x4e20dc00, 0x4e401c00}
	fMLA    = fpOp{0x4e20cc00, 0x4e400c00}
	fMLS    = fpOp{0x4ea0cc00, 0x4ec00c00}
	fRECPS  = fpOp{0x4e20fc00, 0x4e403c00}
	fRSQRTS = fpOp{0x4ea0fc00, 0x4ec03c00}
	fCMEQ   = fpOp{0x4e20e400, 0x4e402400}
	fCMGE   = fpOp{0x6e20e400, 0x6e402400}
	fCMGT   = fpOp{0x6ea0e400, 0x6ec02400}
	fACGE   = fpOp{0x6e20ec00, 0x6e402c00}
	fACGT   = fpOp{0x6ea0ec00, 0x6ec02c00}
	fADDP   = fpOp{0x6e20d400, 0x6e401400}

	// Of one vector.
	fABS   = fpOp{0x4ea0f800, 0x4ef8f800}
	fNEG   = fpOp{0x6ea0f800, 0x6ef8f800}
	fSQRT  = fpOp{0x6ea1f800, 0x6ef9f800}
	fRINTN = fpOp{0x4e218800, 0x4e798800}
	fRINTP = fpOp{0x4ea18800, 0x4ef98800}
	fRINTM = fpOp{0x4e219800, 0x4e799800}
	fRINTZ = fpOp{0x4ea19800, 0x4ef99800}
	fRINTA = fpOp{0x6e218800, 0x6e798800}
	fRINTX = fpOp{0x6e219800, 0x6e799800}
	fRINTI = fpOp{0x6ea19800, 0x6ef99800}
	fSCVTF = fpOp{0x4e21d800, 0x4e79d800}
	fUCVTF = fpOp{0x6e21d800, 0x6e79d800}
	fCVTZS = fpOp{0x4ea1b800, 0x4ef9b800}
	fCVTZU = fpOp{0x6ea1b800, 0x6ef9b800}
	fCMGT0 = fpOp{0x4ea0c800, 0x4ef8c800}
	fCMGE0 = fpOp{0x6ea0c800, 0x6ef8c800}
	fCMEQ0 = fpOp{0x4ea0d800, 0x4ef8d800}
	fCMLE0 = fpOp{0x6ea0d800, 0x6ef8d800}
	fCMLT0 = fpOp{0x4ea0e800, 0x4ef8e800}
)

// v3 emits an operation of three V registers.
func (t *translator) v3(op, d, n, m uint32) { t.emit(op | m<<16 | n<<5 | d) }

// Integer operations of two vectors by the opcode of zBinary, with the
// size in bits 23:22. A zero is not one that AdvSIMD has.
var zBinaryNEON = [32]uint32{
	0x00: 0x4e208400, 0x01: 0x6e208400, 0x03: 0x6e208400,
	0x08: 0x4e206400, 0x09: 0x6e206400, 0x0a: 0x4e206c00, 0x0b: 0x6e206c00,
	0x0c: 0x4e207400, 0x0d: 0x6e207400, 0x10: 0x4e209c00,
}

// zBinaryLogic are ORR, EOR, AND and BIC, of whole vectors.
var zBinaryLogic = [4]uint32{0x4ea01c00, 0x6e201c00, 0x4e201c00, 0x4e601c00}

// lanes runs op for each element of 8<<esz bits, 32 or 64, of Zd from
// those of the V registers in, which it has in w16, w17 and w26 (or x) as
// it computes w16 (or x16).
func (t *translator) lanes(esz, d uint32, in []uint32, op func(sf uint32)) {
	regs := [3]uint32{rT0, rT1, rT2}
	sf := esz & 1
	for e := uint32(0); e < 16>>esz; e++ {
		imm5 := (e<<1 | 1) << esz
		for k, v := range in {
			t.emit(0x0e003c00 | sf<<30 | imm5<<16 | v<<5 | regs[k]) // umov
		}
		op(sf)
		t.emit(0x4e001c00 | imm5<<16 | rT0<<5 | d) // ins vd.T[e], w16
	}
}

// intOp2 emits Zd = a op b for an opcode of zBinary, or reports false.
func (t *translator) intOp2(opc, esz, d, a, b uint32) bool {
	switch {
	case opc >= 0x18 && opc <= 0x1b:
		t.v3(zBinaryLogic[opc-0x18], d, a, b)
	case (opc == 0x12 || opc == 0x13) && esz < 3: // SMULH, UMULH: the high halves of the long products
		lo, hi := t.vtmp(), t.vtmp()
		long := uint32(0x0e20c000) // smull
		if opc&1 != 0 {
			long = 0x2e20c000 // umull
		}
		t.v3(long|esz<<22, lo, a, b)
		t.v3(long|1<<30|esz<<22, hi, a, b)
		t.v3(0x4e005800|esz<<22, d, lo, hi) // uzp2
	case opc == 0x10 && esz == 3, opc == 0x12 || opc == 0x13, opc >= 0x14 && opc <= 0x17 && esz >= 2:
		// MUL, SMULH and UMULH of doublewords, and the divisions, by
		// the elements' pairs in general registers.
		// Each element is read before it is written.
		x, y := a, b
		if opc == 0x16 || opc == 0x17 {
			x, y = b, a
		}
		op := map[uint32]uint32{0x10: 0x1b007c00, 0x12: 0x9b407c00, 0x13: 0x9bc07c00, 0x14: 0x1ac00c00, 0x15: 0x1ac00800, 0x16: 0x1ac00c00, 0x17: 0x1ac00800}[opc]
		t.lanes(esz, d, []uint32{x, y}, func(sf uint32) {
			t.emit(op | sf<<31 | rT1<<16 | rT0<<5 | rT0) // mul, smulh, umulh, sdiv or udiv x16, x16, x17
		})
	case (opc == 0x0c || opc == 0x0d) && esz == 3: // SABD, UABD: by a compare
		c, e := t.vtmp(), t.vtmp()
		cmp := uint32(0x4ee03400) // cmgt
		if opc&1 != 0 {
			cmp = 0x6ee03400 // cmhi
		}
		t.v3(cmp, c, a, b)
		t.v3(0x6ee08400, e, a, b) // sub
		t.v3(0x6ee08400, d, b, a)
		t.v3(0x6ea01c00, d, e, c) // bit vd, ve, vc
	case opc >= 0x08 && opc <= 0x0b && esz == 3: // the largest and smallest by a compare
		c := t.vtmp()
		x, y := a, b
		if opc >= 0x0a {
			x, y = b, a
		}
		cmp := uint32(0x4ee03400) // cmgt
		if opc&1 != 0 {
			cmp = 0x6ee03400 // cmhi
		}
		t.v3(cmp, c, x, y)
		t.v3(0x6e601c00, c, a, b) // bsl vc, va, vb
		t.vmov(d, c)
	case zBinaryNEON[opc] == 0, esz == 3 && opc >= 0x0c:
		return false
	case opc == 0x03: // SUBR
		t.v3(zBinaryNEON[opc]|esz<<22, d, b, a)
	default:
		t.v3(zBinaryNEON[opc]|esz<<22, d, a, b)
	}
	return true
}

// zBinaryT translates the predicated integer operations of two vectors.
func (t *translator) zBinaryT(i uint32) bool {
	esz, opc := i>>22&3, i>>16&31
	d, m, pg := Rd(i), Rn(i), i>>10&7
	return t.predicated(d, pg, esz, func(to uint32) bool { return t.intOp2(opc, esz, to, d, m) })
}

// zAddSubT translates ADD and SUB of two vectors.
func (t *translator) zAddSubT(i uint32) bool {
	opc := i >> 10 & 7
	if opc > 1 {
		return false
	}
	return t.intOp2(opc, i>>22&3, Rd(i), Rn(i), Rm(i))
}

// zLogicalT translates AND, ORR, EOR and BIC of two vectors.
func (t *translator) zLogicalT(i uint32) bool {
	t.v3([4]uint32{0x4e201c00, 0x4ea01c00, 0x6e201c00, 0x4e601c00}[i>>22&3], Rd(i), Rn(i), Rm(i))
	return true
}

// zUnaryT translates the predicated integer operations of one vector, and
// FABS and FNEG.
func (t *translator) zUnaryT(i uint32) bool {
	esz, opc := i>>22&3, i>>16&31
	eb := uint32(8) << esz
	n, d, pg := Rn(i), Rd(i), i>>10&7
	var op func(to uint32) bool
	two := func(w uint32) func(uint32) bool {
		return func(to uint32) bool { t.emit(w | n<<5 | to); return true }
	}
	switch opc {
	case 0x10, 0x11, 0x12, 0x13, 0x14, 0x15: // SXTB, UXTB, SXTH, UXTH, SXTW, UXTW
		from := uint32(8) << (opc >> 1 & 3)
		if from >= eb {
			return false
		}
		op = func(to uint32) bool {
			if opc&1 != 0 {
				c := t.vtmp()
				t.litDup(c, Ones(from), eb)
				t.v3(0x4e201c00, to, n, c) // and
				return true
			}
			sh := eb - from
			t.emit(0x4f005400 | (eb+sh)<<16 | n<<5 | to)    // shl
			t.emit(0x4f000400 | (2*eb-sh)<<16 | to<<5 | to) // sshr
			return true
		}
	case 0x16, 0x17: // ABS, NEG
		op = two([2]uint32{0x4e20b800, 0x6e20b800}[opc&1] | esz<<22)
	case 0x18, 0x19: // CLS, CLZ
		if esz == 3 {
			return false
		}
		op = two([2]uint32{0x4e204800, 0x6e204800}[opc&1] | esz<<22)
	case 0x1a: // CNT
		op = func(to uint32) bool {
			t.emit(0x4e205800 | n<<5 | to) // cnt .16b
			for k := uint32(0); k < esz; k++ {
				t.emit(0x6e202800 | k<<22 | to<<5 | to) // uaddlp
			}
			return true
		}
	case 0x1b: // CNOT
		op = func(to uint32) bool {
			t.emit(0x4e209800 | esz<<22 | n<<5 | to)     // cmeq #0
			t.emit(0x6f000400 | (eb+1)<<16 | to<<5 | to) // ushr #eb-1
			return true
		}
	case 0x1c, 0x1d: // FABS, FNEG
		if !fpOK(esz) {
			return false
		}
		op = two([2]fpOp{fABS, fNEG}[opc&1].of(esz))
	case 0x1e: // NOT
		op = two(0x6e205800)
	default:
		return false
	}
	return t.predicated(d, pg, esz, op)
}

// zMulAddT translates MLA, MLS, MAD and MSB.
func (t *translator) zMulAddT(i uint32) bool {
	esz := i >> 22 & 3
	sub, mad := i>>13&1 != 0, i>>15&1 != 0
	if esz == 3 {
		// By the elements' triples in general registers.
		pg, o, m, d := i>>10&7, Rn(i), Rm(i), Rd(i)
		acc, x, y := d, o, m
		if mad {
			acc, x, y = o, d, m
		}
		return t.predicated(d, pg, esz, func(to uint32) bool {
			t.lanes(esz, to, []uint32{x, y, acc}, func(uint32) {
				t.emit(0x9b000000 | uint32(bit(sub))<<15 | rT1<<16 | rT2<<10 | rT0<<5 | rT0) // madd or msub x16, x16, x17, x26
			})
			return true
		})
	}
	op := uint32(0x4e209400) | esz<<22 // mla
	if sub {
		op = 0x6e209400 | esz<<22 // mls
	}
	pg, o, m, d := i>>10&7, Rn(i), Rm(i), Rd(i)
	if !mad && t.allTrue(pg, esz) {
		t.v3(op, d, o, m)
		return true
	}
	acc, x, y := d, o, m // MLA: Zda + Zn*Zm
	if mad {
		acc, x, y = o, d, m // MAD: Za + Zdn*Zm, with Za in bits 9:5
	}
	return t.predicated(d, pg, esz, func(to uint32) bool {
		tmp := t.vtmp()
		t.vmov(tmp, acc)
		t.v3(op, tmp, x, y)
		t.vmov(to, tmp)
		return true
	})
}

// shiftImmOp emits ASR, LSR or LSL of the elements of n by an immediate
// that tsz:imm3 give, or reports false.
func (t *translator) shiftImmOp(kind int, tsz, imm3, to, n uint32) bool {
	eb, amount, ok := shiftImm(tsz, imm3, kind == shLSL)
	if !ok {
		return false
	}
	switch kind {
	case shASR:
		t.emit(0x4f000400 | (2*eb-amount)<<16 | n<<5 | to)
	case shLSR:
		t.emit(0x6f000400 | (2*eb-amount)<<16 | n<<5 | to)
	case shLSL:
		t.emit(0x4f005400 | (eb+amount)<<16 | n<<5 | to)
	default:
		return false
	}
	return true
}

// zShiftT translates ASR, LSR and LSL by an immediate, predicated.
func (t *translator) zShiftT(i uint32) bool {
	opc, form := i>>16&7, i>>19&3
	if form != 0 || opc >= 4 || shiftKinds[opc&3] < 0 {
		return false
	}
	tsz := i>>22&3<<2 | i>>8&3
	if tsz == 0 {
		return false
	}
	eb := uint32(8) << (bits.Len32(tsz) - 1)
	d, pg := Rd(i), i>>10&7
	return t.predicated(d, pg, log2(eb/8), func(to uint32) bool {
		return t.shiftImmOp(shiftKinds[opc&3], tsz, i>>5&7, to, d)
	})
}

// zShiftUnpredicatedT translates ASR, LSR and LSL by an immediate.
func (t *translator) zShiftUnpredicatedT(i uint32) bool {
	kind := shiftKinds[i>>10&3]
	if kind < 0 || i>>12&1 == 0 {
		return false
	}
	return t.shiftImmOp(kind, i>>22&3<<2|i>>19&3, i>>16&7, Rd(i), Rn(i))
}

// zMovprfxT translates MOVPRFX of a vector.
func (t *translator) zMovprfxT(i uint32) bool {
	t.vmov(Rd(i), Rn(i))
	return true
}

// zReduceT translates the integer reductions but for those of
// doublewords to the largest and smallest, and MOVPRFX of a predicate.
func (t *translator) zReduceT(i uint32) bool {
	esz, opc := i>>22&3, i>>16&31
	eb := uint32(8) << esz
	pg, n, d := i>>10&7, Rn(i), Rd(i)
	all := t.allTrue(pg, esz)
	if opc == 0x10 || opc == 0x11 { // MOVPRFX, zeroing or merging
		if opc == 0x11 {
			t.merge(d, n, pg, esz)
			return true
		}
		switch {
		case all:
			t.vmov(d, n)
		case t.noneTrue(pg, esz):
			t.emit(0x6f00e400 | d) // movi vd.2d, #0
		default:
			m := t.vtmp()
			t.pmask(m, pg, esz)
			t.v3(0x4e201c00, d, n, m) // and
		}
		return true
	}
	// x is Zn with the identity of the operation in the inactive elements.
	var id uint64
	switch opc {
	case 0x00, 0x01, 0x09, 0x18, 0x19: // SADDV, UADDV, UMAXV, ORV, EORV
	case 0x08: // SMAXV
		id = 1 << (eb - 1)
	case 0x0a: // SMINV
		id = Ones(eb) >> 1
	case 0x0b, 0x1a: // UMINV, ANDV
		id = Ones(eb)
	default:
		return false
	}
	if opc <= 0x0b && opc >= 0x08 && esz == 3 || opc == 0 && esz == 3 {
		return false
	}
	x := n
	if !all {
		x = t.vtmp()
		m := t.vtmp()
		t.pmask(m, pg, esz)
		if id == 0 {
			t.v3(0x4e201c00, x, n, m) // and
		} else {
			t.litDup(x, id, eb)
			t.v3(0x6ea01c00, x, n, m) // bit
		}
	}
	switch opc {
	case 0x00: // SADDV: the sum, sign-extended to 64 bits
		t.emit(0x4e303800 | esz<<22 | x<<5 | d) // saddlv
		for k := esz + 1; k < 3; k++ {
			t.emit(0x0f00a400 | 1<<k<<19 | d<<5 | d) // sshll
		}
	case 0x01: // UADDV
		if esz == 3 {
			t.emit(0x5ef1b800 | x<<5 | d) // addp dd, vx.2d
		} else {
			t.emit(0x6e303800 | esz<<22 | x<<5 | d) // uaddlv
		}
	case 0x08, 0x09, 0x0a, 0x0b:
		t.emit([4]uint32{0x4e30a800, 0x6e30a800, 0x4e31a800, 0x6e31a800}[opc&3] | esz<<22 | x<<5 | d)
	default: // ORV, EORV, ANDV: halves together, then in a general register
		c := t.vtmp()
		logic := [3]uint32{0x4ea01c00, 0x6e201c00, 0x4e201c00}[opc-0x18]
		t.emit(0x6e004000 | x<<16 | x<<5 | c) // ext vc, vx, vx, #8
		t.v3(logic, c, c, x)
		t.emit(0x9e660000 | c<<5 | rT0) // fmov x16, dc
		gpr := [3]uint32{0xaa400000, 0xca400000, 0x8a400000}[opc-0x18]
		for w := uint32(32); w >= eb; w /= 2 {
			t.emit(gpr | rT0<<16 | w<<10 | rT0<<5 | rT0) // op x16, x16, x16, lsr #w
		}
		if eb < 64 {
			t.emit(0xd3400000 | (eb-1)<<10 | rT0<<5 | rT0) // ubfx x16, x16, #0, #eb
		}
		t.emit(0x9e670000 | rT0<<5 | d) // fmov dd, x16
	}
	return true
}

// zIndexT translates INDEX: start plus the element's number times step.
func (t *translator) zIndexT(i uint32) bool {
	esz, d := i>>22&3, Rd(i)
	eb := uint32(8) << esz
	immStart, immStep := i>>10&1 == 0, i>>11&1 == 0
	start, step := Sextend(uint64(i>>5&31), 5), Sextend(uint64(i>>16&31), 5)
	if immStart && immStep {
		var r vec
		for e := range lanes(eb) {
			r.put(e, eb, start+uint64(e)*step)
		}
		t.lit(d, r)
		return true
	}
	// x is the register of start, y that of step: rT0 or a guest's.
	reg := func(imm bool, v uint64, g uint32, scratch uint32) uint32 {
		if imm {
			t.movConst(scratch, v)
			return scratch
		}
		return t.getReg(uint8(g), scratch)
	}
	x := reg(immStart, start, Rn(i), rT0)
	y := reg(immStep, step, Rm(i), rT1)
	if esz == 3 {
		t.emit(0x8b000000 | y<<16 | x<<5 | rT2) // add x26, x, y
		t.emit(0x9e670000 | x<<5 | d)           // fmov dd, x
		t.emit(0x4e181c00 | rT2<<5 | d)         // ins vd.d[1], x26
		return true
	}
	c, s := t.vtmp(), t.vtmp()
	var iota vec
	for e := range lanes(eb) {
		iota.put(e, eb, uint64(e))
	}
	dup := uint32(0x4e000c00) | 1<<esz<<16
	t.emit(dup | y<<5 | s)
	t.lit(c, iota)
	t.v3(0x4e209c00|esz<<22, s, s, c) // mul
	t.emit(dup | x<<5 | d)
	t.v3(0x4e208400|esz<<22, d, d, s) // add
	return true
}

// zBitwiseImmT translates ORR, EOR and AND of a vector and a logical
// immediate, and DUPM.
func (t *translator) zBitwiseImmT(i uint32) bool {
	imm, _, ok := DecodeBitMasks(i>>17&1, i>>5&63, i>>11&63, true, 64)
	if !ok {
		return false
	}
	d := Rd(i)
	if i>>22&3 == 3 {
		t.litDup(d, imm, 64)
		return true
	}
	c := t.vtmp()
	t.litDup(c, imm, 64)
	t.v3([3]uint32{0x4ea01c00, 0x6e201c00, 0x4e201c00}[i>>22&3], d, d, c)
	return true
}

// zCopyImmT translates CPY of an immediate, merging or zeroing, and FCPY.
func (t *translator) zCopyImmT(i uint32) bool {
	esz, eb := i>>22&3, esize(i)
	merge := true
	var imm uint64
	switch i >> 13 & 7 {
	case 6: // FCPY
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
	pg, d := i>>16&15, Rd(i)
	switch {
	case t.allTrue(pg, esz):
		t.litDup(d, imm, eb)
	case merge:
		c := t.vtmp()
		t.litDup(c, imm, eb)
		t.merge(d, c, pg, esz)
	default:
		m := t.vtmp()
		t.pmask(m, pg, esz)
		c := t.vtmp()
		t.litDup(c, imm, eb)
		t.v3(0x4e201c00, d, c, m) // and
	}
	return true
}

// zWideImmT translates ADD, SUB and SUBR of an immediate, SMAX to UMIN
// and MUL of one, and DUP and FDUP.
func (t *translator) zWideImmT(i uint32) bool {
	esz, eb := i>>22&3, esize(i)
	op, sh, imm8 := i>>16&63, i>>13&1, uint64(i>>5&0xff)
	d := Rd(i)
	imm := Sextend(imm8, 8)
	var w uint32
	swap := false
	switch {
	case op == 0x20 || op == 0x21 || op == 0x23: // ADD, SUB, SUBR
		if esz == 0 && sh != 0 {
			return false
		}
		imm = imm8 << (8 * sh)
		w = [4]uint32{0x4e208400, 0x6e208400, 0, 0x6e208400}[op&3]
		swap = op == 0x23
	case op&0x3c == 0x28 && sh == 0 && esz != 3: // SMAX, UMAX, SMIN, UMIN
		w = [4]uint32{0x4e206400, 0x6e206400, 0x4e206c00, 0x6e206c00}[op&3]
		if op&1 != 0 {
			imm = imm8
		}
	case op == 0x30 && sh == 0 && esz != 3: // MUL
		w = 0x4e209c00
	case op == 0x38 && (esz != 0 || sh == 0): // DUP
		t.litDup(d, imm<<(8*sh), eb)
		return true
	case op == 0x39 && sh == 0 && esz != 0: // FDUP
		t.litDup(d, ExpandFP(uint32(imm8), format(int(eb/8))), eb)
		return true
	default:
		return false
	}
	c := t.vtmp()
	t.litDup(c, imm, eb)
	if swap {
		t.v3(w|esz<<22, d, c, d)
	} else {
		t.v3(w|esz<<22, d, d, c)
	}
	return true
}

// Permutes.

// zExtractT translates EXT.
func (t *translator) zExtractT(i uint32) bool {
	if pos := i>>16&31<<3 | i>>10&7; pos < 16 {
		t.emit(0x6e000000 | Rn(i)<<16 | pos<<11 | Rd(i)<<5 | Rd(i))
	}
	return true
}

// zInterleaveT translates ZIP1, ZIP2, UZP1, UZP2, TRN1 and TRN2.
func (t *translator) zInterleaveT(i uint32) bool {
	opc := i >> 10 & 7
	if opc > 5 {
		return false
	}
	w := [6]uint32{0x4e003800, 0x4e007800, 0x4e001800, 0x4e005800, 0x4e002800, 0x4e006800}[opc]
	t.v3(w|i>>22&3<<22, Rd(i), Rn(i), Rm(i))
	return true
}

// zPermuteT translates DUP of an element and of a general register, INSR,
// REV, TBL of bytes and the unpacks.
func (t *translator) zPermuteT(i uint32) bool {
	esz := i >> 22 & 3
	eb := uint32(8) << esz
	n, d := Rn(i), Rd(i)
	switch i >> 10 & 7 {
	case 0: // DUP (indexed)
		tsz := i >> 16 & 31
		if tsz == 0 {
			return false
		}
		k := uint32(bits.TrailingZeros32(tsz))
		index := (i>>22&3<<5 | tsz) >> (k + 1)
		switch {
		case (index+1)<<k > 16:
			t.emit(0x6f00e400 | d) // movi vd.2d, #0
		case k == 4:
			t.vmov(d, n)
		default:
			t.emit(0x4e000400 | (index<<(k+1)|1<<k)<<16 | n<<5 | d)
		}
	case 4: // TBL
		if esz != 0 {
			return false
		}
		t.v3(0x4e000000, d, n, Rm(i))
	case 6:
		switch op := i >> 16 & 31; {
		case op == 0: // DUP (scalar)
			r := uint32(rSP)
			if n != 31 {
				r = t.getReg(uint8(n), rT0)
			}
			t.emit(0x4e000c00 | 1<<esz<<16 | r<<5 | d)
		case op == 4, op == 20: // INSR
			x := t.vtmp()
			if op == 20 {
				t.emit(0x4e000400 | 1<<esz<<16 | n<<5 | x) // dup vx.T, vn.T[0]
			} else {
				t.emit(0x4e000c00 | 1<<esz<<16 | t.getReg(uint8(n), rT0)<<5 | x)
			}
			t.emit(0x6e000000 | d<<16 | (16-eb/8)<<11 | x<<5 | d) // ext vd, vx, vd, #16-eb/8
		case op == 24: // REV
			if esz != 3 {
				t.emit(0x4e200800 | esz<<22 | n<<5 | d) // rev64
				n = d
			}
			t.emit(0x6e004000 | n<<16 | n<<5 | d) // ext vd, vn, vn, #8
		case op&28 == 16 && esz != 0: // SUNPKLO, SUNPKHI, UUNPKLO, UUNPKHI
			w := uint32(0x0f00a400) // sshll
			if op&2 != 0 {
				w = 0x2f00a400 // ushll
			}
			t.emit(w | (op&1)<<30 | 1<<(esz-1)<<19 | n<<5 | d)
		default:
			return false
		}
	default:
		return false
	}
	return true
}

// lastIndex leaves in w16 the offset in bytes of the last active element
// of 8<<esz bits of pg, or with after the one after it, as LASTB and LASTA
// choose: the last element if none is active, or for after the first.
func (t *translator) lastIndex(pg, esz uint32, after bool) {
	t.ldP(rT0, pg)
	if esz != 0 {
		t.andImm32(rT0, rT0, uint32(predMask(8<<esz))*0x10001)
	}
	t.emit(0x5ac01000 | rT0<<5 | rT0)   // clz w16, w16
	t.logic32(0x52000000, rT0, rT0, 31) // eor w16, w16, #31: 63 for none
	if after {
		t.emit(0x11000000 | 1<<esz<<10 | rT0<<5 | rT0) // add w16, w16, #eb/8
	}
	t.andImm32(rT0, rT0, 16-1<<esz)
}

// element leaves in the low element of x, with zeros above it, the element
// of 8<<esz bits of Zn at the offset in bytes in w16.
func (t *translator) element(x, n, esz uint32) {
	c := t.vtmp()
	var idx vec
	for k := range idx {
		idx[k] = 0x80
		if k < 1<<esz {
			idx[k] = byte(k)
		}
	}
	t.emit(0x4e010c00 | rT0<<5 | x) // dup vx.16b, w16
	t.lit(c, idx)
	t.v3(0x4e208400, x, x, c) // add .16b
	t.v3(0x4e000000, x, n, x) // tbl vx.16b, {vn.16b}, vx.16b
}

// zPermutePredicatedT translates CLASTA, CLASTB, LASTA, LASTB, CPY of a
// SIMD&FP or general register, REVB, REVH, REVW and RBIT.
func (t *translator) zPermutePredicatedT(i uint32) bool {
	esz := i >> 22 & 3
	eb := uint32(8) << esz
	pg, n, d := i>>10&7, Rn(i), Rd(i)
	switch op := i>>15&62 | i>>13&1; op {
	case 0x04, 0x06, 0x01, 0x03: // LASTA, LASTB to a SIMD&FP or a general register
		x := t.vtmp()
		t.lastIndex(pg, esz, op&2 == 0)
		t.element(x, n, esz)
		if op&1 == 0 {
			t.vmov(d, x)
		} else {
			t.setReg(uint8(d), func(h uint32) { t.emit(0x9e660000 | x<<5 | h) }) // fmov xh, dx
		}
	case 0x10, 0x12, 0x14, 0x16, 0x21, 0x23: // CLASTA, CLASTB
		x := t.vtmp()
		t.ldP(rT0, pg)
		if esz != 0 {
			t.andImm32(rT0, rT0, uint32(predMask(eb))*0x10001)
		}
		none := t.pos()
		t.emit(0x34000000 | rT0) // cbz w16, none
		t.lastIndex(pg, esz, op&2 == 0)
		t.element(x, n, esz)
		switch op {
		case 0x10, 0x12:
			t.emit(0x4e000400 | 1<<esz<<16 | x<<5 | d) // dup vd.T, vx.T[0]
		case 0x14, 0x16:
			t.vmov(d, x)
		default:
			t.setReg(uint8(d), func(h uint32) { t.emit(0x9e660000 | x<<5 | h) })
		}
		done := t.pos()
		t.emit(0x14000000)
		t.bind(none)
		// None is active: the operand stays, but for the bits above its
		// element.
		switch op {
		case 0x14, 0x16:
			t.scalarOnly(d, esz)
		case 0x21, 0x23:
			if eb < 64 {
				t.setReg(uint8(d), func(h uint32) {
					t.emit(0xd3400000 | (eb-1)<<10 | t.getReg(uint8(d), h)<<5 | h) // ubfx xh, xd, #0, #eb
				})
			}
		}
		t.bind(done)
	case 0x00, 0x11: // CPY of a SIMD&FP register, of a general register or SP
		x := t.vtmp()
		if op == 0x00 {
			t.emit(0x4e000400 | 1<<esz<<16 | n<<5 | x) // dup vx.T, vn.T[0]
		} else {
			r := uint32(rSP)
			if n != 31 {
				r = t.getReg(uint8(n), rT0)
			}
			t.emit(0x4e000c00 | 1<<esz<<16 | r<<5 | x) // dup vx.T, r
		}
		t.merge(d, x, pg, esz)
	case 0x08, 0x0a, 0x0c, 0x0e: // REVB, REVH, REVW, RBIT
		unit := uint32(8) << (op >> 1 & 3)
		if op != 0x0e && unit >= eb {
			return false
		}
		return t.predicated(d, pg, esz, func(to uint32) bool {
			src := n
			if op == 0x0e {
				t.emit(0x6e605800 | n<<5 | to) // rbit .16b
				src, unit = to, 8
			}
			if unit < eb {
				// REV16, REV32 or REV64 of units of the size.
				w := [4]uint32{0, 0x4e201800, 0x6e200800, 0x4e200800}[esz] | log2(unit/8)<<22
				t.emit(w | src<<5 | to)
			}
			return true
		})
	default:
		return false
	}
	return true
}

// zSelectT translates SEL of vectors.
func (t *translator) zSelectT(i uint32) bool {
	esz := i >> 22 & 3
	pg, n, m, d := i>>10&15, Rn(i), Rm(i), Rd(i)
	switch {
	case t.allTrue(pg, esz):
		t.vmov(d, n)
	case t.noneTrue(pg, esz):
		t.vmov(d, m)
	default:
		c := t.pmaskR(pg, esz)
		switch {
		case d == n:
			t.v3(0x6ee01c00, d, m, c) // bif vd, vm, vc
		default:
			t.vmov(d, m)
			t.v3(0x6ea01c00, d, n, c) // bit vd, vn, vc
		}
	}
	return true
}

// Compares.

// predResult sets Pd from the mask in v of elements of 8<<esz bits, which
// are those active in pg, and NZCV as PredTest has it if flags.
func (t *translator) predResult(d, v, esz, pg uint32, flags bool) {
	all := t.allTrue(pg, esz)
	if flags && !all {
		t.ldP(rT1, pg)
	}
	t.pfrom(d, v, esz)
	switch {
	case !flags:
	case all:
		t.flagsAll(esz)
	default:
		t.flagsUnder(esz)
	}
}

// zCompareT translates the integer compares of vectors and of a vector and
// an immediate, but for those with doublewords of Zm.
func (t *translator) zCompareT(i uint32) bool {
	esz, eb, ne := i>>22&3, esize(i), i>>4&1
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
	pg, n, d := i>>10&7, Rn(i), i&15
	b := Rm(i)
	x := t.vtmp()
	if !vectors {
		b = t.vtmp()
		t.litDup(b, imm, eb)
	}
	// The condition, as a compare of AdvSIMD and whether its operands
	// swap.
	w, swap := uint32(0), false
	switch cond {
	case zEQ, zNE:
		w = 0x6e208c00
	case zGE, zLE:
		w, swap = 0x4e203c00, cond == zLE
	case zGT, zLT:
		w, swap = 0x4e203400, cond == zLT
	case zHS, zLS:
		w, swap = 0x6e203c00, cond == zLS
	default:
		w, swap = 0x6e203400, cond == zLO
	}
	if swap {
		t.v3(w|esz<<22, x, b, n)
	} else {
		t.v3(w|esz<<22, x, n, b)
	}
	t.governed(x, pg, esz, cond == zNE)
	t.predResult(d, x, esz, pg, true)
	return true
}

// governed clears the elements of the mask x that are not active in pg,
// and with not inverts the active ones first.
func (t *translator) governed(x, pg, esz uint32, not bool) {
	switch {
	case t.allTrue(pg, esz) && not:
		t.emit(0x6e205800 | x<<5 | x) // not
	case t.allTrue(pg, esz):
	default:
		m := t.vtmp()
		t.pmask(m, pg, esz)
		if not {
			t.v3(0x4e601c00, x, m, x) // bic vx, vm, vx
		} else {
			t.v3(0x4e201c00, x, x, m) // and
		}
	}
}

// fpCompare emits the compare of floating point cond of a and b, in which
// b is zero if zero, into x; not says that x has to be inverted after.
func (t *translator) fpCompare(cond int, esz, x, a, b uint32, zero bool) (not bool) {
	if zero {
		w := map[int]fpOp{zGE: fCMGE0, zGT: fCMGT0, zLT: fCMLT0, zLE: fCMLE0, zEQ: fCMEQ0, zNE: fCMEQ0}[cond]
		t.emit(w.of(esz) | a<<5 | x)
		return cond == zNE
	}
	switch cond {
	case zGE:
		t.v3(fCMGE.of(esz), x, a, b)
	case zGT:
		t.v3(fCMGT.of(esz), x, a, b)
	case zEQ, zNE:
		t.v3(fCMEQ.of(esz), x, a, b)
		return cond == zNE
	case zACGE:
		t.v3(fACGE.of(esz), x, a, b)
	case zACGT:
		t.v3(fACGT.of(esz), x, a, b)
	default: // UO: neither is equal to itself
		y := t.vtmp()
		t.v3(fCMEQ.of(esz), x, a, a)
		t.v3(fCMEQ.of(esz), y, b, b)
		t.v3(0x4e201c00, x, x, y) // and
		return true
	}
	return false
}

// zFPCompareT translates FCMGE, FCMGT, FCMEQ, FCMNE, FCMUO, FACGE and
// FACGT of vectors.
func (t *translator) zFPCompareT(i uint32) bool {
	cond := [8]int{zGE, zGT, zEQ, zNE, zUO, zACGE, -1, zACGT}[i>>13&4|i>>12&2|i>>4&1]
	return cond >= 0 && t.zFPCompareWithT(i, cond, true)
}

// zFPCompareZeroT translates FCMGE, FCMGT, FCMLT, FCMLE, FCMEQ and FCMNE
// of a vector and zero.
func (t *translator) zFPCompareZeroT(i uint32) bool {
	cond := [8]int{zGE, zGT, zLT, zLE, zEQ, -1, zNE, -1}[i>>15&6|i>>4&1]
	return cond >= 0 && t.zFPCompareWithT(i, cond, false)
}

func (t *translator) zFPCompareWithT(i uint32, cond int, vectors bool) bool {
	esz := i >> 22 & 3
	if !fpOK(esz) {
		return false
	}
	pg, n, m, d := i>>10&7, Rn(i), Rm(i), i&15
	all := t.allTrue(pg, esz)
	var mask uint32
	if !all {
		mask = t.vtmp()
		t.pmask(mask, pg, esz)
	}
	a := t.fpOperand(n, mask, esz, all)
	b := m
	if vectors {
		b = t.fpOperand(m, mask, esz, all)
	}
	x := t.vtmp()
	not := t.fpCompare(cond, esz, x, a, b, !vectors)
	switch {
	case all && not:
		t.emit(0x6e205800 | x<<5 | x) // not
	case all:
	case not:
		t.v3(0x4e601c00, x, mask, x) // bic vx, vmask, vx
	default:
		t.v3(0x4e201c00, x, x, mask) // and
	}
	t.predResult(d, x, esz, pg, false)
	return true
}

// Floating point.

// zFPBinaryOps are the operations of zFPBinary by bits 19:16; FSUBR and
// FDIVR swap their operands.
var zFPBinaryOps = [16]*fpOp{&fADD, &fSUB, &fMUL, &fSUB, &fMAXNM, &fMINNM, &fMAX, &fMIN, &fABD, nil, &fMULX, nil, &fDIV, &fDIV, nil, nil}

// fpPredicated runs the operation op of the operands ops, with 1.0 in
// their inactive elements, into the active elements of Zd.
func (t *translator) fpPredicated(d, pg, esz uint32, ops []uint32, op func(to uint32, ops []uint32)) {
	if t.allTrue(pg, esz) {
		op(d, ops)
		return
	}
	m := t.vtmp()
	t.pmask(m, pg, esz)
	in := make([]uint32, len(ops))
	for k, x := range ops {
		in[k] = t.fpOperand(x, m, esz, false)
	}
	x := t.vtmp()
	op(x, in)
	t.emit(0x6ea01c00 | m<<16 | x<<5 | d) // bit vd, vx, vm
}

// zFPBinaryT translates FADD to FDIV of two vectors, predicated.
func (t *translator) zFPBinaryT(i uint32) bool {
	esz, opc := i>>22&3, i>>16&15
	op := zFPBinaryOps[opc]
	if !fpOK(esz) || op == nil {
		return false
	}
	swap := opc == 3 || opc == 12
	t.fpPredicated(Rd(i), i>>10&7, esz, []uint32{Rd(i), Rn(i)}, func(to uint32, x []uint32) {
		if swap {
			t.v3(op.of(esz), to, x[1], x[0])
		} else {
			t.v3(op.of(esz), to, x[0], x[1])
		}
	})
	return true
}

// zFPBinaryImmT translates FADD, FSUB, FMUL, FSUBR, FMAXNM, FMINNM, FMAX
// and FMIN of a vector and a constant, predicated.
func (t *translator) zFPBinaryImmT(i uint32) bool {
	esz := i >> 22 & 3
	if !fpOK(esz) {
		return false
	}
	opc, one := i>>16&7, i>>5&1 != 0
	c := t.vtmp()
	switch {
	case opc == 2 && one:
		t.fmovImm(c, esz, 0x00) // 2.0
	case opc >= 4 && !one:
		t.emit(0x6f00e400 | c) // 0.0
	case one:
		t.fmovImm(c, esz, 0x70) // 1.0
	default:
		t.fmovImm(c, esz, 0x60) // 0.5
	}
	op := [8]*fpOp{&fADD, &fSUB, &fMUL, &fSUB, &fMAXNM, &fMINNM, &fMAX, &fMIN}[opc]
	t.fpPredicated(Rd(i), i>>10&7, esz, []uint32{Rd(i)}, func(to uint32, x []uint32) {
		if opc == 3 {
			t.v3(op.of(esz), to, c, x[0])
		} else {
			t.v3(op.of(esz), to, x[0], c)
		}
	})
	return true
}

// zFPUnpredicatedT translates FADD, FSUB, FMUL, FRECPS and FRSQRTS of two
// vectors.
func (t *translator) zFPUnpredicatedT(i uint32) bool {
	esz := i >> 22 & 3
	op := [8]*fpOp{&fADD, &fSUB, &fMUL, nil, nil, nil, &fRECPS, &fRSQRTS}[i>>10&7]
	if !fpOK(esz) || op == nil {
		return false
	}
	t.v3(op.of(esz), Rd(i), Rn(i), Rm(i))
	return true
}

// zFPUnaryT translates FRINT*, FSQRT, and SCVTF, UCVTF, FCVTZS and FCVTZU
// between elements of one size, predicated.
func (t *translator) zFPUnaryT(i uint32) bool {
	esz, op := i>>22&3, i>>16&31
	if !fpOK(esz) {
		return false
	}
	var w fpOp
	toFP := false
	switch {
	case op < 8 && op != 5:
		w = [8]fpOp{fRINTN, fRINTP, fRINTM, fRINTZ, fRINTA, {}, fRINTX, fRINTI}[op]
	case op == 13:
		w = fSQRT
	case op >= 16 && op>>1&3 == esz:
		w = [4]fpOp{fSCVTF, fUCVTF, fCVTZS, fCVTZU}[op>>2&2|op&1]
		toFP = op < 24
	default:
		return false
	}
	pg, n, d := i>>10&7, Rn(i), Rd(i)
	if t.allTrue(pg, esz) {
		t.emit(w.of(esz) | n<<5 | d)
		return true
	}
	m := t.vtmp()
	t.pmask(m, pg, esz)
	x := t.vtmp()
	if toFP { // an integer: zero
		t.v3(0x4e201c00, x, n, m)
	} else {
		x = t.fpOperand(n, m, esz, false)
	}
	t.emit(w.of(esz) | x<<5 | x)
	t.emit(0x6ea01c00 | m<<16 | x<<5 | d) // bit vd, vx, vm
	return true
}

// zFPMulAddT translates FMLA, FMLS, FMAD and FMSB.
func (t *translator) zFPMulAddT(i uint32) bool {
	esz, opc := i>>22&3, i>>13&7
	if !fpOK(esz) || opc&2 != 0 {
		return false
	}
	op := fMLA
	if opc&1 != 0 {
		op = fMLS
	}
	pg, o, m, d := i>>10&7, Rn(i), Rm(i), Rd(i)
	a, x, y := d, o, m // the addend and the factors
	if opc&4 != 0 {
		a, x, y = m, d, o
	}
	if opc&4 == 0 && t.allTrue(pg, esz) {
		t.v3(op.of(esz), d, x, y)
		return true
	}
	t.fpPredicated(d, pg, esz, []uint32{a, x, y}, func(to uint32, v []uint32) {
		acc := v[0]
		if acc == a { // the guest's register: a copy of it
			acc = t.vtmp()
			t.vmov(acc, a)
		}
		t.v3(op.of(esz), acc, v[1], v[2])
		t.vmov(to, acc)
	})
	return true
}

// byElement is the AdvSIMD encoding of the element of FMLA, FMLS and FMUL
// by element that SVE's i names: Rm, H, L and M.
func byElement(i uint32) (esz, fields uint32) {
	switch i >> 22 & 3 {
	case 2:
		idx := i >> 19 & 3
		return 2, (i>>16&7)<<16 | idx>>1<<11 | idx&1<<21
	case 3:
		return 3, (i>>16&15)<<16 | (i>>20&1)<<11
	}
	idx := i>>22&1<<2 | i>>19&3
	return 1, (i>>16&7)<<16 | idx>>2<<11 | idx>>1&1<<21 | idx&1<<20
}

// zMulAddIndexedT translates FMLA and FMLS of a vector and an indexed
// element.
func (t *translator) zMulAddIndexedT(i uint32) bool {
	esz, fields := byElement(i)
	if !fpOK(esz) {
		return false
	}
	w := [4]uint32{0, 0x4f001000, 0x4f801000, 0x4fc01000}[esz] | (i>>10&1)<<14
	t.emit(w | fields | Rn(i)<<5 | Rd(i))
	return true
}

// zMulIndexedT translates FMUL of a vector and an indexed element.
func (t *translator) zMulIndexedT(i uint32) bool {
	esz, fields := byElement(i)
	if !fpOK(esz) {
		return false
	}
	t.emit([4]uint32{0, 0x4f009000, 0x4f809000, 0x4fc09000}[esz] | fields | Rn(i)<<5 | Rd(i))
	return true
}

// scalarOnly leaves the low element of 8<<esz bits of v in it, with zeros
// above.
func (t *translator) scalarOnly(v, esz uint32) {
	if esz == 3 {
		t.emit(0x4e083c00 | v<<5 | rT0) // umov x16, vv.d[0]
		t.emit(0x9e670000 | rT0<<5 | v) // fmov dv, x16
		return
	}
	t.emit(0x0e003c00 | 1<<esz<<16 | v<<5 | rT0) // umov w16, vv.T[0]
	t.emit(0x1e270000 | rT0<<5 | v)              // fmov sv, w16
}

// zFPReduceT translates FADDV, FMAXNMV, FMINNMV, FMAXV and FMINV, which
// reduce pairwise, with the identity of the operation in the inactive
// elements.
func (t *translator) zFPReduceT(i uint32) bool {
	esz, opc := i>>22&3, i>>16&7
	if !fpOK(esz) || opc >= 1 && opc <= 3 {
		return false
	}
	eb := uint32(8) << esz
	pg, n, d := i>>10&7, Rn(i), Rd(i)
	f := format(int(eb / 8))
	x := n
	if !t.allTrue(pg, esz) {
		m := t.vtmp()
		t.pmask(m, pg, esz)
		x = t.vtmp()
		switch opc {
		case 0: // +0
			t.v3(0x4e201c00, x, n, m)
		case 6, 7: // -inf, +inf
			t.litDup(x, f.infinity(opc == 6), eb)
			t.v3(0x6ea01c00, x, n, m)
		default: // the default NaN, whose sign is FPCR.AH
			t.emit(0xd53b4400 | rT0)                                                 // mrs x16, fpcr
			t.emit(0xd3400000 | 1<<16 | 1<<10 | rT0<<5 | rT0)                        // ubfx x16, x16, #1, #1
			t.emit(0xd3400000 | (64-(eb-1))%64<<16 | (63-(eb-1))<<10 | rT0<<5 | rT0) // lsl x16, x16, #eb-1
			t.movConst(rT1, f.inf|f.quiet())
			t.emit(0xaa000000 | rT1<<16 | rT0<<5 | rT0)  // orr x16, x16, x17
			t.emit(0x4e000c00 | 1<<esz<<16 | rT0<<5 | x) // dup vx.T, x16
			t.v3(0x6ea01c00, x, n, m)
		}
	}
	if opc == 0 { // FADDV
		y := t.vtmp()
		t.vmov(y, x)
		for k := uint32(16); k > 1<<esz*2; k /= 2 {
			t.v3(fADDP.of(esz), y, y, y)
		}
		t.emit([4]uint32{0, 0x5e30d800, 0x7e30d800, 0x7e70d800}[esz] | y<<5 | d) // faddp (scalar)
		t.scalarOnly(d, esz)
		return true
	}
	if esz == 3 {
		t.emit([8]uint32{4: 0x7e70c800, 5: 0x7ef0c800, 6: 0x7e70f800, 7: 0x7ef0f800}[opc] | x<<5 | d)
	} else {
		w := [8]uint32{4: 0x6e30c800, 5: 0x6eb0c800, 6: 0x6e30f800, 7: 0x6eb0f800}[opc]
		if esz == 1 {
			w &^= 1 << 29 // of halves
		}
		t.emit(w | x<<5 | d)
	}
	t.scalarOnly(d, esz)
	return true
}

// zFPAddOrderedT translates FADDA: the active elements added to Vdn one
// after the other.
func (t *translator) zFPAddOrderedT(i uint32) bool {
	esz := i >> 22 & 3
	if !fpOK(esz) {
		return false
	}
	pg, m, d := i>>10&7, Rn(i), Rd(i)
	all := t.allTrue(pg, esz)
	if !all {
		t.ldP(rT0, pg)
	}
	if m == d {
		c := t.vtmp()
		t.vmov(c, m)
		m = c
	}
	y := t.vtmp()
	typ := [4]uint32{0, 3, 0, 1}[esz]
	for e := uint32(0); e < 16>>esz; e++ {
		skip := -1
		if !all {
			skip = t.pos()
			t.emit(0x36000000 | (e<<esz)<<19 | rT0) // tbz w16, #bit of e
		}
		x := m
		if e != 0 {
			x = y
			t.emit(0x5e000400 | (e<<(esz+1)|1<<esz)<<16 | m<<5 | y) // dup (scalar) y, vm.T[e]
		}
		t.emit(0x1e202800 | typ<<22 | x<<16 | d<<5 | d) // fadd d, d, x
		if skip >= 0 {
			t.bind(skip)
		}
	}
	// FADD of scalars clears the rest of Zd, if there was one, and if the
	// host does not run it with FPCR.NEP, which keeps the rest.
	t.scalarOnly(d, esz)
	return true
}
