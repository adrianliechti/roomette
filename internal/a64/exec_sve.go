package a64

import "math/bits"

// SVE, with vectors of 128 bits: its Z registers are the V registers, and
// its predicates P0 to P15 and FFR have a bit for each byte of a vector. An
// element of eb bits is active where the bit of its lowest byte is set; a
// predicate that an instruction writes has the other bits clear.

// An sveForm is an encoding of SVE: the words i with i&mask == value.
type sveForm struct {
	mask, value uint32
	run         func(s *Interpreter, i uint32) bool
}

// sveForms are the encodings by bits 31 to 29 and 24 of the word. The
// first that matches a word runs it; a word that none matches is not
// allocated, or is of SVE2 or of another extension that the interpreter
// does not have.
var sveForms = [16][]sveForm{
	0: { // 0x04: integer arithmetic
		{0xff20e000, 0x04000000, (*Interpreter).zBinary},
		{0xff20e000, 0x04002000, (*Interpreter).zReduce},
		{0xff20e000, 0x04008000, (*Interpreter).zShift},
		{0xff20e000, 0x0400a000, (*Interpreter).zUnary},
		{0xff204000, 0x04004000, (*Interpreter).zMulAdd},
		{0xff20e000, 0x04200000, (*Interpreter).zAddSub},
		{0xff20fc00, 0x04203000, (*Interpreter).zLogical},
		{0xff20f000, 0x04204000, (*Interpreter).zIndex},
		{0xffa0f800, 0x04205000, (*Interpreter).zAddVL},
		{0xfffff800, 0x04bf5000, (*Interpreter).zReadVL},
		{0xff20e000, 0x04208000, (*Interpreter).zShiftUnpredicated},
		{0xff20f000, 0x0420a000, (*Interpreter).zAdr},
		{0xff20fc00, 0x0420b000, (*Interpreter).zTrigSelect},
		{0xff3ffc00, 0x0420b800, (*Interpreter).zExpA},
		{0xfffffc00, 0x0420bc00, (*Interpreter).zMovprfx},
		{0xff20c000, 0x0420c000, (*Interpreter).zCount},
	},
	1: { // 0x05: permutes and immediates
		{0xff3c0000, 0x05000000, (*Interpreter).zBitwiseImm},
		{0xff300000, 0x05100000, (*Interpreter).zCopyImm},
		{0xffe0e000, 0x05200000, (*Interpreter).zExtract},
		{0xff20e000, 0x05202000, (*Interpreter).zPermute},
		{0xff20e000, 0x05204000, (*Interpreter).pPermute},
		{0xff20e000, 0x05206000, (*Interpreter).zInterleave},
		{0xff20c000, 0x05208000, (*Interpreter).zPermutePredicated},
		{0xff20c000, 0x0520c000, (*Interpreter).zSelect},
	},
	2: { // 0x24: integer compares
		{0xff000000, 0x24000000, (*Interpreter).zCompare},
	},
	3: { // 0x25: compares with immediates, predicates and immediates
		{0xff204000, 0x25000000, (*Interpreter).zCompare},
		{0xff30c000, 0x25004000, (*Interpreter).pLogical},
		{0xff30c000, 0x2500c000, (*Interpreter).pBreakPropagate},
		{0xff30c000, 0x25104000, (*Interpreter).pBreak},
		{0xff30c000, 0x2510c000, (*Interpreter).pMisc},
		{0xff20e000, 0x25200000, (*Interpreter).pWhile},
		{0xffa0fc0f, 0x25a02000, (*Interpreter).zCompareTerminate},
		{0xff20c000, 0x25208000, (*Interpreter).pCount},
		{0xff20c000, 0x2520c000, (*Interpreter).zWideImm},
	},
	4: { // 0x44: integer multiply-add
		{0xffa0f800, 0x44800000, (*Interpreter).zDot},
		{0xffa0f800, 0x44a00000, (*Interpreter).zDot},
	},
	6: { // 0x64: floating point by element, complex, and BF16
		{0xff208000, 0x64000000, (*Interpreter).zComplexMulAdd},
		{0xff3ee000, 0x64008000, (*Interpreter).zComplexAdd},
		{0xff20f800, 0x64200000, (*Interpreter).zMulAddIndexed},
		{0xff20f000, 0x64201000, (*Interpreter).zComplexMulAdd},
		{0xff20fc00, 0x64202000, (*Interpreter).zMulIndexed},
		{0xffffe000, 0x648aa000, (*Interpreter).zConvertTop},
		{0xffe0f800, 0x64608000, (*Interpreter).zBFloat},
		{0xffe0f800, 0x64604000, (*Interpreter).zBFloat},
		{0xffe0f800, 0x64e08000, (*Interpreter).zBFloat},
		{0xffe0f000, 0x64e04000, (*Interpreter).zBFloat},
		{0xffe0fc00, 0x6460e400, (*Interpreter).zBFloat},
	},
	7: { // 0x65: floating point
		{0xff20e000, 0x65000000, (*Interpreter).zFPUnpredicated},
		{0xff38e000, 0x65002000, (*Interpreter).zFPReduce},
		{0xff3efc00, 0x650e3000, (*Interpreter).zFPEstimate},
		{0xff3ce000, 0x65102000, (*Interpreter).zFPCompareZero},
		{0xff3fe000, 0x65182000, (*Interpreter).zFPAddOrdered},
		{0xff204000, 0x65004000, (*Interpreter).zFPCompare},
		{0xff30e000, 0x65008000, (*Interpreter).zFPBinary},
		{0xff38fc00, 0x65108000, (*Interpreter).zFPTrigMulAdd},
		{0xff38e3c0, 0x65188000, (*Interpreter).zFPBinaryImm},
		{0xff20e000, 0x6500a000, (*Interpreter).zFPUnary},
		{0xff200000, 0x65200000, (*Interpreter).zFPMulAdd},
	},
	8:  {{0, 0, (*Interpreter).zGather32}}, // 0x84: 32-bit gathers and loads
	9:  {{0, 0, (*Interpreter).zGather32}}, // 0x85
	10: {{0, 0, (*Interpreter).zLoad}},     // 0xa4: contiguous loads
	11: {{0, 0, (*Interpreter).zLoad}},     // 0xa5
	12: {{0, 0, (*Interpreter).zGather64}}, // 0xc4: 64-bit gathers
	13: {{0, 0, (*Interpreter).zGather64}}, // 0xc5
	14: {{0, 0, (*Interpreter).zStore}},    // 0xe4: stores
	15: {{0, 0, (*Interpreter).zStore}},    // 0xe5
}

