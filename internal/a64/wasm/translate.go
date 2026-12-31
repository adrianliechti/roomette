// Package wasm translates AArch64 guest code to WebAssembly, a block at a
// time, for the JIT of internal/wasm in a browser. What it knows of the
// architecture is the interpreter's (internal/a64), which also runs what the
// translator leaves.
package wasm

import (
	"encoding/binary"
	"sync"

	"github.com/adrianliechti/roomette/internal/a64"
	w "github.com/adrianliechti/roomette/internal/wasm"
)

// The translator to WebAssembly makes a function of each block of guest
// code (w.Func). It reaches guest memory through the runtime's table
// of pages, and asks the runtime's fill to look at the page tables when the
// table does not have a page.
//
// A function keeps the guest registers that it uses in locals, and writes
// those it changed back where it leaves. The flags of the last instruction
// that set them are kept as its operands, and become NZCV only where
// something needs them as such: a condition after a compare is a compare.

// Results of a block's function.
const (
	wbContinue = w.ResultContinue
	wbHost     = w.ResultHost
	wbSyscall  = w.ResultSyscall
	wbShort    = w.ResultShort
)

// wjMaxBlock is the most instructions in a block.
const wjMaxBlock = 64

// How the translator has the flags.
const (
	fkMem   = iota // in kw_regs
	fkLocal        // as NZCV in the local nz
	fkSub          // those of fa - fb, of fw bits
	fkAdd          // those of fa + fb
	fkLogic        // those of the result fr: N and Z, C and V clear
)

// Parameters of a block's function.
const (
	lRegs = w.LRegs
	lPage = w.LPage
)

// A wtr translates a block: it is a w.Block, whose registers are X0
// to X30 and SP (31), with the flags and the instructions of AArch64.
type wtr struct {
	w.Block

	// How the translator has the flags: kind fk, of an operation of fw
	// bits; fdirty says that nz, which has them for fkLocal, differs from
	// kw_regs.
	fk     uint8
	fw     uint32
	fdirty bool

	fa, fb, fr, fs, va, base, t0, t1, t2, t3 uint32 // i64
	nz, fz, ft, h, u0                        uint32 // i32

	page []byte // the page's code
	off  uint64 // where in the page the block starts
	i    int    // the instruction being translated, counted from the block's first
	fill uint32
	isa  uint64

	// addr has where in the page each instruction of the block is, and the
	// one after the last: a branch ahead in the page that is always taken
	// goes on at its target (follow), in the same block.
	addr   []int64
	follow int64 // where the next instruction is, if not after this one
	end    int64 // the end of the bytes that the block was made from

	half bool // the numbers of the instruction are of half precision (half.go)

	// fpcrClear has the bits of FPCR that an instruction before found
	// clear, in code that every later one runs after (fbeginWith): a
	// block's code is a trace that its side exits leave and that a loop
	// enters again at its start, and only an MSR changes FPCR in it.
	fpcrClear int32

	feat w.Features // what the host's WebAssembly does beyond the rest
	// exactFMA has fused multiply-adds made by arithmetic alone, where the
	// host's are taken already (fmlaFused).
	exactFMA bool

	// What the block knows of SVE's predicates (sve.go), the locals of the
	// masks it made of them, and the depth of the code where the
	// instruction being translated starts.
	sv     sveState
	pmloc  []uint32
	depth0 int
}

// wArch is AArch64 for a w.Block.
var wArch = func() *w.Arch {
	a := &w.Arch{PC: a64.RegPC, Align: 4, KindBits: 3}
	for n := range a.RegOff {
		a.RegOff[n] = regOff(n)
	}
	return a
}()

// wtrs are translators to use again: their buffers are most of what
// translating allocates, which the collector of Go in WebAssembly feels.
var wtrs = sync.Pool{New: func() any { return new(wtr) }}

func newWtr(page []byte, off uint64, isa uint64, fill uint32, feat w.Features) *wtr {
	t := wtrs.Get().(*wtr)
	t.Arch, t.Flags = wArch, t
	t.Reset()
	t.fk, t.fw, t.fdirty, t.half, t.fpcrClear = 0, 0, false, false, 0
	t.page, t.off, t.i, t.fill, t.isa, t.feat, t.exactFMA = page, off, 0, fill, isa, feat, false
	t.addr, t.follow, t.end = append(t.addr[:0], int64(off)), -1, 0
	t.sv, t.pmloc = sveState{}, t.pmloc[:0]
	for _, l := range []*uint32{&t.fa, &t.fb, &t.fr, &t.fs, &t.va, &t.base, &t.t0, &t.t1, &t.t2, &t.t3} {
		*l = t.Local(w.I64)
	}
	for _, l := range []*uint32{&t.nz, &t.fz, &t.ft, &t.E, &t.h, &t.u0} {
		*l = t.Local(w.I32)
	}
	t.XPC, t.XCode, t.XRefund, t.XFK = t.Local(w.I64), t.Local(w.I32), t.Local(w.I64), t.Local(w.I32)
	t.XK = t.Local(w.I32)
	return t
}

// free gives the translator back, for another block.
func (t *wtr) free() {
	t.page = nil
	wtrs.Put(t)
}

// A snapshot is what the translator knew before an instruction, to forget
// what it began of one that it then could not translate.
type wsnap struct {
	w.Snap
	fk        uint8
	fw        uint32
	fdirty    bool
	sv        sveState
	fpcrClear int32
}

func (t *wtr) save() wsnap { return wsnap{t.Save(), t.fk, t.fw, t.fdirty, t.sv, t.fpcrClear} }

func (t *wtr) restore(s wsnap) {
	t.Restore(s.Snap)
	t.fk, t.fw, t.fdirty, t.sv, t.fpcrClear = s.fk, s.fw, s.fdirty, s.sv, s.fpcrClear
}

func regOff(n int) uint32 {
	if n == 31 {
		return a64.RegSP
	}
	return uint32(8 * n)
}

// gx pushes X register r, with 31 the zero register; gsp with 31 SP.
func (t *wtr) gx(r uint32) {
	if r == 31 {
		t.C.I64Const(0)
		return
	}
	t.Get(int(r))
}

func (t *wtr) gsp(r uint32) { t.Get(int(r)) }

// gw pushes W register r as an i32.
func (t *wtr) gw(r uint32) {
	if r == 31 {
		t.C.I32Const(0)
		return
	}
	t.Get(int(r))
	t.C.Op(w.I32WrapI64)
}

// sx pops into X register r, with 31 the zero register; ssp with 31 SP.
func (t *wtr) sx(r uint32) {
	if r == 31 {
		t.C.Drop()
		return
	}
	t.Set(int(r))
}

func (t *wtr) ssp(r uint32) { t.Set(int(r)) }

// trunc makes the i64 on the stack a W value if sf is 0.
func (t *wtr) trunc(sf uint32) {
	if sf == 0 {
		t.C.Op(w.I32WrapI64, w.I64ExtendI32U)
	}
}

func (t *wtr) pushPC(k int, d int64) {
	t.C.LocalGet(lPage)
	t.C.I64Const(t.addr[k] + d)
	t.C.Op(w.I64Add)
}

// here is where in the page the instruction being translated is.
func (t *wtr) here() int64 { return t.addr[t.i] }

// goOn has the block go on at the target of a branch d bytes ahead that
// is always taken, if that is ahead in the same page and not too far: it
// reports whether it does.
func (t *wtr) goOn(d int64) bool {
	to := t.here() + d
	if !optFollow || d <= 0 || to >= 4096 || t.i+1 >= wjMaxBlock {
		return false
	}
	t.follow = to
	return true
}

// Exits are the w.Block's: the flags that they leave are of these
// kinds.

// FlagKind says how an exit leaves the flags: 0 as they are in kw_regs,
// 1 in nz, and from 2 on lazily as fk and fw say.
func (t *wtr) FlagKind() uint32 {
	switch {
	case t.fk == fkMem || t.fk == fkLocal && !t.fdirty:
		return 0
	case t.fk == fkLocal:
		return 1
	}
	k := 2 * (t.fk - fkSub + 1)
	if t.fw == 32 {
		k++
	}
	return uint32(k)
}

// StoreFlags writes the flags that an exit left as kind k to kw_regs.
func (t *wtr) StoreFlags(k uint32) {
	c := &t.C
	c.LocalGet(lRegs)
	t.fk, t.fw = fkLocal, 64
	if k >= 2 {
		t.fk = uint8(fkSub + (k-2)/2)
		if k&1 != 0 {
			t.fw = 32
		}
	}
	t.nzcv()
	c.Mem(w.I32Store, 0, 2, a64.RegNZCV)
}

// EnterLoop has a loop start with the flags in nz.
func (t *wtr) EnterLoop(c *w.Code) {
	c.LocalGet(lRegs)
	c.Mem(w.I32Load, 0, 2, a64.RegNZCV)
	c.LocalSet(t.nz)
}

// exitAt leaves the block for instruction k of it, with result code.
func (t *wtr) exitAt(k int, code int32) { t.ExitIn(k, t.addr[k], code) }

// target notes a branch to d bytes from the instruction.
func (t *wtr) target(d int64) { t.Target(t.here() + d) }

