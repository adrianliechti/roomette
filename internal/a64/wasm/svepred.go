package wasm

import (
	"math"
	"math/bits"

	"github.com/adrianliechti/roomette/internal/a64"
	w "github.com/adrianliechti/roomette/internal/wasm"
)

// SVE's compares and its instructions of predicates, for the translator to
// WebAssembly (sve.go).

// Conditions of the integer compares, as the interpreter's.
const (
	zEQ = iota
	zNE
	zGE
	zGT
	zLT
	zLE
	zHS
	zHI
	zLO
	zLS
)

var zCompareVectors = [16]int{zHS, zHI, zEQ, zNE, zGE, zGT, zLT, zLE, zGE, zGT, zEQ, zNE, zHS, zHI, zLO, zLS}

// The flags of NZCV.
const (
	flagN = 1 << 31
	flagZ = 1 << 30
	flagC = 1 << 29
	flagV = 1 << 28
)

// predTest is the interpreter's PredTest, of known predicates.
func predTest(mask, result, eb uint32) uint32 {
	m := mask & zPred(eb)
	if m == 0 {
		return flagZ | flagC
	}
	var f uint32
	if result&(m&-m) != 0 {
		f |= flagN
	}
	if result&m == 0 {
		f |= flagZ
	}
	if result&(1<<(31-bits.LeadingZeros32(m))) == 0 {
		f |= flagC
	}
	return f
}

// setFlagsConst sets NZCV to f.
func (t *wtr) setFlagsConst(f uint32) {
	t.C.I32Const(int32(f))
	t.setFlags()
}

// pVectorNe are the compares of not equal of WebAssembly by the size of the
// lanes.
var pVectorNe = [4]uint32{0x24, 0x2e, 0x38, 0xd7}

// vcond pushes the lanes of eb bits where cond holds of the vectors that a
// and b push, as signed or unsigned elements as cond has them.
func (t *wtr) vcond(cond int, eb uint32, a, b func()) {
	c := &t.C
	sz := zSz(eb)
	switch cond {
	case zLO, zLS:
		b()
		a()
		t.vcmp(sz, true, cond == zLO)
		return
	}
	a()
	b()
	switch cond {
	case zEQ:
		c.SIMD(w.VEq[sz])
	case zNE:
		c.SIMD(pVectorNe[sz])
	case zGE:
		c.SIMD(w.VGeS[sz])
	case zGT:
		c.SIMD(w.VGtS[sz])
	case zLT:
		c.SIMD(w.VLtS[sz])
	case zLE:
		c.SIMD(w.VLeS[sz])
	default: // HS, HI
		t.vcmp(sz, true, cond == zHI)
	}
}

// icond pushes an i32 of whether cond holds of the i64 locals a and b.
func (t *wtr) icond(cond int, a, b uint32) {
	c := &t.C
	c.LocalGet(a)
	c.LocalGet(b)
	c.Op([10]byte{w.I64Eq, w.I64Ne, w.I64GeS, w.I64GtS, w.I64LtS, w.I64LeS, w.I64GeU, w.I64GtU, w.I64LtU, w.I64LeU}[cond])
}

// zCompare translates CMP<cc> of vectors, of a vector and its doublewords,
// and of a vector and an immediate.
func (t *wtr) zCompare(inst uint32) bool {
	c := &t.C
	esz, eb, ne := inst>>22&3, zEsize(inst), inst>>4&1
	var cond int
	var imm uint64
	vectors, wide := false, false
	switch {
	case inst>>24&1 == 0 && inst>>21&1 == 0:
		op := inst >> 13 & 7
		cond, vectors, wide = zCompareVectors[op<<1|ne], true, op != 0 && op != 4 && op != 5
		if wide && esz == 3 {
			return false
		}
	case inst>>24&1 == 0:
		cond, imm = [4]int{zHS, zHI, zLO, zLS}[inst>>13&1<<1|ne], uint64(inst>>14&127)
	default:
		key := inst>>15&1<<2 | inst>>13&1<<1 | ne
		if key >= 6 {
			return false
		}
		cond, imm = [6]int{zGE, zGT, zLT, zLE, zEQ, zNE}[key], a64.Sextend(uint64(inst>>16&31), 5)
	}
	signed := cond < zHS
	g, n, m, d := inst>>10&7, a64.Rn(inst), a64.Rm(inst), inst&15
	gl, r := t.plocal(g, eb), t.TmpI32()
	if wide {
		c.I32Const(0)
		for e := range zLanes(eb) {
			x, y := t.zelemLocal(n, e, eb, signed), t.zelemLocal(m, e*int(eb)/64, 64, false)
			t.icond(cond, x, y)
			c.I32Const(int32(e) * int32(eb) / 8)
			c.Op(w.I32Shl, w.I32Or)
		}
	} else {
		other := func() { t.zconst(imm, eb) }
		if vectors {
			other = func() { t.vget(m) }
		}
		t.vcond(cond, eb, func() { t.vget(n) }, other)
		c.SIMD(w.I8x16Bitmask)
	}
	c.LocalGet(gl)
	c.Op(w.I32And)
	c.LocalSet(r)
	c.LocalGet(r)
	t.pput(d)
	t.ptest(gl, r)
	return true
}

