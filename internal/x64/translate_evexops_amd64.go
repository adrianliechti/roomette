package x64

import (
	x "golang.org/x/arch/x86/x86asm"
	"golang.org/x/sys/cpu"
)

// The EVEX instructions that have no twin of AVX, or not of the same
// operands, on a host without AVX-512 (translate_evex_amd64.go), and the
// instructions of opmask registers.

// lowerMove translates a move with an opmask: a load or a move of
// registers merges all of the source, and a store stores the elements that
// the opmask selects.
func (t *translator) lowerMove(ti *tinst) bool {
	i := &ti.inst
	f := evexOf(i)
	o := operandsOf(ti)
	l, halves := evexLength(i)
	mask, elem := evexMask(i), int(f.elem)
	dst, src := o.dst, &o.rm
	if dst == &o.rm {
		src = &o.reg
	}
	if dst.mem && elem < 4 && t.e != nil && t.e.c.shared {
		// Bytes in between that another CPU may store to meanwhile.
		return false
	}
	if o.rm.mem {
		t.evexMem(ti)
	}
	v := t.temp()
	var tmp uint8
	if o.rm.mem {
		tmp = t.temp()
	}
	for h := range halves {
		t.expand(v, mask, elem, l, h, false)
		m := xm(hA, 32*int32(h))
		switch {
		case dst.mem && elem >= 4:
			t.vx(2, pp66, l, elem == 8, v, t.part(src.reg, h), m, 0x8e) // vpmaskmovd, vpmaskmovq
		case dst.mem:
			t.vload(l, tmp, m)
			t.vblend(l, tmp, tmp, xr(t.part(src.reg, h)), v)
			t.vstore(l, m, tmp)
		case src.mem:
			t.vload(l, tmp, m)
			t.merge(l, t.dstPart(dst.reg, h), tmp, v, i.Zeroing)
		default:
			t.merge(l, t.dstPart(dst.reg, h), t.part(src.reg, h), v, i.Zeroing)
		}
	}
	if !dst.mem {
		t.vectorWritten(dst.reg, halves)
	}
	return true
}

// vectorWritten follows what an instruction of halves operations wrote of
// vector register r.
func (t *translator) vectorWritten(r uint8, halves int) {
	if halves == 2 {
		t.upperFull(r)
	} else {
		t.upperZero(r)
	}
}

// Comparisons of each size of element: VPCMPEQ, VPCMPGT, and VPMAXU of
// all but quadwords, by map and opcode.
var (
	cmpEq   = [9][2]byte{1: {1, 0x74}, 2: {1, 0x75}, 4: {1, 0x76}, 8: {2, 0x29}}
	cmpGt   = [9][2]byte{1: {1, 0x64}, 2: {1, 0x65}, 4: {1, 0x66}, 8: {2, 0x37}}
	maxUns  = [9][2]byte{1: {1, 0xde}, 2: {2, 0x3e}, 4: {2, 0x3f}}
	fpPP    = map[x.Op]byte{x.VCMPPS: ppNone, x.VCMPPD: pp66, x.VCMPSS: ppF3, x.VCMPSD: ppF2}
	testOps = map[x.Op]bool{x.VPTESTNMB: true, x.VPTESTNMW: true, x.VPTESTNMD: true, x.VPTESTNMQ: true}
)

// movemask puts in g the top bits of the elements of v, which it may
// change.
func (t *translator) movemask(elem int, l byte, g, v uint8) {
	switch elem {
	case 1:
		t.movmskb(l, g, v)
	case 2:
		t.vx(1, pp66, l, false, v, v, xr(v), 0x63) // vpacksswb
		t.movmskb(l, g, v)
		if l == 1 {
			t.vc(2, ppF3, 0, false, g, g, cWords, 0xf5) // pext
		} else {
			t.movzx8(g, xr(g))
		}
	case 4:
		t.movmsk(ppNone, l, g, v)
	default:
		t.movmsk(pp66, l, g, v)
	}
}

// notBits inverts the low n bits of g, whose others are clear, and leaves
// those clear.
func (t *translator) notBits(g uint8, n int) {
	switch n {
	case 32:
		t.not(false, g)
	case 64:
		t.not(true, g)
	default:
		t.not(true, g)
		t.lea(true, g, xm(g, 1<<n))
	}
}

// joinHalves puts the bits of two halves, of n each, in hB.
func (t *translator) joinHalves(n int) {
	t.rorx(hC, hC, uint8(64-n))
	t.lea(true, hB, xmi(hB, hC, 0, 0))
}

