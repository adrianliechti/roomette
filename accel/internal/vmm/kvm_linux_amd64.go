package vmm

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"unsafe"

	"github.com/adrianliechti/roomette/accel"
	"github.com/adrianliechti/roomette/internal/hostcpu"
	"github.com/adrianliechti/roomette/internal/x64"
	"golang.org/x/sys/cpu"
)

// From Linux's arch/x86/include/uapi/asm/kvm.h.
const (
	kvmSetTSSAddr = 0xae47
	kvmSetRegs    = 0x4090ae82
	kvmGetSRegs   = 0x8138ae83
	kvmSetSRegs   = 0x4138ae84
	kvmInterrupt  = 0x4004ae86
	kvmSetMSRs    = 0x4008ae89
	kvmSetCPUID2  = 0x4008ae90
	kvmGetTSCKHz  = 0xaea3
	kvmSetXCRs    = 0x4188aea7

	exitHalt = 5
)

// Shadow page table entries.
const (
	present  = 1 << 0
	writable = 1 << 1
	user     = 1 << 2
	accessed = 1 << 5
	dirty    = 1 << 6
	global   = 1 << 8
	noExec   = 1 << 63

	addressMask = (1<<52 - 1) &^ pageMask
	userLimit   = 1<<47 - pageSize
	// A write of CR3 drops as much as so many INVLPG cost.
	maxStalePages = 64

	// Every root maps the monitor itself, in the kernel's half.
	monitorEntry = monitorBase + upperPage*pageSize | present | writable | accessed
)

func tableEntry(address uint64) uint64 { return address | present | writable | user | accessed }

func pageEntry(address uint64, write, exec bool) uint64 {
	entry := address | present | user | accessed | dirty
	if write {
		entry |= writable
	}
	if !exec {
		entry |= noExec
	}
	return entry
}

func monitorPageEntry(address uint64, page int) uint64 {
	entry := address | present | accessed | dirty | global
	switch page {
	case codePage:
		return entry
	case systemPage:
		return entry | noExec
	}
	return entry | noExec | writable
}

// CanSwitch implements accel.Switcher. CPUID is that of the translator, but
// changes have not been tested on a processor yet: QEMU's lacks XSAVEC,
// without which the translator leaves everything to the interpreter.
func (v *vm) CanSwitch() bool { return false }

func cleanCode([]byte) {} // instruction fetches see every store

func supportedFeatures(features uint64) uint64 {
	// The monitor saves x87, SSE and AVX.
	return hostcpu.Features(features &^ x64.V4ISA)
}

func checkHost() error {
	if !cpu.X86.HasAVX || !cpu.X86.HasOSXSAVE {
		return errors.New("the CPU has no AVX")
	}
	// Without nested paging KVM would not see this package change the page
	// tables: it protects them against the VM's stores, not against ours.
	for _, name := range []string{"kvm_intel/parameters/ept", "kvm_amd/parameters/npt"} {
		if b, err := os.ReadFile("/sys/module/" + name); err == nil && strings.TrimSpace(string(b)) != "Y" && strings.TrimSpace(string(b)) != "1" {
			return errors.New("KVM runs without nested paging")
		}
	}
	return nil
}

func (v *vm) machineType(uint64) (uintptr, error) { return 0, nil }

// The descriptor tables have the selectors of Linux, whose value programs
// can read. There is no segment for 32-bit code, which the interpreter runs.
const (
	kernelCode = 0x10
	kernelData = 0x18
	userBase   = 0x23 // SYSRET adds 8 for the data and 16 for the code
	userData   = 0x2b
	userCode   = 0x33
	taskState  = 0x40

	gdtOffset = 0
	tssOffset = 0x80
	idtOffset = 0x100

	interruptVector = 32
	vectors         = interruptVector + 1
	vectorSize      = 16
	syscallOffset   = 0x300 // of the monitor's code
	enterOffset     = 0x400

	stackTop = monitorVA + (stackPage+1)*pageSize
)

