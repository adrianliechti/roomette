package a64

import (
	"github.com/adrianliechti/roomette/internal/host"
	"github.com/adrianliechti/roomette/internal/mmu"
)

// loadStore runs the loads and stores.
func (s *Interpreter) loadStore(i uint32) bool {
	switch {
	case i&0xbfbf0000 == 0x0c000000, i&0xbfa00000 == 0x0c800000:
		return s.structures(i)
	case i&0xbf9f0000 == 0x0d000000, i&0xbf800000 == 0x0d800000:
		return s.structure(i)
	case i&0x3f000000 == 0x08000000:
		return s.exclusiveOrdered(i)
	case i&0x3f200c00 == 0x19000000:
		return s.rcpcUnscaled(i)
	case i&0x3b000000 == 0x18000000:
		return s.literal(i)
	case i&0x38000000 == 0x28000000:
		return s.pair(i)
	case i&0x3b000000 == 0x38000000:
		switch {
		case i>>21&1 == 0:
			return s.imm9(i)
		case i>>10&3 == 0:
			return s.atomic(i)
		case i>>10&3 == 2:
			return s.registerOffset(i)
		default:
			return s.ldra(i)
		}
	case i&0x3b000000 == 0x39000000:
		return s.unsignedOffset(i)
	}
	return false // memory tags, FEAT_MOPS and the unallocated ones
}

// A transfer is how one register goes to or from memory.
type transfer struct {
	size     int  // bytes in memory
	load     bool // to the register
	sign     bool // sign-extended
	wide     bool // to X rather than W, for a sign-extended load
	vec      bool // a V register
	prefetch bool // PRFM, which does nothing
}

// registerTransfer decodes size, V and opc of the loads and stores of one
// register. prefetch says whether the form has PRFM.
func registerTransfer(i uint32, prefetch bool) (t transfer, ok bool) {
	size, opc := i>>30, i>>22&3
	if i>>26&1 != 0 {
		if opc >= 2 {
			if size != 0 {
				return t, false
			}
			return transfer{size: 16, load: opc == 3, vec: true}, true
		}
		return transfer{size: 1 << size, load: opc == 1, vec: true}, true
	}
	t.size = 1 << size
	switch opc {
	case 0:
	case 1:
		t.load = true
	case 2:
		if size == 3 {
			return transfer{prefetch: true}, prefetch
		}
		t.load, t.sign, t.wide = true, true, true
	case 3:
		if size >= 2 {
			return t, false
		}
		t.load, t.sign = true, true
	}
	return t, true
}

// move transfers register r at va.
func (s *Interpreter) move(t transfer, r uint32, va uint64) bool {
	switch {
	case t.prefetch:
		return true
	case t.vec:
		if t.load {
			var b [16]byte
			if !s.read(va, b[:t.size]) {
				return false
			}
			s.r.v[r] = b
			return true
		}
		return s.write(va, s.r.v[r][:t.size])
	case t.load:
		v, ok := s.load(va, t.size)
		if !ok {
			return false
		}
		if t.sign {
			v = Sextend(v, uint(8*t.size))
			if !t.wide {
				v = uint64(uint32(v))
			}
		}
		s.setX(r, v)
		return true
	}
	return s.store(va, t.size, s.x(r))
}

// imm9 runs the forms with a signed 9-bit offset: unscaled, post-indexed,
// unprivileged and pre-indexed.
func (s *Interpreter) imm9(i uint32) bool {
	mode := i >> 10 & 3
	t, ok := registerTransfer(i, mode == 0)
	if !ok || mode == 2 && t.vec {
		return false
	}
	n, r := Rn(i), Rd(i)
	base := s.xsp(n)
	off := Sextend(uint64(i>>12&0x1ff), 9)
	va := base + off
	if mode == 1 {
		va = base
	}
	if !s.move(t, r, va) {
		return true
	}
	if mode&1 != 0 && !(t.load && !t.vec && n == r && n != 31) {
		s.setXSP(n, base+off)
	}
	return true
}

