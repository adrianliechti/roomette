//go:build arm64 || amd64

package a64

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/adrianliechti/roomette/internal/host"
)

// fpcrMask is what of the guest's FPCR reaches the host's: the rounding
// mode, flush to zero (FZ, and FZ16 for half precision), default NaN, the
// alternative half precision and FEAT_AFP's FIZ, AH and NEP. No trap is
// ever enabled.
const fpcrMask = 0x07c80007

const (
	tlbBits = 18 // 1 GiB of the guest's pages at once
	tlbSize = 1 << tlbBits
	jcBits  = 18
	jcSize  = 1 << jcBits // sets of two
	xSize   = 1 << 14
)

// maxBlock is the most guest instructions in one block.
const maxBlock = 64

// CodeSize is how much host code an engine keeps by default. When it is
// full the engine forgets every block and starts again. A direct branch
// reaches 128 MiB, which is the limit, and the default: clang's code alone
// fills 96 MiB in one compile, and with 128 its next compile runs what the
// last one translated.
const CodeSize = 128 << 20

// Available reports whether this host lets a process map memory that it can
// write code to and run.
var Available = sync.OnceValue(func() bool {
	if !hostOK() {
		return false
	}
	code, err := host.MapCode(1 << 16)
	if err == nil {
		host.UnmapCode(code)
	}
	return err == nil
})

// Slots of state.pre. Slot s is 8*(32-s) bytes below state.tlb, where
// translated code has its pointer to the state.
const (
	slotBudget   = 31 // instructions left, signed: while code runs, in a register
	slotTPIDR    = 30
	slotInfo     = 13 // which exit was taken
	slotAux      = 21 // the guest pc an exit continues at
	slotHostLR   = 20
	slotRegs     = 19 // host address of the task's struct kw_regs
	slotResume   = 18 // host address the entry stub jumps to
	slotFPCR     = 17 // the host's FPCR while guest code runs
	slotExcl     = 16 // the exclusive monitor: address and size, or all ones
	slotExclWas  = 10 // what the load exclusive read, and for a pair of 16 bytes
	slotExclWas2 = 11 // the second half of it
	slotFlags    = 15 // amd64: the guest's flags as LAHF and SETO leave them; arm64: slotMem8
	slotSpare    = 9  // arm64: where a host register is while a store exclusive needs it
	slotSpare2   = 8
	slotIRQ      = 12 // host address of the pending-interrupt word (or a constant zero)
	slotPage     = 14 // the guest address of the page whose code is running
	slotStub     = 7  // arm64: where the stub of an access through the stack pointer has its words
)

func slotOff(slot int) int64 { return -8 * int64(32-slot) }

// The page that the guest's stack was last found in: its number for loads,
// what the host adds to an address in it, and its number for stores, if
// they may be made there too. Translated code reads the first two or the
// last two with one LDP, from these offsets of state.tlb. noPage is no
// page's number, as in the table of pages: it has bits that none has.
const (
	stackLoads  = -8 * (32 + 3)
	stackStores = -8 * (32 + 2)
)

// ringTop is the offset of state.stack[2] from state.tlb: translated code
// reads and writes it with LDP and STP, and the word after it is junk.
const ringTop = -8 * (32 + 6)

// ringAt returns the places of the ring of calls: 32 of 16 bytes, from a
// multiple of 512, which translated code goes round with the low 9 bits of
// an address.
func (st *state) ringAt() [][2]uint64 {
	skip := (512 - uintptr(unsafe.Pointer(&st.ring[0]))&511) & 511 / 16
	return st.ring[skip:][:32]
}

// unring forgets every call of the ring: a return of the guest to any
// address goes where the jump cache says then, through landing.
func (st *state) unring(landing uintptr) {
	ring := st.ringAt()
	for i := range ring {
		ring[i] = [2]uint64{1, uint64(landing)}
	}
	st.stack[2] = uint64(uintptr(unsafe.Pointer(&ring[0])))
}

// unstack forgets the stack's page: whatever takes an entry out of the
// table of pages, or lets one say less, does.
func (st *state) unstack() {
	st.stack[5], st.stack[6], st.stack[7] = noPage, 0, noPage
}

// A tlbEntry translates the guest page tag for reads and for writes: the
// host address is the guest address plus add. An empty half has tag noPage.
type tlbEntry struct{ rtag, radd, wtag, wadd uint64 }

// noTag says whether tag, in the table entry that guest page vpn has, is
// that of no page: noPage, or the zero of an entry that nothing was put in
// yet, which is a page's tag only in the entry of page 0.
func noTag(tag, vpn uint64) bool {
	return tag == noPage || tag == 0 && vpn&(tlbSize-1) != 0
}

// A jcEntry is a set of the jump cache: where the blocks of two guest pcs
// start, the one found last first.
type jcEntry struct{ pc, host, pc2, host2 uint64 }

// state is what translated code reaches through rSt, which points at tlb.
type state struct {
	// ring is where the returns of the calls that translated code made
	// last are, on an ARM64 host: 32 of them in the part of it that starts
	// at a multiple of 512 (ringAt). See translator.call.
	ring [48][2]uint64
	// stack is the page that the guest's stack was last found in, for
	// translated code on an ARM64 host, which reaches it with LDP and STP:
	// see stackFor. stack[2] is the address of ring's last call.
	stack [8]uint64
	pre   [32]uint64
	tlb   [tlbSize]tlbEntry
	jc    [jcSize]jcEntry
}

// jcIndex is the set of the jump cache for a pc: its low bits as they are,
// so that translated code has the set after two instructions.
func jcIndex(pc uint64) uint64 { return pc >> 2 & (jcSize - 1) }

// noPC is what an empty place in set i of the jump cache has for a pc. No
// block starts at an odd address, and neither value is looked for in the
// set that has it.
func noPC(i uint64) uint64 {
	if i == 0 {
		return 5
	}
	return 1
}

// A set that nothing was put in yet is all zero, which is as good as empty
// in every set but the first: address 0 is looked for there, and so the
// first set is made empty when the engine starts.

func emptySet(i uint64) jcEntry { return jcEntry{pc: noPC(i), pc2: noPC(i)} }

// A block is the code of one place in physical memory, whatever address the
// guest has it at: an address space maps a program anywhere, and another one
// the same program somewhere else. Code that needs its own address finds
// the address of its page in slotPage, which everything that enters a block
// from another page sets.
type blockKey uint64

type block struct {
	key   blockKey // one more for a plain block
	entry uintptr  // 0: its first instruction is not translated
	n     int
	steps int    // without an entry: how many instructions in a row are not
	span  uint16 // the bytes of the page, from where it starts, that it was made from
	page  *page
	// dropped says that the block is no longer one of its page's: what
	// it was made from changed, or the code started again.
	dropped bool
	// far says that the block is in its page's far.
	far bool
}

// A farBlock is what Engine.put takes of a block.
type farBlock struct {
	entry uintptr
	b     *block
	off   uint16
}

// A page is a physical page that blocks were made from, with the contents
// it had then. Its blocks are in the order of where they start. It is the
// Code's: with several CPUs, what each of them made from the page.
type page struct {
	ppn    uint64
	was    []byte
	blocks []*block
	// far has those that something besides the branches of the page's own
	// code led to, which a jump cache is to have: calls, returns, and
	// jumps from other pages.
	far []farBlock
	// index finds those of far without the code's lock (Engine.quick).
	index host.Index[block]
	links []uint64 // the exits whose branches go straight to a block of the page
	// gen counts the times that blocks of the page were dropped: an
	// engine that found them before has to look again.
	gen atomic.Uint64
}

