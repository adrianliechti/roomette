//go:build arm64 || amd64

package a64

import (
	"bytes"
	"encoding/binary"
	"runtime"
	"runtime/debug"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"
)

// A machine is a guest without a kernel: memory, page tables, one struct
// kw_cpu and one struct kw_regs.
type machine struct {
	t       testing.TB
	ram     []byte
	e       *Engine
	next    uint64       // next free physical page
	stepped int          // instructions that step ran in the engine's place
	ref     *Interpreter // for TestNative
}

const (
	testCPU  = 0x1000
	testRegs = 0x2000
	testPGD  = 0x10000
	codeVA   = 0x400000
	dataVA   = 0x800000
	stackVA  = 0x7ff000
)

func newMachine(t testing.TB) *machine {
	m := &machine{t: t, ram: make([]byte, 16<<20), next: testPGD + 0x1000}
	e, err := New(m.ram, 2<<20) // the stubs' segments take some room (Code.layout)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.Close)
	e.Stats.Steps = map[uint32]uint64{}
	m.e = e
	binary.LittleEndian.PutUint64(m.ram[testCPU+cpuPGD:], testPGD)
	m.mapPage(codeVA, pteR|pteX)
	m.mapPage(dataVA, pteR|pteW|pteD)
	m.mapPage(stackVA, pteR|pteW|pteD)
	m.setReg(31, stackVA+0x800)
	return m
}

// mapPage maps a fresh page at va and returns its physical address.
func (m *machine) mapPage(va uint64, flags uint64) uint64 { return m.mapIn(testPGD, va, flags) }

// mapIn maps a new physical page at va in the page tables at pgd.
func (m *machine) mapIn(pgd, va uint64, flags uint64) uint64 {
	table := pgd
	for level := 3; level > 0; level-- {
		at := table + (va>>(12+9*uint(level))&511)*8
		pte := binary.LittleEndian.Uint64(m.ram[at:])
		if pte == 0 {
			pte = m.next>>12<<10 | pteV
			m.next += 0x1000
			binary.LittleEndian.PutUint64(m.ram[at:], pte)
		}
		table = pte >> 10 << 12
	}
	phys := m.next
	m.next += 0x1000
	binary.LittleEndian.PutUint64(m.ram[table+(va>>12&511)*8:], phys>>12<<10|flags|pteV|pteU|pteA)
	return phys
}

// pteAt returns where in memory the table entry of a mapped page is.
func (m *machine) pteAt(va uint64) uint64 {
	table := uint64(testPGD)
	for level := 3; level > 0; level-- {
		table = binary.LittleEndian.Uint64(m.ram[table+(va>>(12+9*uint(level))&511)*8:]) >> 10 << 12
	}
	return table + (va>>12&511)*8
}

func (m *machine) phys(va uint64) uint64 {
	ppn, ok := m.e.Walk(va, pteV)
	if !ok {
		m.t.Fatalf("%#x is not mapped", va)
	}
	return ppn<<12 | va&0xfff
}

func (m *machine) setReg(g int, v uint64) {
	off := 8 * g
	if g == 31 {
		off = RegSP
	}
	binary.LittleEndian.PutUint64(m.ram[testRegs+off:], v)
}

func (m *machine) reg(g int) uint64 {
	off := 8 * g
	if g == 31 {
		off = RegSP
	}
	return binary.LittleEndian.Uint64(m.ram[testRegs+off:])
}

func (m *machine) pc() uint64 { return binary.LittleEndian.Uint64(m.ram[testRegs+RegPC:]) }

// run executes the program until its system call and returns the
// instructions it retired before that.
func (m *machine) run(code ...uint32) uint64 {
	m.e.PGD = testPGD
	at := m.phys(codeVA)
	for i, w := range code {
		binary.LittleEndian.PutUint32(m.ram[at+4*uint64(i):], w)
	}
	const budget = 1 << 20
	binary.LittleEndian.PutUint64(m.ram[testCPU+CPUBudget:], budget)
	binary.LittleEndian.PutUint64(m.ram[testRegs+RegPC:], codeVA)
	if _, event := m.e.Run(testCPU, testRegs, true); event != EvSyscall {
		m.t.Fatalf("event %d at %#x", event, m.pc())
	}
	return budget - binary.LittleEndian.Uint64(m.ram[testCPU+CPUBudget:]) - 1
}

func (m *machine) want(what string, got, want uint64) {
	m.t.Helper()
	if got != want {
		m.t.Errorf("%s = %#x, want %#x", what, got, want)
	}
}

const svc = 0xd4000001

func TestBranchThroughLinkRegister(t *testing.T) {
	// BLR X30 has to read its target before it writes the return address.
	code := []uint32{0xd63f03c0, svc, 0xaa1e03e0, 0xd65f03c0} // blr x30; svc; mov x0,x30; ret
	for _, tier := range []string{"interpreter", "translator"} {
		t.Run(tier, func(t *testing.T) {
			m := newMachine(t)
			m.e.SetPGD(testPGD)
			m.setReg(30, codeVA+8)
			if tier == "translator" {
				m.want("retired before svc", m.run(code...), 3)
			} else {
				m.code(codeVA, code...)
				le.PutUint64(m.ram[testRegs+RegPC:], codeVA)
				le.PutUint64(m.ram[testCPU+CPUBudget:], 4)
				ref := NewInterpreter(m.ram, m.e)
				if ev := ref.Run(testCPU, testRegs, 4); ev != EvSyscall {
					t.Fatalf("event %d at %#x", ev, m.pc())
				}
			}
			m.want("link observed by callee", m.reg(0), codeVA+4)
			m.want("pc after svc", m.pc(), codeVA+8)
		})
	}
}

