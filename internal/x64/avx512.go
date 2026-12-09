package x64

import (
	"math/bits"

	x "golang.org/x/arch/x86/x86asm"
)

// The instructions of AVX-512 that the interpreter runs: those with an
// EVEX prefix, which evex.go decodes, and the VEX instructions of the
// opmask registers K0 to K7.
//
// An EVEX instruction computes the elements of its destination that its
// opmask selects, all of them without one, and leaves the others as they
// were or, with EVEX.z, makes them zeros. vwrite does that wherever the
// destination is a vector register or memory, and vread reads of a memory
// operand only the elements that the opmask selects, so that the others
// cannot fault, or the one element that EVEX.b broadcasts. An instruction
// that is one of SSE or AVX on more elements runs as such (avx.go and
// avx2.go). Floating point is computed for the selected elements alone,
// so that the others raise no exception (avx512_fp.go).
//
// With registers, EVEX.b says that the instruction flags no exception of
// floating point and raises none, as if MXCSR masked them all, and for
// those that round, how, in place of MXCSR's rounding control.

// evexEnabled reports whether the guest CPU offers the EVEX instruction i,
// the extension of AVX-512 that it belongs to and, at a vector length of
// less than 512 bits, AVX512VL; and whether XCR0 enables the state of
// AVX-512 with that of SSE and AVX.
func (c *CPU) evexEnabled(i *x.Inst) bool {
	f := evexOf(i)
	need := isaAVX512F | [...]uint64{evexDQ: isaAVX512DQ, evexBW: isaAVX512BW, evexCD: isaAVX512CD}[f.feat]
	if f.vl&4 != 0 && evexVL(i) < 64 {
		need |= isaAVX512VL
	}
	return c.isa&need == need && c.r.xcr0&0xe6 == 0xe6
}

// avx512 runs an EVEX instruction, or reports that it has none such.
func (c *CPU) avx512() bool {
	i := c.inst
	if !c.evexEnabled(i) {
		return false
	}
	f := evexOf(i)
	c.elements, c.active = 1, 1
	if f.elem != 0 && f.flags&efScalar == 0 {
		k := f.args[0]
		if k&15 == eX {
			k = f.args[1] // a scatter: the elements of its data
		}
		c.elements = evexSize(k&0xf0, evexVL(i), false) / int(f.elem)
		c.active = ^uint64(0) >> (64 - c.elements)
	}
	if m := evexMask(i); m != 0 {
		c.active &= c.r.k[m]
	}
	if !i.SAE {
		return c.evex()
	}
	mx := c.r.mxcsr
	c.r.mxcsr |= 0x1f80
	if i.Rounding >= 0 {
		c.r.mxcsr = c.r.mxcsr&^mxcsrRounding | uint32(i.Rounding)<<13
	}
	ok := c.evex()
	c.r.mxcsr = mx
	return ok
}

// evexMemBytes is the bytes of the memory operand of i: all of the vector
// where EVEX.b broadcasts one element.
func evexMemBytes(i *x.Inst) int {
	if i.Broadcast {
		f := evexOf(i)
		for _, k := range f.args[:f.n] {
			if k&15 == eW {
				return evexSize(k&0xf0, evexVL(i), false)
			}
		}
	}
	return i.MemBytes
}

// evexLoad reads the memory operand m of the EVEX instruction that runs.
// Without an opmask, or where the instruction takes the whole operand
// whatever the opmask selects, that is all of it. Otherwise it is what the
// elements that the opmask selects need, from the lowest address up, so
// that the others cannot fault: the element that EVEX.b broadcasts, if any
// is selected; or each element's part, which a broadcast instruction
// repeats over the vector; the rest zeros.
func (c *CPU) evexLoad(m x.Mem) (v vec, ok bool) {
	i := c.inst
	f := evexOf(i)
	va := c.address(m, true)
	size := evexMemBytes(i)
	partial := f.elem != 0 && evexMask(i) != 0 && f.flags&efWhole == 0
	switch {
	case i.Broadcast:
		n := i.MemBytes
		if partial && c.active == 0 {
			return v, true
		}
		if !c.transfer(va, v[:n], false) {
			return v, false
		}
		for j := n; j < size; j += n {
			copy(v[j:j+n], v[:n])
		}
		return v, true
	case !partial:
		return v, c.transfer(va, v[:size], false)
	}
	n, parts := size/c.elements, c.active
	if f.flags&efRepeat != 0 {
		n, parts = int(f.elem), 0
		for j := range c.elements {
			parts |= c.active >> j & 1 << (j % (size / n))
		}
	}
	for j := range size / n {
		if parts>>j&1 != 0 && !c.transfer(va+uint64(j*n), v[j*n:j*n+n], false) {
			return v, false
		}
	}
	return v, true
}

