//go:build linux || darwin

package vmm

import (
	"unsafe"

	"github.com/adrianliechti/roomette/accel"
	"github.com/adrianliechti/roomette/internal/a64"
	"github.com/adrianliechti/roomette/internal/hostcpu"
)

// Shadow page table entries.
const (
	validTable  = 3
	validPage   = 3
	attrDevice  = 1 << 2 // index in MAIR_EL1
	userAccess  = 1 << 6
	readOnlyBit = 1 << 7
	innerShared = 3 << 8
	accessFlag  = 1 << 10
	notGlobal   = 1 << 11
	kernelNX    = 1 << 53
	userNX      = 1 << 54

	addressMask = (1<<48 - 1) &^ pageMask
	userLimit   = 1 << 48
	// The rest of a longer list drops the whole address space.
	maxStalePages = 64

	// TTBR1_EL1 has the monitor's addresses. No root of user code does.
	monitorEntry = 0
)

func tableEntry(address uint64) uint64 { return address | validTable }

func pageEntry(address uint64, write, exec bool) uint64 {
	entry := address | validPage | userAccess | innerShared | accessFlag | notGlobal | kernelNX
	if !write {
		entry |= readOnlyBit
	}
	if !exec {
		entry |= userNX
	}
	return entry
}

// A store to the doorbell, an address of the VM without memory, leaves it.
const (
	doorbellPage = mappedPages - 1
	doorbell     = 0x1000
)

func monitorPageEntry(address uint64, page int) uint64 {
	const common = validPage | accessFlag | userNX
	switch page {
	case codePage:
		return address | common | innerShared | readOnlyBit
	case doorbellPage:
		return doorbell | common | kernelNX | attrDevice
	}
	return address | common | innerShared | kernelNX
}

func supportedFeatures(features uint64) uint64 {
	// The monitor saves FP and AdvSIMD, not the registers of SVE. It has no
	// keys for signed pointers, which the interpreter has to agree on.
	return hostcpu.Features(features &^ (a64.IsaSVE | a64.IsaPAuth))
}

type archState struct{}

type monitorState struct {
	frame       guestFrame
	root        uint64 // for TTBR0_EL1, or 0 to keep
	stalePages  uint64
	staleSpaces uint64
	clock       uint64 // nanoseconds at the entry
	scale       uint64 // from ticks of the counter
	start       uint64 // ticks at the entry
	vectors     uint64 // load the FP registers
	code        uint64 // drop what instruction fetches cached
	reason      uint64
	syndrome    uint64
	fault       uint64
	_           [5]uint64
	pages       [maxStalePages]uint64
	spaces      [maxSpaces]uint64
}

// guestFrame is the start of struct kw_regs, up to the registers of SVE.
type guestFrame struct {
	x                        [31]uint64
	sp, pc                   uint64
	nzcv, fpcr, fpsr, pstate uint32
	tls                      uint64
	v                        [32][2]uint64
}

const frameSize = 800

func (f *guestFrame) bytes() []byte {
	return unsafe.Slice((*byte)(unsafe.Pointer(f)), unsafe.Sizeof(*f))
}

// The monitor's assembly has these offsets.
var (
	_ [frameSize]byte = [unsafe.Sizeof(guestFrame{})]byte{}
	_ [288]byte       = [unsafe.Offsetof(guestFrame{}.v)]byte{}
	_ [800]byte       = [unsafe.Offsetof(monitorState{}.root)]byte{}
	_ [928]byte       = [unsafe.Offsetof(monitorState{}.pages)]byte{}
	_ [1440]byte      = [unsafe.Offsetof(monitorState{}.spaces)]byte{}
)

// Why the monitor left user code.
const (
	reasonSync      = 0
	reasonInterrupt = 1
	reasonBroken    = 2 // the monitor itself faulted
)

// A systemSetting is a register of EL1 that the monitor and user code run
// with, by its encoding in MRS.
type systemSetting struct{ register, value uint64 }

func systemRegister(op0, op1, crn, crm, op2 uint64) uint64 {
	return op0<<14 | op1<<11 | crn<<7 | crm<<3 | op2
}

