package wasm

import (
	w "github.com/adrianliechti/roomette/internal/wasm"
	"github.com/adrianliechti/roomette/internal/x64"
	x "golang.org/x/arch/x86/x86asm"
)

// The VEX instructions that are no instruction of SSE on each lane:
// broadcasts, inserts, extracts and permutes across lanes, masks and tests,
// conversions and the inserts and extracts of elements, which run SSE's on
// a lane; moves of halves, widenings and shifts by a count for each
// element.

// vexOwn translates the VEX instructions of their own that it takes.
func (t *xwtr) vexOwn() bool {
	c := &t.C
	i := &t.inst
	a, b, d := i.Args[0], i.Args[1], i.Args[2]
	imm := 0
	for _, arg := range i.Args[1:] {
		if v, ok := arg.(x.Imm); ok {
			imm = int(byte(v))
		}
	}
	_, size, _ := x64.VectorReg(a)
	zero := func() { c.V128Const([16]byte{}) }
	switch i.Op {
	case x.VLDMXCSR, x.VSTMXCSR:
		return t.mxcsr()
	case x.VZEROALL:
		for n := range 16 {
			for k := uint32(0); k < 32; k += 16 {
				c.LocalGet(xlRegs)
				zero()
				c.V128Store(0, ymmOff(n)+k)
			}
			t.clearZMM(n)
		}
		return true
	case x.VMOVSS, x.VMOVSD:
		n := 4
		if i.Op == x.VMOVSD {
			n = 8
		}
		if d == nil {
			src, _, ok := t.vexOperand(b)
			if !ok {
				return false
			}
			lo := t.v128Local(src[0])
			if _, mem := b.(x.Mem); !mem {
				var keep [16]byte
				for k := range n {
					keep[k] = 0xff
				}
				c.LocalGet(lo)
				c.V128Const(keep)
				c.SIMD(w.V128And)
				c.LocalSet(lo)
			}
			hi := t.v128Local(zero)
			return t.vexWrite(a, lo, hi)
		}
		hv, _, ok := t.vexOperand(b)
		if !ok {
			return false
		}
		lv, _, ok := t.vexOperand(d)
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
		lo := t.v128Local(func() { hv[0](); lv[0](); c.Shuffle(lanes) })
		return t.vexWrite(a, lo, lo)
	case x.VMOVD, x.VMOVQ:
		n := 4
		if i.Op == x.VMOVQ {
			n = 8
		}
		var value func()
		if _, _, isV := x64.VectorReg(b); isV || isMem(b) {
			src, _, ok := t.vexOperand(b)
			if !ok {
				return false
			}
			l := t.v128Local(src[0])
			value = func() { c.LocalGet(l); c.SIMDLane(w.I64x2Extract, 0) }
		} else if r, isReg := b.(x.Reg); isReg {
			if _, rn, _ := x64.RegInfo(r); rn != n {
				return false
			}
			value = func() { t.readReg(r) }
		} else {
			return false
		}
		v := t.Tmp(w.I64)
		value()
		if n == 4 {
			t.mask(4)
		}
		c.LocalSet(v)
		if r, isReg := a.(x.Reg); isReg {
			if _, _, isV := x64.VectorReg(r); !isV {
				return t.writeReg(r, func() { c.LocalGet(v) })
			}
		}
		lo := t.v128Local(func() { zero(); c.LocalGet(v); c.SIMDLane(w.I64x2Replace, 0) })
		return t.vexWrite(a, lo, lo)
	case x.VPBROADCASTB, x.VPBROADCASTW, x.VPBROADCASTD, x.VPBROADCASTQ, x.VBROADCASTSS, x.VBROADCASTSD,
		x.VBROADCASTF128, x.VBROADCASTI128:
		n := map[x.Op]int{x.VBROADCASTSS: 4, x.VBROADCASTSD: 8, x.VPBROADCASTB: 1, x.VPBROADCASTW: 2,
			x.VPBROADCASTD: 4, x.VPBROADCASTQ: 8, x.VBROADCASTF128: 16, x.VBROADCASTI128: 16}[i.Op]
		src, _, ok := t.vexOperand(b)
		if !ok {
			return false
		}
		var lanes [16]byte
		for k := range lanes {
			lanes[k] = byte(k % n)
		}
		l := t.v128Local(func() { src[0](); src[0](); c.Shuffle(lanes) })
		return t.vexWrite(a, l, l)
	case x.VINSERTF128, x.VINSERTI128:
		h, _, ok := t.vexOperand(b)
		if !ok {
			return false
		}
		s, _, ok := t.vexOperand(d)
		if !ok {
			return false
		}
		out := [2]uint32{t.v128Local(h[0]), t.v128Local(h[1])}
		out[imm&1] = t.v128Local(s[0])
		return t.vexWrite(a, out[0], out[1])
	case x.VEXTRACTF128, x.VEXTRACTI128:
		s, _, ok := t.vexOperand(b)
		if !ok {
			return false
		}
		l := t.v128Local(s[imm&1])
		hi := t.v128Local(zero)
		return t.vexWrite(a, l, hi)
	case x.VPERM2F128, x.VPERM2I128:
		h, _, ok := t.vexOperand(b)
		if !ok {
			return false
		}
		s, _, ok := t.vexOperand(d)
		if !ok {
			return false
		}
		from := [4]uint32{t.v128Local(h[0]), t.v128Local(h[1]), t.v128Local(s[0]), t.v128Local(s[1])}
		var out [2]uint32
		for half := range 2 {
			sel := imm >> (4 * half)
			if sel&8 != 0 {
				out[half] = t.v128Local(zero)
			} else {
				out[half] = from[sel&3]
			}
		}
		return t.vexWrite(a, out[0], out[1])
	case x.VPERMQ, x.VPERMPD:
		s, _, ok := t.vexOperand(b)
		if !ok {
			return false
		}
		lo, hi := t.v128Local(s[0]), t.v128Local(s[1])
		var out [2]uint32
		for half := range 2 {
			var lanes [16]byte
			for j := range 2 {
				q := imm >> (2 * (2*half + j)) & 3
				for k := range 8 {
					lanes[8*j+k] = byte(8*q + k)
				}
			}
			out[half] = t.v128Local(func() { c.LocalGet(lo); c.LocalGet(hi); c.Shuffle(lanes) })
		}
		return t.vexWrite(a, out[0], out[1])
	case x.VPBLENDD:
		h, _, ok := t.vexOperand(b)
		if !ok {
			return false
		}
		s, _, ok := t.vexOperand(d)
		if !ok {
			return false
		}
		var out [2]uint32
		for half := range 2 {
			var lanes [16]byte
			for j := range 4 {
				from := 4 * j
				if imm>>(4*half+j)&1 != 0 {
					from += 16
				}
				for k := range 4 {
					lanes[4*j+k] = byte(from + k)
				}
			}
			out[half] = t.v128Local(func() { h[half](); s[half](); c.Shuffle(lanes) })
		}
		return t.vexWrite(a, out[0], out[1])
	case x.VPMOVMSKB, x.VMOVMSKPS, x.VMOVMSKPD:
		r, isReg := a.(x.Reg)
		s, ssize, ok := t.vexOperand(b)
		if !isReg || !ok {
			return false
		}
		mask := map[x.Op]uint32{x.VPMOVMSKB: 0x64, x.VMOVMSKPS: 0xa4, x.VMOVMSKPD: 0xc4}[i.Op]
		per := map[x.Op]int{x.VPMOVMSKB: 16, x.VMOVMSKPS: 4, x.VMOVMSKPD: 2}[i.Op]
		return t.writeReg(r, func() {
			s[0]()
			c.SIMD(mask)
			if ssize == 32 {
				s[1]()
				c.SIMD(mask)
				c.I32Const(int32(per))
				c.Op(w.I32Shl, w.I32Or)
			}
			c.Op(w.I64ExtendI32U)
		})
	case x.VPTEST:
		l, _, ok := t.vexOperand(a)
		if !ok {
			return false
		}
		r, _, ok := t.vexOperand(b)
		if !ok {
			return false
		}
		halves := size / 16
		t.setFlagsTo(^xArith, func() {
			for k := range halves {
				l[k]()
				r[k]()
				c.SIMD(w.V128And)
				if k > 0 {
					c.SIMD(w.V128Or)
				}
			}
			c.SIMD(w.V128AnyTrue)
			c.Op(w.I32Eqz, w.I64ExtendI32U)
			c.I64Const(6)
			c.Op(w.I64Shl)
			for k := range halves {
				r[k]()
				l[k]()
				c.SIMD(w.V128AndNot)
				if k > 0 {
					c.SIMD(w.V128Or)
				}
			}
			c.SIMD(w.V128AnyTrue)
			c.Op(w.I32Eqz, w.I64ExtendI32U, w.I64Or)
		})
		return true
	}
	return false
}

