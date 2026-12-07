package x64

import "encoding/binary"

// The host's registers by number. Translated code keeps most of the guest's
// general registers in the host register of the same number, so that an
// instruction which names only those is the guest's own bytes.
const (
	hRAX, hRCX, hRDX, hRBX, hRSP, hRBP, hRSI, hRDI = 0, 1, 2, 3, 4, 5, 6, 7

	hC  = 11 // scratch: RAX while RAX holds the flags
	hSP = 12 // the guest's stack pointer: the host's own stays the host's
	hSt = 13 // the engine's state: the address of state.slot
	hA  = 14 // scratch: the address of a load or store
	hB  = 15 // scratch
)

// home is where each guest register is while translated code runs: a host
// register, or homed for one that is kept in the state. The host has three
// registers to work with and one for the state, which leaves five of the
// guest's without one.
const homed = 0xff

// Which five is a matter of what code names least. Of R8 to R15, what a C
// compiler makes names R12 and R13 most, and a Java virtual machine R10:
// those three have host registers.
var home = [16]uint8{
	hRAX, hRCX, hRDX, hRBX, hSP, hRBP, hRSI, hRDI,
	homed, homed, 10, homed, 8, 9, homed, homed,
}

// An opnd is a register, or memory at base + index<<scale + disp, or
// memory relative to the end of the instruction, whose displacement the
// translator fills in when the instruction is whole (translator.vc).
type opnd struct {
	mem   bool
	reg   uint8 // the register, or the base
	index uint8
	scale uint8
	disp  int32
	rip   bool
}

const noReg = 0xfe

func xr(r uint8) opnd                { return opnd{reg: r, index: noReg} }
func xm(base uint8, disp int32) opnd { return opnd{mem: true, reg: base, index: noReg, disp: disp} }
func xmi(base, index, scale uint8, disp int32) opnd {
	return opnd{mem: true, reg: base, index: index, scale: scale, disp: disp}
}

// asm collects the bytes of one piece of host code.
type asm struct{ b []byte }

func (a *asm) raw(b ...byte) { a.b = append(a.b, b...) }
func (a *asm) imm32(v int32) { a.b = binary.LittleEndian.AppendUint32(a.b, uint32(v)) }

// rex returns the prefix for an instruction with these operands. A memory
// operand without a base has the index and a 32-bit displacement.
func rexOf(w bool, reg uint8, rm opnd) byte {
	rex := byte(0x40)
	if w {
		rex |= 8
	}
	if reg != noReg && reg >= 8 {
		rex |= 4
	}
	if rm.mem && rm.index != noReg && rm.index >= 8 {
		rex |= 2
	}
	if rm.reg != noReg && rm.reg >= 8 {
		rex |= 1
	}
	return rex
}

// ins emits an instruction with a ModRM byte: prefix, REX, opcode, operands.
func (a *asm) ins(pre byte, w bool, reg uint8, rm opnd, op ...byte) {
	if pre != 0 {
		a.b = append(a.b, pre)
	}
	if rex := rexOf(w, reg, rm); rex != 0x40 {
		a.b = append(a.b, rex)
	}
	a.b = append(a.b, op...)
	a.modrm(reg, rm)
}

// modrm emits the operand bytes of an instruction.
func (a *asm) modrm(reg uint8, rm opnd) { a.modrmScaled(reg, rm, 1) }

// modrmScaled is modrm for an instruction whose displacement of 8 bits is
// a multiple of n, as EVEX has it: a displacement that is not one takes 32
// bits.
func (a *asm) modrmScaled(reg uint8, rm opnd, n int32) {
	reg &= 7
	if !rm.mem {
		a.b = append(a.b, 0xc0|reg<<3|rm.reg&7)
		return
	}
	if rm.rip {
		a.b = append(a.b, reg<<3|5)
		a.imm32(rm.disp)
		return
	}
	if rm.reg == noReg {
		// No base: the index, if any, and 32 bits of displacement.
		index := byte(4)
		if rm.index != noReg {
			index = rm.index & 7
		}
		a.b = append(a.b, reg<<3|4, rm.scale<<6|index<<3|5)
		a.imm32(rm.disp)
		return
	}
	base, mod := rm.reg&7, byte(0x80)
	switch d := rm.disp / n; {
	case rm.disp == 0 && base != 5:
		mod = 0
	case rm.disp%n == 0 && d >= -128 && d <= 127:
		mod = 0x40
	}
	if rm.index != noReg || base == 4 {
		index := byte(4)
		if rm.index != noReg {
			index = rm.index & 7
		}
		a.b = append(a.b, mod|reg<<3|4, rm.scale<<6|index<<3|base)
	} else {
		a.b = append(a.b, mod|reg<<3|base)
	}
	switch mod {
	case 0x40:
		a.b = append(a.b, byte(rm.disp/n))
	case 0x80:
		a.imm32(rm.disp)
	}
}

