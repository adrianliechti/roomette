// Package x64 runs x86-64 Linux user code against the kernel's page tables:
// an interpreter of every x86-64-v3 instruction (CPU), and on arm64 and
// amd64 hosts an engine that translates blocks to the host's code
// (engine*.go, translate_*.go) and leaves the rest to the interpreter. The
// translator to WebAssembly is the package wasm below this one: what it
// shares with the interpreter is exported for it.
package x64

import (
	"bytes"
	"encoding/binary"
	"runtime"
	"time"
	"unsafe"

	"github.com/adrianliechti/roomette/internal/host"
	"github.com/adrianliechti/roomette/internal/mmu"
	x "golang.org/x/arch/x86/x86asm"
)

var le = binary.LittleEndian

const (
	EvBudget = iota
	syscall
	fault
	illegal
	breakpoint
	misaligned
	interrupt
	fpe
	gpf
)
const running = -1

// This layout is checked against struct kw_x64_regs in tools/kernel/cpu.c.
type registers struct {
	gpr                                [16]uint64
	rip, flags, origAX, fsBase, gsBase uint64
	cs, ss, ds, es, fs, gs             uint16
	compat                             uint32
	tlsBase, tlsLimit, tlsFlags        [3]uint32
	segBase                            [4]uint32
	segLimit, segAttr                  [6]uint32
	mxcsr                              uint32
	xcr0                               uint64
	fpuCW, fpuSW, fpuTW, fpuOp         uint16
	fpuIP, fpuDP                       uint64
	st                                 [8][16]byte
	zmm                                [32][64]byte
	k                                  [8]uint64
	interruptShadow                    uint64
	_                                  [7]uint64
}

type Memory interface {
	SetAddressSpace(base, pgd uint64)
	UserPage(addr uint64, access uint32) []byte
}

type decoded struct {
	raw  [15]byte
	inst x.Inst
	// atomic says that the processor runs the instruction as one step
	// among several processors: it has the LOCK prefix, or exchanges a
	// register with memory.
	atomic bool
}

type CPU struct {
	eng                            *engine
	memo                           *instMemo // instructions by their bytes: see DecodeBytes
	scratch                        x.Inst    // one that DecodeBytes returns and does not keep
	NativeInstructions             uint64
	ram                            []byte
	mem                            Memory
	r                              *registers
	cache                          [4096]decoded
	inst                           *x.Inst
	next, addr, detail, count, isa uint64
	early                          bool // EndEarly
	// clock is what RDTSC reads (SetClock).
	clock      func() uint64
	ownCounter bool // UseCounter
	event      int
	access     uint32
	// The registers and the instruction on which a VEX instruction runs
	// the SSE instruction of each of its lanes (avx.go), and the
	// exceptions of floating point that they found.
	lane      registers
	laneInst  x.Inst
	collect   bool
	collected uint32
	// The elements of the EVEX instruction that runs (avx512.go), and
	// those of them that its opmask selects.
	elements int
	active   uint64
	// stop, if set, is asked at each branch taken whether Run should stop
	// at its target.
	stop func(pc uint64) bool
	// What Watch names.
	foreign func(page []byte) bool
	noted   func(page []byte) bool
	closed  func()
	settled func()
	covers  func(page []byte, from, to int) // Covers
	open    func(page []byte) bool          // Linkable
	wrote   bool                            // the instruction that runs stored: settled is to hear
	// code is the code that the translator runs with the other CPUs'
	// (ShareCode), or nil for its own.
	code *Code
	// shared says that the guest has other CPUs, which run on its memory
	// at the same time (Share), and lock is what an atomic instruction
	// that runs then reads and writes of memory.
	shared bool
	lock   locked
	// order is how the accesses of this CPU are ordered among the
	// others' (order.go), and touched says that the instruction that the
	// interpreter runs has reached memory since the barrier before it.
	order   ordering
	touched bool
}

// Share says that other CPUs of the guest run on its memory while this one
// does: the instructions that a processor runs as one step among several
// are then translated to the host's atomic ones, and run by the
// interpreter in one step too. It is for a CPU without blocks yet.
func (c *CPU) Share() {
	c.shared = true
	c.order = orderingOf(true, Order)
}