// evexStore writes v to the destination a of the EVEX instruction that
// runs: of a vector register, the elements that the opmask selects, the
// others as they were or zeros, and zeros above it; of memory, the
// elements that the opmask selects, none of them if one faults. A scalar
// store that its opmask selects is an ordinary one.
func (c *CPU) evexStore(a x.Arg, v vec) bool {
	i := c.inst
	f := evexOf(i)
	n := int(f.elem)
	masked := n != 0 && evexMask(i) != 0
	switch t := a.(type) {
	case x.Reg:
		r, size, ok := VectorReg(t)
		if !ok {
			return c.write(t, c.width(t), le.Uint64(v[:]))
		}
		z := &c.r.zmm[r]
		for j := range c.elements {
			if !masked || c.active>>j&1 != 0 {
				continue
			}
			if e := v[j*n : j*n+n]; i.Zeroing {
				clear(e)
			} else {
				copy(e, z[j*n:])
			}
		}
		copy(z[:size], v[:size])
		clear(z[size:])
	case x.Mem:
		va := c.address(t, true)
		if !masked || f.flags&efScalar != 0 && c.active != 0 {
			c.transfer(va, v[:i.MemBytes], true)
			return true
		}
		if f.flags&efWhole != 0 {
			if _, _, ok := c.xarea(va, i.MemBytes, 1); !ok {
				return true
			}
		}
		if c.active == 0 {
			return true
		}
		lo, hi := bits.TrailingZeros64(c.active)*n, bits.Len64(c.active)*n-1
		if !c.storable(va+uint64(lo), va+uint64(hi)) {
			return true
		}
		for j := range c.elements {
			if c.active>>j&1 != 0 {
				c.transfer(va+uint64(j*n), v[j*n:j*n+n], true)
			}
		}
	}
	return true
}

// storable reports whether a store with an opmask may write the bytes
// from lo to hi, the first of the first element that the opmask selects
// and the last of the last. The reference Xeon faults at the first if its
// page may not be written, else at the last if its page may not. Genoa
// reports the first selected byte on the unwritable page.
func (c *CPU) storable(lo, hi uint64) bool {
	return c.page(lo, 1) != nil && c.page(hi, 1) != nil
}