// side leaves the block for the branch d bytes ahead if the i32 on the
// stack is not zero.
func (t *wtr) side(d int64) (ok, end bool) {
	t.C.If(w.Void)
	if !t.again(d) {
		t.ExitIn(t.i+1, t.here()+d, wbContinue)
	}
	t.C.End()
	t.target(d)
	if t.here()+d == int64(t.off) {
		// A branch back to the start ends the block, which is then a
		// loop of WebAssembly: one time round is the block.
		t.ExitIn(-1, t.addr[t.i]+4, wbContinue)
		t.target(4)
		return true, true
	}
	return true, false
}

// again branches to the block's start, for a branch d bytes ahead that
// goes there, if the block is translated as a loop.
func (t *wtr) again(d int64) bool {
	if t.here()+d != int64(t.off) {
		return false
	}
	t.SelfLoop = true
	if !t.Loop {
		return false
	}
	// The loop starts with the flags in nz.
	if t.fk != fkLocal {
		t.nzcv()
		t.C.LocalSet(t.nz)
	}
	t.Again()
	return true
}

// Flags.

// nzcv pushes the flags as kw_regs has them, without changing how the
// translator has them.
func (t *wtr) nzcv() {
	c := &t.C
	switch t.fk {
	case fkMem:
		c.LocalGet(lRegs)
		c.Mem(w.I32Load, 0, 2, a64.RegNZCV)
	case fkLocal:
		c.LocalGet(t.nz)
	case fkLogic:
		if t.fw == 64 {
			c.LocalGet(t.fr)
			c.I64Const(63)
			c.Op(w.I64ShrU, w.I32WrapI64)
			c.I32Const(31)
			c.Op(w.I32Shl)
			c.LocalGet(t.fr)
			c.Op(w.I64Eqz)
		} else {
			c.LocalGet(t.fr)
			c.Op(w.I32WrapI64)
			c.I32Const(-1 << 31)
			c.Op(w.I32And)
			c.LocalGet(t.fr)
			c.Op(w.I64Eqz)
		}
		c.I32Const(30)
		c.Op(w.I32Shl, w.I32Or)
	default:
		t.arith(t.fk == fkSub)
	}
}

// arith pushes NZCV of fa - fb (sub) or fa + fb, of fw bits.
func (t *wtr) arith(sub bool) {
	c := &t.C
	if t.fw == 64 {
		c.LocalGet(t.fa)
		c.LocalGet(t.fb)
		if sub {
			c.Op(w.I64Sub)
		} else {
			c.Op(w.I64Add)
		}
		c.LocalSet(t.fs)
		// N
		c.LocalGet(t.fs)
		c.I64Const(63)
		c.Op(w.I64ShrU, w.I32WrapI64)
		c.I32Const(31)
		c.Op(w.I32Shl)
		// Z
		c.LocalGet(t.fs)
		c.Op(w.I64Eqz)
		c.I32Const(30)
		c.Op(w.I32Shl, w.I32Or)
		// C
		if sub {
			c.LocalGet(t.fa)
			c.LocalGet(t.fb)
			c.Op(w.I64GeU)
		} else {
			c.LocalGet(t.fs)
			c.LocalGet(t.fa)
			c.Op(w.I64LtU)
		}
		c.I32Const(29)
		c.Op(w.I32Shl, w.I32Or)
		// V: sub (a^b)&(a^r), add (a^r)&(b^r)
		c.LocalGet(t.fa)
		if sub {
			c.LocalGet(t.fb)
		} else {
			c.LocalGet(t.fs)
		}
		c.Op(w.I64Xor)
		if sub {
			c.LocalGet(t.fa)
		} else {
			c.LocalGet(t.fb)
		}
		c.LocalGet(t.fs)
		c.Op(w.I64Xor, w.I64And)
		c.I64Const(63)
		c.Op(w.I64ShrU, w.I32WrapI64)
		c.I32Const(28)
		c.Op(w.I32Shl, w.I32Or)
		return
	}
	// 32 bits: the operands are zero-extended in fa and fb.
	c.LocalGet(t.fa)
	c.Op(w.I32WrapI64)
	c.LocalGet(t.fb)
	c.Op(w.I32WrapI64)
	if sub {
		c.Op(w.I32Sub)
	} else {
		c.Op(w.I32Add)
	}
	c.LocalTee(t.ft)
	c.I32Const(-1 << 31)
	c.Op(w.I32And)
	c.LocalGet(t.ft)
	c.Op(w.I32Eqz)
	c.I32Const(30)
	c.Op(w.I32Shl, w.I32Or)
	if sub {
		c.LocalGet(t.fa)
		c.LocalGet(t.fb)
		c.Op(w.I64GeU)
	} else {
		c.LocalGet(t.ft)
		c.LocalGet(t.fa)
		c.Op(w.I32WrapI64)
		c.Op(w.I32LtU)
	}
	c.I32Const(29)
	c.Op(w.I32Shl, w.I32Or)
	// V: sub (a^b)&(a^r), add (a^r)&(b^r)
	c.LocalGet(t.fa)
	c.Op(w.I32WrapI64)
	if sub {
		c.LocalGet(t.fb)
		c.Op(w.I32WrapI64)
	} else {
		c.LocalGet(t.ft)
	}
	c.Op(w.I32Xor)
	if sub {
		c.LocalGet(t.fa)
		c.Op(w.I32WrapI64)
	} else {
		c.LocalGet(t.fb)
		c.Op(w.I32WrapI64)
	}
	c.LocalGet(t.ft)
	c.Op(w.I32Xor, w.I32And)
	c.I32Const(-1 << 31)
	c.Op(w.I32And)
	c.I32Const(3)
	c.Op(w.I32ShrU, w.I32Or)
}

// materialize makes the translator have the flags in nz.
func (t *wtr) materialize() {
	switch t.fk {
	case fkLocal:
		return
	case fkMem:
		t.nzcv()
		t.C.LocalSet(t.nz)
		t.fk, t.fdirty = fkLocal, false
	default:
		t.nzcv()
		t.C.LocalSet(t.nz)
		t.fk, t.fdirty = fkLocal, true
	}
}

// setFlags pops NZCV into the flags.
func (t *wtr) setFlags() {
	t.C.LocalSet(t.nz)
	t.fk, t.fdirty = fkLocal, true
}

// cond pushes an i32 that is not zero if condition cc holds.
func (t *wtr) cond(cc uint32) {
	c := &t.C
	if cc >= 14 {
		c.I32Const(1)
		return
	}
	w64 := t.fw == 64
	ops := func(a, b uint32) {
		c.LocalGet(a)
		if !w64 {
			c.Op(w.I32WrapI64)
		}
		c.LocalGet(b)
		if !w64 {
			c.Op(w.I32WrapI64)
		}
	}
	pick := func(op64, op32 byte) {
		if w64 {
			c.Op(op64)
		} else {
			c.Op(op32)
		}
	}
	// sign pushes whether the value that v pushes is negative.
	sign := func(v func()) {
		v()
		if w64 {
			c.I64Const(0)
			c.Op(w.I64LtS)
		} else {
			c.I32Const(0)
			c.Op(w.I32LtS)
		}
	}
	switch t.fk {
	case fkSub:
		cmp := [14][2]byte{
			{w.I64Eq, w.I32Eq}, {w.I64Ne, w.I32Ne},
			{w.I64GeU, w.I32GeU}, {w.I64LtU, w.I32LtU},
			{}, {}, {}, {},
			{w.I64GtU, w.I32GtU}, {w.I64LeU, w.I32LeU},
			{w.I64GeS, w.I32GeS}, {w.I64LtS, w.I32LtS},
			{w.I64GtS, w.I32GtS}, {w.I64LeS, w.I32LeS},
		}
		switch cc {
		case 4, 5: // MI, PL
			sign(func() { ops(t.fa, t.fb); pick(w.I64Sub, w.I32Sub) })
			if cc == 5 {
				c.Op(w.I32Eqz)
			}
			return
		case 6, 7:
		default:
			ops(t.fa, t.fb)
			pick(cmp[cc][0], cmp[cc][1])
			return
		}
	case fkAdd:
		switch cc {
		case 0, 1: // EQ, NE
			ops(t.fa, t.fb)
			pick(w.I64Add, w.I32Add)
			pick(w.I64Eqz, w.I32Eqz)
			if cc == 1 {
				c.Op(w.I32Eqz)
			}
			return
		case 4, 5:
			sign(func() { ops(t.fa, t.fb); pick(w.I64Add, w.I32Add) })
			if cc == 5 {
				c.Op(w.I32Eqz)
			}
			return
		}
	case fkLogic:
		r := func() {
			c.LocalGet(t.fr)
			if !w64 {
				c.Op(w.I32WrapI64)
			}
		}
		zero := func() {
			if w64 {
				c.I64Const(0)
			} else {
				c.I32Const(0)
			}
		}
		switch cc {
		case 0, 1:
			c.LocalGet(t.fr)
			c.Op(w.I64Eqz)
			if cc == 1 {
				c.Op(w.I32Eqz)
			}
		case 2, 6, 8: // CS, VS, HI
			c.I32Const(0)
		case 3, 7, 9: // CC, VC, LS
			c.I32Const(1)
		case 4, 11: // MI, LT
			r()
			zero()
			pick(w.I64LtS, w.I32LtS)
		case 5, 10: // PL, GE
			r()
			zero()
			pick(w.I64GeS, w.I32GeS)
		case 12: // GT
			r()
			zero()
			pick(w.I64GtS, w.I32GtS)
		case 13: // LE
			r()
			zero()
			pick(w.I64LeS, w.I32LeS)
		}
		return
	}
	// From NZCV.
	if t.fk == fkLocal || t.fk == fkMem {
		t.materialize()
		t.flagCond(t.nz, cc)
		return
	}
	t.nzcv()
	c.LocalSet(t.fz)
	t.flagCond(t.fz, cc)
}

