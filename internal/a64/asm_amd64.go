package a64

import "encoding/binary"

// The x86-64 registers by number.
const (
	rax, rcx, rdx, rbx, rsp, rbp, rsi, rdi = 0, 1, 2, 3, 4, 5, 6, 7

	xSt   = rbx // the engine's state: the address of state.tlb
	xRegs = rbp // the task's struct kw_regs
	xLeft = rdi // the instructions left: every block counts down, none through memory
)

// pins are the guest registers that translated code keeps in host registers
// instead of in struct kw_regs, 31 being the stack pointer: the ones that
// code names most, for what a Debian guest and a Java virtual machine run.
// The host registers are R8 to R15, so that the low byte of each is a
// register with the encoding that every other of its sizes has. RAX, RCX,
// RDX and RSI stay scratch.
var pins = [...]struct{ guest, host uint8 }{
	{0, 8}, {1, 9}, {2, 10}, {3, 11}, {4, 12}, {8, 13}, {19, 14}, {31, 15},
}

// pinOf is the host register of each guest register, or 0 for none.
var pinOf = func() (m [32]uint8) {
	for _, p := range pins {
		m[p.guest] = p.host
	}
	return
}()

// The two-operand arithmetic of x86, numbered as its opcodes are.
const (
	xAdd, xOr, xAdc, xSbb, xAnd, xSub, xXor, xCmp = 0, 1, 2, 3, 4, 5, 6, 7
	// Shifts and rotates.
	xRol, xRor, xShl, xShr, xSar = 0, 1, 4, 5, 7
	// Conditions.
	ccO, ccNO, ccB, ccAE, ccE, ccNE, ccBE, ccA, ccS, ccNS, ccP, ccL, ccGE, ccLE, ccG = 0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 12, 13, 14, 15
)

// An opnd is a register, or memory at base + index<<scale + disp.
type opnd struct {
	mem   bool
	reg   uint8 // the register, or the base
	index uint8
	scale uint8
	disp  int32
}

const noIndex = 0xff

func xr(r uint8) opnd                { return opnd{reg: r, index: noIndex} }
func xm(base uint8, disp int32) opnd { return opnd{mem: true, reg: base, index: noIndex, disp: disp} }
func xmi(base, index, scale uint8, disp int32) opnd {
	return opnd{mem: true, reg: base, index: index, scale: scale, disp: disp}
}

// x86 collects the bytes of one piece of host code. flags says whether
// EFLAGS still hold what the translator last put there: every instruction
// that changes them clears it.
type x86 struct {
	b     []byte
	flags bool
	// rsi says that an instruction may have changed RSI, where a block has
	// the page of its last lookup (lookup.go), since it was last clear.
	rsi bool
}

func (a *x86) raw(b ...byte) { a.b = append(a.b, b...) }
func (a *x86) imm32(v int32) { a.b = binary.LittleEndian.AppendUint32(a.b, uint32(v)) }

// ins emits an instruction with a ModRM byte: prefix, REX, opcode, operands.
// Byte operands are only ever AL, CL and DL, which need no REX, or the low
// byte of R8 to R15, which has the one that any use of them has.
func (a *x86) ins(pre byte, w bool, reg uint8, rm opnd, op ...byte) {
	if pre != 0 {
		a.b = append(a.b, pre)
	}
	rex := byte(0x40)
	if w {
		rex |= 8
	}
	if reg >= 8 {
		rex |= 4
	}
	if rm.mem && rm.index != noIndex && rm.index >= 8 {
		rex |= 2
	}
	if rm.reg >= 8 {
		rex |= 1
	}
	if rex != 0x40 {
		a.b = append(a.b, rex)
	}
	a.b = append(a.b, op...)
	if reg == rsi {
		switch op[len(op)-1] {
		case 0x81, 0x83, 0xc1, 0xd3, 0xf7, 0xba: // reg is part of the opcode
		default:
			a.rsi = true
		}
	}
	if !rm.mem && rm.reg == rsi {
		a.rsi = true
	}
	a.modrm(reg, rm)
}

