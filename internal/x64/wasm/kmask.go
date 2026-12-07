package wasm

import (
	w "github.com/adrianliechti/roomette/internal/wasm"
	"github.com/adrianliechti/roomette/internal/x64"
	x "golang.org/x/arch/x86/x86asm"
)

// The VEX instructions of the opmask registers, as the interpreter's
// opmask runs them, on the block's registers that are K0 to K7: of a
// register, one of B, W, D or Q takes the low 8, 16, 32 or 64 bits, and
// writes them and zeros above them. KORTEST and KTEST set the arithmetic
// flags in fl, all of them, as the loops of string functions test them.

var opmaskOps = []x.Op{
	x.KMOVB, x.KMOVW, x.KMOVD, x.KMOVQ, x.KANDB, x.KANDW, x.KANDD, x.KANDQ, x.KANDNB, x.KANDNW, x.KANDND, x.KANDNQ,
	x.KORB, x.KORW, x.KORD, x.KORQ, x.KXORB, x.KXORW, x.KXORD, x.KXORQ, x.KXNORB, x.KXNORW, x.KXNORD, x.KXNORQ,
	x.KADDB, x.KADDW, x.KADDD, x.KADDQ, x.KNOTB, x.KNOTW, x.KNOTD, x.KNOTQ, x.KUNPCKBW, x.KUNPCKWD, x.KUNPCKDQ,
	x.KSHIFTLB, x.KSHIFTLW, x.KSHIFTLD, x.KSHIFTLQ, x.KSHIFTRB, x.KSHIFTRW, x.KSHIFTRD, x.KSHIFTRQ,
	x.KORTESTB, x.KORTESTW, x.KORTESTD, x.KORTESTQ, x.KTESTB, x.KTESTW, x.KTESTD, x.KTESTQ,
}

func init() {
	on((*xwtr).opmask, opmaskOps...)
}

