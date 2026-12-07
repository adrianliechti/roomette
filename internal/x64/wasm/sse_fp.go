package wasm

import (
	w "github.com/adrianliechti/roomette/internal/wasm"
	"github.com/adrianliechti/roomette/internal/x64"
	x "golang.org/x/arch/x86/x86asm"
)

// The floating point of SSE for the translator to WebAssembly: arithmetic
// and comparisons, conversions, rounding, shuffles and blends, the
// reciprocals and the dot products.

// comis translates UCOMISD, COMISD, UCOMISS and COMISS: ZF and CF of the
// comparison, the other arithmetic flags clear. A NaN or a denormal
// operand, which may raise an exception, is the interpreter's.
func (t *xwtr) comis(op x.Op, a, b x.Arg) bool {
	c := &t.C
	n := 8
	if op == x.UCOMISS || op == x.COMISS {
		n = 4
	}
	da, isX := xmmOf(a)
	if !isX {
		return false
	}
	ty, load, cmp, abs := w.F64, byte(w.F64Load), byte(w.F64CmpDelta), byte(w.F32Abs+w.F64Delta)
	if n == 4 {
		ty, load, cmp, abs = w.F32, w.F32Load, 0, w.F32Abs
	}
	l, r := t.Tmp(ty), t.Tmp(ty)
	t.xfloat(fpKind(n), da, 0)
	c.LocalSet(l)
	switch v := b.(type) {
	case x.Mem:
		h, ok := t.vmem(v, n, w.Load, false)
		if !ok {
			return false
		}
		c.LocalGet(h)
		c.Mem(load, 0, 0, 0)
	case x.Reg:
		s, isX := xmmOf(v)
		if !isX {
			return false
		}
		t.xfloat(fpKind(n), s, 0)
	default:
		return false
	}
	c.LocalSet(r)
	// Not a NaN, and zero or at least the least normal number: |v| is
	// not less than it unless it is zero.
	least := func(v uint32) {
		c.LocalGet(v)
		c.LocalGet(v)
		c.Op(w.F32Ne + cmp)
		c.LocalGet(v)
		c.Op(abs)
		if n == 8 {
			c.F64Const(0x1p-1022)
		} else {
			c.F32Const(0x1p-126)
		}
		c.Op(w.F32Lt + cmp)
		c.LocalGet(v)
		if n == 8 {
			c.F64Const(0)
		} else {
			c.F32Const(0)
		}
		c.Op(w.F32Ne+cmp, w.I32And, w.I32Or)
	}
	least(l)
	least(r)
	c.Op(w.I32Or)
	c.If(w.Void)
	t.exitHere()
	c.End()
	t.materialize()
	c.LocalGet(t.fl)
	c.I64Const(bitsOf(^x64.ArithmeticFlags))
	c.Op(w.I64And)
	c.LocalGet(l)
	c.LocalGet(r)
	c.Op(w.F32Lt+cmp, w.I64ExtendI32U)
	c.LocalGet(l)
	c.LocalGet(r)
	c.Op(w.F32Eq+cmp, w.I64ExtendI32U)
	c.I64Const(6) // ZF
	c.Op(w.I64Shl, w.I64Or, w.I64Or)
	c.LocalSet(t.fl)
	t.fdirty = true
	return true
}

// An SSEForm is an instruction of floating point of SSE: its format,
// whether it is of all the elements, and what it computes.
type sseFP struct {
	k      w.K
	packed bool
	arith  string
}

