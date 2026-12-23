package a64

import (
	"encoding/binary"
	"fmt"

	"github.com/adrianliechti/roomette/internal/host"
)

// A late stub is code that the block's straight path branches to: it is
// emitted after the path.
type late struct {
	kind   uint8
	branch int    // the branch on the path that leads here
	k      int    // the block's instructions retired before the stub runs
	pc     uint64 // lateTaken, lateChain: the target; else the instruction
	inst   uint32
	resume int  // lateMiss: where the instruction's code starts
	after  int  // lateMiss: where it ends, if the access may span two pages
	linked bool // lateChain: the branch already goes to the target's block
	cold   bool // branch is a word of the stubs (translator.coldOn)
	// lateStack: the access, through the stack pointer plus disp
	size  uint8
	store bool
	disp  int64
	code  func() // lateCode: emits the stub
	look  lookup
	plain bool // lateChain: the target is the block without shared lookups
}

const (
	lateStep = iota + 100 // the instruction is the reference's after all
	lateCode              // code of the instruction that it does not need on the way through
)

const (
	lateMiss   = iota // an address is not in the table
	lateIRQ           // a pending interrupt at block entry
	lateBudget        // the budget does not cover the block
	lateTaken         // a conditional branch is taken
	lateChain         // the target's block is not known yet
	lateJump          // the target, in rT0, is not in the jump cache
	lateStack         // an access through the stack pointer is not in the stack's page
	lateLookup        // lateMiss of a lookup that several accesses share, with the last byte's address in rT0
)

type translator struct {
	asm
	e     *Engine
	base  uintptr // host address of w[0]
	ppn   uint64  // the block's physical page
	page  *page
	start uint64 // guest pc of the block
	pc    uint64 // guest pc of the instruction being translated
	n     int    // instructions translated
	late  []late
	exits []int // the block's entries in e.exits
	sv    sveBlock
	// The stubs of a block without SVE go to a segment of their own
	// (Code.cold), so that the paths of blocks that run follow each other
	// in the code. While they are emitted, w and base are theirs, and the
	// path's are hot and hotBase.
	coldOn, inCold    bool
	hot, coldW        []uint32
	hotBase, coldBase uintptr

	// The lookups that several accesses share, in blocks without SVE. rT1
	// has the host address that lookup held found for the base register as
	// it was, if held is not negative, and so have the lookups' slots.
	// The words up to own leave it there, whatever they look like.
	sharer
	held, own int
}

// lookupSlots are where a block has what its lookups found. The first is
// SVE's otherwise, and the others a store exclusive's, after which no lookup
// is good any more.
var lookupSlots = [lookups]int{slotStraddle, slotSpare, slotSpare2}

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

// at returns the host address of the branch of l.
func (t *translator) at(l late) uintptr {
	if l.cold {
		return t.coldBase + 4*uintptr(l.branch)
	}
	return t.hotBase + 4*uintptr(l.branch)
}

// branchOf returns the word of the branch of l.
func (t *translator) branchOf(l late) *uint32 {
	switch {
	case l.cold == t.inCold:
		return &t.w[l.branch]
	case l.cold:
		return &t.coldW[l.branch]
	}
	return &t.hot[l.branch]
}

// bindLate points the branch of l to the current position, in the same
// part of the code or the other.
func (t *translator) bindLate(l late) {
	if l.cold == t.inCold {
		t.bind(l.branch)
		return
	}
	w := t.branchOf(l)
	d := uint32((int64(t.base+4*uintptr(t.pos())) - int64(t.at(l))) / 4)
	switch {
	case *w&0x7c000000 == 0x14000000: // b
		*w = *w&^0x3ffffff | d&0x3ffffff
	case *w&0x7e000000 == 0x36000000: // tbz, tbnz: not to the other part
		panic("a64: a test bit and branch to another segment")
	default: // b.cond, cbz, cbnz
		*w = *w&^(0x7ffff<<5) | d&0x7ffff<<5
	}
}

// hotStubs is how many stubs so far go next to the block (coldStub).
func (t *translator) hotStubs() (n int) {
	for _, l := range t.late {
		if !t.coldStub(l) {
			n++
		}
	}
	return n
}

// coldStub says whether the stub of l goes to the stubs' segment: not if
// its branch is a TBZ or TBNZ, which reach 32 KiB.
func (t *translator) coldStub(l late) bool {
	return t.coldOn && (l.cold || *t.branchOf(l)&0x7e000000 != 0x36000000)
}

// cut takes back the code from mark on, of an instruction that has no
// translation after all, with what it left for later and its ways out.
func (t *translator) cut(mark, lates int) {
	t.w, t.late = t.w[:mark], t.late[:lates]
	for n := len(t.sv.restores); n > 0 && t.sv.restores[n-1] >= mark; n-- {
		t.sv.restores = t.sv.restores[:n-1]
	}
}

// exit emits the way out to the dispatcher through exit d, and returns the
// exit's number.
func (t *translator) exit(d exitDesc) int {
	t.sveRestore()
	id := t.exitID(d)
	t.movConst(rT0, uint64(id))
	t.emit(bAbs(t.base, t.pos(), t.e.exitCommon))
	return id
}

// exitID adds exit d of the block, whose code is elsewhere, and returns
// its number.
func (t *translator) exitID(d exitDesc) int {
	d.pc -= t.start &^ 0xfff
	id := t.e.exits.add(d)
	t.exits = append(t.exits, id)
	return id
}