// sve runs an instruction of SVE.
func (s *Interpreter) sve(i uint32) bool {
	for _, f := range sveForms[i>>28&14|i>>24&1] {
		if i&f.mask == f.value {
			return f.run(s, i)
		}
	}
	return false
}

// esize is the size of elements, in bits, that bits 23:22 of i give.
func esize(i uint32) uint32 { return 8 << (i >> 22 & 3) }

// lanes is the number of elements of eb bits in a vector.
func lanes(eb uint32) int { return int(128 / eb) }

// active says whether element e of eb bits is active in predicate p.
func active(p uint16, e int, eb uint32) bool { return p>>(e*int(eb)/8)&1 != 0 }

// predBit is the bit of element e of eb bits in a predicate.
func predBit(e int, eb uint32) uint16 { return 1 << (e * int(eb) / 8) }

// predMask is the bits of all elements of eb bits in a predicate.
func predMask(eb uint32) uint16 {
	switch eb {
	case 8:
		return 0xffff
	case 16:
		return 0x5555
	case 32:
		return 0x1111
	}
	return 0x0101
}

// predTest is PredTest: NZCV for the predicate result under mask. N is
// the first active element, Z that none is set, C that the last is clear.
func predTest(mask, result uint16, eb uint32) uint32 {
	m := mask & predMask(eb)
	if m == 0 {
		return flagZ | flagC
	}
	var f uint32
	if result&(m&-m) != 0 {
		f |= flagN
	}
	if result&m == 0 {
		f |= flagZ
	}
	if result&(1<<(15-bits.LeadingZeros16(m))) == 0 {
		f |= flagC
	}
	return f
}

// lastActive is LastActiveElement: the last element of eb bits that is
// active in p, or -1.
func lastActive(p uint16, eb uint32) int {
	p &= predMask(eb)
	if p == 0 {
		return -1
	}
	return (15 - bits.LeadingZeros16(p)) * 8 / int(eb)
}

