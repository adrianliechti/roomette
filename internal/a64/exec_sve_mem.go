package a64

// SVE's loads and stores. A load that faults leaves every register as it
// was, and a store probes all that it writes before it writes any of it,
// so that the instruction can run again once the fault is handled.
//
// LDFF1 faults only at its first active element and LDNF1 at none: an
// element that they do not load clears FFR from it on, and it and those
// after it are zero. The interpreter chooses, as qemu does, not to load
// any element of a contiguous one but the first from outside the page that
// the first starts in, nor an element of a gather that crosses pages.

// Kinds of load.
const (
	ldNormal = iota // fault at any active element
	ldFirst         // LDFF1: at the first active element alone
	ldNone          // LDNF1: at none
)

// dtype decodes the dtype field of the contiguous loads: the sizes in
// memory and in the register, in bits, and whether the load sign-extends.
func dtype(d uint32) (mb, eb uint32, signed bool) {
	msz, esz := d>>2, d&3
	if esz >= msz {
		return 8 << msz, 8 << esz, false
	}
	return 8 << (3 - msz), 8 << (3 - esz), true
}

// readable says whether the n bytes at va can be read.
func (s *Interpreter) readable(va, n uint64) bool {
	return s.UserPage(va, accRead) != nil && s.UserPage(va+n-1, accRead) != nil
}

// zLoadContiguous loads nreg registers from Zt on, of elements of eb bits
// with mb bits of each in memory, as structures of nreg elements from va:
// the active ones, and zeros for the others.
func (s *Interpreter) zLoadContiguous(t uint32, pg uint16, va uint64, mb, eb uint32, signed bool, nreg, kind int) bool {
	size := uint64(mb / 8)
	var regs [4]vec
	var home uint64 // the page of the first active element
	first := true
loop:
	for e := range lanes(eb) {
		if !active(pg, e, eb) {
			continue
		}
		for r := range nreg {
			a := va + uint64(e*nreg+r)*size
			ok := true
			switch {
			case kind == ldNormal, kind == ldFirst && first:
			case first:
				ok = s.readable(a, size)
			default:
				ok = a>>12 == home && (a+size-1)>>12 == home
			}
			if !ok {
				s.r.ffr &= predBit(e, eb) - 1
				break loop
			}
			x, ok := s.load(a, int(size))
			if !ok {
				return true
			}
			regs[r].put(e, eb, ext(x, mb, signed))
			if first {
				home, first = a>>12, false
			}
		}
	}
	for r := range nreg {
		s.r.v[(t+uint32(r))%32] = regs[r]
	}
	return true
}

// zStoreContiguous stores the active elements of nreg registers from Zt
// on, the low mb bits of each of eb, as structures of nreg elements at va.
func (s *Interpreter) zStoreContiguous(t uint32, pg uint16, va uint64, mb, eb uint32, nreg int) bool {
	size := uint64(mb / 8)
	return s.zStoreEach(pg, eb, func(e int, store bool) bool {
		for r := range nreg {
			a := va + uint64(e*nreg+r)*size
			if !store {
				if _, _, ok := s.span(a, int(size), accWrite); !ok {
					return false
				}
			} else {
				s.store(a, int(size), s.r.v[(t+uint32(r))%32].get(e, eb))
			}
		}
		return true
	})
}

// zStoreEach runs each for the active elements, first to probe what it
// stores and then, if nothing faulted, to store it.
func (s *Interpreter) zStoreEach(pg uint16, eb uint32, each func(e int, store bool) bool) bool {
	for _, store := range []bool{false, true} {
		for e := range lanes(eb) {
			if active(pg, e, eb) && !each(e, store) {
				return true
			}
		}
	}
	return true
}

