// Package wasm translates x86-64 guest code to WebAssembly, a block at a
// time, for the JIT of internal/wasm in a browser. What it knows of the
// architecture is the interpreter's (internal/x64), which also runs what the
// translator leaves.
package wasm

import (
	"math/bits"
	"sync"

	w "github.com/adrianliechti/roomette/internal/wasm"
	"github.com/adrianliechti/roomette/internal/x64"
	x "golang.org/x/arch/x86/x86asm"
)

// The translator to WebAssembly makes a function of each block of x86-64
// code (w.Func), as the AArch64 one does: it keeps the general
// registers in locals, and the flags of the last instruction that set them
// as its operands, so that a compare and the jump after it are one
// comparison. It takes the integer instructions that compiled code uses
// most; the interpreter runs the others.

// Where struct kw_x64_regs has what the translator uses.
const (
	xrRIP    = 128
	xrFlags  = 136
	xrFS     = 152
	xrGS     = 160
	xrCompat = 180
)

// How the translator has the flags.
const (
	xfMem   = iota // in the registers
	xfLocal        // the arithmetic flags in the local fl, as RFLAGS has them
	xfAdd          // those of fa + fb, of fn bytes
	xfSub          // fa - fb
	xfLogic        // of the result fr: CF, OF and AF clear
	xfInc          // fa + 1, with CF in fc
	xfDec          // fa - 1, with CF in fc
)

const (
	xlRegs = w.LRegs
	xlPage = w.LPage
)

// xMaxBlock is the most instructions in a block.
const xMaxBlock = 64

// xMaxCode is about the most bytes of WebAssembly in a block: it ends at
// the first instruction past them. The engine takes long to optimize a
// function much larger, and runs it slower meanwhile, and the 512-bit
// loops that compilers unroll grow that large: a VFMADD of 16 singles is
// some 8 KB.
const xMaxCode = 32 << 10

// An xwtr translates a block: it is a w.Block, whose registers are
// RAX to R15, with the flags and the instructions of x86-64.
type xwtr struct {
	w.Block

	// lane, when not nil, has the v128 locals that are XMM0, XMM1 and
	// XMM2 while a VEX instruction runs as one of SSE on a lane of its
	// operands (vex.go).
	lane *[3]uint32
	// ev, when not nil, is the EVEX instruction being translated, kept in
	// evs, and guard, when not nil, pushes whether its opmask selects
	// element e of the lane that an instruction of SSE computes (evex.go).
	ev    *xevex
	evs   xevex
	guard func(e int)
	// k512 says that the block has left for the interpreter already
	// unless XCR0 enables the state of AVX-512.
	k512 bool
	// Of the ZMM registers, a bit for each: zclean, those whose upper
	// halves are zeros here, as an instruction of VEX left them, at depth
	// zdepth of the code, which is an instruction's own; zsince, those
	// that an instruction of EVEX wrote, here or before. zround has those
	// that are clean wherever the block goes round again, and zloop, of
	// the block as a loop, those that its first translation found to be;
	// zagain is 1 + an i32 local, 0 until the loop goes round.
	zclean, zsince, zround, zloop uint32
	zdepth                        int
	zagain                        uint32
	// em emits the floating point, for all the blocks that the translator
	// makes.
	em *w.Emitter

	// How the translator has the flags: kind fk, of an operation of fn
	// bytes; fdirty says that fl, which has them for xfLocal, differs from
	// the registers.
	fk     uint8
	fn     int
	fdirty bool

	fa, fb, fr, fc, fl, fz, va, t0, t1, t2, t3 uint32 // i64
	h, u0                                      uint32 // i32

	cpu *x64.CPU
	// code is the block's page, and the page after it once more gave
	// that (w.ISA.Translate): the block may go on into it.
	code []byte
	more func() []byte
	off  uint64   // where the block starts in its page
	at   []uint64 // where its instructions start, and the end of the last
	k    int      // the instruction being translated
	fill uint32
	inst x.Inst

	// A jump ahead in code goes on at its target (follow), in the same
	// block; end is the end of the bytes that the block was made from.
	follow int64
	end    uint64

	// crossing says what the instruction being translated has of an
	// access that crosses into the next page (lookup): xcWrite, one that
	// writes, whose copy goes to both pages after the instruction where
	// the i32 local cross - 1 is not zero.
	crossing uint8
	cross    uint32
}