// None of these changes the flags: translated code keeps the guest's in the
// host's, and what the translator adds around an instruction must leave them
// alone unless it knows that nothing reads them.
func (a *asm) mov(w bool, dst uint8, src opnd)   { a.ins(0, w, dst, src, 0x8b) }
func (a *asm) movTo(w bool, dst opnd, src uint8) { a.ins(0, w, src, dst, 0x89) }
func (a *asm) lea(w bool, dst uint8, m opnd)     { a.ins(0, w, dst, m, 0x8d) }
func (a *asm) movImm(w bool, dst opnd, v int32)  { a.ins(0, w, 0, dst, 0xc7); a.imm32(v) }
func (a *asm) movzx16(dst uint8, src opnd)       { a.ins(0, false, dst, src, 0x0f, 0xb7) }
func (a *asm) xchg(r, s uint8)                   { a.ins(0, true, r, xr(s), 0x87) }

// cmov moves src to dst if condition cc holds, which it reads.
func (a *asm) cmov(cc, dst uint8, src opnd) { a.ins(0, true, dst, src, 0x0f, 0x40|cc) }

// These do.
func (a *asm) alu(op uint8, w bool, dst uint8, src opnd) { a.ins(0, w, dst, src, op<<3|3) }
func (a *asm) aluImm(op uint8, w bool, dst opnd, v int32) {
	if v >= -128 && v <= 127 {
		a.ins(0, w, op, dst, 0x83)
		a.b = append(a.b, byte(v))
	} else {
		a.ins(0, w, op, dst, 0x81)
		a.imm32(v)
	}
}
func (a *asm) shr(w bool, r uint8, n uint8) { a.ins(0, w, 5, xr(r), 0xc1); a.b = append(a.b, n) }
func (a *asm) sar(w bool, r uint8, n uint8) { a.ins(0, w, 7, xr(r), 0xc1); a.b = append(a.b, n) }
func (a *asm) testImm(r uint8, v int32)     { a.ins(0, true, 0, xr(r), 0xf7); a.imm32(v) }

const (
	aluAdd, aluOr, aluAnd, aluSub, aluXor, aluCmp = 0, 1, 4, 5, 6, 7

	ccB, ccAE, ccE, ccNE, ccA, ccS = 2, 3, 4, 5, 7, 8
)

// Branches. jcc and jmp return where their 32-bit offset is, for bind.
func (a *asm) jcc(cc uint8) int { a.b = append(a.b, 0x0f, 0x80|cc, 0, 0, 0, 0); return len(a.b) - 4 }
func (a *asm) jmp() int         { a.b = append(a.b, 0xe9, 0, 0, 0, 0); return len(a.b) - 4 }
func (a *asm) bind(at int)      { binary.LittleEndian.PutUint32(a.b[at:], uint32(len(a.b)-at-4)) }
func (a *asm) jmpMem(m opnd)    { a.ins(0, false, 4, m, 0xff) }
func (a *asm) jmpReg(r uint8)   { a.ins(0, false, 4, xr(r), 0xff) }

// jmpAbs jumps to a host address from code that will start at base.
func (a *asm) jmpAbs(base, target uintptr) {
	at := a.jmp()
	binary.LittleEndian.PutUint32(a.b[at:], uint32(int64(target)-int64(base)-int64(at)-4))
}

// jrcxz jumps a short way if rcx is zero, and returns where its offset is.
// It is the one branch that reads no flag.
func (a *asm) jrcxz() int { a.b = append(a.b, 0xe3, 0); return len(a.b) - 1 }
func (a *asm) bind8(at int) {
	d := len(a.b) - at - 1
	if d > 127 {
		panic("x64: a short branch too far")
	}
	a.b[at] = byte(d)
}

// rorx rotates src right by n into dst, and changes no flag.
func (a *asm) rorx(dst, src, n uint8) {
	b1 := byte(0xe3) // the 0f 3a map, and no index
	if dst >= 8 {
		b1 &^= 0x80
	}
	if src >= 8 {
		b1 &^= 0x20
	}
	a.raw(0xc4, b1, 0xfb, 0xf0, 0xc0|dst&7<<3|src&7, n)
}

