package wasm

import (
	"github.com/adrianliechti/roomette/internal/a64"
	w "github.com/adrianliechti/roomette/internal/wasm"
)

// SVE's contiguous loads and stores, for the translator to WebAssembly
// (sve.go). An access looks up all the bytes of its elements, the inactive
// ones too, as one access of the table of pages, or two where they cross
// into the next page; one that the table does not have, or that faults,
// the interpreter runs, so that a fault is its own, at the element it is
// of. A load of no active element touches no memory, nor does a store; a
// store writes the active elements alone: all of the vector, a run of
// bytes from its start, or one element after another, and the interpreter
// does what crosses pages but all of the vector.
//
// LDFF1 and LDNF1 load all that they would within a page, as LD1 does, and
// leave FFR as it is: the interpreter loads them so too.

// zdtype decodes the dtype field of the contiguous loads, as the
// interpreter's: the sizes in memory and in the register, in bits, and
// whether the load sign-extends.
func zdtype(d uint32) (mb, eb uint32, signed bool) {
	msz, esz := d>>2, d&3
	if esz >= msz {
		return 8 << msz, 8 << esz, false
	}
	return 8 << (3 - msz), 8 << (3 - esz), true
}

// zva leaves in local va the address Xn|SP plus what off pushes, an i64,
// if off is not nil.
func (t *wtr) zva(n uint32, off func()) {
	t.gsp(n)
	if off != nil {
		off()
		t.C.Op(w.I64Add)
	}
	t.C.LocalSet(t.va)
}

// zvaImm leaves in local va the address Xn|SP plus v.
func (t *wtr) zvaImm(n uint32, v int64) {
	t.zva(n, func() { t.C.I64Const(v) })
}

// zvaReg leaves in local va the address Xn|SP plus Xm shifted left by sh.
func (t *wtr) zvaReg(n, m, sh uint32) {
	t.zva(n, func() {
		t.gx(m)
		if sh > 0 {
			t.C.I64Const(int64(sh))
			t.C.Op(w.I64Shl)
		}
	})
}

// zlookup leaves the address in the kernel's memory of size bytes at va,
// or leaves the block for the interpreter.
func (t *wtr) zlookup(size int, access int) {
	w.Lookup(&t.C, t.va, t.E, size, access, t.fill, func() { t.exitAt(t.i, wbHost) })
}

// zcrosses pushes whether the span bytes at va cross into the next page,
// an i32.
func (t *wtr) zcrosses(span int) {
	c := &t.C
	c.LocalGet(t.va)
	c.Op(w.I32WrapI64)
	c.I32Const(0xfff)
	c.Op(w.I32And)
	c.I32Const(int32(4096 - span))
	c.Op(w.I32GtU)
}

// zpages copies the span bytes at va, which cross into the next page, to
// or from those at from in the kernel's memory, as two copies, one in each
// page: or leaves the block for the interpreter if the table and the page
// tables do not give both pages.
func (t *wtr) zpages(span int, access int, from func()) {
	c := &t.C
	h1, h2, k := t.TmpI32(), t.TmpI32(), t.TmpI32()
	w.Lookup(c, t.va, t.E, 1, access, t.fill, func() { t.exitAt(t.i, wbHost) })
	c.LocalSet(h1)
	next := t.TmpI64()
	c.LocalGet(t.va)
	c.I64Const(-4096)
	c.Op(w.I64And)
	c.I64Const(4096)
	c.Op(w.I64Add)
	c.LocalSet(next)
	w.Lookup(c, next, t.E, 1, access, t.fill, func() { t.exitAt(t.i, wbHost) })
	c.LocalSet(h2)
	// k bytes in the first page.
	c.I32Const(4096)
	c.LocalGet(t.va)
	c.Op(w.I32WrapI64)
	c.I32Const(0xfff)
	c.Op(w.I32And, w.I32Sub)
	c.LocalSet(k)
	part := func(page uint32, second bool) {
		at := func() {
			from()
			if second {
				c.LocalGet(k)
				c.Op(w.I32Add)
			}
		}
		if access == w.Peek {
			at()
			c.LocalGet(page)
		} else {
			c.LocalGet(page)
			at()
		}
		if second {
			c.I32Const(int32(span))
			c.LocalGet(k)
			c.Op(w.I32Sub)
		} else {
			c.LocalGet(k)
		}
		c.MemoryCopy(0, 0)
	}
	part(h1, false)
	part(h2, true)
}

// zslot pushes the address of Zn in the kernel's memory.
func (t *wtr) zslot(n uint32) {
	t.C.LocalGet(lRegs)
	t.C.I32Const(int32(vOff(n)))
	t.C.Op(w.I32Add)
}

