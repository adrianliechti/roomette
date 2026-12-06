package a64

// Floating point, scalar and AdvSIMD, on the arithmetic of softfloat.go.

// fpEnv is the floating-point environment that an instruction starts with.
func (s *Interpreter) fpEnv() *fpEnv { return &fpEnv{fpcr: s.r.fpcr} }

// raiseFP adds the exceptions that an instruction raised to FPSR.
func (s *Interpreter) raiseFP(e *fpEnv) { s.r.fpsr |= e.flags }

// noMerge is the merge register of the scalar results whose elements above
// are zero whatever FPCR.NEP is.
const noMerge = -1

// setFP writes the scalar result x of eb bits to Vd. The elements above it
// are zero, or with FPCR.NEP set those of Vmerge.
func (s *Interpreter) setFP(d, eb uint32, x uint64, merge int) {
	var v vec
	if merge != noMerge && s.r.fpcr&FpcrNEP != 0 {
		v = s.r.v[merge]
	}
	v.put(0, eb, x)
	s.r.v[d] = v
}

// ftype is the format that the type field of scalar floating point (bits
// 23:22) names, and whether the guest has it: half precision needs FP16
// but for the conversions between precisions (anyHalf).
func (s *Interpreter) ftype(i uint32, anyHalf bool) (fpFormat, bool) {
	switch i >> 22 & 3 {
	case 0:
		return FpSingle, true
	case 1:
		return FpDouble, true
	case 3:
		return FpHalf, anyHalf || s.has(IsaFP16)
	}
	return fpFormat{}, false
}

// vfmt is the format of the elements of AdvSIMD floating point: half
// precision in the encodings of FP16, else single or double as sz says.
func vfmt(i uint32, half bool) fpFormat {
	switch {
	case half:
		return FpHalf
	case i>>22&1 != 0:
		return FpDouble
	}
	return FpSingle
}

// fpModes are the rounding modes of the rmode field of FCVT*: N, P, M, Z.
var fpModes = [4]int{roundNearest, roundPlus, roundMinus, roundZero}

// halfToSingle widens a NaN of half precision for FPMulAddH.
func halfToSingle(x uint64) uint64 { return convertNaN(FpHalf, FpSingle, x) }

// Scalar floating point.

func (s *Interpreter) scalarFP(i uint32) bool {
	if i>>29&1 != 0 {
		return false
	}
	switch {
	case i>>24&1 != 0:
		return s.fp3(i)
	case i>>21&1 == 0:
		return s.fpFixed(i)
	}
	switch i >> 10 & 3 {
	case 1:
		return s.fpCondCompare(i)
	case 2:
		return s.fp2(i)
	case 3:
		return s.fpSelect(i)
	}
	switch {
	case i>>10&63 == 0:
		return s.fpInteger(i)
	case i>>10&31 == 16:
		return s.fp1(i)
	case i>>10&15 == 8:
		return s.fpCompare(i)
	case i>>10&7 == 4:
		return s.fpImmediate(i)
	}
	return false
}

// fp3 runs FMADD, FMSUB, FNMADD and FNMSUB.
func (s *Interpreter) fp3(i uint32) bool {
	f, ok := s.ftype(i, false)
	if !ok || i>>31 != 0 {
		return false
	}
	eb := f.bits()
	o1, o0 := i>>21&1, i>>15&1
	e := s.fpEnv()
	x, y, a := s.r.v[Rn(i)].get(0, eb), s.r.v[Rm(i)].get(0, eb), s.r.v[Ra(i)].get(0, eb)
	if o0 != o1 {
		x = e.neg(f, x)
	}
	if o1 != 0 {
		a = e.neg(f, a)
	}
	s.setFP(Rd(i), eb, e.fma(f, a, x, y), int(Ra(i)))
	s.raiseFP(e)
	return true
}

// fpFixed runs the conversions between floating and fixed point.
func (s *Interpreter) fpFixed(i uint32) bool {
	sf, scale, op := i>>31, i>>10&63, i>>16&31
	f, ok := s.ftype(i, false)
	if !ok || sf == 0 && scale < 32 {
		return false
	}
	fbits := int(64 - scale)
	e := s.fpEnv()
	switch op {
	case 2, 3: // SCVTF, UCVTF
		s.setFP(Rd(i), f.bits(), e.fromFixed(f, s.reg(Rn(i), sf), fbits, op == 3, e.mode(), Width(sf)), int(Rd(i)))
	case 24, 25: // FCVTZS, FCVTZU
		s.setReg(Rd(i), sf, e.toFixed(f, s.r.v[Rn(i)].get(0, f.bits()), fbits, op == 25, roundZero, Width(sf)))
	default:
		return false
	}
	s.raiseFP(e)
	return true
}