// modrm emits the operand bytes of an instruction.
func (a *x86) modrm(reg uint8, rm opnd) {
	reg &= 7
	if !rm.mem {
		a.b = append(a.b, 0xc0|reg<<3|rm.reg&7)
		return
	}
	base, mod := rm.reg&7, byte(0x80)
	switch {
	case rm.disp == 0 && base != 5:
		mod = 0
	case rm.disp >= -128 && rm.disp <= 127:
		mod = 0x40
	}
	if rm.index != noIndex || base == 4 {
		index := byte(4)
		if rm.index != noIndex {
			index = rm.index & 7
		}
		a.b = append(a.b, mod|reg<<3|4, rm.scale<<6|index<<3|base)
	} else {
		a.b = append(a.b, mod|reg<<3|base)
	}
	switch mod {
	case 0x40:
		a.b = append(a.b, byte(rm.disp))
	case 0x80:
		a.imm32(rm.disp)
	}
}

// sse emits an instruction of the 0F map with its mandatory prefix. reg and
// a register rm may be XMM registers.
func (a *x86) sse(pre byte, w bool, reg uint8, rm opnd, op byte) { a.ins(pre, w, reg, rm, 0x0f, op) }

// fma emits a scalar fused multiply-add of the 0F38 map: reg = reg (+ or -)
// v * rm, for registers below 8.
func (a *x86) fma(double bool, op byte, reg, v uint8, rm opnd) {
	b2 := byte(0x01) | (^v&0xf)<<3 // the 66 prefix
	if double {
		b2 |= 0x80
	}
	a.b = append(a.b, 0xc4, 0xe2, b2, op)
	a.modrm(reg, rm)
}

// vex66 emits an instruction of VEX.128.66 and W0 with no second source,
// of the map 0F38 (2) or 0F3A (3): F16C's conversions. reg and rm are as
// ins has them.
func (a *x86) vex66(m byte, op byte, reg uint8, rm opnd) {
	b1 := 0xe0 | m // R, X and B inverted: none of R8 to R15
	if reg >= 8 {
		b1 &^= 0x80
	}
	if rm.mem && rm.index != noIndex && rm.index >= 8 {
		b1 &^= 0x40
	}
	if rm.reg >= 8 {
		b1 &^= 0x20
	}
	a.b = append(a.b, 0xc4, b1, 0x79, op) // vvvv 1111, L 0, pp 66
	a.modrm(reg, rm)
}

// bit is bts (5), btr (6) or btc (7) of one bit.
func (a *x86) bit(ext uint8, w bool, x opnd, n uint8) {
	a.flags = false
	a.ins(0, w, ext, x, 0x0f, 0xba)
	a.b = append(a.b, n)
}

// mxcsr stores (3) or loads (2) the control and status of SSE.
func (a *x86) mxcsr(ext uint8, m opnd) { a.ins(0, false, ext, m, 0x0f, 0xae) }

// Moves leave the flags alone.
func (a *x86) mov(w bool, dst uint8, src opnd)   { a.ins(0, w, dst, src, 0x8b) }
func (a *x86) movTo(w bool, dst opnd, src uint8) { a.ins(0, w, src, dst, 0x89) }
func (a *x86) mov8To(dst opnd, src uint8)        { a.ins(0, false, src, dst, 0x88) }
func (a *x86) mov16To(dst opnd, src uint8)       { a.ins(0x66, false, src, dst, 0x89) }
func (a *x86) movImm(w bool, dst opnd, v int32)  { a.ins(0, w, 0, dst, 0xc7); a.imm32(v) }
func (a *x86) mov16Imm(dst opnd, v uint16) {
	a.ins(0x66, false, 0, dst, 0xc7)
	a.b = append(a.b, byte(v), byte(v>>8))
}

// movAbs loads a constant in the shortest form.
func (a *x86) movAbs(dst uint8, v uint64) {
	a.rsi = a.rsi || dst == rsi
	switch {
	case v <= 0xffffffff:
		if dst >= 8 {
			a.b = append(a.b, 0x41)
		}
		a.b = append(a.b, 0xb8|dst&7)
		a.imm32(int32(v))
	case int64(v) == int64(int32(v)):
		a.movImm(true, xr(dst), int32(v))
	default:
		a.b = append(a.b, 0x48|dst>>3, 0xb8|dst&7)
		a.b = binary.LittleEndian.AppendUint64(a.b, v)
	}
}

