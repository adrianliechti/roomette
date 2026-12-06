package wasm

import (
	"slices"
)

// A Block builds the function of a block of guest code (Func), for the
// translator of an architecture, which embeds it: the function's code and
// locals, the guest's registers in locals, the ways out of the block, and
// the block as a loop of WebAssembly if it branches back to its start.
//
// The block's code is in a block of WebAssembly that every exit branches
// out of, to the block's last code, which writes back the registers that
// the block changes and the flags as the exit left them. The registers
// that the block changes anywhere are loaded at its start, so that an exit
// before the change writes back what was there.
type Block struct {
	C      Code
	Locals []byte // the function's, after its two parameters

	Arch  *Arch
	Flags Flags

	// Reg has 1 + the local of each guest register, 0 if it has none.
	// Dirty are the registers that the block changes, and Used, in a loop,
	// those that it reads, which the loop loads before it starts. regs has
	// the registers in the order that they got their locals, for Restore.
	Reg         [32]uint32
	Dirty, Used uint32
	regs        []uint8

	// A block that branches back to its start is a loop of WebAssembly,
	// which keeps the registers and the flags in locals from one time
	// round to the next: SelfLoop says that the block is one, Loop that it
	// is being translated as one. nAt has the places of its length in the
	// code of the loop's start.
	Loop, SelfLoop bool
	nAt            []int

	// Targets are the offsets in the page that the block branches to.
	Targets []uint64

	// What an exit leaves for the block's last code: the pc, the result,
	// the budget to give back and how the flags are (Flags.FlagKind).
	// Exits of a pc in the page leave all of that packed in XK, for code
	// that the block has once (unpack). E is a scratch local of i32.
	XPC, XCode, XRefund, XFK, XK, E uint32
	fkinds                          uint32 // the flag kinds of the exits
	packed                          bool
	// The exits that leave the block before its end: the constants that
	// give back the budget of the instructions they did not run, and how
	// many they ran.
	refunds []refund

	// Scratch locals, made when first wanted: v128 ones by number (vl),
	// and ones of every type that an instruction takes in turn.
	vl  [8]uint32
	vs  []uint32
	vsn int
	il  []uint32
	iln int
	jl  []uint32
	jln int
	fl  [2][]uint32
	fln [2]int
}

type refund struct{ at, done int }

// Parameters of a block's function: where the task's registers are in the
// kernel's memory, and the guest address of the block's page.
const (
	LRegs = 0
	LPage = 1
)

// An Arch is what a Block has to know of a guest architecture.
type Arch struct {
	RegOff   [32]uint32 // where a task's registers have each guest register
	PC       uint32     // and the pc
	Align    uint64     // ISA.Align
	KindBits uint       // the bits of a flag kind
}

// Flags is how the translator of an architecture has the guest's flags in
// a block: it may keep them in locals, or as the operands of the
// instruction that set them last, and so leave them in several ways.
type Flags interface {
	// FlagKind says how an exit would leave the flags now: 0 as the
	// registers have them, or another kind, below 1<<Arch.KindBits.
	FlagKind() uint32
	// StoreFlags emits the code that writes flags left as kind k, not 0,
	// to the registers.
	StoreFlags(k uint32)
	// EnterLoop emits to c, the start of the function of a block that is a
	// loop, the code that has the flags as each time round expects them.
	EnterLoop(c *Code)
}

// Reset makes the block empty, for another block of guest code: Arch and
// Flags stay.
func (b *Block) Reset() {
	b.C.Truncate(0, 0)
	b.C.Grow(4096)
	b.Locals = b.Locals[:0]
	b.Reg, b.Dirty, b.Used, b.regs = [32]uint32{}, 0, 0, b.regs[:0]
	b.Loop, b.SelfLoop, b.nAt = false, false, b.nAt[:0]
	b.Targets = nil // the caller of Finish keeps them
	b.fkinds, b.packed, b.refunds = 0, false, b.refunds[:0]
	b.vl, b.vs, b.il, b.jl = [8]uint32{}, b.vs[:0], b.il[:0], b.jl[:0]
	b.fl[0], b.fl[1] = b.fl[0][:0], b.fl[1][:0]
	b.ResetTmp()
}

