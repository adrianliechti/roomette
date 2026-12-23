package a64

import (
	"encoding/binary"
	"time"
	"unsafe"

	"github.com/adrianliechti/roomette/internal/mmu"
)

var le = binary.LittleEndian

// registers is struct kw_regs: the A64 state of a task, which Linux keeps in
// guest memory. With vectors of 128 bits the Z registers of SVE are the V
// registers; its predicates P0 to P15 and FFR have a bit for each byte of
// a vector.
type registers struct {
	x                         [31]uint64
	sp, pc                    uint64
	flags, fpcr, fpsr, pstate uint32
	tpidr                     uint64
	v                         [32]vec
	p                         [16]uint16
	ffr                       uint16
}

// What an instruction ends with: retired, or an event of kw_run that the
// interpreter reports (engine.go has the others).
const (
	retired      = -1
	evIllegal    = 3
	evBreakpoint = 4
	evMisaligned = 5
	evInterrupt  = 6
)

// Accesses to a page, as struct kw_event has them.
const (
	accRead  = 0
	accWrite = 1
	AccExec  = 2
)

// An Interpreter runs AArch64 user code one instruction at a time. It
// shares the page tables, the exclusive monitor and the knowledge of which
// pages hold translated code with an Engine, if it has one.
type Interpreter struct {
	mem  *mmu.Space
	fast *Engine
	isa  uint64
	// monitor is the exclusive monitor without an Engine: ExclKey of the
	// last load exclusive, or noPage.
	monitor uint64
	seen    [2]uint64 // and what that load read
	// shared says that the guest has other CPUs, which run on its memory
	// at the same time (Share).
	shared  bool
	foreign func(page []byte) bool
	// settled, if set, hears after each instruction that stored
	// (Settled), which wrote says the one that runs did.
	settled func()
	wrote   bool
	// stop, if set, is asked at each branch taken whether Run should stop
	// at its target.
	stop func(pc uint64) bool

	// The instruction that is running.
	r     *registers
	word  uint32
	pc    uint64
	next  uint64 // where the next one is, if this one retires
	count uint64 // instructions retired
	// clock is what CNTVCT_EL0 reads (SetClock).
	clock func() uint64
	event int
	addr  uint64 // the address of a fault
	acc   uint32 // and its access
}

// shareAll makes every interpreter and its engine one of several CPUs
// (Share): the tests set it, to run all of them that way too.
var shareAll bool

func NewInterpreter(ram []byte, fast *Engine) *Interpreter {
	s := &Interpreter{mem: mmu.NewSpace(ram), fast: fast, isa: SupportedISA, monitor: noPage}
	s.SetClock(monotonic)
	if shareAll {
		s.Share()
	}
	s.mem.OnStore(s.stored)
	return s
}

// ISA is the mask of the guest's features, as SetISA left it.
func (s *Interpreter) ISA() uint64 { return s.isa }

// SetClock makes CNTVCT_EL0 read clock: the host's clock that the kernel's
// clocksource reads, in nanoseconds (CNTFRQ_EL0 is 1 GHz). The vDSO adds
// what passed on it to the time that the kernel last took from it.
func (s *Interpreter) SetClock(clock func() uint64) {
	s.clock = clock
	if s.fast != nil {
		s.fast.clock = clock
	}
}

// started is where the counter of an interpreter without a clock of its
// host's (SetClock) counts from.
var started = time.Now()

func monotonic() uint64 { return uint64(time.Since(started)) }

// Interpret is Run for a translator that leaves to the interpreter what it
// does not take: it stops before the instruction at a pc that stop accepts,
// and the monitor of the exclusives is the translator's, which the
// interpreter takes and gives back.
func (s *Interpreter) Interpret(cpu, regs, limit uint64, stop func(pc uint64) bool, monitor *uint64) int {
	s.monitor, s.stop = *monitor, stop
	ev := s.Run(cpu, regs, limit)
	*monitor, s.stop = s.monitor, nil
	return ev
}

