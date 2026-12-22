package x64

import x "golang.org/x/arch/x86/x86asm"

// How the translator writes an instruction that it translates.
const (
	kNone = iota // not at all: the interpreter runs it

	// Written again with the registers and the address that the host has
	// for the guest's. The kind says what the two register fields hold.
	kInt  // general registers
	kSSE  // XMM registers
	kXG   // an XMM register, and a general register or memory that is read
	kXGw  // an XMM register, and a general register or memory that is written
	kGX   // a general register that is written, and an XMM register or memory
	kSame // no operand bytes, and only registers that the host has in place

	// Made of other instructions.
	kLea
	kNop
	kPush
	kPop
	kLeave
	kCall
	kRet
	kJmp
	kJcc
	kDiv
	kRep
	kVex   // general registers in three places, behind a VEX prefix
	kAVX   // an instruction of AVX or AVX2 (translate_avx_amd64.go)
	kEVEX  // an instruction of AVX-512 (translate_avx_amd64.go)
	kTouch // reaches for memory and does nothing with it
	kMXCSR // loads the control and status of SSE
	kClock // reads the clock, which is Go's
	kMoffs // MOV of RAX from or to an address that the instruction has
	kFCW   // stores or loads the control word of x87, which the state has
)

// An opInfo says how one mnemonic is translated. Only what is listed here
// runs on the host: an instruction without an entry may trap there, name
// registers that the host uses for something else, or belong to the kernel.
type opInfo struct {
	kind         uint8
	reads, kills uint8 // flags
	// A memory operand that is the first one: read only, or also written.
	// One that comes later is only ever read.
	store bool
	// Register operands are only read, so that one kept in the state need
	// not be written back.
	ro bool
	// SSE: the bytes of a memory operand, and whether the instruction
	// faults on one that is not aligned to them.
	size  uint8
	align bool
	// The instruction names AH, CH, DH or BH beside memory: it has no
	// encoding with the register that holds an address.
	high bool
}

