package wasm

import (
	"math"

	"github.com/adrianliechti/roomette/internal/a64"
	w "github.com/adrianliechti/roomette/internal/wasm"
)

// SVE's floating point of single and double precision, for the translator
// to WebAssembly (sve.go), element by element with the arithmetic of fp.go
// and fpvec.go: what raises an exception but Inexact, and all of it while
// FPCR is not the default, is the interpreter's. An inactive element is
// not worked out at all, as it raises nothing. While FPSR has Inexact
// already, FADD, FSUB, FMUL, FDIV and the fused multiply-adds work out all
// the elements at once, with the host's vectors, where no element raises
// anything else (zfvec, zfmaFused).

// zfk is the format of the elements of bits 23:22, and their size; half
// precision is the interpreter's.
func zfk(inst uint32) (k wfp, eb uint32, ok bool) {
	switch inst >> 22 & 3 {
	case 2:
		return wSingle, 32, true
	case 3:
		return wDouble, 64, true
	}
	return wfp{}, 0, false
}

// zfloadAt loads the number of format k at byte off of Zn into a new local.
func (t *wtr) zfloadAt(k wfp, n, off uint32) uint32 {
	c := &t.C
	l := t.ftmp(k)
	c.LocalGet(lRegs)
	if k.Dbl {
		c.Mem(w.F64Load, 0, 0, vOff(n)+off)
	} else {
		c.Mem(w.F32Load, 0, 0, vOff(n)+off)
	}
	c.LocalSet(l)
	return l
}

// zflanes pushes a vector of elements of eb bits: f pushes element e, an
// i64 of its bits, where it is active in Pg (all of them if g is negative),
// and the others are Zd's.
func (t *wtr) zflanes(eb uint32, g int, d uint32, f func(e int)) {
	c := &t.C
	all := g < 0 || t.pAll(uint32(g), eb)
	gv, known := uint32(0xffff), true
	var pl uint32
	if !all {
		if gv, known = t.pKnown(uint32(g)); !known {
			pl = t.plocal(uint32(g), eb)
		}
	}
	start := t.zeros
	if g >= 0 {
		start = func() { t.vget(d) }
	}
	t.lanes(eb, 0, zLanes(eb), start, func(e int) {
		switch {
		case known && gv>>(e*int(eb)/8)&1 != 0:
			f(e)
		case known:
			t.zelem(d, e, eb, false)
		default:
			t.active(pl, e, eb)
			c.If(w.I64)
			f(e)
			c.Else()
			t.zelem(d, e, eb, false)
			c.End()
		}
	})
}

// zFPOps are the interpreter's: the predicated operations of two vectors by
// bits 19:16, -2 FSCALE.
var zFPOps = [16]int{a64.FAdd, a64.FSub, a64.FMul, a64.FSub, a64.FMaxNM, a64.FMinNM, a64.FMax, a64.FMin, a64.FAbd, -2, a64.FMulX, -1, a64.FDiv, a64.FDiv, -1, -1}

// zFPBinary translates FADD to FDIV of two vectors, predicated, but
// FSCALE.
func (t *wtr) zFPBinary(inst uint32) bool {
	opc := inst >> 16 & 15
	op := zFPOps[opc]
	k, eb, ok := zfk(inst)
	if !ok || op < 0 {
		return false
	}
	g, m, d := inst>>10&7, a64.Rn(inst), a64.Rd(inst)
	t.fbegin()
	if t.pNone(g, eb) {
		return true
	}
	reversed := opc == 3 || opc == 12 // FSUBR, FDIVR
	xR, yR := d, m
	if reversed {
		xR, yR = m, d
	}
	fast := t.zfvec(op, k, eb, int(g), d, xR, yR)
	t.zflanes(eb, int(g), d, func(e int) { t.fop(op, k, t.felem(k, xR, e), t.felem(k, yR, e), 0) })
	t.zput(d)
	if fast {
		t.C.End()
	}
	return true
}

