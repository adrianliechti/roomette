package a64

// SVE's integer compares, its instructions of predicates and its
// immediates of vectors without a predicate.

// Conditions of the integer compares.
const (
	zEQ = iota
	zNE
	zGE
	zGT
	zLT
	zLE
	zHS
	zHI
	zLO
	zLS
)

// compareInt says whether condition cond holds of a and b, which are
// extended to 64 bits as it compares them: signed but for HS, HI, LO and
// LS.
func compareInt(cond int, a, b uint64) bool {
	switch cond {
	case zEQ:
		return a == b
	case zNE:
		return a != b
	case zGE:
		return int64(a) >= int64(b)
	case zGT:
		return int64(a) > int64(b)
	case zLT:
		return int64(a) < int64(b)
	case zLE:
		return int64(a) <= int64(b)
	case zHS:
		return a >= b
	case zHI:
		return a > b
	case zLO:
		return a < b
	}
	return a <= b
}

// zCompareVectors are the conditions of the compares of vectors by bits
// 15:13 and 4. Those of opcodes 1, 2, 3, 6 and 7 compare with the
// doublewords of Zm.
var zCompareVectors = [16]int{zHS, zHI, zEQ, zNE, zGE, zGT, zLT, zLE, zGE, zGT, zEQ, zNE, zHS, zHI, zLO, zLS}

// zCompare runs CMP<cc> of vectors, of a vector and its doublewords, and
// of a vector and an unsigned or signed immediate: Pd has the active
// elements where the condition holds, and NZCV is PredTest of it.
func (s *Interpreter) zCompare(i uint32) bool {
	esz, eb, ne := i>>22&3, esize(i), i>>4&1
	var cond int
	var imm uint64
	vectors, wide := false, false
	switch {
	case i>>24&1 == 0 && i>>21&1 == 0:
		op := i >> 13 & 7
		cond, vectors, wide = zCompareVectors[op<<1|ne], true, op != 0 && op != 4 && op != 5
		if wide && esz == 3 {
			return false
		}
	case i>>24&1 == 0: // HS, HI, LO and LS of an unsigned immediate
		cond, imm = [4]int{zHS, zHI, zLO, zLS}[i>>13&1<<1|ne], uint64(i>>14&127)
	default: // GE, GT, LT, LE, EQ and NE of a signed immediate
		key := i>>15&1<<2 | i>>13&1<<1 | ne
		if key >= 6 {
			return false
		}
		cond, imm = [6]int{zGE, zGT, zLT, zLE, zEQ, zNE}[key], Sextend(uint64(i>>16&31), 5)
	}
	signed := cond < zHS
	pg, n, m := s.r.p[i>>10&7], s.r.v[Rn(i)], s.r.v[Rm(i)]
	var r uint16
	for e := range lanes(eb) {
		if !active(pg, e, eb) {
			continue
		}
		b := imm
		switch {
		case wide:
			b = m.get(e*int(eb)/64, 64)
		case vectors:
			b = ext(m.get(e, eb), eb, signed)
		}
		if compareInt(cond, ext(n.get(e, eb), eb, signed), b) {
			r |= predBit(e, eb)
		}
	}
	s.r.p[i&15] = r
	s.r.flags = predTest(pg, r, eb)
	return true
}

// pLogical runs AND, BIC, EOR, SEL, ORR, ORN, NOR and NAND of predicates,
// and but for SEL their forms that set NZCV.
func (s *Interpreter) pLogical(i uint32) bool {
	flags := i>>22&1 != 0
	g, n, m := s.r.p[i>>10&15], s.r.p[i>>5&15], s.r.p[i>>16&15]
	var r uint16
	switch i>>23&1<<2 | i>>9&1<<1 | i>>4&1 {
	case 0: // AND
		r = n & m & g
	case 1: // BIC
		r = n &^ m & g
	case 2: // EOR
		r = (n ^ m) & g
	case 3: // SEL
		if flags {
			return false
		}
		r = n&g | m&^g
	case 4: // ORR
		r = (n | m) & g
	case 5: // ORN
		r = (n | ^m) & g
	case 6: // NOR
		r = ^(n | m) & g
	default: // NAND
		r = ^(n & m) & g
	}
	s.r.p[i&15] = r
	if flags {
		s.r.flags = predTest(g, r, 8)
	}
	return true
}

// pBreakPropagate runs BRKPA and BRKPB: if the last active element of Pn
// is set, the active elements of Pd are set up to the first active one
// that Pm has set, after it for BRKPA, before it for BRKPB.
func (s *Interpreter) pBreakPropagate(i uint32) bool {
	if i>>23&1 != 0 || i>>9&1 != 0 {
		return false
	}
	g, n, m := s.r.p[i>>10&15], s.r.p[i>>5&15], s.r.p[i>>16&15]
	before := i>>4&1 != 0
	last := lastActive(g, 8)
	going := last >= 0 && n>>last&1 != 0
	var r uint16
	for e := range 16 {
		if g>>e&1 == 0 {
			continue
		}
		if before {
			going = going && m>>e&1 == 0
		}
		if going {
			r |= 1 << e
		}
		if !before {
			going = going && m>>e&1 == 0
		}
	}
	s.r.p[i&15] = r
	if i>>22&1 != 0 {
		s.r.flags = predTest(g, r, 8)
	}
	return true
}

