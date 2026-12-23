//go:build arm64 || amd64

package a64

import (
	"encoding/binary"
	"testing"
)

// in runs the guest from pc in the address space whose page tables are at
// pgd, until its system call, with step making the stores that the engine
// leaves to the reference.
func (m *machine) in(pgd, pc uint64) {
	m.t.Helper()
	binary.LittleEndian.PutUint64(m.ram[testCPU+cpuPGD:], pgd)
	binary.LittleEndian.PutUint64(m.ram[testCPU+CPUBudget:], 1<<20)
	binary.LittleEndian.PutUint64(m.ram[testRegs+RegPC:], pc)
	for i := 0; ; i++ {
		_, event := m.e.Run(testCPU, testRegs, i == 0)
		if event == EvSyscall {
			return
		}
		if i == 100 || !m.step() {
			m.t.Fatalf("event %d at %#x", event, m.pc())
		}
	}
}

// codeIn writes instructions where the page tables at pgd have va, as the
// kernel would.
func (m *machine) codeIn(pgd, va uint64, code ...uint32) {
	m.t.Helper()
	pt := pageTables{RAM: m.ram, PGD: pgd}
	ppn, ok := pt.Walk(va, pteV)
	if !ok {
		m.t.Fatalf("%#x is not mapped", va)
	}
	for i, w := range code {
		binary.LittleEndian.PutUint32(m.ram[ppn<<12|va&0xfff+4*uint64(i):], w)
	}
}

