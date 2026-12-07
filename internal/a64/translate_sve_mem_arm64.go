package a64

import "math/bits"

// SVE's contiguous loads and stores, through the table as the others go.
// The vector is one access of 16 bytes or fewer: a load reads the inactive
// elements too and clears them after, which is as good as not reading them
// in a page that the guest may read; a store writes all of them at once if
// all are active, else the active ones one by one. An access that misses
// the table goes to the reference if it may reach into the next page or if
// its first element is not active; else the engine fills the table, or
// delivers the fault of the first element, from the plain load or store of
// that element that the miss names, and the instruction runs again.

// An addrFn emits code that leaves the guest address of an access in a
// host register, dst or the guest register that is the address as it is.
// It uses rT2 too, never rT1.
type addrFn func(dst uint32) uint32

// sveAddr is the address Xn|SP plus Xm (XZR for 31) shifted by sh, if
// regoff, or plus off.
func (t *translator) sveAddr(n, m, sh uint32, off int64, regoff bool) addrFn {
	return func(dst uint32) uint32 {
		b := uint32(rSP)
		if n != 31 {
			b = t.getReg(uint8(n), dst)
		}
		switch {
		case regoff && m != 31:
			x := t.getReg(uint8(m), rT2)
			t.emit(0x8b000000 | x<<16 | sh<<10 | b<<5 | dst) // add dst, b, x, lsl #sh
			return dst
		case off != 0:
			t.addImm(dst, b, off)
			return dst
		}
		return b
	}
}

// sveCheck looks up the guest address in src for an access of size bytes,
// as check does, and leaves the difference to the host's address in rT1.
// miss makes the stub for an address that is not in the table, which goes
// back to back with rT1 set if it finds the access in the table after all.
func (t *translator) sveCheck(src uint32, size int, write bool, miss func(back int)) {
	t.emit(0x92740000 | (tlbBits-1)<<10 | src<<5 | rT1) // and x17, src, #(tlbSize-1)<<12
	last := src
	if size > 1 {
		t.addImm(rT0, src, int64(size-1))
		last = rT0
	}
	t.emit(0x8b401c00 | rT1<<16 | rSt<<5 | rT1) // add x17, x27, x17, lsr #7
	t.ldpX(rT2, rT1, rT1, tlbHalf(write))
	t.emit(0xca400000 | last<<16 | 12<<10 | rT2<<5 | rT2) // eor x26, x26, last, lsr #12
	branch := t.cbnz(rT2)
	back := t.pos()
	t.late = append(t.late, late{kind: lateCode, branch: branch, code: func() { miss(back) }})
}

// tlbHalf is where in an entry of the table of pages the half for reads or
// for writes is.
func tlbHalf(write bool) int64 {
	if write {
		return 16
	}
	return 0
}

// lookup emits the search of the table for the page of the guest address
// in reg, and the branch that a miss takes, whose place it returns; rT1 has
// the difference to the host's address after it.
func (t *translator) lookup(reg uint32, write bool) int {
	t.emit(0x92740000 | (tlbBits-1)<<10 | reg<<5 | rT1) // and x17, reg, #(tlbSize-1)<<12
	t.emit(0x8b401c00 | rT1<<16 | rSt<<5 | rT1)         // add x17, x27, x17, lsr #7
	t.ldpX(rT2, rT1, rT1, tlbHalf(write))
	t.emit(0xca400000 | reg<<16 | 12<<10 | rT2<<5 | rT2) // eor x26, x26, reg, lsr #12
	return t.cbnz(rT2)
}