var ops = func() map[x.Op]opInfo {
	m := map[x.Op]opInfo{}
	set := func(i opInfo, list ...x.Op) {
		for _, op := range list {
			m[op] = i
		}
	}
	set(opInfo{kind: kInt, store: true}, x.MOV, x.NOT, x.XCHG, x.MOVNTI, x.MOVBE)
	set(opInfo{kind: kInt}, x.MOVZX, x.MOVSX, x.MOVSXD, x.BSWAP, x.CRC32)
	set(opInfo{kind: kInt, kills: fAll, store: true}, x.ADD, x.OR, x.AND, x.SUB, x.XOR, x.NEG, x.XADD, x.CMPXCHG)
	set(opInfo{kind: kInt, reads: fC, kills: fAll, store: true}, x.ADC, x.SBB)
	set(opInfo{kind: kInt, kills: fAll, ro: true}, x.CMP, x.TEST)
	set(opInfo{kind: kInt, kills: fAll &^ fC, store: true}, x.INC, x.DEC)
	// The one-operand forms read their operand and write RDX:RAX.
	set(opInfo{kind: kInt, kills: fAll}, x.IMUL, x.MUL, x.BSF, x.BSR, x.TZCNT, x.LZCNT, x.POPCNT)
	set(opInfo{kind: kDiv, kills: fAll}, x.DIV, x.IDIV)
	// A count of zero leaves every flag as it was, so none is known to
	// change: shift says more for a count that is in the instruction.
	set(opInfo{kind: kInt, store: true}, x.SHL, x.SHR, x.SAR, x.ROL, x.ROR, x.SHLD, x.SHRD)
	set(opInfo{kind: kInt, reads: fC, store: true}, x.RCL, x.RCR)
	set(opInfo{kind: kInt, kills: fAll &^ fZ, ro: true}, x.BT)
	set(opInfo{kind: kInt, kills: fAll &^ fZ, store: true}, x.BTS, x.BTR, x.BTC)
	set(opInfo{kind: kSame}, x.CBW, x.CWDE, x.CDQE, x.CWD, x.CDQ, x.CQO)
	set(opInfo{kind: kSame, kills: fC}, x.CLC, x.STC)
	set(opInfo{kind: kSame, reads: fC, kills: fC}, x.CMC)
	set(opInfo{kind: kSame, reads: fAll &^ fO}, x.LAHF)
	set(opInfo{kind: kSame, kills: fAll &^ fO}, x.SAHF)
	set(opInfo{kind: kRep, size: 1}, x.STOSB, x.MOVSB)
	set(opInfo{kind: kRep, size: 2}, x.STOSW, x.MOVSW)
	set(opInfo{kind: kRep, size: 4}, x.STOSD, x.MOVSD)
	set(opInfo{kind: kRep, size: 8}, x.STOSQ, x.MOVSQ)
	set(opInfo{kind: kVex, kills: fAll}, OpANDN, OpBEXTR, OpBZHI, OpBLSI, OpBLSMSK, OpBLSR)
	set(opInfo{kind: kVex}, OpMULX, OpPDEP, OpPEXT, OpRORX, OpSARX, OpSHLX, OpSHRX)
	set(opInfo{kind: kTouch}, x.CLFLUSH)
	set(opInfo{kind: kMXCSR}, x.LDMXCSR)
	set(opInfo{kind: kFCW}, x.FNSTCW, x.FLDCW)
	set(opInfo{kind: kSSE, size: 4, store: true}, x.STMXCSR)
	set(opInfo{kind: kLea}, x.LEA)
	set(opInfo{kind: kClock}, x.RDTSC, x.RDTSCP)
	// CLD: translated code runs with the direction flag clear (usable).
	set(opInfo{kind: kNop}, x.CLD, x.NOP, x.PAUSE, x.LFENCE, x.MFENCE, x.SFENCE,
		x.PREFETCHT0, x.PREFETCHT1, x.PREFETCHT2, x.PREFETCHNTA, x.PREFETCHW)
	set(opInfo{kind: kPush}, x.PUSH)
	set(opInfo{kind: kPop}, x.POP)
	set(opInfo{kind: kLeave}, x.LEAVE)
	set(opInfo{kind: kCall}, x.CALL)
	set(opInfo{kind: kRet}, x.RET)
	set(opInfo{kind: kJmp}, x.JMP)
	for op := x.JA; op <= x.JS; op++ {
		if op != x.JCXZ && op != x.JECXZ && op != x.JMP && op != x.JRCXZ {
			m[op] = opInfo{kind: kJcc, reads: fAll}
		}
	}
	// What a condition reads is in its opcode: condFlags.
	for op := x.CMOVA; op <= x.CMOVS; op++ {
		m[op] = opInfo{kind: kInt, reads: fAll}
	}
	for op := x.SETA; op <= x.SETS; op++ {
		m[op] = opInfo{kind: kInt, reads: fAll, store: true}
	}

	// SSE, on all 128 bits of an operand that has to be aligned if it is
	// in memory.
	packed := opInfo{kind: kSSE, size: 16, align: true}
	set(packed, x.ADDPS, x.ADDPD, x.SUBPS, x.SUBPD, x.MULPS, x.MULPD, x.DIVPS, x.DIVPD,
		x.MINPS, x.MINPD, x.MAXPS, x.MAXPD, x.SQRTPS, x.SQRTPD, x.RSQRTPS, x.RCPPS,
		x.ANDPS, x.ANDPD, x.ANDNPS, x.ANDNPD, x.ORPS, x.ORPD, x.XORPS, x.XORPD,
		x.CMPPS, x.CMPPD, x.SHUFPS, x.SHUFPD, x.UNPCKLPS, x.UNPCKLPD, x.UNPCKHPS, x.UNPCKHPD,
		x.CVTDQ2PS, x.CVTPS2DQ, x.CVTTPS2DQ, x.CVTPD2DQ, x.CVTTPD2DQ, x.CVTPD2PS,
		x.HADDPS, x.HADDPD, x.HSUBPS, x.HSUBPD, x.ADDSUBPS, x.ADDSUBPD, x.MOVSHDUP, x.MOVSLDUP,
		x.PADDB, x.PADDW, x.PADDD, x.PADDQ, x.PADDSB, x.PADDSW, x.PADDUSB, x.PADDUSW,
		x.PSUBB, x.PSUBW, x.PSUBD, x.PSUBQ, x.PSUBSB, x.PSUBSW, x.PSUBUSB, x.PSUBUSW,
		x.PMULLW, x.PMULHW, x.PMULHUW, x.PMULUDQ, x.PMADDWD, x.PSADBW, x.PAVGB, x.PAVGW,
		x.PACKSSWB, x.PACKSSDW, x.PACKUSWB, x.PACKUSDW,
		x.PUNPCKLBW, x.PUNPCKLWD, x.PUNPCKLDQ, x.PUNPCKLQDQ, x.PUNPCKHBW, x.PUNPCKHWD, x.PUNPCKHDQ, x.PUNPCKHQDQ,
		x.PCMPEQB, x.PCMPEQW, x.PCMPEQD, x.PCMPEQQ, x.PCMPGTB, x.PCMPGTW, x.PCMPGTD, x.PCMPGTQ,
		x.PAND, x.PANDN, x.POR, x.PXOR, x.PMINUB, x.PMAXUB, x.PMINSW, x.PMAXSW,
		x.PMINSB, x.PMAXSB, x.PMINSD, x.PMAXSD, x.PMINUW, x.PMAXUW, x.PMINUD, x.PMAXUD,
		x.PSHUFD, x.PSHUFLW, x.PSHUFHW, x.PSHUFB, x.PALIGNR, x.PABSB, x.PABSW, x.PABSD,
		x.PSIGNB, x.PSIGNW, x.PSIGND, x.PHADDW, x.PHADDD, x.PHADDSW, x.PHSUBW, x.PHSUBD, x.PHSUBSW,
		x.PMADDUBSW, x.PMULHRSW, x.PBLENDW, x.PBLENDVB, x.BLENDPS, x.BLENDPD, x.BLENDVPS, x.BLENDVPD,
		x.DPPS, x.DPPD, x.MPSADBW, x.PHMINPOSUW, x.PMULDQ, x.PMULLD, x.ROUNDPS, x.ROUNDPD,
		x.PSLLW, x.PSLLD, x.PSLLQ, x.PSRLW, x.PSRLD, x.PSRLQ, x.PSRAW, x.PSRAD, x.PSLLDQ, x.PSRLDQ,
		x.MOVNTDQA, x.MOVHLPS, x.MOVLHPS)
	set(opInfo{kind: kSSE, size: 16, align: true, kills: fAll}, x.PTEST)
	set(opInfo{kind: kSSE, size: 16, align: true, store: true}, x.MOVAPS, x.MOVAPD, x.MOVDQA, x.MOVNTDQ, x.MOVNTPS, x.MOVNTPD)
	set(opInfo{kind: kSSE, size: 16, store: true}, x.MOVUPS, x.MOVUPD, x.MOVDQU)
	set(opInfo{kind: kSSE, size: 16}, x.LDDQU)
	set(opInfo{kind: kSSE, size: 16, kills: fAll}, x.PCMPESTRI, x.PCMPESTRM, x.PCMPISTRI, x.PCMPISTRM)
	set(opInfo{kind: kSSE, size: 8}, x.CVTDQ2PD, x.CVTPS2PD, x.MOVDDUP, x.PMOVSXBW, x.PMOVSXWD, x.PMOVSXDQ,
		x.PMOVZXBW, x.PMOVZXWD, x.PMOVZXDQ,
		x.ADDSD, x.SUBSD, x.MULSD, x.DIVSD, x.MINSD, x.MAXSD, x.SQRTSD, x.CMPSD_XMM, x.CVTSD2SS, x.ROUNDSD)
	set(opInfo{kind: kSSE, size: 4}, x.PMOVSXBD, x.PMOVSXWQ, x.PMOVZXBD, x.PMOVZXWQ,
		x.ADDSS, x.SUBSS, x.MULSS, x.DIVSS, x.MINSS, x.MAXSS, x.SQRTSS, x.RSQRTSS, x.RCPSS,
		x.CMPSS, x.CVTSS2SD, x.ROUNDSS, x.INSERTPS)
	set(opInfo{kind: kSSE, size: 2}, x.PMOVSXBQ, x.PMOVZXBQ)
	set(opInfo{kind: kSSE, size: 8, kills: fAll}, x.COMISD, x.UCOMISD)
	set(opInfo{kind: kSSE, size: 4, kills: fAll}, x.COMISS, x.UCOMISS)
	set(opInfo{kind: kSSE, size: 8, store: true}, x.MOVSD_XMM, x.MOVLPS, x.MOVLPD, x.MOVHPS, x.MOVHPD)
	set(opInfo{kind: kSSE, size: 4, store: true}, x.MOVSS)
	// With a general register. The memory operand of the first two is as
	// wide as the register would be, which x86asm says; the others say
	// their own.
	set(opInfo{kind: kXG}, x.CVTSI2SS, x.CVTSI2SD)
	set(opInfo{kind: kXG, size: 2}, x.PINSRW)
	set(opInfo{kind: kXG, size: 1}, x.PINSRB)
	set(opInfo{kind: kXG, size: 4}, x.PINSRD)
	set(opInfo{kind: kXG, size: 8}, x.PINSRQ)
	set(opInfo{kind: kXGw, size: 1, store: true}, x.PEXTRB)
	set(opInfo{kind: kXGw, size: 4, store: true}, x.PEXTRD, x.EXTRACTPS)
	set(opInfo{kind: kXGw, size: 8, store: true}, x.PEXTRQ)
	set(opInfo{kind: kGX, size: 8}, x.CVTSD2SI, x.CVTTSD2SI)
	set(opInfo{kind: kGX, size: 4}, x.CVTSS2SI, x.CVTTSS2SI)
	set(opInfo{kind: kGX}, x.MOVMSKPS, x.MOVMSKPD, x.PMOVMSKB)
	// MOVD, MOVQ and PEXTRW have several forms each: SSEForm.
	set(opInfo{kind: kSSE, size: 4, store: true}, x.MOVD)
	set(opInfo{kind: kSSE, size: 8, store: true}, x.MOVQ)
	set(opInfo{kind: kGX, size: 2, store: true}, x.PEXTRW)
	if !hostDotAsInterpreter {
		delete(m, x.DPPS)
		delete(m, x.DPPD)
	}
	return m
}()

