package x64

import (
	"slices"

	x "golang.org/x/arch/x86/x86asm"
)

// More of AVX-512 on a host without it (translate_evex_amd64.go): what has
// no twin of AVX2, computed with a few of its instructions.

// sanitized reports whether the elements that an opmask leaves out of an
// instruction of floating point may compute 1.0 instead (lowerTwin): its
// sources and its destination have elements of one size.
func sanitized(op x.Op) bool {
	if c, ok := evexConversions[op]; ok {
		return c.from == c.to
	}
	switch op {
	case x.VADDPS, x.VADDPD, x.VADDSS, x.VADDSD, x.VSUBPS, x.VSUBPD, x.VSUBSS, x.VSUBSD,
		x.VMULPS, x.VMULPD, x.VMULSS, x.VMULSD, x.VDIVPS, x.VDIVPD, x.VDIVSS, x.VDIVSD,
		x.VMINPS, x.VMINPD, x.VMINSS, x.VMINSD, x.VMAXPS, x.VMAXPD, x.VMAXSS, x.VMAXSD,
		x.VSQRTPS, x.VSQRTPD, x.VSQRTSS, x.VSQRTSD,
		x.VRNDSCALEPS, x.VRNDSCALEPD, x.VRNDSCALESS, x.VRNDSCALESD:
		return true
	}
	return slices.Contains(fmaOps, op)
}

// lowerEach translates an instruction that computes each element of its
// result from the same element of each source, or from all of a count in
// an XMM register or memory of 16 bytes: compute writes res from the
// sources a and b (b 0 where there is one). With zero, the elements of a
// single source that the opmask leaves out are zeros.
func (t *translator) lowerEach(ti *tinst, zero bool, compute func(l byte, res, a, b uint8)) bool {
	i := &ti.inst
	f := evexOf(i)
	o := operandsOf(ti)
	l, halves := evexLength(i)
	mask := evexMask(i)
	if o.dst == nil || !o.dst.vector() || o.dst.kind&0xf0 != zFull || f.flags&efScalar != 0 {
		return false
	}
	var srcs []*eopnd
	for _, e := range []*eopnd{&o.vvvv, &o.rm} {
		if e.kind != 0 && e != o.dst {
			srcs = append(srcs, e)
		}
	}
	if o.rm.mem {
		t.evexMem(ti)
	}
	// A source that is the same for each half, or that memory has, in a
	// register of its own.
	var regs [2]uint8
	for k, e := range srcs {
		switch {
		case e.mem && i.Broadcast:
			regs[k] = t.temp()
			t.vbroadcast(broadcastOp[f.bcst], l, regs[k], xm(hA, 0))
		case e.kind&0xf0 == z128:
			regs[k] = t.temp()
			if e.mem {
				t.vload(0, regs[k], xm(hA, 0))
			} else {
				t.vcopy(0, regs[k], t.lo(e.reg))
			}
		case e.kind&0xf0 != zFull:
			return false
		case e.mem:
			regs[k] = t.temp()
		}
	}
	res := t.temp()
	var v, z uint8
	if mask != 0 {
		v = t.temp()
		if zero {
			z = t.temp()
		}
	}
	for h := range halves {
		var ab [2]uint8
		for k, e := range srcs {
			switch {
			case e.mem && !i.Broadcast && e.kind&0xf0 == zFull:
				t.vload(l, regs[k], xm(hA, 32*int32(h)))
				ab[k] = regs[k]
			case regs[k] != 0:
				ab[k] = regs[k]
			default:
				ab[k] = t.part(e.reg, h)
			}
		}
		if mask != 0 {
			t.expand(v, mask, int(f.elem), l, h, false)
		}
		if z != 0 {
			t.vlogic(vAnd, l, z, ab[0], xr(v))
			ab[0] = z
		}
		compute(l, res, ab[0], ab[1])
		d := t.dstPart(o.dst.reg, h)
		if mask != 0 {
			t.merge(l, d, res, v, i.Zeroing)
		} else {
			t.vcopy(l, d, res)
		}
	}
	if halves == 2 {
		t.upperFull(o.dst.reg)
	} else {
		t.upperZero(o.dst.reg)
	}
	return true
}

// Instructions of AVX2 by their opcode.
const (
	opSubD, opAddQ, opSubQ  = 0xfa, 0xd4, 0xfb
	opMulUDQ                = 0xf4             // vpmuludq
	opShiftD, opShiftQ      = 0x72, 0x73       // by a constant: /2 right, /6 left
	opSrlQ                  = 0xd3             // vpsrlq by an XMM register
	opCmpGtQ                = 0x37             // of 0f 38
	opSrlV, opSravD, opSllV = 0x45, 0x46, 0x47 // of 0f 38, W1 for quadwords
)

// shift emits a shift of each element of src by n into dst.
func (t *translator) shift(op, digit, l byte, dst, src uint8, n int) {
	t.vx(1, pp66, l, false, dst, digit, xr(src), op)
	t.raw(byte(n))
}

