//go:build amd64 || arm64

package x64

import "testing"

// spacesMemory has the pages of several address spaces, by where their page
// tables are: five pages each, which two address spaces may share.
type spacesMemory struct {
	pages  map[uint64]*[5][]byte
	access map[uint64]*[5]uint8
	pgd    uint64
}

func (m *spacesMemory) SetAddressSpace(_, pgd uint64) { m.pgd = pgd }
func (m *spacesMemory) UserPage(addr uint64, access uint32) []byte {
	n := addr >> 12
	p, a := m.pages[m.pgd], m.access[m.pgd]
	if n >= 5 || p == nil || p[n] == nil || a[n]&(1<<access) == 0 {
		return nil
	}
	return p[n]
}

// The engine keeps what it knows of an address space when another one runs,
// and takes it up where it left it when the kernel switches back.
func TestEngineAddressSpaces(t *testing.T) {
	c, _, r := testCPU(t)
	const pgdA, pgdB = 0x1000, 0x2000
	m := &spacesMemory{pages: map[uint64]*[5][]byte{}, access: map[uint64]*[5]uint8{}}
	for _, pgd := range []uint64{pgdA, pgdB} {
		m.pages[pgd], m.access[pgd] = &[5][]byte{}, &[5]uint8{5, 5, 3, 1, 3}
		for i := range m.pages[pgd] {
			m.pages[pgd][i] = make([]byte, 4096)
		}
	}
	c.mem = m
	c.EnableNative()
	if c.eng == nil || !c.eng.ready() {
		t.Skip("executable memory unavailable")
	}
	e := c.eng
	in := func(pgd, rip, rax uint64) uint64 {
		t.Helper()
		le.PutUint64(c.ram[8:], pgd)
		r.rip, r.gpr[0], r.gpr[7] = rip, rax, 2*4096+8
		if got := run(c, 128); got != gpf {
			t.Fatalf("event %d at %#x in %#x", got, r.rip, pgd)
		}
		return r.gpr[0]
	}
	copy(m.pages[pgdA][0], []byte{0x48, 0x8b, 0x07, 0xf4})                   // mov rax, [rdi]; hlt
	copy(m.pages[pgdB][0], []byte{0x48, 0x8b, 0x07, 0x48, 0xff, 0xc0, 0xf4}) // and inc rax
	le.PutUint64(m.pages[pgdA][2][8:], 10)
	le.PutUint64(m.pages[pgdB][2][8:], 20)
	if rax := in(pgdA, 0, 0); rax != 10 {
		t.Fatalf("rax %d in A, want 10", rax)
	}
	if rax := in(pgdB, 0, 0); rax != 21 {
		t.Fatalf("rax %d in B, want 21", rax)
	}

	// Back to A: its pages, its code and its jump cache are where they
	// were.
	finds, misses := e.stats.Finds, e.stats.Misses
	if rax := in(pgdA, 0, 0); rax != 10 || e.stats.Kept != 1 || e.stats.Finds != finds || e.stats.Misses != misses {
		t.Errorf("back in A: rax %d, %d kept, %d finds and %d misses, want 10, 1, 0 and 0", rax, e.stats.Kept, e.stats.Finds-finds, e.stats.Misses-misses)
	}

	// A's data page moves while B runs, and the kernel flushes A's mapping.
	in(pgdB, 0, 0)
	m.pages[pgdA][2] = make([]byte, 4096)
	le.PutUint64(m.pages[pgdA][2][8:], 30)
	c.FlushSpace(0, pgdA, 2*4096, 3*4096)
	c.FlushSpace(0, 0x123000, 0, 1<<20) // of page tables that the engine has nothing of
	finds = e.stats.Finds
	kept := e.stats.Kept
	if rax := in(pgdA, 0, 0); rax != 30 {
		t.Errorf("rax %d from A's moved data, want 30", rax)
	}
	if e.stats.Finds != finds || e.stats.Kept != kept {
		t.Errorf("A after a flush of its data page: %d finds and %d kept, want its code where it was", e.stats.Finds-finds, e.stats.Kept-kept)
	}

	// A flush of all of A forgets A, not B.
	in(pgdB, 0, 0)
	c.FlushSpace(0, pgdA, 0, ^uint64(0))
	finds = e.stats.Finds
	if rax := in(pgdA, 0, 0); rax != 30 || e.stats.Finds == finds {
		t.Errorf("rax %d in A after a flush of all of it, %d finds, want 30 and some", rax, e.stats.Finds-finds)
	}
	finds = e.stats.Finds
	if rax := in(pgdB, 0, 0); rax != 21 || e.stats.Finds != finds {
		t.Errorf("rax %d in B after a flush of A, %d finds, want 21 and none", rax, e.stats.Finds-finds)
	}
	in(pgdA, 0, 0)

	// B stores into its page 2, which A then runs code from as its page 3:
	// the entry that B got to store through before goes, and B's next
	// store is the engine's to see. B stores eax with code of its own that
	// does not change, so that nothing else has the engine look at A's
	// code again.
	shared := m.pages[pgdB][2]
	copy(shared, []byte{0xb8, 7, 0, 0, 0, 0xf4})           // mov eax, 7; hlt
	copy(m.pages[pgdB][1], []byte{0x89, 0x47, 0xf8, 0xf4}) // mov [rdi-8], eax; hlt
	c.FlushSpace(0, pgdB, 4096, 2*4096)                    // B's code is new
	in(pgdB, 4096, 0x7b8)
	m.pages[pgdA][3], m.access[pgdA][3] = shared, 5
	if rax := in(pgdA, 3*4096, 0); rax != 7 {
		t.Fatalf("rax %d from B's page, want 7", rax)
	}
	// So does the entry that each of these stores got, once the code ran.
	for v := uint64(8); v < 12; v++ {
		in(pgdB, 4096, v<<8|0xb8)
		if rax := in(pgdA, 3*4096, 0); rax != v {
			t.Errorf("rax %d from what B stored, want %d", rax, v)
		}
	}

	// A flush of everything forgets every address space.
	c.Flush(0, 0)
	for _, pgd := range []uint64{pgdB, pgdA} {
		finds := e.stats.Finds
		in(pgd, 0, 0)
		if e.stats.Finds == finds {
			t.Errorf("%#x ran code that it knew from before a flush of everything", pgd)
		}
	}

	// A trim gives the memory of every table back, and forgets every
	// address space too: each runs as before.
	in(pgdB, 0, 0)
	in(pgdA, 0, 0)
	slots := e.st.slot
	c.Trim()
	if e.stats.Trims != 1 || e.st.slot != slots || len(e.tlbUsed.at)+len(e.jcUsed.at)+len(e.xUsed.at) != 0 {
		t.Errorf("after a trim: %d trims, slots kept %v, %d entries in use", e.stats.Trims, e.st.slot == slots, len(e.tlbUsed.at)+len(e.jcUsed.at)+len(e.xUsed.at))
	}
	for _, k := range e.kept {
		if k.t != nil && (k.pgd != noPage || len(k.t.tlbUsed.at)+len(k.t.jcUsed.at)+len(k.t.xUsed.at) != 0) {
			t.Errorf("tables of an address space kept after a trim")
		}
	}
	for _, want := range []struct{ pgd, rax uint64 }{{pgdB, 21}, {pgdA, 30}, {pgdB, 21}} {
		finds := e.stats.Finds
		if rax := in(want.pgd, 0, 0); rax != want.rax {
			t.Errorf("rax %d in %#x after a trim, want %d", rax, want.pgd, want.rax)
		}
		if want.pgd == pgdA && e.stats.Finds == finds {
			t.Errorf("%#x ran code that it knew from before a trim", want.pgd)
		}
	}
	c.Close()
}