// classify says how the translator writes instruction i, whose layout is p.
// The kind is kNone for everything that it leaves to the interpreter.
func classify(i *x.Inst, p *parsed) opInfo {
	if p.evex {
		return classifyEVEX(i, p)
	}
	info, ok := ops[i.Op]
	if !ok || p.vex != (info.kind == kVex || info.kind == kAVX) {
		return opInfo{}
	}
	var mem, high, sp bool
	for _, a := range i.Args {
		switch a := a.(type) {
		case x.Mem:
			mem = true
		case x.Reg:
			switch {
			case a >= x.AH && a <= x.BH:
				high = true
			case a == x.SPB, a == x.SP, a == x.ESP, a == x.RSP:
				sp = true
			case a >= x.AL && a <= x.R15, a >= x.X0 && a <= x.X15, a >= x.Y0 && a <= x.Y15, a >= x.K0 && a <= x.K7:
			default:
				// MMX, x87, segment, control and debug registers.
				return opInfo{}
			}
		}
	}
	if info.kind == kRep {
		// A repeated fill or copy, forwards, with the registers that it
		// names by itself. One that is not repeated is the interpreter's.
		if p.rep == 0 || p.addr32 || p.seg != 0 || p.lock || p.esc != 0 || p.modrm {
			return opInfo{}
		}
		return info
	}
	if i.Op == x.MOV && mem && !p.modrm && p.esc == 0 && p.op >= 0xa0 && p.op <= 0xa3 {
		if p.addr32 || p.seg != 0 || p.lock || p.rep != 0 {
			return opInfo{}
		}
		info = opInfo{kind: kMoffs, size: 8, store: p.op >= 0xa2}
		switch {
		case p.op&1 == 0:
			info.size = 1
		case p.rex&8 != 0:
		case p.opsize:
			info.size = 2
		default:
			info.size = 4
		}
		return info
	}
	if mem != (p.modrm && p.mod != 3) && info.kind != kNop {
		// A memory operand that is not in the operand bytes: an absolute
		// address, or one that the instruction implies.
		return opInfo{}
	}
	if mem && p.addr32 {
		return opInfo{}
	}
	// The operand size prefix means nothing beside REX.W, where compilers
	// use it to pad the code that looks a thread's variable up.
	narrow := p.opsize && p.rex&8 == 0
	// AH, CH, DH and BH have no encoding beside a REX prefix, which the
	// host's registers for an address and for the guest's stack pointer
	// need: only as the guest wrote it, between registers that the host
	// has in place.
	if high && (sp || p.rex != 0 || info.kind != kInt && info.kind != kSame) {
		return opInfo{}
	}
	switch info.kind {
	case kInt:
		info = classifyInt(i, p, info, mem)
		switch {
		case info.kind == kNone, !high:
		case mem:
			info.high = true
		default:
			info.kind = kSame
		}
		return info
	case kSame:
		if p.modrm {
			return opInfo{}
		}
	case kVex:
		if !p.vex || p.vexLP&4 != 0 || !p.modrm {
			return opInfo{}
		}
	case kDiv:
		// The host must not see a division that traps: the translator
		// tests for the two that compilers leave to chance, and only
		// for the sizes they use.
		if !p.modrm || i.DataSize != 32 && i.DataSize != 64 || p.op != 0xf7 {
			return opInfo{}
		}
	case kSSE, kXG, kXGw, kGX:
		return classifySSE(i, p, info, mem)
	case kAVX:
		return classifyAVX(i, p, info, mem)
	case kLea:
		if !mem || narrow {
			return opInfo{}
		}
	case kTouch:
		if !mem || p.esc != 1 || p.op != 0xae || p.reg != 7 || p.rep != 0 || p.lock {
			return opInfo{}
		}
	case kMXCSR:
		if !mem || p.esc != 1 || p.op != 0xae || p.reg != 2 || p.rep != 0 || p.lock || p.opsize {
			return opInfo{}
		}
	case kFCW:
		// d9 /7 and d9 /5, of memory, with no prefix that x87 gives a
		// meaning (FSTCW is FWAIT and FNSTCW, two instructions).
		if !mem || p.esc != 0 || p.op != 0xd9 || p.reg != 7 && p.reg != 5 || p.rep != 0 || p.lock || p.opsize {
			return opInfo{}
		}
	case kPush:
		// A register, a constant or memory, 64 bits wide.
		switch {
		case narrow, p.esc != 0:
			return opInfo{}
		case p.op == 0x68, p.op == 0x6a, p.op&0xf8 == 0x50:
		case p.op == 0xff && p.reg == 6 && mem:
		default:
			return opInfo{}
		}
	case kPop:
		// To a register or to memory.
		switch {
		case narrow, p.esc != 0:
			return opInfo{}
		case p.op&0xf8 == 0x58:
		case p.op == 0x8f && p.reg == 0 && mem:
		default:
			return opInfo{}
		}
	case kLeave:
		if narrow {
			return opInfo{}
		}
	case kCall, kJmp:
		switch {
		case p.esc != 0, narrow:
			return opInfo{}
		case p.op == 0xe8, p.op == 0xe9, p.op == 0xeb:
		case p.op == 0xff && (p.reg == 2 || p.reg == 4):
		default:
			return opInfo{}
		}
	case kRet:
		if narrow || p.op != 0xc3 && p.op != 0xc2 {
			return opInfo{}
		}
	case kJcc:
		if p.opsize || p.esc == 0 && p.op&0xf0 != 0x70 || p.esc == 1 && p.op&0xf0 != 0x80 || p.esc > 1 {
			return opInfo{}
		}
	}
	return info
}