// opmask translates a VEX instruction of the opmask registers, which the
// guest may run only if it offers it and XCR0 enables the state of
// AVX-512: otherwise the interpreter says.
func (t *xwtr) opmask() bool {
	c := &t.C
	i := &t.inst
	if t.cpu == nil || !x64.IsOpmask(i) || !t.cpu.VEXEnabled(i) {
		return false
	}
	a := i.Args
	name := i.Op.String()
	width := map[byte]int{'B': 8, 'W': 16, 'D': 32, 'Q': 64}[name[len(name)-1]]
	m := int64(-1)
	if width < 64 {
		m = int64(1)<<width - 1
	}
	and := func() {
		if width < 64 {
			c.I64Const(m)
			c.Op(w.I64And)
		}
	}
	// k makes operand arg ready to be pushed: an opmask register, a general
	// one or memory, which it looks up.
	k := func(arg x.Arg) (func(), bool) {
		if n, isK := kreg(arg); isK {
			return func() { t.Get(xrK + n) }, true
		}
		switch v := arg.(type) {
		case x.Reg:
			if _, n, _ := x64.RegInfo(v); n == 0 {
				return nil, false
			}
			return func() { t.readReg(v) }, true
		case x.Mem:
			if !t.address(v, true) {
				return nil, false
			}
			t.lookupSplit(width/8, w.Load, t.splits(v, width/8))
			h := t.Tmp(w.I32)
			c.LocalGet(t.h)
			c.LocalSet(h)
			return func() { c.LocalGet(h); c.Mem(xload(width/8), 0, 0, 0) }, true
		}
		return nil, false
	}
	t.avx512State()
	var l, r func()
	ok := true
	switch i.Op {
	case x.KMOVB, x.KMOVW, x.KMOVD, x.KMOVQ:
		if _, isK := kreg(a[0]); isK {
			l, ok = k(a[1])
			break
		}
		s, isK := kreg(a[1])
		if !isK {
			return false
		}
		switch v := a[0].(type) {
		case x.Mem:
			if !t.address(v, true) {
				return false
			}
			t.lookupSplit(width/8, w.Store, t.splits(v, width/8))
			t.storeH(width/8, func() { t.Get(xrK + s) })
			return true
		case x.Reg:
			return t.writeReg(v, func() { t.Get(xrK + s); and() })
		}
		return false
	case x.KNOTB, x.KNOTW, x.KNOTD, x.KNOTQ, x.KSHIFTLB, x.KSHIFTLW, x.KSHIFTLD, x.KSHIFTLQ,
		x.KSHIFTRB, x.KSHIFTRW, x.KSHIFTRD, x.KSHIFTRQ:
		l, ok = k(a[1])
	case x.KORTESTB, x.KORTESTW, x.KORTESTD, x.KORTESTQ, x.KTESTB, x.KTESTW, x.KTESTD, x.KTESTQ:
		if l, ok = k(a[0]); ok {
			r, ok = k(a[1])
		}
	default:
		if l, ok = k(a[1]); ok {
			r, ok = k(a[2])
		}
	}
	if !ok {
		return false
	}
	set := func(v func()) bool {
		n, isK := kreg(a[0])
		if !isK {
			return false
		}
		v()
		and()
		t.Set(xrK + n)
		return true
	}
	switch i.Op {
	case x.KMOVB, x.KMOVW, x.KMOVD, x.KMOVQ:
		return set(l)
	case x.KANDB, x.KANDW, x.KANDD, x.KANDQ:
		return set(func() { l(); r(); c.Op(w.I64And) })
	case x.KANDNB, x.KANDNW, x.KANDND, x.KANDNQ:
		return set(func() { l(); c.I64Const(-1); c.Op(w.I64Xor); r(); c.Op(w.I64And) })
	case x.KORB, x.KORW, x.KORD, x.KORQ:
		return set(func() { l(); r(); c.Op(w.I64Or) })
	case x.KXORB, x.KXORW, x.KXORD, x.KXORQ:
		return set(func() { l(); r(); c.Op(w.I64Xor) })
	case x.KXNORB, x.KXNORW, x.KXNORD, x.KXNORQ:
		return set(func() { l(); r(); c.Op(w.I64Xor); c.I64Const(-1); c.Op(w.I64Xor) })
	case x.KADDB, x.KADDW, x.KADDD, x.KADDQ:
		return set(func() { l(); r(); c.Op(w.I64Add) })
	case x.KNOTB, x.KNOTW, x.KNOTD, x.KNOTQ:
		return set(func() { l(); c.I64Const(-1); c.Op(w.I64Xor) })
	case x.KUNPCKBW, x.KUNPCKWD, x.KUNPCKDQ:
		half := width / 2
		low := int64(1)<<half - 1
		return set(func() {
			l()
			c.I64Const(low)
			c.Op(w.I64And)
			c.I64Const(int64(half))
			c.Op(w.I64Shl)
			r()
			c.I64Const(low)
			c.Op(w.I64And, w.I64Or)
		})
	case x.KSHIFTLB, x.KSHIFTLW, x.KSHIFTLD, x.KSHIFTLQ, x.KSHIFTRB, x.KSHIFTRW, x.KSHIFTRD, x.KSHIFTRQ:
		count, isImm := a[2].(x.Imm)
		if !isImm {
			return false
		}
		return set(func() {
			if int(count) >= width {
				c.I64Const(0)
				return
			}
			l()
			and()
			c.I64Const(int64(count))
			if name[6] == 'L' {
				c.Op(w.I64Shl)
			} else {
				c.Op(w.I64ShrU)
			}
		})
	}
	// KORTEST: ZF if the OR is zero, CF if all ones. KTEST: ZF if the AND
	// is zero, CF if the second has no bit that the first has not.
	v := t.Tmp(w.I64)
	l()
	and()
	if i.Op == x.KTESTB || i.Op == x.KTESTW || i.Op == x.KTESTD || i.Op == x.KTESTQ {
		u := t.Tmp(w.I64)
		c.LocalTee(u)
		r()
		c.Op(w.I64And)
		c.Op(w.I64Eqz, w.I64ExtendI32U)
		c.I64Const(6)
		c.Op(w.I64Shl)
		c.LocalGet(u)
		c.I64Const(-1)
		c.Op(w.I64Xor)
		r()
		c.Op(w.I64And)
		and()
		c.Op(w.I64Eqz, w.I64ExtendI32U, w.I64Or)
	} else {
		r()
		c.Op(w.I64Or)
		and()
		c.LocalTee(v)
		c.Op(w.I64Eqz, w.I64ExtendI32U)
		c.I64Const(6)
		c.Op(w.I64Shl)
		c.LocalGet(v)
		c.I64Const(m)
		c.Op(w.I64Eq, w.I64ExtendI32U, w.I64Or)
	}
	c.LocalSet(t.fl)
	t.fk, t.fdirty = xfLocal, true
	return true
}
