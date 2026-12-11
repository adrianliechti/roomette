package wasm

import (
	"github.com/adrianliechti/roomette/internal/a64"
	w "github.com/adrianliechti/roomette/internal/wasm"
)

// aligned leaves the block for the interpreter, which judges, if the address
// in va is not aligned to bytes.
func (t *wtr) aligned(bytes int) {
	if bytes == 1 {
		return
	}
	c := &t.C
	c.LocalGet(t.va)
	c.Op(w.I32WrapI64)
	c.I32Const(int32(bytes - 1))
	c.Op(w.I32And)
	c.If(w.Void)
	t.exitAt(t.i, wbHost)
	c.End()
}

// atomic translates the atomic memory operations of FEAT_LSE (LDADD, LDCLR,
// LDEOR, LDSET, the maxima and minima, and SWP) and LDAPR. The guest has
// one processor here, so an operation is a load and a store.
func (t *wtr) atomic(inst uint32) bool {
	c := &t.C
	bytes := 1 << (inst >> 30)
	o3, opc := inst>>15&1, inst>>12&7
	n, rs, rt := a64.Rn(inst), a64.Rm(inst), a64.Rd(inst)
	ldapr := o3 == 1 && opc == 4
	switch {
	case ldapr:
		if inst>>22&3 != 2 || rs != 31 || t.isa&a64.IsaLRCPC == 0 {
			return false
		}
	case t.isa&a64.IsaLSE == 0, o3 == 1 && opc != 0:
		return false
	}
	t.gsp(n)
	c.LocalSet(t.va)
	t.aligned(bytes)
	t.host(bytes, !ldapr)
	if ldapr {
		c.Mem(loadOp(bytes, extZero), 0, 0, 0)
		t.sx(rt)
		return true
	}
	c.LocalSet(t.h)
	c.LocalGet(t.h)
	c.Mem(loadOp(bytes, extZero), 0, 0, 0)
	c.LocalSet(t.t0)
	t.gx(rs)
	if bytes < 8 {
		c.I64Const(int64(1)<<(8*bytes) - 1)
		c.Op(w.I64And)
	}
	c.LocalSet(t.t1)
	c.LocalGet(t.h)
	// What goes to memory: Rs is t1, the old value t0.
	minMax := func(less byte, signed bool) {
		ext := func(l uint32) {
			c.LocalGet(l)
			if signed {
				switch bytes {
				case 1:
					c.Op(w.I64Extend8S)
				case 2:
					c.Op(w.I64Extend16S)
				case 4:
					c.Op(w.I64Extend32S)
				}
			}
		}
		// The greater (or the lesser) of the two.
		c.LocalGet(t.t1)
		c.LocalGet(t.t0)
		ext(t.t1)
		ext(t.t0)
		c.Op(less)
		c.Select()
	}
	switch {
	case o3 == 1: // SWP
		c.LocalGet(t.t1)
	case opc == 0: // LDADD
		c.LocalGet(t.t0)
		c.LocalGet(t.t1)
		c.Op(w.I64Add)
	case opc == 1: // LDCLR
		c.LocalGet(t.t0)
		c.LocalGet(t.t1)
		c.I64Const(-1)
		c.Op(w.I64Xor, w.I64And)
	case opc == 2: // LDEOR
		c.LocalGet(t.t0)
		c.LocalGet(t.t1)
		c.Op(w.I64Xor)
	case opc == 3: // LDSET
		c.LocalGet(t.t0)
		c.LocalGet(t.t1)
		c.Op(w.I64Or)
	case opc == 4: // LDSMAX
		minMax(w.I64GtS, true)
	case opc == 5: // LDSMIN
		minMax(w.I64LtS, true)
	case opc == 6: // LDUMAX
		minMax(w.I64GtU, false)
	default: // LDUMIN
		minMax(w.I64LtU, false)
	}
	c.Mem(storeOp(bytes), 0, 0, 0)
	c.LocalGet(t.t0)
	t.sx(rt)
	return true
}

// compareSwap translates CAS: if the bytes at the address in va equal Rs, Rt
// goes there; Rs gets what was there. The page has to allow a write either
// way.
func (t *wtr) compareSwap(bytes int, rs, rt uint32) {
	c := &t.C
	t.aligned(bytes)
	// Rt is read first: a register is loaded the first time it is read,
	// which must not be on only one of the paths.
	t.gx(rt)
	c.LocalSet(t.t1)
	t.host(bytes, true)
	c.LocalSet(t.h)
	c.LocalGet(t.h)
	c.Mem(loadOp(bytes, extZero), 0, 0, 0)
	c.LocalTee(t.t0)
	t.gx(rs)
	if bytes < 8 {
		c.I64Const(int64(1)<<(8*bytes) - 1)
		c.Op(w.I64And)
	}
	c.Op(w.I64Eq)
	c.If(w.Void)
	c.LocalGet(t.h)
	c.LocalGet(t.t1)
	c.Mem(storeOp(bytes), 0, 0, 0)
	c.End()
	c.LocalGet(t.t0)
	t.sx(rs)
}