// lowerCompare translates a comparison into an opmask register: a vector
// of all ones in each element that compares true, and its top bits.
func (t *translator) lowerCompare(ti *tinst) bool {
	i := &ti.inst
	f := evexOf(i)
	o := operandsOf(ti)
	l, halves := evexLength(i)
	elem := int(f.elem)
	scalar := f.flags&efScalar != 0
	mask := evexMask(i)
	n := evexVL(i) / elem
	if scalar {
		n = 1
	}
	pred, unsigned, invert := 0, false, false
	fp, test := false, false
	switch i.Op {
	case x.VPCMPEQB, x.VPCMPEQW, x.VPCMPEQD, x.VPCMPEQQ:
	case x.VPCMPGTB, x.VPCMPGTW, x.VPCMPGTD, x.VPCMPGTQ:
		pred = 6
	case x.VPCMPB, x.VPCMPW, x.VPCMPD, x.VPCMPQ:
		pred = o.imm & 7
	case x.VPCMPUB, x.VPCMPUW, x.VPCMPUD, x.VPCMPUQ:
		pred, unsigned = o.imm&7, true
	case x.VCMPPS, x.VCMPPD, x.VCMPSS, x.VCMPSD:
		fp = true
	default:
		test, invert = true, !testOps[i.Op]
	}
	if o.rm.mem {
		t.evexMem(ti)
	}
	// The second operand in a register.
	var b uint8
	if o.rm.mem {
		b = t.temp()
		if i.Broadcast {
			t.vbroadcast(broadcastOp[f.bcst], l, b, xm(hA, 0))
		}
	}
	r := t.temp()
	var s uint8
	switch {
	case test:
		s = t.temp()
		t.vzero(s)
	case unsigned && elem == 8:
		s = t.temp()
	}
	// Floating point compares 1.0 in the elements that the opmask leaves
	// out, which raises no exception.
	var v, one, s1 uint8
	if fp && mask != 0 {
		v, one, s1 = t.temp(), t.temp(), t.temp()
		c := cF1
		if elem == 8 {
			c = cD1
		}
		t.vc(1, ppNone, l, false, 0, one, c, 0x10) // vmovups
	}
	constant := !fp && !test && (pred == 3 || pred == 7)
	for h := range halves {
		if constant {
			break
		}
		a := t.part(o.vvvv.reg, h)
		bh := b
		switch {
		case !o.rm.mem:
			bh = t.part(o.rm.reg, h)
			if halves == 1 {
				bh = t.lo(o.rm.reg)
			}
		case i.Broadcast:
		case scalar && elem == 8:
			t.vx(1, ppF2, 0, false, 0, b, xm(hA, 0), 0x10) // vmovsd
		case scalar:
			t.vx(1, ppF3, 0, false, 0, b, xm(hA, 0), 0x10) // vmovss
		default:
			t.vload(l, b, xm(hA, 32*int32(h)))
		}
		if halves == 1 {
			a = t.lo(o.vvvv.reg)
		}
		if v != 0 {
			t.expand(v, mask, elem, l, h, scalar)
			t.vblend(l, s1, one, xr(a), v)
			t.vblend(l, r, one, xr(bh), v)
			a, bh = s1, r
		}
		switch {
		case fp:
			t.vx(1, fpPP[i.Op], l, false, a, r, xr(bh), 0xc2)
			t.raw(byte(o.imm & 31))
		case test:
			if bh != a {
				t.vlogic(vAnd, l, r, a, xr(bh))
				a = r
			}
			t.vx(cmpEq[elem][0], pp66, l, false, a, r, xr(s), cmpEq[elem][1])
		case unsigned && elem == 8:
			// Signed, with the top bits inverted.
			t.vc(1, pp66, l, false, a, r, cSign8, vXor)
			t.vc(1, pp66, l, false, bh, s, cSign8, vXor)
			invert = t.compareSigned(l, elem, pred, r, r, s)
		case unsigned:
			mx := maxUns[elem]
			t.vx(mx[0], pp66, l, false, a, r, xr(bh), mx[1])
			eq := cmpEq[elem]
			switch pred {
			case 0, 4:
				t.vx(eq[0], pp66, l, false, a, r, xr(bh), eq[1])
			case 1, 5: // below, not below: the larger is a
				t.vx(eq[0], pp66, l, false, r, r, xr(a), eq[1])
			default: // below or equal, above: the larger is b
				t.vx(eq[0], pp66, l, false, r, r, xr(bh), eq[1])
			}
			invert = pred == 1 || pred == 4 || pred == 6
		default:
			invert = t.compareSigned(l, elem, pred, r, a, bh)
		}
		g := uint8(hB)
		if h == 1 {
			g = hC
		}
		if scalar {
			// Element 0 alone: its top bit, at the bottom.
			if elem == 8 {
				t.vx(1, pp66, 0, false, r, 2, xr(r), 0x73) // vpsrlq r, r, 63
				t.raw(63)
				t.vx(1, pp66, 0, true, 0, r, xr(g), 0x7e) // vmovq g, r
			} else {
				t.vx(1, pp66, 0, false, r, 2, xr(r), 0x72) // vpsrld r, r, 31
				t.raw(31)
				t.vx(1, pp66, 0, false, 0, r, xr(g), 0x7e) // vmovd g, r
			}
		} else {
			t.movemask(elem, l, g, r)
		}
	}
	switch {
	case constant && pred == 3:
		t.movImm32(hB, 0)
	case constant && n == 64:
		t.movImm(true, xr(hB), -1)
	case constant:
		t.movImm32(hB, uint32(1<<n-1))
	default:
		if halves == 2 {
			t.joinHalves(n / 2)
		}
		if invert {
			t.notBits(hB, n)
		}
	}
	if mask != 0 {
		t.pext(true, hB, hB, kslot(mask))
		t.pdep(true, hB, hB, kslot(mask))
	}
	t.movTo(true, kslot(int(o.reg.reg&7)), hB)
	return true
}

// compareSigned puts in r a signed comparison of a and b by predicate
// pred of VPCMP, or its opposite: it reports which.
func (t *translator) compareSigned(l byte, elem, pred int, r, a, b uint8) (invert bool) {
	eq, gt := cmpEq[elem], cmpGt[elem]
	switch pred {
	case 0, 4: // equal, not
		t.vx(eq[0], pp66, l, false, a, r, xr(b), eq[1])
	case 1, 5: // less, not
		t.vx(gt[0], pp66, l, false, b, r, xr(a), gt[1])
	default: // less or equal, not: not greater, greater
		t.vx(gt[0], pp66, l, false, a, r, xr(b), gt[1])
	}
	return pred == 2 || pred == 4 || pred == 5
}