// A view is what an engine knows of a page that has code.
//
// A view is tight or loose. Nothing writes to the page of a tight one
// without the engine's hearing of it, and the page's blocks run as they
// are. A loose one's page may have other contents than its blocks were made
// from: the guest stored into it, and may go on doing so without being
// stopped, or said that it has new code there. Nothing leads the engine to
// a loose page's blocks but find, which compares, drops the blocks that the
// difference touches and makes the view tight again. So a guest that writes
// code next to code that it runs, as one that compiles while it runs does
// all the time, loses the translations of what it changed and of nothing
// else.
type view struct {
	pg  *page
	gen uint64 // the page's gen when the engine last compared it with its blocks
	// The guest pages that the page's blocks were found at: where the
	// jump cache and xtab may still have them. With many, more than are
	// listed.
	seen []uint64
	many bool

	loose    bool
	writable []uint64 // a loose view: the guest pages with an entry to store through
	led      uint64   // the jump cache's generation that find last put the blocks in
}

// note records that the page's blocks are known at guest page vpn.
func (v *view) note(vpn uint64) {
	for _, w := range v.seen {
		if w == vpn {
			return
		}
	}
	if len(v.seen) == 8 {
		v.many = true
		return
	}
	v.seen = append(v.seen, vpn)
}

// at returns where in blocks the block that starts at offset off is, or
// would be.
func (pg *page) at(off uint64) int {
	i, j := 0, len(pg.blocks)
	for i < j {
		if h := (i + j) / 2; uint64(pg.blocks[h].key)&0xfff < off {
			i = h + 1
		} else {
			j = h
		}
	}
	return i
}

// block returns the block that starts at offset off of the page, or nil: for
// an offset plus one, the plain one there (lookup.go).
func (pg *page) block(off uint64) *block {
	if i := pg.at(off); i < len(pg.blocks) && uint64(pg.blocks[i].key)&0xfff == off {
		return pg.blocks[i]
	}
	return nil
}

func (pg *page) insert(b *block) {
	i := pg.at(uint64(b.key) & 0xfff)
	pg.blocks = append(pg.blocks, nil)
	copy(pg.blocks[i+1:], pg.blocks[i:])
	pg.blocks[i] = b
}

// An xEntry says that guest page vpn is physical page ppn and may be run:
// the mapping was read, and the page's blocks compared with its contents,
// after everything the kernel flushed that covers the page.
type xEntry struct{ vpn, ppn uint64 }

const (
	xGoto   = iota // continue at pc
	xChain         // continue at pc, and make site branch there
	xJump          // continue at the pc in slotAux
	xMiss          // the instruction at pc reached an address not in the table
	xBudget        // the budget does not cover the block at pc
	xStep          // the instruction at pc is the reference's
	xEvent         // the kernel gets event inst, with pc as the guest's
	xICache        // the guest invalidated the instruction cache at the address in slotAux; continue at pc
	xClock         // the instruction at pc reads the counter: into its register, and on at resume
	xLookup        // the instruction at pc looked up a page for others too, which is not in the table
)

type exitDesc struct {
	kind   uint8
	k      int    // instructions of the block retired before the exit
	refund uint64 // instructions charged and not retired
	pc     uint64 // from the start of the block's page
	inst   uint32
	site   uintptr // xChain: the branch to redirect
	stub   uintptr // xChain: where the branch goes while it leads to no block
	resume uintptr // xMiss: the instruction's code; xClock: that of what follows it
	after  uintptr // xMiss: the code of what follows it
	steps  int     // xStep: instructions for the reference, if more than one
	// xLookup: the bytes looked up, from the instruction's own, and
	// whether the page has to take stores.
	from, to int32
	write    bool
	plain    bool // xChain: continue in the block without shared lookups
}

// Stats counts what the engine did.
type Stats struct {
	Blocks, Insts, Words uint64 // translated
	Untranslated         uint64 // blocks whose first instruction is the reference's
	Enters, Events       uint64
	Native               uint64 // runs as far as an event that the kernel's code made itself (Native)
	Faults, Slices       uint64 // page faults and ends of a time slice that went to the kernel without the reference
	Misses, Fills        uint64
	Straddles            uint64
	Links                uint64
	Resets, Drops        uint64 // Drops: blocks whose code the guest changed
	Loosened, Changed    uint64 // pages that may have changed, and that had
	Once                 uint64 // blocks that ran after a look at a page which others stored into
	Unlinks              uint64
	Steps                map[uint32]uint64 // by instruction class, if not nil
	Why                  [4]uint64         // returns to the reference: not translated, budget, misaligned, page not filled
	Flushes, FullFlushes uint64
	CodeFlushes          uint64 // flushes of pages that code may have run from
	Switches, Kept       uint64 // switches to another address space, and of them those to one whose entries were kept
	Trims                uint64 // times the tables' memory went back to the host (Trim)
	Finds, Sums          uint64
	// Entries of the jump cache and of the page table that made room for
	// another while they were still good.
	JumpEvictions, PageEvictions uint64
	// With Timed: how long translated code ran, how long Run took
	// besides, and how much of that went into making blocks.
	Code, Host, Translating time.Duration
	// StepWords counts the same by instruction without its first two
	// register fields, if the map is not nil.
	StepWords map[uint32]uint64
	// Registers counts, with StepWords, how often translated code names
	// each general register of the guest.
	Registers [31]uint64
}

// An Engine runs the user code of one guest CPU.
type Engine struct {
	pageTables
	ramBase uintptr
	snap    []byte // a page as revalidate read it
	// The tables of the address space that runs (spaces.go).
	*tables
	// The code that the engine runs, its own or the guest's (Code), and
	// what the engine knows of the pages that its blocks are of.
	*Code
	views map[uint64]*view
	seen  uint64 // Code.resets when the views and the tables were emptied
	// pending says that the kernel's code ran translated code itself
	// (Native), which stopped at an exit that Run is to take: near the
	// start, where a store of a byte reaches it.
	pending bool
	// gate is the CPU's lock on a CPU of several (SetGate), which Native
	// takes in machine code.
	gate *host.Gate
	hostState
	isa uint64 // the guest's features, as Interpreter.SetISA left them
	// near says that a branch of the page's own code leads to the block
	// to find.
	near bool
	// clock is what CNTVCT_EL0 reads: the interpreter's (SetClock).
	clock func() uint64
	// plain says that the block to find is the one without shared lookups.
	plain bool
	// linking says that the block that translate makes may branch
	// straight to the other blocks of its page.
	linking bool
	// leading is the blocks of a page that lead took for the jump cache,
	// at the guest page leadAt, which find puts there once it has let go
	// of the code's lock (led).
	leading []farBlock
	leadAt  uint64

	// The address spaces that ran before, whose tables the engine keeps,
	// and how often code that their tables may lead to changed (unseen).
	kept    [keptSpaces]keptSpace
	changes uint64
	gens    uint64   // the jump caches' generations so far (forgetCode)
	memos   [64]memo // of accesses that left translated code

	// fault is the page fault that fill found the access of an exit to
	// be, if faulted is set: the kernel gets it as the reference would
	// report it, without the reference's running the instruction.
	faulted     bool
	faultAccess uint32
	faultAddr   uint64

	// foreign reports whether another translator has code from a page:
	// a store to it is the interpreter's to make.
	foreign func(page []byte) bool
	// noted hears of each page that the engine would keep code from as
	// it is, said of each that the guest says has new code, and closed
	// that no entry to store through is left (Watch).
	noted  func(page []byte) bool
	said   func(page []byte, off uint64)
	closed func()
	// covers hears of the bytes of a page that a block was made from
	// (Covers).
	covers func(page []byte, from, to int)
	// open reports whether another CPU's translated code may store into
	// a page without this one's hearing of it (Linkable).
	open func(page []byte) bool
	// shared says that other CPUs of the guest run on its memory at the
	// same time (Share).
	shared bool

	Stats Stats
	Timed bool // measure the durations of Stats, which itself takes time
}