// countActive is the number of elements of eb bits that are active in p.
func countActive(p uint16, eb uint32) uint64 {
	return uint64(bits.OnesCount16(p & predMask(eb)))
}

// predCount is DecodePredCount: the number of elements of eb bits that
// the pattern pat of PTRUE, CNTB and the others selects.
func predCount(pat, eb uint32) uint64 {
	n := uint32(lanes(eb))
	switch {
	case pat == 0: // POW2
		return 1 << (bits.Len32(n) - 1)
	case pat <= 8: // VL1 to VL8
		return uint64(pat) * bit(n >= pat)
	case pat <= 13: // VL16 to VL256
		k := uint32(16) << (pat - 9)
		return uint64(k) * bit(n >= k)
	case pat == 29: // MUL4
		return uint64(n - n%4)
	case pat == 30: // MUL3
		return uint64(n - n%3)
	case pat == 31: // ALL
		return uint64(n)
	}
	return 0
}

// Integer arithmetic.

// An intOp is an operation on two elements of eb bits.
type intOp func(a, b uint64, eb uint32) uint64

func iAdd(a, b uint64, _ uint32) uint64 { return a + b }
func iSub(a, b uint64, _ uint32) uint64 { return a - b }
func iMul(a, b uint64, _ uint32) uint64 { return a * b }
func iOrr(a, b uint64, _ uint32) uint64 { return a | b }
func iEor(a, b uint64, _ uint32) uint64 { return a ^ b }
func iAnd(a, b uint64, _ uint32) uint64 { return a & b }
func iBic(a, b uint64, _ uint32) uint64 { return a &^ b }

// reversed is op of its operands swapped: SUBR, SDIVR and UDIVR.
func reversed(op intOp) intOp { return func(a, b uint64, eb uint32) uint64 { return op(b, a, eb) } }

func iMax(signed bool) intOp {
	return func(a, b uint64, eb uint32) uint64 {
		if less(a, b, eb, signed) {
			return b
		}
		return a
	}
}

func iMin(signed bool) intOp {
	return func(a, b uint64, eb uint32) uint64 {
		if less(b, a, eb, signed) {
			return b
		}
		return a
	}
}

func iAbd(signed bool) intOp {
	return func(a, b uint64, eb uint32) uint64 { return absDiff(a, b, eb, signed) }
}

// iMulHigh is SMULH or UMULH: the high half of the product.
func iMulHigh(signed bool) intOp {
	return func(a, b uint64, eb uint32) uint64 {
		switch {
		case eb < 64 && signed:
			return uint64(signed64(a, eb) * signed64(b, eb) >> eb)
		case eb < 64:
			return a * b >> eb
		}
		hi, _ := bits.Mul64(a, b)
		if signed {
			hi -= b&-(a>>63) + a&-(b>>63)
		}
		return hi
	}
}

// iDiv is SDIV or UDIV, which give zero for a divisor of zero.
func iDiv(signed bool) intOp {
	return func(a, b uint64, eb uint32) uint64 {
		switch {
		case b == 0:
			return 0
		case signed:
			return uint64(signed64(a, eb) / signed64(b, eb))
		}
		return a / b
	}
}

// iQAdd is SQADD, UQADD, SQSUB or UQSUB, which leave FPSR.QC alone.
func iQAdd(signed, sub bool) intOp {
	return func(a, b uint64, eb uint32) uint64 {
		r, _ := qadd(a, b, eb, signed, sub)
		return r
	}
}

// zBinaryOps are the predicated operations of two vectors by bits 20:16.
var zBinaryOps = [32]intOp{
	0x00: iAdd, 0x01: iSub, 0x03: reversed(iSub),
	0x08: iMax(true), 0x09: iMax(false), 0x0a: iMin(true), 0x0b: iMin(false),
	0x0c: iAbd(true), 0x0d: iAbd(false),
	0x10: iMul, 0x12: iMulHigh(true), 0x13: iMulHigh(false),
	0x14: iDiv(true), 0x15: iDiv(false), 0x16: reversed(iDiv(true)), 0x17: reversed(iDiv(false)),
	0x18: iOrr, 0x19: iEor, 0x1a: iAnd, 0x1b: iBic,
}

// zAddSubOps are ADD, SUB and the saturating ones, by bits 12:10 of the
// unpredicated form and bits 18:16 of the immediate one, which has SUBR.
var zAddSubOps = [8]intOp{iAdd, iSub, nil, reversed(iSub), iQAdd(true, false), iQAdd(false, false), iQAdd(true, true), iQAdd(false, true)}