func TestLoop(t *testing.T) {
	m := newMachine(t)
	n := m.run(
		0xd2800000, // mov x0, #0
		0xd2800c81, // mov x1, #100
		0x90002002, // adrp x2, dataVA
		0x8b010000, // loop: add x0, x0, x1
		0xf9000440, // str x0, [x2, #8]
		0xf9400443, // ldr x3, [x2, #8]
		0xf1000421, // subs x1, x1, #1
		0x54ffff81, // b.ne loop
		svc)
	m.want("pc", m.pc(), codeVA+0x24)
	m.want("x0", m.reg(0), 5050)
	m.want("x1", m.reg(1), 0)
	m.want("x2", m.reg(2), dataVA)
	m.want("x3", m.reg(3), 5050)
	m.want("data", binary.LittleEndian.Uint64(m.ram[m.phys(dataVA+8):]), 5050)
	m.want("instructions", n, 3+5*100)
}

func TestMemoryRegisters(t *testing.T) {
	m := newMachine(t)
	n := m.run(
		0xd28000f0, // mov x16, #7
		0xd28000b9, // mov x25, #5
		0x8b19021a, // add x26, x16, x25
		0xa9bf6bf9, // stp x25, x26, [sp, #-16]!
		0xa8c173fb, // ldp x27, x28, [sp], #16
		0x94000002, // bl f
		svc,
		0x8b1c0360, // f: add x0, x27, x28
		0xd65f03c0) // ret
	m.want("pc", m.pc(), codeVA+0x1c)
	m.want("x16", m.reg(16), 7)
	m.want("x26", m.reg(26), 12)
	m.want("x27", m.reg(27), 5)
	m.want("x28", m.reg(28), 12)
	m.want("x0", m.reg(0), 17)
	m.want("x30", m.reg(30), codeVA+0x18)
	m.want("sp", m.reg(31), stackVA+0x800)
	m.want("instructions", n, 8)
}

// The frame pointer is a register like the others to the guest, wherever
// the host keeps it.
func TestFramePointer(t *testing.T) {
	m := newMachine(t)
	n := m.run(
		0xd28000bd, // mov x29, #5
		0xa9bf7bfd, // stp x29, x30, [sp, #-16]!
		0x910003fd, // mov x29, sp
		0xf90007bd, // str x29, [x29, #8]
		0xf94007a1, // ldr x1, [x29, #8]
		0xa8c17bfd, // ldp x29, x30, [sp], #16
		svc)
	m.want("x29", m.reg(29), 5)
	m.want("x1", m.reg(1), stackVA+0x800-16)
	m.want("x30", m.reg(30), stackVA+0x800-16)
	m.want("sp", m.reg(31), stackVA+0x800)
	m.want("instructions", n, 6)
}

// A call and return that repeat must stay in translated code: the jump
// cache that the code looks at is the one that Run fills.
func TestJumpCache(t *testing.T) {
	m := newMachine(t)
	m.run(
		0xd2807d01, // mov x1, #1000
		0x94000004, // loop: bl f
		0xf1000421, // subs x1, x1, #1
		0x54ffffc1, // b.ne loop
		svc,
		0x91000400, // f: add x0, x0, #1
		0xd65f03c0) // ret
	m.want("x0", m.reg(0), 1000)
	if n := m.e.Stats.Enters; n > 20 {
		t.Errorf("%d entries into translated code", n)
	}
}

// Page 0 is not mapped, and an engine whose tables nothing was put in yet
// must not take it for a page it knows: a load from it and a store to it
// are page faults, which the engine reports as the reference would, and a
// jump to it is the reference's to fault on.
func TestNullPage(t *testing.T) {
	for name, c := range map[string]struct {
		inst   uint32
		pc     uint64
		event  int
		access uint32
	}{
		"load":  {0xf9400020, codeVA + 4, evFault, accessRead},  // ldr x0, [x1]
		"store": {0xf9000020, codeVA + 4, evFault, accessWrite}, // str x0, [x1]
		"jump":  {0xd61f0020, 0x10, -1, 0},                      // br x1
	} {
		m := newMachine(t)
		m.e.PGD = testPGD
		at := m.phys(codeVA)
		for i, w := range []uint32{0xd2800201, c.inst, svc} { // mov x1, #0x10
			binary.LittleEndian.PutUint32(m.ram[at+4*uint64(i):], w)
		}
		const budget = 1 << 20
		binary.LittleEndian.PutUint64(m.ram[testCPU+CPUBudget:], budget)
		binary.LittleEndian.PutUint64(m.ram[testRegs+RegPC:], codeVA)
		_, event := m.e.Run(testCPU, testRegs, true)
		if event != c.event || m.pc() != c.pc {
			t.Errorf("%s: event %d at %#x, want %d at %#x", name, event, m.pc(), c.event, c.pc)
		}
		if event != evFault {
			continue
		}
		ev := m.ram[testCPU+CPUEvent:]
		if kind, access, addr := binary.LittleEndian.Uint32(ev), binary.LittleEndian.Uint32(ev[4:]), binary.LittleEndian.Uint64(ev[8:]); kind != evFault || access != c.access || addr != 0x10 {
			t.Errorf("%s: the event is of kind %d, access %d at %#x", name, kind, access, addr)
		}
		// The instruction that faults is not one that ran.
		if left := binary.LittleEndian.Uint64(m.ram[testCPU+CPUBudget:]); left != budget-1 {
			t.Errorf("%s: %d instructions counted, want 1", name, budget-left)
		}
	}
}

