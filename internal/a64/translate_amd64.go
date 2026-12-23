package a64

import (
	"encoding/binary"
	"fmt"
	"math/bits"

	"github.com/adrianliechti/roomette/internal/host"
)

// A late stub is code that the block's straight path jumps to: it is
// emitted after the path.
type late struct {
	kind   uint8
	at     int    // the offset of the jump on the path that leads here
	k      int    // the block's instructions retired before the stub runs
	pc     uint64 // lateTaken, lateChain: the target; else the instruction
	inst   uint32
	resume int   // lateMiss: where the instruction's code starts
	reg    uint8 // lateLookup: the host register that has the address
	look   lookup
	plain  bool // lateChain: the target is the block without shared lookups
	after  int  // lateMiss: where it ends, if the access may span two pages
	linked bool // lateChain: the jump already goes to the target's block
}

const (
	lateMiss   = iota // an address is not in the table
	lateIRQ           // a pending interrupt at block entry
	lateBudget        // the budget does not cover the block
	lateTaken         // a conditional branch is taken
	lateChain         // the target's block is not known yet
	lateJump          // the target, in rax, is not in the jump cache
	lateStep          // the instruction is the reference's after all
	lateMissAt        // lateMiss of an access whose guest address is in rax: SVE's
	lateLookup        // lateMiss of a lookup that several accesses share
)

// xcc is the host's condition for each of the guest's, given the flags as
// host_amd64.go describes them.
var xcc = [14]uint8{ccE, ccNE, ccAE, ccB, ccS, ccNS, ccO, ccNO, ccA, ccBE, ccGE, ccL, ccG, ccLE}

// How an instruction leaves the host's carry, for saveFlags.
const (
	flagsSub     = iota // as the guest's flags are kept
	flagsAdd            // carry is the guest's C
	flagsLogical        // carry is clear, and so is the guest's C
)

type translator struct {
	x86
	e     *Engine
	base  uintptr // host address of b[0]
	ppn   uint64  // the block's physical page
	page  *page
	start uint64 // guest pc of the block
	pc    uint64 // guest pc of the instruction being translated
	n     int    // instructions translated
	late  []late
	exits []int // the block's entries in e.exits

	fpChecked bool // the block has checked the guest's FPCR: fpDefault

	// The lookups that several accesses share. RSI has the host address
	// that lookup held found for the base register as it was, if held is
	// not negative. saved says which are in their slots too.
	sharer
	held  int
	saved [lookups]bool

	// The block's stubs, from coldAt in b on, go to the stubs' segment
	// (Code.cold) at coldBase, and the path before them to hotBase; base
	// is coldBase less coldAt while the stubs are made.
	hotBase, coldBase uintptr
	coldAt            int
}

// A block's path ends where it has pathEnd bytes or more, which with its
// last instruction and the stubs of its taken branches, which stay next to
// it, is hotRoom at most.
const (
	pathEnd = 16 << 10
	hotRoom = 24 << 10
)

// addr returns the host address of offset off of b.
func (t *translator) addr(off int) uintptr {
	if t.coldAt != 0 && off >= t.coldAt {
		return t.coldBase + uintptr(off-t.coldAt)
	}
	return t.hotBase + uintptr(off)
}

// bindFar is bind of a jump in either part of the block.
func (t *translator) bindFar(at int) {
	binary.LittleEndian.PutUint32(t.b[at:], uint32(int64(t.addr(len(t.b)))-int64(t.addr(at)+4)))
}

func slot(s int) opnd { return xm(xSt, int32(slotOff(s))) }

// gx is where guest register g is, for g below 31: its host register, or
// its place in struct kw_regs. Whatever reads or writes a guest register
// takes it from here, so that either works; what needs the address of one
// (movk) asks pinOf first.
func gx(g uint8) opnd {
	if h := pinOf[g]; h != 0 {
		return xr(h)
	}
	return xm(xRegs, 8*int32(g))
}

// gsp is where the guest's stack pointer is.
var gsp = func() opnd {
	if h := pinOf[31]; h != 0 {
		return xr(h)
	}
	return xm(xRegs, RegSP)
}()

// held returns the host register that guest register g is kept in, if it
// is kept in one. sp says what register 31 is: the stack pointer or zero.
func held(g uint8, sp bool) (uint8, bool) {
	if g == 31 && !sp {
		return 0, false
	}
	return pinOf[g], pinOf[g] != 0
}

// work is where an instruction computes the value of guest register rd: in
// the register's own host register if it has one, else in rax, which store
// then writes to it. An instruction that still reads another guest register
// after it began to write the result must not take the result's own.
func work(rd uint8, sp bool) (uint8, bool) {
	if h, ok := held(rd, sp); ok {
		return h, true
	}
	return rax, false
}

// load reads a guest register, 64 bits of it or the low 32 with the rest
// clear. sp says what register 31 is: the stack pointer or zero.
func (t *translator) load(w bool, dst, g uint8, sp bool) {
	switch {
	case g != 31:
		t.mov(w, dst, gx(g))
	case sp:
		t.mov(w, dst, gsp)
	default:
		t.movAbs(dst, 0)
	}
}

// store writes all 64 bits of a guest register.
func (t *translator) store(g uint8, sp bool, src uint8) {
	switch {
	case g != 31:
		t.movTo(true, gx(g), src)
	case sp:
		t.movTo(true, gsp, src)
	}
}

// operand is guest register g for an instruction that reads it once: its
// place in memory, or scratch holding zero.
func (t *translator) operand(g, scratch uint8) opnd {
	if g == 31 {
		t.movAbs(scratch, 0)
		return xr(scratch)
	}
	return gx(g)
}

func (t *translator) setConst(g uint8, v uint64) {
	switch {
	case g == 31:
	case pinOf[g] != 0:
		t.movAbs(pinOf[g], v)
	case int64(v) == int64(int32(v)):
		t.movImm(true, gx(g), int32(v))
	default:
		t.movAbs(rdx, v)
		t.movTo(true, gx(g), rdx)
	}
}

// saveFlags puts the flags that the last instruction set into slotFlags, in
// the form that the guest's are kept in. It uses rax.
func (t *translator) saveFlags(kind int) {
	switch kind {
	case flagsAdd:
		t.raw(0xf5) // cmc
	case flagsLogical:
		t.raw(0xf9) // stc
	}
	t.raw(0x0f, 0x90, 0xc0, 0x9f) // seto al; lahf
	t.mov16To(slot(slotFlags), rax)
	t.flags = true
}

// needFlags makes the host's flags the guest's. It uses rax.
func (t *translator) needFlags() {
	if !t.flags {
		t.ins(0x66, false, rax, slot(slotFlags), 0x8b) // mov ax, flags
		t.raw(0x04, 0x7f, 0x9e)                        // add al, 0x7f; sahf
		t.flags = true
	}
}

// exit emits the way out to the dispatcher through exit d, and returns the
// exit's number.
func (t *translator) exit(d exitDesc) int {
	d.pc -= t.start &^ 0xfff
	id := t.e.exits.add(d)
	t.exits = append(t.exits, id)
	t.movAbs(rax, uint64(id))
	t.jmpAbs(t.base, t.e.exitCommon)
	return id
}

// pcConst loads the guest address v, which the block has at this place in
// its page, into r: the address of the page as the guest has it now, plus
// how far v is from it. It leaves the flags as they are.
func (t *translator) pcConst(r uint8, v uint64) {
	t.mov(true, r, slot(slotPage))
	for d := int64(v - t.start&^0xfff); d != 0; {
		step := max(min(d, 1<<31-1), -1<<31)
		t.lea(true, r, xm(r, int32(step)))
		d -= step
	}
}

// setPC sets guest register g to the guest address v of this block's code.
// It uses rdx.
func (t *translator) setPC(g uint8, v uint64) {
	if g != 31 {
		t.pcConst(rdx, v)
		t.movTo(true, gx(g), rdx)
	}
}

// arrive is the end of a probe that found its block at the address in to:
// the page of the pc in rax is the one whose code runs next.
func (t *translator) arrive(to opnd) {
	t.mov(true, rdx, xr(rax))
	t.aluImm(xAnd, true, xr(rdx), -1<<12)
	t.movTo(true, slot(slotPage), rdx)
	t.jmpMem(to)
}

