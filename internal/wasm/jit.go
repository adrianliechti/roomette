// Package wasm runs a guest's user code translated to WebAssembly, for a
// host that is itself a WebAssembly engine: a browser, which runs the
// kernel too. A translator of a guest architecture (an ISA) makes the
// function of a block of guest code. This package has what the translators
// write with: the format (Module, Code), the function of a block with the
// guest's registers in locals (Block) and floating point that tells its
// exceptions (Emitter). And it has what runs their functions: the runtime
// for cpu_run (Runtime), and the JIT that decides what to translate and
// leaves the rest to the architecture's interpreter.
//
// internal/kernel is the other way round: it runs WebAssembly, the
// kernel's, on a host that is no WebAssembly engine.
package wasm

import (
	"bytes"
	"encoding/binary"
	"slices"
	"strconv"
	"time"
	"unsafe"
)

var le = binary.LittleEndian

// A Func is the function of a block: func(regs i32, page i64) i32. regs is
// where the task's registers are in the kernel's memory (memory 0), page
// the guest address of the block's page. It returns one of the Result
// constants, with the pc in the registers.
type Func struct {
	Locals []byte // after the two parameters
	Code   *Code
	Span   int // the bytes of the page from the block's start that it was made from
}

// An ISA is what the JIT needs of a guest architecture.
type ISA interface {
	// PC is where the registers have the pc; Guard, if not negative,
	// where they have 32 bits that must be zero for translated code to run.
	PC() uint32
	Guard() int32
	// Align is 4 for an architecture whose instructions are four aligned
	// bytes, and 1 for one whose instructions vary in length.
	Align() uint64
	// Data are constants that translated code finds in the runtime's
	// memory at DataAt.
	Data() []byte
	// Translate makes the function of the block at offset off of page,
	// and says how many instructions it has, zero if the first is not one
	// that the translator takes, and the offsets in the page that it
	// branches to. The block may go on into the page after (Func.Span):
	// more gives page with that page after it, if the guest has one there
	// that code may run from, and nil if not. The function's fill is
	// function 0 (Module).
	Translate(page []byte, off uint64, more func() []byte) (f Func, n int, targets []uint64)
	// Takes says whether the translator takes the instruction at off.
	Takes(page []byte, off uint64) bool
	// Interpret runs cpu_run on the interpreter, for at most limit
	// instructions: it returns the event, or 0 with budget left if it ran
	// limit of them or stop said to stop at the target of a branch. The
	// interpreter's exclusive monitor is *monitor before and after.
	Interpret(cpu, regs, limit uint64, stop func(pc uint64) bool, monitor *uint64) int
	// ExecPage returns the page that has the code at pc, or nil.
	ExecPage(pc uint64) []byte
	// SetFeatures tells the translator what the host's WebAssembly does
	// beyond what every translation needs, for the blocks it makes from
	// now on.
	SetFeatures(Features)
}

// Features are what a host's WebAssembly does beyond what every
// translation needs.
type Features struct {
	// FusedMulAdd says that the relaxed multiply-adds of f32x4 and f64x2
	// round once here, as a fused multiply-add does.
	FusedMulAdd bool
}

// Host is what a JIT needs of the WebAssembly host that runs its blocks:
// a browser, which runs the runtime beside the kernel.
type Host interface {
	// Load compiles module, whose exports b0, b1, ... are the functions of
	// blocks, and puts them in the table from index base on.
	Load(module []byte, base, n int)
	// Call calls a function of the runtime.
	Call(name string, args ...uint32)
	// Monitor and SetMonitor read and write the exclusive monitor that
	// translated code keeps in the runtime's memory.
	Monitor() uint64
	SetMonitor(uint64)
}