// zBinary runs the integer operations of two vectors, predicated:
// Zdn = Zdn op Zm in the active elements.
func (s *Interpreter) zBinary(i uint32) bool {
	esz, opc := i>>22&3, i>>16&31
	op := zBinaryOps[opc]
	if op == nil || opc&0x1c == 0x14 && esz < 2 { // division of words and doublewords alone
		return false
	}
	eb := esize(i)
	pg, m, d := s.r.p[i>>10&7], s.r.v[Rn(i)], &s.r.v[Rd(i)]
	for e := range lanes(eb) {
		if active(pg, e, eb) {
			d.put(e, eb, op(d.get(e, eb), m.get(e, eb), eb))
		}
	}
	return true
}

// zReduce runs the integer reductions, which leave a scalar in Vd, and
// MOVPRFX of a predicate.
func (s *Interpreter) zReduce(i uint32) bool {
	esz, opc := i>>22&3, i>>16&31
	eb := esize(i)
	pg, n := s.r.p[i>>10&7], s.r.v[Rn(i)]
	if opc == 0x10 || opc == 0x11 { // MOVPRFX, zeroing or merging
		d := &s.r.v[Rd(i)]
		for e := range lanes(eb) {
			switch {
			case active(pg, e, eb):
				d.put(e, eb, n.get(e, eb))
			case opc == 0x10:
				d.put(e, eb, 0)
			}
		}
		return true
	}
	// The inactive elements count as the identity of the operation.
	var acc uint64
	var op intOp
	size := eb
	switch opc {
	case 0x00, 0x01: // SADDV, UADDV
		if opc == 0 && esz == 3 {
			return false
		}
		size = 64
		op = func(a, b uint64, _ uint32) uint64 { return a + ext(b, eb, opc == 0) }
	case 0x08: // SMAXV
		acc, op = 1<<(eb-1), iMax(true)
	case 0x09: // UMAXV
		op = iMax(false)
	case 0x0a: // SMINV
		acc, op = Ones(eb)>>1, iMin(true)
	case 0x0b: // UMINV
		acc, op = Ones(eb), iMin(false)
	case 0x18: // ORV
		op = iOrr
	case 0x19: // EORV
		op = iEor
	case 0x1a: // ANDV
		acc, op = Ones(eb), iAnd
	default:
		return false
	}
	for e := range lanes(eb) {
		if active(pg, e, eb) {
			acc = op(acc, n.get(e, eb), eb)
		}
	}
	s.setScalar(Rd(i), size, acc)
	return true
}

// Kinds of shift.
const (
	shASR = iota
	shLSR
	shLSL
	shASRD
)

// shiftKinds are the shifts of bits 1:0 of their opcodes.
var shiftKinds = [4]int{shASR, shLSR, -1, shLSL}

// shift shifts the element x of eb bits by n, which may exceed eb.
func shift(kind int, x, n uint64, eb uint32) uint64 {
	n = min(n, uint64(eb))
	switch kind {
	case shASR:
		return uint64(signed64(x, eb) >> n)
	case shLSR:
		return x >> n
	case shLSL:
		return x << n
	}
	// ASRD rounds towards zero.
	v := signed64(x, eb)
	if n == 64 {
		return 0
	}
	if v < 0 {
		v += 1<<n - 1
	}
	return uint64(v >> n)
}

// shiftImm decodes tsz:imm3 of a shift by an immediate: the size of the
// elements and the amount, left or right. ok is false for a tsz of zero.
func shiftImm(tsz, imm3 uint32, left bool) (eb, n uint32, ok bool) {
	if tsz == 0 {
		return 0, 0, false
	}
	eb = 8 << (bits.Len32(tsz) - 1)
	n = tsz<<3 | imm3
	if left {
		return eb, n - eb, true
	}
	return eb, 2*eb - n, true
}