// The engine keeps what it knows of an address space when another one runs,
// and takes it up where it left it when the kernel switches back.
func TestAddressSpaces(t *testing.T) {
	m := newMachine(t)
	pgdB := m.next
	m.next += 0x1000
	m.mapIn(pgdB, codeVA, pteR|pteX)
	dataB := m.mapIn(pgdB, dataVA, pteR|pteW|pteD)
	m.mapIn(pgdB, stackVA, pteR|pteW|pteD)
	program := func(v uint32) []uint32 {
		return []uint32{
			0xd2800000 | v<<5, // mov x0, #v
			0x90002002,        // adrp x2, dataVA
			0xf9000440,        // str x0, [x2, #8]
			0xf9400443,        // ldr x3, [x2, #8]
			svc}
	}
	m.codeIn(testPGD, codeVA, program(1)...)
	m.codeIn(pgdB, codeVA, program(2)...)
	m.in(testPGD, codeVA)
	m.want("x3 in A", m.reg(3), 1)
	m.in(pgdB, codeVA)
	m.want("x3 in B", m.reg(3), 2)
	m.want("B's data", binary.LittleEndian.Uint64(m.ram[dataB+8:]), 2)

	// Back to A: its pages, its code and its jump cache are where they
	// were. Its entry to store through is not, which the store fills in
	// again.
	finds, misses := m.e.Stats.Finds, m.e.Stats.Misses
	m.in(testPGD, codeVA)
	m.want("x3 in A again", m.reg(3), 1)
	if m.e.Stats.Kept != 1 || m.e.Stats.Finds != finds || m.e.Stats.Misses != misses+1 {
		t.Errorf("back in A: %d spaces kept, %d finds and %d misses, want 1, 0 and 1", m.e.Stats.Kept, m.e.Stats.Finds-finds, m.e.Stats.Misses-misses)
	}

	// A's data page moves while B runs, and the kernel flushes A's mapping.
	m.in(pgdB, codeVA)
	moved := m.mapIn(testPGD, dataVA, pteR|pteW|pteD)
	m.e.FlushSpace(testPGD, dataVA, dataVA+0x1000)
	m.e.FlushSpace(0x123000, 0, 1<<20) // of page tables that the engine has nothing of
	finds = m.e.Stats.Finds
	m.in(testPGD, codeVA)
	if m.e.Stats.Finds != finds {
		t.Errorf("A after a flush of its data page: %d finds, want its code where it was", m.e.Stats.Finds-finds)
	}
	m.want("A's moved data", binary.LittleEndian.Uint64(m.ram[moved+8:]), 1)

	// A flush of all of A forgets A, not B.
	m.in(pgdB, codeVA)
	m.e.FlushSpace(testPGD, 0, ^uint64(0))
	finds = m.e.Stats.Finds
	m.in(testPGD, codeVA)
	m.want("x3 in A after a flush of it", m.reg(3), 1)
	if m.e.Stats.Finds == finds {
		t.Error("A ran code that it knew from before a flush of all of it")
	}
	finds = m.e.Stats.Finds
	m.in(pgdB, codeVA)
	m.want("x3 in B after a flush of A", m.reg(3), 2)
	if m.e.Stats.Finds != finds {
		t.Errorf("B after a flush of A: %d finds, want 0", m.e.Stats.Finds-finds)
	}
	m.in(testPGD, codeVA)

	// A's code changes while B runs, and whoever stored it says so: A's
	// code is looked at again before it runs again.
	m.in(pgdB, codeVA)
	m.codeIn(testPGD, codeVA, program(5)...)
	m.e.Stored(m.ram[m.pageIn(testPGD, codeVA):][:1<<12])
	m.in(testPGD, codeVA)
	m.want("x3 from A's new code", m.reg(3), 5)

	// A runs code from the page that B has data in, which B has an entry
	// to store through: B's next store into it is the engine's to see. B
	// stores w11 there with code of its own that does not change, so that
	// nothing else has the engine look at A's code again.
	storeVA := uint64(0x401000)
	m.mapIn(pgdB, storeVA, pteR|pteX)
	m.codeIn(pgdB, storeVA,
		0xd2a01009, // mov x9, #dataVA
		0xb900012b, // str w11, [x9]
		svc)
	mov7, mov8 := uint32(0xd28000e3), uint32(0xd2800103) // mov x3, #7 and #8
	binary.LittleEndian.PutUint32(m.ram[dataB:], mov7)
	binary.LittleEndian.PutUint32(m.ram[dataB+4:], svc)
	m.setReg(11, uint64(mov7))
	m.in(pgdB, storeVA)
	shared := uint64(0x500000)
	table := m.pteIn(testPGD, shared)
	binary.LittleEndian.PutUint64(m.ram[table:], dataB>>12<<10|pteV|pteU|pteA|pteR|pteX)
	m.in(testPGD, shared)
	m.want("x3 from B's data", m.reg(3), 7)
	m.setReg(11, uint64(mov8))
	m.in(pgdB, storeVA)
	m.in(testPGD, shared)
	m.want("x3 from what B stored", m.reg(3), 8)

	// A flush of everything forgets every address space: each looks its
	// code up again.
	m.e.Flush(0, 0)
	for _, at := range [][2]uint64{{pgdB, storeVA}, {testPGD, codeVA}} {
		finds := m.e.Stats.Finds
		m.in(at[0], at[1])
		if m.e.Stats.Finds == finds {
			t.Errorf("%#x ran code that it knew from before a flush of everything", at[0])
		}
	}
}

// pageIn is where in ram the page tables at pgd have va's page.
func (m *machine) pageIn(pgd, va uint64) uint64 {
	pt := pageTables{RAM: m.ram, PGD: pgd}
	ppn, ok := pt.Walk(va, pteV)
	if !ok {
		m.t.Fatalf("%#x is not mapped", va)
	}
	return ppn << 12
}

// pteIn is where the page tables at pgd have the entry of va, which a table
// of each level leads to.
func (m *machine) pteIn(pgd, va uint64) uint64 {
	table := pgd
	for level := 3; level > 0; level-- {
		at := table + (va>>(12+9*uint(level))&511)*8
		pte := binary.LittleEndian.Uint64(m.ram[at:])
		if pte == 0 {
			pte = m.next>>12<<10 | pteV
			m.next += 0x1000
			binary.LittleEndian.PutUint64(m.ram[at:], pte)
		}
		table = pte >> 10 << 12
	}
	return table + (va>>12&511)*8
}