// A JIT translates the guest's code a block at a time, for the host to
// compile and run. The host runs the runtime's run until it returns less
// than zero, and then Miss: which finds or makes the block at the pc and
// puts it in the jump cache, or has the interpreter run what the
// translator does not take.
//
// Blocks are made from physical pages, as the native translators' are, and
// are good wherever the guest has the page. Translated code cannot store
// to such a page: the interpreter does that, which tells the JIT (Written),
// and the page's blocks are compared with the page before they run again.
// Whatever else may have written to the page, the kernel or the guest's
// own address space, comes with a flush; the blocks of a page are compared
// with its contents the first time that they are reached after one.
//
// A block may go on into the page that the guest has after its own: with
// an instruction that straddles the two, or a loop. That page is one that
// blocks were made from too, protected as the block's own, and a change
// of it drops the blocks that go on into it as far as the change (heads).
// Where the guest has the block's page, it may have another page after
// it: before it runs, the block checks that the runtime has the page it
// was made from there (onto), which the JIT puts there once it found it
// so (onward).
type JIT struct {
	ram   []byte
	touch func(off, n uint64, write bool)
	isa   ISA
	host  Host
	pages map[uint64]*wpage // by the page's number in the kernel's memory
	// epoch counts flushes and changes of address space: a page that was
	// compared in another epoch is compared again.
	epoch         uint64
	physBase, pgd uint64
	spaces        uint32 // the runtime's count of address spaces, for MissAt
	next          int    // the next free index of the table
	hashed        int    // places of the runtime's block hash in use
	pageHashes    int    // and of its page hashes
	// visits counts how often code that is not translated was reached at
	// a place, by hp<<12 | offset: it is translated the Hot'th time.
	visits map[uint64]uint32
	// pair is a page and the one after it, for Translate.
	pair []byte
	// Hot is how often a block runs in the interpreter before it is
	// translated (hotVisits).
	Hot uint32
	// Spec is what else a module has of the page of a block that is to be
	// translated: 0 nothing, 1 the blocks it branches to that ran before,
	// 2 all those it branches to, and theirs (DefaultSpec).
	Spec int
	// Timed has the JIT measure the times in Stats, which takes time.
	Timed bool

	Stats Stats
}

// Stats counts what a JIT did.
type Stats struct {
	Misses, Blocks, Insts, Modules, Interpreted, Steps, Compares, Changed, Loosened uint64
	Why                                                                             [6]uint64 // Misses by why: miss, step, short, page
	Flushes, FullFlushes, Spaces                                                    uint64
	// With Timed, milliseconds in Miss; in it in making modules and
	// having the host compile them, in the interpreter, and in looking at
	// pages. Of making modules: in the architecture's translator
	// (BlocksMS), in the module's bytes (ModuleMS) and in telling the
	// runtime of the blocks (PutMS).
	MissMS, TranslateMS, LoadMS, InterpMS, PageMS float64
	BlocksMS, ModuleMS, PutMS                     float64
	// Untranslated counts the interpreter's runs by the first four bytes
	// of the instruction it started at, where that is one the translator
	// does not take.
	Untranslated map[uint32]uint64
}

type wpage struct {
	was    []byte // the contents that the blocks were made from
	blocks map[uint16]*wblock
	// heads are the pages with blocks that go on into this one.
	heads []uint64
	// checked is the epoch the page was last compared in; stale says that
	// it has to be compared whatever the epoch.
	checked uint64
	stale   bool
	code    bool // translated blocks were made from the page: it is protected
	loose   bool // the interpreter stored into it: it is not
	hashed  bool // the runtime has its hash, to find it good by itself
}

type wblock struct {
	span  int // the bytes from the block's start that it was made from
	n     int // instructions translated: zero if not even the first
	steps int // for none: how many the interpreter runs
	idx   int // the function's index in the table
	// next is the page that the block goes on into, the guest's after
	// the block's, or -1.
	next int64
}

// New makes a JIT for a guest whose memory is ram. If ram is a copy of the
// kernel's memory, touch makes the n bytes at off current before they are
// read (mmu.Mirror's Touch). The JIT has to hear of the interpreter's
// stores (Written).
func New(ram []byte, touch func(off, n uint64, write bool), isa ISA, host Host) *JIT {
	j := &JIT{ram: ram, touch: touch, isa: isa, host: host, Hot: hotVisits, Spec: DefaultSpec}
	j.Stats.Untranslated = map[uint32]uint64{}
	j.Reset()
	return j
}

