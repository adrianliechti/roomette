//go:build arm64 || amd64

package a64

import (
	"encoding/binary"
	"testing"
)

// The accesses below go through x1, and those of a program share a lookup
// where the host's translator has shared ones.
const (
	ldrX2X1     = 0xf9400022 // ldr x2, [x1]
	ldrX3X1at8  = 0xf9400423 // ldr x3, [x1, #8]
	strX3X1at16 = 0xf9000823 // str x3, [x1, #16]
	addX1by32   = 0x91008021 // add x1, x1, #32
	stpPreX1    = 0xa9bf0c22 // stp x2, x3, [x1, #-16]!
)

func (m *machine) put(va, v uint64) {
	binary.LittleEndian.PutUint64(m.ram[m.phys(va&^0xfff)+va&0xfff:], v)
}

func (m *machine) get(va uint64) uint64 {
	return binary.LittleEndian.Uint64(m.ram[m.phys(va&^0xfff)+va&0xfff:])
}

// The bytes that a block's accesses share a lookup of are in two pages at
// first and in one afterwards, with the same code.
func TestSharedLookupOfTwoPages(t *testing.T) {
	m := newMachine(t)
	m.mapPage(dataVA+0x1000, pteR|pteW|pteD)
	m.e.PGD = testPGD
	program := []uint32{ldrX2X1, ldrX3X1at8, strX3X1at16, addX1by32, ldrX2X1, svc}
	for round := range uint64(3) {
		for _, at := range []uint64{0xff0, 0xff8, 0xfe0, 0x100, 0xfe8, 0x1000, 0xfd0} {
			at += dataVA
			m.put(at, 1)
			m.put(at+8, round<<32|at)
			m.put(at+16, 0)
			m.put(at+32, at)
			m.setReg(1, at)
			m.setReg(2, 0)
			if n := m.run(program...); n != 5 {
				t.Fatalf("at %#x: %d instructions", at, n)
			}
			m.want("x1", m.reg(1), at+32)
			m.want("x2", m.reg(2), at)
			m.want("x3", m.reg(3), round<<32|at)
			m.want("the stored value", m.get(at+16), round<<32|at)
		}
	}
}

// The base changes by constants between the accesses, by the accesses
// themselves too, and then to something else.
func TestSharedLookupMoves(t *testing.T) {
	m := newMachine(t)
	m.e.PGD = testPGD
	const at = dataVA + 0x200
	m.put(at, 11)
	m.put(at+8, 12)
	m.put(dataVA+0x900, 13)
	m.setReg(1, at)
	m.setReg(4, dataVA+0x900)
	m.run(
		ldrX2X1, ldrX3X1at8,
		addX1by32,
		stpPreX1,
		0xaa0403e1, // mov x1, x4
		ldrX2X1,
		ldrX3X1at8,
		svc)
	m.want("x1", m.reg(1), dataVA+0x900)
	m.want("x2", m.reg(2), 13)
	m.want("the first stored", m.get(at+16), 11)
	m.want("the second stored", m.get(at+24), 12)
}

// The page of a shared lookup takes no stores: the fault is the store's,
// with the loads before it done, and the block goes on from the store.
func TestSharedLookupFaults(t *testing.T) {
	m := newMachine(t)
	const va = dataVA + 0x5000
	m.mapPage(va, pteR)
	m.e.PGD = testPGD
	m.put(va, 5)
	m.put(va+8, 6)
	at := m.phys(codeVA)
	for i, w := range []uint32{ldrX2X1, ldrX3X1at8, strX3X1at16, svc} {
		binary.LittleEndian.PutUint32(m.ram[at+4*uint64(i):], w)
	}
	m.setReg(1, va)
	const budget = 1 << 20
	binary.LittleEndian.PutUint64(m.ram[testCPU+CPUBudget:], budget)
	binary.LittleEndian.PutUint64(m.ram[testRegs+RegPC:], codeVA)
	_, event := m.e.Run(testCPU, testRegs, true)
	ev := m.ram[testCPU+CPUEvent:]
	if access, addr := binary.LittleEndian.Uint32(ev[4:]), binary.LittleEndian.Uint64(ev[8:]); event != evFault || m.pc() != codeVA+8 || access != accessWrite || addr != va+16 {
		t.Fatalf("event %d at %#x, access %d at %#x", event, m.pc(), access, addr)
	}
	m.want("x2", m.reg(2), 5)
	m.want("x3", m.reg(3), 6)
	m.want("the budget", binary.LittleEndian.Uint64(m.ram[testCPU+CPUBudget:]), budget-2)
	pte := m.pteAt(va)
	binary.LittleEndian.PutUint64(m.ram[pte:], binary.LittleEndian.Uint64(m.ram[pte:])|pteW|pteD)
	m.e.Flush(va, va+0x1000)
	if _, event := m.e.Run(testCPU, testRegs, true); event != EvSyscall {
		t.Fatalf("event %d at %#x", event, m.pc())
	}
	m.want("the stored value", m.get(va+16), 6)
	m.want("the budget at the end", binary.LittleEndian.Uint64(m.ram[testCPU+CPUBudget:]), budget-4)
}

// A read of the counter leaves translated code for the clock alone: the
// block goes on after it, with everything else as it was.
func TestCounter(t *testing.T) {
	m := newMachine(t)
	now := uint64(1000)
	NewInterpreter(m.ram, m.e).SetClock(func() uint64 { now += 10; return now })
	m.e.PGD = testPGD
	m.setReg(1, dataVA+0x100)
	m.put(dataVA+0x100, 7)
	m.put(dataVA+0x108, 8)
	m.setReg(9, 5)
	n := m.run(
		0xf1001529, // subs x9, x9, #5
		ldrX2X1,
		0xd53be040, // mrs x0, cntvct_el0
		0xd53be04b, // mrs x11, cntvct_el0
		0xd53be05f, // mrs xzr, cntvct_el0
		ldrX3X1at8,
		0x9a9f17ea, // cset x10, eq
		svc)
	m.want("instructions", n, 7)
	m.want("x0", m.reg(0), 1010)
	m.want("x11", m.reg(11), 1020)
	m.want("x2", m.reg(2), 7)
	m.want("x3", m.reg(3), 8)
	m.want("x10", m.reg(10), 1)
	if m.e.Stats.Enters > 6 || m.stepped != 0 {
		t.Errorf("entered %d times, %d instructions for the interpreter", m.e.Stats.Enters, m.stepped)
	}
}
