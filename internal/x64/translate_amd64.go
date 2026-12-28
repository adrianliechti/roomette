package x64

import (
	"math/bits"
	"slices"

	x "golang.org/x/arch/x86/x86asm"
)

// A tinst is one guest instruction of the block being translated.
type tinst struct {
	off  int // in the page
	inst x.Inst
	p    parsed
	info opInfo
	tail []byte // what the instruction has of the page after the block's
	// The flags that something reads after this point, the instruction
	// itself included, before anything sets them: code that the
	// translator adds in front of the instruction keeps those.
	live uint8
	idx  int // in the block
}

// A late stub is code that the block's straight path jumps to: it is
// emitted after the path.
type late struct {
	kind   uint8
	at     int   // the offset of the jump on the path that leads here
	k      int   // the block's instructions retired before the stub runs
	target int64 // lateTaken, lateChain: where to, from the start of the page
	off    int   // else: the instruction
	resume int   // lateMiss: where the instruction's code starts
	first  int   // lateRun: the first instruction, how many it has,
	count  int   // and where the block's path goes on after it
	cont   int
	size   uint16
	write  bool
	align  bool
	apart  bool // lateGroup: a member writes, and the leader does not
	// lateMiss: hA holds the address less the tag plus size-1, and RCX is
	// in hC (or, with rcxSlot, in slotRCX): lookup. Else hA holds the
	// address less the tag.
	lookup, rcxSlot bool
	wrapped         bool // RAX holds the flags, and hC holds RAX
	linked          bool // lateChain, lateSelf: the jump already goes to the target's block
	mapped          bool // translator.mapped
	// Where the guest's flags are on the way here: translator.valid and
	// translator.whole.
	valid uint8
	whole bool
}

const (
	lateMiss   = iota // an address is not in the table
	lateBudget        // the budget does not cover the block
	lateTaken         // a conditional branch is taken
	lateChain         // the target's block is not known yet
	lateStep          // the instruction is the interpreter's after all
	lateRun           // a run of pushes or pops is not in one page of the table
	lateGroup         // the bytes of a group are not in one page of the table
	lateSelf          // a branch to the start of the block, which it has in registers (zplan)
	lateProbe         // the ring of calls does not have a return's call
	lateUpper         // upper halves of ZMM registers are not zeros where the block needs them
)

type translator struct {
	asm
	// Where the code has the budget in the stack pointer: where the block
	// looks at the budget's region, and the exit of a fault there.
	// budgetSig is the signature of the halves that it has in registers there.
	budgetAt  int
	budgetID  uint32
	budgetSig uint64

	e      *engine
	base   uintptr // host address of b[0]
	pg     *page
	n      int // instructions translated
	resume int // where the code of the instruction being translated starts
	// RAX already holds the flags, for code of the translator's own
	// around a look at the table.
	held  bool
	late  []late
	exits []int
	// The groups of the block (groups.go), the group of each
	// instruction's access, and where in its group's reach the access is.
	groups []group
	in     []int8
	to     []int32
	// Which of the host's flags are the guest's, and whether slotKeep
	// has all the guest's: it has those that the host's do not.
	valid uint8
	whole bool

	// AVX-512 on a host without it (translate_evex_amd64.go): the block's
	// plan of registers, and whether its registers have their halves
	// now; the upper halves' states before the instruction being
	// translated, its place in the block and the temporaries it has
	// taken; where a branch to the block's start goes; a block that was
	// cut short, at this offset of its page, for want of registers.
	z        zplan
	consts   uintptr // the host's address of zmmConsts
	planning bool    // nothing is emitted for good: z says what is needed
	mapped   bool
	zs       uint64
	zi       int
	ztemp    int
	start    int
	loop     int
	split    int

	// The block's stubs, from coldAt in b on, go to the stubs' segment
	// (Code.cold) at coldBase, and the path before them to hotBase; base
	// is coldBase less coldAt while the stubs are made.
	hotBase, coldBase uintptr
	coldAt            int
}

// addr returns the host address of offset off of b.
func (t *translator) addr(off int) uintptr {
	if t.coldAt != 0 && off >= t.coldAt {
		return t.coldBase + uintptr(off-t.coldAt)
	}
	return t.hotBase + uintptr(off)
}

// relTo points the displacement at offset at, of the jump that ends with
// it, to offset to: in the same part of the block or the other.
func (t *translator) relTo(at, to int) {
	le.PutUint32(t.b[at:], uint32(int64(t.addr(to))-int64(t.addr(at)+4)))
}

// The guest's flags are the host's while translated code runs, except
// where the translator's own code changes the host's while the guest's are
// dead: a look at the table, the charge of the budget, the checks before a
// division. An exit taken meanwhile gives the guest whatever the host has.
// With ExactFlags, dead flags are still the guest's at a fault and at any
// other exit: before the first such change the translator keeps them in
// slotKeep, and an exit gives the guest that copy (exitDesc.kept). A stretch
// of dead flags ends in the block, at an instruction that sets them all
// (liveness), so a block starts and ends with the guest's flags in the
// host's. Without ExactFlags valid is always fAll.

// keep makes slotKeep hold all the guest's flags: those that the host's
// are, and keeps the others. It uses hB and changes the host's flags.
func (t *translator) keep() {
	// As LAHF and SETO leave them, in the 16 bits of slotKeep: the host's
	// stack pointer may not point at a stack (Code.watch).
	switch {
	case t.valid == fAll:
		t.mov(true, hB, xr(hRAX))
		t.saveFlags()
		t.ins(0x66, false, hRAX, slot(slotKeep), 0x89) // mov [slotKeep], ax
		t.mov(true, hRAX, xr(hB))
	case !t.whole:
		m := lahfBits(t.valid)
		t.mov(true, hB, xr(hRAX))
		t.saveFlags()
		t.raw(0x66, 0x25, byte(m), byte(m>>8)) // and ax, m
		t.ins(0x66, false, 4, slot(slotKeep), 0x81)
		t.raw(byte(^m), byte(^m>>8))                   // and [slotKeep], ^m
		t.ins(0x66, false, hRAX, slot(slotKeep), 0x09) // or [slotKeep], ax
		t.mov(true, hRAX, xr(hB))
	}
	t.whole = true
}

// lahfBits is where LAHF and SETO leave the flags of mask (fC, fP, ...):
// in AH as RFLAGS has them, and OF in AL.
func lahfBits(mask uint8) uint16 {
	var m uint16
	for _, f := range [...]struct {
		flag uint8
		bit  uint16
	}{{fC, 1 << 8}, {fP, 1 << 10}, {fA, 1 << 12}, {fZ, 1 << 14}, {fS, 1 << 15}, {fO, 1}} {
		if mask&f.flag != 0 {
			m |= f.bit
		}
	}
	return m
}

// clobber is keep before code that changes the host's flags while the
// guest's are dead.
func (t *translator) clobber() {
	if ExactFlags {
		t.keep()
		t.valid = 0
	}
}

// restore makes the host's flags the guest's again: for an instruction that
// may or may not set them, which leaves the host's as they are otherwise.
func (t *translator) restore() {
	if t.valid == fAll {
		return
	}
	t.keep()
	t.mov(true, hB, xr(hRAX))
	t.ins(0x66, false, hRAX, slot(slotKeep), 0x8b) // mov ax, [slotKeep]
	t.loadFlags()
	t.mov(true, hRAX, xr(hB))
	t.valid = fAll
}

// wrote follows what instruction ti, translated, did to the host's flags.
func (t *translator) wrote(ti *tinst) {
	if kills := ti.info.kills; kills != 0 && t.valid != fAll {
		t.valid |= kills
		t.whole = false
	}
}

// sometimes reports whether ti may set flags that it does not always set:
// a shift by CL, which sets none for a count of zero.
func sometimes(ti *tinst) bool {
	_, writes, _ := flagEffects(&ti.inst)
	return writes&^ti.info.kills != 0
}

// addLate records a way off the block's path, with where the guest's flags
// are on it.
func (t *translator) addLate(l late) {
	if t.planning {
		return
	}
	l.valid, l.whole, l.mapped = t.valid, t.whole, t.mapped
	t.late = append(t.late, l)
}

// member returns the group that the access of the instruction being
// translated is in, if it is in one.
func (t *translator) member() *group {
	if g := t.in[t.n]; g >= 0 {
		return &t.groups[g]
	}
	return nil
}

