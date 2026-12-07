package wasm

import (
	"math/bits"

	w "github.com/adrianliechti/roomette/internal/wasm"
	"github.com/adrianliechti/roomette/internal/x64"
	x "golang.org/x/arch/x86/x86asm"
)

// The EVEX instructions of AVX-512 of their own: the comparisons into an
// opmask register, the integers new to AVX-512, and the moves across the
// lanes of a vector, of the whole of it or between it and an opmask
// register.

// isVector reports whether r is a vector register.
func isVector(r x.Reg) bool {
	_, _, ok := x64.VectorReg(r)
	return ok
}

// kreg is the number of opmask register a, if it is one.
func kreg(a x.Arg) (int, bool) {
	r, ok := a.(x.Reg)
	if !ok || r < x.K0 || r > x.K7 {
		return 0, false
	}
	return int(r - x.K0), true
}

// bitmasks pushes, as an i64, the bits of the elements of eb bytes of the
// first n quarters of a vector whose quarter q quarter pushes: of their
// highest bits, which are all of an element's or none.
func (t *xwtr) bitmasks(n, eb int, quarter func(q int)) {
	c := &t.C
	for q := range n {
		quarter(q)
		c.SIMD(vBitmask[eb])
		c.Op(w.I64ExtendI32U)
		if q > 0 {
			c.I64Const(int64(q * 16 / eb))
			c.Op(w.I64Shl, w.I64Or)
		}
	}
}

// setK writes the i64 on the stack to opmask register n, of the elements
// that the opmask selects alone if masked.
func (t *xwtr) setK(n int) {
	if t.ev != nil && t.ev.masked {
		t.C.LocalGet(t.ev.act)
		t.C.Op(w.I64And)
	}
	t.Set(xrK + n)
}

// evexCompare translates the comparisons of integers into an opmask
// register: VPCMP and VPCMPU with a predicate, VPCMPEQ, VPCMPGT, VPTESTM
// and VPTESTNM.
func (t *xwtr) evexCompare() bool {
	c := &t.C
	i := &t.inst
	a := i.Args
	ev := t.ev
	kd, isK := kreg(a[0])
	if !isK {
		return false
	}
	l, size, ok := t.zread(a[1])
	if !ok {
		return false
	}
	r, _, ok := t.zread(a[2])
	if !ok {
		return false
	}
	eb := ev.f.Elem
	sz := vSize[eb]
	// The predicate: EQ, LT, LE, FALSE, NE, NLT, NLE and TRUE.
	p, signed, test := 0, true, 0
	switch i.Op {
	case x.VPCMPGTB, x.VPCMPGTW, x.VPCMPGTD, x.VPCMPGTQ:
		p = 6
	case x.VPCMPB, x.VPCMPW, x.VPCMPD, x.VPCMPQ, x.VPCMPUB, x.VPCMPUW, x.VPCMPUD, x.VPCMPUQ:
		imm, isImm := a[3].(x.Imm)
		if !isImm {
			return false
		}
		p = int(imm) & 7
		signed = i.Op == x.VPCMPB || i.Op == x.VPCMPW || i.Op == x.VPCMPD || i.Op == x.VPCMPQ
	case x.VPTESTMB, x.VPTESTMW, x.VPTESTMD, x.VPTESTMQ:
		test = 1
	case x.VPTESTNMB, x.VPTESTNMW, x.VPTESTNMD, x.VPTESTNMQ:
		test = 2
	}
	switch {
	case test == 0 && p == 3:
		c.I64Const(0)
	case test == 0 && p == 7:
		c.I64Const(int64(1)<<(size/eb) - 1)
	default:
		if !signed && sz == 3 {
			// Unsigned quadwords, as signed ones with their top bits
			// flipped.
			flip := splatBytes(1<<63, 64)
			for q := range size / 16 {
				for _, v := range []*uint32{&l[q], &r[q]} {
					old := *v
					*v = t.v128Local(func() { c.LocalGet(old); c.V128Const(flip); c.SIMD(w.V128Xor) })
				}
			}
			signed = true
		}
		t.bitmasks(size/16, eb, func(q int) {
			two := func(x, y uint32, op uint32) {
				c.LocalGet(x)
				c.LocalGet(y)
				c.SIMD(op)
			}
			switch {
			case test != 0:
				two(l[q], r[q], w.V128And)
				c.V128Const([16]byte{})
				if test == 1 {
					c.SIMD(vNe[eb])
				} else {
					c.SIMD(w.VEq[sz])
				}
			case p == 0:
				two(l[q], r[q], w.VEq[sz])
			case p == 4:
				two(l[q], r[q], vNe[eb])
			case signed:
				two(l[q], r[q], map[int][4]uint32{1: w.VLtS, 2: w.VLeS, 5: w.VGeS, 6: w.VGtS}[p][sz])
			default:
				switch p {
				case 1: // b > a
					two(r[q], l[q], w.VGtU[sz])
				case 2:
					two(r[q], l[q], w.VGeU[sz])
				case 5:
					two(l[q], r[q], w.VGeU[sz])
				case 6:
					two(l[q], r[q], w.VGtU[sz])
				}
			}
		})
	}
	t.setK(kd)
	return true
}

