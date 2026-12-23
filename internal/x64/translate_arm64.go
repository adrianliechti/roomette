package x64

import (
	"math/bits"
	"slices"
	"unsafe"

	x "golang.org/x/arch/x86/x86asm"
)

// A tinst is one guest instruction of the block being translated.
type tinst struct {
	off  int // in the page
	inst x.Inst
	tail []byte // what the instruction has of the page after the block's
	// The flags that something reads after the instruction before
	// anything sets them, and of those the ones that it may set: what
	// its code has to compute of the flags (liveness).
	live, need uint8
}

// A late stub is code that the block's straight path jumps to: it is
// emitted after the path.
type late struct {
	kind   uint8
	at     int   // the branch on the path that leads here
	k      int   // the block's instructions retired before the stub runs
	target int64 // lateTaken, lateChain: where to, from the start of the page
	off    int   // else: the instruction
	resume int   // lateMiss: where the instruction's code starts
	va     uint32
	size   uint8
	write  bool
	align  bool
	carry  bool // the sense of the host's carry on the path there
	linked bool // lateChain: the jump already goes to the target's block
	// lateStack: the branch for an access that ends in the next page, if
	// there is one, and where the path goes on once the page is found.
	at2, join int
	first     int // lateGroup: the leader
	// lateSlow: the access that an ordered one makes where it may not
	// acquire or release (order_arm64.go); join is where the path goes
	// on.
	slow func()
	code func() // lateCode: emits the stub
}

const (
	lateMiss   = iota // an address is not in the table
	lateBudget        // the budget does not cover the block
	lateTaken         // a conditional branch is taken
	lateChain         // the target's block is not known yet
	lateStep          // the instruction is the interpreter's after all
	lateFP            // the host's control of floating point is still in place
	lateStack         // an address of the stack is not in the page that the state remembers
	lateGroup         // the bytes of a group are not in one page of the table
	lateSlow          // an ordered access is misaligned
	lateCode          // a way of the translator's own (late.code)
)

type translator struct {
	asm
	e      *engine
	base   uintptr // host address of the first word
	pg     *page
	n      int // instructions translated
	resume int // where the code of the instruction being translated starts
	ti     *tinst
	// The host's carry flag is the guest's as it is. Between blocks, and
	// after a subtraction, it is the guest's inverted.
	carry bool
	// Of the instruction being translated: it has looked at the table,
	// and has inverted the carry after that.
	looked, again bool
	// The address that ea computed last is the stack pointer's, with or
	// without a displacement.
	sp bool
	// The instruction being translated is one step among the guest's CPUs
	// (lockable).
	locked bool
	// The guest's control of floating point is known to be in place: an
	// instruction found it so, and nothing since can have left for Go,
	// which puts the host's back.
	fpOn bool
	// Of the instruction being translated: the flags that it has to
	// compute, and whether PF or AF is among them.
	need   uint8
	parity bool
	// The groups of the block (groups.go), the group of each
	// instruction's access, and the bytes that it has of it. plain says
	// that the code being made is the copy without them, and at and
	// carryAt have where each of its instructions starts and the sense of
	// the carry there. grouped is the register that ea has just put the
	// address of the instruction's access in that is in a group.
	groups  []group
	in      []int8
	reach   []int32
	sizes   []uint8
	plain   bool
	at      []int
	carryAt []bool
	grouped uint32
	// page is the register with what the last look at the table found:
	// the host's address of the page, or of a group's bytes less the
	// guest's. stray says that an access in a group looked for itself.
	page  uint32
	stray bool
	late  []late
	exits []int
	// The opmask register that the instruction before wrote and a general
	// register has (translate_evex_arm64.go), and the one that the
	// instruction being translated writes so.
	kIn, kOut kHold
	// How the guest's accesses are ordered (order.go). rip is where in its
	// page the address that address computed last is, if it is relative to
	// the instruction pointer, and known where the one that lookup found
	// last is, if the translator knows: -1 if not.
	order      ordering
	rip, known int64

	// The stubs that leave the block go to a segment of their own
	// (Code.cold), so that the paths of blocks that run follow each other
	// in the code (coldStub). While they are emitted, w and base are
	// theirs, and the path's are hot and hotBase.
	coldOn, inCold    bool
	hot, coldW        []uint32
	hotBase, coldBase uintptr
}

// toCold has the words that follow go to the stubs' segment, and toHot to
// the path's.
func (t *translator) toCold() {
	if !t.inCold {
		t.hot, t.w, t.base, t.inCold = t.w, t.coldW, t.coldBase, true
	}
}

func (t *translator) toHot() {
	if t.inCold {
		t.coldW, t.w, t.base, t.inCold = t.w, t.hot, t.hotBase, false
	}
}

// hotWord returns the word at of the path.
func (t *translator) hotWord(at int) *uint32 {
	if t.inCold {
		return &t.hot[at]
	}
	return &t.w[at]
}

// coldStub says whether the stub of l goes to the stubs' segment: if it
// leaves the block, and its branch, which is on the path, is not a TBZ or
// TBNZ, which reach 32 KiB.
func (t *translator) coldStub(l late) bool {
	switch l.kind {
	case lateChain, lateMiss, lateStep, lateBudget, lateCode:
		return t.coldOn && *t.hotWord(l.at)&0x7e000000 != 0x36000000
	}
	return false
}

// bindLate makes the branch at at of the path go to the next word, in
// either segment.
func (t *translator) bindLate(at int) {
	if !t.inCold {
		t.bind(at)
		return
	}
	w := &t.hot[at]
	d := uint32((int64(t.base+uintptr(4*len(t.w))) - int64(t.hotBase+uintptr(4*at))) >> 2)
	switch {
	case *w&0x7c000000 == 0x14000000: // B, BL
		*w = *w&0xfc000000 | d&0x03ffffff
	case *w&0x7e000000 == 0x36000000:
		panic("x64: a test bit and branch to another segment")
	default: // B.cond, CBZ, CBNZ: the segments are near (segmentsNear)
		*w = *w&^(0x7ffff<<5) | d&0x7ffff<<5
	}
}

// jumpAbs emits a branch to a host address.
func (t *translator) jumpAbs(target uintptr) {
	here := t.base + uintptr(4*len(t.w))
	t.emit(0x14000000 | uint32((int64(target)-int64(here))>>2)&0x03ffffff)
}

// call emits a call of a stub of the engine's. It changes hOff, which is
// the host's link register.
func (t *translator) call(target uintptr) {
	here := t.base + uintptr(4*len(t.w))
	t.emit(0x94000000 | uint32((int64(target)-int64(here))>>2)&0x03ffffff)
}

// exit emits the way out to the engine through exit d.
func (t *translator) exit(d exitDesc) int {
	d.carry = t.carry
	id := t.e.exits.add(d)
	t.exits = append(t.exits, id)
	t.movImm(hB, uint64(id))
	t.jumpAbs(t.e.exitCommon)
	return id
}

// pcConst loads the guest address that is off from the start of the block's
// page into r: the address of the page as the guest has it now, plus off.
func (t *translator) pcConst(r uint32, off int64) { t.addImm(true, r, hPg, off, hB) }

// cfinv inverts the host's carry flag. Without the instruction for it, it
// uses hB.
func (t *translator) cfinv() {
	if hostFlagM {
		t.emit(0xd500401f)
		return
	}
	t.mrsNZCV(hB)
	t.logic(opEORi, opEOR, true, hB, hB, 1<<29, hA)
	t.msrNZCV(hB)
}

// inverted makes the host's carry the guest's inverted, which is what
// conditions and other blocks take it for; direct makes it the guest's own.
func (t *translator) inverted() { t.sense(false) }
func (t *translator) direct()   { t.sense(true) }

func (t *translator) sense(direct bool) {
	if t.carry == direct {
		return
	}
	t.cfinv()
	t.carry = direct
	// An instruction that starts again after a look at the table must
	// not invert the carry again.
	if t.looked {
		t.again = true
	} else {
		t.resume = t.pos()
	}
}

// fp makes sure that FPCR is the guest's before an instruction that
// computes with floating point, or reads or writes its control. It comes
// first in the instruction's code, so that the instruction finds out again
// if it starts again. It uses hB and hOff.
func (t *translator) fp() {
	if t.fpOn {
		return
	}
	t.fpOn = true
	t.load(8, hB, hSt, 8*slotFPOn)
	t.late = append(t.late, late{kind: lateFP, at: t.cbz(true, hB), carry: t.carry})
}

// The host's flags, as the masks of RMIF name them.
const (
	flagV = 1
	flagC = 2
	flagZ = 4
	flagN = 8
)

// flagBit makes one of the host's flags bit bit of register r. Without the
// instruction for it, it uses hA and hB.
func (t *translator) flagBit(flag, r, bit uint32) {
	pos := uint32(bits.TrailingZeros32(flag))
	if hostFlagM {
		t.emit(0xba000400 | (bit-pos)&63<<15 | r<<5 | flag)
		return
	}
	t.ubfx(true, hA, r, bit, 1)
	t.mrsNZCV(hB)
	t.bfi(hB, hA, 28+pos, 1)
	t.msrNZCV(hB)
}

// The conditions of the guest by the low four bits of its opcodes, as the
// host's when the carry is inverted. Parity has none.
var hostCond = [16]uint32{cVS, cVC, cLO, cHS, cEQ, cNE, cLS, cHI, cMI, cPL, 0xff, 0xff, cLT, cGE, cLE, cGT}

// cond returns the host's condition for the guest's cc. For parity it
// leaves a value in hA whose bit 0 says odd, and returns false.
func (t *translator) cond(cc uint32) (uint32, bool) {
	switch cc {
	case 10, 11:
		t.rrsr(opEOR, false, hA, hPF, hPF, 1, 4)
		t.rrsr(opEOR, false, hA, hA, hA, 1, 2)
		t.rrsr(opEOR, false, hA, hA, hA, 1, 1)
		return 0, false
	case 2, 3:
		// Below, or not: the carry alone, in either sense.
		if t.carry {
			return hostCond[cc] ^ 1, true
		}
	case 6, 7:
		t.inverted()
	}
	return hostCond[cc], true
}

// gpr returns the general register that r is all or part of, how many
// bytes of it, and whether those are its second byte.
func gpr(r x.Reg) (g uint32, n int, high, ok bool) {
	i, w, shift := RegInfo(r)
	return uint32(i), w, shift != 0, i >= 0
}

// widthOf is how many bytes operand a of i has.
func widthOf(i *x.Inst, a x.Arg) int {
	switch a := a.(type) {
	case x.Reg:
		_, n, _ := RegInfo(a)
		return n
	case x.Mem:
		return i.MemBytes
	}
	return i.DataSize / 8
}

// eaInto computes the guest address of m in d, without a segment's base.
// d may be one of the registers that m names. It uses hB.
func (t *translator) eaInto(d uint32, m x.Mem) bool {
	i := &t.ti.inst
	if m.Base == x.RIP || m.Base == x.EIP {
		t.pcConst(d, int64(t.ti.off+i.Len)+m.Disp)
	} else {
		base, index := -1, -1
		if m.Base != 0 {
			if base, _, _ = RegInfo(m.Base); base < 0 {
				return false
			}
		}
		if m.Index != 0 {
			if index, _, _ = RegInfo(m.Index); index < 0 {
				return false
			}
		}
		scale := uint32(bits.TrailingZeros8(m.Scale | 8))
		switch {
		case base >= 0 && index >= 0:
			t.rrs(opADD, true, d, uint32(base), uint32(index), scale)
			t.addImm(true, d, d, m.Disp, hB)
		case base >= 0:
			t.addImm(true, d, uint32(base), m.Disp, hB)
		case index >= 0:
			t.lsl(true, d, uint32(index), scale)
			t.addImm(true, d, d, m.Disp, hB)
		default:
			t.movImm(d, uint64(m.Disp))
		}
	}
	if i.AddrSize == 32 {
		t.mov(false, d, d)
	}
	return i.AddrSize != 16
}

// ea returns a register with the guest address of m: its base register if
// that is all there is to it, else hA.
func (t *translator) ea(m x.Mem) (uint32, bool) {
	t.grouped = noReg
	if !t.plain && t.in[t.n] >= 0 {
		if _, disp, ok := groupable(&t.ti.inst); ok && disp == m.Disp {
			// The offset that a member of a group adds to what the
			// leader found is the guest's address.
			va, ok := t.address(m, hOff)
			t.grouped = va
			return va, ok
		}
	}
	return t.address(m, hA)
}

// address is ea without groups, into d.
func (t *translator) address(m x.Mem, d uint32) (uint32, bool) {
	fs := m.Segment == x.FS || m.Segment == x.GS
	t.sp = !fs && m.Base == x.RSP && m.Index == 0 && t.ti.inst.AddrSize == 64
	t.rip = -1
	if !fs && (m.Base == x.RIP || m.Base == x.EIP) && m.Index == 0 && t.ti.inst.AddrSize == 64 {
		t.rip = (int64(t.ti.off+t.ti.inst.Len) + m.Disp) & 0xfff
	}
	if !fs && m.Index == 0 && m.Disp == 0 && t.ti.inst.AddrSize == 64 && m.Base >= x.RAX && m.Base <= x.R15 {
		return uint32(m.Base - x.RAX), true
	}
	if !t.eaInto(d, m) {
		return 0, false
	}
	if fs {
		s := slotFS
		if m.Segment == x.GS {
			s = slotGS
		}
		t.load(8, hB, hSt, 8*s)
		t.rrr(opADD, true, d, d, hB)
	}
	return d, true
}

