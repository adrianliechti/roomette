//go:build arm64 || amd64

package a64

import (
	"unsafe"

	"github.com/adrianliechti/roomette/internal/host"
)

// keptSpaces is how many address spaces besides the one that runs an engine
// keeps the tables of. The kernel switches back to one of them and says
// whether anything of it changed meanwhile (kw_switch_pgd), and if nothing
// did, the engine takes its tables up where they were: two programs that
// take turns, as the two ends of a pipe do, do not look each page and each
// block up again after every turn, one exit from translated code at a time.
// The kernel keeps as many (KW_KEPT).
const keptSpaces = 7

// tables are what the engine knows of the mappings of one address space:
// the state that translated code reads, with its table of pages and its
// jump cache, and the engine's own records of where code is. The state is
// mem, outside of the Go heap, where the host has such memory.
type tables struct {
	st      *state
	mem     []byte
	jcUsed  usedList      // entries of jc that may hold something
	tlbUsed usedList      // and of tlb
	xtab    [xSize]xEntry // executable pages of the mappings
	xUsed   usedList      // entries of xtab that may hold something
	ran     [1 << 10]uint64
	ranUsed []uint16 // words of ran that are not zero
	jcGen   uint64   // the jump cache's generation: new each time it is emptied
	landing uintptr  // where a return goes that the ring has no call for (Code.landing)
}

// newTables returns empty tables. They are large, so that a guest with much
// memory in use and much code finds what it looks for, and most of them is
// never touched: memory that is still zero is empty everywhere but in the
// first entry of each, where zero is the guest's page 0 and the code at
// address 0 (begin). Memory of the host's own (host.MapTable) takes none
// for what is never touched, and none at all once trim has given it back.
func newTables(landing uintptr) *tables {
	t := &tables{landing: landing}
	if mem, err := host.MapTable(int(unsafe.Sizeof(state{}))); err == nil {
		t.st, t.mem = (*state)(unsafe.Pointer(&mem[0])), mem
	} else {
		t.st = new(state)
	}
	t.st.begin()
	t.st.unring(t.landing)
	for i := range t.xtab {
		t.xtab[i].vpn = noPage
	}
	return t
}

// begin makes the entries of state that is all zero empty where zero is
// not: the first of each table. The last entry of the table of pages has no
// zero either: an access from the last page of the address space to page 0
// has the tag of page 0 for its last byte, and translated code looks it up
// in that entry.
func (st *state) begin() {
	st.unstack()
	st.tlb[0] = tlbEntry{rtag: noPage, wtag: noPage}
	st.tlb[tlbSize-1] = tlbEntry{rtag: noPage, wtag: noPage}
	st.jc[0] = emptySet(0)
}

// trim empties the tables and gives the memory of their state back to the
// host, all but the slots, which are the engine's while the tables are the
// ones that run. Tables whose state is of the Go heap are left as they are.
func (t *tables) trim() {
	if t.mem == nil {
		return
	}
	for _, i := range t.xUsed.at {
		t.xtab[i].vpn = noPage
	}
	t.xUsed.reset()
	for _, w := range t.ranUsed {
		t.ran[w] = 0
	}
	t.ranUsed = t.ranUsed[:0]
	t.jcUsed.reset()
	t.tlbUsed.reset()
	pre := t.st.pre
	host.EmptyTable(t.mem)
	t.st.pre = pre
	t.st.begin()
	t.st.unring(t.landing)
}

// free gives the memory of the tables' state back for good.
func (t *tables) free() {
	if t.mem != nil {
		host.UnmapTable(t.mem)
		t.st, t.mem = nil, nil
	}
}

// Trim forgets what the engine knew of every address space, as SetPGD does,
// and gives the memory of its tables back to the host: what an address
// space that ran used of them stays in use until then, though each table
// takes memory for each page of the guest and each block of code that it
// found, wherever those fell in it, and by the time that many address
// spaces ran there, most of it. The engine looks everything up again as it
// meets it. It is for a CPU that is idle, which gives back what it no
// longer uses; one that is busy keeps it.
func (e *Engine) Trim() {
	e.Stats.Trims++
	e.forgetAll()
	e.tables.trim()
	for i := range e.kept {
		if t := e.kept[i].t; t != nil {
			t.trim()
		}
	}
}

// A keptSpace is an address space that does not run, and its tables, which
// have no entry to store through: or tables to use for another one, with
// pgd noPage.
type keptSpace struct {
	pgd     uint64 // its page tables, or noPage for none
	changes uint64 // Engine.changes when it was left
	left    uint64 // when that was
	t       *tables
}

// keeps is the place in kept of the address space whose page tables are at
// pgd, or -1.
func (e *Engine) keeps(pgd uint64) int {
	for i := range e.kept {
		if e.kept[i].pgd == pgd && pgd != noPage {
			return i
		}
	}
	return -1
}

// use makes the address space whose page tables are at pgd the one that
// runs. The tables of the one that ran stay as they are, but for their
// entries to store through, and the next one takes up the tables that it
// had, if the engine kept them: the kernel flushes them before it runs code
// from the address space again if anything of it changed meanwhile. A
// switch copies nothing but the slots.
func (e *Engine) use(pgd uint64) {
	if pgd == e.PGD {
		return
	}
	e.Stats.Switches++
	next := e.keeps(pgd)
	free := e.tables
	// One that has nothing in its tables, as one that ended has, takes no
	// place of another's.
	if e.PGD != noPage && len(e.tlbUsed.at)+len(e.xUsed.at) > 0 {
		at := e.vacant(next)
		if e.kept[at].t == nil {
			e.kept[at].t = newTables(e.Code.landing)
		}
		e.leave()
		free = e.kept[at].t
		e.kept[at] = keptSpace{pgd: e.PGD, changes: e.changes, left: e.Stats.Switches, t: e.tables}
	}
	e.PGD = pgd
	if next < 0 {
		e.switchTo(free)
		e.forget()
		return
	}
	e.Stats.Kept++
	sp := e.kept[next]
	e.kept[next] = keptSpace{pgd: noPage, t: free}
	e.switchTo(sp.t)
	if sp.changes != e.changes {
		e.forgetCode()
	}
}

// leave takes the entries to store through out of the tables of the address
// space that runs: the first store into each page after a switch back fills
// its entry in again, which tells whoever has to hear of stores into the
// page (find, the translators of the guest's other CPUs and of the other
// architecture), as every switch did before.
func (e *Engine) leave() {
	e.st.unstack()
	for _, i := range e.tlbUsed.at {
		e.st.tlb[i].wtag = noPage
	}
	if e.closed != nil {
		e.closed()
	}
}

// switchTo makes t the tables of the address space that runs. The slots
// stay what they were.
func (e *Engine) switchTo(t *tables) {
	if t != e.tables {
		t.st.pre = e.st.pre
		e.tables = t
	}
}

// vacant is the place in kept, other than not, for the address space that
// runs: one that keeps none, or the one that has waited longest.
func (e *Engine) vacant(not int) int {
	at := -1
	for i := range e.kept {
		switch {
		case i == not:
		case e.kept[i].pgd == noPage:
			return i
		case at < 0 || e.kept[i].left < e.kept[at].left:
			at = i
		}
	}
	return at
}

// forgetAll empties every table, and keeps nothing of any address space.
func (e *Engine) forgetAll() {
	for i := range e.kept {
		e.kept[i].pgd = noPage
	}
	e.forget()
}