// A store to a page that the guest may read but not write, or may write but
// has not written to yet, is a page fault for the kernel to mend, and when
// it has, the store is made.
func TestWriteFault(t *testing.T) {
	for name, flags := range map[string]uint64{"read-only": pteR, "clean": pteR | pteW} {
		m := newMachine(t)
		const va = dataVA + 0x5000
		phys := m.mapPage(va, flags)
		m.e.PGD = testPGD
		at := m.phys(codeVA)
		for i, w := range []uint32{
			0xd2800ee0, // mov x0, #0x77
			0x90002021, // adrp x1, dataVA+0x4000
			0x91400421, // add x1, x1, #1, lsl #12
			0xf9000420, // str x0, [x1, #8]
			svc} {
			binary.LittleEndian.PutUint32(m.ram[at+4*uint64(i):], w)
		}
		binary.LittleEndian.PutUint64(m.ram[testCPU+CPUBudget:], 1<<20)
		binary.LittleEndian.PutUint64(m.ram[testRegs+RegPC:], codeVA)
		_, event := m.e.Run(testCPU, testRegs, true)
		ev := m.ram[testCPU+CPUEvent:]
		if access, addr := binary.LittleEndian.Uint32(ev[4:]), binary.LittleEndian.Uint64(ev[8:]); event != evFault || m.pc() != codeVA+12 || access != accessWrite || addr != va+8 {
			t.Fatalf("%s: event %d at %#x, access %d at %#x", name, event, m.pc(), access, addr)
		}
		// What the kernel does about it, and its flush of the page.
		table := m.pteAt(va)
		binary.LittleEndian.PutUint64(m.ram[table:], binary.LittleEndian.Uint64(m.ram[table:])|pteW|pteD)
		m.e.Flush(va, va+0x1000)
		if _, event := m.e.Run(testCPU, testRegs, true); event != EvSyscall {
			t.Fatalf("%s: event %d at %#x after the page was made writable", name, event, m.pc())
		}
		m.want(name+": the stored value", binary.LittleEndian.Uint64(m.ram[phys+8:]), 0x77)
	}
}

// When the remaining budget is shorter than a native block, the interpreter
// gets the exact number of instructions left.
func TestBudget(t *testing.T) {
	loop := []uint32{
		0x91000400, // loop: add x0, x0, #1
		0x91000421, // add x1, x1, #1
		0x17fffffe} // b loop
	for _, budget := range []uint64{4095, 4096, 5096, 7} {
		m := newMachine(t)
		m.e.PGD = testPGD
		at := m.phys(codeVA)
		for i, w := range loop {
			binary.LittleEndian.PutUint32(m.ram[at+4*uint64(i):], w)
		}
		binary.LittleEndian.PutUint64(m.ram[testCPU+CPUBudget:], budget)
		binary.LittleEndian.PutUint64(m.ram[testRegs+RegPC:], codeVA)
		steps, event := m.e.Run(testCPU, testRegs, true)
		left := binary.LittleEndian.Uint64(m.ram[testCPU+CPUBudget:])
		count := binary.LittleEndian.Uint64(m.ram[testCPU+CPUICount:])
		ran := m.reg(0) + m.reg(1) + m.reg(0) // two adds and a branch each turn, the branch with the first
		if count+left != budget || (event == EvBudget && left != 0) || (event < 0 && (steps != left || steps == 0)) {
			t.Errorf("budget %d: event %d at %#x, %d left, %d counted, %d for the interpreter", budget, event, m.pc(), left, count, steps)
		}
		if count != ran && count != ran-1 && count != ran+1 {
			t.Errorf("budget %d: %d instructions counted, the registers say about %d", budget, count, ran)
		}
	}
}

// LD1 and ST1 of whole registers across two pages, with the base register
// moved on.
func TestStraddleStructures(t *testing.T) {
	m := newMachine(t)
	m.e.PGD = testPGD
	m.mapPage(dataVA+0x1000, pteR|pteW|pteD)
	lo, hi := m.phys(dataVA), m.phys(dataVA+0x1000)
	for i := range 0x1000 {
		m.ram[lo+uint64(i)], m.ram[hi+uint64(i)] = byte(i*7+1), byte(i*5+3)
	}
	const from, to = dataVA + 0x1000 - 24, dataVA + 0x1000 - 40
	m.setReg(1, from)
	m.setReg(2, to)
	m.run(
		0x4cdf2020, // ld1 {v0.16b-v3.16b}, [x1], #64
		0x4c9f2040, // st1 {v0.16b-v3.16b}, [x2], #64
		svc)
	m.want("x1", m.reg(1), from+64)
	m.want("x2", m.reg(2), to+64)
	var want [64]byte
	for i := range want {
		if i < 24 {
			want[i] = byte((0x1000-24+i)*7 + 1)
		} else {
			want[i] = byte((i-24)*5 + 3)
		}
	}
	for i := range 4 {
		if got := m.ram[testRegs+RegV+16*i:][:16]; string(got) != string(want[16*i:][:16]) {
			t.Errorf("v%d = %x, want %x", i, got, want[16*i:][:16])
		}
	}
	var got [64]byte
	copy(got[copy(got[:40], m.ram[lo+0x1000-40:lo+0x1000]):], m.ram[hi:])
	if got != want {
		t.Errorf("stored %x, want %x", got, want)
	}
	if m.e.Stats.Straddles != 2 {
		t.Errorf("%d accesses across two pages made by the engine, want 2", m.e.Stats.Straddles)
	}
}