// flagCond pushes whether cc holds for the NZCV in local f.
func (t *wtr) flagCond(f uint32, cc uint32) {
	c := &t.C
	bitAt := func(n int32) {
		c.LocalGet(f)
		c.I32Const(n)
		c.Op(w.I32ShrU)
		c.I32Const(1)
		c.Op(w.I32And)
	}
	nv := func() { // N ^ V, in bit 0
		c.LocalGet(f)
		c.I32Const(31)
		c.Op(w.I32ShrU)
		c.LocalGet(f)
		c.I32Const(28)
		c.Op(w.I32ShrU, w.I32Xor)
		c.I32Const(1)
		c.Op(w.I32And)
	}
	switch cc >> 1 {
	case 0:
		bitAt(30)
	case 1:
		bitAt(29)
	case 2:
		bitAt(31)
	case 3:
		bitAt(28)
	case 4: // C and not Z
		c.LocalGet(f)
		c.I32Const(0x60000000)
		c.Op(w.I32And)
		c.I32Const(0x20000000)
		c.Op(w.I32Eq)
	case 5: // N == V
		nv()
		c.Op(w.I32Eqz)
	case 6: // not Z and N == V
		nv()
		bitAt(30)
		c.Op(w.I32Or, w.I32Eqz)
	}
	if cc&1 != 0 {
		c.Op(w.I32Eqz)
	}
}

// carry pushes C as an i64 of 0 or 1.
func (t *wtr) carry() {
	t.cond(2)
	t.C.I32Const(0)
	t.C.Op(w.I32Ne, w.I64ExtendI32U)
}

// body translates the block's instructions and returns how many it has.
// Its code is in the block that exits leave.
func (t *wtr) body() int {
	if t.Loop {
		// The flags are in nz, and written back wherever the block leaves.
		t.fk, t.fdirty = fkLocal, true
	}
	t.Begin(int64(t.off), t.t0)
	at := int64(t.off)
	for k := 0; ; k++ {
		t.addr = append(t.addr[:k], at)
		if at >= 4096 || k == wjMaxBlock {
			t.ExitIn(-1, t.addr[k], wbContinue)
			return k
		}
		inst := binary.LittleEndian.Uint32(t.page[at:])
		s := t.save()
		t.i, t.follow, t.depth0 = k, -1, t.C.Depth()
		ok, end := t.one(inst)
		if !ok {
			t.restore(s)
			t.ExitIn(-1, t.addr[k], wbHost)
			return k
		}
		t.end = max(t.end, at+4)
		if end {
			return k + 1
		}
		if at += 4; t.follow >= 0 {
			at = t.follow
		}
	}
}

// one translates an instruction. ok is false if it cannot, and end says that
// the instruction ends the block.
func (t *wtr) one(inst uint32) (ok, end bool) {
	switch op0 := inst >> 25 & 15; {
	case op0&14 == 8:
		return t.dpImm(inst), false
	case op0&14 == 10:
		return t.branchSys(inst)
	case op0&5 == 4:
		return t.mem(inst), false
	case op0&7 == 5:
		return t.dpReg(inst), false
	case op0&7 == 7:
		return t.simd(inst), false
	case op0 == 2:
		return t.isa&a64.IsaSVE != 0 && t.sve(inst), false
	}
	return false, false
}

func (t *wtr) addSub(inst, sf uint32, x, y func(), sp bool) {
	c := &t.C
	sub, setf := inst>>30&1 != 0, inst>>29&1 != 0
	op := byte(w.I64Add)
	if sub {
		op = w.I64Sub
	}
	if setf {
		x()
		t.trunc(sf)
		c.LocalSet(t.fa)
		y()
		t.trunc(sf)
		c.LocalSet(t.fb)
		c.LocalGet(t.fa)
		c.LocalGet(t.fb)
		c.Op(op)
		t.trunc(sf)
		t.sx(a64.Rd(inst))
		t.fk, t.fw = fkAdd, 32<<sf
		if sub {
			t.fk = fkSub
		}
		return
	}
	x()
	y()
	c.Op(op)
	t.trunc(sf)
	if sp {
		t.ssp(a64.Rd(inst))
	} else {
		t.sx(a64.Rd(inst))
	}
}

func (t *wtr) logical(inst, sf uint32, x, y func(), sp bool) {
	c := &t.C
	opc := inst >> 29 & 3
	x()
	y()
	c.Op([4]byte{w.I64And, w.I64Or, w.I64Xor, w.I64And}[opc])
	t.trunc(sf)
	switch {
	case opc == 3:
		c.LocalTee(t.fr)
		t.sx(a64.Rd(inst))
		t.fk, t.fw = fkLogic, 32<<sf
	case sp:
		t.ssp(a64.Rd(inst))
	default:
		t.sx(a64.Rd(inst))
	}
}

// rotr pushes local l rotated right by n in a register of sf's width.
func (t *wtr) rotr(l uint32, n, sf uint32) {
	c := &t.C
	c.LocalGet(l)
	if n%a64.Width(sf) == 0 {
		return
	}
	if sf == 1 {
		c.I64Const(int64(n))
		c.Op(w.I64Rotr)
		return
	}
	c.Op(w.I32WrapI64)
	c.I32Const(int32(n))
	c.Op(w.I32Rotr, w.I64ExtendI32U)
}

func (t *wtr) dpImm(inst uint32) bool {
	c := &t.C
	sf := inst >> 31
	wd := a64.Width(sf)
	switch inst >> 23 & 7 {
	case 0, 1: // ADR, ADRP
		imm := int64(a64.Sextend(uint64(inst>>5&0x7ffff<<2|inst>>29&3), 21))
		if sf == 0 {
			t.pushPC(t.i, imm)
		} else {
			c.LocalGet(lPage)
			c.I64Const(imm << 12)
			c.Op(w.I64Add)
		}
		t.sx(a64.Rd(inst))
	case 2: // ADD, SUB (immediate)
		imm := int64(inst >> 10 & 0xfff)
		if inst>>22&1 != 0 {
			imm <<= 12
		}
		t.addSub(inst, sf, func() { t.gsp(a64.Rn(inst)) }, func() { c.I64Const(imm) }, true)
	case 4: // logical (immediate)
		if sf == 0 && inst>>22&1 != 0 {
			return false
		}
		imm, _, ok := a64.DecodeBitMasks(inst>>22&1, inst>>10&63, inst>>16&63, true, wd)
		if !ok {
			return false
		}
		t.logical(inst, sf, func() { t.gx(a64.Rn(inst)) }, func() { c.I64Const(int64(imm)) }, true)
	case 5: // MOVN, MOVZ, MOVK
		opc, hw := inst>>29&3, inst>>21&3
		if opc == 1 || sf == 0 && hw >= 2 {
			return false
		}
		shift := 16 * hw
		imm := uint64(inst>>5&0xffff) << shift
		switch opc {
		case 0:
			c.I64Const(int64(^imm & a64.Ones(wd)))
		case 2:
			c.I64Const(int64(imm))
		case 3:
			t.gx(a64.Rd(inst))
			c.I64Const(int64(^(uint64(0xffff) << shift)))
			c.Op(w.I64And)
			c.I64Const(int64(imm))
			c.Op(w.I64Or)
			t.trunc(sf)
		}
		t.sx(a64.Rd(inst))
	case 6: // SBFM, BFM, UBFM
		opc, n, immr, imms := inst>>29&3, inst>>22&1, inst>>16&63, inst>>10&63
		if opc == 3 || n != sf || sf == 0 && (immr|imms)&32 != 0 {
			return false
		}
		wmask, tmask, ok := a64.DecodeBitMasks(n, imms, immr, false, wd)
		if !ok {
			return false
		}
		t.gx(a64.Rn(inst))
		t.trunc(sf)
		c.LocalSet(t.t0)
		t.rotr(t.t0, immr, sf)
		c.I64Const(int64(wmask))
		c.Op(w.I64And)
		c.LocalSet(t.t1) // bot
		switch opc {
		case 0: // SBFM
			c.I64Const(0)
			c.LocalGet(t.t0)
			c.I64Const(int64(imms))
			c.Op(w.I64ShrU)
			c.I64Const(1)
			c.Op(w.I64And, w.I64Sub)
			c.I64Const(int64(a64.Ones(wd) &^ tmask))
			c.Op(w.I64And)
			c.LocalGet(t.t1)
			c.I64Const(int64(tmask))
			c.Op(w.I64And, w.I64Or)
		case 1: // BFM
			t.gx(a64.Rd(inst))
			t.trunc(sf)
			c.LocalSet(t.t2)
			c.LocalGet(t.t2)
			c.I64Const(int64(a64.Ones(wd) &^ wmask))
			c.Op(w.I64And)
			c.LocalGet(t.t1)
			c.Op(w.I64Or)
			c.LocalSet(t.t1)
			c.LocalGet(t.t2)
			c.I64Const(int64(a64.Ones(wd) &^ tmask))
			c.Op(w.I64And)
			c.LocalGet(t.t1)
			c.I64Const(int64(tmask))
			c.Op(w.I64And, w.I64Or)
		case 2: // UBFM
			c.LocalGet(t.t1)
			c.I64Const(int64(tmask))
			c.Op(w.I64And)
		}
		t.sx(a64.Rd(inst))
	case 7: // EXTR
		if inst>>29&3 != 0 || inst>>21&1 != 0 || inst>>22&1 != sf || sf == 0 && inst>>15&1 != 0 {
			return false
		}
		lsb := inst >> 10 & 63
		switch {
		case lsb == 0:
			t.gx(a64.Rm(inst))
			t.trunc(sf)
		case sf == 1:
			t.gx(a64.Rm(inst))
			c.I64Const(int64(lsb))
			c.Op(w.I64ShrU)
			t.gx(a64.Rn(inst))
			c.I64Const(int64(64 - lsb))
			c.Op(w.I64Shl, w.I64Or)
		default:
			t.gw(a64.Rm(inst))
			c.I32Const(int32(lsb))
			c.Op(w.I32ShrU)
			t.gw(a64.Rn(inst))
			c.I32Const(int32(32 - lsb))
			c.Op(w.I32Shl, w.I32Or, w.I64ExtendI32U)
		}
		t.sx(a64.Rd(inst))
	default:
		return false
	}
	return true
}