// plogic is the operation of pLogical's key of known predicates.
func plogic(key, g, n, m uint32) uint32 {
	switch key {
	case 0:
		return n & m & g
	case 1:
		return n &^ m & g
	case 2:
		return (n ^ m) & g
	case 3:
		return n&g | m&^g
	case 4:
		return (n | m) & g
	case 5:
		return (n | ^m) & g
	case 6:
		return ^(n | m) & g
	}
	return ^(n & m) & g
}

// pLogical translates AND, BIC, EOR, SEL, ORR, ORN, NOR and NAND of
// predicates, and their forms that set NZCV.
func (t *wtr) pLogical(inst uint32) bool {
	c := &t.C
	flags := inst>>22&1 != 0
	g, n, m, d := inst>>10&15, inst>>5&15, inst>>16&15, inst&15
	key := inst>>23&1<<2 | inst>>9&1<<1 | inst>>4&1
	if key == 3 && flags {
		return false
	}
	gv, gk := t.pKnown(g)
	nv, nk := t.pKnown(n)
	mv, mk := t.pKnown(m)
	if gk && nk && mk {
		r := plogic(key, gv, nv, mv) & 0xffff
		t.pputConst(d, r)
		if flags {
			t.setFlagsConst(predTest(gv, r, 8))
		}
		return true
	}
	gl, nl, ml, r := t.TmpI32(), t.TmpI32(), t.TmpI32(), t.TmpI32()
	for _, p := range [][2]uint32{{g, gl}, {n, nl}, {m, ml}} {
		t.pget(p[0])
		c.LocalSet(p[1])
	}
	not := func(l uint32) {
		c.LocalGet(l)
		c.I32Const(-1)
		c.Op(w.I32Xor)
	}
	switch key {
	case 0, 1, 2, 4, 5:
		c.LocalGet(nl)
		if key == 1 || key == 5 {
			not(ml)
		} else {
			c.LocalGet(ml)
		}
		c.Op([6]byte{w.I32And, w.I32And, w.I32Xor, 0, w.I32Or, w.I32Or}[key])
	case 3:
		c.LocalGet(nl)
		c.LocalGet(gl)
		c.Op(w.I32And)
		c.LocalGet(ml)
		not(gl)
		c.Op(w.I32And, w.I32Or)
	default: // NOR, NAND
		c.LocalGet(nl)
		c.LocalGet(ml)
		if key == 6 {
			c.Op(w.I32Or)
		} else {
			c.Op(w.I32And)
		}
		c.I32Const(-1)
		c.Op(w.I32Xor)
	}
	if key != 3 {
		c.LocalGet(gl)
		c.Op(w.I32And)
	}
	c.LocalSet(r)
	c.LocalGet(r)
	t.pput(d)
	if flags {
		t.ptest(gl, r)
	}
	return true
}

// pbreak pushes the active elements of the predicate in local g up to the
// first active one that local n has set, with it (after) or without it.
func (t *wtr) pbreak(g, n uint32, after bool) {
	c := &t.C
	f := t.TmpI32()
	// The first active element that n has set.
	c.LocalGet(n)
	c.LocalGet(g)
	c.Op(w.I32And)
	c.LocalTee(f)
	c.I32Const(0)
	c.LocalGet(f)
	c.Op(w.I32Sub, w.I32And)
	if after {
		c.I32Const(1)
		c.Op(w.I32Shl)
	}
	c.I32Const(1)
	c.Op(w.I32Sub)
	c.LocalGet(g)
	c.Op(w.I32And)
}