func (v *vm) setup() error {
	// Intel's CPUs need three pages for a mode that the VM never uses.
	if _, err := ioctl(v.fd, kvmSetTSSAddr, 0xfffbd000); err != nil {
		return fmt.Errorf("set the TSS address: %w", err)
	}
	system := v.page(systemPage)
	gdt := (*[16]uint64)(unsafe.Pointer(&system[gdtOffset]))
	const flat = 0x00cf_0000_0000_ffff
	gdt[kernelCode/8] = 0x00af_9b00_0000_ffff
	gdt[kernelData/8] = flat | 0x93<<40
	gdt[userData/8] = flat | 0xf3<<40
	gdt[userCode/8] = 0x00af_fb00_0000_ffff
	tss := uint64(monitorVA + systemPage*pageSize + tssOffset)
	gdt[taskState/8] = 0x67 | tss&0xffffff<<16 | 0x8b<<40 | tss>>24&0xff<<56
	gdt[taskState/8+1] = tss >> 32
	*(*uint64)(unsafe.Pointer(&system[tssOffset+4])) = stackTop
	*(*uint16)(unsafe.Pointer(&system[tssOffset+102])) = 0x68 // no I/O bitmap
	idt := (*[vectors][2]uint64)(unsafe.Pointer(&system[idtOffset]))
	for i := range idt {
		// Interrupt gates that only the CPU itself enters: INT3 and its kin
		// become general protection faults, for the interpreter.
		handler := monitorVA + uint64(i)*vectorSize
		idt[i] = [2]uint64{handler&0xffff | kernelCode<<16 | 0x8e00<<32 | handler>>16&0xffff<<48, handler >> 32}
	}
	return nil
}

type archState struct {
	fsBase, gsBase uint64
}

type monitorState struct {
	root       uint64 // to load, or 0 to keep
	staleCount uint64
	clock      uint64 // nanoseconds at the entry
	scale      uint64 // from ticks of the TSC, or 0 if unknown
	start      uint64 // ticks at the entry
	vectors    uint32 // load x87, SSE and AVX
	bases      uint32 // load the segment registers
	fast       uint32 // return with SYSRET
	_          uint32
	vector     uint64
	code       uint64
	fault      uint64
	scratch    [6]uint64
	stale      [maxStalePages]uint64
	fx         fxImage
	frame      guestFrame
}

// fxImage is the area of FXSAVE64.
type fxImage struct {
	cw, sw      uint16
	tags        uint8
	_           uint8
	op          uint16
	ip, dp      uint64
	mxcsr, mask uint32
	st          [8][16]byte
	xmm         [16][16]byte
	_           [96]byte
}

// guestFrame is the start of struct kw_x64_regs. The upper halves of the
// ZMM registers pass through the monitor's page unchanged.
type guestFrame struct {
	gpr                                [16]uint64
	rip, flags, origAX, fsBase, gsBase uint64
	cs, ss, ds, es, fs, gs             uint16
	compat                             uint32
	segments                           [25]uint32
	mxcsr                              uint32
	xcr0                               uint64
	cw, sw, tw, op                     uint16
	ip, dp                             uint64
	st                                 [8][16]byte
	zmm                                [16][64]byte
}

func (f *guestFrame) bytes() []byte {
	return unsafe.Slice((*byte)(unsafe.Pointer(f)), unsafe.Sizeof(*f))
}

const (
	frameSize       = 2624
	interruptShadow = 2560 // offset of kw_x64_regs.interrupt_shadow
)

// The monitor's assembly has these offsets.
var (
	_ [0]struct{} = [unsafe.Offsetof(monitorState{}.stale) - 128]struct{}{}
	_ [0]struct{} = [unsafe.Offsetof(monitorState{}.fx) - 640]struct{}{}
	_ [0]struct{} = [unsafe.Offsetof(monitorState{}.frame) - 1152]struct{}{}
	_ [0]struct{} = [unsafe.Offsetof(guestFrame{}.zmm) - 448]struct{}{}
	_ [0]struct{} = [unsafe.Sizeof(guestFrame{}) - 1472]struct{}{}
	_ [0]struct{} = [unsafe.Sizeof(fxImage{}) - 512]struct{}{}
)