// fpInteger runs the conversions between floating point and integers, FMOV
// to and from a general register, and FJCVTZS.
func (s *Interpreter) fpInteger(i uint32) bool {
	sf, ptype, rmode, op := i>>31, i>>22&3, i>>19&3, i>>16&7
	d, n := Rd(i), Rn(i)
	if op >= 6 {
		switch {
		case rmode == 0 && (ptype == sf || ptype == 3 && s.has(IsaFP16)):
			eb := uint32(16)
			if ptype != 3 {
				eb = 32 << ptype
			}
			if op == 6 {
				s.setX(d, s.r.v[n].get(0, eb))
			} else {
				s.setScalar(d, eb, s.x(n))
			}
		case rmode == 1 && sf == 1 && ptype == 2: // the top half of Vd
			if op == 6 {
				s.setX(d, s.r.v[n].hi())
			} else {
				le.PutUint64(s.r.v[d][8:], s.x(n))
			}
		case rmode == 3 && op == 6 && sf == 0 && ptype == 1 && s.has(isaJSCVT):
			e := s.fpEnv()
			v, z := e.jsConvert(s.r.v[n].lo())
			s.setW(d, uint64(v))
			s.r.flags = uint32(bit(z)) << 30
			s.raiseFP(e)
		default:
			return false
		}
		return true
	}
	f, ok := s.ftype(i, false)
	if !ok {
		return false
	}
	e := s.fpEnv()
	x := s.r.v[n].get(0, f.bits())
	switch {
	case op < 2: // FCVTNS to FCVTZU
		s.setReg(d, sf, e.toFixed(f, x, 0, op == 1, fpModes[rmode], Width(sf)))
	case rmode != 0:
		return false
	case op < 4: // SCVTF, UCVTF
		s.setFP(d, f.bits(), e.fromFixed(f, s.reg(n, sf), 0, op == 3, e.mode(), Width(sf)), int(d))
	default: // FCVTAS, FCVTAU
		s.setReg(d, sf, e.toFixed(f, x, 0, op == 5, roundAway, Width(sf)))
	}
	s.raiseFP(e)
	return true
}

// fp1 runs the instructions of one source: FMOV, FABS, FNEG, FSQRT, FCVT,
// BFCVT and the FRINT ones.
func (s *Interpreter) fp1(i uint32) bool {
	op := i >> 15 & 63
	if i>>31 != 0 {
		return false
	}
	d, n := Rd(i), Rn(i)
	cvt := op >= 4 && op <= 7
	f, ok := s.ftype(i, cvt)
	if !ok {
		return false
	}
	eb := f.bits()
	e := s.fpEnv()
	x := s.r.v[n].get(0, eb)
	var r uint64
	switch {
	case op == 0: // FMOV
		s.setFP(d, eb, x, noMerge)
		return true
	case op == 1:
		r = e.abs(f, x)
	case op == 2:
		r = e.neg(f, x)
	case op == 3:
		r = e.sqrt(f, x)
	case op == 6: // BFCVT
		if i>>22&3 != 1 || !s.has(IsaBF16) {
			return false
		}
		s.setFP(d, 16, e.bfConvert(s.r.v[n].get(0, 32)), int(d))
		s.raiseFP(e)
		return true
	case cvt:
		to := [4]fpFormat{FpSingle, FpDouble, {}, FpHalf}[op-4]
		if to == f {
			return false
		}
		s.setFP(d, to.bits(), e.convert(f, to, x, e.mode()), int(d))
		s.raiseFP(e)
		return true
	case op >= 8 && op <= 15 && op != 13:
		switch op {
		case 14: // FRINTX
			r = e.roundInt(f, x, e.mode(), true)
		case 15: // FRINTI
			r = e.roundInt(f, x, e.mode(), false)
		default: // FRINTN, FRINTP, FRINTM, FRINTZ, FRINTA
			r = e.roundInt(f, x, [5]int{roundNearest, roundPlus, roundMinus, roundZero, roundAway}[op-8], false)
		}
	case op >= 16 && op <= 19: // FRINT32Z, FRINT32X, FRINT64Z, FRINT64X
		if f.half || !s.has(IsaFRINTTS) {
			return false
		}
		mode := roundZero
		if op&1 != 0 {
			mode = e.mode()
		}
		r = e.roundIntN(f, x, mode, 32<<(op>>1&1))
	default:
		return false
	}
	s.setFP(d, eb, r, int(d))
	s.raiseFP(e)
	return true
}