// zScattered loads or stores the active elements of Zt, of eb bits with mb
// in memory, each at the address that addr gives for it. A load of the
// first fault (ff) faults at the first active element alone.
func (s *Interpreter) zScattered(t uint32, pg uint16, eb, mb uint32, signed, store, ff bool, addr func(e int) uint64) bool {
	size := int(mb / 8)
	if store {
		z := s.r.v[t]
		return s.zStoreEach(pg, eb, func(e int, store bool) bool {
			if !store {
				_, _, ok := s.span(addr(e), size, accWrite)
				return ok
			}
			return s.store(addr(e), size, z.get(e, eb))
		})
	}
	var r vec
	first := true
	for e := range lanes(eb) {
		if !active(pg, e, eb) {
			continue
		}
		a := addr(e)
		if ff && !first && (a&0xfff+uint64(size) > 0x1000 || s.UserPage(a, accRead) == nil) {
			s.r.ffr &= predBit(e, eb) - 1
			break
		}
		x, ok := s.load(a, size)
		if !ok {
			return true
		}
		r.put(e, eb, ext(x, mb, signed))
		first = false
	}
	s.r.v[t] = r
	return true
}

// zTransfer runs LDR and STR of a vector, by bits 15:13 010, and of a
// predicate, by 000: at Xn|SP plus imm9 times its size.
func (s *Interpreter) zTransfer(i uint32, store bool) bool {
	op := i >> 13 & 7
	if op != 0 && op != 2 || op == 0 && i>>4&1 != 0 {
		return false
	}
	var buf [16]byte
	n := 2
	if op == 2 {
		n = 16
	}
	va := s.xsp(Rn(i)) + Sextend(uint64(i>>16&63<<3|i>>10&7), 9)*uint64(n)
	switch {
	case op == 2 && store:
		s.write(va, s.r.v[Rd(i)][:])
	case op == 2:
		if s.read(va, buf[:]) {
			s.r.v[Rd(i)] = vec(buf)
		}
	case store:
		le.PutUint16(buf[:], s.r.p[i&15])
		s.write(va, buf[:2])
	default:
		if s.read(va, buf[:2]) {
			s.r.p[i&15] = le.Uint16(buf[:])
		}
	}
	return true
}

// zLoadReplicate runs LD1R*: one element at Xn|SP plus imm6 times its
// size, in the active elements, if there are any.
func (s *Interpreter) zLoadReplicate(i uint32) bool {
	mb, eb, signed := dtype(i>>21&12 | i>>13&3)
	pg := s.r.p[i>>10&7]
	var r vec
	if pg&predMask(eb) != 0 {
		x, ok := s.load(s.xsp(Rn(i))+uint64(i>>16&63)*uint64(mb/8), int(mb/8))
		if !ok {
			return true
		}
		x = ext(x, mb, signed)
		for e := range lanes(eb) {
			if active(pg, e, eb) {
				r.put(e, eb, x)
			}
		}
	}
	s.r.v[Rd(i)] = r
	return true
}

// prefetch says whether a prefetch of SVE is allocated: bit 4 of all of
// them is clear. It does nothing.
func prefetch(i uint32) bool { return i>>4&1 == 0 }

