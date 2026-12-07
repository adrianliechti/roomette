package wasm

import (
	"math/bits"

	"github.com/adrianliechti/roomette/internal/a64"
	w "github.com/adrianliechti/roomette/internal/wasm"
)

// SVE, for the translator to WebAssembly, with vectors of 128 bits as the
// interpreter has them (exec_sve*.go). A Z register is a v128: the V
// register in kw_regs that it extends. A predicate is an i32 of 16 bits,
// one for each byte of a vector, as kw_regs has it: an element is active
// where the bit of its lowest byte is set. An instruction that a predicate
// governs selects with a mask of bytes made of it, all ones in the bytes
// of the active elements.
//
// The translator knows the predicates that PTRUE, PFALSE and the logical
// instructions of known ones set in a block, so that a predicate of all
// elements, the usual one, costs nothing; and it keeps the masks that it
// makes of the others in locals until the predicate changes. What it does
// not take is the interpreter's: gathers and scatters, the loads and
// stores of structures, half precision, and the rarer instructions.

// nMasks is the most masks of predicates that a block keeps.
const nMasks = 6

// sveState is what the translator knows of the predicates in a block.
type sveState struct {
	known uint16     // the predicates whose values the block knows
	pv    [16]uint16 // and those values
	// The predicate (0xff for none) and the size of the elements of each
	// mask in pmloc, of which nm are in use.
	mp, meb [nMasks]uint8
	nm      int
}

// A zForm is an encoding of SVE, as the interpreter's sveForms: run
// translates it, or nil leaves it to the interpreter.
type zForm struct {
	mask, value uint32
	run         func(*wtr, uint32) bool
}

// zForms are the interpreter's sveForms, in the same order, so that the
// first that matches a word is the interpreter's too.
var zForms = [16][]zForm{
	0: {
		{0xff20e000, 0x04000000, (*wtr).zBinary},
		{0xff20e000, 0x04002000, (*wtr).zReduce},
		{0xff20e000, 0x04008000, (*wtr).zShift},
		{0xff20e000, 0x0400a000, (*wtr).zUnary},
		{0xff204000, 0x04004000, (*wtr).zMulAdd},
		{0xff20e000, 0x04200000, (*wtr).zAddSub},
		{0xff20fc00, 0x04203000, (*wtr).zLogical},
		{0xff20f000, 0x04204000, (*wtr).zIndex},
		{0xffa0f800, 0x04205000, (*wtr).zAddVL},
		{0xfffff800, 0x04bf5000, (*wtr).zReadVL},
		{0xff20e000, 0x04208000, (*wtr).zShiftUnpredicated},
		{0xff20f000, 0x0420a000, nil}, // ADR
		{0xff20fc00, 0x0420b000, nil}, // FTSSEL
		{0xff3ffc00, 0x0420b800, nil}, // FEXPA
		{0xfffffc00, 0x0420bc00, (*wtr).zMovprfx},
		{0xff20c000, 0x0420c000, (*wtr).zCount},
	},
	1: {
		{0xff3c0000, 0x05000000, (*wtr).zBitwiseImm},
		{0xff300000, 0x05100000, (*wtr).zCopyImm},
		{0xffe0e000, 0x05200000, (*wtr).zExtract},
		{0xff20e000, 0x05202000, (*wtr).zPermute},
		{0xff20e000, 0x05204000, (*wtr).pPermute},
		{0xff20e000, 0x05206000, (*wtr).zInterleave},
		{0xff20c000, 0x05208000, (*wtr).zPermutePredicated},
		{0xff20c000, 0x0520c000, (*wtr).zSelect},
	},
	2: {
		{0xff000000, 0x24000000, (*wtr).zCompare},
	},
	3: {
		{0xff204000, 0x25000000, (*wtr).zCompare},
		{0xff30c000, 0x25004000, (*wtr).pLogical},
		{0xff30c000, 0x2500c000, (*wtr).pBreakPropagate},
		{0xff30c000, 0x25104000, (*wtr).pBreak},
		{0xff30c000, 0x2510c000, (*wtr).pMisc},
		{0xff20e000, 0x25200000, (*wtr).pWhile},
		{0xffa0fc0f, 0x25a02000, (*wtr).zCompareTerminate},
		{0xff20c000, 0x25208000, (*wtr).pCount},
		{0xff20c000, 0x2520c000, (*wtr).zWideImm},
	},
	4: {
		{0xffa0f800, 0x44800000, nil}, // SDOT, UDOT
		{0xffa0f800, 0x44a00000, nil},
	},
	6: {
		{0xff208000, 0x64000000, nil}, // FCMLA
		{0xff3ee000, 0x64008000, nil}, // FCADD
		{0xff20f800, 0x64200000, (*wtr).zFPMulAddIndexed},
		{0xff20f000, 0x64201000, nil}, // FCMLA
		{0xff20fc00, 0x64202000, (*wtr).zFPMulIndexed},
		{0xffffe000, 0x648aa000, nil}, // BFCVTNT and BF16's
		{0xffe0f800, 0x64608000, nil},
		{0xffe0f800, 0x64604000, nil},
		{0xffe0f800, 0x64e08000, nil},
		{0xffe0f000, 0x64e04000, nil},
		{0xffe0fc00, 0x6460e400, nil},
	},
	7: {
		{0xff20e000, 0x65000000, (*wtr).zFPUnpredicated},
		{0xff38e000, 0x65002000, (*wtr).zFPReduce},
		{0xff3efc00, 0x650e3000, nil}, // FRECPE, FRSQRTE
		{0xff3ce000, 0x65102000, (*wtr).zFPCompareZero},
		{0xff3fe000, 0x65182000, (*wtr).zFPAddOrdered},
		{0xff204000, 0x65004000, (*wtr).zFPCompare},
		{0xff30e000, 0x65008000, (*wtr).zFPBinary},
		{0xff38fc00, 0x65108000, nil}, // FTMAD
		{0xff38e3c0, 0x65188000, (*wtr).zFPBinaryImm},
		{0xff20e000, 0x6500a000, (*wtr).zFPUnary},
		{0xff200000, 0x65200000, (*wtr).zFPMulAdd},
	},
	8:  {{0, 0, (*wtr).zGather32}},
	9:  {{0, 0, (*wtr).zGather32}},
	10: {{0, 0, (*wtr).zLoad}},
	11: {{0, 0, (*wtr).zLoad}},
	12: {{0, 0, nil}}, // 64-bit gathers
	13: {{0, 0, nil}},
	14: {{0, 0, (*wtr).zStore}},
	15: {{0, 0, (*wtr).zStore}},
}

// sve translates an instruction of SVE.
func (t *wtr) sve(inst uint32) bool {
	for _, f := range zForms[inst>>28&14|inst>>24&1] {
		if inst&f.mask == f.value {
			if f.run == nil {
				return false
			}
			t.ResetTmp()
			return f.run(t, inst)
		}
	}
	return false
}

// Sizes, elements and predicates.

// zEsize is the size of elements, in bits, that bits 23:22 give.
func zEsize(inst uint32) uint32 { return 8 << (inst >> 22 & 3) }