// Of an instruction, its access that crosses into the next page.
const (
	xcNone = iota
	xcRead
	xcWrite
)

// xrScratch is where struct kw_x64_regs has the bytes of an access that
// crosses into the next page (w.CrossFill): the x87 registers, which the
// interpreter alone uses.
const xrScratch = 320

// xArch is x86-64 for a w.Block: its registers are RAX to R15, and the
// opmask registers K0 to K7 from xrK on.
var xArch = func() *w.Arch {
	a := &w.Arch{PC: xrRIP, Align: 1, KindBits: 5}
	for n := range 16 {
		a.RegOff[n] = uint32(8 * n)
	}
	for n := range 8 {
		a.RegOff[xrK+n] = x64.FrameK + uint32(8*n)
	}
	return a
}()

// xwtrs are translators to use again: their buffers are most of what
// translating allocates, which the collector of Go in WebAssembly feels.
var xwtrs = sync.Pool{New: func() any { return new(xwtr) }}

func newXwtr(cpu *x64.CPU, code []byte, off uint64, more func() []byte, feat w.Features) *xwtr {
	t := xwtrs.Get().(*xwtr)
	t.Arch, t.Flags = xArch, t
	t.Reset()
	t.lane, t.fk, t.fn, t.fdirty = nil, 0, 0, false
	t.ev, t.guard, t.k512 = nil, nil, false
	t.zclean, t.zsince, t.zround, t.zloop, t.zagain = 0, 0, ^uint32(0), 0, 0
	t.cpu, t.code, t.more, t.off, t.at, t.k, t.fill = cpu, code, more, off, t.at[:0], 0, 0
	t.follow, t.end = 0, 0
	t.crossing, t.cross = xcNone, 0
	if t.em == nil {
		t.em = &w.Emitter{C: &t.C, Temp: t.Tmp, Bail: t.bail, Inexact: t.precision, Denormal: true, Sticky: t.sticky}
	}
	t.em.Fused = feat.FusedMulAdd
	for _, l := range []*uint32{&t.fa, &t.fb, &t.fr, &t.fc, &t.fl, &t.fz, &t.va, &t.t0, &t.t1, &t.t2, &t.t3, &t.XPC, &t.XRefund} {
		*l = t.Local(w.I64)
	}
	for _, l := range []*uint32{&t.E, &t.h, &t.u0, &t.XCode, &t.XFK, &t.XK} {
		*l = t.Local(w.I32)
	}
	return t
}

// free gives the translator back, for another block.
func (t *xwtr) free() {
	t.cpu, t.code, t.more = nil, nil, nil
	xwtrs.Put(t)
}

// An xsnap is what the translator knew before an instruction, to forget
// what it began of one that it then could not translate.
type xsnap struct {
	w.Snap
	fk                     uint8
	fn                     int
	fdirty                 bool
	k512                   bool
	zclean, zsince, zround uint32
	crossing               uint8
}

func (t *xwtr) save() xsnap {
	return xsnap{t.Save(), t.fk, t.fn, t.fdirty, t.k512, t.zclean, t.zsince, t.zround, t.crossing}
}

func (t *xwtr) restore(s xsnap) {
	t.Restore(s.Snap)
	t.fk, t.fn, t.fdirty, t.k512 = s.fk, s.fn, s.fdirty, s.k512
	t.zclean, t.zsince, t.zround = s.zclean, s.zsince, s.zround
	t.crossing = s.crossing
}

func (t *xwtr) mask(n int) {
	if n < 8 {
		t.C.I64Const(int64(x64.Mask(n)))
		t.C.Op(w.I64And)
	}
}

// sext sign-extends the value of n bytes on the stack to 64 bits.
func (t *xwtr) sext(n int) {
	switch n {
	case 1:
		t.C.Op(w.I64Extend8S)
	case 2:
		t.C.Op(w.I64Extend16S)
	case 4:
		t.C.Op(w.I64Extend32S)
	}
}

