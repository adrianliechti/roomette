package x64

import (
	"fmt"
	"os"

	x "golang.org/x/arch/x86/x86asm"
)

// ExactFlags is ROOMETTE_X64_FLAGS=exact: where translated code stops at a
// fault, the program's flags are what its processor would have left, also
// those that the instructions after it set before any reads them (dead
// flags). Otherwise, which "fast" asks for too, translated code keeps dead
// flags for nobody, and a signal handler or a debugger that looks at them
// there finds others. The program itself cannot tell.
var ExactFlags = os.Getenv("ROOMETTE_X64_FLAGS") == "exact"

// CheckFlags reports a ROOMETTE_X64_FLAGS that names no way to keep flags,
// which ExactFlags takes for fast.
func CheckFlags() error {
	switch flags := os.Getenv("ROOMETTE_X64_FLAGS"); flags {
	case "", "fast", "exact":
		return nil
	default:
		return fmt.Errorf("ROOMETTE_X64_FLAGS=%s: flags are fast or exact", flags)
	}
}

// The six status flags, as the translators count them.
const (
	fC = 1 << iota
	fP
	fA
	fZ
	fS
	fO
	fAll = fC | fP | fA | fZ | fS | fO
)

// condFlags is what condition cc reads: the low four bits of the opcode of
// a conditional jump, move or set.
func condFlags(cc byte) uint8 {
	return [...]uint8{fO, fC, fZ, fC | fZ, fS, fP, fS | fO, fZ | fS | fO}[cc>>1&7]
}

// CCOf returns the condition that a conditional jump, move or set tests.
func CCOf(op x.Op) (uint32, bool) {
	switch op {
	case x.JO, x.CMOVO, x.SETO:
		return 0, true
	case x.JNO, x.CMOVNO, x.SETNO:
		return 1, true
	case x.JB, x.CMOVB, x.SETB:
		return 2, true
	case x.JAE, x.CMOVAE, x.SETAE:
		return 3, true
	case x.JE, x.CMOVE, x.SETE:
		return 4, true
	case x.JNE, x.CMOVNE, x.SETNE:
		return 5, true
	case x.JBE, x.CMOVBE, x.SETBE:
		return 6, true
	case x.JA, x.CMOVA, x.SETA:
		return 7, true
	case x.JS, x.CMOVS, x.SETS:
		return 8, true
	case x.JNS, x.CMOVNS, x.SETNS:
		return 9, true
	case x.JP, x.CMOVP, x.SETP:
		return 10, true
	case x.JNP, x.CMOVNP, x.SETNP:
		return 11, true
	case x.JL, x.CMOVL, x.SETL:
		return 12, true
	case x.JGE, x.CMOVGE, x.SETGE:
		return 13, true
	case x.JLE, x.CMOVLE, x.SETLE:
		return 14, true
	case x.JG, x.CMOVG, x.SETG:
		return 15, true
	}
	return 0, false
}