// zFPBinaryImm translates FADD, FSUB, FMUL, FSUBR, FMAXNM, FMINNM, FMAX
// and FMIN of a vector and a constant, predicated.
func (t *wtr) zFPBinaryImm(inst uint32) bool {
	k, eb, ok := zfk(inst)
	if !ok {
		return false
	}
	opc, one := inst>>16&7, inst>>5&1 != 0
	v := 0.5
	switch {
	case opc == 2 && one:
		v = 2
	case opc >= 4 && !one:
		v = 0
	case one:
		v = 1
	}
	op := [8]int{a64.FAdd, a64.FSub, a64.FMul, a64.FSub, a64.FMaxNM, a64.FMinNM, a64.FMax, a64.FMin}[opc]
	g, d := inst>>10&7, a64.Rd(inst)
	t.fbegin()
	if t.pNone(g, eb) {
		return true
	}
	t.zflanes(eb, int(g), d, func(e int) {
		x, y := t.felem(k, d, e), t.ftmp(k)
		t.fconst(k, v)
		t.C.LocalSet(y)
		if opc == 3 {
			x, y = y, x
		}
		t.fop(op, k, x, y, 0)
	})
	t.zput(d)
	return true
}

// zFPUnpredicated translates FADD, FSUB, FMUL, FRECPS and FRSQRTS of two
// vectors.
func (t *wtr) zFPUnpredicated(inst uint32) bool {
	k, eb, ok := zfk(inst)
	op := [8]int{a64.FAdd, a64.FSub, a64.FMul, -2, -1, -1, a64.FRecps, a64.FRsqrts}[inst>>10&7]
	if !ok || op < 0 {
		return false
	}
	n, m, d := a64.Rn(inst), a64.Rm(inst), a64.Rd(inst)
	t.fbegin()
	fast := t.zfvec(op, k, eb, -1, d, n, m)
	t.zflanes(eb, -1, 0, func(e int) { t.fop(op, k, t.felem(k, n, e), t.felem(k, m, e), 0) })
	t.zput(d)
	if fast {
		t.C.End()
	}
	return true
}

// zfmaFused writes Zd from the host's fused multiply-adds of all the
// active elements at once, x*y + a, while FPSR has Inexact already, as
// fmlaFused does. It says whether it did: the code of the other case is
// the caller's, in an Else that fmlaEnd ends.
func (t *wtr) zfmaFused(k wfp, eb, g, d, aR, xR, yR uint32, negX, negA bool) bool {
	if !t.feat.FusedMulAdd {
		return false
	}
	c := &t.C
	all := t.pAll(g, eb)
	var mk uint32
	if !all {
		mk = t.pmaskLocal(g, eb)
	}
	cmp, sign, madd, allTrue := uint32(0), uint32(0), uint32(w.F32x4RelaxedMadd), uint32(w.I32x4AllTrue)
	if k.Dbl {
		cmp, sign, madd, allTrue = w.F64x2CmpDelta, w.F64x2Delta, w.F64x2RelaxedMadd, w.I64x2AllTrue
	}
	t.sticky()
	c.If(w.Void)
	x, y, acc, r := t.TmpV128(), t.TmpV128(), t.TmpV128(), t.TmpV128()
	for _, v := range []struct {
		reg, l uint32
		neg    bool
	}{{xR, x, negX}, {yR, y, false}, {aR, acc, negA}} {
		t.vget(v.reg)
		if v.neg {
			c.SIMD(w.F32x4Neg + sign)
		}
		c.LocalSet(v.l)
	}
	c.LocalGet(x)
	c.LocalGet(y)
	c.LocalGet(acc)
	c.SIMD(madd)
	c.LocalSet(r)
	// Each element a finite sum of at least the bound, or an exact zero.
	abs := func(cmpOp uint32, v float64) {
		c.LocalGet(r)
		c.SIMD(w.F32x4Abs + sign)
		t.fconst(k, v)
		c.SIMD(fsplat(k))
		c.SIMD(cmpOp + cmp)
	}
	abs(w.F32x4Ge, w.FusedLeast(k))
	abs(w.F32x4Lt, math.Inf(1))
	c.SIMD(w.V128And)
	zero := func(l uint32) {
		c.LocalGet(l)
		t.zeros()
		c.SIMD(w.F32x4Eq + cmp)
	}
	zero(r)
	zero(acc)
	c.SIMD(w.V128And)
	zero(x)
	zero(y)
	c.SIMD(w.V128Or)
	c.SIMD(w.V128And)
	c.SIMD(w.V128Or)
	if !all {
		// The inactive elements are not the instruction's.
		c.LocalGet(mk)
		c.SIMD(w.V128Not)
		c.SIMD(w.V128Or)
	}
	c.SIMD(allTrue)
	c.Op(w.I32Eqz)
	t.bail()
	c.LocalGet(r)
	if !all {
		t.vget(d)
		c.LocalGet(mk)
		c.SIMD(w.V128Bitselect)
	}
	t.zput(d)
	c.Else()
	t.exactFMA = true
	return true
}

