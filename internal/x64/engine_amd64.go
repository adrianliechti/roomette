package x64

import (
	"cmp"
	"fmt"
	"math/bits"
	"slices"
	"sync/atomic"
	"unsafe"

	"github.com/adrianliechti/roomette/internal/host"
	"golang.org/x/sys/cpu"
)

// What the engine (engine.go) needs of an x86-64 host.

// codeSize is how much host code the engine keeps. When it is full the
// engine forgets every block and starts again. Only what is used of it
// takes memory.
const codeSize = 256 << 20

// maxCode is the most that the setting codecache may ask for.
const maxCode = 1024 << 20

// segmented says that the paths of blocks and their stubs lie apart
// (Code.hotEnd).
const segmented = true

// segmentSize is how much of the code one part of it takes at a time, the
// blocks' straight paths or their stubs (Code.hotEnd), at most: an eighth
// of a small code. A jump reaches all of it, so the two parts of a block
// may be anywhere (segmentsNear).
const (
	segmentSize  = 4 << 20
	segmentsNear = 1 << 62
	coldShare    = 1 // the stubs' segments are that much smaller
)

// Slots of state.slot, which translated code reaches through hSt.
const (
	slotBudget = iota // instructions left, signed
	slotPage          // the guest address of the page whose code is running
	slotInfo          // which exit was taken
	slotRegs          // host address of the task's register frame
	slotResume        // host address the entry stub jumps to
	slotFlags         // the guest's flags as LAHF and SETO leave them
	slotHostMX        // the host's MXCSR while guest code runs
	slotMX            // the guest's
	slotFS
	slotGS
	slotA   // hA as an exit left it: a guest pc, or what remains of an address
	slotB   // hB
	slotAux // the target of a call while its return address is pushed; a REP's address
	// The guest's flags as PUSHFQ leaves them, while the host's are not
	// all the guest's: translator.fs.
	slotKeep
	slotRCX // the guest's RCX during a look at the table that keeps hC; a REP's count
	// The host's address of the word of pending interrupts, which the
	// blocks of a CPU among several look at (CPU.Share).
	slotIRQ
	// The host's addresses of the bytes of the groups (groups.go) that
	// are open.
	slotGroup
	slotHome = slotGroup + groupSlots // the guest registers that have no host register, in order
	// Where faults of translated code are handled (Code.faulting): the
	// host's stack pointer while translated code has the budget in it,
	// and the budget's region (budgetRoom), where the stack pointer is at
	// a budget of none.
	slotHostSP = slotHome + 5
	slotBase   = slotHome + 6
	// The instruction of translated code that faulted, and in the next
	// slot the address (host.WatchFaultsInto).
	slotFault = slotHome + 7
	// What of a pc PDEP keeps as the place of its entry in the jump
	// cache (jcIndex), times 16. What of an address PEXT keeps as the
	// place of its page in the table, and what as the page: all but where
	// in the page it is (engine.give).
	slotJcMask   = slotHome + 9
	slotTlbMask  = slotHome + 10
	slotPageMask = slotHome + 11
	// The guest's opmask registers, on a host without AVX-512
	// (translate_evex_amd64.go).
	slotK = 32
	// A byte for each ZMM register of the guest that is not zero if the
	// upper half of the register may not be zeros, on a host without
	// AVX-512: the task's frame has those halves.
	slotUpper = slotK + 8
	// The registers of the halves that a block had on its way to one that
	// the jump cache did not have (translate_carry_amd64.go).
	slotCarry = slotUpper + 4
	// An opmask that translated code makes for itself (lowerCompress).
	slotCount = slotUpper + 5
	// Not zero where slotUpper is what the frame has, since load.
	slotUpperSet = slotUpper + 6
	nSlots       = slotUpper + 4 + 4
	slotNone     = nSlots - 1 // always zero
	slotLink     = slotAux    // the number of the link slot that asm.resolver fills

	tlbOff   = nSlots * 8
	readOff  = tlbOff + int32(unsafe.Offsetof(pageTable{}.read))
	writeOff = tlbOff + int32(unsafe.Offsetof(pageTable{}.write))
	hostOff  = tlbOff + int32(unsafe.Offsetof(pageTable{}.host))
	jcOff    = tlbOff + int32(unsafe.Sizeof(pageTable{}))
	ringPC   = int32(unsafe.Offsetof(state{}.ring) + unsafe.Offsetof(callRing{}.pc))
	ringSlot = int32(unsafe.Offsetof(state{}.ring) + unsafe.Offsetof(callRing{}.slot))
)