// evexCompareFP translates VCMPPS, VCMPPD, VCMPSS and VCMPSD, whose
// destination is an opmask register: CMPPS and the rest on each lane,
// for the elements that the opmask selects.
func (t *xwtr) evexCompareFP() bool {
	c := &t.C
	saved := t.inst
	a := saved.Args
	ev := t.ev
	kd, isK := kreg(a[0])
	imm, isImm := a[3].(x.Imm)
	if !isK || !isImm {
		return false
	}
	l, size, ok := t.zread(a[1])
	if !ok {
		return false
	}
	r, _, ok := t.zread(a[2])
	if !ok {
		return false
	}
	op := map[x.Op]x.Op{x.VCMPPS: x.CMPPS, x.VCMPPD: x.CMPPD, x.VCMPSS: x.CMPSS, x.VCMPSD: x.CMPSD_XMM}[saved.Op]
	eb := ev.f.Elem
	per := 16 / eb
	lanes := size / 16
	if ev.f.Scalar {
		lanes = 1
	}
	var out zvec
	get := func(l uint32) func() { return func() { c.LocalGet(l) } }
	for k := range lanes {
		regs := [3]uint32{t.zeroQ(), t.v128Local(get(l[k])), t.v128Local(get(r[k]))}
		inst := x.Inst{Op: op, Mode: 64, AddrSize: 64, DataSize: 32, Len: saved.Len, Args: x.Args{x.X1, x.X2, imm}}
		if ev.masked {
			t.guard = func(e int) { t.selected(k*per + e) }
		}
		t.inst, t.lane = inst, &regs
		ok := t.sse()
		t.inst, t.lane, t.guard = saved, nil, nil
		if !ok {
			return false
		}
		out[k] = regs[1]
	}
	t.bitmasks(lanes, eb, func(q int) { c.LocalGet(out[q]) })
	if ev.f.Scalar {
		c.I64Const(1)
		c.Op(w.I64And)
	}
	t.setK(kd)
	return true
}