// signs sets the quadwords of s that are negative in a, and clears the
// others.
func (t *translator) signs(l byte, s, a uint8) {
	t.vzero(s)
	t.vx(2, pp66, l, false, s, s, xr(a), opCmpGtQ)
}

// lowerInts translates the operations on quadwords that AVX2 lacks, and
// the rotations.
func (t *translator) lowerInts(ti *tinst) bool {
	i := &ti.inst
	imm := operandsOf(ti).imm
	q := evexOf(i).elem == 8
	w, lg, opS, sub := 32, 5, byte(opShiftD), byte(opSubD)
	if q {
		w, lg, opS, sub = 64, 6, opShiftQ, opSubQ
	}
	var s, u, z uint8
	switch i.Op {
	case x.VPMULLQ, x.VPROLVD, x.VPROLVQ, x.VPRORVD, x.VPRORVQ:
		s, u, z = t.temp(), t.temp(), t.temp()
	case x.VPMAXUQ, x.VPMINUQ:
		s, u = t.temp(), t.temp()
	default:
		s = t.temp()
	}
	return t.lowerEach(ti, false, func(l byte, res, a, b uint8) {
		switch i.Op {
		case x.VPSRAQ, x.VPSRAVQ:
			// A negative element complemented is not, and shifted in are
			// zeros, which it complemented again makes ones, as many as
			// all of it for a count of 64 or more.
			t.signs(l, s, a)
			t.vlogic(vXor, l, res, a, xr(s))
			switch {
			case imm >= 0:
				t.shift(opShiftQ, 2, l, res, res, imm)
			case i.Op == x.VPSRAQ:
				t.vx(1, pp66, l, false, res, res, xr(b), opSrlQ)
			default:
				t.vx(2, pp66, l, true, res, res, xr(b), opSrlV)
			}
			t.vlogic(vXor, l, res, res, xr(s))
		case x.VPABSQ:
			t.signs(l, s, a)
			t.vlogic(vXor, l, res, a, xr(s))
			t.vx(1, pp66, l, false, res, res, xr(s), opSubQ)
		case x.VPMAXSQ, x.VPMINSQ, x.VPMAXUQ, x.VPMINUQ:
			if i.Op == x.VPMAXUQ || i.Op == x.VPMINUQ {
				t.vc(1, pp66, l, false, a, s, cSign8, vXor)
				t.vc(1, pp66, l, false, b, u, cSign8, vXor)
				t.vx(2, pp66, l, false, s, s, xr(u), opCmpGtQ)
			} else {
				t.vx(2, pp66, l, false, a, s, xr(b), opCmpGtQ)
			}
			if i.Op == x.VPMAXSQ || i.Op == x.VPMAXUQ {
				t.vblend(l, res, b, xr(a), s)
			} else {
				t.vblend(l, res, a, xr(b), s)
			}
		case x.VPMULLQ:
			// al·bl + (ah·bl + al·bh)<<32.
			t.shift(opShiftQ, 2, l, s, a, 32)
			t.vx(1, pp66, l, false, s, s, xr(b), opMulUDQ)
			t.shift(opShiftQ, 2, l, u, b, 32)
			t.vx(1, pp66, l, false, u, u, xr(a), opMulUDQ)
			t.vx(1, pp66, l, false, s, s, xr(u), opAddQ)
			t.shift(opShiftQ, 6, l, s, s, 32)
			t.vx(1, pp66, l, false, a, res, xr(b), opMulUDQ)
			t.vx(1, pp66, l, false, res, res, xr(s), opAddQ)
		case x.VPROLD, x.VPROLQ, x.VPRORD, x.VPRORQ:
			n := imm & (w - 1)
			if i.Op == x.VPRORD || i.Op == x.VPRORQ {
				n = -n & (w - 1)
			}
			if n == 0 {
				t.vcopy(l, res, a)
				break
			}
			t.shift(opS, 6, l, res, a, n)
			t.shift(opS, 2, l, s, a, w-n)
			t.vlogic(vOr, l, res, res, xr(s))
		default:
			// By the count modulo the width to one side, and by its
			// negation to the other.
			left, right := s, u
			if i.Op == x.VPRORVD || i.Op == x.VPRORVQ {
				left, right = u, s
			}
			t.vones(z)
			t.shift(opS, 2, l, z, z, w-lg)
			t.vlogic(vAnd, l, s, b, xr(z))
			t.vzero(u)
			t.vx(1, pp66, l, false, u, u, xr(b), sub)
			t.vlogic(vAnd, l, u, u, xr(z))
			t.vx(2, pp66, l, q, a, res, xr(left), opSllV)
			t.vx(2, pp66, l, q, a, z, xr(right), opSrlV)
			t.vlogic(vOr, l, res, res, xr(z))
		}
	})
}