// probe continues at the guest pc in rax if the jump cache has its block.
func (t *translator) probe() {
	const jc = tlbSize * 32 // from state.tlb to state.jc
	t.mov(true, rcx, xr(rax))
	t.shift(xShl, true, xr(rcx), 3)
	t.aluImm(xAnd, false, xr(rcx), (jcSize-1)<<5) // jcIndex, times the size of a set
	t.alu(xCmp, true, rax, xmi(xSt, rcx, 0, jc))
	second := t.jcc(ccNE)
	t.arrive(xmi(xSt, rcx, 0, jc+8))
	t.bind(second)
	t.alu(xCmp, true, rax, xmi(xSt, rcx, 0, jc+16))
	t.late = append(t.late, late{kind: lateJump, at: t.jcc(ccNE), k: t.n})
	t.arrive(xmi(xSt, rcx, 0, jc+24))
}

// jump continues at a guest pc that is known now.
func (t *translator) jump(target uint64) { t.jumpTo(target, false) }

// jumpTo is jump, with plain to the block that shares no lookups there,
// which is one of this page.
func (t *translator) jumpTo(target uint64, plain bool) {
	off := target & 0xfff
	if plain {
		off |= 1
	}
	if target>>12 != t.start>>12 {
		// Another page may be mapped differently by the time this
		// runs, so the cache of the current mappings decides.
		t.pcConst(rax, target)
		t.probe()
		return
	}
	if b := t.page.block(off); b != nil && b.entry != 0 && t.e.linking {
		// Straight there, like a jump that link redirects later: it
		// has a way back to the engine too, for when the page's code
		// may have changed.
		at := t.chain()
		binary.LittleEndian.PutUint32(t.b[at:], uint32(int64(b.entry)-int64(t.base)-int64(at)-4))
		t.late = append(t.late, late{kind: lateChain, at: at, pc: target, linked: true, plain: plain})
		return
	}
	t.late = append(t.late, late{kind: lateChain, at: t.chain(), pc: target, plain: plain})
}

// chain is jmp for a jump that link redirects later. In code that several
// engines run, a CPU may be about to take the jump while another redirects
// it: its displacement is aligned, so that one store changes all of it.
func (t *translator) chain() int {
	if t.e.several {
		switch (t.base + uintptr(len(t.b)) + 1) % 4 {
		case 1:
			t.raw(0x0f, 0x1f, 0x00) // nop
		case 2:
			t.raw(0x66, 0x90)
		case 3:
			t.raw(0x90)
		}
	}
	return t.jmp()
}

// taken makes the jump at offset at the taken path of a conditional branch
// to target.
func (t *translator) taken(at int, target uint64) {
	t.late = append(t.late, late{kind: lateTaken, at: at, k: t.n + 1, pc: target})
}

// check turns the guest address in rax into the host's, for an access of
// size bytes. It uses rcx and rdx.
func (t *translator) check(size int, write bool, inst uint32, resume int) {
	t.checkAt(rax, 0, size, write, inst, resume)
}

// checkAt is check for the guest address in host register a plus disp, and
// returns where the host has its first byte. A register other than rax is
// one of the guest's and stays as it is: the access then adds it, and the
// displacement, to what the table has for the page.
func (t *translator) checkAt(a uint8, disp int32, size int, write bool, inst uint32, resume int) opnd {
	if last := disp + int32(size) - 1; last != 0 {
		t.lea(true, rcx, xm(a, last))
	} else {
		t.mov(true, rcx, xr(a))
	}
	t.shift(xShr, true, xr(rcx), 12)
	if disp != 0 {
		t.lea(true, rdx, xm(a, disp))
	} else {
		t.mov(true, rdx, xr(a))
	}
	t.shift(xShr, true, xr(rdx), 7)
	t.aluImm(xAnd, false, xr(rdx), (tlbSize-1)<<5)
	off := int32(0)
	if write {
		off = 16
	}
	t.alu(xCmp, true, rcx, xmi(xSt, rdx, 0, off))
	t.late = append(t.late, late{kind: lateMiss, at: t.jcc(ccNE), k: t.n, pc: t.pc, inst: inst, resume: resume})
	if a == rax {
		t.alu(xAdd, true, rax, xmi(xSt, rdx, 0, off+8))
		return xm(rax, disp)
	}
	t.mov(true, rax, xmi(xSt, rdx, 0, off+8))
	return xmi(rax, a, 0, disp)
}

// leadLookup looks up the bytes of l for the accesses that share it: a is the
// host register with the guest address, without what an instruction adds to
// it.
func (t *translator) leadLookup(i int, a uint8, inst uint32, resume int) {
	l := t.looks[i]
	t.lea(true, rcx, xm(a, int32(l.hi)-1))
	t.shift(xShr, true, xr(rcx), 12)
	t.lea(true, rdx, xm(a, int32(l.lo)))
	t.shift(xShr, true, xr(rdx), 7)
	t.aluImm(xAnd, false, xr(rdx), (tlbSize-1)<<5)
	off := int32(0)
	if l.write {
		off = 16
	}
	t.alu(xCmp, true, rcx, xmi(xSt, rdx, 0, off))
	t.late = append(t.late, late{kind: lateLookup, at: t.jcc(ccNE), k: t.n, pc: t.pc, inst: inst, resume: resume, reg: a, look: l})
	t.mov(true, rsi, xmi(xSt, rdx, 0, off+8))
	t.lea(true, rsi, xmi(rsi, a, 0, 0))
	t.held, t.saved[i], t.rsi = i, false, false
}

// keep puts what RSI has in its slot, if an access after this one uses it
// and it is not there yet.
func (t *translator) keep() {
	if i := t.held; i >= 0 && !t.saved[i] && t.looks[i].live && t.looks[i].last > t.pc {
		t.movTo(true, slot(slotLookup+i), rsi)
		t.saved[i], t.rsi = true, false
	}
}

// hold makes RSI have what lookup i found.
func (t *translator) hold(i int) {
	if t.held != i {
		t.keep()
		t.mov(true, rsi, slot(slotLookup+i))
		t.held, t.rsi = i, false
	}
}

// did follows an instruction that was translated, for the lookups.
func (t *translator) did(inst uint32) {
	if t.rsi {
		if t.held >= 0 && !t.saved[t.held] {
			t.looks[t.held].live = false
		}
		t.held, t.rsi = -1, false
	}
	t.ran(inst)
}

// loadSized reads 1, 2, 4 or 8 bytes with the rest of dst clear.
func (t *translator) loadSized(dst uint8, src opnd, bytes uint8) {
	switch bytes {
	case 1:
		t.movzx8(dst, src)
	case 2:
		t.movzx16(dst, src)
	case 4:
		t.mov(false, dst, src)
	default:
		t.mov(true, dst, src)
	}
}

// storeSized writes the low bytes of rcx or rdx.
func (t *translator) storeSized(dst opnd, src uint8, bytes uint8) {
	switch bytes {
	case 1:
		t.mov8To(dst, src)
	case 2:
		t.mov16To(dst, src)
	case 4:
		t.movTo(false, dst, src)
	default:
		t.movTo(true, dst, src)
	}
}