var sseFPs = map[x.Op]sseFP{
	x.ADDSS: {w.Single, false, "add"}, x.ADDSD: {w.Double, false, "add"},
	x.SUBSS: {w.Single, false, "sub"}, x.SUBSD: {w.Double, false, "sub"},
	x.MULSS: {w.Single, false, "mul"}, x.MULSD: {w.Double, false, "mul"},
	x.DIVSS: {w.Single, false, "div"}, x.DIVSD: {w.Double, false, "div"},
	x.SQRTSS: {w.Single, false, "sqrt"}, x.SQRTSD: {w.Double, false, "sqrt"},
	x.MINSS: {w.Single, false, "min"}, x.MINSD: {w.Double, false, "min"},
	x.MAXSS: {w.Single, false, "max"}, x.MAXSD: {w.Double, false, "max"},
	x.ADDPS: {w.Single, true, "add"}, x.ADDPD: {w.Double, true, "add"},
	x.SUBPS: {w.Single, true, "sub"}, x.SUBPD: {w.Double, true, "sub"},
	x.MULPS: {w.Single, true, "mul"}, x.MULPD: {w.Double, true, "mul"},
	x.DIVPS: {w.Single, true, "div"}, x.DIVPD: {w.Double, true, "div"},
	x.SQRTPS: {w.Single, true, "sqrt"}, x.SQRTPD: {w.Double, true, "sqrt"},
	x.MINPS: {w.Single, true, "min"}, x.MINPD: {w.Double, true, "min"},
	x.MAXPS: {w.Single, true, "max"}, x.MAXPD: {w.Double, true, "max"},
	x.CMPSS: {w.Single, false, "cmp"}, x.CMPSD_XMM: {w.Double, false, "cmp"},
	x.CMPPS: {w.Single, true, "cmp"}, x.CMPPD: {w.Double, true, "cmp"},
	x.ADDSUBPS: {w.Single, true, "addsub"}, x.ADDSUBPD: {w.Double, true, "addsub"},
	x.HADDPS: {w.Single, true, "hadd"}, x.HADDPD: {w.Double, true, "hadd"},
	x.HSUBPS: {w.Single, true, "hsub"}, x.HSUBPD: {w.Double, true, "hsub"},
}

// sseFloat translates the floating point of SSE that it takes.
func (t *xwtr) sseFloat() bool {
	c := &t.C
	i := &t.inst
	op := i.Op
	a, b := i.Args[0], i.Args[1]
	f, ok := sseFPs[op]
	if !ok {
		return false
	}
	if (f.arith == "addsub" || f.arith == "hadd" || f.arith == "hsub") && !t.has(x64.IsaSSE3) {
		return false
	}
	d, isX := xmmOf(a)
	if !isX {
		return false
	}
	size := 4
	if f.k.Dbl {
		size = 8
	}
	elems := 1
	if f.packed {
		elems = 16 / size
	}
	src, ok := t.fsrc(f.k, b, size*elems, f.packed && t.lane == nil)
	if !ok {
		return false
	}
	imm := 0
	if f.arith == "cmp" {
		v, isImm := i.Args[2].(x.Imm)
		if !isImm {
			return false
		}
		imm = int(v) & 7
		if t.lane != nil {
			imm = int(v) & 31 // VCMP's
		}
	}
	e := t.fp()
	k := f.k
	results := make([]uint32, elems)
	// one computes element el.
	one := func(el int) uint32 {
		var xl, yl uint32
		switch f.arith {
		case "hadd", "hsub":
			// Pairs of the destination, then of the source.
			half := elems / 2
			if el < half {
				xl = t.flocal(k, func() { t.xfloat(k, d, 2*el) })
				yl = t.flocal(k, func() { t.xfloat(k, d, 2*el+1) })
			} else {
				xl = t.flocal(k, func() { src(2 * (el - half)) })
				yl = t.flocal(k, func() { src(2*(el-half) + 1) })
			}
		default:
			xl = t.flocal(k, func() { t.xfloat(k, d, el) })
			yl = t.flocal(k, func() { src(el) })
		}
		r := t.Tmp(k.Ty())
		arith := f.arith
		switch arith {
		case "addsub":
			arith = map[bool]string{true: "sub", false: "add"}[el%2 == 0]
		case "hadd":
			arith = "add"
		case "hsub":
			arith = "sub"
		}
		switch arith {
		case "add":
			e.Add(k, xl, yl, r)
		case "sub":
			ny := t.flocal(k, func() { c.LocalGet(yl); c.Op(k.Op(w.F32Neg)) })
			e.Add(k, xl, ny, r)
		case "mul":
			e.Mul(k, xl, yl, r)
		case "div":
			e.Div(k, xl, yl, r)
		case "sqrt":
			e.Sqrt(k, yl, r)
		case "min", "max", "cmp":
			// A NaN raises Invalid; a denormal, Denormal.
			e.IsNaN(k, xl)
			e.IsNaN(k, yl)
			c.Op(w.I32Or)
			t.bail()
			e.Operands(k, xl, yl)
			if arith == "cmp" {
				// All ones where the predicate holds, of numbers.
				ri := t.Tmp(w.I64)
				// Of numbers, the predicates from 16 on are those below.
				switch p := imm & 15; p {
				case 3, 11: // UNORD, FALSE
					c.I32Const(0)
				case 7, 15: // ORD, TRUE
					c.I32Const(1)
				default:
					c.LocalGet(xl)
					c.LocalGet(yl)
					c.Op(k.Cmp(map[int]byte{0: w.F32Eq, 8: w.F32Eq, 1: w.F32Lt, 9: w.F32Lt, 2: w.F32Le, 10: w.F32Le,
						4: w.F32Ne, 12: w.F32Ne, 5: w.F32Ge, 13: w.F32Ge, 6: w.F32Gt, 14: w.F32Gt}[p]))
				}
				c.Op(w.I64ExtendI32U)
				c.I64Const(-1)
				c.Op(w.I64Mul)
				c.LocalSet(ri)
				return ri
			}
			// The second operand, unless the first is less (more): also
			// of two zeros.
			c.LocalGet(xl)
			c.LocalGet(yl)
			c.LocalGet(xl)
			c.LocalGet(yl)
			if arith == "min" {
				c.Op(k.Cmp(w.F32Lt))
			} else {
				c.Op(k.Cmp(w.F32Gt))
			}
			c.Select()
			c.LocalSet(r)
		}
		return r
	}
	for el := range elems {
		// Of an EVEX instruction, the elements that its opmask selects
		// alone, so that the others raise nothing (evex.go).
		if t.guard != nil {
			t.guard(el)
			c.If(w.Void)
		}
		results[el] = one(el)
		if t.guard != nil {
			c.End()
		}
	}
	// The results, to the elements of the destination.
	for el, r := range results {
		if f.arith == "cmp" {
			t.xsetBits(d, el, size, r)
			continue
		}
		t.xsetFloat(k, d, el, r)
	}
	return true
}

