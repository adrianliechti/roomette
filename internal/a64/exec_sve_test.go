//go:build arm64 || amd64

package a64

import (
	"bytes"
	"testing"
)

// The SVE registers in the frame are as a signal frame's SVE record has them
// from SVE_SIG_REGS_OFFSET on, and NT_ARM_SVE from SVE_PT_SVE_OFFSET, which
// the kernel copies them to and from: Z0..Z31, the V registers, then P0..P15
// and FFR of two bytes each, bit k for byte k of a vector.
func TestSVERegisterLayout(t *testing.T) {
	const pregs = 32 * 16    // __SVE_PREGS_OFFSET(1)
	const ffr = pregs + 16*2 // __SVE_FFR_OFFSET(1)
	if RegP-RegV != pregs || RegFFR-RegV != ffr || regsFrame-RegV != ffr+2 {
		t.Fatalf("P0 at %d, FFR at %d, the end at %d after Z0", RegP-RegV, RegFFR-RegV, regsFrame-RegV)
	}
	m := newMachine(t)
	m.e.SetPGD(testPGD)
	ref := NewInterpreter(m.ram, nil)
	regs := m.ram[testRegs:]
	m.code(codeVA,
		0xe5800023, // str p3, [x1]
		0x2519f004, // rdffr p4.b
		0xe5800424, // str p4, [x1, #1, mul vl]
		0x85804047, // ldr z7, [x2]
	)
	data := m.ram[m.phys(dataVA):]
	z7 := []byte("0123456789abcdef")
	copy(data[64:], z7)
	m.setReg(1, dataVA)
	m.setReg(2, dataVA+64)
	le.PutUint16(regs[RegP+3*2:], 0xa5c3)
	le.PutUint16(regs[RegFFR:], 0x00ff)
	le.PutUint64(regs[RegPC:], codeVA)
	le.PutUint64(m.ram[testCPU+CPUBudget:], 4)
	if ev := ref.Run(testCPU, testRegs, 4); ev != EvBudget || m.pc() != codeVA+16 {
		t.Fatalf("event %d at %#x", ev, m.pc())
	}
	if got := data[:4]; !bytes.Equal(got, []byte{0xc3, 0xa5, 0xff, 0x00}) {
		t.Errorf("P3 and FFR stored as %x", got)
	}
	if got := le.Uint16(regs[RegP+4*2:]); got != 0x00ff {
		t.Errorf("P4 %#x", got)
	}
	if got := regs[RegV+7*16:][:16]; !bytes.Equal(got, z7) {
		t.Errorf("Z7 %q", got)
	}
}

