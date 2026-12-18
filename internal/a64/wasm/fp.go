package wasm

import (
	"math"

	"github.com/adrianliechti/roomette/internal/a64"
	w "github.com/adrianliechti/roomette/internal/wasm"
)

// Scalar floating point of single and double precision, for the translator
// to WebAssembly. WebAssembly's arithmetic is IEEE 754's, rounded to
// nearest, and so is AArch64's with FPCR as Linux leaves it; but FPSR
// collects the exceptions that operations raise, and WebAssembly tells none.
// So the translation works out the one that ordinary operations raise,
// Inexact: an addition with Knuth's TwoSum, a product with Dekker's
// (Veltkamp's splitting), and a quotient or a square root by multiplying
// back. Whatever might raise another (a NaN, an infinity, a result that
// overflows or is tiny) goes to the interpreter, as does all of it when
// FPCR is not the default.

// fpcrPlain are the bits of FPCR that must be clear for the translation:
// the rounding mode, flushing to zero, the default NaN, FEAT_AFP's.
const fpcrPlain = a64.FpcrRMode | a64.FpcrFZ | a64.FpcrDN | a64.FpcrFIZ | a64.FpcrAH | a64.FpcrNEP

const (
	fpsrIOC = 1 << 0
	fpsrIXC = 1 << 4
)

// wfp is a format of scalar floating point: single or double.
type wfp = w.K

var (
	wSingle = w.Single
	wDouble = w.Double
)

// fkindH is fkind, and half precision for a guest with FP16, in the half
// mode, whose numbers are doubles (half.go).
func (t *wtr) fkindH(inst uint32) (wfp, bool) {
	if inst>>22&3 == 3 && t.isa&a64.IsaFP16 != 0 {
		t.half = true
		return wDouble, true
	}
	return fkind(inst)
}

// fkind is the format of the type field of scalar floating point (bits
// 23:22): single or double.
func fkind(inst uint32) (wfp, bool) {
	switch inst >> 22 & 3 {
	case 0:
		return wSingle, true
	case 1:
		return wDouble, true
	}
	return wfp{}, false
}

// ftmp is a scratch local of format k, another each time in one
// instruction.
func (t *wtr) ftmp(k wfp) uint32 { return t.TmpF(k.Dbl) }

// fbegin starts an instruction of floating point: it leaves the block for
// the interpreter unless FPCR is the default.
func (t *wtr) fbegin() { t.fbeginWith(0) }

// fbeginWith is fbegin, of which the bits extra of FPCR have to be clear
// too. A block checks each bit once, before the first instruction that
// needs it clear (fpcrClear): a check that fails leaves at that
// instruction, as it would at a later one.
func (t *wtr) fbeginWith(extra int32) {
	c := &t.C
	t.ResetTmp()
	mask := int32(fpcrPlain) | extra
	if t.half {
		mask |= a64.FpcrFZ16
	}
	if mask&^t.fpcrClear == 0 {
		return
	}
	c.LocalGet(lRegs)
	c.Mem(w.I32Load, 0, 2, a64.RegFPCR)
	c.I32Const(mask)
	c.Op(w.I32And)
	t.bail()
	// Not from within the instruction's own branches, which a later
	// instruction does not run after.
	if c.Depth() == t.depth0 {
		t.fpcrClear |= mask
	}
}

// bail pops an i32 and leaves the block for the interpreter to run the
// instruction if it is not zero.
func (t *wtr) bail() {
	t.C.If(w.Void)
	t.exitAt(t.i, wbHost)
	t.C.End()
}

// raise pops an i32 of exception bits and adds them to FPSR.
func (t *wtr) raise() {
	c := &t.C
	x := t.TmpI32()
	c.LocalSet(x)
	c.LocalGet(lRegs)
	c.LocalGet(lRegs)
	c.Mem(w.I32Load, 0, 2, a64.RegFPSR)
	c.LocalGet(x)
	c.Op(w.I32Or)
	c.Mem(w.I32Store, 0, 2, a64.RegFPSR)
}

// inexact pops an i32 that is 0 or 1 and raises Inexact if it is 1.
func (t *wtr) inexact() {
	t.C.I32Const(4)
	t.C.Op(w.I32Shl)
	t.raise()
}