// zLoad runs the contiguous loads: LD1*, LDFF1*, LDNF1*, LDNT1*, LD2* to
// LD4* and LD1RQ*, which at 128 bits loads as LD1 does.
func (s *Interpreter) zLoad(i uint32) bool {
	t, rm, pg := Rd(i), Rm(i), s.r.p[i>>10&7]
	mb, eb, signed := dtype(i >> 21 & 15)
	msz, nreg, op := i>>23&3, int(i>>21&3)+1, i>>13&7
	base, imm := s.xsp(Rn(i)), Sextend(uint64(i>>16&15), 4)
	kind := ldNormal
	switch op {
	case 2, 3: // LD1, LDFF1 of scalar plus scalar: Rm is XZR to LDFF1 alone
		if op == 3 {
			kind = ldFirst
		} else if rm == 31 {
			return false
		}
		return s.zLoadContiguous(t, pg, base+s.x(rm)*uint64(mb/8), mb, eb, signed, 1, kind)
	case 5: // LD1, LDNF1 of scalar plus immediate
		if i>>20&1 != 0 {
			kind = ldNone
		}
		return s.zLoadContiguous(t, pg, base+imm*uint64(lanes(eb))*uint64(mb/8), mb, eb, signed, 1, kind)
	case 6, 7, 0, 1: // LDNT1 and LD2 to LD4, LD1RQ: of scalar plus scalar, of scalar plus immediate
		eb = 8 << msz
		if op < 2 && nreg != 1 { // LD1RO
			return false
		}
		va := base + s.x(rm)<<msz
		switch {
		case op&1 != 0 && i>>20&1 != 0:
			return false
		case op&1 != 0:
			va = base + imm*uint64(lanes(eb)*nreg)<<msz
		case rm == 31:
			return false
		}
		return s.zLoadContiguous(t, pg, va, eb, eb, false, nreg, ldNormal)
	}
	return false
}

// zGather32 runs the loads of words: the gathers of scalar plus 32-bit
// offsets and of vector plus immediate, LD1R*, LDR, and the prefetches of
// this group.
func (s *Interpreter) zGather32(i uint32) bool {
	msz, xs, scale, u := i>>23&3, i>>22&1, i>>21&1, i>>14&1
	switch {
	case msz == 3 && xs == 0 && i>>15&1 == 0: // LDR
		return s.zTransfer(i, false)
	case xs == 1 && i>>15&1 != 0: // LD1R*
		return s.zLoadReplicate(i)
	case msz == 3 && i>>15&1 == 0: // PRF* of scalar plus immediate
		return prefetch(i)
	case i>>15&1 != 0 && scale == 1: // of vector plus immediate
		if msz == 3 || msz == 2 && u == 0 {
			return false
		}
		z := s.r.v[Rn(i)]
		off := uint64(i>>16&31) << msz
		return s.zGather(i, 32, msz, func(e int) uint64 { return z.get(e, 32) + off })
	case i>>15&1 != 0: // PRF* of scalar plus scalar, of vector plus immediate
		op := i >> 13 & 3
		return (op == 3 || op == 2 && Rm(i) != 31) && prefetch(i)
	case msz == 0 && scale == 1: // PRF* of scalar plus 32-bit offsets
		return prefetch(i)
	case msz == 2 && u == 0:
		return false
	}
	base, m := s.xsp(Rn(i)), s.r.v[Rm(i)]
	return s.zGather(i, 32, msz, func(e int) uint64 { return base + ext(m.get(e, 32), 32, xs == 1)<<(scale*msz) })
}

// zGather64 runs the gathers of doublewords: of scalar plus 32-bit or
// 64-bit offsets and of vector plus immediate, and the prefetches of this
// group.
func (s *Interpreter) zGather64(i uint32) bool {
	msz, xs, scale, u := i>>23&3, i>>22&1, i>>21&1, i>>14&1
	base, m := s.xsp(Rn(i)), s.r.v[Rm(i)]
	var addr func(e int) uint64
	switch {
	case i>>15&1 != 0 && xs == 0 && scale == 1: // of vector plus immediate
		z, off := s.r.v[Rn(i)], uint64(i>>16&31)<<msz
		addr = func(e int) uint64 { return z.get(e, 64) + off }
	case i>>15&1 != 0 && xs == 0: // PRF* of vector plus immediate
		return i>>13&3 == 3 && prefetch(i)
	case msz == 0 && scale == 1: // PRF* of scalar plus offsets
		return prefetch(i)
	case i>>15&1 != 0: // of scalar plus 64-bit offsets
		addr = func(e int) uint64 { return base + m.get(e, 64)<<(scale*msz) }
	default: // of scalar plus 32-bit offsets, unpacked
		addr = func(e int) uint64 { return base + ext(m.get(e, 64)&0xffffffff, 32, xs == 1)<<(scale*msz) }
	}
	if msz == 3 && u == 0 {
		return false
	}
	return s.zGather(i, 64, msz, addr)
}