// log2 of a size in bytes, 1 to 8.
func zLog2(bytes uint32) uint32 { return zSz(8 * bytes) }

// zLoad translates the contiguous loads of one register: LD1*, LDFF1*,
// LDNF1*, LDNT1* and LD1RQ*.
func (t *wtr) zLoad(inst uint32) bool {
	tr, rm, n, g := a64.Rd(inst), a64.Rm(inst), a64.Rn(inst), inst>>10&7
	mb, eb, signed := zdtype(inst >> 21 & 15)
	msz, nreg, op := inst>>23&3, inst>>21&3+1, inst>>13&7
	imm := int64(a64.Sextend(uint64(inst>>16&15), 4))
	switch op {
	case 2, 3: // LD1, LDFF1 of scalar plus scalar
		if op == 2 && rm == 31 {
			return false
		}
		t.zvaReg(n, rm, zLog2(mb/8))
	case 5: // LD1, LDNF1 of scalar plus immediate
		t.zvaImm(n, imm*int64(zLanes(eb))*int64(mb/8))
	case 6, 7, 0, 1: // LDNT1, LD1RQ; LD2 to LD4 are the interpreter's
		eb = 8 << msz
		switch {
		case nreg != 1, op&1 != 0 && inst>>20&1 != 0:
			return false
		case op&1 != 0:
			t.zvaImm(n, imm*int64(zLanes(eb))<<msz)
		case rm == 31:
			return false
		default:
			t.zvaReg(n, rm, msz)
		}
		mb, signed = eb, false
	default:
		return false
	}
	t.zloadContig(tr, g, mb, eb, signed)
	return true
}

// zloadContig loads Zt of elements of eb bits, mb of each in memory at va,
// in the active elements of Pg, with zeros in the others.
func (t *wtr) zloadContig(tr, g, mb, eb uint32, signed bool) {
	c := &t.C
	if t.pNone(g, eb) {
		t.zeros()
		t.zput(tr)
		return
	}
	all := t.pAll(g, eb)
	var m uint32
	if !all {
		m = t.pmaskLocal(g, eb)
		c.LocalGet(m)
		c.SIMD(w.V128AnyTrue)
		c.If(w.V128)
	}
	span := zLanes(eb) * int(mb/8)
	// What crosses into the next page goes to Zt's place first, whole,
	// to be loaded from there.
	t.zcrosses(span)
	c.If(w.I32)
	t.zpages(span, w.Peek, func() { t.zslot(tr) })
	t.zslot(tr)
	c.Else()
	t.zlookup(span, w.Peek)
	c.End()
	cur := mb
	switch span {
	case 16:
		c.V128Load(0, 0)
	case 8: // of twice the size
		op := byte(w.V128Load8x8S + 2*zSz(mb))
		if !signed {
			op++
		}
		c.SIMDMem(op, 0, 0, 0)
		cur *= 2
	case 4:
		c.SIMDMem(w.V128Load32Z, 0, 0, 0)
	default:
		c.Mem(w.I32Load16U, 0, 0, 0)
		c.SIMD(w.I32x4Splat)
	}
	for ; cur < eb; cur *= 2 {
		op := w.VExtend[zSz(2*cur)]
		if !signed {
			op += 2
		}
		c.SIMD(op)
	}
	if !all {
		c.LocalGet(m)
		c.SIMD(w.V128And)
		c.Else()
		t.zeros()
		c.End()
	}
	t.zput(tr)
}

// zStore translates the contiguous stores of one register: ST1* and
// STNT1*, and STR.
func (t *wtr) zStore(inst uint32) bool {
	tr, rm, n, g := a64.Rd(inst), a64.Rm(inst), a64.Rn(inst), inst>>10&7
	msz, sz, op := inst>>23&3, inst>>21&3, inst>>13&7
	imm := int64(a64.Sextend(uint64(inst>>16&15), 4))
	mb := uint32(8) << msz
	eb := uint32(8) << sz
	switch op {
	case 0: // STR of a predicate
		return inst>>22&7 == 6 && t.zTransfer(inst, true)
	case 2, 7:
		switch {
		case op == 2 && inst>>22&7 == 6: // STR of a vector
			return t.zTransfer(inst, true)
		case op == 7 && inst>>20&1 != 0: // STNT1; ST2 to ST4 are the interpreter's
			if sz != 0 {
				return false
			}
			eb = mb
			t.zvaImm(n, imm*int64(zLanes(mb))<<msz)
		case sz < msz:
			return false
		case op == 7:
			t.zvaImm(n, imm*int64(zLanes(eb))<<msz)
		case rm == 31:
			return false
		default:
			t.zvaReg(n, rm, msz)
		}
	case 3: // STNT1 of scalar plus scalar
		if rm == 31 || sz != 0 {
			return false
		}
		eb = mb
		t.zvaReg(n, rm, msz)
	default: // the scatters
		return false
	}
	t.zstoreContig(tr, g, mb, eb)
	return true
}