// unsignedOffset runs the forms with an unsigned 12-bit offset, scaled.
func (s *Interpreter) unsignedOffset(i uint32) bool {
	t, ok := registerTransfer(i, true)
	if !ok {
		return false
	}
	scale := i >> 30
	if t.size == 16 {
		scale = 4
	}
	va := s.xsp(Rn(i)) + uint64(i>>10&0xfff)<<scale
	s.move(t, Rd(i), va)
	return true
}

// registerOffset runs the forms with a register offset, extended and
// scaled.
func (s *Interpreter) registerOffset(i uint32) bool {
	t, ok := registerTransfer(i, true)
	option := i >> 13 & 7
	if !ok || option&2 == 0 {
		return false
	}
	shift := uint32(0)
	if i>>12&1 != 0 {
		shift = i >> 30
		if t.size == 16 {
			shift = 4
		}
	}
	va := s.xsp(Rn(i)) + s.extended(Rm(i), option, shift)
	s.move(t, Rd(i), va)
	return true
}

// literal runs LDR (literal), LDRSW (literal) and PRFM (literal).
func (s *Interpreter) literal(i uint32) bool {
	opc := i >> 30
	va := s.pc + Sextend(uint64(i>>5&0x7ffff)<<2, 21)
	var t transfer
	if i>>26&1 != 0 {
		if opc == 3 {
			return false
		}
		t = transfer{size: 4 << opc, load: true, vec: true}
	} else {
		switch opc {
		case 0, 1:
			t = transfer{size: 4 << opc, load: true}
		case 2:
			t = transfer{size: 4, load: true, sign: true, wide: true}
		case 3:
			return true // PRFM
		}
	}
	s.move(t, Rd(i), va)
	return true
}

// pair runs LDP, STP, LDPSW, LDNP and STNP.
func (s *Interpreter) pair(i uint32) bool {
	opc, vec, mode, load := i>>30, i>>26&1 != 0, i>>23&3, i>>22&1 != 0
	var t transfer
	switch {
	case vec && opc < 3:
		t = transfer{size: 4 << opc, load: load, vec: true}
	case !vec && opc == 0, !vec && opc == 2:
		t = transfer{size: 4 << (opc >> 1), load: load}
	case !vec && opc == 1 && load && mode != 0: // LDPSW
		t = transfer{size: 4, load: true, sign: true, wide: true}
	default: // STGP and the unallocated ones
		return false
	}
	n, r1, r2 := Rn(i), Rd(i), Ra(i)
	base := s.xsp(n)
	off := Sextend(uint64(i>>15&0x7f), 7) * uint64(t.size)
	va := base + off
	if mode == 1 {
		va = base
	}
	size := t.size
	access := uint32(accWrite)
	if load {
		access = accRead
	}
	a, b, ok := s.span(va, 2*size, access)
	if !ok {
		return true
	}
	var buf [32]byte
	if load {
		mmu.Copy(buf[mmu.Copy(buf[:], a):], b)
		for k, r := range [2]uint32{r1, r2} {
			el := buf[k*size:][:size]
			if vec {
				var v [16]byte
				copy(v[:], el)
				s.r.v[r] = v
				continue
			}
			var b8 [8]byte
			copy(b8[:], el)
			x := le.Uint64(b8[:])
			if t.sign {
				x = Sextend(x, 32)
			}
			s.setX(r, x)
		}
	} else {
		for k, r := range [2]uint32{r1, r2} {
			if vec {
				copy(buf[k*size:], s.r.v[r][:size])
			} else {
				var b8 [8]byte
				le.PutUint64(b8[:], s.x(r))
				copy(buf[k*size:], b8[:size])
			}
		}
		mmu.Copy(b, buf[mmu.Copy(a, buf[:2*size]):2*size])
	}
	if mode&1 != 0 && !(load && !vec && n != 31 && (n == r1 || n == r2)) {
		s.setXSP(n, base+off)
	}
	return true
}

