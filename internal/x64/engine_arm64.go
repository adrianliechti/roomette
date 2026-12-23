package x64

import (
	"math/bits"
	"sync/atomic"
	"unsafe"

	"github.com/adrianliechti/roomette/internal/host"
)

// What the engine (engine.go) needs of an AArch64 host.
//
// Translated code has the guest's general registers in X0 to X15 and its
// XMM registers in V0 to V15. The guest's flags are the host's: N is SF, Z
// is ZF, V is OF, and C is CF inverted, which is what a comparison leaves
// on AArch64, so that every condition of the guest's is one of the host's.
// Inside a block the translator knows where C is CF as it is instead (after
// an addition, say) and inverts it before anything that needs the other
// sense. PF and AF, which AArch64 does not have, are kept as what they are
// computed from: the last result in hPF, and in hAF a value whose bit 4,
// xored with that of hPF, is the carry out of the low four bits.

// codeSize is how much host code the engine keeps: less than a branch
// reaches, so that every block can jump straight to every other.
const codeSize = 120 << 20

// maxCode is the most that the setting codecache may ask for: a branch
// reaches 128 MiB.
const maxCode = 127 << 20

// segmented says that the paths of blocks and their stubs lie apart
// (Code.hotEnd). The stubs that a TBZ or TBNZ goes to, which reach 32 KiB,
// and those that go on with the path stay next to it (translator.coldStub).
const segmented = true

// segmentSize is how much of the code the blocks' straight paths take at a
// time, at most: an eighth of a small code; their stubs, a sixth of the
// code's bytes, take a coldShare of that. segmentsNear is how far apart
// the two parts of a block may be: what a conditional branch reaches.
const (
	segmentSize  = 256 << 10
	segmentsNear = 1 << 20
	coldShare    = 4
)

// Slots of state.slot, which translated code reaches through hSt.
const (
	slotBudget = iota // instructions left, signed
	slotPage          // the guest address of the page whose code is running
	slotInfo          // which exit was taken
	slotRegs          // host address of the task's register frame
	slotResume        // host address the entry stub jumps to
	slotNZCV          // the host's flags
	slotPF
	slotAF
	slotHostFP // the host's FPCR while the guest's is in its place
	slotFP     // the guest's rounding, as FPCR has it
	slotFPSR   // what translated code raised of floating-point exceptions
	slotFPOn   // FPCR is the guest's, and FPSR has only the guest's exceptions
	// The page that the guest's stack was last written in, as the number
	// of the guest's page and the host's address of it: what the stack
	// pointer leads to is looked for here first (lookupStack). noStack is
	// the number while there is none, which no page has.
	slotStack
	slotStackHost
	slotFS
	slotGS
	slotA  // hA as an exit left it: a guest pc, or the address of an access
	slotLR // where the entry stub returns to
	slotJC // host address of the jump cache
	// For each group (groups.go) that is open: the host's address of its
	// bytes less the guest's. Translated code has group 0's in hG.
	slotGroup
	slotDivFlags = slotGroup + groupSlots // the flags while divide128 runs
	// From slotStrConst (translate_pcmpstr_arm64.go) on: constants of the packed
	// string comparisons.
	// The host's address of the word of pending interrupts, which the
	// blocks of a CPU among several look at (CPU.Share).
	slotIRQ  = 32
	slotNone = 33 // always zero
	// From slotEvexConst (translate_evex_arm64.go) on: constants of the
	// opmasks.
	// slotRing has the address of the last call in the ring of calls
	// (translator.guestCall).
	slotRing = 40
	nSlots   = 44       // the table after the slots at a multiple of its entries
	slotLink = slotNone // no link slots here (linkOff)

	tlbOff = nSlots * 8
)

// What the processor has beyond ARMv8.0, which decides how translated code
// does a few things:
//
// hostFlagM: the instructions that set single flags (CFINV, RMIF). Without
// them the flags go through a general register.
//
// hostFlagM2: AXFLAG, which makes of a floating-point comparison's flags
// what x86-64 has for it.
//
// hostAFP: the two bits of FPCR that make floating point behave as it does
// on x86-64. AH gives its NaNs (the default one negative, of two operands
// the first) and its minimum and maximum; NEP makes an instruction on one
// number leave the rest of its destination as it was. Without them a
// result that is a NaN is the interpreter's to compute.
//
// hostLSE: the atomic instructions of ARMv8.1 (LDADD, CAS and their kin),
// with which translated code does the guest's atomic instructions among
// several CPUs (lockable). Without them the interpreter does.
var hostFlagM, hostFlagM2, hostAFP = host.ARM64.FlagM, host.ARM64.FlagM2, host.ARM64.AFP