// pageTable is the table of the guest's pages as translated code reads it:
// the tags for reads, for writes, and where the pages start, each eight
// bytes from the one before, so that one PEXT of an address has the place of
// all three. The tags are negated: an address plus the tag is where in the
// page the address is, a sum that LEA makes without changing a flag. What
// lies between them keeps the three of one page out of each other's way in
// the processor's cache.
type pageTable struct {
	read  [tlbSize]uint64
	_     [cacheSkew]uint64
	write [tlbSize]uint64
	_     [cacheSkew]uint64
	host  [tlbSize]uint64
	_     [cacheSkew]uint64
}

// cacheSkew is 21 lines of 64 bytes.
const cacheSkew = 21 * 8

func (t *pageTable) at(i uint64) tlbEntry { return tlbEntry{-t.read[i], -t.write[i], t.host[i]} }

func (t *pageTable) set(i uint64, e tlbEntry) {
	t.read[i], t.write[i], t.host[i] = -e.rtag, -e.wtag, e.host
}

// tagOff is where the table has the tags for an access.
func tagOff(write bool) int32 {
	if write {
		return writeOff
	}
	return readOff
}

func slot(s int) opnd { return xm(hSt, int32(8*s)) }

// The homed registers and the slots after them fit before slotK.
const _ = uint(slotK - slotPageMask - 1)

// fcwOff is where a task's registers have the control word of x87.
const fcwOff = int32(unsafe.Offsetof(registers{}.fpuCW))

// homeSlot is where a guest register without a host register is.
var homeSlot = func() (m [16]opnd) {
	n := slotHome
	for g, h := range home {
		if h == homed {
			m[g] = slot(n)
			n++
		}
	}
	return
}()

// emptyTag is the tag of entry i of the table while it has no page: the
// address of a page whose place in the table is another. A look at the
// table subtracts the tag from an address and, where it leaves the flags
// alone (lookup), adds the access's size less one: what is below 4096 is a
// hit. Only an
// address in the tag's page or just below it can come out that small,
// which with this entry's place takes a tag of the next place: so the empty
// tag of the first and the last entry is the third page's.
func emptyTag(i uint64) uint64 {
	if i == 0 || i == tlbSize-1 {
		return 2 << 12
	}
	return 0
}

// hostOK reports whether the host runs every instruction that the guest is
// told it may use, and what the translator itself emits.
func hostOK() bool {
	return cpu.X86.HasSSE3 && cpu.X86.HasSSSE3 && cpu.X86.HasSSE41 && cpu.X86.HasSSE42 && cpu.X86.HasPOPCNT &&
		cpu.X86.HasBMI1 && cpu.X86.HasBMI2 && cpu.X86.HasCX16 && hostExtended()
}

// hostYMM reports whether the guest's YMM registers are the host's while
// translated code runs: whether the guest may have AVX and the host has
// it. A host without AVX leaves the guest's VEX instructions to the
// interpreter, and one without AVX2, FMA or F16C those of the extension
// (classifyAVX).
func hostYMM() bool { return SupportedISA&isaAVX != 0 && cpu.X86.HasAVX }

// hostZMM reports whether the guest's ZMM and opmask registers are the
// host's while translated code runs: whether the guest may have AVX-512
// and the host has all of it that the guest may (classifyEVEX).
func hostZMM() bool {
	return SupportedISA&isaAVX512F != 0 && hostYMM() && HostAVX512 && hostV4ISA() != 0
}

