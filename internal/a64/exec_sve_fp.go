package a64

// SVE's floating point, on the arithmetic of softfloat.go. Its elements are
// of half, single or double precision; half precision needs no feature
// beyond SVE. Inactive elements raise no exceptions.

// zFormat is the format of the elements that bits 23:22 give; ok is false
// for bytes.
func zFormat(i uint32) (f fpFormat, ok bool) {
	esz := i >> 22 & 3
	return format(1 << esz), esz != 0
}

// zFPOps are the predicated operations of two vectors by bits 19:16:
// FSUBR and FDIVR take their operands the other way round, and -2 is
// FSCALE.
var zFPOps = [16]int{FAdd, FSub, FMul, FSub, FMaxNM, FMinNM, FMax, FMin, FAbd, -2, FMulX, -1, FDiv, FDiv, -1, -1}

// zFPBinary runs FADD to FDIV of two vectors, predicated: Zdn = Zdn op Zm.
func (s *Interpreter) zFPBinary(i uint32) bool {
	opc := i >> 16 & 15
	f, ok := zFormat(i)
	op := zFPOps[opc]
	if !ok || op == -1 {
		return false
	}
	eb := f.bits()
	pg, m, d := s.r.p[i>>10&7], s.r.v[Rn(i)], &s.r.v[Rd(i)]
	e := s.fpEnv()
	for k := range lanes(eb) {
		if !active(pg, k, eb) {
			continue
		}
		x, y := d.get(k, eb), m.get(k, eb)
		switch {
		case op == -2:
			x = e.scale(f, x, signed64(y, eb))
		case opc == 3 || opc == 12: // FSUBR, FDIVR
			x = e.binary(op, f, y, x)
		default:
			x = e.binary(op, f, x, y)
		}
		d.put(k, eb, x)
	}
	s.raiseFP(e)
	return true
}

// zFPBinaryImm runs FADD, FSUB, FMUL, FSUBR, FMAXNM, FMINNM, FMAX and FMIN
// of a vector and one of two constants, predicated.
func (s *Interpreter) zFPBinaryImm(i uint32) bool {
	f, ok := zFormat(i)
	if !ok {
		return false
	}
	opc, one := i>>16&7, i>>5&1 != 0
	eb := f.bits()
	half, unit := uint64(f.bias-1)<<f.frac, uint64(f.bias)<<f.frac
	var imm uint64
	switch {
	case opc == 2 && one: // 2.0
		imm = uint64(f.bias+1) << f.frac
	case opc >= 4 && !one: // 0.0
	case one: // 1.0
		imm = unit
	default: // 0.5
		imm = half
	}
	op := [8]int{FAdd, FSub, FMul, FSub, FMaxNM, FMinNM, FMax, FMin}[opc]
	pg, d := s.r.p[i>>10&7], &s.r.v[Rd(i)]
	e := s.fpEnv()
	for k := range lanes(eb) {
		if !active(pg, k, eb) {
			continue
		}
		x := d.get(k, eb)
		if opc == 3 { // FSUBR
			d.put(k, eb, e.binary(op, f, imm, x))
		} else {
			d.put(k, eb, e.binary(op, f, x, imm))
		}
	}
	s.raiseFP(e)
	return true
}

// zFPUnpredicated runs FADD, FSUB, FMUL, FTSMUL, FRECPS and FRSQRTS of two
// vectors.
func (s *Interpreter) zFPUnpredicated(i uint32) bool {
	f, ok := zFormat(i)
	opc := i >> 10 & 7
	op := [8]int{FAdd, FSub, FMul, -2, -1, -1, FRecps, FRsqrts}[opc]
	if !ok || op == -1 {
		return false
	}
	eb := f.bits()
	n, m := s.r.v[Rn(i)], s.r.v[Rm(i)]
	e := s.fpEnv()
	var r vec
	for k := range lanes(eb) {
		x, y := n.get(k, eb), m.get(k, eb)
		if op == -2 { // FTSMUL: x squared, with the sign of bit 0 of y unless a NaN
			x = e.mul(f, x, x)
			if !f.isNaN(x) {
				x = x&^f.sign | f.sign*(y&1)
			}
		} else {
			x = e.binary(op, f, x, y)
		}
		r.put(k, eb, x)
	}
	s.r.v[Rd(i)] = r
	s.raiseFP(e)
	return true
}