// locked is the memory operand of an instruction that runs as one step
// among the guest's CPUs. The interpreter runs the instruction on what the
// operand has, keeps what it would store, and then stores that if the
// operand still has the same: if not, it runs the instruction again.
type locked struct {
	on       bool
	at       *byte // where the host has the operand: set by the instruction's first read
	va       uint64
	n        int
	old, new uint64
	wrote    bool
	// apart says that the host has no atomic access for the operand: it is
	// misaligned or in two pages. The instruction then runs while no other
	// CPU of the guest does.
	apart bool
}

// operand is transfer for the instruction that runs as one step: it says
// whether it took care of the transfer, and then what transfer returns.
func (c *CPU) operand(va uint64, buf []byte, write bool) (done, ok bool) {
	l, n := &c.lock, len(buf)
	switch {
	case l.apart:
		// Nothing is stored yet: the instruction runs again.
		return write, true
	case l.at == nil && !write:
		// The instruction writes what it reads first, whatever it finds.
		p := c.page(va, 1)
		if p == nil {
			return true, false
		}
		if p = p[va&4095:]; len(p) < n || !mmu.Aligned(&p[0], n) {
			l.apart = true
			return false, false
		}
		l.at, l.va, l.n, l.old = &p[0], va, n, mmu.Load(&p[0], n)
	case l.at == nil || va != l.va || n != l.n:
		return false, false
	case write:
		var b [8]byte
		copy(b[:], buf)
		l.new, l.wrote = le.Uint64(b[:]), true
		return true, true
	}
	var b [8]byte
	le.PutUint64(b[:], l.old)
	copy(buf, b[:n])
	return true, true
}

// stepAtomic is step for an instruction that the guest's other CPUs see
// one step of.
func (c *CPU) stepAtomic() bool {
	if c.order.fences && runtime.GOARCH == "arm64" {
		// Go's compare and swap is not a full barrier on every ARM64
		// processor: without LSE it is a pair of exclusives.
		host.Fence()
		defer host.Fence()
	}
	alone := func() (ok bool) {
		run := func() { ok = c.step() }
		if a, has := c.mem.(interface{ Alone(func()) }); has {
			a.Alone(run)
		} else {
			run()
		}
		return ok
	}
	if c.inst.Op == x.CMPXCHG16B {
		return alone() // sixteen bytes, which it reads and writes where they are
	}
	gpr, flags := c.r.gpr, c.r.flags
	for {
		c.lock = locked{on: true}
		ok := c.step()
		l := c.lock
		c.lock.on = false
		switch {
		case !ok || c.event != running:
			return ok
		case l.apart:
			c.r.gpr, c.r.flags = gpr, flags
			return alone()
		case !l.wrote || mmu.CompareAndSwap(l.at, l.n, l.old, l.new):
			return true
		}
		c.r.gpr, c.r.flags = gpr, flags
	}
}

func New(ram []byte, mem Memory) *CPU {
	return &CPU{ram: ram, mem: mem, isa: SupportedISA, shared: shareAll, order: orderingOf(shareAll, Order), clock: monotonic}
}

// SetClock makes the time-stamp counter read clock: the host's clock that
// the kernel's clocksource reads, in nanoseconds. The vDSO adds what
// passed on it to the time that the kernel last took from it.
func (c *CPU) SetClock(clock func() uint64) { c.clock = clock }

// UseCounter makes the time-stamp counter the host CPU's own, which the
// translator then reads in place. Only a host with an x86-64 CPU has one, and
// it is for a CPU that has not run yet.
func (c *CPU) UseCounter() { c.clock, c.ownCounter = Counter, true }

// EndEarly has Run take a budget that does not cover a block for one that is
// used up, instead of interpreting the instructions that are left: at most
// maxBlock of them, and never those of a budget of one, which is a step.
func (c *CPU) EndEarly() { c.early = true }

// started is where the counter of a CPU without a clock of its host's
// (SetClock) counts from.
var started = time.Now()

func monotonic() uint64 { return uint64(time.Since(started)) }

// shareAll makes every CPU one of several (Share): the tests set it, to
// run all of them that way too.
var shareAll bool

// ISA is the mask of the guest's features, as SetISA left it.
func (c *CPU) ISA() uint64 { return c.isa }

// ExecPage is the page of the guest's memory that has pc, if code may run
// from it, and nil if not.
func (c *CPU) ExecPage(pc uint64) []byte { return c.mem.UserPage(pc, 2) }

