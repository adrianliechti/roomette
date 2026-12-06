package a64

// SVE's contiguous loads and stores, LD1R*, LDR and STR on x86-64. Each
// computes its guest address in rax and checks the table for all that the
// vector has in memory (zcheck); fillSVE takes a miss.

// zaddr puts in rax the guest address of a load or store: Xn|SP plus Xm
// shifted left by sh if index, else plus disp.
func (t *translator) zaddr(inst uint32, index bool, sh uint8, disp int32) {
	rn, rm := uint8(inst>>5&31), uint8(inst>>16&31)
	t.load(true, rax, rn, true)
	switch {
	case index && rm != 31:
		if h, ok := held(rm, false); ok {
			t.lea(true, rax, xmi(rax, h, sh, 0))
		} else {
			t.mov(true, rcx, gx(rm))
			t.lea(true, rax, xmi(rax, rcx, sh, 0))
		}
	case !index && disp != 0:
		t.lea(true, rax, xm(rax, disp))
	}
}

// zcheck is check for an access of SVE of n bytes from the guest address
// in rax: a miss leaves the address to fillSVE.
func (t *translator) zcheck(n uint64, write bool, inst uint32, resume int) {
	t.check(int(n), write, inst, resume)
	t.late[len(t.late)-1].kind = lateMissAt
}

// zldrImm is the offset of LDR and STR: imm9 times the size.
func zldrImm(i uint32, size int32) int32 {
	return int32(Sextend(uint64(i>>16&63<<3|i>>10&7), 9)) * size
}

// sveLoad translates LD1*, LDFF1* and LDNF1* of scalar plus scalar and of
// scalar plus immediate, LD1R*, LDR, and the prefetches of those forms. A
// first-fault or no-fault load that the table has all of loads as LD1 does.
func (t *translator) sveLoad(i uint32) bool {
	zt, pg := uint8(i&31), i>>10&7
	resume := len(t.b)
	n, _ := sveSpan(i)
	switch {
	case i&0xffc08010 == 0x85c00000, i&0xfe60e010 == 0x8400c000 && i>>16&31 != 31:
		return true // PRF* of scalar plus immediate or scalar, which do nothing
	case n == 0:
		return false
	case i&0xffc0e010 == 0x85800000: // LDR of a predicate
		t.zaddr(i, false, 0, zldrImm(i, 2))
		t.zcheck(n, false, i, resume)
		t.movzx16(rcx, xm(rax, 0))
		t.mov16To(preg(i&15), rcx)
		return true
	case i&0xffc0e000 == 0x85804000: // LDR of a vector
		t.zaddr(i, false, 0, zldrImm(i, 16))
		t.zcheck(n, false, i, resume)
		t.sse(0xf3, false, 1, xm(rax, 0), 0x6f) // movdqu
		t.zstore(1, zt)
		return true
	case i&0xfe408000 == 0x84408000: // LD1R*: if any element is active
		mb, eb, signed := dtype(i>>21&12 | i>>13&3)
		esz := uint32(bitsLen(eb))
		none := t.zNone(pg, esz)
		t.zaddr(i, false, 0, int32(i>>16&63)*int32(mb/8))
		t.zcheck(n, false, i, resume)
		at := xm(rax, 0)
		switch {
		case !signed:
			t.loadSized(rcx, at, uint8(mb/8))
		case mb == 8:
			t.movsx8(true, rcx, at)
		case mb == 16:
			t.movsx16(true, rcx, at)
		default:
			t.movsxd(rcx, at)
		}
		t.ins(0x66, true, 1, xr(rcx), 0x0f, 0x6e) // movq
		t.splat(1, esz)
		t.zActive(pg, esz)
		t.zLoaded(zt, none)
		return true
	}
	// LD1, LDFF1 of scalar plus scalar, LD1, LDNF1 of scalar plus
	// immediate.
	mb, eb, signed := dtype(i >> 21 & 15)
	msz, esz := uint32(bitsLen(mb)), uint32(bitsLen(eb))
	if i>>14&1 != 0 && i>>13&1 == 0 && i>>16&31 == 31 {
		return false
	}
	none := t.zNone(pg, esz)
	if i>>14&1 != 0 {
		t.zaddr(i, true, uint8(msz), 0)
	} else {
		t.zaddr(i, false, 0, int32(Sextend(uint64(i>>16&15), 4))*int32(n))
	}
	t.zcheck(n, false, i, resume)
	switch {
	case mb == eb && hostAVX512:
		t.kmask(esz)
		t.raw(0x62, 0xf1, 0x7f, 0x89, 0x6f, 0x08) // vmovdqu8 xmm1{k1}{z}, [rax]
		t.zLoaded(zt, none)
		return true
	case mb == eb:
		t.sse(0xf3, false, 1, xm(rax, 0), 0x6f)
	default:
		x := pmovx(msz, esz)
		if signed {
			x -= 0x10
		}
		t.ins(0x66, false, 1, xm(rax, 0), 0x0f, 0x38, x)
	}
	t.zActive(pg, esz)
	t.zLoaded(zt, none)
	return true
}