// lowerTernary translates VPTERNLOG: the function of three inputs is one
// of the second and third operands where the first is 1, and another
// where it is 0 (gen), and the first selects.
func (t *translator) lowerTernary(ti *tinst) bool {
	i := &ti.inst
	f := evexOf(i)
	o := operandsOf(ti)
	l, halves := evexLength(i)
	mask := evexMask(i)
	imm := byte(o.imm)
	f1, f0 := imm>>4, imm&15
	if o.rm.mem {
		t.evexMem(ti)
	}
	var c uint8
	if o.rm.mem {
		c = t.temp()
		if i.Broadcast {
			t.vbroadcast(broadcastOp[f.bcst], l, c, xm(hA, 0))
		}
	}
	r := t.temp()
	var gens []byte
	final := byte(0) // what combines the first operand with r
	switch {
	case f1 == f0:
		gens = []byte{f0}
	case f1 == 0xf:
		gens, final = []byte{f0}, 1
	case f1 == 0:
		gens, final = []byte{f0}, 2
	case f0 == 0:
		gens, final = []byte{f1}, 3
	case f0 == 0xf:
		gens, final = []byte{f1}, 4
	case f1 == ^f0&15:
		gens, final = []byte{f0}, 5
	default:
		gens, final = []byte{f0, f1}, 6
	}
	// The functions that gen makes with all ones.
	ones := final == 4
	for _, g := range gens {
		ones = ones || g&1 != 0 && g != 0xf
	}
	var s, one uint8
	if final == 6 {
		s = t.temp()
	}
	if ones {
		one = t.temp()
		t.vones(one)
	}
	var v uint8
	if mask != 0 {
		v = t.temp()
	}
	for h := range halves {
		a, b, ch := t.part(o.reg.reg, h), t.part(o.vvvv.reg, h), c
		if halves == 1 {
			a, b = t.lo(o.reg.reg), t.lo(o.vvvv.reg)
		}
		switch {
		case !o.rm.mem && halves == 1:
			ch = t.lo(o.rm.reg)
		case !o.rm.mem:
			ch = t.part(o.rm.reg, h)
		case !i.Broadcast:
			t.vload(l, c, xm(hA, 32*int32(h)))
		}
		t.gen(gens[0], l, r, b, ch, one)
		switch final {
		case 1:
			t.vlogic(vOr, l, r, r, xr(a))
		case 2:
			t.vlogic(vAndn, l, r, a, xr(r))
		case 3:
			t.vlogic(vAnd, l, r, r, xr(a))
		case 4:
			t.vlogic(vAndn, l, r, r, xr(a))
			t.vlogic(vXor, l, r, r, xr(one))
		case 5:
			t.vlogic(vXor, l, r, r, xr(a))
		case 6:
			t.gen(gens[1], l, s, b, ch, one)
			t.vlogic(vXor, l, s, s, xr(r))
			t.vlogic(vAnd, l, s, s, xr(a))
			t.vlogic(vXor, l, r, r, xr(s))
		}
		d := t.dstPart(o.reg.reg, h)
		if mask != 0 {
			t.expand(v, mask, int(f.elem), l, h, false)
			t.merge(l, d, r, v, i.Zeroing)
		} else {
			t.vx(1, pp66, l, false, 0, d, xr(r), 0x6f) // vmovdqa
		}
	}
	t.vectorWritten(o.reg.reg, halves)
	return true
}

// gen puts in r the function g of b and c, by the four bits that it has
// for b<<1|c; one has all ones where g needs them.
func (t *translator) gen(g byte, l byte, r, b, c, one uint8) {
	not := false
	switch g {
	case 0x7, 0x1, 0x9:
		not, g = true, ^g&15
	case 0xb:
		not, g = true, 0x4
	case 0xd:
		not, g = true, 0x2
	}
	switch g {
	case 0x0:
		t.vzero(r)
	case 0xf:
		t.vones(r)
	case 0xa:
		t.vx(1, pp66, l, false, 0, r, xr(c), 0x6f)
	case 0xc:
		t.vx(1, pp66, l, false, 0, r, xr(b), 0x6f)
	case 0x5:
		t.vlogic(vXor, l, r, c, xr(one))
	case 0x3:
		t.vlogic(vXor, l, r, b, xr(one))
	case 0x8:
		t.vlogic(vAnd, l, r, b, xr(c))
	case 0xe:
		t.vlogic(vOr, l, r, b, xr(c))
	case 0x6:
		t.vlogic(vXor, l, r, b, xr(c))
	case 0x2:
		t.vlogic(vAndn, l, r, b, xr(c))
	case 0x4:
		t.vlogic(vAndn, l, r, c, xr(b))
	}
	if not {
		t.vlogic(vXor, l, r, r, xr(one))
	}
}

// lowerAlign translates VALIGND and VALIGNQ of 128 bits as VPALIGNR, and
// of more as VPERMD of each of two parts of 256 bits and a blend.
func (t *translator) lowerAlign(ti *tinst) bool {
	i := &ti.inst
	f := evexOf(i)
	o := operandsOf(ti)
	l, halves := evexLength(i)
	elem, mask := int(f.elem), evexMask(i)
	if o.rm.mem {
		t.evexMem(ti)
	}
	// The parts of the second source and then of the first.
	var c [4]opnd
	for h := range halves {
		switch {
		case i.Broadcast && h == 0:
			c[0] = xr(t.temp())
			t.vbroadcast(broadcastOp[f.bcst], l, c[0].reg, xm(hA, 0))
		case i.Broadcast:
			c[1] = c[0]
		case o.rm.mem:
			c[h] = xm(hA, 32*int32(h))
		default:
			c[h] = xr(t.part(o.rm.reg, h))
		}
		c[halves+h] = xr(t.part(o.vvvv.reg, h))
	}
	var v uint8
	if mask != 0 {
		v = t.temp()
	}
	var out [2]uint8
	for h := range halves {
		out[h] = t.dstLo(o.reg.reg)
		if mask != 0 || halves == 2 {
			out[h] = t.temp()
		}
	}
	if l == 0 {
		t.vx(3, pp66, 0, false, c[1].reg, out[0], c[0], 0x0f) // vpalignr
		t.raw(byte(o.imm & (16/elem - 1) * elem))
	} else {
		sd := o.imm & (32*halves/elem - 1) * (elem / 4)
		idx, r := t.temp(), t.temp()
		if sd%8 != 0 {
			t.vc(1, ppF3, 1, false, 0, idx, cAlign+32*(sd%8), 0x6f)
		}
		for h := range halves {
			lo, hi := c[sd/8+h], c[sd/8+h+1]
			switch {
			case sd%8 == 0:
				t.vx(1, ppF3, 1, false, 0, out[h], lo, 0x6f)
			case lo == hi:
				t.vx(2, pp66, 1, false, idx, out[h], lo, 0x36) // vpermd
			default:
				t.vx(2, pp66, 1, false, idx, r, lo, 0x36)
				t.vx(2, pp66, 1, false, idx, out[h], hi, 0x36)
				t.vx(3, pp66, 1, false, r, out[h], xr(out[h]), 0x02) // vpblendd
				t.raw(byte(0xff << (8 - sd%8)))
			}
		}
	}
	t.put(i, o.reg.reg, out, l, halves, v)
	return true
}