// put writes the result of each half, in out, to vector register r, as the
// opmask selects with v for its vector.
func (t *translator) put(i *x.Inst, r uint8, out [2]uint8, l byte, halves int, v uint8) {
	mask, elem := evexMask(i), int(evexOf(i).elem)
	for h := range halves {
		d := t.dstPart(r, h)
		if mask != 0 {
			t.expand(v, mask, elem, l, h, false)
			t.merge(l, d, out[h], v, i.Zeroing)
		} else {
			t.vcopy(l, d, out[h])
		}
	}
	t.vectorWritten(r, halves)
}

// lowerShuffle translates VSHUFF32X4 and the like: lanes of 128 bits of
// the first source and then of the second, as the constant says, by
// VPERM2I128.
func (t *translator) lowerShuffle(ti *tinst) bool {
	i := &ti.inst
	f := evexOf(i)
	o := operandsOf(ti)
	l, halves := evexLength(i)
	if o.rm.mem {
		t.evexMem(ti)
	}
	var bc uint8
	if i.Broadcast {
		bc = t.temp()
		t.vbroadcast(broadcastOp[f.bcst], 1, bc, xm(hA, 0))
	}
	var v uint8
	if evexMask(i) != 0 {
		v = t.temp()
	}
	var out [2]uint8
	for h := range halves {
		out[h] = t.dstLo(o.reg.reg)
		if v != 0 || halves == 2 {
			out[h] = t.temp()
		}
	}
	perm := func(out, a uint8, b opnd, x, y int) {
		t.vx(3, pp66, 1, false, a, out, b, 0x46)
		t.raw(byte(x | (2+y)<<4))
	}
	b := func(h int) opnd {
		switch {
		case i.Broadcast:
			return xr(bc)
		case o.rm.mem:
			return xm(hA, 32*int32(h))
		}
		return xr(t.part(o.rm.reg, h))
	}
	imm := o.imm
	if halves == 1 {
		perm(out[0], t.lo(o.vvvv.reg), b(0), imm&1, imm>>1&1)
	} else {
		x0, y0, x1, y1 := imm&3, imm>>2&3, imm>>4&3, imm>>6&3
		a := t.part(o.vvvv.reg, x0>>1)
		perm(out[0], a, xr(t.part(o.vvvv.reg, y0>>1)), x0&1, y0&1)
		switch {
		case i.Broadcast:
			t.vcopy(1, out[1], bc)
		case o.rm.mem:
			t.vload(0, out[1], xm(hA, 16*int32(x1)))
			t.vinsert128(out[1], out[1], xm(hA, 16*int32(y1)), 1)
		default:
			perm(out[1], t.part(o.rm.reg, x1>>1), xr(t.part(o.rm.reg, y1>>1)), x1&1, y1&1)
		}
	}
	t.put(i, o.reg.reg, out, l, halves, v)
	return true
}

// splat puts v in each quadword of vector register r, by way of hB.
func (t *translator) splat(l byte, r uint8, v uint64) {
	t.raw(0x48|hB>>3, 0xb8|hB&7) // mov hB, imm64
	t.b = le.AppendUint64(t.b, v)
	t.vmovd(true, r, hB)
	t.vbroadcast(0x59, l, r, xr(r))
}

// vpermq emits VPERMQ of a register by the constant c.
func (t *translator) vpermq(dst, src uint8, c byte) {
	t.vx(3, pp66, 1, true, 0, dst, xr(src), 0x00)
	t.raw(c)
}