// fpCompare runs FCMP and FCMPE.
func (s *Interpreter) fpCompare(i uint32) bool {
	f, ok := s.ftype(i, false)
	if !ok || i>>31 != 0 || i>>14&3 != 0 || i&7 != 0 {
		return false
	}
	eb := f.bits()
	x, y := s.r.v[Rn(i)].get(0, eb), uint64(0)
	if i&8 == 0 {
		y = s.r.v[Rm(i)].get(0, eb)
	}
	e := s.fpEnv()
	s.r.flags = e.compare(f, x, y, i&16 != 0)
	s.raiseFP(e)
	return true
}

// fpCondCompare runs FCCMP and FCCMPE.
func (s *Interpreter) fpCondCompare(i uint32) bool {
	f, ok := s.ftype(i, false)
	if !ok || i>>31 != 0 {
		return false
	}
	if !s.holds(i >> 12 & 15) {
		s.r.flags = (i & 15) << 28
		return true
	}
	eb := f.bits()
	e := s.fpEnv()
	s.r.flags = e.compare(f, s.r.v[Rn(i)].get(0, eb), s.r.v[Rm(i)].get(0, eb), i&16 != 0)
	s.raiseFP(e)
	return true
}

// fpSelect runs FCSEL.
func (s *Interpreter) fpSelect(i uint32) bool {
	f, ok := s.ftype(i, false)
	if !ok || i>>31 != 0 {
		return false
	}
	src := Rn(i)
	if !s.holds(i >> 12 & 15) {
		src = Rm(i)
	}
	s.setFP(Rd(i), f.bits(), s.r.v[src].get(0, f.bits()), noMerge)
	return true
}

// fpImmediate runs FMOV of a constant.
func (s *Interpreter) fpImmediate(i uint32) bool {
	f, ok := s.ftype(i, false)
	if !ok || i>>31 != 0 || i>>5&31 != 0 {
		return false
	}
	s.setFP(Rd(i), f.bits(), ExpandFP(i>>13&0xff, f), noMerge)
	return true
}

// Operations of two operands, which the scalar and vector forms share.
const (
	FAdd = iota
	FSub
	FMul
	FDiv
	FMax
	FMin
	FMaxNM
	FMinNM
	fNMul
	FMulX
	FAbd
	FRecps
	FRsqrts
	FCmEQ
	FCmGE
	FCmGT
	FAcGE
	FAcGT
)

// binary is the operation op of x and y.
func (e *fpEnv) binary(op int, f fpFormat, x, y uint64) uint64 {
	switch op {
	case FAdd:
		return e.add(f, x, y)
	case FSub:
		return e.sub(f, x, y)
	case FMul:
		return e.mul(f, x, y)
	case FDiv:
		return e.div(f, x, y)
	case FMax:
		return e.minMax(f, x, y, true, e.ah())
	case FMin:
		return e.minMax(f, x, y, false, e.ah())
	case FMaxNM:
		return e.minMaxNum(f, x, y, true)
	case FMinNM:
		return e.minMaxNum(f, x, y, false)
	case fNMul:
		return e.neg(f, e.mul(f, x, y))
	case FMulX:
		return e.mulx(f, x, y, true)
	case FAbd:
		return e.abs(f, e.sub(f, x, y))
	case FRecps:
		return e.recipStep(f, x, y, false)
	case FRsqrts:
		return e.recipStep(f, x, y, true)
	case FCmEQ:
		return all(e.compareMask(f, x, y, cmpEQ), f.bits())
	case FCmGE:
		return all(e.compareMask(f, x, y, cmpGE), f.bits())
	case FCmGT:
		return all(e.compareMask(f, x, y, cmpGT), f.bits())
	case FAcGE:
		return all(e.compareMask(f, x&^f.sign, y&^f.sign, cmpGE), f.bits())
	}
	return all(e.compareMask(f, x&^f.sign, y&^f.sign, cmpGT), f.bits())
}

// fp2 runs FMUL, FDIV, FADD, FSUB, FMAX, FMIN, FMAXNM, FMINNM and FNMUL.
func (s *Interpreter) fp2(i uint32) bool {
	f, ok := s.ftype(i, false)
	op := i >> 12 & 15
	if !ok || i>>31 != 0 || op > 8 {
		return false
	}
	eb := f.bits()
	e := s.fpEnv()
	ops := [9]int{FMul, FDiv, FAdd, FSub, FMax, FMin, FMaxNM, FMinNM, fNMul}
	r := e.binary(ops[op], f, s.r.v[Rn(i)].get(0, eb), s.r.v[Rm(i)].get(0, eb))
	s.setFP(Rd(i), eb, r, int(Rn(i)))
	s.raiseFP(e)
	return true
}