// zShift runs ASR, LSR, LSL and ASRD by an immediate, ASR to LSLR by the
// elements of a vector, and ASR, LSR and LSL by its doublewords, all
// predicated.
func (s *Interpreter) zShift(i uint32) bool {
	opc, form := i>>16&7, i>>19&3
	kind, eb := shiftKinds[opc&3], esize(i)
	var n uint32
	switch {
	case form == 0 && opc == 4:
		kind = shASRD
		fallthrough
	case form == 0 && kind >= 0 && opc < 4:
		var ok bool
		if eb, n, ok = shiftImm(i>>22&3<<2|i>>8&3, i>>5&7, kind == shLSL); !ok {
			return false
		}
	case form == 2 && kind >= 0, form == 3 && kind >= 0 && opc < 4 && eb < 64:
	default:
		return false
	}
	pg, m, d := s.r.p[i>>10&7], s.r.v[Rn(i)], &s.r.v[Rd(i)]
	for e := range lanes(eb) {
		if !active(pg, e, eb) {
			continue
		}
		x, amount := d.get(e, eb), uint64(n)
		switch {
		case form == 2 && opc&4 != 0: // ASRR, LSRR, LSLR
			x, amount = m.get(e, eb), x
		case form == 2:
			amount = m.get(e, eb)
		case form == 3:
			amount = m.get(e*int(eb)/64, 64)
		}
		d.put(e, eb, shift(kind, x, amount, eb))
	}
	return true
}

// zUnary runs the integer operations of one vector, predicated, and FABS
// and FNEG.
func (s *Interpreter) zUnary(i uint32) bool {
	esz, opc := i>>22&3, i>>16&31
	eb := esize(i)
	var op func(x uint64) uint64
	switch opc {
	case 0x10, 0x11, 0x12, 0x13, 0x14, 0x15: // SXTB, UXTB, SXTH, UXTH, SXTW, UXTW
		from := uint32(8) << (opc >> 1 & 3)
		if from >= eb {
			return false
		}
		op = func(x uint64) uint64 { return ext(x&Ones(from), from, opc&1 == 0) }
	case 0x16: // ABS
		op = func(x uint64) uint64 {
			if signed64(x, eb) < 0 {
				return -x
			}
			return x
		}
	case 0x17: // NEG
		op = func(x uint64) uint64 { return -x }
	case 0x18: // CLS
		op = func(x uint64) uint64 { return uint64(eb-1) - uint64(bits.Len64((x^x>>1)&Ones(eb-1))) }
	case 0x19: // CLZ
		op = func(x uint64) uint64 { return uint64(eb) - uint64(bits.Len64(x)) }
	case 0x1a: // CNT
		op = func(x uint64) uint64 { return uint64(bits.OnesCount64(x)) }
	case 0x1b: // CNOT
		op = func(x uint64) uint64 { return bit(x == 0) }
	case 0x1c, 0x1d: // FABS, FNEG
		if esz == 0 {
			return false
		}
		f, e := format(int(eb/8)), s.fpEnv()
		op = func(x uint64) uint64 {
			if opc == 0x1c {
				return e.abs(f, x)
			}
			return e.neg(f, x)
		}
	case 0x1e: // NOT
		op = func(x uint64) uint64 { return ^x }
	default:
		return false
	}
	pg, n, d := s.r.p[i>>10&7], s.r.v[Rn(i)], &s.r.v[Rd(i)]
	for e := range lanes(eb) {
		if active(pg, e, eb) {
			d.put(e, eb, op(n.get(e, eb)))
		}
	}
	return true
}

// zMulAdd runs MLA and MLS, which write the addend Zda, and MAD and MSB,
// which write the multiplicand Zdn: the other operand is in bits 9:5.
func (s *Interpreter) zMulAdd(i uint32) bool {
	sub, mad := i>>13&1 != 0, i>>15&1 != 0
	eb := esize(i)
	pg, o, m, d := s.r.p[i>>10&7], s.r.v[Rn(i)], s.r.v[Rm(i)], &s.r.v[Rd(i)]
	for e := range lanes(eb) {
		if !active(pg, e, eb) {
			continue
		}
		acc, x := d.get(e, eb), o.get(e, eb)
		if mad {
			acc, x = x, acc
		}
		p := x * m.get(e, eb)
		if sub {
			p = -p
		}
		d.put(e, eb, acc+p)
	}
	return true
}