// lookup turns the guest address in va into the host's, for an access of
// size bytes: the page is in hB then, and hOff is where in it. It uses hC
// and changes no flag.
func (t *translator) lookup(va uint32, size int, write, align bool) {
	t.known, t.rip = t.rip, -1
	if g := t.grouped; g != noReg {
		t.grouped = noReg
		gr := &t.groups[t.in[t.n]]
		if g == va && (!align || alignedMove(&t.ti.inst)) && (!write || gr.write) && size <= int(t.sizes[t.n]) {
			// The leader has found the page: its host address less the
			// guest's is in hG or the state, and the guest's address is
			// the offset to that. A move that has to be aligned may
			// fault still, and keeps the flags for that (liveness).
			if align {
				t.looked = true
				t.logic(opANDi, opAND, true, hC, va, uint64(max(size, 16)-1), hB)
				t.late = append(t.late, late{kind: lateMiss, at: t.cbnz(true, hC), k: t.n, off: t.ti.off, resume: t.resume,
					va: va, size: uint8(size), write: write, align: align, carry: t.carry})
			}
			t.sp = false
			t.page = hG
			if gr.slot != 0 {
				t.load(8, hB, hSt, 8*(slotGroup+gr.slot))
				t.page = hB
			}
			t.mov(true, hOff, va)
			return
		}
	}
	t.strayed()
	t.page = hB
	if va == hOff {
		// ea's for an access of a group, which looks for itself after
		// all: a leader's that has to be aligned, say.
		t.mov(true, hA, hOff)
		va = hA
	}
	if t.again {
		panic("x64: a look at the table after the carry was inverted")
	}
	t.looked = true
	stack := t.sp
	t.sp = false
	miss := func(at int) {
		t.late = append(t.late, late{kind: lateMiss, at: at, k: t.n, off: t.ti.off, resume: t.resume,
			va: va, size: uint8(size), write: write, align: align, carry: t.carry})
	}
	if align {
		// Aligned to its size: 16 bytes, or 32.
		t.logic(opANDi, opAND, true, hC, va, uint64(max(size, 16)-1), hB)
		miss(t.cbnz(true, hC))
	}
	if stack {
		t.lookupStack(va, size, write)
		return
	}
	t.ubfx(true, hB, va, 12, tlbBits)
	t.rrs(opADD, true, hB, hSt, hB, 5)
	tag := tlbOff
	if write {
		tag += 8
	}
	t.load(8, hOff, hB, tag)
	// What is left is where in the page the address is, if the page is
	// the entry's; anything else has a bit above the twelve of a place in
	// a page, and still has one with the access's last byte added: the
	// sum does not wrap around to a small number (emptyTag says why).
	t.rrr(opEOR, true, hOff, hOff, va)
	if size > 1 {
		t.addImm(true, hC, hOff, int64(size-1), hC)
		t.lsr(true, hC, hC, 12)
	} else {
		t.lsr(true, hC, hOff, 12)
	}
	miss(t.cbnz(true, hC))
	t.load(8, hB, hB, tlbOff+16)
}

// lead looks up the page of the bytes of group g, before its leader i:
// the state then has the host's address of them less the guest's. If the
// table does not have them all in one page, the rest of the block runs
// from the copy without groups.
func (t *translator) lead(g *group, i int) {
	t.addImm(true, hA, uint32(g.lead.base), g.low, hB)
	t.ubfx(true, hB, hA, 12, tlbBits)
	t.rrs(opADD, true, hB, hSt, hB, 5)
	tag := tlbOff
	if g.write {
		tag += 8
	}
	t.load(8, hOff, hB, tag)
	t.rrr(opEOR, true, hOff, hOff, hA)
	t.addImm(true, hC, hOff, g.high-g.low-1, hC)
	t.lsr(true, hC, hC, 12)
	t.late = append(t.late, late{kind: lateGroup, at: t.cbnz(true, hC), first: i, carry: t.carry})
	t.load(8, hB, hB, tlbOff+16)
	t.rrr(opADD, true, hB, hB, hOff)
	if g.slot == 0 {
		t.rrr(opSUB, true, hG, hB, hA)
	} else {
		t.rrr(opSUB, true, hB, hB, hA)
		t.store(8, hB, hSt, 8*(slotGroup+g.slot))
	}
}

// strayed notes an access of the table that is not a group's, by an
// instruction whose access was to be one: the flags were not kept for it
// to fault (liveness), and the block is made again without groups.
func (t *translator) strayed() {
	if !t.plain && t.in[t.n] >= 0 && t.groups[t.in[t.n]].first != t.n {
		t.stray = true
	}
}

// lookupStack is lookup for an address that the stack pointer gives. Most
// of them are in the page that the stack was last written in, and the
// state remembers that page: its number and where the host has it. That
// takes no look at the table, and what it loads does not wait for the
// address. Any other page is looked for in the table by a stub, which also
// remembers it if it may be written to.
func (t *translator) lookupStack(va uint32, size int, write bool) {
	t.known, t.rip = -1, -1
	t.strayed()
	t.page = hB
	t.looked = true
	t.pair(true, hC, hB, hSt, 8*slotStack)
	t.rrsr(opEOR, true, hC, hC, va, 1, 12)
	other := t.cbnz(true, hC)
	join := t.pos()
	t.logic(opANDi, opAND, true, hOff, va, 0xfff, hC)
	across := -1
	if size > 1 {
		t.addImm(true, hC, hOff, int64(size-1), hC)
		across = t.tbnz(hC, 12)
	}
	t.late = append(t.late, late{kind: lateStack, at: other, at2: across, join: join, k: t.n, off: t.ti.off, resume: t.resume,
		va: va, size: uint8(size), write: write, carry: t.carry})
}

// A place is where an operand is: all or part of a general register, or
// memory that lookup has found.
type place struct {
	reg  uint32
	n    int
	high bool
	mem  bool
	// The host's atomic instruction has stored what the guest's does
	// (openLocked): put has nothing to store.
	locked bool
}

// open makes operand a of n bytes ready to be read, and written if write.
// It returns a register that has the operand in its low n bytes, with
// anything above them: the guest's register itself, or tmp.
func (t *translator) open(a x.Arg, n int, write bool, tmp uint32) (p place, v uint32, ok bool) {
	switch a := a.(type) {
	case x.Reg:
		g, w, high, ok := gpr(a)
		if !ok || w != n {
			return p, 0, false
		}
		p = place{reg: g, n: n, high: high}
		if high {
			t.ubfx(false, tmp, g, 8, 8)
			return p, tmp, true
		}
		return p, g, true
	case x.Mem:
		if n != 1 && n != 2 && n != 4 && n != 8 {
			return p, 0, false
		}
		va, ok := t.ea(a)
		if !ok {
			return p, 0, false
		}
		t.lookup(va, n, write, false)
		t.loadx(n, tmp, t.page, hOff)
		return place{n: n, mem: true}, tmp, true
	}
	return p, 0, false
}

// put writes the low bytes of src to p.
func (t *translator) put(p place, src uint32) {
	switch {
	case p.locked:
	case p.mem:
		t.storex(p.n, src, t.page, hOff)
	case p.n == 8:
		t.mov(true, p.reg, src)
	case p.n == 4:
		t.mov(false, p.reg, src)
	case p.high:
		t.bfi(p.reg, src, 8, 8)
	default:
		t.bfi(p.reg, src, 0, uint32(8*p.n))
	}
}

// value returns a register with operand a of n bytes in its low bytes, as
// open does, for an operand that is only read: also an immediate.
func (t *translator) value(a x.Arg, n int, tmp uint32) (uint32, bool) {
	if imm, ok := a.(x.Imm); ok {
		t.movImm(tmp, uint64(imm)&Mask(n))
		return tmp, true
	}
	_, v, ok := t.open(a, n, false, tmp)
	return v, ok
}

// lockable says whether translated code does i, an instruction that is one
// step among the guest's CPUs, with one of the host's atomic instructions:
// LDADD, LDCLR, LDEOR, LDSET, SWP or CAS, ordered both ways as a barrier,
// as the guest's are. Their operand has to be aligned to its size, or the
// interpreter does it after all.
func lockable(i *x.Inst) bool {
	switch i.Op {
	case x.ADD, x.SUB, x.AND, x.OR, x.XOR, x.INC, x.DEC, x.NOT, x.XCHG, x.XADD, x.CMPXCHG:
		return hostLSE
	case x.BTS, x.BTR, x.BTC:
		_, constant := i.Args[1].(x.Imm)
		return hostLSE && constant
	}
	return false
}

// lockedAddress puts the host's address of memory operand m of n bytes in
// hOff, for one of the host's atomic instructions.
func (t *translator) lockedAddress(m x.Mem, n int) bool {
	va, ok := t.ea(m)
	if !ok {
		return false
	}
	if n > 1 {
		t.logic(opANDi, opAND, true, hC, va, uint64(n-1), hB)
		t.late = append(t.late, late{kind: lateStep, at: t.cbnz(true, hC), k: t.n, off: t.ti.off, carry: t.carry})
	}
	t.lookup(va, n, true, false)
	t.rrr(opADD, true, hOff, t.page, hOff)
	return true
}

// lseSize is the size field of the host's atomic instructions for n bytes.
func lseSize(n int) uint32 { return uint32(bits.TrailingZeros(uint(n))) << 30 }

// openLocked is open for the memory operand of i, an ALU instruction that is
// one step among the guest's CPUs (lockable): the host's atomic instruction
// stores what i stores, and leaves what the operand had in hT0, from which
// alu computes the flags.
func (t *translator) openLocked(i *x.Inst, n int) (place, uint32, bool) {
	m, ok := i.Args[0].(x.Mem)
	if !ok {
		return place{}, 0, false
	}
	// What the host's instruction adds (LDADD), clears (LDCLR), flips
	// (LDEOR) or sets (LDSET).
	s, opc := uint32(hT1), uint32(0)
	switch i.Op {
	case x.INC:
		t.movImm(hT1, 1)
	case x.DEC:
		t.movImm(hT1, ^uint64(0))
	case x.NOT:
		t.movImm(hT1, ^uint64(0))
		opc = 2
	default:
		v, ok := t.value(i.Args[1], n, hT1)
		if !ok {
			return place{}, 0, false
		}
		s = v
		switch i.Op {
		case x.SUB:
			t.rrr(opSUB, true, hT1, zr, v)
			s = hT1
		case x.AND:
			t.rrr(opORN, true, hT1, zr, v)
			s, opc = hT1, 1
		case x.XOR:
			opc = 2
		case x.OR:
			opc = 3
		}
	}
	if !t.lockedAddress(m, n) {
		return place{}, 0, false
	}
	t.emit(0x38e00000 | lseSize(n) | s<<16 | opc<<12 | hOff<<5 | hT0) // LDADDAL and its kin
	return place{n: n, mem: true, locked: true}, hT0, true
}

// result is the register that an instruction computes into: the guest's
// own if all of it, or its low half, is what the instruction writes.
func (p place) result() uint32 {
	if !p.mem && p.n >= 4 {
		return p.reg
	}
	return hT2
}

// arith is the code of an addition or subtraction with flags: of a and b,
// or of a and the constant imm if b is none. sub says which; with carry
// the guest's carry goes in. The result is in d.
func (t *translator) arith(wide, sub, withCarry bool, d, a, b uint32, imm int64) {
	const none = 0xff
	if b == none {
		switch {
		case withCarry && imm == 0:
			b = zr
		case withCarry || imm >= 1<<12 || imm <= -1<<12:
			t.movImm(hA, uint64(imm))
			b = hA
		}
	}
	op := uint32(opADDS)
	switch {
	case withCarry && sub:
		op = opSBCS
	case withCarry:
		op = opADCS
	case sub:
		op = opSUBS
	}
	switch {
	case b != none:
		t.rrr(op, wide, d, a, b)
	case imm >= 0:
		t.addsImm(wide, sub, d, a, uint32(imm))
	default:
		// The same carry and overflow as with the immediate itself.
		t.addsImm(wide, !sub, d, a, uint32(-imm))
	}
	t.carry = !sub
}

const noReg = 0xff

// auxiliary notes what the guest's AF comes from, before an addition or
// subtraction of a and b, or of a and imm, changes either.
func (t *translator) auxiliary(a, b uint32, imm int64) {
	switch {
	case b != noReg:
		t.rrr(opEOR, true, hAF, a, b)
	case imm&16 != 0:
		t.logic(opEORi, opEOR, true, hAF, a, 16, hA)
	default:
		t.mov(true, hAF, a)
	}
}

// compute emits d = a + b, or a - b, for registers with operands of n
// bytes, with all the flags of it but parity, which is the caller's to
// note from the result.
func (t *translator) compute(n int, sub bool, d, a, b uint32) {
	t.rrr(opEOR, true, hAF, a, b)
	if n >= 4 {
		t.arith(n == 8, sub, false, d, a, b, 0)
		return
	}
	// The operands at the top of a word, as alu has them.
	shift := uint32(32 - 8*n)
	o := uint32(opADDS)
	if sub {
		o = opSUBS
	}
	t.lsl(false, hA, a, shift)
	t.rrs(o, false, hA, hA, b, shift)
	t.lsr(false, d, hA, shift)
	t.carry = !sub
}

