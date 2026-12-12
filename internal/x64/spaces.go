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
	// The link slots that are filled (linkSlots), and where they go
	// otherwise; all is what mapState mapped, the state with its slots.
	linked   []uint32
	resolver uintptr
	all      []byte
}

// newTables returns empty tables. The state is large, and most of it is
// never touched: every entry is empty as it is but two, where the tag of
// one is zero (begin). Memory of the host's own (host.MapTable) takes none
// for what is never touched, and none at all once trim has given it back.
func newTables(landing uintptr, resolver uintptr) *tables {
	t := &tables{ringLanding: landing, resolver: resolver}
	if mem, all, err := mapState(int(unsafe.Sizeof(state{})), resolver); err == nil {
		t.st, t.mem, t.all = (*state)(unsafe.Pointer(&mem[0])), mem, all
	} else {
		t.st = (*state)(unsafe.Pointer(&heapState(resolver)[0]))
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
	t.unlink()
	slot := t.st.slot
	host.EmptyTable(t.mem)
	t.st.slot = slot
	t.st.begin()
	t.st.unring(t.ringLanding)
}

// free gives the memory of the tables' state back for good.
func (t *tables) free() {
	if t.mem != nil {
		host.UnmapTable(t.all)
		t.st, t.mem, t.all = nil, nil, nil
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
			e.kept[at].t = newTables(e.landing, e.linkResolver)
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

// linkOff is how far the link slots of each address space are from its
// state, on an x86-64 host: right after it. A jump to a block of another
// page goes to where its slot says, one of the address space's own, as it
// maps the page: at first to the resolver (Code.linkResolver), which has
// the engine fill it in (xLink). What empties the jump cache empties the
// slots (unlink). They take the place of a look in the jump cache, which
// saves the flags and RCX on an x86-64 host; on an AArch64 host the look
// costs as little, and there are none.
var linkOff = (unsafe.Sizeof(state{}) + 4095) &^ 4095

// linkSlots is how many jumps to other pages the code may have link slots
// for: those after them go by way of the jump cache.
const linkSlots = 1 << 16

// fillLinks has the link slots in b go to the resolver: where the host
// can, they all share one page that has it, until one is written to.
func fillLinks(b []byte, resolver uintptr) {
	if host.MapFilled(uintptr(unsafe.Pointer(&b[0])), linkSlots*8, uint64(resolver)) == nil {
		return
	}
	l := (*[linkSlots]uint64)(unsafe.Pointer(&b[0]))
	for i := range l {
		l[i] = uint64(resolver)
	}
}

// heapState is mapState for where the host has no memory of its own to
// give: of the Go heap, which never moves. Only code with a resolver has
// link slots.
func heapState(resolver uintptr) []byte {
	if resolver == 0 {
		return make([]byte, unsafe.Sizeof(state{}))
	}
	b := make([]byte, int(linkOff)+linkSlots*8)
	fillLinks(b[linkOff:], resolver)
	return b
}

// linkTable is the link slots of the tables' state.
func (t *tables) linkTable() *[linkSlots]uint64 {
	return (*[linkSlots]uint64)(unsafe.Add(unsafe.Pointer(t.st), linkOff))
}

// unlink has every link slot that is filled go to the resolver again.
func (t *tables) unlink() {
	if len(t.linked) == 0 {
		return
	}
	l := t.linkTable()
	for _, i := range t.linked {
		l[i] = uint64(t.resolver)
	}
	t.linked = t.linked[:0]
}

func (e *engine) unlinkSlots() {
	if e.tables != nil {
		e.tables.unlink()
	}
}

// setLink fills link slot i of the address space that runs with entry.
func (e *engine) setLink(i uint32, entry uintptr) {
	t := e.tables
	l := t.linkTable()
	if l[i] == uint64(t.resolver) {
		t.linked = append(t.linked, i)
	}
	l[i] = uint64(entry)
}