// Local is a new local of type ty.
func (b *Block) Local(ty byte) uint32 {
	b.Locals = append(b.Locals, ty)
	return 2 + uint32(len(b.Locals)) - 1
}

// TmpI32 is a scratch local of i32, another each time until ResetI32 or
// ResetTmp; TmpI64, one of i64, and TmpF one of f32 or f64, until ResetTmp.
func (b *Block) TmpI32() uint32 {
	if b.iln == len(b.il) {
		b.il = append(b.il, b.Local(I32))
	}
	b.iln++
	return b.il[b.iln-1]
}

func (b *Block) TmpI64() uint32 {
	if b.jln == len(b.jl) {
		b.jl = append(b.jl, b.Local(I64))
	}
	b.jln++
	return b.jl[b.jln-1]
}

func (b *Block) TmpF(double bool) uint32 {
	j, ty := 0, byte(F32)
	if double {
		j, ty = 1, F64
	}
	if b.fln[j] == len(b.fl[j]) {
		b.fl[j] = append(b.fl[j], b.Local(ty))
	}
	b.fln[j]++
	return b.fl[j][b.fln[j]-1]
}

// TmpV128 is a scratch local of v128, another each time until ResetTmp.
func (b *Block) TmpV128() uint32 {
	if b.vsn == len(b.vs) {
		b.vs = append(b.vs, b.Local(V128))
	}
	b.vsn++
	return b.vs[b.vsn-1]
}

// Tmp is a scratch local of type ty, another each time until ResetTmp.
func (b *Block) Tmp(ty byte) uint32 {
	switch ty {
	case I32:
		return b.TmpI32()
	case I64:
		return b.TmpI64()
	case F32:
		return b.TmpF(false)
	case F64:
		return b.TmpF(true)
	}
	return b.TmpV128()
}

// TmpV is scratch local k of v128, the same each time.
func (b *Block) TmpV(k int) uint32 {
	if b.vl[k] == 0 {
		b.vl[k] = b.Local(V128) + 1
	}
	return b.vl[k] - 1
}

// ResetI32 gives back the scratch locals of i32, and ResetTmp those that
// are taken in turn, of every type: at the start of an instruction.
func (b *Block) ResetI32() { b.iln = 0 }
func (b *Block) ResetTmp() { b.iln, b.jln, b.fln, b.vsn = 0, 0, [2]int{}, 0 }

// Get pushes guest register n, loading it the first time.
func (b *Block) Get(n int) {
	c := &b.C
	if b.Loop {
		// The block's start loads it.
		if b.Reg[n] == 0 {
			b.regLocal(n)
		}
		b.Used |= 1 << n
		c.LocalGet(b.Reg[n] - 1)
		return
	}
	if b.Reg[n] == 0 {
		l := b.regLocal(n)
		c.LocalGet(LRegs)
		c.Mem(I64Load, 0, 3, b.Arch.RegOff[n])
		c.LocalTee(l)
		return
	}
	c.LocalGet(b.Reg[n] - 1)
}

// regLocal gives guest register n its local.
func (b *Block) regLocal(n int) uint32 {
	l := b.Local(I64)
	b.Reg[n] = l + 1
	b.regs = append(b.regs, uint8(n))
	return l
}

// Set pops a value into guest register n.
func (b *Block) Set(n int) {
	if b.Reg[n] == 0 {
		b.regLocal(n)
	}
	b.C.LocalSet(b.Reg[n] - 1)
	b.Dirty |= 1 << n
}

// A Snap is what a Block knew before an instruction, to forget what it
// began of one that the translator then could not translate.
type Snap struct {
	dirty, used, fkinds                    uint32
	regs, code, depth, targets, refundsLen int
}

func (b *Block) Save() Snap {
	return Snap{b.Dirty, b.Used, b.fkinds, len(b.regs), b.C.Len(), b.C.Depth(), len(b.Targets), len(b.refunds)}
}