// sseConvert translates the conversions of SSE and its moves and shuffles
// of floating point.
func (t *xwtr) sseConvert() bool {
	c := &t.C
	i := &t.inst
	op := i.Op
	a, b := i.Args[0], i.Args[1]
	switch op {
	case x.CVTSI2SS, x.CVTSI2SD:
		d, isX := xmmOf(a)
		if !isX {
			return false
		}
		k := w.K{Dbl: op == x.CVTSI2SD}
		bits := t.width(b)
		src, ok := t.operand(b, bits, w.Load)
		if !ok || bits != 4 && bits != 8 {
			return false
		}
		e := t.fp()
		v := t.Tmp(w.I64)
		src.get()
		c.LocalSet(v)
		r := t.Tmp(k.Ty())
		e.FromInt(k, func() {
			c.LocalGet(v)
			if bits == 4 {
				c.Op(w.I32WrapI64)
			}
		}, 8*bits, false, r)
		t.xsetFloat(k, d, 0, r)
		return true
	case x.CVTTSS2SI, x.CVTTSD2SI, x.CVTSS2SI, x.CVTSD2SI:
		r, isReg := a.(x.Reg)
		if !isReg {
			return false
		}
		k := w.K{Dbl: op == x.CVTTSD2SI || op == x.CVTSD2SI}
		size := 4
		if k.Dbl {
			size = 8
		}
		src, ok := t.fsrc(k, b, size, false)
		if !ok {
			return false
		}
		_, bytes, _ := x64.RegInfo(r)
		e := t.fp()
		xl := t.flocal(k, func() { src(0) })
		mode := w.RoundNearest
		if op == x.CVTTSS2SI || op == x.CVTTSD2SI {
			mode = w.RoundZero
		}
		v := t.Tmp(w.I64)
		e.ToInt(k, xl, 8*bytes, false, mode)
		c.LocalSet(v)
		return t.writeReg(r, func() { c.LocalGet(v) })
	case x.CVTSS2SD, x.CVTSD2SS, x.CVTPS2PD, x.CVTPD2PS:
		d, isX := xmmOf(a)
		if !isX {
			return false
		}
		widen := op == x.CVTSS2SD || op == x.CVTPS2PD
		from, to := w.Double, w.Single
		if widen {
			from, to = to, from
		}
		elems := 1
		if op == x.CVTPS2PD || op == x.CVTPD2PS {
			elems = 2
		}
		size := 8
		if widen {
			size = 4
		}
		src, ok := t.fsrc(from, b, size*elems, op == x.CVTPD2PS && t.lane == nil)
		if !ok {
			return false
		}
		e := t.fp()
		var rs []uint32
		for el := range elems {
			xl := t.flocal(from, func() { src(el) })
			e.IsNaN(from, xl)
			t.bail()
			e.Operands(from, xl)
			r := t.Tmp(to.Ty())
			c.LocalGet(xl)
			if widen {
				c.Op(w.F64PromoteF32)
				c.LocalSet(r)
			} else {
				c.Op(w.F32DemoteF64)
				c.LocalSet(r)
				// What overflows, and what may be tiny.
				e.NotFinite(to, r)
				e.AbsLess(from, xl, 0x1p-126)
				c.LocalGet(xl)
				c.F64Const(0)
				c.Op(w.F32Ne+w.F64CmpDelta, w.I32And, w.I32Or)
				t.bail()
				c.LocalGet(r)
				c.Op(w.F64PromoteF32)
				c.LocalGet(xl)
				c.Op(w.F32Ne + w.F64CmpDelta)
				t.precision()
			}
			rs = append(rs, r)
		}
		if op == x.CVTPD2PS {
			// Two singles, and zeros above them.
			zero := t.Tmp(w.I64)
			c.I64Const(0)
			c.LocalSet(zero)
			t.xsetBits(d, 1, 8, zero)
		}
		for el, r := range rs {
			t.xsetFloat(to, d, el, r)
		}
		return true
	case x.CVTDQ2PS, x.CVTTPS2DQ, x.CVTPS2DQ, x.CVTDQ2PD, x.CVTTPD2DQ, x.CVTPD2DQ:
		d, isX := xmmOf(a)
		if !isX {
			return false
		}
		toFloat := op == x.CVTDQ2PS || op == x.CVTDQ2PD
		k := w.K{Dbl: op == x.CVTDQ2PD || op == x.CVTTPD2DQ || op == x.CVTPD2DQ}
		elems := 4
		if k.Dbl {
			elems = 2
		}
		// The integers, or the numbers, of the source.
		var ints func(e int)
		var floats func(e int)
		if toFloat {
			size := 4 * elems
			if s, isX := xmmOf(b); isX {
				ints = func(e int) { t.xget(s); c.SIMDLane(w.I32x4Extract, byte(e)) }
			} else if m, isMem := b.(x.Mem); isMem {
				h, ok := t.vmem(m, size, w.Load, op == x.CVTDQ2PS && t.lane == nil)
				if !ok {
					return false
				}
				ints = func(e int) { c.LocalGet(h); c.Mem(w.I32Load, 0, 0, 4*uint32(e)) }
			} else {
				return false
			}
		} else {
			var ok bool
			if floats, ok = t.fsrc(k, b, 16, t.lane == nil); !ok {
				return false
			}
		}
		e := t.fp()
		var rs []uint32
		for el := range elems {
			if toFloat {
				r := t.Tmp(k.Ty())
				e.FromInt(k, func() { ints(el) }, 32, false, r)
				rs = append(rs, r)
				continue
			}
			xl := t.flocal(k, func() { floats(el) })
			mode := w.RoundNearest
			if op == x.CVTTPS2DQ || op == x.CVTTPD2DQ {
				mode = w.RoundZero
			}
			v := t.Tmp(w.I64)
			e.ToInt(k, xl, 32, false, mode)
			c.LocalSet(v)
			rs = append(rs, v)
		}
		if toFloat {
			for el, r := range rs {
				t.xsetFloat(k, d, el, r)
			}
			return true
		}
		if k.Dbl { // two integers, and zeros above them
			zero := t.Tmp(w.I64)
			c.I64Const(0)
			c.LocalSet(zero)
			t.xsetBits(d, 1, 8, zero)
		}
		for el, r := range rs {
			t.xsetBits(d, el, 4, r)
		}
		return true
	}
	return false
}

