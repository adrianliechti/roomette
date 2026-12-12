//go:build amd64 || arm64

package x64

import (
	"unsafe"

	"github.com/adrianliechti/roomette/internal/host"
)

// keptSpaces is how many address spaces besides the one that runs the
// engine keeps the tables of: the kernel switches back to one of them and
// says whether anything of it changed meanwhile, and if nothing did, the
// engine takes its tables up where they were, as the AArch64 translator
// does (internal/a64). The kernel keeps as many (KW_KEPT).
const keptSpaces = 7

// tables are what the engine knows of the mappings of one address space:
// the state that translated code reads, with its table of pages and its
// jump cache, and the engine's own records of where code is. The state is
// mem, outside of the Go heap, where the host has such memory.
type tables struct {
	st      *state
	mem     []byte
	jcUsed  usedList
	tlbUsed usedList
	xtab    [xSize]xEntry
	xUsed   usedList
	ran     [1 << 10]uint64
	ranUsed []uint16
	// The guest pages, by the same hash, whose blocks may end in the page
	// after: a flush of that page is one of theirs too.
	tailed     [1 << 10]uint64
	tailedUsed []uint16
	jcGen      uint64 // the jump cache's generation: new each time it is emptied
	// ringLanding is Code.landing, for the ring of calls of a state
	// that trim empties.
	ringLanding uintptr
}

// newTables returns empty tables. The state is large, and most of it is
// never touched: every entry is empty as it is but two, where the tag of
// one is zero (begin). Memory of the host's own (host.MapTable) takes none
// for what is never touched, and none at all once trim has given it back.
func newTables(landing uintptr) *tables {
	t := &tables{ringLanding: landing}
	if mem, err := host.MapTable(int(unsafe.Sizeof(state{}))); err == nil {
		t.st, t.mem = (*state)(unsafe.Pointer(&mem[0])), mem
	} else {
		t.st = new(state)
	}
	t.st.begin()
	t.st.unring(landing)
	for i := range t.xtab {
		t.xtab[i].vpn = noPage
	}
	return t
}

// begin makes the entries of state that is all zero empty where zero is
// not.
func (st *state) begin() {
	for _, i := range []uint64{0, tlbSize - 1} {
		st.tlb[i] = tlbEntry{rtag: emptyTag(i), wtag: emptyTag(i)}
	}
	st.jc[0].neg = emptyNeg(0)
}

// trim empties the tables and gives the memory of their state back to the
// host, all but the slots, which are the engine's while the tables are the
// ones that run. Tables whose state is of the Go heap are left as they are.
func (t *tables) trim() {
	if t.mem == nil {
		return
	}
	for _, i := range t.xUsed.at {
		t.xtab[i] = xEntry{vpn: noPage}
	}
	t.xUsed.reset()
	for _, w := range t.ranUsed {
		t.ran[w] = 0
	}
	t.ranUsed = t.ranUsed[:0]
	for _, w := range t.tailedUsed {
		t.tailed[w] = 0
	}
	t.tailedUsed = t.tailedUsed[:0]
	t.jcUsed.reset()
	t.tlbUsed.reset()
	slot := t.st.slot
	host.EmptyTable(t.mem)
	t.st.slot = slot
	t.st.begin()
	t.st.unring(t.ringLanding)
}

// free gives the memory of the tables' state back for good.
func (t *tables) free() {
	if t.mem != nil {
		host.UnmapTable(t.mem)
		t.st, t.mem = nil, nil
	}
}

// trim forgets what the engine knew of every address space and gives the
// memory of its tables back to the host, as the AArch64 translator's Trim
// does.
func (e *engine) trim() {
	if e.tables == nil {
		return
	}
	e.stats.Trims++
	e.forgetAll()
	e.tables.trim()
	for i := range e.kept {
		if t := e.kept[i].t; t != nil {
			t.trim()
		}
	}
}

// free gives the memory of every table back for good.
func (e *engine) free() {
	if e.tables != nil {
		e.tables.free()
		e.tables = nil
	}
	for i := range e.kept {
		if t := e.kept[i].t; t != nil {
			t.free()
			e.kept[i].t = nil
		}
	}
}

// A keptSpace is an address space that does not run, and its tables, which
// have no entry to store through: or tables to use for another one, with
// pgd noPage.
type keptSpace struct {
	pgd     uint64 // its page tables, or noPage for none
	changes uint64 // engine.changes when it was left
	left    uint64 // when that was
	t       *tables
}

// keeps is the place in kept of the address space whose page tables are at
// pgd, or -1.
func (e *engine) keeps(pgd uint64) int {
	for i := range e.kept {
		if e.kept[i].pgd == pgd && pgd != noPage {
			return i
		}
	}
	return -1
}

// use makes the address space whose page tables are at pgd, in the same
// physical memory, the one that runs. The tables of the one that ran stay
// as they are, but for their entries to store through, and the next one
// takes up the tables that it had, if the engine kept them: the kernel
// flushes them before it runs code from the address space again if
// anything of it changed meanwhile. A switch copies nothing but the slots.
func (e *engine) use(pgd uint64) {
	e.stats.Switches++
	next := e.keeps(pgd)
	free := e.tables
	// One that has nothing in its tables, as one that ended has, takes no
	// place of another's.
	if e.pgd != noPage && len(e.tlbUsed.at)+len(e.xUsed.at) > 0 {
		at := e.vacant(next)
		if e.kept[at].t == nil {
			e.kept[at].t = newTables(e.landing)
		}
		e.leave()
		free = e.kept[at].t
		e.kept[at] = keptSpace{pgd: e.pgd, changes: e.changes, left: e.stats.Switches, t: e.tables}
	}
	e.pgd = pgd
	if next < 0 {
		e.switchTo(free)
		e.forget()
		return
	}
	e.stats.Kept++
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
// page, as every switch did before.
func (e *engine) leave() {
	e.unstack()
	for _, i := range e.tlbUsed.at {
		e.st.tlb[i].wtag = emptyTag(uint64(i))
	}
	if e.c.closed != nil {
		e.c.closed()
	}
}

// switchTo makes t the tables of the address space that runs. The slots
// stay what they were.
func (e *engine) switchTo(t *tables) {
	if t != e.tables {
		e.st.disown()
		t.st.slot = e.st.slot
		t.st.own()
		e.tables = t
	}
}

// vacant is the place in kept, other than not, for the address space that
// runs: one that keeps none, or the one that has waited longest.
func (e *engine) vacant(not int) int {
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
func (e *engine) forgetAll() {
	for i := range e.kept {
		e.kept[i].pgd = noPage
	}
	e.forget()
}