// pcConst loads the guest address v, which the block has at this place in
// its page, into h: the address of the page as the guest has it now, plus
// how far v is from it. scratch is another register, for a v far away.
func (t *translator) pcConst(h uint32, v uint64, scratch uint32) {
	t.loadSlot(h, slotPage)
	switch d := int64(v - t.start&^0xfff); {
	case d == 0:
	case d > -1<<24 && d < 1<<24:
		t.addImm(h, h, d)
	default:
		t.movConst(scratch, uint64(d))
		t.emit(0x8b000000 | scratch<<16 | h<<5 | h) // add h, h, scratch
	}
}

// arrive is the end of a probe that found its block: the page of the pc in
// rT0 is the one whose code runs next.
// probeCall is probe for a call: it goes to the block with BLR, and the
// word after that is where the host returns to (call). The second entry
// of the set is a stub's.
func (t *translator) probeCall() {
	t.emit(0x91400000 | tlbSize*32>>12<<10 | rSt<<5 | rT2)     // add x26, x27, #(the size of the table)
	t.emit(0xd3400000 | 2<<16 | (jcBits+1)<<10 | rT0<<5 | rT1) // ubfx x17, x16, #2, #jcBits: jcIndex
	t.emit(0x8b001400 | rT1<<16 | rT2<<5 | rT1)                // add x17, x26, x17, lsl #5
	t.ldrX(rT2, rT1, 0)
	t.emit(0xca000000 | rT0<<16 | rT2<<5 | rT2) // eor x26, x26, x16
	var hit int
	t.late = append(t.late, late{kind: lateCode, branch: t.cbnz(rT2), code: func() {
		t.ldrX(rT2, rT1, 16)
		t.emit(0xca000000 | rT0<<16 | rT2<<5 | rT2)
		t.late = append(t.late, late{kind: lateJump, branch: t.cbnz(rT2), k: t.n})
		t.emit(0x91004000 | rT1<<5 | rT1) // add x17, x17, #16: the second entry
		t.emit(bAbs(t.base, t.pos(), t.hotBase+4*uintptr(hit)))
	}})
	hit = t.pos()
	t.emit(0x9274cc00 | rT0<<5 | rT2) // and x26, x16, #0xfffffffffffff000
	t.storeSlot(rT2, slotPage)
	t.ldrX(rT1, rT1, 8)
	t.emit(0xd63f0000 | rT1<<5) // blr x17
}

func (t *translator) arrive() {
	t.emit(0x9274cc00 | rT0<<5 | rT2) // and x26, x16, #0xfffffffffffff000
	t.storeSlot(rT2, slotPage)
	t.ldrX(rT1, rT1, 8)
	t.br(rT1)
}

// probe continues at the guest pc in rT0 if the jump cache has its block.
// A set of the cache has two entries, so that two targets which share a set
// do not replace each other at every turn.
func (t *translator) probe() {
	t.sveRestore()
	t.emit(0x91400000 | tlbSize*32>>12<<10 | rSt<<5 | rT2)     // add x26, x27, #(the size of the table)
	t.emit(0xd3400000 | 2<<16 | (jcBits+1)<<10 | rT0<<5 | rT1) // ubfx x17, x16, #2, #jcBits: jcIndex
	t.emit(0x8b001400 | rT1<<16 | rT2<<5 | rT1)                // add x17, x26, x17, lsl #5
	t.ldrX(rT2, rT1, 0)
	t.emit(0xca000000 | rT0<<16 | rT2<<5 | rT2) // eor x26, x26, x16
	second := t.cbnz(rT2)
	t.arrive()
	t.bind(second)
	t.ldrX(rT2, rT1, 16)
	t.emit(0xca000000 | rT0<<16 | rT2<<5 | rT2)
	t.late = append(t.late, late{kind: lateJump, branch: t.cbnz(rT2), k: t.n})
	t.emit(0x91004000 | rT1<<5 | rT1) // add x17, x17, #16: the second entry
	t.arrive()
}

// jump continues at a guest pc that is known now.
func (t *translator) jump(target uint64) {
	if target == t.start && t.sv.on && t.e.linking {
		// Round again: the scratch registers stay as they are.
		t.b(t.sv.body)
		return
	}
	t.sveRestore()
	if target>>12 != t.start>>12 {
		// Another page may be mapped differently by the time this
		// runs, so the cache of the current mappings decides.
		t.pcConst(rT0, target, rT1)
		t.probe()
		return
	}
	t.chain(target, 0, false)
}

// chain emits a branch to target, in the block's page: B, or BL if link is
// 1<<31. plain says that it is to the block there that shares no lookups.
func (t *translator) chain(target uint64, link uint32, plain bool) {
	off := target & 0xfff
	if plain {
		off |= 1
	}
	if b := t.page.block(off); b != nil && b.entry != 0 && t.e.linking {
		// Straight there, like a branch that link redirects later: it
		// has a way back to the engine too, for when the page's code
		// may have changed.
		t.late = append(t.late, late{kind: lateChain, branch: t.pos(), pc: target, linked: true, plain: plain})
		t.emit(bAbs(t.base, t.pos(), b.entry) | link)
		return
	}
	t.late = append(t.late, late{kind: lateChain, branch: t.pos(), pc: target, plain: plain})
	t.emit(0x14000000 | link)
}

// calls says whether calls and returns of the block go through the ring of
// calls (call): not in a block with SVE, whose scratch registers they would
// have to put back.
func (t *translator) calls() bool { return !t.sv.on }