// evexInteger translates the integers of AVX-512 that compute each
// element from the elements in the same place of their operands, as the
// interpreter's evexInteger has them.
func (t *xwtr) evexInteger() bool {
	c := &t.C
	i := &t.inst
	a := i.Args
	ev := t.ev
	op := i.Op
	eb := ev.f.Elem
	sz := vSize[eb]
	width := 8 * eb
	_, size, isV := x64.VectorReg(a[0])
	if !isV {
		return false
	}
	var d, h, s zvec
	var imm int
	var ok bool
	switch {
	case a[2] == nil:
		s, _, ok = t.zread(a[1])
	case a[3] != nil:
		v, isImm := a[3].(x.Imm)
		if !isImm {
			return false
		}
		imm = int(v)
		if d, _, ok = t.zread(a[0]); ok {
			if h, _, ok = t.zread(a[1]); ok {
				s, _, ok = t.zread(a[2])
			}
		}
	default:
		if v, constant := a[2].(x.Imm); constant {
			imm = int(v)
			s, _, ok = t.zread(a[1])
			break
		}
		if h, _, ok = t.zread(a[1]); ok {
			s, _, ok = t.zread(a[2])
		}
	}
	if !ok {
		return false
	}
	dst, ok := t.zdest(a[0])
	if !ok {
		return false
	}
	get := c.LocalGet
	masked := ev.masked
	// VPSRAQ of the first source by a count in an XMM register: its low
	// quadword, at most 63.
	var count uint32
	if op == x.VPSRAQ {
		if _, constant := a[2].(x.Imm); !constant {
			s, h = h, s
			count = t.Tmp(w.I32)
			c.I64Const(63)
			get(h[0])
			c.SIMDLane(w.I64x2Extract, 0)
			c.LocalTee(t.t0)
			c.LocalGet(t.t0)
			c.I64Const(63)
			c.Op(w.I64GtU)
			c.Select()
			c.Op(w.I32WrapI64)
			c.LocalSet(count)
		}
	}
	var flip [16]byte
	if op == x.VPMINUQ || op == x.VPMAXUQ {
		flip = splatBytes(1<<63, 64)
	}
	var out zvec
	for q := range size / 16 {
		var mask uint32
		switch op {
		case x.VPBLENDMB, x.VPBLENDMW, x.VPBLENDMD, x.VPBLENDMQ, x.VBLENDMPS, x.VBLENDMPD:
			if masked {
				mask = t.qmask(q, eb, ev.act)
			}
		}
		out[q] = t.v128Local(func() {
			switch op {
			case x.VPANDD, x.VPANDQ:
				get(h[q])
				get(s[q])
				c.SIMD(w.V128And)
			case x.VPANDND, x.VPANDNQ: // s & ^h
				get(s[q])
				get(h[q])
				c.SIMD(w.V128AndNot)
			case x.VPORD, x.VPORQ:
				get(h[q])
				get(s[q])
				c.SIMD(w.V128Or)
			case x.VPXORD, x.VPXORQ:
				get(h[q])
				get(s[q])
				c.SIMD(w.V128Xor)
			case x.VPTERNLOGD, x.VPTERNLOGQ:
				t.ternary(byte(imm), d[q], h[q], s[q])
			case x.VPABSQ:
				get(s[q])
				c.SIMD(w.VAbs[3])
			case x.VPMULLQ:
				get(h[q])
				get(s[q])
				c.SIMD(w.VMul[3])
			case x.VPMINSQ, x.VPMAXSQ, x.VPMINUQ, x.VPMAXUQ:
				// The first where it is less (more), else the second.
				get(h[q])
				get(s[q])
				get(h[q])
				if op == x.VPMINUQ || op == x.VPMAXUQ {
					c.V128Const(flip)
					c.SIMD(w.V128Xor)
				}
				get(s[q])
				if op == x.VPMINUQ || op == x.VPMAXUQ {
					c.V128Const(flip)
					c.SIMD(w.V128Xor)
				}
				if op == x.VPMINSQ || op == x.VPMINUQ {
					c.SIMD(w.VLtS[3])
				} else {
					c.SIMD(w.VGtS[3])
				}
				c.SIMD(w.V128Bitselect)
			case x.VPROLD, x.VPROLQ, x.VPRORD, x.VPRORQ:
				k := imm % width
				if op == x.VPRORD || op == x.VPRORQ {
					k = (width - imm%64%width) % width
				}
				get(s[q])
				if k == 0 {
					return
				}
				c.I32Const(int32(k))
				c.SIMD(w.VShl[sz])
				get(s[q])
				c.I32Const(int32(width - k))
				c.SIMD(w.VShrU[sz])
				c.SIMD(w.V128Or)
			case x.VPSRAQ:
				get(s[q])
				if count != 0 {
					c.LocalGet(count)
				} else {
					c.I32Const(int32(min(imm, 63)))
				}
				c.SIMD(w.VShrS[3])
			default: // VPBLENDM and VBLENDM: the second source where selected
				get(s[q])
				switch {
				case !masked:
				case i.Zeroing:
					get(mask)
					c.SIMD(w.V128And)
				default:
					get(h[q])
					get(mask)
					c.SIMD(w.V128Bitselect)
				}
			}
		})
	}
	switch op {
	case x.VPBLENDMB, x.VPBLENDMW, x.VPBLENDMD, x.VPBLENDMQ, x.VBLENDMPS, x.VBLENDMPD:
		masked = false
	}
	return t.zput(dst, out, masked)
}

