//go:build amd64 || arm64

package x64

import (
	"bytes"
	"fmt"
	"slices"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/adrianliechti/roomette/internal/host"
	"github.com/adrianliechti/roomette/internal/settings"
	x "golang.org/x/arch/x86/x86asm"
)

// The engine translates the guest's x86-64 user code to the host's. On an
// x86-64 host most instructions run as the guest wrote them, with the
// registers that the host has for the guest's; on an AArch64 host each is
// written again for it. Either way every address is looked up in a table of
// the guest's pages first, and what the engine does not translate, the
// interpreter runs one instruction at a time.
//
// It is built like the engine for AArch64 guests (internal/a64): blocks of
// one physical page each, found again wherever a process maps the page; a
// table of the pages that loads and stores reach; a cache of where blocks
// start; and pages that are compared with what their blocks were made from
// when something may have written to them.
//
// What differs between the hosts is in engine_amd64.go and engine_arm64.go:
// the slots of the state, the code that enters and leaves translated code,
// and how a branch is patched.

const (
	tlbBits = 18 // 1 GiB of the guest's pages at once
	tlbSize = 1 << tlbBits
	jcBits  = 20
	jcSize  = 1 << jcBits
	xSize   = 1 << 12

	// maxBlock is the most guest instructions in one block.
	maxBlock = 64
)

// A tlbEntry translates one guest page: an address in it less the tag for
// reads or for writes is where in the page it is, and host is where the page
// starts. A tag is the page's address; an empty one is the address of a page
// that has another entry (emptyTag). How the entries lie in memory is the
// host's (pageTable).
type tlbEntry struct{ rtag, wtag, host uint64 }

// noEntry is entry i of the table while it has no page.
func noEntry(i uint64) tlbEntry { return tlbEntry{rtag: emptyTag(i), wtag: emptyTag(i)} }

// empty reports whether entry i, which is t, has no page.
func (t tlbEntry) empty(i uint64) bool { return t.rtag == emptyTag(i) && t.wtag == emptyTag(i) }

// A jcEntry says where the block of one guest pc starts: neg is the pc
// negated, so that code finds a match by adding and reads no flag for it.
type jcEntry struct{ neg, host uint64 }

// emptyNeg is the neg of an empty entry: no pc with this index adds to zero.
func emptyNeg(i uint64) uint64 {
	if i == 0 {
		return 1 // minus the last address, whose place is not this one
	}
	return 0
}

type state struct {
	slot [nSlots]uint64
	tlb  pageTable
	jc   [jcSize]jcEntry
	ring callRing // where the returns of the calls that translated code made go
	// On an x86-64 host without AVX-512, the low halves of the frame's ZMM0
	// to ZMM15 as they were at a fault of translated code: of the registers
	// that a block had borrowed, they are the guest's (engine.giveBack).
	lent [16][32]byte
}

// A block is the code of one place in a physical page, whatever address the
// guest has it at. Code that needs its own address finds the address of its
// page in slotPage, which everything that enters a block from another page
// sets: entry does, from the pc in hA, and direct is past that.
type block struct {
	off    uint16
	entry  uintptr // 0: its first instruction is not translated
	direct uintptr
	n      int
	steps  int    // without an entry: how many instructions in a row are not
	span   uint16 // the bytes of the page, from where it starts, that it was made from
	// What the block's last instruction has of the page after: the block
	// is good only where the guest has these bytes there.
	tail []byte
	page *page
	// dropped says that the block is no longer one of its page's: what
	// it was made from changed, or the code started again.
	dropped bool
	// plain says that none of the block's accesses are in groups: it is
	// where a block goes on whose group is in two pages (xGroup), and
	// nothing else leads to it.
	plain bool
	// far says that the block is in its page's far.
	far bool
}

// A farBlock is what engine.put takes of a block.
type farBlock struct {
	entry uintptr
	b     *block
	off   uint16
	tail  bool
}

// place is where the block is among its page's.
func (b *block) place() int { return placeOf(b.off, b.plain) }

func placeOf(off uint16, plain bool) int {
	if plain {
		return int(off) + 1<<12
	}
	return int(off)
}

// A page is a physical page that blocks were made from, with the contents it
// had then. It is the Code's: with several CPUs, what each of them made from
// the page.
type page struct {
	mem    []byte
	was    []byte
	blocks []*block
	// far has those that something besides the branches of the page's own
	// code led to, which a jump cache is to have: calls, returns, and
	// jumps from other pages.
	far []farBlock
	// index finds those of far that do not end in the page after, without
	// the code's lock (engine.quick).
	index host.Index[block]
	links []uint64 // the exits whose branches go straight to a block of the page
	// gen counts the times that blocks of the page were dropped: an
	// engine that found them before has to look again.
	gen atomic.Uint64

	tails int     // its blocks that end in the page after
	heads []*page // the pages with a block that ends in this one
}

// A view is what an engine knows of a page that has code. It is tight or
// loose: nothing writes to the page of a tight one without the engine's
// hearing of it. A loose one's page may have other contents than its blocks
// were made from, and nothing leads the engine to its blocks but find,
// which compares, drops the blocks that the difference touches and makes
// the view tight again.
type view struct {
	pg   *page
	gen  uint64   // the page's when the engine last compared it with its blocks
	seen []uint64 // the guest pages that its blocks were found at
	many bool     // more than seen lists

	loose    bool
	writable []uint64 // a loose view: the guest pages with an entry to store through
	led      uint64   // the jump cache's generation that find last put the blocks in
}

func (v *view) note(vpn uint64) {
	if slices.Contains(v.seen, vpn) {
		return
	}
	if len(v.seen) == 8 {
		v.many = true
		return
	}
	v.seen = append(v.seen, vpn)
}

func (pg *page) at(place int) int {
	i, _ := slices.BinarySearchFunc(pg.blocks, place, func(b *block, place int) int { return b.place() - place })
	return i
}

func (pg *page) blockAt(place int) *block {
	if i := pg.at(place); i < len(pg.blocks) && pg.blocks[i].place() == place {
		return pg.blocks[i]
	}
	return nil
}

func (pg *page) block(off uint16) *block { return pg.blockAt(placeOf(off, false)) }

// sift takes the blocks that were dropped out of far.
func (pg *page) sift() {
	n := len(pg.far)
	pg.far = slices.DeleteFunc(pg.far, func(f farBlock) bool { return f.b.dropped })
	if len(pg.far) == n {
		return
	}
	pg.index.Reset()
	for i := range pg.far {
		if f := &pg.far[i]; !f.tail {
			pg.index.Put(f.off, f.b)
		}
	}
}

// lists adds a block to far.
func (pg *page) lists(b *block) {
	b.far = true
	pg.far = append(pg.far, farBlock{b.entry, b, b.off, b.tail != nil})
	if b.tail == nil {
		pg.index.Put(b.off, b)
	}
}

func (pg *page) insert(b *block) { pg.blocks = slices.Insert(pg.blocks, pg.at(b.place()), b) }

func key(mem []byte) uintptr { return uintptr(unsafe.Pointer(&mem[0])) }

const (
	xChain  = iota // continue at pc, and make site branch there
	xJump          // continue at the pc in slotA
	xMiss          // a load or store reached an address that is not in the table
	xBudget        // the budget does not cover the block at pc
	xStep          // the instruction at pc is the interpreter's
	xGroup         // the bytes of a group (groups.go) are not in the table
	xClock         // RDTSC, or with write RDTSCP: Go puts the clock in the registers
	xLink          // continue at the pc in slotA, and fill the link slot in slotAux (linkOff)
)