// call emits a call of the guest, as a BL or BLR that the host's
// prediction of returns pairs with the RET of the guest's return (ret).
// Guest X30 is the return address, which the next place of the ring of
// calls (state.ring) has with where the host returns to: the word after
// what to emits, the way to the callee that ends in that BL or BLR. The
// return comes back with the guest's address in rT0, which is in the page
// of the block or at its end, and goes on from there.
func (t *translator) call(to func()) {
	back := t.pc + 4
	g30 := uint32(gmap[30])
	t.pcConst(g30, back, rT1)
	t.ldpX(rT0, rZR, rSt, ringTop)
	t.addImm(rT1, rT0, 16)
	t.emit(0xb3400000 | 8<<10 | rT1<<5 | rT0) // bfxil x16, x17, #0, #9: round the ring
	t.stpX(rT0, rZR, rSt, ringTop)
	adr := t.pos()
	t.emit(0x10000000 | rT1)                    // adr x17, the word after the BL, below
	t.emit(0xa9000000 | rT1<<10 | rT0<<5 | g30) // stp x30's, x17, [x16]
	to()
	t.w[adr] |= uint32(t.pos()-adr) & 0x7ffff << 5
	t.addImm(rT0, rT0, -int64(back-t.start&^0xfff))
	t.storeSlot(rT0, slotPage)
	t.jump(back)
}

// ret emits a return of the guest to the address in host register h: a RET
// to where the host comes back from the ring's last call if that call's
// return address is h's, else the jump cache's block.
func (t *translator) ret(h uint32) {
	t.ldpX(rT0, rZR, rSt, ringTop)
	t.ldpX(rT1, rT2, rT0, 0)
	t.emit(0xca000000 | h<<16 | rT1<<5 | rT1) // eor x17, x17, h
	t.late = append(t.late, late{kind: lateCode, branch: t.cbnz(rT1), code: func() {
		t.movReg(rT0, h)
		t.probe()
	}})
	t.addImm(rT1, rT0, -16)
	t.emit(0xb3400000 | 8<<10 | rT1<<5 | rT0) // bfxil x16, x17, #0, #9
	t.stpX(rT0, rZR, rSt, ringTop)
	t.movReg(rT0, h)
	t.emit(0xd65f0000 | rT2<<5) // ret x26
}

// rename emits inst with the guest registers in its fields replaced by
// their host registers. It reports false if the instruction names more
// registers kept in memory than there are scratch registers.
func (t *translator) rename(inst uint32, uses []use) bool {
	scratch := [...]uint32{rT0, rT1, rT2}
	var guest [3]uint8
	var read, written [3]bool
	n := 0
	for _, u := range uses {
		g := uint8(inst >> u.pos & 31)
		h := uint32(rZR)
		switch {
		case g == 31 && u.flags&fSP != 0:
			h = rSP
		case g == 31:
		case gmap[g]&isMem == 0:
			h = uint32(gmap[g])
		default:
			i := 0
			for i < n && guest[i] != g {
				i++
			}
			if i == n {
				if n == len(scratch) {
					return false
				}
				guest[n] = g
				n++
			}
			read[i] = read[i] || u.flags&fR != 0
			written[i] = written[i] || u.flags&fW != 0
			h = scratch[i]
		}
		inst = inst&^(31<<u.pos) | h<<u.pos
	}
	for i := range n {
		if read[i] {
			t.loadSlot(scratch[i], memSlot(gmap[guest[i]]))
		}
	}
	t.emit(inst)
	for i := range n {
		if written[i] {
			t.storeSlot(scratch[i], memSlot(gmap[guest[i]]))
		}
	}
	return true
}

// setReg emits code that sets guest register g with f, which is given the
// host register to set.
func (t *translator) setReg(g uint8, f func(h uint32)) {
	switch {
	case g == 31:
	case gmap[g]&isMem != 0:
		f(rT0)
		t.storeSlot(rT0, memSlot(gmap[g]))
	default:
		f(uint32(gmap[g]))
	}
}

// getReg returns the host register that holds guest register g, which is
// scratch if g is kept in memory.
func (t *translator) getReg(g uint8, scratch uint32) uint32 {
	switch {
	case g == 31:
		return rZR
	case gmap[g]&isMem != 0:
		t.loadSlot(scratch, memSlot(gmap[g]))
		return scratch
	}
	return uint32(gmap[g])
}

// check emits the lookup of the guest address in rT0 for an access of size
// bytes and leaves the difference between host and guest address in rT1.
// first says that rT0 is the first byte's address, not yet the last's.
func (t *translator) check(src uint32, size int, write bool, inst uint32, resume int) {
	t.emit(0x92740000 | (tlbBits-1)<<10 | src<<5 | rT1) // and x17, src, #(tlbSize-1)<<12
	last := src                                         // the register with the address of the last byte
	if size > 1 {
		t.addImm(rT0, src, int64(size-1))
		last = rT0
	}
	t.emit(0x8b401c00 | rT1<<16 | rSt<<5 | rT1) // add x17, x27, x17, lsr #7
	off := int64(0)
	if write {
		off = 16
	}
	t.ldpX(rT2, rT1, rT1, off)
	t.emit(0xca400000 | last<<16 | 12<<10 | rT2<<5 | rT2) // eor x26, x26, last, lsr #12
	t.late = append(t.late, late{kind: lateMiss, branch: t.cbnz(rT2), k: t.n, pc: t.pc, inst: inst, resume: resume})
}