// AdvSIMD floating point.

// ThreeSameOps are the operations of the three same encodings by U, a (bit
// 23) and the low three bits of the opcode; -1 is unallocated, -2 FMLA,
// -3 FMLS and -4 the FMLAL family.
var ThreeSameOps = [32]int{
	FMaxNM, -2, FAdd, FMulX, FCmEQ, -4, FMax, FRecps,
	FMinNM, -3, FSub, -1, -1, -4, FMin, FRsqrts,
	FMaxNM, -4, FAdd, FMul, FCmGE, FAcGE, FMax, FDiv,
	FMinNM, -4, FAbd, -1, FCmGT, FAcGT, FMin, -1,
}

// threeSameFP runs the floating-point instructions of three registers of
// the same type; half selects the encodings of FP16.
func (s *Interpreter) threeSameFP(i uint32, scalar, half bool) bool {
	q, key := i>>30&1, i>>29&1<<4|i>>23&1<<3|i>>11&7
	op := ThreeSameOps[key]
	pairwise := key == 0x10 || key == 0x12 || key == 0x16 || key == 0x18 || key == 0x1e
	switch {
	case half && !s.has(IsaFP16), op == -1:
		return false
	case op == -4:
		return !half && !scalar && s.fmlal(i)
	case scalar:
		switch key {
		case 0x03, 0x04, 0x07, 0x0f, 0x14, 0x15, 0x1a, 0x1c, 0x1d:
		default:
			return false
		}
	}
	f := vfmt(i, half)
	if !scalar && f.size == 8 && q == 0 {
		return false
	}
	eb := f.bits()
	elems := int(64 << q / eb)
	if scalar {
		elems = 1
	}
	n, m, d := s.r.v[Rn(i)], s.r.v[Rm(i)], s.r.v[Rd(i)]
	e := s.fpEnv()
	var r vec
	for k := range elems {
		var x, y uint64
		if pairwise {
			src, j := &n, 2*k
			if j >= elems {
				src, j = &m, j-elems
			}
			x, y = src.get(j, eb), src.get(j+1, eb)
		} else {
			x, y = n.get(k, eb), m.get(k, eb)
		}
		var v uint64
		switch op {
		case -2:
			v = e.fma(f, d.get(k, eb), x, y)
		case -3:
			v = e.fma(f, d.get(k, eb), e.neg(f, x), y)
		default:
			v = e.binary(op, f, x, y)
		}
		r.put(k, eb, v)
	}
	if scalar {
		merge := Rn(i)
		if op >= FCmEQ {
			merge = Rm(i)
		}
		s.setFP(Rd(i), eb, r.get(0, eb), int(merge))
	} else {
		s.setV(Rd(i), r, q)
	}
	s.raiseFP(e)
	return true
}

// fmlal runs FMLAL, FMLSL, FMLAL2 and FMLSL2 of vectors.
func (s *Interpreter) fmlal(i uint32) bool {
	if !s.has(IsaFHM) || i>>22&1 != 0 {
		return false
	}
	q, part, sub := i>>30&1, int(i>>29&1), i>>23&1 != 0
	elems := 2 << q
	n, m, d := s.r.v[Rn(i)], s.r.v[Rm(i)], s.r.v[Rd(i)]
	e := s.fpEnv()
	var r vec
	for k := range elems {
		x, y := n.get(part*elems+k, 16), m.get(part*elems+k, 16)
		if sub {
			x = e.neg(FpHalf, x)
		}
		r.put(k, 32, e.fmaMixed(FpSingle, FpHalf, d.get(k, 32), x, y, halfToSingle))
	}
	s.setV(Rd(i), r, q)
	s.raiseFP(e)
	return true
}