// grouped puts in hA the host's address of the first byte of group g, and
// returns the memory operand of ti, which is the instruction being
// translated: the leader looks the page up for all of the group's accesses,
// and the others take it from the state.
func (t *translator) grouped(ti *tinst, g *group) opnd {
	if g.first == t.n {
		if g.lead.base == ofPage {
			t.pcConst(hA, g.low)
		} else {
			lead := tinst{p: parsed{base: uint8(g.lead.base), index: noReg, disp: int32(g.low)}}
			if g.lead.index != noIndex {
				lead.p.index, lead.p.scale = uint8(g.lead.index), uint8(bits.TrailingZeros8(uint8(g.lead.scale)))
			}
			t.ea(&lead)
		}
		t.check(ti, int(g.high-g.low), g.write, false)
		l := &t.late[len(t.late)-1]
		l.kind, l.apart = lateGroup, g.write && !groupAccess(ti).write
		t.movTo(true, slot(slotGroup+g.slot), hA)
	} else {
		t.mov(true, hA, slot(slotGroup+g.slot))
	}
	return xm(hA, t.within(g, t.n))
}

// within is where in the reach of group g, from its first byte, the access
// of instruction i is.
func (t *translator) within(g *group, i int) int32 { return t.to[i] - int32(g.low) }

// groupAccess says what the translator does with the memory operand of ti,
// or with the stack: what generic writes again on the host's address may be
// in a group, and what pushes and pops.
func groupAccess(ti *tinst) access {
	p, info := &ti.p, ti.info
	switch info.kind {
	case kInt, kSSE, kXG, kXGw, kGX, kAVX, kEVEX:
	case kPush, kCall:
		return access{ok: true, size: 8, write: true}
	case kPop:
		return access{ok: p.op != 0x8f, size: 8}
	case kLeave, kRet:
		return access{ok: true, size: 8}
	default:
		return access{}
	}
	if !p.modrm || p.mod == 3 || info.align || info.high || p.seg != 0 {
		return access{}
	}
	size := int(info.size)
	if size == 0 {
		size = ti.inst.MemBytes
	}
	_, first := ti.inst.Args[0].(x.Mem)
	return access{ok: size > 0 && size <= 32, size: size, write: info.store && first}
}

// exit emits the way out to the engine through exit d.
func (t *translator) exit(d exitDesc) int {
	if t.mapped {
		t.unmap()
	}
	d.kept, d.valid = t.valid != fAll, t.valid
	id := t.e.exits.add(d)
	t.exits = append(t.exits, id)
	t.movImm(false, slot(slotInfo), int32(id))
	t.jmpAbs(t.base, t.e.exitCommon)
	return id
}

// pcConst loads the guest address that is off from the start of the block's
// page into r: the address of the page as the guest has it now, plus off.
func (t *translator) pcConst(r uint8, off int64) {
	t.mov(true, r, slot(slotPage))
	for off != 0 {
		step := max(min(off, 1<<31-1), -1<<31)
		t.lea(true, r, xm(r, int32(step)))
		off -= step
	}
}

// operand is the memory operand of p with the host's registers for the
// guest's. A base that has no host register is loaded into hA, an index
// into hB.
func (t *translator) operand(p *parsed) opnd {
	m := opnd{mem: true, reg: noReg, index: noReg, scale: p.scale, disp: p.disp}
	if p.base != noReg {
		if m.reg = home[p.base]; m.reg == homed {
			t.mov(true, hA, homeSlot[p.base])
			m.reg = hA
		}
	}
	if p.index != noReg {
		if m.index = home[p.index]; m.index == homed {
			t.mov(true, hB, homeSlot[p.index])
			m.index = hB
		}
	}
	return m
}

// ea computes the guest address of the instruction's memory operand in hA.
// It uses hB.
func (t *translator) ea(ti *tinst) {
	p := &ti.p
	if p.ripRel {
		t.pcConst(hA, int64(ti.off+ti.inst.Len)+int64(p.disp))
	} else if m := t.operand(p); m.reg == noReg && m.index == noReg {
		t.movImm(true, xr(hA), p.disp)
	} else {
		t.lea(true, hA, m)
	}
	switch p.seg {
	case 0x64:
		t.mov(true, hB, slot(slotFS))
		t.lea(true, hA, xmi(hA, hB, 0, 0))
	case 0x65:
		t.mov(true, hB, slot(slotGS))
		t.lea(true, hA, xmi(hA, hB, 0, 0))
	}
}

// wrap keeps the flags in RAX, and RAX in hC, across code that changes
// them; unwrap is the way back.
func (t *translator) wrap() {
	t.mov(true, hC, xr(hRAX))
	t.saveFlags()
}

func (t *translator) unwrap() {
	t.loadFlags()
	t.mov(true, hRAX, xr(hC))
}

// check turns the guest address in hA into the host's, for an access of
// size bytes. It uses hB. Where the flags are needed after it, or an
// instruction may leave them alone, it looks without changing them
// (lookup), or for an aligned access keeps them in RAX meanwhile. Where
// they are dead it compares, which changes them, with ExactFlags after
// keeping the guest's in slotKeep (clobber): once for all of a stretch of
// dead flags.
func (t *translator) check(ti *tinst, size int, write, align bool) {
	needed := ti.live != 0 || ExactFlags && sometimes(ti)
	if needed && !align && !t.held {
		t.lookup(ti, size, write)
		return
	}
	wrap := needed && !t.held
	if wrap {
		t.wrap()
	}
	if !wrap && !t.held {
		t.clobber()
	}
	t.entryOf()
	// What is left is where in the page the address is, if the page is
	// the entry's; anything else is a large number.
	t.alu(aluAdd, true, hA, xmi(hSt, hB, 3, tagOff(write)))
	var miss int
	if align {
		// Aligned to size, 16 or 32, and in the page.
		t.testImm(hA, ^int32(1<<12-size))
		miss = t.jcc(ccNE)
	} else {
		t.aluImm(aluCmp, true, xr(hA), int32(1<<12-size+1))
		miss = t.jcc(ccAE)
	}
	t.addLate(late{kind: lateMiss, at: miss, k: t.n, off: ti.off, resume: t.resume,
		size: uint16(size), write: write, align: align, wrapped: wrap || t.held})
	t.alu(aluAdd, true, hA, xmi(hSt, hB, 3, hostOff))
	if wrap {
		t.unwrap()
	}
}

// entryOf puts in hB the place in the table of the page of the address in
// hA. It may change the flags.
func (t *translator) entryOf() {
	if hostSlowPDEP {
		t.mov(true, hB, xr(hA))
		t.shr(true, hB, 12)
		t.aluImm(aluAnd, false, xr(hB), tlbSize-1)
		return
	}
	t.pext(true, hB, hA, slot(slotTlbMask))
}

// lookup turns the guest address in hA into the host's, for an access of
// size bytes, and changes no flag. The entry is the one of bits 12 to
// 11+tlbBits of the address; with tag the address of the entry's page,
// v = address - tag + size-1 is below 4096 exactly when the access is in
// that page (emptyTag says why no other address comes out small), and
// JRCXZ, which reads no flag, tests v>>12. It uses hB, and hC or, where
// hC is taken, slotRCX for the guest's RCX meanwhile.
func (t *translator) lookup(ti *tinst, size int, write bool) {
	inSlot := t.held
	if inSlot {
		t.movTo(true, slot(slotRCX), hRCX)
	} else {
		t.mov(true, hC, xr(hRCX))
	}
	if hostSlowPDEP {
		t.rorx(hB, hA, 12+tlbBits) // the bits of the entry's place on top
		t.movImm32(hRCX, 64-tlbBits)
		t.shiftx(3, hB, hB, hRCX)
	} else {
		t.pext(true, hB, hA, slot(slotTlbMask))
	}
	t.mov(true, hRCX, xmi(hSt, hB, 3, tagOff(write)))
	t.lea(true, hA, xmi(hA, hRCX, 0, int32(size-1))) // v
	if hostSlowPDEP {
		t.movImm32(hRCX, 12)
		t.shiftx(3, hRCX, hA, hRCX)
	} else {
		t.pext(true, hRCX, hA, slot(slotPageMask))
	}
	hit := t.jrcxz()
	miss := t.jmp()
	t.bind8(hit)
	if inSlot {
		t.mov(true, hRCX, slot(slotRCX))
	} else {
		t.mov(true, hRCX, xr(hC))
	}
	t.addLate(late{kind: lateMiss, at: miss, k: t.n, off: ti.off, resume: t.resume,
		size: uint16(size), write: write, lookup: true, rcxSlot: inSlot, wrapped: t.held})
	t.mov(true, hB, xmi(hSt, hB, 3, hostOff))
	t.lea(true, hA, xmi(hA, hB, 0, int32(1-size)))
}