// hotVisits is how often a block runs in the interpreter before it is
// translated: most code that runs once or twice, as when a program starts,
// costs less to interpret than to translate.
const hotVisits = DefaultHot

// DefaultHot and DefaultSpec are a JIT's Hot and Spec to begin with.
const (
	DefaultHot  = 3
	DefaultSpec = 2
)

// coldRun is the most instructions the interpreter runs at once for code
// that is not translated yet.
const coldRun = 4096

// Reset forgets every block: for one that the interpreter's features
// changed, say.
func (j *JIT) Reset() {
	j.pages = map[uint64]*wpage{}
	j.visits = map[uint64]uint32{}
	j.next, j.hashed, j.pageHashes = 0, 0, 0
	j.host.Call("reset")
}

// bkey is the runtime's key of the block at offset off of page hp.
func bkey(hp, off uint64) uint32 { return uint32(hp<<12 | off) }

// forgetCode makes code go to Miss before it runs from any page again.
func (j *JIT) forgetCode() {
	j.host.Call("jcclear")
	j.host.Call("xclear")
}

// Flush forgets the mappings of [start, end), or all if end is 0.
func (j *JIT) Flush(start, end uint64) {
	j.Flushed()
	if end == 0 || end <= start || (end-1)>>12-start>>12 >= 16 {
		j.Stats.FullFlushes++
	}
	j.host.Call("flush", uint32(start), uint32(start>>32), uint32(end), uint32(end>>32))
}

// Flushed is Flush for a host that called the runtime's flush itself, for
// one flush or for several: what the JIT knows of pages is compared again.
func (j *JIT) Flushed() {
	j.epoch++
	j.Stats.Flushes++
}

// Written hears of the interpreter's stores to page, a slice of ram.
func (j *JIT) Written(page []byte) {
	hp := j.hostPage(page)
	pg := j.pages[hp]
	if pg == nil || pg.loose {
		return
	}
	j.Stats.Loosened++
	pg.loose, pg.stale = true, true
	if pg.code {
		j.host.Call("unprotect", uint32(hp))
	}
	if pg.hashed {
		pg.hashed = false
		j.host.Call("phash", uint32(hp), 0, 0, 0)
	}
	// Code leads to the page's translated blocks only: none, none to
	// forget.
	if pg.code {
		j.forgetCode()
	}
}

// hostPage is the number of the page of ram that page is.
func (j *JIT) hostPage(page []byte) uint64 {
	return uint64(uintptr(unsafe.Pointer(&page[0]))-uintptr(unsafe.Pointer(&j.ram[0]))) >> 12
}

func (j *JIT) u64(at uint64) uint64 {
	if j.touch != nil {
		j.touch(at, 8, false)
	}
	return le.Uint64(j.ram[at:])
}

// walk translates pc for a fetch, with the page tables of struct kw_cpu at
// cpu: the page of ram that has it.
func (j *JIT) walk(cpu uint32, pc uint64) (hp uint64, ok bool) {
	if pc>>48 != 0 || len(j.ram) < 4096 {
		return 0, false
	}
	phys, table := j.u64(uint64(cpu)+cpuPhysBase), j.u64(uint64(cpu)+cpuPGD)
	for level := 3; ; level-- {
		at := phys + table + (pc>>(12+9*uint(level))&511)*8
		if at < phys || at > uint64(len(j.ram))-8 {
			return 0, false
		}
		pte := j.u64(at)
		if pte&pteV == 0 {
			return 0, false
		}
		ppn := pte >> 10 & (1<<44 - 1)
		if level == 0 {
			need := accessPerms[accExec]
			host := phys + ppn<<12
			if host < phys || host > uint64(len(j.ram))-4096 || pte&need != need {
				return 0, false
			}
			return host >> 12, true
		}
		if pte&(pteR|pteW|pteX) != 0 {
			return 0, false
		}
		table = ppn << 12
	}
}

func (j *JIT) pageBytes(hp uint64) []byte {
	if j.touch != nil {
		j.touch(hp<<12, 4096, false)
	}
	return j.ram[hp<<12:][:4096]
}