type exitDesc struct {
	kind   uint8
	span   uint32  // xMiss: what span found of the instruction (spanForm)
	k      int     // instructions of the block retired before the exit
	refund uint64  // instructions charged and not retired
	pc     int64   // from the start of the block's page
	site   uintptr // xChain: the branch to redirect
	stub   uintptr // xChain: where the branch goes while it leads to no block
	resume uintptr // xMiss: the instruction's code; xClock: the next one's
	steps  int     // xStep: instructions for the interpreter; xGroup: of the block given back
	// xStep: the instruction at pc is a SYSCALL, which the engine runs
	// itself (run).
	syscall bool
	size    uint16 // xMiss: of the access; xGroup: of all of them
	write   bool
	align   bool
	apart   bool // xGroup: one that is not the first writes
	// On an AArch64 host: the host's carry flag is the guest's as it is,
	// not inverted as it is kept between blocks.
	carry bool
	// On an x86-64 host: of the guest's flags, valid (fC, fP, ...) are the
	// host's and the others are in slotKeep, where kept says that any are.
	kept  bool
	valid uint8
}

// An xEntry says that guest page vpn is the physical page mem and may be
// run: the mapping was read, and the page's blocks compared with its
// contents, after everything the kernel flushed that covers the page.
type xEntry struct {
	vpn uint64
	mem []byte
}

const noPage = ^uint64(0)

// A usedList has the places of a table that may have an entry, so that
// emptying the table writes only those. A place that is emptied by itself
// stays on the list, and is put on it again when it is filled again: when
// the list has grown to twice what it had after it was last tidied, the
// places that are empty or on it twice leave it. A place is added once it
// has its entry.
type usedList struct {
	at     []uint32
	tidy   int
	tidied int // how many times, for the tests
}

func (u *usedList) add(i uint32, empty func(uint32) bool) {
	u.at = append(u.at, i)
	if len(u.at) > u.tidy {
		u.tidied++
		slices.Sort(u.at)
		u.at = slices.DeleteFunc(slices.Compact(u.at), empty)
		u.tidy = max(2*len(u.at), 64)
	}
}

// reset empties the list, whose table is empty. What the list is tidied at
// stays: a table that is emptied at each switch of address space fills
// again to about as many places, which a list tidied from the start would
// sort again and again.
func (u *usedList) reset() { u.at = u.at[:0] }

type engine struct {
	c *CPU
	// The tables of the address space that runs (spaces.go), nil until
	// the first x86-64 program runs (ready).
	*tables
	snap    []byte // a page as revalidate read it
	tailWas []byte // the tail of the instruction that decodeTail read, as it read it
	// The code that the engine runs, its own or the guest's (Code), and
	// what the engine knows of the pages that its blocks are of.
	*Code
	views map[uintptr]*view
	seen  uint64 // Code.resets when the views and the tables were emptied
	// pending says that the kernel's code ran translated code (CPU.Native)
	// and left the exit that it took to run, with the guest's state in the
	// slots as the exit left it.
	pending bool
	// gate is the CPU's lock on a CPU of several (CPU.SetGate), which
	// CPU.Native takes in machine code.
	gate *host.Gate
	// plain says that the block to find is one without groups.
	plain bool
	// near says that a branch of the page's own code leads to the block
	// to find.
	near bool
	// linking says that the block that translate makes may jump
	// straight to the other blocks of its page.
	linking bool
	// leading is the blocks of a page that lead took for the jump cache,
	// at the guest page leadAt, which find puts there once it has let go
	// of the code's lock (led).
	leading []farBlock
	leadAt  uint64
	// stubsAt is the stubs of the block that place installed last, in
	// their segment, if they lie apart.
	stubsAt []byte
	// Where the code has the budget in the host's stack pointer
	// (Code.faulting): the CPU's region for it, and where the stack
	// pointer is at a budget of none.
	budget     []byte
	budgetBase uintptr
	// following is a page that blocks end in, which the engine is to
	// follow once find lets go of the code's lock (follow).
	following []byte

	bytes []byte
	words []uint32 // an AArch64 host's code, before it is bytes
	insts []tinst
	t     translator // the last block's, for what it allocated

	// The address spaces that ran before, whose tables the engine keeps,
	// and how often code that their tables may lead to changed (unseen).
	kept    [keptSpaces]keptSpace
	changes uint64
	// shuts counts the times that pages lost their entries to store through
	// for another reason than a flush: the kept tables may have some, too.
	shuts uint64
	gens  uint64 // the jump caches' generations so far (forgetCode)

	base, pgd uint64 // the address space that the tables describe
	// The access that the table was last filled in for: which instruction
	// asked, for which place and page, and how often in a row it has
	// asked for that place with a page other than the one before.
	turn struct {
		resume     uintptr
		index, vpn uint64
		n          int
	}
	stats Stats
	timed bool
}

func newEngine(c *CPU) *engine {
	if !hostOK() || settings.Get().Interpret == settings.InterpretX64 {
		return nil
	}
	return &engine{c: c}
}

// ready maps the engine's memory when the first x86-64 program runs: a
// guest that has none pays nothing for the translator. It reports whether
// the host gave the memory.
func (e *engine) ready() bool {
	if e.tables != nil {
		return true
	}
	if e.Code == nil {
		if e.c.code != nil {
			e.Code = e.c.code
		} else {
			e.Code = NewCode(false)
		}
		e.lock()
		e.users++
		e.unlock()
	}
	if !e.Code.ready() || !e.readyBudget() {
		return false
	}
	e.tables = newTables(e.landing, e.linkResolver)
	e.lock()
	e.engines = append(e.engines, e)
	e.readyLinks(e.linkReady)
	e.unlock()
	for i := range e.kept {
		e.kept[i].pgd = noPage
	}
	e.base, e.pgd = noPage, noPage
	e.begin()
	e.lock()
	e.seen = e.resets
	e.unlock()
	e.views = map[uintptr]*view{}
	e.forgetAll()
	return true
}

func (e *engine) close() {
	if e.Code != nil {
		e.Code.close(e)
	}
	if e.budget != nil {
		host.Release(e.budget)
		e.budget = nil
	}
	e.free()
}

// space says which address space the task that runs next has: the tables
// describe one at a time, and the engine keeps those of a few others
// (use).
func (e *engine) space(base, pgd uint64) {
	if !e.ready() {
		return
	}
	switch {
	case e.base != base:
		e.base, e.pgd = base, pgd
		e.forgetAll()
	case e.pgd != pgd:
		e.use(pgd)
	}
}

// Where the register frame has the general registers, the vector registers
// and the opmask registers.
const (
	frameGPR = 0
	frameXMM = 448
	frameK   = 2496
)

// reset forgets every block: of the engine's own code, which no other
// engine runs.
func (e *engine) reset() {
	e.Code.reset()
	e.check()
}

// renew drops all code, if there is any that this engine alone runs.
func (e *engine) renew() {
	if e.tables != nil && !e.c.shared {
		e.reset()
	}
}

// check forgets what the engine knew of the code if it started again since.
func (e *engine) check() {
	if e.tables != nil && e.seen != e.resets {
		e.stats.Resets += e.resets - e.seen
		e.seen = e.resets
		e.views = map[uintptr]*view{}
		e.forgetAll()
	}
}

func ranBit(vpn uint64) (word, bit uint64) {
	h := (vpn ^ vpn>>16) & (1<<16 - 1)
	return h >> 6, 1 << (h & 63)
}