// zFPReduce runs FADDV, FMAXNMV, FMINNMV, FMAXV and FMINV: the active
// elements, and the inactive ones as the identity of the operation,
// reduced pairwise.
func (s *Interpreter) zFPReduce(i uint32) bool {
	f, ok := zFormat(i)
	opc := i >> 16 & 7
	if !ok || opc >= 1 && opc <= 3 {
		return false
	}
	eb := f.bits()
	e := s.fpEnv()
	op, id := FAdd, uint64(0)
	switch opc {
	case 4:
		op, id = FMaxNM, e.defaultNaN(f)
	case 5:
		op, id = FMinNM, e.defaultNaN(f)
	case 6:
		op, id = FMax, f.infinity(true)
	case 7:
		op, id = FMin, f.infinity(false)
	}
	pg, n := s.r.p[i>>10&7], s.r.v[Rn(i)]
	var v [8]uint64
	for k := range lanes(eb) {
		v[k] = id
		if active(pg, k, eb) {
			v[k] = n.get(k, eb)
		}
	}
	r := reduce(v[:lanes(eb)], func(x, y uint64) uint64 { return e.binary(op, f, x, y) })
	s.setScalar(Rd(i), eb, r)
	s.raiseFP(e)
	return true
}

// zFPAddOrdered runs FADDA: Vdn plus the active elements of Zm, one after
// the other.
func (s *Interpreter) zFPAddOrdered(i uint32) bool {
	f, ok := zFormat(i)
	if !ok {
		return false
	}
	eb := f.bits()
	pg, m := s.r.p[i>>10&7], s.r.v[Rn(i)]
	e := s.fpEnv()
	acc := s.r.v[Rd(i)].get(0, eb)
	for k := range lanes(eb) {
		if active(pg, k, eb) {
			acc = e.add(f, acc, m.get(k, eb))
		}
	}
	s.setScalar(Rd(i), eb, acc)
	s.raiseFP(e)
	return true
}

// zFPEstimate runs FRECPE and FRSQRTE of a vector.
func (s *Interpreter) zFPEstimate(i uint32) bool {
	f, ok := zFormat(i)
	if !ok {
		return false
	}
	eb := f.bits()
	n := s.r.v[Rn(i)]
	e := s.fpEnv()
	var r vec
	for k := range lanes(eb) {
		if i>>16&1 == 0 {
			r.put(k, eb, e.recipEstimateFP(f, n.get(k, eb)))
		} else {
			r.put(k, eb, e.rsqrtEstimateFP(f, n.get(k, eb)))
		}
	}
	s.r.v[Rd(i)] = r
	s.raiseFP(e)
	return true
}

// Conditions of the floating-point compares beyond those of the integer
// ones.
const (
	zUO = zLS + 1 + iota
	zACGE
	zACGT
)

// compareFP says whether condition cond holds of x and y.
func (e *fpEnv) compareFP(cond int, f fpFormat, x, y uint64) bool {
	switch cond {
	case zEQ:
		return e.compareMask(f, x, y, cmpEQ)
	case zNE:
		return !e.compareMask(f, x, y, cmpEQ)
	case zGE:
		return e.compareMask(f, x, y, cmpGE)
	case zGT:
		return e.compareMask(f, x, y, cmpGT)
	case zLT:
		return e.compareMask(f, y, x, cmpGT)
	case zLE:
		return e.compareMask(f, y, x, cmpGE)
	case zUO:
		return e.unordered(f, x, y)
	case zACGE:
		return e.binary(FAcGE, f, x, y) != 0
	}
	return e.binary(FAcGT, f, x, y) != 0
}