// readReg pushes register r, of its own width, zero-extended.
func (t *xwtr) readReg(r x.Reg) bool {
	i, n, shift := x64.RegInfo(r)
	if i < 0 {
		return false
	}
	t.Get(i)
	if shift != 0 {
		t.C.I64Const(int64(shift))
		t.C.Op(w.I64ShrU)
	}
	t.mask(n)
	return true
}

// writeReg writes the value that v pushes to register r, as the processor
// does: four bytes clear the upper half, one or two leave the rest.
func (t *xwtr) writeReg(r x.Reg, v func()) bool {
	c := &t.C
	i, n, shift := x64.RegInfo(r)
	if i < 0 {
		return false
	}
	switch {
	case n == 8:
		v()
	case n == 4:
		v()
		c.Op(w.I32WrapI64, w.I64ExtendI32U)
	default:
		t.Get(i)
		c.I64Const(bitsOf(^(x64.Mask(n) << shift)))
		c.Op(w.I64And)
		v()
		t.mask(n)
		if shift != 0 {
			c.I64Const(int64(shift))
			c.Op(w.I64Shl)
		}
		c.Op(w.I64Or)
	}
	t.Set(i)
	return true
}

func (t *xwtr) pushPC(at uint64) {
	t.C.LocalGet(xlPage)
	t.C.I64Const(int64(at))
	t.C.Op(w.I64Add)
}

// next is the offset in the page of the instruction after this one.
func (t *xwtr) next() uint64 { return t.at[t.k+1] }

// Flags.

const xArith = x64.CF | x64.PF | x64.AF | x64.ZF | x64.SF | x64.OF

// xSubCond is the comparison of the operands of a subtraction that
// condition cc is: of B, E, BE, L, LE and their negations.
var xSubCond = [16]byte{
	2: w.I64LtU, 3: w.I64GeU, 4: w.I64Eq, 5: w.I64Ne, 6: w.I64LeU, 7: w.I64GtU,
	12: w.I64LtS, 13: w.I64GeS, 14: w.I64LeS, 15: w.I64GtS,
}

// bitsOf is v as an immediate of i64.const.
func bitsOf(v uint64) int64 { return int64(v) }

// flags pushes the arithmetic flags of the lazy kinds, as RFLAGS has them.
func (t *xwtr) flags() {
	c := &t.C
	bits := int64(8 * t.fn)
	get := func(l uint32) func() { return func() { c.LocalGet(l) } }
	bit := func(v func(), shift int64, at int64) { // (v >> shift & 1) << at
		v()
		if shift != 0 {
			c.I64Const(shift)
			c.Op(w.I64ShrU)
		}
		c.I64Const(1)
		c.Op(w.I64And)
		if at != 0 {
			c.I64Const(at)
			c.Op(w.I64Shl)
		}
	}
	// PF, ZF, SF of fr.
	c.LocalGet(t.fr)
	c.I64Const(0xff)
	c.Op(w.I64And, w.I64Popc)
	c.I64Const(1)
	c.Op(w.I64And, w.I64Eqz, w.I64ExtendI32U)
	c.I64Const(2)
	c.Op(w.I64Shl)
	c.LocalGet(t.fr)
	c.Op(w.I64Eqz, w.I64ExtendI32U)
	c.I64Const(6)
	c.Op(w.I64Shl, w.I64Or)
	bit(get(t.fr), bits-1, 7)
	c.Op(w.I64Or)
	if t.fk == xfLogic {
		return
	}
	// AF.
	c.LocalGet(t.fa)
	c.LocalGet(t.fb)
	c.Op(w.I64Xor)
	c.LocalGet(t.fr)
	c.Op(w.I64Xor)
	c.I64Const(0x10)
	c.Op(w.I64And, w.I64Or)
	// CF.
	switch t.fk {
	case xfAdd:
		c.LocalGet(t.fr)
		c.LocalGet(t.fa)
		c.Op(w.I64LtU, w.I64ExtendI32U)
	case xfSub:
		c.LocalGet(t.fa)
		c.LocalGet(t.fb)
		c.Op(w.I64LtU, w.I64ExtendI32U)
	default:
		c.LocalGet(t.fc)
	}
	c.Op(w.I64Or)
	// OF: add (a^r)&(b^r), sub (a^b)&(a^r).
	if t.fk == xfAdd || t.fk == xfInc {
		c.LocalGet(t.fa)
		c.LocalGet(t.fr)
		c.Op(w.I64Xor)
		c.LocalGet(t.fb)
		c.LocalGet(t.fr)
		c.Op(w.I64Xor, w.I64And)
	} else {
		c.LocalGet(t.fa)
		c.LocalGet(t.fb)
		c.Op(w.I64Xor)
		c.LocalGet(t.fa)
		c.LocalGet(t.fr)
		c.Op(w.I64Xor, w.I64And)
	}
	c.I64Const(bits - 1)
	c.Op(w.I64ShrU)
	c.I64Const(1)
	c.Op(w.I64And)
	c.I64Const(11)
	c.Op(w.I64Shl, w.I64Or)
}