// alu translates the instructions of two operands that set the flags by
// their result, and the ones of one operand that are like them.
func (t *translator) alu(i *x.Inst, n int) bool {
	op := i.Op
	dst, src := i.Args[0], i.Args[1]
	writes := op != x.CMP && op != x.TEST
	unary := op == x.INC || op == x.DEC || op == x.NEG || op == x.NOT
	narrow := n < 4
	if n != 1 && n != 2 && n != 4 && n != 8 {
		return false
	}
	switch op {
	case x.ADC:
		t.direct()
	case x.SBB:
		t.inverted()
	}
	var p place
	var a uint32
	var ok bool
	if t.locked {
		p, a, ok = t.openLocked(i, n)
	} else {
		p, a, ok = t.open(dst, n, writes, hT0)
	}
	if !ok {
		return false
	}
	if p.locked && (op == x.NOT || t.need == 0) {
		// Stored, and nothing reads the flags that it sets.
		return true
	}
	b, imm := uint32(noReg), int64(0)
	if v, isImm := src.(x.Imm); isImm {
		imm = signed(uint64(v), n)
	} else if !unary {
		if b, ok = t.value(src, n, hT1); !ok {
			return false
		}
	}
	wide := n == 8
	d := p.result()
	if op == x.NOT {
		t.rrr(opORN, wide, d, zr, a)
		if d != p.reg || p.mem {
			t.put(p, d)
		}
		return true
	}
	if t.need == 0 && op != x.ADC && op != x.SBB {
		// Nothing reads the flags before they are set again: the
		// result is all there is to compute.
		if !writes {
			return true
		}
		t.bare(op, wide, d, a, b, imm, n)
		if d != p.reg || p.mem || narrow {
			t.put(p, d)
		}
		return true
	}
	saved, zero := false, false
	switch op {
	case x.INC, x.DEC:
		imm = 1
		// The carry is not theirs to change, if anything reads it.
		if t.ti.live&fC != 0 {
			t.cset(hT1, cHS)
			saved = true
		}
	case x.NEG:
		a, b = zr, a
	}
	sub := op == x.SUB || op == x.CMP || op == x.SBB || op == x.DEC || op == x.NEG
	sense := t.carry
	switch op {
	case x.ADD, x.ADC, x.SUB, x.SBB, x.CMP, x.INC, x.DEC, x.NEG:
		switch {
		case !t.parity:
		case op == x.NEG:
			t.mov(true, hAF, b)
		default:
			t.auxiliary(a, b, imm)
		}
		if !narrow {
			if op == x.CMP {
				d = hPF
			}
			t.arith(wide, sub, op == x.ADC || op == x.SBB, d, a, b, imm)
			if d != hPF && t.parity {
				t.mov(true, hPF, d)
			}
			break
		}
		if op == x.ADC || op == x.SBB {
			// The operands at the top of 64 bits. Below the first one
			// an addition has ones, which pass the carry on to it, and
			// a subtraction zeros, which borrow from it.
			shift := uint32(64 - 8*n)
			d = hT2
			t.lsl(true, hT2, a, shift)
			if op == x.ADC {
				t.logic(opORRi, opORR, true, hT2, hT2, 1<<shift-1, hA)
			}
			if b == noReg {
				t.movImm(hA, uint64(imm)&Mask(n)<<shift)
			} else {
				t.lsl(true, hA, b, shift)
			}
			o := uint32(opADCS)
			if sub {
				o = opSBCS
			}
			t.rrr(o, true, hT2, hT2, hA)
			t.carry = !sub
			t.lsr(true, hT2, hT2, shift)
			t.mov(true, hPF, hT2)
			// Zero is the result's to say, not what is below it.
			t.addImm(true, hT1, hT2, -1, hT1)
			zero = true
			break
		}
		// The operands at the top of a word, so that the word's carry,
		// sign and overflow are theirs.
		shift := uint32(32 - 8*n)
		d = hT2
		if a == zr {
			t.movImm(hT2, 0)
		} else {
			t.lsl(false, hT2, a, shift)
		}
		o := uint32(opADDS)
		if sub {
			o = opSUBS
		}
		if b == noReg {
			t.movImm(hA, uint64(imm)&Mask(n)<<shift)
			t.rrr(o, false, hT2, hT2, hA)
		} else {
			t.rrs(o, false, hT2, hT2, b, shift)
		}
		t.carry = !sub
		switch {
		case op != x.CMP:
			t.lsr(false, hT2, hT2, shift)
			if t.parity {
				t.mov(true, hPF, hT2)
			}
		case t.parity:
			t.lsr(false, hPF, hT2, shift)
		}
	default:
		// AND, OR, XOR, TEST: no carry, no overflow, no auxiliary carry.
		if !narrow && (op == x.AND || op == x.TEST) {
			if op == x.TEST {
				d = hPF
			}
			if b == noReg {
				t.logic(opANDSi, opANDS, wide, d, a, uint64(imm), hA)
			} else {
				t.rrr(opANDS, wide, d, a, b)
			}
			t.carry = true
		} else {
			o, oi := uint32(opAND), uint32(opANDi)
			switch op {
			case x.OR:
				o, oi = opORR, opORRi
			case x.XOR:
				o, oi = opEOR, opEORi
			}
			if narrow {
				d = hT2
			}
			if b == noReg {
				t.logic(oi, o, wide, d, a, uint64(imm)&Mask(n), hA)
			} else {
				t.rrr(o, wide, d, a, b)
			}
			if narrow {
				// A comparison with zero of the result at the top of
				// a word: its sign and zero, and no borrow.
				t.lsl(false, hA, d, uint32(32-8*n))
				t.addsImm(false, true, zr, hA, 0)
				t.carry = false
			} else {
				t.rrr(opANDS, wide, zr, d, d)
				t.carry = true
			}
		}
		if t.parity {
			t.mov(true, hPF, d)
			t.mov(true, hAF, d)
		}
	}
	if writes && (d != p.reg || p.mem || narrow) {
		t.put(p, d)
	}
	if saved {
		t.flagBit(flagC, hT1, 0)
		t.carry = sense
	}
	if zero {
		t.flagBit(flagZ, hT1, 63)
	}
	return true
}

// bare computes what alu does without the flags: d = a op b, or a op imm
// if b is none, in n bytes.
func (t *translator) bare(op x.Op, wide bool, d, a, b uint32, imm int64, n int) {
	switch op {
	case x.INC:
		t.addImm(wide, d, a, 1, hA)
	case x.DEC:
		t.addImm(wide, d, a, -1, hA)
	case x.NEG:
		t.rrr(opSUB, wide, d, zr, a)
	case x.ADD, x.SUB:
		if op == x.SUB {
			imm = -imm
		}
		switch {
		case b == noReg && imm == 0:
			// Still a write, which clears the upper half of a register
			// of four bytes.
			t.mov(wide, d, a)
		case b == noReg:
			t.addImm(wide, d, a, imm, hA)
		case op == x.SUB:
			t.rrr(opSUB, wide, d, a, b)
		default:
			t.rrr(opADD, wide, d, a, b)
		}
	default:
		o, oi := uint32(opAND), uint32(opANDi)
		switch op {
		case x.OR:
			o, oi = opORR, opORRi
		case x.XOR:
			o, oi = opEOR, opEORi
		}
		if b == noReg {
			t.logic(oi, o, wide, d, a, uint64(imm)&Mask(n), hA)
		} else {
			t.rrr(o, wide, d, a, b)
		}
	}
}

// move translates MOV.
func (t *translator) move(i *x.Inst) bool {
	dst, src := i.Args[0], i.Args[1]
	n := widthOf(i, dst)
	if n != 1 && n != 2 && n != 4 && n != 8 {
		return false
	}
	if m, ok := dst.(x.Mem); ok {
		v := uint32(zr)
		if imm, isImm := src.(x.Imm); !isImm {
			if v, ok = t.value(src, n, hT0); !ok {
				return false
			}
		} else if uint64(imm)&Mask(n) != 0 {
			t.movImm(hT0, uint64(imm)&Mask(n))
			v = hT0
		}
		va, ok := t.ea(m)
		if !ok {
			return false
		}
		t.lookup(va, n, true, false)
		t.storex(n, v, t.page, hOff)
		return true
	}
	g, w, high, ok := gpr(dst.(x.Reg))
	if !ok || w != n {
		return false
	}
	p := place{reg: g, n: n, high: high}
	switch s := src.(type) {
	case x.Imm:
		if n >= 4 {
			t.movImm(g, uint64(s)&Mask(n))
			return true
		}
		t.movImm(hT0, uint64(s)&Mask(n))
		t.put(p, hT0)
	case x.Mem:
		va, ok := t.ea(s)
		if !ok {
			return false
		}
		t.lookup(va, n, false, false)
		if n >= 4 {
			t.loadx(n, g, t.page, hOff)
			return true
		}
		t.loadx(n, hT0, t.page, hOff)
		t.put(p, hT0)
	default:
		v, ok := t.value(src, n, hT0)
		if !ok {
			return false
		}
		t.put(p, v)
	}
	return true
}

// movbe translates MOVBE: a load or a store of 2, 4 or 8 bytes in the
// other order. glibc's memcmp for AVX2 takes it for every short compare.
func (t *translator) movbe(i *x.Inst) bool {
	dst, src := i.Args[0], i.Args[1]
	n := widthOf(i, dst)
	if n != 2 && n != 4 && n != 8 {
		return false
	}
	// REV16, REV of 32 bits and REV of 64 bits.
	rev := func(d, s uint32) {
		switch n {
		case 2:
			t.emit(0x5ac00400 | s<<5 | d)
		case 4:
			t.emit(0x5ac00800 | s<<5 | d)
		default:
			t.emit(0xdac00c00 | s<<5 | d)
		}
	}
	if m, ok := dst.(x.Mem); ok {
		v, ok := t.value(src, n, hT0)
		if !ok {
			return false
		}
		rev(hT0, v)
		va, ok := t.ea(m)
		if !ok {
			return false
		}
		t.lookup(va, n, true, false)
		t.storex(n, hT0, t.page, hOff)
		return true
	}
	m, isMem := src.(x.Mem)
	r, isReg := dst.(x.Reg)
	if !isMem || !isReg {
		return false
	}
	g, w, high, ok := gpr(r)
	if !ok || w != n || high {
		return false
	}
	va, ok := t.ea(m)
	if !ok {
		return false
	}
	t.lookup(va, n, false, false)
	if n == 2 {
		t.loadx(2, hT0, t.page, hOff)
		rev(hT0, hT0)
		t.bfi(g, hT0, 0, 16)
		return true
	}
	t.loadx(n, g, t.page, hOff)
	rev(g, g)
	return true
}

// extend translates MOVZX, MOVSX and MOVSXD.
func (t *translator) extend(i *x.Inst) bool {
	dst, src := i.Args[0], i.Args[1]
	g, n, _, ok := gpr(dst.(x.Reg))
	w := widthOf(i, src)
	if !ok || n < 2 || w != 1 && w != 2 && w != 4 {
		return false
	}
	sign := i.Op != x.MOVZX
	d := g
	if n == 2 {
		d = hT2
	}
	wide := n == 8
	if m, ok := src.(x.Mem); ok {
		va, ok := t.ea(m)
		if !ok {
			return false
		}
		t.lookup(va, w, false, false)
		if sign {
			t.loadsx(w, d, t.page, hOff)
			if !wide {
				t.mov(false, d, d)
			}
		} else {
			t.loadx(w, d, t.page, hOff)
		}
	} else {
		s, sw, high, ok := gpr(src.(x.Reg))
		if !ok || sw != w {
			return false
		}
		pos := uint32(0)
		if high {
			pos = 8
		}
		if sign {
			t.sbfx(wide, d, s, pos, uint32(8*w))
		} else {
			t.ubfx(false, d, s, pos, uint32(8*w))
		}
	}
	if n == 2 {
		t.bfi(g, hT2, 0, 16)
	}
	return true
}