// lowerBlend translates VPBLENDM and VBLENDMP: the second source where
// the opmask selects, else the first or zeros.
func (t *translator) lowerBlend(ti *tinst) bool {
	i := &ti.inst
	f := evexOf(i)
	o := operandsOf(ti)
	l, halves := evexLength(i)
	mask := evexMask(i)
	if o.rm.mem {
		t.evexMem(ti)
	}
	var b uint8
	if o.rm.mem {
		b = t.temp()
		if i.Broadcast {
			t.vbroadcast(broadcastOp[f.bcst], l, b, xm(hA, 0))
		}
	}
	var v uint8
	if mask != 0 {
		v = t.temp()
	}
	for h := range halves {
		bh := b
		switch {
		case !o.rm.mem:
			bh = t.part(o.rm.reg, h)
		case !i.Broadcast:
			t.vload(l, b, xm(hA, 32*int32(h)))
		}
		d := t.dstPart(o.reg.reg, h)
		if mask == 0 {
			t.vx(1, pp66, l, false, 0, d, xr(bh), 0x6f)
			continue
		}
		t.expand(v, mask, int(f.elem), l, h, false)
		if i.Zeroing {
			t.vlogic(vAnd, l, d, bh, xr(v))
		} else {
			t.vblend(l, d, t.part(o.vvvv.reg, h), xr(bh), v)
		}
	}
	t.vectorWritten(o.reg.reg, halves)
	return true
}

// elemOf is the bytes of the elements of VPMOVM2B and the like, by the
// last letter of the name.
func elemOf(op x.Op) int {
	s := op.String()
	return map[byte]int{'B': 1, 'W': 2, 'D': 4, 'Q': 8}[s[len(s)-1]]
}

// lowerFromMask translates VPMOVM2B and the like: a vector from an opmask
// register.
func (t *translator) lowerFromMask(ti *tinst) bool {
	i := &ti.inst
	o := operandsOf(ti)
	l, halves := evexLength(i)
	elem := map[x.Op]int{x.VPMOVM2B: 1, x.VPMOVM2W: 2, x.VPMOVM2D: 4, x.VPMOVM2Q: 8}[i.Op]
	for h := range halves {
		t.expand(t.dstPart(o.reg.reg, h), int(o.rm.reg&7), elem, l, h, false)
	}
	t.vectorWritten(o.reg.reg, halves)
	return true
}

// lowerToMask translates VPMOVB2M and the like: the top bits of the
// elements in an opmask register.
func (t *translator) lowerToMask(ti *tinst) bool {
	i := &ti.inst
	o := operandsOf(ti)
	l, halves := evexLength(i)
	elem := map[x.Op]int{x.VPMOVB2M: 1, x.VPMOVW2M: 2, x.VPMOVD2M: 4, x.VPMOVQ2M: 8}[i.Op]
	var r uint8
	if elem == 2 {
		r = t.temp()
	}
	for h := range halves {
		g := uint8(hB)
		if h == 1 {
			g = hC
		}
		s := t.part(o.rm.reg, h)
		if elem == 2 {
			// Which movemask changes.
			t.vx(1, pp66, l, false, 0, r, xr(s), 0x6f)
			s = r
		}
		t.movemask(elem, l, g, s)
	}
	if halves == 2 {
		t.joinHalves(64 / elem / 2)
	}
	t.movTo(true, kslot(int(o.reg.reg&7)), hB)
	return true
}

// lowerExtract translates VEXTRACTF32X4 and the like.
func (t *translator) lowerExtract(ti *tinst) bool {
	i := &ti.inst
	f := evexOf(i)
	o := operandsOf(ti)
	mask, elem := evexMask(i), int(f.elem)
	vl := evexVL(i)
	lane := 16
	switch i.Op {
	case x.VEXTRACTF32X8, x.VEXTRACTF64X4, x.VEXTRACTI32X8, x.VEXTRACTI64X4:
		lane = 32
	}
	dst := &o.rm
	if dst.mem {
		t.evexMem(ti)
	}
	var v uint8
	if mask != 0 {
		v = t.temp()
	}
	var l byte
	var res uint8
	if lane == 16 {
		idx := o.imm & (vl/16 - 1)
		var s uint8
		if vl == 64 {
			s = t.part(o.reg.reg, idx>>1)
		} else {
			s = t.lo(o.reg.reg)
		}
		res = s
		if idx&1 != 0 {
			res = t.temp()
			t.vextract128(xr(res), s, 1)
		}
	} else {
		l, res = 1, t.part(o.reg.reg, o.imm&1)
	}
	switch {
	case dst.mem && mask != 0:
		t.expand(v, mask, elem, l, 0, false)
		t.vx(2, pp66, l, elem == 8, v, res, xm(hA, 0), 0x8e)
	case dst.mem:
		t.vstore(l, xm(hA, 0), res)
	case mask != 0:
		t.expand(v, mask, elem, l, 0, false)
		t.merge(l, t.dstLo(dst.reg), res, v, i.Zeroing)
	default:
		// VEX clears what is above the destination's 128 or 256 bits.
		t.vx(1, pp66, l, false, 0, t.dstLo(dst.reg), xr(res), 0x6f)
	}
	if !dst.mem {
		t.upperZero(dst.reg)
	}
	return true
}