// zLanes is the number of elements of eb bits in a vector.
func zLanes(eb uint32) int { return int(128 / eb) }

// zSz is the index of the size eb in the tables of w.VAdd and its kin.
func zSz(eb uint32) uint32 { return uint32(bits.TrailingZeros32(eb)) - 3 }

// zPred is the bits of a predicate of all elements of eb bits: those of
// their lowest bytes.
func zPred(eb uint32) uint32 { return uint32(a64.Replicate(1, eb/8, 16)) }

// zFill is the bits of the bytes of an element of eb bits, from its first.
func zFill(eb uint32) uint32 { return 1<<(eb/8) - 1 }

// zOnes is the bits of an element of eb bits.
func zOnes(eb uint32) uint64 { return a64.Ones(eb) }

// zMaskOf is the mask of bytes of the elements of eb bits that the value v
// of a predicate has active.
func zMaskOf(v, eb uint32) (m [16]byte) {
	for k := range m {
		if v>>(k&^int(eb/8-1))&1 != 0 {
			m[k] = 0xff
		}
	}
	return m
}

// pOff is where predicate n is in struct kw_regs.
func pOff(n uint32) uint32 { return a64.RegP + 2*n }

// pKnown is the value of Pn, if the block knows it.
func (t *wtr) pKnown(n uint32) (uint32, bool) {
	return uint32(t.sv.pv[n]), t.sv.known>>n&1 != 0
}

// pAll says that the block knows that every element of eb bits is active
// in Pg, and pNone that none is.
func (t *wtr) pAll(g, eb uint32) bool {
	v, ok := t.pKnown(g)
	return ok && v&zPred(eb) == zPred(eb)
}

func (t *wtr) pNone(g, eb uint32) bool {
	v, ok := t.pKnown(g)
	return ok && v&zPred(eb) == 0
}

// pget pushes Pn as an i32.
func (t *wtr) pget(n uint32) {
	if v, ok := t.pKnown(n); ok {
		t.C.I32Const(int32(v))
		return
	}
	t.C.LocalGet(lRegs)
	t.C.Mem(w.I32Load16U, 0, 1, pOff(n))
}

// pact pushes the active elements of eb bits of Pg: the bits of their
// lowest bytes.
func (t *wtr) pact(g, eb uint32) {
	if v, ok := t.pKnown(g); ok {
		t.C.I32Const(int32(v & zPred(eb)))
		return
	}
	t.pget(g)
	if eb != 8 {
		t.C.I32Const(int32(zPred(eb)))
		t.C.Op(w.I32And)
	}
}

// plocal is a new local of the active elements of eb bits of Pg.
func (t *wtr) plocal(g, eb uint32) uint32 {
	l := t.TmpI32()
	t.pact(g, eb)
	t.C.LocalSet(l)
	return l
}

// pput pops an i32 into Pd, which the block then does not know.
func (t *wtr) pput(d uint32) {
	c := &t.C
	l := t.TmpI32()
	c.LocalSet(l)
	c.LocalGet(lRegs)
	c.LocalGet(l)
	c.Mem(w.I32Store16, 0, 1, pOff(d))
	t.pforget(d)
}

// pputConst writes v to Pd, which the block then knows.
func (t *wtr) pputConst(d, v uint32) {
	c := &t.C
	c.LocalGet(lRegs)
	c.I32Const(int32(v & 0xffff))
	c.Mem(w.I32Store16, 0, 1, pOff(d))
	t.pforget(d)
	t.sv.known |= 1 << d
	t.sv.pv[d] = uint16(v)
}

// pforget forgets what the block knows of Pd, and its masks.
func (t *wtr) pforget(d uint32) {
	t.sv.known &^= 1 << d
	for j := range t.sv.nm {
		if uint32(t.sv.mp[j]) == d {
			t.sv.mp[j] = 0xff
		}
	}
}

// byteBits are the bits that the bytes of a mask test, of the low and the
// high byte of the predicate.
var byteBits = [16]byte{1, 2, 4, 8, 16, 32, 64, 128, 1, 2, 4, 8, 16, 32, 64, 128}

// pmask pushes the mask of bytes of the active elements of eb bits of Pg.
func (t *wtr) pmask(g, eb uint32) {
	c := &t.C
	if v, ok := t.pKnown(g); ok {
		c.V128Const(zMaskOf(v, eb))
		return
	}
	free := -1
	for j := range t.sv.nm {
		switch {
		case uint32(t.sv.mp[j]) == g && uint32(t.sv.meb[j]) == eb:
			c.LocalGet(t.pmloc[j])
			return
		case t.sv.mp[j] == 0xff && free < 0:
			free = j
		}
	}
	if free < 0 && t.sv.nm < nMasks {
		free = t.sv.nm
	}
	if c.Depth() != t.depth0 {
		// Code that may not run, which later instructions cannot count on.
		free = -1
	}
	t.pact(g, eb)
	if eb != 8 {
		c.I32Const(int32(zFill(eb)))
		c.Op(w.I32Mul)
	}
	c.SIMD(w.I16x8Splat)
	v := t.TmpV128()
	c.LocalTee(v)
	c.LocalGet(v)
	c.Shuffle([16]byte{0, 0, 0, 0, 0, 0, 0, 0, 1, 1, 1, 1, 1, 1, 1, 1})
	c.V128Const(byteBits)
	c.SIMD(w.V128And)
	c.V128Const(byteBits)
	c.SIMD(w.I8x16Eq)
	if free >= 0 {
		if free == len(t.pmloc) {
			t.pmloc = append(t.pmloc, t.Local(w.V128))
		}
		if free == t.sv.nm {
			t.sv.nm++
		}
		t.sv.mp[free], t.sv.meb[free] = uint8(g), uint8(eb)
		c.LocalTee(t.pmloc[free])
	}
}

// pmaskLocal is a local of the mask of bytes of the active elements of eb
// bits of Pg.
func (t *wtr) pmaskLocal(g, eb uint32) uint32 {
	t.pmask(g, eb)
	l := t.TmpV128()
	t.C.LocalSet(l)
	return l
}

// ptest sets NZCV to PredTest of the result in the i32 local r, under the
// active elements in local m (the governing predicate, of the bits of the
// elements' lowest bytes).
func (t *wtr) ptest(m, r uint32) {
	c := &t.C
	// N: the first active element is set.
	c.LocalGet(r)
	c.LocalGet(m)
	c.I32Const(0)
	c.LocalGet(m)
	c.Op(w.I32Sub, w.I32And, w.I32And)
	c.I32Const(0)
	c.Op(w.I32Ne)
	c.I32Const(31)
	c.Op(w.I32Shl)
	// Z: none is.
	c.LocalGet(r)
	c.LocalGet(m)
	c.Op(w.I32And, w.I32Eqz)
	c.I32Const(30)
	c.Op(w.I32Shl, w.I32Or)
	// C: the last is not, or there is none (a shift by 32 is by 0).
	c.LocalGet(r)
	c.I32Const(-1 << 31)
	c.LocalGet(m)
	c.Op(w.I32Clz, w.I32ShrU, w.I32And, w.I32Eqz)
	c.I32Const(29)
	c.Op(w.I32Shl, w.I32Or)
	t.setFlags()
}