// exclusiveOrdered runs the exclusive loads and stores, the ordered ones
// (load-acquire and store-release) and compare and swap.
func (s *Interpreter) exclusiveOrdered(i uint32) bool {
	size, o2, l, o1, o0 := i>>30, i>>23&1, i>>22&1 != 0, i>>21&1, i>>15&1
	bytes := 1 << size
	n, t, st, t2 := Rn(i), Rd(i), Rm(i), Ra(i)
	va := untag(s.xsp(n)) // the monitor's key keeps the size in the top byte
	switch {
	case o2 == 0 && o1 == 0: // STXR, STLXR, LDXR, LDAXR
		return s.exclusive1(va, bytes, l, t, st)
	case o2 == 0 && size >= 2: // STXP, STLXP, LDXP, LDAXP
		return s.exclusive2(va, 1<<size, l, t, t2, st)
	case t2 != 31: // compare and swap and the ordered ones have Rt2 all ones
		return false
	case o2 == 0: // CASP, CASPA, CASPL, CASPAL
		if !s.has(IsaLSE) || st&1 != 0 || t&1 != 0 {
			return false
		}
		return s.compareSwapPair(va, 4<<size, st, t)
	case o1 == 0: // STLR, LDAR; STLLR and LDLAR need FEAT_LOR
		if o0 == 0 || st != 31 {
			return false
		}
		if s.misaligned(va, bytes) {
			s.misalign(va)
			return true
		}
		s.ordered(va, bytes, l, t)
		return true
	default: // CAS, CASA, CASL, CASAL
		if !s.has(IsaLSE) {
			return false
		}
		return s.compareSwap(va, bytes, st, t)
	}
}

// The guest's atomic instructions change memory through Update, in one step
// as the kernel's other CPUs and the guest's see it. A store exclusive of a
// guest with several CPUs (Share) is a compare and exchange with what the
// load exclusive read: the monitor's key says that it is the same access,
// and the memory that nothing else was stored there since, or the same
// again. With one CPU the key alone decides, as nothing else stores.

// exclusive1 runs a load or store exclusive of one register of bytes. Its
// alignment is that of the other single-copy atomic accesses, as on an
// Apple M4 (TestLSE2Linux).
func (s *Interpreter) exclusive1(va uint64, bytes int, load bool, t, status uint32) bool {
	if s.misaligned(va, bytes) {
		s.misalign(va)
		return true
	}
	key := ExclKey(va, uint8(bytes))
	monitor := s.exclusive()
	if load {
		v, ok := s.load(va, bytes)
		if !ok {
			return true
		}
		*monitor, s.was()[0] = key, v
		s.setX(t, v)
		return true
	}
	// The monitor decides before the address is looked at: a store that
	// fails needs no page that may be written.
	if *monitor != key {
		*monitor = noPage
		s.setX(status, 1)
		return true
	}
	a, b, ok := s.span(va, bytes, accWrite)
	if !ok {
		return true
	}
	was, same := s.was()[0], true
	s.mem.Update(a, b, func(old uint64) (uint64, bool) {
		same = old == was || !s.shared
		return s.x(t), same
	})
	*monitor = noPage
	s.setX(status, flag(!same))
	return true
}

// flag is 1 for true.
func flag(b bool) uint64 {
	if b {
		return 1
	}
	return 0
}