// Defined reports whether the interpreter takes the word as an instruction
// of a guest with every feature: what a translator may take, and no more.
// The word runs without memory, where an access panics, which means that
// the interpreter got that far.
func Defined(word uint32) (ok bool) {
	defer func() {
		if recover() != nil {
			ok = true
		}
	}()
	var regs registers
	s := &Interpreter{isa: SupportedISA, monitor: noPage, r: &regs}
	return s.execute(word)
}

// Space is the guest's user memory that the interpreter reads and writes:
// the x86-64 interpreter's too, whose stores the translators of AArch64
// code then hear of as well.
func (s *Interpreter) Space() *mmu.Space { return s.mem }

// SetMirror makes ram a copy of memory elsewhere that m keeps current
// (mmu.Mirror): in a browser, where the guest's memory is not Go's.
func (s *Interpreter) SetMirror(m *mmu.Mirror) { s.mem.Mirror = m }

// stored hears of a page that is about to be written: the translators look
// at it again before they run code from it.
func (s *Interpreter) stored(ppn uint64, page []byte) {
	if s.fast != nil {
		s.fast.stored(ppn)
	}
	if s.foreign != nil {
		s.foreign(page)
	}
	s.wrote = true
}

// Settled names the function that hears after each instruction which
// stored into the pages that SetForeign's function heard of before: it is
// for a guest with several CPUs, whose other CPUs' translators have to hear
// too. While it runs, the translator's Stored and Shut may be called.
func (s *Interpreter) Settled(f func()) { s.settled = f }

// SetForeign names the function that hears of stores into pages which
// another translator, of another instruction set, may have code from. Such a
// page takes no store of translated AArch64 code that the function does not
// hear of.
func (s *Interpreter) SetForeign(f func(page []byte) bool) {
	s.foreign = f
	if s.fast != nil {
		s.fast.foreign = f
	}
}

// ClearReservation clears the exclusive monitor, as every entry into the
// kernel and return from it does.
func (s *Interpreter) ClearReservation() { *s.exclusive() = noPage }

// exclusive is where the monitor is: the Engine's, which translated code
// uses too, or the interpreter's own.
func (s *Interpreter) exclusive() *uint64 {
	if s.fast != nil {
		return &s.fast.st.pre[slotExcl]
	}
	return &s.monitor
}

// was is what the last load exclusive read, where the monitor is.
func (s *Interpreter) was() *[2]uint64 {
	if s.fast != nil {
		return (*[2]uint64)(unsafe.Pointer(&s.fast.st.pre[slotExclWas]))
	}
	return &s.seen
}

// Share says that other CPUs of the guest run on its memory at the same
// time as this one, whose translator is to know as well: see Engine.Share.
func (s *Interpreter) Share() {
	s.shared = true
	if s.fast != nil {
		s.fast.Share()
	}
}

// Flush forgets the mappings in [start, end), or all of them if end is 0.
func (s *Interpreter) Flush(start, end uint64) {
	s.mem.Flush()
	if s.fast != nil {
		s.fast.Flush(start, end)
	}
}

// FlushSpace is Flush of the address space whose page tables are at pgd,
// which need not be the one that runs: the translator may keep what it
// knows of several.
func (s *Interpreter) FlushSpace(pgd, start, end uint64) {
	s.mem.Flush()
	if s.fast != nil {
		s.fast.FlushSpace(pgd, start, end)
	}
}

// SetISA enables the implemented features of mask and disables the others,
// and returns those it enabled.
func (s *Interpreter) SetISA(mask uint64) uint64 {
	s.isa = isaConsistent(mask & SupportedISA)
	if s.fast != nil {
		s.fast.setISA(s.isa)
	}
	return s.isa
}

func (s *Interpreter) has(feature uint64) bool { return s.isa&feature == feature }

// Offsets in struct kw_cpu.
const (
	cpuIRQ     = 16
	cpuEvKind  = 40
	cpuEvAcc   = 44
	cpuEvAddr  = 48
	cpuEvInsn  = 56
	regsFrame  = RegFFR + 2
	cpuEvBytes = 24
)