// stackFor emits the look for an access through the stack pointer, which
// is in the page that the stack was last found in most of the time:
// state.stack has its number, and the address need not wait for the table.
// The look compares the page of the stack pointer plus disp rounded down to
// 16, and that this address is a multiple of 16, as the stack pointer of a
// guest of Linux is: the access, which canStack says ends in those 16
// bytes, is in the page then. The guest's flags stay as they are. The
// table is the stub's (lateStack). stackFor leaves what the host adds to
// the guest address in rT1, and returns the register that has the address
// for an access that can add rT1 to it as it is: rSP or rT0, else rZR. The
// stub leaves the stack pointer plus disp in rT0 too.
func (t *translator) stackFor(inst uint32, m memOp, resume int) uint32 {
	if m.Store {
		t.ldpX(rT1, rT2, rSt, stackStores)
	} else {
		t.ldpX(rT2, rT1, rSt, stackLoads)
	}
	at := uint32(rSP)
	if d := m.Disp &^ 15; d != 0 {
		t.addImm(rT0, rSP, d)
		at = rT0
	}
	t.emit(0xca400000 | at<<16 | 12<<10 | rT2<<5 | rT2) // eor x26, x26, at, lsr #12
	t.emit(0xaa000000 | at<<16 | 60<<10 | rT2<<5 | rT2) // orr x26, x26, at, lsl #60
	direct := uint32(rZR)
	if m.Kind == MSingle && m.Disp&15 == 0 {
		direct = at
	}
	t.late = append(t.late, late{kind: lateStack, branch: t.cbnz(rT2), k: t.n, pc: t.pc, inst: inst, resume: resume,
		size: m.Total, store: m.Store, disp: m.Disp})
	return direct
}

// canStack says whether stackFor takes an access through the stack
// pointer: one that ends in the 16 bytes from its address rounded down.
func canStack(m memOp) bool {
	return m.Base == 31 && !m.Regoff && m.Kind != MLiteral && m.Disp&15+int64(m.Total) <= 16
}

// stackStub is the way of an access through the stack pointer to the
// table, when the stack's page is not the one that it is in: the code that
// every block shares for it (Code.emitStubs), and what that needs to know.
func (t *translator) stackStub(l late) {
	to := t.e.stackLoad
	if l.store {
		to = t.e.stackStore
	}
	id := t.exitID(exitDesc{kind: xMiss, pc: l.pc, inst: l.inst, resume: t.hotBase + 4*uintptr(l.resume), after: t.hotBase + 4*uintptr(l.after), k: l.k})
	t.emit(0x10000000 | 2<<5 | rT1) // adr x17, the two words after the next
	t.emit(bAbs(t.base, t.pos(), to))
	t.emit(uint32(int32(l.disp)<<4) | uint32(l.size-1))
	t.emit(uint32(id))
	t.emit(bAbs(t.base, t.pos(), t.at(l)+4))
}

// leadLookup looks up the bytes of t.looks[i] for the accesses that share it, and
// leaves the host's address for the guest's in b in rT1: b is a guest
// register's, or rT0. save says that rT1 will not do for all of them.
func (t *translator) leadLookup(i int, b uint32, inst uint32, resume int, save bool) {
	l := t.looks[i]
	src := b
	if l.lo != 0 {
		t.addImm(rT1, b, l.lo)
		src = rT1
	}
	t.emit(0x92740000 | (tlbBits-1)<<10 | src<<5 | rT1) // and x17, src, #(tlbSize-1)<<12
	t.addImm(rT0, b, l.hi-1)
	t.emit(0x8b401c00 | rT1<<16 | rSt<<5 | rT1)         // add x17, x27, x17, lsr #7
	off := int64(0)
	if l.write {
		off = 16
	}
	t.ldpX(rT2, rT1, rT1, off)
	t.emit(0xca400000 | rT0<<16 | 12<<10 | rT2<<5 | rT2) // eor x26, x26, x16, lsr #12
	t.late = append(t.late, late{kind: lateLookup, branch: t.cbnz(rT2), k: t.n, pc: t.pc, inst: inst, resume: resume, look: l})
	if b == rT0 {
		t.addImm(rT0, rT0, 1-l.hi)
	}
	t.emit(0x8b000000 | b<<16 | rT1<<5 | rT1) // add x17, x17, b
	if save {
		t.storeSlot(rT1, lookupSlots[i])
	}
	t.held = i
}

// reaches says whether an access has a form for d bytes from its base.
func (m *memOp) reaches(d int64) bool {
	e := int64(m.Elem)
	if m.Kind == MPair {
		return d%e == 0 && d >= -64*e && d < 64*e
	}
	return d%e == 0 && d >= 0 && d < 4096*e || d >= -256 && d < 256
}

// near makes the access m, which is inst, d bytes from the host address in
// rT1. rt and rt2 are the host's data registers.
func (t *translator) near(inst uint32, m memOp, d int64, rt, rt2 uint32) {
	if !m.reaches(d) {
		t.addImm(rT1, rT1, d)
		t.held, d = -1, 0
	}
	e := int64(m.Elem)
	switch op := inst & (3<<30 | 1<<26 | 3<<22); {
	case m.Kind == MPair:
		op = inst & (3<<30 | 1<<26 | 1<<22)
		t.emit(0x29000000 | op | uint32(d/e)&0x7f<<15 | rt2<<10 | rT1<<5 | rt)
	case d >= 0 && d%e == 0:
		t.emit(0x39000000 | op | uint32(d/e)<<10 | rT1<<5 | rt)
	default:
		t.emit(0x38000000 | op | uint32(d)&0x1ff<<12 | rT1<<5 | rt)
	}
}