// A flush of a page drops what is known of that page and of no other: code
// goes on running after a flush of data, and is read again after a flush of
// its own page, which is how the kernel says that it changed.
func TestFlush(t *testing.T) {
	m := newMachine(t)
	program := func(v uint32) []uint32 {
		return []uint32{
			0xd2800000 | v<<5, // mov x0, #v
			0x90002002,        // adrp x2, dataVA
			0xf9000440,        // str x0, [x2, #8]
			0xf9400443,        // ldr x3, [x2, #8]
			svc}
	}
	m.run(program(1)...)
	m.want("x3", m.reg(3), 1)
	finds := m.e.Stats.Finds

	m.e.Flush(dataVA, dataVA+0x1000)
	m.run(program(1)...)
	m.want("x3 after a flush of data", m.reg(3), 1)
	if m.e.Stats.Finds != finds || m.e.Stats.CodeFlushes != 0 {
		t.Errorf("a flush of data made the engine look for code again: %d finds, %d flushes of code", m.e.Stats.Finds-finds, m.e.Stats.CodeFlushes)
	}
	// The data page moves: the flush is what makes the engine see it.
	moved := m.mapPage(dataVA, pteR|pteW|pteD)
	m.e.Flush(dataVA, dataVA+0x1000)
	m.run(program(1)...)
	m.want("x3 from the new page", m.reg(3), 1)
	m.want("the new page", binary.LittleEndian.Uint64(m.ram[moved+8:]), 1)

	// Other code in the same place, and the flush that announces it.
	at := m.phys(codeVA)
	for i, w := range program(2) {
		binary.LittleEndian.PutUint32(m.ram[at+4*uint64(i):], w)
	}
	m.e.Flush(codeVA, codeVA+0x1000)
	m.run(program(2)...)
	m.want("x3 from the new code", m.reg(3), 2)
	if m.e.Stats.CodeFlushes != 1 || m.e.Stats.Drops != 1 {
		t.Errorf("%d flushes of code and %d pages dropped, want 1 and 1", m.e.Stats.CodeFlushes, m.e.Stats.Drops)
	}
	// A long range, and everything.
	m.e.Flush(codeVA, codeVA+64<<12)
	m.run(program(2)...)
	m.want("x3 after a flush of a range", m.reg(3), 2)
	m.e.Flush(0, 0)
	m.run(program(3)...)
	m.want("x3 after a flush of everything", m.reg(3), 3)
}

// While another CPU gives memory back, a page is gone from the page tables
// before its flush comes, and an access that the engine has no entry for
// faults a new one in. What the engine knew of the page for the other kind of
// access, or as the stack's page, is of the old one: a load finds what the
// store before it stored all the same, whichever way either goes.
func TestPageMovesBeforeFlush(t *testing.T) {
	const (
		base = 0x90002002 // adrp x2, dataVA
		also = 0x90002004 // adrp x4, dataVA: accesses through it share no lookup with those through x2
		load = 0xf9400483 // ldr x3, [x4, #8]
		save = 0xf9000440 // str x0, [x2, #8]
		pop  = 0xf94007e3 // ldr x3, [sp, #8]
		push = 0xf90007e0 // str x0, [sp, #8]
	)
	for _, c := range []struct {
		name          string
		before, after []uint32
	}{
		{"a load's entry", []uint32{load}, []uint32{save, load}},
		{"a store's entry", []uint32{save}, []uint32{load, save, load}},
		{"the stack's page for loads", []uint32{pop}, []uint32{save, pop}},
		{"the stack's page for stores", []uint32{push}, []uint32{load, push, load}},
		{"the stack's page, a store through it", []uint32{pop}, []uint32{push, load}},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := newMachine(t)
			run := func(code []uint32) {
				m.setReg(31, dataVA)
				m.run(append(append([]uint32{base, also}, code...), svc)...)
			}
			m.setReg(0, 0x1111)
			run(c.before)
			old := m.phys(dataVA)
			was := le.Uint64(m.ram[old+8:])
			moved := m.mapPage(dataVA, pteR|pteW|pteD)
			// The second run's code is other code in the same place.
			m.e.Flush(codeVA, codeVA+0x1000)
			m.setReg(0, 0x2222)
			run(c.after)
			m.want("the load after the store", m.reg(3), 0x2222)
			m.want("the new page", le.Uint64(m.ram[moved+8:]), 0x2222)
			m.want("the old page", le.Uint64(m.ram[old+8:]), was)
		})
	}
}

// Code that the guest writes while it runs: a page that it may both store
// to and run from, as a compiler in the guest has.
const jitVA = 0x600000

// Instructions of the tests below.
const (
	movX9Jit = 0xd2a00c09 // mov x9, #jitVA
	ret      = 0xd65f03c0
	icIvauX9 = 0xd50b7529
	dcCvauX9 = 0xd50b7b29
)

// movW11 loads an instruction word into w11.
func movW11(inst uint32) []uint32 {
	return []uint32{0x52800000 | inst&0xffff<<5 | 11, 0x72a00000 | inst>>16<<5 | 11}
}

// code writes instructions where the guest has va, as the kernel would.
func (m *machine) code(va uint64, code ...uint32) {
	m.e.PGD = testPGD
	at := m.phys(va)
	for i, w := range code {
		binary.LittleEndian.PutUint32(m.ram[at+4*uint64(i):], w)
	}
}

// start runs the guest from pc until its system call. The engine leaves to
// the reference the first store into a page that it has code from; there is
// no reference here, so step makes it.
func (m *machine) start(pc uint64) {
	m.t.Helper()
	m.e.PGD = testPGD
	binary.LittleEndian.PutUint64(m.ram[testCPU+CPUBudget:], 1<<20)
	binary.LittleEndian.PutUint64(m.ram[testRegs+RegPC:], pc)
	for i := 0; ; i++ {
		_, event := m.e.Run(testCPU, testRegs, i == 0)
		if event == EvSyscall {
			return
		}
		if i == 100 || !m.step() {
			m.t.Fatalf("event %d at %#x", event, m.pc())
		}
	}
}

// step runs the instruction at the guest's pc as the reference would, if it
// is str wt, [xn, #imm].
func (m *machine) step() bool {
	pc := m.pc()
	inst := binary.LittleEndian.Uint32(m.ram[m.phys(pc):])
	if inst&0xffc00000 != 0xb9000000 {
		return false
	}
	to := m.reg(int(inst>>5&31)) + uint64(inst>>10&0xfff)*4
	// What the reference does for a store: it tells whoever has code from
	// the page, and stores.
	page := m.ram[m.phys(to)&^0xfff:][:1<<12]
	m.e.Stored(page)
	if m.e.foreign != nil {
		m.e.foreign(page)
	}
	m.stepped++
	binary.LittleEndian.PutUint32(m.ram[m.phys(to):], uint32(m.reg(int(inst&31))))
	binary.LittleEndian.PutUint64(m.ram[testRegs+RegPC:], pc+4)
	return true
}