// fload loads the scalar of format k in Vn into a new local.
func (t *wtr) fload(k wfp, n uint32) uint32 {
	c := &t.C
	if t.half {
		return t.halfElem(n, 0)
	}
	c.LocalGet(lRegs)
	if k.Dbl {
		c.Mem(w.F64Load, 0, 3, vOff(n))
	} else {
		c.Mem(w.F32Load, 0, 2, vOff(n))
	}
	l := t.ftmp(k)
	c.LocalSet(l)
	return l
}

// fput writes local l of format k to Vd, with zeros above it.
func (t *wtr) fput(k wfp, d, l uint32) {
	c := &t.C
	if t.half {
		v := t.TmpI64()
		t.halfStore(l)
		c.LocalSet(v)
		t.putV(d, 0, func() { c.LocalGet(v) }, nil)
		return
	}
	t.putV(d, 0, func() {
		c.LocalGet(l)
		if k.Dbl {
			c.Op(w.I64ReinterpretF64)
		} else {
			c.Op(w.I32ReinterpretF32, w.I64ExtendI32U)
		}
	}, nil)
}

// fpScalar translates the scalar floating point that it takes, as scalarFP
// decodes it.
func (t *wtr) fpScalar(inst uint32) bool {
	switch {
	case inst>>29&1 != 0:
		return false
	case inst>>24&1 != 0:
		return t.fp3(inst)
	case inst>>21&1 == 0:
		return t.fpFixed(inst)
	}
	switch inst >> 10 & 3 {
	case 1:
		return t.fccmp(inst)
	case 2:
		return t.fp2(inst)
	case 3:
		return t.fcsel(inst)
	}
	switch {
	case inst>>10&63 == 0:
		return t.fpInt(inst)
	case inst>>10&31 == 16:
		return t.fp1(inst)
	case inst>>10&15 == 8:
		return t.fcmp(inst)
	case inst>>10&7 == 4:
		return t.fimm(inst)
	}
	return false
}

// fp2 translates FMUL, FDIV, FADD, FSUB, FMAX, FMIN, FMAXNM, FMINNM and
// FNMUL.
func (t *wtr) fp2(inst uint32) bool {
	c := &t.C
	k, ok := t.fkindH(inst)
	op := inst >> 12 & 15
	if !ok || inst>>31 != 0 || op > 8 {
		return false
	}
	t.fbegin()
	a, b := t.fload(k, a64.Rn(inst)), t.fload(k, a64.Rm(inst))
	r := t.ftmp(k)
	switch op {
	case 0, 8: // FMUL, FNMUL
		t.fmul(k, a, b, r)
		if op == 8 {
			c.LocalGet(r)
			c.Op(k.Op(w.F32Neg))
			c.LocalSet(r)
		}
	case 1:
		t.fdiv(k, a, b, r)
	case 2, 3: // FADD, FSUB
		if op == 3 {
			c.LocalGet(b)
			c.Op(k.Op(w.F32Neg))
			c.LocalSet(b)
		}
		t.fadd(k, a, b, r)
	default: // FMAX, FMIN, FMAXNM, FMINNM: of numbers, as WebAssembly's
		t.isNaN(k, a)
		t.isNaN(k, b)
		c.Op(w.I32Or)
		t.bail()
		c.LocalGet(a)
		c.LocalGet(b)
		c.Op(k.Op([2]byte{w.F32Max, w.F32Min}[op&1]))
		c.LocalSet(r)
	}
	t.fput(k, a64.Rd(inst), r)
	return true
}