// shift translates the shifts and rotates by a constant or by CL.
func (t *translator) shift(i *x.Inst, n int) bool {
	op := i.Op
	dst := i.Args[0]
	rotate := op == x.ROL || op == x.ROR
	if n != 1 && n != 2 && n != 4 && n != 8 {
		return false
	}
	w := uint32(8 * n)
	limit := uint32(31)
	if n == 8 {
		limit = 63
	}
	wide := n == 8
	imm, constant := i.Args[1].(x.Imm)
	if !constant {
		if r, ok := i.Args[1].(x.Reg); !ok || r != x.CL || rotate && n < 4 {
			return false
		}
		return t.shiftCL(i, n)
	}
	k := uint32(imm) & limit
	p, a, ok := t.open(dst, n, true, hT0)
	if !ok {
		return false
	}
	if k == 0 {
		// Nothing but the write, which clears the upper half of a
		// register of four bytes.
		t.put(p, a)
		return true
	}
	// Without flags to compute, a register of four or eight bytes takes
	// the result itself.
	r := uint32(hT2)
	if t.need == 0 && !p.mem && n >= 4 {
		r = p.reg
	}
	if rotate && n < 4 {
		// The operand twice, one above the other: the bits from where
		// the rotation starts are the result. A count of the width or
		// more goes around.
		amount := k % w
		if op == x.ROL {
			amount = (w - amount) % w
		}
		t.ubfx(true, hT2, a, 0, w)
		t.rrs(opORR, true, hT2, hT2, hT2, w)
		t.ubfx(true, hT2, hT2, amount, w)
	} else if rotate {
		amount := k
		if op == x.ROL {
			amount = w - k
		}
		t.ror(wide, r, a, amount)
	}
	if rotate && t.need == 0 {
		if r == hT2 {
			t.put(p, hT2)
		}
		return true
	}
	if rotate {
		if p.mem {
			t.put(p, hT2)
		}
		// The carry is the bit that went around; the overflow of a
		// rotate by one says whether the sign changed.
		switch {
		case k != 1:
			t.movImm(hT1, 0)
		case op == x.ROL:
			t.rrsr(opEOR, true, hT1, hT2, hT2, 1, w-1)
		default:
			t.rrs(opEOR, true, hT1, hT2, hT2, 1)
			t.lsr(true, hT1, hT1, w-1)
		}
		t.flagBit(flagV, hT1, 0)
		if op == x.ROL {
			t.flagBit(flagC, hT2, 0)
		} else {
			t.flagBit(flagC, hT2, w-1)
		}
		t.carry = true
		if !p.mem {
			t.put(p, hT2)
		}
		return true
	}
	// The bit of the operand that is the carry, if it has one, and the
	// result.
	carryBit, has := uint32(0), true
	switch {
	case op == x.SHL:
		carryBit, has = w-k, k <= w
		t.lsl(wide, r, a, k)
	case n >= 4 && op == x.SHR:
		carryBit = k - 1
		t.lsr(wide, r, a, k)
	case n >= 4:
		carryBit = k - 1
		t.asr(wide, r, a, k)
	case op == x.SHR:
		carryBit, has = k-1, k <= w
		if k < w {
			t.ubfx(false, hT2, a, k, w-k)
		} else {
			t.movImm(hT2, 0)
		}
	default:
		carryBit = min(k-1, w-1)
		if k < w {
			t.sbfx(false, hT2, a, k, w-k)
		} else {
			t.sbfx(false, hT2, a, w-1, 1)
		}
	}
	if t.need == 0 {
		if r == hT2 {
			t.put(p, hT2)
		}
		return true
	}
	// The sign and zero of the result, no carry and no overflow yet.
	if n >= 4 {
		t.rrr(opANDS, wide, zr, hT2, hT2)
	} else {
		t.lsl(false, hT1, hT2, 32-w)
		t.rrr(opANDS, false, zr, hT1, hT1)
	}
	if t.parity {
		t.mov(true, hPF, hT2)
	}
	if p.mem {
		t.put(p, hT2)
	}
	if k == 1 {
		// The overflow of a shift by one: whether the sign changed, or
		// for a shift to the right what the sign was.
		switch op {
		case x.SHL:
			t.rrs(opEOR, true, hT1, a, a, 1)
			t.flagBit(flagV, hT1, w-1)
		case x.SHR:
			t.flagBit(flagV, a, w-1)
		}
	}
	if has {
		t.flagBit(flagC, a, carryBit)
	}
	t.carry = true
	if !p.mem {
		t.put(p, hT2)
	}
	return true
}

// shiftCL translates a shift or rotate by CL. A count of zero changes no
// flag, so the carry has the same sense on both ways through: inverted.
func (t *translator) shiftCL(i *x.Inst, n int) bool {
	op := i.Op
	w := uint32(8 * n)
	wide := n == 8
	t.inverted()
	p, a, ok := t.open(i.Args[0], n, true, hT0)
	if !ok {
		return false
	}
	limit := uint64(31)
	if wide {
		limit = 63
	}
	t.logic(opANDi, opAND, false, hT1, 1, limit, hA) // the count
	// An operand of fewer than four bytes is shifted as 64 bits, so that
	// a count beyond its width does what the guest's processor does.
	big := wide
	if n < 4 {
		big = true
		if op == x.SAR {
			t.sbfx(true, hT0, a, 0, w)
		} else {
			t.ubfx(true, hT0, a, 0, w)
		}
		a = hT0
	}
	switch op {
	case x.SHL:
		t.shiftv(0, big, hT2, a, hT1)
	case x.SHR:
		t.shiftv(1, big, hT2, a, hT1)
	case x.SAR:
		t.shiftv(2, big, hT2, a, hT1)
	case x.ROR:
		t.shiftv(3, big, hT2, a, hT1)
	case x.ROL:
		t.rrr(opSUB, false, hA, zr, hT1)
		t.shiftv(3, big, hT2, a, hA)
	}
	if t.need == 0 {
		t.put(p, hT2)
		return true
	}
	if p.mem {
		t.put(p, hT2)
	}
	skip := t.cbz(false, hT1)
	// The carry goes to bit 0 of hC, and to hA a value whose bit at
	// overflow is the overflow flag of a shift by one.
	overflow := uint32(0)
	switch op {
	case x.ROL:
		t.mov(true, hC, hT2)
		t.rrsr(opEOR, true, hA, hT2, hT2, 1, w-1)
	case x.ROR:
		t.lsr(true, hC, hT2, w-1)
		t.rrs(opEOR, true, hA, hT2, hT2, 1)
		overflow = w - 1
	case x.SHL:
		// The last bit that left: bit w of the operand shifted.
		if n >= 4 {
			t.rrr(opSUB, false, hA, zr, hT1)
			t.shiftv(1, wide, hC, a, hA)
		} else {
			t.lsr(true, hC, hT2, w)
		}
		t.rrs(opEOR, true, hA, a, a, 1) // whether the sign changed
		overflow = w - 1
	default:
		// The bit below the count.
		t.addImm(false, hA, hT1, -1, hA)
		t.shiftv(1, big, hC, a, hA)
		if op == x.SHR {
			t.mov(true, hA, a) // what the sign was
			overflow = w - 1
		} else {
			t.movImm(hA, 0)
		}
	}
	// Only a count of one has an overflow flag.
	t.addImm(false, hT0, hT1, -1, hT0)
	one := t.cbz(false, hT0)
	t.movImm(hA, 0)
	t.bind(one)
	if op != x.ROL && op != x.ROR {
		// The sign and zero of the result, and its parity.
		if n >= 4 {
			t.rrr(opANDS, wide, zr, hT2, hT2)
		} else {
			t.lsl(false, hT0, hT2, 32-w)
			t.rrr(opANDS, false, zr, hT0, hT0)
		}
		t.mov(true, hPF, hT2)
	}
	t.flagBit(flagV, hA, overflow)
	t.flagBit(flagC, hC, 0)
	t.cfinv()
	t.bind(skip)
	if !p.mem {
		t.put(p, hT2)
	}
	return true
}

// double translates SHLD and SHRD by a constant.
func (t *translator) double(i *x.Inst, n int) bool {
	if r, ok := i.Args[2].(x.Reg); ok && r == x.CL && (n == 4 || n == 8) {
		return t.doubleCL(i, n)
	}
	imm, constant := i.Args[2].(x.Imm)
	if !constant || n != 4 && n != 8 {
		return false
	}
	w := uint32(8 * n)
	wide := n == 8
	k := uint32(imm) & (w - 1)
	if n == 4 {
		k = uint32(imm) & 31
	}
	p, a, ok := t.open(i.Args[0], n, true, hT0)
	if !ok {
		return false
	}
	if k == 0 {
		t.put(p, a)
		return true
	}
	b, ok := t.value(i.Args[1], n, hT1)
	if !ok {
		return false
	}
	sf := sfBit(wide)
	extr := sf | sf>>9 | 0x13800000
	carryBit := k - 1
	if i.Op == x.SHLD {
		// The upper bits of a and b as one number, shifted right.
		t.emit(extr | b<<16 | (w-k)<<10 | a<<5 | hT2)
		carryBit = w - k
	} else {
		t.emit(extr | a<<16 | k<<10 | b<<5 | hT2)
	}
	t.rrr(opANDS, wide, zr, hT2, hT2)
	t.mov(true, hPF, hT2)
	if p.mem {
		t.put(p, hT2)
	}
	if k == 1 {
		t.rrr(opEOR, true, hT1, a, hT2)
		t.flagBit(flagV, hT1, w-1)
	}
	t.flagBit(flagC, a, carryBit)
	t.carry = true
	if !p.mem {
		t.put(p, hT2)
	}
	return true
}

// doubleCL translates SHLD and SHRD by CL. A count of zero changes no flag,
// so the carry has the same sense on both ways through: inverted. AF stays
// as it is, as the interpreter leaves it. A result in memory is stored
// before hB, which has its page, is used for the flags.
func (t *translator) doubleCL(i *x.Inst, n int) bool {
	w := uint32(8 * n)
	wide := n == 8
	t.inverted()
	p, a, ok := t.open(i.Args[0], n, true, hT0)
	if !ok {
		return false
	}
	b, ok := t.value(i.Args[1], n, hT1)
	if !ok || b == hT1 {
		return false
	}
	t.logic(opANDi, opAND, false, hT1, 1, uint64(w-1), hA) // the count
	left := i.Op == x.SHLD
	// What a gives, and what b gives: shifted the other way by the
	// width less the count, which a shift by its negation is.
	t.rrr(opSUB, false, hA, zr, hT1)
	if left {
		t.shiftv(0, wide, hT2, a, hT1)
		t.shiftv(1, wide, hA, b, hA)
	} else {
		t.shiftv(1, wide, hT2, a, hT1)
		t.shiftv(0, wide, hA, b, hA)
	}
	zero := t.cbz(false, hT1) // a as it is
	t.rrr(opORR, wide, hT2, hT2, hA)
	t.bind(zero)
	if p.mem {
		t.put(p, hT2)
	}
	if t.need != 0 {
		// No flag for a count of zero. The carry is the last bit of a
		// that left: bit w-count for a shift to the left, count-1 to
		// the right. Only a count of one has an overflow, whether the
		// sign changed.
		zero := t.cbz(false, hT1)
		if left {
			t.rrr(opSUB, false, hC, zr, hT1)
		} else {
			t.addImm(false, hC, hT1, -1, hC)
		}
		t.shiftv(1, wide, hC, a, hC)
		t.rrr(opANDS, wide, zr, hT2, hT2)
		if t.parity {
			t.rrr(opEOR, true, hAF, hAF, hPF)
			t.rrr(opEOR, true, hAF, hAF, hT2)
			t.mov(true, hPF, hT2)
		}
		t.rrr(opEOR, true, hA, a, hT2)
		t.addImm(false, hT0, hT1, -1, hT0)
		one := t.cbz(false, hT0)
		t.movImm(hA, 0)
		t.bind(one)
		t.flagBit(flagV, hA, w-1)
		t.flagBit(flagC, hC, 0)
		t.cfinv()
		t.bind(zero)
	}
	if !p.mem {
		t.put(p, hT2)
	}
	return true
}

// control translates FNSTCW and FLDCW: the control word of x87 is in the
// task's frame, and nothing that translated code runs uses it.
func (t *translator) control(i *x.Inst) bool {
	m, isMem := i.Args[0].(x.Mem)
	if !isMem {
		return false
	}
	va, ok := t.ea(m)
	if !ok {
		return false
	}
	frame := int(unsafe.Offsetof(registers{}.fpuCW))
	t.lookup(va, 2, i.Op == x.FNSTCW, false)
	t.load(8, hT1, hSt, 8*slotRegs)
	if i.Op == x.FNSTCW {
		t.load(2, hT0, hT1, frame)
		t.storex(2, hT0, t.page, hOff)
	} else {
		t.loadx(2, hT0, t.page, hOff)
		t.store(2, hT0, hT1, frame)
	}
	return true
}

// multiply translates MUL and IMUL of four and eight bytes.
func (t *translator) multiply(i *x.Inst, n int) bool {
	if n != 4 && n != 8 {
		return false
	}
	wide := n == 8
	signedOp := i.Op == x.IMUL
	args := i.Args
	one := args[1] == nil
	var a, b uint32
	var ok bool
	switch {
	case one:
		a = 0
		if b, ok = t.value(args[0], n, hT1); !ok {
			return false
		}
	case args[2] != nil:
		if a, ok = t.value(args[1], n, hT0); !ok {
			return false
		}
		t.movImm(hT1, uint64(args[2].(x.Imm)))
		b = hT1
	default:
		g, w, _, ok := gpr(args[0].(x.Reg))
		if !ok || w != n {
			return false
		}
		a = g
		if b, ok = t.value(args[1], n, hT1); !ok {
			return false
		}
	}
	// The product in hT2 and, of a multiplication with one operand, its
	// upper half in hA; and a comparison that says "not equal" if the
	// upper half is more than the sign of the lower.
	if wide {
		high := uint32(0x9bc07c00) // UMULH
		if signedOp {
			high = 0x9b407c00
		}
		t.emit(high | b<<16 | a<<5 | hA)
		t.emit(0x9b007c00 | b<<16 | a<<5 | hT2) // MUL
		if signedOp {
			t.rrsr(opSUBS, true, zr, hA, hT2, 2, 63)
		} else {
			t.rrr(opSUBS, true, zr, hA, zr)
		}
	} else {
		long := uint32(0x9ba07c00) // UMULL
		if signedOp {
			long = 0x9b207c00
		}
		t.emit(long | b<<16 | a<<5 | hT2)
		t.lsr(true, hA, hT2, 32)
		if signedOp {
			t.emit(0xeb20c01f | hT2<<16 | hT2<<5) // CMP X, W, SXTW
		} else {
			t.rrr(opSUBS, true, zr, hA, zr)
		}
	}
	// Carry and overflow both, if it does not fit.
	t.emit(0x3a400003 | zr<<16 | cEQ<<12 | zr<<5) // CCMN WZR, WZR, #3, EQ
	t.carry = true
	if one {
		t.mov(wide, 0, hT2)
		t.mov(wide, 2, hA)
		return true
	}
	g, w, _, ok := gpr(args[0].(x.Reg))
	if !ok || w != n {
		return false
	}
	t.mov(wide, g, hT2)
	return true
}