// classifyInt checks the encodings of the general instructions: each
// mnemonic has only the forms that are listed here.
func classifyInt(i *x.Inst, p *parsed, info opInfo, mem bool) opInfo {
	none := opInfo{}
	if p.lock && !mem {
		return none
	}
	switch p.esc {
	case 0:
		switch op := p.op; {
		case op < 0x40 && op&7 < 4: // arithmetic between a register and r/m
		case op < 0x40 && op&7 < 6: // and of the accumulator with a constant
			info.kind = kSame
		case op == 0x63, op == 0x69, op == 0x6b, op >= 0x84 && op <= 0x8b:
		case op >= 0x80 && op <= 0x83 && op != 0x82: // arithmetic with a constant
			if p.reg == 7 {
				info.ro, info.store = true, false
			}
		case op >= 0x90 && op <= 0x97: // xchg with the accumulator
			if p.rep != 0 {
				return none
			}
		case op == 0xa8, op == 0xa9:
			info.kind = kSame
		case op >= 0xb0 && op <= 0xbf, op == 0xc6 && p.reg == 0, op == 0xc7 && p.reg == 0:
		case op == 0xc0, op == 0xc1, op == 0xd0, op == 0xd1: // shifts by a constant
			n := byte(1)
			if op < 0xd0 {
				n = p.b[p.imm]
			}
			n &= byte(countMask(i))
			switch {
			case p.reg == 6:
				return none
			case n == 0:
			case p.reg >= 4:
				info.kills = fAll
			case p.reg < 2:
				info.kills = fC | fO
			default:
				info.kills = fC | fO // through carry: reads it too
			}
		case op == 0xd2, op == 0xd3:
			if p.reg == 6 {
				return none
			}
		case op == 0xf6, op == 0xf7:
			switch p.reg {
			case 0: // test
				info.ro, info.store = true, false
			case 2, 3: // not, neg
			case 4, 5: // mul, imul: the accumulator's, and the operand only read
				info.ro, info.store = true, false
			default:
				return none
			}
		case op == 0xfe, op == 0xff:
			if p.reg > 1 {
				return none
			}
		default:
			return none
		}
	case 1:
		switch op := p.op; {
		case op >= 0x40 && op <= 0x4f:
			info.reads = condFlags(op)
		case op >= 0x90 && op <= 0x9f:
			info.reads = condFlags(op)
		case op == 0xa3, op == 0xab, op == 0xb3, op == 0xbb:
			// A bit of memory by a number in a register may be in
			// another byte than the operand's.
			if mem {
				return none
			}
		case op == 0xa4, op == 0xac: // shld, shrd by a constant
			if p.b[p.imm]&byte(countMask(i)) != 0 {
				info.kills = fAll
			}
		case op == 0xa5, op == 0xad, op == 0xaf, op == 0xb0, op == 0xb1, op == 0xb6, op == 0xb7,
			op == 0xbe, op == 0xbf, op == 0xc0, op == 0xc1, op == 0xc3:
		case op == 0xba:
			if p.reg < 4 {
				return none
			}
			if p.reg == 4 {
				info.ro, info.store = true, false
			}
		case op == 0xb8, op == 0xbc, op == 0xbd: // popcnt, and bsf, bsr, tzcnt, lzcnt
			if op == 0xb8 && p.rep != 0xf3 || p.rep == 0xf2 {
				return none
			}
		case op >= 0xc8 && op <= 0xcf:
		default:
			return none
		}
	case 2:
		// movbe, and crc32 with its prefix.
		if p.op != 0xf0 && p.op != 0xf1 || p.rep == 0xf3 {
			return none
		}
	default:
		return none
	}
	return info
}