// hidesV4 reports whether a guest that is not offered the AVX-512 of
// SupportedISA can have its code translated: where that runs with the host's
// own ZMM registers, whose upper parts it then never changes but as AVX does.
func hidesV4() bool { return hostZMM() }

// hostV4ISA is V4ISA where the host's processor has all of it, and its
// system keeps the state: then guests are offered it (SupportedISA).
func hostV4ISA() uint64 {
	if cpu.X86.HasAVX512F && cpu.X86.HasAVX512DQ && cpu.X86.HasAVX512CD && cpu.X86.HasAVX512BW && cpu.X86.HasAVX512VL {
		return V4ISA
	}
	return 0
}

// HostAVX512 says whether translated code may use the host's AVX-512. Tests
// clear it to translate as on a host without it.
var HostAVX512 = true

// lowZMM reports whether the guest may have AVX-512 that the host has not,
// with the AVX2, FMA and BMI that translated code computes it with instead
// (translate_evex_amd64.go). The host's YMM registers are the low halves
// of the guest's ZMM0 to ZMM15; the rest of the guest's registers stay in
// the task's frame, and its opmask registers in the state.
func lowZMM() bool {
	return SupportedISA&isaAVX512F != 0 && hostYMM() && !hostZMM() && cpu.X86.HasAVX2 && cpu.X86.HasFMA &&
		cpu.X86.HasBMI1 && cpu.X86.HasBMI2 && cpu.X86.HasPOPCNT
}

// patch makes the jump at site go to target.
func (e *Code) patch(site, target uintptr) {
	i := int(site - e.codeBase)
	host.BeginWrite()
	rel := uint32(int64(target) - int64(site) - 5)
	if p := unsafe.Pointer(&e.code[i+1]); uintptr(p)%4 == 0 {
		// In code that several engines run, the jump's displacement is
		// aligned (translator.chain), and the other CPUs see it change
		// at once.
		atomic.StoreUint32((*uint32)(p), rel)
	} else {
		le.PutUint32(e.code[i+1:], rel)
	}
	host.EndWrite(unsafe.Pointer(&e.code[i]), 5)
}