// lowerInsert translates VINSERTF32X4 and the like of 512 bits; those of
// 256 bits have twins.
func (t *translator) lowerInsert(ti *tinst) bool {
	i := &ti.inst
	f := evexOf(i)
	if evexVL(i) < 64 {
		return t.lowerTwin(ti)
	}
	o := operandsOf(ti)
	mask, elem := evexMask(i), int(f.elem)
	lane := 16
	switch i.Op {
	case x.VINSERTF32X8, x.VINSERTF64X4, x.VINSERTI32X8, x.VINSERTI64X4:
		lane = 32
	}
	if o.rm.mem {
		t.evexMem(ti)
	}
	src := xm(hA, 0)
	if !o.rm.mem {
		src = xr(t.lo(o.rm.reg))
	}
	var r, v uint8
	if mask != 0 {
		r, v = t.temp(), t.temp()
	}
	// The half with the source first: the source may be the destination.
	th := o.imm & 3 >> 1
	if lane == 32 {
		th = o.imm & 1
	}
	for _, h := range []int{th, 1 - th} {
		d := t.dstPart(o.reg.reg, h)
		out := d
		if mask != 0 {
			out = r
		}
		switch {
		case h != th:
			if a := t.part(o.vvvv.reg, h); out != a {
				t.vcopy(1, out, a)
			}
		case lane == 16:
			t.vinsert128(out, t.part(o.vvvv.reg, h), src, byte(o.imm&1))
		case src.mem:
			t.vload(1, out, src)
		default:
			t.vcopy(1, out, src.reg)
		}
		if mask != 0 {
			t.expand(v, mask, elem, 1, h, false)
			t.merge(1, d, r, v, i.Zeroing)
		}
	}
	t.upperFull(o.reg.reg)
	return true
}

// lowerBroadcast translates the broadcasts: of 512 bits one of 256 and a
// copy, and from a general register by way of a vector register.
func (t *translator) lowerBroadcast(ti *tinst) bool {
	i, p := &ti.inst, &ti.p
	f := evexOf(i)
	o := operandsOf(ti)
	l, halves := evexLength(i)
	mask, elem := evexMask(i), int(f.elem)
	gpr := o.rm.kind&15 == eR || o.rm.kind&15 == eRq
	tw := twinOf(i)
	if halves == 1 && !gpr && tw.ok {
		return t.lowerTwin(ti)
	}
	if o.rm.mem {
		t.evexMem(ti)
	}
	var store [2]back
	backs := store[:0]
	src := xm(hA, 0)
	if !o.rm.mem {
		src = xr(t.lo(o.rm.reg))
	}
	if gpr {
		var g uint8
		g, backs = t.field(ti, p.rmField(), hA, backs)
		src = xr(t.temp())
		t.vmovd(o.rm.kind&15 == eRq, src.reg, g)
	}
	d := t.dstLo(o.reg.reg)
	out := d
	var v uint8
	if mask != 0 {
		out, v = t.temp(), t.temp()
	}
	switch {
	case gpr:
		op := map[byte]byte{0x7a: 0x78, 0x7b: 0x79, 0x7c: 0x58}[p.op]
		if o.rm.kind&15 == eRq {
			op = 0x59
		}
		t.vbroadcast(op, l, out, src)
	case i.Op == x.VBROADCASTF32X2 || i.Op == x.VBROADCASTI32X2:
		t.vbroadcast(0x59, l, out, src)
	case i.Op == x.VBROADCASTF32X8 || i.Op == x.VBROADCASTF64X4 || i.Op == x.VBROADCASTI32X8 || i.Op == x.VBROADCASTI64X4:
		t.vload(1, out, src)
	case tw.usable():
		t.vx(tw.m, tw.pp, 1, tw.w, 0, out, src, p.op)
	default:
		return false
	}
	for h := range halves {
		dh := t.dstPart(o.reg.reg, h)
		switch {
		case mask != 0:
			t.expand(v, mask, elem, l, h, false)
			t.merge(l, dh, out, v, i.Zeroing)
		case h == 1:
			t.vcopy(1, dh, out)
		}
	}
	for _, b := range backs {
		t.movTo(true, b.to, b.from)
	}
	t.vectorWritten(o.reg.reg, halves)
	return true
}

// lowerWiden translates VPMOVZX and VPMOVSX of 512 bits as their twins of
// 256, each from its part of the source.
func (t *translator) lowerWiden(ti *tinst) bool {
	i, p := &ti.inst, &ti.p
	f := evexOf(i)
	tw := twinOf(i)
	if !tw.usable() {
		return false
	}
	o := operandsOf(ti)
	mask, elem := evexMask(i), int(f.elem)
	n := evexSize(f.args[1]&0xf0, 64, false) / 2 // of the source for each half
	if o.rm.mem {
		t.evexMem(ti)
	}
	srcs := [2]opnd{xm(hA, 0), xm(hA, int32(n))}
	if !o.rm.mem {
		s := t.lo(o.rm.reg)
		up := t.temp()
		if n == 16 {
			t.vextract128(xr(up), s, 1)
		} else {
			t.vx(1, pp66, 0, false, up, 3, xr(s), 0x73) // vpsrldq up, s, n
			t.raw(byte(n))
		}
		srcs = [2]opnd{xr(s), xr(up)}
	}
	var r, v uint8
	if mask != 0 {
		r, v = t.temp(), t.temp()
	}
	for _, h := range []int{1, 0} {
		d := t.dstPart(o.reg.reg, h)
		out := d
		if mask != 0 {
			out = r
		}
		t.vx(tw.m, tw.pp, 1, tw.w, 0, out, srcs[h], p.op)
		if mask != 0 {
			t.expand(v, mask, elem, 1, h, false)
			t.merge(1, d, r, v, i.Zeroing)
		}
	}
	t.upperFull(o.reg.reg)
	return true
}