// active pushes an i32 of whether element e of eb bits is active in the
// predicate of local pl (of its elements' lowest bits).
func (t *wtr) active(pl uint32, e int, eb uint32) {
	t.C.LocalGet(pl)
	t.C.I32Const(int32(1) << (e * int(eb) / 8))
	t.C.Op(w.I32And)
}

// zput pops a vector into Zd.
func (t *wtr) zput(d uint32) { t.vput(d, 1) }

// zmerge writes the vector that val pushes to the active elements of eb
// bits of Pg in Zd, the others of which stay.
func (t *wtr) zmerge(d, g, eb uint32, val func()) {
	c := &t.C
	switch {
	case t.pNone(g, eb):
	case t.pAll(g, eb):
		val()
		t.zput(d)
	default:
		m := t.pmaskLocal(g, eb)
		val()
		t.vget(d)
		c.LocalGet(m)
		c.SIMD(w.V128Bitselect)
		t.zput(d)
	}
}

// zsplat pushes a vector of the element of eb bits on the stack, an i64.
func (t *wtr) zsplat(eb uint32) {
	c := &t.C
	switch eb {
	case 64:
		c.SIMD(w.I64x2Splat)
		return
	case 32:
		c.Op(w.I32WrapI64)
		c.SIMD(w.I32x4Splat)
	case 16:
		c.Op(w.I32WrapI64)
		c.SIMD(w.I16x8Splat)
	default:
		c.Op(w.I32WrapI64)
		c.SIMD(w.I8x16Splat)
	}
}

// zconst pushes a vector of the element x of eb bits.
func (t *wtr) zconst(x uint64, eb uint32) { t.C.V128Const(splatBytes(x&zOnes(eb), eb)) }

// zlanes pushes a vector whose element e of eb bits f pushes, an i64.
func (t *wtr) zlanes(eb uint32, f func(e int)) { t.lanes(eb, 0, zLanes(eb), t.zeros, f) }

// zelem pushes element e of eb bits of Zn, an i64, sign-extended if
// signed.
func (t *wtr) zelem(n uint32, e int, eb uint32, signed bool) { t.elem(n, e, eb, signed) }

// zelemLocal is a new local of zelem.
func (t *wtr) zelemLocal(n uint32, e int, eb uint32, signed bool) uint32 {
	l := t.TmpI64()
	t.zelem(n, e, eb, signed)
	t.C.LocalSet(l)
	return l
}

// zscalar writes x, an i64 that push pushes, to Zd as SVE's scalars are
// written: its low eb bits in the first element, and zeros.
func (t *wtr) zscalar(d, eb uint32, push func()) {
	c := &t.C
	t.putV(d, 0, func() {
		push()
		if eb < 64 {
			c.I64Const(int64(zOnes(eb)))
			c.Op(w.I64And)
		}
	}, nil)
}

// Integer arithmetic.

// vmul pushes the product of the two vectors of elements of eb bits on the
// stack.
func (t *wtr) vmul(eb uint32) {
	c := &t.C
	if eb != 8 {
		c.SIMD(w.VMul[zSz(eb)])
		return
	}
	a, b := t.TmpV128(), t.TmpV128()
	c.LocalSet(b)
	c.LocalSet(a)
	for _, op := range []uint32{w.VExtMul[1] + 2, w.VExtMul[1] + 3} {
		c.LocalGet(a)
		c.LocalGet(b)
		c.SIMD(op)
	}
	var lanes [16]byte
	for k := range lanes {
		lanes[k] = byte(2 * k)
	}
	c.Shuffle(lanes)
}

// vmulh pushes the high halves of the products of the elements of eb bits
// of Za and Zb, signed or not.
func (t *wtr) vmulh(eb uint32, signed bool, a, b uint32) {
	c := &t.C
	if eb == 64 {
		t.zlanes(eb, func(e int) {
			x, y := t.zelemLocal(a, e, eb, false), t.zelemLocal(b, e, eb, false)
			t.mulh64(x, y, t.TmpI64(), t.TmpI64(), signed)
		})
		return
	}
	op := w.VExtMul[zSz(eb)+1]
	if !signed {
		op += 2
	}
	t.vget(a)
	t.vget(b)
	c.SIMD(op)
	t.vget(a)
	t.vget(b)
	c.SIMD(op + 1)
	// The high halves of the products, of twice eb bits.
	var lanes [16]byte
	size := int(eb / 8)
	for k := range lanes {
		e, j := k/size, k%size
		lanes[k] = byte(2*size*e + size + j)
	}
	c.Shuffle(lanes)
}

// vminmax pushes SMAX, UMAX, SMIN or UMIN (op 8 to 11) of the elements of
// eb bits of Za and Zb.
func (t *wtr) vminmax(op, eb, a, b uint32) {
	c := &t.C
	sz, unsigned, max := zSz(eb), op&1 != 0, op&2 == 0
	if eb < 64 {
		t.vget(a)
		t.vget(b)
		switch {
		case max && unsigned:
			c.SIMD(w.VMaxU[sz])
		case max:
			c.SIMD(w.VMaxS[sz])
		case unsigned:
			c.SIMD(w.VMinU[sz])
		default:
			c.SIMD(w.VMinS[sz])
		}
		return
	}
	gt := t.TmpV128()
	t.vget(a)
	t.vget(b)
	t.vcmp(3, unsigned, true)
	c.LocalSet(gt)
	if max {
		t.vget(a)
		t.vget(b)
	} else {
		t.vget(b)
		t.vget(a)
	}
	c.LocalGet(gt)
	c.SIMD(w.V128Bitselect)
}

// zdiv pushes SDIV or UDIV of the elements of eb bits of Za and Zb, which
// is zero where Zb's is.
func (t *wtr) zdiv(eb uint32, signed bool, a, b uint32) {
	c := &t.C
	t.zlanes(eb, func(e int) {
		x, y := t.zelemLocal(a, e, eb, signed), t.zelemLocal(b, e, eb, signed)
		c.LocalGet(y)
		c.Op(w.I64Eqz)
		c.If(w.I64)
		c.I64Const(0)
		c.Else()
		if signed && eb == 64 {
			// INT64_MIN / -1, which traps: -x is what it wraps to.
			c.LocalGet(y)
			c.I64Const(-1)
			c.Op(w.I64Eq)
			c.If(w.I64)
			c.I64Const(0)
			c.LocalGet(x)
			c.Op(w.I64Sub)
			c.Else()
			c.LocalGet(x)
			c.LocalGet(y)
			c.Op(w.I64DivS)
			c.End()
		} else {
			c.LocalGet(x)
			c.LocalGet(y)
			if signed {
				c.Op(w.I64DivS)
			} else {
				c.Op(w.I64DivU)
			}
		}
		c.End()
	})
}

