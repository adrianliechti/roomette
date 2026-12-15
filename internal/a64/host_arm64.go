package a64

import (
	"encoding/binary"
	"sync/atomic"
	"unsafe"

	"github.com/adrianliechti/roomette/internal/host"
	"golang.org/x/sys/cpu"
)

// The AArch64 host: what the engine needs from the code generator besides
// translate (translate_arm64.go).

// hostOK says whether the processor has what the translations use: any does.
func hostOK() bool { return true }

// Only allocated register instructions supported by this processor may be
// copied into a translated block. The Go interpreter implements optional
// guest extensions even on processors without the corresponding hardware.
func hostRegisterOp(i uint32) bool {
	if i>>25&7 != 7 {
		if i&0x1fe0e000 == 0x1ac04000 {
			return cpu.ARM64.HasCRC32
		}
		return true
	}
	if i>>24 == 0xce {
		switch {
		case i&0xfffffc00 == 0xcec08000:
			return cpu.ARM64.HasSHA512
		case i&0xffe0f000 == 0xce608000:
			if i>>10&3 == 3 {
				return cpu.ARM64.HasSHA3
			}
			return cpu.ARM64.HasSHA512
		case i&0xffc08000 == 0xce000000, i&0xffe00000 == 0xce800000:
			return cpu.ARM64.HasSHA3
		default:
			return false
		}
	}
	ins, err := decodeInstruction(i)
	if err != nil {
		return hostExtension(i)
	}
	switch ins.Op.String() {
	case "AESE", "AESD", "AESMC", "AESIMC":
		return cpu.ARM64.HasAES
	case "SHA1C", "SHA1M", "SHA1P", "SHA1SU0", "SHA1SU1", "SHA1H":
		return cpu.ARM64.HasSHA1
	case "SHA256H", "SHA256H2", "SHA256SU0", "SHA256SU1":
		return cpu.ARM64.HasSHA2
	case "PMULL", "PMULL2":
		return i>>22&3 != 3 || cpu.ARM64.HasPMULL
	}
	return true
}

// hostState is the generator's part of an Engine.
type hostState struct {
	words, coldWords []uint32 // of the block being translated
}

// segmented says that blocks have their stubs apart from their paths.
const segmented = true

// segmentSize is how much of the code one part of it takes at a time, the
// blocks' straight paths or their stubs (Code.hotEnd), at most: an eighth
// of a small code. segmentsNear is how far apart the two parts of a block
// may be: what a conditional branch reaches.
const (
	segmentSize  = 256 << 10
	segmentsNear = 1 << 20
)

// install copies host code to the arena and returns its address.
func (e *Code) install(w []uint32) uintptr { return e.put(&e.pos, w) }

// installCold copies the stubs of a block to their segment.
func (e *Code) installCold(w []uint32) uintptr { return e.put(&e.cold, w) }

func (e *Code) put(at *int, w []uint32) uintptr {
	p := e.code[*at : *at+4*len(w)]
	host.BeginWrite()
	for i, v := range w {
		binary.LittleEndian.PutUint32(p[4*i:], v)
	}
	host.EndWrite(unsafe.Pointer(&p[0]), len(p))
	*at += len(p)
	return uintptr(unsafe.Pointer(&p[0]))
}