// forgetCode empties what says where code is: the jump cache and the
// executable pages. Only the entries in use are written.
func (e *engine) forgetCode() {
	e.gens++
	e.jcGen = e.gens
	e.leading = e.leading[:0]
	e.st.unring(e.landing)
	e.unlinkSlots()
	for _, i := range e.jcUsed.at {
		e.st.jc[i] = jcEntry{neg: emptyNeg(uint64(i))}
	}
	e.jcUsed.reset()
	for _, i := range e.xUsed.at {
		e.xtab[i] = xEntry{vpn: noPage}
	}
	e.xUsed.reset()
	for _, w := range e.ranUsed {
		e.ran[w] = 0
	}
	e.ranUsed = e.ranUsed[:0]
	for _, w := range e.tailedUsed {
		e.tailed[w] = 0
	}
	e.tailedUsed = e.tailedUsed[:0]
}

// forget empties every table of the mappings of the address space that
// runs: what the engine keeps of others stays, which has no entry to store
// through.
func (e *engine) forget() {
	e.forgetCode()
	e.unstack()
	for _, i := range e.tlbUsed.at {
		e.dropTLB(uint64(i))
	}
	e.tlbUsed.reset()
	if e.c.closed != nil {
		e.c.closed()
	}
}

func (e *engine) dropTLB(i uint64) { e.st.tlb.set(i, noEntry(i)) }

// shutTLB takes from entry i what lets translated code store into its page.
func (e *engine) shutTLB(i uint64) {
	t := e.st.tlb.at(i)
	t.wtag = emptyTag(i)
	e.st.tlb.set(i, t)
}

// flush drops what is known of the mappings in [start, end) of the address
// space that runs, or of every address space if end is 0. Code that ran
// from a flushed page is looked at again before it runs from there again.
func (e *engine) flush(start, end uint64) {
	if e.tables == nil {
		return
	}
	e.stats.Flushes++
	e.unstack()
	first, last := start>>12, (end-1)>>12
	if end == 0 {
		e.stats.FullFlushes++
		e.forgetAll()
		return
	}
	if wideFlush(start, end) {
		e.stats.FullFlushes++
		e.forget()
		return
	}
	in := func(vpn uint64) bool { return vpn-first <= last-first }
	// The table of pages: by the places of the range's pages, or by its
	// entries in use if those are fewer.
	if last-first < 16 || last-first < uint64(len(e.tlbUsed.at)) {
		for vpn := first; vpn <= last; vpn++ {
			i := vpn & (tlbSize - 1)
			if t := e.st.tlb.at(i); t.rtag == vpn<<12 || t.wtag == vpn<<12 {
				e.dropTLB(i)
			}
		}
	} else {
		for _, i := range e.tlbUsed.at {
			if t := e.st.tlb.at(uint64(i)); in(t.rtag>>12) || in(t.wtag>>12) {
				e.dropTLB(uint64(i))
			}
		}
	}
	// The page before the first one may have blocks that end in it.
	if word, bit := ranBit(first - 1); e.tailed[word]&bit != 0 {
		e.unmap(first - 1)
	}
	// What says where code is, if code ran from one of the pages: most
	// ranges that are flushed are data.
	code := false
	for vpn := first; vpn <= last && !code; vpn++ {
		word, bit := ranBit(vpn)
		code = e.ran[word]&bit != 0
	}
	switch {
	case !code:
	case last-first < 16:
		for vpn := first; vpn <= last; vpn++ {
			e.unmap(vpn)
		}
	default:
		e.st.unring(e.landing)
		e.unlinkSlots()
		for _, i := range e.xUsed.at {
			if x := &e.xtab[i]; in(x.vpn) {
				*x = xEntry{vpn: noPage}
			}
		}
		for _, i := range e.jcUsed.at {
			if j := &e.st.jc[i]; j.host != 0 && in(-j.neg>>12) {
				*j = jcEntry{neg: emptyNeg(uint64(i))}
			}
		}
	}
}

// wideFlush reports whether a flush of [start, end) is of so much, more than
// 16 MiB, that it empties the address space's tables.
func wideFlush(start, end uint64) bool { return end <= start || (end-1)>>12-start>>12 >= 1<<12 }

// flushSpace is flush of the address space whose page tables are at pgd,
// in the physical memory at base, which need not be the one that runs. The
// kernel flushes the address space that it is about to run: when it
// switches to one that the engine kept, of each range that changed
// meanwhile, for which the engine takes the address space up already here,
// or of all of it, which the engine forgets.
func (e *engine) flushSpace(base, pgd, start, end uint64) {
	if e.tables == nil {
		return
	}
	if end != 0 && (base != e.base || pgd != e.pgd) {
		i := e.keeps(pgd)
		if i < 0 || base != e.base || wideFlush(start, end) {
			e.stats.Flushes++
			if i >= 0 && base == e.base {
				e.kept[i].pgd = noPage
			}
			return
		}
		e.use(pgd)
	}
	e.flush(start, end)
}

func (e *engine) xput(vpn uint64, mem []byte) {
	i := vpn & (xSize - 1)
	x := &e.xtab[i]
	listed := x.vpn != noPage
	x.vpn, x.mem = vpn, mem
	if !listed {
		e.xUsed.add(uint32(i), func(i uint32) bool { return e.xtab[i].vpn == noPage })
	}
	word, bit := ranBit(vpn)
	if e.ran[word] == 0 {
		e.ranUsed = append(e.ranUsed, uint16(word))
	}
	e.ran[word] |= bit
}

// notePage starts to track a physical page as code. Guest stores must not
// reach it unseen, so no write entry may stay. If another CPU's reach it
// all the same, the view is loose from the start. The page's blocks may be
// of other contents than it has now, if other engines made them before:
// find compares them first.
func (e *engine) notePage(mem []byte) *view {
	// The others first, and then what the page has: they may store
	// into it until they have heard.
	v := &view{}
	v.loose = !e.keep(mem)
	e.shut(mem)
	e.lock()
	v.pg = e.pageOf(mem)
	// Nothing leads to the blocks from here yet, and the mapping is
	// fresh: find compares them before they run.
	v.gen = v.pg.gen.Load()
	e.unlock()
	e.views[key(mem)] = v
	return v
}

// pageOf is the code's page of mem, which it starts to keep if it has none.
// Its caller holds the code's lock.
func (e *engine) pageOf(mem []byte) *page {
	pg := e.pages[key(mem)]
	if pg == nil {
		pg = &page{mem: mem, was: bytes.Clone(mem)}
		e.pages[key(mem)] = pg
	}
	return pg
}

// keep reports whether nothing stores into the page without the engine's
// hearing of it, once whoever else did has heard: whether the page's
// blocks may run as they are, if they are what the page has. It may ask
// the other CPUs, and so is not for under the code's lock.
func (e *engine) keep(mem []byte) bool {
	return e.c.noted == nil || e.c.noted(mem)
}

// linkable says whether a block may jump straight to another one of its
// page: not if the engine may not hear of every store into the page, nor
// while another CPU's translated code stores into it unheard, which would
// take the jump too.
func (e *engine) linkable(v *view) bool {
	return !v.loose && (e.c.open == nil || !e.c.open(v.pg.mem))
}

// shut takes away what lets translated code store into a page without the
// engine's hearing of it.
func (e *engine) shut(mem []byte) {
	if e.tables == nil {
		return // no x86-64 program ran yet (ready)
	}
	host := key(mem)
	e.shuts++
	e.unstack()
	for _, i := range e.tlbUsed.at {
		if uintptr(e.st.tlb.at(uint64(i)).host) == host {
			e.shutTLB(uint64(i))
		}
	}
}

// unseen takes the page out of what says where code is, at every guest page
// that it was found at.
func (e *engine) unseen(v *view) {
	e.changes++ // what the engine keeps of other address spaces may have it too
	if v.many {
		e.forgetCode()
	} else {
		for _, vpn := range v.seen {
			e.unmap(vpn)
		}
	}
	v.seen, v.many = v.seen[:0], false
}