// zop2 pushes the operation of zBinary's opcode op of the elements of eb
// bits of Za and Zb; it reports false if it has none.
func (t *wtr) zop2(op, eb, a, b uint32) bool {
	c := &t.C
	sz := zSz(eb)
	ab := func(o uint32) {
		t.vget(a)
		t.vget(b)
		c.SIMD(o)
	}
	switch op {
	case 0x00:
		ab(w.VAdd[sz])
	case 0x01:
		ab(w.VSub[sz])
	case 0x03:
		t.vget(b)
		t.vget(a)
		c.SIMD(w.VSub[sz])
	case 0x08, 0x09, 0x0a, 0x0b:
		t.vminmax(op, eb, a, b)
	case 0x0c, 0x0d: // SABD, UABD: the larger less the smaller
		t.vminmax(0x08|op&1, eb, a, b)
		t.vminmax(0x0a|op&1, eb, a, b)
		c.SIMD(w.VSub[sz])
	case 0x10:
		t.vget(a)
		t.vget(b)
		t.vmul(eb)
	case 0x12, 0x13:
		t.vmulh(eb, op == 0x12, a, b)
	case 0x14, 0x15:
		t.zdiv(eb, op == 0x14, a, b)
	case 0x16, 0x17:
		t.zdiv(eb, op == 0x16, b, a)
	case 0x18:
		ab(w.V128Or)
	case 0x19:
		ab(w.V128Xor)
	case 0x1a:
		ab(w.V128And)
	case 0x1b:
		ab(w.V128AndNot)
	default:
		return false
	}
	return true
}

// zBinary translates the integer operations of two vectors, predicated
// (zBinary's rules).
func (t *wtr) zBinary(inst uint32) bool {
	esz, opc := inst>>22&3, inst>>16&31
	switch opc {
	case 0x00, 0x01, 0x03, 0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x10, 0x12, 0x13, 0x18, 0x19, 0x1a, 0x1b:
	case 0x14, 0x15, 0x16, 0x17:
		if esz < 2 {
			return false
		}
	default:
		return false
	}
	eb, d := zEsize(inst), a64.Rd(inst)
	t.zmerge(d, inst>>10&7, eb, func() { t.zop2(opc, eb, d, a64.Rn(inst)) })
	return true
}

// zReduce translates the integer reductions and MOVPRFX of a predicate.
func (t *wtr) zReduce(inst uint32) bool {
	c := &t.C
	esz, opc := inst>>22&3, inst>>16&31
	eb, g, n, d := zEsize(inst), inst>>10&7, a64.Rn(inst), a64.Rd(inst)
	if opc == 0x10 || opc == 0x11 { // MOVPRFX, zeroing or merging
		switch {
		case opc == 0x11:
			t.zmerge(d, g, eb, func() { t.vget(n) })
		case t.pAll(g, eb):
			t.vget(n)
			t.zput(d)
		default:
			t.vget(n)
			t.pmask(g, eb)
			c.SIMD(w.V128And)
			t.zput(d)
		}
		return true
	}
	// The inactive elements count as the identity of the operation.
	var id int64
	size, signed := eb, false
	switch opc {
	case 0x00, 0x01: // SADDV, UADDV
		if opc == 0 && esz == 3 {
			return false
		}
		size, signed = 64, opc == 0
	case 0x08: // SMAXV
		id, signed = -1<<(eb-1), true
	case 0x09: // UMAXV
	case 0x0a: // SMINV
		id, signed = 1<<(eb-1)-1, true
	case 0x0b: // UMINV
		id = int64(zOnes(eb))
	case 0x18, 0x19: // ORV, EORV
	case 0x1a: // ANDV
		id = int64(zOnes(eb))
	default:
		return false
	}
	pl := t.plocal(g, eb)
	acc, x := t.TmpI64(), t.TmpI64()
	c.I64Const(id)
	c.LocalSet(acc)
	for e := range zLanes(eb) {
		t.zelem(n, e, eb, signed)
		c.I64Const(id)
		t.active(pl, e, eb)
		c.Select()
		c.LocalSet(x)
		switch opc {
		case 0x00, 0x01:
			t.reduceOp(acc, x, w.I64Add)
		case 0x18:
			t.reduceOp(acc, x, w.I64Or)
		case 0x19:
			t.reduceOp(acc, x, w.I64Xor)
		case 0x1a:
			t.reduceOp(acc, x, w.I64And)
		default: // the larger or the smaller, as the interpreter's iMax and iMin
			c.LocalGet(x)
			c.LocalGet(acc)
			c.LocalGet(x)
			c.LocalGet(acc)
			c.Op([4]byte{w.I64GtS, w.I64GtU, w.I64LtS, w.I64LtU}[opc-0x08])
			c.Select()
		}
		c.LocalSet(acc)
	}
	t.zscalar(d, size, func() { c.LocalGet(acc) })
	return true
}

// reduceOp pushes op of the i64 locals acc and x.
func (t *wtr) reduceOp(acc, x uint32, op byte) {
	t.C.LocalGet(acc)
	t.C.LocalGet(x)
	t.C.Op(op)
}

// Kinds of shift, as the interpreter's.
const (
	shASR = iota
	shLSR
	shLSL
	shASRD
)

var shiftKinds = [4]int{shASR, shLSR, -1, shLSL}

// shiftImm decodes tsz:imm3 of a shift by an immediate, as the
// interpreter's.
func shiftImm(tsz, imm3 uint32, left bool) (eb, n uint32, ok bool) {
	if tsz == 0 {
		return 0, 0, false
	}
	eb = 8 << (bits.Len32(tsz) - 1)
	n = tsz<<3 | imm3
	if left {
		return eb, n - eb, true
	}
	return eb, 2*eb - n, true
}

// zshiftImm pushes the elements of eb bits of Zn shifted by n, of which
// a right shift may be eb.
func (t *wtr) zshiftImm(kind int, eb, n, src uint32) {
	c := &t.C
	sz := zSz(eb)
	switch kind {
	case shASR:
		t.vget(src)
		c.I32Const(int32(min(n, eb-1)))
		c.SIMD(w.VShrS[sz])
	case shLSR, shLSL:
		if n >= eb {
			t.zeros()
			return
		}
		t.vget(src)
		c.I32Const(int32(n))
		if kind == shLSR {
			c.SIMD(w.VShrU[sz])
		} else {
			c.SIMD(w.VShl[sz])
		}
	default: // ASRD, which rounds towards zero
		t.zlanes(eb, func(e int) {
			if n >= eb {
				c.I64Const(0)
				return
			}
			x := t.zelemLocal(src, e, eb, true)
			c.LocalGet(x)
			c.LocalGet(x)
			c.I64Const(63)
			c.Op(w.I64ShrS)
			c.I64Const(1<<n - 1)
			c.Op(w.I64And, w.I64Add)
			c.I64Const(int64(n))
			c.Op(w.I64ShrS)
		})
	}
}

// zshiftBy pushes the element x (an i64, sign-extended for ASR) of eb
// bits shifted by the unsigned amount in local n, which may exceed eb.
func (t *wtr) zshiftBy(kind int, x, n, eb uint32) {
	c := &t.C
	if kind == shASR {
		c.LocalGet(x)
		c.LocalGet(n)
		c.I64Const(int64(eb - 1))
		c.LocalGet(n)
		c.I64Const(int64(eb - 1))
		c.Op(w.I64LtU)
		c.Select()
		c.Op(w.I64ShrS)
		return
	}
	c.LocalGet(x)
	c.LocalGet(n)
	if kind == shLSR {
		c.Op(w.I64ShrU)
	} else {
		c.Op(w.I64Shl)
	}
	c.I64Const(0)
	c.LocalGet(n)
	c.I64Const(int64(eb))
	c.Op(w.I64LtU)
	c.Select()
}