// zfvec writes Zd from the host's FADD, FSUB, FMUL or FDIV (op) of all the
// active elements of Zx and Zy at once, of Pg (all of them if g is
// negative), while FPSR has Inexact already: each is rounded once, as the
// interpreter rounds it, and the block leaves for the interpreter unless
// every element raises nothing but Inexact. That is a finite result of at
// least w.FusedLeast, which no NaN or infinite operand, no overflow and no
// underflow gives, or an exact zero: any of a sum, and of a product or a
// quotient where a zero operand gives it. It says whether it did: the code
// of the other case is the caller's, in an Else that the caller ends.
func (t *wtr) zfvec(op int, k wfp, eb uint32, g int, d, xR, yR uint32) bool {
	var arith uint32
	switch op {
	case a64.FAdd:
		arith = w.F32x4Add
	case a64.FSub:
		arith = w.F32x4Sub
	case a64.FMul:
		arith = w.F32x4Mul
	case a64.FDiv:
		arith = w.F32x4Div
	default:
		return false
	}
	c := &t.C
	all := g < 0 || t.pAll(uint32(g), eb)
	var mk uint32
	if !all {
		mk = t.pmaskLocal(uint32(g), eb)
	}
	cmp, sign, allTrue := uint32(0), uint32(0), uint32(w.I32x4AllTrue)
	if k.Dbl {
		cmp, sign, allTrue = w.F64x2CmpDelta, w.F64x2Delta, w.I64x2AllTrue
	}
	t.sticky()
	c.If(w.Void)
	x, y, r := t.TmpV128(), t.TmpV128(), t.TmpV128()
	t.vget(xR)
	c.LocalTee(x)
	t.vget(yR)
	c.LocalTee(y)
	c.SIMD(arith + sign)
	c.LocalSet(r)
	abs := func(cmpOp uint32, v float64) {
		c.LocalGet(r)
		c.SIMD(w.F32x4Abs + sign)
		t.fconst(k, v)
		c.SIMD(fsplat(k))
		c.SIMD(cmpOp + cmp)
	}
	abs(w.F32x4Ge, w.FusedLeast(k))
	abs(w.F32x4Lt, math.Inf(1))
	c.SIMD(w.V128And)
	zero := func(l uint32) {
		c.LocalGet(l)
		t.zeros()
		c.SIMD(w.F32x4Eq + cmp)
	}
	zero(r)
	switch op {
	case a64.FMul:
		zero(x)
		zero(y)
		c.SIMD(w.V128Or)
		c.SIMD(w.V128And)
	case a64.FDiv:
		zero(x)
		c.SIMD(w.V128And)
	}
	c.SIMD(w.V128Or)
	if !all {
		// The inactive elements are not the instruction's.
		c.LocalGet(mk)
		c.SIMD(w.V128Not)
		c.SIMD(w.V128Or)
	}
	c.SIMD(allTrue)
	c.Op(w.I32Eqz)
	t.bail()
	c.LocalGet(r)
	if !all {
		t.vget(d)
		c.LocalGet(mk)
		c.SIMD(w.V128Bitselect)
	}
	t.zput(d)
	c.Else()
	return true
}