// did follows an instruction that was translated, for the lookups. mark and
// lates are what the block had before it: rT1 is good for the next one if
// no word can have changed it, nor a stub that comes back to the path.
func (t *translator) did(inst uint32, mark, lates int) {
	for _, w := range t.w[max(mark, t.own):] {
		if w&31 == rT1 || w>>5&31 == rT1 || w>>10&31 == rT1 || w>>16&31 == rT1 {
			t.held = -1
			break
		}
	}
	for _, l := range t.late[lates:] {
		if l.kind != lateTaken && l.kind != lateLookup {
			t.held = -1
		}
	}
	t.ran(inst)
}

// mem translates a load or store.
func (t *translator) mem(inst uint32, m memOp) bool {
	if m.Prefetch {
		return true
	}
	resume := t.pos()
	// base loads the guest's base address into a host register.
	var base func(scratch uint32) uint32
	switch {
	case m.Kind == MLiteral:
		addr := t.pc + uint64(m.Lit)
		base = func(scratch uint32) uint32 { t.pcConst(scratch, addr, rT1); return scratch }
	case m.Base == 31:
		base = func(uint32) uint32 { return rSP }
	default:
		base = func(scratch uint32) uint32 { return t.getReg(m.Base, scratch) }
	}
	share, leads := t.share(t.pc, t.n, &m)
	if leads {
		l := t.looks[share]
		save := l.last != t.pc+4 || !m.reaches(m.Disp)
		b := uint32(rT0)
		if m.Regoff {
			t.emit(0x8b200000 | t.getReg(m.Rm, rT1)<<16 | uint32(m.Option)<<13 | uint32(m.Shift)<<10 | base(rT0)<<5 | rT0)
		} else {
			b = base(rT0)
		}
		t.leadLookup(share, b, inst, resume, save)
	} else if share >= 0 && t.held != share {
		t.loadSlot(rT1, lookupSlots[share])
		t.held = share
	}
	rm := uint32(rZR)
	direct := uint32(rZR) // the register with the guest address, if the access can use it
	dataScratch := [...]uint32{rT0, rT2}
	switch {
	case share >= 0:
	case m.Regoff:
		// add x16, base, rm, extend #shift
		rm = t.getReg(m.Rm, rT1)
		t.emit(0x8b200000 | rm<<16 | uint32(m.Option)<<13 | uint32(m.Shift)<<10 | base(rT0)<<5 | rT0)
		t.check(rT0, int(m.Total), m.Store, inst, resume)
		dataScratch[0] = rT2
	case canStack(m) && !t.sv.on:
		// The data cannot go through rT0 if the address is there.
		if direct = t.stackFor(inst, m, resume); direct == rT0 {
			dataScratch[0] = rT2
		}
	default:
		b := base(rT0)
		if m.Disp != 0 {
			t.addImm(rT0, b, m.Disp)
			b = rT0
		}
		t.check(b, int(m.Total), m.Store, inst, resume)
		// The address is one of the guest's registers as it is: the
		// access adds what the table has to it by itself.
		if b != rT0 && m.Kind != MPair && m.Kind != MLiteral {
			direct = b
		}
	}
	if direct == rZR && share < 0 {
		t.emit(0x8b000000 | base(rT0)<<16 | rT1<<5 | rT1) // add x17, x17, base
	}
	if m.Regoff && share < 0 {
		// The index again, now that rT1 is the base.
		rm = t.getReg(m.Rm, rT0)
		inst = inst&^(31<<16) | rm<<16
	}

	// The data registers: a general register kept in memory goes through
	// rT0 or rT2, which the lookup no longer needs.
	rt, rt2 := uint32(m.Rt), uint32(m.Rt2)
	var slots [2]int
	if !m.Vec {
		for i, r := range []*uint32{&rt, &rt2} {
			scratch := dataScratch[i]
			if i == 1 && m.Kind != MPair {
				break
			}
			if g := uint8(*r); g != 31 && gmap[g]&isMem != 0 {
				slots[i] = memSlot(gmap[g])
				if m.Store {
					t.loadSlot(scratch, slots[i])
				}
				*r = scratch
			} else if g != 31 {
				*r = uint32(gmap[g])
			}
		}
	}

	switch {
	case share >= 0:
		t.near(inst, m, t.looks[share].moved+m.Disp, rt, rt2)
	case m.Kind == MLiteral:
		op := [...]uint32{0xb9400000, 0xf9400000, 0xb9800000}[inst>>30]
		if m.Vec {
			op = [...]uint32{0xbd400000, 0xfd400000, 0x3dc00000}[inst>>30]
		}
		t.emit(op | rT1<<5 | rt)
	case m.Kind == MPair:
		w := inst&^(31<<10|31<<5|31) | rt2<<10 | rT1<<5 | rt
		if form := inst >> 23 & 3; form&1 != 0 {
			w = w&^(3<<23) | 2<<23 // signed offset
			if form == 1 {
				w &^= 0x7f << 15
			}
		}
		t.emit(w)
	default:
		if direct != rZR {
			// The same load or store, of [direct, x17].
			t.emit(0x38206800 | inst&(3<<30|1<<26|3<<22) | rT1<<16 | direct<<5 | rt)
			break
		}
		w := inst&^(31<<5|31) | rT1<<5 | rt
		if inst>>24&1 == 0 && inst>>21&1 == 0 {
			if inst>>10&3 == 1 {
				w &^= 0x1ff << 12
			}
			w &^= 3 << 10 // unscaled offset
		}
		t.emit(w)
	}
	if !m.Store {
		for i, slot := range slots {
			if slot != 0 {
				t.storeSlot(dataScratch[i], slot)
			}
		}
	}
	if m.Wback {
		switch {
		case m.Base == 31:
			t.addImm(rSP, rSP, m.Wdisp)
		case gmap[m.Base]&isMem != 0:
			t.loadSlot(rT0, memSlot(gmap[m.Base]))
			t.addImm(rT0, rT0, m.Wdisp)
			t.storeSlot(rT0, memSlot(gmap[m.Base]))
		default:
			t.addImm(uint32(gmap[m.Base]), uint32(gmap[m.Base]), m.Wdisp)
		}
	}
	if share >= 0 {
		t.own = t.pos()
	}
	return true
}