// divide translates DIV and IDIV of four and eight bytes where the
// quotient fits; the interpreter has the others, and their exceptions.
func (t *translator) divide(i *x.Inst, n int) bool {
	if n != 4 && n != 8 {
		return false
	}
	signedOp := i.Op == x.IDIV
	d, ok := t.value(i.Args[0], n, hT1)
	if !ok {
		return false
	}
	step := func(at int) {
		t.late = append(t.late, late{kind: lateStep, at: at, k: t.n, off: t.ti.off, carry: t.carry})
	}
	div := uint32(0x9ac00800) // UDIV, 64 bits
	if signedOp {
		div = 0x9ac00c00
	}
	if n == 8 {
		// The upper half of the dividend has to be nothing but the
		// extension of the lower: for a division without sign, a stub
		// divides one that has more (divide128).
		wider := -1
		if signedOp {
			t.rrsr(opEOR, true, hA, 2, 0, 2, 63)
			step(t.cbnz(true, hA))
			t.addImm(true, hA, d, 1, hA)
			step(t.cbz(true, hA))
			step(t.cbz(true, d))
		} else {
			step(t.cbz(true, d))
			wider = t.cbnz(true, 2)
		}
		t.emit(div | d<<16 | 0<<5 | hT2)
		t.emit(0x9b008000 | d<<16 | 0<<10 | hT2<<5 | hA) // MSUB: the remainder
		t.mov(true, 0, hT2)
		t.mov(true, 2, hA)
		if wider >= 0 {
			done := t.b()
			t.bind(wider)
			t.mov(true, hT1, d)
			t.call(t.e.div128)
			step(t.cbnz(true, hA)) // a quotient that does not fit
			t.bind(done)
		}
		return true
	}
	// The dividend of 64 bits, divided as such: the quotient has to fit
	// in 32.
	t.mov(false, hT0, 0)
	t.rrs(opORR, true, hT0, hT0, 2, 32)
	if signedOp {
		t.sbfx(true, hT1, d, 0, 32)
	} else {
		t.mov(false, hT1, d)
	}
	step(t.cbz(true, hT1))
	t.emit(div | hT1<<16 | hT0<<5 | hT2)
	if signedOp {
		t.sbfx(true, hA, hT2, 0, 32)
		t.rrr(opEOR, true, hA, hA, hT2)
	} else {
		t.lsr(true, hA, hT2, 32)
	}
	step(t.cbnz(true, hA))
	t.emit(0x9b008000 | hT1<<16 | hT0<<10 | hT2<<5 | hA)
	t.mov(false, 0, hT2)
	t.mov(false, 2, hA)
	return true
}

// bit translates BT, BTS, BTR and BTC of a register, or of memory with a
// constant for the bit.
func (t *translator) bit(i *x.Inst, n int) bool {
	if n != 4 && n != 8 {
		return false
	}
	wide := n == 8
	w := uint64(8 * n)
	_, mem := i.Args[0].(x.Mem)
	imm, constant := i.Args[1].(x.Imm)
	if mem && !constant {
		return false
	}
	if t.locked {
		// LDSET, LDCLR or LDEOR of the bit, which leaves what the
		// operand had for the carry.
		k := uint32(uint64(imm) & (w - 1))
		opc := uint32(3) // BTS
		switch i.Op {
		case x.BTR:
			opc = 1
		case x.BTC:
			opc = 2
		}
		t.movImm(hT1, 1<<k)
		if !t.lockedAddress(i.Args[0].(x.Mem), n) {
			return false
		}
		t.emit(0x38e00000 | lseSize(n) | hT1<<16 | opc<<12 | hOff<<5 | hT0) // LDSETAL and its kin
		t.flagBit(flagC, hT0, k)
		t.carry = true
		return true
	}
	p, a, ok := t.open(i.Args[0], n, i.Op != x.BT, hT0)
	if !ok {
		return false
	}
	d := p.result()
	var k uint32
	var op, opi uint32
	switch i.Op {
	case x.BTS:
		op, opi = opORR, opORRi
	case x.BTR:
		op, opi = opBIC, opANDi
	case x.BTC:
		op, opi = opEOR, opEORi
	}
	if constant {
		k = uint32(uint64(imm) & (w - 1))
		// The flag first: the result may go where the operand is.
		if !p.mem {
			t.flagBit(flagC, a, k)
		}
		if i.Op != x.BT {
			m := uint64(1) << k
			if i.Op == x.BTR {
				m = ^m
			}
			t.logic(opi, op&^(1<<21), wide, d, a, m, hA)
			if p.mem {
				t.put(p, d)
			}
		}
		if p.mem {
			t.flagBit(flagC, a, k)
		}
		t.carry = true
		return true
	}
	b, ok := t.value(i.Args[1], n, hT1)
	if !ok {
		return false
	}
	t.shiftv(1, wide, hC, a, b)
	if i.Op != x.BT {
		t.movImm(hT2, 1)
		t.shiftv(0, wide, hT2, hT2, b)
		t.rrr(op, wide, d, a, hT2)
	}
	t.flagBit(flagC, hC, 0)
	t.carry = true
	return true
}

// scan translates BSF, BSR, TZCNT, LZCNT and POPCNT of four and eight bytes.
func (t *translator) scan(i *x.Inst, n int) bool {
	g, w, _, ok := gpr(i.Args[0].(x.Reg))
	if !ok || w != n || n != 4 && n != 8 {
		return false
	}
	a, ok := t.value(i.Args[1], n, hT0)
	if !ok {
		return false
	}
	wide := n == 8
	sf := sfBit(wide)
	top := uint32(bits.TrailingZeros(uint(8 * n))) // the bit that a count of all bits has
	rbit := func(d, s uint32) { t.emit(sf | 0x5ac00000 | s<<5 | d) }
	clz := func(d, s uint32) { t.emit(sf | 0x5ac01000 | s<<5 | d) }
	switch i.Op {
	case x.POPCNT:
		if wide {
			t.emit(0x9e670000 | a<<5 | vT0) // FMOV D, X
		} else {
			t.emit(0x1e270000 | a<<5 | vT0) // FMOV S, W
		}
		t.emit(0x0e205800 | vT0<<5 | vT0) // CNT
		t.emit(0x0e31b800 | vT0<<5 | vT0) // ADDV
		t.emit(0x1e260000 | vT0<<5 | g)   // FMOV W, S
		// Zero or not, and every other flag clear.
		t.rrr(opANDS, false, zr, g, g)
		t.movImm(hPF, 1)
		t.movImm(hAF, 1)
		t.carry = true
	case x.TZCNT, x.LZCNT:
		if i.Op == x.TZCNT {
			rbit(hT2, a)
			clz(hT2, hT2)
		} else {
			clz(hT2, a)
		}
		// Zero if the count is; the carry if the operand was.
		t.rrr(opANDS, false, zr, hT2, hT2)
		t.flagBit(flagC, hT2, top)
		t.carry = true
		t.mov(false, g, hT2)
	default:
		// BSF and BSR: zero says that the operand was, and then the
		// register stays as it is.
		if i.Op == x.BSF {
			rbit(hT2, a)
			clz(hT2, hT2)
			t.mov(true, hT1, hT2)
		} else {
			clz(hT2, a)
			t.logic(opEORi, opEOR, true, hT1, hT2, uint64(8*n-1), hA)
		}
		t.flagBit(flagZ, hT2, top)
		none := t.tbnz(hT2, top)
		t.mov(false, g, hT1)
		t.bind(none)
	}
	return true
}

// exchange translates XCHG, XADD and CMPXCHG.
func (t *translator) exchange(i *x.Inst, n int) bool {
	if n != 1 && n != 2 && n != 4 && n != 8 {
		return false
	}
	dst, src := i.Args[0], i.Args[1]
	if _, mem := src.(x.Mem); mem {
		// XCHG has its memory operand on either side.
		dst, src = src, dst
	}
	sg, sw, shigh, ok := gpr(src.(x.Reg))
	if !ok || sw != n {
		return false
	}
	sp := place{reg: sg, n: n, high: shigh}
	if t.locked {
		return t.exchangeLocked(i, dst, n, sg, shigh, sp)
	}
	switch i.Op {
	case x.XCHG:
		p, a, ok := t.open(dst, n, true, hT0)
		if !ok {
			return false
		}
		b := sg
		if shigh {
			t.ubfx(false, hT1, sg, 8, 8)
			b = hT1
		}
		if !p.mem {
			t.mov(true, hT0, a)
			a = hT0
		}
		t.put(p, b)
		t.put(sp, a)
	case x.XADD:
		p, a, ok := t.open(dst, n, true, hT0)
		if !ok {
			return false
		}
		b := sg
		if shigh {
			t.ubfx(false, hT1, sg, 8, 8)
			b = hT1
		}
		t.compute(n, false, hT2, a, b)
		t.mov(true, hPF, hT2)
		t.put(sp, a)
		t.put(p, hT2)
	case x.CMPXCHG:
		p, a, ok := t.open(dst, n, true, hT0)
		if !ok {
			return false
		}
		b := sg
		if shigh {
			t.ubfx(false, hT1, sg, 8, 8)
			b = hT1
		}
		// The accumulator compared with the operand: the operand takes
		// the source if they are equal, and the accumulator the operand
		// if not.
		t.compute(n, true, hPF, 0, a)
		differ := t.bcond(cNE)
		t.put(p, b)
		same := t.b()
		t.bind(differ)
		t.put(place{reg: 0, n: n}, a)
		t.bind(same)
	}
	return true
}

// exchangeLocked is exchange for an instruction that is one step among the
// guest's CPUs (lockable): with SWP, LDADD and CAS of the host. sg is the
// source register, sp its place.
func (t *translator) exchangeLocked(i *x.Inst, dst x.Arg, n int, sg uint32, shigh bool, sp place) bool {
	m, ok := dst.(x.Mem)
	if !ok {
		return false
	}
	b := sg
	if shigh {
		t.ubfx(false, hT1, sg, 8, 8)
		b = hT1
	}
	switch i.Op {
	case x.XCHG:
		if !t.lockedAddress(m, n) {
			return false
		}
		t.emit(0x38e08000 | lseSize(n) | b<<16 | hOff<<5 | hT0) // SWPAL
		t.put(sp, hT0)
	case x.XADD:
		if !t.lockedAddress(m, n) {
			return false
		}
		t.emit(0x38e00000 | lseSize(n) | b<<16 | hOff<<5 | hT0) // LDADDAL
		t.compute(n, false, hT2, hT0, b)
		t.mov(true, hPF, hT2)
		t.put(sp, hT0)
	case x.CMPXCHG:
		// CASAL compares the accumulator's copy with the operand, which
		// takes the source if they are equal, and leaves what the
		// operand had in the copy: the accumulator's if not.
		t.mov(true, hT0, 0)
		if !t.lockedAddress(m, n) {
			return false
		}
		t.emit(0x08e0fc00 | lseSize(n) | hT0<<16 | hOff<<5 | b) // CASAL
		t.compute(n, true, hPF, 0, hT0)
		same := t.bcond(cEQ)
		t.put(place{reg: 0, n: n}, hT0)
		if t.order.fences {
			// It stored nothing, which on x86-64 is a barrier all the
			// same.
			t.emit(dmbISH)
		}
		t.bind(same)
	default:
		return false
	}
	return true
}

// stack translates PUSH, POP and LEAVE of eight bytes.
func (t *translator) stack(i *x.Inst) bool {
	if i.DataSize == 16 {
		return false
	}
	const sp, bp = 4, 5
	switch i.Op {
	case x.PUSH:
		v := uint32(zr)
		switch a := i.Args[0].(type) {
		case x.Imm:
			if a != 0 {
				t.movImm(hT0, uint64(a))
				v = hT0
			}
		case x.Reg:
			g, w, _, ok := gpr(a)
			if !ok || w != 8 {
				return false
			}
			v = g
		case x.Mem:
			if _, v0, ok := t.open(a, 8, false, hT0); !ok {
				return false
			} else {
				v = v0
			}
		default:
			return false
		}
		t.addImm(true, hA, sp, -8, hA)
		t.lookupStack(hA, 8, true)
		t.storex(8, v, t.page, hOff)
		t.addImm(true, sp, sp, -8, hA)
	case x.POP:
		switch a := i.Args[0].(type) {
		case x.Reg:
			g, w, _, ok := gpr(a)
			if !ok || w != 8 {
				return false
			}
			t.lookupStack(sp, 8, false)
			t.loadx(8, g, t.page, hOff)
			if g != sp {
				t.addImm(true, sp, sp, 8, hA)
			}
		case x.Mem:
			// To memory, at an address that counts the stack pointer
			// as it is after the pop.
			t.lookupStack(sp, 8, false)
			t.loadx(8, hT0, t.page, hOff)
			if a.Base == x.RSP || a.Base == x.ESP {
				a.Disp += 8
			}
			va, ok := t.ea(a)
			if !ok {
				return false
			}
			t.lookup(va, 8, true, false)
			t.storex(8, hT0, t.page, hOff)
			t.addImm(true, sp, sp, 8, hA)
		default:
			return false
		}
	case x.LEAVE:
		t.lookup(bp, 8, false, false)
		t.loadx(8, hT0, t.page, hOff)
		t.addImm(true, sp, bp, 8, hA)
		t.mov(true, bp, hT0)
	}
	return true
}