// emitStubs makes the code that enters and leaves translated code. On the
// way in the guest's registers come from the frame, but for the few that
// translated code has in the state; on the way out they go back.
func (e *Code) emitStubs() {
	var a asm
	// At the start of the code, where watch said it would be: the way out
	// after a fault of translated code.
	var faulted int
	if e.faulting {
		a.movImm(false, slot(slotInfo), faultInfo)
		if lowZMM() {
			// The way out stores the host's registers over the frame's,
			// which has the guest's values of those that the block may have
			// borrowed (engine.giveBack). hC is free where a block looks at
			// the budget, as it is for unmap.
			lent := int32(unsafe.Offsetof(state{}.lent))
			a.mov(true, hC, slot(slotRegs))
			a.movdqy(0x7f, 0, xm(hSt, lent))
			for i := range int32(15) {
				a.movdqy(0x6f, 0, xm(hC, frameXMM+64*(i+1)))
				a.movdqy(0x7f, 0, xm(hSt, lent+32*(i+1)))
			}
			a.movdqy(0x6f, 0, xm(hSt, lent))
		}
		faulted = a.jmp()
	}
	resolver := len(a.b)
	resolved := a.resolver()
	enter := len(a.b)
	a.mov(true, hSt, xr(hRDI))
	if e.faulting {
		// The budget, from a count to the stack pointer.
		a.movTo(true, slot(slotHostSP), hRSP)
		a.mov(true, hRSP, slot(slotBudget))
		a.alu(aluAdd, true, hRSP, slot(slotBase))
	}
	a.mxcsr(3, slot(slotHostMX))
	a.mxcsr(2, slot(slotMX))
	a.mov(true, hA, slot(slotRegs))
	if lowZMM() {
		a.movImm(true, slot(slotCarry), 0)
		// slotUpper, from the frame's upper halves: VPTEST of each with
		// ones. Translated code keeps it as it changes them, so once
		// after load is enough.
		a.aluImm(aluCmp, false, slot(slotUpperSet), 0)
		set := a.jcc(ccNE)
		a.movImm(false, slot(slotUpperSet), 1)
		a.vones(0)
		for i := range int32(32) {
			a.vx(2, pp66, 1, false, 0, 0, xm(hA, frameXMM+64*i+32), 0x17)
			a.ins(0, false, 0, xm(hSt, 8*slotUpper+i), 0x0f, 0x95) // setnz
		}
		a.bind(set)
	}
	ymm, zmm := hostYMM(), hostZMM()
	var dirty, done int
	switch {
	case zmm:
		// The same of the upper parts of ZMM0 to ZMM15, which the
		// guest's VEX instructions clear: all sixteen ORed into ZMM16,
		// and its quadwords that are not zero in K1, which must have
		// none but the two of the XMM registers.
		a.movdqz(0x6f, 16, xm(hA, frameXMM))
		for i := range uint8(15) {
			a.evexIns(1, 1, true, 16, 16, xm(hA, frameXMM+64*int32(i+1)), 0xeb) // vporq
		}
		a.evexIns(2, 1, true, 16, 1, xr(16), 0x27) // vptestmq k1, zmm16, zmm16
		a.raw(0xc5, 0xf8, 0x93, 0xc1)              // kmovw eax, k1
		a.raw(0xa8, 0xfc)                          // test al, 0xfc
		dirty = a.jcc(ccNE)
	case ymm:
		// The upper halves of the guest's YMM registers are loaded only
		// if one of them is not zero: on Intel's processors an SSE
		// instruction is slower while they are in use.
		a.mov(true, hB, xm(hA, frameXMM+16))
		for i := range int32(32) {
			if i > 0 {
				a.alu(aluOr, true, hB, xm(hA, frameXMM+64*(i/2)+16+8*(i%2)))
			}
		}
		dirty = a.jcc(ccNE)
	}
	if cpu.X86.HasAVX {
		a.raw(0xc5, 0xf8, 0x77) // vzeroupper: the guest's code is SSE
	}
	for i := range uint8(16) {
		a.movdq(0x6f, i, xm(hA, frameXMM+64*int32(i)))
	}
	if ymm {
		done = a.jmp()
		a.bind(dirty)
		for i := range uint8(16) {
			if zmm {
				a.movdqz(0x6f, i, xm(hA, frameXMM+64*int32(i)))
			} else {
				a.movdqy(0x6f, i, xm(hA, frameXMM+64*int32(i)))
			}
		}
		a.bind(done)
	}
	if zmm {
		for i := range uint8(16) {
			a.movdqz(0x6f, 16+i, xm(hA, frameXMM+64*int32(16+i)))
		}
		for i := range uint8(8) {
			a.kmov(0x90, i, xm(hA, frameK+8*int32(i)))
		}
	}
	a.mov(false, hRAX, slot(slotFlags))
	a.loadFlags()
	for g, h := range home {
		if h != homed {
			a.mov(true, h, xm(hA, frameGPR+8*int32(g)))
		}
	}
	a.mov(true, hB, slot(slotB))
	a.mov(true, hA, slot(slotA))
	a.jmpMem(slot(slotResume))

	exit := len(a.b)
	a.movTo(true, slot(slotA), hA)
	a.movTo(true, slot(slotB), hB)
	a.mov(true, hA, slot(slotRegs))
	for g, h := range home {
		if h != homed {
			a.movTo(true, xm(hA, frameGPR+8*int32(g)), h)
		}
	}
	a.saveFlags()
	a.movTo(false, slot(slotFlags), hRAX)
	if e.faulting {
		a.alu(aluSub, true, hRSP, slot(slotBase))
		a.movTo(true, slot(slotBudget), hRSP)
		a.mov(true, hRSP, slot(slotHostSP))
	}
	for i := range uint8(16) {
		switch {
		case zmm:
			a.movdqz(0x7f, i, xm(hA, frameXMM+64*int32(i)))
		case ymm:
			a.movdqy(0x7f, i, xm(hA, frameXMM+64*int32(i)))
		default:
			a.movdq(0x7f, i, xm(hA, frameXMM+64*int32(i)))
		}
	}
	if zmm {
		for i := range uint8(16) {
			a.movdqz(0x7f, 16+i, xm(hA, frameXMM+64*int32(16+i)))
		}
		for i := range uint8(8) {
			a.kmov(0x91, i, xm(hA, frameK+8*int32(i)))
		}
	}
	if ymm {
		a.raw(0xc5, 0xf8, 0x77) // vzeroupper, for Go's code
	}
	a.mxcsr(3, slot(slotMX))
	a.mxcsr(2, slot(slotHostMX))
	a.raw(0xc3)
	if e.faulting {
		le.PutUint32(a.b[faulted:], uint32(exit-faulted-4))
	}
	le.PutUint32(a.b[resolved:], uint32(exit-resolved-4))
	native := len(a.b)
	a.emitNative(enter, e.faulting)
	start := e.install(a.b)
	e.native = start + uintptr(native)
	e.linkResolver = start + uintptr(resolver)
	e.entry = start + uintptr(enter)
	e.exitCommon = start + uintptr(exit)
	if lowZMM() {
		e.consts = e.install(zmmConsts())
	}
	e.stubs = e.pos
}