// zShift translates the shifts by an immediate, by a vector and by the
// doublewords of one, predicated.
func (t *wtr) zShift(inst uint32) bool {
	opc, form := inst>>16&7, inst>>19&3
	kind, eb := shiftKinds[opc&3], zEsize(inst)
	var n uint32
	switch {
	case form == 0 && opc == 4:
		kind = shASRD
		fallthrough
	case form == 0 && kind >= 0 && opc < 4:
		var ok bool
		if eb, n, ok = shiftImm(inst>>22&3<<2|inst>>8&3, inst>>5&7, kind == shLSL); !ok {
			return false
		}
	case form == 2 && kind >= 0, form == 3 && kind >= 0 && opc < 4 && eb < 64:
	default:
		return false
	}
	m, d := a64.Rn(inst), a64.Rd(inst)
	t.zmerge(d, inst>>10&7, eb, func() {
		if form == 0 {
			t.zshiftImm(kind, eb, n, d)
			return
		}
		t.zlanes(eb, func(e int) {
			src, by := d, m
			if form == 2 && opc&4 != 0 { // ASRR, LSRR, LSLR
				src, by = m, d
			}
			x := t.zelemLocal(src, e, eb, kind == shASR)
			var amount uint32
			if form == 3 {
				amount = t.zelemLocal(by, e*int(eb)/64, 64, false)
			} else {
				amount = t.zelemLocal(by, e, eb, false)
			}
			t.zshiftBy(kind, x, amount, eb)
		})
	})
	return true
}

// zShiftUnpredicated translates the shifts of a vector by an immediate and
// by the doublewords of a vector.
func (t *wtr) zShiftUnpredicated(inst uint32) bool {
	kind, eb, imm := shiftKinds[inst>>10&3], zEsize(inst), inst>>12&1 != 0
	var n uint32
	switch {
	case kind < 0:
		return false
	case imm:
		var ok bool
		if eb, n, ok = shiftImm(inst>>22&3<<2|inst>>19&3, inst>>16&7, kind == shLSL); !ok {
			return false
		}
	case eb == 64:
		return false
	}
	src, m := a64.Rn(inst), a64.Rm(inst)
	if imm {
		t.zshiftImm(kind, eb, n, src)
	} else {
		t.zlanes(eb, func(e int) {
			x := t.zelemLocal(src, e, eb, kind == shASR)
			t.zshiftBy(kind, x, t.zelemLocal(m, e*int(eb)/64, 64, false), eb)
		})
	}
	t.zput(a64.Rd(inst))
	return true
}

// zUnary translates the integer operations of one vector, predicated, and
// FABS and FNEG.
func (t *wtr) zUnary(inst uint32) bool {
	c := &t.C
	esz, opc := inst>>22&3, inst>>16&31
	eb, n := zEsize(inst), a64.Rn(inst)
	sz := zSz(eb)
	var val func()
	switch opc {
	case 0x10, 0x11, 0x12, 0x13, 0x14, 0x15: // SXTB, UXTB, SXTH, UXTH, SXTW, UXTW
		from := uint32(8) << (opc >> 1 & 3)
		if from >= eb {
			return false
		}
		val = func() {
			t.vget(n)
			if opc&1 != 0 {
				t.zconst(zOnes(from), eb)
				c.SIMD(w.V128And)
				return
			}
			c.I32Const(int32(eb - from))
			c.SIMD(w.VShl[sz])
			c.I32Const(int32(eb - from))
			c.SIMD(w.VShrS[sz])
		}
	case 0x16, 0x17: // ABS, NEG
		val = func() {
			t.vget(n)
			if opc == 0x16 {
				c.SIMD(w.VAbs[sz])
			} else {
				c.SIMD(w.VNeg[sz])
			}
		}
	case 0x18, 0x19: // CLS, CLZ
		val = func() {
			t.zlanes(eb, func(e int) {
				x := t.zelemLocal(n, e, eb, false)
				if opc == 0x19 {
					c.LocalGet(x)
					c.Op(w.I64Clz)
					c.I64Const(int64(64 - eb))
					c.Op(w.I64Sub)
					return
				}
				// eb-1 less the length of (x ^ x>>1) of eb-1 bits.
				c.LocalGet(x)
				c.LocalGet(x)
				c.I64Const(1)
				c.Op(w.I64ShrU, w.I64Xor)
				c.I64Const(int64(zOnes(eb - 1)))
				c.Op(w.I64And, w.I64Clz)
				c.I64Const(int64(eb) - 65)
				c.Op(w.I64Add)
			})
		}
	case 0x1a: // CNT
		val = func() {
			if eb == 8 {
				t.vget(n)
				c.SIMD(w.I8x16Popcnt)
				return
			}
			t.zlanes(eb, func(e int) {
				t.zelem(n, e, eb, false)
				c.Op(w.I64Popc)
			})
		}
	case 0x1b: // CNOT
		val = func() {
			t.vget(n)
			t.zeros()
			c.SIMD(w.VEq[sz])
			t.zconst(1, eb)
			c.SIMD(w.V128And)
		}
	case 0x1c, 0x1d: // FABS, FNEG, which are bits but for FPCR.AH
		if esz == 0 {
			return false
		}
		t.fbegin()
		val = func() {
			t.vget(n)
			t.zconst(1<<(eb-1), eb)
			if opc == 0x1c {
				c.SIMD(w.V128AndNot)
			} else {
				c.SIMD(w.V128Xor)
			}
		}
	case 0x1e: // NOT
		val = func() {
			t.vget(n)
			c.SIMD(w.V128Not)
		}
	default:
		return false
	}
	t.zmerge(a64.Rd(inst), inst>>10&7, eb, val)
	return true
}

// zMulAdd translates MLA, MLS, MAD and MSB.
func (t *wtr) zMulAdd(inst uint32) bool {
	c := &t.C
	sub, mad := inst>>13&1 != 0, inst>>15&1 != 0
	eb, o, m, d := zEsize(inst), a64.Rn(inst), a64.Rm(inst), a64.Rd(inst)
	acc, x := d, o
	if mad {
		acc, x = o, d
	}
	t.zmerge(d, inst>>10&7, eb, func() {
		t.vget(acc)
		t.vget(x)
		t.vget(m)
		t.vmul(eb)
		if sub {
			c.SIMD(w.VSub[zSz(eb)])
		} else {
			c.SIMD(w.VAdd[zSz(eb)])
		}
	})
	return true
}

// Saturating additions and subtractions of WebAssembly, of bytes and of
// halfwords: SQADD, UQADD, SQSUB and UQSUB.
var vSat = [2][4]uint32{{0x6f, 0x70, 0x72, 0x73}, {0x8f, 0x90, 0x92, 0x93}}