// vzeroLow translates VZEROUPPER and VZEROALL, which clear the upper halves
// of ZMM0 to ZMM15 too: in the frame, where the bytes of slotUpper say that
// one may not be zeros.
func (t *translator) vzeroLow(ti *tinst) {
	p := &ti.p
	known := true
	for r := range uint8(16) {
		known = known && t.upper(r) == upZero
	}
	if !t.planning {
		if !known {
			t.mov(true, hC, xr(hRCX))
			t.mov(true, hRCX, slot(slotUpper))
			t.mov(true, hB, slot(slotUpper+1))
			t.lea(true, hRCX, xmi(hRCX, hB, 0, 0)) // bytes of 0, 1 or 2
			zeros := t.jrcxz()
			t.movImm32(hA, 0)
			t.movTo(true, slot(slotUpper), hA)
			t.movTo(true, slot(slotUpper+1), hA)
			t.mov(true, hB, slot(slotRegs))
			t.movImm32(hRCX, 16)
			loop := len(t.b)
			for j := range int32(4) {
				t.movTo(true, xm(hB, frameXMM+32+8*j), hA)
			}
			t.lea(true, hB, xm(hB, 64))
			t.raw(0xe2, byte(loop-len(t.b)-2)) // loop, which changes no flag
			t.bind8(zeros)
			t.mov(true, hRCX, xr(hC))
		}
		t.raw(0xc4, 0xe0|p.esc, p.rex&8<<4|0x78|p.vexLP, p.op)
	}
	for r := range uint8(16) {
		t.setUpper(r, upZero)
	}
}

// vexUpper follows what a VEX instruction wrote: it clears the upper half
// of the ZMM register of its destination.
func (t *translator) vexUpper(ti *tinst) {
	i := &ti.inst
	switch i.Op {
	case x.VPTEST, x.VTESTPS, x.VTESTPD, x.VUCOMISS, x.VUCOMISD, x.VCOMISS, x.VCOMISD, x.VPCMPESTRI, x.VPCMPISTRI:
		return
	case x.VPCMPESTRM, x.VPCMPISTRM:
		t.upperZero(0)
		return
	}
	if n, _, ok := VectorReg(i.Args[0]); ok {
		t.upperZero(uint8(n))
	}
}

// avxLow translates an instruction of AVX on a host without AVX-512.
func (t *translator) avxLow(ti *tinst) bool {
	switch {
	case opmaskOp(ti.inst.Op):
		return t.lowerK(ti)
	case !ti.p.modrm:
		t.vzeroLow(ti)
		return true
	}
	if !t.avx(ti) {
		return false
	}
	t.vexUpper(ti)
	return true
}