// unlink makes the branches that go straight to a block of the page go to
// the engine again. Its caller holds the code's lock.
func (e *engine) unlink(pg *page) {
	e.unlinkSlots()
	e.stats.Unlinks += uint64(e.unlinkPage(pg))
}

// loosen is for a page whose contents may change, or may have changed,
// without the engine's seeing how: nothing leads to its blocks any more but
// find, on this CPU, nor a branch of another block on any.
func (e *engine) loosen(v *view) {
	if v.loose {
		return
	}
	v.loose = true
	e.stats.Loosened++
	e.lock()
	e.unlink(v.pg)
	e.behead(v.pg)
	e.unlock()
	e.unseen(v)
}

// behead is for a page whose first bytes may change: the blocks of other
// pages that end in it are looked at before they run again. Its caller
// holds the code's lock.
func (e *engine) behead(pg *page) {
	for _, h := range pg.heads {
		e.unlink(h)
		if v := e.views[key(h.mem)]; v != nil {
			e.unseen(v)
		}
	}
}

// depend records that block b ends with tail, the first bytes of the page
// after the block's. That page is tracked like one with blocks of its own:
// a store into it has to be seen. Where else the guest has the block's
// page, another page may follow it, which the block does not end in: no
// engine runs the block there before find looked (tailHolds, lead, probe).
// Its caller holds the code's lock: this engine follows the page after once
// it has let go (follow).
func (e *engine) depend(b *block, tail []byte) {
	// What the block was made from, not what the page has by now.
	b.tail = bytes.Clone(e.tailWas)
	if e.c.covers != nil {
		e.c.covers(tail[:1<<12:1<<12], 0, len(tail))
	}
	b.page.tails++
	if v := e.views[key(b.page.mem)]; v != nil && !e.several {
		// The engine's own code: where else the guest has the page, it
		// looks again before code runs from there, and so a branch may
		// go straight to the block (link).
		e.unseen(v)
	}
	e.head(b.page, tail[:1<<12:1<<12])
}

// head records that blocks of pg end in after, and that the engine is to
// follow that page (follow). Its caller holds the code's lock.
func (e *engine) head(pg *page, after []byte) {
	p := e.pageOf(after)
	if !slices.Contains(p.heads, pg) {
		p.heads = append(p.heads, pg)
	}
	if v := e.views[key(after)]; v == nil || v.loose {
		e.following = after
	}
}

// follow tracks the page that the last find found blocks to end in, as one
// with blocks of its own: the engine hears of each store into it, if
// nothing else stores into it unheard. It is for after find, which holds
// the code's lock while it looks.
func (e *engine) follow() {
	after := e.following
	if after == nil {
		return
	}
	e.following = nil
	v := e.views[key(after)]
	if v == nil {
		v = e.notePage(after)
	}
	if !v.loose || !e.keep(after) {
		return
	}
	e.lock()
	if !bytes.Equal(after, v.pg.was) {
		e.revalidate(v)
	}
	e.unlock()
	e.tighten(v)
}

// checkTails drops the blocks of pg that end in the page after, which the
// guest has at next, unless that page starts with what they were made from.
// It reports whether the blocks that are left may run as they are: not if
// something stores into the page after without the engine's hearing of it.
// Its caller holds the code's lock.
func (e *engine) checkTails(v *view, next uint64) (kept bool) {
	pg := v.pg
	var after []byte
	if next>>47 == 0 {
		after = e.c.mem.UserPage(next, 2)
	}
	blocks := pg.blocks[:0]
	dropped := false
	for _, b := range pg.blocks {
		if b.tail == nil || after != nil && bytes.Equal(after[:len(b.tail)], b.tail) {
			blocks = append(blocks, b)
			continue
		}
		b.dropped = true
		pg.tails--
		e.stats.Drops++
		dropped = true
	}
	if dropped {
		clear(pg.blocks[len(blocks):])
		pg.blocks = blocks
		pg.sift()
		pg.gen.Add(1)
		e.unlink(pg)
		e.unseen(v)
		v.gen = pg.gen.Load()
	}
	if after == nil || pg.tails == 0 {
		return true
	}
	e.head(pg, after)
	w := e.views[key(after)]
	return w != nil && !w.loose
}

// tighten ends what loosen began: the guest stores into the page through
// the engine again.
func (e *engine) tighten(v *view) {
	e.shuts++
	for _, vpn := range v.writable {
		i := vpn & (tlbSize - 1)
		if e.st.tlb.at(i).wtag == vpn<<12 {
			e.shutTLB(i)
		}
	}
	v.writable, v.loose = v.writable[:0], false
	e.unstack()
}

// revalidate is for a page that has other contents than its blocks were
// made from: the blocks that the difference touches go and the others stay.
// Its caller holds the code's lock.
func (e *engine) revalidate(v *view) {
	// Another CPU may store into the page while this looks: what the page
	// has is read once, so that a block which stays is of what the page is
	// then taken to have.
	pg := v.pg
	now := e.snapshot(pg)
	e.stats.Changed++
	e.unlink(pg)
	kept := pg.blocks[:0]
	for _, b := range pg.blocks {
		from := int(b.off)
		to := min(from+int(b.span), 1<<12)
		if bytes.Equal(now[from:to], pg.was[from:to]) {
			kept = append(kept, b)
		} else {
			b.dropped = true
			e.stats.Drops++
		}
	}
	if len(kept) != len(pg.blocks) {
		pg.gen.Add(1)
		pg.sift()
	}
	clear(pg.blocks[len(kept):])
	pg.blocks = kept
	pg.tails = 0
	for _, b := range kept {
		if b.tail != nil {
			pg.tails++
		}
	}
	pg.was, e.snap = now, pg.was
	e.unseen(v)
	v.gen = pg.gen.Load()
	e.behead(pg)
}

// stored is told of a store that did not go through the engine's table: the
// interpreter's.
func (e *engine) stored(mem []byte) bool {
	e.check()
	v := e.views[key(mem)]
	if v != nil {
		e.loosen(v)
	}
	return v != nil
}

// changed is told of stores into a page that did not go through the
// engine, and that are over: another CPU's. It reports whether the engine
// goes on running code from the page as it is, which it does if none of
// its blocks is of bytes that changed, and none of another page's that
// ends in this one. It does not if another engine dropped blocks of the
// page since this one last looked.
func (e *engine) changed(mem []byte) bool {
	e.check()
	v := e.views[key(mem)]
	if v == nil || v.loose {
		return false
	}
	e.lock()
	pg := v.pg
	same := v.gen == pg.gen.Load() && (bytes.Equal(pg.mem, pg.was) || e.refresh(pg))
	e.unlock()
	if !same {
		e.loosen(v)
	}
	return same
}

// recheck is CPU.Recheck.
func (e *engine) recheck() {
	if e.tables == nil {
		return // no x86-64 program ran yet (ready)
	}
	e.check()
	e.changes++ // what the engine keeps of other address spaces, too
	e.forgetCode()
}

// refresh takes what a page has now for what its blocks were made from, if
// none of them is of bytes that changed, and none of another page's that
// ends in this one. It reports whether it did. Its caller holds the code's
// lock.
func (e *engine) refresh(pg *page) bool {
	now := e.snapshot(pg)
	if len(pg.heads) != 0 && !bytes.Equal(now[:16], pg.was[:16]) {
		return false
	}
	for _, b := range pg.blocks {
		from := int(b.off)
		to := min(from+int(b.span), 1<<12)
		if !bytes.Equal(now[from:to], pg.was[from:to]) {
			return false
		}
	}
	pg.was, e.snap = now, pg.was
	return true
}