// zGather loads Zt of elements of eb bits, with 8<<msz in memory, and
// extended as U (bit 14) says, from the addresses that addr gives. Bit 13
// says that it is LDFF1.
func (s *Interpreter) zGather(i, eb, msz uint32, addr func(e int) uint64) bool {
	return s.zScattered(Rd(i), s.r.p[i>>10&7], eb, 8<<msz, i>>14&1 == 0, false, i>>13&1 != 0, addr)
}

// zStore runs the stores: ST1*, STNT1*, ST2* to ST4*, the scatters, and
// STR.
func (s *Interpreter) zStore(i uint32) bool {
	t, rm, pg := Rd(i), Rm(i), s.r.p[i>>10&7]
	msz, sz, op := i>>23&3, i>>21&3, i>>13&7
	base, imm := s.xsp(Rn(i)), Sextend(uint64(i>>16&15), 4)
	mb := uint32(8) << msz
	switch op {
	case 0: // STR of a predicate
		return i>>22&7 == 6 && s.zTransfer(i, true)
	case 2, 7: // ST1 of scalar plus scalar, STR of a vector; ST1, STNT1 and ST2 to ST4 of scalar plus immediate
		switch {
		case op == 2 && i>>22&7 == 6:
			return s.zTransfer(i, true)
		case op == 7 && i>>20&1 != 0: // STNT1, ST2 to ST4
			nreg := int(sz) + 1
			return s.zStoreContiguous(t, pg, base+imm*uint64(lanes(mb)*nreg)<<msz, mb, mb, nreg)
		case sz < msz:
			return false
		case op == 7:
			eb := uint32(8) << sz
			return s.zStoreContiguous(t, pg, base+imm*uint64(lanes(eb))<<msz, mb, eb, 1)
		case rm == 31:
			return false
		}
		return s.zStoreContiguous(t, pg, base+s.x(rm)<<msz, mb, 8<<sz, 1)
	case 3: // STNT1, ST2 to ST4 of scalar plus scalar
		if rm == 31 {
			return false
		}
		return s.zStoreContiguous(t, pg, base+s.x(rm)<<msz, mb, mb, int(sz)+1)
	case 4, 6: // of scalar plus 32-bit offsets: unpacked in doublewords (bit 22 clear), or words; scaled by bit 21
		xs, scale := op == 6, sz&1
		m := s.r.v[rm]
		if sz >= 2 { // of words
			if msz == 3 || msz == 0 && scale == 1 {
				return false
			}
			return s.zScattered(t, pg, 32, mb, false, true, false, func(e int) uint64 {
				return base + ext(m.get(e, 32), 32, xs)<<(scale*msz)
			})
		}
		if msz == 0 && scale == 1 {
			return false
		}
		return s.zScattered(t, pg, 64, mb, false, true, false, func(e int) uint64 {
			return base + ext(m.get(e, 64)&0xffffffff, 32, xs)<<(scale*msz)
		})
	case 5: // of scalar plus 64-bit offsets, scaled by bit 21; of vector plus immediate, of doublewords or of words
		z, off := s.r.v[Rn(i)], uint64(i>>16&31)<<msz
		m := s.r.v[rm]
		switch sz {
		case 0, 1:
			if msz == 0 && sz == 1 {
				return false
			}
			return s.zScattered(t, pg, 64, mb, false, true, false, func(e int) uint64 { return base + m.get(e, 64)<<(sz*msz) })
		case 2:
			return s.zScattered(t, pg, 64, mb, false, true, false, func(e int) uint64 { return z.get(e, 64) + off })
		}
		if msz == 3 {
			return false
		}
		return s.zScattered(t, pg, 32, mb, false, true, false, func(e int) uint64 { return z.get(e, 32) + off })
	}
	return false
}