// lowerK translates an instruction of opmask registers, which the state
// has, with general registers: without a flag changed, but by KORTEST and
// KTEST.
func (t *translator) lowerK(ti *tinst) bool {
	i, p := &ti.inst, &ti.p
	a := i.Args
	name := i.Op.String()
	width := map[byte]int{'B': 8, 'W': 16, 'D': 32, 'Q': 64}[name[len(name)-1]]
	kreg := func(arg x.Arg) int {
		if r, ok := arg.(x.Reg); ok && r >= x.K0 && r <= x.K7 {
			return int(r - x.K0)
		}
		return -1
	}
	// load reads width bits, zero extended.
	load := func(dst uint8, m opnd, width int) {
		switch width {
		case 8:
			t.movzx8(dst, m)
		case 16:
			t.movzx16(dst, m)
		default:
			t.mov(width == 64, dst, m)
		}
	}
	trunc := func(r uint8) {
		if width < 64 {
			load(r, xr(r), width)
		}
	}
	switch i.Op {
	case x.KMOVB, x.KMOVW, x.KMOVD, x.KMOVQ:
		var store [2]back
		backs := store[:0]
		mem := p.mod != 3
		var m opnd
		if mem && !t.planning {
			if g := t.member(); g != nil {
				m = t.grouped(ti, g)
			} else {
				t.ea(ti)
				t.check(ti, width/8, ti.info.store, false)
				m = xm(hA, 0)
			}
		}
		to, from := kreg(a[0]), kreg(a[1])
		switch {
		case to >= 0 && from >= 0:
			load(hB, kslot(from), width)
			t.movTo(true, kslot(to), hB)
		case to >= 0 && mem:
			load(hB, m, width)
			t.movTo(true, kslot(to), hB)
		case to >= 0:
			var g uint8
			g, backs = t.field(ti, p.rmField(), hA, backs)
			load(hB, xr(g), width)
			t.movTo(true, kslot(to), hB)
		case mem:
			load(hB, kslot(from), width)
			switch width {
			case 8:
				t.ins(0, false, hB, m, 0x88)
			case 16:
				t.ins(0x66, false, hB, m, 0x89)
			default:
				t.movTo(width == 64, m, hB)
			}
		default:
			var g uint8
			g, backs = t.field(ti, p.regField(), hB, backs)
			load(g, kslot(from), width)
		}
		for _, b := range backs {
			t.movTo(true, b.to, b.from)
		}
	case x.KANDB, x.KANDW, x.KANDD, x.KANDQ, x.KANDNB, x.KANDNW, x.KANDND, x.KANDNQ,
		x.KORB, x.KORW, x.KORD, x.KORQ, x.KXORB, x.KXORW, x.KXORD, x.KXORQ,
		x.KXNORB, x.KXNORW, x.KXNORD, x.KXNORQ, x.KADDB, x.KADDW, x.KADDD, x.KADDQ:
		load(hB, kslot(kreg(a[1])), width)
		load(hA, kslot(kreg(a[2])), width)
		switch name[:len(name)-1] {
		case "KAND":
			t.and(hB, hA)
		case "KANDN":
			t.not(true, hB)
			t.and(hB, hA)
		case "KOR":
			t.or(hB, hA)
		case "KXOR", "KXNOR":
			t.mov(true, hC, xr(hB))
			t.and(hC, hA)
			t.or(hB, hA)
			t.not(true, hC)
			t.lea(true, hB, xmi(hB, hC, 0, 1)) // a|b less a&b
			if name[1] == 'X' && name[2] == 'N' {
				t.not(true, hB)
			}
		case "KADD":
			t.lea(true, hB, xmi(hB, hA, 0, 0))
		}
		trunc(hB)
		t.movTo(true, kslot(kreg(a[0])), hB)
	case x.KNOTB, x.KNOTW, x.KNOTD, x.KNOTQ:
		load(hB, kslot(kreg(a[1])), width)
		t.not(true, hB)
		trunc(hB)
		t.movTo(true, kslot(kreg(a[0])), hB)
	case x.KUNPCKBW, x.KUNPCKWD, x.KUNPCKDQ:
		half := width / 2
		load(hB, kslot(kreg(a[2])), half)
		load(hA, kslot(kreg(a[1])), half)
		t.rorx(hA, hA, uint8(64-half))
		t.lea(true, hB, xmi(hB, hA, 0, 0))
		t.movTo(true, kslot(kreg(a[0])), hB)
	case x.KSHIFTLB, x.KSHIFTLW, x.KSHIFTLD, x.KSHIFTLQ, x.KSHIFTRB, x.KSHIFTRW, x.KSHIFTRD, x.KSHIFTRQ:
		count := int(a[2].(x.Imm))
		if count >= width {
			t.movImm32(hB, 0)
		} else {
			load(hB, kslot(kreg(a[1])), width)
			t.movImm32(hA, uint32(count))
			pp := byte(1) // SHLX
			if name[6] == 'R' {
				pp = 3 // SHRX
			}
			t.shiftx(pp, hB, hB, hA)
			trunc(hB)
		}
		t.movTo(true, kslot(kreg(a[0])), hB)
	case x.KORTESTB, x.KORTESTW, x.KORTESTD, x.KORTESTQ:
		// ZF if the OR is zeros, CF if it is all ones, the others clear:
		// POPCNT sets ZF and clears the rest, then the carry of the OR
		// plus 1 at its width.
		load(hB, kslot(kreg(a[0])), width)
		load(hA, kslot(kreg(a[1])), width)
		t.alu(aluOr, true, hB, xr(hA))
		t.popcnt(true, hA, hB)
		if width < 32 {
			t.rorx32(hB, hB, uint8(width))
		}
		t.carryIfOnes(hB, width == 64, uint32(1)<<(32-min(width, 32)))
	case x.KTESTB, x.KTESTW, x.KTESTD, x.KTESTQ:
		// ZF if the AND is zeros, CF if the second ANDN the first is.
		load(hB, kslot(kreg(a[0])), width)
		load(hA, kslot(kreg(a[1])), width)
		t.andn(true, hC, hB, hA)
		t.alu(aluAnd, true, hB, xr(hA))
		t.popcnt(true, hB, hB)
		t.not(true, hC)
		t.carryIfOnes(hC, true, 1)
	default:
		return false
	}
	return true
}

// and and or compute in a, from a and b, without a flag changed.
func (t *translator) and(a, b uint8) {
	t.pext(true, a, a, xr(b))
	t.pdep(true, a, a, xr(b))
}

func (t *translator) or(a, b uint8) {
	t.not(true, a)
	t.not(true, b)
	t.and(a, b)
	t.not(true, a)
}

// carryIfOnes sets CF where v plus add, of 64 bits or of 32, carries, and
// changes no other flag; CF is clear before it. It uses hA.
func (t *translator) carryIfOnes(v uint8, w bool, add uint32) {
	if cpu.X86.HasADX {
		t.movImm32(hA, add)
		t.adcx(w, hA, v)
		return
	}
	t.mov(true, hA, xr(hRCX))
	t.movImm32(hRCX, add)
	t.lea(w, hRCX, xmi(hRCX, v, 0, 0))
	carry := t.jrcxz()
	t.raw(0xeb, 0) // jmp
	skip := len(t.b) - 1
	t.bind8(carry)
	t.raw(0xf9) // stc
	t.bind8(skip)
	t.mov(true, hRCX, xr(hA))
}