// sveMiss makes the stub of an access of size bytes that missed the
// table, with rT0 at its last byte. An access that reaches into two pages
// goes to the reference unless across; else if the table has both, one
// after the other in the host's memory too, it goes on at back, and if
// they are apart, to split if there is one, with rT0 at its first byte,
// rT1 the difference to the host's address of the first page and
// slotStraddle that of the second. split returns a branch to the reference
// for an unsupported access, or -1. first emits the branches to the
// reference that a first element that is not active takes. synth is the
// plain load or store of the first element, or zero for an instruction
// that the reference runs on any miss.
func (t *translator) sveMiss(size int, write bool, first func() []int, synth uint32, across bool, split func() int) func(back int) {
	pc, k, resume := t.pc, t.n, t.sv.mark
	return func(back int) {
		var step []int
		if size > 1 {
			t.addImm(rT1, rT0, -int64(size-1))
			t.emit(0xca000000 | rT0<<16 | rT1<<5 | rT1) // eor x17, x17, x16
			one := t.pos()
			t.emit(0x36600000 | rT1) // tbz x17, #12: one page
			if across {
				step = append(step, t.lookup(rT0, write))
				t.emit(0xf8000000 | uint32(slotOff(slotStraddle)&0x1ff)<<12 | rSt<<5 | rT1) // stur x17, [x27, #slot]
				t.addImm(rT0, rT0, -int64(size-1))
				step = append(step, t.lookup(rT0, write))
				t.emit(0xf8400000 | uint32(slotOff(slotStraddle)&0x1ff)<<12 | rSt<<5 | rT2) // ldur x26, [x27, #slot]
				t.emit(0xca000000 | rT1<<16 | rT2<<5 | rT2)                                 // eor x26, x26, x17
				apart := t.cbnz(rT2)
				t.b(back)
				if split != nil {
					t.bind(apart)
					if b := split(); b >= 0 {
						step = append(step, b)
					}
				} else {
					step = append(step, apart)
				}
			} else {
				step = append(step, t.pos())
				t.emit(0x14000000) // b to the reference
			}
			t.bind(one)
		}
		if synth != 0 {
			step = append(step, first()...)
			t.exit(exitDesc{kind: xMiss, pc: pc, inst: synth, resume: t.base + 4*uintptr(resume), k: k})
		}
		for _, b := range step {
			t.bind(b)
		}
		t.exit(exitDesc{kind: xStep, pc: pc, k: k})
	}
}

// firstActive is the test of sveMiss for the first element of a predicate
// that is not known to be all true.
func (t *translator) firstActive(pg, esz uint32) func() []int {
	if t.allTrue(pg, esz) {
		return func() []int { return nil }
	}
	return func() []int {
		t.ldP(rT1, pg)
		at := t.pos()
		t.emit(0x36000000 | rT1) // tbz w17, #0
		return []int{at}
	}
}

// loadOp and storeOp are LDR and STR of 16, 8, 4 or 2 bytes of a V
// register at [Xn, Xm], by log2 of the size.
var (
	loadOp  = [5]uint32{0x3c606800, 0x7c606800, 0xbc606800, 0xfc606800, 0x3ce06800}
	storeOp = [5]uint32{0x3c206800, 0x7c206800, 0xbc206800, 0xfc206800, 0x3ca06800}
)

// log2 of a power of two.
func log2(x uint32) uint32 { return uint32(bits.TrailingZeros32(x)) }

// zLoadT translates LD1* and LDFF1* of scalar plus scalar, and LD1* and
// LDNF1* of scalar plus immediate.
func (t *translator) zLoadT(i uint32) bool {
	zt, pg, n, m := Rd(i), i>>10&7, Rn(i), Rm(i)
	mb, eb, signed := dtype(i >> 21 & 15)
	msz, esz := log2(mb/8), log2(eb/8)
	size := uint32(16) >> esz << msz
	var va addrFn
	var synth uint32
	switch i >> 13 & 7 {
	case 2, 3: // LD1, LDFF1: Rm is XZR to LDFF1 alone
		if i>>13&1 == 0 && m == 31 {
			return false
		}
		va = t.sveAddr(n, m, msz, 0, true)
		synth = msz<<30 | 0x38606800 | m<<16 | 1<<12 | n<<5 | 31 // ldr xzr, [xn, xm, lsl #msz]
	case 5: // LD1, LDNF1
		off := int64(Sextend(uint64(i>>16&15), 4)) * int64(size)
		va = t.sveAddr(n, 0, 0, off, false)
		if i>>20&1 == 0 {
			synth = msz<<30 | 0x38400000 | uint32(off&0x1ff)<<12 | n<<5 | 31 // ldur xzr, [xn, #off]
		}
	default: // LDNT1, LD2 to LD4, LD1RQ
		return false
	}
	if t.noneTrue(pg, esz) {
		t.emit(0x6f00e400 | zt) // movi vt.2d, #0
		return true
	}
	a := va(rT0)
	// An access in two pages that are not one after the other in the
	// host's memory reads both if there are scratch registers for it to
	// spare. LDFF1 and LDNF1 load nothing from the second page, as is the
	// reference's choice.
	var split func() int
	after := 0
	across := i>>13&7 == 2 || i>>13&7 == 5 && i>>20&1 == 0
	if size > 1 && across {
		if v, ok := t.vtmps(3, 2); ok {
			split = func() int {
				t.splitLoad(zt, v, after)
				return -1
			}
		}
	}
	t.sveCheck(a, int(size), false, t.sveMiss(int(size), false, t.firstActive(pg, esz), synth, across, split))
	if a == rT0 && size > 1 {
		a = va(rT0)
	}
	t.emit(loadOp[log2(size)] | rT1<<16 | a<<5 | zt)
	after = t.pos()
	t.extend(zt, msz, esz, signed)
	t.zeroInactive(zt, pg, esz)
	return true
}

