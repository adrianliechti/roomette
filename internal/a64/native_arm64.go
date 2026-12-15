package a64

import (
	"unsafe"

	"github.com/adrianliechti/roomette/internal/host"
	"github.com/adrianliechti/roomette/internal/mmu"
)

// emitNative emits the engine's way in for the kernel's compiled code
// (Engine.Native), with the entry at word 0 of a: what Run does for a
// block that the jump cache has, as far as the kernel's next event, where
// nothing needs the host. It gets the CPU and the registers in X0 and X1,
// as the kernel's addresses, and the engine in X8. Anything that Run would
// do otherwise it leaves to Run: before translated code ran, with X1 one
// and nothing changed; after, at the exit that Run is to take, with X1 one
// and the engine's pending set. Else it returns the event in X0 and zero
// in X1.
//
// On a CPU of several it runs with the CPU's lock (SetGate), which it
// gives up again before it returns, but for an exit that Run is to take:
// then the gate's Held says that the lock is still held.
//
// It keeps the registers that the kernel's code does, from X19 to X29,
// and runs on the kernel's stack, 144 bytes of it.
func emitNative(a *asm) {
	var e Engine
	var c Code
	var st state
	var d exitDesc
	pt := int64(unsafe.Offsetof(e.pageTables))
	var mt mmu.Tables
	stats := int64(unsafe.Offsetof(e.Stats))
	var s Stats
	off := struct {
		ramBase, seen, isa, code, tables, physBase, pgd, pending int64
		enters, events, slices, native                           int64
		resets, codeISA, exits, gate                             int64
		st, tlb, jc                                              int64
		kind, inst, pc, size                                     int64
	}{
		ramBase: int64(unsafe.Offsetof(e.ramBase)), seen: int64(unsafe.Offsetof(e.seen)), isa: int64(unsafe.Offsetof(e.isa)),
		code: int64(unsafe.Offsetof(e.Code)), tables: int64(unsafe.Offsetof(e.tables)),
		physBase: pt + int64(unsafe.Offsetof(mt.PhysBase)), pgd: pt + int64(unsafe.Offsetof(mt.PGD)), pending: int64(unsafe.Offsetof(e.pending)),
		enters: stats + int64(unsafe.Offsetof(s.Enters)), events: stats + int64(unsafe.Offsetof(s.Events)),
		slices: stats + int64(unsafe.Offsetof(s.Slices)), native: stats + int64(unsafe.Offsetof(s.Native)),
		resets: int64(unsafe.Offsetof(c.resets)), codeISA: int64(unsafe.Offsetof(c.isa)),
		exits: int64(unsafe.Offsetof(c.exits)) + int64(unsafe.Offsetof(c.exits.chunks)), gate: int64(unsafe.Offsetof(e.gate)),
		st: int64(unsafe.Offsetof(tables{}.st)), tlb: int64(unsafe.Offsetof(st.tlb)), jc: int64(unsafe.Offsetof(st.jc)),
		kind: int64(unsafe.Offsetof(d.kind)), inst: int64(unsafe.Offsetof(d.inst)), pc: int64(unsafe.Offsetof(d.pc)), size: int64(unsafe.Sizeof(d)),
	}

	// ldr and str of eight bytes at any offset, through X16 if it is far.
	mem := func(op uint32, rt, rn uint32, o int64) {
		if o >= 0 && o%8 == 0 && o < 8<<12 {
			a.emit(op | uint32(o/8)<<10 | rn<<5 | rt)
			return
		}
		a.movConst(rT0, uint64(o))
		a.emit(op&^0x01000000 | 0x00206800 | rT0<<16 | rn<<5 | rt) // [rn, x16]
	}
	ldr := func(rt, rn uint32, o int64) { mem(0xf9400000, rt, rn, o) }
	str := func(rt, rn uint32, o int64) { mem(0xf9000000, rt, rn, o) }
	cmp := func(rn, rm uint32) { a.emit(0xeb00001f | rm<<16 | rn<<5) }
	bne := func() int { a.emit(0x54000001); return a.pos() - 1 }
	beq := func() int { a.emit(0x54000000); return a.pos() - 1 }
	count := func(o int64) { // a counter of the engine's, in X19
		ldr(rT1, 19, o)
		a.emit(0x91000400 | rT1<<5 | rT1) // add x17, x17, #1
		str(rT1, 19, o)
	}
	var out, later []int // to leave to Run before and after the code ran

	a.emit(0xa9b77bfd) // stp x29, x30, [sp, #-144]!
	a.emit(0x910003fd) // mov x29, sp
	for i := uint32(0); i < 8; i += 2 {
		a.stpX(19+i, 20+i, 31, int64(16+8*i))
	}
	a.strX(27, 31, 80)

	// The CPU's lock, in X26 while there is one, and what may not wait
	// until Go has it: asks, and a CPU that waits to run alone.
	a.movReg(19, 8)
	ldr(26, 19, off.gate)
	ungated := a.pos()
	a.emit(0xb4000000 | 26) // cbz x26, ungated
	lock := a.pos()
	a.emit(0x885ffc00 | 26<<5 | 10) // ldaxr w10, [x26]
	held := a.pos()
	a.emit(0x35000000 | 10)                                   // cbnz w10, held
	a.emit(0x52800020 | 11)                                   // mov w11, #1
	a.emit(0x88007c00 | 12<<16 | 26<<5 | 11)                  // stxr w12, w11, [x26]
	a.emit(0x35000000 | uint32(lock-a.pos())&0x7ffff<<5 | 12) // cbnz w12, lock
	a.ldrW(10, 26, uint32(host.GateAsked))
	a.emit(0x35000000 | 10) // cbnz w10, out
	out = append(out, a.pos()-1)
	ldr(10, 26, int64(host.GateAlone))
	a.ldrW(10, 10, 0)
	a.emit(0x35000000 | 10) // cbnz w10, out
	out = append(out, a.pos()-1)
	a.bind(ungated)

	// What Run checks first, with nothing changed.
	ldr(9, 19, off.ramBase)
	a.emit(0x8b000000 | 0<<16 | 9<<5 | 20) // add x20, x9, x0: the CPU
	a.emit(0x8b000000 | 1<<16 | 9<<5 | 21) // add x21, x9, x1: the registers
	ldr(10, 19, off.code)
	ldr(11, 19, off.seen)
	ldr(12, 10, off.resets)
	cmp(11, 12)
	out = append(out, bne())
	ldr(11, 19, off.isa)
	ldr(12, 10, off.codeISA)
	cmp(11, 12)
	out = append(out, bne())
	a.ldpX(11, 12, 20, cpuPhysBase)
	ldr(13, 19, off.physBase)
	cmp(11, 13)
	out = append(out, bne())
	ldr(13, 19, off.pgd)
	cmp(12, 13)
	out = append(out, bne())
	if hostHas.fp&IsaAFP == 0 { // hostRunsFPCR
		a.ldrW(11, 21, RegFPCR)
		a.movConst(12, FpcrFIZ|FpcrAH|FpcrNEP)
		a.emit(0xea00001f | 12<<16 | 11<<5) // tst x11, x12
		out = append(out, bne())
	}
	// A budget of 0, or of more than 1<<63-1, is the reference's
	// (native.run).
	ldr(22, 20, CPUBudget)
	a.emit(0xb4000000 | 22) // cbz x22, out
	out = append(out, a.pos()-1)
	out = append(out, a.tbnz63(22))
	ldr(13, 19, off.tables)
	ldr(23, 13, off.st)
	a.addImm(24, 23, off.tlb) // what translated code has in rSt
	// An interrupt that is pending is the reference's too; with none,
	// slotIRQ points at slot 0, which stays zero.
	a.addImm(25, 24, slotOff(0))
	ldr(11, 20, 16)
	noIRQ := a.pos()
	a.emit(0xb4000000 | 11)                 // cbz x11, noIRQ
	a.emit(0x8b000000 | 11<<16 | 9<<5 | 25) // add x25, x9, x11
	a.ldrW(12, 25, 0)
	a.emit(0x35000000 | 12) // cbnz w12, out
	out = append(out, a.pos()-1)
	a.bind(noIRQ)
	// The block at pc, from the jump cache.
	a.ldrX(14, 21, RegPC)
	a.emit(0xd378dc00 | 14<<5 | 15)                            // lsl x15, x14, #8
	a.emit(0x9348fc00 | 15<<5 | 15)                            // asr x15, x15, #8
	a.emit(0x8a000000 | 15<<16 | 14<<5 | 14)                   // and x14, x14, x15: untag
	a.emit(0xd3400000 | 2<<16 | (2+jcBits-1)<<10 | 14<<5 | 15) // ubfx x15, x14, #2, #jcBits
	a.emit(0x8b001400 | 15<<16 | 23<<5 | 15)                   // add x15, x23, x15, lsl #5
	a.addImm(15, 15, off.jc)
	a.ldpX(rT0, rT1, 15, 0)
	cmp(rT0, 14)
	hit := beq()
	a.ldpX(rT0, rT1, 15, 16)
	cmp(rT0, 14)
	out = append(out, bne())
	a.bind(hit)

	// As Run sets the state up, and syncIn.
	a.stur(22, 24, slotOff(slotBudget))
	a.stur(25, 24, slotOff(slotIRQ))
	for _, g := range memRegs {
		a.ldrX(rT0, 21, 8*uint32(g))
		a.stur(rT0, 24, slotOff(memSlot(gmap[g])))
	}
	a.ldrX(rT0, 21, RegTPIDR)
	a.stur(rT0, 24, slotOff(slotTPIDR))
	for k := range 4 {
		a.ldrX(rT0, 21, RegP+8*uint32(k))
		a.stur(rT0, 24, slotOff(slotPred+k))
	}
	a.emit(0x79400000 | RegFFR/2<<10 | 21<<5 | rT0) // ldrh w16, [x21, #RegFFR]
	a.stur(rT0, 24, slotOff(slotPred+4))
	a.stur(21, 24, slotOff(slotRegs))
	a.emit(0xd34cfc00 | 14<<5 | rT0)  // lsr x16, x14, #12
	a.emit(0xd374cc00 | rT0<<5 | rT0) // lsl x16, x16, #12
	a.stur(rT0, 24, slotOff(slotPage))
	a.stur(rT1, 24, slotOff(slotResume))
	count(off.enters)
	// What the end needs past the code, which keeps none of it.
	a.stpX(19, 20, 31, 88)
	a.stpX(21, 22, 31, 104)
	a.stpX(24, 26, 31, 120)
	a.movReg(0, 24)
	a.emit(0x94000000 | uint32(0-a.pos())&0x3ffffff) // bl the entry
	a.ldpX(19, 20, 31, 88)
	a.ldpX(21, 22, 31, 104)
	a.ldpX(24, 26, 31, 120)

	// The exit it took (exitTable.at), and its pc (pcOf).
	ldr(10, 19, off.code)
	ldr(11, 10, off.exits)
	a.ldrX(11, 11, 0)
	a.ldur(12, 24, slotOff(slotInfo))
	a.emit(0xd34cfc00 | 12<<5 | 13)                  // lsr x13, x12, #12
	a.emit(0xf8607800 | 13<<16 | 11<<5 | 11)         // ldr x11, [x11, x13, lsl #3]
	a.emit(0xd3400000 | 0<<16 | 11<<10 | 12<<5 | 12) // ubfx x12, x12, #0, #12
	a.movConst(13, uint64(off.size))
	a.emit(0x9b000000 | 13<<16 | 11<<10 | 12<<5 | 11)      // madd x11, x12, x13, x11
	a.emit(0x39400000 | uint32(off.kind)<<10 | 11<<5 | 13) // ldrb w13, [x11, #kind]
	ldr(rT0, 11, off.pc)
	a.ldur(rT1, 24, slotOff(slotPage))
	a.emit(0x8b000000 | rT0<<16 | rT1<<5 | 14) // add x14, x17, x16: pc
	a.emit(0x7100001f | xEvent<<10 | 13<<5)    // cmp w13, #xEvent
	event := beq()
	a.emit(0x7100001f | xBudget<<10 | 13<<5) // cmp w13, #xBudget
	later = append(later, bne())
	a.ldur(rT0, 24, slotOff(slotBudget))
	later = append(later, a.cbnz(rT0))
	count(off.slices)
	a.movConst(15, EvBudget)
	done := a.pos()
	a.emit(0x14000000) // b finish
	a.bind(event)
	a.ldrW(15, 11, uint32(off.inst))
	a.emit(0x7100001f | evFault<<10 | 15<<5) // cmp w15, #evFault: fill's
	later = append(later, beq())
	a.emit(0x7100001f | EvSyscall<<10 | 15<<5) // cmp w15, #EvSyscall
	other := bne()
	count(off.events)
	a.bind(other)
	a.bind(done)

	// As Run ends, with syncOut.
	for _, g := range memRegs {
		a.ldur(rT0, 24, slotOff(memSlot(gmap[g])))
		a.strX(rT0, 21, 8*uint32(g))
	}
	a.ldur(rT0, 24, slotOff(slotTPIDR))
	a.strX(rT0, 21, RegTPIDR)
	for k := range 4 {
		a.ldur(rT0, 24, slotOff(slotPred+k))
		a.strX(rT0, 21, RegP+8*uint32(k))
	}
	a.ldur(rT0, 24, slotOff(slotPred+4))
	a.emit(0x79000000 | RegFFR/2<<10 | 21<<5 | rT0) // strh w16, [x21, #RegFFR]
	a.strX(14, 21, RegPC)
	a.ldur(rT0, 24, slotOff(slotBudget))
	a.strX(rT0, 20, CPUBudget)
	a.emit(0xcb000000 | rT0<<16 | 22<<5 | rT1) // sub x17, x22, x16: spent
	a.ldrX(rT0, 20, CPUICount)
	a.emit(0x8b000000 | rT1<<16 | rT0<<5 | rT0) // add x16, x16, x17
	a.strX(rT0, 20, CPUICount)
	a.stpX(rZR, rZR, 20, CPUEvent)
	a.strX(rZR, 20, CPUEvent+16)
	a.strW(15, 20, CPUEvent)
	count(off.native)
	unlock := func() { // the CPU's lock given up, if there is one
		a.emit(0xb4000040 | 26)         // cbz x26, past the store
		a.emit(0x889ffc00 | 26<<5 | 31) // stlr wzr, [x26]
	}
	unlock()
	a.emit(0x2a0f03e0) // mov w0, w15
	a.emit(0xd2800001) // mov x1, #0
	ret := a.pos()
	a.emit(0x14000000) // b the return

	for _, at := range later {
		a.bind(at)
	}
	a.emit(0x52800029) // mov w9, #1
	if off.pending >= 1<<12 {
		panic("a64: Engine.pending out of reach")
	}
	a.emit(0x39000000 | uint32(off.pending)<<10 | 19<<5 | 9) // strb w9, [x19, #pending]
	// The lock stays held for Run.
	a.emit(0xb4000040 | 26)                                    // cbz x26, past the store
	a.emit(0x39000000 | uint32(host.GateHeld)<<10 | 26<<5 | 9) // strb w9, [x26, #held]
	toRun := a.pos()
	a.emit(0x14000000) // b toRun
	for _, at := range out {
		a.bind(at)
	}
	unlock()
	a.bind(held)
	a.emit(0xd5033f5f) // clrex
	a.bind(toRun)
	a.emit(0xd2800021) // mov x1, #1
	a.bind(ret)
	for i := uint32(0); i < 8; i += 2 {
		a.ldpX(19+i, 20+i, 31, int64(16+8*i))
	}
	a.ldrX(27, 31, 80)
	a.emit(0xa8c97bfd) // ldp x29, x30, [sp], #144
	a.emit(0xd65f03c0) // ret
}

// emitClear emits Engine.NativeClear: the exclusive monitor of the address
// space that runs is clear (noPage), with the engine in X8.
func emitClear(a *asm) {
	var e Engine
	var st state
	tables, at := int64(unsafe.Offsetof(e.tables)), int64(unsafe.Offsetof(tables{}.st))
	excl := int64(unsafe.Offsetof(st.tlb)) + slotOff(slotExcl)
	if tables >= 1<<15 || at >= 1<<15 || excl < 0 || excl >= 1<<15 {
		panic("a64: the exclusive monitor out of reach")
	}
	a.ldrX(9, 8, uint32(tables))
	a.ldrX(9, 9, uint32(at))
	a.emit(0x92800000 | 10) // movn x10, #0: noPage
	a.strX(10, 9, uint32(excl))
	a.emit(0xd2800001) // mov x1, #0
	a.emit(0xd65f03c0) // ret
}