// exclusive2 runs a load or store exclusive of a pair of registers of el
// bytes each.
func (s *Interpreter) exclusive2(va uint64, el int, load bool, t, t2, status uint32) bool {
	total := 2 * el
	if s.misaligned(va, total) {
		s.misalign(va)
		return true
	}
	key := ExclKey(va, uint8(total))
	if total == 16 {
		key = va | 4<<60
	}
	monitor := s.exclusive()
	if load {
		var b [16]byte
		if !s.read(va, b[:total]) {
			return true
		}
		*monitor = key
		lo, hi := le.Uint64(b[:]), le.Uint64(b[8:])
		*s.was() = [2]uint64{lo, hi}
		if el == 4 {
			lo, hi = uint64(uint32(lo)), lo>>32
		}
		s.setX(t, lo)
		s.setX(t2, hi)
		return true
	}
	if *monitor != key {
		*monitor = noPage
		s.setX(status, 1)
		return true
	}
	a, b, ok := s.span(va, total, accWrite)
	if !ok {
		return true
	}
	was, same := *s.was(), true
	if el == 4 {
		s.mem.Update(a, b, func(old uint64) (uint64, bool) {
			same = old == was[0] || !s.shared
			return s.w(t) | s.w(t2)<<32, same
		})
	} else {
		// Sixteen bytes, which the host has no access for.
		s.mem.Alone(func() {
			var buf [16]byte
			mmu.Copy(buf[mmu.Copy(buf[:], a):], b)
			if same = le.Uint64(buf[:]) == was[0] && le.Uint64(buf[8:]) == was[1] || !s.shared; same {
				le.PutUint64(buf[:], s.x(t))
				le.PutUint64(buf[8:], s.x(t2))
				mmu.Copy(b, buf[mmu.Copy(a, buf[:]):])
			}
		})
	}
	*monitor = noPage
	s.setX(status, flag(!same))
	return true
}

// compareSwap runs CAS: if the bytes at va equal Rs, Rt goes there. Rs gets
// what was there. The page has to allow a write either way.
func (s *Interpreter) compareSwap(va uint64, bytes int, rs, rt uint32) bool {
	if s.misaligned(va, bytes) {
		s.misalign(va)
		return true
	}
	a, b, ok := s.span(va, bytes, accWrite)
	if !ok {
		return true
	}
	expect := s.x(rs) & Ones(uint32(8*bytes))
	s.setX(rs, s.mem.Update(a, b, func(old uint64) (uint64, bool) { return s.x(rt), old == expect }))
	return true
}

// compareSwapPair runs CASP: the pair Rs, Rs+1 against the bytes at va,
// each of el bytes; if they are equal, Rt, Rt+1 go there.
func (s *Interpreter) compareSwapPair(va uint64, el int, rs, rt uint32) bool {
	total := 2 * el
	if s.misaligned(va, total) {
		s.misalign(va)
		return true
	}
	a, b, ok := s.span(va, total, accWrite)
	if !ok {
		return true
	}
	if el == 4 {
		expect := s.w(rs) | s.w(rs+1)<<32
		old := s.mem.Update(a, b, func(old uint64) (uint64, bool) { return s.w(rt) | s.w(rt+1)<<32, old == expect })
		s.setX(rs, uint64(uint32(old)))
		s.setX(rs+1, old>>32)
		return true
	}
	// Sixteen bytes, which the host has no access for.
	s.mem.Alone(func() {
		var buf [16]byte
		mmu.Copy(buf[mmu.Copy(buf[:], a):], b)
		old0, old1 := le.Uint64(buf[:]), le.Uint64(buf[8:])
		if old0 == s.x(rs) && old1 == s.x(rs+1) {
			le.PutUint64(buf[:], s.x(rt))
			le.PutUint64(buf[8:], s.x(rt+1))
			mmu.Copy(b, buf[mmu.Copy(a, buf[:]):])
		}
		s.setX(rs, old0)
		s.setX(rs+1, old1)
	})
	return true
}

// ordered runs a load that acquires or a store that releases, of bytes: for
// a guest with several CPUs, an access after which the CPU has seen what
// the others stored before, and they what it did.
func (s *Interpreter) ordered(va uint64, bytes int, load bool, t uint32) {
	if s.shared && va&uint64(bytes-1) == 0 {
		access := uint32(accWrite)
		if load {
			access = accRead
		}
		if a, _, ok := s.span(va, bytes, access); ok {
			if load {
				s.setX(t, mmu.Load(&a[0], bytes))
			} else {
				mmu.Store(&a[0], bytes, s.x(t))
			}
		}
		return
	}
	s.move(transfer{size: bytes, load: load}, t, va)
}