// lowerNarrow translates VPMOVWB and the like: each element in fewer
// bytes, its low ones or saturated. Words and doublewords are packed, by
// VPACKUS where they are first made the narrow element's; quadwords are
// clamped and shuffled.
func (t *translator) lowerNarrow(ti *tinst) bool {
	i := &ti.inst
	e := evexNarrowing[i.Op]
	from, to := e.from, int(evexOf(i).elem)
	o := operandsOf(ti)
	l, halves := evexLength(i)
	mask := evexMask(i)
	n := 16 << l * halves / from * to // the bytes of the result
	dst := &o.rm
	if dst.mem && mask != 0 && to < 4 && t.e != nil && t.e.c.shared {
		return false
	}
	if dst.mem {
		t.evexMem(ti)
	}
	var w [2]uint8
	for h := range halves {
		w[h] = t.temp()
	}
	r := t.temp()
	low := map[int]int{1: cLow4, 2: cLow16}[to]
	pack := func(from int, l byte, dst, a, b uint8) {
		switch {
		case from == 2 && e.sat == 's':
			t.vx(1, pp66, l, false, a, dst, xr(b), 0x63) // vpacksswb
		case from == 2:
			t.vx(1, pp66, l, false, a, dst, xr(b), 0x67) // vpackuswb
		case e.sat == 's':
			t.vx(1, pp66, l, false, a, dst, xr(b), 0x6b) // vpackssdw
		default:
			t.vx(2, pp66, l, false, a, dst, xr(b), 0x2b) // vpackusdw
		}
	}
	switch {
	case from < 8:
		for h := range halves {
			x := t.part(o.reg.reg, h)
			switch {
			case e.sat == 's':
				w[h] = x
			case e.sat == 'u' && from == 2:
				t.vc(2, pp66, l, false, x, w[h], cLow8, 0x3a) // vpminuw
			case e.sat == 'u':
				t.vc(2, pp66, l, false, x, w[h], low, 0x3b) // vpminud
			case from == 2:
				t.vc(1, pp66, l, false, x, w[h], cLow8, vAnd)
			default:
				t.vc(1, pp66, l, false, x, w[h], low, vAnd)
			}
		}
		pack(from, l, r, w[0], w[halves-1])
		if l == 1 {
			t.vpermq(r, r, 0xd8)
		}
		if from == 4 && to == 1 {
			pack(2, byte(halves-1), r, r, r)
			if halves == 2 {
				t.vpermq(r, r, 0xd8)
			}
		}
	default:
		var c, d, m uint8
		if e.sat != 0 {
			c, m = t.temp(), t.temp()
		}
		switch e.sat {
		case 's':
			d = t.temp()
			t.splat(l, c, 1<<(8*to-1)-1)
			t.splat(l, d, ^uint64(0)<<(8*to-1))
		case 'u':
			t.splat(l, c, 1<<(8*to)-1^1<<63)
		}
		y := [2]uint8{t.part(o.reg.reg, 0), 0}
		if halves == 2 {
			y[1] = t.part(o.reg.reg, 1)
		}
		for h := range halves {
			x := y[h]
			switch e.sat {
			case 's':
				t.vx(2, pp66, l, false, x, m, xr(c), opCmpGtQ)
				t.vblend(l, w[h], x, xr(c), m)
				t.vx(2, pp66, l, false, d, m, xr(w[h]), opCmpGtQ)
				t.vblend(l, w[h], w[h], xr(d), m)
				y[h] = w[h]
			case 'u':
				// All ones where it is more, whose low bytes are the most.
				t.vc(1, pp66, l, false, x, m, cSign8, vXor)
				t.vx(2, pp66, l, false, m, m, xr(c), opCmpGtQ)
				t.vlogic(vOr, l, w[h], x, xr(m))
				y[h] = w[h]
			}
		}
		for h := range halves {
			if to == 4 {
				t.vx(1, pp66, l, false, 0, w[h], xr(y[h]), 0x70) // vpshufd
				t.raw(0x08)
				if l == 1 {
					t.vpermq(w[h], w[h], 0x08)
				}
			} else {
				t.vc(2, pp66, l, false, y[h], w[h], cNarrowQ+64*(to-1)+32*h, 0x00) // vpshufb
			}
		}
		switch {
		case to == 4 && halves == 2:
			t.vinsert128(r, w[0], xr(w[1]), 1)
		case to == 4 || l == 0:
			r = w[0]
		default:
			if halves == 2 {
				t.vlogic(vOr, 1, w[0], w[0], xr(w[1]))
			}
			t.vextract128(xr(r), w[0], 1)
			t.vlogic(vOr, 0, r, r, xr(w[0]))
		}
	}
	// The result is the low n bytes of r.
	ln := byte(0)
	if n > 16 {
		ln = 1
	}
	var v uint8
	if mask != 0 {
		v = t.temp()
		t.expand(v, mask, to, ln, 0, false)
	}
	if !dst.mem {
		d := t.dstLo(dst.reg)
		if mask != 0 {
			t.merge(ln, d, r, v, i.Zeroing)
		} else {
			t.vcopy(ln, d, r)
		}
		t.clear(d, n)
		t.upperZero(dst.reg)
		return true
	}
	m := xm(hA, 0)
	switch {
	case mask == 0:
		t.storeN(m, r, n)
	case to >= 4:
		t.clear(v, n)
		t.vx(2, pp66, ln, to == 8, v, r, m, 0x8e) // vpmaskmovd
	default:
		tmp := t.temp()
		t.loadN(tmp, m, n)
		t.vblend(ln, tmp, tmp, xr(r), v)
		t.storeN(m, tmp, n)
	}
	return true
}

// clear clears the bytes of XMM register r from the nth on.
func (t *translator) clear(r uint8, n int) {
	switch {
	case n >= 16:
	case n == 8:
		t.vx(1, ppF3, 0, false, 0, r, xr(r), 0x7e) // vmovq
	default:
		t.shift(0x73, 7, 0, r, r, 16-n) // vpslldq
		t.shift(0x73, 3, 0, r, r, 16-n) // vpsrldq
	}
}

// loadN and storeN move the low n bytes of a vector register: 2 to 32.
func (t *translator) loadN(r uint8, m opnd, n int) {
	switch n {
	case 2:
		t.vbroadcast(0x79, 0, r, m) // vpbroadcastw
	case 4:
		t.vx(1, pp66, 0, false, 0, r, m, 0x6e) // vmovd
	case 8:
		t.vx(1, ppF3, 0, false, 0, r, m, 0x7e) // vmovq
	default:
		t.vload(byte(n/32), r, m)
	}
}