// logic2 pushes the function of two bits that tab tabulates at b<<1 | c,
// of the v128 locals b and cl, bit by bit.
func (t *xwtr) logic2(tab byte, b, cl uint32) {
	c := &t.C
	two := func(x, y uint32, op uint32) {
		c.LocalGet(x)
		c.LocalGet(y)
		c.SIMD(op)
	}
	not := func() { c.SIMD(w.V128Not) }
	switch tab & 15 {
	case 0x0:
		c.V128Const([16]byte{})
	case 0xf:
		c.V128Const(splatBytes(0xff, 8))
	case 0xc:
		c.LocalGet(b)
	case 0x3:
		c.LocalGet(b)
		not()
	case 0xa:
		c.LocalGet(cl)
	case 0x5:
		c.LocalGet(cl)
		not()
	case 0x8:
		two(b, cl, w.V128And)
	case 0x2: // c & ^b
		two(cl, b, w.V128AndNot)
	case 0x4: // b & ^c
		two(b, cl, w.V128AndNot)
	case 0x1:
		two(b, cl, w.V128Or)
		not()
	case 0xe:
		two(b, cl, w.V128Or)
	case 0xb: // ^(b & ^c)
		two(b, cl, w.V128AndNot)
		not()
	case 0xd: // ^(c & ^b)
		two(cl, b, w.V128AndNot)
		not()
	case 0x7:
		two(b, cl, w.V128And)
		not()
	case 0x6:
		two(b, cl, w.V128Xor)
	case 0x9:
		two(b, cl, w.V128Xor)
		not()
	}
}

// ternary pushes VPTERNLOG's function of three bits, which imm tabulates
// at a<<2 | b<<1 | c, of the v128 locals a, b and cl: of b and c where a
// is set and where it is clear, as simply as the two allow.
func (t *xwtr) ternary(imm byte, a, b, cl uint32) {
	c := &t.C
	hi, lo := imm>>4, imm&15
	switch {
	case hi == lo:
		t.logic2(lo, b, cl)
	case hi == lo^15:
		t.logic2(lo, b, cl)
		c.LocalGet(a)
		c.SIMD(w.V128Xor)
	case hi == 15:
		t.logic2(lo, b, cl)
		c.LocalGet(a)
		c.SIMD(w.V128Or)
	case hi == 0:
		t.logic2(lo, b, cl)
		c.LocalGet(a)
		c.SIMD(w.V128AndNot)
	case lo == 0:
		t.logic2(hi, b, cl)
		c.LocalGet(a)
		c.SIMD(w.V128And)
	case lo == 15:
		t.logic2(hi, b, cl)
		c.LocalGet(a)
		c.SIMD(w.V128Not)
		c.SIMD(w.V128Or)
	default:
		t.logic2(hi, b, cl)
		t.logic2(lo, b, cl)
		c.LocalGet(a)
		c.SIMD(w.V128Bitselect)
	}
}