// atomic runs the atomic memory operations of FEAT_LSE, SWP, and LDAPR of
// FEAT_LRCPC.
func (s *Interpreter) atomic(i uint32) bool {
	if i>>26&1 != 0 {
		return false
	}
	bytes := 1 << (i >> 30)
	o3, opc := i>>15&1, i>>12&7
	n, rs, rt := Rn(i), Rm(i), Rd(i)
	va := s.xsp(n)
	if o3 == 1 && opc == 4 { // LDAPR, LDAPRH, LDAPRB
		if i>>22&3 != 2 || !s.has(IsaLRCPC) {
			return false
		}
		if s.misaligned(va, bytes) {
			s.misalign(va)
			return true
		}
		s.ordered(va, bytes, true, rt)
		return true
	}
	if !s.has(IsaLSE) || o3 == 1 && opc != 0 {
		return false
	}
	if s.misaligned(va, bytes) {
		s.misalign(va)
		return true
	}
	a, b, ok := s.span(va, bytes, accWrite)
	if !ok {
		return true
	}
	w := uint32(8 * bytes)
	x := s.x(rs) & Ones(w)
	s.setX(rt, s.mem.Update(a, b, func(old uint64) (r uint64, store bool) {
		switch {
		case o3 == 1: // SWP
			r = x
		case opc == 0: // LDADD
			r = old + x
		case opc == 1: // LDCLR
			r = old &^ x
		case opc == 2: // LDEOR
			r = old ^ x
		case opc == 3: // LDSET
			r = old | x
		case opc == 4, opc == 5: // LDSMAX, LDSMIN
			r = old
			if (int64(Sextend(x, uint(w))) > int64(Sextend(old, uint(w)))) == (opc == 4) {
				r = x
			}
		default: // LDUMAX, LDUMIN
			r = old
			if (x > old) == (opc == 6) {
				r = x
			}
		}
		return r, true
	}))
	return true
}

// rcpcUnscaled runs LDAPUR and STLUR of FEAT_LRCPC2.
func (s *Interpreter) rcpcUnscaled(i uint32) bool {
	if _, ok := RcpcWord(i); !ok || !s.has(IsaLRCPC2) {
		return false
	}
	size, opc := i>>30, i>>22&3
	t := transfer{size: 1 << size, load: opc != 0, sign: opc >= 2, wide: opc == 2}
	va := s.xsp(Rn(i)) + Sextend(uint64(i>>12&0x1ff), 9)
	if s.misaligned(va, t.size) {
		s.misalign(va)
		return true
	}
	// Among several CPUs, between full barriers: what is before a store
	// that releases is in memory before it, and it before a load that
	// acquires after it; nothing after a load passes it.
	if s.shared {
		host.Fence()
		defer host.Fence()
	}
	s.move(t, Rd(i), va)
	return true
}

// ldra runs LDRAA and LDRAB: a load of a doubleword from the authenticated
// base (with a data key and a modifier of zero) plus the offset, which the
// pre-indexed form writes back.
func (s *Interpreter) ldra(i uint32) bool {
	if i>>30 != 3 || i>>26&1 != 0 || !s.has(IsaPAuth) {
		return false
	}
	n, t := Rn(i), Rd(i)
	va := auth(s.xsp(n), true, i>>23&1 != 0) + uint64(ldraOffset(i))
	v, ok := s.load(va, 8)
	if !ok {
		return true
	}
	s.setX(t, v)
	if i>>11&1 != 0 && (n != t || n == 31) {
		s.setXSP(n, va)
	}
	return true
}