func (m *machine) jitPage() *view { return m.e.views[m.phys(jitVA)>>12] }

// A store into a page with translated code costs the blocks whose code it
// changed, and no others.
func TestStoreIntoCode(t *testing.T) {
	m := newMachine(t)
	m.mapPage(jitVA, pteR|pteW|pteX|pteD)
	m.code(jitVA, 0xd2800020, ret)       // f: mov x0, #1
	m.code(jitVA+0x100, 0xd2800041, ret) // g: mov x1, #2
	calls := []uint32{
		movX9Jit,
		0x9104012a, // add x10, x9, #0x100
		0xd63f0120, // blr x9
		0xd63f0140, // blr x10
		svc}
	m.code(codeVA, calls...)
	m.start(codeVA)
	m.want("x0", m.reg(0), 1)
	m.want("x1", m.reg(1), 2)
	f, g := m.jitPage().pg.block(0), m.jitPage().pg.block(0x100)
	if f == nil || g == nil || f.entry == 0 || g.entry == 0 {
		t.Fatal("the two functions have no blocks")
	}

	// The guest gives g other code, and data to a place that is no code.
	m.code(codeVA, cat32(
		[]uint32{movX9Jit},
		movW11(0xd28000e1),   // mov x1, #7
		[]uint32{0xb901012b}, // str w11, [x9, #0x100]
		[]uint32{0xb908012b}, // str w11, [x9, #0x800]
		calls[1:])...)
	m.e.Flush(codeVA, codeVA+0x1000) // the kernel wrote that
	m.start(codeVA)
	m.want("x0 after the store", m.reg(0), 1)
	m.want("x1 after the store", m.reg(1), 7)
	pg := m.jitPage()
	if pg.pg.block(0) != f {
		t.Error("the block that the store did not touch was made again")
	}
	if b := pg.pg.block(0x100); b == nil || b == g || b.entry == 0 {
		t.Error("the block that the store changed is the old one, or none")
	}
	if pg.loose || len(pg.writable) != 0 {
		t.Error("the page is still loose after code ran from it")
	}
	// What ran last is what a store finds next: the engine hears of it.
	loosened := m.e.Stats.Loosened
	m.start(codeVA)
	m.want("x1 after the same store again", m.reg(1), 7)
	if m.e.Stats.Loosened == loosened {
		t.Error("a store into a page that code ran from again went unseen")
	}
	if pg.pg.block(0) != f {
		t.Error("a store of what was there already cost a block")
	}
}

func cat32(parts ...[]uint32) (all []uint32) {
	for _, p := range parts {
		all = append(all, p...)
	}
	return
}

// Code changes a block of its own page that ran before, and runs it.
func TestStoreIntoOwnPage(t *testing.T) {
	m := newMachine(t)
	m.mapPage(jitVA, pteR|pteW|pteX|pteD)
	m.code(jitVA, 0x14000010)           // b target
	m.code(jitVA+0x40, 0xd28000a0, svc) // target: mov x0, #5
	m.code(jitVA+0x80, cat32(
		movW11(0xd2800120), // mov x0, #9
		[]uint32{
			0x10fffdcc, // adr x12, target
			0xb900018b, // str w11, [x12]
			0x17ffffec, // b target
		})...)
	m.start(jitVA)
	m.want("x0", m.reg(0), 5)
	m.start(jitVA) // and once more, by the branch that now goes straight there
	m.want("x0", m.reg(0), 5)
	m.start(jitVA + 0x80)
	m.want("x0 from the code it wrote", m.reg(0), 9)
	// The first entry's branch went straight to the old code.
	m.start(jitVA)
	m.want("x0 by the branch to what was replaced", m.reg(0), 9)
	if m.e.Stats.Unlinks == 0 || m.e.Stats.Drops != 1 {
		t.Errorf("%d branches unlinked and %d blocks dropped, want some and 1", m.e.Stats.Unlinks, m.e.Stats.Drops)
	}
}

// A branch inside a page that goes straight to a block must not go on
// reaching the block's code once the guest has replaced it: neither a
// branch made to go there later, nor one that did from the start because
// the block was there first.
func TestChainIntoReplaced(t *testing.T) {
	for _, first := range []uint64{jitVA, jitVA + 0x40} {
		m := newMachine(t)
		m.mapPage(jitVA, pteR|pteW|pteX|pteD)
		m.code(jitVA, 0xd2800020, 0x1400000f) // a: mov x0, #1; b c
		m.code(jitVA+0x40, 0xd2800041, svc)   // c: mov x1, #2
		m.start(first)
		m.start(jitVA)
		m.start(jitVA)
		m.want("x1", m.reg(1), 2)
		a := m.jitPage().pg.block(0)
		m.code(codeVA, cat32(
			[]uint32{movX9Jit},
			movW11(0xd2800121), // mov x1, #9
			[]uint32{
				0xb900412b, // str w11, [x9, #0x40]
				0xd61f0120, // br x9
			})...)
		m.start(codeVA)
		m.want("x0", m.reg(0), 1)
		m.want("x1 from the code that replaced c", m.reg(1), 9)
		if m.jitPage().pg.block(0) != a {
			t.Error("the block that branches was made again")
		}
		if m.e.Stats.Unlinks == 0 {
			t.Error("no branch was unlinked")
		}
	}
}