// zAddSub translates ADD, SUB, and the saturating ones of bytes and
// halfwords, of two vectors.
func (t *wtr) zAddSub(inst uint32) bool {
	c := &t.C
	opc, eb := inst>>10&7, zEsize(inst)
	sz := zSz(eb)
	t.vget(a64.Rn(inst))
	t.vget(a64.Rm(inst))
	switch {
	case opc == 0:
		c.SIMD(w.VAdd[sz])
	case opc == 1:
		c.SIMD(w.VSub[sz])
	case opc >= 4 && eb <= 16:
		c.SIMD(vSat[sz][opc-4])
	default:
		return false
	}
	t.zput(a64.Rd(inst))
	return true
}

// zLogical translates AND, ORR, EOR and BIC of two vectors.
func (t *wtr) zLogical(inst uint32) bool {
	t.vget(a64.Rn(inst))
	t.vget(a64.Rm(inst))
	t.C.SIMD([4]uint32{w.V128And, w.V128Or, w.V128Xor, w.V128AndNot}[inst>>22&3])
	t.zput(a64.Rd(inst))
	return true
}

// zIndex translates INDEX.
func (t *wtr) zIndex(inst uint32) bool {
	c := &t.C
	eb := zEsize(inst)
	start, step := a64.Sextend(uint64(inst>>5&31), 5), a64.Sextend(uint64(inst>>16&31), 5)
	regStart, regStep := inst>>10&1 != 0, inst>>11&1 != 0
	if !regStart && !regStep {
		var v [16]byte
		for e := range zLanes(eb) {
			x := start + uint64(e)*step
			for k := range int(eb / 8) {
				v[e*int(eb/8)+k] = byte(x >> (8 * k))
			}
		}
		c.V128Const(v)
		t.zput(a64.Rd(inst))
		return true
	}
	s, st := t.TmpI64(), t.TmpI64()
	if regStart {
		t.gx(a64.Rn(inst))
	} else {
		c.I64Const(int64(start))
	}
	c.LocalSet(s)
	if regStep {
		t.gx(a64.Rm(inst))
	} else {
		c.I64Const(int64(step))
	}
	c.LocalSet(st)
	t.zlanes(eb, func(e int) {
		c.LocalGet(s)
		c.LocalGet(st)
		c.I64Const(int64(e))
		c.Op(w.I64Mul, w.I64Add)
	})
	t.zput(a64.Rd(inst))
	return true
}

// zAddVL translates ADDVL and ADDPL.
func (t *wtr) zAddVL(inst uint32) bool {
	unit := int64(16)
	if inst>>22&1 != 0 {
		unit = 2
	}
	t.gsp(a64.Rm(inst))
	t.C.I64Const(int64(a64.Sextend(uint64(inst>>5&63), 6)) * unit)
	t.C.Op(w.I64Add)
	t.ssp(a64.Rd(inst))
	return true
}

// zReadVL translates RDVL.
func (t *wtr) zReadVL(inst uint32) bool {
	t.C.I64Const(int64(a64.Sextend(uint64(inst>>5&63), 6)) * 16)
	t.sx(a64.Rd(inst))
	return true
}

// zMovprfx translates MOVPRFX of a vector, a move, as the interpreter
// has it: the instruction after it is translated for itself.
func (t *wtr) zMovprfx(inst uint32) bool {
	if n, d := a64.Rn(inst), a64.Rd(inst); n != d {
		t.vget(n)
		t.zput(d)
	}
	return true
}

// predCount is the interpreter's: the number of elements of eb bits that
// the pattern pat selects.
func predCount(pat, eb uint32) uint64 {
	n := uint32(zLanes(eb))
	switch {
	case pat == 0: // POW2
		return 1 << (bits.Len32(n) - 1)
	case pat <= 8: // VL1 to VL8
		if n >= pat {
			return uint64(pat)
		}
	case pat <= 13: // VL16 to VL256
		if k := uint32(16) << (pat - 9); n >= k {
			return uint64(k)
		}
	case pat == 29: // MUL4
		return uint64(n - n%4)
	case pat == 30: // MUL3
		return uint64(n - n%3)
	case pat == 31: // ALL
		return uint64(n)
	}
	return 0
}

// zCount translates CNTB to CNTD, INCB to DECD of a register and INCH to
// DECD of a vector, but the saturating forms.
func (t *wtr) zCount(inst uint32) bool {
	c := &t.C
	eb := zEsize(inst)
	n := predCount(inst>>5&31, eb) * uint64(inst>>16&15+1)
	d, wide := a64.Rd(inst), inst>>20&1 != 0
	dec, unsigned := inst>>11&1 != 0, inst>>10&1 != 0
	switch inst >> 12 & 15 {
	case 14:
		switch {
		case dec, !wide && unsigned:
			return false
		case !wide: // CNT
			c.I64Const(int64(n))
		default:
			t.gx(d)
			c.I64Const(int64(n))
			if unsigned {
				c.Op(w.I64Sub)
			} else {
				c.Op(w.I64Add)
			}
		}
		t.sx(d)
	case 12:
		if eb == 8 || wide && dec || !wide {
			return false
		}
		t.vget(d)
		t.zconst(n, eb)
		if unsigned {
			c.SIMD(w.VSub[zSz(eb)])
		} else {
			c.SIMD(w.VAdd[zSz(eb)])
		}
		t.zput(d)
	default:
		return false
	}
	return true
}

// Permutes and immediates.

// zBitwiseImm translates ORR, EOR and AND of a logical immediate, and DUPM.
func (t *wtr) zBitwiseImm(inst uint32) bool {
	c := &t.C
	imm, _, ok := a64.DecodeBitMasks(inst>>17&1, inst>>5&63, inst>>11&63, true, 64)
	if !ok {
		return false
	}
	d := a64.Rd(inst)
	op := inst >> 22 & 3
	if op != 3 {
		t.vget(d)
	}
	t.zconst(imm, 64)
	if op != 3 {
		c.SIMD([3]uint32{w.V128Or, w.V128Xor, w.V128And}[op])
	}
	t.zput(d)
	return true
}

// expandFP is the immediate imm8 of floating point, as FMOV has it, of
// eb bits.
func expandFP(imm8, eb uint32) uint64 {
	switch eb {
	case 16:
		return a64.ExpandFP(imm8, a64.FpHalf)
	case 32:
		return a64.ExpandFP(imm8, a64.FpSingle)
	}
	return a64.ExpandFP(imm8, a64.FpDouble)
}

// zCopyImm translates CPY of an immediate, merging or zeroing, and FCPY.
func (t *wtr) zCopyImm(inst uint32) bool {
	c := &t.C
	esz, eb := inst>>22&3, zEsize(inst)
	merge := true
	var imm uint64
	switch inst >> 13 & 7 {
	case 6: // FCPY
		if esz == 0 {
			return false
		}
		imm = expandFP(inst>>5&0xff, eb)
	case 0, 1, 2, 3:
		sh := inst >> 13 & 1
		if esz == 0 && sh != 0 {
			return false
		}
		imm = a64.Sextend(uint64(inst>>5&0xff), 8) << (8 * sh)
		merge = inst>>14&1 != 0
	default:
		return false
	}
	g, d := inst>>16&15, a64.Rd(inst)
	switch {
	case merge || t.pAll(g, eb):
		t.zmerge(d, g, eb, func() { t.zconst(imm, eb) })
	default:
		t.zconst(imm, eb)
		t.pmask(g, eb)
		c.SIMD(w.V128And)
		t.zput(d)
	}
	return true
}