// twoMiscFP runs the floating-point instructions of two registers, and
// URECPE and URSQRTE; half selects the encodings of FP16.
func (s *Interpreter) twoMiscFP(i uint32, scalar, half bool) bool {
	q, u, op := i>>30&1, i>>29&1 != 0, i>>12&31
	key := i>>29&1<<6 | i>>23&1<<5 | op
	if half && !s.has(IsaFP16) {
		return false
	}
	if !half {
		switch key {
		case 0x16, 0x56, 0x36, 0x17:
			return s.convertVector(i, scalar, key)
		case 0x3c, 0x7c: // URECPE, URSQRTE
			if scalar || i>>22&1 != 0 {
				return false
			}
			n := s.r.v[Rn(i)]
			var r vec
			for k := range 2 << q {
				x := n.get(k, 32)
				switch {
				case key == 0x3c && x>>31 == 0, key == 0x7c && x>>30 == 0:
					r.put(k, 32, 0xffffffff)
				case key == 0x3c:
					r.put(k, 32, recipEstimate(x>>23)<<23)
				default:
					r.put(k, 32, rsqrtEstimate(x>>23)<<23)
				}
			}
			s.setV(Rd(i), r, q)
			return true
		}
	}
	compare := key == 0x2c || key == 0x6c || key == 0x2d || key == 0x6d || key == 0x2e
	switch key {
	case 0x2c, 0x6c, 0x2d, 0x6d, 0x2e, // compare with zero
		0x1a, 0x1b, 0x1c, 0x3a, 0x3b, 0x5a, 0x5b, 0x5c, 0x7a, 0x7b, // FCVT*
		0x1d, 0x5d, 0x3d, 0x7d: // SCVTF, UCVTF, FRECPE, FRSQRTE
	case 0x3f: // FRECPX
		if !scalar {
			return false
		}
	case 0x2f, 0x6f, 0x18, 0x19, 0x38, 0x39, 0x58, 0x59, 0x79, 0x7f: // FABS, FNEG, FRINT*, FSQRT
		if scalar {
			return false
		}
	case 0x1e, 0x1f, 0x5e, 0x5f: // FRINT32Z, FRINT64Z, FRINT32X, FRINT64X
		if scalar || half || !s.has(IsaFRINTTS) {
			return false
		}
	default:
		return false
	}
	f := vfmt(i, half)
	if !scalar && f.size == 8 && q == 0 {
		return false
	}
	eb := f.bits()
	elems := int(64 << q / eb)
	if scalar {
		elems = 1
	}
	n := s.r.v[Rn(i)]
	e := s.fpEnv()
	var r vec
	for k := range elems {
		x := n.get(k, eb)
		var v uint64
		switch key {
		case 0x2c:
			v = e.binary(FCmGT, f, x, 0)
		case 0x6c:
			v = e.binary(FCmGE, f, x, 0)
		case 0x2d:
			v = e.binary(FCmEQ, f, x, 0)
		case 0x6d:
			v = e.binary(FCmGE, f, 0, x)
		case 0x2e:
			v = e.binary(FCmGT, f, 0, x)
		case 0x2f:
			v = e.abs(f, x)
		case 0x6f:
			v = e.neg(f, x)
		case 0x7f:
			v = e.sqrt(f, x)
		case 0x18:
			v = e.roundInt(f, x, roundNearest, false)
		case 0x19:
			v = e.roundInt(f, x, roundMinus, false)
		case 0x38:
			v = e.roundInt(f, x, roundPlus, false)
		case 0x39:
			v = e.roundInt(f, x, roundZero, false)
		case 0x58:
			v = e.roundInt(f, x, roundAway, false)
		case 0x59:
			v = e.roundInt(f, x, e.mode(), true)
		case 0x79:
			v = e.roundInt(f, x, e.mode(), false)
		case 0x1e, 0x1f, 0x5e, 0x5f:
			mode := roundZero
			if u {
				mode = e.mode()
			}
			v = e.roundIntN(f, x, mode, 32<<(op&1))
		case 0x1d, 0x5d:
			v = e.fromFixed(f, x, 0, u, e.mode(), eb)
		case 0x3d:
			v = e.recipEstimateFP(f, x)
		case 0x7d:
			v = e.rsqrtEstimateFP(f, x)
		case 0x3f:
			v = e.recpX(f, x)
		default: // FCVTNS and the others
			mode := roundZero
			switch key &^ 0x40 {
			case 0x1a:
				mode = roundNearest
			case 0x1b:
				mode = roundMinus
			case 0x1c:
				mode = roundAway
			case 0x3a:
				mode = roundPlus
			}
			v = e.toFixed(f, x, 0, u, mode, eb)
		}
		r.put(k, eb, v)
	}
	if scalar {
		merge := int(Rd(i))
		if compare {
			merge = noMerge
		}
		s.setFP(Rd(i), eb, r.get(0, eb), merge)
	} else {
		s.setV(Rd(i), r, q)
	}
	s.raiseFP(e)
	return true
}