// resolver makes the code that a jump through a link slot goes to while the
// slot is not filled, with the slot's number in hB and the guest's pc in hA
// (translator.jump). Where the jump cache has the block, it fills the slot
// and goes on there; else it leaves through linkExit, by the jump at the
// offset that it returns, and the engine fills the slot (engine.run). A
// program that compiles code while it runs has its slots emptied again and
// again (engine.unlinkSlots), and the way through the engine is a hundred
// times as long as this one. It changes no flag: the guest's are on their
// way to the block.
func (a *asm) resolver() (out int) {
	links := int32(linkOff)
	a.movTo(true, slot(slotLink), hB)
	a.mov(true, hC, xr(hRCX))
	a.jcFind()
	hit := a.jrcxz()
	a.mov(true, hRCX, xr(hC))
	a.movImm(false, slot(slotInfo), linkExit)
	out = a.jmp()
	a.bind8(hit)
	a.mov(true, hB, xmi(hSt, hB, 0, jcOff+8))
	a.mov(true, hRCX, slot(slotLink))
	a.movTo(true, xmi(hSt, hRCX, 3, links), hB)
	// The slot is one more to empty (linkTable).
	a.mov(true, hB, xm(hSt, links+linkFilled))
	a.movTo(false, xmi(hSt, hB, 2, links+linkList), hRCX)
	a.lea(true, hB, xm(hB, 1))
	a.movTo(true, xm(hSt, links+linkFilled), hB)
	a.mov(true, hB, xr(hRCX))
	a.mov(true, hRCX, xr(hC))
	a.jmpMem(xmi(hSt, hB, 3, links))
	return out
}

// watch has a fault of translated code go on at the start of the code
// (emitStubs), where the host lets it. The budget is then in the host's
// stack pointer, which translated code has no other use for: a block is
// charged with LEA, and a load from the budget's region at the stack
// pointer faults where the budget does not cover it, with none of the
// flags changed.
func (c *Code) watch() {
	c.unwatch = host.WatchFaultsInto(c.codeBase, c.codeBase+uintptr(len(c.code)), c.codeBase, hSt, 8*slotFault)
	c.faulting = c.unwatch != nil
}

// jcIndex is the place in the jump cache of the block at pc: its low bits
// but for the last jcSkip, which a rotation and one PDEP of translated code
// take (asm.jcFind). The AArch64 host's adds the bits above them, which
// takes more instructions here than the places that it saves are worth.
func jcIndex(pc uint64) uint64 { return pc >> jcSkip & (jcSize - 1) }

// jcSkip is how many of a pc's low bits have no say in its place in the
// jump cache: blocks that start within 1<<jcSkip bytes of each other share
// one, which few do that anything but a branch of their own page goes to.
// The code of a page then has its places in 16 KiB of the jump cache, a
// quarter of what it takes with the bits: the processor has the cache's
// lines and pages at hand for four times the code.
const jcSkip = 2

