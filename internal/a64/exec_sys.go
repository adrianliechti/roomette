package a64

import "github.com/adrianliechti/roomette/internal/host"

// branchSystem runs the branches, the exception-generating instructions
// and the system instructions.
func (s *Interpreter) branchSystem(i uint32) bool {
	switch {
	case i&0x7c000000 == 0x14000000: // B, BL
		if i>>31 != 0 {
			s.r.x[30] = s.pc + 4
		}
		s.next = s.pc + Sextend(uint64(i&0x3ffffff)<<2, 28)
	case i&0x7e000000 == 0x34000000: // CBZ, CBNZ
		v := s.reg(Rd(i), i>>31)
		if (v == 0) != (i>>24&1 != 0) {
			s.next = s.pc + Sextend(uint64(i>>5&0x7ffff)<<2, 21)
		}
	case i&0x7e000000 == 0x36000000: // TBZ, TBNZ
		b := i>>31<<5 | i>>19&31
		if (s.x(Rd(i))>>b&1 != 0) == (i>>24&1 != 0) {
			s.next = s.pc + Sextend(uint64(i>>5&0x3fff)<<2, 16)
		}
	case i&0xff000010 == 0x54000000: // B.cond
		if s.holds(i & 15) {
			s.next = s.pc + Sextend(uint64(i>>5&0x7ffff)<<2, 21)
		}
	case i&0xff000000 == 0xd4000000:
		switch i & 0xffe0001f {
		case 0xd4000001: // SVC
			s.event = EvSyscall
		case 0xd4200000: // BRK
			s.event, s.addr = evBreakpoint, s.pc
		default: // HVC, SMC, HLT, DCPS and the unallocated ones
			return false
		}
	case i&0xffc00000 == 0xd5000000:
		return s.system(i)
	case i&0xfe000000 == 0xd6000000:
		return s.branchRegister(i)
	default:
		return false
	}
	return true
}

// branchRegister runs BR, BLR, RET and their forms that authenticate the
// target.
func (s *Interpreter) branchRegister(i uint32) bool {
	opc, op2, op3, op4, n := i>>21&15, i>>16&31, i>>10&63, i&31, Rn(i)
	if op2 != 31 {
		return false
	}
	var target uint64
	switch {
	case op3 == 0 && op4 == 0 && opc <= 2: // BR, BLR, RET
		target = s.x(n)
	case op3>>1 == 1 && s.has(IsaPAuth):
		keyB := op3&1 != 0
		switch opc {
		case 0, 1: // BRAAZ, BRABZ, BLRAAZ, BLRABZ
			if op4 != 31 {
				return false
			}
		case 2: // RETAA, RETAB
			if n != 31 || op4 != 31 {
				return false
			}
			n = 30
		case 8, 9: // BRAA, BRAB, BLRAA, BLRAB: the modifier is Xm or SP
		default: // ERETAA, ERETAB and the unallocated ones
			return false
		}
		target = auth(s.x(n), false, keyB)
	default: // ERET, DRPS and the unallocated ones
		return false
	}
	if opc&1 != 0 {
		s.r.x[30] = s.pc + 4
	}
	s.next = untag(target)
	return true
}