// Two programs that take turns, as a database server and its clients do on
// one CPU: each takes up its tables where it left them, and a switch costs
// neither a look for a block nor a tidy of the lists of places in use, which
// once sorted them again at each switch and made Postgres 40% slower.
func TestEngineTurnsDoNotTidy(t *testing.T) {
	c, _, r := testCPU(t)
	const pgdA, pgdB = 0x1000, 0x2000
	m := &spacesMemory{pages: map[uint64]*[5][]byte{}, access: map[uint64]*[5]uint8{}}
	for _, pgd := range []uint64{pgdA, pgdB} {
		m.pages[pgd], m.access[pgd] = &[5][]byte{}, &[5]uint8{5, 5, 3, 1, 3}
		for i := range m.pages[pgd] {
			m.pages[pgd][i] = make([]byte, 4096)
		}
		for i := range 300 {
			copy(m.pages[pgd][0][4*i:], []byte{0x75, 0x00, 0x66, 0x90}) // jne .+2; nop: each has a place in the jump cache
		}
		m.pages[pgd][0][1200] = 0xf4 // hlt
	}
	c.mem = m
	c.EnableNative()
	if c.eng == nil || !c.eng.ready() {
		t.Skip("executable memory unavailable")
	}
	e := c.eng
	turns := func(n int) {
		t.Helper()
		for range n {
			for _, pgd := range []uint64{pgdA, pgdB} {
				le.PutUint64(c.ram[8:], pgd)
				r.rip = 0
				if got := run(c, 4096); got != gpf {
					t.Fatalf("event %d at %#x in %#x", got, r.rip, pgd)
				}
			}
		}
	}
	tidied := func() int { return e.jcUsed.tidied + e.tlbUsed.tidied + e.xUsed.tidied }
	turns(3)
	if n := len(e.jcUsed.at); n < 200 {
		t.Fatalf("%d places of the jump cache in use after a turn, want the page's 300 blocks", n)
	}
	before, kept, gens := tidied(), e.stats.Kept, e.gens
	turns(50)
	if e.stats.Kept-kept != 100 {
		t.Errorf("%d of 100 switches to an address space that the engine kept", e.stats.Kept-kept)
	}
	if n := e.gens - gens; n != 0 {
		t.Errorf("a jump cache was emptied %d times in 100 switches", n)
	}
	if n := tidied() - before; n > 2 {
		t.Errorf("the lists of places in use were tidied %d times in 100 switches", n)
	}
}