var vexOther = map[x.Op]bool{
	x.VCVTPS2PD: true, x.VCVTDQ2PD: true, x.VCVTPD2PS: true, x.VCVTPD2DQ: true, x.VCVTTPD2DQ: true,
	x.VCVTSI2SS: true, x.VCVTSI2SD: true, x.VCVTSS2SI: true, x.VCVTSD2SI: true, x.VCVTTSS2SI: true, x.VCVTTSD2SI: true,
	x.VPEXTRB: true, x.VPEXTRW: true, x.VPEXTRD: true, x.VPEXTRQ: true, x.VEXTRACTPS: true,
	x.VPINSRB: true, x.VPINSRW: true, x.VPINSRD: true, x.VPINSRQ: true, x.VINSERTPS: true,
	x.VMOVLPS: true, x.VMOVLPD: true, x.VMOVHPS: true, x.VMOVHPD: true, x.VMOVHLPS: true, x.VMOVLHPS: true,
	x.VPMOVSXBW: true, x.VPMOVSXBD: true, x.VPMOVSXBQ: true, x.VPMOVSXWD: true, x.VPMOVSXWQ: true, x.VPMOVSXDQ: true,
	x.VPMOVZXBW: true, x.VPMOVZXBD: true, x.VPMOVZXBQ: true, x.VPMOVZXWD: true, x.VPMOVZXWQ: true, x.VPMOVZXDQ: true,
	x.VPERMILPS: true, x.VPERMILPD: true, x.VPERMD: true, x.VPERMPS: true,
	x.VPSLLVD: true, x.VPSLLVQ: true, x.VPSRLVD: true, x.VPSRLVQ: true, x.VPSRAVD: true,
	x.VTESTPS: true, x.VTESTPD: true,
	x.VCVTPH2PS: true, x.VCVTPS2PH: true,
}