// shiftx is SHLX (pp 1) or SHRX (pp 3) of 64 bits: dst = src shifted by the
// count in a register. Neither reads or changes a flag.
func (a *asm) shiftx(pp byte, dst, src, count uint8) {
	b1 := byte(0xe2) // the 0f 38 map, and no index
	if dst >= 8 {
		b1 &^= 0x80
	}
	if src >= 8 {
		b1 &^= 0x20
	}
	a.raw(0xc4, b1, 0x80|(^count&15)<<3|pp, 0xf7, 0xc0|dst&7<<3|src&7)
}

// movImm32 loads a constant into the low half of a register, with the high
// half clear.
func (a *asm) movImm32(r uint8, v uint32) {
	if r >= 8 {
		a.raw(0x41)
	}
	a.raw(0xb8 | r&7)
	a.imm32(int32(v))
}

// saveFlags puts the six status flags in AX: LAHF and SETO AL. loadFlags is
// the way back, which the overflow of AL plus 0x7f starts.
func (a *asm) saveFlags() { a.raw(0x9f, 0x0f, 0x90, 0xc0) }
func (a *asm) loadFlags() { a.raw(0x04, 0x7f, 0x9e) }

// movdq loads (0x6f) or stores (0x7f) an XMM register without regard to
// alignment.
func (a *asm) movdq(op byte, x uint8, m opnd) { a.ins(0xf3, false, x, m, 0x0f, op) }

// vexIns emits an instruction with a VEX prefix of three bytes: its map m (1
// for 0f, 2 for 0f 38, 3 for 0f 3a), VEX.L and the implied prefix in lp,
// VEX.W, the register that VEX.vvvv names, reg in ModRM.reg and rm for the
// rest.
func (a *asm) vexIns(m, lp byte, w bool, vvvv, reg uint8, rm opnd, op byte) {
	b1 := 0xe0 | m
	if reg != noReg && reg >= 8 {
		b1 &^= 0x80
	}
	if rm.mem && rm.index != noReg && rm.index >= 8 {
		b1 &^= 0x40
	}
	if rm.reg != noReg && rm.reg >= 8 {
		b1 &^= 0x20
	}
	b2 := (^vvvv&15)<<3 | lp
	if w {
		b2 |= 0x80
	}
	a.raw(0xc4, b1, b2, op)
	a.modrm(reg, rm)
}

// movdqy loads (0x6f) or stores (0x7f) a YMM register without regard to
// alignment.
func (a *asm) movdqy(op byte, y uint8, m opnd) { a.vexIns(1, 4|2, false, 0, y, m, op) }

// evex emits an instruction with an EVEX prefix: its map m, its P1 and P2
// as they are, the opcode, reg in ModRM.reg and rm for the rest, which are
// registers 0 to 31, and P0's bits of them. A displacement of 8 bits is a
// multiple of n.
func (a *asm) evex(m, p1, p2 byte, reg uint8, rm opnd, op byte, n int32) {
	p0 := m | 0xf0
	p0 ^= reg & 8 << 4 // R
	p0 ^= reg & 16     // R'
	if rm.mem && rm.index != noReg {
		p0 ^= rm.index & 8 << 3 // X
	} else if !rm.mem {
		p0 ^= rm.reg & 16 << 2 // X: bit 4 of a vector register
	}
	if rm.reg != noReg {
		p0 ^= rm.reg & 8 << 2 // B
	}
	a.raw(0x62, p0, p1, p2, op)
	a.modrmScaled(reg, rm, n)
}

// evexIns emits an instruction with an EVEX prefix, of 512 bits and with
// no opmask: its map m, the implied prefix pp (1 for 66, 2 for F3, 3 for
// F2), EVEX.W, the register that EVEX.V'vvvv names, and reg and rm as
// evex has them. A displacement of 8 bits is a multiple of the 64 bytes
// of the vector.
func (a *asm) evexIns(m, pp byte, w bool, vvvv, reg uint8, rm opnd, op byte) {
	p1 := (^vvvv&15)<<3 | 4 | pp
	if w {
		p1 |= 0x80
	}
	p2 := byte(0x40) | (^vvvv&16)>>1 // L'L of 512 bits, V'
	a.evex(m, p1, p2, reg, rm, op, 64)
}

// kmov loads (0x90) or stores (0x91) an opmask register: KMOVQ.
func (a *asm) kmov(op byte, k uint8, m opnd) { a.vexIns(1, 0, true, 0, k, m, op) }

// movdqz loads (0x6f) or stores (0x7f) a ZMM register without regard to
// alignment: VMOVDQU64.
func (a *asm) movdqz(op byte, z uint8, m opnd) { a.evexIns(1, 2, true, 0, z, m, op) }

// mxcsr stores (3) or loads (2) the control and status of SSE.
func (a *asm) mxcsr(ext uint8, m opnd) { a.ins(0, false, ext, m, 0x0f, 0xae) }