// IC IVAU makes the engine look at code that got there without a store of
// the guest's: the kernel's, which counts on the guest to say so. And the
// instructions that clean the caches are the guest's to run without the
// reference, as long as the address is one it may read.
func TestCacheInstructions(t *testing.T) {
	m := newMachine(t)
	m.mapPage(jitVA, pteR|pteW|pteX|pteD)
	m.code(jitVA, 0xd2800020, ret) // f: mov x0, #1
	m.code(codeVA,
		movX9Jit,
		dcCvauX9,
		icIvauX9,
		0xd63f0120, // blr x9
		svc)
	m.start(codeVA)
	m.want("x0", m.reg(0), 1)
	f := m.jitPage().pg.block(0)
	if m.e.Stats.Why != [4]uint64{} {
		t.Errorf("the reference was asked: %v", m.e.Stats.Why)
	}
	m.start(codeVA)
	if m.jitPage().pg.block(0) != f {
		t.Error("IC IVAU of code that did not change cost its block")
	}
	m.code(jitVA, 0xd2800060) // mov x0, #3, as the kernel would write it
	m.start(codeVA)
	m.want("x0 after IC IVAU", m.reg(0), 3)
	if m.jitPage().pg.block(0) == f {
		t.Error("the block of the code that changed is still there")
	}

	// An address that is not mapped: the reference's fault to raise.
	m.code(codeVA, 0xd2a02009, dcCvauX9, svc) // mov x9, #0x1000000: nothing is there
	m.e.Flush(codeVA, codeVA+0x1000)
	binary.LittleEndian.PutUint64(m.ram[testRegs+RegPC:], codeVA)
	if _, event := m.e.Run(testCPU, testRegs, true); event >= 0 || m.pc() != codeVA+4 {
		t.Errorf("dc cvau of an address that is not mapped: event %d at %#x", event, m.pc())
	}
	// IC IVAU of one is nothing.
	m.code(codeVA, 0xd2a02009, icIvauX9, svc)
	m.e.Flush(codeVA, codeVA+0x1000)
	m.start(codeVA)
	m.want("pc", m.pc(), codeVA+12)
}

