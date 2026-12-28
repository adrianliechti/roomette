package kernel

import (
	"math/bits"

	"github.com/adrianliechti/roomette/internal/host"
)

// The AArch64 machine. General registers: X0 to X15 hold values of the
// operand stack and pass arguments (X0 to X7; results in X0), X16 and X17
// are the machine's own, X19 to X25 belong to locals and survive calls,
// X26 is the address of the memory, X27 the context, X29 the frame. X18 and
// X28 are the host's and never touched. V0 to V7 are for floating point,
// V16 and V17 the machine's.
//
// A 32-bit value may have anything in the upper half of its register:
// whatever reads it reads 32 bits, and an address is extended as it is
// used. So taking the low half of a 64-bit value costs nothing.

const (
	scratchMask  = 0xffff
	fscratchMask = 0xff
	tmpReg       = reg(16)
	tmpReg2      = reg(17)
	tmpF         = reg(32 + 16)
	iresultReg   = reg(0)
	fresultReg   = reg(32)
	rMem         = 26
	rCtx         = 27
	cleanI32     = false
	jumpEntry    = 1

	// While the host runs, a task's stack has its registers and then the
	// address it continues at: so many bytes, with the address in that
	// word. Arguments from the ninth on follow.
	savedFrame   = 96
	savedReturn  = 8
	stackArgSkip = 0
	hookArgSkip  = 2 // a hook's call from its function keeps a pair of registers there
)

var (
	pinRegs = []reg{19, 20, 21, 22, 23, 24, 25}
	// leafRegs are scratch registers that a function that calls nothing
	// may have its locals in instead.
	leafRegs = []reg{8, 9, 10, 11, 12, 13, 14, 15}
	// leafMore are those that a leaf takes after leafRegs and pinRegs,
	// for more locals still: what the code has left for its operands are
	// four, and the temporaries.
	leafMore = []reg{4, 5, 6, 7}
	argRegs  = []reg{0, 1, 2, 3, 4, 5, 6, 7}
	fargRegs = []reg{32, 33, 34, 35, 36, 37, 38, 39}
)

// A cond is an AArch64 condition; c^1 is its opposite.
type cond uint8

const (
	ccEQ cond = iota
	ccNE
	ccHS
	ccLO
	ccMI
	ccPL
	ccVS
	ccVC
	ccHI
	ccLS
	ccGE
	ccLT
	ccGT
	ccLE
	always
)

var (
	intConds   = [...]cond{ccEQ, ccNE, ccLT, ccLO, ccGT, ccHI, ccLE, ccLS, ccGE, ccHS}
	floatConds = [...]cond{ccEQ, ccNE, ccMI, ccGT, ccLS, ccGE}
)

type machine struct {
	memMode
	w       []uint32
	trapAt  int  // the stub that traps with the code in X16
	hookAt  int  // the stub that asks the host with the hook in X16
	far     bool // a branch did not reach
	unknown byte // an instruction without a translation
	// Where the code branches to trapAt and calls hookAt: linkStubs
	// writes how far those are, once the code is where it stays (join).
	traps, hooks []int
	// natives is where in the context each imported function has its
	// native code, if it may have some (nativeSlots).
	natives []int32
	// switches is the import that switches tasks (Options.Switch), or -1.
	switches int
}

// nativeImports says that an import's stub calls its native code if the
// host gave it some (Instance.SetNative), and nativeArgs how many arguments
// that may have: those that come in registers.
const (
	nativeImports = true
	nativeArgs    = 8
)

// grow makes room for the code of n bytes of function bodies. The room is
// memory that nothing has written to: the code is the first to touch it.
func (m *machine) grow(n int) {
	if room := len(m.w) + n/2; room > cap(m.w) {
		m.w = append(make([]uint32, 0, room), m.w...)
	}
}

// join appends the code of o, which was made on its own, and returns where
// it starts.
func (m *machine) join(o *machine) int {
	base := len(m.w)
	m.w = append(m.w, o.w...)
	for _, at := range o.traps {
		m.traps = append(m.traps, base+at)
	}
	for _, at := range o.hooks {
		m.hooks = append(m.hooks, base+at)
	}
	m.far = m.far || o.far
	if m.unknown == 0 {
		m.unknown = o.unknown
	}
	return base
}

// linkStubs makes the branches to the trap stub and the calls of the hook
// stub reach them.
func (m *machine) linkStubs() {
	for _, at := range m.traps {
		m.link(at, m.trapAt)
	}
	for _, at := range m.hooks {
		m.link(at, m.hookAt)
	}
}

func (m *machine) emit(w uint32) { m.w = append(m.w, w) }
func (m *machine) pos() int      { return len(m.w) }

func f(r reg) uint32 { return uint32(r) & 31 }

func (m *machine) movRR(d, s reg) {
	switch {
	case d == s:
	case d.isF() && s.isF():
		m.orrV(d, s) // the whole register: it may hold a vector
	case d.isF():
		m.emit(0x9e670000 | uint32(s)<<5 | f(d)) // fmov d, x
	case s.isF():
		m.emit(0x9e660000 | f(s)<<5 | uint32(d)) // fmov x, d
	default:
		m.emit(0xaa0003e0 | uint32(s)<<16 | uint32(d))
	}
}

func (m *machine) movImm(d reg, v uint64) {
	if v>>16 == 1<<48-1 {
		m.emit(0x92800000 | uint32(^v&0xffff)<<5 | uint32(d)) // movn
		return
	}
	if v>>16 == 0xffff {
		m.emit(0x12800000 | uint32(^v&0xffff)<<5 | uint32(d)) // movn of 32 bits, the upper ones zero
		return
	}
	first := true
	for hw := uint32(0); hw < 4; hw++ {
		if part := uint32(v>>(16*hw)) & 0xffff; part != 0 {
			op := uint32(0xf2800000) // movk
			if first {
				op, first = 0xd2800000, false // movz
			}
			m.emit(op | hw<<21 | part<<5 | uint32(d))
		}
	}
	if first {
		m.emit(0xd2800000 | uint32(d))
	}
}

// addImm sets d = n + v, for registers that may be the stack pointer.
func (m *machine) addImm(d, n reg, v uint64) {
	if v>>24 != 0 {
		m.movImm(tmpReg2, v)
		m.emit(0x8b206000 | uint32(tmpReg2)<<16 | uint32(n)<<5 | uint32(d)) // add d, n, x17, uxtx
		return
	}
	if hi := uint32(v >> 12); hi != 0 {
		m.emit(0x91400000 | hi<<10 | uint32(n)<<5 | uint32(d))
		n = d
	}
	if lo := uint32(v & 0xfff); lo != 0 || v == 0 {
		m.emit(0x91000000 | lo<<10 | uint32(n)<<5 | uint32(d))
	}
}