// sseRound translates ROUNDSS, ROUNDSD, ROUNDPS and ROUNDPD: in the mode
// of the constant or of MXCSR, Precision unless the constant suppresses
// it.
func (t *xwtr) sseRound() bool {
	op := t.inst.Op
	c := &t.C
	i := &t.inst
	if !t.has(x64.IsaSSE41) {
		return false
	}
	d, isX := xmmOf(i.Args[0])
	imm, isImm := i.Args[2].(x.Imm)
	if !isX || !isImm {
		return false
	}
	k := w.K{Dbl: op == x.ROUNDSD || op == x.ROUNDPD}
	size := 4
	if k.Dbl {
		size = 8
	}
	elems := 1
	if op == x.ROUNDPS || op == x.ROUNDPD {
		elems = 16 / size
	}
	src, ok := t.fsrc(k, i.Args[1], size*elems, elems > 1 && t.lane == nil)
	if !ok {
		return false
	}
	mode := []int{w.RoundNearest, w.RoundMinus, w.RoundPlus, w.RoundZero}[imm&3]
	if imm&4 != 0 {
		mode = w.RoundNearest // MXCSR's, which fp checks
	}
	e := t.fp()
	var rs []uint32
	for el := range elems {
		xl := t.flocal(k, func() { src(el) })
		e.IsNaN(k, xl)
		t.bail()
		xd := xl
		if !k.Dbl {
			xd = t.flocal(w.Double, func() { c.LocalGet(xl); c.Op(w.F64PromoteF32) })
		}
		rd := t.Tmp(w.F64)
		e.Round(xd, mode)
		c.LocalSet(rd)
		if imm&8 == 0 {
			c.LocalGet(rd)
			c.LocalGet(xd)
			c.Op(w.F32Ne + w.F64CmpDelta)
			t.precision()
		}
		r := rd
		if !k.Dbl {
			r = t.flocal(k, func() { c.LocalGet(rd); c.Op(w.F32DemoteF64) })
		}
		rs = append(rs, r)
	}
	for el, r := range rs {
		t.xsetFloat(k, d, el, r)
	}
	return true
}