// shifted pushes register r shifted as shift says by amount, in sf's width.
func (t *wtr) shifted(r, shift, amount, sf uint32) {
	c := &t.C
	t.gx(r)
	t.trunc(sf)
	if amount == 0 {
		return
	}
	switch shift {
	case 0:
		c.I64Const(int64(amount))
		c.Op(w.I64Shl)
		t.trunc(sf)
	case 1:
		c.I64Const(int64(amount))
		c.Op(w.I64ShrU)
	case 2:
		if sf == 1 {
			c.I64Const(int64(amount))
			c.Op(w.I64ShrS)
		} else {
			c.Op(w.I32WrapI64)
			c.I32Const(int32(amount))
			c.Op(w.I32ShrS, w.I64ExtendI32U)
		}
	case 3:
		if sf == 1 {
			c.I64Const(int64(amount))
			c.Op(w.I64Rotr)
		} else {
			c.Op(w.I32WrapI64)
			c.I32Const(int32(amount))
			c.Op(w.I32Rotr, w.I64ExtendI32U)
		}
	}
}

// extended pushes register r extended as option says and shifted left.
func (t *wtr) extended(r, option, shift uint32) {
	c := &t.C
	t.gx(r)
	switch size := 8 << (option & 3); {
	case size == 64:
	case option&4 != 0:
		c.Op([3]byte{w.I64Extend8S, w.I64Extend16S, w.I64Extend32S}[option&3])
	default:
		c.I64Const(int64(a64.Ones(uint32(size))))
		c.Op(w.I64And)
	}
	if shift != 0 {
		c.I64Const(int64(shift))
		c.Op(w.I64Shl)
	}
}

func (t *wtr) dpReg(inst uint32) bool {
	c := &t.C
	sf := inst >> 31
	wd := a64.Width(sf)
	if inst>>28&1 == 0 {
		switch {
		case inst>>24&1 == 0: // logical (shifted register)
			amount := inst >> 10 & 63
			if sf == 0 && amount >= 32 {
				return false
			}
			y := func() {
				t.shifted(a64.Rm(inst), inst>>22&3, amount, sf)
				if inst>>21&1 != 0 {
					c.I64Const(int64(a64.Ones(wd)))
					c.Op(w.I64Xor)
				}
			}
			t.logical(inst, sf, func() { t.gx(a64.Rn(inst)) }, y, false)
		case inst>>21&1 == 0: // add, sub (shifted register)
			shift, amount := inst>>22&3, inst>>10&63
			if shift == 3 || sf == 0 && amount >= 32 {
				return false
			}
			t.addSub(inst, sf, func() { t.gx(a64.Rn(inst)) }, func() { t.shifted(a64.Rm(inst), shift, amount, sf) }, false)
		default: // add, sub (extended register)
			amount := inst >> 10 & 7
			if inst>>22&3 != 0 || amount > 4 {
				return false
			}
			t.addSub(inst, sf, func() { t.gsp(a64.Rn(inst)) }, func() { t.extended(a64.Rm(inst), inst>>13&7, amount) }, true)
		}
		return true
	}
	switch op2 := inst >> 21 & 15; {
	case op2 == 0: // ADC, ADCS, SBC, SBCS
		if inst>>10&63 != 0 {
			return false
		}
		t.gx(a64.Rn(inst))
		t.trunc(sf)
		c.LocalSet(t.t0)
		t.gx(a64.Rm(inst))
		if inst>>30&1 != 0 {
			c.I64Const(int64(a64.Ones(wd)))
			c.Op(w.I64Xor)
		}
		t.trunc(sf)
		c.LocalSet(t.t1)
		t.carry()
		c.LocalSet(t.t2)
		if inst>>29&1 == 0 {
			c.LocalGet(t.t0)
			c.LocalGet(t.t1)
			c.Op(w.I64Add)
			c.LocalGet(t.t2)
			c.Op(w.I64Add)
			t.trunc(sf)
			t.sx(a64.Rd(inst))
			return true
		}
		t.adcs(sf)
		c.LocalGet(t.fs)
		t.sx(a64.Rd(inst))
	case op2 == 2: // CCMN, CCMP
		if inst>>10&1 != 0 || inst>>4&1 != 0 || inst>>29&1 == 0 {
			return false
		}
		t.cond(inst >> 12 & 15)
		c.LocalSet(t.u0)
		t.gx(a64.Rn(inst))
		t.trunc(sf)
		c.LocalSet(t.fa)
		if inst>>11&1 != 0 {
			c.I64Const(int64(inst >> 16 & 31))
		} else {
			t.gx(a64.Rm(inst))
			t.trunc(sf)
		}
		c.LocalSet(t.fb)
		t.fw = wd
		t.arith(inst>>30&1 != 0)
		c.I32Const(int32((inst & 15) << 28))
		c.LocalGet(t.u0)
		c.Select()
		t.setFlags()
	case op2 == 4: // CSEL, CSINC, CSINV, CSNEG
		op := inst >> 10 & 3
		if inst>>29&1 != 0 || op > 1 {
			return false
		}
		t.gx(a64.Rn(inst))
		t.gx(a64.Rm(inst))
		if inst>>30&1 != 0 {
			c.I64Const(-1)
			c.Op(w.I64Xor)
		}
		if op != 0 {
			c.I64Const(1)
			c.Op(w.I64Add)
		}
		t.cond(inst >> 12 & 15)
		c.Select()
		t.trunc(sf)
		t.sx(a64.Rd(inst))
	case op2 == 6 && inst>>30&1 == 0:
		if inst>>29&1 != 0 {
			return false
		}
		return t.twoSource(inst, sf)
	case op2 == 6 && inst>>16&31 == 1 && inst>>29&1 == 0: // PACIA to AUTDB, XPACI, XPACD
		op := inst >> 10 & 63
		if sf == 0 || t.isa&a64.IsaPAuth == 0 || op >= 18 || op >= 8 && a64.Rn(inst) != 31 {
			return false
		}
		t.gx(a64.Rd(inst))
		t.pacPlain()
		return true
	case op2 == 6:
		if inst>>29&1 != 0 || inst>>16&31 != 0 {
			return false
		}
		return t.oneSource(inst, sf)
	case op2&8 != 0:
		return t.threeSource(inst, sf)
	default:
		return false
	}
	return true
}

// adcs computes t0 + t1 + t2 (the carry) into fs and sets the flags.
func (t *wtr) adcs(sf uint32) {
	c := &t.C
	if sf == 1 {
		c.LocalGet(t.t0)
		c.LocalGet(t.t1)
		c.Op(w.I64Add)
		c.LocalTee(t.t3)
		c.LocalGet(t.t2)
		c.Op(w.I64Add)
		c.LocalSet(t.fs)
		// N, Z
		c.LocalGet(t.fs)
		c.I64Const(63)
		c.Op(w.I64ShrU, w.I32WrapI64)
		c.I32Const(31)
		c.Op(w.I32Shl)
		c.LocalGet(t.fs)
		c.Op(w.I64Eqz)
		c.I32Const(30)
		c.Op(w.I32Shl, w.I32Or)
		// C
		c.LocalGet(t.t3)
		c.LocalGet(t.t0)
		c.Op(w.I64LtU)
		c.LocalGet(t.fs)
		c.LocalGet(t.t3)
		c.Op(w.I64LtU, w.I32Or)
		c.I32Const(29)
		c.Op(w.I32Shl, w.I32Or)
		// V
		c.LocalGet(t.t0)
		c.LocalGet(t.fs)
		c.Op(w.I64Xor)
		c.LocalGet(t.t1)
		c.LocalGet(t.fs)
		c.Op(w.I64Xor, w.I64And)
		c.I64Const(63)
		c.Op(w.I64ShrU, w.I32WrapI64)
		c.I32Const(28)
		c.Op(w.I32Shl, w.I32Or)
		t.setFlags()
		return
	}
	c.LocalGet(t.t0)
	c.LocalGet(t.t1)
	c.Op(w.I64Add)
	c.LocalGet(t.t2)
	c.Op(w.I64Add)
	c.LocalTee(t.t3)
	c.Op(w.I32WrapI64, w.I64ExtendI32U)
	c.LocalSet(t.fs)
	c.LocalGet(t.fs)
	c.Op(w.I32WrapI64)
	c.I32Const(-1 << 31)
	c.Op(w.I32And)
	c.LocalGet(t.fs)
	c.Op(w.I64Eqz)
	c.I32Const(30)
	c.Op(w.I32Shl, w.I32Or)
	c.LocalGet(t.t3)
	c.I64Const(32)
	c.Op(w.I64ShrU, w.I32WrapI64)
	c.I32Const(29)
	c.Op(w.I32Shl, w.I32Or)
	c.LocalGet(t.t0)
	c.LocalGet(t.fs)
	c.Op(w.I64Xor)
	c.LocalGet(t.t1)
	c.LocalGet(t.fs)
	c.Op(w.I64Xor, w.I64And, w.I32WrapI64)
	c.I32Const(-1 << 31)
	c.Op(w.I32And)
	c.I32Const(3)
	c.Op(w.I32ShrU, w.I32Or)
	t.setFlags()
}