type segment struct {
	base                                          uint64
	limit                                         uint32
	selector                                      uint16
	kind, present, dpl, db, s, l, g, avl, missing uint8
	_                                             uint8
}

type descriptorTable struct {
	base  uint64
	limit uint16
	_     [3]uint16
}

type specialRegisters struct {
	cs, ds, es, fs, gs, ss, tr, ldt         segment
	gdt, idt                                descriptorTable
	cr0, cr2, cr3, cr4, cr8, efer, apicBase uint64
	interrupts                              [4]uint64
}

func (c *vcpu) setup() error {
	if err := c.setCPUID(); err != nil {
		return err
	}
	var s specialRegisters
	if _, err := ioctl(c.fd, kvmGetSRegs, uintptr(unsafe.Pointer(&s))); err != nil {
		return fmt.Errorf("read system registers: %w", err)
	}
	data := segment{limit: ^uint32(0), selector: kernelData, kind: 3, present: 1, db: 1, s: 1, g: 1}
	s.cs = segment{limit: ^uint32(0), selector: kernelCode, kind: 11, present: 1, s: 1, l: 1, g: 1}
	s.ds, s.es, s.fs, s.gs, s.ss = data, data, data, data, data
	const system = monitorVA + systemPage*pageSize
	s.tr = segment{base: system + tssOffset, limit: 0x67, selector: taskState, kind: 11, present: 1}
	s.ldt = segment{missing: 1}
	s.gdt = descriptorTable{base: system + gdtOffset, limit: tssOffset - 1}
	s.idt = descriptorTable{base: system + idtOffset, limit: vectors*16 - 1}
	s.cr0 = 1<<31 | 1<<16 | 1<<5 | 1<<4 | 1<<1 | 1 // PG WP NE ET MP PE
	s.cr3 = c.tables.rootAddress(0)
	s.cr4 = 1<<18 | 1<<10 | 1<<9 | 1<<7 | 1<<5 | 1<<2 // OSXSAVE OSXMMEXCPT OSFXSR PGE PAE TSD
	s.efer = 1<<11 | 1<<10 | 1<<8 | 1                 // NXE LMA LME SCE
	s.apicBase &^= 1 << 11                            // no APIC, which CPUID would show
	if _, err := ioctl(c.fd, kvmSetSRegs, uintptr(unsafe.Pointer(&s))); err != nil {
		return fmt.Errorf("set system registers: %w", err)
	}
	xcrs := struct {
		count, flags uint32
		registers    [16]struct {
			number, _ uint32
			value     uint64
		}
		_ [16]uint64
	}{count: 1}
	xcrs.registers[0].value = 7 // x87, SSE and AVX
	if _, err := ioctl(c.fd, kvmSetXCRs, uintptr(unsafe.Pointer(&xcrs))); err != nil {
		return fmt.Errorf("enable AVX: %w", err)
	}
	type msr struct {
		index, _ uint32
		value    uint64
	}
	msrs := struct {
		count, _ uint32
		list     [3]msr
	}{count: 3, list: [3]msr{
		{index: 0xc0000081, value: userBase<<48 | kernelCode<<32}, // STAR
		{index: 0xc0000082, value: monitorVA + syscallOffset},     // LSTAR
		{index: 0xc0000084, value: 0x44700},                       // SFMASK: AC NT DF IF TF
	}}
	if n, err := ioctl(c.fd, kvmSetMSRs, uintptr(unsafe.Pointer(&msrs))); err != nil || n != 3 {
		return fmt.Errorf("set the system call entry (%d): %w", n, err)
	}
	registers := struct {
		general    [16]uint64
		rip, flags uint64
	}{rip: monitorVA + enterOffset, flags: 2}
	registers.general[6] = stackTop
	if _, err := ioctl(c.fd, kvmSetRegs, uintptr(unsafe.Pointer(&registers))); err != nil {
		return fmt.Errorf("set registers: %w", err)
	}
	if kHz, err := ioctl(c.fd, kvmGetTSCKHz, 0); err == nil && kHz != 0 {
		c.state.scale = scaleOf(uint64(kHz) * 1000)
	} // else the interpreter reads the clock
	return nil
}