// vexLegacy is the instruction of SSE that a VEX one is on a lane.
var vexLegacy = map[x.Op]x.Op{
	x.VCVTPS2PD: x.CVTPS2PD, x.VCVTDQ2PD: x.CVTDQ2PD, x.VCVTPD2PS: x.CVTPD2PS, x.VCVTPD2DQ: x.CVTPD2DQ,
	x.VCVTTPD2DQ: x.CVTTPD2DQ, x.VCVTSI2SS: x.CVTSI2SS, x.VCVTSI2SD: x.CVTSI2SD, x.VCVTSS2SI: x.CVTSS2SI,
	x.VCVTSD2SI: x.CVTSD2SI, x.VCVTTSS2SI: x.CVTTSS2SI, x.VCVTTSD2SI: x.CVTTSD2SI,
	x.VPEXTRB: x.PEXTRB, x.VPEXTRW: x.PEXTRW, x.VPEXTRD: x.PEXTRD, x.VPEXTRQ: x.PEXTRQ, x.VEXTRACTPS: x.EXTRACTPS,
	x.VPINSRB: x.PINSRB, x.VPINSRW: x.PINSRW, x.VPINSRD: x.PINSRD, x.VPINSRQ: x.PINSRQ, x.VINSERTPS: x.INSERTPS,
	x.VPMOVSXBW: x.PMOVSXBW, x.VPMOVSXBD: x.PMOVSXBD, x.VPMOVSXBQ: x.PMOVSXBQ, x.VPMOVSXWD: x.PMOVSXWD,
	x.VPMOVSXWQ: x.PMOVSXWQ, x.VPMOVSXDQ: x.PMOVSXDQ, x.VPMOVZXBW: x.PMOVZXBW, x.VPMOVZXBD: x.PMOVZXBD,
	x.VPMOVZXBQ: x.PMOVZXBQ, x.VPMOVZXWD: x.PMOVZXWD, x.VPMOVZXWQ: x.PMOVZXWQ, x.VPMOVZXDQ: x.PMOVZXDQ,
}