// A guest with two CPUs has two engines on one memory, and each hears of
// what the other does to the code that it has. One CPU's translated code
// stores into a page for as long as the other has no code from it, and
// through its engine and the reference from then on; the other looks at
// its code again after each such store, and after an IC IVAU on either
// CPU.
func TestStoreIntoAnothersCode(t *testing.T) {
	m := newMachine(t)
	m.mapPage(jitVA, pteR|pteW|pteX|pteD)
	const writerVA = codeVA + 0x1000
	m.mapPage(writerVA, pteR|pteX)
	other, err := New(m.ram, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(other.Close)
	// The CPUs take turns, and here they share the registers too.
	w := &machine{t: t, ram: m.ram, e: other}
	for _, c := range [][2]*Engine{{m.e, other}, {other, m.e}} {
		a, b := c[0], c[1]
		a.foreign = b.Stored
		a.Watch(func(page []byte) bool { b.Shut(page); return true }, func(page []byte, off uint64) { b.Stored(page) }, nil)
	}
	// write is the writer's program: f becomes mov x0, #value; ret.
	write := func(value uint32) {
		w.code(writerVA, cat32(
			[]uint32{movX9Jit},
			movW11(0xd2800000|value<<5),
			[]uint32{0xb900012b}, // str w11, [x9]
			movW11(ret),
			[]uint32{0xb900052b}, // str w11, [x9, #4]
			[]uint32{svc})...)
		other.Flush(writerVA, writerVA+0x1000) // the kernel wrote that
		w.stepped = 0
		w.start(writerVA)
	}
	call := func() uint64 {
		m.code(codeVA, movX9Jit, 0xd63f0120, svc) // blr x9
		m.start(codeVA)
		return m.reg(0)
	}

	write(1)
	if w.stepped != 0 {
		t.Errorf("%d stores into a page that nobody has code from were not the translated code's", w.stepped)
	}
	m.want("x0", call(), 1)
	if m.jitPage() == nil {
		t.Fatal("the CPU that ran the code has no page for it")
	}
	// The other CPU has code from the page now: each store is one that it
	// hears of.
	for value := uint32(2); value < 5; value++ {
		write(value)
		if w.stepped != 2 {
			t.Errorf("%d stores into a page that the other CPU has code from went through the reference, want 2", w.stepped)
		}
		m.want("x0 after the other CPU's store", call(), uint64(value))
	}
	// Code that the kernel wrote, and that the other CPU says is new.
	m.code(jitVA, 0xd2800120) // mov x0, #9
	w.code(writerVA, movX9Jit, icIvauX9, svc)
	other.Flush(writerVA, writerVA+0x1000)
	w.start(writerVA)
	m.want("x0 after the other CPU's IC IVAU", call(), 9)
	// The writer runs the code too: both have a page for it, and a store
	// of either is one that the other hears of.
	w.code(writerVA, movX9Jit, 0xd63f0120, svc)
	other.Flush(writerVA, writerVA+0x1000)
	w.start(writerVA)
	w.want("x0 on the writer's CPU", w.reg(0), 9)
	write(6)
	m.want("x0 after a store of a CPU that has the code as well", call(), 6)
	w.code(writerVA, movX9Jit, 0xd63f0120, svc)
	other.Flush(writerVA, writerVA+0x1000)
	w.start(writerVA)
	w.want("x0 on the writer's CPU after its own store", w.reg(0), 6)
}

// A page that another CPU of the guest stores into without anyone's
// hearing of it, as its translated code may: the engine does not keep the
// page's code as it is. It compares a block with the page each time before
// it runs the block, and nothing leads to the block but that, until it may
// keep the code.
func TestCodeThatAnotherCPUStoresInto(t *testing.T) {
	m := newMachine(t)
	m.mapPage(jitVA, pteR|pteW|pteX|pteD)
	keep, asked := false, 0
	m.e.Watch(func(page []byte) bool { asked++; return keep }, nil, nil)
	call := func() uint64 {
		m.code(codeVA, movX9Jit, 0xd63f0120, svc) // blr x9
		m.start(codeVA)
		return m.reg(0)
	}
	cached := func() bool {
		j := &m.e.st.jc[jcIndex(jitVA)]
		return j.pc == jitVA && j.host != 0 || j.pc2 == jitVA && j.host2 != 0
	}

	m.code(jitVA, 0xd2800020, ret) // mov x0, #1
	m.want("x0", call(), 1)
	pg := m.jitPage()
	if pg == nil || !pg.loose || asked == 0 {
		t.Fatalf("the page of the code: %+v, asked %d times", pg, asked)
	}
	f := pg.pg.block(0)
	if f == nil || f.entry == 0 || cached() {
		t.Fatalf("block %+v, in the jump cache: %v", f, cached())
	}
	// The same code again is the same block.
	m.want("x0 again", call(), 1)
	if pg.pg.block(0) != f || m.e.Stats.Why[0] != 0 {
		t.Errorf("the block was made again, or the reference was asked: %v", m.e.Stats.Why)
	}
	// The other CPU stores, and says nothing.
	for value := uint32(2); value < 5; value++ {
		m.code(jitVA, 0xd2800000|value<<5)
		m.want("x0 after the other CPU's store", call(), uint64(value))
		if cached() || !pg.loose {
			t.Fatalf("after store %d: in the jump cache %v, loose %v", value, cached(), pg.loose)
		}
	}
	// It stores through its translator again: the code is kept as it is.
	keep = true
	m.want("x0 once the page is kept", call(), 4)
	if pg.loose || !cached() {
		t.Errorf("loose %v, in the jump cache %v", pg.loose, cached())
	}
}

// Another CPU of the guest stored into a page, and says so afterwards: the
// engine goes on running its code from the page as it is, if none of that
// code is of bytes that changed.
func TestChangedBesideCode(t *testing.T) {
	m := newMachine(t)
	m.mapPage(jitVA, pteR|pteW|pteX|pteD)
	call := func() uint64 {
		m.code(codeVA, movX9Jit, 0xd63f0120, svc) // blr x9
		m.start(codeVA)
		return m.reg(0)
	}
	m.code(jitVA, 0xd2800020, ret) // f: mov x0, #1
	m.want("x0", call(), 1)
	pg := m.jitPage()
	f := pg.pg.block(0)
	page := m.ram[m.phys(jitVA):][:1<<12]
	if !m.e.Changed(page) {
		t.Error("a page that did not change is not kept")
	}
	// New code beside f.
	m.code(jitVA+0x100, 0xd2800041, ret)
	if !m.e.Changed(page) || pg.loose || pg.pg.block(0) != f || !bytes.Equal(pg.pg.was, page) {
		t.Errorf("new code beside the engine's: loose %v, the block is the same: %v", pg.loose, pg.pg.block(0) == f)
	}
	stepped := m.e.Stats.Sums
	m.want("x0 after code was written beside it", call(), 1)
	if m.e.Stats.Sums != stepped {
		t.Error("the page was compared again")
	}
	// f itself.
	m.code(jitVA, 0xd2800120) // mov x0, #9
	if m.e.Changed(page) || !pg.loose {
		t.Errorf("code of the engine's changed: loose %v", pg.loose)
	}
	m.want("x0 after its code changed", call(), 9)
	if pg.pg.block(0) == f {
		t.Error("the block of the code that changed is still there")
	}
}

// A loop of directly linked blocks still sees an interrupt that another CPU
// raises.
func TestInterruptInLoop(t *testing.T) {
	// The goroutine raising the interrupt needs to run while the other
	// goroutine is in translated code, where Go cannot preempt it.
	if runtime.GOMAXPROCS(0) < 2 {
		defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(2))
	}
	m := newMachine(t)
	m.e.Share()
	m.code(codeVA,
		0x91000400, // add x0, x0, #1
		0x14000002, // b over the next, into another block
		0xd503201f, // nop
		0x91000421, // add x1, x1, #1
		0x17fffffc, // b back to the start
	)
	le.PutUint64(m.ram[testCPU+16:], 0x3000)
	le.PutUint32(m.ram[0x3000:], 0)
	// A budget that lasts ten seconds or so, and no collection meanwhile:
	// it would stop the goroutine that sets the interrupt and wait for
	// this one, which Go cannot stop in translated code.
	le.PutUint64(m.ram[testCPU+CPUBudget:], 1<<36)
	le.PutUint64(m.ram[testRegs+RegPC:], codeVA)
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	go func() {
		time.Sleep(20 * time.Millisecond)
		atomic.StoreUint32((*uint32)(unsafe.Pointer(&m.ram[0x3000])), 1)
	}()
	m.e.PGD = testPGD
	if _, ev := m.e.Run(testCPU, testRegs, true); ev != evInterrupt || m.reg(0) < 1000 {
		t.Fatalf("event %d at %#x after %d rounds", ev, m.pc(), m.reg(0))
	}
	if m.e.Stats.Links == 0 {
		t.Errorf("the blocks did not branch to each other")
	}
}

// The page that translated code remembers as the stack's goes with the
// mapping that it found the page through.
func TestStackPageFlushed(t *testing.T) {
	m := newMachine(t)
	prog := []uint32{
		0xf94003e0, // ldr x0, [sp]
		0xf90007e1, // str x1, [sp, #8]
		svc,
	}
	m.setReg(31, stackVA+0x100)
	m.setReg(1, 0x1111)
	m.e.PGD = testPGD
	was := m.phys(stackVA)
	le.PutUint64(m.ram[was+0x100:], 0xaaaa)
	m.run(prog...)
	m.want("x0", m.reg(0), 0xaaaa)
	m.want("the store", le.Uint64(m.ram[was+0x108:]), 0x1111)

	// The kernel maps another page there.
	now := m.next
	m.next += 0x1000
	le.PutUint64(m.ram[now+0x100:], 0xbbbb)
	at := m.pteAt(stackVA)
	le.PutUint64(m.ram[at:], le.Uint64(m.ram[at:])&0x3ff|now>>12<<10)
	m.e.Flush(stackVA, stackVA+0x1000)
	m.setReg(1, 0x2222)
	m.run(prog...)
	m.want("x0 from the new page", m.reg(0), 0xbbbb)
	m.want("the store into the new page", le.Uint64(m.ram[now+0x108:]), 0x2222)
	m.want("the old page", le.Uint64(m.ram[was+0x108:]), 0x1111)
}