// one translates the instruction at t.pc. ok is false if it has to run on
// the reference; end says that the block ends with it.
func (t *translator) one(inst uint32) (ok, end bool) {
	if inst>>25&0xf == 2 && t.e.isa&IsaSVE != 0 {
		return t.sve(inst), false
	}
	// What the reference makes of it, or a miss, puts back what the guest
	// has in SVE's scratch registers.
	t.drop(32)
	if t.sv.on {
		defer func() {
			between, sets := between(inst)
			t.flagsAfter(ok && between, sets)
		}()
	}
	if ok, end, done := t.v86(inst); done {
		return ok, end
	}
	switch inst >> 25 & 0xf {
	case 8, 9:
		if inst>>24&3 == 0 { // adr, adrp
			imm := Sext(inst>>5&0x7ffff, 19)<<2 | int64(inst>>29&3)
			v := t.pc + uint64(imm)
			if inst>>31 != 0 {
				v = t.pc&^0xfff + uint64(imm<<12)
			}
			t.setReg(uint8(inst&31), func(h uint32) { t.pcConst(h, v, rT1) })
			return true, false
		}
	case 10, 11:
		switch {
		case inst&0x7c000000 == 0x14000000: // b, bl
			target := t.pc + uint64(Sext(inst&0x3ffffff, 26)<<2)
			if inst>>31 != 0 && t.calls() {
				t.n++
				t.call(func() {
					if target>>12 == t.start>>12 {
						t.chain(target, 1<<31, false)
						return
					}
					t.pcConst(rT0, target, rT1)
					t.probeCall()
				})
				return true, true
			}
			if inst>>31 != 0 {
				t.setReg(30, func(h uint32) { t.pcConst(h, t.pc+4, rT1) })
			}
			t.n++
			t.jump(target)
			return true, true
		case inst&0x7e000000 == 0x34000000, inst&0x7e000000 == 0x36000000, inst&0xff000010 == 0x54000000:
			// cbz, cbnz, tbz, tbnz, b.cond: the taken path is a stub.
			target := t.pc + uint64(Sext(inst>>5&0x7ffff, 19)<<2)
			w := inst &^ (0x7ffff << 5)
			if inst&0x7e000000 == 0x36000000 {
				target = t.pc + uint64(Sext(inst>>5&0x3fff, 14)<<2)
				w = inst &^ (0x3fff << 5)
			}
			if inst>>24 != 0x54 {
				w = w&^31 | t.getReg(uint8(inst&31), rT0)
			}
			if t.sv.on && inst&0x7e000000 == 0x36000000 {
				// tbz and tbnz the other way, over a branch that
				// reaches the stub.
				t.emit(w ^ 1<<24 | 2<<5)
				w = 0x14000000
			}
			t.late = append(t.late, late{kind: lateTaken, branch: t.pos(), k: t.n + 1, pc: target})
			t.emit(w)
			return true, false
		case inst&0xff9ffc1f == 0xd61f0000 && inst>>21&3 != 3: // br, blr, ret
			if inst>>21&3 == 2 {
			}
			switch g := uint8(inst >> 5 & 31); {
			case inst>>21&3 == 1 && t.calls():
				// The target before the return address.
				t.movReg(rT2, t.getReg(g, rT2))
				t.n++
				t.call(func() {
					t.movReg(rT0, rT2)
					t.probeCall()
				})
				return true, true
			case inst>>21&3 == 2 && t.calls() && g != 31 && gmap[g]&isMem == 0:
				t.n++
				t.ret(uint32(gmap[g]))
				return true, true
			}
			t.movReg(rT0, t.getReg(uint8(inst>>5&31), rT0))
			if inst>>21&3 == 1 {
				t.setReg(30, func(h uint32) { t.pcConst(h, t.pc+4, rT1) })
			}
			t.n++
			t.probe()
			return true, true
		case inst&0xffe0001f == 0xd4000001: // svc: the kernel's, with pc past it
			t.n++
			t.exit(exitDesc{kind: xEvent, pc: t.pc + 4, k: t.n, inst: EvSyscall})
			return true, true
		case inst&0xffffffe0 == 0xd50b7520: // ic ivau: the engine's to hear of, whatever the address
			t.storeSlot(t.getReg(uint8(inst&31), rT0), slotAux)
			t.n++
			t.exit(exitDesc{kind: xICache, pc: t.pc + 4, k: t.n})
			return true, true
		case inst&0xfffff01f == 0xd503201f: // the hints: nothing
			return true, false
		case inst&0xffffffe0 == 0xd53bd040: // mrs xt, tpidr_el0
			t.setReg(uint8(inst&31), func(h uint32) { t.loadSlot(h, slotTPIDR) })
			return true, false
		case inst&0xffffffe0 == 0xd51bd040: // msr tpidr_el0, xt
			t.storeSlot(t.getReg(uint8(inst&31), rT0), slotTPIDR)
			return true, false
		}
		return t.system(inst), false
	case 4, 6, 12, 14:
		mark, lates := t.pos(), len(t.late)
		ok := false
		if m, plain := DecodeMem(inst); plain {
			ok = t.mem(inst, m)
			for i := lates; ok && i < len(t.late); i++ {
				t.late[i].after = t.pos()
			}
		} else {
			ok = t.atomic(inst)
			if m, _ := access(inst); ok && m.structs {
				// One that spans two pages is made by the engine,
				// with what it adds to the base register.
				for i := lates; i < len(t.late); i++ {
					if t.late[i].kind == lateMiss {
						t.late[i].after = t.pos()
					}
				}
			}
		}
		if !ok {
			t.cut(mark, lates)
		}
		return ok, false
	}
	uses, ok := regOnly(inst)
	if !ok || !hostRegisterOp(inst) {
		return false, false
	}
	mark, lates := t.pos(), len(t.late)
	t.fpGuard(inst)
	if !t.rename(inst, uses) {
		t.cut(mark, lates)
		return false, false
	}
	return true, false
}