// frameBytes is the size of struct kw_x64_regs.
const frameBytes = 2624

// Interpret is Run for a translator that leaves to the interpreter what it
// does not take: with the budget in struct kw_cpu cut to limit, of which it
// gives back what it did not use, and to before the instruction at a pc
// that stop accepts. If the CPU's memory is a copy of the kernel's, touch
// makes parts of it current (mmu.Mirror's Touch).
func (c *CPU) Interpret(cpu, regs, limit uint64, stop func(pc uint64) bool, touch func(off, n uint64, write bool)) int {
	if touch != nil {
		touch(uint64(cpu), 64, true)
		touch(uint64(regs), frameBytes, true)
		if irq := le.Uint64(c.ram[uint64(cpu)+16:]); irq != 0 {
			touch(irq, 4, false)
		}
	}
	b := c.ram[uint64(cpu):][:64]
	budget := le.Uint64(b[24:])
	cut := min(limit, budget)
	le.PutUint64(b[24:], cut)
	c.stop = stop
	ev := c.Run(cpu, regs)
	c.stop = nil
	used := cut - le.Uint64(b[24:])
	le.PutUint64(b[24:], budget-used)
	return int(ev)
}

// EnableNative enables block translation on amd64 and arm64 hosts that
// allow executable memory. The interpreter handles the remaining instructions.
func (c *CPU) EnableNative() {
	if c.eng == nil {
		c.eng = newEngine(c)
	}
}

// Translates reports whether programs with the features of the guest's CPU
// (SetISA) are translated.
func (c *CPU) Translates() bool { return c.eng != nil && Translatable(c.isa) }

// Translatable reports whether there is a translator for a CPU with the
// features isa. Translated code takes all of SupportedISA for granted, but
// for AVX-512 where that is the host's own (hidesV4): an accelerator may not
// have it. With fewer features the interpreter runs everything.
func Translatable(isa uint64) bool {
	return isa == SupportedISA || isa == SupportedISA&^V4ISA && hidesV4()
}

// Pending says whether translated code that the kernel's code ran stopped at
// an exit that Run is to take (Native): Run is to be called next, as with
// a64.Engine.Pending.
func (c *CPU) Pending() bool { return c.eng != nil && c.eng.pending }

func (c *CPU) Close() {
	if c.eng != nil {
		c.eng.close()
		c.eng = nil
	}
	c.memo = nil
}

// Trim has the translator forget what it knew of every address space, and
// give the memory of its tables back to the host: for a CPU that is idle,
// as the AArch64 translator's (a64.Engine.Trim).
func (c *CPU) Trim() {
	if c.eng != nil {
		c.eng.trim()
	}
}

// Flush tells the translator that the kernel changed the mappings in
// [start, end), or all of them if end is 0.
func (c *CPU) Flush(start, end uint64) {
	if c.eng != nil {
		c.eng.flush(start, end)
	}
}

// FlushSpace is Flush of the address space whose page tables are at pgd,
// in the physical memory at base, which need not be the one that runs: the
// translator may keep what it knows of several.
func (c *CPU) FlushSpace(base, pgd, start, end uint64) {
	if c.eng != nil {
		c.eng.flushSpace(base, pgd, start, end)
	}
}

// Stored tells the translator of a store into a page that did not go
// through it, and reports whether it has code from that page.
func (c *CPU) Stored(page []byte) bool { return c.eng != nil && c.eng.stored(page) }

// Changed tells the translator of stores into a page that did not go
// through it, and that are over: another CPU's. It reports whether the
// translator goes on running code from the page as it is, which it does if
// none of its code is of bytes that changed.
func (c *CPU) Changed(page []byte) bool { return c.eng != nil && c.eng.changed(page) }

// Recheck tells the translator that something may have stored into any page
// without its hearing of it, and that this is over: the guest's programs
// that ran without translation. It compares each page of code with what its
// blocks were made from before it runs from there again.
func (c *CPU) Recheck() {
	if c.eng != nil {
		c.eng.recheck()
	}
}

// A guest with several CPUs has a translator for each, and a page that one
// of them keeps code from takes no store of another's translated code that
// the one does not hear of.