// snapshot reads a page that another CPU may be storing into: once, and
// again if it was not the same afterwards, so that what it has is of no
// store by halves.
func (e *engine) snapshot(pg *page) []byte {
	for range 4 {
		if e.snap = append(e.snap[:0], pg.mem...); !e.c.shared || bytes.Equal(e.snap, pg.mem) {
			break
		}
	}
	return e.snap
}

// unmap takes guest page vpn out of what says where code is, so that code
// which goes there next is looked at first.
func (e *engine) unmap(vpn uint64) {
	e.st.unring(e.landing)
	e.unlinkSlots()
	if x := &e.xtab[vpn&(xSize-1)]; x.vpn == vpn {
		*x = xEntry{vpn: noPage}
	}
	if vpn == e.leadAt>>12 {
		e.leading = e.leading[:0]
	}
	// Each of the page's places for an instruction has one entry of the
	// jump cache, which 1<<jcSkip of them share.
	for off := uint64(0); off < 1<<12; off += 1 << jcSkip {
		i := jcIndex(vpn<<12 | off)
		if j := &e.st.jc[i]; j.host != 0 && -j.neg>>12 == vpn {
			*j = jcEntry{neg: emptyNeg(i)}
		}
	}
}

// jump records that the block at pc starts at entry.
func (e *engine) jump(pc uint64, entry uintptr) {
	i := jcIndex(pc)
	j := &e.st.jc[i]
	listed := j.host != 0
	j.neg, j.host = -pc, uint64(entry)
	if !listed {
		e.jcUsed.add(uint32(i), func(i uint32) bool { return e.st.jc[i].host == 0 })
	}
}

// decodeAt reads the instruction that starts code, if all of it is in
// code. Decoding is most of what making a block costs, and the CPU
// remembers instructions by their bytes (DecodeBytes): the instruction is
// the caller's until the next one is read.
func (e *engine) decodeAt(code []byte) (*x.Inst, bool) {
	if len(code) == 0 {
		return nil, false
	}
	inst, err := e.c.DecodeBytes(code)
	if err != nil || inst.Op == 0 || inst.Len > len(code) {
		return nil, false
	}
	if IsVEX(inst) && !e.c.VEXEnabled(inst) {
		return nil, false
	}
	for _, p := range inst.Prefix {
		if p == 0 {
			break
		}
		if p&x.PrefixInvalid != 0 {
			return nil, false
		}
	}
	return inst, true
}

// find returns the block that starts at pc, or nil if the interpreter has
// to say what happens there. once says that the block is what its page has
// now, and that nothing may lead to it but find: something stores into the
// page, or into the one that the block ends in, that the engine does not
// hear of.
func (e *engine) find(pc uint64) (b *block, once bool) {
	e.stats.Finds++
	if !e.several && !e.fits() {
		e.reset()
	}
	// fresh says that the mapping is read now, so that the page's blocks
	// have to be compared with its contents before they run.
	vpn := pc >> 12
	var mem []byte
	fresh := true
	if x := &e.xtab[vpn&(xSize-1)]; x.vpn == vpn {
		mem, fresh = x.mem, false
	} else if pc>>47 == 0 {
		mem = e.c.mem.UserPage(pc, 2)
	}
	if mem == nil {
		return nil, false
	}
	v := e.views[key(mem)]
	if v == nil {
		v = e.notePage(mem)
	}
	if e.several && !fresh {
		if b := e.quick(pc, v); b != nil {
			return b, false
		}
	}
	// Whether the view may be tight again, if it is loose: what the
	// owner says of that it may ask the other CPUs, who take the lock.
	keep := !v.loose || e.keep(mem)
	e.lock()
	b, once = e.findIn(pc, v, fresh, keep)
	if b != nil && !b.far && !e.near && !b.plain && b.entry != 0 {
		b.page.lists(b)
	}
	e.unlock()
	e.led()
	e.follow()
	return b, once
}

// quick is find without the code's lock, which the engines of a guest whose
// programs start take turns for: another one may have it for as long as it
// makes a block. It returns a block of the page's far, if this engine may
// run it as it is, or nil if find has to look. Another engine may drop the
// block meanwhile, as it may once find has given up the lock: this one
// hears of the store too.
func (e *engine) quick(pc uint64, v *view) *block {
	if e.near || e.plain || v.loose || v.led != e.jcGen || v.gen != v.pg.gen.Load() {
		return nil
	}
	b := v.pg.index.Get(uint16(pc & 0xfff))
	if b != nil {
		v.note(pc >> 12)
	}
	return b
}

// findIn is find in the view v of the page of pc, under the code's lock.
func (e *engine) findIn(pc uint64, v *view, fresh, keep bool) (b *block, once bool) {
	vpn, pg := pc>>12, v.pg
	// A block is made from what the page was last found to have, so the
	// page is looked at before a new one is made: the kernel may have put
	// the code there, and says so only where it changed code.
	// If only other bytes than those of its blocks changed, that is all.
	place := placeOf(uint16(pc&0xfff), e.plain)
	b = pg.blockAt(place)
	next := pc&^0xfff + 1<<12
	if fresh || v.loose || v.gen != pg.gen.Load() || b == nil && !bytes.Equal(pg.mem, pg.was) && !e.refresh(pg) || b != nil && !e.tailHolds(b, next) {
		e.stats.Compares++
		if v.loose && !keep {
			return e.findLoose(pc, v), true
		}
		// The kernel may have given the page other contents since, or
		// the guest, if the view is loose. Another engine may have
		// dropped blocks that this one found before.
		if !bytes.Equal(pg.mem, pg.was) {
			e.revalidate(v)
		}
		if v.gen != pg.gen.Load() {
			e.unseen(v)
			v.gen = pg.gen.Load()
		}
		if v.loose {
			e.tighten(v)
		}
		if pg.tails > 0 && !e.checkTails(v, next) {
			return e.findLoose(pc, v), true
		}
		// Whatever says from here on that the page's code is at vpn
		// goes when the page's contents may change.
		e.xput(vpn, pg.mem)
		v.note(vpn)
		e.lead(v, pc)
		b = pg.blockAt(place)
	} else if v.led != e.jcGen {
		// The jump cache was emptied since, and the executable pages
		// were not (a switch to an address space that the engine kept).
		e.lead(v, pc)
	}
	if b == nil {
		if !e.roomy() {
			return nil, false
		}
		if e.c.covers != nil {
			// Before it looks whether a CPU stores into the page
			// unheard: one that begins to looks at this afterwards.
			from := int(pc & 0xfff)
			e.c.covers(pg.mem, from, from+1)
		}
		e.linking = e.linkable(v)
		b = e.make(pc, pg)
		// Whoever stored into the page while the block was made did not
		// have to say so.
		if e.c.covers != nil && (!e.current(b) || !e.tailCurrent(b, next)) {
			return e.findLoose(pc, v), true
		}
		if b.tail != nil && !e.tailKept(next) {
			// It ends in a page that something stores into unheard:
			// the next look at this one finds that too.
			v.note(vpn)
			e.unseen(v)
			return b, true
		}
	}
	v.note(vpn)
	if pg.tails > 0 {
		word, bit := ranBit(vpn)
		if e.tailed[word] == 0 {
			e.tailedUsed = append(e.tailedUsed, uint16(word))
		}
		e.tailed[word] |= bit
	}
	return b, false
}

// roomy reports whether a block fits: not if the code is full and has to
// start again, which code that several engines run does only when no CPU
// runs it (Full). Its caller holds the code's lock.
func (e *engine) roomy() bool {
	if !e.several {
		return true
	}
	// A block may take two new segments, even where more is left than
	// the code spares.
	fits := e.fits()
	if !fits || e.room() < e.spare() {
		e.full.Store(true)
	}
	return fits
}