// fromLookup gives the guest its RCX again on the way off a look that
// missed, and with va the address in hA.
func (t *translator) fromLookup(l *late, va bool) {
	if !l.lookup {
		return
	}
	if va {
		// v less the negated tag: plus what NOT makes of it, and one.
		t.mov(true, hRCX, xmi(hSt, hB, 3, tagOff(l.write)))
		t.ins(0, true, 2, xr(hRCX), 0xf7)
		t.lea(true, hA, xmi(hA, hRCX, 0, 2-int32(l.size)))
	}
	if l.rcxSlot {
		t.mov(true, hRCX, slot(slotRCX))
	} else {
		t.mov(true, hRCX, xr(hC))
	}
}

// probe continues at the guest pc in hA if the jump cache has its block. It
// reads and changes no flag: the guest's may be on their way to the block.
// So the entry's place comes from the pc by a rotation, a sum and shifts
// that leave the flags alone (jcIndex), a match is a sum of zero, and the
// branch on it is JRCXZ. A block that has halves in registers goes by way
// of carry.
func (t *translator) probe() {
	if t.mapped {
		t.carry()
		t.mapped = false
		return
	}
	t.mov(true, hC, xr(hRCX))
	t.jcFind()
	hit := t.jrcxz()
	t.mov(true, hRCX, xr(hC))
	t.exit(exitDesc{kind: xJump, k: t.n})
	t.bind8(hit)
	t.mov(true, hRCX, xr(hC))
	t.jmpMem(xmi(hSt, hB, 0, jcOff+8))
}

// probeStub makes the code that exit d of a jump to a block of its own page
// goes by way of the jump cache with (engine.probe), and returns where it
// is.
func (e *engine) probeStub(d *exitDesc) uintptr {
	if !e.reserve(probeRoom, 0) {
		return 0
	}
	t := &translator{e: e, valid: d.valid, base: e.codeBase + uintptr(e.pos), n: d.k}
	t.pcConst(hA, d.pc)
	t.probe()
	e.exits.at(uint64(t.exits[0])).refund = d.refund
	return e.install(t.b)
}

// jcFind puts the place of the jump cache's entry for the pc in hA in hB,
// and in RCX what is zero if the entry is the pc's.
func (a *asm) jcFind() {
	a.rorx(hB, hA, jcSkip)
	if hostSlowPDEP {
		// The low bits to the top, and from there round to where PDEP
		// puts them.
		a.movImm32(hRCX, 64-jcBits)
		a.shiftx(1, hB, hB, hRCX) // SHLX
		a.rorx(hB, hB, 64-jcBits-4)
	} else {
		a.vexIns(2, 3, true, hB, hB, slot(slotJcMask), 0xf5) // PDEP hB, hB, [mask]
	}
	a.mov(true, hRCX, xmi(hSt, hB, 0, jcOff))
	a.lea(true, hRCX, xmi(hRCX, hA, 0, 0))
}

// jump continues at a guest pc that is known now: target is from the start
// of the block's page.
func (t *translator) jump(target int64) {
	if t.mapped {
		if target == int64(t.start) && t.loop != 0 {
			// The block again, with its registers as they are.
			at := t.chain()
			t.relTo(at, t.loop)
			t.addLate(late{kind: lateSelf, at: at, target: target, linked: true})
			return
		}
		if t.carryTo(target) {
			return
		}
		t.unmap()
		t.mapped = false
	}
	if target < 0 || target >= 1<<12 {
		// Another page may be mapped differently by the time this runs,
		// so the cache of the current mappings decides.
		t.pcConst(hA, target)
		if t.e.linking {
			// Or the address space's link slot of the jump, filled
			// in when it first runs (linkOff). The block is over: its
			// flags are the guest's, and nothing is to refund.
			if i, ok := t.e.newLink(); ok {
				t.movImm32(hB, i)
				t.jmpMem(xm(hSt, int32(linkOff)+8*int32(i)))
				return
			}
		}
		t.probe()
		return
	}
	// A block that ends in the page after is looked at before it
	// runs (find), which a branch straight to it would pass by.
	if b := t.pg.block(uint16(target)); b != nil && b.direct != 0 && b.tail == nil && t.e.linking {
		at := t.chain()
		le.PutUint32(t.b[at:], uint32(int64(b.direct)-int64(t.base)-int64(at)-4))
		t.addLate(late{kind: lateChain, at: at, target: target, linked: true})
		return
	}
	t.addLate(late{kind: lateChain, at: t.chain(), target: target})
}

// chain is jmp for a jump that may be patched (Code.patch). In code that
// several engines run its displacement is aligned, so that a CPU that runs
// it sees it whole: before or after the patch.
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

// regIsDigit reports whether the reg field of a general instruction is part
// of its opcode.
func regIsDigit(p *parsed) bool {
	switch p.esc {
	case 0:
		switch p.op {
		case 0x80, 0x81, 0x83, 0x8f, 0xc0, 0xc1, 0xc6, 0xc7, 0xd0, 0xd1, 0xd2, 0xd3, 0xf6, 0xf7, 0xfe, 0xff:
			return true
		}
	case 1:
		return p.op == 0xba || p.op&0xf0 == 0x90 || p.op == 0x1f
	}
	return false
}

func regNumber(a x.Arg) int {
	r, ok := a.(x.Reg)
	if !ok {
		return -1
	}
	n, _, _ := RegInfo(r)
	return n
}

// writes reports whether the instruction may change general register g, so
// that one kept in the state has to be written back.
func writes(ti *tinst, g uint8) bool {
	switch {
	case ti.info.ro, ti.info.kind == kXG:
		return false
	case ti.inst.Op == x.XCHG, ti.inst.Op == x.XADD:
		return true
	case ti.inst.Op == OpMULX:
		// The two halves of the product.
		return regNumber(ti.inst.Args[0]) == int(g) || regNumber(ti.inst.Args[1]) == int(g)
	}
	return regNumber(ti.inst.Args[0]) == int(g)
}

// reads reports whether the instruction needs the value that general
// register g has: not if it only sets all of it.
func reads(ti *tinst, g uint8) bool {
	switch ti.inst.Op {
	case x.MOV, x.MOVZX, x.MOVSX, x.MOVSXD:
		r, ok := ti.inst.Args[0].(x.Reg)
		if !ok {
			return true
		}
		n, size, _ := RegInfo(r)
		return n != int(g) || size < 4 || regNumber(ti.inst.Args[1]) == int(g)
	}
	return true
}

// same emits an instruction as the guest has it: every register that it
// names is the host's own.
func (t *translator) same(p *parsed) {
	if p.opsize {
		t.raw(0x66)
	}
	if p.rep != 0 {
		t.raw(p.rep)
	}
	if p.rex != 0 {
		t.raw(p.rex)
	}
	t.raw(p.b[p.op0:]...)
}

// encode emits the instruction of p with other operands: reg in its reg
// field, unless that is part of the opcode, and rm for what the guest's
// ModRM, SIB and displacement say.
func (t *translator) encode(p *parsed, reg uint8, rm opnd) {
	if p.lock && rm.mem && t.e.c.shared {
		// With other CPUs on the guest's memory. With none, the
		// instruction is one step as it is, and faster.
		t.raw(0xf0)
	}
	if p.opsize {
		t.raw(0x66)
	}
	if p.rep != 0 {
		t.raw(p.rep)
	}
	if rex := rexOf(p.rex&8 != 0, reg, rm); rex != 0x40 || p.rex != 0 {
		t.raw(rex)
	}
	t.raw(p.b[p.op0:p.opEnd]...)
	t.modrm(reg, rm)
	t.raw(p.b[p.imm:]...)
}