// kmask leaves in K1 the bytes of the elements of 8<<esz bits whose bits
// of the predicate zNone left in esi: each bit spread over its element.
// It uses ecx.
func (t *translator) kmask(esz uint32) {
	r := byte(rsi)
	if esz != 0 {
		t.ins(0, false, rcx, xr(rsi), 0x69) // imul ecx, esi, spread
		t.imm32([4]int32{1, 3, 0xf, 0xff}[esz])
		r = rcx
	}
	t.raw(0xc5, 0xf8, 0x92, 0xc8|r) // kmovw k1, r
}

// zActive clears the elements of XMM1 that predicate pg, whose bits zNone
// left in esi, does not have. It uses rcx and XMM0.
func (t *translator) zActive(pg, esz uint32) {
	if hostAVX512 {
		t.kmask(esz)
		t.raw(0x62, 0xf1, 0x7f, 0x89, 0x6f, 0xc9) // vmovdqu8 xmm1{k1}{z}, xmm1
		return
	}
	t.constants()
	t.pmask(0, preg(pg), esz)
	t.p(0xdb, 1, 0)
}

// zNone leaves in esi the bits of predicate pg that elements of 8<<esz bits
// have, and returns the jump taken if there are none: a load or store of
// SVE with no active element accesses nothing, and so faults at nothing.
func (t *translator) zNone(pg, esz uint32) int {
	t.movzx16(rsi, preg(pg))
	t.aluImm(xAnd, false, xr(rsi), int32(predMask(8<<esz)))
	return t.jcc(ccE)
}

// zLoaded writes XMM1 to Z register zt, or zero to it if the jump none
// was taken.
func (t *translator) zLoaded(zt uint8, none int) {
	t.zstore(1, zt)
	done := t.jmp()
	t.bind(none)
	t.p(0xef, 1, 1)
	t.zstore(1, zt)
	t.bind(done)
}

// sveStore translates ST1* of scalar plus scalar and of scalar plus
// immediate, and STR.
func (t *translator) sveStore(i uint32) bool {
	zt, pg := uint8(i&31), i>>10&7
	resume := len(t.b)
	n, _ := sveSpan(i)
	switch {
	case n == 0:
		return false
	case i&0xffc0e010 == 0xe5800000: // STR of a predicate
		t.zaddr(i, false, 0, zldrImm(i, 2))
		t.zcheck(n, true, i, resume)
		t.movzx16(rcx, preg(i&15))
		t.mov16To(xm(rax, 0), rcx)
		return true
	case i&0xffc0e000 == 0xe5804000: // STR of a vector
		t.zaddr(i, false, 0, zldrImm(i, 16))
		t.zcheck(n, true, i, resume)
		t.vload(1, zt)
		t.sse(0xf3, false, 1, xm(rax, 0), 0x7f)
		return true
	}
	msz, esz := i>>23&3, i>>21&3
	if i>>13&7 == 2 && i>>16&31 == 31 {
		return false
	}
	none := t.zNone(pg, esz)
	if i>>13&7 == 2 { // of scalar plus scalar
		t.zaddr(i, true, uint8(msz), 0)
	} else {
		t.zaddr(i, false, 0, int32(Sextend(uint64(i>>16&15), 4))*int32(n))
	}
	t.zcheck(n, true, i, resume)
	t.zput(zt, msz, esz)
	t.bind(none)
	return true
}