// zAddSub runs ADD, SUB, SQADD, UQADD, SQSUB and UQSUB of two vectors.
func (s *Interpreter) zAddSub(i uint32) bool {
	opc := i >> 10 & 7
	op := zAddSubOps[opc]
	if op == nil || opc == 3 {
		return false
	}
	eb := esize(i)
	n, m := s.r.v[Rn(i)], s.r.v[Rm(i)]
	var r vec
	for e := range lanes(eb) {
		r.put(e, eb, op(n.get(e, eb), m.get(e, eb), eb))
	}
	s.r.v[Rd(i)] = r
	return true
}

// zLogical runs AND, ORR, EOR and BIC of two vectors.
func (s *Interpreter) zLogical(i uint32) bool {
	op := [4]intOp{iAnd, iOrr, iEor, iBic}[i>>22&3]
	n, m := s.r.v[Rn(i)], s.r.v[Rm(i)]
	s.r.v[Rd(i)] = vecOf(op(n.lo(), m.lo(), 64), op(n.hi(), m.hi(), 64))
	return true
}

// zIndex runs INDEX: element e is start + e*step, each an immediate or a
// general register.
func (s *Interpreter) zIndex(i uint32) bool {
	eb := esize(i)
	start, step := Sextend(uint64(i>>5&31), 5), Sextend(uint64(i>>16&31), 5)
	if i>>10&1 != 0 {
		start = s.x(Rn(i))
	}
	if i>>11&1 != 0 {
		step = s.x(Rm(i))
	}
	var r vec
	for e := range lanes(eb) {
		r.put(e, eb, start+uint64(e)*step)
	}
	s.r.v[Rd(i)] = r
	return true
}

// zAddVL runs ADDVL and ADDPL: Xd|SP is Xn|SP, from bits 20:16, plus a
// multiple of the bytes of a vector or of a predicate.
func (s *Interpreter) zAddVL(i uint32) bool {
	unit := uint64(16)
	if i>>22&1 != 0 {
		unit = 2
	}
	s.setXSP(Rd(i), s.xsp(Rm(i))+Sextend(uint64(i>>5&63), 6)*unit)
	return true
}

// zReadVL runs RDVL: a multiple of the bytes of a vector.
func (s *Interpreter) zReadVL(i uint32) bool {
	s.setX(Rd(i), Sextend(uint64(i>>5&63), 6)*16)
	return true
}

// zShiftUnpredicated runs ASR, LSR and LSL of a vector by its doublewords
// or by an immediate.
func (s *Interpreter) zShiftUnpredicated(i uint32) bool {
	kind, eb, imm := shiftKinds[i>>10&3], esize(i), i>>12&1 != 0
	var n uint32
	switch {
	case kind < 0:
		return false
	case imm:
		var ok bool
		if eb, n, ok = shiftImm(i>>22&3<<2|i>>19&3, i>>16&7, kind == shLSL); !ok {
			return false
		}
	case eb == 64:
		return false
	}
	z, m := s.r.v[Rn(i)], s.r.v[Rm(i)]
	var r vec
	for e := range lanes(eb) {
		amount := uint64(n)
		if !imm {
			amount = m.get(e*int(eb)/64, 64)
		}
		r.put(e, eb, shift(kind, z.get(e, eb), amount, eb))
	}
	s.r.v[Rd(i)] = r
	return true
}

// zAdr runs ADR: addresses of a vector of bases and one of offsets, which
// are words sign- or zero-extended, doublewords, or words of words.
func (s *Interpreter) zAdr(i uint32) bool {
	sh, kind := i>>10&3, i>>22&3
	n, m := s.r.v[Rn(i)], s.r.v[Rm(i)]
	var r vec
	if kind == 2 {
		for e := range 4 {
			r.put(e, 32, n.get(e, 32)+m.get(e, 32)<<sh)
		}
	} else {
		for e := range 2 {
			off := m.get(e, 64)
			switch kind {
			case 0:
				off = Sextend(off, 32)
			case 1:
				off = uint64(uint32(off))
			}
			r.put(e, 64, n.get(e, 64)+off<<sh)
		}
	}
	s.r.v[Rd(i)] = r
	return true
}

// zTrigSelect runs FTSSEL: Zn's element, or one where bit 0 of Zm's is
// set, negated where its bit 1 is.
func (s *Interpreter) zTrigSelect(i uint32) bool {
	if i>>22&3 == 0 {
		return false
	}
	eb := esize(i)
	f, env := format(int(eb/8)), s.fpEnv()
	n, m := s.r.v[Rn(i)], s.r.v[Rm(i)]
	var r vec
	for e := range lanes(eb) {
		x, sel := n.get(e, eb), m.get(e, eb)
		if sel&1 != 0 {
			x = uint64(f.bias) << f.frac
		}
		if sel&2 != 0 {
			x = env.neg(f, x) // FPNeg: AH keeps the sign of a NaN
		}
		r.put(e, eb, x)
	}
	s.r.v[Rd(i)] = r
	return true
}