// frame emits a load or store of 8 bytes at off from the frame pointer.
func (m *machine) frame(load bool, r reg, off int32) {
	v := uint32(0)
	if r.isF() {
		v = 1 << 26
	}
	l := uint32(0)
	if load {
		l = 1 << 22
	}
	switch {
	case off >= -256 && off <= 255:
		m.emit(0xf8000000 | v | l | uint32(off&0x1ff)<<12 | 29<<5 | f(r))
	case off > 0 && off&7 == 0 && off < 32768:
		m.emit(0xf9000000 | v | l | uint32(off/8)<<10 | 29<<5 | f(r))
	default:
		m.emit(0xd1000000 | uint32(-off)&0xfff<<10 | 29<<5 | uint32(tmpReg2)) // sub x17, x29, #lo
		if hi := uint32(-off) >> 12; hi != 0 {
			m.emit(0xd1400000 | hi<<10 | uint32(tmpReg2)<<5 | uint32(tmpReg2))
		}
		m.emit(0xf9000000 | v | l | uint32(tmpReg2)<<5 | f(r))
	}
}

func (m *machine) loadSlot(d reg, off int32, t ValType) {
	if t == V128 {
		m.frameQ(true, d, off)
	} else {
		m.frame(true, d, off)
	}
}

func (m *machine) storeSlot(s reg, off int32, t ValType) {
	if t == V128 {
		m.frameQ(false, s, off)
	} else {
		m.frame(false, s, off)
	}
}
func (m *machine) zeroSlot(off int32) { m.frame(false, 31, off) }

// storeOut writes an argument that is passed on the stack.
func (m *machine) storeOut(r reg, off int32, _ ValType) {
	v := uint32(0)
	if r.isF() {
		v = 1 << 26
	}
	m.emit(0xf90003e0 | v | uint32(off/8)<<10 | f(r))
}

// ctx emits a load or store of a word of the context.
func (m *machine) ctx(load bool, r reg, index int32, t ValType) {
	op := uint32(0xf9000000) | uint32(index)<<10
	if t == I32 || t == F32 {
		op = 0xb9000000 | uint32(2*index)<<10
	}
	if r.isF() {
		op |= 1 << 26
	}
	if load {
		op |= 1 << 22
	}
	m.emit(op | rCtx<<5 | f(r))
}

func (m *machine) loadCtx(d reg, index int32, t ValType)  { m.ctx(true, d, index, t) }
func (m *machine) storeCtx(s reg, index int32, t ValType) { m.ctx(false, s, index, t) }

// Comparisons.

func (m *machine) cmpZero(x reg, w64 bool) cond {
	m.emit(0x7100001f | sf(w64) | uint32(x)<<5)
	return ccEQ
}

func sf(w64 bool) uint32 {
	if w64 {
		return 1 << 31
	}
	return 0
}

func (m *machine) cmp(op byte, x, y reg) cond {
	switch {
	case op >= 0x61:
		m.emit(0x1e602000 | f(y)<<16 | f(x)<<5)
		return floatConds[op-0x61]
	case op >= 0x5b:
		m.emit(0x1e202000 | f(y)<<16 | f(x)<<5)
		return floatConds[op-0x5b]
	case op >= 0x51:
		m.emit(0xeb00001f | uint32(y)<<16 | uint32(x)<<5)
		return intConds[op-0x51]
	}
	m.emit(0x6b00001f | uint32(y)<<16 | uint32(x)<<5)
	return intConds[op-0x46]
}

func (m *machine) cmpImm(op byte, x reg, imm uint64) (cond, bool) {
	w64 := op >= 0x51
	var cc cond
	if w64 {
		cc = intConds[op-0x51]
	} else {
		cc = intConds[op-0x46]
		imm = uint64(int64(int32(imm)))
	}
	switch {
	case imm < 4096:
		m.emit(0x7100001f | sf(w64) | uint32(imm)<<10 | uint32(x)<<5)
	case -imm < 4096:
		m.emit(0x3100001f | sf(w64) | uint32(-imm)<<10 | uint32(x)<<5) // cmn
	default:
		return cc, false
	}
	return cc, true
}

func (m *machine) set(cc cond, d reg) { m.emit(0x1a9f07e0 | uint32(cc^1)<<12 | uint32(d)) }

func (m *machine) jcc(cc cond) int {
	if cc == always {
		m.emit(0x14000000)
	} else {
		m.emit(0x54000000 | uint32(cc))
	}
	return m.pos() - 1
}

func (m *machine) bind(fx fix, target int) {
	if fx.base >= 0 {
		m.w[fx.pos] = uint32(4 * (target - fx.base))
		return
	}
	d := target - fx.pos
	switch w := m.w[fx.pos]; {
	case w&0x7c000000 == 0x14000000:
		m.w[fx.pos] = w&^0x3ffffff | uint32(d)&0x3ffffff
	default:
		if d >= 1<<18 || d < -1<<18 {
			m.far = true
		}
		m.w[fx.pos] = w&^(0x7ffff<<5) | uint32(d)&0x7ffff<<5
	}
}

// jumpTable jumps to entry x of a table of n+1 entries, the last for every
// x from n on, and returns where the table is.
func (m *machine) jumpTable(x reg, n int) int {
	m.movImm(tmpReg2, uint64(n))
	m.emit(0x6b00001f | uint32(tmpReg2)<<16 | uint32(x)<<5)                                      // cmp w, w17
	m.emit(0x1a800000 | uint32(tmpReg2)<<16 | uint32(ccLO)<<12 | uint32(x)<<5 | uint32(tmpReg2)) // csel w17, w, w17, lo
	m.emit(0x10000090)                                                                           // adr x16, the table
	m.emit(0xb8b15a11)                                                                           // ldrsw x17, [x16, w17, uxtw #2]
	m.emit(0x8b110210)                                                                           // add x16, x16, x17
	m.emit(0xd61f0200)                                                                           // br x16
	base := m.pos()
	for range n + 1 {
		m.emit(0)
	}
	return base
}

func (m *machine) call() int { m.emit(0x94000000); return m.pos() - 1 }

func (m *machine) callSlot(off int32) {
	m.frame(true, tmpReg, off)
	m.emit(0xd63f0200) // blr x16
}