// splitLoad is the stub of sveMiss that loads the 16 bytes at the guest
// address in rT0 into V register zt from two pages, in the 16 bytes at the
// end of the first and those at the start of the second, and goes on at
// after; v is three scratch registers. Bytes past those of the access are
// any: extend, which a smaller access has after it, takes the low half.
func (t *translator) splitLoad(zt uint32, v []uint32, after int) {
	b, x, c := v[0], v[1], v[2]
	t.emit(0x927cee00 | rT0<<5 | rT2)                                           // and x26, x16, #~15
	t.emit(loadOp[4] | rT1<<16 | rT2<<5 | zt)                                   // ldr qt, [x26, x17]
	t.emit(0xf8400000 | uint32(slotOff(slotStraddle)&0x1ff)<<12 | rSt<<5 | rT1) // ldur x17, [x27, #slot]
	t.addImm(rT2, rT2, 16)
	t.emit(loadOp[4] | rT1<<16 | rT2<<5 | b) // ldr qb, [x26, x17]
	// Byte k of the access is byte s+k of the two, with s its offset in
	// the first: TBL takes those of the first, TBX of the second.
	t.andImm32(rT0, rT0, 15)
	t.emit(0x4e010c00 | rT0<<5 | x) // dup vx.16b, w16
	t.lit(c, vec{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15})
	t.emit(0x4e208400 | c<<16 | x<<5 | x)   // add vx.16b, vx.16b, vc.16b
	t.emit(0x4e000000 | x<<16 | zt<<5 | zt) // tbl vt.16b, {vt.16b}, vx.16b
	t.emit(0x4f00e600 | c)                  // movi vc.16b, #16
	t.emit(0x6e208400 | c<<16 | x<<5 | x)   // sub vx.16b, vx.16b, vc.16b
	t.emit(0x4e001000 | x<<16 | b<<5 | zt)  // tbx vt.16b, {vb.16b}, vx.16b
	t.b(after)
}

// extend widens the low elements of 8<<msz bits of V register v to 8<<esz.
func (t *translator) extend(v, msz, esz uint32, signed bool) {
	op := uint32(0x2f00a400) // ushll
	if signed {
		op = 0x0f00a400 // sshll
	}
	for k := msz; k < esz; k++ {
		t.emit(op | 1<<k<<19 | v<<5 | v)
	}
}

// zeroInactive clears the elements of v that are not active in pg.
func (t *translator) zeroInactive(v, pg, esz uint32) {
	if t.allTrue(pg, esz) {
		return
	}
	c := t.vtmp()
	t.pmask(c, pg, esz)
	t.emit(0x4e201c00 | c<<16 | v<<5 | v) // and vv.16b, vv.16b, vc.16b
}