// A back is a guest register without a host register that an instruction
// may have changed in the scratch register it ran on.
type back struct {
	to   opnd
	from uint8
}

// field makes guest register g an operand: its host register, or scratch
// with its value.
func (t *translator) field(ti *tinst, g, scratch uint8, backs []back) (uint8, []back) {
	h := home[g]
	if h != homed {
		return h, backs
	}
	if reads(ti, g) {
		t.mov(true, scratch, homeSlot[g])
	}
	if writes(ti, g) {
		backs = append(backs, back{homeSlot[g], scratch})
	}
	return scratch, backs
}

// generic translates an instruction by writing it again.
func (t *translator) generic(ti *tinst) bool {
	p, info := &ti.p, ti.info
	if !p.modrm {
		return t.opcodeReg(ti)
	}
	mem := p.mod != 3
	regG := info.kind == kGX || info.kind == kInt && !regIsDigit(p)
	rmG := info.kind == kInt || info.kind == kXG || info.kind == kXGw
	reg, rm := p.regField(), xr(p.rmField())
	if mem {
		size := int(info.size)
		if size == 0 {
			size = ti.inst.MemBytes
		}
		if size <= 0 || size > 16 {
			return false
		}
		_, first := ti.inst.Args[0].(x.Mem)
		if g := t.member(); g != nil {
			rm = t.grouped(ti, g)
		} else {
			t.ea(ti)
			t.check(ti, size, info.store && first, info.align)
			rm = xm(hA, 0)
		}
		if info.high {
			// RSI, which the instruction cannot name beside a high
			// byte, has the address for it, and needs no prefix.
			t.mov(true, hC, xr(hRSI))
			t.mov(true, hRSI, xr(hA))
			t.encode(p, p.reg, xm(hRSI, 0))
			t.mov(true, hRSI, xr(hC))
			return true
		}
	}
	var store [2]back
	backs := store[:0]
	if regG {
		reg, backs = t.field(ti, reg, hB, backs)
	}
	if rmG && !mem {
		switch g := p.rmField(); {
		case home[g] != homed:
			rm = xr(home[g])
		case regG && g == p.regField():
			rm = xr(hB)
		default:
			var h uint8
			h, backs = t.field(ti, g, hA, backs)
			rm = xr(h)
		}
	}
	t.encode(p, reg, rm)
	for _, b := range backs {
		t.movTo(true, b.to, b.from)
	}
	return true
}

// vex translates the instructions of BMI1 and BMI2 that have a VEX prefix:
// up to three general registers, one of them in the prefix. Each guest
// register without a host register has one scratch register, however many
// of the three places name it.
func (t *translator) vex(ti *tinst) bool {
	p := &ti.p
	rm := xr(p.rmField())
	mem := p.mod != 3
	if mem {
		size := 4
		if p.rex&8 != 0 {
			size = 8
		}
		t.ea(ti)
		t.check(ti, size, false, false)
		rm = xm(hA, 0)
	}
	var store [3]back
	backs := store[:0]
	var given [3][2]uint8
	n := 0
	host := func(g, scratch uint8) uint8 {
		if home[g] != homed {
			return home[g]
		}
		for _, a := range given[:n] {
			if a[0] == g {
				return a[1]
			}
		}
		var h uint8
		h, backs = t.field(ti, g, scratch, backs)
		given[n] = [2]uint8{g, h}
		n++
		return h
	}
	reg := p.reg // part of the opcode, for the three that reset or isolate a bit
	if p.esc != 2 || p.op != 0xf3 {
		reg = host(p.regField(), hB)
	}
	v := host(p.vvvv, hC)
	if !mem {
		rm = xr(host(p.rmField(), hA))
	}
	b1 := 0xe0 | p.esc
	if reg >= 8 {
		b1 &^= 0x80
	}
	if rm.reg >= 8 {
		b1 &^= 0x20
	}
	t.raw(0xc4, b1, p.rex&8<<4|(^v&15)<<3|p.vexLP, p.op)
	t.modrm(reg, rm)
	t.raw(p.b[p.imm:]...)
	for _, b := range backs {
		t.movTo(true, b.to, b.from)
	}
	return true
}

// opcodeReg translates the instructions whose register is in the opcode:
// mov of a constant, xchg with the accumulator and bswap.
func (t *translator) opcodeReg(ti *tinst) bool {
	p := &ti.p
	g := p.op&7 | p.rex&1<<3
	var store [1]back
	h, backs := t.field(ti, g, hB, store[:0])
	if p.opsize {
		t.raw(0x66)
	}
	rex := 0x40 | p.rex&8
	if h >= 8 {
		rex |= 1
	}
	if rex != 0x40 || p.rex != 0 {
		t.raw(rex)
	}
	t.raw(p.b[p.op0 : p.opEnd-1]...)
	t.raw(p.op&0xf8 | h&7)
	t.raw(p.b[p.imm:]...)
	for _, b := range backs {
		t.movTo(true, b.to, b.from)
	}
	return true
}

// leaInst translates LEA, which computes an address and reaches for nothing.
func (t *translator) leaInst(ti *tinst) {
	p := &ti.p
	g := p.regField()
	dst := home[g]
	if dst == homed {
		dst = hB
	}
	w := p.rex&8 != 0
	switch {
	case p.ripRel && w:
		t.pcConst(dst, int64(ti.off+ti.inst.Len)+int64(p.disp))
	case p.ripRel:
		t.pcConst(hA, int64(ti.off+ti.inst.Len)+int64(p.disp))
		t.mov(false, dst, xr(hA))
	default:
		t.lea(w, dst, t.operand(p))
	}
	if home[g] == homed {
		t.movTo(true, homeSlot[g], hB)
	}
}

// push writes a constant below the guest's stack pointer, 64 bits of it,
// and moves the stack pointer there.
func (t *translator) push(ti *tinst, v int32) {
	t.movImm(true, t.word(ti, xm(hSP, -8), true), v)
	t.lea(true, hSP, xm(hSP, -8))
}

// pushReturn pushes the address of the instruction after ti.
func (t *translator) pushReturn(ti *tinst) {
	next := int64(ti.off + ti.inst.Len)
	at := t.word(ti, xm(hSP, -8), true)
	t.pcConst(hB, next)
	t.movTo(true, at, hB)
	if t.e != nil && t.e.linking && !t.mapped && !t.planning {
		if i, ok := t.e.newLink(); ok {
			t.ins(0, true, 2, xr(hB), 0xf7) // NOT, which leaves the flags alone
			t.ringPlace(hC)
			t.movTo(true, xmi(hSt, hC, 3, ringPC), hB)
			t.movImm(false, xmi(hSt, hC, 2, ringSlot), int32(i))
		}
	}
	t.lea(true, hSP, xm(hSP, -8))
}

// ringPlace puts in r the place of the ring of calls that the guest's stack
// pointer gives (callRing): bits 4 to 11.
func (t *translator) ringPlace(r uint8) {
	t.rorx(r, hSP, 4)
	t.ins(0, false, r, xr(r), 0x0f, 0xb6) // MOVZX of its low byte
}

// ret continues at the address in hA, which a return of the guest found on
// its stack: by way of the ring of calls if that has the call, or else of
// the jump cache.
func (t *translator) ret() {
	if t.mapped || !t.e.linking || !t.e.moreLinks() {
		t.probe()
		return
	}
	t.mov(true, hC, xr(hRCX))
	t.ringPlace(hB)
	t.mov(true, hRCX, xmi(hSt, hB, 3, ringPC))
	t.lea(true, hRCX, xmi(hRCX, hA, 0, 1))
	hit := t.jrcxz()
	t.mov(true, hRCX, xr(hC))
	t.addLate(late{kind: lateProbe, at: t.jmp()})
	t.bind8(hit)
	t.mov(true, hRCX, xr(hC))
	t.mov(false, hB, xmi(hSt, hB, 2, ringSlot))
	t.jmpMem(xmi(hSt, hB, 3, int32(linkOff)))
}

// word looks up the word of the stack that ti writes or reads, at guest
// address m, and returns the host's operand for it, on hA.
func (t *translator) word(ti *tinst, m opnd, write bool) opnd {
	if g := t.member(); g != nil {
		return t.grouped(ti, g)
	}
	if m.disp == 0 {
		t.mov(true, hA, xr(m.reg))
	} else {
		t.lea(true, hA, m)
	}
	t.check(ti, 8, write, false)
	return xm(hA, 0)
}