// plastSet pushes an i32 of whether the last active element (a byte) of
// the predicate in local g is set in local n: not if there is none.
func (t *wtr) plastSet(g, n uint32) {
	c := &t.C
	c.LocalGet(n)
	c.I32Const(31)
	c.LocalGet(g)
	c.Op(w.I32Clz, w.I32Sub, w.I32ShrU)
	c.I32Const(1)
	c.Op(w.I32And)
}

// pBreakPropagate translates BRKPA and BRKPB, and their forms that set
// NZCV.
func (t *wtr) pBreakPropagate(inst uint32) bool {
	c := &t.C
	if inst>>23&1 != 0 || inst>>9&1 != 0 {
		return false
	}
	gl, nl, ml, r := t.TmpI32(), t.TmpI32(), t.TmpI32(), t.TmpI32()
	for _, p := range [][2]uint32{{inst >> 10 & 15, gl}, {inst >> 5 & 15, nl}, {inst >> 16 & 15, ml}} {
		t.pget(p[0])
		c.LocalSet(p[1])
	}
	t.pbreak(gl, ml, inst>>4&1 == 0)
	c.I32Const(0)
	t.plastSet(gl, nl)
	c.Select()
	c.LocalSet(r)
	c.LocalGet(r)
	t.pput(inst & 15)
	if inst>>22&1 != 0 {
		t.ptest(gl, r)
	}
	return true
}

// pBreak translates BRKA and BRKB, zeroing or merging, BRKN, and their forms
// that set NZCV.
func (t *wtr) pBreak(inst uint32) bool {
	c := &t.C
	b, flags, merge := inst>>23&1 != 0, inst>>22&1 != 0, inst>>4&1 != 0
	g, n, d := inst>>10&15, inst>>5&15, inst&15
	brkn := inst>>16&15 == 8
	switch {
	case inst>>9&1 != 0:
		return false
	case brkn:
		if b || merge {
			return false
		}
	case inst>>16&15 != 0, flags && merge:
		return false
	}
	gl, nl, r := t.TmpI32(), t.TmpI32(), t.TmpI32()
	t.pget(g)
	c.LocalSet(gl)
	t.pget(n)
	c.LocalSet(nl)
	if brkn {
		t.pget(d)
		c.I32Const(0)
		t.plastSet(gl, nl)
		c.Select()
		c.LocalSet(r)
		c.LocalGet(r)
		t.pput(d)
		if flags {
			all := t.TmpI32()
			c.I32Const(0xffff)
			c.LocalSet(all)
			t.ptest(all, r)
		}
		return true
	}
	t.pbreak(gl, nl, !b)
	if merge {
		t.pget(d)
		c.LocalGet(gl)
		c.I32Const(-1)
		c.Op(w.I32Xor, w.I32And, w.I32Or)
	}
	c.LocalSet(r)
	c.LocalGet(r)
	t.pput(d)
	if flags {
		t.ptest(gl, r)
	}
	return true
}