// fp1 translates FABS, FNEG, FSQRT, FCVT between single and double, and
// FRINTN, FRINTP, FRINTM, FRINTZ, FRINTX and FRINTI. FMOV is fmov's.
func (t *wtr) fp1(inst uint32) bool {
	c := &t.C
	op := inst >> 15 & 63
	if inst>>31 == 0 && (op == 4 || op == 5 || op == 7) && (op == 7 || inst>>22&3 == 3) {
		return t.fcvtHalf(inst)
	}
	if op == 6 {
		return t.bfcvt(inst)
	}
	k, ok := t.fkindH(inst)
	if !ok || inst>>31 != 0 {
		return false
	}
	d, n := a64.Rd(inst), a64.Rn(inst)
	switch {
	case op == 1, op == 2: // FABS, FNEG: of the bits
		half := t.half
		t.fbegin()
		sign := int64(math.MinInt64)
		load := func() { t.vHalf(n, 0) }
		if half {
			sign = 0x8000
			load = func() { c.LocalGet(lRegs); c.Mem(w.I64Load16U, 0, 1, vOff(n)) }
		} else if !k.Dbl {
			sign = 1 << 31
			load = func() { c.LocalGet(lRegs); c.Mem(w.I64Load32U, 0, 2, vOff(n)) }
		}
		t.putV(d, 0, func() {
			load()
			if op == 1 {
				c.I64Const(^sign)
				c.Op(w.I64And)
			} else {
				c.I64Const(sign)
				c.Op(w.I64Xor)
			}
		}, nil)
	case op == 3:
		t.fbegin()
		a := t.fload(k, n)
		r := t.ftmp(k)
		t.fsqrt(k, a, r)
		t.fput(k, d, r)
	case op == 4 && k.Dbl && !t.half: // FCVT to single
		t.fbegin()
		a := t.fload(k, n)
		r := t.ftmp(wSingle)
		c.LocalGet(a)
		c.Op(w.F32DemoteF64)
		c.LocalSet(r)
		// A NaN, an infinity, what overflows and what may be tiny.
		t.notFinite(wSingle, r)
		t.absLess(k, a, 0x1p-126)
		c.LocalGet(a)
		c.F64Const(0)
		c.Op(w.F32Ne+w.F64CmpDelta, w.I32And, w.I32Or)
		t.bail()
		c.LocalGet(r)
		c.Op(w.F64PromoteF32)
		c.LocalGet(a)
		c.Op(w.F32Ne + w.F64CmpDelta)
		t.inexact()
		t.fput(wSingle, d, r)
	case op == 5 && !k.Dbl: // FCVT to double: exact
		t.fbegin()
		a := t.fload(k, n)
		t.isNaN(k, a)
		t.bail()
		r := t.ftmp(wDouble)
		c.LocalGet(a)
		c.Op(w.F64PromoteF32)
		c.LocalSet(r)
		t.fput(wDouble, d, r)
	case op >= 16 && op <= 19 && !t.half && t.isa&a64.IsaFRINTTS != 0: // FRINT32Z, FRINT32X, FRINT64Z, FRINT64X
		t.fbegin()
		mode := fmZ
		if op&1 != 0 {
			mode = fmN
		}
		t.fput(k, d, t.frintN(k, t.fload(k, n), mode, 32<<(op>>1&1)))
	case op >= 8 && op <= 15 && op != 13:
		t.fbegin()
		a := t.fload(k, n)
		t.isNaN(k, a)
		t.bail()
		r := t.ftmp(k)
		if op == 12 { // FRINTA, in double
			xd := a
			if !k.Dbl {
				xd = t.ftmp(wDouble)
				c.LocalGet(a)
				c.Op(w.F64PromoteF32)
				c.LocalSet(xd)
			}
			t.fround(xd, fmA)
			if !k.Dbl {
				c.Op(w.F32DemoteF64)
			}
			c.LocalSet(r)
			t.fput(k, d, r)
			return true
		}
		c.LocalGet(a)
		switch op {
		case 9:
			c.Op(k.Op(w.F32Ceil))
		case 10:
			c.Op(k.Op(w.F32Floor))
		case 11:
			c.Op(k.Op(w.F32Trunc))
		default: // FRINTN; FRINTX and FRINTI in FPCR's mode, to nearest
			c.Op(k.Op(w.F32Nearest))
		}
		c.LocalSet(r)
		if op == 14 {
			c.LocalGet(r)
			c.LocalGet(a)
			c.Op(k.Cmp(w.F32Ne))
			t.inexact()
		}
		t.fput(k, d, r)
	default:
		return false
	}
	return true
}

// fcompare pushes the NZCV of comparing a with b, which are numbers.
func (t *wtr) fcompare(k wfp, a, b uint32) {
	c := &t.C
	c.I32Const(-1 << 31) // less: N
	c.I32Const(6 << 28)  // equal: Z, C
	c.I32Const(2 << 28)  // greater: C
	c.LocalGet(a)
	c.LocalGet(b)
	c.Op(k.Cmp(w.F32Eq))
	c.Select()
	c.LocalGet(a)
	c.LocalGet(b)
	c.Op(k.Cmp(w.F32Lt))
	c.Select()
}