// materialize makes the translator have the arithmetic flags in fl.
func (t *xwtr) materialize() {
	c := &t.C
	switch t.fk {
	case xfLocal:
		return
	case xfMem:
		c.LocalGet(xlRegs)
		c.Mem(w.I64Load, 0, 3, xrFlags)
		c.I64Const(int64(xArith))
		c.Op(w.I64And)
		c.LocalSet(t.fl)
		t.fk, t.fdirty = xfLocal, false
	default:
		t.flags()
		c.LocalSet(t.fl)
		t.fk, t.fdirty = xfLocal, true
	}
}

// setFlag sets the lazy flags to kind k of n bytes.
func (t *xwtr) setFlags(k uint8, n int) { t.fk, t.fn = k, n }

// cond pushes an i32 that is not zero if condition cc holds (CCOf).
func (t *xwtr) cond(cc uint32) {
	c := &t.C
	neg := cc&1 != 0
	not := func() {
		if neg {
			c.Op(w.I32Eqz)
		}
	}
	signed := func(l uint32) {
		c.LocalGet(l)
		t.sext(t.fn)
	}
	switch t.fk {
	case xfSub:
		switch cc >> 1 {
		case 1, 2, 3, 6, 7: // B, E, BE, L, LE and their negations
			if cc>>1 >= 6 {
				signed(t.fa)
				signed(t.fb)
			} else {
				c.LocalGet(t.fa)
				c.LocalGet(t.fb)
			}
			c.Op(xSubCond[cc])
			return
		case 4: // S
			signed(t.fr)
			c.I64Const(0)
			c.Op(w.I64LtS)
			not()
			return
		}
	case xfLogic, xfInc, xfDec, xfAdd:
		switch cc >> 1 {
		case 2: // E
			c.LocalGet(t.fr)
			c.Op(w.I64Eqz)
			not()
			return
		case 4: // S
			signed(t.fr)
			c.I64Const(0)
			c.Op(w.I64LtS)
			not()
			return
		}
		if t.fk == xfLogic {
			switch cc >> 1 {
			case 0, 1: // O, B: clear
				c.I32Const(0)
				not()
				return
			case 3: // BE: ZF
				c.LocalGet(t.fr)
				c.Op(w.I64Eqz)
				not()
				return
			case 6: // L: SF
				signed(t.fr)
				c.I64Const(0)
				c.Op(w.I64LtS)
				not()
				return
			case 7: // LE: ZF or SF
				signed(t.fr)
				c.I64Const(0)
				c.Op(w.I64LeS)
				not()
				return
			}
		}
	}
	// From the flags themselves.
	f := t.fl
	if t.fk == xfMem || t.fk == xfLocal {
		t.materialize()
	} else {
		t.flags()
		c.LocalSet(t.fz)
		f = t.fz
	}
	bit := func(at int64) {
		c.LocalGet(f)
		c.I64Const(at)
		c.Op(w.I64ShrU)
	}
	switch cc >> 1 {
	case 0:
		bit(11)
	case 1:
		bit(0)
	case 2:
		bit(6)
	case 3:
		c.LocalGet(f)
		c.I64Const(int64(x64.CF | x64.ZF))
		c.Op(w.I64And)
		c.I64Const(0)
		c.Op(w.I64Ne, w.I64ExtendI32U)
	case 4:
		bit(7)
	case 5:
		bit(2)
	case 6:
		bit(7)
		bit(11)
		c.Op(w.I64Xor)
	case 7:
		bit(7)
		bit(11)
		c.Op(w.I64Xor)
		bit(6)
		c.Op(w.I64Or)
	}
	c.I64Const(1)
	c.Op(w.I64And, w.I64Eqz, w.I32Eqz)
	not()
}