// emitStubs makes the code that enters and leaves translated code.
func (e *Code) emitStubs() {
	var a asm
	pairs := func(f func(h1, h2 uint32, off int64), one func(h uint32, off uint32)) {
		// The guest registers that live in host registers: two that
		// follow each other in struct kw_regs move at once.
		var regs []uint32
		for g := uint32(0); g < 31; g++ {
			if gmap[g]&isMem == 0 {
				regs = append(regs, g)
			}
		}
		for i := 0; i < len(regs); i++ {
			if i+1 < len(regs) && regs[i+1] == regs[i]+1 {
				f(uint32(gmap[regs[i]]), uint32(gmap[regs[i+1]]), int64(8*regs[i]))
				i++
			} else {
				one(uint32(gmap[regs[i]]), 8*regs[i])
			}
		}
	}
	// Entry: R0 is the state. The host's link register is all that the
	// caller needs back.
	a.movReg(rSt, 0)
	a.storeSlot(30, slotHostLR)
	a.loadSlot(rT0, slotRegs)
	a.emit(0xd53b4400 | rT1) // mrs x17, fpcr
	a.storeSlot(rT1, slotFPCR)
	a.ldrW(rT2, rT0, RegFPCR)
	a.emit(0xeb00001f | rT2<<16 | rT1<<5) // cmp x17, x26
	a.emit(0x54000040)                    // b.eq over the next
	a.emit(0xd51b4400 | rT2)              // msr fpcr, x26
	a.ldrW(rT1, rT0, RegFPSR)
	a.emit(0xd51b4420 | rT1) // msr fpsr, x17
	a.ldrW(rT1, rT0, RegNZCV)
	a.emit(0xd51b4200 | rT1) // msr nzcv, x17
	for i := uint32(0); i < 32; i += 2 {
		a.ldpQ(i, i+1, rT0, RegV+16*int64(i))
	}
	a.ldrX(rSP, rT0, RegSP)
	pairs(func(g1, g2 uint32, off int64) { a.ldpX(g1, g2, rT0, off) }, func(g, off uint32) { a.ldrX(g, rT0, off) })
	a.loadSlot(rBudget, slotBudget)
	a.loadSlot(rT1, slotResume)
	a.br(rT1)

	// Exit: rT0 names the exit.
	exit := a.pos()
	a.storeSlot(rT0, slotInfo)
	a.storeSlot(rBudget, slotBudget)
	a.loadSlot(rT1, slotRegs)
	pairs(func(g1, g2 uint32, off int64) { a.stpX(g1, g2, rT1, off) }, func(g, off uint32) { a.strX(g, rT1, off) })
	a.strX(rSP, rT1, RegSP)
	for i := uint32(0); i < 32; i += 2 {
		a.stpQ(i, i+1, rT1, RegV+16*int64(i))
	}
	a.emit(0xd53b4200 | rT0) // mrs x16, nzcv
	a.strW(rT0, rT1, RegNZCV)
	a.emit(0xd53b4420 | rT0) // mrs x16, fpsr
	a.strW(rT0, rT1, RegFPSR)
	a.emit(0xd53b4400 | rT0) // mrs x16, fpcr
	a.strW(rT0, rT1, RegFPCR)
	a.loadSlot(rT2, slotFPCR)
	a.emit(0xeb00001f | rT2<<16 | rT0<<5) // cmp x16, x26
	a.emit(0x54000040)                    // b.eq over the next
	a.emit(0xd51b4400 | rT2)              // msr fpcr, x26
	a.loadSlot(30, slotHostLR)
	a.emit(0xd65f03c0) // ret

	// The way of an access through the stack pointer to the table of
	// pages, from its stub (translator.stackStub), which has rT1 point at
	// two words: the access's displacement times 16 plus its size less 1,
	// and its exit to the dispatcher. It remembers the page that the
	// access is in as the stack's (state.stack), and goes back to the word
	// after those two with what the host adds to the address in rT1 and
	// the address in rT0. It reaches for the page through the exit if the
	// table does not have it.
	address := func() { // rT2 = the first byte, rT0 = the last
		a.storeSlot(rT1, slotStub)
		a.emit(0xb9800000 | rT1<<5 | rT0)                   // ldrsw x16, [x17]
		a.emit(0x9344fc00 | rT0<<5 | rT2)                   // asr x26, x16, #4
		a.emit(0x8b000000 | rT2<<16 | rSP<<5 | rT2)         // add x26, x25, x26
		a.emit(0x92400c00 | rT0<<5 | rT0)                   // and x16, x16, #15
		a.emit(0x8b000000 | rT0<<16 | rT2<<5 | rT0)         // add x16, x26, x16
		a.emit(0x92740000 | (tlbBits-1)<<10 | rT2<<5 | rT1) // and x17, x26, #(tlbSize-1)<<12
		a.emit(0x8b401c00 | rT1<<16 | rSt<<5 | rT1)         // add x17, x27, x17, lsr #7
	}
	tag := func() int { // compares the tag in rT2 with the last byte's page
		a.emit(0xca400000 | rT0<<16 | 12<<10 | rT2<<5 | rT2) // eor x26, x26, x16, lsr #12
		return a.cbnz(rT2)
	}
	remember := func(store bool) {
		a.emit(0xd340fc00 | 12<<16 | rT0<<5 | rT2) // lsr x26, x16, #12
		a.stpX(rT2, rT1, rSt, stackLoads)
		if !store {
			a.emit(0x92800000 | rT2) // movn x26, #0: noPage
		}
		a.stpX(rT1, rT2, rSt, stackStores)
	}
	var misses []int
	stackStore := a.pos()
	address()
	a.ldpX(rT2, rT1, rT1, 16)
	misses = append(misses, tag())
	remember(true)
	back := a.pos()
	a.loadSlot(rT2, slotStub)
	a.emit(0xb9800000 | rT2<<5 | rT0)           // ldrsw x16, [x26]
	a.emit(0x9344fc00 | rT0<<5 | rT0)           // asr x16, x16, #4
	a.emit(0x8b000000 | rT0<<16 | rSP<<5 | rT0) // add x16, x25, x16
	a.addImm(rT2, rT2, 8)
	a.br(rT2)
	// A load takes the entry to store through if there is one: the page
	// takes stores through the stack pointer then too.
	stackLoad := a.pos()
	address()
	a.ldrX(rT2, rT1, 16)
	ro := tag()
	a.ldrX(rT1, rT1, 24)
	remember(true)
	a.b(back)
	a.bind(ro)
	a.ldpX(rT2, rT1, rT1, 0)
	misses = append(misses, tag())
	remember(false)
	a.b(back)
	for _, at := range misses {
		a.bind(at)
	}
	a.loadSlot(rT2, slotStub)
	a.ldrW(rT0, rT2, 4)
	a.b(exit)

	// A return that the ring has no call for: to the guest's address in
	// rT0, which the dispatcher looks up (exit 0, Code.landing).
	landing := a.pos()
	a.storeSlot(rT0, slotAux)
	a.movConst(rT0, 0)
	a.b(exit)

	native := a.pos()
	emitNative(&a)
	clear := a.pos()
	emitClear(&a)

	e.entry = e.install(a.w)
	e.exitCommon = e.entry + 4*uintptr(exit)
	e.stackLoad = e.entry + 4*uintptr(stackLoad)
	e.stackStore = e.entry + 4*uintptr(stackStore)
	e.landing = e.entry + 4*uintptr(landing)
	e.native = e.entry + 4*uintptr(native)
	e.nativeClear = e.entry + 4*uintptr(clear)
	e.stubs = e.pos
	if host.PerfMap {
		end := e.entry + 4*uintptr(len(a.w))
		host.NameCodes(func(add func(uintptr, int, string)) {
			// The engine's own code, in the order it has it.
			add(e.entry, int(e.exitCommon-e.entry), "arm64:engine entry")
			add(e.exitCommon, int(e.stackStore-e.exitCommon), "arm64:engine exit")
			add(e.stackStore, int(e.stackLoad-e.stackStore), "arm64:engine stack store")
			add(e.stackLoad, int(e.landing-e.stackLoad), "arm64:engine stack load")
			add(e.landing, int(e.native-e.landing), "arm64:engine landing")
			add(e.native, int(e.nativeClear-e.native), "arm64:engine native entry")
			add(e.nativeClear, int(end-e.nativeClear), "arm64:engine native clear")
		})
	}
}