// tailKept reports whether the engine hears of every store into the page
// that the guest has at next, which a block ends in.
func (e *engine) tailKept(next uint64) bool {
	if next>>47 != 0 {
		return false
	}
	after := e.c.mem.UserPage(next, 2)
	if after == nil {
		return false
	}
	v := e.views[key(after)]
	return v != nil && !v.loose
}

// tailHolds reports whether block b may run where the guest has the page
// after its own at next: if it ends in that page, the page starts there
// with what the block was made from, and the engine hears of every store
// into it. Another engine may have made the block since this one last
// looked at the place.
func (e *engine) tailHolds(b *block, next uint64) bool {
	if b.tail == nil {
		return true
	}
	if next>>47 != 0 {
		return false
	}
	after := e.c.mem.UserPage(next, 2)
	if after == nil || !bytes.Equal(after[:len(b.tail)], b.tail) {
		return false
	}
	v := e.views[key(after)]
	return v != nil && !v.loose
}

// lead puts the blocks of the view's page that far code gets to in the jump
// cache, for the guest page of pc: they are good too, but for one that ends in a page after which is not what it was made from. They take
// no place that another block has.
// With several engines it only takes the blocks, and find puts them there
// once it has let go of the code's lock (led): a page has a hundred.
func (e *engine) lead(v *view, pc uint64) {
	v.led = e.jcGen
	if !e.several {
		e.put(v.pg.far, pc&^0xfff)
		return
	}
	e.leading, e.leadAt = append(e.leading[:0], v.pg.far...), pc&^0xfff
}

// led puts the blocks that lead took in the jump cache. Another engine may
// drop some of them first, for bytes of the page that changed: this one
// hears of the store too.
func (e *engine) led() {
	if len(e.leading) > 0 {
		e.put(e.leading, e.leadAt)
		e.leading = e.leading[:0]
	}
}

// put puts blocks in the jump cache for the guest page at.
func (e *engine) put(blocks []farBlock, at uint64) {
	next := at + 1<<12
	for i := range blocks {
		f := &blocks[i]
		pc := at | uint64(f.off)
		if j := &e.st.jc[jcIndex(pc)]; j.host == 0 && (!f.tail || e.tailHolds(f.b, next)) {
			e.jump(pc, f.entry)
		}
	}
}

// findLoose is find for a page that something stores into unheard, or
// whose blocks end in such a page: the block that starts at pc, if it is
// what the guest has there now. Its caller holds the code's lock.
func (e *engine) findLoose(pc uint64, v *view) *block {
	pg := v.pg
	place := placeOf(uint16(pc&0xfff), e.plain)
	for range 2 {
		b := pg.blockAt(place)
		if b == nil {
			if !bytes.Equal(pg.mem, pg.was) {
				e.revalidate(v)
			}
			if !e.roomy() {
				return nil
			}
			e.linking = false
			b = e.make(pc, pg)
		}
		if !e.current(b) {
			e.revalidate(v)
			continue
		}
		if e.tailCurrent(b, pc&^0xfff+1<<12) {
			e.stats.Once++
			return b
		}
		// The page after is another, or has other bytes: the block goes.
		pg.blocks = slices.Delete(pg.blocks, pg.at(place), pg.at(place)+1)
		b.dropped = true
		pg.sift()
		pg.tails--
		pg.gen.Add(1)
		e.stats.Drops++
		e.unlink(pg)
		e.unseen(v)
		v.gen = pg.gen.Load()
	}
	return nil
}

// make translates the block that starts at pc, in page pg. Its caller
// holds the code's lock.
func (e *engine) make(pc uint64, pg *page) *block {
	var began time.Time
	if e.timed {
		began = time.Now()
	}
	b := e.translate(pc, pg)
	e.exits.publish()
	if e.timed {
		e.stats.Translating += time.Since(began)
	}
	if host.PerfMap && b.entry != 0 {
		// The block's path is the last code in its segment.
		name := fmt.Sprintf("x86-64:%#x", pc)
		host.NameCode(b.entry, int(e.codeBase+uintptr(e.pos)-b.entry), name)
		if len(e.stubsAt) != 0 {
			host.NameCode(uintptr(unsafe.Pointer(&e.stubsAt[0])), len(e.stubsAt), name+" stubs")
		}
	}
	if e.c.covers != nil {
		e.c.covers(pg.mem, int(b.off), min(int(b.off)+int(b.span), 1<<12))
	}
	return b
}

// tailCurrent reports whether the page that the guest has at next starts
// with what block b ends in, if the block ends in the page after its own.
func (e *engine) tailCurrent(b *block, next uint64) bool {
	if b.tail == nil {
		return true
	}
	if next>>47 != 0 {
		return false
	}
	after := e.c.mem.UserPage(next, 2)
	return after != nil && bytes.Equal(after[:len(b.tail)], b.tail)
}

// current reports whether the page has, where block b is of, what the
// block was made from.
func (e *engine) current(b *block) bool {
	from, to := int(b.off), min(int(b.off)+int(b.span), 1<<12)
	return bytes.Equal(b.page.mem[from:to], b.page.was[from:to])
}

// decodeBlock reads the instructions of a block from where the page has
// off: as many as the translator takes, to the end of the page, the first
// jump that always goes elsewhere, the start of a block that page pg has
// already, or maxBlock. The last one may end in the page after, which the
// guest has at next. joined says that the block ends where another starts:
// code that runs into a place which something jumped to before goes on in
// the block made then, instead of being translated a second time.
func (e *engine) decodeBlock(mem []byte, off int, next uint64, pg *page) (insts []tinst, joined bool) {
	insts = e.insts[:0]
	for len(insts) < maxBlock {
		if len(insts) > 0 && off < 1<<12 {
			if b := pg.block(uint16(off)); b != nil && b.entry != 0 {
				joined = true
				break
			}
		}
		ti, ok := e.decodeOne(mem[min(off, 1<<12):], off)
		if !ok {
			if ti, ok = e.decodeTail(mem, off, next); !ok {
				break
			}
		}
		if !ti.translatable() {
			break
		}
		insts = append(insts, ti)
		off += ti.inst.Len
		if op := ti.inst.Op; op == x.CALL || op == x.RET || op == x.JMP || ti.tail != nil {
			break
		}
	}
	e.insts = insts
	return insts, joined
}

// decodeTail reads an instruction that starts at off of the page and ends
// in the page that the guest has at next.
func (e *engine) decodeTail(mem []byte, off int, next uint64) (ti tinst, ok bool) {
	if off >= 1<<12 || off <= 1<<12-15 || next>>47 != 0 {
		return ti, false
	}
	after := e.c.mem.UserPage(next, 2)
	if after == nil {
		return ti, false
	}
	code := make([]byte, 0, 30)
	code = append(append(code, mem[off:]...), after[:15]...)
	if ti, ok = e.decodeOne(code, off); !ok || off+ti.inst.Len <= 1<<12 {
		return ti, false
	}
	ti.tail = after[:off+ti.inst.Len-1<<12]
	e.tailWas = append(e.tailWas[:0], code[1<<12-off:][:len(ti.tail)]...)
	return ti, true
}

// ahead counts the instructions from off on that the interpreter runs in a
// row, and says where the last of them ends. The first one counts whatever
// it is.
func (e *engine) ahead(mem []byte, off int) (n, end int) {
	for n, end = 0, off; n < 16 && end < 1<<12; n++ {
		ti, ok := e.decodeOne(mem[end:], end)
		if !ok || n > 0 && ti.translatable() {
			break
		}
		end += ti.inst.Len
	}
	if n == 0 {
		// One that does not decode here, or that the next page has the
		// end of.
		n, end = 1, min(off+15, 1<<12)
	}
	return n, end
}