// evex runs an EVEX instruction.
func (c *CPU) evex() bool {
	i := c.inst
	a := i.Args
	if evexFloats[i.Op] {
		return c.evexFloat()
	}
	switch i.Op {
	case x.VMOVAPS, x.VMOVAPD, x.VMOVDQA32, x.VMOVDQA64, x.VMOVNTPS, x.VMOVNTPD, x.VMOVNTDQ, x.VMOVNTDQA:
		// Memory that is not aligned faults unless the opmask selects
		// no element.
		if c.active != 0 && (!c.aligned(a[0]) || !c.aligned(a[1])) {
			return true
		}
		fallthrough
	case x.VMOVUPS, x.VMOVUPD, x.VMOVDQU8, x.VMOVDQU16, x.VMOVDQU32, x.VMOVDQU64:
		v, ok := c.vread(a[1])
		return ok && c.vwrite(a[0], v)
	case x.VBROADCASTF32X2, x.VBROADCASTI32X2, x.VBROADCASTF32X4, x.VBROADCASTI32X4, x.VBROADCASTF64X2,
		x.VBROADCASTI64X2, x.VBROADCASTF32X8, x.VBROADCASTI32X8, x.VBROADCASTF64X4, x.VBROADCASTI64X4:
		s, ok := c.vread(a[1])
		if !ok {
			return false
		}
		n := 32
		switch i.Op {
		case x.VBROADCASTF32X2, x.VBROADCASTI32X2:
			n = 8
		case x.VBROADCASTF32X4, x.VBROADCASTI32X4, x.VBROADCASTF64X2, x.VBROADCASTI64X2:
			n = 16
		}
		var out vec
		_, size, _ := VectorReg(a[0])
		for j := 0; j < size; j += n {
			copy(out[j:j+n], s[:n])
		}
		return c.vwrite(a[0], out)
	case x.VINSERTF32X4, x.VINSERTI32X4, x.VINSERTF64X2, x.VINSERTI64X2,
		x.VINSERTF32X8, x.VINSERTI32X8, x.VINSERTF64X4, x.VINSERTI64X4:
		// The first source with the lane that the constant says replaced.
		out, ok := c.vread(a[1])
		s, ok2 := c.vread(a[2])
		if !ok || !ok2 {
			return false
		}
		_, size, _ := VectorReg(a[0])
		n := evexLaneBytes(i.Op)
		k := int(c.read(a[3], 1)) & (size/n - 1)
		copy(out[k*n:k*n+n], s[:n])
		return c.vwrite(a[0], out)
	case x.VEXTRACTF32X4, x.VEXTRACTI32X4, x.VEXTRACTF64X2, x.VEXTRACTI64X2,
		x.VEXTRACTF32X8, x.VEXTRACTI32X8, x.VEXTRACTF64X4, x.VEXTRACTI64X4:
		s, ok := c.vread(a[1])
		if !ok {
			return false
		}
		_, size, _ := VectorReg(a[1])
		n := evexLaneBytes(i.Op)
		k := int(c.read(a[2], 1)) & (size/n - 1)
		var out vec
		copy(out[:n], s[k*n:])
		return c.vwrite(a[0], out)
	case x.VPCMPB, x.VPCMPW, x.VPCMPD, x.VPCMPQ, x.VPCMPUB, x.VPCMPUW, x.VPCMPUD, x.VPCMPUQ,
		x.VPCMPEQB, x.VPCMPEQW, x.VPCMPEQD, x.VPCMPEQQ, x.VPCMPGTB, x.VPCMPGTW, x.VPCMPGTD, x.VPCMPGTQ,
		x.VPTESTMB, x.VPTESTMW, x.VPTESTMD, x.VPTESTMQ, x.VPTESTNMB, x.VPTESTNMW, x.VPTESTNMD, x.VPTESTNMQ:
		return c.evexCompare()
	case x.VPANDD, x.VPANDQ, x.VPANDND, x.VPANDNQ, x.VPORD, x.VPORQ, x.VPXORD, x.VPXORQ,
		x.VPABSQ, x.VPMINSQ, x.VPMINUQ, x.VPMAXSQ, x.VPMAXUQ, x.VPMULLQ,
		x.VPROLD, x.VPROLQ, x.VPRORD, x.VPRORQ, x.VPROLVD, x.VPROLVQ, x.VPRORVD, x.VPRORVQ, x.VPSRAQ,
		x.VPLZCNTD, x.VPLZCNTQ, x.VPCONFLICTD, x.VPCONFLICTQ, x.VPTERNLOGD, x.VPTERNLOGQ,
		x.VPBLENDMB, x.VPBLENDMW, x.VPBLENDMD, x.VPBLENDMQ, x.VBLENDMPS, x.VBLENDMPD:
		return c.evexInteger()
	case x.VPMOVWB, x.VPMOVSWB, x.VPMOVUSWB, x.VPMOVDB, x.VPMOVSDB, x.VPMOVUSDB, x.VPMOVQB, x.VPMOVSQB, x.VPMOVUSQB,
		x.VPMOVDW, x.VPMOVSDW, x.VPMOVUSDW, x.VPMOVQW, x.VPMOVSQW, x.VPMOVUSQW, x.VPMOVQD, x.VPMOVSQD, x.VPMOVUSQD:
		return c.evexNarrow()
	case x.VPMOVM2B, x.VPMOVM2W, x.VPMOVM2D, x.VPMOVM2Q, x.VPMOVB2M, x.VPMOVW2M, x.VPMOVD2M, x.VPMOVQ2M,
		x.VPBROADCASTMB2Q, x.VPBROADCASTMW2D:
		return c.evexMaskVector()
	case x.VPERMQ, x.VPERMPD:
		if _, constant := a[2].(x.Imm); constant {
			return c.avx2()
		}
		return c.evexPermute()
	case x.VPERMW, x.VPERMI2W, x.VPERMI2D, x.VPERMI2Q, x.VPERMI2PS, x.VPERMI2PD,
		x.VPERMT2W, x.VPERMT2D, x.VPERMT2Q, x.VPERMT2PS, x.VPERMT2PD,
		x.VALIGND, x.VALIGNQ, x.VSHUFF32X4, x.VSHUFF64X2, x.VSHUFI32X4, x.VSHUFI64X2, x.VDBPSADBW:
		return c.evexPermute()
	case x.VEXPANDPS, x.VEXPANDPD, x.VPEXPANDD, x.VPEXPANDQ, x.VCOMPRESSPS, x.VCOMPRESSPD, x.VPCOMPRESSD, x.VPCOMPRESSQ:
		return c.evexCompress()
	case x.VPGATHERDD, x.VPGATHERDQ, x.VPGATHERQD, x.VPGATHERQQ, x.VGATHERDPS, x.VGATHERDPD, x.VGATHERQPS, x.VGATHERQPD,
		x.VPSCATTERDD, x.VPSCATTERDQ, x.VPSCATTERQD, x.VPSCATTERQQ, x.VSCATTERDPS, x.VSCATTERDPD, x.VSCATTERQPS, x.VSCATTERQPD:
		return c.evexGather()
	case x.VCVTUSI2SS, x.VCVTUSI2SD, x.VCVTSS2USI, x.VCVTSD2USI, x.VCVTTSS2USI, x.VCVTTSD2USI:
		return c.evexUnsigned()
	}
	if f, ok := VEXSSE[i.Op]; ok {
		return c.vexLanes(f)
	}
	return c.vexRun()
}