// The fractions of 2^(k/32) in half precision and of 2^(k/64) in single
// and double precision, which FEXPA takes from the Arm ARM.
var (
	fexpaHalf = [32]uint16{
		0x0000, 0x0016, 0x002d, 0x0045, 0x005d, 0x0075, 0x008e, 0x00a8,
		0x00c2, 0x00dc, 0x00f8, 0x0114, 0x0130, 0x014d, 0x016b, 0x0189,
		0x01a8, 0x01c8, 0x01e8, 0x0209, 0x022b, 0x024e, 0x0271, 0x0295,
		0x02ba, 0x02e0, 0x0306, 0x032e, 0x0356, 0x037f, 0x03a9, 0x03d4,
	}
	fexpaSingle = [64]uint32{
		0x000000, 0x0164d2, 0x02cd87, 0x043a29, 0x05aac3, 0x071f62, 0x08980f, 0x0a14d5,
		0x0b95c2, 0x0d1adf, 0x0ea43a, 0x1031dc, 0x11c3d3, 0x135a2b, 0x14f4f0, 0x16942d,
		0x1837f0, 0x19e046, 0x1b8d3a, 0x1d3eda, 0x1ef532, 0x20b051, 0x227043, 0x243516,
		0x25fed7, 0x27cd94, 0x29a15b, 0x2b7a3a, 0x2d583f, 0x2f3b79, 0x3123f6, 0x3311c4,
		0x3504f3, 0x36fd92, 0x38fbaf, 0x3aff5b, 0x3d08a4, 0x3f179a, 0x412c4d, 0x4346cd,
		0x45672a, 0x478d75, 0x49b9be, 0x4bec15, 0x4e248c, 0x506334, 0x52a81e, 0x54f35b,
		0x5744fd, 0x599d16, 0x5bfbb8, 0x5e60f5, 0x60ccdf, 0x633f89, 0x65b907, 0x68396a,
		0x6ac0c7, 0x6d4f30, 0x6fe4ba, 0x728177, 0x75257d, 0x77d0df, 0x7a83b3, 0x7d3e0c,
	}
	fexpaDouble = [64]uint64{
		0x0000000000000, 0x02c9a3e778061, 0x059b0d3158574, 0x0874518759bc8,
		0x0b5586cf9890f, 0x0e3ec32d3d1a2, 0x11301d0125b51, 0x1429aaea92de0,
		0x172b83c7d517b, 0x1a35beb6fcb75, 0x1d4873168b9aa, 0x2063b88628cd6,
		0x2387a6e756238, 0x26b4565e27cdd, 0x29e9df51fdee1, 0x2d285a6e4030b,
		0x306fe0a31b715, 0x33c08b26416ff, 0x371a7373aa9cb, 0x3a7db34e59ff7,
		0x3dea64c123422, 0x4160a21f72e2a, 0x44e086061892d, 0x486a2b5c13cd0,
		0x4bfdad5362a27, 0x4f9b2769d2ca7, 0x5342b569d4f82, 0x56f4736b527da,
		0x5ab07dd485429, 0x5e76f15ad2148, 0x6247eb03a5585, 0x6623882552225,
		0x6a09e667f3bcd, 0x6dfb23c651a2f, 0x71f75e8ec5f74, 0x75feb564267c9,
		0x7a11473eb0187, 0x7e2f336cf4e62, 0x82589994cce13, 0x868d99b4492ed,
		0x8ace5422aa0db, 0x8f1ae99157736, 0x93737b0cdc5e5, 0x97d829fde4e50,
		0x9c49182a3f090, 0xa0c667b5de565, 0xa5503b23e255d, 0xa9e6b5579fdbf,
		0xae89f995ad3ad, 0xb33a2b84f15fb, 0xb7f76f2fb5e47, 0xbcc1e904bc1d2,
		0xc199bdd85529c, 0xc67f12e57d14b, 0xcb720dcef9069, 0xd072d4a07897c,
		0xd5818dcfba487, 0xda9e603db3285, 0xdfc97337b9b5f, 0xe502ee78b3ff6,
		0xea4afa2a490da, 0xefa1bee615a27, 0xf50765b6e4540, 0xfa7c1819e90d8,
	}
)