// zExtract translates EXT.
func (t *wtr) zExtract(inst uint32) bool {
	pos := int(inst>>16&31<<3 | inst>>10&7)
	if pos >= 16 {
		pos = 0
	}
	var lanes [16]byte
	for k := range lanes {
		lanes[k] = byte(pos + k)
	}
	d := a64.Rd(inst)
	t.vshuffle(d, a64.Rn(inst), lanes)
	t.zput(d)
	return true
}

// zdyn pushes element k of eb bits of Zn, where the i32 on the stack is
// k, below the number of elements.
func (t *wtr) zdyn(n, eb uint32) {
	c := &t.C
	if eb > 8 {
		c.I32Const(int32(zSz(eb)))
		c.Op(w.I32Shl)
	}
	c.LocalGet(lRegs)
	c.Op(w.I32Add)
	c.Mem(loadOp(int(eb/8), extZero), 0, 0, vOff(n))
}

// zPermute translates DUP of an element and of a general register, INSR,
// REV, TBL and the unpacks of vectors.
func (t *wtr) zPermute(inst uint32) bool {
	c := &t.C
	esz, eb := inst>>22&3, zEsize(inst)
	n, d := a64.Rn(inst), a64.Rd(inst)
	sz := zSz(eb)
	switch inst >> 10 & 7 {
	case 0: // DUP of an element
		tsz := inst >> 16 & 31
		if tsz == 0 {
			return false
		}
		k := bits.TrailingZeros32(tsz)
		size, index := 1<<k, int((inst>>22&3<<5|tsz)>>(k+1))
		if (index+1)*size > 16 {
			t.zeros()
			break
		}
		var lanes [16]byte
		for at := range lanes {
			lanes[at] = byte(index*size + at%size)
		}
		t.vshuffle(n, n, lanes)
	case 4: // TBL
		m := a64.Rm(inst)
		if eb == 8 {
			t.vget(n)
			t.vget(m)
			c.SIMD(w.I8x16Swizzle)
			break
		}
		t.zlanes(eb, func(e int) {
			k := t.zelemLocal(m, e, eb, false)
			c.LocalGet(k)
			c.I64Const(int64(zLanes(eb)))
			c.Op(w.I64LtU)
			c.If(w.I64)
			c.LocalGet(k)
			c.Op(w.I32WrapI64)
			t.zdyn(n, eb)
			c.Else()
			c.I64Const(0)
			c.End()
		})
	case 6:
		switch op := inst >> 16 & 31; {
		case op == 0: // DUP of a general register or SP
			t.gsp(n)
			t.zsplat(eb)
		case op == 4, op == 20: // INSR of a general register, of a SIMD&FP one
			x := t.TmpI64()
			if op == 4 {
				t.gx(n)
			} else {
				t.zelem(n, 0, eb, false)
			}
			c.LocalSet(x)
			var lanes [16]byte
			for k := range lanes {
				lanes[k] = byte(max(k-int(eb/8), 0))
			}
			t.vshuffle(d, d, lanes)
			c.LocalGet(x)
			if eb < 64 {
				c.Op(w.I32WrapI64)
			}
			c.SIMDLane(w.VReplace[sz], 0)
		case op == 24: // REV
			var lanes [16]byte
			size := int(eb / 8)
			for k := range lanes {
				lanes[k] = byte(16 - size - k/size*size + k%size)
			}
			t.vshuffle(n, n, lanes)
		case op&28 == 16 && esz != 0: // SUNPKLO, SUNPKHI, UUNPKLO, UUNPKHI
			t.vget(n)
			c.SIMD(w.VExtend[sz] + op&1 + op&2)
		default:
			return false
		}
	default:
		return false
	}
	t.zput(d)
	return true
}

// interleave is the interpreter's: where ZIP1 to TRN2 (opc 0 to 5) take
// element e of count from, the second operand or the first, and its
// element k.
func interleave(opc uint32, e, count int) (second bool, k int) {
	half := count / 2
	switch opc {
	case 0, 1:
		return e&1 != 0, e/2 + int(opc)*half
	case 2, 3:
		return e >= half, 2*(e%half) + int(opc&1)
	}
	return e&1 != 0, e&^1 + int(opc&1)
}

// zInterleave translates ZIP1, ZIP2, UZP1, UZP2, TRN1 and TRN2 of vectors.
func (t *wtr) zInterleave(inst uint32) bool {
	opc, eb := inst>>10&7, zEsize(inst)
	if opc > 5 {
		return false
	}
	var lanes [16]byte
	size := int(eb / 8)
	for e := range zLanes(eb) {
		second, k := interleave(opc, e, zLanes(eb))
		for j := range size {
			b := k*size + j
			if second {
				b += 16
			}
			lanes[e*size+j] = byte(b)
		}
	}
	t.vshuffle(a64.Rn(inst), a64.Rm(inst), lanes)
	t.zput(a64.Rd(inst))
	return true
}

// pPermute translates ZIP1 to TRN2, REV, PUNPKLO and PUNPKHI of
// predicates.
func (t *wtr) pPermute(inst uint32) bool {
	c := &t.C
	esz, eb, opc := inst>>22&3, zEsize(inst), inst>>10&7
	if inst&0x210 != 0 {
		return false
	}
	n, d := inst>>5&15, inst&15
	op := inst >> 16 & 31
	wd := int(eb / 8)
	// from says where element e comes from: Pm or Pn, and its element.
	var from func(e int) (second bool, k int)
	switch {
	case op < 16 && opc <= 5:
		from = func(e int) (bool, int) { return interleave(opc, e, zLanes(eb)) }
	case op == 20 && opc == 0:
		from = func(e int) (bool, int) { return false, zLanes(eb) - 1 - e }
	case op&30 == 16 && opc == 0 && esz == 0: // bytes to halfwords
		nv, known := t.pKnown(n)
		if known {
			var r uint32
			for e := range 8 {
				r |= nv >> (int(op&1)*8 + e) & 1 << (2 * e)
			}
			t.pputConst(d, r)
			return true
		}
		// Spread the 8 bits to the even ones.
		x := t.TmpI32()
		t.pget(n)
		if op&1 != 0 {
			c.I32Const(8)
			c.Op(w.I32ShrU)
		}
		c.I32Const(0xff)
		c.Op(w.I32And)
		c.LocalSet(x)
		for _, s := range []struct{ by, mask int32 }{{4, 0x0f0f}, {2, 0x3333}, {1, 0x5555}} {
			c.LocalGet(x)
			c.LocalGet(x)
			c.I32Const(s.by)
			c.Op(w.I32Shl, w.I32Or)
			c.I32Const(s.mask)
			c.Op(w.I32And)
			c.LocalSet(x)
		}
		c.LocalGet(x)
		t.pput(d)
		return true
	default:
		return false
	}
	nv, nk := t.pKnown(n)
	mv, mk := t.pKnown(op & 15)
	if nk && (mk || op >= 16) {
		var r uint32
		for e := range zLanes(eb) {
			second, k := from(e)
			src := nv
			if second {
				src = mv
			}
			r |= src >> (k * wd) & (1<<wd - 1) << (e * wd)
		}
		t.pputConst(d, r)
		return true
	}
	pn, pm := t.TmpI32(), t.TmpI32()
	t.pget(n)
	c.LocalSet(pn)
	if op < 16 {
		t.pget(op)
		c.LocalSet(pm)
	}
	c.I32Const(0)
	for e := range zLanes(eb) {
		second, k := from(e)
		if second {
			c.LocalGet(pm)
		} else {
			c.LocalGet(pn)
		}
		if k > 0 {
			c.I32Const(int32(k * wd))
			c.Op(w.I32ShrU)
		}
		c.I32Const(int32(1<<wd - 1))
		c.Op(w.I32And)
		if e > 0 {
			c.I32Const(int32(e * wd))
			c.Op(w.I32Shl)
		}
		c.Op(w.I32Or)
	}
	t.pput(d)
	return true
}