// evexLaneBytes is the bytes of the part of a vector that an insert or
// extract of AVX-512 moves: 128 bits, or 256.
func evexLaneBytes(op x.Op) int {
	switch op {
	case x.VINSERTF32X8, x.VINSERTI32X8, x.VINSERTF64X4, x.VINSERTI64X4,
		x.VEXTRACTF32X8, x.VEXTRACTI32X8, x.VEXTRACTF64X4, x.VEXTRACTI64X4:
		return 32
	}
	return 16
}

// evexCompare is the comparisons of integers into an opmask register:
// VPCMP and VPCMPU with a predicate, VPCMPEQ, VPCMPGT, VPTESTM, which
// tests for any bit of both, and VPTESTNM, for none. The bits of the
// elements that the opmask does not select are zeros.
func (c *CPU) evexCompare() bool {
	i := c.inst
	a := i.Args
	n := int(evexOf(i).elem)
	l, ok := c.vread(a[1])
	r, ok2 := c.vread(a[2])
	if !ok || !ok2 {
		return false
	}
	// The predicate: EQ, LT, LE, FALSE, NE, NLT, NLE and TRUE.
	p, sign := 0, true
	switch i.Op {
	case x.VPCMPGTB, x.VPCMPGTW, x.VPCMPGTD, x.VPCMPGTQ:
		p = 6
	case x.VPCMPB, x.VPCMPW, x.VPCMPD, x.VPCMPQ:
		p = int(c.read(a[3], 1)) & 7
	case x.VPCMPUB, x.VPCMPUW, x.VPCMPUD, x.VPCMPUQ:
		p, sign = int(c.read(a[3], 1))&7, false
	}
	var k uint64
	for j := range c.elements {
		u, v := lane(l[j*n:], n), lane(r[j*n:], n)
		var holds bool
		switch i.Op {
		case x.VPTESTMB, x.VPTESTMW, x.VPTESTMD, x.VPTESTMQ:
			holds = u&v != 0
		case x.VPTESTNMB, x.VPTESTNMW, x.VPTESTNMD, x.VPTESTNMQ:
			holds = u&v == 0
		default:
			less := u < v
			if sign {
				less = signed(u, n) < signed(v, n)
			}
			holds = [8]bool{u == v, less, less || u == v, false, u != v, !less, !less && u != v, true}[p]
		}
		if holds {
			k |= 1 << j
		}
	}
	c.r.k[a[0].(x.Reg)-x.K0] = k & c.active
	return true
}