// system runs the hints, the barriers, the instructions that change PSTATE,
// the cache maintenance that user code may do, and MRS and MSR of the
// registers that user code may read or write.
func (s *Interpreter) system(i uint32) bool {
	l, op0, op1, crn, crm, op2, rt := i>>21&1, i>>19&3, i>>16&7, i>>12&15, i>>8&15, i>>5&7, Rd(i)
	switch {
	case op0 == 0 && l == 0 && crn == 2 && op1 == 3 && rt == 31: // hints
		if s.has(IsaPAuth) && PacHint(i) {
			s.pauthHint(i)
		}
		return true // everything else in the space is a NOP
	case op0 == 0 && l == 0 && crn == 3 && op1 == 3 && rt == 31: // barriers
		switch op2 {
		case 2: // CLREX
			s.ClearReservation()
		case 4, 5: // DSB, DMB: nothing to wait for on one CPU
			if s.shared {
				host.Fence()
			}
		case 6: // ISB
		case 7: // SB
			return crm == 0 && s.has(isaSB)
		default:
			return false
		}
		return true
	case op0 == 0 && l == 0 && crn == 4 && rt == 31:
		return s.pstateImmediate(i)
	case op0 == 1 && l == 0 && op1 == 3 && crn == 7 && op2 == 1:
		return s.cacheMaintenance(crm, s.x(rt))
	case op0 >= 2:
		if l != 0 {
			v, ok := s.readSysreg(i & 0x1fffe0)
			if ok {
				s.setX(rt, v)
			}
			return ok
		}
		return s.writeSysreg(i&0x1fffe0, s.x(rt))
	}
	return false
}

// pstateImmediate runs CFINV, XAFLAG, AXFLAG and MSR DIT, #imm.
func (s *Interpreter) pstateImmediate(i uint32) bool {
	f := s.r.flags
	switch {
	case i == 0xd500401f: // CFINV
		if !s.has(isaFlagM) {
			return false
		}
		s.r.flags = f ^ flagC
	case i == 0xd500403f: // XAFLAG
		if !s.has(isaFlagM2) {
			return false
		}
		z, c := f&flagZ != 0, f&flagC != 0
		s.r.flags = uint32(bit(!c && !z))<<31 | uint32(bit(z && c))<<30 | uint32(bit(c || z))<<29 | uint32(bit(!c && z))<<28
	case i == 0xd500405f: // AXFLAG
		if !s.has(isaFlagM2) {
			return false
		}
		z, c, v := f&flagZ != 0, f&flagC != 0, f&flagV != 0
		s.r.flags = uint32(bit(z || v))<<30 | uint32(bit(c && !v))<<29
	case i&^0x100 == 0xd503405f: // MSR DIT, #imm
		if !s.has(isaDIT) {
			return false
		}
		s.r.pstate = i >> 8 & 1 << 24
	default:
		return false
	}
	return true
}

// cacheMaintenance runs DC and IC by address (CRm selects which) of va.
func (s *Interpreter) cacheMaintenance(crm uint32, va uint64) bool {
	switch crm {
	case 4: // DC ZVA: a block of DCZID_EL0's 64 bytes
		// A fault is at the address that the instruction names, and not
		// where the block begins, which is in the same page.
		if s.page(va, accWrite) != nil {
			var zero [64]byte
			s.write(va&^63, zero[:])
		}
	case 5: // IC IVAU
		if s.fast != nil {
			s.fast.icache(va)
		}
	case 10, 11, 14, 12, 13: // DC CVAC, CVAU, CIVAC, CVAP, CVADP
		if crm == 12 && !s.has(isaDPB) || crm == 13 && !s.has(isaDPB2) {
			return false
		}
		// Nothing to clean, but the page has to be one that may be read.
		s.page(va, accRead)
	default:
		return false
	}
	return true
}

// System registers, as bits 20 to 5 of MRS and MSR have them:
// op0:op1:CRn:CRm:op2.
func sysreg(op0, op1, crn, crm, op2 uint32) uint32 {
	return op0<<19 | op1<<16 | crn<<12 | crm<<8 | op2<<5
}