// carry pushes CF as an i64 of 0 or 1.
func (t *xwtr) carry() {
	t.cond(2)
	t.C.I32Const(0)
	t.C.Op(w.I32Ne, w.I64ExtendI32U)
}

// Exits are the w.Block's: the flags that they leave are of these
// kinds.

// FlagKind says how an exit leaves the flags: 0 as the registers have
// them, 1 in fl, and else lazily as fk and fn say.
func (t *xwtr) FlagKind() uint32 {
	switch {
	case t.fk == xfMem || t.fk == xfLocal && !t.fdirty:
		return 0
	case t.fk == xfLocal:
		return 1
	}
	return uint32(t.fk)<<2 | uint32(bits.TrailingZeros(uint(t.fn)))
}

// StoreFlags writes the arithmetic flags that an exit left as kind k to
// the registers' RFLAGS.
func (t *xwtr) StoreFlags(k uint32) {
	c := &t.C
	c.LocalGet(xlRegs)
	c.LocalGet(xlRegs)
	c.Mem(w.I64Load, 0, 3, xrFlags)
	c.I64Const(bitsOf(^xArith))
	c.Op(w.I64And)
	if k == 1 {
		c.LocalGet(t.fl)
	} else {
		t.fk, t.fn = uint8(k>>2), 1<<(k&3)
		t.flags()
	}
	c.Op(w.I64Or)
	c.Mem(w.I64Store, 0, 3, xrFlags)
}

// EnterLoop has a loop start with the arithmetic flags in fl.
func (t *xwtr) EnterLoop(c *w.Code) {
	c.LocalGet(xlRegs)
	c.Mem(w.I64Load, 0, 3, xrFlags)
	c.I64Const(int64(xArith))
	c.Op(w.I64And)
	c.LocalSet(t.fl)
}

// exitHere leaves for the host to run the instruction being translated.
func (t *xwtr) exitHere() { t.ExitIn(t.k, int64(t.at[t.k]), w.ResultHost) }

// ExitIn and ExitEnd are the block's, after an exit past the instruction
// being translated has its access that crossed into the next page, if it
// wrote, copied to both pages (uncross).
func (t *xwtr) ExitIn(done int, off int64, code int32) {
	if done != t.k {
		t.uncross()
	}
	t.Block.ExitIn(done, off, code)
}

func (t *xwtr) ExitEnd(pc func(), code int32) {
	t.uncross()
	t.Block.ExitEnd(pc, code)
}

// uncross has the copy of the bytes of the instruction's access that
// crossed into the next page, of one that writes, go to both pages
// (w.Uncross), where it did cross.
func (t *xwtr) uncross() {
	if t.crossing == xcWrite {
		w.Uncross(&t.C, t.fill, t.cross-1)
	}
}

// target notes a branch to offset at of the page.
func (t *xwtr) target(at uint64) { t.Target(int64(at)) }

// Memory.

// address pushes the address of m (with its segment's base if seg).
func (t *xwtr) address(m x.Mem, seg bool) bool {
	c := &t.C
	c.I64Const(m.Disp)
	if m.Base != 0 {
		if m.Base == x.RIP || m.Base == x.EIP {
			t.pushPC(t.next())
		} else if !t.readReg(m.Base) {
			return false
		}
		c.Op(w.I64Add)
	}
	if m.Index != 0 {
		if !t.readReg(m.Index) {
			return false
		}
		if m.Scale > 1 {
			c.I64Const(int64(m.Scale))
			c.Op(w.I64Mul)
		}
		c.Op(w.I64Add)
	}
	if t.inst.AddrSize == 32 {
		c.Op(w.I32WrapI64, w.I64ExtendI32U)
	}
	if seg {
		switch m.Segment {
		case x.FS:
			c.LocalGet(xlRegs)
			c.Mem(w.I64Load, 0, 3, xrFS)
			c.Op(w.I64Add)
		case x.GS:
			c.LocalGet(xlRegs)
			c.Mem(w.I64Load, 0, 3, xrGS)
			c.Op(w.I64Add)
		case 0, x.CS, x.DS, x.ES, x.SS:
		default:
			return false
		}
	}
	return true
}