// evexWiden are the widening moves: the instruction of SSE of a lane, and
// how many times wider its elements get.
var evexWiden = map[x.Op]struct {
	op    x.Op
	ratio int
}{
	x.VPMOVSXBW: {x.PMOVSXBW, 2}, x.VPMOVSXBD: {x.PMOVSXBD, 4}, x.VPMOVSXBQ: {x.PMOVSXBQ, 8},
	x.VPMOVSXWD: {x.PMOVSXWD, 2}, x.VPMOVSXWQ: {x.PMOVSXWQ, 4}, x.VPMOVSXDQ: {x.PMOVSXDQ, 2},
	x.VPMOVZXBW: {x.PMOVZXBW, 2}, x.VPMOVZXBD: {x.PMOVZXBD, 4}, x.VPMOVZXBQ: {x.PMOVZXBQ, 8},
	x.VPMOVZXWD: {x.PMOVZXWD, 2}, x.VPMOVZXWQ: {x.PMOVZXWQ, 4}, x.VPMOVZXDQ: {x.PMOVZXDQ, 2},
}

// evexMoveAcross translates the EVEX instructions that move elements
// across the lanes of a vector: broadcasts, inserts and extracts of
// lanes, VALIGN, shuffles of lanes, permutes, widenings, the moves
// between vectors and opmask registers, and VMOVSS and VMOVSD.
func (t *xwtr) evexMoveAcross() bool {
	c := &t.C
	i := &t.inst
	a := i.Args
	ev := t.ev
	op := i.Op
	get := func(l uint32) func() { return func() { c.LocalGet(l) } }
	shuffle := func(l, r uint32, lanes [16]byte) uint32 {
		return t.v128Local(func() { c.LocalGet(l); c.LocalGet(r); c.Shuffle(lanes) })
	}
	imm := 0
	for _, arg := range a[1:] {
		if v, ok := arg.(x.Imm); ok {
			imm = int(byte(v))
		}
	}
	// To a vector register or memory.
	put := func(out zvec) bool {
		d, ok := t.zdest(a[0])
		return ok && t.zput(d, out, ev.masked)
	}
	switch op {
	case x.VPMOVB2M, x.VPMOVW2M, x.VPMOVD2M, x.VPMOVQ2M:
		kd, isK := kreg(a[0])
		s, size, ok := t.zread(a[1])
		if !isK || !ok {
			return false
		}
		eb := map[x.Op]int{x.VPMOVB2M: 1, x.VPMOVW2M: 2, x.VPMOVD2M: 4, x.VPMOVQ2M: 8}[op]
		t.bitmasks(size/16, eb, func(q int) { c.LocalGet(s[q]) })
		t.setK(kd)
		return true
	case x.VPMOVM2B, x.VPMOVM2W, x.VPMOVM2D, x.VPMOVM2Q:
		ks, isK := kreg(a[1])
		_, size, isV := x64.VectorReg(a[0])
		if !isK || !isV {
			return false
		}
		eb := map[x.Op]int{x.VPMOVM2B: 1, x.VPMOVM2W: 2, x.VPMOVM2D: 4, x.VPMOVM2Q: 8}[op]
		k := t.Tmp(w.I64)
		t.Get(xrK + ks)
		c.LocalSet(k)
		var out zvec
		for q := range size / 16 {
			out[q] = t.qmask(q, eb, k)
		}
		return put(out)
	}
	_, size, isV := x64.VectorReg(a[0])
	if !isV && op != x.VEXTRACTF32X4 && op != x.VEXTRACTI32X4 && op != x.VEXTRACTF64X2 && op != x.VEXTRACTI64X2 &&
		op != x.VEXTRACTF32X8 && op != x.VEXTRACTI32X8 && op != x.VEXTRACTF64X4 && op != x.VEXTRACTI64X4 &&
		op != x.VMOVSS && op != x.VMOVSD {
		return false
	}
	switch op {
	case x.VPBROADCASTB, x.VPBROADCASTW, x.VPBROADCASTD, x.VPBROADCASTQ, x.VBROADCASTSS, x.VBROADCASTSD,
		x.VBROADCASTF32X2, x.VBROADCASTI32X2:
		n := map[x.Op]int{x.VPBROADCASTB: 1, x.VPBROADCASTW: 2, x.VPBROADCASTD: 4, x.VPBROADCASTQ: 8,
			x.VBROADCASTSS: 4, x.VBROADCASTSD: 8, x.VBROADCASTF32X2: 8, x.VBROADCASTI32X2: 8}[op]
		var l uint32
		if r, isReg := a[1].(x.Reg); isReg && !isVector(r) {
			// A general register's low bytes.
			if _, rn, _ := x64.RegInfo(r); rn == 0 {
				return false
			}
			l = t.v128Local(func() {
				t.readReg(r)
				if n < 8 {
					c.Op(w.I32WrapI64)
				}
				c.SIMD(vSplat[n])
			})
		} else {
			s, _, ok := t.zread(a[1])
			if !ok {
				return false
			}
			var lanes [16]byte
			for k := range lanes {
				lanes[k] = byte(k % n)
			}
			l = shuffle(s[0], s[0], lanes)
		}
		return put(zvec{l, l, l, l})
	case x.VBROADCASTF32X4, x.VBROADCASTI32X4, x.VBROADCASTF64X2, x.VBROADCASTI64X2:
		s, _, ok := t.zread(a[1])
		return ok && put(zvec{s[0], s[0], s[0], s[0]})
	case x.VBROADCASTF32X8, x.VBROADCASTI32X8, x.VBROADCASTF64X4, x.VBROADCASTI64X4:
		s, _, ok := t.zread(a[1])
		return ok && put(zvec{s[0], s[1], s[0], s[1]})
	case x.VINSERTF32X4, x.VINSERTI32X4, x.VINSERTF64X2, x.VINSERTI64X2,
		x.VINSERTF32X8, x.VINSERTI32X8, x.VINSERTF64X4, x.VINSERTI64X4:
		out, _, ok := t.zread(a[1])
		if !ok {
			return false
		}
		s, _, ok := t.zread(a[2])
		if !ok {
			return false
		}
		n := evexLaneQuarters(op)
		k := imm & (size/16/n - 1)
		for j := range n {
			out[k*n+j] = s[j]
		}
		return put(out)
	case x.VEXTRACTF32X4, x.VEXTRACTI32X4, x.VEXTRACTF64X2, x.VEXTRACTI64X2,
		x.VEXTRACTF32X8, x.VEXTRACTI32X8, x.VEXTRACTF64X4, x.VEXTRACTI64X4:
		s, ssize, ok := t.zread(a[1])
		if !ok {
			return false
		}
		n := evexLaneQuarters(op)
		k := imm & (ssize/16/n - 1)
		z := t.zeroQ()
		out := zvec{z, z, z, z}
		for j := range n {
			out[j] = s[k*n+j]
		}
		return put(out)
	case x.VALIGND, x.VALIGNQ:
		// The second source with the first above it, shifted right by the
		// elements that the constant says.
		h, _, ok := t.zread(a[1])
		if !ok {
			return false
		}
		s, _, ok := t.zread(a[2])
		if !ok {
			return false
		}
		eb := ev.f.Elem
		quarters := size / 16
		var both [8]uint32
		copy(both[:], s[:quarters])
		copy(both[quarters:], h[:quarters])
		off := imm & (size/eb - 1) * eb
		var out zvec
		for q := range quarters {
			at := 16*q + off
			if at%16 == 0 {
				out[q] = both[at/16]
				continue
			}
			var lanes [16]byte
			for k := range lanes {
				lanes[k] = byte(at%16 + k)
			}
			out[q] = shuffle(both[at/16], both[at/16+1], lanes)
		}
		return put(out)
	case x.VSHUFF32X4, x.VSHUFF64X2, x.VSHUFI32X4, x.VSHUFI64X2:
		h, _, ok := t.zread(a[1])
		if !ok {
			return false
		}
		s, _, ok := t.zread(a[2])
		if !ok {
			return false
		}
		lanes := size / 16
		field := bits.Len(uint(lanes - 1))
		var out zvec
		for j := range lanes {
			src := h
			if j >= lanes/2 {
				src = s
			}
			out[j] = src[imm>>(j*field)&(lanes-1)]
		}
		return put(out)
	case x.VPERMQ, x.VPERMPD:
		if _, constant := a[2].(x.Imm); constant {
			// In each half, the quadwords that the constant says.
			s, _, ok := t.zread(a[1])
			if !ok {
				return false
			}
			var out zvec
			for q := range size / 16 {
				half := q / 2
				var lanes [16]byte
				for j := range 2 {
					sel := imm >> (2 * (2*(q%2) + j)) & 3
					for k := range 8 {
						lanes[8*j+k] = byte(8*sel + k)
					}
				}
				out[q] = shuffle(s[2*half], s[2*half+1], lanes)
			}
			return put(out)
		}
		return t.evexPermute(8, size, put)
	case x.VPERMD, x.VPERMPS, x.VPERMI2D, x.VPERMI2PS, x.VPERMT2D, x.VPERMT2PS:
		return t.evexPermute(4, size, put)
	case x.VPERMI2Q, x.VPERMI2PD, x.VPERMT2Q, x.VPERMT2PD:
		return t.evexPermute(8, size, put)
	case x.VPERMW, x.VPERMI2W, x.VPERMT2W:
		return t.evexPermute(2, size, put)
	case x.VMOVSS, x.VMOVSD:
		n := 4
		if op == x.VMOVSD {
			n = 8
		}
		if a[2] == nil {
			// Memory to the low element of a register, zeros above it,
			// or that element to memory.
			s, _, ok := t.zread(a[1])
			if !ok {
				return false
			}
			if !isMem(a[1]) {
				var keep [16]byte
				for k := range n {
					keep[k] = 0xff
				}
				s[0] = t.v128Local(func() { c.LocalGet(s[0]); c.V128Const(keep); c.SIMD(w.V128And) })
			}
			z := t.zeroQ()
			return put(zvec{s[0], z, z, z})
		}
		h, _, ok := t.zread(a[1])
		if !ok {
			return false
		}
		s, _, ok := t.zread(a[2])
		if !ok {
			return false
		}
		var lanes [16]byte
		for k := range lanes {
			lanes[k] = byte(k)
			if k < n {
				lanes[k] = byte(16 + k)
			}
		}
		z := t.zeroQ()
		return put(zvec{shuffle(h[0], s[0], lanes), z, z, z})
	}
	if wd, ok := evexWiden[op]; ok {
		// Each quarter of the destination from the part of the source that
		// it widens, as the instruction of SSE does.
		s, _, ok := t.zread(a[1])
		if !ok {
			return false
		}
		z := t.zeroQ()
		zero := get(z)
		var out zvec
		for q := range size / 16 {
			at := q * 16 / wd.ratio
			in := s[at/16]
			if at%16 != 0 {
				var lanes [16]byte
				for k := range lanes {
					lanes[k] = byte(at%16 + k)
				}
				in = shuffle(in, in, lanes)
			}
			if out[q], ok = t.laneOp(wd.op, x.Args{x.X1, x.X2}, zero, zero, get(in)); !ok {
				return false
			}
		}
		return put(out)
	}
	return false
}