// zstoreContig stores the active elements of eb bits of Zt, the low mb bits
// of each, at va.
func (t *wtr) zstoreContig(tr, g, mb, eb uint32) {
	c := &t.C
	if t.pNone(g, eb) {
		return
	}
	span := zLanes(eb) * int(mb/8)
	all := t.pAll(g, eb)
	var pl uint32
	if !all {
		pl = t.plocal(g, eb)
		c.LocalGet(pl)
		c.If(w.Void)
	}
	// What crosses into the next page: all of Zt as two copies, and the
	// rest the interpreter's.
	t.zcrosses(span)
	c.If(w.Void)
	if mb != eb {
		t.exitAt(t.i, wbHost)
	} else {
		if !all {
			c.LocalGet(pl)
			c.I32Const(int32(zPred(eb)))
			c.Op(w.I32Ne)
			c.If(w.Void)
			t.exitAt(t.i, wbHost)
			c.End()
		}
		t.zpages(span, w.Modify, func() { t.zslot(tr) })
	}
	c.Else()
	t.zstoreInPage(tr, pl, all, span, mb, eb)
	c.End()
	if !all {
		c.End()
	}
}

// zstoreInPage is zstoreContig's store of span bytes in one page; pl is
// the local of the predicate, if not all of it is active.
func (t *wtr) zstoreInPage(tr, pl uint32, all bool, span int, mb, eb uint32) {
	c := &t.C
	host := t.TmpI32()
	t.zlookup(span, w.Modify)
	c.LocalSet(host)
	if all {
		t.zstoreAll(tr, host, mb, eb)
		return
	}
	c.LocalGet(pl)
	c.I32Const(int32(zPred(eb)))
	c.Op(w.I32Eq)
	c.If(w.Void)
	t.zstoreAll(tr, host, mb, eb)
	c.Else()
	if mb == eb {
		// A run of bytes from the start, as WHILELO leaves: two stores
		// that overlap, of the bytes in Zt.
		nb := t.TmpI32()
		c.LocalGet(pl)
		c.Op(w.I32Popc)
		if eb > 8 {
			c.I32Const(int32(zSz(eb)))
			c.Op(w.I32Shl)
		}
		c.LocalSet(nb)
		c.LocalGet(pl)
		if eb > 8 {
			c.I32Const(int32(zFill(eb)))
			c.Op(w.I32Mul)
		}
		c.LocalGet(pl)
		if eb > 8 {
			c.I32Const(int32(zFill(eb)))
			c.Op(w.I32Mul)
		}
		c.I32Const(1)
		c.Op(w.I32Add, w.I32And, w.I32Eqz)
		c.If(w.Void)
		copyAt := func(size int, end bool) {
			c.LocalGet(host)
			if end {
				c.LocalGet(nb)
				c.Op(w.I32Add)
				c.I32Const(int32(size))
				c.Op(w.I32Sub)
			}
			c.LocalGet(lRegs)
			off := vOff(tr)
			if end {
				c.LocalGet(nb)
				c.Op(w.I32Add)
				off -= uint32(size)
			}
			c.Mem(loadOp(size, extZero), 0, 0, off)
			c.Mem(storeOp(size), 0, 0, 0)
		}
		for _, size := range []int{8, 4, 2} {
			if size < int(eb/8) {
				break
			}
			c.LocalGet(nb)
			c.I32Const(int32(size))
			c.Op(w.I32GeU)
			c.If(w.Void)
			copyAt(size, false)
			copyAt(size, true)
			c.Else()
		}
		copyAt(int(eb/8), false)
		for _, size := range []int{8, 4, 2} {
			if size < int(eb/8) {
				break
			}
			c.End()
		}
		c.Else()
		t.zstoreEach(tr, host, pl, mb, eb)
		c.End()
	} else {
		t.zstoreEach(tr, host, pl, mb, eb)
	}
	c.End()
}