// mem translates a load or store of DecodeMem.
func (t *translator) mem(inst uint32, m memOp) bool {
	if m.Prefetch {
		return true
	}
	share, leads := t.share(t.pc, t.n, &m)
	if leads {
		if t.held == share {
			t.held = -1 // what it had is of no more use
		}
		t.keep()
	}
	resume := len(t.b)
	first, checked := xm(rax, 0), false // where the host has the first byte
	switch {
	case share >= 0 && !leads:
		t.hold(share)
		first, checked = xm(rsi, int32(t.looks[share].moved+m.Disp)), true
	case m.Kind == MLiteral:
		t.pcConst(rax, t.pc+uint64(m.Lit))
	case m.Regoff && m.Option&3 == 3 && m.Shift <= 3 && pinOf[m.Base] != 0 && m.Rm != 31 && pinOf[m.Rm] != 0:
		// Base and index are both at hand, and the index is all 64 bits.
		t.lea(true, rax, xmi(pinOf[m.Base], pinOf[m.Rm], m.Shift, 0))
	case m.Regoff:
		t.load(true, rax, m.Base, true)
		switch {
		case m.Rm == 31:
			t.movAbs(rcx, 0)
		case m.Option == 2:
			t.mov(false, rcx, gx(m.Rm))
		case m.Option == 6:
			t.movsxd(rcx, gx(m.Rm))
		default:
			t.mov(true, rcx, gx(m.Rm))
		}
		if m.Shift > 3 {
			t.shift(xShl, true, xr(rcx), m.Shift)
			t.lea(true, rax, xmi(rax, rcx, 0, 0))
		} else {
			t.lea(true, rax, xmi(rax, rcx, m.Shift, 0))
		}
	default:
		// The base as it is, in its own register if it has one: unless
		// this loads two registers and the first of them is the base.
		a := uint8(rax)
		if h, ok := held(m.Base, true); ok && !(m.Kind == MPair && !m.Store && !m.Vec && m.Rt == m.Base) {
			a = h
		} else {
			t.load(true, rax, m.Base, true)
		}
		if leads {
			t.leadLookup(share, a, inst, resume)
			first, checked = xm(rsi, int32(m.Disp)), true
			break
		}
		first, checked = t.checkAt(a, int32(m.Disp), int(m.Total), m.Store, inst, resume), true
	}
	switch {
	case checked:
	case leads:
		t.leadLookup(share, rax, inst, resume)
		first = xm(rsi, 0)
	default:
		t.check(int(m.Total), m.Store, inst, resume)
	}
	el := func(off int32) opnd {
		at := first
		at.disp += off
		return at
	}

	// What a load does with the bits above the data: see straddle.
	signed, wide := false, true
	switch {
	case m.Vec:
	case m.Kind == MPair:
		signed = inst>>30 == 1
	case m.Kind == MLiteral:
		signed = inst>>30 == 2
	default:
		signed, wide = inst>>23&1 != 0, inst>>22&1 == 0
	}
	data := [...]uint8{m.Rt, m.Rt2}
	var direct [2]bool
	for i := range int(m.Total / m.Elem) {
		r, at := data[i], el(int32(i)*int32(m.Elem))
		v := xm(xRegs, RegV+16*int32(r))
		scratch := [...]uint8{rcx, rdx}[i]
		switch {
		case m.Vec && m.Elem == 16:
			high := el(int32(i)*16 + 8)
			if m.Store {
				t.mov(true, rcx, v)
				t.movTo(true, at, rcx)
				t.mov(true, rcx, xm(xRegs, RegV+16*int32(r)+8))
				t.movTo(true, high, rcx)
			} else {
				t.mov(true, rcx, at)
				t.movTo(true, v, rcx)
				t.mov(true, rcx, high)
				t.movTo(true, xm(xRegs, RegV+16*int32(r)+8), rcx)
			}
		case m.Vec && m.Store:
			t.mov(true, rcx, v)
			t.storeSized(at, rcx, m.Elem)
		case m.Vec:
			t.loadSized(rcx, at, m.Elem)
			t.movTo(true, v, rcx)
			t.movImm(true, xm(xRegs, RegV+16*int32(r)+8), 0)
		case m.Store:
			if h, ok := held(r, false); ok {
				t.storeSized(at, h, m.Elem)
				break
			}
			t.load(true, rcx, r, false)
			t.storeSized(at, rcx, m.Elem)
		default:
			// A register that the host has takes what is read as
			// it comes: nothing after the check can fail, and the
			// address is not in a guest register any more.
			if h, ok := held(r, false); ok {
				scratch, direct[i] = h, true
			}
			switch {
			case !signed:
				t.loadSized(scratch, at, m.Elem)
			case m.Elem == 1:
				t.movsx8(wide, scratch, at)
			case m.Elem == 2:
				t.movsx16(wide, scratch, at)
			default:
				t.movsxd(scratch, at)
			}
		}
	}
	if !m.Store && !m.Vec {
		if !direct[0] {
			t.store(m.Rt, false, rcx)
		}
		if m.Kind == MPair && !direct[1] {
			t.store(m.Rt2, false, rdx)
		}
	}
	if m.Wback {
		base := gsp
		if m.Base != 31 {
			base = gx(m.Base)
		}
		t.aluImm(xAdd, true, base, int32(m.Wdisp))
	}
	return true
}

// locked emits an instruction with the lock prefix, in its form for bytes
// of memory: one whose opcode ends with op for one byte and with op+1 for
// the other sizes.
func (t *translator) locked(bytes uint8, reg uint8, m opnd, op ...byte) {
	t.raw(0xf0)
	t.sized(bytes, reg, m, op...)
}

// sized is locked without the prefix.
func (t *translator) sized(bytes uint8, reg uint8, m opnd, op ...byte) {
	t.flags = false
	var pre byte
	if bytes == 2 {
		pre = 0x66
	}
	if bytes != 1 {
		op[len(op)-1] |= 1
	}
	t.ins(pre, bytes == 8, reg, m, op...)
}

// low clears what a register has above its low bytes.
func (t *translator) low(r uint8, bytes uint8) {
	if bytes < 8 {
		t.loadSized(r, xr(r), bytes)
	}
}

// atomic translates the exclusive and ordered loads and stores, compare and
// swap, and the atomic memory operations.
//
// A guest with one CPU has nothing else that writes its memory while
// translated code runs: the exclusive monitor is a slot that holds the
// address and size of the last load exclusive, and every access is a plain
// one. With several CPUs (Engine.Share) the accesses are the host's atomic
// ones. A store exclusive is then a compare and exchange with what the load
// exclusive read, which the monitor has too: it succeeds if the memory
// holds that again, whatever was there in between, as on every host that
// has no exclusives of its own. A store that orders (STLR) is an exchange,
// so that a load after it sees what the other CPUs stored before.
func (t *translator) atomic(inst uint32) bool {
	m, ok := access(inst)
	if !ok {
		return false
	}
	size := inst >> 30
	bytes := uint8(1) << size
	rs, rn, rt := uint8(inst>>16&31), uint8(inst>>5&31), uint8(inst&31)
	resume := len(t.b)
	if m.structs {
		return t.structs(inst, m, resume)
	}
	shared := t.e.shared
	// address loads the guest address into rax. One that is not naturally
	// aligned is the reference's to report.
	address := func() {
		t.load(true, rax, rn, true)
		if size != 0 {
			t.flags = false
			t.raw(0xa8, bytes-1) // test al, bytes-1
			t.late = append(t.late, late{kind: lateStep, at: t.jcc(ccNE), k: t.n, pc: t.pc})
		}
	}
	here := xm(rax, 0)
	there := xm(rsi, 0) // with shared: rax is the instructions' own

	switch {
	case inst&0x3f200c00 == 0x38200000: // an atomic operation
		op, swap := inst>>12&7, inst>>15&1 != 0
		if swap && op != 0 || !swap && op > 3 {
			return false // minimum and maximum
		}
		address()
		t.check(int(bytes), true, inst, resume)
		if shared {
			t.mov(true, rsi, xr(rax))
			t.load(true, rcx, rs, false)
			if op == 1 {
				t.not(true, xr(rcx))
			}
			logic := [...]uint8{1: xAnd, 2: xXor, 3: xOr}
			switch {
			case swap:
				t.sized(bytes, rcx, there, 0x86) // xchg, which locks
			case op == 0:
				t.locked(bytes, rcx, there, 0x0f, 0xc0) // xadd
			case rt == 31:
				// Nothing reads what was there.
				t.locked(bytes, rcx, there, logic[op]<<3)
				return true
			default:
				t.loadSized(rax, there, bytes)
				again := len(t.b)
				t.mov(true, rdx, xr(rax))
				t.alu(logic[op], true, rdx, xr(rcx))
				t.locked(bytes, rdx, there, 0x0f, 0xb0) // cmpxchg
				at := t.jcc(ccNE)
				binary.LittleEndian.PutUint32(t.b[at:], uint32(again-(at+4)))
				t.mov(true, rcx, xr(rax))
			}
			t.low(rcx, bytes)
			t.store(rt, false, rcx)
			return true
		}
		t.loadSized(rdx, here, bytes)
		t.load(true, rcx, rs, false)
		switch {
		case swap:
		case op == 0:
			t.alu(xAdd, true, rcx, xr(rdx))
		case op == 1:
			t.not(true, xr(rcx))
			t.alu(xAnd, true, rcx, xr(rdx))
		case op == 2:
			t.alu(xXor, true, rcx, xr(rdx))
		default:
			t.alu(xOr, true, rcx, xr(rdx))
		}
		t.storeSized(here, rcx, bytes)
		t.store(rt, false, rdx)
		return true
	case inst>>23&1 != 0 && inst>>21&1 != 0: // compare and swap
		if inst>>10&31 != 31 {
			return false
		}
		address()
		t.check(int(bytes), true, inst, resume)
		if shared {
			t.mov(true, rsi, xr(rax))
			t.load(true, rax, rs, false)
			t.load(true, rcx, rt, false)
			t.locked(bytes, rcx, there, 0x0f, 0xb0) // cmpxchg
			t.low(rax, bytes)
			t.store(rs, false, rax)
			return true
		}
		t.loadSized(rdx, here, bytes)
		t.load(true, rcx, rs, false)
		if bytes < 8 {
			t.loadSized(rcx, xr(rcx), bytes)
		}
		t.alu(xCmp, true, rdx, xr(rcx))
		differs := t.jcc(ccNE)
		t.load(true, rcx, rt, false)
		t.storeSized(here, rcx, bytes)
		t.bind(differs)
		t.store(rs, false, rdx)
		return true
	}

	ordered, isLoad := inst>>23&1 != 0, inst>>22&1 != 0
	if inst>>10&31 != 31 || ordered && inst>>15&1 == 0 || (ordered || isLoad) && rs != 31 {
		return false
	}
	// key makes rsi what the monitor holds for this access of the address
	// in rax: ExclKey.
	key := func() {
		t.mov(true, rsi, xr(rax))
		if size != 0 {
			t.movAbs(rdx, ExclKey(0, bytes))
			t.alu(xOr, true, rsi, xr(rdx))
		}
	}
	switch {
	case isLoad: // ldxr, ldaxr, ldar
		address()
		if !ordered {
			key()
		}
		t.check(int(bytes), false, inst, resume)
		t.loadSized(rcx, here, bytes)
		if !ordered {
			t.movTo(true, slot(slotExcl), rsi)
			t.movTo(true, slot(slotExclWas), rcx)
		}
		t.store(rt, false, rcx)
	case ordered: // stlr
		address()
		t.check(int(bytes), true, inst, resume)
		t.load(true, rcx, rt, false)
		if shared {
			t.sized(bytes, rcx, here, 0x86) // xchg
		} else {
			t.storeSized(here, rcx, bytes)
		}
	default: // stxr, stlxr
		if rs != 31 && (rs == rt || rs == rn) {
			return false
		}
		// As the reference: the monitor decides before the address is
		// looked at, so a store that fails needs no writable page. A key
		// that differs is the reference's to judge: the monitor was
		// cleared, or the address is tagged, and the reference's key is
		// that of the address without its tag.
		address()
		key()
		t.alu(xCmp, true, rsi, slot(slotExcl))
		t.late = append(t.late, late{kind: lateStep, at: t.jcc(ccNE), k: t.n, pc: t.pc})
		t.check(int(bytes), true, inst, resume)
		t.load(true, rcx, rt, false)
		changed := -1
		if shared {
			t.mov(true, rsi, xr(rax))
			t.mov(true, rax, slot(slotExclWas))
			t.locked(bytes, rcx, there, 0x0f, 0xb0) // cmpxchg
			changed = t.jcc(ccNE)
		} else {
			t.storeSized(here, rcx, bytes)
		}
		t.movAbs(rsi, 0)
		if changed >= 0 {
			done := t.jmp()
			t.bind(changed)
			t.movAbs(rsi, 1)
			t.bind(done)
		}
		t.movImm(true, slot(slotExcl), -1)
		t.store(rs, false, rsi)
	}
	return true
}