// fcmp translates FCMP and FCMPE, of a register or zero.
func (t *wtr) fcmp(inst uint32) bool {
	c := &t.C
	k, ok := t.fkindH(inst)
	if !ok || inst>>31 != 0 || inst>>14&3 != 0 || inst&7 != 0 {
		return false
	}
	t.fbegin()
	a := t.fload(k, a64.Rn(inst))
	var b uint32
	if inst&8 == 0 {
		b = t.fload(k, a64.Rm(inst))
	} else {
		b = t.ftmp(k)
		t.fconst(k, 0)
		c.LocalSet(b)
	}
	t.isNaN(k, a)
	t.isNaN(k, b)
	c.Op(w.I32Or)
	t.bail()
	t.fcompare(k, a, b)
	t.setFlags()
	return true
}

// fccmp translates FCCMP and FCCMPE.
func (t *wtr) fccmp(inst uint32) bool {
	c := &t.C
	k, ok := t.fkindH(inst)
	if !ok || inst>>31 != 0 {
		return false
	}
	t.fbegin()
	a, b := t.fload(k, a64.Rn(inst)), t.fload(k, a64.Rm(inst))
	t.cond(inst >> 12 & 15)
	c.If(w.I32)
	t.isNaN(k, a)
	t.isNaN(k, b)
	c.Op(w.I32Or)
	t.bail()
	t.fcompare(k, a, b)
	c.Else()
	c.I32Const(int32(inst & 15 << 28))
	c.End()
	t.setFlags()
	return true
}

// fcsel translates FCSEL.
func (t *wtr) fcsel(inst uint32) bool {
	c := &t.C
	k, ok := t.fkindH(inst)
	if !ok || inst>>31 != 0 {
		return false
	}
	half := t.half
	t.half = false
	load := func(n uint32) {
		c.LocalGet(lRegs)
		if half {
			c.Mem(w.I64Load16U, 0, 1, vOff(n))
		} else if k.Dbl {
			c.Mem(w.I64Load, 0, 3, vOff(n))
		} else {
			c.Mem(w.I64Load32U, 0, 2, vOff(n))
		}
	}
	t.putV(a64.Rd(inst), 0, func() {
		load(a64.Rn(inst))
		load(a64.Rm(inst))
		t.cond(inst >> 12 & 15)
		c.Select()
	}, nil)
	return true
}

// fimm translates FMOV of a constant.
func (t *wtr) fimm(inst uint32) bool {
	k, ok := t.fkindH(inst)
	if !ok || inst>>31 != 0 || inst>>5&31 != 0 {
		return false
	}
	f := a64.FpSingle
	switch {
	case t.half:
		f = a64.FpHalf
	case k.Dbl:
		f = a64.FpDouble
	}
	t.putVConst(a64.Rd(inst), 0, a64.ExpandFP(inst>>13&0xff, f))
	return true
}