func (t *translator) storeN(m opnd, r uint8, n int) {
	switch n {
	case 2:
		t.vx(3, pp66, 0, false, 0, r, m, 0x15) // vpextrw
		t.raw(0)
	case 4:
		t.vx(1, pp66, 0, false, 0, r, m, 0x7e) // vmovd
	case 8:
		t.vx(1, pp66, 0, false, 0, r, m, 0xd6) // vmovq
	default:
		t.vstore(byte(n/32), m, r)
	}
}

// vci is vc of an instruction with a constant byte, imm.
func (t *translator) vci(m, pp, l byte, w bool, vvvv, reg uint8, off int, op, imm byte) {
	t.vc(m, pp, l, w, vvvv, reg, off, op)
	at := len(t.b) - 4
	le.PutUint32(t.b[at:], le.Uint32(t.b[at:])-1)
	t.raw(imm)
}

// lowerFromInt translates VCVTQQ2PD and VCVTUQQ2PD (quadsToDoubles), and
// VCVTUDQ2PS: the float of the upper word of each doubleword times 1<<16,
// plus that of the lower one.
func (t *translator) lowerFromInt(ti *tinst) bool {
	i := &ti.inst
	x1, x2 := t.temp(), t.temp()
	var z uint8
	if i.Op != x.VCVTUDQ2PS {
		z = t.temp()
	}
	return t.lowerEach(ti, true, func(l byte, res, a, _ uint8) {
		if i.Op != x.VCVTUDQ2PS {
			t.quadsToDoubles(i.Op == x.VCVTQQ2PD, l, res, a, x1, x2, z)
			return
		}
		t.vc(1, pp66, l, false, a, x1, cLow16, vAnd)
		t.vx(1, ppNone, l, false, 0, x1, xr(x1), 0x5b) // vcvtdq2ps
		t.shift(opShiftD, 2, l, x2, a, 16)
		t.vx(1, ppNone, l, false, 0, x2, xr(x2), 0x5b)
		t.vc(1, ppNone, l, false, x2, x2, cF16, 0x59)    // vmulps
		t.vx(1, ppNone, l, false, x2, res, xr(x1), 0x58) // vaddps
	})
}

// quadsToDoubles converts the quadwords of a, signed or not, to doubles in
// res, with x1, x2 and z, of which res may be x2: it adds the double of
// the upper bits of each to that of the lower ones, both exact, by way of
// constants.
func (t *translator) quadsToDoubles(signed bool, l byte, res, a, x1, x2, z uint8) {
	t.vzero(z)
	if signed {
		// 3<<67, in its units of 1<<16, plus the upper 16 bits, signed,
		// shifted by 32.
		t.shift(opShiftD, 4, l, x1, a, 16) // vpsrad
		t.blendw(l, x1, x1, z, 0x33)
		t.vc(1, pp66, l, false, x1, x1, cQ67, opAddQ)
		t.vci(3, pp66, l, false, a, x2, cQ67+64, 0x0e, 0x88) // vpblendw: 1<<52 + the lower 48 bits
		t.vc(1, pp66, l, false, x1, x1, cQ67+32, 0x5c)       // vsubpd
	} else {
		t.shift(opShiftQ, 2, l, x1, a, 32)
		t.vc(1, pp66, l, false, x1, x1, cQ67+96, vOr)
		t.vci(3, pp66, l, false, a, x2, cQ67+64, 0x0e, 0xcc)
		t.vc(1, pp66, l, false, x1, x1, cQ67+128, 0x5c)
	}
	t.vx(1, pp66, l, false, x1, res, xr(x2), 0x58) // vaddpd
	// Of 0, +0 when it rounds down too.
	t.vx(2, pp66, l, false, a, x1, xr(z), 0x29) // vpcmpeqq
	t.vlogic(vAndn, l, res, x1, xr(res))
}

// lowerConvert translates a conversion of 512 bits between elements of 4
// bytes and of 8 as its twin of each half of the wider side. With an
// opmask, it converts 1.0 in the elements that it leaves out.
func (t *translator) lowerConvert(ti *tinst) bool {
	i, p := &ti.inst, &ti.p
	f := evexOf(i)
	c := evexConversions[i.Op]
	tw := twinOf(i)
	if !tw.usable() || c.from+c.to != 12 {
		return false
	}
	o := operandsOf(ti)
	mask := evexMask(i)
	if o.rm.mem {
		t.evexMem(ti)
	}
	var bc, v, one, s uint8
	if i.Broadcast {
		bc = t.temp()
		t.vbroadcast(broadcastOp[f.bcst], 1, bc, xm(hA, 0))
	}
	if mask != 0 {
		v = t.temp()
	}
	float := mask != 0 && !c.fromInt
	if float {
		one, s = t.temp(), t.temp()
		k := cF1
		if c.from == 8 {
			k = cD1
		}
		t.vc(1, ppNone, 1, false, 0, one, k, 0x10) // vmovups
	}
	out := [2]uint8{t.temp(), t.temp()}
	src := func(h int) opnd {
		switch {
		case i.Broadcast:
			return xr(bc)
		case o.rm.mem:
			return xm(hA, 32*int32(h))
		}
		return xr(t.part(o.rm.reg, h))
	}
	if c.from < c.to {
		sv := src(0)
		if float {
			t.expand(v, mask, 4, 1, 0, false)
			t.vblend(1, s, one, sv, v)
			sv = xr(s)
		}
		t.vx(tw.m, tw.pp, 1, tw.w, 0, out[0], sv, p.op)
		if sv.mem {
			sv.disp += 16
		} else {
			t.vextract128(xr(out[1]), sv.reg, 1)
			sv = xr(out[1])
		}
		t.vx(tw.m, tw.pp, 1, tw.w, 0, out[1], sv, p.op)
		t.put(i, o.reg.reg, out, 1, 2, v)
		return true
	}
	for h := range 2 {
		sv := src(h)
		if float {
			t.expand(v, mask, 8, 1, h, false)
			t.vblend(1, s, one, sv, v)
			sv = xr(s)
		}
		t.vx(tw.m, tw.pp, 1, tw.w, 0, out[h], sv, p.op)
	}
	t.vinsert128(out[0], out[0], xr(out[1]), 1)
	t.put(i, o.reg.reg, out, 1, 1, v)
	return true
}