// bitmask is the value of a logical immediate that validBitmask accepts.
func bitmask(sf bool, n, imms, immr uint32) uint64 {
	length := uint(31 - bits.LeadingZeros32(n<<6|^imms&0x3f))
	esize := uint(1) << length
	s, r := uint(imms)&(esize-1), uint(immr)&(esize-1)
	elem := uint64(1)<<(s+1) - 1
	if r != 0 {
		elem = elem>>r | elem<<(esize-r)
	}
	if esize < 64 {
		elem &= 1<<esize - 1
	}
	var v uint64
	for i := uint(0); i < 64; i += esize {
		v |= elem << i
	}
	if !sf {
		v &= 0xffffffff
	}
	return v
}

// logic applies and, or or xor with a constant to register r. It uses rcx.
func (t *translator) logic(op uint8, sf bool, r uint8, v uint64) {
	if !sf || int64(v) == int64(int32(v)) {
		t.aluImm(op, sf, xr(r), int32(v))
	} else {
		t.movAbs(rcx, v)
		t.alu(op, true, r, xr(rcx))
	}
}

// dpImm translates data processing with an immediate.
func (t *translator) dpImm(inst uint32) bool {
	sf := inst>>31 != 0
	rd, rn := uint8(inst&31), uint8(inst>>5&31)
	switch inst >> 23 & 7 {
	case 0, 1: // adr, adrp
		imm := Sext(inst>>5&0x7ffff, 19)<<2 | int64(inst>>29&3)
		v := t.pc + uint64(imm)
		if sf {
			v = t.pc&^0xfff + uint64(imm<<12)
		}
		t.setPC(rd, v)
	case 2: // add, sub
		imm := int32(inst>>10&0xfff) << (12 * (inst >> 22 & 1))
		sub, s := inst>>30&1 != 0, inst>>29&1 != 0
		switch {
		case !s:
			if sub {
				imm = -imm
			}
			// Straight from and to the registers that the host has.
			src, held1 := held(rn, true)
			dst, held2 := held(rd, true)
			if !held1 {
				t.load(sf, rax, rn, true)
				src = rax
			}
			if !held2 {
				dst = rax
			}
			switch {
			case imm != 0:
				t.lea(sf, dst, xm(src, imm))
			case dst != src || !sf:
				t.mov(sf, dst, xr(src))
			}
			if !held2 {
				t.store(rd, true, rax)
			}
		case sub && rd == 31: // cmp
			if rn == 31 {
				t.aluImm(xCmp, sf, gsp, imm)
			} else {
				t.aluImm(xCmp, sf, gx(rn), imm)
			}
			t.saveFlags(flagsSub)
		default:
			op, kind := uint8(xAdd), flagsAdd
			if sub {
				op, kind = xSub, flagsSub
			}
			dst, direct := held(rd, false)
			if !direct {
				dst = rax
			}
			if src, ok := held(rn, true); !ok || src != dst {
				t.load(sf, dst, rn, true)
			}
			t.aluImm(op, sf, xr(dst), imm)
			if !direct {
				t.store(rd, false, rax)
			}
			t.saveFlags(kind)
		}
	case 4: // logical
		n, immr, imms, opc := inst>>22&1, inst>>16&0x3f, inst>>10&0x3f, inst>>29&3
		if !validBitmask(inst>>31, n, imms) {
			return false
		}
		v := bitmask(sf, n, imms, immr)
		// ands writes register 31 as zero, the others as the stack pointer.
		w, direct := work(rd, opc != 3)
		if opc == 1 && rn == 31 {
			t.movAbs(w, v)
		} else {
			if h, ok := held(rn, false); !ok || h != w || !sf {
				t.load(sf, w, rn, false)
			}
			t.logic([...]uint8{xAnd, xOr, xXor, xAnd}[opc], sf, w, v)
		}
		if !direct {
			t.store(rd, opc != 3, rax)
		}
		if opc == 3 {
			t.saveFlags(flagsLogical)
		}
	case 5: // move wide
		opc, hw, imm := inst>>29&3, inst>>21&3, uint64(inst>>5&0xffff)
		if opc == 1 || !sf && hw >= 2 {
			return false
		}
		if opc == 3 { // movk: the 16 bits where they are
			switch h := pinOf[rd]; {
			case rd == 31:
			case h != 0:
				// In a register only the low 16 bits can be
				// written alone: the others come there and go back.
				t.shift(xRor, true, xr(h), uint8(16*hw))
				t.mov16Imm(xr(h), uint16(imm))
				t.shift(xRol, true, xr(h), uint8(16*hw))
				if !sf {
					t.mov(false, h, xr(h))
				}
			default:
				t.mov16Imm(xm(xRegs, 8*int32(rd)+2*int32(hw)), uint16(imm))
				if !sf {
					t.movImm(false, xm(xRegs, 8*int32(rd)+4), 0)
				}
			}
			break
		}
		v := imm << (16 * hw)
		if opc == 0 {
			v = ^v
		}
		if !sf {
			v &= 0xffffffff
		}
		t.setConst(rd, v)
	case 6: // bitfield
		opc, immr, imms := inst>>29&3, uint8(inst>>16&0x3f), uint8(inst>>10&0x3f)
		if opc == 3 || inst>>31 != inst>>22&1 || !sf && (immr >= 32 || imms >= 32) {
			return false
		}
		size := uint8(32)
		if sf {
			size = 64
		}
		// Shifting left first leaves nothing above the field; the right
		// shift then places it and, for sbfm, extends its sign.
		up, right := size-1-imms, uint8(xShr)
		if opc == 0 {
			right = xSar
		}
		width, pos := imms-immr+1, uint8(0)
		// bfm goes on reading the destination: it computes in rax.
		w, direct := uint8(rax), false
		if opc != 1 {
			w, direct = work(rd, false)
		}
		if h, ok := held(rn, false); !ok || h != w || !sf {
			t.load(sf, w, rn, false)
		}
		t.shift(xShl, sf, xr(w), up)
		if imms >= immr {
			t.shift(right, sf, xr(w), up+immr)
		} else {
			width, pos = imms+1, size-immr
			t.shift(right, sf, xr(w), up-pos)
		}
		if opc != 1 {
			if !direct {
				t.store(rd, false, rax)
			}
			break
		}
		// bfm: the field replaces those bits of the destination.
		keep := ^uint64(0)
		if width < 64 {
			keep = ^((1<<width - 1) << pos)
		} else {
			keep = 0
		}
		if !sf {
			keep &= 0xffffffff
		}
		t.mov(true, rsi, xr(rax))
		t.load(sf, rax, rd, false)
		t.logic(xAnd, sf, rax, keep)
		t.alu(xOr, sf, rax, xr(rsi))
		t.store(rd, false, rax)
	case 7: // extract
		if inst>>29&3 != 0 || inst>>21&1 != 0 || inst>>31 != inst>>22&1 || !sf && inst>>15&1 != 0 {
			return false
		}
		t.load(sf, rax, uint8(inst>>16&31), false)
		if lsb := uint8(inst >> 10 & 0x3f); lsb != 0 {
			t.load(sf, rcx, rn, false)
			t.shrd(sf, xr(rax), rcx, lsb)
		}
		t.store(rd, false, rax)
	default:
		return false
	}
	return true
}

