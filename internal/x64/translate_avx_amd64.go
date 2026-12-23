package x64

import (
	"slices"

	x "golang.org/x/arch/x86/x86asm"
	"golang.org/x/sys/cpu"
)

// The instructions of AVX, AVX2 and AVX-512 run as the guest wrote them,
// with the host's registers for the guest's general registers and the
// host's address for a memory operand. The vector and opmask registers
// are the guest's own while translated code runs (emitStubs). What the
// interpreter does not run is the interpreter's here too, so that an
// instruction gives the same whichever runs it; and so are the
// instructions that reach memory at several addresses or at none that the
// operand says: gathers and scatters, the masked loads and stores of AVX,
// and VMASKMOVDQU, which stores at RDI. A masked load or store of AVX-512
// runs here where all of its operand may be read or written, as the
// translator checks; elsewhere the interpreter faults only for the
// elements that the opmask selects.

func init() {
	all := slices.Clone(vexOwn)
	for op := range VEXSSE {
		all = append(all, op)
	}
	all = append(all, opmaskOps...)
	for _, op := range all {
		info := opInfo{kind: kAVX}
		switch op {
		case x.VPGATHERDD, x.VPGATHERDQ, x.VPGATHERQD, x.VPGATHERQQ, x.VGATHERDPS, x.VGATHERDPD, x.VGATHERQPS, x.VGATHERQPD,
			x.VMASKMOVPS, x.VMASKMOVPD, x.VPMASKMOVD, x.VPMASKMOVQ, x.VMASKMOVDQU, x.VLDMXCSR:
			continue
		case x.VDPPS, x.VDPPD:
			if !hostDotAsInterpreter {
				continue
			}
		case x.VPTEST, x.VTESTPS, x.VTESTPD, x.VPCMPESTRI, x.VPCMPESTRM, x.VPCMPISTRI, x.VPCMPISTRM,
			x.VUCOMISS, x.VUCOMISD, x.VCOMISS, x.VCOMISD,
			x.KORTESTB, x.KORTESTW, x.KORTESTD, x.KORTESTQ, x.KTESTB, x.KTESTW, x.KTESTD, x.KTESTQ:
			info.kills = fAll
		case x.VMOVAPS, x.VMOVAPD, x.VMOVDQA, x.VMOVNTPS, x.VMOVNTPD, x.VMOVNTDQ, x.VMOVNTDQA:
			info.align = true
		}
		ops[op] = info
	}
}

// opmaskOps is the VEX instructions of the opmask registers.
var opmaskOps = []x.Op{
	x.KANDB, x.KANDW, x.KANDD, x.KANDQ, x.KANDNB, x.KANDNW, x.KANDND, x.KANDNQ,
	x.KNOTB, x.KNOTW, x.KNOTD, x.KNOTQ, x.KORB, x.KORW, x.KORD, x.KORQ,
	x.KXNORB, x.KXNORW, x.KXNORD, x.KXNORQ, x.KXORB, x.KXORW, x.KXORD, x.KXORQ,
	x.KADDB, x.KADDW, x.KADDD, x.KADDQ, x.KMOVB, x.KMOVW, x.KMOVD, x.KMOVQ,
	x.KORTESTB, x.KORTESTW, x.KORTESTD, x.KORTESTQ, x.KTESTB, x.KTESTW, x.KTESTD, x.KTESTQ,
	x.KUNPCKBW, x.KUNPCKWD, x.KUNPCKDQ, x.KSHIFTLB, x.KSHIFTLW, x.KSHIFTLD, x.KSHIFTLQ,
	x.KSHIFTRB, x.KSHIFTRW, x.KSHIFTRD, x.KSHIFTRQ,
}

// isMaskOp reports whether an instruction is one of AVX-512's with a VEX
// prefix: those of the opmask registers.
func isMaskOp(i *x.Inst, p *parsed) bool {
	if !p.vex || !IsVEX(i) {
		return false
	}
	switch vexFeature(i) {
	case vexAVX512F, vexAVX512DQ, vexAVX512BW:
		return true
	}
	return false
}

// classifyAVX checks an instruction of AVX for the translator: one with a
// memory operand has it in its ModRM byte, and writes it if it is the
// first. What the host has no instruction for is the interpreter's.
func classifyAVX(i *x.Inst, p *parsed, info opInfo, mem bool) opInfo {
	if !p.vex || !IsVEX(i) || !hostYMM() || p.modrm != vexHasModRM(byte(i.Opcode>>16), byte(i.Opcode>>8)) {
		return opInfo{}
	}
	switch vexFeature(i) {
	case vexAVX2:
		if !cpu.X86.HasAVX2 {
			return opInfo{}
		}
	case vexFMA:
		if !cpu.X86.HasFMA {
			return opInfo{}
		}
	case vexF16C:
		if !hostF16C() {
			return opInfo{}
		}
	case vexAVX512F, vexAVX512DQ, vexAVX512BW:
		if !hostZMM() && !lowZMM() {
			return opInfo{}
		}
	}
	if mem {
		info.size = uint8(i.MemBytes)
		_, info.store = i.Args[0].(x.Mem)
	}
	return info
}

// vexGPR says which of the fields of ModRM of a VEX instruction name a
// general register: reg, or rm when it names a register.
func vexGPR(i *x.Inst) (reg, rm bool) {
	switch i.Op {
	case x.VMOVMSKPS, x.VMOVMSKPD, x.VPMOVMSKB, x.VCVTSS2SI, x.VCVTSD2SI, x.VCVTTSS2SI, x.VCVTTSD2SI:
		return true, false
	case x.VPEXTRW:
		if i.Opcode>>16&0xff == 1 {
			return true, false
		}
	case x.KMOVB, x.KMOVW, x.KMOVD, x.KMOVQ:
		if i.Opcode>>8&0xff == 0x93 {
			return true, false
		}
	}
	for _, a := range i.Args {
		if r, ok := a.(x.Reg); ok && r >= x.AL && r <= x.R15 {
			return false, true
		}
	}
	return false, false
}

