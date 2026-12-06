//go:build arm64 || amd64

package a64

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
// jump cache, and the engine's own records of where code is.
type tables struct {
	st      *state
	jcUsed  usedList      // entries of jc that may hold something
	tlbUsed usedList      // and of tlb
	xtab    [xSize]xEntry // executable pages of the mappings
	xUsed   usedList      // entries of xtab that may hold something
	ran     [1 << 10]uint64
	ranUsed []uint16 // words of ran that are not zero
	jcGen   uint64   // the jump cache's generation: new each time it is emptied
}

// newTables returns empty tables. They are large, so that a guest with much
// memory in use and much code finds what it looks for, and most of them is
// never touched: memory that is still zero is empty everywhere but in the
// first entry of each, where zero is the guest's page 0 and the code at
// address 0. The last entry of the table has no zero either: an access
// from the last page of the address space to page 0 has the tag of page 0
// for its last byte, and translated code looks it up in that entry.
func newTables() *tables {
	t := &tables{st: new(state)}
	t.st.tlb[0] = tlbEntry{rtag: noPage, wtag: noPage}
	t.st.tlb[tlbSize-1] = tlbEntry{rtag: noPage, wtag: noPage}
	t.st.jc[0] = emptySet(0)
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
			e.kept[at].t = newTables()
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