// fpInt translates the conversions between floating point and integers:
// FCVTNS, FCVTPS, FCVTMS, FCVTZS and the unsigned ones, SCVTF and UCVTF.
func (t *wtr) fpInt(inst uint32) bool {
	c := &t.C
	sf, rmode, op := inst>>31, inst>>19&3, inst>>16&7
	k, ok := t.fkindH(inst)
	if !ok || op >= 6 || op >= 2 && rmode != 0 {
		return false
	}
	d, n := a64.Rd(inst), a64.Rn(inst)
	unsigned := op&1 != 0
	if op >= 4 { // FCVTAS, FCVTAU
		t.fbegin()
		t.ftoInt(k, t.fload(k, n), 32<<sf, unsigned, fmA)
		t.sx(d)
		return true
	}
	u := uint32(0)
	if unsigned {
		u = 1
	}
	bits := 32 << sf
	if op < 2 {
		t.fbegin()
		x := t.fload(k, n)
		if !k.Dbl {
			// A single is exactly a double.
			xd := t.ftmp(wDouble)
			c.LocalGet(x)
			c.Op(w.F64PromoteF32)
			c.LocalSet(xd)
			x = xd
		}
		r := t.ftmp(wDouble)
		c.LocalGet(x)
		c.Op([4]byte{w.F32Nearest, w.F32Ceil, w.F32Floor, w.F32Trunc}[rmode] + w.F64Delta)
		c.LocalSet(r)
		// Out of range, or a NaN.
		lo, hi := -math.Ldexp(1, bits-1), math.Ldexp(1, bits-1)
		if unsigned {
			lo, hi = 0, math.Ldexp(1, bits)
		}
		c.LocalGet(r)
		c.F64Const(lo)
		c.Op(w.F32Ge + w.F64CmpDelta)
		c.LocalGet(r)
		c.F64Const(hi)
		c.Op(w.F32Lt+w.F64CmpDelta, w.I32And, w.I32Eqz)
		t.bail()
		c.LocalGet(r)
		c.LocalGet(x)
		c.Op(w.F32Ne + w.F64CmpDelta)
		t.inexact()
		c.LocalGet(r)
		c.TruncSat(w.I64TruncSatF32S + 2 + u)
		if sf == 0 {
			c.Op(w.I32WrapI64, w.I64ExtendI32U)
		}
		t.sx(d)
		return true
	}
	// SCVTF, UCVTF.
	t.fbegin()
	x := func() {
		t.gx(n)
		if sf == 0 {
			c.Op(w.I32WrapI64)
		}
	}
	r := t.ftmp(k)
	convert := func(to wfp) {
		switch {
		case to.Dbl && sf == 0:
			c.Op(w.F64ConvertI32S + byte(u))
		case to.Dbl:
			c.Op(w.F64ConvertI64S + byte(u))
		case sf == 0:
			c.Op(w.F32ConvertI32S + byte(u))
		default:
			c.Op(w.F32ConvertI64S + byte(u))
		}
	}
	x()
	convert(k)
	c.LocalSet(r)
	switch {
	case k.Dbl && sf == 0: // exact
	case sf == 0:
		// A double has all of an int32.
		c.LocalGet(r)
		c.Op(w.F64PromoteF32)
		x()
		convert(wDouble)
		c.Op(w.F32Ne + w.F64CmpDelta)
		t.inexact()
	default:
		// Exact if converting back gives x, and r is not 2^63 (2^64),
		// to which the conversion back saturates.
		c.LocalGet(r)
		if k.Dbl {
			c.TruncSat(w.I64TruncSatF32S + 2 + u)
		} else {
			c.TruncSat(w.I64TruncSatF32S + u)
		}
		x()
		c.Op(w.I64Ne)
		c.LocalGet(r)
		t.fconst(k, math.Ldexp(1, 63+int(u)))
		c.Op(k.Cmp(w.F32Ge), w.I32Or)
		t.inexact()
	}
	t.fput(k, d, r)
	return true
}

// fpFixed translates SCVTF, UCVTF, FCVTZS and FCVTZU of fixed point: the
// integer conversions and a scaling by a power of two, which is exact but
// for what is tiny (fpFixed's rules).
func (t *wtr) fpFixed(inst uint32) bool {
	c := &t.C
	sf, scale, op := inst>>31, inst>>10&63, inst>>16&31
	k, ok := t.fkindH(inst)
	if !ok || sf == 0 && scale < 32 {
		return false
	}
	fbits := int(64 - scale)
	bits := 32 << sf
	d, n := a64.Rd(inst), a64.Rn(inst)
	switch op {
	case 2, 3: // SCVTF, UCVTF: the integer, then divided
		t.fbegin()
		r := t.ftmp(k)
		t.fromInt(k, func() {
			t.gx(n)
			if sf == 0 {
				c.Op(w.I32WrapI64)
			}
		}, bits, op == 3, r)
		c.LocalGet(r)
		t.fconst(k, math.Ldexp(1, -fbits))
		c.Op(k.Op(w.F32Mul))
		c.LocalTee(r)
		c.Op(k.Op(w.F32Abs))
		if k.Dbl {
			c.F64Const(0x1p-1000)
		} else {
			c.F32Const(0x1p-120)
		}
		c.Op(k.Cmp(w.F32Lt))
		c.LocalGet(r)
		t.fconst(k, 0)
		c.Op(k.Cmp(w.F32Ne), w.I32And)
		t.bail()
		t.fput(k, d, r)
	case 24, 25: // FCVTZS, FCVTZU: multiplied, then the integer
		t.fbegin()
		x := t.fload(k, n)
		xd := t.ftmp(wDouble)
		c.LocalGet(x)
		if !k.Dbl {
			c.Op(w.F64PromoteF32)
		}
		c.F64Const(math.Ldexp(1, fbits))
		c.Op(w.F32Mul + w.F64Delta)
		c.LocalSet(xd)
		// Exact unless it overflows, which the range check sees.
		t.ftoInt(wDouble, xd, bits, op == 25, fmZ)
		t.sx(d)
	default:
		return false
	}
	return true
}