// zFPCompare runs FCMGE, FCMGT, FCMEQ, FCMNE, FCMUO, FACGE and FACGT of
// vectors, by bits 15, 13 and 4.
func (s *Interpreter) zFPCompare(i uint32) bool {
	cond := [8]int{zGE, zGT, zEQ, zNE, zUO, zACGE, -1, zACGT}[i>>13&4|i>>12&2|i>>4&1]
	return cond >= 0 && s.zFPCompareWith(i, cond, true)
}

// zFPCompareZero runs FCMGE, FCMGT, FCMLT, FCMLE, FCMEQ and FCMNE of a
// vector and zero, by bits 17:16 and 4.
func (s *Interpreter) zFPCompareZero(i uint32) bool {
	cond := [8]int{zGE, zGT, zLT, zLE, zEQ, -1, zNE, -1}[i>>15&6|i>>4&1]
	return cond >= 0 && s.zFPCompareWith(i, cond, false)
}

// zFPCompareWith sets the active elements of Pd where cond holds of Zn and
// Zm, or of Zn and zero. NZCV stays as it is.
func (s *Interpreter) zFPCompareWith(i uint32, cond int, vectors bool) bool {
	f, ok := zFormat(i)
	if !ok {
		return false
	}
	eb := f.bits()
	pg, n, m := s.r.p[i>>10&7], s.r.v[Rn(i)], s.r.v[Rm(i)]
	e := s.fpEnv()
	var r uint16
	for k := range lanes(eb) {
		if !active(pg, k, eb) {
			continue
		}
		var y uint64
		if vectors {
			y = m.get(k, eb)
		}
		if e.compareFP(cond, f, n.get(k, eb), y) {
			r |= predBit(k, eb)
		}
	}
	s.r.p[i&15] = r
	s.raiseFP(e)
	return true
}

// The coefficients of FTMAD for sine (0 to 7) and cosine (8 to 15) from the
// Arm ARM.
var (
	ftmadHalf   = [16]uint16{0x3c00, 0xb155, 0x2030, 0, 0, 0, 0, 0, 0x3c00, 0xb800, 0x293a, 0, 0, 0, 0, 0}
	ftmadSingle = [16]uint32{
		0x3f800000, 0xbe2aaaab, 0x3c088886, 0xb95008b9, 0x36369d6d, 0, 0, 0,
		0x3f800000, 0xbf000000, 0x3d2aaaa6, 0xbab60705, 0x37cd37cc, 0, 0, 0,
	}
	ftmadDouble = [16]uint64{
		0x3ff0000000000000, 0xbfc5555555555543, 0x3f8111111110f30c, 0xbf2a01a019b92fc6,
		0x3ec71de351f3d22b, 0xbe5ae5e2b60f7b91, 0x3de5d8408868552f, 0,
		0x3ff0000000000000, 0xbfe0000000000000, 0x3fa5555555555536, 0xbf56c16c16c13a0b,
		0x3efa01a019b1e8d8, 0xbe927e4f7282f468, 0x3e21ee96d2641b13, 0xbda8f76380fbb401,
	}
)

// zFPTrigMulAdd runs FTMAD: Zdn times |Zm| plus a coefficient, of the
// cosine where Zm is negative.
func (s *Interpreter) zFPTrigMulAdd(i uint32) bool {
	f, ok := zFormat(i)
	if !ok {
		return false
	}
	eb := f.bits()
	m, d := s.r.v[Rn(i)], &s.r.v[Rd(i)]
	e := s.fpEnv()
	for k := range lanes(eb) {
		y := m.get(k, eb)
		c := int(i >> 16 & 7)
		if y&f.sign != 0 {
			c += 8
		}
		var coeff uint64
		switch eb {
		case 16:
			coeff = uint64(ftmadHalf[c])
		case 32:
			coeff = uint64(ftmadSingle[c])
		default:
			coeff = ftmadDouble[c]
		}
		d.put(k, eb, e.fma(f, coeff, d.get(k, eb), e.abs(f, y)))
	}
	s.raiseFP(e)
	return true
}