// New makes an engine for a guest whose memory is ram, with room for
// codeSize bytes of host code of its own.
func New(ram []byte, codeSize int) (*Engine, error) {
	if len(ram) == 0 {
		return nil, errors.New("a64: no guest memory")
	}
	code, err := NewCode(codeSize, false)
	if err != nil {
		return nil, err
	}
	return NewWith(ram, code), nil
}

// NewWith makes an engine for a guest whose memory is ram, which runs code
// that it may share with the engines of the guest's other CPUs.
func NewWith(ram []byte, code *Code) *Engine {
	e := &Engine{pageTables: pageTables{RAM: ram}, ramBase: uintptr(unsafe.Pointer(&ram[0])), tables: newTables(code.landing), Code: code}
	e.shared = shareAll
	e.PGD, e.st.pre[slotExcl] = noPage, noPage
	e.isa = SupportedISA
	for i := range e.kept {
		e.kept[i].pgd = noPage
	}
	code.lock()
	code.users++
	e.seen = code.resets
	code.unlock()
	e.views = map[uint64]*view{}
	e.forgetAll()
	return e
}

// Close gives up the engine's code, which the last engine of a Code unmaps,
// and its tables.
func (e *Engine) Close() {
	e.Code.close()
	e.tables.free()
	for i := range e.kept {
		if t := e.kept[i].t; t != nil {
			t.free()
		}
	}
}

// reset forgets every block: of the engine's own code, which no other
// engine runs.
func (e *Engine) reset() {
	e.Code.reset()
	e.check()
}

// setISA gives the engine's guest the features isa. Code of the engine's
// own starts again for them, and so does code of several engines that has
// no blocks yet: one that has blocks for other features does not run them
// for this guest (Run).
func (e *Engine) setISA(isa uint64) {
	e.isa = isa
	if !e.several {
		e.Code.isa.Store(isa)
		e.reset()
		return
	}
	e.lock()
	if e.pos == e.stubs {
		e.Code.isa.Store(isa)
	}
	e.unlock()
	e.forgetAll()
}

// check forgets what the engine knew of the code if it started again since.
func (e *Engine) check() {
	if e.seen != e.resets {
		e.Stats.Resets += e.resets - e.seen
		e.seen = e.resets
		e.views = map[uint64]*view{}
		e.forgetAll()
	}
}

// ran is a set of guest pages, by a hash of their number: a page that code
// ran from since the tables were last emptied is in it, so one that is not
// has nothing in xtab, in the jump cache or in the ring of calls.
func ranBit(vpn uint64) (word, bit uint64) {
	h := (vpn ^ vpn>>16) & (1<<16 - 1)
	return h >> 6, 1 << (h & 63)
}

func (e *Engine) markRan(vpn uint64) {
	word, bit := ranBit(vpn)
	if e.ran[word] == 0 {
		e.ranUsed = append(e.ranUsed, uint16(word))
	}
	e.ran[word] |= bit
}

// A usedList has the places of a table that may have an entry, so that
// emptying the table writes only those. A place that is emptied by itself
// stays on the list, and is put on it again when it is filled again: when
// the list has grown to twice what it had after it was last tidied, the
// places that are empty or on it twice leave it.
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

// Whether a place of the table of pages, of the executable pages or of
// the jump cache is empty, for usedList.
func (e *Engine) tlbEmpty(i uint32) bool {
	t := &e.st.tlb[i]
	return noTag(t.rtag, uint64(i)) && noTag(t.wtag, uint64(i))
}
func (e *Engine) xEmpty(i uint32) bool  { return e.xtab[i].vpn == noPage }
func (e *Engine) jcEmpty(i uint32) bool { j := &e.st.jc[i]; return j.host == 0 && j.host2 == 0 }

// forgetCode empties what says where code is: the jump cache and the
// executable pages. Most of the time few entries are in use, and only those
// are written.
func (e *Engine) forgetCode() {
	e.st.unring(e.Code.landing)
	e.gens++
	e.jcGen = e.gens
	e.leading = e.leading[:0]
	for _, i := range e.jcUsed.at {
		e.st.jc[i] = emptySet(uint64(i))
	}
	e.jcUsed.reset()
	for _, i := range e.xUsed.at {
		e.xtab[i].vpn = noPage
	}
	e.xUsed.reset()
	for _, w := range e.ranUsed {
		e.ran[w] = 0
	}
	e.ranUsed = e.ranUsed[:0]
}

// forget empties every table of the mappings of the address space that
// runs: what the engine keeps of others stays, which has no entry to store
// through. Only the entries in use are written, so that a large table costs
// a small address space nothing.
func (e *Engine) forget() {
	e.forgetCode()
	e.st.unstack()
	for _, i := range e.tlbUsed.at {
		e.st.tlb[i] = tlbEntry{rtag: noPage, wtag: noPage}
	}
	e.tlbUsed.reset()
	if e.closed != nil {
		e.closed()
	}
}

// SetPGD switches to the address space whose page tables are at pgd, and
// forgets everything it knew of every address space.
func (e *Engine) SetPGD(pgd uint64) {
	e.Stats.FullFlushes++
	e.forgetAll()
	e.PGD = pgd
}

// Flush drops what is known of the mappings in [start, end) of the address
// space that runs, or of every address space if end is 0. Code that ran
// from a flushed page is looked at again before it runs from there again,
// which is also all that the reference promises: a flush of a page is how
// the kernel says that it changed the code in it.
func (e *Engine) Flush(start, end uint64) {
	e.Stats.Flushes++
	first, last := start>>12, (end-1)>>12
	if end == 0 {
		e.Stats.FullFlushes++
		e.forgetAll()
		return
	}
	if wideFlush(start, end) {
		e.Stats.FullFlushes++
		e.forget()
		return
	}
	in := func(vpn uint64) bool { return vpn-first <= last-first }
	e.st.unstack()
	// The table of pages: by the places of the range's pages, or by its
	// entries in use if those are fewer.
	if last-first < 16 || last-first < uint64(len(e.tlbUsed.at)) {
		for vpn := first; vpn <= last; vpn++ {
			if t := &e.st.tlb[vpn&(tlbSize-1)]; t.rtag == vpn || t.wtag == vpn {
				*t = tlbEntry{rtag: noPage, wtag: noPage}
			}
		}
	} else {
		for _, i := range e.tlbUsed.at {
			if t := &e.st.tlb[i]; in(t.rtag) || in(t.wtag) {
				*t = tlbEntry{rtag: noPage, wtag: noPage}
			}
		}
	}
	// What says where code is, if code ran from one of the pages: most
	// ranges that are flushed are data.
	code := false
	for vpn := first; vpn <= last && !code; vpn++ {
		word, bit := ranBit(vpn)
		code = e.ran[word]&bit != 0
	}
	if !code {
		return
	}
	e.Stats.CodeFlushes++
	e.st.unring(e.Code.landing)
	if last-first < 16 {
		for vpn := first; vpn <= last; vpn++ {
			e.unmap(vpn)
		}
		return
	}
	for _, i := range e.xUsed.at {
		if x := &e.xtab[i]; in(x.vpn) {
			x.vpn = noPage
		}
	}
	for _, i := range e.jcUsed.at {
		j, none := &e.st.jc[i], noPC(uint64(i))
		if j.host2 != 0 && in(j.pc2>>12) {
			j.pc2, j.host2 = none, 0
		}
		if j.host != 0 && in(j.pc>>12) {
			j.pc, j.host, j.pc2, j.host2 = j.pc2, j.host2, none, 0
		}
	}
}

// wideFlush reports whether a flush of [start, end) is of so much, more than
// 16 MiB, that it empties the address space's tables.
func wideFlush(start, end uint64) bool { return end <= start || (end-1)>>12-start>>12 >= 1<<12 }