// within looks up the guest address in register g, where the elements of a
// repeated STOS or MOVS go to or come from: d has the host's address, and
// hOff where in its page it is. A page that is not in the table is looked
// for.
func (t *translator) within(g, d uint32, write bool) {
	t.known, t.rip = -1, -1
	t.looked = true
	t.ubfx(true, hB, g, 12, tlbBits)
	t.rrs(opADD, true, hB, hSt, hB, 5)
	tag := tlbOff
	if write {
		tag += 8
	}
	t.load(8, hOff, hB, tag)
	t.rrr(opEOR, true, hOff, hOff, g)
	t.lsr(true, hC, hOff, 12)
	t.late = append(t.late, late{kind: lateMiss, at: t.cbnz(true, hC), k: t.n, off: t.ti.off, resume: t.resume,
		va: g, size: 1, write: write, carry: t.carry})
	t.load(8, hB, hB, tlbOff+16)
	t.rrr(opADD, true, d, hB, hOff)
}

// room puts in d how many elements of 1<<scale bytes the page has from
// where in it hOff is.
func (t *translator) room(d, scale uint32) {
	t.movImm(d, 1<<12)
	t.rrr(opSUB, true, d, d, hOff)
	if scale != 0 {
		t.lsr(true, d, d, scale)
	}
}

// rep translates STOS, MOVS and LODS of one element, and a repeated STOS or
// MOVS as a loop over the host's addresses. The direction flag is clear
// whenever translated code runs. A count of zero, an element that spans two
// pages, and the end of the budget are the interpreter's; a page that is
// not in the table is looked for, with the registers as far as the
// instruction got.
func (t *translator) rep(i *x.Inst) bool {
	size, move, load := 0, false, false
	switch i.Op {
	case x.STOSB:
		size = 1
	case x.STOSW:
		size = 2
	case x.STOSD:
		size = 4
	case x.STOSQ:
		size = 8
	case x.MOVSB:
		size, move = 1, true
	case x.MOVSW:
		size, move = 2, true
	case x.MOVSD:
		size, move = 4, true
	case x.MOVSQ:
		size, move = 8, true
	case x.LODSB:
		size, load = 1, true
	case x.LODSW:
		size, load = 2, true
	case x.LODSD:
		size, load = 4, true
	case x.LODSQ:
		size, load = 8, true
	}
	repeated := false
	for _, p := range i.Prefix {
		if p&x.PrefixIgnored == 0 && (byte(p) == 0xf2 || byte(p) == 0xf3) {
			repeated = true
		}
	}
	if i.AddrSize != 64 || repeated && load {
		return false
	}
	if move || load {
		if m, ok := i.Args[1].(x.Mem); !ok || m.Segment == x.FS || m.Segment == x.GS {
			return false
		}
	}
	const count, source, dest = 1, 6, 7
	if !repeated {
		// One element: from where RSI points, to where RDI points, or
		// both, and the pointers past it.
		v := uint32(0)
		if move || load {
			t.lookup(source, size, false, false)
			t.loadx(size, hT0, t.page, hOff)
			v = hT0
		}
		if load {
			t.put(place{reg: 0, n: size}, hT0)
		} else {
			t.lookup(dest, size, true, false)
			t.storex(size, v, t.page, hOff)
			t.addImm(true, dest, dest, int64(size), hA)
		}
		if move || load {
			t.addImm(true, source, source, int64(size), hA)
		}
		return true
	}
	// A page at a time: as many elements as the pages that RDI and RSI
	// are in have, and then from the next page. Each page after the first
	// costs the budget an instruction, as the interpreter counts it.
	scale := uint32(bits.TrailingZeros(uint(size)))
	step := func(at int) {
		t.late = append(t.late, late{kind: lateStep, at: at, k: t.n, off: t.ti.off, carry: t.carry})
	}
	step(t.cbz(true, count))
	if t.order.vector {
		// The instruction's accesses after those before it, and before
		// those after it: among themselves they have no order, as the
		// stores of x86-64's fast strings do not.
		t.emit(dmbISH)
	}
	page := t.pos()
	t.within(dest, hT1, true)
	t.room(hT0, scale)
	if move {
		t.within(source, hT2, false)
		t.room(hA, scale)
	}
	t.mrsNZCV(hC)
	if move {
		t.rrr(opSUBS, true, zr, hT0, hA)
		t.csel(true, hT0, hT0, hA, cLO)
	}
	t.rrr(opSUBS, true, zr, hT0, count)
	t.csel(true, hT0, hT0, count, cLO)
	t.msrNZCV(hC)
	if scale != 0 {
		step(t.cbz(true, hT0)) // an element that spans two pages
	}
	// The guest's registers past the elements, which then go from the
	// host's addresses.
	t.rrr(opSUB, true, count, count, hT0)
	t.rrs(opADD, true, dest, dest, hT0, scale)
	if move {
		t.rrs(opADD, true, source, source, hT0, scale)
	}
	loop := t.pos()
	value := uint32(0)
	if move {
		t.emit(0x38400400 | sizeBits(size) | uint32(size)<<12 | hT2<<5 | hA) // load, and step
		value = hA
	}
	t.emit(0x38000400 | sizeBits(size) | uint32(size)<<12 | hT1<<5 | value) // store, and step
	t.addImm(true, hT0, hT0, -1, hT0)
	t.to(t.cbnz(true, hT0), loop)
	// The next page.
	done := t.cbz(true, count)
	t.addImm(true, hBud, hBud, -1, hB)
	step(t.tbnz(hBud, 63))
	if t.e.c.shared {
		t.load(8, hB, hSt, 8*slotIRQ)
		t.load(4, hB, hB, 0)
		step(t.cbnz(false, hB))
	}
	t.to(t.b(), page)
	t.bind(done)
	if t.order.vector {
		t.emit(dmbISH)
	}
	return true
}

// mxcsr translates STMXCSR and LDMXCSR. The task's frame has the register;
// the host has the rounding of it in FPCR, and in FPSR the exceptions that
// translated code raised since it was entered.
func (t *translator) mxcsr(i *x.Inst) bool {
	m, isMem := i.Args[0].(x.Mem)
	if !isMem {
		return false
	}
	t.fpOn = false // it may start again after a look at the table, from Go
	t.fp()
	va, ok := t.ea(m)
	if !ok {
		return false
	}
	const frame = 284 // of mxcsr in the register frame
	if i.Op == x.STMXCSR {
		t.lookup(va, 4, true, false)
		t.load(8, hT1, hSt, 8*slotRegs)
		t.load(4, hT0, hT1, frame)
		// Invalid, division by zero, overflow, underflow and inexact
		// are one bit further up in MXCSR, and denormal is its bit 1.
		// What was raised before translated code last left for Go is in
		// the state.
		t.emit(0xd53b4420 | hA) // MRS hA, FPSR
		t.load(8, hT2, hSt, 8*slotFPSR)
		t.rrr(opORR, true, hA, hA, hT2)
		t.logic(opANDi, opAND, false, hT2, hA, 1, hC)
		t.rrr(opORR, false, hT0, hT0, hT2)
		t.logic(opANDi, opAND, false, hT2, hA, 0x1e, hC)
		t.rrs(opORR, false, hT0, hT0, hT2, 1)
		t.ubfx(false, hT2, hA, 7, 1)
		t.rrs(opORR, false, hT0, hT0, hT2, 1)
		t.storex(4, hT0, t.page, hOff)
		return true
	}
	t.lookup(va, 4, false, false)
	t.loadx(4, hT0, t.page, hOff)
	// Every exception masked, no denormals taken for zero and no results
	// flushed to it, and no bit that the processor refuses: any other
	// value is the interpreter's.
	t.logic(opANDi, opAND, false, hT1, hT0, 0xffff9fc0, hC)
	t.logic(opEORi, opEOR, false, hT1, hT1, 0x1f80, hC)
	t.late = append(t.late, late{kind: lateStep, at: t.cbnz(false, hT1), k: t.n, off: t.ti.off, carry: t.carry})
	t.load(8, hT1, hSt, 8*slotRegs)
	t.store(4, hT0, hT1, frame)
	// The rounding, whose two bits the host has the other way around, and
	// the exceptions raised so far, which the new value replaces.
	t.mrsFPCR(hA)
	t.ubfx(false, hT1, hT0, 14, 1)
	t.bfi(hA, hT1, 22, 1)
	t.ubfx(false, hT1, hT0, 13, 1)
	t.bfi(hA, hT1, 23, 1)
	t.msrFPCR(hA)
	t.store(8, hA, hSt, 8*slotFP)
	t.emit(0xd51b443f) // MSR FPSR, XZR
	t.store(8, zr, hSt, 8*slotFPSR)
	return true
}

// probe continues at the guest pc in hA if the jump cache has its block.
func (t *translator) probe() {
	miss := t.jcLook()
	t.br(hB)
	t.bind(miss)
	t.exit(exitDesc{kind: xJump, k: t.n})
}

// jcLook looks for the block of the guest pc in hA in the jump cache: hB
// has its host address after it, unless the branch that it returns is
// taken.
func (t *translator) jcLook() int {
	t.inverted()
	t.ror(true, hB, hA, jcBits)
	t.rrr(opADD, true, hB, hB, hA)
	t.ubfx(true, hB, hB, 0, jcBits)
	t.load(8, hC, hSt, 8*slotJC)
	t.rrs(opADD, true, hB, hC, hB, 4)
	t.pair(true, hC, hB, hB, 0) // minus the pc, and the block
	t.rrr(opADD, true, hC, hC, hA)
	return t.cbnz(true, hC)
}

// probeCall is probe for a call (guestCall): it goes to the block with
// BLR, and the word after that is where the host returns to.
func (t *translator) probeCall() {
	miss := t.jcLook()
	k := t.n
	t.late = append(t.late, late{kind: lateCode, at: miss, carry: t.carry, code: func() {
		t.exit(exitDesc{kind: xJump, k: k})
	}})
	t.emit(0xd63f0000 | hB<<5) // blr hB
}

// callTo is jump for a call (guestCall): it goes to the block with BL.
func (t *translator) callTo(target int64) {
	if target < 0 || target >= 1<<12 {
		t.pcConst(hA, target)
		t.probeCall()
		return
	}
	if b := t.pg.block(uint16(target)); b != nil && b.direct != 0 && b.tail == nil && t.e.linking {
		at := t.pos()
		t.call(b.direct)
		t.late = append(t.late, late{kind: lateChain, at: at, target: target, linked: true})
		return
	}
	t.late = append(t.late, late{kind: lateChain, at: t.pos(), target: target})
	t.emit(0x94000000) // bl, which link and the stub of the chain change
}

// guestCall emits the rest of a call of the guest, whose return address,
// next from the start of the block's page, is on the guest's stack and in
// hT0: a BL or BLR, which the host's prediction of returns pairs with the
// RET of the guest's return (guestRet). The next place of the ring of
// calls (state.ring) gets the return address, and where the host returns
// to: the word after what to emits, the way to the callee that ends in
// that BL or BLR. The return comes back with the guest's address in hA, in
// the block's page or at its end, and goes on from there.
func (t *translator) guestCall(next int64, to func()) {
	t.inverted()
	t.load(8, hB, hSt, 8*slotRing)
	t.addImm(true, hC, hB, 16, hC)
	t.emit(0xb3400000 | 8<<10 | hC<<5 | hB) // bfxil hB, hC, #0, #9: round the ring
	t.store(8, hB, hSt, 8*slotRing)
	adr := t.pos()
	t.emit(0x10000000 | hC) // adr hC, the word after the BL or BLR, below
	t.pair(false, hT0, hC, hB, 0)
	to()
	t.w[adr] |= uint32(t.pos()-adr) & 0x7ffff << 5
	t.carry = false // as guestRet leaves it
	t.addImm(true, hPg, hA, -next, hB)
	t.jump(next)
}

// guestRet emits a return of the guest to the address in hA: a RET to
// where the host comes back from the ring's last call if that call's
// return address is hA's, else by way of the jump cache.
func (t *translator) guestRet() {
	t.inverted()
	t.load(8, hB, hSt, 8*slotRing)
	t.pair(true, hC, hT0, hB, 0)
	t.rrr(opEOR, true, hC, hC, hA)
	t.late = append(t.late, late{kind: lateCode, at: t.cbnz(true, hC), carry: t.carry, code: t.probe})
	t.addImm(true, hC, hB, -16, hC)
	t.emit(0xb3400000 | 8<<10 | hC<<5 | hB) // bfxil hB, hC, #0, #9
	t.store(8, hB, hSt, 8*slotRing)
	t.emit(0xd65f0000 | hT0<<5) // ret hT0
}