// The first-fault and no-fault loads at the end of the data page, before a
// page that is not mapped, and a store across it: what they load and leave
// in FFR, and that a fault leaves the task as it was, to run again.
func TestSVEFirstFault(t *testing.T) {
	m := newMachine(t)
	m.e.SetPGD(testPGD)
	ref := NewInterpreter(m.ram, nil)
	c, regs := m.ram[testCPU:], m.ram[testRegs:]
	end := m.ram[m.phys(dataVA)+4080:][:16]
	for i := range end {
		end[i] = 0xa0 + byte(i)
	}
	const fill = 0x55
	last := func(n int) []byte { return append(bytes.Clone(end[16-n:]), make([]byte, 16-n)...) } // of the page, then zeros
	for _, tc := range []struct {
		name     string
		word     uint32
		x1       uint64
		z1       [2]uint64
		pg, ffr  uint16
		fault    uint64 // the address of a fault, or 0
		wantFFR  uint16
		wantZ0   []byte
		unstored bool // memory as it was
	}{
		{name: "ldff1b to the end of the page", word: 0xa41f6020, x1: dataVA + 4092, pg: 0xffff, ffr: 0xffff, wantFFR: 0x000f, wantZ0: last(4)},
		{name: "ldff1b of the next page", word: 0xa41f6020, x1: dataVA + 4096, pg: 0xffff, ffr: 0xffff, fault: dataVA + 4096},
		{name: "ldff1b whose first active element faults", word: 0xa41f6020, x1: dataVA + 4092, pg: 0xfff0, ffr: 0xffff, fault: dataVA + 4096},
		{name: "ldff1b leaves FFR cleared", word: 0xa41f6020, x1: dataVA + 4080, pg: 0xffff, ffr: 0x00ff, wantFFR: 0x00ff, wantZ0: end},
		{name: "ldnf1b of the next page", word: 0xa410a020, x1: dataVA + 4096, pg: 0xffff, ffr: 0xffff, wantFFR: 0, wantZ0: make([]byte, 16)},
		{name: "ldnf1b to the end of the page", word: 0xa410a020, x1: dataVA + 4092, pg: 0xffff, ffr: 0xffff, wantFFR: 0x000f, wantZ0: last(4)},
		{name: "ldff1d gather", word: 0xc5a0e020, z1: [2]uint64{dataVA + 4080, dataVA + 4096}, pg: 0xffff, ffr: 0xffff, wantFFR: 0x00ff, wantZ0: append(append([]byte(nil), end[:8]...), make([]byte, 8)...)},
		{name: "ldff1d gather whose first element faults", word: 0xc5a0e020, z1: [2]uint64{dataVA + 4096, dataVA + 4080}, pg: 0xffff, ffr: 0xffff, fault: dataVA + 4096},
		{name: "st1b across the end of the page", word: 0xe400e020, x1: dataVA + 4092, pg: 0xffff, ffr: 0xffff, fault: dataVA + 4096, unstored: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m.code(codeVA, tc.word)
			m.setReg(1, tc.x1)
			before := bytes.Clone(end)
			z0 := bytes.Repeat([]byte{fill}, 16)
			copy(regs[RegV:], z0)
			le.PutUint64(regs[RegV+16:], tc.z1[0])
			le.PutUint64(regs[RegV+24:], tc.z1[1])
			le.PutUint16(regs[RegP:], tc.pg)
			le.PutUint16(regs[RegFFR:], tc.ffr)
			le.PutUint64(regs[RegPC:], codeVA)
			le.PutUint64(c[CPUBudget:], 1)
			ev := ref.Run(testCPU, testRegs, 1)
			ffr, got := le.Uint16(regs[RegFFR:]), regs[RegV:][:16]
			if tc.fault != 0 {
				if ev != evFault || le.Uint64(c[48:]) != tc.fault || m.pc() != codeVA || ffr != tc.ffr || !bytes.Equal(got, z0) {
					t.Fatalf("event %d at %#x, pc %#x, FFR %#x, z0 %x", ev, le.Uint64(c[48:]), m.pc(), ffr, got)
				}
			} else if ev != EvBudget || m.pc() != codeVA+4 || ffr != tc.wantFFR || !bytes.Equal(got, tc.wantZ0) {
				t.Fatalf("event %d, pc %#x, FFR %#x, z0 %x", ev, m.pc(), ffr, got)
			}
			if tc.unstored && !bytes.Equal(end, before) {
				t.Fatalf("stored %x", end)
			}
		})
	}
	// The load whose first element faulted runs once the page is there.
	m.mapPage(dataVA+4096, pteR|pteW|pteD)
	ref.Flush(dataVA+4096, dataVA+8192)
	m.code(codeVA, 0xa41f6020)
	m.setReg(1, dataVA+4092)
	le.PutUint16(regs[RegP:], 0xfff0)
	le.PutUint16(regs[RegFFR:], 0xffff)
	le.PutUint64(regs[RegPC:], codeVA)
	le.PutUint64(c[CPUBudget:], 1)
	if ev := ref.Run(testCPU, testRegs, 1); ev != EvBudget || le.Uint16(regs[RegFFR:]) != 0xffff || !bytes.Equal(regs[RegV:][:16], make([]byte, 16)) {
		t.Fatalf("again: event %d, FFR %#x, z0 %x", ev, le.Uint16(regs[RegFFR:]), regs[RegV:][:16])
	}
}