// A page that code runs from takes no store of translated code unheard,
// not even through the stack pointer once the page was the stack's.
func TestStackPageBecomesCode(t *testing.T) {
	m := newMachine(t)
	m.mapPage(jitVA, pteR|pteW|pteX|pteD)
	m.setReg(31, jitVA+0x800)
	m.setReg(1, 0x91000800) // add x0, x0, #2
	m.setReg(0, 0)
	m.code(codeVA,
		0xf90003e2, // str x2, [sp]: the stack's page is the one at jitVA
		movX9Jit,
		0xd61f0120, // br x9
	)
	m.code(jitVA,
		0x94000204, // bl f
		0xb90013e1, // str w1, [sp, #16]: the first instruction of f
		0x94000202, // bl f
		svc,
	)
	m.code(jitVA+0x810, // f
		0x91000400, // add x0, x0, #1
		ret,
	)
	m.start(codeVA)
	m.want("x0", m.reg(0), 3)
	if m.stepped == 0 {
		t.Error("the store into code went unseen")
	}
}

// resume runs on from the guest's pc until the next system call, as after
// the kernel ran.
func (m *machine) resume() {
	m.t.Helper()
	if _, event := m.e.Run(testCPU, testRegs, true); event != EvSyscall {
		m.t.Fatalf("event %d at %#x", event, m.pc())
	}
}

// ringHas says whether the ring of calls has a call that returns to pc.
func (m *machine) ringHas(pc uint64) bool {
	for _, c := range m.e.st.ringAt() {
		if c[0] == pc {
			return true
		}
	}
	return false
}

// Calls a hundred deep go round the ring of calls three times: the returns
// that it lost go where the jump cache says.
func TestReturnStackDeep(t *testing.T) {
	m := newMachine(t)
	m.run(
		0xd2800000, // mov x0, #0
		0xd2800c81, // mov x1, #100
		0x94000002, // bl f
		svc,
		0xa9bf7bfd, // f: stp x29, x30, [sp, #-16]!
		0x91000400, // add x0, x0, #1
		0xf1000421, // subs x1, x1, #1
		0x54000040, // b.eq out
		0x97fffffc, // bl f
		0xa8c17bfd, // out: ldp x29, x30, [sp], #16
		ret,
	)
	m.want("x0", m.reg(0), 100)
	m.want("sp", m.reg(31), stackVA+0x800)
}

// A return after the code started again goes where the jump cache says,
// not to the code of its call, which is gone.
func TestReturnAfterReset(t *testing.T) {
	m := newMachine(t)
	m.run(
		0xd28000a0, // mov x0, #5
		0x94000003, // bl f
		0x91000400, // add x0, x0, #1
		svc,
		svc, // f
		ret,
	)
	m.want("pc in f", m.pc(), codeVA+20)
	ring := runtime.GOARCH == "arm64" // where translated code keeps a ring of calls
	if ring && !m.ringHas(codeVA+8) {
		t.Fatal("the call is not in the ring")
	}
	m.e.reset()
	if ring && m.ringHas(codeVA+8) {
		t.Error("the ring has a call of the code before it started again")
	}
	m.resume()
	m.want("x0", m.reg(0), 6)
	m.want("pc", m.pc(), codeVA+16)
}

// A return to a page that has other code since goes to that code, though
// the code of the call went straight on to the code that was there.
func TestReturnAfterRemap(t *testing.T) {
	m := newMachine(t)
	m.mapPage(jitVA, pteR|pteX)
	m.code(jitVA, svc, ret) // f
	loop := []uint32{
		0xd2800000, // mov x0, #0
		0xd2800061, // mov x1, #3
		movX9Jit,
		0xd63f0120, // loop: blr x9
		0x91000400, // add x0, x0, #1
		0xf1000421, // subs x1, x1, #1
		0x54ffffa1, // b.ne loop
		svc,
	}
	m.run(loop...)
	m.resume()
	m.resume()
	m.want("pc in f", m.pc(), jitVA+4)
	m.want("x1 before the last return", m.reg(1), 1)
	// The page of the loop has other code, with add x0, x0, #100.
	now := m.next
	m.next += 0x1000
	loop[4] = 0x91019000
	for i, w := range loop {
		binary.LittleEndian.PutUint32(m.ram[now+4*uint64(i):], w)
	}
	at := m.pteAt(codeVA)
	binary.LittleEndian.PutUint64(m.ram[at:], binary.LittleEndian.Uint64(m.ram[at:])&0x3ff|now>>12<<10)
	m.e.Flush(codeVA, codeVA+0x1000)
	m.resume()
	m.want("x0", m.reg(0), 102)
	m.want("pc", m.pc(), codeVA+32)
}

// A block of TBNZ, each with a stub next to the block that probes the jump
// cache for the next page, keeps to the room it was given.
func TestHotStubsFit(t *testing.T) {
	m := newMachine(t)
	m.mapPage(codeVA+0x1000, pteR|pteX)
	code := make([]uint32, 1024)
	for i := range code {
		code[i] = 0xb7f88000 // tbnz x0, #63, to the same place of the next page
	}
	code[1023] = svc
	m.setReg(0, 0)
	m.run(code...)
	m.want("pc", m.pc(), codeVA+0x1000)
}