// blendps emits VBLENDVPS: dst has s1 where the doubleword of m has its
// top bit set, else s0.
func (t *translator) blendps(l byte, dst, s0, s1, m uint8) {
	t.vx(3, pp66, l, false, s0, dst, xr(s1), 0x4a)
	t.raw(m << 4)
}

// blendw emits VPBLENDW of the constant c.
func (t *translator) blendw(l byte, dst, s0, s1 uint8, c byte) {
	t.vx(3, pp66, l, false, s0, dst, xr(s1), 0x0e)
	t.raw(c)
}

// lowerShiftW translates VPSLLVW, VPSRLVW and VPSRAVW: the even and the
// odd words of each doubleword shifted as doublewords.
func (t *translator) lowerShiftW(ti *tinst) bool {
	i := &ti.inst
	c0, c1, w := t.temp(), t.temp(), t.temp()
	return t.lowerEach(ti, false, func(l byte, res, a, b uint8) {
		t.vc(1, pp66, l, false, b, c0, cLow16, vAnd)
		t.shift(opShiftD, 2, l, c1, b, 16)
		switch i.Op {
		case x.VPSLLVW:
			t.vx(2, pp66, l, false, a, res, xr(c0), opSllV)
			t.shift(opShiftD, 2, l, w, a, 16)
			t.shift(opShiftD, 6, l, w, w, 16)
			t.vx(2, pp66, l, false, w, w, xr(c1), opSllV)
		case x.VPSRLVW:
			t.vc(1, pp66, l, false, a, w, cLow16, vAnd)
			t.vx(2, pp66, l, false, w, res, xr(c0), opSrlV)
			t.vx(2, pp66, l, false, a, w, xr(c1), opSrlV)
		default:
			t.shift(opShiftD, 6, l, w, a, 16)
			t.vx(2, pp66, l, false, w, w, xr(c0), opSravD)
			t.shift(opShiftD, 2, l, res, w, 16)
			t.vx(2, pp66, l, false, a, w, xr(c1), opSravD)
		}
		t.blendw(l, res, res, w, 0xaa)
	})
}

// lowerPermW translates VPERMW, VPERMT2W and VPERMI2W: words that the
// words of an index pick from a table, or from two. The even words of the
// result and the odd ones are picked apart, each from the doubleword that
// has it: VPERMD of each part of 256 bits of the tables, or VPERMILPS of
// 128, blends by the bits of the index that pick the part, and the word.
func (t *translator) lowerPermW(ti *tinst) bool {
	i := &ti.inst
	o := operandsOf(ti)
	l, halves := evexLength(i)
	if o.rm.mem {
		t.evexMem(ti)
	}
	idx, tabs := &o.vvvv, []*eopnd{&o.reg, &o.rm}
	switch i.Op {
	case x.VPERMW:
		tabs = tabs[1:]
	case x.VPERMI2W:
		idx, tabs = &o.reg, []*eopnd{&o.vvvv, &o.rm}
	}
	var s []opnd
	for _, e := range tabs {
		for h := range halves {
			switch {
			case e.mem && l == 0:
				r := t.temp()
				t.vload(0, r, xm(hA, 0))
				s = append(s, xr(r))
			case e.mem:
				s = append(s, xm(hA, 32*int32(h)))
			default:
				s = append(s, xr(t.part(e.reg, h)))
			}
		}
	}
	db := 3 // the bits of the index that pick a doubleword
	if l == 0 {
		db = 2
	}
	perm := func(dst, e uint8, src opnd) {
		if l == 0 {
			t.vx(2, pp66, 0, false, src.reg, dst, xr(e), 0x0c) // vpermilps
		} else {
			t.vx(2, pp66, 1, false, e, dst, src, 0x36) // vpermd
		}
	}
	var v uint8
	if evexMask(i) != 0 {
		v = t.temp()
	}
	e, r, q, m := t.temp(), t.temp(), t.temp(), t.temp()
	var p uint8
	if len(s) == 4 {
		p = t.temp()
	}
	var out [2]uint8
	for h := range halves {
		out[h] = t.temp()
	}
	for h := range halves {
		d := t.part(idx.reg, h)
		for odd := range 2 {
			sh := 16 * odd
			t.shift(opShiftD, 2, l, e, d, 1+sh)
			perm(r, e, s[0])
			if len(s) >= 2 {
				perm(q, e, s[1])
				t.shift(opShiftD, 6, l, m, d, 31-(db+1+sh))
				t.blendps(l, r, r, q, m)
			}
			if len(s) == 4 {
				perm(q, e, s[2])
				perm(p, e, s[3])
				t.blendps(l, q, q, p, m)
				t.shift(opShiftD, 6, l, m, d, 31-(db+2+sh))
				t.blendps(l, r, r, q, m)
			}
			if odd == 0 {
				t.shift(opShiftD, 2, l, q, r, 16)
				t.shift(opShiftD, 6, l, m, d, 31)
				t.blendps(l, out[h], r, q, m)
			} else {
				t.shift(opShiftD, 6, l, q, r, 16)
				t.shift(opShiftD, 6, l, m, d, 15)
				t.blendps(l, r, q, r, m)
				t.blendw(l, out[h], out[h], r, 0xaa)
			}
		}
	}
	t.put(i, o.reg.reg, out, l, halves, v)
	return true
}

