package wasm

import (
	"slices"

	w "github.com/adrianliechti/roomette/internal/wasm"
	"github.com/adrianliechti/roomette/internal/x64"
	x "golang.org/x/arch/x86/x86asm"
)

// VEX instructions for the translator to WebAssembly, as the interpreter's
// avx.go runs them: most are an instruction of SSE on each 128-bit lane of
// their operands (VEXSSE), which the translator translates with XMM0, XMM1
// and XMM2 locals that have the lane; the moves; and FMA.

// avx translates the AVX moves and VZEROUPPER, which the guest may run
// only if XCR0 enables the YMM registers: otherwise the interpreter says.
func (t *xwtr) avx() bool {
	c := &t.C
	i := &t.inst
	if t.cpu == nil || !x64.IsVEX(i) || !t.cpu.VEXEnabled(i) {
		return false
	}
	a, b := i.Args[0], i.Args[1]
	switch op := i.Op; op {
	case x.VZEROUPPER, x.VMOVAPS, x.VMOVAPD, x.VMOVDQA, x.VMOVUPS, x.VMOVUPD, x.VMOVDQU, x.VLDDQU,
		x.VMOVNTPS, x.VMOVNTPD, x.VMOVNTDQ, x.VMOVNTDQA:
	default:
		return false
	}
	// XCR0.
	c.LocalGet(xlRegs)
	c.Mem(w.I64Load, 0, 3, xrXCR0)
	c.I64Const(6)
	c.Op(w.I64And)
	c.I64Const(6)
	c.Op(w.I64Ne)
	c.If(w.Void)
	t.exitHere()
	c.End()
	var zero [16]byte
	if i.Op == x.VZEROUPPER {
		for n := range 16 {
			c.LocalGet(xlRegs)
			c.V128Const(zero)
			c.V128Store(0, ymmOff(n)+16)
			t.clearZMM(n)
		}
		return true
	}
	aligned := i.Op != x.VMOVUPS && i.Op != x.VMOVUPD && i.Op != x.VMOVDQU && i.Op != x.VLDDQU
	if d, size, isV := x64.VectorReg(a); isV {
		// From a register or memory, to all of a YMM register or to an
		// XMM register with zeros above.
		var halves [2]func()
		if s, ssize, isV := x64.VectorReg(b); isV {
			if ssize != size {
				return false
			}
			for k := range 2 {
				off := ymmOff(s) + 16*uint32(k)
				halves[k] = func() { c.LocalGet(xlRegs); c.V128Load(0, off) }
			}
		} else if m, isMem := b.(x.Mem); isMem && i.MemBytes == size {
			h, ok := t.vmem(m, size, w.Load, aligned)
			if !ok {
				return false
			}
			for k := range 2 {
				off := 16 * uint32(k)
				halves[k] = func() { c.LocalGet(h); c.V128Load(0, off) }
			}
		} else {
			return false
		}
		// Both halves are read before either is written.
		lo, hi := t.Tmp(w.V128), t.Tmp(w.V128)
		halves[0]()
		c.LocalSet(lo)
		if size == 32 {
			halves[1]()
			c.LocalSet(hi)
		}
		t.putXMM(d, func() { c.LocalGet(lo) })
		c.LocalGet(xlRegs)
		if size == 32 {
			c.LocalGet(hi)
		} else {
			c.V128Const(zero)
		}
		c.V128Store(0, ymmOff(d)+16)
		t.clearZMM(d)
		return true
	}
	m, isMem := a.(x.Mem)
	s, size, isV := x64.VectorReg(b)
	if !isMem || !isV || i.MemBytes != size {
		return false
	}
	h, ok := t.vmem(m, size, w.Store, aligned)
	if !ok {
		return false
	}
	for k := uint32(0); k < uint32(size); k += 16 {
		c.LocalGet(h)
		c.LocalGet(xlRegs)
		c.V128Load(0, ymmOff(s)+k)
		c.V128Store(0, k)
	}
	return true
}