// zStoreT translates ST1* of scalar plus scalar and of scalar plus
// immediate, and STR of a vector or a predicate.
func (t *translator) zStoreT(i uint32) bool {
	zt, pg, n, m := Rd(i), i>>10&7, Rn(i), Rm(i)
	msz, esz, op := i>>23&3, i>>21&3, i>>13&7
	size := uint32(16) >> esz << msz
	var va addrFn
	var synth uint32
	switch {
	case op == 0 && i>>22&7 == 6, op == 2 && i>>22&7 == 6:
		return t.zTransferT(i, true)
	case op == 2 && esz >= msz && m != 31:
		va = t.sveAddr(n, m, msz, 0, true)
		synth = msz<<30 | 0x38206800 | m<<16 | 1<<12 | n<<5 | 31 // str xzr, [xn, xm, lsl #msz]
	case op == 7 && i>>20&1 == 0 && esz >= msz:
		off := int64(Sextend(uint64(i>>16&15), 4)) * int64(size)
		va = t.sveAddr(n, 0, 0, off, false)
		synth = msz<<30 | 0x38000000 | uint32(off&0x1ff)<<12 | n<<5 | 31 // stur xzr, [xn, #off]
	default:
		return false
	}
	if t.noneTrue(pg, esz) {
		return true
	}
	all := t.allTrue(pg, esz)
	data := zt
	if msz < esz {
		data = t.vtmp()
		src := zt
		for k := esz; k > msz; k-- {
			t.emit(0x0e212800 | (k-1)<<22 | src<<5 | data) // xtn
			src = data
		}
	}
	a := va(rT0)
	var split func() int
	after := 0
	if all && size == 16 {
		split = func() int { return t.splitStore16(data, after) }
	}
	t.sveCheck(a, int(size), true, t.sveMiss(int(size), true, t.firstActive(pg, esz), synth, true, split))
	if a == rT0 && size > 1 {
		a = va(rT0)
	}
	store := storeOp[log2(size)] | rT1<<16 | a<<5 | data
	if all {
		t.emit(store)
		after = t.pos()
		return true
	}
	// All active after all: the store at once.
	t.ldP(rT2, pg)
	if esz != 0 {
		t.logic32(0x32000000, rT2, rT2, uint32(^predMask(8<<esz))*0x10001) // orr w26, w26, #the bits between elements
	}
	t.emit(0x11000400 | rT2<<5 | rT2)      // add w26, w26, #1
	t.logic32(0x12000000, rT2, rT2, 1<<16) // and w26, w26, #0x10000
	slow := t.pos()
	t.emit(0x34000000 | rT2) // cbz w26
	t.emit(store)
	back := t.pos()
	t.late = append(t.late, late{kind: lateCode, branch: slow, code: func() {
		t.emit(0x8b000000 | a<<16 | rT1<<5 | rT1) // add x17, x17, a: the host's address
		t.ldP(rT0, pg)
		for e := uint32(0); e < 16>>esz; e++ {
			skip := t.pos()
			t.emit(0x36000000 | (e<<esz)<<19 | rT0) // tbz w16, #bit of e
			to := uint32(rT1)
			if e != 0 {
				t.addImm(rT2, rT1, int64(e<<msz))
				to = rT2
			}
			t.emit(stLane(msz, e, to, data))
			t.bind(skip)
		}
		t.b(back)
	}})
	return true
}

// splitStore16 writes a full vector across two separately backed pages
// when eight bytes go to each page. Both writable translations are already
// known. Other splits leave the original store to the interpreter.
func (t *translator) splitStore16(data uint32, after int) int {
	t.andImm32(rT2, rT0, 15)
	t.logic32(0x52000000, rT2, rT2, 8) // eor w26, w26, #8
	step := t.cbnz(rT2)
	t.emit(storeOp[3] | rT1<<16 | rT0<<5 | data) // str dd, [x16, x17]
	t.loadSlot(rT1, slotStraddle)
	t.addImm(rT0, rT0, 8)
	t.emit(0x8b000000 | rT0<<16 | rT1<<5 | rT1) // add x17, x17, x16
	t.emit(stLane(3, 1, rT1, data))
	t.b(after)
	return step
}

// stLane is ST1 of element e of 8<<msz bits of V register v at [xn].
func stLane(msz, e, n, v uint32) uint32 {
	var q, opcode, s, size uint32
	switch msz {
	case 0:
		q, s, size = e>>3, e>>2&1, e&3
	case 1:
		q, opcode, s, size = e>>2, 2, e>>1&1, e&1<<1
	case 2:
		q, opcode, s = e>>1, 4, e&1
	default:
		q, opcode, size = e, 4, 1
	}
	return 0x0d000000 | q<<30 | opcode<<13 | s<<12 | size<<10 | n<<5 | v
}

// zLoad32T translates LDR of a vector or a predicate, LD1R*, and the
// prefetches of scalar plus immediate and scalar plus scalar.
func (t *translator) zLoad32T(i uint32) bool {
	msz, xs, scale := i>>23&3, i>>22&1, i>>21&1
	switch {
	case msz == 3 && xs == 0 && i>>15&1 == 0:
		return t.zTransferT(i, false)
	case xs == 1 && i>>15&1 != 0:
		return t.zLoadReplicateT(i)
	case msz == 3 && i>>15&1 == 0: // PRF* of scalar plus immediate
		return prefetch(i)
	case i>>15&1 != 0 && scale == 0 && i>>13&3 == 2 && Rm(i) != 31: // PRF* of scalar plus scalar
		return prefetch(i)
	}
	return false
}