// sseShuffleFP translates the moves, unpacks, shuffles and blends of
// floating-point data, which compute nothing: shuffles of the destination
// and the source.
func (t *xwtr) sseShuffleFP() bool {
	c := &t.C
	i := &t.inst
	op := i.Op
	a, b := i.Args[0], i.Args[1]
	var lanes [16]byte
	set := func(at, from, n int) {
		for k := range n {
			lanes[at+k] = byte(from + k)
		}
	}
	identity := func() { set(0, 0, 16) }
	imm := 0
	if v, ok := i.Args[2].(x.Imm); ok {
		imm = int(v)
	}
	switch op {
	case x.MOVLPS, x.MOVLPD, x.MOVHPS, x.MOVHPD, x.MOVNTI, x.UNPCKLPS, x.UNPCKHPS, x.UNPCKLPD, x.UNPCKHPD,
		x.SHUFPS, x.SHUFPD, x.MOVHLPS, x.MOVLHPS, x.MOVSLDUP, x.MOVSHDUP, x.MOVDDUP, x.BLENDPS, x.BLENDPD,
		x.BLENDVPS, x.BLENDVPD:
	default:
		return false
	}
	// Moves of 8 bytes between memory and a half of a register.
	switch op {
	case x.MOVLPS, x.MOVLPD, x.MOVHPS, x.MOVHPD:
		half := uint32(0)
		if op == x.MOVHPS || op == x.MOVHPD {
			half = 8
		}
		if d, isX := xmmOf(a); isX {
			m, isMem := b.(x.Mem)
			if !isMem || t.lane != nil {
				return false
			}
			h, ok := t.vmem(m, 8, w.Load, false)
			if !ok {
				return false
			}
			c.LocalGet(xlRegs)
			c.LocalGet(h)
			c.Mem(w.I64Load, 0, 0, 0)
			c.Mem(w.I64Store, 0, 0, ymmOff(d)+half)
			return true
		}
		m, isMem := a.(x.Mem)
		s, isX := xmmOf(b)
		if !isMem || !isX || t.lane != nil {
			return false
		}
		h, ok := t.vmem(m, 8, w.Store, false)
		if !ok {
			return false
		}
		c.LocalGet(h)
		c.LocalGet(xlRegs)
		c.Mem(w.I64Load, 0, 0, ymmOff(s)+half)
		c.Mem(w.I64Store, 0, 0, 0)
		return true
	case x.MOVNTI:
		r, isReg := b.(x.Reg)
		m, isMem := a.(x.Mem)
		if !isReg || !isMem {
			return false
		}
		_, n, _ := x64.RegInfo(r)
		h, ok := t.vmem(m, n, w.Store, false)
		if !ok {
			return false
		}
		c.LocalGet(h)
		t.readReg(r)
		c.Mem(xstore(n), 0, 0, 0)
		return true
	}
	d, isX := xmmOf(a)
	if !isX {
		return false
	}
	var src func()
	srcSize := 16
	switch op {
	case x.MOVDDUP:
		srcSize = 8
	}
	if s, isX := xmmOf(b); isX {
		src = func() { t.xget(s) }
	} else if m, isMem := b.(x.Mem); isMem {
		aligned := t.lane == nil && op != x.MOVDDUP && op != x.MOVSLDUP && op != x.MOVSHDUP
		h, ok := t.vmem(m, srcSize, w.Load, aligned)
		if !ok {
			return false
		}
		if srcSize == 8 {
			src = func() { c.LocalGet(h); c.Mem(w.I64Load, 0, 0, 0); c.SIMD(w.I64x2Splat) }
		} else {
			src = func() { c.LocalGet(h); c.V128Load(0, 0) }
		}
	} else {
		return false
	}
	switch op {
	case x.UNPCKLPS:
		set(0, 0, 4)
		set(4, 16, 4)
		set(8, 4, 4)
		set(12, 20, 4)
	case x.UNPCKHPS:
		set(0, 8, 4)
		set(4, 24, 4)
		set(8, 12, 4)
		set(12, 28, 4)
	case x.UNPCKLPD:
		set(0, 0, 8)
		set(8, 16, 8)
	case x.UNPCKHPD:
		set(0, 8, 8)
		set(8, 24, 8)
	case x.SHUFPS:
		for k := range 4 {
			from := 4 * (imm >> (2 * k) & 3)
			if k >= 2 {
				from += 16
			}
			set(4*k, from, 4)
		}
	case x.SHUFPD:
		set(0, 8*(imm&1), 8)
		set(8, 16+8*(imm>>1&1), 8)
	case x.MOVHLPS:
		identity()
		set(0, 24, 8)
	case x.MOVLHPS:
		identity()
		set(8, 16, 8)
	case x.MOVSLDUP, x.MOVSHDUP, x.MOVDDUP:
		if !t.has(x64.IsaSSE3) {
			return false
		}
		switch op {
		case x.MOVSLDUP:
			set(0, 16, 4)
			set(4, 16, 4)
			set(8, 24, 4)
			set(12, 24, 4)
		case x.MOVSHDUP:
			set(0, 20, 4)
			set(4, 20, 4)
			set(8, 28, 4)
			set(12, 28, 4)
		default:
			set(0, 16, 8)
			set(8, 16, 8)
		}
	case x.BLENDPS, x.BLENDPD:
		if !t.has(x64.IsaSSE41) {
			return false
		}
		size := 4
		if op == x.BLENDPD {
			size = 8
		}
		for k := range 16 / size {
			from := k * size
			if imm>>k&1 != 0 {
				from += 16
			}
			set(k*size, from, size)
		}
	case x.BLENDVPS, x.BLENDVPD:
		if !t.has(x64.IsaSSE41) {
			return false
		}
		// Where the sign of an element of XMM0 is set, the source's.
		t.putXMM(d, func() {
			src()
			t.xget(d)
			t.xget(0)
			if op == x.BLENDVPS {
				c.I32Const(31)
				c.SIMD(0xac) // i32x4.shr_s
			} else {
				c.I32Const(63)
				c.SIMD(0xcc) // i64x2.shr_s
			}
			c.SIMD(w.V128Bitselect)
		})
		return true
	default:
		return false
	}
	t.putXMM(d, func() {
		t.xget(d)
		src()
		c.Shuffle(lanes)
	})
	return true
}

