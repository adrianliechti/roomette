package x64

import (
	"unsafe"

	"github.com/adrianliechti/roomette/internal/host"
)

// emitNative emits the engine's way in for the kernel's compiled code
// (CPU.Native), with the entry stub at enter: what Run does for a block that
// the jump cache has, as far as a SYSCALL that a block's exit leads to
// (exitDesc.syscall), where nothing needs Go. It gets the CPU and the
// registers in RDI and RSI, as the kernel's addresses, and the engine in RAX.
// Anything that Run would do otherwise it leaves to Run: before translated
// code ran, with RDX one and nothing changed; after, at the exit that Run is
// to take, with RDX one and the engine's pending set. Else it returns the
// event in RAX and zero in RDX.
//
// On a CPU of several it runs with the CPU's lock (SetGate), which it gives
// up again before it returns, but for an exit that Run is to take: then the
// gate's Held says that the lock is still held.
//
// It keeps RBX, RBP, R8, R9 and R12 to R15, and runs on the kernel's stack.
func (a *asm) emitNative(enter int, faulting bool) {
	var e engine
	var c CPU
	var code Code
	var st state
	var r registers
	var d exitDesc
	const (
		eng, gate, cpu, state, regs, given = hRBX, hRBP, 12, 8, 9, 15
		pc                                 = hA
		ram                                = 10
	)
	at := func(base uint8, o uintptr) opnd { return xm(base, int32(o)) }
	sl := func(s int) opnd { return slot(s) }
	frame := func(o uintptr) opnd { return at(regs, o) }
	var out, later []int // to leave to Run before and after the code ran
	cmpByte := func(m opnd, v byte) { a.ins(0, false, 7, m, 0x80); a.raw(v) }
	test := func(w bool, r uint8) { a.ins(0, w, r, xr(r), 0x85) }
	count := func(o uintptr) { a.aluImm(aluAdd, true, at(eng, o), 1) }
	stats := unsafe.Offsetof(e.stats)
	kept := []uint8{hRBX, hRBP, 8, 9, 12, 13, 14, 15}
	push := func(r uint8) {
		if r >= 8 {
			a.raw(0x41)
		}
		a.raw(0x50 | r&7)
	}
	pop := func(r uint8) {
		if r >= 8 {
			a.raw(0x41)
		}
		a.raw(0x58 | r&7)
	}

	if hostYMM() && !hostZMM() && SupportedISA&isaAVX512F != 0 && !lowZMM() {
		// hostUsable has to look at the registers: all runs are Run's.
		a.movImm32(hRDX, 1)
		a.raw(0xc3)
		return
	}
	for _, r := range kept {
		push(r)
	}
	a.mov(true, eng, xr(hRAX))

	// The CPU's lock, and what may not wait until Go has it: asks, and a CPU
	// that waits to run alone.
	a.mov(true, gate, at(eng, unsafe.Offsetof(e.gate)))
	test(true, gate)
	ungated := a.jcc(ccE)
	a.movImm32(hRAX, 0)
	a.movImm32(hRCX, 1)
	a.raw(0xf0) // lock cmpxchg [gate], ecx
	a.ins(0, false, hRCX, at(gate, host.GateWord), 0x0f, 0xb1)
	held := a.jcc(ccNE)
	cmpByte(at(gate, host.GateAsked), 0)
	out = append(out, a.jcc(ccNE))
	a.mov(true, hRAX, at(gate, host.GateAlone))
	a.aluImm(aluCmp, false, xm(hRAX, 0), 0)
	out = append(out, a.jcc(ccNE))
	a.bind(ungated)

	// What Run checks first, with nothing changed.
	a.mov(true, cpu, at(eng, unsafe.Offsetof(e.c)))
	a.mov(true, ram, at(cpu, unsafe.Offsetof(c.ram)))
	a.lea(true, state, xmi(ram, hRDI, 0, 0))
	a.lea(true, regs, xmi(ram, hRSI, 0, 0))
	cmpByte(at(cpu, unsafe.Offsetof(c.shared)), 0)
	alone := a.jcc(ccE)
	test(true, gate)
	out = append(out, a.jcc(ccE)) // no CPU of several without its lock
	a.bind(alone)
	a.aluImm(aluCmp, true, at(cpu, unsafe.Offsetof(c.isa)), int32(SupportedISA))
	out = append(out, a.jcc(ccNE))
	a.mov(true, hRAX, at(eng, unsafe.Offsetof(e.tables)))
	test(true, hRAX)
	out = append(out, a.jcc(ccE))
	a.mov(true, hSt, at(hRAX, unsafe.Offsetof(tables{}.st)))
	a.mov(true, hRCX, at(eng, unsafe.Offsetof(e.Code)))
	a.mov(true, hRDX, at(eng, unsafe.Offsetof(e.seen)))
	a.alu(aluCmp, true, hRDX, at(hRCX, unsafe.Offsetof(code.resets)))
	out = append(out, a.jcc(ccNE))
	a.mov(true, hRAX, xm(state, 0)) // the address space
	a.alu(aluCmp, true, hRAX, at(eng, unsafe.Offsetof(e.base)))
	out = append(out, a.jcc(ccNE))
	a.mov(true, hRAX, xm(state, 8))
	a.alu(aluCmp, true, hRAX, at(eng, unsafe.Offsetof(e.pgd)))
	out = append(out, a.jcc(ccNE))
	// A budget that a block may not have all of is the interpreter's.
	a.mov(true, given, xm(state, 24))
	a.lea(true, hRAX, xm(given, -maxBlock))
	a.shr(true, hRAX, 62)
	out = append(out, a.jcc(ccNE))
	// An interrupt that is pending comes first. With none, slotIRQ points at
	// slotNone, which stays zero.
	a.lea(true, hRDX, sl(slotNone))
	a.mov(true, hRCX, xm(state, 16))
	test(true, hRCX)
	noIRQ := a.jcc(ccE)
	a.lea(true, hRDX, xmi(ram, hRCX, 0, 0))
	a.aluImm(aluCmp, false, xm(hRDX, 0), 0)
	out = append(out, a.jcc(ccNE))
	a.bind(noIRQ)
	// usable and hostUsable.
	a.aluImm(aluCmp, false, frame(unsafe.Offsetof(r.compat)), 0)
	out = append(out, a.jcc(ccNE))
	a.mov(false, hRSI, frame(unsafe.Offsetof(r.mxcsr)))
	a.mov(false, hRAX, xr(hRSI))
	a.aluImm(aluAnd, false, xr(hRAX), 0x1f80)
	a.aluImm(aluCmp, false, xr(hRAX), 0x1f80)
	out = append(out, a.jcc(ccNE))
	a.mov(true, hRDI, frame(unsafe.Offsetof(r.flags)))
	a.testImm(hRDI, 0x100|DF)
	out = append(out, a.jcc(ccNE))
	xcr0 := int32(0)
	if SupportedISA&isaAVX != 0 {
		xcr0 = 6
	}
	if lowZMM() {
		xcr0 = 0xe6
	}
	if xcr0 != 0 {
		a.mov(true, hRAX, frame(unsafe.Offsetof(r.xcr0)))
		a.aluImm(aluAnd, false, xr(hRAX), xcr0)
		a.aluImm(aluCmp, false, xr(hRAX), xcr0)
		out = append(out, a.jcc(ccNE))
	}
	// The block at rip, from the jump cache (jcIndex).
	a.mov(true, pc, frame(unsafe.Offsetof(r.rip)))
	a.mov(true, hRAX, xr(pc))
	a.shr(true, hRAX, jcSkip)
	a.aluImm(aluAnd, false, xr(hRAX), jcSize-1)
	a.ins(0, true, 4, xr(hRAX), 0xc1) // shl rax, 4
	a.raw(4)
	a.mov(true, hRCX, xmi(hSt, hRAX, 0, jcOff))
	a.alu(aluAdd, true, hRCX, xr(pc))
	out = append(out, a.jcc(ccNE))
	a.mov(true, hRAX, xmi(hSt, hRAX, 0, jcOff+8))
	test(true, hRAX)
	out = append(out, a.jcc(ccE))

	// As run sets the state up, with give and load.
	a.movTo(true, sl(slotResume), hRAX)
	a.movTo(true, sl(slotA), pc)
	a.movTo(true, sl(slotIRQ), hRDX)
	a.movTo(true, sl(slotRegs), regs)
	a.movImm(true, sl(slotJcMask), (jcSize-1)<<4)
	a.movImm(true, sl(slotTlbMask), (tlbSize-1)<<12)
	a.movImm(true, sl(slotPageMask), -1<<12)
	if faulting {
		a.mov(true, hRAX, at(eng, unsafe.Offsetof(e.budgetBase)))
		a.movTo(true, sl(slotBase), hRAX)
		a.movImm32(hRAX, budgetRoom)
		a.alu(aluCmp, true, given, xr(hRAX))
		a.cmov(ccA, given, xr(hRAX))
	}
	a.movTo(true, sl(slotBudget), given)
	a.mov(true, hRAX, frame(unsafe.Offsetof(r.fsBase)))
	a.movTo(true, sl(slotFS), hRAX)
	a.mov(true, hRAX, frame(unsafe.Offsetof(r.gsBase)))
	a.movTo(true, sl(slotGS), hRAX)
	a.mov(false, hRAX, xr(hRDI))
	a.aluImm(aluAnd, false, xr(hRAX), 0xd5)
	a.aluImm(aluOr, false, xr(hRAX), 2)
	a.ins(0, false, 4, xr(hRAX), 0xc1) // shl eax, 8
	a.raw(8)
	a.shr(false, hRDI, 11)
	a.aluImm(aluAnd, false, xr(hRDI), 1)
	a.alu(aluOr, false, hRAX, xr(hRDI))
	a.movTo(true, sl(slotFlags), hRAX)
	a.movzx16(hRSI, xr(hRSI))
	a.movTo(true, sl(slotMX), hRSI) // every exception masked, as checked
	n := slotHome
	for g, h := range home {
		if h == homed {
			a.mov(true, hRAX, xm(regs, frameGPR+8*int32(g)))
			a.movTo(true, sl(n), hRAX)
			n++
		}
	}
	if lowZMM() {
		for i := range 8 {
			a.mov(true, hRAX, xm(regs, frameK+8*int32(i)))
			a.movTo(true, sl(slotK+i), hRAX)
		}
		a.movImm(true, sl(slotUpperSet), 0)
	}
	count(stats + unsafe.Offsetof(e.stats.Enters))

	// The code keeps the stack pointer alone.
	saved := []uint8{eng, gate, cpu, state, regs, hSt, given}
	for _, r := range saved {
		push(r)
	}
	a.mov(true, hRDI, xr(hSt))
	a.raw(0xe8) // call the entry
	a.imm32(int32(enter - len(a.b) - 4))
	for i := range saved {
		pop(saved[len(saved)-1-i])
	}

	// The exit it took (exitTable.at), in RCX. Only a SYSCALL with the
	// guest's flags in the host's is done here. That of a fault, which has
	// no exit of its own, is Run's too.
	a.mov(false, hRAX, sl(slotInfo))
	a.aluImm(aluCmp, false, xr(hRAX), faultInfo)
	later = append(later, a.jcc(ccE))
	a.mov(true, hRDX, at(eng, unsafe.Offsetof(e.Code)))
	a.mov(true, hRDX, at(hRDX, unsafe.Offsetof(code.exits)+unsafe.Offsetof(code.exits.chunks)))
	a.mov(true, hRDX, xm(hRDX, 0))
	a.mov(false, hRCX, xr(hRAX))
	a.shr(false, hRCX, 12)
	a.mov(true, hRDX, xmi(hRDX, hRCX, 3, 0))
	a.aluImm(aluAnd, false, xr(hRAX), exitChunk-1)
	a.ins(0, false, hRAX, xr(hRAX), 0x69) // imul eax, eax, size
	a.imm32(int32(unsafe.Sizeof(d)))
	a.lea(true, hRCX, xmi(hRDX, hRAX, 0, 0))
	cmpByte(at(hRCX, unsafe.Offsetof(d.kind)), xStep)
	later = append(later, a.jcc(ccNE))
	cmpByte(at(hRCX, unsafe.Offsetof(d.syscall)), 0)
	later = append(later, a.jcc(ccE))
	cmpByte(at(hRCX, unsafe.Offsetof(d.kept)), 0)
	later = append(later, a.jcc(ccNE))
	a.mov(true, hRDX, sl(slotBudget)) // what is left, in RDX
	a.alu(aluAdd, true, hRDX, at(hRCX, unsafe.Offsetof(d.refund)))
	test(true, hRDX)
	later = append(later, a.jcc(ccE))
	// An interrupt that came meanwhile is Run's to take first.
	a.mov(true, hRAX, sl(slotIRQ))
	a.aluImm(aluCmp, false, xm(hRAX, 0), 0)
	later = append(later, a.jcc(ccNE))

	// As run ends for a SYSCALL, with save: RCX has where it returns to and
	// R11 the flags.
	a.alu(aluSub, true, given, xr(hRDX))
	a.aluImm(aluAdd, true, xr(given), 1) // the instructions spent
	a.mov(true, pc, sl(slotPage))
	a.alu(aluAdd, true, pc, at(hRCX, unsafe.Offsetof(d.pc)))
	a.aluImm(aluAdd, true, xr(pc), 2)
	a.movTo(true, frame(unsafe.Offsetof(r.rip)), pc)
	n = slotHome
	for g, h := range home {
		if h == homed {
			a.mov(true, hRAX, sl(n))
			a.movTo(true, xm(regs, frameGPR+8*int32(g)), hRAX)
			n++
		}
	}
	a.movTo(true, xm(regs, frameGPR+8*1), pc)
	a.mov(false, hRAX, sl(slotFlags))
	a.mov(false, hRCX, xr(hRAX))
	a.shr(false, hRCX, 8)
	a.aluImm(aluAnd, false, xr(hRCX), 0xd5)
	a.aluImm(aluAnd, false, xr(hRAX), 1)
	a.ins(0, false, 4, xr(hRAX), 0xc1) // shl eax, 11
	a.raw(11)
	a.alu(aluOr, false, hRCX, xr(hRAX))
	a.mov(true, hRAX, frame(unsafe.Offsetof(r.flags)))
	a.aluImm(aluAnd, true, xr(hRAX), ^int32(ArithmeticFlags))
	a.alu(aluOr, true, hRAX, xr(hRCX))
	a.movTo(true, frame(unsafe.Offsetof(r.flags)), hRAX)
	a.movTo(true, xm(regs, frameGPR+8*11), hRAX)
	a.movzx16(hRCX, sl(slotMX))
	a.mov(false, hRAX, frame(unsafe.Offsetof(r.mxcsr)))
	a.aluImm(aluAnd, false, xr(hRAX), -1<<16)
	a.alu(aluOr, false, hRAX, xr(hRCX))
	a.movTo(false, frame(unsafe.Offsetof(r.mxcsr)), hRAX)
	if lowZMM() {
		for i := range 8 {
			a.mov(true, hRAX, sl(slotK+i))
			a.movTo(true, xm(regs, frameK+8*int32(i)), hRAX)
		}
	}
	// The budget and the count of retired instructions, in the kernel's
	// state of the CPU, and the event.
	a.ins(0, true, given, xm(state, 24), 0x29) // sub [left], given
	a.ins(0, true, given, xm(state, 32), 0x01) // add [count], given
	a.ins(0, true, given, at(cpu, unsafe.Offsetof(c.NativeInstructions)), 0x01)
	a.movImm(true, xm(state, 40), syscall) // and no access
	a.movImm(true, xm(state, 48), 0)
	a.movImm(true, xm(state, 56), 0)
	count(stats + unsafe.Offsetof(e.stats.Syscalls))
	count(stats + unsafe.Offsetof(e.stats.Native))
	unlock := func() { // the CPU's lock given up, if there is one
		test(true, gate)
		none := a.jcc(ccE)
		a.movImm(false, at(gate, host.GateWord), 0)
		a.bind(none)
	}
	unlock()
	a.movImm32(hRAX, syscall)
	a.movImm32(hRDX, 0)
	ret := a.jmp()

	for _, at := range later {
		a.bind(at)
	}
	a.ins(0, false, 0, at(eng, unsafe.Offsetof(e.pending)), 0xc6)
	a.raw(1)
	test(true, gate)
	noGate := a.jcc(ccE)
	a.ins(0, false, 0, at(gate, host.GateHeld), 0xc6) // still held, for Run
	a.raw(1)
	a.bind(noGate)
	toRun := a.jmp()
	for _, at := range out {
		a.bind(at)
	}
	unlock()
	a.bind(held)
	a.bind(toRun)
	a.movImm32(hRDX, 1)
	a.bind(ret)
	for i := range kept {
		pop(kept[len(kept)-1-i])
	}
	a.raw(0xc3)
	_ = st
}