func (b *Block) Restore(s Snap) {
	// The registers that got a local since have none again.
	for _, n := range b.regs[s.regs:] {
		b.Reg[n] = 0
	}
	b.regs = b.regs[:s.regs]
	b.Dirty, b.Used, b.fkinds = s.dirty, s.used, s.fkinds
	b.C.Truncate(s.code, s.depth)
	b.Targets, b.refunds = b.Targets[:s.targets], b.refunds[:s.refundsLen]
}

// Target notes a branch to offset at of the page, if it is in it.
func (b *Block) Target(at int64) {
	if at >= 0 && at < 4096 {
		b.Targets = append(b.Targets, uint64(at))
	}
}

// Begin opens the block's code: for a loop, its start, which charges the
// budget for all of the block each time round, or leaves at offset off of
// the page, where the block starts. tmp is a local of i64. A loop's flags
// are as Flags.EnterLoop leaves them, which the translator has to know
// before.
func (b *Block) Begin(off int64, tmp uint32) {
	c := &b.C
	c.Block(Void) // where exits go
	c.Block(Void) // where ExitIn's go
	if !b.Loop {
		return
	}
	c.Loop(Void)
	c.I32Const(0)
	c.Mem(I64Load, 1, 3, BudgetAt)
	c.LocalTee(tmp)
	b.nAt = append(b.nAt, c.I64ConstFixed(0))
	c.Op(I64LtS)
	c.If(Void)
	b.ExitIn(-1, off, ResultShort)
	c.End()
	c.I32Const(0)
	c.LocalGet(tmp)
	b.nAt = append(b.nAt, c.I64ConstFixed(0))
	c.Op(I64Sub)
	c.Mem(I64Store, 1, 3, BudgetAt)
}

// Again branches to the start of the loop that the block is, for another
// time round.
func (b *Block) Again() { b.C.Br(uint32(b.C.Depth() - 3)) }

// leave sets what the exit leaves and branches to the block's last code.
func (b *Block) leave(pc func(), code int32, done int) {
	c := &b.C
	pc()
	c.LocalSet(b.XPC)
	c.I32Const(code)
	c.LocalSet(b.XCode)
	if done < 0 {
		c.I64Const(0)
	} else {
		b.refunds = append(b.refunds, refund{c.I64ConstFixed(0), done})
	}
	c.LocalSet(b.XRefund)
	k := b.Flags.FlagKind()
	b.fkinds |= 1 << k
	c.I32Const(int32(k))
	c.LocalSet(b.XFK)
	if c.Depth() < 1 {
		panic("wasm: an exit outside the block's code")
	}
	c.Br(uint32(c.Depth() - 1))
}

// Exit leaves the block before its end, with done of its instructions
// run, at the pc that pc pushes, with result code.
func (b *Block) Exit(done int, pc func(), code int32) { b.leave(pc, code, done) }

// ExitEnd leaves the block at its end.
func (b *Block) ExitEnd(pc func(), code int32) { b.leave(pc, code, -1) }

// ExitIn leaves the block with done of its instructions run, or at its end
// if done is less than zero, at offset off of the page (or past it, in the
// page after), with result code: as an i32 that unpack makes the exit of,
// which is less code than one.
func (b *Block) ExitIn(done int, off int64, code int32) {
	c := &b.C
	if off < 0 || off > 0x1fff || code < 0 || code > 7 || done > 255 || c.Depth() < 2 {
		b.leave(func() { c.LocalGet(LPage); c.I64Const(off); c.Op(I64Add) }, code, done)
		return
	}
	k := b.Flags.FlagKind()
	b.fkinds |= 1 << k
	v := int32(off) | code<<13 | int32(k)<<24
	if done < 0 {
		v |= 1 << (24 + b.Arch.KindBits)
	} else {
		v |= int32(done) << 16
	}
	c.I32Const(v)
	c.LocalSet(b.XK)
	c.Br(uint32(c.Depth() - 2))
	b.packed = true
}

