//go:build arm64 || amd64

package a64

import "testing"

// host runs the guest from codeVA as the kernel's adapter does: the engine,
// and the interpreter for what the engine leaves to it, or the interpreter
// alone. It returns the first event that is not the end of a slice.
func (m *machine) host(alone bool, code ...uint32) int {
	m.t.Helper()
	m.code(codeVA, code...)
	m.e.SetPGD(testPGD)
	var ref *Interpreter
	if alone {
		ref = NewInterpreter(m.ram, nil)
	} else {
		ref = NewInterpreter(m.ram, m.e)
	}
	le.PutUint64(m.ram[testCPU+CPUBudget:], 1<<20)
	le.PutUint64(m.ram[testRegs+RegPC:], codeVA)
	for i := range 1000 {
		steps, event := uint64(1<<20), -1
		if !alone {
			steps, event = m.e.Run(testCPU, testRegs, i == 0)
		}
		if event < 0 {
			event = ref.Run(testCPU, testRegs, max(steps, 1))
		}
		if event != EvBudget {
			return event
		}
	}
	m.t.Fatal("the guest did not stop")
	return 0
}

// mode names how host runs the guest.
func mode(alone bool) string {
	if alone {
		return "interpreter"
	}
	return "engine"
}

// A branch ignores the top byte of its target where bit 55 is clear, as
// Linux sets TCR_EL1.TBI0: OCaml 5 returns through return addresses that it
// marked with bit 60. The registers keep their tags.
func TestTaggedBranch(t *testing.T) {
	for _, alone := range []bool{false, true} {
		m := newMachine(t)
		if ev := m.host(alone,
			0xd2e20001, // mov x1, #1<<60
			0x10000129, // adr x9, f
			0xaa010129, // orr x9, x9, x1
			0xd63f0120, // blr x9
			0xd2ffe002, // mov x2, #0xff<<56
			0x1000008a, // adr x10, g
			0xaa02014a, // orr x10, x10, x2
			0xd61f0140, // br x10
			0xd4200020, // brk #1
			svc,        // g:
			0xaa0103de, // f: orr x30, x30, x1
			0xd2800540, // mov x0, #42
			0xd65f03c0, // ret
		); ev != EvSyscall {
			t.Fatalf("%s: event %d at %#x", mode(alone), ev, m.pc())
		}
		m.want(mode(alone)+" pc", m.pc(), codeVA+0x28)
		m.want(mode(alone)+" x0", m.reg(0), 42)
		m.want(mode(alone)+" x9", m.reg(9), codeVA+0x28|1<<60)
		m.want(mode(alone)+" x10", m.reg(10), codeVA+0x24|0xff<<56)
		m.want(mode(alone)+" x30", m.reg(30), codeVA+0x10|1<<60)
	}
}

// An address whose bit 55 is set keeps its top byte: it is no address of
// user space, and a branch to it faults there.
func TestBranchAboveUserSpace(t *testing.T) {
	const target = codeVA + 0x10 | 1<<55
	for _, alone := range []bool{false, true} {
		m := newMachine(t)
		ev := m.host(alone,
			0xd2e01001, // mov x1, #1<<55
			0x10000069, // adr x9, h
			0xaa010129, // orr x9, x9, x1
			0xd61f0120, // br x9
			svc)        // h:
		c := m.ram[testCPU:]
		if ev != evFault || m.pc() != target || le.Uint32(c[44:]) != 2 || le.Uint64(c[48:]) != target {
			t.Errorf("%s: event %d at %#x, access %d at %#x", mode(alone), ev, m.pc(), le.Uint32(c[44:]), le.Uint64(c[48:]))
		}
	}
}

// Loads, stores and exclusives through a tagged pointer reach the address
// without the tag, whatever the tag; the monitor's key, which has the size
// in the top byte, is the address's.
func TestTaggedData(t *testing.T) {
	for _, alone := range []bool{false, true} {
		m := newMachine(t)
		if ev := m.host(alone,
			0xd2e20001, // mov x1, #1<<60
			0x910003e2, // mov x2, sp
			0xaa010042, // orr x2, x2, x1
			0xd2e0400a, // mov x10, #2<<56
			0x910003eb, // mov x11, sp
			0xaa0b014a, // orr x10, x10, x11
			0xd2824683, // mov x3, #0x1234
			0xf9000443, // str x3, [x2, #8]
			0xf9400440, // ldr x0, [x2, #8]
			0xa9010c43, // stp x3, x3, [x2, #16]
			0xa9411544, // ldp x4, x5, [x10, #16]
			0x885f7c46, // ldxr w6, [x2]
			0x88077c43, // stxr w7, w3, [x2]
			0xc85f7c48, // ldxr x8, [x2]
			0xc8097d40, // stxr w9, x0, [x10]
			svc,
		); ev != EvSyscall {
			t.Fatalf("%s: event %d at %#x", mode(alone), ev, m.pc())
		}
		sp := m.phys(stackVA + 0x800)
		for name, v := range map[string]uint64{
			"x0": m.reg(0), "x4": m.reg(4), "x5": m.reg(5), "x8": m.reg(8),
			"[sp, #8]": le.Uint64(m.ram[sp+8:]), "[sp, #16]": le.Uint64(m.ram[sp+16:]), "[sp]": le.Uint64(m.ram[sp:]),
		} {
			m.want(mode(alone)+" "+name, v, 0x1234)
		}
		m.want(mode(alone)+" stxr w7", m.reg(7), 0)
		m.want(mode(alone)+" stxr w9", m.reg(9), 0)
	}
}

// A load through a tagged pointer to no page faults at the address without
// its tag, as Linux's fault handler takes it.
func TestTaggedFault(t *testing.T) {
	const va = dataVA + 0x10000
	for _, alone := range []bool{false, true} {
		m := newMachine(t)
		m.setReg(2, va)
		ev := m.host(alone,
			0xd2e20001, // mov x1, #1<<60
			0xaa010042, // orr x2, x2, x1
			0xf9400040, // ldr x0, [x2]
			svc)
		c := m.ram[testCPU:]
		if ev != evFault || m.pc() != codeVA+8 || le.Uint32(c[44:]) != accessRead || le.Uint64(c[48:]) != va {
			t.Errorf("%s: event %d at %#x, access %d at %#x", mode(alone), ev, m.pc(), le.Uint32(c[44:]), le.Uint64(c[48:]))
		}
	}
}
