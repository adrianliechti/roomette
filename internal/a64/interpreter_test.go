//go:build arm64 || amd64

package a64

import (
	"bytes"
	"math"
	"testing"
)

func TestInterpreterEvents(t *testing.T) {
	m := newMachine(t)
	m.e.SetPGD(testPGD)
	ref := NewInterpreter(m.ram, nil)
	c := m.ram[testCPU:]
	frame := m.ram[testRegs:]
	const irq = 0x3000
	le.PutUint64(c[16:], irq)
	for _, tc := range []struct {
		name          string
		word          uint32
		pc, budget    uint64
		pending       bool
		event, access int
		addr, retired uint64
	}{
		{"empty", svc, codeVA, 0, false, EvBudget, 0, 0, 0},
		{"pending", svc, codeVA, 0, true, evInterrupt, 0, 0, 0},
		{"svc", svc, codeVA, 1, false, EvSyscall, 0, 0, 1},
		{"breakpoint", 0xd4202460, codeVA, 1, false, evBreakpoint, 0, codeVA, 0},
		{"undefined", 0, codeVA, 1, false, evIllegal, 0, codeVA, 0},
		{"misaligned pc", 0, codeVA + 1, 1, false, evMisaligned, 0, codeVA + 1, 0},
		{"unmapped pc", 0, dataVA + 4096, 1, false, evFault, 2, dataVA + 4096, 0},
		{"unaligned exclusive", 0xc87f0820, codeVA, 1, false, evMisaligned, 0, dataVA + 1, 0}, // ldxp x0, x2: 16 bytes
	} {
		t.Run(tc.name, func(t *testing.T) {
			m.code(codeVA, tc.word)
			m.setReg(1, dataVA+1)
			le.PutUint64(frame[RegPC:], tc.pc)
			le.PutUint64(c[CPUBudget:], tc.budget)
			le.PutUint64(c[CPUICount:], 17)
			le.PutUint32(m.ram[irq:], uint32(bit(tc.pending)))
			event := ref.Run(testCPU, testRegs, tc.budget)
			if event != tc.event || le.Uint32(c[40:]) != uint32(tc.event) || le.Uint32(c[44:]) != uint32(tc.access) || le.Uint64(c[48:]) != tc.addr {
				t.Fatalf("event %d, details %x", event, c[40:64])
			}
			if (tc.event == evIllegal || tc.event == evBreakpoint) && le.Uint64(c[56:]) != uint64(tc.word) {
				t.Fatalf("instruction %#x", le.Uint64(c[56:]))
			}
			if m.pc() != tc.pc+4*tc.retired || le.Uint64(c[32:]) != 17+tc.retired || le.Uint64(c[24:]) != tc.budget-tc.retired {
				t.Fatalf("pc %#x, count %d, budget %d", m.pc(), le.Uint64(c[32:]), le.Uint64(c[24:]))
			}
		})
	}
}

func TestInterpreterCrossPageStore(t *testing.T) {
	m := newMachine(t)
	m.e.SetPGD(testPGD)
	ref := NewInterpreter(m.ram, m.e)
	// STP X0, X1, [X2], #16 writes back only after both pages allow the store.
	m.code(codeVA, 0xa8810440)
	m.setReg(0, 123)
	m.setReg(1, 456)
	m.setReg(2, dataVA+4088)
	target := m.ram[m.phys(dataVA)+4088:][:8]
	copy(target, []byte("original"))
	m.mapPage(dataVA+4096, pteR)
	c := m.ram[testCPU:]
	le.PutUint64(c[24:], 1)
	le.PutUint64(m.ram[testRegs+RegPC:], codeVA)
	if ev := ref.Run(testCPU, testRegs, 1); ev != evFault || le.Uint32(c[44:]) != 1 || le.Uint64(c[48:]) != dataVA+4096 || m.pc() != codeVA || m.reg(2) != dataVA+4088 || !bytes.Equal(target, []byte("original")) {
		t.Fatalf("partial store or incorrect fault: event %d, pc %#x, base %#x, bytes %x", ev, m.pc(), m.reg(2), target)
	}
	p := m.ram[m.pteAt(dataVA+4096):]
	le.PutUint64(p, le.Uint64(p)|pteW|pteD)
	ref.Flush(dataVA+4096, dataVA+8192)
	if ev := ref.Run(testCPU, testRegs, 1); ev != EvBudget || m.reg(2) != dataVA+4104 || le.Uint64(target) != 123 || le.Uint64(m.ram[m.phys(dataVA+4096):]) != 456 {
		t.Fatalf("retry: event %d, base %#x", ev, m.reg(2))
	}
}