// indirect checks that entry x of the table is a function of type typeID
// and writes its address to the frame at off.
func (m *machine) indirect(x reg, typeID uint32, at int32) {
	if m.table64 {
		m.emit(0xaa0003e0 | uint32(x)<<16 | uint32(tmpReg)) // mov x16, x
	} else {
		m.emit(0x2a0003e0 | uint32(x)<<16 | uint32(tmpReg)) // mov w16, w
	}
	m.ctx(true, tmpReg2, ctxTableLen, I64)
	m.emit(0xeb11021f) // cmp x16, x17
	m.trapIf(ccHS, trapTable)
	m.ctx(true, tmpReg2, ctxTable, I64)
	m.emit(0x8b101231)              // add x17, x17, x16, lsl #4
	m.emit(0xf9400630)              // ldr x16, [x17, #8]
	m.emit(0xf100021f | typeID<<10) // cmp x16, #typeID
	m.trapIf(ccNE, trapTable)
	m.emit(0xf9400230) // ldr x16, [x17]
	m.frame(false, tmpReg, at)
}

func (m *machine) trap(code int) {
	m.emit(0xd2800010 | uint32(code)<<5) // mov x16, #code
	m.traps = append(m.traps, m.pos())
	m.emit(0x14000000)
}

func (m *machine) trapIf(cc cond, code int) {
	m.emit(0x54000060 | uint32(cc^1)) // over the next two
	m.trap(code)
}

func (m *machine) sel(d, cnd, x, y reg, t ValType) {
	m.emit(0x7100001f | uint32(cnd)<<5) // cmp w, #0
	m.selCond(d, ccNE, x, y, t)
}

func (m *machine) selCond(d reg, cc cond, x, y reg, t ValType) {
	if d.isF() {
		m.emit(0x1e600c00 | f(y)<<16 | uint32(cc)<<12 | f(x)<<5 | f(d))
	} else {
		m.emit(0x9a800000 | uint32(y)<<16 | uint32(cc)<<12 | uint32(x)<<5 | uint32(d))
	}
}

// Memory. The address is the memory's plus the 32 bits of a, plus off. Of
// a 64-bit address of which more than 32 bits count (wide), it is those
// that count: whatever a is, the sum is inside what the memory reserves.

func (m *machine) address(off uint64) uint32 {
	if off == 0 {
		return rMem
	}
	m.addImm(tmpReg, rMem, off)
	return uint32(tmpReg)
}

// index is the register of an access that holds the address, with how the
// access extends it. It comes after address, which may use the same
// temporary.
func (m *machine) index(a reg) uint32 {
	if !m.wide {
		return uint32(a)<<16 | 2<<13 // uxtw
	}
	m.emit(0x92400000 | uint32(m.maskBits-1)<<10 | uint32(a)<<5 | uint32(tmpReg2)) // and x17, a, #mask
	return uint32(tmpReg2)<<16 | 3<<13
}

func (m *machine) load(op byte, d, a reg, off uint64) {
	// size, and opc: 1 unsigned, 2 signed to 64 bits, 3 signed to 32
	kind := [...]uint32{2<<30 | 1<<22, 3<<30 | 1<<22, 2<<30 | 1<<26 | 1<<22, 3<<30 | 1<<26 | 1<<22,
		0<<30 | 3<<22, 0<<30 | 1<<22, 1<<30 | 3<<22, 1<<30 | 1<<22,
		0<<30 | 2<<22, 0<<30 | 1<<22, 1<<30 | 2<<22, 1<<30 | 1<<22, 2<<30 | 2<<22, 2<<30 | 1<<22}[op-0x28]
	base := m.address(off)
	m.emit(0x38200800 | kind | m.index(a) | base<<5 | f(d))
}

func (m *machine) store(op byte, x, a reg, off uint64) {
	kind := [...]uint32{2 << 30, 3 << 30, 2<<30 | 1<<26, 3<<30 | 1<<26, 0, 1 << 30, 0, 1 << 30, 2 << 30}[op-0x36]
	base := m.address(off)
	m.emit(0x38200800 | kind | m.index(a) | base<<5 | f(x))
}

// One operand.

func (m *machine) un(op byte, d, x reg) {
	rr := uint32(x)<<5 | uint32(d)
	fr := f(x)<<5 | f(d)
	switch op {
	case 0x67:
		m.emit(0x5ac01000 | rr) // clz
	case 0x79:
		m.emit(0xdac01000 | rr)
	case 0x68:
		m.emit(0x5ac00000 | uint32(x)<<5 | uint32(tmpReg)) // rbit
		m.emit(0x5ac01000 | uint32(tmpReg)<<5 | uint32(d))
	case 0x7a:
		m.emit(0xdac00000 | uint32(x)<<5 | uint32(tmpReg))
		m.emit(0xdac01000 | uint32(tmpReg)<<5 | uint32(d))
	case 0x69, 0x7b: // popcnt: the bits of each byte, then their sum
		if op == 0x69 {
			m.emit(0x2a0003e0 | uint32(x)<<16 | uint32(tmpReg))
			x = tmpReg
		}
		m.emit(0x9e670000 | uint32(x)<<5 | 16) // fmov d16, x
		m.emit(0x0e205a10)                     // cnt v16.8b, v16.8b
		m.emit(0x0e31ba10)                     // addv b16, v16.8b
		m.emit(0x1e260200 | uint32(d))         // fmov w, s16
	case 0xa7, 0xad:
		m.emit(0x2a0003e0 | uint32(x)<<16 | uint32(d)) // mov w, w
	case 0xac, 0xc4:
		m.emit(0x93407c00 | rr) // sxtw
	case 0xc0:
		m.emit(0x13001c00 | rr) // sxtb
	case 0xc1:
		m.emit(0x13003c00 | rr) // sxth
	case 0xc2:
		m.emit(0x93401c00 | rr)
	case 0xc3:
		m.emit(0x93403c00 | rr)
	case 0x8b:
		m.emit(0x1e20c000 | fr) // fabs
	case 0x8c:
		m.emit(0x1e214000 | fr) // fneg
	case 0x91:
		m.emit(0x1e21c000 | fr) // fsqrt
	case 0x99:
		m.emit(0x1e60c000 | fr)
	case 0x9a:
		m.emit(0x1e614000 | fr)
	case 0x9f:
		m.emit(0x1e61c000 | fr)
	case 0xb6:
		m.emit(0x1e624000 | fr) // fcvt s, d
	case 0xbb:
		m.emit(0x1e22c000 | fr) // fcvt d, s
	case 0xbc:
		m.emit(0x1e260000 | f(x)<<5 | uint32(d)) // fmov w, s
	case 0xbd:
		m.emit(0x9e660000 | f(x)<<5 | uint32(d)) // fmov x, d
	case 0xbe:
		m.emit(0x1e270000 | uint32(x)<<5 | f(d)) // fmov s, w
	case 0xbf:
		m.emit(0x9e670000 | uint32(x)<<5 | f(d)) // fmov d, x
	default:
		m.unknown = op
	}
}