// probeStub makes the code that exit d of a jump to a block of its own page
// goes by way of the jump cache with (engine.probe), and returns where it
// is.
func (e *engine) probeStub(d *exitDesc) uintptr {
	if !e.reserve(probeRoom, 0) {
		return 0
	}
	t := &translator{e: e, base: e.codeBase + uintptr(e.pos), n: d.k, carry: d.carry, grouped: noReg, page: hB,
		order: e.c.order, rip: -1, known: -1}
	t.pcConst(hA, d.pc)
	t.probe()
	e.exits.at(uint64(t.exits[0])).refund = d.refund
	return e.install(t.bytes(nil))
}

// jump continues at a guest pc that is known now: target is from the start
// of the block's page.
func (t *translator) jump(target int64) {
	t.inverted()
	if target < 0 || target >= 1<<12 {
		// Another page may be mapped differently by the time this runs,
		// so the cache of the current mappings decides.
		t.pcConst(hA, target)
		t.probe()
		return
	}
	// A block that ends in the page after is looked at before it
	// runs (find), which a branch straight to it would pass by.
	if b := t.pg.block(uint16(target)); b != nil && b.direct != 0 && b.tail == nil && t.e.linking {
		at := t.pos()
		t.jumpAbs(b.direct)
		t.late = append(t.late, late{kind: lateChain, at: at, target: target, linked: true})
		return
	}
	t.late = append(t.late, late{kind: lateChain, at: t.b(), target: target})
}

// rel returns the displacement of a relative jump.
func rel(i *x.Inst) (int64, bool) {
	r, ok := i.Args[0].(x.Rel)
	return int64(r), ok
}

// one translates an instruction. ok says that it did, end that the block
// ends with it.
func (t *translator) one(ti *tinst) (ok, end bool) {
	t.ti = ti
	t.resume = t.pos()
	if t.looked {
		// The instruction before may have started again from Go.
		t.fpOn = false
	}
	t.looked, t.again, t.sp, t.locked = false, false, false, false
	t.rip, t.known = -1, -1
	t.need, t.parity = ti.need, ti.need&(fP|fA) != 0
	t.grouped, t.page = noReg, hB
	t.kIn, t.kOut = t.kOut, kHold{}
	if t.kIn.at != t.n {
		t.kIn = kHold{}
	}
	i := &ti.inst
	next := int64(ti.off + i.Len)
	if IsEVEX(i) {
		return t.evex(i), false
	}
	if IsVEX(i) || i.Op >= OpANDN {
		return t.vex(i), false
	}
	lock := false
	for _, p := range i.Prefix {
		if p == 0 {
			break
		}
		if p&x.PrefixInvalid != 0 || p.IsVEX() || p.IsEVEX() {
			return false, false
		}
		// One processor: every instruction is atomic already.
		lock = lock || byte(p) == 0xf0
	}
	if lock {
		if _, mem := i.Args[0].(x.Mem); !mem {
			return false, false
		}
	}
	if t.e.c.shared && Atomic(i) {
		if !lockable(i) {
			// Among several CPUs it is the interpreter's, which has
			// the host's atomic accesses for it.
			return false, false
		}
		t.locked = true
	}
	dst, src := i.Args[0], i.Args[1]
	n := widthOf(i, dst)
	switch i.Op {
	case x.NOP, x.PAUSE, x.PREFETCHT0, x.PREFETCHT1, x.PREFETCHT2, x.PREFETCHNTA, x.PREFETCHW, x.CLD:
		// CLD: translated code runs with the direction flag clear.
		return true, false
	case x.RDTSC, x.RDTSCP:
		// It goes on after the exit: with what Go put in RAX and RDX.
		id := t.exit(exitDesc{kind: xClock, pc: int64(ti.off), k: t.n, write: i.Op == x.RDTSCP})
		t.e.exits.at(uint64(id)).resume = t.hotBase + uintptr(4*t.pos())
		t.looked = true
		return true, false
	case x.MFENCE, x.LFENCE, x.SFENCE:
		// Among several CPUs: what the ordering does not do already.
		switch {
		case !t.order.fences:
		case i.Op == x.MFENCE:
			t.emit(dmbISH) // a store before it in memory before a load after it
		case t.order.vector:
		case i.Op == x.LFENCE:
			t.emit(dmbISHLD)
		default:
			t.emit(dmbISHST)
		}
		return true, false
	case x.MOV, x.MOVNTI:
		// MOVNTI is a store of a register like any other: memory has
		// no order here that its hint could relax.
		return t.move(i), false
	case x.MOVBE:
		return t.movbe(i), false
	case x.MOVZX, x.MOVSX, x.MOVSXD:
		return t.extend(i), false
	case x.LEA:
		m, isMem := src.(x.Mem)
		g, w, _, isReg := gpr(dst.(x.Reg))
		if !isMem || !isReg || w < 2 {
			return false, false
		}
		d := g
		if w == 2 {
			d = hT2
		}
		if !t.eaInto(d, m) {
			return false, false
		}
		switch w {
		case 2:
			t.bfi(g, hT2, 0, 16)
		case 4:
			t.mov(false, g, g)
		}
		return true, false
	case x.ADD, x.ADC, x.SUB, x.SBB, x.CMP, x.INC, x.DEC, x.NEG, x.NOT, x.AND, x.OR, x.XOR, x.TEST:
		return t.alu(i, n), false
	case x.SHL, x.SHR, x.SAR, x.ROL, x.ROR:
		return t.shift(i, n), false
	case x.SHLD, x.SHRD:
		return t.double(i, n), false
	case x.MUL, x.IMUL:
		return t.multiply(i, n), false
	case x.DIV, x.IDIV:
		return t.divide(i, n), false
	case x.BT, x.BTS, x.BTR, x.BTC:
		return t.bit(i, n), false
	case x.BSF, x.BSR, x.TZCNT, x.LZCNT, x.POPCNT:
		return t.scan(i, n), false
	case x.XCHG, x.XADD, x.CMPXCHG:
		return t.exchange(i, n), false
	case x.BSWAP:
		g, w, _, isReg := gpr(dst.(x.Reg))
		if !isReg || w < 4 {
			return false, false
		}
		if w == 8 {
			t.emit(0xdac00c00 | g<<5 | g)
		} else {
			t.emit(0x5ac00800 | g<<5 | g)
		}
		return true, false
	case x.CBW:
		t.sbfx(false, hT0, 0, 0, 8)
		t.bfi(0, hT0, 0, 16)
		return true, false
	case x.CWDE:
		t.sbfx(false, 0, 0, 0, 16)
		return true, false
	case x.CDQE:
		t.sbfx(true, 0, 0, 0, 32)
		return true, false
	case x.CWD:
		t.sbfx(false, hT0, 0, 15, 1)
		t.bfi(2, hT0, 0, 16)
		return true, false
	case x.CDQ:
		t.asr(false, 2, 0, 31)
		return true, false
	case x.CQO:
		t.asr(true, 2, 0, 63)
		return true, false
	case x.CLC, x.STC:
		// A set host carry is the guest's set, or its clear one inverted.
		t.movImm(hT0, 1)
		t.flagBit(flagC, hT0, 0)
		t.carry = i.Op == x.STC
		return true, false
	case x.CMC:
		t.cfinv()
		return true, false
	case x.PUSH, x.POP, x.LEAVE:
		return t.stack(i), false
	case x.STOSB, x.STOSW, x.STOSD, x.STOSQ, x.MOVSB, x.MOVSW, x.MOVSD, x.MOVSQ, x.LODSB, x.LODSW, x.LODSD, x.LODSQ:
		return t.rep(i), false
	case x.CLFLUSH:
		// The line has to be one that the guest may read. What it
		// flushes is the host's to keep.
		m, isMem := dst.(x.Mem)
		if !isMem {
			return false, false
		}
		va, ok := t.ea(m)
		if !ok {
			return false, false
		}
		t.lookup(va, 1, false, false)
		return true, false
	case x.STMXCSR, x.LDMXCSR:
		return t.mxcsr(i), false
	case x.FNSTCW, x.FLDCW:
		return t.control(i), false
	case x.CALL:
		if i.DataSize == 16 {
			return false, false
		}
		const sp = 4
		direct := false
		var target int64
		switch a := dst.(type) {
		case x.Rel:
			direct, target = true, next+int64(a)
		case x.Reg:
			g, w, _, isReg := gpr(a)
			if !isReg || w != 8 {
				return false, false
			}
			t.mov(true, hT1, g)
		case x.Mem:
			if _, v, ok := t.open(a, 8, false, hT1); !ok {
				return false, false
			} else if v != hT1 {
				t.mov(true, hT1, v)
			}
		default:
			return false, false
		}
		t.addImm(true, hA, sp, -8, hA)
		t.lookupStack(hA, 8, true)
		t.pcConst(hT0, next)
		t.storex(8, hT0, t.page, hOff)
		t.addImm(true, sp, sp, -8, hA)
		t.n++
		t.guestCall(next, func() {
			if direct {
				t.callTo(target)
			} else {
				t.mov(true, hA, hT1)
				t.probeCall()
			}
		})
		return true, true
	case x.RET:
		if i.DataSize == 16 {
			return false, false
		}
		const sp = 4
		pop := int64(8)
		if imm, ok := dst.(x.Imm); ok {
			pop += int64(uint16(imm))
		}
		t.lookupStack(sp, 8, false)
		t.loadx(8, hA, t.page, hOff)
		t.addImm(true, sp, sp, pop, hB)
		t.n++
		t.guestRet()
		return true, true
	case x.JMP:
		switch a := dst.(type) {
		case x.Rel:
			t.n++
			t.jump(next + int64(a))
		case x.Reg:
			g, w, _, isReg := gpr(a)
			if !isReg || w != 8 {
				return false, false
			}
			t.mov(true, hA, g)
			t.n++
			t.probe()
		case x.Mem:
			_, v, ok := t.open(a, 8, false, hT1)
			if !ok {
				return false, false
			}
			t.mov(true, hA, v)
			t.n++
			t.probe()
		default:
			return false, false
		}
		return true, true
	case x.JRCXZ, x.JECXZ:
		r, ok := rel(i)
		if !ok {
			return false, false
		}
		t.late = append(t.late, late{kind: lateTaken, at: t.cbz(i.Op == x.JRCXZ, 1), k: t.n + 1, target: next + r, carry: t.carry})
		return true, false
	}
	if cc, isCond := CCOf(i.Op); isCond {
		switch {
		case i.Op >= x.SETA && i.Op <= x.SETS:
			// The condition first: the look at the table keeps the
			// flags but uses the scratch registers of this.
			if c, plain := t.cond(cc); plain {
				t.cset(hT2, c)
			} else {
				// Even parity sets the flag.
				t.logic(opANDi, opAND, false, hT2, hA, 1, hB)
				if cc == 10 {
					t.logic(opEORi, opEOR, false, hT2, hT2, 1, hB)
				}
			}
			if m, isMem := dst.(x.Mem); isMem {
				va, ok := t.ea(m)
				if !ok {
					return false, false
				}
				t.lookup(va, 1, true, false)
				t.storex(1, hT2, t.page, hOff)
				return true, false
			}
			g, w, high, isReg := gpr(dst.(x.Reg))
			if !isReg || w != 1 {
				return false, false
			}
			t.put(place{reg: g, n: 1, high: high}, hT2)
			return true, false
		case i.Op >= x.CMOVA && i.Op <= x.CMOVS:
			g, w, _, isReg := gpr(dst.(x.Reg))
			if !isReg || w < 2 {
				return false, false
			}
			v, ok := t.value(src, w, hT1)
			if !ok {
				return false, false
			}
			c, plain := t.cond(cc)
			if !plain {
				// Bit 0 of hA says odd parity, which is the guest's
				// flag clear.
				var skip int
				if cc == 10 {
					skip = t.tbnz(hA, 0)
				} else {
					skip = t.tbz(hA, 0)
				}
				if w == 2 {
					t.bfi(g, v, 0, 16)
				} else {
					t.mov(w == 8, g, v)
				}
				if w != 4 {
					t.bind(skip)
					return true, false
				}
				// A move that does not happen still clears the upper
				// half.
				done := t.b()
				t.bind(skip)
				t.mov(false, g, g)
				t.bind(done)
				return true, false
			}
			if w == 2 {
				t.csel(false, hT2, v, g, c)
				t.bfi(g, hT2, 0, 16)
			} else {
				t.csel(w == 8, g, v, g, c)
			}
			return true, false
		default:
			r, ok := rel(i)
			if !ok {
				return false, false
			}
			c, plain := t.cond(cc)
			var at int
			switch {
			case plain:
				at = t.bcond(c)
			case cc == 10:
				at = t.tbz(hA, 0)
			default:
				at = t.tbnz(hA, 0)
			}
			t.late = append(t.late, late{kind: lateTaken, at: at, k: t.n + 1, target: next + r, carry: t.carry})
			return true, false
		}
	}
	return t.vector(i), false
}