var hostLSE = host.ARM64.LSE

func hostOK() bool { return true }

const noStack = 1 << 52

// keptFlags is for an x86-64 host's exits, which may keep the flags aside.
func (e *engine) keptFlags(*exitDesc) {}

// unstack forgets the stack's page: something may have changed what it is,
// or it may no longer be written to without the engine's hearing of it.
func (e *engine) unstack() { e.st.slot[slotStack] = noStack }

// pageTable is the table of the guest's pages as translated code reads it:
// an entry at a time, with one load of two registers.
type pageTable [tlbSize]struct{ rtag, wtag, host, _ uint64 }

func (t *pageTable) at(i uint64) tlbEntry {
	e := &t[i]
	return tlbEntry{e.rtag, e.wtag, e.host}
}

func (t *pageTable) set(i uint64, e tlbEntry) {
	t[i].rtag, t[i].wtag, t[i].host = e.rtag, e.wtag, e.host
}

// emptyTag is the tag of entry i of the table while it has no page: the
// address of a page whose place in the table is another. Translated code
// adds the size of an access to what the tag leaves of its address, without
// a look at whether the sum wraps around to a small number (see lookup).
// With an address that has this entry it cannot: the bits that pick the
// entry would have to differ from the tag's in every place. They are the
// same as the tag's for a page's own tag; and of the empty tags, zero has
// them all different only for the last entry, which is why that one, too,
// has the tag of the second page.
func emptyTag(i uint64) uint64 {
	if i == 0 || i == tlbSize-1 {
		return 1 << 12
	}
	return 0
}

// patch makes the branch at site go to target.
func (e *Code) patch(site, target uintptr) {
	i := int(site - e.codeBase)
	host.BeginWrite()
	// One instruction, which the other CPUs see change at once: a B, or a
	// BL that stays one (translator.guestCall).
	w := (*uint32)(unsafe.Pointer(&e.code[i]))
	atomic.StoreUint32(w, atomic.LoadUint32(w)&(1<<31)|0x14000000|uint32((int64(target)-int64(site))>>2)&0x03ffffff)
	host.EndWrite(unsafe.Pointer(&e.code[i]), 4)
}