// zConversions are the integers and the formats that SCVTF, UCVTF, FCVTZS
// and FCVTZU convert between, by bits 23:22 and 18:17; an integer of zero
// bits is not allocated. The elements are of the wider of the two.
var zConversions = [16]struct {
	ib uint32
	f  fpFormat
}{
	0x5: {16, FpHalf}, 0x6: {32, FpHalf}, 0x7: {64, FpHalf},
	0xa: {32, FpSingle},
	0xc: {32, FpDouble}, 0xe: {64, FpSingle}, 0xf: {64, FpDouble},
}

// zFPUnary runs the floating-point operations of one vector, predicated:
// FRINT*, FRECPX, FSQRT, the conversions between formats (BFCVT among
// them) and between integers and floating point.
func (s *Interpreter) zFPUnary(i uint32) bool {
	esz, eb, op := i>>22&3, esize(i), i>>16&31
	e := s.fpEnv()
	var run func(x uint64) uint64
	switch {
	case op < 8 || op == 12 || op == 13: // FRINT*, FRECPX, FSQRT
		f, ok := zFormat(i)
		if !ok || op == 5 {
			return false
		}
		run = func(x uint64) uint64 {
			switch op {
			case 12:
				return e.recpX(f, x)
			case 13:
				return e.sqrt(f, x)
			case 6: // FRINTX
				return e.roundInt(f, x, e.mode(), true)
			case 7: // FRINTI
				return e.roundInt(f, x, e.mode(), false)
			}
			return e.roundInt(f, x, [5]int{roundNearest, roundPlus, roundMinus, roundZero, roundAway}[op], false)
		}
	case op&28 == 8: // FCVT, BFCVT
		var from, to fpFormat
		switch esz<<2 | op&3 {
		case 0x8:
			from, to = FpSingle, FpHalf
		case 0x9:
			from, to = FpHalf, FpSingle
		case 0xa:
			if !s.has(IsaBF16) {
				return false
			}
			run = func(x uint64) uint64 { return e.bfConvert(x) }
		case 0xc:
			from, to = FpDouble, FpHalf
		case 0xd:
			from, to = FpHalf, FpDouble
		case 0xe:
			from, to = FpDouble, FpSingle
		case 0xf:
			from, to = FpSingle, FpDouble
		default:
			return false
		}
		if run == nil {
			e.fpcr &^= FpcrAHP // FPConvertSVE
			run = func(x uint64) uint64 { return e.convert(from, to, x&Ones(from.bits()), e.mode()) }
		}
	case op >= 16: // SCVTF, UCVTF, FCVTZS, FCVTZU
		c := zConversions[esz<<2|op>>1&3]
		if c.ib == 0 {
			return false
		}
		f, unsigned := c.f, op&1 != 0
		eb = max(c.ib, f.bits())
		if op < 24 {
			run = func(x uint64) uint64 { return e.fromFixed(f, x&Ones(c.ib), 0, unsigned, e.mode(), c.ib) }
		} else {
			run = func(x uint64) uint64 {
				return ext(e.toFixed(f, x&Ones(f.bits()), 0, unsigned, roundZero, c.ib), c.ib, !unsigned)
			}
		}
	default:
		return false
	}
	pg, n, d := s.r.p[i>>10&7], s.r.v[Rn(i)], &s.r.v[Rd(i)]
	for k := range lanes(eb) {
		if active(pg, k, eb) {
			d.put(k, eb, run(n.get(k, eb)))
		}
	}
	s.raiseFP(e)
	return true
}