// zLoadReplicateT translates LD1R*: one element, into all the active
// elements, if there are any.
func (t *translator) zLoadReplicateT(i uint32) bool {
	mb, eb, signed := dtype(i>>21&12 | i>>13&3)
	msz, esz := log2(mb/8), log2(eb/8)
	zt, pg, n := Rd(i), i>>10&7, Rn(i)
	if t.noneTrue(pg, esz) {
		t.emit(0x6f00e400 | zt) // movi vt.2d, #0
		return true
	}
	imm := i >> 16 & 63
	va := t.sveAddr(n, 0, 0, int64(imm)<<msz, false)
	synth := msz<<30 | 0x39400000 | imm<<10 | n<<5 | 31 // ldr xzr, [xn, #imm<<msz]
	all := t.allTrue(pg, esz)
	any := func() []int {
		if all {
			return nil
		}
		t.ldP(rT1, pg)
		if esz != 0 {
			t.andImm32(rT1, rT1, uint32(predMask(eb))*0x10001)
		}
		at := t.pos()
		t.emit(0x34000000 | rT1) // cbz w17
		return []int{at}
	}
	a := va(rT0)
	size := int(1 << msz)
	t.sveCheck(a, size, false, t.sveMiss(size, false, any, synth, true, nil))
	if a == rT0 && size > 1 {
		a = va(rT0)
	}
	t.emit(0x8b000000 | a<<16 | rT1<<5 | rT1)  // add x17, x17, a
	t.emit(0x4d40c000 | msz<<10 | rT1<<5 | zt) // ld1r {vt.T}, [x17]
	t.extend(zt, msz, esz, signed)
	t.zeroInactive(zt, pg, esz)
	return true
}

// zTransferT translates LDR and STR of a vector and of a predicate, at
// Xn|SP plus imm9 times its size.
func (t *translator) zTransferT(i uint32, store bool) bool {
	op := i >> 13 & 7
	if op != 0 && op != 2 || op == 0 && i>>4&1 != 0 {
		return false
	}
	n, d := Rn(i), Rd(i)
	size := int64(2)
	if op == 2 {
		size = 16
	}
	off := int64(Sextend(uint64(i>>16&63<<3|i>>10&7), 9)) * size
	va := t.sveAddr(n, 0, 0, off, false)
	// The miss names the load or store of the whole register, if one has
	// the offset; the reference makes the others.
	var synth uint32
	switch {
	case size == 16 && off >= 0:
		synth = 0x3d800000 | uint32(off/16)<<10 | n<<5 | 31 // str q31, [xn, #off]
	case off >= 0:
		synth = 0x79000000 | uint32(off/2)<<10 | n<<5 | 31 // strh wzr, [xn, #off]
	case off < -256:
	case size == 16:
		synth = 0x3c800000 | uint32(off&0x1ff)<<12 | n<<5 | 31 // stur q31, [xn, #off]
	default:
		synth = 0x78000000 | uint32(off&0x1ff)<<12 | n<<5 | 31 // sturh wzr, [xn, #off]
	}
	if !store && synth != 0 {
		synth |= 1 << 22
	}
	a := va(rT0)
	t.sveCheck(a, int(size), store, t.sveMiss(int(size), store, func() []int { return nil }, synth, true, nil))
	if a == rT0 {
		a = va(rT0)
	}
	switch {
	case size == 16 && store:
		t.emit(0x3ca06800 | rT1<<16 | a<<5 | d) // str qd, [a, x17]
	case size == 16:
		t.emit(0x3ce06800 | rT1<<16 | a<<5 | d) // ldr qd, [a, x17]
	case store:
		t.ldP(rT2, d&15)
		t.emit(0x78206800 | rT1<<16 | a<<5 | rT2) // strh w26, [a, x17]
	default:
		t.emit(0x78606800 | rT1<<16 | a<<5 | rT2) // ldrh w26, [a, x17]
		t.stP(rT2, d&15)
		t.forget(d & 15)
	}
	return true
}
