package kernel

import (
	"encoding/binary"

	"golang.org/x/sys/cpu"
)

// The x86-64 machine. RAX, RCX, RDX, RSI and RDI hold values of the operand
// stack and pass arguments (RDI, RSI, RDX, RCX; results in RAX). RBX, R8,
// R9, R12 and R13 belong to locals and survive calls. R10 and R11 are the
// machine's own, R14 is the address of the memory, R15 the context, RBP the
// frame. XMM0 to XMM7 are for floating point and vectors, XMM8 to XMM10 the
// vector instructions' (vector_amd64.go), XMM14 and XMM15 the machine's.
//
// A 32-bit value always has zeros in the upper half of its register, as
// every 32-bit instruction leaves them, so it is an address as it is.
//
// Nothing here that moves or loads a value changes the flags: the compiler
// puts such instructions between a comparison and its branch.

const (
	rax, rcx, rdx, rbx, rsp, rbp, rsi, rdi = 0, 1, 2, 3, 4, 5, 6, 7
	r8, r9, r10, r11, r12, r13, r14, r15   = 8, 9, 10, 11, 12, 13, 14, 15

	scratchMask  = 1<<rax | 1<<rcx | 1<<rdx | 1<<rsi | 1<<rdi
	fscratchMask = 0xff
	tmpReg       = reg(r11)
	tmpReg2      = reg(r10)
	tmpF         = reg(32 + 15)
	iresultReg   = reg(rax)
	fresultReg   = reg(32)
	rMem         = r14
	rCtx         = r15
	cleanI32     = true
	jumpEntry    = 4

	// While the host runs, a task's stack has its registers and then the
	// address it continues at: so many bytes, with the address in that
	// word. The arguments that did not fit in registers follow, the fifth
	// first.
	savedFrame   = 56
	savedReturn  = 6
	stackArgSkip = 4
	hookArgSkip  = 1 // a hook's call from its function is one more address
)

var (
	pinRegs  = []reg{rbx, r8, r9, r12, r13}
	leafRegs []reg // none: the scratch registers are few, and some instructions need theirs
	leafMore []reg
	argRegs  = []reg{rdi, rsi, rdx, rcx}
	fargRegs = []reg{32, 33, 34, 35, 36, 37, 38, 39}
)

// A cond is an x86 condition; c^1 is its opposite.
type cond uint8

const (
	ccO, ccNO, ccB, ccAE, ccE, ccNE, ccBE, ccA cond = 0, 1, 2, 3, 4, 5, 6, 7
	ccS, ccNS, ccP, ccNP, ccL, ccGE, ccLE, ccG cond = 8, 9, 10, 11, 12, 13, 14, 15
	always                                     cond = 0xff
)

var intConds = [...]cond{ccE, ccNE, ccL, ccB, ccG, ccA, ccLE, ccBE, ccGE, ccAE}

type machine struct {
	memMode
	b       []byte
	trapAt  int
	hookAt  int
	unknown byte
	// Where the code jumps to trapAt and calls hookAt: linkStubs writes
	// how far those are, once the code is where it stays (join).
	traps, hooks []int
	switches     int     // the import that switches tasks (Options.Switch), or -1
	natives      []int32 // the context slots of the imports' native code (nativeSlots)
}

// grow makes room for the code of n bytes of function bodies. The room is
// memory that nothing has written to: the code is the first to touch it.
func (m *machine) grow(n int) {
	if room := len(m.b) + 2*n; room > cap(m.b) {
		m.b = append(make([]byte, 0, room), m.b...)
	}
}

// join appends the code of o, which was made on its own, and returns where
// it starts.
func (m *machine) join(o *machine) int {
	base := len(m.b)
	m.b = append(m.b, o.b...)
	for _, at := range o.traps {
		m.traps = append(m.traps, base+at)
	}
	for _, at := range o.hooks {
		m.hooks = append(m.hooks, base+at)
	}
	if m.unknown == 0 {
		m.unknown = o.unknown
	}
	return base
}

// linkStubs makes the jumps to the trap stub and the calls of the hook
// stub reach them.
func (m *machine) linkStubs() {
	for _, at := range m.traps {
		m.link(at, m.trapAt)
	}
	for _, at := range m.hooks {
		m.link(at, m.hookAt)
	}
}

func (m *machine) pos() int        { return len(m.b) }
func (m *machine) raw(b ...byte)   { m.b = append(m.b, b...) }
func (m *machine) imm32(v int32)   { m.b = binary.LittleEndian.AppendUint32(m.b, uint32(v)) }
func (m *machine) put32(at, v int) { binary.LittleEndian.PutUint32(m.b[at:], uint32(v)) }

// An opnd is a register, or memory at base + index<<scale + disp.
type opnd struct {
	mem   bool
	reg   uint8
	index uint8
	scale uint8
	disp  int32
}

const noIndex = 0xff

func xr(r reg) opnd { return opnd{reg: uint8(r) & 15, index: noIndex} }
func xm(base uint8, disp int32) opnd {
	return opnd{mem: true, reg: base, index: noIndex, disp: disp}
}
func frame(off int32) opnd        { return xm(rbp, off) }
func ctxWord(index int32) opnd    { return xm(rCtx, 8*index) }
func memAt(a reg, off int32) opnd { return opnd{mem: true, reg: rMem, index: uint8(a), disp: off} }