func (t *wtr) twoSource(inst, sf uint32) bool {
	c := &t.C
	switch op := inst >> 10 & 63; op {
	case 2, 3: // UDIV, SDIV
		t.gx(a64.Rn(inst))
		t.trunc(sf)
		c.LocalSet(t.t0)
		t.gx(a64.Rm(inst))
		t.trunc(sf)
		c.LocalSet(t.t1)
		c.LocalGet(t.t1)
		c.Op(w.I64Eqz)
		c.If(w.I64)
		c.I64Const(0)
		c.Else()
		if op == 2 {
			c.LocalGet(t.t0)
			c.LocalGet(t.t1)
			c.Op(w.I64DivU)
		} else {
			c.LocalGet(t.t1)
			if sf == 0 {
				c.I64Const(0xffffffff)
			} else {
				c.I64Const(-1)
			}
			c.Op(w.I64Eq)
			c.If(w.I64)
			c.I64Const(0)
			c.LocalGet(t.t0)
			c.Op(w.I64Sub)
			c.Else()
			if sf == 1 {
				c.LocalGet(t.t0)
				c.LocalGet(t.t1)
				c.Op(w.I64DivS)
			} else {
				c.LocalGet(t.t0)
				c.Op(w.I32WrapI64)
				c.LocalGet(t.t1)
				c.Op(w.I32WrapI64, w.I32DivS, w.I64ExtendI32U)
			}
			c.End()
		}
		c.End()
		t.trunc(sf)
		t.sx(a64.Rd(inst))
	case 8, 9, 10, 11: // LSLV, LSRV, ASRV, RORV
		if sf == 1 {
			t.gx(a64.Rn(inst))
			t.gx(a64.Rm(inst))
			c.Op([4]byte{w.I64Shl, w.I64ShrU, w.I64ShrS, w.I64Rotr}[op&3])
		} else {
			t.gw(a64.Rn(inst))
			t.gw(a64.Rm(inst))
			c.Op([4]byte{w.I32Shl, w.I32ShrU, w.I32ShrS, w.I32Rotr}[op&3], w.I64ExtendI32U)
		}
		t.sx(a64.Rd(inst))
	case 16, 17, 18, 19, 20, 21, 22, 23: // CRC32, CRC32C
		// A step for each bit of the low size bytes of Rm, 32 at a time:
		// the reflected polynomial where the low bit is set.
		size := 1 << (op & 3)
		if t.isa&a64.IsaCRC32 == 0 || (size == 8) != (sf == 1) {
			return false
		}
		poly := int64(w.CRC32IEEE)
		if op&4 != 0 {
			poly = w.CRC32Castagnoli
		}
		crc, v, k := t.t0, t.t1, t.t2
		t.gx(a64.Rn(inst))
		c.I64Const(0xffffffff)
		c.Op(w.I64And)
		c.LocalSet(crc)
		t.gx(a64.Rm(inst))
		c.LocalSet(v)
		for half := 0; half < size; half += 4 {
			c.LocalGet(crc)
			c.LocalGet(v)
			if half > 0 {
				c.I64Const(32)
				c.Op(w.I64ShrU)
			}
			if size < 8 {
				c.I64Const(int64(1)<<(8*size) - 1)
			} else {
				c.I64Const(0xffffffff)
			}
			c.Op(w.I64And, w.I64Xor)
			w.CRC32(c, crc, k, 8*min(4, size-half), poly)
		}
		c.LocalGet(crc)
		t.sx(a64.Rd(inst))
	case 12: // PACGA: the code, zero, in the upper half
		if sf == 0 || t.isa&a64.IsaPAuth == 0 {
			return false
		}
		c.I64Const(0)
		t.sx(a64.Rd(inst))
	default:
		return false
	}
	return true
}

// swap pushes ((l >> s) & m) | ((l & m) << s), and stores it in l.
func (t *wtr) swap(l uint32, s int64, m uint64, sf uint32) {
	c := &t.C
	if sf == 1 {
		c.LocalGet(l)
		c.I64Const(s)
		c.Op(w.I64ShrU)
		c.I64Const(int64(m))
		c.Op(w.I64And)
		c.LocalGet(l)
		c.I64Const(int64(m))
		c.Op(w.I64And)
		c.I64Const(s)
		c.Op(w.I64Shl, w.I64Or)
	} else {
		c.LocalGet(l)
		c.I32Const(int32(s))
		c.Op(w.I32ShrU)
		c.I32Const(int32(uint32(m)))
		c.Op(w.I32And)
		c.LocalGet(l)
		c.I32Const(int32(uint32(m)))
		c.Op(w.I32And)
		c.I32Const(int32(s))
		c.Op(w.I32Shl, w.I32Or)
	}
	c.LocalSet(l)
}

func (t *wtr) oneSource(inst, sf uint32) bool {
	c := &t.C
	op := inst >> 10 & 63
	if op > 5 || op == 3 && sf == 0 {
		return false
	}
	// The value in t0 (64 bits) or ft (32 bits).
	l := t.t0
	if sf == 1 {
		t.gx(a64.Rn(inst))
	} else {
		t.gw(a64.Rn(inst))
		l = t.ft
	}
	c.LocalSet(l)
	done := func() {
		c.LocalGet(l)
		if sf == 0 {
			c.Op(w.I64ExtendI32U)
		}
		t.sx(a64.Rd(inst))
	}
	bytes := func(sf uint32) { // reverses the bytes of l
		if sf == 1 {
			t.swap(l, 8, 0x00ff00ff00ff00ff, 1)
			t.swap(l, 16, 0x0000ffff0000ffff, 1)
			c.LocalGet(l)
			c.I64Const(32)
			c.Op(w.I64Rotr)
		} else {
			t.swap(l, 8, 0x00ff00ff, 0)
			c.LocalGet(l)
			c.I32Const(16)
			c.Op(w.I32Rotr)
		}
		c.LocalSet(l)
	}
	switch {
	case op == 0: // RBIT
		if sf == 1 {
			t.swap(l, 1, 0x5555555555555555, 1)
			t.swap(l, 2, 0x3333333333333333, 1)
			t.swap(l, 4, 0x0f0f0f0f0f0f0f0f, 1)
		} else {
			t.swap(l, 1, 0x55555555, 0)
			t.swap(l, 2, 0x33333333, 0)
			t.swap(l, 4, 0x0f0f0f0f, 0)
		}
		bytes(sf)
	case op == 1: // REV16
		if sf == 1 {
			t.swap(l, 8, 0x00ff00ff00ff00ff, 1)
		} else {
			t.swap(l, 8, 0x00ff00ff, 0)
		}
	case op == 2 && sf == 1: // REV32
		t.swap(l, 8, 0x00ff00ff00ff00ff, 1)
		t.swap(l, 16, 0x0000ffff0000ffff, 1)
	case op == 2 || op == 3: // REV
		bytes(sf)
	case op == 4: // CLZ
		c.LocalGet(l)
		if sf == 1 {
			c.Op(w.I64Clz)
		} else {
			c.Op(w.I32Clz)
		}
		c.LocalSet(l)
	case op == 5: // CLS
		c.LocalGet(l)
		c.LocalGet(l)
		if sf == 1 {
			c.I64Const(63)
			c.Op(w.I64ShrS, w.I64Xor, w.I64Clz)
			c.I64Const(1)
			c.Op(w.I64Sub)
		} else {
			c.I32Const(31)
			c.Op(w.I32ShrS, w.I32Xor, w.I32Clz)
			c.I32Const(1)
			c.Op(w.I32Sub)
		}
		c.LocalSet(l)
	}
	done()
	return true
}