// Run executes the task whose struct kw_regs is at frame, on the CPU whose
// struct kw_cpu is at cpu, until an event, or until it has retired limit
// instructions (or the budget, if that is less). It keeps the budget and the
// count, fills in the event and returns its kind.
func (s *Interpreter) Run(cpu, frame, limit uint64) int {
	ram := s.mem.RAM
	if m := s.mem.Mirror; m != nil {
		m.Touch(uint64(cpu), 64, true)
		m.Touch(uint64(frame), regsFrame, true)
	}
	c := ram[cpu:][:64]
	s.r = (*registers)(unsafe.Pointer(&ram[frame:][:regsFrame][0]))
	s.SetAddressSpace(le.Uint64(c[cpuPhysBase:]), le.Uint64(c[cpuPGD:]))
	budget := le.Uint64(c[CPUBudget:])
	s.count = le.Uint64(c[CPUICount:])
	irq := le.Uint64(c[cpuIRQ:])
	if irq != 0 && s.mem.Mirror != nil {
		s.mem.Mirror.Touch(irq, 4, false)
	}
	left := min(budget, limit)
	var n uint64
	// The kernel's return to the task is an exception return, which
	// branches as BR does.
	s.r.pc = untag(s.r.pc)
	for {
		s.event, s.addr, s.acc = retired, 0, 0
		if irq != 0 && le.Uint32(ram[irq:]) != 0 {
			s.event = evInterrupt
			break
		}
		if n == left {
			s.event = EvBudget
			break
		}
		s.pc = s.r.pc
		if s.pc&3 != 0 {
			s.event, s.addr = evMisaligned, s.pc
			break
		}
		page := s.page(s.pc, AccExec)
		if page == nil {
			break
		}
		s.word = le.Uint32(page[s.pc&0xfff:])
		s.next = s.pc + 4
		if !s.execute(s.word) {
			s.event, s.addr = evIllegal, s.pc
		}
		if s.wrote {
			if s.wrote = false; s.settled != nil {
				s.settled()
			}
		}
		if s.event != retired && s.event != EvSyscall {
			break
		}
		s.r.pc = s.next
		s.count++
		n++
		if s.event == EvSyscall {
			break
		}
		if s.stop != nil && s.next != s.pc+4 && s.stop(s.next) {
			s.event = EvBudget // as at the limit
			break
		}
	}
	le.PutUint64(c[CPUBudget:], budget-n)
	le.PutUint64(c[CPUICount:], s.count)
	ev := c[cpuEvKind:][:cpuEvBytes]
	clear(ev)
	le.PutUint32(ev, uint32(s.event))
	le.PutUint32(c[cpuEvAcc:], s.acc)
	le.PutUint64(c[cpuEvAddr:], s.addr)
	if s.event == evIllegal || s.event == evBreakpoint {
		le.PutUint64(c[cpuEvInsn:], uint64(s.word))
	}
	return s.event
}

// SetAddressSpace selects the page tables at pgd, in the physical memory
// that starts at base.
func (s *Interpreter) SetAddressSpace(base, pgd uint64) { s.mem.SetAddressSpace(base, pgd) }

// UserPage returns the page of va for a read, a write or a fetch, or nil if
// the page tables do not allow it. A write makes the translators look at
// the page again before they run code from it.
func (s *Interpreter) UserPage(va uint64, access uint32) []byte {
	return s.mem.UserPage(untag(va), access)
}

// page is UserPage that records a fault, at the address without its tag,
// as Linux's fault handler takes it.
func (s *Interpreter) page(va uint64, access uint32) []byte {
	va = untag(va)
	p := s.mem.UserPage(va, access)
	if p == nil {
		s.fault(va, access)
	}
	return p
}

func (s *Interpreter) fault(va uint64, access uint32) {
	s.event, s.addr, s.acc = evFault, va, access
}

// misalign reports that the access at va is not aligned as it has to be.
func (s *Interpreter) misalign(va uint64) {
	s.event, s.addr = evMisaligned, va
}

// span returns the bytes [va, va+n) as one or two pieces of guest memory,
// after it made sure that both pages allow the access; n is at most 4096.
// It returns false, with the fault recorded, if either page does not.
func (s *Interpreter) span(va uint64, n int, access uint32) (first, second []byte, ok bool) {
	p := s.page(va, access)
	if p == nil {
		return nil, nil, false
	}
	first = p[va&0xfff:]
	if len(first) >= n {
		return first[:n], nil, true
	}
	q := s.page(va+uint64(len(first)), access)
	if q == nil {
		return nil, nil, false
	}
	return first, q[:n-len(first)], true
}