// pMisc translates PTEST, PTRUE, PTRUES, PFALSE, RDFFR, RDFFRS, PFIRST and
// PNEXT.
func (t *wtr) pMisc(inst uint32) bool {
	c := &t.C
	d := inst & 15
	ffr := func() {
		c.LocalGet(lRegs)
		c.Mem(w.I32Load16U, 0, 1, a64.RegFFR)
	}
	switch {
	case inst&0xffffc21f == 0x2550c000: // PTEST
		gv, gk := t.pKnown(inst >> 10 & 15)
		nv, nk := t.pKnown(inst >> 5 & 15)
		if gk && nk {
			t.setFlagsConst(predTest(gv, nv, 8))
			return true
		}
		gl, nl := t.TmpI32(), t.TmpI32()
		t.pget(inst >> 10 & 15)
		c.LocalSet(gl)
		t.pget(inst >> 5 & 15)
		c.LocalSet(nl)
		t.ptest(gl, nl)
	case inst&0xff3efc10 == 0x2518e000: // PTRUE, PTRUES
		eb := zEsize(inst)
		r := uint32(1)<<(predCount(inst>>5&31, eb)*uint64(eb)/8) - 1
		r &= zPred(eb)
		t.pputConst(d, r)
		if inst>>16&1 != 0 {
			t.setFlagsConst(predTest(r, r, eb))
		}
	case inst&0xfffffff0 == 0x2518e400: // PFALSE
		t.pputConst(d, 0)
	case inst&0xffbffe10 == 0x2518f000: // RDFFR, RDFFRS of a predicate
		gl, r := t.TmpI32(), t.TmpI32()
		t.pget(inst >> 5 & 15)
		c.LocalTee(gl)
		ffr()
		c.Op(w.I32And)
		c.LocalTee(r)
		t.pput(d)
		if inst>>22&1 != 0 {
			t.ptest(gl, r)
		}
	case inst&0xfffffff0 == 0x2519f000: // RDFFR
		ffr()
		t.pput(d)
	case inst&0xfffffe10 == 0x2558c000: // PFIRST
		gl, r := t.TmpI32(), t.TmpI32()
		t.pget(inst >> 5 & 15)
		c.LocalSet(gl)
		t.pget(d)
		c.LocalGet(gl)
		c.I32Const(0)
		c.LocalGet(gl)
		c.Op(w.I32Sub, w.I32And, w.I32Or)
		c.LocalTee(r)
		t.pput(d)
		t.ptest(gl, r)
	case inst&0xff3ffe10 == 0x2519c400: // PNEXT
		eb := zEsize(inst)
		gl, r := t.plocal(inst>>5&15, eb), t.TmpI32()
		// The active elements above the last one that Pdn has.
		c.LocalGet(gl)
		c.I32Const(1)
		c.I32Const(32)
		t.pact(d, eb)
		c.Op(w.I32Clz, w.I32Sub, w.I32Shl)
		c.I32Const(1)
		c.Op(w.I32Sub)
		c.I32Const(-1)
		c.Op(w.I32Xor, w.I32And)
		c.LocalTee(r)
		// The first of them.
		c.I32Const(0)
		c.LocalGet(r)
		c.Op(w.I32Sub, w.I32And)
		c.LocalTee(r)
		t.pput(d)
		t.ptest(gl, r)
	default:
		return false
	}
	return true
}

// pWhile translates WHILELT, WHILELE, WHILELO and WHILELS: the number of
// elements is worked out at once, not counted.
func (t *wtr) pWhile(inst uint32) bool {
	c := &t.C
	if inst>>10&1 == 0 {
		return false
	}
	eb, size := zEsize(inst), uint32(32)<<(inst>>12&1)
	unsigned, eq := inst>>11&1 != 0, inst>>4&1 != 0
	lanes := int64(zLanes(eb))
	a, b, cnt := t.TmpI64(), t.TmpI64(), t.TmpI64()
	for _, r := range [][2]uint32{{a64.Rn(inst), a}, {a64.Rm(inst), b}} {
		t.gx(r[0])
		if size == 32 {
			c.Op(w.I32WrapI64)
			if unsigned {
				c.Op(w.I64ExtendI32U)
			} else {
				c.Op(w.I64ExtendI32S)
			}
		}
		c.LocalSet(r[1])
	}
	// d = b - a, or d + 1 with eq, at most the number of elements.
	cmp := byte(w.I64LtS)
	switch {
	case eq && unsigned:
		cmp = w.I64LeU
	case eq:
		cmp = w.I64LeS
	case unsigned:
		cmp = w.I64LtU
	}
	c.LocalGet(b)
	c.LocalGet(a)
	c.Op(w.I64Sub)
	if eq {
		c.I64Const(1)
		c.Op(w.I64Add)
	}
	c.LocalTee(cnt)
	c.I64Const(lanes)
	c.LocalGet(cnt)
	c.I64Const(lanes)
	c.Op(w.I64LtU)
	c.Select()
	if eq {
		// To the largest number, all of them.
		maxOf := int64(math.MaxInt64)
		switch {
		case unsigned && size == 32:
			maxOf = math.MaxUint32
		case unsigned:
			maxOf = -1
		case size == 32:
			maxOf = math.MaxInt32
		}
		c.LocalSet(cnt)
		c.I64Const(lanes)
		c.LocalGet(cnt)
		c.LocalGet(b)
		c.I64Const(maxOf)
		c.Op(w.I64Eq)
		c.Select()
	}
	c.I64Const(0)
	c.LocalGet(a)
	c.LocalGet(b)
	c.Op(cmp)
	c.Select()
	n, k := t.TmpI32(), t.TmpI32()
	c.Op(w.I32WrapI64)
	c.LocalTee(n)
	// The elements below n.
	if eb > 8 {
		c.I32Const(int32(zSz(eb)))
		c.Op(w.I32Shl)
	}
	c.LocalSet(k)
	c.I32Const(1)
	c.LocalGet(k)
	c.Op(w.I32Shl)
	c.I32Const(1)
	c.Op(w.I32Sub)
	if eb > 8 {
		c.I32Const(int32(zPred(eb)))
		c.Op(w.I32And)
	}
	t.pput(inst & 15)
	// NZCV: N the first element, Z none, C not the last.
	c.LocalGet(n)
	c.I32Const(0)
	c.Op(w.I32Ne)
	c.I32Const(31)
	c.Op(w.I32Shl)
	c.LocalGet(n)
	c.Op(w.I32Eqz)
	c.I32Const(30)
	c.Op(w.I32Shl, w.I32Or)
	c.LocalGet(n)
	c.I32Const(int32(lanes))
	c.Op(w.I32LtU)
	c.I32Const(29)
	c.Op(w.I32Shl, w.I32Or)
	t.setFlags()
	return true
}