func (t *wtr) threeSource(inst, sf uint32) bool {
	c := &t.C
	op54, op31, o0 := inst>>29&3, inst>>21&7, inst>>15&1
	if op54 != 0 || sf == 0 && op31 != 0 {
		return false
	}
	switch op31 {
	case 0: // MADD, MSUB
		if sf == 1 {
			t.gx(a64.Ra(inst))
			t.gx(a64.Rn(inst))
			t.gx(a64.Rm(inst))
			c.Op(w.I64Mul)
			c.Op([2]byte{w.I64Add, w.I64Sub}[o0])
		} else {
			t.gw(a64.Ra(inst))
			t.gw(a64.Rn(inst))
			t.gw(a64.Rm(inst))
			c.Op(w.I32Mul)
			c.Op([2]byte{w.I32Add, w.I32Sub}[o0], w.I64ExtendI32U)
		}
		t.sx(a64.Rd(inst))
	case 1, 5: // SMADDL, SMSUBL, UMADDL, UMSUBL
		ext := byte(w.I64ExtendI32S)
		if op31 == 5 {
			ext = w.I64ExtendI32U
		}
		t.gx(a64.Ra(inst))
		t.gw(a64.Rn(inst))
		c.Op(ext)
		t.gw(a64.Rm(inst))
		c.Op(ext, w.I64Mul)
		c.Op([2]byte{w.I64Add, w.I64Sub}[o0])
		t.sx(a64.Rd(inst))
	case 2, 6: // SMULH, UMULH
		if o0 != 0 {
			return false
		}
		t.gx(a64.Rn(inst))
		c.LocalSet(t.t0)
		t.gx(a64.Rm(inst))
		c.LocalSet(t.t1)
		t.mulh64(t.t0, t.t1, t.t2, t.t3, op31 == 2)
		t.sx(a64.Rd(inst))
	default:
		return false
	}
	return true
}

// mulh64 pushes the high half of the product of the i64 locals x and y,
// signed or not, with t2 and t3 for its own.
func (t *wtr) mulh64(x, y, t2, t3 uint32, signed bool) {
	c := &t.C
	const m = 0xffffffff
	half := func(l uint32, hi bool) {
		c.LocalGet(l)
		if hi {
			c.I64Const(32)
			c.Op(w.I64ShrU)
		} else {
			c.I64Const(m)
			c.Op(w.I64And)
		}
	}
	// t2 = x1*y0 + (x0*y0 >> 32)
	half(x, true)
	half(y, false)
	c.Op(w.I64Mul)
	half(x, false)
	half(y, false)
	c.Op(w.I64Mul)
	c.I64Const(32)
	c.Op(w.I64ShrU, w.I64Add)
	c.LocalSet(t2)
	// t3 = x0*y1 + (t2 & m)
	half(x, false)
	half(y, true)
	c.Op(w.I64Mul)
	half(t2, false)
	c.Op(w.I64Add)
	c.LocalSet(t3)
	// x1*y1 + (t2 >> 32) + (t3 >> 32)
	half(x, true)
	half(y, true)
	c.Op(w.I64Mul)
	half(t2, true)
	c.Op(w.I64Add)
	half(t3, true)
	c.Op(w.I64Add)
	if signed {
		c.LocalGet(x)
		c.I64Const(63)
		c.Op(w.I64ShrS)
		c.LocalGet(y)
		c.Op(w.I64And, w.I64Sub)
		c.LocalGet(y)
		c.I64Const(63)
		c.Op(w.I64ShrS)
		c.LocalGet(x)
		c.Op(w.I64And, w.I64Sub)
	}
}

func (t *wtr) branchSys(inst uint32) (ok, end bool) {
	c := &t.C
	switch {
	case inst&0x7c000000 == 0x14000000: // B, BL
		d := int64(a64.Sextend(uint64(inst&0x3ffffff)<<2, 28))
		if inst>>31 != 0 {
			t.pushPC(t.i, 4)
			t.sx(30)
			t.target(4) // where the call returns
		} else if t.again(d) {
			return true, true
		}
		if t.goOn(d) {
			return true, false
		}
		t.ExitIn(-1, t.addr[t.i]+d, wbContinue)
		t.target(d)
		return true, true
	case inst&0x7e000000 == 0x34000000: // CBZ, CBNZ
		d := int64(a64.Sextend(uint64(inst>>5&0x7ffff)<<2, 21))
		t.gx(a64.Rd(inst))
		t.trunc(inst >> 31)
		c.Op(w.I64Eqz)
		if inst>>24&1 != 0 {
			c.Op(w.I32Eqz)
		}
		return t.side(d)
	case inst&0x7e000000 == 0x36000000: // TBZ, TBNZ
		d := int64(a64.Sextend(uint64(inst>>5&0x3fff)<<2, 16))
		b := inst>>31<<5 | inst>>19&31
		t.gx(a64.Rd(inst))
		c.I64Const(int64(b))
		c.Op(w.I64ShrU)
		c.I64Const(1)
		c.Op(w.I64And, w.I32WrapI64)
		if inst>>24&1 == 0 {
			c.Op(w.I32Eqz)
		}
		return t.side(d)
	case inst&0xff000010 == 0x54000000: // B.cond
		d := int64(a64.Sextend(uint64(inst>>5&0x7ffff)<<2, 21))
		if inst&15 >= 14 {
			if t.again(d) {
				return true, true
			}
			if t.goOn(d) {
				return true, false
			}
			t.ExitIn(-1, t.addr[t.i]+d, wbContinue)
			t.target(d)
			return true, true
		}
		t.cond(inst & 15)
		return t.side(d)
	case inst&0xffe0001f == 0xd4000001: // SVC
		t.ExitIn(-1, t.addr[t.i]+4, wbSyscall)
		t.target(4)
		return true, true
	case inst&0xffc00000 == 0xd5000000:
		return t.system(inst), false
	case inst&0xfe000000 == 0xd6000000: // BR, BLR, RET; their forms that authenticate
		opc, op2, op3, op4, n := inst>>21&15, inst>>16&31, inst>>10&63, inst&31, a64.Rn(inst)
		auth := false
		switch {
		case op2 != 31:
			return false, false
		case op3 == 0 && op4 == 0 && opc <= 2:
		case op3>>1 == 1 && t.isa&a64.IsaPAuth != 0:
			switch opc {
			case 0, 1: // BRAAZ, BRABZ, BLRAAZ, BLRABZ
				if op4 != 31 {
					return false, false
				}
			case 2: // RETAA, RETAB
				if n != 31 || op4 != 31 {
					return false, false
				}
				n = 30
			case 8, 9: // BRAA, BRAB, BLRAA, BLRAB
			default:
				return false, false
			}
			auth = true
		default:
			return false, false
		}
		t.gx(n)
		c.LocalSet(t.t0)
		if auth {
			c.LocalGet(t.t0)
			t.pacPlain()
		}
		if opc == 1 {
			t.pushPC(t.i, 4)
			t.sx(30)
			t.target(4)
		}
		t.ExitEnd(func() { c.LocalGet(t.t0) }, wbContinue)
		return true, true
	}
	return false, false
}

func (t *wtr) system(inst uint32) bool {
	c := &t.C
	l, op0, op1, crn, op2, r := inst>>21&1, inst>>19&3, inst>>16&7, inst>>12&15, inst>>5&7, a64.Rd(inst)
	switch {
	case op0 == 0 && l == 0 && crn == 2 && op1 == 3 && r == 31: // hints
		if t.isa&a64.IsaPAuth != 0 && a64.PacHint(inst) {
			t.gx(a64.HintReg(inst))
			t.pacPlain()
		}
		return true
	case op0 == 0 && l == 0 && crn == 3 && op1 == 3 && r == 31: // barriers
		return op2 == 4 || op2 == 5 || op2 == 6
	case inst&0xffffffe0 == 0xd50b7420: // DC ZVA: 64 bytes of zeros
		// A fault is at the address that the instruction names; the 64
		// bytes around it are in the same page.
		t.gx(r)
		c.LocalSet(t.va)
		t.host(1, true)
		c.I32Const(-64)
		c.Op(w.I32And)
		c.I32Const(0)
		c.I32Const(64)
		c.MemoryFill(0)
		return true
	case op0 >= 2 && l != 0 && constSysreg(inst&0x1fffe0) >= 0:
		c.I64Const(constSysreg(inst & 0x1fffe0))
		t.sx(r)
		return true
	case op0 >= 2:
		switch inst & 0x1fffe0 {
		case a64.RegTPIDR0:
			if l != 0 {
				c.LocalGet(lRegs)
				c.Mem(w.I64Load, 0, 3, a64.RegTPIDR)
				t.sx(r)
			} else {
				c.LocalGet(lRegs)
				t.gx(r)
				c.Mem(w.I64Store, 0, 3, a64.RegTPIDR)
			}
			return true
		case a64.RegFPCRSys, a64.RegFPSRSys:
			at := uint32(a64.RegFPCR)
			mask := uint32(a64.FpsrMask)
			if inst&0x1fffe0 == a64.RegFPCRSys {
				// fpcrWritable: what MSR keeps.
				mask = a64.FpcrAHP | a64.FpcrDN | a64.FpcrFZ | a64.FpcrRMode
				if t.isa&a64.IsaFP16 != 0 {
					mask |= a64.FpcrFZ16
				}
				if t.isa&a64.IsaAFP != 0 {
					mask |= a64.FpcrFIZ | a64.FpcrAH | a64.FpcrNEP
				}
			} else {
				at = a64.RegFPSR
			}
			if l != 0 {
				c.LocalGet(lRegs)
				c.Mem(w.I64Load32U, 0, 2, at)
				t.sx(r)
			} else {
				c.LocalGet(lRegs)
				t.gx(r)
				c.Op(w.I32WrapI64)
				c.I32Const(int32(mask))
				c.Op(w.I32And)
				c.Mem(w.I32Store, 0, 2, at)
				if at == a64.RegFPCR {
					t.fpcrClear = 0
				}
			}
			return true
		case a64.RegNZCVSys:
			if l != 0 {
				t.nzcv()
				c.Op(w.I64ExtendI32U)
				t.sx(r)
			} else {
				t.gx(r)
				c.Op(w.I32WrapI64)
				c.I32Const(-1 << 28)
				c.Op(w.I32And)
				t.setFlags()
			}
			return true
		}
	}
	return false
}