// vexOperand prepares the 128-bit halves of a VEX operand to be pushed: a
// vector register's, or the memory's that the instruction says how much
// of, zeros past it.
func (t *xwtr) vexOperand(a x.Arg) (halves [2]func(), size int, ok bool) {
	c := &t.C
	if n, size, isV := x64.VectorReg(a); isV {
		for k := range 2 {
			off := ymmOff(n) + 16*uint32(k)
			if 16*k < size {
				halves[k] = func() { c.LocalGet(xlRegs); c.V128Load(0, off) }
			} else {
				halves[k] = func() { c.V128Const([16]byte{}) }
			}
		}
		return halves, size, true
	}
	m, isMem := a.(x.Mem)
	n := t.inst.MemBytes
	switch {
	case !isMem:
		return halves, 0, false
	case n != 1 && n != 2 && n != 4 && n != 8 && n != 16 && n != 32:
		return halves, 0, false
	}
	h, ok := t.vmem(m, n, w.Load, false)
	if !ok {
		return halves, 0, false
	}
	for k := range 2 {
		off := uint32(16 * k)
		switch {
		case n >= 16*(k+1):
			halves[k] = func() { c.LocalGet(h); c.V128Load(0, off) }
		case k == 0:
			halves[k] = func() {
				c.V128Const([16]byte{})
				c.LocalGet(h)
				switch n {
				case 1, 2, 4:
					c.Mem(xload(n), 0, 0, 0)
					c.Op(w.I32WrapI64)
					c.SIMDLane(map[int]uint32{1: w.I8x16Replace, 2: w.I16x8Replace, 4: w.I32x4Replace}[n], 0)
				default:
					c.Mem(w.I64Load, 0, 0, 0)
					c.SIMDLane(w.I64x2Replace, 0)
				}
			}
		default:
			halves[k] = func() { c.V128Const([16]byte{}) }
		}
	}
	return halves, n, true
}

// vexWrite writes the v128 locals lo and hi to a VEX destination: a YMM
// register, an XMM register with zeros above, or memory, as much as the
// instruction says.
func (t *xwtr) vexWrite(a x.Arg, lo, hi uint32) bool {
	c := &t.C
	if n, size, isV := x64.VectorReg(a); isV {
		c.LocalGet(xlRegs)
		c.LocalGet(lo)
		c.V128Store(0, ymmOff(n))
		c.LocalGet(xlRegs)
		if size == 32 {
			c.LocalGet(hi)
		} else {
			c.V128Const([16]byte{})
		}
		c.V128Store(0, ymmOff(n)+16)
		t.clearZMM(n)
		return true
	}
	m, isMem := a.(x.Mem)
	n := t.inst.MemBytes
	if !isMem || n != 4 && n != 8 && n != 16 && n != 32 {
		return false
	}
	h, ok := t.vmem(m, n, w.Store, false)
	if !ok {
		return false
	}
	for k, l := range [2]uint32{lo, hi} {
		off := uint32(16 * k)
		switch {
		case n >= 16*(k+1):
			c.LocalGet(h)
			c.LocalGet(l)
			c.V128Store(0, off)
		case k == 0:
			c.LocalGet(h)
			c.LocalGet(l)
			if n == 8 {
				c.SIMDLane(w.I64x2Extract, 0)
			} else {
				c.SIMDLane(w.I32x4Extract, 0)
				c.Op(w.I64ExtendI32U)
			}
			c.Mem(xstore(n), 0, 0, 0)
		}
	}
	return true
}

// v128Local is a new v128 local, set to what push pushes.
func (t *xwtr) v128Local(push func()) uint32 {
	l := t.Tmp(w.V128)
	push()
	t.C.LocalSet(l)
	return l
}

// vexOwnOps are the VEX instructions that vexOwn translates.
var vexOwnOps = []x.Op{
	x.VZEROALL, x.VMOVSS, x.VMOVSD, x.VMOVD, x.VMOVQ, x.VPBROADCASTB, x.VPBROADCASTW, x.VPBROADCASTD,
	x.VPBROADCASTQ, x.VBROADCASTSS, x.VBROADCASTSD, x.VBROADCASTF128, x.VBROADCASTI128, x.VINSERTF128,
	x.VINSERTI128, x.VEXTRACTF128, x.VEXTRACTI128, x.VPERM2F128, x.VPERM2I128, x.VPERMQ, x.VPERMPD,
	x.VPBLENDD, x.VPMOVMSKB, x.VMOVMSKPS, x.VMOVMSKPD, x.VPTEST, x.VLDMXCSR, x.VSTMXCSR,
}

