package a64

import "math/bits"

// SVE's permutes, and its immediates of vectors.

// zBitwiseImm runs ORR, EOR and AND of a vector and a logical immediate,
// and DUPM.
func (s *Interpreter) zBitwiseImm(i uint32) bool {
	imm, _, ok := DecodeBitMasks(i>>17&1, i>>5&63, i>>11&63, true, 64)
	if !ok {
		return false
	}
	d := &s.r.v[Rd(i)]
	lo, hi := d.lo(), d.hi()
	switch i >> 22 & 3 {
	case 0:
		lo, hi = lo|imm, hi|imm
	case 1:
		lo, hi = lo^imm, hi^imm
	case 2:
		lo, hi = lo&imm, hi&imm
	default:
		lo, hi = imm, imm
	}
	*d = vecOf(lo, hi)
	return true
}

// zCopyImm runs CPY of an immediate, merging or zeroing, and FCPY: the
// active elements of Zd become the immediate.
func (s *Interpreter) zCopyImm(i uint32) bool {
	esz, eb := i>>22&3, esize(i)
	merge := true
	var imm uint64
	switch i >> 13 & 7 {
	case 6: // FCPY
		if esz == 0 {
			return false
		}
		imm = ExpandFP(i>>5&0xff, format(int(eb/8)))
	case 0, 1, 2, 3: // CPY, merging if bit 14 is set, the immediate shifted by 8 if bit 13 is
		sh := i >> 13 & 1
		if esz == 0 && sh != 0 {
			return false
		}
		imm = Sextend(uint64(i>>5&0xff), 8) << (8 * sh)
		merge = i>>14&1 != 0
	default:
		return false
	}
	pg, d := s.r.p[i>>16&15], &s.r.v[Rd(i)]
	for e := range lanes(eb) {
		switch {
		case active(pg, e, eb):
			d.put(e, eb, imm)
		case !merge:
			d.put(e, eb, 0)
		}
	}
	return true
}

// zExtract runs EXT: the bytes of Zdn and then Zm from a position, which
// is zero past the end of a vector.
func (s *Interpreter) zExtract(i uint32) bool {
	pos := int(i>>16&31<<3 | i>>10&7)
	if pos >= 16 {
		pos = 0
	}
	var both [32]byte
	copy(both[:], s.r.v[Rd(i)][:])
	copy(both[16:], s.r.v[Rn(i)][:])
	copy(s.r.v[Rd(i)][:], both[pos:])
	return true
}

// zPermute runs DUP of an indexed element or of a general register, INSR,
// REV, TBL and the unpacks of vectors.
func (s *Interpreter) zPermute(i uint32) bool {
	esz, eb := i>>22&3, esize(i)
	n := s.r.v[Rn(i)]
	var r vec
	switch i >> 10 & 7 {
	case 0: // DUP (indexed): the lowest set bit of tsz gives the size, the bits above it and imm2 the index
		tsz := i >> 16 & 31
		if tsz == 0 {
			return false
		}
		k := bits.TrailingZeros32(tsz)
		size, index := 1<<k, int((i>>22&3<<5|tsz)>>(k+1))
		if (index+1)*size <= 16 { // else the element is past the end, and Zd is zero
			for at := 0; at < 16; at += size {
				copy(r[at:at+size], n[index*size:])
			}
		}
	case 4: // TBL
		m := s.r.v[Rm(i)]
		for e := range lanes(eb) {
			if k := m.get(e, eb); k < uint64(lanes(eb)) {
				r.put(e, eb, n.get(int(k), eb))
			}
		}
	case 6:
		switch op := i >> 16 & 31; {
		case op == 0: // DUP (scalar)
			r = splat(s.xsp(Rn(i)), eb)
		case op == 4, op == 20: // INSR of a general register, of a SIMD&FP one
			x := s.x(Rn(i))
			if op == 20 {
				x = n.get(0, eb)
			}
			copy(r[eb/8:], s.r.v[Rd(i)][:])
			r.put(0, eb, x)
		case op == 24: // REV
			for e := range lanes(eb) {
				r.put(e, eb, n.get(lanes(eb)-1-e, eb))
			}
		case op&28 == 16 && esz != 0: // SUNPKLO, SUNPKHI, UUNPKLO, UUNPKHI
			half, base := eb/2, int(op&1)*lanes(eb)
			for e := range lanes(eb) {
				r.put(e, eb, ext(n.get(base+e, half), half, op&2 == 0))
			}
		default:
			return false
		}
	default:
		return false
	}
	s.r.v[Rd(i)] = r
	return true
}

// interleave says where ZIP1, ZIP2, UZP1, UZP2, TRN1 and TRN2 (opc 0 to 5)
// take element e of count from: the second operand or the first, and its
// element k.
func interleave(opc uint32, e, count int) (second bool, k int) {
	half := count / 2
	switch opc {
	case 0, 1: // ZIP1, ZIP2
		return e&1 != 0, e/2 + int(opc)*half
	case 2, 3: // UZP1, UZP2
		return e >= half, 2*(e%half) + int(opc&1)
	}
	return e&1 != 0, e&^1 + int(opc&1) // TRN1, TRN2
}

// zInterleave runs ZIP1, ZIP2, UZP1, UZP2, TRN1 and TRN2 of vectors.
func (s *Interpreter) zInterleave(i uint32) bool {
	opc, eb := i>>10&7, esize(i)
	if opc > 5 {
		return false
	}
	n, m := s.r.v[Rn(i)], s.r.v[Rm(i)]
	var r vec
	for e := range lanes(eb) {
		second, k := interleave(opc, e, lanes(eb))
		x := n.get(k, eb)
		if second {
			x = m.get(k, eb)
		}
		r.put(e, eb, x)
	}
	s.r.v[Rd(i)] = r
	return true
}

