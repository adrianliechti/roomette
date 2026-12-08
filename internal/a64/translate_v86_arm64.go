package a64

import "github.com/adrianliechti/roomette/internal/host"

// The instructions of ARMv8.1 to ARMv8.6 that the interpreter (cpu.go and
// the exec files, with pauth.go) runs, on an AArch64 host.
//
// What computes on registers alone and the processor has is copied: RDM,
// DotProd and the flag instructions. Pointer authentication is never: the
// host has keys of its own. Its code is always zero here, so an instruction
// of it leaves a pointer whose bits 55 to 48 are zero as it is, and that is
// all that translated code looks at; the reference makes the rest. The
// loads and stores are the plain ones of the host, as ordered accesses are
// with one CPU, and with barriers among several.

// hostExt are the instructions that translated code copies where the
// processor has them.
type hostExt struct {
	rdm, dotProd, flagM, flagM2 bool
	fp                          uint64 // the extensions of isaV86FP
	rpres                       bool   // FRECPE and FRSQRTE of singles are 12 bits exact under FPCR.AH
}

var hostHas = hostV86()

// hostV86 says which of the instructions of ARMv8.1 to ARMv8.5 that
// translated code copies the processor has.
func hostV86() (h hostExt) {
	p := &host.ARM64
	h = hostExt{rdm: p.RDM, dotProd: p.DotProd, flagM: p.FlagM, flagM2: p.FlagM2, rpres: p.RPRES}
	for _, f := range [...]struct {
		has bool
		isa uint64
	}{{p.FP16, IsaFP16}, {p.FHM, IsaFHM}, {p.JSCVT, isaJSCVT}, {p.FCMA, IsaFCMA}, {p.FRINTTS, IsaFRINTTS}, {p.BF16, IsaBF16}, {p.AFP, IsaAFP}} {
		if f.has {
			h.fp |= f.isa
		}
	}
	return h
}

// v86 translates the instructions of the extensions. done says that inst is
// one of them, or one that the reference has to run because the guest does
// not have its extension; ok and end are then one's.
func (t *translator) v86(inst uint32) (ok, end, done bool) {
	isa := t.e.isa
	mark, lates := t.pos(), len(t.late)
	rd := uint8(inst & 31)
	switch {
	case inst&0xfffff01f == 0xd503201f: // hints
		if isa&IsaPAuth == 0 || !PacHint(inst) {
			return false, false, false
		}
		ok = t.pacCheck(uint8(HintReg(inst)), false)
	case inst&0xffff0000 == 0xdac10000: // pacia to autdzb, xpaci, xpacd
		op := inst >> 10 & 0x3f
		ok = isa&IsaPAuth != 0 && op < 18 && (op < 8 || inst>>5&31 == 31) && t.pacCheck(rd, false)
	case inst&0xffe0fc00 == 0x9ac03000: // pacga: zero
		if ok = isa&IsaPAuth != 0; ok {
			t.setReg(rd, func(h uint32) { t.movReg(h, rZR) })
		}
	case inst&0xfe1f0800 == 0xd61f0800: // braa and the others
		ok = t.pacBranch(inst)
		end = ok
	case inst&0xff200400 == 0xf8200400: // ldraa, ldrab
		w, plain := LdraWord(inst)
		if ok = isa&IsaPAuth != 0 && plain; ok {
			t.pacCheck(uint8(inst>>5&31), true)
			m, _ := DecodeMem(w)
			ok = t.memV86(w, m, lates)
		}
	case isLDAPR(inst):
		ok = isa&IsaLRCPC != 0 && t.atomic(ldaprWord(inst))
	case inst&0x3f200c00 == 0x19000000: // ldapur, stlur
		w, plain := RcpcWord(inst)
		if ok = isa&IsaLRCPC2 != 0 && plain; ok {
			m, _ := DecodeMem(w)
			// Among several CPUs a plain access with barriers: a full
			// one before and after STLUR, which waits for what is
			// before it and is in memory before a load that acquires
			// after it reads; one for loads after LDAPUR.
			store := inst>>22&3 == 0
			if t.e.shared && store {
				t.emit(0xd5033bbf) // dmb ish
			}
			if size := inst >> 30; size != 0 {
				// Misaligned is the reference's, which knows LSE2.
				t.addImm(rT1, t.baseReg(m.Base, rT0), m.Disp)
				t.aligned(rT1, size)
			}
			ok = t.memV86(w, m, lates)
			if ok && t.e.shared {
				if store {
					t.emit(0xd5033bbf) // dmb ish
				} else {
					t.emit(0xd50339bf) // dmb ishld
				}
			}
		}
	case inst == 0xd500401f: // cfinv
		if ok = isa&isaFlagM != 0 && hostHas.flagM; ok {
			t.emit(inst)
		}
	case inst == 0xd500403f, inst == 0xd500405f: // xaflag, axflag
		if ok = isa&isaFlagM2 != 0 && hostHas.flagM2; ok {
			t.emit(inst)
		}
	case inst&0xffe07c10 == 0xba000400, inst&0xffffbc1f == 0x3a00080d: // rmif, setf8, setf16
		ok = isa&isaFlagM != 0 && hostHas.flagM && t.rename(inst, []use{uRn})
	case inst == 0xd50330ff: // sb: nothing on one CPU
		ok = isa&isaSB != 0
	case inst&^31 == 0xd50b7c20, inst&^31 == 0xd50b7d20: // dc cvap, dc cvadp: as dc cvac
		ok = isa&isaDPB != 0 && (inst&^31 == 0xd50b7c20 || isa&isaDPB2 != 0) && t.system(0xd50b7a20|inst&31)
	case inst&^0x100 == 0xd503405f, inst&^0x20001f == 0xd51b42a0: // msr dit, #imm; msr dit, xt; mrs xt, dit
		if ok = isa&isaDIT != 0; ok {
			t.dit(inst)
		}
	case isRDMDot(inst):
		size := inst >> 22 & 3
		if inst>>24&1 == 0 && inst>>11&15 == 2 || inst>>24&1 != 0 && inst>>12&15 == 14 {
			ok = isa&IsaDotProd != 0 && hostHas.dotProd && size == 2
		} else {
			ok = isa&IsaRDM != 0 && hostHas.rdm && (size == 1 || size == 2)
		}
		ok = ok && t.rename(inst, nil)
	default:
		return false, false, false
	}
	if !ok {
		t.cut(mark, lates)
		end = false
	}
	return ok, end, true
}

