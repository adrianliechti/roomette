//go:build amd64 || arm64

package x64

// keptSpaces is how many address spaces besides the one that runs the
// engine keeps the tables of: the kernel switches back to one of them and
// says whether anything of it changed meanwhile, and if nothing did, the
// engine takes its tables up where they were, as the AArch64 translator
// does (internal/a64). The kernel keeps as many (KW_KEPT).
const keptSpaces = 7

// tables are what the engine knows of the mappings of one address space:
// the state that translated code reads, with its table of pages and its
// jump cache, and the engine's own records of where code is.
type tables struct {
	st      *state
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
}

// newTables returns empty tables. The state is large, and most of it is
// never touched: every entry is empty as it is but two, where the tag of
// one is zero.
func newTables() *tables {
	t := &tables{st: new(state)}
	for _, i := range []uint64{0, tlbSize - 1} {
		t.st.tlb[i] = tlbEntry{rtag: emptyTag(i), wtag: emptyTag(i)}
	}
	t.st.jc[0].neg = emptyNeg(0)
	for i := range t.xtab {
		t.xtab[i].vpn = noPage
	}
	return t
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
			e.kept[at].t = newTables()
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