// Programs that ran without the translator may have stored anywhere. After
// a Recheck it runs what the pages of every address space have, and keeps
// the blocks of code that is what it was.
func TestRecheck(t *testing.T) {
	c, _, r := testCPU(t)
	c.Recheck() // of nothing
	spaces := [2]uint64{0x1000, 0x2000}
	m := &spacesMemory{pages: map[uint64]*[5][]byte{}, access: map[uint64]*[5]uint8{}}
	program := func(v byte) []byte { return []byte{0xb8, v, 0, 0, 0, 0xf4} } // mov eax, v; hlt
	for i, pgd := range spaces {
		m.pages[pgd], m.access[pgd] = &[5][]byte{make([]byte, 4096)}, &[5]uint8{5}
		copy(m.pages[pgd][0], program(byte(i)))
	}
	c.mem = m
	c.EnableNative()
	if c.eng == nil || !c.eng.ready() {
		t.Skip("executable memory unavailable")
	}
	in := func(pgd uint64) uint64 {
		t.Helper()
		le.PutUint64(c.ram[8:], pgd)
		r.rip = 0
		if got := run(c, 128); got != gpf {
			t.Fatalf("event %d at %#x in %#x", got, r.rip, pgd)
		}
		return r.gpr[0]
	}
	block := func(pgd uint64) *block { return c.eng.views[key(m.pages[pgd][0])].pg.block(0) }
	for _, pgd := range spaces {
		in(pgd)
	}
	for changed, at := range spaces {
		before := [2]any{block(spaces[0]), block(spaces[1])}
		copy(m.pages[at][0], program(9))
		c.Recheck()
		for i, pgd := range spaces {
			want := uint64(i)
			if i <= changed {
				want = 9
			}
			if got := in(pgd); got != want {
				t.Errorf("space %d has %d, want %d", i, got, want)
			}
			if kept := any(block(pgd)) == before[i]; kept != (i != changed) {
				t.Errorf("code of space %d changed: that of %d has its block still: %v", changed, i, kept)
			}
		}
	}
}