// unpack is where the exits of ExitIn go: it sets what they leave, from
// XK, for the block's last code.
func (b *Block) unpack() {
	c := &b.C
	field := func(shift, mask int32) {
		c.LocalGet(b.XK)
		if shift > 0 {
			c.I32Const(shift)
			c.Op(I32ShrU)
		}
		c.I32Const(mask)
		c.Op(I32And)
	}
	bits := int32(b.Arch.KindBits)
	c.LocalGet(LPage)
	field(0, 0x1fff)
	c.Op(I64ExtendI32U, I64Add)
	c.LocalSet(b.XPC)
	field(13, 7)
	c.LocalSet(b.XCode)
	field(24, 1<<bits-1)
	c.LocalSet(b.XFK)
	// The refund: none at the end, else of what was not run.
	c.I64Const(0)
	b.refunds = append(b.refunds, refund{c.I64ConstFixed(0), 0})
	field(16, 0xff)
	c.Op(I64ExtendI32U, I64Sub)
	field(24+bits, 1)
	c.Select()
	c.LocalSet(b.XRefund)
}

// tail is the block's last code, where every exit goes.
func (b *Block) tail(n int) {
	c := &b.C
	for r := range 32 {
		if b.Dirty&(1<<r) != 0 {
			c.LocalGet(LRegs)
			c.LocalGet(b.Reg[r] - 1)
			c.Mem(I64Store, 0, 3, b.Arch.RegOff[r])
		}
	}
	for k := uint32(1); k < 1<<b.Arch.KindBits; k++ {
		if b.fkinds&(1<<k) == 0 {
			continue
		}
		c.LocalGet(b.XFK)
		c.I32Const(int32(k))
		c.Op(I32Eq)
		c.If(Void)
		b.Flags.StoreFlags(k)
		c.End()
	}
	c.LocalGet(LRegs)
	c.LocalGet(b.XPC)
	c.Mem(I64Store, 0, 3, b.Arch.PC)
	// The budget: a loop charged it at its start, each time round; a
	// block that is not one charges what ran of it here.
	c.I32Const(0)
	c.I32Const(0)
	c.Mem(I64Load, 1, 3, BudgetAt)
	c.LocalGet(b.XRefund)
	if !b.Loop {
		c.I64Const(-int64(n))
		c.Op(I64Add)
	}
	c.Op(I64Add)
	c.Mem(I64Store, 1, 3, BudgetAt)
	Chain(c, LRegs, b.XPC, b.XCode, b.E, b.Arch.Align)
}

// Finish closes the block, of n instructions made from span bytes of the
// page, and returns its function.
func (b *Block) Finish(n, span int) Func {
	c := &b.C
	if b.Loop {
		for _, at := range b.nAt {
			c.PatchFixed(at, int64(n))
		}
		c.End()
	}
	c.End()
	if b.packed {
		b.unpack()
	}
	for _, r := range b.refunds {
		c.PatchFixed(r.at, int64(n-r.done))
	}
	c.End()
	b.tail(n)
	c.End()
	f := new(Code)
	f.Grow(64 + 8*32 + c.Len())
	if !b.Loop {
		// The budget first: the block runs whole, or the host runs what
		// is left of it.
		f.I32Const(0)
		f.Mem(I64Load, 1, 3, BudgetAt)
		f.I64Const(int64(n))
		f.Op(I64LtS)
		f.If(Void)
		f.I32Const(ResultShort)
		f.Return()
		f.End()
	} else {
		b.Flags.EnterLoop(f)
	}
	// The registers that the block changes, and in a loop those it reads.
	for r := range 32 {
		if (b.Dirty|b.Used)&(1<<r) != 0 {
			f.LocalGet(LRegs)
			f.Mem(I64Load, 0, 3, b.Arch.RegOff[r])
			f.LocalSet(b.Reg[r] - 1)
		}
	}
	f.Append(c)
	return Func{Locals: slices.Clone(b.Locals), Code: f, Span: span}
}