// words is word for a run of n of them, from the guest address m of the
// lowest on: the operand is that one's. The run's first instruction is ti,
// which the block has at at.
func (t *translator) words(ti *tinst, at, n int, m opnd, write bool) (low opnd, l int) {
	g := t.member()
	if g == nil {
		if m.disp == 0 {
			t.mov(true, hA, xr(m.reg))
		} else {
			t.lea(true, hA, m)
		}
		t.check(ti, 8*n, write, false)
		t.run(at, n)
		return xm(hA, 0), len(t.late) - 1
	}
	low = t.grouped(ti, g)
	if write {
		low.disp -= int32(8 * (n - 1)) // the first push is the highest word
	}
	return low, -1
}

// target loads the guest address that an indirect jump or call goes to into
// hA.
func (t *translator) target(ti *tinst) {
	p := &ti.p
	if p.mod != 3 {
		t.ea(ti)
		t.check(ti, 8, false, false)
		t.mov(true, hA, xm(hA, 0))
	} else if g := p.rmField(); home[g] == homed {
		t.mov(true, hA, homeSlot[g])
	} else {
		t.mov(true, hA, xr(home[g]))
	}
}

func rel(i *x.Inst) (int64, bool) {
	r, ok := i.Args[0].(x.Rel)
	return int64(r), ok
}

// div translates a division of RDX:RAX whose quotient fits, which the host
// then makes. Any other is the interpreter's to make or to refuse: on the
// host it would trap. A division leaves no flag defined, so the tests may
// change them.
func (t *translator) div(ti *tinst) bool {
	p := &ti.p
	w := p.rex&8 != 0
	t.clobber() // the tests change the flags, which are dead: DIV sets them
	var rm opnd
	scratch := uint8(hA)
	if p.mod != 3 {
		size := 4
		if w {
			size = 8
		}
		t.ea(ti)
		t.check(ti, size, false, false)
		rm, scratch = xm(hA, 0), hB
	} else if g := p.rmField(); home[g] == homed {
		t.mov(true, hB, homeSlot[g])
		rm = xr(hB)
	} else {
		rm = xr(home[g])
	}
	slow := func(cc uint8) {
		t.addLate(late{kind: lateStep, at: t.jcc(cc), k: t.n, off: ti.off})
	}
	if p.reg == 6 {
		// The high half below the divisor, which also is not zero then.
		t.alu(aluCmp, w, hRDX, rm)
		slow(ccAE)
	} else {
		// A divisor that is neither zero nor minus one, and a dividend
		// that is RAX with its sign in RDX.
		t.aluImm(aluCmp, w, rm, 0)
		slow(ccE)
		t.aluImm(aluCmp, w, rm, -1)
		slow(ccE)
		t.mov(w, scratch, xr(hRAX))
		n := uint8(31)
		if w {
			n = 63
		}
		t.sar(w, scratch, n)
		t.alu(aluCmp, w, scratch, xr(hRDX))
		slow(ccNE)
	}
	t.encode(p, p.reg, rm)
	return true
}

// pushes reports whether ti pushes a register other than the stack pointer,
// or a constant: what a run of pushes is made of. pops is the same for a
// run of pops.
func pushes(ti *tinst) bool {
	p := &ti.p
	return ti.info.kind == kPush && p.op != 0xff && (p.op&0xf8 != 0x50 || p.op&7|p.rex&1<<3 != 4)
}

func pops(ti *tinst) bool {
	p := &ti.p
	return ti.info.kind == kPop && p.op != 0x8f && p.op&7|p.rex&1<<3 != 4
}

// run makes the look at the table that check just emitted the one of a run
// of count instructions from insts[at] on: where it fails, each instruction
// of the run looks for itself, as a run that spans two pages has to.
func (t *translator) run(at, count int) *late {
	l := &t.late[len(t.late)-1]
	l.kind, l.first, l.count = lateRun, at, count
	return l
}

// stack translates a run of instructions that only move words between
// registers and the stack, with one look at the stack's page for all of
// them: pushes, or pops that a return may follow, or LEAVE and a return. It
// returns how many instructions it took, none if insts starts with no such
// run; end says that the block ends with it. The flags are what they were
// before the run, all through it.
func (t *translator) stack(all []tinst, at int) (n int, end bool) {
	insts := all[at:]
	first := &insts[0]
	t.resume = len(t.b)
	// All of a run is in one group or none.
	same := func(n int) bool { return t.in[at+n] == t.in[at] }
	switch {
	case pushes(first):
		for n < len(insts) && n < 16 && pushes(&insts[n]) && same(n) {
			n++
		}
		if n < 2 {
			return 0, false
		}
		size := int32(8 * n)
		low, l := t.words(first, at, n, xm(hSP, -size), true)
		for j := range n {
			p := &insts[j].p
			at := xm(hA, low.disp+size-8*int32(j+1))
			switch {
			case p.op == 0x6a:
				t.movImm(true, at, int32(int8(p.b[p.imm])))
			case p.op == 0x68:
				t.movImm(true, at, int32(le.Uint32(p.b[p.imm:])))
			default:
				g := p.op&7 | p.rex&1<<3
				src := home[g]
				if src == homed {
					t.mov(true, hB, homeSlot[g])
					src = hB
				}
				t.movTo(true, at, src)
			}
		}
		t.lea(true, hSP, xm(hSP, -size))
		if l >= 0 {
			t.late[l].cont = len(t.b)
		}
		t.n += n
		return n, false
	case pops(first):
		for n < len(insts) && n < 16 && pops(&insts[n]) && same(n) {
			n++
		}
		ret := n < len(insts) && insts[n].info.kind == kRet && same(n)
		if n < 2 && !ret {
			return 0, false
		}
		size := int32(8 * n)
		words := n
		if ret {
			words++
		}
		low, l := t.words(first, at, words, xm(hSP, 0), false)
		for j := range n {
			p := &insts[j].p
			g := p.op&7 | p.rex&1<<3
			at := xm(hA, low.disp+8*int32(j))
			if home[g] == homed {
				t.mov(true, hB, at)
				t.movTo(true, homeSlot[g], hB)
			} else {
				t.mov(true, home[g], at)
			}
		}
		t.n += n
		if !ret {
			t.lea(true, hSP, xm(hSP, size))
			if l >= 0 {
				t.late[l].cont = len(t.b)
			}
			return n, false
		}
		p := &insts[n].p
		if p.op == 0xc2 {
			size += int32(le.Uint16(p.b[p.imm:]))
		}
		t.mov(true, hA, xm(hA, low.disp+8*int32(n)))
		t.lea(true, hSP, xm(hSP, size+8))
		t.n++
		t.ret()
		return n + 1, true
	case first.info.kind == kLeave && len(insts) > 1 && insts[1].info.kind == kRet && same(1):
		pop := int32(16)
		if p := &insts[1].p; p.op == 0xc2 {
			pop += int32(le.Uint16(p.b[p.imm:]))
		}
		low, _ := t.words(first, at, 2, xm(hRBP, 0), false)
		t.lea(true, hSP, xm(hRBP, pop))
		t.mov(true, hRBP, low)
		t.mov(true, hA, xm(hA, low.disp+8))
		t.n += 2
		t.ret()
		return 2, true
	}
	return 0, false
}

// element looks up the guest address in register g, where the elements of a
// repeated STOS or MOVS go to or come from: hA has where in its page the
// address is, and hB the host's address. A page that is not in the table is
// looked for. It changes the flags.
func (t *translator) element(ti *tinst, g uint8, write bool) {
	t.mov(true, hA, xr(g))
	t.entryOf()
	t.alu(aluAdd, true, hA, xmi(hSt, hB, 3, tagOff(write)))
	t.aluImm(aluCmp, true, xr(hA), 1<<12)
	t.addLate(late{kind: lateMiss, at: t.jcc(ccAE), k: t.n, off: ti.off, resume: t.resume,
		size: 1, write: write, wrapped: true})
	t.mov(true, hB, xmi(hSt, hB, 3, hostOff))
	t.alu(aluAdd, true, hB, xr(hA))
}