// fromUnsigned64 translates VCVTUSI2SD of 64 bits as VCVTUQQ2PD does
// (quadsToDoubles). VCVTUSI2SS of 64 bits would round twice that way.
func (t *translator) fromUnsigned64(ti *tinst) bool {
	i, p := &ti.inst, &ti.p
	o := operandsOf(ti)
	if i.Op != x.VCVTUSI2SD {
		return false
	}
	a, x1, x2, z := t.temp(), t.temp(), t.temp(), t.temp()
	if o.rm.mem {
		t.evexMem(ti)
		t.vx(1, ppF3, 0, false, 0, a, xm(hA, 0), 0x7e) // vmovq
	} else {
		var store [2]back
		g, _ := t.field(ti, p.rmField(), hB, store[:0])
		t.vmovd(true, a, g)
	}
	t.quadsToDoubles(false, 0, x2, a, x1, x2, z)
	t.vx(1, ppF2, 0, false, t.lo(o.vvvv.reg), t.dstLo(o.reg.reg), xr(x2), 0x10) // vmovsd
	t.upperZero(o.reg.reg)
	return true
}

// lowerLzcnt translates VPLZCNTD and VPLZCNTQ: 158 less the exponent of
// each doubleword as a float, which is exact where it has its bits below
// the top eight cleared if it has more than 24. A quadword's count is
// that of its upper doubleword, plus that of the lower one where it is 32.
func (t *translator) lowerLzcnt(ti *tinst) bool {
	q := evexOf(&ti.inst).elem == 8
	z, m := t.temp(), t.temp()
	return t.lowerEach(ti, false, func(l byte, res, a, _ uint8) {
		t.vzero(z)
		t.shift(opShiftD, 2, l, m, a, 24)
		t.vx(1, pp66, l, false, m, m, xr(z), 0x76) // vpcmpeqd
		t.vc(1, pp66, l, false, m, m, cLZ+64, vOr)
		t.vlogic(vAnd, l, res, a, xr(m))
		t.vx(1, ppNone, l, false, 0, res, xr(res), 0x5b) // vcvtdq2ps
		t.shift(opShiftD, 2, l, res, res, 23)            // the exponent, and the sign above it
		t.vc(1, pp66, l, false, res, res, cLZ, opSubD)
		t.vx(1, pp66, l, false, z, res, xr(res), opSubD)
		t.vx(2, pp66, l, false, res, res, xr(z), 0x3d)  // vpmaxsd
		t.vc(2, pp66, l, false, res, res, cLZ+32, 0x39) // vpminsd
		if q {
			t.shift(opShiftQ, 2, l, m, res, 32)
			t.vc(1, pp66, l, false, res, z, cLZ+32, 0x76)
			t.vx(1, pp66, l, false, 0, z, xr(z), 0x70) // vpshufd: the upper doubleword's
			t.raw(0xf5)
			t.vc(1, pp66, l, false, res, res, cLow32, vAnd)
			t.vlogic(vAnd, l, res, res, xr(z))
			t.vx(1, pp66, l, false, res, res, xr(m), opAddQ)
		}
	})
}

// lowerBroadcastK translates VPBROADCASTMB2Q and VPBROADCASTMW2D: the low
// byte or word of an opmask register in each element.
func (t *translator) lowerBroadcastK(ti *tinst) bool {
	i := &ti.inst
	o := operandsOf(ti)
	l, halves := evexLength(i)
	k := kslot(int(o.rm.reg))
	v := t.temp()
	if i.Op == x.VPBROADCASTMB2Q {
		t.movzx8(hB, k)
		t.vmovd(true, v, hB)
		t.vbroadcast(0x59, l, v, xr(v))
	} else {
		t.movzx16(hB, k)
		t.vmovd(false, v, hB)
		t.vbroadcast(0x58, l, v, xr(v))
	}
	for h := range halves {
		t.vcopy(l, t.dstPart(o.reg.reg, h), v)
	}
	t.vectorWritten(o.reg.reg, halves)
	return true
}