// evexInteger runs the instructions of integers of AVX-512 that compute
// each element from the elements in the same place of their operands:
// the destination and two sources (V H W), or one source (V W), the one
// that a constant shifts or rotates (H W I), or the destination too with
// a constant (VPTERNLOG, V H W I).
func (c *CPU) evexInteger() bool {
	i := c.inst
	a := i.Args
	n := int(evexOf(i).elem)
	width := 8 * n
	var d, h, w vec
	var imm uint64
	var ok bool
	switch {
	case a[2] == nil:
		w, ok = c.vread(a[1])
	case a[3] != nil:
		imm = uint64(a[3].(x.Imm))
		d, ok = c.vread(a[0])
		if ok {
			h, ok = c.vread(a[1])
		}
		if ok {
			w, ok = c.vread(a[2])
		}
	default:
		if t, constant := a[2].(x.Imm); constant {
			imm = uint64(t)
			w, ok = c.vread(a[1])
			break
		}
		h, ok = c.vread(a[1])
		if ok {
			w, ok = c.vread(a[2])
		}
	}
	if !ok {
		return false
	}
	_, size, _ := VectorReg(a[0])
	blend := false
	var out vec
	for j := 0; j < size; j += n {
		l, r := lane(h[j:], n), lane(w[j:], n)
		sl, sr := signed(l, n), signed(r, n)
		var z uint64
		switch i.Op {
		case x.VPANDD, x.VPANDQ:
			z = l & r
		case x.VPANDND, x.VPANDNQ:
			z = ^l & r
		case x.VPORD, x.VPORQ:
			z = l | r
		case x.VPXORD, x.VPXORQ:
			z = l ^ r
		case x.VPABSQ:
			z = uint64(max(sr, -sr))
		case x.VPMINSQ:
			z = uint64(min(sl, sr))
		case x.VPMAXSQ:
			z = uint64(max(sl, sr))
		case x.VPMINUQ:
			z = min(l, r)
		case x.VPMAXUQ:
			z = max(l, r)
		case x.VPMULLQ:
			z = l * r
		case x.VPROLD, x.VPROLQ:
			z = rotate(r, int(imm), width)
		case x.VPRORD, x.VPRORQ:
			z = rotate(r, -int(imm%64), width)
		case x.VPROLVD, x.VPROLVQ:
			z = rotate(l, int(r%64), width)
		case x.VPRORVD, x.VPRORVQ:
			z = rotate(l, -int(r%64), width)
		case x.VPSRAQ:
			if _, constant := a[2].(x.Imm); constant {
				z = uint64(sr >> min(imm, 63))
			} else {
				z = uint64(sl >> min(le.Uint64(w[:]), 63))
			}
		case x.VPLZCNTD, x.VPLZCNTQ:
			z = uint64(bits.LeadingZeros64(r) - (64 - width))
		case x.VPCONFLICTD, x.VPCONFLICTQ:
			// The elements below that are equal.
			for k := 0; k < j; k += n {
				if lane(w[k:], n) == r {
					z |= 1 << (k / n)
				}
			}
		case x.VPTERNLOGD, x.VPTERNLOGQ:
			z = ternary(byte(imm), lane(d[j:], n), l, r)
		default: // VPBLENDM and VBLENDM
			// The second source where the opmask selects, the first or
			// zeros elsewhere: not the destination.
			z, blend = r, true
			if c.active>>(j/n)&1 == 0 {
				z = l
				if i.Zeroing {
					z = 0
				}
			}
		}
		setLane(out[j:], n, z)
	}
	if blend {
		c.active = ^uint64(0)
	}
	return c.vwrite(a[0], out)
}