func (c *vcpu) systemSettings() []systemSetting {
	const (
		// Translation, the caches, and what Linux lets user code do: DC ZVA,
		// WFE, and maintenance of the caches by address. Reads of the cache
		// type trap, for the translators' (accel.Switcher).
		// Unaligned accesses and stack pointers are fine.
		sctlr = 0x30d00800 | 1<<0 | 1<<2 | 1<<12 | 1<<14 | 1<<18 | 1<<26
		// 48-bit addresses in 4 KiB pages, walked as normal memory. The top
		// byte of a user address is the program's.
		walk = 16 | 1<<8 | 1<<10 | 3<<12
		tcr  = walk | walk<<16 | 2<<30 | 5<<32 | 1<<37
	)
	return []systemSetting{
		{systemRegister(3, 0, 10, 2, 0), 0x00ff},                         // MAIR_EL1: normal memory, device
		{systemRegister(3, 0, 2, 0, 2), tcr},                             // TCR_EL1
		{systemRegister(3, 0, 2, 0, 0), c.rootOf(0)},                     // TTBR0_EL1
		{systemRegister(3, 0, 2, 0, 1), monitorBase + rootPage*pageSize}, // TTBR1_EL1
		{systemRegister(3, 0, 12, 0, 0), monitorVA + codePage*pageSize},  // VBAR_EL1
		{systemRegister(3, 0, 1, 0, 2), 3 << 20},                         // CPACR_EL1: FP, no SVE
		{systemRegister(3, 0, 14, 1, 0), 0},                              // CNTKCTL_EL1: no counter
		{systemRegister(3, 0, 1, 0, 0), sctlr},                           // SCTLR_EL1
	}
}

// What the CPU has besides when it first enters the monitor.
const (
	enterOffset  = 0x800 // of the monitor's code
	monitorEnter = monitorVA + codePage*pageSize + enterOffset
	monitorStack = monitorVA + statePage*pageSize // SP_EL1
	monitorFlags = 0x3c5                          // PSTATE: EL1 on SP_EL1, all masked
)

// Each space has its number, plus one, as its ASID.
func (c *vcpu) rootOf(slot int) uint64 {
	return c.tables.rootAddress(slot) | uint64(slot+1)<<48
}

// load gives the monitor the registers of a frame.
func (c *vcpu) load(frame []byte) bool {
	s := c.state
	copy(s.frame.bytes(), frame)
	s.vectors = 1
	return true
}

func (c *vcpu) save(frame []byte) { copy(frame, c.state.frame.bytes()) }

// prepare selects the address space for the next entry.
func (c *vcpu) prepare(slot int) {
	s, stale := c.state, &c.tables.stale
	s.root, s.stalePages, s.staleSpaces, s.code = 0, 0, 0, 0
	if slot != c.slot {
		s.root = c.rootOf(slot)
		c.slot = slot
	}
	for _, p := range stale.pages {
		s.pages[s.stalePages] = uint64(p.space+1)<<48 | p.address>>12&(1<<44-1)
		s.stalePages++
	}
	stale.pages = stale.pages[:0]
	for i, all := range stale.spaces {
		if all {
			s.spaces[s.staleSpaces] = uint64(i+1) << 48
			s.staleSpaces++
		}
	}
	stale.spaces = [maxSpaces]bool{}
	if c.newCode {
		c.newCode, s.code = false, 1
	}
	s.clock = c.clock()
}

func (c *vcpu) resume() { c.state.vectors = 0 }

// decode says why the monitor left user code.
func (c *vcpu) decode() accel.Exit {
	s := c.state
	if s.reason == reasonInterrupt {
		return accel.Exit{Reason: accel.TimeSliceExpired}
	}
	const (
		classSVC         = 0x15
		classInstruction = 0x20
		classData        = 0x24
		store            = 1 << 6
		maintenance      = 1 << 8
	)
	access := accel.Read
	switch class := s.syndrome >> 26 & 63; class {
	case classSVC:
		return accel.Exit{Reason: accel.Syscall}
	case classInstruction:
		access = accel.Execute
	case classData:
		if s.syndrome&(store|maintenance) == store {
			access = accel.Write
		}
	default:
		return accel.Exit{Reason: accel.InterpretOne}
	}
	// Translation, access flag and permission faults. Others, such as those
	// of alignment, are the interpreter's.
	if status := s.syndrome & 63; status < 4 || status > 15 {
		return accel.Exit{Reason: accel.InterpretOne}
	}
	return accel.Exit{Reason: accel.PageFault, Address: untag(s.fault), Access: access}
}

// untag drops the byte of a user address that TCR_EL1.TBI0 ignores.
func untag(address uint64) uint64 { return address & uint64(int64(address<<8)>>8) }

// CanSwitch implements accel.Switcher.
func (v *vm) CanSwitch() bool { return zeroBlock() == 4 } // 4<<4 bytes, and allowed

func zeroBlock() uint64
func cleanData(at unsafe.Pointer, size, line uintptr)
func counterFrequency() uint64
