package a64

import "testing"

// translatesFPExtension says whether the translator copies the word.
func translatesFPExtension(w uint32) bool { return hostRegisterOp(w) }

// fallbackExpected says whether translated code leaves the word to the
// interpreter with this FPCR: FRECPE and FRSQRTE of singles under AH where
// the processor has RPRES.
func fallbackExpected(w, fpcr uint32) bool {
	v := w &^ (1<<30 | 1<<29 | 0x3ff)
	return hostHas.rpres && fpcr&FpcrAH != 0 && (v == 0x0ea1d800 || v == 0x1ea1d800)
}

// TestFPCRWithoutHostAFP runs a guest that sets AH and NEP, as on a
// processor with FEAT_AFP and as on one without it: there MSR FPCR and what
// follows it are the interpreter's, and FPCR keeps the guest's bits. Only a
// processor that has FEAT_AFP runs translated code with the two.
func TestFPCRWithoutHostAFP(t *testing.T) {
	saved := hostHas
	defer func() { hostHas = saved }()
	code := []uint32{
		0xd51b4400, // msr fpcr, x0
		0x1e222820, // fadd s0, s1, s2
		0x1e20c063, // fabs s3, s3
		0xd53b4404, // mrs x4, fpcr
		0xd51b4405, // msr fpcr, x5
		0x1e222826, // fadd s6, s1, s2
		0xd53b4407, // mrs x7, fpcr
		svc,
	}
	for _, afp := range []bool{true, false} {
		if afp && saved.fp&IsaAFP == 0 {
			continue
		}
		hostHas.fp = saved.fp &^ IsaAFP
		if afp {
			hostHas.fp = saved.fp | IsaAFP
		}
		m := newMachine(t)
		m.e.SetPGD(testPGD)
		m.code(codeVA, code...)
		m.setReg(0, FpcrAH|FpcrNEP|1<<24) // AH, NEP and FZ
		m.setReg(5, 0)
		regs := m.ram[testRegs:]
		le.PutUint64(regs[RegV+16:], 0x1111111100000001) // a denormal number
		le.PutUint64(regs[RegV+32:], 0x2222222200000000)
		le.PutUint64(regs[RegV+48:], 0x333333337fc00001) // a NaN
		le.PutUint64(m.ram[testCPU+CPUBudget:], 100)
		le.PutUint64(regs[RegPC:], codeVA)
		ref := NewInterpreter(m.ram, m.e)
		for {
			steps, event := m.e.Run(testCPU, testRegs, false)
			if event == EvSyscall {
				break
			}
			if event >= 0 {
				t.Fatalf("event %d", event)
			}
			if ref.Run(testCPU, testRegs, steps) == EvSyscall {
				break
			}
		}
		got := []uint64{le.Uint64(regs[RegV:]), le.Uint64(regs[RegV+48:]), m.reg(4), le.Uint64(regs[RegV+96:]), m.reg(7), uint64(le.Uint32(regs[RegFPSR:]))}
		// NEP keeps v1's upper half in v0, AH the sign of FABS of a NaN.
		// With AH, FZ flushes the denormal sum after rounding (UFC, IXC)
		// and the denormal operand is IDC; v6 has no NEP and no FZ.
		want := []uint64{0x1111111100000000, 0x333333337fc00001, FpcrAH | FpcrNEP | 1<<24, 0x0000000000000001, 0, 0x98}
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("host AFP %v: result %d is %#x, want %#x", afp, i, got[i], want[i])
			}
		}
	}
}