// ins emits an instruction with a ModRM byte: prefix, REX, opcode, operands.
// byteRegs says that a register operand is a byte, which for SPL to DIL
// takes a REX of its own.
func (m *machine) ins(pre byte, w bool, reg uint8, rm opnd, byteRegs bool, op ...byte) {
	if pre != 0 {
		m.b = append(m.b, pre)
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
	if rex != 0x40 || byteRegs && (reg >= 4 || !rm.mem && rm.reg >= 4) {
		m.b = append(m.b, rex)
	}
	for _, o := range op {
		m.b = append(m.b, o)
	}
	reg &= 7
	if !rm.mem {
		m.b = append(m.b, 0xc0|reg<<3|rm.reg&7)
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
		m.b = append(m.b, mod|reg<<3|4, rm.scale<<6|index<<3|base)
	} else {
		m.b = append(m.b, mod|reg<<3|base)
	}
	switch mod {
	case 0x40:
		m.b = append(m.b, byte(rm.disp))
	case 0x80:
		m.imm32(rm.disp)
	}
}

func f(r reg) uint8 { return uint8(r) & 15 }

func (m *machine) mov(w bool, d reg, s opnd)   { m.ins(0, w, uint8(d), s, false, 0x8b) }
func (m *machine) movTo(w bool, d opnd, s reg) { m.ins(0, w, uint8(s), d, false, 0x89) }
func (m *machine) alu(op uint8, w bool, d reg, s opnd) {
	m.ins(0, w, uint8(d), s, false, op<<3|3)
}

// The two-operand arithmetic of x86, numbered as its opcodes are.
const xAdd, xOr, xAnd, xSub, xXor, xCmp = 0, 1, 4, 5, 6, 7

func (m *machine) aluImm(op uint8, w bool, d opnd, v int32) {
	if v >= -128 && v <= 127 {
		m.ins(0, w, op, d, false, 0x83)
		m.b = append(m.b, byte(v))
	} else {
		m.ins(0, w, op, d, false, 0x81)
		m.imm32(v)
	}
}

// sse emits an instruction of the 0F map; reg and a register rm may be XMM
// registers.
func (m *machine) sse(pre byte, w bool, reg uint8, rm opnd, op byte) {
	m.ins(pre, w, reg, rm, false, 0x0f, op)
}

func (m *machine) movRR(d, s reg) {
	switch {
	case d == s:
	case d.isF() && s.isF():
		m.sse(0, false, f(d), xr(s), 0x28) // movaps
	case d.isF():
		m.sse(0x66, true, f(d), xr(s), 0x6e) // movq xmm, r
	case s.isF():
		m.sse(0x66, true, f(s), xr(d), 0x7e) // movq r, xmm
	default:
		m.mov(true, d, xr(s))
	}
}

func (m *machine) movImm(d reg, v uint64) {
	switch {
	case v <= 0xffffffff:
		if d >= 8 {
			m.raw(0x41)
		}
		m.raw(0xb8 | byte(d)&7)
		m.imm32(int32(v))
	case int64(v) == int64(int32(v)):
		m.ins(0, true, 0, xr(d), false, 0xc7)
		m.imm32(int32(v))
	default:
		m.raw(0x48|byte(d)>>3, 0xb8|byte(d)&7)
		m.b = binary.LittleEndian.AppendUint64(m.b, v)
	}
}

// word emits a load or store of 8 bytes, of either kind of register.
func (m *machine) word(load bool, r reg, at opnd) {
	switch {
	case r.isF() && load:
		m.sse(0xf2, false, f(r), at, 0x10) // movsd
	case r.isF():
		m.sse(0xf2, false, f(r), at, 0x11)
	case load:
		m.mov(true, r, at)
	default:
		m.movTo(true, at, r)
	}
}

func (m *machine) loadSlot(d reg, off int32, t ValType) {
	if t == V128 {
		m.frameV(true, d, off)
	} else {
		m.word(true, d, frame(off))
	}
}

func (m *machine) storeSlot(s reg, off int32, t ValType) {
	if t == V128 {
		m.frameV(false, s, off)
	} else {
		m.word(false, s, frame(off))
	}
}
func (m *machine) storeOut(r reg, off int32, _ ValType) { m.word(false, r, xm(rsp, off)) }
func (m *machine) zeroSlot(off int32) {
	m.ins(0, true, 0, frame(off), false, 0xc7)
	m.imm32(0)
}

func (m *machine) loadCtx(d reg, index int32, t ValType) {
	switch t {
	case I32:
		m.mov(false, d, ctxWord(index))
	case F32:
		m.sse(0xf3, false, f(d), ctxWord(index), 0x10)
	default:
		m.word(true, d, ctxWord(index))
	}
}

func (m *machine) storeCtx(s reg, index int32, t ValType) {
	switch t {
	case I32:
		m.movTo(false, ctxWord(index), s)
	case F32:
		m.sse(0xf3, false, f(s), ctxWord(index), 0x11)
	default:
		m.word(false, s, ctxWord(index))
	}
}

// Comparisons.

func (m *machine) cmpZero(x reg, w64 bool) cond {
	m.ins(0, w64, uint8(x), xr(x), false, 0x85) // test
	return ccE
}

func (m *machine) cmp(op byte, x, y reg) cond {
	switch {
	case op >= 0x5b:
		// An unordered pair is below, equal and of odd parity at once:
		// "above" and "above or equal" alone say no to it, so less is
		// asked as greater with the operands the other way round. Equal
		// has no condition that does, and is asked as a mask.
		double, kind := op >= 0x61, op-0x5b
		if double {
			kind = op - 0x61
		}
		if kind < 2 {
			pre := byte(0xf3)
			if double {
				pre = 0xf2
			}
			m.movRR(tmpF, x)
			m.sse(pre, false, f(tmpF), xr(y), 0xc2) // cmpss, cmpsd
			m.raw(4 * kind)                         // equal, or not equal
			m.sse(0x66, false, f(tmpF), xr(tmpReg), 0x7e)
			m.ins(0, false, uint8(tmpReg), xr(tmpReg), false, 0x85)
			return ccNE
		}
		pre := byte(0)
		if double {
			pre = 0x66
		}
		if kind == 2 || kind == 4 { // lt, le
			x, y = y, x
		}
		m.sse(pre, false, f(x), xr(y), 0x2e) // ucomiss, ucomisd
		if kind < 4 {
			return ccA
		}
		return ccAE
	case op >= 0x51:
		m.alu(xCmp, true, x, xr(y))
		return intConds[op-0x51]
	}
	m.alu(xCmp, false, x, xr(y))
	return intConds[op-0x46]
}

func (m *machine) cmpImm(op byte, x reg, imm uint64) (cond, bool) {
	if op >= 0x51 {
		if int64(imm) != int64(int32(imm)) {
			return intConds[op-0x51], false
		}
		m.aluImm(xCmp, true, xr(x), int32(imm))
		return intConds[op-0x51], true
	}
	m.aluImm(xCmp, false, xr(x), int32(imm))
	return intConds[op-0x46], true
}

func (m *machine) set(cc cond, d reg) {
	m.ins(0, false, 0, xr(d), true, 0x0f, 0x90|byte(cc)) // setcc
	m.ins(0, false, uint8(d), xr(d), true, 0x0f, 0xb6)   // movzx
}

func (m *machine) jcc(cc cond) int {
	if cc == always {
		m.raw(0xe9, 0, 0, 0, 0)
	} else {
		m.raw(0x0f, 0x80|byte(cc), 0, 0, 0, 0)
	}
	return m.pos() - 4
}

func (m *machine) bind(fx fix, target int) {
	if fx.base >= 0 {
		m.put32(fx.pos, target-fx.base)
	} else {
		m.put32(fx.pos, target-fx.pos-4)
	}
}

// jumpTable jumps to entry x of a table of n+1 entries, the last for every
// x from n on, and returns where the table is.
func (m *machine) jumpTable(x reg, n int) int {
	m.movImm(tmpReg, uint64(n))
	m.alu(xCmp, false, x, xr(tmpReg))
	m.ins(0, false, r11, xr(x), false, 0x0f, 0x42) // cmovb r11d, x
	lea := m.pos()
	m.raw(0x4c, 0x8d, 0x15, 0, 0, 0, 0)                                               // lea r10, [rip + table]
	m.ins(0, true, r11, opnd{mem: true, reg: r10, index: r11, scale: 2}, false, 0x63) // movsxd r11, [r10 + r11*4]
	m.alu(xAdd, true, tmpReg2, xr(tmpReg))
	m.raw(0x41, 0xff, 0xe2) // jmp r10
	base := m.pos()
	m.put32(lea+3, base-lea-7)
	for range n + 1 {
		m.imm32(0)
	}
	return base
}

func (m *machine) call() int { m.raw(0xe8, 0, 0, 0, 0); return m.pos() - 4 }

func (m *machine) callSlot(off int32) { m.ins(0, false, 2, frame(off), false, 0xff) }

// indirect checks that entry x of the table is a function of type typeID
// and writes its address to the frame at off.
func (m *machine) indirect(x reg, typeID uint32, at int32) {
	m.mov(m.table64, tmpReg, xr(x))
	m.alu(xCmp, true, tmpReg, ctxWord(ctxTableLen))
	m.trapIf(ccAE, trapTable)
	m.ins(0, true, 4, xr(tmpReg), false, 0xc1) // shl r11, 4
	m.raw(4)
	m.alu(xAdd, true, tmpReg, ctxWord(ctxTable))
	m.aluImm(xCmp, true, xm(r11, 8), int32(typeID))
	m.trapIf(ccNE, trapTable)
	m.mov(true, tmpReg, xm(r11, 0))
	m.movTo(true, frame(at), tmpReg)
}

func (m *machine) trap(code int) {
	m.raw(0xb8)
	m.imm32(int32(code)) // mov eax, code
	m.raw(0xe9)
	m.traps = append(m.traps, m.pos())
	m.imm32(0)
}

func (m *machine) trapIf(cc cond, code int) {
	m.raw(0x70|byte(cc^1), 10) // over the trap
	m.trap(code)
}

func (m *machine) sel(d, cnd, x, y reg, t ValType) {
	m.ins(0, false, uint8(cnd), xr(cnd), false, 0x85) // test
	m.selCond(d, ccNE, x, y, t)
}

// selCond sets d to x if cc holds and to y otherwise.
func (m *machine) selCond(d reg, cc cond, x, y reg, _ ValType) {
	switch {
	case d.isF():
		if d != x {
			m.movRR(tmpF, x)
			m.movRR(d, y)
			x = tmpF
		} else {
			cc, x = cc^1, y
		}
		m.raw(0x70|byte(cc^1), 0) // over the move
		over := m.pos()
		m.movRR(d, x)
		m.b[over-1] = byte(m.pos() - over)
	case d == x:
		m.ins(0, true, uint8(d), xr(y), false, 0x0f, 0x40|byte(cc^1))
	default:
		m.movRR(d, y)
		m.ins(0, true, uint8(d), xr(x), false, 0x0f, 0x40|byte(cc))
	}
}

// Memory. The address is the memory's plus a, plus off: a 32-bit address
// has nothing above its 32 bits. Of a 64-bit address it is the 32 bits, or
// the bits that count (wide): whatever a is, the sum is inside what the
// memory reserves.

func (m *machine) address(a reg, off uint64) opnd {
	switch {
	case m.wide:
		m.mov(true, tmpReg2, xr(a))
		m.alu(xAnd, true, tmpReg2, ctxWord(ctxMemMask))
		a = tmpReg2
	case m.mem64:
		m.mov(false, tmpReg2, xr(a))
		a = tmpReg2
	}
	if off < 1<<31 {
		return memAt(a, int32(off))
	}
	m.movImm(tmpReg, off)
	m.ins(0, true, uint8(tmpReg), opnd{mem: true, reg: uint8(tmpReg), index: uint8(a)}, false, 0x8d) // lea
	return memAt(tmpReg, 0)
}

func (m *machine) load(op byte, d, a reg, off uint64) {
	at := m.address(a, off)
	r := uint8(d) & 15
	switch op {
	case 0x28, 0x35: // 32 bits
		m.ins(0, false, r, at, false, 0x8b)
	case 0x29:
		m.ins(0, true, r, at, false, 0x8b)
	case 0x2a:
		m.sse(0xf3, false, r, at, 0x10)
	case 0x2b:
		m.sse(0xf2, false, r, at, 0x10)
	case 0x2c:
		m.ins(0, false, r, at, false, 0x0f, 0xbe) // movsx r32, byte
	case 0x2d, 0x31:
		m.ins(0, false, r, at, false, 0x0f, 0xb6) // movzx
	case 0x2e:
		m.ins(0, false, r, at, false, 0x0f, 0xbf)
	case 0x2f, 0x33:
		m.ins(0, false, r, at, false, 0x0f, 0xb7)
	case 0x30:
		m.ins(0, true, r, at, false, 0x0f, 0xbe)
	case 0x32:
		m.ins(0, true, r, at, false, 0x0f, 0xbf)
	case 0x34:
		m.ins(0, true, r, at, false, 0x63) // movsxd
	}
}

func (m *machine) store(op byte, x, a reg, off uint64) {
	at := m.address(a, off)
	r := uint8(x) & 15
	switch op {
	case 0x36, 0x3e:
		m.ins(0, false, r, at, false, 0x89)
	case 0x37:
		m.ins(0, true, r, at, false, 0x89)
	case 0x38:
		m.sse(0xf3, false, r, at, 0x11)
	case 0x39:
		m.sse(0xf2, false, r, at, 0x11)
	case 0x3a, 0x3c:
		m.ins(0, false, r, at, true, 0x88)
	case 0x3b, 0x3d:
		m.ins(0x66, false, r, at, false, 0x89)
	}
}

// One operand.

func (m *machine) un(op byte, d, x reg) {
	w64 := op == 0x79 || op == 0x7a || op == 0x7b
	switch op {
	case 0x67, 0x79: // clz: the highest set bit, or one past the size
		size := int32(32)
		if w64 {
			size = 64
		}
		m.ins(0, w64, r10, xr(x), false, 0x0f, 0xbd) // bsr
		m.movImm(tmpReg, uint64(2*size-1))
		m.ins(0, false, r10, xr(tmpReg), false, 0x0f, 0x44) // cmove
		m.aluImm(xXor, false, xr(tmpReg2), size-1)
		m.mov(false, d, xr(tmpReg2))
	case 0x68, 0x7a: // ctz: the lowest set bit, or the size
		size := uint64(32)
		if w64 {
			size = 64
		}
		m.ins(0, w64, r10, xr(x), false, 0x0f, 0xbc) // bsf
		m.movImm(tmpReg, size)
		m.ins(0, false, r10, xr(tmpReg), false, 0x0f, 0x44)
		m.mov(false, d, xr(tmpReg2))
	case 0x69, 0x7b:
		m.ins(0xf3, w64, uint8(d), xr(x), false, 0x0f, 0xb8) // popcnt
	case 0xa7, 0xad:
		m.mov(false, d, xr(x))
	case 0xac, 0xc4:
		m.ins(0, true, uint8(d), xr(x), false, 0x63) // movsxd
	case 0xc0:
		m.ins(0, false, uint8(d), xr(x), true, 0x0f, 0xbe)
	case 0xc1:
		m.ins(0, false, uint8(d), xr(x), false, 0x0f, 0xbf)
	case 0xc2:
		m.ins(0, true, uint8(d), xr(x), true, 0x0f, 0xbe)
	case 0xc3:
		m.ins(0, true, uint8(d), xr(x), false, 0x0f, 0xbf)
	case 0x8b, 0x8c, 0x99, 0x9a: // abs, neg: the sign bit, cleared or flipped
		double := op >= 0x99
		m.sse(0x66, double, f(x), xr(tmpReg), 0x7e)
		bit, ext := byte(31), uint8(6)
		if double {
			bit = 63
		}
		if op == 0x8c || op == 0x9a {
			ext = 7
		}
		m.ins(0, double, ext, xr(tmpReg), false, 0x0f, 0xba) // btr or btc
		m.raw(bit)
		m.sse(0x66, true, f(d), xr(tmpReg), 0x6e)
	case 0x91:
		m.sse(0xf3, false, f(d), xr(x), 0x51) // sqrtss
	case 0x9f:
		m.sse(0xf2, false, f(d), xr(x), 0x51)
	case 0xb6:
		m.sse(0xf2, false, f(d), xr(x), 0x5a) // cvtsd2ss
	case 0xbb:
		m.sse(0xf3, false, f(d), xr(x), 0x5a) // cvtss2sd
	case 0xbc:
		m.sse(0x66, false, f(x), xr(d), 0x7e) // movd r, xmm
	case 0xbd:
		m.sse(0x66, true, f(x), xr(d), 0x7e)
	case 0xbe:
		m.sse(0x66, false, f(d), xr(x), 0x6e) // movd xmm, r
	case 0xbf:
		m.sse(0x66, true, f(d), xr(x), 0x6e)
	default:
		m.unknown = op
	}
}

// Two operands.

func (m *machine) bin(op byte, d, x, y reg) {
	if op >= 0x92 {
		pre := byte(0xf3)
		if op >= 0xa0 {
			pre, op = 0xf2, op-0xa0+0x92
		}
		if op > 0x95 {
			m.unknown = op
			return
		}
		code := [...]byte{0x58, 0x5c, 0x59, 0x5e}[op-0x92]
		switch {
		case d == x:
		case d == y && (op == 0x92 || op == 0x94):
			y = x
		case d == y:
			m.movRR(tmpF, y)
			m.movRR(d, x)
			y = tmpF
		default:
			m.movRR(d, x)
		}
		m.sse(pre, false, f(d), xr(y), code)
		return
	}
	w64 := op >= 0x7c
	if w64 {
		op -= 0x12
	}
	// into makes d hold x for an operation that works in place, and
	// returns the other operand.
	commute := func(code uint8) {
		switch {
		case d == x:
		case d == y:
			y = x
		default:
			m.mov(w64, d, xr(x))
		}
		m.alu(code, w64, d, xr(y))
	}
	switch op - 0x6a {
	case 0:
		if d != x && d != y {
			m.ins(0, w64, uint8(d), opnd{mem: true, reg: uint8(x), index: uint8(y)}, false, 0x8d) // lea
		} else {
			commute(xAdd)
		}
	case 1:
		switch {
		case d == x:
			m.alu(xSub, w64, d, xr(y))
		case d == y:
			m.ins(0, w64, 3, xr(d), false, 0xf7) // neg
			m.alu(xAdd, w64, d, xr(x))
		default:
			m.mov(w64, d, xr(x))
			m.alu(xSub, w64, d, xr(y))
		}
	case 2:
		switch {
		case d == x:
		case d == y:
			y = x
		default:
			m.mov(w64, d, xr(x))
		}
		m.ins(0, w64, uint8(d), xr(y), false, 0x0f, 0xaf) // imul
	case 3, 4, 5, 6: // div_s, div_u, rem_s, rem_u: in RDX:RAX, whatever else is there
		signed, rem := (op-0x6a)&1 != 0, op-0x6a >= 5
		m.ins(0, w64, uint8(y), xr(y), false, 0x85)
		m.trapIf(ccE, trapDivide)
		m.mov(true, tmpReg, xr(y))
		m.mov(true, tmpReg2, xr(x))
		done := -1
		if signed {
			// By -1 the host would fault for the least number: the
			// quotient is the negation, which overflows for it alone,
			// and the remainder is 0.
			m.aluImm(xCmp, w64, xr(tmpReg), -1)
			m.raw(0x75, 0) // jne to the division
			divide := m.pos()
			if rem {
				m.movImm(tmpReg2, 0)
			} else {
				m.ins(0, w64, 3, xr(tmpReg2), false, 0xf7) // neg
				m.trapIf(ccO, trapOverflow)
			}
			m.raw(0xeb, 0)
			done = m.pos()
			m.b[divide-1] = byte(m.pos() - divide)
		}
		m.raw(0x50, 0x52) // push rax; push rdx
		m.mov(true, rax, xr(tmpReg2))
		if signed {
			if w64 {
				m.raw(0x48)
			}
			m.raw(0x99)                               // cqo, cdq
			m.ins(0, w64, 7, xr(tmpReg), false, 0xf7) // idiv
		} else {
			m.movImm(rdx, 0)
			m.ins(0, w64, 6, xr(tmpReg), false, 0xf7) // div
		}
		if rem {
			m.mov(w64, tmpReg2, xr(rdx))
		} else {
			m.mov(w64, tmpReg2, xr(rax))
		}
		m.raw(0x5a, 0x58) // pop rdx; pop rax
		if done >= 0 {
			m.b[done-1] = byte(m.pos() - done)
		}
		m.mov(w64, d, xr(tmpReg2))
	case 7:
		commute(xAnd)
	case 8:
		commute(xOr)
	case 9:
		commute(xXor)
	default: // shifts and rotates: the count is in CL, whatever else is there
		m.mov(true, tmpReg2, xr(x))
		m.mov(true, tmpReg, xr(rcx))
		m.mov(false, rcx, xr(y))
		ext := [...]uint8{4, 7, 5, 0, 1}[op-0x6a-10]
		m.ins(0, w64, ext, xr(tmpReg2), false, 0xd3)
		m.mov(true, rcx, xr(tmpReg))
		m.mov(w64, d, xr(tmpReg2))
	}
}

func (m *machine) binImm(op byte, d, x reg, imm uint64) bool {
	if op >= 0x92 {
		return false
	}
	w64 := op >= 0x7c
	if w64 {
		op -= 0x12
		if int64(imm) != int64(int32(imm)) && op-0x6a < 10 {
			return false
		}
	}
	v := int32(imm)
	switch op - 0x6a {
	case 0, 1:
		if op-0x6a == 1 {
			if v == -1<<31 {
				return false
			}
			v = -v
		}
		m.ins(0, w64, uint8(d), xm(uint8(x), v), false, 0x8d) // lea d, [x + v]
	case 2:
		m.ins(0, w64, uint8(d), xr(x), false, 0x69) // imul d, x, v
		m.imm32(v)
	case 7, 8, 9:
		if d != x {
			m.mov(w64, d, xr(x))
		}
		m.aluImm([...]uint8{xAnd, xOr, xXor}[op-0x6a-7], w64, xr(d), v)
	case 10, 11, 12, 13, 14:
		size := uint64(32)
		if w64 {
			size = 64
		}
		if d != x {
			m.mov(w64, d, xr(x))
		}
		if sh := byte(imm & (size - 1)); sh != 0 {
			m.ins(0, w64, [...]uint8{4, 7, 5, 0, 1}[op-0x6a-10], xr(d), false, 0xc1)
			m.raw(sh)
		}
	default:
		return false
	}
	return true
}

// Frames.

func (m *machine) enter(saved []reg) int {
	m.raw(0x55, 0x48, 0x89, 0xe5) // push rbp; mov rbp, rsp
	m.raw(0x48, 0x81, 0xec, 0, 0, 0, 0)
	at := m.pos() - 4
	m.alu(xCmp, true, rsp, ctxWord(ctxLimit))
	m.trapIf(ccB, trapStack)
	for i, r := range saved {
		m.movTo(true, frame(-8*int32(i+1)), r)
	}
	return at
}

func (m *machine) leave(at int, saved []reg, size int32) {
	m.put32(at, int((size+15)&^15))
	for i, r := range saved {
		m.mov(true, r, frame(-8*int32(i+1)))
	}
	m.raw(0x48, 0x89, 0xec, 0x5d, 0xc3) // mov rsp, rbp; pop rbp; ret
}

// pairSlots is for machines that store two registers at once.
func (m *machine) pairSlots(bool, reg, reg, int32) bool { return false }

// ret is the end of a function that has no frame.
func (m *machine) ret() { m.raw(0xc3) }

// unwind takes the function's frame away as leave does, but for the ret:
// what comes next goes on in another function, which returns to this one's
// caller (a tail call).
func (m *machine) unwind(saved []reg) {
	for i, r := range saved {
		m.mov(true, r, frame(-8*int32(i+1)))
	}
	m.raw(0x48, 0x89, 0xec, 0x5d) // mov rsp, rbp; pop rbp
}

// jump emits the jump of a tail call, which link makes go to its target.
func (m *machine) jump() int { m.raw(0xe9, 0, 0, 0, 0); return m.pos() - 4 }

// jumpSlot is the tail call of the function whose address is in the frame
// at off (indirect).
func (m *machine) jumpSlot(off int32, saved []reg) {
	m.mov(true, tmpReg, frame(off))
	m.unwind(saved)
	m.raw(0x41, 0xff, 0xe3) // jmp r11
}

// hook emits the question to the host that comes before a function.
func (m *machine) hook(h Hook, ft *FuncType) {
	skip := -1
	if h.AtLeast != 0 {
		r, t, _ := hookArg(h, ft)
		m.movImm(tmpReg, h.AtLeast)
		m.alu(xCmp, t != I32, r, xr(tmpReg))
		skip = m.jcc(ccB)
	}
	m.raw(0xb8)
	m.imm32(int32(h.ID))
	m.raw(0xe8)
	m.hooks = append(m.hooks, m.pos())
	m.imm32(0)
	if h.CanReturn {
		m.aluImm(xCmp, true, ctxWord(ctxExitArg), 0)
		m.raw(0x74, 0) // je over the answer
		over := m.pos()
		m.mov(true, rax, ctxWord(ctxArgs))
		m.raw(0xc3)
		m.b[over-1] = byte(m.pos() - over)
	}
	ints, floats := 0, int32(0)
	for _, t := range ft.Params {
		switch {
		case (t == F32 || t == F64) && floats < 8:
			m.word(true, reg(32+floats), ctxWord(ctxArgs+8+floats))
			floats++
		case t != F32 && t != F64 && ints < len(argRegs):
			m.mov(true, argRegs[ints], ctxWord(ctxArgs+int32(ints)))
			ints++
		}
	}
	if skip >= 0 {
		m.bind(fix{skip, -1}, m.pos())
	}
}

// The routines that compiled code and the host share.

type stubs struct {
	resume  int
	ask     int
	task    int
	copy    int
	fill    int
	fault   int
	imports []int
}

func (m *machine) jmpTo(target int) {
	m.raw(0xe9)
	m.imm32(int32(target - m.pos() - 4))
}

// nativeImports says that an import's stub calls its native code if the
// host gave it some (Instance.SetNative), and nativeArgs how many arguments
// that may have: those that come in registers.
const (
	nativeImports = true
	nativeArgs    = 4
)

// switchTasks is the import that switches tasks, of RDI for RSI, and goes on
// to the host if RDX or RCX is not zero or a seat is not as it has to be
// (seats.go). The stack of the one that waits is as when it leaves for the
// host.
func (m *machine) switchTasks(kept []reg) {
	var host []int
	at := func(r reg, off int32) opnd { return opnd{mem: true, reg: uint8(r), index: noIndex, disp: off} }
	const next, seats, prev = tmpReg2, tmpReg, rax
	m.mov(false, rax, xr(rdx))
	m.alu(xOr, false, rax, xr(rcx))
	host = append(host, m.jcc(ccNE))
	m.mov(true, seats, ctxWord(ctxSeats))
	m.ins(0, true, uint8(seats), xr(seats), false, 0x85) // test
	host = append(host, m.jcc(ccE))
	place := func(d, name reg) {
		m.ins(0, false, uint8(d), xr(name), false, 0x69) // imul d, name, seatFactor
		m.imm32(int32(seatFactor - 1<<32))
		m.ins(0, false, 5, xr(d), false, 0xc1) // shr
		m.raw(32 - seatBits - seatShift)
		m.aluImm(xAnd, false, xr(d), (seatCount-1)<<seatShift)
		m.alu(xAdd, true, d, xr(seats))
	}
	place(next, rsi)
	m.alu(xCmp, true, rsi, at(next, 0))
	host = append(host, m.jcc(ccNE))
	place(prev, rdi)
	m.aluImm(xCmp, true, at(prev, 0), 0)
	host = append(host, m.jcc(ccNE))
	for _, r := range kept {
		if r >= 8 {
			m.raw(0x41)
		}
		m.raw(0x50 | byte(r)&7) // push
	}
	m.movTo(true, at(prev, 0), rdi)
	m.movTo(true, at(prev, seatSP), rsp)
	m.mov(true, rsp, at(next, seatSP))
	for _, w := range [][2]int32{{ctxLimit, seatLimit}, {ctxTask, seatTask}} {
		m.mov(true, rcx, ctxWord(w[0]))
		m.mov(true, rdx, at(next, w[1]))
		m.movTo(true, at(prev, w[1]), rcx)
		m.movTo(true, ctxWord(w[0]), rdx)
	}
	m.alu(xXor, false, rcx, xr(rcx))
	m.movTo(true, at(next, 0), rcx)
	for i := len(kept) - 1; i >= 0; i-- {
		if r := kept[i]; r >= 8 {
			m.raw(0x41, 0x58|byte(r)&7)
		} else {
			m.raw(0x58 | byte(r))
		}
	}
	m.mov(true, rax, xr(rdi))
	m.raw(0xc3)
	for _, j := range host {
		m.bind(fix{j, -1}, m.pos())
	}
}

func (m *machine) preamble(imports int) (s stubs) {
	kept := []reg{rbx, r8, r9, r12, r13, rbp}
	// Leave for the host: the registers that functions keep go on the
	// stack, and the host's stack comes back, with its return address on
	// top.
	exit := m.pos()
	for _, r := range kept {
		if r >= 8 {
			m.raw(0x41)
		}
		m.raw(0x50 | byte(r)&7) // push
	}
	m.movTo(true, ctxWord(ctxSP), rsp)
	m.mov(true, rsp, ctxWord(ctxGoSP))
	m.raw(0xc3)

	// And back, with the context in RDI. What the host answered is the
	// result of the call that left.
	s.resume = m.pos()
	m.mov(true, rCtx, xr(rdi))
	m.movTo(true, ctxWord(ctxGoSP), rsp)
	m.mov(true, rsp, ctxWord(ctxSP))
	m.mov(true, rMem, ctxWord(ctxMem))
	for i := len(kept) - 1; i >= 0; i-- {
		if r := kept[i]; r >= 8 {
			m.raw(0x41, 0x58|byte(r)&7)
		} else {
			m.raw(0x58 | byte(r))
		}
	}
	m.mov(true, rax, ctxWord(ctxArgs))
	m.sse(0x66, true, 0, xr(rax), 0x6e) // movq xmm0, rax
	m.raw(0xc3)

	// The host is asked with the arguments in the context: EAX says which
	// import or hook, R11 which of the two, and R10 how far above the stack
	// pointer the arguments are that came on the stack.
	ask := m.pos()
	s.ask = ask
	for i, r := range argRegs {
		m.movTo(true, ctxWord(ctxArgs+int32(i)), r)
	}
	for i := int32(0); i < 4; i++ {
		m.mov(true, rdi, opnd{mem: true, reg: rsp, index: r10, disp: 8 * i})
		m.movTo(true, ctxWord(ctxArgs+4+i), rdi)
	}
	for i := int32(0); i < 8; i++ {
		m.word(false, reg(32+i), ctxWord(ctxArgs+8+i))
	}
	m.movTo(true, ctxWord(ctxExitArg), rax)
	m.movTo(true, ctxWord(ctxExit), tmpReg)
	m.jmpTo(exit)
	// A hook is called at the start of its function, so one more return
	// address is in the way than for an import.
	m.hookAt = m.pos()
	m.movImm(tmpReg, exitHook)
	m.movImm(tmpReg2, 16)
	m.jmpTo(ask)
	importAt := m.pos()
	m.movImm(tmpReg, exitImport)
	m.movImm(tmpReg2, 8)
	m.jmpTo(ask)
	for i := range imports {
		s.imports = append(s.imports, m.pos())
		if i < len(m.natives) && m.natives[i] >= 0 {
			at := m.natives[i]
			// The arguments stay as they are for the host, on the stack.
			m.mov(true, tmpReg, ctxWord(at))
			m.ins(0, true, uint8(tmpReg), xr(tmpReg), false, 0x85) // test r11, r11
			none := m.jcc(ccE)
			for _, r := range argRegs {
				m.raw(0x50 | byte(r)) // push
			}
			m.mov(true, rax, ctxWord(at+1))
			m.raw(0x41, 0xff, 0xd3)                   // call r11
			m.ins(0, true, rdx, xr(rdx), false, 0x85) // test rdx, rdx
			for k := len(argRegs) - 1; k >= 0; k-- {
				m.raw(0x58 | byte(argRegs[k])) // pop, which keeps the flags
			}
			ask := m.jcc(ccNE)
			m.raw(0xc3)
			m.bind(fix{none, -1}, m.pos())
			m.bind(fix{ask, -1}, m.pos())
		}
		if i == m.switches {
			m.switchTasks(kept)
		}
		m.raw(0xb8)
		m.imm32(int32(i))
		m.jmpTo(importAt)
	}
	m.trapAt = m.pos()
	m.movTo(true, ctxWord(ctxExitArg), rax)
	m.movImm(tmpReg, exitTrap)
	m.movTo(true, ctxWord(ctxExit), tmpReg)
	m.jmpTo(exit)

	// A memory fault of the code continues here (fault.go): the handler of
	// the signal leaves where it was in R11, and the instruction that made
	// it in R10.
	s.fault = m.pos()
	m.movTo(true, ctxWord(ctxFaultAddr), tmpReg)
	m.movTo(true, ctxWord(ctxFaultPC), tmpReg2)
	m.movImm(rax, trapFault)
	m.jmpTo(m.trapAt)

	// A task begins: the function in the context, called with the
	// arguments there, the fifth to eighth on the stack.
	s.task = m.pos()
	for i := int32(7); i >= 4; i-- {
		m.ins(0, false, 6, ctxWord(ctxArgs+i), false, 0xff) // push
	}
	for i, r := range argRegs {
		m.mov(true, r, ctxWord(ctxArgs+int32(i)))
	}
	m.ins(0, false, 2, ctxWord(ctxTarget), false, 0xff) // call
	m.aluImm(xAdd, true, xr(rsp), 32)
	m.movTo(true, ctxWord(ctxArgs), rax)
	m.word(false, 32, ctxWord(ctxArgs+8))
	m.movImm(tmpReg, exitDone)
	m.movTo(true, ctxWord(ctxExit), tmpReg)
	m.jmpTo(exit)

	// memory.copy(to, from, n) and memory.fill(to, byte, n), in RDI, RSI
	// and RDX. Both first check the range.
	inside := func(r reg) {
		if m.mem64 {
			// The sum of two 64-bit numbers may wrap.
			m.alu(xCmp, true, rdx, ctxWord(ctxMemBytes))
			m.trapIf(ccA, trapMemory)
			m.mov(true, rax, ctxWord(ctxMemBytes))
			m.alu(xSub, true, rax, xr(rdx))
			m.alu(xCmp, true, r, xr(rax))
			m.trapIf(ccA, trapMemory)
			return
		}
		m.ins(0, true, rax, opnd{mem: true, reg: uint8(r), index: rdx}, false, 0x8d) // lea rax, [r + rdx]
		m.alu(xCmp, true, rax, ctxWord(ctxMemBytes))
		m.trapIf(ccA, trapMemory)
	}
	s.copy = m.pos()
	inside(rdi)
	inside(rsi)
	m.alu(xAdd, true, rdi, xr(rMem))
	m.alu(xAdd, true, rsi, xr(rMem))
	m.shortMove(true)
	m.mov(true, rcx, xr(rdx))
	// Forward unless the target begins inside the source: backward is
	// the slow direction for the processor.
	m.mov(true, rax, xr(rdi))
	m.alu(xSub, true, rax, xr(rsi))
	m.alu(xCmp, true, rax, xr(rcx))
	m.raw(0x72, 3)          // jb backward
	m.raw(0xf3, 0xa4, 0xc3) // rep movsb; ret
	m.ins(0, true, rdi, opnd{mem: true, reg: rdi, index: rcx, disp: -1}, false, 0x8d)
	m.ins(0, true, rsi, opnd{mem: true, reg: rsi, index: rcx, disp: -1}, false, 0x8d)
	m.raw(0xfd, 0xf3, 0xa4, 0xfc, 0xc3) // std; rep movsb; cld; ret

	s.fill = m.pos()
	inside(rdi)
	m.alu(xAdd, true, rdi, xr(rMem))
	m.shortMove(false)
	m.mov(false, rax, xr(rsi))
	m.mov(true, rcx, xr(rdx))
	m.raw(0xf3, 0xaa, 0xc3) // rep stosb; ret
	return s
}

// shortMove is the whole of a memory.copy or a memory.fill of up to 64 bytes:
// a REP takes a while to start. RDI, RSI and RDX have what the stubs do, with
// the addresses the host's. It takes as many bytes from the start as from the
// end, which overlap in the middle, and loads all of them before it stores
// any, so that the ranges may overlap too.
func (m *machine) shortMove(copies bool) {
	end := func(r uint8, back int32) opnd { return opnd{mem: true, reg: r, index: rdx, disp: -back} }
	var out []int
	from := func(n int32) int { // to the end of what is for n bytes and more
		m.aluImm(xCmp, true, xr(rdx), n)
		return m.jcc(ccB)
	}
	bind := func(at int) { m.bind(fix{at, -1}, m.pos()) }
	m.aluImm(xCmp, true, xr(rdx), 64)
	long := m.jcc(ccA)
	if !copies { // the byte eight times in RAX and sixteen times in XMM8
		m.ins(0, false, rax, xr(rsi), true, 0x0f, 0xb6) // movzx eax, sil
		m.raw(0x48, 0xb9, 1, 1, 1, 1, 1, 1, 1, 1)       // mov rcx, 0x0101010101010101
		m.ins(0, true, rax, xr(rcx), false, 0x0f, 0xaf) // imul rax, rcx
		m.sse(0x66, true, 8, xr(rax), 0x6e)             // movq xmm8, rax
		m.sse(0x66, false, 8, xr(8), 0x6c)              // punpcklqdq xmm8, xmm8
	}
	vectors := func(places func(r uint8) []opnd) {
		regs := []uint8{8, 9, 10, 15}
		if copies {
			for i, at := range places(uint8(rsi)) {
				m.sse(0, false, regs[i], at, 0x10) // movups
			}
		}
		for i, at := range places(uint8(rdi)) {
			if !copies {
				i = 0
			}
			m.sse(0, false, regs[i], at, 0x11)
		}
		m.raw(0xc3)
	}
	words := func(w bool, n int32) {
		last := rax
		if copies {
			m.mov(w, rax, xm(rsi, 0))
			m.mov(w, rcx, end(uint8(rsi), n))
			last = rcx
		}
		m.movTo(w, xm(rdi, 0), rax)
		m.movTo(w, end(uint8(rdi), n), reg(last))
		m.raw(0xc3)
	}
	next := from(33)
	vectors(func(r uint8) []opnd { return []opnd{xm(r, 0), xm(r, 16), end(r, 32), end(r, 16)} })
	bind(next)
	next = from(16)
	vectors(func(r uint8) []opnd { return []opnd{xm(r, 0), end(r, 16)} })
	bind(next)
	next = from(8)
	words(true, 8)
	bind(next)
	next = from(4)
	words(false, 4)
	bind(next)
	// Three bytes at most: the first, the last and the one in the middle.
	out = append(out, from(1))
	m.mov(true, tmpReg2, xr(rdx))
	m.raw(0x49, 0xd1, 0xea) // shr r10, 1
	middle := func(r uint8) opnd { return opnd{mem: true, reg: r, index: r10} }
	load := func(d uint8, at opnd) { m.ins(0, false, d, at, false, 0x0f, 0xb6) } // movzx
	store := func(at opnd, s uint8) { m.ins(0, false, s, at, false, 0x88) }
	first, mid, last := uint8(rax), uint8(rax), uint8(rax)
	if copies {
		mid, last = r11, rcx
		load(first, xm(rsi, 0))
		load(mid, middle(rsi))
		load(last, end(rsi, 1))
	}
	store(xm(rdi, 0), first)
	store(middle(rdi), mid)
	store(end(rdi, 1), last)
	for _, at := range out {
		bind(at)
	}
	m.raw(0xc3)
	bind(long)
}

func (m *machine) link(pos, target int) { m.put32(pos, target-pos-4) }

func (m *machine) bytes() (code []byte, unit int) { return m.b, 1 }

// hostProblem says what the processor lacks for the code this makes.
func hostProblem() string {
	if !cpu.X86.HasPOPCNT {
		return "a processor without POPCNT"
	}
	return ""
}

func (m *machine) problem() string {
	if m.unknown != 0 {
		return "an instruction without a translation"
	}
	return ""
}