// Watch names the function that hears of each page which translated code
// is about to get an entry to store through, and reports whether the store
// is the interpreter's to make instead; the function that hears of each
// page which this translator would keep code from as it is, and reports
// whether it may: if not, something stores into the page that the
// translator does not hear of, and it compares each block with the page
// before each time that it runs the block; the one that hears when the
// translator has no entry left to store through; and the one that hears
// after each instruction of the interpreter that stored. Stored and Shut
// are called between two blocks of the guest's code, and never while the
// translator is in one of these functions.
func (c *CPU) Watch(foreign func(page []byte) bool, noted func(page []byte) bool, closed, settled func()) {
	c.foreign, c.noted, c.closed, c.settled = foreign, noted, closed, settled
}

// Covers names the function that hears of the bytes of a page which the
// translator made a block from, before the block runs: whoever stores into
// the page says so only if it changed such bytes.
func (c *CPU) Covers(f func(page []byte, from, to int)) { c.covers = f }

// Linkable names the function that reports whether another CPU's
// translated code may store into a page without this translator's hearing
// of it. With code that several translators run, a jump of a block goes
// straight to another block of its page only while none does: the CPUs
// that do take the same jumps. One that begins to says so first (Opened).
func (c *CPU) Linkable(open func(page []byte) bool) { c.open = open }

// Opened tells the translator's code that the CPU's translated code is
// about to store into a page without the others' hearing of it: jumps that
// go straight to a block of the page go to the translators again.
func (c *CPU) Opened(page []byte) {
	if c.code != nil {
		c.code.opened(page)
	}
}

// Shut makes translated code store into a page through the translator
// again: another one starts to keep code from it.
func (c *CPU) Shut(page []byte) {
	if c.eng != nil {
		c.eng.shut(page)
	}
}

// Timed makes the translator measure how long it runs, and count by name
// the instructions that it leaves to the interpreter.
func (c *CPU) Timed(on, names bool) {
	if c.eng != nil {
		c.eng.timed = on
		if on {
			c.eng.stats.Steps = map[string]uint64{}
		}
	}
}

// Native is the translator's way in for the kernel's compiled code, as
// a64.Engine.Native is the other guest's: machine code that does what Run
// does for a block that the jump cache has, as far as a SYSCALL that a
// block leads to or, on an ARM64 host, the end of the budget, and leaves
// anything else to Run. It takes the CPU and the registers as Run does, and
// data as kernel.Instance.SetNative has it. Both are zero where there is
// none: before the first x86-64 program has run (which maps the translator's
// memory), among several CPUs without a lock, and while Run is timed.
func (c *CPU) Native() (code, data uintptr) {
	if c.eng == nil {
		return 0, 0
	}
	return c.eng.native()
}

// SetGate gives a CPU of several the lock that Native takes in machine
// code, which is the one that Go takes around Run. Without one, a CPU of
// several has no Native.
func (c *CPU) SetGate(g *host.Gate) {
	if c.eng != nil {
		c.eng.gate = g
	}
}

// Translated returns what the translator counted, or nil without one.
func (c *CPU) Translated() *Stats {
	if c.eng == nil {
		return nil
	}
	return &c.eng.stats
}

func (c *CPU) SetISA(mask uint64) uint64 {
	isa := isaClosure(mask & SupportedISA)
	if isa != c.isa && c.eng != nil {
		// Which instructions a block leaves to the interpreter depends
		// on the features. The kernel sets them before any program runs.
		c.eng.renew()
	}
	c.isa = isa
	return c.isa
}

func (c *CPU) frame(at uint64) *registers {
	b := c.ram[at:][:unsafe.Sizeof(registers{})]
	return (*registers)(unsafe.Pointer(&b[0]))
}