// More address spaces than the engine keeps: the one that waited longest
// makes room, and each still runs as its own.
func TestManyAddressSpaces(t *testing.T) {
	m := newMachine(t)
	pgds := []uint64{testPGD}
	for len(pgds) < keptSpaces+3 {
		pgd := m.next
		m.next += 0x1000
		m.mapIn(pgd, codeVA, pteR|pteX)
		m.mapIn(pgd, dataVA, pteR|pteW|pteD)
		m.mapIn(pgd, stackVA, pteR|pteW|pteD)
		pgds = append(pgds, pgd)
	}
	for round := range 3 {
		for i, pgd := range pgds {
			v := uint32(10*i + round)
			m.codeIn(pgd, codeVA, 0xd2800000|v<<5|3, svc) // mov x3, #v
			m.e.FlushSpace(pgd, codeVA, codeVA+0x1000)
			m.in(pgd, codeVA)
			m.want("x3", m.reg(3), uint64(v))
		}
	}
}

// Two programs that take turns, as a database server and its clients do on
// one CPU: each takes up its tables where it left them, and a switch costs
// neither a look for a block nor a tidy of the lists of places in use, which
// once sorted them again at each switch and made Postgres 40% slower.
func TestTurnsDoNotTidy(t *testing.T) {
	m := newMachine(t)
	pgdB := m.next
	m.next += 0x1000
	m.mapIn(pgdB, codeVA, pteR|pteX)
	m.mapIn(pgdB, dataVA, pteR|pteW|pteD)
	m.mapIn(pgdB, stackVA, pteR|pteW|pteD)
	code := make([]uint32, 300)
	for i := range code {
		code[i] = 0x54000021 // b.ne .+4: each ends a block
	}
	code = append(code, svc)
	m.codeIn(testPGD, codeVA, code...)
	m.codeIn(pgdB, codeVA, code...)
	turns := func(n int) {
		for range n {
			m.in(testPGD, codeVA)
			m.in(pgdB, codeVA)
		}
	}
	tidied := func() int { return m.e.jcUsed.tidied + m.e.tlbUsed.tidied + m.e.xUsed.tidied }
	turns(3)
	if n := len(m.e.jcUsed.at); n < 200 {
		t.Fatalf("%d places of the jump cache in use after a turn, want the page's 300 blocks", n)
	}
	before, kept, gens := tidied(), m.e.Stats.Kept, m.e.gens
	turns(50)
	if m.e.Stats.Kept-kept != 100 {
		t.Errorf("%d of 100 switches to an address space that the engine kept", m.e.Stats.Kept-kept)
	}
	if n := m.e.gens - gens; n != 0 {
		t.Errorf("a jump cache was emptied %d times in 100 switches", n)
	}
	if n := tidied() - before; n > 2 {
		t.Errorf("the lists of places in use were tidied %d times in 100 switches", n)
	}
}