// Two operands.

func (m *machine) bin(op byte, d, x, y reg) {
	if op >= 0x92 {
		double := uint32(0)
		if op >= 0xa0 {
			double, op = 1<<22, op-0xa0+0x92
		}
		if op > 0x95 {
			m.unknown = op
			return
		}
		m.emit([...]uint32{0x1e202800, 0x1e203800, 0x1e200800, 0x1e201800}[op-0x92] | double | f(y)<<16 | f(x)<<5 | f(d))
		return
	}
	w64 := op >= 0x7c
	if w64 {
		op -= 0x12
	}
	s := sf(w64)
	rrr := uint32(y)<<16 | uint32(x)<<5 | uint32(d)
	switch op - 0x6a {
	case 0:
		m.emit(0x0b000000 | s | rrr)
	case 1:
		m.emit(0x4b000000 | s | rrr)
	case 2:
		m.emit(0x1b007c00 | s | rrr)
	case 3, 4, 5, 6: // div_s, div_u, rem_s, rem_u
		m.emit(0x34000060 | s | uint32(y)) // cbnz over the trap
		m.w[m.pos()-1] |= 1 << 24
		m.trap(trapDivide)
		signed := (op-0x6a)&1 != 0
		if op-0x6a == 3 {
			// The one quotient that does not fit: the least number by -1.
			m.emit(0x3100041f | s | uint32(y)<<5) // cmn y, #1
			m.emit(0x540000a1)                    // b.ne over
			m.emit(0x7100041f | s | uint32(x)<<5) // cmp x, #1
			m.emit(0x54000067)                    // b.vc over
			m.trap(trapOverflow)
		}
		div := uint32(0x1ac00800)
		if signed {
			div = 0x1ac00c00
		}
		if op-0x6a <= 4 {
			m.emit(div | s | rrr)
		} else {
			// The divisor may be the other temporary.
			m.emit(div | s | uint32(y)<<16 | uint32(x)<<5 | uint32(tmpReg2))
			m.emit(0x1b008000 | s | uint32(y)<<16 | uint32(x)<<10 | uint32(tmpReg2)<<5 | uint32(d)) // msub
		}
	case 7:
		m.emit(0x0a000000 | s | rrr)
	case 8:
		m.emit(0x2a000000 | s | rrr)
	case 9:
		m.emit(0x4a000000 | s | rrr)
	case 10:
		m.emit(0x1ac02000 | s | rrr)
	case 11:
		m.emit(0x1ac02800 | s | rrr)
	case 12:
		m.emit(0x1ac02400 | s | rrr)
	case 13: // rotl: to the right by the opposite
		m.emit(0x4b0003e0 | uint32(y)<<16 | uint32(tmpReg))
		m.emit(0x1ac02c00 | s | uint32(tmpReg)<<16 | uint32(x)<<5 | uint32(d))
	case 14:
		m.emit(0x1ac02c00 | s | rrr)
	}
}

// bitmask encodes a logical immediate.
func bitmask(v uint64, w64 bool) (enc uint32, ok bool) {
	if !w64 {
		v = v&0xffffffff | v<<32
	}
	if v == 0 || v == ^uint64(0) {
		return 0, false
	}
	size := uint(64)
	for size > 2 {
		half := size / 2
		if mask := uint64(1)<<half - 1; v&mask != v>>half&mask {
			break
		}
		size = half
	}
	elem := v & (^uint64(0) >> (64 - size))
	k := uint(bits.OnesCount64(elem))
	ones := uint64(1)<<k - 1
	for r := uint(0); r < size; r++ {
		rot := ones
		if r != 0 {
			rot = (ones>>r | ones<<(size-r)) & (^uint64(0) >> (64 - size))
		}
		if rot == elem {
			n := uint32(0)
			if size == 64 {
				n = 1
			}
			return n<<22 | uint32(r)<<16 | (uint32(^(size-1)<<1)&0x3f|uint32(k-1))<<10, true
		}
	}
	return 0, false
}

func (m *machine) binImm(op byte, d, x reg, imm uint64) bool {
	if op >= 0x92 {
		return false
	}
	w64 := op >= 0x7c
	size := uint64(32)
	if w64 {
		op -= 0x12
		size = 64
	} else {
		imm &= 0xffffffff
	}
	s := sf(w64)
	rr := uint32(x)<<5 | uint32(d)
	switch op - 0x6a {
	case 0, 1:
		neg := -imm
		if !w64 {
			neg &= 0xffffffff
		}
		code := uint32(0x11000000)
		if (op-0x6a == 1) != (imm >= 1<<24 && neg < 1<<24) {
			code = 0x51000000
		}
		if imm >= 1<<24 {
			imm = neg
		}
		switch {
		case imm < 1<<12:
			m.emit(code | s | uint32(imm)<<10 | rr)
		case imm < 1<<24 && imm&0xfff == 0:
			m.emit(code | s | 1<<22 | uint32(imm>>12)<<10 | rr)
		default:
			return false
		}
	case 7, 8, 9:
		enc, ok := bitmask(imm, w64)
		if !ok {
			return false
		}
		m.emit([...]uint32{0x12000000, 0x32000000, 0x52000000}[op-0x6a-7] | s | enc | rr)
	case 10, 11, 12, 13, 14:
		sh := uint32(imm & (size - 1))
		n := s >> 9 // the N bit goes with the size
		last := uint32(size - 1)
		switch {
		case sh == 0:
			if w64 {
				m.movRR(d, x)
			} else {
				m.emit(0x2a0003e0 | uint32(x)<<16 | uint32(d))
			}
		case op-0x6a == 10: // lsl
			m.emit(0x53000000 | s | n | (uint32(size)-sh)&last<<16 | (last-sh)<<10 | rr)
		case op-0x6a == 11: // asr
			m.emit(0x13000000 | s | n | sh<<16 | last<<10 | rr)
		case op-0x6a == 12: // lsr
			m.emit(0x53000000 | s | n | sh<<16 | last<<10 | rr)
		default: // ror, and rotl as the opposite
			if op-0x6a == 13 {
				sh = uint32(size) - sh
			}
			m.emit(0x13800000 | s | n | uint32(x)<<16 | sh<<10 | rr)
		}
	default:
		return false
	}
	return true
}

// Frames.

// enter emits the start of a function and returns where its frame size is
// to be written.
func (m *machine) enter(saved []reg) int {
	m.emit(0xa9bf7bfd) // stp x29, x30, [sp, #-16]!
	m.emit(0x910003fd) // mov x29, sp
	at := m.pos()
	m.emit(0xd10003ff) // sub sp, sp, #
	m.emit(0xd14003ff) // sub sp, sp, #, lsl #12
	m.ctx(true, tmpReg, ctxLimit, I64)
	m.emit(0xeb3063ff) // cmp sp, x16
	m.trapIf(ccLO, trapStack)
	m.keep(false, saved)
	return at
}