// pass translates the block's instructions from where t is, the first
// limit of them at most, while its code has fewer than words words if it
// has SVE. It says whether it stopped at a branch that ends the block, and
// whether the code was full.
func (t *translator) pass(code []byte, limit, words int, count bool) (ended, full bool) {
	for t.n < limit && t.n < maxBlock && t.pc>>12 == t.start>>12 {
		if t.sv.on && t.pos() > words || t.coldOn && (4*t.pos()+stubBound*t.hotStubs() > pathRoom || stubBound*len(t.late) > stubRoom-4*stubBound) {
			return false, true
		}
		inst := binary.LittleEndian.Uint32(code[t.pc-t.start:])
		mark, lates := t.pos(), len(t.late)
		ok, end := t.one(inst)
		if !ok {
			break
		}
		if count {
			t.e.countRegisters(inst)
		}
		if end {
			return true, false
		}
		t.did(inst, mark, lates)
		t.n++
		t.pc += 4
	}
	return false, false
}

// stubBound is the most bytes of stubs that a late is sure to take,
// counting those that its stub adds: a taken branch to another page probes
// the jump cache.
const stubBound = 160

// finish ends a pass that did not end with a branch: the next instruction
// is the reference's, or another block's if the block is full. It returns
// 1 if it is the reference's.
func (t *translator) finish(ended, full bool) (ahead int) {
	switch {
	case ended:
		return 0
	case t.pc>>12 == t.start>>12 && t.n < maxBlock && !full:
		t.exit(exitDesc{kind: xStep, pc: t.pc, k: t.n})
		return 1
	}
	t.jump(t.pc)
	return 0
}

// tbnz63Far is tbnz63 that reaches as far as cbnz, in a block with SVE,
// whose code with its stubs may be longer than tbnz reaches.
func (t *translator) tbnz63Far(rt uint32) int {
	if !t.sv.on {
		return t.tbnz63(rt)
	}
	t.emit(0xb6f80040 | rt) // tbz xt, #63, over the next
	t.emit(0x14000000)      // b
	return t.pos() - 1
}