// structures runs LD1 to LD4 and ST1 to ST4 of multiple structures.
func (s *Interpreter) structures(i uint32) bool {
	q, load, size := i>>30&1, i>>22&1 != 0, i>>10&3
	var rpt, selem int
	switch i >> 12 & 15 {
	case 0:
		rpt, selem = 1, 4
	case 2:
		rpt, selem = 4, 1
	case 4:
		rpt, selem = 1, 3
	case 6:
		rpt, selem = 3, 1
	case 7:
		rpt, selem = 1, 1
	case 8:
		rpt, selem = 1, 2
	case 10:
		rpt, selem = 2, 1
	default:
		return false
	}
	if size == 3 && q == 0 && selem != 1 {
		return false
	}
	ebytes := 1 << size
	elements := 8 << q / ebytes
	total := rpt * selem * elements * ebytes
	va := s.xsp(Rn(i))
	access := uint32(accWrite)
	if load {
		access = accRead
	}
	a, b, ok := s.span(va, total, access)
	if !ok {
		return true
	}
	var buf [64]byte
	t := Rd(i)
	if load {
		mmu.Copy(buf[mmu.Copy(buf[:], a):], b)
		var regs [4][16]byte // the registers as they are loaded; Q 0 clears the top
		at := 0
		for r := range rpt {
			for e := range elements {
				for k := range selem {
					copy(regs[r+k][e*ebytes:][:ebytes], buf[at:at+ebytes])
					at += ebytes
				}
			}
		}
		for r := range rpt * selem {
			s.r.v[(t+uint32(r))%32] = regs[r]
		}
	} else {
		at := 0
		for r := range rpt {
			for e := range elements {
				for k := range selem {
					v := &s.r.v[(t+uint32(r+k))%32]
					copy(buf[at:at+ebytes], v[e*ebytes:][:ebytes])
					at += ebytes
				}
			}
		}
		mmu.Copy(b, buf[mmu.Copy(a, buf[:total]):total])
	}
	s.postIndex(i, va, total)
	return true
}

// postIndex writes back the base of a post-indexed structure instruction:
// plus Rm, or plus the bytes transferred where Rm is 31.
func (s *Interpreter) postIndex(i uint32, va uint64, total int) {
	if i>>23&1 == 0 {
		return
	}
	off := uint64(total)
	if m := Rm(i); m != 31 {
		off = s.x(m)
	}
	s.setXSP(Rn(i), va+off)
}

// structure runs LD1 to LD4 and ST1 to ST4 of a single structure, and LD1R
// to LD4R.
func (s *Interpreter) structure(i uint32) bool {
	q, load, size, sbit := i>>30&1, i>>22&1 != 0, i>>10&3, i>>12&1
	selem := int(i>>13&1<<1|i>>21&1) + 1
	scale := i >> 14 & 3
	var index int
	replicate := false
	switch scale {
	case 0:
		index = int(q<<3 | sbit<<2 | size)
	case 1:
		if size&1 != 0 {
			return false
		}
		index = int(q<<2 | sbit<<1 | size>>1)
	case 2:
		switch {
		case size&2 != 0:
			return false
		case size == 0:
			index = int(q<<1 | sbit)
		case sbit == 0:
			scale, index = 3, int(q)
		default:
			return false
		}
	case 3:
		if !load || sbit != 0 {
			return false
		}
		scale, replicate = size, true
	}
	ebytes := 1 << scale
	total := selem * ebytes
	va := s.xsp(Rn(i))
	access := uint32(accWrite)
	if load {
		access = accRead
	}
	a, b, ok := s.span(va, total, access)
	if !ok {
		return true
	}
	var buf [32]byte
	t := Rd(i)
	if load {
		mmu.Copy(buf[mmu.Copy(buf[:], a):], b)
		for k := range selem {
			v := &s.r.v[(t+uint32(k))%32]
			el := buf[k*ebytes:][:ebytes]
			if replicate {
				var r [16]byte
				for e := 0; e < 8<<q; e += ebytes {
					copy(r[e:], el)
				}
				*v = r
			} else {
				copy(v[index*ebytes:], el)
			}
		}
	} else {
		for k := range selem {
			v := &s.r.v[(t+uint32(k))%32]
			copy(buf[k*ebytes:], v[index*ebytes:][:ebytes])
		}
		mmu.Copy(b, buf[mmu.Copy(a, buf[:total]):total])
	}
	s.postIndex(i, va, total)
	return true
}
