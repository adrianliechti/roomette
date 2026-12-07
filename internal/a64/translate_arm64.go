package a64

import "encoding/binary"

// A late stub is code that the block's straight path branches to: it is
// emitted after the path.
type late struct {
	kind   uint8
	branch int    // the branch on the path that leads here
	k      int    // the block's instructions retired before the stub runs
	pc     uint64 // lateTaken, lateChain: the target; else the instruction
	inst   uint32
	resume int    // lateMiss: where the instruction's code starts
	after  int    // lateMiss: where it ends, if the access may span two pages
	linked bool   // lateChain: the branch already goes to the target's block
	code   func() // lateCode: emits the stub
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
	d.pc -= t.start &^ 0xfff
	id := t.e.exits.add(d)
	t.exits = append(t.exits, id)
	t.movConst(rT0, uint64(id))
	t.emit(bAbs(t.base, t.pos(), t.e.exitCommon))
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
	if target == t.start && t.sv.on && !t.page.loose {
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
	if b := t.page.block(target & 0xfff); b != nil && b.entry != 0 && !t.page.loose {
		// Straight there, like a branch that link redirects later: it
		// has a way back to the engine too, for when the page's code
		// may have changed.
		t.late = append(t.late, late{kind: lateChain, branch: t.pos(), pc: target, linked: true})
		t.emit(bAbs(t.base, t.pos(), b.entry))
		return
	}
	t.late = append(t.late, late{kind: lateChain, branch: t.pos(), pc: target})
	t.emit(0x14000000)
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
	rm := uint32(rZR)
	direct := uint32(rZR) // the register with the guest address, if the access can use it
	dataScratch := [...]uint32{rT0, rT2}
	if m.Regoff {
		// add x16, base, rm, extend #shift
		rm = t.getReg(m.Rm, rT1)
		t.emit(0x8b200000 | rm<<16 | uint32(m.Option)<<13 | uint32(m.Shift)<<10 | base(rT0)<<5 | rT0)
		t.check(rT0, int(m.Total), m.Store, inst, resume)
		dataScratch[0] = rT2
	} else {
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
	if direct == rZR {
		t.emit(0x8b000000 | base(rT0)<<16 | rT1<<5 | rT1) // add x17, x17, base
	}
	if m.Regoff {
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

	switch m.Kind {
	case MLiteral:
		op := [...]uint32{0xb9400000, 0xf9400000, 0xb9800000}[inst>>30]
		if m.Vec {
			op = [...]uint32{0xbd400000, 0xfd400000, 0x3dc00000}[inst>>30]
		}
		t.emit(op | rT1<<5 | rt)
	case MPair:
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
			if inst>>31 != 0 {
				t.setReg(30, func(h uint32) { t.pcConst(h, t.pc+4, rT1) })
			}
			t.n++
			t.jump(t.pc + uint64(Sext(inst&0x3ffffff, 26)<<2))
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
		if t.sv.on && t.pos() > words {
			return false, true
		}
		inst := binary.LittleEndian.Uint32(code[t.pc-t.start:])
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
		t.n++
		t.pc += 4
	}
	return false, false
}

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
	pg.insert(b)

	t := translator{e: e, base: e.codeBase + uintptr(e.pos), ppn: ppn, page: pg, start: pc, pc: pc}
	t.w = e.words[:0]
	// From what the page had when it was last looked at, which is what
	// the block is compared with later, and not from what it has now:
	// another CPU of the guest may be storing into it.
	code := pg.was[pc&0xfff:]
	t.sveScan(code)

	t.loadSlot(rT0, slotIRQ)
	t.ldrW(rT0, rT0, 0)
	t.late = append(t.late, late{kind: lateIRQ, branch: t.cbnz(rT0), pc: pc})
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
		if l.kind == lateChain {
			// The branch itself is what gets patched later, to a
			// block and back to here.
			stub := t.base + 4*uintptr(t.pos())
			if !l.linked {
				t.w[l.branch] = 0x14000000 | uint32(t.pos()-l.branch)&0x3ffffff
			}
			id := t.exit(exitDesc{kind: xChain, pc: l.pc, site: t.base + 4*uintptr(l.branch), stub: stub, k: t.n})
			if l.linked {
				pg.links = append(pg.links, uint64(id))
			}
			continue
		}
		t.bind(l.branch)
		switch l.kind {
		case lateMiss:
			d := exitDesc{kind: xMiss, pc: l.pc, inst: l.inst, resume: t.base + 4*uintptr(l.resume), k: l.k}
			if l.after != 0 {
				d.after = t.base + 4*uintptr(l.after)
			}
			t.exit(d)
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
	t.svePool()
	for _, id := range t.exits {
		d := e.exits.at(uint64(id))
		d.refund = uint64(t.n - d.k)
	}
	b.n = t.n
	skip := t.svePrologue()
	b.entry = e.install(t.w) + 4*uintptr(skip)
	e.words = t.w[:0]
	e.Stats.Blocks++
	e.Stats.Insts += uint64(t.n)
	e.Stats.Words += uint64(len(t.w))
	return b
}
