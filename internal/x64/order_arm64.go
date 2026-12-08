package x64

import "github.com/adrianliechti/roomette/internal/host"

// The accesses of translated code to the guest's memory, in the order that
// the CPU's ordering asks for (order.go). Every load and store of a guest
// page goes through these, at the host's address of a page (base: hB, or a
// group's hG, both multiples of 4096) and where in it (index: hOff); each
// translates the guest's access to one or two of the host's.
//
// Ordered, a load of a general register acquires and a store of one
// releases: LDAPR, which a store that releases before it does not hold up,
// as on x86-64 a store waits in the store buffer while later loads go on;
// LDAR where the processor has no LDAPR; and STLR. Those three take a
// register with the address and no offset, and fault where their access is
// not aligned to its size, or, with FEAT_LSE2, where it leaves the sixteen
// aligned bytes it starts in (as Linux has it on an Apple M4, with
// SCTLR_EL1.nAA clear: TestLSE2Linux in internal/a64). Such an access is a
// plain one, out of the straight path, with a barrier after a load or before
// a store: atomic within sixteen bytes with FEAT_LSE2, where x86-64 makes it
// atomic within a cache line. A vector register has no load that acquires
// nor a store that releases: a barrier for loads (DMB ISHLD) follows its
// load, and one for stores (DMB ISHST) is before its store. That is enough
// because every load is ordered before whatever comes after it, so that a
// store needs to wait only for the stores before it.
//
// A guest's LOCK-prefixed instruction or XCHG is one of the host's atomic
// instructions that both acquire and release (LDADDAL, SWPAL, CASAL): a full
// barrier where it stores, as Linux counts on for its fully ordered atomics.
// A LOCK CMPXCHG that fails stores nothing, and has a full barrier after it.

// What the processor has: LDAPR (FEAT_LRCPC), and accesses that acquire or
// release misaligned within sixteen bytes (FEAT_LSE2).
var hostLRCPC, hostLSE2 = host.ARM64.LRCPC, host.ARM64.LSE2

// The barriers.
const (
	dmbISH   = 0xd5033bbf
	dmbISHLD = 0xd50339bf
	dmbISHST = 0xd5033abf
)

// loadx loads size bytes of the guest's memory into general register d.
func (t *translator) loadx(size int, d, base, index uint32) {
	if !t.order.scalar {
		t.asm.loadx(size, d, base, index)
		return
	}
	t.orderedAt(size, base, index, func() {
		t.acquire(size, d)
	}, func() {
		t.asm.loadx(size, d, base, index)
		t.emit(dmbISHLD)
	})
}

// loadsx is loadx with the sign of the size bytes in all of d.
func (t *translator) loadsx(size int, d, base, index uint32) {
	if !t.order.scalar {
		t.asm.loadsx(size, d, base, index)
		return
	}
	t.orderedAt(size, base, index, func() {
		t.acquire(size, d)
		t.sbfx(true, d, d, 0, uint32(8*size))
	}, func() {
		t.asm.loadsx(size, d, base, index)
		t.emit(dmbISHLD)
	})
}

// storex stores the low size bytes of general register s.
func (t *translator) storex(size int, s, base, index uint32) {
	if !t.order.scalar {
		t.asm.storex(size, s, base, index)
		return
	}
	if s == hC {
		panic("x64: an ordered store of hC")
	}
	t.orderedAt(size, base, index, func() {
		t.emit(0x089ffc00 | sizeBits(size) | hC<<5 | s) // STLR
	}, func() {
		t.emit(dmbISHST)
		t.asm.storex(size, s, base, index)
	})
}

// acquire loads size bytes at hC into d: LDAPR, or LDAR without it.
func (t *translator) acquire(size int, d uint32) {
	if hostLRCPC {
		t.emit(0x38bfc000 | sizeBits(size) | hC<<5 | d) // LDAPR
	} else {
		t.emit(0x08dffc00 | sizeBits(size) | hC<<5 | d) // LDAR
	}
}