// room turns where in its page an element starts, in hA, into how many
// elements of 1<<scale bytes the page has from there on. None, for an
// element that spans two pages, goes to step.
func (t *translator) room(scale uint8, step func(at int)) {
	t.aluImm(aluXor, true, xr(hA), 1<<12-1)
	t.aluImm(aluAdd, true, xr(hA), 1)
	if scale != 0 {
		t.shr(true, hA, scale)
		step(t.jcc(ccE))
	}
}

// rep translates a repeated STOS or MOVS a page at a time: the host's own
// instruction runs on the host's addresses for as many elements as the
// pages that RDI and RSI are in have, and then again from the next page.
// Each page after the first costs the budget an instruction, as the
// interpreter counts it. The direction flag is clear whenever translated
// code runs. A count of zero, an element that spans two pages, and the end
// of the budget are the interpreter's; a page that is not in the table is
// looked for, with the registers as far as the instruction got.
func (t *translator) rep(ti *tinst) {
	p := &ti.p
	scale := uint8(bits.TrailingZeros8(ti.info.size))
	move := p.op == 0xa4 || p.op == 0xa5
	step := func(at int) {
		t.addLate(late{kind: lateStep, at: at, k: t.n, off: ti.off, wrapped: true})
	}
	t.wrap()
	t.testImm(hRCX, -1)
	none := t.jcc(ccE)
	page := len(t.b)
	t.element(ti, hRDI, true)
	t.movTo(true, slot(slotAux), hB)
	t.room(scale, step)
	if move {
		t.movTo(true, slot(slotRCX), hA)
		t.element(ti, hRSI, false)
		t.room(scale, step)
		t.alu(aluCmp, true, hA, slot(slotRCX))
		t.cmov(ccA, hA, slot(slotRCX))
	}
	t.alu(aluCmp, true, hA, xr(hRCX))
	t.cmov(ccA, hA, xr(hRCX))
	// The host's RCX takes how many elements, and slotRCX what is left
	// after them. The host's RDI and RSI take the host's addresses, and
	// slotAux and hB the guest's past the elements.
	t.alu(aluSub, true, hRCX, xr(hA))
	t.movTo(true, slot(slotRCX), hRCX)
	t.mov(true, hRCX, xr(hA))
	t.lea(true, hA, xmi(hRDI, hRCX, scale, 0))
	t.mov(true, hRDI, slot(slotAux))
	t.movTo(true, slot(slotAux), hA)
	if move {
		t.lea(true, hA, xmi(hRSI, hRCX, scale, 0))
		t.mov(true, hRSI, xr(hB))
		t.mov(true, hB, xr(hA))
	}
	t.unwrap()
	t.same(p)
	t.mov(true, hRDI, slot(slotAux))
	if move {
		t.mov(true, hRSI, xr(hB))
	}
	t.mov(true, hRCX, slot(slotRCX))
	done := t.jrcxz()
	// The next page.
	t.wrap()
	if t.e.faulting {
		t.lea(true, hRSP, xm(hRSP, -1))
		t.alu(aluCmp, true, hRSP, slot(slotBase))
		step(t.jcc(ccB))
	} else {
		t.aluImm(aluSub, true, slot(slotBudget), 1)
		step(t.jcc(ccS))
	}
	if t.e.c.shared {
		t.mov(true, hB, slot(slotIRQ))
		t.aluImm(aluCmp, false, xm(hB, 0), 0)
		step(t.jcc(ccNE))
	}
	at := t.jmp()
	le.PutUint32(t.b[at:], uint32(page-at-4))
	t.relTo(none, len(t.b))
	t.unwrap()
	t.bind8(done)
}

// one translates instruction ti. end says that the block ends with it.
func (t *translator) one(ti *tinst) (ok, end bool) {
	if sometimes(ti) {
		t.restore()
	}
	if ok, end = t.translateOne(ti); ok {
		t.wrote(ti)
	}
	return ok, end
}

func (t *translator) translateOne(ti *tinst) (ok, end bool) {
	p, info := &ti.p, ti.info
	t.resume = len(t.b)
	next := int64(ti.off + ti.inst.Len)
	if ti.idx < len(t.z.state) {
		t.zs, t.zi, t.ztemp = t.z.state[ti.idx], ti.idx, 0
	}
	switch info.kind {
	case kNop:
		// Among several CPUs a load after MFENCE waits for the stores
		// before it, and a store after SFENCE for the non-temporal
		// stores before it, which translated code makes as the guest
		// does. The host keeps every other order of x86-64 as it is.
		if t.e != nil && t.e.c.order.fences {
			switch ti.inst.Op {
			case x.MFENCE:
				t.raw(0x0f, 0xae, 0xf0)
			case x.SFENCE:
				t.raw(0x0f, 0xae, 0xf8)
			}
		}
	case kClock:
		if t.e.c.ownCounter {
			if ti.inst.Op == x.RDTSCP {
				t.raw(0x0f, 0x01, 0xf9)
				t.raw(0xb9, 0, 0, 0, 0) // mov ecx, 0: the number of the CPU
			} else {
				t.raw(0x0f, 0x31)
			}
		} else if !t.planning {
			// It goes on after the exit: with what Go put in RAX and RDX.
			id := t.exit(exitDesc{kind: xClock, pc: int64(ti.off), k: t.n, write: ti.inst.Op == x.RDTSCP})
			t.e.exits.at(uint64(id)).resume = t.addr(len(t.b))
			if t.mapped {
				t.mapIn(hB)
			}
		}
	case kMoffs:
		t.movImm64(hA, le.Uint64(p.b[p.imm:]))
		t.check(ti, int(info.size), info.store, false)
		var pre byte
		if info.size == 2 {
			pre = 0x66
		}
		op := p.op&1 | 0x8a // MOV to a register, or from one
		if info.store {
			op ^= 2
		}
		t.ins(pre, info.size == 8, hRAX, xm(hA, 0), op)
	case kSame:
		t.same(p)
	case kInt, kSSE, kXG, kXGw, kGX:
		return t.generic(ti), false
	case kVex:
		return t.vex(ti), false
	case kAVX:
		if lowZMM() {
			return t.avxLow(ti), false
		}
		return t.avx(ti), false
	case kEVEX:
		if lowZMM() {
			return t.lowerEVEX(ti), false
		}
		return t.avx512(ti), false
	case kDiv:
		return t.div(ti), false
	case kLea:
		t.leaInst(ti)
	case kRep:
		t.rep(ti)
	case kMXCSR:
		// LDMXCSR, of a value that masks every exception and has no bit
		// that the processor refuses: any other is the interpreter's.
		t.ea(ti)
		t.wrap()
		t.held = true
		t.check(ti, 4, false, false)
		t.held = false
		t.mov(false, hB, xm(hA, 0))
		t.aluImm(aluAnd, false, xr(hB), -0xe080) // the masks, and bits 16 to 31
		t.aluImm(aluCmp, false, xr(hB), 0x1f80)
		t.addLate(late{kind: lateStep, at: t.jcc(ccNE), k: t.n, off: ti.off, wrapped: true})
		t.unwrap()
		t.encode(p, p.reg, xm(hA, 0))
	case kFCW:
		// FNSTCW and FLDCW: the control word of x87 is in the task's
		// registers, where the interpreter computes with it, not in the
		// host's processor, whose own stays as Go has it. C libraries read
		// it for the rounding mode where they print a number.
		t.ea(ti)
		if p.reg == 7 {
			t.check(ti, 2, true, false)
			t.mov(true, hB, slot(slotRegs))
			t.movzx16(hB, xm(hB, fcwOff))
			t.ins(0x66, false, hB, xm(hA, 0), 0x89)
		} else {
			t.check(ti, 2, false, false)
			t.movzx16(hA, xm(hA, 0))
			t.mov(true, hB, slot(slotRegs))
			t.ins(0x66, false, hA, xm(hB, fcwOff), 0x89)
		}
	case kTouch:
		// CLFLUSH: the line has to be one that the guest may read. What
		// it flushes is the host's to keep.
		t.ea(ti)
		t.check(ti, 1, false, false)
	case kPush:
		switch {
		case p.op == 0x6a:
			t.push(ti, int32(int8(p.b[p.imm])))
		case p.op == 0x68:
			t.push(ti, int32(le.Uint32(p.b[p.imm:])))
		case p.op == 0xff:
			// The value waits in the state while the stack is looked up.
			t.ea(ti)
			t.check(ti, 8, false, false)
			t.mov(true, hB, xm(hA, 0))
			t.movTo(true, slot(slotAux), hB)
			at := t.word(ti, xm(hSP, -8), true)
			t.mov(true, hB, slot(slotAux))
			t.movTo(true, at, hB)
			t.lea(true, hSP, xm(hSP, -8))
		default:
			g := p.op&7 | p.rex&1<<3
			at := t.word(ti, xm(hSP, -8), true)
			src := home[g]
			if src == homed {
				t.mov(true, hB, homeSlot[g])
				src = hB
			}
			t.movTo(true, at, src)
			t.lea(true, hSP, xm(hSP, -8))
		}
	case kPop:
		g := p.op&7 | p.rex&1<<3
		at := t.word(ti, xm(hSP, 0), false)
		switch {
		case p.op == 0x8f:
			// To memory, at an address that counts the stack pointer
			// as it is after the pop. The value waits in the state.
			t.mov(true, hB, at)
			t.movTo(true, slot(slotAux), hB)
			to := *ti
			if to.p.base == 4 {
				to.p.disp += 8
			}
			t.ea(&to)
			t.check(ti, 8, true, false)
			t.mov(true, hB, slot(slotAux))
			t.movTo(true, xm(hA, 0), hB)
		case g == 4:
			// The stack pointer is what was on the stack.
			t.mov(true, hSP, at)
			return true, false
		case home[g] == homed:
			t.mov(true, hB, at)
			t.movTo(true, homeSlot[g], hB)
		default:
			t.mov(true, home[g], at)
		}
		t.lea(true, hSP, xm(hSP, 8))
	case kLeave:
		at := t.word(ti, xm(hRBP, 0), false)
		t.lea(true, hSP, xm(hRBP, 8))
		t.mov(true, hRBP, at)
	case kCall:
		if p.op == 0xe8 {
			r, ok := rel(&ti.inst)
			if !ok {
				return false, false
			}
			t.pushReturn(ti)
			t.n++
			t.jump(next + r)
			return true, true
		}
		t.target(ti)
		t.movTo(true, slot(slotAux), hA)
		t.pushReturn(ti)
		t.mov(true, hA, slot(slotAux))
		t.n++
		t.probe()
		return true, true
	case kRet:
		pop := int32(8)
		if p.op == 0xc2 {
			pop += int32(le.Uint16(p.b[p.imm:]))
		}
		t.mov(true, hA, t.word(ti, xm(hSP, 0), false))
		t.lea(true, hSP, xm(hSP, pop))
		t.n++
		t.ret()
		return true, true
	case kJmp:
		if p.op == 0xff {
			t.target(ti)
			t.n++
			t.probe()
			return true, true
		}
		r, ok := rel(&ti.inst)
		if !ok {
			return false, false
		}
		t.n++
		t.jump(next + r)
		return true, true
	case kJcc:
		r, ok := rel(&ti.inst)
		if !ok {
			return false, false
		}
		t.addLate(late{kind: lateTaken, at: t.jcc(p.op & 0xf), k: t.n + 1, target: next + r})
	default:
		return false, false
	}
	return true, false
}