// exclusivePair translates LDXP and STXP, and their acquire and release
// forms, of two registers of el bytes, as exclusive2 runs them.
func (t *wtr) exclusivePair(el int, load bool, r, r2, status uint32) {
	c := &t.C
	total := 2 * el
	t.aligned(total)
	key := int64(a64.ExclKey(0, uint8(total)))
	if total == 16 {
		key = 4 << 60
	}
	setMonitor := func(v func()) {
		c.I32Const(0)
		v()
		c.Mem(w.I64Store, 1, 3, w.MonitorAt)
	}
	none := func() { c.I64Const(-1) }
	if load {
		t.host(total, false)
		c.LocalSet(t.h)
		c.LocalGet(t.h)
		c.Mem(loadOp(el, extZero), 0, 0, 0)
		c.LocalSet(t.t0)
		c.LocalGet(t.h)
		c.Mem(loadOp(el, extZero), 0, 0, uint32(el))
		c.LocalSet(t.t1)
		setMonitor(func() {
			c.LocalGet(t.va)
			c.I64Const(key)
			c.Op(w.I64Or)
		})
		c.LocalGet(t.t0)
		t.sx(r)
		c.LocalGet(t.t1)
		t.sx(r2)
		return
	}
	// The registers first: a register is loaded the first time it is read,
	// which must not be on only one of the paths.
	t.gx(r)
	c.LocalSet(t.t0)
	t.gx(r2)
	c.LocalSet(t.t1)
	t.monitorHolds(key)
	t.host(total, true)
	c.LocalSet(t.h)
	c.LocalGet(t.h)
	c.LocalGet(t.t0)
	c.Mem(storeOp(el), 0, 0, 0)
	c.LocalGet(t.h)
	c.LocalGet(t.t1)
	c.Mem(storeOp(el), 0, 0, uint32(el))
	setMonitor(none)
	c.I64Const(0)
	t.sx(status)
}

// monitorHolds leaves the block for the interpreter unless the monitor
// holds the key of the store exclusive at va, whose size is in key. A key
// that differs is the interpreter's to judge: the monitor was cleared, and
// the store fails there, or the address is tagged, and the interpreter's
// key is that of the address without its tag.
func (t *wtr) monitorHolds(key int64) {
	c := &t.C
	c.I32Const(0)
	c.Mem(w.I64Load, 1, 3, w.MonitorAt)
	c.LocalGet(t.va)
	c.I64Const(key)
	c.Op(w.I64Or, w.I64Ne)
	c.If(w.Void)
	t.exitAt(t.i, wbHost)
	c.End()
}

// compareSwapPair translates CASP: the pair Rs, Rs+1 against the two
// elements of el bytes at the address in va; if they are equal, Rt, Rt+1
// go there. Rs, Rs+1 get what was there.
func (t *wtr) compareSwapPair(el int, rs, rt uint32) {
	c := &t.C
	t.aligned(2 * el)
	vals := [4]uint32{t.t0, t.t1, t.t2, t.t3} // Rt, Rt+1, Rs, Rs+1
	for k, reg := range [4]uint32{rt, rt + 1, rs, rs + 1} {
		t.gx(reg)
		c.LocalSet(vals[k])
	}
	t.host(2*el, true)
	c.LocalSet(t.h)
	old := [2]uint32{t.base, t.va} // the address is in h now
	for k := range old {
		c.LocalGet(t.h)
		c.Mem(loadOp(el, extZero), 0, 0, uint32(k*el))
		c.LocalSet(old[k])
	}
	for k := range old {
		c.LocalGet(old[k])
		c.LocalGet(vals[2+k])
		if el < 8 {
			c.I64Const(int64(1)<<(8*el) - 1)
			c.Op(w.I64And)
		}
		c.Op(w.I64Eq)
	}
	c.Op(w.I32And)
	c.If(w.Void)
	for k := range old {
		c.LocalGet(t.h)
		c.LocalGet(vals[k])
		c.Mem(storeOp(el), 0, 0, uint32(k*el))
	}
	c.End()
	c.LocalGet(old[0])
	t.sx(rs)
	c.LocalGet(old[1])
	t.sx(rs + 1)
}