// mapState is the memory of the state of an address space, and all of it,
// with the link slots right after the state.
func mapState(size int) (mem, all []byte, err error) {
	all, err = host.MapTable(int(linkOff + unsafe.Sizeof(linkTable{})))
	if err != nil {
		return nil, nil, err
	}
	return all[:size:linkOff], all, nil
}

// The budget's region is budgetRoom bytes that read as zeros, after a
// page that faults for a block charged more than what is left: the most
// budget that translated code takes at a time.
const (
	budgetRoom  = 1 << 20
	budgetGuard = 4096
)

// readyBudget maps the CPU's region of the budget, where the code has the
// budget in the stack pointer, and reports whether there is one.
func (e *engine) readyBudget() bool {
	if !e.faulting || e.budget != nil {
		return true
	}
	b, err := host.Reserve(budgetGuard + budgetRoom)
	if err != nil {
		return false
	}
	if host.CommitRead(b[budgetGuard:]) != nil {
		host.Release(b)
		return false
	}
	e.budget, e.budgetBase = b, uintptr(unsafe.Pointer(&b[budgetGuard]))
	return true
}

// give is how much of the budget left translated code takes.
func (e *engine) give(left uint64) uint64 {
	e.st.slot[slotJcMask] = (jcSize - 1) << 4
	e.st.slot[slotTlbMask] = (tlbSize - 1) << 12
	e.st.slot[slotPageMask] = ^uint64(1<<12 - 1)
	if !e.faulting {
		return left
	}
	e.st.slot[slotBase] = uint64(e.budgetBase)
	return min(left, budgetRoom)
}

// budgetFault is the exit of a fault of translated code: a block that
// looked at the budget's region and found that the budget does not cover
// it. The block gets back what it was charged, and the exit is the one of
// its site.
func (e *engine) budgetFault() *exitDesc {
	pc := uintptr(e.st.slot[slotFault])
	e.lock()
	i, ok := slices.BinarySearchFunc(e.sites, pc, func(s budgetSite, pc uintptr) int { return cmp.Compare(s.at, pc) })
	var site budgetSite
	if ok {
		site = e.sites[i]
	}
	e.unlock()
	if !ok {
		panic(fmt.Sprintf("x64: translated code faulted at %#x, at address %#x", pc, e.st.slot[slotFault+1]))
	}
	if site.sig != 0 {
		e.giveBack(site.sig)
	}
	d := e.exits.at(uint64(site.id))
	e.st.slot[slotBudget] += uint64(d.k)
	return d
}

// giveBack is translator.unmap for a block that left by a fault with halves
// of ZMM registers in host registers, whose plan has signature sig: the way
// out stored those registers as the guest's. The halves go to their places
// in the frame, and the guest's values of the registers, which the fault's
// code kept, back to theirs. XMM0 is no block's to borrow.
func (e *engine) giveBack(sig uint64) {
	r := e.c.r
	regs := uint16(sig)
	for h := sig &^ 0xffff; h != 0; h &= h - 1 {
		n := bits.TrailingZeros64(h)
		copy(r.zmm[n&31][32*(n>>5):][:32], r.zmm[bits.TrailingZeros16(regs)][:32])
		regs &= regs - 1
	}
	for b := uint16(sig); b != 0; b &= b - 1 {
		g := bits.TrailingZeros16(b)
		copy(r.zmm[g][:32], e.st.lent[g][:])
	}
}

// begin readies what the engine has of its own for its code.
func (e *engine) begin() { e.t.consts = e.consts }

// unstack is for a host whose translated code remembers a page that it may
// write to besides what the table says: this one does not.
func (e *engine) unstack() {}

// own gives the state's slots what they have of the state itself: nothing,
// on this host.
func (st *state) own() {}

// callRing is the ring of calls: the place of one is where the guest's stack
// pointer is before it and after its return (translator.ringPlace), so that
// returns find theirs also after a switch of stacks or a longjmp. It has
// the return address, inverted, and the link slot of the jump to it, which
// has where its block is, and loses it with whatever moves that. A place
// with no call has slot 0, which is no jump's and leaves for the engine.
type callRing struct {
	pc   [ringSize]uint64
	slot [ringSize]uint32
}