// lastActive pushes the last active element of eb bits of the predicate in
// local pl (of its elements' lowest bits), an i32, or -1 if none is.
func (t *wtr) lastActive(pl, eb uint32) {
	c := &t.C
	c.I32Const(31)
	c.LocalGet(pl)
	c.Op(w.I32Clz, w.I32Sub)
	if eb > 8 {
		c.I32Const(int32(zSz(eb)))
		c.Op(w.I32ShrS)
	}
}

// zPermutePredicated translates CLASTA, CLASTB, LASTA, LASTB and CPY of a
// SIMD&FP or a general register.
func (t *wtr) zPermutePredicated(inst uint32) bool {
	c := &t.C
	eb := zEsize(inst)
	g, n, d := inst>>10&7, a64.Rn(inst), a64.Rd(inst)
	lanes := int32(zLanes(eb))
	op := inst>>15&62 | inst>>13&1
	switch op {
	case 0x00, 0x11: // CPY of a SIMD&FP register, of a general register or SP
		t.zmerge(d, g, eb, func() {
			if op == 0x11 {
				t.gsp(n)
			} else {
				t.zelem(n, 0, eb, false)
			}
			t.zsplat(eb)
		})
		return true
	case 0x04, 0x06, 0x01, 0x03, 0x10, 0x12, 0x14, 0x16, 0x21, 0x23:
	default:
		return false
	}
	pl := t.plocal(g, eb)
	last := t.TmpI32()
	t.lastActive(pl, eb)
	c.LocalSet(last)
	clast := op >= 0x10
	if clast {
		// No active element: the operand stays, but for the bits above its
		// element.
		c.LocalGet(last)
		c.I32Const(0)
		c.Op(w.I32LtS)
		c.If(w.Void)
		switch op {
		case 0x14, 0x16:
			t.zscalar(d, eb, func() { t.zelem(d, 0, eb, false) })
		case 0x21, 0x23:
			if eb < 64 {
				t.gx(d)
				c.I64Const(int64(zOnes(eb)))
				c.Op(w.I64And)
				t.sx(d)
			}
		}
		c.Else()
	}
	// The element: after the last active one for the A forms, the last
	// active one, or the last if none is, for the B forms.
	switch {
	case op&2 == 0:
		c.LocalGet(last)
		c.I32Const(1)
		c.Op(w.I32Add)
		c.I32Const(lanes - 1)
		c.Op(w.I32And)
	case clast:
		c.LocalGet(last)
	default:
		c.I32Const(lanes - 1)
		c.LocalGet(last)
		c.LocalGet(last)
		c.I32Const(0)
		c.Op(w.I32LtS)
		c.Select()
	}
	t.zdyn(n, eb)
	x := t.TmpI64()
	c.LocalSet(x)
	switch op {
	case 0x10, 0x12:
		c.LocalGet(x)
		t.zsplat(eb)
		t.zput(d)
	case 0x14, 0x16, 0x04, 0x06:
		t.zscalar(d, eb, func() { c.LocalGet(x) })
	default:
		c.LocalGet(x)
		t.sx(d)
	}
	if clast {
		c.End()
	}
	return true
}

// zSelect translates SEL of vectors.
func (t *wtr) zSelect(inst uint32) bool {
	c := &t.C
	eb, g := zEsize(inst), inst>>10&15
	n, m := a64.Rn(inst), a64.Rm(inst)
	switch {
	case t.pAll(g, eb):
		t.vget(n)
	case t.pNone(g, eb):
		t.vget(m)
	default:
		k := t.pmaskLocal(g, eb)
		t.vget(n)
		t.vget(m)
		c.LocalGet(k)
		c.SIMD(w.V128Bitselect)
	}
	t.zput(a64.Rd(inst))
	return true
}

// zWideImm translates ADD, SUB, SUBR and the saturating ones of bytes and
// halfwords, SMAX to UMIN and MUL of an immediate, and DUP and FDUP.
func (t *wtr) zWideImm(inst uint32) bool {
	c := &t.C
	esz, eb := inst>>22&3, zEsize(inst)
	op, sh, imm8 := inst>>16&63, inst>>13&1, uint64(inst>>5&0xff)
	d := a64.Rd(inst)
	sz := zSz(eb)
	imm := a64.Sextend(imm8, 8)
	switch {
	case op&0x38 == 0x20: // ADD to UQSUB, of an unsigned immediate shifted by 8 if sh
		k := op & 7
		if k == 2 || esz == 0 && sh != 0 || k >= 4 && eb > 16 {
			return false
		}
		imm = imm8 << (8 * sh)
		if (k == 4 || k == 6) && imm >= 1<<(eb-1) {
			// Unsigned to SQADD and SQSUB too, which WebAssembly's are not.
			return false
		}
		if k == 3 { // SUBR
			t.zconst(imm, eb)
			t.vget(d)
		} else {
			t.vget(d)
			t.zconst(imm, eb)
		}
		switch k {
		case 0:
			c.SIMD(w.VAdd[sz])
		case 1, 3:
			c.SIMD(w.VSub[sz])
		default:
			c.SIMD(vSat[sz][k-4])
		}
	case op&0x3c == 0x28 && sh == 0: // SMAX, UMAX, SMIN, UMIN
		if op&1 != 0 {
			imm = imm8
		}
		if eb == 64 {
			return false
		}
		t.vget(d)
		t.zconst(imm, eb)
		c.SIMD([4]uint32{w.VMaxS[sz], w.VMaxU[sz], w.VMinS[sz], w.VMinU[sz]}[op&3])
	case op == 0x30 && sh == 0: // MUL
		t.vget(d)
		t.zconst(imm, eb)
		t.vmul(eb)
	case op == 0x38 && (esz != 0 || sh == 0): // DUP
		t.zconst(imm<<(8*sh), eb)
	case op == 0x39 && sh == 0 && esz != 0: // FDUP
		t.zconst(expandFP(uint32(imm8), eb), eb)
	default:
		return false
	}
	t.zput(d)
	return true
}