// constSysreg is the value of a system register that reads as a constant
// (readSysreg), or -1.
func constSysreg(reg uint32) int64 {
	switch reg {
	case a64.RegCTR:
		return 0x8444c004
	case a64.RegDCZID:
		return 4
	case a64.RegCNTFRQ:
		return 1_000_000_000
	case a64.RegTPIDRRO, a64.RegREVIDR:
		return 0
	}
	return -1
}

// host leaves the address in the kernel's memory of size bytes at the
// guest address in va on the stack, or leaves the block for the host to run
// the instruction if the table and the page tables do not give one.
func (t *wtr) host(size int, write bool) {
	access := w.Load
	if write {
		access = w.Store
	}
	w.Lookup(&t.C, t.va, t.E, size, access, t.fill, func() { t.exitAt(t.i, wbHost) })
}

// adjacent reports whether the preceding instruction accessed the field
// just before this one. Both are scalar unsigned-offset accesses with the
// same opcode and base. A load must have left the base unchanged.
func (t *wtr) adjacent(inst uint32, store bool) bool {
	if t.i == 0 {
		return false
	}
	prev := binary.LittleEndian.Uint32(t.page[t.addr[t.i-1]:])
	// Ignore Rt and subtract one from the nonzero scaled offset.
	return prev&^31 == (inst&^31)-(1<<10) &&
		(store || a64.Rn(prev) == 31 || a64.Rd(prev) != a64.Rn(prev))
}

// nextField reuses the previous translation only if both accesses fit
// in the same page. If the first access used the split path, h was never
// set, but the span check fails too. A miss faults at this instruction.
func (t *wtr) nextField(size int, store bool) {
	c := &t.C
	c.LocalGet(t.va)
	c.Op(w.I32WrapI64)
	c.I32Const(int32(size))
	c.Op(w.I32Sub)
	c.I32Const(4095)
	c.Op(w.I32And)
	c.I32Const(int32(4096 - 2*size))
	c.Op(w.I32LeU)
	c.If(w.I32)
	c.LocalGet(t.h)
	c.I32Const(int32(size))
	c.Op(w.I32Add)
	c.Else()
	t.host(size, store)
	c.End()
	c.LocalSet(t.h)
}

// An access that crosses into the next page goes through a place in the
// runtime's memory, after the S-boxes of AES (ISA.Data): the bytes are
// copied there from both pages before the registers are loaded from it,
// or there from the registers before they are copied to the pages. It
// looks up both pages before it copies anything, so a store that faults
// in its second page stores nothing in its first. The fault is at the
// first byte of the page that faults, as the interpreter has it, for run
// to report. The architecture makes no access that crosses a page
// single-copy atomic.
const (
	scratchAt = w.DataAt + uint32(len(a64.AESSbox)+len(a64.AESInvSbox))
	scratchN  = 64
)

// A where is where the bytes of an access are, for the code that moves
// them between memory and the registers: in the kernel's memory at the
// address in local h, or in the runtime's at scratchAt.
type where struct {
	h       uint32
	scratch bool
}

// push pushes the address that mem and simd add their offsets to.
func (a where) push(c *w.Code) {
	if a.scratch {
		c.I32Const(0)
		return
	}
	c.LocalGet(a.h)
}

// mem emits the load or store op of the bytes at offset off, with the log2
// of its alignment.
func (a where) mem(c *w.Code, op byte, align, off uint32) {
	if a.scratch {
		c.Mem(op, 1, align, scratchAt+off)
		return
	}
	c.Mem(op, 0, align, off)
}

// simd emits the SIMD load or store op of the bytes at offset off.
func (a where) simd(c *w.Code, op byte, align, off uint32) {
	if a.scratch {
		c.SIMDMem(op, 1, align, scratchAt+off)
		return
	}
	c.SIMDMem(op, 0, align, off)
}

// SIMD's loads and stores of all of a vector (where.simd).
const (
	v128Load  = 0
	v128Store = 11
)

// access makes a load or store of size bytes at the guest address in va,
// which move moves between memory and the registers where it is told: in
// the kernel's memory at the address that host leaves, or, with split, if
// the bytes cross into the next page, through the scratch. Either leaves
// the block for the host, before it stores anything, if the table and the
// page tables do not give the pages. The bytes in one page cost what host's
// look-up does, and those that cross take its branch for a page that the
// table does not have.
func (t *wtr) access(size int, store, split bool, move func(where)) {
	c := &t.C
	if size == 1 || !split {
		t.host(size, store)
		c.LocalSet(t.h)
		move(where{h: t.h})
		return
	}
	access := w.Load
	if store {
		access = w.Store
	}
	c.Block(w.Void)
	out := c.Depth()
	w.LookupSplit(c, t.va, t.E, size, access, t.fill, func() { t.exitAt(t.i, wbHost) }, func() {
		t.split(size, store, move)
		c.Br(uint32(c.Depth() - out))
	})
	c.LocalSet(t.h)
	move(where{h: t.h})
	c.End()
}

// split makes access's access of size bytes at va, which cross into the
// next page, through the scratch.
func (t *wtr) split(size int, store bool, move func(where)) {
	scratch := where{scratch: true}
	at := func() { t.C.I32Const(int32(scratchAt)) }
	if store {
		move(scratch)
		t.pages(size, w.Store, 1, at)
		return
	}
	t.pages(size, w.Load, 1, at)
	move(scratch)
}

// pages copies the span bytes at va, which cross into the next page, to
// or from those at from in memory mem, as two copies, one in each page,
// after it looked up both for access (w.Lookup): or leaves the block for
// the host if the table and the page tables do not give both pages.
func (t *wtr) pages(span int, access int, mem uint32, from func()) {
	c := &t.C
	h1, h2, k := t.TmpI32(), t.TmpI32(), t.TmpI32()
	// The page of va, and then the next, in a loop: one look-up's code.
	p := t.TmpI64()
	c.LocalGet(t.va)
	c.LocalSet(p)
	c.Loop(w.Void)
	c.LocalGet(h2)
	c.LocalSet(h1)
	w.Lookup(c, p, t.E, 1, access, t.fill, func() { t.exitAt(t.i, wbHost) })
	c.LocalSet(h2)
	c.LocalGet(p)
	c.LocalGet(t.va)
	c.Op(w.I64Eq)
	c.If(w.Void)
	c.LocalGet(t.va)
	c.I64Const(-4096)
	c.Op(w.I64And)
	c.I64Const(4096)
	c.Op(w.I64Add)
	c.LocalSet(p)
	c.Br(1)
	c.End()
	c.End()
	// k bytes in the first page.
	load := access == w.Load || access == w.Peek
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
		if load {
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
		if load {
			c.MemoryCopy(mem, 0)
		} else {
			c.MemoryCopy(0, mem)
		}
	}
	part(h1, false)
	part(h2, true)
}

// Loads of a register: how the value is extended.
const (
	extZero = iota
	extSign64
	extSign32
)