// addSub adds the operand in rcx to guest register rn or subtracts it, as
// inst says. spN and spD say what register 31 is as rn and as rd.
func (t *translator) addSub(inst uint32, spN, spD bool) {
	sf, sub, s := inst>>31 != 0, inst>>30&1 != 0, inst>>29&1 != 0
	rd, rn := uint8(inst&31), uint8(inst>>5&31)
	// The operand is in rcx already, so the result may go where it lives.
	w, direct := work(rd, spD && !s)
	if h, ok := held(rn, spN); !ok || h != w {
		t.load(sf, w, rn, spN)
	}
	switch {
	case !s && !sub:
		t.lea(sf, w, xmi(w, rcx, 0, 0))
	case !s:
		t.alu(xSub, sf, w, xr(rcx))
	case sub:
		t.alu(xSub, sf, w, xr(rcx))
	default:
		t.alu(xAdd, sf, w, xr(rcx))
	}
	if !direct {
		t.store(rd, spD && !s, rax)
	}
	switch {
	case !s:
	case sub:
		t.saveFlags(flagsSub)
	default:
		t.saveFlags(flagsAdd)
	}
}

// logicDirect translates and, orr, eor and ands of two registers as they
// are, without a shift, where a register that the host has makes that
// shorter: the result is computed where it goes. It reports false to leave
// the instruction to the general way.
func (t *translator) logicDirect(inst uint32) bool {
	sf, opc := inst>>31 != 0, inst>>29&3
	rd, rn, rm := uint8(inst&31), uint8(inst>>5&31), uint8(inst>>16&31)
	dst, direct := held(rd, false)
	if !direct {
		if opc == 1 && rn == 31 {
			return false // mov to memory: the general way is as short
		}
		dst = rax
	}
	op := [...]uint8{xAnd, xOr, xXor, xAnd}[opc]
	switch {
	case opc == 1 && rn == 31: // mov
		t.load(sf, dst, rm, false)
	case direct && rm != 31 && pinOf[rm] == dst && rn != rm:
		// The result replaces the second operand: the other way round.
		t.alu(op, sf, dst, t.operand(rn, rcx))
	default:
		second := t.operand(rm, rcx)
		if h, ok := held(rn, false); !ok || h != dst {
			t.load(sf, dst, rn, false)
		}
		t.alu(op, sf, dst, second)
	}
	if !direct {
		t.store(rd, false, rax)
	}
	if opc == 3 {
		t.saveFlags(flagsLogical)
	}
	return true
}

// addSubDirect is the same for add, sub, adds, subs and cmp of two
// registers.
func (t *translator) addSubDirect(inst uint32) bool {
	sf, sub, s := inst>>31 != 0, inst>>30&1 != 0, inst>>29&1 != 0
	rd, rn, rm := uint8(inst&31), uint8(inst>>5&31), uint8(inst>>16&31)
	dst, direct := held(rd, false)
	if !direct {
		dst = rax
	}
	if direct && rm != 31 && pinOf[rm] == dst && rn != rm {
		if sub {
			return false // the result would replace what is subtracted
		}
		rn, rm = rm, rn
	}
	second := t.operand(rm, rcx)
	if sub && s && rd == 31 { // cmp
		first, ok := held(rn, false)
		if !ok {
			t.load(sf, rax, rn, false)
			first = rax
		}
		t.alu(xCmp, sf, first, second)
		t.saveFlags(flagsSub)
		return true
	}
	if h, ok := held(rn, false); !ok || h != dst {
		t.load(sf, dst, rn, false)
	}
	switch {
	case sub:
		t.alu(xSub, sf, dst, second)
	case !s && !second.mem:
		t.lea(sf, dst, xmi(dst, second.reg, 0, 0)) // and the flags stay
	default:
		t.alu(xAdd, sf, dst, second)
	}
	if !direct {
		t.store(rd, false, rax)
	}
	switch {
	case !s:
	case sub:
		t.saveFlags(flagsSub)
	default:
		t.saveFlags(flagsAdd)
	}
	return true
}