// baseReg is the host register with guest register g as the base of an
// access: 31 is the stack pointer.
func (t *translator) baseReg(g uint8, scratch uint32) uint32 {
	if g == 31 {
		return rSP
	}
	return t.getReg(g, scratch)
}

// memV86 is mem for a load or store that stands for another instruction:
// one that spans two pages is made by the engine, as the other's is.
func (t *translator) memV86(w uint32, m memOp, lates int) bool {
	if !t.mem(w, m) {
		return false
	}
	for i := lates; i < len(t.late); i++ {
		t.late[i].after = t.pos()
	}
	return true
}

// pacCheck leaves the instruction to the reference unless the pointer in
// guest register g has zeros in bits 55 to 48. Register 31 is the stack
// pointer if sp, else zero, which needs no check.
func (t *translator) pacCheck(g uint8, sp bool) bool {
	if g == 31 && !sp {
		return true
	}
	t.emit(0x92501c00 | t.baseReg(g, rT0)<<5 | rT1) // and x17, xg, #0x00ff000000000000
	t.late = append(t.late, late{kind: lateStep, branch: t.cbnz(rT1), k: t.n, pc: t.pc})
	return true
}

// pacBranch translates BRAA, BLRAA, RETAA and the others as BR, BLR and RET
// of a target that authenticates as it is.
func (t *translator) pacBranch(inst uint32) bool {
	rn := uint8(inst >> 5 & 31)
	switch {
	case t.e.isa&IsaPAuth == 0:
		return false
	case inst&0xfffff800 == 0xd71f0800, inst&0xfffff800 == 0xd73f0800: // braa, blraa
	case inst&0xfffff81f == 0xd61f081f, inst&0xfffff81f == 0xd63f081f: // braaz, blraaz
	case inst&0xfffffbff == 0xd65f0bff: // retaa
		rn = 30
	default:
		return false
	}
	t.movReg(rT0, t.getReg(rn, rT0))
	t.emit(0x92501c00 | rT0<<5 | rT1) // and x17, x16, #0x00ff000000000000
	t.late = append(t.late, late{kind: lateStep, branch: t.cbnz(rT1), k: t.n, pc: t.pc})
	if inst>>21&1 != 0 {
		t.setReg(30, func(h uint32) { t.pcConst(h, t.pc+4, rT1) })
	}
	t.n++
	t.probe()
	return true
}

// dit translates MSR DIT and MRS of it: PSTATE.DIT is a word of struct
// kw_regs.
func (t *translator) dit(inst uint32) {
	const and = 0x92680000 // and xd, xn, #1<<24
	switch {
	case inst&^0x100 == 0xd503405f:
		t.movConst(rT1, uint64(inst>>8&1)<<24)
	case inst>>21&1 == 0:
		t.emit(and | t.getReg(uint8(inst&31), rT0)<<5 | rT1)
	default:
		t.loadSlot(rT0, slotRegs)
		t.ldrW(rT0, rT0, regPSTATE)
		t.setReg(uint8(inst&31), func(h uint32) { t.emit(and | rT0<<5 | h) })
		return
	}
	t.loadSlot(rT0, slotRegs)
	t.strW(rT1, rT0, regPSTATE)
}