// zFPMulAdd translates FMLA, FMLS, FNMLA, FNMLS, FMAD, FMSB, FNMAD and
// FNMSB.
func (t *wtr) zFPMulAdd(inst uint32) bool {
	k, eb, ok := zfk(inst)
	if !ok {
		return false
	}
	opc := inst >> 13 & 7
	negX, negA := opc&3 == 1 || opc&3 == 2, opc&2 != 0
	g, o, m, d := inst>>10&7, a64.Rn(inst), a64.Rm(inst), a64.Rd(inst)
	aR, xR, yR := d, o, m
	if opc&4 != 0 { // FMAD and its kin: the addend is Zm
		aR, xR, yR = m, d, o
	}
	t.fbegin()
	if t.pNone(g, eb) {
		return true
	}
	fused := t.zfmaFused(k, eb, g, d, aR, xR, yR, negX, negA)
	t.zflanes(eb, int(g), d, func(e int) {
		a, x, y := t.felem(k, aR, e), t.felem(k, xR, e), t.felem(k, yR, e)
		if negX {
			x = t.fnegated(k, x)
		}
		if negA {
			a = t.fnegated(k, a)
		}
		r := t.ftmp(k)
		t.ffma(k, a, x, y, r)
		t.fbits(k, r)
	})
	t.zput(d)
	t.fmlaEnd(fused)
	return true
}

// zfIndexed decodes the element of FMLA, FMLS and FMUL by element: the
// format, its size, Zm and the index; half precision is the interpreter's.
func zfIndexed(inst uint32) (k wfp, eb, m uint32, index int, ok bool) {
	switch inst >> 22 & 3 {
	case 2:
		return wSingle, 32, inst >> 16 & 7, int(inst >> 19 & 3), true
	case 3:
		return wDouble, 64, inst >> 16 & 15, int(inst >> 20 & 1), true
	}
	return wfp{}, 0, 0, 0, false
}

// zFPMulAddIndexed translates FMLA and FMLS of a vector and an indexed
// element.
func (t *wtr) zFPMulAddIndexed(inst uint32) bool {
	k, eb, mr, index, ok := zfIndexed(inst)
	if !ok {
		return false
	}
	n, d := a64.Rn(inst), a64.Rd(inst)
	t.fbegin()
	y := t.felem(k, mr, index)
	t.zflanes(eb, -1, d, func(e int) {
		x := t.felem(k, n, e)
		if inst>>10&1 != 0 {
			x = t.fnegated(k, x)
		}
		r := t.ftmp(k)
		t.ffma(k, t.felem(k, d, e), x, y, r)
		t.fbits(k, r)
	})
	t.zput(d)
	return true
}

// zFPMulIndexed translates FMUL of a vector and an indexed element.
func (t *wtr) zFPMulIndexed(inst uint32) bool {
	k, eb, mr, index, ok := zfIndexed(inst)
	if !ok {
		return false
	}
	n := a64.Rn(inst)
	t.fbegin()
	y := t.felem(k, mr, index)
	t.zflanes(eb, -1, 0, func(e int) { t.fop(a64.FMul, k, t.felem(k, n, e), y, 0) })
	t.zput(a64.Rd(inst))
	return true
}

// zfnum pops the bits of a number of format k, an i64, into a new local.
func (t *wtr) zfnum(k wfp) uint32 {
	c := &t.C
	if k.Dbl {
		c.Op(w.F64ReinterpretI64)
	} else {
		c.Op(w.I32WrapI64, w.F32ReinterpretI32)
	}
	l := t.ftmp(k)
	c.LocalSet(l)
	return l
}