// pBreak runs BRKA and BRKB, zeroing or merging, which set the active
// elements of Pd up to the first active one that Pn has set, with it or
// without it, and BRKN, which keeps Pdm if Pn's last active element is
// set and else clears it.
func (s *Interpreter) pBreak(i uint32) bool {
	b, flags, merge := i>>23&1 != 0, i>>22&1 != 0, i>>4&1 != 0
	g, n, d := s.r.p[i>>10&15], s.r.p[i>>5&15], i&15
	switch {
	case i>>9&1 != 0:
		return false
	case i>>16&15 == 8: // BRKN
		if b || merge {
			return false
		}
		var r uint16
		if last := lastActive(g, 8); last >= 0 && n>>last&1 != 0 {
			r = s.r.p[d]
		}
		s.r.p[d] = r
		if flags {
			s.r.flags = predTest(0xffff, r, 8)
		}
		return true
	case i>>16&15 != 0, flags && merge:
		return false
	}
	var r uint16
	broken := false
	for e := range 16 {
		switch {
		case g>>e&1 != 0:
			if b {
				broken = broken || n>>e&1 != 0
			}
			if !broken {
				r |= 1 << e
			}
			if !b {
				broken = broken || n>>e&1 != 0
			}
		case merge:
			r |= s.r.p[d] & (1 << e)
		}
	}
	s.r.p[d] = r
	if flags {
		s.r.flags = predTest(g, r, 8)
	}
	return true
}

// pMisc runs PTEST, PTRUE, PTRUES, PFALSE, RDFFR, RDFFRS, PFIRST and
// PNEXT.
func (s *Interpreter) pMisc(i uint32) bool {
	d := i & 15
	switch {
	case i&0xffffc21f == 0x2550c000: // PTEST
		s.r.flags = predTest(s.r.p[i>>10&15], s.r.p[i>>5&15], 8)
	case i&0xff3efc10 == 0x2518e000: // PTRUE, PTRUES
		eb := esize(i)
		var r uint16
		for e := range int(predCount(i>>5&31, eb)) {
			r |= predBit(e, eb)
		}
		s.r.p[d] = r
		if i>>16&1 != 0 {
			s.r.flags = predTest(r, r, eb)
		}
	case i&0xfffffff0 == 0x2518e400: // PFALSE
		s.r.p[d] = 0
	case i&0xffbffe10 == 0x2518f000: // RDFFR, RDFFRS of a predicate
		g := s.r.p[i>>5&15]
		r := s.r.ffr & g
		s.r.p[d] = r
		if i>>22&1 != 0 {
			s.r.flags = predTest(g, r, 8)
		}
	case i&0xfffffff0 == 0x2519f000: // RDFFR
		s.r.p[d] = s.r.ffr
	case i&0xfffffe10 == 0x2558c000: // PFIRST: sets the first active element of Pdn
		g := s.r.p[i>>5&15]
		r := s.r.p[d] | g&-g
		s.r.p[d] = r
		s.r.flags = predTest(g, r, 8)
	case i&0xff3ffe10 == 0x2519c400: // PNEXT: the next active element after the last one that Pdn has
		eb := esize(i)
		g := s.r.p[i>>5&15]
		var r uint16
		for e := lastActive(s.r.p[d], eb) + 1; e < lanes(eb); e++ {
			if active(g, e, eb) {
				r = predBit(e, eb)
				break
			}
		}
		s.r.p[d] = r
		s.r.flags = predTest(g, r, eb)
	default:
		return false
	}
	return true
}

// pWhile runs WHILELT, WHILELE, WHILELO and WHILELS: Pd has the elements
// set while Xn, counting up by one in 32 or 64 bits, compares with Xm as
// the condition says.
func (s *Interpreter) pWhile(i uint32) bool {
	if i>>10&1 == 0 { // WHILEGE and the others of SVE2
		return false
	}
	eb, size := esize(i), uint32(32)<<(i>>12&1)
	unsigned, eq := i>>11&1 != 0, i>>4&1 != 0
	a, b := s.x(Rn(i))&Ones(size), s.x(Rm(i))&Ones(size)
	var r uint16
	for e := range lanes(eb) {
		x, y := ext(a, size, !unsigned), ext(b, size, !unsigned)
		if !(eq && x == y || unsigned && x < y || !unsigned && int64(x) < int64(y)) {
			break
		}
		r |= predBit(e, eb)
		a = (a + 1) & Ones(size)
	}
	s.r.p[i&15] = r
	s.r.flags = predTest(0xffff, r, eb)
	return true
}