// since adds the milliseconds since began to *ms, if the JIT is timed.
func (j *JIT) since(began time.Time, ms *float64) {
	if j.Timed {
		*ms += float64(time.Since(began).Microseconds()) / 1000
	}
}

func (j *JIT) now() time.Time {
	if j.Timed {
		return time.Now()
	}
	return time.Time{}
}

// Miss runs, for cpu_run, what the runtime's run could not, which says
// why: it puts the block at the pc in the jump cache, or has the
// interpreter run from the pc. It returns an event of kw_run, or -1 for run
// to go on.
func (j *JIT) Miss(cpu, regs uint32, why int) int {
	phys, pgd := j.u64(uint64(cpu)+cpuPhysBase), j.u64(uint64(cpu)+cpuPGD)
	if phys != j.physBase || pgd != j.pgd {
		j.physBase, j.pgd = phys, pgd
		j.newSpace()
	}
	budget := j.u64(uint64(cpu) + cpuBudget)
	pc := j.u64(uint64(regs) + uint64(j.isa.PC()))
	hp := int64(-1)
	if (why == runMiss || why == runPage) && pc&(j.isa.Align()-1) == 0 {
		if h, ok := j.walk(cpu, pc); ok {
			hp = int64(h)
		}
	}
	r := j.miss(cpu, regs, why, pc, hp, budget)
	if r <= missPut {
		j.host.Call("xput", uint32(pc), uint32(pc>>32), uint32(hp))
		if r < missPut {
			j.host.Call("jcput", uint32(pc), uint32(pc>>32), uint32(missPut-1-r))
		}
		return -1
	}
	return r
}

// What MissAt returns besides events of kw_run and -1 for run to go on:
// missPut for the host to call the runtime's xput(pc, hp) first, and from
// missPut-1 down, for it to call jcput(pc, missPut-1-r) too.
const missPut = -2

// MissAt is Miss for a host that passes what the runtime's run left in its
// memory: the page of the pc (hp), how often the address space changed
// (spaces), and with them the pc and the budget. It returns an event, -1,
// or what the host has to give the runtime (missPut) before run goes on.
func (j *JIT) MissAt(cpu, regs uint32, why int, pc uint64, hp int64, spaces uint32, budget uint64) int {
	if spaces != j.spaces {
		j.spaces = spaces
		j.newSpace()
	}
	return j.miss(cpu, regs, why, pc, hp, budget)
}

func (j *JIT) newSpace() {
	j.epoch++
	j.Stats.Spaces++
}

func (j *JIT) miss(cpu, regs uint32, why int, pc uint64, hp int64, budget uint64) int {
	defer j.since(j.now(), &j.Stats.MissMS)
	j.Stats.Misses++
	j.Stats.Why[min(-why, 5)]++
	interp := func(limit uint64, stop func(uint64) bool, first []byte) int {
		j.Stats.Interpreted++
		if j.Timed && len(first) >= 4 {
			j.Stats.Untranslated[le.Uint32(first)]++
		}
		began := j.now()
		monitor := j.host.Monitor()
		ev := j.isa.Interpret(uint64(cpu), uint64(regs), max(limit, 1), stop, &monitor)
		j.host.SetMonitor(monitor)
		j.since(began, &j.Stats.InterpMS)
		left := j.u64(uint64(cpu) + cpuBudget)
		j.Stats.Steps += budget - left
		if ev != 0 || left == 0 {
			return ev
		}
		return -1
	}
	if budget == 0 || why == runStep {
		var first []byte
		if j.Timed && why == runStep {
			if page := j.isa.ExecPage(pc); page != nil {
				first = page[pc&0xfff:]
			}
		}
		return interp(1, nil, first)
	}
	if why == runShort {
		return interp(budget, nil, nil)
	}
	if hp < 0 {
		return interp(1, nil, nil)
	}
	began := j.now()
	pg := j.page(uint64(hp))
	j.since(began, &j.Stats.PageMS)
	// The page is good now: the runtime may find its blocks. Not if the
	// interpreter stored into it meanwhile (Written): its blocks are
	// looked at first.
	put := func(r int) int {
		if r == -1 && !pg.stale {
			return missPut
		}
		return r
	}
	off := pc & 0xfff
	b := pg.blocks[uint16(off)]
	if b != nil && b.next >= 0 {
		b = j.onward(cpu, pg, uint64(hp), pc, b)
	}
	if b == nil {
		key := uint64(hp)<<12 | off
		if j.visits[key]++; j.visits[key] < j.Hot {
			// Cold: the interpreter runs on until it reaches code that
			// is translated or about to be.
			return put(interp(min(budget, coldRun), j.stopAt, nil))
		}
		j.translate(cpu, pg, uint64(hp), pc)
		b = pg.blocks[uint16(off)]
	}
	if b.n == 0 {
		return put(interp(min(uint64(b.steps), budget), nil, pg.was[off:]))
	}
	if budget < uint64(b.n) {
		return put(interp(budget, nil, nil))
	}
	if b.next >= 0 {
		// The page after is good now, there: the block may run.
		next := pc&^0xfff + 4096
		j.host.Call("xput", uint32(next), uint32(next>>32), uint32(b.next))
	}
	return missPut - 1 - b.idx
}