// dpReg translates data processing on registers.
func (t *translator) dpReg(inst uint32) bool {
	sf := inst>>31 != 0
	rd, rn, rm := uint8(inst&31), uint8(inst>>5&31), uint8(inst>>16&31)
	if inst>>28&1 == 0 {
		amount, kind := uint8(inst>>10&0x3f), [...]uint8{xShl, xShr, xSar, xRor}[inst>>22&3]
		switch {
		case inst>>24&1 == 0: // logical, shifted register
			if !sf && inst>>15&1 != 0 {
				return false
			}
			opc, invert := inst>>29&3, inst>>21&1 != 0
			if amount == 0 && !invert && t.logicDirect(inst) {
				return true
			}
			first := uint8(rcx)
			if opc == 1 && rn == 31 {
				first = rax // mov, mvn
			}
			t.load(sf, first, rm, false)
			t.shift(kind, sf, xr(first), amount)
			if invert {
				t.not(sf, xr(first))
			}
			if first == rcx {
				t.load(sf, rax, rn, false)
				t.alu([...]uint8{xAnd, xOr, xXor, xAnd}[opc], sf, rax, xr(rcx))
			}
			t.store(rd, false, rax)
			if opc == 3 {
				t.saveFlags(flagsLogical)
			}
		case inst>>21&1 == 0: // add, sub, shifted register
			if inst>>22&3 == 3 || !sf && inst>>15&1 != 0 {
				return false
			}
			if amount == 0 && t.addSubDirect(inst) {
				return true
			}
			t.load(sf, rcx, rm, false)
			t.shift(kind, sf, xr(rcx), amount)
			t.addSub(inst, false, false)
		default: // add, sub, extended register
			if inst>>22&3 != 0 || inst>>10&7 > 4 {
				return false
			}
			switch option := inst >> 13 & 7; {
			case rm == 31:
				t.movAbs(rcx, 0)
			case option == 0:
				t.movzx8(rcx, gx(rm))
			case option == 1:
				t.movzx16(rcx, gx(rm))
			case option == 2:
				t.mov(false, rcx, gx(rm))
			case option == 4:
				t.movsx8(true, rcx, gx(rm))
			case option == 5:
				t.movsx16(true, rcx, gx(rm))
			case option == 6:
				t.movsxd(rcx, gx(rm))
			default:
				t.mov(true, rcx, gx(rm))
			}
			t.shift(xShl, true, xr(rcx), uint8(inst>>10&7))
			t.addSub(inst, true, inst>>29&1 == 0)
		}
		return true
	}

	switch op2 := inst >> 21 & 0xf; {
	case op2 == 0: // adc, sbc: the host's borrow is the guest's, its carry the inverse
		if inst>>10&0x3f != 0 {
			return false
		}
		sub := inst>>30&1 != 0
		t.needFlags()
		if !sub {
			t.raw(0xf5) // cmc
		}
		t.load(sf, rax, rn, false)
		src := t.operand(rm, rcx)
		if sub {
			t.alu(xSbb, sf, rax, src)
		} else {
			t.alu(xAdc, sf, rax, src)
		}
		t.store(rd, false, rax)
		switch {
		case inst>>29&1 == 0:
		case sub:
			t.saveFlags(flagsSub)
		default:
			t.saveFlags(flagsAdd)
		}
	case op2 == 2: // conditional compare
		if inst>>29&1 == 0 || inst>>10&1 != 0 || inst>>4&1 != 0 {
			return false
		}
		cond, nzcv, sub := uint8(inst>>12&0xf), uint64(inst&0xf), inst>>30&1 != 0
		op := uint8(xAdd)
		if sub {
			op = xCmp
		}
		skip := -1
		if cond < 14 {
			t.needFlags()
			skip = t.jcc(xcc[cond] ^ 1)
		}
		t.load(sf, rax, rn, false)
		if inst>>11&1 != 0 {
			t.aluImm(op, sf, xr(rax), int32(rm))
		} else {
			t.alu(op, sf, rax, t.operand(rm, rcx))
		}
		if !sub {
			t.raw(0xf5) // cmc
		}
		if skip >= 0 {
			// Otherwise the flags are the instruction's own.
			done := t.jmp()
			t.bind(skip)
			t.movAbs(rax, 0x0200|nzcv>>3&1<<15|nzcv>>2&1<<14|^nzcv>>1&1<<8|nzcv&1)
			t.raw(0x04, 0x7f, 0x9e) // add al, 0x7f; sahf
			t.bind(done)
		}
		t.saveFlags(flagsSub)
	case op2 == 4: // conditional select
		if inst>>29&1 != 0 || inst>>11&1 != 0 {
			return false
		}
		cond := uint8(inst >> 12 & 0xf)
		if cond < 14 {
			t.needFlags()
		}
		t.load(sf, rax, rm, false)
		if inst>>30&1 != 0 {
			t.not(sf, xr(rax))
		}
		if inst>>10&1 != 0 { // csinc: +1; csneg: the inverse, +1
			t.lea(sf, rax, xm(rax, 1))
		}
		if cond >= 14 {
			t.load(sf, rax, rn, false)
		} else {
			t.cmov(xcc[cond], sf, rax, t.operand(rn, rcx))
		}
		t.store(rd, false, rax)
	case op2 == 6 && inst>>30&1 == 0: // two sources
		if inst>>29&1 != 0 {
			return false
		}
		switch op := inst >> 10 & 0x3f; {
		case op == 2, op == 3: // udiv, sdiv: by zero is zero, and nothing traps
			t.load(sf, rcx, rm, false)
			t.load(sf, rax, rn, false)
			t.test(sf, xr(rcx), rcx)
			zero := t.jcc(ccE)
			negated := -1
			if op == 3 {
				t.aluImm(xCmp, sf, xr(rcx), -1)
				divide := t.jcc(ccNE)
				t.unary(3, sf, xr(rax)) // by -1: the negative, which the host would trap on
				negated = t.jmp()
				t.bind(divide)
				if sf {
					t.raw(0x48)
				}
				t.raw(0x99) // cqo or cdq
				t.unary(7, sf, xr(rcx))
			} else {
				t.movAbs(rdx, 0)
				t.unary(6, sf, xr(rcx))
			}
			done := t.jmp()
			t.bind(zero)
			t.movAbs(rax, 0)
			t.bind(done)
			if negated >= 0 {
				t.bind(negated)
			}
		case op >= 8 && op <= 11: // shifts and rotate by a register: the host takes the count modulo the size too
			t.load(sf, rcx, rm, false)
			w, direct := work(rd, false)
			if h, ok := held(rn, false); !ok || h != w || !sf {
				t.load(sf, w, rn, false)
			}
			t.shiftCL([...]uint8{xShl, xShr, xSar, xRor}[op-8], sf, xr(w))
			if direct {
				return true
			}
		case op >= 16 && op <= 19 && hostCLMUL: // crc32
			if (op == 19) != sf {
				return false
			}
			t.crc32(uint8(8)<<(op&3), rn, rm)
		case op >= 20 && op <= 23: // crc32c, the host's own
			if (op == 23) != sf {
				return false
			}
			t.load(false, rax, rn, false)
			t.load(true, rcx, rm, false)
			switch op & 3 {
			case 0:
				t.ins(0xf2, false, rax, xr(rcx), 0x0f, 0x38, 0xf0)
			case 1:
				t.raw(0x66)
				t.ins(0xf2, false, rax, xr(rcx), 0x0f, 0x38, 0xf1)
			default:
				t.ins(0xf2, op&3 == 3, rax, xr(rcx), 0x0f, 0x38, 0xf1)
			}
		default:
			return false
		}
		t.store(rd, false, rax)
	case op2 == 6: // one source
		if inst>>29&1 != 0 || rm != 0 {
			return false
		}
		t.load(sf, rax, rn, false)
		switch op := inst >> 10 & 0x3f; {
		case op == 2 && !sf, op == 3 && sf: // rev
			t.bswap(sf, rax)
		case op == 2: // rev32
			t.bswap(true, rax)
			t.shift(xRor, true, xr(rax), 32)
		case op == 1 && !sf: // rev16
			t.bswap(false, rax)
			t.shift(xRor, false, xr(rax), 16)
		case op == 1: // rev16 of 64 bits: neighbours swap
			t.movAbs(rsi, 0x00ff00ff00ff00ff)
			t.mov(true, rcx, xr(rax))
			t.shift(xShr, true, xr(rcx), 8)
			t.alu(xAnd, true, rcx, xr(rsi))
			t.alu(xAnd, true, rax, xr(rsi))
			t.shift(xShl, true, xr(rax), 8)
			t.alu(xOr, true, rax, xr(rcx))
		case op == 0: // rbit: neighbours swap, then pairs, then nibbles, then bytes
			for i, mask := range [...]uint64{0x5555555555555555, 0x3333333333333333, 0x0f0f0f0f0f0f0f0f} {
				if !sf {
					mask &= 0xffffffff
				}
				width := uint8(1) << i
				t.movAbs(rsi, mask)
				t.mov(true, rcx, xr(rax))
				t.shift(xShr, sf, xr(rcx), width)
				t.alu(xAnd, sf, rcx, xr(rsi))
				t.alu(xAnd, sf, rax, xr(rsi))
				t.shift(xShl, sf, xr(rax), width)
				t.alu(xOr, sf, rax, xr(rcx))
			}
			t.bswap(sf, rax)
		case op == 4: // clz: the highest set bit, or one past the size
			size := int32(32)
			if sf {
				size = 64
			}
			t.movAbs(rcx, uint64(2*size-1))
			t.bsr(sf, rdx, xr(rax))
			t.cmov(ccNE, false, rcx, xr(rdx))
			t.aluImm(xXor, false, xr(rcx), size-1)
			t.mov(true, rax, xr(rcx))
		default:
			return false
		}
		t.store(rd, false, rax)
	case op2 >= 8: // three sources
		op31, minus, ra := inst>>21&7, inst>>15&1 != 0, uint8(inst>>10&31)
		if inst>>29&3 != 0 {
			return false
		}
		switch {
		case op31 == 0: // madd, msub
			t.load(sf, rax, rn, false)
			t.imul(sf, rax, t.operand(rm, rcx))
		case sf && (op31 == 1 || op31 == 5): // of two 32-bit values
			for i, g := range [...]uint8{rn, rm} {
				switch dst := [...]uint8{rax, rcx}[i]; {
				case g == 31:
					t.movAbs(dst, 0)
				case op31 == 1:
					t.movsxd(dst, gx(g))
				default:
					t.mov(false, dst, gx(g))
				}
			}
			t.imul(true, rax, xr(rcx))
		case sf && !minus && (op31 == 2 || op31 == 6): // smulh, umulh
			t.load(true, rax, rn, false)
			t.load(true, rcx, rm, false)
			if op31 == 2 {
				t.unary(5, true, xr(rcx))
			} else {
				t.unary(4, true, xr(rcx))
			}
			t.store(rd, false, rdx)
			return true
		default:
			return false
		}
		switch {
		case ra == 31 && minus:
			t.unary(3, sf, xr(rax))
		case ra != 31:
			t.load(sf, rcx, ra, false)
			if minus {
				t.alu(xSub, sf, rcx, xr(rax))
			} else {
				t.alu(xAdd, sf, rcx, xr(rax))
			}
			t.mov(true, rax, xr(rcx))
		}
		t.store(rd, false, rax)
	default:
		return false
	}
	return true
}

