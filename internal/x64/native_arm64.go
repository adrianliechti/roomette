package x64

import (
	"unsafe"

	"github.com/adrianliechti/roomette/internal/host"
)

// emitNative emits the engine's way in for the kernel's compiled code
// (CPU.Native), with the entry stub at word 0 of a: what Run does for a
// block that the jump cache has, as far as a SYSCALL that a block's exit
// leads to (exitDesc.syscall) or the end of the budget, where nothing needs
// Go. It gets the CPU and the registers in X0 and X1, as the kernel's
// addresses, and the engine in X8. Anything that Run would do otherwise it
// leaves to Run: before translated code ran, with X1 one and nothing
// changed; after, at the exit that Run is to take, with X1 one and the
// engine's pending set. Else it returns the event in X0 and zero in X1.
//
// On a CPU of several it runs with the CPU's lock (SetGate), which it gives
// up again before it returns, but for an exit that Run is to take: then the
// gate's Held says that the lock is still held. It fences the code it runs
// as Run does, where the CPU's ordering asks for it (ordering.steps).
//
// It keeps the registers that the kernel's code does, from X19 to X29, and
// runs on the kernel's stack, 144 bytes of it.
func emitNative(a *asm) {
	var e engine
	var c CPU
	var code Code
	var st state
	var r registers
	var d exitDesc
	stats := int(unsafe.Offsetof(e.stats))
	off := struct {
		cpu, tables, code, seen, base, pgd, pending, gate, enters, syscalls, native int
		ram, isa, shared, steps, instructions                                       int
		resets, chunks, st, jc                                                      int
		compat, mxcsr, flags, xcr0, rip, fs, gs                                     int
		kind, refund, pc, syscall, carry, size                                      int
	}{
		cpu: int(unsafe.Offsetof(e.c)), tables: int(unsafe.Offsetof(e.tables)), code: int(unsafe.Offsetof(e.Code)),
		seen: int(unsafe.Offsetof(e.seen)), base: int(unsafe.Offsetof(e.base)), pgd: int(unsafe.Offsetof(e.pgd)),
		pending: int(unsafe.Offsetof(e.pending)), gate: int(unsafe.Offsetof(e.gate)),
		enters: stats + int(unsafe.Offsetof(e.stats.Enters)), syscalls: stats + int(unsafe.Offsetof(e.stats.Syscalls)),
		native: stats + int(unsafe.Offsetof(e.stats.Native)),
		ram:    int(unsafe.Offsetof(c.ram)), isa: int(unsafe.Offsetof(c.isa)), shared: int(unsafe.Offsetof(c.shared)),
		steps:        int(unsafe.Offsetof(c.order)) + int(unsafe.Offsetof(c.order.steps)),
		instructions: int(unsafe.Offsetof(c.NativeInstructions)),
		resets:       int(unsafe.Offsetof(code.resets)), chunks: int(unsafe.Offsetof(code.exits)) + int(unsafe.Offsetof(code.exits.chunks)),
		st: int(unsafe.Offsetof(tables{}.st)), jc: int(unsafe.Offsetof(st.jc)),
		compat: int(unsafe.Offsetof(r.compat)), mxcsr: int(unsafe.Offsetof(r.mxcsr)), flags: int(unsafe.Offsetof(r.flags)),
		xcr0: int(unsafe.Offsetof(r.xcr0)), rip: int(unsafe.Offsetof(r.rip)), fs: int(unsafe.Offsetof(r.fsBase)), gs: int(unsafe.Offsetof(r.gsBase)),
		kind: int(unsafe.Offsetof(d.kind)), refund: int(unsafe.Offsetof(d.refund)), pc: int(unsafe.Offsetof(d.pc)),
		syscall: int(unsafe.Offsetof(d.syscall)), carry: int(unsafe.Offsetof(d.carry)), size: int(unsafe.Sizeof(d)),
	}
	const scratch = 16 // X16, for offsets that a load does not reach

	// Loads and stores of eight bytes at any offset.
	mem := func(load bool, rt, rn uint32, o int) {
		if o >= 0 && o%8 == 0 && o < 8<<12 {
			if load {
				a.load(8, rt, rn, o)
			} else {
				a.store(8, rt, rn, o)
			}
			return
		}
		a.movImm(scratch, uint64(o))
		if load {
			a.loadx(8, rt, rn, scratch)
		} else {
			a.storex(8, rt, rn, scratch)
		}
	}
	ldr := func(rt, rn uint32, o int) { mem(true, rt, rn, o) }
	str := func(rt, rn uint32, o int) { mem(false, rt, rn, o) }
	ldrb := func(rt, rn uint32, o int) {
		if o < 1<<12 {
			a.load(1, rt, rn, o)
			return
		}
		a.movImm(scratch, uint64(o))
		a.loadx(1, rt, rn, scratch)
	}
	cmp := func(n, m uint32) { a.rrr(opSUBS, true, zr, n, m) }
	slot := func(s int) int { return 8 * s }
	count := func(o int) { // a counter of the engine's, in X19
		ldr(17, 19, o)
		a.addImm(true, 17, 17, 1, scratch)
		str(17, 19, o)
	}
	var out, later []int // to leave to Run before and after the code ran

	a.emit(0xa9b77bfd) // stp x29, x30, [sp, #-144]!
	a.emit(0x910003fd) // mov x29, sp
	for i := uint32(0); i < 8; i += 2 {
		a.pair(false, 19+i, 20+i, 31, int(16+8*i))
	}
	a.store(8, 27, 31, 80)

	// The CPU's lock, in X27 while there is one, and what may not wait
	// until Go has it: asks, and a CPU that waits to run alone.
	a.mov(true, 19, 8)
	ldr(27, 19, off.gate)
	ungated := a.cbz(true, 27)
	lock := a.pos()
	a.emit(0x885ffc00 | 27<<5 | 10) // ldaxr w10, [x27]
	held := a.cbnz(false, 10)
	a.movImm(11, 1)
	a.emit(0x88007c00 | 12<<16 | 27<<5 | 11) // stxr w12, w11, [x27]
	a.to(a.cbnz(false, 12), lock)
	a.load(4, 10, 27, int(host.GateAsked))
	out = append(out, a.cbnz(false, 10))
	ldr(10, 27, int(host.GateAlone))
	a.load(4, 10, 10, 0)
	out = append(out, a.cbnz(false, 10))
	a.bind(ungated)

	// What Run checks first, with nothing changed. X19 has the engine, X24
	// the CPU, X9 where the guest's memory starts, X20 the kernel's state
	// of the CPU and X21 the registers.
	ldr(24, 19, off.cpu)
	ldr(9, 24, off.ram)
	a.rrr(opADD, true, 20, 9, 0)
	a.rrr(opADD, true, 21, 9, 1)
	ldrb(10, 24, off.shared)
	shared := a.cbnz(false, 10)
	ungated = a.b()
	a.bind(shared)
	out = append(out, a.cbz(true, 27)) // no CPU of several without its lock
	a.bind(ungated)
	ldr(10, 24, off.isa)
	a.movImm(11, SupportedISA)
	cmp(10, 11)
	out = append(out, a.bcond(cNE))
	ldr(10, 19, off.tables)
	out = append(out, a.cbz(true, 10))
	ldr(23, 10, off.st)
	ldr(11, 19, off.code)
	ldr(12, 19, off.seen)
	ldr(13, 11, off.resets)
	cmp(12, 13)
	out = append(out, a.bcond(cNE))
	a.pair(true, 12, 13, 20, 0) // the address space
	ldr(14, 19, off.base)
	cmp(12, 14)
	out = append(out, a.bcond(cNE))
	ldr(14, 19, off.pgd)
	cmp(13, 14)
	out = append(out, a.bcond(cNE))
	// A budget that a block may not have all of is the interpreter's.
	ldr(22, 20, 24)
	a.addsImm(true, true, zr, 22, maxBlock) // cmp x22, #maxBlock
	out = append(out, a.bcond(cLO))
	a.lsr(true, 10, 22, 62)
	out = append(out, a.cbnz(true, 10))
	// An interrupt that is pending comes first. With none, slotIRQ points
	// at slotNone, which stays zero.
	a.addImm(true, 25, 23, int64(slot(slotNone)), scratch)
	ldr(10, 20, 16)
	noIRQ := a.cbz(true, 10)
	a.rrr(opADD, true, 25, 9, 10)
	a.load(4, 11, 25, 0)
	out = append(out, a.cbnz(false, 11))
	a.bind(noIRQ)
	// usable and hostUsable: every exception of SSE masked, denormals
	// neither taken for zero nor flushed to it, no single stepping,
	// strings that go forwards, and XCR0 as the ISA needs it.
	a.load(4, 10, 21, off.compat)
	out = append(out, a.cbnz(false, 10))
	a.load(4, 10, 21, off.mxcsr)
	a.logic(opANDi, opAND, false, 11, 10, 0x1f80|1<<15|1<<6, scratch)
	a.movImm(13, 0x1f80)
	a.rrr(opSUBS, false, zr, 11, 13)
	out = append(out, a.bcond(cNE))
	ldr(12, 21, off.flags)
	a.logic(opANDi, opAND, true, 11, 12, 0x100|DF, scratch)
	out = append(out, a.cbnz(true, 11))
	xcr0 := uint64(0)
	if SupportedISA&isaAVX != 0 {
		xcr0 = 6
	}
	if SupportedISA&isaAVX512F != 0 {
		xcr0 = 0xe6
	}
	if xcr0 != 0 {
		ldr(13, 21, off.xcr0)
		a.logic(opANDi, opAND, true, 13, 13, xcr0, scratch)
		a.movImm(11, xcr0)
		cmp(13, 11)
		out = append(out, a.bcond(cNE))
	}
	// The block at rip, from the jump cache (jcIndex).
	ldr(14, 21, off.rip)
	a.ror(true, 15, 14, jcBits)
	a.rrr(opADD, true, 15, 15, 14)
	a.ubfx(true, 15, 15, 0, jcBits)
	a.rrs(opADD, true, 15, 23, 15, 4)
	a.addImm(true, 15, 15, int64(off.jc), scratch)
	a.pair(true, 16, 17, 15, 0) // neg, host
	a.rrr(opADD, true, 16, 16, 14)
	out = append(out, a.cbnz(true, 16))
	out = append(out, a.cbz(true, 17))

	// As run sets the state up, with load.
	str(22, 23, slot(slotBudget))
	str(21, 23, slot(slotRegs))
	str(25, 23, slot(slotIRQ))
	ldr(10, 21, off.fs)
	str(10, 23, slot(slotFS))
	ldr(10, 21, off.gs)
	str(10, 23, slot(slotGS))
	// The flags in X12: N is SF, Z is ZF, C is CF inverted and V is OF.
	a.logic(opANDi, opAND, true, 10, 12, SF|ZF, scratch)
	a.lsl(true, 10, 10, 24)
	a.emit(0xaa2003e0 | 12<<16 | 11) // mvn x11, x12
	a.logic(opANDi, opAND, true, 11, 11, CF, scratch)
	a.rrs(opORR, true, 10, 10, 11, 29)
	a.logic(opANDi, opAND, true, 11, 12, OF, scratch)
	a.rrs(opORR, true, 10, 10, 11, 17)
	str(10, 23, slot(slotNZCV))
	a.ubfx(true, 11, 12, 2, 1) // PF
	a.logic(opEORi, opEOR, true, 11, 11, 1, scratch)
	str(11, 23, slot(slotPF))
	a.logic(opANDi, opAND, true, 13, 12, AF, scratch)
	a.rrr(opEOR, true, 13, 13, 11)
	str(13, 23, slot(slotAF))
	// The rounding of MXCSR, in X10's low half, as FPCR has it.
	a.load(4, 10, 21, off.mxcsr)
	a.ubfx(false, 11, 10, 13, 1)
	a.ubfx(false, 13, 10, 14, 1)
	a.lsl(true, 11, 11, 23)
	a.rrs(opORR, true, 11, 11, 13, 22)
	if hostAFP {
		a.logic(opORRi, opORR, true, 11, 11, 1<<1|1<<2, scratch) // AH and NEP
	}
	str(11, 23, slot(slotFP))
	str(zr, 23, slot(slotFPSR))
	str(zr, 23, slot(slotFPOn))
	str(14, 23, slot(slotA))
	str(17, 23, slot(slotResume))
	count(off.enters)
	// What the end needs past the code, which keeps none of it.
	a.pair(false, 19, 20, 31, 88)
	a.pair(false, 21, 22, 31, 104)
	a.pair(false, 23, 24, 31, 120)
	a.store(8, 27, 31, 136)
	fence := func() { // what the kernel's code did before the guest's, and back
		ldrb(10, 24, off.steps)
		a.to(a.cbz(false, 10), a.pos()+1) // past the next instruction
		a.emit(0xd5033bbf)                // dmb ish
	}
	fence()
	a.mov(true, 0, 23)
	a.emit(0x94000000 | uint32(0-a.pos())&0x3ffffff) // bl the entry
	a.pair(true, 19, 20, 31, 88)
	a.pair(true, 21, 22, 31, 104)
	a.pair(true, 23, 24, 31, 120)
	a.load(8, 27, 31, 136)
	fence()

	// The exit it took (exitTable.at) in X11, its pc (pcOf) in X14, and the
	// budget that it left in X26.
	ldr(10, 19, off.code)
	ldr(11, 10, off.chunks)
	ldr(11, 11, 0)
	ldr(12, 23, slot(slotInfo))
	a.lsr(true, 13, 12, 12)
	a.emit(0xf8607800 | 13<<16 | 11<<5 | 11) // ldr x11, [x11, x13, lsl #3]
	a.ubfx(true, 12, 12, 0, 12)
	a.movImm(13, uint64(off.size))
	a.emit(0x9b000000 | 13<<16 | 11<<10 | 12<<5 | 11) // madd x11, x12, x13, x11
	ldrb(13, 11, off.kind)
	ldr(14, 11, off.pc)
	ldr(15, 23, slot(slotPage))
	a.rrr(opADD, true, 14, 14, 15)
	ldr(26, 23, slot(slotBudget))
	a.addsImm(false, true, zr, 13, xStep) // cmp w13, #xStep
	step := a.bcond(cEQ)
	a.addsImm(false, true, zr, 13, xBudget) // cmp w13, #xBudget
	later = append(later, a.bcond(cNE))
	later = append(later, a.cbnz(true, 26))
	a.movImm(15, EvBudget)
	budget := a.b()
	a.bind(step)
	ldrb(10, 11, off.syscall)
	later = append(later, a.cbz(false, 10))
	ldr(10, 11, off.refund)
	a.rrr(opADD, true, 26, 26, 10)
	later = append(later, a.cbz(true, 26))
	a.addImm(true, 26, 26, -1, scratch)
	a.movImm(15, syscall)
	a.bind(budget)
	// An interrupt that came meanwhile is Run's to take first.
	ldr(9, 24, off.ram)
	ldr(10, 20, 16)
	none := a.cbz(true, 10)
	a.loadx(4, 10, 9, 10)
	later = append(later, a.cbnz(false, 10))
	a.bind(none)

	// As run ends, with save: the flags from the host's, PF's and AF's, in
	// X12.
	ldr(10, 23, slot(slotNZCV))
	a.emit(0xaa2003e0 | 10<<16 | 12) // mvn x12, x10
	a.ubfx(true, 12, 12, 29, 1)
	ldrb(13, 11, off.carry)
	a.rrr(opEOR, true, 12, 12, 13)
	a.lsr(true, 13, 10, 24)
	a.logic(opANDi, opAND, true, 13, 13, SF|ZF, scratch)
	a.rrr(opORR, true, 12, 12, 13)
	a.lsr(true, 13, 10, 17)
	a.logic(opANDi, opAND, true, 13, 13, OF, scratch)
	a.rrr(opORR, true, 12, 12, 13)
	ldr(13, 23, slot(slotPF))
	ldr(17, 23, slot(slotAF))
	a.rrr(opEOR, true, 17, 17, 13)
	a.logic(opANDi, opAND, true, 17, 17, AF, scratch)
	a.rrr(opORR, true, 12, 12, 17)
	// PF if the low byte of slotPF has an even number of ones.
	a.ubfx(true, 13, 13, 0, 8)
	a.rrsr(opEOR, true, 13, 13, 13, 1, 4)
	a.rrsr(opEOR, true, 13, 13, 13, 1, 2)
	a.rrsr(opEOR, true, 13, 13, 13, 1, 1)
	a.emit(0xaa2003e0 | 13<<16 | 13) // mvn x13, x13
	a.logic(opANDi, opAND, true, 13, 13, 1, scratch)
	a.rrs(opORR, true, 12, 12, 13, 2)
	ldr(10, 21, off.flags)
	a.movImm(13, ArithmeticFlags)
	a.emit(0x8a200000 | 13<<16 | 10<<5 | 10) // bic x10, x10, x13
	a.rrr(opORR, true, 10, 10, 12)
	str(10, 21, off.flags)
	// The exceptions that the host raised, as MXCSR has them.
	a.load(4, 12, 23, slot(slotFPSR))
	noFP := a.cbz(false, 12)
	a.logic(opANDi, opAND, false, 13, 12, 1, scratch)
	a.lsr(false, 17, 12, 6)
	a.logic(opANDi, opAND, false, 17, 17, 2, scratch)
	a.rrr(opORR, false, 13, 13, 17)
	a.lsl(false, 17, 12, 1)
	a.logic(opANDi, opAND, false, 17, 17, 0x3c, scratch)
	a.rrr(opORR, false, 13, 13, 17)
	a.load(4, 12, 21, off.mxcsr)
	a.rrr(opORR, false, 12, 12, 13)
	a.store(4, 12, 21, off.mxcsr)
	a.bind(noFP)
	// What step does for a SYSCALL (execute.go): RCX has where it returns
	// to and R11 the flags.
	a.addsImm(false, true, zr, 15, syscall) // cmp w15, #syscall
	notCall := a.bcond(cNE)
	a.addImm(true, 14, 14, 2, scratch)
	a.store(8, 14, 21, frameGPR+8*1)
	a.store(8, 10, 21, frameGPR+8*11)
	count(off.syscalls)
	a.bind(notCall)
	str(14, 21, off.rip)
	// The budget and the count of retired instructions, in the kernel's
	// state of the CPU, and the event.
	a.store(8, 26, 20, 24)
	a.rrr(opSUB, true, 17, 22, 26)
	a.load(8, 10, 20, 32)
	a.rrr(opADD, true, 10, 10, 17)
	a.store(8, 10, 20, 32)
	ldr(10, 24, off.instructions)
	a.rrr(opADD, true, 10, 10, 17)
	str(10, 24, off.instructions)
	a.store(4, 15, 20, 40)
	a.store(4, zr, 20, 44)
	a.pair(false, zr, zr, 20, 48)
	count(off.native)
	unlock := func() { // the CPU's lock given up, if there is one
		a.to(a.cbz(true, 27), a.pos()+1) // past the next instruction
		a.emit(0x889ffc00 | 27<<5 | zr)  // stlr wzr, [x27]
	}
	unlock()
	a.mov(false, 0, 15)
	a.movImm(1, 0)
	ret := a.b()

	for _, at := range later {
		a.bind(at)
	}
	a.movImm(10, 1)
	a.movImm(scratch, uint64(off.pending))
	a.storex(1, 10, 19, scratch)
	// The lock stays held for Run.
	a.to(a.cbz(true, 27), a.pos()+1) // past the next instruction
	a.store(1, 10, 27, int(host.GateHeld))
	toRun := a.b()
	for _, at := range out {
		a.bind(at)
	}
	unlock()
	a.bind(held)
	a.emit(0xd5033f5f) // clrex
	a.bind(toRun)
	a.movImm(1, 1)
	a.bind(ret)
	for i := uint32(0); i < 8; i += 2 {
		a.pair(true, 19+i, 20+i, 31, int(16+8*i))
	}
	a.load(8, 27, 31, 80)
	a.emit(0xa8c97bfd) // ldp x29, x30, [sp], #144
	a.emit(0xd65f03c0) // ret
}
