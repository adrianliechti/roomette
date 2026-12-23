package a64

import (
	"encoding/binary"
	"sync/atomic"
	"unsafe"

	"github.com/adrianliechti/roomette/internal/host"
)

// The x86-64 host: what the engine needs from the code generator besides
// translate (translate_amd64.go). The guest's registers are in struct
// kw_regs, which translated code reaches through xRegs, but for the few that
// it keeps in host registers (pins): those are loaded on the way in and
// stored on the way out. The flags have a form of their own.

// hostState is the generator's part of an Engine.
type hostState struct {
	bytes []byte // of the block being translated
}

// segmented says that blocks have their stubs apart from their paths.
const segmented = true

// segmentSize is how much of the code one part of it takes at a time, the
// blocks' straight paths or their stubs (Code.hotEnd), at most: an eighth
// of a small code. A jump reaches all of it, so the two parts of a block
// may be anywhere (segmentsNear).
const (
	segmentSize  = 4 << 20
	segmentsNear = 1 << 62
)

// install copies host code to the arena and returns its address.
func (e *Code) install(b []byte) uintptr { return e.put(&e.pos, b) }

// installCold copies the stubs of a block to their segment.
func (e *Code) installCold(b []byte) uintptr { return e.put(&e.cold, b) }

func (e *Code) put(at *int, b []byte) uintptr {
	p := e.code[*at : *at+len(b)]
	host.BeginWrite()
	copy(p, b)
	host.EndWrite(unsafe.Pointer(&p[0]), len(p))
	*at += len(p)
	return uintptr(unsafe.Pointer(&p[0]))
}

// Slots that this host uses for the control and status of SSE: the host's,
// while guest code runs, and the guest's. The guest's always rounds to
// nearest with every exception masked, which is what the guest has as long
// as its FPCR is 0, and translated floating point runs only then. Its
// exception flags collect what the guest's FPSR is due.
const (
	slotHostMX = slotFPCR
	slotMX     = slotTPIDR
	mxDefault  = 0x1f80
)

// slotRSI has RSI while a block is left for the engine to make an access of
// it possible, and slotLookup what the first of the block's lookups found,
// with the others in the slots after it (lookup.go).
const (
	slotRSI    = 22
	slotLookup = 23
)

// emitStubs makes the code that enters and leaves translated code.
func (e *Code) emitStubs() {
	var a x86
	a.mov(true, xSt, xr(rdi))
	a.mxcsr(3, slot(slotHostMX))
	a.mxcsr(2, slot(slotMX))
	a.mov(true, xRegs, slot(slotRegs))
	a.mov(true, xLeft, slot(slotBudget))
	for _, p := range pins {
		a.mov(true, p.host, pinHome(p.guest))
	}
	a.mov(true, rsi, slot(slotRSI))
	a.jmpMem(slot(slotResume))
	exit := len(a.b) // rax names the exit
	a.movTo(true, slot(slotInfo), rax)
	a.movTo(true, slot(slotBudget), xLeft)
	for _, p := range pins {
		a.movTo(true, pinHome(p.guest), p.host)
	}
	a.movTo(true, slot(slotRSI), rsi)
	a.mxcsr(3, slot(slotMX))
	a.mxcsr(2, slot(slotHostMX))
	a.raw(0xc3) // ret
	e.entry = e.install(a.b)
	e.exitCommon = e.entry + uintptr(exit)
	e.stubs = e.pos
	if host.PerfMap {
		host.NameCode(e.entry, exit, "arm64:engine entry")
		host.NameCode(e.exitCommon, len(a.b)-exit, "arm64:engine exit")
	}
}

// pinHome is where struct kw_regs has a guest register that translated code
// keeps in a host register: every way out of translated code puts it back
// there, so that the engine and the kernel find all of them in one place.
func pinHome(g uint8) opnd {
	if g == 31 {
		return xm(xRegs, RegSP)
	}
	return xm(xRegs, 8*int32(g))
}

// reg reads a guest register while translated code is not running. 31 is
// the stack pointer.
func (e *Engine) reg(regs []byte, g uint8) uint64 {
	if g == 31 {
		return binary.LittleEndian.Uint64(regs[RegSP:])
	}
	return binary.LittleEndian.Uint64(regs[8*int(g):])
}

// setReg writes one. 31 is the zero register.
func (e *Engine) setReg(regs []byte, g uint8, v uint64) {
	if g != 31 {
		binary.LittleEndian.PutUint64(regs[8*int(g):], v)
	}
}

// Translated code keeps the guest's flags as the x86 flags of a subtraction
// that sets them: carry is the inverse of the guest's C, so that every
// condition of the guest is one condition of the host. Between blocks they
// are in slotFlags as LAHF and SETO put them in AX: sign, zero and carry in
// bits 15, 14 and 8, overflow in bit 0.
func (e *Engine) syncIn(regs []byte) {
	nzcv := binary.LittleEndian.Uint32(regs[RegNZCV:])
	ax := uint64(0x0200)
	ax |= uint64(nzcv>>31&1) << 15
	ax |= uint64(nzcv>>30&1) << 14
	ax |= uint64(^nzcv>>29&1) << 8
	ax |= uint64(nzcv >> 28 & 1)
	e.st.pre[slotFlags] = ax
	e.st.pre[slotMX] = mxDefault
}

func (e *Engine) syncOut(regs []byte) {
	ax := uint32(e.st.pre[slotFlags])
	nzcv := ax>>15&1<<31 | ax>>14&1<<30 | ^ax>>8&1<<29 | ax&1<<28
	binary.LittleEndian.PutUint32(regs[RegNZCV:], nzcv)
	// The exceptions that translated floating point raised: invalid,
	// divide by zero, overflow, underflow and inexact are FPSR's bits 0
	// to 4. A denormal operand is none of the guest's.
	if mx := uint32(e.st.pre[slotMX]) & 0x3d; mx != 0 {
		fpsr := binary.LittleEndian.Uint32(regs[RegFPSR:])
		binary.LittleEndian.PutUint32(regs[RegFPSR:], fpsr|mx&1|mx>>1&0x1e)
		e.st.pre[slotMX] = mxDefault
	}
}

// patch makes the jump at site go to target. In code that several engines
// run, the jump's displacement is aligned (translator.chain), and the other
// CPUs see it change at once.
func (e *Code) patch(site, target uintptr) {
	i := int(site - e.codeBase)
	host.BeginWrite()
	rel := uint32(int64(target) - int64(site) - 5)
	if p := unsafe.Pointer(&e.code[i+1]); uintptr(p)%4 == 0 {
		atomic.StoreUint32((*uint32)(p), rel)
	} else {
		binary.LittleEndian.PutUint32(e.code[i+1:], rel)
	}
	host.EndWrite(unsafe.Pointer(&e.code[i]), 5)
}