// branch translates the branches and the system instructions that user code
// runs often. end says that the block ends with the instruction.
func (t *translator) branch(inst uint32) (ok, end bool) {
	rt := uint8(inst & 31)
	switch {
	case inst&0x7c000000 == 0x14000000: // b, bl
		if inst>>31 != 0 {
			t.setPC(30, t.pc+4)
		}
		t.n++
		t.jump(t.pc + uint64(Sext(inst&0x3ffffff, 26)<<2))
		return true, true
	case inst&0x7e000000 == 0x34000000: // cbz, cbnz
		if h, ok := held(rt, false); ok {
			t.test(inst>>31 != 0, xr(h), h)
		} else {
			t.load(inst>>31 != 0, rax, rt, false)
			t.test(inst>>31 != 0, xr(rax), rax)
		}
		t.taken(t.jcc(ccE|uint8(inst>>24&1)), t.pc+uint64(Sext(inst>>5&0x7ffff, 19)<<2))
	case inst&0x7e000000 == 0x36000000: // tbz, tbnz
		if h, ok := held(rt, false); ok {
			t.bt(true, xr(h), uint8(inst>>31<<5|inst>>19&31))
		} else {
			t.load(true, rax, rt, false)
			t.bt(true, xr(rax), uint8(inst>>31<<5|inst>>19&31))
		}
		t.taken(t.jcc(ccAE^uint8(inst>>24&1)), t.pc+uint64(Sext(inst>>5&0x3fff, 14)<<2))
	case inst&0xff000010 == 0x54000000: // b.cond
		target := t.pc + uint64(Sext(inst>>5&0x7ffff, 19)<<2)
		cond := uint8(inst & 0xf)
		if cond >= 14 {
			t.n++
			t.jump(target)
			return true, true
		}
		t.needFlags()
		t.taken(t.jcc(xcc[cond]), target)
	case inst&0xff9ffc1f == 0xd61f0000 && inst>>21&3 != 3: // br, blr, ret
		t.load(true, rax, uint8(inst>>5&31), false)
		if inst>>21&3 == 1 {
			t.setPC(30, t.pc+4)
		}
		t.n++
		t.probe()
		return true, true
	case inst&0xffe0001f == 0xd4000001: // svc: the kernel's, with pc past it
		t.n++
		t.exit(exitDesc{kind: xEvent, pc: t.pc + 4, k: t.n, inst: EvSyscall})
		return true, true
	case inst&0xffffffe0 == 0xd50b7520: // ic ivau: the engine's to hear of, whatever the address
		t.load(true, rax, rt, false)
		t.movTo(true, slot(slotAux), rax)
		t.n++
		t.exit(exitDesc{kind: xICache, pc: t.pc + 4, k: t.n})
		return true, true
	case dcClean(inst) && rt != 31:
		// dc cvac, cvau, civac: there is nothing to clean, but the
		// address has to be one that the guest may read.
		resume := len(t.b)
		t.load(true, rax, rt, false)
		t.check(1, false, inst, resume)
	case inst&0xfffff01f == 0xd503201f: // the hints: nothing
	case inst&0xfffff0ff == 0xd503309f, inst&0xfffff0ff == 0xd50330bf, inst&0xfffff0ff == 0xd50330df:
		// dsb, dmb, isb: nothing on one CPU. Among several, the stores
		// before the barrier are in memory before a load after it
		// reads: all that this host does not keep in order anyway.
		if t.e.shared && inst&0xfffff0ff != 0xd50330df && inst>>8&3 != 1 && inst>>8&3 != 2 {
			t.flags = false
			t.raw(0xf0, 0x83, 0x0c, 0x24, 0x00) // lock or dword [rsp], 0
		}
	case inst&0xfffff0ff == 0xd503305f: // clrex
		t.movImm(true, slot(slotExcl), -1)
	case inst&0xffffffe0 == 0xd53bd040: // mrs xt, tpidr_el0
		t.mov(true, rax, xm(xRegs, RegTPIDR))
		t.store(rt, false, rax)
	case inst&0xffffffe0 == 0xd51bd040: // msr tpidr_el0, xt
		t.load(true, rax, rt, false)
		t.movTo(true, xm(xRegs, RegTPIDR), rax)
	case inst&0xffffffe0 == 0xd53b4400, inst&0xffffffe0 == 0xd53b4420: // mrs of fpcr, fpsr
		if inst>>5&1 != 0 {
			t.syncFPSR()
		}
		t.mov(false, rax, xm(xRegs, RegFPCR+int32(inst>>5&1)*4))
		t.store(rt, false, rax)
	case inst&0xffffffe0 == 0xd51b4400, inst&0xffffffe0 == 0xd51b4420: // msr: the bits they have
		if inst>>5&1 != 0 {
			t.syncFPSR() // and with it the host's flags are clear
		}
		t.load(false, rax, rt, false)
		mask := int32(fpcrMask)
		if inst>>5&1 != 0 {
			mask = 0x0800009f
		}
		t.aluImm(xAnd, false, xr(rax), mask)
		t.movTo(false, xm(xRegs, RegFPCR+int32(inst>>5&1)*4), rax)
		t.fpChecked = false
	case inst&0xffffffe0 == 0xd53b4200: // mrs nzcv: from the form the flags are kept in
		t.movzx16(rax, slot(slotFlags))
		t.aluImm(xXor, false, xr(rax), 0x100) // the guest's carry
		t.mov(false, rcx, xr(rax))
		t.shift(xShr, false, xr(rcx), 14) // n and z
		t.mov(false, rdx, xr(rax))
		t.shift(xShr, false, xr(rdx), 8)
		t.aluImm(xAnd, false, xr(rdx), 1)
		t.aluImm(xAnd, false, xr(rax), 1)
		t.lea(false, rcx, xmi(rdx, rcx, 1, 0)) // n z c
		t.lea(false, rax, xmi(rax, rcx, 1, 0)) // n z c v
		t.shift(xShl, false, xr(rax), 28)
		t.store(rt, false, rax)
	case inst&0xffffffe0 == 0xd51b4200: // msr nzcv
		t.load(false, rax, rt, false)
		t.shift(xShr, false, xr(rax), 28)
		t.aluImm(xXor, false, xr(rax), 2) // the host's carry
		t.mov(false, rcx, xr(rax))
		t.shift(xShr, false, xr(rcx), 2)
		t.shift(xShl, false, xr(rcx), 14) // n and z
		t.mov(false, rdx, xr(rax))
		t.aluImm(xAnd, false, xr(rdx), 2)
		t.shift(xShl, false, xr(rdx), 7) // carry
		t.aluImm(xAnd, false, xr(rax), 1)
		t.alu(xOr, false, rax, xr(rcx))
		t.alu(xOr, false, rax, xr(rdx))
		t.aluImm(xOr, false, xr(rax), 0x200)
		t.mov16To(slot(slotFlags), rax)
	case inst&0xffffffe0 == 0xd53b00e0: // mrs dczid_el0: 64 bytes
		t.setConst(rt, 4)
	case inst&0xffffffe0 == 0xd53be040 && t.e.clock != nil: // mrs cntvct_el0
		// It goes on after the exit, with what Go put in the register.
		t.flags = false
		id := t.exit(exitDesc{kind: xClock, pc: t.pc, inst: inst, k: t.n})
		t.e.exits.at(uint64(id)).resume = t.addr(len(t.b))
	case inst&0xffffffe0 == 0xd53b0020: // mrs ctr_el0
		t.setConst(rt, 0x8444c004)
	case inst&0xffffffe0 == 0xd50b7420 && rt != 31: // dc zva
		resume := len(t.b)
		t.load(true, rax, rt, false)
		t.aluImm(xAnd, true, xr(rax), -64)
		t.check(64, true, inst, resume)
		for off := int32(0); off < 64; off += 8 {
			t.movImm(true, xm(rax, off), 0)
		}
	default:
		return false, false
	}
	return true, false
}

// syncFPSR makes the guest's FPSR in struct kw_regs hold the exceptions that
// translated code raised so far, which are in the host's MXCSR: syncOut.
func (t *translator) syncFPSR() {
	t.mxcsr(3, slot(slotAux))
	t.mov(false, rax, slot(slotAux))
	t.mov(false, rcx, xr(rax))
	t.aluImm(xAnd, false, xr(rcx), 1)
	t.shift(xShr, false, xr(rax), 1)
	t.aluImm(xAnd, false, xr(rax), 0x1e)
	t.alu(xOr, false, rax, xr(rcx))
	t.aluTo(xOr, false, xm(xRegs, RegFPSR), rax)
	t.movImm(false, slot(slotAux), mxDefault)
	t.mxcsr(2, slot(slotAux))
}