// zCompareTerminate translates CTERMEQ and CTERMNE.
func (t *wtr) zCompareTerminate(inst uint32) bool {
	c := &t.C
	sf := inst >> 22 & 1
	term := t.TmpI32()
	t.materialize()
	t.gx(a64.Rn(inst))
	t.trunc(sf)
	t.gx(a64.Rm(inst))
	t.trunc(sf)
	c.Op(w.I64Eq)
	if inst>>4&1 != 0 {
		c.Op(w.I32Eqz)
	}
	c.LocalSet(term)
	c.LocalGet(t.nz)
	c.I32Const(int32(^uint32(flagN | flagV)))
	c.Op(w.I32And)
	c.LocalGet(term)
	c.I32Const(31)
	c.Op(w.I32Shl, w.I32Or)
	// V where the condition does not hold and C is clear.
	c.LocalGet(t.nz)
	c.I32Const(29)
	c.Op(w.I32ShrU)
	c.I32Const(1)
	c.Op(w.I32And)
	c.LocalGet(term)
	c.Op(w.I32Or, w.I32Eqz)
	c.I32Const(28)
	c.Op(w.I32Shl, w.I32Or)
	t.setFlags()
	return true
}

// pCount translates CNTP, INCP and DECP of a register and of a vector, but
// their saturating forms, and SETFFR and WRFFR.
func (t *wtr) pCount(inst uint32) bool {
	c := &t.C
	esz, eb := inst>>22&3, zEsize(inst)
	op, form, d := inst>>16&63, inst>>9&127, a64.Rd(inst)
	switch {
	case inst == 0x252c9000: // SETFFR
		c.LocalGet(lRegs)
		c.I32Const(0xffff)
		c.Mem(w.I32Store16, 0, 1, a64.RegFFR)
		return true
	case inst&0xfffffe1f == 0x25289000: // WRFFR
		c.LocalGet(lRegs)
		t.pget(inst >> 5 & 15)
		c.Mem(w.I32Store16, 0, 1, a64.RegFFR)
		return true
	case op == 0x20 && form&0x61 == 0x40: // CNTP
		t.pact(inst>>10&15, eb)
		t.pget(inst >> 5 & 15)
		c.Op(w.I32And, w.I32Popc, w.I64ExtendI32U)
		t.sx(d)
		return true
	case op&0x3e != 0x2c: // the saturating forms, and what is not INCP or DECP
		return false
	}
	dec := op&1 != 0
	count := func() {
		t.pact(inst>>5&15, eb)
		c.Op(w.I32Popc, w.I64ExtendI32U)
	}
	switch {
	case form == 0x44:
		t.gx(d)
		count()
		if dec {
			c.Op(w.I64Sub)
		} else {
			c.Op(w.I64Add)
		}
		t.sx(d)
	case form == 0x40 && esz != 0:
		t.vget(d)
		count()
		t.zsplat(eb)
		if dec {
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