func (c *CPU) Run(cpu, frame uint64) uint64 {
	b := c.ram[uint64(cpu):][:64]
	c.r = c.frame(frame)
	base, pgd := le.Uint64(b), le.Uint64(b[8:])
	c.mem.SetAddressSpace(base, pgd)
	irq := le.Uint64(b[16:])
	left := le.Uint64(b[24:])
	c.count = le.Uint64(b[32:])
	c.addr, c.detail, c.access = 0, 0, 0
	c.event = running
	var pending *uint32
	if irq != 0 {
		pending = (*uint32)(unsafe.Pointer(&c.ram[irq : irq+4][0]))
	}
	if c.eng != nil {
		c.eng.space(base, pgd)
	}
	// What the kernel's code did before is in memory before the guest's
	// code reaches it, and what the guest's code did before the kernel
	// reaches it again (ordering.steps).
	c.fence()
	defer c.fence()
	// How many instructions the interpreter runs before translated code
	// is tried again.
	var steps uint64
	for c.event == running {
		if c.eng != nil && c.eng.pending {
			// The exit of translated code that the kernel's code ran
			// before anything else (Native).
			steps = c.eng.run(&left, pending)
			continue
		}
		if pending != nil && *pending != 0 {
			c.event = interrupt
			break
		}
		if left == 0 || c.early && left > 1 && left < maxBlock && c.eng != nil && c.eng.usable(c.r) {
			left, c.event = 0, EvBudget
			break
		}
		if steps == 0 && left >= maxBlock && left < 1<<62 && c.eng != nil && c.eng.usable(c.r) {
			steps = c.eng.run(&left, pending)
			if c.early && steps == left && left > 1 && left < maxBlock {
				steps = 0 // the budget does not cover the next block
			}
			continue
		}
		if steps > 0 {
			steps--
		}
		d := c.fetch()
		if d == nil {
			break
		}
		c.inst = &d.inst
		c.next = c.r.rip + uint64(d.inst.Len)
		step := c.step
		if d.atomic && c.shared {
			step = c.stepAtomic
		}
		if (c.r.compat != 0 || !step()) && c.event == running {
			c.event, c.addr = illegal, c.r.rip
			for i, b := range d.raw[:min(8, d.inst.Len)] {
				c.detail |= uint64(b) << (8 * i)
			}
		}
		if c.touched {
			// The instruction's accesses before those after it.
			c.touched = false
			host.Fence()
		}
		if c.wrote {
			if c.wrote = false; c.settled != nil {
				c.settled()
			}
		}
		switch c.event {
		case running, syscall, breakpoint:
			taken := c.next != c.r.rip+uint64(d.inst.Len)
			c.r.rip = c.next
			c.count++
			left--
			if c.stop != nil && taken && c.event == running && c.stop(c.next) {
				c.event = EvBudget // as at the end of the budget
			}
		}
	}
	le.PutUint64(b[24:], left)
	le.PutUint64(b[32:], c.count)
	le.PutUint32(b[40:], uint32(c.event))
	le.PutUint32(b[44:], c.access)
	le.PutUint64(b[48:], c.addr)
	le.PutUint64(b[56:], c.detail)
	return uint64(c.event)
}

func (c *CPU) page(va uint64, access uint32) []byte {
	if upper := va >> 47; upper != 0 && upper != 0x1ffff {
		c.event, c.addr = gpf, c.r.rip
		return nil
	}
	if access != 2 && c.order.steps && !c.touched {
		// The accesses before the instruction's, of translated code too,
		// before the instruction's (ordering.steps).
		c.touched = true
		host.Fence()
	}
	p := c.mem.UserPage(va, access)
	if p == nil {
		c.event, c.addr, c.access = fault, va, access
	} else if access == 1 {
		if c.eng != nil {
			c.eng.stored(p)
		}
		c.wrote = true
	}
	return p
}

// Every cache hit compares the bytes at the current executable mapping.
// Stores through aliases, page reuse and COW can all change those bytes.
func (c *CPU) fetch() *decoded {
	pc := c.r.rip
	page := c.page(pc, 2)
	if page == nil {
		return nil
	}
	data := page[pc&4095:]
	d := &c.cache[(pc^(pc>>12))%uint64(len(c.cache))]
	if n := d.inst.Len; n > 0 && n <= len(data) {
		if bytes.Equal(d.raw[:n], data[:n]) {
			return d
		}
	} else if n > 0 && bytes.Equal(d.raw[:len(data)], data) {
		// One that the next page has the end of.
		if p := c.mem.UserPage(pc+uint64(len(data)), 2); p != nil && bytes.Equal(d.raw[len(data):n], p[:n-len(data)]) {
			return d
		}
	}
	// Another CPU of the guest may store into the page meanwhile: the
	// bytes are read once, and what they decode to is kept with them as
	// they were read. A store that the copy has only part of is over by
	// the time the copy is: the bytes are then read again.
	var now [15]byte
	live := data[:min(len(data), len(now))]
	data = now[:len(live)]
	for range 4 {
		if copy(data, live); bytes.Equal(data, live) {
			break
		}
	}
	found, err := c.DecodeBytes(data)
	inst := *found
	if (err != nil || inst.Op == 0) && len(data) < 15 {
		// A zero-padded lookahead distinguishes an incomplete prefix or
		// instruction from an invalid opcode at the end of this page.
		var window [15]byte
		n := copy(window[:], data)
		look, _ := Decode(window[:])
		if look.Len > n || inst.Op == 0 && err == nil || err == x.ErrTruncated || vexStart(data) {
			p := c.page(pc+uint64(n), 2)
			if p == nil {
				return nil
			}
			copy(window[n:], p)
			data = window[:]
			inst, err = Decode(data)
		}
	}
	if err != nil || inst.Op == 0 {
		c.event, c.addr = illegal, pc
		for i, b := range data[:min(len(data), 8)] {
			c.detail |= uint64(b) << (8 * i)
		}
		return nil
	}
	for _, p := range inst.Prefix {
		if p&x.PrefixInvalid != 0 {
			c.event, c.addr = illegal, pc
			return nil
		}
	}
	d.inst = inst
	d.atomic = Atomic(&inst)
	copy(d.raw[:], data[:inst.Len])
	return d
}