// onward is block b at pc, of page hp, which goes on into the page after:
// if the guest has that page after the pc's, with what the block was made
// from. Otherwise the block goes, and onward returns nil.
func (j *JIT) onward(cpu uint32, pg *wpage, hp, pc uint64, b *wblock) *wblock {
	off := pc & 0xfff
	if next, ok := j.walk(cpu, pc&^0xfff+4096); ok && int64(next) == b.next {
		// Compared, which drops the block if the page has changed.
		j.page(next)
		return pg.blocks[uint16(off)]
	}
	j.drop(pg, hp, off, b)
	return nil
}

// drop forgets block b, at offset off of page hp: the runtime finds it no
// more. The jump cache may still lead to it: whoever drops a block that is
// good nowhere has the cache forget it too (forgetCode). One that onward
// drops is good where its check finds it so.
func (j *JIT) drop(pg *wpage, hp, off uint64, b *wblock) {
	delete(pg.blocks, uint16(off))
	if b.n > 0 {
		j.host.Call("bput", bkey(hp, off), ^uint32(0))
	}
}

// stopAt says whether the interpreter, running cold code, should stop at
// pc: a block is translated there, or is now to be.
func (j *JIT) stopAt(pc uint64) bool {
	page := j.isa.ExecPage(pc)
	if page == nil {
		return false
	}
	hp := j.hostPage(page)
	if pg := j.pages[hp]; pg != nil {
		if b := pg.blocks[uint16(pc&0xfff)]; b != nil {
			return b.n > 0
		}
	}
	key := hp<<12 | pc&0xfff
	j.visits[key]++
	return j.visits[key] >= j.Hot
}

// page returns what is known of page hp, with its blocks compared with its
// contents if they may differ: always those of a page that is not
// protected yet, which translated code stores into without a word. The
// runtime gets the page's hash, to find it good without the JIT the next
// time.
func (j *JIT) page(hp uint64) *wpage {
	pg := j.pages[hp]
	if pg == nil {
		pg = &wpage{was: bytes.Clone(j.pageBytes(hp)), blocks: map[uint16]*wblock{}, checked: j.epoch}
		j.pages[hp] = pg
	} else if pg.checked != j.epoch || pg.stale || !pg.code {
		j.Stats.Compares++
		if now := j.pageBytes(hp); !bytes.Equal(now, pg.was) {
			j.revalidate(pg, hp, now)
		}
		pg.checked, pg.stale = j.epoch, false
	}
	if pg.loose {
		pg.loose = false
		if pg.code {
			j.host.Call("protect", uint32(hp))
		}
	}
	if !pg.hashed {
		if j.pageHashes >= wjPHN*3/4 {
			j.host.Call("phclear")
			for _, p := range j.pages {
				p.hashed = false
			}
			j.pageHashes = 0
		}
		h := PageHash(pg.was)
		j.host.Call("phash", uint32(hp), uint32(h), uint32(h>>32), 1)
		pg.hashed = true
		j.pageHashes++
	}
	return pg
}