// zCompareTerminate runs CTERMEQ and CTERMNE: N is whether the condition
// holds of Xn and Xm, and V is clear if it does and else is C inverted.
func (s *Interpreter) zCompareTerminate(i uint32) bool {
	size := uint32(32) << (i >> 22 & 1)
	term := (s.x(Rn(i))&Ones(size) == s.x(Rm(i))&Ones(size)) != (i>>4&1 != 0)
	f := s.r.flags &^ (flagN | flagV)
	switch {
	case term:
		f |= flagN
	case f&flagC == 0:
		f |= flagV
	}
	s.r.flags = f
	return true
}

// pCount runs CNTP, INCP and DECP of a register or a vector and their
// saturating forms, by the number of active elements of a predicate, and
// SETFFR and WRFFR.
func (s *Interpreter) pCount(i uint32) bool {
	esz, eb := i>>22&3, esize(i)
	op, form, d := i>>16&63, i>>9&127, Rd(i) // bits 21:16 and 15:9
	switch {
	case i == 0x252c9000: // SETFFR
		s.r.ffr = 0xffff
		return true
	case i&0xfffffe1f == 0x25289000: // WRFFR
		s.r.ffr = s.r.p[i>>5&15]
		return true
	case op == 0x20 && form&0x61 == 0x40: // CNTP
		s.setX(d, countActive(s.r.p[i>>10&15]&s.r.p[i>>5&15], eb))
		return true
	case op&0x3e != 0x2c && op&0x3c != 0x28: // neither INCP nor DECP nor their saturating forms
		return false
	}
	n := countActive(s.r.p[i>>5&15], eb)
	sat := op&0x3c == 0x28
	dec, unsigned := op&1 != 0, false
	if sat { // SQINCP, UQINCP, SQDECP, UQDECP
		dec, unsigned = op&2 != 0, op&1 != 0
	}
	switch {
	case form == 0x44, form == 0x46 && sat: // of a register: of 32 bits, or of 64 for the saturating forms that say so
		switch {
		case !sat && dec:
			s.setX(d, s.x(d)-n)
		case !sat:
			s.setX(d, s.x(d)+n)
		default:
			size := uint32(32) << (form >> 1 & 1)
			s.setX(d, ext(satStep(s.x(d)&Ones(size), n, size, !unsigned, dec), size, !unsigned))
		}
	case form == 0x40 && esz != 0: // of a vector
		v := &s.r.v[d]
		for e := range lanes(eb) {
			x := v.get(e, eb)
			switch {
			case !sat && dec:
				x -= n
			case !sat:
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

// qaddImm is iQAdd of an immediate, which is unsigned to SQADD and SQSUB
// as well.
func qaddImm(signed, sub bool) intOp {
	return func(a, b uint64, eb uint32) uint64 {
		x := wideOf(a, eb, signed)
		if sub {
			x = x.sub(wideU(b))
		} else {
			x = x.add(wideU(b))
		}
		r, _ := x.sat(eb, signed)
		return r
	}
}

// zWideImm runs ADD, SUB, SUBR, SQADD, UQADD, SQSUB and UQSUB of a vector
// and an immediate, SMAX, UMAX, SMIN, UMIN and MUL of one, and DUP and
// FDUP of an immediate.
func (s *Interpreter) zWideImm(i uint32) bool {
	esz, eb := i>>22&3, esize(i)
	op, sh, imm8 := i>>16&63, i>>13&1, uint64(i>>5&0xff)
	var f intOp
	imm := Sextend(imm8, 8)
	switch {
	case op&0x38 == 0x20: // ADD to UQSUB, of an unsigned immediate shifted by 8 if sh
		if f = zAddSubOps[op&7]; f == nil || esz == 0 && sh != 0 {
			return false
		}
		if op&4 != 0 {
			f = qaddImm(op&1 == 0, op&2 != 0)
		}
		imm = imm8 << (8 * sh)
	case op&0x3c == 0x28 && sh == 0: // SMAX, UMAX, SMIN, UMIN, of a signed or unsigned immediate
		f = [4]intOp{iMax(true), iMax(false), iMin(true), iMin(false)}[op&3]
		if op&1 != 0 {
			imm = imm8
		}
	case op == 0x30 && sh == 0: // MUL
		f = iMul
	case op == 0x38 && (esz != 0 || sh == 0): // DUP
		s.r.v[Rd(i)] = splat(imm<<(8*sh), eb)
		return true
	case op == 0x39 && sh == 0 && esz != 0: // FDUP
		s.r.v[Rd(i)] = splat(ExpandFP(uint32(imm8), format(int(eb/8))), eb)
		return true
	default:
		return false
	}
	d := &s.r.v[Rd(i)]
	for e := range lanes(eb) {
		d.put(e, eb, f(d.get(e, eb), imm, eb))
	}
	return true
}