// DC ZVA clears the 64 bytes around the address that it names, and faults at
// that address, not where the block begins: in the interpreter, and in
// translated code before and after the page is there.
func TestZeroBlock(t *testing.T) {
	const va = dataVA + 4096 + 0x7b
	for _, translated := range []bool{false, true} {
		m := newMachine(t)
		m.e.SetPGD(testPGD)
		ref := NewInterpreter(m.ram, m.e)
		m.code(codeVA, 0xd50b7421, svc) // dc zva, x1
		m.setReg(1, va)
		c := m.ram[testCPU:]
		run := func() int {
			le.PutUint64(m.ram[testRegs+RegPC:], codeVA)
			le.PutUint64(c[CPUBudget:], 1000)
			if translated {
				if _, event := m.e.Run(testCPU, testRegs, true); event >= 0 {
					return event
				}
			}
			return ref.Run(testCPU, testRegs, 2)
		}
		if ev := run(); ev != evFault || le.Uint32(c[44:]) != accWrite || le.Uint64(c[48:]) != va || m.pc() != codeVA {
			t.Errorf("translated %v: event %d, access %d of %#x at pc %#x", translated, ev, le.Uint32(c[44:]), le.Uint64(c[48:]), m.pc())
		}
		m.mapPage(dataVA+4096, pteR|pteW|pteD)
		page := m.ram[m.phys(dataVA+4096):][:4096]
		for range 2 { // with an entry for the page the second time
			for i := range page {
				page[i] = 0xff
			}
			if ev := run(); ev != EvSyscall {
				t.Fatalf("translated %v: event %d", translated, ev)
			}
			for i, b := range page {
				want := byte(0xff)
				if i&^63 == 0x40 {
					want = 0
				}
				if b != want {
					t.Fatalf("translated %v: byte %#x is %#x", translated, i, b)
				}
			}
		}
	}
}

func TestInterpreterRoundingAndFeatures(t *testing.T) {
	m := newMachine(t)
	m.e.SetPGD(testPGD)
	ref := NewInterpreter(m.ram, nil)
	m.code(codeVA, 0x1e622820, 0x1ac24020) // FADD D0,D1,D2 ; CRC32B W0,W1,W2
	regs := m.ram[testRegs:]
	c := m.ram[testCPU:]
	le.PutUint64(regs[RegV+16:], math.Float64bits(1))
	le.PutUint64(regs[RegV+32:], math.Float64bits(math.Ldexp(1, -54)))
	for mode, want := range []uint64{0x3ff0000000000000, 0x3ff0000000000001, 0x3ff0000000000000, 0x3ff0000000000000} {
		le.PutUint32(regs[RegFPCR:], uint32(mode)<<22)
		le.PutUint32(regs[RegFPSR:], 0)
		le.PutUint64(regs[RegPC:], codeVA)
		le.PutUint64(c[24:], 2)
		if ev := ref.Run(testCPU, testRegs, 1); ev != EvBudget || le.Uint64(regs[RegV:]) != want || le.Uint32(regs[RegFPSR:]) != fpInexact {
			t.Fatalf("mode %d: event %d, result %#x, FPSR %#x", mode, ev, le.Uint64(regs[RegV:]), le.Uint32(regs[RegFPSR:]))
		}
	}
	if mask := ref.SetISA(1 << 6); mask != 0 {
		t.Fatalf("enabled SHA-512 without SHA-256: %#x", mask)
	}
	if ev := ref.Run(testCPU, testRegs, 1); ev != evIllegal || m.pc() != codeVA+4 || le.Uint64(c[56:]) != 0x1ac24020 {
		t.Fatalf("disabled CRC32: event %d at %#x", ev, m.pc())
	}
}

func TestTranslatedInterrupt(t *testing.T) {
	m := newMachine(t)
	m.e.SetPGD(testPGD)
	m.code(codeVA, 0x91000400, svc)
	le.PutUint64(m.ram[testCPU+16:], 0x3000)
	le.PutUint32(m.ram[0x3000:], 1)
	le.PutUint64(m.ram[testCPU+24:], 10)
	le.PutUint64(m.ram[testRegs+RegPC:], codeVA)
	if _, ev := m.e.Run(testCPU, testRegs, true); ev != evInterrupt || m.pc() != codeVA || m.reg(0) != 0 || le.Uint64(m.ram[testCPU+24:]) != 10 {
		t.Fatalf("interrupt: event %d, pc %#x, x0 %d", ev, m.pc(), m.reg(0))
	}
}