// sseReciprocal translates RCPSS, RCPPS, RSQRTSS and RSQRTPS as the
// interpreter's reciprocal approximates them: 1/x or 1/sqrt(x) in double
// precision, rounded to single; a denormal is a zero, and a denormal
// result one too. They leave MXCSR as it is.
func (t *xwtr) sseReciprocal() bool {
	c := &t.C
	i := &t.inst
	op := i.Op
	d, isX := xmmOf(i.Args[0])
	if !isX {
		return false
	}
	packed := op == x.RCPPS || op == x.RSQRTPS
	sqrt := op == x.RSQRTSS || op == x.RSQRTPS
	elems := 1
	if packed {
		elems = 4
	}
	src, ok := t.fsrc(w.Single, i.Args[1], 4*elems, packed && t.lane == nil)
	if !ok {
		return false
	}
	results := make([]uint32, elems)
	for el := range results {
		v, mag, r := t.Tmp(w.I32), t.Tmp(w.I32), t.Tmp(w.I32)
		src(el)
		c.Op(w.I32ReinterpretF32)
		c.LocalTee(v)
		c.I32Const(0x7fffffff)
		c.Op(w.I32And)
		c.LocalSet(mag)
		choose := func(alt func(), cond func()) {
			alt()
			c.LocalGet(r)
			cond()
			c.Select()
			c.LocalSet(r)
		}
		sign := func() {
			c.LocalGet(v)
			c.I32Const(-0x80000000)
			c.Op(w.I32And)
		}
		c.F64Const(1)
		c.LocalGet(v)
		c.Op(w.F32ReinterpretI32, w.F64PromoteF32)
		if sqrt {
			c.Op(w.F32Sqrt + w.F64Delta)
		}
		c.Op(w.F32Div+w.F64Delta, w.F32DemoteF64, w.I32ReinterpretF32)
		c.LocalSet(r)
		choose(sign, func() { // a result too small for a normal number
			c.LocalGet(r)
			c.I32Const(0x7f800000)
			c.Op(w.I32And, w.I32Eqz)
		})
		if sqrt {
			choose(func() { c.I32Const(-0x400000) }, func() { // of a negative number
				c.LocalGet(v)
				c.I32Const(0)
				c.Op(w.I32LtS)
			})
		}
		choose(func() { sign(); c.I32Const(0x7f800000); c.Op(w.I32Or) }, func() { // of a denormal, or zero
			c.LocalGet(mag)
			c.I32Const(0x00800000)
			c.Op(w.I32LtU)
		})
		choose(func() { c.LocalGet(v); c.I32Const(0x400000); c.Op(w.I32Or) }, func() { // of a NaN, quiet
			c.LocalGet(mag)
			c.I32Const(0x7f800000)
			c.Op(w.I32GtU)
		})
		results[el] = t.flocal(w.Single, func() {
			c.LocalGet(r)
			c.Op(w.F32ReinterpretI32)
		})
	}
	for el, l := range results {
		t.xsetFloat(w.Single, d, el, l)
	}
	return true
}