// loadfx loads 1, 2, 4 or 8 bytes into the low bytes of vector register v,
// and clears the rest of it: ordered, it loads them into hC as loadx would
// and moves them over.
func (t *translator) loadfx(size int, v, base, index uint32) {
	if !t.order.vector {
		t.asm.loadfx(size, v, base, index)
		return
	}
	t.orderedAt(size, base, index, func() {
		t.acquire(size, hC)
		if size == 8 {
			t.emit(0x9e670000 | hC<<5 | v) // FMOV Dv, X
		} else {
			t.emit(0x1e270000 | hC<<5 | v) // FMOV Sv, W
		}
	}, func() {
		t.asm.loadfx(size, v, base, index)
		t.emit(dmbISHLD)
	})
}

// storefx stores the low 1, 2, 4 or 8 bytes of vector register v.
func (t *translator) storefx(size int, v, base, index uint32) {
	t.storeFence()
	t.asm.storefx(size, v, base, index)
}

// loadqx and storeqx load and store all sixteen bytes of vector register
// v.
func (t *translator) loadqx(v, base, index uint32) {
	t.asm.loadqx(v, base, index)
	t.loadFence()
}

func (t *translator) storeqx(v, base, index uint32) {
	t.storeFence()
	t.asm.storeqx(v, base, index)
}

// pairq loads or stores two vectors at the host's address of the bytes
// that lookup found.
func (t *translator) pairq(load bool, v1, v2 uint32) {
	t.rrr(opADD, true, hC, t.page, hOff)
	op := uint32(0xad000000)
	if load {
		op = 0xad400000
	} else {
		t.storeFence()
	}
	t.emit(op | v2<<10 | hC<<5 | v1)
	if load {
		t.loadFence()
	}
}

// ld1r loads an element of 1<<size bytes at the host's address of the
// bytes that lookup found into every element of vector register v.
func (t *translator) ld1r(size, v uint32) {
	t.rrr(opADD, true, hC, t.page, hOff)
	t.emit(0x4d40c000 | size<<10 | hC<<5 | v) // LD1R
	t.loadFence()
}

// loadFence follows a plain load of the guest's memory that has to be
// ordered before what comes after it, and storeFence is before a plain
// store that has to be ordered after the stores before it.
func (t *translator) loadFence() {
	if t.order.vector {
		t.emit(dmbISHLD)
	}
}

func (t *translator) storeFence() {
	if t.order.vector {
		t.emit(dmbISHST)
	}
}

// orderedAt emits an access of size bytes at base + index that acquires or
// releases: fast, with the host's address in hC, where the processor may
// make the access so, and otherwise slow, out of the straight path, which
// fences a plain access at base + index instead. Where in its page the
// access is, is known only at run time, but for an address relative to the
// instruction pointer (lookup). The test of the address leaves the flags as
// they are.
func (t *translator) orderedAt(size int, base, index uint32, fast, slow func()) {
	if base == hC || index == hC {
		panic("x64: an ordered access at an address in hC")
	}
	at := -1
	switch {
	case size == 1:
	case t.known >= 0:
		if !t.fits(t.known, size) {
			slow()
			return
		}
	case size == 2:
		at = t.tbnz(index, 0)
	case hostLSE2:
		// The first byte and the last in one sixteen.
		t.addImm(true, hC, index, int64(size-1), hC)
		t.rrr(opEOR, true, hC, hC, index)
		at = t.tbnz(hC, 4)
	default:
		t.logic(opANDi, opAND, true, hC, index, uint64(size-1), hC)
		at = t.cbnz(true, hC)
	}
	t.rrr(opADD, true, hC, base, index)
	fast()
	if at >= 0 {
		t.late = append(t.late, late{kind: lateSlow, at: at, join: t.pos(), carry: t.carry, slow: slow})
	}
}

// fits says whether an access of size bytes at off of its page may acquire
// or release.
func (t *translator) fits(off int64, size int) bool {
	if hostLSE2 {
		return off&15+int64(size) <= 16
	}
	return off&int64(size-1) == 0
}