// Trim gives the memory of every table back and forgets every address
// space: each looks its pages and its code up again, and runs as before.
func TestTrim(t *testing.T) {
	m := newMachine(t)
	pgdB := m.next
	m.next += 0x1000
	m.mapIn(pgdB, codeVA, pteR|pteX)
	m.mapIn(pgdB, dataVA, pteR|pteW|pteD)
	m.mapIn(pgdB, stackVA, pteR|pteW|pteD)
	// Each stores to its data page, which has an entry in the table of
	// pages, and has a block in the jump cache.
	program := func(v uint32) []uint32 {
		return []uint32{
			0xd2800003 | v<<5, // mov x3, #v
			0x90002002,        // adrp x2, dataVA
			0xf9000443,        // str x3, [x2, #8]
			svc}
	}
	m.codeIn(testPGD, codeVA, program(1)...)
	m.codeIn(pgdB, codeVA, program(2)...)
	m.in(testPGD, codeVA)
	m.in(pgdB, codeVA)
	var used []*tables
	for _, k := range m.e.kept {
		if k.t != nil && len(k.t.jcUsed.at) > 0 {
			used = append(used, k.t)
		}
	}
	used = append(used, m.e.tables)
	if len(used) != 2 || used[0].mem == nil {
		t.Fatalf("%d tables in use, want 2 of the host's memory", len(used))
	}
	var entries [][2]uint32 // of tlb and jc
	for _, tb := range used {
		for _, i := range tb.tlbUsed.at {
			entries = append(entries, [2]uint32{i, 0})
		}
		for _, i := range tb.jcUsed.at {
			entries = append(entries, [2]uint32{0, i})
		}
	}
	excl := m.e.st.pre[slotExcl]
	m.e.Trim()
	if m.e.Stats.Trims != 1 || m.e.st.pre[slotExcl] != excl {
		t.Errorf("%d trims, the slots changed: %v", m.e.Stats.Trims, m.e.st.pre[slotExcl] != excl)
	}
	for _, tb := range used {
		if len(tb.tlbUsed.at)+len(tb.jcUsed.at)+len(tb.xUsed.at) != 0 {
			t.Errorf("entries in use after a trim")
		}
		for _, e := range entries {
			if !noTag(tb.st.tlb[e[0]].rtag, uint64(e[0])) || tb.st.jc[e[1]].host != 0 || tb.st.jc[e[1]].host2 != 0 {
				t.Fatalf("tables not empty after a trim")
			}
		}
		if tb.st.tlb[0].rtag != noPage || tb.st.tlb[tlbSize-1].wtag != noPage || tb.st.jc[0] != emptySet(0) {
			t.Errorf("first and last entries not empty after a trim")
		}
	}
	for _, at := range []struct {
		pgd  uint64
		want uint64
	}{{testPGD, 1}, {pgdB, 2}, {testPGD, 1}} {
		finds := m.e.Stats.Finds
		m.in(at.pgd, codeVA)
		m.want("x3 after a trim", m.reg(3), at.want)
		if at.want == 2 && m.e.Stats.Finds == finds {
			t.Errorf("%#x ran code that it knew from before a trim", at.pgd)
		}
	}
	m.e.Close()
	if used[0].mem != nil || used[1].mem != nil {
		t.Errorf("tables still mapped after Close")
	}
}

// Programs that ran without the engine may have stored anywhere. After a
// Recheck it runs what the pages of every address space have, and keeps the
// blocks of code that is what it was.
func TestRecheck(t *testing.T) {
	m := newMachine(t)
	pgdB := m.next
	m.next += 0x1000
	m.mapIn(pgdB, codeVA, pteR|pteX)
	spaces := [2]uint64{testPGD, pgdB}
	program := func(v uint32) []uint32 { return []uint32{0xd2800000 | v<<5, svc} } // mov x0, #v
	for i, pgd := range spaces {
		m.codeIn(pgd, codeVA, program(uint32(i))...)
		m.in(pgd, codeVA)
	}
	for changed, at := range spaces {
		var blocks [2]*block
		for i, pgd := range spaces {
			blocks[i] = m.e.viewOf(m.ram[m.pageIn(pgd, codeVA):][:1<<12]).pg.block(0)
		}
		m.codeIn(at, codeVA, program(9)...)
		m.e.Recheck()
		for i, pgd := range spaces {
			want := uint64(i)
			if i <= changed {
				want = 9
			}
			m.in(pgd, codeVA)
			m.want("x0", m.reg(0), want)
			b := m.e.viewOf(m.ram[m.pageIn(pgd, codeVA):][:1<<12]).pg.block(0)
			if kept := b == blocks[i]; kept != (i != changed) {
				t.Errorf("code of space %d changed: that of %d has its block still: %v", changed, i, kept)
			}
		}
	}
}