// fpe is the emitter of floating point for the instruction.
func (t *wtr) fpe() *w.Emitter {
	return &w.Emitter{C: &t.C, Temp: t.fpTemp, Bail: t.bail, Inexact: t.inexact, Fused: t.feat.FusedMulAdd && !t.exactFMA, Sticky: t.sticky}
}

// sticky pushes an i32 of whether FPSR has Inexact (IXC) raised.
func (t *wtr) sticky() {
	c := &t.C
	c.LocalGet(lRegs)
	c.Mem(w.I32Load, 0, 2, a64.RegFPSR)
	c.I32Const(fpsrIXC)
	c.Op(w.I32And)
}

func (t *wtr) fpTemp(ty byte) uint32 {
	switch ty {
	case w.I32:
		return t.TmpI32()
	case w.I64:
		return t.TmpI64()
	case w.F64:
		return t.ftmp(wDouble)
	}
	return t.ftmp(wSingle)
}

func (t *wtr) fconst(k wfp, v float64)            { t.fpe().Const(k, v) }
func (t *wtr) absLess(k wfp, l uint32, v float64) { t.fpe().AbsLess(k, l, v) }
func (t *wtr) notFinite(k wfp, l uint32)          { t.fpe().NotFinite(k, l) }
func (t *wtr) isNaN(k wfp, l uint32)              { t.fpe().IsNaN(k, l) }
func (t *wtr) twoProduct(a, b, p, e uint32)       { t.fpe().TwoProduct(a, b, p, e) }
func (t *wtr) fadd(k wfp, a, b, r uint32)         { t.fpe().Add(k, a, b, r) }
func (t *wtr) fmul(k wfp, a, b, r uint32)         { t.fpe().Mul(k, a, b, r) }
func (t *wtr) fdiv(k wfp, a, b, r uint32)         { t.fpe().Div(k, a, b, r) }
func (t *wtr) fsqrt(k wfp, a, r uint32)           { t.fpe().Sqrt(k, a, r) }
func (t *wtr) twoSum(k wfp, a, b uint32) (s, e uint32) {
	return t.fpe().TwoSum(k, a, b)
}
func (t *wtr) roundOdd(s, e uint32) { t.fpe().RoundOdd(s, e) }
func (t *wtr) ffma(k wfp, c0, a, b, r uint32) {
	if t.half {
		t.ffmaHalf(c0, a, b, r)
		return
	}
	t.fpe().FMA(k, c0, a, b, r)
}
func (t *wtr) fround(x uint32, mode int) { t.fpe().Round(x, mode) }
func (t *wtr) ftoInt(k wfp, x uint32, bits int, unsigned bool, mode int) {
	t.fpe().ToInt(k, x, bits, unsigned, mode)
}
func (t *wtr) fromInt(k wfp, push func(), bits int, unsigned bool, r uint32) {
	t.fpe().FromInt(k, push, bits, unsigned, r)
}

// frintN is a new local of x, of format k, rounded to an integral number in
// mode, as FRINT32 and FRINT64 do: what is out of the range of an integer
// of bits bits, or a NaN, is the interpreter's.
func (t *wtr) frintN(k wfp, x uint32, mode, bits int) uint32 {
	c := &t.C
	xd := x
	if !k.Dbl {
		xd = t.ftmp(wDouble)
		c.LocalGet(x)
		c.Op(w.F64PromoteF32)
		c.LocalSet(xd)
	}
	rd := t.ftmp(wDouble)
	t.fround(xd, mode)
	c.LocalSet(rd)
	c.LocalGet(rd)
	c.F64Const(-math.Ldexp(1, bits-1))
	c.Op(w.F32Ge + w.F64CmpDelta)
	c.LocalGet(rd)
	c.F64Const(math.Ldexp(1, bits-1))
	c.Op(w.F32Lt+w.F64CmpDelta, w.I32And, w.I32Eqz)
	t.bail()
	c.LocalGet(rd)
	c.LocalGet(xd)
	c.Op(w.F32Ne + w.F64CmpDelta)
	t.inexact()
	if k.Dbl {
		return rd
	}
	r := t.ftmp(wSingle)
	c.LocalGet(rd)
	c.Op(w.F32DemoteF64)
	c.LocalSet(r)
	return r
}