// vex translates a VEX instruction that it takes, which the guest may run
// only if its features and XCR0 allow it: otherwise the interpreter says.
func (t *xwtr) vex() bool {
	c := &t.C
	i := &t.inst
	if t.cpu == nil || !x64.IsVEX(i) || !t.cpu.VEXEnabled(i) {
		return false
	}
	_, sse := x64.VEXSSE[i.Op]
	_, fma := x64.FMAShapes[i.Op]
	ok := slices.Contains(vexOwnOps, i.Op)
	more, isMore := vexMore[i.Op]
	sse = sse || isMore
	ok = ok || vexOther[i.Op]
	if !ok && !sse && !fma {
		return false
	}
	// XCR0.
	c.LocalGet(xlRegs)
	c.Mem(w.I64Load, 0, 3, xrXCR0)
	c.I64Const(6)
	c.Op(w.I64And)
	c.I64Const(6)
	c.Op(w.I64Ne)
	t.bail()
	switch {
	case isMore:
		return t.vexLanes(more)
	case sse:
		return t.vexLanes(x64.VEXSSE[i.Op])
	case fma:
		return t.vexFMA(x64.FMAShapes[i.Op])
	case vexOther[i.Op]:
		return t.vexOthers()
	}
	return t.vexOwn()
}

// vexMore is the VEX instructions that are an instruction of SSE on each
// lane as the translator runs it, though not as the interpreter's VEXSSE
// has it: the comparisons with 32 predicates, which SSE's of a lane take
// for VEX, and the dot products.
var vexMore = map[x.Op]x64.SSEForm{
	x.VCMPPS: {Op: x.CMPPS}, x.VCMPPD: {Op: x.CMPPD}, x.VCMPSS: {Op: x.CMPSS}, x.VCMPSD: {Op: x.CMPSD_XMM},
	x.VDPPS: {Op: x.DPPS}, x.VDPPD: {Op: x.DPPD},
}

// laneOp translates the SSE instruction op with args, X0, X1 and X2 being
// the v128 locals that m, d and s push, and what else args has the
// instruction's own; it returns the local of X1 after.
func (t *xwtr) laneOp(op x.Op, args x.Args, m, d, s func()) (uint32, bool) {
	saved := t.inst
	regs := [3]uint32{t.v128Local(m), t.v128Local(d), t.v128Local(s)}
	inst := saved
	inst.Op, inst.Args = op, args
	t.inst, t.lane = inst, &regs
	ok := t.sse()
	t.inst, t.lane = saved, nil
	return regs[1], ok
}

// vexLanes translates an instruction of VEXSSE, with the operands that
// vexLanes gives its lanes.
func (t *xwtr) vexLanes(f x64.SSEForm) bool {
	c := &t.C
	saved := t.inst
	a := saved.Args
	_, size, isV := x64.VectorReg(a[0])
	if !isV {
		return false
	}
	lanes := size / 16
	shift, compare := false, false
	switch f.Op {
	case x.PSLLW, x.PSLLD, x.PSLLQ, x.PSRLW, x.PSRLD, x.PSRLQ, x.PSRAW, x.PSRAD, x.PSLLDQ, x.PSRLDQ:
		shift = true
	case x.COMISS, x.COMISD, x.UCOMISS, x.UCOMISD:
		compare = true
	}
	_, constant := a[2].(x.Imm)
	zero := func() { c.V128Const([16]byte{}) }
	var d, s, m [2]func()
	for k := range 2 {
		d[k], s[k], m[k] = zero, zero, zero
	}
	last := a[2]
	var ok bool
	switch {
	case compare:
		if d, _, ok = t.vexOperand(a[0]); ok {
			s, _, ok = t.vexOperand(a[1])
		}
	case shift && constant:
		d, _, ok = t.vexOperand(a[1])
	case a[2] == nil || constant:
		s, _, ok = t.vexOperand(a[1])
	default:
		if d, _, ok = t.vexOperand(a[1]); ok {
			var ssize int
			s, ssize, ok = t.vexOperand(a[2])
			if lanes == 2 && ssize == 16 {
				s[1] = s[0] // a count in an XMM register shifts both lanes
			}
		}
		last = a[3]
	}
	if !ok {
		return false
	}
	var imm x.Imm
	hasImm := false
	switch v := last.(type) {
	case x.Imm:
		imm, hasImm = v, true
	case x.Reg:
		if m, _, ok = t.vexOperand(v); !ok {
			return false
		}
	}
	var out [2]uint32
	for k := range lanes {
		regs := [3]uint32{t.v128Local(m[k]), t.v128Local(d[k]), t.v128Local(s[k])}
		inst := x.Inst{Op: f.Op, Mode: 64, AddrSize: 64, DataSize: 32, Len: saved.Len, Args: x.Args{x.X1, x.X2}}
		if hasImm {
			v := x.Imm(byte(imm) >> (uint(f.Shift) * uint(k)))
			if shift && constant {
				inst.Args[1] = v
			} else {
				inst.Args[2] = v
			}
		}
		t.inst, t.lane = inst, &regs
		ok := t.sse()
		t.inst, t.lane = saved, nil
		if !ok {
			return false
		}
		out[k] = regs[1]
	}
	if compare {
		return true
	}
	if lanes == 1 {
		out[1] = out[0]
	}
	return t.vexWrite(a[0], out[0], out[1])
}