// emitStubs makes the code that enters and leaves translated code. On the
// way in the guest's registers come from the frame, and on the way out
// they go back.
func (e *Code) emitStubs() {
	var a asm
	slot := func(s int) int { return 8 * s }
	a.mov(true, hSt, 0)
	a.store(8, 30, hSt, slot(slotLR))
	a.load(8, hB, hSt, slot(slotRegs))
	for i := range uint32(16) {
		a.loadq(i, hB, frameXMM+64*int(i))
	}
	a.load(8, hA, hSt, slot(slotNZCV))
	a.msrNZCV(hA)
	a.load(8, hPF, hSt, slot(slotPF))
	a.load(8, hAF, hSt, slot(slotAF))
	a.load(8, hBud, hSt, slot(slotBudget))
	a.load(8, hPg, hSt, slot(slotPage))
	a.load(8, hG, hSt, slot(slotGroup))
	for g := uint32(0); g < 16; g += 2 {
		a.pair(true, g, g+1, hB, frameGPR+8*int(g))
	}
	a.load(8, hA, hSt, slot(slotA))
	a.load(8, hB, hSt, slot(slotResume))
	a.br(hB)

	// Out: the exit is in hB, and hA has a pc or an address for it.
	exit := a.pos()
	a.store(8, hB, hSt, slot(slotInfo))
	a.store(8, hA, hSt, slot(slotA))
	a.load(8, hB, hSt, slot(slotRegs))
	for g := uint32(0); g < 16; g += 2 {
		a.pair(false, g, g+1, hB, frameGPR+8*int(g))
	}
	for i := range uint32(16) {
		a.storeq(i, hB, frameXMM+64*int(i))
	}
	a.mrsNZCV(hA)
	a.store(8, hA, hSt, slot(slotNZCV))
	a.store(8, hPF, hSt, slot(slotPF))
	a.store(8, hAF, hSt, slot(slotAF))
	a.store(8, hBud, hSt, slot(slotBudget))
	a.store(8, hPg, hSt, slot(slotPage))
	a.store(8, hG, hSt, slot(slotGroup))
	// The host's control of floating point again, if the guest's took its
	// place, and what the guest raised kept for save.
	a.load(8, hA, hSt, slot(slotFPOn))
	off := a.cbz(true, hA)
	a.emit(0xd53b4420 | hA) // MRS hA, FPSR
	a.load(8, hB, hSt, slot(slotFPSR))
	a.rrr(opORR, true, hA, hA, hB)
	a.store(8, hA, hSt, slot(slotFPSR))
	a.load(8, hA, hSt, slot(slotHostFP))
	a.msrFPCR(hA)
	a.store(8, zr, hSt, slot(slotFPOn))
	a.bind(off)
	a.load(8, 30, hSt, slot(slotLR))
	a.emit(0xd65f03c0) // RET

	// The guest's control of floating point in place of the host's: code
	// that computes with floating point calls this where it finds that the
	// host's is still there. Writing FPCR costs as much as everything else
	// on the way in and out together, and most code never needs it.
	fp := a.pos()
	a.mrsFPCR(hA)
	a.store(8, hA, hSt, slot(slotHostFP))
	a.load(8, hA, hSt, slot(slotFP))
	a.msrFPCR(hA)
	a.emit(0xd51b443f) // MSR FPSR, XZR
	a.movImm(hA, 1)
	a.store(8, hA, hSt, slot(slotFPOn))
	a.emit(0xd65f03c0) // RET
	// The stack's page from the table, for an address in hA that is not
	// in the page which the state remembers: the host's address of the
	// page in hB, or zero if the table does not have it. A page that may
	// be written to is the one to remember from now on. These use hC.
	var helpers [2]int
	for write := range 2 {
		helpers[write] = a.pos()
		a.ubfx(true, hB, hA, 12, tlbBits)
		a.rrs(opADD, true, hB, hSt, hB, 5)
		a.load(8, hC, hB, tlbOff+8*write)
		a.rrr(opEOR, true, hC, hC, hA)
		a.lsr(true, hC, hC, 12)
		miss := a.cbnz(true, hC)
		keep := -1
		if write == 0 {
			a.load(8, hC, hB, tlbOff+8)
			a.rrr(opEOR, true, hC, hC, hA)
			a.lsr(true, hC, hC, 12)
		}
		a.load(8, hB, hB, tlbOff+16)
		if write == 0 {
			keep = a.cbnz(true, hC)
		}
		a.lsr(true, hC, hA, 12)
		a.pair(false, hC, hB, hSt, slot(slotStack))
		if keep >= 0 {
			a.bind(keep)
		}
		a.emit(0xd65f03c0) // RET
		a.bind(miss)
		a.movImm(hB, 0)
		a.emit(0xd65f03c0)
	}
	div := a.divide128()
	// A return that the ring of calls has no call for: to the guest's
	// address in hA, which the engine looks up (exit 0, Code.landing).
	landing := a.pos()
	a.movImm(hB, 0)
	a.to(a.b(), exit)
	native := a.pos()
	emitNative(&a)
	e.entry = e.install(a.bytes(nil))
	e.div128 = e.entry + uintptr(4*div)
	e.exitCommon = e.entry + uintptr(4*exit)
	e.fpOn = e.entry + uintptr(4*fp)
	e.stackRead, e.stackWrite = e.entry+uintptr(4*helpers[0]), e.entry+uintptr(4*helpers[1])
	e.landing = e.entry + uintptr(4*landing)
	e.native = e.entry + uintptr(4*native)
	e.stubs = e.pos
}

// begin readies what the engine has of its own for its code: the slots
// that its stubs and translated code read.
func (e *engine) begin() {
	e.st.slot[slotStack] = noStack
	e.strConsts()
	e.evexConsts()
	e.st.own()
}

// watch, readyBudget, give and budgetFault are for an x86-64 host, whose
// translated code may keep the budget in the stack pointer: this one keeps
// it in a register of its own.
func (c *Code) watch()                    {}
func (e *engine) readyBudget() bool       { return true }
func (e *engine) give(left uint64) uint64 { return left }
func (e *engine) budgetFault() *exitDesc  { panic("x64: a fault of translated code") }

// jcIndex is the place in the jump cache of the block at pc: its low bits
// and the ones above them, added, so that code which is far apart, as a
// program's is from what it compiled while it ran, shares few places.
func jcIndex(pc uint64) uint64 { return (pc + bits.RotateLeft64(pc, 64-jcBits)) & (jcSize - 1) }

// jcSkip is how many of a pc's low bits have no say in its place.
const jcSkip = 0