// pElem is element e of a predicate whose elements are of eb bits: all of
// its eb/8 bits.
func pElem(p uint16, e int, eb uint32) uint16 {
	w := int(eb / 8)
	return p >> (e * w) & (1<<w - 1)
}

// pPermute runs ZIP1 to TRN2, REV, PUNPKLO and PUNPKHI of predicates, which
// move whole elements of a predicate, not just their lowest bits.
func (s *Interpreter) pPermute(i uint32) bool {
	esz, eb, opc := i>>22&3, esize(i), i>>10&7
	if i&0x210 != 0 {
		return false
	}
	n := s.r.p[i>>5&15]
	w := int(eb / 8)
	var r uint16
	switch op := i >> 16 & 31; {
	case op < 16 && opc <= 5: // ZIP1 to TRN2
		m := s.r.p[op]
		for e := range lanes(eb) {
			second, k := interleave(opc, e, lanes(eb))
			x := pElem(n, k, eb)
			if second {
				x = pElem(m, k, eb)
			}
			r |= x << (e * w)
		}
	case op == 20 && opc == 0: // REV
		for e := range lanes(eb) {
			r |= pElem(n, lanes(eb)-1-e, eb) << (e * w)
		}
	case op&30 == 16 && opc == 0 && esz == 0: // PUNPKLO, PUNPKHI: bytes to halfwords
		for e := range 8 {
			r |= n >> (int(op&1)*8 + e) & 1 << (2 * e)
		}
	default:
		return false
	}
	s.r.p[i&15] = r
	return true
}

// zPermutePredicated runs COMPACT, CLASTA, CLASTB, LASTA, LASTB, CPY of a
// SIMD&FP or general register, REVB, REVH, REVW, RBIT and SPLICE.
func (s *Interpreter) zPermutePredicated(i uint32) bool {
	esz, eb := i>>22&3, esize(i)
	pg, n, d := s.r.p[i>>10&7], s.r.v[Rn(i)], Rd(i)
	last := lastActive(pg, eb)
	switch op := i>>15&62 | i>>13&1; op {
	case 0x02: // COMPACT
		if esz < 2 {
			return false
		}
		var r vec
		k := 0
		for e := range lanes(eb) {
			if active(pg, e, eb) {
				r.put(k, eb, n.get(e, eb))
				k++
			}
		}
		s.r.v[d] = r
	case 0x10, 0x12, 0x14, 0x16, 0x21, 0x23: // CLASTA, CLASTB to a vector, a SIMD&FP or a general register
		if last < 0 { // keep the operand, but for the bits above its element
			switch op {
			case 0x14, 0x16:
				s.setScalar(d, eb, s.r.v[d].get(0, eb))
			case 0x21, 0x23:
				s.setX(d, s.x(d)&Ones(eb))
			}
			return true
		}
		if op&2 == 0 { // CLASTA: the element after the last active one
			last = (last + 1) % lanes(eb)
		}
		x := n.get(last, eb)
		switch op {
		case 0x10, 0x12:
			s.r.v[d] = splat(x, eb)
		case 0x14, 0x16:
			s.setScalar(d, eb, x)
		default:
			s.setX(d, x)
		}
	case 0x04, 0x06, 0x01, 0x03: // LASTA, LASTB to a SIMD&FP or a general register
		if op&2 == 0 {
			last = (last + 1) % lanes(eb)
		} else if last < 0 {
			last = lanes(eb) - 1
		}
		x := n.get(last, eb)
		if op&1 == 0 {
			s.setScalar(d, eb, x)
		} else {
			s.setX(d, x)
		}
	case 0x00, 0x11: // CPY of a SIMD&FP register, of a general register or SP
		x := n.get(0, eb)
		if op == 0x11 {
			x = s.xsp(Rn(i))
		}
		z := &s.r.v[d]
		for e := range lanes(eb) {
			if active(pg, e, eb) {
				z.put(e, eb, x)
			}
		}
	case 0x08, 0x0a, 0x0c, 0x0e: // REVB, REVH, REVW, RBIT
		unit := uint32(8) << (op >> 1 & 3) // the size of what the reverse moves
		if op != 0x0e && unit >= eb {
			return false
		}
		z := &s.r.v[d]
		for e := range lanes(eb) {
			if !active(pg, e, eb) {
				continue
			}
			x := n.get(e, eb)
			if op == 0x0e {
				x = bits.Reverse64(x) >> (64 - eb)
			} else {
				var r uint64
				for k := uint32(0); k < eb; k += unit {
					r |= x >> k & Ones(unit) << (eb - unit - k)
				}
				x = r
			}
			z.put(e, eb, x)
		}
	case 0x18: // SPLICE: the active span of Zdn, then the first elements of Zm
		var r vec
		k := 0
		if last >= 0 {
			first := bits.TrailingZeros16(pg&predMask(eb)) * 8 / int(eb)
			for e := first; e <= last; e++ {
				r.put(k, eb, s.r.v[d].get(e, eb))
				k++
			}
		}
		for e := 0; k < lanes(eb); e++ {
			r.put(k, eb, n.get(e, eb))
			k++
		}
		s.r.v[d] = r
	default:
		return false
	}
	return true
}

// zSelect runs SEL of vectors: Zn's active elements and Zm's others.
func (s *Interpreter) zSelect(i uint32) bool {
	eb := esize(i)
	pg, n, m := s.r.p[i>>10&15], s.r.v[Rn(i)], s.r.v[Rm(i)]
	for e := range lanes(eb) {
		if !active(pg, e, eb) {
			n.put(e, eb, m.get(e, eb))
		}
	}
	s.r.v[Rd(i)] = n
	return true
}