// native is CPU.Native.
func (e *engine) native() (code, data uintptr) {
	if e.Code == nil || e.Code.native == 0 || e.timed || e.c.shared && e.gate == nil {
		return 0, 0
	}
	return e.Code.native, uintptr(unsafe.Pointer(e))
}

// isSyscall reports whether a page has a SYSCALL at off: 0F 05, without a
// prefix, which is what a block's exit before it finds (exitDesc.syscall).
func isSyscall(mem []byte, off int) bool {
	return off+2 <= len(mem) && mem[off] == 0x0f && mem[off+1] == 0x05
}

// translate makes the block that starts at pc, in page pg: from what the
// page had when it was last looked at, which is what the block is compared
// with later, and not from what it has now. Another CPU of the guest may be
// storing into it.
func (e *engine) translate(pc uint64, pg *page) *block {
	mem := pg.was
	off := int(pc & 0xfff)
	b := &block{off: uint16(off), page: pg, plain: e.plain}
	pg.insert(b)

	insts, joined := e.decodeBlock(mem, off, pc&^0xfff+1<<12, pg)
	if n := len(insts) - 1; b.plain && n > 0 && insts[n].tail != nil {
		// Nothing jumps straight to a block that ends in the next page,
		// nor does a jump cache have one without groups: the engine
		// would have to lead to it each time (link).
		insts = insts[:n]
	}
	for {
		if len(insts) == 0 {
			e.stats.Untranslated++
			var end int
			b.steps, end = e.ahead(mem, off)
			b.span = uint16(end - off)
			return b
		}
		t, ok := e.emit(b, insts, mem, joined)
		if !ok {
			// An instruction that has no translation after all: the
			// block ends before it.
			insts, joined = insts[:t.n], false
			continue
		}
		b.n = t.n
		b.entry = e.place(t)
		b.direct += b.entry
		if last := &insts[len(insts)-1]; last.tail != nil {
			e.depend(b, last.tail)
		}
		e.stats.Blocks++
		e.stats.Insts += uint64(t.n)
		return b
	}
}

// link makes the branch of exit id go straight to the block at its target,
// which is in the page of the branch.
func (e *engine) link(id uint64) {
	d := e.exits.at(id)
	site, resets := d.site, e.seen
	e.plain, e.near = d.kind == xGroup, true
	b, once := e.find(e.pcOf(d))
	e.plain, e.near = false, false
	if b == nil || b.entry == 0 || once || b.plain && b.tail != nil {
		return
	}
	// Another engine may have dropped the block since, or started the
	// code again, or another CPU may store into the page unheard by now.
	e.lock()
	if resets == e.resets && !b.dropped && e.linkable(e.views[key(b.page.mem)]) {
		to := b.direct
		if b.tail != nil && e.several {
			to = e.probe(id, d)
		}
		if to != 0 {
			e.patch(site, to)
			b.page.links = append(b.page.links, id)
			e.stats.Links++
		}
	}
	e.unlock()
}

// probe returns where exit id, of a jump to a block that ends in the page
// after its own, goes in code that several engines run: by way of the jump
// cache (probeStub), or 0 if there is no room. An engine finds the block
// before it runs it where the guest has another page after, and puts it in
// its jump cache only where it may run (tailHolds, lead): a branch straight
// to the block would pass that by, on the other CPUs. Its caller holds the
// code's lock.
func (e *engine) probe(id uint64, d *exitDesc) uintptr {
	if at, ok := e.probes[id]; ok {
		return at
	}
	if !e.roomy() {
		return 0
	}
	at := e.probeStub(d)
	e.exits.publish()
	e.probes[id] = at
	return at
}

// fillGroup is fill for the accesses of a group, whose address is in slotA:
// the first of them reads or writes the page as the exit says.
func (e *engine) fillGroup(d *exitDesc) uintptr {
	if e.spansPages(d) || e.fillPage(e.st.slot[slotA], d.write) == nil {
		return 0
	}
	return d.resume
}

// spansPages reports whether the bytes at the address in slotA that exit d
// is about are in two pages.
func (e *engine) spansPages(d *exitDesc) bool {
	va := e.st.slot[slotA]
	return va>>12 != (va+uint64(d.size)-1)>>12
}

// pcOf is the guest pc of exit d, which the code that is running took.
func (e *engine) pcOf(d *exitDesc) uint64 { return e.st.slot[slotPage] + uint64(d.pc) }

// A storePager is a memory that gives a page to store into without telling
// those who hear of the stores that it sees (mmu.Space).
type storePager interface{ StorePage(va uint64) []byte }

// fill makes the table hold the page that the access of d missed and
// returns where translated code goes on, or 0 if the access is the
// interpreter's to make: it may fault, span two pages (but see span) or be
// misaligned.
func (e *engine) fill(d *exitDesc) uintptr {
	i, va, ok := e.missAt(d)
	if !ok {
		return 0
	}
	vpn := va >> 12
	// An instruction with two addresses starts again after each of them
	// is filled in. If their pages have the same place in the table, each
	// takes it from the other, and the instruction would start again for
	// ever: the third time in a row that one instruction asks for one
	// place, each time for another page than the time before, the
	// interpreter runs it.
	if d.resume == e.turn.resume && i == e.turn.index && vpn != e.turn.vpn {
		if e.turn.n++; e.turn.n >= 2 {
			e.turn.n = 0
			e.stats.Turns++
			return 0
		}
	} else {
		e.turn.resume, e.turn.index, e.turn.n = d.resume, i, 0
	}
	e.turn.vpn = vpn
	if vpn != (va+uint64(d.size)-1)>>12 {
		e.stats.Straddles++
		return 0
	}
	if vpn&(tlbSize-1) != i || d.align && va&(uint64(d.size)-1) != 0 || e.fillPage(va, d.write) == nil {
		return 0
	}
	return d.resume
}

// fillPage puts the page of va in the table, for a store if write, and
// returns its bytes: or nil if translated code may not make the access,
// which is the interpreter's to make then. The page's place in the table
// is that of its number.
func (e *engine) fillPage(va uint64, write bool) []byte {
	if va>>47 != 0 {
		return nil
	}
	vpn := va >> 12
	i := vpn & (tlbSize - 1)
	t := e.st.tlb.at(i)
	// A store is the translated code's to make, later: the engine tells
	// who has to hear of it, as the memory would.
	var mem []byte
	if s, ok := e.c.mem.(storePager); ok && write {
		mem = s.StorePage(va)
	} else if write {
		mem = e.c.mem.UserPage(va, 1)
	} else {
		mem = e.c.mem.UserPage(va, 0)
	}
	if mem == nil {
		return nil
	}
	if write {
		if v := e.views[key(mem)]; v != nil {
			// A first store into translated code: nothing leads to
			// the page's blocks any more. The block that runs is left
			// first if it may be one of them, so that it does not go
			// on as it was.
			if !v.loose {
				e.loosen(v)
				if e.running(v.pg) {
					return nil
				}
			}
			if !slices.Contains(v.writable, vpn) {
				v.writable = append(v.writable, vpn)
			}
		}
		if e.c.foreign != nil && e.c.foreign(mem) {
			return nil
		}
	}
	host, page := uint64(key(mem)), vpn<<12
	t = e.st.tlb.at(i) // whoever heard of the store may have changed it
	listed := !t.empty(i)
	if t.host != host || t.rtag != page {
		t = tlbEntry{rtag: page, wtag: emptyTag(i), host: host}
	}
	if write {
		t.wtag = page
	}
	e.st.tlb.set(i, t)
	if !listed {
		e.tlbUsed.add(uint32(i), func(i uint32) bool { return e.st.tlb.at(uint64(i)).empty(uint64(i)) })
	}
	return mem
}