// keep stores the registers that the function keeps for its caller below
// the frame pointer, or loads them back: two at a time.
func (m *machine) keep(load bool, saved []reg) {
	i := 0
	for ; i+1 < len(saved); i += 2 {
		m.emit(stp(load, false, saved[i+1], saved[i], 29, -8*int32(i+2)))
	}
	if i < len(saved) {
		m.frame(load, saved[i], -8*int32(i+1))
	}
}

// pairSlots stores the registers lo and hi to the slots at off and off+8
// from the frame pointer, or loads them, at once if it can.
func (m *machine) pairSlots(load bool, lo, hi reg, off int32) bool {
	if lo.isF() || hi.isF() || off < -512 || off > 504 || off%8 != 0 {
		return false
	}
	m.emit(stp(load, false, lo, hi, 29, off))
	return true
}

// ret is the end of a function that has no frame.
func (m *machine) ret() { m.emit(0xd65f03c0) }

// leave writes the frame size and emits the end of the function.
func (m *machine) leave(at int, saved []reg, size int32) {
	size = (size + 15) &^ 15
	m.w[at] |= uint32(size) & 0xfff << 10
	if size>>12 == 0 {
		m.w[at+1] = 0xd503201f // nop
	} else {
		m.w[at+1] |= uint32(size) >> 12 << 10
	}
	m.keep(true, saved)
	m.epilogue()
}

func (m *machine) epilogue() {
	m.emit(0x910003bf) // mov sp, x29
	m.emit(0xa8c17bfd) // ldp x29, x30, [sp], #16
	m.emit(0xd65f03c0) // ret
}

// unwind takes the function's frame away as leave does, but for the ret:
// what comes next goes on in another function, which returns to this one's
// caller (a tail call).
func (m *machine) unwind(saved []reg) {
	m.keep(true, saved)
	m.emit(0x910003bf) // mov sp, x29
	m.emit(0xa8c17bfd) // ldp x29, x30, [sp], #16
}

// jump emits the branch of a tail call, which link makes go to its target.
func (m *machine) jump() int { m.emit(0x14000000); return m.pos() - 1 }

// jumpSlot is the tail call of the function whose address is in the frame
// at off (indirect).
func (m *machine) jumpSlot(off int32, saved []reg) {
	m.frame(true, tmpReg, off)
	m.unwind(saved)
	m.emit(0xd61f0200) // br x16
}

// hook emits the question to the host that comes before a function.
func (m *machine) hook(h Hook, ft *FuncType) {
	skip := -1
	if h.AtLeast != 0 {
		r, t, _ := hookArg(h, ft)
		m.movImm(tmpReg, h.AtLeast)
		op := uint32(0xeb00001f) // cmp x, x16
		if t == I32 {
			op = 0x6b00001f
		}
		m.emit(op | uint32(tmpReg)<<16 | uint32(r)<<5)
		skip = m.jcc(ccLO)
	}
	m.emit(0xa9bf7bfd) // stp x29, x30, [sp, #-16]!
	m.emit(0xd2800010 | uint32(h.ID)<<5)
	m.hooks = append(m.hooks, m.pos())
	m.emit(0x94000000)
	m.emit(0xa8c17bfd) // ldp x29, x30, [sp], #16
	if h.CanReturn {
		m.ctx(true, tmpReg, ctxExitArg, I64)
		m.emit(0xb4000070) // cbz x16, over the answer
		m.ctx(true, 0, ctxArgs, I64)
		m.emit(0xd65f03c0) // ret
	}
	ints, floats := int32(0), int32(0)
	for _, t := range ft.Params {
		switch {
		case (t == F32 || t == F64) && floats < 8:
			m.ctx(true, reg(32+floats), ctxArgs+8+floats, F64)
			floats++
		case t != F32 && t != F64 && ints < 8:
			m.ctx(true, reg(ints), ctxArgs+ints, I64)
			ints++
		}
	}
	if skip >= 0 {
		m.bind(fix{skip, -1}, m.pos())
	}
}

// native calls the native code of an import, whose two words are at index
// slot of the context, if the host gave it some (Instance.SetNative), and
// goes on to the host if not, or if the code says so. The code gets the
// arguments in X0 to X7 and its second word in X8; it may change X0 to X17
// and the vector registers, keeps the others and the stack pointer, and
// returns the result in X0 and in X1 zero, or not zero for the host to be
// asked instead. The stub keeps the arguments on the stack for that, with
// a frame of its own for the frame pointers' chain.
func (m *machine) native(slot int32) {
	m.ctx(true, tmpReg, slot, I64)
	skip := m.pos()
	m.emit(0xb4000000 | uint32(tmpReg)) // cbz x16, the host
	m.ctx(true, 8, slot+1, I64)
	m.emit(0xa9bb7bfd) // stp x29, x30, [sp, #-80]!
	m.emit(0x910003fd) // mov x29, sp
	for k := int32(0); k < 8; k += 2 {
		m.emit(stp(false, false, reg(k), reg(k+1), 31, 16+8*k))
	}
	m.emit(0xd63f0000 | uint32(tmpReg)<<5) // blr x16
	back := m.pos()
	m.emit(0xb5000001) // cbnz x1, back
	m.emit(0xa8c57bfd) // ldp x29, x30, [sp], #80
	m.emit(0xd65f03c0) // ret
	m.w[back] |= uint32(m.pos()-back) << 5
	for k := int32(0); k < 8; k += 2 {
		m.emit(stp(true, false, reg(k), reg(k+1), 31, 16+8*k))
	}
	m.emit(0xa8c57bfd) // ldp x29, x30, [sp], #80
	m.w[skip] |= uint32(m.pos()-skip) << 5
}

// The routines that compiled code and the host share.

func stp(load bool, float bool, r1, r2, base reg, off int32) uint32 {
	w := uint32(0xa9000000) | uint32(off/8&0x7f)<<15 | f(r2)<<10 | uint32(base)<<5 | f(r1)
	if float {
		w = 0x6d000000 | w&^0xff000000
	}
	if load {
		w |= 1 << 22
	}
	return w
}

// zeroBlock is the size of the block that DC ZVA clears, or 0 where a
// program may not use it. Tests clear it for the fill without it.
var zeroBlock = host.ZeroBlock()

// copyForward is what the benchmarks of memory.copy set to time the
// routine without its choice of a direction: backward only where it must.
var copyForward bool