// zFPMulAdd runs FMLA, FMLS, FNMLA and FNMLS, which write the addend Zda,
// and FMAD, FMSB, FNMAD and FNMSB, which write the multiplicand Zdn: the
// addend is then in bits 20:16, and the other factor in bits 9:5.
func (s *Interpreter) zFPMulAdd(i uint32) bool {
	f, ok := zFormat(i)
	if !ok {
		return false
	}
	opc := i >> 13 & 7
	negX, negA := opc&3 == 1 || opc&3 == 2, opc&2 != 0
	eb := f.bits()
	pg, o, m, d := s.r.p[i>>10&7], s.r.v[Rn(i)], s.r.v[Rm(i)], &s.r.v[Rd(i)]
	e := s.fpEnv()
	for k := range lanes(eb) {
		if !active(pg, k, eb) {
			continue
		}
		a, x, y := d.get(k, eb), o.get(k, eb), m.get(k, eb)
		if opc&4 != 0 {
			a, x, y = y, a, x
		}
		if negX {
			x = e.neg(f, x)
		}
		if negA {
			a = e.neg(f, a)
		}
		d.put(k, eb, e.fma(f, a, x, y))
	}
	s.raiseFP(e)
	return true
}

// zIndexed decodes the element of FMLA, FMLS and FMUL by element: the
// format, Zm and the index of the element in each 128 bits of it.
func zIndexed(i uint32) (f fpFormat, m uint32, index int) {
	switch i >> 22 & 3 {
	case 2:
		return FpSingle, i >> 16 & 7, int(i >> 19 & 3)
	case 3:
		return FpDouble, i >> 16 & 15, int(i >> 20 & 1)
	}
	return FpHalf, i >> 16 & 7, int(i>>22&1<<2 | i>>19&3)
}

// zMulAddIndexed runs FMLA and FMLS of a vector and an indexed element.
func (s *Interpreter) zMulAddIndexed(i uint32) bool {
	f, mreg, index := zIndexed(i)
	eb := f.bits()
	n, d := s.r.v[Rn(i)], &s.r.v[Rd(i)]
	y := s.r.v[mreg].get(index, eb)
	e := s.fpEnv()
	for k := range lanes(eb) {
		x := n.get(k, eb)
		if i>>10&1 != 0 {
			x = e.neg(f, x)
		}
		d.put(k, eb, e.fma(f, d.get(k, eb), x, y))
	}
	s.raiseFP(e)
	return true
}

// zMulIndexed runs FMUL of a vector and an indexed element.
func (s *Interpreter) zMulIndexed(i uint32) bool {
	f, mreg, index := zIndexed(i)
	eb := f.bits()
	n := s.r.v[Rn(i)]
	y := s.r.v[mreg].get(index, eb)
	e := s.fpEnv()
	var r vec
	for k := range lanes(eb) {
		r.put(k, eb, e.mul(f, n.get(k, eb), y))
	}
	s.r.v[Rd(i)] = r
	s.raiseFP(e)
	return true
}

// zComplexMulAdd runs FCMLA of vectors, predicated, and of a vector and an
// indexed pair: each pair of Zda plus the pairs of Zn and Zm multiplied,
// rotated.
func (s *Interpreter) zComplexMulAdd(i uint32) bool {
	f, ok := zFormat(i)
	n, m, d := s.r.v[Rn(i)], s.r.v[Rm(i)], &s.r.v[Rd(i)]
	pg, index, rot := s.r.p[i>>10&7], -1, i>>13&3
	if i>>21&1 != 0 { // by element: of half or single precision
		switch i >> 22 & 3 {
		case 2:
			f, m, index = FpHalf, s.r.v[i>>16&7], int(i>>19&3)
		case 3:
			f, m, index = FpSingle, s.r.v[i>>16&15], int(i>>20&1)
		default:
			return false
		}
		pg, rot = 0xffff, i>>10&3
	} else if !ok {
		return false
	}
	eb := f.bits()
	e := s.fpEnv()
	for p := 0; p < lanes(eb); p += 2 {
		q := p
		if index >= 0 {
			q = 2 * index
		}
		n0, n1, m0, m1 := n.get(p, eb), n.get(p+1, eb), m.get(q, eb), m.get(q+1, eb)
		for k := range 2 {
			if active(pg, p+k, eb) {
				d.put(p+k, eb, e.fcmlaPart(f, rot, uint32(k), d.get(p+k, eb), n0, n1, m0, m1))
			}
		}
	}
	s.raiseFP(e)
	return true
}