// mapState is the memory of the state of an address space, and all of it.
// An x86-64 host has link slots after the state, where a jump to another
// page costs less than a look in the jump cache; here it costs the same,
// and translated code has none.
func mapState(size int) (mem, all []byte, err error) {
	mem, err = host.MapTable(size)
	return mem, mem, err
}

// own gives the state's slots what they have of the state itself: where
// its jump cache is, and the last call of its ring. disown keeps that call
// before the slots go to other state (engine.switchTo).
func (st *state) own() {
	st.slot[slotJC] = uint64(uintptr(unsafe.Pointer(&st.jc[0])))
	st.slot[slotRing] = st.ring.top
}

func (st *state) disown() { st.ring.top = st.slot[slotRing] }

// callRing is the ring of calls: 32 of them at a multiple of 512 (ringAt), and
// the last one while the slots are another state's (disown).
type callRing struct {
	at  [48][2]uint64
	top uint64
}

// ringAt returns the places of the ring of calls: 32 of 16 bytes, from a
// multiple of 512, so that translated code goes round with BFXIL. Each has
// a return address of the guest and where the host returns to for it.
func (st *state) ringAt() [][2]uint64 {
	skip := (512 - uintptr(unsafe.Pointer(&st.ring.at[0]))&511) & 511 / 16
	return st.ring.at[skip:][:32]
}

// unring forgets every call of the ring: a return of the guest to any
// address goes to landing, which leaves for the engine.
func (st *state) unring(landing uintptr) {
	ring := st.ringAt()
	for i := range ring {
		ring[i] = [2]uint64{1, uint64(landing)}
	}
	st.ring.top = uint64(uintptr(unsafe.Pointer(&ring[0])))
	st.slot[slotRing] = st.ring.top
}

// divide128 emits the stub that divides the 128 bits of RDX:RAX by hT1, of
// which RDX is less: the quotient goes to RAX and the remainder to RDX,
// and hA is zero. If RDX is not less, the quotient does not fit, and the
// stub changes nothing but hA, which is not zero. It keeps the flags, and
// uses hB, hC, hT0, hT1, hT2, vT1 and vT2. It returns where it starts.
//
// It is Hacker's Delight's divlu: the divisor shifted until its top bit is
// set, and two digits of 32 bits of the quotient, each estimated from the
// upper half of the divisor and corrected at most twice.
func (a *asm) divide128() int {
	const rax, rdx = 0, 2
	start := a.pos()
	a.mrsNZCV(hC)
	a.store(8, hC, hSt, 8*slotDivFlags)
	a.movImm(hA, 1)
	a.rrr(opSUBS, true, zr, rdx, hT1)
	over := a.bcond(cHS)
	a.emit(0xdac01000 | hT1<<5 | hT0) // CLZ: the shift
	a.shiftv(0, true, hT1, hT1, hT0)
	a.shiftv(0, true, rdx, rdx, hT0)
	a.lsr(true, hA, rax, 1)
	a.logic(opEORi, opEOR, true, hB, hT0, 63, hB)
	a.shiftv(1, true, hA, hA, hB) // what RAX has for RDX: none for no shift
	a.rrr(opORR, true, rdx, rdx, hA)
	a.shiftv(0, true, rax, rax, hT0)
	a.emit(0x9e670000 | hT0<<5 | vT2) // the shift, kept for the remainder
	a.lsr(true, hA, hT1, 32)          // the divisor's upper half
	// The first digit in hC, from RDX and the upper half of RAX.
	digit := func(high uint32, low func(d uint32)) {
		a.emit(0x9ac00800 | hA<<16 | high<<5 | hC)           // UDIV
		a.emit(0x9b008000 | hA<<16 | high<<10 | hC<<5 | hT2) // MSUB: the rest
		again := a.pos()
		a.lsr(true, hT0, hC, 32)
		adjust := a.cbnz(true, hT0)
		a.logic(opANDi, opAND, true, hT0, hT1, 0xffffffff, hT0)
		a.emit(0x9b007c00 | hT0<<16 | hC<<5 | hT0) // MUL: digit times the lower half
		a.lsl(true, hB, hT2, 32)
		low(hB)
		a.rrr(opSUBS, true, zr, hT0, hB)
		done := a.bcond(cLS)
		a.bind(adjust)
		a.addImm(true, hC, hC, -1, hC)
		a.rrr(opADD, true, hT2, hT2, hA)
		a.lsr(true, hT0, hT2, 32)
		a.to(a.cbz(true, hT0), again)
		a.bind(done)
	}
	upper := func(d uint32) { a.rrsr(opADD, true, d, d, rax, 1, 32) }
	lower := func(d uint32) { a.emit(0x8b204000 | rax<<16 | d<<5 | d) } // ADD, UXTW
	digit(rdx, upper)
	// What is left: RDX and the upper half of RAX less the digit times
	// the divisor.
	a.lsl(true, hB, rdx, 32)
	upper(hB)
	a.emit(0x9b008000 | hT1<<16 | hB<<10 | hC<<5 | hB) // MSUB
	a.mov(true, rdx, hC)                               // the first digit
	a.emit(0x9e670000 | hB<<5 | vT1)
	digit(hB, lower)
	// The remainder, shifted back, and the quotient.
	a.emit(0x9e660000 | vT1<<5 | hB)
	a.lsl(true, hB, hB, 32)
	lower(hB)
	a.emit(0x9b008000 | hT1<<16 | hB<<10 | hC<<5 | hB) // MSUB
	a.emit(0x9e660000 | vT2<<5 | hT0)
	a.shiftv(1, true, hB, hB, hT0)
	a.rrs(opADD, true, rax, hC, rdx, 32)
	a.mov(true, rdx, hB)
	a.movImm(hA, 0)
	a.bind(over)
	a.load(8, hC, hSt, 8*slotDivFlags)
	a.msrNZCV(hC)
	a.emit(0xd65f03c0) // RET
	return start
}