func (t *wtr) mem(inst uint32) bool {
	c := &t.C
	switch {
	case inst&0xff200400 == 0xf8200400: // LDRAA, LDRAB: an LDR of the base as it is
		word, ok := a64.LdraWord(inst)
		if !ok || t.isa&a64.IsaPAuth == 0 || inst>>11&1 != 0 && a64.Rn(inst) == a64.Rd(inst) && a64.Rn(inst) != 31 {
			return false
		}
		t.gsp(a64.Rn(inst))
		t.pacPlain()
		return t.mem(word)
	case inst&0x3f000000 == 0x08000000:
		return t.exclusive(inst)
	case inst&0xbfbf0000 == 0x0c000000, inst&0xbfa00000 == 0x0c800000:
		return t.structures(inst)
	case inst&0xbf9f0000 == 0x0d000000, inst&0xbf800000 == 0x0d800000:
		return t.structure(inst)
	case inst&0x3f200c00 == 0x38200000:
		return t.atomic(inst)
	case inst&0x3f200c00 == 0x38000800 && !(inst>>22&3 == 2 && inst>>30 == 3):
		// LDTR, STTR and their kin: at EL0, LDUR and STUR.
		return t.mem(inst &^ (3 << 10))
	case inst&0x3f200c00 == 0x19000000:
		// LDAPUR and STLUR: LDUR and STUR, aligned.
		word, ok := a64.RcpcWord(inst)
		if !ok || t.isa&a64.IsaLRCPC2 == 0 {
			return false
		}
		t.gsp(a64.Rn(inst))
		c.I64Const(a64.Sext(inst>>12&0x1ff, 9))
		c.Op(w.I64Add)
		c.LocalSet(t.va)
		t.aligned(1 << (inst >> 30))
		return t.mem(word)
	}
	m, ok := a64.DecodeMem(inst)
	if !ok {
		return false
	}
	if m.Prefetch {
		return true
	}
	ext := extZero
	if !m.Vec && !m.Store {
		switch m.Kind {
		case a64.MSingle:
			switch inst >> 22 & 3 {
			case 2:
				ext = extSign64
			case 3:
				ext = extSign32
			}
		case a64.MPair:
			if inst>>30 == 1 {
				ext = extSign64
			}
		case a64.MLiteral:
			if inst>>30 == 2 {
				ext = extSign64
			}
		}
	}
	el := int(m.Elem)
	if el != 1 && el != 2 && el != 4 && el != 8 && el != 16 || !m.Vec && el == 16 {
		return false
	}
	// The address.
	if m.Kind == a64.MLiteral {
		t.pushPC(t.i, m.Lit)
	} else {
		t.gsp(uint32(m.Base))
		c.LocalTee(t.base)
		switch {
		case m.Regoff:
			t.extended(uint32(m.Rm), uint32(m.Option), uint32(m.Shift))
			c.Op(w.I64Add)
		case m.Disp != 0:
			c.I64Const(m.Disp)
			c.Op(w.I64Add)
		}
	}
	c.LocalSet(t.va)
	// A pair is two accesses, which are looked up together: both pages,
	// where they are on two, before either is made.
	regs := []uint32{uint32(m.Rt)}
	if m.Kind == a64.MPair {
		regs = append(regs, uint32(m.Rt2))
	}
	val := [2]uint32{t.t0, t.t1}
	if m.Store && !m.Vec {
		// The registers first: a register is loaded the first time it
		// is read, which must not be on only one of access's paths.
		for k, r := range regs {
			t.gx(r)
			c.LocalSet(val[k])
		}
	}
	// SP is 16-byte aligned, which the processor checks of a base: an
	// access through it aligned to its size, up to 16 bytes, stays in its
	// page and needs no code for one that does not. Nor does a general
	// register's at a scaled offset other than 0, which compilers give the
	// fields of objects aligned to their size: it crosses only where the
	// object is not aligned, and the interpreter makes that access. Code
	// for those would make blocks a fifth larger.
	field := m.Kind == a64.MSingle && !m.Vec && inst>>24&1 != 0 && m.Disp != 0
	split := !field && (m.Kind == a64.MLiteral || m.Base != 31 || m.Regoff || m.Total > 16 || m.Disp%int64(m.Total) != 0)
	move := func(a where) {
		for k, r := range regs {
			at := uint32(k * el)
			vreg := uint32(a64.RegV) + 16*r
			switch {
			case m.Store && m.Vec && el == 16:
				for half := uint32(0); half < 16; half += 8 {
					a.push(c)
					c.LocalGet(lRegs)
					c.Mem(w.I64Load, 0, 3, vreg+half)
					a.mem(c, w.I64Store, 0, at+half)
				}
			case m.Store && m.Vec:
				a.push(c)
				c.LocalGet(lRegs)
				c.Mem(w.I64Load, 0, 3, vreg)
				a.mem(c, storeOp(el), 0, at)
			case m.Store:
				a.push(c)
				c.LocalGet(val[k])
				a.mem(c, storeOp(el), 0, at)
			case m.Vec && el == 16:
				for half := uint32(0); half < 16; half += 8 {
					c.LocalGet(lRegs)
					a.push(c)
					a.mem(c, w.I64Load, 0, at+half)
					c.Mem(w.I64Store, 0, 3, vreg+half)
				}
			case m.Vec:
				c.LocalGet(lRegs)
				a.push(c)
				a.mem(c, loadOp(el, extZero), 0, at)
				c.Mem(w.I64Store, 0, 3, vreg)
				c.LocalGet(lRegs)
				c.I64Const(0)
				c.Mem(w.I64Store, 0, 3, vreg+8)
			default:
				a.push(c)
				a.mem(c, loadOp(el, ext), 0, at)
				if ext == extSign32 {
					c.Op(w.I64ExtendI32U)
				}
				c.LocalSet(val[k])
			}
		}
	}
	if field && t.adjacent(inst, m.Store) {
		t.nextField(el, m.Store)
		move(where{h: t.h})
	} else {
		t.access(int(m.Total), m.Store, split, move)
	}
	if !m.Store && !m.Vec {
		for k, r := range regs {
			c.LocalGet(val[k])
			t.sx(r)
		}
	}
	if m.Wback {
		c.LocalGet(t.base)
		c.I64Const(m.Wdisp)
		c.Op(w.I64Add)
		t.ssp(uint32(m.Base))
	}
	return true
}

// exclusive translates the exclusive loads and stores of one register,
// LDAR, STLR and CAS. The exclusive monitor is in the runtime's memory, at
// w.MonitorAt.
func (t *wtr) exclusive(inst uint32) bool {
	c := &t.C
	size, o2, load, o1, o0 := inst>>30, inst>>23&1, inst>>22&1 != 0, inst>>21&1, inst>>15&1
	bytes := 1 << size
	n, r, st, r2 := a64.Rn(inst), a64.Rd(inst), a64.Rm(inst), a64.Ra(inst)
	excl := o2 == 0 && o1 == 0
	cas := o2 == 1 && o1 == 1 && r2 == 31 && t.isa&a64.IsaLSE != 0
	switch {
	case o2 == 0 && o1 == 1 && size >= 2: // LDXP, STXP and their acquire and release forms
		t.gsp(n)
		c.LocalSet(t.va)
		t.exclusivePair(1<<size, load, r, r2, st)
		return true
	case o2 == 0 && o1 == 1: // CASP
		if r2 != 31 || t.isa&a64.IsaLSE == 0 || st&1 != 0 || r&1 != 0 {
			return false
		}
		t.gsp(n)
		c.LocalSet(t.va)
		t.compareSwapPair(4<<size, st, r)
		return true
	}
	if !excl && !cas && !(o2 == 1 && o1 == 0 && o0 == 1 && st == 31 && r2 == 31) {
		return false
	}
	t.gsp(n)
	c.LocalSet(t.va)
	if cas {
		t.compareSwap(bytes, st, r)
		return true
	}
	// Not aligned: the interpreter judges.
	t.aligned(bytes)
	key := int64(a64.ExclKey(0, uint8(bytes)))
	setMonitor := func(v func()) {
		c.I32Const(0)
		v()
		c.Mem(w.I64Store, 1, 3, w.MonitorAt)
	}
	none := func() { c.I64Const(-1) }
	switch {
	case load:
		t.host(bytes, false)
		c.Mem(loadOp(bytes, extZero), 0, 0, 0)
		c.LocalSet(t.t0)
		if excl {
			setMonitor(func() {
				c.LocalGet(t.va)
				c.I64Const(key)
				c.Op(w.I64Or)
			})
		}
		c.LocalGet(t.t0)
		t.sx(r)
	case !excl:
		t.host(bytes, true)
		t.gx(r)
		c.Mem(storeOp(bytes), 0, 0, 0)
	default:
		// The monitor decides before the address is looked at.
		t.gx(r)
		c.LocalSet(t.t0)
		t.monitorHolds(key)
		t.host(bytes, true)
		c.LocalGet(t.t0)
		c.Mem(storeOp(bytes), 0, 0, 0)
		setMonitor(none)
		c.I64Const(0)
		t.sx(st)
	}
	return true
}

func storeOp(el int) byte {
	switch el {
	case 1:
		return w.I64Store8
	case 2:
		return w.I64Store16
	case 4:
		return w.I64Store32
	}
	return w.I64Store
}

// loadOp is the load of el bytes, extended as ext says; extSign32 leaves
// an i32.
func loadOp(el int, ext int) byte {
	switch el {
	case 1:
		return [3]byte{w.I64Load8U, w.I64Load8S, w.I32Load8S}[ext]
	case 2:
		return [3]byte{w.I64Load16U, w.I64Load16S, w.I32Load16S}[ext]
	case 4:
		if ext == extSign64 {
			return w.I64Load32S
		}
		return w.I64Load32U
	}
	return w.I64Load
}

// translate translates the block at offset off of page, and returns its
// function, how many instructions it has (zero if not even the first could
// be translated) and the offsets in the page that it branches to. feat are
// what the host's WebAssembly does beyond what every block needs.
func translate(page []byte, off uint64, isa uint64, fill uint32, feat w.Features) (f w.Func, n int, targets []uint64) {
	t := newWtr(page, off, isa, fill, feat)
	defer func() { t.free() }()
	n = t.body()
	if n == 0 {
		return f, 0, nil
	}
	if t.SelfLoop && optLoops {
		// Again, as a loop.
		t.free()
		t = newWtr(page, off, isa, fill, feat)
		t.Loop = true
		if t.body() != n {
			panic("a64: a block translates to another length as a loop")
		}
	}
	return t.Finish(n, int(t.end)-int(off)), n, t.Targets
}

// optLoops has blocks that branch back to their start translated as
// loops, and optFollow blocks go on at the target of a branch ahead in
// their page: switches, for the tests and for measuring (SetOptions).
var optLoops, optFollow = true, true

// SetOptions turns the translator's loops and its following branches
// on or off.
func SetOptions(loops, follow bool) { optLoops, optFollow = loops, follow }

// translates says whether the translator takes the instruction at
// offset off of page.
func translates(page []byte, off uint64, isa uint64) bool {
	t := newWtr(page, off, isa, 0, w.Features{})
	t.C.Block(w.Void)
	ok, _ := t.one(binary.LittleEndian.Uint32(page[off:]))
	t.free()
	return ok
}

// pacPlain pops a pointer and leaves for the interpreter unless its bits
// 55 to 48 are zero: such a pointer every PAC*, AUT* and XPAC* leaves as
// it is, as their code is always zero (pauth.go).
func (t *wtr) pacPlain() {
	c := &t.C
	c.I64Const(48)
	c.Op(w.I64ShrU)
	c.I64Const(0xff)
	c.Op(w.I64And, w.I64Eqz, w.I32Eqz)
	t.bail()
}