// convertVector runs FCVTN, FCVTXN, BFCVTN and FCVTL.
func (s *Interpreter) convertVector(i uint32, scalar bool, key uint32) bool {
	q, sz := i>>30&1, i>>22&1
	n := s.r.v[Rn(i)]
	e := s.fpEnv()
	var r vec
	from, to := FpSingle, FpHalf
	if sz == 1 {
		from, to = FpDouble, FpSingle
	}
	switch key {
	case 0x16, 0x56: // FCVTN, FCVTXN
		if scalar && key == 0x16 || key == 0x56 && sz == 0 {
			return false
		}
		mode := e.mode()
		if key == 0x56 {
			mode = roundOdd
		}
		elems := int(128 / from.bits())
		if scalar {
			elems = 1
		}
		for k := range elems {
			r.put(k, to.bits(), e.convert(from, to, n.get(k, from.bits()), mode))
		}
		if scalar {
			s.setFP(Rd(i), to.bits(), r.get(0, to.bits()), int(Rd(i)))
		} else {
			s.setHalf(Rd(i), q, r.lo())
		}
	case 0x36: // BFCVTN
		if scalar || sz != 0 || !s.has(IsaBF16) {
			return false
		}
		for k := range 4 {
			r.put(k, 16, e.bfConvert(n.get(k, 32)))
		}
		s.setHalf(Rd(i), q, r.lo())
	default: // FCVTL
		if scalar {
			return false
		}
		from, to = to, from
		elems := int(64 / from.bits())
		for k := range elems {
			r.put(k, to.bits(), e.convert(from, to, n.get(int(q)*elems+k, from.bits()), e.mode()))
		}
		s.setV(Rd(i), r, 1)
	}
	s.raiseFP(e)
	return true
}

// reduce combines the elements of v pairwise, as the reductions of the
// Arm ARM do: the lower half and the upper one, each reduced.
func reduce(v []uint64, op func(x, y uint64) uint64) uint64 {
	if len(v) == 1 {
		return v[0]
	}
	h := len(v) / 2
	return op(reduce(v[:h], op), reduce(v[h:], op))
}

// reduceFP runs FMAXNMV, FMINNMV, FMAXV and FMINV.
func (s *Interpreter) reduceFP(i uint32) bool {
	q, u, a, op := i>>30&1, i>>29&1, i>>23&1, i>>12&31
	f := FpSingle
	switch {
	case u == 0:
		if i>>22&1 != 0 || !s.has(IsaFP16) {
			return false
		}
		f = FpHalf
	case i>>22&1 != 0 || q == 0:
		return false
	}
	eb := f.bits()
	elems := int(64 << q / eb)
	n := s.r.v[Rn(i)]
	var v [8]uint64
	for k := range elems {
		v[k] = n.get(k, eb)
	}
	kind := FMaxNM + int(a)
	if op == 0x0f {
		kind = FMax + int(a)
	}
	e := s.fpEnv()
	r := reduce(v[:elems], func(x, y uint64) uint64 { return e.binary(kind, f, x, y) })
	s.setScalar(Rd(i), eb, r)
	s.raiseFP(e)
	return true
}

// pairwiseFP runs FMAXNMP, FMINNMP, FADDP, FMAXP and FMINP of a scalar.
func (s *Interpreter) pairwiseFP(i uint32) bool {
	u, a, op := i>>29&1, i>>23&1, i>>12&31
	f := vfmt(i, false)
	if u == 0 {
		if i>>22&1 != 0 || !s.has(IsaFP16) {
			return false
		}
		f = FpHalf
	}
	var kind int
	switch {
	case op == 0x0c:
		kind = FMaxNM + int(a)
	case op == 0x0d && a == 0:
		kind = FAdd
	case op == 0x0f:
		kind = FMax + int(a)
	default:
		return false
	}
	eb := f.bits()
	n := s.r.v[Rn(i)]
	e := s.fpEnv()
	s.setScalar(Rd(i), eb, e.binary(kind, f, n.get(0, eb), n.get(1, eb)))
	s.raiseFP(e)
	return true
}

// fixedVector runs SCVTF, UCVTF, FCVTZS and FCVTZU of fixed point, by an
// immediate.
func (s *Interpreter) fixedVector(i uint32, scalar bool, eb, fbits uint32) bool {
	q, u, op := i>>30&1, i>>29&1 != 0, i>>11&31
	var f fpFormat
	switch eb {
	case 16:
		if !s.has(IsaFP16) {
			return false
		}
		f = FpHalf
	case 32:
		f = FpSingle
	case 64:
		if !scalar && q == 0 {
			return false
		}
		f = FpDouble
	default:
		return false
	}
	elems := int(64 << q / eb)
	if scalar {
		elems = 1
	}
	n := s.r.v[Rn(i)]
	e := s.fpEnv()
	var r vec
	for k := range elems {
		x := n.get(k, eb)
		if op == 0x1c {
			r.put(k, eb, e.fromFixed(f, x, int(fbits), u, e.mode(), eb))
		} else {
			r.put(k, eb, e.toFixed(f, x, int(fbits), u, roundZero, eb))
		}
	}
	if scalar {
		s.setFP(Rd(i), eb, r.get(0, eb), int(Rd(i)))
	} else {
		s.setV(Rd(i), r, q)
	}
	s.raiseFP(e)
	return true
}