// lookup leaves in h the kernel's address of n bytes at the guest address
// on the stack, or leaves the block for the interpreter.
func (t *xwtr) lookup(n int, access int) { t.lookupSplit(n, access, false) }

// lookupSplit is lookup, and with split, of bytes that may cross into the
// next page, which fill copies where they do (w.LookupCross): h is the
// copy's address then, which the instruction reads and writes as it would
// the bytes, and one that writes them has the copy go to both pages after
// it (uncross). An instruction has one such access, its first.
func (t *xwtr) lookupSplit(n int, access int, split bool) {
	c := &t.C
	c.LocalSet(t.va)
	if !split || n < 2 || n > w.CrossMax || t.crossing != xcNone {
		w.Lookup(c, t.va, t.E, n, access, t.fill, t.exitHere)
		c.LocalSet(t.h)
		return
	}
	got := t.E
	t.crossing = xcRead
	if access == w.Store || access == w.Modify {
		if t.cross == 0 {
			t.cross = t.Local(w.I32) + 1
		}
		got, t.crossing = t.cross-1, xcWrite
	}
	w.LookupCross(c, t.va, t.E, got, n, access, xrScratch, t.fill, t.exitHere)
	c.LocalSet(t.h)
}

// splits says whether the n bytes of memory operand m may cross into the
// next page, for lookupSplit: those of an address relative to the
// instruction's own do or do not, as the translator finds.
func (t *xwtr) splits(m x.Mem, n int) bool {
	if (m.Base == x.RIP || m.Base == x.EIP) && m.Index == 0 && t.inst.AddrSize == 64 && m.Segment != x.FS && m.Segment != x.GS {
		at := (t.next() + uint64(m.Disp)) & 0xfff
		return at+uint64(n) > 4096
	}
	return true
}

// xload and xstore are the instructions that load and store n bytes of an
// i64.
func xload(n int) byte {
	switch n {
	case 1:
		return w.I64Load8U
	case 2:
		return w.I64Load16U
	case 4:
		return w.I64Load32U
	}
	return w.I64Load
}

func xstore(n int) byte {
	switch n {
	case 1:
		return w.I64Store8
	case 2:
		return w.I64Store16
	case 4:
		return w.I64Store32
	}
	return w.I64Store
}

// loadH pushes the n bytes at h.
func (t *xwtr) loadH(n int) {
	t.C.LocalGet(t.h)
	t.C.Mem(xload(n), 0, 0, 0)
}

// storeH stores the value that v pushes, n bytes, at h.
func (t *xwtr) storeH(n int, v func()) {
	t.C.LocalGet(t.h)
	v()
	t.C.Mem(xstore(n), 0, 0, 0)
}

// width is c.width of the instruction being translated.
func (t *xwtr) width(a x.Arg) int {
	if r, ok := a.(x.Reg); ok {
		if _, n, _ := x64.RegInfo(r); n != 0 {
			return n
		}
		if r >= x.ES && r <= x.GS {
			return 2
		}
	}
	if _, ok := a.(x.Mem); ok && t.inst.MemBytes > 0 {
		return t.inst.MemBytes
	}
	return t.inst.DataSize / 8
}

// An operand of an instruction, made ready: get pushes its value, and set
// writes it (after any memory it reaches was looked up for a write).
type xopnd struct {
	t   *xwtr
	n   int    // bytes
	reg x.Reg  // a register, if not zero
	imm int64  // a constant, if mem is not set
	h   uint32 // the local of the kernel's address of memory
	mem bool
}

func (o xopnd) get() {
	c := &o.t.C
	switch {
	case o.reg != 0:
		o.t.readReg(o.reg)
	case o.mem:
		c.LocalGet(o.h)
		c.Mem(xload(o.n), 0, 0, 0)
	default:
		c.I64Const(o.imm)
	}
}