// rotate is v of width bits rotated left by k bits, right if k < 0.
func rotate(v uint64, k, width int) uint64 {
	if width == 32 {
		return uint64(bits.RotateLeft32(uint32(v), k))
	}
	return bits.RotateLeft64(v, k)
}

// ternary is VPTERNLOG's function of three bits, which imm tabulates at
// a<<2 | b<<1 | c, of each bit of a, b and c.
func ternary(imm byte, a, b, c uint64) uint64 {
	var z uint64
	for k := range 8 {
		if imm>>k&1 == 0 {
			continue
		}
		t := ^uint64(0)
		for bit, v := range [3]uint64{c, b, a} {
			if k>>bit&1 != 0 {
				t &= v
			} else {
				t &^= v
			}
		}
		z |= t
	}
	return z
}

// evexNarrowing has, for each narrowing VPMOV, the bytes of the elements
// of its source and whether it saturates them: as signed numbers (s) or
// as unsigned ones (u).
var evexNarrowing = map[x.Op]struct {
	from int
	sat  byte
}{
	x.VPMOVWB: {2, 0}, x.VPMOVSWB: {2, 's'}, x.VPMOVUSWB: {2, 'u'},
	x.VPMOVDB: {4, 0}, x.VPMOVSDB: {4, 's'}, x.VPMOVUSDB: {4, 'u'},
	x.VPMOVDW: {4, 0}, x.VPMOVSDW: {4, 's'}, x.VPMOVUSDW: {4, 'u'},
	x.VPMOVQB: {8, 0}, x.VPMOVSQB: {8, 's'}, x.VPMOVUSQB: {8, 'u'},
	x.VPMOVQW: {8, 0}, x.VPMOVSQW: {8, 's'}, x.VPMOVUSQW: {8, 'u'},
	x.VPMOVQD: {8, 0}, x.VPMOVSQD: {8, 's'}, x.VPMOVUSQD: {8, 'u'},
}

// evexNarrow is the narrowing VPMOVs (W V): each element of the source
// made narrower, to its low bits or saturated.
func (c *CPU) evexNarrow() bool {
	i := c.inst
	e := evexNarrowing[i.Op]
	to := int(evexOf(i).elem)
	s, ok := c.vread(i.Args[1])
	if !ok {
		return false
	}
	_, size, _ := VectorReg(i.Args[1])
	var out vec
	for j := range size / e.from {
		v := lane(s[j*e.from:], e.from)
		switch e.sat {
		case 's':
			bound := int64(1) << (8*to - 1)
			v = uint64(min(max(signed(v, e.from), -bound), bound-1))
		case 'u':
			v = min(v, Mask(to))
		}
		setLane(out[j*to:], to, v)
	}
	return c.vwrite(i.Args[0], out)
}

// evexMaskVector moves between an opmask register and the elements of a
// vector register: VPMOVM2 makes each element all ones or zeros as its
// bit is, VPMOV2M takes the sign bit of each, and VPBROADCASTM puts the
// low byte or word of the opmask register in each.
func (c *CPU) evexMaskVector() bool {
	i := c.inst
	a := i.Args
	var n int
	switch i.Op {
	case x.VPMOVM2B, x.VPMOVB2M:
		n = 1
	case x.VPMOVM2W, x.VPMOVW2M:
		n = 2
	case x.VPMOVM2D, x.VPMOVD2M, x.VPBROADCASTMW2D:
		n = 4
	default:
		n = 8
	}
	switch i.Op {
	case x.VPMOVB2M, x.VPMOVW2M, x.VPMOVD2M, x.VPMOVQ2M:
		v, ok := c.vread(a[1])
		if !ok {
			return false
		}
		_, size, _ := VectorReg(a[1])
		var k uint64
		for j := range size / n {
			k |= uint64(v[j*n+n-1]>>7) << j
		}
		c.r.k[a[0].(x.Reg)-x.K0] = k
		return true
	}
	k := c.r.k[a[1].(x.Reg)-x.K0]
	_, size, _ := VectorReg(a[0])
	var out vec
	for j := range size / n {
		switch i.Op {
		case x.VPBROADCASTMB2Q:
			setLane(out[j*n:], n, k&0xff)
		case x.VPBROADCASTMW2D:
			setLane(out[j*n:], n, k&0xffff)
		default:
			setLane(out[j*n:], n, -(k >> j & 1))
		}
	}
	return c.vwrite(a[0], out)
}