// A loop of SVE and AdvSIMD instructions on the same registers, which the
// translator leaves the SVE ones of to the interpreter, ends as it does on
// the interpreter alone.
func TestSVEWithTranslator(t *testing.T) {
	code := []uint32{
		0x4f000420, // movi v0.4s, #1
		0x2598e3e0, // ptrue p0.s
		0x04a14001, // index z1.s, #0, #1
		0x04a10000, // loop: add z0.s, z0.s, z1.s
		0x4ea28402, // add v2.4s, v0.4s, v2.4s
		0x04900022, // mul z2.s, p0/m, z2.s, z1.s
		0x25a21c01, // whilelo p1.s, x0, x2
		0xa5404423, // ld1w {z3.s}, p1/z, [x1, x0, lsl #2]
		0x4e20cc43, // fmla v3.4s, v2.4s, v0.4s
		0xe5404423, // st1w {z3.s}, p1, [x1, x0, lsl #2]
		0x04b0e3e0, // incw x0
		0xeb02001f, // cmp x0, x2
		0x54fffee3, // b.lo loop
		svc,
	}
	run := func(translated bool) []byte {
		m := newMachine(t)
		m.e.SetPGD(testPGD)
		ref := NewInterpreter(m.ram, m.e)
		data := m.ram[m.phys(dataVA):][:64]
		for i := range data {
			data[i] = byte(7 * i)
		}
		m.code(codeVA, code...)
		m.setReg(1, dataVA)
		m.setReg(2, 10)
		le.PutUint64(m.ram[testRegs+RegPC:], codeVA)
		le.PutUint64(m.ram[testCPU+CPUBudget:], 1000)
		for {
			event := -1
			steps := uint64(1000)
			if translated {
				steps, event = m.e.Run(testCPU, testRegs, false)
			}
			if event < 0 {
				event = ref.Run(testCPU, testRegs, steps)
			}
			if event == EvSyscall {
				break
			}
			if event != EvBudget || !translated {
				t.Fatalf("event %d at %#x", event, m.pc())
			}
		}
		return append(bytes.Clone(m.ram[testRegs:][:regsFrame]), data...)
	}
	if want, got := run(false), run(true); !bytes.Equal(got, want) {
		t.Errorf("translated:\n%x\ninterpreted:\n%x", got, want)
	}
}

// FTSSEL negates as FNEG does: not a NaN while FPCR.AH is set.
func TestFTSSELWithAH(t *testing.T) {
	m := newMachine(t)
	m.e.SetPGD(testPGD)
	ref, regs := NewInterpreter(m.ram, nil), m.ram[testRegs:]
	m.code(codeVA, 0x04a2b020) // ftssel z0.s, z1.s, z2.s
	for k := range 4 {
		le.PutUint32(regs[RegV+16+4*k:], 0x7fc00001)
		le.PutUint32(regs[RegV+32+4*k:], 2)
	}
	le.PutUint32(regs[RegFPCR:], 1<<1)
	le.PutUint64(regs[RegPC:], codeVA)
	le.PutUint64(m.ram[testCPU+CPUBudget:], 1)
	ref.Run(testCPU, testRegs, 1)
	if got := le.Uint32(regs[RegV:]); got != 0x7fc00001 {
		t.Errorf("ftssel of a NaN with AH: %#x", got)
	}
	le.PutUint32(regs[RegFPCR:], 0)
	le.PutUint64(regs[RegPC:], codeVA)
	le.PutUint64(m.ram[testCPU+CPUBudget:], 1)
	ref.Run(testCPU, testRegs, 1)
	if got := le.Uint32(regs[RegV:]); got != 0xffc00001 {
		t.Errorf("ftssel of a NaN: %#x", got)
	}
}