// zput stores at the host address in rax the active elements of Z register
// zt, of 8<<esz bits, the low 8<<msz bits of each, whose bits of the
// predicate zNone left in esi. With AVX-512, elements of their own size
// are one store of the bytes of those. Otherwise all of them are one store;
// those from the first on are stores of 8, 4, 2 or 1 bytes from both ends,
// which may overlap; any others are a store for each.
func (t *translator) zput(zt uint8, msz, esz uint32) {
	if hostAVX512 && msz == esz {
		t.vload(1, zt)
		t.kmask(esz)
		t.raw(0x62, 0xf1, 0x7f, 0x09, 0x7f, 0x08) // vmovdqu8 [rax]{k1}, xmm1
		return
	}
	n, size := int32(16>>(esz-msz)), uint8(1)<<msz
	src := vreg(zt, 0)
	if msz != esz { // the low bytes of each element, together
		t.vload(1, zt)
		t.constants()
		t.pxm(0x100, 1, xm(rcx, cPack+16*int32(pmovx(msz, esz)-0x30)))
		t.sse(0xf3, false, 1, slotVec, 0x7f)
		src = slotVec
	}
	from := func(index bool, off int32) opnd {
		at := src
		if index {
			at.index = rcx
		}
		at.disp += off
		return at
	}
	var done []int
	all := int32(predMask(8 << esz))
	t.aluImm(xCmp, false, xr(rsi), all)
	some := t.jcc(ccNE)
	switch n {
	case 16:
		t.sse(0xf3, false, 1, from(false, 0), 0x6f)
		t.sse(0xf3, false, 1, xm(rax, 0), 0x7f)
	default:
		t.loadSized(rdx, from(false, 0), uint8(n))
		t.storeSized(xm(rax, 0), rdx, uint8(n))
	}
	done = append(done, t.jmp())

	// From the first: the active bytes, as the predicate has them, are
	// below a power of two.
	t.bind(some)
	if spread := [4]int32{1, 3, 0xf, 0xff}[esz]; spread == 1 {
		t.mov(false, rcx, xr(rsi))
	} else {
		t.ins(0, false, rcx, xr(rsi), 0x69) // imul ecx, esi, spread
		t.imm32(spread)
	}
	t.lea(false, rdx, xm(rcx, 1))
	t.test(false, xr(rdx), rcx)
	scattered := t.jcc(ccNE)
	t.ins(0, false, rcx, xr(rdx), 0x0f, 0xbc) // bsf: the bytes in the register
	t.shift(xShr, false, xr(rcx), uint8(esz-msz))
	for w := uint8(8); w >= size; w /= 2 {
		if int32(w) > n {
			continue
		}
		t.aluImm(xCmp, false, xr(rcx), int32(w))
		fewer := t.jcc(ccB)
		t.loadSized(rdx, from(false, 0), w)
		t.storeSized(xm(rax, 0), rdx, w)
		t.loadSized(rdx, from(true, -int32(w)), w)
		t.storeSized(xmi(rax, rcx, 0, -int32(w)), rdx, w)
		done = append(done, t.jmp())
		t.bind(fewer)
	}
	done = append(done, t.jmp()) // none

	// Any others: each element by itself.
	t.bind(scattered)
	loop := len(t.b)
	t.ins(0, false, rcx, xr(rsi), 0x0f, 0xbc) // bsf ecx, esi
	t.shift(xShr, false, xr(rcx), uint8(esz-msz))
	t.loadSized(rdx, from(true, 0), size)
	t.storeSized(xmi(rax, rcx, 0, 0), rdx, size)
	t.lea(false, rcx, xm(rsi, -1))
	t.alu(xAnd, false, rsi, xr(rcx))
	t.raw(0x0f, 0x85) // jnz loop
	t.imm32(int32(loop - len(t.b) - 4))
	for _, at := range done {
		t.bind(at)
	}
}
