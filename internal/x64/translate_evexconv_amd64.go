package x64

import x "golang.org/x/arch/x86/x86asm"

// Conversions to integers that AVX has no form of, on a host without
// AVX-512 (translate_evex_amd64.go). To unsigned ones by the signed ones:
// of the source as it is where its rounded value fits the result, of the
// source less 2^63 (or 2^31) where it rounds to that or more, and of a NaN
// where it does not fit, which raises the invalid exception and no other.
// The rounded value that decides comes from VROUND without the precision
// exception, and the decision from its bits. To quadwords one element at
// a time.

// pow2 is the bits of 2^n as a floating point number of 4 bytes, or of 8.
func pow2(dbl bool, n uint64) uint64 {
	if dbl {
		return (1023 + n) << 52
	}
	return (127 + n) << 23
}

// inRange makes v all ones where the bits a of a rounded value, whose
// sign is in y, fit an unsigned integer below top: of a negative value
// only zero. It uses c.
func (t *translator) inRange(dbl bool, l byte, v, c, a, y uint8, one, top func(r uint8)) {
	gt := func(dst, s1, s2 uint8) {
		if dbl {
			t.vx(2, pp66, l, false, s1, dst, xr(s2), opCmpGtQ)
		} else {
			t.vx(1, pp66, l, false, s1, dst, xr(s2), 0x66) // vpcmpgtd
		}
	}
	one(c)
	gt(c, c, a)
	top(v)
	gt(v, v, a)
	t.blendv(dbl, l, v, v, c, y)
}

// blendv is VBLENDVPS or VBLENDVPD: dst has s1 where the element of m has
// its top bit set, else s0.
func (t *translator) blendv(dbl bool, l byte, dst, s0, s1, m uint8) {
	op := byte(0x4a)
	if dbl {
		op = 0x4b
	}
	t.vx(3, pp66, l, false, s0, dst, xr(s1), op)
	t.raw(m << 4)
}

// magnitude puts the bits of y without its sign in a.
func (t *translator) magnitude(dbl bool, l byte, a, y uint8) {
	op := byte(opShiftD)
	if dbl {
		op = opShiftQ
	}
	t.shift(op, 6, l, a, y, 1)
	t.shift(op, 2, l, a, a, 1)
}

// lowerToUnsigned translates VCVTSS2USI, VCVTTSS2USI, VCVTSD2USI and
// VCVTTSD2USI.
func (t *translator) lowerToUnsigned(ti *tinst) bool {
	i, p := &ti.inst, &ti.p
	o := operandsOf(ti)
	dbl := i.Op == x.VCVTSD2USI || i.Op == x.VCVTTSD2USI
	trunc := i.Op == x.VCVTTSS2USI || i.Op == x.VCVTTSD2USI
	wide := p.rex&8 != 0
	pp, size, round, bits := byte(ppF3), 4, byte(0x0a), uint64(32)
	if dbl {
		pp, size, round = ppF2, 8, 0x0b
	}
	if wide {
		bits = 64
	}
	y, a, c, v := t.temp(), t.temp(), t.temp(), t.temp()
	var s uint8
	if o.rm.mem {
		s = t.temp()
		t.evexMem(ti)
		t.loadN(s, xm(hA, 0), size)
	} else {
		s = t.lo(o.rm.reg)
	}
	konst := func(v uint64) func(r uint8) {
		return func(r uint8) {
			t.movImm64(hB, v)
			t.vmovd(true, r, hB)
		}
	}
	imm := byte(0x0c) // as MXCSR says, without the precision exception
	if trunc {
		imm = 0x0b
	}
	t.vx(3, pp66, 0, false, s, y, xr(s), round)
	t.raw(imm)
	t.magnitude(dbl, 0, a, y)
	t.inRange(dbl, 0, v, c, a, y, konst(pow2(dbl, 0)), konst(pow2(dbl, bits)))
	t.vones(c)
	t.blendv(dbl, 0, c, c, s, v)
	if wide {
		// a: where it is 2^63 or more, which is less 2^63 in c.
		konst(pow2(dbl, 63) - 1)(y)
		if dbl {
			t.vx(2, pp66, 0, false, a, a, xr(y), opCmpGtQ)
		} else {
			t.vx(1, pp66, 0, false, a, a, xr(y), 0x66)
		}
		t.vlogic(vAnd, 0, a, a, xr(v))
		konst(pow2(dbl, 63))(y)
		t.blendv(dbl, 0, v, y, c, a)
		t.vx(1, pp, 0, false, v, v, xr(y), 0x5c) // vsub
		t.blendv(dbl, 0, c, c, v, a)
	}
	op := byte(0x2d)
	if trunc {
		op = 0x2c
	}
	t.vx(1, pp, 0, true, 0, hB, xr(c), op)
	// The integer indefinite, 1 << 63, becomes all ones.
	t.movImm32(hC, 63)
	t.shiftx(2, hA, hB, hC) // sarx
	t.movImm32(hC, 1)
	t.shiftx(3, hA, hA, hC) // shrx
	t.lea(true, hB, xmi(hB, hA, 0, 0))
	if wide {
		t.vx(1, pp66, 0, true, 0, a, xr(hA), 0x7e) // vmovq hA, a
		t.movImm32(hC, 63)
		t.shiftx(1, hA, hA, hC) // shlx
		t.lea(true, hB, xmi(hB, hA, 0, 0))
	}
	var store [2]back
	g, backs := t.field(ti, p.regField(), hC, store[:0])
	t.mov(wide, g, xr(hB))
	for _, b := range backs {
		t.movTo(true, b.to, b.from)
	}
	return true
}