// missAt says which access exit d left for: its place in the table and the
// guest address, which translated code leaves in hA.
func (e *engine) missAt(d *exitDesc) (i, va uint64, ok bool) {
	va = e.st.slot[slotA]
	return va >> 12 & (tlbSize - 1), va, true
}

// hostUsable reports whether translated code can run with the task's
// control of floating point: not with denormals taken for zero or results
// flushed to it, which AArch64 does otherwise than x86-64.
func hostUsable(r *registers) bool {
	// A guest that is offered AVX runs VEX instructions here, and one
	// offered AVX-512 EVEX instructions and those of the opmask registers:
	// they need the kernel to have enabled them in XCR0, as it does.
	return r.mxcsr&(1<<15|1<<6) == 0 && (SupportedISA&isaAVX == 0 || r.xcr0&6 == 6) &&
		(SupportedISA&isaAVX512F == 0 || r.xcr0&0xe6 == 0xe6)
}

// load gives the state what translated code has there of the task's
// registers, and save gives the task what it left there. last is the exit
// that translated code took last, if it ran.
func (e *engine) load(r *registers) {
	st := e.st
	f := r.flags
	// C is the guest's carry inverted.
	st.slot[slotNZCV] = f&SF<<24 | f&ZF<<24 | (^f&CF)<<29 | f&OF<<17
	parity := uint64(1)
	if f&PF != 0 {
		parity = 0
	}
	st.slot[slotPF] = parity
	st.slot[slotAF] = parity ^ f&AF
	// Rounding: x86-64 has down as 1 and up as 2, AArch64 the other way.
	rc := uint64(r.mxcsr >> 13 & 3)
	st.slot[slotFP] = (rc>>1 | rc&1<<1) << 22
	if hostAFP {
		st.slot[slotFP] |= 1<<1 | 1<<2 // AH and NEP
	}
	st.slot[slotFPSR], st.slot[slotFPOn] = 0, 0
}

func (e *engine) save(r *registers, last *exitDesc) {
	st := e.st
	nzcv := st.slot[slotNZCV]
	carry := ^nzcv >> 29 & 1
	if last != nil && last.carry {
		carry ^= 1
	}
	parity := st.slot[slotPF]
	f := carry | nzcv>>24&(SF|ZF) | nzcv>>17&OF | (parity^st.slot[slotAF])&AF
	if bits.OnesCount8(uint8(parity))&1 == 0 {
		f |= PF
	}
	r.flags = r.flags&^ArithmeticFlags | f
	// The exceptions that the host raised, as MXCSR has them: invalid,
	// denormal, division by zero, overflow, underflow, inexact.
	fpsr := uint32(st.slot[slotFPSR])
	r.mxcsr |= fpsr&1 | fpsr>>7&1<<1 | fpsr>>1&1<<2 | fpsr>>2&1<<3 | fpsr>>3&1<<4 | fpsr>>4&1<<5
}

func hidesV4() bool { return false }

// hostV4ISA: no host but an x86-64 one with AVX-512 has guests offered
// x86-64-v4 (SupportedISA).
func hostV4ISA() uint64 { return 0 }