// Atomic reports whether the processor runs an instruction as one step
// among several processors: one with the LOCK prefix, or one that exchanges
// a register with memory.
func Atomic(inst *x.Inst) bool {
	for _, p := range inst.Prefix {
		if p == 0 {
			break
		}
		if byte(p) == 0xf0 && p&x.PrefixIgnored == 0 {
			return true
		}
	}
	if inst.Op == x.XCHG {
		_, a := inst.Args[0].(x.Mem)
		_, b := inst.Args[1].(x.Mem)
		return a || b
	}
	return false
}

// DecodeBytes is decode for a translator, which decodes far more code than
// runs often: x86asm takes longer over an instruction than the translator
// does to translate it, and six of ten instructions in a program are ones
// that it has, byte for byte, somewhere else too. What an instruction
// decodes to depends on its bytes alone, so one that was decoded before is
// found again by its bytes, or by the first five of them, and compared in
// full. The instruction that it returns is the caller's until the next call.
func (c *CPU) DecodeBytes(b []byte) (*x.Inst, error) {
	if len(b) < 15 {
		// Near the end of a page, where what is missing may matter.
		inst, err := Decode(b)
		c.scratch = inst
		return &c.scratch, err
	}
	m := c.memo
	if m == nil {
		m = new(instMemo)
		c.memo = m
	}
	// An instruction is under one key: all its bytes if they are fewer
	// than memoKey, the first memoKey of them if not. The lengths are
	// tried in the order of how often one finds something (short
	// instructions repeat most), and the small table of tags says for
	// most of them that the large one need not be read.
	first := le.Uint64(b)
	for _, n := range [...]int{2, 3, 5, 1, 4} {
		i, tag := memoPlace(first, n)
		if m.tag[i] != tag {
			continue
		}
		d := &m.inst[i]
		if l := d.inst.Len; min(l, memoKey) == n && string(d.raw[:l]) == string(b[:l]) {
			return &d.inst, nil
		}
	}
	inst, err := Decode(b)
	if err != nil || inst.Op == 0 || inst.Len <= 0 || inst.Len > 15 {
		c.scratch = inst
		return &c.scratch, err
	}
	i, tag := memoPlace(first, min(inst.Len, memoKey))
	d := &m.inst[i]
	d.inst, m.tag[i] = inst, tag
	copy(d.raw[:], b[:inst.Len])
	return &d.inst, nil
}

const (
	memoBits = 15
	memoKey  = 5
)

// An instMemo has decoded instructions by their bytes. A tag is a few other
// bits of what gives an instruction its place, and never zero.
type instMemo struct {
	tag  [1 << memoBits]uint16
	inst [1 << memoBits]decoded
}

// memoPlace is the place and the tag of an instruction whose key is the
// first n of the bytes in first.
func memoPlace(first uint64, n int) (uint64, uint16) {
	h := (first&(1<<(8*n)-1) + uint64(n)<<56) * 0x9e3779b97f4a7c15
	return h >> (64 - memoBits), uint16(h>>16) | 1
}