var (
	RegNZCVSys  = sysreg(3, 3, 4, 2, 0)
	regDIT      = sysreg(3, 3, 4, 2, 5)
	RegFPCRSys  = sysreg(3, 3, 4, 4, 0)
	RegFPSRSys  = sysreg(3, 3, 4, 4, 1)
	RegTPIDR0   = sysreg(3, 3, 13, 0, 2)
	RegTPIDRRO  = sysreg(3, 3, 13, 0, 3)
	RegCTR      = sysreg(3, 3, 0, 0, 1)
	RegDCZID    = sysreg(3, 3, 0, 0, 7)
	RegCNTFRQ   = sysreg(3, 3, 14, 0, 0)
	regCNTVCT   = sysreg(3, 3, 14, 0, 2)
	regMIDR     = sysreg(3, 0, 0, 0, 0)
	regMPIDR    = sysreg(3, 0, 0, 0, 5)
	RegREVIDR   = sysreg(3, 0, 0, 0, 6)
	regPFR0     = sysreg(3, 0, 0, 4, 0)
	regZFR0     = sysreg(3, 0, 0, 4, 4)
	regDFR0     = sysreg(3, 0, 0, 5, 0)
	regISAR0    = sysreg(3, 0, 0, 6, 0)
	regISAR1    = sysreg(3, 0, 0, 6, 1)
	regMMFR0    = sysreg(3, 0, 0, 7, 0)
	regMMFR1    = sysreg(3, 0, 0, 7, 1)
	regMMFR2    = sysreg(3, 0, 0, 7, 2)
	idSpaceLow  = sysreg(3, 0, 0, 2, 0)
	idSpaceHigh = sysreg(3, 0, 0, 8, 0)
)

// fpcrWritable are the FPCR bits that MSR keeps: AHP, DN, FZ, RMode and,
// with their features, FZ16 and FIZ, AH and NEP. No trap is enabled.
func (s *Interpreter) fpcrWritable() uint32 {
	m := uint32(FpcrAHP | FpcrDN | FpcrFZ | FpcrRMode)
	if s.has(IsaFP16) {
		m |= FpcrFZ16
	}
	if s.has(IsaAFP) {
		m |= FpcrFIZ | FpcrAH | FpcrNEP
	}
	return m
}

func (s *Interpreter) readSysreg(reg uint32) (uint64, bool) {
	switch reg {
	case RegNZCVSys:
		return uint64(s.r.flags), true
	case RegFPCRSys:
		return uint64(s.r.fpcr), true
	case RegFPSRSys:
		return uint64(s.r.fpsr), true
	case regDIT:
		return uint64(s.r.pstate & pstateDIT), s.has(isaDIT)
	case RegTPIDR0:
		return s.r.tpidr, true
	case RegTPIDRRO, RegREVIDR:
		return 0, true
	case RegCTR: // 64-byte lines, no aliases in the instruction cache, DIC and IDC clear
		return 0x8444c004, true
	case RegDCZID: // DC ZVA clears 64 bytes
		return 4, true
	case RegCNTFRQ: // the counter counts nanoseconds
		return 1_000_000_000, true
	case regCNTVCT:
		return s.clock(), true
	}
	// The ID registers, which Linux emulates for user code.
	switch reg {
	case regMIDR:
		return 0xf0000, true
	case regMPIDR:
		return 0x80000000, true
	case regDFR0: // the debug architecture of ARMv8.0
		return 6, true
	case regMMFR0: // 4 KiB and 16 KiB granules, 40-bit physical addresses
		return 0x111ff000000, true
	case regPFR0, regZFR0, regISAR0, regISAR1, regMMFR1, regMMFR2:
		return s.idRegister(reg), true
	}
	if reg >= idSpaceLow && reg < idSpaceHigh {
		return 0, true // the rest of the ID space reads as zero
	}
	return 0, false
}

func (s *Interpreter) writeSysreg(reg uint32, v uint64) bool {
	switch reg {
	case RegNZCVSys:
		s.r.flags = uint32(v) & 0xf0000000
	case RegFPCRSys:
		s.r.fpcr = uint32(v) & s.fpcrWritable()
	case RegFPSRSys:
		s.r.fpsr = uint32(v) & FpsrMask
	case regDIT:
		if !s.has(isaDIT) {
			return false
		}
		s.r.pstate = uint32(v) & pstateDIT
	case RegTPIDR0:
		s.r.tpidr = v
	default:
		return false
	}
	return true
}