// zExpA runs FEXPA: the low bits of an element index the fraction, and
// the bits above them are the exponent.
func (s *Interpreter) zExpA(i uint32) bool {
	if i>>22&3 == 0 {
		return false
	}
	eb := esize(i)
	n := s.r.v[Rn(i)]
	var r vec
	for e := range lanes(eb) {
		x := n.get(e, eb)
		switch eb {
		case 16:
			r.put(e, eb, uint64(fexpaHalf[x&31])|x>>5&31<<10)
		case 32:
			r.put(e, eb, uint64(fexpaSingle[x&63])|x>>6&0xff<<23)
		default:
			r.put(e, eb, fexpaDouble[x&63]|x>>6&0x7ff<<52)
		}
	}
	s.r.v[Rd(i)] = r
	return true
}

// zMovprfx runs MOVPRFX of a vector, a move that the interpreter need not
// join to the instruction after it.
func (s *Interpreter) zMovprfx(i uint32) bool {
	s.r.v[Rd(i)] = s.r.v[Rn(i)]
	return true
}

// satStep is x of eb bits, signed or not, plus or (dec) minus n,
// saturated.
func satStep(x, n uint64, eb uint32, signed, dec bool) uint64 {
	a := wideOf(x, eb, signed)
	if dec {
		a = a.sub(wideU(n))
	} else {
		a = a.add(wideU(n))
	}
	r, _ := a.sat(eb, signed)
	return r
}

// zCount runs CNTB to CNTD, INCB to DECD of a register, INCH to DECD of
// a vector, and their saturating forms: by the number of elements that a
// pattern selects, times an immediate.
func (s *Interpreter) zCount(i uint32) bool {
	eb := esize(i)
	n := predCount(i>>5&31, eb) * uint64(i>>16&15+1)
	d, wide := Rd(i), i>>20&1 != 0
	dec, unsigned := i>>11&1 != 0, i>>10&1 != 0
	switch i >> 12 & 15 {
	case 14: // CNTB to CNTD, INCB to DECD of a register
		switch {
		case dec:
			return false
		case !wide && unsigned:
			return false
		case !wide:
			s.setX(d, n)
		case unsigned: // DEC
			s.setX(d, s.x(d)-n)
		default:
			s.setX(d, s.x(d)+n)
		}
	case 15: // SQINCB to UQDECD of a register, of 32 or 64 bits
		size := uint32(32) << bit(wide)
		r := satStep(s.x(d)&Ones(size), n, size, !unsigned, dec)
		s.setX(d, ext(r, size, !unsigned))
	case 12: // INCH to DECD of a vector, and their saturating forms
		if eb == 8 || wide && dec {
			return false
		}
		v := &s.r.v[d]
		for e := range lanes(eb) {
			x := v.get(e, eb)
			switch {
			case wide && unsigned:
				x -= n
			case wide:
				x += n
			default:
				x = satStep(x, n, eb, !unsigned, dec)
			}
			v.put(e, eb, x)
		}
	default:
		return false
	}
	return true
}

// zDot runs SDOT and UDOT of vectors, and of a vector and an indexed
// group of Zm: four elements of a quarter of the size, multiplied and added
// to each element of Zda.
func (s *Interpreter) zDot(i uint32) bool {
	eb := uint32(32) << (i >> 22 & 1)
	src, signed := eb/4, i>>10&1 == 0
	n, m, d := s.r.v[Rn(i)], s.r.v[Rm(i)], &s.r.v[Rd(i)]
	index := -1
	if i>>21&1 != 0 {
		if eb == 32 {
			m, index = s.r.v[i>>16&7], int(i>>19&3)
		} else {
			m, index = s.r.v[i>>16&15], int(i>>20&1)
		}
	}
	for e := range lanes(eb) {
		g := e
		if index >= 0 {
			g = index
		}
		acc := d.get(e, eb)
		for k := range 4 {
			acc += ext(n.get(4*e+k, src), src, signed) * ext(m.get(4*g+k, src), src, signed)
		}
		d.put(e, eb, acc)
	}
	return true
}