// run counts the instructions from t.pc on that have no translation and
// only compute on registers: the reference runs them in one go. The first
// is known to have none; it counts whatever it is.
func (t *translator) run(code []byte) int {
	pc, mark, lates, flags, checked, n := t.pc, len(t.b), len(t.late), t.flags, t.fpChecked, 0
	for ; n < 16 && t.pc>>12 == pc>>12; n++ {
		inst := binary.LittleEndian.Uint32(code[t.pc-t.start:])
		// SVE's data processing is group 2 with bit 31 clear.
		if group := inst >> 25 & 0xf; group&7 != 5 && group&7 != 7 && group&0xe != 8 && (group != 2 || inst>>31 != 0) {
			if n == 0 {
				n = 1
			}
			break // a branch, a system instruction, a load or a store
		}
		if n > 0 {
			saved := t.n
			ok, _ := t.one(inst)
			t.b, t.late, t.flags, t.fpChecked, t.n = t.b[:mark], t.late[:lates], flags, checked, saved
			if ok {
				break
			}
		}
		t.pc += 4
	}
	t.pc = pc
	return max(n, 1)
}

// one translates the instruction at t.pc. ok is false if it has to run on
// the reference; end says that the block ends with it.
func (t *translator) one(inst uint32) (ok, end bool) {
	if ok, end, done := t.v86(inst); done {
		return ok, end
	}
	mark, lates, flags, checked := len(t.b), len(t.late), t.flags, t.fpChecked
	switch inst >> 25 & 0xf {
	case 8, 9:
		ok = t.dpImm(inst)
	case 10, 11:
		ok, end = t.branch(inst)
	case 4, 6, 12, 14:
		if m, plain := DecodeMem(inst); plain {
			ok = t.mem(inst, m)
			for i := lates; ok && i < len(t.late); i++ {
				t.late[i].after = len(t.b)
			}
		} else {
			ok = t.atomic(inst)
			if m, _ := access(inst); ok && m.structs {
				// One that spans two pages is made by the engine,
				// with what it adds to the base register.
				for i := lates; i < len(t.late); i++ {
					if t.late[i].kind == lateMiss {
						t.late[i].after = len(t.b)
					}
				}
			}
		}
	case 5, 13:
		ok = t.dpReg(inst)
	case 7, 15:
		ok = t.fp(inst)
	case 2:
		ok = t.e.isa&IsaSVE != 0 && t.sve(inst)
		for i := lates; ok && i < len(t.late); i++ {
			if t.late[i].kind == lateMissAt { // one that spans two pages: sveStraddle
				t.late[i].after = len(t.b)
			}
		}
	}
	if !ok {
		t.b, t.late, t.flags, t.fpChecked = t.b[:mark], t.late[:lates], flags, checked
	}
	return ok, end
}

// translate makes the block that starts at pc, whose code is in physical
// page ppn.
func (e *Engine) translate(pc uint64, pg *page) *block {
	ppn := pg.ppn
	phys := ppn<<12 | pc&0xfff
	b := &block{key: blockKey(phys), page: pg}
	if e.plain {
		b.key |= 1
	}
	pg.insert(b)
	if !e.reserve(hotRoom, stubRoom) {
		e.Stats.Untranslated++
		e.extent(b, 0, 1)
		return b
	}

	t := translator{e: e, base: e.codeBase + uintptr(e.pos), ppn: ppn, page: pg, start: pc, pc: pc}
	t.hotBase, t.coldBase = t.base, e.codeBase+uintptr(e.cold)
	t.b = e.bytes[:0]
	// From what the page had when it was last looked at, which is what
	// the block is compared with later, and not from what it has now:
	// another CPU of the guest may be storing into it.
	code := pg.was[pc&0xfff:]
	t.held = -1
	if !e.plain {
		t.code, t.from = code, pc
	}

	if e.shared {
		t.mov(true, rax, slot(slotIRQ))
		t.aluImm(xCmp, false, xm(rax, 0), 0)
		t.late = append(t.late, late{kind: lateIRQ, at: t.jcc(ccNE), pc: pc})
	}
	// The block is charged in full before it runs.
	t.aluImm(xSub, true, xr(xLeft), 1)
	charge := len(t.b) - 1
	t.late = append(t.late, late{kind: lateBudget, at: t.jcc(ccS), pc: pc})

	ended := false
	for t.n < maxBlock && t.pc>>12 == pc>>12 && len(t.b) < pathEnd {
		inst := binary.LittleEndian.Uint32(code[t.pc-pc:])
		ok, end := t.one(inst)
		if !ok {
			break
		}
		if end {
			ended = true
			break
		}
		t.did(inst)
		t.n++
		t.pc += 4
	}
	if t.n == 0 {
		e.Stats.Untranslated++
		b.steps = t.run(code)
		e.extent(b, 0, b.steps)
		return b
	}
	ahead := 0
	if !ended {
		if t.pc>>12 == pc>>12 && t.n < maxBlock {
			// The next instruction is the reference's, and those
			// after it that run counts.
			ahead = t.run(code)
			t.exit(exitDesc{kind: xStep, pc: t.pc, k: t.n, steps: ahead})
		} else {
			t.jump(t.pc)
		}
	}
	e.extent(b, t.n, ahead)
	t.b[charge] = byte(t.n)

	// The stubs of the branches that are taken stay next to the path,
	// which they continue. The others, which leave it for the engine, go
	// to their own segment, so that the paths of the blocks that run lie
	// close together (Code.cold); and so do those that the taken
	// branches' jumps add.
	taken := len(t.late)
	for pass := range 2 {
		if pass == 1 {
			t.coldAt = len(t.b)
			t.base = t.coldBase - uintptr(t.coldAt)
		}
		for i := 0; i < len(t.late); i++ {
			if l := t.late[i]; (i < taken && l.kind == lateTaken) == (pass == 0) {
				t.stub(l)
			}
		}
	}
	for _, id := range t.exits {
		d := e.exits.at(uint64(id))
		d.refund = uint64(t.n - d.k)
	}
	b.n = t.n
	hot, cold := t.b[:t.coldAt], t.b[t.coldAt:]
	b.entry = e.install(hot)
	if b.entry != t.hotBase {
		panic("a64: a block is not where it was made for")
	}
	if host.PerfMap {
		host.NameCode(t.hotBase, len(hot), fmt.Sprintf("arm64:%#x", pc))
	}
	if len(cold) != 0 && e.installCold(cold) != t.coldBase {
		panic("a64: the stubs of a block are not where they were made for")
	}
	e.bytes = t.b[:0]
	e.Stats.Blocks++
	e.Stats.Insts += uint64(t.n)
	e.Stats.Words += uint64(len(t.b) / 4)
	return b
}

// stub emits the code that the jump of l goes to: in the block's own part
// of the code or the stubs' (translator.coldAt).
func (t *translator) stub(l late) {
	if !l.linked {
		t.bindFar(l.at)
	}
	switch l.kind {
	case lateChain:
		// The jump itself is what gets patched later, to a block
		// and back to here.
		stub := t.base + uintptr(len(t.b))
		id := t.exit(exitDesc{kind: xChain, pc: l.pc, site: t.addr(l.at) - 1, stub: stub, k: t.n, plain: l.plain})
		if l.linked {
			t.page.links = append(t.page.links, uint64(id))
		}
	case lateMiss, lateMissAt:
		if l.kind == lateMissAt {
			t.movTo(true, slot(slotAux), rax)
		}
		d := exitDesc{kind: xMiss, pc: l.pc, inst: l.inst, resume: t.addr(l.resume), k: l.k}
		if l.after != 0 {
			d.after = t.addr(l.after)
		}
		t.exit(d)
	case lateLookup:
		// The page may be missing, or the bytes in two pages: those
		// are for the block without shared lookups.
		m, _ := DecodeMem(l.inst)
		t.lea(true, rax, xm(l.reg, int32(l.look.lo)))
		t.shift(xShr, true, xr(rax), 12)
		t.alu(xCmp, true, rax, xr(rcx))
		two := t.jcc(ccNE)
		t.exit(exitDesc{kind: xLookup, pc: l.pc, inst: l.inst, resume: t.addr(l.resume), k: l.k,
			from: int32(l.look.lo - m.Disp), to: int32(l.look.hi - m.Disp), write: l.look.write})
		t.bind(two)
		t.aluImm(xAdd, true, xr(xLeft), int32(t.n-l.k))
		t.jumpTo(l.pc, true)
	case lateStep:
		t.exit(exitDesc{kind: xStep, pc: l.pc, k: l.k})
	case lateIRQ:
		t.exit(exitDesc{kind: xEvent, pc: l.pc, inst: evInterrupt})
	case lateBudget:
		t.aluImm(xAdd, true, xr(xLeft), int32(t.n))
		t.exit(exitDesc{kind: xBudget, pc: l.pc})
	case lateJump:
		t.movTo(true, slot(slotAux), rax)
		t.exit(exitDesc{kind: xJump, k: t.n})
	case lateTaken:
		if refund := t.n - l.k; refund != 0 {
			t.aluImm(xAdd, true, xr(xLeft), int32(refund))
		}
		t.jump(l.pc)
	}
}