// sseDot translates DPPS and DPPD: the products of the elements that the
// constant's high bits choose, their sum, in pairs, and that in the
// elements its low bits choose, zeros in the others.
func (t *xwtr) sseDot() bool {
	i := &t.inst
	k, n := w.Single, 4
	if i.Op == x.DPPD {
		k, n = w.Double, 8
	}
	d, isX := xmmOf(i.Args[0])
	v, isImm := i.Args[2].(x.Imm)
	if !isX || !isImm || !t.has(x64.IsaSSE41) {
		return false
	}
	imm := int(byte(v))
	src, ok := t.fsrc(k, i.Args[1], 16, t.lane == nil)
	if !ok {
		return false
	}
	e := t.fp()
	zero := t.flocal(k, func() { e.Const(k, 0) })
	terms := make([]uint32, 16/n)
	for j := range terms {
		terms[j] = zero
		if imm&(0x10<<j) != 0 {
			xl := t.flocal(k, func() { t.xfloat(k, d, j) })
			yl := t.flocal(k, func() { src(j) })
			terms[j] = t.Tmp(k.Ty())
			e.Mul(k, xl, yl, terms[j])
		}
	}
	sum := func(a, b uint32) uint32 {
		r := t.Tmp(k.Ty())
		e.Add(k, a, b, r)
		return r
	}
	total := sum(terms[0], terms[1])
	if n == 4 {
		total = sum(total, sum(terms[2], terms[3]))
	}
	for j := range terms {
		r := zero
		if imm&(1<<j) != 0 {
			r = total
		}
		t.xsetFloat(k, d, j, r)
	}
	return true
}