// vexStart reports whether b is the start of an instruction with a VEX or
// EVEX prefix, or only legacy prefixes: what such an instruction is, the
// bytes after them say, and zeros in their place say nothing.
func vexStart(b []byte) bool {
	for _, v := range b {
		switch v {
		case 0x26, 0x2e, 0x36, 0x3e, 0x64, 0x65, 0x66, 0x67, 0xf0, 0xf2, 0xf3:
			continue
		}
		return v == 0xc4 || v == 0xc5 || v == 0x62
	}
	return true
}

func Decode(b []byte) (x.Inst, error) {
	// x86asm lacks these CET encodings. With shadow stacks and indirect
	// branch tracking disabled, ENDBR and register-form RDSSP are NOPs.
	if len(b) >= 4 && b[0] == 0xf3 {
		pos := 1
		if b[pos]&0xf0 == 0x40 {
			pos++
		}
		if len(b) >= pos+3 && b[pos] == 0x0f && b[pos+1] == 0x1e {
			modrm := b[pos+2]
			if modrm == 0xfa || modrm == 0xfb || modrm&0xf8 == 0xc8 {
				return x.Inst{Op: x.NOP, Len: pos + 3, Mode: 64}, nil
			}
		}
	}
	var inst x.Inst
	var err error
	matched := false
	// Segment and address-size overrides may precede a VEX prefix (vex.go),
	// and so may a REX prefix that another prefix follows, which counts
	// for nothing. No other prefix may.
	// The shortest VEX instruction is three bytes, leaving room for 12 prefixes.
	for p, prefix := range b[:min(13, len(b))] {
		switch prefix {
		case 0x26, 0x2e, 0x36, 0x3e, 0x64, 0x65, 0x67:
			continue
		case 0xc4, 0xc5:
			inst, err = decodeVEX(b, p)
			matched = true
		case 0x62:
			inst, err = decodeEVEX(b, p)
			matched = true
		case 0x66, 0xf0, 0xf2, 0xf3:
			if vexAfterPrefix(b[p:]) {
				inst, err, matched = x.Inst{}, x.ErrUnrecognized, true
			}
		default:
			if prefix&0xf0 != 0x40 || p+1 >= len(b) {
				break
			}
			switch b[p+1] {
			case 0x26, 0x2e, 0x36, 0x3e, 0x64, 0x65, 0x67:
				continue
			}
			// A REX prefix before another counts for nothing either.
			if b[p+1]&0xf0 == 0x40 {
				continue
			}
			if vexAfterPrefix(b[p:]) {
				inst, err, matched = x.Inst{}, x.ErrUnrecognized, true
			}
		}
		break
	}
	if !matched {
		inst, err = decodeChecked(b)
	}
	// x86asm represents ModRM disp32 as an unsigned word. Long mode
	// sign-extends it. The A0..A3 moffs encodings have a full address.
	if opcode := byte(inst.Opcode >> 24); inst.AddrSize == 64 && (opcode < 0xa0 || opcode > 0xa3) {
		for j, a := range inst.Args {
			if m, ok := a.(x.Mem); ok && m.Disp > 0x7fffffff {
				m.Disp = int64(int32(m.Disp))
				inst.Args[j] = m
			}
		}
	}
	return inst, err
}

// decodeChecked is x86asm's decoder, which indexes past the end of a VEX
// instruction that it has only the first bytes of: at the end of a page
// that is an instruction which goes on in the next one, not a reason for
// the host to stop.
func decodeChecked(b []byte) (inst x.Inst, err error) {
	defer func() {
		if recover() != nil {
			inst, err = x.Inst{}, x.ErrTruncated
		}
	}()
	return x.Decode(b, 64)
}

// Preflight both pages before exposing any part of a store.
func (c *CPU) transfer(va uint64, buf []byte, write bool) bool {
	if c.lock.on {
		if done, ok := c.operand(va, buf, write); done {
			return ok
		}
	}
	var access uint32
	if write {
		access = 1
	}
	first := c.page(va, access)
	if first == nil {
		return false
	}
	first = first[va&4095:]
	n := min(len(buf), len(first))
	var second []byte
	if n < len(buf) {
		second = c.page(va+uint64(n), access)
		if second == nil {
			return false
		}
	}
	if write {
		mmu.Copy(first, buf[:n])
		mmu.Copy(second, buf[n:])
	} else {
		mmu.Copy(buf[:n], first)
		mmu.Copy(buf[n:], second)
	}
	return true
}