func (o xopnd) set(v func()) {
	c := &o.t.C
	if o.reg != 0 {
		o.t.writeReg(o.reg, v)
		return
	}
	c.LocalGet(o.h)
	v()
	c.Mem(xstore(o.n), 0, 0, 0)
}

// operand prepares a, n bytes wide, to be read (access w.Load),
// written (Store) or both (Modify). A memory operand is looked up once, for
// both.
func (t *xwtr) operand(a x.Arg, n int, access int) (o xopnd, ok bool) {
	write := access != w.Load
	c := &t.C
	switch v := a.(type) {
	case x.Reg:
		if i, rn, _ := x64.RegInfo(v); i < 0 || rn != n {
			return o, false
		}
		return xopnd{t: t, n: n, reg: v}, true
	case x.Imm:
		if write {
			return o, false
		}
		return xopnd{t: t, n: n, imm: int64(uint64(v) & x64.Mask(n))}, true
	case x.Mem:
		if !t.address(v, true) {
			return o, false
		}
		t.lookupSplit(n, access, t.splits(v, n))
		h := t.Tmp(w.I32)
		c.LocalGet(t.h)
		c.LocalSet(h)
		return xopnd{t: t, n: n, h: h, mem: true}, true
	}
	return o, false
}

// Instructions.

// body translates the block's instructions and returns how many it has.
// again branches to the block's start, for a branch to offset to that goes
// there, if the block is translated as a loop.
func (t *xwtr) again(to int64) bool {
	if to != int64(t.off) {
		return false
	}
	t.SelfLoop = true
	t.zround &= t.zclean
	if !t.Loop {
		return false
	}
	// The loop starts with the flags in fl.
	if t.fk != xfLocal {
		t.flags()
		t.C.LocalSet(t.fl)
	}
	if t.zagain != 0 {
		t.C.I32Const(1)
		t.C.LocalSet(t.zagain - 1)
	}
	t.uncross()
	t.Again()
	return true
}

func (t *xwtr) body() int {
	if t.Loop {
		// The flags are in fl, and written back wherever the block leaves.
		t.fk, t.fdirty = xfLocal, true
	}
	t.k = 0
	t.Begin(int64(t.off), t.t0)
	at := t.off
	for k := 0; ; k++ {
		t.k = k
		t.ResetTmp()
		t.at = append(t.at[:k], at)
		if uint64(len(t.code))-at < 15 && t.more != nil {
			// Near the end of the page: the page after, if there is one.
			if c := t.more(); c != nil {
				t.code = c
			}
			t.more = nil
		}
		// The second time, as a loop, the block is as long as it was:
		// its code is not the same size.
		if at >= uint64(len(t.code)) || k == xMaxBlock || k > 0 && !t.Loop && t.C.Len() > xMaxCode {
			t.ExitIn(-1, int64(at), w.ResultContinue)
			return k
		}
		inst, ok := t.decode(at)
		if !ok && uint64(len(t.code))-at < 15 {
			// One that code may not have all of: it starts a block of
			// its own, which may have the page after it.
			t.ExitIn(-1, int64(at), w.ResultContinue)
			return k
		}
		if ok {
			t.inst = inst
			t.at = append(t.at[:k+1], at+uint64(inst.Len))
		}
		s := t.save()
		end := false
		t.follow, t.zdepth = -1, t.C.Depth()
		if ok {
			ok, end = t.one()
		}
		if !ok {
			t.restore(s)
			t.ExitIn(-1, int64(at), w.ResultHost)
			return k
		}
		t.uncross()
		t.crossing = xcNone
		t.end = max(t.end, at+uint64(inst.Len))
		if end {
			return k + 1
		}
		if at += uint64(inst.Len); t.follow >= 0 {
			at = uint64(t.follow)
		}
	}
}

// decode decodes the instruction at offset at, if it is all in code and one
// that the interpreter would run.
func (t *xwtr) decode(at uint64) (x.Inst, bool) {
	data := t.code[at:]
	var inst x.Inst
	var err error
	if len(data) >= 15 && t.cpu != nil {
		var p *x.Inst
		p, err = t.cpu.DecodeBytes(data)
		inst = *p
	} else {
		inst, err = x64.Decode(data)
	}
	if err != nil || inst.Op == 0 || inst.Len <= 0 || inst.Len > len(data) {
		return inst, false
	}
	for _, p := range inst.Prefix {
		if p&x.PrefixInvalid != 0 {
			return inst, false
		}
	}
	return inst, true
}