// flagEffects says what instruction i does with the status flags: which it
// may read, which it may write, and which it writes whatever its operands
// are (a flag that the instruction leaves undefined counts as written). An
// instruction that it does not know reads and may write every flag.
//
// A jump, a call and a return read every flag: where they go, something
// may read any of them.
func flagEffects(i *x.Inst) (reads, writes, kills uint8) {
	switch i.Op {
	case x.ADD, x.OR, x.AND, x.SUB, x.XOR, x.NEG, x.CMP, x.TEST, x.XADD, x.CMPXCHG,
		x.IMUL, x.MUL, x.DIV, x.IDIV, x.BSF, x.BSR, x.TZCNT, x.LZCNT, x.POPCNT,
		x.PTEST, x.PCMPESTRI, x.PCMPESTRM, x.PCMPISTRI, x.PCMPISTRM,
		x.COMISD, x.UCOMISD, x.COMISS, x.UCOMISS,
		x.VPTEST, x.VTESTPS, x.VTESTPD, x.VPCMPESTRI, x.VPCMPESTRM, x.VPCMPISTRI, x.VPCMPISTRM,
		x.VCOMISD, x.VUCOMISD, x.VCOMISS, x.VUCOMISS,
		x.KORTESTB, x.KORTESTW, x.KORTESTD, x.KORTESTQ, x.KTESTB, x.KTESTW, x.KTESTD, x.KTESTQ,
		OpANDN, OpBEXTR, OpBZHI, OpBLSI, OpBLSMSK, OpBLSR:
		return 0, fAll, fAll
	case x.ADC, x.SBB:
		return fC, fAll, fAll
	case x.INC, x.DEC:
		return 0, fAll &^ fC, fAll &^ fC
	case x.BT, x.BTS, x.BTR, x.BTC:
		return 0, fAll &^ fZ, fAll &^ fZ
	case x.CLC, x.STC:
		return 0, fC, fC
	case x.CMC:
		return fC, fC, fC
	case x.SAHF:
		return 0, fAll &^ fO, fAll &^ fO
	case x.CMPXCHG8B, x.CMPXCHG16B:
		return 0, fZ, fZ
	case x.SHL, x.SHR, x.SAR, x.ROL, x.ROR, x.SHLD, x.SHRD:
		some := uint8(fAll)
		if i.Op == x.ROL || i.Op == x.ROR {
			some = fC | fO
		}
		var count x.Arg
		for _, a := range i.Args {
			if a != nil {
				count = a
			}
		}
		imm, ok := count.(x.Imm)
		if !ok {
			// By CL: a count of zero changes nothing.
			return 0, some, 0
		}
		if imm&countMask(i) == 0 {
			return 0, 0, 0
		}
		return 0, some, some
	case x.RCL, x.RCR:
		return fC, fC | fO, 0
	case x.JMP, x.JRCXZ, x.JECXZ, x.JCXZ, x.CALL, x.RET:
		return fAll, 0, 0
	case x.MOV, x.MOVZX, x.MOVSX, x.MOVSXD, x.LEA, x.PUSH, x.POP, x.LEAVE, x.XCHG, x.BSWAP, x.NOT,
		x.CBW, x.CWDE, x.CDQE, x.CWD, x.CDQ, x.CQO, x.MOVBE, x.MOVNTI, x.CRC32, x.CLD,
		x.NOP, x.PAUSE, x.LFENCE, x.MFENCE, x.SFENCE, x.CLFLUSH,
		x.PREFETCHT0, x.PREFETCHT1, x.PREFETCHT2, x.PREFETCHNTA, x.PREFETCHW,
		x.STOSB, x.STOSW, x.STOSD, x.STOSQ, x.MOVSB, x.MOVSW, x.MOVSD, x.MOVSQ,
		x.LODSB, x.LODSW, x.LODSD, x.LODSQ, x.LDMXCSR, x.STMXCSR, x.VLDMXCSR, x.VSTMXCSR,
		x.VZEROUPPER, x.VZEROALL,
		OpMULX, OpPDEP, OpPEXT, OpRORX, OpSARX, OpSHLX, OpSHRX:
		return 0, 0, 0
	}
	if cc, ok := CCOf(i.Op); ok {
		if i.Op >= x.JA && i.Op <= x.JS {
			return fAll, 0, 0
		}
		return condFlags(byte(cc)), 0, 0
	}
	// What has a vector or an opmask register and is not named above
	// computes with vectors and leaves the flags alone.
	for _, a := range i.Args {
		if r, ok := a.(x.Reg); ok && (r >= x.X0 && r <= x.X31 || r >= x.Y0 && r <= x.Y31 || r >= x.Z0 && r <= x.Z31 || r >= x.K0 && r <= x.K7) {
			return 0, 0, 0
		}
	}
	return fAll, fAll, 0
}

// countMask is what a shift or rotate keeps of its count: six bits for
// an operand of eight bytes, else five. A byte operand is a byte operand
// even where REX.W makes x86asm say that the data is 64 bits.
func countMask(i *x.Inst) x.Imm {
	n := i.MemBytes
	if r, ok := i.Args[0].(x.Reg); ok {
		_, n, _ = RegInfo(r)
	}
	if n == 8 {
		return 63
	}
	return 31
}

// mayFault reports whether instruction i may stop with a fault, or leave a
// block for the interpreter, which may: with ExactFlags the guest's handler
// of the fault sees every flag as the guest's processor would have left it.
func mayFault(i *x.Inst) bool {
	switch i.Op {
	case x.LEA, x.NOP, x.PREFETCHT0, x.PREFETCHT1, x.PREFETCHT2, x.PREFETCHNTA, x.PREFETCHW:
		return false
	case x.PUSH, x.POP, x.CALL, x.RET, x.LEAVE, x.DIV, x.IDIV, x.MASKMOVDQU, x.VMASKMOVDQU,
		x.STOSB, x.STOSW, x.STOSD, x.STOSQ, x.MOVSB, x.MOVSW, x.MOVSD, x.MOVSQ,
		x.LODSB, x.LODSW, x.LODSD, x.LODSQ:
		return true
	}
	for _, a := range i.Args {
		if _, ok := a.(x.Mem); ok {
			return true
		}
	}
	return false
}