// zFPReduce translates FADDV, FMAXV and FMINV: the active elements, and
// the inactive ones as the identity of the operation, reduced pairwise.
func (t *wtr) zFPReduce(inst uint32) bool {
	c := &t.C
	k, eb, ok := zfk(inst)
	opc := inst >> 16 & 7
	op, id := a64.FAdd, 0.0
	switch {
	case !ok, opc >= 1 && opc <= 5: // FMAXNMV and FMINNMV, whose identity is a NaN, too
		return false
	case opc == 6:
		op, id = a64.FMax, math.Inf(-1)
	case opc == 7:
		op, id = a64.FMin, math.Inf(1)
	}
	g, n := inst>>10&7, a64.Rn(inst)
	t.fbegin()
	gv, known := t.pKnown(g)
	var pl uint32
	if !known {
		pl = t.plocal(g, eb)
	}
	v := make([]uint32, zLanes(eb))
	for e := range v {
		on := known && gv>>(e*int(eb)/8)&1 != 0
		switch {
		case on:
			v[e] = t.felem(k, n, e)
		case known:
			v[e] = t.ftmp(k)
			t.fconst(k, id)
			c.LocalSet(v[e])
		default:
			x := t.felem(k, n, e)
			v[e] = t.ftmp(k)
			c.LocalGet(x)
			t.fconst(k, id)
			t.active(pl, e, eb)
			c.Select()
			c.LocalSet(v[e])
		}
	}
	var reduce func(v []uint32) uint32
	reduce = func(v []uint32) uint32 {
		if len(v) == 1 {
			return v[0]
		}
		h := len(v) / 2
		a, b := reduce(v[:h]), reduce(v[h:])
		t.fop(op, k, a, b, 0)
		return t.zfnum(k)
	}
	r := reduce(v)
	t.zscalar(a64.Rd(inst), eb, func() { t.fbits(k, r) })
	return true
}

// zFPAddOrdered translates FADDA: Vdn plus the active elements of Zm, one
// after the other.
func (t *wtr) zFPAddOrdered(inst uint32) bool {
	c := &t.C
	k, eb, ok := zfk(inst)
	if !ok {
		return false
	}
	g, m, d := inst>>10&7, a64.Rn(inst), a64.Rd(inst)
	t.fbegin()
	acc := t.felem(k, d, 0)
	gv, known := t.pKnown(g)
	var pl uint32
	if !known {
		pl = t.plocal(g, eb)
	}
	for e := range zLanes(eb) {
		if known && gv>>(e*int(eb)/8)&1 == 0 {
			continue
		}
		if !known {
			t.active(pl, e, eb)
			c.If(w.Void)
		}
		r := t.ftmp(k)
		t.fadd(k, acc, t.felem(k, m, e), r)
		c.LocalGet(r)
		c.LocalSet(acc)
		if !known {
			c.End()
		}
	}
	t.zscalar(d, eb, func() { t.fbits(k, acc) })
	return true
}

// Conditions of the floating-point compares beyond the integer ones, as
// the interpreter's.
const (
	zUO = zLS + 1 + iota
	zACGE
	zACGT
)

// zFPCompare translates FCMGE, FCMGT, FCMEQ, FCMNE, FCMUO, FACGE and FACGT
// of vectors.
func (t *wtr) zFPCompare(inst uint32) bool {
	cond := [8]int{zGE, zGT, zEQ, zNE, zUO, zACGE, -1, zACGT}[inst>>13&4|inst>>12&2|inst>>4&1]
	return cond >= 0 && t.zFPCompareWith(inst, cond, true)
}

// zFPCompareZero translates FCMGE, FCMGT, FCMLT, FCMLE, FCMEQ and FCMNE of
// a vector and zero.
func (t *wtr) zFPCompareZero(inst uint32) bool {
	cond := [8]int{zGE, zGT, zLT, zLE, zEQ, -1, zNE, -1}[inst>>15&6|inst>>4&1]
	return cond >= 0 && t.zFPCompareWith(inst, cond, false)
}