// translate makes the block that starts at pc, whose code is at phys.
func (e *Engine) translate(pc uint64, pg *page) *block {
	ppn := pg.ppn
	phys := ppn<<12 | pc&0xfff
	b := &block{key: blockKey(phys), page: pg}
	if e.plain {
		b.key |= 1
	}
	pg.insert(b)
	if !e.reserve(pathRoom+4*stubBound, stubRoom) {
		e.Stats.Untranslated++
		e.extent(b, 0, 1)
		return b
	}

	t := translator{e: e, base: e.codeBase + uintptr(e.pos), ppn: ppn, page: pg, start: pc, pc: pc}
	t.w = e.words[:0]
	// From what the page had when it was last looked at, which is what
	// the block is compared with later, and not from what it has now:
	// another CPU of the guest may be storing into it.
	code := pg.was[pc&0xfff:]
	t.sveScan(code)
	if t.sv.on {
		// All of it in one segment, which may take another one.
		if !e.reserve(blockRoom, 0) {
			e.Stats.Untranslated++
			e.extent(b, 0, 1)
			return b
		}
		t.base = e.codeBase + uintptr(e.pos)
	} else {
		t.coldOn, t.coldBase, t.coldW = true, e.codeBase+uintptr(e.cold), e.coldWords[:0]
		if !e.plain {
			t.code, t.from = code, pc
		}
	}
	t.held = -1
	t.hotBase = t.base

	if e.shared {
		t.loadSlot(rT0, slotIRQ)
		t.ldrW(rT0, rT0, 0)
		t.late = append(t.late, late{kind: lateIRQ, branch: t.cbnz(rT0), pc: pc})
	}
	// The block is charged in full before it runs.
	charge := t.pos()
	t.emit(0xd1000000 | rBudget<<5 | rBudget) // sub x29, x29, #n
	t.late = append(t.late, late{kind: lateBudget, branch: t.tbnz63Far(rBudget), pc: pc})

	// A block with SVE is made for the predicates that it reads before it
	// writes them all true, if it reads any, and again for any predicates:
	// a guard between the two picks one.
	guard := -1
	if t.sv.on {
		guard = t.pos()
		t.emit(0x14000000) // b to the guard
		t.sv.spec = true
	}
	ended, full := t.pass(code, maxBlock, sveWords, e.Stats.StepWords != nil)
	t.sv.spec = false
	if t.n == 0 {
		e.Stats.Untranslated++
		e.extent(b, 0, 1)
		return b
	}
	n, ahead := t.n, t.finish(ended, full)
	switch {
	case guard >= 0 && len(t.sv.assume) == 0:
		t.w[guard] = 0xd503201f // nop
	case guard >= 0:
		t.bind(guard)
		general := t.sveGuard()
		t.b(guard + 1)
		for _, at := range general {
			t.bind(at)
		}
		t.pc, t.n, t.sv.know, t.sv.written = pc, 0, [17]pknow{}, 0
		t.drop(32)
		t.sv.flags, t.sv.pst, t.sv.dead = [2]int{}, [17]pstore{}, [2]int{}
		limit := n
		if ended {
			limit++
		}
		ended2, full2 := t.pass(code, limit, 3*sveWords, false)
		if !ended2 && !full2 && t.n == limit {
			full2 = full
		}
		n2 := t.n
		ahead2 := t.finish(ended2, full2)
		if n2 > n || n2 == n && ahead2 > ahead {
			n, ahead = n2, ahead2
		}
	}
	t.n = n
	e.extent(b, t.n, ahead)
	t.w[charge] |= uint32(t.n) << 10

	for i := 0; i < len(t.late); i++ {
		l := t.late[i]
		if t.coldStub(l) {
			t.toCold()
		} else {
			t.toHot()
		}
		lates := len(t.late)
		t.stub(l)
		for k := lates; k < len(t.late); k++ {
			t.late[k].cold = t.inCold
		}
	}
	t.toHot()
	if t.coldOn && 4*len(t.w) > pathRoom+4*stubBound {
		panic(fmt.Sprintf("a64: the block at %#x took %d bytes, more than its room", pc, 4*len(t.w)))
	}
	t.svePool()
	for _, id := range t.exits {
		d := e.exits.at(uint64(id))
		d.refund = uint64(t.n - d.k)
	}
	b.n = t.n
	skip := t.svePrologue()
	b.entry = e.install(t.w) + 4*uintptr(skip)
	if host.PerfMap {
		host.NameCode(t.hotBase, 4*len(t.w), fmt.Sprintf("arm64:%#x", pc))
	}
	e.words = t.w[:0]
	if len(t.coldW) != 0 {
		e.installCold(t.coldW)
	}
	e.coldWords = t.coldW[:0]
	e.Stats.Blocks++
	e.Stats.Insts += uint64(t.n)
	e.Stats.Words += uint64(len(t.w) + len(t.coldW))
	return b
}

// stub emits the stub of l, which its branch goes to.
func (t *translator) stub(l late) {
	if l.kind == lateChain {
		// The branch itself is what gets patched later, to a block and
		// back to here.
		stub := t.base + 4*uintptr(t.pos())
		if !l.linked {
			t.bindLate(l)
		}
		id := t.exit(exitDesc{kind: xChain, pc: l.pc, site: t.at(l), stub: stub, k: t.n, plain: l.plain})
		if l.linked {
			t.page.links = append(t.page.links, uint64(id))
		}
		return
	}
	t.bindLate(l)
	switch l.kind {
	case lateMiss:
		d := exitDesc{kind: xMiss, pc: l.pc, inst: l.inst, resume: t.hotBase + 4*uintptr(l.resume), k: l.k}
		if l.after != 0 {
			d.after = t.hotBase + 4*uintptr(l.after)
		}
		t.exit(d)
	case lateLookup:
		// The page may be missing, or the bytes in two pages: those
		// are for the block without shared lookups.
		m, _ := DecodeMem(l.inst)
		t.addImm(rT1, rT0, l.look.lo+1-l.look.hi)
		t.emit(0xca000000 | rT0<<16 | rT1<<5 | rT1) // eor x17, x17, x16
		t.emit(0xd34cfc00 | rT1<<5 | rT1)           // lsr x17, x17, #12
		two := t.cbnz(rT1)
		t.exit(exitDesc{kind: xLookup, pc: l.pc, inst: l.inst, resume: t.hotBase + 4*uintptr(l.resume), k: l.k,
			from: int32(l.look.lo - m.Disp), to: int32(l.look.hi - m.Disp), write: l.look.write})
		t.bind(two)
		t.addImm(rBudget, rBudget, int64(t.n-l.k))
		t.chain(l.pc, 0, true)
	case lateStack:
		t.stackStub(l)
	case lateStep:
		t.exit(exitDesc{kind: xStep, pc: l.pc, k: l.k})
	case lateCode:
		l.code()
	case lateIRQ:
		t.exit(exitDesc{kind: xEvent, pc: l.pc, inst: evInterrupt})
	case lateBudget:
		t.addImm(rBudget, rBudget, int64(t.n))
		t.exit(exitDesc{kind: xBudget, pc: l.pc})
	case lateJump:
		t.storeSlot(rT0, slotAux)
		t.exit(exitDesc{kind: xJump, k: t.n})
	case lateTaken:
		if refund := t.n - l.k; refund != 0 {
			t.addImm(rBudget, rBudget, int64(refund))
		}
		t.jump(l.pc)
	}
}