func (a *x86) lea(w bool, dst uint8, m opnd)       { a.ins(0, w, dst, m, 0x8d) }
func (a *x86) movzx8(dst uint8, src opnd)          { a.ins(0, false, dst, src, 0x0f, 0xb6) }
func (a *x86) movzx16(dst uint8, src opnd)         { a.ins(0, false, dst, src, 0x0f, 0xb7) }
func (a *x86) movsx8(w bool, dst uint8, src opnd)  { a.ins(0, w, dst, src, 0x0f, 0xbe) }
func (a *x86) movsx16(w bool, dst uint8, src opnd) { a.ins(0, w, dst, src, 0x0f, 0xbf) }
func (a *x86) movsxd(dst uint8, src opnd)          { a.ins(0, true, dst, src, 0x63) }
func (a *x86) cmov(cc uint8, w bool, dst uint8, src opnd) {
	a.ins(0, w, dst, src, 0x0f, 0x40|cc)
}
func (a *x86) not(w bool, x opnd) { a.ins(0, w, 2, x, 0xf7) }
func (a *x86) bswap(w bool, r uint8) {
	if w {
		a.b = append(a.b, 0x48|r>>3)
	} else if r >= 8 {
		a.b = append(a.b, 0x41)
	}
	a.b = append(a.b, 0x0f, 0xc8|r&7)
}

// The rest changes the flags.
func (a *x86) alu(op uint8, w bool, dst uint8, src opnd) {
	a.flags = false
	a.ins(0, w, dst, src, op<<3|3)
}
func (a *x86) aluTo(op uint8, w bool, dst opnd, src uint8) {
	a.flags = false
	a.ins(0, w, src, dst, op<<3|1)
}
func (a *x86) aluImm(op uint8, w bool, dst opnd, v int32) {
	a.flags = false
	if v >= -128 && v <= 127 {
		a.ins(0, w, op, dst, 0x83)
		a.b = append(a.b, byte(v))
	} else {
		a.ins(0, w, op, dst, 0x81)
		a.imm32(v)
	}
}
func (a *x86) test(w bool, x opnd, r uint8) { a.flags = false; a.ins(0, w, r, x, 0x85) }

// unary is neg (3), mul (4), imul (5), div (6) or idiv (7).
func (a *x86) unary(ext uint8, w bool, x opnd)  { a.flags = false; a.ins(0, w, ext, x, 0xf7) }
func (a *x86) imul(w bool, dst uint8, src opnd) { a.flags = false; a.ins(0, w, dst, src, 0x0f, 0xaf) }
func (a *x86) shift(kind uint8, w bool, x opnd, n uint8) {
	if n != 0 {
		a.flags = false
		a.ins(0, w, kind, x, 0xc1)
		a.b = append(a.b, n)
	}
}
func (a *x86) shiftCL(kind uint8, w bool, x opnd) { a.flags = false; a.ins(0, w, kind, x, 0xd3) }
func (a *x86) shrd(w bool, dst opnd, src uint8, n uint8) {
	a.flags = false
	a.ins(0, w, src, dst, 0x0f, 0xac)
	a.b = append(a.b, n)
}
func (a *x86) bsr(w bool, dst uint8, src opnd) { a.flags = false; a.ins(0, w, dst, src, 0x0f, 0xbd) }
func (a *x86) bt(w bool, x opnd, bit uint8) {
	a.flags = false
	a.ins(0, w, 4, x, 0x0f, 0xba)
	a.b = append(a.b, bit)
}

// Branches. jcc and jmp return where their 32-bit offset is, for bind.
func (a *x86) jcc(cc uint8) int { a.b = append(a.b, 0x0f, 0x80|cc, 0, 0, 0, 0); return len(a.b) - 4 }
func (a *x86) jmp() int         { a.b = append(a.b, 0xe9, 0, 0, 0, 0); return len(a.b) - 4 }
func (a *x86) bind(at int)      { binary.LittleEndian.PutUint32(a.b[at:], uint32(len(a.b)-at-4)) }
func (a *x86) jmpMem(m opnd)    { a.ins(0, false, 4, m, 0xff) }

// jmpAbs jumps to a host address from code that will start at base.
func (a *x86) jmpAbs(base, target uintptr) {
	at := a.jmp()
	binary.LittleEndian.PutUint32(a.b[at:], uint32(int64(target)-int64(base)-int64(at)-4))
}