// reg reads a guest register while translated code is not running.
func (e *Engine) reg(regs []byte, g uint8) uint64 {
	switch {
	case g == 31:
		return binary.LittleEndian.Uint64(regs[RegSP:])
	case gmap[g]&isMem != 0:
		return e.st.pre[memSlot(gmap[g])]
	}
	return binary.LittleEndian.Uint64(regs[8*int(g):])
}

// setReg writes a guest register while translated code is not running. 31
// is the zero register.
func (e *Engine) setReg(regs []byte, g uint8, v uint64) {
	switch {
	case g == 31:
	case gmap[g]&isMem != 0:
		e.st.pre[memSlot(gmap[g])] = v
	default:
		binary.LittleEndian.PutUint64(regs[8*int(g):], v)
	}
}

// syncIn takes over the guest registers that translated code keeps in the
// state, and syncOut gives them back.
func (e *Engine) syncIn(regs []byte) {
	for _, g := range memRegs {
		e.st.pre[memSlot(gmap[g])] = binary.LittleEndian.Uint64(regs[8*int(g):])
	}
	e.st.pre[slotTPIDR] = binary.LittleEndian.Uint64(regs[RegTPIDR:])
	// SVE's predicates and FFR, which follows them, past the part of
	// struct kw_regs that regs has.
	regs = regs[:regsFrame]
	for k := range 4 {
		e.st.pre[slotPred+k] = binary.LittleEndian.Uint64(regs[RegP+8*k:])
	}
	e.st.pre[slotPred+4] = uint64(binary.LittleEndian.Uint16(regs[RegFFR:]))
}

func (e *Engine) syncOut(regs []byte) {
	for _, g := range memRegs {
		binary.LittleEndian.PutUint64(regs[8*int(g):], e.st.pre[memSlot(gmap[g])])
	}
	binary.LittleEndian.PutUint64(regs[RegTPIDR:], e.st.pre[slotTPIDR])
	regs = regs[:regsFrame]
	for k := range 4 {
		binary.LittleEndian.PutUint64(regs[RegP+8*k:], e.st.pre[slotPred+k])
	}
	binary.LittleEndian.PutUint16(regs[RegFFR:], uint16(e.st.pre[slotPred+4]))
}

// patch makes the branch at site go to target.
func (e *Code) patch(site, target uintptr) {
	i := int(site - e.codeBase)
	host.BeginWrite()
	// One instruction, which the other CPUs see change at once. A BL
	// stays one: the branch of a call (translator.call).
	w := (*uint32)(unsafe.Pointer(&e.code[i]))
	atomic.StoreUint32(w, bAbs(site, 0, target)|*w&(1<<31))
	host.EndWrite(unsafe.Pointer(&e.code[i]), 4)
}