// read copies the bytes at va into buf.
func (s *Interpreter) read(va uint64, buf []byte) bool {
	a, b, ok := s.span(va, len(buf), accRead)
	if ok {
		mmu.Copy(buf[mmu.Copy(buf, a):], b)
	}
	return ok
}

// write copies buf to va. Nothing is written unless all of it can be.
func (s *Interpreter) write(va uint64, buf []byte) bool {
	a, b, ok := s.span(va, len(buf), accWrite)
	if ok {
		mmu.Copy(b, buf[mmu.Copy(a, buf):])
	}
	return ok
}

// load reads an element of size bytes (1 to 8) at va.
func (s *Interpreter) load(va uint64, size int) (uint64, bool) {
	var buf [8]byte
	if !s.read(va, buf[:size]) {
		return 0, false
	}
	return le.Uint64(buf[:]), true
}

// store writes the low size bytes of v at va.
func (s *Interpreter) store(va uint64, size int, v uint64) bool {
	var buf [8]byte
	le.PutUint64(buf[:], v)
	return s.write(va, buf[:size])
}

// misaligned says whether a single-copy atomic access of n bytes at va
// takes an alignment fault: one that is not aligned to its size, and with
// FEAT_LSE2 only one that leaves the 16 aligned bytes it starts in (Linux
// leaves SCTLR_EL1.nAA clear).
func (s *Interpreter) misaligned(va uint64, n int) bool {
	if va&uint64(n-1) == 0 {
		return false
	}
	return !s.has(isaLSE2) || va&15+uint64(n) > 16
}

// General registers. Register 31 is XZR to x and setX, and SP to xsp and
// setXSP.

func (s *Interpreter) x(n uint32) uint64 {
	if n == 31 {
		return 0
	}
	return s.r.x[n]
}

func (s *Interpreter) w(n uint32) uint64 { return uint64(uint32(s.x(n))) }

func (s *Interpreter) setX(n uint32, v uint64) {
	if n != 31 {
		s.r.x[n] = v
	}
}

func (s *Interpreter) setW(n uint32, v uint64) { s.setX(n, uint64(uint32(v))) }

func (s *Interpreter) xsp(n uint32) uint64 {
	if n == 31 {
		return s.r.sp
	}
	return s.r.x[n]
}

func (s *Interpreter) setXSP(n uint32, v uint64) {
	if n == 31 {
		s.r.sp = v
	} else {
		s.r.x[n] = v
	}
}

// reg reads register n with sf choosing X (1) or W (0).
func (s *Interpreter) reg(n, sf uint32) uint64 {
	if sf == 0 {
		return s.w(n)
	}
	return s.x(n)
}

// setReg writes register n as X (sf 1) or as W, which clears the top half.
func (s *Interpreter) setReg(n, sf uint32, v uint64) {
	if sf == 0 {
		v = uint64(uint32(v))
	}
	s.setX(n, v)
}

// NZCV, as kw_regs keeps them in bits 31 to 28.
const (
	flagN = 1 << 31
	flagZ = 1 << 30
	flagC = 1 << 29
	flagV = 1 << 28
)

// holds evaluates condition code cond against NZCV.
func (s *Interpreter) holds(cond uint32) bool {
	f := s.r.flags
	n, z, c, v := f&flagN != 0, f&flagZ != 0, f&flagC != 0, f&flagV != 0
	var r bool
	switch cond >> 1 {
	case 0:
		r = z
	case 1:
		r = c
	case 2:
		r = n
	case 3:
		r = v
	case 4:
		r = c && !z
	case 5:
		r = n == v
	case 6:
		r = n == v && !z
	default:
		return true // AL and NV
	}
	return r != (cond&1 != 0)
}

// bit is b as 0 or 1.
func bit(b bool) uint64 {
	if b {
		return 1
	}
	return 0
}