// FlushSpace is Flush of the address space whose page tables are at pgd,
// which need not be the one that runs. The kernel flushes the address space
// that it is about to run: when it switches to one that the engine kept, of
// each range that changed meanwhile, for which the engine takes the address
// space up already here, or of all of it, which the engine forgets.
func (e *Engine) FlushSpace(pgd, start, end uint64) {
	if end != 0 && pgd != e.PGD {
		i := e.keeps(pgd)
		if i < 0 || wideFlush(start, end) {
			e.Stats.Flushes++
			if i >= 0 {
				e.kept[i].pgd = noPage
			}
			return
		}
		e.use(pgd)
	}
	e.Flush(start, end)
}

// xput records that guest page vpn is physical page ppn and may be run.
func (e *Engine) xput(vpn, ppn uint64) {
	i := vpn & (xSize - 1)
	x := &e.xtab[i]
	listed := x.vpn != noPage
	x.vpn, x.ppn = vpn, ppn
	if !listed {
		e.xUsed.add(uint32(i), e.xEmpty)
	}
	e.markRan(vpn)
}

// notePage starts to track a physical page as code. Guest stores must not
// reach it unseen, so no write entry may stay. If another CPU's reach it
// all the same, the view is loose from the start. The page's blocks may be
// of other contents than it has now, if other engines made them before:
// find compares them first.
func (e *Engine) notePage(ppn uint64) *view {
	// The others first, and then what the page has: they may store
	// into it until they have heard.
	v := &view{}
	v.loose = !e.keep(ppn)
	at := uint64(e.ramBase) + e.PhysBase + ppn<<12 // where the host has it
	e.shut(at)
	e.lock()
	pg := e.pages[ppn]
	if pg == nil {
		pg = &page{ppn: ppn, was: bytes.Clone(e.PageBytes(ppn))}
		e.pages[ppn] = pg
	}
	// Nothing leads to the blocks from here yet, and the mapping is
	// fresh: find compares them before they run.
	v.gen = pg.gen.Load()
	e.unlock()
	v.pg = pg
	e.views[ppn] = v
	return v
}

// keep reports whether nothing stores into the page without the engine's
// hearing of it, once whoever else did has heard: whether the page's
// blocks may run as they are, if they are what the page has. It may ask
// the other CPUs, and so is not for under the code's lock.
func (e *Engine) keep(ppn uint64) bool {
	return e.noted == nil || e.noted(e.PageBytes(ppn))
}

// linkable says whether a block may branch straight to another one of its
// page: not if the engine may not hear of every store into the page, nor
// while another CPU's translated code stores into it unheard, which would
// take the branch too.
func (e *Engine) linkable(v *view) bool {
	return !v.loose && (e.open == nil || !e.open(e.PageBytes(v.pg.ppn)))
}

// shut takes away the entries that let translated code store into the page
// which the host has at an address.
func (e *Engine) shut(at uint64) {
	e.st.unstack()
	for _, i := range e.tlbUsed.at {
		if t := &e.st.tlb[i]; t.wtag != noPage && t.wadd != 0 && t.wtag<<12+t.wadd == at {
			t.wtag = noPage
		}
	}
}

// A guest with several CPUs has an engine for each, and a page that one of
// them keeps code from takes no store of another's translated code that
// the one does not hear of. Watch, Stored and Shut are what the engines'
// owner connects them with, besides the function that SetForeign names.
// The owner calls Stored and Shut between two blocks of the guest's code,
// and never while the engine is in one of the functions that it named.

// Share says that other CPUs of the guest run on its memory while this
// engine's code does: the guest's atomic instructions are then translated
// to the host's, and what orders the guest's accesses to what orders the
// host's. It is for an engine without blocks yet, and so are the others
// of its Code.
func (e *Engine) Share() { e.shared = true }

// Watch names the function that hears of each page which the engine would
// keep code from as it is, and reports whether it may: if not, something
// stores into the page that the engine does not hear of, and the engine
// compares each block with the page before each time that it runs the
// block; the function that hears of each place in a page where the guest
// says there is new code (IC IVAU), which is for all of the guest's CPUs;
// and the one that hears when the engine has no entry left to store
// through.
func (e *Engine) Watch(noted func(page []byte) bool, said func(page []byte, off uint64), closed func()) {
	e.noted, e.said, e.closed = noted, said, closed
}

// Covers names the function that hears of the bytes of a page which the
// engine made a block from, before the block runs: whoever stores into the
// page says so only if it changed such bytes.
func (e *Engine) Covers(f func(page []byte, from, to int)) { e.covers = f }

// SetForeign names the function that hears of each page which translated
// code is about to get an entry to store through, and reports whether the
// store is the interpreter's to make instead.
func (e *Engine) SetForeign(f func(page []byte) bool) { e.foreign = f }

// viewOf is the engine's view of the page that the host has at page, or
// nil.
func (e *Engine) viewOf(page []byte) *view {
	at := uint64(uintptr(unsafe.Pointer(&page[0])) - e.ramBase)
	if at < e.PhysBase {
		return nil
	}
	return e.views[(at-e.PhysBase)>>12]
}

// stored is Stored for the interpreter's own store into the page ppn.
func (e *Engine) stored(ppn uint64) {
	e.check()
	if v := e.views[ppn]; v != nil {
		e.loosen(v)
	}
}

// Stored tells the engine of a store into a page that did not go through
// it, and reports whether it has code from that page.
func (e *Engine) Stored(page []byte) bool {
	e.check()
	v := e.viewOf(page)
	if v != nil {
		e.loosen(v)
	}
	return v != nil
}

// Changed tells the engine of stores into a page that did not go through
// it, and that are over: another CPU's, which did not happen to code that
// the engine was in the middle of. It reports whether the engine goes on
// running code from the page as it is. It does if none of its blocks is of
// bytes that changed: whoever writes new code beside code that others run
// costs them a look. If one is, nothing leads to the page's blocks any more
// until the page is looked at again (find). Nor does anything if another
// engine dropped blocks of the page since this one last looked.
func (e *Engine) Changed(page []byte) bool {
	e.check()
	v := e.viewOf(page)
	if v == nil || v.loose {
		return false
	}
	e.lock()
	pg := v.pg
	now := e.PageBytes(pg.ppn)
	same := v.gen == pg.gen.Load() && (bytes.Equal(now, pg.was) || e.refresh(pg, now))
	e.unlock()
	if !same {
		e.loosen(v)
	}
	return same
}

// Recheck tells the engine that something may have stored into any page
// without its hearing of it, and that this is over: the guest's programs
// that ran without translation. The engine compares each page of code with
// what its blocks were made from before it runs from there again.
func (e *Engine) Recheck() {
	e.check()
	e.changes++ // what the engine keeps of other address spaces, too
	e.forgetCode()
}

// Linkable names the function that reports whether another CPU's
// translated code may store into a page without this engine's hearing of
// it. With code that several engines run, a branch of a block goes straight
// to another block of its page only while none does: the CPUs that do take
// the same branches. One that begins to says so first (Opened).
func (e *Engine) Linkable(open func(page []byte) bool) { e.open = open }

// Opened tells the engine's code that the CPU's translated code is about
// to store into a page without the others' hearing of it: branches that go
// straight to a block of the page go to the engines again.
func (e *Engine) Opened(page []byte) {
	at := uint64(uintptr(unsafe.Pointer(&page[0])) - e.ramBase)
	if at < e.PhysBase {
		return
	}
	e.lock()
	if pg := e.pages[(at-e.PhysBase)>>12]; pg != nil {
		e.unlink(pg)
	}
	e.unlock()
}