// zstoreAll stores all the elements of eb bits of Zt, the low mb bits of
// each, at the address in the kernel's memory in local host.
func (t *wtr) zstoreAll(tr, host, mb, eb uint32) {
	c := &t.C
	c.LocalGet(host)
	if mb == eb {
		t.vget(tr)
		c.V128Store(0, 0)
		return
	}
	span := zLanes(eb) * int(mb/8)
	var lanes [16]byte
	for k := range span {
		lanes[k] = byte(k/int(mb/8)*int(eb/8) + k%int(mb/8))
	}
	t.vshuffle(tr, tr, lanes)
	switch span {
	case 8:
		c.SIMDLane(w.I64x2Extract, 0)
		c.Mem(w.I64Store, 0, 0, 0)
	case 4:
		c.SIMDLane(w.I32x4Extract, 0)
		c.Mem(w.I32Store, 0, 0, 0)
	default:
		c.SIMDLane(w.I16x8Extract, 0)
		c.Mem(w.I32Store16, 0, 0, 0)
	}
}

// zstoreEach stores the active elements of eb bits of Zt, of the
// predicate in local pl, one after another: the low mb bits of each.
func (t *wtr) zstoreEach(tr, host, pl, mb, eb uint32) {
	c := &t.C
	mm, k := t.TmpI32(), t.TmpI32()
	c.LocalGet(pl)
	c.LocalSet(mm)
	c.Loop(w.Void)
	c.LocalGet(mm)
	c.Op(w.I32Ctz)
	c.LocalSet(k)
	c.LocalGet(host)
	c.LocalGet(k)
	if sh := zSz(eb) - zSz(mb); sh > 0 {
		c.I32Const(int32(sh))
		c.Op(w.I32ShrU)
	}
	c.Op(w.I32Add)
	c.LocalGet(lRegs)
	c.LocalGet(k)
	c.Op(w.I32Add)
	c.Mem(loadOp(int(mb/8), extZero), 0, 0, vOff(tr))
	c.Mem(storeOp(int(mb/8)), 0, 0, 0)
	c.LocalGet(mm)
	c.LocalGet(mm)
	c.I32Const(1)
	c.Op(w.I32Sub, w.I32And)
	c.LocalTee(mm)
	c.BrIf(0)
	c.End()
}

// zTransfer translates LDR and STR of a vector and of a predicate.
func (t *wtr) zTransfer(inst uint32, store bool) bool {
	c := &t.C
	op := inst >> 13 & 7
	if op != 0 && op != 2 || op == 0 && inst>>4&1 != 0 {
		return false
	}
	size := 2
	if op == 2 {
		size = 16
	}
	t.zvaImm(a64.Rn(inst), int64(a64.Sextend(uint64(inst>>16&63<<3|inst>>10&7), 9))*int64(size))
	access := w.Peek
	if store {
		access = w.Modify
	}
	t.zlookup(size, access)
	switch {
	case op == 2 && store:
		t.vget(a64.Rd(inst))
		c.V128Store(0, 0)
	case op == 2:
		c.V128Load(0, 0)
		t.zput(a64.Rd(inst))
	case store:
		t.pget(inst & 15)
		c.Mem(w.I32Store16, 0, 0, 0)
	default:
		c.Mem(w.I32Load16U, 0, 0, 0)
		t.pput(inst & 15)
	}
	return true
}

// zGather32 translates of its group LDR and LD1R*; the gathers and the
// prefetches are the interpreter's.
func (t *wtr) zGather32(inst uint32) bool {
	msz, xs := inst>>23&3, inst>>22&1
	switch {
	case msz == 3 && xs == 0 && inst>>15&1 == 0:
		return t.zTransfer(inst, false)
	case xs == 1 && inst>>15&1 != 0:
		return t.zLoadReplicate(inst)
	}
	return false
}

// zLoadReplicate translates LD1R*: one element, in the active elements, if
// there are any.
func (t *wtr) zLoadReplicate(inst uint32) bool {
	c := &t.C
	mb, eb, signed := zdtype(inst>>21&12 | inst>>13&3)
	g, d := inst>>10&7, a64.Rd(inst)
	if t.pNone(g, eb) {
		t.zeros()
		t.zput(d)
		return true
	}
	t.zvaImm(a64.Rn(inst), int64(inst>>16&63)*int64(mb/8))
	all := t.pAll(g, eb)
	var m uint32
	if !all {
		m = t.pmaskLocal(g, eb)
		c.LocalGet(m)
		c.SIMD(w.V128AnyTrue)
		c.If(w.V128)
	}
	t.zlookup(int(mb/8), w.Peek)
	ext := extZero
	if signed {
		ext = extSign64
	}
	c.Mem(loadOp(int(mb/8), ext), 0, 0, 0)
	t.zsplat(eb)
	if !all {
		c.LocalGet(m)
		c.SIMD(w.V128And)
		c.Else()
		t.zeros()
		c.End()
	}
	t.zput(d)
	return true
}