func Mask(n int) uint64            { return ^uint64(0) >> (64 - n*8) }
func signed(v uint64, n int) int64 { shift := uint(64 - n*8); return int64(v<<shift) >> shift }

func RegInfo(r x.Reg) (int, int, uint) {
	switch {
	case r >= x.AL && r <= x.BL:
		return int(r - x.AL), 1, 0
	case r >= x.AH && r <= x.BH:
		return int(r - x.AH), 1, 8
	case r >= x.SPB && r <= x.R15B:
		return 4 + int(r-x.SPB), 1, 0
	case r >= x.AX && r <= x.R15W:
		return int(r - x.AX), 2, 0
	case r >= x.EAX && r <= x.R15L:
		return int(r - x.EAX), 4, 0
	case r >= x.RAX && r <= x.R15:
		return int(r - x.RAX), 8, 0
	}
	return -1, 0, 0
}

func (c *CPU) reg(r x.Reg) uint64 {
	if r == x.RIP || r == x.EIP {
		return c.next
	}
	i, n, shift := RegInfo(r)
	if i >= 0 {
		return (c.r.gpr[i] >> shift) & Mask(n)
	}
	switch r {
	case x.FS:
		return uint64(c.r.fs)
	case x.GS:
		return uint64(c.r.gs)
	case x.CS:
		return uint64(c.r.cs)
	case x.SS:
		return uint64(c.r.ss)
	case x.DS:
		return uint64(c.r.ds)
	case x.ES:
		return uint64(c.r.es)
	}
	return 0
}

func (c *CPU) address(m x.Mem, segment bool) uint64 {
	v := uint64(m.Disp) + c.reg(m.Base) + uint64(m.Scale)*c.reg(m.Index)
	if c.inst.AddrSize == 32 {
		v = uint64(uint32(v))
	}
	if segment {
		switch m.Segment {
		case x.FS:
			v += c.r.fsBase
		case x.GS:
			v += c.r.gsBase
		}
	}
	return v
}

func (c *CPU) width(a x.Arg) int {
	if r, ok := a.(x.Reg); ok {
		_, w, _ := RegInfo(r)
		if w != 0 {
			return w
		}
		if r >= x.ES && r <= x.GS {
			return 2
		}
	}
	if _, ok := a.(x.Mem); ok && c.inst.MemBytes > 0 {
		return c.inst.MemBytes
	}
	return c.inst.DataSize / 8
}

func (c *CPU) read(a x.Arg, n int) uint64 {
	if c.event != running {
		return 0
	}
	switch t := a.(type) {
	case x.Reg:
		return c.reg(t)
	case x.Imm:
		return uint64(t)
	case x.Rel:
		return c.next + uint64(int64(t))
	case x.Mem:
		var b [8]byte
		if n >= 1 && n <= 8 && c.transfer(c.address(t, true), b[:n], false) {
			return le.Uint64(b[:])
		}
	}
	return 0
}

func (c *CPU) write(a x.Arg, n int, v uint64) bool {
	if c.event != running {
		return false
	}
	switch t := a.(type) {
	case x.Reg:
		i, w, shift := RegInfo(t)
		if i < 0 {
			if t < x.ES || t > x.GS || t == x.CS {
				return false
			}
			if detail := loadSegment(c.r, uint32(t-x.ES), uint16(v)); detail != 0 {
				c.event, c.detail, c.addr = gpf, detail, c.r.rip
				return false
			}
			return true
		}
		v &= Mask(w)
		if w >= 4 {
			c.r.gpr[i] = v
		} else {
			c.r.gpr[i] = c.r.gpr[i]&^(Mask(w)<<shift) | v<<shift
		}
	case x.Mem:
		var b [8]byte
		if n < 1 || n > 8 {
			return false
		}
		le.PutUint64(b[:], v)
		return c.transfer(c.address(t, true), b[:n], true)
	default:
		return false
	}
	return true
}

func (c *CPU) push(v uint64, n int) {
	if c.event != running {
		return
	}
	var b [8]byte
	le.PutUint64(b[:], v)
	sp := c.r.gpr[4] - uint64(n)
	if c.transfer(sp, b[:n], true) {
		c.r.gpr[4] = sp
	}
}
func (c *CPU) stack(addr uint64, n int) uint64 {
	var b [8]byte
	c.transfer(addr, b[:n], false)
	return le.Uint64(b[:])
}