// liveness sets what each instruction has to compute of the flags.
// Whatever follows the block may read them: also what a call or a return
// leads to, although the calling convention leaves them undefined there.
// With ExactFlags so may whoever handles a fault: an instruction that may
// fault needs every flag as it is before it. An access of a group whose
// leader found its page cannot fault: safe says which instruction makes
// one, if any.
func liveness(insts []tinst, safe func(int) bool) {
	live := uint8(fAll)
	for i := len(insts) - 1; i >= 0; i-- {
		ti := &insts[i]
		reads, writes, kills := flagEffects(&ti.inst)
		ti.live, ti.need = live, writes&live
		live = reads | live&^kills
		if ExactFlags && mayFault(&ti.inst) && (safe == nil || !safe(i)) {
			live = fAll
		}
	}
}

// translatable reports whether one may have a translation for the
// instruction: it is what ends a block before the instruction, and what
// counts the instructions that the interpreter runs in a row.
func translatable(i *x.Inst) bool {
	if IsEVEX(i) {
		return evexArm64(i)
	}
	if IsVEX(i) || i.Op >= OpANDN {
		return vexArm64(i)
	}
	switch i.Op {
	case x.SYSCALL, x.CPUID, x.HLT, x.INT, x.UD1, x.UD2, x.STD, x.PUSHF, x.PUSHFQ, x.POPF, x.POPFQ,
		x.SCASB, x.SCASW, x.SCASD, x.SCASQ, x.CMPSB, x.CMPSW, x.CMPSD, x.CMPSQ, x.RCL, x.RCR, x.LAHF, x.SAHF,
		x.FXSAVE, x.FXRSTOR, x.FXSAVE64, x.FXRSTOR64, x.EMMS, x.XGETBV, x.CMPXCHG8B, x.CMPXCHG16B,
		x.XSAVE, x.XSAVE64, x.XSAVEOPT, x.XSAVEOPT64, x.XSAVEC, x.XSAVEC64, x.XRSTOR, x.XRSTOR64,
		x.LOOP, x.LOOPE, x.LOOPNE, x.JCXZ:
		return false
	}
	if i.Op >= x.FABS && i.Op <= x.FYL2XP1 && i.Op != x.FNSTCW && i.Op != x.FLDCW {
		return false
	}
	for _, p := range i.Prefix {
		if p == 0 {
			break
		}
		if p.IsVEX() || p.IsEVEX() {
			return false
		}
	}
	return true
}

// decodeOne reads the instruction that starts code, which is at off of its
// page, if all of it is in code.
func (e *engine) decodeOne(code []byte, off int) (ti tinst, ok bool) {
	inst, ok := e.decodeAt(code)
	if !ok {
		return ti, false
	}
	return tinst{off: off, inst: *inst}, true
}

// translatable reports whether the translator may have a translation for
// the instruction.
func (ti *tinst) translatable() bool { return translatable(&ti.inst) }

// groupAccess says what the translator may do with the memory operand of
// i: read as many bytes as it has, and write them if it is the first
// operand of an instruction that writes it. An access that turns out to be
// another is looked for by itself.
func groupAccess(i *x.Inst) access {
	if _, _, ok := groupable(i); !ok {
		return access{}
	}
	n := i.MemBytes
	_, first := i.Args[0].(x.Mem)
	write := first && i.Op != x.CMP && i.Op != x.TEST && i.Op != x.BT
	return access{ok: n >= 1 && n <= 32, size: n, write: write}
}

// body translates the instructions of a block from insts[from] on, and
// what follows the last of them. It returns where the bytes end that the
// block was made from, and if an instruction has no translation after
// all, says so and leaves its number in n.
func (t *translator) body(insts []tinst, from int, mem []byte, joined bool) (end int, ok bool) {
	e := t.e
	t.n = from
	t.kOut = kHold{}
	ended := false
	for i := from; i < len(insts) && !ended; {
		if t.plain {
			// A leader's code in the copy is where the path that has
			// the group's goes on, which may not have the guest's
			// control of floating point in place, nor an opmask
			// register in a general register.
			t.at[i], t.carryAt[i] = t.pos(), t.carry
			if g := t.in[i]; g >= 0 && t.groups[g].first == i {
				t.fpOn = false
				t.kOut = kHold{}
			}
		} else if g := t.in[i]; g >= 0 && t.groups[g].first == i {
			t.lead(&t.groups[g], i)
			t.kOut = kHold{}
		}
		ok, end := t.one(&insts[i])
		if !ok {
			t.n = i
			return 0, false
		}
		if end {
			ended = true
			break
		}
		t.n++
		i++
	}
	last := &insts[len(insts)-1]
	next := last.off + last.inst.Len
	end = next
	if !ended {
		if joined {
			t.jump(int64(next))
		} else if len(insts) < maxBlock && next < 1<<12 {
			// The next instruction is the interpreter's, and those
			// after it that ahead counts.
			var steps int
			steps, end = e.ahead(mem, next)
			t.exit(exitDesc{kind: xStep, pc: int64(next), k: t.n, steps: steps, syscall: isSyscall(mem, next)})
		} else if _, ok := e.decodeOne(mem[min(next, 1<<12):], next); !ok && next < 1<<12 {
			// One that the next page has the end of.
			end = 1 << 12
			t.exit(exitDesc{kind: xStep, pc: int64(next), k: t.n, steps: 1})
		} else {
			t.jump(int64(next))
		}
	}
	return end, true
}

// place puts the code of block that t made where it runs, and keeps the
// buffers for the next block.
func (e *engine) place(t *translator) uintptr {
	e.bytes = t.bytes(e.bytes[:0])
	entry := e.install(e.bytes)
	if entry != t.hotBase {
		panic("x64: a block is not where it was made for")
	}
	e.stats.Bytes += uint64(len(e.bytes))
	e.words = t.w[:0]
	e.stubsAt = nil
	if len(t.coldW) != 0 {
		e.bytes = (&asm{w: t.coldW}).bytes(e.bytes[:0])
		at := e.installCold(e.bytes)
		if at != t.coldBase {
			panic("x64: the stubs of a block are not where they were made for")
		}
		e.stubsAt = e.code[at-e.codeBase:][:len(e.bytes)]
		e.stats.Bytes += uint64(len(e.bytes))
	}
	return entry
}

// emit translates the instructions of a block. If one of them fails, the
// translator's n says which.
func (e *engine) emit(b *block, insts []tinst, mem []byte, joined bool) (*translator, bool) {
	t, ok := e.emitWith(b, insts, mem, joined, true, false)
	if !ok && t.stray {
		e.stats.Strays++
		return e.emitWith(b, insts, mem, joined, false, false)
	}
	return t, ok
}

// emitWith is emit, with groups or without. The block is made for where
// the code goes on in its segments, and made again once at the start of
// new ones if it does not fit there (moved), which leaves no room unused
// but what the last block of a segment does not need.
func (e *engine) emitWith(b *block, insts []tinst, mem []byte, joined, groups, moved bool) (*translator, bool) {
	pg := b.page
	t := &e.t
	n := len(insts)
	*t = translator{e: e, base: e.codeBase + uintptr(e.pos), pg: pg, late: t.late[:0], exits: t.exits[:0],
		groups: t.groups[:0], in: slices.Grow(t.in[:0], n)[:n], reach: slices.Grow(t.reach[:0], n)[:n], sizes: slices.Grow(t.sizes[:0], n)[:n],
		at: t.at[:0], carryAt: t.carryAt[:0], grouped: noReg, page: hB, order: e.c.order, rip: -1, known: -1,
		coldOn: segmented, coldW: t.coldW[:0], coldBase: e.codeBase + uintptr(e.cold)}
	t.w = e.words[:0]
	t.hotBase = t.base
	if groups {
		t.groups = planGroups(n, func(i int) *x.Inst { return &insts[i].inst }, func(int) int { return 0 }, func(i int) access {
			a := groupAccess(&insts[i].inst)
			t.sizes[i] = uint8(a.size)
			return a
		}, t.in, t.reach, t.groups)
	} else {
		for i := range t.in {
			t.in[i] = -1
		}
	}
	liveness(insts, func(i int) bool {
		g := t.in[i]
		in := &insts[i].inst
		return g >= 0 && t.groups[g].first != i && in.Op != x.DIV && in.Op != x.IDIV && !alignedMove(in)
	})
	mark := e.exits.n
	links := len(pg.links)
	fail := func() (*translator, bool) {
		// Nothing of this attempt stays.
		t.toHot()
		e.exits.n = mark
		pg.links = pg.links[:links]
		e.words = t.w[:0]
		return t, false
	}

	// From another page: the pc is in hA.
	t.addImm(true, hPg, hA, -int64(b.off), hB)
	direct := t.pos()
	// The block is charged in full before it runs.
	charge := t.pos()
	t.addImm(true, hBud, hBud, -1, hB)
	t.late = append(t.late, late{kind: lateBudget, at: t.tbnz(hBud, 63), off: int(b.off)})
	if e.c.shared {
		// Another CPU's interrupt for this one does not wait for Go to
		// look (engine.run).
		t.load(8, hB, hSt, 8*slotIRQ)
		t.load(4, hB, hB, 0)
		t.late = append(t.late, late{kind: lateBudget, at: t.cbnz(false, hB), off: int(b.off)})
	}

	end, ok := t.body(insts, 0, mem, joined)
	if !ok || t.stray {
		return fail()
	}
	b.span = uint16(min(end, 1<<12) - int(b.off))
	t.w[charge] = t.w[charge]&^(0xfff<<10) | uint32(t.n)<<10

	for i := 0; i < len(t.late); i++ {
		l := t.late[i]
		if t.coldStub(l) {
			t.toCold()
		} else {
			t.toHot()
		}
		lates := len(t.late)
		if !l.linked {
			t.bindLate(l.at)
		}
		t.carry = l.carry
		switch l.kind {
		case lateChain:
			// The jump itself is what gets patched later, to a block
			// and back to here.
			stub := t.base + uintptr(4*t.pos())
			id := t.exit(exitDesc{kind: xChain, pc: l.target, site: t.hotBase + uintptr(4*l.at), stub: stub, k: t.n})
			if l.linked {
				pg.links = append(pg.links, uint64(id))
			}
		case lateMiss:
			if l.va != hA {
				t.mov(true, hA, l.va)
			}
			t.exit(exitDesc{kind: xMiss, pc: int64(l.off), resume: t.hotBase + uintptr(4*l.resume), k: l.k,
				size: uint16(l.size), write: l.write, align: l.align})
		case lateGroup:
			if len(t.at) == 0 {
				// The rest of the block from the first leader on,
				// with each access looking for itself.
				n := t.n
				t.at = slices.Grow(t.at, len(insts))[:len(insts)]
				t.carryAt = slices.Grow(t.carryAt, len(insts))[:len(insts)]
				t.plain = true
				// Where every access may fault.
				liveness(insts, nil)
				if _, ok := t.body(insts, l.first, mem, joined); !ok {
					return fail()
				}
				t.plain, t.n = false, n
				break
			}
			if t.carryAt[l.first] != t.carry {
				t.cfinv()
			}
			t.to(t.b(), t.at[l.first])
		case lateStep:
			t.exit(exitDesc{kind: xStep, pc: int64(l.off), k: l.k, steps: 1})
		case lateSlow:
			l.slow()
			t.to(t.b(), l.join)
		case lateCode:
			l.code()
		case lateFP:
			// A call of the stub, and back to after the test.
			t.call(e.fpOn)
			t.to(t.b(), l.at+1)
		case lateStack:
			// The stub that looks in the table, and on with the path
			// if that has the page. If not, or if the access ends in
			// the next page, the engine sees to it.
			if l.va != hA {
				t.mov(true, hA, l.va)
			}
			if l.write {
				t.call(e.stackWrite)
			} else {
				t.call(e.stackRead)
			}
			t.to(t.cbnz(true, hB), l.join)
			out := t.pos()
			t.exit(exitDesc{kind: xMiss, pc: int64(l.off), resume: t.hotBase + uintptr(4*l.resume), k: l.k,
				size: uint16(l.size), write: l.write})
			switch {
			case l.at2 < 0:
			case l.va == hA:
				t.to(l.at2, out)
			default:
				t.bind(l.at2)
				t.mov(true, hA, l.va)
				t.to(t.b(), out)
			}
		case lateBudget:
			t.addImm(true, hBud, hBud, int64(t.n), hB)
			t.exit(exitDesc{kind: xBudget, pc: int64(l.off), k: t.n})
		case lateTaken:
			if refund := t.n - l.k; refund != 0 {
				t.addImm(true, hBud, hBud, int64(refund), hB)
			}
			t.jump(l.target)
		}
		if t.inCold && len(t.late) != lates {
			panic("x64: a stub apart from its block left more for later")
		}
	}
	t.toHot()
	if t.far {
		// A block too long for its own branches: half of it, or none of
		// it if it is one instruction.
		e.exits.n = mark
		pg.links = pg.links[:links]
		e.words = t.w[:0]
		t.n = len(insts) / 2
		return t, false
	}
	if hot, cold := 4*len(t.w), 4*len(t.coldW); e.pos+hot > e.hotEnd || e.cold+cold > e.coldEnd {
		fail()
		if moved || !e.reserve(hot, cold) {
			// The interpreter's, as if the first instruction had
			// no translation.
			t.n, t.stray = 0, false
			return t, false
		}
		return e.emitWith(b, insts, mem, joined, groups, true)
	}
	for _, id := range t.exits {
		d := e.exits.at(uint64(id))
		d.refund = uint64(t.n - d.k)
	}
	b.direct = uintptr(4 * direct)
	return t, true
}