// opmask runs a VEX instruction of the opmask registers. Of a register,
// one of B, W, D or Q takes the low 8, 16, 32 or 64 bits, and writes them
// and zeros above them.
func (c *CPU) opmask() bool {
	i := c.inst
	if !c.VEXEnabled(i) || c.r.xcr0&0xe6 != 0xe6 {
		return false
	}
	a := i.Args
	name := i.Op.String()
	width := map[byte]int{'B': 8, 'W': 16, 'D': 32, 'Q': 64}[name[len(name)-1]]
	m := ^uint64(0) >> (64 - width)
	k := func(arg x.Arg) uint64 {
		if r, ok := arg.(x.Reg); ok && r >= x.K0 && r <= x.K7 {
			return c.r.k[r-x.K0]
		}
		return c.read(arg, width/8)
	}
	set := func(v uint64) {
		if c.event == running {
			c.r.k[a[0].(x.Reg)-x.K0] = v & m
		}
	}
	switch i.Op {
	case x.KMOVB, x.KMOVW, x.KMOVD, x.KMOVQ:
		switch t := a[0].(type) {
		case x.Mem:
			c.write(t, width/8, k(a[1])&m)
		case x.Reg:
			if t >= x.K0 && t <= x.K7 {
				set(k(a[1]))
			} else {
				c.write(t, c.width(t), k(a[1])&m)
			}
		}
	case x.KANDB, x.KANDW, x.KANDD, x.KANDQ:
		set(k(a[1]) & k(a[2]))
	case x.KANDNB, x.KANDNW, x.KANDND, x.KANDNQ:
		set(^k(a[1]) & k(a[2]))
	case x.KORB, x.KORW, x.KORD, x.KORQ:
		set(k(a[1]) | k(a[2]))
	case x.KXORB, x.KXORW, x.KXORD, x.KXORQ:
		set(k(a[1]) ^ k(a[2]))
	case x.KXNORB, x.KXNORW, x.KXNORD, x.KXNORQ:
		set(^(k(a[1]) ^ k(a[2])))
	case x.KADDB, x.KADDW, x.KADDD, x.KADDQ:
		set(k(a[1]) + k(a[2]))
	case x.KNOTB, x.KNOTW, x.KNOTD, x.KNOTQ:
		set(^k(a[1]))
	case x.KUNPCKBW, x.KUNPCKWD, x.KUNPCKDQ:
		half := uint(width / 2)
		low := ^uint64(0) >> (64 - half)
		set(k(a[1])&low<<half | k(a[2])&low)
	case x.KSHIFTLB, x.KSHIFTLW, x.KSHIFTLD, x.KSHIFTLQ, x.KSHIFTRB, x.KSHIFTRW, x.KSHIFTRD, x.KSHIFTRQ:
		count := c.read(a[2], 1)
		v := k(a[1]) & m
		switch {
		case count >= uint64(width):
			v = 0
		case name[6] == 'L':
			v <<= count
		default:
			v >>= count
		}
		set(v)
	case x.KORTESTB, x.KORTESTW, x.KORTESTD, x.KORTESTQ:
		v := (k(a[0]) | k(a[1])) & m
		c.r.flags = c.r.flags&^ArithmeticFlags | flag(v == 0, ZF) | flag(v == m, CF)
	case x.KTESTB, x.KTESTW, x.KTESTD, x.KTESTQ:
		l, r := k(a[0])&m, k(a[1])&m
		c.r.flags = c.r.flags&^ArithmeticFlags | flag(l&r == 0, ZF) | flag(^l&r&m == 0, CF)
	default:
		return false
	}
	return true
}