// classifySSE checks the forms of the SSE instructions, and settles the
// ones that x86asm gives one name.
func classifySSE(i *x.Inst, p *parsed, info opInfo, mem bool) opInfo {
	none := opInfo{}
	if !p.modrm || p.lock || p.esc == 0 {
		return none
	}
	// Without the 66 prefix most of the packed integer opcodes are MMX,
	// which classify refused by its registers unless both operands are
	// memory and a constant. The floating-point ones have no MMX form.
	switch i.Op {
	case x.MOVD, x.MOVQ:
		switch {
		case p.esc == 1 && p.op == 0x6e && p.opsize && p.rep == 0:
			info.kind, info.store = kXG, false
		case p.esc == 1 && p.op == 0x7e && p.opsize && p.rep == 0:
			info.kind = kXGw
		case p.esc == 1 && p.op == 0x7e && p.rep == 0xf3, p.esc == 1 && p.op == 0xd6 && p.opsize:
			info.size = 8
		default:
			return none
		}
		if info.kind != kSSE {
			info.size = 4
			if p.rex&8 != 0 {
				info.size = 8
			}
		}
	case x.PEXTRW:
		switch {
		case p.esc == 1 && p.op == 0xc5 && p.opsize && !mem:
			info.store = false
		case p.esc == 3 && p.op == 0x15 && p.opsize:
			info.kind = kXGw
		default:
			return none
		}
	case x.PINSRW:
		if !p.opsize {
			return none
		}
	case x.CVTSI2SS, x.CVTSI2SD:
		info.size = 4
		if p.rex&8 != 0 {
			info.size = 8
		}
	case x.MOVHLPS, x.MOVLHPS, x.MOVMSKPS, x.MOVMSKPD, x.PMOVMSKB:
		if mem {
			return none
		}
	case x.STMXCSR:
		if !mem || p.opsize || p.rep != 0 || p.op != 0xae || p.reg != 3 {
			return none
		}
	case x.MOVLPS, x.MOVLPD, x.MOVHPS, x.MOVHPD, x.MOVNTDQ, x.MOVNTPS, x.MOVNTPD, x.MOVNTDQA, x.LDDQU:
		if !mem {
			return none
		}
	}
	// The integer instructions of the 0f map are MMX without a prefix.
	if p.esc == 1 && !p.opsize && p.rep == 0 {
		switch op := p.op; {
		case op >= 0x60 && op <= 0x7f, op >= 0xd0, op == 0xc4, op == 0xc5:
			return none
		}
	}
	if (p.esc == 2 || p.esc == 3) && !p.opsize {
		return none
	}
	// A memory operand that is not the first is only read.
	if _, first := i.Args[0].(x.Mem); !first {
		info.store = false
	}
	return info
}