// evexLaneQuarters is the quarters of a vector that an insert or extract
// of AVX-512 moves: one, or two.
func evexLaneQuarters(op x.Op) int {
	switch op {
	case x.VINSERTF32X8, x.VINSERTI32X8, x.VINSERTF64X4, x.VINSERTI64X4,
		x.VEXTRACTF32X8, x.VEXTRACTI32X8, x.VEXTRACTF64X4, x.VEXTRACTI64X4:
		return 2
	}
	return 1
}

// evexPermute translates VPERMD, VPERMPS and the VPERMW, VPERMQ and VPERMPD
// of a vector of indexes, and VPERMI2 and VPERMT2 of two tables, of
// elements of eb bytes: each element of the destination is the one of the
// table that the element of the indexes in its place says, by its low
// bits. Each quarter is the swizzles of all those of the table, by the
// bytes that the indexes say less each one's place, which are zeros where
// it is not that quarter.
func (t *xwtr) evexPermute(eb, size int, put func(zvec) bool) bool {
	c := &t.C
	i := &t.inst
	a := i.Args
	quarters := size / 16
	read := func(arg x.Arg) []uint32 {
		v, _, ok := t.zread(arg)
		if !ok {
			return nil
		}
		return v[:quarters]
	}
	var idx, table []uint32
	switch i.Op {
	case x.VPERMI2W, x.VPERMI2D, x.VPERMI2Q, x.VPERMI2PS, x.VPERMI2PD:
		idx, table = read(a[0]), append(read(a[1]), read(a[2])...)
	case x.VPERMT2W, x.VPERMT2D, x.VPERMT2Q, x.VPERMT2PS, x.VPERMT2PD:
		idx, table = read(a[1]), append(read(a[0]), read(a[2])...)
	default:
		idx, table = read(a[1]), read(a[2])
	}
	count := len(table) * 16 / eb
	if idx == nil || count != size/eb && count != 2*size/eb {
		return false
	}
	var spread, place [16]byte
	for k := range spread {
		spread[k] = byte(k / eb * eb)
		place[k] = byte(k % eb)
	}
	var out zvec
	for q := range quarters {
		// The byte of the table of each byte of this quarter.
		at := t.v128Local(func() {
			c.LocalGet(idx[q])
			c.V128Const(splatBytes(uint64(count-1), uint32(8*eb)))
			c.SIMD(w.V128And)
			c.I32Const(int32(bits.TrailingZeros(uint(eb))))
			c.SIMD(w.VShl[vSize[eb]])
			if eb > 1 {
				c.LocalTee(t.TmpV(0))
				c.LocalGet(t.TmpV(0))
				c.Shuffle(spread)
				c.V128Const(place)
				c.SIMD(vI8x16Add)
			}
		})
		out[q] = t.v128Local(func() {
			for j, l := range table {
				c.LocalGet(l)
				c.LocalGet(at)
				if j > 0 {
					c.V128Const(splatBytes(uint64(16*j), 8))
					c.SIMD(vI8x16Sub)
				}
				c.SIMD(w.I8x16Swizzle)
				if j > 0 {
					c.SIMD(w.V128Or)
				}
			}
		})
	}
	return put(out)
}