// stubs says where each of them begins.
type stubs struct {
	resume  int   // the host enters here
	ask     int   // the code asks the host (an import, a hook or a trap)
	task    int   // a new task starts here
	copy    int   // memory.copy
	fill    int   // memory.fill
	fault   int   // a memory fault of the code continues here (fault.go)
	imports []int // one for each imported function
}

// switchTasks is the import that switches tasks, of X0 for X1, and goes on
// to the host if W2 or W3 is not zero or a seat is not as it has to be
// (seats.go). The stack of the one that waits is as when it leaves for the
// host.
func (m *machine) switchTasks() {
	var host []int
	skip := func(w uint32) {
		host = append(host, m.pos())
		m.emit(w)
	}
	const next, prev = 17, 10
	place := func(d, name reg) {
		m.emit(0x1b0b7c00 | uint32(name)<<5 | uint32(d))                  // mul d, name, w11
		m.emit(0x53007c00 | (32-seatBits)<<16 | uint32(d)<<5 | uint32(d)) // lsr d, d, #(32-seatBits)
		m.emit(0x8b000200 | uint32(d)<<16 | seatShift<<10 | uint32(d))    // add d, x16, d, lsl #seatShift
	}
	m.emit(0x2a030049) // orr w9, w2, w3
	skip(0x35000009)   // cbnz w9
	m.ctx(true, 16, ctxSeats, I64)
	skip(0xb4000010)                          // cbz x16
	m.emit(0x5280000b | seatFactor&0xffff<<5) // movz w11
	m.emit(0x72a0000b | seatFactor>>16<<5)    // movk w11, lsl #16
	place(next, 1)
	m.emit(0xf9400229) // ldr x9, [x17]
	m.emit(0xcb010129) // sub x9, x9, x1
	skip(0xb5000009)   // cbnz x9
	place(prev, 0)
	m.emit(0xf9400149) // ldr x9, [x10]
	skip(0xb5000009)   // cbnz x9
	m.emit(0xd10183ff) // sub sp, sp, #96
	for i := int32(0); i < 3; i++ {
		m.emit(stp(false, false, reg(19+2*i), reg(20+2*i), 31, 16*i))
	}
	m.emit(stp(false, false, 25, 29, 31, 48))
	m.emit(0xf90023fe) // str x30, [sp, #64]
	m.emit(0x910003e9) // mov x9, sp
	m.ctx(true, 11, ctxLimit, I64)
	m.ctx(true, 12, ctxTask, I64)
	m.emit(stp(false, false, 0, 9, prev, 0))
	m.emit(stp(false, false, 11, 12, prev, seatLimit))
	m.emit(stp(true, false, 11, 12, next, seatLimit))
	m.emit(0xf9400629) // ldr x9, [x17, #seatSP]
	m.emit(0xf900023f) // str xzr, [x17]
	m.ctx(false, 11, ctxLimit, I64)
	m.ctx(false, 12, ctxTask, I64)
	m.emit(0x9100013f) // mov sp, x9
	for i := int32(0); i < 3; i++ {
		m.emit(stp(true, false, reg(19+2*i), reg(20+2*i), 31, 16*i))
	}
	m.emit(stp(true, false, 25, 29, 31, 48))
	m.emit(0xf94023fe) // ldr x30, [sp, #64]
	m.emit(0x910183ff) // add sp, sp, #96
	m.emit(0xd65f03c0) // ret
	for _, j := range host {
		m.w[j] |= uint32(m.pos()-j) << 5
	}
}