// idRegister is what Linux shows user code of ID_AA64PFR0_EL1,
// ID_AA64ZFR0_EL1, ID_AA64ISAR0_EL1, ID_AA64ISAR1_EL1, ID_AA64MMFR1_EL1 and
// ID_AA64MMFR2_EL1: the fields of the enabled features. With all of them
// enabled each is what an Apple M4 shows under Linux, but for SVE, which it
// does not have, and the algorithm of pointer authentication, which is
// IMPLEMENTATION DEFINED here.
func (s *Interpreter) idRegister(reg uint32) uint64 {
	has := func(f uint64) uint64 { return bit(s.has(f)) }
	field := func(v uint64, at uint) uint64 { return v << at }
	switch reg {
	case regPFR0: // EL0 and EL1 in AArch64 alone; FP and AdvSIMD, with half precision; SVE; DIT
		return field(1, 0) | field(1, 4) | field(has(IsaFP16), 16) | field(has(IsaFP16), 20) | field(has(IsaSVE), 32) |
			field(has(isaDIT), 48)
	case regZFR0: // SVE's instructions of BF16
		return field(has(IsaSVE|IsaBF16), 20)
	case regISAR0:
		aes := has(IsaAES) + has(IsaAES|IsaPMULL)
		sha2 := has(IsaSHA2) + has(IsaSHA2|IsaSHA512)
		flagm := has(isaFlagM) + has(isaFlagM|isaFlagM2)
		return field(aes, 4) | field(has(IsaSHA1), 8) | field(sha2, 12) | field(has(IsaCRC32), 16) |
			field(2*has(IsaLSE), 20) | field(has(IsaRDM), 28) | field(has(IsaSHA3), 32) |
			field(has(IsaDotProd), 44) | field(has(IsaFHM), 48) | field(flagm, 52)
	case regISAR1:
		dpb := has(isaDPB) + has(isaDPB|isaDPB2)
		rcpc := has(IsaLRCPC) + has(IsaLRCPC|IsaLRCPC2)
		return field(dpb, 0) | field(has(IsaPAuth), 8) | field(has(isaJSCVT), 12) | field(has(IsaFCMA), 16) |
			field(rcpc, 20) | field(has(IsaPAuth), 28) | field(has(IsaFRINTTS), 32) | field(has(isaSB), 36) |
			field(has(IsaBF16), 44)
	case regMMFR1:
		return field(has(IsaAFP), 44)
	case regMMFR2: // AT: LSE2
		return field(has(isaLSE2), 32)
	}
	return 0
}

// pauthHint runs a hint of pointer authentication: PAC* and AUT* of X17
// (with X16) or of X30 (with zero or SP), with the instruction keys, and
// XPACLRI.
func (s *Interpreter) pauthHint(i uint32) {
	op := i >> 5 & 0x7f
	r := HintReg(i)
	v := s.r.x[r]
	switch {
	case op == 7:
		v = strip(v, false)
	case op&4 == 0:
		v = addPAC(v, false)
	default:
		v = auth(v, false, op&2 != 0)
	}
	s.r.x[r] = v
}

// pauthData runs PACIA to AUTDB, their forms with a modifier of zero,
// XPACI and XPACD.
func (s *Interpreter) pauthData(i uint32) bool {
	op := i >> 10 & 63
	if i>>31 == 0 || !s.has(IsaPAuth) || op >= 18 || op >= 8 && Rn(i) != 31 {
		return false
	}
	data := op&2 != 0
	v := s.x(Rd(i))
	switch {
	case op >= 16: // XPACI, XPACD
		v = strip(v, op == 17)
	case op&4 == 0:
		v = addPAC(v, data)
	default:
		v = auth(v, data, op&1 != 0)
	}
	s.setX(Rd(i), v)
	return true
}