const ringSize = 256

// unring forgets every call of the ring.
func (st *state) unring(uintptr) { st.ring = callRing{} }

// disown is for a host whose slots have something of the ring.
func (st *state) disown() {}

// hostUsable reports whether translated code can run with the task's
// control of floating point: it runs with the guest's own MXCSR. A guest
// that is offered AVX runs its VEX instructions on the host: they need the
// kernel to have enabled them in XCR0, as it does. A guest that is offered
// AVX-512 on a host without it has it translated where the host has AVX2
// and FMA (lowZMM), with the state of AVX-512 enabled as the kernel does;
// on a host without those it runs here only while the upper halves of
// ZMM0 to ZMM15 are zeros, as its VEX instructions leave them: the host's
// YMM registers have no room for them.
func hostUsable(r *registers) bool {
	if SupportedISA&isaAVX == 0 {
		return true
	}
	if r.xcr0&6 != 6 {
		return false
	}
	if SupportedISA&isaAVX512F == 0 || !hostYMM() || hostZMM() {
		return true
	}
	if lowZMM() {
		return r.xcr0&0xe0 == 0xe0
	}
	for i := range 16 {
		if [32]byte(r.zmm[i][32:]) != [32]byte{} {
			return false
		}
	}
	return true
}

// missAt says which access exit d left for: its place in the table and the
// guest address. Translated code leaves the place in hB and the address in
// hA.
func (e *engine) missAt(d *exitDesc) (i, va uint64, ok bool) {
	st := e.st
	i = st.slot[slotB]
	if i >= tlbSize {
		return 0, 0, false
	}
	return i, st.slot[slotA], true
}

// keptFlags gives the guest the flags that translated code kept in
// slotKeep, for an exit taken while the host's flags were not all theirs:
// those of d.valid from the host's, the others from slotKeep.
func (e *engine) keptFlags(d *exitDesc) {
	if !d.kept {
		return
	}
	// slotFlags is as LAHF and SETO leave the flags: AH has SF, ZF, AF, PF
	// and CF where RFLAGS has them, AL has OF.
	var m uint64
	for _, f := range [...]struct {
		flag uint8
		bit  uint64
	}{{fC, 1 << 8}, {fP, 1 << 10}, {fA, 1 << 12}, {fZ, 1 << 14}, {fS, 1 << 15}, {fO, 1}} {
		if d.valid&f.flag != 0 {
			m |= f.bit
		}
	}
	k := e.st.slot[slotKeep]
	kept := (k>>8&0xd5|2)<<8 | k&1
	e.st.slot[slotFlags] = e.st.slot[slotFlags]&m | kept&^m
}

// load gives the state what translated code has there of the task's
// registers, and save gives the task what it left there. last is the exit
// that translated code took last, if it ran.
func (e *engine) load(r *registers) {
	st := e.st
	st.slot[slotFlags] = (r.flags&0xd5|2)<<8 | r.flags>>11&1
	st.slot[slotMX] = uint64(r.mxcsr&0xffff | 0x1f80)
	n := slotHome
	for g, h := range home {
		if h == homed {
			st.slot[n] = r.gpr[g]
			n++
		}
	}
	if lowZMM() {
		copy(st.slot[slotK:slotK+8], r.k[:])
		st.slot[slotUpperSet] = 0
	}
}

func (e *engine) save(r *registers, last *exitDesc) {
	st := e.st
	f := st.slot[slotFlags]
	r.flags = r.flags&^ArithmeticFlags | f>>8&0xd5 | f&1<<11
	r.mxcsr = r.mxcsr&^0xffff | uint32(st.slot[slotMX])&0xffff
	n := slotHome
	for g, h := range home {
		if h == homed {
			r.gpr[g] = st.slot[n]
			n++
		}
	}
	if lowZMM() {
		copy(r.k[:], st.slot[slotK:slotK+8])
	}
}