func (m *machine) preamble(imports int) (s stubs) {
	// Leave for the host: the registers that functions keep go on the
	// stack, and the host's stack and return address come back.
	exit := m.pos()
	m.emit(0xd10183ff) // sub sp, sp, #96
	for i := int32(0); i < 3; i++ {
		m.emit(stp(false, false, reg(19+2*i), reg(20+2*i), 31, 16*i))
	}
	m.emit(stp(false, false, 25, 29, 31, 48))
	m.emit(0xf90023fe) // str x30, [sp, #64]
	m.emit(0x910003f0) // mov x16, sp
	m.ctx(false, tmpReg, ctxSP, I64)
	m.ctx(true, tmpReg, ctxGoSP, I64)
	m.emit(0x9100021f) // mov sp, x16
	m.ctx(true, 30, ctxGoLR, I64)
	m.emit(0xd65f03c0) // ret

	// And back, with the context in X0. What the host answered is the
	// result of the call that left.
	s.resume = m.pos()
	m.emit(0xaa0003fb) // mov x27, x0
	m.emit(0x910003f0) // mov x16, sp
	m.ctx(false, tmpReg, ctxGoSP, I64)
	m.ctx(false, 30, ctxGoLR, I64)
	m.ctx(true, tmpReg, ctxSP, I64)
	m.emit(0x9100021f) // mov sp, x16
	m.ctx(true, rMem, ctxMem, I64)
	for i := int32(0); i < 3; i++ {
		m.emit(stp(true, false, reg(19+2*i), reg(20+2*i), 31, 16*i))
	}
	m.emit(stp(true, false, 25, 29, 31, 48))
	m.emit(0xf94023fe) // ldr x30, [sp, #64]
	m.emit(0x910183ff) // add sp, sp, #96
	m.ctx(true, 0, ctxArgs, I64)
	m.emit(0x9e670000) // fmov d0, x0
	m.emit(0xd65f03c0) // ret

	// The host is asked with the arguments in the context: X16 says which
	// import or hook, X17 which of the two.
	ask := m.pos()
	s.ask = ask
	for i := int32(0); i < 8; i += 2 {
		m.emit(stp(false, false, reg(i), reg(i+1), rCtx, 8*(ctxArgs+i)))
		m.emit(stp(false, true, reg(32+i), reg(33+i), rCtx, 8*(ctxArgs+8+i)))
	}
	m.ctx(false, tmpReg, ctxExitArg, I64)
	m.ctx(false, tmpReg2, ctxExit, I64)
	m.emit(0x14000000 | uint32(exit-m.pos())&0x3ffffff)
	m.hookAt = m.pos()
	m.emit(0xd2800011 | exitHook<<5) // mov x17, #exitHook
	m.emit(0x14000000 | uint32(ask-m.pos())&0x3ffffff)
	importAt := m.pos()
	m.emit(0xd2800011 | exitImport<<5)
	m.emit(0x14000000 | uint32(ask-m.pos())&0x3ffffff)
	for i := range imports {
		s.imports = append(s.imports, m.pos())
		if i < len(m.natives) && m.natives[i] >= 0 {
			m.native(m.natives[i])
		}
		if i == m.switches {
			m.switchTasks()
		}
		m.emit(0xd2800010 | uint32(i)<<5) // mov x16, #i
		m.emit(0x14000000 | uint32(importAt-m.pos())&0x3ffffff)
	}
	m.trapAt = m.pos()
	m.emit(0xd2800011 | exitTrap<<5)
	m.ctx(false, tmpReg, ctxExitArg, I64)
	m.ctx(false, tmpReg2, ctxExit, I64)
	m.emit(0x14000000 | uint32(exit-m.pos())&0x3ffffff)

	// The handler of the signal leaves where the fault was in X16, and the
	// instruction that made it in X17.
	s.fault = m.pos()
	m.ctx(false, tmpReg, ctxFaultAddr, I64)
	m.ctx(false, tmpReg2, ctxFaultPC, I64)
	m.emit(0xd2800010 | trapFault<<5) // mov x16, #trapFault
	m.emit(0x14000000 | uint32(m.trapAt-m.pos())&0x3ffffff)

	// A task begins: the function in the context, called with the
	// arguments there.
	s.task = m.pos()
	m.ctx(true, tmpReg, ctxTarget, I64)
	for i := int32(0); i < 8; i += 2 {
		m.emit(stp(true, false, reg(i), reg(i+1), rCtx, 8*(ctxArgs+i)))
	}
	m.emit(0xd63f0200) // blr x16
	m.ctx(false, 0, ctxArgs, I64)
	m.ctx(false, 32, ctxArgs+8, F64)
	m.emit(0xd2800011 | exitDone<<5)
	m.ctx(false, tmpReg2, ctxExit, I64)
	m.emit(0x14000000 | uint32(exit-m.pos())&0x3ffffff)

	// memory.copy(to, from, n) and memory.fill(to, byte, n). Both first
	// check the range. They are called as functions are, so the registers
	// that a function need not keep are theirs, the vector ones included.
	// Most of what the kernel copies and clears is a page or a part of one:
	// 64 bytes at a time through vector registers, then 16, and what is
	// left in at most four steps of 8, 4, 2 and 1 bytes.
	inside := func(r reg) {
		if m.mem64 {
			// The sum of two 64-bit numbers may wrap.
			m.emit(0xeb10005f) // cmp x2, x16
			m.trapIf(ccHI, trapMemory)
			m.emit(0xcb020211)                // sub x17, x16, x2
			m.emit(0xeb11001f | uint32(r)<<5) // cmp r, x17
			m.trapIf(ccHI, trapMemory)
			return
		}
		m.emit(0x8b020000 | uint32(r)<<5 | uint32(tmpReg2)) // add x17, r, x2
		m.emit(0xeb10023f)                                  // cmp x17, x16
		m.trapIf(ccHI, trapMemory)
	}
	s.copy = m.pos()
	if !m.mem64 {
		m.emit(0x2a0003e0) // mov w0, w0
		m.emit(0x2a0103e1) // mov w1, w1
		m.emit(0x2a0203e2) // mov w2, w2
	}
	m.ctx(true, tmpReg, ctxMemBytes, I64)
	inside(0)
	inside(1)
	m.emit(0x8b1a0000) // add x0, x0, x26
	m.emit(0x8b1a0021) // add x1, x1, x26
	// Backward if the target begins inside the source. Otherwise forward,
	// unless the source is half a page or more and ends just below where
	// the last one of that size began: then the pages come from the last to
	// the first, as those of a file often do whose pages were free in the
	// order of an earlier use, and backward the copy reads on from where
	// the last one stopped, which is where the processor has fetched ahead.
	// Against the order of the pages a page that is not in the cache takes
	// twice as long (BenchmarkBulk). The order of the target's pages makes
	// no difference to the time. Backward is not right if the source begins
	// inside the target.
	m.emit(0xcb010010) // sub x16, x0, x1
	m.emit(0xeb02021f) // cmp x16, x2
	backward := []int{m.jcc(ccLO)}
	if !copyForward {
		m.emit(0xf120005f) // cmp x2, #2048
		less := m.jcc(ccLO)
		m.ctx(true, tmpReg, ctxCopied, I64)
		m.ctx(false, 1, ctxCopied, I64)
		m.emit(0x8b020031) // add x17, x1, x2
		m.emit(0xcb110210) // sub x16, x16, x17
		m.emit(0xf140061f) // cmp x16, #4096
		apart := m.jcc(ccHS)
		m.emit(0xcb000030) // sub x16, x1, x0
		m.emit(0xeb02021f) // cmp x16, x2
		backward = append(backward, m.jcc(ccHS))
		m.bind(fix{less, -1}, m.pos())
		m.bind(fix{apart, -1}, m.pos())
	}
	m.emit(0xf101005f) // cmp x2, #64
	short := m.jcc(ccLO)
	loop := m.pos()
	// Both pairs are loaded before either is stored: the target may
	// begin less than 64 bytes below the source.
	m.emit(0xad400420) // ldp q0, q1, [x1]
	m.emit(0xad410c22) // ldp q2, q3, [x1, #32]
	m.emit(0xad000400) // stp q0, q1, [x0]
	m.emit(0xad010c02) // stp q2, q3, [x0, #32]
	m.emit(0x91010021) // add x1, x1, #64
	m.emit(0x91010000) // add x0, x0, #64
	m.emit(0xd1010042) // sub x2, x2, #64
	m.emit(0xf101005f) // cmp x2, #64
	m.bind(fix{m.jcc(ccHS), -1}, loop)
	m.bind(fix{short, -1}, m.pos())
	loop = m.pos()
	m.emit(0xf100405f) // cmp x2, #16
	tail := m.jcc(ccLO)
	m.emit(0xa8c14430) // ldp x16, x17, [x1], #16
	m.emit(0xa8814410) // stp x16, x17, [x0], #16
	m.emit(0xd1004042) // sub x2, x2, #16
	m.bind(fix{m.jcc(always), -1}, loop)
	m.bind(fix{tail, -1}, m.pos())
	m.emit(0x36180062) // tbz w2, #3, +3
	m.emit(0xf8408430) // ldr x16, [x1], #8
	m.emit(0xf8008410) // str x16, [x0], #8
	m.emit(0x36100062) // tbz w2, #2, +3
	m.emit(0xb8404430) // ldr w16, [x1], #4
	m.emit(0xb8004410) // str w16, [x0], #4
	m.emit(0x36080062) // tbz w2, #1, +3
	m.emit(0x78402430) // ldrh w16, [x1], #2
	m.emit(0x78002410) // strh w16, [x0], #2
	m.emit(0x36000062) // tbz w2, #0, +3
	m.emit(0x39400030) // ldrb w16, [x1]
	m.emit(0x39000010) // strb w16, [x0]
	m.emit(0xd65f03c0) // ret
	for _, at := range backward {
		m.bind(fix{at, -1}, m.pos())
	}
	m.emit(0x8b020000) // add x0, x0, x2
	m.emit(0x8b020021) // add x1, x1, x2
	m.emit(0xf101005f) // cmp x2, #64
	short = m.jcc(ccLO)
	loop = m.pos()
	m.emit(0xad7f0420) // ldp q0, q1, [x1, #-32]
	m.emit(0xadfe0c22) // ldp q2, q3, [x1, #-64]!
	m.emit(0xad3f0400) // stp q0, q1, [x0, #-32]
	m.emit(0xadbe0c02) // stp q2, q3, [x0, #-64]!
	m.emit(0xd1010042) // sub x2, x2, #64
	m.emit(0xf101005f) // cmp x2, #64
	m.bind(fix{m.jcc(ccHS), -1}, loop)
	m.bind(fix{short, -1}, m.pos())
	loop = m.pos()
	m.emit(0xf100405f) // cmp x2, #16
	tail = m.jcc(ccLO)
	m.emit(0xa9ff4430) // ldp x16, x17, [x1, #-16]!
	m.emit(0xa9bf4410) // stp x16, x17, [x0, #-16]!
	m.emit(0xd1004042) // sub x2, x2, #16
	m.bind(fix{m.jcc(always), -1}, loop)
	m.bind(fix{tail, -1}, m.pos())
	m.emit(0x36180062) // tbz w2, #3, +3
	m.emit(0xf85f8c30) // ldr x16, [x1, #-8]!
	m.emit(0xf81f8c10) // str x16, [x0, #-8]!
	m.emit(0x36100062) // tbz w2, #2, +3
	m.emit(0xb85fcc30) // ldr w16, [x1, #-4]!
	m.emit(0xb81fcc10) // str w16, [x0, #-4]!
	m.emit(0x36080062) // tbz w2, #1, +3
	m.emit(0x785fec30) // ldrh w16, [x1, #-2]!
	m.emit(0x781fec10) // strh w16, [x0, #-2]!
	m.emit(0x36000062) // tbz w2, #0, +3
	m.emit(0x385ffc30) // ldrb w16, [x1, #-1]!
	m.emit(0x381ffc10) // strb w16, [x0, #-1]!
	m.emit(0xd65f03c0) // ret

	s.fill = m.pos()
	if !m.mem64 {
		m.emit(0x2a0003e0) // mov w0, w0
		m.emit(0x2a0203e2) // mov w2, w2
	}
	m.ctx(true, tmpReg, ctxMemBytes, I64)
	inside(0)
	m.emit(0x92401c21) // and x1, x1, #0xff
	m.movImm(tmpReg, 0x0101010101010101)
	m.emit(0x9b107c21) // mul x1, x1, x16
	m.emit(0x8b1a0000) // add x0, x0, x26
	m.emit(0xf101005f) // cmp x2, #64
	short = m.jcc(ccLO)
	m.emit(0x4e080c20) // dup v0.2d, x1
	blocks := -1
	if zeroBlock == 64 {
		// Zeros, and at least four blocks of them: DC ZVA clears a block
		// of 64 bytes without reading it first, as the kernel's own
		// clear_page does on arm64. The first 64 bytes are stored, and
		// the blocks begin at the first boundary after the start.
		m.emit(0xb5000001) // cbnz x1, stores
		stores := m.pos() - 1
		m.emit(0xf104005f) // cmp x2, #256
		few := m.jcc(ccLO)
		m.emit(0xad000000) // stp q0, q0, [x0]
		m.emit(0xad010000) // stp q0, q0, [x0, #32]
		m.emit(0x91010010) // add x16, x0, #64
		m.emit(0x927ae610) // and x16, x16, #-64
		m.emit(0xcb000211) // sub x17, x16, x0
		m.emit(0xcb110042) // sub x2, x2, x17
		m.emit(0xaa1003e0) // mov x0, x16
		loop = m.pos()
		m.emit(0xd50b7420) // dc zva, x0
		m.emit(0x91010000) // add x0, x0, #64
		m.emit(0xd1010042) // sub x2, x2, #64
		m.emit(0xf101005f) // cmp x2, #64
		m.bind(fix{m.jcc(ccHS), -1}, loop)
		blocks = m.jcc(always)
		m.bind(fix{stores, -1}, m.pos())
		m.bind(fix{few, -1}, m.pos())
	}
	loop = m.pos()
	m.emit(0xad000000) // stp q0, q0, [x0]
	m.emit(0xad010000) // stp q0, q0, [x0, #32]
	m.emit(0x91010000) // add x0, x0, #64
	m.emit(0xd1010042) // sub x2, x2, #64
	m.emit(0xf101005f) // cmp x2, #64
	m.bind(fix{m.jcc(ccHS), -1}, loop)
	m.bind(fix{short, -1}, m.pos())
	if blocks >= 0 {
		m.bind(fix{blocks, -1}, m.pos())
	}
	loop = m.pos()
	m.emit(0xf100405f) // cmp x2, #16
	tail = m.jcc(ccLO)
	m.emit(0xa8810401) // stp x1, x1, [x0], #16
	m.emit(0xd1004042) // sub x2, x2, #16
	m.bind(fix{m.jcc(always), -1}, loop)
	m.bind(fix{tail, -1}, m.pos())
	m.emit(0x36180042) // tbz w2, #3, +2
	m.emit(0xf8008401) // str x1, [x0], #8
	m.emit(0x36100042) // tbz w2, #2, +2
	m.emit(0xb8004401) // str w1, [x0], #4
	m.emit(0x36080042) // tbz w2, #1, +2
	m.emit(0x78002401) // strh w1, [x0], #2
	m.emit(0x36000042) // tbz w2, #0, +2
	m.emit(0x39000001) // strb w1, [x0]
	m.emit(0xd65f03c0) // ret
	return s
}

// link makes the call at pos go to target.
func (m *machine) link(pos, target int) {
	m.w[pos] = m.w[pos]&^0x3ffffff | uint32(target-pos)&0x3ffffff
}

// bytes returns the code and the size of a position in it.
func (m *machine) bytes() (code []byte, unit int) {
	code = make([]byte, 4*len(m.w))
	for i, w := range m.w {
		code[4*i], code[4*i+1], code[4*i+2], code[4*i+3] = byte(w), byte(w>>8), byte(w>>16), byte(w>>24)
	}
	return code, 4
}

func hostProblem() string { return "" }

func (m *machine) problem() string {
	switch {
	case m.far:
		return "a function too large for its branches"
	case m.unknown != 0:
		return "an instruction without a translation"
	}
	return ""
}
