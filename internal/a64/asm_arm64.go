package a64

// Host registers with a fixed role in translated code. The stack pointer,
// R18 (the platform's) and R28 (Go's g) are never touched. R30 is the
// host's link register, which BL writes and RET's prediction pairs with it
// (translator.call).
const (
	rT0     = 16 // scratch
	rT1     = 17 // scratch
	rT2     = 26 // scratch
	rSP     = 25 // the guest's stack pointer
	rSt     = 27 // the engine's state: the address of state.tlb
	rBudget = 29 // the instructions left: every block counts down, none through memory
	rZR     = 31
)

// isMem marks a guest register that lives in the state instead of a host
// register.
const isMem = 0x80

// The host has nine registers fewer for the guest's than the guest has:
// the ones above, R18, R28 and R30. So nine of the guest's live in the
// state, and they are the ones that code names least. Of every 1000
// register names in what a Debian guest translates to start Postgres, 17
// are one of the first eight, and 99 would be one of the registers whose
// numbers the host has taken; in a Java virtual machine, which has its own
// conventions, 60 and 75. Programs that GCC compiled name X7 7 to 13 times
// in 1000, and those that Clang compiled 2 times. Those registers get the
// host registers that these leave free.
var memRegs = [...]uint8{11, 12, 13, 14, 15, 16, 17, 18, 7}

// gmap gives the host register of a guest register, or isMem and the index
// of its slot.
var gmap = func() (m [31]uint8) {
	taken := map[uint8]bool{rT0: true, rT1: true, rT2: true, rSP: true, rSt: true, rBudget: true, 18: true, 28: true, 30: true}
	inMem := map[uint8]bool{}
	for i, g := range memRegs {
		m[g], inMem[g] = isMem|uint8(i), true
	}
	var free []uint8 // host registers whose own guest register is in the state
	for h := uint8(0); h < 31; h++ {
		if inMem[h] && !taken[h] {
			free = append(free, h)
		}
	}
	for g := uint8(0); g < 31; g++ {
		switch {
		case inMem[g]:
		case !taken[g]:
			m[g] = g
		default:
			m[g], free = free[0], free[1:]
		}
	}
	if len(free) != 0 {
		panic("a64: host registers without a guest register")
	}
	return
}()

// memRegs[i] is in slot slotMem0-i, and the ninth in slotMem8.
const (
	slotMem0 = 29
	slotMem8 = 15
)

func memSlot(m uint8) int {
	if i := int(m &^ isMem); i < 8 {
		return slotMem0 - i
	}
	return slotMem8
}

// asm collects the words of one piece of host code.
type asm struct {
	w []uint32
}

func (a *asm) emit(w uint32) { a.w = append(a.w, w) }
func (a *asm) pos() int      { return len(a.w) }

func (a *asm) movReg(rd, rm uint32) { a.emit(0xaa0003e0 | rm<<16 | rd) }

// movConst loads a 64-bit constant.
func (a *asm) movConst(rd uint32, v uint64) {
	first := true
	for hw := uint32(0); hw < 4; hw++ {
		part := uint32(v>>(16*hw)) & 0xffff
		if part == 0 {
			continue
		}
		if first {
			a.emit(0xd2800000 | hw<<21 | part<<5 | rd) // movz
			first = false
		} else {
			a.emit(0xf2800000 | hw<<21 | part<<5 | rd) // movk
		}
	}
	if first {
		a.emit(0xd2800000 | rd)
	}
}

// addImm sets rd = rn + v for |v| < 2^24.
func (a *asm) addImm(rd, rn uint32, v int64) {
	op := uint32(0x91000000) // add
	if v < 0 {
		op, v = 0xd1000000, -v // sub
	}
	lo, hi := uint32(v)&0xfff, uint32(v>>12)&0xfff
	if hi != 0 {
		a.emit(op | 1<<22 | hi<<10 | rn<<5 | rd)
		rn = rd
	}
	if lo != 0 || hi == 0 {
		a.emit(op | lo<<10 | rn<<5 | rd)
	}
}

func (a *asm) ldur(rt, rn uint32, off int64) { a.emit(0xf8400000 | uint32(off&0x1ff)<<12 | rn<<5 | rt) }
func (a *asm) stur(rt, rn uint32, off int64) { a.emit(0xf8000000 | uint32(off&0x1ff)<<12 | rn<<5 | rt) }

func (a *asm) loadSlot(rt uint32, slot int)  { a.ldur(rt, rSt, slotOff(slot)) }
func (a *asm) storeSlot(rt uint32, slot int) { a.stur(rt, rSt, slotOff(slot)) }

func (a *asm) ldrX(rt, rn uint32, off uint32) { a.emit(0xf9400000 | off/8<<10 | rn<<5 | rt) }
func (a *asm) strX(rt, rn uint32, off uint32) { a.emit(0xf9000000 | off/8<<10 | rn<<5 | rt) }
func (a *asm) ldrW(rt, rn uint32, off uint32) { a.emit(0xb9400000 | off/4<<10 | rn<<5 | rt) }
func (a *asm) strW(rt, rn uint32, off uint32) { a.emit(0xb9000000 | off/4<<10 | rn<<5 | rt) }

func (a *asm) ldpX(rt, rt2, rn uint32, off int64) {
	a.emit(0xa9400000 | uint32(off/8&0x7f)<<15 | rt2<<10 | rn<<5 | rt)
}
func (a *asm) stpX(rt, rt2, rn uint32, off int64) {
	a.emit(0xa9000000 | uint32(off/8&0x7f)<<15 | rt2<<10 | rn<<5 | rt)
}
func (a *asm) ldpQ(rt, rt2, rn uint32, off int64) {
	a.emit(0xad400000 | uint32(off/16&0x7f)<<15 | rt2<<10 | rn<<5 | rt)
}
func (a *asm) stpQ(rt, rt2, rn uint32, off int64) {
	a.emit(0xad000000 | uint32(off/16&0x7f)<<15 | rt2<<10 | rn<<5 | rt)
}

func (a *asm) br(rn uint32) { a.emit(0xd61f0000 | rn<<5) }

// Branches to a position of this asm, in words. A forward branch is emitted
// with fixup and set by bind.
func (a *asm) b(to int)             { a.emit(0x14000000 | uint32(to-a.pos())&0x3ffffff) }
func (a *asm) cbnz(rt uint32) int   { a.emit(0xb5000000 | rt); return a.pos() - 1 }
func (a *asm) tbnz63(rt uint32) int { a.emit(0xb7f80000 | rt); return a.pos() - 1 }

// bind points the branch at word `at` to the current position. It knows the
// two layouts of a branch offset: 19 bits at bit 5, and 14 bits at bit 5.
func (a *asm) bind(at int) {
	d := uint32(a.pos() - at)
	switch w := a.w[at]; {
	case w&0x7c000000 == 0x14000000: // b, bl
		a.w[at] = w&^0x3ffffff | d&0x3ffffff
	case w&0x7e000000 == 0x36000000: // tbz, tbnz
		a.w[at] = w&^(0x3fff<<5) | d&0x3fff<<5
	default: // b.cond, cbz, cbnz
		a.w[at] = w&^(0x7ffff<<5) | d&0x7ffff<<5
	}
}

// bAbs branches to a host address from the word at index i of code that
// will start at base.
func bAbs(base uintptr, i int, target uintptr) uint32 {
	return 0x14000000 | uint32((int64(target)-int64(base)-4*int64(i))/4)&0x3ffffff
}