// revalidate drops the blocks that the page's new contents change: with
// instructions of many lengths, those that start where something changed or
// before it; and of the blocks of other pages that go on into it, those
// that it changes as far as they go.
func (j *JIT) revalidate(pg *wpage, hp uint64, now []byte) {
	j.Stats.Changed++
	for off, b := range pg.blocks {
		from := int(off)
		to := min(from+max(b.span, 4*b.steps, 4), 4096)
		if j.isa.Align() == 1 && b.n == 0 { // the instructions' lengths vary
			to = 4096
		}
		if !bytes.Equal(now[from:to], pg.was[from:to]) {
			j.drop(pg, hp, uint64(off), b)
		}
	}
	for _, h := range pg.heads {
		head := j.pages[h]
		if head == nil {
			continue
		}
		for off, b := range head.blocks {
			if to := int(off) + b.span - 4096; b.next == int64(hp) && !bytes.Equal(now[:to], pg.was[:to]) {
				j.drop(head, h, uint64(off), b)
			}
		}
	}
	copy(pg.was, now)
	pg.hashed = false
	j.forgetCode()
}

// maxTable is how many functions the table holds before the JIT starts
// again.
const maxTable = 1 << 20

// translate makes the block at pc, of page hp, and those of the page that
// it branches to, as one module.
func (j *JIT) translate(cpu uint32, pg *wpage, hp, pc uint64) {
	defer j.since(j.now(), &j.Stats.TranslateMS)
	// The page after, which the blocks may go on into: looked at when one
	// gets there.
	var after *wpage
	next, looked := int64(-1), false
	more := func() []byte {
		if !looked {
			looked = true
			if h, ok := j.walk(cpu, pc&^0xfff+4096); ok {
				after, next = j.page(h), int64(h)
				j.pair = append(append(j.pair[:0], pg.was...), after.was...)
			}
		}
		if after == nil {
			return nil
		}
		return j.pair
	}
	queue := []uint64{pc & 0xfff}
	var funcs []Func
	var made []*wblock
	onward := false
	for len(queue) > 0 && len(funcs) < 32 {
		off := queue[0]
		queue = queue[1:]
		if pg.blocks[uint16(off)] != nil {
			continue
		}
		began := j.now()
		f, n, targets := j.isa.Translate(pg.was, off, more)
		j.since(began, &j.Stats.BlocksMS)
		b := &wblock{n: n, span: f.Span, next: -1}
		pg.blocks[uint16(off)] = b
		if n == 0 {
			b.steps = j.untranslated(pg.was, off)
			continue
		}
		if int(off)+f.Span > 4096 {
			b.next, onward = next, true
			f = onto(f, hp, uint64(next))
		}
		funcs = append(funcs, f)
		made = append(made, b)
		j.Stats.Insts += uint64(n)
		for _, at := range targets {
			if j.Spec == 2 || j.Spec == 1 && j.visits[hp<<12|at] > 0 {
				queue = append(queue, at)
			}
		}
	}
	if len(funcs) == 0 {
		return
	}
	if j.next+len(funcs) > maxTable || j.hashed+len(funcs) > wjBHN*3/4 {
		// Start again, with what was just made.
		j.Reset()
		j.keep(hp, pg, made)
		if after != nil && next != int64(hp) {
			j.keep(uint64(next), after, made)
		}
	}
	base := j.next
	j.next += len(funcs)
	began := j.now()
	mod := BlockModule(funcs, j.isa.Align())
	j.since(began, &j.Stats.ModuleMS)
	loading := j.now()
	j.host.Load(mod, base, len(funcs))
	j.since(loading, &j.Stats.LoadMS)
	began = j.now()
	defer func() { j.since(began, &j.Stats.PutMS) }()
	j.Stats.Modules++
	j.Stats.Blocks += uint64(len(funcs))
	for k, b := range made {
		b.idx = base + k
	}
	for off, b := range pg.blocks {
		if b.n > 0 && b.idx >= base {
			j.host.Call("bput", bkey(hp, uint64(off)), uint32(b.idx))
			j.hashed++
		}
	}
	if !pg.code {
		pg.code = true
		j.host.Call("protect", uint32(hp))
	}
	if onward {
		if !slices.Contains(after.heads, hp) {
			after.heads = append(after.heads, hp)
		}
		if !after.code {
			after.code = true
			j.host.Call("protect", uint32(next))
		}
	}
}