// fcmla is one pair of FCMLA: the addend d0, d1, Vn's pair n0, n1 and Vm's
// pair m0, m1, rotated by rot times 90 degrees.
func (e *fpEnv) fcmla(f fpFormat, rot uint32, d0, d1, n0, n1, m0, m1 uint64) (uint64, uint64) {
	return e.fcmlaPart(f, rot, 0, d0, n0, n1, m0, m1), e.fcmlaPart(f, rot, 1, d1, n0, n1, m0, m1)
}

// fcmlaPart is the real (k 0) or the imaginary (k 1) part of fcmla, of the
// addend d: the rotations of 0 and 180 degrees multiply by n0, the others
// by n1.
func (e *fpEnv) fcmlaPart(f fpFormat, rot, k uint32, d, n0, n1, m0, m1 uint64) uint64 {
	n := n0
	if rot&1 != 0 {
		n = n1
	}
	var m uint64
	switch rot<<1 | k {
	case 0, 3:
		m = m0
	case 1, 6:
		m = m1
	case 2, 5:
		m = e.neg(f, m1)
	default:
		m = e.neg(f, m0)
	}
	return e.fma(f, d, n, m)
}

// byElementFP runs the floating-point instructions of a vector or scalar
// and an element.
func (s *Interpreter) byElementFP(i uint32, scalar bool) bool {
	q, u, size, op := i>>30&1, i>>29&1, i>>22&3, i>>12&15
	l, m1, h := i>>21&1, i>>20&1, i>>11&1
	d, mreg := Rd(i), Rm(i)
	n, dv := s.r.v[Rn(i)], s.r.v[d]
	e := s.fpEnv()
	var r vec
	switch key := u<<4 | op; key {
	case 0x01, 0x05, 0x09, 0x19: // FMLA, FMLS, FMUL, FMULX
		var f fpFormat
		var index int
		switch size {
		case 0:
			if !s.has(IsaFP16) {
				return false
			}
			f, index, mreg = FpHalf, int(h<<2|l<<1|m1), mreg&15
		case 2:
			f, index = FpSingle, int(h<<1|l)
		case 3:
			if l != 0 || !scalar && q == 0 {
				return false
			}
			f, index = FpDouble, int(h)
		default:
			return false
		}
		eb := f.bits()
		elems := int(64 << q / eb)
		if scalar {
			elems = 1
		}
		m := s.r.v[mreg]
		y := m.get(index, eb)
		for k := range elems {
			x := n.get(k, eb)
			var v uint64
			switch key {
			case 0x01:
				v = e.fma(f, dv.get(k, eb), x, y)
			case 0x05:
				v = e.fma(f, dv.get(k, eb), e.neg(f, x), y)
			case 0x09:
				v = e.mul(f, x, y)
			default:
				v = e.mulx(f, x, y, true)
			}
			r.put(k, eb, v)
		}
		if scalar {
			merge := int(d)
			if op == 9 {
				merge = int(Rn(i))
			}
			s.setFP(d, eb, r.get(0, eb), merge)
		} else {
			s.setV(d, r, q)
		}
	case 0x00, 0x04, 0x18, 0x1c: // FMLAL, FMLSL, FMLAL2, FMLSL2
		if scalar || size != 2 || !s.has(IsaFHM) {
			return false
		}
		m := s.r.v[mreg&15]
		y := m.get(int(h<<2|l<<1|m1), 16)
		elems, part := 2<<q, int(u)
		for k := range elems {
			x := n.get(part*elems+k, 16)
			if op&4 != 0 {
				x = e.neg(FpHalf, x)
			}
			r.put(k, 32, e.fmaMixed(FpSingle, FpHalf, dv.get(k, 32), x, y, halfToSingle))
		}
		s.setV(d, r, q)
	case 0x11, 0x13, 0x15, 0x17: // FCMLA
		if scalar || !s.has(IsaFCMA) {
			return false
		}
		var f fpFormat
		var index int
		switch {
		case size == 1 && s.has(IsaFP16) && !(h == 1 && q == 0):
			f, index = FpHalf, int(h<<1|l)
		case size == 2 && l == 0 && q == 1:
			f, index = FpSingle, int(h)
		default:
			return false
		}
		eb := f.bits()
		m := s.r.v[mreg]
		m0, m1 := m.get(2*index, eb), m.get(2*index+1, eb)
		for p := 0; p < int(64<<q/eb); p += 2 {
			r0, r1 := e.fcmla(f, op>>1&3, dv.get(p, eb), dv.get(p+1, eb), n.get(p, eb), n.get(p+1, eb), m0, m1)
			r.put(p, eb, r0)
			r.put(p+1, eb, r1)
		}
		s.setV(d, r, q)
	case 0x0f: // BFDOT, BFMLALB, BFMLALT
		if scalar || !s.has(IsaBF16) {
			return false
		}
		switch size {
		case 1:
			m := s.r.v[mreg]
			index := int(h<<1 | l)
			b1, b2 := uint16(m.get(2*index, 16)), uint16(m.get(2*index+1, 16))
			for k := range 2 << q {
				r.put(k, 32, uint64(e.bfDot(uint32(dv.get(k, 32)), uint16(n.get(2*k, 16)), uint16(n.get(2*k+1, 16)), b1, b2)))
			}
			s.setV(d, r, q)
		case 3:
			m := s.r.v[mreg&15]
			y := m.get(int(h<<2|l<<1|m1), 16)
			for k := range 4 {
				r.put(k, 32, e.bfMulAdd(dv.get(k, 32), n.get(2*k+int(q), 16), y))
			}
			s.setV(d, r, 1)
		default:
			return false
		}
	default:
		return false
	}
	s.raiseFP(e)
	return true
}