// zComplexAdd runs FCADD: each pair of Zdn plus the pair of Zm rotated by
// 90 or 270 degrees, predicated.
func (s *Interpreter) zComplexAdd(i uint32) bool {
	f, ok := zFormat(i)
	if !ok {
		return false
	}
	eb := f.bits()
	pg, m, d := s.r.p[i>>10&7], s.r.v[Rn(i)], &s.r.v[Rd(i)]
	e := s.fpEnv()
	for p := 0; p < lanes(eb); p += 2 {
		m0, m1 := m.get(p, eb), m.get(p+1, eb)
		if i>>16&1 == 0 { // 90 degrees
			m1 = e.neg(f, m1)
		} else {
			m0 = e.neg(f, m0)
		}
		if active(pg, p, eb) {
			d.put(p, eb, e.add(f, d.get(p, eb), m1))
		}
		if active(pg, p+1, eb) {
			d.put(p+1, eb, e.add(f, d.get(p+1, eb), m0))
		}
	}
	s.raiseFP(e)
	return true
}

// zConvertTop runs BFCVTNT: the active words of Zn converted to BFloat16
// in the odd halfwords of Zd.
func (s *Interpreter) zConvertTop(i uint32) bool {
	if !s.has(IsaBF16) {
		return false
	}
	pg, n, d := s.r.p[i>>10&7], s.r.v[Rn(i)], &s.r.v[Rd(i)]
	e := s.fpEnv()
	for k := range 4 {
		if active(pg, k, 32) {
			d.put(2*k+1, 16, e.bfConvert(n.get(k, 32)))
		}
	}
	s.raiseFP(e)
	return true
}

// zBFloat runs BFDOT of vectors and of an indexed pair, BFMLALB and BFMLALT
// of vectors and of an indexed element, and BFMMLA.
func (s *Interpreter) zBFloat(i uint32) bool {
	if !s.has(IsaBF16) {
		return false
	}
	n, m, d := s.r.v[Rn(i)], s.r.v[Rm(i)], &s.r.v[Rd(i)]
	byElement := i>>15&1 == 0
	e := s.fpEnv()
	var r vec
	switch {
	case i&0xffe0fc00 == 0x64608000, i&0xffe0fc00 == 0x64604000: // BFDOT
		for k := range 4 {
			q := k
			if byElement {
				m, q = s.r.v[i>>16&7], int(i>>19&3)
			}
			r.put(k, 32, uint64(e.bfDot(uint32(d.get(k, 32)), uint16(n.get(2*k, 16)), uint16(n.get(2*k+1, 16)),
				uint16(m.get(2*q, 16)), uint16(m.get(2*q+1, 16)))))
		}
	case i&0xffe0f800 == 0x64e08000, i&0xffe0f000 == 0x64e04000: // BFMLALB, BFMLALT
		t := int(i >> 10 & 1)
		for k := range 4 {
			y := m.get(2*k+t, 16)
			if byElement {
				y = s.r.v[i>>16&7].get(int(i>>19&3<<1|i>>11&1), 16)
			}
			r.put(k, 32, e.bfMulAdd(d.get(k, 32), n.get(2*k+t, 16), y))
		}
	case i&0xffe0fc00 == 0x6460e400: // BFMMLA
		for a := range 2 {
			for b := range 2 {
				sum := uint32(d.get(2*a+b, 32))
				for k := range 2 {
					sum = e.bfDot(sum, uint16(n.get(4*a+2*k, 16)), uint16(n.get(4*a+2*k+1, 16)),
						uint16(m.get(4*b+2*k, 16)), uint16(m.get(4*b+2*k+1, 16)))
				}
				r.put(2*a+b, 32, uint64(sum))
			}
		}
	default:
		return false
	}
	*d = r
	s.raiseFP(e)
	return true
}