// vexOthers translates an instruction of vexOther.
func (t *xwtr) vexOthers() bool {
	c := &t.C
	i := &t.inst
	a := i.Args
	op := i.Op
	_, size, _ := x64.VectorReg(a[0])
	zero := func() { c.V128Const([16]byte{}) }
	imm := 0
	for _, arg := range a[1:] {
		if v, ok := arg.(x.Imm); ok {
			imm = int(byte(v))
		}
	}
	// The halves of an operand, in locals.
	read := func(arg x.Arg) ([2]uint32, int, bool) {
		h, n, ok := t.vexOperand(arg)
		if !ok {
			return [2]uint32{}, 0, false
		}
		return [2]uint32{t.v128Local(h[0]), t.v128Local(h[1])}, n, true
	}
	get := func(l uint32) func() { return func() { c.LocalGet(l) } }
	shuffle := func(l, r uint32, lanes [16]byte) uint32 {
		return t.v128Local(func() { c.LocalGet(l); c.LocalGet(r); c.Shuffle(lanes) })
	}
	z := t.v128Local(zero)
	switch op {
	case x.VCVTPH2PS:
		// Halves as singles, exactly: an infinity or a NaN is the
		// interpreter's.
		s, _, ok := read(a[1])
		if !ok {
			return false
		}
		out := [2]uint32{z, z}
		for k := range size / 16 {
			out[k] = t.v128Local(zero)
			for j := range 4 {
				d := t.em.HalfLoad(func() { c.LocalGet(s[0]); c.SIMDLane(w.I16x8Extract, byte(4*k+j)) })
				c.LocalGet(out[k])
				c.LocalGet(d)
				c.Op(w.F32DemoteF64)
				c.SIMDLane(w.F32x4Replace, byte(j))
				c.LocalSet(out[k])
			}
		}
		return t.vexWrite(a[0], out[0], out[1])
	case x.VCVTPS2PH:
		// Singles as halves, rounded to nearest: as the constant says, or
		// as MXCSR does, which fp has be the default.
		_, ssize, isV := x64.VectorReg(a[1])
		if !isV || imm&4 == 0 && imm&3 != 0 {
			return false
		}
		s, _, ok := read(a[1])
		if !ok {
			return false
		}
		e := t.fp()
		lo := t.v128Local(zero)
		for el := range ssize / 4 {
			d, h := t.Tmp(w.F64), t.Tmp(w.I64)
			c.LocalGet(s[el/4])
			c.SIMDLane(w.F32x4Extract, byte(el%4))
			c.Op(w.F64PromoteF32)
			c.LocalSet(d)
			e.HalfStore(d)
			c.LocalSet(h)
			c.LocalGet(lo)
			c.LocalGet(h)
			c.Op(w.I32WrapI64)
			c.SIMDLane(w.I16x8Replace, byte(el))
			c.LocalSet(lo)
		}
		return t.vexWrite(a[0], lo, z)
	case x.VCVTPS2PD, x.VCVTDQ2PD:
		// The source's low elements, a lane's of the destination at a
		// time.
		s, _, ok := read(a[1])
		if !ok {
			return false
		}
		var out [2]uint32
		for k := range size / 16 {
			in := s[0]
			if k == 1 {
				in = shuffle(s[0], s[0], [16]byte{8, 9, 10, 11, 12, 13, 14, 15, 8, 9, 10, 11, 12, 13, 14, 15})
			}
			if out[k], ok = t.laneOp(vexLegacy[op], x.Args{x.X1, x.X2}, zero, zero, get(in)); !ok {
				return false
			}
		}
		if size == 16 {
			out[1] = z
		}
		return t.vexWrite(a[0], out[0], out[1])
	case x.VCVTPD2PS, x.VCVTPD2DQ, x.VCVTTPD2DQ:
		// Each lane of the source to a half of the destination.
		s, ssize, ok := read(a[1])
		if !ok || ssize != 16 && ssize != 32 {
			return false
		}
		var r [2]uint32
		for k := range ssize / 16 {
			if r[k], ok = t.laneOp(vexLegacy[op], x.Args{x.X1, x.X2}, zero, zero, get(s[k])); !ok {
				return false
			}
		}
		out := r[0]
		if ssize == 32 {
			out = shuffle(r[0], r[1], [16]byte{0, 1, 2, 3, 4, 5, 6, 7, 16, 17, 18, 19, 20, 21, 22, 23})
		}
		return t.vexWrite(a[0], out, z)
	case x.VCVTSI2SS, x.VCVTSI2SD, x.VPINSRB, x.VPINSRW, x.VPINSRD, x.VPINSRQ:
		// V H E (I): the first source, and an element of the second in it.
		h, _, ok := read(a[1])
		if !ok {
			return false
		}
		args := x.Args{x.X1, a[2], a[3]}
		out, ok := t.laneOp(vexLegacy[op], args, zero, get(h[0]), zero)
		return ok && t.vexWrite(a[0], out, z)
	case x.VINSERTPS:
		h, _, ok := read(a[1])
		if !ok {
			return false
		}
		s, _, ok := read(a[2])
		if !ok {
			return false
		}
		if _, mem := a[2].(x.Mem); mem {
			imm &^= 0xc0 // a number of memory is the first element
		}
		out, ok := t.laneOp(x.INSERTPS, x.Args{x.X1, x.X2, x.Imm(imm)}, zero, get(h[0]), get(s[0]))
		return ok && t.vexWrite(a[0], out, z)
	case x.VCVTSS2SI, x.VCVTSD2SI, x.VCVTTSS2SI, x.VCVTTSD2SI, x.VPEXTRB, x.VPEXTRW, x.VPEXTRD, x.VPEXTRQ, x.VEXTRACTPS:
		// To a general register or memory, from the source in X2.
		s, _, ok := read(a[1])
		if !ok {
			return false
		}
		_, ok = t.laneOp(vexLegacy[op], x.Args{a[0], x.X2, a[2]}, zero, zero, get(s[0]))
		return ok
	case x.VPMOVSXBW, x.VPMOVSXBD, x.VPMOVSXBQ, x.VPMOVSXWD, x.VPMOVSXWQ, x.VPMOVSXDQ,
		x.VPMOVZXBW, x.VPMOVZXBD, x.VPMOVZXBQ, x.VPMOVZXWD, x.VPMOVZXWQ, x.VPMOVZXDQ:
		s, _, ok := read(a[1])
		if !ok {
			return false
		}
		// The bytes of the source that the high lane widens.
		from := map[x.Op]int{x.VPMOVSXBW: 8, x.VPMOVSXBD: 4, x.VPMOVSXBQ: 2, x.VPMOVSXWD: 8, x.VPMOVSXWQ: 4, x.VPMOVSXDQ: 8,
			x.VPMOVZXBW: 8, x.VPMOVZXBD: 4, x.VPMOVZXBQ: 2, x.VPMOVZXWD: 8, x.VPMOVZXWQ: 4, x.VPMOVZXDQ: 8}[op]
		var out [2]uint32
		for k := range size / 16 {
			in := s[0]
			if k == 1 {
				var lanes [16]byte
				for j := range lanes {
					lanes[j] = byte(min(from+j, 16))
				}
				in = shuffle(s[0], z, lanes)
			}
			if out[k], ok = t.laneOp(vexLegacy[op], x.Args{x.X1, x.X2}, zero, zero, get(in)); !ok {
				return false
			}
		}
		if size == 16 {
			out[1] = z
		}
		return t.vexWrite(a[0], out[0], out[1])
	case x.VMOVLPS, x.VMOVLPD, x.VMOVHPS, x.VMOVHPD, x.VMOVHLPS, x.VMOVLHPS:
		high := op == x.VMOVHPS || op == x.VMOVHPD
		if _, mem := a[0].(x.Mem); mem {
			s, _, ok := read(a[1])
			if !ok {
				return false
			}
			l := s[0]
			if high {
				l = shuffle(l, l, [16]byte{8, 9, 10, 11, 12, 13, 14, 15, 8, 9, 10, 11, 12, 13, 14, 15})
			}
			return t.vexWrite(a[0], l, l)
		}
		h, _, ok := read(a[1])
		if !ok {
			return false
		}
		s, _, ok := read(a[2])
		if !ok {
			return false
		}
		var lanes [16]byte
		for j := range 8 {
			switch op {
			case x.VMOVHLPS: // s's high half, h's
				lanes[j], lanes[8+j] = byte(24+j), byte(8+j)
			case x.VMOVLHPS, x.VMOVHPS, x.VMOVHPD: // h's low half, s's low
				lanes[j], lanes[8+j] = byte(j), byte(16+j)
			default: // s's low half, h's high
				lanes[j], lanes[8+j] = byte(16+j), byte(8+j)
			}
		}
		return t.vexWrite(a[0], shuffle(h[0], s[0], lanes), z)
	case x.VPERMILPS, x.VPERMILPD:
		s, _, ok := read(a[1])
		if !ok {
			return false
		}
		n := 4
		if op == x.VPERMILPD {
			n = 8
		}
		var out [2]uint32
		if _, constant := a[2].(x.Imm); constant {
			// Each element of a lane chooses one of the lane's.
			for k := range size / 16 {
				var lanes [16]byte
				for j := range 16 / n {
					e := k*16/n + j
					sel := imm >> (2 * (e % 4)) & 3
					if n == 8 {
						sel = imm >> (e % 4) & 1
					}
					for b := range n {
						lanes[n*j+b] = byte(n*sel + b)
					}
				}
				out[k] = shuffle(s[k], s[k], lanes)
			}
		} else {
			sel, _, ok := read(a[2])
			if !ok {
				return false
			}
			for k := range size / 16 {
				idx := t.v128Local(func() {
					c.LocalGet(sel[k])
					if n == 4 {
						c.V128Const(splatBytes(3, 32))
						c.SIMD(w.V128And)
						c.I32Const(2)
						c.SIMD(w.VShl[2])
						c.V128Const(splatBytes(0x01010101, 32))
						c.SIMD(w.VMul[2])
						c.V128Const(splatBytes(0x03020100, 32))
					} else {
						c.I32Const(1)
						c.SIMD(0xcd) // i64x2.shr_u
						c.V128Const(splatBytes(1, 64))
						c.SIMD(w.V128And)
						c.I32Const(3)
						c.SIMD(w.VShl[3])
						c.V128Const(splatBytes(0x0101010101010101, 64))
						c.SIMD(w.VMul[3])
						c.V128Const(splatBytes(0x0706050403020100, 64))
					}
					c.SIMD(w.VAdd[0])
				})
				out[k] = t.v128Local(func() { c.LocalGet(s[k]); c.LocalGet(idx); c.SIMD(w.I8x16Swizzle) })
			}
		}
		if size == 16 {
			out[1] = z
		}
		return t.vexWrite(a[0], out[0], out[1])
	case x.VPERMD, x.VPERMPS:
		// The doublewords of s that those of idx name, across lanes.
		idx, _, ok := read(a[1])
		if !ok || size != 32 {
			return false
		}
		s, _, ok := read(a[2])
		if !ok {
			return false
		}
		var out [2]uint32
		for k := range 2 {
			at := t.v128Local(func() {
				c.LocalGet(idx[k])
				c.V128Const(splatBytes(7, 32))
				c.SIMD(w.V128And)
				c.I32Const(2)
				c.SIMD(w.VShl[2])
				c.V128Const(splatBytes(0x01010101, 32))
				c.SIMD(w.VMul[2])
				c.V128Const(splatBytes(0x03020100, 32))
				c.SIMD(w.VAdd[0])
			})
			out[k] = t.v128Local(func() {
				c.LocalGet(s[0])
				c.LocalGet(at)
				c.SIMD(w.I8x16Swizzle)
				c.LocalGet(s[1])
				c.LocalGet(at)
				c.V128Const(splatBytes(0x10, 8))
				c.SIMD(w.VSub[0])
				c.SIMD(w.I8x16Swizzle)
				c.SIMD(w.V128Or)
			})
		}
		return t.vexWrite(a[0], out[0], out[1])
	case x.VPSLLVD, x.VPSLLVQ, x.VPSRLVD, x.VPSRLVQ, x.VPSRAVD:
		h, _, ok := read(a[1])
		if !ok {
			return false
		}
		s, _, ok := read(a[2])
		if !ok {
			return false
		}
		wide := op == x.VPSLLVQ || op == x.VPSRLVQ
		per := 4
		if wide {
			per = 2
		}
		var out [2]uint32
		for k := range size / 16 {
			out[k] = t.v128Local(func() { c.LocalGet(h[k]) })
			for j := range per {
				cnt := t.Tmp(w.I64)
				c.LocalGet(s[k])
				if wide {
					c.SIMDLane(w.I64x2Extract, byte(j))
				} else {
					c.SIMDLane(w.I32x4Extract, byte(j))
					c.Op(w.I64ExtendI32U)
				}
				c.LocalSet(cnt)
				c.LocalGet(out[k])
				c.LocalGet(h[k])
				switch {
				case wide:
					c.SIMDLane(w.I64x2Extract, byte(j))
					c.LocalGet(cnt)
					c.Op(map[x.Op]byte{x.VPSLLVQ: w.I64Shl, x.VPSRLVQ: w.I64ShrU}[op])
					c.I64Const(0)
					c.LocalGet(cnt)
					c.I64Const(64)
					c.Op(w.I64LtU)
					c.Select()
					c.SIMDLane(w.I64x2Replace, byte(j))
				case op == x.VPSRAVD:
					c.SIMDLane(w.I32x4Extract, byte(j))
					c.LocalGet(cnt)
					c.I64Const(31)
					c.LocalGet(cnt)
					c.I64Const(31)
					c.Op(w.I64LtU)
					c.Select()
					c.Op(w.I32WrapI64, w.I32ShrS)
					c.SIMDLane(w.I32x4Replace, byte(j))
				default:
					c.SIMDLane(w.I32x4Extract, byte(j))
					c.LocalGet(cnt)
					c.Op(w.I32WrapI64)
					c.Op(map[x.Op]byte{x.VPSLLVD: w.I32Shl, x.VPSRLVD: w.I32ShrU}[op])
					c.I32Const(0)
					c.LocalGet(cnt)
					c.I64Const(32)
					c.Op(w.I64LtU)
					c.Select()
					c.SIMDLane(w.I32x4Replace, byte(j))
				}
				c.LocalSet(out[k])
			}
		}
		if size == 16 {
			out[1] = z
		}
		return t.vexWrite(a[0], out[0], out[1])
	case x.VTESTPS, x.VTESTPD:
		l, _, ok := read(a[0])
		if !ok {
			return false
		}
		r, _, ok := read(a[1])
		if !ok {
			return false
		}
		sign := splatBytes(1<<31, 32)
		if op == x.VTESTPD {
			sign = splatBytes(1<<63, 64)
		}
		halves := size / 16
		t.setFlagsTo(^xArith, func() {
			for k := range halves {
				c.LocalGet(l[k])
				c.LocalGet(r[k])
				c.SIMD(w.V128And)
				if k > 0 {
					c.SIMD(w.V128Or)
				}
			}
			c.V128Const(sign)
			c.SIMD(w.V128And)
			c.SIMD(w.V128AnyTrue)
			c.Op(w.I32Eqz, w.I64ExtendI32U)
			c.I64Const(6)
			c.Op(w.I64Shl)
			for k := range halves {
				c.LocalGet(r[k])
				c.LocalGet(l[k])
				c.SIMD(w.V128AndNot)
				if k > 0 {
					c.SIMD(w.V128Or)
				}
			}
			c.V128Const(sign)
			c.SIMD(w.V128And)
			c.SIMD(w.V128AnyTrue)
			c.Op(w.I32Eqz, w.I64ExtendI32U, w.I64Or)
		})
		return true
	}
	return false
}