// lowerToUnsignedPacked translates VCVTPS2UDQ and VCVTTPS2UDQ.
func (t *translator) lowerToUnsignedPacked(ti *tinst) bool {
	trunc := ti.inst.Op == x.VCVTTPS2UDQ
	y, a, c, v := t.temp(), t.temp(), t.temp(), t.temp()
	return t.lowerEach(ti, true, func(l byte, res, s, _ uint8) {
		konst := func(v uint64) func(r uint8) {
			return func(r uint8) { t.splat(l, r, v|v<<32) }
		}
		imm := byte(0x0c)
		if trunc {
			imm = 0x0b
		}
		t.vx(3, pp66, l, false, 0, y, xr(s), 0x08) // vroundps
		t.raw(imm)
		t.magnitude(false, l, a, y)
		t.inRange(false, l, v, c, a, y, konst(pow2(false, 0)), konst(pow2(false, 32)))
		t.vones(c)
		t.blendv(false, l, res, c, s, v)
		// a: where it is 2^31 or more, which is less 2^31 in res.
		konst(pow2(false, 31) - 1)(y)
		t.vx(1, pp66, l, false, a, a, xr(y), 0x66)
		t.vlogic(vAnd, l, a, a, xr(v))
		konst(pow2(false, 31))(y)
		t.blendv(false, l, c, y, res, a)
		t.vx(1, ppNone, l, false, c, c, xr(y), 0x5c) // vsubps
		t.blendv(false, l, res, res, c, a)
		if trunc {
			t.vx(1, ppF3, l, false, 0, res, xr(res), 0x5b) // vcvttps2dq
		} else {
			t.vx(1, pp66, l, false, 0, res, xr(res), 0x5b) // vcvtps2dq
		}
		// All ones where it does not fit, and the top bit back where it
		// was taken.
		t.vones(c)
		t.blendv(false, l, res, c, res, v)
		t.shift(opShiftD, 6, l, a, a, 31)
		t.vlogic(vXor, l, res, res, xr(a))
	})
}

// lowerToQuads translates VCVTPD2QQ and VCVTTPD2QQ: each element by the
// conversion of AVX to a general register, and back.
func (t *translator) lowerToQuads(ti *tinst) bool {
	op := byte(0x2d)
	if ti.inst.Op == x.VCVTTPD2QQ {
		op = 0x2c
	}
	e, q := t.temp(), t.temp()
	return t.lowerEach(ti, true, func(l byte, res, s, _ uint8) {
		// dst has the two of src's low lane.
		pair := func(dst, src uint8) {
			t.vx(3, pp66, 0, false, 0, e, xr(src), 0x05) // vpermilpd
			t.raw(1)
			t.vx(1, ppF2, 0, true, 0, hB, xr(src), op)
			t.vmovd(true, dst, hB)
			t.vx(1, ppF2, 0, true, 0, hB, xr(e), op)
			t.vmovd(true, e, hB)
			t.vx(1, pp66, 0, false, dst, dst, xr(e), 0x6c) // vpunpcklqdq
		}
		pair(res, s)
		if l == 1 {
			t.vextract128(xr(q), s, 1)
			pair(q, q)
			t.vinsert128(res, res, xr(q), 1)
		}
	})
}

// lowerFromUnsignedDwords translates VCVTUDQ2PD: each doubleword in the
// low bits of the double 2^52, less 2^52, which is exact, and without the
// sign that rounding down gives a zero.
func (t *translator) lowerFromUnsignedDwords(ti *tinst) bool {
	i := &ti.inst
	o := operandsOf(ti)
	l, halves := evexLength(i)
	if o.rm.mem {
		t.evexMem(ti)
	}
	var b uint8
	if i.Broadcast {
		b = t.temp()
		t.vbroadcast(0x58, 0, b, xm(hA, 0))
	}
	var out [2]uint8
	for h := range halves {
		out[h] = t.temp()
		src := xr(t.lo(o.rm.reg))
		switch {
		case i.Broadcast:
			src = xr(b)
		case o.rm.mem:
			src = xm(hA, 16*int32(h))
		case h == 1:
			t.vextract128(xr(out[h]), t.lo(o.rm.reg), 1)
			src = xr(out[h])
		}
		t.vx(2, pp66, l, false, 0, out[h], src, 0x35) // vpmovzxdq
		t.vc(1, pp66, l, false, out[h], out[h], cQ67+64, vOr)
		t.vc(1, pp66, l, false, out[h], out[h], cQ67+64, 0x5c) // vsubpd
		t.shift(opShiftQ, 6, l, out[h], out[h], 1)
		t.shift(opShiftQ, 2, l, out[h], out[h], 1)
	}
	var v uint8
	if evexMask(i) != 0 {
		v = t.temp()
	}
	t.put(i, o.reg.reg, out, l, halves, v)
	return true
}