type cpuidEntry struct{ leaf, sub, flags, a, b, c, d, _, _, _ uint32 }

// setCPUID gives the vCPU the features of Roomette's own.
func (c *vcpu) setCPUID() error {
	const indexed = 1 // the entry is for one value of ECX
	var list struct {
		count, _ uint32
		entries  [32]cpuidEntry
	}
	add := func(leaf, sub, flags uint32) *cpuidEntry {
		e := &list.entries[list.count]
		list.count++
		*e = cpuidEntry{leaf: leaf, sub: sub, flags: flags}
		e.a, e.b, e.c, e.d = x64.CPUID(c.features, leaf, sub)
		return e
	}
	top := add(0, 0, 0).a
	for leaf := uint32(1); leaf <= top; leaf++ {
		switch leaf {
		case 7:
			add(leaf, 0, indexed)
		case 0xd:
			for sub := range uint32(3) {
				add(leaf, sub, indexed)
			}
		default:
			add(leaf, 0, 0)
		}
	}
	extended := add(0x80000000, 0, 0)
	add(0x80000001, 0, 0)
	if c.ramAddr+uint64(len(c.ram)) > 1<<36 {
		// Physical addresses have 36 bits unless a leaf says otherwise.
		extended.a = 0x80000008
		add(0x80000008, 0, 0).a = 48<<8 | hostAddressBits()
	}
	if _, err := ioctl(c.fd, kvmSetCPUID2, uintptr(unsafe.Pointer(&list))); err != nil {
		return fmt.Errorf("set the CPU's features: %w", err)
	}
	return nil
}

func hostAddressBits() uint32

// The flags that user code has a say in.
const (
	guestFlags = 0xcd5
	trapFlag   = 0x100
	fixedFlags = 0x202 // interrupts are on
)

// load gives the monitor the registers of a frame that the CPU can run.
func (c *vcpu) load(frame []byte) bool {
	f := (*guestFrame)(unsafe.Pointer(&frame[0]))
	if f.rip >= userLimit || f.gpr[4] >= userLimit || f.fsBase >= userLimit || f.gsBase >= userLimit ||
		f.compat != 0 || f.flags&trapFlag != 0 || f.mxcsr&^0xffff != 0 ||
		*(*uint64)(unsafe.Pointer(&frame[interruptShadow])) != 0 {
		return false
	}
	s := c.state
	copy(s.frame.bytes(), frame)
	flags := f.flags&guestFlags | fixedFlags
	s.frame.flags = flags
	s.vectors, s.fast = 1, 0
	if f.gpr[1] == f.rip && f.gpr[11] == flags {
		s.fast = 1
	}

	x, top := &s.fx, int(f.sw>>11&7)
	x.cw, x.sw, x.op, x.ip, x.dp, x.mxcsr = f.cw, f.sw, f.op&0x7ff, f.ip, f.dp, f.mxcsr
	x.tags = 0
	if f.tw == 0xffff && top == 0 {
		x.st = f.st // no x87 code ran, the usual case
		return true
	}
	for i := range 8 {
		if f.tw>>(2*i)&3 != 3 {
			x.tags |= 1 << i
		}
		x.st[i] = f.st[(i+top)&7]
	}
	return true
}