// avx translates an instruction of AVX or AVX2. Its prefix is always the
// long one, which can say anything about the host's registers.
func (t *translator) avx(ti *tinst) bool {
	p, info := &ti.p, ti.info
	if !p.modrm {
		// VZEROUPPER and VZEROALL.
		t.raw(0xc4, 0xe0|p.esc, p.rex&8<<4|0x78|p.vexLP, p.op)
		return true
	}
	regGPR, rmGPR := vexGPR(&ti.inst)
	var rm opnd
	mem := p.mod != 3
	if mem {
		if g := t.member(); g != nil {
			rm = t.grouped(ti, g)
		} else {
			t.ea(ti)
			t.check(ti, int(info.size), info.store, info.align)
			rm = xm(hA, 0)
		}
	}
	var store [2]back
	backs := store[:0]
	reg := p.regField()
	if regGPR {
		reg, backs = t.field(ti, reg, hB, backs)
	}
	if !mem {
		rm = xr(p.rmField())
		if rmGPR {
			var h uint8
			h, backs = t.field(ti, p.rmField(), hA, backs)
			rm = xr(h)
		}
	}
	t.vexIns(p.esc, p.vexLP, p.rex&8 != 0, p.vvvv, reg, rm, p.op)
	t.raw(p.b[p.imm:]...)
	for _, b := range backs {
		t.movTo(true, b.to, b.from)
	}
	return true
}

// classifyEVEX checks an instruction of AVX-512 for the translator, which
// writes it as avx does one of AVX (avx512): all of them where the host has
// AVX-512, but for gathers and scatters, and for VRCP14 and VRSQRT14
// where the host's give other approximations than the interpreter's.
func classifyEVEX(i *x.Inst, p *parsed) opInfo {
	if !IsEVEX(i) || !hostZMM() && !lowZMM() || !p.modrm {
		return opInfo{}
	}
	f := evexOf(i)
	info := opInfo{kind: kEVEX}
	switch i.Op {
	case x.VPGATHERDD, x.VPGATHERDQ, x.VPGATHERQD, x.VPGATHERQQ, x.VGATHERDPS, x.VGATHERDPD, x.VGATHERQPS, x.VGATHERQPD,
		x.VPSCATTERDD, x.VPSCATTERDQ, x.VPSCATTERQD, x.VPSCATTERQQ, x.VSCATTERDPS, x.VSCATTERDPD, x.VSCATTERQPS, x.VSCATTERQPD:
		return opInfo{}
	case x.VRCP14PS, x.VRCP14PD, x.VRCP14SS, x.VRCP14SD, x.VRSQRT14PS, x.VRSQRT14PD, x.VRSQRT14SS, x.VRSQRT14SD:
		if !hostRcp14AsInterpreter || !hostZMM() {
			return opInfo{}
		}
	case x.VUCOMISS, x.VUCOMISD, x.VCOMISS, x.VCOMISD:
		info.kills = fAll
	}
	if p.mod != 3 {
		if p.addr32 || i.MemBytes == 0 {
			return opInfo{}
		}
		// A displacement of 8 bits counts in units of the operand, which
		// the decoder knows.
		for _, a := range i.Args {
			if m, ok := a.(x.Mem); ok {
				p.disp = int32(m.Disp)
			}
		}
		info.size = uint8(i.MemBytes)
		_, info.store = i.Args[0].(x.Mem)
		info.align = f.flags&efAligned != 0
	}
	if !hostZMM() {
		// What the host's AVX2 has no way to compute is the
		// interpreter's.
		t := translator{planning: true}
		if !t.lowerEVEX(&tinst{inst: *i, p: *p, info: info}) {
			return opInfo{}
		}
	}
	return info
}

// evexGPR says which of the fields of ModRM of an instruction of AVX-512
// name a general register: reg, or rm when it names a register.
func evexGPR(i *x.Inst) (reg, rm bool) {
	f := evexOf(i)
	for _, k := range f.args[:f.n] {
		switch k & 15 {
		case eG, eGq:
			reg = true
		case eE, eEq, eR, eRq:
			rm = true
		}
	}
	return reg, rm
}

// avx512 translates an instruction of AVX-512 as the guest wrote it: P1
// and P2 of its prefix as they are, so its opmask, vector length,
// broadcast or rounding, and registers 0 to 31.
func (t *translator) avx512(ti *tinst) bool {
	p, info := &ti.p, ti.info
	i := &ti.inst
	regGPR, rmGPR := evexGPR(i)
	var rm opnd
	mem := p.mod != 3
	if mem {
		if g := t.member(); g != nil {
			rm = t.grouped(ti, g)
		} else {
			t.ea(ti)
			t.check(ti, int(info.size), info.store, info.align)
			rm = xm(hA, 0)
		}
	}
	var store [2]back
	backs := store[:0]
	reg := p.evexReg()
	if regGPR {
		reg, backs = t.field(ti, p.regField(), hB, backs)
	}
	if !mem {
		rm = xr(p.evexRM())
		if rmGPR {
			var h uint8
			h, backs = t.field(ti, p.rmField(), hA, backs)
			rm = xr(h)
		}
	}
	// A displacement, which only an access in a group has, is written
	// in 32 bits: one of 8 bits would count in units of the operand.
	t.evex(p.esc, p.p1, p.p2, reg, rm, p.op, 1<<16)
	t.raw(p.b[p.imm:]...)
	for _, b := range backs {
		t.movTo(true, b.to, b.from)
	}
	return true
}