// refresh takes what a page has now for what its blocks were made from, if
// none of them is of bytes that changed, and reports whether it did.
func (e *Engine) refresh(pg *page, now []byte) bool {
	now = e.snapshot(now)
	for _, b := range pg.blocks {
		from := uint64(b.key) & 0xffc
		to := min(from+uint64(b.span), 1<<12)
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
func (e *Engine) snapshot(now []byte) []byte {
	for range 4 {
		if e.snap = append(e.snap[:0], now...); !e.shared || bytes.Equal(e.snap, now) {
			break
		}
	}
	return e.snap
}

// Shut makes the engine's translated code store into a page through the
// engine again: another engine starts to keep code from it.
func (e *Engine) Shut(page []byte) { e.shut(uint64(uintptr(unsafe.Pointer(&page[0])))) }

// unseen takes the page out of what says where code is, at every guest
// page that it was found at. What the engine keeps of other address spaces
// may have it too, and is not taken up again (changes).
func (e *Engine) unseen(v *view) {
	e.changes++
	if v.many {
		e.forgetCode()
	} else {
		e.st.unring(e.Code.landing)
		for _, vpn := range v.seen {
			e.unmap(vpn)
		}
	}
	v.seen, v.many = v.seen[:0], false
}

// unlink makes the branches that go straight to a block of the page go to
// the engine again. Its caller holds the code's lock.
func (e *Engine) unlink(pg *page) {
	for _, id := range pg.links {
		d := e.exits.at(id)
		e.patch(d.site, d.stub)
		e.Stats.Unlinks++
	}
	pg.links = pg.links[:0]
}

// loosen is for a page whose contents may change, or may have changed,
// without the engine's seeing how: nothing leads to its blocks any more but
// find, on this CPU, nor a branch of another block on any.
func (e *Engine) loosen(v *view) {
	if v.loose {
		return
	}
	v.loose = true
	e.Stats.Loosened++
	e.lock()
	e.unlink(v.pg)
	e.unlock()
	e.unseen(v)
}

// tighten ends what loosen began: the guest stores into the page through
// the engine again.
func (e *Engine) tighten(v *view) {
	e.st.unstack()
	for _, vpn := range v.writable {
		if t := &e.st.tlb[vpn&(tlbSize-1)]; t.wtag == vpn {
			t.wtag = noPage
		}
	}
	v.writable, v.loose = v.writable[:0], false
}

// revalidate is for a page that has other contents, now, than its blocks
// were made from: the blocks that the difference touches go and the others
// stay. Its caller holds the code's lock.
func (e *Engine) revalidate(v *view, now []byte) {
	// Another CPU may store into the page while this looks: what the page
	// has is read once, so that a block which stays is of what the page is
	// then taken to have.
	pg := v.pg
	now = e.snapshot(now)
	e.Stats.Changed++
	e.unlink(pg)
	kept := pg.blocks[:0]
	for _, b := range pg.blocks {
		from := uint64(b.key) & 0xffc
		to := min(from+uint64(b.span), 1<<12)
		if bytes.Equal(now[from:to], pg.was[from:to]) {
			kept = append(kept, b)
		} else {
			b.dropped = true
			e.Stats.Drops++
		}
	}
	if len(kept) != len(pg.blocks) {
		pg.far = slices.DeleteFunc(pg.far, func(f farBlock) bool { return f.b.dropped })
		pg.index.Reset()
		for i := range pg.far {
			pg.index.Put(pg.far[i].off, pg.far[i].b)
		}
		pg.gen.Add(1)
	}
	clear(pg.blocks[len(kept):])
	pg.blocks = kept
	pg.was, e.snap = now, pg.was
	e.unseen(v)
	v.gen = pg.gen.Load()
}

// icache is IC IVAU of va: the guest says that there is new code at va,
// which need not have got there by a store that came by here. The kernel
// may have written it, and counts on the guest to say so.
func (e *Engine) icache(va uint64) {
	if ppn, ok := e.Walk(va, pteV|pteU); ok {
		if v := e.views[ppn]; v != nil {
			e.loosen(v)
		}
		if e.said != nil {
			e.said(e.PageBytes(ppn), va&0xfff)
		}
	}
}

// extent sets the part of its page that block b was made from: its n
// translated instructions and the ahead after them that it leaves to the
// reference by name, which are worth another look when they change.
func (e *Engine) extent(b *block, n, ahead int) {
	b.span = uint16(min(4*uint64(n+ahead), 1<<12-uint64(b.key)&0xffc))
}

// unmap takes guest page vpn out of what says where code is, so that code
// which goes there next is looked at first. The caller empties the ring
// once for all the pages it unmaps.
func (e *Engine) unmap(vpn uint64) {
	if x := &e.xtab[vpn&(xSize-1)]; x.vpn == vpn {
		x.vpn = noPage
	}
	if vpn == e.leadAt>>12 {
		e.leading = e.leading[:0]
	}
	// Each of the page's thousand places for an instruction has one set
	// of the jump cache.
	for pc := vpn << 12; pc < (vpn+1)<<12; pc += 4 {
		i := jcIndex(pc)
		j, none := &e.st.jc[i], noPC(i)
		if j.pc2 == pc {
			j.pc2, j.host2 = none, 0
		}
		if j.pc == pc {
			j.pc, j.host, j.pc2, j.host2 = j.pc2, j.host2, none, 0
		}
	}
}

// find returns the block that starts at pc, or nil if the reference has to
// say what happens there. once says that the block is what its page has
// now, and that nothing may lead to it but find: something stores into the
// page that the engine does not hear of.
func (e *Engine) find(pc uint64) (b *block, once bool) {
	e.Stats.Finds++
	if pc&3 != 0 {
		return nil, false
	}
	if !e.several && !e.fits() {
		e.reset()
	}
	// fresh says that the mapping is read now, so that the page's blocks
	// have to be compared with its contents before they run.
	vpn := pc >> 12
	ppn, fresh := uint64(0), true
	if x := &e.xtab[vpn&(xSize-1)]; x.vpn == vpn {
		ppn, fresh = x.ppn, false
	} else if p, ok := e.Walk(pc, pteV|pteX|pteU|pteA); ok {
		ppn = p
	} else {
		return nil, false
	}
	v := e.views[ppn]
	if v == nil {
		v = e.notePage(ppn)
	}
	if e.several && !fresh {
		if b := e.quick(pc, v); b != nil {
			return b, false
		}
	}
	// Whether the view may be tight again, if it is loose: what the
	// owner says of that it may ask the other CPUs, who take the lock.
	keep := !v.loose || e.keep(ppn)
	e.lock()
	b, once = e.findIn(pc, v, fresh, keep)
	if b != nil && !b.far && !e.near && b.entry != 0 {
		b.far = true
		b.page.far = append(b.page.far, farBlock{b.entry, b, uint16(pc & 0xfff)})
		b.page.index.Put(uint16(pc&0xfff), b)
	}
	e.unlock()
	e.led()
	return b, once
}

// findPlain is find for the block without shared lookups (lookup.go), which
// only the other block there leads to.
func (e *Engine) findPlain(pc uint64) (b *block, once bool) {
	e.near, e.plain = true, true
	b, once = e.find(pc)
	e.near, e.plain = false, false
	return b, once
}

// offset is what the page of pc has the block at pc under that find is to
// return.
func (e *Engine) offset(pc uint64) uint64 {
	if e.plain {
		return pc&0xfff | 1
	}
	return pc & 0xfff
}

// quick is find without the code's lock, which the engines of a guest whose
// programs start take turns for: another one may have it for as long as it
// makes a block. It returns a block of the page's far, if this engine may
// run it as it is, or nil if find has to look. Another engine may drop the
// block meanwhile, as it may once find has given up the lock: this one
// hears of the store too.
func (e *Engine) quick(pc uint64, v *view) *block {
	if e.near || v.loose || v.led != e.jcGen || v.gen != v.pg.gen.Load() {
		return nil
	}
	b := v.pg.index.Get(uint16(pc & 0xfff))
	if b != nil {
		v.note(pc >> 12)
	}
	return b
}

// findIn is find in the view v of the page of pc, under the code's lock.
func (e *Engine) findIn(pc uint64, v *view, fresh, keep bool) (b *block, once bool) {
	vpn, pg := pc>>12, v.pg
	ppn := pg.ppn
	// A block is made from what the page was last found to have, so the
	// page is looked at before a new one is made: the kernel may have put
	// the code there, and says so only where it changed code.
	// If only other bytes than those of its blocks changed, that is all.
	now := e.PageBytes(ppn)
	b = pg.block(e.offset(pc))
	if fresh || v.loose || v.gen != pg.gen.Load() || b == nil && !bytes.Equal(now, pg.was) && !e.refresh(pg, now) {
		e.Stats.Sums++
		if v.loose && !keep {
			return e.findLoose(pc, v), true
		}
		// The kernel may have given the page other contents since, or
		// the guest, if the view is loose. Another engine may have
		// dropped blocks that this one found before.
		if !bytes.Equal(now, pg.was) {
			e.revalidate(v, now)
		}
		if v.gen != pg.gen.Load() {
			e.unseen(v)
			v.gen = pg.gen.Load()
		}
		if v.loose {
			e.tighten(v)
		}
		// Whatever says from here on that the page's code is at vpn
		// goes when the page's contents may change.
		e.xput(vpn, ppn)
		v.note(vpn)
		e.lead(v, pc)
		b = pg.block(e.offset(pc))
	} else if v.led != e.jcGen {
		// The jump cache was emptied since, and the executable pages
		// were not (a switch to an address space that the engine kept).
		e.lead(v, pc)
	}
	if b == nil {
		if !e.roomy() {
			return nil, false
		}
		if e.covers != nil {
			// Before it looks whether a CPU stores into the page
			// unheard: one that begins to looks at this afterwards.
			from := int(pc & 0xfff)
			e.covers(e.PageBytes(pg.ppn), from, from+1)
		}
		e.linking = e.linkable(v)
		b = e.make(pc, pg)
		// Whoever stored into the page while the block was made did not
		// have to say so.
		from := pc & 0xfff
		if to := min(from+uint64(b.span), 1<<12); e.covers != nil && !bytes.Equal(now[from:to], pg.was[from:to]) {
			e.revalidate(v, now)
			return e.findLoose(pc, v), true
		}
	}
	v.note(vpn)
	return b, false
}

// roomy reports whether a block fits: not if the code is full and has to
// start again, which a code that several engines run does only when no CPU
// runs it (Full). Its caller holds the code's lock.
func (e *Engine) roomy() bool {
	if !e.several {
		return true
	}
	// Keeping branches in range can require two new segments even when
	// the space left is above the usual reset threshold.
	fits := e.fits()
	if !fits || e.room() < e.spare() {
		e.full.Store(true)
	}
	return fits
}

// lead puts the blocks of the view's page that far code gets to in the jump
// cache, for the guest page of pc: they are good too, so that code need not
// come to find for each. They take no place that another block has.
// With several engines it only takes the blocks, and find puts them there
// once it has let go of the code's lock (led): a page has a hundred.
func (e *Engine) lead(v *view, pc uint64) {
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
func (e *Engine) led() {
	if len(e.leading) > 0 {
		e.put(e.leading, e.leadAt)
		e.leading = e.leading[:0]
	}
}

// put puts blocks in the jump cache for the guest page at.
func (e *Engine) put(blocks []farBlock, at uint64) {
	for i := range blocks {
		pc := at | uint64(blocks[i].off)
		if e.st.jc[jcIndex(pc)].host2 == 0 {
			e.jump(pc, blocks[i].entry)
		}
	}
}

// findLoose is find for a page that something stores into unheard: the
// block that starts at pc, if it is what the page has there now.
func (e *Engine) findLoose(pc uint64, v *view) *block {
	pg := v.pg
	now, off := e.PageBytes(pg.ppn), pc&0xfff
	for range 2 {
		b := pg.block(e.offset(pc))
		if b == nil {
			if !bytes.Equal(now, pg.was) {
				e.revalidate(v, now)
			}
			if !e.roomy() {
				return nil
			}
			e.linking = false
			b = e.make(pc, pg)
		}
		if to := min(off+uint64(b.span), 1<<12); bytes.Equal(now[off:to], pg.was[off:to]) {
			e.Stats.Once++
			return b
		}
		e.revalidate(v, now)
	}
	return nil
}

// make translates the block that starts at pc, in page pg. Its caller
// holds the code's lock.
func (e *Engine) make(pc uint64, pg *page) *block {
	var began time.Time
	if e.Timed {
		began = time.Now()
	}
	before := e.pos
	b := e.translate(pc, pg)
	e.exits.publish()
	if e.Timed {
		e.Stats.Translating += time.Since(began)
	}
	if host.PerfMap && !segmented && b.entry != 0 && e.pos > before {
		host.NameCode(e.codeBase+uintptr(before), e.pos-before, fmt.Sprintf("arm64:%#x", pc))
	}
	if e.covers != nil {
		from := int(pc & 0xfff)
		e.covers(e.PageBytes(pg.ppn), from, min(from+int(b.span), 1<<12))
	}
	return b
}

// address computes the address that a load or store at pc reaches.
func (e *Engine) address(regs []byte, m memOp, pc uint64) uint64 {
	if m.Kind == MLiteral {
		return pc + uint64(m.Lit)
	}
	base := e.reg(regs, m.Base)
	if m.zva {
		return base &^ 63
	}
	if !m.Regoff {
		return base + uint64(m.Disp)
	}
	var index uint64
	if m.Rm != 31 {
		index = e.reg(regs, m.Rm)
	}
	switch m.Option {
	case 2:
		index = uint64(uint32(index))
	case 6:
		index = uint64(int64(int32(index)))
	}
	return base + index<<m.Shift
}

// A memo is the access of an instruction that left translated code for an
// access: most of those leave again, as each that reaches into two pages
// does.
type memo struct {
	inst uint32
	ok   bool
	m    memOp
}

// access is the package's access of inst, from the engine's memos.
func (e *Engine) access(inst uint32) memOp {
	mm := &e.memos[(inst^inst>>10^inst>>21)%uint32(len(e.memos))]
	if !mm.ok || mm.inst != inst {
		m, _ := access(inst)
		*mm = memo{inst: inst, ok: true, m: m}
	}
	return mm.m
}

// fill makes the table hold the page that the access of d missed and
// returns where translated code goes on, or 0 if the access is the
// reference's to make.
func (e *Engine) fill(regs []byte, d *exitDesc) uintptr {
	if sveMem(d.inst) {
		return e.fillSVE(regs, d)
	}
	m := e.access(d.inst)
	va := e.address(regs, m, e.pcOf(d))
	if va>>12 == (va+uint64(m.Total)-1)>>12 {
		if e.fillPage(m, va, d.inst) {
			return d.resume
		}
		return 0
	}
	// No entry covers two pages: the access is made here.
	if d.after != 0 && e.straddle(regs, m, d.inst, va) {
		e.Stats.Straddles++
		return d.after
	}
	return 0
}

// fillLookup makes the table hold the page of a lookup that several accesses
// share, and reports whether it does: not if their bytes are in two pages,
// or the page is not one that they may all reach. The accesses then look up
// their own, and whatever has to happen for one of them does there.
func (e *Engine) fillLookup(regs []byte, d *exitDesc) bool {
	va := e.address(regs, e.access(d.inst), e.pcOf(d))
	from, to := va+uint64(int64(d.from)), va+uint64(int64(d.to))
	ok := from>>12 == (to-1)>>12 && e.fillPage(memOp{Store: d.write}, from, d.inst)
	e.faulted = false
	return ok
}

func (e *Engine) fillPage(m memOp, va uint64, inst uint32) bool {
	vpn := va >> 12
	i := uint32(vpn & (tlbSize - 1))
	t := &e.st.tlb[i]
	need := uint64(pteV | pteR | pteU | pteA)
	if !m.Store {
		ppn, how := e.WalkHow(va, need)
		switch {
		case how == walkOK:
			if !noTag(t.rtag, vpn) && t.rtag != vpn {
				e.Stats.PageEvictions++
			}
			listed := !e.tlbEmpty(i)
			t.rtag, t.radd = vpn, uint64(e.ramBase)+e.PhysBase+ppn<<12-vpn<<12
			e.agree(t, vpn, t.radd)
			if !listed {
				e.tlbUsed.add(i, e.tlbEmpty)
			}
		case how == walkFault && !dcClean(inst):
			// Whether cleaning a cache faults is the reference's to
			// say; a load from no page does.
			e.faulted, e.faultAccess, e.faultAddr = true, accessRead, va
		}
		return how == walkOK
	}
	ppn, how := e.WalkHow(va, need|pteW|pteD)
	if how == walkFault {
		// A store to a page that is not there, not writable or not
		// written to yet: the kernel mends that. A store exclusive gets
		// here only with the monitor, so it is a store like any other.
		e.faulted, e.faultAccess, e.faultAddr = true, accessWrite, va
		return false
	}
	if how != walkOK {
		return false
	}
	if v := e.views[ppn]; v != nil {
		// Leave the current block before a first store into translated
		// code. The interpreter shares this CPU's exclusive monitor.
		if !v.loose {
			e.loosen(v)
			return false
		}
		if !slices.Contains(v.writable, vpn) {
			v.writable = append(v.writable, vpn)
		}
	}
	if e.foreign != nil && e.foreign(e.PageBytes(ppn)) {
		return false
	}
	if !noTag(t.wtag, vpn) && t.wtag != vpn {
		e.Stats.PageEvictions++
	}
	listed := !e.tlbEmpty(i)
	t.wtag, t.wadd = vpn, uint64(e.ramBase)+e.PhysBase+ppn<<12-vpn<<12
	e.agree(t, vpn, t.wadd)
	if !listed {
		e.tlbUsed.add(i, e.tlbEmpty)
	}
	return true
}

// agree makes the other half of t, the entry of guest page vpn, and the
// stack's page say the same of the page as the half that was just filled:
// that the host has it at vpn<<12 + add. They may be older. While another
// CPU of the guest gives memory back, its pages are gone from the page
// tables before the flush comes that says so, and a store that has no entry
// here, though loads have one, faults a new page in. The loads after it have
// to find what it stored, and not the page that went.
func (e *Engine) agree(t *tlbEntry, vpn, add uint64) {
	if t.rtag == vpn {
		t.radd = add // what may be written may be read
	}
	if t.wtag == vpn && t.wadd != add {
		t.wtag = noPage
	}
	if s := &e.st.stack; (s[5] == vpn || s[7] == vpn) && s[6] != add {
		e.st.unstack()
	}
}

// Run executes guest code from regs until an instruction is the reference's
// to run, and returns how many it should run before Run is called again. It
// keeps struct kw_cpu's budget and count. fresh says that the kernel ran
// since the last call. If the guest made a system call instead, event is
// that event of kw_run, already in struct kw_cpu; otherwise it is negative.
func (e *Engine) Run(cpu, regsAt uint64, fresh bool) (steps uint64, event int) {
	regs := e.RAM[regsAt:][:RegV+32*16]
	// The kernel's code may have begun (Native): with all of this done,
	// and translated code stopped at an exit to take.
	took := e.pending
	e.pending = false
	if !took {
		e.check()
		if e.isa != e.Code.isa.Load() {
			// The blocks are for a guest with other features.
			e.Stats.Why[0]++
			return e.U64(uint64(cpu) + CPUBudget), -1
		}
		// The address space first: what the reference does in it may
		// reach the engine's tables (Flush, Stored).
		e.PhysBase = e.U64(uint64(cpu) + cpuPhysBase)
		if pgd := e.U64(uint64(cpu) + cpuPGD); pgd != e.PGD {
			e.use(pgd)
		}
		if !hostRunsFPCR(binary.LittleEndian.Uint32(regs[RegFPCR:])) {
			e.Stats.Why[0]++
			return e.U64(uint64(cpu) + CPUBudget), -1
		}
	}
	st := e.st // the address space's
	budget := e.U64(uint64(cpu) + CPUBudget)
	// Slot zero stays zero and supplies the value for a null IRQ pointer.
	irqWord := (*uint32)(unsafe.Pointer(&st.pre[0]))
	if irq := e.U64(uint64(cpu) + 16); irq != 0 {
		irqWord = (*uint32)(unsafe.Pointer(&e.RAM[irq:][:4][0]))
	}
	if !took {
		st.pre[slotBudget] = budget
		st.pre[slotIRQ] = uint64(uintptr(unsafe.Pointer(irqWord)))
		e.syncIn(regs)
		if fresh {
			// Every return from the kernel clears the monitor.
			st.pre[slotExcl] = noPage
		}
		st.pre[slotRegs] = uint64(e.ramBase) + uint64(regsAt)
	}
	pc := binary.LittleEndian.Uint64(regs[RegPC:])
	rst := uintptr(unsafe.Pointer(&st.tlb[0]))
	steps, event = 1, -1
	var began time.Time
	var inside time.Duration
	if e.Timed {
		began = time.Now()
		defer func() {
			e.Stats.Code += inside
			e.Stats.Host += time.Since(began) - inside
		}()
	}

	chained := false // the exit was a branch of the page's own code
	plain := false   // the block to run is the one without shared lookups
run:
	for {
		var entry uintptr
		if !took {
			// With one CPU nothing raises an interrupt while translated
			// code runs, and its blocks do not look for one.
			if !e.shared && *irqWord != 0 {
				event = evInterrupt
				break run
			}
			// A branch to a tagged address leaves the code through its
			// probe of the jump cache, which has no such address.
			pc = untag(pc)
			i := jcIndex(pc)
			switch j := &st.jc[i]; {
			case plain:
				b, once := e.findPlain(pc)
				if b == nil || b.entry == 0 {
					e.Stats.Why[0]++
					break run
				}
				if once {
					e.markRan(pc >> 12)
				}
				entry = b.entry
			case pc == j.pc:
				entry = uintptr(j.host)
			case pc == j.pc2:
				entry = uintptr(j.host2)
			default:
				e.near = chained
				b, once := e.find(pc)
				e.near = false
				if b == nil || b.entry == 0 {
					e.Stats.Why[0]++
					if b != nil && b.steps > 1 {
						steps = uint64(b.steps)
					}
					break run
				}
				if !once {
					e.jump(pc, b.entry)
				} else {
					// A loose page skips xput, but a call from it can
					// still leave a return in the ring that Flush must
					// discard.
					e.markRan(pc >> 12)
				}
				entry = b.entry
			}
			st.pre[slotPage] = pc &^ 0xfff
		}
		chained, plain = false, false
		for {
			if !took {
				st.pre[slotResume] = uint64(entry)
				e.Stats.Enters++
				if e.Timed {
					t := time.Now()
					enter(e.entry, rst)
					inside += time.Since(t)
				} else {
					enter(e.entry, rst)
				}
			}
			took = false
			d := e.exits.at(st.pre[slotInfo])
			if d.kind == xClock {
				e.setReg(regs, uint8(d.inst&31), e.clock())
				entry = d.resume
				continue
			}
			if d.kind == xLookup {
				e.Stats.Misses++
				if e.fillLookup(regs, d) {
					entry = d.resume
					e.Stats.Fills++
					continue
				}
				st.pre[slotBudget] += d.refund
				pc, plain = e.pcOf(d), true
				break
			}
			if d.kind != xMiss {
				switch pc = e.pcOf(d); d.kind {
				case xJump:
					pc = st.pre[slotAux]
				case xChain:
					e.link(st.pre[slotInfo])
					chained, plain = true, d.plain
				case xICache:
					e.icache(st.pre[slotAux])
				case xBudget:
					if st.pre[slotBudget] == 0 {
						e.Stats.Slices++
						event = EvBudget
						break run
					}
					e.Stats.Why[1]++
					steps = st.pre[slotBudget]
					break run
				case xStep:
					e.Stats.Why[2]++
					st.pre[slotBudget] += d.refund
					if d.steps > 1 {
						steps = uint64(d.steps)
					}
					break run
				case xEvent:
					event = int(d.inst)
					break run
				}
				break
			}
			e.Stats.Misses++
			e.faulted = false
			if entry = e.fill(regs, d); entry == 0 {
				st.pre[slotBudget] += d.refund
				pc = e.pcOf(d)
				if e.faulted {
					e.Stats.Faults++
					event = evFault
				} else {
					e.Stats.Why[3]++
				}
				break run
			}
			e.Stats.Fills++
		}
	}

	e.syncOut(regs)
	binary.LittleEndian.PutUint64(regs[RegPC:], pc)
	left := st.pre[slotBudget]
	spent := budget - left
	binary.LittleEndian.PutUint64(e.RAM[uint64(cpu)+CPUBudget:], left)
	binary.LittleEndian.PutUint64(e.RAM[uint64(cpu)+CPUICount:], e.U64(uint64(cpu)+CPUICount)+spent)
	if event >= 0 {
		// As the reference fills struct kw_event: the kind, and for a
		// page fault how the page was reached for and an address in it.
		ev := e.RAM[uint64(cpu)+CPUEvent:][:24]
		clear(ev)
		binary.LittleEndian.PutUint32(ev, uint32(event))
		switch event {
		case evFault:
			binary.LittleEndian.PutUint32(ev[4:], e.faultAccess)
			binary.LittleEndian.PutUint64(ev[8:], e.faultAddr)
		case EvSyscall:
			e.Stats.Events++
		}
		return 0, event
	}
	// Record the opcode the interpreter will execute.
	e.noteStep(pc)
	return steps, -1
}

// Native is the engine's way in for the kernel's compiled code, for its
// import of Run (kernel.Instance.SetNative): code runs translated code as
// Run does, if the jump cache has the block at the guest's pc and nothing
// else needs the host, and returns the kernel's event, with data in X8.
// Anything else it leaves to Run, which is to be called next with the
// same CPU and registers: Pending says whether it stopped at an exit that
// Run is to take. code is zero where the engine has none: on an x86-64
// host, and where the guest's memory is a copy or Run is timed.
func (e *Engine) Native() (code, data uintptr) {
	if e.native == 0 || e.Mirror != nil || e.Timed || e.shared && e.gate == nil {
		return 0, 0
	}
	return e.native, uintptr(unsafe.Pointer(e))
}

// SetGate gives a CPU of several the lock that Native takes in machine code,
// which is the one that Go takes around Run. Without one, the CPU's engine
// has no Native.
func (e *Engine) SetGate(g *host.Gate) { e.gate = g }

// NativeClear is the engine's way in for the kernel's import that clears
// the exclusive monitor, as Interpreter.ClearReservation does: the kernel
// calls it before each return to user code. It takes no lock: on a CPU of
// several, it is there without a gate (SetGate) too.
func (e *Engine) NativeClear() (code, data uintptr) {
	if e.native == 0 || e.Mirror != nil || e.Timed {
		return 0, 0
	}
	return e.nativeClear, uintptr(unsafe.Pointer(e))
}

// Pending says whether translated code that the kernel's code ran stopped
// at an exit that Run is to take, with the state as Run has it there: Run
// is to be called, before anything else of the engine's.
func (e *Engine) Pending() bool { return e.pending }

// jump puts the block at pc, whose code is at entry, first in its set of the
// jump cache.
func (e *Engine) jump(pc uint64, entry uintptr) {
	i := jcIndex(pc)
	j := &e.st.jc[i]
	switch {
	case j.pc == pc:
		j.host = uint64(entry)
		return
	case j.pc2 == pc:
		j.pc2, j.host2 = j.pc, j.host
	case j.host == 0 && j.host2 == 0:
		j.pc2, j.host2 = j.pc, j.host
		j.pc, j.host = pc, uint64(entry)
		e.jcUsed.add(uint32(i), e.jcEmpty)
		return
	default:
		if j.host2 != 0 {
			e.Stats.JumpEvictions++
		}
		j.pc2, j.host2 = j.pc, j.host
	}
	j.pc, j.host = pc, uint64(entry)
}

// pcOf is the guest pc of exit d, which the code that is running took.
func (e *Engine) pcOf(d *exitDesc) uint64 { return e.st.pre[slotPage] + d.pc }

// link makes the branch of exit id go straight to the block at its target,
// which is in the page of the branch.
func (e *Engine) link(id uint64) {
	d := e.exits.at(id)
	site, pc, resets := d.site, e.pcOf(d), e.resets
	e.near, e.plain = true, d.plain
	b, once := e.find(pc)
	e.near, e.plain = false, false
	if b == nil || b.entry == 0 || once {
		return
	}
	// Another engine may have dropped the block since, or a CPU begun to
	// store into its page unheard.
	e.lock()
	if resets == e.resets && !b.dropped && e.linkable(e.views[b.page.ppn]) {
		e.patch(site, b.entry)
		b.page.links = append(b.page.links, id)
		e.Stats.Links++
	}
	e.unlock()
}

// noteStep counts the instructions that leave translated code.
func (e *Engine) noteStep(pc uint64) {
	if e.Stats.Steps == nil || pc&3 != 0 {
		return
	}
	// Not exec: nothing here compares the page's blocks with its contents.
	ppn, ok := e.Walk(pc, pteV|pteX|pteU|pteA)
	if !ok {
		return
	}
	inst := binary.LittleEndian.Uint32(e.PageBytes(ppn)[pc&0xfff:])
	e.Stats.Steps[stepClass(inst)]++
	if e.Stats.StepWords != nil && len(e.Stats.StepWords) < 1<<16 {
		e.Stats.StepWords[inst&^0x3ff]++
	}
}

// stepClass names the kind of an instruction left to the reference.
func stepClass(inst uint32) uint32 {
	switch inst >> 25 & 0xf {
	case 10, 11:
		return inst & 0xffe00000 // branches, exceptions, system
	case 4, 6, 12, 14:
		return inst & 0x3f200c00 // loads and stores
	}
	return inst & 0x7f200000
}

// countRegisters adds the general registers that inst names to the count.
func (e *Engine) countRegisters(inst uint32) {
	count := func(g uint32) {
		if g &= 31; g != 31 {
			e.Stats.Registers[g]++
		}
	}
	switch inst >> 25 & 0xf {
	case 10, 11:
		switch {
		case inst&0x7e000000 == 0x34000000, inst&0x7e000000 == 0x36000000: // cbz, tbz
			count(inst)
		case inst&0xfe1ffc1f == 0xd61f0000: // br, blr, ret
			count(inst >> 5)
		}
	case 4, 6, 12, 14:
		if m, ok := access(inst); ok {
			count(uint32(m.Base))
			if !m.Vec && !m.structs {
				count(uint32(m.Rt))
				if m.Kind == MPair {
					count(uint32(m.Rt2))
				}
			}
			if m.Regoff {
				count(uint32(m.Rm))
			}
		}
	default:
		if uses, ok := regOnly(inst); ok {
			for _, u := range uses {
				count(inst >> u.pos)
			}
		}
	}
}