// save is the reverse of load.
func (c *vcpu) save(frame []byte) {
	f, s := (*guestFrame)(unsafe.Pointer(&frame[0])), c.state
	copy(frame, s.frame.bytes())
	f.flags &= guestFlags | trapFlag
	f.flags |= fixedFlags
	x, top := &s.fx, int(s.fx.sw>>11&7)
	f.cw, f.sw, f.op, f.ip, f.dp, f.mxcsr = x.cw, x.sw, x.op&0x7ff, x.ip, x.dp, x.mxcsr
	if x.tags == 0 && top == 0 {
		f.st, f.tw = x.st, 0xffff
		return
	}
	f.tw = 0
	for i := range 8 {
		register := (i + top) & 7
		f.st[register] = x.st[i]
		// FXSAVE keeps one bit of the two in the tag word.
		tag := uint16(3)
		if x.tags>>register&1 != 0 {
			significand := *(*uint64)(unsafe.Pointer(&x.st[i]))
			exponent := *(*uint16)(unsafe.Pointer(&x.st[i][8])) & 0x7fff
			switch {
			case exponent == 0 && significand == 0:
				tag = 1
			case exponent == 0 || exponent == 0x7fff || significand>>63 == 0:
				tag = 2
			default:
				tag = 0
			}
		}
		f.tw |= tag << (2 * register)
	}
}

// prepare selects the address space for the next entry.
func (c *vcpu) prepare(slot int) {
	s, stale := c.state, &c.tables.stale
	s.root, s.staleCount, s.bases = 0, 0, 0
	if slot != c.slot || stale.spaces[slot] {
		// This drops the translations of every space.
		s.root = c.tables.rootAddress(slot)
	} else {
		for _, p := range stale.pages {
			if p.space == slot {
				s.stale[s.staleCount] = p.address
				s.staleCount++
			}
		}
	}
	stale.pages = stale.pages[:0]
	stale.spaces = [maxSpaces]bool{}
	// User code can only change the bases with the selectors.
	if f := &s.frame; slot != c.slot || f.fsBase != c.arch.fsBase || f.gsBase != c.arch.gsBase {
		c.arch.fsBase, c.arch.gsBase = f.fsBase, f.gsBase
		s.bases = 1
	}
	c.slot = slot
	s.clock = c.clock()
}

func (c *vcpu) resume() { c.state.vectors, c.state.fast = 0, 0 }

func (c *vcpu) left() bool { return c.run.exitReason == exitHalt }

// decode says why the monitor left user code.
func (c *vcpu) decode() accel.Exit {
	s := c.state
	switch s.vector {
	case 14:
		exit := accel.Exit{Reason: accel.PageFault, Address: s.fault}
		if s.code&(1<<4) != 0 {
			exit.Access = accel.Execute
		} else if s.code&(1<<1) != 0 {
			exit.Access = accel.Write
		}
		return exit
	case interruptVector:
		return accel.Exit{Reason: accel.TimeSliceExpired}
	case 256:
		return accel.Exit{Reason: accel.Syscall}
	}
	return accel.Exit{Reason: accel.InterpretOne}
}

// An interruption brings the VM an interrupt, which the monitor takes.
type interruption struct{ raised bool }

func (i *interruption) raise(c *vcpu) error {
	if i.raised {
		return nil
	}
	if c.run.readyForIRQ == 0 {
		// The monitor runs, which soon enters user code or leaves the VM.
		c.askWindow(true)
		return nil
	}
	c.askWindow(false)
	vector := uint32(interruptVector)
	if _, err := ioctl(c.fd, kvmInterrupt, uintptr(unsafe.Pointer(&vector))); err != nil {
		return fmt.Errorf("interrupt: %w", err)
	}
	i.raised = true
	return nil
}

func (i *interruption) lower(c *vcpu) error {
	c.askWindow(false)
	return nil
}

// askWindow has KVM_RUN return once the CPU can take an interrupt.
func (c *vcpu) askWindow(ask bool) {
	if asked := atomic.LoadUint32(&c.run.request)&requestWindow != 0; ask && !asked {
		atomic.OrUint32(&c.run.request, requestWindow)
	} else if asked && !ask {
		atomic.AndUint32(&c.run.request, ^uint32(requestWindow))
	}
}