// complexBF16 runs FCMLA, FCADD, BFMMLA, BFDOT, BFMLALB and BFMLALT of
// three registers.
func (s *Interpreter) complexBF16(i uint32) bool {
	q, size, op := i>>30&1, i>>22&3, i>>11&15
	n, m, dv := s.r.v[Rn(i)], s.r.v[Rm(i)], s.r.v[Rd(i)]
	e := s.fpEnv()
	var r vec
	switch {
	case op&12 == 8 || op&13 == 12: // FCMLA, FCADD
		var f fpFormat
		switch size {
		case 1:
			if !s.has(IsaFP16) {
				return false
			}
			f = FpHalf
		case 2:
			f = FpSingle
		case 3:
			if q == 0 {
				return false
			}
			f = FpDouble
		default:
			return false
		}
		if !s.has(IsaFCMA) {
			return false
		}
		eb := f.bits()
		for p := 0; p < int(64<<q/eb); p += 2 {
			n0, n1, m0, m1 := n.get(p, eb), n.get(p+1, eb), m.get(p, eb), m.get(p+1, eb)
			var r0, r1 uint64
			if op&12 == 8 {
				r0, r1 = e.fcmla(f, op&3, dv.get(p, eb), dv.get(p+1, eb), n0, n1, m0, m1)
			} else if op&2 == 0 { // 90 degrees
				r0, r1 = e.add(f, n0, e.neg(f, m1)), e.add(f, n1, m0)
			} else { // 270 degrees
				r0, r1 = e.add(f, n0, m1), e.add(f, n1, e.neg(f, m0))
			}
			r.put(p, eb, r0)
			r.put(p+1, eb, r1)
		}
		s.setV(Rd(i), r, q)
	case op == 13: // BFMMLA
		if size != 1 || q == 0 || !s.has(IsaBF16) {
			return false
		}
		for a := range 2 {
			for b := range 2 {
				sum := uint32(dv.get(2*a+b, 32))
				for k := range 2 {
					sum = e.bfDot(sum, uint16(n.get(4*a+2*k, 16)), uint16(n.get(4*a+2*k+1, 16)),
						uint16(m.get(4*b+2*k, 16)), uint16(m.get(4*b+2*k+1, 16)))
				}
				r.put(2*a+b, 32, uint64(sum))
			}
		}
		s.setV(Rd(i), r, 1)
	case op == 15 && size == 1: // BFDOT
		if !s.has(IsaBF16) {
			return false
		}
		for k := range 2 << q {
			r.put(k, 32, uint64(e.bfDot(uint32(dv.get(k, 32)), uint16(n.get(2*k, 16)), uint16(n.get(2*k+1, 16)),
				uint16(m.get(2*k, 16)), uint16(m.get(2*k+1, 16)))))
		}
		s.setV(Rd(i), r, q)
	case op == 15 && size == 3: // BFMLALB, BFMLALT
		if !s.has(IsaBF16) {
			return false
		}
		for k := range 4 {
			r.put(k, 32, e.bfMulAdd(dv.get(k, 32), n.get(2*k+int(q), 16), m.get(2*k+int(q), 16)))
		}
		s.setV(Rd(i), r, 1)
	default:
		return false
	}
	s.raiseFP(e)
	return true
}