// one translates the instruction t.inst with the handlers of its op, in
// their order: the first that takes it.
func (t *xwtr) one() (ok, end bool) {
	i := &t.inst
	if x64.IsEVEX(i) {
		return t.evex(), false
	}
	for _, arg := range i.Args[:2] {
		if r, isReg := arg.(x.Reg); isReg && r >= x.M0 && r <= x.M7 {
			return false, false // MMX
		}
	}
	return t.dispatch()
}

// dispatch has the handlers of t.inst's op translate it, in their order:
// the first that takes it. What the last began of one that it does not
// take is for the caller to forget.
func (t *xwtr) dispatch() (ok, end bool) {
	hs := xHandlers(t.inst.Op)
	for k, h := range hs {
		if k+1 == len(hs) {
			return h.translate(t)
		}
		s := t.save()
		if ok, end = h.translate(t); ok {
			return ok, end
		}
		t.restore(s)
	}
	return false, false
}

// sse translates t.inst, an instruction of SSE on a lane of a VEX one's
// operands (vex.go).
func (t *xwtr) sse() bool {
	ok, _ := t.dispatch()
	return ok
}

// args are the instruction's op, its first two operands and the width of
// the first.
func (t *xwtr) args() (op x.Op, a, b x.Arg, n int) {
	i := &t.inst
	return i.Op, i.Args[0], i.Args[1], t.width(i.Args[0])
}

// translate translates the block at offset off of page, which may go on
// into the page after that more gives (w.ISA.Translate), for a host whose
// WebAssembly does feat beyond what every block needs.
func translate(cpu *x64.CPU, page []byte, off uint64, more func() []byte, feat w.Features) (f w.Func, n int, targets []uint64) {
	t := newXwtr(cpu, page, off, more, feat)
	defer func() { t.free() }()
	n = t.body()
	if n == 0 {
		return f, 0, nil
	}
	if t.SelfLoop && optLoops {
		// Again, as a loop, of the code that the block was made of.
		code, round := t.code, t.zround
		t.free()
		t = newXwtr(cpu, code, off, nil, feat)
		t.Loop, t.zloop = true, round
		if t.body() != n {
			panic("x64: a block translates to another length as a loop")
		}
	}
	return t.Finish(n, int(t.end-off)), n, t.Targets
}

// optLoops has blocks that branch back to their start translated as
// loops, and optFollow blocks go on at the target of a branch ahead in
// their page: switches, for the tests and for measuring (SetOptions).
var optLoops, optFollow = true, true

// SetOptions turns the translator's loops and its following branches
// on or off.
func SetOptions(loops, follow bool) { optLoops, optFollow = loops, follow }

// logicFlags pushes PF, ZF and SF of the value in local v, of n bytes.
func (t *xwtr) logicFlags(v uint32, n int) {
	saved := [3]int{int(t.fk), t.fn, 0}
	t.C.LocalGet(v)
	t.C.LocalSet(t.fr)
	t.fk, t.fn = xfLogic, n
	t.flags()
	t.fk, t.fn = uint8(saved[0]), saved[1]
}

// newI64 is a fresh i64 local.
func (t *xwtr) newI64() uint32 { return t.Tmp(w.I64) }

// setFlagsTo sets the arithmetic flags to (fl & keep) | the i64 that f
// pushes.
func (t *xwtr) setFlagsTo(keep uint64, f func()) {
	c := &t.C
	t.materialize()
	c.LocalGet(t.fl)
	c.I64Const(bitsOf(keep))
	c.Op(w.I64And)
	f()
	c.Op(w.I64Or)
	c.LocalSet(t.fl)
	t.fdirty = true
}

// bail pops an i32 and leaves the block for the interpreter if it is not
// zero.
func (t *xwtr) bail() {
	t.C.If(w.Void)
	t.exitHere()
	t.C.End()
}

// try runs a translation, and forgets what it began if it fails.
func (t *xwtr) try(f func() bool) bool {
	s := t.save()
	if f() {
		return true
	}
	t.restore(s)
	return false
}