// kCount is the opmask register that slotCount is.
const kCount = slotCount - slotK

// lowerCompress translates VPCOMPRESSD, VPCOMPRESSQ, VPEXPANDD and
// VPEXPANDQ, and those of PS and PD: VPERMD of the source's halves by
// indexes, a nibble each, that PEXT of the opmask's elements makes
// (compress) or PDEP (expand). A compress keeps or clears the elements
// past those it selects, by an opmask of as many ones (slotCount).
func (t *translator) lowerCompress(ti *tinst) bool {
	i := &ti.inst
	o := operandsOf(ti)
	l, halves := evexLength(i)
	mask, elem := evexMask(i), int(evexOf(i).elem)
	n := (16 << l) * halves / elem
	compress := false
	switch i.Op {
	case x.VPCOMPRESSD, x.VPCOMPRESSQ, x.VCOMPRESSPS, x.VCOMPRESSPD:
		compress = true
	}
	src, dst := &o.rm, &o.reg
	if compress {
		src, dst = &o.reg, &o.rm
	}
	if src.mem || dst.mem {
		t.evexMem(ti)
	}
	var in, out [2]uint8
	for h := range halves {
		if src.mem {
			in[h] = t.temp()
			t.vload(l, in[h], xm(hA, 32*int32(h)))
		} else {
			in[h] = t.part(src.reg, h)
		}
	}
	// The opmask's elements in hB, and their nibbles of ones there next.
	pdep := func(dst, s, m uint8) { t.vx(2, ppF2, 0, true, s, dst, xr(m), 0xf5) }
	pext := func(dst, s, m uint8) { t.vx(2, ppF3, 0, true, s, dst, xr(m), 0xf5) }
	ones := ^uint64(0) >> (64 - n)
	if mask != 0 {
		t.mov(true, hB, kslot(mask))
		t.movImm64(hC, ones)
		pext(hB, hB, hC)
	} else {
		t.movImm64(hB, ones)
	}
	if compress {
		pext(hC, hB, hB)
		t.movTo(true, slot(slotCount), hC)
	}
	t.movImm64(hC, 0x1111111111111111>>(64-4*n))
	pdep(hB, hB, hC)
	t.lea(true, hB, xmi(hB, hB, 1, 0))
	t.lea(true, hB, xmi(hB, hB, 2, 0))
	t.movImm64(hC, 0xfedcba9876543210)
	if compress {
		pext(hC, hC, hB)
	} else {
		pdep(hC, hC, hB)
	}
	// The indexes of doublewords, a byte each, in b.
	b, y, s, p := t.temp(), t.temp(), t.temp(), t.temp()
	t.vmovd(true, b, hC)
	t.shift(opShiftQ, 2, 0, y, b, 4)
	t.vx(1, pp66, 0, false, b, b, xr(y), 0x60) // vpunpcklbw
	t.splat(0, y, 0x0f0f0f0f0f0f0f0f)
	t.vlogic(vAnd, 0, b, b, xr(y))
	if elem == 8 {
		t.vx(1, pp66, 0, false, b, b, xr(b), 0xfc) // vpaddb
		t.vx(1, pp66, 0, false, y, y, xr(y), 0x74) // vpcmpeqb
		t.vx(1, pp66, 0, false, b, y, xr(y), 0xf8) // vpsubb
		t.vx(1, pp66, 0, false, b, b, xr(y), 0x60)
	}
	for h := range halves {
		out[h] = t.temp()
		if h == 0 {
			t.vx(2, pp66, 1, false, 0, y, xr(b), 0x31) // vpmovzxbd
		} else {
			t.shift(0x73, 3, 0, y, b, 8) // vpsrldq
			t.vx(2, pp66, 1, false, 0, y, xr(y), 0x31)
		}
		t.vx(2, pp66, 1, false, y, out[h], xr(in[0]), 0x36) // vpermd
		if halves == 2 {
			t.vx(2, pp66, 1, false, y, p, xr(in[1]), 0x36)
			t.shift(opShiftD, 6, 1, s, y, 28)
			t.blendps(1, out[h], out[h], p, s)
		}
	}
	if !compress {
		t.put(i, dst.reg, out, l, halves, s)
		return true
	}
	for h := range halves {
		t.expand(s, kCount, elem, l, h, false)
		if dst.mem {
			t.vx(2, pp66, l, elem == 8, s, out[h], xm(hA, 32*int32(h)), 0x8e) // vpmaskmovd, vpmaskmovq
		} else {
			t.merge(l, t.dstPart(dst.reg, h), out[h], s, i.Zeroing)
		}
	}
	if !dst.mem {
		t.vectorWritten(dst.reg, halves)
	}
	return true
}