// keep has page hp known again after Reset, with those of its blocks that
// are not translated and those in made.
func (j *JIT) keep(hp uint64, pg *wpage, made []*wblock) {
	old := pg.blocks
	pg.blocks, pg.heads, pg.code, pg.hashed = map[uint16]*wblock{}, nil, false, false
	for off, b := range old {
		if b.n == 0 || slices.Contains(made, b) {
			pg.blocks[off] = b
		}
	}
	j.pages[hp] = pg
}

// onto has the function of a block that goes on into the page after its
// own, next, check first that the runtime has next as the guest's page
// after the block's, among the pages that code may run from (xput). If
// not, it returns wbPage at once, and leaves hp, the block's page, where
// run leaves the page of a miss: the host looks at the page after
// (onward).
func onto(f Func, hp, next uint64) Func {
	c := new(Code)
	c.Grow(64 + f.Code.Len())
	// The place of the page after among those that code may run from.
	place := func() {
		c.LocalGet(LPage)
		c.I64Const(12)
		c.Op(I64ShrU, I32WrapI64)
		c.I32Const(1)
		c.Op(I32Add)
		c.I32Const(wjXN - 1)
		c.Op(I32And)
		c.I32Const(4)
		c.Op(I32Shl)
	}
	place()
	c.Mem(I64Load, 1, 3, wjX)
	c.LocalGet(LPage)
	c.I64Const(12)
	c.Op(I64ShrU)
	c.I64Const(1)
	c.Op(I64Add, I64Ne)
	place()
	c.Mem(I32Load, 1, 2, wjX+8)
	c.I32Const(int32(next))
	c.Op(I32Ne, I32Or)
	c.If(Void)
	c.I32Const(0)
	c.I32Const(int32(hp))
	c.Mem(I32Store, 1, 2, wjMissHP)
	c.I32Const(wbPage)
	c.Return()
	c.End()
	c.Append(f.Code)
	f.Code = c
	return f
}

// untranslated counts the instructions from offset off of the page that the
// translator does not take, up to 32, for an architecture whose
// instructions are four bytes. For others it is one.
func (j *JIT) untranslated(page []byte, off uint64) int {
	if j.isa.Align() == 1 {
		return 1
	}
	n := 0
	for at := off; at < 4096 && n < 32; at += 4 {
		if n > 0 && j.isa.Takes(page, at) {
			break
		}
		n++
	}
	return n
}

// BlockModule makes a module of blocks' functions, exported as b0, b1, ...: it
// imports the kernel's memory as memory 0, the runtime's as memory 1, the
// table of blocks, and the runtime's fill as function 0. Function 1 is
// the end of the blocks that Chain calls, for a guest whose instructions
// are aligned to align bytes.
func BlockModule(funcs []Func, align uint64) []byte {
	var m Module
	tBlock := m.Type([]byte{I32, I64}, []byte{I32}) // blockType
	tFill := m.Type([]byte{I64, I32, I32}, []byte{I32})
	tChain := m.Type([]byte{I32, I64, I32}, []byte{I32})
	m.ImportMemory("env", "memory", 0)
	m.ImportMemory("env", "jit", Pages)
	m.ImportTable("env", "table", 0)
	m.ImportFunc("rt", "fill", tFill)
	m.Func(tChain, []byte{I32}, chain(align))
	for k, f := range funcs {
		m.Export("b"+strconv.Itoa(k), KindFunc, m.Func(tBlock, f.Locals, f.Code))
	}
	return m.Bytes()
}
