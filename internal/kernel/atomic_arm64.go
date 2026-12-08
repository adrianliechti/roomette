package kernel

import (
	"math/bits"

	"github.com/adrianliechti/roomette/internal/host"
)

// The atomic accesses of a module whose memory is shared. Their address is
// in tmpReg. With the atomic instructions of ARMv8.1 one of them is one
// instruction, of the kind that is ordered against everything before and
// after it. Without them it is a loop of an exclusive load and store,
// which is ordered like that only with a barrier behind it.
//
// An instance that is alone on its memory needs none of that: its accesses
// are plain loads and stores, with what they compute in between.

const atomicScratch = true // an exclusive store needs a register for how it went

// atomicLSE says whether the code may use the atomic instructions of
// ARMv8.1.
var atomicLSE = host.ARM64.LSE

// machineKey is what the code depends on of the host's processor: whether
// the atomic instructions are ARMv8.1's.
func machineKey() string {
	if atomicLSE {
		return "lse"
	}
	return ""
}

// atomicAt puts the address of an atomic access in tmpReg and returns what
// the instructions for width bytes have for their size.
func (m *machine) atomicAt(width int, a reg, off uint64) (size uint32) {
	base := m.address(off)
	m.emit(0x8b200000 | m.index(a) | base<<5 | uint32(tmpReg)) // add x16, base, a
	return uint32(bits.TrailingZeros(uint(width))) << 30
}

const (
	dmb   = 0xd5033bbf // dmb ish
	ldaxr = 0x085ffc00 | uint32(tmpReg)<<5
	stlxr = 0x0800fc00 | uint32(tmpReg)<<5
	ldr   = 0x39400000 | uint32(tmpReg)<<5 // a plain load from the address, and
	str   = 0x39000000 | uint32(tmpReg)<<5 // a plain store there
)

func (m *machine) atomicLoad(width int, d, a reg, off uint64) {
	size := m.atomicAt(width, a, off)
	if m.alone {
		m.emit(ldr | size | uint32(d))
		return
	}
	m.emit(0x08dffc00 | size | uint32(tmpReg)<<5 | uint32(d)) // ldar
}

func (m *machine) atomicStore(width int, x, a reg, _ reg, off uint64) {
	size := m.atomicAt(width, a, off)
	if m.alone {
		m.emit(str | size | uint32(x))
		return
	}
	m.emit(0x089ffc00 | size | uint32(tmpReg)<<5 | uint32(x)) // stlr
	m.emit(dmb)
}

// rmw is d = the memory's value, which becomes that value op x. op counts
// from add: sub, and, or, xor, and the exchange with x. d and s are no
// other register of the access.
func (m *machine) rmw(op, width int, d, a, x, s reg, off uint64) {
	size := m.atomicAt(width, a, off)
	if m.alone {
		m.emit(ldr | size | uint32(d))
		if op < 5 {
			code := [...]uint32{0x8b000000, 0xcb000000, 0x8a000000, 0xaa000000, 0xca000000}[op]
			m.emit(code | uint32(x)<<16 | uint32(d)<<5 | uint32(tmpReg2))
			x = tmpReg2
		}
		m.emit(str | size | uint32(x))
		return
	}
	if atomicLSE {
		// ldaddal, ldclral, ldeoral, ldsetal and swpal, for what add,
		// and with the complement, xor, or and the exchange are.
		code := [...]uint32{0x38e00000, 0x38e00000, 0x38e01000, 0x38e03000, 0x38e02000, 0x38e08000}[op]
		switch op {
		case 1:
			m.emit(0xcb0003e0 | uint32(x)<<16 | uint32(tmpReg2)) // neg x17, x
			x = tmpReg2
		case 2:
			m.emit(0xaa2003e0 | uint32(x)<<16 | uint32(tmpReg2)) // mvn x17, x
			x = tmpReg2
		}
		m.emit(code | size | uint32(x)<<16 | uint32(tmpReg)<<5 | uint32(d))
		return
	}
	again := m.pos()
	m.emit(ldaxr | size | uint32(d))
	if op < 5 {
		code := [...]uint32{0x8b000000, 0xcb000000, 0x8a000000, 0xaa000000, 0xca000000}[op]
		m.emit(code | uint32(x)<<16 | uint32(d)<<5 | uint32(tmpReg2))
		x = tmpReg2
	}
	m.emit(stlxr | size | uint32(s)<<16 | uint32(x))
	m.emit(0x35000000 | uint32(again-m.pos())&0x7ffff<<5 | uint32(s)) // cbnz w(s), again
	m.emit(dmb)
}

// cmpxchg is d = the memory's value, which becomes y if it is x. d and s
// are no other register of the access.
func (m *machine) cmpxchg(width int, d, a, x, y, s reg, off uint64) {
	size := m.atomicAt(width, a, off)
	if atomicLSE && !m.alone {
		m.movRR(d, x)
		m.emit(0x08e0fc00 | size | uint32(d)<<16 | uint32(tmpReg)<<5 | uint32(y)) // casal
		return
	}
	// The value to expect, as a load of that width has it.
	switch width {
	case 1:
		m.emit(0x12001c00 | uint32(x)<<5 | uint32(tmpReg2)) // and w17, w(x), #0xff
	case 2:
		m.emit(0x12003c00 | uint32(x)<<5 | uint32(tmpReg2)) // and w17, w(x), #0xffff
	case 4:
		m.emit(0x2a0003e0 | uint32(x)<<16 | uint32(tmpReg2)) // mov w17, w(x)
	default:
		m.movRR(tmpReg2, x)
	}
	if m.alone {
		m.emit(ldr | size | uint32(d))
		m.emit(0xeb00001f | uint32(tmpReg2)<<16 | uint32(d)<<5) // cmp d, x17
		m.emit(0x54000001 | 2<<5)                               // b.ne past the store
		m.emit(str | size | uint32(y))
		return
	}
	again := m.pos()
	m.emit(ldaxr | size | uint32(d))
	m.emit(0xeb00001f | uint32(tmpReg2)<<16 | uint32(d)<<5) // cmp d, x17
	m.emit(0x54000001 | 3<<5)                               // b.ne past the store
	m.emit(stlxr | size | uint32(s)<<16 | uint32(y))
	m.emit(0x35000000 | uint32(again-m.pos())&0x7ffff<<5 | uint32(s)) // cbnz w(s), again
	m.emit(dmb)
}

// fence is a barrier between the accesses before it and those after it.
func (m *machine) fence() {
	if !m.alone {
		m.emit(dmb)
	}
}