// decodeOne reads the instruction that starts code, which is at off of its
// page, if all of it is in code.
func (e *engine) decodeOne(code []byte, off int) (ti tinst, ok bool) {
	inst, ok := e.decodeAt(code)
	if !ok {
		return ti, false
	}
	ti = tinst{off: off, inst: *inst}
	if p, ok := parse(code, inst.Len); ok {
		ti.p = p
		if e.c.isa&isaAVX512F != 0 || !p.evex && !isMaskOp(&ti.inst, &ti.p) {
			ti.info = classify(&ti.inst, &ti.p)
		} // else the interpreter has it be undefined
	}
	return ti, true
}

// liveness sets what each instruction has to keep of the flags. Whatever
// follows the block may read them: also what a call or a return leads to,
// although the calling convention leaves them undefined there. Code that
// passes a result in a flag is rare, and is wrong without this.
func liveness(insts []tinst) {
	live := uint8(fAll)
	for i := len(insts) - 1; i >= 0; i-- {
		ti := &insts[i]
		live = ti.info.reads | live&^ti.info.kills
		ti.live = live
	}
}

// translatable reports whether the translator may have a translation for
// the instruction.
func (ti *tinst) translatable() bool { return ti.info.kind != kNone }

// body translates the instructions of a block, and
// what follows the last of them. It returns where the bytes end that the
// block was made from, and if an instruction has no translation after
// all, says so and leaves its number in n.
func (t *translator) body(insts []tinst, mem []byte, joined bool) (end int, ok bool) {
	e := t.e
	t.n = 0
	ended := false
	for i := 0; i < len(insts) && !ended; {
		if i == t.z.first && t.z.on() && !t.mapped {
			t.mapIn(hB)
		}
		if n, end := t.stack(insts, i); n > 0 {
			i, ended = i+n, end
			continue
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
		if joined || next == t.split {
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
// buffer for the next block.
func (e *engine) place(t *translator) uintptr {
	hot, cold := t.b, t.b[len(t.b):]
	if t.coldAt != 0 {
		hot, cold = t.b[:t.coldAt], t.b[t.coldAt:]
	}
	if e.faulting {
		e.sites = append(e.sites, budgetSite{at: t.addr(t.budgetAt), id: t.budgetID, sig: t.budgetSig})
	}
	entry := e.install(hot)
	e.stubsAt = nil
	if len(cold) != 0 {
		at := e.installCold(cold)
		e.stubsAt = e.code[at-e.codeBase:][:len(cold)]
		if at != t.coldBase {
			panic("x64: the stubs of a block are not where it was made for")
		}
	}
	if entry != t.hotBase {
		panic("x64: a block is not where it was made for")
	}
	e.stats.Bytes += uint64(len(t.b))
	e.bytes = t.b[:0]
	return entry
}

// stub emits the code that the jump of l goes to: in the block's own part
// of the code or the stubs' (translator.coldAt). It reports false if an
// instruction of the block has no translation after all.
func (t *translator) stub(l late, insts []tinst, mem []byte, joined bool) bool {
	t.valid, t.whole, t.mapped = l.valid, l.whole, l.mapped
	if !l.linked {
		t.relTo(l.at, len(t.b))
	}
	switch l.kind {
	case lateChain:
		// The jump itself is what gets patched later, to a block
		// and back to here.
		stub := t.base + uintptr(len(t.b))
		id := t.exit(exitDesc{kind: xChain, pc: l.target, site: t.addr(l.at) - 1, stub: stub, k: t.n})
		if l.linked {
			t.pg.links = append(t.pg.links, uint64(id))
		}
	case lateMiss:
		// The engine takes the address from hA.
		if l.lookup {
			t.fromLookup(&l, true)
		} else {
			t.alu(aluSub, true, hA, xmi(hSt, hB, 3, tagOff(l.write)))
		}
		if l.wrapped {
			t.unwrap()
		}
		id := t.exit(exitDesc{kind: xMiss, pc: int64(l.off), resume: t.addr(l.resume), k: l.k,
			size: l.size, write: l.write, align: l.align})
		if l.mapped {
			// Back by way of the registers' halves again.
			t.e.exits.at(uint64(id)).resume = t.base + uintptr(len(t.b))
			t.mapIn(hB)
			t.relTo(t.jmp(), l.resume)
		}
	case lateRun:
		// Each instruction of the run by itself, and then on with
		// the block's path, unless the run ends the block.
		t.fromLookup(&l, false)
		if l.wrapped {
			t.unwrap()
		}
		n, end := t.n, false
		for j := 0; j < l.count && !end; j++ {
			t.n = l.k + j
			_, end = t.one(&insts[l.first+j])
		}
		t.n = n
		if !end {
			t.relTo(t.jmp(), l.cont)
		}
	case lateGroup:
		// The engine fills the page in, and the leader looks again. A
		// group whose bytes are in two pages has the block go on in one
		// that starts at the leader and has no groups, and so does one
		// that is written to after a leader which only reads: whether it
		// gets there is not known. The jump goes there from then on.
		t.fromLookup(&l, true)
		if !l.lookup {
			t.alu(aluSub, true, hA, xmi(hSt, hB, 3, tagOff(l.write)))
		}
		if l.wrapped {
			t.unwrap()
		}
		t.restore()
		if l.mapped {
			t.unmap()
			t.mapped = false
		}
		refund := t.n - l.k
		t.refund(refund)
		at := t.chain()
		stub := t.base + uintptr(len(t.b))
		t.relTo(at, len(t.b))
		id := t.exit(exitDesc{kind: xGroup, pc: int64(l.off), site: t.addr(at) - 1, stub: stub, k: t.n,
			resume: t.addr(l.resume), steps: refund, size: l.size, write: l.write, apart: l.apart})
		if l.mapped {
			t.e.exits.at(uint64(id)).resume = t.base + uintptr(len(t.b))
			t.mapIn(hB)
			t.relTo(t.jmp(), l.resume)
		}
	case lateStep:
		if l.wrapped {
			t.unwrap()
		}
		t.exit(exitDesc{kind: xStep, pc: int64(l.off), k: l.k, steps: 1})
	case lateUpper:
		// The interpreter, until the block has made zeros of the
		// upper halves that it needs to be.
		if l.wrapped {
			t.unwrap()
		}
		t.exit(exitDesc{kind: xStep, pc: int64(l.off), k: 0, steps: t.z.steps})
	case lateSelf:
		// The jump goes here when the block may be another.
		stub := t.base + uintptr(len(t.b))
		t.pcConst(hA, l.target)
		id := t.exit(exitDesc{kind: xJump, site: t.addr(l.at) - 1, stub: stub, k: t.n})
		t.pg.links = append(t.pg.links, uint64(id))
	case lateBudget:
		if t.e.faulting {
			t.lea(true, hRSP, xm(hRSP, int32(t.n)))
		} else {
			t.aluImm(aluAdd, true, slot(slotBudget), int32(t.n))
		}
		if l.wrapped {
			t.unwrap()
		}
		t.exit(exitDesc{kind: xBudget, pc: int64(l.off), k: t.n})
	case lateProbe:
		t.probe()
	case lateTaken:
		// The flags are the guest's here.
		t.refund(t.n - l.k)
		t.jump(l.target)
	}
	return true
}

// refund gives n instructions back that the block was charged for, and
// changes no flag. It uses hB.
func (t *translator) refund(n int) {
	switch {
	case n == 0:
	case t.e.faulting:
		t.lea(true, hRSP, xm(hRSP, int32(n)))
	default:
		t.mov(true, hB, slot(slotBudget))
		t.lea(true, hB, xm(hB, int32(n)))
		t.movTo(true, slot(slotBudget), hB)
	}
}

// emit translates the instructions of a block. If one of them fails, the
// translator's n says which.
func (e *engine) emit(b *block, insts []tinst, mem []byte, joined bool) (*translator, bool) {
	if joined && lowZMM() {
		return e.emitPast(b, insts, mem)
	}
	return e.emitBlock(b, insts, mem, joined)
}

// emitBlock is emit of just the instructions that it is given.
func (e *engine) emitBlock(b *block, insts []tinst, mem []byte, joined bool) (*translator, bool) {
	liveness(insts)
	pg := b.page
	t := &e.t
	if !e.reserve(blockRoom, blockRoom) {
		// The interpreter's, as if the first instruction had no
		// translation.
		t.n = 0
		return t, false
	}
	*t = translator{e: e, valid: fAll, base: e.codeBase + uintptr(e.pos), pg: pg, late: t.late[:0], exits: t.exits[:0],
		groups: t.groups[:0], in: slices.Grow(t.in[:0], len(insts))[:len(insts)], to: slices.Grow(t.to[:0], len(insts))[:len(insts)],
		z: zplan{state: t.z.state[:0]}, consts: t.consts, start: int(b.off), split: t.split}
	t.b = e.bytes[:0]
	t.hotBase, t.coldBase = t.base, e.codeBase+uintptr(e.cold)
	if b.plain {
		for i := range t.in {
			t.in[i] = -1
		}
	} else {
		t.groups = planGroups(len(insts), func(i int) *x.Inst { return &insts[i].inst },
			func(i int) int { return insts[i].off + insts[i].inst.Len },
			func(i int) access { return groupAccess(&insts[i]) }, t.in, t.to, t.groups)
	}
	mark := e.exits.n
	links, slots := len(pg.links), e.linkCount
	fail := func() (*translator, bool) {
		// Nothing of this attempt stays.
		e.exits.n, e.linkCount = mark, slots
		pg.links = pg.links[:links]
		e.bytes = t.b[:0]
		return t, false
	}

	if !t.plan(insts) {
		return fail()
	}

	accept := 0
	if lowZMM() {
		var sig uint64
		if t.z.on() && t.z.first == 0 {
			sig = t.z.sig()
		}
		t.header(sig)
	}
	// From another page: the pc is in hA.
	t.lea(true, hB, xm(hA, -int32(b.off)))
	t.movTo(true, slot(slotPage), hB)
	direct := len(t.b)
	if t.z.on() && t.z.first == 0 {
		t.mapIn(hB)
		accept = len(t.b)
		if insts[len(insts)-1].tail == nil && t.e.linking {
			t.loop = len(t.b)
		}
	}
	// The block is charged in full before it runs.
	var charge int
	if e.faulting {
		// With no flag changed: the budget is in the stack pointer, and
		// the load faults where it does not cover the block (Code.watch).
		t.lea(true, hRSP, xm(hRSP, -1))
		charge = len(t.b) - 1
		t.budgetAt = len(t.b)
		if t.mapped {
			t.budgetSig = t.z.sig()
		}
		t.mov(true, hB, xm(hRSP, 0))
	}
	upper := slices.ContainsFunc(t.z.clean[:], func(m uint64) bool { return m != 0 })
	if !e.faulting || e.c.shared || upper {
		wrap := insts[0].live != 0
		if wrap {
			t.wrap()
		} else {
			t.clobber()
		}
		if !e.faulting {
			t.aluImm(aluSub, true, slot(slotBudget), 1)
			charge = len(t.b) - 1
			t.addLate(late{kind: lateBudget, at: t.jcc(ccS), off: int(b.off), wrapped: wrap})
		}
		if e.c.shared {
			// Another CPU's interrupt for this one does not wait for Go
			// to look (engine.run).
			t.mov(true, hB, slot(slotIRQ))
			t.aluImm(aluCmp, false, xm(hB, 0), 0)
			t.addLate(late{kind: lateBudget, at: t.jcc(ccNE), off: int(b.off), wrapped: wrap})
		}
		t.upperCheck(int(b.off), wrap)
		if wrap {
			t.unwrap()
		}
	}

	end, ok := t.body(insts, mem, joined)
	if !ok {
		return fail()
	}
	b.span = uint16(min(end, 1<<12) - int(b.off))
	if e.faulting {
		t.b[charge] = byte(-t.n) // LEA's displacement
		t.budgetID = uint32(e.exits.add(exitDesc{kind: xBudget, pc: int64(b.off), k: t.n, valid: fAll}))
	} else {
		t.b[charge] = byte(t.n)
	}
	t.split = 0

	// The stubs of the branches that are taken stay next to the path,
	// which they continue. The others, which leave it for the engine or
	// for a slower way, go to their own segment, so that the paths of the
	// blocks that run lie close together (Code.cold); and so do those
	// that the taken branches' jumps add.
	taken := len(t.late)
	for pass := range 2 {
		if pass == 1 {
			t.coldAt = len(t.b)
			t.base = t.coldBase - uintptr(t.coldAt)
		}
		for i := 0; i < len(t.late); i++ {
			if l := t.late[i]; (i < taken && l.kind == lateTaken) == (pass == 0) && !t.stub(l, insts, mem, joined) {
				return fail()
			}
		}
	}
	if accept != 0 {
		// Where a block that has the halves in the same registers comes
		// in (carry): from another page, as at the start.
		le.PutUint64(t.b[headAccept:], uint64(t.base)+uint64(len(t.b)))
		t.lea(true, hB, xm(hA, -int32(b.off)))
		t.movTo(true, slot(slotPage), hB)
		t.relTo(t.jmp(), accept)
	}
	for _, id := range t.exits {
		d := e.exits.at(uint64(id))
		d.refund = uint64(t.n - d.k)
	}
	b.direct = uintptr(direct)
	return t, true
}