// zFPCompareWith sets the active elements of Pd where cond holds of Zn and
// Zm, or of Zn and zero; a NaN is the interpreter's.
func (t *wtr) zFPCompareWith(inst uint32, cond int, vectors bool) bool {
	c := &t.C
	k, eb, ok := zfk(inst)
	if !ok {
		return false
	}
	g, n, m := inst>>10&7, a64.Rn(inst), a64.Rm(inst)
	t.fbegin()
	gv, known := t.pKnown(g)
	var pl uint32
	if !known {
		pl = t.plocal(g, eb)
	}
	var zero uint32
	if !vectors {
		zero = t.ftmp(k)
		t.fconst(k, 0)
		c.LocalSet(zero)
	}
	r := t.TmpI32()
	c.I32Const(0)
	c.LocalSet(r)
	for e := range zLanes(eb) {
		if known && gv>>(e*int(eb)/8)&1 == 0 {
			continue
		}
		if !known {
			t.active(pl, e, eb)
			c.If(w.Void)
		}
		x, y := t.felem(k, n, e), zero
		if vectors {
			y = t.felem(k, m, e)
		}
		t.isNaN(k, x)
		t.isNaN(k, y)
		c.Op(w.I32Or)
		t.bail()
		c.LocalGet(r)
		get := func(l uint32) {
			c.LocalGet(l)
			if cond == zACGE || cond == zACGT {
				c.Op(k.Op(w.F32Abs))
			}
		}
		switch cond {
		case zUO:
			c.I32Const(0)
		case zLT, zLE:
			get(y)
			get(x)
		default:
			get(x)
			get(y)
		}
		switch cond {
		case zEQ:
			c.Op(k.Cmp(w.F32Eq))
		case zNE:
			c.Op(k.Cmp(w.F32Ne))
		case zGE, zACGE, zLE:
			c.Op(k.Cmp(w.F32Ge))
		case zGT, zACGT, zLT:
			c.Op(k.Cmp(w.F32Gt))
		}
		if e > 0 {
			c.I32Const(int32(e) * int32(eb) / 8)
			c.Op(w.I32Shl)
		}
		c.Op(w.I32Or)
		c.LocalSet(r)
		if !known {
			c.End()
		}
	}
	c.LocalGet(r)
	t.pput(inst & 15)
	return true
}

// zConversions are the interpreter's: the integers and the formats that
// SCVTF, UCVTF, FCVTZS and FCVTZU convert between, by bits 23:22 and
// 18:17, but of half precision; dbl says that the format is double.
var zConversions = [16]struct {
	ib  int
	dbl bool
}{0xa: {32, false}, 0xc: {32, true}, 0xe: {64, false}, 0xf: {64, true}}

// zFPUnary translates FSQRT, SCVTF, UCVTF, FCVTZS and FCVTZU of single and
// double precision, predicated.
func (t *wtr) zFPUnary(inst uint32) bool {
	c := &t.C
	esz, op := inst>>22&3, inst>>16&31
	g, n, d := inst>>10&7, a64.Rn(inst), a64.Rd(inst)
	switch {
	case op == 13: // FSQRT
		k, eb, ok := zfk(inst)
		if !ok {
			return false
		}
		t.fbegin()
		t.zflanes(eb, int(g), d, func(e int) {
			r := t.ftmp(k)
			t.fsqrt(k, t.felem(k, n, e), r)
			t.fbits(k, r)
		})
	case op >= 16:
		cv := zConversions[esz<<2|op>>1&3]
		if cv.ib == 0 {
			return false
		}
		k, ib, unsigned := wfp{Dbl: cv.dbl}, cv.ib, op&1 != 0
		eb := uint32(max(ib, 32))
		if k.Dbl {
			eb = 64
		}
		t.fbegin()
		t.zflanes(eb, int(g), d, func(e int) {
			off := uint32(e) * eb / 8
			if op < 24 { // SCVTF, UCVTF
				r := t.ftmp(k)
				t.fromInt(k, func() {
					c.LocalGet(lRegs)
					if ib == 32 {
						c.Mem(w.I32Load, 0, 0, vOff(n)+off)
					} else {
						c.Mem(w.I64Load, 0, 0, vOff(n)+off)
					}
				}, ib, unsigned, r)
				t.fbits(k, r)
				return
			}
			t.ftoInt(k, t.zfloadAt(k, n, off), ib, unsigned, fmZ)
			if ib == 32 && eb == 64 && !unsigned {
				c.Op(w.I32WrapI64, w.I64ExtendI32S)
			}
		})
	default:
		return false
	}
	t.zput(d)
	return true
}