// lowerPerm translates the permutes of AVX-512 by a vector of indexes, of
// one table (VPERMD and VPERMPS of 512 bits, VPERMQ and VPERMPD) or of two
// (VPERMI2 and VPERMT2): VPERMD or VPERMILPS of each table and its halves,
// and blends by the bits of the indexes that choose among them.
func (t *translator) lowerPerm(ti *tinst) bool {
	i := &ti.inst
	f := evexOf(i)
	o := operandsOf(ti)
	l, halves := evexLength(i)
	vl, mask, elem := evexVL(i), evexMask(i), int(f.elem)
	if elem != 4 && elem != 8 {
		return false
	}
	var index, t1, t2 *eopnd // the indexes, and the tables
	switch i.Op {
	case x.VPERMI2D, x.VPERMI2Q, x.VPERMI2PS, x.VPERMI2PD:
		index, t1, t2 = &o.reg, &o.vvvv, &o.rm
	case x.VPERMT2D, x.VPERMT2Q, x.VPERMT2PS, x.VPERMT2PD:
		index, t1, t2 = &o.vvvv, &o.reg, &o.rm
	default:
		index, t1 = &o.vvvv, &o.rm
	}
	if o.rm.mem {
		t.evexMem(ti)
	}
	var bcast uint8
	if i.Broadcast {
		bcast = t.temp()
		t.vbroadcast(broadcastOp[f.bcst], l, bcast, xm(hA, 0))
	}
	// Half h of a table, or all of it.
	table := func(e *eopnd, h int) opnd {
		switch {
		case e.mem && i.Broadcast:
			return xr(bcast)
		case e.mem:
			return xm(hA, 32*int32(h))
		case halves == 1:
			return xr(t.lo(e.reg))
		}
		return xr(t.part(e.reg, h))
	}
	// The bit of each index that chooses a half of 256 bits, or the second
	// of two tables of 128.
	bit := byte(3)
	if elem == 8 {
		bit = 2
	}
	if vl == 16 {
		bit--
	}
	shift := func(m, idx uint8, b byte) {
		if elem == 4 {
			t.vx(1, pp66, l, false, m, 6, xr(idx), 0x72) // vpslld
			t.raw(31 - b)
		} else {
			t.vx(1, pp66, l, false, m, 6, xr(idx), 0x73) // vpsllq
			t.raw(63 - b)
		}
	}
	blend := func(dst, s0 uint8, s1 uint8, m uint8) {
		t.vx(3, pp66, l, false, s0, dst, xr(s1), 0x4a+byte(elem/8)) // vblendvps, vblendvpd
		t.raw(m << 4)
	}
	// permute puts in dst the elements of tab that p chooses.
	permute := func(dst, p uint8, tab opnd) {
		switch {
		case vl > 16:
			t.vx(2, pp66, l, false, p, dst, tab, 0x36) // vpermd
		case elem == 4:
			if tab.mem {
				t.vload(0, dst, tab)
				tab = xr(dst)
			}
			t.vx(2, pp66, 0, false, tab.reg, dst, xr(p), 0x0c) // vpermilps
		default:
			if tab.mem {
				t.vload(0, dst, tab)
				tab = xr(dst)
			}
			t.vx(2, pp66, 0, false, tab.reg, dst, xr(p), 0x0d) // vpermilpd
		}
	}
	p, a, b, m := t.temp(), t.temp(), t.temp(), t.temp()
	var c uint8
	if t2 != nil && halves == 2 {
		c = t.temp()
	}
	var res [2]uint8
	for h := range halves {
		res[h] = t.temp()
	}
	for h := range halves {
		idx := t.part(index.reg, h)
		if halves == 1 {
			idx = t.lo(index.reg)
		}
		// The indexes as VPERMD or VPERMILPS and VPERMILPD take them.
		switch {
		case elem == 4:
			t.vcopy(l, p, idx)
		case vl == 16:
			t.vx(1, pp66, 0, false, idx, p, xr(idx), 0xd4) // vpaddq
		default:
			t.vx(1, pp66, l, false, idx, p, xr(idx), 0xd4)
			t.vx(1, pp66, l, false, 0, p, xr(p), 0x70) // vpshufd
			t.raw(0xa0)
			t.vc(1, pp66, l, false, p, p, cPair, 0xfe) // vpaddd
		}
		r := res[h]
		switch {
		case t2 == nil && halves == 1:
			permute(r, p, table(t1, 0))
		case t2 == nil:
			permute(a, p, table(t1, 0))
			permute(b, p, table(t1, 1))
			shift(m, idx, bit)
			blend(r, a, b, m)
		case halves == 1:
			permute(a, p, table(t1, 0))
			permute(b, p, table(t2, 0))
			shift(m, idx, bit)
			blend(r, a, b, m)
		default:
			permute(a, p, table(t1, 0))
			permute(b, p, table(t1, 1))
			shift(m, idx, bit)
			blend(a, a, b, m)
			permute(b, p, table(t2, 0))
			permute(c, p, table(t2, 1))
			blend(b, b, c, m)
			shift(m, idx, bit+1)
			blend(r, a, b, m)
		}
	}
	// Then the destination, which may be a source too.
	var v uint8
	if mask != 0 {
		v = t.temp()
	}
	for h := range halves {
		d := t.dstPart(o.reg.reg, h)
		if mask != 0 {
			t.expand(v, mask, elem, l, h, false)
			t.merge(l, d, res[h], v, i.Zeroing)
		} else {
			t.vx(1, pp66, l, false, 0, d, xr(res[h]), 0x6f)
		}
	}
	t.vectorWritten(o.reg.reg, halves)
	return true
}

// lowerFromUnsigned translates VCVTUSI2SS and VCVTUSI2SD of 32 bits as
// VCVTSI2SS and VCVTSI2SD of the number zero extended to 64 bits.
func (t *translator) lowerFromUnsigned(ti *tinst) bool {
	i, p := &ti.inst, &ti.p
	o := operandsOf(ti)
	if p.rex&8 != 0 {
		return t.fromUnsigned64(ti)
	}
	if o.rm.mem {
		t.evexMem(ti)
		t.mov(false, hB, xm(hA, 0))
	} else {
		var store [2]back
		g, _ := t.field(ti, p.rmField(), hB, store[:0])
		t.mov(false, hB, xr(g))
	}
	pp := byte(ppF3)
	if i.Op == x.VCVTUSI2SD {
		pp = ppF2
	}
	t.vx(1, pp, 0, true, t.lo(o.vvvv.reg), t.dstLo(o.reg.reg), xr(hB), 0x2a)
	t.upperZero(o.reg.reg)
	return true
}