// evexUnsigned translates VCVTUSI2SS and VCVTUSI2SD as CVTSI2SS and
// CVTSI2SD of an unsigned integer: the first source, with the number in
// its low element.
func (t *xwtr) evexUnsigned() bool {
	c := &t.C
	a := t.inst.Args
	k := w.K{Dbl: t.inst.Op == x.VCVTUSI2SD}
	h, _, ok := t.zread(a[1])
	if !ok {
		return false
	}
	bits := t.width(a[2])
	if bits != 4 && bits != 8 {
		return false
	}
	src, ok := t.operand(a[2], bits, w.Load)
	if !ok {
		return false
	}
	d, ok := t.zdest(a[0])
	if !ok {
		return false
	}
	v := t.Tmp(w.I64)
	src.get()
	c.LocalSet(v)
	r := t.Tmp(k.Ty())
	t.fp().FromInt(k, func() {
		c.LocalGet(v)
		if bits == 4 {
			c.Op(w.I32WrapI64)
		}
	}, 8*bits, true, r)
	out := zvec{t.v128Local(func() {
		c.LocalGet(h[0])
		c.LocalGet(r)
		if k.Dbl {
			c.SIMDLane(w.F64x2Replace, 0)
		} else {
			c.SIMDLane(w.F32x4Replace, 0)
		}
	})}
	return t.zput(d, out, false)
}