// running reports whether the block that runs now may have code from page
// pg: it is of that page, or of one whose blocks end in it.
func (e *engine) running(pg *page) bool {
	at := e.st.slot[slotPage]
	e.lock()
	heads := len(pg.heads)
	e.unlock()
	if heads != 0 || at>>47 != 0 {
		return true
	}
	mem := e.c.mem.UserPage(at, 2)
	return mem == nil || key(mem) == key(pg.mem)
}

// usable reports whether translated code may run the task whose frame is r.
func (e *engine) usable(r *registers) bool {
	// Every exception of SSE masked, as translated code runs with, no
	// single stepping, and strings that go forwards.
	return Translatable(e.c.isa) && e.tables != nil && r.compat == 0 && r.mxcsr&0x1f80 == 0x1f80 && r.flags&(0x100|DF) == 0 && hostUsable(r)
}

// run executes guest code from the frame's rip until an instruction is the
// interpreter's, and returns how many it should run before run is called
// again: none if the caller has to look at the budget and at the pending
// interrupts first. It keeps left and the count of retired instructions.
//
// Only Go raises an interrupt, and translated code does not look for one:
// one that is pending when Go goes back to it (after a look for a page or
// for a block) makes its budget none until the next block starts, and the
// block then leaves for the engine.
func (e *engine) run(left *uint64, irq *uint32) (steps uint64) {
	e.check()
	c, st := e.c, e.st
	r := c.r
	given := e.give(*left)
	// The exit that translated code which the kernel's code ran took
	// (CPU.Native) is the first, with the state set up as here.
	took := e.pending
	e.pending = false
	if !took {
		st.slot[slotBudget] = given
		st.slot[slotRegs] = uint64(uintptr(unsafe.Pointer(r)))
		st.slot[slotIRQ] = uint64(uintptr(unsafe.Pointer(&st.slot[slotNone])))
		if irq != nil {
			st.slot[slotIRQ] = uint64(uintptr(unsafe.Pointer(irq)))
		}
		st.slot[slotFS], st.slot[slotGS] = r.fsBase, r.gsBase
		e.load(r)
	}
	pc := r.rip
	var last *exitDesc
	rst := uintptr(unsafe.Pointer(&st.slot[0]))
	steps = 1
	holding, held := false, uint64(0) // the budget without the interrupt
	linking := uint32(0)              // xLink: the slot to fill, plus one
	plain := false                    // xGroup: the block to go on in has no groups
	call := false                     // the exit was to a SYSCALL (exitDesc.syscall)
	hold := func() {
		if !holding && irq != nil && *irq != 0 {
			holding, held = true, st.slot[slotBudget]
			st.slot[slotBudget] = 0
		}
	}
	var began time.Time
	if e.timed {
		began = time.Now()
	}

run:
	for {
		var entry uintptr
		if took {
			// The exit's.
		} else if j := &st.jc[jcIndex(pc)]; !plain && j.host != 0 && -j.neg == pc {
			entry = uintptr(j.host)
			if linking != 0 {
				e.setLink(linking-1, entry)
			}
		} else {
			resets := e.seen
			e.plain, e.near = plain, last != nil && last.kind == xChain
			b, once := e.find(pc)
			e.plain, e.near = false, false
			if resets != e.seen {
				linking = 0 // of the code before
			}
			if b == nil || b.entry == 0 {
				e.stats.Why[0]++
				if b != nil && b.steps > 1 {
					steps = uint64(b.steps)
				}
				break run
			}
			if !once && !plain {
				e.jump(pc, b.entry)
				if linking != 0 {
					e.setLink(linking-1, b.entry)
				}
			}
			entry = b.entry
		}
		if !took {
			linking, plain = 0, false
			st.slot[slotA] = pc
		}
		for {
			if took {
				took = false
			} else {
				st.slot[slotResume] = uint64(entry)
				e.stats.Enters++
				enter(e.entry, rst)
			}
			var d *exitDesc
			if int32(st.slot[slotInfo]) == faultInfo {
				d = e.budgetFault()
			} else {
				d = e.exits.at(st.slot[slotInfo])
			}
			e.keptFlags(d)
			last = d
			if d.kind == xClock {
				now := c.clock()
				r.gpr[0], r.gpr[2] = uint64(uint32(now)), now>>32
				if d.write {
					r.gpr[1] = 0
				}
				entry = d.resume
				hold()
				continue
			}
			if d.kind == xGroup && !d.apart {
				if entry = e.fillGroup(d); entry != 0 {
					st.slot[slotBudget] -= uint64(d.steps)
					e.stats.Fills++
					hold()
					continue
				}
			}
			if d.kind != xMiss {
				switch pc = e.pcOf(d); d.kind {
				case xJump:
					pc = st.slot[slotA]
				case xLink:
					pc, linking = st.slot[slotA], uint32(st.slot[slotLink])+1
				case xChain:
					e.link(st.slot[slotInfo])
					hold()
				case xGroup:
					if !d.apart && !e.spansPages(d) {
						// Its first access faults, or is the
						// interpreter's.
						e.stats.Why[3]++
						break run
					}
					e.link(st.slot[slotInfo])
					hold()
					plain = true
				case xBudget:
					e.stats.Why[1]++
					steps = st.slot[slotBudget]
					if holding || irq != nil && *irq != 0 {
						steps = 0 // an interrupt, and not the budget
					}
					break run
				case xStep:
					e.stats.Why[2]++
					st.slot[slotBudget] += d.refund
					steps = uint64(max(d.steps, 1))
					// A SYSCALL, as the interpreter would run it
					// next, but for an interrupt that came first.
					call = d.syscall && st.slot[slotBudget] != 0 && (irq == nil || atomic.LoadUint32(irq) == 0)
					break run
				}
				break
			}
			e.stats.Misses++
			if entry = e.fill(d); entry == 0 {
				if next, ok := e.span(d); ok {
					// The instruction is done, and its block goes on
					// in one of its own.
					e.stats.Spans++
					st.slot[slotBudget] += d.refund - 1
					pc, last = next, nil
					hold()
					break
				}
				e.stats.Why[3]++
				st.slot[slotBudget] += d.refund
				pc = e.pcOf(d)
				break run
			}
			e.stats.Fills++
			hold()
		}
	}
	st.slot[slotBudget] += held

	if e.timed {
		e.stats.Code += time.Since(began)
	}
	r.rip = pc
	e.save(r, last)
	if call {
		// What step does for it (execute.go).
		st.slot[slotBudget]--
		r.rip += 2
		r.gpr[1], r.gpr[11] = r.rip, r.flags
		c.event, c.detail = syscall, 0
		e.stats.Syscalls++
		steps = 0
	}
	spent := given - st.slot[slotBudget]
	*left -= spent
	c.count += spent
	c.NativeInstructions += spent
	if e.stats.Steps != nil && steps != 0 {
		e.noteStep(pc)
	}
	return steps
}

// noteStep counts the instruction that left translated code, by name and
// by its bytes.
func (e *engine) noteStep(pc uint64) {
	// Not exec: nothing here compares the page's blocks with its contents.
	if pc>>47 != 0 {
		return
	}
	mem := e.c.mem.UserPage(pc, 2)
	if mem == nil {
		return
	}
	name := "page end"
	if inst, err := Decode(mem[pc&0xfff:]); err == nil && inst.Op != 0 && int(pc&0xfff)+inst.Len <= 1<<12 {
		name = fmt.Sprintf("%-24x %v", mem[pc&0xfff:][:inst.Len], inst)
	}
	if len(e.stats.Steps) < 1<<14 {
		e.stats.Steps[name]++
	}
}