// vexFMA translates an instruction of FMA, element by element with
// the Emitter's fused multiply-add.
func (t *xwtr) vexFMA(sh x64.FMAShape) bool {
	c := &t.C
	a := t.inst.Args
	_, size, isV := x64.VectorReg(a[0])
	if !isV {
		return false
	}
	ops := [3][2]func(){}
	for j := range 3 {
		h, _, ok := t.vexOperand(a[j])
		if !ok {
			return false
		}
		ops[j] = h
	}
	// The halves of the three, in locals.
	var v [3][2]uint32
	for j := range 3 {
		for k := range size / 16 {
			v[j][k] = t.v128Local(ops[j][k])
		}
	}
	k := fpKind(sh.N)
	elems := size / sh.N
	if sh.Scalar {
		elems = 1
	}
	perLane := 16 / sh.N
	get := func(j, e int) uint32 {
		return t.flocal(k, func() {
			c.LocalGet(v[j][e/perLane])
			if k.Dbl {
				c.SIMDLane(w.F64x2Extract, byte(e%perLane))
			} else {
				c.SIMDLane(w.F32x4Extract, byte(e%perLane))
			}
		})
	}
	e := t.fp()
	var rs []uint32
	for el := range elems {
		s1, s2, s3 := get(0, el), get(1, el), get(2, el)
		ma, mb, ad := s2, s3, s1 // 231
		switch sh.Order {
		case 132:
			ma, mb, ad = s1, s3, s2
		case 213:
			ma, mb, ad = s2, s1, s3
		}
		subtract := sh.NegAdd
		switch sh.Alternate {
		case 1:
			subtract = el%2 == 0
		case 2:
			subtract = el%2 == 1
		}
		neg := func(l uint32) uint32 {
			return t.flocal(k, func() { c.LocalGet(l); c.Op(k.Op(w.F32Neg)) })
		}
		if sh.NegMul {
			ma = neg(ma)
		}
		if subtract {
			ad = neg(ad)
		}
		r := t.Tmp(k.Ty())
		e.FMA(k, ad, ma, mb, r)
		rs = append(rs, r)
	}
	// The destination's elements, the results in place of the first.
	var out [2]uint32
	for h := range 2 {
		out[h] = v[0][0]
		if 16*h < size {
			out[h] = t.v128Local(func() { c.LocalGet(v[0][h]) })
		}
	}
	for el, r := range rs {
		l := out[el/perLane]
		c.LocalGet(l)
		c.LocalGet(r)
		if k.Dbl {
			c.SIMDLane(w.F64x2Replace, byte(el%perLane))
		} else {
			c.SIMDLane(w.F32x4Replace, byte(el%perLane))
		}
		c.LocalSet(l)
	}
	return t.vexWrite(a[0], out[0], out[1])
}

func isMem(a x.Arg) bool {
	_, ok := a.(x.Mem)
	return ok
}
